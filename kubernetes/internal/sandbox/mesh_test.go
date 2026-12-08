// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"crypto/ecdh"
	"crypto/hpke"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"log/slog"
	"math/big"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	fleetv1 "github.com/gardenlinux/feos/go/gen/feos/fleet/v1"
	podv1 "github.com/gardenlinux/feos/go/gen/feos/pod/v1"
	"github.com/gardenlinux/feos/go/pki"
	"github.com/gardenlinux/feos/go/podid"
	sandboxv1 "github.com/gardenlinux/feos/kubernetes/api/v1alpha1"
	"github.com/gardenlinux/feos/kubernetes/internal/peers"
)

const meshID = "spiffe://cluster.local/ns/mesh-demo/sa/mesh-demo"

// meshRootPEM is a root of a mesh's workloads, as the installation is
// given it: RSA 2048, as Istio's own CA makes it.
func meshRootPEM(t *testing.T, name string) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func meshService(clusterIP string) *corev1.Service {
	return &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "mesh-demo", Name: "mesh-demo"},
		Spec: corev1.ServiceSpec{ClusterIP: clusterIP, Ports: []corev1.ServicePort{{Name: "http", Port: 80}}}}
}

func meshCredential() *sandboxv1.HTTPCredential {
	return &sandboxv1.HTTPCredential{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "mesh-demo"},
		Spec: sandboxv1.HTTPCredentialSpec{
			Service: &sandboxv1.ServiceRef{Namespace: "mesh-demo", Name: "mesh-demo", Port: 80},
			Mode:    "Name", Paths: []string{"/whoami"},
			Auth: sandboxv1.HTTPAuth{Identity: &sandboxv1.IdentityAuth{ServerIDs: []string{meshID}}},
		}}
}

// meshReconciler is a reconciler with a running sandbox that names the
// credential mesh-demo, the objects given, and the mesh's roots in the
// ConfigMap istio-system/istio-ca-root-cert unless roots is empty.
func meshReconciler(t *testing.T, roots string, objs ...client.Object) (*Reconciler, *sandboxv1.Sandbox) {
	t.Helper()
	r := testReconciler(t, testIssuer(t))
	s := placedSandbox("box-1", "node-a", sandboxv1.PhaseRunning, "agent")
	s.Status.Resolved.Credentials = []string{"mesh-demo"}
	objs = append(objs, s)
	if roots != "" {
		objs = append(objs, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "istio-system", Name: "istio-ca-root-cert"},
			Data: map[string]string{"root-cert.pem": roots}})
	}
	r.C = testClient(t, objs...)
	r.API = r.C
	r.PeerRoots = &peers.Roots{C: r.C, Ref: peers.Ref{Namespace: "istio-system", Name: "istio-ca-root-cert", Key: "root-cert.pem"},
		Log: slog.New(slog.DiscardHandler)}
	return r, s
}

// A credential with a service becomes a binding with the pod's identity:
// the Service's cluster address to dial, its name to send, the mesh's
// roots and the IDs to verify by, and nothing sealed beside.
func TestAMeshCredentialIsABindingWithTheIdentity(t *testing.T) {
	roots := meshRootPEM(t, "mesh")
	r, s := meshReconciler(t, roots, meshService("172.20.12.34"), meshCredential())
	b, version, err := r.credentials(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	if len(b.GetHttp()) != 1 || version == "" {
		t.Fatalf("%v %q", b, version)
	}
	hb := b.Http[0]
	if hb.Name != "mesh-demo" || hb.Upstream != "https://mesh-demo.mesh-demo.svc:80" || hb.CaPem != "" ||
		hb.Mode != fleetv1.HttpBindingMode_HTTP_BINDING_MODE_NAME || len(hb.PathPrefixes) != 1 {
		t.Fatalf("binding %v", hb)
	}
	id := hb.GetPodIdentity()
	if id == nil {
		t.Fatalf("credential %T", hb.Credential)
	}
	if id.RootsPem != roots || len(id.ServerIds) != 1 || id.ServerIds[0] != meshID ||
		id.Address != "172.20.12.34:80" || id.ServerName != "mesh-demo.mesh-demo.svc" || len(id.Alpn) != 0 {
		t.Fatalf("pod identity %v", id)
	}
	if p := clearPart(b, version); len(p.Names) != 1 || p.Names[0] != "mesh-demo" || p.Version != version {
		t.Fatalf("the pod's spec says %v", p)
	}

	// The node gets it sealed to the run's key, with the certificate.
	priv, err := hpke.DHKEM(ecdh.X25519()).GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	resp, err := r.Credentials(context.Background(), "node-a", &fleetv1.IssuePodCredentialsRequest{
		PodId: s.Status.PodID, Csr: testCSR(t), HpkePublicKey: priv.PublicKey().Bytes()})
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := podid.Parse(s.Status.PodID)
	opened, err := pki.Open(priv, pid, resp.GetBindings())
	if err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(opened, b) {
		t.Fatalf("opened %v, want %v", opened, b)
	}
}

// An IPv6 cluster address is dialed in brackets; port 443 is left out of
// the upstream.
func TestAMeshCredentialOnIPv6And443(t *testing.T) {
	svc := meshService("fd00:10:96::1a")
	svc.Spec.Ports = []corev1.ServicePort{{Name: "https", Port: 443}}
	c := meshCredential()
	c.Spec.Service.Port = 443
	r, s := meshReconciler(t, meshRootPEM(t, "mesh"), svc, c)
	b, _, err := r.credentials(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	if hb := b.Http[0]; hb.Upstream != "https://mesh-demo.mesh-demo.svc" || hb.GetPodIdentity().Address != "[fd00:10:96::1a]:443" {
		t.Fatalf("binding %v", hb)
	}
}

// A credential with a service is not served without the mesh's roots,
// without a Service, without a cluster address or without the port; the
// node then gets no certificate either, as for a Secret that is missing.
func TestAMeshCredentialNotServed(t *testing.T) {
	roots := meshRootPEM(t, "mesh")
	noPort := meshService("172.20.12.34")
	noPort.Spec.Ports[0].Port = 8080
	for _, c := range []struct {
		name  string
		roots string
		objs  []client.Object
		want  string
	}{
		{"no roots", "", []client.Object{meshService("172.20.12.34"), meshCredential()}, "istio-ca-root-cert"},
		{"no Service", roots, []client.Object{meshCredential()}, "no Service mesh-demo/mesh-demo"},
		{"headless", roots, []client.Object{meshService(corev1.ClusterIPNone), meshCredential()}, "has no cluster address"},
		{"no port", roots, []client.Object{noPort, meshCredential()}, "has no port 80"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, s := meshReconciler(t, c.roots, c.objs...)
			_, _, err := r.credentials(context.Background(), s)
			if !errors.Is(err, errCredentials) || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("%v, want %q", err, c.want)
			}
			_, err = r.Credentials(context.Background(), "node-a", &fleetv1.IssuePodCredentialsRequest{
				PodId: s.Status.PodID, Csr: testCSR(t), HpkePublicKey: make([]byte, 32)})
			if status.Code(err) != codes.FailedPrecondition {
				t.Fatalf("the node's request: %v", err)
			}
		})
	}

	// An installation given no roots at all.
	r, s := meshReconciler(t, roots, meshService("172.20.12.34"), meshCredential())
	r.PeerRoots = nil
	if _, _, err := r.credentials(context.Background(), s); !errors.Is(err, errCredentials) || !strings.Contains(err.Error(), "--peer-roots") {
		t.Fatalf("without --peer-roots: %v", err)
	}
}

// What the CRD refuses is refused again where it is served: a credential
// written before its rules, or past them.
func TestAMeshCredentialOutsideTheRules(t *testing.T) {
	for name, edit := range map[string]func(*sandboxv1.HTTPCredential){
		"identity without service": func(c *sandboxv1.HTTPCredential) {
			c.Spec.Service, c.Spec.Upstream = nil, "https://api.example"
		},
		"service without identity": func(c *sandboxv1.HTTPCredential) {
			c.Spec.Auth = sandboxv1.HTTPAuth{Bearer: &sandboxv1.SecretKeySelector{Name: "t", Key: "t"}}
		},
		"no serverIDs": func(c *sandboxv1.HTTPCredential) { c.Spec.Auth.Identity.ServerIDs = nil },
		"intercept":    func(c *sandboxv1.HTTPCredential) { c.Spec.Mode = "Intercept" },
		"caPEM":        func(c *sandboxv1.HTTPCredential) { c.Spec.CAPEM = "x" },
	} {
		c := meshCredential()
		edit(c)
		r, s := meshReconciler(t, meshRootPEM(t, "mesh"), meshService("172.20.12.34"), c)
		if _, _, err := r.credentials(context.Background(), s); !errors.Is(err, errCredentials) {
			t.Errorf("%s: served", name)
		}
	}
}

// fakePods is a node's pod service that takes a sandbox's new version of
// its credentials.
type fakePods struct {
	podv1.PodServiceClient
	set []*podv1.PodHttpBindings
}

func (f *fakePods) SetPodHttpBindings(_ context.Context, req *podv1.SetPodHttpBindingsRequest, _ ...grpc.CallOption) (*podv1.SetPodHttpBindingsResponse, error) {
	f.set = append(f.set, req.GetHttpBindings())
	return &podv1.SetPodHttpBindingsResponse{}, nil
}

// A Service that gets another cluster address, and roots that change, are
// a new version for a running sandbox, which its node then asks for
// again; nothing changed is no version.
func TestAMeshCredentialIsSealedAgain(t *testing.T) {
	r, s := meshReconciler(t, meshRootPEM(t, "old"), meshService("172.20.12.34"), meshCredential())
	ctx := context.Background()
	pods := &fakePods{}
	get := func() *sandboxv1.Sandbox {
		var got sandboxv1.Sandbox
		if err := r.C.Get(ctx, client.ObjectKeyFromObject(s), &got); err != nil {
			t.Fatal(err)
		}
		return &got
	}
	push := func(step string, want int) string {
		t.Helper()
		if err := r.pushCredentials(ctx, pods, get()); err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		if len(pods.set) != want {
			t.Fatalf("%s: %d versions given, want %d", step, len(pods.set), want)
		}
		v := get().Status.CredentialsVersion
		if v != pods.set[len(pods.set)-1].GetVersion() {
			t.Fatalf("%s: the status has version %q", step, v)
		}
		return v
	}
	v1 := push("first", 1)
	push("unchanged", 1)

	var svc corev1.Service
	if err := r.C.Get(ctx, client.ObjectKey{Namespace: "mesh-demo", Name: "mesh-demo"}, &svc); err != nil {
		t.Fatal(err)
	}
	svc.Spec.ClusterIP = "172.20.99.1"
	if err := r.C.Update(ctx, &svc); err != nil {
		t.Fatal(err)
	}
	v2 := push("the Service changed", 2)

	var cm corev1.ConfigMap
	if err := r.C.Get(ctx, client.ObjectKey{Namespace: "istio-system", Name: "istio-ca-root-cert"}, &cm); err != nil {
		t.Fatal(err)
	}
	cm.Data["root-cert.pem"] += meshRootPEM(t, "new")
	if err := r.C.Update(ctx, &cm); err != nil {
		t.Fatal(err)
	}
	v3 := push("the roots changed", 3)
	if v1 == v2 || v2 == v3 || v1 == v3 {
		t.Fatalf("versions %s %s %s", v1, v2, v3)
	}
	b, _, err := r.credentials(ctx, get())
	if err != nil {
		t.Fatal(err)
	}
	if id := b.Http[0].GetPodIdentity(); id.Address != "172.20.99.1:80" || id.RootsPem != cm.Data["root-cert.pem"] {
		t.Fatalf("sealed again with %v", id)
	}
}
