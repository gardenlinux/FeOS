// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

// Package sandboxapi is the sandbox API, where sandboxes are used (ADR
// 0070): a sandbox's address under
// /v1/namespaces/{namespace}/sandboxes/{name}, FeOS's tool baseline there
// as REST routes and as an MCP server, each call admitted by the cluster's
// token review and access review, carried over the control plane's
// connection to the sandbox's node.
package sandboxapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"

	authnv1 "k8s.io/api/authentication/v1"

	"github.com/gardenlinux/feos/go/baseline"
	"github.com/gardenlinux/feos/kubernetes/internal/metrics"
	"github.com/gardenlinux/feos/kubernetes/internal/sandbox"
)

// Server serves the calls.
type Server struct {
	Kube      kubernetes.Interface
	Sandboxes *sandbox.Reconciler
	// Audience is the audience a caller's token must be for.
	Audience string
	// PortDomain is where sandboxes' ports are served; empty: nowhere.
	PortDomain string
	// WakeTimeout bounds how long a call waits for its sandbox to come up.
	WakeTimeout time.Duration
	Version     string
	Log         *slog.Logger
	// Records gets a line per call (ADR 0070).
	Records *slog.Logger
	// Sink issues the installation's sink its certificate (ADR 0072);
	// nil: the sandbox API issues none.
	Sink http.Handler

	auth *auth
	// rights are the tools' rights, their routes' (need).
	rights map[string]right
}

// defaultWakeTimeout is WakeTimeout when it is not set.
const defaultWakeTimeout = 3 * time.Minute

// maxBody is the largest JSON body the sandbox API reads.
const maxBody = 32 << 20

// tooLarge is a body larger than its route reads.
type tooLarge struct{ limit int64 }

func (e *tooLarge) Error() string {
	if e.limit >= 1<<20 {
		return fmt.Sprintf("the body is larger than %d MiB", e.limit>>20)
	}
	return fmt.Sprintf("the body is larger than %d KiB", e.limit>>10)
}

// readBody reads a request's body of at most limit bytes. A larger one is
// a *tooLarge: by its Content-Length before a byte is read, or as soon as
// it passes the limit.
func readBody(r *http.Request, limit int64) ([]byte, error) {
	if r.ContentLength > limit {
		return nil, &tooLarge{limit}
	}
	b, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, &tooLarge{limit}
	}
	return b, nil
}

// refusal is the code of a request refused before anything ran: 413 for
// one too large, a body or arguments larger than one call carries into the
// sandbox; 400 for any other.
func refusal(err error) int {
	var tl *tooLarge
	var gl *baseline.TooLargeError
	if errors.As(err, &tl) || errors.As(err, &gl) {
		return http.StatusRequestEntityTooLarge
	}
	return http.StatusBadRequest
}

func bodyArgs(r *http.Request) (json.RawMessage, error) {
	b, err := readBody(r, maxBody)
	if err != nil {
		return nil, err
	}
	if len(b) == 0 {
		return json.RawMessage("{}"), nil
	}
	if !json.Valid(b) {
		return nil, errors.New("the body is no JSON")
	}
	return b, nil
}

func filePath(r *http.Request) string { return "/" + r.PathValue("path") }

func queryInt(r *http.Request, name string) (int, error) {
	v := r.URL.Query().Get(name)
	if v == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("%s must be a number that is not negative", name)
	}
	return n, nil
}

// target is a call's sandbox, admitted and woken.
type target struct {
	key    types.NamespacedName
	caller caller
	t      baseline.Target
}

// admit authenticates and authorizes a call, and wakes its sandbox. It
// writes the answer itself when it fails.
func (srv *Server) admit(w http.ResponseWriter, r *http.Request, sub, verb string) (*target, bool) {
	ctx := r.Context()
	key := types.NamespacedName{Namespace: r.PathValue("namespace"), Name: r.PathValue("name")}
	c, err := srv.auth.authenticate(ctx, bearer(r))
	if err != nil {
		unauthorized(w, err)
		return nil, false
	}
	ok, err := srv.auth.may(ctx, c, key.Namespace, key.Name, sub, verb)
	if err != nil {
		writeError(w, http.StatusBadGateway, err)
		return nil, false
	}
	if !ok {
		writeError(w, http.StatusForbidden, fmt.Errorf("%s may not %s sandboxes/%s of %s in %s", c.name(), verb, sub, key.Name, key.Namespace))
		return nil, false
	}
	// The call counts from here: the sandbox is not paused between its
	// waking and the call. The caller ends it.
	srv.Sandboxes.Begin(key)
	t, code, err := srv.wake(ctx, key, c)
	if err != nil {
		srv.Sandboxes.End(key)
		writeError(w, code, err)
		return nil, false
	}
	return t, true
}

func (srv *Server) wake(ctx context.Context, key types.NamespacedName, c caller) (*target, int, error) {
	wctx, cancel := context.WithTimeout(ctx, srv.WakeTimeout)
	defer cancel()
	start := time.Now()
	s, err := srv.Sandboxes.Wake(wctx, key)
	if s != nil {
		metrics.WakeSeconds.WithLabelValues(string(s.Status.Phase)).Observe(time.Since(start).Seconds())
	}
	switch {
	case apierrors.IsNotFound(err):
		return nil, http.StatusNotFound, fmt.Errorf("no sandbox %s in %s", key.Name, key.Namespace)
	case errors.Is(err, sandbox.ErrGone):
		return nil, http.StatusConflict, err
	case err != nil:
		return nil, http.StatusServiceUnavailable, err
	}
	conn, err := srv.Sandboxes.Target(ctx, s)
	if err != nil {
		return nil, http.StatusServiceUnavailable, fmt.Errorf("the sandbox's node: %w", err)
	}
	return &target{key: key, caller: c, t: baseline.Target{Conn: conn, PodID: s.Status.PodID, Workdir: s.Status.Resolved.Workdir}}, 0, nil
}

// callRoute serves a route that calls a tool: the call ?kind= chooses,
// with the arguments it makes of the request.
func (srv *Server) callRoute(rt *route) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c := rt.choose(r)
		a, err := c.args(r)
		if err != nil {
			writeError(w, refusal(err), err)
			return
		}
		t, ok := srv.admit(w, r, rt.sub, rt.verb)
		if !ok {
			return
		}
		start := time.Now()
		res, err := baseline.Call(r.Context(), t.t, c.tool, a, nil)
		srv.Sandboxes.End(t.key)
		srv.record(t, c.tool, a, res, err, start)
		srv.answer(w, c.tool, res, err)
	}
}

// write is PUT files: the body is the file. One write carries at most
// baseline.MaxGuestRequest into the sandbox, and a larger body is refused
// before it is read whole: the guest has no append, so a larger file
// would be written in parts that another call could see half done.
func (srv *Server) write(w http.ResponseWriter, r *http.Request) {
	body, err := readBody(r, baseline.MaxGuestRequest)
	var tl *tooLarge
	if errors.As(err, &tl) {
		err = &baseline.TooLargeError{Tool: baseline.ToolWrite}
	}
	if err != nil {
		writeError(w, refusal(err), err)
		return
	}
	t, ok := srv.admit(w, r, subFiles, "update")
	if !ok {
		return
	}
	start := time.Now()
	res, err := baseline.Write(r.Context(), t.t, filePath(r), body)
	srv.Sandboxes.End(t.key)
	a, _ := json.Marshal(map[string]any{"path": filePath(r), "bytes": len(body)})
	srv.record(t, baseline.ToolWrite, a, res, err, start)
	srv.answer(w, baseline.ToolWrite, res, err)
}

// answer is a tool's answer at the REST routes. The doc tags are its
// schema's descriptions in the OpenAPI document.
type answer struct {
	ExitCode  int     `json:"exitCode" doc:"The tool's verdict: a command's exit code (bash and the process tools); for rg and fd 1 when nothing matched and 2 for an error; for the other tools 1 when the sandbox refused the call, with the reason in output."`
	Output    string  `json:"output" doc:"The tool's own text: a file as it is, a command's stdout and stderr together as they came."`
	Truncated bool    `json:"truncated,omitempty" doc:"The output was cut; absent when it was not."`
	Image     *imageA `json:"image,omitempty" doc:"The picture a read of a PNG, JPEG, GIF or WebP file returned; absent otherwise."`
}

type imageA struct {
	MediaType string `json:"mediaType" doc:"The picture's media type, such as image/png."`
	Data      []byte `json:"data" doc:"The picture's bytes."`
	Width     int    `json:"width" doc:"Its width in pixels."`
	Height    int    `json:"height" doc:"Its height in pixels."`
}

// apiError is an error's answer.
type apiError struct {
	Error string `json:"error" doc:"What failed, in a sentence."`
}

// answer: a tool that ran is a 200, whatever its exit code (ADR 0070).
func (srv *Server) answer(w http.ResponseWriter, tool string, res baseline.Result, err error) {
	var ae *baseline.ArgError
	var tl *baseline.TooLargeError
	var te *baseline.TimeoutError
	switch {
	case err == nil:
	// Before ArgError, which wraps it: arguments too large for the
	// sandbox are 413, not 400.
	case errors.As(err, &tl):
		writeError(w, http.StatusRequestEntityTooLarge, err)
		return
	case errors.As(err, &ae):
		writeError(w, http.StatusBadRequest, err)
		return
	case errors.As(err, &te):
		writeError(w, http.StatusGatewayTimeout, fmt.Errorf("%s: %w", tool, err))
		return
	default:
		if c := status.Code(err); c == codes.Unavailable || c == codes.ResourceExhausted {
			w.Header().Set("Retry-After", "5")
		}
		writeError(w, http.StatusBadGateway, fmt.Errorf("%s: %w", tool, err))
		return
	}
	out := answer{ExitCode: res.ExitCode, Output: res.Text, Truncated: res.Truncated}
	if res.Image != nil {
		out.Image = &imageA{MediaType: res.Image.MediaType, Data: res.Image.Data, Width: res.Image.Width, Height: res.Image.Height}
	}
	writeJSON(w, http.StatusOK, out)
}

// toolList is the answer of GET /v1/tools.
type toolList struct {
	Tools []toolSpec `json:"tools" doc:"FeOS's baseline in its order, then expose_port and unexpose_port when the installation serves ports."`
}

type toolSpec struct {
	Name        string          `json:"name" doc:"The tool's name, as MCP's tools/list names it."`
	Description string          `json:"description" doc:"What the tool does, written for a model."`
	InputSchema json.RawMessage `json:"inputSchema" doc:"The JSON schema of the tool's arguments."`
}

func (srv *Server) listTools(w http.ResponseWriter, _ *http.Request) {
	var out []toolSpec
	for _, s := range baseline.Specs() {
		out = append(out, toolSpec{s.Name, s.Description, s.InputSchema})
	}
	// The integration's own: a sandbox's MCP server offers them to callers
	// with sandboxes/expose (ADR 0070), unless the sandbox's spec denies
	// exposing by call (ADR 0070).
	if srv.PortDomain != "" {
		out = append(out, toolSpec{"expose_port", exposeText, exposeSchema}, toolSpec{"unexpose_port", unexposeText, exposeSchema})
	}
	writeJSON(w, http.StatusOK, toolList{out})
}

// record is the sandbox API's line per call (ADR 0070).
func (srv *Server) record(t *target, tool string, args json.RawMessage, res baseline.Result, err error, start time.Time) {
	call := sandbox.Call{Tool: tool, What: callWhat(tool, args), Caller: t.caller.name(),
		Failed: err != nil, ExitCode: res.ExitCode, Duration: time.Since(start)}
	if err != nil {
		call.Err = err.Error()
	}
	srv.Sandboxes.Called(t.key, call)
	outcome := "ok"
	switch {
	case err != nil:
		outcome = "failed"
	case res.IsError:
		outcome = "tool_error"
	}
	metrics.Calls.WithLabelValues(tool, outcome).Inc()
	metrics.CallSeconds.WithLabelValues(tool).Observe(time.Since(start).Seconds())
	attrs := []any{
		"kind", "call", "caller", t.caller.name(), "namespace", t.key.Namespace, "sandbox", t.key.Name,
		"pod", t.t.PodID, "tool", tool, "args", cut(string(args), 512),
		"durationMs", time.Since(start).Milliseconds(),
	}
	if err != nil {
		attrs = append(attrs, "error", err.Error())
	} else {
		attrs = append(attrs, "exitCode", res.ExitCode)
	}
	srv.Records.Info("call", attrs...)
}

func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, apiError{err.Error()})
}

var _ = authnv1.UserInfo{}
