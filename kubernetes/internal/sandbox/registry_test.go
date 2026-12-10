// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
	anonymous, err := credentialsKey(authn.Anonymous)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		p, err := ps.get(anonymous, authn.Anonymous)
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
	basic := &authn.Basic{Username: "u", Password: "p"}
	key, err := credentialsKey(basic)
	if err != nil {
		t.Fatal(err)
	}
	other, err := ps.get(key, basic)
	if err != nil {
		t.Fatal(err)
	}
	if anon, _ := ps.get(anonymous, authn.Anonymous); other == anon {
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

// A sandbox whose question the registry answered a moment ago asks
// nothing: the same image, named the same, with the same credentials.
// Other credentials ask anew, and so does a question the registry
// refused.
func TestARecentAnswerIsNotAskedAgain(t *testing.T) {
	reg := newRegistry(t)
	pullSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "pull"},
		Type:       corev1.SecretTypeDockerConfigJson,
		Data: map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"auths":{"` +
			strings.TrimPrefix(reg.URL, "http://") + `":{"username":"u","password":"p"}}}`)},
	}
	unresolved := func(name, image string, secrets ...string) *sandboxv1.Sandbox {
		s := &sandboxv1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: name, UID: types.UID("uid-" + name),
				Finalizers: []string{Finalizer}},
			Spec: sandboxv1.SandboxSpec{Image: image},
		}
		for _, n := range secrets {
			s.Spec.ImagePullSecrets = append(s.Spec.ImagePullSecrets, corev1.LocalObjectReference{Name: n})
		}
		return s
	}
	missing := strings.TrimSuffix(reg.image(), ":1") + ":2"
	boxes := []*sandboxv1.Sandbox{
		unresolved("box-1", reg.image()),
		unresolved("box-2", reg.image()),
		unresolved("box-3", reg.image(), "pull"),
		unresolved("box-4", reg.image(), "pull"),
		unresolved("box-5", missing),
		unresolved("box-6", missing),
	}
	objs := []client.Object{pullSecret}
	for _, s := range boxes {
		objs = append(objs, s)
	}
	r := testReconciler(t, testIssuer(t))
	r.C = testClient(t, objs...)
	r.API = r.C
	r.Conns = connected{}
	for _, s := range boxes {
		_, _ = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(s)})
	}

	if got := reg.counts(); got["manifest"] != 2 || got["other"] != 2 {
		t.Fatalf("six sandboxes asked %v; want the manifest twice, once per credentials, and the refused image twice", got)
	}
	for _, s := range boxes {
		var now sandboxv1.Sandbox
		if err := r.API.Get(context.Background(), client.ObjectKeyFromObject(s), &now); err != nil {
			t.Fatal(err)
		}
		resolved := strings.Contains(now.Status.Image, "/team/app@sha256:")
		if want := s.Spec.Image != missing; resolved != want {
			t.Fatalf("%s resolved to %q, phase %s", s.Name, now.Status.Image, now.Status.Phase)
		}
	}
}

// An answer is kept for answerTTL, for its own question alone.
func TestAnAnswerExpires(t *testing.T) {
	var a answers
	t0 := time.Now()
	q := question{credentials: [32]byte{1}, image: "team/app:1"}
	a.put(q, "team/app@sha256:1", t0, t0)
	if d, ok := a.get(q, t0.Add(answerTTL-time.Second)); !ok || d != "team/app@sha256:1" {
		t.Fatalf("a fresh answer is %q, %v", d, ok)
	}
	if _, ok := a.get(q, t0.Add(answerTTL)); ok {
		t.Fatal("an answer is kept past answerTTL")
	}
	if _, ok := a.get(question{credentials: [32]byte{2}, image: q.image}, t0); ok {
		t.Fatal("other credentials get the answer")
	}
	if _, ok := a.get(question{credentials: q.credentials, image: "team/app:2"}, t0); ok {
		t.Fatal("another tag gets the answer")
	}

	// Past maxAnswers the expired answers go, and the fresh stay.
	var full answers
	for i := 0; i < maxAnswers-1; i++ {
		full.put(question{image: fmt.Sprint(i)}, "d", t0, t0)
	}
	later := t0.Add(answerTTL)
	full.put(question{image: "fresh"}, "d", later, later)
	full.put(question{image: "fresher"}, "d", later, later)
	if _, ok := full.get(question{image: "fresh"}, later); !ok || len(full.m) != 2 {
		t.Fatalf("past maxAnswers %d answers are kept", len(full.m))
	}
}
