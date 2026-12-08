// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"crypto/sha256"
	"crypto/x509/pkix"
	"encoding/hex"
	"fmt"
	"time"

	podv1 "github.com/gardenlinux/feos/go/gen/feos/pod/v1"
	sandboxv1 "github.com/gardenlinux/feos/kubernetes/api/v1alpha1"
)

// certTTL is a sandbox's certificate's lifetime, as FeOS's pods have it
// (ADR 0014): the node's feos-authn asks again, with the same key, at
// three quarters of it, which the issuer writes into the certificate's
// renew_after.
const certTTL = time.Hour

// keyTypes are the settings of a sandbox's key type (ADR 0071), each as
// FeOS's pod states it.
var keyTypes = map[string]podv1.IdentityKeyType{
	sandboxv1.IdentityKeyEd25519: podv1.IdentityKeyType_IDENTITY_KEY_TYPE_ED25519,
	sandboxv1.IdentityKeyP256:    podv1.IdentityKeyType_IDENTITY_KEY_TYPE_ECDSA_P256,
}

// ParseKeyType reads the installation's setting of the key type for the
// sandboxes it makes: ed25519 or p256.
func ParseKeyType(s string) (string, error) {
	switch s {
	case "ed25519":
		return sandboxv1.IdentityKeyEd25519, nil
	case "p256":
		return sandboxv1.IdentityKeyP256, nil
	}
	return "", fmt.Errorf("%q is neither ed25519 nor p256", s)
}

// newKeyType is the key type a sandbox made now gets: the installation's
// setting, Ed25519 where it has none.
func (r *Reconciler) newKeyType() string {
	if r.IdentityKeyType == "" {
		return sandboxv1.IdentityKeyEd25519
	}
	return r.IdentityKeyType
}

// keyTypeOf is the type of the key the sandbox's pod was made with, which
// its pod states and the issuer takes alone: the type resolved into its
// status when it was made, never the installation's setting of now, since
// a pod keeps its spec. A sandbox made before has Ed25519.
func keyTypeOf(s *sandboxv1.Sandbox) podv1.IdentityKeyType {
	if t, ok := keyTypes[s.Status.IdentityKeyType]; ok {
		return t
	}
	return podv1.IdentityKeyType_IDENTITY_KEY_TYPE_ED25519
}

// withIdentity gives resolved parameters the sandbox's name for an
// identity when neither the sandbox nor its template states one.
func withIdentity(p *sandboxv1.SandboxParameters, name string) {
	if p.Identity == "" {
		p.Identity = name
	}
}

// identityOf is the identity the sandbox was made with: the one resolved
// from it and its template, or its name, for a sandbox resolved before
// sandboxes had one.
func identityOf(s *sandboxv1.Sandbox) string {
	if s.Status.Resolved != nil && s.Status.Resolved.Identity != "" {
		return s.Status.Resolved.Identity
	}
	return s.Name
}

// idOf is the SPIFFE ID of the sandbox's certificate, or none where the
// reconciler has no issuer.
func (r *Reconciler) idOf(s *sandboxv1.Sandbox) string {
	if r.Issuer == nil {
		return ""
	}
	return spiffeID(r.Issuer.TrustDomain(), s.Namespace, identityOf(s))
}

// spiffeID is the ID of a sandbox's certificate (ADR 0071):
// spiffe://<trust domain>/ns/<namespace>/sandbox/<identity>.
func spiffeID(td, namespace, identity string) string {
	return "spiffe://" + td + "/ns/" + namespace + "/sandbox/" + identity
}

// subject is a sandbox's certificate's subject as FeOS lays out a pod's
// (ADR 0014): the CN names the pod, as the trust domain and the pod's
// ID; one OU names the workload, the namespace and the identity, by a hash
// that reads as nothing (workload), so that a verifier that maps the
// subject maps no readable name.
func subject(td, podID, namespace, identity string) pkix.Name {
	return pkix.Name{CommonName: td + "/" + podID, OrganizationalUnit: []string{workload(namespace, identity)}}
}

// workload is the OU of the sandboxes of one identity of a namespace:
// "wl-" and 32 hex digits of a SHA-256 over both, the form of FeOS's
// workload sets.
func workload(namespace, identity string) string {
	sum := sha256.Sum256([]byte(namespace + "/sandbox/" + identity))
	return "wl-" + hex.EncodeToString(sum[:16])
}
