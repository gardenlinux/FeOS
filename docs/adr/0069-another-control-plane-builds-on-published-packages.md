# ADR 0069: A control plane other than FeRun builds on packages this repository publishes

**Status:** Accepted · **Date:** 2026-12-03

FeOS's nodes serve any control plane that speaks their protocol, and
FeRun is one. Another one, written in Go, can now import what it would
otherwise copy from FeRun: the nodes' port, the CA with its sealing, the
pod's ID, and the tool baseline. They are four packages of `ferund`'s
module outside `internal`, beside the generated protocol, which was
importable already. Three of them alias FeRun's own packages and
publish what a control plane needs of them; the tool baseline is the
code itself, split from the runner that records, and FeRun's runner
builds on it.

## Context

- A node dials its control plane and serves it the `feos.*` APIs
  (ADR 0015). The protocol is in `proto/`, and its Go code in `go/gen`,
  which any module can import. What stands on the other end of that
  protocol is more than the messages: a listener that routes by ALPN
  and checks each node's certificate, an issuer that signs for nodes and
  seals a pod's bindings to the pod's key, the form of a pod's ID.
  FeRun has all of it, under `go/internal`, which no other module can
  import.
- The twelve tools an agent gets in a sandbox, their descriptions and
  schemas, the request each makes of a node and the rendering of the
  answers, are not the node's: the node has calls, and the tools are
  made of them above it. They lived in one package with FeRun's runner,
  which records every call, holds leases and reads the database.
- A control plane other than FeRun, such as the controllers of a
  Kubernetes cluster that run sandboxes on the cluster's own workers,
  needs both, and could only copy them. A copy of the nodes' port falls
  behind the node it serves; a copy of the tools' descriptions is a
  second set of the texts a model's behaviour hangs on.
- ADR 0057 published a module for callers of FeRun's API. This is for
  another reader: one who stands where `ferund` stands.

## Decision

- **Four packages**, in `ferund`'s module, outside `internal`:

  | Package | What it is |
  |---|---|
  | `go/nodelink` | the control plane's side of the nodes' port: the listener, node connections, the servers for uplinks and joins |
  | `go/pki` | the installation's CA: its issuer, the port's certificate, the check of a signing request, join tokens, the sealing of a pod's bindings |
  | `go/podid` | a pod's ID: its form, minting, parsing |
  | `go/baseline` | the tool baseline: names, descriptions, schemas, the call each tool makes of a node, the rendering of answers, and `Call` and `Write`, which run one on a node's connection and record nothing |

  With `go/gen`, they are what a control plane is made of besides its
  own decisions: where a pod goes, when it sleeps, who may call it.
- **`nodelink`, `pki` and `podid` alias FeRun's packages.** A type is
  the same type, a function calls the one function: there is one
  definition. The public package names what another control plane
  needs, not everything the internal one exports: the ingress
  instances' side of the port, the sink's and the workloads' identities
  stay FeRun's.
- **`baseline` is the code.** The baseline's five files moved out of
  FeRun's `tools` package, which keeps the runner and reaches the
  baseline through its exported names. `baseline` imports nothing under
  `internal`, so an importer compiles the tools without FeRun's
  database, leases or activity log. Its `Call` takes a node's
  connection, a pod's ID and a working directory, and returns the
  answer.
- **Nothing of the control plane's own behind them.** The four import
  the generated protocol, each other, and of `internal` only what they
  alias, down to the ingress instances' wire. The two errors with which
  a control plane answers the port's check of a node moved from FeRun's
  model into the port for it: the model requires the published module
  by a path inside this repository, which another module cannot follow.
  A test lists what the four import and fails on anything else.
- **In `ferund`'s module, not in the published one** (ADR 0057): these
  packages need gRPC and the generated protocol, which a caller of the
  API must not be handed. An importer compiles only what the packages
  import; the module's other requirements appear in its module graph
  and in nothing it builds.
- **Pinned to a commit.** The packages have no version of their own. A
  control plane imports them at the commit whose node it runs, as the
  node's image and FeRun are built from one commit. A name published
  here is not removed or changed in meaning without a note in the
  commit that does it.

## Alternatives considered

- **Move the three packages out of `internal` whole.** No aliases, and
  every exported name published at once, most of which another control
  plane has no use for and FeRun would then have to keep; and some three
  hundred files of this repository change an import path.
- **A module of their own**, as the published one is. It would require
  `ferund`'s module for the code and be required by it for the
  baseline, and the two would be released in step all the same.
- **The other control plane copies**, with a script that rewrites the
  import paths. It is what there was. The copy is right on the day it
  is made.
- **The baseline stays with the runner**, published as it is. An
  importer would compile FeRun's database, its leases and its activity
  log to run `ls`.

## Consequences

- A control plane in another repository has no copy of FeOS and carries
  no patch of it: it requires this module at a commit and runs the node
  image of the same commit.
- A change of a published name breaks this repository's build at the
  alias, not the importer's a release later.
- The baseline has two runners: FeRun's, with leases, retries, the
  activity log and calls that outlive their caller (ADR 0023), and
  `baseline.Call`, with none of them. A tool's request and the
  rendering of its answer are the same code under both.
- The public packages are a second place where a name is spelled. A
  function added to an internal package is not published until someone
  adds it there, which is the intent.

## History

- 2026-12-03: accepted with the code.
