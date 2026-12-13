// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

//! Seal (ADR 0011): turn a mutable sparse
//! `top.img` into an immutable layer.
//!
//! Change-set *rediscovery*: walk allocated extents of the top via
//! SEEK_DATA/SEEK_HOLE (O(allocated bytes), not O(logical size)), compose
//! each touched chunk from top extents + the parent chain for its holes,
//! hash it, and compare with the parent's chunk at the same offset:
//!
//!   composed == parent (data, same hash)  → absent entry (inherit)
//!   composed all-zero, parent zero/absent → absent entry (inherit)
//!   composed all-zero, parent has data    → explicit `zero` entry
//!   otherwise                             → `data` entry, chunk admitted
//!
//! Flatten-on-seal (ADR 0011): a pod's chain has the fixed shape `L0, L1?, S, top` — exactly one private layer `S`
//! above the shared prefix. Sealing with `merge_with = Some(S)` emits the
//! top's changed chunks ∪ every `S` entry the top did not override, with
//! the parent pointer at the last *shared* layer: a manifest-only merge
//! (unchanged chunks are referenced by hash, no byte is re-read), and the
//! chain never grows. Classification of top-touched chunks resolves
//! against the shared prefix; hole composition still reads through `S`.
//! With an untouched top the merge reproduces `S`'s entry table under the
//! same parent — the same layer id (idempotent reseal).
//!
//! `seal_file` seals a plain file as a FLAT layer (memory dumps, ADR
//! 0011): every non-zero chunk a data entry, every zero chunk an explicit `zero` entry, no parent.
//!
//! Commit rule (ADR 0011): chunks staged + renamed first, fsync,
//! then the manifest via atomic rename. A crash leaves only garbage
//! chunks (GC candidates) or a complete layer — never a dangling
//! manifest. The caller deletes the top only *after* this returns (and,
//! if requested, after upload).
//!
//! A seal whose caller went away ([`seal_top_held`]'s `cancelled`) stops
//! between two chunks, or at the latest before its manifest is
//! committed, and commits nothing: the chunks it admitted are cache
//! entries that no manifest names. Once the manifest is committed, the
//! layer is sealed, and a cancel is not looked at any more.

use std::collections::HashSet;
use std::fs;
use std::io;
use std::os::unix::fs::FileExt;
use std::path::{Path, PathBuf};
use std::time::Instant;

use tracing::{debug, instrument};

use crate::cache::{fsync_dir, staging_tmp, Cache, Hold};
use crate::chunk::{self, Hash};
use crate::error::{Error, Result};
use crate::manifest::{Entry, LayerId, Manifest};

#[derive(Debug, Clone, Default)]
pub struct SealStats {
    /// Chunks covered by at least one top extent.
    pub chunks_touched: u64,
    /// Data entries written (content differs from parent at that offset).
    pub chunks_new: u64,
    /// Of chunks_new: hash already present in the cache (pool dedup hit,
    /// no bytes written).
    pub chunks_pool_hit: u64,
    /// Explicit `zero` entries (composed all-zero over parent data).
    pub chunks_zeroed: u64,
    /// Absent entries: content identical to the resolved parent.
    pub chunks_inherited: u64,
    /// Entries copied verbatim from the merged private layer
    /// (flatten-on-seal; top did not override these chunks).
    pub chunks_merged: u64,
    pub bytes_new: u64,
    pub bytes_dedup_pool: u64,
    pub seal_seconds: f64,
}

#[derive(Debug)]
pub struct SealOutcome {
    pub layer_id: LayerId,
    pub manifest: Manifest,
    pub stats: SealStats,
    /// Local manifest path (pinned copy, `layers/<id>.manifest`).
    pub manifest_path: PathBuf,
}

/// Failure-injection hook points for the crash-consistency tests. Fired
/// between commit steps; a hook returning Err aborts the seal as if the
/// process died at that boundary.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum SealStep {
    /// All new chunks admitted (staged + renamed + fsynced), cache dir fsynced.
    ChunksCommitted,
    /// Manifest written to staging (fsynced), not yet renamed.
    ManifestStaged,
}

pub type SealHook<'a> = dyn FnMut(SealStep) -> Result<()> + 'a;

/// Walk the allocated extents of `f`. Returns byte ranges [start, end),
/// clamped to `len`.
pub fn data_extents(f: &fs::File, len: u64) -> io::Result<Vec<(u64, u64)>> {
    let mut out = Vec::new();
    data_extents_in(f, 0, len, &mut out)?;
    Ok(out)
}

/// Walk the allocated extents of `f` within [start, end) only, into `out`
/// (cleared first): byte ranges [start, end), clamped to the range. Its
/// cost is that of the extents in the range, not of the whole file: a
/// read asks for its own range.
pub fn data_extents_in(
    f: &fs::File,
    start: u64,
    end: u64,
    out: &mut Vec<(u64, u64)>,
) -> io::Result<()> {
    let fd = std::os::unix::io::AsRawFd::as_raw_fd(f);
    out.clear();
    let mut pos = start;
    while pos < end {
        // SAFETY: lseek on an fd `f` holds open; it moves only the file
        // position, which no caller reads from.
        let data = unsafe { libc::lseek(fd, pos as libc::off_t, libc::SEEK_DATA) };
        if data < 0 {
            let e = io::Error::last_os_error();
            if e.raw_os_error() == Some(libc::ENXIO) {
                break;
            }
            return Err(e);
        }
        let data = data as u64;
        if data >= end {
            break;
        }
        // SAFETY: as above.
        let hole = unsafe { libc::lseek(fd, data as libc::off_t, libc::SEEK_HOLE) };
        if hole < 0 {
            return Err(io::Error::last_os_error());
        }
        let stop = (hole as u64).min(end);
        out.push((data, stop));
        pos = stop;
    }
    Ok(())
}

/// Resolve which parent chunk (if any) provides bytes for chunk `offset`.
/// `chain` ordered L0 … direct parent.
fn resolve_parent<'a>(chain: &'a [&'a Manifest], offset: u64) -> Option<&'a Entry> {
    chain.iter().rev().find_map(|m| m.entry_at(offset))
}

/// Read the data chunk `parent` refers to (zeros for `zero`/absent).
fn read_parent_chunk(parent: Option<&Entry>, cache: &Cache, raw_len: usize) -> Result<Vec<u8>> {
    match parent {
        Some(Entry {
            kind: crate::manifest::EntryKind::Data,
            hash,
            ..
        }) => {
            let h = Hash::from_bytes(*hash);
            let p = cache.chunk_path(&h);
            // A parent chunk the budget evicted is not an error while the
            // object store still has it: the seal has to read through the
            // chain, and "reconstructible" is the cache's whole contract.
            let pf = match fs::File::open(&p) {
                Ok(f) => f,
                // Where it is now: in another place's directory, or
                // fetched into its home (ADR 0074).
                Err(e) if e.kind() == io::ErrorKind::NotFound => {
                    cache.ensure_local(&h, raw_len as u32)?;
                    cache.open_chunk(&h).map_err(Error::Io)?
                }
                Err(e) => return Err(Error::Io(e)),
            };
            cache.touch(&h);
            read_exact_at(&pf, 0, raw_len)
        }
        _ => Ok(vec![0u8; raw_len]),
    }
}

/// Overlay `extents` clamped to [off, off+raw_len) onto `base`.
fn overlay_extents(
    f: &fs::File,
    extents: &[(u64, u64)],
    off: u64,
    raw_len: usize,
    mut base: Vec<u8>,
) -> Result<Vec<u8>> {
    if base.len() < raw_len {
        base.resize(raw_len, 0);
    }
    base.truncate(raw_len);
    for &(s, e) in extents {
        let s = s.max(off);
        let e = e.min(off + raw_len as u64);
        if s >= e {
            continue;
        }
        let rel = (s - off) as usize;
        let want = (e - s) as usize;
        read_exact_into(f, s, &mut base[rel..rel + want])?;
    }
    Ok(base)
}

/// New-chunk batching: chunks batch here and flush in ~64 MiB waves
/// (batched syncfs — per-chunk fsync dominates seal time otherwise).
#[cfg(not(test))]
const FLUSH_AT: u64 = 64 << 20;
/// Four chunks of 64 KiB in this crate's tests: a seal admits in waves.
#[cfg(test)]
const FLUSH_AT: u64 = 256 << 10;

/// Whether a seal goes on: not once its caller went away.
type Cancelled<'a> = Option<&'a dyn Fn() -> bool>;

/// Fails a seal whose caller went away ([`seal_top_held`]).
fn go_on(cancelled: Cancelled<'_>) -> Result<()> {
    match cancelled {
        Some(cancelled) if cancelled() => Err(Error::SealCancelled),
        _ => Ok(()),
    }
}

struct Pending<'a> {
    chunks: Vec<(Hash, Vec<u8>)>,
    bytes: u64,
    /// Holds what it admits, see [`seal_top`].
    hold: Option<&'a Hold>,
    /// A seal that is cancelled admits no further wave.
    cancelled: Cancelled<'a>,
}

impl<'a> Pending<'a> {
    fn new(hold: Option<&'a Hold>, cancelled: Cancelled<'a>) -> Self {
        Pending {
            chunks: Vec::new(),
            bytes: 0,
            hold,
            cancelled,
        }
    }
    fn push(&mut self, cache: &Cache, h: Hash, buf: Vec<u8>) -> Result<()> {
        self.bytes += buf.len() as u64;
        self.chunks.push((h, buf));
        if self.bytes >= FLUSH_AT {
            self.flush(cache)?;
        }
        Ok(())
    }
    fn flush(&mut self, cache: &Cache) -> Result<()> {
        if !self.chunks.is_empty() {
            go_on(self.cancelled)?;
            cache.admit_batch(&self.chunks, self.hold)?;
            self.chunks.clear();
            self.bytes = 0;
        }
        Ok(())
    }
}

/// Commit `manifest` (chunks MUST be admitted already): staging → fsync →
/// rename → dir fsync (commit point). Returns the pinned path.
fn commit_manifest(
    state_dir: &Path,
    manifest: &Manifest,
    hook: &mut Option<&mut SealHook<'_>>,
) -> Result<PathBuf> {
    let layers_dir = state_dir.join("layers");
    fs::create_dir_all(&layers_dir)?;
    let layer_id = manifest.layer_id();
    let dst = layers_dir.join(format!("{layer_id}.manifest"));
    let tmp = staging_tmp(&state_dir.join("staging"), &format!("{layer_id}.manifest"));
    fs::create_dir_all(state_dir.join("staging"))?;
    fs::write(&tmp, manifest.encode())?;
    fs::File::open(&tmp)?.sync_all()?;
    if let Some(h) = hook {
        h(SealStep::ManifestStaged)?;
    }
    if !dst.is_file() {
        fs::rename(&tmp, &dst)?;
    } else {
        // Content-addressed: identical layer already committed.
        fs::remove_file(&tmp)?;
    }
    fsync_dir(&layers_dir)?;
    Ok(dst)
}

/// Seal `top` against `chain`, optionally flattening the last chain
/// element (`merge_with`). `logical_size` is the guest-visible disk
/// size. `hook` is for tests (pass `None`).
///
/// Caller contract with `merge_with = Some(s)`: `chain.last()` IS `s`
/// (the pod's private layer) and shares `chunk_size`/`logical_size`;
/// the result's parent becomes the last *shared* layer
/// (`chain[..len-1]`).
#[allow(clippy::too_many_arguments)]
#[instrument(skip(top, chain, merge_with, cache, hook), fields(chunk_size))]
pub fn seal_top(
    top: &Path,
    chain: &[&Manifest],
    merge_with: Option<&Manifest>,
    cache: &Cache,
    state_dir: &Path,
    logical_size: u64,
    chunk_size: u32,
    hook: Option<&mut SealHook<'_>>,
) -> Result<SealOutcome> {
    seal_top_inner(
        top,
        chain,
        merge_with,
        cache,
        None,
        None,
        state_dir,
        logical_size,
        chunk_size,
        hook,
    )
}

/// [`seal_top`] that holds every chunk of the top the layer has data of,
/// new or in the cache already, from its admission on ([`Cache::hold`]):
/// the seal of a pod's own layer, which may stay the only copy of the
/// pod's disk. The chunks merged from `merge_with` are that layer's and
/// keep what they had.
///
/// `cancelled` says whether the seal's caller went away. It is asked
/// before each chunk, before each wave of admissions and once more before
/// the manifest is committed: once it says so, the seal fails with
/// [`Error::SealCancelled`] and has committed nothing; the chunks it
/// admitted are held until `hold` drops, and then are cache entries that
/// no manifest names. After the manifest is committed it is not asked:
/// the layer is sealed.
#[allow(clippy::too_many_arguments)]
#[instrument(
    skip(top, chain, merge_with, cache, hold, cancelled),
    fields(chunk_size)
)]
pub fn seal_top_held(
    top: &Path,
    chain: &[&Manifest],
    merge_with: Option<&Manifest>,
    cache: &Cache,
    hold: &Hold,
    state_dir: &Path,
    logical_size: u64,
    chunk_size: u32,
    cancelled: &dyn Fn() -> bool,
) -> Result<SealOutcome> {
    seal_top_inner(
        top,
        chain,
        merge_with,
        cache,
        Some(hold),
        Some(cancelled),
        state_dir,
        logical_size,
        chunk_size,
        None,
    )
}

#[allow(clippy::too_many_arguments)]
fn seal_top_inner(
    top: &Path,
    chain: &[&Manifest],
    merge_with: Option<&Manifest>,
    cache: &Cache,
    hold: Option<&Hold>,
    cancelled: Cancelled<'_>,
    state_dir: &Path,
    logical_size: u64,
    chunk_size: u32,
    mut hook: Option<&mut SealHook<'_>>,
) -> Result<SealOutcome> {
    let start = Instant::now();

    // Flatten setup: split the chain into the shared prefix (classification
    // parent + result parent) and the merged private layer (composition
    // still reads through it).
    let shared: &[&Manifest] = match merge_with {
        Some(s) => {
            let Some(last) = chain.last() else {
                return Err(Error::CorruptManifest(
                    "merge_with set but chain is empty".into(),
                ));
            };
            if last.layer_id() != s.layer_id() {
                return Err(Error::CorruptManifest(
                    "merge_with layer is not the chain head".into(),
                ));
            }
            if s.chunk_size != chunk_size || s.logical_size != logical_size {
                return Err(Error::CorruptManifest(
                    "merge_with chunk/logical size mismatch".into(),
                ));
            }
            &chain[..chain.len() - 1]
        }
        None => chain,
    };

    let f = fs::File::open(top)?;
    let meta = f.metadata()?;
    let top_len = meta.len().min(logical_size);
    let cs = chunk_size as u64;
    let n_chunks = chunk::chunk_count(logical_size, chunk_size);

    let extents = data_extents(&f, top_len)?;
    debug!(extents = extents.len(), top_len, "extent walk done");

    // Chunk indices covered by ≥ 1 extent.
    let mut touched: Vec<u64> = Vec::new();
    for &(s, e) in &extents {
        let first = s / cs;
        let last = (e - 1) / cs;
        for ci in first..=last.min(n_chunks - 1) {
            touched.push(ci);
        }
    }
    touched.sort_unstable();
    touched.dedup();

    let mut stats = SealStats {
        chunks_touched: touched.len() as u64,
        ..Default::default()
    };
    let parent_id = shared.last().map(|m| m.layer_id());
    let mut manifest = Manifest::new(chunk_size, logical_size, parent_id);

    let mut pending = Pending::new(hold, cancelled);

    for &ci in &touched {
        go_on(cancelled)?;
        let off = ci * cs;
        let raw_len = chunk::chunk_len_at(off, logical_size, chunk_size) as usize;
        // Composition parent: the content directly below the top (full
        // chain incl. the merged layer).
        let compose_parent = resolve_parent(chain, off);
        // Classification parent: what the RESULT's readers will resolve
        // below it (shared prefix only, post-flatten).
        let class_parent = resolve_parent(shared, off);

        // Does a single extent fully cover this chunk?
        let full = extents
            .iter()
            .any(|&(s, e)| s <= off && e >= off + raw_len as u64);
        let mut buf: Vec<u8> = if full {
            read_exact_at(&f, off, raw_len)?
        } else {
            // Base = resolved parent content (or zeros), overlay top extents.
            let base = read_parent_chunk(compose_parent, cache, raw_len)?;
            overlay_extents(&f, &extents, off, raw_len, base)?
        };

        let zero = chunk::is_all_zero(&buf);
        match (zero, class_parent) {
            (
                true,
                Some(Entry {
                    kind: crate::manifest::EntryKind::Data,
                    ..
                }),
            ) => {
                // Explicit zeros over parent data → `zero` entry.
                manifest.entries.push(Entry::zero(off, raw_len as u32));
                stats.chunks_zeroed += 1;
            }
            (true, _) => {
                // All-zero over zero/absent parent → inherit (absent).
                stats.chunks_inherited += 1;
            }
            (
                false,
                Some(Entry {
                    kind: crate::manifest::EntryKind::Data,
                    hash,
                    ..
                }),
            ) if *hash == *chunk::hash(&buf).as_bytes() => {
                // Identical content → inherit (dedup against the chain).
                stats.chunks_inherited += 1;
            }
            (false, _) => {
                let h = chunk::hash(&buf);
                // comp_len: zstd the chunk now (level 3, the wire format)
                // so the manifest records the compressed length; the raw
                // bytes stay authoritative in the cache.
                let comp = chunk::compress(&buf)?;
                let comp_len = comp.len() as u32;
                let blen = buf.len() as u32;
                if cache.contains(&h) {
                    stats.chunks_pool_hit += 1;
                    stats.bytes_dedup_pool += blen as u64;
                    if hold.is_some() {
                        // Held as a new chunk is: the layer needs it as
                        // much (written again if it is evicted meanwhile).
                        pending.push(cache, h, std::mem::take(&mut buf))?;
                    }
                } else {
                    stats.bytes_new += blen as u64;
                    pending.push(cache, h, std::mem::take(&mut buf))?;
                }
                manifest
                    .entries
                    .push(Entry::data(off, *h.as_bytes(), blen, comp_len));
                stats.chunks_new += 1;
            }
        }
        buf.clear();
    }

    // Flatten: copy every merged-layer entry the top did not override.
    if let Some(s) = merge_with {
        let touched_offsets: HashSet<u64> = touched.iter().map(|ci| ci * cs).collect();
        for e in &s.entries {
            if !touched_offsets.contains(&e.offset) {
                manifest.entries.push(*e);
                stats.chunks_merged += 1;
            }
        }
        manifest.entries.sort_by_key(|e| e.offset);
    }

    pending.flush(cache)?;
    if let Some(h) = &mut hook {
        h(SealStep::ChunksCommitted)?;
    }
    cache.fsync_dirs()?;

    // The last point a seal whose caller went away stops at: past it, the
    // manifest is committed, and the layer sealed.
    go_on(cancelled)?;
    let manifest_path = commit_manifest(state_dir, &manifest, &mut hook)?;

    stats.seal_seconds = start.elapsed().as_secs_f64();
    let layer_id = manifest.layer_id();
    Ok(SealOutcome {
        layer_id,
        manifest,
        stats,
        manifest_path,
    })
}

/// Seal a plain file as a FLAT layer (no parent): the memory-dump route
/// of ADR 0011. Domain is the whole file; every non-zero chunk a data
/// entry, every zero chunk an explicit `zero` entry. Idempotent like
/// `seal_top` (same content → same layer id).
///
/// Every chunk the layer has, new or in the cache already, is held from
/// its admission on, as [`seal_top_held`] holds them: a memory layer is
/// in no device's chain, so nothing else keeps its chunks until its
/// manifest is committed, nor until it is pushed. The caller keeps `hold`
/// until it has pushed the layer, or until its call ends.
#[instrument(skip(path, cache, hold, hook), fields(chunk_size))]
pub fn seal_file(
    path: &Path,
    cache: &Cache,
    hold: &Hold,
    state_dir: &Path,
    chunk_size: u32,
    mut hook: Option<&mut SealHook<'_>>,
) -> Result<SealOutcome> {
    let start = Instant::now();
    let f = fs::File::open(path)?;
    let logical_size = f.metadata()?.len();
    let cs = chunk_size as u64;
    let n_chunks = chunk::chunk_count(logical_size, chunk_size);

    let extents = data_extents(&f, logical_size)?;
    let mut stats = SealStats {
        chunks_touched: extents
            .iter()
            .map(|&(s, e)| (e / cs).min(n_chunks) - (s / cs))
            .sum::<u64>(),
        ..Default::default()
    };
    let mut manifest = Manifest::new(chunk_size, logical_size, None);
    let mut pending = Pending::new(Some(hold), None);

    for ci in 0..n_chunks {
        let off = ci * cs;
        let raw_len = chunk::chunk_len_at(off, logical_size, chunk_size) as usize;
        let mut buf = overlay_extents(&f, &extents, off, raw_len, Vec::new())?;
        if chunk::is_all_zero(&buf) {
            manifest.entries.push(Entry::zero(off, raw_len as u32));
            stats.chunks_zeroed += 1;
        } else {
            let h = chunk::hash(&buf);
            let comp = chunk::compress(&buf)?;
            let comp_len = comp.len() as u32;
            let blen = buf.len() as u32;
            if cache.contains(&h) {
                stats.chunks_pool_hit += 1;
                stats.bytes_dedup_pool += blen as u64;
            } else {
                stats.bytes_new += blen as u64;
            }
            // A chunk in the cache already is held as a new one is, and
            // written again if it was evicted meanwhile: the push needs it
            // as much, and the object store may lack it.
            pending.push(cache, h, std::mem::take(&mut buf))?;
            manifest
                .entries
                .push(Entry::data(off, *h.as_bytes(), blen, comp_len));
            stats.chunks_new += 1;
        }
    }

    pending.flush(cache)?;
    if let Some(h) = &mut hook {
        h(SealStep::ChunksCommitted)?;
    }
    cache.fsync_dirs()?;

    let manifest_path = commit_manifest(state_dir, &manifest, &mut hook)?;

    stats.seal_seconds = start.elapsed().as_secs_f64();
    let layer_id = manifest.layer_id();
    Ok(SealOutcome {
        layer_id,
        manifest,
        stats,
        manifest_path,
    })
}

fn read_exact_at(f: &fs::File, off: u64, len: usize) -> Result<Vec<u8>> {
    let mut buf = vec![0u8; len];
    read_exact_into(f, off, &mut buf)?;
    Ok(buf)
}

fn read_exact_into(f: &fs::File, off: u64, buf: &mut [u8]) -> Result<()> {
    let mut filled = 0usize;
    while filled < buf.len() {
        let n = f.read_at(&mut buf[filled..], off + filled as u64)?;
        if n == 0 {
            return Err(Error::Io(io::Error::new(
                io::ErrorKind::UnexpectedEof,
                "short read",
            )));
        }
        filled += n;
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    const CHUNK: u32 = 64 * 1024;
    const SIZE: u64 = 16 * CHUNK as u64;

    #[test]
    fn a_range_walks_the_extents_within_it() {
        let dir = tempfile::tempdir().unwrap();
        let p = dir.path().join("top.img");
        let f = fs::File::create(&p).unwrap();
        f.set_len(SIZE).unwrap();
        // Blocks of data at 64 KiB, 72 KiB and 192 KiB … 200 KiB.
        for off in [64u64 << 10, 72 << 10, 192 << 10, 196 << 10] {
            f.write_all_at(&[1u8; 4096], off).unwrap();
        }
        let f = fs::File::open(&p).unwrap();
        let all = data_extents(&f, SIZE).unwrap();
        let mut out = vec![(1, 2)];
        for (start, end) in [
            (0, SIZE),
            (0, 4096),
            (64 << 10, 68 << 10),
            (66 << 10, 194 << 10),
            (68 << 10, 72 << 10),
            (100 << 10, 101 << 10),
            (199 << 10, SIZE),
        ] {
            data_extents_in(&f, start, end, &mut out).unwrap();
            // What the whole file's walk finds there, clamped to the range.
            let want: Vec<(u64, u64)> = all
                .iter()
                .filter_map(|&(s, e)| {
                    let (s, e) = (s.max(start), e.min(end));
                    (s < e).then_some((s, e))
                })
                .collect();
            assert_eq!(out, want, "range {start}..{end}");
        }
        data_extents_in(&f, 64 << 10, 68 << 10, &mut out).unwrap();
        assert_eq!(out, vec![(64 << 10, 68 << 10)]);
        data_extents_in(&f, 100 << 10, 101 << 10, &mut out).unwrap();
        assert!(out.is_empty());
    }

    /// A stopped disk: an L0 with data in its first chunk, and a top that
    /// wrote into that chunk and filled `chunks` more, each differently.
    struct Disk {
        _dir: tempfile::TempDir,
        state: PathBuf,
        cache: Cache,
        l0: Manifest,
        top: PathBuf,
    }

    fn disk(chunks: u64) -> Disk {
        let dir = tempfile::tempdir().unwrap();
        let state = dir.path().join("state");
        fs::create_dir_all(&state).unwrap();
        let cache = Cache::open(&state, 1 << 30).unwrap();
        let base = dir.path().join("base.img");
        let f = fs::File::create(&base).unwrap();
        f.set_len(SIZE).unwrap();
        f.write_all_at(&[7u8; 4096], 0).unwrap();
        let l0 = seal_top(&base, &[], None, &cache, &state, SIZE, CHUNK, None)
            .unwrap()
            .manifest;
        let top = dir.path().join("top.img");
        let f = fs::File::create(&top).unwrap();
        f.set_len(SIZE).unwrap();
        f.write_all_at(&[9u8; 4096], 8192).unwrap();
        for i in 1..=chunks {
            f.write_all_at(&vec![i as u8; CHUNK as usize], i * CHUNK as u64)
                .unwrap();
        }
        Disk {
            _dir: dir,
            state,
            cache,
            l0,
            top,
        }
    }

    fn seal(d: &Disk, hold: &Hold, cancelled: &dyn Fn() -> bool) -> Result<SealOutcome> {
        seal_top_held(
            &d.top,
            &[&d.l0],
            None,
            &d.cache,
            hold,
            &d.state,
            SIZE,
            CHUNK,
            cancelled,
        )
    }

    /// The files in `<state>/<dir>`.
    fn files(state: &Path, dir: &str) -> Vec<String> {
        let mut names: Vec<String> = fs::read_dir(state.join(dir))
            .map(|rd| {
                rd.map(|e| e.unwrap().file_name().to_string_lossy().into_owned())
                    .collect()
            })
            .unwrap_or_default();
        names.sort();
        names
    }

    /// The layer the seal of `disk(chunks)` makes.
    fn layer_of(chunks: u64) -> LayerId {
        let d = disk(chunks);
        let hold = d.cache.hold();
        seal(&d, &hold, &|| false).unwrap().layer_id
    }

    #[test]
    fn a_cancelled_seal_commits_nothing() {
        let d = disk(10);
        let layers = files(&d.state, "layers");
        let before = d.cache.stats().unwrap();

        // The caller goes away once the seal admitted its first wave.
        let hold = d.cache.hold();
        let admitted = || d.cache.stats().unwrap().entries > before.entries;
        let cancelled = seal(&d, &hold, &admitted);
        assert!(
            matches!(cancelled, Err(Error::SealCancelled)),
            "{cancelled:?}"
        );
        assert_eq!(
            files(&d.state, "layers"),
            layers,
            "a manifest was committed"
        );
        assert!(
            files(&d.state, "staging").is_empty(),
            "{:?}",
            files(&d.state, "staging")
        );
        let wave = FLUSH_AT / CHUNK as u64;
        let held = d.cache.stats().unwrap();
        assert_eq!(held.entries, before.entries + wave, "one wave admitted");
        assert_eq!(held.pinned_entries, before.pinned_entries + wave);
        // Once the hold drops, they are chunks like any other.
        drop(hold);
        let released = d.cache.stats().unwrap();
        assert_eq!(released.entries, held.entries);
        assert_eq!(released.pinned_entries, before.pinned_entries);

        // The next seal makes the layer the first one would have made.
        let hold = d.cache.hold();
        let sealed = seal(&d, &hold, &|| false).unwrap();
        assert_eq!(sealed.layer_id, layer_of(10));
        assert_eq!(sealed.stats.chunks_new, 11);
        assert!(sealed.manifest_path.is_file());
    }

    #[test]
    fn a_seal_cancelled_before_it_began_admits_nothing() {
        let d = disk(3);
        let before = d.cache.stats().unwrap();
        let hold = d.cache.hold();
        let cancelled = seal(&d, &hold, &|| true);
        assert!(matches!(cancelled, Err(Error::SealCancelled)));
        assert_eq!(d.cache.stats().unwrap().entries, before.entries);
        assert_eq!(files(&d.state, "layers").len(), 1, "L0's alone");
    }

    /// A memory layer is in no device's chain: its seal's hold is all that
    /// keeps its chunks, the ones it found in the cache too, until it is
    /// pushed. The budget here is a chunk, and the seal admits in waves of
    /// four: unheld, each wave evicted the ones before.
    #[test]
    fn a_file_seal_holds_every_chunk_of_its_layer() {
        use crate::cache::EvictTarget;
        let dir = tempfile::tempdir().unwrap();
        let state = dir.path().join("state");
        let cache = Cache::open(&state, CHUNK as u64).unwrap();
        let mem = |i: u8| vec![i + 1; CHUNK as usize];
        let path = dir.path().join("memory");
        fs::write(&path, (0..10).flat_map(mem).collect::<Vec<u8>>()).unwrap();
        cache.admit(&chunk::hash(&mem(0)), &mem(0)).unwrap();

        let hold = cache.hold();
        // Evict, at every step there is between the admissions and the
        // commit.
        let mut evict = |_: SealStep| cache.evict(EvictTarget::All).map(|_| ());
        let sealed = seal_file(&path, &cache, &hold, &state, CHUNK, Some(&mut evict)).unwrap();
        assert_eq!(sealed.stats.chunks_pool_hit, 1);
        assert_eq!(sealed.manifest.entries.len(), 10);
        let held = cache.stats().unwrap();
        assert_eq!((held.entries, held.pinned_entries), (10, 10));
        for e in &sealed.manifest.entries {
            assert!(cache.contains(&Hash::from_bytes(e.hash)));
        }

        // Pushed, the caller drops the hold: the budget's again.
        drop(hold);
        let released = cache.stats().unwrap();
        assert_eq!((released.entries, released.pinned_entries), (1, 0));
    }

    #[test]
    fn a_cancel_once_the_manifest_is_committed_is_not_looked_at() {
        let d = disk(3);
        let want = layer_of(3);
        let manifest = d.state.join("layers").join(format!("{want}.manifest"));
        let hold = d.cache.hold();
        let sealed = seal(&d, &hold, &|| manifest.exists()).unwrap();
        assert_eq!(sealed.layer_id, want);
        assert_eq!(sealed.manifest_path, manifest);
        assert!(manifest.is_file());
    }
}
