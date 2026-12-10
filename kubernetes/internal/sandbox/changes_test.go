// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	toolscache "k8s.io/client-go/tools/cache"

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
	if _, err := inf.AddEventHandler(c.handler()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go inf.Run(ctx.Done())
	if !toolscache.WaitForCacheSync(ctx.Done(), inf.HasSynced) {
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
