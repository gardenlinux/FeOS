// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	stdbytes "bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"io"
	"log"
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	fleetv1 "github.com/gardenlinux/feos/go/gen/feos/fleet/v1"
	podv1 "github.com/gardenlinux/feos/go/gen/feos/pod/v1"
	"github.com/gardenlinux/feos/go/pki"
	"github.com/gardenlinux/feos/go/podid"
	sandboxv1 "github.com/gardenlinux/feos/kubernetes/api/v1alpha1"
)

const testTD = "sandboxes.feos.internal"

func TestIdentityResolves(t *testing.T) {
	tmpl := &sandboxv1.SandboxParameters{Image: "python:3.13", Identity: "agent"}
	for _, c := range []struct {
		own, tmpl *sandboxv1.SandboxParameters
		want      string
	}{
		{&sandboxv1.SandboxParameters{}, tmpl, "agent"},
		{&sandboxv1.SandboxParameters{Identity: "reviewer"}, tmpl, "reviewer"},
		{&sandboxv1.SandboxParameters{}, &sandboxv1.SandboxParameters{Image: "python:3.13"}, "box-7f3a"},
	} {
		p := merge(c.own, c.tmpl)
		withIdentity(p, "box-7f3a")
		if p.Identity != c.want {
			t.Errorf("identity %q, want %q", p.Identity, c.want)
		}
	}
	if tmpl.Identity != "agent" {
		t.Fatal("resolving changed the template")
	}
}

// A made sandbox keeps the identity it was resolved with, whatever its
// template says since; one resolved before sandboxes had one shows its
// name's.
func TestIdentityStaysAsMade(t *testing.T) {
	r := testReconciler(t, testIssuer(t))
	made := placedSandbox("box-1", "node-a", sandboxv1.PhaseRunning, "agent")
	made.Spec.Template = "agents"
	old := placedSandbox("box-2", "node-a", sandboxv1.PhaseRunning, "")
	tmpl := &sandboxv1.SandboxTemplate{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "agents"},
		Spec: sandboxv1.SandboxParameters{Identity: "planner"}}
	r.C = testClient(t, made, old, tmpl)
	for _, c := range []struct {
		s    *sandboxv1.Sandbox
		want string
	}{
		{made, "spiffe://" + testTD + "/ns/team-a/sandbox/agent"},
		{old, "spiffe://" + testTD + "/ns/team-a/sandbox/box-2"},
	} {
		var s sandboxv1.Sandbox
		if err := r.C.Get(context.Background(), client.ObjectKeyFromObject(c.s), &s); err != nil {
			t.Fatal(err)
		}
		if err := r.changeInPlace(context.Background(), &s); err != nil {
			t.Fatal(err)
		}
		if s.Status.Identity != c.want {
			t.Errorf("%s: status.identity %q, want %q", s.Name, s.Status.Identity, c.want)
		}
		if got := createRequest(&s, nil, "", r.idOf(&s)).GetSpec().GetIdentity(); got != c.want {
			t.Errorf("%s: the pod's identity %q, want %q", s.Name, got, c.want)
		}
	}
}

func TestIDAndSubject(t *testing.T) {
	if got := spiffeID(testTD, "team-a", "agent"); got != "spiffe://sandboxes.feos.internal/ns/team-a/sandbox/agent" {
		t.Fatal(got)
	}
	n := subject(testTD, "a0b1c2d3e4f", "team-a", "agent")
	if n.CommonName != "sandboxes.feos.internal/a0b1c2d3e4f" || len(n.OrganizationalUnit) != 1 {
		t.Fatalf("%+v", n)
	}
	ou := n.OrganizationalUnit[0]
	if !regexp.MustCompile(`^wl-[0-9a-f]{32}$`).MatchString(ou) {
		t.Fatalf("OU %q", ou)
	}
	if ou != workload("team-a", "agent") {
		t.Fatal("the OU is not stable")
	}
	if ou == workload("team-b", "agent") || ou == workload("team-a", "planner") {
		t.Fatal("the OU does not tell namespaces or identities apart")
	}
	if n.String() != "CN=sandboxes.feos.internal/a0b1c2d3e4f,OU="+ou {
		t.Fatalf("printed %q", n.String())
	}
}

func TestCredentialsIssueTheCertificate(t *testing.T) {
	iss := testIssuer(t)
	r := testReconciler(t, iss)
	var records stdbytes.Buffer
	r.Records = slog.New(slog.NewJSONHandler(&records, nil))
	s := placedSandbox("box-1", "node-a", sandboxv1.PhaseRunning, "agent")
	r.C = testClient(t, s)
	csr := testCSR(t)
	ctx := context.Background()

	resp, err := r.Credentials(ctx, "node-a", &fleetv1.IssuePodCredentialsRequest{
		PodId: s.Status.PodID, Csr: csr, HpkePublicKey: make([]byte, 32)})
	if err != nil {
		t.Fatal(err)
	}
	want := "spiffe://" + testTD + "/ns/team-a/sandbox/agent"
	c := resp.GetCertificate()
	if c.GetSpiffeId() != want || len(c.GetChain()) != 2 || len(c.GetTrustBundle()) == 0 || resp.GetBindings() != nil {
		t.Fatalf("%v", resp)
	}
	leaf := verify(t, iss, c)
	if len(leaf.URIs) != 1 || leaf.URIs[0].String() != want || len(leaf.DNSNames) != 0 {
		t.Fatalf("names %v %v", leaf.URIs, leaf.DNSNames)
	}
	if leaf.Subject.CommonName != testTD+"/"+s.Status.PodID ||
		len(leaf.Subject.OrganizationalUnit) != 1 || leaf.Subject.OrganizationalUnit[0] != workload("team-a", "agent") {
		t.Fatalf("subject %s", leaf.Subject)
	}
	if life := leaf.NotAfter.Sub(time.Now()); life < 59*time.Minute || life > time.Hour {
		t.Fatalf("lifetime left %v", life)
	}
	if renew := c.GetRenewAfter().AsTime(); !renew.After(leaf.NotBefore) || !renew.Before(leaf.NotAfter) {
		t.Fatalf("renew after %v", renew)
	}
	var rec map[string]any
	if err := json.Unmarshal(records.Bytes(), &rec); err != nil {
		t.Fatalf("the record: %v: %s", err, records.String())
	}
	if rec["kind"] != "certificate" || rec["sandbox"] != "box-1" || rec["node"] != "node-a" || rec["identity"] != want ||
		rec["serial"] != pki.Serial(leaf) || rec["notAfter"] != leaf.NotAfter.UTC().Format(time.RFC3339) {
		t.Fatalf("the record: %v", rec)
	}

	// The node renews with the same key: a new certificate, the same ID.
	again, err := r.Credentials(ctx, "node-a", &fleetv1.IssuePodCredentialsRequest{
		PodId: s.Status.PodID, Csr: csr, HpkePublicKey: make([]byte, 32)})
	if err != nil {
		t.Fatal(err)
	}
	renewed := verify(t, iss, again.GetCertificate())
	if renewed.URIs[0].String() != want || renewed.SerialNumber.Cmp(leaf.SerialNumber) == 0 {
		t.Fatal("the renewal is not a new certificate of the ID")
	}
}

// Another node gets nothing: not for a pod placed elsewhere, nor after the
// sandbox moved on; the node it moved to gets the old ID for its new key.
func TestCredentialsOnlyForTheNodesPod(t *testing.T) {
	iss := testIssuer(t)
	r := testReconciler(t, iss)
	s := placedSandbox("box-1", "node-a", sandboxv1.PhaseRunning, "agent")
	r.C = testClient(t, s)
	ctx := context.Background()
	ask := func(node string) (*fleetv1.IssuePodCredentialsResponse, error) {
		return r.Credentials(ctx, node, &fleetv1.IssuePodCredentialsRequest{
			PodId: s.Status.PodID, Csr: testCSR(t), HpkePublicKey: make([]byte, 32)})
	}
	if resp, err := ask("node-b"); status.Code(err) != codes.PermissionDenied || resp != nil {
		t.Fatalf("another node's request: %v, %v", resp, err)
	}

	// Restored on node-b: placed there, pending.
	var moved sandboxv1.Sandbox
	if err := r.C.Get(ctx, client.ObjectKeyFromObject(s), &moved); err != nil {
		t.Fatal(err)
	}
	if err := r.setStatus(ctx, &moved, func(st *sandboxv1.SandboxStatus) {
		st.Node, st.Phase = "node-b", sandboxv1.PhasePending
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ask("node-a"); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("the node it left: %v", err)
	}
	resp, err := ask("node-b")
	if err != nil {
		t.Fatal(err)
	}
	if leaf := verify(t, iss, resp.GetCertificate()); leaf.URIs[0].String() != "spiffe://"+testTD+"/ns/team-a/sandbox/agent" {
		t.Fatalf("restored with %v", leaf.URIs)
	}

	// Hibernated: no run anywhere.
	if err := r.setStatus(ctx, &moved, func(st *sandboxv1.SandboxStatus) { st.Phase = sandboxv1.PhaseHibernated }); err != nil {
		t.Fatal(err)
	}
	if _, err := ask("node-b"); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("a hibernated sandbox: %v", err)
	}
}

// A sandbox's pod is certified for the key type the sandbox was made
// with, whatever the installation's setting is now: a sandbox made before
// the setting, with none in its status, for Ed25519 alone.
func TestCredentialsTakeTheSandboxsKeyType(t *testing.T) {
	iss := testIssuer(t)
	r := testReconciler(t, iss)
	r.IdentityKeyType = sandboxv1.IdentityKeyP256
	old := placedSandbox("box-1", "node-a", sandboxv1.PhaseRunning, "agent")
	made := placedSandbox("box-2", "node-a", sandboxv1.PhaseRunning, "agent")
	made.Status.IdentityKeyType = sandboxv1.IdentityKeyP256
	r.C = testClient(t, old, made)
	ask := func(s *sandboxv1.Sandbox, csr []byte) (*fleetv1.IssuePodCredentialsResponse, error) {
		return r.Credentials(context.Background(), "node-a", &fleetv1.IssuePodCredentialsRequest{
			PodId: s.Status.PodID, Csr: csr, HpkePublicKey: make([]byte, 32)})
	}

	if _, err := ask(old, testP256CSR(t)); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("a P-256 key for a sandbox made with Ed25519: %v", err)
	}
	if _, err := ask(old, testCSR(t)); err != nil {
		t.Fatalf("an Ed25519 key for a sandbox made with Ed25519: %v", err)
	}
	if _, err := ask(made, testCSR(t)); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("an Ed25519 key for a sandbox made with P-256: %v", err)
	}
	resp, err := ask(made, testP256CSR(t))
	if err != nil {
		t.Fatal(err)
	}
	leaf := verify(t, iss, resp.GetCertificate())
	if k, ok := leaf.PublicKey.(*ecdsa.PublicKey); !ok || k.Curve != elliptic.P256() {
		t.Fatalf("the certificate's key is %T", leaf.PublicKey)
	}
	if leaf.URIs[0].String() != "spiffe://"+testTD+"/ns/team-a/sandbox/agent" {
		t.Fatalf("names %v", leaf.URIs)
	}
}

// The installation's key type is resolved into a sandbox's status when it
// is made; its pod states that type ever after, and a sandbox made before
// states Ed25519.
func TestKeyTypeResolvedAndKept(t *testing.T) {
	reg := httptest.NewServer(registry.New(registry.Logger(log.New(io.Discard, "", 0))))
	defer reg.Close()
	img, err := random.Image(64, 1)
	if err != nil {
		t.Fatal(err)
	}
	image := strings.TrimPrefix(reg.URL, "http://") + "/agents/python:3.13"
	ref, err := name.ParseReference(image)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(ref, img); err != nil {
		t.Fatal(err)
	}

	r := testReconciler(t, testIssuer(t))
	r.IdentityKeyType = sandboxv1.IdentityKeyP256
	s := &sandboxv1.Sandbox{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "box-1", UID: "uid-box-1"},
		Spec: sandboxv1.SandboxSpec{SandboxParameters: sandboxv1.SandboxParameters{Image: image, Identity: "agent"}}}
	old := placedSandbox("box-0", "node-a", sandboxv1.PhaseHibernated, "agent")
	r.C = testClient(t, s, old)
	ctx := context.Background()
	if _, err := r.resolve(ctx, s); err != nil {
		t.Fatal(err)
	}
	var made sandboxv1.Sandbox
	if err := r.C.Get(ctx, client.ObjectKeyFromObject(s), &made); err != nil {
		t.Fatal(err)
	}
	if made.Status.Resolved == nil || made.Status.IdentityKeyType != sandboxv1.IdentityKeyP256 {
		t.Fatalf("resolved with key type %q", made.Status.IdentityKeyType)
	}

	// The setting changes; the sandbox keeps its type.
	r.IdentityKeyType = sandboxv1.IdentityKeyEd25519
	if err := r.changeInPlace(ctx, &made); err != nil {
		t.Fatal(err)
	}
	if made.Status.IdentityKeyType != sandboxv1.IdentityKeyP256 {
		t.Fatalf("changed in place to %q", made.Status.IdentityKeyType)
	}
	for _, c := range []struct {
		s    *sandboxv1.Sandbox
		want podv1.IdentityKeyType
	}{
		{&made, podv1.IdentityKeyType_IDENTITY_KEY_TYPE_ECDSA_P256},
		{old, podv1.IdentityKeyType_IDENTITY_KEY_TYPE_ED25519},
	} {
		if got := createRequest(c.s, nil, "", r.idOf(c.s)).GetSpec().GetIdentityKeyType(); got != c.want {
			t.Errorf("%s: the pod states %v, want %v", c.s.Name, got, c.want)
		}
	}
	// A pod without an identity states no type.
	if got := createRequest(&made, nil, "", "").GetSpec().GetIdentityKeyType(); got != podv1.IdentityKeyType_IDENTITY_KEY_TYPE_UNSPECIFIED {
		t.Errorf("a pod without an identity states %v", got)
	}
}

func TestParseKeyType(t *testing.T) {
	for in, want := range map[string]string{"ed25519": sandboxv1.IdentityKeyEd25519, "p256": sandboxv1.IdentityKeyP256} {
		if got, err := ParseKeyType(in); err != nil || got != want {
			t.Errorf("%s: %q, %v", in, got, err)
		}
	}
	for _, in := range []string{"", "P256", "rsa"} {
		if _, err := ParseKeyType(in); err == nil {
			t.Errorf("%q taken", in)
		}
	}
}

// verify checks a certificate against the issuer's bundle, as a peer
// that trusts the installation's roots does, and returns its leaf.
func verify(t *testing.T, iss *pki.Issuer, c *fleetv1.Certificate) *x509.Certificate {
	t.Helper()
	if len(c.GetChain()) < 2 {
		t.Fatalf("chain of %d", len(c.GetChain()))
	}
	leaf, err := x509.ParseCertificate(c.GetChain()[0])
	if err != nil {
		t.Fatal(err)
	}
	inter := x509.NewCertPool()
	for _, der := range c.GetChain()[1:] {
		ic, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		inter.AddCert(ic)
	}
	roots := x509.NewCertPool()
	for _, der := range c.GetTrustBundle() {
		rc, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		roots.AddCert(rc)
	}
	for _, pool := range []*x509.CertPool{roots, iss.Bundle()} {
		if _, err := leaf.Verify(x509.VerifyOptions{Roots: pool, Intermediates: inter,
			KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
			t.Fatalf("the certificate does not verify: %v", err)
		}
	}
	return leaf
}

func testIssuer(t *testing.T) *pki.Issuer {
	t.Helper()
	dir := t.TempDir()
	issuer := filepath.Join(dir, "issuer")
	if err := pki.InitCA(pki.InitCAOptions{RootDir: filepath.Join(dir, "root"), Dir: issuer, TrustDomain: testTD,
		ControlPlaneDomain: "feos-system.svc", DNSDomains: []string{"svc"}}); err != nil {
		t.Fatal(err)
	}
	iss, err := pki.LoadIssuer(issuer, testTD)
	if err != nil {
		t.Fatal(err)
	}
	return iss
}

func testReconciler(t *testing.T, iss *pki.Issuer) *Reconciler {
	discard := slog.New(slog.DiscardHandler)
	return &Reconciler{Issuer: iss, Log: discard, Records: discard, DoorURL: "https://feos-door.feos-system.svc",
		activity: map[types.NamespacedName]*activity{}}
}

func placedSandbox(name, node string, phase sandboxv1.SandboxPhase, identity string) *sandboxv1.Sandbox {
	p := &sandboxv1.SandboxParameters{Image: "python:3.13", Identity: identity}
	defaults(p)
	return &sandboxv1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: name, UID: types.UID("uid-" + name)},
		Status: sandboxv1.SandboxStatus{
			Phase: phase, Node: node, PodID: podid.Mint().String(), Image: "docker.io/library/python@sha256:0",
			Resolved: p,
		},
	}
}

func testClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := sandboxv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).
		WithStatusSubresource(&sandboxv1.Sandbox{}).
		WithIndex(&sandboxv1.Sandbox{}, PodIDIndex, func(o client.Object) []string {
			if id := o.(*sandboxv1.Sandbox).Status.PodID; id != "" {
				return []string{id}
			}
			return nil
		}).Build()
}

func testP256CSR(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	csr, err := pki.CreateCSR(key, "pod")
	if err != nil {
		t.Fatal(err)
	}
	return csr
}

func testCSR(t *testing.T) []byte {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	csr, err := pki.CreateCSR(key, "pod")
	if err != nil {
		t.Fatal(err)
	}
	return csr
}
