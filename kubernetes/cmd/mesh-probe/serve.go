// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

type serveOptions struct {
	listen        string
	cert          string
	key           string
	clientRoots   string
	clientID      stringsFlag
	requireClient bool
	pick          string
	timeout       time.Duration
}

// hello is what a client offered in its ClientHello.
type hello struct {
	SNI              string   `json:"sni"`
	ALPN             []string `json:"alpn"`
	SignatureSchemes []string `json:"signature_schemes"`
	Versions         []string `json:"versions"`
	CipherSuites     []string `json:"cipher_suites"`
	ServerCertFits   bool     `json:"server_cert_fits"`
	ServerCertMisfit string   `json:"server_cert_misfit,omitempty"`
	SNIInCert        bool     `json:"sni_in_cert"`
	ALPNChosen       string   `json:"alpn_chosen"`
}

// peer is a connection's TLS as the handshake settled it.
type peer struct {
	Remote      string     `json:"remote"`
	Hello       *hello     `json:"hello,omitempty"`
	Version     string     `json:"version,omitempty"`
	Cipher      string     `json:"cipher,omitempty"`
	ALPN        string     `json:"alpn,omitempty"`
	ClientIDs   []string   `json:"client_ids,omitempty"`
	ClientChain []certInfo `json:"client_chain,omitempty"`
	VerifyError string     `json:"verify_error,omitempty"`
}

type peerKey struct{}

func runServe(ctx context.Context, args []string, stdout io.Writer) error {
	var o serveOptions
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.StringVar(&o.listen, "listen", ":8444", "the address to listen at")
	fs.StringVar(&o.cert, "cert", "", "the server's chain, PEM (cert.pem of issue --kind server)")
	fs.StringVar(&o.key, "key", "", "the server's key, PEM")
	fs.StringVar(&o.clientRoots, "client-roots", "", "verify clients by these roots, PEM: the mesh's root-cert.pem")
	fs.Var(&o.clientID, "client-id", "admit only clients with this URI (repeatable; a trailing * matches a prefix); none: every verified client")
	fs.BoolVar(&o.requireClient, "require-client-cert", true, "refuse a client without a certificate; false: verify one when it is sent")
	fs.StringVar(&o.pick, "alpn-pick", "http", "the protocol chosen from the client's ALPN: http (h2, else http/1.1, else the first offered), first (the first offered) or none (no ALPN in the answer)")
	fs.DurationVar(&o.timeout, "handshake-timeout", 10*time.Second, "for each handshake")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ln, err := net.Listen("tcp", o.listen)
	if err != nil {
		return err
	}
	log := slog.New(slog.NewJSONHandler(stdout, nil))
	return serve(ctx, o, ln, log)
}

// serve takes TLS 1.3 connections at ln with any ALPN the client offers,
// logs each handshake, and answers HTTP/1.1 or HTTP/2 (by the client's
// preface, whatever ALPN said) with a JSON echo of the request and of the
// client's certificate.
func serve(ctx context.Context, o serveOptions, ln net.Listener, log *slog.Logger) error {
	if o.cert == "" || o.key == "" || o.clientRoots == "" {
		return errors.New("--cert, --key and --client-roots are required")
	}
	switch o.pick {
	case "http", "first", "none":
	default:
		return fmt.Errorf("--alpn-pick %q: http, first or none", o.pick)
	}
	kp, err := tls.LoadX509KeyPair(o.cert, o.key)
	if err != nil {
		return err
	}
	roots, err := readRoots(o.clientRoots)
	if err != nil {
		return err
	}
	log.Info("serving", "addr", ln.Addr().String(), "server", describe(kp.Leaf), "alpn_pick", o.pick, "client_ids", o.clientID.vals)

	conns := &chanListener{ch: make(chan net.Conn), done: make(chan struct{}), addr: ln.Addr()}
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	srv := &http.Server{
		Handler:           http.HandlerFunc(echo),
		Protocols:         &protocols,
		ReadHeaderTimeout: 10 * time.Second,
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			if pc, ok := c.(*servedConn); ok {
				return context.WithValue(ctx, peerKey{}, pc.peer)
			}
			return ctx
		},
		ErrorLog: slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}
	go func() {
		<-ctx.Done()
		ln.Close()
		conns.Close()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	go func() { _ = srv.Serve(conns) }()

	for {
		raw, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		go handshake(o, kp, roots, raw, conns, log)
	}
}

func handshake(o serveOptions, kp tls.Certificate, roots *x509.CertPool, raw net.Conn, conns *chanListener, log *slog.Logger) {
	p := &peer{Remote: raw.RemoteAddr().String()}
	auth := tls.RequireAnyClientCert
	if !o.requireClient {
		auth = tls.RequestClientCert
	}
	base := &tls.Config{
		MinVersion:   tls.VersionTLS13,
		MaxVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{kp},
		ClientAuth:   auth,
		VerifyConnection: func(cs tls.ConnectionState) error {
			p.ClientChain = describeChain(cs.PeerCertificates)
			if len(cs.PeerCertificates) == 0 && !o.requireClient {
				return nil
			}
			if err := verifyPeer(cs.PeerCertificates, roots, x509.ExtKeyUsageClientAuth, o.clientID.vals); err != nil {
				p.VerifyError = err.Error()
				return err
			}
			return nil
		},
	}
	cfg := &tls.Config{
		MinVersion: tls.VersionTLS13,
		GetConfigForClient: func(chi *tls.ClientHelloInfo) (*tls.Config, error) {
			h := &hello{SNI: chi.ServerName, ALPN: chi.SupportedProtos, ServerCertFits: true}
			for _, s := range chi.SignatureSchemes {
				h.SignatureSchemes = append(h.SignatureSchemes, s.String())
			}
			for _, v := range chi.SupportedVersions {
				h.Versions = append(h.Versions, tls.VersionName(v))
			}
			for _, c := range chi.CipherSuites {
				h.CipherSuites = append(h.CipherSuites, tls.CipherSuiteName(c))
			}
			// Whether the client can take the server's certificate by its
			// key and signatures; the name is apart, since the sandbox API
			// is verified by its URI.
			nameless := *chi
			nameless.ServerName = ""
			if err := nameless.SupportsCertificate(&kp); err != nil {
				h.ServerCertFits, h.ServerCertMisfit = false, err.Error()
			}
			h.SNIInCert = chi.ServerName != "" && kp.Leaf.VerifyHostname(chi.ServerName) == nil
			h.ALPNChosen = pickALPN(o.pick, chi.SupportedProtos)
			p.Hello = h
			c := base.Clone()
			if h.ALPNChosen != "" {
				c.NextProtos = []string{h.ALPNChosen}
			}
			return c, nil
		},
	}
	conn := tls.Server(raw, cfg)
	ctx, cancel := context.WithTimeout(context.Background(), o.timeout)
	defer cancel()
	if err := conn.HandshakeContext(ctx); err != nil {
		log.Warn("handshake failed", "error", err.Error(), "peer", p)
		conn.Close()
		return
	}
	cs := conn.ConnectionState()
	p.Version, p.Cipher, p.ALPN = tls.VersionName(cs.Version), tls.CipherSuiteName(cs.CipherSuite), cs.NegotiatedProtocol
	if len(cs.PeerCertificates) > 0 {
		for _, u := range cs.PeerCertificates[0].URIs {
			p.ClientIDs = append(p.ClientIDs, u.String())
		}
	}
	log.Info("handshake", "peer", p)
	sc := &servedConn{Conn: conn, peer: p, log: log}
	select {
	case conns.ch <- sc:
	case <-conns.done:
		conn.Close()
	}
}

// pickALPN chooses the answer to a client's ALPN, so that any offer is
// taken: Go's server otherwise refuses a client whose protocols it does not
// list.
func pickALPN(mode string, offered []string) string {
	if len(offered) == 0 || mode == "none" {
		return ""
	}
	if mode == "http" {
		for _, p := range []string{"h2", "http/1.1"} {
			if slices.Contains(offered, p) {
				return p
			}
		}
	}
	return offered[0]
}

// servedConn is a handshaken connection handed to net/http as a plain one,
// so that net/http speaks what the client speaks and not what ALPN said;
// it logs the first bytes the client sent once it is closed, to show what
// a client that speaks no HTTP sent.
type servedConn struct {
	net.Conn
	peer *peer
	log  *slog.Logger

	mu    sync.Mutex
	first []byte
	in    int
	out   int
	once  sync.Once
}

func (c *servedConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	c.mu.Lock()
	if room := 64 - len(c.first); room > 0 {
		c.first = append(c.first, b[:min(n, room)]...)
	}
	c.in += n
	c.mu.Unlock()
	return n, err
}

func (c *servedConn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	c.mu.Lock()
	c.out += n
	c.mu.Unlock()
	return n, err
}

func (c *servedConn) Close() error {
	c.once.Do(func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.log.Info("closed", "remote", c.peer.Remote, "alpn", c.peer.ALPN, "client_ids", c.peer.ClientIDs,
			"bytes_in", c.in, "bytes_out", c.out, "first_bytes", fmt.Sprintf("%q", c.first))
	})
	return c.Conn.Close()
}

// chanListener hands net/http the connections that completed a handshake.
type chanListener struct {
	ch   chan net.Conn
	done chan struct{}
	once sync.Once
	addr net.Addr
}

func (l *chanListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *chanListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *chanListener) Addr() net.Addr { return l.addr }

// echoBody is the answer: the request and who sent it.
type echoBody struct {
	Method  string      `json:"method"`
	Path    string      `json:"path"`
	Host    string      `json:"host"`
	Proto   string      `json:"proto"`
	Headers http.Header `json:"headers"`
	Peer    *peer       `json:"peer"`
}

func echo(w http.ResponseWriter, r *http.Request) {
	p, _ := r.Context().Value(peerKey{}).(*peer)
	b := echoBody{Method: r.Method, Path: r.URL.RequestURI(), Host: r.Host, Proto: r.Proto, Headers: r.Header, Peer: p}
	if p != nil && len(p.ClientIDs) > 0 {
		w.Header().Set("X-Mesh-Probe-Client", strings.Join(p.ClientIDs, ","))
	}
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(b)
}
