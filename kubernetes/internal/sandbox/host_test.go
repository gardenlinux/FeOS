// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"errors"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	sandboxv1 "github.com/gardenlinux/feos/kubernetes/api/v1alpha1"
)

func bearerCredential(name, host, mode string) (*sandboxv1.HTTPCredential, *corev1.Secret) {
	return &sandboxv1.HTTPCredential{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: name},
			Spec: sandboxv1.HTTPCredentialSpec{Upstream: "https://github.com", Host: host, Mode: mode,
				Auth: sandboxv1.HTTPAuth{Bearer: &sandboxv1.SecretKeySelector{Name: name, Key: "value"}}}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: name}, Data: map[string][]byte{"value": []byte("t0ken")}}
}

// A credential's host is the name the sandbox calls; without one, the
// credential's own name. In the mode Intercept the host is not the name.
func TestACredentialIsCalledByItsHost(t *testing.T) {
	c1, s1 := bearerCredential("u1234-gh", "gh", "Name")
	c2, s2 := bearerCredential("u1234-api", "", "Name")
	c3, s3 := bearerCredential("u1234-github", "", "Intercept")
	r, s := meshReconciler(t, "", c1, s1, c2, s2, c3, s3)
	s.Status.Resolved.Credentials = []string{"u1234-gh", "u1234-api", "u1234-github"}
	b, version, err := r.credentials(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	p := clearPart(b, version)
	if strings.Join(p.Names, ",") != "u1234-api,gh" {
		t.Fatalf("names %v", p.Names)
	}
	if strings.Join(p.InterceptHosts, ",") != "github.com" {
		t.Fatalf("intercepted %v", p.InterceptHosts)
	}
}

// Two credentials a sandbox names may not be called by one name: the
// sandbox gets neither, and the error names both.
func TestTwoCredentialsOfOneHost(t *testing.T) {
	c1, s1 := bearerCredential("u1234-gh", "gh", "Name")
	c2, s2 := bearerCredential("gh", "", "Name")
	r, s := meshReconciler(t, "", c1, s1, c2, s2)
	s.Status.Resolved.Credentials = []string{"u1234-gh", "gh"}
	_, _, err := r.credentials(context.Background(), s)
	if !errors.Is(err, errCredentials) || !strings.Contains(err.Error(), "both called gh") {
		t.Fatalf("err %v", err)
	}
}
