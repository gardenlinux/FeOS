// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

use crate::error::VmServiceError;
use feos_proto::microvm::{
    CreateVmRequest, CreateVmResponse, DeleteVmRequest, DeleteVmResponse, GetVmRequest,
    GuestNetworkConfig, PingVmRequest, PingVmResponse, ResumeVmRequest, ResumeVmResponse,
    ShutdownVmRequest, ShutdownVmResponse, StartVmRequest, StartVmResponse, StreamVmConsoleRequest,
    StreamVmConsoleResponse, StreamVmEventsRequest, SuspendVmRequest, SuspendVmResponse, VmEvent,
    VmInfo,
};
use std::collections::HashMap;
use std::path::{Path, PathBuf};
use std::pin::Pin;
use std::sync::{LazyLock, OnceLock, RwLock};
use tokio::sync::{mpsc, oneshot};
use tokio_stream::Stream;
use tonic::Status;

pub mod api;
pub mod dispatcher;
pub mod dispatcher_handlers;
pub mod error;
pub mod guest;
pub mod persistence;
pub mod vmm;
pub mod worker;

pub const DEFAULT_VM_DB_URL: &str = "sqlite:/var/lib/feos/vms.db";
/// The jailer's chroot base on root, `/var/lib/feos`: a jail per VM in
/// `firecracker/<id>/`. A VM on another place (ADR 0074) has its jail in
/// `<place>/vms/` instead ([`vms_dir`]).
pub const VM_DIR: &str = "/var/lib/feos/vms";
pub const FIRECRACKER_BIN: &str = "firecracker";
pub const JAILER_BIN: &str = "jailer";

/// The chroot bases of the VMs that are not on root, by their IDs: what
/// their records say (`VmConfig.place_dir`), set when a VM is created
/// and when the VM service starts, before anything looks at a VM's
/// directory.
static VM_BASES: LazyLock<RwLock<HashMap<String, PathBuf>>> = LazyLock::new(Default::default);
/// The chroot bases of the node's places, where jails may be.
static PLACE_BASES: OnceLock<Vec<PathBuf>> = OnceLock::new();

/// The jailer's chroot base on the place in `place_dir`: `<place_dir>/vms`,
/// or [`VM_DIR`] for none.
pub fn chroot_base(place_dir: &str) -> PathBuf {
    match place_dir {
        "" => PathBuf::from(VM_DIR),
        dir => Path::new(dir).join("vms"),
    }
}

/// Names the chroot bases of the node's places, once, when feosd starts:
/// a new jail's user is one that no jail on any of them has.
pub fn set_place_bases(bases: Vec<PathBuf>) {
    let _ = PLACE_BASES.set(bases);
}

/// Records that the VM lives on the place in `place_dir` (empty: root).
pub fn set_vm_place(vm_id: &str, place_dir: &str) {
    let mut bases = VM_BASES.write().unwrap_or_else(|e| e.into_inner());
    match place_dir {
        "" => bases.remove(vm_id),
        dir => bases.insert(vm_id.to_string(), chroot_base(dir)),
    };
}

/// Forgets the VM's place once its jail at `jail` is gone, unless the VM
/// has been made anew elsewhere meanwhile.
pub(crate) fn forget_vm_place(vm_id: &str, jail: &Path) {
    let mut bases = VM_BASES.write().unwrap_or_else(|e| e.into_inner());
    if bases.get(vm_id).is_some_and(|base| jail.starts_with(base)) {
        bases.remove(vm_id);
    }
}

/// The VM's chroot base: `<place>/vms` of its place, [`VM_DIR`] on root.
pub fn vms_dir(vm_id: &str) -> PathBuf {
    VM_BASES
        .read()
        .unwrap_or_else(|e| e.into_inner())
        .get(vm_id)
        .cloned()
        .unwrap_or_else(|| PathBuf::from(VM_DIR))
}

/// Every chroot base jails may be in: root's, the places', and those of
/// the VMs the service knows.
pub fn all_vms_dirs() -> Vec<PathBuf> {
    let mut all = vec![PathBuf::from(VM_DIR)];
    all.extend(PLACE_BASES.get().into_iter().flatten().cloned());
    all.extend(
        VM_BASES
            .read()
            .unwrap_or_else(|e| e.into_inner())
            .values()
            .cloned(),
    );
    all.sort();
    all.dedup();
    all
}

/// The VM's jail: its chroot and what the VM service keeps outside of it.
pub fn jail_dir(vm_id: &str) -> PathBuf {
    vms_dir(vm_id).join(FIRECRACKER_BIN).join(vm_id)
}

/// The VM's directory, the chroot its Firecracker runs in: its
/// configuration, its sockets, its logs and its snapshot.
pub fn vm_dir(vm_id: &str) -> PathBuf {
    jail_dir(vm_id).join("root")
}

/// The host end of the VM's vsock device.
pub fn vsock_path(vm_id: &str) -> PathBuf {
    vm_dir(vm_id).join("v.sock")
}

/// Where a userfaultfd handler serves the memory of a VM restored from a
/// snapshot written elsewhere (`RemoteSnapshot`): in the VM's directory,
/// which Firecracker sees as its root.
pub fn memory_socket_path(vm_id: &str) -> PathBuf {
    vm_dir(vm_id).join(vmm::snapshot::MEMORY_SOCKET)
}

/// What a console's client sends: an attach message, then its input.
pub type ConsoleInput = Pin<Box<dyn Stream<Item = Result<StreamVmConsoleRequest, Status>> + Send>>;

#[derive(Debug, Clone)]
pub struct VmEventWrapper {
    pub event: VmEvent,
    pub process_id: Option<i64>,
}

pub enum Command {
    CreateVm(
        CreateVmRequest,
        oneshot::Sender<Result<CreateVmResponse, VmServiceError>>,
    ),
    StartVm(
        StartVmRequest,
        oneshot::Sender<Result<StartVmResponse, VmServiceError>>,
    ),
    GetVm(
        GetVmRequest,
        oneshot::Sender<Result<VmInfo, VmServiceError>>,
    ),
    StreamVmEvents(StreamVmEventsRequest, mpsc::Sender<Result<VmEvent, Status>>),
    DeleteVm(
        DeleteVmRequest,
        oneshot::Sender<Result<DeleteVmResponse, VmServiceError>>,
    ),
    StreamVmConsole(
        ConsoleInput,
        mpsc::Sender<Result<StreamVmConsoleResponse, Status>>,
    ),
    PingVm(
        PingVmRequest,
        oneshot::Sender<Result<PingVmResponse, VmServiceError>>,
    ),
    ShutdownVm(
        ShutdownVmRequest,
        oneshot::Sender<Result<ShutdownVmResponse, VmServiceError>>,
    ),
    ResumeVm(
        ResumeVmRequest,
        oneshot::Sender<Result<ResumeVmResponse, VmServiceError>>,
    ),
    SuspendVm(
        SuspendVmRequest,
        oneshot::Sender<Result<SuspendVmResponse, VmServiceError>>,
    ),
    /// Another network configuration for a VM's guest, from a caller in
    /// this process; answers whether it was pushed into the guest.
    SetGuestNetwork(
        String,
        GuestNetworkConfig,
        oneshot::Sender<Result<bool, VmServiceError>>,
    ),
    /// Why a VM takes no change now, if it does not
    /// (`Hypervisor::check_free`), for a caller in this process: answered
    /// at once.
    CheckFree(String, oneshot::Sender<Option<String>>),
}

impl std::fmt::Debug for Command {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Command::CreateVm(req, _) => f.debug_tuple("CreateVm").field(req).finish(),
            Command::StartVm(req, _) => f.debug_tuple("StartVm").field(req).finish(),
            Command::GetVm(req, _) => f.debug_tuple("GetVm").field(req).finish(),
            Command::StreamVmEvents(req, _) => f.debug_tuple("StreamVmEvents").field(req).finish(),
            Command::DeleteVm(req, _) => f.debug_tuple("DeleteVm").field(req).finish(),
            Command::StreamVmConsole(_, _) => {
                f.write_str("StreamVmConsole(<gRPC Stream>, <mpsc::Sender>)")
            }
            Command::PingVm(req, _) => f.debug_tuple("PingVm").field(req).finish(),
            Command::ShutdownVm(req, _) => f.debug_tuple("ShutdownVm").field(req).finish(),
            Command::ResumeVm(req, _) => f.debug_tuple("ResumeVm").field(req).finish(),
            Command::SuspendVm(req, _) => f.debug_tuple("SuspendVm").field(req).finish(),
            Command::SetGuestNetwork(vm_id, network, _) => f
                .debug_tuple("SetGuestNetwork")
                .field(vm_id)
                .field(network)
                .finish(),
            Command::CheckFree(vm_id, _) => f.debug_tuple("CheckFree").field(vm_id).finish(),
        }
    }
}
