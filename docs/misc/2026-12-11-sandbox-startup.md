2026-12-11 How long a sandbox takes to start, step by step
=========================================================

Measured on v10 (one i7i.metal-24xl node, Firecracker 1.17.0) on
2026-12-10, before and after each change that day. The last series is
the state after the guest kernel diet (655ed57): a sandbox runs its
first process in the microVM 524 ms after its Create (median), from
927 ms in the morning.

## How it was measured

- 30 sandboxes per series, one after another, plus one warm-up that is
  not counted. Defaults: 2 vCPU, 2 GiB, `docker.io/library/python:3.13-slim`
  from a baked layer (ADR 0022), `sleep infinity`.
- The client is a pod pinned to the node, so it shares feosd's clock.
  It creates a Sandbox, watches it with client-go and, through the
  door, runs `echo $EPOCHREALTIME` in it three times.
- "At Ready": the first exec is sent when the client sees Ready.
  "Eager": it is sent right after the Create, as an agent does; the
  door waits for the sandbox.
- Each step's times are joined from the controller's JSON log, the
  Sandbox's events (µs eventTime), feosd's log and the guest's clock.
- All times in ms. n = 30, so p99 is interpolated between the two
  largest values: read it as "the worst run or so", not as a stable
  percentile.
- The tools: `kubernetes/cmd/startupbench` and
  `kubernetes/hack/startupbench/` (`run.sh <out-dir> [ready|eager] [runs]`
  runs a series and prints these tables; `compare.py` sets two series
  side by side).

## Now (series H: at Ready, after 655ed57)

| Path | mean | median | sd | p95 | p99 | max |
|---|---:|---:|---:|---:|---:|---:|
| Create until the client sees Ready | 514 | 490 | 103 | 553 | 899 | 1038 |
| **Create until the first process runs in the microVM** | **540** | **524** | 103 | 589 | **926** | 1060 |
| Create until the first answer is read | 545 | 528 | 103 | 594 | 930 | 1064 |
| Node's part: CreatePod until POD_STATE_RUNNING | 396 | 393 | 15 | 422 | 440 | 447 |
| First exec, round trip | 31 | 28 | 12 | 45 | 77 | 87 |
| Second exec, round trip | 9 | 9 | 1 | 11 | 11 | 12 |

The steps, in the order they happen:

| Who | Step | mean | median | sd | p99 | share |
|---|---|---:|---:|---:|---:|---:|
| apiserver | Create (POST, admission, etcd) | 15 | 12 | 8 | 43 | 3 % |
| controller | Watch event, finalizer written | 13 | 12 | 7 | 32 | 2 % |
| controller | Resolve: template, registry manifest GET, status | 44 | 24 | 100 | 419 | 8 % |
| controller | CreatePod: credentials, pull token, bake lookup, gRPC | 18 | 18 | 2 | 23 | 3 % |
| feosd | Disk from the baked layer, network | 46 | 45 | 8 | 77 | 9 % |
| feosd | VM record, jail, Firecracker process | 21 | 21 | 2 | 27 | 4 % |
| feosd | Firecracker configured, InstanceStart | 42 | 42 | 6 | 61 | 8 % |
| guest | Kernel boot until `/init`, guest setup, attach | 187 | 184 | 8 | 206 | 35 % |
| feosd | Time and configuration pushed | 9 | 8 | 2 | 12 | 2 % |
| guest | Container start (FeID socket, main) | 92 | 93 | 7 | 107 | 17 % |
| controller | Node's event until status Running | 10 | 10 | 2 | 13 | 2 % |
| apiserver | Status write until the client sees Ready | 18 | 16 | 7 | 37 | 3 % |
| door | Exec: client to door, auth, access review, wake | 11 | 9 | 9 | 45 | 2 % |
| guest | Exec: door to node to guest, the process starts | 15 | 14 | 4 | 27 | 3 % |

By component:

| Component | mean | median | p99 | share |
|---|---:|---:|---:|---:|
| guest (boot and container) | 294 | 291 | 330 | 54 % |
| feosd | 118 | 116 | 147 | 22 % |
| controller | 85 | 65 | 466 | 16 % |
| kube-apiserver | 32 | 30 | 68 | 6 % |
| door | 11 | 9 | 45 | 2 % |

Within the guest's boot: 30 ms from the VM running until the guest
kernel's clock starts, 157 ms from there until the guest attaches; the
container's PID 1 runs 220 ms after the kernel starts.

What the numbers say:

- The tail is the registry. Every step but Resolve has its p99 within
  25 ms of its median. Resolve's median is 24 ms, its p99 419 ms: the
  controller's cached registry answer lives 5 minutes, as does Docker
  Hub's anonymous token, so once every 5 minutes a create asks again
  and gets a new token (+360 to 600 ms). Without those runs the total's
  sd is about 18 ms.
- The guest is the largest block: kernel boot and container start are
  more than half. Restoring a guest booted ahead (ADR 0073) is the
  next step for it.

## How it got there (all series of 2026-12-10)

| Series | State | Exec | Create → first process: mean | median | sd | p99 |
|---|---|---|---:|---:|---:|---:|
| A | controller 73c0a7b4, node 5f5de806 | at Ready | 951 | 927 | 117 | 1406 |
| B | same | eager | 1245 | 1222 | 58 | 1441 |
| C | registry answer cached 5 min (2b147f56) | at Ready | 777 | 763 | 64 | 1015 |
| Dr | same, again in the evening | at Ready | 776 | 765 | 70 | 1031 |
| D | same | eager | 1082 | 1063 | 70 | 1352 |
| F | startup work (d4fbd5ac) | at Ready | 595 | 566 | 131 | 1111 |
| E | same | eager | 572 | 558 | 74 | 849 |
| H | guest kernel diet (655ed57) | at Ready | 540 | 524 | 103 | 926 |
| G | same | eager | 523 | 508 | 69 | 786 |

Per step, median, morning (A) against evening (H):

| Step | A | H |
|---|---:|---:|
| Resolve (registry GET) | 169 | 24 |
| feosd, created until disk | 76 | 45 |
| Kernel boot until attach | 247 | 184 |
| Container start | 166 | 93 |
| controller, all | 239 | 65 |
| feosd, all | 219 | 116 |
| guest, all | 428 | 291 |

What each change took off:

- Caching the registry's answer (2b147f56): the controller asked Docker
  Hub before every sandbox, a 155 ms GET (96 ms of it the round trip to
  us-east-1).
- The startup work (d4fbd5ac): the door wakes on the informer's change
  instead of polling every 500 ms, so an eager exec no longer waits
  ~300 ms; resolve, place and create in one pass; the disk prepared
  while the nft rules are written; the jailer started with clone3
  into its cgroup; SQLite in WAL mode; the guest's image-ref shortcut
  and no GetContainer before the create (container start 166 → 90).
- The guest kernel diet (655ed57): 354 options off, LZ4; boot until
  attach 255 → 184.
