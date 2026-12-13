// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

//! The node's telemetry, the heartbeat (fleet.proto `Telemetry`): what it
//! has and how busy it is. What is cheap comes from /proc and statvfs at
//! every report; what changes rarely, the installed versions and diskd's
//! object store, once a minute.
//!
//! The report goes out whatever feosd does for a while: what it reads of
//! feosd has a deadline, and what feosd does not answer in time, it reports
//! as feosd said it before. Not for ever: a feosd whose runtime has not
//! moved for the stall limit, or whose pods have not answered for as long,
//! takes no calls either, and the node stops reporting until it moves
//! again, so that the control plane counts it down (`Collector::stalled`).

use crate::token::sha256_hex;
use feos_proto::fleet_service::{Place, Telemetry, Versions};
use feos_proto::pod_service::{PodInfo, PodState};
use log::{info, warn};
use std::future::Future;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, Weak};
use std::time::Duration;
use tokio::task::JoinHandle;
use tokio::time::{timeout, Instant};

/// Of the file system that holds the pods' disks: diskd's state directory,
/// or feosd's.
const DISK_DIRS: [&str; 2] = ["/var/lib/feos/disk", "/var/lib/feos"];
/// How long the installed versions and diskd's answer are kept.
const SLOW: Duration = Duration::from_secs(60);
const DISKD_TIMEOUT: Duration = Duration::from_secs(1);
/// How long a report waits for feosd's pods and installed versions.
const INVENTORY_TIMEOUT: Duration = Duration::from_secs(1);
/// How often feosd's runtime says that it moves.
const PULSE: Duration = Duration::from_secs(1);

/// What feosd knows of the node that the control plane is told. It is
/// asked on the control plane's threads: `pods` and `installed` are called
/// on the blocking pool, and what the others do of feosd's own runs on
/// feosd's runtime.
pub trait Inventory: Send + Sync + 'static {
    /// The node's pods. It may block, as on the lock of the pods' records.
    fn pods(&self) -> Vec<PodInfo>;
    /// The Firecracker and guest versions installed side by side.
    fn installed(&self) -> Installed;
    /// diskd's object store and version, or None when diskd does not
    /// answer.
    fn diskd(&self) -> impl Future<Output = Option<Diskd>> + Send;
    /// The node's places (ADR 0074), with their space and pods. It may
    /// block, as on statvfs(2) of a disk that hangs.
    fn places(&self) -> Vec<Place> {
        Vec::new()
    }
    /// The node's prefix for pods, such as "fd5e:1b2c:93a0::7:0:0/96", once
    /// it has one; the configured one is reported until then.
    fn pod_prefix(&self) -> Option<String> {
        None
    }
    /// The node's WireGuard key and port, if it is on the cluster's mesh
    /// (ADR 0017). A node without, which has a prefix of its network's,
    /// asks only whether the cluster is meshed.
    fn mesh_key(&self) -> Option<([u8; 32], u16)> {
        None
    }
    /// Takes what the control plane answered to the node's JoinMesh: the
    /// cluster's ULA and the node's /96 of it, both empty in a cluster
    /// whose network is routed. An answer that is not taken is asked for
    /// again.
    fn joined_mesh(
        &self,
        pod_network: String,
        pod_prefix: String,
    ) -> impl Future<Output = Result<(), String>> + Send {
        let _ = (pod_network, pod_prefix);
        async { Ok(()) }
    }
}

/// The versions installed side by side (ADR 0009), newest first.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Installed {
    pub firecracker: Vec<String>,
    pub guest: Vec<String>,
}

/// What diskd says of itself.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Diskd {
    /// Whether it has an object store, without which no pod hibernates.
    pub object_store: bool,
    /// Which one: fleet.proto's `object_store_id`.
    pub object_store_id: String,
    pub version: String,
}

pub(crate) struct Collector<I> {
    inventory: Arc<I>,
    /// What stays as long as feosd runs.
    fixed: Telemetry,
    slow: Option<(Instant, Installed, Diskd)>,
    /// The pods as feosd said them last.
    pods: Vec<PodInfo>,
    read_pods: Read<Vec<PodInfo>>,
    /// The node's places, as feosd last said them.
    places: Vec<Place>,
    read_places: Read<Vec<Place>>,
    read_installed: Read<Installed>,
    pulse: Pulse,
    /// How long feosd may not move before the node stops reporting.
    stall_limit: Duration,
}

/// When feosd's runtime last moved: a task on it says so every `PULSE`.
/// A runtime whose threads all block, or whose timers and I/O no thread
/// drives, says nothing.
struct Pulse {
    started: Instant,
    /// When it last moved, in milliseconds after `started`.
    moved: Arc<AtomicU64>,
}

impl Pulse {
    /// The pulse of the runtime this is called on, as long as it is kept.
    fn start() -> Self {
        let pulse = Self {
            started: Instant::now(),
            moved: Arc::default(),
        };
        let (started, moved) = (pulse.started, Arc::downgrade(&pulse.moved));
        tokio::spawn(beat(started, moved));
        pulse
    }

    /// How long feosd's runtime has not moved.
    fn still_for(&self) -> Duration {
        let moved = Duration::from_millis(self.moved.load(Ordering::Relaxed));
        self.started.elapsed().saturating_sub(moved)
    }
}

async fn beat(started: Instant, moved: Weak<AtomicU64>) {
    loop {
        tokio::time::sleep(PULSE).await;
        let Some(moved) = moved.upgrade() else {
            return;
        };
        let now = u64::try_from(started.elapsed().as_millis()).unwrap_or(u64::MAX);
        moved.store(now, Ordering::Relaxed);
    }
}

/// A read of feosd's inventory on the blocking pool, which a report waits
/// for at most `INVENTORY_TIMEOUT`. One that takes longer is waited for
/// again by the next report rather than started anew, so that a read that
/// hangs holds one thread, not one per report.
struct Read<T> {
    what: &'static str,
    /// The read under way, and since when.
    pending: Option<(Instant, JoinHandle<T>)>,
    late: bool,
}

impl<T: Send + 'static> Read<T> {
    fn new(what: &'static str) -> Self {
        Self {
            what,
            pending: None,
            late: false,
        }
    }

    /// How long the read under way has not answered.
    fn waited(&self) -> Duration {
        match &self.pending {
            Some((since, read)) if !read.is_finished() => since.elapsed(),
            _ => Duration::ZERO,
        }
    }

    /// What `read` reads, if it answers in time.
    async fn get(&mut self, read: impl FnOnce() -> T + Send + 'static) -> Option<T> {
        let (_, pending) = self
            .pending
            .get_or_insert_with(|| (Instant::now(), tokio::task::spawn_blocking(read)));
        let value = match timeout(INVENTORY_TIMEOUT, pending).await {
            Err(_) => {
                if !self.late {
                    warn!(
                        "Fleet: feosd's {} do not answer within {}s; the reports carry them as \
                         they were",
                        self.what,
                        INVENTORY_TIMEOUT.as_secs()
                    );
                    self.late = true;
                }
                return None;
            }
            Ok(done) => {
                self.pending = None;
                done.ok()
            }
        };
        if self.late {
            info!("Fleet: feosd's {} answer again", self.what);
            self.late = false;
        }
        value
    }
}

impl<I: Inventory> Collector<I> {
    /// The collector of `inventory`, whose runtime is the one this is
    /// called on.
    pub(crate) fn new(
        inventory: I,
        start_id: &str,
        feosd: &str,
        pod_prefix: &str,
        stall_limit: Duration,
    ) -> Self {
        let (cpu_model, cpu_cores) = std::fs::read_to_string("/proc/cpuinfo")
            .map(|text| cpuinfo(&text))
            .unwrap_or_default();
        let kernel = nix::sys::utsname::uname()
            .map(|uname| uname.release().to_string_lossy().into_owned())
            .unwrap_or_default();
        let fixed = Telemetry {
            start_id: start_id.to_string(),
            arch: std::env::consts::ARCH.to_string(),
            cpu_model,
            cpu_cores,
            pod_prefix: pod_prefix.to_string(),
            versions: Some(Versions {
                feosd: feosd.to_string(),
                kernel,
                ..Default::default()
            }),
            ..Default::default()
        };
        Self {
            inventory: Arc::new(inventory),
            fixed,
            slow: None,
            pods: Vec::new(),
            read_pods: Read::new("pods"),
            places: Vec::new(),
            read_places: Read::new("places"),
            read_installed: Read::new("installed versions"),
            pulse: Pulse::start(),
            stall_limit,
        }
    }

    pub(crate) fn inventory(&self) -> &Arc<I> {
        &self.inventory
    }

    /// How long feosd has stood still, if longer than the stall limit: its
    /// runtime has not moved, or its pods have not answered, for that long.
    /// A feosd that stands still takes no calls; its last report would
    /// tell of a node that works.
    pub(crate) fn stalled(&self) -> Option<Duration> {
        let still = self.pulse.still_for().max(self.read_pods.waited());
        (still > self.stall_limit).then_some(still)
    }

    pub(crate) async fn collect(&mut self) -> Telemetry {
        let mut report = self.fixed.clone();
        if let Some(prefix) = self.inventory.pod_prefix() {
            report.pod_prefix = prefix;
        }
        report.hostname = nix::unistd::gethostname()
            .map(|name| name.to_string_lossy().into_owned())
            .unwrap_or_default();
        if let Ok(text) = std::fs::read_to_string("/proc/loadavg") {
            report.load1 = loadavg(&text);
        }
        if let Ok(text) = std::fs::read_to_string("/proc/meminfo") {
            (report.memory_total_bytes, report.memory_available_bytes) = meminfo(&text);
        }
        (report.disk_total_bytes, report.disk_available_bytes) = disk();

        let inventory = self.inventory.clone();
        if let Some(pods) = self.read_pods.get(move || inventory.pods()).await {
            self.pods = pods;
        }
        let counts = count(&self.pods);
        report.pods_pending = counts.pending;
        report.pods_running = counts.running;
        report.pods_suspended = counts.suspended;
        report.pods_other = counts.other;
        report.inventory_hash = inventory_hash(&self.pods);

        let inventory = self.inventory.clone();
        if let Some(places) = self.read_places.get(move || inventory.places()).await {
            self.places = places;
        }
        report.places = self.places.clone();
        if let Some(space) = places_space(&self.places) {
            (report.disk_total_bytes, report.disk_available_bytes) = space;
        }

        self.refresh().await;
        if let Some((_, installed, diskd)) = &self.slow {
            report.object_store = diskd.object_store;
            report.object_store_id = diskd.object_store_id.clone();
            if let Some(versions) = &mut report.versions {
                versions.firecracker = installed.firecracker.clone();
                versions.guest = installed.guest.clone();
                versions.diskd = diskd.version.clone();
            }
        }
        report
    }

    /// Asks for the installed versions and diskd again once a minute.
    async fn refresh(&mut self) {
        if let Some((at, _, _)) = &self.slow
            && at.elapsed() < SLOW
        {
            return;
        }
        let inventory = self.inventory.clone();
        let installed = self.read_installed.get(move || inventory.installed()).await;
        // A diskd that does not answer keeps what it said before, and so do
        // the installed versions.
        let diskd = timeout(DISKD_TIMEOUT, self.inventory.diskd())
            .await
            .ok()
            .flatten();
        if diskd.is_none() {
            warn!("Fleet: diskd does not answer; its object store is reported as before");
        }
        let (before_installed, before_diskd) = self
            .slow
            .take()
            .map(|(_, installed, diskd)| (installed, diskd))
            .unwrap_or_default();
        self.slow = Some((
            Instant::now(),
            installed.unwrap_or(before_installed),
            diskd.unwrap_or(before_diskd),
        ));
    }
}

/// The model of the first CPU and the number of CPUs, from /proc/cpuinfo.
fn cpuinfo(text: &str) -> (String, u32) {
    let mut model = None;
    let mut cores = 0;
    for line in text.lines() {
        let Some((key, value)) = line.split_once(':') else {
            continue;
        };
        match key.trim() {
            "processor" => cores += 1,
            "model name" if model.is_none() => model = Some(value.trim().to_string()),
            _ => {}
        }
    }
    (model.unwrap_or_default(), cores)
}

/// The load average over one minute, from /proc/loadavg.
fn loadavg(text: &str) -> f64 {
    text.split_whitespace()
        .next()
        .and_then(|load| load.parse().ok())
        .unwrap_or_default()
}

/// MemTotal and MemAvailable in bytes, from /proc/meminfo.
fn meminfo(text: &str) -> (u64, u64) {
    let field = |name: &str| {
        text.lines()
            .find_map(|line| line.strip_prefix(name)?.strip_prefix(':'))
            .and_then(|value| value.trim().strip_suffix("kB"))
            .and_then(|kib| kib.trim().parse::<u64>().ok())
            .map(|kib| kib * 1024)
            .unwrap_or_default()
    };
    (field("MemTotal"), field("MemAvailable"))
}

/// The size of the file system of the pods' disks, and what is free of it.
/// The disk of a node with places of its own (ADR 0074): the sum of its
/// healthy places' sizes, and what one new pod may take, whose disk is on
/// one place: the most of a place's available bytes, not their sum. None
/// on a node with root alone, whose disk is the filesystem of diskd's
/// state as before.
fn places_space(places: &[Place]) -> Option<(u64, u64)> {
    if places.iter().all(|place| place.name == "root") {
        return None;
    }
    let healthy = places.iter().filter(|place| place.healthy);
    let total = healthy
        .clone()
        .fold(0u64, |total, place| total.saturating_add(place.total_bytes));
    let available = healthy
        .map(|place| place.available_bytes)
        .max()
        .unwrap_or_default();
    Some((total, available))
}

fn disk() -> (u64, u64) {
    for dir in DISK_DIRS {
        if let Ok(stat) = nix::sys::statvfs::statvfs(dir) {
            let fragment = stat.fragment_size();
            return (stat.blocks() * fragment, stat.blocks_available() * fragment);
        }
    }
    (0, 0)
}

#[derive(Debug, Default, PartialEq, Eq)]
struct Counts {
    pending: u32,
    running: u32,
    suspended: u32,
    other: u32,
}

fn count(pods: &[PodInfo]) -> Counts {
    let mut counts = Counts::default();
    for pod in pods {
        match pod.state() {
            PodState::Pending => counts.pending += 1,
            PodState::Running => counts.running += 1,
            PodState::Suspended => counts.suspended += 1,
            _ => counts.other += 1,
        }
    }
    counts
}

/// The hash of the node's steady pods: the SHA-256 of a line
/// "<pod id> <state>\n" per running or suspended pod, sorted by ID, which
/// the control plane computes from its registry too. A UUID is written
/// hyphenated in lower case, a short ID (ADR 0019) as it is.
pub fn inventory_hash(pods: &[PodInfo]) -> String {
    let mut lines: Vec<(String, &str)> = pods
        .iter()
        .filter(|pod| matches!(pod.state(), PodState::Running | PodState::Suspended))
        .map(|pod| {
            let id = uuid::Uuid::parse_str(&pod.pod_id)
                .map(|id| id.hyphenated().to_string())
                .unwrap_or_else(|_| pod.pod_id.to_lowercase());
            (id, pod.state().as_str_name())
        })
        .collect();
    lines.sort();
    let text: String = lines
        .iter()
        .map(|(id, state)| format!("{id} {state}\n"))
        .collect();
    sha256_hex(text.as_bytes())
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::Mutex;

    /// Pods that do not answer while the lock is held.
    struct Gated(Arc<Mutex<()>>);

    impl Inventory for Gated {
        fn pods(&self) -> Vec<PodInfo> {
            let _held = self.0.lock().unwrap_or_else(|e| e.into_inner());
            Vec::new()
        }

        fn installed(&self) -> Installed {
            Installed::default()
        }

        async fn diskd(&self) -> Option<Diskd> {
            None
        }
    }

    fn collector(gate: &Arc<Mutex<()>>, stall_limit: Duration) -> Collector<Gated> {
        Collector::new(Gated(gate.clone()), "start", "0.6.0", "", stall_limit)
    }

    #[tokio::test]
    async fn pods_that_do_not_answer_past_the_limit_stall_the_node() {
        let gate = Arc::new(Mutex::new(()));
        let mut collector = collector(&gate, Duration::from_millis(1500));
        collector.collect().await;
        assert_eq!(collector.stalled(), None);

        // Held elsewhere, as the pods' records' lock is while one of them
        // is synced: feosd's runtime moves on.
        let held = gate.clone();
        let (taken, take) = std::sync::mpsc::channel();
        let holder = std::thread::spawn(move || {
            let _held = held.lock().unwrap();
            taken.send(()).unwrap();
            std::thread::sleep(Duration::from_millis(3000));
        });
        take.recv().unwrap();
        collector.collect().await;
        assert_eq!(collector.stalled(), None, "within the limit");
        tokio::time::sleep(Duration::from_millis(1000)).await;
        assert!(collector.stalled().is_some(), "the pods answer no more");

        // Once they answer, without a report that took their answer.
        holder.join().unwrap();
        let deadline = Instant::now() + Duration::from_secs(5);
        while collector.stalled().is_some() {
            assert!(Instant::now() < deadline, "still stalled");
            tokio::time::sleep(Duration::from_millis(50)).await;
        }
    }

    #[tokio::test(flavor = "current_thread")]
    async fn a_runtime_that_does_not_move_past_the_limit_stalls_the_node() {
        let gate = Arc::new(Mutex::new(()));
        let collector = collector(&gate, Duration::from_millis(1500));
        tokio::time::sleep(Duration::from_millis(1100)).await;
        assert_eq!(collector.stalled(), None);
        // The runtime's one thread blocks: its pulse stops.
        std::thread::sleep(Duration::from_millis(2000));
        assert!(collector.stalled().is_some());
        tokio::time::sleep(Duration::from_millis(1100)).await;
        assert_eq!(collector.stalled(), None, "it moves again");
    }

    fn pod(id: &str, state: PodState) -> PodInfo {
        PodInfo {
            pod_id: id.to_string(),
            state: state as i32,
            ..Default::default()
        }
    }

    /// A place whose available bytes are its free ones less a tenth of
    /// its size, the share it keeps free, or 0 if it takes no new pods.
    fn place(name: &str, total_bytes: u64, free_bytes: u64, healthy: bool) -> Place {
        let takes_pods = healthy && name != "root";
        Place {
            name: name.to_string(),
            total_bytes,
            free_bytes,
            pods: 1,
            healthy,
            available_bytes: match takes_pods {
                true => free_bytes.saturating_sub(total_bytes / 10),
                false => 0,
            },
        }
    }

    #[test]
    fn a_node_with_places_reports_what_one_pod_can_get() {
        assert_eq!(places_space(&[]), None, "as before");
        assert_eq!(places_space(&[place("root", 100, 50, true)]), None);
        let places = [
            place("feos-0", 100, 50, true),
            place("feos-1", 100, 70, true),
            place("feos-2", 100, 90, false),
            place("root", 30, 20, true),
        ];
        // The healthy places' sizes; the most one of them gives a pod,
        // not the sum of their free bytes: a disk is on one place.
        assert_eq!(places_space(&places), Some((230, 60)));
        // None takes pods: nothing available.
        let places = [place("feos-0", 100, 50, false), place("root", 30, 20, true)];
        assert_eq!(places_space(&places), Some((30, 0)));
    }

    /// Places of a node of its own.
    struct Placed;

    impl Inventory for Placed {
        fn pods(&self) -> Vec<PodInfo> {
            Vec::new()
        }

        fn installed(&self) -> Installed {
            Installed::default()
        }

        async fn diskd(&self) -> Option<Diskd> {
            None
        }

        fn places(&self) -> Vec<Place> {
            vec![
                place("feos-0", 1 << 40, 1 << 39, true),
                place("feos-1", 1 << 40, 3 << 38, true),
            ]
        }
    }

    #[tokio::test]
    async fn the_report_carries_the_places() {
        let mut collector = Collector::new(Placed, "start", "0.6.0", "", Duration::from_secs(60));
        let report = collector.collect().await;
        assert_eq!(report.places, Placed.places());
        assert_eq!(report.disk_total_bytes, 2 << 40);
        assert_eq!(
            report.disk_available_bytes,
            (3 << 38) - (1 << 40) / 10,
            "feos-1's, less its free share"
        );
    }

    #[test]
    fn the_inventory_hash_covers_the_steady_pods() {
        let a = "3f2c0b8e-1d2a-4c5b-9e7f-0a1b2c3d4e5f";
        let b = "0a6e5b44-7c21-4d0e-8f3a-9b8c7d6e5f40";
        let pods = [
            pod(a, PodState::Running),
            // Upper case is the same ID.
            pod(&b.to_uppercase(), PodState::Suspended),
            pod("11111111-2222-4333-8444-555555555555", PodState::Pending),
            pod("66666666-7777-4888-9999-aaaaaaaaaaaa", PodState::Hibernated),
            pod("bbbbbbbb-cccc-4ddd-8eee-ffffffffffff", PodState::Stopped),
            // A short ID (ADR 0019) is as it is, beside UUIDs.
            pod("k7m2q9x4c1b", PodState::Running),
        ];
        let text = format!(
            "{b} POD_STATE_SUSPENDED\n{a} POD_STATE_RUNNING\nk7m2q9x4c1b POD_STATE_RUNNING\n"
        );
        assert_eq!(inventory_hash(&pods), sha256_hex(text.as_bytes()));
        // The order of the pods does not matter.
        let mut reversed = pods.clone();
        reversed.reverse();
        assert_eq!(inventory_hash(&reversed), inventory_hash(&pods));
        // No steady pods: the hash of nothing.
        assert_eq!(
            inventory_hash(&pods[2..5]),
            "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
        );
        assert_eq!(
            count(&pods),
            Counts {
                pending: 1,
                running: 2,
                suspended: 1,
                other: 2
            }
        );
    }

    #[test]
    fn proc_is_parsed() {
        let cpuinfo_text = "processor\t: 0\nvendor_id\t: GenuineIntel\nmodel name\t: Intel(R) Xeon(R) Gold 6338 CPU @ 2.00GHz\nflags\t\t: fpu vme\n\nprocessor\t: 1\nmodel name\t: Intel(R) Xeon(R) Gold 6338 CPU @ 2.00GHz\n";
        assert_eq!(
            cpuinfo(cpuinfo_text),
            ("Intel(R) Xeon(R) Gold 6338 CPU @ 2.00GHz".to_string(), 2)
        );
        // aarch64 names no model.
        assert_eq!(
            cpuinfo("processor\t: 0\nBogoMIPS\t: 50.00\nCPU implementer\t: 0x41\n"),
            (String::new(), 1)
        );
        assert_eq!(loadavg("0.52 0.58 0.59 1/1234 56789\n"), 0.52);
        assert_eq!(loadavg(""), 0.0);
        let meminfo_text = "MemTotal:       16303428 kB\nMemFree:         1234567 kB\nMemAvailable:   12000000 kB\nBuffers:          100 kB\n";
        assert_eq!(meminfo(meminfo_text), (16303428 * 1024, 12000000 * 1024));
        assert_eq!(meminfo("MemTotal: x kB\n"), (0, 0));
    }
}
