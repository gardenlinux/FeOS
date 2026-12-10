// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	sandboxv1 "github.com/gardenlinux/feos/kubernetes/api/v1alpha1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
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

// changeDuringLook is a cache whose first look at a sandbox returns what
// it held, while the sandbox changes before the look returns: change
// writes the change and has the informer tell of it.
type changeDuringLook struct {
	client.Client
	change func(was *sandboxv1.Sandbox)

	once  sync.Once
	mu    sync.Mutex
	looks []sandboxv1.SandboxPhase
}

func (c *changeDuringLook) Get(ctx context.Context, key client.ObjectKey, o client.Object, opts ...client.GetOption) error {
	if err := c.Client.Get(ctx, key, o, opts...); err != nil {
		return err
	}
	s := o.(*sandboxv1.Sandbox)
	c.mu.Lock()
	c.looks = append(c.looks, s.Status.Phase)
	c.mu.Unlock()
	c.once.Do(func() { c.change(s.DeepCopy()) })
	return nil
}

// A change between a call's look at its sandbox and its wait is not lost:
// the call subscribed before it looked, and goes on at once, not at its
// next tick.
func TestWakeHearsAChangeDuringItsLook(t *testing.T) {
	noTick(t)
	s := placedSandbox("box-1", "node-a", sandboxv1.PhasePending, "")
	r := testReconciler(t, nil)
	cl := testClient(t, s)
	c := &changeDuringLook{Client: cl, change: func(was *sandboxv1.Sandbox) {
		// The reconciler's write, and the informer's event of it.
		now := was.DeepCopy()
		now.Status.Phase = sandboxv1.PhaseRunning
		if err := cl.Status().Update(context.Background(), now); err != nil {
			t.Error(err)
		}
		r.changes.handler().OnUpdate(was, now)
	}}
	r.C, r.API = c, cl
	key := types.NamespacedName{Namespace: s.Namespace, Name: s.Name}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type woken struct {
		s   *sandboxv1.Sandbox
		err error
	}
	done := make(chan woken, 1)
	go func() {
		s, err := r.Wake(ctx, key)
		done <- woken{s, err}
	}()

	select {
	case w := <-done:
		if w.err != nil || w.s.Status.Phase != sandboxv1.PhaseRunning {
			t.Fatalf("woke with %v, %v; want the running sandbox", w.s, w.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the call still waits: it lost the change that came while it looked")
	}
	c.mu.Lock()
	looks := c.looks
	c.mu.Unlock()
	if len(looks) != 2 || looks[0] != sandboxv1.PhasePending || looks[1] != sandboxv1.PhaseRunning {
		t.Fatalf("the call looked at %v, want Pending, then Running", looks)
	}
	if n := len(r.changes.m); n != 0 {
		t.Fatalf("%d subscriptions left after the call", n)
	}
}
