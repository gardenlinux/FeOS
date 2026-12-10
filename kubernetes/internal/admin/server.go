// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

// Package admin is the admin UI's backend: a person signs in with a
// context of a kubeconfig, and the backend passes the UI's requests to
// that cluster's API server with the context's credentials, and the UI's
// calls into a sandbox to the sandbox API (ADR 0070) with a token of a
// service account of the sandbox's namespace. What a person sees and may do is
// what the cluster's RBAC gives the kubeconfig's user: the namespaces are
// the tenants, the backend adds no rights of its own.
package admin

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"path"
	"strings"
	"time"
)

const (
	cookieName = "feos_admin"
	// csrfHeader must come with every call of the API: a page of another
	// origin cannot send it without a preflight, which nothing here
	// answers.
	csrfHeader = "X-Feos-Admin"
)

// Server is the backend.
type Server struct {
	// UI is the built single-page application.
	UI fs.FS
	// AllowedServers, if set, are the only API servers a kubeconfig may
	// name: a server reachable by others must not dial wherever a
	// kubeconfig points.
	AllowedServers []string
	// SessionTTL is how long a sign-in lasts.
	SessionTTL time.Duration
	// SecureCookies sets the cookie's Secure flag even without TLS here
	// (behind a proxy that ends TLS).
	SecureCookies bool
	// SandboxAPIURL is the sandbox API's address, if the backend reaches it
	// directly (in the cluster: https://feos-sandbox-api.feos-system.svc).
	// Without it, the backend forwards a port of the leading replica with
	// the person's credentials, as kubectl port-forward does.
	SandboxAPIURL string
	// SandboxAPINamespace is the installation's namespace.
	SandboxAPINamespace string
	// SealKey is the key of the seals in which browsers keep kubeconfigs
	// (seal.go): 32 bytes, the same across restarts. Without it, a random
	// one: a restart makes every stored kubeconfig unusable.
	SealKey []byte
	// SealTTL is how long a stored kubeconfig can sign in.
	SealTTL time.Duration
	Log     *slog.Logger

	store
	seals *sealer
	// scripts are the CSP sources of the UI's pages with inline scripts,
	// by file (pageScripts).
	scripts map[string]string
	// explorer is what the API explorer reads and calls (explorer.go).
	explorer explorer
}

// Handler is the backend's HTTP handler. It fails on a seal key that is
// not 32 bytes.
func (s *Server) Handler(ctx context.Context) (http.Handler, error) {
	s.byID = map[string]*session{}
	if s.SessionTTL == 0 {
		s.SessionTTL = 12 * time.Hour
	}
	if s.SandboxAPINamespace == "" {
		s.SandboxAPINamespace = "feos-system"
	}
	if s.SealTTL == 0 {
		s.SealTTL = 30 * 24 * time.Hour
	}
	key := s.SealKey
	if key == nil {
		key = make([]byte, 32)
		rand.Read(key) // never fails since Go 1.24
		s.Log.Warn("no seal key: stored kubeconfigs last until the backend restarts")
	}
	seals, err := newSealer(key, s.SealTTL)
	if err != nil {
		return nil, err
	}
	s.seals = seals
	if s.scripts, err = pageScripts(s.UI); err != nil {
		return nil, fmt.Errorf("the UI's inline scripts: %w", err)
	}
	if s.explorer, err = newExplorer(s.UI); err != nil {
		return nil, fmt.Errorf("the API explorer's document: %w", err)
	}
	go s.sweep(ctx)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /auth/contexts", s.api(s.handleContexts))
	mux.HandleFunc("POST /auth/login", s.api(s.handleLogin))
	mux.HandleFunc("GET /auth/challenge", s.api(s.handleChallenge))
	mux.HandleFunc("POST /auth/unseal", s.api(s.handleUnseal))
	mux.HandleFunc("POST /auth/logout", s.api(s.handleLogout))
	mux.HandleFunc("GET /auth/session", s.api(s.handleSession))
	mux.HandleFunc("/api/kube/", s.api(s.signedIn(s.handleKube)))
	mux.HandleFunc("POST /api/kubeconfig", s.api(s.signedIn(s.handleKubeconfig)))
	mux.HandleFunc("/api/sandbox-api/{namespace}/{name}/{rest...}", s.api(s.signedIn(s.handleSandboxAPI)))
	// The API explorer's (explorer.go): the sandbox API's document, and its
	// routes in their own shape below /api/sandbox-api. That pattern is
	// more specific than the UI's above and wins where both match, which
	// only a sandbox named namespaces in a namespace named v1 could.
	mux.HandleFunc("GET /api/sandbox-api/openapi.json", s.handleExplorerDocument)
	mux.HandleFunc("/api/sandbox-api/v1/namespaces/{namespace}/sandboxes/{name}/{rest...}", s.explorerAPI(s.handleExplorerSandbox))
	mux.HandleFunc("GET /api/sandbox-api/v1/tools", s.explorerAPI(s.handleExplorerTools))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("/", s.handleUI)
	return securityHeaders(mux), nil
}

func securityHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", csp(""))
		h.ServeHTTP(w, r)
	})
}

// api guards the API's routes: the CSRF header, and no caching.
func (s *Server) api(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(csrfHeader) != "1" {
			writeError(w, http.StatusForbidden, errors.New("missing "+csrfHeader+" header"))
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		h(w, r)
	}
}

type sessionHandler func(w http.ResponseWriter, r *http.Request, sess *session)

func (s *Server) signedIn(h sessionHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sess := s.lookup(r)
		if sess == nil {
			writeError(w, http.StatusUnauthorized, errors.New("not signed in"))
			return
		}
		h(w, r, sess)
	}
}

type kubeconfigBody struct {
	Kubeconfig string `json:"kubeconfig"`
	Context    string `json:"context"`
	// Device, if set, is the browser's public key (PKIX DER): the answer
	// carries a seal of the kubeconfig for it to keep.
	Device []byte `json:"device"`
}

func readBody(r *http.Request) (kubeconfigBody, error) {
	var b kubeconfigBody
	err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&b)
	if err == nil && strings.TrimSpace(b.Kubeconfig) == "" {
		err = errors.New("no kubeconfig")
	}
	return b, err
}

func (s *Server) handleContexts(w http.ResponseWriter, r *http.Request) {
	b, err := readBody(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	cs, err := s.contexts([]byte(b.Kubeconfig))
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"contexts": cs})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	b, err := readBody(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	sess, minimal, err := s.signIn(r.Context(), []byte(b.Kubeconfig), b.Context)
	if err != nil {
		s.Log.Info("sign-in refused", "err", err)
		writeError(w, http.StatusUnauthorized, err)
		return
	}
	info := s.info(sess)
	if len(b.Device) > 0 {
		seal, exp, err := s.seals.seal(minimal, sess.context, b.Device)
		if err != nil {
			s.drop(sess)
			writeError(w, http.StatusBadRequest, err)
			return
		}
		info["seal"], info["sealExpires"] = seal, exp
	}
	s.Log.Info("signed in", "user", sess.user.Username, "server", sess.server, "context", sess.context, "stored", len(b.Device) > 0)
	s.setCookie(w, r, sess)
	writeJSON(w, http.StatusOK, info)
}

func (s *Server) setCookie(w http.ResponseWriter, r *http.Request, sess *session) {
	// A new sign-in ends the one this browser had.
	if old := s.lookup(r); old != nil {
		s.drop(old)
	}
	http.SetCookie(w, &http.Cookie{
		Name: cookieName, Value: sess.id, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode,
		Secure: s.SecureCookies || r.TLS != nil, Expires: sess.expires,
	})
}

func (s *Server) handleChallenge(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"challenge": s.seals.challenge()})
}

// handleUnseal signs in with a stored kubeconfig: its seal, a challenge
// of this backend and the device's signature of it.
func (s *Server) handleUnseal(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Seal      string `json:"seal"`
		Challenge string `json:"challenge"`
		Signature []byte `json:"signature"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&b); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	body, err := s.seals.open(b.Seal)
	if err != nil {
		writeError(w, http.StatusUnauthorized, err)
		return
	}
	if err := s.seals.verify(body, b.Challenge, b.Signature); err != nil {
		s.Log.Info("unseal refused", "err", err)
		writeError(w, http.StatusUnauthorized, err)
		return
	}
	sess, _, err := s.signIn(r.Context(), body.Kubeconfig, body.Context)
	if err != nil {
		s.Log.Info("sign-in refused", "err", err)
		writeError(w, http.StatusUnauthorized, err)
		return
	}
	s.Log.Info("signed in", "user", sess.user.Username, "server", sess.server, "context", sess.context, "stored", true)
	s.setCookie(w, r, sess)
	writeJSON(w, http.StatusOK, s.info(sess))
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if sess := s.lookup(r); sess != nil {
		s.drop(sess)
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: -1})
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	sess := s.lookup(r)
	if sess == nil {
		writeError(w, http.StatusUnauthorized, errors.New("not signed in"))
		return
	}
	writeJSON(w, http.StatusOK, s.info(sess))
}

func (s *Server) info(sess *session) map[string]any {
	reach := "port-forward"
	if s.SandboxAPIURL != "" {
		reach = "direct"
	}
	return map[string]any{
		"ref":                 sess.ref,
		"user":                sess.user.Username,
		"groups":              sess.user.Groups,
		"context":             sess.context,
		"namespace":           sess.namespace,
		"server":              sess.server,
		"expires":             sess.expires,
		"sandboxAPI":          reach,
		"sandboxAPINamespace": s.SandboxAPINamespace,
	}
}

// handleUI serves the application's files, and its index for every path
// that is no file, so that the UI's routes load.
func (s *Server) handleUI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/auth/") {
		http.NotFound(w, r)
		return
	}
	p := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
	if p != "" {
		if st, err := fs.Stat(s.UI, p); err == nil {
			// A directory with an index is a page of its own, such as the
			// architecture's at /docs/: it answers with its index, under a
			// path ending in "/" for its relative links.
			if st.IsDir() {
				if _, err := fs.Stat(s.UI, p+"/index.html"); err == nil {
					if !strings.HasSuffix(r.URL.Path, "/") {
						to := "/" + p + "/"
						if r.URL.RawQuery != "" {
							to += "?" + r.URL.RawQuery
						}
						http.Redirect(w, r, to, http.StatusMovedPermanently)
						return
					}
					w.Header().Set("Cache-Control", "no-cache")
					s.allowScripts(w, p+"/index.html")
					http.ServeFileFS(w, r, s.UI, p+"/index.html")
					return
				}
			} else {
				if strings.HasPrefix(p, "assets/") {
					w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
				}
				s.allowScripts(w, p)
				http.ServeFileFS(w, r, s.UI, p)
				return
			}
		}
	}
	b, err := fs.ReadFile(s.UI, "index.html")
	if err != nil {
		http.Error(w, "the UI is not built: npm --prefix admin run build", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	s.allowScripts(w, "index.html")
	_, _ = w.Write(b)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, map[string]string{"error": err.Error()})
}
