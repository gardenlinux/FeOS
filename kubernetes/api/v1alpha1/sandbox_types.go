// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// SandboxSpec is what a sandbox is made of and how long it may idle. A
// client that makes sandboxes of one purpose keeps their spec itself and
// writes it whole into each (ADR 0070).
type SandboxSpec struct {
	// Image is the container image, by tag or digest. A tag is resolved to
	// its digest when the sandbox is made (ADR 0070), which
	// status.image holds. The first sandbox of an image pulls it and bakes
	// it into the object store (ImageBake); later ones start from the bake.
	// +optional
	Image string `json:"image,omitempty"`
	// ImagePullSecrets name Secrets of the namespace, of type
	// kubernetes.io/dockerconfigjson, that admit to the image's registry.
	// +optional
	// +kubebuilder:validation:MaxItems=16
	ImagePullSecrets []corev1.LocalObjectReference `json:"imagePullSecrets,omitempty"`
	// Resources are what the microVM has.
	// +optional
	Resources *Resources `json:"resources,omitempty"`
	// Workdir is where commands run and relative paths start; left out,
	// /.
	// +optional
	// +kubebuilder:validation:MaxLength=4096
	Workdir string `json:"workdir,omitempty"`
	// Env is the container's environment, plain values only: a secret
	// goes into an HTTPCredential, never into the sandbox.
	// +optional
	// +kubebuilder:validation:MaxItems=256
	Env []EnvVar `json:"env,omitempty"`
	// Command replaces the image's own; left out, the container sleeps and
	// is used by calls. Its output is what the installation's log sink
	// receives.
	// +optional
	// +kubebuilder:validation:MaxItems=256
	Command []string `json:"command,omitempty"`
	// Egress says what the sandbox reaches (ADR 0070). Left out: the
	// internet.
	// +optional
	Egress *Egress `json:"egress,omitempty"`
	// Credentials name HTTPCredentials of the namespace the sandbox calls
	// (ADR 0070). Naming one needs the verb use on it, which admission
	// checks. They change in place: status.credentialsVersion and the
	// condition CredentialsServed say when a change reached the sandbox.
	// +optional
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MaxLength=253
	// +kubebuilder:validation:items:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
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
	// ExposeByCall says whether a caller at the sandbox API may serve the
	// sandbox's ports (expose_port); Denied serves the ports of the spec
	// and no others (ADR 0070). Left out: Allowed. It changes in place.
	// +optional
	ExposeByCall ExposeByCall `json:"exposeByCall,omitempty"`
	// Idle says after how long without a call the sandbox pauses,
	// hibernates and expires (ADR 0070); left out, the installation's
	// times. They change in place.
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
	// Port is the port in the sandbox. Without clients it is served on the
	// internet at https://<port>--<sandbox>--<namespace>.<the
	// installation's domain>.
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
	// CPU is the microVM's vCPUs: at most 16; left out, 2.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:XValidation:rule="self <= 16",message="a sandbox has at most 16 vCPUs"
	CPU int32 `json:"cpu,omitempty"`
	// Memory is the microVM's memory, which the control plane books
	// against its node: at most 64Gi; left out, 2Gi.
	// +optional
	// +kubebuilder:validation:XValidation:rule="!isQuantity(string(self)) || quantity(string(self)).isGreaterThan(quantity('0'))",message="a sandbox's memory is more than 0"
	// +kubebuilder:validation:XValidation:rule="!isQuantity(string(self)) || quantity(string(self)).compareTo(quantity('64Gi')) <= 0",message="a sandbox has at most 64Gi of memory"
	Memory *resource.Quantity `json:"memory,omitempty"`
	// Disk is the sandbox's disk, in whole GiB; left out, the guest's own
	// size.
	// +optional
	// +kubebuilder:validation:XValidation:rule="!isQuantity(string(self)) || quantity(string(self)).isGreaterThan(quantity('0'))",message="a sandbox's disk is more than 0"
	Disk *resource.Quantity `json:"disk,omitempty"`
}

// EnvVar is one variable of the container's environment.
type EnvVar struct {
	// Name is the variable's name; it has no "=".
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	// +kubebuilder:validation:Pattern=`^[^=]+$`
	Name string `json:"name"`
	// Value is the variable's value; left out, empty.
	// +optional
	Value string `json:"value,omitempty"`
}

// Egress is what a sandbox reaches: nothing, or the domains and blocks it
// names. Neither set means the internet.
//
// +kubebuilder:validation:XValidation:rule="!has(self.none) || !self.none || ((!has(self.domains) || size(self.domains) == 0) && (!has(self.blocks) || size(self.blocks) == 0))",message="egress.none reaches nothing: it takes no domains or blocks"
type Egress struct {
	// None: the sandbox reaches nothing but its image's registry.
	// +optional
	None bool `json:"none,omitempty"`
	// Domains are exact names and names under a "*." suffix. The node's
	// resolver answers only for them, and only their addresses are
	// admitted. The cluster's own names resolve too; their addresses stay
	// denied.
	// +optional
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:items:MaxLength=256
	// +kubebuilder:validation:items:Pattern=`^(\*\.)?[A-Za-z0-9_]([-A-Za-z0-9_]{0,61}[A-Za-z0-9_])?(\.[A-Za-z0-9_]([-A-Za-z0-9_]{0,61}[A-Za-z0-9_])?)*\.?$`
	Domains []string `json:"domains,omitempty"`
	// Blocks are address ranges, each with exceptions.
	// +optional
	// +kubebuilder:validation:MaxItems=64
	Blocks []Block `json:"blocks,omitempty"`
}

// Block is an address range with exceptions.
//
// +kubebuilder:validation:XValidation:rule="!has(self.except) || !isCIDR(self.cidr) || self.except.all(e, isCIDR(e) && cidr(self.cidr).containsCIDR(cidr(e)))",message="an exception of an egress block is a CIDR inside the block"
type Block struct {
	// CIDR is the range, IPv4 or IPv6, such as 203.0.113.0/24. A range in
	// the cluster's networks or a private range, which no sandbox reaches
	// whatever it declares, is refused rather than ignored (ADR 0070).
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:XValidation:rule="isCIDR(self)",messageExpression="'the egress block ' + self + ' is not a CIDR'"
	// +kubebuilder:validation:XValidation:rule="!isCIDR(self) || !['10.0.0.0/8', '172.16.0.0/12', '192.168.0.0/16', '100.64.0.0/10', '169.254.0.0/16'].exists(d, cidr(d).containsCIDR(cidr(self)))",messageExpression="'the egress block ' + self + ' lies in the networks of the cluster or a private range, which no sandbox reaches (10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, 100.64.0.0/10, 169.254.0.0/16)'"
	CIDR string `json:"cidr"`
	// Except are ranges inside the block that the sandbox does not reach.
	// +optional
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MaxLength=64
	Except []string `json:"except,omitempty"`
}

// Idle are the idle times of ADR 0070.
// Each is a Go duration: 90s, 5m, 1h, 168h; there is no unit of days.
type Idle struct {
	// PauseAfter is the time without a call before the microVM is paused
	// on its node: its memory kept, its CPU free. Left out, the
	// installation's, 15s unless it says otherwise.
	// +optional
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Pattern=`^([0-9]+(\.[0-9]+)?(ns|us|ms|s|m|h))+$`
	PauseAfter *metav1.Duration `json:"pauseAfter,omitempty"`
	// HibernateAfter is the time without a call before the sandbox is
	// checkpointed into the object store with its memory and leaves its
	// node. Left out, the installation's, 2m unless it says otherwise.
	// +optional
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Pattern=`^([0-9]+(\.[0-9]+)?(ns|us|ms|s|m|h))+$`
	HibernateAfter *metav1.Duration `json:"hibernateAfter,omitempty"`
	// ExpireAfter is the time without a call before the sandbox expires:
	// it can no longer be called, and its checkpoint becomes garbage. Left
	// out, the installation's, none unless it says otherwise.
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
	// Phase is where the sandbox is in its life: Pending (being placed,
	// pulled, started or restored), Running, Paused (on its node; the next
	// call resumes it), Hibernated (in the object store; the next call
	// restores it), Expired, Failed, Lost (its node is gone and there is no
	// checkpoint). The last three are not called any more.
	// +optional
	Phase SandboxPhase `json:"phase,omitempty"`
	// Node is the Kubernetes node the sandbox is on, or was hibernated
	// from.
	// +optional
	Node string `json:"node,omitempty"`
	// PodID is the FeOS pod's ID on its node.
	// +optional
	PodID string `json:"podID,omitempty"`
	// StartRetries is how many times a sandbox that never ran got a new
	// pod because the one before failed at its start: up to two, then the
	// sandbox fails.
	// +optional
	StartRetries int32 `json:"startRetries,omitempty"`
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
	// Resolved is the sandbox's spec with the installation's defaults,
	// fixed when the sandbox is made: what the sandbox is, whose image
	// kubectl get shows. Its credentials, ports, exposeByCall and idle
	// times follow the spec's.
	// +optional
	Resolved *SandboxSpec `json:"resolved,omitempty"`
	// Checkpoint is the sandbox's last checkpoint in the object store.
	// +optional
	Checkpoint *Checkpoint `json:"checkpoint,omitempty"`
	// LastActiveTime is the end of the last call, or the start.
	// +optional
	LastActiveTime *metav1.Time `json:"lastActiveTime,omitempty"`
	// ExpiresAt is when a sandbox that is not running expires.
	// +optional
	ExpiresAt *metav1.Time `json:"expiresAt,omitempty"`
	// Endpoints are the sandbox's addresses at the sandbox API (ADR 0070).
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
	// ObservedGeneration is the generation of the spec the status answers.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// Conditions are Ready, whose reason and message say why a sandbox
	// waits or failed (Placing, Paused, NoImage, NodeLost, Expired, ...);
	// CredentialsServed; PortsServed; and MemoryRestored, false (ColdBoot)
	// when a restore had to boot from the disk.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// Checkpoint is a sandbox's head in the object store.
type Checkpoint struct {
	// HeadKey is the object store's key of the checkpoint's head.
	HeadKey string `json:"headKey"`
	// Epoch is the checkpoint's epoch, which counts the sandbox's
	// checkpoints.
	// +optional
	Epoch uint64 `json:"epoch,omitempty"`
	// Memory: the checkpoint holds the processes, not only the disk.
	// +optional
	Memory bool `json:"memory,omitempty"`
	// ObjectStore is the ID of the object store the checkpoint is in.
	// +optional
	ObjectStore string `json:"objectStore,omitempty"`
	// Time is when the checkpoint was made.
	// +optional
	Time *metav1.Time `json:"time,omitempty"`
}

// Endpoints are where a sandbox is called.
type Endpoints struct {
	// Cluster is the sandbox's address at the sandbox API inside the
	// cluster.
	// +optional
	Cluster string `json:"cluster,omitempty"`
	// External is its address at the sandbox API from outside the cluster,
	// where the installation serves one.
	// +optional
	External string `json:"external,omitempty"`
	// Ports are the sandbox's served HTTP ports.
	// +optional
	Ports []PortEndpoint `json:"ports,omitempty"`
}

// PortEndpoint is where a port of the sandbox is served.
type PortEndpoint struct {
	// Port is the port in the sandbox.
	Port int32 `json:"port"`
	// Host is the DNS name it is served at.
	Host string `json:"host"`
	// URL is its address, https://<host>/.
	URL string `json:"url"`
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

// The rules of the fixed fields stand at the root, so that they also
// refuse an update that drops the whole spec, and they take a field left
// out as empty. They test with has() and not with optional fields (.?x), whose
// size CEL's cost estimate cannot bound: the API server refuses such a CRD.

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
//
// What a sandbox is made of is fixed when it is made (ADR 0070): an update
// that changes it is refused, whoever writes it.
// +kubebuilder:validation:XValidation:rule=`(has(self.spec) && has(self.spec.image) ? self.spec.image : "") == (has(oldSelf.spec) && has(oldSelf.spec.image) ? oldSelf.spec.image : "")`,message="a sandbox's image is fixed when it is made; its credentials, ports, exposeByCall and idle times change in place",fieldPath=".spec.image"
// +kubebuilder:validation:XValidation:rule=`(has(self.spec) && has(self.spec.imagePullSecrets) ? self.spec.imagePullSecrets : []) == (has(oldSelf.spec) && has(oldSelf.spec.imagePullSecrets) ? oldSelf.spec.imagePullSecrets : [])`,message="a sandbox's imagePullSecrets are fixed when it is made; its credentials, ports, exposeByCall and idle times change in place",fieldPath=".spec.imagePullSecrets"
// +kubebuilder:validation:XValidation:rule=`(has(self.spec) && has(self.spec.resources) && has(self.spec.resources.cpu) ? self.spec.resources.cpu : 0) == (has(oldSelf.spec) && has(oldSelf.spec.resources) && has(oldSelf.spec.resources.cpu) ? oldSelf.spec.resources.cpu : 0) && (has(self.spec) && has(self.spec.resources) && has(self.spec.resources.memory) ? self.spec.resources.memory : "") == (has(oldSelf.spec) && has(oldSelf.spec.resources) && has(oldSelf.spec.resources.memory) ? oldSelf.spec.resources.memory : "") && (has(self.spec) && has(self.spec.resources) && has(self.spec.resources.disk) ? self.spec.resources.disk : "") == (has(oldSelf.spec) && has(oldSelf.spec.resources) && has(oldSelf.spec.resources.disk) ? oldSelf.spec.resources.disk : "")`,message="a sandbox's resources are fixed when it is made; its credentials, ports, exposeByCall and idle times change in place",fieldPath=".spec.resources"
// +kubebuilder:validation:XValidation:rule=`(has(self.spec) && has(self.spec.workdir) ? self.spec.workdir : "") == (has(oldSelf.spec) && has(oldSelf.spec.workdir) ? oldSelf.spec.workdir : "")`,message="a sandbox's workdir is fixed when it is made; its credentials, ports, exposeByCall and idle times change in place",fieldPath=".spec.workdir"
// +kubebuilder:validation:XValidation:rule=`(has(self.spec) && has(self.spec.env) ? self.spec.env : []) == (has(oldSelf.spec) && has(oldSelf.spec.env) ? oldSelf.spec.env : [])`,message="a sandbox's env is fixed when it is made; its credentials, ports, exposeByCall and idle times change in place",fieldPath=".spec.env"
// +kubebuilder:validation:XValidation:rule=`(has(self.spec) && has(self.spec.command) ? self.spec.command : []) == (has(oldSelf.spec) && has(oldSelf.spec.command) ? oldSelf.spec.command : [])`,message="a sandbox's command is fixed when it is made; its credentials, ports, exposeByCall and idle times change in place",fieldPath=".spec.command"
// +kubebuilder:validation:XValidation:rule=`(has(self.spec) && has(self.spec.egress) && has(self.spec.egress.none) ? self.spec.egress.none : false) == (has(oldSelf.spec) && has(oldSelf.spec.egress) && has(oldSelf.spec.egress.none) ? oldSelf.spec.egress.none : false) && (has(self.spec) && has(self.spec.egress) && has(self.spec.egress.domains) ? self.spec.egress.domains : []) == (has(oldSelf.spec) && has(oldSelf.spec.egress) && has(oldSelf.spec.egress.domains) ? oldSelf.spec.egress.domains : []) && (has(self.spec) && has(self.spec.egress) && has(self.spec.egress.blocks) ? self.spec.egress.blocks : []) == (has(oldSelf.spec) && has(oldSelf.spec.egress) && has(oldSelf.spec.egress.blocks) ? oldSelf.spec.egress.blocks : [])`,message="a sandbox's egress is fixed when it is made; its credentials, ports, exposeByCall and idle times change in place",fieldPath=".spec.egress"
// +kubebuilder:validation:XValidation:rule=`(has(self.spec) && has(self.spec.identity) ? self.spec.identity : "") == (has(oldSelf.spec) && has(oldSelf.spec.identity) ? oldSelf.spec.identity : "")`,message="a sandbox's identity is fixed when it is made; its credentials, ports, exposeByCall and idle times change in place",fieldPath=".spec.identity"
type Sandbox struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// Spec is what the sandbox is made of. Its image, imagePullSecrets,
	// resources, workdir, env, command, egress and identity are fixed when
	// the sandbox is made: a sandbox with others is another sandbox (ADR
	// 0070). Its credentials, ports, exposeByCall and idle times change in
	// place.
	Spec SandboxSpec `json:"spec,omitempty"`
	// Status is what the control plane knows of the sandbox.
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

func init() {
	SchemeBuilder.Register(&Sandbox{}, &SandboxList{})
}
