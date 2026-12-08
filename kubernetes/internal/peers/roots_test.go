// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package peers

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"log/slog"
	"math/big"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// rootPEM is a root as Istio's own CA makes it, of an RSA 2048 key.
func rootPEM(t *testing.T, name string) (string, *x509.Certificate) {
	t.Helper()
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := x509.ParseCertificate(der)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), c
}

func TestParseRef(t *testing.T) {
	f, err := ParseRef("istio-system/istio-ca-root-cert/root-cert.pem")
	if err != nil || f != (Ref{"istio-system", "istio-ca-root-cert", "root-cert.pem"}) {
		t.Fatalf("%+v %v", f, err)
	}
	for _, s := range []string{"", "a/b", "a//c", "a/b/c/d"} {
		if _, err := ParseRef(s); err == nil {
			t.Errorf("%q taken", s)
		}
	}
}

func TestRootsFollowTheConfigMap(t *testing.T) {
	oldPEM, oldRoot := rootPEM(t, "old")
	newPEM, newRoot := rootPEM(t, "new")
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "mesh", Name: "roots"},
		Data: map[string]string{"root-cert.pem": oldPEM}}
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cm).Build()
	r := &Roots{C: c, Ref: Ref{"mesh", "roots", "root-cert.pem"}, Log: slog.New(slog.DiscardHandler)}
	ctx := context.Background()

	has := func(pool *x509.CertPool, root *x509.Certificate) bool {
		_, err := root.Verify(x509.VerifyOptions{Roots: pool})
		return err == nil
	}
	pool, err := r.Pool(ctx)
	if err != nil || !has(pool, oldRoot) || has(pool, newRoot) {
		t.Fatalf("first read: %v", err)
	}
	// A bundle of two while the root is replaced, then the new one alone.
	cm.Data["root-cert.pem"] = oldPEM + newPEM
	if err := c.Update(ctx, cm); err != nil {
		t.Fatal(err)
	}
	if pool, err = r.Pool(ctx); err != nil || !has(pool, oldRoot) || !has(pool, newRoot) {
		t.Fatalf("bundle: %v", err)
	}
	cm.Data["root-cert.pem"] = newPEM
	if err := c.Update(ctx, cm); err != nil {
		t.Fatal(err)
	}
	if pool, err = r.Pool(ctx); err != nil || has(pool, oldRoot) || !has(pool, newRoot) {
		t.Fatalf("replaced: %v", err)
	}
	cm.Data["root-cert.pem"] = "nothing"
	if err := c.Update(ctx, cm); err != nil {
		t.Fatal(err)
	}
	if _, err = r.Pool(ctx); err == nil {
		t.Fatal("a key without certificates gives roots")
	}
	if err := c.Delete(ctx, cm); err != nil {
		t.Fatal(err)
	}
	if _, err = r.Pool(ctx); err == nil {
		t.Fatal("a ConfigMap that is gone gives roots")
	}
}

// PEM is the bundle as the ConfigMap has it, once it parses, for a node
// to verify by (ADR 0071); a bundle that does not parse is none.
func TestRootsAsPEM(t *testing.T) {
	bundle, _ := rootPEM(t, "mesh")
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "mesh", Name: "roots"},
		Data: map[string]string{"root-cert.pem": bundle}}
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cm).Build()
	r := &Roots{C: c, Ref: Ref{"mesh", "roots", "root-cert.pem"}, Log: slog.New(slog.DiscardHandler)}
	ctx := context.Background()
	if got, err := r.PEM(ctx); err != nil || got != bundle {
		t.Fatalf("%q, %v", got, err)
	}
	cm.Data["root-cert.pem"] = "-----BEGIN PRIVATE KEY-----\nAA==\n-----END PRIVATE KEY-----\n"
	if err := c.Update(ctx, cm); err != nil {
		t.Fatal(err)
	}
	if got, err := r.PEM(ctx); err == nil || got != "" {
		t.Fatalf("a bundle without a certificate: %q, %v", got, err)
	}
}
