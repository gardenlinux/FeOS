// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	sandboxv1 "github.com/gardenlinux/feos/kubernetes/api/v1alpha1"
)

func TestMergeExposeByCall(t *testing.T) {
	tmpl := &sandboxv1.SandboxParameters{ExposeByCall: sandboxv1.ExposeByCallDenied}
	if got := merge(&sandboxv1.SandboxParameters{}, tmpl); got.ExposeByCall != sandboxv1.ExposeByCallDenied {
		t.Fatalf("the template's Denied is lost: %q", got.ExposeByCall)
	}
	own := &sandboxv1.SandboxParameters{ExposeByCall: sandboxv1.ExposeByCallAllowed}
	if got := merge(own, tmpl); got.ExposeByCall != sandboxv1.ExposeByCallAllowed {
		t.Fatalf("the sandbox's Allowed does not win: %q", got.ExposeByCall)
	}
	if got := merge(&sandboxv1.SandboxParameters{}, &sandboxv1.SandboxParameters{}); got.ExposeByCall != "" {
		t.Fatalf("neither states it: %q", got.ExposeByCall)
	}
}

func TestCallsMayExpose(t *testing.T) {
	denied, allowed := sandboxv1.ExposeByCallDenied, sandboxv1.ExposeByCallAllowed
	sbx := func(spec sandboxv1.ExposeByCall, resolved *sandboxv1.ExposeByCall) *sandboxv1.Sandbox {
		s := &sandboxv1.Sandbox{}
		s.Spec.ExposeByCall = spec
		if resolved != nil {
			s.Status.Resolved = &sandboxv1.SandboxParameters{ExposeByCall: *resolved}
		}
		return s
	}
	tmplDenied := &sandboxv1.SandboxParameters{ExposeByCall: denied}
	empty := sandboxv1.ExposeByCall("")
	for _, c := range []struct {
		name string
		s    *sandboxv1.Sandbox
		t    *sandboxv1.SandboxParameters
		want bool
	}{
		{"nothing stated", sbx("", &empty), nil, true},
		{"resolved from the template", sbx("", &denied), nil, false},
		{"the sandbox's own, changed in place", sbx(denied, &allowed), nil, false},
		{"the sandbox's own Allowed over the resolved", sbx(allowed, &denied), nil, true},
		{"not made yet, the template's", sbx("", nil), tmplDenied, false},
		{"not made yet, the sandbox's over the template's", sbx(allowed, nil), tmplDenied, true},
		{"made: the template is not read again", sbx("", &empty), tmplDenied, true},
	} {
		if got := callsMayExpose(c.s, c.t); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

func TestEndpointsWithoutCallPortsWhenDenied(t *testing.T) {
	r := &Reconciler{PortDomain: "ports.example", DoorURL: "http://door"}
	s := &sandboxv1.Sandbox{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns"}}
	p := &sandboxv1.SandboxParameters{Ports: []sandboxv1.PortSpec{{Port: 3000}}}

	st := &sandboxv1.SandboxStatus{ExposedPorts: []int32{3000, 8080}}
	r.setEndpoints(s, st, p)
	if n := len(st.Endpoints.Ports); n != 2 || len(st.ExposedPorts) != 2 {
		t.Fatalf("Allowed serves the spec's and the call's ports: %+v, exposed %v", st.Endpoints.Ports, st.ExposedPorts)
	}

	p.ExposeByCall = sandboxv1.ExposeByCallDenied
	st = &sandboxv1.SandboxStatus{ExposedPorts: []int32{3000, 8080}}
	r.setEndpoints(s, st, p)
	if st.ExposedPorts != nil {
		t.Fatalf("the call's ports stay in the status: %v", st.ExposedPorts)
	}
	ports := st.Endpoints.Ports
	if len(ports) != 1 || ports[0].Port != 3000 || ports[0].From != "spec" || ports[0].Host != "3000--a--ns.ports.example" {
		t.Fatalf("Denied serves the spec's port alone: %+v", ports)
	}
}

func newExposeReconciler(t *testing.T, objs ...*sandboxv1.Sandbox) *Reconciler {
	t.Helper()
	scheme := runtime.NewScheme()
	_ = sandboxv1.AddToScheme(scheme)
	b := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&sandboxv1.Sandbox{})
	for _, o := range objs {
		b = b.WithObjects(o)
	}
	c := b.Build()
	return &Reconciler{C: c, API: c, PortDomain: "ports.example", DoorURL: "http://door",
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

func madeSandbox(spec sandboxv1.ExposeByCall) *sandboxv1.Sandbox {
	s := &sandboxv1.Sandbox{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns"}}
	s.Spec.ExposeByCall = spec
	s.Spec.Ports = []sandboxv1.PortSpec{{Port: 3000}}
	s.Status.Phase = sandboxv1.PhaseRunning
	s.Status.Resolved = &sandboxv1.SandboxParameters{Ports: []sandboxv1.PortSpec{{Port: 3000}}}
	s.Status.ExposedPorts = []int32{8080}
	return s
}

func TestChangeInPlaceDropsCallPorts(t *testing.T) {
	ctx := context.Background()
	s := madeSandbox(sandboxv1.ExposeByCallDenied)
	r := newExposeReconciler(t, s)
	r.setEndpoints(s, &s.Status, s.Status.Resolved)
	if err := r.C.Status().Update(ctx, s); err != nil {
		t.Fatal(err)
	}
	if len(s.Status.Endpoints.Ports) != 2 {
		t.Fatalf("before the change both are served: %+v", s.Status.Endpoints.Ports)
	}
	if err := r.changeInPlace(ctx, s); err != nil {
		t.Fatal(err)
	}
	var got sandboxv1.Sandbox
	if err := r.C.Get(ctx, types.NamespacedName{Namespace: "ns", Name: "a"}, &got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Resolved.ExposeByCall != sandboxv1.ExposeByCallDenied {
		t.Fatalf("exposeByCall does not change in place: %q", got.Status.Resolved.ExposeByCall)
	}
	if len(got.Status.ExposedPorts) != 0 {
		t.Fatalf("the call's port stays in the status: %v", got.Status.ExposedPorts)
	}
	if p := got.Status.Endpoints.Ports; len(p) != 1 || p[0].Port != 3000 {
		t.Fatalf("the spec's port alone is served: %+v", p)
	}
}

func TestExposeRefusedWhenDenied(t *testing.T) {
	ctx := context.Background()
	key := types.NamespacedName{Namespace: "ns", Name: "a"}
	r := newExposeReconciler(t, madeSandbox(sandboxv1.ExposeByCallDenied))
	for _, on := range []bool{true, false} {
		if _, err := r.Expose(ctx, key, 9090, on); !errors.Is(err, ErrExposeDenied) {
			t.Fatalf("expose %v: %v, want ErrExposeDenied", on, err)
		}
	}
	if err := r.ExposeByCall(ctx, key); !errors.Is(err, ErrExposeDenied) {
		t.Fatalf("ExposeByCall: %v", err)
	}

	r = newExposeReconciler(t, madeSandbox(""))
	url, err := r.Expose(ctx, key, 9090, true)
	if err != nil || url != "https://9090--a--ns.ports.example/" {
		t.Fatalf("Allowed: %q, %v", url, err)
	}
	if err := r.ExposeByCall(ctx, key); err != nil {
		t.Fatalf("ExposeByCall: %v", err)
	}
}

func TestExposeByCallReadsTheTemplateBeforeTheSandboxIsMade(t *testing.T) {
	ctx := context.Background()
	s := &sandboxv1.Sandbox{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns"}}
	s.Spec.Template = "agents"
	tmpl := &sandboxv1.SandboxTemplate{ObjectMeta: metav1.ObjectMeta{Name: "agents", Namespace: "ns"},
		Spec: sandboxv1.SandboxParameters{ExposeByCall: sandboxv1.ExposeByCallDenied}}
	r := newExposeReconciler(t, s)
	if err := r.C.Create(ctx, tmpl); err != nil {
		t.Fatal(err)
	}
	if err := r.ExposeByCall(ctx, types.NamespacedName{Namespace: "ns", Name: "a"}); !errors.Is(err, ErrExposeDenied) {
		t.Fatalf("%v, want ErrExposeDenied", err)
	}
}
