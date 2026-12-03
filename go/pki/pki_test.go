// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package pki_test

import (
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/hpke"
	"crypto/rand"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	fleetv1 "github.com/gardenlinux/feos/go/gen/feos/fleet/v1"
	podv1 "github.com/gardenlinux/feos/go/gen/feos/pod/v1"
	"github.com/gardenlinux/feos/go/pki"
	"github.com/gardenlinux/feos/go/podid"
)

func TestAJoinTokenSplitsIntoWhatIsSentAndThePin(t *testing.T) {
	pin := strings.Repeat("ab", 32)
	token, sent, hash, err := pki.NewJoinToken(pin)
	if err != nil {
		t.Fatal(err)
	}
	gotSent, gotPin, err := pki.SplitJoinToken(token)
	if err != nil || gotSent != sent || gotPin != pin {
		t.Fatalf("SplitJoinToken = %q, %q, %v", gotSent, gotPin, err)
	}
	if !strings.HasPrefix(sent, pki.JoinTokenPrefix) || len(sent) != pki.JoinSecretLen {
		t.Fatalf("sent %q", sent)
	}
	if pki.HashJoinSecret(sent) != hash {
		t.Fatal("the hash is not HashJoinSecret of what is sent")
	}
}

func TestANodesIDIsOfItsTrustDomain(t *testing.T) {
	if !pki.IsNodeName("node-1") || pki.IsNodeName("Node.1") {
		t.Fatal("IsNodeName")
	}
	if got := pki.NodeID("feos.test", "node-1"); got != "spiffe://feos.test/node/node-1" {
		t.Fatalf("NodeID = %q", got)
	}
	if err := pki.ValidateTrustDomain("feos.test"); err != nil {
		t.Fatal(err)
	}
}

// Another control plane checks a pod's signing request against the type
// it made the pod with (ADR 0014).
func TestAPodsCSRIsCheckedAgainstItsKeyType(t *testing.T) {
	_, edKey, _ := ed25519.GenerateKey(rand.Reader)
	ecKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	ed, err := pki.CreateCSR(edKey, "feos-authn")
	if err != nil {
		t.Fatal(err)
	}
	ec, err := pki.CreateCSR(ecKey, "feos-authn")
	if err != nil {
		t.Fatal(err)
	}
	p256 := podv1.IdentityKeyType_IDENTITY_KEY_TYPE_ECDSA_P256
	unset := podv1.IdentityKeyType_IDENTITY_KEY_TYPE_UNSPECIFIED
	if _, _, err := pki.CheckPodCSR(ec, p256); err != nil {
		t.Errorf("P-256 for a P-256 pod: %v", err)
	}
	if _, _, err := pki.CheckPodCSR(ed, unset); err != nil {
		t.Errorf("Ed25519 for a pod without a type: %v", err)
	}
	if _, _, err := pki.CheckPodCSR(ed, p256); err == nil {
		t.Error("Ed25519 accepted for a P-256 pod")
	}
	if _, _, err := pki.CheckPodCSR(ec, unset); err == nil {
		t.Error("P-256 accepted for a pod without a type")
	}
}

// A binding that presents the pod's own identity (ADR 0028) is sealed as
// every binding is, its address and IDs with it.
func TestAPodIdentityBindingIsSealed(t *testing.T) {
	priv, err := hpke.DHKEM(ecdh.X25519()).GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	pod := podid.Mint()
	b := &fleetv1.PodBindings{Http: []*fleetv1.HttpBinding{{
		Name:     "billing",
		Upstream: "https://billing.payments.svc.cluster.local:8080",
		Credential: &fleetv1.HttpBinding_PodIdentity{PodIdentity: &fleetv1.PodIdentityCredential{
			RootsPem:   "-----BEGIN CERTIFICATE-----\n…\n-----END CERTIFICATE-----\n",
			ServerIds:  []string{"spiffe://cluster.local/ns/payments/sa/billing"},
			Address:    "10.96.0.12:8080",
			ServerName: "billing.payments.svc.cluster.local",
			Alpn:       []string{"istio-http/1.1"},
		}},
	}}}
	sealed, err := pki.Seal(priv.PublicKey().Bytes(), pod, b, "v1")
	if err != nil {
		t.Fatal(err)
	}
	got, err := pki.Open(priv, pod, sealed)
	if err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(got, b) {
		t.Errorf("opened %v, want %v", got, b)
	}
}
