// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

// Package replicas knows the control plane's replicas: the instances the
// nodes dial (ADR 0070), and which of them leads, marked on its pod so
// that the sandbox API's Service reaches the leader.
package replicas

import (
	"context"
	"log/slog"
	"net"
	"sort"
	"strconv"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	fleetv1 "github.com/gardenlinux/feos/go/gen/feos/fleet/v1"
)

// LeaderLabel marks the pod of the replica that leads.
const LeaderLabel = "sandbox.feos.neonephos.org/leader"

// Set lists the replicas from their pods.
type Set struct {
	C         client.Client
	Namespace string
	Selector  map[string]string
	NodePort  int
	Self      string
	SelfIP    string
	Log       *slog.Logger

	mu   sync.Mutex
	last []*fleetv1.ControlPlaneInstance
	at   time.Time
}

// Instances are the ready replicas and their nodes' ports, this one
// always among them.
func (s *Set) Instances() []*fleetv1.ControlPlaneInstance {
	s.mu.Lock()
	defer s.mu.Unlock()
	if time.Since(s.at) < 5*time.Second && s.last != nil {
		return s.last
	}
	out := []*fleetv1.ControlPlaneInstance{{Id: s.Self, NodeAddress: net.JoinHostPort(s.SelfIP, strconv.Itoa(s.NodePort))}}
	var pods corev1.PodList
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.C.List(ctx, &pods, client.InNamespace(s.Namespace), client.MatchingLabels(s.Selector)); err == nil {
		for _, p := range pods.Items {
			if p.Name == s.Self || p.Status.PodIP == "" || !p.DeletionTimestamp.IsZero() || !ready(&p) {
				continue
			}
			out = append(out, &fleetv1.ControlPlaneInstance{Id: p.Name, NodeAddress: net.JoinHostPort(p.Status.PodIP, strconv.Itoa(s.NodePort))})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Id < out[j].Id })
	s.last, s.at = out, time.Now()
	return out
}

func ready(p *corev1.Pod) bool {
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// Mark sets or clears this replica's leader label.
func (s *Set) Mark(ctx context.Context, leading bool) error {
	v := "null"
	if leading {
		v = `"true"`
	}
	patch := []byte(`{"metadata":{"labels":{"` + LeaderLabel + `":` + v + `}}}`)
	pod := &corev1.Pod{}
	pod.Namespace, pod.Name = s.Namespace, s.Self
	return s.C.Patch(ctx, pod, client.RawPatch(types.MergePatchType, patch))
}

// Leader marks this replica's pod while it leads; it is the leader's.
type Leader struct{ Set *Set }

// NeedLeaderElection: it runs once elected.
func (l Leader) NeedLeaderElection() bool { return true }

// Start marks the pod, and keeps it marked until ctx ends.
func (l Leader) Start(ctx context.Context) error {
	for {
		if err := l.Set.Mark(ctx, true); err == nil {
			l.Set.Log.Info("leading: the sandbox API's Service reaches this replica")
			break
		} else {
			l.Set.Log.Warn("mark the leader", "err", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(2 * time.Second):
		}
	}
	<-ctx.Done()
	c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = l.Set.Mark(c, false)
	return nil
}
