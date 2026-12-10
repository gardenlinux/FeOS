// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// HTTPCredentialSpec pairs an API with the Secret that admits to it
// (ADR 0070), or a Service of the cluster's mesh with the sandbox's own
// identity (ADR 0071). A sandbox that names the credential calls
// http://<name>/..., and its node adds the credential on the way to the
// upstream (ADR 0028, which calls it an HTTP binding, name mode);
// the credential never enters the sandbox.
//
// +kubebuilder:validation:XValidation:rule="has(self.upstream) != has(self.service)",message="exactly one of upstream and service"
// +kubebuilder:validation:XValidation:rule="!has(self.service) || has(self.auth.identity)",message="a service is reached with auth.identity only"
// +kubebuilder:validation:XValidation:rule="!has(self.auth.identity) || has(self.service)",message="auth.identity takes a service"
// +kubebuilder:validation:XValidation:rule="!has(self.auth.identity) || !has(self.mode) || self.mode == 'Name'",message="auth.identity is served in the mode Name only"
// +kubebuilder:validation:XValidation:rule="!has(self.auth.identity) || !has(self.caPEM)",message="auth.identity verifies the upstream by the mesh's roots, not a caPEM"
// +kubebuilder:validation:XValidation:rule="!has(self.host) || !has(self.mode) || self.mode == 'Name'",message="host is the name of the mode Name; Intercept is reached at the upstream's own name"
// +kubebuilder:validation:XValidation:rule="!has(self.mode) || self.mode != 'Intercept' || !has(self.upstream) || (self.upstream.matches('^https://[^:]+(:443)?$') && !self.upstream.matches('^https://[0-9.]+(:443)?$'))",message="an intercepted upstream is a host name on port 443"
type HTTPCredentialSpec struct {
	// Upstream is https://host[:port], without a path. Exactly one of
	// upstream and service is given.
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:Pattern=`^https://[^/?#@]+$`
	// +optional
	Upstream string `json:"upstream,omitempty"`
	// Service is a Service of the cluster, in place of upstream, reached
	// at its cluster address by the sandbox's node in mutual TLS with the
	// sandbox's identity (ADR 0071); with auth.identity only.
	// +optional
	Service *ServiceRef `json:"service,omitempty"`
	// CAPEM is the upstream's CA in PEM, if it is not one of the WebPKI's;
	// not with auth.identity, which verifies by the mesh's roots.
	// +optional
	CAPEM string `json:"caPEM,omitempty"`
	// Paths are the path prefixes the credential serves, each beginning
	// with "/"; none: every path.
	// +optional
	// +kubebuilder:validation:items:Pattern=`^/`
	Paths []string `json:"paths,omitempty"`
	// Mode is how a sandbox reaches the credential. Name: at http://<host>/.
	// Intercept: at the upstream's own https:// address, which the node
	// answers with a certificate of the sandbox's own interception CA,
	// trusted in its containers (ADR 0028); the upstream must be a host
	// name on port 443.
	// +kubebuilder:validation:Enum=Name;Intercept
	// +kubebuilder:default=Name
	// +optional
	Mode string `json:"mode,omitempty"`
	// Host is the name a sandbox calls in the mode Name, http://<host>/, a
	// DNS label; left out, the credential's own name. It lets the object's name be
	// unique in the namespace while the sandbox calls a short one. Two
	// credentials a sandbox names may not have the same host.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`
	// +optional
	Host string `json:"host,omitempty"`
	// Auth is what the node adds to every request: exactly one of bearer,
	// headers, basic and identity.
	Auth HTTPAuth `json:"auth"`
}

// HTTPAuth is one way to present a credential: a bearer token, or
// headers, or a user and password, each from a Secret of the namespace;
// or the sandbox's own identity, which has no secret (ADR 0071).
//
// +kubebuilder:validation:XValidation:rule="[has(self.bearer), has(self.headers), has(self.basic), has(self.identity)].exists_one(x, x)",message="an auth is exactly one of bearer, headers, basic and identity"
type HTTPAuth struct {
	// Bearer is a key of a Secret whose value the node sends as
	// Authorization: Bearer <value>.
	// +optional
	Bearer *SecretKeySelector `json:"bearer,omitempty"`
	// Headers are headers whose values are a Secret's.
	// +optional
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:XValidation:rule="self.all(h, self.exists_one(g, g.name.lowerAscii() == h.name.lowerAscii()))",message="two headers of the credential have the same name"
	Headers []HeaderFromSecret `json:"headers,omitempty"`
	// Basic is HTTP basic authentication, with a password from a Secret.
	// +optional
	Basic *BasicFromSecret `json:"basic,omitempty"`
	// Identity presents the sandbox's certificate (ADR 0071) in mutual
	// TLS, and adds nothing else.
	// +optional
	Identity *IdentityAuth `json:"identity,omitempty"`
}

// ServiceRef is a port of a Service of the cluster.
type ServiceRef struct {
	// Namespace is the Service's namespace.
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Namespace string `json:"namespace"`
	// Name is the Service's name.
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z]([-a-z0-9]*[a-z0-9])?$`
	Name string `json:"name"`
	// Port is the Service's port, not its pods'.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port"`
}

// IdentityAuth authenticates with the sandbox's identity, and verifies
// the server by the mesh's roots the installation was given and by the
// IDs it may present, never by its name or the WebPKI (ADR 0071).
type IdentityAuth struct {
	// ServerIDs are the SPIFFE IDs the server must present one of.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:items:Pattern=`^spiffe://[^/]+/.+$`
	ServerIDs []string `json:"serverIDs"`
}

// SecretKeySelector is a key of a Secret of the credential's namespace.
type SecretKeySelector struct {
	// Name is the Secret's name.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	Name string `json:"name"`
	// Key is the key of the Secret's data whose value is sent.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[-._a-zA-Z0-9]+$`
	Key string `json:"key"`
}

// HeaderFromSecret is a header whose value is a Secret's.
type HeaderFromSecret struct {
	// Name is the header's name. Host, the hop-by-hop headers and those
	// beginning with Proxy- are the node's to set.
	// +kubebuilder:validation:MaxLength=256
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9!#$%&'*+.^_|~-]+$`
	// +kubebuilder:validation:XValidation:rule="!(self.lowerAscii() in ['host', 'connection', 'keep-alive', 'proxy-connection', 'transfer-encoding', 'te', 'trailer', 'upgrade']) && !self.lowerAscii().startsWith('proxy-')",messageExpression="'the credential may not set the header ' + self + ': the node sets it'"
	Name string `json:"name"`
	// SecretRef is the key of a Secret whose value the header has.
	SecretRef SecretKeySelector `json:"secretRef"`
}

// BasicFromSecret is HTTP basic authentication.
type BasicFromSecret struct {
	// User is the user's name; it has no ":".
	// +kubebuilder:validation:Pattern=`^[^:]*$`
	User string `json:"user"`
	// PasswordRef is the key of a Secret whose value is the password.
	PasswordRef SecretKeySelector `json:"passwordRef"`
}

// HTTPCredentialStatus says whether the credential can be served.
type HTTPCredentialStatus struct {
	// Conditions say whether the credential can be served. They are not
	// written yet: a sandbox's condition CredentialsServed says whether its
	// credentials were served.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// HTTPCredential is an API and the credential for it, which sandboxes of
// its namespace use without holding it (ADR 0070).
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=httpcred,categories=feos
// +kubebuilder:printcolumn:name="Host",type=string,JSONPath=`.spec.host`
// +kubebuilder:printcolumn:name="Upstream",type=string,JSONPath=`.spec.upstream`
// +kubebuilder:printcolumn:name="Service",type=string,JSONPath=`.spec.service.name`
// +kubebuilder:printcolumn:name="Mode",type=string,JSONPath=`.spec.mode`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type HTTPCredential struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// Spec is the API and how the node presents the credential to it.
	Spec HTTPCredentialSpec `json:"spec,omitempty"`
	// Status says whether the credential can be served.
	Status HTTPCredentialStatus `json:"status,omitempty"`
}

// HTTPCredentialList is a list of HTTP credentials.
//
// +kubebuilder:object:root=true
type HTTPCredentialList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []HTTPCredential `json:"items"`
}

func init() {
	SchemeBuilder.Register(&HTTPCredential{}, &HTTPCredentialList{})
}
