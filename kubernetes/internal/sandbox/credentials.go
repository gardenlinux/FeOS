// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"slices"
	"sort"
	"strconv"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	fleetv1 "github.com/gardenlinux/feos/go/gen/feos/fleet/v1"
	podv1 "github.com/gardenlinux/feos/go/gen/feos/pod/v1"
	"github.com/gardenlinux/feos/go/pki"
	"github.com/gardenlinux/feos/go/podid"
	sandboxv1 "github.com/gardenlinux/feos/kubernetes/api/v1alpha1"
)

// errCredentials is an HTTP credential the sandbox names that cannot be
// served: it does not exist, or its Secret cannot be read.
var errCredentials = errors.New("credentials")

// credentials reads the sandbox's HTTP credentials and their Secrets and
// returns them as FeOS's sealed part (FeOS's HTTP bindings), with the
// version both parts carry. The Secrets are read from the API at every call, never from a cache, and
// only in the sandbox's namespace, by the RoleBinding its owner gave the
// control plane there (ADR 0070).
func (r *Reconciler) credentials(ctx context.Context, s *sandboxv1.Sandbox) (*fleetv1.PodBindings, string, error) {
	names := append([]string(nil), s.Status.Resolved.Credentials...)
	if len(names) == 0 {
		return nil, "", nil
	}
	sort.Strings(names)
	out := &fleetv1.PodBindings{}
	// hosts are the names the sandbox calls, each of one credential.
	hosts := map[string]string{}
	for _, n := range names {
		var b sandboxv1.HTTPCredential
		if err := r.API.Get(ctx, client.ObjectKey{Namespace: s.Namespace, Name: n}, &b); err != nil {
			return nil, "", fmt.Errorf("%w: credential %s: %v", errCredentials, n, err)
		}
		host := hostOf(&b)
		if other, ok := hosts[host]; ok {
			return nil, "", fmt.Errorf("%w: credentials %s and %s are both called %s", errCredentials, other, n, host)
		}
		hosts[host] = n
		hb := &fleetv1.HttpBinding{
			Name: host, Upstream: b.Spec.Upstream, CaPem: b.Spec.CAPEM, PathPrefixes: b.Spec.Paths,
			Mode: fleetv1.HttpBindingMode_HTTP_BINDING_MODE_NAME,
		}
		if b.Spec.Service != nil || b.Spec.Auth.Identity != nil {
			if err := r.meshBinding(ctx, hb, &b.Spec); err != nil {
				return nil, "", fmt.Errorf("%w: credential %s: %v", errCredentials, n, err)
			}
			out.Http = append(out.Http, hb)
			continue
		}
		if b.Spec.Mode == "Intercept" {
			if _, err := interceptHost(b.Spec.Upstream); err != nil {
				return nil, "", fmt.Errorf("%w: credential %s: %v", errCredentials, n, err)
			}
			hb.Mode = fleetv1.HttpBindingMode_HTTP_BINDING_MODE_INTERCEPT
		}
		c := b.Spec.Auth
		switch {
		case c.Bearer != nil:
			v, err := r.secret(ctx, s.Namespace, *c.Bearer)
			if err != nil {
				return nil, "", fmt.Errorf("%w: credential %s: %v", errCredentials, n, err)
			}
			hb.Credential = &fleetv1.HttpBinding_Headers{Headers: &fleetv1.HeaderCredential{
				Headers: map[string]string{"Authorization": "Bearer " + v}}}
		case len(c.Headers) > 0:
			h := map[string]string{}
			for _, hd := range c.Headers {
				v, err := r.secret(ctx, s.Namespace, hd.SecretRef)
				if err != nil {
					return nil, "", fmt.Errorf("%w: credential %s: %v", errCredentials, n, err)
				}
				h[hd.Name] = v
			}
			hb.Credential = &fleetv1.HttpBinding_Headers{Headers: &fleetv1.HeaderCredential{Headers: h}}
		case c.Basic != nil:
			v, err := r.secret(ctx, s.Namespace, c.Basic.PasswordRef)
			if err != nil {
				return nil, "", fmt.Errorf("%w: credential %s: %v", errCredentials, n, err)
			}
			hb.Credential = &fleetv1.HttpBinding_Basic{Basic: &fleetv1.BasicCredential{User: c.Basic.User, Password: v}}
		default:
			return nil, "", fmt.Errorf("%w: credential %s has no auth", errCredentials, n)
		}
		out.Http = append(out.Http, hb)
	}
	if hosts := interceptHosts(out); len(hosts) > 0 {
		ca, err := r.interceptCA(ctx, s, hosts)
		if err != nil {
			return nil, "", fmt.Errorf("%w: the interception CA: %v", errCredentials, err)
		}
		out.InterceptCas = []*fleetv1.InterceptCa{ca}
	}
	raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(out)
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256(append([]byte("feos kubernetes http v1\x00"), raw...))
	return out, hex.EncodeToString(sum[:16]), nil
}

// hostOf is the name a sandbox calls a credential by: its host, or its own
// name (ADR 0070). In the mode Intercept the binding is reached at the
// upstream's name, and this name stands only in the records.
func hostOf(b *sandboxv1.HTTPCredential) string {
	if b.Spec.Host != "" && b.Spec.Mode != "Intercept" {
		return b.Spec.Host
	}
	return b.Name
}

// meshBinding makes hb a binding that presents the sandbox's identity to a
// Service of the cluster's mesh (ADR 0071): the node dials the Service's
// cluster address, resolved now, verifies the server by the mesh's roots
// the installation was given and by the IDs the credential names, and
// sends the request for the Service's name. The address and the roots are
// part of what is sealed, so that a Service or roots that change give the
// sandboxes that use it a new version.
func (r *Reconciler) meshBinding(ctx context.Context, hb *fleetv1.HttpBinding, c *sandboxv1.HTTPCredentialSpec) error {
	ref := c.Service
	switch {
	case ref == nil:
		return errors.New("auth.identity takes a service")
	case c.Auth.Identity == nil:
		return errors.New("a service is reached with auth.identity only")
	case len(c.Auth.Identity.ServerIDs) == 0:
		return errors.New("auth.identity names no serverIDs")
	case c.Mode != "" && c.Mode != "Name":
		return errors.New("auth.identity is served in the mode Name only")
	case c.CAPEM != "":
		return errors.New("auth.identity verifies the upstream by the mesh's roots, not a caPEM")
	case r.PeerRoots == nil:
		return errors.New("the installation was given no roots of a mesh (--peer-roots)")
	}
	roots, err := r.PeerRoots.PEM(ctx)
	if err != nil {
		return err
	}
	var svc corev1.Service
	if err := r.API.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, &svc); err != nil {
		switch {
		case apierrors.IsNotFound(err):
			return fmt.Errorf("no Service %s/%s", ref.Namespace, ref.Name)
		case apierrors.IsForbidden(err):
			return fmt.Errorf("the control plane may not read Service %s/%s", ref.Namespace, ref.Name)
		}
		return err
	}
	ip := svc.Spec.ClusterIP
	if ip == "" || ip == corev1.ClusterIPNone {
		return fmt.Errorf("Service %s/%s has no cluster address", ref.Namespace, ref.Name)
	}
	if !slices.ContainsFunc(svc.Spec.Ports, func(p corev1.ServicePort) bool { return p.Port == ref.Port }) {
		return fmt.Errorf("Service %s/%s has no port %d", ref.Namespace, ref.Name, ref.Port)
	}
	host := ref.Name + "." + ref.Namespace + ".svc"
	hb.Upstream = "https://" + host
	if ref.Port != 443 {
		hb.Upstream += ":" + strconv.Itoa(int(ref.Port))
	}
	hb.CaPem = ""
	hb.Credential = &fleetv1.HttpBinding_PodIdentity{PodIdentity: &fleetv1.PodIdentityCredential{
		RootsPem:   roots,
		ServerIds:  c.Auth.Identity.ServerIDs,
		Address:    net.JoinHostPort(ip, strconv.Itoa(int(ref.Port))),
		ServerName: host,
	}}
	return nil
}

func (r *Reconciler) secret(ctx context.Context, ns string, ref sandboxv1.SecretKeySelector) (string, error) {
	var sec corev1.Secret
	if err := r.API.Get(ctx, client.ObjectKey{Namespace: ns, Name: ref.Name}, &sec); err != nil {
		if apierrors.IsForbidden(err) {
			return "", fmt.Errorf("the control plane may not read Secret %s: bind ClusterRole feos-sandboxes-secret-reader in the namespace", ref.Name)
		}
		return "", err
	}
	v, ok := sec.Data[ref.Key]
	if !ok {
		return "", fmt.Errorf("Secret %s has no key %s", ref.Name, ref.Key)
	}
	return string(v), nil
}

// clearPart is what the pod's spec says of its HTTP credentials: their
// names and the version, never a secret.
func clearPart(b *fleetv1.PodBindings, version string) *podv1.PodHttpBindings {
	if b == nil || len(b.Http) == 0 {
		return nil
	}
	p := &podv1.PodHttpBindings{Version: version, Names: []string{}, InterceptHosts: interceptHosts(b), InterceptCaPems: []string{}}
	for _, h := range b.Http {
		if h.Mode == fleetv1.HttpBindingMode_HTTP_BINDING_MODE_NAME {
			p.Names = append(p.Names, h.Name)
		}
	}
	if p.InterceptHosts == nil {
		p.InterceptHosts = []string{}
	}
	if len(p.InterceptHosts) > 0 {
		for _, ca := range b.InterceptCas {
			p.InterceptCaPems = append(p.InterceptCaPems, ca.CertPem)
		}
	}
	return p
}

// pushCredentials gives a running pod its HTTP credentials' current
// version when it has another: a Secret rotated, a credential changed, a
// pod restored from a checkpoint older than both. The node then asks for them again.
func (r *Reconciler) pushCredentials(ctx context.Context, c podv1.PodServiceClient, s *sandboxv1.Sandbox) error {
	b, version, err := r.credentials(ctx, s)
	if err != nil {
		return err
	}
	if version == s.Status.CredentialsVersion {
		return nil
	}
	part := clearPart(b, version)
	if part == nil {
		part = &podv1.PodHttpBindings{}
	}
	if _, err := c.SetPodHttpBindings(ctx, &podv1.SetPodHttpBindingsRequest{PodId: s.Status.PodID, HttpBindings: part}); err != nil {
		return err
	}
	r.Log.Info("sandbox's credentials given", "namespace", s.Namespace, "name", s.Name, "version", version)
	return r.setStatus(ctx, s, func(st *sandboxv1.SandboxStatus) { st.CredentialsVersion = version })
}

// Credentials answers a node's IssuePodCredentials for a sandbox's pod:
// only for a pod that a sandbox's status places on the asking node, with
// the pod's certificate for the key of the request's signing request (ADR
// 0071) and its HTTP credentials sealed to the request's HPKE key (ADR
// 0014, ADR 0070). The node asks at every start, resume and restore, each
// with a new key, and again with the same key to renew the certificate at
// its renew_after: every certificate passes the same checks.
func (r *Reconciler) Credentials(ctx context.Context, node string, req *fleetv1.IssuePodCredentialsRequest) (*fleetv1.IssuePodCredentialsResponse, error) {
	id, err := podid.Parse(req.GetPodId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "bad pod_id")
	}
	if len(req.GetHpkePublicKey()) != 32 {
		return nil, status.Error(codes.InvalidArgument, "hpke_public_key must be 32 bytes of X25519")
	}
	var list sandboxv1.SandboxList
	if err := r.C.List(ctx, &list, client.MatchingFields{PodIDIndex: id.String()}); err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	if len(list.Items) != 1 {
		return nil, status.Errorf(codes.NotFound, "no sandbox has pod %s", id)
	}
	s := &list.Items[0]
	if s.Status.Node != node {
		r.Log.Warn("credentials refused: the pod is not the node's", "pod", id, "node", node, "placed", s.Status.Node)
		return nil, status.Errorf(codes.PermissionDenied, "pod %s is not placed on node %s", id, node)
	}
	switch s.Status.Phase {
	case sandboxv1.PhasePending, sandboxv1.PhaseRunning, sandboxv1.PhasePaused:
	default:
		return nil, status.Errorf(codes.PermissionDenied, "sandbox of pod %s is %s", id, s.Status.Phase)
	}
	if _, _, err := pki.CheckPodCSR(req.GetCsr(), keyTypeOf(s)); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	b, version, err := r.credentials(ctx, s)
	if err != nil {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	cert, err := r.issue(s, node, id, req.GetCsr())
	if err != nil {
		return nil, err
	}
	resp := &fleetv1.IssuePodCredentialsResponse{Certificate: cert}
	if b != nil {
		sealed, err := pki.Seal(req.GetHpkePublicKey(), id, b, version)
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		resp.Bindings = sealed
	}
	r.Log.Info("sandbox's credentials issued", "namespace", s.Namespace, "name", s.Name, "node", node,
		"credentials", len(b.GetHttp()), "version", version)
	return resp, nil
}

// issue makes the certificate of the sandbox's pod id for the key of csr
// (ADR 0071), and records it (ADR 0070).
func (r *Reconciler) issue(s *sandboxv1.Sandbox, node string, id podid.ID, csr []byte) (*fleetv1.Certificate, error) {
	td := r.Issuer.TrustDomain()
	identity := identityOf(s)
	spiffe := spiffeID(td, s.Namespace, identity)
	cert, leaf, err := r.Issuer.IssuePodOfKeyType(csr, keyTypeOf(s), spiffe, subject(td, id.String(), s.Namespace, identity), nil, certTTL)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "issue the pod's certificate: %v", err)
	}
	r.Records.Info("certificate", "kind", "certificate", "namespace", s.Namespace, "sandbox", s.Name, "uid", string(s.UID),
		"pod", id.String(), "node", node, "identity", spiffe, "serial", pki.Serial(leaf),
		"notAfter", leaf.NotAfter.UTC().Format(time.RFC3339))
	return cert, nil
}
