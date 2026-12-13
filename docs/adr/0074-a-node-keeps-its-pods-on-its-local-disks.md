# ADR 0074: A node keeps its pods on its local disks, a filesystem on each, a pod on one

**Status:** Proposed · **Date:** 2026-12-13

A node finds its local NVMe disks when it is set up, formats each that
is empty with XFS of its own, and mounts each under `/var/lib/feos` as a
place of its own; no RAID joins them. Each pod lives on one place: its
disk's top, its volumes, its VM directory with the memory a suspend
writes. feosd picks the place at the pod's create, the one with the
fewest pods among those with room, and the pod keeps it for its life;
a restore picks again. What all pods share, the cache of chunks, is
spread over the places by the chunks' hashes, except chunks not yet in
the object store, which are on their disks' places. A node without local
disks has one place, `/var/lib/feos` as today. The same step does this
wherever feosd runs: in the feos-node pod on Kubernetes, under FeRun
and under the Kubernetes control plane alike, under systemd, and under
feos-host-init. Formatting runs `mkfs.xfs`, the node's one exception
to syscalls first, beside the guest's `mke2fs`.

## Context

- Test 2 of the load test, run again after its fixes
  (`docs/misc/2026-12-13-one-node-after.md`), found the next limit of
  a metal node between 5 and 10 creates a second: the time from a
  create until the pod's disk is open grew from 40 ms to a minute, with
  the host's IO pressure at 88 to 99 % and its CPU at 9 to 16 %. The
  node's state was on its EBS root volume, which also carries the
  container store, the journal and the logs, while its six local NVMe
  disks of 3.75 TB were unused. Nothing in FeOS uses local disks.
  Run once more with this decision built
  (`docs/misc/2026-12-13-places.md`), the limit stayed: it is in
  feosd, before the disk is asked for, and the IO pressure was not the
  disks'. The pods' writes are off the network volume, which has a
  fraction of the local disks' room.
- A pod's IO is its own: its top takes its writes, its VM directory
  the memory of a suspend (ADR 0008), its volumes their writes
  (ADR 0016). What pods share is read: the chunks of their layers,
  cached by diskd, mostly from the page cache once warm.
- diskd moves files only within a directory (a temporary file renamed
  into place) and copies no extents between files: nothing ties a
  pod's files to the filesystem of another pod's or of the cache.
- feosd runs in four ways (ADR 0009, ADR 0020): in the feos-node pod
  of a Kubernetes cluster, whose control plane is FeRun (EKS) or the
  Kubernetes controllers (ADR 0070), with the same image and the same
  `prepare` step before diskd; under systemd from the packages; and
  under feos-host-init, where `/var/lib/feos` is a tmpfs and the pods'
  disks are in memory.
- Local NVMe disks of a cloud instance are its instance store: they
  survive a reboot, not a stop or a replacement. A pod's state outlives
  its node only through the object store (ADR 0008, ADR 0011), on any
  disk.

## Decision

### Finding and formatting

- **One step for every way feosd runs.** A node's setup, before diskd
  and feosd start, finds its local disks, formats the empty ones and
  mounts all of them. It is one function of the node's code, called by
  feos-host-init at boot, by the feos-node image's `prepare` step on
  Kubernetes, and by a unit of its own before diskd and feosd under
  systemd. It is idempotent: a disk that is mounted stays, a disk that
  is FeOS's is mounted, an empty one is formatted first.
- **Only empty disks.** A disk is taken when it is a whole local NVMe
  namespace, not a network volume (an EBS volume is NVMe too, and a
  blank one may be a volume a driver is about to format), not the root
  disk, not mounted or held anywhere, with no partitions, and its first
  and last MiB read as zeros, or, on a cloud's instance store, which
  reads as noise when it is new, as noise: every sector of them noise
  or zeros, and no header in them. Anything else, a partition table, a
  filesystem, an LVM or LUKS header, any byte that is not zero, is left
  alone and logged. An operator can name the disks instead, which still
  must be empty or FeOS's, or turn the step off. A disk the operating
  system set up is never taken: such a node keeps its one place until
  its setup leaves the disks empty.
- **Known by label, not by name.** Each disk FeOS formats gets the
  label `feos-<n>`, and is found by it at every later start. Device
  names change between boots; the label stays with the disk.
- **XFS, by `mkfs.xfs`.** XFS's allocation groups take many files
  growing at once, and diskd's tops rely on `SEEK_DATA`, `SEEK_HOLE`
  and holes of the filesystem's block size, which it serves well.
  No syscall makes a filesystem, so the step runs `mkfs.xfs` once per
  disk, with fixed arguments, the disk and its label. It is the node's
  only userspace tool, as `mke2fs` is the guest's (ADR 0016); mounting
  and everything else are syscalls. The packages and the feos-node
  image carry xfsprogs.

### Places and pods

- **A place per disk.** Each local disk is mounted as a place under
  `/var/lib/feos`. A node without local disks, or with the step off,
  has one place: `/var/lib/feos` itself.
- **A pod on one place.** At a create feosd picks the place: among the
  places with room (a share of the filesystem free, set by the node,
  and the pod's disk above it if it has a size of its own) and no
  errors, the one with the fewest pods, then the most free.
  The pod's top, the disks of volumes made for it and its VM directory
  are on that place, and the pod keeps it until it is deleted; a volume
  keeps the place it was made on. The place is in the
  pod's record and in diskd's row of each of its disks, so that a
  restart of either finds them. A restore, from the node's snapshot or
  the object store, picks again; nothing moves a running pod.
- **The cache spread by hash.** diskd's chunk cache keeps one budget
  and one order of use, and stores each chunk that is in the object
  store on the place its hash names: a chunk's hash decides its place
  as it decides its directory. A place that leaves takes its share of
  the cache with it; its chunks are fetched again. A chunk not yet in
  the object store (a hibernation, a bake or an import on its way) is
  the node's only copy, and is on the place of each disk whose layer
  it is, so that a lost disk loses only its own pods' data.
- **A place that fails.** A place whose IO fails takes no new pods.
  Its pods fail as a node's pods fail when their disk fails; their
  control plane replaces or restores them elsewhere. The other places
  go on: one disk lost costs its pods, not the node's.
- **A place that is new.** A node whose instance store was replaced
  finds its labels gone and formats the disks again. diskd's rows and
  feosd's records of pods on a place that is empty are lost pods, as
  after the loss of a node: reported, never served from an empty top.

### On Kubernetes

The feos-node pod mounts on the host, not in the pod: its `prepare`
step mounts with bidirectional propagation into `/var/lib/feos`, and
diskd and feosd see those mounts. The mounts stay when the pod ends,
so a new feos-node pod, of a rollout or a restart, finds them mounted.
FeRun's and the Kubernetes control plane's manifests for feos-node
get the same change. Bidirectional propagation needs the host's
`/var/lib/feos` on a shared mount, which systemd makes the default. A
`prepare` whose mounts would not reach the host, in a manifest without
the change, takes no disk, says so, and keeps the places mounted
already: the node runs on as before.

## Alternatives considered

- **A RAID 0 of the local disks, one filesystem.** One place, no
  placement, and a single pod could use every disk. Rejected: one disk
  lost loses every pod on the node, an array has to be assembled before
  diskd can recover its devices, and the stripe adds a layer to every
  IO. A pod's IO fits one NVMe disk with room to spare.
- **The operating system mounts the disks.** Gardener's, Amazon
  Linux's or cloud-init's setup could format and mount them. Rejected
  as the rule: every way feosd runs would need its own setup, and
  feos-host-init has none. A disk the operating system did set up can
  still be named.
- **ext4 by `mke2fs`, the tool already allowed.** Avoids a second
  exception. Rejected for the node: diskd's tops are large sparse files
  written by many pods at once, which XFS takes better, and diskd was
  measured on XFS. `mke2fs` stays the guest's.
- **A place per pod chosen by diskd alone.** diskd sees the disks, but
  a pod's VM directory and volumes are feosd's; feosd picks, diskd
  follows.

## Consequences

- A node with local disks takes the pods' IO off its root volume. On
  the metal node of the load test the limit moves from the root
  volume to whatever is next; Test 2 is run again to find it.
- A node whose operating system is FeOS keeps its pods' disks on its
  local disks instead of in memory, which answers the backlog's
  question of where its diskd keeps its state.
- A rollback of feosd or diskd to a version without places finds no
  pods on a local place: before it, the node's pods are stopped or
  restored elsewhere.
- Nodes report their places, their size and their free space in their
  inventory. FeRun books a pod's disk against its node's disk space:
  the node's free space is what one pod can get, the free space of its
  place with the most, not the sum over its places. The Kubernetes
  control plane books memory alone.
- The node gains one userspace tool and a package dependency.

## Open questions

- Whether a control plane books a pod's disk space on a place, as it
  books memory, or whether a node's free share is enough.

## History

- 2026-12-13: proposed after the second run of Test 2 found the root
  volume to be the node's limit. Corrected the same day as it was
  built: named directories dropped (a disk the operating system set up
  is never taken), network volumes excluded, an instance store that
  reads as noise taken as empty, the cache's chunks not yet
  uploaded kept on their disk's place, FeRun's booking of disk space
  stated.
