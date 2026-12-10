// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/gardenlinux/feos/go/pki"
)

// issuerFiles are the files of the CA that the probe reads: the issuer's,
// never the root's key. pki.LoadIssuer refuses a directory that holds it.
var issuerFiles = []string{pki.IssuerCertFile, pki.IssuerKeyFile, pki.BundleFile, pki.IssuerJSONFile}

// The two calls of FeOS's published issuer that put a URI of the caller's
// choice into a leaf.
const (
	callPod   = "IssuePod"
	callAddon = "IssueAddonServer"
)

type issueOptions struct {
	kubectl     string
	context     string
	namespace   string
	secret      string
	caDir       string
	trustDomain string
	kind        string
	key         string
	ns          string
	identity    string
	id          string
	dns         stringsFlag
	ttl         time.Duration
	out         string
	call        string
	// tmpParent is where the issuer's files are put while they are loaded;
	// "" is the system's temporary directory.
	tmpParent string
}

// issueResult is what issue prints: what it asked for, which call issued
// it, and which refused and why.
type issueResult struct {
	ID      string    `json:"id"`
	Kind    string    `json:"kind"`
	Key     string    `json:"key"`
	Call    string    `json:"call"`
	Refused []refusal `json:"refused,omitempty"`
	Leaf    certInfo  `json:"leaf"`
	Chain   []string  `json:"chain"`
	Roots   []string  `json:"roots"`
	Notes   []string  `json:"notes,omitempty"`
	Files   []string  `json:"files"`
}

type refusal struct {
	Call  string `json:"call"`
	Error string `json:"error"`
}

func runIssue(ctx context.Context, args []string, stdout io.Writer) error {
	var o issueOptions
	fs := flag.NewFlagSet("issue", flag.ContinueOnError)
	fs.StringVar(&o.kubectl, "kubectl", "kubectl", "the kubectl binary; it reads KUBECONFIG")
	fs.StringVar(&o.context, "context", "", "the kubeconfig context; empty: the current one")
	fs.StringVar(&o.namespace, "namespace", "feos-system", "the installation's namespace, which holds the CA's Secret")
	fs.StringVar(&o.secret, "secret", "feos-ca", "the CA's Secret")
	fs.StringVar(&o.caDir, "ca-dir", "", "read the issuer from this directory instead of the cluster (issuer.crt, issuer.key, bundle.crt, issuer.json)")
	fs.StringVar(&o.trustDomain, "trust-domain", "sandboxes.feos.internal", "the installation's trust domain")
	fs.StringVar(&o.kind, "kind", "client", "client: a sandbox's certificate; server: the sandbox API's")
	fs.StringVar(&o.key, "key", "ed25519", "the leaf's key: ed25519 or p256")
	fs.StringVar(&o.ns, "ns", "mesh-probe", "client: the sandbox's namespace")
	fs.StringVar(&o.identity, "identity", "probe", "client: the sandbox's identity")
	fs.StringVar(&o.id, "id", "", "the SPIFFE ID; default spiffe://<td>/ns/<ns>/sandbox/<identity> (client) or spiffe://<td>/feos/sandbox-api (server)")
	fs.Var(&o.dns, "dns", "server: a DNS name of the certificate (repeatable); default mesh-probe-entrance.mesh-probe.svc")
	fs.DurationVar(&o.ttl, "ttl", 24*time.Hour, "the leaf's lifetime")
	fs.StringVar(&o.out, "out", "", "the directory for cert.pem, key.pem and roots.pem")
	fs.StringVar(&o.call, "call", "auto", "auto, pod (IssuePod) or addon (IssueAddonServer)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	res, err := issue(ctx, o)
	if res != nil {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(res)
	}
	return err
}

func issue(ctx context.Context, o issueOptions) (*issueResult, error) {
	if o.out == "" {
		return nil, errors.New("--out is required")
	}
	if err := pki.ValidateTrustDomain(o.trustDomain); err != nil {
		return nil, err
	}
	var workload string
	switch o.kind {
	case "client":
		if !pki.IsNodeName(o.ns) || !pki.IsNodeName(o.identity) {
			return nil, fmt.Errorf("--ns %q and --identity %q must be DNS labels", o.ns, o.identity)
		}
		if o.id == "" {
			o.id = "spiffe://" + o.trustDomain + "/ns/" + o.ns + "/sandbox/" + o.identity
		}
		if o.dns.set {
			return nil, errors.New("--dns is for --kind server")
		}
		workload = o.identity
	case "server":
		if o.id == "" {
			o.id = "spiffe://" + o.trustDomain + "/feos/sandbox-api"
		}
		if !o.dns.set {
			o.dns.vals = []string{"mesh-probe-entrance.mesh-probe.svc"}
		}
		workload = "sandbox-api"
	default:
		return nil, fmt.Errorf("--kind %q: client or server", o.kind)
	}

	key, err := newKey(o.key)
	if err != nil {
		return nil, err
	}
	csrDER, err := pki.CreateCSR(key, "mesh-probe")
	if err != nil {
		return nil, err
	}
	iss, err := loadIssuer(ctx, o)
	if err != nil {
		return nil, err
	}

	var calls []string
	switch o.call {
	case "auto":
		// IssuePod first, the one call that takes a CSR, IDs and DNS
		// names; IssueAddonServer where it refuses.
		calls = []string{callPod, callAddon}
	case "pod":
		calls = []string{callPod}
	case "addon":
		calls = []string{callAddon}
	default:
		return nil, fmt.Errorf("--call %q: auto, pod or addon", o.call)
	}
	res := &issueResult{ID: o.id, Kind: o.kind, Key: o.key}
	// A pod's subject as FeOS makes it (unpublished PodSubject): the pod
	// in the CN, its workload in the one OU.
	subject := pkix.Name{CommonName: o.trustDomain + "/mesh-probe", OrganizationalUnit: []string{workload}}
	var chain [][]byte
	var leaf *x509.Certificate
	for _, call := range calls {
		var err error
		switch call {
		case callPod:
			var c interface{ GetChain() [][]byte }
			c, leaf, err = iss.IssuePod(csrDER, o.id, subject, o.dns.vals, o.ttl)
			if err == nil {
				chain = c.GetChain()
			}
		case callAddon:
			// It takes a public key, not a CSR: check the CSR as a node's
			// is checked, which admits P-256.
			var csr *x509.CertificateRequest
			if csr, _, err = pki.CheckCSR(csrDER, true); err != nil {
				break
			}
			var chainPEM []byte
			chainPEM, leaf, err = iss.IssueAddonServer(csr.PublicKey, o.id, "mesh-probe", workload, o.ttl, o.kind == "client")
			if err == nil {
				chain = pemCerts(chainPEM)
				if len(o.dns.vals) > 0 {
					res.Notes = append(res.Notes, fmt.Sprintf("IssueAddonServer puts no DNS name into a certificate: %v left out", o.dns.vals))
				}
			}
		}
		if err != nil {
			res.Refused = append(res.Refused, refusal{Call: call, Error: err.Error()})
			continue
		}
		res.Call = call
		break
	}
	if res.Call == "" {
		return res, errors.New("every call of the issuer refused")
	}
	if o.kind == "server" && !hasUsage(leaf, x509.ExtKeyUsageServerAuth) {
		return res, errors.New("the issued certificate has no serverAuth")
	}
	if o.kind == "client" && !hasUsage(leaf, x509.ExtKeyUsageClientAuth) {
		return res, errors.New("the issued certificate has no clientAuth")
	}
	res.Leaf = describe(leaf)
	for _, der := range chain {
		c, err := x509.ParseCertificate(der)
		if err != nil {
			return res, err
		}
		res.Chain = append(res.Chain, c.Subject.String())
	}
	var roots []byte
	for _, der := range iss.BundleDER() {
		c, err := x509.ParseCertificate(der)
		if err != nil {
			return res, err
		}
		res.Roots = append(res.Roots, c.Subject.String())
		roots = append(roots, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})...)
	}
	var certPEM []byte
	for _, der := range chain {
		certPEM = append(certPEM, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})...)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return res, err
	}
	if err := os.MkdirAll(o.out, 0o700); err != nil {
		return res, err
	}
	for _, f := range []struct {
		name string
		mode os.FileMode
		data []byte
	}{
		{"cert.pem", 0o644, certPEM},
		{"key.pem", 0o600, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})},
		{"roots.pem", 0o644, roots},
	} {
		p := filepath.Join(o.out, f.name)
		if err := os.WriteFile(p, f.data, f.mode); err != nil {
			return res, err
		}
		res.Files = append(res.Files, p)
	}
	return res, nil
}

func newKey(kind string) (crypto.Signer, error) {
	switch kind {
	case "ed25519":
		_, k, err := ed25519.GenerateKey(rand.Reader)
		return k, err
	case "p256":
		return ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	default:
		return nil, fmt.Errorf("--key %q: ed25519 or p256", kind)
	}
}

// loadIssuer loads the installation's issuer from --ca-dir or from the
// CA's Secret. From the Secret it fetches the issuer's files one by one, so
// that the root's key never reaches this process, writes them into a
// temporary directory and removes it when the issuer is loaded.
func loadIssuer(ctx context.Context, o issueOptions) (*pki.Issuer, error) {
	if o.caDir != "" {
		return pki.LoadIssuer(o.caDir, o.trustDomain)
	}
	return loadIssuerFrom(o, func(name string) ([]byte, error) { return kubectlSecretFile(ctx, o, name) })
}

func loadIssuerFrom(o issueOptions, fetch func(name string) ([]byte, error)) (*pki.Issuer, error) {
	dir, err := os.MkdirTemp(o.tmpParent, "mesh-probe-ca-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	for _, f := range issuerFiles {
		b, err := fetch(f)
		if err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(dir, f), b, 0o600); err != nil {
			return nil, err
		}
	}
	return pki.LoadIssuer(dir, o.trustDomain)
}

// kubectlSecretFile reads one key of the CA's Secret with kubectl: a read,
// nothing else.
func kubectlSecretFile(ctx context.Context, o issueOptions, name string) ([]byte, error) {
	if name == pki.RootKeyFile {
		return nil, errors.New("the root's key is never read")
	}
	var args []string
	if o.context != "" {
		args = append(args, "--context", o.context)
	}
	args = append(args, "--namespace", o.namespace, "get", "secret", o.secret,
		"-o", "jsonpath={.data."+strings.ReplaceAll(name, ".", `\.`)+"}")
	out, err := exec.CommandContext(ctx, o.kubectl, args...).Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return nil, fmt.Errorf("kubectl get secret %s/%s (%s): %s", o.namespace, o.secret, name, strings.TrimSpace(string(ee.Stderr)))
		}
		return nil, err
	}
	b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(out)))
	if err != nil {
		return nil, fmt.Errorf("secret %s/%s, %s: %w", o.namespace, o.secret, name, err)
	}
	if len(b) == 0 {
		return nil, fmt.Errorf("secret %s/%s has no %s", o.namespace, o.secret, name)
	}
	return b, nil
}

func pemCerts(raw []byte) [][]byte {
	var out [][]byte
	for {
		var b *pem.Block
		b, raw = pem.Decode(raw)
		if b == nil {
			return out
		}
		if b.Type == "CERTIFICATE" {
			out = append(out, b.Bytes)
		}
	}
}

func hasUsage(c *x509.Certificate, u x509.ExtKeyUsage) bool {
	for _, x := range c.ExtKeyUsage {
		if x == u {
			return true
		}
	}
	return false
}
