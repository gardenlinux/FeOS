// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"sync"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sandboxv1 "github.com/gardenlinux/feos/kubernetes/api/v1alpha1"
)

// changes tells the calls that wait for a sandbox when the manager's
// cache sees it change: the informer's events, which every replica has,
// whether it leads or not, where the reconciler runs at the leader alone.
// A call that waits for its sandbox to come up looks again at once,
// rather than at its next tick (Wake).
type changes struct {
	mu sync.Mutex
	m  map[types.NamespacedName]*change
}

// change is a sandbox's next change: it closes ch. n are the calls that
// wait for it.
type change struct {
	ch chan struct{}
	n  int
}

// next returns a channel that the sandbox's next change closes, and the
// function to call once the caller no longer waits for it, which it must.
// A caller subscribes before it looks at the sandbox, so that a change
// between its look and its wait is not lost.
func (c *changes) next(key types.NamespacedName) (<-chan struct{}, func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[types.NamespacedName]*change{}
	}
	e := c.m[key]
	if e == nil {
		e = &change{ch: make(chan struct{})}
		c.m[key] = e
	}
	e.n++
	var once sync.Once
	return e.ch, func() {
		once.Do(func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			e.n--
			// A change that came took its entry already, and one subscribed
			// since may be another's.
			if e.n == 0 && c.m[key] == e {
				delete(c.m, key)
			}
		})
	}
}

// changed wakes the calls that wait for the sandbox.
func (c *changes) changed(key types.NamespacedName) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e := c.m[key]; e != nil {
		close(e.ch)
		delete(c.m, key)
	}
}

// waiting is how many calls wait for the sandbox.
func (c *changes) waiting(key types.NamespacedName) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e := c.m[key]; e != nil {
		return e.n
	}
	return 0
}

// handler is the Sandbox informer's handler: an add, an update or a
// delete of a sandbox in the cache is its change. The cache holds it
// before the handler hears of it.
func (c *changes) handler() toolscache.ResourceEventHandler {
	f := func(o any) {
		if key, ok := keyOf(o); ok {
			c.changed(key)
		}
	}
	return toolscache.ResourceEventHandlerFuncs{
		AddFunc:    f,
		UpdateFunc: func(_, o any) { f(o) },
		DeleteFunc: f,
	}
}

// informers hands out the informers of the manager's cache, as its
// cache.Informers does.
type informers interface {
	GetInformer(ctx context.Context, obj client.Object, opts ...cache.InformerGetOption) (cache.Informer, error)
}

// listen has the cache's Sandbox informer tell the calls that wait for a
// sandbox of its changes (SetupWithManager).
func (c *changes) listen(ctx context.Context, inf informers) error {
	i, err := inf.GetInformer(ctx, &sandboxv1.Sandbox{})
	if err != nil {
		return err
	}
	_, err = i.AddEventHandler(c.handler())
	return err
}

// keyOf is the key of an informer's object, or of the last state of a
// deleted one that the informer knows.
func keyOf(o any) (types.NamespacedName, bool) {
	if d, ok := o.(toolscache.DeletedFinalStateUnknown); ok {
		if m, ok := d.Obj.(metav1.Object); ok {
			return types.NamespacedName{Namespace: m.GetNamespace(), Name: m.GetName()}, true
		}
		ns, name, err := toolscache.SplitMetaNamespaceKey(d.Key)
		return types.NamespacedName{Namespace: ns, Name: name}, err == nil
	}
	m, ok := o.(metav1.Object)
	if !ok {
		return types.NamespacedName{}, false
	}
	return types.NamespacedName{Namespace: m.GetNamespace(), Name: m.GetName()}, true
}
