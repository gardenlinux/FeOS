// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandboxapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strconv"
	"strings"

	"github.com/gardenlinux/feos/go/baseline"
	"github.com/gardenlinux/feos/kubernetes/internal/sink"
)

// sandboxPath is a sandbox's address, below which are the routes that act
// on it.
const sandboxPath = "/v1/namespaces/{namespace}/sandboxes/{name}"

// The tags that group the routes in the OpenAPI document.
const (
	tagCommands  = "commands"
	tagFiles     = "files"
	tagSearch    = "search"
	tagProcesses = "processes"
	tagNetwork   = "network"
	tagMCP       = "mcp"
	tagPorts     = "ports"
	tagMeta      = "meta"
	tagSink      = "sink"
)

// route is one route of the sandbox API. The table of routes (routes)
// registers the handlers (Handler) and makes the OpenAPI document
// (OpenAPI), so that the document says what is served.
type route struct {
	// method and path are the mux's pattern. A {path...} in path is a
	// file's path below the root.
	method, path string
	// anyMethod: the pattern names no method, and the handler answers the
	// methods it does not take itself (MCP's 405). The document names
	// method alone.
	anyMethod bool
	// op is the operation's ID; a tool's name by default.
	op  string
	tag string
	// sub and verb are the right on the sandbox the route needs: the
	// subresource sandboxes/<sub> and the verb its SubjectAccessReview
	// asks for. "" for a route that acts on no sandbox.
	sub, verb string
	// token is the token the route takes.
	token token
	// calls are the tools the route calls, and where their arguments come
	// from: one, or several that ?kind= chooses between, the first when it
	// names none of them. Their rights are the route's, at MCP too.
	calls []call
	// serve makes the handler of a route that callRoute does not serve. It
	// returns nil for a route the installation does not have (the sink's,
	// without a sink).
	serve func(*Server) http.Handler
	// in is what the request's body is beside the calls' JSON arguments;
	// out what the route answers when it succeeds.
	in  input
	out output
	// errs are the error codes the route answers with (errorDocs).
	errs []int
	// summary and text describe a route without calls. note adds to the
	// tools' descriptions what the route does differently.
	summary, text, note string
}

// token is the token a route takes.
type token int

const (
	sandboxToken token = iota // a token for Audience
	noToken
	sinkToken // the sink's, for sink.Audience
)

// input is a route's body beside the calls' JSON arguments.
type input int

const (
	inNone  input = iota
	inBytes       // a file's bytes (PUT files)
	inPort        // {"port"} (expose)
	inMCP         // a JSON-RPC message of MCP
	inCSR         // the sink's signing request
)

// output is what a route answers when it succeeds.
type output int

const (
	outTool        output = iota // answer: a tool ran
	outEmpty                     // 200 without a body
	outTools                     // toolList
	outDocument                  // the OpenAPI document
	outExposed                   // exposed
	outUpgrade                   // 101: a port forward
	outMCP                       // MCP's answers
	outCertificate               // the sink's certificate
)

// call is a tool a route calls, and where its arguments come from.
type call struct {
	tool string
	// kind is the ?kind= that chooses the call at a route with several.
	kind string
	// body: the request's body is the tool's arguments as JSON, but for
	// those the path gives.
	body bool
	// query and path give arguments from the query and from the path's
	// values. A query argument is of its parameter's type: a count (not
	// negative), a boolean or a string.
	query, path []param
	// params makes a value of the tool's parameters (baseline's
	// <Tool>Params). The arguments are made into it and encoded from it,
	// so that a call names its tool's parameters as the tool's own type
	// encodes them. nil: the body as it is, or the arguments as given.
	params func() any
}

// param is a value of the request that is a tool's argument.
type param struct{ name, arg string }

// same are the params whose names in the request are the arguments'.
func same(names ...string) []param {
	out := make([]param, len(names))
	for i, n := range names {
		out[i] = param{n, n}
	}
	return out
}

// The error codes of the routes.
var (
	// callErrs: a tool's call: its arguments, the token, the right, the
	// sandbox's waking, the node, the tool's timeout.
	callErrs = []int{400, 401, 403, 404, 409, 502, 503, 504}
	// bodyErrs: a tool's call with a body, which may be too large too.
	bodyErrs = []int{400, 401, 403, 404, 409, 413, 502, 503, 504}
	// portErrs: a port forward, which is an upgrade.
	portErrs = []int{400, 401, 403, 404, 409, 426, 502, 503}
	// exposeErrs: exposing changes the sandbox's status and wakes nothing.
	exposeErrs = []int{400, 401, 403, 404, 409, 413, 502}
	// mcpErrs: those of MCP's handler itself are text (openapi.go).
	mcpErrs  = []int{401, 403, 502}
	sinkErrs = []int{400, 401, 403, 413, 429, 502}
)

// routes is the sandbox API's table of routes, in the order the
// architecture's API reference lists them.
func routes() []route {
	return []route{
		{method: "POST", path: sandboxPath + "/exec", tag: tagCommands, sub: subExec, verb: "create",
			calls: []call{{tool: baseline.ToolBash, body: true}}, errs: bodyErrs,
			note: "A command that ran answers 200 whatever its exit code: exitCode is the command's."},
		{method: "GET", path: sandboxPath + "/files/{path...}", tag: tagFiles, sub: subFiles, verb: "get",
			calls: []call{{tool: baseline.ToolRead, query: same("offset", "limit"), path: same("path"),
				params: func() any { return new(baseline.ReadParams) }}}, errs: callErrs,
			note: "Here output is the file's text as it is: no line numbers, no line that says where the file goes on; " +
				"MCP adds them for a model. An image comes as image, with a line in output that names it."},
		{method: "PUT", path: sandboxPath + "/files/{path...}", tag: tagFiles, sub: subFiles, verb: "update",
			calls: []call{{tool: baseline.ToolWrite}}, serve: handle((*Server).write), in: inBytes, errs: bodyErrs,
			note: "The body is the file's bytes, whatever they hold."},
		{method: "PATCH", path: sandboxPath + "/files/{path...}", tag: tagFiles, sub: subFiles, verb: "update",
			calls: []call{{tool: baseline.ToolEdit, body: true, path: same("path"),
				params: func() any { return new(baseline.EditParams) }}}, errs: bodyErrs,
			note: "The file is the route's path; a path in the body is not taken."},
		{method: "GET", path: sandboxPath + "/dirs/{path...}", tag: tagFiles, sub: subFiles, verb: "get",
			calls: []call{{tool: baseline.ToolLs, query: same("limit"), path: same("path"),
				params: func() any { return new(baseline.LsParams) }}}, errs: callErrs,
			note: "…/dirs/ lists the root."},
		{method: "GET", path: sandboxPath + "/search", op: "search", tag: tagSearch, sub: subFiles, verb: "get",
			calls: []call{
				{tool: baseline.ToolRg, kind: "content",
					query:  append([]param{{"q", "pattern"}}, same("path", "glob", "ignoreCase", "literal", "limit", "context")...),
					params: func() any { return new(baseline.RgParams) }},
				{tool: baseline.ToolFd, kind: "name",
					query:  append([]param{{"q", "pattern"}}, same("path", "glob", "limit")...),
					params: func() any { return new(baseline.FdParams) }},
			}, errs: callErrs,
			summary: "Search file contents (rg) or file names (fd)"},
		{method: "POST", path: sandboxPath + "/fetch", tag: tagNetwork, sub: subExec, verb: "create",
			calls: []call{{tool: baseline.ToolWebfetch, body: true}}, errs: bodyErrs,
			note: "The sandbox fetches the page, through its own network and egress."},
		{method: "GET", path: sandboxPath + "/processes", tag: tagProcesses, sub: subExec, verb: "create",
			calls: []call{{tool: baseline.ToolProcessList}}, errs: callErrs,
			note: `output is a JSON array of the processes, each {"id", "name", "command", "running", "started_at", "timeout"} ` +
				`and, where they apply, "exit_code", "uid" and "seconds_left"; or the text "no background processes".`},
		{method: "POST", path: sandboxPath + "/processes", tag: tagProcesses, sub: subExec, verb: "create",
			calls: []call{{tool: baseline.ToolProcessStart, body: true}}, errs: bodyErrs,
			note: `output is the process's handle, one JSON line {"id", "pgid", "log", "timeout", "name"}; ` +
				`its id is the {id} of …/processes/{id}.`},
		{method: "GET", path: sandboxPath + "/processes/{id}/logs", tag: tagProcesses, sub: subExec, verb: "create",
			calls: []call{{tool: baseline.ToolProcessLogs, query: same("lines"), path: same("id"),
				params: func() any { return new(baseline.ProcessLogsParams) }}}, errs: callErrs,
			note: `An id the sandbox does not know answers exitCode 1 and "` + baseline.UnknownProcess + `<id>".`},
		{method: "DELETE", path: sandboxPath + "/processes/{id}", tag: tagProcesses, sub: subExec, verb: "create",
			calls: []call{{tool: baseline.ToolProcessStop, path: same("id"),
				params: func() any { return new(baseline.ProcessStopParams) }}}, errs: callErrs,
			note: `An id the sandbox does not know answers exitCode 1 and "` + baseline.UnknownProcess + `<id>".`},
		{method: "POST", anyMethod: true, path: sandboxPath + "/mcp", op: "mcp", tag: tagMCP,
			serve: func(s *Server) http.Handler { return s.mcp() }, in: inMCP, out: outMCP, errs: mcpErrs,
			summary: "The sandbox as an MCP server"},
		{method: "GET", path: sandboxPath + "/ports/{port}", op: "port_forward", tag: tagPorts, sub: subPortForward, verb: "create",
			serve: handle((*Server).port), out: outUpgrade, errs: portErrs,
			summary: "Forward a connection to a port of the sandbox",
			text: "One connection to a port on the sandbox's loopback, for a person who looks at what an agent built. " +
				"It is an HTTP/1.1 upgrade: after 101 Switching Protocols the connection is a TCP pipe to the port. " +
				"The sandbox stays awake while it is open. A server in the sandbox listens on 127.0.0.1 or 0.0.0.0. " +
				"kubectl sandbox port-forward does this."},
		{method: "POST", path: sandboxPath + "/expose", op: "expose_port", tag: tagPorts, sub: subExpose, verb: "create",
			serve: handle((*Server).expose), in: inPort, out: outExposed, errs: exposeErrs,
			text: exposeText,
			note: "It needs an installation that serves ports (--port-domain), and a sandbox whose exposeByCall is not Denied. " +
				"It wakes nothing."},
		{method: "DELETE", path: sandboxPath + "/expose/{port}", op: "unexpose_port", tag: tagPorts, sub: subExpose, verb: "create",
			serve: handle((*Server).unexpose), out: outExposed, errs: exposeErrs,
			text: unexposeText,
			note: "A port the sandbox's spec serves stays served."},
		{method: "GET", path: "/v1/tools", op: "tools", tag: tagMeta, token: noToken,
			serve: handle((*Server).listTools), out: outTools,
			summary: "The tools, their descriptions and schemas",
			text:    "FeOS's baseline as MCP's tools/list serves it, and expose_port and unexpose_port when the installation serves ports."},
		{method: "GET", path: "/v1/openapi.json", op: "openapi", tag: tagMeta, token: noToken,
			serve: serveDocument, out: outDocument,
			summary: "This document",
			text:    "The sandbox API's OpenAPI document, made from its routes."},
		{method: "GET", path: "/healthz", op: "healthz", tag: tagMeta, token: noToken,
			serve: func(*Server) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
			}, out: outEmpty,
			summary: "Whether the sandbox API serves"},
		{method: "POST", path: sink.Path, op: "service_certificate", tag: tagSink, token: sinkToken,
			serve: func(s *Server) http.Handler { return s.Sink }, in: inCSR, out: outCertificate, errs: sinkErrs,
			summary: "The installation's sink's certificate",
			text: fmt.Sprintf("For the installation's sink alone (ADR 0072): its service account's token for the audience %s, "+
				"and its signing request. The answer is its certificate, valid %d h, whose one URI is "+
				"spiffe://<trust domain>/sink/<name>, and the roots that verify the nodes' certificates. "+
				"An installation without a sink (--sink-service-account) does not serve the route.",
				sink.Audience, int(sink.TTL.Hours()))},
	}
}

// handle is a route's handler that is a method of the Server.
func handle(f func(*Server, http.ResponseWriter, *http.Request)) func(*Server) http.Handler {
	return func(s *Server) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { f(s, w, r) })
	}
}

// serveDocument serves the OpenAPI document, made once.
func serveDocument(*Server) http.Handler {
	doc, err := OpenAPI()
	if err != nil {
		err = fmt.Errorf("the OpenAPI document: %w", err)
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { writeError(w, http.StatusInternalServerError, err) })
	}
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(doc)
	})
}

// pattern is the route's pattern on the mux.
func (rt *route) pattern() string {
	if rt.anyMethod {
		return rt.path
	}
	return rt.method + " " + rt.path
}

// Handler is the sandbox API's HTTP handler.
func (srv *Server) Handler() http.Handler {
	mux, _ := srv.mux()
	return jsonErrors(mux)
}

// jsonErrors answers a request that no route takes as the routes answer
// their errors, {"error": "…"}: 404, or 405 with Allow, instead of
// net/http's text.
func jsonErrors(mux *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h, pattern := mux.Handler(r)
		if pattern != "" {
			mux.ServeHTTP(w, r)
			return
		}
		// The mux's own answer, of which the code and Allow are taken.
		own := &headerOnly{header: http.Header{}, code: http.StatusOK}
		h.ServeHTTP(own, r)
		switch own.code {
		case http.StatusNotFound:
			writeError(w, own.code, fmt.Errorf("no route %s %s", r.Method, r.URL.Path))
		case http.StatusMethodNotAllowed:
			allow := own.header.Get("Allow")
			w.Header().Set("Allow", allow)
			writeError(w, own.code, fmt.Errorf("%s takes %s, not %s", r.URL.Path, allow, r.Method))
		default:
			writeError(w, own.code, errors.New(http.StatusText(own.code)))
		}
	})
}

// headerOnly is a ResponseWriter that keeps the header and the code, and
// drops the body.
type headerOnly struct {
	header http.Header
	code   int
}

func (h *headerOnly) Header() http.Header         { return h.header }
func (h *headerOnly) Write(b []byte) (int, error) { return len(b), nil }
func (h *headerOnly) WriteHeader(code int)        { h.code = code }

// mux registers the routes, and returns the patterns it registered.
func (srv *Server) mux() (*http.ServeMux, []string) {
	srv.auth = &auth{kube: srv.Kube, audience: srv.Audience, callers: map[string]caller{}, rights: map[string]rightAnswer{}}
	if srv.WakeTimeout == 0 {
		srv.WakeTimeout = defaultWakeTimeout
	}
	rts := routes()
	srv.rights = rightsOf(rts)
	mux := http.NewServeMux()
	var patterns []string
	for i := range rts {
		rt := &rts[i]
		var h http.Handler
		if rt.serve != nil {
			h = rt.serve(srv)
		} else {
			h = srv.callRoute(rt)
		}
		if h == nil {
			continue
		}
		mux.Handle(rt.pattern(), h)
		patterns = append(patterns, rt.pattern())
	}
	return mux, patterns
}

// right is a right on a sandbox: sandboxes/<sub>, verb.
type right struct{ sub, verb string }

// need is the right a tool needs (ADR 0070): its route's.
func (srv *Server) need(tool string) (sub, verb string) {
	if r, ok := srv.rights[tool]; ok {
		return r.sub, r.verb
	}
	return subExec, "create"
}

// choose is the call of the route that the request's ?kind= names, the
// first when it names none of them.
func (rt *route) choose(r *http.Request) *call {
	if len(rt.calls) > 1 {
		kind := r.URL.Query().Get("kind")
		for i := range rt.calls {
			if rt.calls[i].kind == kind {
				return &rt.calls[i]
			}
		}
	}
	return &rt.calls[0]
}

// args makes the call's arguments from a request: the body first, then the
// query, then the path.
func (c *call) args(r *http.Request) (json.RawMessage, error) {
	if c.body && c.params == nil {
		return bodyArgs(r)
	}
	var p any
	if c.params != nil {
		p = c.params()
		if c.body {
			b, err := readBody(r, maxBody)
			if err != nil {
				return nil, err
			}
			if err := json.NewDecoder(bytes.NewReader(b)).Decode(p); err != nil {
				return nil, err
			}
		}
	}
	set := map[string]any{}
	q := r.URL.Query()
	for _, a := range c.query {
		switch kindOf(p, a.arg) {
		case reflect.Int:
			n, err := queryInt(r, a.name)
			if err != nil {
				return nil, err
			}
			set[a.arg] = n
		case reflect.Bool:
			v, _ := strconv.ParseBool(q.Get(a.name))
			set[a.arg] = v
		case reflect.String:
			set[a.arg] = q.Get(a.name)
		default:
			return nil, fmt.Errorf("%s takes no parameter %s from the query", c.tool, a.arg)
		}
	}
	for _, a := range c.path {
		if a.name == "path" {
			set[a.arg] = filePath(r)
		} else {
			set[a.arg] = r.PathValue(a.name)
		}
	}
	b, err := json.Marshal(set)
	if err != nil || p == nil {
		return b, err
	}
	if err := json.Unmarshal(b, p); err != nil {
		return nil, err
	}
	return json.Marshal(p)
}

// kindOf is the kind of the parameter arg of the parameters p, a pointer
// to a struct: what its value decodes into. reflect.Invalid when p has no
// such parameter.
func kindOf(p any, arg string) reflect.Kind {
	if p == nil {
		return reflect.Invalid
	}
	t := reflect.TypeOf(p).Elem()
	for i := range t.NumField() {
		if name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ","); name == arg {
			return t.Field(i).Type.Kind()
		}
	}
	return reflect.Invalid
}
