# ADR 0070: A control plane of Kubernetes controllers lives in this repository, in a module of its own

**Status:** Proposed · **Date:** 2026-12-08

The control plane that runs FeOS's pods as sandboxes of a Kubernetes
cluster, with Kubernetes objects for its state and controllers for its
decisions, lives in this repository beside FeRun: a directory of its
own, `kubernetes/`, with a Go module of its own, its own ADRs and its
own deployment base. It builds on the packages of ADR 0069 and nothing
else of FeRun's, and the compiler holds it to that. Its API group is
`sandbox.feos.neonephos.org`. Node and control plane are one commit, one
version and one release, so FeOS can be run without FeRun from what this
repository publishes.

## Context

- A node dials its control plane and serves it FeOS's APIs (ADR 0015).
  ADR 0069 published what another control plane needs to stand where
  `ferund` stands: the nodes' port, the CA, pods' IDs and the tool
  baseline. It left the other control plane in a repository of its own,
  which requires this module at a commit and runs the node image of the
  same commit.
- Such a control plane exists: Kubernetes controllers that run sandboxes
  on a cluster's own workers, a sandbox an object of its namespace, the
  agent's tool calls through a door of the control plane, hibernation
  into an object store, credentials offloaded on the node, and an
  identity that a service mesh admits. It has its own decisions, a
  series of seventeen ADRs, and runs as a prototype.
- Its features change both sides at once. A sandbox's identity for a
  service mesh took a key type and an HTTP binding in the node, a bump
  of the required module, a node image of that commit, and then the
  controllers: three steps in two repositories, with the rule to keep
  both on one commit kept by hand. A change of the node's protocol
  breaks the other repository a release later, not this one's build.
- This repository is public, the other one is not. Whoever wants FeOS
  without FeRun finds FeRun here and nothing else.
- ADR 0002 lays the repository out by language: Go under `go/`, one
  module for the control plane. A module nested under `go/` would have
  an import path under `go/` and could import `go/internal`, which ADR
  0069 keeps from other control planes.

## Decision

- **`kubernetes/`** at the top of the repository, the third directory
  of its own beside `feid/` and `fechat/` (ADR 0002): the controllers,
  the door, the API types and CRDs, the admin UI, the `kubectl` plugin,
  the deployment base, the architecture page, and its ADRs.
- **A Go module of its own**, `github.com/gardenlinux/feos/kubernetes`.
  It requires `github.com/gardenlinux/feos/go` and replaces it by
  `../go`, so it always builds against the node's protocol and the
  published packages of the same commit. Its import path is outside
  `go/`, so the compiler refuses `go/internal`: it reaches FeRun only
  through ADR 0069's packages and `go/gen`.
- **Its dependencies are its own list**, fixed as FeRun's are: the
  Kubernetes client libraries and controller-runtime among them. None of
  them enters FeRun's module, and FeRun's list does not grow.
- **Its ADRs keep their series**, in `kubernetes/docs/adr/`, numbered
  from 0001, citing this repository's as "FeOS ADR NNNN". They decide
  what is the Kubernetes control plane's; what both control planes need
  of the node is decided here, as before.
- **Its API group is `sandbox.feos.neonephos.org`**, its kinds and
  version unchanged; its labels and annotations take the same prefix.
  The names a platform owns stay that platform's, such as Gardener's
  label of a worker pool.
- **One version, one release.** The control plane's images are built by
  this repository's release with the node's version and published
  beside the node's image. An installation names one version for its
  nodes and its control plane, and the deployment base names no build
  of its own.
- **Installations stay outside.** The base is neutral: no domain, no
  bucket, no cluster's names. What a cluster sets, its Flux sources and
  its patches, lives with the cluster's owner.
- **Not here**: the Gardener extension that brings the control plane
  into a shoot, which lives in a repository of its own as Gardener's
  extensions do; and a second FeChat. The chat client for this control
  plane becomes a backend of `fechat/`, not a copy of it (BACKLOG).

## Alternatives considered

- **A repository of its own**, as ADR 0069 left it: the two release
  apart and the Kubernetes control plane can be read without FeRun
  beside it. The pin to one commit is a rule kept by hand, a change of
  the node's protocol breaks it a release later, and it is not public.
- **Under `go/`, in FeRun's module**: one module, one `go.mod`.
  FeRun's builds would compile the Kubernetes libraries, its fixed list
  would grow by them, and the new control plane could import
  `go/internal`.
- **A module nested under `go/`**: the layout of ADR 0002 unchanged.
  The import path under `go/` opens `go/internal` to it.
- **Its ADRs renumbered into this repository's series**: one series.
  Seventeen ADRs, the code's comments and the architecture page would
  change their numbers, and FeRun's decisions and the Kubernetes
  control plane's would interleave.
- **The API group `sandbox.gardener.cloud`**: the group the prototype
  has. It is Gardener's domain, and the control plane runs on any
  Kubernetes cluster.
- **A group under Garden Linux's domain**: FeOS's organisation. The
  work is NeoNephos's, and there will be no other FeOS under NeoNephos.

## Consequences

- A change of the node and the control planes' answer to it are one
  commit, built and tested together by this repository's CI.
- FeOS can be installed on a Kubernetes cluster from this repository
  alone, without FeRun, its database or its ingress.
- The repository has two control planes. A change of a published
  package is checked against both, and the README names both.
- `kubernetes/` does not need FeRun to be read: it names FeRun where it
  builds on ADR 0069 and nowhere else.
- `deploy/gardener/feos-k8s` is FeRun's joiner of a cluster's workers,
  not this control plane; the names say which is which.
- The prototype's objects move to the new group once, with the move;
  there is no conversion between the groups.
- The group is under the foundation's domain, the first of NeoNephos's
  projects to use it.

## History

- 2026-12-08: proposed.
