# One node alone, after the fixes

Test 2 of the load test plan (`2026-12-11-load-test-plan.md`) again, on
the same metal worker of the v10 cluster, with FeOS c48d3e85: the fixes
of everything `2026-12-12-one-node.md` found. Same series, same flags,
same setup; one new series at higher rates. All on 2026-12-13 between
04:38 and 06:11 UTC, one run each.

## What changed between the runs

- feosd writes a pod's network rules alone, in one batch, on a netlink
  socket that stays open; one writer coalesces the waiting changes (the
  whole table only at start, every 60 s and after a failure).
- No child of feosd holds a TAP device (a fork gate); a pod being
  deleted is `POD_STATE_DELETING` until its addresses are free, and a
  second `DeletePod` waits for the first.
- diskd serves ublk with user copy: request buffers from a pool, only
  while a request needs one, nothing locked (128 MiB a disk before).
  Reads walk the top's extents within their own range; a write into
  part of a block fills the rest from the chain first; a device's
  thread closes its control ring once the device is up.
- The controller calls the node beside its workers, places from
  per-node sums, skips passes on a cache behind its own write, and
  retries a failed first start.

The control plane was 0.02 to 0.05 cores in the first run and not the
limit; nothing here is about it.

## Setup

As in the first run: Flux suspended (the same 23 objects), the worker
reserved with the taint `loadtest.feos/reserved=true:NoSchedule`, one
controller replica and feos-admin moved off it, the runner on an m6in,
the host sampler on the worker. feos-node `c48d3e8` (built by hand from
c48d3e85, guest kernel of 655ed57: the config change since names no
rustc), controller and admin from FeOS's CI for c48d3e85.

Caveats:

- The host sampler did not start at setup (`cluster.sh` found its own
  `pgrep`; fixed). Started by hand at 04:42: smoke1 and the first three
  minutes of 2a have no host samples.
- 2a-small-hi overloaded the node; loadgen ended with 880 sandboxes
  still to be deleted, which were deleted at once by hand (the storm
  2a-small-hi below) before 2b began.
- The first run's storm times count from the first delete reaching the
  node, this run's from the `kubectl delete`; a few hundred ms apart.

## 2a: creates and deletes a second

Each sandbox deleted 30 s after Ready, 2 vCPU, 2 GiB. ms unless s.

| rate/s | n | create until Ready: median | p95 | p99 | the wait for the rules: median | p95 | node, created until running: median | p95 | delete until gone, s: median | p95 |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 1, before | 60 | 495 | 723 | 772 | 14 | 43 | 417 | 636 | 11.0 | 11.1 |
| 1, after | 60 | 480 | 671 | 777 | 15 | 83 | 389 | 590 | 10.9 | 11.0 |
| 2, before | 120 | 537 | 722 | 827 | 15 | 37 | 452 | 641 | 11.1 | 11.3 |
| 2, after | 120 | 535 | 717 | 815 | 15 | 89 | 449 | 639 | 11.0 | 11.1 |
| 5, before | 300 | 747 | 23,622 | 26,799 | 42 | 8,202 | 641 | 9,091 | 19.6 | 25.9 |
| 5, after | 300 | 661 | 1,213 | 1,424 | 20 | 202 | 573 | 1,131 | 11.2 | 11.5 |

Each sandbox deleted right after its probes (2a-hold0):

| rate/s | n | create until Ready, before: median | p95 | after: median | p95 | p99 |
|---|---:|---:|---:|---:|---:|---:|
| 2 | 120 | 564 | 685 | 514 | 725 | 835 |
| 3 | 181 | 645 | 849 | 516 | 806 | 851 |
| 4 | 240 | 713 | 1,055 | 579 | 877 | 1,003 |
| 6 | 361 | 4,685 | 15,145 | 596 | 977 | 1,382 |

Before, the node's limit was about 4 creates a second with deletes
beside them; at 5 and 6 the backlog grew. After, both hold.

## 2a-small-hi: higher rates (new)

1 vCPU, 256 MiB, deleted 30 s after Ready, 60 s a step.

| rate/s | n | create until Ready: median | p95 | CreatePod call: median | created until the disk is open: median | p95 | the wait for the rules: median | p95 |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| 5 | 300 | 462 | 1,186 | 53 | 40 | 455 | 15 | 227 |
| 10 | 600 | 2,227 | 7,438 | 680 | 880 | 3,518 | 46 | 374 |
| 15 | 901 | 37,468 | 80,803 | 14,786 | 22,116 | 51,695 | 68 | 153 |
| 20 | 1,200 | (320 Ready in the step) | | 51,568 | 69,182 | 90,780 | 154 | 329 |

The limit is now between 5 and 10 creates a second, and it is no longer
the rules (their wait stays under 0.4 s): it is the time from the
create until the pod's disk is open, which grows from 40 ms to a
minute. Over the whole series the host's IO pressure was 88 to 99 %
(some) and 80 to 84 % (full) while its CPU was 9 to 16 % busy.

## Why: the node's state is on its EBS root volume

Corrected by `2026-12-13-places.md`: with the pods on the node's local
disks the limit stays where it was. It is in feosd, before the disk
is asked for, and the host's IO pressure is not the disks'. What
follows is what was measured, not why.

The i7i.metal-24xl has six local NVMe instance-store disks of 3.75 TB
(`nvme1n1` to `nvme6n1`), none of them used. `/var/lib/feos`, with
diskd's tops, the VMs' directories and the memory files, is on the
500 GiB EBS root volume (`nvme0n1`), with the containerd store, the
journal and the logs.

Measured on the host at 1 create a second with 1,300 sandboxes running
(2b-small): `nvme0n1` busy 42 % of the time, about 790 writes and 22 MB
a second; per process, Firecracker 10 MB/s written and 20 MB/s read
(the guests' disks through ublk), diskd 1.9 MB/s, udev 1.5 MB/s read
(probing the new ublk devices). At 10 to 15 creates a second that is
several thousand IOs a second, about what a gp3 volume gives without
provisioned IOPS (3,000 by default).

Not measured: the volume's provisioned IOPS and throughput (the
account's EC2 API was not used), and the same series with
`/var/lib/feos` on the instance store.

## 2b, 2c, 2d: populations

| series | n | first 50: create until Ready, median before | after | last bucket: before | after |
|---|---:|---:|---:|---:|---:|
| 2b, idle, 2 GiB | 226 | 482 | 468 | 530 | 494 |
| 2b-small, idle, 256 MiB | 1,800 | 440 | 421 | 1,595 | 799 |
| 2c, busy, 2 GiB | 226 | 411 | 390 | 1,113 | 1,029 |

At 1,800 small sandboxes:

| | before | after |
|---|---:|---:|
| diskd's memory | 233 GiB | 885 MiB |
| host memory used | 455 GiB | 231 GiB |
| create until Ready, last bucket p99 | 1,793 | 1,025 |

The memory wall of about 3,000 small sandboxes the first run
extrapolated (diskd's 128 MiB a disk) is gone; the controller's booking
(60 % of the node's memory) is the cap again. 2c is unchanged: busy
vCPUs are not booked and slow the host as before.

2d (churn at 0.5, 1, 2 a second on 100 and 200 idle sandboxes), create
until Ready, median at 2 a second: 615 before, 528 after on 100; 663
before, 534 after on 200.

## Storms

The whole population deleted at once.

| population | sandboxes | the last pod deleted on the node, s, before | after | the last Sandbox object gone, s, before | after |
|---|---:|---:|---:|---:|---:|
| 2b, idle, 2 GiB | 226 | 48 | 31 | 50 | 37 |
| 2c, busy, 2 GiB | 226 | 50 | 31 | 51 | 36 |
| 2b-small, idle, 256 MiB | 1,800 | 356 | 166 | 296 | 169 |
| 2a-small-hi's rest, 256 MiB | 846 | | | | about 75 |
| 2d, 100 / 200 | 100 / 200 | | 20 / 28 | | 22 / 35 |

The last object is now gone after feosd's last delete, not 60 s before
it: `POD_STATE_DELETING` holds the controller's repeated `DeletePod`
until the node is done. The controller's `DeletePod` still ran into its
deadline 2,831 times with 1,800 (4,310 before); each repeat now joins
the delete in flight, so they cost log lines, not correctness.

## Failures

Before: 3 of 902 creates failed in fast churn (TAP "Resource busy", a
Firecracker seccomp panic). After: none in about 7,000 creates; no TAP
busy, no panic in feosd's log. 518 CreatePod calls ran into their
deadline in 2a-small-hi's overload and were retried; every one of those
sandboxes came up.

## What it says

- The node's network rule write, the first run's limit, is gone: the
  wait for the rules stays under 0.5 s up to 20 creates a second.
- With deletes beside the creates the node now holds 6 a second (2
  GiB) and 5 a second (256 MiB, 30 s held); past that the disk path
  limits, on a host whose state sits on a network volume.
- Memory per idle sandbox on the host fell by half at 1,800; diskd no
  longer counts.
- Next: `/var/lib/feos` on the instance store (a RAID 0 of the local
  NVMe disks), then this series again to find the next limit. Done as
  ADR 0074 (a place on each disk, no RAID 0): the limit stayed
  (`2026-12-13-places.md`).

## How to run it

As `2026-12-12-one-node.md`; the series with their flags are in the
raw runs' `args` files. 2a-small-hi:

```
NODE=<the worker> kubernetes/hack/loadgen/cluster.sh run <out-dir> 2a-small-hi \
  -command "sleep infinity" -cpu 1 -memory 256Mi -rates 5,10,15,20 -step 60s -delete ready -delete-after 30s -settle 3m
```
