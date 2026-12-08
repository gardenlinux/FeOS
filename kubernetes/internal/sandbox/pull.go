// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sandboxv1 "github.com/gardenlinux/feos/kubernetes/api/v1alpha1"
)

// registryAuth is the credential the sandbox's imagePullSecrets hold for
// the image's registry, or anonymous (ADR 0070). The Secrets are read like
// the HTTP credentials' (ADR 0070).
func (r *Reconciler) registryAuth(ctx context.Context, ns string, p *sandboxv1.SandboxParameters) (authn.Authenticator, error) {
	if len(p.ImagePullSecrets) == 0 {
		return authn.Anonymous, nil
	}
	ref, err := name.ParseReference(p.Image)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errImageRefused, err)
	}
	reg := ref.Context().RegistryStr()
	for _, ps := range p.ImagePullSecrets {
		var sec corev1.Secret
		if err := r.API.Get(ctx, client.ObjectKey{Namespace: ns, Name: ps.Name}, &sec); err != nil {
			return nil, fmt.Errorf("pull secret %s: %v", ps.Name, err)
		}
		var cfg struct {
			Auths map[string]struct {
				Auth     string `json:"auth"`
				Username string `json:"username"`
				Password string `json:"password"`
			} `json:"auths"`
		}
		if err := json.Unmarshal(sec.Data[corev1.DockerConfigJsonKey], &cfg); err != nil {
			continue
		}
		for host, a := range cfg.Auths {
			h := strings.TrimPrefix(strings.TrimPrefix(host, "https://"), "http://")
			h, _, _ = strings.Cut(h, "/")
			if h != reg && !(reg == name.DefaultRegistry && (h == "docker.io" || h == "registry-1.docker.io")) {
				continue
			}
			user, pass := a.Username, a.Password
			if a.Auth != "" {
				b, err := base64.StdEncoding.DecodeString(a.Auth)
				if err == nil {
					user, pass, _ = strings.Cut(string(b), ":")
				}
			}
			return &authn.Basic{Username: user, Password: pass}, nil
		}
	}
	return authn.Anonymous, nil
}

// pullToken is a registry's bearer token for pulling the image, which the
// node hands the guest for this pull alone (ADR 0022); the pull
// secret itself never leaves the control plane. Empty for an anonymous
// pull.
func pullToken(ctx context.Context, image string, auth authn.Authenticator) (string, error) {
	if auth == authn.Anonymous {
		return "", nil
	}
	ref, err := name.ParseReference(image)
	if err != nil {
		return "", err
	}
	reg := ref.Context().RegistryStr()
	if reg == name.DefaultRegistry {
		reg = "registry-1.docker.io"
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	ping, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+reg+"/v2/", nil)
	resp, err := http.DefaultClient.Do(ping)
	if err != nil {
		return "", err
	}
	resp.Body.Close()
	ch := resp.Header.Get("WWW-Authenticate")
	if !strings.HasPrefix(strings.ToLower(ch), "bearer ") {
		return "", errors.New("the registry asks for no bearer token")
	}
	params := map[string]string{}
	for _, kv := range strings.Split(ch[len("bearer "):], ",") {
		k, v, _ := strings.Cut(strings.TrimSpace(kv), "=")
		params[strings.ToLower(k)] = strings.Trim(v, `"`)
	}
	q := url.Values{"scope": {"repository:" + ref.Context().RepositoryStr() + ":pull"}}
	if s := params["service"]; s != "" {
		q.Set("service", s)
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, params["realm"]+"?"+q.Encode(), nil)
	cfg, err := auth.Authorization()
	if err != nil {
		return "", err
	}
	req.SetBasicAuth(cfg.Username, cfg.Password)
	tr, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer tr.Body.Close()
	if tr.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%w: the registry refused a pull token: %s", errImageRefused, tr.Status)
	}
	var tok struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(tr.Body).Decode(&tok); err != nil {
		return "", err
	}
	if tok.Token != "" {
		return tok.Token, nil
	}
	return tok.AccessToken, nil
}
