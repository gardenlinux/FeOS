// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandboxapi

import (
	"bufio"
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/gardenlinux/feos/go/pki"
	sandboxv1 "github.com/gardenlinux/feos/kubernetes/api/v1alpha1"
	"github.com/gardenlinux/feos/kubernetes/internal/sandbox"
)

const (
	frontend = "spiffe://cluster.local/ns/shop/sa/frontend"
	stranger = "spiffe://cluster.local/ns/shop/sa/stranger"
	host     = "8080--box--agents.entrance.example"
)

// meshCA is a throwaway root of a mesh's workloads.
type meshCA struct {
	cert *x509.Certificate
	key  crypto.Signer
	// The workloads' key, one for all of them.
	wkey crypto.Signer
}

// meshKey makes a key of a mesh's CA or workloads.
type meshKey func() (crypto.Signer, error)

// The keys of Istio's CA and workloads: RSA 2048 by default, and P-256
// with ECC_SIGNATURE_ALGORITHM=ECDSA and a CA of the owner's.
var (
	meshRSA2048 meshKey = func() (crypto.Signer, error) { return rsa.GenerateKey(rand.Reader, 2048) }
	meshP256    meshKey = func() (crypto.Signer, error) { return ecdsa.GenerateKey(elliptic.P256(), rand.Reader) }
	meshKeys            = map[string]meshKey{"RSA 2048": meshRSA2048, "P-256": meshP256}
)

// newMeshCA is a mesh with Istio's default keys, RSA 2048.
func newMeshCA(t *testing.T) *meshCA { return newMeshCAOf(t, meshRSA2048) }

func newMeshCAOf(t *testing.T, newKey meshKey) *meshCA {
	t.Helper()
	key, err := newKey()
	if err != nil {
		t.Fatal(err)
	}
	wkey, err := newKey()
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "mesh root"},
		NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := x509.ParseCertificate(der)
	return &meshCA{cert: c, key: key, wkey: wkey}
}

func (m *meshCA) pool() *x509.CertPool {
	p := x509.NewCertPool()
	p.AddCert(m.cert)
	return p
}

// workload is a client certificate with the URIs given, as a mesh gives
// its workloads.
func (m *meshCA) workload(t *testing.T, uris ...string) tls.Certificate {
	t.Helper()
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(2), NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth}}
	for _, u := range uris {
		p, _ := url.Parse(u)
		tmpl.URIs = append(tmpl.URIs, p)
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, m.cert, m.wkey.Public(), m.key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: m.wkey}
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

type entrance struct {
	addr    string
	issuer  *pki.Issuer
	by      string
	roots   atomic.Pointer[x509.CertPool]
	records *lockedBuffer
}

// startEntrance serves the entrance with a sandbox API's certificate of a
// throwaway installation CA, for one sandbox whose port 8080 names
// frontend as its client. The sandbox has expired: a request that wakes
// it is answered 409, so a refusal (403) shows that it was not woken.
func startEntrance(t *testing.T, roots *x509.CertPool) *entrance {
	t.Helper()
	dir := t.TempDir()
	if err := pki.InitCA(pki.InitCAOptions{RootDir: filepath.Join(dir, "root"), Dir: filepath.Join(dir, "issuer"),
		TrustDomain: "sandboxes.test", ControlPlaneDomain: "feos-system.svc", DNSDomains: []string{"svc"}}); err != nil {
		t.Fatal(err)
	}
	iss, err := pki.LoadIssuer(filepath.Join(dir, "issuer"), "sandboxes.test")
	if err != nil {
		t.Fatal(err)
	}
	cert, err := NewCert(iss, time.Hour, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}

	s := &sandboxv1.Sandbox{ObjectMeta: metav1.ObjectMeta{Namespace: "agents", Name: "box"}}
	s.Status.Phase = sandboxv1.PhaseExpired
	s.Status.Resolved = &sandboxv1.SandboxSpec{Ports: []sandboxv1.PortSpec{{Port: 8080, Clients: []string{frontend}}}}
	s.Status.Endpoints = &sandboxv1.Endpoints{Ports: []sandboxv1.PortEndpoint{
		{Port: 8080, Host: host, URL: "https://" + host + "/", From: "spec", Scope: sandboxv1.ScopeCluster}}}
	scheme := runtime.NewScheme()
	_ = sandboxv1.AddToScheme(scheme)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(s).
		WithIndex(&sandboxv1.Sandbox{}, sandbox.HostIndex, func(o client.Object) []string {
			var out []string
			for _, e := range o.(*sandboxv1.Sandbox).Status.Endpoints.Ports {
				out = append(out, e.Host)
			}
			return out
		}).Build()

	e := &entrance{issuer: iss, by: cert.ID(), records: &lockedBuffer{}}
	e.roots.Store(roots)
	api := &Server{Sandboxes: &sandbox.Reconciler{C: c, API: c, Log: slog.New(slog.DiscardHandler)},
		WakeTimeout: 5 * time.Second, Log: slog.New(slog.DiscardHandler), Records: slog.New(slog.NewJSONHandler(e.records, nil))}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := EntranceServer("", api.Entrance("entrance.example", e.by), cert.GetCertificate,
		func(context.Context) (*x509.CertPool, error) { return e.roots.Load(), nil })
	srv.ErrorLog = log.New(io.Discard, "", 0)
	go func() { _ = srv.ServeTLS(ln, "", "") }()
	t.Cleanup(func() { _ = srv.Close() })
	e.addr = ln.Addr().String()
	return e
}

// tlsConfig is a client's TLS for the entrance, which verifies the sandbox
// API as a mesh's proxy does: by the installation's roots and the sandbox
// API's ID, not by a DNS name.
func (e *entrance) tlsConfig(certs ...tls.Certificate) *tls.Config {
	return &tls.Config{Certificates: certs, ServerName: "entrance.example",
		InsecureSkipVerify: true, VerifyConnection: verifyServer(e.issuer.Bundle(), e.by)}
}

// verifyServer verifies a server's chain by roots and its leaf's one URI as
// id, and names no DNS name.
func verifyServer(roots *x509.CertPool, id string) func(tls.ConnectionState) error {
	return func(cs tls.ConnectionState) error {
		if len(cs.PeerCertificates) == 0 {
			return errors.New("no server certificate")
		}
		inter := x509.NewCertPool()
		for _, c := range cs.PeerCertificates[1:] {
			inter.AddCert(c)
		}
		leaf := cs.PeerCertificates[0]
		if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, Intermediates: inter,
			KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}); err != nil {
			return err
		}
		if len(leaf.URIs) != 1 || leaf.URIs[0].String() != id {
			return fmt.Errorf("server URIs %v, not %s", leaf.URIs, id)
		}
		return nil
	}
}

// get fetches https://<host>/ at the entrance with the client's
// certificates, over HTTP/2 when h2.
func (e *entrance) get(t *testing.T, host string, h2 bool, certs ...tls.Certificate) (int, string, error) {
	t.Helper()
	tr := &http.Transport{TLSClientConfig: e.tlsConfig(certs...), ForceAttemptHTTP2: h2,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", e.addr)
		}}
	defer tr.CloseIdleConnections()
	resp, err := (&http.Client{Transport: tr, Timeout: 10 * time.Second}).Get("https://" + host + "/")
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if h2 && resp.ProtoMajor != 2 {
		t.Errorf("%s, not HTTP/2", resp.Proto)
	}
	return resp.StatusCode, string(b), nil
}

// The entrance takes a mesh's workloads with Istio's keys of either kind.
func TestEntranceAdmitsItsClientsAndRefusesOthersWithoutWaking(t *testing.T) {
	for name, k := range meshKeys {
		t.Run(name, func(t *testing.T) { entranceAdmits(t, newMeshCAOf(t, k)) })
	}
}

func entranceAdmits(t *testing.T, mesh *meshCA) {
	e := startEntrance(t, mesh.pool())

	code, body, err := e.get(t, host, false, mesh.workload(t, stranger))
	if err != nil {
		t.Fatal(err)
	}
	if code != http.StatusForbidden || !strings.Contains(body, "is not a client of port 8080") {
		t.Fatalf("a stranger: %d %q", code, body)
	}
	if rec := e.records.String(); !strings.Contains(rec, `"clientID":"`+stranger+`"`) || !strings.Contains(rec, `"status":403`) {
		t.Fatalf("the sandbox API's line: %s", rec)
	}

	// Admitted: the expired sandbox is woken, and answers so.
	for _, h2 := range []bool{false, true} {
		code, body, err = e.get(t, host, h2, mesh.workload(t, frontend))
		if err != nil {
			t.Fatal(err)
		}
		if code != http.StatusConflict || !strings.Contains(body, "Expired") {
			t.Fatalf("the client (h2 %v): %d %q", h2, code, body)
		}
	}

	// The port's name at the public domain, and an unknown one.
	for _, h := range []string{"8080--box--agents.boxed.example", "9090--box--agents.entrance.example"} {
		code, _, err = e.get(t, h, false, mesh.workload(t, frontend))
		if err != nil || code != http.StatusNotFound {
			t.Fatalf("%s: %d %v", h, code, err)
		}
	}
}

func TestEntranceTakesOnlyVerifiedSPIFFEClients(t *testing.T) {
	mesh, other := newMeshCA(t), newMeshCA(t)
	e := startEntrance(t, mesh.pool())
	for name, certs := range map[string][]tls.Certificate{
		"no certificate":  nil,
		"another root":    {other.workload(t, frontend)},
		"no URI":          {mesh.workload(t)},
		"two URIs":        {mesh.workload(t, frontend, stranger)},
		"not a SPIFFE ID": {mesh.workload(t, "https://cluster.local/ns/shop/sa/frontend")},
	} {
		if code, _, err := e.get(t, host, false, certs...); err == nil {
			t.Errorf("%s: admitted to the handshake, %d", name, code)
		}
	}
	// A new root is taken at the next handshake.
	e.roots.Store(other.pool())
	if code, _, err := e.get(t, host, false, other.workload(t, frontend)); err != nil || code != http.StatusConflict {
		t.Fatalf("after the roots changed: %d %v", code, err)
	}
	if _, _, err := e.get(t, host, false, mesh.workload(t, frontend)); err == nil {
		t.Fatal("a root taken away still admits")
	}
}

func TestEntranceTakesAnIstioALPNAsHTTP1(t *testing.T) {
	mesh := newMeshCA(t)
	e := startEntrance(t, mesh.pool())
	cfg := e.tlsConfig(mesh.workload(t, stranger))
	cfg.NextProtos = []string{"istio-peer-exchange", "istio"}
	conn, err := tls.Dial("tcp", e.addr, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if p := conn.ConnectionState().NegotiatedProtocol; p != "istio" {
		t.Fatalf("negotiated %q", p)
	}
	if _, err := io.WriteString(conn, "GET / HTTP/1.1\r\nHost: "+host+"\r\nConnection: close\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status %d", resp.StatusCode)
	}
}

func TestEntranceTakesIstioH2AsHTTP2(t *testing.T) {
	mesh := newMeshCA(t)
	e := startEntrance(t, mesh.pool())
	cfg := e.tlsConfig(mesh.workload(t, frontend))
	cfg.NextProtos = []string{"istio-h2"}
	conn, err := tls.Dial("tcp", e.addr, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// HTTP/2's preface and an empty SETTINGS frame; the server answers
	// with its SETTINGS frame (type 4).
	if _, err := io.WriteString(conn, "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n\x00\x00\x00\x04\x00\x00\x00\x00\x00"); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	frame := make([]byte, 9)
	if _, err := io.ReadFull(conn, frame); err != nil {
		t.Fatal(err)
	}
	if frame[3] != 4 {
		t.Fatalf("frame type %d, not SETTINGS", frame[3])
	}

	// A request over istio-h2 is the entrance's as over h2: the handler
	// has the client's ID, and admits the port's client alone.
	for _, c := range []struct {
		id   string
		code int
		body string
	}{{frontend, http.StatusConflict, "Expired"}, {stranger, http.StatusForbidden, "is not a client of port 8080"}} {
		cfg := e.tlsConfig(mesh.workload(t, c.id))
		cfg.NextProtos = []string{"istio-h2"}
		tr := &http.Transport{Protocols: new(http.Protocols),
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				conn, err := (&tls.Dialer{Config: cfg}).DialContext(ctx, "tcp", e.addr)
				if err == nil && conn.(*tls.Conn).ConnectionState().NegotiatedProtocol != "istio-h2" {
					return nil, errors.New("istio-h2 not negotiated")
				}
				return conn, err
			}}
		tr.Protocols.SetUnencryptedHTTP2(true)
		resp, err := (&http.Client{Transport: tr, Timeout: 10 * time.Second}).Get("http://" + host + "/")
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		tr.CloseIdleConnections()
		if resp.ProtoMajor != 2 || resp.StatusCode != c.code || !strings.Contains(string(b), c.body) {
			t.Fatalf("%s over istio-h2: %s %d %q", c.id, resp.Proto, resp.StatusCode, b)
		}
	}
}

func TestEntranceProtocols(t *testing.T) {
	for _, c := range []struct {
		offered []string
		extra   string
	}{
		{[]string{"h2", "http/1.1"}, ""},
		{[]string{"istio", "http/1.1"}, ""},
		{[]string{"istio-peer-exchange", "istio"}, "istio"},
		{[]string{"istio-http/1.1"}, "istio-http/1.1"},
		{[]string{"istio-h2"}, "istio-h2"},
		{[]string{"istio-peer-exchange"}, ""},
		{nil, ""},
	} {
		got := entranceProtocols(c.offered)
		want := []string{"h2", "http/1.1"}
		if c.extra != "" {
			want = append(want, c.extra)
		}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("%v: %v, want %v", c.offered, got, want)
		}
	}
}

func TestClientCertHeaderIsTheSandboxAPIs(t *testing.T) {
	h := http.Header{}
	h.Add("x-forwarded-client-cert", "URI=spiffe://cluster.local/ns/x/sa/forged")
	h.Add("X-Forwarded-Client-Cert", "By=me")
	setClientCert(h, "spiffe://sandboxes.test/feos/sandbox-api", frontend)
	if got := h.Values(ClientCertHeader); len(got) != 1 || got[0] != "By=spiffe://sandboxes.test/feos/sandbox-api;URI="+frontend {
		t.Fatalf("header %q", got)
	}
	setClientCert(h, "", "spiffe://cluster.local/ns/a;b/sa/c")
	if got := h.Get(ClientCertHeader); got != `URI="spiffe://cluster.local/ns/a;b/sa/c"` {
		t.Fatalf("header %q", got)
	}
}
