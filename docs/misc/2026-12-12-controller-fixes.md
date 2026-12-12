2026-12-12 The controller's fixes: what the load tests found
============================================================

The load tests of [the workers' change](2026-12-11-one-worker-after.md)
found four things in the sandboxes' controller. This doc covers the
fixes for them, measured on the same bench against the unchanged
controller (FeOS afa42470: 320a441a plus two commits of docs and tools),
on the same machine under the same load.

**A slow node call no longer holds a worker.** A pod's create, restore,
resume and pause, and the start of its hibernation, now run beside the
workers, as its deletion has since 43fcf623. Fake nodes whose CreatePod
takes 2 s kept the baseline's 16 workers in their creates. At 5 creates
a second it kept up. At 10 it passed 6.0 a second, and creates were
Ready in 22 s at the median. At 20 it passed 3.9 a second, 133 s at the
median. After the change every step passed. At 5, 10 and 20 a second
creates were Ready in 2.44 to 2.45 s at the median and 2.48 to 2.51 s
at p99: 2 s of CreatePod, 393 ms of the fake bring-up, the rest the
controller. Up to 40 creates were under way at the nodes at once, the
workers busy 0.71 of 16 and the queue never deeper than 1.

**A placement costs the nodes, not the sandboxes.** The memory booked on
each node is now kept from the informer's events, and the holder of the
placement lock lays the ledger's bookings over these sums. For a
population made at 40 a second, the baseline's placement took 1.7 ms at
1,100 sandboxes, 26 ms at 6,000 and 40 ms at 10,000. From about 6,000
sandboxes the lock was held all the time, and placements fell to 24 to
28 a second. After the change a placement took 0.14 to 0.27 ms from
1,100 to 10,000 sandboxes, and the lock was held about 1 % of the time
at 40 a second. The population's creates were Ready in 479 ms at the
median (p99 1.6 s) instead of 3.8 s (p99 85 s) for 10,000. For 5,000 it
was 450 ms instead of 10.6 s. At 80 creates a second, in two pairs of
runs back to back, the change makes the difference between keeping up
and not. The baseline passed 54 a second, Ready in 11.1 s at the
median, with the lock held 64 to 66 % of the time. After the change
77 to 78 a second passed, Ready in 0.80 and 0.86 s at the median and
2.2 to 2.9 s at p99, with the lock held 2.4 to 2.8 % of the time.

**No pass on a cache behind its own write.** In five W3 runs the
baseline's passes conflicted 41 to 51 times each, each conflict a
"Reconciler error" in the log. After the change no write conflicted in any run. Some passes came
before the cache held their sandbox's last write: 24 to 31 per W3 run,
about 1,100 per W1 run at 80 a second. They did nothing, and the
write's event brought them back.

**A start that fails before the sandbox ever ran is tried again.** Fake
nodes failed 2 % of bring-ups at random, with 1,200 creates at
20 a second. The baseline left 20 sandboxes Failed for good. After the
change 26 sandboxes got a second pod and 2 of those a third. 1,199
ran. One failed after three failed attempts in a row, about 1 in 100
for 1,200 creates at 2 %.

The machine was busier than in the -after doc. Its 8 cores were 76 to
99 % busy in every run but the last four (W3t, 27 to 43 %), the load
average 10 to 24, from three Rust builds and a CPU burner of other
sessions beside the bench. That shows
in the runs that were not paired (below, "The first runs"). At 80 a
second the fixed controller kept up in both paired runs, but not in two
earlier runs at a load average of 23 to 24, when the API server got
less of the machine. At 120 a second neither controller kept up. The
fixed one was limited by the API server's writes, the baseline by the
placement lock.

## The series, before and after

| Series | Baseline (afa42470) | The fixes (aa548b4f) | Runs: base; fixes |
|---|---|---|---|
| W1slow2s creates at 5, 10, 20 a second, CreatePod 2 s | 5 a second: 2,460 ms (n = 300). 10: 6.0 Ready a second, 22.2 s at the median, p99 65 s (n = 600). 20: 3.9 Ready a second, 133 s, p99 155 s (n = 1,200). Workers busy 14.8 of 16. | every step passes: 2,438 to 2,450 ms at the median, 2,479 to 2,507 at p99, Ready a second as sent (n = 2,100). Workers busy 0.71. 40 creates under way at once. | 1; 1 |
| W1r80t creates at 80 a second, in turns | 54.0 and 54.3 Ready a second; 11,102 and 11,109 ms at the median, p99 27.8 and 25.8 s (n = 4,800 each). Lock held 66 and 64 %, 11.3 and 10.7 ms a placement. | 77.2 and 78.3 Ready a second; 802 and 855 ms, p99 2,861 and 2,177. Lock 2.4 and 2.8 %, 0.31 and 0.36 ms a placement. | 2; 2 |
| W1r120s40t creates at 120 a second for 40 s, in turns | 56.4 Ready a second; 23.6 s at the median, p99 36.0 s (n = 4,801). Lock 69 %, 10.0 ms a placement. | 59.8 Ready a second; 17.8 s, p99 23.0 s. Lock 2.5 %, 0.29 ms; workers busy 15.7, waiting for the API server's writes | 1; 1 |
| W5p10000 10,000 made at 40 a second, then creates at 5 a second | population 3,799 ms at the median, p99 84.7 s, all Running after 309 s; then 514 ms, p99 688 (n = 300), 60 ms a placement | population 479 ms, p99 1,620, all Running after 251 s; then 457 ms, p99 505, 0.22 ms a placement | 1; 1 |
| W5p5000 the same with 5,000 | population 10,588 ms, p99 27.1 s, after 145 s; then 475 ms, p99 541, 22.5 ms a placement | population 450 ms, p99 701, after 125 s; then 455 ms, p99 505, 0.24 ms a placement | 1; 1 |
| W3 60 paused deleted at once, a create every 5 s | 42, 41, 51 conflicts, each a reconcile error; gone in 0.4 to 0.5 s | 0 conflicts, 0 errors; 24, 25, 31 passes put off; gone in 0.6 to 0.8 s (at a load average of 20 to 22, against 10 to 18) | 3; 3 |
| W3t the same, in turns | 47, 50 conflicts, each a reconcile error; gone in 0.3 s; the creates after 461 and 458 ms (n = 11 each) | 0 conflicts, 0 errors; 27, 30 passes put off; gone in 0.3 s; the creates after 456 and 461 ms | 2; 2 |
| W1r20fail2 creates at 20 a second, 2 % of bring-ups failing | 20 of 1,200 Failed for good; 444 ms, p99 761 | 1 of 1,200 Failed, after three attempts; 26 sandboxes started again (28 attempts). 441 ms, p99 1,853 (the retried ones, 1 s and 3 s later) | 1; 1 |

Times in ms unless they say s; create until Ready, from loadgen's
create call to the sandbox's Ready condition in the watch.

## What changed

There are five commits on top of afa42470. The package's tests pass at
each of them.

- **1825806f go/testnode**: two new flags for `ferun-testnode`.
  `--create-delay` makes CreatePod answer after a while, with the pod
  recorded PENDING meanwhile; feosd writes the pod's network rules
  there. `--fail-bring-ups` makes a share of bring-ups fail at random,
  as Firecracker's busy TAP device did. `bench.sh` passes them on as
  `CREATE_DELAY` and `FAIL_BRINGUPS`.
- **8b55660b, the sums.** The Sandbox informer's handler keeps two
  things: the memory the cache's sandboxes book on each node, and each
  sandbox's node, memory and resourceVersion as the events last showed
  them. A placement copies the sums and lays the ledger's bookings over
  them, so it costs the nodes plus the bookings the sums do not show
  yet.
  - The ledger's guarantee now holds against the sums instead of the
    cache, which they trail by the handler's lag. A booking is forgotten
    only once the sums show its sandbox past the version it was written
    against, so their lag, too, only makes the count higher.
  - A booking of a sandbox the sums do not have yet counts for a
    minute (`seedGrace`), far longer than the handler's lag. A booking
    whose sandbox was deleted since the last placement is forgotten at
    once.
  - A placement walks the cache as before until the handler has seen
    the cache's first list, and in the package's tests without an
    informer.
- **18fdf879, the calls beside the workers, and the retried start.**
  `nodecalls.go` generalizes `deletes.go`. These calls now run in a
  goroutine of their own, bounded by a minute:
  - a pod's create, restore and resume (bringUp);
  - its pause (running);
  - the start of its hibernation (paused);
  - its deletion.

  While one of them runs, no second call of the same kind for that pod
  on that node is sent, whichever pass asks. A pass in the meantime
  asks back after 5 s. When the call ends, the events channel brings
  the sandbox back, and the next pass takes the outcome. It goes on as
  the waiting pass would have: the Starting, Restoring, Resuming,
  Pausing and Hibernating events, and the failures' warnings and
  waiting conditions.
  - The security group is put inside the call, just before the pod
    call that needs it, instead of in every bring-up pass.
  - A pause or a hibernation counts from its start for the calls that
    wake the sandbox. They wait instead of reaching a pod that is being
    suspended.
  - A deleted sandbox's pod is deleted only after any create, restore,
    resume, pause or hibernation of it that is still running has ended.
    Otherwise a create that ended after the delete would leave the pod
    on its node.
  - feosd's CreatePod is idempotent by its normalized spec. If a create
    ran out of time but went through anyway, the next pass sees the pod
    on the node.

  A pod can fail (POD_STATE_FAILED) while its sandbox is Pending
  without a checkpoint, that is, before the sandbox ever ran. Such a
  sandbox now gets a new pod:
  1. The failed pod is deleted.
  2. Once the node has confirmed the deletion, the sandbox gets a new
     pod ID, one more `status.startRetries` (new in the API) and a
     `StartRetried` warning event.
  3. The new pod is created after 1 s, and after 2 s the next time.
     Meanwhile no pass creates the failed pod's ID again.

  After the third attempt the sandbox fails as before (`PodFailed`).
  So does a sandbox that has already run, and a STOPPED pod.
- **0bf62f81, no pass on a stale cache; conflicts without errors.** The
  reconciler remembers the resourceVersion of its own last write of
  each sandbox. A pass whose cached object is older does nothing and
  asks back after a second, and the write's event usually brings it
  back sooner. A conflict that happens anyway is tried again after a
  second, without an error. For the errors that remain, the workqueue
  keeps controller-runtime's backoff per sandbox, but drops its shared
  bucket of 10 retries a second, which applies to all sandboxes after a
  burst of 100 (the -after doc's follow-up).
- **aa548b4f, loadgen and analyze.py**: loadgen keeps the new metrics.
  analyze.py's controller table now shows the placement lock (share of
  the time held, time held and waited per placement), the conflicts,
  stale passes and reconcile errors, and the most node calls under way
  at once.

The new metrics are `feos_sandbox_node_calls{call}`,
`feos_sandbox_conflicts_total` and `feos_sandbox_stale_passes_total`.
With `--sandbox-workers=1` the controller is as it was: every call runs
in the pass.

## How it was measured

- **The bench is the -after doc's**, unchanged but for the new flags. It
  has a real `kube-apiserver` and `etcd` (envtest's, Kubernetes 1.33.0,
  etcd on tmpfs) and the controller as a local process with 16 workers.
  There are 10 fake nodes (`--pending-delay 393ms`,
  `--delete-running-delay 10s`, 2,000 GiB each), the registry runs in
  memory, and loadgen is the open loop.
- **Two programs, built once each.** The baseline was built from
  afa42470, from an export of the tree, not a worktree. The fixes were
  built from the code of aa548b4f; one test of 18fdf879 was made less
  timing-bound after the build. Both ran with the fake node of
  1825806f, whose new flags are off unless a series sets them. A copy
  of `run.sh` did four things differently:
  - it took either program's binaries instead of building them;
  - it cleaned the namespace with retries, because a clean after 10,000
    sandboxes ran into the API server's timeout twice;
  - it sampled the machine's load every second;
  - it set loadgen's step, population rate and memory where a series
    asks (below).
- **The machine** is the -after doc's 8-core VM, shared. Three Rust
  builds of other sessions came and went, a CPU burner held one core
  all the time, and a headless browser took half of one. Every row
  gives the machine's CPU share busy and its load average.
- **In turns, and in blocks.** The runs marked "t" ran in turns: base,
  fixes, base, fixes, each right after the one before. Before those,
  each program ran all its first runs (W1r80, W1r120s40, W3, W5,
  W1r20fail2) as one block, the baseline's block first, about an hour
  apart. Machine load could differ a lot between the blocks.
- **New series**, all from `run.sh`'s, with the population's rate, the
  sandboxes' memory or the fake nodes' flags changed:
  - W1slow2s: W1 at 5, 10 and 20 creates a second, 60 s each, with the
    fake nodes' CreatePod taking 2 s (`CREATE_DELAY=2s`);
  - W1r20fail2: W1 at 20 a second for 60 s, with 2 % of the bring-ups
    failing (`FAIL_BRINGUPS=0.02`);
  - W1r80, W1r80t: 80 a second for 60 s (4,800 creates);
  - W1r120s40, W1r120s40t: 120 a second for 40 s (4,800 creates);
  - W5p5000, W5p10000: W5 with a population of 5,000 and of 10,000 made
    at 40 a second, sandboxes of 1 GiB (room for 20,000 by memory),
    then 30 s quiet and 5 creates a second for 60 s.

## W1 at 80 and 120 a second

Columns: create until Ready (ms) of the step; Ready a second during it
and the backlog at its end; the placement lock's share of the time held
and ms held per placement; the machine.

| run | rate/s | n | median | p99 | Ready a second | backlog | lock held | ms a placement | machine: busy, load mean / max |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---|
| base W1r80t-1 | 80 | 4,800 | 11,102 | 27,798 | 54.0 | 1,561 | 66.1 % | 11.29 | 98 %, 17.5 / 20.1 |
| fixes W1r80t-1 | 80 | 4,800 | 802 | 2,861 | 77.2 | 166 | 2.4 % | 0.31 | 97 %, 17.3 / 19.2 |
| base W1r80t-2 | 80 | 4,800 | 11,109 | 25,786 | 54.3 | 1,540 | 64.3 % | 10.72 | 98 %, 16.5 / 18.9 |
| fixes W1r80t-2 | 80 | 4,800 | 855 | 2,177 | 78.3 | 101 | 2.8 % | 0.36 | 96 %, 17.5 / 19.3 |
| base W1r120s40t-1 | 120 | 4,801 | 23,562 | 36,042 | 56.4 | 2,545 | 68.6 % | 10.00 | 95 %, 16.6 / 17.9 |
| fixes W1r120s40t-1 | 120 | 4,801 | 17,800 | 22,976 | 59.8 | 2,408 | 2.5 % | 0.29 | 97 %, 14.3 / 15.4 |

In the baseline's runs the lock's share grows with the sandboxes. At
80 a second, in W1r80t-1, a placement held it 3.3 ms at 690 sandboxes,
8.7 ms at 2,300, 12.9 at 3,100 and 16.8 at 4,700, when the lock was
held 93 % of the time and placements had fallen from 70 to 55 a second.
In the fixes' runs it held 0.26 to 0.34 ms throughout. The workers'
time follows: 60 ms a pass on average in the baseline and 26 to 28 ms
after the change. Queue wait was 6.6 to 6.9 s on average before and
0.13 s after.

At 120 a second the fixed controller's 16 workers were busy all the
time (15.7). Its passes took 39 ms on average, the API server took 3.15
cores, and the controller sent 254 POSTs and 255 PUTs a second. The
limit there is the API server's writes on this machine, not the
controller's own work.

### The first runs

The block runs, not paired, show how much the machine's load moves the
numbers at 80 a second and more:

| run | rate/s | n | median | p99 | Ready a second | backlog | lock held | ms a placement | machine: busy, load mean / max |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---|
| base W1r80-1 | 80 | 4,800 | 1,370 | 5,622 | 73.3 | 403 | 64.5 % | 8.73 | 94 %, 11.9 / 16.8 |
| base W1r80-2 | 80 | 4,800 | 3,861 | 20,356 | 59.7 | 1,219 | 62.6 % | 10.05 | 96 %, 17.7 / 21.5 |
| fixes W1r80-1 | 80 | 4,800 | 10,114 | 25,800 | 50.3 | 1,781 | 2.1 % | 0.34 | 99 %, 23.8 / 26.9 |
| fixes W1r80-2 | 80 | 4,800 | 13,645 | 23,936 | 52.7 | 1,637 | 2.1 % | 0.34 | 99 %, 22.6 / 23.2 |
| base W1r120s40-1 | 120 | 4,801 | 38,988 | 51,743 | 44.0 | 3,038 | 65.2 % | 12.50 | 98 %, 20.5 / 24.6 |
| fixes W1r120s40-1 | 120 | 4,801 | 34,351 | 39,971 | 33.8 | 3,448 | 2.0 % | 0.30 | 99 %, 19.6 / 21.4 |

The fixes' block ran at a load average of 20 to 24. Its API server got
2.2 cores, against 3.0 in the paired runs, and its passes took 46 ms
instead of 26. The baseline's first run, at a load average of 12, came
closest to keeping up. The -after doc's step B passed 77.8 a second
there at a load average of 10 to 13. The lock's share is the
difference that does not depend on the machine: about 65 % before and
2 % after, in every run.

## W5: large populations

The placement lock in the baseline's W5p10000, per 30 s:

| t, s | sandboxes | placements a second | lock held | ms held a placement | ms waited | queue depth max |
|---:|---:|---:|---:|---:|---:|---:|
| 0 | 1,135 | 40.0 | 6.9 % | 1.7 | 0.2 | 5 |
| 60 | 3,532 | 39.7 | 59.0 % | 14.8 | 44 | 180 |
| 120 | 5,935 | 36.7 | 96.6 % | 26.3 | 235 | 1,473 |
| 181 | 8,334 | 28.2 | 99.5 % | 35.3 | 419 | 5,633 |
| 243 | 10,000 | 24.9 | 99.9 % | 40.2 | 510 | 8,322 |
| 365 | 10,247 | 5.0 | 30.9 % | 61.8 | 0.7 | 2 |

And in the fixes':

| t, s | sandboxes | placements a second | lock held | ms held a placement | ms waited | queue depth max |
|---:|---:|---:|---:|---:|---:|---:|
| 0 | 1,140 | 40.0 | 0.6 % | 0.15 | 0.01 | 3 |
| 60 | 3,540 | 40.0 | 0.5 % | 0.14 | 0.00 | 4 |
| 121 | 5,940 | 39.9 | 1.1 % | 0.27 | 0.21 | 156 |
| 182 | 8,340 | 40.0 | 0.9 % | 0.23 | 0.06 | 205 |
| 213 | 9,540 | 39.8 | 1.0 % | 0.25 | 0.10 | 396 |
| 305 | 10,241 | 5.0 | 0.1 % | 0.18 | 0.00 | 2 |

After the population, at 5 creates a second, both kept up. Even so,
each baseline placement held the lock 60 ms against 10,000 sandboxes, a
ceiling of about 16 placements a second. After the change it was
0.22 ms. With the population alone, the quiet 29 s, both looked at
every running sandbox every 15 s (652 passes a second against 10,000)
at 2.1 to 2.5 ms a pass, 0.4 controller cores.

The machine: base W5p10000 97 % busy, load 22.5 / 23.6; fixes 79 %,
14.5 / 17.2. Base W5p5000 77 %, 22.6 / 28.9; fixes 67 %, 11.4 / 12.9.
The baseline's W5p5000 ran beside a Rust build, so its population
latency (10.6 s, against 3.8 s for 10,000) is probably the machine's
part as much as the lock's.

## Seen on the way

- **Passes on a stale cache are common, and now cost nothing.** There
  were 24 to 31 per W3 run, 1,074 and 1,264 in the W1r80t runs, 4,190 in
  W5p10000 and 347 in W1slow2s. The pass that the node's answer or a
  call's end brings comes within milliseconds of the write of the pass
  before it. Each one costs a cache read and a counter. Before the
  change they mostly went through: their write carried the version
  they had read, which was the version written before, so the write
  conflicted. That was the W3 errors. In W1 the baseline had none,
  because its passes were slower than the cache.
- **API requests per create are unchanged**: 6.01 to 6.10 in every W1
  run after the change and 6.03 to 6.43 before. That is 3 Events plus
  3 writes: the finalizer, the resolve with the placement, and Running.
- **The fixed controller passes a create more often**: 6.9 to 7.1 passes
  per create at 80 a second, against 4.5. The extra passes are the
  stale ones and the take of a call's outcome. They are cheap: 26 to
  28 ms a pass on average, against the baseline's 60.

## Follow-ups

- **The API server's write latency** is the next limit on this bench,
  on a machine this loaded. At 120 a second the 16 workers wait in the
  status writes. Fewer writes and Events per create (3 each) would use
  less of it. More workers would only wait in more writes at once: in
  the -after doc, 64 workers were slower than 16 at 80 a second.
- **Fewer API requests per create** (the task's fifth point): not done.
  Merging the Events of a create's transitions (Pending and Starting)
  or dropping the write of the Starting condition changes what a
  sandbox's timeline and status say. That is a decision to make, not a
  load test.
- **A slow GetPod** still holds its worker. It is a read, and feosd
  answers it without the rules' lock, so it stays in the pass.
- **wakeStep's resume** (a call to a paused sandbox) still calls
  ResumePod under the sandbox's lock in the caller's goroutine, as
  before. It holds no worker, only that one sandbox's passes.

## What is not shown

- **Everything the -after doc does not show either**: fake nodes that
  are fast and exact apart from the flags, a local API server on tmpfs,
  no priority and fairness, one replica, a shared machine.
- **A real node's slow CreatePod.** On the bench the delay is fixed and
  the same for every create of every node. On feosd it grows with the
  node's creates and pods, and the creates are serialized. The bench
  shows that creates no longer block the workers, not what an
  overloaded feosd does with the creates it now gets at once. The
  knee of the node's own queue is unchanged.
- **Restore, resume, pause and hibernation beside the workers** are
  tested only with fake clients. The bench has no object store, and its
  W3 pauses are answered at once.
- **A leader change with the sums.** Until the handler has seen the
  cache's first list, the first placements after a start walk the
  cache. Every run starts a fresh controller, so only that start is
  exercised.
- **No cluster.** Nothing ran on v10 or any other cluster.

## The raw rows, and running it again

The runs are on the dev VM under `/tmp/claude-1000/loadtest-runs/fix/`,
not committed: `base/` (afa42470) and `fix/` (aa548b4f). Each run has
its `env` (the series' settings), `machine.log` and the controller's
log. `summary2.txt` is analyze.py of aa548b4f, which tabulates the
placement lock. `summary.txt` comes from the analyze.py of the program
that ran, which for the baseline means without the lock rows. The
runner is `/tmp/claude-1000/fixctl/runv.sh`.

To run them again, from `kubernetes/` of a worktree at the commit to
measure (run.sh builds its programs):

```
CREATE_DELAY=2s RATES=5,10,20 hack/loadgen/run.sh <out> W1
FAIL_BRINGUPS=0.02 RATES=20 hack/loadgen/run.sh <out> W1
RATES=80 hack/loadgen/run.sh <out> W1
```

`run.sh` does not set what W1r120s40, W5p5000 and W5p10000 need:
loadgen's `-rates 120 -step 40s` for the first, and for the W5 runs a
population made at 40 a second with sandboxes of 1 GiB (`-pop 10000
-pop-rate 40 -memory 1Gi` on W5's arguments).
