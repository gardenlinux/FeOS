// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

use crate::{
    error::VmServiceError,
    guest::Guests,
    persistence::{
        repository::{Batch, VmRepository},
        PersistenceError, VmRecord, VmStatus,
    },
    vmm::Hypervisor,
    worker, VmEventWrapper,
};
use feos_proto::microvm::{
    stream_vm_console_request as console_input, AttachConsoleMessage, CreateVmRequest,
    CreateVmResponse, DeleteVmRequest, DeleteVmResponse, GetVmRequest, GuestNetworkConfig,
    ResumeVmRequest, ResumeVmResponse, ShutdownVmRequest, ShutdownVmResponse, StartVmRequest,
    StartVmResponse, StreamVmConsoleResponse, StreamVmEventsRequest, SuspendVmRequest,
    SuspendVmResponse, VmEvent, VmInfo, VmState, VmStateChangedEvent,
};
use feos_utils::pod_id::PodId;
use log::{error, info, warn};
use prost::Message;
use prost_types::Any;
use std::path::Path;
use std::sync::Arc;
use tokio::sync::{broadcast, mpsc, oneshot};
use tokio_stream::StreamExt;
use tonic::Status;
use uuid::Uuid;

fn ensure_net_config_device_id(net_config: &mut feos_proto::microvm::NetConfig) {
    if net_config.device_id.is_empty()
        && let Some(tap) = &net_config.tap
    {
        net_config.device_id = tap.tap_name.clone();
    }
}

fn vm_info(record: VmRecord, guests: &Guests) -> VmInfo {
    let vm_id = record.vm_id.to_string();
    VmInfo {
        vsock_path: crate::vsock_path(&vm_id).to_string_lossy().into_owned(),
        guest: guests.info(&vm_id),
        vm_id,
        state: record.status.state as i32,
        config: Some(record.config),
    }
}

async fn prepare_vm_creation(
    batch: &mut Batch,
    req: &CreateVmRequest,
    hypervisor: &dyn Hypervisor,
) -> Result<PodId, VmServiceError> {
    let vm_id_res: Result<(PodId, bool), VmServiceError> =
        if let Some(id_str) = req.vm_id.as_deref().filter(|s| !s.is_empty()) {
            match PodId::parse(id_str) {
                Ok(PodId::Uuid(id)) if id.is_nil() => Err(VmServiceError::InvalidArgument(
                    "Provided vm_id cannot be the nil UUID.".to_string(),
                )),
                Ok(id) => Ok((id, true)),
                Err(_) => Err(VmServiceError::InvalidArgument(
                    "Provided vm_id is neither a short pod ID nor a UUID.".to_string(),
                )),
            }
        } else {
            Ok((PodId::mint(), false))
        };

    let (vm_id, is_user_provided) = vm_id_res?;

    if is_user_provided && batch.get_vm(vm_id).await?.is_some() {
        return Err(VmServiceError::AlreadyExists(format!(
            "VM with ID {vm_id} already exists."
        )));
    }

    if let Some(config) = &req.config {
        crate::vmm::validate_config(config)
            .map_err(|e| VmServiceError::InvalidArgument(e.to_string()))?;
        // Its place's directory is there (ADR 0074): nothing is made
        // where a place's disk is not mounted.
        if !config.place_dir.is_empty() && !Path::new(&config.place_dir).is_dir() {
            return Err(VmServiceError::InvalidArgument(format!(
                "the place's directory {} is not there",
                config.place_dir
            )));
        }
    }

    if hypervisor.guest().is_none() {
        return Err(VmServiceError::InvalidArgument(format!(
            "no guest is installed in {}",
            crate::vmm::installed::GUEST_DIR
        )));
    }

    let mut vm_config = req.config.clone().ok_or(VmServiceError::InvalidArgument(
        "VmConfig is required in CreateVmRequest".to_string(),
    ))?;

    vm_config
        .net
        .iter_mut()
        .for_each(ensure_net_config_device_id);

    let record = VmRecord {
        vm_id,
        // A microVM boots the installed guest: no image of its own.
        image_uuid: Uuid::nil(),
        status: VmStatus {
            state: VmState::Creating,
            last_msg: "VM creation initiated".to_string(),
            process_id: None,
        },
        config: vm_config,
    };

    // Its jail goes on its place from here on.
    crate::set_vm_place(&vm_id.to_string(), &record.config.place_dir);
    batch.save_vm(&record).await?;
    info!("VmDispatcher: Saved initial record for VM {vm_id}");
    Ok(vm_id)
}

async fn get_vm_info(
    batch: &mut Batch,
    req: &GetVmRequest,
    guests: &Guests,
) -> Result<VmInfo, VmServiceError> {
    let vm_id = PodId::parse(&req.vm_id)
        .map_err(|_| VmServiceError::InvalidArgument("Invalid VM ID format.".to_string()))?;

    match batch.get_vm(vm_id).await? {
        Some(record) => Ok(vm_info(record, guests)),
        None => Err(VmServiceError::Vmm(crate::vmm::VmmError::VmNotFound(
            vm_id.to_string(),
        ))),
    }
}

async fn parse_vm_id_and_get_record(
    vm_id_str: &str,
    batch: &mut Batch,
) -> Result<(PodId, VmRecord), VmServiceError> {
    let vm_id = PodId::parse(vm_id_str)
        .map_err(|_| VmServiceError::InvalidArgument("Invalid VM ID format.".to_string()))?;

    match batch.get_vm(vm_id).await? {
        Some(record) => Ok((vm_id, record)),
        None => Err(VmServiceError::Vmm(crate::vmm::VmmError::VmNotFound(
            vm_id.to_string(),
        ))),
    }
}

/// What a call found, once the batch it ran in is kept: an error if it is
/// not.
fn once_kept<T>(
    kept: Result<(), PersistenceError>,
    result: Result<T, VmServiceError>,
) -> Result<T, VmServiceError> {
    kept.map_err(VmServiceError::from).and(result)
}

/// Answers once what the batch wrote of the VM's record before is kept:
/// the answer may rest on it.
fn answer<T: Send + 'static>(
    batch: &mut Batch,
    vm_id: Option<PodId>,
    responder: oneshot::Sender<Result<T, VmServiceError>>,
    result: Result<T, VmServiceError>,
) {
    batch.then_for(vm_id, move |kept| {
        let _ = responder.send(once_kept(kept, result));
    });
}

pub(crate) async fn handle_create_vm_command(
    batch: &mut Batch,
    req: CreateVmRequest,
    responder: oneshot::Sender<Result<CreateVmResponse, VmServiceError>>,
    hypervisor: Arc<dyn Hypervisor>,
    event_bus_tx: mpsc::Sender<VmEventWrapper>,
    guests: Arc<Guests>,
) {
    let result = prepare_vm_creation(batch, &req, &*hypervisor).await;

    // Made once its record is kept.
    let vm_id = result.as_ref().ok().copied();
    batch.then_for(vm_id, move |kept| match once_kept(kept, result) {
        Ok(vm_id) => {
            tokio::spawn(worker::handle_create_vm(
                vm_id.to_string(),
                req,
                responder,
                hypervisor,
                event_bus_tx,
                guests,
            ));
        }
        Err(e) => {
            error!("VmDispatcher: Failed to handle CreateVm command: {e}");
            if responder.send(Err(e)).is_err() {
                error!(
                    "VmDispatcher: Failed to send error response for CreateVm. Responder closed."
                );
            }
        }
    });
}

pub(crate) async fn handle_get_vm_command(
    batch: &mut Batch,
    req: GetVmRequest,
    responder: oneshot::Sender<Result<VmInfo, VmServiceError>>,
    guests: &Guests,
) {
    let result = get_vm_info(batch, &req, guests).await;

    // What it read is kept before it is told.
    batch.then_for(PodId::parse(&req.vm_id).ok(), move |kept| {
        if responder.send(once_kept(kept, result)).is_err() {
            error!("VmDispatcher: Failed to send response for GetVm.");
        }
    });
}

fn initial_event(vm_id: String, record: &VmRecord, reason: String) -> VmEvent {
    let state_change_event = VmStateChangedEvent {
        new_state: record.status.state as i32,
        reason,
    };
    VmEvent {
        vm_id,
        id: Uuid::new_v4().to_string(),
        component_id: "microvm-service-db".to_string(),
        data: Some(Any {
            type_url: "type.googleapis.com/feos.microvm.v1.VmStateChangedEvent".to_string(),
            value: state_change_event.encode_to_vec(),
        }),
    }
}

/// Streams the VM's state, or every VM's, as the records have it, then
/// every event sent on from here: the stream follows the events from the
/// moment the states are read, so that it misses none in between. The
/// states and the events go to the client in a task, which waits for it.
pub(crate) async fn handle_stream_vm_events_command(
    batch: &mut Batch,
    req: StreamVmEventsRequest,
    stream_tx: mpsc::Sender<Result<VmEvent, Status>>,
    status_channel_tx: broadcast::Sender<VmEventWrapper>,
) {
    let initial: Result<Vec<VmEvent>, Status> = match req.vm_id.clone() {
        Some(vm_id_str) => match PodId::parse(&vm_id_str) {
            Err(_) => Err(Status::invalid_argument("Invalid VM ID format.")),
            Ok(vm_id) => match batch.get_vm(vm_id).await {
                Ok(Some(record)) => {
                    info!(
                        "StreamEvents: Sending initial state for VM {vm_id_str}: {:?}",
                        record.status.state
                    );
                    let reason = record.status.last_msg.clone();
                    Ok(vec![initial_event(vm_id_str, &record, reason)])
                }
                Ok(None) => {
                    warn!("VM with ID {vm_id} not found");
                    Err(Status::not_found(format!("VM with ID {vm_id} not found")))
                }
                Err(e) => {
                    error!("StreamEvents: Failed to get VM {vm_id_str} from database for event stream: {e}");
                    Err(Status::internal(
                        "Failed to retrieve VM information for event stream.",
                    ))
                }
            },
        },
        None => {
            info!("StreamEvents: Request to stream events for all VMs received.");
            match batch.list_all_vms().await {
                Ok(records) => {
                    info!(
                        "StreamEvents: Found {} existing VMs to send initial state for.",
                        records.len()
                    );
                    Ok(records
                        .iter()
                        .map(|record| {
                            let reason =
                                format!("Initial state from DB: {}", record.status.last_msg);
                            initial_event(record.vm_id.to_string(), record, reason)
                        })
                        .collect())
                }
                Err(e) => {
                    error!(
                        "StreamEvents: Failed to list all VMs from database for event stream: {e}"
                    );
                    Err(Status::internal(
                        "Failed to retrieve initial VM list for event stream.",
                    ))
                }
            }
        }
    };
    let live = status_channel_tx.subscribe();
    let watched = req.vm_id.clone().unwrap_or_else(|| "all VMs".to_string());
    let vm_id = req.vm_id.as_deref().and_then(|id| PodId::parse(id).ok());
    batch.then_for(vm_id, move |kept| {
        let initial = match kept {
            Ok(()) => initial,
            Err(e) => {
                error!("StreamEvents: The states for {watched} were not kept: {e}");
                Err(Status::internal("The VM records were not kept."))
            }
        };
        tokio::spawn(async move {
            match initial {
                Ok(events) => {
                    for event in events {
                        if stream_tx.send(Ok(event)).await.is_err() {
                            info!("StreamEvents: Client for {watched} disconnected before live events could be streamed.");
                            return;
                        }
                    }
                    info!("StreamEvents: Initial states sent. Starting live event stream for {watched}.");
                    worker::handle_stream_vm_events(req, stream_tx, live).await;
                }
                Err(status) => {
                    if stream_tx.send(Err(status)).await.is_err() {
                        warn!("StreamEvents: Client for {watched} disconnected before the error could be sent.");
                    }
                }
            }
        });
    });
}

pub(crate) async fn handle_delete_vm_command(
    batch: &mut Batch,
    healthcheck_cancel_bus: &broadcast::Sender<PodId>,
    req: DeleteVmRequest,
    responder: oneshot::Sender<Result<DeleteVmResponse, VmServiceError>>,
    hypervisor: Arc<dyn Hypervisor>,
    event_bus_tx: mpsc::Sender<VmEventWrapper>,
    guests: Arc<Guests>,
) {
    let vm_id = match PodId::parse(&req.vm_id) {
        Ok(id) => id,
        Err(_) => {
            let _ = responder.send(Err(VmServiceError::InvalidArgument(
                "Invalid VM ID format.".to_string(),
            )));
            return;
        }
    };

    let process_id_to_kill = match batch.get_vm(vm_id).await {
        Ok(Some(record)) => {
            if let Err(e) = batch.delete_vm(vm_id).await {
                error!("Failed to delete VM {vm_id} from database: {e}");
                batch.then_for(Some(vm_id), move |_| {
                    let _ = responder.send(Err(e.into()));
                });
                return;
            }
            info!("VmDispatcher: Deleted record for VM {vm_id} from database.");
            record.status.process_id
        }
        Ok(None) => {
            let msg = format!("VM with ID {vm_id} not found in database for deletion");
            warn!("VmDispatcher: {msg}. Still attempting hypervisor cleanup.");
            None
        }
        Err(e) => {
            error!("Failed to get VM {vm_id} from database: {e}");
            batch.then_for(Some(vm_id), move |_| {
                let _ = responder.send(Err(e.into()));
            });
            return;
        }
    };

    // The VM goes once its record is gone for good.
    let healthcheck_cancel_bus = healthcheck_cancel_bus.clone();
    batch.then_for(Some(vm_id), move |kept| {
        if let Err(e) = kept {
            let _ = responder.send(Err(e.into()));
            return;
        }
        if let Err(e) = healthcheck_cancel_bus.send(vm_id) {
            warn!("VmDispatcher: Failed to send healthcheck cancellation for {vm_id}: {e}");
        }

        tokio::spawn(worker::handle_delete_vm(
            req,
            process_id_to_kill,
            responder,
            hypervisor,
            event_bus_tx,
            guests,
        ));
    });
}

async fn get_attach_message(stream: &mut crate::ConsoleInput) -> Result<String, Status> {
    match stream.next().await {
        Some(Ok(msg)) => match msg.payload {
            Some(console_input::Payload::Attach(AttachConsoleMessage { vm_id })) => Ok(vm_id),
            _ => Err(Status::invalid_argument(
                "First message must be an Attach message.",
            )),
        },
        Some(Err(e)) => Err(e),
        None => Err(Status::invalid_argument(
            "Client disconnected before sending Attach message.",
        )),
    }
}

/// Bridges a console client to its VM's console, in a task: the client's
/// attach message, which names the VM, may come late or never, and the
/// dispatcher does not wait for it. The VM's record is read then, outside
/// the dispatcher.
pub(crate) fn handle_stream_vm_console_command(
    repository: VmRepository,
    mut input_stream: crate::ConsoleInput,
    output_tx: mpsc::Sender<Result<StreamVmConsoleResponse, Status>>,
    hypervisor: Arc<dyn Hypervisor>,
) {
    tokio::spawn(async move {
        let vm_id_str = match get_attach_message(&mut input_stream).await {
            Ok(id) => id,
            Err(status) => {
                let _ = output_tx.send(Err(status)).await;
                return;
            }
        };

        let record = match PodId::parse(&vm_id_str) {
            Err(_) => Err(VmServiceError::InvalidArgument(
                "Invalid VM ID format.".to_string(),
            )),
            Ok(vm_id) => match repository.get_vm(vm_id).await {
                Ok(Some(record)) => Ok(record),
                Ok(None) => Err(VmServiceError::Vmm(crate::vmm::VmmError::VmNotFound(
                    vm_id.to_string(),
                ))),
                Err(e) => Err(e.into()),
            },
        };
        let record = match record {
            Ok(record) => record,
            Err(e) => {
                if output_tx.send(Err(e.into())).await.is_err() {
                    warn!(
                        "StreamConsole: Client for {vm_id_str} disconnected before error could be sent."
                    );
                }
                return;
            }
        };

        if record.status.state != VmState::Running {
            let status = VmServiceError::InvalidState(format!(
                "Cannot open console for VM in {:?} state. Must be in Running.",
                record.status.state
            ))
            .into();
            if output_tx.send(Err(status)).await.is_err() {
                warn!(
                    "StreamConsole: Client for {vm_id_str} disconnected before precondition error could be sent."
                );
            }
            return;
        }

        worker::spawn_console_bridge(vm_id_str, input_stream, output_tx, hypervisor).await;
    });
}

pub(crate) async fn handle_start_vm_command(
    batch: &mut Batch,
    req: StartVmRequest,
    responder: oneshot::Sender<Result<StartVmResponse, VmServiceError>>,
    hypervisor: Arc<dyn Hypervisor>,
    event_bus_tx: mpsc::Sender<VmEventWrapper>,
    healthcheck_cancel_bus_tx: &broadcast::Sender<PodId>,
    guests: Arc<Guests>,
) {
    let vm_id = PodId::parse(&req.vm_id).ok();
    let (_vm_id, record) = match parse_vm_id_and_get_record(&req.vm_id, batch).await {
        Ok(result) => result,
        Err(e) => {
            answer(batch, vm_id, responder, Err(e));
            return;
        }
    };

    let current_state = record.status.state;
    if !matches!(
        current_state,
        VmState::Created | VmState::Stopped | VmState::Suspended
    ) {
        answer(
            batch,
            vm_id,
            responder,
            Err(VmServiceError::InvalidState(format!(
            "Cannot start VM in {current_state:?} state. Must be in Created, Stopped or Suspended."
            ))),
        );
        return;
    }

    // Every boot is a new VMM process to watch.
    let cancel_bus = Some(healthcheck_cancel_bus_tx.subscribe());

    batch.then_for(vm_id, move |kept| match kept {
        Ok(()) => {
            tokio::spawn(worker::handle_start_vm(
                req,
                responder,
                hypervisor,
                event_bus_tx,
                cancel_bus,
                guests,
            ));
        }
        Err(e) => {
            let _ = responder.send(Err(e.into()));
        }
    });
}

pub(crate) async fn handle_shutdown_vm_command(
    batch: &mut Batch,
    req: ShutdownVmRequest,
    responder: oneshot::Sender<Result<ShutdownVmResponse, VmServiceError>>,
    hypervisor: Arc<dyn Hypervisor>,
    event_bus_tx: mpsc::Sender<VmEventWrapper>,
) {
    let vm_id = PodId::parse(&req.vm_id).ok();
    let (_vm_id, record) = match parse_vm_id_and_get_record(&req.vm_id, batch).await {
        Ok(result) => result,
        Err(e) => {
            answer(batch, vm_id, responder, Err(e));
            return;
        }
    };

    let current_state = record.status.state;
    if current_state != VmState::Running {
        answer(
            batch,
            vm_id,
            responder,
            Err(VmServiceError::InvalidState(format!(
                "Cannot shutdown VM in {current_state:?} state. Must be in Running."
            ))),
        );
        return;
    }

    batch.then_for(vm_id, move |kept| match kept {
        Ok(()) => {
            tokio::spawn(worker::handle_shutdown_vm(
                req,
                responder,
                hypervisor,
                event_bus_tx,
            ));
        }
        Err(e) => {
            let _ = responder.send(Err(e.into()));
        }
    });
}

pub(crate) async fn handle_resume_vm_command(
    batch: &mut Batch,
    req: ResumeVmRequest,
    responder: oneshot::Sender<Result<ResumeVmResponse, VmServiceError>>,
    hypervisor: Arc<dyn Hypervisor>,
    event_bus_tx: mpsc::Sender<VmEventWrapper>,
    healthcheck_cancel_bus_tx: &broadcast::Sender<PodId>,
    guests: Arc<Guests>,
) {
    let vm_id = PodId::parse(&req.vm_id).ok();
    let (_vm_id, record) = match parse_vm_id_and_get_record(&req.vm_id, batch).await {
        Ok(result) => result,
        Err(e) => {
            answer(batch, vm_id, responder, Err(e));
            return;
        }
    };

    match (record.status.state, req.remote.is_some()) {
        // A new VMM process to watch. A snapshot from elsewhere goes into
        // a VM that never booted.
        (VmState::Suspended, false) | (VmState::Created, true) => {
            let cancel_bus = healthcheck_cancel_bus_tx.subscribe();
            batch.then_for(vm_id, move |kept| match kept {
                Ok(()) => {
                    tokio::spawn(worker::handle_restore_vm(
                        req,
                        responder,
                        hypervisor,
                        event_bus_tx,
                        cancel_bus,
                        guests,
                    ));
                }
                Err(e) => {
                    let _ = responder.send(Err(e.into()));
                }
            });
        }
        (current_state, remote) => {
            let wanted = if remote { "Created" } else { "Suspended" };
            answer(
                batch,
                vm_id,
                responder,
                Err(VmServiceError::InvalidState(format!(
                    "Cannot resume VM in {current_state:?} state. Must be in {wanted}."
                ))),
            );
        }
    }
}

pub(crate) async fn handle_suspend_vm_command(
    batch: &mut Batch,
    req: SuspendVmRequest,
    responder: oneshot::Sender<Result<SuspendVmResponse, VmServiceError>>,
    hypervisor: Arc<dyn Hypervisor>,
    event_bus_tx: mpsc::Sender<VmEventWrapper>,
    guests: Arc<Guests>,
) {
    let vm_id = PodId::parse(&req.vm_id).ok();
    let (_vm_id, record) = match parse_vm_id_and_get_record(&req.vm_id, batch).await {
        Ok(result) => result,
        Err(e) => {
            answer(batch, vm_id, responder, Err(e));
            return;
        }
    };

    let current_state = record.status.state;
    if current_state != VmState::Running {
        answer(
            batch,
            vm_id,
            responder,
            Err(VmServiceError::InvalidState(format!(
                "Cannot suspend VM in {current_state:?} state. Must be in Running."
            ))),
        );
        return;
    }
    let memory = record.config.memory.unwrap_or_default();
    let free_page_reporting = memory
        .balloon
        .is_some_and(|balloon| balloon.free_page_reporting);

    let snapshot_timeout = crate::vmm::budget::snapshot_timeout(memory.size_mib);
    batch.then_for(vm_id, move |kept| match kept {
        Ok(()) => {
            tokio::spawn(worker::handle_suspend_vm(
                req,
                responder,
                hypervisor,
                event_bus_tx,
                guests,
                free_page_reporting,
                snapshot_timeout,
            ));
        }
        Err(e) => {
            let _ = responder.send(Err(e.into()));
        }
    });
}

/// Gives the VM's guest another network configuration: the VM's record
/// keeps it, and a guest that is attached takes it at once; the push runs
/// beside the dispatcher. A guest that is not attached gets it when it
/// attaches or resumes.
pub(crate) async fn handle_set_guest_network_command(
    batch: &mut Batch,
    vm_id: String,
    network: GuestNetworkConfig,
    responder: oneshot::Sender<Result<bool, VmServiceError>>,
    guests: Arc<Guests>,
) {
    let saved = async {
        let (_, mut record) = parse_vm_id_and_get_record(&vm_id, batch).await?;
        record.config.guest_network = Some(network.clone());
        crate::vmm::validate_config(&record.config)?;
        batch.save_vm(&record).await?;
        Ok(())
    }
    .await;
    batch.then_for(PodId::parse(&vm_id).ok(), move |kept| {
        if let Err(e) = once_kept(kept, saved) {
            let _ = responder.send(Err(e));
            return;
        }
        tokio::spawn(async move {
            let pushed = guests.reconfigure(&vm_id, network).await.map_err(|e| {
                VmServiceError::InvalidState(format!(
                    "the guest did not take its network: {e}; it gets it when it attaches again"
                ))
            });
            let _ = responder.send(pushed);
        });
    });
}

/// Checks the VMs the records have against the node, as this service
/// starts: returns the changes of their states that it finds, for the
/// dispatcher to record before it takes a call. A VM that runs on is
/// watched again.
pub(crate) async fn check_and_cleanup_vms(
    hypervisor: Arc<dyn Hypervisor>,
    event_bus_tx: mpsc::Sender<VmEventWrapper>,
    healthcheck_cancel_bus: &broadcast::Sender<PodId>,
    vms: Vec<VmRecord>,
) -> Vec<VmEventWrapper> {
    let mut changes = Vec::new();
    for vm in vms {
        let vm_id = vm.vm_id.to_string();
        if vm.status.state == VmState::Suspended && !crate::vmm::snapshot::exists(&vm_id) {
            warn!("VmDispatcher (Sanity Check): VM {vm_id} was suspended, but its snapshot is gone. Marking it stopped.");
            changes.push(crate::vmm::state_change_event(
                &vm_id,
                "microvm-service",
                VmStateChangedEvent {
                    new_state: VmState::Stopped as i32,
                    reason: "The snapshot was gone when the VM service started".to_string(),
                },
                None,
            ));
            continue;
        }
        // Only a running or paused VM has a VMM process.
        if !matches!(vm.status.state, VmState::Running | VmState::Paused) {
            continue;
        }
        let alive = vm
            .status
            .process_id
            .is_some_and(|pid| hypervisor.is_vmm_process(&vm_id, pid));

        if alive {
            info!("VmDispatcher (Sanity Check): Found running VM {vm_id} from previous session. Starting health monitor.");
            hypervisor.adopt(&vm_id).await;
            let cancel_bus = healthcheck_cancel_bus.subscribe();
            worker::start_healthcheck_monitor(
                vm_id,
                hypervisor.clone(),
                event_bus_tx.clone(),
                cancel_bus,
            );
        } else {
            // The host restarted, or the VMM died while nobody watched. The
            // VM keeps its disks and can be started again.
            warn!("VmDispatcher (Sanity Check): VM {vm_id} was {:?}, but its VMM process is gone. Marking it stopped.", vm.status.state);
            changes.push(crate::vmm::state_change_event(
                &vm_id,
                "microvm-service",
                VmStateChangedEvent {
                    new_state: VmState::Stopped as i32,
                    reason: "The VMM process was gone when the VM service started".to_string(),
                },
                None,
            ));
        }
    }
    changes
}

/// Returns the changes of the VMs' states found (`check_and_cleanup_vms`).
pub(crate) async fn perform_startup_sanity_check(
    batch: &mut Batch,
    hypervisor: Arc<dyn Hypervisor>,
    event_bus_tx: mpsc::Sender<VmEventWrapper>,
    healthcheck_cancel_bus: &broadcast::Sender<PodId>,
    guests: &Arc<Guests>,
) -> Vec<VmEventWrapper> {
    info!("VmDispatcher: Running initial sanity check...");
    match batch.list_all_vms().await {
        Ok(vms) => {
            // A guest that runs on attaches again once it is listened for.
            for vm in &vms {
                let vm_id = vm.vm_id.to_string();
                if crate::vm_dir(&vm_id).is_dir()
                    && let Err(e) = guests.listen(&vm_id, vm.config.guest_network.clone())
                {
                    warn!("VmDispatcher (Sanity Check): Cannot listen for the guest of VM {vm_id}: {e}");
                }
            }
            if vms.is_empty() {
                info!("VmDispatcher (Sanity Check): No VMs found in persistence, check complete.");
                Vec::new()
            } else {
                info!(
                    "VmDispatcher (Sanity Check): Found {} VMs in persistence, checking status...",
                    vms.len()
                );
                let changes =
                    check_and_cleanup_vms(hypervisor, event_bus_tx, healthcheck_cancel_bus, vms)
                        .await;
                info!("VmDispatcher (Sanity Check): Check complete.");
                changes
            }
        }
        Err(e) => {
            error!("VmDispatcher (Sanity Check): Failed to list VMs from repository: {e}. Skipping check.");
            Vec::new()
        }
    }
}
