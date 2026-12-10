// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandboxapi

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"strings"
	"sync"
	"time"

	sandboxv1 "github.com/gardenlinux/feos/kubernetes/api/v1alpha1"
	"github.com/gardenlinux/feos/kubernetes/internal/sandbox"
)

// ClientCertHeader is the header in which the sandbox learns who calls a
// port at the entrance, in Envoy's format: By=<the sandbox API's
// ID>;URI=<the client's ID> (ADR 0071). The sandbox API sets it on every
// request and removes one that a client sent.
const ClientCertHeader = "X-Forwarded-Client-Cert"

// EntranceTLS is the entrance's TLS (ADR 0071): TLS 1.3 alone, the sandbox
// API's certificate, and a client certificate that verifies to the roots
// as roots has them at that handshake, whose leaf has one URI, a SPIFFE
// ID. There are no session tickets: every connection is verified by the
// roots of its time.
func EntranceTLS(cert func(*tls.ClientHelloInfo) (*tls.Certificate, error), roots func(context.Context) (*x509.CertPool, error)) *tls.Config {
	return &tls.Config{
		MinVersion:     tls.VersionTLS13,
		GetCertificate: cert,
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			pool, err := roots(hello.Context())
			if err != nil {
				return nil, err
			}
			return &tls.Config{
				MinVersion: tls.VersionTLS13, MaxVersion: tls.VersionTLS13,
				GetCertificate:         cert,
				ClientAuth:             tls.RequireAndVerifyClientCert,
				ClientCAs:              pool,
				SessionTicketsDisabled: true,
				NextProtos:             entranceProtocols(hello.SupportedProtos),
				VerifyConnection: func(cs tls.ConnectionState) error {
					_, err := spiffeID(cs.PeerCertificates)
					return err
				},
			}, nil
		},
	}
}

// EntranceServer is the entrance's server at addr: h behind EntranceTLS,
// over HTTP/2 and HTTP/1.1, and over the protocols of istioProtocols.
func EntranceServer(addr string, h http.Handler, cert func(*tls.ClientHelloInfo) (*tls.Certificate, error), roots func(context.Context) (*x509.CertPool, error)) *http.Server {
	srv := &http.Server{Addr: addr, Handler: h, TLSConfig: EntranceTLS(cert, roots),
		// No timeouts beyond the header's, as at the served ports: a
		// WebSocket lives as long as it is used.
		ReadHeaderTimeout: 30 * time.Second,
		Protocols:         new(http.Protocols),
		TLSNextProto:      map[string]func(*http.Server, *tls.Conn, http.Handler){},
	}
	srv.Protocols.SetHTTP1(true)
	srv.Protocols.SetHTTP2(true)
	for p, as := range istioProtocols {
		if as == "h2" {
			srv.TLSNextProto[p] = serveHTTP2
		} else {
			srv.TLSNextProto[p] = serveHTTP1
		}
	}
	return srv
}

// istioProtocols are application protocols of Istio's own that the
// entrance takes when a client offers neither h2 nor http/1.1, and what
// it serves under each. Not istio-peer-exchange, after which the client's
// proxy would exchange its metadata first instead of speaking HTTP.
//
// Whether a sidecar that originates mutual TLS by a destination rule
// offers such values to a server outside the mesh is not said by the
// mesh: this map and entranceProtocols are the one place that
// knows of them.
var istioProtocols = map[string]string{
	"istio":          "http/1.1",
	"istio-http/1.0": "http/1.1",
	"istio-http/1.1": "http/1.1",
	"istio-h2":       "h2",
}

// entranceProtocols are the application protocols the entrance answers a
// client's offer with: h2 and HTTP/1.1, and the first of istioProtocols
// the client offers when it offers neither.
func entranceProtocols(offered []string) []string {
	protos := []string{"h2", "http/1.1"}
	for _, p := range offered {
		if p == "h2" || p == "http/1.1" {
			return protos
		}
	}
	for _, p := range offered {
		if _, ok := istioProtocols[p]; ok {
			return append(protos, p)
		}
	}
	return protos
}

// serveHTTP1 serves HTTP/1.1 on a connection whose protocol net/http does
// not know, which it would close: a server for that one connection, to
// which it is a plain connection. h, net/http's wrapper of the handler,
// still gives each request the connection's TLS state.
func serveHTTP1(s *http.Server, c *tls.Conn, h http.Handler) {
	l := &oneConn{c: c, done: make(chan struct{})}
	one := &http.Server{Handler: h, ReadHeaderTimeout: s.ReadHeaderTimeout, ErrorLog: s.ErrorLog}
	_ = one.Serve(l)
}

// serveHTTP2 serves HTTP/2 on a connection whose protocol net/http does
// not know, as serveHTTP1 does HTTP/1.1: net/http serves HTTP/2 without
// TLSNextProto since Go 1.27 and has no function to hand a connection
// to, so a server for that one connection takes it as HTTP/2 with prior
// knowledge, which it is once the TLS below is undone.
func serveHTTP2(s *http.Server, c *tls.Conn, h http.Handler) {
	l := &oneConn{c: c, done: make(chan struct{})}
	one := &http.Server{Handler: h, ReadHeaderTimeout: s.ReadHeaderTimeout, ErrorLog: s.ErrorLog,
		HTTP2: s.HTTP2, Protocols: new(http.Protocols)}
	one.Protocols.SetUnencryptedHTTP2(true)
	_ = one.Serve(l)
}

// oneConn is a listener that accepts one connection, and ends when that
// connection is closed.
type oneConn struct {
	c     net.Conn
	done  chan struct{}
	taken bool
}

func (l *oneConn) Accept() (net.Conn, error) {
	if !l.taken {
		l.taken = true
		return &closing{Conn: l.c, done: l.done}, nil
	}
	<-l.done
	return nil, net.ErrClosed
}

func (l *oneConn) Close() error   { return nil }
func (l *oneConn) Addr() net.Addr { return l.c.LocalAddr() }

// closing is a connection that says when it is closed; it hides the
// *tls.Conn from the server.
type closing struct {
	net.Conn
	done chan struct{}
	once sync.Once
}

func (c *closing) Close() error {
	c.once.Do(func() { close(c.done) })
	return c.Conn.Close()
}

// spiffeID is the SPIFFE ID of a client's certificate: the one URI of its
// leaf, of the scheme spiffe.
func spiffeID(chain []*x509.Certificate) (string, error) {
	if len(chain) == 0 {
		return "", errors.New("no client certificate")
	}
	uris := chain[0].URIs
	if len(uris) != 1 || uris[0].Scheme != "spiffe" || uris[0].Host == "" {
		return "", errors.New("the client's certificate has no SPIFFE ID: the entrance takes one with a single URI, a SPIFFE ID")
	}
	return uris[0].String(), nil
}

// Entrance serves the ports that name their clients (ADR 0071): a request
// for <port>--<sandbox>--<namespace>.<domain>, over EntranceTLS, goes to
// that port as at a public port when the client's ID is among the port's
// clients, and is refused before the sandbox is woken when it is not. by
// is the sandbox API's ID, which the header names beside the client's.
func (srv *Server) Entrance(domain, by string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var id string
		if r.TLS != nil {
			id, _ = spiffeID(r.TLS.PeerCertificates)
		}
		if id == "" {
			http.Error(w, "the entrance takes a client certificate with a SPIFFE ID", http.StatusForbidden)
			return
		}
		s, port, ok := srv.servedPort(w, r, domain, sandboxv1.ScopeCluster)
		if !ok {
			return
		}
		addr, _, _ := net.SplitHostPort(r.RemoteAddr)
		if !sandbox.Admits(sandbox.Clients(s, port), id) {
			srv.Records.Info("http", "kind", "http", "namespace", s.Namespace, "sandbox", s.Name, "port", port,
				"method", r.Method, "path", cut(r.URL.Path, 256), "status", http.StatusForbidden,
				"client", addr, "clientID", id, "error", "not a client of the port")
			http.Error(w, fmt.Sprintf("%s is not a client of port %d of sandbox %s in %s", id, port, s.Name, s.Namespace), http.StatusForbidden)
			return
		}
		srv.pipe(w, r, s, port, func(pr *httputil.ProxyRequest) { setClientCert(pr.Out.Header, by, id) },
			"client", addr, "clientID", id)
	})
}

// setClientCert replaces whatever a client sent in ClientCertHeader with
// the sandbox API's own value.
func setClientCert(h http.Header, by, id string) {
	v := "URI=" + xfccValue(id)
	if by != "" {
		v = "By=" + xfccValue(by) + ";" + v
	}
	h.Del(ClientCertHeader)
	h.Set(ClientCertHeader, v)
}

// xfccValue quotes a value that holds one of the format's separators, as
// Envoy does.
func xfccValue(v string) string {
	if !strings.ContainsAny(v, `,;="`) {
		return v
	}
	return `"` + strings.ReplaceAll(v, `"`, `\"`) + `"`
}
