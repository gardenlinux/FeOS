// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	fapi "github.com/gardenlinux/feos/go/ferun/api"

	"github.com/gardenlinux/feos/go/internal/store"
)

// personToken is the access token that the app of integration name got
// with sub's sign-in, with scopes.
func (w *peopleWorld) personToken(name, sub string, scopes ...string) string {
	return w.p.AccessToken(sub, map[string]any{"aud": testPublicURL, "client_id": "client-" + name, "scp": scopes})
}

// A person's access token opens the routes that state its scope and no
// other, in a project that lets the app's integration in, with the
// person's own role; what the integration may do alone does not change.
func TestPersonTokenBounds(t *testing.T) {
	t.Parallel()
	w := newPeopleWorld(t, envOptions{})
	e := w.e
	own := w.integration(t, "fecode", store.Grant{Role: "read"})
	w.integration(t, "outside")
	w.providerPerson(t, "ann", store.Grant{Role: "admin"})
	w.providerPerson(t, "wil", store.Grant{Role: "write"})
	w.providerPerson(t, "eve")
	do := func(tok, method, path string, body any) *httptest.ResponseRecorder {
		return e.serve(asIntegration(method, path, tok, testProject, "", body))
	}
	const invitations = "/api/v1/project/invitations"
	members := w.personToken("fecode", "ann", scopeAppMembers)
	for _, c := range []struct {
		name, tok, method, path string
		body                    any
		status                  int
		code                    string
	}{
		{"an admin's", members, "GET", invitations, nil, http.StatusOK, ""},
		{"a writer invites", w.personToken("fecode", "wil", scopeAppMembers), "POST", invitations,
			map[string]string{"role": "read"}, http.StatusForbidden, "role_required"},
		{"a person of no role", w.personToken("fecode", "eve", scopeAppMembers), "GET", invitations, nil, http.StatusNotFound, ""},
		{"a person FeRun does not know", w.personToken("fecode", "nobody", scopeAppMembers), "GET", invitations, nil,
			http.StatusForbidden, codePersonUnknown},
		{"the other scope", w.personToken("fecode", "ann", scopeAppProjects), "GET", invitations, nil, http.StatusForbidden,
			codeScopeRequired},
		{"no scope", w.personToken("fecode", "ann"), "GET", invitations, nil, http.StatusForbidden, codeScopeRequired},
		{"an app the project does not let in", w.personToken("outside", "ann", scopeAppMembers), "GET", invitations, nil,
			http.StatusNotFound, ""},
		{"no registered app", w.personToken("stranger", "ann", scopeAppMembers), "GET", invitations, nil,
			http.StatusUnauthorized, codeUnknownIntegration},
		{"another audience", w.p.AccessToken("ann", map[string]any{"aud": "https://other.example", "client_id": "client-fecode",
			"scp": []string{scopeAppMembers}}),
			"GET", invitations, nil, http.StatusUnauthorized, codeTokenRefused},
		// No route without a scope takes it: not the project's own, not its
		// tokens, not a person's other pages, not the operators'.
		{"the project", members, "GET", "/api/v1/project", nil, http.StatusUnauthorized, codeTokenRefused},
		{"a project token", members, "POST", "/api/v1/project/tokens", map[string]string{"role": "admin"},
			http.StatusUnauthorized, codeTokenRefused},
		{"the environments", members, "GET", "/api/v1/environments", nil, http.StatusUnauthorized, codeTokenRefused},
		{"the accounts", members, "GET", "/api/v1/accounts", nil, http.StatusForbidden, codeIntegrationRefused},
		{"making a project with the members' scope", members, "POST", "/api/v1/projects", map[string]string{"name": "p1"},
			http.StatusForbidden, codeScopeRequired},
		// The integration alone still changes nobody and makes nothing.
		{"the integration invites", own, "POST", invitations, map[string]string{"role": "read"}, http.StatusForbidden,
			codeIntegrationRefused},
		{"the integration makes a project", own, "POST", "/api/v1/projects", map[string]string{"name": "p1"}, http.StatusForbidden,
			codeIntegrationRefused},
	} {
		resp := do(c.tok, c.method, c.path, c.body)
		if resp.Code != c.status || (c.code != "" && codeOf(t, resp) != c.code) {
			t.Errorf("%s: %d %s, want %d %s", c.name, resp.Code, resp.Body, c.status, c.code)
		}
	}
	// The person's name beside their token would be two answers to who asks.
	expect(t, e.serve(asIntegration("GET", invitations, members, testProject, "wil", nil)), http.StatusBadRequest, "")

	// The integration disabled, its app opens nothing; nor does the token
	// of a disabled person.
	expect(t, e.do("POST", "/api/v1/admin/integrations/fecode/disable", adminAuth(), nil), http.StatusOK, "")
	if resp := do(members, "GET", invitations, nil); resp.Code != http.StatusForbidden || codeOf(t, resp) != codeAppRefused {
		t.Errorf("disabled integration: %d %s", resp.Code, resp.Body)
	}
	expect(t, e.do("POST", "/api/v1/admin/integrations/fecode/enable", adminAuth(), nil), http.StatusOK, "")
	expect(t, e.do("POST", "/api/v1/admin/people/"+w.persons["ann"].String()+"/disable", adminAuth(), nil), http.StatusOK, "")
	if resp := do(members, "GET", invitations, nil); resp.Code != http.StatusForbidden || codeOf(t, resp) != codePersonUnknown {
		t.Errorf("disabled person: %d %s", resp.Code, resp.Body)
	}
}

// Through an app a person makes a project that lets the app's integration
// in as it is made, lets it into one they are admin of, and reads both.
func TestPersonTokenProjects(t *testing.T) {
	t.Parallel()
	w := newPeopleWorld(t, envOptions{})
	e := w.e
	own := w.integration(t, "fecode")
	w.integration(t, "other")
	w.providerPerson(t, "ann", store.Grant{Role: "admin"})
	w.providerPerson(t, "wil", store.Grant{Role: "write"})
	ann := w.personToken("fecode", "ann", scopeAppProjects, scopeAppMembers)
	do := func(tok, method, path, project string, body any) *httptest.ResponseRecorder {
		return e.serve(asIntegration(method, path, tok, project, "", body))
	}

	expect(t, do(ann, "POST", "/api/v1/projects", "", map[string]string{"name": "shop", "integrationRole": "owner"}),
		http.StatusBadRequest, "")
	expect(t, do(ann, "POST", "/api/v1/projects", "", map[string]string{"name": "shop", "integrationRole": "admin"}),
		http.StatusCreated, "")
	expect(t, do(own, "GET", "/api/v1/project", "shop", nil), http.StatusOK, "")
	ctx := context.Background()
	via := "integration:"
	ms, err := e.st.ListMembers(ctx, "shop")
	if err != nil || len(ms) != 1 || ms[0].Sub != "ann" || ms[0].Grants[0].Role != "admin" ||
		!strings.HasPrefix(ms[0].Grants[0].MadeBy, via) || !strings.HasSuffix(ms[0].Grants[0].MadeBy, "/person:"+ms[0].ID.String()) {
		t.Fatalf("members %+v %v", ms, err)
	}
	// Without a role it is a project the app is not in; a session names
	// none.
	expect(t, do(ann, "POST", "/api/v1/projects", "", map[string]string{"name": "alone"}), http.StatusCreated, "")
	expect(t, do(own, "GET", "/api/v1/project", "alone", nil), http.StatusNotFound, "")
	cookie := w.person(t, "ses", false)
	expect(t, e.serve(asSession("POST", "/api/v1/projects", cookie, map[string]string{"name": "s1", "integrationRole": "admin"})),
		http.StatusBadRequest, "")

	// What the person has, and where the app is in.
	resp := e.do("GET", "/auth/me", bearerOf(ann), nil)
	expect(t, resp, http.StatusOK, "")
	me := decode[fapi.Me](t, resp)
	in := map[string]string{}
	for _, p := range me.Projects {
		in[p.Project] = p.Role + "/" + p.IntegrationRole
	}
	if me.Kind != "person" || me.Sub != "ann" || me.Integration == nil || me.Integration.Name != "fecode" || len(me.Accounts) != 1 ||
		len(in) != 3 || in["shop"] != "admin/admin" || in["alone"] != "admin/" || in[testProject] != "admin/" {
		t.Fatalf("me %s", resp.Body)
	}

	// An admin lets the app's own integration in, and no other one; a
	// writer lets none in.
	grant := func(tok, integration, project string) *httptest.ResponseRecorder {
		return do(tok, "PUT", "/api/v1/project/integrations/"+integration+"/grants", project, map[string]string{"role": "admin"})
	}
	if resp := grant(ann, "other", "alone"); resp.Code != http.StatusForbidden || codeOf(t, resp) != codeAppRefused {
		t.Fatalf("another integration: %d %s", resp.Code, resp.Body)
	}
	expect(t, grant(w.personToken("fecode", "wil", scopeAppProjects), "fecode", testProject), http.StatusForbidden, "")
	expect(t, grant(ann, "fecode", "alone"), http.StatusOK, "")
	expect(t, do(own, "GET", "/api/v1/project", "alone", nil), http.StatusOK, "")
}

// An app's people page: a grant changed and taken, an invitation that
// leads on to the app, and to nowhere else.
func TestPersonTokenMembers(t *testing.T) {
	t.Parallel()
	w := newPeopleWorld(t, envOptions{})
	e := w.e
	w.integration(t, "fecode", store.Grant{Role: "write"})
	w.providerPerson(t, "ann", store.Grant{Role: "admin"})
	wil := w.providerPerson(t, "wil", store.Grant{Role: "write"})
	ann := w.personToken("fecode", "ann", scopeAppMembers)
	do := func(method, path string, body any) *httptest.ResponseRecorder {
		return e.serve(asIntegration(method, path, ann, testProject, "", body))
	}
	grants := "/api/v1/project/members/" + wil.String() + "/grants"
	expect(t, do("PUT", grants, map[string]string{"role": "read"}), http.StatusOK, "")
	expect(t, do("DELETE", grants, nil), http.StatusOK, `{"deleted":true}`+"\n")
	// The last admin stays, through an app too.
	both := w.personToken("fecode", "ann", scopeAppProjects, scopeAppMembers)
	expect(t, e.serve(asIntegration("POST", "/api/v1/projects", both, "", "", map[string]string{"name": "solo", "integrationRole": "write"})),
		http.StatusCreated, "")
	if resp := e.serve(asIntegration("POST", "/api/v1/project/leave", both, "solo", "", nil)); resp.Code != http.StatusConflict ||
		codeOf(t, resp) != CodeLastAdmin {
		t.Fatalf("the last admin: %d %s", resp.Code, resp.Body)
	}

	invite := func(page string) *httptest.ResponseRecorder {
		return do("POST", "/api/v1/project/invitations", map[string]string{"role": "write", "continue": page})
	}
	for _, bad := range []string{"https://evil.example.test/p", "http://fecode.example.test/p", "//fecode.example.test/p", "/p/acme",
		"https://a@fecode.example.test/p", "https://fecode.example.test.evil.test/p"} {
		if resp := invite(bad); resp.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", bad, resp.Code, resp.Body)
		}
	}
	const page = "https://fecode.example.test/p/acme"
	resp := invite(page)
	expect(t, resp, http.StatusCreated, "")
	inv := decode[struct{ Token, Continue string }](t, resp)
	if inv.Continue != page {
		t.Fatalf("invitation %s", resp.Body)
	}
	bob := w.person(t, "bob", false)
	resp = e.serve(asSession("GET", "/api/v1/invitations/"+inv.Token, bob, nil))
	if decode[struct{ Continue string }](t, resp).Continue != page {
		t.Fatalf("preview %s", resp.Body)
	}
	resp = e.serve(asSession("POST", "/api/v1/invitations/"+inv.Token+"/accept", bob, nil))
	expect(t, resp, http.StatusOK, "")
	if decode[struct{ Continue string }](t, resp).Continue != page {
		t.Fatalf("accepted %s", resp.Body)
	}
	// The console's invitation leads nowhere.
	admin := w.person(t, "adm", false, store.Grant{Role: "admin"})
	expect(t, e.serve(asSession("POST", "/api/v1/project/invitations", admin, map[string]string{"role": "read", "continue": page})),
		http.StatusBadRequest, "")
}
