# feosd's bring-up, one limit after another

Test 2's 2a-small-hi on the v10 cluster's metal worker (six local NVMe
places, ADR 0074), repeated after each fix of feosd's way from a
create to a running pod, 2026-12-13 15:40 UTC to 2026-12-14 00:25 UTC.
`2026-12-13-places.md` ended with the limit in feosd, before the disk
was asked for; this is how it went from there. Raw runs:
`/data/cache/loadtest-runs/node5` to `node10` on the dev VM.

The node now keeps up with about 20 creates a second. At the start it
managed 7. Each fix took away one limit and showed the next. Most of
them only appear when many pods are on the node, many creates arrive
together, or both, so none of the unit tests had seen them. The
benchmarks that found them are in the tree now; they are ignored tests
that are run by hand (below).

## 2a-small-hi, step by step

256 MiB, `sleep infinity`, deleted 30 s after Ready, 60 s at each
rate; medians in ms, create until Ready as the client sees it, and
created until POD_STATE_RUNNING on the node:

| FeOS | create until Ready at 5 / 10 / 15 / 20 a second | node at 15 / 20 | Ready/s at 15 / 20 |
|---|---|---|---|
| 0497ef6b, before | 445 / 2,877 / 50,632 / 133,446 | 30,781 / 90,469 | 7.0 / 5.7 |
| 004028ee | 430 / 1,188 / 17,025 / 84,912 | 871 / 838 | 10.3 / 9.6 |
| 6ab08634 | 431 / 1,050 / 5,727 / none Ready | 11,224 / - | 2.3 / 0.0 |
| 8e99a796 | 426 / 1,093 / 16,923 / 67,669 | 9,223 / 20,556 | 9.3 / 6.4 |
| cba0a34e | 428 / 935 / 10,477 / 60,704 | 17,553 / 33,264 | 11.6 / 9.7 |
| 665af0f0 | 428 / 636 / 1,227 / 14,191 | 858 / 986 | 14.3 / 14.5 |
| dcc4a3cc | 432 / 621 / 970 / 2,364 | 765 / 1,558 | 14.8 / 19.3 |

With dcc4a3cc, at 20 a second, p95 is 3.5 s, and 60 creates were
still waiting at the end of the minute; at 15 a second, p95 is 1.3 s.

## The limits, in the order they showed

1. **Listings of every address on the node** (004028ee). Each new TAP
   device listed the node's addresses to find its own, because
   rtnetlink filters by device in userspace; every rules write listed
   them again. With 1,800 pods that is 42 ms per attach. Now the
   kernel filters (`NETLINK_GET_STRICT_CHK`), and the node's addresses
   come from its own devices. `place()` no longer queues for
   `records` behind every create, and copies under the pods' lock
   hold only what is read. Created until the disk is open went from
   30 s to 0.2 s at 15 a second.
2. **Three fsyncs per create under `records`** (6ab08634). The pod's
   record and the two address files were synced one create after
   another on the EBS root, about 100 ms per create. The writer now
   keeps what is queued together (a group commit, syncs at once), and
   the picks stay under the lock while the syncs do not. CreatePod
   answered in 0.4 s instead of 16 s at 15 a second.
3. **The microVM dispatcher starved its own events** (8e99a796). It
   took commands before events; with many bring-ups waiting, their
   GetVm polls kept it busy, the Created events that would end the
   waits were never taken, and Ready stopped altogether (6ab08634's
   row). Events now come first, and a waiter wakes for its own
   microVM's events only.
4. **One fsync per change of a microVM's record** (cba0a34e). `vms.db`
   is SQLite, WAL, synchronous FULL, on the EBS root, written by the
   dispatcher's single loop: six commits per pod, one after another.
   Changes that come together now share a commit, and a pod takes
   four. FULL stays (a lost record could leave a pod RUNNING without
   its microVM after a reboot). On the way: more than 32 dead
   microVMs at a start deadlocked feosd before it answered a call.
5. **A walk over every jail per create, on the runtime's threads**
   (665af0f0). A jail's user ID was found by reading every jail's
   manifest under a std mutex. At 15 a second that queue held all of
   the runtime's 96 threads, which also starved the logger (42,408
   dropped lines in one run) and the dispatcher. IDs are kept in
   memory, rebuilt from the manifests at the first create after a
   start, and the create's files are written on the blocking pool.
6. **An allocation per pod for each create under `records`, under
   musl's allocator** (dcc4a3cc). The place pick and address
   hand-out copied every pod's network view and built sets and TAP
   names from them. musl's allocator has one lock for all threads; on
   the busy node that made the section 69 ms per create with about
   600 pods, which capped creates at 14.5 a second. The picks now
   read the pods once, into sets sized once, and compare TAP names
   without building them.

Each was checked on the node with the restart test as well: 300 pods,
feosd restarted, `Pods: 300 kept`, all 300 running with their
feos-authn again. A delete storm of those 300 took 59 s at the start
and 38 s with 665af0f0.

## What it says

- **What is left at 20 a second is CPU, not waiting.** feosd used 8.7
  cores at 20 a second (0.7 at 5). Much of it is likely musl's
  allocator lock: copies of every pod under the pods' lock remain on
  every pod event (the log shipper's `shipping_logs`, the traces
  listener's `labelled`, `network_views` for each rules write). Two
  ways on: share pods' records so that a copy allocates nothing per
  pod, or give feosd another global allocator, which is a new crate.
- **The deletes are slow because of the test.** Every delete waits
  the full 10 s of grace because `sleep infinity` ignores SIGTERM.
  That kept about 620 pods on the node instead of 460. It never held
  a create up directly.
- **A new pod's feos-authn starts when the pod is RUNNING**, not
  before its containers as `node.md` says; only restored pods and
  credential changes start it earlier. Either the code or the text
  is to be changed; that is a decision of its own.
- **The timing tests are glibc builds.** feosd ships as static musl,
  where allocation under a lock costs much more under load; the
  benchmarks say to build for musl.

## How to run it

The series: `kubernetes/hack/loadgen/cluster.sh run <dir> 2a-small-hi
-command "sleep infinity" -cpu 1 -memory 256Mi -rates 5,10,15,20
-step 60s -delete ready -delete-after 30s -settle 3m`, on a node
tainted for the test with Flux paused. The benchmarks, each an ignored
test:

- `network::tests::attaches_are_timed`, as root in a network namespace;
- `pods::tests::adds_are_timed` and `creates_at_once_are_timed`;
- `dispatcher::tests::pods_through_the_dispatcher_are_timed` (with
  `VMDB_BENCH_DIR`; a dm-delay device stands in for a slow disk);
- `creates_beside_many_jails_are_timed` (with `JAIL_BENCH_DIR`).
