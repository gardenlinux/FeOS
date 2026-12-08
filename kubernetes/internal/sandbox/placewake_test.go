// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"errors"
	"testing"
	"time"

	"google.golang.org/grpc"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sandboxv1 "github.com/gardenlinux/feos/kubernetes/api/v1alpha1"
	"github.com/gardenlinux/feos/kubernetes/internal/fleet"
)

// every node is connected, and none is called.
type connected struct{}

func (connected) Conn(context.Context, string) (grpc.ClientConnInterface, error) {
	return nil, errors.New("no node in this test")
}
func (connected) Connected(string) bool { return true }

func withMemory(s *sandboxv1.Sandbox, q string) *sandboxv1.Sandbox {
	m := resource.MustParse(q)
	s.Status.Resolved.Resources.Memory = &m
	return s
}

// A placement counts the room that the placement a moment before booked,
// although the cache does not hold its sandbox's status yet: the
// sandboxes are read from the API.
func TestPlaceBooksWhatTheAPIHasPlaced(t *testing.T) {
	node := func(name string) *sandboxv1.SandboxNode {
		return &sandboxv1.SandboxNode{ObjectMeta: metav1.ObjectMeta{Name: name},
			Status: sandboxv1.SandboxNodeStatus{MemoryBytes: 10 << 30}}
	}
	// Placed on node-a a moment ago, with 4Gi of node-a's 6Gi share.
	placed := withMemory(placedSandbox("box-1", "node-a", sandboxv1.PhasePending, ""), "4Gi")
	// The cache's view: not placed yet.
	stale := placed.DeepCopy()
	stale.Status.Phase, stale.Status.Node = sandboxv1.PhaseHibernated, ""
	next := withMemory(placedSandbox("box-2", "", sandboxv1.PhasePending, ""), "4Gi")

	r := testReconciler(t, nil)
	r.C = testClient(t, node("node-a"), node("node-b"), stale, next)
	r.API = testClient(t, node("node-a"), node("node-b"), placed, next)
	r.Conns = connected{}
	r.Fleet = fleet.New(fleet.Config{}, r.C, r.API, nil)

	got, err := r.place(context.Background(), next)
	if err != nil {
		t.Fatal(err)
	}
	if got != "node-b" {
		t.Fatalf("placed on %s, where box-1 left 2Gi of 6Gi for its 4Gi", got)
	}
}

// A resume that the node made is written although another write of the
// sandbox came between: the caller gets the running sandbox, not the
// conflict. A sandbox that left the phase meanwhile keeps the conflict.
func TestAResumeIsWrittenAfterAConflict(t *testing.T) {
	ctx := context.Background()
	running := func(st *sandboxv1.SandboxStatus) { st.Phase = sandboxv1.PhaseRunning }
	for _, c := range []struct {
		name   string
		now    sandboxv1.SandboxPhase // what another writer left meanwhile
		wantOK bool
		want   sandboxv1.SandboxPhase
	}{
		{"still paused", sandboxv1.PhasePaused, true, sandboxv1.PhaseRunning},
		{"running already", sandboxv1.PhaseRunning, true, sandboxv1.PhaseRunning},
		{"hibernated meanwhile", sandboxv1.PhaseHibernated, false, sandboxv1.PhaseHibernated},
	} {
		t.Run(c.name, func(t *testing.T) {
			cl := testClient(t, placedSandbox("box-1", "node-a", sandboxv1.PhasePaused, ""))
			r := testReconciler(t, nil)
			r.C, r.API = cl, cl
			key := client.ObjectKey{Namespace: "team-a", Name: "box-1"}
			var stale, other sandboxv1.Sandbox
			if err := cl.Get(ctx, key, &stale); err != nil {
				t.Fatal(err)
			}
			// Another writer: the stale copy's version is old now.
			if err := cl.Get(ctx, key, &other); err != nil {
				t.Fatal(err)
			}
			other.Status.Phase = c.now
			other.Status.LastActiveTime = &metav1.Time{}
			if err := cl.Status().Update(ctx, &other); err != nil {
				t.Fatal(err)
			}

			err := r.setStatusAfter(ctx, &stale, sandboxv1.PhasePaused, sandboxv1.PhaseRunning, running)
			if c.wantOK && err != nil {
				t.Fatalf("a resume the node made failed its caller: %v", err)
			}
			if !c.wantOK && !apierrors.IsConflict(err) {
				t.Fatalf("want the conflict, got %v", err)
			}
			var got sandboxv1.Sandbox
			if err := cl.Get(ctx, key, &got); err != nil {
				t.Fatal(err)
			}
			if got.Status.Phase != c.want {
				t.Fatalf("phase %s, want %s", got.Status.Phase, c.want)
			}
		})
	}
}

// a node whose every call waits for its caller's deadline, and that
// remembers whether the call had one.
type hangingNode struct{ deadline chan time.Duration }

func (n hangingNode) Conn(context.Context, string) (grpc.ClientConnInterface, error) { return n, nil }
func (hangingNode) Connected(string) bool                                            { return true }
func (n hangingNode) Invoke(ctx context.Context, _ string, _, _ any, _ ...grpc.CallOption) error {
	d, ok := ctx.Deadline()
	if !ok {
		n.deadline <- -1
		return errors.New("a call without a deadline would hang for good")
	}
	n.deadline <- time.Until(d)
	<-ctx.Done()
	return ctx.Err()
}
func (hangingNode) NewStream(context.Context, *grpc.StreamDesc, string, ...grpc.CallOption) (grpc.ClientStream, error) {
	return nil, errors.New("no streams")
}

// A pod's deletion on a node that never answers runs out, and its
// sandbox's finalizer is tried again, instead of holding the one worker
// that every sandbox waits for: the reconcile's context has no deadline,
// the deletion has one of its own.
func TestADeletionOnAHangingNodeRunsOut(t *testing.T) {
	n := hangingNode{deadline: make(chan time.Duration, 1)}
	r := testReconciler(t, nil)
	r.Conns = n
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.deleteOn(ctx, "node-a", "pod-1", nil) }()
	if d := <-n.deadline; d < 0 || d > deleteTimeout {
		t.Errorf("the deletion's deadline is %v away, want one within %v", d, deleteTimeout)
	}
	cancel() // instead of waiting the minute
	if err := <-done; err == nil {
		t.Fatal("a deletion that ran out succeeded")
	}
}
