// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// SandboxSpec is what a sandbox is made of and how long it may idle. A
// field it states wins over its template's (ADR 0070).
type SandboxSpec struct {
	// Template names a SandboxTemplate of the sandbox's namespace, whose
	// fields fill those the sandbox leaves out, as the template is when
	// the sandbox is made.
	// +optional
	Template string `json:"template,omitempty"`

	SandboxParameters `json:",inline"`
}

// SandboxParameters are the fields a sandbox and a template share.
type SandboxParameters struct {
	// Image is the container image, by tag or digest. A tag is resolved to
	// its digest when the sandbox is made (ADR 0070).
	// +optional
	Image string `json:"image,omitempty"`
	// ImagePullSecrets name Secrets of the namespace that admit to the
	// image's registry.
	// +optional
	ImagePullSecrets []corev1.LocalObjectReference `json:"imagePullSecrets,omitempty"`
	// Resources are what the microVM has.
	// +optional
	Resources *Resources `json:"resources,omitempty"`
	// Workdir is where commands run and relative paths start.
	// +optional
	Workdir string `json:"workdir,omitempty"`
	// Env is the container's environment.
	// +optional
	Env []EnvVar `json:"env,omitempty"`
	// Command replaces the image's own; left out, the container sleeps and
	// is used by calls.
	// +optional
	Command []string `json:"command,omitempty"`
	// Egress says what the sandbox reaches (ADR 0070). Left out: the
	// internet.
	// +optional
	Egress *Egress `json:"egress,omitempty"`
	// Credentials name HTTPCredentials of the namespace (ADR 0070).
	// +optional
	Credentials []string `json:"credentials,omitempty"`
	// Identity names the sandbox in its certificate's SPIFFE ID,
	// spiffe://<trust domain>/ns/<namespace>/sandbox/<identity>, a DNS
	// label: sandboxes that state the same identity are one caller to
	// whoever verifies them (ADR 0071). Left out, it is the sandbox's
	// name. It is fixed when the sandbox is made.
	// +optional
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Identity string `json:"identity,omitempty"`
	// Ports are HTTP ports in the sandbox served on the internet at
	// https://<port>--<sandbox>--<namespace>.<the installation's domain>,
	// or to the clients they name at the entrance inside the cluster (ADR
	// 0071); they change in place.
	// +optional
	// +listType=map
	// +listMapKey=port
	Ports []PortSpec `json:"ports,omitempty"`
	// ExposeByCall says whether a caller at the door may serve the
	// sandbox's ports (expose_port); Denied serves the ports of the spec
	// and no others (ADR 0070). Left out: Allowed. It changes in place.
	// +optional
	ExposeByCall ExposeByCall `json:"exposeByCall,omitempty"`
	// Idle says after how long without a call the sandbox pauses,
	// hibernates and expires (ADR 0070).
	// +optional
	Idle *Idle `json:"idle,omitempty"`
}

// ExposeByCall is whether calls may expose a sandbox's ports.
// +kubebuilder:validation:Enum=Allowed;Denied
type ExposeByCall string

const (
	ExposeByCallAllowed ExposeByCall = "Allowed"
	ExposeByCallDenied  ExposeByCall = "Denied"
)

// PortSpec is an HTTP port of the sandbox to serve.
type PortSpec struct {
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port"`
	// Clients are the SPIFFE IDs admitted to the port, each an exact ID or
	// one that ends in "*", which admits every ID it begins (ADR 0071).
	// Stated, the port is served at the entrance inside the cluster to them
	// alone, and not on the internet; left out, on the internet.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:items:Pattern=`^spiffe://[^*]+\*?$`
	// +kubebuilder:validation:items:MaxLength=2048
	Clients []string `json:"clients,omitempty"`
}

// Resources are a microVM's vCPUs, memory and disk.
type Resources struct {
	// +optional
	CPU int32 `json:"cpu,omitempty"`
	// +optional
	Memory *resource.Quantity `json:"memory,omitempty"`
	// +optional
	Disk *resource.Quantity `json:"disk,omitempty"`
}

// EnvVar is one variable of the container's environment.
type EnvVar struct {
	Name string `json:"name"`
	// +optional
	Value string `json:"value,omitempty"`
}

// Egress is what a sandbox reaches: nothing, or the domains and blocks it
// names. Neither set means the internet.
type Egress struct {
	// None: the sandbox reaches nothing.
	// +optional
	None bool `json:"none,omitempty"`
	// Domains are exact names and names under a "*." suffix.
	// +optional
	Domains []string `json:"domains,omitempty"`
	// Blocks are address ranges, each with exceptions.
	// +optional
	Blocks []Block `json:"blocks,omitempty"`
}

// Block is an address range with exceptions.
type Block struct {
	CIDR string `json:"cidr"`
	// +optional
	Except []string `json:"except,omitempty"`
}

// Idle are the idle times of ADR 0070.
// Each is a Go duration: 90s, 5m, 1h, 168h; there is no unit of days.
type Idle struct {
	// +optional
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Pattern=`^([0-9]+(\.[0-9]+)?(ns|us|ms|s|m|h))+$`
	PauseAfter *metav1.Duration `json:"pauseAfter,omitempty"`
	// +optional
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Pattern=`^([0-9]+(\.[0-9]+)?(ns|us|ms|s|m|h))+$`
	HibernateAfter *metav1.Duration `json:"hibernateAfter,omitempty"`
	// +optional
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Pattern=`^([0-9]+(\.[0-9]+)?(ns|us|ms|s|m|h))+$`
	ExpireAfter *metav1.Duration `json:"expireAfter,omitempty"`
}

// SandboxPhase is where a sandbox is in its life.
// +kubebuilder:validation:Enum=Pending;Running;Paused;Hibernated;Expired;Failed;Lost
type SandboxPhase string

const (
	PhasePending    SandboxPhase = "Pending"
	PhaseRunning    SandboxPhase = "Running"
	PhasePaused     SandboxPhase = "Paused"
	PhaseHibernated SandboxPhase = "Hibernated"
	PhaseExpired    SandboxPhase = "Expired"
	PhaseFailed     SandboxPhase = "Failed"
	PhaseLost       SandboxPhase = "Lost"
)

// The types of a sandbox's identity key (ADR 0071).
const (
	IdentityKeyEd25519 = "Ed25519"
	// IdentityKeyP256 is ECDSA on P-256, for verifiers that take no
	// Ed25519 key, such as Istio's proxies.
	IdentityKeyP256 = "P256"
)

// SandboxStatus is what the control plane knows of a sandbox.
type SandboxStatus struct {
	// +optional
	Phase SandboxPhase `json:"phase,omitempty"`
	// Node is the Kubernetes node the sandbox is on, or was hibernated
	// from.
	// +optional
	Node string `json:"node,omitempty"`
	// PodID is the FeOS pod's ID on its node.
	// +optional
	PodID string `json:"podID,omitempty"`
	// Identity is the SPIFFE ID of the sandbox's certificate (ADR 0071).
	// +optional
	Identity string `json:"identity,omitempty"`
	// IdentityKeyType is the type of the sandbox's identity key, the
	// installation's setting when the sandbox was made, and kept: its pod
	// is made with it (ADR 0071). Empty, for a sandbox made before, is
	// Ed25519.
	// +optional
	// +kubebuilder:validation:Enum=Ed25519;P256
	IdentityKeyType string `json:"identityKeyType,omitempty"`
	// Image is the image by digest.
	// +optional
	Image string `json:"image,omitempty"`
	// Resolved is the sandbox's spec merged with its template's, fixed
	// when the sandbox is made.
	// +optional
	Resolved *SandboxParameters `json:"resolved,omitempty"`
	// Checkpoint is the sandbox's last checkpoint in the object store.
	// +optional
	Checkpoint *Checkpoint `json:"checkpoint,omitempty"`
	// LastActiveTime is the end of the last call, or the start.
	// +optional
	LastActiveTime *metav1.Time `json:"lastActiveTime,omitempty"`
	// ExpiresAt is when a sandbox that is not running expires.
	// +optional
	ExpiresAt *metav1.Time `json:"expiresAt,omitempty"`
	// Endpoints are the sandbox's addresses at the door (ADR 0070).
	// +optional
	Endpoints *Endpoints `json:"endpoints,omitempty"`
	// ExposedPorts are the ports a call exposed (expose_port), beside
	// those of the spec.
	// +optional
	ExposedPorts []int32 `json:"exposedPorts,omitempty"`
	// CredentialsVersion is the version of the HTTP credentials the
	// sandbox's pod was last given (ADR 0070).
	// +optional
	CredentialsVersion string `json:"credentialsVersion,omitempty"`
	// Incarnation tells this sandbox's pod from an earlier one of the same
	// ID.
	// +optional
	Incarnation string `json:"incarnation,omitempty"`
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// Checkpoint is a sandbox's head in the object store.
type Checkpoint struct {
	HeadKey string `json:"headKey"`
	// +optional
	Epoch uint64 `json:"epoch,omitempty"`
	// Memory: the checkpoint holds the processes, not only the disk.
	// +optional
	Memory bool `json:"memory,omitempty"`
	// ObjectStore is the ID of the object store the checkpoint is in.
	// +optional
	ObjectStore string `json:"objectStore,omitempty"`
	// +optional
	Time *metav1.Time `json:"time,omitempty"`
}

// Endpoints are where a sandbox is called.
type Endpoints struct {
	// +optional
	Cluster string `json:"cluster,omitempty"`
	// +optional
	External string `json:"external,omitempty"`
	// Ports are the sandbox's served HTTP ports.
	// +optional
	Ports []PortEndpoint `json:"ports,omitempty"`
}

// PortEndpoint is where a port of the sandbox is served.
type PortEndpoint struct {
	Port int32 `json:"port"`
	// Host is the DNS name.
	Host string `json:"host"`
	URL  string `json:"url"`
	// From says what exposed it: the spec, or a call.
	// +kubebuilder:validation:Enum=spec;call
	From string `json:"from"`
	// Scope says who reaches it: whoever has its name on the internet, or
	// the clients the spec names, inside the cluster at the entrance (ADR
	// 0071). Left out: internet.
	// +optional
	// +kubebuilder:validation:Enum=internet;cluster
	Scope string `json:"scope,omitempty"`
}

// The scopes of a served port.
const (
	// ScopeInternet: at the installation's domain, behind the cluster's
	// Gateway, to whoever has the name (ADR 0070).
	ScopeInternet = "internet"
	// ScopeCluster: at the entrance's domain inside the cluster, to the
	// clients the port names (ADR 0071).
	ScopeCluster = "cluster"
)

// Sandbox is one microVM of FeOS with one container, and its state.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=sbx,categories=feos
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Node",type=string,JSONPath=`.status.node`,priority=1
// +kubebuilder:printcolumn:name="Identity",type=string,JSONPath=`.status.identity`,priority=1
// +kubebuilder:printcolumn:name="Image",type=string,JSONPath=`.status.resolved.image`
// +kubebuilder:printcolumn:name="Last use",type=date,JSONPath=`.status.lastActiveTime`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type Sandbox struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   SandboxSpec   `json:"spec,omitempty"`
	Status SandboxStatus `json:"status,omitempty"`
}

// SandboxList is a list of sandboxes.
//
// +kubebuilder:object:root=true
type SandboxList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Sandbox `json:"items"`
}

// SandboxTemplate is what the sandboxes of one purpose share.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:shortName=sbxt,categories=feos
// +kubebuilder:printcolumn:name="Image",type=string,JSONPath=`.spec.image`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type SandboxTemplate struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec SandboxParameters `json:"spec,omitempty"`
}

// SandboxTemplateList is a list of templates.
//
// +kubebuilder:object:root=true
type SandboxTemplateList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []SandboxTemplate `json:"items"`
}

func init() {
	SchemeBuilder.Register(&Sandbox{}, &SandboxList{}, &SandboxTemplate{}, &SandboxTemplateList{})
}
