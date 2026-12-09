// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

//! The container runtime: youki's libcontainer, as a library. Its calls
//! block on the filesystem and on processes it forks, so they run on the
//! blocking pool; a create, which clones the container's processes, runs
//! in a process of its own (crate::create), and so does a start, which
//! changes the working directory (crate::start).

use crate::error::TaskError;
use crate::{create, start, Event, RUNTIME_STATE_DIR};
use feos_proto::task_service::{
    CreateRequest, CreateResponse, DeleteRequest, DeleteResponse, KillRequest, KillResponse,
    StartRequest, StartResponse,
};
use libcontainer::container::{Container, ContainerStatus};
use libcontainer::signal::Signal;
use log::{error, info, warn};
use std::fs::{File, OpenOptions};
use std::os::unix::fs::FileTypeExt;
use std::path::Path;
use std::time::{Duration, Instant};
use tokio::sync::{mpsc, oneshot};

/// How long a delete waits for the processes it killed to exit.
const EXIT_WAIT: Duration = Duration::from_secs(10);
/// How often it looks.
const EXIT_POLL: Duration = Duration::from_millis(10);

/// Runs `f` on the blocking pool.
async fn blocking<T: Send + 'static>(
    f: impl FnOnce() -> Result<T, TaskError> + Send + 'static,
) -> Result<T, TaskError> {
    tokio::task::spawn_blocking(f)
        .await
        .map_err(|e| TaskError::Internal(format!("runtime task: {e}")))?
}

fn load(id: &str) -> Result<Container, TaskError> {
    Container::load(Path::new(RUNTIME_STATE_DIR).join(id))
        .map_err(|e| TaskError::Runtime(format!("load container {id}: {e}")))
}

/// Deletes `container`. Processes of it that run are killed first, and the
/// delete waits until its init has exited, and with it every process of
/// its PID namespace: libcontainer's delete kills them too, but removes
/// their cgroup right after, which libcgroups gives up on after 100 ms
/// while they still exit, and the delete failed with "could not delete"
/// where they took longer, as under load.
fn delete(container: &mut Container) -> Result<(), String> {
    container.refresh_status().map_err(|e| e.to_string())?;
    if container.status().can_kill()
        && let Some(pid) = container.pid()
    {
        let sigkill = Signal::try_from(libc::SIGKILL).map_err(|e| e.to_string())?;
        container.kill(sigkill, true).map_err(|e| e.to_string())?;
        // Until the init is reaped, as this process's reaper does once it
        // has exited: this process is its subreaper. Not with
        // refresh_status: it looks at /proc/<pid> and then reads its stat,
        // and fails where the reaper reaps in between.
        let proc = Path::new("/proc").join(pid.as_raw().to_string());
        let deadline = Instant::now() + EXIT_WAIT;
        while proc.exists() {
            if Instant::now() >= deadline {
                return Err(format!(
                    "its processes did not exit within {}s of SIGKILL",
                    EXIT_WAIT.as_secs()
                ));
            }
            std::thread::sleep(EXIT_POLL);
        }
    }
    container.delete(true).map_err(|e| e.to_string())
}

/// A container's stdout or stderr goes to `path` (create::output). A FIFO
/// at `path`, as the container service makes them (ADR 0026), is held
/// open for reading too, by the file this returns, while the container is
/// there: its reader may restart, and a FIFO without one would end the
/// container's writes with SIGPIPE.
fn keeper(path: &str) -> Result<Option<File>, TaskError> {
    if path.is_empty() || !std::fs::metadata(path).is_ok_and(|meta| meta.file_type().is_fifo()) {
        return Ok(None);
    }
    // Read and write: opening it never waits for a writer.
    OpenOptions::new()
        .read(true)
        .write(true)
        .open(path)
        .map(Some)
        .map_err(|e| TaskError::Io(format!("{path}: {e}")))
}

/// Readies the create of the container of `req` and starts the process
/// that creates it (crate::create); returns that process and the FIFOs of
/// the container's output to hold.
fn spawn_create(req: &CreateRequest) -> Result<(std::process::Child, Vec<File>), TaskError> {
    let state = Path::new(RUNTIME_STATE_DIR).join(&req.container_id);
    if state.exists() {
        // Runtime state the dispatcher does not know: left from a task
        // service that restarted. Running containers are not touched.
        let mut stale = load(&req.container_id)?;
        if stale.status() == ContainerStatus::Running {
            return Err(TaskError::ContainerAlreadyExists(req.container_id.clone()));
        }
        warn!(
            "Worker: Removing stale runtime state of {}",
            req.container_id
        );
        delete(&mut stale).map_err(|e| TaskError::Runtime(format!("remove stale state: {e}")))?;
    }

    std::fs::create_dir_all(RUNTIME_STATE_DIR)?;
    let stdout_keeper = keeper(&req.stdout_path)?;
    let stderr_keeper = keeper(&req.stderr_path)?;
    let outputs = stdout_keeper.into_iter().chain(stderr_keeper).collect();
    Ok((create::spawn(req)?, outputs))
}

pub async fn handle_create(
    req: CreateRequest,
    event_tx: mpsc::Sender<Event>,
    responder: oneshot::Sender<Result<CreateResponse, TaskError>>,
) {
    let id = req.container_id.clone();
    info!("Worker: Creating container {id} from {}", req.bundle_path);
    let created = match blocking(move || spawn_create(&req)).await {
        Ok((child, outputs)) => create::created(&id, child).await.map(|pid| (pid, outputs)),
        Err(error) => Err(error),
    };
    match created {
        Ok((pid, outputs)) => {
            info!("Worker: Created container {id} with init pid {pid}");
            let _ = event_tx
                .send(Event::ContainerCreated { id, pid, outputs })
                .await;
            let _ = responder.send(Ok(CreateResponse { pid: pid.into() }));
        }
        Err(error) => {
            error!("Worker: Failed to create container {id}: {error}");
            let _ = event_tx
                .send(Event::ContainerCreateFailed {
                    id,
                    error: error.clone(),
                })
                .await;
            let _ = responder.send(Err(error));
        }
    }
}

pub async fn handle_start(
    req: StartRequest,
    pid: i32,
    event_tx: mpsc::Sender<Event>,
    responder: oneshot::Sender<Result<StartResponse, TaskError>>,
) {
    let id = req.container_id.clone();
    let result = match blocking(move || start::spawn(&req.container_id)).await {
        Ok(child) => start::started(&id, child).await,
        Err(error) => Err(error),
    };

    match result {
        Ok(()) => {
            let _ = event_tx
                .send(Event::ContainerStarted { id: id.clone() })
                .await;
            let _ = responder.send(Ok(StartResponse {}));
            tokio::spawn(wait_for_process_exit(id, pid, event_tx));
        }
        Err(error) => {
            let _ = event_tx
                .send(Event::ContainerStartFailed {
                    id,
                    error: error.clone(),
                })
                .await;
            let _ = responder.send(Err(error));
        }
    }
}

fn signal(number: u32) -> Result<Signal, TaskError> {
    i32::try_from(number)
        .ok()
        .and_then(|n| Signal::try_from(n).ok())
        .ok_or_else(|| TaskError::InvalidArgument(format!("invalid signal {number}")))
}

pub async fn handle_kill(
    req: KillRequest,
    responder: oneshot::Sender<Result<KillResponse, TaskError>>,
) {
    let result = blocking(move || {
        let signal = signal(req.signal)?;
        load(&req.container_id)?
            .kill(signal, true)
            .map_err(|e| TaskError::Runtime(format!("kill {}: {e}", req.container_id)))
    })
    .await;
    let _ = responder.send(result.map(|()| KillResponse {}));
}

pub async fn handle_delete(
    req: DeleteRequest,
    event_tx: mpsc::Sender<Event>,
    responder: oneshot::Sender<Result<DeleteResponse, TaskError>>,
) {
    let id = req.container_id.clone();
    let result = blocking(move || {
        let mut container = match load(&req.container_id) {
            Ok(container) => container,
            // Nothing left to delete.
            Err(_)
                if !Path::new(RUNTIME_STATE_DIR)
                    .join(&req.container_id)
                    .exists() =>
            {
                return Ok(());
            }
            Err(e) => return Err(e),
        };
        // A running container is killed first.
        delete(&mut container)
            .map_err(|e| TaskError::Runtime(format!("delete {}: {e}", req.container_id)))
    })
    .await;

    if let Err(error) = result {
        let _ = responder.send(Err(error));
        return;
    }
    let _ = event_tx.send(Event::ContainerDeleted { id }).await;
    let _ = responder.send(Ok(DeleteResponse {}));
}

/// Reports the exit of a container's init process. The reaper owns
/// waitpid in this process.
pub async fn wait_for_process_exit(id: String, pid: i32, event_tx: mpsc::Sender<Event>) {
    info!("Worker: Waiting for container {id} (pid {pid}) to exit");
    let exit_code = feos_utils::reaper::wait_for_exit(pid).await;
    info!("Worker: Container {id} (pid {pid}) exited with code {exit_code}");
    if event_tx
        .send(Event::ContainerStopped { id, exit_code })
        .await
        .is_err()
    {
        error!("Worker: Failed to send ContainerStopped event. Dispatcher may be down.");
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_fifo_is_held_open_for_its_reader() {
        let dir = tempfile::tempdir().unwrap();
        let fifo = dir.path().join("stdout");
        nix::unistd::mkfifo(&fifo, nix::sys::stat::Mode::S_IRWXU).unwrap();
        // No reader but the one it holds: the create's open does not
        // wait, and a write does not fail.
        let held = keeper(fifo.to_str().unwrap()).unwrap();
        assert!(held.is_some());
        let mut file = create::output(fifo.to_str().unwrap()).unwrap();
        std::io::Write::write_all(&mut file, b"line\n").unwrap();
        // A file is appended to, as before.
        let log = dir.path().join("container.log");
        assert!(keeper(log.to_str().unwrap()).unwrap().is_none());
        create::output(log.to_str().unwrap()).unwrap();
        assert!(log.is_file());
        assert!(keeper("").unwrap().is_none());
        create::output("").unwrap();
    }

    #[test]
    fn signal_numbers_are_checked() {
        assert!(signal(9).is_ok());
        assert!(signal(0).is_err());
        assert!(signal(u32::MAX).is_err());
    }
}
