// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

//! Lab: a device whose reads wait for fetches that the object store never
//! answers. Its stop ends them, in EIO, and is done within seconds. The
//! driver's stop waits until diskd answered every request it took: a stop
//! of a device that held a read for good wedged diskd, and with it the
//! end of the microVM that waited for the same read and that of the
//! node's feos-node pod.

mod common;

use std::net::TcpListener;
use std::os::unix::fs::OpenOptionsExt;
use std::os::unix::io::AsRawFd;
use std::path::Path;
use std::sync::mpsc;
use std::time::{Duration, Instant};

use disk_store::manifest::EntryKind;

const READERS: u64 = 4;
const POD: &str = "lab-stop-held";

/// The test's own daemon: its disk goes, and it ends, when the test does,
/// passed or not.
struct Daemon {
    lab: common::Lab,
    process: std::process::Child,
}

impl Drop for Daemon {
    fn drop(&mut self) {
        let _ = self.lab.ctl(&["stop", POD]);
        let _ = self.lab.ctl(&["delete", POD]);
        let _ = nix::sys::signal::kill(
            nix::unistd::Pid::from_raw(self.process.id() as i32),
            nix::sys::signal::Signal::SIGTERM,
        );
        let _ = self.process.wait();
    }
}

#[test]
#[ignore = "lab: needs root and ublk (make diskd-lab)"]
fn lab_a_stop_ends_the_reads_that_wait_for_a_fetch() {
    if !nix::unistd::Uid::effective().is_root() || !Path::new("/dev/ublk-control").exists() {
        println!("skipping lab test (needs root and ublk)");
        return;
    }
    let base = common::Lab::new();
    // An object store that takes connections and never answers: a fetch
    // waits for it until the client gives up, minutes later.
    let silent = TcpListener::bind("127.0.0.1:0").expect("bind");
    let state = base.root.join("target/diskd/lab-stop-held");
    let _ = std::fs::remove_dir_all(&state);
    std::fs::create_dir_all(&state).expect("state dir");
    let release = base.diskd.join("target/release/diskd");
    let bin = if release.exists() {
        release
    } else {
        base.diskd.join("target/debug/diskd")
    };
    let log = std::fs::File::create(state.join("diskd.log")).expect("log");
    let daemon = std::process::Command::new(bin)
        .arg("--state-dir")
        .arg(&state)
        .env("S3_BUCKET", "lab")
        .env("AWS_ACCESS_KEY_ID", "key")
        .env("AWS_SECRET_ACCESS_KEY", "secret")
        .env("AWS_REGION", "us-east-1")
        .env(
            "AWS_ENDPOINT_URL",
            format!("https://{}", silent.local_addr().expect("addr")),
        )
        .env("RUST_LOG", "info")
        .stdout(log.try_clone().expect("log"))
        .stderr(log)
        .spawn()
        .expect("spawn diskd");
    let l = Daemon {
        lab: common::Lab {
            root: base.root.clone(),
            diskd: base.diskd.clone(),
            socket: state.join("diskd.sock"),
            state: state.clone(),
            ctl: base.ctl.clone(),
        },
        process: daemon,
    };
    let up = Instant::now() + Duration::from_secs(30);
    while !l.lab.ctl(&["stats"]).status.success() {
        assert!(Instant::now() < up, "diskd did not come up");
        std::thread::sleep(Duration::from_millis(100));
    }
    let l = &l.lab;

    // Chunks of their own bytes each.
    let img = state.join("base.raw");
    let mut x = 0x9e37_79b9_7f4a_7c15u64;
    let bytes: Vec<u8> = (0..4 << 20)
        .map(|_| {
            x ^= x << 13;
            x ^= x >> 7;
            x ^= x << 17;
            x as u8
        })
        .collect();
    std::fs::write(&img, bytes).expect("image");
    let out = l
        .ctl_json(&["import-base", &img.display().to_string()])
        .expect("import-base");
    let l0 = out["layer_id"].as_str().expect("layer id").to_string();
    let man = l.load_layer_manifest(&l0);
    // The device comes up on the cache (its start reads the partition
    // table); then the chunks the reads below want are not local.
    l.ctl_json(&["create", POD, &l0]).expect("create");
    let devp = state.join("live").join(POD).join("disk");
    let cache = disk_store::cache::Cache::open(&state, 1 << 40).expect("cache open");
    let wanted: Vec<_> = man
        .entries
        .iter()
        .filter(|e| e.kind == EntryKind::Data)
        .skip(8)
        .step_by(4)
        .take(READERS as usize)
        .collect();
    assert_eq!(wanted.len(), READERS as usize, "the image has data chunks");
    for e in &wanted {
        std::fs::remove_file(cache.chunk_path(&blake3::Hash::from_bytes(e.hash)))
            .expect("a cached chunk");
    }

    // Reads of those chunks, each a fetch of its own.
    let (tx, rx) = mpsc::channel();
    for off in wanted.iter().map(|e| e.offset) {
        let tx = tx.clone();
        let devp = devp.clone();
        std::thread::spawn(move || {
            let f = std::fs::OpenOptions::new()
                .read(true)
                .custom_flags(libc::O_DIRECT)
                .open(&devp)
                .expect("open the device");
            let layout = std::alloc::Layout::from_size_align(4096, 4096).unwrap();
            // SAFETY: a 4 KiB buffer, aligned for O_DIRECT, freed below.
            let buf = unsafe { std::alloc::alloc(layout) };
            // SAFETY: buf holds 4096 bytes.
            let n = unsafe { libc::pread(f.as_raw_fd(), buf.cast(), 4096, off as libc::off_t) };
            let err = std::io::Error::last_os_error();
            // SAFETY: allocated above with this layout.
            unsafe { std::alloc::dealloc(buf, layout) };
            let _ = tx.send(if n < 0 { Err(err) } else { Ok(n) });
        });
    }
    drop(tx);

    // The reads wait: the store does not answer.
    std::thread::sleep(Duration::from_secs(3));
    assert!(
        rx.try_recv().is_err(),
        "a read ended before the stop; the store answered?"
    );

    // The stop ends them, and is done within seconds.
    let begin = Instant::now();
    let out = l.ctl(&["stop", POD]);
    let took = begin.elapsed();
    let stopped = out.status.success();
    let mut failed = 0;
    let deadline = Instant::now() + Duration::from_secs(20);
    for _ in 0..READERS {
        let left = deadline.saturating_duration_since(Instant::now());
        match rx.recv_timeout(left) {
            Ok(Err(e)) if e.raw_os_error() == Some(libc::EIO) => failed += 1,
            Ok(other) => panic!("a read that waited for the store ended in {other:?}"),
            Err(_) => break,
        }
    }
    assert!(stopped, "stop: {}", String::from_utf8_lossy(&out.stderr));
    assert!(took < Duration::from_secs(20), "the stop took {took:?}");
    assert_eq!(failed, READERS, "reads left waiting after the stop");
    println!("lab_a_stop_ends_the_reads_that_wait_for_a_fetch PASS (stop in {took:?}, {failed} reads EIO)");
}
