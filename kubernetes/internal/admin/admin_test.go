// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package admin

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"k8s.io/client-go/rest"
)

func TestAllowed(t *testing.T) {
	ok := []struct{ method, path, accept string }{
		{"GET", "/apis/sandbox.feos.neonephos.org/v1alpha1/sandboxes", ""},
		{"GET", "/api/v1/namespaces", ""},
		{"GET", "/api/v1/namespaces/a/secrets", "application/json"},
		{"GET", "/api/v1/namespaces/a/secrets/s", "application/json"},
		{"GET", "/api/v1/secrets", "application/json"},
		{"GET", "/api/v1/namespaces/secrets", ""},
		{"POST", "/api/v1/namespaces/a/secrets", ""},
		{"PUT", "/api/v1/namespaces/a/secrets/s", ""},
		{"PATCH", "/api/v1/namespaces/a/secrets/s", ""},
		{"DELETE", "/api/v1/namespaces/a/secrets/s", ""},
		{"POST", "/apis/sandbox.feos.neonephos.org/v1alpha1/namespaces/a/sandboxes", ""},
		{"DELETE", "/apis/sandbox.feos.neonephos.org/v1alpha1/namespaces/a/sandboxes/x", ""},
		{"PATCH", "/api/v1/nodes/n", ""},
		{"POST", "/api/v1/namespaces", ""},
		{"POST", "/api/v1/namespaces/a/serviceaccounts", ""},
		{"DELETE", "/api/v1/namespaces/a/serviceaccounts/agent", ""},
		{"POST", "/apis/rbac.authorization.k8s.io/v1/namespaces/a/rolebindings", ""},
		{"DELETE", "/apis/rbac.authorization.k8s.io/v1/namespaces/a/rolebindings/b", ""},
		{"POST", "/apis/authorization.k8s.io/v1/selfsubjectaccessreviews", ""},
	}
	for _, c := range ok {
		accept, err := allowed(c.method, c.path)
		if err != nil || accept != c.accept {
			t.Errorf("%s %s: %q, %v; want %q", c.method, c.path, accept, err, c.accept)
		}
	}
	refused := []struct{ method, path string }{
		{"POST", "/api/v1/namespaces/a/pods/p/exec"},
		{"GET", "/api/v1/namespaces/a/pods/p/exec"},
		{"GET", "/api/v1/namespaces/a/services/s/proxy/x"},
		{"GET", "/api/v1/namespaces/a/pods/p/portforward"},
		{"POST", "/api/v1/namespaces/a/secrets/s"},
		{"DELETE", "/api/v1/namespaces/a/secrets"},
		{"POST", "/api/v1/secrets"},
		{"DELETE", "/api/v1/secrets/s"},
		{"DELETE", "/api/v1/namespaces/a"},
		{"PUT", "/api/v1/namespaces/a/serviceaccounts/agent"},
		{"POST", "/api/v1/namespaces/a/serviceaccounts/agent/token"},
		{"POST", "/apis/rbac.authorization.k8s.io/v1/clusterrolebindings"},
		{"PATCH", "/api/v1/nodes/n/status"},
		{"POST", "/apis/apps/v1/namespaces/a/deployments"},
		{"GET", "/healthz"},
	}
	for _, c := range refused {
		if _, err := allowed(c.method, c.path); err == nil {
			t.Errorf("%s %s: passed", c.method, c.path)
		}
	}
}

func TestCheckRoleBinding(t *testing.T) {
	for body, want := range map[string]bool{
		`{"roleRef":{"apiGroup":"rbac.authorization.k8s.io","kind":"ClusterRole","name":"sandbox-editor"}}`:               true,
		`{"roleRef":{"apiGroup":"rbac.authorization.k8s.io","kind":"ClusterRole","name":"feos-sandboxes-secret-reader"}}`: true,
		`{"roleRef":{"apiGroup":"rbac.authorization.k8s.io","kind":"ClusterRole","name":"cluster-admin"}}`:                false,
		`{"roleRef":{"apiGroup":"rbac.authorization.k8s.io","kind":"Role","name":"sandbox-editor"}}`:                      false,
		`nope`: false,
	} {
		r := httptest.NewRequest("POST", "/", strings.NewReader(body))
		err := checkRoleBinding(r)
		if (err == nil) != want {
			t.Errorf("%s: %v", body, err)
		}
		if err == nil {
			if b, _ := io.ReadAll(r.Body); string(b) != body {
				t.Errorf("the body is not passed on: %q", b)
			}
		}
	}
}

func TestUsable(t *testing.T) {
	s := &Server{}
	kc := func(user string) []byte {
		return []byte(`apiVersion: v1
kind: Config
clusters:
- name: c
  cluster: {server: "https://k.example:6443"}
contexts:
- name: x
  context: {cluster: c, user: u}
current-context: x
users:
- name: u
  user:
` + user)
	}
	for user, ok := range map[string]bool{
		"    token: abc\n": true,
		"    exec: {apiVersion: client.authentication.k8s.io/v1beta1, command: aws}\n": false,
		"    tokenFile: /etc/shadow\n":                             false,
		"    client-certificate: /x.crt\n    client-key: /x.key\n": false,
		"    {}\n": false,
	} {
		cs, err := s.contexts(kc(user))
		if err != nil {
			t.Fatal(err)
		}
		if (cs[0].Problem == "") != ok {
			t.Errorf("%q: problem %q", user, cs[0].Problem)
		}
	}
	s.AllowedServers = []string{"https://other:6443"}
	if cs, _ := s.contexts(kc("    token: abc\n")); cs[0].Problem == "" {
		t.Error("a server not allowed passed")
	}
}

func TestGuards(t *testing.T) {
	s := &Server{UI: fstest.MapFS{"index.html": {Data: []byte("<html>")}}, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	h, err := s.Handler(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		method, path string
		header       bool
		code         int
	}{
		{"GET", "/", false, 200},
		{"GET", "/ns/a/sandboxes", false, 200},
		{"POST", "/", false, 405},
		{"GET", "/auth/session", false, 403},
		{"GET", "/auth/session", true, 401},
		{"GET", "/api/kube/api/v1/namespaces", true, 401},
		{"POST", "/api/sandbox-api/a/b/exec?sa=agent", true, 401},
		{"GET", "/api/nothing", true, 404},
	} {
		r := httptest.NewRequest(c.method, c.path, nil)
		if c.header {
			r.Header.Set(csrfHeader, "1")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != c.code {
			t.Errorf("%s %s: %d, want %d", c.method, c.path, w.Code, c.code)
		}
		if w.Header().Get("Content-Security-Policy") == "" {
			t.Errorf("%s %s: no CSP", c.method, c.path)
		}
	}
	_ = http.StatusOK
}

func TestSecretListRedacted(t *testing.T) {
	var gotAccept string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAccept = r.Header.Get("Accept")
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"kind":"SecretList","items":[{"metadata":{"name":"s","annotations":{"`+lastApplied+`":"{\"data\":{\"t\":\"c2VjcmV0\"}}","x":"y"}},`+
			`"type":"Opaque","data":{"t":"c2VjcmV0","u":"dg=="},"stringData":{"v":"w"}}]}`)
	}))
	defer api.Close()
	s := &Server{Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	sess := &session{cfg: &rest.Config{Host: api.URL}, transport: http.DefaultTransport}
	get := func(path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", "/api/kube"+path, nil)
		r.Header.Set("Accept", "application/json;as=Table;v=v1;g=meta.k8s.io")
		w := httptest.NewRecorder()
		s.handleKube(w, r, sess)
		return w
	}
	w := get("/api/v1/namespaces/a/secrets")
	body := w.Body.String()
	if w.Code != 200 || strings.Contains(body, "c2VjcmV0") || strings.Contains(body, "dg==") || strings.Contains(body, `"w"`) || strings.Contains(body, lastApplied) {
		t.Fatalf("a list of Secrets passed its values: %d %s", w.Code, body)
	}
	if !strings.Contains(body, `"t":""`) || !strings.Contains(body, `"u":""`) || !strings.Contains(body, `"x":"y"`) {
		t.Errorf("a list of Secrets lost its keys: %s", body)
	}
	if gotAccept != "application/json" {
		t.Errorf("Accept %q", gotAccept)
	}
	if w := get("/api/v1/namespaces/a/secrets?watch=1"); w.Code != http.StatusForbidden {
		t.Errorf("a watch of Secrets: %d", w.Code)
	}
	if w := get("/api/v1/namespaces/a/secrets/s"); !strings.Contains(w.Body.String(), "c2VjcmV0") {
		t.Errorf("a Secret's own GET lost its values: %s", w.Body.String())
	}
}

// A directory with an index, such as the architecture's /docs/, answers
// with its index; the UI's routes with the SPA's.
func TestUIDirectories(t *testing.T) {
	s := &Server{UI: fstest.MapFS{
		"index.html":           {Data: []byte("spa")},
		"docs/index.html":      {Data: []byte("docs")},
		"docs/figure.svg":      {Data: []byte("<svg/>")},
		"assets/app-1234.js":   {Data: []byte("js")},
		"empty/placeholder.md": {Data: []byte("x")},
	}}
	for _, c := range []struct {
		path string
		code int
		body string
		loc  string
	}{
		{"/", 200, "spa", ""},
		{"/ns/e2e6/sandboxes", 200, "spa", ""},
		{"/docs/", 200, "docs", ""},
		{"/docs", 301, "", "/docs/"},
		{"/docs/figure.svg", 200, "<svg/>", ""},
		{"/empty/", 200, "spa", ""},
		{"/assets/app-1234.js", 200, "js", ""},
	} {
		w := httptest.NewRecorder()
		s.handleUI(w, httptest.NewRequest(http.MethodGet, c.path, nil))
		if w.Code != c.code || (c.body != "" && w.Body.String() != c.body) || (c.loc != "" && w.Header().Get("Location") != c.loc) {
			t.Errorf("%s: %d %q (Location %q), want %d %q %q", c.path, w.Code, w.Body.String(), w.Header().Get("Location"), c.code, c.body, c.loc)
		}
	}
}

func TestServiceAccountOf(t *testing.T) {
	for user, want := range map[string][2]string{
		"system:serviceaccount:feos-operators:malte":             {"feos-operators", "malte"},
		"system:serviceaccount:kube-system:feos-sandboxes-admin": {"kube-system", "feos-sandboxes-admin"},
		"system:serviceaccount:a":                                {},
		"system:serviceaccount::b":                               {},
		"system:serviceaccount:a:b:c":                            {},
		"kubernetes-admin":                                       {},
		"arn:aws:iam::1:role/x":                                  {},
	} {
		ns, name, ok := serviceAccountOf(user)
		if ok != (want[0] != "") || ns+"/"+name != want[0]+"/"+want[1] && ok {
			t.Errorf("serviceAccountOf(%q) = %q, %q, %v; want %q", user, ns, name, ok, want)
		}
	}
}
