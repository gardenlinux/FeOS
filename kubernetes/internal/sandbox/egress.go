// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"hash/fnv"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	networkv1 "github.com/gardenlinux/feos/go/gen/feos/network/v1"
	sandboxv1 "github.com/gardenlinux/feos/kubernetes/api/v1alpha1"
)

// restricted reports whether a sandbox's egress is anything but the
// internet.
func restricted(e *sandboxv1.Egress) bool {
	return e != nil && (e.None || len(e.Domains) > 0 || len(e.Blocks) > 0)
}

// groupID is the security group of a sandbox with restricted egress: its
// rules are the blocks it declares, and nothing else. Its names reach it
// through the node's resolver (ADR 0012). A sandbox with the
// internet as its egress names no group and gets feosd's default, which
// sends to the internet and takes nothing in, past the node's denied
// prefixes.
func groupID(s *sandboxv1.Sandbox) string { return "sbx-" + s.Status.PodID }

func securityGroups(s *sandboxv1.Sandbox) []string {
	if !restricted(s.Status.Resolved.Egress) {
		return nil
	}
	return []string{groupID(s)}
}

// putGroup puts the sandbox's group on its node before its pod is made,
// resumed or restored there, as feosd falls back to its default group,
// the internet, for a group it does not have.
func putGroup(ctx context.Context, c grpc.ClientConnInterface, s *sandboxv1.Sandbox) error {
	e := s.Status.Resolved.Egress
	if !restricted(e) {
		return nil
	}
	g := &networkv1.SecurityGroup{Id: groupID(s)}
	if !e.None {
		for _, b := range e.Blocks {
			g.Rules = append(g.Rules, &networkv1.Rule{
				Direction: networkv1.Direction_DIRECTION_EGRESS, Protocol: networkv1.Protocol_PROTOCOL_ANY,
				Peer: &networkv1.Rule_Block{Block: &networkv1.AddressBlock{Cidr: b.CIDR, Except: b.Except}},
			})
		}
	}
	b, _ := proto.MarshalOptions{Deterministic: true}.Marshal(g)
	h := fnv.New64a()
	h.Write(b)
	g.Version = h.Sum64() >> 1
	_, err := networkv1.NewSecurityGroupServiceClient(c).PutSecurityGroup(ctx, &networkv1.PutSecurityGroupRequest{Group: g})
	return err
}

// deleteGroup removes the sandbox's group from a node, once no pod names
// it.
func deleteGroup(ctx context.Context, c grpc.ClientConnInterface, s *sandboxv1.Sandbox) {
	if s.Status.Resolved == nil || !restricted(s.Status.Resolved.Egress) {
		return
	}
	_, _ = networkv1.NewSecurityGroupServiceClient(c).DeleteSecurityGroup(ctx, &networkv1.DeleteSecurityGroupRequest{Id: groupID(s)})
}

// ClusterDomain is the cluster's DNS domain, such as cluster.local, as
// the search list of a pod's resolv.conf names it: the kubelet writes
// <namespace>.svc.<domain> svc.<domain> <domain> before the node's own,
// and the domain is that of the first entry svc.<domain>. Empty if the
// file names none, as outside a cluster.
func ClusterDomain(resolvConf []byte) string {
	var search []string
	for line := range strings.Lines(string(resolvConf)) {
		if f := strings.Fields(line); len(f) > 0 && f[0] == "search" {
			search = f[1:] // the last search line counts, as for the resolver
		}
	}
	for _, d := range search {
		if domain, ok := strings.CutPrefix(strings.TrimSuffix(d, "."), "svc."); ok && domain != "" {
			return domain
		}
	}
	return ""
}
