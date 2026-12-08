// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package admin

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
)

// handleKube passes a request under /api/kube/ to the session's API
// server, with the session's credentials. It passes only what the UI
// uses: reads (no subresource that reaches into a pod or a service, and
// a list of Secrets without their values), writes of the sandboxes'
// kinds, of a namespace's Secrets, a node's cordon, and the access
// reviews of the person's own rights.
func (s *Server) handleKube(w http.ResponseWriter, r *http.Request, sess *session) {
	p := "/" + strings.TrimPrefix(r.URL.Path, "/api/kube/")
	if strings.Contains(p, "..") || strings.Contains(p, "//") {
		writeError(w, http.StatusBadRequest, fmt.Errorf("bad path %q", p))
		return
	}
	accept, err := allowed(r.Method, p)
	if err != nil {
		writeError(w, http.StatusForbidden, err)
		return
	}
	redact := r.Method == http.MethodGet && isSecretList(strings.Split(strings.Trim(p, "/"), "/"))
	if redact && r.URL.Query().Get("watch") != "" {
		writeError(w, http.StatusForbidden, fmt.Errorf("a watch of Secrets is not passed"))
		return
	}
	target, err := url.Parse(sess.cfg.Host)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if target.Scheme == "" {
		target, _ = url.Parse("https://" + sess.cfg.Host)
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4<<20)
	if r.Method == http.MethodPost && isRoleBindings(strings.Split(strings.Trim(p, "/"), "/")) {
		if err := checkRoleBinding(r); err != nil {
			writeError(w, http.StatusForbidden, err)
			return
		}
	}
	rp := &httputil.ReverseProxy{
		Transport: sess.transport,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = target.Scheme
			pr.Out.URL.Host = target.Host
			pr.Out.URL.Path = strings.TrimRight(target.Path, "/") + p
			pr.Out.URL.RawPath = ""
			pr.Out.URL.RawQuery = r.URL.RawQuery
			pr.Out.Host = target.Host
			for _, h := range []string{"Cookie", "Authorization", csrfHeader, "Origin", "Referer"} {
				pr.Out.Header.Del(h)
			}
			pr.Out.Header.Set("User-Agent", "feos-admin")
			if accept != "" {
				pr.Out.Header.Set("Accept", accept)
			}
			if redact {
				// The transport asks for gzip itself and unpacks it, so
				// that the list can be read.
				pr.Out.Header.Del("Accept-Encoding")
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			resp.Header.Del("Set-Cookie")
			resp.Header.Del("Audit-Id")
			if redact && resp.StatusCode == http.StatusOK {
				return redactSecrets(resp)
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			writeError(w, http.StatusBadGateway, fmt.Errorf("the API server: %w", err))
		},
	}
	rp.ServeHTTP(w, r)
}

// isCore says whether segs are /api/v1/namespaces/{ns}/{plural}[/...].
func isCore(segs []string, plural string) bool {
	return len(segs) >= 5 && segs[0] == "api" && segs[1] == "v1" && segs[2] == "namespaces" && segs[4] == plural
}

// isSecretList says whether segs are the Secrets of a namespace or of
// every namespace.
func isSecretList(segs []string) bool {
	return len(segs) == 3 && segs[0] == "api" && segs[1] == "v1" && segs[2] == "secrets" ||
		len(segs) == 5 && isCore(segs, "secrets")
}

// lastApplied is kubectl's copy of an object as it was applied, which
// for a Secret holds its values.
const lastApplied = "kubectl.kubernetes.io/last-applied-configuration"

// redactSecrets replaces a SecretList's values with empty strings: a list
// says which keys a Secret has, a Secret's own GET says what they hold.
func redactSecrets(resp *http.Response) error {
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	resp.Body.Close()
	if err != nil {
		return err
	}
	var list map[string]any
	if err := json.Unmarshal(b, &list); err != nil {
		return fmt.Errorf("a list of Secrets: %w", err)
	}
	items, _ := list["items"].([]any)
	for _, it := range items {
		o, ok := it.(map[string]any)
		if !ok {
			continue
		}
		if d, ok := o["data"].(map[string]any); ok {
			for k := range d {
				d[k] = ""
			}
		}
		delete(o, "stringData")
		if md, ok := o["metadata"].(map[string]any); ok {
			if a, ok := md["annotations"].(map[string]any); ok {
				delete(a, lastApplied)
			}
		}
	}
	out, err := json.Marshal(list)
	if err != nil {
		return err
	}
	resp.Body = io.NopCloser(bytes.NewReader(out))
	resp.ContentLength = int64(len(out))
	resp.Header.Set("Content-Length", strconv.Itoa(len(out)))
	resp.Header.Del("Content-Encoding")
	return nil
}

// isRoleBindings says whether segs are a namespace's role bindings.
func isRoleBindings(segs []string) bool {
	return len(segs) >= 6 && segs[0] == "apis" && segs[1] == "rbac.authorization.k8s.io" && segs[2] == "v1" &&
		segs[3] == "namespaces" && segs[5] == "rolebindings"
}

// BindableRoles are the ClusterRoles a role binding made here may name:
// the sandboxes' roles (deploy/feos-system/roles.yaml), and the control
// plane's right to read a namespace's Secrets.
var BindableRoles = map[string]bool{
	"sandbox-editor": true, "sandbox-user": true, "sandbox-reader": true,
	"sandbox-credential-admin": true, "sandbox-credential-user": true, "feos-sandboxes-secret-reader": true,
}

// checkRoleBinding reads a role binding's body and refuses one that names
// another role than BindableRoles.
func checkRoleBinding(r *http.Request) error {
	b, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	var rb struct {
		RoleRef struct {
			APIGroup string `json:"apiGroup"`
			Kind     string `json:"kind"`
			Name     string `json:"name"`
		} `json:"roleRef"`
	}
	if err := json.Unmarshal(b, &rb); err != nil {
		return fmt.Errorf("the role binding: %w", err)
	}
	if rb.RoleRef.Kind != "ClusterRole" || rb.RoleRef.APIGroup != "rbac.authorization.k8s.io" || !BindableRoles[rb.RoleRef.Name] {
		return fmt.Errorf("a role binding here names one of the sandboxes' ClusterRoles, not %s %q", rb.RoleRef.Kind, rb.RoleRef.Name)
	}
	r.Body = io.NopCloser(bytes.NewReader(b))
	r.ContentLength = int64(len(b))
	return nil
}

// blockedSubresources reach into a workload, past what the UI shows.
var blockedSubresources = map[string]bool{"exec": true, "attach": true, "portforward": true, "proxy": true}

const sandboxGroup = "/apis/sandbox.feos.neonephos.org/v1alpha1/"

// allowed says whether the backend passes a request, and the Accept
// header it forces, if any.
func allowed(method, p string) (string, error) {
	segs := strings.Split(strings.Trim(p, "/"), "/")
	for _, s := range segs {
		if blockedSubresources[s] {
			return "", fmt.Errorf("%s is not passed", p)
		}
	}
	switch method {
	case http.MethodGet:
		if p != "/version" && !strings.HasPrefix(p, "/api/") && !strings.HasPrefix(p, "/apis/") && p != "/api" && p != "/apis" {
			return "", fmt.Errorf("%s is not passed", p)
		}
		// A list of Secrets goes out with its keys and without its values
		// (redactSecrets), as plain JSON, never as a table that could
		// carry the objects; one Secret goes out whole, which the
		// person's own right to get it decides.
		if isSecretList(segs) || len(segs) == 6 && isCore(segs, "secrets") {
			return "application/json", nil
		}
		return "", nil
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		switch {
		case strings.HasPrefix(p, sandboxGroup):
			return "", nil
		case method == http.MethodPatch && len(segs) == 4 && segs[0] == "api" && segs[1] == "v1" && segs[2] == "nodes":
			return "", nil
		case method == http.MethodPost && (p == "/apis/authorization.k8s.io/v1/selfsubjectaccessreviews" ||
			p == "/apis/authorization.k8s.io/v1/selfsubjectrulesreviews"):
			return "", nil
		// A tenant's making: its namespace, its service accounts, and the
		// role bindings of the sandboxes' roles (checked in handleKube).
		case method == http.MethodPost && p == "/api/v1/namespaces":
			return "", nil
		case isCore(segs, "serviceaccounts") && (method == http.MethodPost && len(segs) == 5 || method == http.MethodDelete && len(segs) == 6):
			return "", nil
		case isRoleBindings(segs) && (method == http.MethodPost && len(segs) == 6 || method == http.MethodDelete && len(segs) == 7):
			return "", nil
		// A namespace's Secrets: pull secrets and the secrets of its HTTP
		// credentials.
		case isCore(segs, "secrets") && (method == http.MethodPost && len(segs) == 5 || method != http.MethodPost && len(segs) == 6):
			return "", nil
		}
		return "", fmt.Errorf("%s %s is not passed: the admin UI changes only the sandboxes' kinds, a namespace's Secrets, a node's cordon, namespaces, service accounts and role bindings of the sandboxes' roles", method, p)
	}
	return "", fmt.Errorf("%s is not passed", method)
}
