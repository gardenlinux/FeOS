// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/gardenlinux/feos/go/internal/mail"
	"github.com/gardenlinux/feos/go/internal/oidc"
	"github.com/gardenlinux/feos/go/internal/oidc/oidctest"
	"github.com/gardenlinux/feos/go/internal/store"
)

// fakeMailer keeps the mails it is given; err fails them.
type fakeMailer struct {
	mu   sync.Mutex
	sent []mail.Message
	err  error
}

func (f *fakeMailer) Send(_ context.Context, m mail.Message) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	f.sent = append(f.sent, m)
	return nil
}

func (f *fakeMailer) last(t *testing.T) mail.Message {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.sent) == 0 {
		t.Fatal("no mail was sent")
	}
	return f.sent[len(f.sent)-1]
}

var inviteLinkRE = regexp.MustCompile(`/invite/([A-Za-z0-9_-]+)`)

// mailedToken is the invitation's secret in a mail's link.
func mailedToken(t *testing.T, m mail.Message) string {
	t.Helper()
	sub := inviteLinkRE.FindStringSubmatch(m.Text)
	if sub == nil || !strings.Contains(m.HTML, testPublicURL+"/invite/"+sub[1]) {
		t.Fatalf("no link in the mail:\n%s", m.Text)
	}
	return sub[1]
}

// testInvitation stores an open invitation to read testProject, mailed to
// email ("" for none), and returns its secret.
func testInvitation(t *testing.T, e *env, email string) string {
	t.Helper()
	secret, hash, err := mintProjectToken()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.InsertInvitation(context.Background(), store.Invitation{Hash: hash, ProjectID: testProject,
		Role: "read", MadeBy: "test", Email: email}, invitationTTL); err != nil {
		t.Fatal(err)
	}
	return secret
}

// An invitation with an address is mailed there (ADR 0067): the answer
// holds no secret, the mail holds the link, the list names the address;
// an address that is not one is 400, a FeRun without mail 409, and a mail
// that does not go out 502 with the invitation gone.
func TestInvitationByMail(t *testing.T) {
	t.Parallel()
	w := newPeopleWorld(t, envOptions{publicURL: testPublicURL})
	e := w.e
	ta := w.person(t, "ta", false, store.Grant{Role: "admin"})
	invite := func(body map[string]string) *httptest.ResponseRecorder {
		return e.serve(as(ta, testProject, "POST", "/api/v1/project/invitations", body))
	}
	list := func() []invitationView {
		resp := e.serve(as(ta, testProject, "GET", "/api/v1/project/invitations", nil))
		expect(t, resp, http.StatusOK, "")
		return decode[struct{ Invitations []invitationView }](t, resp).Invitations
	}

	expect(t, invite(map[string]string{"role": "write", "email": "ann@example.com"}), http.StatusConflict,
		errBody("this FeRun sends no mail (no --mail-smtp-host): invite without an address and pass the link on"))

	m := &fakeMailer{}
	e.srv.cfg.Mailer = m
	for _, bad := range []string{"ann", "Ann <ann@example.com>", "a@b.c, d@e.f"} {
		if resp := invite(map[string]string{"role": "write", "email": bad}); resp.Code != http.StatusBadRequest {
			t.Fatalf("%q: %d %s", bad, resp.Code, resp.Body.String())
		}
	}
	resp := invite(map[string]string{"role": "write", "email": " Ann@Example.COM "})
	expect(t, resp, http.StatusCreated, "")
	var raw map[string]any
	if err := json.Unmarshal(resp.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	if raw["email"] != "Ann@example.com" || raw["token"] != nil || raw["url"] != nil || raw["role"] != "write" {
		t.Fatalf("answer %v", raw)
	}
	sent := m.last(t)
	if sent.To != "Ann@example.com" || sent.Subject != "ta invited you to acme on FeRun" ||
		!strings.Contains(sent.Text, "the project acme on FeRun, as write") {
		t.Fatalf("mail %q %q\n%s", sent.To, sent.Subject, sent.Text)
	}
	tok := mailedToken(t, sent)
	if store.HashToken(tok) != raw["id"] {
		t.Fatalf("the mail's link is not the invitation's")
	}
	if l := list(); len(l) != 1 || l[0].Email != "Ann@example.com" {
		t.Fatalf("list %+v", l)
	}
	// The link works as any invitation's.
	n := w.person(t, "n", false)
	expect(t, e.serve(as(n, "", "POST", "/api/v1/invitations/"+tok+"/accept", nil)), http.StatusOK,
		`{"project":"acme","role":"write"}`+"\n")

	// Without an address: the link as before.
	resp = invite(map[string]string{"role": "read"})
	expect(t, resp, http.StatusCreated, "")
	if c := decode[struct{ Token, URL, Email string }](t, resp); c.Token == "" || c.Email != "" {
		t.Fatalf("link invitation %+v", c)
	}

	// A mail that does not go out: 502, and the invitation is gone.
	m.err = errors.New("550 no")
	expect(t, invite(map[string]string{"role": "read", "email": "bob@example.com"}), http.StatusBadGateway,
		errBody("the invitation's mail to bob@example.com did not go out; try again later"))
	for _, i := range list() {
		if i.Email == "bob@example.com" {
			t.Fatalf("the unmailed invitation stayed: %+v", i)
		}
	}
	m.err = nil

	// An operator's invitation to the account default is to FeRun itself.
	op := w.person(t, "op", true)
	resp = e.serve(as(op, "", "POST", "/api/v1/accounts/"+store.DefaultAccount+"/invitations",
		map[string]string{"role": "member", "email": "carol@example.com"}))
	expect(t, resp, http.StatusCreated, "")
	if sent := m.last(t); sent.To != "carol@example.com" || !strings.Contains(sent.Text, "op has invited you to FeRun.") ||
		sent.Subject != "op invited you to FeRun" {
		t.Fatalf("account mail %q %q\n%s", sent.To, sent.Subject, sent.Text)
	}
}

// People join FeRun by invitation (ADR 0067): someone FeRun does not know
// is refused without one, and becomes a person when their sign-in began
// on an open invitation's page; an invitation mailed to an address signs
// in as it; an expired one admits nobody.
func TestSignInByInvitation(t *testing.T) {
	t.Parallel()
	p := oidctest.New(t, oidc.AlgRS256)
	a, b := oidcEnvs(t, p, false)
	bob := oidctest.UserClaims()

	refused := func(next string) {
		t.Helper()
		loc, lc := login(t, a, next)
		w := callback(t, b, loc, p.Issue(loc, bob), lc)
		expect(t, w, http.StatusForbidden, "")
		if !strings.Contains(w.Body.String(), "FeRun is by invitation") || cookieNamed(w, cookieSession) != nil {
			t.Fatalf("refusal: %s", w.Body.String())
		}
		if _, err := a.st.PersonBySubject(context.Background(), p.Issuer, bob["sub"].(string)); !isNoRow(err) {
			t.Fatalf("a person was recorded: %v", err)
		}
	}
	refused("/")
	refused("/invite/nope")
	var n int
	if err := a.st.Q().QueryRow(context.Background(),
		"SELECT count(*) FROM activity WHERE kind = 'sign_in_refused'").Scan(&n); err != nil || n != 2 {
		t.Fatalf("refusals recorded %d %v", n, err)
	}
	old := testInvitation(t, a, "")
	if _, err := a.st.Q().Exec(context.Background(), "UPDATE invitations SET expires_at = now() WHERE hash = $1",
		store.HashToken(old)); err != nil {
		t.Fatal(err)
	}
	refused("/invite/" + old)

	// A mailed invitation: the sign-in asks for its address.
	tok := testInvitation(t, a, "bob@example.test")
	loc, lc := login(t, a, "/invite/"+tok)
	u, _ := url.Parse(loc)
	if u.Query().Get("login_hint") != "bob@example.test" {
		t.Fatalf("login_hint %q", u.Query().Get("login_hint"))
	}
	// A typed address wins.
	w := a.serve(request{method: "GET", path: "/auth/login?next=" + url.QueryEscape("/invite/"+tok) + "&login_hint=b@x.test"})
	if u, _ := url.Parse(w.Header().Get("Location")); u.Query().Get("login_hint") != "b@x.test" {
		t.Fatalf("typed hint lost: %s", w.Header().Get("Location"))
	}
	w = callback(t, b, loc, p.Issue(loc, bob), lc)
	expect(t, w, http.StatusFound, "")
	if w.Header().Get("Location") != "/invite/"+tok || cookieNamed(w, cookieSession) == nil {
		t.Fatalf("redirect %q", w.Header().Get("Location"))
	}
	if _, err := a.st.PersonBySubject(context.Background(), p.Issuer, bob["sub"].(string)); err != nil {
		t.Fatalf("no person: %v", err)
	}
	// Known now, they sign in without one.
	signIn(t, a, b, p, oidctest.UserClaims())
}

// The provider's signup door (ADR 0067): a sign-in for a mailed
// invitation whose address has no account goes there first, with the way
// back; one that needs none, or a door that fails, goes to the provider.
func TestSignInSignup(t *testing.T) {
	t.Parallel()
	p := oidctest.New(t, oidc.AlgRS256)
	a, _ := oidcEnvs(t, p, false)
	type call struct{ Auth, Email, Next string }
	var mu sync.Mutex
	var calls []call
	door := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Email, Next string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		mu.Lock()
		calls = append(calls, call{r.Header.Get("Authorization"), in.Email, in.Next})
		mu.Unlock()
		switch in.Email {
		case "new@example.test":
			_ = json.NewEncoder(w).Encode(map[string]string{"url": "https://id.example.test/signup?t=1"})
		case "broken@example.test":
			http.Error(w, "down", http.StatusInternalServerError)
		default:
			_ = json.NewEncoder(w).Encode(map[string]string{})
		}
	}))
	t.Cleanup(door.Close)
	a.srv.cfg.Signup = &Signup{URL: door.URL, Token: "door-token", Client: door.Client()}

	tok := testInvitation(t, a, "new@example.test")
	w := a.serve(request{method: "GET", path: "/auth/login?next=" + url.QueryEscape("/invite/"+tok)})
	expect(t, w, http.StatusFound, "")
	if w.Header().Get("Location") != "https://id.example.test/signup?t=1" {
		t.Fatalf("location %s", w.Header().Get("Location"))
	}
	mu.Lock()
	got := calls[0]
	mu.Unlock()
	if got.Auth != "Bearer door-token" || got.Email != "new@example.test" ||
		got.Next != testPublicURL+"/auth/login?next="+url.QueryEscape("/invite/"+tok) {
		t.Fatalf("door call %+v", got)
	}
	for _, email := range []string{"has-one@example.test", "broken@example.test"} {
		tok := testInvitation(t, a, email)
		loc, _ := login(t, a, "/invite/"+tok)
		if !strings.HasPrefix(loc, p.Srv.URL+"/oauth2/auth?") {
			t.Fatalf("%s: location %s", email, loc)
		}
	}
	// An invitation without an address asks no door.
	tok = testInvitation(t, a, "")
	mu.Lock()
	before := len(calls)
	mu.Unlock()
	login(t, a, "/invite/"+tok)
	mu.Lock()
	defer mu.Unlock()
	if len(calls) != before {
		t.Fatal("the door was asked for a link invitation")
	}
}

func TestInviteToken(t *testing.T) {
	for in, want := range map[string]string{"/invite/abc": "abc", "/invite/": "", "/invite/a/b": "", "/x/abc": "",
		"/invite/a?b": ""} {
		if got := inviteToken(in); got != want {
			t.Errorf("inviteToken(%q) = %q, want %q", in, got, want)
		}
	}
}
