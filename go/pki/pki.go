// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

// Package pki is the CA of an installation and what a control plane signs
// and seals with it, published for a control plane other than FeRun
// (ADR 0069): the issuer of the nodes' and the pods' certificates, the
// certificate of the nodes' port, the checks of a node's and a pod's
// signing request, join tokens, and the sealing of a pod's bindings to
// the pod's key.
//
// The names are those of FeRun's own package, which this one aliases:
// there is one definition.
package pki

import (
	"crypto"
	"crypto/hpke"
	"crypto/x509"
	"log/slog"
	"time"

	fleetv1 "github.com/gardenlinux/feos/go/gen/feos/fleet/v1"
	podv1 "github.com/gardenlinux/feos/go/gen/feos/pod/v1"
	in "github.com/gardenlinux/feos/go/internal/pki"
	"github.com/gardenlinux/feos/go/podid"
)

// The files of the CA. The root's key lives only in the root directory; a
// control plane's CA directory holds the issuer, the bundle of roots and
// issuer.json.
const (
	RootCertFile   = in.RootCertFile
	RootKeyFile    = in.RootKeyFile
	IssuerCertFile = in.IssuerCertFile
	IssuerKeyFile  = in.IssuerKeyFile
	BundleFile     = in.BundleFile
	IssuerJSONFile = in.IssuerJSONFile
)

// MaxCSRBytes bounds a signing request.
const MaxCSRBytes = in.MaxCSRBytes

// JoinTokenPrefix starts the secret of a join token that the control plane
// issues; JoinSecretLen is that secret's length.
const (
	JoinTokenPrefix = in.JoinTokenPrefix
	JoinSecretLen   = in.JoinSecretLen
)

type (
	// InitCAOptions say which CA InitCA makes.
	InitCAOptions = in.InitCAOptions
	// Issuer signs the certificates of an installation.
	Issuer = in.Issuer
	// ServerCertSource keeps a server's certificate of the Issuer current.
	ServerCertSource = in.ServerCertSource
)

// InitCA makes the CA: the root in RootDir and the issuer under it in
// Dir, both constrained to the DNS domains given. It overwrites no file.
func InitCA(o InitCAOptions) error { return in.InitCA(o) }

// LoadIssuer reads the issuer from dir for the trust domain, and refuses a
// dir that holds the root's key or an issuer that does not verify to a
// root of the bundle.
func LoadIssuer(dir, trustDomain string) (*Issuer, error) { return in.LoadIssuer(dir, trustDomain) }

// NewServerCertSource issues the first certificate for names with
// lifetime ttl, and fails when it cannot; the source's Run keeps it
// current.
func NewServerCertSource(iss *Issuer, names []string, ttl time.Duration, log *slog.Logger) (*ServerCertSource, error) {
	return in.NewServerCertSource(iss, names, ttl, log)
}

// CheckCSR parses and checks a PKCS#10 signing request in DER: its size,
// its self-signature and its key's type (Ed25519, and ECDSA P-256 when
// allowECDSA). keyHash is the lowercase hex SHA-256 of the key's DER
// SubjectPublicKeyInfo.
func CheckCSR(csrDER []byte, allowECDSA bool) (csr *x509.CertificateRequest, keyHash string, err error) {
	return in.CheckCSR(csrDER, allowECDSA)
}

// CheckPodCSR is CheckCSR for a pod's signing request (ADR 0014): its key
// must be of keyType, the type the control plane made the pod with
// (PodSpec.identity_key_type; unset is Ed25519), and of no other. A
// control plane checks it before it issues with Issuer.IssuePodOfKeyType,
// which checks it again.
func CheckPodCSR(csrDER []byte, keyType podv1.IdentityKeyType) (csr *x509.CertificateRequest, keyHash string, err error) {
	return in.CheckPodCSR(csrDER, keyType)
}

// CreateCSR makes a signing request of key for commonName.
func CreateCSR(key crypto.Signer, commonName string) ([]byte, error) {
	return in.CreateCSR(key, commonName)
}

// Serial is a certificate's serial number as a control plane keeps it:
// lowercase hex without leading zeros.
func Serial(c *x509.Certificate) string { return in.Serial(c) }

// NewJoinToken makes a node's join token pinned to the root with SPKI
// hash pin. token is what the operator gets, "feos-join-<secret>.<pin>";
// sent is what the node sends, "feos-join-<secret>"; hash is what the
// control plane keeps, HashJoinSecret(sent).
func NewJoinToken(pin string) (token, sent, hash string, err error) { return in.NewJoinToken(pin) }

// SplitJoinToken splits a join token into what the node sends and the pin.
func SplitJoinToken(token string) (sent, pin string, err error) { return in.SplitJoinToken(token) }

// HashJoinSecret is the hash under which a join token's secret is kept.
func HashJoinSecret(sent string) string { return in.HashJoinSecret(sent) }

// IsNodeName reports whether name is a valid node name: a DNS label.
func IsNodeName(name string) bool { return in.IsNodeName(name) }

// NodeID is the SPIFFE ID of the node name in the trust domain td.
func NodeID(td, name string) string { return in.NodeID(td, name) }

// ParseNodeID returns the name of the node a certificate of td is for.
func ParseNodeID(td string, cert *x509.Certificate) (string, error) { return in.ParseNodeID(td, cert) }

// ValidateTrustDomain checks a trust domain's form.
func ValidateTrustDomain(td string) error { return in.ValidateTrustDomain(td) }

// Seal seals a pod's bindings to the pod's HPKE key pub, bound to the
// pod's ID and the bindings' version, for feos-authn on the pod's node.
func Seal(pub []byte, podID podid.ID, b *fleetv1.PodBindings, version string) (*fleetv1.SealedBindings, error) {
	return in.Seal(pub, podID, b, version)
}

// Open is Seal's inverse, as the node does it; for tests.
func Open(priv hpke.PrivateKey, podID podid.ID, s *fleetv1.SealedBindings) (*fleetv1.PodBindings, error) {
	return in.Open(priv, podID, s)
}
