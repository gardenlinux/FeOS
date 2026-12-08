// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ImageBakeSpec names the image, by registry, repository and digest.
type ImageBakeSpec struct {
	Image string `json:"image"`
}

// BakedLayer is a disk layer in the object store that holds the image
// pulled into a guest's image store, made by a node (ADR 0022).
type BakedLayer struct {
	GuestVersion string `json:"guestVersion"`
	L0           string `json:"l0"`
	LayerID      string `json:"layerID"`
	// +optional
	Node string `json:"node,omitempty"`
	// +optional
	Time *metav1.Time `json:"time,omitempty"`
}

// ImageBakeStatus lists the image's baked layers.
type ImageBakeStatus struct {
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

	Spec   ImageBakeSpec   `json:"spec,omitempty"`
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
