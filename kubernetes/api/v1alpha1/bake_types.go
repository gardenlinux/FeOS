// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ImageBakeSpec names the image, by registry, repository and digest.
type ImageBakeSpec struct {
	// Image is the image, registry/repository@sha256:<digest>. It is the
	// bake's: the bake's name is made of it.
	// +kubebuilder:validation:Pattern=`^[^@]+@sha256:[0-9a-f]{64}$`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="an image bake's image is fixed: its name is made of it"
	Image string `json:"image"`
}

// BakedLayer is a disk layer in the object store that holds the image
// pulled into a guest's image store, made by a node (ADR 0022).
type BakedLayer struct {
	// GuestVersion is the version of the guest the layer was made with. A
	// record only: a layer fits every guest with the same l0.
	GuestVersion string `json:"guestVersion"`
	// L0 is the layer of the guest's blank data volume, the layer's
	// parent.
	L0 string `json:"l0"`
	// LayerID is the baked layer's ID in the object store.
	LayerID string `json:"layerID"`
	// Node is the node that baked it.
	// +optional
	Node string `json:"node,omitempty"`
	// Time is when the node reported it.
	// +optional
	Time *metav1.Time `json:"time,omitempty"`
}

// ImageBakeStatus lists the image's baked layers.
type ImageBakeStatus struct {
	// Layers are the image's baked layers, one for each blank data volume
	// a guest was installed with.
	// +optional
	Layers []BakedLayer `json:"layers,omitempty"`
}

// ImageBake is the installation's catalog entry of an image baked once
// (ADR 0070): a new sandbox of the image starts on a baked layer instead
// of pulling the image, and the object store's sweep keeps the layers.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,categories=feos
// +kubebuilder:printcolumn:name="Image",type=string,JSONPath=`.spec.image`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type ImageBake struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// Spec names the image.
	Spec ImageBakeSpec `json:"spec,omitempty"`
	// Status lists its baked layers.
	Status ImageBakeStatus `json:"status,omitempty"`
}

// ImageBakeList is a list of baked images.
//
// +kubebuilder:object:root=true
type ImageBakeList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ImageBake `json:"items"`
}

func init() {
	SchemeBuilder.Register(&ImageBake{}, &ImageBakeList{})
}
