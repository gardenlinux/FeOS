// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"time"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"

	sandboxv1 "github.com/gardenlinux/feos/kubernetes/api/v1alpha1"
	"github.com/gardenlinux/feos/kubernetes/internal/metrics"
)

// A node's answer can take seconds when the node is loaded: feosd answers
// a CreatePod once the pods' network rules, written one at a time for all
// pods of the node, hold the new pod, and a DeletePod of a running pod
// once its containers ended, up to 10 s after their SIGTERM. A worker that
// waited for it would hold every sandbox behind it in the queue: behind
// one overloaded node all the workers waited in its CreatePods. With
// several workers the calls that change a pod therefore run beside them:
// a pod's create, restore and resume (bringUp), its pause (running), the
// start of its hibernation (paused) and its deletion (deletes.go). A pass
// starts the call and ends; the call's end brings the sandbox back, and
// the next pass takes its outcome and goes on from it as the pass that
// waited for it would have. While a call runs, no second call of its kind
// of that pod on that node is sent, whichever pass asks; a pass meanwhile
// asks back after callLook, should the call's end not bring it back
// before. With one worker every call runs in the pass, as before.

// nodeCall is a call of a pod's node that runs beside the workers.
type nodeCall struct {
	// done: the node answered, or the call ended otherwise, with res and
	// err.
	done bool
	res  any
	err  error
	// keep: a pass waits for its outcome, which stays until a pass takes it,
	// and the call's end brings the sandbox back. A call nobody waits for
	// goes once it ends.
	keep bool
	// begin is when it was sent; what and note are the starting pass's, for
	// the pass that takes the outcome: which call it was, and what that
	// pass knew (a create's credentials version, a pause's reason).
	begin time.Time
	what  string
	note  string
}

// The kinds of calls, by which they are told apart for a pod on a node:
// up is bringUp's create, restore or resume (one at a time by the pod's
// state), the others their call's.
const (
	callUp        = "up"
	callSuspend   = "suspend"
	callHibernate = "hibernate"
	callDelete    = "delete"
)

// callLook is when a sandbox whose node call runs is looked at again if
// the call's end did not bring it back before.
const callLook = 5 * time.Second

// callTimeout bounds a node call beside the workers, but for a deletion
// (deleteTimeout). One that runs out is an error, which the next pass
// takes as the call's failure; the node may have done it all the same,
// which that pass sees on the node.
const callTimeout = time.Minute

func callKey(kind, node, podID string) string { return kind + "/" + node + "/" + podID }

// beside runs fn, a call of kind of the pod podID on node, beside the
// workers: done is false while it runs, and its end brings the sandbox
// back if keep; the next pass then gets done and the call, whose outcome
// it takes. A call of that kind that runs, or ended and waits for its
// pass, is not sent again: its state is returned. With one worker fn runs
// in the pass. what and note are kept with the call for the pass that
// takes it.
func (r *Reconciler) beside(ctx context.Context, s *sandboxv1.Sandbox, kind, node, podID, what, note string, keep bool,
	fn func(ctx context.Context) (any, error)) (*nodeCall, bool) {
	if r.workers() <= 1 {
		c := &nodeCall{begin: time.Now(), what: what, note: note, keep: keep}
		c.res, c.err = fn(ctx)
		c.done = true
		return c, true
	}
	k := callKey(kind, node, podID)
	a := r.act(client.ObjectKeyFromObject(s))
	r.mu.Lock()
	if c, ok := a.calls[k]; ok {
		if c.done {
			delete(a.calls, k)
			r.mu.Unlock()
			return c, true
		}
		c.keep = c.keep || keep
		r.mu.Unlock()
		return c, false
	}
	c := &nodeCall{keep: keep, begin: time.Now(), what: what, note: note}
	if a.calls == nil {
		a.calls = map[string]*nodeCall{}
	}
	a.calls[k] = c
	r.mu.Unlock()
	o := s.DeepCopy()
	// Not the pass's context: the call outlives the pass.
	cctx := context.WithoutCancel(ctx)
	gauge := metrics.NodeCalls.WithLabelValues(callLabel(kind, what))
	gauge.Inc()
	go func() {
		res, err := fn(cctx)
		gauge.Dec()
		r.mu.Lock()
		c.done, c.res, c.err = true, res, err
		keep := c.keep
		if !keep && a.calls[k] == c {
			delete(a.calls, k)
		}
		r.mu.Unlock()
		if !keep {
			if err != nil {
				r.Log.Warn("a node call nobody waits for failed", "namespace", o.Namespace, "name", o.Name, "node", node,
					"call", callLabel(kind, what), "err", err)
			}
			return
		}
		r.retrigger(o)
	}()
	return c, false
}

func callLabel(kind, what string) string {
	if what != "" {
		return what
	}
	return kind
}

// called is the state of a call of kind of the pod on the node: nil if
// none runs or waits; else the call, and whether it ended, in which case
// the outcome is the caller's to take and the call is forgotten.
func (r *Reconciler) called(key types.NamespacedName, kind, node, podID string) (*nodeCall, bool) {
	a := r.act(key)
	r.mu.Lock()
	defer r.mu.Unlock()
	k := callKey(kind, node, podID)
	c, ok := a.calls[k]
	if !ok {
		return nil, false
	}
	if c.done {
		delete(a.calls, k)
		return c, true
	}
	return c, false
}

// calling reports whether a call of kind of the pod on the node runs, or
// ended and waits for its pass.
func (r *Reconciler) calling(key types.NamespacedName, kind, node, podID string) bool {
	a := r.act(key)
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := a.calls[callKey(kind, node, podID)]
	return ok
}

// changing reports whether a call other than a deletion of the pod on the
// node runs; one that ended and waits for its pass does not count.
func (r *Reconciler) changing(key types.NamespacedName, node, podID string) bool {
	a := r.act(key)
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, kind := range []string{callUp, callSuspend, callHibernate} {
		if c, ok := a.calls[callKey(kind, node, podID)]; ok && !c.done {
			return true
		}
	}
	return false
}

// retrigger brings a sandbox back to the queue from beside it: as trigger,
// but it waits a while for room in the channel rather than drop the
// event, which callLook would make up for later.
func (r *Reconciler) retrigger(s *sandboxv1.Sandbox) {
	if r.events == nil {
		return
	}
	t := time.NewTimer(10 * time.Second)
	defer t.Stop()
	select {
	case r.events <- event.GenericEvent{Object: s}:
	case <-t.C:
	}
}
