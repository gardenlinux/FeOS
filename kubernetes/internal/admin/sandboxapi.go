// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package admin

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"time"

	authnv1 "k8s.io/api/authentication/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/portforward"
	"k8s.io/client-go/transport/spdy"
)

const (
	sandboxAPIAudience = "sandbox.feos.neonephos.org"
	sandboxAPIPort     = "8443"
	leaderLabel        = "sandbox.feos.neonephos.org/leader"
	// tokenLife is how long a token for the sandbox API lasts; one is used
	// until a minute before its end.
	tokenLife = 15 * time.Minute
)

// sandboxAPIRoutes are the sandbox API's routes the UI calls (ADR 0070),
// the first segment after the sandbox's address.
var sandboxAPIRoutes = map[string]bool{"exec": true, "files": true, "dirs": true, "search": true, "processes": true}

// sandboxAPIState is what a session keeps to reach the sandbox API: the
// tokens of service accounts, the CA of each namespace, and its port
// forward.
type sandboxAPIState struct {
	mu     sync.Mutex
	tokens map[string]saToken
	cas    map[string]*x509.CertPool
	fwd    *forward
}

type saToken struct {
	token   string
	expires time.Time
}

type forward struct {
	port int
	pod  string
	stop chan struct{}
	done chan struct{}
}

func (a *sandboxAPIState) close() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.fwd != nil {
		close(a.fwd.stop)
		a.fwd = nil
	}
}

// handleSandboxAPI passes a call into a sandbox to the sandbox API, as the
// service account the query's "sa" names, of the sandbox's namespace, or as
// the person's own (selfSA) when they signed in as a service account: the
// sandbox API takes no person's credentials, only a service account's token
// for its audience (ADR 0070), which the person must be allowed to request.
func (s *Server) handleSandboxAPI(w http.ResponseWriter, r *http.Request, sess *session) {
	ns, name, rest := r.PathValue("namespace"), r.PathValue("name"), r.PathValue("rest")
	first, _, _ := strings.Cut(rest, "/")
	if !sandboxAPIRoutes[first] || strings.Contains(rest, "..") {
		writeError(w, http.StatusForbidden, fmt.Errorf("the sandbox API's route %q is not passed", rest))
		return
	}
	q := r.URL.Query()
	sa := q.Get("sa")
	q.Del("sa")
	if sa == "" {
		writeError(w, http.StatusBadRequest, errors.New("name a service account of the namespace (sa) to call as"))
		return
	}
	ctx := r.Context()
	// selfSA calls as the person's own service account, when they signed
	// in as one: their own rights, in any namespace.
	saNs := ns
	if sa == selfSA {
		var ok bool
		if saNs, sa, ok = serviceAccountOf(sess.user.Username); !ok {
			writeError(w, http.StatusBadRequest, fmt.Errorf("%s is no service account: choose one of the namespace", sess.user.Username))
			return
		}
	}
	token, err := sess.sandboxAPIToken(ctx, saNs, sa)
	if err != nil {
		writeError(w, http.StatusForbidden, fmt.Errorf("a token of the service account %s/%s: %w", saNs, sa, err))
		return
	}
	path := "/v1/namespaces/" + url.PathEscape(ns) + "/sandboxes/" + url.PathEscape(name) + "/" + rest
	s.passToSandboxAPI(w, r, sess, ns, path, q.Encode(), "Bearer "+token)
}

// passToSandboxAPI passes a request to the sandbox API at path and query,
// with authorization, if any, as its Authorization header, as this
// session reaches the API: TLS with the roots of the ConfigMap
// feos-sandboxes-ca of the namespace caNs, to --sandbox-api-url or through
// the session's port forward. The answer streams back as it comes (MCP's
// server-sent events too). The browser's cookie, CSRF header, Origin and
// Referer stay here.
func (s *Server) passToSandboxAPI(w http.ResponseWriter, r *http.Request, sess *session, caNs, path, query, authorization string) {
	ctx := r.Context()
	pool, err := sess.sandboxAPICA(ctx, caNs)
	if err != nil {
		writeError(w, http.StatusBadGateway, fmt.Errorf("the sandbox API's CA (ConfigMap feos-sandboxes-ca in %s): %w", caNs, err))
		return
	}
	host := "feos-sandbox-api." + s.SandboxAPINamespace + ".svc"
	base := "https://" + host
	dial := (&net.Dialer{Timeout: 10 * time.Second}).DialContext
	if s.SandboxAPIURL != "" {
		base = strings.TrimRight(s.SandboxAPIURL, "/")
		if u, err := url.Parse(base); err == nil {
			host = u.Hostname()
		}
	} else {
		port, err := s.forward(ctx, sess)
		if apierrors.IsForbidden(err) {
			writeError(w, http.StatusForbidden, fmt.Errorf("this backend reaches the sandbox API by a port forward to the leading replica in %s "+
				"with your credentials, which your user may not open: run feos-admin in the cluster with --sandbox-api-url: %w", s.SandboxAPINamespace, err))
			return
		}
		if err != nil {
			writeError(w, http.StatusBadGateway, fmt.Errorf("a port forward to the sandbox API: %w", err))
			return
		}
		addr := fmt.Sprintf("127.0.0.1:%d", port)
		dial = func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			c, err := d.DialContext(ctx, network, addr)
			if err != nil {
				sess.sandboxAPI.close()
			}
			return c, err
		}
	}
	target, err := url.Parse(base)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	tr := &http.Transport{
		DialContext:         dial,
		TLSClientConfig:     &tls.Config{RootCAs: pool, ServerName: host, MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout: 10 * time.Second,
	}
	defer tr.CloseIdleConnections()
	r.Body = http.MaxBytesReader(w, r.Body, 33<<20)
	rp := &httputil.ReverseProxy{
		Transport: tr,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = target.Scheme
			pr.Out.URL.Host = target.Host
			pr.Out.URL.Path = strings.TrimRight(target.Path, "/") + path
			pr.Out.URL.RawPath = ""
			pr.Out.URL.RawQuery = query
			pr.Out.Host = target.Host
			for _, h := range []string{"Cookie", csrfHeader, "Origin", "Referer", "Authorization"} {
				pr.Out.Header.Del(h)
			}
			if authorization != "" {
				pr.Out.Header.Set("Authorization", authorization)
			}
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			writeError(w, http.StatusBadGateway, fmt.Errorf("the sandbox API: %w", err))
		},
	}
	rp.ServeHTTP(w, r)
}

// selfSA is the "sa" that names the person's own service account; no
// service account's name has an @.
const selfSA = "@self"

// serviceAccountOf is the namespace and name of a service account's user
// name, system:serviceaccount:<namespace>:<name>.
func serviceAccountOf(user string) (ns, name string, ok bool) {
	rest, ok := strings.CutPrefix(user, "system:serviceaccount:")
	if !ok {
		return "", "", false
	}
	ns, name, ok = strings.Cut(rest, ":")
	return ns, name, ok && ns != "" && name != "" && !strings.Contains(name, ":")
}

func (sess *session) sandboxAPIToken(ctx context.Context, ns, sa string) (string, error) {
	key := ns + "/" + sa
	sess.sandboxAPI.mu.Lock()
	if t, ok := sess.sandboxAPI.tokens[key]; ok && time.Now().Before(t.expires) {
		sess.sandboxAPI.mu.Unlock()
		return t.token, nil
	}
	sess.sandboxAPI.mu.Unlock()
	exp := int64(tokenLife / time.Second)
	tr, err := sess.kube.CoreV1().ServiceAccounts(ns).CreateToken(ctx, sa, &authnv1.TokenRequest{
		Spec: authnv1.TokenRequestSpec{Audiences: []string{sandboxAPIAudience}, ExpirationSeconds: &exp},
	}, metav1.CreateOptions{})
	if err != nil {
		return "", err
	}
	sess.sandboxAPI.mu.Lock()
	if sess.sandboxAPI.tokens == nil {
		sess.sandboxAPI.tokens = map[string]saToken{}
	}
	sess.sandboxAPI.tokens[key] = saToken{token: tr.Status.Token, expires: tr.Status.ExpirationTimestamp.Add(-time.Minute)}
	sess.sandboxAPI.mu.Unlock()
	return tr.Status.Token, nil
}

func (sess *session) sandboxAPICA(ctx context.Context, ns string) (*x509.CertPool, error) {
	sess.sandboxAPI.mu.Lock()
	if p := sess.sandboxAPI.cas[ns]; p != nil {
		sess.sandboxAPI.mu.Unlock()
		return p, nil
	}
	sess.sandboxAPI.mu.Unlock()
	cm, err := sess.kube.CoreV1().ConfigMaps(ns).Get(ctx, "feos-sandboxes-ca", metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM([]byte(cm.Data["ca.crt"])) {
		return nil, errors.New("no certificate in ca.crt")
	}
	sess.sandboxAPI.mu.Lock()
	if sess.sandboxAPI.cas == nil {
		sess.sandboxAPI.cas = map[string]*x509.CertPool{}
	}
	sess.sandboxAPI.cas[ns] = pool
	sess.sandboxAPI.mu.Unlock()
	return pool, nil
}

// forward forwards a local port to the sandbox API's port of the leading
// replica, with the session's credentials, and keeps it while it works.
func (s *Server) forward(ctx context.Context, sess *session) (int, error) {
	a := &sess.sandboxAPI
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.fwd != nil {
		select {
		case <-a.fwd.done:
			a.fwd = nil
		default:
			return a.fwd.port, nil
		}
	}
	pods, err := sess.kube.CoreV1().Pods(s.SandboxAPINamespace).List(ctx, metav1.ListOptions{LabelSelector: leaderLabel + "=true"})
	if err != nil {
		return 0, err
	}
	pod := ""
	for _, p := range pods.Items {
		if p.Status.Phase == "Running" && p.DeletionTimestamp == nil {
			pod = p.Name
			break
		}
	}
	if pod == "" {
		return 0, fmt.Errorf("no replica in %s leads", s.SandboxAPINamespace)
	}
	rt, upgrader, err := spdy.RoundTripperFor(sess.cfg)
	if err != nil {
		return 0, err
	}
	u, err := url.Parse(strings.TrimRight(sess.cfg.Host, "/") + "/api/v1/namespaces/" + s.SandboxAPINamespace + "/pods/" + pod + "/portforward")
	if err != nil {
		return 0, err
	}
	dialer := spdy.NewDialer(upgrader, &http.Client{Transport: rt}, http.MethodPost, u)
	stop, ready, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	fw, err := portforward.NewOnAddresses(dialer, []string{"127.0.0.1"}, []string{"0:" + sandboxAPIPort}, stop, ready, io.Discard, io.Discard)
	if err != nil {
		return 0, err
	}
	errc := make(chan error, 1)
	go func() {
		defer close(done)
		errc <- fw.ForwardPorts()
	}()
	select {
	case <-ready:
	case err := <-errc:
		return 0, err
	case <-time.After(15 * time.Second):
		close(stop)
		return 0, errors.New("the port forward did not come up in 15 s")
	}
	ports, err := fw.GetPorts()
	if err != nil || len(ports) == 0 {
		close(stop)
		return 0, fmt.Errorf("the port forward's port: %v", err)
	}
	a.fwd = &forward{port: int(ports[0].Local), pod: pod, stop: stop, done: done}
	s.Log.Info("sandbox API forwarded", "user", sess.user.Username, "pod", pod, "port", a.fwd.port)
	return a.fwd.port, nil
}
