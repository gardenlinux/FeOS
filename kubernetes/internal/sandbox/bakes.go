// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	podv1 "github.com/gardenlinux/feos/go/gen/feos/pod/v1"
	sandboxv1 "github.com/gardenlinux/feos/kubernetes/api/v1alpha1"
)

// bakeName is an image's catalog entry's name.
func bakeName(image string) string {
	sum := sha256.Sum256([]byte(image))
	return "img-" + hex.EncodeToString(sum[:12])
}

// imageLayers is what a create tells its node of the image (ADR 0070):
// the layers baked of it so far, from which the node starts the pod's
// disk when one fits its guest, and that it may bake the image when none
// does. The first pod of an image pulls it; the ones after start in
// seconds.
func (r *Reconciler) imageLayers(ctx context.Context, image string) *podv1.ImageLayers {
	if !strings.Contains(image, "@sha256:") {
		return nil
	}
	l := &podv1.ImageLayers{ImageRef: image, Bake: true}
	var b sandboxv1.ImageBake
	if err := r.C.Get(ctx, client.ObjectKey{Name: bakeName(image)}, &b); err == nil {
		for _, x := range b.Status.Layers {
			l.Layers = append(l.Layers, &podv1.BakedLayer{ImageRef: image, GuestVersion: x.GuestVersion, L0: x.L0, LayerId: x.LayerID})
		}
	}
	return l
}

// recordBake keeps the layer a node reports it baked of a pod's image.
// Sandboxes of one image record it at once, each in a worker of its own,
// from a cache that may not hold the others' writes yet: one that finds the
// entry made or changed meanwhile reads it again from the API, and records
// its layer there if the entry lacks it.
func (r *Reconciler) recordBake(ctx context.Context, node string, info *podv1.PodInfo) {
	b := info.GetBaked()
	if b.GetLayerId() == "" {
		return
	}
	cs := info.GetSpec().GetContainers()
	if len(cs) != 1 || cs[0].GetImageRef() != b.GetImageRef() {
		return
	}
	name := bakeName(b.GetImageRef())
	var read client.Reader = r.C
	again := func(err error) bool { return apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err) }
	err := retry.OnError(retry.DefaultBackoff, again, func() error {
		var o sandboxv1.ImageBake
		err := read.Get(ctx, client.ObjectKey{Name: name}, &o)
		if r.API != nil {
			read = r.API
		}
		if apierrors.IsNotFound(err) {
			o = sandboxv1.ImageBake{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: sandboxv1.ImageBakeSpec{Image: b.GetImageRef()}}
			if err := r.C.Create(ctx, &o); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		for _, x := range o.Status.Layers {
			if x.LayerID == b.GetLayerId() {
				return nil
			}
		}
		now := metav1.NewTime(time.Now())
		o.Status.Layers = append(o.Status.Layers, sandboxv1.BakedLayer{GuestVersion: b.GetGuestVersion(), L0: b.GetL0(),
			LayerID: b.GetLayerId(), Node: node, Time: &now})
		if err := r.C.Status().Update(ctx, &o); err != nil {
			return err
		}
		r.Log.Info("image baked", "image", b.GetImageRef(), "layer", b.GetLayerId(), "guest", b.GetGuestVersion(), "node", node)
		return nil
	})
	if err != nil {
		r.Log.Warn("record a bake", "image", b.GetImageRef(), "err", err)
	}
}
