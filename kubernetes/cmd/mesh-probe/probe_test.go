// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gardenlinux/feos/go/pki"
)

const td = "sandboxes.feos.internal"

// newCA makes a throwaway CA as the installation makes its own
// (internal/ca) and returns the issuer's directory, which holds no root key.
func newCA(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	dir := filepath.Join(base, "issuer")
	if err := pki.InitCA(pki.InitCAOptions{
		RootDir: filepath.Join(base, "root"), Dir: dir, TrustDomain: td,
		ControlPlaneDomain: "feos-system.svc", DNSDomains: []string{"svc"},
	}); err != nil {
		t.Fatal(err)
	}
	return dir
}

func issueOpts(caDir, kind, key, out string) issueOptions {
	return issueOptions{caDir: caDir, trustDomain: td, kind: kind, key: key, ns: "team-a", identity: "agent",
		ttl: time.Hour, out: out, call: "auto"}
}

func readLeaf(t *testing.T, dir string) []*x509.Certificate {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "cert.pem"))
	if err != nil {
		t.Fatal(err)
	}
	var out []*x509.Certificate
	for _, der := range pemCerts(raw) {
		c, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, c)
	}
	return out
}

func TestIssueClient(t *testing.T) {
	ca := newCA(t)
	for _, tc := range []struct{ key, call, keyType string }{
		{"ed25519", callPod, "ed25519"},
		{"p256", callAddon, "ecdsa-P-256"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			out := t.TempDir()
			res, err := issue(context.Background(), issueOpts(ca, "client", tc.key, out))
			if err != nil {
				t.Fatal(err)
			}
			if res.Call != tc.call {
				t.Fatalf("issued by %s, refused %v; want %s", res.Call, res.Refused, tc.call)
			}
			if tc.key == "p256" && (len(res.Refused) != 1 || !strings.Contains(res.Refused[0].Error, "must be Ed25519")) {
				t.Fatalf("IssuePod should refuse P-256: %v", res.Refused)
			}
			want := "spiffe://" + td + "/ns/team-a/sandbox/agent"
			if res.ID != want || !slices.Equal(res.Leaf.URIs, []string{want}) {
				t.Fatalf("id %s, URIs %v", res.ID, res.Leaf.URIs)
			}
			if res.Leaf.KeyType != tc.keyType || !slices.Contains(res.Leaf.ExtKeyUsage, "clientAuth") {
				t.Fatalf("leaf %+v", res.Leaf)
			}
			chain := readLeaf(t, out)
			if len(chain) != 2 {
				t.Fatalf("chain of %d, want leaf and issuer", len(chain))
			}
			roots, err := readRoots(filepath.Join(out, "roots.pem"))
			if err != nil {
				t.Fatal(err)
			}
			if err := verifyPeer(chain, roots, x509.ExtKeyUsageClientAuth, []string{want}); err != nil {
				t.Fatal(err)
			}
			if fi, err := os.Stat(filepath.Join(out, "key.pem")); err != nil || fi.Mode().Perm() != 0o600 {
				t.Fatalf("key.pem: %v %v", fi, err)
			}
		})
	}
}

func TestIssueServer(t *testing.T) {
	ca := newCA(t)
	api := "spiffe://" + td + "/feos/sandbox-api"
	t.Run("ed25519 has the URI and the DNS names", func(t *testing.T) {
		res, err := issue(context.Background(), issueOpts(ca, "server", "ed25519", t.TempDir()))
		if err != nil {
			t.Fatal(err)
		}
		if res.Call != callPod || !slices.Equal(res.Leaf.URIs, []string{api}) ||
			!slices.Equal(res.Leaf.DNSNames, []string{"mesh-probe-entrance.mesh-probe.svc"}) ||
			!slices.Contains(res.Leaf.ExtKeyUsage, "serverAuth") {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("p256 has the URI and no DNS name", func(t *testing.T) {
		res, err := issue(context.Background(), issueOpts(ca, "server", "p256", t.TempDir()))
		if err != nil {
			t.Fatal(err)
		}
		if res.Call != callAddon || !slices.Equal(res.Leaf.URIs, []string{api}) || len(res.Leaf.DNSNames) != 0 ||
			len(res.Notes) != 1 || !slices.Equal(res.Leaf.ExtKeyUsage, []string{"serverAuth"}) {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("names under the control plane's domain are refused", func(t *testing.T) {
		o := issueOpts(ca, "server", "ed25519", t.TempDir())
		o.dns = stringsFlag{vals: []string{"feos-sandbox-api.feos-system.svc"}, set: true}
		o.call = "pod"
		if _, err := issue(context.Background(), o); err == nil {
			t.Fatal("issued a name of the control plane")
		}
	})
}

// The Secret's files are fetched one by one, never the root's key, into a
// temporary directory that is gone afterwards.
func TestLoadIssuerFetchesOnlyTheIssuersFiles(t *testing.T) {
	ca := newCA(t)
	tmp := t.TempDir()
	var asked []string
	o := issueOptions{trustDomain: td, tmpParent: tmp}
	iss, err := loadIssuerFrom(o, func(name string) ([]byte, error) {
		asked = append(asked, name)
		return os.ReadFile(filepath.Join(ca, name))
	})
	if err != nil {
		t.Fatal(err)
	}
	if iss.TrustDomain() != td {
		t.Fatal(iss.TrustDomain())
	}
	if slices.Contains(asked, pki.RootKeyFile) || len(asked) != 4 {
		t.Fatalf("asked for %v", asked)
	}
	if left, _ := os.ReadDir(tmp); len(left) != 0 {
		t.Fatalf("left behind %v", left)
	}
	if _, err := kubectlSecretFile(context.Background(), o, pki.RootKeyFile); err == nil {
		t.Fatal("kubectlSecretFile would read the root's key")
	}
}

func TestPickALPN(t *testing.T) {
	for _, tc := range []struct {
		mode    string
		offered []string
		want    string
	}{
		{"http", nil, ""},
		{"http", []string{"istio-peer-exchange", "istio", "h2"}, "h2"},
		{"http", []string{"istio", "http/1.1"}, "http/1.1"},
		{"http", []string{"istio-peer-exchange", "istio"}, "istio-peer-exchange"},
		{"first", []string{"istio", "h2"}, "istio"},
		{"none", []string{"h2"}, ""},
	} {
		if got := pickALPN(tc.mode, tc.offered); got != tc.want {
			t.Errorf("pickALPN(%s, %v) = %q, want %q", tc.mode, tc.offered, got, tc.want)
		}
	}
}

// startServe runs serve on loopback and returns its address and its log.
func startServe(t *testing.T, o serveOptions) (string, *syncBuffer) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	buf := &syncBuffer{}
	log := slog.New(slog.NewJSONHandler(buf, nil))
	done := make(chan error, 1)
	go func() { done <- serve(ctx, o, ln, log) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	return ln.Addr().String(), buf
}

// The probe against itself: a sandbox's certificate of each key type to a
// sandbox API's of each, over every ALPN set of the matrix.
func TestDialServe(t *testing.T) {
	ca := newCA(t)
	api := "spiffe://" + td + "/feos/sandbox-api"
	sandbox := "spiffe://" + td + "/ns/team-a/sandbox/agent"
	for _, serverKey := range []string{"ed25519", "p256"} {
		srvDir := t.TempDir()
		if _, err := issue(context.Background(), issueOpts(ca, "server", serverKey, srvDir)); err != nil {
			t.Fatal(err)
		}
		addr, _ := startServe(t, serveOptions{
			cert: filepath.Join(srvDir, "cert.pem"), key: filepath.Join(srvDir, "key.pem"),
			clientRoots: filepath.Join(srvDir, "roots.pem"), requireClient: true, pick: "http", timeout: 5 * time.Second,
		})
		for _, clientKey := range []string{"ed25519", "p256"} {
			cliDir := t.TempDir()
			if _, err := issue(context.Background(), issueOpts(ca, "client", clientKey, cliDir)); err != nil {
				t.Fatal(err)
			}
			for _, alpn := range matrix {
				name := serverKey + "/" + clientKey + "/[" + strings.Join(alpn, ",") + "]"
				t.Run(name, func(t *testing.T) {
					res := dial(context.Background(), dialOptions{
						addr: addr, sni: "8080--box--team-a.entrance.test", path: "/whoami", method: "GET",
						cert: filepath.Join(cliDir, "cert.pem"), key: filepath.Join(cliDir, "key.pem"), alpn: alpn,
						roots: filepath.Join(srvDir, "roots.pem"), serverID: stringsFlag{vals: []string{api}},
						proto: "auto", timeout: 5 * time.Second, maxBody: 4096,
					})
					if res.HandshakeError != "" || res.HTTPError != "" || res.HTTP == nil || res.HTTP.Status != 200 {
						t.Fatalf("%+v", res)
					}
					wantALPN := pickALPN("http", alpn)
					if res.TLS.ALPN != wantALPN || res.TLS.Version != "TLS 1.3" || res.Verify != "roots+id" {
						t.Fatalf("tls %+v verify %s, want ALPN %q", res.TLS, res.Verify, wantALPN)
					}
					if res.CertificateRequest == nil || !res.CertificateRequest.Fits {
						t.Fatalf("certificate request %+v", res.CertificateRequest)
					}
					wantProto := "HTTP/1.1"
					if wantALPN == "h2" || wantALPN == "istio-h2" {
						wantProto = "HTTP/2.0"
					}
					var echo echoBody
					if err := json.Unmarshal([]byte(res.HTTP.Body), &echo); err != nil {
						t.Fatal(err, res.HTTP.Body)
					}
					if echo.Proto != wantProto || echo.Path != "/whoami" || echo.Peer == nil ||
						!slices.Equal(echo.Peer.ClientIDs, []string{sandbox}) || echo.Peer.Hello.SNI != "8080--box--team-a.entrance.test" ||
						!slices.Equal(echo.Peer.Hello.ALPN, alpn) && len(alpn) > 0 {
						t.Fatalf("echo %+v", echo)
					}
				})
			}
		}
	}
}

func TestDialRefusals(t *testing.T) {
	ca := newCA(t)
	srvDir, cliDir := t.TempDir(), t.TempDir()
	if _, err := issue(context.Background(), issueOpts(ca, "server", "ed25519", srvDir)); err != nil {
		t.Fatal(err)
	}
	if _, err := issue(context.Background(), issueOpts(ca, "client", "ed25519", cliDir)); err != nil {
		t.Fatal(err)
	}
	other := newCA(t)
	otherDir := t.TempDir()
	if _, err := issue(context.Background(), issueOpts(other, "client", "ed25519", otherDir)); err != nil {
		t.Fatal(err)
	}
	addr, log := startServe(t, serveOptions{
		cert: filepath.Join(srvDir, "cert.pem"), key: filepath.Join(srvDir, "key.pem"),
		clientRoots: filepath.Join(srvDir, "roots.pem"), requireClient: true, pick: "http", timeout: 5 * time.Second,
	})
	base := dialOptions{addr: addr, path: "/", method: "GET", roots: filepath.Join(srvDir, "roots.pem"),
		cert: filepath.Join(cliDir, "cert.pem"), key: filepath.Join(cliDir, "key.pem"),
		proto: "auto", timeout: 5 * time.Second, maxBody: 1024}

	t.Run("another server ID", func(t *testing.T) {
		o := base
		o.serverID = stringsFlag{vals: []string{"spiffe://" + td + "/ns/x/sa/y"}}
		res := dial(context.Background(), o)
		if res.HandshakeError == "" || !strings.Contains(res.VerifyError, "none of") || len(res.ServerChain) == 0 {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("insecure prints the chain", func(t *testing.T) {
		o := base
		o.roots, o.insecure = "", true
		res := dial(context.Background(), o)
		if res.HandshakeError != "" || res.Verify != "skipped" || len(res.ServerChain) != 2 || res.HTTP == nil {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("a client of another CA", func(t *testing.T) {
		o := base
		o.cert, o.key = filepath.Join(otherDir, "cert.pem"), filepath.Join(otherDir, "key.pem")
		res := dial(context.Background(), o)
		// TLS 1.3: the refusal arrives after the client's handshake.
		if res.HTTP != nil || res.HTTPError == "" && res.HandshakeError == "" {
			t.Fatalf("%+v", res)
		}
		time.Sleep(50 * time.Millisecond)
		if !strings.Contains(log.String(), "handshake failed") || !strings.Contains(log.String(), "unknown authority") {
			t.Fatalf("log: %s", log.String())
		}
	})
	t.Run("no client certificate", func(t *testing.T) {
		o := base
		o.cert, o.key = "", ""
		res := dial(context.Background(), o)
		if res.HTTP != nil || res.CertificateRequest == nil || res.CertificateRequest.Fits ||
			!slices.Contains(res.CertificateRequest.SignatureSchemes, "Ed25519") {
			t.Fatalf("%+v %+v", res, res.CertificateRequest)
		}
	})
}

func TestRunDialMatrixPrintsOneLinePerSet(t *testing.T) {
	ca := newCA(t)
	srvDir, cliDir := t.TempDir(), t.TempDir()
	if _, err := issue(context.Background(), issueOpts(ca, "server", "p256", srvDir)); err != nil {
		t.Fatal(err)
	}
	if _, err := issue(context.Background(), issueOpts(ca, "client", "p256", cliDir)); err != nil {
		t.Fatal(err)
	}
	addr, _ := startServe(t, serveOptions{
		cert: filepath.Join(srvDir, "cert.pem"), key: filepath.Join(srvDir, "key.pem"),
		clientRoots: filepath.Join(srvDir, "roots.pem"), requireClient: true, pick: "first", timeout: 5 * time.Second,
	})
	var out bytes.Buffer
	err := runDial(context.Background(), []string{"--addr", addr, "--matrix",
		"--cert", filepath.Join(cliDir, "cert.pem"), "--key", filepath.Join(cliDir, "key.pem"),
		"--roots", filepath.Join(srvDir, "roots.pem"), "--server-id", "spiffe://" + td + "/feos/*"}, &out)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != len(matrix) {
		t.Fatalf("%d lines: %s", len(lines), out.String())
	}
	for i, l := range lines {
		var r dialResult
		if err := json.Unmarshal([]byte(l), &r); err != nil {
			t.Fatal(err)
		}
		if r.HTTP == nil || r.HTTP.Status != 200 || r.TLS.ALPN != pickALPN("first", matrix[i]) {
			t.Fatalf("line %d: %s", i, l)
		}
	}
}

// syncBuffer is a log that tests read while serve writes it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
