// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

// Package ca keeps the installation's CA (ADR 0070): FeOS's issuer, whose
// files live in a Secret of the installation's namespace. The first
// replica to start makes it; every replica loads it from there.
package ca

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/gardenlinux/feos/go/pki"
)

// SecretName is the Secret that holds the CA.
const SecretName = "feos-ca"

var files = []string{pki.RootCertFile, pki.RootKeyFile, pki.IssuerCertFile, pki.IssuerKeyFile, pki.BundleFile, pki.IssuerJSONFile}

// Options say which CA.
type Options struct {
	Namespace   string
	TrustDomain string
	// Domain is the control plane's DNS domain: the names of the nodes'
	// port and of the sandbox API lie under it, and the CA permits no other.
	Domain string
}

// Load returns the installation's issuer, making the CA when the Secret
// does not exist yet. c must read without a cache.
func Load(ctx context.Context, c client.Client, o Options) (*pki.Issuer, error) {
	var s corev1.Secret
	err := c.Get(ctx, client.ObjectKey{Namespace: o.Namespace, Name: SecretName}, &s)
	if apierrors.IsNotFound(err) {
		s, err = create(ctx, c, o)
	}
	if err != nil {
		return nil, fmt.Errorf("the CA's secret: %w", err)
	}
	dir, err := os.MkdirTemp("", "feos-ca-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	for _, f := range []string{pki.IssuerCertFile, pki.IssuerKeyFile, pki.BundleFile, pki.IssuerJSONFile} {
		b, ok := s.Data[f]
		if !ok {
			return nil, fmt.Errorf("the CA's secret has no %s", f)
		}
		if err := os.WriteFile(filepath.Join(dir, f), b, 0o600); err != nil {
			return nil, err
		}
	}
	return pki.LoadIssuer(dir, o.TrustDomain)
}

func create(ctx context.Context, c client.Client, o Options) (corev1.Secret, error) {
	tmp, err := os.MkdirTemp("", "feos-ca-init-")
	if err != nil {
		return corev1.Secret{}, err
	}
	defer os.RemoveAll(tmp)
	root, dir := filepath.Join(tmp, "root"), filepath.Join(tmp, "issuer")
	// The CA permits names under the domain's parent, which the control
	// plane's domain must lie strictly under: feos-system.svc under svc.
	_, parent, ok := strings.Cut(o.Domain, ".")
	if !ok {
		return corev1.Secret{}, fmt.Errorf("the control plane's domain %s has no parent", o.Domain)
	}
	if err := pki.InitCA(pki.InitCAOptions{
		RootDir: root, Dir: dir, TrustDomain: o.TrustDomain,
		ControlPlaneDomain: o.Domain, DNSDomains: []string{parent},
	}); err != nil {
		return corev1.Secret{}, fmt.Errorf("make the CA: %w", err)
	}
	s := corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: o.Namespace, Name: SecretName,
			Labels: map[string]string{"app.kubernetes.io/part-of": "feos-sandboxes"}},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{},
	}
	for _, f := range files {
		d := dir
		if f == pki.RootCertFile || f == pki.RootKeyFile {
			d = root
		}
		b, err := os.ReadFile(filepath.Join(d, f))
		if err != nil {
			return corev1.Secret{}, err
		}
		s.Data[f] = b
	}
	if err := c.Create(ctx, &s); err != nil {
		if apierrors.IsAlreadyExists(err) {
			// Another replica made it first: take that one.
			err = c.Get(ctx, client.ObjectKey{Namespace: o.Namespace, Name: SecretName}, &s)
		}
		return s, err
	}
	return s, nil
}
