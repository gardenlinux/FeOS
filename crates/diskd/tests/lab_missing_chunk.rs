// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

//! Lab: a layer whose bucket lacks one of its chunks. Reads of that chunk
//! from several tags at once share one fetch; when it fails, every one of
//! them ends in EIO, and the device stops. They hung when one tag took
//! the failure and the others waited on for a fetch that was over: the
//! guest's reads with them, and the stop that waited for the device.

mod common;

use std::os::unix::fs::OpenOptionsExt;
use std::os::unix::io::AsRawFd;
use std::sync::mpsc;
use std::time::{Duration, Instant};

use disk_store::manifest::{EntryKind, LayerId};

const READERS: u64 = 8;

#[test]
#[ignore = "lab: needs root, ublk and S3 (make diskd-lab)"]
fn lab_missing_chunk_fails_every_reader() {
    if !common::ensure_lab_s3() {
        return;
    }
    let Some(s3) = disk_store::s3::S3::from_env("").expect("s3 config") else {
        println!("skipping: no S3 env (S3_BUCKET/AWS_* absent)");
        return;
    };
    let l = common::Lab::new();
    const POD: &str = "lab-missing";
    // Its own bytes: the cleanup deletes the layer's objects, which must
    // not be another test's (content-addressed).
    let img = l.root.join("target/diskd/imported/lab-missing-base.raw");
    if !img.is_file() {
        std::fs::create_dir_all(img.parent().unwrap()).unwrap();
        let o = std::process::Command::new("sh")
            .arg("-c")
            .arg(format!("head -c 16777216 /dev/urandom > {}", img.display()))
            .output()
            .unwrap();
        assert!(o.status.success());
    }
    let out = l
        .ctl_json(&["import-base", &img.display().to_string()])
        .expect("import-base");
    let l0 = out["layer_id"].as_str().unwrap().to_string();
    let l0_id = LayerId::from_hex(&l0).expect("layer id");
    let man = l.load_layer_manifest(&l0);
    let missing = *man
        .entries
        .iter()
        .find(|e| e.kind == EntryKind::Data)
        .expect("a data chunk");

    // The layer in the bucket, but for the one chunk.
    let cache = disk_store::cache::Cache::open(&l.state, 1 << 40).expect("cache open");
    let rt = tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
        .expect("rt");
    rt.block_on(async {
        for e in man.entries.iter().filter(|e| e.kind == EntryKind::Data) {
            let h = blake3::Hash::from_bytes(e.hash);
            if e.offset == missing.offset {
                s3.delete_chunk(&h).await.ok();
                continue;
            }
            let raw = std::fs::read(cache.chunk_path(&h)).expect("cached chunk");
            s3.put_chunk(&h, &raw).await.expect("put chunk");
        }
        s3.put_manifest(&l0_id, &man).await.expect("put manifest");
    });
    let cleanup = || {
        rt.block_on(async {
            for e in man.entries.iter().filter(|e| e.kind == EntryKind::Data) {
                s3.delete_chunk(&blake3::Hash::from_bytes(e.hash))
                    .await
                    .ok();
            }
            s3.delete_object(&s3.manifest_key(&l0_id)).await.ok();
        });
        for e in man.entries.iter().filter(|e| e.kind == EntryKind::Data) {
            let hex = blake3::Hash::from_bytes(e.hash).to_hex().to_string();
            let _ =
                std::fs::remove_file(l.state.join("uploaded/chunks").join(&hex[0..2]).join(&hex));
        }
        let _ = std::fs::remove_file(l.state.join("uploaded").join(&l0));
    };

    // Nothing local: every read of the chunk goes to the bucket.
    l.ctl_json(&["evict", "all", "--force"]).expect("evict");
    l.cleanup(POD);
    let _ = std::process::Command::new("sudo")
        .args(["rm", "-f"])
        .arg(l.state.join("live").join(POD).join("top.img"))
        .output();
    l.ctl_json(&["create", POD, &l0]).expect("create");
    let devp = l.state.join("live").join(POD).join("disk");

    // Several tags at once on the missing chunk: O_DIRECT, one block each,
    // so that the reads reach the device apart and share its fetch.
    let (tx, rx) = mpsc::channel();
    for k in 0..READERS {
        let tx = tx.clone();
        let devp = devp.clone();
        let off = missing.offset + k * 4096;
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
    let deadline = Instant::now() + Duration::from_secs(30);
    let mut failed = 0;
    for _ in 0..READERS {
        let left = deadline.saturating_duration_since(Instant::now());
        match rx.recv_timeout(left) {
            Ok(Err(e)) => {
                assert_eq!(
                    e.raw_os_error(),
                    Some(libc::EIO),
                    "a reader failed with {e}"
                );
                failed += 1;
            }
            Ok(Ok(n)) => panic!("a read of the missing chunk returned {n} bytes"),
            Err(_) => {
                cleanup();
                panic!(
                    "{} of {READERS} reads of the missing chunk hung",
                    READERS - failed
                );
            }
        }
    }

    // The device stops: no read of it is left waiting.
    let begin = Instant::now();
    let out = l.ctl(&["stop", POD]);
    assert!(
        out.status.success(),
        "stop: {}",
        String::from_utf8_lossy(&out.stderr)
    );
    assert!(
        begin.elapsed() < Duration::from_secs(20),
        "the stop took {:?}",
        begin.elapsed()
    );
    let _ = l.ctl(&["delete", POD]);
    cleanup();
    println!("lab_missing_chunk_fails_every_reader PASS ({failed} reads, EIO)");
}
