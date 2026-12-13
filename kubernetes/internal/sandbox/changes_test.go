// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"errors"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sandboxv1 "github.com/gardenlinux/feos/kubernetes/api/v1alpha1"
)

func closed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// A change wakes every call that waits for its sandbox, and no other; a
// call that subscribed before it looked hears of a change in between.
func TestAChangeWakesItsWaiters(t *testing.T) {
	var c changes
	a := types.NamespacedName{Namespace: "team-a", Name: "box-1"}
	b := types.NamespacedName{Namespace: "team-a", Name: "box-2"}
	ch1, stop1 := c.next(a)
	ch2, stop2 := c.next(a)
	other, stopOther := c.next(b)
	if c.waiting(a) != 2 || c.waiting(b) != 1 {
		t.Fatalf("waiting: %d and %d, want 2 and 1", c.waiting(a), c.waiting(b))
	}
	c.changed(a)
	if !closed(ch1) || !closed(ch2) {
		t.Fatal("a change did not wake the calls that wait for it")
	}
	if closed(other) {
		t.Fatal("a change woke a call that waits for another sandbox")
	}
	stop1()
	stop2()
	stopOther()
	if len(c.m) != 0 {
		t.Fatalf("%d entries left after every call stopped waiting", len(c.m))
	}
}

// A call that stops waiting leaves nothing behind, and takes nothing of a
// call that waits for the sandbox's change after it.
func TestAWaiterThatStopsIsGone(t *testing.T) {
	var c changes
	key := types.NamespacedName{Namespace: "team-a", Name: "box-1"}
	_, stop := c.next(key)
	stop()
	stop() // twice is once
	if len(c.m) != 0 {
		t.Fatalf("%d entries left by a call that stopped waiting", len(c.m))
	}

	_, stopOld := c.next(key)
	c.changed(key)
	ch, stopNew := c.next(key)
	stopOld()
	if c.waiting(key) != 1 {
		t.Fatal("a call that waited for an earlier change took the entry of one that waits now")
	}
	c.changed(key)
	if !closed(ch) {
		t.Fatal("the change did not wake the call that waits now")
	}
	stopNew()
	if len(c.m) != 0 {
		t.Fatalf("%d entries left", len(c.m))
	}
}

// The informer's add, update and delete each are a change, also a delete
// whose last state the informer missed.
func TestTheInformersEventsAreChanges(t *testing.T) {
	var c changes
	h := c.handler()
	s := &sandboxv1.Sandbox{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "box-1"}}
	key := types.NamespacedName{Namespace: "team-a", Name: "box-1"}
	for name, ev := range map[string]func(){
		"add":    func() { h.OnAdd(s, false) },
		"update": func() { h.OnUpdate(s, s) },
		"delete": func() { h.OnDelete(s) },
		"delete, last state unknown": func() {
			h.OnDelete(toolscache.DeletedFinalStateUnknown{Key: "team-a/box-1", Obj: s})
		},
		"delete, no last state": func() { h.OnDelete(toolscache.DeletedFinalStateUnknown{Key: "team-a/box-1"}) },
	} {
		ch, stop := c.next(key)
		ev()
		if !closed(ch) {
			t.Errorf("%s: no change", name)
		}
		stop()
	}
	if len(c.m) != 0 {
		t.Fatalf("%d entries left", len(c.m))
	}
}

// An informer's store holds a change before the handler hears of it: a
// call that the change wakes reads it from the cache.
func TestTheCacheHoldsTheChangeItWakesFor(t *testing.T) {
	s := placedSandbox("box-1", "node-a", sandboxv1.PhasePending, "")
	s.ResourceVersion = "1"
	fw := watch.NewFake()
	lw := &toolscache.ListWatch{
		ListFunc: func(metav1.ListOptions) (runtime.Object, error) {
			return &sandboxv1.SandboxList{ListMeta: metav1.ListMeta{ResourceVersion: "1"}, Items: []sandboxv1.Sandbox{*s}}, nil
		},
		WatchFunc: func(metav1.ListOptions) (watch.Interface, error) { return fw, nil },
	}
	inf := toolscache.NewSharedIndexInformer(lw, &sandboxv1.Sandbox{}, 0, toolscache.Indexers{})
	var c changes
	reg, err := inf.AddEventHandler(c.handler())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go inf.Run(ctx.Done())
	// The handler's own sync: the informer's says only that the store
	// holds the list, and the list's add may reach the handler later and
	// wake the call below before the update.
	if !toolscache.WaitForCacheSync(ctx.Done(), reg.HasSynced) {
		t.Fatal("the informer did not sync")
	}

	key := types.NamespacedName{Namespace: s.Namespace, Name: s.Name}
	ch, stop := c.next(key)
	defer stop()
	running := s.DeepCopy()
	running.ResourceVersion = "2"
	running.Status.Phase = sandboxv1.PhaseRunning
	fw.Modify(running)
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("the informer's update woke no one")
	}
	o, ok, err := inf.GetStore().GetByKey("team-a/box-1")
	if err != nil || !ok || o.(*sandboxv1.Sandbox).Status.Phase != sandboxv1.PhaseRunning {
		t.Fatalf("the cache holds %v (%v, %v) when the change wakes the call", o, ok, err)
	}
}

// fakeInformers is a manager's cache that records the informers asked of
// it and the handlers added to them.
type fakeInformers struct {
	err      error
	asked    []client.Object
	handlers []toolscache.ResourceEventHandler
}

func (f *fakeInformers) GetInformer(_ context.Context, obj client.Object, _ ...cache.InformerGetOption) (cache.Informer, error) {
	f.asked = append(f.asked, obj)
	if f.err != nil {
		return nil, f.err
	}
	return fakeInformer{f: f}, nil
}

// fakeInformer takes handlers; what else of an informer is asked of it
// panics, which fails the test.
type fakeInformer struct {
	cache.Informer
	f *fakeInformers
}

func (i fakeInformer) AddEventHandler(h toolscache.ResourceEventHandler) (toolscache.ResourceEventHandlerRegistration, error) {
	i.f.handlers = append(i.f.handlers, h)
	return nil, nil
}

// The manager's Sandbox informer tells the calls that wait for a sandbox of
// its changes: a call goes on at the informer's update, not at its tick.
func TestTheSandboxInformerWakesTheCalls(t *testing.T) {
	noTick(t)
	s := placedSandbox("box-1", "node-a", sandboxv1.PhasePending, "")
	r := testReconciler(t, nil)
	cl := testClient(t, s)
	r.C, r.API = cl, cl
	var inf fakeInformers
	if err := r.changes.listen(context.Background(), &inf); err != nil {
		t.Fatal(err)
	}
	if len(inf.asked) != 1 {
		t.Fatalf("%d informers asked for, want the Sandbox's", len(inf.asked))
	}
	if _, ok := inf.asked[0].(*sandboxv1.Sandbox); !ok {
		t.Fatalf("the informer of %T asked for, want the Sandbox's", inf.asked[0])
	}
	if len(inf.handlers) != 1 {
		t.Fatalf("%d handlers added to the Sandbox informer, want 1", len(inf.handlers))
	}

	key := types.NamespacedName{Namespace: s.Namespace, Name: s.Name}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := r.Wake(ctx, key)
		done <- err
	}()
	waitFor(t, "call waiting", func() bool { return r.changes.waiting(key) == 1 })
	now := s.DeepCopy()
	if err := cl.Get(context.Background(), key, now); err != nil {
		t.Fatal(err)
	}
	now.Status.Phase = sandboxv1.PhaseRunning
	if err := cl.Status().Update(context.Background(), now); err != nil {
		t.Fatal(err)
	}
	inf.handlers[0].OnUpdate(s, now)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("woke with %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the call still waits after the Sandbox informer's update")
	}
}

// A cache that hands out no Sandbox informer fails the setup, rather than
// leave the calls to their tick.
func TestNoSandboxInformerFailsTheSetup(t *testing.T) {
	var c changes
	gone := errors.New("no informer")
	if err := c.listen(context.Background(), &fakeInformers{err: gone}); !errors.Is(err, gone) {
		t.Fatalf("listen: %v, want %v", err, gone)
	}
}
