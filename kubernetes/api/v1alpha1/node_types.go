// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// SandboxNodeStatus is what the control plane must remember of a node
// (ADR 0070): its identity's certificate, how it joined, and what it
// reported last.
type SandboxNodeStatus struct {
	// JoinTokenHash is the hash of the join token the node joins with,
	// while it has not joined.
	// +optional
	JoinTokenHash string `json:"joinTokenHash,omitempty"`
	// Joined is when the node joined.
	// +optional
	Joined *metav1.Time `json:"joined,omitempty"`
	// JoinKeyHash is the hash of the key the node joined with, so that a
	// lost answer can be given again.
	// +optional
	JoinKeyHash string `json:"joinKeyHash,omitempty"`
	// Serials are the serials of the node's certificates that are in
	// force: the current one and the one it renewed from.
	// +optional
	// +kubebuilder:validation:MaxItems=2
	Serials []string `json:"serials,omitempty"`
	// CertificateNotAfter is when the current certificate ends.
	// +optional
	CertificateNotAfter *metav1.Time `json:"certificateNotAfter,omitempty"`
	// PodPrefix is the node's /96 of the installation's pod network, from
	// which its sandboxes take their IPv6 addresses (ADR 0070).
	// +optional
	PodPrefix string `json:"podPrefix,omitempty"`
	// Ready: the node reports and has a connection.
	// +optional
	Ready bool `json:"ready,omitempty"`
	// LastReport is when the node last reported, written at most every
	// few minutes.
	// +optional
	LastReport *metav1.Time `json:"lastReport,omitempty"`
	// CPUCores are the node's CPU cores, as it last reported them.
	// +optional
	CPUCores uint32 `json:"cpuCores,omitempty"`
	// MemoryBytes is the node's memory, as it last reported it.
	// +optional
	MemoryBytes uint64 `json:"memoryBytes,omitempty"`
	// DiskBytes is the node's disk, as it last reported it.
	// +optional
	DiskBytes uint64 `json:"diskBytes,omitempty"`
	// ObjectStore is the ID of the node's object store.
	// +optional
	ObjectStore string `json:"objectStore,omitempty"`
	// FeOSVersion is the version of FeOS the node runs.
	// +optional
	FeOSVersion string `json:"feosVersion,omitempty"`
	// Kernel is the node's kernel release.
	// +optional
	Kernel string `json:"kernel,omitempty"`
	// Draining: the node is cordoned, and its sandboxes move away.
	// +optional
	Draining bool `json:"draining,omitempty"`
}

// SandboxNode is the control plane's record of a Kubernetes node that runs
// FeOS, named after the node.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=sbxnode,categories=feos
// +kubebuilder:printcolumn:name="Ready",type=boolean,JSONPath=`.status.ready`
// +kubebuilder:printcolumn:name="CPUs",type=integer,JSONPath=`.status.cpuCores`
// +kubebuilder:printcolumn:name="FeOS",type=string,JSONPath=`.status.feosVersion`
// +kubebuilder:printcolumn:name="Joined",type=date,JSONPath=`.status.joined`
// +kubebuilder:printcolumn:name="Last report",type=date,JSONPath=`.status.lastReport`
type SandboxNode struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// Status is what the control plane must remember of the node, and what
	// the node reported last.
	Status SandboxNodeStatus `json:"status,omitempty"`
}

// SandboxNodeList is a list of nodes.
//
// +kubebuilder:object:root=true
type SandboxNodeList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []SandboxNode `json:"items"`
}

func init() {
	SchemeBuilder.Register(&SandboxNode{}, &SandboxNodeList{})
}
