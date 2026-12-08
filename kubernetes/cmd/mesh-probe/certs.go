// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

// certInfo is what the probe prints of a certificate: never a key.
type certInfo struct {
	Subject     string    `json:"subject"`
	Issuer      string    `json:"issuer"`
	URIs        []string  `json:"uris,omitempty"`
	DNSNames    []string  `json:"dns_names,omitempty"`
	KeyType     string    `json:"key_type"`
	SigAlg      string    `json:"signature_algorithm"`
	ExtKeyUsage []string  `json:"ext_key_usage,omitempty"`
	IsCA        bool      `json:"is_ca,omitempty"`
	NotAfter    time.Time `json:"not_after"`
}

func describe(c *x509.Certificate) certInfo {
	i := certInfo{
		Subject:  c.Subject.String(),
		Issuer:   c.Issuer.String(),
		DNSNames: c.DNSNames,
		KeyType:  keyType(c.PublicKey),
		SigAlg:   c.SignatureAlgorithm.String(),
		IsCA:     c.IsCA,
		NotAfter: c.NotAfter,
	}
	for _, u := range c.URIs {
		i.URIs = append(i.URIs, u.String())
	}
	for _, u := range c.ExtKeyUsage {
		i.ExtKeyUsage = append(i.ExtKeyUsage, extKeyUsageName(u))
	}
	return i
}

func describeChain(certs []*x509.Certificate) []certInfo {
	out := make([]certInfo, 0, len(certs))
	for _, c := range certs {
		out = append(out, describe(c))
	}
	return out
}

func keyType(pub any) string {
	switch k := pub.(type) {
	case ed25519.PublicKey:
		return "ed25519"
	case *ecdsa.PublicKey:
		return "ecdsa-" + k.Curve.Params().Name
	case *rsa.PublicKey:
		return fmt.Sprintf("rsa-%d", k.N.BitLen())
	default:
		return fmt.Sprintf("%T", pub)
	}
}

func extKeyUsageName(u x509.ExtKeyUsage) string {
	switch u {
	case x509.ExtKeyUsageServerAuth:
		return "serverAuth"
	case x509.ExtKeyUsageClientAuth:
		return "clientAuth"
	case x509.ExtKeyUsageAny:
		return "any"
	default:
		return fmt.Sprintf("%d", u)
	}
}

// readRoots reads every certificate of a PEM file into a pool.
func readRoots(path string) (*x509.CertPool, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	n := 0
	for {
		var b *pem.Block
		b, raw = pem.Decode(raw)
		if b == nil {
			break
		}
		if b.Type != "CERTIFICATE" {
			continue
		}
		c, err := x509.ParseCertificate(b.Bytes)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		pool.AddCert(c)
		n++
	}
	if n == 0 {
		return nil, fmt.Errorf("%s holds no certificate", path)
	}
	return pool, nil
}

// verifyPeer verifies a peer's chain against roots for usage, without a
// host name: what a SPIFFE verifier does. With ids, the leaf must carry one
// of them as a URI name; an id that ends in "*" matches by prefix.
func verifyPeer(certs []*x509.Certificate, roots *x509.CertPool, usage x509.ExtKeyUsage, ids []string) error {
	if len(certs) == 0 {
		return errors.New("the peer presented no certificate")
	}
	inter := x509.NewCertPool()
	for _, c := range certs[1:] {
		inter.AddCert(c)
	}
	if _, err := certs[0].Verify(x509.VerifyOptions{
		Roots:         roots,
		Intermediates: inter,
		KeyUsages:     []x509.ExtKeyUsage{usage},
	}); err != nil {
		return fmt.Errorf("chain: %w", err)
	}
	if len(ids) == 0 {
		return nil
	}
	for _, u := range certs[0].URIs {
		for _, id := range ids {
			if matchID(id, u.String()) {
				return nil
			}
		}
	}
	var got []string
	for _, u := range certs[0].URIs {
		got = append(got, u.String())
	}
	return fmt.Errorf("the peer's URI names %v are none of %v", got, ids)
}

func matchID(pattern, id string) bool {
	if p, ok := strings.CutSuffix(pattern, "*"); ok {
		return strings.HasPrefix(id, p)
	}
	return pattern == id
}

// stringsFlag is a repeatable flag; set records whether it was given at
// all, so that an empty list can be told from no flag.
type stringsFlag struct {
	vals []string
	set  bool
}

func (s *stringsFlag) String() string { return strings.Join(s.vals, ",") }

func (s *stringsFlag) Set(v string) error {
	s.set = true
	if v != "" {
		s.vals = append(s.vals, v)
	}
	return nil
}
