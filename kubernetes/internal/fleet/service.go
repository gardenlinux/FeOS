// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

// Package fleet is the control plane's side of FeOS's fleet protocol
// (feos.fleet.v1, ADR 0070), answered from the cluster's objects: a node
// joins with a token whose hash its SandboxNode keeps, renews while its
// object exists, reports into memory, and publishes events that become its
// sandboxes' statuses.
package fleet

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	fleetv1 "github.com/gardenlinux/feos/go/gen/feos/fleet/v1"
	"github.com/gardenlinux/feos/go/nodelink"
	"github.com/gardenlinux/feos/go/pki"
	sandboxv1 "github.com/gardenlinux/feos/kubernetes/api/v1alpha1"
)

// Config is the service's configuration.
type Config struct {
	// NodeCertTTL is the lifetime of a node's certificate.
	NodeCertTTL time.Duration
	// ReportInterval is how often a node reports.
	ReportInterval time.Duration
	// Instances lists the control plane's replicas for the nodes.
	Instances func() []*fleetv1.ControlPlaneInstance
	// PodChanged is told the ID of a pod a node published an event of.
	PodChanged func(node, podID string)
	// Credentials answers a pod's IssuePodCredentials; nil refuses it.
	Credentials func(ctx context.Context, node string, req *fleetv1.IssuePodCredentialsRequest) (*fleetv1.IssuePodCredentialsResponse, error)
	// Records gets a node's records: traffic, audit and node events.
	Records func(node string, ev *fleetv1.Event)
	Log     *slog.Logger
	// PodNetwork is the installation's ULA /64, of which every node gets a
	// /96 for its sandboxes' addresses.
	PodNetwork netip.Prefix
	// JoinAudience is the audience of the pod tokens nodes join with, and
	// NodeServiceAccount the user a node's pod token names (ADR 0070).
	JoinAudience       string
	NodeServiceAccount string
	// Leading reports whether this replica leads. A replica that does not
	// refuses the uplink's calls as unavailable, and the node moves its
	// uplink on until it has the leader (ADR 0070). Nil: always.
	Leading func() bool
	// SinkEndpoint is the installation's sink, HOST:PORT, which every
	// report's answer names: the nodes ship their sandboxes' output there
	// (ADR 0072). Empty: no sink, and the nodes ship nothing.
	SinkEndpoint string
}

// Service answers the fleet's calls.
type Service struct {
	cfg Config
	c   client.Client // cached
	r   client.Reader // the API itself
	iss *pki.Issuer
	log *slog.Logger

	mu      sync.Mutex
	reports map[string]Report
	// started is when this replica began to listen: a node is silent only
	// after it had the chance to report here.
	started time.Time
}

// Report is what a node reported last.
type Report struct {
	At        time.Time
	Telemetry *fleetv1.Telemetry
}

// New returns the service.
func New(cfg Config, c client.Client, r client.Reader, iss *pki.Issuer) *Service {
	if cfg.NodeCertTTL == 0 {
		cfg.NodeCertTTL = 24 * time.Hour
	}
	if cfg.ReportInterval == 0 {
		cfg.ReportInterval = 15 * time.Second
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	return &Service{cfg: cfg, c: c, r: r, iss: iss, log: cfg.Log, reports: map[string]Report{}, started: time.Now()}
}

// Reports returns the nodes' last reports.
func (s *Service) Reports() map[string]Report {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]Report, len(s.reports))
	for k, v := range s.reports {
		out[k] = v
	}
	return out
}

// Fresh reports whether a node reported within three intervals.
func (s *Service) Fresh(node string) (Report, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.reports[node]
	return r, ok && time.Since(r.At) < 3*s.cfg.ReportInterval
}

// Silent reports whether a node has not reported to this replica for d,
// counting from when this replica began to listen, so that a replica that
// just took over gives up on no node it has not heard from yet.
func (s *Service) Silent(node string, d time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	last := s.started
	if r, ok := s.reports[node]; ok && r.At.After(last) {
		last = r.At
	}
	return time.Since(last) > d
}

// CheckNode is nodelink's check of a node's certificate: the node's object
// exists and holds the serial.
func (s *Service) CheckNode(ctx context.Context, node, serial, _ string, _ bool) (time.Time, error) {
	var n sandboxv1.SandboxNode
	if err := s.r.Get(ctx, client.ObjectKey{Name: node}, &n); err != nil {
		if apierrors.IsNotFound(err) {
			return time.Time{}, fmt.Errorf("%w: node %s is unknown; join it again", nodelink.ErrNodeRefused, node)
		}
		return time.Time{}, err
	}
	if !slices.Contains(n.Status.Serials, serial) {
		return time.Time{}, fmt.Errorf("%w: certificate %s of node %s is not in force", nodelink.ErrCertSuperseded, serial, node)
	}
	return time.Time{}, nil
}

// UplinkServer is the fleet service on the uplink.
func (s *Service) UplinkServer() fleetv1.FleetServiceServer { return &uplink{s: s} }

// JoinServer is the fleet service for nodes without a certificate.
func (s *Service) JoinServer() fleetv1.FleetServiceServer { return &joiner{s: s} }

type joiner struct {
	fleetv1.UnimplementedFleetServiceServer
	s *Service
}

func (j *joiner) Join(ctx context.Context, req *fleetv1.JoinRequest) (*fleetv1.JoinResponse, error) {
	return j.s.join(ctx, req)
}

type uplink struct {
	fleetv1.UnimplementedFleetServiceServer
	s *Service
}

// errNotLeader moves a node's uplink to the next instance.
var errNotLeader = status.Error(codes.Unavailable, "this instance does not lead; the uplink goes to the leader")

func (s *Service) leading() bool { return s.cfg.Leading == nil || s.cfg.Leading() }

func (u *uplink) RenewCertificate(ctx context.Context, req *fleetv1.RenewCertificateRequest) (*fleetv1.RenewCertificateResponse, error) {
	if !u.s.leading() {
		return nil, errNotLeader
	}
	return u.s.renew(ctx, req)
}

func (u *uplink) ReportTelemetry(ctx context.Context, t *fleetv1.Telemetry) (*fleetv1.TelemetryResponse, error) {
	if !u.s.leading() {
		return nil, errNotLeader
	}
	return u.s.report(ctx, t)
}

func (u *uplink) PublishEvents(stream grpc.BidiStreamingServer[fleetv1.EventBatch, fleetv1.EventAck]) error {
	if !u.s.leading() {
		return errNotLeader
	}
	return u.s.publishEvents(stream)
}

func (u *uplink) IssuePodCredentials(ctx context.Context, req *fleetv1.IssuePodCredentialsRequest) (*fleetv1.IssuePodCredentialsResponse, error) {
	p, err := nodePeer(ctx)
	if err != nil {
		return nil, err
	}
	if !u.s.leading() {
		return nil, errNotLeader
	}
	if u.s.cfg.Credentials == nil {
		return nil, status.Error(codes.PermissionDenied, "this control plane issues no pod credentials")
	}
	return u.s.cfg.Credentials(ctx, p.Node, req)
}

// JoinMesh gives a node its /96 of the installation's pod network, which
// its object keeps; no node is ever given another as a peer (ADR 0070).
func (u *uplink) JoinMesh(ctx context.Context, req *fleetv1.JoinMeshRequest) (*fleetv1.JoinMeshResponse, error) {
	if !u.s.leading() {
		return nil, errNotLeader
	}
	return u.s.joinMesh(ctx, req)
}

func nodePeer(ctx context.Context) (nodelink.Peer, error) {
	p, ok := nodelink.NodeFromContext(ctx)
	if !ok {
		return nodelink.Peer{}, status.Error(codes.Unauthenticated, "no node certificate")
	}
	return p, nil
}

func peerAddress(ctx context.Context) string {
	if p, ok := peer.FromContext(ctx); ok && p.Addr != nil {
		return p.Addr.String()
	}
	return ""
}

// joinRetryWindow is how long a node that lost the answer to its join may
// ask again with the same token and key.
const joinRetryWindow = 10 * time.Minute

func (s *Service) join(ctx context.Context, req *fleetv1.JoinRequest) (*fleetv1.JoinResponse, error) {
	token, name, csr := req.GetToken(), req.GetName(), req.GetCsr()
	if !strings.HasPrefix(token, pki.JoinTokenPrefix) {
		return s.joinAsPod(ctx, req)
	}
	if len(token) != pki.JoinSecretLen {
		return nil, status.Error(codes.InvalidArgument, "the join token is not feos-join-<secret>: send it without the pin")
	}
	if len(csr) == 0 || len(csr) > pki.MaxCSRBytes {
		return nil, status.Error(codes.InvalidArgument, "bad certificate signing request")
	}
	_, keyHash, err := pki.CheckCSR(csr, true)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	hash := pki.HashJoinSecret(token)
	var n sandboxv1.SandboxNode
	if err := s.r.Get(ctx, client.ObjectKey{Name: name}, &n); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, status.Errorf(codes.PermissionDenied, "node %s is not a node of a sandbox pool", name)
		}
		return nil, status.Errorf(codes.Unavailable, "read node %s: %v", name, err)
	}
	if n.Status.JoinTokenHash == "" || n.Status.JoinTokenHash != hash {
		return nil, status.Error(codes.PermissionDenied, "unknown join token")
	}
	if n.Status.Joined != nil {
		// The first answer was lost: answer again for the same key.
		if n.Status.JoinKeyHash != keyHash || time.Since(n.Status.Joined.Time) > joinRetryWindow {
			return nil, status.Error(codes.PermissionDenied, "join token already used")
		}
	}
	cert, leaf, err := s.iss.IssueNode(csr, name, s.cfg.NodeCertTTL)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "issue the node's certificate: %v", err)
	}
	serial := pki.Serial(leaf)
	err = s.updateNode(ctx, name, func(st *sandboxv1.SandboxNodeStatus) error {
		if st.JoinTokenHash != hash {
			return status.Error(codes.PermissionDenied, "unknown join token")
		}
		now := metav1.Now()
		if st.Joined == nil {
			st.Joined = &now
		}
		st.JoinKeyHash = keyHash
		st.Serials = []string{serial}
		st.CertificateNotAfter = &metav1.Time{Time: leaf.NotAfter}
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.log.Info("node joined", "node", name, "peer", peerAddress(ctx), "serial", serial)
	return &fleetv1.JoinResponse{Name: name, Certificate: cert, Instances: s.cfg.Instances()}, nil
}

func (s *Service) renew(ctx context.Context, req *fleetv1.RenewCertificateRequest) (*fleetv1.RenewCertificateResponse, error) {
	p, err := nodePeer(ctx)
	if err != nil {
		return nil, err
	}
	if _, _, err := pki.CheckCSR(req.GetCsr(), true); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if _, err := s.CheckNode(ctx, p.Node, p.Serial, "", false); err != nil {
		return nil, status.Error(codes.PermissionDenied, err.Error())
	}
	cert, leaf, err := s.iss.IssueNode(req.GetCsr(), p.Node, s.cfg.NodeCertTTL)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "issue the node's certificate: %v", err)
	}
	serial := pki.Serial(leaf)
	if err := s.updateNode(ctx, p.Node, func(st *sandboxv1.SandboxNodeStatus) error {
		st.Serials = []string{serial, p.Serial}
		st.CertificateNotAfter = &metav1.Time{Time: leaf.NotAfter}
		return nil
	}); err != nil {
		return nil, err
	}
	s.log.Info("node renewed its certificate", "node", p.Node, "serial", serial)
	return &fleetv1.RenewCertificateResponse{Certificate: cert}, nil
}

// statusEvery is how often a node's report is written to its object when
// nothing else changed.
const statusEvery = 5 * time.Minute

func (s *Service) report(ctx context.Context, t *fleetv1.Telemetry) (*fleetv1.TelemetryResponse, error) {
	p, err := nodePeer(ctx)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	s.mu.Lock()
	before, had := s.reports[p.Node]
	s.reports[p.Node] = Report{At: now, Telemetry: t}
	s.mu.Unlock()

	changed := !had || before.Telemetry.GetObjectStoreId() != t.GetObjectStoreId() ||
		before.Telemetry.GetVersions().GetFeosd() != t.GetVersions().GetFeosd() ||
		before.Telemetry.GetCpuCores() != t.GetCpuCores()
	var n sandboxv1.SandboxNode
	if err := s.c.Get(ctx, client.ObjectKey{Name: p.Node}, &n); err == nil {
		if changed || !n.Status.Ready || n.Status.LastReport == nil || now.Sub(n.Status.LastReport.Time) > statusEvery {
			if err := s.updateNode(ctx, p.Node, func(st *sandboxv1.SandboxNodeStatus) error {
				st.Ready = true
				st.LastReport = &metav1.Time{Time: now}
				st.CPUCores = t.GetCpuCores()
				st.MemoryBytes = t.GetMemoryTotalBytes()
				st.DiskBytes = t.GetDiskTotalBytes()
				st.ObjectStore = t.GetObjectStoreId()
				st.FeOSVersion = t.GetVersions().GetFeosd()
				st.Kernel = t.GetVersions().GetKernel()
				return nil
			}); err != nil {
				s.log.Warn("write a node's report", "node", p.Node, "err", err)
			}
		}
	}
	return &fleetv1.TelemetryResponse{
		IntervalSeconds: uint32(s.cfg.ReportInterval / time.Second),
		Instances:       s.cfg.Instances(),
		SinkEndpoint:    s.cfg.SinkEndpoint,
	}, nil
}

// MarkGone marks nodes that stopped reporting as not ready.
func (s *Service) MarkGone(ctx context.Context) {
	var list sandboxv1.SandboxNodeList
	if err := s.c.List(ctx, &list); err != nil {
		return
	}
	for _, n := range list.Items {
		if s.Silent(n.Name, 3*s.cfg.ReportInterval) && n.Status.Ready {
			_ = s.updateNode(ctx, n.Name, func(st *sandboxv1.SandboxNodeStatus) error {
				st.Ready = false
				return nil
			})
			s.log.Warn("node stopped reporting", "node", n.Name)
		}
	}
}

func (s *Service) publishEvents(stream grpc.BidiStreamingServer[fleetv1.EventBatch, fleetv1.EventAck]) error {
	p, err := nodePeer(stream.Context())
	if err != nil {
		return err
	}
	for {
		b, err := stream.Recv()
		if err != nil {
			if errors.Is(err, context.Canceled) || status.Code(err) == codes.Canceled {
				return nil
			}
			return err
		}
		var last uint64
		for _, ev := range b.GetEvents() {
			last = max(last, ev.GetSeq())
			if pe := ev.GetPod(); pe != nil {
				if s.cfg.PodChanged != nil {
					s.cfg.PodChanged(p.Node, pe.GetPodId())
				}
				continue
			}
			if s.cfg.Records != nil {
				s.cfg.Records(p.Node, ev)
			}
		}
		if b.GetDropped() > 0 {
			s.log.Warn("node dropped events", "node", p.Node, "dropped", b.GetDropped())
		}
		if err := stream.Send(&fleetv1.EventAck{StartId: b.GetStartId(), Seq: last}); err != nil {
			return err
		}
	}
}

// updateNode changes a node's status under its resourceVersion.
func (s *Service) updateNode(ctx context.Context, name string, f func(*sandboxv1.SandboxNodeStatus) error) error {
	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		var n sandboxv1.SandboxNode
		if err := s.r.Get(ctx, client.ObjectKey{Name: name}, &n); err != nil {
			return err
		}
		if err := f(&n.Status); err != nil {
			return err
		}
		return s.c.Status().Update(ctx, &n)
	})
	if err == nil {
		return nil
	}
	if _, ok := status.FromError(err); ok {
		return err
	}
	return status.Errorf(codes.Unavailable, "write node %s: %v", name, err)
}
