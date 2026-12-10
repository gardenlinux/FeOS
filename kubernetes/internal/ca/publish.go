// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package ca

import (
	"context"
	"log/slog"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ConfigMapName is the ConfigMap in every namespace with the CA's roots,
// so that a workload mounts them beside its token to trust the sandbox API
// (ADR 0070), as the cluster does with its own root.
const ConfigMapName = "feos-sandboxes-ca"

// Publisher keeps the ConfigMap in every namespace; it is the leader's.
type Publisher struct {
	C   client.Client
	PEM []byte
	Log *slog.Logger
}

// NeedLeaderElection: one writer.
func (p *Publisher) NeedLeaderElection() bool { return true }

// Start publishes every ten seconds until ctx ends, so that a new namespace has it soon.
func (p *Publisher) Start(ctx context.Context) error {
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for {
		p.pass(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

func (p *Publisher) pass(ctx context.Context) {
	var nss corev1.NamespaceList
	if err := p.C.List(ctx, &nss); err != nil {
		p.Log.Warn("list namespaces", "err", err)
		return
	}
	for _, ns := range nss.Items {
		if !ns.DeletionTimestamp.IsZero() {
			continue
		}
		var cm corev1.ConfigMap
		err := p.C.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: ConfigMapName}, &cm)
		switch {
		case apierrors.IsNotFound(err):
			cm = corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns.Name, Name: ConfigMapName},
				Data: map[string]string{"ca.crt": string(p.PEM)}}
			if err := p.C.Create(ctx, &cm); err != nil && !apierrors.IsAlreadyExists(err) {
				p.Log.Warn("publish the CA", "namespace", ns.Name, "err", err)
			}
		case err == nil && cm.Data["ca.crt"] != string(p.PEM):
			cm.Data = map[string]string{"ca.crt": string(p.PEM)}
			_ = p.C.Update(ctx, &cm)
		}
	}
}
