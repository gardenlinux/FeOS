// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

// Package nodes keeps a SandboxNode for every Kubernetes node of a sandbox
// pool. Where nodes join with tokens the control plane issues
// (--join=token), it keeps a node's token, until the node joins, in the
// Secret that feos-node mounts; where they join as their pods (ADR 0070),
// that Secret stays empty.
package nodes

import (
	"context"
	"log/slog"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/gardenlinux/feos/go/pki"
	sandboxv1 "github.com/gardenlinux/feos/kubernetes/api/v1alpha1"
)

// JoinSecret is the Secret with a key per node that has not joined: its
// join token.
const JoinSecret = "feosd-join"

// Keeper keeps the nodes' objects and join tokens.
type Keeper struct {
	C         client.Client
	Namespace string
	// Pool selects the Kubernetes nodes of the sandbox pools.
	Pool labels.Selector
	Iss  *pki.Issuer
	// Tokens: the keeper makes join tokens. Without, nodes join as their
	// pods (ADR 0070), and the Secret is emptied.
	Tokens bool
	// Every is how often the keeper looks.
	Every time.Duration
	// Tick is called after every pass, for what else the leader does on
	// a schedule.
	Tick func(ctx context.Context)
	Log  *slog.Logger
}

// Start runs the keeper until ctx ends; it is the leader's.
func (k *Keeper) Start(ctx context.Context) error {
	t := time.NewTicker(k.Every)
	defer t.Stop()
	for {
		if err := k.pass(ctx); err != nil {
			k.Log.Warn("keep the nodes", "err", err)
		}
		if k.Tick != nil {
			k.Tick(ctx)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

// NeedLeaderElection: only the leader makes tokens.
func (k *Keeper) NeedLeaderElection() bool { return true }

// NodeName is the FeOS node's name of a Kubernetes node.
func NodeName(kube string) string {
	name, _, _ := strings.Cut(kube, ".")
	return name
}

func (k *Keeper) pass(ctx context.Context) error {
	var kube corev1.NodeList
	if err := k.C.List(ctx, &kube, client.MatchingLabelsSelector{Selector: k.Pool}); err != nil {
		return err
	}
	var ours sandboxv1.SandboxNodeList
	if err := k.C.List(ctx, &ours); err != nil {
		return err
	}
	var secret corev1.Secret
	err := k.C.Get(ctx, client.ObjectKey{Namespace: k.Namespace, Name: JoinSecret}, &secret)
	if apierrors.IsNotFound(err) {
		secret = corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: k.Namespace, Name: JoinSecret}, Type: corev1.SecretTypeOpaque}
		if err := k.C.Create(ctx, &secret); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	// A FeOS node's name is its Kubernetes node's first DNS label, as
	// feos-node gives it to feosd (EKS names nodes
	// ip-10-3-1-2.<region>.compute.internal).
	want := map[string]bool{}
	cordoned := map[string]bool{}
	for _, n := range kube.Items {
		want[NodeName(n.Name)] = true
		cordoned[NodeName(n.Name)] = n.Spec.Unschedulable
	}
	have := map[string]*sandboxv1.SandboxNode{}
	for i := range ours.Items {
		have[ours.Items[i].Name] = &ours.Items[i]
	}
	tokens := map[string][]byte{}
	for k, v := range secret.Data {
		tokens[k] = v
	}
	dirty := false
	for name := range want {
		n, ok := have[name]
		if !ok {
			n = &sandboxv1.SandboxNode{ObjectMeta: metav1.ObjectMeta{Name: name}}
			if err := k.C.Create(ctx, n); err != nil && !apierrors.IsAlreadyExists(err) {
				return err
			}
			k.Log.Info("node of a sandbox pool", "node", name)
		}
		if n.Status.Draining != cordoned[name] {
			// A cordoned node drains: its sandboxes hibernate and come back
			// elsewhere (ADR 0070).
			n.Status.Draining = cordoned[name]
			if err := k.C.Status().Update(ctx, n); err != nil {
				return err
			}
			k.Log.Info("node drains", "node", name, "draining", n.Status.Draining)
		}
		switch {
		case n.Status.Joined != nil && time.Since(n.Status.Joined.Time) > 15*time.Minute:
			// Joined: its token is no use to anyone any more.
			if _, ok := tokens[name]; ok {
				delete(tokens, name)
				dirty = true
			}
		case !k.Tokens:
			if _, ok := tokens[name]; ok {
				delete(tokens, name)
				dirty = true
			}
		case n.Status.Joined == nil && (n.Status.JoinTokenHash == "" || tokens[name] == nil):
			token, _, hash, err := pki.NewJoinToken(k.Iss.JoinPin())
			if err != nil {
				return err
			}
			n.Status.JoinTokenHash = hash
			if err := k.C.Status().Update(ctx, n); err != nil {
				return err
			}
			tokens[name] = []byte(token)
			dirty = true
			k.Log.Info("join token made", "node", name)
		}
	}
	for name, n := range have {
		if !want[name] {
			if err := k.C.Delete(ctx, n); err != nil && !apierrors.IsNotFound(err) {
				return err
			}
			k.Log.Info("node left the sandbox pools", "node", name)
		}
	}
	for name := range tokens {
		if !want[name] {
			delete(tokens, name)
			dirty = true
		}
	}
	if dirty {
		secret.Data = tokens
		return k.C.Update(ctx, &secret)
	}
	return nil
}
