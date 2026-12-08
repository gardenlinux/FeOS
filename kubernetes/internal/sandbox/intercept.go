// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	fleetv1 "github.com/gardenlinux/feos/go/gen/feos/fleet/v1"
	sandboxv1 "github.com/gardenlinux/feos/kubernetes/api/v1alpha1"
)

// interceptHost is the host an intercept credential's upstream names; its
// port must be 443.
func interceptHost(upstream string) (string, error) {
	u, err := url.Parse(upstream)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		return "", fmt.Errorf("upstream %q is not https://host", upstream)
	}
	if p := u.Port(); p != "" && p != "443" {
		return "", fmt.Errorf("an intercepted upstream is on port 443, not %s", p)
	}
	if net.ParseIP(u.Hostname()) != nil {
		return "", fmt.Errorf("an intercepted upstream is a host name, not an address")
	}
	return strings.ToLower(u.Hostname()), nil
}

// interceptCASecret is the Secret of the installation's namespace that
// holds a sandbox's interception CA: its key never leaves the control
// plane but sealed to the sandbox's pod (ADR 0070).
func interceptCASecret(s *sandboxv1.Sandbox) string { return "intercept-" + string(s.UID) }

// interceptCA returns the sandbox's interception CA for hosts, made when
// it has none or the one it has does not name exactly these hosts.
func (r *Reconciler) interceptCA(ctx context.Context, s *sandboxv1.Sandbox, hosts []string) (*fleetv1.InterceptCa, error) {
	key := client.ObjectKey{Namespace: r.Namespace, Name: interceptCASecret(s)}
	var sec corev1.Secret
	err := r.API.Get(ctx, key, &sec)
	if err == nil {
		if c, ok := parseCA(sec.Data["tls.crt"]); ok && slices.Equal(c.PermittedDNSDomains, hosts) {
			return &fleetv1.InterceptCa{CertPem: string(sec.Data["tls.crt"]), KeyPem: string(sec.Data["tls.key"])}, nil
		}
	} else if !apierrors.IsNotFound(err) {
		return nil, err
	}
	certPEM, keyPEM, err := newInterceptCA(s.Status.PodID, hosts)
	if err != nil {
		return nil, err
	}
	sec = corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: r.Namespace, Name: interceptCASecret(s), Labels: map[string]string{
			"sandbox.feos.neonephos.org/namespace": s.Namespace, "sandbox.feos.neonephos.org/name": s.Name}},
		Type: corev1.SecretTypeTLS,
		Data: map[string][]byte{"tls.crt": certPEM, "tls.key": keyPEM},
	}
	if err := r.C.Create(ctx, &sec); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return nil, err
		}
		if err := r.C.Update(ctx, &sec); err != nil {
			return nil, err
		}
	}
	r.Log.Info("interception CA made", "namespace", s.Namespace, "name", s.Name, "hosts", hosts)
	return &fleetv1.InterceptCa{CertPem: string(certPEM), KeyPem: string(keyPEM)}, nil
}

func parseCA(b []byte) (*x509.Certificate, bool) {
	blk, _ := pem.Decode(b)
	if blk == nil {
		return nil, false
	}
	c, err := x509.ParseCertificate(blk.Bytes)
	return c, err == nil
}

// newInterceptCA makes a CA that may sign for hosts alone, and no
// address: as FeOS's control plane makes its pods' (ADR 0028).
func newInterceptCA(podID string, hosts []string) (certPEM, keyPEM []byte, err error) {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, nil, err
	}
	_, all4, _ := net.ParseCIDR("0.0.0.0/0")
	_, all6, _ := net.ParseCIDR("::/0")
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber:                serial,
		Subject:                     pkix.Name{CommonName: "FeOS interception CA " + podID, Organization: []string{"FeOS"}},
		NotBefore:                   now.Add(-time.Hour),
		NotAfter:                    now.AddDate(10, 0, 0),
		KeyUsage:                    x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid:       true,
		IsCA:                        true,
		MaxPathLen:                  0,
		MaxPathLenZero:              true,
		PermittedDNSDomainsCritical: true,
		PermittedDNSDomains:         hosts,
		ExcludedIPRanges:            []*net.IPNet{all4, all6},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	if err != nil {
		return nil, nil, err
	}
	kd, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		return nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kd}), nil
}

// interceptHosts are the upstream hosts of a sandbox's intercept
// credentials, sorted.
func interceptHosts(b *fleetv1.PodBindings) []string {
	var hosts []string
	for _, h := range b.GetHttp() {
		if h.Mode == fleetv1.HttpBindingMode_HTTP_BINDING_MODE_INTERCEPT {
			if host, err := interceptHost(h.Upstream); err == nil {
				hosts = append(hosts, host)
			}
		}
	}
	sort.Strings(hosts)
	return slices.Compact(hosts)
}

// deleteInterceptCA removes a sandbox's interception CA with it.
func (r *Reconciler) deleteInterceptCA(ctx context.Context, s *sandboxv1.Sandbox) {
	sec := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: r.Namespace, Name: interceptCASecret(s)}}
	_ = client.IgnoreNotFound(r.C.Delete(ctx, sec))
}
