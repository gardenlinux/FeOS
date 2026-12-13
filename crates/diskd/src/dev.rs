// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

//! Device lifecycle: one thread per device owns its libublk queue
//! runtime, its top fd, its chain snapshot, and its fetch worker.
//! Shared-nothing: no lock on the request path (clippy disallowed-types;
//! the control plane's single compliance comment lives in svc.rs).

#![deny(clippy::disallowed_types)]
#![cfg_attr(not(test), deny(clippy::unwrap_used, clippy::expect_used))]

use std::cell::RefCell;
use std::collections::HashMap;
use std::fs;
use std::os::unix::io::{AsRawFd, OwnedFd};
use std::path::{Path, PathBuf};
use std::rc::Rc;
use std::sync::atomic::{AtomicBool, AtomicU32, Ordering};
use std::sync::{mpsc, Arc, OnceLock};
use std::time::{Duration, Instant};

use disk_store::chunk::Hash;
use disk_store::manifest::{Entry, EntryKind, Manifest};
use libublk::ctrl::UblkCtrl;
use libublk::ctrl_async::UblkCtrlAsync;
use libublk::io::{UblkDev, UblkQueue};
use libublk::ops::{self, TgtFd};
use libublk::{BufDesc, UblkError, UblkFlags, UblkRuntime};
use tracing::{debug, error, info, warn};

use crate::stats::DevStats;

/// Queue shape (ADR 0011).
pub const QUEUE_DEPTH: u16 = 128;
pub const MAX_IO_BYTES: u32 = 1 << 20;

/// How long a request buffer stays with its device unused before it is
/// given back to the kernel (`BufPool::trim`).
const BUF_IDLE: Duration = Duration::from_secs(5);

/// A device's cache touches go to the cache's budget actor together:
/// once this many gathered, or the first of them is this old, or at the
/// next trim (`Touches`).
const TOUCH_BATCH: usize = 64;
const TOUCH_DELAY: Duration = Duration::from_secs(1);

/// The longest the fetch of a chunk takes, its answer included: the
/// object store's client gives up on a request after 30 s and on its
/// retries after 3 min. A read that waits for it ends then at the latest,
/// in EIO.
pub const FETCH_DEADLINE: Duration = Duration::from_secs(240);

/// How long a stop waits for the device to answer the requests it holds,
/// once the reads that wait for a fetch were ended.
const DRAIN_TIMEOUT: Duration = Duration::from_secs(10);

/// Spare SQ slots beyond the armed FETCHes (see `tgt_init`).
const SQ_HEADROOM: u16 = 16;

/// Shared with the control plane — atomics only.
pub struct DevShared {
    pub stats: DevStats,
    /// Set by the control plane to mark a planned stop (device deleted
    /// instead of disowned on queue teardown).
    pub stop: AtomicBool,
    /// Set by the control plane once the device is to stop: a read that
    /// waits for a fetch ends at once, in EIO.
    pub ending: AtomicBool,
    /// The requests the device took from the driver and has not answered.
    pub held: AtomicU32,
    /// Wakes the reads that wait for a fetch (the fetch worker's eventfd),
    /// once the device is up.
    pub wake: OnceLock<Arc<OwnedFd>>,
}

impl Default for DevShared {
    fn default() -> Self {
        DevShared {
            stats: DevStats::default(),
            stop: AtomicBool::new(false),
            ending: AtomicBool::new(false),
            held: AtomicU32::new(0),
            wake: OnceLock::new(),
        }
    }
}

pub struct DeviceCtx {
    pub pod_id: String,
    pub state_dir: PathBuf,
    /// Chain with L0 first; newest layer last. Immutable snapshot; seal
    /// swaps the Arc wholesale.
    pub chain: Arc<Vec<Manifest>>,
    pub top: Option<PathBuf>,
    pub logical_size: u64,
    pub cache: Arc<disk_store::cache::Cache>,
    /// None → fetches fail with EIO (tiering disabled).
    pub s3: Option<Arc<disk_store::s3::S3>>,
    pub shared: Arc<DevShared>,
    /// Bounded parallelism of the S3 miss-hydration worker (the daemon
    /// flag `--s3-concurrency`).
    pub fetch_concurrency: usize,
}

pub struct StartedDevice {
    pub dev_id: i32,
    pub bdev: PathBuf,
    pub join: std::thread::JoinHandle<()>,
    pub shared: Arc<DevShared>,
}

enum Ready {
    Up(i32),
    Failed(String),
}

/// Why a device did not stop.
pub enum StopError {
    /// It holds requests that it did not answer within DRAIN_TIMEOUT: it
    /// is up still, and handed back, to be stopped again.
    Held { device: StartedDevice, held: u32 },
    /// Its thread panicked; the device is gone.
    Panicked,
}

/// Spawn the device thread; block until the device is up (or failed).
pub fn spawn(ctx: DeviceCtx, recover: bool) -> Result<StartedDevice, String> {
    let (tx, rx) = mpsc::channel::<Ready>();
    let shared = ctx.shared.clone();
    let name = format!("diskd-dev-{}", ctx.pod_id);
    let join = std::thread::Builder::new()
        .name(name)
        .spawn(move || dev_thread(ctx, recover, tx))
        .map_err(|e| e.to_string())?;
    match rx.recv() {
        Ok(Ready::Up(id)) => Ok(StartedDevice {
            dev_id: id,
            bdev: PathBuf::from(format!("/dev/ublkb{id}")),
            join,
            shared,
        }),
        Ok(Ready::Failed(e)) => {
            let _ = join.join();
            Err(e)
        }
        Err(_) => Err("device thread died before reporting".into()),
    }
}

/// Stop a device and delete it (StopDisk semantics: the top stays).
///
/// The driver's stop waits, in the kernel and uninterruptibly, until the
/// server answered every request it took. A device that held one for
/// good (a guest's read of a chunk whose fetch never ended) wedged the
/// stop, diskd with it, the end of its microVM, which waited in the
/// kernel for the same read, and the end of the node's feos-node pod. So
/// the reads that wait for a fetch end first, in EIO, and a device that
/// still holds a request after DRAIN_TIMEOUT is not stopped: the driver
/// is not asked, and the device is handed back.
pub fn stop(started: StartedDevice) -> Result<(), StopError> {
    started.shared.ending.store(true, Ordering::SeqCst);
    if let Some(wake) = started.shared.wake.get() {
        notify(wake);
    }
    if !drained(&started.shared.held, DRAIN_TIMEOUT) {
        let held = started.shared.held.load(Ordering::SeqCst);
        return Err(StopError::Held {
            device: started,
            held,
        });
    }
    started.shared.stop.store(true, Ordering::SeqCst);
    if let Ok(ctrl) = UblkCtrl::new_simple(started.dev_id) {
        // Quiesce first where the driver can (UBLK_F_QUIESCE, Linux
        // 6.15): it cancels the pending uring_cmds, so that the io tasks
        // unwind on QueueIsDown before kill_dev. Quiesce can race VM
        // teardown (block file still close-serving on the host side) →
        // transient EBUSY. Retry a few times. A driver without it is not
        // asked: the device is killed at once, as after a quiesce that
        // failed. The wedge of ublk_ctrl_del_dev's iou worker that a
        // kill with FETCHes armed met on 6.12 is avoided by serve()'s
        // explicit del_dev and dev_thread's leaked runtime.
        if driver_quiesces(&ctrl) {
            for attempt in 0..5u32 {
                match ctrl.quiesce_dev(3000) {
                    Ok(_) => break,
                    Err(e) => {
                        if attempt == 4 {
                            warn!(error = %e, dev = started.dev_id,
                                  "quiesce failed after retries; killing");
                        }
                        std::thread::sleep(std::time::Duration::from_millis(400));
                    }
                }
            }
        } else {
            debug!(
                dev = started.dev_id,
                "the ublk driver cannot quiesce; killing"
            );
        }
        let _ = ctrl.kill_dev();
    }
    started.join.join().map_err(|_| StopError::Panicked)
}

/// Whether `held` came to nought within `timeout`.
fn drained(held: &AtomicU32, timeout: Duration) -> bool {
    let until = Instant::now() + timeout;
    loop {
        if held.load(Ordering::SeqCst) == 0 {
            return true;
        }
        if Instant::now() >= until {
            return false;
        }
        std::thread::sleep(Duration::from_millis(20));
    }
}

/// A request the device took from the driver and has not answered yet
/// (`DevShared::held`).
struct Held<'a>(&'a AtomicU32);

impl<'a> Held<'a> {
    fn take(held: &'a AtomicU32) -> Self {
        held.fetch_add(1, Ordering::SeqCst);
        Held(held)
    }
}

impl Drop for Held<'_> {
    fn drop(&mut self) {
        self.0.fetch_sub(1, Ordering::SeqCst);
    }
}

/// Whether the ublk driver can quiesce a device (UBLK_F_QUIESCE, Linux
/// 6.15), as its features say, which libublk asked the driver for when it
/// opened `ctrl` (UBLK_U_CMD_GET_FEATURES, Linux 6.5). Without them the
/// device is taken for one that cannot: a driver before 6.5 cannot, and a
/// query that failed is asked again by the next stop's handle.
fn driver_quiesces(ctrl: &UblkCtrl) -> bool {
    quiesces(ctrl.get_driver_features())
}

/// Whether the driver's `features`, if it told them, include the quiesce.
fn quiesces(features: Option<u64>) -> bool {
    features.is_some_and(|features| features & libublk::sys::UBLK_F_QUIESCE as u64 != 0)
}

/// Closes the device thread's control ring, once the device is up.
///
/// While a thread has a control ring, libublk keeps a poll of the
/// control ring's fd in the queue ring, so that a control command's
/// completion wakes the thread. That poll is a request on an io_uring
/// fd, which io_uring tracks: when the thread exits, it cancels the
/// queue ring's requests itself, before it is marked exiting, instead
/// of leaving them to the ring's release once the process is gone. On
/// Linux 6.12 (up to 6.14) the ublk driver then aborts the requests the
/// server holds (ublk_uring_cmd_cancel_fn), after which the thread runs
/// the task work of requests dispatched to it just before, as for a
/// server alive: they go to a server that is gone, nothing aborts them,
/// and the quiesce work waits for them for good, holding the device's
/// mutex, which the next diskd's START_USER_RECOVERY waits for. The
/// device, its successor and every task doing I/O on it hang until a
/// reboot. Without a tracked request the cancel runs in the ring's exit
/// work after the thread exited, and those requests' task work, run by
/// a kworker, is requeued. 6.15 moved the abort to the char device's
/// release (ublk_ch_release_work_fn).
///
/// A NOP on the control ring completes the poll (its fd turns readable),
/// and the ring is dropped before the next park, so the poll is not armed
/// again. The ring is not needed while the device serves; a planned stop
/// opens a new one for its delete (`open_ctrl_ring`).
fn close_ctrl_ring() {
    use libublk::io_uring::{opcode, squeue};
    let _ = libublk::ublk_init_ctrl_task_ring(|ring| {
        if let Some(r) = ring.as_mut() {
            // user_data in libublk's reserved range: a CQE of no op.
            let nop: squeue::Entry128 = opcode::Nop::new().build().user_data(u64::MAX).into();
            // SAFETY: a NOP refers to no memory.
            if unsafe { r.submission().push(&nop) }.is_ok() {
                let _ = r.submit();
            }
        }
        *ring = None;
        Ok(())
    });
}

/// A control ring for the device thread again (`close_ctrl_ring`).
fn open_ctrl_ring() -> Result<(), UblkError> {
    libublk::ublk_init_ctrl_task_ring(|ring| {
        if ring.is_none() {
            *ring = Some(
                libublk::io_uring::IoUring::<libublk::io_uring::squeue::Entry128>::builder()
                    .build(16)?,
            );
        }
        Ok(())
    })
}

fn dev_thread(ctx: DeviceCtx, recover: bool, ready: mpsc::Sender<Ready>) {
    let ready_for_closure = ready.clone();
    // PR_SET_IO_FLUSHER: a userspace block server must be allowed to dip
    // into memory reserves during reclaim/writeback (ADR 0011).
    unsafe {
        libc::prctl(57 /* PR_SET_IO_FLUSHER */, 1, 0, 0, 0);
    }
    let result = std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| {
        let stop_flag = ctx.shared.clone();
        let rt = match UblkRuntime::new() {
            Ok(r) => r,
            Err(e) => {
                let _ = ready.send(Ready::Failed(format!("runtime: {e}")));
                return;
            }
        };
        rt.block_on(async move {
            if let Err(e) = run_device(ctx, recover, &ready_for_closure).await {
                let _ = ready_for_closure.send(Ready::Failed(e));
            }
        });
        if stop_flag.stop.load(Ordering::SeqCst) {
            // Planned stop: the ctrl's Drop deletes the kernel device
            // while the queue runtime tears down its io_uring — that pair
            // deadlocks on this kernel (iou worker wedged in
            // ublk_ctrl_del_dev; observed on 6.12). Leak the runtime and
            // let process teardown collect it. Bounded: one runtime per
            // planned stop; the crash path never takes it. TODO: track
            // the upstream ublk/fix proper.
            std::mem::forget(rt);
        }
    }));
    if let Err(e) = result {
        let _ = ready.send(Ready::Failed(format!("io task panic: {e:?}")));
    }
}

async fn run_device(
    ctx: DeviceCtx,
    recover: bool,
    ready: &mpsc::Sender<Ready>,
) -> Result<(), String> {
    let dev_flags = if recover {
        UblkFlags::UBLK_DEV_F_RECOVER_DEV
    } else {
        UblkFlags::UBLK_DEV_F_ADD_DEV
    };
    // USER_COPY: the request's data is copied between the driver and a
    // buffer of the device's pool while the request is served (`copy_in`,
    // `copy_out`), not into a buffer per tag that each tag holds, locked,
    // while it waits. A recovered device keeps the flags it was added
    // with: one that an older diskd added without USER_COPY is served
    // with a buffer per tag (`io_task_tag_buf`).
    let ublk_flags = (libublk::sys::UBLK_F_USER_RECOVERY
        | libublk::sys::UBLK_F_USER_RECOVERY_REISSUE
        | libublk::sys::UBLK_F_QUIESCE
        | libublk::sys::UBLK_F_USER_COPY) as u64;

    let id = if recover {
        let prev = crate::state::State::load(&ctx.state_dir)
            .ok()
            .and_then(|s| s.devices.get(&ctx.pod_id).and_then(|r| r.dev_id))
            .ok_or_else(|| format!("no previous device id for {}", ctx.pod_id))?;
        let ctrl = UblkCtrl::new_simple(prev).map_err(|e| e.to_string())?;

        ctrl.start_user_recover()
            .map_err(|e| format!("start_user_recover(dev {prev}): {e}"))?;
        prev
    } else {
        -1
    };

    let ctrl = UblkCtrlAsync::new_async(
        Some("diskd".into()),
        id,
        1,
        QUEUE_DEPTH as u32,
        MAX_IO_BYTES,
        ublk_flags,
        0,
        dev_flags,
    )
    .await
    .map_err(|e| format!("ctrl create: {e}"))?;

    serve(ctrl, ctx, ready).await
}

async fn serve(
    ctrl: UblkCtrlAsync,
    ctx: DeviceCtx,
    ready: &mpsc::Sender<Ready>,
) -> Result<(), String> {
    let logical = ctx.logical_size;
    let pod_id = ctx.pod_id.clone();

    // The top fd is registered as fixed file 1 (queue-slot fd table).
    let top_file = match &ctx.top {
        Some(p) => Some(
            fs::OpenOptions::new()
                .read(true)
                .write(true)
                .open(p)
                .map_err(|e| e.to_string())?,
        ),
        None => None,
    };

    let tgt_init = |dev: &mut UblkDev| -> Result<(), UblkError> {
        if let Some(tf) = &top_file {
            let n = dev.tgt.nr_fds;
            dev.tgt.fds[n as usize] = tf.as_raw_fd();
            dev.tgt.nr_fds = n + 1;
        }
        dev.tgt.dev_size = logical;
        // SQ headroom over the tag count. libublk defaults the queue
        // ring to exactly `queue_depth` SQEs, and our QUEUE_DEPTH armed
        // FETCHes fill it to the last slot before the thread ever parks.
        // The reactor bridges control-ring completions into the queue
        // ring by pushing a PollAdd on the ctrl fd at park time; with a
        // full SQ that push fails silently and the park is bounded only
        // by PARK_SAFETY_SECS (1 s) — every control round trip taken
        // from the queue thread (configure_queue, start_dev, quiesce)
        // then costs a flat second. Headroom keeps a slot free.
        dev.tgt.sq_depth = QUEUE_DEPTH + SQ_HEADROOM;
        dev.tgt.cq_depth = QUEUE_DEPTH + SQ_HEADROOM;
        let info = dev.dev_info;
        dev.tgt.params = libublk::sys::ublk_params {
            types: libublk::sys::UBLK_PARAM_TYPE_BASIC | libublk::sys::UBLK_PARAM_TYPE_DISCARD,
            basic: libublk::sys::ublk_param_basic {
                // VOLATILE_CACHE: guest/VMM flushes become FLUSH requests
                // reaching us (ADR 0011). Logical sectors are 512 B
                // (hypervisors/GPT); physical stays 4 KiB.
                attrs: libublk::sys::UBLK_ATTR_VOLATILE_CACHE,
                logical_bs_shift: 9,
                physical_bs_shift: 12,
                io_opt_shift: 12,
                io_min_shift: 9,
                max_sectors: info.max_io_buf_bytes >> 9,
                dev_sectors: logical >> 9,
                ..Default::default()
            },
            discard: libublk::sys::ublk_param_discard {
                // Advertised so fstrim(1) reaches us; we
                // write explicit zeros into the top (never punch).
                discard_alignment: 4096,
                discard_granularity: 4096,
                max_discard_sectors: (MAX_IO_BYTES >> 9),
                max_write_zeroes_sectors: (MAX_IO_BYTES >> 9),
                max_discard_segments: 1,
                ..Default::default()
            },
            ..Default::default()
        };
        dev.set_target_json(serde_json::json!({"diskd": {"pod_id": pod_id}}));
        Ok(())
    };

    let dev = UblkDev::new_async(ctrl.get_name(), tgt_init, &ctrl)
        .map_err(|e| format!("dev init: {e}"))?;
    let dev = Arc::new(dev);
    let q = Rc::new(UblkQueue::new(0, &dev).map_err(|e| format!("queue init: {e}"))?);

    let t_bring = Instant::now();
    let user_copy = ctrl.dev_info().flags & libublk::sys::UBLK_F_USER_COPY as u64 != 0;
    let cdev = if user_copy {
        // The driver's char device, through which requests' data is
        // copied: libublk's fd of it, which it keeps open as long as the
        // device, duplicated (the char device opens once only).
        // SAFETY: `dev` holds the fd open while this borrow lives.
        let fd = unsafe { std::os::unix::io::BorrowedFd::borrow_raw(dev.tgt.fds[0]) };
        Some(
            fd.try_clone_to_owned()
                .map_err(|e| format!("char device fd: {e}"))?,
        )
    } else {
        warn!(pod = %ctx.pod_id, "device without user copy (added by an older diskd): \
              a buffer per tag");
        None
    };
    let fetch = FetchBridge::spawn(&ctx, FETCH_DEADLINE);
    let _ = ctx.shared.wake.set(fetch.eventfd.clone());
    let io = Rc::new(IoCtx {
        top: top_file,
        touches: Touches::default(),
        zero_fd: open_zero(&ctx.state_dir)?,
        pending: RefCell::new(HashMap::new()),
        resp: RefCell::new(fetch.resp_rx.take().ok_or("fetch resp taken")?),
        fetch,
        cdev,
        bufs: BufPool::default(),
        ctx,
    });

    let n_tags = ctrl.dev_info().queue_depth;
    let mut handles = Vec::new();
    for tag in 0..n_tags {
        let q = q.clone();
        let io = io.clone();
        handles.push(tokio::task::spawn_local(async move {
            let served = if io.cdev.is_some() {
                io_task(&q, tag, io).await
            } else {
                io_task_tag_buf(&q, tag, io).await
            };
            match served {
                Err(UblkError::QueueIsDown) | Ok(()) => {}
                Err(e) => warn!(tag, error = %e, "io task failed"),
            }
        }));
    }
    // Not among `handles`: it ends with them, aborted below.
    let trim = {
        let io = io.clone();
        tokio::task::spawn_local(async move { trim_bufs(&io).await })
    };

    // Drive configure+start from a sibling task (proven shape from
    // examples/ramdisk): END_USER_RECOVERY completes only once every
    // tag armed its FETCH; awaiting it from the root future wedges the
    // device thread — io tasks never get LocalSet ticks.
    let ctrl = Rc::new(ctrl);
    let (start_tx, start_rx) = tokio::sync::oneshot::channel::<Result<i32, String>>();
    {
        let ctrl = ctrl.clone();
        let dev = dev.clone();
        handles.push(tokio::task::spawn_local(async move {
            let r = async {
                ctrl.configure_queue_async(&dev, 0, unsafe { libc::gettid() })
                    .await
                    .map_err(|e| format!("configure queue: {e}"))?;
                ctrl.start_dev_async(&dev)
                    .await
                    .map_err(|e| format!("start_dev: {e}"))?;
                Ok(ctrl.dev_info().dev_id as i32)
            }
            .await;
            let _ = start_tx.send(r);
        }));
    }

    let dev_id = match start_rx.await {
        Ok(Ok(id)) => id,
        Ok(Err(e)) => {
            warn!(error = %e, "device start failed; leaving quiesced for a successor");
            let _ = ready.send(Ready::Failed(e));
            ctrl.disown();
            return Ok(());
        }
        Err(_) => {
            let _ = ready.send(Ready::Failed("start task vanished".into()));
            ctrl.disown();
            return Ok(());
        }
    };

    close_ctrl_ring();
    info!(pod = %io.ctx.pod_id, dev_id,
          bring_up_ms = t_bring.elapsed().as_millis() as u64, "device up");
    let _ = ready.send(Ready::Up(dev_id));

    for h in handles {
        let _ = h.await;
    }
    trim.abort();
    io.touches.flush(&io.ctx.cache);
    info!(pod = %io.ctx.pod_id, dev_id, "device queue down");

    if io.ctx.shared.stop.load(Ordering::SeqCst) {
        // Planned stop: delete the device explicitly while the queue
        // rings are still alive and this thread is sane. Relying on
        // ctrl's Drop (running as the block_on future drops AFTER
        // queue-down) wedged ublk_ctrl_del_dev's iou worker on this
        // 6.12 host; explicit-early delete avoids it. The control ring
        // was closed once the device was up: a new one carries the delete.
        match open_ctrl_ring() {
            Ok(()) => {
                if let Err(e) = ctrl.del_dev_async_await().await {
                    warn!(error = %e, dev_id, "explicit del_dev failed; leaving to drop");
                }
            }
            Err(e) => warn!(error = %e, dev_id, "no control ring for del_dev; device left"),
        }
        ctrl.disown();
    } else {
        // Unplanned teardown (shutdown/crash handoff): leave the device
        // for a successor daemon to recover.
        ctrl.disown();
    }
    Ok(())
}

// ---- request path ------------------------------------------------------

enum FetchState {
    InFlight,
    Failed,
}

struct IoCtx {
    ctx: DeviceCtx,
    /// The top, open for the device's life: registered as fixed file 1,
    /// and walked for its extents by reads (`read_io`).
    top: Option<fs::File>,
    /// The cache hits not yet told to the cache's budget actor.
    touches: Touches,
    zero_fd: fs::File,
    /// hash → fetch state. RefCell: single-threaded queue runtime —
    /// device-local, not shared mutation.
    pending: RefCell<HashMap<Hash, FetchState>>,
    /// Fetch worker responses, drained on eventfd wakeups.
    resp: RefCell<mpsc::Receiver<(Hash, bool)>>,
    fetch: FetchBridge,
    /// The driver's char device, which requests' data is copied through;
    /// None for a device without user copy.
    cdev: Option<OwnedFd>,
    /// The buffers requests are served from (user copy).
    bufs: BufPool,
}

/// One io task per tag: fetch → copy in → handle → copy out → commit,
/// forever. The tag holds no buffer while it waits for a request: one is
/// taken from the device's pool for the requests that carry data.
async fn io_task(q: &UblkQueue, tag: u16, io: Rc<IoCtx>) -> Result<(), UblkError> {
    q.submit_io_prep_cmd(tag, BufDesc::Slice(&[]), 0, None)
        .await?;

    loop {
        // Taken from the driver; answered by the commit.
        let held = Held::take(&io.ctx.shared.held);
        let iod = q.get_iod(tag);
        let op = iod.op_flags & 0xff;
        let off = iod.start_sector << 9;
        let bytes = iod.nr_sectors << 9;

        let t0 = Instant::now();
        let res = match op {
            libublk::sys::UBLK_IO_OP_READ
            | libublk::sys::UBLK_IO_OP_WRITE
            | libublk::sys::UBLK_IO_OP_DISCARD
            | libublk::sys::UBLK_IO_OP_WRITE_ZEROES => {
                handle_copied(&io, q.get_qid(), tag, op, off, bytes as usize).await
            }
            _ => handle_io(&io, op, off, &mut [], 0).await,
        };
        account(&io, op, bytes, t0, res);

        drop(held);
        q.submit_io_commit_cmd(tag, BufDesc::Slice(&[]), res)
            .await?;
    }
}

/// A request with data, in a buffer of the pool: a write's data is
/// copied in from the driver first, a read's out to it after.
async fn handle_copied(io: &Rc<IoCtx>, qid: u16, tag: u16, op: u32, off: u64, bytes: usize) -> i32 {
    let Some(cdev) = &io.cdev else {
        return -libc::EIO;
    };
    if bytes > MAX_IO_BYTES as usize {
        return -libc::EINVAL;
    }
    let Some(mut buf) = io.bufs.take() else {
        return -libc::ENOMEM;
    };
    let pos = libublk::io::UblkIOCtx::ublk_user_copy_pos(qid, tag, 0);
    let mut res = if op == libublk::sys::UBLK_IO_OP_WRITE {
        copy_in(cdev, &mut buf.as_mut_slice()[..bytes], pos)
    } else {
        0
    };
    if res == 0 {
        res = handle_io(io, op, off, buf.as_mut_slice(), bytes).await;
    }
    if op == libublk::sys::UBLK_IO_OP_READ && res > 0 {
        let r = copy_out(cdev, &buf.as_mut_slice()[..res as usize], pos);
        if r < 0 {
            res = r;
        }
    }
    io.bufs.put(buf);
    res
}

/// A write's data, from the driver into `buf`: 0, or a negative errno.
fn copy_in(cdev: &OwnedFd, buf: &mut [u8], pos: u64) -> i32 {
    match nix::sys::uio::pread(cdev, buf, pos as libc::off_t) {
        Ok(n) if n == buf.len() => 0,
        Ok(_) => -libc::EIO,
        Err(e) => -(e as i32),
    }
}

/// A read's data, from `buf` to the driver: 0, or a negative errno.
fn copy_out(cdev: &OwnedFd, buf: &[u8], pos: u64) -> i32 {
    match nix::sys::uio::pwrite(cdev, buf, pos as libc::off_t) {
        Ok(n) if n == buf.len() => 0,
        Ok(_) => -libc::EIO,
        Err(e) => -(e as i32),
    }
}

/// One io task per tag of a device without user copy: the driver copies
/// a request's data into and out of the tag's own buffer, which the tag
/// holds while it waits.
async fn io_task_tag_buf(q: &UblkQueue, tag: u16, io: Rc<IoCtx>) -> Result<(), UblkError> {
    let mut buf = libublk::helpers::IoBuf::<u8>::new(MAX_IO_BYTES as usize);
    q.submit_io_prep_cmd(tag, BufDesc::Slice(buf.as_slice()), 0, Some(&buf))
        .await?;

    loop {
        // Taken from the driver; answered by the commit.
        let held = Held::take(&io.ctx.shared.held);
        let iod = q.get_iod(tag);
        let op = iod.op_flags & 0xff;
        let off = iod.start_sector << 9;
        let bytes = iod.nr_sectors << 9;

        let t0 = Instant::now();
        let res = handle_io(&io, op, off, buf.as_mut_slice(), bytes as usize).await;
        account(&io, op, bytes, t0, res);

        drop(held);
        q.submit_io_commit_cmd(tag, BufDesc::Slice(buf.as_slice()), res)
            .await?;
    }
}

/// A served request in the device's counters.
fn account(io: &IoCtx, op: u32, bytes: u32, t0: Instant, res: i32) {
    let st = &io.ctx.shared.stats;
    match op {
        libublk::sys::UBLK_IO_OP_READ => {
            DevStats::bump(&st.reads);
            DevStats::add(&st.read_bytes, bytes as u64);
            st.read_hist.record(t0.elapsed());
        }
        libublk::sys::UBLK_IO_OP_WRITE => {
            st.write_hist.record(t0.elapsed());
        }
        libublk::sys::UBLK_IO_OP_FLUSH => {
            DevStats::bump(&st.flushes);
            st.flush_hist.record(t0.elapsed());
        }
        _ => {}
    }
    if res < 0 && res != -libc::EROFS {
        DevStats::bump(&st.errors);
    }
}

// ---- request buffers ---------------------------------------------------

/// A request buffer of MAX_IO_BYTES: anonymous memory mapped by itself,
/// so that dropping it gives it back to the kernel whatever the
/// allocator, and only the pages a request touched are resident.
struct Buf {
    ptr: std::ptr::NonNull<libc::c_void>,
}

impl Buf {
    const LEN: std::num::NonZeroUsize = match std::num::NonZeroUsize::new(MAX_IO_BYTES as usize) {
        Some(len) => len,
        None => panic!("MAX_IO_BYTES is zero"),
    };

    fn new() -> Option<Buf> {
        use nix::sys::mman::{mmap_anonymous, MapFlags, ProtFlags};
        // SAFETY: a fresh private mapping, nothing else refers to it.
        let ptr = unsafe {
            mmap_anonymous(
                None,
                Self::LEN,
                ProtFlags::PROT_READ | ProtFlags::PROT_WRITE,
                MapFlags::MAP_PRIVATE,
            )
        };
        match ptr {
            Ok(ptr) => Some(Buf { ptr }),
            Err(e) => {
                warn!(error = %e, "request buffer: mmap failed");
                None
            }
        }
    }

    fn as_mut_slice(&mut self) -> &mut [u8] {
        // SAFETY: the mapping is LEN bytes, readable and writable, and
        // owned by this Buf, which `&mut self` borrows exclusively.
        unsafe { std::slice::from_raw_parts_mut(self.ptr.as_ptr() as *mut u8, Self::LEN.get()) }
    }
}

impl Drop for Buf {
    fn drop(&mut self) {
        // SAFETY: the mapping is this Buf's own, and no slice of it
        // outlives it.
        if let Err(e) = unsafe { nix::sys::mman::munmap(self.ptr, Self::LEN.get()) } {
            warn!(error = %e, "request buffer: munmap failed");
        }
    }
}

/// A device's request buffers: as many as it serves requests with data
/// at once, kept while they are used. A buffer free since the last trim
/// was not needed for BUF_IDLE and is given back: an idle device holds
/// none.
#[derive(Default)]
struct BufPool {
    /// Free buffers; the last one was used last.
    free: RefCell<Vec<Buf>>,
    /// The fewest free since the last trim: as many were not used since.
    unused: std::cell::Cell<usize>,
}

impl BufPool {
    fn take(&self) -> Option<Buf> {
        let mut free = self.free.borrow_mut();
        let buf = free.pop();
        self.unused.set(self.unused.get().min(free.len()));
        buf.or_else(Buf::new)
    }

    fn put(&self, buf: Buf) {
        self.free.borrow_mut().push(buf);
    }

    /// Gives back the buffers not used since the last trim, the ones
    /// used longest ago (at the front).
    fn trim(&self) {
        let mut free = self.free.borrow_mut();
        let unused = self.unused.get().min(free.len());
        free.drain(..unused);
        self.unused.set(free.len());
    }

    #[cfg(test)]
    fn len(&self) -> usize {
        self.free.borrow().len()
    }
}

/// Trims the device's buffers every BUF_IDLE, until it is aborted.
async fn trim_bufs(io: &IoCtx) {
    loop {
        match ops::sleep(BUF_IDLE) {
            Ok(sleep) => {
                if sleep.await.is_err() {
                    return;
                }
            }
            Err(_) => return,
        }
        io.bufs.trim();
        io.touches.flush(&io.ctx.cache);
    }
}

/// A device's cache hits, told to the cache's budget actor together
/// (`Cache::touch_all`) rather than one message, and a wakeup of its
/// thread, a read. Its LRU order lags by TOUCH_DELAY at most, or by a
/// trim's BUF_IDLE for a device that went idle; a chunk evicted early for
/// it is read from the object store again (a chunk the bucket lacks is
/// pinned, not in the LRU).
#[derive(Default)]
struct Touches {
    hashes: RefCell<Vec<Hash>>,
    /// When the first of `hashes` was touched.
    since: std::cell::Cell<Option<Instant>>,
}

impl Touches {
    fn touch(&self, hash: &Hash, cache: &disk_store::cache::Cache) {
        let full = {
            let mut hashes = self.hashes.borrow_mut();
            // A chunk read again before the batch went counts once, at its
            // first read.
            if !hashes.contains(hash) {
                hashes.push(*hash);
            }
            hashes.len() >= TOUCH_BATCH
        };
        let since = match self.since.get() {
            Some(t) => t,
            None => {
                let now = Instant::now();
                self.since.set(Some(now));
                now
            }
        };
        if full || since.elapsed() >= TOUCH_DELAY {
            self.flush(cache);
        }
    }

    fn flush(&self, cache: &disk_store::cache::Cache) {
        let hashes = std::mem::take(&mut *self.hashes.borrow_mut());
        self.since.set(None);
        cache.touch_all(hashes);
    }
}

async fn handle_io(io: &Rc<IoCtx>, op: u32, off: u64, buf: &mut [u8], bytes: usize) -> i32 {
    match op {
        libublk::sys::UBLK_IO_OP_READ => read_io(io, off, &mut buf[..bytes]).await,
        libublk::sys::UBLK_IO_OP_WRITE => write_io(io, off, &buf[..bytes]).await,
        libublk::sys::UBLK_IO_OP_FLUSH => flush_io(io).await,
        // discard/write-zeroes = explicit zero writes into the top
        // (punching holes would resurrect parent data — ADR 0011).
        libublk::sys::UBLK_IO_OP_DISCARD | libublk::sys::UBLK_IO_OP_WRITE_ZEROES => {
            zero_write_io(io, off, buf, bytes).await
        }
        _ => -libc::EOPNOTSUPP,
    }
}

/// Write (ADR 0011): goes to `top.img` only, at the same offset, from
/// the request's pages. Sealed layers are never written; no runtime CoW.
async fn write_io(io: &Rc<IoCtx>, off: u64, buf: &[u8]) -> i32 {
    let st = &io.ctx.shared.stats;
    DevStats::bump(&st.writes);
    DevStats::add(&st.write_bytes, buf.len() as u64);
    if off + buf.len() as u64 > io.ctx.logical_size {
        return -libc::EINVAL;
    }
    // The top fd is registered as fixed file 1 whenever a top exists.
    // SAFETY: `buf` is this tag's queue-slot buffer; the kernel copied
    // the request into it at fetch (6.12) and it outlives the await.
    let r = match unsafe { ops::write_at_raw(TgtFd::Fixed(1), buf.as_ptr(), buf.len() as u32, off) }
    {
        Ok(fut) => fut.await,
        Err(_) => -libc::EIO,
    };
    tracing::debug!(pod = io.ctx.pod_id, off, len = buf.len(), r, "write_io");
    r
}

async fn read_io(io: &Rc<IoCtx>, off: u64, buf: &mut [u8]) -> i32 {
    let logical = io.ctx.logical_size;
    if off >= logical {
        return -libc::EINVAL;
    }
    let end = (off + buf.len() as u64).min(logical);
    let bytes = end - off;

    // The top's block-granular data extents override the chain (holes
    // inherit). Split the request into top-covered and chain spans. Only
    // the request's range is walked: a walk of the whole top costs a read
    // as many seeks as the top has extents.
    let mut top_ranges: Vec<(u64, u64)> = Vec::new();
    if let Some(top) = &io.top
        && disk_store::seal::data_extents_in(top, off, end, &mut top_ranges).is_err()
    {
        return -libc::EIO;
    }

    enum Src {
        Top,
        Chain,
    }
    let mut spans: Vec<(u64, u64, Src)> = Vec::new();
    let mut cursor = off;
    for (s, e) in top_ranges {
        if s > cursor {
            spans.push((cursor, s, Src::Chain));
        }
        spans.push((s, e, Src::Top));
        cursor = e;
    }
    if cursor < end {
        spans.push((cursor, end, Src::Chain));
    }

    let chain = io.ctx.chain.clone();
    for (s, e, src) in spans {
        let rel = (s - off) as usize;
        let sub = &mut buf[rel..rel + (e - s) as usize];
        let r = match src {
            Src::Top => read_top(io, s, sub).await,
            Src::Chain => read_chain(io, &chain, s, sub).await,
        };
        if r < 0 {
            return r;
        }
    }
    bytes as i32
}

async fn read_top(io: &Rc<IoCtx>, off: u64, buf: &mut [u8]) -> i32 {
    if io.top.is_none() {
        return -libc::EIO;
    }
    // The top fd is registered as fixed file 1 whenever a top exists.
    // SAFETY: `buf` is this request's buffer; it outlives the await and
    // is not used concurrently.
    match unsafe { ops::read_at_raw(TgtFd::Fixed(1), buf.as_mut_ptr(), buf.len() as u32, off) } {
        Ok(fut) => fut.await,
        Err(_) => -libc::EIO,
    }
}

/// Chain-covered span, chunk by chunk: cache hit → raw-file read into
/// the request buffer; `zero`/absent → shared zero file; miss → S3.
async fn read_chain(io: &Rc<IoCtx>, chain: &[Manifest], off: u64, buf: &mut [u8]) -> i32 {
    let Some(head) = chain.last() else {
        return -libc::EIO;
    };
    let cs = head.chunk_size as u64;
    let logical = head.logical_size;
    let end = off + buf.len() as u64;
    let parents: Vec<&Manifest> = chain[..chain.len() - 1].iter().collect();
    let mut pos = off;
    while pos < end {
        let chunk_off = pos - (pos % cs);
        let in_chunk = (pos - chunk_off) as usize;
        let want = ((chunk_off + cs).min(end) - pos) as usize;
        let dst = &mut buf[(pos - off) as usize..(pos - off) as usize + want];

        if chunk_off >= logical {
            // Beyond the last logical chunk: zeros.
            let r = read_zero(io, dst).await;
            if r < 0 {
                return r;
            }
            pos += want as u64;
            continue;
        }

        match Manifest::resolve(head, &parents, chunk_off) {
            None
            | Some(Entry {
                kind: EntryKind::Zero,
                ..
            }) => {
                let r = read_zero(io, dst).await;
                if r < 0 {
                    return r;
                }
            }
            Some(Entry {
                kind: EntryKind::Data,
                hash,
                raw_len,
                ..
            }) => {
                let hash = Hash::from_bytes(*hash);
                let r = read_chunk(io, &hash, *raw_len, in_chunk, dst).await;
                if r < 0 {
                    return r;
                }
            }
        }
        pos += want as u64;
    }
    buf.len() as i32
}

async fn read_zero(io: &Rc<IoCtx>, buf: &mut [u8]) -> i32 {
    // SAFETY: queue-slot buffer; outlives the await.
    match unsafe {
        ops::read_at_raw(
            TgtFd::Raw(io.zero_fd.as_raw_fd()),
            buf.as_mut_ptr(),
            buf.len() as u32,
            0,
        )
    } {
        Ok(fut) => fut.await,
        Err(_) => -libc::EIO,
    }
}

async fn read_chunk(
    io: &Rc<IoCtx>,
    hash: &Hash,
    raw_len: u32,
    in_chunk: usize,
    dst: &mut [u8],
) -> i32 {
    let st = &io.ctx.shared.stats;
    if let Ok(f) = io.ctx.cache.open_chunk(hash) {
        io.touches.touch(hash, &io.ctx.cache);
        DevStats::bump(&st.cache_hits);
        // SAFETY: queue-slot buffer; outlives the await.
        return match unsafe {
            ops::read_at_raw(
                TgtFd::Raw(f.as_raw_fd()),
                dst.as_mut_ptr(),
                dst.len() as u32,
                in_chunk as u64,
            )
        } {
            Ok(fut) => fut.await,
            Err(_) => -libc::EIO,
        };
    }

    DevStats::bump(&st.cache_misses);
    match fetch_chunk(io, hash, raw_len).await {
        Ok(()) => {}
        Err(()) => {
            DevStats::bump(&st.errors);
            return -libc::EIO;
        }
    }
    match io.ctx.cache.open_chunk(hash) {
        Ok(f) => {
            // SAFETY: queue-slot buffer; outlives the await.
            match unsafe {
                ops::read_at_raw(
                    TgtFd::Raw(f.as_raw_fd()),
                    dst.as_mut_ptr(),
                    dst.len() as u32,
                    in_chunk as u64,
                )
            } {
                Ok(fut) => fut.await,
                Err(_) => -libc::EIO,
            }
        }
        Err(_) => {
            DevStats::bump(&st.errors);
            -libc::EIO
        }
    }
}

/// Ensure `hash` is in the local cache, fetching via the worker if not.
/// Concurrent tags coalesce on one fetch (`pending` map); wakeups arrive
/// as eventfd readiness polled inside the ring.
async fn fetch_chunk(io: &Rc<IoCtx>, hash: &Hash, raw_len: u32) -> Result<(), ()> {
    // A device that is to stop waits for no fetch (`stop`).
    if io.ctx.shared.ending.load(Ordering::SeqCst) {
        return Err(());
    }
    let failed = io
        .pending
        .borrow()
        .get(hash)
        .map(|s| matches!(s, FetchState::Failed));
    match failed {
        None => request_chunk(io, hash, raw_len)?,
        Some(false) => {}
        Some(true) => {
            io.pending.borrow_mut().remove(hash);
            return Err(());
        }
    }
    loop {
        // SAFETY: plain poll, no buffer.
        match ops::poll_add(TgtFd::Raw(io.fetch.eventfd_raw()), libc::POLLIN as u32) {
            Ok(fut) => {
                let _ = fut.await;
            }
            Err(_) => return Err(()),
        }
        if io.ctx.shared.ending.load(Ordering::SeqCst) {
            return Err(());
        }
        // Drain worker responses; mark failures so waiters can EIO.
        while let Ok((h, ok)) = io.resp.borrow_mut().try_recv() {
            if !ok {
                io.pending.borrow_mut().insert(h, FetchState::Failed);
            }
        }
        if io.ctx.cache.contains(hash) {
            io.pending.borrow_mut().remove(hash);
            return Ok(());
        }
        let failed = io
            .pending
            .borrow()
            .get(hash)
            .map(|s| matches!(s, FetchState::Failed));
        match failed {
            Some(true) => {
                io.pending.borrow_mut().remove(hash);
                return Err(());
            }
            Some(false) => {}
            // The fetch this tag waited on is over and no entry is left:
            // another tag took its failure (or its chunk was evicted at
            // once). Waiting on would wait for nothing (a guest's reads
            // hung for good on a chunk the bucket lacked, and with them
            // the device's stop): ask again, and learn that fetch's end.
            None => request_chunk(io, hash, raw_len)?,
        }
    }
}

/// Asks the fetch worker for `hash`, which no fetch is in flight for.
fn request_chunk(io: &Rc<IoCtx>, hash: &Hash, raw_len: u32) -> Result<(), ()> {
    io.pending.borrow_mut().insert(*hash, FetchState::InFlight);
    io.fetch.request(*hash, raw_len).map_err(|_| {
        io.pending.borrow_mut().remove(hash);
    })
}

/// Discard/write-zeroes: zero-write the range into `top.img` —
/// never punch, so sealed-parent data cannot resurrect (ADR 0011,
/// store's `discard_no_resurrection` documents the trap). The range is
/// ≥ block-aligned by construction; writes are chunked at MAX_IO_BYTES.
async fn zero_write_io(io: &Rc<IoCtx>, off: u64, buf: &mut [u8], len: usize) -> i32 {
    let st = &io.ctx.shared.stats;
    DevStats::bump(&st.discards);
    if off + len as u64 > io.ctx.logical_size {
        return -libc::EINVAL;
    }
    let mut cursor = off;
    for chunk in buf[..len].chunks_mut(MAX_IO_BYTES as usize) {
        chunk.fill(0);
        // SAFETY: the zeroed slot buffer outlives each await.
        match unsafe {
            ops::write_at_raw(TgtFd::Fixed(1), chunk.as_ptr(), chunk.len() as u32, cursor)
        } {
            Ok(fut) => {
                let r = fut.await;
                if r < 0 {
                    return r;
                }
            }
            Err(_) => return -libc::EIO,
        }
        cursor += chunk.len() as u64;
    }
    len as i32
}

async fn flush_io(io: &Rc<IoCtx>) -> i32 {
    // The mutable top is the only runtime-writable file; a read-only
    // chain has nothing to flush.
    if io.top.is_none() {
        return 0;
    }
    // The top fd is registered as fixed file 1 whenever a top exists.
    match ops::fsync(TgtFd::Fixed(1), true) {
        Ok(fut) => fut.await,
        Err(_) => -libc::EIO,
    }
}

// ---- fetch bridge ------------------------------------------------------

/// One S3 fetch worker per device: a std thread with a tiny tokio
/// runtime (reqwest needs IO+time drivers), fed by an unbounded channel;
/// misses hydrate at bounded parallelism (`fetch_concurrency`) while the device thread never awaits more than one miss
/// per request (it coalesces on `pending`). Completions respond on a
/// std mpsc AND write an eventfd that io tasks poll via `poll_add` —
/// the wakeup stays ring-native.
struct FetchBridge {
    req: tokio::sync::mpsc::UnboundedSender<(Hash, u32)>,
    resp_rx: RefCell<Option<mpsc::Receiver<(Hash, bool)>>>,
    eventfd: Arc<std::os::unix::io::OwnedFd>,
}

fn eventfd_new() -> Arc<std::os::unix::io::OwnedFd> {
    use std::os::unix::io::FromRawFd;
    // SAFETY: eventfd() either returns a valid fd or -1 (asserted).
    let fd = unsafe { libc::eventfd(0, libc::EFD_CLOEXEC) };
    assert!(fd >= 0, "eventfd");
    Arc::new(unsafe { std::os::unix::io::OwnedFd::from_raw_fd(fd) })
}

/// The answer to one fetch request. It is sent once, and also when the
/// fetch's task ends without one (a panic): a read waits for its answer,
/// and for nothing else.
struct Answer {
    hash: Hash,
    tx: mpsc::Sender<(Hash, bool)>,
    efd: Arc<OwnedFd>,
    sent: bool,
}

impl Answer {
    fn send(mut self, ok: bool) {
        self.answer(ok);
    }

    fn answer(&mut self, ok: bool) {
        if !self.sent {
            self.sent = true;
            let _ = self.tx.send((self.hash, ok));
            notify(&self.efd);
        }
    }
}

impl Drop for Answer {
    fn drop(&mut self) {
        self.answer(false);
    }
}

impl FetchBridge {
    /// The device's fetch worker: every request is answered, within
    /// `deadline`.
    fn spawn(ctx: &DeviceCtx, deadline: Duration) -> FetchBridge {
        let (req, mut req_rx) = tokio::sync::mpsc::unbounded_channel::<(Hash, u32)>();
        let (resp_tx, resp_rx) = mpsc::channel::<(Hash, bool)>();
        let eventfd = eventfd_new();
        let cache = ctx.cache.clone();
        let s3 = ctx.s3.clone();
        let stats = ctx.shared.clone();
        let efd = eventfd.clone();
        let concurrency = ctx.fetch_concurrency.max(1);
        let pod = ctx.pod_id.clone();

        let name = format!("diskd-fetch-{}", ctx.pod_id);
        if let Err(e) = std::thread::Builder::new().name(name).spawn(move || {
            let rt = match tokio::runtime::Builder::new_current_thread()
                .enable_all()
                .build()
            {
                Ok(r) => r,
                Err(_) => return,
            };
            rt.block_on(async move {
                let local = tokio::task::LocalSet::new();
                local.spawn_local(async move {
                    let sem = Arc::new(tokio::sync::Semaphore::new(concurrency));
                    while let Some((hash, raw_len)) = req_rx.recv().await {
                        let cache = cache.clone();
                        let s3 = s3.clone();
                        let stats = stats.clone();
                        let answer = Answer {
                            hash,
                            tx: resp_tx.clone(),
                            efd: efd.clone(),
                            sent: false,
                        };
                        let pod = pod.clone();
                        // Bounded parallelism: when the pool is full the
                        // loop awaits a permit; requests queue.
                        let Ok(permit) = sem.clone().acquire_owned().await else {
                            break;
                        };
                        tokio::task::spawn_local(async move {
                            let outcome = if cache.contains(&hash) {
                                true
                            } else {
                                match &s3 {
                                    Some(s3) => match tokio::time::timeout(
                                        deadline,
                                        s3.get_chunk(&hash, raw_len),
                                    )
                                    .await
                                    {
                                        Err(_) => {
                                            error!(
                                                pod = %pod,
                                                chunk = %hash.to_hex(),
                                                secs = deadline.as_secs(),
                                                "chunk fetch ran out of time; its reads end in EIO"
                                            );
                                            false
                                        }
                                        Ok(Err(_)) => false,
                                        Ok(Ok(raw)) => cache
                                            .admit(&hash, &raw)
                                            .map(|_| {
                                                DevStats::bump(&stats.stats.s3_fetches);
                                                DevStats::add(
                                                    &stats.stats.s3_fetch_bytes,
                                                    raw.len() as u64,
                                                );
                                                true
                                            })
                                            .unwrap_or(false),
                                    },
                                    None => false,
                                }
                            };
                            drop(permit);
                            answer.send(outcome);
                        });
                    }
                });
                local.await;
            });
        }) {
            warn!(error = %e, "fetch worker spawn failed; fetches will EIO");
        }

        FetchBridge {
            req,
            resp_rx: RefCell::new(Some(resp_rx)),
            eventfd,
        }
    }

    fn request(&self, hash: Hash, raw_len: u32) -> Result<(), ()> {
        self.req.send((hash, raw_len)).map_err(|_| ())
    }

    fn eventfd_raw(&self) -> std::os::unix::io::RawFd {
        self.eventfd.as_raw_fd()
    }
}

fn notify(efd: &OwnedFd) {
    let buf = 1u64.to_ne_bytes();
    // SAFETY: valid fd, valid buffer of 8 bytes.
    unsafe {
        libc::write(efd.as_raw_fd(), buf.as_ptr() as *const libc::c_void, 8);
    }
}

/// Shared zero file (ADR 0011): `zero` entries are served by reading
/// it, no chunk I/O. MAX_IO_BYTES covers any request.
fn open_zero(state_dir: &Path) -> Result<fs::File, String> {
    let p = state_dir.join("zero.bin");
    if !p.is_file() {
        let f = fs::File::create(&p).map_err(|e| e.to_string())?;
        f.set_len(MAX_IO_BYTES as u64).map_err(|e| e.to_string())?;
    }
    fs::File::open(&p).map_err(|e| e.to_string())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_stop_quiesces_as_its_handle_says() {
        let quiesce = libublk::sys::UBLK_F_QUIESCE as u64;
        let recovery = libublk::sys::UBLK_F_USER_RECOVERY as u64;
        // A query that failed decides nothing for the next stop.
        assert!(!quiesces(None), "a driver that did not tell");
        assert!(quiesces(Some(recovery | quiesce)));
        assert!(!quiesces(Some(recovery)), "a driver before 6.15");
    }

    #[test]
    fn a_device_is_drained_once_it_holds_no_request() {
        let held = AtomicU32::new(0);
        assert!(drained(&held, Duration::ZERO));

        let one = Held::take(&held);
        let begin = Instant::now();
        assert!(!drained(&held, Duration::from_millis(100)));
        assert!(begin.elapsed() >= Duration::from_millis(100));

        // Answered meanwhile: drained before the timeout.
        let held = Arc::new(AtomicU32::new(0));
        let answered = {
            let held = held.clone();
            std::thread::spawn(move || {
                let _one = Held::take(&held);
                std::thread::sleep(Duration::from_millis(100));
            })
        };
        while held.load(Ordering::SeqCst) == 0 {
            std::thread::yield_now();
        }
        assert!(drained(&held, Duration::from_secs(10)));
        answered.join().unwrap();
        drop(one);
    }

    #[test]
    fn an_idle_device_gives_its_buffers_back() {
        let pool = BufPool::default();
        // A burst of three requests at once.
        let mut bufs: Vec<Buf> = (0..3).map(|_| pool.take().unwrap()).collect();
        for buf in &mut bufs {
            let slice = buf.as_mut_slice();
            assert_eq!(slice.len(), MAX_IO_BYTES as usize);
            slice[0] = 1;
            slice[slice.len() - 1] = 1;
        }
        let hot = bufs[2].ptr;
        bufs.drain(..).for_each(|buf| pool.put(buf));
        assert_eq!(pool.len(), 3);
        // The burst's period: all three were used.
        pool.trim();
        assert_eq!(pool.len(), 3);
        // One request at a time: one buffer, the one used last.
        for _ in 0..10 {
            let buf = pool.take().unwrap();
            assert_eq!(buf.ptr, hot);
            pool.put(buf);
        }
        pool.trim();
        assert_eq!(pool.len(), 1, "the two not used are given back");
        assert_eq!(pool.take().map(|buf| buf.ptr), Some(hot));
        pool.trim();
        assert_eq!(pool.len(), 0, "taken, and not put back");
        // Idle: nothing is held.
        pool.trim();
        assert_eq!(pool.len(), 0);
    }

    #[test]
    fn cache_hits_reach_the_cache_together() {
        let dir = tempfile::tempdir().unwrap();
        // Room for two chunks of 4 KiB.
        let cache = disk_store::cache::Cache::open(dir.path(), 8192).unwrap();
        let chunk = |i: u8| {
            let data = vec![i; 4096];
            let hash = disk_store::chunk::hash(&data);
            cache.admit(&hash, &data).unwrap();
            hash
        };
        let (a, b) = (chunk(1), chunk(2));
        let touches = Touches::default();
        // Gathered: `a` stays the oldest until they are told.
        touches.touch(&a, &cache);
        touches.touch(&a, &cache);
        assert_eq!(touches.hashes.borrow().len(), 1, "a chunk counts once");
        touches.flush(&cache);
        assert!(touches.hashes.borrow().is_empty());
        let c = chunk(3);
        cache.stats().unwrap();
        assert!(cache.contains(&a), "the touched chunk stays");
        assert!(!cache.contains(&b) && cache.contains(&c));
        // A full batch goes at once.
        for i in 0..TOUCH_BATCH {
            touches.touch(&disk_store::chunk::hash(&i.to_le_bytes()), &cache);
        }
        assert!(touches.hashes.borrow().is_empty());
    }

    fn answer(tx: &mpsc::Sender<(Hash, bool)>, efd: &Arc<OwnedFd>, hash: Hash) -> Answer {
        Answer {
            hash,
            tx: tx.clone(),
            efd: efd.clone(),
            sent: false,
        }
    }

    #[test]
    fn a_fetch_is_answered_once_and_also_when_its_task_panics() {
        let (tx, rx) = mpsc::channel();
        let efd = eventfd_new();
        let (a, b) = (blake3::hash(b"a"), blake3::hash(b"b"));
        answer(&tx, &efd, a).send(true);
        assert_eq!(rx.try_recv().unwrap(), (a, true));
        assert!(rx.try_recv().is_err(), "answered twice");

        // A task that panics before it answers answers as a failure.
        let rt = tokio::runtime::Builder::new_current_thread()
            .build()
            .unwrap();
        let local = tokio::task::LocalSet::new();
        let task = answer(&tx, &efd, b);
        let ended = local.block_on(&rt, async move {
            tokio::task::spawn_local(async move {
                let _answer = task;
                panic!("the fetch fell over");
            })
            .await
        });
        assert!(ended.unwrap_err().is_panic());
        assert_eq!(rx.try_recv().unwrap(), (b, false));
        // And the reads that wait are woken.
        let mut pfd = libc::pollfd {
            fd: efd.as_raw_fd(),
            events: libc::POLLIN,
            revents: 0,
        };
        // SAFETY: one valid pollfd.
        assert_eq!(unsafe { libc::poll(&mut pfd, 1, 0) }, 1);
    }

    /// An object store that takes connections and never answers.
    fn silent_store() -> (std::net::TcpListener, Arc<disk_store::s3::S3>) {
        let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
        let store = object_store::aws::AmazonS3Builder::new()
            .with_bucket_name("lab")
            .with_region("us-east-1")
            .with_endpoint(format!("http://{}", listener.local_addr().unwrap()))
            .with_allow_http(true)
            .with_access_key_id("key")
            .with_secret_access_key("secret")
            .build()
            .unwrap();
        (listener, Arc::new(disk_store::s3::S3::new(store, "")))
    }

    #[test]
    fn a_fetch_that_the_store_never_answers_fails_at_its_deadline() {
        let dir = tempfile::tempdir().unwrap();
        let (_listener, s3) = silent_store();
        let ctx = DeviceCtx {
            pod_id: "pod".into(),
            state_dir: dir.path().to_path_buf(),
            chain: Arc::new(Vec::new()),
            top: None,
            logical_size: 0,
            cache: Arc::new(disk_store::cache::Cache::open(dir.path(), 1 << 30).unwrap()),
            s3: Some(s3),
            shared: Arc::default(),
            fetch_concurrency: 2,
        };
        let deadline = Duration::from_millis(300);
        let bridge = FetchBridge::spawn(&ctx, deadline);
        let answers = bridge.resp_rx.take().unwrap();
        let hash = blake3::hash(b"a chunk the store sits on");
        let begin = Instant::now();
        bridge.request(hash, 4096).unwrap();
        let answer = answers.recv_timeout(Duration::from_secs(20));
        assert_eq!(answer, Ok((hash, false)));
        assert!(begin.elapsed() >= deadline, "{:?}", begin.elapsed());
    }
}
