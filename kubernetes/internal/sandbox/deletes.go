// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"

	"k8s.io/apimachinery/pkg/types"

	sandboxv1 "github.com/gardenlinux/feos/kubernetes/api/v1alpha1"
)

// A node answers the deletion of a running pod once its containers ended,
// up to 10 s after their SIGTERM (feosd). A worker that waited for it would
// hold every sandbox behind it in the queue: with several workers a
// deletion runs beside them instead, and the sandbox is looked at again
// when it ends, as a hibernation is (asked, then looked at again).

// deleteLook is when a sandbox whose pod's deletion runs is looked at
// again if the deletion's end did not bring it back before.
const deleteLook = callLook

// deletePod deletes the sandbox's pod podID from node. With one worker it
// is deleteOn, in the pass. With several, the deletion runs beside the
// workers (nodecalls.go): done is false while it runs, and its end brings
// the sandbox back if keep; then the next pass gets done and the outcome,
// which it takes. A deletion that runs is not asked again of the node,
// whichever pass asks.
func (r *Reconciler) deletePod(ctx context.Context, s *sandboxv1.Sandbox, node, podID string, keep bool) (done bool, err error) {
	if r.workers() > 1 && (node == "" || podID == "") {
		return true, nil
	}
	o := s.DeepCopy()
	c, done := r.beside(ctx, s, callDelete, node, podID, "", "", keep, func(ctx context.Context) (any, error) {
		return nil, r.deleteOn(ctx, node, podID, o)
	})
	if !done {
		return false, nil
	}
	return true, c.err
}

// deleting reports whether a deletion of the pod on the node runs, or
// ended and waits for its pass.
func (r *Reconciler) deleting(key types.NamespacedName, node, podID string) bool {
	return r.calling(key, callDelete, node, podID)
}

// deleteRuns reports whether a deletion of the pod on the node runs; one
// that ended is forgotten, as a sandbox that comes up there again no longer
// waits for its outcome.
func (r *Reconciler) deleteRuns(key types.NamespacedName, node, podID string) bool {
	c, ended := r.called(key, callDelete, node, podID)
	return c != nil && !ended
}
