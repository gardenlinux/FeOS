// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"errors"
	"testing"
	"time"

	sandboxv1 "github.com/gardenlinux/feos/kubernetes/api/v1alpha1"
	"k8s.io/apimachinery/pkg/types"
)

// A sandbox the reconciler has just paused may still be Running in the
// cache: a call waits for the cache rather than reach a suspended pod.
func TestWakeWaitsForAPauseTheCacheHasNotSeen(t *testing.T) {
	s := placedSandbox("agent-1", "node-a", sandboxv1.PhaseRunning, "")
	r := testReconciler(t, nil)
	r.C = testClient(t, s)
	key := types.NamespacedName{Namespace: s.Namespace, Name: s.Name}

	if _, done, err := r.wakeStep(context.Background(), key); err != nil || !done {
		t.Fatalf("running, not paused: done %v, err %v; want done", done, err)
	}

	a := r.act(key)
	r.mu.Lock()
	a.suspended = true
	r.mu.Unlock()
	if _, done, err := r.wakeStep(context.Background(), key); err != nil || done {
		t.Fatalf("paused, cache still Running: done %v, err %v; want to wait", done, err)
	}

	paused := s.DeepCopy()
	paused.Status.Phase = sandboxv1.PhasePaused
	r.observe(paused)
	r.mu.Lock()
	stale := a.suspended
	r.mu.Unlock()
	if stale {
		t.Fatal("the cache showed Paused, but the pause is still taken for unseen")
	}
	if _, done, err := r.wakeStep(context.Background(), key); err != nil || !done {
		t.Fatalf("running again: done %v, err %v; want done", done, err)
	}
}

// noTick lets only the cache's change wake a call that waits, for the
// test's length.
func noTick(t *testing.T) {
	was := wakeTick
	wakeTick = time.Hour
	t.Cleanup(func() { wakeTick = was })
}

// waitFor waits a few seconds for ok.
func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("no %s in 5s", what)
		}
	}
}

// A call that waits for its sandbox to come up goes on as soon as the
// cache shows it running, not at its next tick.
func TestWakeGoesOnAtTheCachesChange(t *testing.T) {
	noTick(t)
	s := placedSandbox("box-1", "node-a", sandboxv1.PhasePending, "")
	r := testReconciler(t, nil)
	cl := testClient(t, s)
	r.C, r.API = cl, cl
	key := types.NamespacedName{Namespace: s.Namespace, Name: s.Name}
	type woken struct {
		s   *sandboxv1.Sandbox
		err error
	}
	done := make(chan woken, 1)
	go func() {
		s, err := r.Wake(context.Background(), key)
		done <- woken{s, err}
	}()
	waitFor(t, "call waiting", func() bool { return r.changes.waiting(key) == 1 })

	// The reconciler's write, and the informer's event of it.
	var now sandboxv1.Sandbox
	if err := cl.Get(context.Background(), key, &now); err != nil {
		t.Fatal(err)
	}
	now.Status.Phase = sandboxv1.PhaseRunning
	if err := cl.Status().Update(context.Background(), &now); err != nil {
		t.Fatal(err)
	}
	r.changes.handler().OnUpdate(s, &now)

	select {
	case w := <-done:
		if w.err != nil || w.s.Status.Phase != sandboxv1.PhaseRunning {
			t.Fatalf("woke with %v, %v; want the running sandbox", w.s, w.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the call still waits after the cache showed the sandbox running")
	}
	if n := len(r.changes.m); n != 0 {
		t.Fatalf("%d subscriptions left after the call", n)
	}
}

// A call that gives up while it waits leaves no subscription behind.
func TestWakeThatGivesUpLeavesNothing(t *testing.T) {
	noTick(t)
	s := placedSandbox("box-1", "node-a", sandboxv1.PhasePending, "")
	r := testReconciler(t, nil)
	cl := testClient(t, s)
	r.C, r.API = cl, cl
	key := types.NamespacedName{Namespace: s.Namespace, Name: s.Name}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := r.Wake(ctx, key)
		done <- err
	}()
	waitFor(t, "call waiting", func() bool { return r.changes.waiting(key) == 1 })
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("gave up with %v, want the caller's end", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the call waits on after its caller gave up")
	}
	if n := len(r.changes.m); n != 0 {
		t.Fatalf("%d subscriptions left by a call that gave up", n)
	}
}
