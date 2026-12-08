// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sandboxv1 "github.com/gardenlinux/feos/kubernetes/api/v1alpha1"
)

// fakeRegistry is a registry of one image, team/app:1, behind a Bearer
// challenge, that counts the requests it gets by kind.
type fakeRegistry struct {
	*httptest.Server
	mu   sync.Mutex
	seen map[string]int
}

func newRegistry(t *testing.T) *fakeRegistry {
	r := &fakeRegistry{seen: map[string]int{}}
	const manifest = `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json",` +
		`"config":{"mediaType":"application/vnd.oci.image.config.v1+json","size":2,"digest":"sha256:44136fa355b3678a1146ad16f7e8649e94fb4fc21fe77e8310c060f61caaff8a"},"layers":[]}`
	r.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		count := func(kind string) {
			r.mu.Lock()
			r.seen[kind]++
			r.mu.Unlock()
		}
		switch {
		case q.URL.Path == "/token":
			count("token")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"token":"t"}`))
		case q.Header.Get("Authorization") != "Bearer t":
			count("challenge")
			w.Header().Set("WWW-Authenticate", `Bearer realm="`+r.URL+`/token",service="test"`)
			w.WriteHeader(http.StatusUnauthorized)
		case q.URL.Path == "/v2/team/app/manifests/1":
			count("manifest")
			w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
			_, _ = w.Write([]byte(manifest))
		default:
			count("other")
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(r.Close)
	return r
}

func (r *fakeRegistry) image() string { return strings.TrimPrefix(r.URL, "http://") + "/team/app:1" }

func (r *fakeRegistry) counts() map[string]int {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := map[string]int{}
	for k, v := range r.seen {
		out[k] = v
	}
	return out
}

// A sandbox's question to the registry is the manifest's request alone
// once the credentials have their token: the challenge and the token are
// not asked again.
func TestTheRegistryIsAskedOnceASandboxWithAToken(t *testing.T) {
	reg := newRegistry(t)
	var ps pullers
	for i := 0; i < 3; i++ {
		p, err := ps.get(authn.Anonymous)
		if err != nil {
			t.Fatal(err)
		}
		got, err := resolveImage(context.Background(), p, reg.image())
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(got, "/team/app@sha256:") {
			t.Fatalf("resolved to %s", got)
		}
	}
	if got := reg.counts(); got["manifest"] != 3 || got["token"] != 1 || got["challenge"] != 1 {
		t.Fatalf("three sandboxes asked %v; want the manifest three times, the challenge and the token once", got)
	}
	other, err := ps.get(&authn.Basic{Username: "u", Password: "p"})
	if err != nil {
		t.Fatal(err)
	}
	if anon, _ := ps.get(authn.Anonymous); other == anon {
		t.Fatal("other credentials share the anonymous client")
	}
}

// A sandbox the cache shows unresolved, which the API has resolved a
// moment ago, is not resolved again: the registry is not asked, and the
// pod it was given stays its pod.
func TestAResolveIsNotRepeatedOnAStaleCache(t *testing.T) {
	reg := newRegistry(t)
	resolved := placedSandbox("box-1", "", sandboxv1.PhasePending, "")
	resolved.Spec.Image = reg.image()
	resolved.Finalizers = []string{Finalizer}
	stale := resolved.DeepCopy()
	stale.Status = sandboxv1.SandboxStatus{}

	r := testReconciler(t, nil)
	r.C = testClient(t, stale)
	r.API = testClient(t, resolved)
	r.Conns = connected{}
	key := types.NamespacedName{Namespace: "team-a", Name: "box-1"}
	_, _ = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})

	if got := reg.counts(); len(got) != 0 {
		t.Fatalf("the registry was asked %v for a sandbox the API has resolved", got)
	}
	var now sandboxv1.Sandbox
	if err := r.API.Get(context.Background(), client.ObjectKey(key), &now); err != nil {
		t.Fatal(err)
	}
	if now.Status.PodID != resolved.Status.PodID {
		t.Fatalf("the sandbox's pod became %s, was %s", now.Status.PodID, resolved.Status.PodID)
	}
}
