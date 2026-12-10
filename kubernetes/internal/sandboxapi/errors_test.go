// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandboxapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	authnv1 "k8s.io/api/authentication/v1"
	authzv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	kubefake "k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/gardenlinux/feos/go/baseline"
	sandboxv1 "github.com/gardenlinux/feos/kubernetes/api/v1alpha1"
	"github.com/gardenlinux/feos/kubernetes/internal/sandbox"
)

// How the fake cluster answers a review.
const (
	grants  = "grants"  // the token is taken, every right given
	refuses = "refuses" // the token is not taken
	fails   = "fails"   // the review's call fails
)

// reviewServer is a sandbox API whose cluster answers token reviews as
// tokens says and access reviews as access says, with a running sandbox
// ns/s.
func reviewServer(t *testing.T, tokens, access string) *Server {
	t.Helper()
	scheme := runtime.NewScheme()
	_ = sandboxv1.AddToScheme(scheme)
	s := &sandboxv1.Sandbox{ObjectMeta: metav1.ObjectMeta{Name: "s", Namespace: "ns"}}
	s.Status.Phase = sandboxv1.PhaseRunning
	s.Status.Resolved = &sandboxv1.SandboxSpec{}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&sandboxv1.Sandbox{}).WithObjects(s).Build()
	kc := kubefake.NewClientset()
	kc.PrependReactor("create", "tokenreviews", func(a ktesting.Action) (bool, runtime.Object, error) {
		if tokens == fails {
			return true, nil, errors.New("the API server is away")
		}
		tr := a.(ktesting.CreateAction).GetObject().(*authnv1.TokenReview)
		tr.Status = authnv1.TokenReviewStatus{Authenticated: tokens == grants, User: authnv1.UserInfo{Username: "agent", UID: "1"}}
		return true, tr, nil
	})
	kc.PrependReactor("create", "subjectaccessreviews", func(a ktesting.Action) (bool, runtime.Object, error) {
		if access == fails {
			return true, nil, errors.New("the API server is away")
		}
		sar := a.(ktesting.CreateAction).GetObject().(*authzv1.SubjectAccessReview)
		sar.Status.Allowed = true
		return true, sar, nil
	})
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	return &Server{Kube: kc, Audience: Audience, PortDomain: "ports.example", Log: log, Records: log,
		Sandboxes: &sandbox.Reconciler{C: c, API: c, PortDomain: "ports.example", SandboxAPIURL: "http://sandbox-api", Log: log}}
}

// serve is one request to h, with a token.
func serve(h http.Handler, method, path, body string, header ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer token")
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// errorOf is the error of a JSON answer; "" for none.
func errorOf(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("%d with Content-Type %q: %s", rec.Code, ct, rec.Body)
	}
	var e apiError
	if err := json.Unmarshal(rec.Body.Bytes(), &e); err != nil {
		t.Fatalf("%d %s: %v", rec.Code, rec.Body, err)
	}
	return e.Error
}

const sb = "/v1/namespaces/ns/sandboxes/s"

// mcpInitialize is the body of an MCP client's first request.
const mcpInitialize = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"0"}}}`

var mcpHeaders = []string{"Content-Type", "application/json", "Accept", "application/json, text/event-stream"}

func TestEvery401ChallengesAndAFailedTokenReviewIs502(t *testing.T) {
	for _, c := range []struct{ method, path, body string }{
		{"POST", sb + "/exec", `{"command":"true"}`},
		{"POST", sb + "/expose", `{"port":8080}`},
		{"DELETE", sb + "/expose/8080", ``},
		{"GET", sb + "/ports/8080", ``},
		{"POST", sb + "/mcp", mcpInitialize},
	} {
		h := reviewServer(t, refuses, grants).Handler()
		rec := serve(h, c.method, c.path, c.body, append([]string{"Upgrade", upgradeProtocol}, mcpHeaders...)...)
		if rec.Code != http.StatusUnauthorized || rec.Header().Get("WWW-Authenticate") != `Bearer realm="sandbox.feos.neonephos.org"` {
			t.Errorf("%s %s with a token refused: %d, WWW-Authenticate %q", c.method, c.path, rec.Code, rec.Header().Get("WWW-Authenticate"))
		}
		h = reviewServer(t, fails, grants).Handler()
		rec = serve(h, c.method, c.path, c.body, append([]string{"Upgrade", upgradeProtocol}, mcpHeaders...)...)
		if rec.Code != http.StatusBadGateway || !strings.Contains(errorOf(t, rec), "the token review failed") {
			t.Errorf("%s %s with a token review that fails: %d %s", c.method, c.path, rec.Code, rec.Body)
		}
	}
}

func TestAFailedAccessReviewIs502Everywhere(t *testing.T) {
	for _, c := range []struct{ method, path, body string }{
		{"POST", sb + "/exec", `{"command":"true"}`},
		{"GET", sb + "/files/etc/hosts", ``},
		{"POST", sb + "/expose", `{"port":8080}`},
		{"DELETE", sb + "/expose/8080", ``},
		{"GET", sb + "/ports/8080", ``},
		// The tools of initialize and tools/list: none is dropped silently.
		{"POST", sb + "/mcp", mcpInitialize},
	} {
		rec := serve(reviewServer(t, grants, fails).Handler(), c.method, c.path, c.body,
			append([]string{"Upgrade", upgradeProtocol}, mcpHeaders...)...)
		if rec.Code != http.StatusBadGateway || !strings.Contains(errorOf(t, rec), "the access review failed") {
			t.Errorf("%s %s with an access review that fails: %d %s", c.method, c.path, rec.Code, rec.Body)
		}
	}
}

// A tool call whose access review fails says so, rather than that the
// caller may not.
func TestAnMCPCallWhoseAccessReviewFailsSaysSo(t *testing.T) {
	srv := reviewServer(t, grants, fails)
	srv.Handler()
	mc := &mcpCall{key: types.NamespacedName{Namespace: "ns", Name: "s"}, caller: caller{user: authnv1.UserInfo{Username: "agent"}}}
	res, err := srv.mcpCall(context.Background(), mc, baseline.ToolBash, &mcp.CallToolRequest{})
	if err != nil {
		t.Fatal(err)
	}
	text := res.Content[0].(*mcp.TextContent).Text
	if !res.IsError || !strings.Contains(text, "the access review failed") || strings.Contains(text, "may not") {
		t.Fatalf("%v %q", res.IsError, text)
	}
}

func TestExposeOfASandboxThatIsNotThereIs404(t *testing.T) {
	h := reviewServer(t, grants, grants).Handler()
	for _, c := range []struct{ method, path, body string }{
		{"POST", "/v1/namespaces/ns/sandboxes/missing/expose", `{"port":8080}`},
		{"DELETE", "/v1/namespaces/ns/sandboxes/missing/expose/8080", ``},
	} {
		rec := serve(h, c.method, c.path, c.body)
		if rec.Code != http.StatusNotFound || errorOf(t, rec) != "no sandbox missing in ns" {
			t.Errorf("%s %s: %d %s", c.method, c.path, rec.Code, rec.Body)
		}
	}
}

// unsized is a body of n bytes whose length the request does not say.
func unsized(n int) io.Reader {
	return struct{ io.Reader }{io.LimitReader(zeros{}, int64(n))}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func TestTooLargeIs413AndMalformedIs400(t *testing.T) {
	h := reviewServer(t, grants, grants).Handler()
	limit := baseline.MaxGuestRequest
	for _, c := range []struct {
		name, method, path string
		body               io.Reader
		length             int64
		code               int
		text               string
	}{
		{"a file one write does not carry, by its length", "PUT", sb + "/files/big", nil, int64(limit) + 1, 413, "4032 KiB"},
		{"a file one write does not carry, as it is read", "PUT", sb + "/files/big", unsized(limit + 1), -1, 413, "4032 KiB"},
		{"a JSON body over 32 MiB", "POST", sb + "/exec", nil, maxBody + 1, 413, "larger than 32 MiB"},
		{"edits over 32 MiB", "PATCH", sb + "/files/f", nil, maxBody + 1, 413, "larger than 32 MiB"},
		{"an expose body over 4 KiB", "POST", sb + "/expose", unsized(maxExposeBody + 1), -1, 413, "larger than 4 KiB"},
		{"a body that is no JSON", "POST", sb + "/exec", strings.NewReader("nojson"), -1, 400, "the body is no JSON"},
		{"edits that are no JSON", "PATCH", sb + "/files/f", strings.NewReader("{"), -1, 400, "unexpected EOF"},
	} {
		body := c.body
		if body == nil {
			body = strings.NewReader("")
		}
		req := httptest.NewRequest(c.method, c.path, body)
		req.ContentLength = c.length
		req.Header.Set("Authorization", "Bearer token")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != c.code || !strings.Contains(errorOf(t, rec), c.text) {
			t.Errorf("%s: %d %s, want %d %q", c.name, rec.Code, rec.Body, c.code, c.text)
		}
	}
}

// Arguments larger than one call carries into the sandbox are 413, though
// baseline.Call refuses them as arguments (ArgError).
func TestTooLargeArgumentsAre413(t *testing.T) {
	srv := &Server{}
	for _, c := range []struct {
		err  error
		code int
	}{
		{&baseline.ArgError{Err: &baseline.TooLargeError{Tool: baseline.ToolBash}}, 413},
		{&baseline.ArgError{Err: &baseline.TooLargeError{Tool: baseline.ToolEdit}}, 413},
		{&baseline.TooLargeError{Tool: baseline.ToolWrite}, 413},
		{&baseline.ArgError{Err: errors.New("pattern is required")}, 400},
	} {
		rec := httptest.NewRecorder()
		srv.answer(rec, baseline.ToolBash, baseline.Result{}, c.err)
		if rec.Code != c.code {
			t.Errorf("%v: %d, want %d", c.err, rec.Code, c.code)
		}
	}
}

func TestTheRoutersOwnErrorsAreJSON(t *testing.T) {
	h := reviewServer(t, grants, grants).Handler()
	rec := serve(h, "GET", "/v1/nothing", "")
	if rec.Code != http.StatusNotFound || errorOf(t, rec) != "no route GET /v1/nothing" {
		t.Errorf("an unknown path: %d %s", rec.Code, rec.Body)
	}
	rec = serve(h, "DELETE", "/v1/tools", "")
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "GET, HEAD" || !strings.Contains(errorOf(t, rec), "not DELETE") {
		t.Errorf("a method the path does not take: %d %q %s", rec.Code, rec.Header().Get("Allow"), rec.Body)
	}
	// A route's own answer passes as it is.
	if rec := serve(h, "GET", "/healthz", ""); rec.Code != http.StatusOK {
		t.Errorf("/healthz: %d", rec.Code)
	}
}
