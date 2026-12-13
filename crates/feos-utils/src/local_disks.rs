// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

//! A node's local disks as places (ADR 0074). Before diskd and feosd
//! start, the node finds its local NVMe disks, formats each that is empty
//! with XFS labelled `feos-<n>`, mounts each at
//! `/var/lib/feos/local/feos-<n>`, and writes the places there are into
//! `/var/lib/feos/places`, one `<name> <directory>` per line, which diskd
//! and feosd read. No place written, or an empty file: the node has one
//! place, `/var/lib/feos` itself.
//!
//! One function, [`prepare`], for every way feosd runs: `diskd prepare`
//! under systemd (`diskd-prepare.service`) and in the feos-node pod's
//! init container on Kubernetes, and feos-host-init at boot.
//!
//! A disk is known by its label, not its name: device names change
//! between boots, the label stays with the disk. A disk is FeOS's when
//! its XFS superblock says `feos-<n>`; it is empty when its first and
//! last MiB read as zeros, or when it is a cloud's instance store, by
//! its model, and both read as noise: what a disk whose key was thrown
//! away reads as, as AWS's instance store does on a new instance. Only
//! an empty disk is formatted, with
//! [`MKFS_XFS`]: the node's one userspace tool, as `mke2fs` is the
//! guest's (ADR 0016). No syscall makes a filesystem, and an XFS writer
//! of our own would be a second implementation of the format. Everything
//! else is syscalls: sysfs to find the disks, open(2) with `O_EXCL` to
//! know that nothing uses them, pread(2) to look at them, mount(2).
//!
//! Every step that fails is logged and the next disk taken: a node
//! without a local place still works. The step runs again at every start
//! and keeps what it did before: a disk mounted at its place stays, a
//! disk of FeOS's is mounted, an empty one formatted first.

use log::{error, info, warn};
use nix::fcntl::{Flock, FlockArg};
use nix::mount::{mount, MsFlags};
use nix::sys::stat::{major, makedev, minor};
use std::collections::{BTreeMap, BTreeSet};
use std::fmt;
use std::fs::{self, DirBuilder, File, OpenOptions};
use std::io::{self, Read, Write};
use std::os::fd::AsRawFd;
use std::os::unix::fs::{DirBuilderExt, FileExt, FileTypeExt, MetadataExt, OpenOptionsExt};
use std::path::{Path, PathBuf};
use std::process::{Command, Stdio};
use std::str::FromStr;

/// The places, in the data root: `<name> <directory>` per line.
pub const PLACES_FILE: &str = "places";
/// Where the local disks are mounted, in the data root: a directory per
/// label.
pub const LOCAL_DIR: &str = "local";
/// Held while the step runs: two runs at once would give two disks one
/// label.
const LOCK_FILE: &str = "places.lock";
/// `mkfs.xfs` of xfsprogs, the node's one userspace tool (ADR 0074), where
/// Debian 13 and Garden Linux have it, and where a distribution without
/// a merged /usr has it.
pub const MKFS_XFS: [&str; 2] = ["/usr/sbin/mkfs.xfs", "/sbin/mkfs.xfs"];
/// What a disk's label is made of: `feos-<n>`.
pub const LABEL_PREFIX: &str = "feos-";
const MIB: usize = 1 << 20;
/// A smaller disk is no place: mkfs.xfs refuses less than 300 MB anyway.
const MIN_SIZE: u64 = 1 << 30;
/// XFS's superblock: its magic at 0, its label of 12 bytes at 108,
/// NUL-padded, and `sb_inprogress`, set until mkfs.xfs finished, at 126.
const XFS_MAGIC: &[u8; 4] = b"XFSB";
const XFS_LABEL: std::ops::Range<usize> = 108..120;
const XFS_INPROGRESS: usize = 126;
/// The models of NVMe namespaces that are network volumes, not local
/// disks, though attached over PCIe: Amazon EBS on Nitro, Google's
/// persistent disks. Their blank volumes, such as one a CSI driver is
/// about to format, are never taken.
const NETWORK_MODELS: &[&str] = &["Amazon Elastic Block Store", "nvme_card-pd"];
/// The models of NVMe namespaces that are a cloud's ephemeral instance
/// store, as sysfs says them, trimmed. Their storage is encrypted with a
/// key of the instance's, and a new instance's disk reads as noise, not
/// zeros: on these, and only these, both ends being noise counts as
/// empty too.
const INSTANCE_STORE_MODELS: &[&str] = &["Amazon EC2 NVMe Instance Storage"];
/// Noise, as [`noise`] tests it, sector by sector: each sector of 512
/// bytes is all zeros, or it has no aligned run of 64 zeros and at least
/// 160 of the 256 byte values. Zeros are allowed for whole sectors as an
/// instance store has them: AWS's reads as zeros in its first 16 KiB and
/// its last 15 KiB, and as noise everywhere else.
///
/// A sector of random bytes fails practically never. A run of 64 bytes
/// is all zeros with a probability of 2^-512, and both MiB have 2^15
/// runs: 10^-150. 512 random bytes have 221.5 distinct values on
/// average, with a standard deviation of 4.5; 159 or fewer, counted
/// exactly (the number of ways 512 bytes take k values is
/// C(256,k) k! S(512,k), S a Stirling number of the second kind), has a
/// probability of 10^-36.4 a sector, 10^-32.8 for the 4096 sectors of
/// both MiB. Structured data fail it: zeros pad every header and table,
/// text uses far fewer values, and so do most sectors of machine code
/// (of x86-64's, 1 to 3 in 100 pass alone), while every sector of a MiB
/// must pass. Compressed data pass, as ciphertext does: noise is what neither
/// can be told from. At least half the sectors of each MiB must be noise,
/// not zeros (the measured disks have 98 in 100), so that a MiB of zeros
/// with a sector of dense data in it is not noise.
const NOISE_SECTOR: usize = 512;
const NOISE_ZERO_RUN: usize = 64;
const NOISE_MIN_DISTINCT: usize = 160;

/// Which disks the step takes.
#[derive(Debug, Clone, PartialEq, Eq, Default)]
pub enum Config {
    /// The local NVMe disks that are empty or FeOS's.
    #[default]
    Auto,
    /// None: the node has one place, the data root. The places file is
    /// written empty.
    Off,
    /// These devices, which still must be empty or FeOS's, whether NVMe or
    /// not.
    Devices(Vec<PathBuf>),
}

impl FromStr for Config {
    type Err = String;

    /// `auto` (or nothing), `off`, or devices, comma-separated, by absolute
    /// paths: `/dev/nvme1n1,/dev/disk/by-id/nvme-...`.
    fn from_str(s: &str) -> Result<Self, String> {
        match s.trim() {
            "" | "auto" => Ok(Config::Auto),
            "off" => Ok(Config::Off),
            list => {
                let devices: Vec<PathBuf> = list
                    .split(',')
                    .map(str::trim)
                    .filter(|device| !device.is_empty())
                    .map(PathBuf::from)
                    .collect();
                if devices.is_empty() || devices.iter().any(|device| !device.is_absolute()) {
                    return Err(format!(
                        "{s:?} is neither auto, off nor a comma-separated list of devices by absolute paths"
                    ));
                }
                Ok(Config::Devices(devices))
            }
        }
    }
}

impl fmt::Display for Config {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Config::Auto => f.write_str("auto"),
            Config::Off => f.write_str("off"),
            Config::Devices(devices) => {
                let devices: Vec<_> = devices.iter().map(|d| d.display().to_string()).collect();
                f.write_str(&devices.join(","))
            }
        }
    }
}

/// A place: a local disk's filesystem, mounted at `dir`.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Place {
    /// The disk's label, `feos-<n>`.
    pub name: String,
    /// `<data root>/local/<name>`.
    pub dir: PathBuf,
}

/// Where the step looks and what it writes: the node's own by default;
/// tests give trees of their own.
#[derive(Debug, Clone)]
pub struct Paths {
    pub sys: PathBuf,
    pub dev: PathBuf,
    pub data_root: PathBuf,
}

impl Default for Paths {
    fn default() -> Self {
        Paths {
            sys: PathBuf::from("/sys"),
            dev: PathBuf::from("/dev"),
            data_root: PathBuf::from(crate::filesystem::DATA_ROOT),
        }
    }
}

impl Paths {
    fn local(&self) -> PathBuf {
        self.data_root.join(LOCAL_DIR)
    }
}

/// Finds the node's local disks, formats the empty ones, mounts them as
/// places and writes the places file, as `config` says; returns the
/// places. It blocks, on mkfs.xfs among others: call it from a thread
/// outside an async runtime (spawn_blocking). Where the reaper runs, as
/// in PID 1, it has mkfs.xfs's exit code.
pub fn prepare(config: &Config) -> Vec<Place> {
    prepare_in(&Paths::default(), config)
}

/// [`prepare`] in the trees `paths` names.
pub fn prepare_in(paths: &Paths, config: &Config) -> Vec<Place> {
    let places = if *config == Config::Off {
        info!("Local disks: off; one place, {}", paths.data_root.display());
        Vec::new()
    } else {
        take_disks(paths, config)
    };
    match write_places(&paths.data_root, &places) {
        Ok(()) => info!(
            "Local disks: {} {}",
            paths.data_root.join(PLACES_FILE).display(),
            if places.is_empty() {
                format!("is empty: one place, {}", paths.data_root.display())
            } else {
                let places: Vec<_> = places
                    .iter()
                    .map(|place| format!("{} at {}", place.name, place.dir.display()))
                    .collect();
                format!("names {}", places.join(", "))
            }
        ),
        Err(e) => error!(
            "Local disks: failed to write {}: {e}",
            paths.data_root.join(PLACES_FILE).display()
        ),
    }
    places
}

/// A block device as sysfs describes it.
#[derive(Debug, Clone, PartialEq, Eq)]
struct Disk {
    /// The kernel's name, e.g. `nvme1n1`.
    name: String,
    dev: u64,
    size: u64,
    read_only: bool,
    holders: Vec<String>,
    partitions: bool,
    /// Its model, as sysfs says it, trimmed, if it says one.
    model: Option<String>,
}

/// What is on a disk, by its first and last MiB.
#[derive(Debug, Clone, PartialEq, Eq)]
enum Content {
    /// XFS labelled `feos-<number>`; `finished` once mkfs.xfs was.
    Feos { number: u32, finished: bool },
    /// Zeros only, at both ends.
    Empty,
    /// Noise at both ends, and no signature in it: empty, if the disk is
    /// an instance store.
    Noise,
    /// Anything else, as the log says it.
    Other(String),
}

/// What the step does with a disk.
#[derive(Debug, Clone, PartialEq, Eq)]
enum Action {
    /// It is mounted at its place already.
    Keep(u32),
    /// It is FeOS's: mount it at its place.
    Mount(u32),
    /// It is empty: format it, then mount it. `noise`: it is an instance
    /// store whose ends are noise.
    Format { noise: bool },
    /// Not ours: why.
    Leave(String),
}

/// What [`decide`] knows of a disk.
#[derive(Debug, Clone, Default)]
struct Facts {
    size: u64,
    read_only: bool,
    holders: Vec<String>,
    partitions: bool,
    /// Its model, if sysfs says one.
    model: Option<String>,
    /// It holds the root or the data root.
    system: bool,
    /// The place mounted from it, if one is.
    mounted_as: Option<u32>,
    /// open(2) with O_EXCL failed with EBUSY: mounted, held by a device
    /// mapper, md or swap, or opened exclusively by another.
    busy: bool,
    /// Its content, read while it was opened exclusively; None when busy.
    content: Option<Content>,
}

fn decide(facts: &Facts) -> Action {
    if let Some(number) = facts.mounted_as {
        return Action::Keep(number);
    }
    let leave = |why: &str| Action::Leave(why.to_string());
    if facts.system {
        return leave("it holds / or the data root");
    }
    if facts.read_only {
        return leave("it is read-only");
    }
    if facts.size < MIN_SIZE {
        return leave("it is smaller than 1 GiB");
    }
    if !facts.holders.is_empty() {
        return Action::Leave(format!("it is held by {}", facts.holders.join(", ")));
    }
    if facts.partitions {
        return leave("it has partitions");
    }
    if facts.busy {
        return leave("it is in use: mounted elsewhere, or held");
    }
    match &facts.content {
        Some(Content::Feos {
            number,
            finished: true,
        }) => Action::Mount(*number),
        Some(Content::Feos {
            number,
            finished: false,
        }) => Action::Leave(format!(
            "it holds XFS labelled {LABEL_PREFIX}{number} whose mkfs.xfs did not finish; \
             wipe it (wipefs -a) to have it formatted again"
        )),
        Some(Content::Empty) => Action::Format { noise: false },
        Some(Content::Noise) if instance_store(facts.model.as_deref()) => {
            Action::Format { noise: true }
        }
        Some(Content::Noise) => Action::Leave(format!(
            "its first and last MiB are noise, but it is not an instance store ({})",
            match &facts.model {
                Some(model) => format!("its model is {model:?}"),
                None => "it has no model".to_string(),
            }
        )),
        Some(Content::Other(what)) => Action::Leave(format!("it holds {what}")),
        None => leave("its content was not read"),
    }
}

/// Whether a disk of `model` is a cloud's instance store.
fn instance_store(model: Option<&str>) -> bool {
    model.is_some_and(|model| INSTANCE_STORE_MODELS.contains(&model.trim()))
}

/// The disks to look at, the places to keep, and what to take: the body
/// of [`prepare`] but the places file.
fn take_disks(paths: &Paths, config: &Config) -> Vec<Place> {
    let local = paths.local();
    if let Err(e) = DirBuilder::new().recursive(true).mode(0o755).create(&local) {
        error!("Local disks: failed to make {}: {e}", local.display());
        return Vec::new();
    }
    // Held to the end, whatever happens.
    let _lock = lock(&paths.data_root.join(LOCK_FILE));

    let mounted = mounted_places(&local);
    let disks = match config {
        Config::Auto => local_nvme_disks(&paths.sys, &paths.dev),
        Config::Devices(devices) => named_disks(paths, devices),
        Config::Off => Vec::new(),
    };
    // In a list of devices, only their places count.
    let mounted: BTreeMap<u32, u64> = match config {
        Config::Devices(_) => mounted
            .into_iter()
            .filter(|(_, dev)| disks.iter().any(|(disk, _)| disk.dev == *dev))
            .collect(),
        _ => mounted,
    };
    let kept = |mounted: &BTreeMap<u32, u64>| -> Vec<Place> {
        mounted.keys().map(|number| place(paths, *number)).collect()
    };

    // A mount in a mount namespace of its own, as a container's without
    // propagation to the host, would stay there, and diskd and feosd
    // would put their pods into an empty directory of the root disk.
    if let Err(why) = mounts_propagate(&local) {
        warn!("Local disks: {why}; no disk is taken, the places mounted already are kept");
        return kept(&mounted);
    }
    let without_node = disks.iter().filter(|(_, node)| node.is_none()).count();
    if without_node > 0 && without_node == disks.len() {
        warn!(
            "Local disks: none of {} has a device node in {}: is the host's /dev mounted here? \
             No disk is taken, the places mounted already are kept",
            names(disks.iter().map(|(disk, _)| disk)),
            paths.dev.display()
        );
        return kept(&mounted);
    }

    let system = system_disks(&paths.sys, &[Path::new("/"), &paths.data_root]);
    let devs_mounted: BTreeMap<u64, u32> = mounted.iter().map(|(n, dev)| (*dev, *n)).collect();
    // The labels in use, on every disk looked at: a new one is none of
    // them.
    let mut labels: BTreeSet<u32> = mounted.keys().copied().collect();
    let mut actions = Vec::new();
    for (disk, node) in &disks {
        let Some(node) = node else {
            info!(
                "Local disks: {} has no device node in {}; left alone",
                disk.name,
                paths.dev.display()
            );
            continue;
        };
        // Never formatted, so never FeOS's: not worth a read.
        if disk.size < MIN_SIZE && !devs_mounted.contains_key(&disk.dev) {
            info!(
                "Local disks: {} left alone: it is smaller than 1 GiB",
                disk.name
            );
            continue;
        }
        let (busy, content, label) = match look_at(node, disk.size) {
            Ok(seen) => seen,
            Err(e) => {
                error!(
                    "Local disks: failed to read {}: {e}; left alone",
                    node.display()
                );
                continue;
            }
        };
        labels.extend(label);
        let facts = Facts {
            size: disk.size,
            read_only: disk.read_only,
            holders: disk.holders.clone(),
            partitions: disk.partitions,
            model: disk.model.clone(),
            system: system.contains(&disk.name),
            mounted_as: devs_mounted.get(&disk.dev).copied(),
            busy,
            content,
        };
        actions.push((disk, node, decide(&facts)));
    }

    one_disk_per_label(
        actions.iter_mut().map(|(_, _, action)| action),
        mounted.keys().copied(),
    );

    let mut taken = BTreeMap::new();
    for (disk, node, action) in actions {
        let number = match action {
            Action::Keep(number) => {
                info!(
                    "Local disks: {} ({}) is mounted at its place already",
                    place_name(number),
                    disk.name
                );
                continue;
            }
            Action::Leave(why) => {
                info!("Local disks: {} left alone: {why}", disk.name);
                continue;
            }
            Action::Mount(number) => number,
            Action::Format { noise } => {
                let number = next_label(&labels);
                labels.insert(number);
                let label = place_name(number);
                let empty = if noise {
                    "is an instance store whose first and last MiB are noise"
                } else {
                    "is empty"
                };
                info!(
                    "Local disks: {} {empty}: formatting it as {label}",
                    disk.name
                );
                if let Err(e) = make_filesystem(node, &label) {
                    error!("Local disks: failed to format {}: {e}", disk.name);
                    continue;
                }
                match look_at(node, disk.size) {
                    Ok((
                        false,
                        Some(Content::Feos {
                            number: made,
                            finished: true,
                        }),
                        _,
                    )) if made == number => {}
                    Ok((busy, content, _)) => {
                        error!(
                            "Local disks: {} does not read as {label} after mkfs.xfs \
                             (busy {busy}, {content:?}); left alone",
                            disk.name
                        );
                        continue;
                    }
                    Err(e) => {
                        error!(
                            "Local disks: failed to read {} after mkfs.xfs: {e}",
                            disk.name
                        );
                        continue;
                    }
                }
                number
            }
        };
        let place = place(paths, number);
        match mount_place(node, &place.dir, disk.dev) {
            Ok(()) => {
                info!(
                    "Local disks: mounted {} ({}) at {}",
                    place.name,
                    disk.name,
                    place.dir.display()
                );
                taken.insert(number, place);
            }
            Err(e) => error!("Local disks: failed to mount {}: {e}", disk.name),
        }
    }
    let mut places = kept(&mounted);
    places.extend(taken.into_values());
    places.sort_by_key(|place| label_number(&place.name));
    places
}

/// One disk per label: of the disks to mount, a second with a label
/// taken, or with the label of a place `mounted` from another disk, is
/// left alone.
fn one_disk_per_label<'a>(
    actions: impl Iterator<Item = &'a mut Action>,
    mounted: impl Iterator<Item = u32>,
) {
    let mut claimed: BTreeSet<u32> = mounted.collect();
    for action in actions {
        if let Action::Mount(number) = *action
            && !claimed.insert(number)
        {
            *action = Action::Leave(format!(
                "its label {LABEL_PREFIX}{number} is another disk's too"
            ));
        }
    }
}

fn place_name(number: u32) -> String {
    format!("{LABEL_PREFIX}{number}")
}

fn place(paths: &Paths, number: u32) -> Place {
    let name = place_name(number);
    Place {
        dir: paths.local().join(&name),
        name,
    }
}

fn names<'a>(disks: impl Iterator<Item = &'a Disk>) -> String {
    disks
        .map(|disk| disk.name.as_str())
        .collect::<Vec<_>>()
        .join(", ")
}

/// The step's lock, blocking while another run holds it. Without it, the
/// step runs all the same.
fn lock(path: &Path) -> Option<Flock<File>> {
    let file = OpenOptions::new()
        .read(true)
        .write(true)
        .create(true)
        .truncate(false)
        .mode(0o644)
        .open(path)
        .map_err(|e| warn!("Local disks: failed to open {}: {e}", path.display()))
        .ok()?;
    Flock::lock(file, FlockArg::LockExclusive)
        .map_err(|(_, e)| warn!("Local disks: failed to lock {}: {e}", path.display()))
        .ok()
}

/// The number of a label `feos-<n>`, n in decimal without leading zeros.
fn label_number(label: &str) -> Option<u32> {
    let digits = label.strip_prefix(LABEL_PREFIX)?;
    let canonical = !digits.is_empty()
        && digits.bytes().all(|b| b.is_ascii_digit())
        && (digits == "0" || !digits.starts_with('0'));
    if !canonical {
        return None;
    }
    // At most 12 bytes in all, XFS's limit.
    digits
        .parse()
        .ok()
        .filter(|_| label.len() <= XFS_LABEL.len())
}

/// The smallest label number not in use.
fn next_label(used: &BTreeSet<u32>) -> u32 {
    (0..).find(|n| !used.contains(n)).unwrap_or(u32::MAX)
}

/// The label of an XFS superblock at the start of `head`, if it is one:
/// its magic, and a block size XFS has, a power of two from 512 bytes to
/// 64 KiB.
fn xfs_label(head: &[u8]) -> Option<String> {
    if head.get(..4)? != XFS_MAGIC {
        return None;
    }
    let block_size = u32::from_be_bytes(head.get(4..8)?.try_into().ok()?);
    if !block_size.is_power_of_two() || !(512..=65536).contains(&block_size) {
        return None;
    }
    let raw = head.get(XFS_LABEL)?;
    let end = raw.iter().position(|b| *b == 0).unwrap_or(raw.len());
    Some(String::from_utf8_lossy(&raw[..end]).into_owned())
}

/// A FeOS superblock's label number and whether mkfs.xfs finished it.
fn feos_superblock(head: &[u8]) -> Option<(u32, bool)> {
    let number = label_number(&xfs_label(head)?)?;
    let finished = *head.get(XFS_INPROGRESS)? == 0;
    Some((number, finished))
}

/// What a disk of `size` bytes holds, by its first and last MiB.
fn classify(head: &[u8], tail: &[u8], size: u64) -> Content {
    if let Some((number, finished)) = feos_superblock(head) {
        return Content::Feos { number, finished };
    }
    if head.iter().chain(tail).all(|b| *b == 0) {
        return Content::Empty;
    }
    if let Some(what) = signature(head, tail, size) {
        return Content::Other(what);
    }
    if noise(head) && noise(tail) {
        return Content::Noise;
    }
    Content::Other(describe(head, tail, size))
}

/// Whether `bytes` are noise, sector by sector, with sectors of zeros
/// among them, and at least half of them noise: see [`NOISE_SECTOR`].
fn noise(bytes: &[u8]) -> bool {
    let mut sectors = 0;
    let mut noisy = 0;
    for sector in bytes.chunks(NOISE_SECTOR) {
        sectors += 1;
        if sector.len() != NOISE_SECTOR {
            return false;
        }
        if sector.iter().all(|b| *b == 0) {
            continue;
        }
        let mut seen = [false; 256];
        for byte in sector {
            seen[usize::from(*byte)] = true;
        }
        let dense = !sector
            .as_chunks::<NOISE_ZERO_RUN>()
            .0
            .iter()
            .any(|run| run.iter().all(|b| *b == 0))
            && seen.iter().filter(|seen| **seen).count() >= NOISE_MIN_DISTINCT;
        if !dense {
            return false;
        }
        noisy += 1;
    }
    sectors > 0 && 2 * noisy >= sectors
}

/// md's superblock magic, little-endian in 1.x and on the hosts FeOS
/// runs on in 0.90.
const MD_MAGIC: u32 = 0xa92b_4efc;
/// bcache's superblock magic, 24 bytes into its superblock at 4 KiB.
const BCACHE_MAGIC: [u8; 16] = [
    0xc6, 0x85, 0x73, 0xf6, 0x4e, 0x1a, 0x45, 0xca, 0x82, 0x65, 0xf5, 0x7f, 0x48, 0xba, 0x6d, 0x81,
];
/// A ZFS uberblock's magic, in the byte order of the host that wrote it.
const ZFS_UBERBLOCK_MAGIC: u64 = 0x00ba_b10c;
const ZFS_LABEL: u64 = 256 << 10;

/// The signature of what is common on a disk, for the log, if one is in
/// its first or last MiB; `tail` begins at `size - tail.len()`. Each is
/// of 6 bytes at least, or checked further, so that random bytes match
/// one practically never: the noise of an instance store is not taken
/// for one.
fn signature(head: &[u8], tail: &[u8], size: u64) -> Option<String> {
    let tail_start = size.saturating_sub(tail.len() as u64);
    // At an offset of the disk: in the head or the tail.
    let bytes = |offset: u64, len: usize| -> Option<&[u8]> {
        let in_head = usize::try_from(offset)
            .ok()
            .and_then(|at| head.get(at..at + len));
        in_head.or_else(|| {
            let at = usize::try_from(offset.checked_sub(tail_start)?).ok()?;
            tail.get(at..at + len)
        })
    };
    let at = |offset: u64, magic: &[u8]| bytes(offset, magic.len()) == Some(magic);
    let le32 =
        |offset: u64| bytes(offset, 4).and_then(|b| b.try_into().ok().map(u32::from_le_bytes));

    if let Some(label) = xfs_label(head) {
        return Some(format!("an XFS filesystem labelled {label:?}"));
    }
    if at(0, b"LUKS\xba\xbe") {
        return Some("a LUKS header".to_string());
    }
    if at(512, b"EFI PART") || at(4096, b"EFI PART") {
        return Some("a GPT partition table".to_string());
    }
    // LVM's label is in one of the first four sectors.
    if (0..4).any(|sector| at(sector * 512, b"LABELONE")) {
        return Some("an LVM physical volume".to_string());
    }
    // ext's magic with a revision it has, 0 or 1.
    if at(1080, &[0x53, 0xef]) && le32(1100).is_some_and(|rev| rev <= 1) {
        return Some("an ext2, ext3 or ext4 filesystem".to_string());
    }
    if at(65600, b"_BHRfS_M") {
        return Some("a btrfs filesystem".to_string());
    }
    if at(4086, b"SWAPSPACE2") || at(4086, b"SWAP-SPACE") {
        return Some("swap".to_string());
    }
    if at(0, b"bluestore block device") {
        return Some("a Ceph BlueStore label".to_string());
    }
    if at(4096 + 24, &BCACHE_MAGIC) {
        return Some("a bcache superblock".to_string());
    }
    // md's superblock, its magic and its major version: 1.1 at the
    // start, 1.2 at 4 KiB, 1.0 at 8 to 12 KiB before the end, 0.90 at
    // 64 KiB before the end, the size rounded down to 64 KiB.
    let sectors = size / 512;
    let md = [
        (Some(0), 1, "1.1"),
        (Some(4096), 1, "1.2"),
        (sectors.checked_sub(16).map(|s| (s & !7) * 512), 1, "1.0"),
        ((size & !0xffff).checked_sub(0x10000), 0, "0.90"),
    ];
    for (offset, major, version) in md {
        if let Some(offset) = offset
            && le32(offset) == Some(MD_MAGIC)
            && le32(offset + 4) == Some(major)
        {
            return Some(format!("an md RAID superblock, version {version}"));
        }
    }
    // ZFS's four labels of 256 KiB, two at the start and two at the end
    // of the size rounded down to 256 KiB, each with its ring of
    // uberblocks in its second half, one per KiB or more.
    let aligned = size & !(ZFS_LABEL - 1);
    let labels = [
        Some(0),
        Some(ZFS_LABEL),
        aligned.checked_sub(2 * ZFS_LABEL),
        aligned.checked_sub(ZFS_LABEL),
    ];
    let uberblock = |offset: u64| {
        bytes(offset, 8).is_some_and(|b| {
            b == ZFS_UBERBLOCK_MAGIC.to_le_bytes() || b == ZFS_UBERBLOCK_MAGIC.to_be_bytes()
        })
    };
    if labels.into_iter().flatten().any(|label| {
        (ZFS_LABEL / 2..ZFS_LABEL)
            .step_by(1024)
            .any(|slot| uberblock(label + slot))
    }) {
        return Some("a ZFS label".to_string());
    }
    // The boot signature, with a partition table's four entries each
    // active or not, 0x80 or 0.
    if at(510, &[0x55, 0xaa])
        && (0..4).all(|entry| matches!(head.get(446 + entry * 16), Some(0x00 | 0x80)))
    {
        return Some("an MBR partition table or a boot sector".to_string());
    }
    None
}

/// What a disk that is neither empty nor FeOS's holds, for the log: the
/// signature of what is common on a disk, else where its first byte
/// that is not zero is.
fn describe(head: &[u8], tail: &[u8], size: u64) -> String {
    if let Some(what) = signature(head, tail, size) {
        return what;
    }
    if let Some(offset) = head.iter().position(|b| *b != 0) {
        return format!("bytes that are not zero, the first at {offset}");
    }
    match tail.iter().position(|b| *b != 0) {
        Some(offset) => format!(
            "bytes that are not zero in its last MiB, the first at {}",
            size.saturating_sub(tail.len() as u64) + offset as u64
        ),
        None => "nothing but zeros".to_string(),
    }
}

/// Opens the disk exclusively and reads both its ends: whether it is
/// busy, its content (None when busy) and its FeOS label, if it has one,
/// read even when busy.
fn look_at(node: &Path, size: u64) -> io::Result<(bool, Option<Content>, Option<u32>)> {
    // O_EXCL on a block device fails with EBUSY while it is mounted,
    // anywhere, or held: the kernel's word, in every mount namespace.
    match OpenOptions::new()
        .read(true)
        .custom_flags(libc::O_EXCL)
        .open(node)
    {
        Ok(file) => {
            let (head, tail) = read_ends(&file, size)?;
            let content = classify(&head, &tail, size);
            let label = match content {
                Content::Feos { number, .. } => Some(number),
                _ => None,
            };
            Ok((false, Some(content), label))
        }
        Err(e) if e.raw_os_error() == Some(libc::EBUSY) => {
            let file = File::open(node)?;
            let mut head = vec![0; 4096];
            file.read_exact_at(&mut head, 0)?;
            Ok((true, None, feos_superblock(&head).map(|(n, _)| n)))
        }
        Err(e) => Err(e),
    }
}

fn read_ends(file: &File, size: u64) -> io::Result<(Vec<u8>, Vec<u8>)> {
    let mut head = vec![0; MIB];
    let mut tail = vec![0; MIB];
    if size < 2 * MIB as u64 {
        return Err(io::Error::other("smaller than 2 MiB"));
    }
    file.read_exact_at(&mut head, 0)?;
    file.read_exact_at(&mut tail, size - MIB as u64)?;
    Ok((head, tail))
}

/// Makes XFS on `node`, labelled `label`, with [`MKFS_XFS`]: the node's
/// one userspace tool (ADR 0074), with fixed arguments. Without `-f`:
/// mkfs.xfs refuses a disk where it finds a filesystem or a partition
/// table, a second guard after the step's own. `-K`: no discard of the
/// whole disk first, which on a disk of terabytes can take minutes, and
/// gains nothing on a disk that is empty: XFS reads no block it did not
/// write.
fn make_filesystem(node: &Path, label: &str) -> Result<(), String> {
    let mkfs = MKFS_XFS
        .iter()
        .find(|path| Path::new(path).exists())
        .ok_or_else(|| format!("no mkfs.xfs ({}): install xfsprogs", MKFS_XFS.join(", ")))?;
    let mut child = Command::new(mkfs)
        .args(["-q", "-K", "-L", label])
        .arg(node)
        .stdin(Stdio::null())
        .stdout(Stdio::null())
        .stderr(Stdio::piped())
        .spawn()
        .map_err(|e| format!("start {mkfs}: {e}"))?;
    let pid = child.id() as i32;
    let mut output = String::new();
    if let Some(mut stderr) = child.stderr.take() {
        let _ = stderr.read_to_string(&mut output);
    }
    // Where a reaper owns waitpid, as in PID 1, it has the exit code.
    let code = if crate::reaper::is_running() {
        crate::reaper::wait_for_exit_blocking(pid)
    } else {
        child
            .wait()
            .map_err(|e| format!("wait for {mkfs}: {e}"))?
            .code()
            .unwrap_or(-1)
    };
    if code != 0 {
        return Err(format!(
            "{mkfs} exited with {code}: {}",
            output.trim().replace('\n', "; ")
        ));
    }
    Ok(())
}

/// Mounts the XFS on `node` at `dir`, without access times, and checks
/// that `dir` is its root then.
fn mount_place(node: &Path, dir: &Path, dev: u64) -> Result<(), String> {
    DirBuilder::new()
        .recursive(true)
        .mode(0o755)
        .create(dir)
        .map_err(|e| format!("make {}: {e}", dir.display()))?;
    mount(
        Some(node),
        dir,
        Some("xfs"),
        MsFlags::MS_NOATIME,
        None::<&str>,
    )
    .map_err(|e| format!("mount {} at {}: {e}", node.display(), dir.display()))?;
    match fs::metadata(dir) {
        Ok(meta) if meta.dev() == dev => Ok(()),
        Ok(_) => Err(format!(
            "{} is no mount of {} after the mount",
            dir.display(),
            node.display()
        )),
        Err(e) => Err(format!("{}: {e}", dir.display())),
    }
}

/// The places mounted already, by label number, with their filesystems'
/// devices: each directory `feos-<n>` of `local` that is a mount point of
/// XFS labelled as the directory is named. This needs neither the
/// disks' device nodes nor a mount that propagates.
fn mounted_places(local: &Path) -> BTreeMap<u32, u64> {
    let mut places = BTreeMap::new();
    let Ok(local_meta) = fs::metadata(local) else {
        return places;
    };
    let Ok(entries) = fs::read_dir(local) else {
        return places;
    };
    for entry in entries.flatten() {
        let name = entry.file_name().to_string_lossy().into_owned();
        let Some(number) = label_number(&name) else {
            continue;
        };
        let dir = entry.path();
        let Ok(meta) = fs::symlink_metadata(&dir) else {
            continue;
        };
        if !meta.is_dir() || meta.dev() == local_meta.dev() {
            // A directory of the data root's own filesystem: nothing is
            // mounted there.
            continue;
        }
        match mounted_label(&dir) {
            Ok(label) if label == name => {
                places.insert(number, meta.dev());
            }
            Ok(label) => warn!(
                "Local disks: {} is a mount of a filesystem labelled {label:?}, not {name}; \
                 it is no place",
                dir.display()
            ),
            Err(e) => warn!("Local disks: {}: {e}; it is no place", dir.display()),
        }
    }
    places
}

// FS_IOC_GETFSLABEL, _IOR(0x94, 49, char[FSLABEL_MAX]): a mounted
// filesystem's label, which XFS answers since Linux 4.18.
nix::ioctl_read!(fs_ioc_getfslabel, 0x94, 49, [u8; 256]);

/// The label of the XFS filesystem mounted at `dir`.
fn mounted_label(dir: &Path) -> Result<String, String> {
    let fs = nix::sys::statfs::statfs(dir).map_err(|e| format!("statfs: {e}"))?;
    // XFS_SUPER_MAGIC, which nix leaves out on musl.
    if fs.filesystem_type().0 as u64 != u64::from(u32::from_be_bytes(*XFS_MAGIC)) {
        return Err("not XFS".to_string());
    }
    let file = File::open(dir).map_err(|e| format!("open: {e}"))?;
    let mut label = [0u8; 256];
    // SAFETY: the kernel writes at most FSLABEL_MAX (256) bytes into the
    // buffer, which is that large and lives across the call.
    unsafe { fs_ioc_getfslabel(file.as_raw_fd(), &mut label) }
        .map_err(|e| format!("FS_IOC_GETFSLABEL: {e}"))?;
    let end = label.iter().position(|b| *b == 0).unwrap_or(label.len());
    Ok(String::from_utf8_lossy(&label[..end]).into_owned())
}

/// Whether a mount at `local` reaches diskd and feosd: it does in the
/// mount namespace of PID 1 (systemd's, feos-host-init's), where they
/// run, and elsewhere, as in a container, only when the mount that holds
/// `local` is shared, as Kubernetes' Bidirectional propagation makes it.
fn mounts_propagate(local: &Path) -> Result<(), String> {
    if same_mount_namespace_as_init() {
        return Ok(());
    }
    let real = fs::canonicalize(local).map_err(|e| format!("{}: {e}", local.display()))?;
    let mountinfo = fs::read_to_string("/proc/self/mountinfo")
        .map_err(|e| format!("/proc/self/mountinfo: {e}"))?;
    match containing_mount(&mountinfo, &real) {
        Some(mount) if mount.shared => Ok(()),
        Some(mount) => Err(format!(
            "{} is in the mount at {}, which is not shared with the host: a mount there \
             would stay in this mount namespace, unseen by diskd and feosd (a pod's \
             init container mounts /var/lib/feos with mountPropagation: Bidirectional)",
            local.display(),
            mount.mount_point.display()
        )),
        None => Err(format!(
            "no mount holds {} in /proc/self/mountinfo",
            real.display()
        )),
    }
}

fn same_mount_namespace_as_init() -> bool {
    match (
        fs::metadata("/proc/self/ns/mnt"),
        fs::metadata("/proc/1/ns/mnt"),
    ) {
        (Ok(own), Ok(init)) => own.dev() == init.dev() && own.ino() == init.ino(),
        _ => false,
    }
}

/// A line of /proc/self/mountinfo, what the step needs of it.
#[derive(Debug, Clone, PartialEq, Eq)]
struct MountEntry {
    mount_point: PathBuf,
    /// Its optional fields say `shared:<peer group>`.
    shared: bool,
}

/// The mount that holds `path`, which is canonical: the one with the
/// longest mount point above it, the last of those when mounts are
/// stacked.
fn containing_mount(mountinfo: &str, path: &Path) -> Option<MountEntry> {
    let mut best: Option<MountEntry> = None;
    for line in mountinfo.lines() {
        let fields: Vec<&str> = line.split(' ').collect();
        let Some(mount_point) = fields.get(4).map(|field| unescape(field)) else {
            continue;
        };
        let mount_point = PathBuf::from(mount_point);
        if !path.starts_with(&mount_point) {
            continue;
        }
        let optional = fields.iter().skip(6).take_while(|field| **field != "-");
        let shared = optional.clone().any(|field| field.starts_with("shared:"));
        let deeper = best.as_ref().is_none_or(|best| {
            mount_point.components().count() >= best.mount_point.components().count()
        });
        if deeper {
            best = Some(MountEntry {
                mount_point,
                shared,
            });
        }
    }
    best
}

/// A mountinfo field with its octal escapes (`\040` for a space) undone.
fn unescape(field: &str) -> String {
    let bytes = field.as_bytes();
    let mut out = Vec::with_capacity(bytes.len());
    let mut i = 0;
    while i < bytes.len() {
        if bytes[i] == b'\\'
            && let Some(octal) = bytes.get(i + 1..i + 4)
            && let Ok(value) = u8::from_str_radix(&String::from_utf8_lossy(octal), 8)
        {
            out.push(value);
            i += 4;
            continue;
        }
        out.push(bytes[i]);
        i += 1;
    }
    String::from_utf8_lossy(&out).into_owned()
}

/// The disk sysfs describes at `dir`, a whole disk's directory.
fn read_disk(dir: &Path) -> Result<Disk, String> {
    let name = dir
        .file_name()
        .map(|name| name.to_string_lossy().into_owned())
        .ok_or_else(|| format!("{}: no name", dir.display()))?;
    let read = |file: &str| {
        fs::read_to_string(dir.join(file))
            .map(|s| s.trim().to_string())
            .map_err(|e| format!("{}: {e}", dir.join(file).display()))
    };
    let dev = parse_dev(&read("dev")?).ok_or_else(|| format!("{name}: no device number"))?;
    let size = read("size")?
        .parse::<u64>()
        .map_err(|e| format!("{name}: size: {e}"))?
        .saturating_mul(512);
    let read_only = read("ro").is_ok_and(|ro| ro == "1");
    let mut holders: Vec<String> = fs::read_dir(dir.join("holders"))
        .map(|entries| {
            entries
                .flatten()
                .map(|e| e.file_name().to_string_lossy().into_owned())
                .collect()
        })
        .unwrap_or_default();
    holders.sort();
    let partitions = fs::read_dir(dir).is_ok_and(|entries| {
        entries
            .flatten()
            .any(|entry| entry.path().join("partition").is_file())
    });
    // The controller's, or with native multipath the subsystem's.
    let model = read("device/model").ok().filter(|model| !model.is_empty());
    Ok(Disk {
        name,
        dev,
        size,
        read_only,
        holders,
        partitions,
        model,
    })
}

/// `major:minor` as a device number.
fn parse_dev(text: &str) -> Option<u64> {
    let (major, minor) = text.trim().split_once(':')?;
    Some(makedev(major.parse().ok()?, minor.parse().ok()?))
}

/// The name of an NVMe namespace's block device, `nvme<c>n<n>`, as its
/// numbers; a multipath namespace's paths, `nvme<s>c<c>n<n>`, are not.
fn nvme_namespace(name: &str) -> Option<(u32, u32)> {
    let (controller, namespace) = name.strip_prefix("nvme")?.split_once('n')?;
    let number = |s: &str| {
        (!s.is_empty() && s.bytes().all(|b| b.is_ascii_digit()))
            .then(|| s.parse().ok())
            .flatten()
    };
    Some((number(controller)?, number(namespace)?))
}

/// Why the NVMe namespace at `dir` is not a local disk, if it is not:
/// removable, hidden, attached over a fabric, or a network volume.
fn not_local(dir: &Path) -> Option<String> {
    let read = |path: PathBuf| fs::read_to_string(path).map(|s| s.trim().to_string());
    if read(dir.join("removable")).is_ok_and(|v| v == "1") {
        return Some("it is removable".to_string());
    }
    if read(dir.join("hidden")).is_ok_and(|v| v == "1") {
        return Some("it is hidden, a path of a multipath namespace".to_string());
    }
    // The controller's, or with native multipath the subsystem's, whose
    // controllers say how they are attached.
    let device = dir.join("device");
    let transports: Vec<String> = match read(device.join("transport")) {
        Ok(transport) => vec![transport],
        Err(_) => fs::read_dir(&device)
            .map(|entries| {
                entries
                    .flatten()
                    .filter(|entry| entry.file_name().to_string_lossy().starts_with("nvme"))
                    .filter_map(|entry| read(entry.path().join("transport")).ok())
                    .collect()
            })
            .unwrap_or_default(),
    };
    if transports.is_empty() {
        return Some("sysfs does not say how it is attached".to_string());
    }
    if let Some(transport) = transports.iter().find(|t| *t != "pcie") {
        return Some(format!("it is attached over {transport}, not local"));
    }
    if let Ok(model) = read(device.join("model"))
        && NETWORK_MODELS.contains(&model.as_str())
    {
        return Some(format!("it is a network volume ({model}), not local"));
    }
    None
}

/// The local NVMe namespaces in `sys`, in the order of their numbers,
/// each with its device node in `dev` if it has one there.
fn local_nvme_disks(sys: &Path, dev: &Path) -> Vec<(Disk, Option<PathBuf>)> {
    let block = sys.join("block");
    let mut names: Vec<(u32, u32, String)> = fs::read_dir(&block)
        .map(|entries| {
            entries
                .flatten()
                .filter_map(|entry| {
                    let name = entry.file_name().to_string_lossy().into_owned();
                    let (controller, namespace) = nvme_namespace(&name)?;
                    Some((controller, namespace, name))
                })
                .collect()
        })
        .unwrap_or_default();
    names.sort();
    let mut disks = Vec::new();
    for (_, _, name) in names {
        let dir = block.join(&name);
        if let Some(why) = not_local(&dir) {
            info!("Local disks: {name} left alone: {why}");
            continue;
        }
        match read_disk(&dir) {
            Ok(disk) => {
                let node = device_node(dev, &disk.name, disk.dev);
                disks.push((disk, node));
            }
            Err(e) => warn!("Local disks: {name} left alone: {e}"),
        }
    }
    disks
}

/// `<dev>/<name>`, if it is the block device `dev_number`.
fn device_node(dev: &Path, name: &str, dev_number: u64) -> Option<PathBuf> {
    let path = dev.join(name);
    let meta = fs::metadata(&path).ok()?;
    (meta.file_type().is_block_device() && meta.rdev() == dev_number).then_some(path)
}

/// The devices of a list, each a whole disk; the rest is logged.
fn named_disks(paths: &Paths, devices: &[PathBuf]) -> Vec<(Disk, Option<PathBuf>)> {
    let mut disks: Vec<(Disk, Option<PathBuf>)> = Vec::new();
    for device in devices {
        match named_disk(&paths.sys, device) {
            Ok((disk, node)) => {
                if disks.iter().all(|(seen, _)| seen.dev != disk.dev) {
                    disks.push((disk, Some(node)));
                }
            }
            Err(e) => warn!("Local disks: {} left alone: {e}", device.display()),
        }
    }
    disks
}

fn named_disk(sys: &Path, device: &Path) -> Result<(Disk, PathBuf), String> {
    let node = fs::canonicalize(device).map_err(|e| e.to_string())?;
    let meta = fs::metadata(&node).map_err(|e| e.to_string())?;
    if !meta.file_type().is_block_device() {
        return Err("it is no block device".to_string());
    }
    let dir = sys_dir(sys, meta.rdev()).ok_or("sysfs does not know it")?;
    if dir.join("partition").is_file() {
        return Err("it is a partition: name a whole disk".to_string());
    }
    Ok((read_disk(&dir)?, node))
}

/// sysfs's directory of the block device `dev`.
fn sys_dir(sys: &Path, dev: u64) -> Option<PathBuf> {
    fs::canonicalize(
        sys.join("dev/block")
            .join(format!("{}:{}", major(dev), minor(dev))),
    )
    .ok()
}

/// The disks that hold the filesystems of `paths`: a partition's disk,
/// and the disks below a device mapper's or md's device. A filesystem
/// without a block device, as an overlay or a tmpfs, has none.
fn system_disks(sys: &Path, paths: &[&Path]) -> BTreeSet<String> {
    let devs: Vec<u64> = paths
        .iter()
        .filter_map(|path| fs::metadata(path).ok())
        .map(|meta| meta.dev())
        .collect();
    disks_of(sys, &devs)
}

fn disks_of(sys: &Path, devs: &[u64]) -> BTreeSet<String> {
    let mut disks = BTreeSet::new();
    let mut todo: Vec<PathBuf> = devs.iter().filter_map(|dev| sys_dir(sys, *dev)).collect();
    // A stack of device mappers is not deep; the bound keeps a loop out.
    for _ in 0..64 {
        let Some(dir) = todo.pop() else {
            break;
        };
        let dir = if dir.join("partition").is_file() {
            match dir.parent() {
                Some(parent) => parent.to_path_buf(),
                None => continue,
            }
        } else {
            dir
        };
        let slaves: Vec<PathBuf> = fs::read_dir(dir.join("slaves"))
            .map(|entries| {
                entries
                    .flatten()
                    .filter_map(|e| fs::canonicalize(e.path()).ok())
                    .collect()
            })
            .unwrap_or_default();
        if let Some(name) = dir.file_name() {
            disks.insert(name.to_string_lossy().into_owned());
        }
        todo.extend(slaves);
    }
    disks
}

/// Writes the places file in `data_root` whole or not at all: a
/// temporary file, synced, renamed over it.
pub fn write_places(data_root: &Path, places: &[Place]) -> io::Result<()> {
    DirBuilder::new()
        .recursive(true)
        .mode(0o755)
        .create(data_root)?;
    let path = data_root.join(PLACES_FILE);
    let temporary = data_root.join(format!("{PLACES_FILE}.new"));
    let mut file = OpenOptions::new()
        .write(true)
        .create(true)
        .truncate(true)
        .mode(0o644)
        .open(&temporary)?;
    let mut text = String::new();
    for place in places {
        text.push_str(&format!("{} {}\n", place.name, place.dir.display()));
    }
    file.write_all(text.as_bytes())?;
    file.sync_all()?;
    fs::rename(&temporary, &path)?;
    File::open(data_root)?.sync_all()
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::os::unix::fs::symlink;

    #[test]
    fn the_config_is_auto_off_or_devices() {
        assert_eq!("auto".parse(), Ok(Config::Auto));
        assert_eq!("".parse(), Ok(Config::Auto));
        assert_eq!(Config::default(), Config::Auto);
        assert_eq!(" off ".parse(), Ok(Config::Off));
        assert_eq!(
            "/dev/nvme1n1, /dev/disk/by-id/x".parse(),
            Ok(Config::Devices(vec![
                PathBuf::from("/dev/nvme1n1"),
                PathBuf::from("/dev/disk/by-id/x")
            ]))
        );
        assert!("nvme1n1".parse::<Config>().is_err());
        assert!("autoo".parse::<Config>().is_err());
        assert!(",".parse::<Config>().is_err());
        assert_eq!(
            Config::Devices(vec!["/dev/a".into(), "/dev/b".into()]).to_string(),
            "/dev/a,/dev/b"
        );
        for config in ["auto", "off", "/dev/a,/dev/b"] {
            assert_eq!(config.parse::<Config>().unwrap().to_string(), config);
        }
    }

    #[test]
    fn labels_are_feos_and_a_number() {
        assert_eq!(label_number("feos-0"), Some(0));
        assert_eq!(label_number("feos-12"), Some(12));
        assert_eq!(label_number("feos-1234567"), Some(1_234_567));
        // Too long for XFS's 12 bytes.
        assert_eq!(label_number("feos-12345678"), None);
        assert_eq!(label_number("feos-01"), None);
        assert_eq!(label_number("feos-"), None);
        assert_eq!(label_number("feos-1a"), None);
        assert_eq!(label_number("feos-nvme0"), None);
        assert_eq!(label_number("FEOS-1"), None);
        assert_eq!(label_number("data"), None);
    }

    #[test]
    fn a_new_label_takes_the_smallest_number_free() {
        assert_eq!(next_label(&BTreeSet::new()), 0);
        assert_eq!(next_label(&BTreeSet::from([0, 1, 3])), 2);
        assert_eq!(next_label(&BTreeSet::from([1, 2])), 0);
        assert_eq!(next_label(&BTreeSet::from([0, 1, 2])), 3);
    }

    /// An XFS superblock as mkfs.xfs writes it, as far as the step reads.
    fn xfs(label: &str, finished: bool) -> Vec<u8> {
        let mut head = vec![0u8; MIB];
        head[..4].copy_from_slice(XFS_MAGIC);
        head[4..8].copy_from_slice(&4096u32.to_be_bytes());
        head[XFS_LABEL.start..XFS_LABEL.start + label.len()].copy_from_slice(label.as_bytes());
        head[XFS_INPROGRESS] = u8::from(!finished);
        head
    }

    #[test]
    fn a_feos_disk_is_xfs_labelled_feos_n() {
        let zeros = vec![0u8; MIB];
        let size = 4 << 30;
        assert_eq!(
            classify(&xfs("feos-3", true), &zeros, size),
            Content::Feos {
                number: 3,
                finished: true
            }
        );
        // The label fills all 12 bytes, without a NUL.
        assert_eq!(
            classify(&xfs("feos-1234567", true), &zeros, size),
            Content::Feos {
                number: 1_234_567,
                finished: true
            }
        );
        assert_eq!(
            classify(&xfs("feos-0", false), &zeros, size),
            Content::Feos {
                number: 0,
                finished: false
            }
        );
        // What the EKS nodes' user data formats is theirs, not FeOS's.
        assert_eq!(
            classify(&xfs("feos-nvme0", true), &zeros, size),
            Content::Other("an XFS filesystem labelled \"feos-nvme0\"".to_string())
        );
        assert_eq!(
            classify(&xfs("", true), &zeros, size),
            Content::Other("an XFS filesystem labelled \"\"".to_string())
        );
    }

    #[test]
    fn a_disk_is_empty_only_with_zeros_at_both_ends() {
        let zeros = vec![0u8; MIB];
        let size = 4u64 << 30;
        assert_eq!(classify(&zeros, &zeros, size), Content::Empty);

        let mut head = zeros.clone();
        head[700_000] = 1;
        assert_eq!(
            classify(&head, &zeros, size),
            Content::Other("bytes that are not zero, the first at 700000".to_string())
        );
        let mut tail = zeros.clone();
        tail[MIB - 1] = 0x80;
        assert_eq!(
            classify(&zeros, &tail, size),
            Content::Other(format!(
                "bytes that are not zero in its last MiB, the first at {}",
                size - 1
            ))
        );
    }

    #[test]
    fn what_is_not_ours_is_named_in_the_log() {
        let zeros = vec![0u8; MIB];
        let size = 4 << 30;
        let with = |offset: usize, magic: &[u8]| {
            let mut head = zeros.clone();
            head[offset..offset + magic.len()].copy_from_slice(magic);
            describe(&head, &zeros, size)
        };
        assert_eq!(with(512, b"EFI PART"), "a GPT partition table");
        assert_eq!(with(0, b"LUKS\xba\xbe"), "a LUKS header");
        assert_eq!(with(512, b"LABELONE"), "an LVM physical volume");
        assert_eq!(
            with(1080, &[0x53, 0xef]),
            "an ext2, ext3 or ext4 filesystem"
        );
        assert_eq!(with(65600, b"_BHRfS_M"), "a btrfs filesystem");
        assert_eq!(with(4086, b"SWAPSPACE2"), "swap");
        assert_eq!(
            with(510, &[0x55, 0xaa]),
            "an MBR partition table or a boot sector"
        );
    }

    /// `len` bytes of splitmix64 from `seed`: random, and the same at
    /// every run.
    fn random(len: usize, seed: u64) -> Vec<u8> {
        let mut state = seed;
        let mut bytes = Vec::with_capacity(len + 8);
        while bytes.len() < len {
            state = state.wrapping_add(0x9e37_79b9_7f4a_7c15);
            let mut z = state;
            z = (z ^ (z >> 30)).wrapping_mul(0xbf58_476d_1ce4_e5b9);
            z = (z ^ (z >> 27)).wrapping_mul(0x94d0_49bb_1331_11eb);
            bytes.extend_from_slice(&(z ^ (z >> 31)).to_le_bytes());
        }
        bytes.truncate(len);
        bytes
    }

    #[test]
    fn random_bytes_are_noise() {
        for seed in 0..8 {
            assert!(noise(&random(MIB, seed)), "seed {seed}");
        }
        let mut urandom = vec![0u8; MIB];
        File::open("/dev/urandom")
            .unwrap()
            .read_exact(&mut urandom)
            .unwrap();
        assert!(noise(&urandom));
        let size = 4u64 << 30;
        assert_eq!(
            classify(&random(MIB, 1), &random(MIB, 2), size),
            Content::Noise
        );
    }

    #[test]
    fn noise_has_no_run_of_zeros_and_most_byte_values() {
        let sector = 1000 * NOISE_SECTOR;
        // A run of 64 zeros, aligned, in one sector.
        let mut bytes = random(MIB, 3);
        bytes[sector + 128..sector + 192].fill(0);
        assert!(!noise(&bytes));
        // 64 zeros across two aligned runs are none.
        let mut bytes = random(MIB, 3);
        bytes[sector + 96..sector + 160].fill(0);
        assert!(noise(&bytes));
        // A sector of zeros is allowed among noise.
        let mut bytes = random(MIB, 3);
        bytes[sector..sector + NOISE_SECTOR].fill(0);
        assert!(noise(&bytes));
        // Half the sectors zeros is noise still; one more is not.
        let half = MIB / 2;
        let mut bytes = random(MIB, 3);
        bytes[..half].fill(0);
        assert!(noise(&bytes));
        bytes[..half + NOISE_SECTOR].fill(0);
        assert!(!noise(&bytes));
        // A MiB of zeros with one dense sector is not noise.
        let mut bytes = vec![0; MIB];
        bytes[sector..sector + NOISE_SECTOR]
            .copy_from_slice(&random(MIB, 3)[sector..sector + NOISE_SECTOR]);
        assert!(!noise(&bytes));
        // A sector of the values 1 to 159 only: no zeros, but too few
        // values; 1 to 160 are enough.
        let few = |values: usize| {
            let mut bytes = random(MIB, 4);
            for (i, byte) in bytes[sector..sector + NOISE_SECTOR].iter_mut().enumerate() {
                *byte = (i % values + 1) as u8;
            }
            noise(&bytes)
        };
        assert!(!few(159));
        assert!(few(160));
        // Text is not noise.
        let text = b"The quick brown fox jumps over the lazy dog. ".repeat(MIB / 45 + 1);
        assert!(!noise(&text[..MIB]));
        // Nor is a MiB that is not whole sectors.
        assert!(!noise(&random(MIB - 1, 5)));
        // Noise at one end and zeros at the other is not noise: each
        // MiB must be half noise. Nor is text at the other.
        let size = 4u64 << 30;
        assert_eq!(
            classify(&random(MIB, 1), &vec![0u8; MIB], size),
            Content::Other("bytes that are not zero, the first at 0".to_string())
        );
        assert_eq!(
            classify(&random(MIB, 1), &text[..MIB], size),
            Content::Other("bytes that are not zero, the first at 0".to_string())
        );
    }

    /// AWS's instance store as measured on an i7i.metal-24xl: 3.75 TB, not
    /// a multiple of 4 KiB, sectors of 512 bytes, zeros in the first
    /// 16 KiB and in the last 15 KiB (three blocks of 4 KiB and the 3072
    /// bytes after the last whole one), noise everywhere else.
    #[test]
    fn an_instance_store_as_measured_is_noise() {
        let size: u64 = 3_750_000_000_000;
        assert_eq!(size % 4096, 3072);
        let mut head = random(MIB, 12);
        head[..16 << 10].fill(0);
        let mut tail = random(MIB, 13);
        tail[MIB - (15 << 10)..].fill(0);
        assert_eq!(classify(&head, &tail, size), Content::Noise);

        // A structured sector among it is not noise: a GPT header in the
        // zeros, a superblock without a signature the step knows, an
        // MBR's partition table, text.
        let with = |at: usize, bytes: &[u8]| {
            let mut head = head.clone();
            head[at..at + bytes.len()].copy_from_slice(bytes);
            classify(&head, &tail, size)
        };
        let mut gpt = b"EFI PART\0\0\x01\0\x5c\0\0\0".to_vec();
        gpt.extend_from_slice(&random(80, 14));
        assert_eq!(
            with(512, &gpt),
            Content::Other("a GPT partition table".to_string())
        );
        // A superblock's fields, then zeros, where noise was.
        let mut superblock = random(120, 15);
        superblock.extend_from_slice(&[0; 392]);
        assert!(matches!(with(64 << 10, &superblock), Content::Other(_)));
        // The fields alone, in a sector of zeros.
        assert!(matches!(with(4 << 10, &random(120, 16)), Content::Other(_)));
        let text = b"#!/bin/sh\nexec /usr/sbin/diskd prepare --local-disks auto\n".repeat(9);
        assert!(matches!(with(128 << 10, &text[..512]), Content::Other(_)));
        // The same in the tail.
        let mut structured = tail.clone();
        let at = MIB - (16 << 10);
        structured[at..at + 512].copy_from_slice(&superblock);
        assert!(matches!(
            classify(&head, &structured, size),
            Content::Other(_)
        ));
    }

    #[test]
    fn noise_with_a_signature_in_it_is_what_the_signature_says() {
        // Not a multiple of 64 KiB, as md and ZFS round down.
        let size = (4u64 << 30) + 12_345 * 512;
        let tail_start = size - MIB as u64;
        let md = |major: u32| {
            let mut sb = 0xa92b_4efcu32.to_le_bytes().to_vec();
            sb.extend_from_slice(&major.to_le_bytes());
            sb
        };
        let zfs = 0x00ba_b10cu64;
        let aligned = size & !((256 << 10) - 1);
        let cases: Vec<(u64, Vec<u8>, &str)> = vec![
            (
                0,
                b"bluestore block device\n".to_vec(),
                "a Ceph BlueStore label",
            ),
            (4096 + 24, BCACHE_MAGIC.to_vec(), "a bcache superblock"),
            (0, md(1), "an md RAID superblock, version 1.1"),
            (4096, md(1), "an md RAID superblock, version 1.2"),
            (
                ((size / 512 - 16) & !7) * 512,
                md(1),
                "an md RAID superblock, version 1.0",
            ),
            (
                (size & !0xffff) - 0x10000,
                md(0),
                "an md RAID superblock, version 0.90",
            ),
            (128 << 10, zfs.to_le_bytes().to_vec(), "a ZFS label"),
            ((256 + 129) << 10, zfs.to_be_bytes().to_vec(), "a ZFS label"),
            (
                aligned - (512 << 10) + (200 << 10),
                zfs.to_le_bytes().to_vec(),
                "a ZFS label",
            ),
            (
                aligned - (256 << 10) + (255 << 10),
                zfs.to_le_bytes().to_vec(),
                "a ZFS label",
            ),
            (512, b"EFI PART".to_vec(), "a GPT partition table"),
            (0, b"LUKS\xba\xbe".to_vec(), "a LUKS header"),
        ];
        for (offset, magic, what) in cases {
            let mut head = random(MIB, 6);
            let mut tail = random(MIB, 7);
            let (bytes, at) = match offset.checked_sub(tail_start) {
                Some(at) => (&mut tail, at as usize),
                None => (&mut head, offset as usize),
            };
            bytes[at..at + magic.len()].copy_from_slice(&magic);
            assert_eq!(
                classify(&head, &tail, size),
                Content::Other(what.to_string()),
                "at {offset}"
            );
            // In zeros, the same.
            let mut head = vec![0u8; MIB];
            let mut tail = vec![0u8; MIB];
            let (bytes, at) = match offset.checked_sub(tail_start) {
                Some(at) => (&mut tail, at as usize),
                None => (&mut head, offset as usize),
            };
            bytes[at..at + magic.len()].copy_from_slice(&magic);
            assert_eq!(describe(&head, &tail, size), what, "at {offset}");
        }

        // Short signatures count only with what makes them one: md's
        // magic with another major version, ext's with another
        // revision, a boot signature with an entry neither active nor
        // not, are noise.
        let noisy = |writes: &[(usize, &[u8])]| {
            let mut head = random(MIB, 8);
            for (at, bytes) in writes {
                head[*at..*at + bytes.len()].copy_from_slice(bytes);
            }
            classify(&head, &random(MIB, 9), size)
        };
        assert_eq!(noisy(&[(4096, &md(7)[..])]), Content::Noise);
        assert_eq!(
            noisy(&[(1080, &[0x53, 0xef]), (1100, &[0xef, 0xbe, 0xad, 0xde])]),
            Content::Noise
        );
        assert_eq!(
            noisy(&[(510, &[0x55, 0xaa]), (446, &[0x17])]),
            Content::Noise
        );
        assert_eq!(
            noisy(&[(0, XFS_MAGIC), (4, &[0x12, 0x34, 0x56, 0x78])]),
            Content::Noise
        );
    }

    #[test]
    fn noise_is_empty_on_an_instance_store_only() {
        let noise = Facts {
            content: Some(Content::Noise),
            model: Some(INSTANCE_STORE.to_string()),
            ..facts()
        };
        assert_eq!(decide(&noise), Action::Format { noise: true });
        assert_eq!(
            decide(&Facts {
                model: Some(format!("{INSTANCE_STORE}   ")),
                ..noise.clone()
            }),
            Action::Format { noise: true },
            "the model trimmed"
        );
        assert_eq!(
            decide(&Facts {
                model: Some("QEMU NVMe Ctrl".to_string()),
                ..noise.clone()
            }),
            Action::Leave(
                "its first and last MiB are noise, but it is not an instance store \
                 (its model is \"QEMU NVMe Ctrl\")"
                    .to_string()
            )
        );
        assert_eq!(
            decide(&Facts {
                model: Some("Amazon Elastic Block Store".to_string()),
                ..noise.clone()
            }),
            Action::Leave(
                "its first and last MiB are noise, but it is not an instance store \
                 (its model is \"Amazon Elastic Block Store\")"
                    .to_string()
            )
        );
        assert_eq!(
            decide(&Facts {
                model: None,
                ..noise.clone()
            }),
            Action::Leave(
                "its first and last MiB are noise, but it is not an instance store \
                 (it has no model)"
                    .to_string()
            )
        );
        // Zeros are empty on any disk.
        for model in [None, Some(INSTANCE_STORE), Some("QEMU NVMe Ctrl")] {
            let zeros = Facts {
                model: model.map(str::to_string),
                ..facts()
            };
            assert_eq!(decide(&zeros), Action::Format { noise: false });
        }
        // Everything else is checked first, on an instance store too.
        let left = |facts: Facts| matches!(decide(&facts), Action::Leave(_));
        assert!(left(Facts {
            busy: true,
            content: None,
            ..noise.clone()
        }));
        assert!(left(Facts {
            partitions: true,
            ..noise.clone()
        }));
        assert!(left(Facts {
            holders: vec!["md0".to_string()],
            ..noise.clone()
        }));
        assert!(left(Facts {
            system: true,
            ..noise.clone()
        }));
        assert!(left(Facts {
            content: Some(Content::Other(
                "an md RAID superblock, version 1.2".to_string()
            )),
            ..noise
        }));
    }

    /// The disk images of `hack/diskd/vm-local-disks` and others, through
    /// the same reads as a disk's.
    #[test]
    fn images_read_as_their_content() {
        let dir = tempfile::tempdir().unwrap();
        let size = 8u64 << 20;
        let image = |name: &str, writes: &[(u64, &[u8])]| {
            let path = dir.path().join(name);
            let file = File::create(&path).unwrap();
            file.set_len(size).unwrap();
            for (offset, bytes) in writes {
                file.write_all_at(bytes, *offset).unwrap();
            }
            let file = File::open(&path).unwrap();
            let (head, tail) = read_ends(&file, size).unwrap();
            classify(&head, &tail, size)
        };
        assert_eq!(image("empty", &[]), Content::Empty);
        let (head, tail) = (random(MIB, 10), random(MIB, 11));
        assert_eq!(
            image("noise", &[(0, &head), (size - MIB as u64, &tail)]),
            Content::Noise
        );
        assert_eq!(
            image("feos", &[(0, &xfs("feos-2", true)[..128])]),
            Content::Feos {
                number: 2,
                finished: true
            }
        );
        assert_eq!(
            image("gpt", &[(512, b"EFI PART")]),
            Content::Other("a GPT partition table".to_string())
        );
        assert_eq!(
            image("middle", &[(4 << 20, b"x")]),
            Content::Empty,
            "the step reads the ends only"
        );
        assert_eq!(
            image("tail", &[(size - 100, b"junk")]),
            Content::Other(format!(
                "bytes that are not zero in its last MiB, the first at {}",
                size - 100
            ))
        );
        let file = File::create(dir.path().join("small")).unwrap();
        file.set_len(1 << 20).unwrap();
        assert!(read_ends(&file, 1 << 20).is_err());
    }

    fn facts() -> Facts {
        Facts {
            size: 4 << 30,
            content: Some(Content::Empty),
            ..Facts::default()
        }
    }

    #[test]
    fn only_an_empty_disk_is_formatted() {
        assert_eq!(decide(&facts()), Action::Format { noise: false });
        let feos = Facts {
            content: Some(Content::Feos {
                number: 4,
                finished: true,
            }),
            ..facts()
        };
        assert_eq!(decide(&feos), Action::Mount(4));
        let mounted = Facts {
            mounted_as: Some(4),
            busy: true,
            content: None,
            ..facts()
        };
        assert_eq!(decide(&mounted), Action::Keep(4));

        let left = |facts: Facts| matches!(decide(&facts), Action::Leave(_));
        assert!(left(Facts {
            system: true,
            ..facts()
        }));
        assert!(left(Facts {
            read_only: true,
            ..facts()
        }));
        assert!(left(Facts {
            size: 512 << 20,
            ..facts()
        }));
        assert!(left(Facts {
            holders: vec!["dm-0".to_string()],
            ..facts()
        }));
        assert!(left(Facts {
            partitions: true,
            ..facts()
        }));
        assert!(left(Facts {
            busy: true,
            content: None,
            ..facts()
        }));
        assert!(left(Facts {
            content: Some(Content::Other("a GPT partition table".to_string())),
            ..facts()
        }));
        assert!(left(Facts {
            content: Some(Content::Feos {
                number: 0,
                finished: false
            }),
            ..facts()
        }));
        assert!(left(Facts {
            content: None,
            ..facts()
        }));
        // A FeOS disk that is busy but not at its place is mounted
        // elsewhere: left alone too.
        assert!(left(Facts {
            busy: true,
            content: None,
            ..feos
        }));
    }

    #[test]
    fn a_label_is_one_disks() {
        let mut actions = [
            Action::Keep(0),
            Action::Mount(1),
            Action::Mount(1),
            Action::Mount(0),
            Action::Format { noise: false },
            Action::Mount(2),
        ];
        // feos-0 is mounted from the disk that is kept.
        one_disk_per_label(actions.iter_mut(), [0].into_iter());
        assert_eq!(actions[0], Action::Keep(0));
        assert_eq!(actions[1], Action::Mount(1));
        assert!(matches!(&actions[2], Action::Leave(why) if why.contains("feos-1")));
        assert!(matches!(&actions[3], Action::Leave(why) if why.contains("feos-0")));
        assert_eq!(actions[4], Action::Format { noise: false });
        assert_eq!(actions[5], Action::Mount(2));
    }

    /// A fake sysfs: `block/<name>` with the files the step reads, and
    /// `dev/block/<major:minor>` linking there.
    struct FakeSys {
        dir: tempfile::TempDir,
    }

    impl FakeSys {
        fn new() -> Self {
            let dir = tempfile::tempdir().unwrap();
            fs::create_dir_all(dir.path().join("block")).unwrap();
            fs::create_dir_all(dir.path().join("dev/block")).unwrap();
            FakeSys { dir }
        }

        fn sys(&self) -> &Path {
            self.dir.path()
        }

        fn write(&self, path: &str, content: &str) {
            let path = self.sys().join(path);
            fs::create_dir_all(path.parent().unwrap()).unwrap();
            fs::write(path, content).unwrap();
        }

        /// A whole disk of `gib` GiB, its controller attached over
        /// `transport`, of `model`.
        fn disk(&self, name: &str, dev: &str, gib: u64, transport: &str, model: &str) {
            let base = format!("block/{name}");
            self.write(&format!("{base}/dev"), &format!("{dev}\n"));
            self.write(&format!("{base}/size"), &format!("{}\n", gib << 21));
            self.write(&format!("{base}/ro"), "0\n");
            self.write(&format!("{base}/removable"), "0\n");
            self.write(&format!("{base}/hidden"), "0\n");
            self.write(
                &format!("{base}/device/transport"),
                &format!("{transport}\n"),
            );
            self.write(&format!("{base}/device/model"), &format!("{model}\n"));
            fs::create_dir_all(self.sys().join(&base).join("holders")).unwrap();
            symlink(
                format!("../../block/{name}"),
                self.sys().join("dev/block").join(dev),
            )
            .unwrap();
        }

        fn partition(&self, disk: &str, name: &str, dev: &str) {
            let base = format!("block/{disk}/{name}");
            self.write(&format!("{base}/dev"), &format!("{dev}\n"));
            self.write(&format!("{base}/partition"), "1\n");
            symlink(
                format!("../../block/{disk}/{name}"),
                self.sys().join("dev/block").join(dev),
            )
            .unwrap();
        }
    }

    const INSTANCE_STORE: &str = "Amazon EC2 NVMe Instance Storage";

    #[test]
    fn only_local_nvme_namespaces_are_candidates() {
        let sys = FakeSys::new();
        sys.disk("nvme0n1", "259:0", 50, "pcie", "Amazon Elastic Block Store");
        sys.partition("nvme0n1", "nvme0n1p1", "259:1");
        sys.disk("nvme10n1", "259:10", 3500, "pcie", INSTANCE_STORE);
        sys.disk("nvme2n1", "259:2", 3500, "pcie", INSTANCE_STORE);
        sys.disk("nvme3n1", "259:3", 100, "tcp", "Linux");
        sys.disk("nvme4n1", "259:4", 100, "pcie", "nvme_card-pd");
        sys.disk("nvme5n1", "259:5", 100, "pcie", "QEMU NVMe Ctrl");
        sys.write("block/nvme5n1/removable", "1\n");
        sys.disk("nvme1c1n1", "259:6", 100, "pcie", INSTANCE_STORE);
        sys.disk("vda", "254:0", 100, "pcie", "");
        sys.disk("ublkb0", "250:0", 8, "pcie", "");
        sys.write("block/nvme2n1/holders/dm-0", "");
        let dev = tempfile::tempdir().unwrap();
        let disks = local_nvme_disks(sys.sys(), dev.path());
        let names: Vec<_> = disks.iter().map(|(disk, _)| disk.name.as_str()).collect();
        assert_eq!(
            names,
            ["nvme2n1", "nvme10n1"],
            "in the order of their numbers"
        );
        let (nvme2, node) = &disks[0];
        assert_eq!(nvme2.dev, makedev(259, 2));
        assert_eq!(nvme2.size, 3500 << 30);
        assert_eq!(nvme2.holders, ["dm-0"]);
        assert!(!nvme2.partitions);
        assert_eq!(*node, None, "no device node in an empty /dev");
    }

    #[test]
    fn a_multipath_namespace_is_attached_as_its_controllers_are() {
        let sys = FakeSys::new();
        sys.disk("nvme0n1", "259:0", 100, "pcie", INSTANCE_STORE);
        let device = sys.sys().join("block/nvme0n1/device");
        fs::remove_file(device.join("transport")).unwrap();
        sys.write("block/nvme0n1/device/nvme0/transport", "pcie\n");
        assert_eq!(not_local(&sys.sys().join("block/nvme0n1")), None);
        sys.write("block/nvme0n1/device/nvme1/transport", "rdma\n");
        assert_eq!(
            not_local(&sys.sys().join("block/nvme0n1")),
            Some("it is attached over rdma, not local".to_string())
        );
    }

    #[test]
    fn partitions_and_holders_are_read_from_sysfs() {
        let sys = FakeSys::new();
        sys.disk("nvme0n1", "259:0", 50, "pcie", INSTANCE_STORE);
        sys.partition("nvme0n1", "nvme0n1p1", "259:1");
        let disk = read_disk(&sys.sys().join("block/nvme0n1")).unwrap();
        assert!(disk.partitions);
        assert!(disk.holders.is_empty());
        assert!(!disk.read_only);
    }

    #[test]
    fn an_instance_store_is_known_by_its_model_in_sysfs() {
        let sys = FakeSys::new();
        sys.disk("nvme0n1", "259:0", 50, "pcie", "Amazon Elastic Block Store");
        sys.disk(
            "nvme1n1",
            "259:1",
            3492,
            "pcie",
            &format!("{INSTANCE_STORE}  "),
        );
        sys.disk("nvme2n1", "259:2", 100, "pcie", "QEMU NVMe Ctrl");
        sys.disk("nvme3n1", "259:3", 100, "pcie", "");
        let dev = tempfile::tempdir().unwrap();
        let disks: Vec<Disk> = local_nvme_disks(sys.sys(), dev.path())
            .into_iter()
            .map(|(disk, _)| disk)
            .collect();
        let models: Vec<_> = disks
            .iter()
            .map(|disk| (disk.name.as_str(), disk.model.as_deref()))
            .collect();
        assert_eq!(
            models,
            [
                ("nvme1n1", Some(INSTANCE_STORE)),
                ("nvme2n1", Some("QEMU NVMe Ctrl")),
                ("nvme3n1", None),
            ]
        );
        // Noise at both ends, as take_disks gives decide a disk.
        let noise = |disk: &Disk| {
            decide(&Facts {
                size: disk.size,
                read_only: disk.read_only,
                holders: disk.holders.clone(),
                partitions: disk.partitions,
                model: disk.model.clone(),
                content: Some(Content::Noise),
                ..Facts::default()
            })
        };
        assert_eq!(noise(&disks[0]), Action::Format { noise: true });
        assert!(
            matches!(noise(&disks[1]), Action::Leave(why) if why.contains("not an instance store"))
        );
        assert!(
            matches!(noise(&disks[2]), Action::Leave(why) if why.contains("not an instance store"))
        );
    }

    #[test]
    fn the_system_disks_are_those_below_the_filesystems() {
        let sys = FakeSys::new();
        sys.disk("nvme0n1", "259:0", 50, "pcie", INSTANCE_STORE);
        sys.partition("nvme0n1", "nvme0n1p1", "259:1");
        sys.disk("nvme1n1", "259:2", 50, "pcie", INSTANCE_STORE);
        sys.disk("nvme2n1", "259:3", 50, "pcie", INSTANCE_STORE);
        // dm-0 over nvme2n1.
        sys.disk("dm-0", "253:0", 50, "", "");
        fs::create_dir_all(sys.sys().join("block/dm-0/slaves")).unwrap();
        symlink("../../nvme2n1", sys.sys().join("block/dm-0/slaves/nvme2n1")).unwrap();
        // The root on a partition, the data root on the device mapper, a
        // tmpfs (no device) beside.
        let disks = disks_of(
            sys.sys(),
            &[makedev(259, 1), makedev(253, 0), makedev(0, 42)],
        );
        assert_eq!(
            disks,
            BTreeSet::from([
                "nvme0n1".to_string(),
                "dm-0".to_string(),
                "nvme2n1".to_string()
            ])
        );
    }

    #[test]
    fn nvme_namespaces_are_named_nvme_c_n() {
        assert_eq!(nvme_namespace("nvme0n1"), Some((0, 1)));
        assert_eq!(nvme_namespace("nvme12n3"), Some((12, 3)));
        assert_eq!(nvme_namespace("nvme0c0n1"), None);
        assert_eq!(nvme_namespace("nvme0n1p1"), None);
        assert_eq!(nvme_namespace("nvme0"), None);
        assert_eq!(nvme_namespace("nvmen1"), None);
        assert_eq!(nvme_namespace("vda"), None);
    }

    #[test]
    fn the_mount_that_holds_a_path_says_whether_it_is_shared() {
        let mountinfo = "\
1 0 0:30 / / rw,relatime - overlay overlay rw
2 1 259:1 /var/lib/feos /var/lib/feos rw,relatime shared:5 master:1 - xfs /dev/nvme0n1p1 rw
3 1 259:1 /var/lib/feos/dist /usr/lib/feos rw,relatime master:1 - xfs /dev/nvme0n1p1 rw
4 1 0:31 / /var/lib/feos\\040x rw - tmpfs tmpfs rw
";
        assert_eq!(
            containing_mount(mountinfo, Path::new("/var/lib/feos/local")),
            Some(MountEntry {
                mount_point: PathBuf::from("/var/lib/feos"),
                shared: true
            })
        );
        assert_eq!(
            containing_mount(mountinfo, Path::new("/usr/lib/feos/guest")),
            Some(MountEntry {
                mount_point: PathBuf::from("/usr/lib/feos"),
                shared: false
            })
        );
        // /var/lib/feos is no mount above /var/lib/feosx.
        assert_eq!(
            containing_mount(mountinfo, Path::new("/var/lib/feosx")),
            Some(MountEntry {
                mount_point: PathBuf::from("/"),
                shared: false
            })
        );
        assert_eq!(
            containing_mount(mountinfo, Path::new("/var/lib/feos x/a")),
            Some(MountEntry {
                mount_point: PathBuf::from("/var/lib/feos x"),
                shared: false
            })
        );
        // Stacked: the last mount at a mount point is the one on top.
        let stacked = "\
1 0 0:30 / / rw shared:1 - ext4 /dev/vda1 rw
2 1 0:31 / /var/lib/feos rw shared:2 - tmpfs tmpfs rw
3 2 0:32 / /var/lib/feos rw - tmpfs tmpfs rw
";
        assert_eq!(
            containing_mount(stacked, Path::new("/var/lib/feos/local")),
            Some(MountEntry {
                mount_point: PathBuf::from("/var/lib/feos"),
                shared: false
            })
        );
    }

    #[test]
    fn the_places_file_is_a_place_per_line() {
        let dir = tempfile::tempdir().unwrap();
        let root = dir.path().join("feos");
        let places = vec![
            Place {
                name: "feos-0".to_string(),
                dir: PathBuf::from("/var/lib/feos/local/feos-0"),
            },
            Place {
                name: "feos-1".to_string(),
                dir: PathBuf::from("/var/lib/feos/local/feos-1"),
            },
        ];
        write_places(&root, &places).unwrap();
        assert_eq!(
            fs::read_to_string(root.join(PLACES_FILE)).unwrap(),
            "feos-0 /var/lib/feos/local/feos-0\nfeos-1 /var/lib/feos/local/feos-1\n"
        );
        assert!(!root.join("places.new").exists());
        write_places(&root, &[]).unwrap();
        assert_eq!(fs::read_to_string(root.join(PLACES_FILE)).unwrap(), "");
    }

    #[test]
    fn off_and_no_disks_write_an_empty_places_file() {
        let sys = FakeSys::new();
        let root = tempfile::tempdir().unwrap();
        let paths = Paths {
            sys: sys.sys().to_path_buf(),
            dev: root.path().join("dev"),
            data_root: root.path().join("feos"),
        };
        fs::create_dir_all(&paths.data_root).unwrap();
        fs::write(paths.data_root.join(PLACES_FILE), "feos-0 /x\n").unwrap();
        assert!(prepare_in(&paths, &Config::Off).is_empty());
        assert_eq!(
            fs::read_to_string(paths.data_root.join(PLACES_FILE)).unwrap(),
            ""
        );

        // Disks in sysfs but no device nodes, as in a container without
        // the host's /dev: nothing taken; a directory of the data root's
        // own filesystem is no place.
        sys.disk("nvme1n1", "259:1", 100, "pcie", INSTANCE_STORE);
        fs::create_dir_all(paths.data_root.join("local/feos-0")).unwrap();
        fs::write(paths.data_root.join(PLACES_FILE), "feos-0 /x\n").unwrap();
        assert!(prepare_in(&paths, &Config::Auto).is_empty());
        assert_eq!(
            fs::read_to_string(paths.data_root.join(PLACES_FILE)).unwrap(),
            ""
        );
        assert!(mounted_places(&paths.data_root.join("local")).is_empty());
    }

    #[test]
    fn the_places_live_under_a_data_root_that_is_a_symlink() {
        // As on the EKS nodes, whose /var/lib/feos links to a directory on
        // a disk of their own.
        let dir = tempfile::tempdir().unwrap();
        let real = dir.path().join("mnt/nvme/0/feos");
        fs::create_dir_all(&real).unwrap();
        let root = dir.path().join("feos");
        symlink(&real, &root).unwrap();
        let sys = FakeSys::new();
        let paths = Paths {
            sys: sys.sys().to_path_buf(),
            dev: dir.path().join("dev"),
            data_root: root.clone(),
        };
        assert!(prepare_in(&paths, &Config::Auto).is_empty());
        assert!(real.join(LOCAL_DIR).is_dir());
        assert_eq!(fs::read_to_string(real.join(PLACES_FILE)).unwrap(), "");
        assert_eq!(
            place(&paths, 3).dir,
            root.join("local/feos-3"),
            "a place is named through the data root, as given"
        );
    }
}
