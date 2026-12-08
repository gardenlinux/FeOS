// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package fleet

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"net/netip"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	fleetv1 "github.com/gardenlinux/feos/go/gen/feos/fleet/v1"
	"github.com/gardenlinux/feos/go/nodelink"
	"github.com/gardenlinux/feos/go/pki"
	sandboxv1 "github.com/gardenlinux/feos/kubernetes/api/v1alpha1"
)

func newService(t *testing.T, objs ...client.Object) (*Service, client.Client, *pki.Issuer) {
	t.Helper()
	dir := t.TempDir()
	if err := pki.InitCA(pki.InitCAOptions{RootDir: filepath.Join(dir, "root"), Dir: filepath.Join(dir, "ca"),
		TrustDomain: "sandboxes.test", ControlPlaneDomain: "feos-system.svc", DNSDomains: []string{"svc"}}); err != nil {
		t.Fatal(err)
	}
	iss, err := pki.LoadIssuer(filepath.Join(dir, "ca"), "sandboxes.test")
	if err != nil {
		t.Fatal(err)
	}
	scheme := runtime.NewScheme()
	_ = sandboxv1.AddToScheme(scheme)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).WithStatusSubresource(&sandboxv1.SandboxNode{}).Build()
	s := New(Config{Instances: func() []*fleetv1.ControlPlaneInstance { return nil },
		PodNetwork: netip.MustParsePrefix("fd5a:f305:5b0e::/64")}, c, c, iss)
	return s, c, iss
}

func csr(t *testing.T) []byte {
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	b, err := pki.CreateCSR(k, "node")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestJoinWithTheNodesToken(t *testing.T) {
	ctx := context.Background()
	s, c, iss := newService(t)
	_, sent, hash, err := pki.NewJoinToken(iss.JoinPin())
	if err != nil {
		t.Fatal(err)
	}
	n := &sandboxv1.SandboxNode{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}}
	if err := c.Create(ctx, n); err != nil {
		t.Fatal(err)
	}
	n.Status.JoinTokenHash = hash
	if err := c.Status().Update(ctx, n); err != nil {
		t.Fatal(err)
	}

	if _, err := s.join(ctx, &fleetv1.JoinRequest{Token: sent, Name: "node-b", Csr: csr(t)}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("another node's name with node-a's token: %v", err)
	}
	resp, err := s.join(ctx, &fleetv1.JoinRequest{Token: sent, Name: "node-a", Csr: csr(t)})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Name != "node-a" || len(resp.Certificate.GetChain()) == 0 {
		t.Fatalf("%v", resp)
	}
	if err := c.Get(ctx, client.ObjectKey{Name: "node-a"}, n); err != nil {
		t.Fatal(err)
	}
	if n.Status.Joined == nil || len(n.Status.Serials) != 1 {
		t.Fatalf("status %+v", n.Status)
	}
	if _, err := s.CheckNode(ctx, "node-a", n.Status.Serials[0], "", true); err != nil {
		t.Fatalf("the joined node's certificate is refused: %v", err)
	}
	if _, err := s.CheckNode(ctx, "node-a", "abc", "", true); err == nil {
		t.Fatal("a serial not in force is accepted")
	}
	if _, err := s.join(ctx, &fleetv1.JoinRequest{Token: sent, Name: "node-a", Csr: csr(t)}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("a used token with another key: %v", err)
	}
}

func TestNodePrefix(t *testing.T) {
	n := netip.MustParsePrefix("fd5a:f305:5b0e::/64")
	if got := nodePrefix(n, 1); got != "fd5a:f305:5b0e:0:1::/96" && got != "fd5a:f305:5b0e::1:0:0/96" {
		t.Fatalf("%s", got)
	}
	if nodePrefix(n, 1) == nodePrefix(n, 2) {
		t.Fatal("two nodes, one prefix")
	}
}

func TestSilentCountsFromWhenTheReplicaListens(t *testing.T) {
	s, _, _ := newService(t)
	if s.Silent("node-a", time.Minute) {
		t.Fatal("a replica that just started gave up on a node it never heard")
	}
	s.started = time.Now().Add(-2 * time.Minute)
	if !s.Silent("node-a", time.Minute) {
		t.Fatal("a node that never reported in two minutes is not silent")
	}
	s.reports["node-a"] = Report{At: time.Now()}
	if s.Silent("node-a", time.Minute) {
		t.Fatal("a node that just reported is silent")
	}
}

func TestTheReportNamesTheSink(t *testing.T) {
	ctx := nodelink.ContextWithPeer(context.Background(), nodelink.Peer{Node: "node-a"})
	s, _, _ := newService(t)
	a, err := s.report(ctx, &fleetv1.Telemetry{})
	if err != nil {
		t.Fatal(err)
	}
	if a.GetSinkEndpoint() != "" {
		t.Fatalf("no sink configured, the answer names %q", a.GetSinkEndpoint())
	}
	s.cfg.SinkEndpoint = "log-shipper.infra.svc.cluster.local:4317"
	if a, err = s.report(ctx, &fleetv1.Telemetry{}); err != nil {
		t.Fatal(err)
	}
	if got := a.GetSinkEndpoint(); got != "log-shipper.infra.svc.cluster.local:4317" {
		t.Fatalf("the answer names the sink %q", got)
	}
}
