// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

// Package sweep is the leader's sweep of the object store (ADR 0070): it
// names what is live, every sandbox's checkpoint head that has not
// expired and what every node of the store needs now, and has one node's
// disk daemon delete the rest once it is older than the daemon's grace.
// A store with a node that cannot be asked is not swept.
package sweep

import (
	"context"
	"log/slog"
	"sort"
	"time"

	"google.golang.org/grpc"
	"sigs.k8s.io/controller-runtime/pkg/client"

	podv1 "github.com/gardenlinux/feos/go/gen/feos/pod/v1"
	sandboxv1 "github.com/gardenlinux/feos/kubernetes/api/v1alpha1"
)

// Modes of the sweep.
const (
	Off    = "off"
	DryRun = "dry-run"
	On     = "on"
)

// Conns reaches the nodes.
type Conns interface {
	Conn(ctx context.Context, node string) (grpc.ClientConnInterface, error)
	Connected(node string) bool
}

// Sweeper sweeps on a schedule; it is the leader's.
type Sweeper struct {
	C     client.Client
	Conns Conns
	Mode  string
	Every time.Duration
	Log   *slog.Logger
}

// NeedLeaderElection: one sweeper.
func (s *Sweeper) NeedLeaderElection() bool { return true }

// Start sweeps every s.Every, the first time a few minutes after the
// leader began, once the nodes are connected.
func (s *Sweeper) Start(ctx context.Context) error {
	if s.Mode == Off {
		return nil
	}
	wait := 5 * time.Minute
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
		s.Once(ctx)
		wait = s.Every
	}
}

// Once sweeps every object store once.
func (s *Sweeper) Once(ctx context.Context) {
	var nodes sandboxv1.SandboxNodeList
	if err := s.C.List(ctx, &nodes); err != nil {
		return
	}
	stores := map[string][]string{}
	for _, n := range nodes.Items {
		if n.Status.ObjectStore != "" {
			stores[n.Status.ObjectStore] = append(stores[n.Status.ObjectStore], n.Name)
		}
	}
	var all sandboxv1.SandboxList
	if err := s.C.List(ctx, &all); err != nil {
		return
	}
	for store, members := range stores {
		sort.Strings(members)
		heads := map[string]bool{}
		for _, sb := range all.Items {
			ck := sb.Status.Checkpoint
			if ck == nil || sb.Status.Phase == sandboxv1.PhaseExpired || !sb.DeletionTimestamp.IsZero() {
				continue
			}
			if ck.ObjectStore == "" || ck.ObjectStore == store {
				heads[ck.HeadKey] = true
			}
		}
		// The catalog's baked layers stay: new sandboxes start on them.
		layers := map[string]bool{}
		var bakes sandboxv1.ImageBakeList
		if err := s.C.List(ctx, &bakes); err != nil {
			s.Log.Warn("sweep: the baked images", "err", err)
			continue
		}
		for _, b := range bakes.Items {
			for _, l := range b.Status.Layers {
				layers[l.LayerID] = true
			}
		}
		var sweeper podv1.PodServiceClient
		complete := true
		for _, n := range members {
			if !s.Conns.Connected(n) {
				complete = false
				break
			}
			cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			c, err := s.Conns.Conn(cctx, n)
			var live *podv1.ListLiveObjectsResponse
			if err == nil {
				live, err = podv1.NewPodServiceClient(c).ListLiveObjects(cctx, &podv1.ListLiveObjectsRequest{})
			}
			cancel()
			if err != nil {
				s.Log.Warn("sweep: a node's live objects", "store", store, "node", n, "err", err)
				complete = false
				break
			}
			for _, h := range live.GetHeads() {
				heads[h] = true
			}
			for _, l := range live.GetLayers() {
				layers[l] = true
			}
			if sweeper == nil {
				sweeper = podv1.NewPodServiceClient(c)
			}
		}
		if !complete || sweeper == nil {
			s.Log.Info("sweep: store skipped, not every node could be asked", "store", store)
			continue
		}
		req := &podv1.SweepObjectStoreRequest{DryRun: s.Mode != On, BudgetSeconds: 1200}
		for h := range heads {
			req.LiveHeads = append(req.LiveHeads, h)
		}
		for l := range layers {
			req.LiveLayers = append(req.LiveLayers, l)
		}
		sort.Strings(req.LiveHeads)
		sort.Strings(req.LiveLayers)
		sctx, cancel := context.WithTimeout(ctx, 25*time.Minute)
		resp, err := sweeper.SweepObjectStore(sctx, req)
		cancel()
		if err != nil {
			s.Log.Warn("sweep failed", "store", store, "err", err)
			continue
		}
		s.Log.Info("sweep", "store", store, "dry_run", req.DryRun, "live_heads", len(req.LiveHeads), "live_layers", len(req.LiveLayers),
			"snapshot_objects_seen", resp.GetSnapshotObjectsSeen(), "snapshot_objects_deleted", resp.GetSnapshotObjectsDeleted(),
			"layers_seen", resp.GetLayersSeen(), "layers_deleted", resp.GetLayersDeleted(),
			"chunks_seen", resp.GetChunksSeen(), "chunks_deleted", resp.GetChunksDeleted(),
			"bytes_deleted", resp.GetBytesDeleted(), "keys_deleted", resp.GetKeysDeleted(),
			"budget_exhausted", resp.GetBudgetExhausted(), "sample_keys", resp.GetSampleKeys())
	}
}
