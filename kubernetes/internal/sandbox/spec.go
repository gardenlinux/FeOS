// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	podv1 "github.com/gardenlinux/feos/go/gen/feos/pod/v1"
	sandboxv1 "github.com/gardenlinux/feos/kubernetes/api/v1alpha1"
	v1 "github.com/google/go-containerregistry/pkg/v1"
)

// merge fills the fields the sandbox leaves out with the template's.
func merge(p, t *sandboxv1.SandboxParameters) *sandboxv1.SandboxParameters {
	t = t.DeepCopy()
	if p.Image != "" {
		t.Image = p.Image
	}
	if p.ImagePullSecrets != nil {
		t.ImagePullSecrets = p.ImagePullSecrets
	}
	if p.Resources != nil {
		if t.Resources == nil {
			t.Resources = &sandboxv1.Resources{}
		}
		if p.Resources.CPU != 0 {
			t.Resources.CPU = p.Resources.CPU
		}
		if p.Resources.Memory != nil {
			t.Resources.Memory = p.Resources.Memory
		}
		if p.Resources.Disk != nil {
			t.Resources.Disk = p.Resources.Disk
		}
	}
	if p.Workdir != "" {
		t.Workdir = p.Workdir
	}
	if p.Env != nil {
		t.Env = p.Env
	}
	if p.Command != nil {
		t.Command = p.Command
	}
	if p.Egress != nil {
		t.Egress = p.Egress
	}
	if p.Credentials != nil {
		t.Credentials = p.Credentials
	}
	if p.Identity != "" {
		t.Identity = p.Identity
	}
	if p.Ports != nil {
		t.Ports = p.Ports
	}
	if p.ExposeByCall != "" {
		t.ExposeByCall = p.ExposeByCall
	}
	if p.Idle != nil {
		if t.Idle == nil {
			t.Idle = &sandboxv1.Idle{}
		}
		if p.Idle.PauseAfter != nil {
			t.Idle.PauseAfter = p.Idle.PauseAfter
		}
		if p.Idle.HibernateAfter != nil {
			t.Idle.HibernateAfter = p.Idle.HibernateAfter
		}
		if p.Idle.ExpireAfter != nil {
			t.Idle.ExpireAfter = p.Idle.ExpireAfter
		}
	}
	return t
}

// defaults: 2 vCPUs, 2 GiB, the guest's own disk size.
func defaults(p *sandboxv1.SandboxParameters) {
	if p.Resources == nil {
		p.Resources = &sandboxv1.Resources{}
	}
	if p.Resources.CPU == 0 {
		p.Resources.CPU = 2
	}
	if p.Resources.Memory == nil {
		q := resource.MustParse("2Gi")
		p.Resources.Memory = &q
	}
}

var errImageRefused = errors.New("image refused")

// maxPullers bounds the registry clients kept, one per credentials: a
// cluster has few, and more start the set anew.
const maxPullers = 256

// pullers keep a registry client per credentials, which keeps the token
// those credentials got per repository. A sandbox's question to the
// registry (ADR 0070) is then one request, the manifest's, where it was
// three, one round trip each: the challenge, the token and the manifest.
// The registry still answers every sandbox's question; a token whose
// credentials it no longer takes still works until it expires, and the
// client asks for a new one when the registry refuses the old one.
type pullers struct {
	mu sync.Mutex
	m  map[[sha256.Size]byte]*remote.Puller
}

func (ps *pullers) get(auth authn.Authenticator) (*remote.Puller, error) {
	cfg, err := auth.Authorization()
	if err != nil {
		return nil, err
	}
	b, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	key := sha256.Sum256(b)
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if p, ok := ps.m[key]; ok {
		return p, nil
	}
	if ps.m == nil || len(ps.m) >= maxPullers {
		ps.m = map[[sha256.Size]byte]*remote.Puller{}
	}
	p, err := remote.NewPuller(remote.WithAuth(auth), remote.WithPlatform(v1.Platform{OS: "linux", Architecture: "amd64"}))
	if err != nil {
		return nil, err
	}
	ps.m[key] = p
	return p, nil
}

// resolveImage returns the image's reference by the digest of its
// linux/amd64 manifest, its registry spelled as FeOS pulls it, as the
// puller's credentials see it.
func resolveImage(ctx context.Context, puller *remote.Puller, image string) (string, error) {
	ref, err := name.ParseReference(image)
	if err != nil {
		return "", fmt.Errorf("%w: %v", errImageRefused, err)
	}
	desc, err := puller.Get(ctx, ref)
	if err != nil {
		var te *transport.Error
		if errors.As(err, &te) && (te.StatusCode == 401 || te.StatusCode == 403 || te.StatusCode == 404) {
			return "", fmt.Errorf("%w: %s: %v", errImageRefused, image, err)
		}
		return "", err
	}
	digest := desc.Digest
	if desc.MediaType.IsIndex() {
		idx, err := desc.ImageIndex()
		if err != nil {
			return "", err
		}
		m, err := idx.IndexManifest()
		if err != nil {
			return "", err
		}
		found := false
		for _, d := range m.Manifests {
			if d.Platform != nil && d.Platform.OS == "linux" && d.Platform.Architecture == "amd64" {
				digest, found = d.Digest, true
				break
			}
		}
		if !found {
			return "", fmt.Errorf("%w: %s has no linux/amd64 image", errImageRefused, image)
		}
	}
	reg := ref.Context().RegistryStr()
	if reg == name.DefaultRegistry {
		reg = "docker.io"
	}
	return reg + "/" + ref.Context().RepositoryStr() + "@" + digest.String(), nil
}

// createRequest is the pod of a sandbox: one container "main" that sleeps
// unless the sandbox has a command, and is called (ADR 0004). The pod
// runs with the identity id (ADR 0071), with a key of the type the
// sandbox was made with: its node asks for its certificate before the
// container starts, and the container has FeID's socket.
func createRequest(s *sandboxv1.Sandbox, http *podv1.PodHttpBindings, clusterDomain, id string) *podv1.CreatePodRequest {
	p := s.Status.Resolved
	var keyType podv1.IdentityKeyType
	if id != "" {
		keyType = keyTypeOf(s)
	}
	res := &podv1.Resources{Vcpus: uint32(p.Resources.CPU)}
	if p.Resources.Memory != nil {
		res.MemoryMib = uint64(p.Resources.Memory.Value() >> 20)
	}
	if p.Resources.Disk != nil {
		res.DiskGib = uint32(p.Resources.Disk.Value() >> 30)
	}
	cmd := p.Command
	if len(cmd) == 0 {
		cmd = []string{"sleep", "infinity"}
	}
	var env map[string]string
	if len(p.Env) > 0 {
		env = map[string]string{}
		for _, e := range p.Env {
			env[e.Name] = e.Value
		}
	}
	return &podv1.CreatePodRequest{
		PodId: s.Status.PodID,
		Spec: &podv1.PodSpec{
			Resources:       res,
			Containers:      []*podv1.ContainerSpec{{Name: "main", ImageRef: s.Status.Image, Command: cmd, Env: env}},
			Network:         network(s.Status.Image, p.Egress, securityGroups(s), clusterDomain),
			HttpBindings:    http,
			Identity:        id,
			IdentityKeyType: keyType,
			Labels: map[string]string{
				"sandbox.namespace": s.Namespace, "sandbox.name": s.Name, "sandbox.uid": s.Status.Incarnation,
			},
		},
		LogLabels: logLabels(s),
	}
}

// network is a sandbox's egress as FeOS's pod network: left out, the
// internet; domains, by the node's resolver, with the image's registry,
// which the guest pulls from (ADR 0012), and the names under the
// cluster's domain, which resolve in every sandbox while their addresses
// stay denied (ADR 0070).
func network(image string, e *sandboxv1.Egress, groups []string, clusterDomain string) *podv1.PodNetwork {
	if !restricted(e) {
		return nil
	}
	domains := registryHosts(image)
	if clusterDomain != "" {
		domains = append(domains, "*."+clusterDomain)
	}
	if !e.None {
		domains = append(domains, e.Domains...)
	}
	sort.Strings(domains)
	return &podv1.PodNetwork{RestrictEgressNames: true, EgressDomains: slices.Compact(domains), SecurityGroups: groups}
}

func registryHosts(image string) []string {
	host, _, _ := strings.Cut(image, "/")
	switch host {
	case "docker.io":
		return []string{"*.docker.com", "*.docker.io", "*.r2.cloudflarestorage.com", "docker.io"}
	case "ghcr.io":
		return []string{"*.githubusercontent.com", "ghcr.io"}
	}
	return []string{host}
}

// usable reports whether a node can take a sandbox now: connected,
// reporting, not draining.
func (r *Reconciler) usable(node string) bool {
	if node == "" || !r.Conns.Connected(node) || r.draining(context.Background(), node) {
		return false
	}
	return !r.Fleet.Silent(node, 45*time.Second)
}

// draining reports whether a node is cordoned (ADR 0070).
func (r *Reconciler) draining(ctx context.Context, node string) bool {
	var n sandboxv1.SandboxNode
	if err := r.C.Get(ctx, client.ObjectKey{Name: node}, &n); err != nil {
		return false
	}
	return n.Status.Draining
}

// share is the part of a node's memory that sandboxes may book.
const share = 0.6

// place picks the node with the most memory left that the sandbox fits:
// the sum of what the sandboxes on it have, against its share (ADR 0070:
// the leader books, so no lock is needed). The sandboxes are read from the
// API, not from the cache: the placement a moment before wrote its
// sandbox's status, which the cache may not hold yet, and that room would
// be booked twice.
func (r *Reconciler) place(ctx context.Context, s *sandboxv1.Sandbox) (string, error) {
	var nodes sandboxv1.SandboxNodeList
	if err := r.C.List(ctx, &nodes); err != nil {
		return "", err
	}
	var all sandboxv1.SandboxList
	if err := r.API.List(ctx, &all); err != nil {
		return "", err
	}
	booked := map[string]int64{}
	for _, o := range all.Items {
		switch o.Status.Phase {
		case sandboxv1.PhasePending, sandboxv1.PhaseRunning, sandboxv1.PhasePaused:
			if o.Status.Resolved != nil && o.Status.Resolved.Resources.Memory != nil && o.UID != s.UID {
				booked[o.Status.Node] += o.Status.Resolved.Resources.Memory.Value()
			}
		}
	}
	need := s.Status.Resolved.Resources.Memory.Value()
	best, bestFree := "", int64(-1)
	for _, n := range nodes.Items {
		if !r.usable(n.Name) {
			continue
		}
		if ck := s.Status.Checkpoint; ck != nil && ck.ObjectStore != "" && n.Status.ObjectStore != ck.ObjectStore {
			continue
		}
		free := int64(float64(n.Status.MemoryBytes)*share) - booked[n.Name]
		if free >= need && free > bestFree {
			best, bestFree = n.Name, free
		}
	}
	if best == "" {
		return "", fmt.Errorf("no node has %s of memory left", resource.NewQuantity(need, resource.BinarySI))
	}
	return best, nil
}

// keyed is a lock per sandbox.
type keyed struct {
	mu sync.Mutex
	m  map[types.NamespacedName]*sync.Mutex
}

func (k *keyed) lock(key types.NamespacedName) func() {
	k.mu.Lock()
	if k.m == nil {
		k.m = map[types.NamespacedName]*sync.Mutex{}
	}
	l, ok := k.m[key]
	if !ok {
		l = &sync.Mutex{}
		k.m[key] = l
	}
	k.mu.Unlock()
	l.Lock()
	return l.Unlock
}

var _ = client.ObjectKey{}
