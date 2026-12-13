// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

//! Lab: places (ADR 0074). A diskd of its own, on two places, two
//! directories here: a disk on each, the cache spread over both by hash,
//! a restart that finds both disks again, and the disks that are lost
//! when their place leaves the places file or their top its place. What
//! only the node holds of a disk, a layer not uploaded, is on the disk's
//! place: it stays when another place goes. With S3 (S3_BUCKET and
//! AWS_*), the chunks of a place that left are fetched again, and a
//! sealed layer is pushed from its disk's place.

mod common;

use common::Lab;
use std::os::unix::fs::FileExt;
use std::path::{Path, PathBuf};

fn write_at(dev: &str, off_mb: u64, byte: u8) {
    let f = std::fs::OpenOptions::new().write(true).open(dev).unwrap();
    f.write_all_at(&vec![byte; 1 << 20], off_mb << 20).unwrap();
    f.sync_all().unwrap();
}

fn read_at(dev: &str, off_mb: u64) -> Vec<u8> {
    let f = std::fs::File::open(dev).unwrap();
    let mut b = vec![0u8; 1 << 20];
    f.read_exact_at(&mut b, off_mb << 20).unwrap();
    b
}

/// The chunks in a cache directory, by their file names (hex hashes).
fn chunks_in(cache: &Path) -> Vec<String> {
    let mut found = Vec::new();
    let Ok(prefixes) = std::fs::read_dir(cache) else {
        return found;
    };
    for prefix in prefixes.flatten() {
        if prefix.path().is_dir() {
            for chunk in std::fs::read_dir(prefix.path()).unwrap().flatten() {
                found.push(chunk.file_name().to_string_lossy().into_owned());
            }
        }
    }
    found
}

/// The data chunks of a layer, by their hashes in hex.
fn layer_chunks(lab: &Lab, layer: &str) -> Vec<String> {
    lab.load_layer_manifest(layer)
        .entries
        .iter()
        .filter(|e| e.kind == disk_store::manifest::EntryKind::Data)
        .map(|e| blake3::Hash::from_bytes(e.hash).to_hex().to_string())
        .collect()
}

/// Whether `place`'s share of the cache has the chunk `hex`.
fn on(place: &Path, hex: &str) -> bool {
    place.join("disk/cache").join(&hex[..2]).join(hex).is_file()
}

fn stop_daemon(daemon: &mut std::process::Child) {
    let _ = nix::sys::signal::kill(
        nix::unistd::Pid::from_raw(daemon.id() as i32),
        nix::sys::signal::Signal::SIGTERM,
    );
    let _ = daemon.wait();
}

/// The test's diskd, stopped with its devices at the end, pass or fail.
struct Node {
    lab: Lab,
    daemon: std::process::Child,
    pods: Vec<&'static str>,
}

impl Drop for Node {
    fn drop(&mut self) {
        for pod in &self.pods {
            self.lab.stop(pod);
        }
        stop_daemon(&mut self.daemon);
    }
}

#[test]
#[ignore = "lab: needs root and ublk (make diskd-lab)"]
fn lab_places() {
    if !Lab::is_root() || !Path::new("/dev/ublk-control").exists() {
        println!("skipping lab test (needs root and ublk)");
        return;
    }
    let l = Lab::new();
    let base = l.root.join("target/diskd/places");
    let _ = std::fs::remove_dir_all(&base);
    let (a, b) = (base.join("a"), base.join("b"));
    std::fs::create_dir_all(&a).unwrap();
    std::fs::create_dir_all(&b).unwrap();
    let state = base.join("state");
    let places_file = base.join("places");
    std::fs::write(
        &places_file,
        format!("a {}\nb {}\n", a.display(), b.display()),
    )
    .unwrap();
    let file_arg = places_file.display().to_string();
    let s3 = std::env::var("S3_BUCKET").is_ok_and(|b| !b.is_empty());
    let prefix = format!("diskd-test/places-{}/", std::process::id());
    let mut args = vec!["--places-file", file_arg.as_str()];
    if s3 {
        args.extend(["--s3-prefix", prefix.as_str()]);
    }

    let (lab, daemon) = l.spawn_daemon(&state, &args);
    let mut node = Node {
        lab,
        daemon,
        pods: vec!["lab-pl-a", "lab-pl-b"],
    };
    let stats = node.lab.ctl_json(&["stats"]).expect("stats");
    let names: Vec<&str> = stats["places"]
        .as_array()
        .unwrap()
        .iter()
        .map(|p| p["name"].as_str().unwrap())
        .collect();
    assert_eq!(names, ["a", "b"]);

    // The base's chunks land on both places, each on the one its hash
    // selects: a for an even first byte, b for an odd one. None in the
    // state directory's cache.
    let img = l.base_image();
    let l0 = node
        .lab
        .ctl_json(&["import-base", &img.display().to_string()])
        .expect("import-base")["layer_id"]
        .as_str()
        .unwrap()
        .to_string();
    let homes: [PathBuf; 2] = [a.join("disk/cache"), b.join("disk/cache")];
    for (i, home) in homes.iter().enumerate() {
        let chunks = chunks_in(home);
        assert!(!chunks.is_empty(), "no chunk on place {i}");
        for chunk in chunks {
            let first = u8::from_str_radix(&chunk[..2], 16).unwrap();
            assert_eq!(usize::from(first) % 2, i, "chunk {chunk} on place {i}");
        }
    }
    assert!(
        chunks_in(&state.join("cache")).is_empty(),
        "chunks in the state directory"
    );
    if s3 {
        let o = node.lab.ctl(&["push", &l0]);
        assert!(o.status.success(), "push: {o:?}");
    }

    // A disk on each place: its top in the place's live directory.
    let mut links = Vec::new();
    for (pod, place, dir, byte) in [("lab-pl-a", "a", &a, 0xa1), ("lab-pl-b", "b", &b, 0xb2)] {
        let dev = node
            .lab
            .ctl_json(&["create", pod, &l0, "--place", place])
            .expect("create");
        let link = dev["link_path"].as_str().unwrap().to_string();
        assert_eq!(
            link,
            dir.join("disk/live")
                .join(pod)
                .join("disk")
                .display()
                .to_string()
        );
        assert_eq!(dev["place"], place);
        assert!(dir.join("disk/live").join(pod).join("top.img").is_file());
        write_at(&link, 8, byte);
        // The same on both: chunks that both disks' layers will share.
        write_at(&link, 16, 0xcc);
        links.push((pod, link, byte));
    }
    // A base that is not uploaded is only the node's: on the place of
    // every disk on it.
    let base_chunks = layer_chunks(&node.lab, &l0);
    if !s3 {
        for hex in &base_chunks {
            assert!(
                on(&a, hex) && on(&b, hex),
                "base chunk {hex} on both places"
            );
        }
    }
    // No place, no disk.
    assert!(node
        .lab
        .ctl_json(&["create", "lab-pl-c", &l0, "--place", "c"])
        .is_err());

    // diskd ends with its devices running: the next finds both, on their
    // places, with what was written.
    let _ = node.daemon.kill();
    let _ = node.daemon.wait();
    let (lab, daemon) = l.start_daemon(&state, &args);
    node.lab = lab;
    node.daemon = daemon;
    let stats = node.lab.ctl_json(&["stats"]).expect("stats");
    assert_eq!(stats["devices"].as_array().unwrap().len(), 2, "{stats}");
    for (pod, link, byte) in &links {
        assert!(
            read_at(link, 8).iter().all(|x| x == byte),
            "{pod} lost its write"
        );
    }

    // A seal of a disk on a place reads its top there, and its layer,
    // which no head names yet, is on its place, the chunk both disks
    // wrote on both.
    let mut sealed = Vec::new();
    for (pod, dir) in [("lab-pl-a", &a), ("lab-pl-b", &b)] {
        node.lab.stop(pod);
        let layer = node.lab.ctl_json(&["seal", pod]).expect("seal")["layer_id"]
            .as_str()
            .unwrap()
            .to_string();
        let chunks = layer_chunks(&node.lab, &layer);
        assert!(!chunks.is_empty());
        for hex in &chunks {
            assert!(on(dir, hex), "{pod}'s chunk {hex} on its place");
        }
        sealed.push((layer, chunks));
        node.lab.ctl_json(&["open", pod]).expect("open");
    }
    let shared: Vec<&String> = sealed[0]
        .1
        .iter()
        .filter(|hex| sealed[1].1.contains(hex))
        .collect();
    assert!(!shared.is_empty(), "the layers share a chunk");
    assert!(shared.iter().all(|hex| on(&a, hex) && on(&b, hex)));
    // A memory file on a place: its layer's chunks go there, while the
    // call holds them, and stay there after.
    let memory = a.join("vms/lab-pl-a/memory");
    std::fs::create_dir_all(memory.parent().unwrap()).unwrap();
    let bytes: Vec<u8> = (0..4u32 << 20).map(|i| (i >> 18) as u8 + 1).collect();
    std::fs::write(&memory, &bytes).unwrap();
    let mem = node
        .lab
        .ctl_json(&["seal-file", &memory.display().to_string()])
        .expect("seal-file")["layer_id"]
        .as_str()
        .unwrap()
        .to_string();
    let mem_chunks = layer_chunks(&node.lab, &mem);
    assert_eq!(mem_chunks.len(), 16);
    assert!(mem_chunks.iter().all(|hex| on(&a, hex)), "memory on a");

    // Place b leaves the places file: its disk is lost, reported, and
    // never made anew; a's is there. Its files are kept.
    node.lab.stop("lab-pl-a");
    node.lab.stop("lab-pl-b");
    stop_daemon(&mut node.daemon);
    std::fs::write(&places_file, format!("a {}\n", a.display())).unwrap();
    let (lab, daemon) = l.start_daemon(&state, &args);
    node.lab = lab;
    node.daemon = daemon;
    let stats = node.lab.ctl_json(&["stats"]).expect("stats");
    let lost = stats["lost_disks"].as_array().unwrap();
    assert_eq!(lost.len(), 1, "{stats}");
    assert_eq!(lost[0]["pod_id"], "lab-pl-b");
    assert_eq!(lost[0]["place"], "b");
    let out = node.lab.ctl(&["open", "lab-pl-b"]);
    assert!(!out.status.success());
    let err = String::from_utf8_lossy(&out.stderr);
    assert!(
        err.contains("data loss") || err.contains("DataLoss"),
        "{err}"
    );
    node.lab.ctl_json(&["open", "lab-pl-a"]).expect("open a");
    assert!(read_at(&links[0].1, 8).iter().all(|x| *x == 0xa1));
    assert!(read_at(&links[0].1, 16).iter().all(|x| *x == 0xcc));
    // a's sealed layer, and what of the base was not uploaded, did not go
    // with b.
    assert!(sealed[0].1.iter().all(|hex| on(&a, hex)));
    assert!(
        b.join("disk/live/lab-pl-b/top.img").is_file(),
        "b's top kept"
    );
    // a holds the cache now: b's chunks are not looked for.
    let stats = node.lab.ctl_json(&["stats"]).expect("stats");
    assert_eq!(stats["places"].as_array().unwrap().len(), 1);
    // The base's first 8 MiB, which a's disk never wrote: on a when the
    // base is only the node's; else what was on b comes from the object
    // store, onto a.
    let before = chunks_in(&homes[0]).len();
    let base_image = std::fs::read(&img).unwrap();
    for mb in 0..8u64 {
        let at = (mb as usize) << 20;
        assert!(
            read_at(&links[0].1, mb) == base_image[at..at + (1 << 20)],
            "MiB {mb} of the base"
        );
    }
    if s3 {
        let stats = node.lab.ctl_json(&["stats", "lab-pl-a"]).expect("stats");
        let fetches = stats["devices"][0]["s3_fetches"].as_u64().unwrap_or(0);
        assert!(fetches > 0, "b's chunks fetched again: {stats}");
        assert!(chunks_in(&homes[0]).len() > before, "onto a");
        // a's layer is pushed from a, b gone.
        let o = node.lab.ctl(&["push", &sealed[0].0]);
        assert!(o.status.success(), "push of a's layer: {o:?}");
    }

    // b comes back: its disk with it.
    node.lab.stop("lab-pl-a");
    stop_daemon(&mut node.daemon);
    std::fs::write(
        &places_file,
        format!("a {}\nb {}\n", a.display(), b.display()),
    )
    .unwrap();
    // And a's top leaves its place: a's disk is lost.
    let top_a = a.join("disk/live/lab-pl-a/top.img");
    std::fs::rename(&top_a, base.join("top-a.img")).unwrap();
    let (lab, daemon) = l.start_daemon(&state, &args);
    node.lab = lab;
    node.daemon = daemon;
    let stats = node.lab.ctl_json(&["stats"]).expect("stats");
    let lost = stats["lost_disks"].as_array().unwrap();
    assert_eq!(lost.len(), 1, "{stats}");
    assert_eq!(lost[0]["pod_id"], "lab-pl-a");
    assert!(node.lab.ctl_json(&["open", "lab-pl-a"]).is_err());
    assert!(!top_a.exists(), "a lost top is not made anew");
    node.lab.ctl_json(&["open", "lab-pl-b"]).expect("open b");
    assert!(read_at(&links[1].1, 8).iter().all(|x| *x == 0xb2));

    // RemoveDevice forgets a lost disk.
    node.lab.stop("lab-pl-b");
    for pod in ["lab-pl-a", "lab-pl-b"] {
        let out = node.lab.ctl(&["delete", pod]);
        assert!(
            out.status.success(),
            "{}",
            String::from_utf8_lossy(&out.stderr)
        );
    }
    let stats = node.lab.ctl_json(&["stats"]).expect("stats");
    assert!(stats["lost_disks"].as_array().unwrap().is_empty());
    drop(node);
    let _ = std::fs::remove_dir_all(&base);
    println!("lab_places PASS");
}
