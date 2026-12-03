// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package nodelink_test

import (
	"context"
	"errors"
	"testing"

	"google.golang.org/grpc/metadata"

	"github.com/gardenlinux/feos/go/nodelink"
	"github.com/gardenlinux/feos/go/podid"
)

func TestARefusalIsDefinitive(t *testing.T) {
	err := nodelink.Refusal("node %s was removed; join it again", "n1")
	if !errors.Is(err, nodelink.ErrNodeRefused) {
		t.Fatalf("Refusal does not wrap ErrNodeRefused: %v", err)
	}
	if errors.Is(err, nodelink.ErrCertSuperseded) {
		t.Fatal("a refusal is not a superseded certificate")
	}
}

func TestACallIntoAPodNamesIt(t *testing.T) {
	id := podid.Mint()
	md, _ := metadata.FromOutgoingContext(nodelink.PodContext(context.Background(), id))
	if got := md.Get(nodelink.PodIDMetadata); len(got) != 1 || got[0] != string(id) {
		t.Fatalf("%s = %v", nodelink.PodIDMetadata, got)
	}
}

func TestAnUplinkCallKnowsItsNode(t *testing.T) {
	if _, ok := nodelink.NodeFromContext(context.Background()); ok {
		t.Fatal("a context without a peer has a node")
	}
	ctx := nodelink.ContextWithPeer(context.Background(), nodelink.Peer{})
	if _, ok := nodelink.NodeFromContext(ctx); !ok {
		t.Fatal("ContextWithPeer's peer is not found")
	}
}
