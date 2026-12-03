// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

// Package nodelink is the control plane's side of the nodes' port,
// published for a control plane other than FeRun (ADR 0069): one TLS 1.3
// listener that feosd dials, routed by ALPN. On a node connection the
// control plane is the client of the node's feos.* APIs (Server.Conn); on
// an uplink the node is the client of feos.fleet.v1, which the control
// plane registers on Server.Uplink and, for nodes that have no certificate
// yet, on Server.Join.
//
// A control plane brings three things: its CA (package pki), an
// implementation of feos.fleet.v1's FleetService (go/gen/feos/fleet/v1),
// and Config.CheckNode, which says of every connection whether the node's
// certificate is still in force.
//
// The names are those of FeRun's own package, which this one aliases:
// there is one definition.
package nodelink

import (
	"context"

	in "github.com/gardenlinux/feos/go/internal/nodelink"
	"github.com/gardenlinux/feos/go/podid"
)

// The ALPN protocols of the nodes' port that a node speaks.
const (
	ALPNNode   = in.ALPNNode   // a node connection: the node is the HTTP/2 server
	ALPNUplink = in.ALPNUplink // the uplink and joins: the node is the client
)

// PodIDMetadata is the gRPC metadata key that names the pod a call into a
// guest is for.
const PodIDMetadata = in.PodIDMetadata

// The two definitive answers of Config.CheckNode; any other error is
// transient, and the node is asked about again.
var (
	// ErrNodeRefused is a definitive refusal of a node's certificate,
	// wrapped with the reason (Refusal): the node has to join again.
	ErrNodeRefused = in.ErrNodeRefused
	// ErrCertSuperseded is a re-check of a certificate that the node has
	// renewed away from, past its grace: the connection closes, and the
	// node goes on with its current one.
	ErrCertSuperseded = in.ErrCertSuperseded
)

type (
	// Config configures a Server.
	Config = in.Config
	// Server is the nodes' port.
	Server = in.Server
	// Conns reaches the nodes: what Server gives the rest of a control
	// plane.
	Conns = in.Conns
	// ConnEvent says that a node got its first current connection on this
	// instance, or has none left.
	ConnEvent = in.ConnEvent
	// Peer is the node an uplink call comes from, from its verified
	// certificate.
	Peer = in.Peer
	// RefusalError is a definitive refusal of a node (Refusal).
	RefusalError = in.RefusalError
)

// New makes the nodes' port.
func New(cfg Config) (*Server, error) { return in.New(cfg) }

// NodeFromContext returns the node of an uplink call.
func NodeFromContext(ctx context.Context) (Peer, bool) { return in.NodeFromContext(ctx) }

// ContextWithPeer returns ctx carrying p, as the uplink server's
// interceptors do; for tests of uplink handlers.
func ContextWithPeer(ctx context.Context, p Peer) context.Context {
	return in.ContextWithPeer(ctx, p)
}

// Refusal returns a definitive refusal for Config.CheckNode. Its text,
// exactly as given, is what the node's uplink calls are then answered
// with, e.g. "node n1 was removed; join it again".
func Refusal(format string, args ...any) error { return in.Refusal(format, args...) }

// PodContext returns ctx with the outgoing metadata feos-pod-id set to
// podID, for a call into a pod's guest.
func PodContext(ctx context.Context, podID podid.ID) context.Context {
	return in.PodContext(ctx, podID)
}

// VMBusy reports whether a node call's error is feosd's busy VM: the call
// changed nothing, and the same call later may.
func VMBusy(err error) bool { return in.VMBusy(err) }
