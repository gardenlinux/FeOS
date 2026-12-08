// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

// Package peers keeps the roots the installation was given for the
// workloads of a mesh (ADR 0071): a bundle of PEM certificates under a key
// of a ConfigMap that a setting names. It knows no mesh; the ConfigMap is
// whichever the setting names, and a root added there or taken away is
// used from the next handshake on.
package peers

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Ref names where the roots are kept: a key of a ConfigMap.
type Ref struct {
	Namespace, Name, Key string
}

// ParseRef reads <namespace>/<configmap>/<key>.
func ParseRef(s string) (Ref, error) {
	p := strings.Split(s, "/")
	if len(p) != 3 || p[0] == "" || p[1] == "" || p[2] == "" {
		return Ref{}, fmt.Errorf("%q is not <namespace>/<configmap>/<key>", s)
	}
	return Ref{Namespace: p[0], Name: p[1], Key: p[2]}, nil
}

func (f Ref) String() string { return f.Namespace + "/" + f.Name + "/" + f.Key }

// Roots are the roots as the ConfigMap has them. C should read from the
// manager's cache, which watches the ConfigMap: Pool is then asked at
// every handshake without a request to the cluster's API.
type Roots struct {
	C   client.Reader
	Ref Ref
	Log *slog.Logger

	mu      sync.Mutex
	version string
	pool    *x509.CertPool
	pem     string
	err     error
}

// Pool returns the roots: the ConfigMap is parsed again when it changed.
func (r *Roots) Pool(ctx context.Context) (*x509.CertPool, error) {
	pool, _, err := r.read(ctx)
	return pool, err
}

// PEM returns the roots as the bundle the ConfigMap has, once it parsed:
// what a sandbox's node is given to verify a service of the mesh by (ADR
// 0071).
func (r *Roots) PEM(ctx context.Context) (string, error) {
	_, pem, err := r.read(ctx)
	return pem, err
}

func (r *Roots) read(ctx context.Context) (*x509.CertPool, string, error) {
	var cm corev1.ConfigMap
	err := r.C.Get(ctx, client.ObjectKey{Namespace: r.Ref.Namespace, Name: r.Ref.Name}, &cm)
	r.mu.Lock()
	defer r.mu.Unlock()
	version := cm.ResourceVersion
	if err != nil {
		version = "error: " + err.Error()
	}
	if version == r.version && (r.pool != nil || r.err != nil) {
		return r.pool, r.pem, r.err
	}
	r.version = version
	n := 0
	if err == nil {
		r.pool, n, err = Parse([]byte(cm.Data[r.Ref.Key]))
	}
	if err != nil {
		r.pool, r.pem, r.err = nil, "", fmt.Errorf("the peer roots in %s: %w", r.Ref, err)
		r.Log.Error("the peer roots cannot be read", "roots", r.Ref.String(), "err", err)
		return nil, "", r.err
	}
	r.pem, r.err = cm.Data[r.Ref.Key], nil
	r.Log.Info("peer roots read", "roots", r.Ref.String(), "certificates", n, "resourceVersion", cm.ResourceVersion)
	return r.pool, r.pem, nil
}

// Parse makes a pool of every certificate of a PEM bundle; a bundle with
// none, or with a block that is not a certificate, is refused.
func Parse(b []byte) (*x509.CertPool, int, error) {
	pool := x509.NewCertPool()
	n := 0
	for {
		var block *pem.Block
		block, b = pem.Decode(b)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			return nil, 0, fmt.Errorf("a %s block, where certificates are", block.Type)
		}
		c, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, 0, err
		}
		pool.AddCert(c)
		n++
	}
	if n == 0 {
		return nil, 0, errors.New("no certificate")
	}
	return pool, n, nil
}
