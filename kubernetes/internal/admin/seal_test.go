// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package admin

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"strings"
	"testing"
	"time"
)

// p1363 signs as WebCrypto does: r || s, 32 bytes each.
func p1363(t *testing.T, k *ecdsa.PrivateKey, msg string) []byte {
	h := sha256.Sum256([]byte(msg))
	r, s, err := ecdsa.Sign(rand.Reader, k, h[:])
	if err != nil {
		t.Fatal(err)
	}
	out := make([]byte, 64)
	r.FillBytes(out[:32])
	s.FillBytes(out[32:])
	return out
}

func TestSeal(t *testing.T) {
	key := make([]byte, 32)
	rand.Read(key)
	s, err := newSealer(key, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	dev, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	pub, _ := x509.MarshalPKIXPublicKey(&dev.PublicKey)
	seal, _, err := s.seal([]byte("kubeconfig"), "ctx", pub)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(seal, "kubeconfig") {
		t.Fatal("the seal shows its content")
	}
	body, err := s.open(seal)
	if err != nil || string(body.Kubeconfig) != "kubeconfig" || body.Context != "ctx" {
		t.Fatalf("open: %v %+v", err, body)
	}

	c := s.challenge()
	if err := s.verify(body, c, p1363(t, dev, unsealPrefix+c)); err != nil {
		t.Fatalf("a good signature: %v", err)
	}
	if err := s.verify(body, c, p1363(t, dev, unsealPrefix+c)); err == nil {
		t.Error("a challenge served twice")
	}
	other, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	c = s.challenge()
	if err := s.verify(body, c, p1363(t, other, unsealPrefix+c)); err == nil {
		t.Error("another device's signature passed")
	}
	if err := s.verify(body, c+"x", p1363(t, dev, unsealPrefix+c+"x")); err == nil {
		t.Error("a forged challenge passed")
	}

	// Another backend's key opens nothing; a changed byte opens nothing.
	key2 := make([]byte, 32)
	rand.Read(key2)
	s2, _ := newSealer(key2, time.Hour)
	if _, err := s2.open(seal); err == nil {
		t.Error("another key opened the seal")
	}
	b := []byte(seal)
	b[len(b)-3] ^= 1
	if _, err := s.open(string(b)); err == nil {
		t.Error("a changed seal opened")
	}
	if _, _, err := s2.seal([]byte("k"), "c", []byte("no key")); err == nil {
		t.Error("a seal for no device key")
	}

	s3, _ := newSealer(key, -time.Minute)
	old, _, _ := s3.seal([]byte("k"), "c", pub)
	if _, err := s.open(old); err == nil {
		t.Error("an expired seal opened")
	}
}
