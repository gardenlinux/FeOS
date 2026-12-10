// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"testing"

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
