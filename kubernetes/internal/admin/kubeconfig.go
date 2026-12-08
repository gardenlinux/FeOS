// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package admin

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"time"

	authnv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

var dnsLabel = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

// maxTokenLife bounds a service account's kubeconfig; the API server may
// cap it further, and the answer says when it ends.
const maxTokenLife = 90 * 24 * time.Hour

// handleKubeconfig makes a kubeconfig of a service account: a token of
// it for the API server, requested with the person's credentials, and the
// session's cluster. It is how an agent or a tenant's person gets into the
// namespace the admin made for them.
func (s *Server) handleKubeconfig(w http.ResponseWriter, r *http.Request, sess *session) {
	var b struct {
		Namespace      string `json:"namespace"`
		ServiceAccount string `json:"serviceAccount"`
		Seconds        int64  `json:"seconds"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&b); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if !dnsLabel.MatchString(b.Namespace) || !dnsLabel.MatchString(b.ServiceAccount) {
		writeError(w, http.StatusBadRequest, errors.New("name a namespace and a service account"))
		return
	}
	if b.Seconds < 600 || time.Duration(b.Seconds)*time.Second > maxTokenLife {
		writeError(w, http.StatusBadRequest, fmt.Errorf("a token lasts from 10 minutes to %d days", int(maxTokenLife.Hours()/24)))
		return
	}
	tr, err := sess.kube.CoreV1().ServiceAccounts(b.Namespace).CreateToken(r.Context(), b.ServiceAccount, &authnv1.TokenRequest{
		Spec: authnv1.TokenRequestSpec{ExpirationSeconds: &b.Seconds},
	}, metav1.CreateOptions{})
	if err != nil {
		writeError(w, http.StatusForbidden, fmt.Errorf("a token of %s/%s: %w", b.Namespace, b.ServiceAccount, err))
		return
	}
	name := b.ServiceAccount + "@" + b.Namespace
	kc := clientcmdapi.NewConfig()
	kc.Clusters["cluster"] = &clientcmdapi.Cluster{
		Server: sess.server, CertificateAuthorityData: sess.cfg.CAData, InsecureSkipTLSVerify: sess.cfg.Insecure,
	}
	kc.AuthInfos[name] = &clientcmdapi.AuthInfo{Token: tr.Status.Token}
	kc.Contexts[name] = &clientcmdapi.Context{Cluster: "cluster", AuthInfo: name, Namespace: b.Namespace}
	kc.CurrentContext = name
	out, err := clientcmd.Write(*kc)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	s.Log.Info("kubeconfig issued", "user", sess.user.Username, "namespace", b.Namespace, "serviceaccount", b.ServiceAccount,
		"expires", tr.Status.ExpirationTimestamp.Time)
	writeJSON(w, http.StatusOK, map[string]any{"kubeconfig": string(out), "expires": tr.Status.ExpirationTimestamp.Time})
}
