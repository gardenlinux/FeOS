// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

// Package sink is the installation's sink (ADR 0072): the address the
// control plane names to its nodes, to which they ship the sandboxes'
// output as ADR 0026 says, and the sink's certificate, which the sandbox API
// issues to the one service account the installation names.
//
// The sink is the installation's own program, not the control plane's:
// it serves the ingest of docs/architecture/sink.md and hands the lines
// on to the cluster's logging. The control plane gives it what a node
// checks, a certificate of the installation's CA whose one URI is
// spiffe://<trust domain>/sink/<name>, for a key the sink made, and the
// roots that verify the nodes' certificates.
package sink

import (
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/time/rate"
	authnv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"

	"github.com/gardenlinux/feos/go/pki"
)

// Audience is the audience of the service account token a sink asks
// for its certificate with: its own, so that the token is good for
// nothing else, neither at the sandbox API nor at the nodes' join.
const Audience = "feos-sink"

// Path is the sandbox API's route that issues the sink's certificate, the
// call FeRun's sink makes of ferund (docs/architecture/sink.md, Identity).
const Path = "/v1/service-certificates"

// TTL is the lifetime of a sink's certificate; the sink asks again at
// half of it.
const TTL = 24 * time.Hour

// ParseServiceAccount reads --sink-service-account,
// <namespace>/<name>: the service account whose pods get the sink's
// certificate. Its name is the sink's, the last segment of the sink's
// SPIFFE ID, so it must be a DNS label.
func ParseServiceAccount(s string) (namespace, name string, err error) {
	namespace, name, ok := strings.Cut(s, "/")
	if !ok || strings.Contains(name, "/") {
		return "", "", fmt.Errorf("%q is not <namespace>/<service account>", s)
	}
	if errs := validation.IsDNS1123Label(namespace); len(errs) > 0 {
		return "", "", fmt.Errorf("namespace %q: %s", namespace, strings.Join(errs, "; "))
	}
	if errs := validation.IsDNS1123Label(name); len(errs) > 0 {
		return "", "", fmt.Errorf("service account %q, the sink's name: %s", name, strings.Join(errs, "; "))
	}
	return namespace, name, nil
}

// CheckEndpoint checks --sink-endpoint as a node takes it: HOST:PORT, a
// DNS name or an address and a port from 1 to 65535, without a scheme. A
// node refuses any other, or fails to dial it, and ships nothing.
func CheckEndpoint(s string) error {
	host, port, err := net.SplitHostPort(s)
	if err != nil {
		return fmt.Errorf("%q is not HOST:PORT: %w", s, err)
	}
	if net.ParseIP(host) == nil && len(validation.IsDNS1123Subdomain(host)) > 0 {
		return fmt.Errorf("%q: the host is neither a DNS name nor an address", s)
	}
	if p, err := strconv.Atoi(port); err != nil || p < 1 || p > 65535 {
		return fmt.Errorf("%q: the port is not 1 to 65535", s)
	}
	return nil
}

// Certs issues the sink's certificate at the sandbox API: POST Path with the
// service account's token for Audience as the bearer and the sink's
// signing request, {"csr": "<PEM>"}, answered as ferund answers FeRun's
// sink, {"certificate": "<PEM chain>", "bundle": "<PEM roots>",
// "notAfter": "<RFC 3339>"}. The certificate is ServerAuth, valid for
// TTL, with the one URI spiffe://<trust domain>/sink/<Name> and no DNS
// name; the chain is the leaf and the issuer, the bundle the roots that
// verify the nodes' certificates.
type Certs struct {
	Kube   kubernetes.Interface
	Issuer *pki.Issuer
	// Namespace and Name are the service account whose tokens it takes.
	// Name is also the sink's name.
	Namespace, Name string
	Log             *slog.Logger

	limit *rate.Limiter
}

// NewCerts returns the handler for the service account namespace/name.
// It issues ten certificates at once and one every six minutes beyond:
// a sink asks at its start and at half a certificate's life.
func NewCerts(kube kubernetes.Interface, iss *pki.Issuer, namespace, name string, log *slog.Logger) *Certs {
	if log == nil {
		log = slog.Default()
	}
	return &Certs{Kube: kube, Issuer: iss, Namespace: namespace, Name: name, Log: log,
		limit: rate.NewLimiter(rate.Every(6*time.Minute), 10)}
}

// ID is the sink's SPIFFE ID.
func (c *Certs) ID() string { return "spiffe://" + c.Issuer.TrustDomain() + "/sink/" + c.Name }

// user is the name the cluster gives the service account's tokens.
func (c *Certs) user() string { return "system:serviceaccount:" + c.Namespace + ":" + c.Name }

// MaxRequest bounds a request: a signing request is a few hundred bytes.
const MaxRequest = 64 << 10

// Request is a sink's request for its certificate. The doc tags are the
// sandbox API's OpenAPI document's descriptions.
type Request struct {
	CSR string `json:"csr" doc:"The sink's certificate signing request, PEM (CERTIFICATE REQUEST), for a key the sink made."`
}

// Answer is the sink's certificate.
type Answer struct {
	Certificate string `json:"certificate" doc:"The certificate and its issuer's, PEM: ServerAuth, whose one URI is spiffe://<trust domain>/sink/<name>."`
	Bundle      string `json:"bundle" doc:"The roots that verify the nodes' certificates, PEM."`
	NotAfter    string `json:"notAfter" doc:"When the certificate ends, RFC 3339; the sink asks again at half its life."`
}

func (c *Certs) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	token = strings.TrimSpace(token)
	if !ok || token == "" {
		unauthorized(w, "send the sink's service account token for the audience "+Audience)
		return
	}
	var req Request
	b, err := io.ReadAll(io.LimitReader(r.Body, MaxRequest+1))
	if err != nil {
		fail(w, http.StatusBadRequest, "read the request: "+err.Error())
		return
	}
	if len(b) > MaxRequest {
		fail(w, http.StatusRequestEntityTooLarge, "the request is larger than 64 KiB")
		return
	}
	if err := json.Unmarshal(b, &req); err != nil {
		fail(w, http.StatusBadRequest, "the request is not {\"csr\": \"<PEM>\"}: "+err.Error())
		return
	}
	block, _ := pem.Decode([]byte(req.CSR))
	if block == nil || block.Type != "CERTIFICATE REQUEST" {
		fail(w, http.StatusBadRequest, "csr must be a PEM CERTIFICATE REQUEST")
		return
	}
	rev, err := c.Kube.AuthenticationV1().TokenReviews().Create(r.Context(), &authnv1.TokenReview{
		Spec: authnv1.TokenReviewSpec{Token: token, Audiences: []string{Audience}},
	}, metav1.CreateOptions{})
	if err != nil {
		c.Log.Warn("review a sink's token", "err", err)
		fail(w, http.StatusBadGateway, "the token review failed: "+err.Error())
		return
	}
	if !rev.Status.Authenticated || !slices.Contains(rev.Status.Audiences, Audience) {
		unauthorized(w, "the cluster does not accept the token for the audience "+Audience)
		return
	}
	if got := rev.Status.User.Username; got != c.user() {
		c.Log.Warn("a sink's certificate refused", "user", got, "want", c.user())
		fail(w, http.StatusForbidden, fmt.Sprintf("the token is %s's; the sink is %s", got, c.user()))
		return
	}
	if !c.limit.Allow() {
		w.Header().Set("Retry-After", "360")
		fail(w, http.StatusTooManyRequests, "too many certificates of the sink; ask again later")
		return
	}
	cert, leaf, err := c.Issuer.IssueSink(block.Bytes, c.Name, TTL)
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	c.Log.Info("sink certificate issued", "id", cert.GetSpiffeId(), "serial", pki.Serial(leaf),
		"notAfter", leaf.NotAfter, "peer", r.RemoteAddr)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(Answer{
		Certificate: pemOf(cert.GetChain()),
		Bundle:      pemOf(cert.GetTrustBundle()),
		NotAfter:    leaf.NotAfter.UTC().Format(time.RFC3339),
	})
}

func pemOf(ders [][]byte) string {
	var b strings.Builder
	for _, d := range ders {
		b.Write(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: d}))
	}
	return b.String()
}

// unauthorized is a 401 with its challenge, whose realm is the audience.
func unauthorized(w http.ResponseWriter, msg string) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="`+Audience+`"`)
	fail(w, http.StatusUnauthorized, msg)
}

func fail(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
