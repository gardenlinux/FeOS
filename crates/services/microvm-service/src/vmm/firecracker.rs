// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

//! VMs as Firecracker processes. Each VM has a directory of its own, the
//! chroot of its jail (see `jail`):
//!
//! - `config.json`: its Firecracker configuration, written at creation
//! - `metadata.json`: what its metadata service serves the guest, written
//!   at creation, if it has one
//! - `fc.sock`: Firecracker's API socket
//! - `v.sock`: the host end of the guest's vsock device
//! - `console.in`: a FIFO, the serial console's input (Firecracker's stdin)
//! - `serial.log`: the serial console's output since the last boot
//!   (Firecracker's stdout)
//! - `vmm.log`: Firecracker's own log
//! - `firecracker.pid`, `firecracker` and `dev/`: the jailer's
//! - `vmlinuz`, `initramfs`: the guest's files, linked in
//! - `data`: the data disk, a device node of the VM's own or a file
//!   linked in
//! - `volume0`, `volume1`, ...: the pod's volumes, the same way
//! - `snapshot/`: the snapshot of a suspended VM (see `snapshot`)
//! - `memory.sock`: where a userfaultfd handler serves the memory of a
//!   snapshot written elsewhere
//!
//! Creating a VM writes its configuration. Starting it starts a Firecracker
//! process that boots it at once. The process ends when the guest reboots or
//! shuts down, so every boot is a new process. Suspending a VM writes a
//! snapshot and ends the process; restoring it starts a process that loads
//! the snapshot, and puts the metadata in again, which a snapshot does not
//! hold.
//!
//! A suspend waits `budget::snapshot_timeout` for the snapshot, 120 s and
//! 4 s per GiB of the VM's memory, inside the suspend's whole budget that
//! its caller waits for (`budget`). Firecracker cannot
//! be stopped in the middle of one, and writing the memory of a VM that a
//! userfaultfd handler serves from the object store can take minutes: a
//! snapshot that is late fails its suspend at once, and Firecracker writes
//! on. Its files stay alone meanwhile, and the VM refuses other changes;
//! once Firecracker is done, the VM resumes if it ran and the snapshot is
//! discarded, so that the VM is as the suspend found it. A late snapshot
//! that makes no progress for `LATE_STALL` ends Firecracker, which the
//! health check reports as a crash. A marker in the VM's jail, beside its
//! chroot, keeps the late snapshot across a restart of feosd: the feosd
//! that takes on the VM finishes it (`Hypervisor::adopt`).
//!
//! What removes a VM's files runs on the blocking pool, never on a thread
//! of the runtime: removing a memory file of GiBs takes its time, and one
//! that Firecracker still writes waits in the kernel until Firecracker is
//! done. A runtime thread blocked so stalls the whole runtime when it was
//! the one that drove its timers and its I/O.

use super::{fc_api, installed, jail, snapshot, Hypervisor, VmmError};
use crate::{jail_dir, vm_dir, vsock_path, VmEventWrapper};
use feos_proto::microvm::{
    CreateVmRequest, DeleteVmRequest, DeleteVmResponse, PingVmRequest, PingVmResponse,
    ShutdownVmRequest, ShutdownVmResponse, StartVmRequest, VmConfig, VmState, VmStateChangedEvent,
};
use feos_utils::pod_id::PodId;
use log::{debug, error, info, warn};
use nix::errno::Errno;
use nix::sys::signal::{kill, Signal};
use nix::sys::stat::Mode;
use nix::sys::wait::{waitpid, WaitStatus};
use nix::unistd::{self, Pid};
use serde_json::{json, Value};
use std::collections::{HashMap, HashSet};
use std::ffi::OsString;
use std::future::Future;
use std::io::{self, SeekFrom};
use std::os::unix::process::CommandExt;
use std::path::{Path, PathBuf};
use std::process::Command;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex, MutexGuard};
use std::time::{Duration, Instant};
use tokio::io::{AsyncReadExt, AsyncSeekExt, AsyncWriteExt, DuplexStream};
use tokio::sync::{broadcast, mpsc, watch};
use tokio::task::JoinHandle;

/// `reboot=k`: a guest that reboots ends Firecracker, which cannot reboot
/// it. The i8042 options let Ctrl-Alt-Del through without probing for a
/// mouse or a multiplexer that Firecracker does not emulate. `quiet`: the
/// kernel writes only its errors to the serial console, each byte of which
/// is an exit to Firecracker that the boot waits for (without it, the
/// kernel's messages were most of its boot); the guest keeps them all in
/// its log, which `StreamKernelLogs` reads.
const BOOT_ARGS: &str =
    "console=ttyS0 reboot=k panic=1 i8042.noaux i8042.nomux i8042.dumbkbd quiet";
/// The guest's vsock CID. The host end is a Unix socket per VM, so all
/// guests can have the same.
const GUEST_CID: u32 = 3;
const DEFAULT_VCPUS: u32 = 1;
const DEFAULT_MEMORY_MIB: u64 = 512;
/// How long Firecracker may take to boot the VM and answer on its socket.
const BOOT_TIMEOUT: Duration = Duration::from_secs(10);
const SHUTDOWN_TIMEOUT: Duration = Duration::from_secs(30);
/// How long loading a snapshot may take. Writing one may take
/// `budget::snapshot_timeout`: a suspend whose snapshot takes longer
/// fails, and Firecracker writes on (see the module's description).
const LOAD_TIMEOUT: Duration = Duration::from_secs(120);
/// How often a late snapshot is looked at, and how long it may make no
/// progress, its memory file not growing, before Firecracker is ended: a
/// VM whose memory does not come is stuck.
const LATE_POLL: Duration = Duration::from_secs(10);
const LATE_STALL: Duration = Duration::from_secs(300);
/// The marker of a late snapshot in the VM's jail: "running" or "paused",
/// as the VM was before its suspend.
const LATE_MARKER: &str = "late-snapshot";
const CTRL_ALT_DEL_REPEAT: Duration = Duration::from_secs(3);
/// How long a killed Firecracker may take to go.
pub(crate) const KILL_TIMEOUT: Duration = Duration::from_secs(5);
const CONSOLE_POLL: Duration = Duration::from_millis(50);
/// How much of Firecracker's log an error carries.
const LOG_TAIL_LINES: usize = 5;
/// Files in the VM's directory, the jail's root.
const CONFIG: &str = "config.json";
const METADATA: &str = "metadata.json";
const API_SOCKET: &str = "fc.sock";
const VSOCK: &str = "v.sock";
const VMM_LOG: &str = "vmm.log";
/// The data disk in the jail.
const DATA_DISK: &str = "data";
/// A volume in the jail, and its drive: `volume<N>`.
const VOLUME_DISK: &str = "volume";

/// Set once this kernel or its seccomp filter refused to start a jailer in
/// a VM's cgroup, which is logged once as a warning, again only for
/// debugging: it refuses every start.
static CLONE_UNSUPPORTED: AtomicBool = AtomicBool::new(false);
/// Set once a jailer could not be started in its VM's cgroup and moved
/// there, for whatever reason.
static JAILER_MOVED: AtomicBool = AtomicBool::new(false);

/// Whether a jailer of this process could not be started in its VM's
/// cgroup and moved there, which takes longer: for the tests, which a
/// slow start would not fail.
pub fn jailer_moved() -> bool {
    JAILER_MOVED.load(Ordering::Relaxed)
}

/// How a VMM process ended: its exit code, 128 + the signal when signalled,
/// or `None` when it was not this process's child and the code is unknown.
type Exit = Option<i32>;
/// `None` while the process runs.
type ExitWatch = watch::Receiver<Option<Exit>>;

pub struct FirecrackerAdapter {
    firecracker: PathBuf,
    jailer: PathBuf,
    /// The exits of the VMM processes this service watches, by VM ID.
    exits: Mutex<HashMap<String, ExitWatch>>,
    /// The jails' user IDs.
    uids: Arc<jail::Uids>,
    /// The VMs whose late snapshot Firecracker writes on: they refuse
    /// other changes until it is done.
    late: Arc<Mutex<HashSet<String>>>,
}

impl FirecrackerAdapter {
    pub fn new(firecracker: PathBuf, jailer: PathBuf) -> Self {
        Self {
            firecracker,
            jailer,
            exits: Mutex::new(HashMap::new()),
            uids: Arc::default(),
            late: Arc::default(),
        }
    }

    fn exits(&self) -> MutexGuard<'_, HashMap<String, ExitWatch>> {
        // Every operation on the map is a single insert, lookup or removal.
        self.exits.lock().unwrap_or_else(|e| e.into_inner())
    }

    /// Waits out a late snapshot in a task of its own, during which the VM
    /// refuses changes.
    fn finish_late(&self, late: LateSnapshot) {
        let mark = self.mark_late(&late.vm_id);
        tokio::spawn(async move {
            let _mark = mark;
            late.wait_out(LATE_POLL, LATE_STALL).await;
        });
    }

    /// Writes the snapshot of the VM that its suspend paused, waiting
    /// `deadline` at most. One that fails is discarded and the VM left as
    /// the suspend found it. One that is late is left to Firecracker,
    /// marked as such, and finished once Firecracker is done
    /// (`LateSnapshot`); the suspend fails as busy at once.
    async fn write_or_leave(&self, paused: &Paused, deadline: Duration) -> Result<(), VmmError> {
        let create = match write_snapshot(&paused.api, deadline).await {
            Written::Answered(Ok(())) => return Ok(()),
            Written::Answered(Err(e)) => {
                paused.undo().await;
                return Err(e);
            }
            Written::Late(create) => create,
        };
        let vm_id = paused.vm_id.as_str();
        // The snapshot's files stay alone while Firecracker writes them,
        // and the VM takes no other change, also from a feosd that starts
        // meanwhile.
        let (marker, state) = (
            paused.marker.clone(),
            if paused.was_running {
                "running\n"
            } else {
                "paused\n"
            },
        );
        if let Err(e) = blocking(move || std::fs::write(marker, state)).await {
            warn!(
                "FirecrackerAdapter ({vm_id}): Failed to mark the snapshot late: {e}; a feosd that \
                 starts before Firecracker is done leaves the VM paused"
            );
        }
        self.finish_late(LateSnapshot {
            vm_id: vm_id.to_string(),
            pid: paused.pid,
            api: paused.api.clone(),
            dir: paused.dir.clone(),
            marker: paused.marker.clone(),
            create,
            exit: paused.exit.clone(),
            resume: paused.was_running,
        });
        let message = format!(
            "the snapshot was not written within {}s: Firecracker writes it on, and the VM {} \
             once it is done",
            deadline.as_secs(),
            if paused.was_running {
                "resumes"
            } else {
                "stays paused"
            }
        );
        warn!("FirecrackerAdapter ({vm_id}): Suspend failed: {message}");
        Err(VmmError::Busy(message))
    }

    /// Takes on the late snapshot that `marker` names, which a feosd before
    /// left to the Firecracker `pid` behind `api`: its request is gone with
    /// that feosd, and Firecracker answers another once it is done. Returns
    /// whether there was one.
    async fn adopt_late(
        &self,
        vm_id: &str,
        pid: i32,
        api: PathBuf,
        dir: PathBuf,
        marker: PathBuf,
        exit: ExitWatch,
    ) -> bool {
        let read = marker.clone();
        let resume = match blocking(move || std::fs::read_to_string(read)).await {
            Ok(state) => state.trim() == "running",
            Err(e) if e.kind() == io::ErrorKind::NotFound => return false,
            Err(e) => {
                warn!(
                    "FirecrackerAdapter ({vm_id}): The late snapshot's marker {}: {e}",
                    marker.display()
                );
                return false;
            }
        };
        info!(
            "FirecrackerAdapter ({vm_id}): A suspend before gave up on its snapshot; the VM \
             refuses changes until Firecracker is done with it"
        );
        let asked = api.clone();
        let create =
            tokio::spawn(async move { fc_api::request_unbounded(&asked, "GET", "/", None).await });
        self.finish_late(LateSnapshot {
            vm_id: vm_id.to_string(),
            pid,
            api,
            dir,
            marker,
            create,
            exit,
            resume,
        });
        true
    }

    /// Marks the VM's snapshot late until the guard goes.
    fn mark_late(&self, vm_id: &str) -> LateMark {
        lock(&self.late).insert(vm_id.to_string());
        LateMark {
            late: self.late.clone(),
            vm_id: vm_id.to_string(),
        }
    }

    /// Watches `pid` until it exits; `started` if this process started it.
    fn watch_process(&self, vm_id: &str, pid: i32, started: bool) -> ExitWatch {
        let (tx, rx) = watch::channel(None);
        tokio::spawn(async move {
            let exit = wait_for_exit(pid, started).await;
            let _ = tx.send(Some(exit));
        });
        self.exits().insert(vm_id.to_string(), rx.clone());
        rx
    }

    /// The exit watch of the VM's VMM process, also for one this service
    /// did not start.
    fn exit_watch(&self, vm_id: &str) -> Result<ExitWatch, VmmError> {
        if let Some(rx) = self.exits().get(vm_id) {
            return Ok(rx.clone());
        }
        match read_pid(vm_id) {
            Some(pid) if self.is_vmm_process(vm_id, pid.into()) => {
                Ok(self.watch_process(vm_id, pid, false))
            }
            _ => Err(VmmError::VmNotFound(vm_id.to_string())),
        }
    }
}

fn lock<T>(mutex: &Mutex<T>) -> MutexGuard<'_, T> {
    mutex.lock().unwrap_or_else(|e| e.into_inner())
}

/// A VM's mark in `FirecrackerAdapter::late`, taken off when it goes.
struct LateMark {
    late: Arc<Mutex<HashSet<String>>>,
    vm_id: String,
}

impl Drop for LateMark {
    fn drop(&mut self) {
        lock(&self.late).remove(&self.vm_id);
    }
}

/// How often a VM's jail that waits for its Firecracker to end says so.
const OUTLIVED_REPORT: Duration = Duration::from_secs(60);

/// Removes what is the VM's outside the jail, and its jail's directory,
/// `jail`, where it was when the VM was deleted: its Firecracker has
/// ended. The jail's user goes back to `uids` once its manifest is gone.
async fn release(vm_id: &str, jail: PathBuf, uids: Arc<jail::Uids>) {
    let id = vm_id.to_string();
    let removed = blocking(move || {
        let uid = jail::release(&id, &jail);
        let removed = std::fs::remove_dir_all(&jail);
        crate::forget_vm_place(&id, &jail);
        if let Some(uid) = uid {
            uids.give_back(uid);
        }
        removed
    })
    .await;
    match removed {
        Ok(()) => info!("FirecrackerAdapter ({vm_id}): Removed the VM directory"),
        Err(e) if e.kind() == io::ErrorKind::NotFound => {}
        Err(e) => warn!("FirecrackerAdapter ({vm_id}): Failed to remove the VM directory: {e}"),
    }
}

/// Runs `then` once the VM's Firecracker, which outlived SIGKILL, ended,
/// and says every `report` that it has not.
async fn once_ended(
    vm_id: &str,
    pid: i64,
    mut exit: ExitWatch,
    report: Duration,
    then: impl Future<Output = ()>,
) {
    let since = tokio::time::Instant::now();
    while tokio::time::timeout(report, exit.wait_for(Option::is_some))
        .await
        .is_err()
    {
        error!(
            "FirecrackerAdapter ({vm_id}): Firecracker (pid {pid}) has not ended {}s after \
             SIGKILL; its cgroup and files stay",
            since.elapsed().as_secs()
        );
    }
    info!(
        "FirecrackerAdapter ({vm_id}): Firecracker (pid {pid}) ended {}s after SIGKILL",
        since.elapsed().as_secs()
    );
    then.await;
}

/// Runs `f` on the blocking pool: what removes or creates a VM's files.
async fn blocking<T: Send + 'static>(
    f: impl FnOnce() -> io::Result<T> + Send + 'static,
) -> io::Result<T> {
    tokio::task::spawn_blocking(f)
        .await
        .unwrap_or_else(|e| Err(io::Error::other(e)))
}

/// What Firecracker did with a snapshot it was asked for.
enum Written {
    /// It answered: the snapshot is written, or it failed. Either way
    /// Firecracker writes nothing more.
    Answered(Result<(), VmmError>),
    /// Not within the deadline. Firecracker writes on; the request answers
    /// once it is done.
    Late(JoinHandle<Result<Option<Value>, VmmError>>),
}

/// Asks the Firecracker behind `api` for a full snapshot and waits at most
/// `deadline` for it. The request runs in a task of its own, which outlives
/// the deadline.
async fn write_snapshot(api: &Path, deadline: Duration) -> Written {
    let api = api.to_path_buf();
    let body = json!({
        "snapshot_type": "Full",
        "snapshot_path": snapshot::JAILED_VMSTATE,
        "mem_file_path": snapshot::JAILED_MEMORY,
    });
    let mut create = tokio::spawn(async move {
        fc_api::request_unbounded(&api, "PUT", "/snapshot/create", Some(&body)).await
    });
    match tokio::time::timeout(deadline, &mut create).await {
        Ok(answer) => Written::Answered(match answer {
            Ok(answer) => answer.map(drop),
            Err(e) => Err(VmmError::Internal(format!("the snapshot's request: {e}"))),
        }),
        Err(_) => Written::Late(create),
    }
}

/// A VM that its suspend paused, with what it takes to write its snapshot
/// or to undo the pause.
struct Paused {
    vm_id: String,
    pid: i32,
    api: PathBuf,
    /// The snapshot's directory.
    dir: PathBuf,
    /// Where the snapshot is marked late.
    marker: PathBuf,
    exit: ExitWatch,
    /// The VM ran before the suspend paused it.
    was_running: bool,
}

impl Paused {
    /// Discards a snapshot that Firecracker answered for, which it writes
    /// no more, and resumes the VM if it ran.
    async fn undo(&self) {
        discard_snapshot(&self.vm_id, &self.dir).await;
        if self.was_running {
            resume_or_end(&self.vm_id, self.pid, &self.api, &self.exit).await;
        }
    }
}

/// Resumes the paused VM behind `api`. One that does not resume is ended,
/// unless its Firecracker ended already: a VM left paused would hold its
/// pod frozen while its record says that it runs. The health check reports
/// the end as a crash.
async fn resume_or_end(vm_id: &str, pid: i32, api: &Path, exit: &ExitWatch) -> bool {
    let body = json!({"state": "Resumed"});
    match fc_api::request(api, "PATCH", "/vm", Some(&body)).await {
        Ok(_) => true,
        Err(e) => {
            if exit.borrow().is_none() {
                warn!(
                    "FirecrackerAdapter ({vm_id}): The VM did not resume ({e}); ending Firecracker \
                     (pid {pid})"
                );
                let _ = kill(Pid::from_raw(pid), Signal::SIGKILL);
            }
            false
        }
    }
}

/// Removes a snapshot that is not kept. What fails is logged: a boot
/// discards what is left.
async fn discard_snapshot(vm_id: &str, dir: &Path) {
    let dir = dir.to_path_buf();
    if let Err(e) = blocking(move || snapshot::remove_dir(&dir)).await {
        warn!("FirecrackerAdapter ({vm_id}): Failed to remove the snapshot: {e}");
    }
}

/// How a late snapshot ended.
#[derive(Debug, PartialEq)]
enum LateEnd {
    /// Firecracker finished it, and the VM runs again, or stays paused as
    /// the suspend found it.
    Finished,
    /// Firecracker finished it, and the VM did not resume: Firecracker was
    /// ended.
    NotResumed,
    /// Firecracker ended before it was done.
    Exited,
    /// It made no progress: Firecracker was ended.
    Stalled,
}

/// A snapshot that its suspend gave up on, which Firecracker writes on.
struct LateSnapshot {
    vm_id: String,
    pid: i32,
    api: PathBuf,
    /// The snapshot's directory, with its memory file.
    dir: PathBuf,
    /// Its marker, removed once the snapshot is discarded.
    marker: PathBuf,
    /// A request that answers once Firecracker is done: the snapshot's, or
    /// a `GET /` of a feosd that took the VM on.
    create: JoinHandle<Result<Option<Value>, VmmError>>,
    exit: ExitWatch,
    /// The VM ran before the suspend paused it.
    resume: bool,
}

impl LateSnapshot {
    /// Waits until Firecracker is done with the snapshot, then leaves the
    /// VM as the suspend found it and discards the snapshot. A snapshot
    /// whose memory file does not grow for `stall`, looked at every `poll`,
    /// ends Firecracker.
    async fn wait_out(mut self, poll: Duration, stall: Duration) -> LateEnd {
        let vm_id = self.vm_id.clone();
        let started = tokio::time::Instant::now();
        let progress = stalled(self.dir.join("memory"), poll, stall);
        // Firecracker's answer, or how it ended without one.
        let answer = tokio::select! {
            answer = &mut self.create => Ok(answer),
            _ = self.exit.wait_for(Option::is_some) => Err(LateEnd::Exited),
            () = progress => Err(LateEnd::Stalled),
        };
        let end = match answer {
            Ok(answer) => {
                // A VM that runs again, which a feosd before resumed.
                let running = matches!(&answer, Ok(Ok(Some(info))) if info["state"] == "Running");
                let how = match answer {
                    Ok(Ok(_)) => "written".to_string(),
                    Ok(Err(e)) => format!("failed: {e}"),
                    Err(e) => format!("lost: {e}"),
                };
                info!(
                    "FirecrackerAdapter ({vm_id}): Firecracker finished the late snapshot {}s \
                     after its suspend gave up ({how}); it is discarded",
                    started.elapsed().as_secs()
                );
                if !self.resume
                    || running
                    || resume_or_end(&vm_id, self.pid, &self.api, &self.exit).await
                {
                    LateEnd::Finished
                } else {
                    LateEnd::NotResumed
                }
            }
            Err(LateEnd::Stalled) => {
                warn!(
                    "FirecrackerAdapter ({vm_id}): The late snapshot made no progress for {}s; \
                     ending Firecracker (pid {})",
                    stall.as_secs(),
                    self.pid
                );
                if self.exit.borrow().is_none() {
                    let _ = kill(Pid::from_raw(self.pid), Signal::SIGKILL);
                }
                LateEnd::Stalled
            }
            Err(end) => {
                info!(
                    "FirecrackerAdapter ({vm_id}): Firecracker ended before the late snapshot \
                     was done"
                );
                end
            }
        };
        // Firecracker writes no more once it answered; once it is ended,
        // when it is gone.
        if end != LateEnd::Finished
            && tokio::time::timeout(KILL_TIMEOUT, self.exit.wait_for(Option::is_some))
                .await
                .is_err()
        {
            warn!(
                "FirecrackerAdapter ({vm_id}): Firecracker (pid {}) outlived SIGKILL",
                self.pid
            );
        }
        discard_snapshot(&vm_id, &self.dir).await;
        let marker = self.marker.clone();
        match blocking(move || std::fs::remove_file(marker)).await {
            Err(e) if e.kind() != io::ErrorKind::NotFound => warn!(
                "FirecrackerAdapter ({vm_id}): Failed to remove the late snapshot's marker: {e}"
            ),
            _ => {}
        }
        end
    }
}

/// Resolves once the file at `memory` has not grown for `stall`, looked at
/// every `poll`: what it takes on disk grows while Firecracker writes it.
async fn stalled(memory: PathBuf, poll: Duration, stall: Duration) {
    let mut last = None;
    let mut since = tokio::time::Instant::now();
    loop {
        tokio::time::sleep(poll).await;
        let path = memory.clone();
        let size = blocking(move || snapshot::disk_usage(&path)).await.ok();
        if size != last {
            last = size;
            since = tokio::time::Instant::now();
        } else if since.elapsed() >= stall {
            return;
        }
    }
}

async fn wait_for_exit(pid: i32, started: bool) -> Exit {
    if feos_utils::reaper::is_running() && is_child(pid) {
        // The reaper owns waitpid in this process.
        return Some(feos_utils::reaper::wait_for_exit(pid).await);
    }
    if started {
        return tokio::task::spawn_blocking(move || loop {
            match waitpid(Pid::from_raw(pid), None) {
                Err(Errno::EINTR) => continue,
                waited => return waited,
            }
        })
        .await
        .ok()
        .and_then(Result::ok)
        .map(exit_code);
    }
    // Started before this service: not a child it can wait for.
    while process_exists(pid) {
        tokio::time::sleep(Duration::from_millis(500)).await;
    }
    None
}

fn exit_code(status: WaitStatus) -> i32 {
    match status {
        WaitStatus::Exited(_, code) => code,
        WaitStatus::Signaled(_, signal, _) => 128 + signal as i32,
        _ => -1,
    }
}

fn process_exists(pid: i32) -> bool {
    kill(Pid::from_raw(pid), None).is_ok()
}

/// Whether `pid` is a child of this process.
fn is_child(pid: i32) -> bool {
    let Ok(stat) = std::fs::read_to_string(format!("/proc/{pid}/stat")) else {
        return false;
    };
    // "pid (comm) state ppid ...": comm may hold spaces and parentheses.
    stat.rsplit_once(')')
        .and_then(|(_, rest)| rest.split_whitespace().nth(1))
        .and_then(|ppid| ppid.parse::<u32>().ok())
        == Some(std::process::id())
}

fn api_socket(vm_id: &str) -> PathBuf {
    vm_dir(vm_id).join(API_SOCKET)
}

fn late_marker(vm_id: &str) -> PathBuf {
    jail_dir(vm_id).join(LATE_MARKER)
}

fn read_pid(vm_id: &str) -> Option<i32> {
    std::fs::read_to_string(vm_dir(vm_id).join("firecracker.pid"))
        .ok()?
        .trim()
        .parse()
        .ok()
}

/// The last lines of Firecracker's log from `offset` on.
fn log_tail(path: &Path, offset: u64) -> String {
    let log = std::fs::read(path).unwrap_or_default();
    let log = String::from_utf8_lossy(log.get(offset as usize..).unwrap_or_default());
    let lines: Vec<&str> = log.lines().collect();
    lines[lines.len().saturating_sub(LOG_TAIL_LINES)..].join("\n")
}

/// The Firecracker configuration of a microVM, with the paths Firecracker
/// sees in its jail, and the files to link into the jail. The guest's
/// directory carries the kernel and its initramfs.
fn firecracker_config(
    config: &VmConfig,
    image: &Path,
) -> Result<(Value, Vec<jail::Link>), VmmError> {
    let kernel = image.join("vmlinuz");
    if !kernel.exists() {
        return Err(VmmError::InvalidConfig(format!(
            "{} has no kernel",
            image.display()
        )));
    }
    let mut links = Vec::new();
    let mut link = |source: PathBuf, name: String, disk: bool| {
        let link = jail::Link { source, name, disk };
        let jailed = link.jailed();
        links.push(link);
        jailed
    };
    let mut boot_source = json!({
        "kernel_image_path": link(kernel, "vmlinuz".to_string(), false),
        "boot_args": BOOT_ARGS,
    });
    let initramfs = image.join("initramfs");
    if initramfs.exists() {
        boot_source["initrd_path"] = json!(link(initramfs, "initramfs".to_string(), false));
    }

    let mut interfaces = Vec::new();
    for (index, nic) in config.net.iter().enumerate() {
        let tap = nic
            .tap
            .as_ref()
            .filter(|tap| !tap.tap_name.is_empty())
            .ok_or_else(|| {
                VmmError::InvalidConfig("a network interface needs a TAP device".to_string())
            })?;
        let id = match nic.device_id.as_str() {
            "" => format!("eth{index}"),
            id => id.to_string(),
        };
        let mut interface = json!({"iface_id": id, "host_dev_name": tap.tap_name});
        if !nic.mac_address.is_empty() {
            interface["guest_mac"] = json!(nic.mac_address);
        }
        interfaces.push(interface);
    }

    // A writeback cache, so that the guest's flushes reach the device: a
    // pod's disk is written back to its top in diskd only then.
    let mut drives = Vec::new();
    let mut drive = |id: String, path: &str| {
        drives.push(json!({
            "drive_id": id,
            "path_on_host": link(PathBuf::from(path), id.clone(), true),
            "is_root_device": false,
            "is_read_only": false,
            "cache_type": "Writeback",
        }));
    };
    if let Some(disk) = config
        .data_disk
        .as_ref()
        .filter(|disk| !disk.path.is_empty())
    {
        drive(DATA_DISK.to_string(), &disk.path);
    }
    // Firecracker attaches the drives in this order, and the guest tells
    // the volumes apart by it (ADR 0016).
    for (index, volume) in config.volumes.iter().enumerate() {
        if volume.path.is_empty() {
            return Err(VmmError::InvalidConfig(format!(
                "volume {index} has no disk"
            )));
        }
        drive(format!("{VOLUME_DISK}{index}"), &volume.path);
    }

    let (vcpus, memory_mib) = machine_size(config);
    let machine = json!({"vcpu_count": vcpus, "mem_size_mib": memory_mib});

    let mut fc = json!({
        "boot-source": boot_source,
        "drives": drives,
        "network-interfaces": interfaces,
        "machine-config": machine,
        "vsock": {"guest_cid": GUEST_CID, "uds_path": format!("/{VSOCK}")},
    });
    if let Some(balloon) = config.memory.and_then(|memory| memory.balloon) {
        fc["balloon"] = json!({
            "amount_mib": balloon.amount_mib,
            "deflate_on_oom": balloon.deflate_on_oom,
            "free_page_reporting": balloon.free_page_reporting,
            "stats_polling_interval_s": balloon.stats_interval_s,
        });
    }
    // Version 2 answers a request only with a session token, which takes a
    // PUT: a GET that the guest's code is tricked into sending gets
    // nothing (ADR 0010).
    if !config.metadata_json.is_empty()
        && let Some(interface) = fc["network-interfaces"][0]["iface_id"].as_str()
    {
        fc["mmds-config"] = json!({
            "version": "V2",
            "network_interfaces": [interface],
            "ipv4_address": super::METADATA_ADDRESS.to_string(),
        });
    }
    Ok((fc, links))
}

/// The VM's vCPUs and its memory in MiB.
fn machine_size(config: &VmConfig) -> (u32, u64) {
    let vcpus = config
        .cpus
        .map(|cpus| cpus.vcpu_count)
        .filter(|&n| n > 0)
        .unwrap_or(DEFAULT_VCPUS);
    let memory_mib = config
        .memory
        .map(|memory| memory.size_mib)
        .filter(|&n| n > 0)
        .unwrap_or(DEFAULT_MEMORY_MIB);
    (vcpus, memory_mib)
}

/// The TAP devices of a VM.
fn tap_names(config: &VmConfig) -> Vec<String> {
    config
        .net
        .iter()
        .filter_map(|nic| nic.tap.as_ref().map(|tap| tap.tap_name.clone()))
        .collect()
}

/// Where `name` is: a path, or an executable in $PATH.
fn find_executable(name: &Path) -> PathBuf {
    if name.components().count() > 1 {
        return name.to_path_buf();
    }
    std::env::var_os("PATH")
        .and_then(|path| {
            std::env::split_paths(&path)
                .map(|dir| dir.join(name))
                .find(|candidate| candidate.is_file())
        })
        .unwrap_or_else(|| name.to_path_buf())
}

fn internal(what: &str) -> impl FnOnce(io::Error) -> VmmError + '_ {
    move |e| VmmError::Internal(format!("{what}: {e}"))
}

/// Puts the VM's metadata into the store of its Firecracker, if it has
/// any.
async fn put_metadata(vm_id: &str, api: &Path) -> Result<(), VmmError> {
    let metadata = match std::fs::read(vm_dir(vm_id).join(METADATA)) {
        Ok(metadata) => metadata,
        Err(e) if e.kind() == io::ErrorKind::NotFound => return Ok(()),
        Err(e) => return Err(internal("read the metadata")(e)),
    };
    let metadata: Value = serde_json::from_slice(&metadata)
        .map_err(|e| VmmError::Internal(format!("read the metadata: {e}")))?;
    fc_api::request(api, "PUT", "/mmds", Some(&metadata))
        .await
        .map(drop)
}

async fn firecracker_version(api: &Path) -> Result<String, VmmError> {
    let version = fc_api::request(api, "GET", "/version", None)
        .await?
        .unwrap_or_default();
    Ok(version["firecracker_version"]
        .as_str()
        .unwrap_or_default()
        .to_string())
}

/// A Firecracker process this adapter just started.
struct Spawned {
    pid: i32,
    exit: ExitWatch,
    log: PathBuf,
    log_offset: u64,
}

impl Spawned {
    /// Waits for `ready`. Kills the process if it does not get there in
    /// time, and reports from its log if it ends instead.
    async fn wait(&mut self, ready: impl Future<Output = ()>, what: &str) -> Result<(), VmmError> {
        tokio::select! {
            result = tokio::time::timeout(BOOT_TIMEOUT, ready) => {
                if result.is_err() {
                    let _ = kill(Pid::from_raw(self.pid), Signal::SIGKILL);
                    return Err(VmmError::ProcessSpawnFailed(format!(
                        "Firecracker did not {what} within {}s: {}",
                        BOOT_TIMEOUT.as_secs(),
                        log_tail(&self.log, self.log_offset)
                    )));
                }
            }
            _ = self.exit.wait_for(Option::is_some) => {
                return Err(VmmError::ProcessSpawnFailed(format!(
                    "Firecracker exited: {}",
                    log_tail(&self.log, self.log_offset)
                )));
            }
        }
        Ok(())
    }
}

impl FirecrackerAdapter {
    /// The Firecracker a boot runs: the newest installed, or the one in
    /// $PATH where none is.
    fn vmm_for_boot(&self) -> jail::Vmm {
        match installed::newest_firecracker() {
            Some(dir) => jail::Vmm {
                firecracker: dir.join(crate::FIRECRACKER_BIN),
                jailer: dir.join(crate::JAILER_BIN),
            },
            None => jail::Vmm {
                firecracker: find_executable(&self.firecracker),
                jailer: find_executable(&self.jailer),
            },
        }
    }

    /// Starts Firecracker for the VM. With a configuration file it boots
    /// the VM at once; without one it waits for calls on its API.
    fn spawn(
        &self,
        vm_id: &str,
        vmm: &jail::Vmm,
        config: Option<&str>,
    ) -> Result<Spawned, VmmError> {
        let dir = vm_dir(vm_id);
        jail::prepare(vm_id).map_err(internal("prepare the jail"))?;
        let manifest = jail::Manifest::load(vm_id).map_err(internal("read the jail's manifest"))?;
        jail::prepare_cgroup(vm_id, manifest.cpu_weight)
            .map_err(internal("prepare the VM's cgroup"))?;
        let uid = manifest.uid.to_string();
        // Firecracker binds both sockets and fails if they exist.
        let api = api_socket(vm_id);
        for socket in [&api, &vsock_path(vm_id)] {
            match std::fs::remove_file(socket) {
                Ok(()) => {}
                Err(e) if e.kind() == io::ErrorKind::NotFound => {}
                Err(e) => return Err(internal("remove a stale socket")(e)),
            }
        }

        // Firecracker's stdin is the console's input, its stdout the
        // console's output. Holding the FIFO open for reading and writing,
        // it never sees an end of input.
        let console_in = std::fs::OpenOptions::new()
            .read(true)
            .write(true)
            .open(dir.join("console.in"))
            .map_err(internal("open the console FIFO"))?;
        // A boot starts the console's output over; a restored guest goes on.
        let serial_path = dir.join("serial.log");
        let serial = match config {
            Some(_) => std::fs::File::create(&serial_path),
            None => std::fs::OpenOptions::new()
                .create(true)
                .append(true)
                .open(&serial_path),
        }
        .map_err(internal("open the serial log"))?;
        let vmm_log_path = dir.join(VMM_LOG);
        let vmm_log = std::fs::OpenOptions::new()
            .create(true)
            .append(true)
            .open(&vmm_log_path)
            .map_err(internal("open the VMM log"))?;
        let log_offset = vmm_log.metadata().map(|m| m.len()).unwrap_or(0);

        // The jailer becomes Firecracker: the same process, with the same
        // standard streams. It passes the ID on.
        let mut jailer: Vec<OsString> = ["--id", vm_id, "--exec-file"].map(OsString::from).into();
        jailer.push(vmm.firecracker.clone().into());
        // The chroot base of the VM's place (ADR 0074).
        jailer.extend(["--uid", &uid, "--gid", &uid, "--chroot-base-dir"].map(OsString::from));
        jailer.push(crate::vms_dir(vm_id).into());
        let mut firecracker: Vec<OsString> =
            vec!["--api-sock".into(), format!("/{API_SOCKET}").into()];
        if let Some(config) = config {
            firecracker.extend(["--config-file", config].map(OsString::from));
            // The metadata is in the store before the guest boots.
            if dir.join(METADATA).exists() {
                firecracker.extend(["--metadata".into(), format!("/{METADATA}").into()]);
            }
        }
        firecracker.extend(["--log-path".into(), format!("/{VMM_LOG}").into()]);

        // Made in the VM's cgroup, the jailer is given none: moving into it
        // again would wait for an RCU grace period, as moving there does.
        // Where it cannot be made there, it moves.
        let mut spawned = None;
        if manifest.cpu_weight > 0 {
            let args = [jailer.clone(), vec!["--".into()], firecracker.clone()].concat();
            let cgroup = jail::cgroup(vm_id);
            match jail::spawn_in_cgroup(
                &vmm.jailer,
                &args,
                Some(&cgroup),
                [&console_in, &serial, &vmm_log],
            ) {
                Ok(pid) => spawned = Some(pid),
                Err(jail::Spawn::Exec(e)) => {
                    return Err(VmmError::ProcessSpawnFailed(format!(
                        "{}: {e}",
                        vmm.jailer.display()
                    )))
                }
                Err(jail::Spawn::Unsupported(e)) => {
                    JAILER_MOVED.store(true, Ordering::Relaxed);
                    if CLONE_UNSUPPORTED.swap(true, Ordering::Relaxed) {
                        debug!("FirecrackerAdapter ({vm_id}): The jailer cannot start in the VM's cgroup, and moves there: {e}");
                    } else {
                        warn!("FirecrackerAdapter ({vm_id}): The jailer cannot start in the VM's cgroup, and moves there, which takes longer: {e}");
                    }
                }
                // Not this kernel's refusal: told every time.
                Err(jail::Spawn::Refused(e)) => {
                    JAILER_MOVED.store(true, Ordering::Relaxed);
                    warn!("FirecrackerAdapter ({vm_id}): The jailer did not start in the VM's cgroup, and moves there: {e}");
                }
            }
        }
        let pid = match spawned {
            Some(pid) => pid,
            None => {
                let mut command = Command::new(&vmm.jailer);
                command
                    .args(&jailer)
                    // With no --cgroup values, the jailer moves into this
                    // cgroup and changes nothing else.
                    .args(["--cgroup-version", "2"])
                    .arg("--parent-cgroup")
                    .arg(jail::jailer_cgroup(vm_id))
                    .arg("--")
                    .args(&firecracker)
                    .stdin(console_in)
                    .stdout(serial)
                    .stderr(vmm_log);
                // SAFETY: setsid is async-signal-safe, and so is the closure: nix's
                // conversion of its Errno into an io::Error allocates nothing, where
                // io::Error::other would allocate in the forked child, whose
                // allocator lock another thread may have held. Its own session keeps
                // the VMM away from signals for this process's terminal.
                unsafe {
                    command.pre_exec(|| {
                        unistd::setsid()?;
                        Ok(())
                    });
                }
                // A std child: in FeOS the reaper owns waitpid, and a tokio child
                // would race it.
                let fork = feos_utils::fork_gate::forking();
                let spawned = command.spawn();
                drop(fork);
                let child = spawned.map_err(|e| {
                    VmmError::ProcessSpawnFailed(format!("{}: {e}", vmm.jailer.display()))
                })?;
                // The jailer records the pid in the jail.
                child.id() as i32
            }
        };
        let exit = self.watch_process(vm_id, pid, true);
        let cgroup = match spawned {
            Some(_) => " in its cgroup",
            None => ", which moves into its cgroup",
        };
        info!("FirecrackerAdapter ({vm_id}): Started Firecracker (pid {pid}){cgroup}");
        Ok(Spawned {
            pid,
            exit,
            log: vmm_log_path,
            log_offset,
        })
    }

    /// Ends a process that did not get the VM running.
    async fn discard(&self, vm_id: &str, vmm: &mut Spawned) {
        self.exits().remove(vm_id);
        let _ = kill(Pid::from_raw(vmm.pid), Signal::SIGKILL);
        let _ = tokio::time::timeout(KILL_TIMEOUT, vmm.exit.wait_for(Option::is_some)).await;
        let _ = std::fs::remove_file(vm_dir(vm_id).join("firecracker.pid"));
    }

    /// Makes the VM's directory and writes what its boot reads: the jail's
    /// manifest, with a user of the VM's own, Firecracker's configuration,
    /// the metadata and the console's FIFO. On the blocking pool.
    fn write_vm(
        vm_id: &str,
        config: VmConfig,
        image_dir: PathBuf,
        uids: &jail::Uids,
    ) -> Result<(), VmmError> {
        let (fc_config, links) = firecracker_config(&config, &image_dir)?;

        let dir = vm_dir(vm_id);
        std::fs::create_dir_all(&dir).map_err(internal("create the VM directory"))?;
        let (vcpus, _) = machine_size(&config);
        let manifest = jail::Manifest {
            uid: uids.allocate().map_err(internal("allocate a user ID"))?,
            vmm: None,
            cpu_weight: jail::cpu_weight(vcpus),
            links,
            taps: tap_names(&config),
            created_taps: Vec::new(),
        };
        if let Err(e) = manifest.save(vm_id) {
            // No jail has the user.
            uids.give_back(manifest.uid);
            return Err(internal("write the jail's manifest")(e));
        }
        let fc_config = serde_json::to_vec_pretty(&fc_config)
            .map_err(|e| VmmError::Internal(format!("serialize the configuration: {e}")))?;
        std::fs::write(dir.join(CONFIG), fc_config).map_err(internal("write the configuration"))?;
        let metadata = dir.join(METADATA);
        if config.metadata_json.is_empty() {
            match std::fs::remove_file(&metadata) {
                Ok(()) => {}
                Err(e) if e.kind() == io::ErrorKind::NotFound => {}
                Err(e) => return Err(internal("remove the old metadata")(e)),
            }
        } else {
            std::fs::write(&metadata, &config.metadata_json)
                .map_err(internal("write the metadata"))?;
        }
        match unistd::mkfifo(&dir.join("console.in"), Mode::S_IRUSR | Mode::S_IWUSR) {
            Ok(()) | Err(nix::Error::EEXIST) => {}
            Err(e) => return Err(VmmError::Internal(format!("create the console FIFO: {e}"))),
        }
        info!(
            "FirecrackerAdapter ({vm_id}): Configuration written to {}",
            dir.display()
        );
        Ok(())
    }
}

#[tonic::async_trait]
impl Hypervisor for FirecrackerAdapter {
    async fn create_vm(
        &self,
        vm_id: &str,
        req: CreateVmRequest,
        image_dir: PathBuf,
    ) -> Result<Option<i64>, VmmError> {
        let config = req
            .config
            .ok_or_else(|| VmmError::InvalidConfig("VmConfig is required".to_string()))?;
        // Files only, which a disk that writes much back may hold up.
        let (id, uids) = (vm_id.to_string(), self.uids.clone());
        tokio::task::spawn_blocking(move || Self::write_vm(&id, config, image_dir, &uids))
            .await
            .unwrap_or_else(|e| Err(VmmError::Internal(format!("create the VM: {e}"))))?;
        // Firecracker starts with the boot.
        Ok(None)
    }

    async fn start_vm(&self, req: StartVmRequest) -> Result<i64, VmmError> {
        let vm_id = req.vm_id.as_str();
        if !vm_dir(vm_id).join(CONFIG).exists() {
            return Err(VmmError::VmNotFound(vm_id.to_string()));
        }
        // A cold boot: the memory in a snapshot is gone for good.
        let id = vm_id.to_string();
        blocking(move || snapshot::remove(&id))
            .await
            .map_err(internal("remove the snapshot"))?;

        // The newest Firecracker, which a snapshot of this boot needs again.
        let booted = self.vmm_for_boot();
        let mut manifest =
            jail::Manifest::load(vm_id).map_err(internal("read the jail's manifest"))?;
        manifest.vmm = Some(booted.clone());
        manifest
            .save(vm_id)
            .map_err(internal("write the jail's manifest"))?;
        info!(
            "FirecrackerAdapter ({vm_id}): Booting with {}",
            booted.firecracker.display()
        );
        let spawned = Instant::now();
        let mut vmm = self.spawn(vm_id, &booted, Some(&format!("/{CONFIG}")))?;
        let api = api_socket(vm_id);
        let booted = async {
            loop {
                if let Ok(Some(info)) = fc_api::request(&api, "GET", "/", None).await
                    && info["state"] == "Running"
                {
                    return;
                }
                tokio::time::sleep(Duration::from_millis(20)).await;
            }
        };
        vmm.wait(booted, "boot the VM").await?;
        // The jailer's start, Firecracker's configuration and its load of
        // the kernel, as the next poll saw them.
        info!(
            "FirecrackerAdapter ({vm_id}): The VM runs, {} ms after the jailer's start",
            spawned.elapsed().as_millis()
        );
        Ok(vmm.pid.into())
    }

    async fn suspend_vm(
        &self,
        vm_id: &str,
        settle_free_pages: bool,
        snapshot_timeout: Duration,
    ) -> Result<u64, VmmError> {
        self.check_free(vm_id)?;
        let pid = read_pid(vm_id)
            .filter(|&pid| self.is_vmm_process(vm_id, pid.into()))
            .ok_or_else(|| VmmError::VmNotFound(vm_id.to_string()))?;
        let mut exit = self.exit_watch(vm_id)?;
        let api = api_socket(vm_id);
        if settle_free_pages {
            snapshot::settle_free_pages(pid).await;
        }

        let state = fc_api::request(&api, "GET", "/", None)
            .await?
            .unwrap_or_default();
        let was_running = state["state"] == "Running";
        if was_running {
            let body = json!({"state": "Paused"});
            fc_api::request(&api, "PATCH", "/vm", Some(&body)).await?;
        }
        let paused = Paused {
            vm_id: vm_id.to_string(),
            pid,
            api: api.clone(),
            dir: snapshot::dir(vm_id),
            marker: late_marker(vm_id),
            exit: exit.clone(),
            was_running,
        };
        let prepared = {
            let id = vm_id.to_string();
            tokio::task::spawn_blocking(move || {
                snapshot::remove(&id).map_err(internal("remove the old snapshot"))?;
                std::fs::create_dir_all(snapshot::dir(&id))
                    .map_err(internal("create the snapshot directory"))?;
                jail::give(&id, &snapshot::dir(&id))
                    .map_err(internal("hand the snapshot directory to the VM"))
            })
            .await
            .unwrap_or_else(|e| {
                Err(VmmError::Internal(format!(
                    "ready the snapshot directory: {e}"
                )))
            })
        };
        if let Err(e) = prepared {
            paused.undo().await;
            return Err(e);
        }
        self.write_or_leave(&paused, snapshot_timeout).await?;
        let recorded = async {
            snapshot::Host::this(&firecracker_version(&api).await?)
                .save(vm_id)
                .map_err(internal("record the host"))
        }
        .await;
        if let Err(e) = recorded {
            paused.undo().await;
            return Err(e);
        }

        // An end, not a crash: the health check of this process must not
        // report it.
        self.exits().remove(vm_id);
        let _ = kill(Pid::from_raw(pid), Signal::SIGKILL);
        if tokio::time::timeout(KILL_TIMEOUT, exit.wait_for(Option::is_some))
            .await
            .is_err()
        {
            warn!("FirecrackerAdapter ({vm_id}): Firecracker (pid {pid}) outlived SIGKILL");
        }
        let _ = std::fs::remove_file(vm_dir(vm_id).join("firecracker.pid"));

        let memory = snapshot::memory(vm_id);
        let punched = {
            let memory = memory.clone();
            tokio::task::spawn_blocking(move || snapshot::punch_zero_pages(&memory)).await
        };
        match punched {
            Ok(Ok(bytes)) => info!(
                "FirecrackerAdapter ({vm_id}): Suspended; {} MiB of zeroes punched out of the memory",
                bytes >> 20
            ),
            Ok(Err(e)) => warn!("FirecrackerAdapter ({vm_id}): Failed to punch holes: {e}"),
            Err(e) => warn!("FirecrackerAdapter ({vm_id}): Failed to punch holes: {e}"),
        }
        snapshot::disk_usage(&memory).map_err(internal("measure the snapshot"))
    }

    async fn restore_vm(
        &self,
        vm_id: &str,
        remote: Option<snapshot::Remote>,
    ) -> Result<i64, VmmError> {
        // A local snapshot's memory is a file; a remote one's is served
        // on a socket in the VM's directory.
        let memory_backend = match &remote {
            None if !snapshot::exists(vm_id) => {
                return Err(VmmError::SnapshotUnusable(
                    "the VM has no snapshot".to_string(),
                ));
            }
            None => json!({"backend_type": "File", "backend_path": snapshot::JAILED_MEMORY}),
            Some(remote) => {
                // It removes an old snapshot, whose memory file may be GiBs,
                // and may copy the vmstate: on the blocking pool.
                let (id, received) = (vm_id.to_string(), remote.clone());
                blocking(move || snapshot::receive(&id, &received))
                    .await
                    .map_err(internal("take the snapshot in"))?;
                json!({"backend_type": "Uffd", "backend_path": format!("/{}", snapshot::MEMORY_SOCKET)})
            }
        };
        let saved = snapshot::Host::load(vm_id)
            .map_err(|e| VmmError::SnapshotUnusable(format!("host record: {e}")))?;

        // The Firecracker that wrote the snapshot: the one this VM booted
        // with, or for a remote one the installed one of its version,
        // which the VM keeps from now on.
        let recorded = match &remote {
            None => jail::Manifest::load(vm_id)
                .map_err(internal("read the jail's manifest"))?
                .vmm
                .unwrap_or_else(|| self.vmm_for_boot()),
            Some(_) => {
                let dir = installed::firecracker(&saved.firecracker_version).ok_or_else(|| {
                    VmmError::SnapshotUnusable(format!(
                        "the snapshot is from Firecracker {:?}, which is not installed",
                        saved.firecracker_version
                    ))
                })?;
                let vmm = jail::Vmm {
                    firecracker: dir.join(crate::FIRECRACKER_BIN),
                    jailer: dir.join(crate::JAILER_BIN),
                };
                let mut manifest =
                    jail::Manifest::load(vm_id).map_err(internal("read the jail's manifest"))?;
                manifest.vmm = Some(vmm.clone());
                manifest
                    .save(vm_id)
                    .map_err(internal("write the jail's manifest"))?;
                vmm
            }
        };
        for binary in [&recorded.firecracker, &recorded.jailer] {
            if !binary.is_file() {
                return Err(VmmError::SnapshotUnusable(format!(
                    "{} wrote the snapshot and is not installed any more",
                    binary.display()
                )));
            }
        }
        let mut vmm = self.spawn(vm_id, &recorded, None)?;
        let api = api_socket(vm_id);
        let listening = async {
            while fc_api::request(&api, "GET", "/", None).await.is_err() {
                tokio::time::sleep(Duration::from_millis(20)).await;
            }
        };
        vmm.wait(listening, "answer on its API").await?;

        let loaded = async {
            let host = snapshot::Host::this(&firecracker_version(&api).await?);
            if let Some(why) = saved.mismatch(&host) {
                return Err(VmmError::SnapshotUnusable(why));
            }
            // The vCPUs start only once the load worked, so that a failure
            // up to here leaves the snapshot good.
            let body = json!({
                "snapshot_path": snapshot::JAILED_VMSTATE,
                "mem_backend": memory_backend,
                "resume_vm": false,
            });
            fc_api::request_within(&api, "PUT", "/snapshot/load", Some(&body), LOAD_TIMEOUT)
                .await
                .map(drop)
        }
        .await;
        if let Err(e) = loaded {
            self.discard(vm_id, &mut vmm).await;
            return Err(e);
        }
        // The snapshot keeps where the metadata is served, not what: it goes
        // in again before the guest runs, as the VM was made, with the
        // addresses it has on this node. Without it the guest runs on.
        if let Err(e) = put_metadata(vm_id, &api).await {
            warn!("FirecrackerAdapter ({vm_id}): The guest runs without its metadata: {e}");
        }

        let body = json!({"state": "Resumed"});
        if let Err(e) = fc_api::request(&api, "PATCH", "/vm", Some(&body)).await {
            let state = fc_api::request(&api, "GET", "/", None).await.ok().flatten();
            if state.is_some_and(|state| state["state"] == "Paused") {
                self.discard(vm_id, &mut vmm).await;
                return Err(e);
            }
            warn!(
                "FirecrackerAdapter ({vm_id}): The resume reported {e}, but the VM is not paused"
            );
        }
        // The guest ran: its disks moved on from the snapshot. Firecracker
        // keeps the memory file mapped; its blocks go when it exits.
        let id = vm_id.to_string();
        if let Err(e) = blocking(move || snapshot::remove(&id)).await {
            warn!("FirecrackerAdapter ({vm_id}): Failed to remove the restored snapshot: {e}");
        }
        info!("FirecrackerAdapter ({vm_id}): Restored from the snapshot");
        Ok(vmm.pid.into())
    }

    async fn healthcheck_vm(
        &self,
        vm_id: String,
        broadcast_tx: mpsc::Sender<VmEventWrapper>,
        mut cancel_bus: broadcast::Receiver<PodId>,
    ) {
        let Ok(parsed_id) = PodId::parse(&vm_id) else {
            warn!("FirecrackerAdapter ({vm_id}): Not a pod ID; not watching it");
            return;
        };
        let mut exit = match self.exit_watch(&vm_id) {
            Ok(exit) => exit,
            Err(e) => {
                warn!("FirecrackerAdapter ({vm_id}): Cannot watch the VM: {e}");
                return;
            }
        };
        info!("FirecrackerAdapter ({vm_id}): Watching the VMM process.");

        let ended = loop {
            tokio::select! {
                ended = exit.wait_for(Option::is_some) => {
                    // A sender only goes away after it sent.
                    break ended.ok().and_then(|ended| *ended).flatten();
                }
                cancelled = cancel_bus.recv() => match cancelled {
                    Ok(id) if id == parsed_id => {
                        info!("FirecrackerAdapter ({vm_id}): Stopped watching.");
                        return;
                    }
                    Ok(_) | Err(broadcast::error::RecvError::Lagged(_)) => {}
                    Err(broadcast::error::RecvError::Closed) => return,
                },
            }
        };
        // A later boot may have replaced this process already, and its
        // Running must not be overwritten by this process's end.
        let current = {
            let mut exits = self.exits();
            let current = exits.get(&vm_id).is_some_and(|rx| rx.same_channel(&exit));
            if current {
                exits.remove(&vm_id);
            }
            current
        };
        if !current {
            info!("FirecrackerAdapter ({vm_id}): A previous VMM process ended.");
            return;
        }

        let (state, reason) = match ended {
            Some(0) => (VmState::Stopped, "The guest shut down".to_string()),
            Some(code) => (
                VmState::Crashed,
                format!("Firecracker exited with code {code}"),
            ),
            None => (VmState::Crashed, "Firecracker exited".to_string()),
        };
        info!("FirecrackerAdapter ({vm_id}): {reason}");
        super::broadcast_state_change_event(
            &broadcast_tx,
            &vm_id,
            "vm-health-monitor",
            VmStateChangedEvent {
                new_state: state as i32,
                reason,
            },
            None,
        )
        .await;
    }

    async fn adopt(&self, vm_id: &str) {
        let Some(pid) = read_pid(vm_id).filter(|&pid| self.is_vmm_process(vm_id, pid.into()))
        else {
            return;
        };
        let Ok(exit) = self.exit_watch(vm_id) else {
            return;
        };
        self.adopt_late(
            vm_id,
            pid,
            api_socket(vm_id),
            snapshot::dir(vm_id),
            late_marker(vm_id),
            exit,
        )
        .await;
    }

    fn check_free(&self, vm_id: &str) -> Result<(), VmmError> {
        if lock(&self.late).contains(vm_id) {
            return Err(VmmError::Busy(format!(
                "Firecracker still writes the snapshot that the last suspend of VM {vm_id} gave \
                 up on; the VM is as that suspend found it once it is done"
            )));
        }
        Ok(())
    }

    fn is_vmm_process(&self, vm_id: &str, pid: i64) -> bool {
        // A pid from a record may belong to another process by now. The
        // jailer and the Firecracker it becomes carry the VM's ID.
        let Ok(cmdline) = std::fs::read(format!("/proc/{pid}/cmdline")) else {
            return false;
        };
        let args: Vec<&[u8]> = cmdline.split(|&b| b == 0).collect();
        args.windows(2)
            .any(|pair| pair[0] == b"--id" && pair[1] == vm_id.as_bytes())
    }

    async fn delete_vm(
        &self,
        req: DeleteVmRequest,
        process_id: Option<i64>,
    ) -> Result<DeleteVmResponse, VmmError> {
        let vm_id = req.vm_id.as_str();
        let pid = process_id.or_else(|| read_pid(vm_id).map(i64::from));
        let mut outlived = None;
        if let Some(pid) = pid
            && self.is_vmm_process(vm_id, pid)
        {
            info!("FirecrackerAdapter ({vm_id}): Killing Firecracker (pid {pid})");
            let exit = self.exit_watch(vm_id).ok();
            let _ = kill(Pid::from_raw(pid as i32), Signal::SIGKILL);
            // Its files go only once it is gone.
            if let Some(mut exit) = exit
                && tokio::time::timeout(KILL_TIMEOUT, exit.wait_for(Option::is_some))
                    .await
                    .is_err()
            {
                outlived = Some((pid, exit));
            }
        }
        self.exits().remove(vm_id);

        if let Some((pid, exit)) = outlived {
            // It waits in the kernel, as for a read of its disk that the
            // disk holds: the stop of the pod's disk, which follows the
            // VM's deletion, ends such reads, and with them Firecracker.
            // Its cgroup cannot go while it is in it, nor should its
            // files: they go once it ended.
            warn!(
                "FirecrackerAdapter ({vm_id}): Firecracker (pid {pid}) outlived SIGKILL; \
                 its jail goes once it ends"
            );
            let id = vm_id.to_string();
            let (jail, uids) = (jail_dir(vm_id), self.uids.clone());
            tokio::spawn(async move {
                once_ended(&id, pid, exit, OUTLIVED_REPORT, release(&id, jail, uids)).await;
            });
        } else {
            release(vm_id, jail_dir(vm_id), self.uids.clone()).await;
        }
        Ok(DeleteVmResponse {})
    }

    async fn open_console(&self, vm_id: &str) -> Result<DuplexStream, VmmError> {
        let dir = vm_dir(vm_id);
        let mut output = tokio::fs::File::open(dir.join("serial.log"))
            .await
            .map_err(|_| VmmError::VmNotFound(vm_id.to_string()))?;
        let mut position = output
            .seek(SeekFrom::End(0))
            .await
            .map_err(internal("read the serial log"))?;
        let mut input = tokio::net::unix::pipe::OpenOptions::new()
            .read_write(true)
            .open_sender(dir.join("console.in"))
            .map_err(internal("open the console FIFO"))?;

        let (ours, theirs) = tokio::io::duplex(64 * 1024);
        tokio::spawn(async move {
            let (mut from_client, mut to_client) = tokio::io::split(ours);
            let mut keys = [0u8; 1024];
            let mut text = vec![0u8; 16 * 1024];
            let mut poll = tokio::time::interval(CONSOLE_POLL);
            loop {
                tokio::select! {
                    read = from_client.read(&mut keys) => match read {
                        Ok(0) | Err(_) => return,
                        Ok(n) => {
                            if input.write_all(&keys[..n]).await.is_err() {
                                return;
                            }
                        }
                    },
                    _ = poll.tick() => {
                        // A new boot starts the log over.
                        if output.metadata().await.is_ok_and(|m| m.len() < position) {
                            position = output.seek(SeekFrom::Start(0)).await.unwrap_or(0);
                        }
                        loop {
                            match output.read(&mut text).await {
                                Ok(0) => break,
                                Ok(n) => {
                                    position += n as u64;
                                    if to_client.write_all(&text[..n]).await.is_err() {
                                        return;
                                    }
                                }
                                Err(_) => return,
                            }
                        }
                    }
                }
            }
        });
        Ok(theirs)
    }

    async fn ping_vm(&self, req: PingVmRequest) -> Result<PingVmResponse, VmmError> {
        let info = fc_api::request(&api_socket(&req.vm_id), "GET", "/", None)
            .await?
            .unwrap_or_default();
        let field = |name: &str| info[name].as_str().unwrap_or_default().to_string();
        Ok(PingVmResponse {
            build_version: field("app_name"),
            version: field("vmm_version"),
            pid: read_pid(&req.vm_id).unwrap_or(0).into(),
            features: Vec::new(),
        })
    }

    async fn shutdown_vm(&self, req: ShutdownVmRequest) -> Result<ShutdownVmResponse, VmmError> {
        let vm_id = req.vm_id.as_str();
        self.check_free(vm_id)?;
        let mut exit = self.exit_watch(vm_id)?;
        // An end that was asked for, which the caller reports: the health
        // check must not report it too. It watches again if the guest
        // stays.
        let watched = self.exits().remove(vm_id);
        let deadline = tokio::time::Instant::now() + SHUTDOWN_TIMEOUT;
        let keys = json!({"action_type": "SendCtrlAltDel"});
        let ended = async {
            loop {
                // A guest that is still booting has no keyboard driver yet
                // and misses the keys: they are sent until it goes.
                let sent =
                    fc_api::request(&api_socket(vm_id), "PUT", "/actions", Some(&keys)).await;
                if exit.borrow().is_some() {
                    return Ok(());
                }
                sent?;
                let wait = CTRL_ALT_DEL_REPEAT
                    .min(deadline.saturating_duration_since(tokio::time::Instant::now()));
                if tokio::time::timeout(wait, exit.wait_for(Option::is_some))
                    .await
                    .is_ok()
                {
                    return Ok(());
                }
                if tokio::time::Instant::now() >= deadline {
                    return Err(VmmError::ApiOperationFailed(format!(
                        "the guest did not shut down within {}s of Ctrl-Alt-Del",
                        SHUTDOWN_TIMEOUT.as_secs()
                    )));
                }
            }
        }
        .await;
        if let (Err(_), Some(watched)) = (&ended, watched) {
            self.exits().insert(vm_id.to_string(), watched);
        }
        ended.map(|()| ShutdownVmResponse {})
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use feos_proto::microvm::{
        BalloonConfig, CpuConfig, DataDiskConfig, MemoryConfig, NetConfig, TapConfig,
    };

    fn image(files: &[&str]) -> tempfile::TempDir {
        let dir = tempfile::tempdir().unwrap();
        for file in files {
            std::fs::write(dir.path().join(file), b"").unwrap();
        }
        dir
    }

    #[test]
    fn an_image_without_a_kernel_is_refused() {
        let image = image(&["initramfs"]);
        let config = VmConfig::default();
        assert!(firecracker_config(&config, image.path()).is_err());
    }

    #[test]
    fn a_kernel_and_an_initramfs_boot_with_defaults() {
        let image = image(&["vmlinuz", "initramfs"]);
        let (fc, links) = firecracker_config(&VmConfig::default(), image.path()).unwrap();
        assert_eq!(fc["boot-source"]["boot_args"], BOOT_ARGS);
        assert_eq!(fc["boot-source"]["kernel_image_path"], "/vmlinuz");
        assert_eq!(fc["boot-source"]["initrd_path"], "/initramfs");
        assert_eq!(links.len(), 2);
        assert_eq!(links[1].source, image.path().join("initramfs"));
        assert!(!links[1].disk);
        assert_eq!(fc["drives"], json!([]));
        assert_eq!(
            fc["machine-config"],
            json!({"vcpu_count": 1, "mem_size_mib": 512})
        );
        assert_eq!(fc["vsock"]["guest_cid"], 3);
        assert_eq!(fc["vsock"]["uds_path"], "/v.sock");
    }

    #[test]
    fn the_size_and_the_network_are_configured() {
        let image = image(&["vmlinuz", "initramfs"]);
        let config = VmConfig {
            cpus: Some(CpuConfig { vcpu_count: 2 }),
            memory: Some(MemoryConfig {
                size_mib: 1024,
                balloon: None,
            }),
            net: vec![NetConfig {
                tap: Some(TapConfig {
                    tap_name: "tap0".to_string(),
                }),
                mac_address: "02:00:00:00:00:01".to_string(),
                ..Default::default()
            }],
            ..Default::default()
        };
        let (fc, _) = firecracker_config(&config, image.path()).unwrap();
        assert_eq!(fc["drives"], json!([]));
        assert_eq!(tap_names(&config), vec!["tap0".to_string()]);
        assert_eq!(
            fc["network-interfaces"],
            json!([{"iface_id": "eth0", "host_dev_name": "tap0", "guest_mac": "02:00:00:00:00:01"}])
        );
        assert_eq!(
            fc["machine-config"],
            json!({"vcpu_count": 2, "mem_size_mib": 1024})
        );
        assert_eq!(fc.get("mmds-config"), None);
    }

    #[test]
    fn metadata_is_served_on_the_first_interface_in_version_2() {
        let image = image(&["vmlinuz"]);
        let nic = |tap: &str, id: &str| NetConfig {
            device_id: id.to_string(),
            tap: Some(TapConfig {
                tap_name: tap.to_string(),
            }),
            ..Default::default()
        };
        let config = VmConfig {
            net: vec![nic("tap0", "pod"), nic("tap1", "")],
            metadata_json: r#"{"feos": {"pod-id": "x"}}"#.to_string(),
            ..Default::default()
        };
        let (fc, _) = firecracker_config(&config, image.path()).unwrap();
        assert_eq!(
            fc["mmds-config"],
            json!({"version": "V2", "network_interfaces": ["pod"], "ipv4_address": "169.254.169.254"})
        );
    }

    #[test]
    fn a_balloon_is_configured_at_boot() {
        let image = image(&["vmlinuz"]);
        let config = VmConfig {
            memory: Some(MemoryConfig {
                size_mib: 256,
                balloon: Some(BalloonConfig {
                    amount_mib: 16,
                    deflate_on_oom: true,
                    free_page_reporting: true,
                    stats_interval_s: 1,
                }),
            }),
            ..Default::default()
        };
        let (fc, _) = firecracker_config(&config, image.path()).unwrap();
        assert_eq!(
            fc["balloon"],
            json!({"amount_mib": 16, "deflate_on_oom": true, "free_page_reporting": true, "stats_polling_interval_s": 1})
        );
        let (fc, _) = firecracker_config(&VmConfig::default(), image.path()).unwrap();
        assert!(fc.get("balloon").is_none());
    }

    #[test]
    fn the_data_disk_is_linked_in_with_a_writeback_cache() {
        let image = image(&["vmlinuz", "initramfs"]);
        let config = VmConfig {
            data_disk: Some(DataDiskConfig {
                path: "/var/lib/feos/disk/live/pod/disk".to_string(),
            }),
            ..Default::default()
        };
        let (fc, links) = firecracker_config(&config, image.path()).unwrap();
        assert_eq!(
            fc["drives"],
            json!([{"drive_id": "data", "path_on_host": "/data", "is_root_device": false,
                    "is_read_only": false, "cache_type": "Writeback"}])
        );
        let disk = links.last().unwrap();
        assert_eq!(
            disk.source,
            PathBuf::from("/var/lib/feos/disk/live/pod/disk")
        );
        assert!(disk.disk && disk.name == "data");
    }

    #[test]
    fn volumes_follow_the_data_disk_in_their_order() {
        let image = image(&["vmlinuz", "initramfs"]);
        let disk = |path: &str| DataDiskConfig {
            path: path.to_string(),
        };
        let config = VmConfig {
            data_disk: Some(disk("/var/lib/feos/disk/live/pod/disk")),
            volumes: vec![
                disk("/var/lib/feos/disk/live/volume-a/disk"),
                disk("/var/lib/feos/disk/live/volume-b/disk"),
            ],
            ..Default::default()
        };
        let (fc, links) = firecracker_config(&config, image.path()).unwrap();
        let drives: Vec<_> = fc["drives"]
            .as_array()
            .unwrap()
            .iter()
            .map(|drive| {
                (
                    drive["drive_id"].as_str().unwrap(),
                    drive["path_on_host"].as_str().unwrap(),
                )
            })
            .collect();
        assert_eq!(
            drives,
            [
                ("data", "/data"),
                ("volume0", "/volume0"),
                ("volume1", "/volume1")
            ]
        );
        assert!(fc["drives"]
            .as_array()
            .unwrap()
            .iter()
            .all(|drive| drive["cache_type"] == "Writeback" && drive["is_read_only"] == false));
        let volume = links.last().unwrap();
        assert_eq!(
            volume.source,
            PathBuf::from("/var/lib/feos/disk/live/volume-b/disk")
        );
        assert!(volume.disk && volume.name == "volume1");

        let config = VmConfig {
            volumes: vec![disk("")],
            ..Default::default()
        };
        assert!(firecracker_config(&config, image.path()).is_err());
    }

    #[test]
    fn a_nic_without_a_tap_is_refused() {
        let image = image(&["vmlinuz"]);
        let config = VmConfig {
            net: vec![NetConfig::default()],
            ..Default::default()
        };
        assert!(firecracker_config(&config, image.path()).is_err());
    }

    #[test]
    fn executables_are_found_in_the_path() {
        let sh = find_executable(Path::new("sh"));
        assert!(sh.is_absolute() && sh.ends_with("sh"));
        assert_eq!(
            find_executable(Path::new("/opt/firecracker")),
            PathBuf::from("/opt/firecracker")
        );
    }

    #[test]
    fn this_process_is_not_its_own_child() {
        assert!(!is_child(std::process::id() as i32));
        let mut child = Command::new("sleep").arg("5").spawn().unwrap();
        assert!(is_child(child.id() as i32));
        child.kill().unwrap();
        child.wait().unwrap();
    }

    /// How the fake Firecracker answers: `slow`, a request such as
    /// "PUT /snapshot/create", only `after`, or never; `fails` with 400.
    #[derive(Clone, Copy)]
    struct Fake {
        slow: &'static str,
        after: Option<Duration>,
        fails: &'static str,
    }

    /// The fake whose snapshot takes `after`, or never answers.
    fn snapshot_takes(after: Option<Duration>) -> Fake {
        Fake {
            slow: "PUT /snapshot/create",
            after,
            fails: "",
        }
    }

    /// A Firecracker API on `dir/fc.sock` that answers as `fake` says,
    /// otherwise `GET /` with a paused VM and every other request 204, and
    /// records each as "METHOD PATH BODY" once it answers it.
    fn fake_api(dir: &Path, fake: Fake) -> (PathBuf, Arc<Mutex<Vec<String>>>) {
        let path = dir.join("fc.sock");
        let listener = tokio::net::UnixListener::bind(&path).unwrap();
        let answered = Arc::new(Mutex::new(Vec::new()));
        let log = answered.clone();
        tokio::spawn(async move {
            while let Ok((mut conn, _)) = listener.accept().await {
                let log = log.clone();
                tokio::spawn(async move {
                    let mut text = String::new();
                    let mut chunk = [0u8; 1024];
                    let (head, body) = loop {
                        let n = conn.read(&mut chunk).await.unwrap_or(0);
                        if n == 0 {
                            return;
                        }
                        text.push_str(&String::from_utf8_lossy(&chunk[..n]));
                        if let Some((head, body)) = text.split_once("\r\n\r\n") {
                            let length = head
                                .lines()
                                .find_map(|line| line.strip_prefix("Content-Length: "))
                                .and_then(|length| length.trim().parse::<usize>().ok())
                                .unwrap_or(0);
                            if body.len() >= length {
                                break (head.to_string(), body.to_string());
                            }
                        }
                    };
                    let request: Vec<&str> = head.split(' ').take(2).collect();
                    let request = request.join(" ");
                    if request == fake.slow {
                        match fake.after {
                            Some(after) => tokio::time::sleep(after).await,
                            None => std::future::pending().await,
                        }
                    }
                    lock(&log).push(format!("{request} {body}"));
                    let answer = match request.as_str() {
                        failed if failed == fake.fails => {
                            let fault = r#"{"fault_message":"no"}"#;
                            format!(
                                "HTTP/1.1 400 Bad Request\r\nContent-Length: {}\r\n\r\n{fault}",
                                fault.len()
                            )
                        }
                        "GET /" => {
                            let info = r#"{"state":"Paused"}"#;
                            format!(
                                "HTTP/1.1 200 OK\r\nContent-Length: {}\r\n\r\n{info}",
                                info.len()
                            )
                        }
                        _ => "HTTP/1.1 204 No Content\r\nContent-Length: 0\r\n\r\n".to_string(),
                    };
                    let _ = conn.write_all(answer.as_bytes()).await;
                    tokio::time::sleep(Duration::from_secs(60)).await;
                });
            }
        });
        (path, answered)
    }

    /// A snapshot's directory in `dir`, with a memory file.
    fn snapshot_dir(dir: &Path) -> PathBuf {
        let snapshot = dir.join("snapshot");
        std::fs::create_dir(&snapshot).unwrap();
        std::fs::write(snapshot.join("memory"), [1u8; 8192]).unwrap();
        snapshot
    }

    /// A process that stands in for Firecracker, and the watch of its exit.
    fn vmm_process() -> (i32, ExitWatch) {
        let child = Command::new("sleep").arg("60").spawn().unwrap();
        let pid = child.id() as i32;
        let (tx, exit) = watch::channel(None);
        drop(child);
        tokio::spawn(async move {
            let _ = tx.send(Some(wait_for_exit(pid, true).await));
        });
        (pid, exit)
    }

    #[tokio::test]
    async fn a_late_snapshot_is_left_alone_until_firecracker_is_done_then_the_vm_resumes() {
        let dir = tempfile::tempdir().unwrap();
        let (api, answered) =
            fake_api(dir.path(), snapshot_takes(Some(Duration::from_millis(800))));
        let snapshot = snapshot_dir(dir.path());
        let (pid, exit) = vmm_process();
        let Written::Late(create) = write_snapshot(&api, Duration::from_millis(100)).await else {
            panic!("the snapshot was answered within its deadline");
        };
        // Past the deadline, Firecracker still writes: nothing touches the
        // snapshot, and the VM is not resumed under it.
        tokio::time::sleep(Duration::from_millis(200)).await;
        assert!(snapshot.join("memory").exists());
        assert!(lock(&answered).is_empty());

        let late = LateSnapshot {
            vm_id: "vm".into(),
            pid,
            api,
            dir: snapshot.clone(),
            marker: dir.path().join(LATE_MARKER),
            create,
            exit: exit.clone(),
            resume: true,
        };
        let end = late
            .wait_out(Duration::from_millis(50), Duration::from_secs(30))
            .await;
        assert_eq!(end, LateEnd::Finished);
        // Resumed once Firecracker answered, and the snapshot discarded.
        let answered = lock(&answered).clone();
        assert_eq!(answered.len(), 2, "{answered:?}");
        assert!(
            answered[0].starts_with("PUT /snapshot/create {"),
            "{answered:?}"
        );
        assert_eq!(answered[1], r#"PATCH /vm {"state":"Resumed"}"#);
        assert!(!snapshot.exists());
        // Firecracker runs on.
        assert_eq!(*exit.borrow(), None);
        let _ = kill(Pid::from_raw(pid), Signal::SIGKILL);
    }

    #[tokio::test]
    async fn a_late_snapshot_that_makes_no_progress_ends_firecracker() {
        let dir = tempfile::tempdir().unwrap();
        let (api, answered) = fake_api(dir.path(), snapshot_takes(None));
        let snapshot = snapshot_dir(dir.path());
        let (pid, exit) = vmm_process();
        let Written::Late(create) = write_snapshot(&api, Duration::from_millis(50)).await else {
            panic!("the snapshot was answered");
        };
        let late = LateSnapshot {
            vm_id: "vm".into(),
            pid,
            api,
            dir: snapshot.clone(),
            marker: dir.path().join(LATE_MARKER),
            create,
            exit: exit.clone(),
            resume: true,
        };
        let end = late
            .wait_out(Duration::from_millis(50), Duration::from_millis(300))
            .await;
        assert_eq!(end, LateEnd::Stalled);
        // Ended, never resumed, and the snapshot gone once it was.
        assert_eq!(*exit.borrow(), Some(Some(128 + Signal::SIGKILL as i32)));
        assert!(lock(&answered).is_empty());
        assert!(!snapshot.exists());
    }

    #[tokio::test]
    async fn the_jail_of_a_firecracker_that_outlived_sigkill_goes_once_it_ended() {
        let (ended, exit) = watch::channel(None);
        let released = Arc::new(std::sync::atomic::AtomicBool::new(false));
        let waits = {
            let released = released.clone();
            tokio::spawn(async move {
                let release = async move {
                    released.store(true, std::sync::atomic::Ordering::SeqCst);
                };
                once_ended("vm", 1, exit, Duration::from_millis(20), release).await;
            })
        };
        // Reported while it lives on, and not released.
        tokio::time::sleep(Duration::from_millis(100)).await;
        assert!(!released.load(std::sync::atomic::Ordering::SeqCst));
        assert!(!waits.is_finished());

        ended
            .send(Some(Some(128 + Signal::SIGKILL as i32)))
            .unwrap();
        tokio::time::timeout(Duration::from_secs(5), waits)
            .await
            .expect("released once it ended")
            .unwrap();
        assert!(released.load(std::sync::atomic::Ordering::SeqCst));
    }

    #[tokio::test]
    async fn a_vm_with_a_late_snapshot_refuses_changes_until_it_is_done() {
        let adapter = FirecrackerAdapter::new("firecracker".into(), "jailer".into());
        let mark = adapter.mark_late("vm");
        for refused in [
            adapter.check_free("vm").err(),
            adapter
                .suspend_vm("vm", false, Duration::from_secs(1))
                .await
                .err(),
            adapter
                .shutdown_vm(ShutdownVmRequest { vm_id: "vm".into() })
                .await
                .err(),
        ] {
            let refused = refused.expect("refused while the snapshot is late");
            assert!(matches!(refused, VmmError::Busy(_)), "{refused}");
            // The control plane knows it by its code and its beginning.
            let status = tonic::Status::from(refused);
            assert!(super::super::is_busy(&status), "{status:?}");
            assert_eq!(status.code(), tonic::Code::Unavailable);
            assert!(
                status
                    .message()
                    .starts_with("the VM is busy: Firecracker still writes"),
                "{}",
                status.message()
            );
        }
        assert!(adapter.check_free("other").is_ok());
        drop(mark);
        assert!(adapter.check_free("vm").is_ok());
    }

    /// The VM "vm" behind `api` as a suspend paused it, its snapshot in
    /// `snapshot` and its marker in `dir`.
    fn paused(dir: &Path, api: PathBuf, snapshot: PathBuf, pid: i32, exit: ExitWatch) -> Paused {
        Paused {
            vm_id: "vm".into(),
            pid,
            api,
            dir: snapshot,
            marker: dir.join(LATE_MARKER),
            exit,
            was_running: true,
        }
    }

    /// Waits until the VM takes changes again.
    async fn until_free(adapter: &FirecrackerAdapter) {
        let deadline = tokio::time::Instant::now() + Duration::from_secs(5);
        while adapter.check_free("vm").is_err() {
            assert!(tokio::time::Instant::now() < deadline, "the VM stays busy");
            tokio::time::sleep(Duration::from_millis(20)).await;
        }
    }

    #[tokio::test]
    async fn a_suspend_whose_snapshot_is_late_fails_at_once_and_leaves_it_to_firecracker() {
        let dir = tempfile::tempdir().unwrap();
        let (api, answered) =
            fake_api(dir.path(), snapshot_takes(Some(Duration::from_millis(800))));
        let snapshot = snapshot_dir(dir.path());
        let (pid, exit) = vmm_process();
        let adapter = FirecrackerAdapter::new("firecracker".into(), "jailer".into());
        let paused = paused(dir.path(), api, snapshot.clone(), pid, exit.clone());

        let started = tokio::time::Instant::now();
        let refused = adapter
            .write_or_leave(&paused, Duration::from_millis(100))
            .await
            .unwrap_err();
        assert!(matches!(refused, VmmError::Busy(_)), "{refused}");
        assert!(started.elapsed() < Duration::from_millis(600));
        // Firecracker writes on: its files stay, the VM is not resumed
        // under it and takes no change, and a feosd that starts knows.
        assert!(snapshot.join("memory").exists());
        assert!(lock(&answered).is_empty());
        assert!(matches!(adapter.check_free("vm"), Err(VmmError::Busy(_))));
        let marker = dir.path().join(LATE_MARKER);
        assert_eq!(std::fs::read_to_string(&marker).unwrap(), "running\n");

        until_free(&adapter).await;
        let answered = lock(&answered).clone();
        assert_eq!(answered.len(), 2, "{answered:?}");
        assert!(answered[0].starts_with("PUT /snapshot/create {"));
        assert_eq!(answered[1], r#"PATCH /vm {"state":"Resumed"}"#);
        assert!(!snapshot.exists());
        assert!(!marker.exists());
        assert_eq!(*exit.borrow(), None);
        let _ = kill(Pid::from_raw(pid), Signal::SIGKILL);
    }

    #[tokio::test]
    async fn a_snapshot_that_fails_is_discarded_and_the_vm_resumed() {
        let dir = tempfile::tempdir().unwrap();
        let (api, answered) = fake_api(
            dir.path(),
            Fake {
                fails: "PUT /snapshot/create",
                ..snapshot_takes(Some(Duration::ZERO))
            },
        );
        let snapshot = snapshot_dir(dir.path());
        let (pid, exit) = vmm_process();
        let adapter = FirecrackerAdapter::new("firecracker".into(), "jailer".into());
        let paused = paused(dir.path(), api, snapshot.clone(), pid, exit.clone());

        let failed = adapter
            .write_or_leave(&paused, Duration::from_secs(5))
            .await
            .unwrap_err();
        assert!(
            matches!(failed, VmmError::ApiOperationFailed(_)),
            "{failed}"
        );
        assert!(!snapshot.exists());
        assert!(!dir.path().join(LATE_MARKER).exists());
        assert!(adapter.check_free("vm").is_ok());
        let answered = lock(&answered).clone();
        assert_eq!(answered.len(), 2, "{answered:?}");
        assert_eq!(answered[1], r#"PATCH /vm {"state":"Resumed"}"#);
        assert_eq!(*exit.borrow(), None);
        let _ = kill(Pid::from_raw(pid), Signal::SIGKILL);
    }

    /// A feosd that restarted while Firecracker wrote a late snapshot: the
    /// new one finds the marker, refuses changes until Firecracker answers
    /// again, then resumes the VM and discards the snapshot.
    #[tokio::test]
    async fn a_late_snapshot_that_a_feosd_before_left_is_finished() {
        let dir = tempfile::tempdir().unwrap();
        let (api, answered) = fake_api(
            dir.path(),
            Fake {
                slow: "GET /",
                after: Some(Duration::from_millis(500)),
                fails: "",
            },
        );
        let snapshot = snapshot_dir(dir.path());
        let marker = dir.path().join(LATE_MARKER);
        let (pid, exit) = vmm_process();
        let adapter = FirecrackerAdapter::new("firecracker".into(), "jailer".into());
        assert!(
            !adapter
                .adopt_late(
                    "vm",
                    pid,
                    api.clone(),
                    snapshot.clone(),
                    marker.clone(),
                    exit.clone()
                )
                .await,
            "no marker, nothing late"
        );
        std::fs::write(&marker, "running\n").unwrap();
        assert!(
            adapter
                .adopt_late(
                    "vm",
                    pid,
                    api,
                    snapshot.clone(),
                    marker.clone(),
                    exit.clone()
                )
                .await
        );
        assert!(matches!(adapter.check_free("vm"), Err(VmmError::Busy(_))));
        assert!(snapshot.exists());

        until_free(&adapter).await;
        let answered = lock(&answered).clone();
        assert_eq!(
            answered,
            ["GET / ", r#"PATCH /vm {"state":"Resumed"}"#],
            "{answered:?}"
        );
        assert!(!snapshot.exists());
        assert!(!marker.exists());
        assert_eq!(*exit.borrow(), None);
        let _ = kill(Pid::from_raw(pid), Signal::SIGKILL);
    }

    /// The request of a pod's VM on `place`, as the pods' service makes it.
    fn pod_request(vm_id: &str, place: &Path) -> CreateVmRequest {
        CreateVmRequest {
            vm_id: Some(vm_id.to_string()),
            config: Some(VmConfig {
                cpus: Some(CpuConfig { vcpu_count: 1 }),
                memory: Some(MemoryConfig {
                    size_mib: 512,
                    balloon: None,
                }),
                net: vec![NetConfig {
                    tap: Some(TapConfig {
                        tap_name: format!("t{}", &vm_id[..8]),
                    }),
                    ..Default::default()
                }],
                data_disk: Some(DataDiskConfig {
                    path: "/dev/ublkb1".to_string(),
                }),
                metadata_json: r#"{"feos": {"pod-id": "x"}}"#.to_string(),
                place_dir: place.to_string_lossy().into_owned(),
                ..Default::default()
            }),
        }
    }

    /// Creates a pod's VM on `place`; its ID and its jail's user.
    async fn create_on(adapter: &FirecrackerAdapter, place: &Path, image: &Path) -> (String, u32) {
        let vm_id = PodId::mint().to_string();
        crate::set_vm_place(&vm_id, &place.to_string_lossy());
        adapter
            .create_vm(&vm_id, pod_request(&vm_id, place), image.to_path_buf())
            .await
            .unwrap();
        (vm_id.clone(), jail::Manifest::load(&vm_id).unwrap().uid)
    }

    /// A jail's user is no other jail's, also after a start of feosd,
    /// which a new adapter plays: it reads the jails' manifests once. A
    /// deleted VM's user is the next one's.
    #[tokio::test]
    async fn a_jails_user_is_no_other_jails_also_after_a_restart() {
        let dir = tempfile::tempdir().unwrap();
        let image = image(&["vmlinuz", "initramfs"]);
        let place = dir.path().join("place");
        std::fs::create_dir(&place).unwrap();
        let adapter = FirecrackerAdapter::new("firecracker".into(), "jailer".into());
        let mut vms = Vec::new();
        for _ in 0..3 {
            vms.push(create_on(&adapter, &place, image.path()).await);
        }
        let uids: HashSet<u32> = vms.iter().map(|(_, uid)| *uid).collect();
        assert_eq!(uids.len(), 3, "{vms:?}");

        let (gone, uid) = vms.remove(0);
        let jail = jail_dir(&gone);
        adapter
            .delete_vm(DeleteVmRequest { vm_id: gone }, None)
            .await
            .unwrap();
        assert!(!jail.exists());
        let next = create_on(&adapter, &place, image.path()).await;
        assert_eq!(next.1, uid, "the lowest free user is the deleted VM's");
        vms.push(next);

        let restarted = FirecrackerAdapter::new("firecracker".into(), "jailer".into());
        let (_, fresh) = create_on(&restarted, &place, image.path()).await;
        assert!(
            vms.iter().all(|(_, uid)| *uid != fresh),
            "{fresh} is a jail's already: {vms:?}"
        );
        for (vm_id, _) in &vms {
            crate::forget_vm_place(vm_id, &place);
        }
    }

    /// Ticks every 5 ms on the runtime until `stop`, and keeps how late
    /// the latest was, in µs: how long its threads were held from other
    /// work.
    fn ticker(stop: Arc<AtomicBool>, late: Arc<std::sync::atomic::AtomicU64>) -> JoinHandle<()> {
        tokio::spawn(async move {
            while !stop.load(Ordering::Relaxed) {
                let due = tokio::time::Instant::now() + Duration::from_millis(5);
                tokio::time::sleep_until(due).await;
                let us = due.elapsed().as_micros() as u64;
                late.fetch_max(us, Ordering::Relaxed);
            }
        })
    }

    /// Times the create of a pod's VM, the step from the worker's
    /// "Starting creation process" to its "completed", beside 0, 1,000
    /// and 2,000 jails of other VMs (`JAIL_BENCH_JAILS`) on a place in
    /// `JAIL_BENCH_DIR` (the temporary directory by default, which may be
    /// in memory): `JAIL_BENCH_VMS` creates (200) one after another, then
    /// as many at `JAIL_BENCH_RATE` a second (20), each count of jails
    /// with an adapter of its own, as after a start of feosd. Also how
    /// late a 5 ms tick of the runtime was at most meanwhile. The create
    /// writes files only: no root.
    ///
    ///   JAIL_BENCH_DIR=/data/x cargo test -p microvm-service --release \
    ///     --lib vmm::firecracker::tests::creates_beside_many_jails_are_timed \
    ///     -- --ignored --nocapture
    #[tokio::test(flavor = "multi_thread", worker_threads = 4)]
    #[ignore = "a benchmark: run by hand, on the disk to measure"]
    async fn creates_beside_many_jails_are_timed() {
        let env =
            |name: &str, default: &str| std::env::var(name).unwrap_or_else(|_| default.to_string());
        let vms: usize = env("JAIL_BENCH_VMS", "200").parse().unwrap();
        let rate: u64 = env("JAIL_BENCH_RATE", "20").parse().unwrap();
        let counts: Vec<usize> = env("JAIL_BENCH_JAILS", "0,1000,2000")
            .split(',')
            .map(|n| n.trim().parse().unwrap())
            .collect();
        let scratch = match std::env::var("JAIL_BENCH_DIR") {
            Ok(dir) => tempfile::tempdir_in(dir).unwrap(),
            Err(_) => tempfile::tempdir().unwrap(),
        };
        let image = image(&["vmlinuz", "initramfs"]);
        eprintln!("creates on {}", scratch.path().display());
        eprintln!(
            "| jails | offered | first ms | median ms | p95 ms | max ms | tick late max ms |"
        );
        for (round, &count) in counts.iter().enumerate() {
            let place = scratch.path().join(format!("place{round}"));
            std::fs::create_dir(&place).unwrap();
            let place_dir = place.to_string_lossy().into_owned();
            // The other VMs' jails, as their creates and starts left them.
            let mut ids = Vec::new();
            for i in 0..count {
                let vm_id = PodId::mint().to_string();
                crate::set_vm_place(&vm_id, &place_dir);
                std::fs::create_dir_all(vm_dir(&vm_id)).unwrap();
                let link = |name: &str, disk: bool| jail::Link {
                    source: PathBuf::from(format!("/usr/lib/feos/guest/0.6.1/{name}")),
                    name: name.to_string(),
                    disk,
                };
                jail::Manifest {
                    uid: 1_000_000 + i as u32,
                    vmm: Some(jail::Vmm {
                        firecracker: "/usr/lib/feos/firecracker/1.13.1/firecracker".into(),
                        jailer: "/usr/lib/feos/firecracker/1.13.1/jailer".into(),
                    }),
                    cpu_weight: 100,
                    links: vec![
                        link("vmlinuz", false),
                        link("initramfs", false),
                        link("data", true),
                    ],
                    taps: vec![format!("t{}", &vm_id[..8])],
                    created_taps: vec![format!("t{}", &vm_id[..8])],
                }
                .save(&vm_id)
                .unwrap();
                ids.push(vm_id);
            }
            let adapter = Arc::new(FirecrackerAdapter::new(
                "firecracker".into(),
                "jailer".into(),
            ));
            let create = |adapter: Arc<FirecrackerAdapter>| {
                let (image, place) = (image.path().to_path_buf(), place.clone());
                let vm_id = PodId::mint().to_string();
                crate::set_vm_place(&vm_id, &place.to_string_lossy());
                let created = vm_id.clone();
                let at = Instant::now();
                let task = tokio::spawn(async move {
                    adapter
                        .create_vm(&vm_id, pod_request(&vm_id, &place), image)
                        .await
                        .unwrap();
                    at.elapsed()
                });
                (created, task)
            };
            for offered in [0, rate] {
                let (stop, late) = (Arc::new(AtomicBool::new(false)), Arc::default());
                let ticks = ticker(stop.clone(), Arc::clone(&late));
                let start = Instant::now();
                let mut times = Vec::with_capacity(vms);
                let mut tasks = Vec::with_capacity(vms);
                for i in 0..vms {
                    let (vm_id, task) = if offered == 0 {
                        let (vm_id, task) = create(adapter.clone());
                        times.push(task.await.unwrap());
                        (vm_id, None)
                    } else {
                        let due = start + Duration::from_secs_f64(i as f64 / offered as f64);
                        tokio::time::sleep_until(due.into()).await;
                        let (vm_id, task) = create(adapter.clone());
                        (vm_id, Some(task))
                    };
                    ids.push(vm_id);
                    tasks.extend(task);
                }
                for task in tasks {
                    times.push(task.await.unwrap());
                }
                stop.store(true, Ordering::Relaxed);
                ticks.await.unwrap();
                let first = times[0].as_secs_f64() * 1e3;
                times.sort();
                let ms = |p: usize| {
                    times[(times.len() * p / 100).min(times.len() - 1)].as_secs_f64() * 1e3
                };
                let offered = match offered {
                    0 => "one after another".to_string(),
                    rate => format!("{rate}/s"),
                };
                eprintln!(
                    "| {count} | {offered} | {first:.1} | {:.1} | {:.1} | {:.1} | {:.1} |",
                    ms(50),
                    ms(95),
                    ms(100),
                    late.load(Ordering::Relaxed) as f64 / 1e3
                );
            }
            // The next count sees none of these.
            let base = crate::chroot_base(&place_dir);
            for vm_id in &ids {
                crate::forget_vm_place(vm_id, &base);
            }
            std::fs::remove_dir_all(&place).unwrap();
        }
    }
}
