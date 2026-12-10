// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package admin

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	authnv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// session is one sign-in: a context of a kubeconfig, the client it
// makes, and who the cluster says it is. It lives in the server's memory
// only; the browser holds a random ID of it in a cookie.
type session struct {
	id string
	// ref names the kubeconfig's context and user, the same for every
	// sign-in with them: the UI knows its stored kubeconfigs by it.
	ref       string
	cfg       *rest.Config
	transport http.RoundTripper
	kube      kubernetes.Interface
	user      authnv1.UserInfo
	context   string
	namespace string
	server    string
	created   time.Time
	expires   time.Time

	sandboxAPI sandboxAPIState
}

// contextInfo is a context of a kubeconfig as the sign-in offers it.
type contextInfo struct {
	Name      string `json:"name"`
	Cluster   string `json:"cluster"`
	Server    string `json:"server"`
	User      string `json:"user"`
	Namespace string `json:"namespace,omitempty"`
	Current   bool   `json:"current,omitempty"`
	// Problem says why the context cannot sign in here, if it cannot.
	Problem string `json:"problem,omitempty"`
}

// contexts lists a kubeconfig's contexts, each with what keeps it from
// signing in.
func (s *Server) contexts(raw []byte) ([]contextInfo, error) {
	kc, err := clientcmd.Load(raw)
	if err != nil {
		return nil, fmt.Errorf("not a kubeconfig: %w", err)
	}
	var out []contextInfo
	for name, c := range kc.Contexts {
		ci := contextInfo{Name: name, Cluster: c.Cluster, User: c.AuthInfo, Namespace: c.Namespace, Current: name == kc.CurrentContext}
		if cl := kc.Clusters[c.Cluster]; cl != nil {
			ci.Server = cl.Server
		}
		if err := s.usable(kc, name); err != nil {
			ci.Problem = err.Error()
		}
		out = append(out, ci)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Current != out[j].Current {
			return out[i].Current
		}
		return out[i].Name < out[j].Name
	})
	if len(out) == 0 {
		return nil, errors.New("the kubeconfig has no context")
	}
	return out, nil
}

// usable says whether a context can sign in on this server. The server
// runs nothing and reads no file for a kubeconfig: a context whose
// credentials come from a command (exec, auth-provider) or name files is
// refused; its credentials must be in it. A server with a list of API
// servers takes only those.
func (s *Server) usable(kc *clientcmdapi.Config, name string) error {
	c := kc.Contexts[name]
	if c == nil {
		return fmt.Errorf("no context %q", name)
	}
	cl := kc.Clusters[c.Cluster]
	if cl == nil {
		return fmt.Errorf("context %q: no cluster %q", name, c.Cluster)
	}
	u := kc.AuthInfos[c.AuthInfo]
	if u == nil {
		return fmt.Errorf("context %q: no user %q", name, c.AuthInfo)
	}
	switch {
	case u.Exec != nil:
		return fmt.Errorf("its user gets credentials from a command (%s), which this server does not run: use a token or a client certificate", u.Exec.Command)
	case u.AuthProvider != nil:
		return fmt.Errorf("its user gets credentials from the auth provider %q, which this server does not run", u.AuthProvider.Name)
	case u.TokenFile != "", u.ClientCertificate != "", u.ClientKey != "":
		return errors.New("its user names files; put the credentials into the kubeconfig (token, client-certificate-data, client-key-data)")
	case cl.CertificateAuthority != "":
		return errors.New("its cluster names a CA file; use certificate-authority-data")
	case u.Token == "" && len(u.ClientCertificateData) == 0 && u.Username == "":
		return errors.New("its user has no credentials")
	}
	srv, err := url.Parse(cl.Server)
	if err != nil || srv.Host == "" || (srv.Scheme != "https" && srv.Scheme != "http") {
		return fmt.Errorf("the cluster's server %q is no URL", cl.Server)
	}
	if len(s.AllowedServers) > 0 {
		ok := false
		for _, a := range s.AllowedServers {
			if strings.TrimRight(a, "/") == strings.TrimRight(cl.Server, "/") {
				ok = true
			}
		}
		if !ok {
			return fmt.Errorf("this server works only with the API servers %s", strings.Join(s.AllowedServers, ", "))
		}
		if cl.ProxyURL != "" {
			return errors.New("its cluster has a proxy-url, which this server does not use")
		}
	}
	return nil
}

// signIn makes a session of a context of a kubeconfig, once the cluster
// says who its credentials are.
//
// It returns the session and the kubeconfig of the one context, which a
// seal keeps (seal.go).
func (s *Server) signIn(ctx context.Context, raw []byte, name string) (*session, []byte, error) {
	kc, err := clientcmd.Load(raw)
	if err != nil {
		return nil, nil, fmt.Errorf("not a kubeconfig: %w", err)
	}
	if name == "" {
		name = kc.CurrentContext
	}
	if name == "" && len(kc.Contexts) == 1 {
		for n := range kc.Contexts {
			name = n
		}
	}
	if name == "" {
		return nil, nil, errors.New("choose a context")
	}
	if err := s.usable(kc, name); err != nil {
		return nil, nil, fmt.Errorf("context %q: %w", name, err)
	}
	// Only the chosen context's entries go on: nothing else of the file
	// stays in memory.
	c := kc.Contexts[name]
	one := clientcmdapi.NewConfig()
	one.Clusters[c.Cluster] = kc.Clusters[c.Cluster]
	one.AuthInfos[c.AuthInfo] = kc.AuthInfos[c.AuthInfo]
	one.Contexts[name] = c
	one.CurrentContext = name
	cfg, err := clientcmd.NewDefaultClientConfig(*one, &clientcmd.ConfigOverrides{}).ClientConfig()
	if err != nil {
		return nil, nil, err
	}
	cfg.UserAgent = "feos-admin"
	cfg.Timeout = 30 * time.Second
	kube, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, nil, err
	}
	rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	rev, err := kube.AuthenticationV1().SelfSubjectReviews().Create(rctx, &authnv1.SelfSubjectReview{}, metav1.CreateOptions{})
	if err != nil {
		return nil, nil, fmt.Errorf("the cluster does not take the credentials: %w", err)
	}
	tcfg := rest.CopyConfig(cfg)
	tcfg.Timeout = 0
	rt, err := rest.TransportFor(tcfg)
	if err != nil {
		return nil, nil, err
	}
	minimal, err := clientcmd.Write(*one)
	if err != nil {
		return nil, nil, err
	}
	server := kc.Clusters[c.Cluster].Server
	sum := sha256.Sum256([]byte(server + "\x00" + name + "\x00" + rev.Status.UserInfo.Username))
	now := time.Now()
	sess := &session{
		ref: hex.EncodeToString(sum[:12]),
		id:  newID(), cfg: cfg, transport: rt, kube: kube, user: rev.Status.UserInfo,
		context: name, namespace: c.Namespace, server: server,
		created: now, expires: now.Add(s.SessionTTL),
	}
	s.mu.Lock()
	s.byID[sess.id] = sess
	s.mu.Unlock()
	return sess, minimal, nil
}

func newID() string {
	b := make([]byte, 32)
	rand.Read(b) // never fails, and always fills b, since Go 1.24
	return base64.RawURLEncoding.EncodeToString(b)
}

// sessions keeps the sign-ins.
type store struct {
	mu   sync.Mutex
	byID map[string]*session
}

func (s *Server) lookup(r *http.Request) *session {
	ck, err := r.Cookie(cookieName)
	if err != nil || ck.Value == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sess := s.byID[ck.Value]
	if sess == nil {
		return nil
	}
	if time.Now().After(sess.expires) {
		delete(s.byID, sess.id)
		sess.sandboxAPI.close()
		return nil
	}
	return sess
}

func (s *Server) drop(sess *session) {
	s.mu.Lock()
	delete(s.byID, sess.id)
	s.mu.Unlock()
	sess.sandboxAPI.close()
}

// sweep ends the sessions past their time.
func (s *Server) sweep(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		now := time.Now()
		var gone []*session
		s.mu.Lock()
		for id, sess := range s.byID {
			if now.After(sess.expires) {
				delete(s.byID, id)
				gone = append(gone, sess)
			}
		}
		s.mu.Unlock()
		for _, sess := range gone {
			sess.sandboxAPI.close()
		}
	}
}
