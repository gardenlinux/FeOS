// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package fleet

import (
	"context"
	"net/netip"
	"path/filepath"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	authnv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	fleetv1 "github.com/gardenlinux/feos/go/gen/feos/fleet/v1"
	"github.com/gardenlinux/feos/go/pki"
	sandboxv1 "github.com/gardenlinux/feos/kubernetes/api/v1alpha1"
)

// reviews answers token reviews: token → user and bound node.
type reviews map[string][2]string

func TestJoinAsThePod(t *testing.T) {
	dir := t.TempDir()
	if err := pki.InitCA(pki.InitCAOptions{RootDir: filepath.Join(dir, "root"), Dir: filepath.Join(dir, "ca"),
		TrustDomain: "sandboxes.test", ControlPlaneDomain: "feos-system.svc", DNSDomains: []string{"svc"}}); err != nil {
		t.Fatal(err)
	}
	iss, _ := pki.LoadIssuer(filepath.Join(dir, "ca"), "sandboxes.test")
	sa := "system:serviceaccount:feos-system:feos-node"
	known := reviews{
		"pod-a":   {sa, "ip-10-3-1-2.eu-central-1.compute.internal"},
		"other":   {"system:serviceaccount:team-a:agent", "ip-10-3-1-2.eu-central-1.compute.internal"},
		"unbound": {sa, ""},
	}
	scheme := runtime.NewScheme()
	_ = sandboxv1.AddToScheme(scheme)
	_ = authnv1.AddToScheme(scheme)
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(&sandboxv1.SandboxNode{ObjectMeta: metav1.ObjectMeta{Name: "ip-10-3-1-2"}}).
		WithStatusSubresource(&sandboxv1.SandboxNode{}).
		WithInterceptorFuncs(interceptor.Funcs{Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if tr, ok := obj.(*authnv1.TokenReview); ok {
				if a, ok := known[tr.Spec.Token]; ok && len(tr.Spec.Audiences) == 1 && tr.Spec.Audiences[0] == "feos-join" {
					tr.Status.Authenticated = true
					tr.Status.User.Username = a[0]
					if a[1] != "" {
						tr.Status.User.Extra = map[string]authnv1.ExtraValue{nodeNameExtra: {a[1]}}
					}
				}
				return nil
			}
			return cl.Create(ctx, obj, opts...)
		}}).Build()
	s := New(Config{Instances: func() []*fleetv1.ControlPlaneInstance { return nil }, PodNetwork: netip.MustParsePrefix("fd00::/64"),
		JoinAudience: "feos-join", NodeServiceAccount: sa}, c, c, iss)
	ctx := context.Background()
	for _, tc := range []struct{ token, name string }{
		{"nobody", "ip-10-3-1-2"}, {"other", "ip-10-3-1-2"}, {"unbound", "ip-10-3-1-2"}, {"pod-a", "ip-10-3-9-9"},
	} {
		if _, err := s.join(ctx, &fleetv1.JoinRequest{Token: tc.token, Name: tc.name, Csr: csr(t)}); status.Code(err) != codes.PermissionDenied {
			t.Errorf("%s as %s: %v, want PermissionDenied", tc.token, tc.name, err)
		}
	}
	resp, err := s.join(ctx, &fleetv1.JoinRequest{Token: "pod-a", Name: "ip-10-3-1-2", Csr: csr(t)})
	if err != nil || resp.Name != "ip-10-3-1-2" {
		t.Fatalf("the pod's own node: %v %v", resp, err)
	}
	if _, err := s.join(ctx, &fleetv1.JoinRequest{Token: "pod-a", Name: "ip-10-3-1-2", Csr: csr(t)}); err != nil {
		t.Fatalf("a node that lost its key joins again as its pod: %v", err)
	}
}
