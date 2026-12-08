// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package fleet

import (
	"context"
	"fmt"
	"net/netip"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"sigs.k8s.io/controller-runtime/pkg/client"

	fleetv1 "github.com/gardenlinux/feos/go/gen/feos/fleet/v1"
	sandboxv1 "github.com/gardenlinux/feos/kubernetes/api/v1alpha1"
)

func (s *Service) joinMesh(ctx context.Context, req *fleetv1.JoinMeshRequest) (*fleetv1.JoinMeshResponse, error) {
	p, err := nodePeer(ctx)
	if err != nil {
		return nil, err
	}
	if !s.cfg.PodNetwork.IsValid() {
		return &fleetv1.JoinMeshResponse{}, nil
	}
	if len(req.GetPublicKey()) == 0 {
		// The node has a prefix of its network's: it only asks.
		return &fleetv1.JoinMeshResponse{PodNetwork: s.cfg.PodNetwork.String()}, nil
	}
	if len(req.GetPublicKey()) != 32 {
		return nil, status.Errorf(codes.InvalidArgument, "public_key has %d bytes, not 32", len(req.GetPublicKey()))
	}
	var prefix string
	err = s.updateNode(ctx, p.Node, func(st *sandboxv1.SandboxNodeStatus) error {
		if st.PodPrefix != "" {
			prefix = st.PodPrefix
			return nil
		}
		var list sandboxv1.SandboxNodeList
		if err := s.r.List(ctx, &list); err != nil {
			return err
		}
		taken := map[string]bool{}
		for _, n := range list.Items {
			taken[n.Status.PodPrefix] = true
		}
		for i := uint32(1); i != 0; i++ {
			c := nodePrefix(s.cfg.PodNetwork, i)
			if !taken[c] {
				st.PodPrefix, prefix = c, c
				return nil
			}
		}
		return status.Error(codes.ResourceExhausted, "every /96 of the pod network has been handed out")
	})
	if err != nil {
		return nil, err
	}
	s.log.Info("node has its /96", "node", p.Node, "pod_prefix", prefix)
	return &fleetv1.JoinMeshResponse{PodNetwork: s.cfg.PodNetwork.String(), PodPrefix: prefix}, nil
}

// nodePrefix is the i-th /96 of a /64: i in the bits 64 to 95.
func nodePrefix(network netip.Prefix, i uint32) string {
	a := network.Masked().Addr().As16()
	a[8], a[9], a[10], a[11] = byte(i>>24), byte(i>>16), byte(i>>8), byte(i)
	return netip.PrefixFrom(netip.AddrFrom16(a), 96).String()
}

var _ = fmt.Sprint
var _ = client.ObjectKey{}
