2026-12-11 The sandboxes' one worker: measure, change, measure again
===================================================================

A work plan. It takes the first finding of the load test's plan
([2026-12-11-load-test-plan.md](2026-12-11-load-test-plan.md),
hypotheses 1 and 2) and turns it into one loop: a benchmark of exactly
this case, the change, the same benchmark again.

## The case

`feos-controller-manager` reconciles every sandbox of the cluster in
one worker, one after another (`kubernetes/internal/sandbox/reconciler.go:183`;
on purpose, ADR 0070: the leader books, so placement needs no lock).
A delete waits in that worker for the node's `DeletePod`, and feosd
answers a delete of a running sandbox only after its containers ended,
at most 10 s after SIGTERM.

What that should cost, computed from the startup series of the same
day, not measured under load:

| Case | Worker time per sandbox | Throughput of the cluster |
|---|---|---|
| Creates only, empty cluster | 64 ms median, 85 ms mean | 12 to 15 a second |
| Create, then delete while running | about 10 s | about 6 a minute |
| Create, then delete while paused | little more than the create | near the first case |

While a delete waits, no sandbox anywhere is placed, started, paused,
hibernated or restored. Calls to running sandboxes and resumes of
paused ones go on: they do not pass the worker.

Seen so far: on v10, all 70 deletes of a running sandbox in feosd's
log of 2026-12-10 waited the full 10 s. Not seen: that the controller
stands still meanwhile. That is what the first benchmark shows.

## Done when

- The baseline is measured and written down: the numbers of the table
  above, as curves.
- The worker is changed, and the same series show that a delete no
  longer holds other sandboxes and that creates no longer queue behind
  one worker.
- The next limit is named, with the place in the code that sets it.

## Phase 0: the spike

**Question.** Does the fake node (`go/cmd/ferun-testnode`) work with
the Kubernetes control plane at all? It was never tried.

**Do.** On kind: the CRDs, the controller manager with `--join=token`,
one `Node` object with the pool's label, one `ferun-testnode` that
joins with the token from the Secret. One sandbox: create, Running,
delete.

**Result.** It works, or a list of what the fake lacks (candidates:
the sandbox's credentials, the traffic records' stream, the bakes'
reports, the security group calls).

**Gate.** If the list is more than small fixes, the baseline runs on
v10's real node instead (60 sandboxes fit easily), which needs a go
for a shared cluster and measures the node along with the controller.

## Phase 1: the bench

What is built, all of it small:

| Part | What |
|---|---|
| An overlay for kind | The base with `--join=token`, the controller's image of the commit under test, a registry in the cluster with the one image the sandboxes use, so that no registry outside adds its own times. |
| Fake nodes | 10 `ferun-testnode`, one process each (no fleet command needed yet), each reporting enough memory for 600 sandboxes, `--pending-delay=393ms` (the node's part of a create, measured). An image for the command: CI builds only the binary today. |
| A delete that takes as long as feosd's | A flag for `ferun-testnode`: a `DeletePod` of a running pod answers after 10 s, of a suspended one at once. `Script.SetDelay` does the waiting already; it has no flag and does not tell the states apart. |
| `kubernetes/cmd/loadgen` | Open loop: creates at a fixed rate whatever comes back, deletes by rule (at Ready, when paused, all at once). Per sandbox one row: create sent, Ready seen, delete sent, gone seen. Every second a row from the controller's metrics: `workqueue_depth`, `workqueue_queue_duration_seconds`, `controller_runtime_reconcile_time_seconds`. |
| `kubernetes/hack/loadgen/` | `run.sh <out-dir> <series>` runs one series; `analyze.py` prints its table; `compare.py` sets two runs side by side, as `startupbench`'s does. |

The absolute numbers are this bench's: kind's API server is not the
target's. What counts is the same series before and after.

## Phase 2: the baseline

Controller as on master. Every series three times; the idle times are
set per sandbox so that a sandbox stays in the phase the series needs.

| Series | Start | Load | Read | Expected |
|---|---|---|---|---|
| W1 Creates | empty | creates at 5, 10, 20, 40 a second, 60 s each, no deletes | create until Ready by rate; queue depth | the queue grows from 12 to 15 a second on |
| W2 Delete, running | 60 running | all 60 deleted at once; meanwhile 1 create every 5 s | time until the last is gone; create until Ready of the creates sent meanwhile | about 10 minutes; creates wait minutes |
| W3 Delete, paused | 60 paused | the same | the same | seconds; creates as in W1 |
| W4 Churn | empty | 1 create a second, each deleted at its Ready, 5 minutes | sandboxes through per second; backlog | 0.1 a second through, the backlog grows by 0.9 a second |
| W5 Population | 2,000 running | creates at 5 a second, 60 s | create until Ready against W1 at the same rate | slower than W1; how much is open (a look at every running sandbox every 15 s, and a list of all at every placement) |

**Result.** `docs/misc/<date>-one-worker-baseline.md` with the tables,
the raw rows kept beside the tools' output. If the controller does not
stand still in W2, the hypothesis is wrong and the plan ends here with
that finding.

## Phase 3: the decision

The change touches a decision of ADR 0070, so it is decided before it
is built. What is to decide:

| Point | Proposal | Why |
|---|---|---|
| Workers | Several (a flag, default 16 or so). | The lock per sandbox exists already (`r.locks`), because calls wake sandboxes beside the reconciler today. |
| Placement | Stays in series: one lock around `place` and the status write that books it. | It is what the one worker was for. Inside the lock the list from the API is as right as today. |
| Delete | Does not hold a worker: the node is asked, the worker is free, the sandbox is looked at again, as a hibernation is today (`paused`: asked, then every 2 s). | With workers alone, 16 workers still pass only 1.6 deletes of running sandboxes a second. feosd runs a delete in a task of its own and finishes it without its caller. |
| Placement's list | Not now. | `place` reading every sandbox from the API (hypothesis 3) is the likely next limit, and W5 before and after says whether it is. One change per measurement. |
| The node's 10 s | Stays. | Decided 2026-12-09: no stop grace in the controller; whoever deletes a sandbox stops its application first. |

**Result.** The decision written down: a change of ADR 0070 or an ADR
of its own.

## Phase 4: the change

In `kubernetes/internal/sandbox`:

1. The placement lock, around both places that call `place` (the
   resolve of a new sandbox, the bring-up of one without a node).
2. The delete that does not wait in the worker, in `finalize`,
   `hibernated` (the expiry) and `bringUp` (the pod left on the old
   node after a restore).
3. The workers (`MaxConcurrentReconciles`), behind the flag.
4. What several workers may meet for the first time: two sandboxes
   recording the same `ImageBake`, a status write of a `SandboxNode`
   beside another, the activity map (it has its lock already).

Tests, in the package's own style (fake clients, no cluster):

- Two sandboxes placed at once never book the same room twice.
- A delete whose node does not answer delays no other sandbox.
- `go test -race ./...` clean.

Then: `hack/e2e.sh` on a cluster; one `startupbench` series, because
a single create must not get slower (524 ms median to its first
process on v10); the architecture page ("Placement is the leader's
alone, so it needs no lock", the table of where the code differs from
ADR 0070).

## Phase 5: the second benchmark

The same bench, the same series, the changed controller; `compare.py`
sets them side by side.

Proposed as the bar, to be confirmed with the decision:

| Series | Bar |
|---|---|
| W2 | Create until Ready (p99) while 60 running sandboxes are deleted is within 20 % of the same with no deletes. |
| W4 | Churn passes what W1 passes at the same rate, within 20 %. |
| W1 | The rate at which the queue starts to grow is at least 5 times the baseline's, or the limit that now sets it is named with its evidence. |
| W5 | Reported, no bar: it says what the next change is. |

**Result.** `docs/misc/<date>-one-worker-after.md`: both runs, what
the change bought, the next limit.

## Phase 6: on a real cluster

The change goes to v10 the usual way (the pinned commit). One
`startupbench` series, and W2 small on the real node: one running
sandbox deleted, one created at the same moment. That is the one
check that the fake node's picture holds on feosd.

## Order and size

| Phase | Depends on | Size |
|---|---|---|
| 0 Spike | | small, unless the fake node lacks much |
| 1 Bench | 0 | medium: the load generator is most of it |
| 2 Baseline | 1 | small |
| 3 Decision | 2 (can be prepared beside 1) | small, and yours |
| 4 Change | 3 | medium |
| 5 Second benchmark | 4 | small |
| 6 Real cluster | 5 | small |

The sizes are estimates. Phase 1's parts stay: they are the base of
Test 1 and Test 3 of the load test's plan.

## Risks

- **The fake node is kinder than feosd.** It answers in microseconds
  where feosd takes milliseconds. The delays that matter here (the
  bring-up, the delete) are set; the rest makes the baseline look
  better than a real cluster, not worse. Phase 6 checks one point.
- **kind's API server sets the limit after the change.** Then W1's
  bar is not reached for a reason outside the controller; the run is
  repeated on a cluster of the target's kind before the change is
  judged.
- **Several workers show what one worker hid.** Conflicts on status
  writes, orderings that were certain before. The race tests and
  `e2e.sh` are there for that; a flag set to 1 is the way back.
