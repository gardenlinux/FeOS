// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandboxapi

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/gardenlinux/feos/go/baseline"
)

// checkedIn is the copy of the document the architecture pages serve.
const checkedIn = "../../docs/architecture/sandbox-api.openapi.json"

func TestTheCheckedInDocumentIsWhatTheRoutesMake(t *testing.T) {
	doc, err := OpenAPI()
	if err != nil {
		t.Fatal(err)
	}
	file, err := os.ReadFile(checkedIn)
	if err != nil {
		t.Fatalf("%v: run make -C kubernetes openapi", err)
	}
	if !bytes.Equal(file, doc) {
		t.Fatal("docs/architecture/sandbox-api.openapi.json is not what the sandbox API's routes make: run make -C kubernetes openapi")
	}
}

func TestTheDocumentIsServedAsMade(t *testing.T) {
	doc, err := OpenAPI()
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := httptest.NewServer((&Server{Log: log, Records: log}).Handler())
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/v1/openapi.json")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "application/json" || !bytes.Equal(b, doc) {
		t.Fatalf("GET /v1/openapi.json without a token: %d %s, %d bytes", resp.StatusCode, resp.Header.Get("Content-Type"), len(b))
	}
}

// samples are values of the paths' parameters.
var samples = strings.NewReplacer("{namespace}", "ns", "{name}", "sandbox", "{path}", "etc/hosts", "{id}", "p-1", "{port}", "8080")

// Every route on the mux is an operation of the document, and every
// operation is a route on the mux.
func TestEveryRouteIsInTheDocumentAndViceVersa(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := &Server{Log: log, Records: log, PortDomain: "ports.example", Sink: http.NotFoundHandler()}
	mux, patterns := srv.mux()
	doc, err := OpenAPI()
	if err != nil {
		t.Fatal(err)
	}
	var d struct {
		Paths map[string]map[string]struct {
			OperationID string `json:"operationId"`
		}
	}
	if err := json.Unmarshal(doc, &d); err != nil {
		t.Fatal(err)
	}
	served := map[string]bool{}
	ids := map[string]bool{}
	for path, item := range d.Paths {
		for method, op := range item {
			if ids[op.OperationID] {
				t.Errorf("two operations %s", op.OperationID)
			}
			ids[op.OperationID] = true
			req := httptest.NewRequest(strings.ToUpper(method), samples.Replace(path), nil)
			_, pattern := mux.Handler(req)
			if pattern == "" {
				t.Errorf("%s %s (%s) is no route of the mux", strings.ToUpper(method), path, op.OperationID)
				continue
			}
			served[pattern] = true
		}
	}
	for _, p := range patterns {
		if !served[p] {
			t.Errorf("the route %s is no operation of the document", p)
		}
	}
	if len(patterns) != len(ids) {
		t.Errorf("%d routes, %d operations", len(patterns), len(ids))
	}
}

// The MCP server asks for the rights the routes need, which they always
// were (ADR 0070).
func TestEveryToolHasARouteWithItsRight(t *testing.T) {
	srv := &Server{}
	srv.mux()
	want := map[string]right{
		baseline.ToolRead: {subFiles, "get"}, baseline.ToolLs: {subFiles, "get"}, baseline.ToolRg: {subFiles, "get"}, baseline.ToolFd: {subFiles, "get"},
		baseline.ToolWrite: {subFiles, "update"}, baseline.ToolEdit: {subFiles, "update"},
	}
	for _, s := range baseline.Specs() {
		if _, ok := srv.rights[s.Name]; !ok {
			t.Errorf("%s has no route", s.Name)
		}
		w, ok := want[s.Name]
		if !ok {
			w = right{subExec, "create"}
		}
		if sub, verb := srv.need(s.Name); sub != w.sub || verb != w.verb {
			t.Errorf("%s needs %s on sandboxes/%s, want %s on sandboxes/%s", s.Name, verb, sub, w.verb, w.sub)
		}
	}
}

// A call's arguments come from where the table says, as its tool's own
// parameters encode them.
func TestRoutesMakeTheirToolsArguments(t *testing.T) {
	b := "/v1/namespaces/ns/sandboxes/s"
	for _, c := range []struct {
		method, url, body string
		tool, args, err   string
	}{
		{"POST", b + "/exec", `{"command":"ls","timeout":5}`, "bash", `{"command":"ls","timeout":5}`, ""},
		{"POST", b + "/exec", ``, "bash", `{}`, ""},
		{"POST", b + "/exec", `nojson`, "bash", ``, "the body is no JSON"},
		{"GET", b + "/files/etc/hosts?offset=2&limit=3", ``, "read", `{"path":"/etc/hosts","offset":2,"limit":3}`, ""},
		{"GET", b + "/files/etc/hosts", ``, "read", `{"path":"/etc/hosts","offset":0,"limit":0}`, ""},
		{"GET", b + "/files/etc/hosts?offset=-1&limit=x", ``, "read", ``, "offset must be a number that is not negative"},
		{"GET", b + "/files/etc/hosts?offset=1&limit=x", ``, "read", ``, "limit must be a number that is not negative"},
		{"GET", b + "/files/etc%2Fhosts", ``, "read", `{"path":"/etc/hosts","offset":0,"limit":0}`, ""},
		{"PATCH", b + "/files/a/b.txt", `{"edits":[{"old":"a","new":"b"}],"path":"/x","extra":1}`, "edit", `{"path":"/a/b.txt","edits":[{"old":"a","new":"b"}]}`, ""},
		{"PATCH", b + "/files/a/b.txt", `[]`, "edit", ``, "json: cannot unmarshal array into Go value of type baseline.EditParams"},
		{"PATCH", b + "/files/a/b.txt", `{"edits":3}`, "edit", ``, "json: cannot unmarshal number into Go struct field EditParams.edits of type []baseline.EditOp"},
		{"PATCH", b + "/files/a/b.txt", ``, "edit", ``, "EOF"},
		{"GET", b + "/dirs/", ``, "ls", `{"path":"/","limit":0}`, ""},
		{"GET", b + "/dirs/work?limit=7", ``, "ls", `{"path":"/work","limit":7}`, ""},
		{"GET", b + "/search?q=func+main&path=src&glob=*.go&ignoreCase=true&literal=1&context=2&limit=9", ``, "rg",
			`{"pattern":"func main","path":"src","glob":"*.go","ignoreCase":true,"literal":true,"context":2,"limit":9}`, ""},
		{"GET", b + "/search?kind=content&q=x", ``, "rg",
			`{"pattern":"x","path":"","glob":"","ignoreCase":false,"literal":false,"context":0,"limit":0}`, ""},
		{"GET", b + "/search?kind=other&q=x&ignoreCase=yes", ``, "rg",
			`{"pattern":"x","path":"","glob":"","ignoreCase":false,"literal":false,"context":0,"limit":0}`, ""},
		{"GET", b + "/search?kind=name&q=main&glob=true&limit=4&context=x", ``, "fd", `{"pattern":"main","path":"","glob":true,"limit":4}`, ""},
		{"GET", b + "/search?q=x&limit=-1", ``, "rg", ``, "limit must be a number that is not negative"},
		{"POST", b + "/fetch", `{"url":"https://example.com"}`, "webfetch", `{"url":"https://example.com"}`, ""},
		{"GET", b + "/processes", ``, "process_list", `{}`, ""},
		{"POST", b + "/processes", `{"command":"sleep 9","timeout":0}`, "process_start", `{"command":"sleep 9","timeout":0}`, ""},
		{"GET", b + "/processes/p-1/logs?lines=5", ``, "process_logs", `{"id":"p-1","lines":5}`, ""},
		{"GET", b + "/processes/p-1/logs?lines=-5", ``, "process_logs", ``, "lines must be a number that is not negative"},
		{"DELETE", b + "/processes/p-1", ``, "process_stop", `{"id":"p-1"}`, ""},
	} {
		mux := http.NewServeMux()
		var tool, args, errText string
		for _, rt := range routes() {
			if len(rt.calls) == 0 || rt.serve != nil {
				continue
			}
			mux.HandleFunc(rt.pattern(), func(_ http.ResponseWriter, r *http.Request) {
				call := rt.choose(r)
				a, err := call.args(r)
				tool, args = call.tool, string(a)
				if err != nil {
					errText = err.Error()
				}
			})
		}
		mux.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(c.method, c.url, strings.NewReader(c.body)))
		if tool != c.tool || args != c.args || errText != c.err {
			t.Errorf("%s %s %s: %s %s %q, want %s %s %q", c.method, c.url, c.body, tool, args, errText, c.tool, c.args, c.err)
		}
	}
}

// Every argument a route takes from its request is a parameter of its
// tool's, and a body with arguments from the path is made into them.
func TestCallsTakeTheirToolsParameters(t *testing.T) {
	for _, rt := range routes() {
		for _, c := range rt.calls {
			if c.params == nil {
				if len(c.query) > 0 || (c.body && len(c.path) > 0) {
					t.Errorf("%s: %s takes arguments from the request without its parameters", rt.pattern(), c.tool)
				}
				continue
			}
			p := c.params()
			for _, a := range append(append([]param(nil), c.query...), c.path...) {
				if kindOf(p, a.arg) == reflect.Invalid {
					t.Errorf("%s: %s has no parameter %s", rt.pattern(), c.tool, a.arg)
				}
			}
		}
	}
}
