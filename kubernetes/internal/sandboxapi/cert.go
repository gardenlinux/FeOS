// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandboxapi

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509/pkix"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	podv1 "github.com/gardenlinux/feos/go/gen/feos/pod/v1"
	"github.com/gardenlinux/feos/go/pki"
)

// ID is the sandbox API's SPIFFE ID in the trust domain td (ADR 0071): the
// URI of the certificate it presents at the entrance, which a client's
// proxy expects, and the By of ClientCertHeader.
func ID(td string) string { return "spiffe://" + td + "/feos/sandbox-api" }

// Cert keeps the sandbox API's certificate for the entrance current (ADR
// 0071): the sandbox API's ID, a P-256 key, issued by the installation's
// issuer as a pod's certificate is, and no DNS name, since the issuer
// gives a pod none in the control plane's domain, where the entrance's
// Service is. A client verifies the sandbox API by its ID, as a mesh's
// proxy does.
//
// The key is made in memory and lives as long as its certificate: every
// renewal makes a new one. Nothing pins it, it never leaves the process,
// and a key that served one day is worth nothing the next.
type Cert struct {
	iss *pki.Issuer
	ttl time.Duration
	log *slog.Logger
	cur atomic.Pointer[tls.Certificate]
	// renewAt is when the current certificate is renewed: three quarters
	// of its lifetime, as the issuer says.
	renewAt atomic.Int64
	// retry is the wait after a failed issuance.
	retry time.Duration
}

// NewCert issues the sandbox API's first certificate, valid for ttl, and
// fails when the issuer refuses it; Run keeps it current.
func NewCert(iss *pki.Issuer, ttl time.Duration, log *slog.Logger) (*Cert, error) {
	if iss == nil {
		return nil, errors.New("no issuer")
	}
	if log == nil {
		log = slog.Default()
	}
	c := &Cert{iss: iss, ttl: ttl, log: log, retry: time.Minute}
	if err := c.renew(); err != nil {
		return nil, err
	}
	return c, nil
}

// ID is the sandbox API's SPIFFE ID, which its certificate carries.
func (c *Cert) ID() string { return ID(c.iss.TrustDomain()) }

// GetCertificate is tls.Config's GetCertificate: the current certificate,
// with the issuer's certificate after it.
func (c *Cert) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	cur := c.cur.Load()
	if cur == nil {
		return nil, errors.New("no certificate of the sandbox API")
	}
	return cur, nil
}

// Run renews the certificate at three quarters of its lifetime until ctx
// ends. An issuance that fails is retried every minute while the old
// certificate serves.
func (c *Cert) Run(ctx context.Context) error {
	t := time.NewTimer(c.untilRenewal())
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
		if err := c.renew(); err != nil {
			c.log.Error("renew the sandbox API's certificate", "err", err, "retry", c.retry)
			t.Reset(c.retry)
			continue
		}
		c.log.Info("renewed the sandbox API's certificate", "id", c.ID(), "notAfter", c.cur.Load().Leaf.NotAfter)
		t.Reset(c.untilRenewal())
	}
}

func (c *Cert) renew() error {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	td := c.iss.TrustDomain()
	csr, err := pki.CreateCSR(key, td+"/sandbox-api")
	if err != nil {
		return err
	}
	issued, leaf, err := c.iss.IssuePodOfKeyType(csr, podv1.IdentityKeyType_IDENTITY_KEY_TYPE_ECDSA_P256, ID(td),
		pkix.Name{CommonName: td + "/sandbox-api"}, nil, c.ttl)
	if err != nil {
		return err
	}
	c.cur.Store(&tls.Certificate{Certificate: issued.GetChain(), PrivateKey: key, Leaf: leaf})
	c.renewAt.Store(issued.GetRenewAfter().AsTime().UnixNano())
	return nil
}

func (c *Cert) untilRenewal() time.Duration {
	return max(time.Until(time.Unix(0, c.renewAt.Load())), 0)
}
