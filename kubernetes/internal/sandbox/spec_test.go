// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"slices"
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	fleetv1 "github.com/gardenlinux/feos/go/gen/feos/fleet/v1"
	sandboxv1 "github.com/gardenlinux/feos/kubernetes/api/v1alpha1"
)

func TestMergeTheSandboxWins(t *testing.T) {
	mem := resource.MustParse("4Gi")
	tmpl := &sandboxv1.SandboxParameters{
		Image: "python:3.13", Workdir: "/workspace",
		Resources:   &sandboxv1.Resources{CPU: 2, Memory: &mem},
		Idle:        &sandboxv1.Idle{PauseAfter: &metav1.Duration{Duration: 5e9}},
		Credentials: []string{"github"},
	}
	own := &sandboxv1.SandboxParameters{Resources: &sandboxv1.Resources{CPU: 4}, Credentials: []string{}}
	got := merge(own, tmpl)
	if got.Image != "python:3.13" || got.Workdir != "/workspace" {
		t.Fatalf("the template's fields are lost: %+v", got)
	}
	if got.Resources.CPU != 4 || got.Resources.Memory.String() != "4Gi" {
		t.Fatalf("resources: %+v", got.Resources)
	}
	if len(got.Credentials) != 0 {
		t.Fatalf("an empty list of the sandbox's is its choice: %v", got.Credentials)
	}
	if tmpl.Resources.CPU != 2 {
		t.Fatal("merge changed the template")
	}
}

func TestDefaults(t *testing.T) {
	p := &sandboxv1.SandboxParameters{}
	defaults(p)
	if p.Resources.CPU != 2 || p.Resources.Memory.String() != "2Gi" || p.Resources.Disk != nil {
		t.Fatalf("%+v", p.Resources)
	}
}

func TestNetwork(t *testing.T) {
	if n := network("docker.io/library/python@sha256:x", nil, nil, "cluster.local"); n != nil {
		t.Fatalf("the internet needs no network of its own: %v", n)
	}
	n := network("ghcr.io/a/b@sha256:x", &sandboxv1.Egress{Domains: []string{"pypi.org", "ghcr.io"}}, []string{"sbx-a"}, "cluster.local")
	want := []string{"*.cluster.local", "*.githubusercontent.com", "ghcr.io", "pypi.org"}
	if !n.RestrictEgressNames || !slices.Equal(n.EgressDomains, want) || n.SecurityGroups[0] != "sbx-a" {
		t.Fatalf("domains %v, want %v: %v", n.EgressDomains, want, n)
	}
	none := network("quay.io/x@sha256:y", &sandboxv1.Egress{None: true, Domains: []string{"ignored.example"}}, nil, "cluster.local")
	if want := []string{"*.cluster.local", "quay.io"}; !slices.Equal(none.EgressDomains, want) {
		t.Fatalf("none reaches its registry and the cluster's names: %v", none.EgressDomains)
	}
	if outside := network("quay.io/x@sha256:y", &sandboxv1.Egress{None: true}, nil, ""); !slices.Equal(outside.EgressDomains, []string{"quay.io"}) {
		t.Fatalf("no cluster domain, no cluster names: %v", outside.EgressDomains)
	}
}

func TestClusterDomain(t *testing.T) {
	for _, c := range []struct{ conf, want string }{
		{"search feos-system.svc.cluster.local svc.cluster.local cluster.local eu-central-1.compute.internal\nnameserver 172.20.0.10\noptions ndots:5\n", "cluster.local"},
		{"search ns.svc.k8s.example. svc.k8s.example. k8s.example.\n", "k8s.example"},
		{"search old.svc.cluster.local svc.cluster.local\nsearch svc.other.local\n", "other.local"},
		{"search eu-central-1.compute.internal\nnameserver 10.3.0.2\n", ""},
		{"search svc. x\n", ""},
		{"", ""},
	} {
		if got := ClusterDomain([]byte(c.conf)); got != c.want {
			t.Errorf("ClusterDomain(%q) = %q, want %q", c.conf, got, c.want)
		}
	}
}

func TestClearPartHoldsNoCredential(t *testing.T) {
	b := &fleetv1.PodBindings{Http: []*fleetv1.HttpBinding{{Name: "echo", Upstream: "https://x",
		Credential: &fleetv1.HttpBinding_Headers{Headers: &fleetv1.HeaderCredential{Headers: map[string]string{"Authorization": "Bearer s3cret"}}}}}}
	p := clearPart(b, "v1")
	if p.Version != "v1" || len(p.Names) != 1 || p.Names[0] != "echo" {
		t.Fatalf("%v", p)
	}
	if clearPart(nil, "") != nil {
		t.Fatal("no credentials, no part")
	}
}

func TestClearPartOfAnInterceptCredential(t *testing.T) {
	b := &fleetv1.PodBindings{
		Http: []*fleetv1.HttpBinding{
			{Name: "gh", Upstream: "https://api.github.com", Mode: fleetv1.HttpBindingMode_HTTP_BINDING_MODE_INTERCEPT},
			{Name: "echo", Upstream: "https://x.example"},
		},
		InterceptCas: []*fleetv1.InterceptCa{{CertPem: "CERT", KeyPem: "KEY"}},
	}
	p := clearPart(b, "v")
	if len(p.Names) != 1 || p.Names[0] != "echo" || len(p.InterceptHosts) != 1 || p.InterceptHosts[0] != "api.github.com" {
		t.Fatalf("%v", p)
	}
	if len(p.InterceptCaPems) != 1 || p.InterceptCaPems[0] != "CERT" {
		t.Fatalf("the CA's certificate, never its key: %v", p.InterceptCaPems)
	}
	if _, err := interceptHost("https://api.github.com:8443"); err == nil {
		t.Fatal("an intercepted upstream off port 443")
	}
	certPEM, _, err := newInterceptCA("abc", []string{"api.github.com"})
	if err != nil {
		t.Fatal(err)
	}
	c, ok := parseCA(certPEM)
	if !ok || !c.IsCA || len(c.PermittedDNSDomains) != 1 || !c.PermittedDNSDomainsCritical {
		t.Fatalf("%+v", c)
	}
}
