// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package admin

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

func TestInlineScripts(t *testing.T) {
	doc := "<!doctype html><script src=\"a.js\"></script><SCRIPT>one()</SCRIPT>\r\n" +
		"<!-- <script>commented()</script> -->" +
		"<script type=\"module\">\r\ntwo()\r\n</script >" +
		"<script data-x=\"a > src\">three(\"</scripts>\")</script>" +
		"<script src>none()</script><script type=module src=/b.js></script><scripted>no</scripted>"
	var got []string
	for _, s := range inlineScripts([]byte(doc)) {
		got = append(got, string(s))
	}
	want := []string{"one()", "\ntwo()\n", `three("</scripts>")`}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("inlineScripts = %q, want %q", got, want)
	}
}

// A page with inline scripts gets a CSP that allows them by their hashes;
// every other answer keeps the strict one.
func TestPageCSP(t *testing.T) {
	s := &Server{UI: fstest.MapFS{
		"index.html":                  {Data: []byte(`<html><script type="module" src="/assets/app.js"></script>`)},
		"docs/index.html":             {Data: []byte(`<html><script src="theme.js"></script>`)},
		"docs/sandbox-api/index.html": {Data: []byte("<html><script>\nrun()\n</script><script>more()</script>")},
	}, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	h, err := s.Handler(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	hash := func(script string) string {
		sum := sha256.Sum256([]byte(script))
		return "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
	}
	strict := csp("")
	if !strings.Contains(strict, "script-src 'self';") || !strings.Contains(strict, "default-src 'self';") {
		t.Fatalf("the strict CSP: %s", strict)
	}
	for _, c := range []struct {
		path, csp string
		code      int
	}{
		{"/docs/sandbox-api/", csp(hash("\nrun()\n") + " " + hash("more()")), 200},
		{"/docs/", strict, 200},
		{"/", strict, 200},
		{"/ns/a/sandboxes", strict, 200},
		{"/api/sandbox-api/openapi.json", strict, 404},
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, c.path, nil))
		if w.Code != c.code || w.Header().Get("Content-Security-Policy") != c.csp {
			t.Errorf("%s: %d, CSP %q; want %d, %q", c.path, w.Code, w.Header().Get("Content-Security-Policy"), c.code, c.csp)
		}
	}
	// The redirect to a page's directory keeps its query.
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/docs/sandbox-api?mcp=/x/mcp", nil))
	if w.Code != http.StatusMovedPermanently || w.Header().Get("Location") != "/docs/sandbox-api/?mcp=/x/mcp" {
		t.Errorf("the redirect: %d %q", w.Code, w.Header().Get("Location"))
	}
}

// The explorer as it is checked in: one inline script, so one hash, and the
// sandbox API's document with this backend as its one server.
func TestExplorer(t *testing.T) {
	page, err := os.ReadFile("../../docs/architecture/sandbox-api/index.html")
	if err != nil {
		t.Fatal(err)
	}
	if n := len(inlineScripts(page)); n != 1 {
		t.Errorf("the explorer has %d inline scripts, want 1", n)
	}
	for _, bad := range []string{" onclick=", " onload=", "javascript:"} {
		if strings.Contains(string(page), bad) {
			t.Errorf("the explorer has %q, which no hash allows", bad)
		}
	}
	orig, err := os.ReadFile("../../docs/architecture/sandbox-api.openapi.json")
	if err != nil {
		t.Fatal(err)
	}
	ex, err := newExplorer(fstest.MapFS{explorerSource: {Data: orig}})
	if err != nil {
		t.Fatal(err)
	}
	var a, b map[string]any
	if err := json.Unmarshal(orig, &a); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(ex.doc, &b); err != nil {
		t.Fatal(err)
	}
	servers, _ := b["servers"].([]any)
	if len(servers) != 1 || servers[0].(map[string]any)["url"] != explorerServer {
		t.Errorf("servers: %v", b["servers"])
	}
	delete(a, "servers")
	delete(b, "servers")
	if !reflect.DeepEqual(a, b) {
		t.Error("the explorer's document differs from the sandbox API's beyond its servers")
	}
	if !strings.HasPrefix(string(ex.doc), "{\n  \"openapi\":") {
		t.Errorf("the members lost their order: %.40s", ex.doc)
	}
	for _, r := range []string{"exec", "files", "mcp"} {
		if !ex.routes[r] {
			t.Errorf("the route %s is not passed", r)
		}
	}
	for _, r := range []string{"", "tools", "openapi.json", "service-certificates"} {
		if ex.routes[r] {
			t.Errorf("%q is passed as a sandbox's route", r)
		}
	}
}

// The pass-through: a session, the caller's own token, the sandbox's
// routes only; the answer streams.
func TestExplorerPassThrough(t *testing.T) {
	type seen struct{ path, query, auth, cookie, csrf string }
	got := make(chan seen, 10)
	release := make(chan struct{})
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- seen{r.URL.Path, r.URL.RawQuery, r.Header.Get("Authorization"), r.Header.Get("Cookie"), r.Header.Get(csrfHeader)}
		if strings.HasSuffix(r.URL.Path, "/mcp") {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{}}\n\n")
			w.(http.Flusher).Flush()
			select {
			case <-release:
			case <-r.Context().Done():
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"ok":true}`)
	}))
	defer api.Close()
	defer close(release)
	pool := x509.NewCertPool()
	pool.AddCert(api.Certificate())

	doc := `{"openapi":"3.1.0","servers":[{"url":"https://feos-sandbox-api.feos-system.svc"}],"paths":{` +
		`"/v1/namespaces/{namespace}/sandboxes/{name}/exec":{},"/v1/namespaces/{namespace}/sandboxes/{name}/files/{path}":{},` +
		`"/v1/namespaces/{namespace}/sandboxes/{name}/mcp":{},"/v1/tools":{}}}`
	s := &Server{UI: fstest.MapFS{"index.html": {Data: []byte("<html>")}, explorerSource: {Data: []byte(doc)}},
		SandboxAPIURL: api.URL, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	h, err := s.Handler(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	s.byID["sid"] = &session{id: "sid", expires: time.Now().Add(time.Hour),
		sandboxAPI: sandboxAPIState{cas: map[string]*x509.CertPool{"a": pool, "default": pool}}}
	admin := httptest.NewServer(h)
	defer admin.Close()

	call := func(method, path, auth string, signedIn bool) *http.Response {
		t.Helper()
		req, _ := http.NewRequest(method, admin.URL+path, strings.NewReader(`{"command":"true"}`))
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		if signedIn {
			req.AddCookie(&http.Cookie{Name: cookieName, Value: "sid"})
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	expect := func(res *http.Response, code int) {
		t.Helper()
		defer res.Body.Close()
		if res.StatusCode != code {
			b, _ := io.ReadAll(res.Body)
			t.Errorf("%s %s: %d %s, want %d", res.Request.Method, res.Request.URL.Path, res.StatusCode, b, code)
		}
	}
	const exec = "/api/sandbox-api/v1/namespaces/a/sandboxes/b/exec"
	expect(call("POST", exec, "Bearer tok", false), http.StatusUnauthorized)
	res := call("POST", exec, "", true)
	if res.Header.Get("WWW-Authenticate") == "" {
		t.Error("401 without WWW-Authenticate")
	}
	expect(res, http.StatusUnauthorized)
	expect(call("POST", exec, "Basic dTpw", true), http.StatusUnauthorized)
	expect(call("POST", "/api/sandbox-api/v1/namespaces/a/sandboxes/b/nope", "Bearer tok", true), http.StatusForbidden)
	expect(call("GET", "/api/sandbox-api/v1/namespaces/a/sandboxes/b/files/a..b", "Bearer tok", true), http.StatusForbidden)
	// Redirected into the UI's pattern, which wants its CSRF header.
	expect(call("GET", "/api/sandbox-api/v1/service-certificates", "Bearer tok", true), http.StatusForbidden)
	select {
	case g := <-got:
		t.Fatalf("a refused call reached the sandbox API: %+v", g)
	default:
	}

	res = call("POST", exec+"?x=1", "Bearer tok", true)
	if cc := res.Header.Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control %q", cc)
	}
	expect(res, http.StatusOK)
	if g := <-got; g != (seen{"/v1/namespaces/a/sandboxes/b/exec", "x=1", "Bearer tok", "", ""}) {
		t.Errorf("the sandbox API got %+v", g)
	}
	expect(call("GET", "/api/sandbox-api/v1/tools", "", true), http.StatusOK)
	if g := <-got; g != (seen{"/v1/tools", "", "", "", ""}) {
		t.Errorf("the sandbox API got %+v", g)
	}

	// The first event arrives while the sandbox API still answers.
	res = call("POST", "/api/sandbox-api/v1/namespaces/a/sandboxes/b/mcp", "Bearer tok", true)
	defer res.Body.Close()
	<-got
	line := make(chan string, 1)
	go func() {
		l, _ := bufio.NewReader(res.Body).ReadString('\n')
		line <- l
	}()
	select {
	case l := <-line:
		if l != "event: message\n" {
			t.Errorf("the stream's first line: %q", l)
		}
	case <-time.After(5 * time.Second):
		t.Error("the stream is held back")
	}

	// The document is everyone's, with this backend as its server.
	res = call("GET", "/api/sandbox-api/openapi.json", "", false)
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || !strings.Contains(string(b), `"url": "/api/sandbox-api"`) || strings.Contains(string(b), "feos-system.svc") {
		t.Errorf("the document: %d %s", res.StatusCode, b)
	}
}
