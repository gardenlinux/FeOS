// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandboxapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	authnv1 "k8s.io/api/authentication/v1"
	authzv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// The subresources a call needs (ADR 0070).
const (
	subExec        = "exec"
	subFiles       = "files"
	subPortForward = "portforward"
)

// caller is who a token names, as the cluster reviewed it.
type caller struct {
	user   authnv1.UserInfo
	expiry time.Time
}

func (c caller) name() string { return c.user.Username }

// auth asks the cluster who a token is and whether they may, and keeps
// each answer for seconds (ADR 0070).
type auth struct {
	kube     kubernetes.Interface
	audience string

	mu      sync.Mutex
	callers map[string]caller
	rights  map[string]rightAnswer
}

type rightAnswer struct {
	allowed bool
	expiry  time.Time
}

// Audience is the audience of a caller's token (ADR 0070).
const Audience = "sandbox.feos.neonephos.org"

var errUnauthenticated = errors.New("no valid token: send a service account's token for the audience " + Audience)

// realm is the challenge of every 401 (unauthorized).
const realm = `Bearer realm="` + Audience + `"`

// reviewError is a TokenReview or SubjectAccessReview that the cluster did
// not answer: whether the caller may is unknown, which is no 401 or 403
// but a 502.
type reviewError struct {
	review string
	err    error
}

func (e *reviewError) Error() string { return "the " + e.review + " failed: " + e.err.Error() }
func (e *reviewError) Unwrap() error { return e.err }

// isReviewError reports whether err is a review the cluster did not
// answer.
func isReviewError(err error) bool {
	var re *reviewError
	return errors.As(err, &re)
}

// unauthorized answers a call whose token authenticate did not take: 502
// when the cluster did not review it, 401 with the challenge otherwise.
func unauthorized(w http.ResponseWriter, err error) {
	if isReviewError(err) {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	w.Header().Set("WWW-Authenticate", realm)
	writeError(w, http.StatusUnauthorized, err)
}

const (
	callerTTL = 30 * time.Second
	rightTTL  = 10 * time.Second
)

func bearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if t, ok := strings.CutPrefix(h, "Bearer "); ok {
		return strings.TrimSpace(t)
	}
	return ""
}

func (a *auth) authenticate(ctx context.Context, token string) (caller, error) {
	if token == "" {
		return caller{}, errUnauthenticated
	}
	sum := sha256.Sum256([]byte(token))
	key := hex.EncodeToString(sum[:])
	now := time.Now()
	a.mu.Lock()
	if c, ok := a.callers[key]; ok && now.Before(c.expiry) {
		a.mu.Unlock()
		return c, nil
	}
	a.mu.Unlock()
	rev, err := a.kube.AuthenticationV1().TokenReviews().Create(ctx, &authnv1.TokenReview{
		Spec: authnv1.TokenReviewSpec{Token: token, Audiences: []string{a.audience}},
	}, metav1.CreateOptions{})
	if err != nil {
		return caller{}, &reviewError{"token review", err}
	}
	if !rev.Status.Authenticated {
		return caller{}, errUnauthenticated
	}
	c := caller{user: rev.Status.User, expiry: now.Add(callerTTL)}
	a.mu.Lock()
	if len(a.callers) > 10000 {
		a.callers = map[string]caller{}
	}
	a.callers[key] = c
	a.mu.Unlock()
	return c, nil
}

func (a *auth) may(ctx context.Context, c caller, namespace, name, sub, verb string) (bool, error) {
	key := c.user.UID + "\x00" + c.user.Username + "\x00" + namespace + "\x00" + name + "\x00" + sub + "\x00" + verb
	now := time.Now()
	a.mu.Lock()
	if r, ok := a.rights[key]; ok && now.Before(r.expiry) {
		a.mu.Unlock()
		return r.allowed, nil
	}
	a.mu.Unlock()
	extra := map[string]authzv1.ExtraValue{}
	for k, v := range c.user.Extra {
		extra[k] = authzv1.ExtraValue(v)
	}
	sar, err := a.kube.AuthorizationV1().SubjectAccessReviews().Create(ctx, &authzv1.SubjectAccessReview{
		Spec: authzv1.SubjectAccessReviewSpec{
			User: c.user.Username, UID: c.user.UID, Groups: c.user.Groups, Extra: extra,
			ResourceAttributes: &authzv1.ResourceAttributes{
				Namespace: namespace, Verb: verb, Group: "sandbox.feos.neonephos.org",
				Resource: "sandboxes", Subresource: sub, Name: name,
			},
		},
	}, metav1.CreateOptions{})
	if err != nil {
		return false, &reviewError{"access review", err}
	}
	a.mu.Lock()
	if len(a.rights) > 10000 {
		a.rights = map[string]rightAnswer{}
	}
	a.rights[key] = rightAnswer{allowed: sar.Status.Allowed, expiry: now.Add(rightTTL)}
	a.mu.Unlock()
	return sar.Status.Allowed, nil
}
