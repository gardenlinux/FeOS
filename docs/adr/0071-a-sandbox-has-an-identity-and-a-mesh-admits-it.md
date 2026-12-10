# ADR 0071: A sandbox has an identity of its namespace, and a service mesh admits it by an exchange of roots

**Status:** Accepted · **Date:** 2026-12-08

Every sandbox of the Kubernetes control plane (ADR 0070) has one SPIFFE
ID, `spiffe://<trust domain>/ns/<namespace>/sandbox/<identity>`, in a
certificate of the installation's CA whose key its process on the node
holds (ADR 0014). The identity is a name its spec states, so that
sandboxes made at run time for one purpose are one caller. A
service mesh admits sandboxes once its owner has made the
installation's root an anchor of the mesh, and the installation verifies
the mesh's workloads by the mesh's roots, which it is given: two trust
domains that exchange roots. Both directions are served without a
proxy of the mesh per sandbox and without a Kubernetes object per
sandbox. A sandbox calls a service of the mesh through an HTTP
credential that its node dials in mutual TLS with the sandbox's
certificate. A client of the mesh calls a sandbox's port at an entrance
of the sandbox API, which presents the sandbox API's own ID and admits
only the clients the port's spec names. The integration implements TLS
1.3 and X.509-SVIDs and nothing of a mesh's own.

## Context

- FeOS gives every pod an identity (ADR 0014): a jailed process on the
  host makes the key at every start and asks the control plane, which
  chooses the ID. The key is Ed25519 or ECDSA P-256, as the control
  plane states for each pod.
- In a mesh a service decides who may call it by the caller's SPIFFE
  ID, read from the certificate of a mutual TLS connection; in Istio
  an `AuthorizationPolicy` names principals. A sandbox that calls such
  a service, or is called by one, needs an identity the mesh verifies,
  and has to verify the mesh's in turn.
- What Istio offers to something that is not its own proxy is promised
  differently. Stable are authorization and peer authentication,
  destination rules, service entries and a CA of the owner's. Extra
  trust anchors for workloads, with trust domains, are documented in a
  part of the mesh's configuration without a stage, and reach the
  proxies only with two switches that are environment variables of
  istiod and of the proxies. The signing service of the mesh's control
  plane, what a proxy expects of a peer beyond TLS, and the tunnel of
  the ambient mode are no interface for others.
- Istio's proxies refuse an Ed25519 certificate in the handshake, as a
  client's and as a server's, and Istio's own CA makes RSA 2048 keys
  unless its owner says otherwise.
- A sandbox is outside the cluster's network (ADR 0070): the cluster's
  ranges are denied prefixes that no declaration opens. Code in a
  sandbox that reached one proxy of the mesh could reach every service
  behind it, and ask for a signature for each.
- Agents make sandboxes at run time, with generated names. A policy
  that names a sandbox by its name names nothing that exists when the
  policy is written.
- A mesh's proxy sends, in its own mutual TLS, a server name of its
  registry's and not the one the application called, and offers its
  mesh's protocol names beside `http/1.1`.

## Decision

### The certificate

- **The control plane issues a sandbox's certificate** at every start,
  resume and restore, for a pod that the sandbox's status places on the
  asking node. It has this one URI and carries no right.
- **`identity`** is a field of a sandbox's spec, a DNS label, fixed
  when the sandbox is made; left out, it is the sandbox's name.
  Sandboxes that state the same identity are the same caller.
- **The namespace is the boundary.** Whoever may make sandboxes in a
  namespace may give them any identity of it, as whoever makes pods may
  run them as any of its service accounts. No spec reaches another
  namespace's IDs.
- **The trust domain is the installation's own**, a setting, and never
  the cluster's or the mesh's: a sandbox is not a pod of the cluster,
  and its ID does not read as one.
- **The key's type is the installation's setting**, Ed25519 or P-256
  (ADR 0014). With Istio it is P-256.

### The exchange of roots

- **The installation publishes its roots** in a ConfigMap of every
  namespace, as it does for the sandbox API's callers (ADR 0070).
- **The mesh's owner makes them an anchor of the mesh, for the
  installation's trust domain**, in the mesh's own configuration. A mesh
  whose owner did nothing admits no sandbox.
- **The anchor is not bound to the trust domain.** Istio's proxies put
  every root into one pool; an anchor's trust domains only add names a
  peer may carry. The installation's issuer names no ID outside its
  trust domain, so the boundary is that issuer, and its key is worth as
  much as the mesh's.
- **The installation is given the mesh's roots** as a setting that
  names where the cluster keeps them. It reads no object of a mesh by a
  name it knows by itself.
- **Policies are the mesh's**, written by the services' owners with a
  sandbox's ID as the principal. Both sides hold bundles, so a root is
  replaced by adding the new one before the old one goes.

### A sandbox calls a service of the mesh

```yaml
apiVersion: sandbox.feos.neonephos.org/v1alpha1
kind: HTTPCredential
metadata: {name: billing, namespace: team-a}
spec:
  service: {namespace: payments, name: billing, port: 8080}
  auth:
    identity:
      serverIDs: [spiffe://cluster.local/ns/payments/sa/billing]
```

- **`auth.identity`** authenticates with the sandbox's own certificate
  in mutual TLS 1.3, and reads no Secret. **`service`** names a Service
  of the cluster and a port, in place of an upstream, and is allowed
  with `auth.identity` alone. **`serverIDs`** are the IDs the server
  must present, verified by the mesh's roots and by nothing else.
- **The sandbox calls the credential by its name** over plain HTTP, as
  any HTTP credential, with its paths and records. Naming
  it is the right it always was: who writes credentials decides which
  services a namespace's sandboxes can be given.
- **The node dials the Service's cluster address and no other**, which
  the control plane resolves and states for this one binding, inside
  the denied prefixes and exempt from the node's check for it alone
  (ADR 0028). The sandbox's own packets stay outside the cluster's
  networks; its identity opens no address.
- **The mesh decides the rest**: its policy at the service admits the
  sandbox's ID or refuses it, and a refusal reaches the sandbox as the
  credential's error.

### A client of the mesh calls a sandbox's port

```yaml
spec:
  ports:
    - port: 8080
      clients:
        - spiffe://cluster.local/ns/shop/sa/frontend
        - spiffe://cluster.local/ns/pipelines/sa/*
```

- **`clients`** on a port of the spec lists SPIFFE IDs, each exact or
  ending in `*`. A port with clients is served at the entrance inside
  the cluster and nowhere else; at its public name the sandbox API
  answers as for a port that is not served. A port exposed by a call has
  no clients. The list changes in place.
- **The entrance** is a listener of the sandbox API at a Service of its
  own. It takes TLS 1.3 with a client certificate and nothing else,
  verifies the client by the mesh's roots, reads the one URI of its
  certificate, and refuses an ID that is not among the port's clients
  before the sandbox is woken.
- **The sandbox API presents its own identity**, `spiffe://<trust
  domain>/feos/sandbox-api`, in a P-256 certificate of the
  installation's CA that it renews with a new key, which never leaves
  its memory. A client verifies the sandbox API by that ID: the sandbox
  API speaks for the sandboxes behind it, as it does for every call.
- **A port's name at the entrance** is `<port>--<sandbox>--<namespace>`
  under a domain of the entrance's own, a setting. The sandbox API
  routes by the request's Host and serves the protocols a mesh's proxy
  offers, `http/1.1` and HTTP/2 under the mesh's names.
- **The sandbox learns who calls**: the sandbox API sets a header with
  the client's ID on every request and removes one of that name that a
  client sent. A request wakes the sandbox and is a line of the sandbox
  API's with the client's ID.
- **The mesh's owner tells the mesh of the entrance** in the mesh's own
  objects: one service entry for every name under the entrance's
  domain, and a destination rule that has the proxy use its workload's
  certificate and expect the sandbox API's ID. The integration writes
  none of them, and a client outside any mesh with a certificate under
  the given roots is admitted the same way.

### What it does not use

- No signing by a mesh's control plane, no agent or proxy of a mesh per
  sandbox, no tunnel of a mesh's own, no Kubernetes object per sandbox
  or per port. Istio's ambient mode is not served.
- No mesh is needed: any verifier given the installation's roots can
  admit a sandbox by its ID.

## Alternatives considered

- **The mesh's control plane signs, and a sandbox runs as a service
  account**: no anchor to configure, and policies written for pods
  would fit. The signing service is the mesh's own agent's, the control
  plane would mint tokens of other namespaces' accounts, and a sandbox
  would be the same principal as a pod.
- **An ID per sandbox's name alone**: no field. Policies could match
  only whole namespaces.
- **The layout of a service account in the installation's trust
  domain**, declared an alias of the mesh's: every policy for a service
  account would admit a sandbox of that name.
- **One root for both**, the installation's issuer signed by the mesh's
  root: nothing for the mesh to configure. It needs the mesh's root key,
  and puts sandboxes into the mesh's trust domain.
- **A proxy and an agent of the mesh per sandbox**, as a mesh joins a
  virtual machine: the sandbox a workload of the mesh in full. A second
  proxy per sandbox, a connection of each to the mesh's control plane,
  and an integration per mesh.
- **A TLS binding in the guest and an opening in the denied prefixes**:
  the plaintext would stay in the sandbox. The opening would be a
  proxy's address, and the sandbox's code would reach through it
  whatever that proxy serves.
- **A gateway of the mesh**, passing TLS through or ending it, at the
  sandboxes' side or the clients': stable APIs only. The services would
  see the gateway and not the sandbox, or route by a server name in a
  format of the mesh's own, which the sandbox chooses.
- **The sandbox API presents each sandbox's ID, chosen by the server
  name**, with a Service per served port so that the mesh knows each
  name: the client would see the sandbox and not the sandbox API. A new
  Service reaches the service rules of every node and the configuration
  of every proxy that sees it, by default every proxy; a sandbox that
  serves a port would change the cluster's objects, for a check of the
  server that the sandbox API's own ID already gives.
- **The sandbox presents its own certificate, and TLS ends on its
  node**: the client would verify the sandbox, and the plaintext would
  pass no program of the control plane. It needs inbound bindings,
  which FeOS has parked (BACKLOG).
- **The clients in the mesh's policy**, with the control plane as a
  workload of the mesh: the mesh's own language. The policies would
  stand in the control plane's namespace, and the control plane would
  need a mesh.

## Consequences

- A mesh's owner does one thing once; afterwards a service's owner
  admits sandboxes by naming them in a policy, and a sandbox's spec
  names who reaches each of its ports.
- **Once a mesh trusts the trust domain, its policies alone decide what
  a sandbox may do wherever it reaches one of its proxies.** Code in a
  sandbox can use its identity on connections of its own, and a gateway
  of the mesh at an address its egress allows is a way in. A mesh that
  admits every authenticated peer admits every sandbox there; its owner
  denies by default for the trust domain.
- A mesh that trusts the installation trusts its CA for every ID the
  mesh knows. The installation's CA key is kept as the mesh's own would
  be.
- The exchange stands on a setting of the mesh without a stage and on
  two switches that are no API. Should they change, the installation's
  side does not: it publishes roots and reads roots. A mesh's update is
  checked for them.
- **A service reached through a credential declares its port as HTTP**,
  by name or `appProtocol`; then its proxy takes plain mutual TLS from a
  client that is no proxy, with or without a protocol name of the
  mesh's. A service without a proxy of the mesh is not reached.
- The service sees a node's address as the source and the sandbox's ID
  in the certificate: a policy by address says nothing about a sandbox.
- A client of the mesh verifies the sandbox API, not the sandbox; that
  the sandbox API leads to the sandbox its name says is the control
  plane's word. The sandbox API and the node's process hold the
  plaintext of these requests, as of every call and every HTTP
  credential's.
- Callers from the internet have no SPIFFE ID: a public port stays open
  to whoever has its name.
- The verifiers see the identity, not which sandbox called; the records
  name the sandbox.

## History

- 2026-12-08: accepted with the code of ADR 0070. Built in its prototype on
  2026-12-03 with Istio 1.32.1 in sidecar mode, with the pod's key type
  and the HTTP binding that presents a pod's identity in this
  repository (6f3903ea). There a service under strict peer
  authentication admitted a sandbox's P-256 certificate from a worker's
  host network and matched its ID in a policy, a prefix with `*`
  included, and ended an Ed25519 one in the handshake; a mesh client
  reached a sandbox's port through the entrance with the sandbox API's
  ID, and one whose ID the port did not name was refused. The tests take
  meshes of Istio's RSA 2048 keys and of P-256 (dcf75824), and the
  entrance serves HTTP/2 under the mesh's names on any Go release.
- 2026-12-10: the identity is a name a sandbox's spec states, since
  there are no templates (ADR 0070).
- 2026-12-10: with the sandbox API's name (ADR 0070), its ID at the
  entrance is `spiffe://<trust domain>/feos/sandbox-api`, which a
  mesh's destination rule expects.
