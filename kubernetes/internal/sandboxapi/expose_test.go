// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandboxapi

import (
	"context"
	"encoding/json"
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
	kubefake "k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	sandboxv1 "github.com/gardenlinux/feos/kubernetes/api/v1alpha1"
	"github.com/gardenlinux/feos/kubernetes/internal/sandbox"
)

// testServer is a sandbox API over a fake cluster with sandboxes
// ns/allowed and ns/denied, whose caller has every right but
// sandboxes/expose unless mayExpose.
func testServer(t *testing.T, mayExpose bool) *httptest.Server {
	t.Helper()
	scheme := runtime.NewScheme()
	_ = sandboxv1.AddToScheme(scheme)
	b := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&sandboxv1.Sandbox{})
	for name, v := range map[string]sandboxv1.ExposeByCall{"allowed": "", "denied": sandboxv1.ExposeByCallDenied} {
		s := &sandboxv1.Sandbox{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns"}}
		s.Spec.ExposeByCall = v
		s.Status.Phase = sandboxv1.PhaseRunning
		s.Status.Resolved = &sandboxv1.SandboxSpec{ExposeByCall: v}
		b = b.WithObjects(s)
	}
	c := b.Build()
	kc := kubefake.NewClientset()
	kc.PrependReactor("create", "tokenreviews", func(a ktesting.Action) (bool, runtime.Object, error) {
		tr := a.(ktesting.CreateAction).GetObject().(*authnv1.TokenReview)
		tr.Status = authnv1.TokenReviewStatus{Authenticated: true, User: authnv1.UserInfo{Username: "agent", UID: "1"}}
		return true, tr, nil
	})
	kc.PrependReactor("create", "subjectaccessreviews", func(a ktesting.Action) (bool, runtime.Object, error) {
		sar := a.(ktesting.CreateAction).GetObject().(*authzv1.SubjectAccessReview)
		sar.Status.Allowed = sar.Spec.ResourceAttributes.Subresource != subExpose || mayExpose
		return true, sar, nil
	})
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	api := &Server{Kube: kc, Audience: "sandbox.feos.neonephos.org", PortDomain: "ports.example", Log: log, Records: log,
		Sandboxes: &sandbox.Reconciler{C: c, API: c, PortDomain: "ports.example", SandboxAPIURL: "http://sandbox-api", Log: log}}
	srv := httptest.NewServer(api.Handler())
	t.Cleanup(srv.Close)
	return srv
}

type bearerRT struct{}

func (bearerRT) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer token")
	return http.DefaultTransport.RoundTrip(r)
}

func mcpTools(t *testing.T, srv *httptest.Server, name string) map[string]bool {
	t.Helper()
	ctx := context.Background()
	cl := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	cs, err := cl.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: srv.URL + "/v1/namespaces/ns/sandboxes/" + name + "/mcp", HTTPClient: &http.Client{Transport: bearerRT{}},
		DisableStandaloneSSE: true, MaxRetries: -1,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	res, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, tl := range res.Tools {
		out[tl.Name] = true
	}
	return out
}

func TestMCPOffersNoExposeToolsWhenDenied(t *testing.T) {
	srv := testServer(t, true)
	got := mcpTools(t, srv, "allowed")
	if !got["expose_port"] || !got["unexpose_port"] {
		t.Fatalf("Allowed, with sandboxes/expose: %v", got)
	}
	got = mcpTools(t, srv, "denied")
	if got["expose_port"] || got["unexpose_port"] {
		t.Fatalf("Denied offers the expose tools: %v", got)
	}
	if len(got) == 0 {
		t.Fatal("Denied offers no tool at all")
	}
	if got := mcpTools(t, testServer(t, false), "allowed"); got["expose_port"] {
		t.Fatalf("Allowed gives no right: %v", got)
	}
}

func exposeCall(t *testing.T, srv *httptest.Server, method, name, path, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(method, srv.URL+"/v1/namespaces/ns/sandboxes/"+name+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestExposeRouteRefusedWhenDenied(t *testing.T) {
	srv := testServer(t, true)
	for _, c := range []struct{ method, path, body string }{
		{http.MethodPost, "/expose", `{"port":8080}`},
		{http.MethodDelete, "/expose/8080", ""},
	} {
		code, body := exposeCall(t, srv, c.method, "denied", c.path, c.body)
		var e struct{ Error string }
		_ = json.Unmarshal([]byte(body), &e)
		if code != http.StatusConflict || !strings.Contains(e.Error, "exposeByCall: Denied") {
			t.Fatalf("%s %s on Denied: %d %s", c.method, c.path, code, body)
		}
	}
	code, body := exposeCall(t, srv, http.MethodPost, "allowed", "/expose", `{"port":8080}`)
	if code != http.StatusOK || !strings.Contains(body, "https://8080--allowed--ns.ports.example/") {
		t.Fatalf("POST on Allowed: %d %s", code, body)
	}
	// The right is checked first, as before.
	if code, body := exposeCall(t, testServer(t, false), http.MethodPost, "denied", "/expose", `{"port":8080}`); code != http.StatusForbidden {
		t.Fatalf("without sandboxes/expose: %d %s", code, body)
	}
}
