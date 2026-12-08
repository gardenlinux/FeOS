// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"

	sandboxv1 "github.com/gardenlinux/feos/kubernetes/api/v1alpha1"
	"github.com/gardenlinux/feos/kubernetes/internal/metrics"
)

// Count sets the gauges of sandboxes by phase and nodes by readiness.
func (r *Reconciler) Count(ctx context.Context) {
	var list sandboxv1.SandboxList
	if err := r.C.List(ctx, &list); err == nil {
		n := map[string]float64{}
		for _, p := range []sandboxv1.SandboxPhase{sandboxv1.PhasePending, sandboxv1.PhaseRunning, sandboxv1.PhasePaused,
			sandboxv1.PhaseHibernated, sandboxv1.PhaseExpired, sandboxv1.PhaseFailed, sandboxv1.PhaseLost} {
			n[string(p)] = 0
		}
		for _, s := range list.Items {
			n[string(s.Status.Phase)]++
		}
		for p, v := range n {
			metrics.Sandboxes.WithLabelValues(p).Set(v)
		}
	}
	var nodes sandboxv1.SandboxNodeList
	if err := r.C.List(ctx, &nodes); err == nil {
		ready, not := 0.0, 0.0
		for _, x := range nodes.Items {
			if x.Status.Ready {
				ready++
			} else {
				not++
			}
		}
		metrics.Nodes.WithLabelValues("true").Set(ready)
		metrics.Nodes.WithLabelValues("false").Set(not)
	}
}
