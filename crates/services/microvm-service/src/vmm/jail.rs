// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

//! Firecracker runs in the jailer. Each VM's directory is a chroot, in which
//! Firecracker runs as a user of the VM's own, in a mount namespace of its
//! own and under its seccomp filters. The jailer creates the device nodes
//! Firecracker needs; everything else it opens by path has to be in the
//! chroot:
//!
//! - the kernel, the initramfs and the root disk of the VM's image, and its
//!   data disks: a block device gets a device node of its own in the
//!   chroot, a file is hard linked or, from another filesystem, bind
//!   mounted; the VM's user owns the disks
//! - its configuration, its log, its sockets and its snapshot
//!
//! The VM's user also owns its TAP devices, which the VM service creates if
//! they do not exist. The VM service readies a cgroup of the VM's own,
//! `vms/<id>` below the cgroup feosd is given or the one `--vms-cgroup`
//! names, and starts the jailer in it (`spawn_in_cgroup`), or, where it
//! cannot, has the jailer move Firecracker into it. Outside the chroot,
//! `jail.json` records the user, the VM's share of the CPU, where the files
//! come from and which TAP devices the VM service created, so that a start
//! can link them again and a deletion can undo it all.

use crate::{jail_dir, vm_dir};
use log::warn;
use nix::mount::{mount, umount2, MntFlags, MsFlags};
use nix::sys::stat::{mknod, Mode, SFlag};
use nix::unistd::{chown, Gid, Uid};
use serde_json::{json, Value};
use std::collections::{BTreeMap, BTreeSet};
use std::ffi::{CStr, CString, OsStr, OsString};
use std::fs::{self, File};
use std::io;
use std::os::fd::{AsRawFd, OwnedFd, RawFd};
use std::os::unix::ffi::{OsStrExt, OsStringExt};
use std::os::unix::fs::{FileTypeExt, MetadataExt};
use std::path::{Path, PathBuf};
use std::sync::{Mutex, OnceLock};

/// The first VM's user and group ID.
const UID_BASE: u32 = 1_000_000;
const MANIFEST: &str = "jail.json";
const CGROUP_ROOT: &str = "/sys/fs/cgroup";
/// The cgroup below which `vms/` holds a cgroup per VM, relative to the
/// root of the hierarchy: the one feosd is given, or `--vms-cgroup`. Unset,
/// it is the root.
static CGROUP_BASE: OnceLock<String> = OnceLock::new();

/// A file Firecracker opens: where it comes from, and its name in the
/// chroot.
#[derive(Debug, Clone, PartialEq)]
pub struct Link {
    pub source: PathBuf,
    pub name: String,
    /// A disk, which the VM's user owns.
    pub disk: bool,
}

impl Link {
    /// The path Firecracker opens.
    pub fn jailed(&self) -> String {
        format!("/{}", self.name)
    }
}

/// The share of the CPU that a VM with `vcpus` gets, its `cpu.weight`:
/// VMs share the CPU in proportion to their vCPUs, as their vCPU threads
/// would without a cgroup each.
pub fn cpu_weight(vcpus: u32) -> u64 {
    // cgroup v2 takes weights from 1 to 10000.
    (100 * u64::from(vcpus)).clamp(1, 10_000)
}

/// Sets the cgroup the VMs' cgroups go below, once, before the first VM
/// starts.
pub fn set_cgroup_base(base: &str) {
    let _ = CGROUP_BASE.set(base.trim_matches('/').to_string());
}

/// The cgroup that holds a cgroup per VM, relative to the root of the
/// hierarchy.
fn vms_cgroup() -> String {
    match CGROUP_BASE.get().map(String::as_str) {
        None | Some("") => "vms".to_string(),
        Some(base) => format!("{base}/vms"),
    }
}

/// The VM's cgroup relative to the root of the hierarchy, as the jailer's
/// --parent-cgroup takes it.
pub fn jailer_cgroup(vm_id: &str) -> String {
    format!("{}/{vm_id}", vms_cgroup())
}

/// The VM's cgroup.
pub fn cgroup(vm_id: &str) -> PathBuf {
    Path::new(CGROUP_ROOT).join(jailer_cgroup(vm_id))
}

/// Readies the VM's cgroup before a start, for the jailer to start in
/// (`spawn_in_cgroup`) or move Firecracker into. VMs share the CPU by
/// `cpu_weight`, and the memory controller accounts each VM's memory,
/// without a cap: where
/// /var/lib/feos is a tmpfs, what the VM writes to its disks and its
/// snapshot in there is charged to it, and a cap would kill the VM when its
/// guest fills its disk. A VM from before cgroups, `cpu_weight` 0, gets
/// none.
///
/// feosd enables the controllers itself, in the cgroup it was given and
/// below. The jailer, given cgroup values, would enable them in every
/// ancestor up to the root, and under systemd those are systemd's.
pub fn prepare_cgroup(vm_id: &str, cpu_weight: u64) -> io::Result<()> {
    if cpu_weight == 0 {
        return Ok(());
    }
    let base = Path::new(CGROUP_ROOT).join(CGROUP_BASE.get().map(String::as_str).unwrap_or(""));
    let vms = Path::new(CGROUP_ROOT).join(vms_cgroup());
    let vm = cgroup(vm_id);
    let write = |path: PathBuf, value: &str| {
        fs::write(&path, value)
            .map_err(|e| io::Error::new(e.kind(), format!("{}: {e}", path.display())))
    };
    fs::create_dir_all(&vm)?;
    // A write of the controllers takes the cgroups' lock and walks every
    // cgroup below, each VM's, also when it changes nothing: 1.3 ms beside
    // 2,000. Written only when the VM's cgroup lacks them, as the first
    // VM's after a start of the node does: its files say so once they are
    // there, while a parent's cgroup.subtree_control says so as soon as
    // another start enabled them, before the VMs' cgroups have them.
    if !vm.join("cpu.weight").exists() || !vm.join("memory.current").exists() {
        for parent in [&base, &vms] {
            write(parent.join("cgroup.subtree_control"), "+cpu +memory")?;
        }
    }
    write(vm.join("cpu.weight"), &cpu_weight.to_string())
}

/// clone3(2)'s flags of linux/sched.h that `libc` lacks for musl.
const CLONE_CLEAR_SIGHAND: u64 = 0x1_0000_0000;
const CLONE_INTO_CGROUP: u64 = 0x2_0000_0000;

/// Why `spawn_in_cgroup` started nothing.
#[derive(Debug)]
pub enum Spawn {
    /// No process was made, nor will one be: clone3(2), or its
    /// CLONE_INTO_CGROUP, is refused here (Linux before 5.7, a seccomp
    /// filter that answers ENOSYS or EPERM). Starting it as before works.
    Unsupported(io::Error),
    /// No process was made this time: what it takes does not open, or
    /// clone3(2) failed for the moment (EAGAIN at pids.max, ENOMEM).
    /// Starting it as before may work.
    Refused(io::Error),
    /// The process was made, and its exec failed.
    Exec(io::Error),
}

/// Starts `program` with `args` in the cgroup `cgroup`, or in this
/// process's with None, with `stdio` as its standard streams, in a session
/// of its own, with SIGPIPE at its default and no signal blocked, as
/// `std::process::Command` with setsid(2) before its exec starts a child.
/// Returns the child's pid; the caller waits for it.
///
/// clone3(2) with CLONE_INTO_CGROUP makes the process in its cgroup. A
/// write of its pid to the cgroup's `cgroup.procs` instead, as the jailer's
/// `--parent-cgroup` does, takes the cgroups' threadgroup lock for writing,
/// which waits for an RCU grace period: tens of milliseconds of every
/// start of a microVM.
pub fn spawn_in_cgroup(
    program: &Path,
    args: &[OsString],
    cgroup: Option<&Path>,
    stdio: [&File; 3],
) -> Result<i32, Spawn> {
    let c_string = |s: &OsStr| {
        CString::new(s.as_bytes())
            .map_err(|e| Spawn::Refused(io::Error::new(io::ErrorKind::InvalidInput, e)))
    };
    // Everything the child takes is made before it: between clone3 and
    // exec it may not allocate.
    let path = c_string(program.as_os_str())?;
    let argv = std::iter::once(program.as_os_str())
        .chain(args.iter().map(OsString::as_os_str))
        .map(c_string)
        .collect::<Result<Vec<_>, _>>()?;
    let envp = std::env::vars_os()
        .map(|(key, value)| {
            let mut pair = key.into_vec();
            pair.push(b'=');
            pair.extend_from_slice(value.as_bytes());
            c_string(OsStr::from_bytes(&pair))
        })
        .collect::<Result<Vec<_>, _>>()?;
    let pointers = |strings: &[CString]| -> Vec<*const libc::c_char> {
        strings
            .iter()
            .map(|s| s.as_ptr())
            .chain(std::iter::once(std::ptr::null()))
            .collect()
    };
    let (argv_ptrs, envp_ptrs) = (pointers(&argv), pointers(&envp));
    // Copies above the standard streams' numbers, so that no dup2 in the
    // child overwrites the source of another.
    let streams = stdio
        .iter()
        .map(|file| file.try_clone().map(OwnedFd::from))
        .collect::<Result<Vec<_>, _>>()
        .map_err(Spawn::Refused)?;
    let cgroup = cgroup
        .map(|dir| {
            nix::fcntl::open(
                dir,
                nix::fcntl::OFlag::O_RDONLY
                    | nix::fcntl::OFlag::O_DIRECTORY
                    | nix::fcntl::OFlag::O_CLOEXEC,
                Mode::empty(),
            )
            .map_err(|e| {
                let kind = io::Error::from(e).kind();
                Spawn::Refused(io::Error::new(kind, format!("{}: {e}", dir.display())))
            })
        })
        .transpose()?;
    // A failed exec writes its errno here; a successful one closes it.
    let (report, reported) =
        nix::unistd::pipe2(nix::fcntl::OFlag::O_CLOEXEC).map_err(|e| Spawn::Refused(e.into()))?;

    // SAFETY: clone_args is plain data; all zeroes is a valid value.
    let mut clone: libc::clone_args = unsafe { std::mem::zeroed() };
    // The child runs none of this process's signal handlers before its
    // exec: they are reset to their defaults.
    clone.flags = CLONE_CLEAR_SIGHAND;
    if let Some(cgroup) = &cgroup {
        clone.flags |= CLONE_INTO_CGROUP;
        clone.cgroup = cgroup.as_raw_fd() as u64;
    }
    clone.exit_signal = libc::SIGCHLD as u64;
    // The child gets none of the descriptors kept from children.
    let fork = feos_utils::fork_gate::forking();
    // SAFETY: clone3 without CLONE_VM is a fork: the child has a copy of
    // this thread alone and runs only `exec_child` until its exec, which
    // calls async-signal-safe functions on what was made above.
    let pid = unsafe {
        libc::syscall(
            libc::SYS_clone3,
            &mut clone as *mut libc::clone_args,
            std::mem::size_of::<libc::clone_args>(),
        )
    };
    if pid == 0 {
        // SAFETY: in the child, as above.
        unsafe {
            exec_child(
                &path,
                &argv_ptrs,
                &envp_ptrs,
                &streams,
                reported.as_raw_fd(),
            )
        }
    }
    let clone_error = io::Error::last_os_error();
    drop(fork);
    if pid < 0 {
        let e = clone_error;
        return Err(match e.raw_os_error() {
            Some(libc::ENOSYS | libc::EPERM | libc::EINVAL) => Spawn::Unsupported(e),
            _ => Spawn::Refused(e),
        });
    }
    let pid = pid as i32;
    drop(reported);
    let mut errno = [0u8; 4];
    let read = loop {
        match nix::unistd::read(&report, &mut errno) {
            Err(nix::errno::Errno::EINTR) => continue,
            read => break read,
        }
    };
    if read != Ok(errno.len()) {
        return Ok(pid);
    }
    // The child ended; the reaper, where one runs, takes its exit.
    if !feos_utils::reaper::is_running() {
        let _ = nix::sys::wait::waitpid(nix::unistd::Pid::from_raw(pid), None);
    }
    Err(Spawn::Exec(io::Error::from_raw_os_error(
        i32::from_ne_bytes(errno),
    )))
}

/// The child of `spawn_in_cgroup` from clone3 to its exec, on what its
/// parent made: async-signal-safe calls alone. A failure writes its errno
/// to `report` and exits with 127.
///
/// # Safety
///
/// Only in the child of a clone3 without CLONE_VM, with valid
/// NUL-terminated arrays `argv` and `envp`.
unsafe fn exec_child(
    path: &CStr,
    argv: &[*const libc::c_char],
    envp: &[*const libc::c_char],
    stdio: &[OwnedFd],
    report: RawFd,
) -> ! {
    // SAFETY: syscalls on descriptors and pointers that stay valid until
    // the exec or the exit.
    unsafe {
        let mut unblocked: libc::sigset_t = std::mem::zeroed();
        libc::sigemptyset(&mut unblocked);
        let ready = libc::setsid() >= 0
            && libc::pthread_sigmask(libc::SIG_SETMASK, &unblocked, std::ptr::null_mut()) == 0
            && libc::signal(libc::SIGPIPE, libc::SIG_DFL) != libc::SIG_ERR
            && stdio
                .iter()
                .zip(0..)
                .all(|(fd, to)| libc::dup2(fd.as_raw_fd(), to) == to);
        if ready {
            libc::execve(path.as_ptr(), argv.as_ptr(), envp.as_ptr());
        }
        let errno = nix::errno::Errno::last_raw().to_ne_bytes();
        libc::write(report, errno.as_ptr().cast(), errno.len());
        libc::_exit(127)
    }
}

/// What `adopt` did.
#[derive(Debug, Default, PartialEq)]
pub struct Adopted {
    /// The VMs whose processes moved.
    pub moved: Vec<String>,
    /// What failed.
    pub errors: Vec<String>,
}

/// Moves the VMs' cgroups from `vms/` below `from`, the cgroup feosd is
/// given, to `vms/` below the cgroup set with `set_cgroup_base`, and turns
/// `cpu` and `memory` off in `from` again. Under systemd, `from` is
/// feosd.service's cgroup, where a feosd before `--vms-cgroup` put its VMs:
/// from systemd 258 on, a service whose cgroup has controllers on for its
/// children cannot start, since systemd starts its main process in that
/// cgroup. Each VM keeps its `cpu.weight`; the memory it was charged stays
/// behind. Nothing happens where both are the same cgroup, or where `from`
/// is the root.
pub fn adopt(from: &str) -> Adopted {
    let mut adopted = Adopted::default();
    let from = from.trim_matches('/');
    let to = CGROUP_BASE.get().map(String::as_str).unwrap_or("");
    if from.is_empty() || from == to || to.starts_with(&format!("{from}/")) {
        return adopted;
    }
    let base = Path::new(CGROUP_ROOT).join(from);
    let vms = base.join("vms");
    match fs::read_dir(&vms) {
        Ok(entries) => {
            for entry in entries.flatten() {
                if !entry.file_type().is_ok_and(|t| t.is_dir()) {
                    continue;
                }
                let Some(vm_id) = entry.file_name().to_str().map(str::to_string) else {
                    continue;
                };
                match adopt_vm(&entry.path(), &vm_id) {
                    Ok(true) => adopted.moved.push(vm_id),
                    Ok(false) => {}
                    Err(e) => adopted.errors.push(format!("{vm_id}: {e}")),
                }
            }
        }
        Err(e) if e.kind() == io::ErrorKind::NotFound => {}
        Err(e) => adopted.errors.push(format!("{}: {e}", vms.display())),
    }
    match fs::remove_dir(&vms) {
        Err(e) if e.kind() != io::ErrorKind::NotFound => {
            adopted.errors.push(format!("{}: {e}", vms.display()))
        }
        _ => {}
    }
    let control = base.join("cgroup.subtree_control");
    let enabled = fs::read_to_string(&control).unwrap_or_default();
    if enabled
        .split_whitespace()
        .any(|c| c == "cpu" || c == "memory")
        && let Err(e) = fs::write(&control, "-cpu -memory")
    {
        adopted.errors.push(format!("{}: {e}", control.display()));
    }
    adopted
}

/// Moves a VM's processes from its cgroup `old` into its cgroup below the
/// cgroup set with `set_cgroup_base`, with the same `cpu.weight`, and
/// removes `old`. Returns whether any process moved.
fn adopt_vm(old: &Path, vm_id: &str) -> io::Result<bool> {
    let procs = fs::read_to_string(old.join("cgroup.procs"))?;
    let pids: Vec<&str> = procs.lines().filter(|pid| !pid.is_empty()).collect();
    if !pids.is_empty() {
        // A VM from before cgroups has no weight of its own: 0.
        let weight = fs::read_to_string(old.join("cpu.weight"))
            .ok()
            .and_then(|weight| weight.trim().parse().ok())
            .unwrap_or(0);
        prepare_cgroup(vm_id, weight)?;
        let new = cgroup(vm_id);
        fs::create_dir_all(&new)?;
        for pid in &pids {
            match fs::write(new.join("cgroup.procs"), pid) {
                // The process is gone.
                Err(e) if e.raw_os_error() == Some(libc::ESRCH) => {}
                result => result?,
            }
        }
    }
    fs::remove_dir(old)?;
    Ok(!pids.is_empty())
}

/// The Firecracker and jailer a boot of the VM runs. A snapshot can only
/// be loaded by the Firecracker that wrote it.
#[derive(Debug, Clone, PartialEq)]
pub struct Vmm {
    pub firecracker: PathBuf,
    pub jailer: PathBuf,
}

/// What the VM service keeps about a jail.
#[derive(Debug, Clone, Default, PartialEq)]
pub struct Manifest {
    pub uid: u32,
    /// What the VM's last boot ran; None before its first.
    pub vmm: Option<Vmm>,
    /// The VM's `cpu.weight`; 0 for a VM from before cgroups.
    pub cpu_weight: u64,
    pub links: Vec<Link>,
    pub taps: Vec<String>,
    /// The TAP devices the VM service created, and deletes with the VM.
    pub created_taps: Vec<String>,
}

impl Manifest {
    pub fn save(&self, vm_id: &str) -> io::Result<()> {
        self.write(&jail_dir(vm_id).join(MANIFEST))
    }

    fn write(&self, path: &Path) -> io::Result<()> {
        let links: Vec<Value> = self
            .links
            .iter()
            .map(|link| json!({"source": link.source, "name": link.name, "disk": link.disk}))
            .collect();
        let vmm = self
            .vmm
            .as_ref()
            .map(|vmm| json!({"firecracker": vmm.firecracker, "jailer": vmm.jailer}));
        let manifest = json!({
            "uid": self.uid,
            "vmm": vmm,
            "cpu_weight": self.cpu_weight,
            "links": links,
            "taps": self.taps,
            "created_taps": self.created_taps,
        });
        fs::write(path, manifest.to_string())
    }

    pub fn load(vm_id: &str) -> io::Result<Self> {
        Self::read(&jail_dir(vm_id).join(MANIFEST))
    }

    fn read(path: &Path) -> io::Result<Self> {
        let manifest: Value = serde_json::from_slice(&fs::read(path)?).map_err(io::Error::other)?;
        let strings = |value: &Value| -> Vec<String> {
            value
                .as_array()
                .into_iter()
                .flatten()
                .filter_map(|s| s.as_str().map(str::to_string))
                .collect()
        };
        let links = manifest["links"]
            .as_array()
            .into_iter()
            .flatten()
            .map(|link| Link {
                source: PathBuf::from(link["source"].as_str().unwrap_or_default()),
                name: link["name"].as_str().unwrap_or_default().to_string(),
                disk: link["disk"].as_bool().unwrap_or(false),
            })
            .collect();
        Ok(Self {
            uid: manifest["uid"]
                .as_u64()
                .and_then(|uid| u32::try_from(uid).ok())
                .ok_or_else(|| io::Error::other("jail.json has no uid"))?,
            vmm: manifest["vmm"]["firecracker"]
                .as_str()
                .zip(manifest["vmm"]["jailer"].as_str())
                .map(|(firecracker, jailer)| Vmm {
                    firecracker: PathBuf::from(firecracker),
                    jailer: PathBuf::from(jailer),
                }),
            cpu_weight: manifest["cpu_weight"].as_u64().unwrap_or(0),
            links,
            taps: strings(&manifest["taps"]),
            created_taps: strings(&manifest["created_taps"]),
        })
    }
}

/// The jails' user IDs. A jail has its ID from its creation until its
/// manifest is removed (`release`), which is only once its Firecracker
/// ended. The first allocation reads every jail's manifest, on all of the
/// node's places, as one after a start of feosd has to: the jails of the
/// VMs that run on keep their IDs. From then on the IDs are kept here, and
/// an allocation reads no directory. Taken on the blocking pool only: the
/// first allocation reads under the lock.
#[derive(Default)]
pub struct Uids {
    /// None until the first allocation.
    free: Mutex<Option<Free>>,
}

impl Uids {
    /// The lowest user ID no jail has, the jail's from now on.
    pub fn allocate(&self) -> io::Result<u32> {
        let mut free = self.free.lock().unwrap_or_else(|e| e.into_inner());
        if free.is_none() {
            *free = Some(Free::but(&taken(&crate::all_vms_dirs())?));
        }
        free.as_mut()
            .and_then(Free::take)
            .ok_or_else(|| io::Error::other("no user ID left"))
    }

    /// Gives back the ID of a jail whose manifest is gone, or that never
    /// had one. Before the first allocation nothing is kept: that reads
    /// the manifests there are then.
    pub fn give_back(&self, uid: u32) {
        let mut free = self.free.lock().unwrap_or_else(|e| e.into_inner());
        if let Some(free) = free.as_mut() {
            free.give_back(uid);
        }
    }
}

/// The user IDs from `UID_BASE` on that no jail has, as ranges
/// `first..end` by their first.
#[derive(Debug, PartialEq)]
struct Free(BTreeMap<u32, u32>);

impl Free {
    /// Every ID but `taken`.
    fn but(taken: &BTreeSet<u32>) -> Self {
        let mut free = BTreeMap::new();
        let mut first = UID_BASE;
        for &uid in taken.range(UID_BASE..) {
            if uid > first {
                free.insert(first, uid);
            }
            first = uid.saturating_add(1);
        }
        if first < u32::MAX {
            free.insert(first, u32::MAX);
        }
        Self(free)
    }

    /// The lowest free ID, taken.
    fn take(&mut self) -> Option<u32> {
        let (first, end) = self.0.pop_first()?;
        if first + 1 < end {
            self.0.insert(first + 1, end);
        }
        Some(first)
    }

    /// Frees `uid`, unless it is free.
    fn give_back(&mut self, uid: u32) {
        let free = self
            .0
            .range(..=uid)
            .next_back()
            .is_some_and(|(_, &end)| uid < end);
        if (UID_BASE..u32::MAX).contains(&uid) && !free {
            self.0.insert(uid, uid + 1);
        }
    }
}

/// The user IDs of the jails in the chroot bases `bases`, as their
/// manifests have them.
fn taken(bases: &[PathBuf]) -> io::Result<BTreeSet<u32>> {
    let mut taken = BTreeSet::new();
    for base in bases {
        match fs::read_dir(base.join(crate::FIRECRACKER_BIN)) {
            Ok(entries) => {
                for entry in entries.flatten() {
                    if let Ok(manifest) = Manifest::read(&entry.path().join(MANIFEST)) {
                        taken.insert(manifest.uid);
                    }
                }
            }
            Err(e) if e.kind() == io::ErrorKind::NotFound => {}
            Err(e) => return Err(e),
        }
    }
    Ok(taken)
}

/// Gives the VM's user a file it creates in, such as the snapshot directory.
pub fn give(vm_id: &str, path: &Path) -> io::Result<()> {
    let uid = Manifest::load(vm_id)?.uid;
    Ok(chown(
        path,
        Some(Uid::from_raw(uid)),
        Some(Gid::from_raw(uid)),
    )?)
}

/// Readies the jail for a start of the VM: links its files in, gives the
/// VM's user its log and its TAP devices, and removes what the jailer
/// creates and refuses to find.
pub fn prepare(vm_id: &str) -> io::Result<()> {
    let mut manifest = Manifest::load(vm_id)?;
    let (uid, gid) = (Uid::from_raw(manifest.uid), Gid::from_raw(manifest.uid));
    let root = vm_dir(vm_id);
    for link in &manifest.links {
        place(&root, link, manifest.uid)?;
    }

    let log = root.join("vmm.log");
    File::options().create(true).append(true).open(&log)?;
    chown(&log, Some(uid), Some(gid))?;

    let mut created = false;
    for name in &manifest.taps {
        if tap::ensure(name, manifest.uid)? && !manifest.created_taps.contains(name) {
            manifest.created_taps.push(name.clone());
            created = true;
        }
    }
    if created {
        manifest.save(vm_id)?;
    }

    remove(&root.join("dev"))?;
    remove(&root.join(format!("{}.pid", crate::FIRECRACKER_BIN)))?;
    Ok(())
}

/// Undoes what `prepare` and the jailer did outside the jail `jail`, for a
/// VM that is gone, and removes its manifest. Returns the jail's user ID
/// if this removed the manifest: no jail has it any more.
pub fn release(vm_id: &str, jail: &Path) -> Option<u32> {
    match fs::remove_dir(cgroup(vm_id)) {
        Err(e) if e.kind() != io::ErrorKind::NotFound => {
            warn!("Jail ({vm_id}): Failed to remove its cgroup: {e}")
        }
        _ => {}
    }
    let path = jail.join(MANIFEST);
    let manifest = Manifest::read(&path).ok()?;
    let root = jail.join("root");
    for link in &manifest.links {
        if let Err(e) = unlink(&root.join(&link.name)) {
            warn!("Jail ({vm_id}): Failed to remove {}: {e}", link.name);
        }
    }
    for name in &manifest.created_taps {
        if let Err(e) = tap::delete(name) {
            warn!("Jail ({vm_id}): Failed to delete TAP device {name}: {e}");
        }
    }
    // Of two releases at once, one removes it.
    match fs::remove_file(&path) {
        Ok(()) => Some(manifest.uid),
        Err(e) if e.kind() == io::ErrorKind::NotFound => None,
        Err(e) => {
            warn!("Jail ({vm_id}): Failed to remove its manifest: {e}");
            None
        }
    }
}

/// Puts `link` into the chroot `root`.
fn place(root: &Path, link: &Link, uid: u32) -> io::Result<()> {
    let target = root.join(&link.name);
    unlink(&target)?;
    let (uid, gid) = (Uid::from_raw(uid), Gid::from_raw(uid));
    let source = fs::metadata(&link.source)
        .map_err(|e| io::Error::new(e.kind(), format!("{}: {e}", link.source.display())))?;
    if source.file_type().is_block_device() {
        // A node of the VM's own leaves the host's alone.
        mknod(
            &target,
            SFlag::S_IFBLK,
            Mode::S_IRUSR | Mode::S_IWUSR,
            source.rdev(),
        )?;
        chown(&target, Some(uid), Some(gid))?;
        return Ok(());
    }
    match fs::hard_link(&link.source, &target) {
        Ok(()) => {}
        Err(e) if e.raw_os_error() == Some(libc::EXDEV) => {
            File::create(&target)?;
            mount(
                Some(&link.source),
                &target,
                None::<&str>,
                MsFlags::MS_BIND,
                None::<&str>,
            )?;
        }
        Err(e) => return Err(e),
    }
    if link.disk {
        chown(&link.source, Some(uid), Some(gid))?;
    }
    Ok(())
}

/// Removes a file from the chroot, unmounting it first if `place` bind
/// mounted it. A bind mount need not come from another filesystem:
/// hard_link fails with EXDEV across mounts of one filesystem too (the
/// feos-node pod's /var/lib/feos/dist, ADR 0020), so the device numbers
/// cannot tell, and the unmount is always tried. EINVAL: not a mount
/// point; EPERM: not root, which a test is, and a mount then fails the
/// removal with EBUSY.
fn unlink(target: &Path) -> io::Result<()> {
    match fs::symlink_metadata(target) {
        Ok(_) => {}
        Err(e) if e.kind() == io::ErrorKind::NotFound => return Ok(()),
        Err(e) => return Err(e),
    }
    match umount2(target, MntFlags::MNT_DETACH) {
        Ok(()) | Err(nix::Error::EINVAL) | Err(nix::Error::EPERM) => {}
        Err(e) => return Err(e.into()),
    }
    fs::remove_file(target)
}

fn remove(path: &Path) -> io::Result<()> {
    let removed = if path.is_dir() {
        fs::remove_dir_all(path)
    } else {
        fs::remove_file(path)
    };
    match removed {
        Err(e) if e.kind() != io::ErrorKind::NotFound => Err(e),
        _ => Ok(()),
    }
}

/// TAP devices, through the TUN driver's ioctls.
pub mod tap {
    use nix::fcntl::{open, OFlag};
    use nix::sys::stat::Mode;
    use std::io;
    use std::os::fd::{AsRawFd, OwnedFd};
    use std::path::Path;

    const TUN_TYPE: u8 = b'T';
    nix::ioctl_write_ptr_bad!(
        tunsetiff,
        nix::request_code_write!(TUN_TYPE, 202, size_of::<libc::c_int>()),
        libc::ifreq
    );
    nix::ioctl_write_int_bad!(
        tunsetpersist,
        nix::request_code_write!(TUN_TYPE, 203, size_of::<libc::c_int>())
    );
    nix::ioctl_write_int_bad!(
        tunsetowner,
        nix::request_code_write!(TUN_TYPE, 204, size_of::<libc::c_int>())
    );
    nix::ioctl_write_int_bad!(
        tunsetgroup,
        nix::request_code_write!(TUN_TYPE, 206, size_of::<libc::c_int>())
    );

    /// Opens the TAP device `name`, creating it if it does not exist.
    fn attach(name: &str) -> io::Result<OwnedFd> {
        if name.is_empty() || name.len() >= libc::IFNAMSIZ {
            return Err(io::Error::new(
                io::ErrorKind::InvalidInput,
                format!("bad TAP device name {name:?}"),
            ));
        }
        let fd = open(
            "/dev/net/tun",
            OFlag::O_RDWR | OFlag::O_CLOEXEC,
            Mode::empty(),
        )?;
        // SAFETY: ifreq is plain data; all zeroes is a valid value.
        let mut ifr: libc::ifreq = unsafe { std::mem::zeroed() };
        for (dst, src) in ifr.ifr_name.iter_mut().zip(name.bytes()) {
            *dst = src as libc::c_char;
        }
        ifr.ifr_ifru.ifru_flags = (libc::IFF_TAP | libc::IFF_NO_PI) as libc::c_short;
        // SAFETY: the fd is the TUN device and ifr outlives the call.
        unsafe { tunsetiff(fd.as_raw_fd(), &ifr) }?;
        Ok(fd)
    }

    /// Makes the TAP device `name` persistent and `uid`'s, so that a
    /// Firecracker running as `uid` can attach to it. Returns whether it
    /// was created.
    ///
    /// The descriptor that does it holds the device's one queue: no child
    /// of this process may inherit it (`fork_gate`), or the device stays
    /// busy for the microVM until the child closes the copy.
    pub fn ensure(name: &str, uid: u32) -> io::Result<bool> {
        let existed = Path::new("/sys/class/net").join(name).exists();
        let _no_forks = feos_utils::fork_gate::no_forks();
        let fd = attach(name)?;
        let raw = fd.as_raw_fd();
        // SAFETY: the fd is attached to the TAP device.
        unsafe {
            tunsetowner(raw, uid as libc::c_int)?;
            tunsetgroup(raw, uid as libc::c_int)?;
            tunsetpersist(raw, 1)?;
        }
        drop(fd);
        Ok(!existed)
    }

    /// Deletes the persistent TAP device `name`, over rtnetlink
    /// (RTM_DELLINK by its name), not through a descriptor of its own: one
    /// would have to be closed under `fork_gate::no_forks`, and the close
    /// of the last one unregisters the device, which waits for every
    /// reference to it to go, as long as that takes, and would hold every
    /// fork of feosd meanwhile.
    pub fn delete(name: &str) -> io::Result<()> {
        let device = Path::new("/sys/class/net").join(name);
        if !device.exists() {
            return Ok(());
        }
        if name.is_empty() || name.len() >= libc::IFNAMSIZ || !device.join("tun_flags").exists() {
            return Err(io::Error::new(
                io::ErrorKind::InvalidInput,
                format!("{name:?} is no TAP device"),
            ));
        }
        match delete_link(name) {
            // Gone meanwhile.
            Err(e) if e.raw_os_error() == Some(libc::ENODEV) => Ok(()),
            deleted => deleted,
        }
    }

    /// Sends RTM_DELLINK for the device `name` and reads the kernel's
    /// acknowledgement.
    fn delete_link(name: &str) -> io::Result<()> {
        use nix::sys::socket::{
            recv, send, socket, AddressFamily, MsgFlags, SockFlag, SockProtocol, SockType,
        };
        const NLMSG_HDRLEN: usize = 16;
        const IFINFOMSG_LEN: usize = 16;
        // The name, NUL-terminated, in an attribute padded to 4 bytes.
        let attribute_len = 4 + name.len() + 1;
        let len = NLMSG_HDRLEN + IFINFOMSG_LEN + attribute_len.next_multiple_of(4);
        let mut message = Vec::with_capacity(len);
        // struct nlmsghdr: length, type, flags, sequence, port.
        message.extend_from_slice(&(len as u32).to_ne_bytes());
        message.extend_from_slice(&libc::RTM_DELLINK.to_ne_bytes());
        message.extend_from_slice(&((libc::NLM_F_REQUEST | libc::NLM_F_ACK) as u16).to_ne_bytes());
        message.extend_from_slice(&1u32.to_ne_bytes());
        message.extend_from_slice(&0u32.to_ne_bytes());
        // struct ifinfomsg: family, padding, type, index 0 (by name),
        // flags, change.
        message.extend_from_slice(&[libc::AF_UNSPEC as u8, 0]);
        message.extend_from_slice(&0u16.to_ne_bytes());
        message.extend_from_slice(&0i32.to_ne_bytes());
        message.extend_from_slice(&0u32.to_ne_bytes());
        message.extend_from_slice(&0u32.to_ne_bytes());
        // struct rtattr: length, IFLA_IFNAME; the name.
        message.extend_from_slice(&(attribute_len as u16).to_ne_bytes());
        message.extend_from_slice(&libc::IFLA_IFNAME.to_ne_bytes());
        message.extend_from_slice(name.as_bytes());
        message.resize(len, 0);

        let socket = socket(
            AddressFamily::Netlink,
            SockType::Raw,
            SockFlag::SOCK_CLOEXEC,
            SockProtocol::NetlinkRoute,
        )?;
        send(socket.as_raw_fd(), &message, MsgFlags::empty())?;
        let mut reply = [0u8; 1024];
        let read = loop {
            match recv(socket.as_raw_fd(), &mut reply, MsgFlags::empty()) {
                Err(nix::errno::Errno::EINTR) => continue,
                read => break read?,
            }
        };
        // struct nlmsghdr, NLMSG_ERROR, then struct nlmsgerr: its error,
        // 0 for the acknowledgement, or a negative errno.
        let field = |at: usize, size: usize| reply.get(at..at + size).filter(|_| at + size <= read);
        let kind = field(4, 2).map(|b| u16::from_ne_bytes([b[0], b[1]]));
        let error = field(NLMSG_HDRLEN, 4).map(|b| i32::from_ne_bytes([b[0], b[1], b[2], b[3]]));
        match (kind, error) {
            (Some(kind), Some(0)) if kind == libc::NLMSG_ERROR as u16 => Ok(()),
            (Some(kind), Some(error)) if kind == libc::NLMSG_ERROR as u16 => {
                Err(io::Error::from_raw_os_error(-error))
            }
            _ => Err(io::Error::new(
                io::ErrorKind::InvalidData,
                format!("no acknowledgement of the deletion of {name}"),
            )),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_manifest_survives_a_round_trip() {
        let dir = tempfile::tempdir().unwrap();
        let manifest = Manifest {
            uid: UID_BASE + 3,
            vmm: Some(Vmm {
                firecracker: PathBuf::from("/usr/lib/feos/firecracker/1.17.0/firecracker"),
                jailer: PathBuf::from("/usr/lib/feos/firecracker/1.17.0/jailer"),
            }),
            cpu_weight: cpu_weight(2),
            links: vec![
                Link {
                    source: PathBuf::from("/var/lib/feos/images/x/vmlinuz"),
                    name: "vmlinuz".to_string(),
                    disk: false,
                },
                Link {
                    source: PathBuf::from("/data.img"),
                    name: "disk0.img".to_string(),
                    disk: true,
                },
            ],
            taps: vec!["tap0".to_string()],
            created_taps: vec![],
        };
        let path = dir.path().join(MANIFEST);
        manifest.write(&path).unwrap();
        assert_eq!(Manifest::read(&path).unwrap(), manifest);
        assert_eq!(manifest.links[1].jailed(), "/disk0.img");
        // A VM that never booted has no VMM yet.
        let fresh = Manifest {
            vmm: None,
            ..manifest
        };
        fresh.write(&path).unwrap();
        assert_eq!(Manifest::read(&path).unwrap(), fresh);
    }

    #[test]
    fn the_lowest_free_id_is_taken_and_one_given_back_is_free_once() {
        let taken = BTreeSet::from([UID_BASE, UID_BASE + 2, 7]);
        let mut free = Free::but(&taken);
        assert_eq!(free.take(), Some(UID_BASE + 1));
        assert_eq!(free.take(), Some(UID_BASE + 3));
        free.give_back(UID_BASE + 2);
        // Twice, as two releases of one jail might: still once.
        free.give_back(UID_BASE + 1);
        free.give_back(UID_BASE + 1);
        // Free already, and no jail's.
        free.give_back(UID_BASE + 9);
        free.give_back(7);
        free.give_back(u32::MAX);
        let next: Vec<u32> = std::iter::from_fn(|| free.take()).take(5).collect();
        assert_eq!(
            next,
            [1, 2, 4, 5, 6].map(|n| UID_BASE + n),
            "each ID once, the lowest first"
        );

        // The last ID is u32::MAX - 1, as before.
        let mut free = Free::but(&BTreeSet::from([u32::MAX]));
        assert_eq!(free.0.pop_last(), Some((UID_BASE, u32::MAX)));
        free.0.insert(u32::MAX - 2, u32::MAX);
        assert_eq!(free.take(), Some(u32::MAX - 2));
        assert_eq!(free.take(), Some(u32::MAX - 1));
        assert_eq!(free.take(), None);
    }

    /// After a start of feosd: the IDs of the jails there are, whose VMs
    /// may run on, are not handed out again.
    #[test]
    fn the_jails_there_are_keep_their_ids() {
        let dir = tempfile::tempdir().unwrap();
        let base = dir.path().join("vms");
        for (id, uid) in [("a", UID_BASE), ("b", UID_BASE + 1), ("c", UID_BASE + 3)] {
            let jail = base.join(crate::FIRECRACKER_BIN).join(id);
            fs::create_dir_all(&jail).unwrap();
            Manifest {
                uid,
                ..Default::default()
            }
            .write(&jail.join(MANIFEST))
            .unwrap();
        }
        // One whose create did not get as far as its manifest.
        fs::create_dir_all(base.join(crate::FIRECRACKER_BIN).join("d")).unwrap();
        let bases = [base.clone(), dir.path().join("a place without VMs")];
        let mut free = Free::but(&taken(&bases).unwrap());
        assert_eq!(free.take(), Some(UID_BASE + 2));
        assert_eq!(free.take(), Some(UID_BASE + 4));

        // Released, its manifest is gone: its ID is free again, once.
        let jail = base.join(crate::FIRECRACKER_BIN).join("b");
        assert_eq!(release("b", &jail), Some(UID_BASE + 1));
        assert_eq!(release("b", &jail), None);
        let mut free = Free::but(&taken(&bases).unwrap());
        assert_eq!(free.take(), Some(UID_BASE + 1));
        assert_eq!(free.take(), Some(UID_BASE + 2));
    }

    /// Without a cgroup: what the child is given, and its failed exec.
    /// Into a cgroup needs root: `a_child_is_made_in_its_cgroup`, and
    /// `make test-pods`, whose pods' jailers are made in their cgroups.
    #[test]
    fn a_spawned_child_gets_its_streams_a_session_and_default_signals() {
        let dir = tempfile::tempdir().unwrap();
        let input = dir.path().join("in");
        fs::write(&input, b"line\n").unwrap();
        let stdin = File::open(&input).unwrap();
        let stdout = File::create(dir.path().join("out")).unwrap();
        let stderr = File::create(dir.path().join("err")).unwrap();
        // The shell's own /proc entries, by builtins: its session is the
        // sixth field of its stat, and SIGPIPE is bit 13 of SigIgn, which
        // this test binary sets, as Rust does.
        let script = r#"
            read -r line; echo "$line"
            read -r stat < /proc/self/stat; set -- $stat; echo "$1 $6"
            while read -r key value; do
                [ "$key" = SigIgn: ] && echo "$value"
            done < /proc/self/status
            echo oops >&2; exit 3"#;
        let args = ["-c", script].map(OsString::from);
        let pid = spawn_in_cgroup(
            Path::new("/bin/sh"),
            &args,
            None,
            [&stdin, &stdout, &stderr],
        )
        .unwrap();
        let status = nix::sys::wait::waitpid(nix::unistd::Pid::from_raw(pid), None).unwrap();
        assert_eq!(
            status,
            nix::sys::wait::WaitStatus::Exited(nix::unistd::Pid::from_raw(pid), 3)
        );
        let out = fs::read_to_string(dir.path().join("out")).unwrap();
        let lines: Vec<&str> = out.lines().collect();
        assert_eq!(lines[0], "line");
        assert_eq!(lines[1], format!("{pid} {pid}"), "a session of its own");
        let ignored = u64::from_str_radix(lines[2], 16).unwrap();
        assert_eq!(ignored & (1 << (libc::SIGPIPE - 1)), 0, "SIGPIPE ignored");
        assert_eq!(
            fs::read_to_string(dir.path().join("err")).unwrap(),
            "oops\n"
        );

        let missing = spawn_in_cgroup(
            &dir.path().join("none"),
            &[],
            None,
            [&stdin, &stdout, &stderr],
        );
        assert!(
            matches!(&missing, Err(Spawn::Exec(e)) if e.kind() == io::ErrorKind::NotFound),
            "{missing:?}"
        );
        // A cgroup that is not there makes no process.
        let nowhere = spawn_in_cgroup(
            Path::new("/bin/true"),
            &[],
            Some(&dir.path().join("cgroup")),
            [&stdin, &stdout, &stderr],
        );
        assert!(matches!(nowhere, Err(Spawn::Refused(_))), "{nowhere:?}");
    }

    /// As root, with cgroup v2: `sudo <the test binary> --ignored
    /// a_child_is_made_in_its_cgroup`. The child is made in the cgroup it
    /// is given, one below this process's that the test makes and
    /// removes: clone3 with CLONE_INTO_CGROUP, not the jailer's move.
    #[test]
    #[ignore = "needs root and cgroup v2"]
    fn a_child_is_made_in_its_cgroup() {
        assert!(nix::unistd::geteuid().is_root(), "run this as root");
        let own = fs::read_to_string("/proc/self/cgroup").unwrap();
        let own = own
            .lines()
            .find_map(|line| line.strip_prefix("0::"))
            .expect("cgroup v2");
        let relative = format!(
            "{}/feos-spawn-test-{}",
            own.trim_end_matches('/'),
            std::process::id()
        );
        let cgroup = Path::new(CGROUP_ROOT).join(relative.trim_start_matches('/'));
        fs::create_dir(&cgroup).unwrap();
        let null = File::options()
            .read(true)
            .write(true)
            .open("/dev/null")
            .unwrap();
        let spawned = spawn_in_cgroup(
            Path::new("/bin/sleep"),
            &["60".into()],
            Some(&cgroup),
            [&null, &null, &null],
        );
        let seen = spawned.as_ref().ok().map(|&pid| {
            let seen = fs::read_to_string(format!("/proc/{pid}/cgroup"));
            let pid = nix::unistd::Pid::from_raw(pid);
            let _ = nix::sys::signal::kill(pid, nix::sys::signal::Signal::SIGKILL);
            let _ = nix::sys::wait::waitpid(pid, None);
            seen
        });
        fs::remove_dir(&cgroup).unwrap();
        let seen = seen.unwrap_or_else(|| panic!("nothing was made: {spawned:?}"));
        assert_eq!(seen.unwrap(), format!("0::{relative}\n"));
    }

    #[test]
    fn vms_share_the_cpu_by_their_vcpus() {
        assert_eq!(cpu_weight(2), 200);
        assert_eq!(cpu_weight(0), 1);
        assert_eq!(cpu_weight(1000), 10_000);
    }

    #[test]
    fn a_file_is_linked_into_the_chroot_and_removed_again() {
        let dir = tempfile::tempdir().unwrap();
        let root = dir.path().join("root");
        fs::create_dir(&root).unwrap();
        let source = dir.path().join("vmlinuz");
        fs::write(&source, b"kernel").unwrap();
        let link = Link {
            source: source.clone(),
            name: "vmlinuz".to_string(),
            disk: false,
        };
        let uid = nix::unistd::getuid().as_raw();
        place(&root, &link, uid).unwrap();
        // Again, as every start does.
        place(&root, &link, uid).unwrap();
        assert_eq!(fs::read(root.join("vmlinuz")).unwrap(), b"kernel");
        unlink(&root.join("vmlinuz")).unwrap();
        assert!(!root.join("vmlinuz").exists());
        assert!(source.exists());
    }

    /// Needs root and a mount namespace of its own:
    /// `sudo unshare -m cargo test -p microvm-service -- --ignored bind_mounted`.
    /// The source sits under a bind mount of the chroot's own filesystem,
    /// as /var/lib/feos/dist does in the feos-node pod: hard_link fails
    /// with EXDEV, place bind mounts, and the next start must unmount it
    /// although the devices are the same.
    #[test]
    #[ignore = "needs root and a mount namespace (unshare -m)"]
    fn a_file_bind_mounted_from_the_same_filesystem_is_placed_again() {
        mount(
            None::<&str>,
            "/",
            None::<&str>,
            MsFlags::MS_REC | MsFlags::MS_PRIVATE,
            None::<&str>,
        )
        .unwrap();
        let dir = tempfile::tempdir().unwrap();
        let root = dir.path().join("root");
        let dist = dir.path().join("dist");
        let bound = dir.path().join("bound");
        for d in [&root, &dist, &bound] {
            fs::create_dir(d).unwrap();
        }
        fs::write(dist.join("vmlinuz"), b"kernel").unwrap();
        mount(
            Some(&dist),
            &bound,
            None::<&str>,
            MsFlags::MS_BIND,
            None::<&str>,
        )
        .unwrap();
        let link = Link {
            source: bound.join("vmlinuz"),
            name: "vmlinuz".to_string(),
            disk: false,
        };
        place(&root, &link, 0).unwrap();
        assert_eq!(
            fs::metadata(root.join("vmlinuz")).unwrap().dev(),
            fs::metadata(&root).unwrap().dev(),
            "the bind mount comes from the chroot's own filesystem"
        );
        // Again, as every start does: EBUSY before the fix.
        place(&root, &link, 0).unwrap();
        assert_eq!(fs::read(root.join("vmlinuz")).unwrap(), b"kernel");
        unlink(&root.join("vmlinuz")).unwrap();
        assert!(!root.join("vmlinuz").exists());
        umount2(&bound, MntFlags::MNT_DETACH).unwrap();
    }
}
