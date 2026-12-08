// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

// Package records writes what the nodes record of their sandboxes'
// traffic to the cluster's logging (ADR 0070): one JSON line per flow,
// drop, DNS answer and server name, from FeOS's TrafficService on every
// node's connection (ADR 0013), with the sandbox's namespace and name.
package records

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/encoding/protojson"
	"sigs.k8s.io/controller-runtime/pkg/client"

	networkv1 "github.com/gardenlinux/feos/go/gen/feos/network/v1"
	"github.com/gardenlinux/feos/go/nodelink"
	sandboxv1 "github.com/gardenlinux/feos/kubernetes/api/v1alpha1"
	"github.com/gardenlinux/feos/kubernetes/internal/sandbox"
)

// Streamer streams every connected node's traffic records.
type Streamer struct {
	Links *nodelink.Server
	C     client.Client
	Out   *slog.Logger
	Log   *slog.Logger
}

// NeedLeaderElection: the leader writes the records, once.
func (s *Streamer) NeedLeaderElection() bool { return true }

// Start streams until ctx ends.
func (s *Streamer) Start(ctx context.Context) error {
	events, cancel := s.Links.Subscribe()
	defer cancel()
	var mu sync.Mutex
	running := map[string]context.CancelFunc{}
	start := func(node string) {
		mu.Lock()
		defer mu.Unlock()
		if _, ok := running[node]; ok {
			return
		}
		nctx, stop := context.WithCancel(ctx)
		running[node] = stop
		go func() {
			s.stream(nctx, node)
			mu.Lock()
			delete(running, node)
			mu.Unlock()
		}()
	}
	for _, n := range s.Links.Nodes() {
		start(n)
	}
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case ev := <-events:
			if ev.Connected {
				start(ev.Node)
			}
		case <-t.C:
			for _, n := range s.Links.Nodes() {
				start(n)
			}
		}
	}
}

func (s *Streamer) stream(ctx context.Context, node string) {
	for ctx.Err() == nil && s.Links.Connected(node) {
		cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		conn, err := s.Links.Conn(cctx, node)
		cancel()
		if err != nil {
			return
		}
		if err := s.read(ctx, node, conn); err != nil && ctx.Err() == nil {
			s.Log.Warn("traffic records", "node", node, "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}

func (s *Streamer) read(ctx context.Context, node string, conn grpc.ClientConnInterface) error {
	st, err := networkv1.NewTrafficServiceClient(conn).StreamTrafficRecords(ctx, &networkv1.StreamTrafficRecordsRequest{})
	if err != nil {
		return err
	}
	for {
		rec, err := st.Recv()
		if err != nil {
			return err
		}
		s.write(ctx, node, rec)
	}
}

func (s *Streamer) write(ctx context.Context, node string, rec *networkv1.TrafficRecord) {
	kind := "traffic"
	switch rec.GetRecord().(type) {
	case *networkv1.TrafficRecord_Flow:
		kind = "flow"
	case *networkv1.TrafficRecord_Drop:
		kind = "drop"
	case *networkv1.TrafficRecord_Dns:
		kind = "dns"
	case *networkv1.TrafficRecord_ServerName:
		kind = "serverName"
	}
	b, _ := protojson.Marshal(rec)
	attrs := []any{"kind", kind, "node", node, "pod", rec.GetPodId()}
	var list sandboxv1.SandboxList
	if err := s.C.List(ctx, &list, client.MatchingFields{sandbox.PodIDIndex: rec.GetPodId()}); err == nil && len(list.Items) == 1 {
		attrs = append(attrs, "namespace", list.Items[0].Namespace, "sandbox", list.Items[0].Name, "uid", string(list.Items[0].UID))
	}
	attrs = append(attrs, "record", json.RawMessage(b))
	s.Out.Info(kind, attrs...)
}
