// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	sandboxv1 "github.com/gardenlinux/feos/kubernetes/api/v1alpha1"
)

func TestAdmits(t *testing.T) {
	clients := []string{
		"spiffe://cluster.local/ns/shop/sa/frontend",
		"spiffe://cluster.local/ns/pipelines/sa/*",
	}
	for id, want := range map[string]bool{
		"spiffe://cluster.local/ns/shop/sa/frontend":   true,
		"spiffe://cluster.local/ns/pipelines/sa/fetch": true,
		"spiffe://cluster.local/ns/pipelines/sa/":      true,
		"spiffe://cluster.local/ns/shop/sa/frontend2":  false,
		"spiffe://cluster.local/ns/shop/sa/front":      false,
		"spiffe://cluster.local/ns/pipelines/sab":      false,
		"spiffe://other.domain/ns/shop/sa/frontend":    false,
		"": false,
	} {
		if got := Admits(clients, id); got != want {
			t.Errorf("Admits(%q) = %v, want %v", id, got, want)
		}
	}
	if Admits([]string{"*"}, "spiffe://cluster.local/ns/a/sa/b") {
		t.Error("a lone * admits everyone")
	}
	if Admits(nil, "spiffe://cluster.local/ns/a/sa/b") {
		t.Error("no clients admit someone")
	}
}

func testSandbox() *sandboxv1.Sandbox {
	return &sandboxv1.Sandbox{ObjectMeta: metav1.ObjectMeta{Namespace: "agents", Name: "box"}}
}

func TestPortEndpoints(t *testing.T) {
	p := &sandboxv1.SandboxSpec{Ports: []sandboxv1.PortSpec{
		{Port: 3000},
		{Port: 8080, Clients: []string{"spiffe://cluster.local/ns/shop/sa/frontend"}},
	}}
	r := &Reconciler{PortDomain: "boxed.example", EntranceDomain: "entrance.example", SandboxAPIURL: "https://sandbox-api"}
	// 8080 was exposed by a call too: the spec, which names clients, wins.
	ports, long, unserved := r.portEndpoints(testSandbox(), p, []int32{8080, 9000})
	if len(long) != 0 || len(unserved) != 0 {
		t.Fatalf("long %v, unserved %v", long, unserved)
	}
	want := []sandboxv1.PortEndpoint{
		{Port: 3000, Host: "3000--box--agents.boxed.example", URL: "https://3000--box--agents.boxed.example/", From: "spec", Scope: sandboxv1.ScopeInternet},
		{Port: 8080, Host: "8080--box--agents.entrance.example", URL: "https://8080--box--agents.entrance.example/", From: "spec", Scope: sandboxv1.ScopeCluster},
		{Port: 9000, Host: "9000--box--agents.boxed.example", URL: "https://9000--box--agents.boxed.example/", From: "call", Scope: sandboxv1.ScopeInternet},
	}
	if len(ports) != len(want) {
		t.Fatalf("ports %+v", ports)
	}
	for i := range want {
		if ports[i] != want[i] {
			t.Errorf("port %d: %+v, want %+v", i, ports[i], want[i])
		}
	}
}

// With --port-scheme=http the ports at the port domain are http://; a
// port that names its clients stays https://, the entrance's only way in.
func TestPortEndpointsHTTP(t *testing.T) {
	p := &sandboxv1.SandboxSpec{Ports: []sandboxv1.PortSpec{
		{Port: 3000},
		{Port: 8080, Clients: []string{"spiffe://cluster.local/ns/shop/sa/frontend"}},
	}}
	r := &Reconciler{PortDomain: "boxed.example", PortScheme: "http", EntranceDomain: "entrance.example", SandboxAPIURL: "https://sandbox-api"}
	ports, _, _ := r.portEndpoints(testSandbox(), p, nil)
	if len(ports) != 2 {
		t.Fatalf("ports %+v", ports)
	}
	if ports[0].URL != "http://3000--box--agents.boxed.example/" || ports[0].Scope != sandboxv1.ScopeInternet {
		t.Errorf("port domain: %+v", ports[0])
	}
	if ports[1].URL != "https://8080--box--agents.entrance.example/" || ports[1].Scope != sandboxv1.ScopeCluster {
		t.Errorf("entrance: %+v", ports[1])
	}
}

func TestPortWithClientsWithoutEntrance(t *testing.T) {
	p := &sandboxv1.SandboxSpec{Ports: []sandboxv1.PortSpec{
		{Port: 3000},
		{Port: 8080, Clients: []string{"spiffe://cluster.local/ns/shop/sa/frontend"}},
	}}
	r := &Reconciler{PortDomain: "boxed.example", SandboxAPIURL: "https://sandbox-api"}
	s := testSandbox()
	r.setEndpoints(s, &s.Status, p)
	ports := s.Status.Endpoints.Ports
	if len(ports) != 1 || ports[0].Port != 3000 {
		t.Fatalf("a port that names its clients is served without an entrance: %+v", ports)
	}
	c := meta.FindStatusCondition(s.Status.Conditions, "PortsServed")
	if c == nil || c.Status != metav1.ConditionFalse || c.Reason != "NoEntrance" {
		t.Fatalf("condition %+v", c)
	}
}

func hostClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := sandboxv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).
		WithStatusSubresource(&sandboxv1.Sandbox{}).WithIndex(&sandboxv1.Sandbox{}, HostIndex, hostsOf).Build()
}

func TestByHostKeepsTheScopes(t *testing.T) {
	s := testSandbox()
	s.Status.Resolved = &sandboxv1.SandboxSpec{Ports: []sandboxv1.PortSpec{
		{Port: 8080, Clients: []string{"spiffe://cluster.local/ns/shop/sa/frontend"}},
		{Port: 3000},
	}}
	// The entrance's domain under the public one: still not served there.
	r := &Reconciler{PortDomain: "boxed.example", EntranceDomain: "entrance.boxed.example", SandboxAPIURL: "https://sandbox-api"}
	r.setEndpoints(s, &s.Status, s.Status.Resolved)
	r.C = hostClient(t, s)
	ctx := context.Background()
	for _, c := range []struct {
		host, scope string
		port        int32
	}{
		{"8080--box--agents.boxed.example", sandboxv1.ScopeInternet, 0},
		{"8080--box--agents.entrance.boxed.example", sandboxv1.ScopeInternet, 0},
		{"8080--box--agents.entrance.boxed.example", sandboxv1.ScopeCluster, 8080},
		{"3000--box--agents.boxed.example", sandboxv1.ScopeInternet, 3000},
		{"3000--box--agents.boxed.example", sandboxv1.ScopeCluster, 0},
	} {
		got, port, err := r.ByHost(ctx, c.host, c.scope)
		if err != nil {
			t.Fatal(err)
		}
		if (got != nil) != (c.port != 0) || port != c.port {
			t.Errorf("ByHost(%s, %s) = %v, %d; want port %d", c.host, c.scope, got != nil, port, c.port)
		}
	}
}

func TestExposeRefusesAPortThatNamesClients(t *testing.T) {
	s := testSandbox()
	s.Status.Resolved = &sandboxv1.SandboxSpec{Ports: []sandboxv1.PortSpec{
		{Port: 8080, Clients: []string{"spiffe://cluster.local/ns/shop/sa/frontend"}},
	}}
	c := hostClient(t, s)
	r := &Reconciler{C: c, API: c, PortDomain: "boxed.example", EntranceDomain: "entrance.example", SandboxAPIURL: "https://sandbox-api",
		Log: slog.New(slog.DiscardHandler)}
	key := types.NamespacedName{Namespace: "agents", Name: "box"}
	if _, err := r.Expose(context.Background(), key, 8080, true); !errors.Is(err, ErrPort) {
		t.Fatalf("a call exposed a port that names its clients: %v", err)
	}
	url, err := r.Expose(context.Background(), key, 9000, true)
	if err != nil || url != "https://9000--box--agents.boxed.example/" {
		t.Fatalf("expose 9000: %q, %v", url, err)
	}
}
