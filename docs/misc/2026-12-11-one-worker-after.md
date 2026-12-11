2026-12-11 The sandboxes' workers: after the change
===================================================

Phases 4 and 5 of [the work plan](2026-12-11-one-worker-work-plan.md):
the controller in several workers, and the series of
[the baseline](2026-12-11-one-worker-baseline.md) again, on the same
bench, against the two steps of the change on top of it.

Step A, several workers with the placements one at a time and a delete
that holds none of them, ends the standstill. Sixty running sandboxes
deleted at once were gone 10.3 s later, not 602 s, all within 0.2 s of
each other, and the creates sent meanwhile were Ready in 0.5 s, as with
nothing deleted; a create a second, each deleted at Ready, passes all of
it (0.97 a second gone, against 0.09). It does not move the creates'
limit: each placement still lists every sandbox from the API server,
now inside the placement lock, and the lock is held all the time from
about 800 sandboxes on. Step A's creates are the baseline's, a little
better: the queue grows from 7 a second on, not 6.

Step B, a placement that counts the informer's cache and the bookings
the cache does not show yet, moves it. Creates at 20 a second were Ready
in 442 ms at the median, and at 80 a second the controller passed 77.8
a second, 1.04 s at the median, 1.66 s at p99: 13 times the baseline's
ceiling of 5.5 to 6. Against 2,000 running sandboxes, creates at 5 a
second were Ready in 0.46 s at the median instead of 187 s. At 80 a
second the machine was the limit, 93 % of its 8 cores busy, the API
server the biggest part, and the placement's walk over the cache, which
grows with the sandboxes, came close (below).

The default stays 16 workers: 4 already pass 20 a second, 64 were slower
than 16 at 80.

## The series, before and after

| Series | Baseline | Step A | Step B | Runs: A; B |
|---|---|---|---|---|
| W1 creates at 5, 10, 20, 40 a second | the queue grows from 6 a second on; at 10 2.0 Ready a second, at 20 and 40 none of the step Ready | the same: at 10 2.5 Ready a second, at 20 and 40 none; at 5 526 ms (n = 900) | every step passes: 439 to 455 ms at the median, 480 to 498 at p99, Ready a second as sent (n = 9,000) | 3; 2 |
| W1r6 to W1r8, single steps | Ready 5.5 to 5.8 a second at 6, 7, 8 | 5.9, 6.5, 6.5: the queue grows from 7 a second on | W1r20 442 ms (n = 1,200); W1r80 77.8 Ready a second, 1.04 s (n = 4,800) | 1 each; 1 each (the sweep's) |
| W2 60 running deleted at once, a create every 5 s | 602 s, gone 10.03 s apart; the creates meanwhile 311 s (n = 121) | 10.3 s, all within 0.2 s; the creates meanwhile 508 ms (n = 3) | W2p20: 10.1 s, the creates meanwhile 454 ms (n = 6) | 1 with 60, 2 with 20; 2 with 20 |
| W2r5, the same with creates at 5 a second | | 10.4 s; the creates meanwhile 506 ms, p99 604 (n = 104) | 10.3 s; 453 ms, p99 487 (n = 52) | 2; 1 |
| W3 the same, paused | 1.4 s; the creates after 464 ms (n = 33) | 0.35 s; 466 ms (n = 33) | | 3; 0 |
| W4 1 create a second, deleted at Ready | 0.094 through a second, the backlog growing 0.90 a second | 0.97 through, 1.00 Ready a second, the backlog not growing; 465 ms (n = 900) | 0.97 through, 1.00 Ready a second; 455 ms (n = 300) | 3; 1 |
| W5 2,000 running, creates at 5 a second | 187 s (n = 300); with 1,000 94 s (n = 600) | 168 s; with 1,000 76 s | 461 ms; with 1,000 457 ms | 1 and 2; 1 and 2 |
| W0 60 running, a create every 5 s | 494 ms (n = 36) | 493 ms (n = 36) | | 3; 0 |

## What changed

Three commits on top of the baseline: step A, a row of loadgen's for
the placement lock, and step B. Each step was measured on its own.

**Step A, 43fcf623: several workers, placements one at a time, a
delete that holds no worker.**

- `--sandbox-workers` (default 16) is the controller's
  `MaxConcurrentReconciles`. A sandbox is still in one worker at a time
  (the workqueue's own rule, and the lock per sandbox that calls take
  as well).
- **Placement stays serial.** A lock, the placement lock, is held from
  `place` until the status write that books its result is done: in the
  resolve of a new sandbox, in the bring-up of one without a node, and in
  the two writes that book a node's memory without `place` (a restore on
  the node it hibernated from, a lost sandbox found). Inside the lock
  `place` lists every sandbox from the API server, as before. A new
  histogram, `feos_sandbox_placement_seconds{part=wait|held}`, has the
  time waited for the lock and held; loadgen keeps it.
- **A delete holds no worker.** With more than one worker the node's
  `DeletePod` runs in a goroutine of its own, bounded by `deleteTimeout`
  (1 minute) as before; its outcome is kept in the sandbox's activity, and
  its end brings the sandbox back through the events channel (a look
  every 5 s if that event were lost). While it runs, no second `DeletePod`
  of that pod on that node is sent, whichever pass asks. `finalize`
  removes the finalizer only once the node confirmed (NotFound counts) or
  the node is gone; a failed delete is asked again; the security group
  and the interception CA go as before. The expiry of a hibernated
  sandbox waits the same way (a call meanwhile waits and then finds it
  Expired, instead of restoring it), and the delete left on the old node
  after a restore elsewhere is not waited for, as its outcome was not
  before.
- **What several workers meet first.** The `ImageBake` of an image is
  recorded by many sandboxes at once from a cache that does not hold
  the others' writes: "already exists" and conflicts now read the entry
  again from the API. A finalize on a cache that still shows the
  finalizer it just removed does nothing (before, it asked the node
  again and failed on the UID precondition). The activity map, the registry
  clients, the registry's answers, the waiting calls, `Count` and the
  issuing of credentials hold their own locks or run per sandbox;
  `SandboxNode` statuses are written by the fleet, not by the workers.
- `--sandbox-workers=1` is the controller as it was, a delete waiting in
  the worker included. The sanity run shows it: W2p20 with one worker,
  the 20 sandboxes gone after 200.69 s, the baseline's two runs 200.71
  and 200.70 s.

**Step B, 07a7c785: a placement reads the cache and the bookings it
lacks.**

- The placement lock stays; what it covers is shorter.
  `place` counts the sandboxes of the informer's cache (read without a
  copy) together with a ledger of bookings that the placement lock's
  holders noted: each booking is noted under the lock *before* its status
  write (sandbox UID, node, memory, the resourceVersion the write is made
  against), and the lock is let go before the write. So the next
  placement counts a booking whether its write has reached the API and the
  cache or not, and no placement waits for another's write.
- A noted booking is forgotten once the cache shows its sandbox *past*
  that resourceVersion: an update under a resourceVersion is the object's
  next version if it is made at all, so from then on the cache shows the
  booking or what came after it. A write that failed is forgotten the
  same way, once the cache shows the conflicting write; one after which
  nothing is written counts until its sandbox is placed again or gone,
  which only counts more. The versions are
  compared as numbers, which the API server's are (etcd's revisions); one
  that is not a number keeps the booking counted until the sandbox is
  gone.
- A sandbox the cache does not have is deleted and books nothing: a
  booking is noted only for a sandbox the cache handed the reconciler.
- **Leader change and restart.** The cache is synced before the workers
  start, but the leader before (or this process before its restart) may
  have written bookings that the watch has not delivered yet. The
  leader's first placement therefore reads the bookings from the API once
  and notes them as of their resourceVersion; one whose sandbox the cache
  does not have yet counts for a minute.
- **Lag only over-counts.** A release the cache shows late keeps the room
  booked until it shows it; a booking is counted from the moment it is
  decided until the cache counts it itself.

## How it was measured

- **The bench is the baseline's**, on the same VM, unchanged: a real
  `kube-apiserver` and `etcd` (envtest's, Kubernetes 1.33.0, etcd on
  tmpfs), `feos-controller-manager` as a local process, 10 fake nodes
  (`--pending-delay 393ms`, `--delete-running-delay 10s`, room for 600
  sandboxes each), the registry in memory, loadgen as the open loop. The
  series are `run.sh`'s, with the same names and parameters, so that
  `compare.py` sets them against the baseline's runs.
- **The programs under test were built once per step** and the runs
  started from a copy of `run.sh` that skips its build step and records
  the binaries' commit instead (step A: 3563077b, step B: 07a7c785), so
  that step B could be written while step A's series ran. Everything
  else is `run.sh`: `bench.sh start` on an empty namespace, loadgen,
  `analyze.py`.
- **The controller's flag** went in `CTRL_ARGS`: `--sandbox-workers=16`
  unless a run says otherwise (the sweep, the sanity run with 1).
- **New in the rows:** `feos_sandbox_placement_seconds`, the time the
  placements waited for the placement lock and held it, which loadgen
  keeps since 3563077b; the tables give the share of the time the lock
  was held and the mean per placement.
- **One series is new, W2r5:** W2 with creates at 5 a second instead of
  one every 5 s (`run.sh`'s W2 with `-rates 5`), so that more than two
  creates fall within the deletes once they take 10 s instead of 10
  minutes. It has no baseline run (the one worker would have queued 3,000
  creates behind 10 minutes of deletes); its creates compare with W1's
  step at 5 a second and with W0.
- **"The worker busy"** of `analyze.py` is the workers' time a second,
  summed: with 16 workers it goes up to 16. Its "worker's time per
  placement" counts every worker's time and so says little with several;
  the placement lock's time per placement says what it meant.
- Times in ms unless they say s. n is the number of creates or deletes
  pooled over the runs; with n near 100 or less p99 is about the worst
  run.

## The worker sweep

W1 at one rate, 20 creates a second for 60 s from an empty cluster
(`RATES=20`, W1r20), once per setting. Step A with 1, 4 and 16 workers,
then step B with 1, 4, 16 and 64, and B at 80 a second with 16 and 64
(W1r80). A's run with 64 workers was left out: with 4 and 16 the lock
was full already (below).

| controller, workers | Ready a second in the step | create until Ready, ms: median | p95 | p99 | never Ready | placement lock held, share of the time | ms held per placement | lock wait per placement, ms | worker busy |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| A, 1 | 3.7 | 249,923 | 332,109 | 333,075 | 448 | 0.83 | 122 | 0 | 1.00 |
| A, 4 | 4.7 | 285,993 | 310,284 | 312,156 | 0 | 0.97 | 131 | 348 | 3.82 |
| A, 16 | 4.2 | 288,471 | 312,726 | 314,586 | 0 | 0.97 | 138 | 1,818 | 14.50 |
| B, 1 | 19.6 | 1,025 | 1,324 | 1,404 | 0 | 0.03 | 1.5 | 0 | 1.00 |
| B, 4 | 19.9 | 442 | 461 | 472 | 0 | 0.03 | 1.4 | 0 | 1.35 |
| B, 16 | 19.8 | 442 | 462 | 480 | 0 | 0.03 | 1.6 | 0 | 1.37 |
| B, 64 | 19.8 | 442 | 460 | 474 | 0 | 0.03 | 1.6 | 0 | 1.37 |
| B, 16, 80 a second | 77.8 | 1,037 | 1,580 | 1,663 | 0 | 0.60 | 7.6 | 37 | 15.56 |
| B, 64, 80 a second | 77.1 | 1,711 | 2,229 | 2,412 | 0 | 0.66 | 8.4 | 223 | 60.59 |

n = 1,200 creates a run at 20 a second, 4,800 at 80; one run each.

- **In step A the workers do not matter for creates.** Every placement
  lists every sandbox from the API server inside the lock, 122 to 138 ms
  into a cluster of a few hundred; with 4 workers the lock is held 97 % of
  the time and the cluster places 7.0 to 7.4 sandboxes a second whatever
  the number of workers. More workers only wait longer for the lock (1.8 s
  each with 16). They do help everything else: with one worker 448 of the
  1,200 creates were not Ready 5 minutes after the load, with 4 or 16
  all were, as the passes that are not placements no longer queue behind
  the placements.
- **In step B one worker nearly keeps up with 20 a second** (busy all the
  time, its queue growing 0.7 items a second, create until Ready 1.0 s);
  4 workers and more pass all of it at 442 ms, the fake node's 393 ms
  bring-up and 49 ms of the controller, API server and watch.
- **At 80 a second 16 workers do better than 64**: both pass 77 to 78 a
  second, with 16 create until Ready is 1.04 s at the median and 1.66 s at
  p99, with 64 1.71 and 2.41 s; 64 workers wait six times as long for the
  placement lock. The machine was 93 and 95 % busy: past 16 workers the
  passes only wait longer for the API server (below, the next limit).

The default stays 16.

## W2 and W3: deletes of running and of paused sandboxes

As in the baseline: 60 sandboxes created at 10 a second, Running (W2) or
Paused (W3), then all deleted at once, meanwhile a create every 5 s
until the last of them is gone; W2 once with 60 and twice with 20
(W2p20), W3 three times; W0, the control, three times. All with step A;
with step B W2p20 twice and W2r5 once (below the table). W2r5 is W2 with
creates at 5 a second (above).

| | n | baseline: median | p95 | p99 | max | n | step A: median | p95 | p99 | max |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| W2, delete until gone, s | 60 | 306.1 | 572.4 | 596.1 | 602.0 | 60 | 10.2 | 10.3 | 10.3 | 10.3 |
| W2, create until Ready of the creates sent meanwhile | 121 | 311,000 | 580,000 | 602,000 | 605,000 | 3 | 508 | | | 568 |
| W2p20, delete until gone, s | 40 | 105.4 | 191.2 | 200.7 | 200.7 | 40 | 10.1 | 10.2 | 10.2 | 10.2 |
| W2p20, create until Ready of the creates sent meanwhile | 82 | 102,700 | 192,500 | 200,700 | 200,700 | 6 | 504 | 521 | 523 | 523 |
| W2r5, delete until gone, s | | | | | | 120 | 10.3 | 10.4 | 10.4 | 10.4 |
| W2r5, create until Ready of the creates sent meanwhile | | | | | | 104 | 506 | 580 | 604 | 622 |
| W2r5, create until Ready of the creates sent after | | | | | | 496 | 544 | 599 | 617 | 635 |
| W3, delete until gone, s | 180 | 0.7 | 1.3 | 1.4 | 1.4 | 180 | 0.3 | 0.4 | 0.4 | 0.4 |
| W3, create until Ready of the creates sent meanwhile | 3 | 1,332 | | | 1,447 | 3 | 713 | | | 787 |
| W3, create until Ready of the creates sent after | 33 | 464 | 479 | 483 | 484 | 33 | 466 | 477 | 478 | 478 |
| W0, create until Ready | 36 | 494 | 516 | 532 | 538 | 36 | 493 | 507 | 511 | 511 |

- **W2: all at once, the node's 10 s.** The 60 deletes of running
  sandboxes went to their nodes together and the controller removed
  the finalizers within 0.21 s of each other (W2p20: 0.09 and 0.08 s);
  the last sandbox was gone 10.3 s after the deletes were sent (W2p20
  10.2 and 10.1 s), against 602 and 200.7 s. The workers were busy 0.07
  of the time, the queue never deeper than 0 in the per-second samples.
- **What is sent meanwhile is not held up.** The creates sent while the
  deletes ran were Ready in 504 to 568 ms, as in W0 with nothing deleted
  (493 at the median, 511 at p99). With a create every 5 s and deletes
  of 10 s that is only 3 creates in W2 and 6 in W2p20. W2r5, creates at
  5 a second, has 104 of them, Ready in 506 ms at the median and 604 at
  p99, no slower than the same runs' creates after the deletes (544 and
  617): at 5 a second step A's placement, the list inside the lock,
  makes its creates 50 ms slower than W0's, the deletes nothing. With
  step B (one run) the creates sent meanwhile took 453 ms at the median
  and 487 at p99 (n = 52), the deletes again 10.3 s.
- **Step B the same**: W2p20's 20 gone after 10.13 and 10.14 s, the
  creates sent meanwhile Ready in 454 ms at the median and 480 at p99
  (n = 6).
- **W3: the paused sandboxes' deletes in 0.3 to 0.4 s** (1.3 to 1.4 in
  the baseline), the creates after them 466 ms, the 3 sent meanwhile 713
  ms at the median (1,332). The deletes of paused pods are answered at
  once, so these are the workers working on 60 deletes side by side
  instead of one after the other.
- **Noise:** none to speak of; W2p20's two runs end 10.19 and 10.14 s
  after the deletes, W3's three 0.39, 0.31 and 0.36 s.

## W1: creates at rising rates

As in the baseline: creates at 5, 10, 20 and 40 a second, 60 s each,
from an empty cluster, nothing deleted, the run ending 5 minutes after
the load; step A 3 runs, step B 2.

| rate/s | controller | sent | create until Ready, ms: n | median | p95 | p99 | max | never Ready | Ready a second in the step | queue depth's slope, items a second |
|---|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 5 | baseline | 900 | 900 | 538 | 680 | 844 | 1,428 | 0 | 4.95 / 4.95 / 4.95 | 0.06 / 0.03 / 0.09 |
| 5 | step A | 900 | 900 | 526 | 594 | 608 | 746 | 0 | 4.97 / 4.97 / 4.97 | 0.00 / 0.00 / 0.00 |
| 5 | step B | 600 | 600 | 455 | 472 | 487 | 610 | 0 | 4.97 / 4.97 | 0.00 / 0.00 |
| 10 | baseline | 1,800 | 895 | 71,525 | 376,289 | 433,713 | 449,229 | 905 | 2.04 / 2.02 / 2.00 | 13.2 / 13.3 / 13.3 |
| 10 | step A | 1,800 | 976 | 56,309 | 367,018 | 430,797 | 447,146 | 824 | 2.52 / 2.47 / 2.45 | 14.0 / 13.9 / 14.0 |
| 10 | step B | 1,200 | 1,200 | 454 | 471 | 483 | 502 | 0 | 9.98 / 9.98 | 0.00 / 0.00 |
| 20 | baseline | 3,600 | 0 | | | | | 3,600 | 1.07 / 1.05 / 1.08 | 20.7 / 20.7 / 20.6 |
| 20 | step A | 3,600 | 0 | | | | | 3,600 | 1.10 / 1.10 / 1.05 | 20.8 / 20.9 / 20.9 |
| 20 | step B | 2,400 | 2,400 | 442 | 467 | 480 | 510 | 0 | 19.95 / 19.95 | 0.00 / 0.00 |
| 40 | baseline | 7,200 | 0 | | | | | 7,200 | 0.65 / 0.62 / 0.60 | 40.4 / 40.4 / 40.4 |
| 40 | step A | 7,200 | 0 | | | | | 7,200 | 0.67 / 0.65 / 0.63 | 40.4 / 40.5 / 40.3 |
| 40 | step B | 4,800 | 4,800 | 439 | 476 | 498 | 560 | 0 | 39.87 / 39.87 | 0.00 / 0.02 |

Where step A's knee is, and step B at 20 and 80 a second: one step of
60 s from an empty cluster (W1r6 to W1r8, W1r20, W1r80); step A once
at each rate, not three times, for the time; step B's runs are the
sweep's with 16 workers.

| rate/s | controller | sent | create until Ready, ms: median | p95 | p99 | max | Ready a second in the step | not Ready at the step's end | queue depth's slope, items a second |
|---|---|---:|---:|---:|---:|---:|---:|---:|---:|
| 6 | baseline | 1,083 | 644 | 4,691 | 5,545 | 5,858 | 5.55 / 5.57 / 5.53 | 27 / 26 / 28 | 0.90 / 0.95 / 0.99 |
| 6 | step A | 361 | 542 | 971 | 1,074 | 1,118 | 5.90 | 6 | 0.03 |
| 7 | baseline | 1,263 | 1,205 | 17,503 | 18,885 | 19,686 | 5.53 / 5.60 / 5.55 | 88 / 84 / 87 | 3.5 / 3.4 / 3.5 |
| 7 | step A | 421 | 553 | 4,571 | 5,023 | 5,133 | 6.52 | 29 | 0.32 |
| 8 | baseline | 1,440 | 3,645 | 30,045 | 32,961 | 34,045 | 5.53 / 5.85 / 5.48 | 148 / 130 / 151 | 5.7 / 5.0 / 5.7 |
| 8 | step A | 480 | 746 | 15,317 | 16,758 | 17,067 | 6.53 | 88 | 2.59 |
| 20 | step B | 1,200 | 442 | 462 | 480 | 574 | 19.8 | 9 | 0.00 |
| 80 | step B | 4,800 | 1,037 | 1,580 | 1,663 | 1,752 | 77.8 | 133 | 5.59 |

All creates of these single steps were Ready in the end.

- **Step A's W1 is the baseline's.** Every placement lists every
  sandbox from the API server inside the placement lock: 34 ms at 50
  sandboxes, 128 at 300, 257 at 800, 380 at 1,700, 540 at 3,300 and 650
  to 750 at 4,500 (run 1), the baseline's cost of a placement, now the
  lock's. From about 800 sandboxes on the lock is held all the time,
  and what the cluster places falls as it fills, as in the baseline. 10
  a second passes 2.5 a second instead of 2.0, and 20 and 40 none of
  their step within the run, the queues growing by what is sent.
- **Its knee moved from 5.5 to 6.5 a second** (W1r6 to W1r8): the other
  passes of a create, its bring-up and the look that sees it Running,
  run beside the placements in other workers instead of after them in
  one line, so the lock spends all its time on placements. At 6 a
  second the queue hardly grows (0.03 items a second against 0.95), at 7
  slowly (0.32 against 3.5), at 8 plainly (2.6 against 5.4).
- **Step B passes every step**, 40 a second as well: create until Ready
  439 to 455 ms at the median and 480 to 498 at p99, the fake node's 393
  ms bring-up and 50 to 60 ms of the controller, the API server and the
  watch; Ready a second equal to the rate, the queue's depth not growing,
  backlog at the step's end what 0.45 s of creates is. The lock was held
  9 % of the time, 4.8 ms per placement over the run with up to 4,500
  sandboxes, and the workers 1.44 busy of 16.
- **At 80 a second step B no longer quite keeps up** (W1r80): 77.8
  Ready a second, the queue growing 5.6 items a second from the minute's
  18th second, create until Ready 1.04 s at the median and 1.66 at p99,
  every create Ready in the end. The machine was the limit (below).
- **Noise:** small. Step A's runs agree within 2 % at 10 a second (Ready
  2.52, 2.47, 2.45), step B's two within 1 ms at the median of each
  step.

## W4: a create a second, deleted at Ready

A create a second for 300 s, each deleted once it is Ready; step A 3
runs, step B one (the same: 0.97 through, Ready 1.00 a second, 455 ms
at the median and 482 at p99, n = 300; the placement lock held 0.4 ms
per placement against 26 in step A).

| | through, gone a second | Ready a second | the backlog's slope, a second | create until Ready, ms: n | median | p95 | p99 | max | delete until gone, s: n | median | max |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| baseline | 0.09 / 0.09 / 0.09 | 0.28 | 0.90 | 249 | 75,407 | 110,518 | 114,329 | 177,906 | 86 | 54.1 | 175.2 |
| step A | 0.97 / 0.97 / 0.97 | 1.00 | 0.00 | 900 | 465 | 485 | 508 | 586 | 870 | 10.0 | 10.1 |

- **Every create passes, and every delete takes the node's 10 s.**
  Through is 0.97 a second, not 1.00, only because the 10 sandboxes
  deleted in the step's last 10 s were still in their delete when it
  ended: the backlog did not grow (0.003 a second), Ready came at 1.00 a
  second, create until Ready 465 ms at the median, as on an idle cluster
  (W0: 493). The baseline passed 0.09 a second, its queue growing 0.95
  items a second.
- **The workers did almost nothing**: 0.11 of one worker's time, at most
  one busy at a time in the per-second samples, the queue never deeper
  than 0; ten deletes at a time ran beside them, each in its goroutine.
- Noise: none; the three runs agree to 1 %.

## W5: creates against a population

As in the baseline: running sandboxes created at 15 a second, 30 s
quiet, then creates at 5 a second for 60 s; with 2,000 once, with 1,000
twice (W5p1000), for step A and for step B.

| | controller | the population Running after, s | create until Ready, s: n | median | p95 | p99 | max | Ready a second in the step | queue depth's slope, items a second |
|---|---|---:|---:|---:|---:|---:|---:|---:|---:|
| W1, the 5 a second step | baseline | | 900 | 0.54 | 0.68 | 0.84 | 1.4 | 4.95 | 0.06 |
| W5p1000 | baseline | 275 / 269 | 600 | 93.6 | 113.3 | 115.1 | 115.8 | 1.07 / 0.97 | 19.6 / 18.2 |
| W5p1000 | step A | 241 / 242 | 600 | 76.3 | 97.2 | 99.0 | 99.7 | 1.22 / 1.27 | 22.1 / 18.7 |
| W5p1000 | step B | 67 / 67 | 600 | 0.46 | 0.48 | 0.49 | 0.51 | 4.97 / 4.97 | 0.00 / 0.00 |
| W5 | baseline | 920 | 300 | 186.8 | 208.8 | 210.6 | 211.0 | 0.33 | 27.2 |
| W5 | step A | 863 | 300 | 167.7 | 191.3 | 193.2 | 193.8 | 0.40 | 39.5 |
| W5 | step B | 134 | 300 | 0.46 | 0.49 | 0.50 | 0.50 | 5.0 | 0.01 |

- **Step A is 10 to 20 % faster and still minutes**: 76 s at the median
  against 1,000 sandboxes (94 in the baseline), 168 s against 2,000
  (187). Its placement lists every sandbox from the API inside the lock,
  430 ms against 1,000 to 1,300 sandboxes and 720 against 2,000 to
  2,300, so it places 2.3 and 1.4 a second, and all 16 workers wait for
  the lock (5.8 and 9.6 s each): the looks at the running sandboxes
  queue behind them as they did behind the one worker.
- **Step B creates against 2,000 running sandboxes as against none**:
  461 ms at the median, 496 at p99 (W1's 5 a second: 455 and 487), and
  the populations were Running as fast as they were sent, 67 s for
  1,000 at 15 a second and 134 for 2,000, each sandbox in 447 to 449 ms.
  The placement took 3.5 to 4.0 ms against 1,000 to 1,300 sandboxes and
  7.4 against 2,000 to 2,300.
- **The looks are as before**: in the 30 s before the load 66.6 and
  133.2 passes a second for 1,000 and 2,000 running sandboxes, 1.7 to
  1.8 ms each, 0.11 and 0.24 of a worker; now they have 16.
- **Noise:** W5p1000's runs agree within 2 % in step A (population 241
  and 242 s, creates' medians 76.4 and 76.1 s) and to the ms in step B.

## The plan's bars

| bar (phase 5) | baseline | step A | step B | met |
|---|---|---|---|---|
| W2: create until Ready p99 of the creates sent during the deletes within 20 % of W0's (511 ms, step A's W0) | 602 s | W2 566 ms (n = 3, +11 %), W2p20 523 (n = 6, +2 %), W2r5 604 (n = 104, +18 %; the same runs' creates after the deletes 617) | W2p20 480 ms (n = 6, -6 %), W2r5 487 (n = 52, -5 %) | yes |
| W4 passes what W1 passes at the same rate, within 20 % | 0.094 of 1 a second | 0.97 gone and 1.00 Ready a second of 1 (-3 %: the last 10 s' deletes still running at the step's end) | the same, 0.97 and 1.00 (one run) | yes |
| W1: the queue starts to grow at 5 times the baseline's rate or more, 28 to 30 a second, or the limit named | grows from 6 a second on | grows from 7 to 8 a second on (Ready 6.5 a second at 7 and 8): no | 20 a second passes with 4 workers or more, 80 with 16 at 77.8 Ready a second and a queue growing 5.6 items a second: 13 times; the limit is the machine (next limit) | with step B |
| W5: reported | 187 s against 2,000, 94 s against 1,000 | 168 s, 76 s | 0.46 s, 0.46 s | reported |

## What the numbers say

- **A delete of a running sandbox no longer holds anything.** The
  node's 10 s are spent in a goroutine; the workers go on, and the
  finalizer goes once the node answered. N running sandboxes deleted
  together are gone after 10 s, not N × 10 s (W2: 60 in 10.3 s), and
  what is sent meanwhile is placed and Ready as on an idle cluster (W2,
  W2p20, W2r5 against W0). A delete a second is no longer the
  controller's ceiling (W4: 0.97 through, the queue empty).
- **Several workers alone do not raise the creates' ceiling** as long
  as a placement lists every sandbox from the API server: the list is
  inside the placement lock, as it has to be for the API to show the
  placement before, and so the lock is held all the time from about 800
  sandboxes on, 7 placements a second at most and fewer as the cluster
  fills (W1, the sweep). What the workers do give there is that the
  other passes no longer wait behind the placements: with 4 or 16
  workers every create of W1r20 was Ready in the end, with one 448 were
  not.
- **The list was the ceiling, and the cache with a ledger of bookings
  removes it**: 2.9 ms a placement at 1,200 sandboxes instead of 280
  (step A, the sweep), and no write waits for another's (the lock is let
  go before the status write). A create costs about 6 passes either way; with step B
  one worker passes 20 a second nearly (busy all the time, 1.0 s to
  Ready), 4 or more pass it at the fake node's pace (442 ms).
- **No placement counted a node short**, as far as the bench shows:
  the package's tests place six sandboxes at once on two nodes with
  room for four, and count a booking the cache does not show; on the
  bench every run spread the sandboxes evenly, and in the log's order
  (written after each status write, outside the lock, so not quite the
  lock's) each placement chose the emptiest node or one within 1 (16
  workers) to 3 (64) placements of it.
- **The machine is now the limit on the bench** (next section), then
  the placement's walk over the cache.

## The next limit

With step B the controller is no longer what limits the creates on this
bench; the machine is, and next the placement's walk over every
sandbox.

- **The machine's CPU.** At 80 creates a second (W1r80, 16 workers) the
  VM was 93 % busy over the minute, its load average 10.3 on 8 cores
  (13.4 at most): of its 7.4 busy cores the API server took 3.6, the
  controller 1.4, the fake nodes 0.4, etcd 0.4, and the rest of the
  machine 1.7, which is loadgen and the other sessions on the VM (with
  the bench idle, W2, the rest was 2.0 cores). With 64 workers it was
  95 %, and the creates slower (the sweep). The queue grew 5.6 items a second
  from the minute's 18th second on, while the workers were busy 15.6 of
  16; Ready came at 77.8 a second.
- **The API server is the biggest part of it**, 3.6 cores, for 520
  requests a second from the controller, 6.5 per create: 287 PUTs, the
  status writes of a create's passes, and 232 POSTs, nearly all of them
  the sandboxes' Events (about three per create), besides loadgen's 80
  creates and its watch. Fewer passes per create (a follow-up) would
  spend less of it.
- **The placement's walk.** Step B's placement reads no list from the
  API server, but it still walks every sandbox of the cache, under the
  lock, to sum the memory booked on each node: 2.2 to 2.5 µs a sandbox,
  at 20 a second as at 80 (0.4 ms at 200 sandboxes, 2.9 at 1,200, 12.1 at
  4,800). At 80 a second the lock was held 16 % of the time at the
  minute's start, with 800 sandboxes, and 95 % at its end, with 4,800: it
  would have been the limit a few seconds later. A cluster of 10,000
  sandboxes places at most about 40 a second this way. Sums per node,
  kept up to date from the informer's events, would make a placement
  cost the nodes, not the sandboxes.
- **Not the fake nodes or etcd**: 0.4 cores each at 80 a second, the
  nodes' bring-up 393 ms flat throughout.

## Seen on the way

- **In step A a placement waiting for the lock holds its worker.**
  Against 1,000 and 2,000 running sandboxes (W5) all 16 workers sat in
  the lock most of the time (5.8 and 9.6 s each, the lock held 100 %), so
  the looks at the running sandboxes queued behind them as they did
  behind the one worker: the queue grew 19 to 40 items a second (the
  baseline 18 to 27). Step B's placements hold the lock for milliseconds, and
  this goes away with it.
- **A sandbox's next pass can come before the cache has its last
  write.** With several workers the pass that a node's answer brings
  comes within milliseconds of the write before it, and may read the
  sandbox from a cache that does not have that write yet; its own write
  then fails ("the object has been modified") and is retried. In W3 41 to
  49 of the 60 pauses of each run went that way once (the baseline: 0
  and 1), the pauses no slower for it (create until Paused 1.69 s at the
  median, 1.81 before). At 80 creates a second with 64 workers, the
  machine full, 2,568 of the creates' writes did; with 16 workers at the
  same rate none, nor in any other run. Each costs a pass and logs a
  reconciler error; reading the cache only once it shows the pass's own
  last write would avoid them.
- **The stale second finalize is gone**: phase 0 saw a deleted sandbox
  finalized twice, the second time from the cache's stale object,
  failing on the UID precondition. A finalize now remembers the sandbox
  it finalized and does nothing for its stale copy; no run of either
  step logged a precondition failure.
- **The bake's record is not exercised.** No run, of the baseline or
  after, logged a bake recorded or failed, so the change that reads the
  entry again from the API after "already exists" or a conflict is
  neither measured nor tested on its own.

## Follow-ups

- **About 6 passes per create**, most with a status write, and about
  three Events: on this bench they are what the API server spends its
  cores on. Not changed here.
- **Sums per node** kept from the informer's events, so that a
  placement costs the nodes, not the sandboxes (the next limit).
- **The queue's rate limiter** for error requeues, 10 a second for all
  sandboxes after a burst of 100, if conflicts or node errors come in
  bulk.
- **Waiting for the cache to show a sandbox's own last write** before
  its next pass writes (Seen on the way).
- **`analyze.py`** tabulates neither the placement lock nor the workers
  one by one; its "worker's time per placement" means little with
  several workers.
- **The node's 10 s stop grace** stays as it is; a delete no longer
  waits for it in a worker.

## What is not shown

- **Everything the baseline does not show either** (its "What is not
  shown"): a fake node that is fast and exact, a local API server on
  tmpfs with a cluster-admin controller and no priority and fairness, no
  RBAC or admission policy, one replica, only creates and deletes, a
  shared machine. The bench's absolute numbers are this bench's.
- **No cluster.** Neither `hack/e2e.sh` nor a `startupbench` series ran
  (phase 4's last step and phase 6): this work was not to touch a
  cluster. A single create on v10 (524 ms to its first process) is not
  re-measured; on the bench a create on an idle cluster is as fast as
  before (W0: 493 ms against 494 at the median).
- **The leader change and the restart** of step B are reasoned and
  unit-tested (the first placement reads the API), not measured: the
  bench has one replica and every run starts its controller fresh, so
  only the first placement's API read is exercised.
- **Deletes that fail.** The fake node answers every `DeletePod`; a delete
  that fails or runs out (the 1-minute `deleteTimeout`) is covered by the
  package's tests only.
- **Hibernation, restore, the expiry, a lost node** under several
  workers: no object store on the bench, so their new paths (the expiry's
  delete, the delete left on the old node, the bookings of a restore and
  of a lost sandbox found) are tested with fake clients only.
- **Fewer runs than the baseline's in places**, for the time: step A's
  W1r6 to W1r8 once each (the baseline three times), its sweep without
  64 workers (with 4 and 16 the placement lock was full already); step B
  W1 twice, W2p20, W5 and W5p1000 as the baseline, W2r5 and W4 once, W0
  and W3 not at all (step B changes the placement, which they do little
  of).
- **Above 80 creates a second.** 10 fake nodes hold 6,000 sandboxes; a
  minute at 80 is 4,800. A higher rate needs more room on the fake nodes
  and, above all, a machine whose CPU is not the limit (the next limit).

## The raw rows, and running it again

The runs are under `/tmp/claude-1000/loadtest-runs/` on the dev VM, not
committed, in the baseline's layout: `after-a/` (step A, 16 workers),
`after-b/` (step B, 16 workers; its `W1r20-1` and `W1r80-1` are copies of
the sweep's runs with 16), `after-a-w1/` (the sanity run with one
worker), `sweep/w1` to `w16` (step A, W1r20), `sweep-b/w1` to `w64`
(step B, W1r20) and `sweep-b80/w16`, `w64` (step B, W1r80). Each run
records the controller's flags (`ctrl-args`) and the binaries' commit.

To run it again, the baseline's steps from `kubernetes/` of a worktree
at 3563077b (step A) or 07a7c785 (step B): `run.sh` builds the
worktree's programs. The flag goes in `CTRL_ARGS`:

```
CTRL_ARGS=--sandbox-workers=16 hack/loadgen/run.sh <out> W2 1
POP=20 CTRL_ARGS=--sandbox-workers=16 hack/loadgen/run.sh <out> W2 2
python3 hack/loadgen/compare.py /tmp/claude-1000/loadtest-runs/baseline <out>
```

W2r5 is `run.sh`'s W2 with `-rates 5` in place of `-rates 0.2`. The
placement lock's share of the time and its time per placement are from
`feos_sandbox_placement_seconds_sum` and `_count` in `metrics.jsonl`
(`/held`, `/wait`), which `analyze.py` does not tabulate yet.
