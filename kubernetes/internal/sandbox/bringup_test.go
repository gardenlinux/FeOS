// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	podv1 "github.com/gardenlinux/feos/go/gen/feos/pod/v1"
	sandboxv1 "github.com/gardenlinux/feos/kubernetes/api/v1alpha1"
	"github.com/gardenlinux/feos/kubernetes/internal/fleet"
	"github.com/gardenlinux/feos/kubernetes/internal/metrics"
)

// podNode is a node that makes the pods it is asked to, and keeps them
// pending.
type podNode struct {
	mu      sync.Mutex
	pods    map[string]*podv1.PodSpec
	creates int
}

func (n *podNode) Conn(context.Context, string) (grpc.ClientConnInterface, error) { return n, nil }
func (*podNode) Connected(string) bool                                            { return true }
func (n *podNode) Invoke(_ context.Context, method string, args, reply any, _ ...grpc.CallOption) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	switch method {
	case podv1.PodService_GetPod_FullMethodName:
		spec, ok := n.pods[args.(*podv1.GetPodRequest).GetPodId()]
		if !ok {
			return status.Error(codes.NotFound, "no such pod")
		}
		proto.Merge(reply.(*podv1.PodInfo), &podv1.PodInfo{Spec: spec, State: podv1.PodState_POD_STATE_PENDING, Reason: "booting"})
		return nil
	case podv1.PodService_CreatePod_FullMethodName:
		req := args.(*podv1.CreatePodRequest)
		if n.pods == nil {
			n.pods = map[string]*podv1.PodSpec{}
		}
		n.pods[req.GetPodId()] = req.GetSpec()
		n.creates++
		return nil
	}
	return status.Error(codes.Unimplemented, method)
}
func (*podNode) NewStream(context.Context, *grpc.StreamDesc, string, ...grpc.CallOption) (grpc.ClientStream, error) {
	return nil, status.Error(codes.Unimplemented, "no streams")
}

func (n *podNode) made() (int, []string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	var ids []string
	for id := range n.pods {
		ids = append(ids, id)
	}
	return n.creates, ids
}

// writes is the API, which counts the writes of objects and of their
// statuses. meanwhile, if set, writes before the next status write, as
// another writer would.
type writes struct {
	client.Client
	mu             sync.Mutex
	object, status int
	meanwhile      func(o client.Object)
}

func (w *writes) Update(ctx context.Context, o client.Object, opts ...client.UpdateOption) error {
	w.mu.Lock()
	w.object++
	w.mu.Unlock()
	return w.Client.Update(ctx, o, opts...)
}

func (w *writes) Status() client.SubResourceWriter { return statusWrites{w.Client.Status(), w} }

func (w *writes) counts() (object, status int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.object, w.status
}

type statusWrites struct {
	client.SubResourceWriter
	w *writes
}

func (s statusWrites) Update(ctx context.Context, o client.Object, opts ...client.SubResourceUpdateOption) error {
	s.w.mu.Lock()
	s.w.status++
	meanwhile := s.w.meanwhile
	s.w.meanwhile = nil
	s.w.mu.Unlock()
	if meanwhile != nil {
		meanwhile(o)
	}
	return s.SubResourceWriter.Update(ctx, o, opts...)
}

// cached is a client as the manager's: it reads from a cache, here one
// that has not caught up with the API, and writes to the API.
type cached struct {
	client.Client
	cache client.Reader
}

func (c cached) Get(ctx context.Context, key client.ObjectKey, o client.Object, opts ...client.GetOption) error {
	return c.cache.Get(ctx, key, o, opts...)
}

func (c cached) List(ctx context.Context, l client.ObjectList, opts ...client.ListOption) error {
	return c.cache.List(ctx, l, opts...)
}

func nodeWith(name string, memory uint64) *sandboxv1.SandboxNode {
	return &sandboxv1.SandboxNode{ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: sandboxv1.SandboxNodeStatus{MemoryBytes: memory}}
}

func newSandbox(name, image string) *sandboxv1.Sandbox {
	return &sandboxv1.Sandbox{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: name, UID: types.UID("uid-" + name)},
		Spec: sandboxv1.SandboxSpec{Image: image}}
}

// A new sandbox reaches its node in one pass, with two writes: its
// finalizer, and its status, resolved and placed. The pass that the
// finalizer's event brings after it, on a cache that holds no more than
// the finalizer, neither resolves it again nor makes a second pod.
func TestANewSandboxReachesItsNodeInOnePass(t *testing.T) {
	ctx := context.Background()
	reg := newRegistry(t)
	s := newSandbox("box-1", reg.image())
	api := &writes{Client: testClient(t, nodeWith("node-a", 10<<30), s)}
	node := &podNode{}
	r := testReconciler(t, testIssuer(t))
	r.C, r.API, r.Conns = api, api, node
	r.Fleet = fleet.New(fleet.Config{}, api, api, nil)
	key := client.ObjectKeyFromObject(s)

	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	if err != nil {
		t.Fatal(err)
	}
	var now sandboxv1.Sandbox
	if err := api.Get(ctx, key, &now); err != nil {
		t.Fatal(err)
	}
	creates, pods := node.made()
	if creates != 1 || len(pods) != 1 || pods[0] != now.Status.PodID {
		t.Fatalf("the first pass made %d pods %v; want the sandbox's pod %s", creates, pods, now.Status.PodID)
	}
	if now.Status.Node != "node-a" || now.Status.Phase != sandboxv1.PhasePending || now.Status.Resolved == nil {
		t.Fatalf("after the first pass: node %q, phase %s, resolved %v", now.Status.Node, now.Status.Phase, now.Status.Resolved != nil)
	}
	if o, st := api.counts(); o != 1 || st != 1 {
		t.Fatalf("the first pass wrote the object %d times and its status %d times; want the finalizer and one status, resolved and placed", o, st)
	}
	if res.RequeueAfter != time.Second {
		t.Fatalf("the pass that made the pod asks back in %v", res.RequeueAfter)
	}

	// The finalizer's event, on a cache that does not hold the status yet.
	stale := now.DeepCopy()
	stale.Status = sandboxv1.SandboxStatus{}
	r.C = cached{Client: api, cache: testClient(t, nodeWith("node-a", 10<<30), stale)}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatal(err)
	}
	if got := reg.counts(); got["manifest"] != 1 {
		t.Fatalf("the registry was asked %v; want the manifest once", got)
	}
	var after sandboxv1.Sandbox
	if err := api.Get(ctx, key, &after); err != nil {
		t.Fatal(err)
	}
	if after.Status.PodID != now.Status.PodID || after.Status.Node != "node-a" {
		t.Fatalf("the pass on a stale cache made pod %s on %q of pod %s on node-a", after.Status.PodID, after.Status.Node, now.Status.PodID)
	}
	if creates, _ := node.made(); creates != 1 {
		t.Fatalf("%d creates after the pass on a stale cache; want the first alone", creates)
	}
	if c := meta.FindStatusCondition(after.Status.Conditions, "Ready"); c == nil || c.Reason != "Starting" {
		t.Fatalf("Ready: %+v; want Starting, as the node has the pod", c)
	}
}

// A new sandbox that no node has room for is resolved and waits, saying
// why, in the same write; it is placed and made once a node has room,
// without asking its registry again.
func TestANewSandboxWithoutRoomWaitsResolved(t *testing.T) {
	ctx := context.Background()
	reg := newRegistry(t)
	s := newSandbox("box-1", reg.image())
	// 60 % of 1Gi is less than the 2Gi it is given.
	api := &writes{Client: testClient(t, nodeWith("node-a", 1<<30), s)}
	node := &podNode{}
	r := testReconciler(t, testIssuer(t))
	r.C, r.API, r.Conns = api, api, node
	r.Fleet = fleet.New(fleet.Config{}, api, api, nil)
	key := client.ObjectKeyFromObject(s)

	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	if err != nil {
		t.Fatal(err)
	}
	var now sandboxv1.Sandbox
	if err := api.Get(ctx, key, &now); err != nil {
		t.Fatal(err)
	}
	c := meta.FindStatusCondition(now.Status.Conditions, "Ready")
	if now.Status.Resolved == nil || now.Status.Node != "" || now.Status.Phase != sandboxv1.PhasePending || c == nil || c.Reason != "NoCapacity" {
		t.Fatalf("without room: resolved %v, node %q, phase %s, Ready %+v", now.Status.Resolved != nil, now.Status.Node, now.Status.Phase, c)
	}
	if o, st := api.counts(); o != 1 || st != 1 {
		t.Fatalf("wrote the object %d times and its status %d times; want the finalizer and one status", o, st)
	}
	if creates, _ := node.made(); creates != 0 || res.RequeueAfter != resync {
		t.Fatalf("without room: %d creates, back in %v", creates, res.RequeueAfter)
	}

	var n sandboxv1.SandboxNode
	if err := api.Get(ctx, client.ObjectKey{Name: "node-a"}, &n); err != nil {
		t.Fatal(err)
	}
	n.Status.MemoryBytes = 10 << 30
	if err := api.Client.Update(ctx, &n); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatal(err)
	}
	if err := api.Get(ctx, key, &now); err != nil {
		t.Fatal(err)
	}
	if creates, pods := node.made(); creates != 1 || pods[0] != now.Status.PodID || now.Status.Node != "node-a" {
		t.Fatalf("with room: %d creates %v, node %q", creates, pods, now.Status.Node)
	}
	if got := reg.counts(); got["manifest"] != 1 {
		t.Fatalf("the registry was asked %v; want the manifest once", got)
	}
}

// A resolve whose write meets another writer's makes no pod: the pass
// ends on the conflict, which it counts and asks back for without an
// error, and the next one resolves the sandbox as the API has it, with
// one pod.
func TestAResolveThatConflictsMakesNoPod(t *testing.T) {
	ctx := context.Background()
	reg := newRegistry(t)
	s := newSandbox("box-1", reg.image())
	api := &writes{Client: testClient(t, nodeWith("node-a", 10<<30), s)}
	node := &podNode{}
	r := testReconciler(t, testIssuer(t))
	r.C, r.API, r.Conns = api, api, node
	r.Fleet = fleet.New(fleet.Config{}, api, api, nil)
	key := client.ObjectKeyFromObject(s)
	api.meanwhile = func(client.Object) {
		var o sandboxv1.Sandbox
		if err := api.Client.Get(ctx, key, &o); err != nil {
			t.Error(err)
			return
		}
		o.Labels = map[string]string{"team": "a"}
		if err := api.Client.Update(ctx, &o); err != nil {
			t.Error(err)
		}
	}

	before := counted(t, metrics.Conflicts)
	if res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil || res.RequeueAfter != conflictLook {
		t.Fatalf("the pass ended with %v, back in %v; want no error and back in %v", err, res.RequeueAfter, conflictLook)
	}
	if n := counted(t, metrics.Conflicts) - before; n != 1 {
		t.Fatalf("%v conflicts counted, want 1", n)
	}
	var now sandboxv1.Sandbox
	if err := api.Get(ctx, key, &now); err != nil {
		t.Fatal(err)
	}
	if creates, _ := node.made(); creates != 0 || now.Status.Resolved != nil || now.Status.PodID != "" {
		t.Fatalf("after the conflict: %d creates, resolved %v, pod %q", creates, now.Status.Resolved != nil, now.Status.PodID)
	}

	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatal(err)
	}
	if err := api.Get(ctx, key, &now); err != nil {
		t.Fatal(err)
	}
	if creates, pods := node.made(); creates != 1 || pods[0] != now.Status.PodID || now.Status.Node != "node-a" {
		t.Fatalf("the next pass: %d creates %v, the sandbox's pod %s on %q", creates, pods, now.Status.PodID, now.Status.Node)
	}
}

// counted is a counter's value.
func counted(t *testing.T, c prometheus.Counter) float64 {
	t.Helper()
	var m dto.Metric
	if err := c.Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetCounter().GetValue()
}
