// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package admin

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"strings"
)

// The API explorer is a page among the architecture's, /docs/sandbox-api/
// (docs/architecture/sandbox-api/index.html, bsharp): it reads the sandbox
// API's OpenAPI document and sends a person's requests to its routes and
// to a sandbox's MCP endpoint (?mcp=). A browser cannot reach the sandbox
// API in the cluster, so this backend serves the document with itself as
// the server, and passes the requests on, with the person's own token.
const (
	// explorerSource is the document's copy among the UI's files.
	explorerSource = "docs/sandbox-api.openapi.json"
	// explorerServer is the server the explorer's document names: the
	// sandbox API's paths below it are its own.
	explorerServer = "/api/sandbox-api"
	// sandboxRoutes is the start of the paths of a sandbox's routes.
	sandboxRoutes = "/v1/namespaces/{namespace}/sandboxes/{name}/"
)

type explorer struct {
	// doc is the document the explorer reads; nil when the UI is not built.
	doc []byte
	// routes are the sandbox's routes the document names, each the first
	// segment after the sandbox's address: the only ones passed.
	routes map[string]bool
}

// newExplorer makes, once, the document the explorer reads, from the copy
// among the UI's files: the same, with one server, this backend's
// pass-through, in place of the cluster's address.
func newExplorer(ui fs.FS) (explorer, error) {
	if ui == nil {
		return explorer{}, nil
	}
	b, err := fs.ReadFile(ui, explorerSource)
	if errors.Is(err, fs.ErrNotExist) {
		return explorer{}, nil
	}
	if err != nil {
		return explorer{}, err
	}
	server, err := marshal([]map[string]string{{
		"url": explorerServer,
		"description": "This admin panel, which passes your requests on to the sandbox API while you are signed in here: " +
			"a sandbox's routes and /v1/tools. They carry your own token, a service account's for the audience " + sandboxAPIAudience +
			" (kubectl create token <service account> -n <namespace> --audience " + sandboxAPIAudience + "); the panel adds no rights.",
	}})
	if err != nil {
		return explorer{}, err
	}
	// The members are copied in their order, servers replaced.
	dec := json.NewDecoder(bytes.NewReader(b))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return explorer{}, fmt.Errorf("%s is no JSON object", explorerSource)
	}
	routes := map[string]bool{}
	var out bytes.Buffer
	out.WriteByte('{')
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return explorer{}, fmt.Errorf("%s: %w", explorerSource, err)
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return explorer{}, fmt.Errorf("%s: %w", explorerSource, err)
		}
		switch t {
		case "servers":
			v = server
		case "paths":
			var paths map[string]json.RawMessage
			if err := json.Unmarshal(v, &paths); err != nil {
				return explorer{}, fmt.Errorf("%s: paths: %w", explorerSource, err)
			}
			for p := range paths {
				if rest, ok := strings.CutPrefix(p, sandboxRoutes); ok {
					first, _, _ := strings.Cut(rest, "/")
					routes[first] = true
				}
			}
		}
		key, err := marshal(t)
		if err != nil {
			return explorer{}, err
		}
		if out.Len() > 1 {
			out.WriteByte(',')
		}
		out.Write(key)
		out.WriteByte(':')
		out.Write(v)
	}
	out.WriteByte('}')
	var doc bytes.Buffer
	if err := json.Indent(&doc, out.Bytes(), "", "  "); err != nil {
		return explorer{}, err
	}
	doc.WriteByte('\n')
	return explorer{doc: doc.Bytes(), routes: routes}, nil
}

// marshal is JSON with <, > and & as they are.
func marshal(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSpace(b.Bytes()), nil
}

// handleExplorerDocument serves the explorer's document to everyone, as
// the architecture's pages are: it holds no secret.
func (s *Server) handleExplorerDocument(w http.ResponseWriter, _ *http.Request) {
	if s.explorer.doc == nil {
		writeError(w, http.StatusNotFound, errors.New("the UI is not built: npm --prefix admin run build"))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(s.explorer.doc)
}

// explorerAPI guards the explorer's pass-through: a session, and no
// caching. The explorer cannot send the UI's CSRF header (api); in its
// place stands the caller's own Authorization header, which the routes of
// a sandbox need (handleExplorerSandbox): a page of another origin cannot
// send it without a CORS preflight, which nothing here answers. The
// session's cookie is SameSite=Strict besides.
func (s *Server) explorerAPI(h sessionHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		s.signedIn(h)(w, r)
	}
}

// handleExplorerSandbox passes a call of a sandbox's route to the sandbox
// API with the caller's own token, unchanged: the sandbox API checks it
// and the right on the sandbox, this backend adds none. Only the routes
// the document names are passed.
func (s *Server) handleExplorerSandbox(w http.ResponseWriter, r *http.Request, sess *session) {
	ns, name, rest := r.PathValue("namespace"), r.PathValue("name"), r.PathValue("rest")
	first, _, _ := strings.Cut(rest, "/")
	if !s.explorer.routes[first] || strings.Contains(rest, "..") {
		writeError(w, http.StatusForbidden, fmt.Errorf("the sandbox API's route %q is not passed", rest))
		return
	}
	auth := r.Header.Get("Authorization")
	if token, ok := strings.CutPrefix(auth, "Bearer "); !ok || strings.TrimSpace(token) == "" {
		w.Header().Set("WWW-Authenticate", `Bearer realm="`+sandboxAPIAudience+`"`)
		writeError(w, http.StatusUnauthorized, errors.New("no token: authorize with a service account's token for the audience "+
			sandboxAPIAudience+" (kubectl create token <service account> -n "+ns+" --audience "+sandboxAPIAudience+
			"); this panel passes it on and adds no rights of its own"))
		return
	}
	path := "/v1/namespaces/" + url.PathEscape(ns) + "/sandboxes/" + url.PathEscape(name) + "/" + rest
	s.passToSandboxAPI(w, r, sess, ns, path, r.URL.RawQuery, auth)
}

// handleExplorerTools passes GET /v1/tools, which the sandbox API answers
// without a token and which changes nothing, with or without one; the
// CA is the person's namespace's.
func (s *Server) handleExplorerTools(w http.ResponseWriter, r *http.Request, sess *session) {
	ns := sess.namespace
	if ns == "" {
		ns = "default"
	}
	s.passToSandboxAPI(w, r, sess, ns, "/v1/tools", r.URL.RawQuery, r.Header.Get("Authorization"))
}
