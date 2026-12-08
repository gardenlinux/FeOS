// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package fleet

import (
	"context"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	authnv1 "k8s.io/api/authentication/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	fleetv1 "github.com/gardenlinux/feos/go/gen/feos/fleet/v1"
	"github.com/gardenlinux/feos/go/pki"
	sandboxv1 "github.com/gardenlinux/feos/kubernetes/api/v1alpha1"
)

// nodeNameExtra is what a token review says of the node a pod's token
// is bound to.
const nodeNameExtra = "authentication.kubernetes.io/node-name"

// joinAsPod is the join of ADR 0070: the node presents the projected
// service account token of its feos-node pod, for the control plane's
// audience. The cluster reviews it and names the pod's node; the node is
// that node, or nothing. A node that lost its key joins again the same
// way: the token proves what it is now.
func (s *Service) joinAsPod(ctx context.Context, req *fleetv1.JoinRequest) (*fleetv1.JoinResponse, error) {
	if s.cfg.JoinAudience == "" {
		return nil, status.Error(codes.InvalidArgument, "this control plane takes only join tokens feos-join-<secret>")
	}
	name, csr := req.GetName(), req.GetCsr()
	if len(csr) == 0 || len(csr) > pki.MaxCSRBytes {
		return nil, status.Error(codes.InvalidArgument, "bad certificate signing request")
	}
	_, keyHash, err := pki.CheckCSR(csr, true)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	rev := &authnv1.TokenReview{Spec: authnv1.TokenReviewSpec{Token: req.GetToken(), Audiences: []string{s.cfg.JoinAudience}}}
	if err := s.c.Create(ctx, rev); err != nil {
		return nil, status.Errorf(codes.Unavailable, "review the token: %v", err)
	}
	if !rev.Status.Authenticated {
		return nil, status.Error(codes.PermissionDenied, "the cluster does not accept the token for "+s.cfg.JoinAudience)
	}
	if rev.Status.User.Username != s.cfg.NodeServiceAccount {
		return nil, status.Errorf(codes.PermissionDenied, "the token is %s's, not %s's", rev.Status.User.Username, s.cfg.NodeServiceAccount)
	}
	bound := rev.Status.User.Extra[nodeNameExtra]
	if len(bound) != 1 {
		return nil, status.Error(codes.PermissionDenied, "the token is bound to no node")
	}
	if first, _, _ := strings.Cut(bound[0], "."); first != name {
		return nil, status.Errorf(codes.PermissionDenied, "the token's pod runs on %s, not on %s", bound[0], name)
	}
	var n sandboxv1.SandboxNode
	if err := s.r.Get(ctx, client.ObjectKey{Name: name}, &n); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, status.Errorf(codes.PermissionDenied, "node %s is not a node of a sandbox pool", name)
		}
		return nil, status.Errorf(codes.Unavailable, "read node %s: %v", name, err)
	}
	cert, leaf, err := s.iss.IssueNode(csr, name, s.cfg.NodeCertTTL)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "issue the node's certificate: %v", err)
	}
	serial := pki.Serial(leaf)
	if err := s.updateNode(ctx, name, func(st *sandboxv1.SandboxNodeStatus) error {
		now := metav1.Now()
		st.Joined = &now
		st.JoinKeyHash = keyHash
		st.JoinTokenHash = ""
		// Every certificate before this one is out of force: the node
		// joined again.
		st.Serials = []string{serial}
		st.CertificateNotAfter = &metav1.Time{Time: leaf.NotAfter}
		return nil
	}); err != nil {
		return nil, err
	}
	s.log.Info("node joined as its pod", "node", name, "pod_node", bound[0], "peer", peerAddress(ctx), "serial", serial)
	return &fleetv1.JoinResponse{Name: name, Certificate: cert, Instances: s.cfg.Instances()}, nil
}

var _ = time.Second
