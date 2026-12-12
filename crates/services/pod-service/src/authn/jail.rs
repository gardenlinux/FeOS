// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

//! A pod's `feos-authn`, started in its jail (ADR 0014, "The jail"): a
//! session of its own, a mount namespace whose root is a read-only
//! directory of the pod's that holds `/etc/resolv.conf`, naming the node's
//! upstream resolvers (`--dns-upstream`), and `/etc/hosts` alone; its
//! descriptors 0 and 1 on `/dev/null`, 2 `feosd`'s stderr, 3 the
//! audit file and 4 the control socket's listener and no other, rlimits, no
//! capabilities in any set, `no_new_privs`, and a user and group of its own
//! per running pod, with no supplementary groups. The binary is opened
//! before and executed from its descriptor, since the new root has none.
//!
//! `feos-authn` itself installs its seccomp allowlist and drops what it
//! may again (docs/architecture/authn.md, "The jail"). Not yet: the
//! network namespace that reaches only the internet (a veth and blackhole
//! routes) and the cgroup with `pids.max` and a memory limit; the process
//! dials from the node's namespace until then, checks every address
//! itself, and has `RLIMIT_NPROC` and `RLIMIT_AS` for limits.
//!
//! Between the fork and the exec the child makes raw system calls alone,
//! each async-signal-safe, as the child of a process with threads must:
//! everything it needs is allocated before the fork.

use nix::fcntl::{open, OFlag};
use nix::sys::stat::Mode;
use std::ffi::CString;
use std::io;
use std::os::fd::{AsRawFd, FromRawFd, OwnedFd, RawFd};
use std::os::unix::ffi::OsStrExt;
use std::path::{Path, PathBuf};

/// The first user and group ID of the processes; one per running pod
/// above it. Far above the microVMs' (from 1,000,000).
pub const UID_BASE: u32 = 2_000_000_000;
/// The processes' IDs at most.
pub const UID_COUNT: u32 = 1_000_000;
/// The descriptors the process is handed.
pub const AUDIT_FD: RawFd = 3;
pub const CONTROL_FD: RawFd = 4;
/// Where the binary's descriptor sits until the exec, which closes it.
const BINARY_FD: RawFd = 5;

/// The limits of the process: (resource, soft and hard).
const RLIMITS: [(libc::c_int, u64); 5] = [
    (libc::RLIMIT_CORE as libc::c_int, 0),
    (libc::RLIMIT_NOFILE as libc::c_int, 4096),
    // Threads count; the user is the process's alone.
    (libc::RLIMIT_NPROC as libc::c_int, 512),
    (libc::RLIMIT_AS as libc::c_int, 4 << 30),
    (libc::RLIMIT_MEMLOCK as libc::c_int, 64 << 10),
];

/// The kernel's `struct rlimit64`, as `prlimit64(2)` takes it: the libc
/// crate has it for glibc alone.
#[repr(C)]
struct Rlimit64 {
    current: u64,
    max: u64,
}

/// What a start needs.
pub struct Start<'a> {
    pub binary: &'a Path,
    pub pod_id: &'a str,
    /// The type of the pod's identity key.
    pub key_type: super::KeyType,
    pub audit: &'a OwnedFd,
    pub control: &'a OwnedFd,
    /// The empty directory the new root is mounted on.
    pub root: &'a Path,
    /// The process's user and group; none: this process's, without the
    /// mount namespace, for tests.
    pub uid: Option<u32>,
}

/// The step of the start a child that exits with `128 - code` failed at.
pub fn failed_step(code: i32) -> Option<&'static str> {
    STEPS.get(usize::try_from(128 - code).ok()?).copied()
}

const STEPS: [&str; 13] = [
    "",
    "setsid",
    "the mount namespace",
    "making the mounts private",
    "mounting the root",
    "pivot_root",
    "its descriptors",
    "the rlimits",
    "dropping the bounding set",
    "the groups",
    "the user",
    "no_new_privs and the capabilities",
    "the exec",
];

/// Starts the process; returns its pid.
pub fn spawn(start: &Start<'_>) -> io::Result<i32> {
    let binary = open(
        start.binary,
        OFlag::O_RDONLY | OFlag::O_CLOEXEC,
        Mode::empty(),
    )
    .map_err(|e| {
        io::Error::new(
            io::Error::from(e).kind(),
            format!("{}: {e}", start.binary.display()),
        )
    })?;
    let null = open("/dev/null", OFlag::O_RDWR | OFlag::O_CLOEXEC, Mode::empty())?;
    let cstring = |s: &str| CString::new(s).map_err(io::Error::other);
    let key_type = start
        .key_type
        .arg()
        .map(|t| ["--key-type", t])
        .into_iter()
        .flatten();
    let argv: Vec<CString> = [
        "feos-authn",
        "--pod-id",
        start.pod_id,
        "--control-fd",
        "4",
        "--audit-fd",
        "3",
    ]
    .into_iter()
    .chain(key_type)
    .map(cstring)
    .collect::<io::Result<_>>()?;
    let envp: Vec<CString> = ["RUST_LOG", "RUST_BACKTRACE"]
        .into_iter()
        .filter_map(|name| Some(format!("{name}={}", std::env::var(name).ok()?)))
        .map(|entry| cstring(&entry))
        .collect::<io::Result<_>>()?;
    let pointers = |strings: &[CString]| -> Vec<*const libc::c_char> {
        strings
            .iter()
            .map(|s| s.as_ptr())
            .chain(std::iter::once(std::ptr::null()))
            .collect()
    };
    let (argv_p, envp_p) = (pointers(&argv), pointers(&envp));
    let root = CString::new(start.root.as_os_str().as_bytes()).map_err(io::Error::other)?;
    let (dot, slash, empty) = (c".", c"/", c"");
    let fds = [
        start.audit.as_raw_fd(),
        start.control.as_raw_fd(),
        binary.as_raw_fd(),
    ];
    let jail = start.uid;

    // The child gets none of the descriptors kept from children
    // (`fork_gate`), such as a TAP device's that another pod's microVM is
    // about to attach to.
    let fork = feos_utils::fork_gate::forking();
    // SAFETY: the child makes async-signal-safe calls alone, on memory
    // allocated before the fork, and execs or exits.
    let pid = unsafe { libc::fork() };
    if pid != 0 {
        let forked = match pid {
            ..0 => Err(io::Error::last_os_error()),
            pid => Ok(pid),
        };
        drop(fork);
        return forked;
    }
    // The child.
    unsafe {
        let fail = |step: i32| -> ! {
            let message = b"feos-authn: the jail failed\n";
            libc::write(2, message.as_ptr().cast(), message.len());
            libc::_exit(128 - step)
        };
        let mut signals = std::mem::MaybeUninit::<libc::sigset_t>::uninit();
        libc::sigemptyset(signals.as_mut_ptr());
        libc::sigprocmask(libc::SIG_SETMASK, signals.as_ptr(), std::ptr::null_mut());
        libc::signal(libc::SIGPIPE, libc::SIG_DFL);
        if libc::setsid() < 0 {
            fail(1);
        }
        // Above every target first, so that moving one closes no other.
        let mut copies = [-1; 3];
        for (copy, fd) in copies.iter_mut().zip(fds) {
            *copy = libc::fcntl(fd, libc::F_DUPFD_CLOEXEC, 16);
            if *copy < 0 {
                fail(6);
            }
        }
        // dup2 leaves the new descriptor open across the exec. The
        // binary's is closed on exec, which an ELF binary does not need;
        // without the jail it stays open, for a script's interpreter.
        if libc::dup2(null.as_raw_fd(), 0) < 0
            || libc::dup2(null.as_raw_fd(), 1) < 0
            || libc::dup2(copies[0], AUDIT_FD) < 0
            || libc::dup2(copies[1], CONTROL_FD) < 0
            || libc::dup2(copies[2], BINARY_FD) < 0
            || (jail.is_some() && libc::fcntl(BINARY_FD, libc::F_SETFD, libc::FD_CLOEXEC) < 0)
        {
            fail(6);
        }
        // Everything else, before the slow steps of the jail: the mount
        // namespace copies every mount of the node's, and the process
        // would hold this process's descriptors meanwhile. An old kernel
        // without close_range keeps what is closed on exec anyway.
        libc::syscall(libc::SYS_close_range, BINARY_FD + 1, u32::MAX, 0);
        if jail.is_some() {
            if libc::unshare(libc::CLONE_NEWNS) != 0 {
                fail(2);
            }
            if libc::mount(
                std::ptr::null(),
                slash.as_ptr(),
                std::ptr::null(),
                libc::MS_REC | libc::MS_PRIVATE,
                std::ptr::null(),
            ) != 0
            {
                fail(3);
            }
            // The root's directory on itself, read-only.
            if libc::mount(
                root.as_ptr(),
                root.as_ptr(),
                std::ptr::null(),
                libc::MS_BIND,
                std::ptr::null(),
            ) != 0
                || libc::mount(
                    std::ptr::null(),
                    root.as_ptr(),
                    std::ptr::null(),
                    libc::MS_BIND
                        | libc::MS_REMOUNT
                        | libc::MS_RDONLY
                        | libc::MS_NOSUID
                        | libc::MS_NODEV
                        | libc::MS_NOEXEC,
                    std::ptr::null(),
                ) != 0
            {
                fail(4);
            }
            if libc::chdir(root.as_ptr()) != 0
                || libc::syscall(libc::SYS_pivot_root, dot.as_ptr(), dot.as_ptr()) != 0
                || libc::umount2(dot.as_ptr(), libc::MNT_DETACH) != 0
                || libc::chdir(slash.as_ptr()) != 0
            {
                fail(5);
            }
        }
        for (resource, limit) in RLIMITS {
            let limit = Rlimit64 {
                current: limit,
                max: limit,
            };
            if libc::syscall(
                libc::SYS_prlimit64,
                0,
                resource,
                &limit as *const Rlimit64,
                std::ptr::null_mut::<Rlimit64>(),
            ) != 0
            {
                fail(7);
            }
        }
        if let Some(uid) = jail {
            for capability in 0..64 {
                // Past the last capability the kernel knows: EINVAL.
                if libc::prctl(libc::PR_CAPBSET_DROP, capability, 0, 0, 0) != 0
                    && *libc::__errno_location() != libc::EINVAL
                {
                    fail(8);
                }
            }
            if libc::syscall(libc::SYS_setgroups, 0, std::ptr::null::<libc::gid_t>()) != 0
                || libc::syscall(libc::SYS_setresgid, uid, uid, uid) != 0
            {
                fail(9);
            }
            if libc::syscall(libc::SYS_setresuid, uid, uid, uid) != 0 {
                fail(10);
            }
        }
        if libc::prctl(libc::PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0) != 0 {
            fail(11);
        }
        if jail.is_some() {
            // The user change cleared the permitted and effective sets;
            // the inheritable one goes too.
            let mut header = CapHeader {
                version: CAPABILITY_VERSION_3,
                pid: 0,
            };
            let data = [CapData::default(); 2];
            if libc::syscall(
                libc::SYS_capset,
                &mut header as *mut CapHeader,
                data.as_ptr(),
            ) != 0
            {
                fail(11);
            }
        }
        libc::syscall(
            libc::SYS_execveat,
            BINARY_FD,
            empty.as_ptr(),
            argv_p.as_ptr(),
            envp_p.as_ptr(),
            libc::AT_EMPTY_PATH,
        );
        fail(12)
    }
}

const CAPABILITY_VERSION_3: u32 = 0x2008_0522;

#[repr(C)]
struct CapHeader {
    version: u32,
    pid: i32,
}

#[repr(C)]
#[derive(Clone, Copy, Default)]
struct CapData {
    effective: u32,
    permitted: u32,
    inheritable: u32,
}

/// The time the process `pid` started, in clock ticks since the boot
/// (`/proc/<pid>/stat`'s 22nd field): with the pid, what names a process.
pub fn start_time(pid: i32) -> Option<u64> {
    let stat = std::fs::read_to_string(format!("/proc/{pid}/stat")).ok()?;
    // "pid (comm) state ppid …": comm may hold spaces and parentheses.
    let (_, rest) = stat.rsplit_once(')')?;
    rest.split_whitespace().nth(19)?.parse().ok()
}

/// A descriptor of the process `pid` that is readable once it exited:
/// for a child as for one a `feosd` before this one started.
pub fn pidfd(pid: i32) -> io::Result<OwnedFd> {
    // SAFETY: a plain system call; the descriptor is new and ours.
    let fd = unsafe { libc::syscall(libc::SYS_pidfd_open, pid, 0) };
    if fd < 0 {
        return Err(io::Error::last_os_error());
    }
    // SAFETY: pidfd_open returned it, open and ours alone.
    Ok(unsafe { OwnedFd::from_raw_fd(fd as RawFd) })
}

/// The process `pid` started at `start`, if it still runs, as a pidfd.
pub fn find(pid: i32, start: u64) -> Option<OwnedFd> {
    // The descriptor first: a pid that is reused after it names another
    // process than the descriptor.
    let fd = pidfd(pid).ok()?;
    (start_time(pid) == Some(start)).then_some(fd)
}

/// The directory the process's root is, in the pod's directory: `etc/`
/// with `resolv.conf`, naming `resolvers`, for the libc's resolver, and
/// `hosts`; nothing else. Written anew at every start.
pub fn root_dir(pod_dir: &Path, resolvers: &[std::net::IpAddr]) -> io::Result<PathBuf> {
    use std::os::unix::fs::{DirBuilderExt, PermissionsExt};
    let root = pod_dir.join("authn-root");
    let etc = root.join("etc");
    // Writable while it is written, read-only for the process.
    let mode =
        |dir: &Path, mode| std::fs::set_permissions(dir, std::fs::Permissions::from_mode(mode));
    for dir in [&root, &etc] {
        match std::fs::DirBuilder::new().mode(0o755).create(dir) {
            Err(e) if e.kind() != io::ErrorKind::AlreadyExists => return Err(e),
            _ => {}
        }
        mode(dir, 0o755)?;
    }
    let mut resolv = String::from("# The node's upstream resolvers, for feos-authn.\n");
    for resolver in resolvers {
        resolv.push_str(&format!("nameserver {resolver}\n"));
    }
    resolv.push_str("options timeout:2 attempts:2\n");
    let hosts = "127.0.0.1 localhost\n::1 localhost\n";
    for (name, content) in [("resolv.conf", resolv.as_str()), ("hosts", hosts)] {
        let path = etc.join(name);
        let temporary = etc.join(format!(".{name}.new"));
        std::fs::write(&temporary, content)?;
        std::fs::set_permissions(&temporary, std::fs::Permissions::from_mode(0o444))?;
        std::fs::rename(&temporary, &path)?;
    }
    mode(&etc, 0o555)?;
    mode(&root, 0o555)?;
    Ok(root)
}

/// Makes the root's directory writable again, for it to be removed with
/// the pod's directory.
pub fn unlock_root(pod_dir: &Path) {
    use std::os::unix::fs::PermissionsExt;
    let root = pod_dir.join("authn-root");
    for dir in [root.clone(), root.join("etc")] {
        let _ = std::fs::set_permissions(dir, std::fs::Permissions::from_mode(0o755));
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::io::Read;

    #[test]
    fn a_start_time_names_a_process() {
        let own = std::process::id() as i32;
        let start = start_time(own).unwrap();
        assert!(find(own, start).is_some());
        assert!(find(own, start + 1).is_none());
        assert!(start_time(i32::MAX).is_none());
        assert_eq!(failed_step(128 - 5), Some("pivot_root"));
        assert_eq!(failed_step(0), None);
    }

    /// A start without the jail, as the tests run it: the arguments, and
    /// the descriptors where the process expects them and no others.
    #[test]
    fn the_process_gets_its_arguments_and_its_descriptors_alone() {
        let dir = tempfile::tempdir().unwrap();
        let script = dir.path().join("fake");
        std::fs::write(
            &script,
            "#!/bin/sh\necho \"$*\" >&3\nfor fd in 4 6 7 8 9 16 17 18; do\n  \
             [ -e /proc/$$/fd/$fd ] && echo \"open $fd\" >&3\ndone\nexit 0\n",
        )
        .unwrap();
        std::fs::set_permissions(&script, std::os::unix::fs::PermissionsExt::from_mode(0o755))
            .unwrap();
        let (mut ours, audit) = std::os::unix::net::UnixStream::pair().unwrap();
        let (_control_ours, control) = std::os::unix::net::UnixStream::pair().unwrap();
        let (audit, control) = (OwnedFd::from(audit), OwnedFd::from(control));
        let root = root_dir(dir.path(), &["192.0.2.53".parse().unwrap()]).unwrap();
        let pid = spawn(&Start {
            binary: &script,
            pod_id: "p",
            key_type: super::super::KeyType::Ed25519,
            audit: &audit,
            control: &control,
            root: &root,
            uid: None,
        })
        .unwrap();
        drop((audit, control));
        let mut said = String::new();
        ours.read_to_string(&mut said).unwrap();
        let status = nix::sys::wait::waitpid(nix::unistd::Pid::from_raw(pid), None).unwrap();
        assert_eq!(
            status,
            nix::sys::wait::WaitStatus::Exited(nix::unistd::Pid::from_raw(pid), 0)
        );
        assert_eq!(said, "--pod-id p --control-fd 4 --audit-fd 3\nopen 4\n");
    }

    /// As root (`cargo test -p pod-service jail -- --ignored`): every step
    /// of the jail is taken, up to the exec of a binary that needs a
    /// loader the empty root does not have; a static one runs.
    #[test]
    #[ignore]
    fn the_jail_takes_every_step_as_root() {
        let dir = tempfile::tempdir().unwrap();
        let (_ours, audit) = std::os::unix::net::UnixStream::pair().unwrap();
        let (_control_ours, control) = std::os::unix::net::UnixStream::pair().unwrap();
        let (audit, control) = (OwnedFd::from(audit), OwnedFd::from(control));
        let root = root_dir(dir.path(), &["192.0.2.53".parse().unwrap()]).unwrap();
        let pid = spawn(&Start {
            binary: Path::new("/bin/true"),
            pod_id: "p",
            key_type: super::super::KeyType::Ed25519,
            audit: &audit,
            control: &control,
            root: &root,
            uid: Some(UID_BASE + UID_COUNT - 1),
        })
        .unwrap();
        let status = nix::sys::wait::waitpid(nix::unistd::Pid::from_raw(pid), None).unwrap();
        let nix::sys::wait::WaitStatus::Exited(_, code) = status else {
            panic!("{status:?}");
        };
        assert!(
            code == 0 || failed_step(code) == Some("the exec"),
            "failed at {:?}",
            failed_step(code)
        );
        assert_eq!(
            std::fs::read_to_string(root.join("etc/resolv.conf")).unwrap(),
            "# The node's upstream resolvers, for feos-authn.\nnameserver 192.0.2.53\noptions timeout:2 attempts:2\n"
        );
        // A static binary runs there: glibc's ldconfig, which refuses the
        // options it is given, as itself.
        let ldconfig = Path::new("/sbin/ldconfig");
        if ldconfig.exists() {
            let pid = spawn(&Start {
                binary: ldconfig,
                pod_id: "p",
                key_type: super::super::KeyType::Ed25519,
                audit: &audit,
                control: &control,
                root: &root,
                uid: Some(UID_BASE + UID_COUNT - 1),
            })
            .unwrap();
            let status = nix::sys::wait::waitpid(nix::unistd::Pid::from_raw(pid), None).unwrap();
            let nix::sys::wait::WaitStatus::Exited(_, code) = status else {
                panic!("{status:?}");
            };
            assert_eq!(failed_step(code), None, "exit {code}");
        }
    }

    /// Whether this process has a network namespace other than the
    /// machine's.
    fn alone() -> bool {
        let namespace = |pid: &str| std::fs::read_link(format!("/proc/{pid}/ns/net")).ok();
        namespace("self") != namespace("1")
    }

    /// Attaches to the TAP device `name` as Firecracker does when it builds
    /// a microVM's network device (`Tap::open_named`).
    fn open_as_firecracker(name: &str) -> io::Result<OwnedFd> {
        nix::ioctl_write_ptr_bad!(
            tunsetiff,
            nix::request_code_write!(b'T', 202, size_of::<libc::c_int>()),
            libc::ifreq
        );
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
        ifr.ifr_ifru.ifru_flags =
            (libc::IFF_TAP | libc::IFF_NO_PI | libc::IFF_VNET_HDR) as libc::c_short;
        // SAFETY: the fd is the TUN device and ifr outlives the call.
        unsafe { tunsetiff(fd.as_raw_fd(), &ifr) }?;
        Ok(fd)
    }

    /// As root, in a network namespace and a mount namespace of its own,
    /// with /sys mounted there again for the TAP devices:
    ///
    /// ```text
    /// sudo unshare -nm sh -c 'mount -t sysfs sysfs /sys && exec <test binary> \
    ///   --ignored --exact authn::jail::tests::a_tap_device_readied_beside_a_start_is_free_for_its_microvm'
    /// ```
    ///
    /// A pod's TAP device that is readied for its microVM (the jail's
    /// `tap::ensure`) while another pod's feos-authn starts is the
    /// microVM's to attach to: the process, forked from feosd, never holds
    /// a copy of the descriptor that readied it. One that did held the
    /// device's one queue until it closed the copy, after its mount
    /// namespace was made, and Firecracker's attach failed with EBUSY
    /// (`Open tap device failed: ... Resource busy`), a third of a percent
    /// of the creates under churn on a large node. Beside both, other TAP
    /// devices come and go, as pods are taken off the network.
    #[test]
    #[ignore]
    fn a_tap_device_readied_beside_a_start_is_free_for_its_microvm() {
        use microvm_service::vmm::jail::tap;
        use std::sync::atomic::{AtomicBool, Ordering};
        use std::sync::Arc;
        assert!(nix::unistd::geteuid().is_root(), "run this as root");
        assert!(alone(), "run this in a network namespace of its own");
        let rounds: usize = std::env::var("TAP_ROUNDS")
            .ok()
            .and_then(|rounds| rounds.parse().ok())
            .unwrap_or(500);
        let stop = Arc::new(AtomicBool::new(false));
        let mut helpers = Vec::new();
        // feos-authn starts, each in its jail.
        for _ in 0..2 {
            let stop = stop.clone();
            helpers.push(std::thread::spawn(move || {
                let dir = tempfile::tempdir().unwrap();
                let (_ours, audit) = std::os::unix::net::UnixStream::pair().unwrap();
                let (_control_ours, control) = std::os::unix::net::UnixStream::pair().unwrap();
                let (audit, control) = (OwnedFd::from(audit), OwnedFd::from(control));
                let root = root_dir(dir.path(), &[]).unwrap();
                let mut started = 0;
                while !stop.load(Ordering::Relaxed) {
                    // Its exec fails in the empty root, after every step
                    // of the jail.
                    let pid = spawn(&Start {
                        binary: Path::new("/bin/true"),
                        pod_id: "p",
                        key_type: super::super::KeyType::Ed25519,
                        audit: &audit,
                        control: &control,
                        root: &root,
                        uid: Some(UID_BASE + UID_COUNT - 1),
                    })
                    .unwrap();
                    nix::sys::wait::waitpid(nix::unistd::Pid::from_raw(pid), None).unwrap();
                    started += 1;
                }
                started
            }));
        }
        // Pods taken off the network and put on it: feosd's own attach
        // to a device finds it busy as Firecracker's does.
        let busy_changes = Arc::new(std::sync::atomic::AtomicUsize::new(0));
        for churn in 0..2 {
            let (stop, busy) = (stop.clone(), busy_changes.clone());
            helpers.push(std::thread::spawn(move || {
                let name = format!("feos-churn{churn}");
                let mut changes = 0;
                while !stop.load(Ordering::Relaxed) {
                    for change in [
                        tap::ensure as fn(&str, u32) -> io::Result<bool>,
                        |name, _| tap::delete(name).map(|()| true),
                    ] {
                        while let Err(e) = change(&name, 0) {
                            assert_eq!(e.raw_os_error(), Some(libc::EBUSY), "{name}: {e}");
                            busy.fetch_add(1, Ordering::Relaxed);
                        }
                    }
                    changes += 1;
                }
                changes
            }));
        }
        // A device of each round's own: what holds it is what readied it.
        let mut busy = 0;
        for round in 0..rounds {
            let name = format!("feos-tap{round}");
            while let Err(e) = tap::ensure(&name, 0) {
                assert_eq!(e.raw_os_error(), Some(libc::EBUSY), "{name}: {e}");
                busy_changes.fetch_add(1, Ordering::Relaxed);
            }
            // Firecracker's descriptor is its own process's, which no
            // child of feosd inherits: here, as feosd's would be.
            let attached = {
                let _no_forks = feos_utils::fork_gate::no_forks();
                open_as_firecracker(&name).map(drop)
            };
            match attached {
                Ok(()) => {}
                Err(e) if e.raw_os_error() == Some(libc::EBUSY) => busy += 1,
                Err(e) => panic!("attach {name}: {e}"),
            }
            while let Err(e) = tap::delete(&name) {
                assert_eq!(e.raw_os_error(), Some(libc::EBUSY), "{name}: {e}");
                busy_changes.fetch_add(1, Ordering::Relaxed);
            }
        }
        stop.store(true, Ordering::Relaxed);
        let done: Vec<usize> = helpers.into_iter().map(|h| h.join().unwrap()).collect();
        let left: Vec<String> = std::fs::read_dir("/sys/class/net")
            .unwrap()
            .filter_map(|entry| entry.ok()?.file_name().into_string().ok())
            .filter(|name| name.starts_with("feos-"))
            .collect();
        assert!(left.is_empty(), "TAP devices left: {left:?}");
        let busy_changes = busy_changes.load(Ordering::Relaxed);
        eprintln!(
            "{rounds} attaches as Firecracker's, {busy} busy; {busy_changes} of feosd's busy; \
             beside them feos-authn starts and TAP changes: {done:?}"
        );
        assert_eq!(
            busy, 0,
            "of {rounds} attaches, {busy} found the TAP device busy"
        );
        assert_eq!(
            busy_changes, 0,
            "feosd found a TAP device busy {busy_changes} times"
        );
    }
}
