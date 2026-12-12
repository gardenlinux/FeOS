// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"

	podv1 "github.com/gardenlinux/feos/go/gen/feos/pod/v1"
	sandboxv1 "github.com/gardenlinux/feos/kubernetes/api/v1alpha1"
	"github.com/gardenlinux/feos/kubernetes/internal/fleet"
)

// gateNode is a node that makes pods as podNode does. A method with a gate
// answers with the gate's next value, waiting for it (a CreatePod that is
// answered nil makes its pod); the pods in failed are FAILED at their
// start; a DeletePod deletes the pod, a SuspendPod and a HibernatePod
// answer nil.
type gateNode struct {
	podNode
	gmu    sync.Mutex
	gates  map[string]chan error
	calls  map[string]int
	failed map[string]bool
	// up: the pods it has made are RUNNING.
	up bool
}

func newGateNode(methods ...string) *gateNode {
	n := &gateNode{gates: map[string]chan error{}, calls: map[string]int{}, failed: map[string]bool{}}
	for _, m := range methods {
		n.gates[m] = make(chan error, 8)
	}
	return n
}

func (n *gateNode) Conn(context.Context, string) (grpc.ClientConnInterface, error) { return n, nil }
func (*gateNode) Connected(string) bool                                            { return true }

func (n *gateNode) Invoke(ctx context.Context, method string, args, reply any, opts ...grpc.CallOption) error {
	n.gmu.Lock()
	n.calls[method]++
	gate := n.gates[method]
	n.gmu.Unlock()
	if gate != nil {
		select {
		case err := <-gate:
			if err != nil {
				return err
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	switch method {
	case podv1.PodService_GetPod_FullMethodName:
		id := args.(*podv1.GetPodRequest).GetPodId()
		n.gmu.Lock()
		failed, up := n.failed[id], n.up
		n.gmu.Unlock()
		if err := n.podNode.Invoke(ctx, method, args, reply, opts...); err != nil || (!failed && !up) {
			return err
		}
		if up && !failed {
			reply.(*podv1.PodInfo).State = podv1.PodState_POD_STATE_RUNNING
			return nil
		}
		proto.Merge(reply.(*podv1.PodInfo), &podv1.PodInfo{State: podv1.PodState_POD_STATE_FAILED,
			Reason: "the microVM could not open its TAP device"})
		return nil
	case podv1.PodService_DeletePod_FullMethodName:
		n.mu.Lock()
		delete(n.pods, args.(*podv1.DeletePodRequest).GetPodId())
		n.mu.Unlock()
		return nil
	case podv1.PodService_SuspendPod_FullMethodName, podv1.PodService_HibernatePod_FullMethodName:
		return nil
	}
	return n.podNode.Invoke(ctx, method, args, reply, opts...)
}

func (n *gateNode) asked(method string) int {
	n.gmu.Lock()
	defer n.gmu.Unlock()
	return n.calls[method]
}

func (n *gateNode) answer(method string, err error) { n.gates[method] <- err }

func (n *gateNode) comeUp() {
	n.gmu.Lock()
	n.up = true
	n.gmu.Unlock()
}

func (n *gateNode) fail(podID string) {
	n.gmu.Lock()
	n.failed[podID] = true
	n.gmu.Unlock()
}

// workersOf is a reconciler with several workers on api and node.
func workersOf(t *testing.T, api client.Client, conns Conns) *Reconciler {
	t.Helper()
	r := testReconciler(t, testIssuer(t))
	r.Workers = 16
	r.events = make(chan event.GenericEvent, 64)
	r.C, r.API, r.Conns = api, api, conns
	r.Fleet = fleet.New(fleet.Config{}, api, api, nil)
	return r
}

func readyReason(t *testing.T, c client.Client, key client.ObjectKey) (sandboxv1.SandboxPhase, string) {
	t.Helper()
	var s sandboxv1.Sandbox
	if err := c.Get(context.Background(), key, &s); err != nil {
		t.Fatal(err)
	}
	if cond := meta.FindStatusCondition(s.Status.Conditions, "Ready"); cond != nil {
		return s.Status.Phase, cond.Reason
	}
	return s.Status.Phase, ""
}

// A create whose node does not answer holds no worker: the pass that
// asked for it ends at once, a pass of it meanwhile asks the node nothing
// more, another sandbox's create is asked meanwhile. The node's answer
// brings the sandbox back, and the pass that takes it goes on as the pass
// that waited would have.
func TestACreateThatWaitsForItsNodeHoldsNoWorker(t *testing.T) {
	reg := newRegistry(t)
	a, b := newSandbox("box-a", reg.image()), newSandbox("box-b", reg.image())
	api := testClient(t, nodeWith("node-a", 10<<30), a, b)
	node := newGateNode(podv1.PodService_CreatePod_FullMethodName)
	r := workersOf(t, api, node)
	ka, kb := client.ObjectKeyFromObject(a), client.ObjectKeyFromObject(b)

	if res := reconcileWithin(t, r, ka, 2*time.Second); res.RequeueAfter != callLook {
		t.Fatalf("the pass that asked for the create asks back in %v, want %v", res.RequeueAfter, callLook)
	}
	if res := reconcileWithin(t, r, ka, 2*time.Second); res.RequeueAfter != callLook {
		t.Fatalf("a pass while the create runs asks back in %v, want %v", res.RequeueAfter, callLook)
	}
	reconcileWithin(t, r, kb, 2*time.Second)
	deadline := time.Now().Add(2 * time.Second)
	for node.asked(podv1.PodService_CreatePod_FullMethodName) < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if n := node.asked(podv1.PodService_CreatePod_FullMethodName); n != 2 {
		t.Fatalf("the node was asked %d creates; want one of each sandbox", n)
	}
	if creates, _ := node.made(); creates != 0 {
		t.Fatalf("%d pods made before the node answered", creates)
	}

	node.answer(podv1.PodService_CreatePod_FullMethodName, nil)
	node.answer(podv1.PodService_CreatePod_FullMethodName, nil)
	awaitTrigger(t, r, "box-a")
	if res := reconcileWithin(t, r, ka, 2*time.Second); res.RequeueAfter != time.Second {
		t.Fatalf("the pass that took the create asks back in %v, want 1s", res.RequeueAfter)
	}
	if creates, _ := node.made(); creates != 2 {
		t.Fatalf("%d pods made; want both", creates)
	}
	// The next pass looks at the pod, which comes up; no create more.
	reconcileWithin(t, r, ka, 2*time.Second)
	if n := node.asked(podv1.PodService_CreatePod_FullMethodName); n != 2 {
		t.Fatalf("the node was asked %d creates; want two", n)
	}
	if _, reason := readyReason(t, api, ka); reason != "Starting" {
		t.Fatalf("Ready's reason %q, want Starting", reason)
	}
}

// A create that fails is taken by the next pass as the pass that waited
// would have: one the node refuses fails the sandbox, one it could not do
// is asked again.
func TestACreateThatFailsIsTakenByTheNextPass(t *testing.T) {
	reg := newRegistry(t)
	a, b := newSandbox("box-a", reg.image()), newSandbox("box-b", reg.image())
	api := testClient(t, nodeWith("node-a", 10<<30), a, b)
	node := newGateNode(podv1.PodService_CreatePod_FullMethodName)
	r := workersOf(t, api, node)
	ka, kb := client.ObjectKeyFromObject(a), client.ObjectKeyFromObject(b)

	node.answer(podv1.PodService_CreatePod_FullMethodName, status.Error(codes.Unavailable, "busy"))
	reconcileWithin(t, r, ka, 2*time.Second)
	awaitTrigger(t, r, "box-a")
	if res := reconcileWithin(t, r, ka, 2*time.Second); res.RequeueAfter != 5*time.Second {
		t.Fatalf("after a failed create back in %v, want 5s", res.RequeueAfter)
	}
	if _, reason := readyReason(t, api, ka); reason != "CreateFailed" {
		t.Fatalf("Ready's reason %q, want CreateFailed", reason)
	}
	node.answer(podv1.PodService_CreatePod_FullMethodName, nil)
	reconcileWithin(t, r, ka, 2*time.Second)
	awaitTrigger(t, r, "box-a")
	reconcileWithin(t, r, ka, 2*time.Second)
	if creates, _ := node.made(); creates != 1 {
		t.Fatalf("%d pods made; want the second create's", creates)
	}

	node.answer(podv1.PodService_CreatePod_FullMethodName, status.Error(codes.InvalidArgument, "no such image"))
	reconcileWithin(t, r, kb, 2*time.Second)
	awaitTrigger(t, r, "box-b")
	reconcileWithin(t, r, kb, 2*time.Second)
	if phase, reason := readyReason(t, api, kb); phase != sandboxv1.PhaseFailed || reason != "Refused" {
		t.Fatalf("after a refused create: %s, %q; want Failed, Refused", phase, reason)
	}
}

// A pause whose node does not answer holds no worker either, and a call
// meanwhile waits for it rather than reach a pod being suspended; the
// pause's end brings the sandbox back, and it is Paused.
func TestAPauseThatWaitsForItsNodeHoldsNoWorker(t *testing.T) {
	s := placedSandbox("box-1", "node-a", sandboxv1.PhaseRunning, "")
	s.Spec.Idle = &sandboxv1.Idle{PauseAfter: &metav1.Duration{Duration: time.Second}}
	s.Status.Resolved.Idle = s.Spec.Idle.DeepCopy()
	s.Status.LastActiveTime = &metav1.Time{Time: time.Now().Add(-time.Minute)}
	api := testClient(t, readyNode("node-a"), s)
	node := newGateNode(podv1.PodService_SuspendPod_FullMethodName)
	node.pods = map[string]*podv1.PodSpec{s.Status.PodID: {}}
	r := workersOf(t, api, node)
	key := client.ObjectKeyFromObject(s)

	if res := reconcileWithin(t, r, key, 2*time.Second); res.RequeueAfter != callLook {
		t.Fatalf("the pass that asked for the pause asks back in %v, want %v", res.RequeueAfter, callLook)
	}
	reconcileWithin(t, r, key, 2*time.Second)
	if _, done, err := r.wakeStep(context.Background(), key); done || err != nil {
		t.Fatalf("a call during the pause: done %v, %v; want it to wait", done, err)
	}
	node.answer(podv1.PodService_SuspendPod_FullMethodName, nil)
	awaitTrigger(t, r, "box-1")
	reconcileWithin(t, r, key, 2*time.Second)
	if phase, _ := readyReason(t, api, key); phase != sandboxv1.PhasePaused {
		t.Fatalf("phase %s after the pause, want Paused", phase)
	}
	if n := node.asked(podv1.PodService_SuspendPod_FullMethodName); n != 1 {
		t.Fatalf("the node was asked %d pauses; want one", n)
	}
}

// The start of a hibernation runs beside the workers too.
func TestAHibernationThatWaitsForItsNodeHoldsNoWorker(t *testing.T) {
	s := placedSandbox("box-1", "node-a", sandboxv1.PhasePaused, "")
	s.Spec.Idle = &sandboxv1.Idle{HibernateAfter: &metav1.Duration{Duration: time.Second}}
	s.Status.Resolved.Idle = s.Spec.Idle.DeepCopy()
	s.Status.LastActiveTime = &metav1.Time{Time: time.Now().Add(-time.Minute)}
	api := testClient(t, readyNode("node-a"), s)
	node := &suspendedNode{gateNode: newGateNode(podv1.PodService_HibernatePod_FullMethodName), pod: s.Status.PodID}
	r := workersOf(t, api, node)
	key := client.ObjectKeyFromObject(s)

	if res := reconcileWithin(t, r, key, 2*time.Second); res.RequeueAfter != 2*time.Second {
		t.Fatalf("the pass that asked for the hibernation asks back in %v, want 2s", res.RequeueAfter)
	}
	reconcileWithin(t, r, key, 2*time.Second)
	for deadline := time.Now().Add(2 * time.Second); node.asked(podv1.PodService_HibernatePod_FullMethodName) == 0 && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
	}
	if n := node.asked(podv1.PodService_HibernatePod_FullMethodName); n != 1 {
		t.Fatalf("the node was asked %d hibernations; want one while it runs", n)
	}
	node.answer(podv1.PodService_HibernatePod_FullMethodName, nil)
	awaitTrigger(t, r, "box-1")
	reconcileWithin(t, r, key, 2*time.Second)
	a := r.act(key)
	r.mu.Lock()
	hibernating, since := a.hibernating, a.hibernateSince
	r.mu.Unlock()
	if !hibernating || since.IsZero() {
		t.Fatalf("after the hibernation's start: hibernating %v since %v", hibernating, since)
	}
}

// suspendedNode is a gateNode whose one pod is suspended.
type suspendedNode struct {
	*gateNode
	pod string
}

func (n *suspendedNode) Conn(context.Context, string) (grpc.ClientConnInterface, error) {
	return n, nil
}
func (n *suspendedNode) Invoke(ctx context.Context, method string, args, reply any, opts ...grpc.CallOption) error {
	if method == podv1.PodService_GetPod_FullMethodName && args.(*podv1.GetPodRequest).GetPodId() == n.pod {
		proto.Merge(reply.(*podv1.PodInfo), &podv1.PodInfo{PodId: n.pod, State: podv1.PodState_POD_STATE_SUSPENDED})
		return nil
	}
	return n.gateNode.Invoke(ctx, method, args, reply, opts...)
}

// A sandbox deleted while its pod's create runs is deleted from its node
// after the create, not before: a create that ended after the deletion
// would leave the pod there.
func TestADeletionWaitsForTheCreateThatRuns(t *testing.T) {
	reg := newRegistry(t)
	s := newSandbox("box-1", reg.image())
	api := testClient(t, nodeWith("node-a", 10<<30), readyNode("node-x"), s)
	node := newGateNode(podv1.PodService_CreatePod_FullMethodName)
	r := workersOf(t, api, node)
	key := client.ObjectKeyFromObject(s)

	reconcileWithin(t, r, key, 2*time.Second)
	if err := api.Delete(context.Background(), sandboxNow(t, api, key)); err != nil {
		t.Fatal(err)
	}
	if res := reconcileWithin(t, r, key, 2*time.Second); res.RequeueAfter != callLook {
		t.Fatalf("the finalize during the create asks back in %v, want %v", res.RequeueAfter, callLook)
	}
	if n := node.asked(podv1.PodService_DeletePod_FullMethodName); n != 0 {
		t.Fatalf("the node was asked %d deletes during the create; want none", n)
	}
	node.answer(podv1.PodService_CreatePod_FullMethodName, nil)
	awaitTrigger(t, r, "box-1")
	reconcileWithin(t, r, key, 2*time.Second)
	awaitTrigger(t, r, "box-1") // the deletion's end
	reconcileWithin(t, r, key, 2*time.Second)
	if _, pods := node.made(); len(pods) != 0 {
		t.Fatalf("pods %v left on the node", pods)
	}
	if hasFinalizer(t, api, key) {
		t.Fatal("the finalizer stayed")
	}
}
