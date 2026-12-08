// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

// Command mesh-demo is a service of a mesh, with a sidecar, to try ADR 0071
// in both directions. It answers who its sidecar says called it, and calls
// a sandbox's port through its sidecar:
//
//	GET /whoami             the caller's ID from x-forwarded-client-cert
//	GET /sandbox?url=<url>  a GET of the URL; the answer's status, headers and first bytes
//	GET /healthz
//
//	mesh-demo [--listen :8080]
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

// bodyLimit is how much of an answer's body /sandbox returns.
const bodyLimit = 4 << 10

func main() {
	listen := flag.String("listen", ":8080", "address to serve on")
	flag.Parse()
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))

	srv := &http.Server{
		Addr:              *listen,
		Handler:           logged(log, newMux(&http.Client{Timeout: 30 * time.Second})),
		ReadHeaderTimeout: 10 * time.Second,
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()
	log.Info("listening", "addr", *listen)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Error("serve", "err", err)
		os.Exit(1)
	}
}

func newMux(client *http.Client) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok\n")
	})
	mux.HandleFunc("GET /whoami", whoami)
	mux.HandleFunc("GET /sandbox", func(w http.ResponseWriter, r *http.Request) { fetch(w, r, client) })
	return mux
}

// identity is what the sidecar verified of the caller's certificate.
type identity struct {
	// Caller is the URI SAN of the client's certificate (its SPIFFE ID).
	Caller string `json:"caller,omitempty"`
	// By is the ID of the sidecar that ended the mutual TLS, this service's.
	By string `json:"by,omitempty"`
	// Hash is the SHA-256 of the client's certificate.
	Hash string `json:"hash,omitempty"`
}

type whoamiAnswer struct {
	identity
	XFCC       string `json:"xfcc,omitempty"`
	RemoteAddr string `json:"remoteAddr"`
	Note       string `json:"note,omitempty"`
}

func whoami(w http.ResponseWriter, r *http.Request) {
	a := whoamiAnswer{RemoteAddr: r.RemoteAddr, XFCC: r.Header.Get("X-Forwarded-Client-Cert")}
	switch id, ok := callerOf(a.XFCC); {
	case a.XFCC == "":
		a.Note = "no x-forwarded-client-cert: the request did not come through the sidecar's mutual TLS"
	case !ok:
		a.Note = "x-forwarded-client-cert has no element with a URI"
	default:
		a.identity = id
	}
	writeJSON(w, http.StatusOK, a)
}

// callerOf reads the last element of an x-forwarded-client-cert header:
// Envoy appends the element of the connection it ended to whatever the
// client sent, so only the last one is the sidecar's own.
func callerOf(xfcc string) (identity, bool) {
	elems := splitQuoted(xfcc, ',')
	if len(elems) == 0 {
		return identity{}, false
	}
	var id identity
	for _, pair := range splitQuoted(elems[len(elems)-1], ';') {
		k, v, ok := strings.Cut(pair, "=")
		if !ok {
			continue
		}
		v = unquote(v)
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "uri":
			id.Caller = v
		case "by":
			id.By = v
		case "hash":
			id.Hash = v
		}
	}
	return id, id.Caller != ""
}

// splitQuoted splits s at sep outside of double quotes, where a backslash
// escapes the next character, and drops blank parts.
func splitQuoted(s string, sep byte) []string {
	var out []string
	add := func(part string) {
		if strings.TrimSpace(part) != "" {
			out = append(out, part)
		}
	}
	quoted, escaped, start := false, false, 0
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case escaped:
			escaped = false
		case c == '\\' && quoted:
			escaped = true
		case c == '"':
			quoted = !quoted
		case c == sep && !quoted:
			add(s[start:i])
			start = i + 1
		}
	}
	add(s[start:])
	return out
}

func unquote(v string) string {
	v = strings.TrimSpace(v)
	if len(v) < 2 || v[0] != '"' || v[len(v)-1] != '"' {
		return v
	}
	var b strings.Builder
	escaped := false
	for _, c := range v[1 : len(v)-1] {
		if !escaped && c == '\\' {
			escaped = true
			continue
		}
		escaped = false
		b.WriteRune(c)
	}
	return b.String()
}

type fetchAnswer struct {
	URL       string              `json:"url"`
	Status    int                 `json:"status,omitempty"`
	Headers   map[string][]string `json:"headers,omitempty"`
	Body      string              `json:"body,omitempty"`
	Truncated bool                `json:"truncated,omitempty"`
	Error     string              `json:"error,omitempty"`
	Millis    int64               `json:"ms"`
}

// fetch GETs the URL in plain HTTP: the sidecar takes the connection and,
// where the mesh says so, makes it mutual TLS with this workload's
// certificate. The client's timeout leaves a hibernated sandbox time to
// be restored.
func fetch(w http.ResponseWriter, r *http.Request, client *http.Client) {
	raw := r.URL.Query().Get("url")
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		writeJSON(w, http.StatusBadRequest, fetchAnswer{URL: raw, Error: "url must be an absolute http URL"})
		return
	}
	a := fetchAnswer{URL: u.String()}
	start := time.Now()
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, u.String(), nil)
	if err != nil {
		a.Error = err.Error()
		writeJSON(w, http.StatusBadRequest, a)
		return
	}
	resp, err := client.Do(req)
	if err != nil {
		a.Error, a.Millis = err.Error(), time.Since(start).Milliseconds()
		writeJSON(w, http.StatusBadGateway, a)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, bodyLimit+1))
	if err != nil {
		a.Error = err.Error()
	}
	if len(body) > bodyLimit {
		body, a.Truncated = body[:bodyLimit], true
	}
	a.Status, a.Headers, a.Body = resp.StatusCode, resp.Header, string(body)
	a.Millis = time.Since(start).Milliseconds()
	writeJSON(w, http.StatusOK, a)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (s *statusWriter) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

// logged writes one line per request, with the caller the sidecar named.
func logged(log *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(sw, r)
		id, _ := callerOf(r.Header.Get("X-Forwarded-Client-Cert"))
		log.Info("request", "method", r.Method, "path", r.URL.Path, "status", sw.status,
			"caller", id.Caller, "remote", r.RemoteAddr, "ms", time.Since(start).Milliseconds())
	})
}
