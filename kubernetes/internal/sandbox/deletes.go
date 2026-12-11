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
)

// A node answers the deletion of a running pod once its containers ended,
// up to 10 s after their SIGTERM (feosd). A worker that waited for it would
// hold every sandbox behind it in the queue: with several workers a
// deletion runs beside them instead, and the sandbox is looked at again
// when it ends, as a hibernation is (asked, then looked at again).

// podDelete is a pod's deletion on a node that runs beside the workers.
type podDelete struct {
	// done: the node answered, or the deletion ended otherwise, with err.
	done bool
	err  error
	// keep: a pass waits for its outcome, which stays until the pass takes
	// it, and the deletion's end brings the sandbox back. A deletion nobody
	// waits for goes once it ends.
	keep bool
}

// deleteLook is when a sandbox whose pod's deletion runs is looked at
// again if the deletion's end did not bring it back before.
const deleteLook = 5 * time.Second

func deleteKey(node, podID string) string { return node + "/" + podID }

// deletePod deletes the sandbox's pod podID from node. With one worker it
// is deleteOn, in the pass. With several, the deletion runs beside the
// workers: done is false while it runs, and its end brings the sandbox
// back if keep; then the next pass gets done and the outcome, which it
// takes. A deletion that runs is not asked again of the node, whichever
// pass asks.
func (r *Reconciler) deletePod(ctx context.Context, s *sandboxv1.Sandbox, node, podID string, keep bool) (done bool, err error) {
	if r.workers() <= 1 {
		return true, r.deleteOn(ctx, node, podID, s)
	}
	if node == "" || podID == "" {
		return true, nil
	}
	k := deleteKey(node, podID)
	a := r.act(client.ObjectKeyFromObject(s))
	r.mu.Lock()
	if d, ok := a.deletes[k]; ok {
		if d.done {
			delete(a.deletes, k)
			r.mu.Unlock()
			return true, d.err
		}
		d.keep = d.keep || keep
		r.mu.Unlock()
		return false, nil
	}
	d := &podDelete{keep: keep}
	if a.deletes == nil {
		a.deletes = map[string]*podDelete{}
	}
	a.deletes[k] = d
	r.mu.Unlock()
	o := s.DeepCopy()
	// Not the pass's context: the deletion outlives the pass. deleteOn
	// bounds it.
	dctx := context.WithoutCancel(ctx)
	go func() {
		err := r.deleteOn(dctx, node, podID, o)
		r.mu.Lock()
		d.done, d.err = true, err
		keep := d.keep
		if !keep && a.deletes[k] == d {
			delete(a.deletes, k)
		}
		r.mu.Unlock()
		if !keep {
			if err != nil {
				r.Log.Warn("delete a pod left on a node", "namespace", o.Namespace, "name", o.Name, "node", node, "err", err)
			}
			return
		}
		r.retrigger(o)
	}()
	return false, nil
}

// deleting reports whether a deletion of the pod on the node runs, or
// ended and waits for its pass.
func (r *Reconciler) deleting(key types.NamespacedName, node, podID string) bool {
	a := r.act(key)
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := a.deletes[deleteKey(node, podID)]
	return ok
}

// deleteRuns reports whether a deletion of the pod on the node runs; one
// that ended is forgotten, as a sandbox that comes up there again no longer
// waits for its outcome.
func (r *Reconciler) deleteRuns(key types.NamespacedName, node, podID string) bool {
	a := r.act(key)
	r.mu.Lock()
	defer r.mu.Unlock()
	k := deleteKey(node, podID)
	d, ok := a.deletes[k]
	if ok && d.done {
		delete(a.deletes, k)
		return false
	}
	return ok
}

// retrigger brings a sandbox back to the queue from beside it: as trigger,
// but it waits a while for room in the channel rather than drop the
// event, which deleteLook would make up for later.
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
