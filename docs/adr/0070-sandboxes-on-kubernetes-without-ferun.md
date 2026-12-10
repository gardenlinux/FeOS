# ADR 0070: Sandboxes on Kubernetes without FeRun: a control plane of Kubernetes controllers, in this repository

**Status:** Accepted · **Date:** 2026-12-08

FeOS's pods run as agent sandboxes of a Kubernetes cluster under a
second control plane beside FeRun: `feos-controller-manager`,
Kubernetes controllers whose state is the cluster's objects and nothing
else. A sandbox is an object of its namespace in the API group
`sandbox.feos.neonephos.org`. It is used at the control plane's sandbox
API, admitted by the cluster's RBAC, with FeOS's tools as REST and as
MCP. It pauses, hibernates into an object store and comes back on a
call. It is outside the cluster's network and reaches what it declares,
its credentials stay on its node, and what it does goes to the cluster's
logging. The workers run FeOS's own `feos-node`, which speaks FeOS's
protocol unchanged and knows nothing of Kubernetes. The control plane
lives in this repository, in `kubernetes/`, a Go module of its own built
against the node of the same commit, so that FeOS runs without FeRun
from what this repository publishes. How a sandbox's identity meets a
service mesh is ADR 0071.

## Context

- FeOS builds two products on one platform of pods (ADR 0001), with
  FeRun as their control plane (ADR 0015): an API of its own, a
  database, people and projects, a container service.
- Teams that run a Kubernetes cluster want agents' tools to run there
  in something stronger than a shared kernel, with credentials the code
  cannot read and a network it cannot use freely. They want sandboxes
  as part of the cluster, as objects under its RBAC, with its logging
  and its identities, and no second platform with its own people and
  database beside it. The work is bursty, and what an idle sandbox
  costs decides the price.
- FeOS has what such a sandbox needs below the control plane: microVM
  pods (ADR 0004), suspend, hibernation and restore (ADR 0008),
  credentials on the host (ADR 0014, ADR 0028), reachability from
  declarations (ADR 0012), traffic records (ADR 0013), and a pod per
  worker on a cluster that replaces its nodes (ADR 0020).
- A control plane other than FeRun can stand where `ferund` stands:
  ADR 0069 published the nodes' port, the CA, pods' IDs and the tool
  baseline, and ADR 0068 lets a node join with a token the control
  plane reviews.
- A Kubernetes cluster has a replicated store with watches, optimistic
  concurrency, leases, an identity for every pod and an authorizer. Its
  API is built for state that changes at the pace of operations, not of
  traffic: an object or a write per tool call would load the API server
  with the agents' work.
- Kept in a repository of its own, such a control plane had to stay on
  the node's commit by hand: a sandbox's identity for a service mesh
  took a change of the node, a bump of the required module, a node
  image of that commit, and then the controllers.
- ADR 0002 lays this repository out by language, with Go under `go/`.
  A module nested under `go/` has an import path there and could import
  `go/internal`, which ADR 0069 keeps from other control planes.

## Decision

### What it is, and what it is not

- **A sandbox is one FeOS pod with one container**, made from an image
  its owner names. Nothing runs in it by itself: the work comes through
  calls. A sandbox lives for one call or for weeks, and its files and
  processes stay with it across pauses.
- **Kubernetes is the interface, FeOS the runtime.** The cluster's
  owner works with objects, RBAC, namespaces, quotas, `kubectl` and
  GitOps tools. A sandbox is not a Kubernetes pod: the kubelet does not
  run it, the scheduler does not place it, the cluster's network does
  not carry it.
- **The cluster provides** identity and authorization, Secrets,
  logging, monitoring and the registry. The control plane brings an
  object store and nothing else.
- **Not offered**: a container service, a network between sandboxes,
  traces, accounts or billing, an agent, volumes beyond a sandbox's own
  disk, devices passed into a sandbox.

### Where it lives

- **`kubernetes/`** at the top of the repository, the third directory
  of its own beside `feid/` and `fechat/` (ADR 0002): the controllers,
  the sandbox API, the API types and CRDs, the admin UI, the `kubectl`
  plugin, the deployment base and its architecture page.
- **A Go module of its own**, `github.com/gardenlinux/feos/kubernetes`,
  which requires `github.com/gardenlinux/feos/go` and replaces it by
  `../go`: it always builds against the node's protocol and the
  published packages of the same commit. Its import path is outside
  `go/`, so the compiler refuses `go/internal`; it reaches FeRun only
  through ADR 0069's packages and `go/gen`.
- **Its dependencies are its own fixed list**, the Kubernetes client
  libraries and controller-runtime among them. None of them enters
  FeRun's module.
- **One version.** The control plane's images are built from this
  repository at the node's commit and published beside the node's
  image, under the same tag. An installation names one version for its
  nodes and its control plane; the deployment base names no build of
  its own.
- **Installations stay outside.** The base names no domain, bucket or
  cluster, and its sizes are defaults. What a cluster sets lives with
  the cluster's owner.
- **Not here**: a second FeChat. The chat client for this control plane
  becomes a backend of `fechat/`, not a copy of it (BACKLOG).

### The API: two kinds in a namespace

- **`Sandbox`**, one microVM and its state; **`HTTPCredential`**, an API
  paired with the Secret that admits to it. The group is
  `sandbox.feos.neonephos.org`, version `v1alpha1`, and the control
  plane's labels and annotations take the same prefix. Two
  cluster-scoped kinds are the control plane's own: a node's record and
  an image's bake.
- **A sandbox states its whole spec.** Templates are the client's
  business: a client that makes sandboxes of one purpose keeps what
  they share itself and writes it into each sandbox. The control plane
  adds the installation's defaults, the size and the idle times, to
  what a sandbox leaves out, and keeps the result in the status as the
  sandbox is made.
- **The spec** says the image and its pull secrets, the microVM's
  vCPUs, memory and disk, the workdir, environment and command, egress,
  HTTP credentials, idle times and ports. Image, pull secrets, size,
  workdir, environment, command and egress are fixed at creation:
  another image is another sandbox. Credentials, idle times and ports
  change in place. Nothing else of a pod's spec exists, so no field is
  half honoured.
- **The spec has no phase.** A sandbox runs because somebody calls it
  and sleeps because nobody does. **The status is the control plane's**:
  the phase (`Pending`, `Running`, `Paused`, `Hibernated`, `Expired`,
  `Failed`, `Lost`), the node, the pod's ID, the image by digest, the
  checkpoint, the last use, the endpoints, and conditions a person can
  read.
- **A delete** ends the microVM and makes its checkpoint garbage for
  the sweep, under a finalizer. A sandbox whose owner reference names
  the caller's object goes with it.
- **The cluster's RBAC** says who makes, reads and deletes sandboxes;
  a ResourceQuota how many a namespace holds. What one sandbox may
  have at most, its vCPUs and memory, is bounded by the CRD.
- **What the object alone decides is the CRD's**: the fields fixed at
  creation, the bounds and the egress blocks are validation rules of
  the CRDs (CEL), which hold for every writer and which `kubectl
  explain` documents with the API types' doc comments. A
  ValidatingAdmissionPolicy checks only what needs the cluster's
  authorizer: the right to use a credential.

### The control plane is controllers over the cluster's API

- **One program in replicas**, a Deployment, with no state of its own:
  caches of the objects, the nodes' connections and a Lease. One replica
  leads, and the others stand by for the Lease. It registers no API
  server and has no database.
- **The API takes transitions, not traffic.** A sandbox's status is
  written when its phase, node, conditions or endpoints change, a
  node's when it joins, renews, drains or goes and with its report
  every few minutes. No tool call writes an object but the two that
  serve ports; a sandbox's last use is held in memory from the sandbox
  API's calls and written with the transition it leads to. Calls are
  Events, limited in rate per sandbox.
- **The leader, by a Lease**, does what must be done once and what
  needs the nodes' reports: placement and the room booked on a node,
  the idle policies, the expiry, a node's drain and loss, the sweep of
  the object store, the nodes' uplinks, and the sandbox API. The room
  booked is the sum of the sandboxes' statuses, counted at every
  placement.
- **A resume needs no placement**, since a paused sandbox kept its
  room: the leader resumes the pod on its node and writes the
  transition under the sandbox's `resourceVersion`. A restore is placed
  as a new sandbox is.

### The nodes speak FeOS's protocol

- **`feosd` connects as it connects to FeRun**: it dials every
  replica, joins, speaks `feos.fleet.v1` on its uplink and serves the
  `feos.*` APIs on the connection it opened (ADR 0015). The control
  plane implements the fleet's calls whole and adds no message of its
  own; a change of the protocol is made with both control planes in
  mind.
- **A node's uplink goes to the leader**: a replica that does not lead
  refuses it, and the node moves on. The reports the policies read
  arrive where the decisions are made.
- **A node joins as its pod** (ADR 0068): it presents its pod's
  projected service account token, the control plane has the cluster
  review it and checks that the node the review names is the node that
  asks. A token of another account, audience or a pod that is gone
  joins nothing, nor a node outside the pool for sandboxes. The
  cluster's onboarding of the worker is the node's, and the base makes
  no join token; tokens the control plane issues remain for a cluster
  whose pods have no bound ones.
- **`feosd` learns nothing of Kubernetes.** It holds no credential for
  the cluster's API and knows no `Sandbox`; a sandbox reaches it as a
  pod's spec with the sandbox's namespace, name and UID as labels.
- **Credentials are issued for placed pods only**: a pod's certificate
  and sealed credentials go to the node the sandbox's status names.
  The control plane is the installation's issuer (ADR 0014), with a CA
  whose key is a Secret of its namespace.
- **A node is given its address range and never a peer**: there is no
  network between nodes for sandboxes.
- **Nodes come and go with the cluster.** A cordoned node is drained:
  the leader hibernates its sandboxes, which come back elsewhere on
  their next call. A node that is gone is removed.

### A sandbox is used at the sandbox API

- **Two APIs and no third.** Sandboxes are made, read, changed and
  deleted in the cluster's API. They are used at the sandbox API, a
  listener of the leader behind a Service of the cluster, with a
  certificate under the installation's CA, whose roots the control plane
  publishes in a ConfigMap of every namespace. No call is an object, and
  none passes the cluster's API server.
- **A sandbox's address follows from its name**:
  `/v1/namespaces/{namespace}/sandboxes/{name}` at the sandbox API. A
  client that made a sandbox calls it at once, and the call waits while
  it comes up.
- **The caller is the cluster's.** A call carries a service account's
  token for the sandbox API's audience; the sandbox API has the cluster
  review it and asks, by an access review on the sandbox, whether the
  caller may: `sandboxes/exec` `create` for commands and tools,
  `sandboxes/files` `get` and `update` for files,
  `sandboxes/portforward` `create` for a port forward,
  `sandboxes/expose` for serving ports. A Role says who may work in a
  namespace's sandboxes apart from who may make them, and one with
  `resourceNames` admits to one sandbox. There are no tokens of the
  control plane's own.
- **The tools are FeOS's baseline** (ADR 0069), one copy: each a REST
  route under the address, and all of them as one stateless MCP server
  at `/mcp`, which offers the tools the caller's rights admit. A tool
  that ran is an answer, whatever its exit code; a call that could not
  be made is an error that says whether a retry helps. The sandbox API
  adds no tool of its own but the two that serve ports, no terminal, and
  no call that outlives its request.
- **A call wakes the sandbox** and counts as use: a paused one is
  resumed, a hibernated one restored, and the caller sees one call that
  took longer. A broken stream is the caller's to open again; the
  sandbox API keeps nothing between calls.

### Served ports

- **A port is served** at `<port>--<sandbox>--<namespace>` under a
  domain of the installation, behind the cluster's gateway, to whoever
  has the name, when the spec names it or when a caller with
  `sandboxes/expose` exposes it. The sandbox API carries a request to
  the port on the sandbox's loopback through FeOS's port forward, as a
  pipe, and the request wakes the sandbox and keeps it awake. A name
  longer than a DNS label is not served, and the status says why.
- **The spec decides whether calls may expose ports**: `exposeByCall`,
  `Allowed` by default or `Denied`. Where it is denied, the sandbox API
  offers no tool to expose, refuses the route, and serves no port a call
  exposed before; the ports of the spec are served either way. A sandbox
  whose spec names its ports and denies exposing by call is reached from
  outside as its spec says, whatever token calls it.
- A port whose spec names its clients is served to them alone, inside
  the cluster (ADR 0071).

### Idle: pause, hibernate, expire

- **Three idle times** from the end of the last call, with the
  installation's defaults and bounds: after `pauseAfter` the sandbox is
  suspended on its node and holds no memory; after `hibernateAfter` it
  is a checkpoint in the object store and holds nothing in the cluster
  but its object; after `expireAfter` it expires as ADR 0065 has it.
  `feosd` decides none of it (ADR 0008).
- **A paused sandbox keeps its room** on its node, so that its resume
  never waits for placement. What frees a node is the hibernation.
- **A sandbox comes back** with its memory where the node fits the
  snapshot's pins, and on its disk alone where it does not, which its
  status says. A restore that finds no room waits, with the reason.
- **The leader sweeps the object store**: live is what an object's
  status names, a sandbox's checkpoint or an image's layer. Storage
  leaves the store by the sweep, never by a delete of files.
- **A drained node** has its sandboxes hibernated, and they come back
  elsewhere on their next call; a rollout of `feos-node` suspends and
  resumes them in place (ADR 0020); a lost node's sandboxes come back
  from their last checkpoint, and one that never had one is `Lost`.

### Outside the cluster's network

- **A sandbox's network is FeOS's** (ADR 0010, ADR 0012): a link to its
  node, NAT through the node's address, the node's resolver. The
  cluster's CNI does not see a sandbox, and its NetworkPolicies neither
  apply nor are needed.
- **The cluster's pod, service and node ranges are denied prefixes**,
  which the installation gives FeOS (the base denies every private
  range) and no declaration opens; a block inside the private ranges is
  refused by the CRD. The link-local range is denied by FeOS already.
- **The cluster's names resolve, its addresses stay denied.** The
  node's resolver asks the cluster's DNS, as the node's pod does, and
  the cluster's domain is among every sandbox's names. A name answered
  opens no address.
- **`egress` is FeOS's**: the internet when it is left out, `none`, or
  domains and blocks. A service of the cluster that sandboxes are to
  call is published as for a client outside, or reached through an HTTP
  credential with the sandbox's identity (ADR 0071).
- **Nothing reaches a sandbox from the network**, and no sandbox
  another: a port is reached through the sandbox API alone.

### Credentials stay on the node

- **An `HTTPCredential` pairs an upstream with a Secret's keys**: the
  upstream, an auth (fixed headers, a bearer token, a user and
  password, or the sandbox's own identity), a mode and path prefixes,
  as ADR 0028 has them. No value stands in it. The sandbox calls it by
  its `host`, or by its name where it has none; two credentials of one
  sandbox with one host keep it from starting, and its status says
  why.
- **Using a credential is a right**: a sandbox that names one is
  admitted only if its writer may `use` that `HTTPCredential`.
  Who writes credentials decides where a Secret's value is sent; the
  shipped roles give writing credentials and reading Secrets apart.
- **The control plane reads Secrets by the namespace's leave**, a
  RoleBinding its owner makes, and seals a sandbox's set to the key of
  that run's `feos-authn` (ADR 0014). The values are in the control
  plane's memory for the sealing and in that one process on the node,
  on no disk. A changed Secret is sealed again to the sandboxes that run
  with it.
- **The node dials the upstream** under its own check of the address,
  which refuses the cluster's ranges as for the sandbox, but for the
  one address a mesh credential states (ADR 0071).

### Records go to the cluster's logging

- **Lines on standard output**, one JSON object each, naming the
  sandbox, or its pod where that is all a record knows: the leader
  writes its nodes' flows, drops, names and HTTP credentials' requests
  as it receives them (ADR 0013, ADR 0028); the sandbox API one line per
  call with its caller; the controllers one per transition. The
  cluster's log agent collects them as any pod's output; retention,
  access and search are the logging stack's.
- **Not a record**: a call's output, which goes to its caller; a
  sandbox's own output; content of any kind; traces.
- **A sandbox's life and its calls are Events** on its object, few
  enough for the API server: a call's Event names a command's first
  characters, a path or a pattern, never a file's content or a body.
  Counts are metrics for the cluster's monitoring. The lines stay the
  full record.

### Images

- **Pulled with the sandbox's `imagePullSecrets`**, read by the
  namespace's leave; a tag is resolved to a digest at creation, and the
  sandbox runs that digest for its life.
- **Baked once per cluster** into a layer in the object store (ADR
  0011, ADR 0022), which every later sandbox of the digest starts on; a
  cluster-scoped bake object per image is the catalogue and the sweep's
  list.
- **The registry is asked before every sandbox** whether the
  sandbox's own credentials may pull the image, baked or not, so that a
  shared layer is no way around a registry's rules. Its answer stands
  five minutes for the same image, named the same, with the same
  credentials, as a registry's token does (Docker Hub's): a revoked
  credential is refused no later than without it, and a tag pushed
  anew is seen that late. A restore asks nothing.

### A pool of its own

- **Sandboxes run on a worker pool that is theirs alone**: workers with
  KVM, bare metal or nested virtualization, of one machine type and one
  image, with a local disk, labelled and tainted for `feos-node` alone,
  at least two of them. One type and one image let a sandbox come back
  with its memory on any node of the pool.
- **A node's room is a share of the memory it reports**, and the
  control plane books sandboxes' memory against it and never more.
- **The pool's size is the owner's.** A sandbox that finds no room is
  `Pending` with the reason; the admin UI shows room booked against
  room there, and the control plane does not scale the pool.

## Alternatives considered

- **FeRun beside the cluster**, with Kubernetes objects as a facade
  over its API: one control plane for both. Two sources of truth to
  keep in step, and a database, people and projects in every cluster
  that wants sandboxes.
- **Sandboxes as Kubernetes pods with a sandboxed runtime**, gVisor or
  Kata behind a `RuntimeClass`: the cluster's scheduler, network and
  volumes unchanged. No hibernation into an object store, no credential
  outside the sandbox, and the cluster's network in reach by default:
  the three things a sandbox here is for.
- **The kubelet runs sandboxes**, through a CRI runtime or a virtual
  kubelet: the scheduler would place them. FeOS has no CRI adapter
  (ADR 0001), and hibernation is no state a Kubernetes pod has.
- **An aggregated API server**, with calls as subresources: `kubectl`
  would reach a sandbox at one address. A store to operate again, and
  every call through the cluster's API server, which in a managed
  cluster often runs outside the cluster's network.
- **`feosd` as a client of the Kubernetes API**, or an adapter beside
  it on the node: no connection to a control plane for placement. Every
  node, where untrusted code runs, would hold a credential RBAC cannot
  narrow, and the issuer and the sandbox API would still need the node's
  connections.
- **Join tokens made by a controller and mounted from a Secret**:
  `feosd` unchanged. A DaemonSet mounts one Secret into every pod, so a
  node could join in another's name. **The cluster's certificate
  signing requests**: a client of the cluster's API on the node.
- **The Kubernetes project's agent-sandbox API as it is**, with a pod
  template: tools written against it would work. Most of a pod template
  means nothing for a microVM; the sandbox keeps its name, so that an
  adapter stays thin.
- **A template kind**, whose fields fill those a sandbox leaves out:
  what the sandboxes of one purpose share, written once in the cluster.
  A second kind with rules of its own for the merge and for changes, a
  sandbox that reads differently from what it is, and credentials a
  template names, which admission cannot check against the sandbox's
  maker. A client keeps its templates as it keeps the rest of its
  configuration.
- **A desired phase in the spec**: declarative to read, and it fights
  the idle policy, pinning memory or lying.
- **A token per sandbox**, kept in a Secret: one header for any client.
  A second notion of who may, and whoever reads the Secret calls
  without a name in any record.
- **A sandbox as an endpoint of the cluster's CNI**, under its
  NetworkPolicies: one policy language. An integration per CNI, a
  default that reaches everything, and no egress by name, which an
  agent's sandbox needs most.
- **A sandbox names a Secret and an upstream itself**: one object less.
  Whoever may make sandboxes could send any Secret of the namespace to
  an upstream of their own. **The control plane reads every Secret**:
  no RoleBinding per namespace, and no namespace could say no.
- **FeRun's log store**, behind a queue and an index: search with
  access rules of its own. Two backing services in every cluster for
  what the cluster has. **Records as objects**: traffic in a store for
  transitions.
- **RBAC alone to keep calls from exposing ports**: nothing new. The
  right follows the caller, and a sandbox's maker does not choose its
  callers. **`Denied` as the default**: the safer start;
  every installation would lose showing what an agent built.
- **A repository of its own**, as ADR 0069 left it: the two release
  apart. The pin to one commit is kept by hand, and a change of the
  node's protocol breaks the control plane a release later.
  **Under `go/`, in FeRun's module, or nested under `go/`**: one
  `go.mod`, or ADR 0002's layout unchanged. FeRun's builds would
  compile the Kubernetes libraries, or the control plane could import
  `go/internal`.
- **A series of ADRs of its own** beside this one: the control plane
  read without FeRun beside it. Two of every number, citations spelled
  out in full, and FeOS's own decisions told again as its context.
- **A group under Garden Linux's domain**: FeOS's organisation. The
  work is NeoNephos's, and there will be no other FeOS under NeoNephos.

## Consequences

- A team gets sandboxes on its cluster with a pool and an
  installation; nothing central has to exist first, and no backing
  service but the cluster's API and an object store. A backup of etcd
  and the store together is a backup of every sandbox.
- Everything a sandbox is said to be can be read with `kubectl`, and
  what it did is in the cluster's logs.
- An agent needs the right to make sandboxes and the right to call
  them, two Roles the owner can give to different parties; a third
  party writes the credentials and Secrets.
- A change of the node and both control planes' answers to it are one
  commit, built and tested together. The repository has two control
  planes, and a change of a published package is checked against both.
- `kubernetes/` does not need FeRun to be read: it names FeRun where it
  builds on ADR 0069 and nowhere else. FeRun's joiner of a cluster's
  workers, `feos-k8s` (ADR 0020), is not this control plane.
- A leader's failover pauses placement, restores, the idle policies
  and the sandbox API's calls for the time a Lease takes to move. The
  sandbox API is in the path of every call, and whoever takes over the
  leader holds every node's connection.
- Whoever may read the installation's Secrets holds its CA's key. The
  boundary kept is the one around a sandbox, not one against the
  cluster's owner.
- A worker replaced with another kernel takes the sandboxes' processes:
  they come back on their disks alone. Files survive every update.
- A pool costs money while it is empty: two machines with KVM at least.
  Teams too small for one share a cluster that has one, in namespaces of
  their own.
- A sandbox's traffic leaves from its node's address: an upstream that
  allows by source allows every sandbox of the pool.
- The records are as durable and as private as the cluster's logs, and
  a command line put into a call is in them.
- The group is under the NeoNephos foundation's domain, the first of
  its projects to use it. The prototype's objects move to it once, with
  the move; there is no conversion between groups.

## History

- 2026-12-08: accepted with the code, which moved into `kubernetes/`.
  It gathers the decisions of a prototype that
  ran by a series of its own since 2026-12-02, on a cluster where the
  control plane was built in a repository of its own against ADR 0069's
  packages and ADR 0068's join. A sandbox's identity towards a service
  mesh, built there on 2026-12-03, is ADR 0071. Where the prototype
  built less than its own ADRs said, this ADR says what is built, and
  the rest is in BACKLOG with the prototype's open questions.
- 2026-12-10: the kind `SandboxTemplate` is gone. Templates are the
  client's business: a sandbox states its whole spec, and its status
  keeps that spec with the installation's defaults.
- 2026-12-10: the listener where sandboxes are used is named the
  sandbox API, in prose and in its names: the Service
  `feos-sandbox-api`, the flag `--sandbox-api-listen` and feos-admin's
  `--sandbox-api-url`.
- 2026-12-10: the fixed fields, the bounds and the egress blocks moved
  from the admission policy into the CRDs' validation rules, which hold
  for the control plane's writes too; the policy keeps the credential
  check. A sandbox's pull secrets are fixed as well: the control plane
  always took them from the sandbox as it was made.
