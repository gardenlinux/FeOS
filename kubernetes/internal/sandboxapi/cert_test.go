// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandboxapi

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/tls"
	"crypto/x509"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/gardenlinux/feos/go/pki"
)

func testIssuer(t *testing.T) *pki.Issuer {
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
	return iss
}

// checkChain checks what a mesh's proxy checks of the sandbox API: a P-256
// key, a chain of leaf and issuer to the installation's roots for a
// server, and the sandbox API's ID as the one URI, with no other name.
func checkChain(t *testing.T, iss *pki.Issuer, chain []*x509.Certificate) {
	t.Helper()
	if len(chain) != 2 {
		t.Fatalf("chain of %d: want leaf and issuer", len(chain))
	}
	leaf := chain[0]
	if len(leaf.URIs) != 1 || leaf.URIs[0].String() != "spiffe://sandboxes.test/feos/sandbox-api" {
		t.Fatalf("URIs %v", leaf.URIs)
	}
	if len(leaf.DNSNames) != 0 || len(leaf.IPAddresses) != 0 {
		t.Fatalf("names %v %v", leaf.DNSNames, leaf.IPAddresses)
	}
	if leaf.Subject.CommonName != "sandboxes.test/sandbox-api" {
		t.Fatalf("subject %v", leaf.Subject)
	}
	if pub, ok := leaf.PublicKey.(*ecdsa.PublicKey); !ok || pub.Curve != elliptic.P256() {
		t.Fatalf("key %T, not P-256", leaf.PublicKey)
	}
	inter := x509.NewCertPool()
	inter.AddCert(chain[1])
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: iss.Bundle(), Intermediates: inter,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}); err != nil {
		t.Fatal(err)
	}
}

// checkCert is checkChain for the certificate the sandbox API serves, whose
// private key must be its leaf's.
func checkCert(t *testing.T, iss *pki.Issuer, c *tls.Certificate) {
	t.Helper()
	var chain []*x509.Certificate
	for _, der := range c.Certificate {
		x, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		chain = append(chain, x)
	}
	checkChain(t, iss, chain)
	if c.Leaf == nil || !c.Leaf.Equal(chain[0]) {
		t.Fatal("Leaf is not the chain's first")
	}
	if key, ok := c.PrivateKey.(*ecdsa.PrivateKey); !ok || !key.PublicKey.Equal(c.Leaf.PublicKey) {
		t.Fatal("the private key is not the certificate's")
	}
}

func TestCert(t *testing.T) {
	iss := testIssuer(t)
	c, err := NewCert(iss, 24*time.Hour, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	if c.ID() != "spiffe://sandboxes.test/feos/sandbox-api" {
		t.Fatalf("ID %s", c.ID())
	}
	cur, _ := c.GetCertificate(nil)
	checkCert(t, iss, cur)
	if d := time.Until(cur.Leaf.NotAfter); d < 23*time.Hour || d > 24*time.Hour {
		t.Fatalf("valid for %v more", d)
	}
	// Renewed at three quarters of its lifetime, which counts from the
	// issuer's backdated NotBefore.
	life := cur.Leaf.NotAfter.Sub(cur.Leaf.NotBefore)
	if want := cur.Leaf.NotBefore.Add(life / 4 * 3); time.Unix(0, c.renewAt.Load()).Sub(want).Abs() > time.Second {
		t.Fatalf("renewed at %v, want %v", time.Unix(0, c.renewAt.Load()), want)
	}
}

func TestCertRenewsWithANewKey(t *testing.T) {
	iss := testIssuer(t)
	c, err := NewCert(iss, 24*time.Hour, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	old, _ := c.GetCertificate(nil)
	c.renewAt.Store(time.Now().UnixNano())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = c.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		cur, _ := c.GetCertificate(nil)
		if cur != old {
			checkCert(t, iss, cur)
			if cur.Leaf.SerialNumber.Cmp(old.Leaf.SerialNumber) == 0 {
				t.Fatal("the same serial")
			}
			if cur.Leaf.PublicKey.(*ecdsa.PublicKey).Equal(old.Leaf.PublicKey) {
				t.Fatal("the same key")
			}
			if time.Until(time.Unix(0, c.renewAt.Load())) < 17*time.Hour {
				t.Fatal("the next renewal is not a lifetime's three quarters away")
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("not renewed")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestEntrancePresentsTheSandboxAPIsCert(t *testing.T) {
	mesh := newMeshCA(t)
	e := startEntrance(t, mesh.pool())
	conn, err := tls.Dial("tcp", e.addr, e.tlsConfig(mesh.workload(t, frontend)))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	checkChain(t, e.issuer, conn.ConnectionState().PeerCertificates)
}
