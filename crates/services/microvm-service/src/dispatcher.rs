// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

use crate::{
    dispatcher_handlers::{
        handle_create_vm_command, handle_delete_vm_command, handle_get_vm_command,
        handle_resume_vm_command, handle_set_guest_network_command, handle_shutdown_vm_command,
        handle_start_vm_command, handle_stream_vm_console_command, handle_stream_vm_events_command,
        handle_suspend_vm_command, perform_startup_sanity_check,
    },
    error::VmServiceError,
    guest::Guests,
    persistence::repository::{Batch, VmRepository},
    vmm::{factory, Hypervisor, VmmType},
    worker, Command, VmEventWrapper,
};
use feos_proto::microvm::{VmState, VmStateChangedEvent};
use feos_utils::pod_id::PodId;
use log::{debug, error, info};
use prost::Message;
use std::sync::Arc;
use std::time::{Duration, Instant};
use tokio::sync::{broadcast, mpsc};

/// The commands and events kept by one commit at most: past it, a batch
/// that keeps them waiting answers none of them.
const BATCH: usize = 256;
/// A batch that takes longer than this, its commit with it, is logged.
const SLOW_BATCH: Duration = Duration::from_millis(250);
/// The events sent on that a stream may fall behind by. A batch sends its
/// events on at once, after its commit, as many as it took.
const STATUS_EVENTS: usize = 4096;

pub struct VmServiceDispatcher {
    rx: mpsc::Receiver<Command>,
    event_bus_tx: mpsc::Sender<VmEventWrapper>,
    event_bus_rx_for_dispatcher: mpsc::Receiver<VmEventWrapper>,
    status_channel_tx: broadcast::Sender<VmEventWrapper>,
    hypervisor: Arc<dyn Hypervisor>,
    repository: VmRepository,
    healthcheck_cancel_bus: broadcast::Sender<PodId>,
    guests: Arc<Guests>,
}

impl VmServiceDispatcher {
    pub async fn new(rx: mpsc::Receiver<Command>, db_url: &str) -> Result<Self, VmServiceError> {
        let (event_bus_tx, event_bus_rx_for_dispatcher) = mpsc::channel(32);
        let (status_channel_tx, _) = broadcast::channel(STATUS_EVENTS);
        let (healthcheck_cancel_bus, _) = broadcast::channel::<PodId>(32);
        let hypervisor = Arc::from(factory(VmmType::Firecracker));
        let guests = Guests::new(event_bus_tx.clone());
        info!("VmDispatcher: Connecting to persistence layer at {db_url}...");
        let repository = VmRepository::connect(db_url).await?;
        info!("VmDispatcher: Persistence layer connected successfully.");
        // Each VM's place (ADR 0074), before anything looks at a VM's
        // directory: the pods do once the service is handed to them.
        for vm in repository.list_all_vms().await? {
            crate::set_vm_place(&vm.vm_id.to_string(), &vm.config.place_dir);
        }
        Ok(Self {
            rx,
            event_bus_tx,
            event_bus_rx_for_dispatcher,
            status_channel_tx,
            hypervisor,
            repository,
            healthcheck_cancel_bus,
            guests,
        })
    }

    pub async fn run(mut self) {
        // What the check finds is recorded before any call is taken; its
        // changes are many after a reboot, and would not fit the events'
        // channel, which only this loop empties.
        let mut batch = self.repository.begin().await;
        let changes = perform_startup_sanity_check(
            &mut batch,
            self.hypervisor.clone(),
            self.event_bus_tx.clone(),
            &self.healthcheck_cancel_bus,
            &self.guests,
        )
        .await;
        for change in changes {
            self.handle_vm_event(&mut batch, change).await;
        }
        batch.commit().await;

        info!("VmDispatcher: Running and waiting for commands and events.");
        loop {
            // Events first. A command then finds every event recorded that
            // was sent before it: a worker sends its VM's event before it
            // answers, so the next call of its caller sees the change.
            // Events cannot hold the commands up for long: each comes of a
            // command, of a VMM that ended or of a guest that attached, and
            // their senders wait on a bounded channel. Commands first, a
            // steady stream of them, such as waiters asking for a VM's
            // record, kept out the events that would end their waits.
            let first = tokio::select! {
                biased;
                Some(event) = self.event_bus_rx_for_dispatcher.recv() => Taken::Event(event),
                Some(cmd) = self.rx.recv() => Taken::Command(Box::new(cmd)),
                else => {
                    info!("VmDispatcher: A channel closed, shutting down.");
                    break;
                }
            };
            // What waits meanwhile is taken too, in the same order, and
            // kept by one commit: each commit syncs the records' log, which
            // takes milliseconds, and tens of them when the disk writes
            // back much else. Every answer, worker and event sent on that
            // rests on a change comes after the commit (`Batch::then_for`).
            let started = Instant::now();
            let mut batch = self.repository.begin().await;
            let mut taken = 0;
            let mut next = Some(first);
            while let Some(item) = next.take() {
                taken += 1;
                match item {
                    Taken::Event(event) => self.handle_vm_event(&mut batch, event).await,
                    Taken::Command(cmd) => {
                        // An event sent before the command is in its
                        // channel by now: it goes first.
                        while let Ok(event) = self.event_bus_rx_for_dispatcher.try_recv() {
                            taken += 1;
                            self.handle_vm_event(&mut batch, event).await;
                        }
                        self.handle_command(&mut batch, *cmd).await;
                    }
                }
                if taken < BATCH {
                    next = match self.event_bus_rx_for_dispatcher.try_recv() {
                        Ok(event) => Some(Taken::Event(event)),
                        Err(_) => self
                            .rx
                            .try_recv()
                            .ok()
                            .map(|cmd| Taken::Command(Box::new(cmd))),
                    };
                }
            }
            let handled = started.elapsed();
            let (waited, committed) = batch.commit().await;
            if handled + committed >= SLOW_BATCH {
                info!(
                    "VmDispatcher: {taken} commands and events took {} ms, their commit {} ms, {waited} waiting for it",
                    handled.as_millis(),
                    committed.as_millis()
                );
            }
        }
    }

    async fn handle_command(&mut self, batch: &mut Batch, cmd: Command) {
        let hypervisor = self.hypervisor.clone();
        let event_bus_tx = self.event_bus_tx.clone();
        let status_channel_tx = self.status_channel_tx.clone();
        let guests = self.guests.clone();

        match cmd {
            Command::CreateVm(req, responder) => {
                handle_create_vm_command(batch, req, responder, hypervisor, event_bus_tx, guests)
                    .await;
            }
            Command::StartVm(req, responder) => {
                handle_start_vm_command(
                    batch,
                    req,
                    responder,
                    hypervisor,
                    event_bus_tx,
                    &self.healthcheck_cancel_bus,
                    guests,
                )
                .await;
            }
            // Here, not in a task: it sees every event sent before it, and
            // the records have one connection, which reads in tasks would
            // take ahead of the events' writes.
            Command::GetVm(req, responder) => {
                handle_get_vm_command(batch, req, responder, &guests).await;
            }
            Command::StreamVmEvents(req, stream_tx) => {
                handle_stream_vm_events_command(batch, req, stream_tx, status_channel_tx).await;
            }
            Command::DeleteVm(req, responder) => {
                handle_delete_vm_command(
                    batch,
                    &self.healthcheck_cancel_bus,
                    req,
                    responder,
                    hypervisor,
                    event_bus_tx,
                    guests,
                )
                .await;
            }
            Command::StreamVmConsole(input_stream, output_tx) => {
                handle_stream_vm_console_command(
                    self.repository.clone(),
                    input_stream,
                    output_tx,
                    hypervisor,
                );
            }
            Command::PingVm(req, responder) => {
                tokio::spawn(worker::handle_ping_vm(req, responder, hypervisor));
            }
            Command::ShutdownVm(req, responder) => {
                handle_shutdown_vm_command(batch, req, responder, hypervisor, event_bus_tx).await;
            }
            Command::SuspendVm(req, responder) => {
                handle_suspend_vm_command(batch, req, responder, hypervisor, event_bus_tx, guests)
                    .await;
            }
            Command::ResumeVm(req, responder) => {
                handle_resume_vm_command(
                    batch,
                    req,
                    responder,
                    hypervisor,
                    event_bus_tx,
                    &self.healthcheck_cancel_bus,
                    guests,
                )
                .await;
            }
            Command::CheckFree(vm_id, responder) => {
                let busy = match hypervisor.check_free(&vm_id) {
                    Ok(()) => None,
                    Err(crate::vmm::VmmError::Busy(why)) => Some(why),
                    Err(e) => Some(e.to_string()),
                };
                let _ = responder.send(busy);
            }
            Command::SetGuestNetwork(vm_id, network, responder) => {
                handle_set_guest_network_command(batch, vm_id, network, responder, guests).await;
            }
        }
    }

    /// Records the event's change of its VM, its state and its VMM's pid
    /// in one write, and sends it on once that is kept. A change of state
    /// whose record is gone is not sent on; other events change no record
    /// and are sent on as they are.
    async fn handle_vm_event(&mut self, batch: &mut Batch, event_wrapper: VmEventWrapper) {
        let event_to_forward = event_wrapper.clone();
        let event = event_wrapper.event;

        info!(
            "VmDispatcher_LOGGER: Event for VM '{}': ID '{}', Component '{}', Data Type '{}'",
            event.vm_id,
            event.id,
            event.component_id,
            event.data.as_ref().map_or("None", |d| &d.type_url)
        );

        let parsed_id = match PodId::parse(&event.vm_id) {
            Ok(id) => id,
            Err(e) => {
                error!(
                    "DatabaseUpdate: Could not parse the event's vm_id '{}': {e}",
                    event.vm_id
                );
                return;
            }
        };

        let state_change = match &event.data {
            Some(data) if data.type_url.contains("VmStateChangedEvent") => {
                match decode_state_change(data) {
                    Ok(change) => Some(change),
                    Err(e) => {
                        error!("DatabaseUpdate: {e} for VM {}", event.vm_id);
                        return;
                    }
                }
            }
            _ => None,
        };

        let pid = event_wrapper.process_id;
        if let Some(pid) = pid {
            info!("DatabaseUpdate: Updating pid for VM {parsed_id} to {pid}");
        }
        if let Some((new_state, reason)) = &state_change {
            info!(
                "DatabaseUpdate: Updating status for VM {parsed_id} to {new_state:?} with message: '{reason}'"
            );
        }
        let updated = match (&state_change, pid) {
            (None, None) => Ok(true),
            (status, pid) => {
                let status = status
                    .as_ref()
                    .map(|(state, reason)| (*state, reason.as_str()));
                batch.update_vm(parsed_id, status, pid).await
            }
        };
        let forward = match (updated, state_change.is_some()) {
            (Ok(true), _) => true,
            (Ok(false), true) => {
                info!(
                    "DatabaseUpdate: Update for VM {parsed_id} was a no-op (record likely already deleted). Event not forwarded."
                );
                false
            }
            (Err(e), true) => {
                error!("DatabaseUpdate: Failed to execute status update for VM {parsed_id}: {e}");
                false
            }
            (Err(e), false) => {
                error!("DatabaseUpdate: Failed to update pid for VM {parsed_id}: {e}");
                true
            }
            (Ok(false), false) => true,
        };
        if !forward {
            return;
        }
        let status_channel_tx = self.status_channel_tx.clone();
        let vm_id = event.vm_id;
        batch.then_for(Some(parsed_id), move |kept| match kept {
            Ok(()) => {
                if let Err(e) = status_channel_tx.send(event_to_forward) {
                    debug!("VmDispatcher: Failed to forward VM event for {vm_id}: {e}");
                }
            }
            Err(e) => error!("VmDispatcher: Event for VM {vm_id} not forwarded: {e}"),
        });
    }
}

/// A VM's new state and why, from a `VmStateChangedEvent`.
fn decode_state_change(data: &prost_types::Any) -> Result<(VmState, String), String> {
    let state_change = VmStateChangedEvent::decode(&*data.value)
        .map_err(|e| format!("Failed to decode VmStateChangedEvent: {e}"))?;
    let new_state = VmState::try_from(state_change.new_state).map_err(|e| {
        format!(
            "Invalid VmState value '{}' in event: {e}",
            state_change.new_state
        )
    })?;
    Ok((new_state, state_change.reason))
}

/// What the dispatcher took from its channels.
enum Taken {
    Event(VmEventWrapper),
    Command(Box<Command>),
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::persistence::{VmRecord, VmStatus};
    use crate::vmm::VmmError;
    use feos_proto::microvm::{
        CpuConfig, CreateVmRequest, DataDiskConfig, DeleteVmRequest, DeleteVmResponse,
        GetVmRequest, GuestNetworkConfig, GuestRoute, MemoryConfig, NetConfig, PingVmRequest,
        PingVmResponse, ShutdownVmRequest, ShutdownVmResponse, StartVmRequest,
        StreamVmEventsRequest, TapConfig, VmConfig, VmEvent, VmInfo,
    };
    use std::path::PathBuf;
    use std::sync::atomic::{AtomicUsize, Ordering};
    use std::time::{Duration, Instant};
    use tokio::io::DuplexStream;
    use tokio::sync::oneshot;
    use uuid::Uuid;

    /// A dispatcher on a database in memory, with the means to make VMs
    /// in it: their records, as CreateVm saves them, and their events,
    /// as their workers send them.
    async fn dispatcher() -> (
        VmServiceDispatcher,
        mpsc::Sender<Command>,
        VmRepository,
        mpsc::Sender<VmEventWrapper>,
    ) {
        let (tx, rx) = mpsc::channel(32);
        let dispatcher = VmServiceDispatcher::new(rx, "sqlite::memory:")
            .await
            .unwrap();
        let repository = dispatcher.repository.clone();
        let events = dispatcher.event_bus_tx.clone();
        (dispatcher, tx, repository, events)
    }

    /// A VM's record as CreateVm saves it.
    fn creating(vm_id: PodId) -> VmRecord {
        VmRecord {
            vm_id,
            image_uuid: Uuid::nil(),
            status: VmStatus {
                state: VmState::Creating,
                last_msg: "VM creation initiated".to_string(),
                process_id: None,
            },
            config: VmConfig::default(),
        }
    }

    /// The event of a VM's worker once its VMM is up.
    async fn created(events: &mpsc::Sender<VmEventWrapper>, vm_id: PodId) {
        crate::vmm::broadcast_state_change_event(
            events,
            &vm_id.to_string(),
            "microvm-service",
            VmStateChangedEvent {
                new_state: VmState::Created as i32,
                reason: "Hypervisor process started and VM configured".to_string(),
            },
            Some(1),
        )
        .await;
    }

    fn get_vm(vm_id: PodId) -> (Command, oneshot::Receiver<Result<VmInfo, VmServiceError>>) {
        let (answer, answered) = oneshot::channel();
        let request = GetVmRequest {
            vm_id: vm_id.to_string(),
        };
        (Command::GetVm(request, answer), answered)
    }

    async fn state(tx: &mpsc::Sender<Command>, vm_id: PodId) -> VmState {
        let (command, answered) = get_vm(vm_id);
        tx.send(command).await.unwrap();
        answered.await.unwrap().unwrap().state()
    }

    /// A command finds every event recorded that was sent before it: the
    /// next call of a worker's caller finds what the worker's call changed.
    #[tokio::test]
    async fn a_command_finds_the_events_sent_before_it_recorded() {
        let (dispatcher, tx, repository, events) = dispatcher().await;
        let vm_id = PodId::mint();
        repository.save_vm(&creating(vm_id)).await.unwrap();
        // Both wait when the dispatcher starts, the event sent first.
        created(&events, vm_id).await;
        let (command, answered) = get_vm(vm_id);
        tx.send(command).await.unwrap();
        tokio::spawn(dispatcher.run());
        let info = answered.await.unwrap().unwrap();
        assert_eq!(info.state(), VmState::Created);
    }

    /// The VMs' events are recorded while their waiters keep asking for
    /// their records, each again as soon as it has its answer, as many
    /// waiting bring-ups did: commands do not keep the dispatcher from the
    /// events that end them.
    #[tokio::test(flavor = "multi_thread", worker_threads = 4)]
    async fn events_are_recorded_while_gets_keep_coming() {
        const VMS: usize = 200;
        let (dispatcher, tx, repository, events) = dispatcher().await;
        let vms: Vec<PodId> = (0..VMS).map(|_| PodId::mint()).collect();
        for &vm_id in &vms {
            repository.save_vm(&creating(vm_id)).await.unwrap();
        }
        tokio::spawn(dispatcher.run());

        let gets = Arc::new(AtomicUsize::new(0));
        let waiters: Vec<_> = vms
            .iter()
            .map(|&vm_id| {
                let (tx, gets) = (tx.clone(), gets.clone());
                tokio::spawn(async move {
                    loop {
                        gets.fetch_add(1, Ordering::Relaxed);
                        if state(&tx, vm_id).await == VmState::Created {
                            return Instant::now();
                        }
                    }
                })
            })
            .collect();
        // The VMs are created once their waiters keep the dispatcher busy.
        while gets.load(Ordering::Relaxed) < 5 * VMS {
            tokio::time::sleep(Duration::from_millis(1)).await;
        }
        let sent = Instant::now();
        for &vm_id in &vms {
            let events = events.clone();
            tokio::spawn(async move { created(&events, vm_id).await });
        }

        let waited = tokio::time::timeout(Duration::from_secs(10), async {
            let mut last = sent;
            for waiter in waiters {
                last = last.max(waiter.await.unwrap());
            }
            last - sent
        })
        .await;
        let mut recorded = 0;
        for &vm_id in &vms {
            let record = repository.get_vm(vm_id).await.unwrap().unwrap();
            recorded += usize::from(record.status.state == VmState::Created);
        }
        let gets = gets.load(Ordering::Relaxed);
        eprintln!("{VMS} VMs: {recorded} created, the last wait ended {waited:?} after the events were sent, {gets} gets");
        assert!(
            waited.is_ok(),
            "{recorded} of {VMS} VMs created within 10 s of their events, with {gets} gets"
        );
    }

    /// After a reboot no VMM runs: every running VM is recorded stopped
    /// before the dispatcher answers a call, more of them than its events'
    /// channel holds.
    #[tokio::test]
    async fn a_reboot_with_many_vms_is_recorded_before_any_call() {
        const VMS: usize = 100;
        let (dispatcher, tx, repository, _events) = dispatcher().await;
        let vms: Vec<PodId> = (0..VMS).map(|_| PodId::mint()).collect();
        for &vm_id in &vms {
            let mut record = creating(vm_id);
            record.status.state = VmState::Running;
            record.status.process_id = Some(i64::from(i32::MAX));
            repository.save_vm(&record).await.unwrap();
        }
        tokio::spawn(dispatcher.run());
        let first = tokio::time::timeout(Duration::from_secs(10), state(&tx, vms[0]))
            .await
            .expect("the dispatcher answers");
        assert_eq!(first, VmState::Stopped);
        for &vm_id in &vms {
            assert_eq!(state(&tx, vm_id).await, VmState::Stopped);
        }
    }

    /// A hypervisor whose VMs are made, booted and deleted at once, so
    /// that what is timed is the dispatcher: its records and its loop.
    struct AtOnce;

    #[tonic::async_trait]
    impl Hypervisor for AtOnce {
        fn guest(&self) -> Option<PathBuf> {
            Some(PathBuf::from("/nonexistent/guest"))
        }
        async fn create_vm(
            &self,
            _vm_id: &str,
            _req: CreateVmRequest,
            _image_dir: PathBuf,
        ) -> Result<Option<i64>, VmmError> {
            Ok(None)
        }
        async fn start_vm(&self, _req: StartVmRequest) -> Result<i64, VmmError> {
            Ok(i64::from(i32::MAX))
        }
        async fn suspend_vm(&self, _: &str, _: bool, _: Duration) -> Result<u64, VmmError> {
            Err(VmmError::Internal("not here".to_string()))
        }
        async fn restore_vm(
            &self,
            _: &str,
            _: Option<crate::vmm::snapshot::Remote>,
        ) -> Result<i64, VmmError> {
            Err(VmmError::Internal("not here".to_string()))
        }
        async fn healthcheck_vm(
            &self,
            vm_id: String,
            _events: mpsc::Sender<VmEventWrapper>,
            mut cancel_bus: broadcast::Receiver<PodId>,
        ) {
            let Ok(id) = PodId::parse(&vm_id) else { return };
            loop {
                match cancel_bus.recv().await {
                    Ok(cancelled) if cancelled == id => return,
                    Err(broadcast::error::RecvError::Closed) => return,
                    _ => {}
                }
            }
        }
        fn is_vmm_process(&self, _: &str, _: i64) -> bool {
            false
        }
        async fn delete_vm(
            &self,
            _req: DeleteVmRequest,
            _process_id: Option<i64>,
        ) -> Result<DeleteVmResponse, VmmError> {
            Ok(DeleteVmResponse {})
        }
        async fn open_console(&self, _: &str) -> Result<DuplexStream, VmmError> {
            Err(VmmError::Internal("not here".to_string()))
        }
        async fn ping_vm(&self, _: PingVmRequest) -> Result<PingVmResponse, VmmError> {
            Err(VmmError::Internal("not here".to_string()))
        }
        async fn shutdown_vm(&self, _: ShutdownVmRequest) -> Result<ShutdownVmResponse, VmmError> {
            Err(VmmError::Internal("not here".to_string()))
        }
    }

    /// A pod's microVM as the pods' service asks for one: a network
    /// interface, its guest's network, a disk and metadata.
    fn pod_config(vm_id: PodId) -> VmConfig {
        let tap = format!("t{}", &vm_id.to_string()[..8]);
        VmConfig {
            cpus: Some(CpuConfig { vcpu_count: 1 }),
            memory: Some(MemoryConfig {
                size_mib: 256,
                ..Default::default()
            }),
            net: vec![NetConfig {
                device_id: tap.clone(),
                tap: Some(TapConfig { tap_name: tap }),
                mac_address: "02:fe:05:00:00:01".to_string(),
            }],
            guest_network: Some(GuestNetworkConfig {
                interface: "eth0".to_string(),
                dns: vec!["fd00:fe05:ffff::53".to_string()],
                hostname: vm_id.to_string(),
                ipv6_cidr: "fd00:fe05:1:2:3::17/128".to_string(),
                ipv6_gateway: "fe80::1".to_string(),
                routes: vec![GuestRoute {
                    destination: "::/0".to_string(),
                    gateway: "fe80::1".to_string(),
                    mtu: 1500,
                }],
                ..Default::default()
            }),
            data_disk: Some(DataDiskConfig {
                path: format!("/var/lib/feos/diskd/live/{vm_id}/disk"),
            }),
            metadata_json: serde_json::json!({
                "pod": vm_id.to_string(),
                "labels": {"app": "loadgen", "tier": "small"},
                "identity": "x".repeat(600),
            })
            .to_string(),
            ..Default::default()
        }
    }

    async fn ask<T>(
        tx: &mpsc::Sender<Command>,
        command: impl FnOnce(oneshot::Sender<Result<T, VmServiceError>>) -> Command,
    ) -> T {
        let (answer, answered) = oneshot::channel();
        tx.send(command(answer)).await.unwrap();
        answered.await.unwrap().unwrap()
    }

    /// Waits for an event of `vm_id`, a second at most, as a waiting
    /// bring-up of the pods' service does.
    async fn vm_event(changed: &mut broadcast::Receiver<String>, vm_id: &str) {
        let _ = tokio::time::timeout(Duration::from_secs(1), async {
            loop {
                match changed.recv().await {
                    Ok(id) if id == vm_id => return,
                    Err(broadcast::error::RecvError::Lagged(_)) => return,
                    _ => {}
                }
            }
        })
        .await;
    }

    /// The steps of a pod through the dispatcher, as the pods' service
    /// takes them: the create, its Created, the start, its guest's attach
    /// and the delete. How long each took.
    async fn pod(
        tx: mpsc::Sender<Command>,
        events: mpsc::Sender<VmEventWrapper>,
        changed: broadcast::Sender<String>,
    ) -> [Duration; 5] {
        let vm_id = PodId::mint();
        let id = vm_id.to_string();
        let mut changed = changed.subscribe();
        let mut steps = [Duration::ZERO; 5];
        let mut at = Instant::now();
        let mut step = |i: usize| {
            steps[i] = at.elapsed();
            at = Instant::now();
        };
        let get = |tx: &mpsc::Sender<Command>| {
            let request = GetVmRequest { vm_id: id.clone() };
            let tx = tx.clone();
            async move { ask(&tx, |answer| Command::GetVm(request, answer)).await }
        };
        let request = CreateVmRequest {
            config: Some(pod_config(vm_id)),
            vm_id: Some(id.clone()),
        };
        ask(&tx, |answer| Command::CreateVm(request, answer)).await;
        step(0);
        while get(&tx).await.state() != VmState::Created {
            vm_event(&mut changed, &id).await;
        }
        step(1);
        let request = StartVmRequest { vm_id: id.clone() };
        ask(&tx, |answer| Command::StartVm(request, answer)).await;
        step(2);
        // The guest attaches: an event of its uplink, which changes no
        // record, and its waiter asks again.
        assert_eq!(get(&tx).await.state(), VmState::Running);
        let attached = VmEvent {
            vm_id: id.clone(),
            id: Uuid::new_v4().to_string(),
            component_id: "guest-uplink".to_string(),
            data: Some(prost_types::Any {
                type_url: "type.googleapis.com/feos.microvm.v1.GuestAttachedEvent".to_string(),
                value: Vec::new(),
            }),
        };
        events
            .send(VmEventWrapper {
                event: attached,
                process_id: None,
            })
            .await
            .unwrap();
        vm_event(&mut changed, &id).await;
        get(&tx).await;
        step(3);
        let request = DeleteVmRequest { vm_id: id.clone() };
        ask(&tx, |answer| Command::DeleteVm(request, answer)).await;
        step(4);
        steps
    }

    fn percentile(sorted: &[Duration], p: usize) -> u128 {
        sorted[(sorted.len() * p / 100).min(sorted.len() - 1)].as_millis()
    }

    /// Times pods through the dispatcher on a file-backed `vms.db`, in the
    /// directory `VMDB_BENCH_DIR` (the temporary one by default, which may
    /// be in memory): `VMDB_BENCH_PODS` of them (400), offered at
    /// `VMDB_BENCH_RATE` a second (0: all at once).
    ///
    ///   VMDB_BENCH_DIR=/data/x cargo test -p microvm-service --release \
    ///     --lib dispatcher::tests::pods_through_the_dispatcher_are_timed \
    ///     -- --ignored --nocapture
    #[tokio::test(flavor = "multi_thread", worker_threads = 4)]
    #[ignore = "a benchmark: run by hand, on the disk to measure"]
    async fn pods_through_the_dispatcher_are_timed() {
        let env = |name: &str, default: u64| {
            std::env::var(name)
                .ok()
                .and_then(|v| v.parse().ok())
                .unwrap_or(default)
        };
        let pods = env("VMDB_BENCH_PODS", 400) as usize;
        let rate = env("VMDB_BENCH_RATE", 0);
        let dir = match std::env::var("VMDB_BENCH_DIR") {
            Ok(dir) => tempfile::tempdir_in(dir).unwrap(),
            Err(_) => tempfile::tempdir().unwrap(),
        };
        let path = dir.path().join("vms.db");
        std::fs::File::create(&path).unwrap();
        let (tx, rx) = mpsc::channel(32);
        let mut dispatcher = VmServiceDispatcher::new(rx, &format!("sqlite:{}", path.display()))
            .await
            .unwrap();
        dispatcher.hypervisor = Arc::new(AtOnce);
        let events = dispatcher.event_bus_tx.clone();
        tokio::spawn(dispatcher.run());

        // The events of all VMs, as the pods' service follows them: each
        // wakes the waiters of its VM.
        let (changed, _) = broadcast::channel::<String>(1024);
        let (stream_tx, mut stream) = mpsc::channel(128);
        tx.send(Command::StreamVmEvents(
            StreamVmEventsRequest::default(),
            stream_tx,
        ))
        .await
        .unwrap();
        let router = changed.clone();
        tokio::spawn(async move {
            while let Some(Ok(event)) = stream.recv().await {
                let _ = router.send(event.vm_id);
            }
        });

        let start = Instant::now();
        let mut running = Vec::with_capacity(pods);
        for i in 0..pods {
            if rate > 0 {
                let due = start + Duration::from_secs_f64(i as f64 / rate as f64);
                tokio::time::sleep_until(due.into()).await;
            }
            let (tx, events, changed) = (tx.clone(), events.clone(), changed.clone());
            running.push(tokio::spawn(pod(tx, events, changed)));
        }
        let mut steps: Vec<[Duration; 5]> = Vec::with_capacity(pods);
        for pod in running {
            steps.push(pod.await.unwrap());
        }
        let took = start.elapsed();

        let offered = match rate {
            0 => "all at once".to_string(),
            rate => format!("{rate}/s"),
        };
        eprintln!(
            "{pods} pods, {offered}, on {}: {:.1} s, {:.1} pods/s",
            dir.path().display(),
            took.as_secs_f64(),
            pods as f64 / took.as_secs_f64()
        );
        let names = ["create", "Created", "start", "attach", "delete", "all"];
        eprintln!("| step | median ms | p95 ms | max ms |");
        for (i, name) in names.iter().enumerate() {
            let mut times: Vec<Duration> = steps
                .iter()
                .map(|s| match i {
                    5 => s.iter().sum(),
                    i => s[i],
                })
                .collect();
            times.sort();
            eprintln!(
                "| {name} | {} | {} | {} |",
                percentile(&times, 50),
                percentile(&times, 95),
                times.last().unwrap().as_millis()
            );
        }
    }
}
