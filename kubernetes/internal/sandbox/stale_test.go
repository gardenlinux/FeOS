// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"sync"
	"testing"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	podv1 "github.com/gardenlinux/feos/go/gen/feos/pod/v1"
	sandboxv1 "github.com/gardenlinux/feos/kubernetes/api/v1alpha1"
	"github.com/gardenlinux/feos/kubernetes/internal/metrics"
)

// staleCache is the informer's cache, which answers a Get with the
// sandbox as it was when frozen, while the API has moved on.
type staleCache struct {
	client.Client
	mu     sync.Mutex
	frozen map[client.ObjectKey]*sandboxv1.Sandbox
}

func (c *staleCache) freeze(t *testing.T, key client.ObjectKey) {
	t.Helper()
	var s sandboxv1.Sandbox
	if err := c.Client.Get(context.Background(), key, &s); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	c.frozen[key] = &s
	c.mu.Unlock()
}

func (c *staleCache) thaw() {
	c.mu.Lock()
	c.frozen = map[client.ObjectKey]*sandboxv1.Sandbox{}
	c.mu.Unlock()
}

func (c *staleCache) Get(ctx context.Context, key client.ObjectKey, o client.Object, opts ...client.GetOption) error {
	c.mu.Lock()
	f := c.frozen[key]
	c.mu.Unlock()
	if s, ok := o.(*sandboxv1.Sandbox); ok && f != nil {
		f.DeepCopyInto(s)
		return nil
	}
	return c.Client.Get(ctx, key, o, opts...)
}

// A pass on a cache that does not hold yet the reconciler's own last write
// of the sandbox does nothing and asks back: no write that would conflict,
// no node call made from what the write replaced. Once the cache holds the
// write, the next pass goes on.
func TestAPassOnACacheBehindItsOwnWriteWaits(t *testing.T) {
	reg := newRegistry(t)
	s := newSandbox("box-1", reg.image())
	api := &writes{Client: testClient(t, nodeWith("node-a", 10<<30), s)}
	cache := &staleCache{Client: api, frozen: map[client.ObjectKey]*sandboxv1.Sandbox{}}
	node := newGateNode()
	r := workersOf(t, api, node)
	r.C = cache
	key := client.ObjectKeyFromObject(s)

	// Running: the pass that sees the pod running writes it.
	reconcileWithin(t, r, key, 2*time.Second)
	awaitTrigger(t, r, "box-1")
	reconcileWithin(t, r, key, 2*time.Second) // takes the create's outcome
	cache.freeze(t, key)                      // the cache before the write of Running
	node.comeUp()
	reconcileWithin(t, r, key, 2*time.Second)
	if phase, _ := readyReason(t, api, key); phase != sandboxv1.PhaseRunning {
		t.Fatalf("phase %s, want Running", phase)
	}

	_, statusWrites := api.counts()
	gets := node.asked(podv1.PodService_GetPod_FullMethodName)
	before := counted(t, metrics.Stale)
	if res := reconcileWithin(t, r, key, 2*time.Second); res.RequeueAfter != staleLook {
		t.Fatalf("a pass on the stale cache asks back in %v, want %v", res.RequeueAfter, staleLook)
	}
	if _, after := api.counts(); after != statusWrites {
		t.Fatalf("the pass on the stale cache wrote %d statuses", after-statusWrites)
	}
	if n := node.asked(podv1.PodService_GetPod_FullMethodName); n != gets {
		t.Fatalf("the pass on the stale cache asked the node %d times", n-gets)
	}
	if n := counted(t, metrics.Stale) - before; n != 1 {
		t.Fatalf("%v stale passes counted, want 1", n)
	}

	cache.thaw()
	reconcileWithin(t, r, key, 2*time.Second)
	if n := node.asked(podv1.PodService_GetPod_FullMethodName); n != gets+1 {
		t.Fatalf("the pass on the cache that holds the write asked the node %d times; want once", n-gets)
	}
}
