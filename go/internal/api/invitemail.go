// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/gardenlinux/feos/go/internal/apierr"
	"github.com/gardenlinux/feos/go/internal/auth"
	"github.com/gardenlinux/feos/go/internal/mail"
	"github.com/gardenlinux/feos/go/internal/store"
)

// ADR 0067: people join FeRun by invitation. An invitation may be sent to
// an address: ferund mails its link there, and the link is the mail's
// alone (the answer to its maker holds no secret). Whoever signs in for
// the first time holding an open invitation becomes a person; nobody else
// does, but the operators.

// Mailer sends a mail; nil: ferund sends none.
type Mailer interface {
	Send(ctx context.Context, m mail.Message) error
}

// Signup is the provider's door for an invited address without an
// account (--oidc-signup-url): ferund posts {email, next} with the token
// as Bearer, and the answer's url, when it has one, is where the person
// makes their account and then goes on to next.
type Signup struct {
	URL    string
	Token  string
	Client *http.Client // nil: a client with a 10 s timeout
}

// signupURL asks the provider where an invited address makes its
// account: "" when it needs none (it has one, or its company signs it in).
func (s *Signup) signupURL(ctx context.Context, email, next string) (string, error) {
	body, err := json.Marshal(struct {
		Email string `json:"email"`
		Next  string `json:"next"`
	}{email, next})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.URL, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.Token)
	c := s.Client
	if c == nil {
		c = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := c.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return "", fmt.Errorf("the provider's signup answered %s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
	var out struct {
		URL string `json:"url"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&out); err != nil {
		return "", fmt.Errorf("the provider's signup: %w", err)
	}
	if out.URL != "" {
		if u, err := url.Parse(out.URL); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			return "", fmt.Errorf("the provider's signup answered %q, not a URL", out.URL)
		}
	}
	return out.URL, nil
}

// inviteToken is the invitation's secret of a sign-in's next,
// /invite/<token>, else "".
func inviteToken(next string) string {
	tok, ok := strings.CutPrefix(next, "/invite/")
	if !ok || tok == "" || strings.ContainsAny(tok, "/?#") {
		return ""
	}
	return tok
}

// openInvitation is the open invitation of a sign-in's next, if it names
// one.
func (s *server) openInvitation(ctx context.Context, next string) (store.Invitation, bool) {
	tok := inviteToken(next)
	if tok == "" || s.st == nil {
		return store.Invitation{}, false
	}
	inv, err := s.st.GetInvitation(ctx, store.HashToken(tok))
	if err != nil {
		if !isNoRow(err) {
			s.log.Warn("sign-in: read the invitation", "err", err)
		}
		return store.Invitation{}, false
	}
	return inv, inv.Open(time.Now())
}

// mayJoin reports whether a sign-in of (issuer, sub) may go on: a person
// FeRun knows, an operator, or someone holding an open invitation (the
// sign-in's next is its page). Everyone else is refused (ADR 0067).
func (s *server) mayJoin(ctx context.Context, issuer, sub string, operator bool, next string) (bool, error) {
	if operator {
		return true, nil
	}
	_, err := s.st.PersonBySubject(ctx, issuer, sub)
	if err == nil {
		return true, nil
	}
	if !isNoRow(err) {
		return false, err
	}
	_, open := s.openInvitation(ctx, next)
	return open, nil
}

// invitationEmail checks an invitation's address: "" for none; 400 for one
// that is not an address, 409 when this FeRun sends no mail.
func (s *server) invitationEmail(v string) (string, error) {
	if strings.TrimSpace(v) == "" {
		return "", nil
	}
	email, err := mail.CheckAddress(v)
	if err != nil {
		return "", apierr.New(http.StatusBadRequest, "email: %v", err)
	}
	if s.cfg.Mailer == nil {
		return "", apierr.New(http.StatusConflict, "this FeRun sends no mail (no --mail-smtp-host): invite without an address and pass the link on")
	}
	return email, nil
}

// inviterName is who made an invitation, as its mail names them: a
// person's name, else their address; "" for a token.
func (s *server) inviterName(ctx context.Context, p auth.Principal) string {
	if p.Person == uuid.Nil {
		return ""
	}
	pr, err := s.st.GetPerson(ctx, p.Person)
	if err != nil {
		return ""
	}
	if pr.Name != "" {
		return pr.Name
	}
	return pr.Email
}

// mailInvitation sends an invitation's link to its address. When the mail
// does not go out, the invitation is revoked, so that no link lives that
// nobody holds, and the answer is 502.
func (s *server) mailInvitation(ctx context.Context, inv store.Invitation, secret string, by auth.Principal) error {
	host := s.cfg.PublicURL
	if u, err := url.Parse(s.cfg.PublicURL); err == nil && u.Host != "" {
		host = u.Host
	}
	m := mail.Invitation{To: inv.Email, InviterName: s.inviterName(ctx, by), Project: inv.ProjectID,
		Environment: inv.EnvironmentName, Role: inv.Role, URL: s.inviteURL(secret), ExpiresAt: inv.ExpiresAt, Host: host}
	if inv.Account() {
		m.Project, m.Account = "", inv.AccountTitle
		if m.Account == "" {
			m.Account = inv.AccountID
		}
		// default's people are everyone an operator let in: the
		// invitation is to FeRun itself.
		m.Platform = inv.AccountID == store.DefaultAccount
	}
	msg, err := m.Message()
	if err == nil {
		err = s.cfg.Mailer.Send(ctx, msg)
	}
	if err == nil {
		s.log.Info("invitation mailed", "to", inv.Email, "project", inv.ProjectID, "account", inv.AccountID, "role", inv.Role)
		return nil
	}
	s.log.Warn("invitation: the mail did not go out", "to", inv.Email, "err", err)
	revoke := context.WithoutCancel(ctx)
	var derr error
	if inv.Account() {
		_, derr = s.st.DeleteAccountInvitation(revoke, inv.AccountID, inv.Hash)
	} else {
		_, derr = s.st.DeleteInvitation(revoke, inv.ProjectID, inv.Hash)
	}
	if derr != nil {
		s.log.Warn("invitation: revoke after the failed mail", "err", derr)
	}
	return apierr.New(http.StatusBadGateway, "the invitation's mail to %s did not go out; try again later", inv.Email)
}

// invitationCreated answers a new invitation: a mailed one without its
// secret (the link is the mail's alone), else with the secret and the UI's
// page of it, once.
func (s *server) invitationCreated(w http.ResponseWriter, inv store.Invitation, secret string) error {
	if inv.Email != "" {
		return writeJSON(w, http.StatusCreated, invitationOf(inv))
	}
	return writeJSON(w, http.StatusCreated, struct {
		invitationView
		Token string `json:"token"`
		URL   string `json:"url"`
	}{invitationOf(inv), secret, s.inviteURL(secret)})
}
