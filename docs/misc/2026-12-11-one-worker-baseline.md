2026-12-11 The sandboxes' one worker: the baseline
=================================================

The same series after the change: [the sandboxes' workers, after](2026-12-11-one-worker-after.md).

Phases 0 to 2 of [the work plan](2026-12-11-one-worker-work-plan.md):
the fake node against the Kubernetes controller, a bench of local
processes, and the series W1 to W5 against the controller of master
9d159f3a, which reconciles every sandbox of the cluster in one worker.

The hypothesis holds. While the delete of a running sandbox waits for
its node, the controller does nothing else: 60 running sandboxes deleted
at once were gone one by one, 10.03 s apart, the last after 602 s, and
not one of the 121 sandboxes created meanwhile became Ready before the
last delete was done. Deleted while paused, the same 60 were gone in
1.4 s.

The creates' limit is lower than the plan expected: the queue grows from
6 creates a second on, not 12 to 15; the worker passes 5.5 a second once
a few hundred sandboxes are in the cluster, and fewer the more there
are, because every placement lists every sandbox from the API server
(hypothesis 3 of the [load test's plan](2026-12-11-load-test-plan.md)).
Past that rate a burst does not queue, it collapses: 4,500 creates in 4
minutes were 700 Ready 19 minutes later. With 2,000 sandboxes running,
creates at 5 a second waited 3 minutes each; that list, not the look at
every running sandbox every 15 s, is the next limit after the deletes.

## How it was measured

- **The bench**, on one shared VM (8 cores, 62 GiB; other sessions ran
  on it, see the machine's load below), without docker or kind:
  - a real `kube-apiserver` and `etcd`, the binaries of
    controller-runtime's envtest, Kubernetes 1.33.0, etcd's data on
    tmpfs;
  - `feos-controller-manager` of master 9d159f3a as a local process,
    one replica, as the base deploys it but `--join=token`, its ports on
    localhost, the idle-time defaults off, `--sweep=off`;
  - 10 fake nodes, `ferun-testnode`, one process each,
    `--pending-delay 393ms` (the node's part of a create, measured on
    v10), `--delete-running-delay 10s` (new, see phase 0), 2000 GiB each:
    room for 600 sandboxes of 2 GiB at the controller's 60 %;
  - a registry in memory on localhost with one image of 1 KiB; the
    controller asks it for the digest (cached 5 minutes), the fake nodes
    pull nothing.
- **Every run starts on an empty cluster**: the controller and the nodes
  are stopped, every Sandbox is removed (finalizers and all) with its
  events, both are started fresh. The controller's metrics start at
  zero; the API server and etcd run on.
- **The generator**, `kubernetes/cmd/loadgen`, is an open loop: it
  sends creates at a fixed rate whatever comes back, deletes by a rule,
  and watches the sandboxes with client-go. Per sandbox it records when
  it sent the create, saw it Ready (phase Running and condition Ready),
  sent the delete and saw it gone; every second it reads the
  controller's metrics, the CPU of the controller, the API server, etcd
  and the nodes, and the machine's load.
- Every sandbox states its idle times: `pauseAfter: 24h` to stay
  Running, `pauseAfter: 2s` with `hibernateAfter: 48h` to stay Paused.
- The tools: `kubernetes/hack/loadgen/` (`bench.sh`, `run.sh <out-dir>
  <series> [repeats]`, `analyze.py`, `compare.py`) and
  `kubernetes/cmd/loadgen`. How to run them is at the end.
- Times in ms unless they say s. With n near 100 or less, p99 is
  interpolated between the largest values: read it as "the worst run or
  so".

## Phase 0: the fake node against the controller

It works. One `ferun-testnode` joined with the token from the
controller's Secret `feosd-join`, a sandbox was placed on it, Running
411 ms after its create (393 of it the fake's bring-up), and deleted.
The image's bake that the fake reports was recorded (`ImageBake`). Two
gaps in the fake, both closed in `go/internal/testnode`:

- **A delete of a running pod answered at once.** feosd answers after
  the pod's containers ended, at most 10 s after their SIGTERM. New:
  `Config.DeleteRunningDelay`, `--delete-running-delay`: a `DeletePod` of
  a RUNNING pod answers after it, of a pod in any other state at once.
  With it, `kubectl delete` of a running sandbox took 10.2 s.
- **No TrafficService.** The controller streams every node's traffic
  records and retried the unimplemented service every 5 s, with a
  warning. New: a stream that stays open and sends nothing.

Not exercised, because no series needs it: HTTP credentials, a
sandbox's identity certificates, restricted egress (security groups),
calls through the sandbox API, hibernation (no object store).

What the bench fakes or leaves out:

- **The controller's Pod.** It marks its own Pod when it leads and lists
  the replicas' Pods for the addresses it gives the nodes. The bench
  makes a Pod object by hand (label `app: feos-controller-manager`,
  `status.podIP: 127.0.0.1`, Ready) and sets `POD_NAME`, `POD_IP`; no
  kubelet runs it.
- **RBAC and admission.** The controller and the generator use a static
  token in `system:masters`; the roles of the base and the
  ValidatingAdmissionPolicy of `admission.yaml` are not applied. As a
  cluster admin the controller's requests are exempt from the API
  server's priority and fairness.
- **No kube-controller-manager, scheduler or kubelet.** Nothing in the
  series needs them.
- **One replica**, not two: the second replica's node connections and
  cache are not there.

Seen on the way, not the fake's: the first sandbox of an image logs
"record a bake ... already exists" (two passes record the bake from a
cache that does not have it yet), and a deleted sandbox is often
finalized twice, the second time on the cache's stale object (its
`DeletePod` answers NotFound at once, its update fails on the UID
precondition and is logged as a reconciler error). Both cost a pass,
neither changes a result here.

## The series, expected and measured

| Series | The plan expects | Measured | Runs |
|---|---|---|---|
| W1 creates at 5, 10, 20, 40 a second | the queue grows from 12 to 15 a second on | it grows from 6 a second on: at 5 create until Ready 538 ms at the median (n = 900); at 10 the queue grows 13 items a second, 2 Ready a second; at 20 and 40 none of the step Ready within the run | 3; 6, 7, 8 a second 3 each (W1r6 ...) |
| W2 60 running deleted at once, a create every 5 s | about 10 minutes; creates wait minutes | 602 s, the sandboxes gone 10.03 s apart; the creates sent meanwhile 311 s at the median (n = 121), none Ready before the last delete | 1 with 60, 2 with 20 (W2p20: 200.7 s, creates 102.7 s, n = 82) |
| W3 the same, paused | seconds; creates as in W1 | 1.4 s; the creates after 464 ms (n = 33) | 3 |
| W4 1 create a second, deleted at Ready | 0.1 through a second, the backlog grows 0.9 a second | 0.094 through, the backlog grows 0.90 a second | 3 |
| W5 2,000 running, creates at 5 a second | slower than W1 | 187 s at the median (n = 300) against W1's 0.54 s; with 1,000 running 94 s (n = 600); the looks take 20 % of the worker at 2,000, the placements' list the rest | 1 with 2,000, 2 with 1,000 (W5p1000) |
| W0 (control of W2) 60 running, a create every 5 s | not in the plan | 494 ms (n = 36) | 3 |

For the plan's bars (phase 5), the baseline: W2's creates during the
deletes p99 602 s against W0's 532 ms with no deletes; W4 passes 0.094
a second of the 1 sent, where W1 passes all it is sent at 5 a second
(4.9 Ready a second); W1's queue starts to grow at 6 creates a second,
the worker passing 5.5 a second at most, so 5 times is 28 to 30; W5 has
no bar.

## W2 and W3: deletes of running and of paused sandboxes

Sixty sandboxes created at 10 a second, Running (W2) or Paused (W3),
then all deleted at once; meanwhile a create every 5 s until the last of
them is gone (at least 60 s). W2 ran once with 60, 10 minutes, and twice
with 20 (W2p20), 3.5 minutes each; W3 three times with 60. W0 is the
control: 60 running, 30 s quiet, a create every 5 s for 60 s, nothing
deleted (3 runs).

| | n | median | p95 | p99 | max |
|---|---:|---:|---:|---:|---:|
| W2, delete until gone, s | 60 | 306.1 | 572.4 | 596.1 | 602.0 |
| W2, create until Ready of the creates sent meanwhile, s | 121 | 311.0 | 580.0 | 602.0 | 605.0 |
| W2p20, delete until gone, s | 40 | 105.4 | 191.2 | 200.7 | 200.7 |
| W2p20, create until Ready of the creates sent meanwhile, s | 82 | 102.7 | 192.5 | 200.7 | 200.7 |
| W3, delete until gone, s | 180 | 0.7 | 1.3 | 1.4 | 1.4 |
| W3, create until Ready of the creates sent meanwhile | 3 | 1,332 | | | 1,447 |
| W3, create until Ready of the creates sent after | 33 | 464 | 479 | 483 | 484 |
| W0, create until Ready | 36 | 494 | 516 | 532 | 538 |

- **W2: one at a time, 10 s each.** The controller's log has the
  sandboxes deleted 10.03 s apart (10.025 to 10.088, n = 59; W2p20 10.026
  to 10.039, n = 38); the last was gone 602.0 s after the deletes were
  sent, in W2p20 200.7 s both times. The worker passed 0.1 sandboxes a
  second, each pass 10.0 s (its longest running reconcile, sampled every
  second), and was busy all of it; its queue grew by the creates, 0.2
  items a second, to 180.
- **Nothing else moved.** Not one of the creates sent meanwhile was
  Ready before the last delete was done (121 of 121; W2p20 82 of 82).
  0.45 to 10.0 s after it they all were (W2p20 0.01 to 4.8 s): 121
  creates in 10 s, the worker's ceiling on an empty cluster. A create
  sent just after the deletes waited for all of them; the median
  waited half.
- **W3: the same deletes of paused sandboxes took 1.4 s** (1.43, 1.40,
  1.32 s), the worker 4 % busy over the run. The creates sent after them
  were Ready in 464 ms, as in W0 with nothing deleted, 494 ms (W0's
  population, 60 created at 10 a second: 478 ms, n = 180). The one
  create of each run sent while the deletes ran took 0.65 to 1.45 s.
- **Noise:** none to speak of. W2p20's two runs end 200.713 and 200.698
  s after the deletes, their creates' medians 102.7 and 102.8 s; the
  fake node's 10 s are exact and the worker does nothing else.

## W1: creates at rising rates

Creates at 5, 10, 20 and 40 a second, 60 s each, from an empty cluster,
nothing deleted; 3 runs. The run stops 5 minutes after the last step
(the first run waited 15; in all three a create Ready later than 5
minutes after the load's end counts as never Ready).

| rate/s | sent | create until Ready, ms: n | median | p95 | p99 | max | never Ready | Ready a second in the step | queue depth's slope, items a second |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 5 | 900 | 900 | 538 | 680 | 844 | 1,428 | 0 | 4.95 / 4.95 / 4.95 | 0.06 / 0.03 / 0.09 |
| 10 | 1,800 | 895 | 71,525 | 376,289 | 433,713 | 449,229 | 905 | 2.04 / 2.02 / 2.00 | 13.2 / 13.3 / 13.3 |
| 20 | 3,600 | 0 | | | | | 3,600 | 1.07 / 1.05 / 1.08 | 20.7 / 20.7 / 20.6 |
| 40 | 7,200 | 0 | | | | | 7,200 | 0.65 / 0.62 / 0.60 | 40.4 / 40.4 / 40.4 |

- **5 a second holds.** Every create Ready, 538 ms at the median, the
  queue at most a dozen deep. The worker was 70 % busy (0.73, 0.69,
  0.74): 7.3 passes and 140 to 150 ms per create, a look every 15 s at
  each running sandbox included, into up to 300 sandboxes.
- **10 a second does not.** The queue grew 13 items a second from the
  step's first seconds, Ready fell to 2 a second, and half of the
  step's creates were not Ready 5 minutes after the load's end. The knee
  is between 5 and 6 (below).

Past the knee the controller collapses. At 20 and 40 a second no create
of the step was Ready within the run: the queue grew by what was sent,
and what the worker passed fell as the cluster filled. An excerpt of
run 2 (every 19 s; placements from the controller's log):

| s from the load's start | sandboxes in the cluster | queue depth | passes a second | ms a pass | placements a second | load Ready |
|---:|---:|---:|---:|---:|---:|---:|
| 57 | 285 | 3 | 42.6 | 20 | 5.0 | 282 |
| 95 | 652 | 528 | 15.3 | 65 | 4.3 | 378 |
| 152 | 1,546 | 1,499 | 7.1 | 141 | 2.7 | 455 |
| 247 | 4,500 | 4,485 | 2.8 | 359 | 1.5 | 520 |
| 399 | 4,500 | 4,493 | 1.9 | 510 | 1.4 | 569 |
| 541 | 4,500 | 4,498 | 1.6 | 602 | 1.2 | 597 |

Most of the passes are placements, and a placement's cost grows with
the sandboxes it lists. The worker's time per placement, in 10 s
intervals in which it was busy and nothing was deleted, the median of
the intervals, the three runs' mean:

| sandboxes in the cluster | below 500 | 500-999 | 1,000-1,499 | 2,000-2,499 | 3,000-3,499 | 4,500 |
|---|---:|---:|---:|---:|---:|---:|
| W1, ms per placement | 195 | 256 | 334 | 448 | 566 | 733 |

Every pass of the interval is counted against its placements: below 500
sandboxes the creates' other passes are a good part of it, at 4,500
there are few others. A create needs its passes one after the other,
and each waits for the whole queue: at 4,500 items and 2 passes a
second, more than half an hour a pass. The Ready at the end came at 0.2
a second, all of them creates of the first 90 s (run 2: the 28 Ready
after 400 s were sent 87 to 89 s after the start).

Noise: small. The three runs' step numbers agree within 1 to 2 % (10 a
second: medians 71,524, 71,572, 71,525 ms); the run-wide means of run 1
differ as its window was 15 minutes, not 5.

Where between 5 and 10: three more series of one step each, 60 s at 6,
7 or 8 creates a second from an empty cluster (`RATES=6 run.sh <out>
W1`, which names them W1r6, W1r7, W1r8), 3 runs each:

| rate/s | sent | create until Ready, ms: n | median | p95 | p99 | max | Ready a second in the step | not Ready at the step's end | queue depth's slope, items a second |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 5 (W1) | 900 | 900 | 538 | 680 | 844 | 1,428 | 4.95 / 4.95 / 4.95 | 3 / 3 / 3 | 0.06 / 0.03 / 0.09 |
| 6 | 1,083 | 1,083 | 644 | 4,691 | 5,545 | 5,858 | 5.55 / 5.57 / 5.53 | 27 / 26 / 28 | 0.90 / 0.95 / 0.99 |
| 7 | 1,263 | 1,263 | 1,205 | 17,503 | 18,885 | 19,686 | 5.53 / 5.60 / 5.55 | 88 / 84 / 87 | 3.5 / 3.4 / 3.5 |
| 8 | 1,440 | 1,440 | 3,645 | 30,045 | 32,961 | 34,045 | 5.53 / 5.85 / 5.48 | 148 / 130 / 151 | 5.7 / 5.0 / 5.7 |

At 6 a second the queue grows, slowly; at 7 and 8 plainly. Ready came at
5.5 to 5.8 a second at all three rates: that is what the one worker
passes into a cluster of 300 to 500 sandboxes, the knee between 5 and
6. All of these creates were Ready within 35 s, as the step was short;
the median moves between runs (7 a second: 1,487, 808, 1,203 ms), the
tail does not (p99 18.9 s pooled, the runs 18.1 to 19.4).

## W5: creates against a population

Running sandboxes created at 15 a second, 30 s quiet, then creates at 5
a second for 60 s. With 2,000, as the plan has it, a run took 20
minutes, 15 of them for the population; it ran once, then twice with
1,000 (W5p1000).

| | sandboxes running | the population Running after, s | the looks' share of the worker, quiet | create until Ready, s: n | median | p95 | p99 | max | Ready a second in the step |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| W1, the 5 a second step | 0 | | | 900 | 0.54 | 0.68 | 0.84 | 1.4 | 4.95 |
| W5p1000 | 1,000 | 275 / 269 | 0.12 / 0.11 | 600 | 93.6 | 113.3 | 115.1 | 115.8 | 1.07 / 0.97 |
| W5 | 2,000 | 920 | 0.20 | 300 | 186.8 | 208.8 | 210.6 | 211.0 | 0.33 |

- **Slower than W1 by more than two orders, and in proportion to the
  sandboxes:** 94 s at the median against 1,000, 187 s against 2,000,
  0.54 s against none.
- **Not the looks.** In the 30 s before the load the worker did 67 to
  82 passes a second for 1,000 running sandboxes and 138 for 2,000, 1.4
  to 1.5 ms each: 11 to 12 % of the worker for 1,000, 20 % for 2,000.
  That leaves 80 % or more for the creates.
- **The placements.** The worker's time per placement against 1,000 to
  1,499 sandboxes was 385 and 400 ms (W1 at the same count: 334), against
  2,000 to 2,499 625 ms (W1: 448; here the 2,000 sandboxes' looks are
  counted in). So it placed 2.6 a second against 1,000 and 1.6 against
  2,000, and the minute's 300 creates took 115 and 211 s to pass: the
  creates' time is the placement's list of every sandbox.
- **The population collapses as W1 does.** 15 a second is above the
  ceiling, so 1,000 were Running after 270 to 275 s (the last 237 s
  after its create), 2,000 after 920 s (856 s).
- **Noise:** W5p1000's two runs agree within 2 % (create until Ready
  medians 93.3 and 93.8 s, the population 275 and 269 s); the first
  run's quiet window had 15 passes a second more than its looks.

## What the numbers say

- **One worker, in order, and a delete of a running sandbox holds it
  for the node's 10 s.** The queue hands out sandboxes first in, first
  out, one at a time. In W2 the worker passed 0.1 sandboxes a second for
  10 minutes, each pass 10.0 s long, one delete after the other; the
  creates queued behind all 60, and so did every look and
  every pause or hibernation that would have come due: in that time the
  controller did nothing else for any sandbox of the cluster. N running
  sandboxes deleted together stop it for N × 10 s. A paused sandbox's
  delete is answered at once (W3), so the standstill is the running
  ones'.
- **A create costs the worker about 6 passes and 90 ms on an empty
  cluster, more on a fuller one.** W0's population, 60 sandboxes created
  at 10 a second: 340 passes, half of them under 5 ms, all under 100,
  87 ms of the worker per create. At 5 a second into up to 300 sandboxes
  (W1) 140 to 150 ms per create, 7.3 passes with the looks. The ceiling
  is the inverse: about 11 creates a second on an empty cluster, and
  measured 5.5 once a few hundred sandboxes are in it (W1r6 to W1r8:
  the queue grows from 6 a second on), not the 12 to 15 the plan
  guessed. W4 shows the same worker with a delete every second: through
  0.1 a second, as each delete holds it 10 s, and everything else waits.
- **Past the ceiling the controller does not queue, it collapses.**
  Every placement lists every Sandbox of the cluster from the API server,
  the ones still waiting in the queue included (`place` reads them past
  the cache, so that the placement a moment before is not booked twice:
  hypothesis 3). The worker's time per placement grows with the
  sandboxes: 125 to 195 ms below 500 sandboxes, 330 to 400 at 1,000, 450
  at 2,000 (625 with the looks at 2,000 running ones), 730 at 4,500 (W1,
  W5; every pass of an interval counted against its placements). So the
  backlog makes the worker slower, and the slower worker grows the
  backlog. And since the queue is one line in which a
  sandbox is one item, each pass of a create waits for the whole line:
  at 4,500 items and about 2 passes a second, more than half an hour a
  pass, and a create needs six. In W1 4,500 creates in 4 minutes were
  700 Ready after 19 minutes (the run that waited that long); in W5 the
  population of 2,000, sent at 15 a second, took 15 minutes to be
  Running. W5 is this limit at 5 creates a second: against 1,000
  sandboxes the worker places 2.6 a second, against 2,000 1.6, and the
  creates wait their turn, 94 and 187 s at the median. The next limit
  after the deletes is this list.
- **The look every 15 s is cheap per sandbox, not free.** A running
  sandbox costs the worker a pass of 1.4 to 2 ms every 15 s (a GetPod at
  its node, no write to the API): 0.01 of the worker for 60 running
  sandboxes, 0.20 for 2,000 (W0, W5, the 30 s before the load). At this
  rate the looks alone would fill the worker at about 10,000 running
  sandboxes, and with feosd across a network sooner.

## What is not shown

- **The fake node is fast and exact.** It brings a pod up in 393 ms
  flat, a delete of a running pod takes 10.0 s flat, it pulls nothing,
  spends no CPU and answers over localhost. feosd's delete of a running
  pod takes up to 10 s: an app that ends at its SIGTERM goes sooner, one
  that ignores it (a shell or `sleep` as PID 1 does) takes the 10 s. W2's
  10 minutes are 60 of the long kind; the order and the standstill do
  not depend on it.
- **The API server is local, on tmpfs, alone, and the controller is a
  cluster admin.** A list of 2,000 sandboxes over localhost from etcd on
  tmpfs is about as cheap as it gets. On a cluster it crosses a network, etcd
  writes to disk, other clients share the API server, and the
  controller's service account goes through priority and fairness,
  which the bench's `system:masters` token skips. The placements' cost
  is a lower bound.
- **No RBAC, no admission policy, one replica.** The policy's CEL on
  every write and the second replica's watch and node connections are
  not there.
- **Nothing limited the controller's requests.** controller-runtime
  turns client-go's own limit off and leaves it to the API server's
  priority and fairness, which the bench's `system:masters` token skips.
  The controller sent up to 43 requests a second (W1r7); on a cluster
  its service account's flow decides whether they queue.
- **Only creates and deletes.** No calls through the sandbox API, no
  resumes, no pauses or hibernations under load (W3's sandboxes paused
  before the load), no hibernation at all (no object store), no restore,
  no lost node. Each is more passes in the same worker; how many is not
  measured.
- **A shared machine.** Other sessions ran on the VM: its load average
  was 3 to 6 on 8 cores, 26 to 45 % busy, the bench's part of it about
  1.5 cores at most (the API server 0.95, the controller 0.65). The
  worker's times include waits for a CPU; the runs' spread, given with
  each series, shows how much that moved them.
- **Coarse queue waits.** The workqueue's queue-time histogram has
  buckets a decade apart, so its p50 and p99 are rough; the means are
  from its sum and count, and create until Ready is measured outside.
- **What a second worker or a cheaper placement would do.** Phase 3 and
  later.

## The raw rows, and running it again

The runs are under `/tmp/claude-1000/loadtest-runs/baseline/` on the dev
VM, not committed: a directory per run (`W2-1`, `W2p20-1`, ...) with
loadgen's rows (`sandboxes.csv`: per sandbox create sent, Ready, delete
sent, gone, its node; `metrics.jsonl`: every second the controller's
metrics, the processes' CPU, the machine's load; `meta.json`), its
progress, the controller's log, the commit and `summary.txt`, the tables
of `analyze.py`.

On the bench, from `kubernetes/` of a worktree (the dev VM's paths; any
directory on tmpfs does for `LOADTEST_DIR`):

```
export GOCACHE=/tmp/claude-1000/gocache-loadtest
export LOADTEST_DIR=/tmp/claude-1000/loadtest
export KUBEBUILDER_ASSETS=/tmp/claude-1000/envtest/k8s/1.33.0-linux-amd64
hack/loadgen/bench.sh up          # etcd, kube-apiserver, registry, CRDs, Node objects
hack/loadgen/run.sh <out> W2 3    # builds this worktree's programs, runs W2 three times
python3 hack/loadgen/analyze.py <out>
python3 hack/loadgen/compare.py /tmp/claude-1000/loadtest-runs/baseline <out>
hack/loadgen/bench.sh down
```

`run.sh` builds the controller, the fake node and loadgen of the
worktree it is in, so a changed controller needs no other step; flags
the controller gains go in `CTRL_ARGS`, the run records them. `POP=20`
shortens W0, W2, W3 and W5, and names the series after it (`W2p20`), so
`compare.py` sets it against the baseline's runs of the same population;
`RATES=6` does the same for W1 (`W1r6`). `compare.py` matches runs by
series and pools a series' runs; a distribution shows median, p95, p99
and max of A and B, a number the mean of the runs and each run.
Without `KUBEBUILDER_ASSETS` `bench.sh` fetches the binaries with
setup-envtest. The bench takes the ports from 21000 up (`PORT_BASE`):
the API server 21443, etcd 21379 and 21380, the registry 21500, the
controller 21080 (metrics), 21081, 21090, 21743, 21843, 21844.

A run takes, with the start of the controller and nodes and the removal
of the last run's sandboxes: W0 2 minutes, W1 10, W2 11 (W2p20 4), W3
1.5, W4 5.5, W5 20 (W5p1000 8). The baseline's 27 runs took 2 h 10 min.
