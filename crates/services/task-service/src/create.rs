// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

//! A container is created in a process of its own, which has one thread.
//!
//! libcontainer clones the container's processes with clone3(2) and goes
//! on in them without an exec: Rust code that allocates, opens files and
//! exits through libc. In the task service, whose runtime has many
//! threads, another thread may hold one of libc's locks at the moment of
//! the clone: musl's malloc's, or that of its list of open files, which
//! an exec's fork(2) holds while it forks. The clone inherits the lock
//! held, by a thread it does not have, and waits for it forever, and so
//! does the create. The task service therefore execs itself for every
//! create, as containerd execs runc: `<binary> --create-container <id>
//! <bundle> <stdout> <stderr>` has the one thread libcontainer is written
//! for; it creates the container, writes the pid of its init or why it
//! failed to stdout, and exits. The init is its child, beside the
//! intermediate process, and becomes the task service's, its
//! subreaper's, when it exits.

use crate::error::TaskError;
use crate::RUNTIME_STATE_DIR;
use feos_proto::task_service::CreateRequest;
use libcontainer::container::builder::ContainerBuilder;
use libcontainer::syscall::syscall::SyscallType;
use nix::fcntl::{fcntl, FcntlArg, OFlag};
use std::fs::{File, OpenOptions};
use std::io::{Read, Write};
use std::os::fd::OwnedFd;
use std::process::{Child, ChildStdout, Command, Stdio};

/// The argument that makes feosd or feos-guest a create's process, before
/// the container's ID, bundle, stdout and stderr.
pub const FLAG: &str = "--create-container";

/// Starts the process that creates the container of `req`. Blocks while it
/// forks.
pub(crate) fn spawn(req: &CreateRequest) -> Result<Child, TaskError> {
    spawn_self(&[
        FLAG,
        &req.container_id,
        &req.bundle_path,
        &req.stdout_path,
        &req.stderr_path,
    ])
    .map_err(|e| TaskError::Internal(format!("the create's process: {e}")))
}

/// Starts this binary with `args`, the process of a create or of a start
/// (crate::start), with its stdout piped. Blocks while it forks.
pub(crate) fn spawn_self(args: &[&str]) -> std::io::Result<Child> {
    // The binary that runs, even where an upgrade has replaced its file.
    Command::new("/proc/self/exe")
        .args(args)
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .spawn()
}

/// Waits for the create's process `child` of container `id` to exit;
/// returns the pid of the container's init.
pub(crate) async fn created(id: &str, child: Child) -> Result<i32, TaskError> {
    let (code, said) = finished(child).await;
    match code {
        0 => said
            .parse()
            .map_err(|_| TaskError::Internal(format!("create {id}: its process wrote {said:?}"))),
        _ if said.is_empty() => Err(TaskError::Runtime(format!(
            "create {id}: its process exited with code {code}"
        ))),
        _ => Err(TaskError::Runtime(said)),
    }
}

/// Waits for `child`, the process of a create or of a start, to exit;
/// returns its exit code and what it wrote to stdout.
pub(crate) async fn finished(mut child: Child) -> (i32, String) {
    let stdout = child.stdout.take();
    // The reaper owns waitpid in the task service.
    let code = feos_utils::reaper::wait_for_exit(child.id() as i32).await;
    (code, stdout.map(written).unwrap_or_default())
}

/// What a process that exited wrote to `stdout`. Read without waiting for
/// its end: the container's processes may hold it still.
fn written(stdout: ChildStdout) -> String {
    let fd = OwnedFd::from(stdout);
    if let Ok(flags) = fcntl(&fd, FcntlArg::F_GETFL) {
        let _ = fcntl(
            &fd,
            FcntlArg::F_SETFL(OFlag::from_bits_retain(flags) | OFlag::O_NONBLOCK),
        );
    }
    let mut text = Vec::new();
    // Ends with EAGAIN once the pipe is empty, with what was in it.
    let _ = File::from(fd).read_to_end(&mut text);
    String::from_utf8_lossy(&text).trim().to_string()
}

/// Makes this process a create's, if its arguments say so: creates the
/// container, writes the pid of its init or the error to stdout, and
/// exits. Call it first in main, while the process has one thread. PID 1
/// is never one.
pub fn run_if_asked() {
    if std::process::id() == 1 {
        return;
    }
    let mut args = std::env::args().skip(1);
    if args.next().as_deref() != Some(FLAG) {
        return;
    }
    let (said, code) = match build(&args.collect::<Vec<_>>()) {
        Ok(pid) => (pid.to_string(), 0),
        Err(e) => (e, 1),
    };
    let mut stdout = std::io::stdout();
    let _ = writeln!(stdout, "{said}").and_then(|()| stdout.flush());
    std::process::exit(code);
}

/// Creates the container the arguments name; returns the pid of its init,
/// which waits for Start.
fn build(args: &[String]) -> Result<i32, String> {
    let [id, bundle, stdout, stderr] = args else {
        return Err(format!(
            "{FLAG} takes a container's ID, bundle, stdout and stderr"
        ));
    };
    let container = ContainerBuilder::new(id.clone(), SyscallType::Linux)
        .with_root_path(RUNTIME_STATE_DIR)
        .map_err(|e| format!("runtime state directory: {e}"))?
        .with_stdout(output(stdout)?)
        .with_stderr(output(stderr)?)
        .as_init(bundle)
        .with_systemd(false)
        .build()
        .map_err(|e| format!("create {id}: {e}"))?;
    container
        .pid()
        .map(|pid| pid.as_raw())
        .ok_or_else(|| format!("create {id}: the created container has no pid"))
}

/// Where a container's stdout or stderr goes: appended to `path`, or
/// discarded when it is empty. A FIFO has its reader already, the task
/// service's (worker::keeper): the open does not wait for one.
pub(crate) fn output(path: &str) -> Result<File, String> {
    let path = if path.is_empty() { "/dev/null" } else { path };
    OpenOptions::new()
        .create(true)
        .append(true)
        .open(path)
        .map_err(|e| format!("{path}: {e}"))
}
