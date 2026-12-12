// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

// Package metrics are the control plane's metrics for the cluster's
// monitoring (ADR 0070), on controller-runtime's registry.
package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

var (
	// Calls counts the sandbox API's calls by tool and outcome.
	Calls = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "feos_sandbox_calls_total", Help: "Calls at the sandbox API, by tool and outcome (ok, tool_error, failed).",
	}, []string{"tool", "outcome"})
	// CallSeconds is how long the sandbox API's calls took, waking included.
	CallSeconds = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "feos_sandbox_call_seconds", Help: "Duration of calls at the sandbox API, waking the sandbox included.",
		Buckets: []float64{.01, .05, .1, .25, .5, 1, 2.5, 5, 10, 30, 60, 120},
	}, []string{"tool"})
	// WakeSeconds is how long a call waited for its sandbox.
	WakeSeconds = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "feos_sandbox_wake_seconds", Help: "Time a call waited for its sandbox, by the phase it found.",
		Buckets: []float64{.001, .01, .1, .5, 1, 2, 5, 10, 30, 60, 180},
	}, []string{"from"})
	// Transitions counts the sandboxes' changes of phase.
	Transitions = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "feos_sandbox_transitions_total", Help: "Sandboxes' changes of phase, by the phase entered.",
	}, []string{"phase"})
	// Nodes is the nodes by readiness.
	Nodes = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "feos_nodes", Help: "FeOS nodes of the sandbox pools, by readiness.",
	}, []string{"ready"})
	// Sandboxes is the sandboxes by phase.
	Sandboxes = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "feos_sandboxes", Help: "Sandboxes, by phase.",
	}, []string{"phase"})
	// Placement is how long the placements, and the other bookings of a
	// node's memory, waited for the placement lock and held it.
	Placement = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "feos_sandbox_placement_seconds", Help: "Placements and the other bookings of a node's memory, one at a time: the time waited for the placement lock (wait) and held it (held).",
		Buckets: []float64{.001, .005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10},
	}, []string{"part"})
	// NodeCalls is the node calls that run beside the sandboxes' workers
	// (a pod's create, restore, resume, pause, the start of its
	// hibernation, its deletion), by call.
	NodeCalls = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "feos_sandbox_node_calls", Help: "Node calls running beside the sandboxes' workers, by call (create, restore, resume, suspend, hibernate, delete).",
	}, []string{"call"})
	// Conflicts counts the passes that wrote a sandbox on a version that
	// was no longer the API's, and were tried again.
	Conflicts = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "feos_sandbox_conflicts_total", Help: "Passes whose write of a sandbox conflicted with a newer version, tried again.",
	})
	// Stale counts the passes put off because the cache did not hold yet
	// the reconciler's own last write of the sandbox.
	Stale = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "feos_sandbox_stale_passes_total", Help: "Passes put off because the cache did not hold yet the controller's own last write of the sandbox.",
	})
)

func init() {
	ctrlmetrics.Registry.MustRegister(Calls, CallSeconds, WakeSeconds, Transitions, Nodes, Sandboxes, Placement, NodeCalls, Conflicts, Stale)
}
