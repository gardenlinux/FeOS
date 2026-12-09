// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

//! A container is started in a process of its own.
//!
//! libcontainer's start tells the container's init to run the container's
//! process through the notify socket in the container's state directory.
//! It reaches the socket by its name in that directory, short enough for a
//! socket's address, and changes the working directory of the whole
//! process into the directory and back for it. In the task service, two
//! starts at once take each other's directory: one tells the other's init,
//! or finds no socket, or goes back into the other's directory and stays
//! there. A create forks its process there, and so does every process the
//! task service starts meanwhile, into a directory a delete may remove.
//! The task service therefore execs itself for every start, as for a
//! create (crate::create): `<binary> --start-container <id>` starts the
//! container, writes why it failed to stdout if it did, and exits.

use crate::create;
use crate::error::TaskError;
use crate::RUNTIME_STATE_DIR;
use libcontainer::container::Container;
use std::io::Write;
use std::path::Path;
use std::process::Child;

/// The argument that makes feosd or feos-guest a start's process, before
/// the container's ID.
pub const FLAG: &str = "--start-container";

/// Starts the process that starts container `id`. Blocks while it forks.
pub(crate) fn spawn(id: &str) -> Result<Child, TaskError> {
    create::spawn_self(&[FLAG, id])
        .map_err(|e| TaskError::Internal(format!("the start's process: {e}")))
}

/// Waits for the start's process `child` of container `id` to exit.
pub(crate) async fn started(id: &str, child: Child) -> Result<(), TaskError> {
    match create::finished(child).await {
        (0, _) => Ok(()),
        (code, said) if said.is_empty() => Err(TaskError::Runtime(format!(
            "start {id}: its process exited with code {code}"
        ))),
        (_, said) => Err(TaskError::Runtime(said)),
    }
}

/// Makes this process a start's, if its arguments say so: starts the
/// container, writes why it failed to stdout if it did, and exits. Call
/// it first in main. PID 1 is never one.
pub fn run_if_asked() {
    if std::process::id() == 1 {
        return;
    }
    let mut args = std::env::args().skip(1);
    if args.next().as_deref() != Some(FLAG) {
        return;
    }
    let code = match start(&args.collect::<Vec<_>>()) {
        Ok(()) => 0,
        Err(e) => {
            let mut stdout = std::io::stdout();
            let _ = writeln!(stdout, "{e}").and_then(|()| stdout.flush());
            1
        }
    };
    std::process::exit(code);
}

/// Starts the container the arguments name: its init runs the container's
/// process.
fn start(args: &[String]) -> Result<(), String> {
    let [id] = args else {
        return Err(format!("{FLAG} takes a container's ID"));
    };
    Container::load(Path::new(RUNTIME_STATE_DIR).join(id))
        .map_err(|e| format!("load container {id}: {e}"))?
        .start()
        .map_err(|e| format!("start {id}: {e}"))
}
