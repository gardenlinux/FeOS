// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"

	podv1 "github.com/gardenlinux/feos/go/gen/feos/pod/v1"
	sandboxv1 "github.com/gardenlinux/feos/kubernetes/api/v1alpha1"
	"github.com/gardenlinux/feos/kubernetes/internal/fleet"
)

// slowStatus is the API, whose status writes take a while: long enough
// for every placement of a test to count before any of them books.
type slowStatus struct {
	client.Client
	delay time.Duration
}

func (s slowStatus) Status() client.SubResourceWriter {
	return slowStatusWriter{s.Client.Status(), s.delay}
}

type slowStatusWriter struct {
	client.SubResourceWriter
	delay time.Duration
}

func (w slowStatusWriter) Update(ctx context.Context, o client.Object, opts ...client.SubResourceUpdateOption) error {
	time.Sleep(w.delay)
	return w.SubResourceWriter.Update(ctx, o, opts...)
}

// Sandboxes reconciled at once, each in a worker of its own, are placed
// one at a time: two nodes with room for one sandbox each take one each,
// and the others wait for room, although every placement counted before
// any booking was written.
func TestPlacementsAtOnceBookNoRoomTwice(t *testing.T) {
	ctx := context.Background()
	reg := newRegistry(t)
	objs := []client.Object{nodeWith("node-a", 4<<30), nodeWith("node-b", 4<<30)} // 60 %: room for one of 2Gi each
	var keys []client.ObjectKey
	for i := range 6 {
		s := newSandbox(fmt.Sprintf("box-%d", i), reg.image())
		objs = append(objs, s)
		keys = append(keys, client.ObjectKeyFromObject(s))
	}
	api := slowStatus{Client: testClient(t, objs...), delay: 20 * time.Millisecond}
	r := testReconciler(t, testIssuer(t))
	r.Workers = len(keys)
	r.C, r.API, r.Conns = api, api, &podNode{}
	r.Fleet = fleet.New(fleet.Config{}, api, api, nil)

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

	booked := map[string]int{}
	waiting := 0
	for _, k := range keys {
		var s sandboxv1.Sandbox
		if err := api.Get(ctx, k, &s); err != nil {
			t.Fatal(err)
		}
		if s.Status.Node != "" {
			booked[s.Status.Node]++
			continue
		}
		if c := meta.FindStatusCondition(s.Status.Conditions, "Ready"); c != nil && c.Reason == "NoCapacity" {
			waiting++
		}
	}
	if booked["node-a"] != 1 || booked["node-b"] != 1 || waiting != len(keys)-2 {
		t.Fatalf("booked %v, %d waiting for room; want one on each node and %d waiting", booked, waiting, len(keys)-2)
	}
}

// deleteNode is a node that makes pods as podNode does, and answers each
// DeletePod with the next of answers, waiting for it.
type deleteNode struct {
	podNode
	answers chan error
	dmu     sync.Mutex
	deletes int
}

func newDeleteNode() *deleteNode { return &deleteNode{answers: make(chan error, 4)} }

func (n *deleteNode) Conn(context.Context, string) (grpc.ClientConnInterface, error) { return n, nil }
func (*deleteNode) Connected(string) bool                                            { return true }
func (n *deleteNode) Invoke(ctx context.Context, method string, args, reply any, opts ...grpc.CallOption) error {
	if method != podv1.PodService_DeletePod_FullMethodName {
		return n.podNode.Invoke(ctx, method, args, reply, opts...)
	}
	n.dmu.Lock()
	n.deletes++
	n.dmu.Unlock()
	select {
	case err := <-n.answers:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (n *deleteNode) asked() int {
	n.dmu.Lock()
	defer n.dmu.Unlock()
	return n.deletes
}

// deletedSandbox is a running sandbox on node-a that was deleted: it has
// its finalizer and a deletion time.
func deletedSandbox(name string) *sandboxv1.Sandbox {
	s := placedSandbox(name, "node-a", sandboxv1.PhaseRunning, "")
	s.Finalizers = []string{Finalizer}
	now := metav1.Now()
	s.DeletionTimestamp = &now
	return s
}

func readyNode(name string) *sandboxv1.SandboxNode {
	n := nodeWith(name, 10<<30)
	n.Status.Ready = true
	return n
}

// reconcileWithin is a pass that must end within d.
func reconcileWithin(t *testing.T, r *Reconciler, key client.ObjectKey, d time.Duration) ctrl.Result {
	t.Helper()
	type out struct {
		res ctrl.Result
		err error
	}
	done := make(chan out, 1)
	go func() {
		res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
		done <- out{res, err}
	}()
	select {
	case o := <-done:
		if o.err != nil {
			t.Fatalf("pass of %s: %v", key.Name, o.err)
		}
		return o.res
	case <-time.After(d):
		t.Fatalf("the pass of %s did not end within %v", key.Name, d)
	}
	return ctrl.Result{}
}

// awaitTrigger waits for the event that brings the sandbox back.
func awaitTrigger(t *testing.T, r *Reconciler, name string) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev := <-r.events:
			if ev.Object.GetName() == name {
				return
			}
		case <-deadline:
			t.Fatalf("%s was not brought back", name)
		}
	}
}

func hasFinalizer(t *testing.T, c client.Client, key client.ObjectKey) bool {
	t.Helper()
	var s sandboxv1.Sandbox
	err := c.Get(context.Background(), key, &s)
	if apierrors.IsNotFound(err) {
		return false
	}
	if err != nil {
		t.Fatal(err)
	}
	return len(s.Finalizers) > 0
}

// A deletion whose node does not answer holds no worker: its pass ends at
// once, a pass of it again asks the node nothing more, another sandbox
// is made meanwhile, and the sandbox keeps its finalizer until the node
// confirmed the deletion. The node's answer brings it back, and it goes.
func TestADeletionThatWaitsForItsNodeHoldsNoOtherSandbox(t *testing.T) {
	reg := newRegistry(t)
	old := deletedSandbox("old")
	fresh := newSandbox("new", reg.image())
	api := testClient(t, readyNode("node-a"), old, fresh)
	node := newDeleteNode()
	r := testReconciler(t, testIssuer(t))
	r.Workers = 16
	r.events = make(chan event.GenericEvent, 16)
	r.C, r.API, r.Conns = api, api, node
	r.Fleet = fleet.New(fleet.Config{}, api, api, nil)
	oldKey, newKey := client.ObjectKeyFromObject(old), client.ObjectKeyFromObject(fresh)

	if res := reconcileWithin(t, r, oldKey, 2*time.Second); res.RequeueAfter != deleteLook {
		t.Fatalf("the pass that asked for the deletion asks back in %v, want %v", res.RequeueAfter, deleteLook)
	}
	reconcileWithin(t, r, oldKey, 2*time.Second)
	if !hasFinalizer(t, api, oldKey) {
		t.Fatal("the finalizer went before the node answered")
	}
	reconcileWithin(t, r, newKey, 2*time.Second)
	awaitTrigger(t, r, "new") // its create, beside the workers, ended
	if creates, _ := node.made(); creates != 1 {
		t.Fatalf("%d pods made while the deletion waited; want the new sandbox's", creates)
	}
	if n := node.asked(); n != 1 {
		t.Fatalf("the node was asked %d times to delete the pod; want once while the deletion runs", n)
	}

	node.answers <- nil
	awaitTrigger(t, r, "old")
	reconcileWithin(t, r, oldKey, 2*time.Second)
	if hasFinalizer(t, api, oldKey) {
		t.Fatal("the finalizer stayed after the node confirmed the deletion")
	}
	if n := node.asked(); n != 1 {
		t.Fatalf("the node was asked %d times to delete the pod; want once", n)
	}
}

// A deletion that fails on a node that is there is asked again, and the
// sandbox keeps its finalizer until the node confirms; a pod the node no
// longer has counts as deleted.
func TestADeletionThatFailsIsAskedAgain(t *testing.T) {
	old := deletedSandbox("old")
	api := testClient(t, readyNode("node-a"), old)
	node := newDeleteNode()
	r := testReconciler(t, nil)
	r.Workers = 4
	r.events = make(chan event.GenericEvent, 16)
	r.C, r.API, r.Conns = api, api, node
	r.Fleet = fleet.New(fleet.Config{}, api, api, nil)
	key := client.ObjectKeyFromObject(old)

	node.answers <- status.Error(codes.Unavailable, "busy")
	reconcileWithin(t, r, key, 2*time.Second)
	awaitTrigger(t, r, "old")
	if res := reconcileWithin(t, r, key, 2*time.Second); res.RequeueAfter != 5*time.Second || !hasFinalizer(t, api, key) {
		t.Fatalf("after a failed deletion: back in %v, finalizer %v; want 5s and the finalizer", res.RequeueAfter, hasFinalizer(t, api, key))
	}
	node.answers <- status.Error(codes.NotFound, "no such pod")
	reconcileWithin(t, r, key, 2*time.Second)
	awaitTrigger(t, r, "old")
	reconcileWithin(t, r, key, 2*time.Second)
	if hasFinalizer(t, api, key) {
		t.Fatal("the finalizer stayed after the node said it has no such pod")
	}
	if n := node.asked(); n != 2 {
		t.Fatalf("the node was asked %d times; want twice", n)
	}
}

// With one worker a pass waits for the node's answer, as the controller
// did before it had several: the sandbox goes in the one pass.
func TestOneWorkerWaitsForTheDeletion(t *testing.T) {
	old := deletedSandbox("old")
	api := testClient(t, readyNode("node-a"), old)
	node := newDeleteNode()
	r := testReconciler(t, nil)
	r.Workers = 1
	r.C, r.API, r.Conns = api, api, node
	r.Fleet = fleet.New(fleet.Config{}, api, api, nil)
	key := client.ObjectKeyFromObject(old)

	go func() {
		time.Sleep(100 * time.Millisecond)
		node.answers <- nil
	}()
	begin := time.Now()
	reconcileWithin(t, r, key, 5*time.Second)
	if waited := time.Since(begin); waited < 100*time.Millisecond {
		t.Fatalf("the pass ended after %v, before the node answered", waited)
	}
	if hasFinalizer(t, api, key) {
		t.Fatal("the finalizer stayed after the one pass")
	}
}

// A hibernated sandbox whose expiry deletes its record from its node is
// not restored by a call meanwhile: the call waits, and finds it expired.
func TestAnExpiryUnderWayIsNotRestored(t *testing.T) {
	s := placedSandbox("box-1", "node-a", sandboxv1.PhaseHibernated, "")
	s.Status.ExpiresAt = &metav1.Time{Time: time.Now().Add(-time.Minute)}
	api := testClient(t, readyNode("node-a"), s)
	node := newDeleteNode()
	r := testReconciler(t, nil)
	r.Workers = 4
	r.events = make(chan event.GenericEvent, 16)
	r.C, r.API, r.Conns = api, api, node
	r.Fleet = fleet.New(fleet.Config{}, api, api, nil)
	key := client.ObjectKeyFromObject(s)

	reconcileWithin(t, r, key, 2*time.Second)
	if _, done, err := r.wakeStep(context.Background(), key); done || err != nil {
		t.Fatalf("a call during the expiry: done %v, %v; want it to wait", done, err)
	}
	var now sandboxv1.Sandbox
	if err := api.Get(context.Background(), key, &now); err != nil {
		t.Fatal(err)
	}
	if now.Status.Phase != sandboxv1.PhaseHibernated {
		t.Fatalf("phase %s during the expiry; want Hibernated", now.Status.Phase)
	}
	// The call brought the sandbox back too; that is not the deletion's end.
	for len(r.events) > 0 {
		<-r.events
	}
	node.answers <- nil
	for {
		select {
		case ev := <-r.events:
			if ev.Object.GetName() != "box-1" {
				continue
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the expiry's deletion did not bring the sandbox back")
		}
		break
	}
	reconcileWithin(t, r, key, 2*time.Second)
	if _, _, err := r.wakeStep(context.Background(), key); !errors.Is(err, ErrGone) {
		t.Fatalf("a call after the expiry: %v; want ErrGone", err)
	}
}
