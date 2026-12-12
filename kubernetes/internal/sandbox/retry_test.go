// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	podv1 "github.com/gardenlinux/feos/go/gen/feos/pod/v1"
	sandboxv1 "github.com/gardenlinux/feos/kubernetes/api/v1alpha1"
)

func sandboxNow(t *testing.T, c client.Client, key client.ObjectKey) *sandboxv1.Sandbox {
	t.Helper()
	var s sandboxv1.Sandbox
	if err := c.Get(context.Background(), key, &s); err != nil {
		t.Fatal(err)
	}
	return &s
}

// retryEvents are the StartRetried events of the sandbox, written beside
// the pass.
func retryEvents(t *testing.T, c client.Client, want int) []corev1.Event {
	t.Helper()
	var got []corev1.Event
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		var l corev1.EventList
		if err := c.List(context.Background(), &l); err != nil {
			t.Fatal(err)
		}
		got = got[:0]
		for _, e := range l.Items {
			if e.Reason == ReasonStartRetried {
				got = append(got, e)
			}
		}
		if len(got) >= want {
			break
		}
	}
	return got
}

// due lets the backoff before the next attempt pass.
func due(r *Reconciler, key client.ObjectKey) {
	a := r.act(key)
	r.mu.Lock()
	a.retryAt = time.Time{}
	r.mu.Unlock()
}

// A sandbox whose pod fails at its start before it ever ran gets a new pod:
// the failed one is deleted, a new pod ID created after a backoff, with an
// event per attempt; after the third attempt it fails.
func TestAStartThatFailsIsTriedAgain(t *testing.T) {
	reg := newRegistry(t)
	s := newSandbox("box-1", reg.image())
	api := &writes{Client: testClient(t, nodeWith("node-a", 10<<30), readyNode("node-x"), s)}
	node := newGateNode()
	r := workersOf(t, api, node)
	r.Workers = 1 // every node call in the pass
	r.Events = record.NewFakeRecorder(16)
	key := client.ObjectKeyFromObject(s)

	reconcileWithin(t, r, key, 2*time.Second)
	first := sandboxNow(t, api, key).Status.PodID
	node.fail(first)
	res := reconcileWithin(t, r, key, 2*time.Second)
	now := sandboxNow(t, api, key)
	if now.Status.Phase != sandboxv1.PhasePending || now.Status.PodID == first || now.Status.StartRetries != 1 || res.RequeueAfter != startBackoff {
		t.Fatalf("after the first failure: %s, pod %s (was %s), retries %d, back in %v; want Pending, a new pod, 1, %v",
			now.Status.Phase, now.Status.PodID, first, now.Status.StartRetries, res.RequeueAfter, startBackoff)
	}
	if _, pods := node.made(); len(pods) != 0 {
		t.Fatalf("pods %v on the node; want the failed one deleted", pods)
	}
	if ev := retryEvents(t, api, 1); len(ev) != 1 || ev[0].Type != corev1.EventTypeWarning || !strings.Contains(ev[0].Message, "attempt 2 of 3") ||
		!strings.Contains(ev[0].Message, "TAP device") {
		t.Fatalf("events %+v; want one warning of attempt 2 of 3 with the reason", ev)
	}
	// Not before the backoff.
	if res := reconcileWithin(t, r, key, 2*time.Second); res.RequeueAfter <= 0 {
		t.Fatalf("a pass within the backoff asks back in %v", res.RequeueAfter)
	}
	if creates, _ := node.made(); creates != 1 {
		t.Fatalf("%d creates within the backoff; want the first alone", creates)
	}
	due(r, key)
	reconcileWithin(t, r, key, 2*time.Second)
	second := sandboxNow(t, api, key).Status.PodID
	if creates, pods := node.made(); creates != 2 || len(pods) != 1 || pods[0] != second {
		t.Fatalf("after the backoff: %d creates, pods %v; want the new pod %s", creates, pods, second)
	}

	node.fail(second)
	if res := reconcileWithin(t, r, key, 2*time.Second); res.RequeueAfter != 2*startBackoff {
		t.Fatalf("the second retry's backoff %v, want %v", res.RequeueAfter, 2*startBackoff)
	}
	due(r, key)
	reconcileWithin(t, r, key, 2*time.Second)
	third := sandboxNow(t, api, key).Status.PodID
	node.fail(third)
	reconcileWithin(t, r, key, 2*time.Second)
	now = sandboxNow(t, api, key)
	if now.Status.Phase != sandboxv1.PhaseFailed || now.Status.StartRetries != maxStartRetries || now.Status.PodID != third {
		t.Fatalf("after the third failure: %s, retries %d, pod %s; want Failed, %d, %s", now.Status.Phase, now.Status.StartRetries,
			now.Status.PodID, maxStartRetries, third)
	}
	if ev := retryEvents(t, api, 2); len(ev) != 2 {
		t.Fatalf("%d StartRetried events; want one per new attempt, 2", len(ev))
	}
}

// A sandbox that has run, here one restored from its checkpoint, fails as
// before when its pod fails.
func TestAFailureAfterTheSandboxRanIsNotRetried(t *testing.T) {
	s := placedSandbox("box-1", "node-a", sandboxv1.PhasePending, "")
	s.Status.Checkpoint = &sandboxv1.Checkpoint{HeadKey: "snapshots/x/1/head.json"}
	api := testClient(t, readyNode("node-a"), s)
	node := newGateNode()
	node.pods = map[string]*podv1.PodSpec{s.Status.PodID: {}}
	node.fail(s.Status.PodID)
	r := workersOf(t, api, node)
	key := client.ObjectKeyFromObject(s)

	reconcileWithin(t, r, key, 2*time.Second)
	if now := sandboxNow(t, api, key); now.Status.Phase != sandboxv1.PhaseFailed || now.Status.StartRetries != 0 {
		t.Fatalf("%s, retries %d; want Failed, 0", now.Status.Phase, now.Status.StartRetries)
	}
	if n := node.asked(podv1.PodService_DeletePod_FullMethodName); n != 0 {
		t.Fatalf("the node was asked %d deletes; want none", n)
	}
}

// With several workers the failed pod's deletion runs beside them, and no
// pass creates the failed pod's ID again meanwhile.
func TestARetriedStartWithSeveralWorkers(t *testing.T) {
	reg := newRegistry(t)
	s := newSandbox("box-1", reg.image())
	api := testClient(t, nodeWith("node-a", 10<<30), readyNode("node-x"), s)
	node := newGateNode(podv1.PodService_DeletePod_FullMethodName)
	r := workersOf(t, api, node)
	key := client.ObjectKeyFromObject(s)

	reconcileWithin(t, r, key, 2*time.Second)
	awaitTrigger(t, r, "box-1")
	reconcileWithin(t, r, key, 2*time.Second) // takes the create
	first := sandboxNow(t, api, key).Status.PodID
	node.fail(first)
	if res := reconcileWithin(t, r, key, 2*time.Second); res.RequeueAfter != deleteLook {
		t.Fatalf("the pass that asked for the failed pod's deletion asks back in %v, want %v", res.RequeueAfter, deleteLook)
	}
	// The node no longer has the pod, its answer not yet taken: no pass
	// creates the failed pod again.
	node.mu.Lock()
	delete(node.pods, first)
	node.mu.Unlock()
	reconcileWithin(t, r, key, 2*time.Second)
	if creates, _ := node.made(); creates != 1 {
		t.Fatalf("%d creates while the failed pod's deletion runs; want the first alone", creates)
	}
	node.answer(podv1.PodService_DeletePod_FullMethodName, nil)
	awaitTrigger(t, r, "box-1")
	reconcileWithin(t, r, key, 2*time.Second)
	if now := sandboxNow(t, api, key); now.Status.PodID == first || now.Status.StartRetries != 1 {
		t.Fatalf("after the deletion: pod %s (was %s), retries %d; want a new pod, 1", now.Status.PodID, first, now.Status.StartRetries)
	}
}
