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
	ctrl "sigs.k8s.io/controller-runtime"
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
// although the cache does not hold its sandbox's status yet: the booking
// was noted before its write. Two nodes with room for one sandbox each
// take one each, and the third waits, on a cache that never catches up.
func TestPlaceBooksWhatTheCacheDoesNotShowYet(t *testing.T) {
	ctx := context.Background()
	reg := newRegistry(t)
	objs := func() []client.Object {
		return []client.Object{nodeWith("node-a", 4<<30), nodeWith("node-b", 4<<30), // 60 %: room for one of 2Gi each
			newSandbox("box-1", reg.image()), newSandbox("box-2", reg.image()), newSandbox("box-3", reg.image())}
	}
	api := testClient(t, objs()...)
	r := testReconciler(t, testIssuer(t))
	r.Workers = 4
	r.C = cached{Client: api, cache: testClient(t, objs()...)}
	r.API, r.Conns = api, &podNode{}
	r.Fleet = fleet.New(fleet.Config{}, api, api, nil)

	nodes := map[string]int{}
	for _, name := range []string{"box-1", "box-2", "box-3"} {
		key := client.ObjectKey{Namespace: "team-a", Name: name}
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
			t.Fatal(err)
		}
		var s sandboxv1.Sandbox
		if err := api.Get(ctx, key, &s); err != nil {
			t.Fatal(err)
		}
		nodes[s.Status.Node]++
	}
	if nodes["node-a"] != 1 || nodes["node-b"] != 1 || nodes[""] != 1 {
		t.Fatalf("placed %v; want one on each node and one waiting", nodes)
	}
}

// A booking the cache does not show yet counts until the cache shows its
// sandbox past the version the booking's write was made against; then
// the cache's sandbox counts, here released. A sandbox the cache no longer
// has books nothing.
func TestABookingCountsUntilTheCacheShowsIt(t *testing.T) {
	ctx := context.Background()
	at := func(s *sandboxv1.Sandbox, rv string) *sandboxv1.Sandbox { s.ResourceVersion = rv; return s }
	r := testReconciler(t, nil)
	r.Conns = connected{}
	r.bookings.seeded = true
	unplaced := at(withMemory(placedSandbox("box-1", "", sandboxv1.PhasePending, ""), "4Gi"), "100")
	next := withMemory(placedSandbox("box-2", "", sandboxv1.PhasePending, ""), "4Gi")
	r.book(unplaced, "node-a", 4<<30)

	for _, c := range []struct {
		name  string
		cache *sandboxv1.Sandbox // box-1 as the cache shows it; nil: gone
		want  string
	}{
		{"before the write", unplaced, "node-b"},
		{"still before the write", unplaced.DeepCopy(), "node-b"},
		{"released after the write", at(withMemory(placedSandbox("box-1", "node-a", sandboxv1.PhaseFailed, ""), "4Gi"), "101"), "node-a"},
	} {
		objs := []client.Object{nodeWith("node-a", 10<<30), nodeWith("node-b", 8<<30), next}
		if c.cache != nil {
			objs = append(objs, c.cache)
		}
		r.C = testClient(t, objs...)
		r.Fleet = fleet.New(fleet.Config{}, r.C, r.C, nil)
		got, err := r.place(ctx, next)
		if err != nil {
			t.Fatal(err)
		}
		if got != c.want {
			t.Fatalf("%s: placed on %s, want %s", c.name, got, c.want)
		}
	}
	if len(r.bookings.m) != 0 {
		t.Fatalf("bookings kept after the cache showed them: %v", r.bookings.m)
	}

	// Noted again, for a sandbox the cache does not have: deleted.
	r.book(unplaced, "node-a", 4<<30)
	r.C = testClient(t, nodeWith("node-a", 10<<30), nodeWith("node-b", 8<<30), next)
	if got, err := r.place(ctx, next); err != nil || got != "node-a" {
		t.Fatalf("with box-1 gone: placed on %s (%v), want node-a", got, err)
	}
}

// The leader's first placement reads the bookings from the API once: a
// booking the leader before it wrote, which the cache does not show yet,
// counts.
func TestTheFirstPlacementReadsTheAPI(t *testing.T) {
	ctx := context.Background()
	placed := withMemory(placedSandbox("box-1", "node-a", sandboxv1.PhasePending, ""), "4Gi")
	placed.ResourceVersion = "200"
	stale := placed.DeepCopy()
	stale.Status.Phase, stale.Status.Node = sandboxv1.PhaseHibernated, ""
	stale.ResourceVersion = "150"
	next := withMemory(placedSandbox("box-2", "", sandboxv1.PhasePending, ""), "4Gi")

	r := testReconciler(t, nil)
	r.C = testClient(t, nodeWith("node-a", 10<<30), nodeWith("node-b", 8<<30), stale, next)
	r.API = testClient(t, nodeWith("node-a", 10<<30), nodeWith("node-b", 8<<30), placed, next)
	r.Conns = connected{}
	r.Fleet = fleet.New(fleet.Config{}, r.C, r.API, nil)

	got, err := r.place(ctx, next)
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
