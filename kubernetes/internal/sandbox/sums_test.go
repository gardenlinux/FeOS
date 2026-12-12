// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"fmt"
	"maps"
	"math/rand/v2"
	"strconv"
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"
	toolscache "k8s.io/client-go/tools/cache"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sandboxv1 "github.com/gardenlinux/feos/kubernetes/api/v1alpha1"
	"github.com/gardenlinux/feos/kubernetes/internal/fleet"
)

// feedSums hands the sums every sandbox of c, as the informer's first list
// does, and has them ready.
func feedSums(t *testing.T, r *Reconciler, c client.Client) {
	t.Helper()
	var all sandboxv1.SandboxList
	if err := c.List(context.Background(), &all); err != nil {
		t.Fatal(err)
	}
	h := r.sums.handler()
	for i := range all.Items {
		h.OnAdd(&all.Items[i], true)
	}
	r.sums.synced = func() bool { return true }
}

// The sums count what the walk of the cache counts, the bookings the
// cache does not show yet included, whatever the sandboxes do: placed,
// moved, released, deleted, booked with a write that is shown or not.
func TestTheSumsCountAsTheWalk(t *testing.T) {
	ctx := context.Background()
	rng := rand.New(rand.NewPCG(1, 2))
	api := testClient(t)
	walk := testReconciler(t, nil)
	walk.C, walk.API = api, api
	sums := testReconciler(t, nil)
	sums.C, sums.API = api, api
	feedSums(t, sums, api)
	h := sums.sums.handler()
	nodes := []string{"node-a", "node-b", "node-c", ""}
	phases := []sandboxv1.SandboxPhase{sandboxv1.PhasePending, sandboxv1.PhaseRunning, sandboxv1.PhasePaused,
		sandboxv1.PhaseHibernated, sandboxv1.PhaseFailed}
	var names []string
	for step := range 400 {
		switch op := rng.IntN(10); {
		case op < 3 || len(names) == 0: // a new sandbox
			name := fmt.Sprintf("box-%d", step)
			s := placedSandbox(name, nodes[rng.IntN(len(nodes))], phases[rng.IntN(len(phases))], "")
			s.Status.Resolved.Resources.Memory = resource.NewQuantity(int64(1+rng.IntN(4))<<30, resource.BinarySI)
			if err := api.Create(ctx, s); err != nil {
				t.Fatal(err)
			}
			h.OnAdd(s.DeepCopy(), false)
			names = append(names, name)
		case op < 7: // a change, booked or not, its write shown or not
			name := names[rng.IntN(len(names))]
			var s sandboxv1.Sandbox
			if err := api.Get(ctx, client.ObjectKey{Namespace: "team-a", Name: name}, &s); err != nil {
				t.Fatal(err)
			}
			node := nodes[rng.IntN(len(nodes))]
			if rng.IntN(2) == 0 {
				for _, r := range []*Reconciler{walk, sums} {
					r.book(&s, node, s.Status.Resolved.Resources.Memory.Value())
				}
			}
			if rng.IntN(4) > 0 { // else booked, and nothing written after
				s.Status.Node, s.Status.Phase = node, phases[rng.IntN(len(phases))]
				if err := api.Status().Update(ctx, &s); err != nil {
					t.Fatal(err)
				}
				h.OnUpdate(nil, s.DeepCopy())
			}
		default: // a deletion
			i := rng.IntN(len(names))
			var s sandboxv1.Sandbox
			if err := api.Get(ctx, client.ObjectKey{Namespace: "team-a", Name: names[i]}, &s); err != nil {
				t.Fatal(err)
			}
			if err := api.Delete(ctx, &s); err != nil {
				t.Fatal(err)
			}
			if rng.IntN(2) == 0 {
				h.OnDelete(&s)
			} else {
				h.OnDelete(toolscache.DeletedFinalStateUnknown{Key: "team-a/" + s.Name, Obj: &s})
			}
			names = append(names[:i], names[i+1:]...)
		}
		self := types.UID("none")
		if len(names) > 0 {
			self = types.UID("uid-" + names[rng.IntN(len(names))])
		}
		want, err := walk.walkBooked(ctx, self)
		if err != nil {
			t.Fatal(err)
		}
		got := sums.sums.booked(&sums.bookings, self, time.Now())
		for node, v := range want {
			if v == 0 {
				delete(want, node)
			}
		}
		if !maps.Equal(got, want) {
			t.Fatalf("step %d: the sums count %v, the walk %v", step, got, want)
		}
	}
}

// lagging is the API whose writes the sums hear of late, or not at all
// while held: the informer's handler behind the cache.
type lagging struct {
	client.Client
	r    *Reconciler
	mu   sync.Mutex
	held bool
	late []*sandboxv1.Sandbox
}

func (l *lagging) Status() client.SubResourceWriter { return laggingStatus{l.Client.Status(), l} }

type laggingStatus struct {
	client.SubResourceWriter
	l *lagging
}

func (w laggingStatus) Update(ctx context.Context, o client.Object, opts ...client.SubResourceUpdateOption) error {
	time.Sleep(10 * time.Millisecond) // every placement of the test counts before any booking is written
	if err := w.SubResourceWriter.Update(ctx, o, opts...); err != nil {
		return err
	}
	if s, ok := o.(*sandboxv1.Sandbox); ok {
		w.l.mu.Lock()
		if w.l.held {
			w.l.late = append(w.l.late, s.DeepCopy())
		} else {
			w.l.r.sums.put(s)
		}
		w.l.mu.Unlock()
	}
	return nil
}

// Placements counted from the sums book no room twice, however far the
// sums' events lag: while they hear of no booking at all, the ledger
// counts every one, and once they hear of them all, they count them.
func TestPlacementsFromTheSumsBookNoRoomTwice(t *testing.T) {
	ctx := context.Background()
	reg := newRegistry(t)
	objs := []client.Object{nodeWith("node-a", 4<<30), nodeWith("node-b", 4<<30)} // 60 %: room for one of 2Gi each
	var keys []client.ObjectKey
	for i := range 6 {
		s := newSandbox(fmt.Sprintf("box-%d", i), reg.image())
		objs = append(objs, s)
		keys = append(keys, client.ObjectKeyFromObject(s))
	}
	base := testClient(t, objs...)
	r := testReconciler(t, testIssuer(t))
	api := &lagging{Client: base, r: r, held: true}
	r.Workers = len(keys)
	r.C, r.API, r.Conns = api, api, &podNode{}
	r.Fleet = fleet.New(fleet.Config{}, api, api, nil)
	feedSums(t, r, base)

	reconcileAll := func() {
		var wg sync.WaitGroup
		for _, k := range keys {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: k}); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
	}
	reconcileAll()
	placed := func() map[string]int {
		booked := map[string]int{}
		for _, k := range keys {
			var s sandboxv1.Sandbox
			if err := base.Get(ctx, k, &s); err != nil {
				t.Fatal(err)
			}
			if s.Status.Node != "" {
				booked[s.Status.Node]++
			}
		}
		return booked
	}
	if booked := placed(); booked["node-a"] != 1 || booked["node-b"] != 1 {
		t.Fatalf("with the sums' events held: booked %v; want one on each node", booked)
	}
	// The sums hear of every write now; the bookings they show are
	// forgotten, and no room is booked twice still.
	api.mu.Lock()
	for _, s := range api.late {
		r.sums.put(s)
	}
	api.late, api.held = nil, false
	api.mu.Unlock()
	reconcileAll()
	if booked := placed(); booked["node-a"] != 1 || booked["node-b"] != 1 {
		t.Fatalf("with the sums' events heard: booked %v; want one on each node", booked)
	}
	r.placing.Lock()
	left := len(r.bookings.m)
	r.placing.Unlock()
	if left != 0 {
		t.Fatalf("%d bookings the sums show are still noted", left)
	}
}

// A booking of a sandbox the sums do not have yet (its add not heard of)
// counts for seedGrace from when it was noted, then no more.
func TestABookingTheSumsDoNotHaveCountsForAWhile(t *testing.T) {
	r := testReconciler(t, nil)
	r.sums.synced = func() bool { return true }
	s := placedSandbox("box-1", "node-a", sandboxv1.PhasePending, "")
	s.ResourceVersion = "7"
	r.book(s, "node-a", 2<<30)
	if got := r.sums.booked(&r.bookings, "other", time.Now()); got["node-a"] != 2<<30 {
		t.Fatalf("booked %v; want the booking counted", got)
	}
	if got := r.sums.booked(&r.bookings, "other", time.Now().Add(seedGrace+time.Second)); len(got) != 0 || len(r.bookings.m) != 0 {
		t.Fatalf("after seedGrace: booked %v, %d bookings; want none", got, len(r.bookings.m))
	}
	// Shown: the sums have the sandbox past the version booked against.
	r.book(s, "node-a", 2<<30)
	shownAt := s.DeepCopy()
	shownAt.ResourceVersion = strconv.Itoa(8)
	shownAt.Status.Node = "node-b"
	r.sums.put(shownAt)
	if got := r.sums.booked(&r.bookings, "other", time.Now()); got["node-b"] == 0 || got["node-a"] != 0 || len(r.bookings.m) != 0 {
		t.Fatalf("shown: booked %v, %d bookings; want node-b's as the sums show it, no booking", got, len(r.bookings.m))
	}
}
