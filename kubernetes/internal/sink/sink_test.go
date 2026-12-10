// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sink

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	authnv1 "k8s.io/api/authentication/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"

	"github.com/gardenlinux/feos/go/pki"
)

func testIssuer(t *testing.T) *pki.Issuer {
	t.Helper()
	dir := t.TempDir()
	if err := pki.InitCA(pki.InitCAOptions{RootDir: filepath.Join(dir, "root"), Dir: filepath.Join(dir, "issuer"),
		TrustDomain: "sandboxes.test", ControlPlaneDomain: "feos-system.svc", DNSDomains: []string{"svc"}}); err != nil {
		t.Fatal(err)
	}
	iss, err := pki.LoadIssuer(filepath.Join(dir, "issuer"), "sandboxes.test")
	if err != nil {
		t.Fatal(err)
	}
	return iss
}

// testCerts is the handler for infra/log-shipper over a cluster whose
// token review knows the tokens of reviews: a token to its user, for the
// audiences the token was minted for.
func testCerts(t *testing.T, reviews map[string]authnv1.TokenReviewStatus) (*httptest.Server, *pki.Issuer, *int) {
	t.Helper()
	kc := kubefake.NewClientset()
	asked := 0
	kc.PrependReactor("create", "tokenreviews", func(a ktesting.Action) (bool, runtime.Object, error) {
		asked++
		tr := a.(ktesting.CreateAction).GetObject().(*authnv1.TokenReview)
		st, ok := reviews[tr.Spec.Token]
		if ok {
			var aud []string
			for _, want := range tr.Spec.Audiences {
				for _, has := range st.Audiences {
					if want == has {
						aud = append(aud, want)
					}
				}
			}
			ok = len(aud) > 0
			st.Audiences = aud
		}
		if !ok {
			st = authnv1.TokenReviewStatus{}
		}
		st.Authenticated = ok
		tr.Status = st
		return true, tr, nil
	})
	iss := testIssuer(t)
	c := NewCerts(kc, iss, "infra", "log-shipper", slog.New(slog.NewTextHandler(io.Discard, nil)))
	mux := http.NewServeMux()
	mux.Handle("POST "+Path, c)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, iss, &asked
}

func sinkUser(name string, aud ...string) authnv1.TokenReviewStatus {
	return authnv1.TokenReviewStatus{User: authnv1.UserInfo{Username: "system:serviceaccount:infra:" + name}, Audiences: aud}
}

func csrPEM(t *testing.T) (*ecdsa.PrivateKey, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := pki.CreateCSR(key, "log-shipper")
	if err != nil {
		t.Fatal(err)
	}
	return key, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}))
}

func ask(t *testing.T, srv *httptest.Server, token, body string) (int, []byte) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, srv.URL+Path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func certsOf(t *testing.T, text string) []*x509.Certificate {
	t.Helper()
	var out []*x509.Certificate
	rest := []byte(text)
	for {
		var b *pem.Block
		b, rest = pem.Decode(rest)
		if b == nil {
			return out
		}
		c, err := x509.ParseCertificate(b.Bytes)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, c)
	}
}

func TestTheSinkGetsItsCertificate(t *testing.T) {
	srv, iss, _ := testCerts(t, map[string]authnv1.TokenReviewStatus{"good": sinkUser("log-shipper", Audience)})
	key, csr := csrPEM(t)
	body, _ := json.Marshal(map[string]string{"csr": csr})
	code, b := ask(t, srv, "good", string(body))
	if code != http.StatusOK {
		t.Fatalf("%d %s", code, b)
	}
	var a Answer
	if err := json.Unmarshal(b, &a); err != nil {
		t.Fatal(err)
	}
	chain, roots := certsOf(t, a.Certificate), certsOf(t, a.Bundle)
	if len(chain) != 2 || len(roots) == 0 {
		t.Fatalf("chain of %d, bundle of %d: want leaf and issuer, and the roots", len(chain), len(roots))
	}
	leaf := chain[0]
	if len(leaf.URIs) != 1 || leaf.URIs[0].String() != "spiffe://sandboxes.test/sink/log-shipper" {
		t.Fatalf("URIs %v", leaf.URIs)
	}
	if len(leaf.DNSNames) != 0 || len(leaf.IPAddresses) != 0 {
		t.Fatalf("names %v %v: a node checks the sink by its URI and refuses an address", leaf.DNSNames, leaf.IPAddresses)
	}
	if !leaf.PublicKey.(*ecdsa.PublicKey).Equal(&key.PublicKey) {
		t.Fatal("the certificate is not of the key asked for")
	}
	pool := x509.NewCertPool()
	for _, r := range roots {
		pool.AddCert(r)
	}
	inter := x509.NewCertPool()
	inter.AddCert(chain[1])
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: pool, Intermediates: inter,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}); err != nil {
		t.Fatalf("does not verify to the bundle for a server: %v", err)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: pool, Intermediates: inter,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err == nil {
		t.Fatal("a sink's certificate is good for a client too")
	}
	// The bundle is the one the nodes' certificates verify to.
	if got, want := len(roots), len(iss.BundleDER()); got != want {
		t.Fatalf("bundle of %d, the issuer's of %d", got, want)
	}
	na, err := time.Parse(time.RFC3339, a.NotAfter)
	if err != nil || na.Sub(leaf.NotAfter).Abs() > time.Second || time.Until(na) > TTL+time.Minute {
		t.Fatalf("notAfter %q, leaf %v", a.NotAfter, leaf.NotAfter)
	}
}

func TestOnlyTheSinksTokenGetsTheCertificate(t *testing.T) {
	srv, _, asked := testCerts(t, map[string]authnv1.TokenReviewStatus{
		"good":         sinkUser("log-shipper", Audience),
		"other-sa":     sinkUser("fluent-bit", Audience),
		"sandbox-api":  sinkUser("log-shipper", "sandbox.feos.neonephos.org"),
		"no-audiences": sinkUser("log-shipper"),
	})
	_, csr := csrPEM(t)
	body, _ := json.Marshal(map[string]string{"csr": csr})
	for _, tc := range []struct {
		token, body string
		want        int
	}{
		{"", string(body), http.StatusUnauthorized},
		{"unknown", string(body), http.StatusUnauthorized},
		// A token for the sandbox API's audience is not one for the sink's.
		{"sandbox-api", string(body), http.StatusUnauthorized},
		{"no-audiences", string(body), http.StatusUnauthorized},
		{"other-sa", string(body), http.StatusForbidden},
		{"good", `{"csr": "not PEM"}`, http.StatusBadRequest},
		{"good", `not JSON`, http.StatusBadRequest},
		{"good", `{"csr": "` + strings.ReplaceAll(string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST",
			Bytes: []byte("garbage")})), "\n", `\n`) + `"}`, http.StatusBadRequest},
		{"good", string(body), http.StatusOK},
	} {
		if code, b := ask(t, srv, tc.token, tc.body); code != tc.want {
			t.Errorf("token %q, body %.40q: %d %s, want %d", tc.token, tc.body, code, b, tc.want)
		}
	}
	if *asked == 0 {
		t.Fatal("the cluster reviewed no token")
	}
}

func TestTheCertificatesAreRateLimited(t *testing.T) {
	srv, _, _ := testCerts(t, map[string]authnv1.TokenReviewStatus{"good": sinkUser("log-shipper", Audience)})
	_, csr := csrPEM(t)
	body, _ := json.Marshal(map[string]string{"csr": csr})
	for i := range 10 {
		if code, b := ask(t, srv, "good", string(body)); code != http.StatusOK {
			t.Fatalf("certificate %d: %d %s", i+1, code, b)
		}
	}
	if code, _ := ask(t, srv, "good", string(body)); code != http.StatusTooManyRequests {
		t.Fatalf("the eleventh at once: %d, want 429", code)
	}
}

func TestParseServiceAccount(t *testing.T) {
	ns, name, err := ParseServiceAccount("infra/log-shipper")
	if err != nil || ns != "infra" || name != "log-shipper" {
		t.Fatalf("%q %q %v", ns, name, err)
	}
	for _, bad := range []string{"", "log-shipper", "infra/", "/log-shipper", "infra/log.shipper", "infra/a/b", "Infra/x",
		"infra:log-shipper"} {
		if _, _, err := ParseServiceAccount(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestCheckEndpoint(t *testing.T) {
	for _, good := range []string{"log-shipper.infra.svc.cluster.local:4317", "10.0.0.1:4317", "[fd00::1]:4317"} {
		if err := CheckEndpoint(good); err != nil {
			t.Errorf("%q: %v", good, err)
		}
	}
	for _, bad := range []string{"log-shipper", ":4317", "host:0", "host:65536", "host:otlp", "https://host:4317"} {
		if err := CheckEndpoint(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestA401ChallengesAndAFailedTokenReviewIs502(t *testing.T) {
	srv, _, _ := testCerts(t, map[string]authnv1.TokenReviewStatus{})
	_, csr := csrPEM(t)
	body, _ := json.Marshal(map[string]string{"csr": csr})
	for _, token := range []string{"", "unknown"} {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+Path, strings.NewReader(string(body)))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("WWW-Authenticate") != `Bearer realm="feos-sink"` {
			t.Errorf("token %q: %d, WWW-Authenticate %q", token, resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
		}
	}

	kc := kubefake.NewClientset()
	kc.PrependReactor("create", "tokenreviews", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("the API server is away")
	})
	c := NewCerts(kc, testIssuer(t), "infra", "log-shipper", slog.New(slog.NewTextHandler(io.Discard, nil)))
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, Path, strings.NewReader(string(body)))
	req.Header.Set("Authorization", "Bearer good")
	c.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "the token review failed") {
		t.Fatalf("a token review that fails: %d %s", rec.Code, rec.Body)
	}
}
