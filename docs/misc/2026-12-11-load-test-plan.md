2026-12-11 A load test for FeOS sandboxes on Kubernetes: the plan
=================================================================

A plan, not a result: nothing here is measured yet, except where a
number is taken from the startup series of the same day
([2026-12-11-sandbox-startup.md](2026-12-11-sandbox-startup.md)). What
the code "suggests" was read on master 9d159f3a and is a hypothesis
until a test shows it.

The aim: know where FeOS on Kubernetes stops scaling, on which side
(control plane or node), and why, so that a scaling strategy rests on
measured limits. We start with three tests:

1. **The control plane alone, under churn and under a standing
   population**, with nodes that are faked.
2. **One node alone, under churn and under a standing population**, a
   real metal node driven without the Kubernetes control plane.
3. **Tool calls through the leader**, first with faked guests, then
   with one real node.

## What we want to know

- How many sandboxes can be created and deleted per minute, and where
  the limit is: control plane or node.
- How many tool calls per second the sandbox API carries, of which
  kinds.
- How many sandboxes can run at once, with long-running processes in
  them, per node and per control plane.
- How the start latency of a sandbox changes with the number of
  sandboxes there are, and with the rate at which sandboxes come and
  go, each split into the control plane's part and the node's.

## The layers

Workers are never each other's peers, and everything that decides runs
at the leader. So the system falls into layers that can be loaded one
at a time, and only one of them needs real hardware.

| # | Layer under test | Real | Faked | Answers |
|---|---|---|---|---|
| A | Control plane: reconciler, placement, fleet | controller, API server, etcd | nodes | sandboxes and nodes per leader, create and delete throughput, storms |
| B | Sandbox API and data path: calls, streams, port forwards, served ports | controller, token and access reviews | nodes with a fake guest | calls per second and bytes through the one leader |
| C | Kubernetes API and etcd | the API server of the target platform (a Gardener shoot) | nodes | object sizes, event volume, watch and list costs |
| D | One node: feosd, diskd, Firecracker, nftables, TAP | 1 to 3 metal nodes | nothing | sandboxes per node, creates per second per node, pause and resume storms |
| E | Object store: hibernate, restore, bake, sweep | S3, 1 or 2 nodes | for the sweep, a bucket filled synthetically | checkpoint throughput, the sweep's run time over millions of chunks |
| F | What is outside: registry, NAT and conntrack, the resolver | as needed | | registry rate limits, egress per node |
| G | A small soak, end to end | everything, few nodes | | whether the parts add up |

The capacity model is then: sandboxes per node (D) × nodes per control
plane (A) × calls per second (B), bounded by C and E.

## A thousand nodes without a thousand machines

- **The fake node exists.** `go/internal/testnode`, with the command
  `go/cmd/ferun-testnode`, is a Go implementation of what feosd does
  on the wire: it joins, keeps its node connections and its uplink,
  holds pods in memory with feosd's rules, has a fake guest, a fake
  object store that nodes share, and a script that injects faults
  (crash, partition, delays).
- **A node joins without a kubelet.** The controller makes a
  `SandboxNode` for every Kubernetes `Node` object that carries the
  pool's label, whether a kubelet runs behind it or not. With
  `--join=token` (the flag's default; the base deploys `--join=pod`)
  it writes a join token per node into a Secret, which the fake node
  joins with. So: Node objects by `kubectl`, tokens from the Secret,
  fake nodes as ordinary pods.
- **Not tried yet.** The Kubernetes control plane was never run
  against `testnode`; its tests use fake clients. Whether the sandbox's
  credentials (HPKE), the traffic records' stream and the bakes'
  reports pass is the first thing to find out.
- **One node per process today.** `ferun-testnode` runs one node. A
  fleet in one process needs a small command of its own. `testnode` is
  internal to the `go/` module, so that command lives there, or the
  package is published as ADR 0069 does for others.
- **Size.** A fake node reports 64 GiB by default; the control plane
  books 60 % of it, which is 19 sandboxes of the default 2 GiB. For a
  node like v10's (i7i.metal-24xl, 768 GiB, 230 default sandboxes) the
  fake reports that memory (`--memory`).
- **Realism.** The fake's delays are set from the startup series: the
  node's part, CreatePod until running, is 393 ms (median). Every
  series runs twice, with no delay (the control plane's ceiling) and
  with the measured one.

## How load is applied and read

- **Open loop.** The generator sends at a fixed rate and does not wait
  for answers. A generator that waits is slowed by a slow system, and
  the latency it reports is better than what a caller would see.
- **Rate steps.** 1, 3, 10, 30, 100, 300, 1000 per second, each for
  five minutes after a warm-up. A step is past the limit when the
  controller's queue depth, or the count of sandboxes not yet Ready,
  still grows at its end; the limit is the last step where it does
  not.
- **Latencies.** Create until Ready as a watch sees it; Create until
  the first process runs in the sandbox; Delete until the object is
  gone. Median, p95, p99, with n stated.
- **A population is held in one phase.** Running, paused and
  hibernated sandboxes cost differently, so a population is all of
  one kind, fixed by the sandbox's own idle times.
- **Three setups for one series.** Control plane alone (fake nodes);
  node alone (a real node, driven directly); the whole (real node,
  real control plane, with `startupbench`'s step-by-step join of the
  controller's log, the events and feosd's log). The third says
  whether the first two add up.

## What the code suggests

Read, not measured. Each is a hypothesis one of the tests confirms or
drops.

| # | Where | What | Would show as |
|---|---|---|---|
| 1 | `kubernetes/internal/sandbox/reconciler.go:183` | The sandboxes have one reconcile worker, on purpose (ADR 0070: the leader books, so placement needs no lock). Every create, delete, pause and look runs through it, one after another. | A ceiling on creates per second for the whole cluster, whatever the number of nodes. With the controller's 58 to 65 ms per create from the startup series, about 15 a second. |
| 2 | `reconciler.go:993`, `crates/services/pod-service/src/pods.rs:803` | A delete calls `DeletePod` inside that worker and waits for it. feosd answers after the containers ended, at most 10 s after SIGTERM. In feosd's log on v10 (2026-12-10, the startup series, `sleep infinity`) all 70 deletes of a running sandbox waited the full 10 s. | Each delete of a running sandbox whose main process does not end on SIGTERM holds the worker for 10 s: no create, pause, hibernation or restore anywhere in the cluster meanwhile. Calls to running and paused sandboxes go on. Deletes of paused sandboxes do not wait. The node half is seen, the controller half is read only. |
| 3 | `kubernetes/internal/sandbox/spec.go:307` | `place` lists every sandbox of the cluster from the API server, not from the cache, at every create and every restore. | The cost of a create grows with the population; bringing up N sandboxes costs N². A wake of many hibernated sandboxes takes this path too. |
| 4 | `reconciler.go:273`, `:790` | Every running sandbox is looked at every 15 s with a `GetPod` call to its node, in the one worker. | N/15 calls a second in series: at 2 ms each, about 7,500 running sandboxes fill the worker. Paused ones are read from the cache; hibernated ones are looked at once a minute. |
| 5 | `kubernetes/internal/sandbox/pull.go:75` | For an image with a pull secret, every create asks the registry for a token, two HTTP requests, nothing cached, inside the worker. | Creates of private images an order slower than of public ones, and a slow registry holds the worker. |
| 6 | architecture page, "Leader and failover" | The sandbox API, the served ports, the entrance and every uplink are at the leader. | The data path grows only with the leader's own size. |
| 7 | `crates/fleet-client/src/node.rs:54`, `go/internal/nodelink/registry.go:565` | A node connection takes 1024 HTTP/2 streams, and the leader uses one connection per node. | Calls, exec streams and port forwards held open on one node queue past 1024. |
| 8 | `kubernetes/internal/sandboxapi/auth.go:135` | An access review is kept 10 s, per caller, sandbox, subresource and verb; past 10,000 entries the whole map is dropped. | With many sandboxes called at once, an access review at the API server for nearly every call. |
| 9 | `kubernetes/internal/sandbox/calls.go:101` | Every call writes an Event, up to 2 a second per sandbox after a burst of 120. | Thousands of Event writes a second at the API server when many sandboxes are busy. |
| 10 | `spec.go:307`, architecture page, "On a worker" | Placement books memory only, 60 % of a node. vCPUs and disk are not counted. | Sandboxes with busy processes show as latency on a full node, not as `NoCapacity`. |
| 11 | `pods.rs:3208` | feosd writes the pods' network rules from the list of all its pods at every create and delete. | A node's create and delete time grows with the sandboxes on it. |
| 12 | startup series | Docker Hub allows 100 pulls an hour per egress address without a login. The control plane's question for an image's digest did not count against it when measured; the first sandbox of an image, which pulls and bakes it, does. | Many different images not yet baked run into the limit. |

Not a limit, though it looks like one: the controller's Kubernetes
client is not throttled on its side. controller-runtime 0.21 switches
the client's rate limit off and leaves it to the API server's
priority and fairness. What the API server lets through is then part
of layer C.

## Test 1: the control plane alone

**Question.** How many creates and deletes a second does one leader
carry, how many sandboxes and nodes, and how does a create's latency
grow with both?

**Setup.** A cluster with a real API server and etcd, sized as the
target's (a Gardener shoot; kind for the first runs). The controller
manager as deployed, with `--join=token`. Fake nodes: 10, 100, 1000,
each reporting 768 GiB. No real worker.

**Series.**

| Series | Population | Load | Read |
|---|---|---|---|
| 1a Throughput | none | creates at the rate steps, each sandbox deleted 30 s after its Ready | the limit in creates and deletes a second |
| 1b Population | 1k, 10k, 50k, once each running, paused, hibernated | 1 create a second | create latency against the population |
| 1c Surface | 1k, 10k | churn at three rates below 1a's limit | create latency against both |
| 1d Nodes | 10k running | 1 create a second, on 10, 100 and 1000 nodes | what the number of nodes costs by itself |
| 1e Delete | 1k running | deletes at the rate steps, the fake node answering at once and after 10 s | hypothesis 2 |

Each with the fake's delay at zero and at 393 ms. 1a also with an
image behind a pull secret (hypothesis 5), against a registry in the
cluster.

**Measured.** At the generator: the latencies above. At the
controller: `workqueue_depth`, `workqueue_queue_duration_seconds`,
`controller_runtime_reconcile_time_seconds`,
`feos_sandbox_transitions_total`, CPU and memory of the leader. At the
API server: request rates and latencies by verb and resource, etcd's
size.

**Checks.** Hypotheses 1 to 5.

**To build.**

- A fleet command: N fake nodes in one process, with a delay per pod
  call (create, delete) that can be set.
- A load generator, `kubernetes/cmd/loadgen`, next to `startupbench`:
  open loop, rate steps, a population to hold, the latencies as
  histograms and as raw rows.
- In the controller, two histograms that are missing: the time of
  `place`, and the time of a call to a node by method.

**Done when** each series has its curve, and the first limit is named
with the place in the code that sets it.

## Test 2: one node alone

**Question.** How many creates and deletes a second does one node
carry, how many sandboxes at once, and how does a create's latency on
the node grow with both?

**Why apart from the control plane.** If hypothesis 1 holds, the
control plane passes about 15 creates a second. A node with 96 cores
very likely does more, and the whole stack would then measure the
controller a second time.

**Setup.** One metal node as v10's (i7i.metal-24xl, Firecracker,
feos-node of the commit under test), not shared with anyone for the
time of the test. A driver calls the node's `PodService` directly:
`CreatePod`, the pod's events until running, an exec, `DeletePod`.
Two ways to reach feosd, the cheaper one to be found out first: its
own gRPC address, as the integration tests in
`crates/feos/tests/integration` use it, or a minimal control plane
built on the published `go/nodelink` and `go/pki`. The sandbox is the
startup series' own: 2 vCPU, 2 GiB, `python:3.13-slim` from a baked
layer, so the numbers compare with its 524 ms.

**Series.**

| Series | Population on the node | Load | Read |
|---|---|---|---|
| 2a Throughput | none | creates at the rate steps, deleted after 30 s | the node's limit in creates and deletes a second |
| 2b Density, idle | 50, 100, 200, 230, then on until creates fail | 1 create a second; processes `sleep infinity` | create latency and exec round trip against the population; the number at which the node gives out, and what gives out |
| 2c Density, busy | the same | the same; every sandbox keeps one vCPU busy | what hypothesis 10 costs |
| 2d Surface | 100, 200 | churn at three rates below 2a's limit | create latency against both |

230 is what the control plane would book on this node; the driver
books nothing, so 2b goes past it.

**Measured.** Per create, the steps of the startup series from
feosd's log: created until the disk, disk until Firecracker,
Firecracker until attached, the guest's container start; the delete's
time; the time of a write of the network rules (hypothesis 11). On
the host: CPU, memory, pressure (PSI), diskd's cache and I/O, the
count of TAP devices and ublk devices.

**Checks.** Hypotheses 10 and 11, and whether the node or the control
plane is the lower limit.

**To build.** The driver; a script that joins feosd's log into steps
under load, from `kubernetes/hack/startupbench/analyze.py`.

**Done when** the node's limits are named: creates a second, deletes
a second, sandboxes at once idle and busy, each with what set it.

## Test 3: tool calls through the leader

**Question.** How many calls a second does the sandbox API carry, how
many held open at once, and what does a call cost the API server?

**Setup.** As Test 1, with running sandboxes on fake nodes whose guest
answers an exec at once without running anything (the fake node's
`FakeExec`): the leader's ceiling. Without it the fake guest runs every
command as a process of its own host. Then the same generator against sandboxes on the one
real node of Test 2, through the real control plane: the guest's part.

**Series.**

| Series | Sandboxes | Load | Read |
|---|---|---|---|
| 3a Short calls | 100, 1k, 10k running | exec of `true` at the rate steps, spread evenly | the limit in calls a second; call latency |
| 3b One sandbox | 1 | the same on one sandbox | the limit of one sandbox and one node connection |
| 3c Payload | 1k | file writes and reads of 4 KiB and 1 MiB | bytes a second through the leader |
| 3d Held open | 1k on one node, 10k on ten | exec streams held open: 100, 1000, 2000 per node | hypothesis 7 |
| 3e Callers | 10k | 3a with one token, and with 1000 different ones | hypothesis 8 |

**Measured.** At the generator: latency per call, errors by kind. At
the controller: `feos_sandbox_calls_total`,
`feos_sandbox_call_seconds`, `feos_sandbox_wake_seconds`, CPU and
memory of the leader, open streams per node connection. At the API
server: token reviews, access reviews and Event writes a second
(hypotheses 8 and 9).

**To build.** The load generator's call mode: REST first, MCP after.

**Done when** the limits are named in calls a second, in streams held
open, and in API server requests per call.

## Order

Before anything else, the one worker (hypotheses 1 and 2): it is
benchmarked, changed and benchmarked again, as
[2026-12-11-one-worker-work-plan.md](2026-12-11-one-worker-work-plan.md)
says. Until then every curve of the control plane shows that one
limit. Its bench is the start of Test 1's. Then:

1. A spike: `ferun-testnode` against the Kubernetes controller on
   kind, one node, one sandbox, create, call, delete. It decides
   whether the fake node needs work first.
2. Test 1. It needs no hardware, the first limits are expected there,
   and its fleet command and load generator carry Test 3 and the later
   storms.
3. Test 2, beside Test 1: it shares nothing with it but the load
   generator's reporting.
4. Test 3, on Test 1's setup.

## After these three

- **Object store (E):** hibernations and restores at a rate, many at
  once on one node, bakes of many images, the sweep over a full
  bucket.
- **Storms (A):** a node with hundreds of sandboxes gone, a drain,
  thousands of hibernated sandboxes called at once, a failover of the
  leader, a restart of the controller with a full cache.
- **API server and etcd (C):** on the target platform, with the Event
  volume Test 3 finds.
- **The whole (G):** one series at a rate below both limits, read with
  `startupbench`, to see that the control plane's part and the node's
  add up; then a soak of days with an agent's pattern (create, a burst
  of calls, pause after 15 s, hibernate after 2 minutes, a call
  later).

## Open

- **The target.** No number is set. Assumed until one is: 1000 nodes,
  100,000 running and 1,000,000 hibernated sandboxes. The example in
  the discussion, 1000 creates and deletes a second, is the top rate
  step.
- **Where Test 2 runs.** v10's metal node is shared; a test to the
  node's limit needs one of its own.
- **Where the fleet command lives:** in `go/`, beside
  `ferun-testnode`, or `testnode` is published.
- **The one worker.** If Test 1 confirms hypotheses 1 and 2, the
  decision of ADR 0070 behind it is the first to talk about: placement
  in series, the rest beside it.
