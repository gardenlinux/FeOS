# ADR 0072: A sandbox's output goes to a sink the installation runs, which the sandbox API gives its certificate

**Status:** Accepted · **Date:** 2026-12-08

A sandbox's own output reaches the cluster's logging through a sink
that the installation runs. The Kubernetes control plane (ADR 0070)
names the sink to its nodes, and the nodes ship every sandbox's
container output to it as they ship a pod's to FeRun's sink (ADR 0026),
unchanged, labelled with the sandbox's namespace and name. The sink is
the installation's own program: it serves the ingest that FeRun's sink
serves, hands the lines on to whatever logging the cluster has, and
answers a node only once the lines are there. It holds a certificate of
the installation's CA naming `spiffe://<trust domain>/sink/<name>`,
which the sandbox API issues, for a key the sink made, to the one
service account the installation names, on the strength of its pod's
token. FeOS brings no sink of its own for Kubernetes.

## Context

- ADR 0070 sends the control plane's records to the cluster's logging
  and keeps a sandbox's own output out of them; how that output reaches
  the cluster's logging was left open (BACKLOG). A sandbox's output
  lives in a file in its guest. The cluster's log agent reads the files
  of the kubelet's containers, and a sandbox is none.
- The node already ships the output of every running pod with log
  labels to the sink its control plane names, over OTLP with its node
  certificate; it follows each log from where the sink has it, keeps
  what the sink has not taken, and sends what a pod wrote before it
  pauses, hibernates or is deleted (ADR 0026). The control plane already
  sets a sandbox's labels at every create and restore. The node's image
  is the expensive part of a change.
- A node takes as its sink only a server whose certificate the
  platform's CA issued with the one URI of a sink, and shows its node
  certificate to it. FeRun's sink asks `ferund` for that certificate
  with a service token. A Kubernetes cluster has an identity for every
  pod and reviews its tokens; the control plane already admits nodes by
  their pod's token (ADR 0070).
- Clusters log differently: Fluent Bit to an OpenSearch, a vendor's
  agent, Loki. FeRun's sink is a store of its own, Kafka and Quickwit,
  which ADR 0070 declined for this control plane.

## Decision

### The control plane names the sink

- An installation states its sink's address, a host and a port, and
  every answer to a node's report names it; without one nothing is
  shipped. There is one sink for the installation's nodes; the cluster
  spreads them over its instances.
- A sandbox's streams are labelled with its namespace and name and the
  kind `sandbox`; the node adds its own (the pod, the container, the
  log's ID, the node). Nothing a sandbox writes becomes a label.
- What the node ships, when, at what rate, with which retries, and what
  it sends before a pause, a hibernation or a delete are ADR 0026's. The
  node is not changed for this control plane.

### The sink is the installation's

- The sink serves the ingest of the node's protocol, the logs' Export
  and the sink's positions and ends, and nothing of FeRun's reading. It
  answers an Export once the lines are kept where the installation keeps
  them, and refuses one it cannot keep yet, so that the node keeps it
  and sends it again: the guest's log is the buffer. It keeps the
  streams' positions across its own restarts, so that a sandbox that
  pauses and resumes goes on where it was and does not send its log
  again.
- It names a sandbox's lines as the cluster's logging names a pod's,
  its namespace and name, so that they are found where a pod's are.
  Retention and access are the logging's.

### The sandbox API gives the sink its certificate

- The installation names one service account. The sandbox API issues a
  certificate for the key of a signing request to a caller that brings
  that account's token for the sink's own audience, which the cluster
  reviews; any other caller gets none. The certificate is a server's,
  names `spiffe://<trust domain>/sink/<the service account's name>` and
  nothing else, lives a day, and comes with the installation's roots, as
  `ferund` answers FeRun's sink; the sink asks again at half its life.
  The key never leaves the sink's process.
- The sink admits a node by its node certificate, verified by those
  roots. It trusts the sandbox API by the installation's roots that
  every namespace has (ADR 0070).

## Alternatives considered

- **The cluster's log agent reads the guest's log**: no program of
  ours. The log is inside a microVM's disk; only the node reads it, over
  the guest's API.
- **The control plane relays the lines**, streamed from the nodes as
  the records are: no sink to run. The leader would carry every
  sandbox's output, the reason ADR 0026 keeps logs out of `ferund`, and
  a failover would lose the positions.
- **The control plane writes the sink's key and certificate into a
  Secret**, renewed by the leader: nothing for the sink to call. A key
  at rest, readable by whoever reads that namespace's Secrets, and the
  control plane writing Secrets outside its own namespace.
- **The cluster's certificate signing requests**, or its pod
  certificates with a signer of the control plane: the cluster's own
  issuance. Its API as a CA's queue for one certificate a day, and an API
  that many clusters do not serve yet.
- **A sink in `kubernetes/`**, for one logging stack: one program for
  every installation. It would choose the cluster's logging for its
  owner; the ingest is the contract, and a bridge to a given logging is
  small.
- **FeRun's labels** (`ferun.project`, `ferun.instance`): one label set
  for both control planes. FeRun's sink refuses a stream without a
  project, which this control plane does not have; the labels name what
  Kubernetes knows.

## Consequences

- A sandbox's lines are in the cluster's logging within a second or
  two of being written, by its namespace and name, and stay there after
  the sandbox is gone. Whoever reads the cluster's logs reads every
  sandbox's output; the logging's access rules are the only ones.
- A sink that is down holds nothing back and loses nothing a running
  sandbox wrote: the nodes keep their batches and the guests their logs.
  A sandbox that dies with its node loses what was not yet sent. A sink
  that loses its positions makes the nodes send a log again from its
  start, so a line may be stored twice.
- An installation runs one more program, and gives its service account
  the right to the sink's identity by naming it.
- The flags, the sandbox API's route and the certificate's form are in
  docs/architecture/sink.md, "On Kubernetes".

## History

- 2026-12-08: accepted with the code, the control plane's flags and the
  sandbox API's route for the sink's certificate. It answers ADR 0070's
  BACKLOG item on a sandbox's own output in the cluster's logging, for
  the whole installation rather than per template.
- 2026-12-10: the listener that issues the certificate is named the
  sandbox API (ADR 0070), at the Service `feos-sandbox-api`.
