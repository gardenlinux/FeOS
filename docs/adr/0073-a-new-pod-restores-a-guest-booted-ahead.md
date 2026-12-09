# ADR 0073: A new pod restores a guest booted ahead, instead of booting one

**Status:** Proposed · **Date:** 2026-12-08

A new pod no longer boots its guest's kernel. Each node keeps boot
snapshots: a guest of one guest version, one Firecracker and one shape
of VM, booted until it waits for its first word from the host, before
it mounts a disk or learns anything of a pod, and snapshotted there. A
create restores the snapshot of its pod's shape into the pod's jail,
with the pod's disk, TAP device and metadata in place of the
snapshot's, and unparks the guest with a fresh seed and its instance;
the guest mounts the pod's disk and attaches as after a boot, and the
host pushes the time and the network as it does then. The snapshot's
memory is a file that the clones map privately, so they share its
pages until they write them. A boot snapshot is made on the node the
first time a shape is needed, never leaves it, and is dropped when what
it pins changes. Anything that fails before the guest unparked boots
the pod cold, on its untouched disk.

## Context

- A start with a baked image (ADR 0022) took 1541 ms to Ready on a
  metal node (median, n = 50, on the Kubernetes control plane). The
  node's part was 1062 ms: 76 ms to open the disk, 281 ms to start
  Firecracker, 504 ms from Firecracker's start until the guest
  attached, and 194 ms for the container. Of the 504 ms, the kernel
  took 259 ms until it ran `/init`, and the guest's own setup about
  200 ms: mounting its data volume, starting its services, and the
  host's pushes before the attach.
- Part of that is waste, which is fixed apart from this ADR: the
  kernel's messages on the serial console (each byte a VM exit; with
  `quiet`, a boot on a nested development VM reached `/init`'s first
  output after 621 ms instead of 1632 ms), a zstd initramfs
  unpacked at every boot, and waits that look again every 250 ms. What
  remains after that is the boot itself: a kernel that initialises, an
  initramfs unpacked, and a PID 1 that starts. Every new pod pays it,
  and every pod's boot is the same until the guest touches its disk.
- ADR 0022 bakes an image's disk, not its memory: a pod on a baked
  layer boots its guest. ADR 0008 snapshots a running pod and restores
  it on its node or, from the object store, on another; a snapshot pins
  the Firecracker version, CPU model and host kernel it was written on.
  A restore resets the guest's vsock connections, and its uplink
  attaches again (`RECONNECT` in the lifecycle protocol).
- Everything a guest learns of its pod comes from the host after the
  guest attaches: the time (ADR 0027), the network, the metadata, the
  FeID material (ADR 0014), the containers. The guest mounts its data
  volume before it attaches, in its first-boot setup.
- A VM's files sit in its jail at the same names for every VM: `data`
  and `volume<N>` for its disks, `v.sock` for its vsock, `fc.sock` for
  the API; every guest has vsock CID 3. The TAP device and the MAC are
  the pod's (`pod-<id>`, `06:00:` and four bytes of the ID's hash, ADR
  0019), the same after every boot and restore of the pod.
- The guest kernel has ACPI and `CONFIG_VMGENID`: a VM generation ID
  that changes when a snapshot is loaded makes the kernel reseed its
  random number generator. The guest kernel also has `CONFIG_VIRTIO_MEM`.

## Decision

### A boot snapshot is a guest that waits for the host

- A guest booted with `feos.park` on its kernel's command line runs its
  first-boot setup up to its virtual filesystems and stops there,
  before it mounts its data volume: it attaches with the reason
  `PARKED` and waits on that call for the host's `Unpark`. It has no
  services, no listeners, no network configuration and no clock but
  kvm-clock's.
- On a `PARKED` attach of a boot it made for a snapshot, the microVM
  service pauses the VM, writes a full snapshot, punches the pages of
  zeroes out of its memory file (ADR 0008) and ends the VM.
- The snapshot's VM is made as a pod's would be, with stand-ins for
  what is the pod's: a sparse disk of zeroes of the blank data
  volume's size for `data` (and for each volume), a TAP device of the
  node's own that carries nothing, the pod MAC of no pod, and an empty
  metadata service where the shape has one. The parked guest reads
  nothing of them but what its kernel probes.
- Only a guest whose package says it parks (a declaration in the
  guest's directory) is ever parked; any other boots cold.

### One per guest, Firecracker and shape, kept on the node

- A boot snapshot is keyed by the guest version, the Firecracker
  version and the shape: vCPUs, memory, the number of volumes, whether
  the pod has a network and a metadata service, and the balloon's
  settings. Firecracker cannot add a device or memory to a snapshot it
  loads, and a balloon that keeps a larger VM small still shows the
  guest the larger memory, which software sizes itself by: so each
  shape has its own.
- It records what it pins, as a pod's snapshot does (ADR 0008), and is
  loaded only on a node with the same; a node whose host kernel or CPU
  model differs drops it. It lives under `/var/lib/feos/templates/`,
  its vmstate, its memory file and its host record, owned by root, and
  is never put in the object store.
- It is made in the background the first time a create finds none for
  its shape; that create boots cold. A key has one build at a time. A
  node keeps a few, the least recently used dropped first, and drops
  those whose guest or Firecracker is uninstalled.

### A create restores it and unparks the guest

- A create whose shape has a boot snapshot makes the pod's jail as
  for a boot, with the pod's disk, volumes and TAP device, links the
  snapshot's memory file into the jail, and loads the snapshot with
  the vCPUs stopped, its memory a file that Firecracker maps privately.
  At the load, the interface is given the pod's TAP device; after it,
  each drive is updated in place, so that Firecracker opens the pod's
  disk at the same name in the jail and tells the guest its size; the
  metadata goes in as after a restore. Then the vCPUs run.
- The guest's parked call was reset with its vsock: it attaches again
  as `PARKED`. The host answers a clone's parked guest with `Unpark`,
  which carries the instance (the pod's ID) and 32 bytes of the node's
  randomness. The guest adds the bytes to its kernel's pool, drops the
  buffers of its disks and reads their partitions anew, and goes on
  with its first-boot setup: it mounts the pod's disk, starts its
  services and listeners, and attaches with the reason `CLONE` and its
  instance. From there the host does what it does after a boot: it
  pushes the time and the network, whose configuration now names the
  interface's MAC, which a clone takes as its own, and the pod comes up
  as any other.
- The clones share the snapshot's pages through the page cache until
  they write them. The link in a jail goes with the VM; the snapshot
  stays.

### Nothing of a pod, nothing secret

- A boot snapshot holds no pod's disk, address, MAC, time, metadata,
  identity, token or environment: the parked guest never got any. A
  test boots a snapshot's guest and checks it.
- Every clone gets fresh randomness twice: the VM generation ID
  changes at each load, and the guest reseeds; `Unpark` adds the
  host's bytes before the guest makes anything of them. Before it
  parks, PID 1 makes no key, nonce or token.
- The guest's boot ID is the snapshot's and the same in all its
  clones; a clone's `Hello` carries its instance beside it, and the
  host goes by both.
- vsock (CID 3, the socket at the same name in each jail) and the jail's
  file names need nothing per clone. The TAP device, the MAC, the
  metadata, the clock (ADR 0027) and the FeID material come after the
  load, as they come after a boot or a resume.

### What fails before the unpark boots cold

- A snapshot whose pins do not match, a load that fails, a drive that
  is not updated, or a guest that does not attach as `CLONE` within a
  few seconds ends the clone; the pod boots cold on its disk, which no
  guest has mounted yet. The snapshot whose load failed is dropped and
  made again later.
- After the unpark the pod is an ordinary pod: its pause, resume,
  hibernation and restore are ADR 0008's, its own snapshot is its own,
  and a resume removes only that. A pod is not paused before it
  unparked.

### It is seen

- The guest's attach says `CLONE`, the pod's record says from which
  snapshot it came, and the node counts its starts by how they came up
  (booted, cloned, cloned and fell back), the load's and the unpark's
  durations, the snapshots it made and dropped, and their bytes.

## Alternatives considered

- **Only a faster cold boot.** Done apart from this (the console, the
  initramfs, the waits); what it leaves is the boot, which every pod
  repeats unchanged.
- **A warm pool per template** (BACKLOG, ADR 0070): sandboxes booted
  ahead with their containers, claimed when made. Fastest for the
  templates it holds, but every pooled VM holds memory while it waits,
  FeRun's sandboxes and services name any image, and a claimed VM must
  be given its identity. A pool can come later, of clones.
- **A snapshot after the container started**, one per image: it would
  carry the workload's memory, its randomness, its environment and
  credentials, its connections, which no clone may share, and one per
  image and shape.
- **Boot snapshots in the object store**, shared by the nodes: a
  snapshot loads only where Firecracker, CPU model and host kernel
  match, a node makes its own with one boot, and a page cache is faster
  than pages served from the object store.
- **The memory served by diskd** (`OpenMemory`), as for a restore from
  the object store: a guest served so freezes when diskd restarts (ADR
  0008), and a local file needs no server and shares its pages.
- **One snapshot for all sizes**, shrunk by the balloon: the guest sees
  the larger memory. Memory hot-plugged with virtio-mem could let one
  snapshot serve several sizes where Firecracker offers it; not now.

## Consequences

- A new pod skips the kernel's boot and the guest's setup up to its
  disk; what is left is the load, the unpark and the guest's setup from
  its disk on. The gain is measured on a metal node before this is
  accepted.
- The first pod of a shape on a node, and the pods after an update of
  the guest, Firecracker or the host kernel, boot cold until the
  snapshot is made.
- A node keeps a snapshot per shape in use, about the memory a boot
  touches; where `/var/lib/feos` is a tmpfs (ADR 0009) that is memory,
  shared by the clones.
- A page that a clone's guest hands back through free page reporting
  reads as the snapshot's again, not as zeroes, so a clone's own
  snapshots can be larger by up to the boot snapshot's size. The
  chunks of those pages are the same in every clone, and the object
  store keeps them once (ADR 0011).
- The clones of a snapshot share PID 1's address layout and what PID 1
  seeded before it parked, such as its hash maps' keys; processes
  started after the unpark have their own.
- `feos-guest` gets the park and the unpark; the lifecycle protocol
  gets the reasons `PARKED` and `CLONE`, `Unpark` and the instance; the
  network configuration names the MAC; the microVM service makes,
  keeps and loads boot snapshots; the pod service clones where it can
  and boots otherwise.

### Shown before it is accepted

A spike on a metal node, 2026-12-09:
- The node: i7i.metal-24xl, host Linux 6.18.
- The guest: Firecracker 1.17.0, with the guest kernel 7.3.8 and the
  initramfs of FeOS 5f5de806. A shell stood in for PID 1: it parked
  before its disk and took its word on the vsock, as `Unpark` would
  come.
- The comparison: boots and clones, interleaved; the snapshot's memory
  on a tmpfs.

**Firecracker**
- **TAP device at the load.** Firecracker gives the interface the
  clone's TAP device at the load (`network_overrides`). Each clone
  reached its host over its own device, and the stand-in carried
  nothing.
- **VM generation ID.** It always has the VM generation ID device. Each
  clone's kernel logged its reseed ("virtual machine fork"), and 30
  clones read 30 different values from the pool before the host's bytes
  went in.
- **Drive update.** A drive updated after the load and before the vCPUs
  ran (`PATCH /drives`, same path) reached the guest with its new size.
  Without the update, the guest kept the stand-in's size and could not
  mount the pod's ext4.

**The guest's disk and MAC**
- **Buffers.** A guest that holds the stand-in open while parked keeps
  the stand-in's blocks in its page cache. A clone read those blocks in
  place of the pod's disk until it dropped its buffers (`BLKFLSBUF`),
  and the pod's after that. Mounting ext4 drops them too, and a device
  that nobody holds open drops them at its last close.
- **MAC.** A virtio-net guest took another MAC without the control
  queue, and the host's neighbour entry showed it.

**Times** (median; n = 30 at 1 vCPU and 1 GiB, n = 10 at 2 vCPUs and
2 GiB)

| | 1 vCPU, 1 GiB | 2 vCPUs, 2 GiB |
|---|---|---|
| Boot, from Firecracker's start until the guest parked | 186 ms | 172 ms |
| Clone, from Firecracker's start until the guest's vsock connection is there again | 27 ms | 27 ms |
| The guest's work after its word, after a boot | 13 ms | 30 ms |
| The guest's work after its word, in a clone | 26 ms | 53 ms |
| In all, after a boot | 199 ms | 199 ms |
| In all, in a clone | 53 ms | 79 ms |

- The 27 ms of a clone (1 vCPU, 1 GiB): 3 ms until the API answers,
  15 ms the load, 2 ms the drive update, 1 ms the resume, and 6 ms
  until the guest's vsock connection is there again.
- A clone does the same work after its word at about twice the cost:
  each page its guest touches first faults in the private mapping of the
  snapshot's memory.
- `huge_pages: Transparent` at the load changed nothing.

**Snapshot size**
- Firecracker writes all of the memory: 1 GiB in 403 ms, 2 GiB in
  779 ms.
- Punching out the pages of zeroes takes 0.65 s and 1.2 s. What is left
  is 158 MiB and 172 MiB.
- The vmstate is 15 KiB.

**What this means for a pod's start**
- Measured on the same node (median, n = 50), after the console, the
  initramfs and the waits were fixed:
  - A pod's start took 610 ms on the node.
  - Of these, 322 ms passed from Firecracker's start to the guest's
    attach.
  - It took 861 ms to Ready.
- A clone saves about 150 ms of that: a quarter of the node's part and a
  sixth of the time to Ready.
- Not yet measured: the guest's own setup after the unpark (mounting its
  disk, its services), which faults more in a clone than after a boot.
