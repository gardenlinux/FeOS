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
	"github.com/gardenlinux/feos/kubernetes/internal/sink"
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
}

// Handler is the sandbox API's HTTP handler.
func (srv *Server) Handler() http.Handler {
	srv.auth = &auth{kube: srv.Kube, audience: srv.Audience, callers: map[string]caller{}, rights: map[string]rightAnswer{}}
	if srv.WakeTimeout == 0 {
		srv.WakeTimeout = 3 * time.Minute
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("GET /v1/tools", srv.listTools)
	b := "/v1/namespaces/{namespace}/sandboxes/{name}"
	mux.HandleFunc("POST "+b+"/exec", srv.route(subExec, "create", baseline.ToolBash, bodyArgs))
	mux.HandleFunc("GET "+b+"/files/{path...}", srv.route(subFiles, "get", baseline.ToolRead, readArgs))
	mux.HandleFunc("PUT "+b+"/files/{path...}", srv.write)
	mux.HandleFunc("PATCH "+b+"/files/{path...}", srv.route(subFiles, "update", baseline.ToolEdit, editArgs))
	mux.HandleFunc("GET "+b+"/dirs/{path...}", srv.route(subFiles, "get", baseline.ToolLs, dirArgs))
	mux.HandleFunc("GET "+b+"/search", srv.search)
	mux.HandleFunc("POST "+b+"/fetch", srv.route(subExec, "create", baseline.ToolWebfetch, bodyArgs))
	mux.HandleFunc("GET "+b+"/processes", srv.route(subExec, "create", baseline.ToolProcessList, noArgs))
	mux.HandleFunc("POST "+b+"/processes", srv.route(subExec, "create", baseline.ToolProcessStart, bodyArgs))
	mux.HandleFunc("GET "+b+"/processes/{id}/logs", srv.route(subExec, "create", baseline.ToolProcessLogs, logsArgs))
	mux.HandleFunc("DELETE "+b+"/processes/{id}", srv.route(subExec, "create", baseline.ToolProcessStop, idArgs))
	mux.Handle(b+"/mcp", srv.mcp())
	mux.HandleFunc("GET "+b+"/ports/{port}", srv.port)
	mux.HandleFunc("POST "+b+"/expose", srv.expose)
	mux.HandleFunc("DELETE "+b+"/expose/{port}", srv.unexpose)
	if srv.Sink != nil {
		mux.Handle("POST "+sink.Path, srv.Sink)
	}
	return mux
}

// argsFunc makes a tool's arguments from a request.
type argsFunc func(r *http.Request) (json.RawMessage, error)

const maxBody = 32 << 20

func bodyArgs(r *http.Request) (json.RawMessage, error) {
	b, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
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

func noArgs(*http.Request) (json.RawMessage, error) { return json.RawMessage("{}"), nil }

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

func readArgs(r *http.Request) (json.RawMessage, error) {
	off, err := queryInt(r, "offset")
	if err != nil {
		return nil, err
	}
	lim, err := queryInt(r, "limit")
	if err != nil {
		return nil, err
	}
	return json.Marshal(baseline.ReadParams{Path: filePath(r), Offset: off, Limit: lim})
}

func dirArgs(r *http.Request) (json.RawMessage, error) {
	lim, err := queryInt(r, "limit")
	if err != nil {
		return nil, err
	}
	return json.Marshal(baseline.LsParams{Path: filePath(r), Limit: lim})
}

func editArgs(r *http.Request) (json.RawMessage, error) {
	var p baseline.EditParams
	if err := json.NewDecoder(io.LimitReader(r.Body, maxBody)).Decode(&p); err != nil {
		return nil, err
	}
	p.Path = filePath(r)
	return json.Marshal(p)
}

func logsArgs(r *http.Request) (json.RawMessage, error) {
	n, err := queryInt(r, "lines")
	if err != nil {
		return nil, err
	}
	return json.Marshal(baseline.ProcessLogsParams{ID: r.PathValue("id"), Lines: n})
}

func idArgs(r *http.Request) (json.RawMessage, error) {
	return json.Marshal(baseline.ProcessStopParams{ID: r.PathValue("id")})
}

// search is rg for content (the default) and fd for names.
func (srv *Server) search(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	b := func(n string) bool { v, _ := strconv.ParseBool(q.Get(n)); return v }
	lim, err := queryInt(r, "limit")
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if q.Get("kind") == "name" {
		srv.route(subFiles, "get", baseline.ToolFd, func(*http.Request) (json.RawMessage, error) {
			return json.Marshal(baseline.FdParams{Pattern: q.Get("q"), Path: q.Get("path"), Glob: b("glob"), Limit: lim})
		})(w, r)
		return
	}
	ctxLines, err := queryInt(r, "context")
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	srv.route(subFiles, "get", baseline.ToolRg, func(*http.Request) (json.RawMessage, error) {
		return json.Marshal(baseline.RgParams{Pattern: q.Get("q"), Path: q.Get("path"), Glob: q.Get("glob"),
			IgnoreCase: b("ignoreCase"), Literal: b("literal"), Context: ctxLines, Limit: lim})
	})(w, r)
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
		w.Header().Set("WWW-Authenticate", `Bearer realm="sandbox.feos.neonephos.org"`)
		writeError(w, http.StatusUnauthorized, err)
		return nil, false
	}
	ok, err := srv.auth.may(ctx, c, key.Namespace, key.Name, sub, verb)
	if err != nil {
		writeError(w, http.StatusBadGateway, fmt.Errorf("access review: %w", err))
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

func (srv *Server) route(sub, verb, tool string, args argsFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		a, err := args(r)
		if err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		t, ok := srv.admit(w, r, sub, verb)
		if !ok {
			return
		}
		start := time.Now()
		res, err := baseline.Call(r.Context(), t.t, tool, a, nil)
		srv.Sandboxes.End(t.key)
		srv.record(t, tool, a, res, err, start)
		srv.answer(w, tool, res, err)
	}
}

func (srv *Server) write(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if len(body) > maxBody {
		writeError(w, http.StatusRequestEntityTooLarge, errors.New("the body is larger than 32 MiB"))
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

type answer struct {
	ExitCode  int     `json:"exitCode"`
	Output    string  `json:"output"`
	Truncated bool    `json:"truncated,omitempty"`
	Image     *imageA `json:"image,omitempty"`
}

type imageA struct {
	MediaType string `json:"mediaType"`
	Data      []byte `json:"data"`
	Width     int    `json:"width"`
	Height    int    `json:"height"`
}

// answer: a tool that ran is a 200, whatever its exit code (ADR 0070).
func (srv *Server) answer(w http.ResponseWriter, tool string, res baseline.Result, err error) {
	var ae *baseline.ArgError
	var tl *baseline.TooLargeError
	var te *baseline.TimeoutError
	switch {
	case err == nil:
	case errors.As(err, &ae):
		writeError(w, http.StatusBadRequest, err)
		return
	case errors.As(err, &tl):
		writeError(w, http.StatusRequestEntityTooLarge, err)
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

func (srv *Server) listTools(w http.ResponseWriter, _ *http.Request) {
	type spec struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		InputSchema json.RawMessage `json:"inputSchema"`
	}
	var out []spec
	for _, s := range baseline.Specs() {
		out = append(out, spec{s.Name, s.Description, s.InputSchema})
	}
	// The integration's own: a sandbox's MCP server offers them to callers
	// with sandboxes/expose (ADR 0070), unless the sandbox's spec denies
	// exposing by call (ADR 0070).
	if srv.PortDomain != "" {
		out = append(out, spec{"expose_port", exposeText, exposeSchema}, spec{"unexpose_port", unexposeText, exposeSchema})
	}
	writeJSON(w, http.StatusOK, map[string]any{"tools": out})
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
	writeJSON(w, code, map[string]string{"error": err.Error()})
}

var _ = authnv1.UserInfo{}
