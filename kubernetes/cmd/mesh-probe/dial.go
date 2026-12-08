// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"
)

// matrix is what --matrix offers, one connection per entry: no ALPN, the
// web's, and the names Istio's proxies use among themselves.
var matrix = [][]string{
	{},
	{"h2", "http/1.1"},
	{"istio"},
	{"istio-peer-exchange", "istio"},
	{"istio-http/1.1"},
	{"istio-h2"},
}

type dialOptions struct {
	addr     string
	sni      string
	host     string
	path     string
	method   string
	cert     string
	key      string
	alpn     []string
	roots    string
	serverID stringsFlag
	insecure bool
	plain    bool
	proto    string
	timeout  time.Duration
	maxBody  int
}

// dialResult is one connection: the handshake as both sides settled it,
// the server's chain, what the server asked of the client's certificate,
// and the HTTP exchange, or the error where it stopped.
type dialResult struct {
	Addr               string           `json:"addr"`
	SNI                string           `json:"sni,omitempty"`
	ALPNOffered        []string         `json:"alpn_offered"`
	Plain              bool             `json:"plain,omitempty"`
	TLS                *tlsInfo         `json:"tls,omitempty"`
	HandshakeError     string           `json:"handshake_error,omitempty"`
	CertificateRequest *certRequestInfo `json:"certificate_request,omitempty"`
	ServerChain        []certInfo       `json:"server_chain,omitempty"`
	Verify             string           `json:"verify,omitempty"`
	VerifyError        string           `json:"verify_error,omitempty"`
	HTTP               *httpInfo        `json:"http,omitempty"`
	HTTPError          string           `json:"http_error,omitempty"`
	ElapsedMS          int64            `json:"elapsed_ms"`
}

type tlsInfo struct {
	Version string `json:"version"`
	Cipher  string `json:"cipher"`
	ALPN    string `json:"alpn"`
}

// certRequestInfo is the server's CertificateRequest: whom it accepts and
// which signatures; and whether the client's certificate fits them. The
// probe sends its certificate either way, so that the server decides.
type certRequestInfo struct {
	AcceptableCAs    []string `json:"acceptable_cas,omitempty"`
	SignatureSchemes []string `json:"signature_schemes"`
	Fits             bool     `json:"fits"`
	Misfit           string   `json:"misfit,omitempty"`
}

type httpInfo struct {
	Proto         string      `json:"proto"`
	Status        int         `json:"status"`
	Headers       http.Header `json:"headers"`
	Body          string      `json:"body"`
	BodyTruncated bool        `json:"body_truncated,omitempty"`
}

func runDial(ctx context.Context, args []string, stdout io.Writer) error {
	var o dialOptions
	var alpn stringsFlag
	var runMatrix bool
	fs := flag.NewFlagSet("dial", flag.ContinueOnError)
	fs.StringVar(&o.addr, "addr", "", "host:port to dial")
	fs.StringVar(&o.sni, "sni", "", "the server name sent in the ClientHello; empty: none")
	fs.StringVar(&o.host, "host", "", "the HTTP Host; empty: --sni, else --addr")
	fs.StringVar(&o.path, "path", "/", "the path to GET")
	fs.StringVar(&o.method, "method", http.MethodGet, "the HTTP method")
	fs.StringVar(&o.cert, "cert", "", "the client's chain, PEM (cert.pem of issue)")
	fs.StringVar(&o.key, "key", "", "the client's key, PEM (key.pem of issue)")
	fs.Var(&alpn, "alpn", "a protocol to offer in ALPN (repeatable; none: no ALPN)")
	fs.StringVar(&o.roots, "roots", "", "verify the server's chain by these roots, PEM, without a host name")
	fs.Var(&o.serverID, "server-id", "the server's leaf must carry this URI (repeatable; a trailing * matches a prefix)")
	fs.BoolVar(&o.insecure, "insecure-skip-verify", false, "do not verify the server; print its chain")
	fs.BoolVar(&o.plain, "plain", false, "plain HTTP without TLS: for a client whose own sidecar originates the TLS")
	fs.StringVar(&o.proto, "proto", "auto", "the HTTP spoken over the connection: auto (h2 where ALPN chose h2 or istio-h2), http1 or h2")
	fs.DurationVar(&o.timeout, "timeout", 10*time.Second, "for each connection, handshake and request")
	fs.IntVar(&o.maxBody, "max-body", 1024, "bytes of the body printed")
	fs.BoolVar(&runMatrix, "matrix", false, "dial once per ALPN set of the matrix and print one line each")
	if err := fs.Parse(args); err != nil {
		return err
	}
	o.alpn = alpn.vals
	if o.addr == "" {
		return errors.New("--addr is required")
	}
	if !o.plain && o.roots == "" && !o.insecure {
		return errors.New("give --roots or --insecure-skip-verify")
	}
	if !o.plain && (o.cert == "") != (o.key == "") {
		return errors.New("--cert and --key go together")
	}
	enc := json.NewEncoder(stdout)
	if !runMatrix {
		enc.SetIndent("", "  ")
		return enc.Encode(dial(ctx, o))
	}
	if o.plain {
		return errors.New("--matrix is for TLS")
	}
	for _, set := range matrix {
		v := o
		v.alpn = set
		if err := enc.Encode(dial(ctx, v)); err != nil {
			return err
		}
	}
	return nil
}

// dial opens one connection, handshakes, and sends one request over it.
// Every failure is in the result, not an error.
func dial(ctx context.Context, o dialOptions) *dialResult {
	start := time.Now()
	res := &dialResult{Addr: o.addr, SNI: o.sni, ALPNOffered: append([]string{}, o.alpn...), Plain: o.plain}
	defer func() { res.ElapsedMS = time.Since(start).Milliseconds() }()
	ctx, cancel := context.WithTimeout(ctx, o.timeout)
	defer cancel()

	if o.plain {
		raw, err := (&net.Dialer{}).DialContext(ctx, "tcp", o.addr)
		if err != nil {
			res.HandshakeError = err.Error()
			return res
		}
		request(ctx, o, res, raw, false)
		return res
	}

	cfg, err := clientConfig(o, res)
	if err != nil {
		res.HandshakeError = err.Error()
		return res
	}
	raw, err := (&net.Dialer{}).DialContext(ctx, "tcp", o.addr)
	if err != nil {
		res.HandshakeError = err.Error()
		return res
	}
	conn := tls.Client(raw, cfg)
	if err := conn.HandshakeContext(ctx); err != nil {
		res.HandshakeError = err.Error()
		conn.Close()
		return res
	}
	cs := conn.ConnectionState()
	res.TLS = &tlsInfo{Version: tls.VersionName(cs.Version), Cipher: tls.CipherSuiteName(cs.CipherSuite), ALPN: cs.NegotiatedProtocol}
	h2 := o.proto == "h2" || o.proto == "auto" && (cs.NegotiatedProtocol == "h2" || cs.NegotiatedProtocol == "istio-h2")
	// In TLS 1.3 the server judges the client's certificate after the
	// client has finished: a refusal arrives as an alert on the first
	// read, in http_error.
	request(ctx, o, res, conn, h2)
	return res
}

func clientConfig(o dialOptions, res *dialResult) (*tls.Config, error) {
	cfg := &tls.Config{
		MinVersion: tls.VersionTLS13,
		MaxVersion: tls.VersionTLS13,
		ServerName: o.sni,
		NextProtos: o.alpn,
		// The chain is verified below, by roots and URI, never by a host
		// name: as a SPIFFE verifier does.
		InsecureSkipVerify: true,
	}
	// Without --cert the probe sends no certificate, and still records
	// what the server asked for.
	var kp *tls.Certificate
	if o.cert != "" {
		c, err := tls.LoadX509KeyPair(o.cert, o.key)
		if err != nil {
			return nil, err
		}
		kp = &c
	}
	cfg.GetClientCertificate = func(cri *tls.CertificateRequestInfo) (*tls.Certificate, error) {
		info := &certRequestInfo{}
		for _, s := range cri.SignatureSchemes {
			info.SignatureSchemes = append(info.SignatureSchemes, s.String())
		}
		for _, dn := range cri.AcceptableCAs {
			info.AcceptableCAs = append(info.AcceptableCAs, dnString(dn))
		}
		res.CertificateRequest = info
		if kp == nil {
			info.Misfit = "no client certificate given"
			return &tls.Certificate{}, nil
		}
		info.Fits = true
		if err := cri.SupportsCertificate(kp); err != nil {
			info.Fits, info.Misfit = false, err.Error()
		}
		return kp, nil
	}
	var roots *x509.CertPool
	if !o.insecure {
		var err error
		if roots, err = readRoots(o.roots); err != nil {
			return nil, err
		}
		res.Verify = "roots"
		if len(o.serverID.vals) > 0 {
			res.Verify = "roots+id"
		}
	} else {
		res.Verify = "skipped"
	}
	cfg.VerifyConnection = func(cs tls.ConnectionState) error {
		res.ServerChain = describeChain(cs.PeerCertificates)
		if roots == nil {
			return nil
		}
		if err := verifyPeer(cs.PeerCertificates, roots, x509.ExtKeyUsageServerAuth, o.serverID.vals); err != nil {
			res.VerifyError = err.Error()
			return err
		}
		return nil
	}
	return cfg, nil
}

// request sends one request over conn, which it closes, in HTTP/1.1 or,
// with h2, in HTTP/2 with prior knowledge: the connection is handed to
// net/http as a plain one, so that the protocol is the probe's choice and
// not net/http's reading of ALPN.
func request(ctx context.Context, o dialOptions, res *dialResult, conn net.Conn, h2 bool) {
	defer conn.Close()
	used := false
	var protocols http.Protocols
	if h2 {
		protocols.SetUnencryptedHTTP2(true)
	} else {
		protocols.SetHTTP1(true)
	}
	tr := &http.Transport{
		Protocols:         &protocols,
		DisableKeepAlives: true,
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			if used {
				return nil, errors.New("the probe has one connection only")
			}
			used = true
			return plainConn{conn}, nil
		},
	}
	defer tr.CloseIdleConnections()
	host := o.host
	if host == "" {
		host = o.sni
	}
	if host == "" {
		host = o.addr
	}
	req, err := http.NewRequestWithContext(ctx, o.method, "http://"+host+o.path, nil)
	if err != nil {
		res.HTTPError = err.Error()
		return
	}
	req.Host = host
	resp, err := tr.RoundTrip(req)
	if err != nil {
		res.HTTPError = err.Error()
		return
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, int64(o.maxBody)+1))
	res.HTTP = &httpInfo{Proto: resp.Proto, Status: resp.StatusCode, Headers: resp.Header}
	if len(body) > o.maxBody {
		body, res.HTTP.BodyTruncated = body[:o.maxBody], true
	}
	res.HTTP.Body = string(body)
	if err != nil && !res.HTTP.BodyTruncated {
		res.HTTPError = "body: " + err.Error()
	}
}

// plainConn hides a *tls.Conn from net/http.
type plainConn struct{ net.Conn }

// dnString prints a DER-encoded distinguished name.
func dnString(der []byte) string {
	var seq pkix.RDNSequence
	if rest, err := asn1.Unmarshal(der, &seq); err != nil || len(rest) > 0 {
		return fmt.Sprintf("<%d bytes that do not parse>", len(der))
	}
	var n pkix.Name
	n.FillFromRDNSequence(&seq)
	return n.String()
}
