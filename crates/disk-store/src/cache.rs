// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

//! Local raw chunk cache + budget actor (ADR 0011).
//!
//! Chunks are content-addressed immutable raw files under
//! `<root>/cache/<hh>/<hash>`. The filesystem *is* the index: admission is
//! write to `staging/` + fsync + `rename` (idempotent; racing admitters
//! of the same chunk are benign). The only shared mutable state — LRU
//! accounting and byte budget — lives in a single actor thread fed by an
//! mpsc channel. Eviction is `unlink`; readers holding an fd are
//! unaffected.
//!
//! The cache may be spread over several directories, one per place of the
//! node (ADR 0074), each on a local disk of its own: a chunk goes into the
//! one its hash selects, by its first byte, as that selects its `<hh>/`
//! directory. One budget and one order of use cover them all. A chunk is
//! looked for where its hash puts it first, then in the others, so that
//! the chunks of a node whose places changed are still found where they
//! are; the state directory's own `cache/`, from before places, is always
//! looked in.
//!
//! A chunk that is pinned or held for a disk is on that disk's place too
//! (ADR 0074): a seal's hold names the place ([`Cache::hold_on`]), and its
//! chunks go there, or are copied there when the cache has them elsewhere;
//! [`Cache::keep_on`] copies the chunks the caller pins for a disk onto
//! its place. A chunk pinned by disks on two places is on both, so that
//! losing one place's disk loses no chunk that only the node holds of
//! another place's disk. Once no pin or hold wants it, its copies are
//! trimmed to one, in its home if it is there.
//!
//! The budget is one of reconstructible bytes. A chunk the node holds the
//! only durable copy of is pinned instead: never evicted, and outside the
//! budget. The caller names those ([`Cache::pin`], which replaces the set);
//! a seal holds the chunks of its layer, new or in the cache already, from
//! their admission on ([`Cache::hold`]), until the caller has pinned or
//! pushed them, so that no admit or evict in between can evict them.

use std::collections::{HashMap, HashSet};
use std::fs;
use std::io;
use std::os::unix::io::{AsRawFd, FromRawFd, OwnedFd};
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::mpsc;
use std::thread::JoinHandle;

use linked_hash_map::LinkedHashMap;
use tracing::{debug, instrument, warn};

use crate::chunk::{self, Hash};
use crate::error::{Error, Result};

#[derive(Debug, Clone, Copy, Default)]
pub struct CacheStats {
    /// Chunks in the cache, pinned ones included.
    pub entries: u64,
    pub bytes: u64,
    pub evicted_entries: u64,
    pub evicted_bytes: u64,
    /// Of `entries` and `bytes`: the pinned and held chunks, which the
    /// budget does not count.
    pub pinned_entries: u64,
    pub pinned_bytes: u64,
}

#[derive(Debug, Clone, Copy, Default)]
pub struct EvictStats {
    pub removed_entries: u64,
    pub freed_bytes: u64,
}

/// What `evict` should drive the cache down to.
#[derive(Debug, Clone, Copy)]
pub enum EvictTarget {
    /// Drop every reconstructible byte.
    All,
    /// Drop until within the configured budget (no-op if already inside).
    Budget,
}

enum Msg {
    Admit {
        hash: Hash,
        len: u64,
    },
    Touch {
        hash: Hash,
    },
    /// Touches, in the order they happened.
    TouchAll {
        hashes: Vec<Hash>,
    },
    Remove {
        hash: Hash,
    },
    /// These chunks may be in more than one directory now.
    Copies {
        hashes: Vec<Hash>,
    },
    /// Replaces the pinned set.
    Pin {
        keep: HashSet<Hash>,
    },
    /// Adds chunks to a hold; answers once they are held.
    Hold {
        id: u64,
        hashes: Vec<Hash>,
        reply: mpsc::Sender<()>,
    },
    /// Ends a hold.
    Release {
        id: u64,
    },
    /// An evict reads what it keeps: the holds that end from here on end
    /// after it ([`Cache::evict_keeping`]).
    Freeze,
    /// That evict is done.
    Thaw,
    Evict {
        target: EvictTarget,
        keep: std::collections::HashSet<Hash>,
        reply: mpsc::Sender<EvictStats>,
    },
    Stats {
        reply: mpsc::Sender<CacheStats>,
    },
    Shutdown,
}

/// Where a cache miss can be satisfied from once the local copy is gone.
///
/// The cache is reconstructible by construction: every chunk in it that
/// has been pushed also exists in the object store. Nothing at this layer
/// knew that, so an evicted chunk was simply missing — and the next
/// flatten-on-seal that needed it as a parent failed outright, which is a
/// hibernation that never happens because the budget did its job.
pub type Refill = std::sync::Arc<dyn Fn(&Hash, u32) -> Result<Vec<u8>> + Send + Sync>;

pub struct Cache {
    root: PathBuf, // state dir; staging under root/staging
    /// Where chunks are: the homes first, in the order their hashes select
    /// them by, then the directories that are only read and emptied.
    dirs: Vec<ChunkDir>,
    /// How many of `dirs` take new chunks.
    homes: usize,
    budget: u64,
    tx: mpsc::Sender<Msg>,
    actor: Option<JoinHandle<CacheStats>>,
    refill: Option<Refill>,
    next_hold: AtomicU64,
}

/// A directory of the cache, a place's (ADR 0074): where the chunks a
/// disk on the place pins go ([`Cache::hold_on`], [`Cache::keep_on`]).
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct CachePlace(usize);

/// A directory of chunks: `<dir>/cache/<hh>/<hash>`, staged in
/// `<dir>/staging/` on the same filesystem.
struct ChunkDir {
    cache: PathBuf,
    staging: PathBuf,
    /// `cache`, open, for [`Cache::open_chunk`]: a chunk's path from it is
    /// two names long, whatever the directory's.
    fd: OwnedFd,
}

impl ChunkDir {
    /// `<dir>/cache` and `<dir>/staging`, made if need be; what an
    /// interrupted admission left in staging goes.
    fn open(dir: &Path) -> Result<Self> {
        let cache = dir.join("cache");
        let staging = dir.join("staging");
        fs::create_dir_all(&cache)?;
        fs::create_dir_all(&staging)?;
        for e in fs::read_dir(&staging)? {
            let e = e?;
            if e.file_type()?.is_file() {
                debug!(path = %e.path().display(), "removing stale staging file");
                fs::remove_file(e.path())?;
            }
        }
        let fd = fs::File::open(&cache)?.into();
        Ok(Self { cache, staging, fd })
    }

    fn path(&self, hash: &Hash) -> PathBuf {
        self.cache.join(chunk::cache_rel_path(hash))
    }

    /// Opens the chunk's file relative to `fd` (`openat`).
    fn open_chunk(&self, hash: &Hash) -> io::Result<fs::File> {
        // "<hh>/<hex>\0", without an allocation.
        let hex = hash.to_hex();
        let mut path = [0u8; 2 + 1 + 64 + 1];
        path[..2].copy_from_slice(&hex.as_bytes()[..2]);
        path[2] = b'/';
        path[3..67].copy_from_slice(hex.as_bytes());
        // SAFETY: `path` is NUL-terminated and outlives the call; `fd` is
        // open as long as `self`.
        let fd = unsafe {
            libc::openat(
                self.fd.as_raw_fd(),
                path.as_ptr() as *const libc::c_char,
                libc::O_RDONLY | libc::O_CLOEXEC,
            )
        };
        if fd < 0 {
            return Err(io::Error::last_os_error());
        }
        // SAFETY: a fresh fd that nothing else owns.
        Ok(unsafe { fs::File::from_raw_fd(fd) })
    }
}

/// Which of `homes` directories the chunk goes into: its first byte's,
/// as it names its `<hh>/` directory.
pub fn home_of(hash: &Hash, homes: usize) -> usize {
    usize::from(hash.as_bytes()[0]) % homes.max(1)
}

/// Chunks admitted under a hold ([`Cache::admit_batch`]) stay in the cache,
/// outside the budget, until the hold is dropped. A seal holds the chunks
/// of its layer so, from their admission until the caller has pinned them
/// ([`Cache::pin`]), pushed them, or given the layer up. A hold on a place
/// puts them there.
pub struct Hold {
    id: u64,
    tx: mpsc::Sender<Msg>,
    on: Option<CachePlace>,
}

impl Drop for Hold {
    fn drop(&mut self) {
        let _ = self.tx.send(Msg::Release { id: self.id });
    }
}

/// Ends what [`Cache::evict_keeping`] froze, also when it unwinds.
struct Thaw(mpsc::Sender<Msg>);

impl Drop for Thaw {
    fn drop(&mut self) {
        let _ = self.0.send(Msg::Thaw);
    }
}

impl Cache {
    /// Open (or create) the cache under `root`. Existing chunk files are
    /// adopted into the LRU ordered by mtime; leftover staging files are
    /// removed (an interrupted admission leaves a temp file, never a
    /// partial chunk).
    pub fn open(root: &Path, budget_bytes: u64) -> Result<Cache> {
        Self::open_spread(root, &[root.to_path_buf()], budget_bytes)
    }

    /// Open (or create) the cache spread over `homes`, each a directory of
    /// a place that holds `cache/` and `staging/`, in the order their
    /// chunks' hashes select them by ([`home_of`]). `root`, the state
    /// directory, keeps the staging of what is not a chunk; its own
    /// `cache/` is looked in and emptied even when it is not a home, for
    /// the chunks of before places. Without homes, `root` is the one.
    pub fn open_spread(root: &Path, homes: &[PathBuf], budget_bytes: u64) -> Result<Cache> {
        let mut paths: Vec<PathBuf> = homes.to_vec();
        if paths.is_empty() {
            paths.push(root.to_path_buf());
        }
        let homes = paths.len();
        if !paths.iter().any(|p| p == root) {
            paths.push(root.to_path_buf());
        }
        let dirs = paths
            .iter()
            .map(|p| ChunkDir::open(p))
            .collect::<Result<Vec<_>>>()?;

        // Every directory's chunks, in ascending mtime so the LRU order
        // approximates the pre-restart access history. A chunk found twice
        // (pinned on two places, or in a directory of before and where its
        // hash puts it now) is accounted once; what is pinned is not known
        // yet, so its copies stay until the first pin trims those of a
        // chunk no pin wants.
        let mut found: HashMap<Hash, (u64, i64)> = HashMap::new();
        let mut copied: HashSet<Hash> = HashSet::new();
        for dir in &dirs {
            for (hash, len, mtime) in scan_chunks(&dir.cache)? {
                if found.insert(hash, (len, mtime)).is_some() {
                    copied.insert(hash);
                }
            }
        }
        let mut adopted: Vec<(Hash, u64, i64)> = found
            .into_iter()
            .map(|(hash, (len, mtime))| (hash, len, mtime))
            .collect();
        adopted.sort_by_key(|&(_, _, mtime)| mtime);
        let mut lru: LinkedHashMap<Hash, u64> = LinkedHashMap::new();
        let mut total = 0u64;
        for (hash, len, _) in adopted {
            total += len;
            lru.insert(hash, len);
        }

        let (tx, rx) = mpsc::channel::<Msg>();
        let actor_dirs: Vec<PathBuf> = dirs.iter().map(|d| d.cache.clone()).collect();
        let actor = std::thread::Builder::new()
            .name("cache-budget".into())
            .spawn(move || actor_loop(actor_dirs, homes, budget_bytes, rx, lru, total, copied))
            .map_err(Error::Io)?;

        Ok(Cache {
            root: root.to_path_buf(),
            dirs,
            homes,
            budget: budget_bytes,
            tx,
            actor: Some(actor),
            refill: None,
            next_hold: AtomicU64::new(1),
        })
    }

    /// Give the cache a source to refill misses from (diskd wires S3 in;
    /// tests leave it unset and keep the old "missing is missing").
    pub fn with_refill(mut self, refill: Refill) -> Self {
        self.refill = Some(refill);
        self
    }

    /// Make sure `hash` is on disk, fetching it if a source is configured.
    /// Idempotent and safe to call concurrently (admit is a rename).
    pub fn ensure_local(&self, hash: &Hash, raw_len: u32) -> Result<()> {
        if self.contains(hash) {
            self.touch(hash);
            return Ok(());
        }
        let Some(refill) = &self.refill else {
            return Err(Error::ChunkMissing(hash.to_hex().to_string()));
        };
        let raw = refill(hash, raw_len)?;
        self.admit(hash, &raw)
    }

    pub fn budget(&self) -> u64 {
        self.budget
    }

    /// The directories chunks are in, `<dir>/cache`: the homes first.
    pub fn dirs(&self) -> impl Iterator<Item = &Path> {
        self.dirs.iter().map(|d| d.cache.as_path())
    }

    /// The staging directory of what is not a chunk, in the state
    /// directory: a layer's manifest, a journal.
    pub fn staging_dir(&self) -> PathBuf {
        self.root.join("staging")
    }

    /// The chunk's home: where its hash puts it.
    fn home(&self, hash: &Hash) -> &ChunkDir {
        &self.dirs[home_of(hash, self.homes)]
    }

    /// The directories but the chunk's home, where it may be still.
    fn elsewhere(&self, hash: &Hash) -> impl Iterator<Item = &ChunkDir> {
        let home = home_of(hash, self.homes);
        self.dirs
            .iter()
            .enumerate()
            .filter(move |(i, _)| *i != home)
            .map(|(_, d)| d)
    }

    /// The chunk's file: where it is, or, when it is not in the cache,
    /// where its hash puts it.
    pub fn chunk_path(&self, hash: &Hash) -> PathBuf {
        let home = self.home(hash).path(hash);
        if self.dirs.len() == 1 || home.is_file() {
            return home;
        }
        self.elsewhere(hash)
            .map(|d| d.path(hash))
            .find(|p| p.is_file())
            .unwrap_or(home)
    }

    /// Opens the chunk's file for reading, relative to the open directory
    /// its hash puts it in (`openat`): the request path's open, which walks
    /// two names instead of the state directory's whole path. Where it is
    /// not, the other directories are looked in. `NotFound` when the chunk
    /// is not in the cache.
    pub fn open_chunk(&self, hash: &Hash) -> io::Result<fs::File> {
        let first = match self.home(hash).open_chunk(hash) {
            Ok(f) => return Ok(f),
            Err(e) => e,
        };
        for dir in self.elsewhere(hash) {
            if let Ok(f) = dir.open_chunk(hash) {
                return Ok(f);
            }
        }
        // A home that fails to read is as good as one without the chunk:
        // it is fetched again, into another one if need be (`admit`).
        if self.dirs.len() > 1 && first.kind() != io::ErrorKind::NotFound {
            return Err(io::Error::new(io::ErrorKind::NotFound, first));
        }
        Err(first)
    }

    /// Filesystem truth — does the chunk file exist right now?
    pub fn contains(&self, hash: &Hash) -> bool {
        self.home(hash).path(hash).is_file()
            || (self.dirs.len() > 1 && self.elsewhere(hash).any(|d| d.path(hash).is_file()))
    }

    /// Writes the chunk into its home, or, if that fails, into the next
    /// home that takes it: a place whose disk fails leaves its share of
    /// the cache to the others. Returns the directory it went into.
    fn write_chunk(&self, hash: &Hash, bytes: &[u8], sync: bool) -> Result<&ChunkDir> {
        let home = home_of(hash, self.homes);
        let mut failed: Option<(usize, io::Error)> = None;
        for i in (0..self.homes).map(|k| (home + k) % self.homes) {
            let dir = &self.dirs[i];
            match write_into(dir, hash, bytes, sync) {
                Ok(()) => {
                    if let Some((at, e)) = &failed {
                        warn!(
                            hash = %hash.to_hex(),
                            failed = %self.dirs[*at].cache.display(),
                            into = %dir.cache.display(),
                            error = %e,
                            "a chunk did not go into its home: into another one"
                        );
                    }
                    return Ok(dir);
                }
                Err(e) => {
                    if failed.is_none() {
                        failed = Some((i, e));
                    }
                }
            }
        }
        match failed {
            Some((_, e)) => Err(Error::Io(e)),
            None => Err(Error::Io(io::Error::other("the cache has no home"))),
        }
    }

    /// Admit a raw chunk: stage, fsync, rename. Idempotent.
    #[instrument(skip(self, bytes), fields(len = bytes.len()))]
    pub fn admit(&self, hash: &Hash, bytes: &[u8]) -> Result<()> {
        if self.contains(hash) {
            // Already admitted (possibly by a racing thread); LRU touch only.
            let _ = self.tx.send(Msg::Touch { hash: *hash });
            return Ok(());
        }
        self.write_chunk(hash, bytes, true)?;
        let _ = self.tx.send(Msg::Admit {
            hash: *hash,
            len: bytes.len() as u64,
        });
        Ok(())
    }

    /// Batch admission for seal: stage + fsync each chunk file, rename all,
    /// then fsync each touched `cache/<hh>/` subdir ONCE (instead of after
    /// every rename). Correct for the seal commit rule as long as the caller
    /// does not reference the chunks from a manifest before this returns.
    /// Batch admission for seal: stage + rename each chunk, then ONE
    /// `syncfs` of the volume. Durability equivalent to fsync-per-chunk
    /// (syncfs flushes all dirty data + metadata on the filesystem), at a
    /// fraction of the cost — per-file fsync is a journal commit each and
    /// dominated seal time on small chunks (measured: 47 s → 1.5 s for a
    /// 256 MiB base at 64 KiB chunks on loop-XFS).
    /// Correct for the seal commit rule as long as the caller does not
    /// reference the chunks from a manifest before this returns.
    ///
    /// With a hold, every chunk of the batch is held, those the cache had
    /// already too: they are held before the files are looked at, so a
    /// chunk is either evicted before, and written again here, or kept.
    /// With a hold on a place, every chunk of the batch goes onto it: one
    /// the cache has elsewhere is written there too (ADR 0074).
    pub fn admit_batch(&self, chunks: &[(Hash, Vec<u8>)], hold: Option<&Hold>) -> Result<()> {
        if let Some(hold @ Hold { on: Some(on), .. }) = hold
            && self.dirs.len() > 1
        {
            return self.admit_batch_on(chunks, hold, *on);
        }
        if let Some(hold) = hold {
            let (rtx, rrx) = mpsc::channel();
            self.tx
                .send(Msg::Hold {
                    id: hold.id,
                    hashes: chunks.iter().map(|(h, _)| *h).collect(),
                    reply: rtx,
                })
                .map_err(|_| Error::Head("budget actor gone".into()))?;
            rrx.recv()
                .map_err(|_| Error::Head("budget actor gone".into()))?;
        }
        // The directories written into, each synced once at the end.
        let mut wrote = vec![false; self.dirs.len()];
        for (hash, bytes) in chunks {
            if self.contains(hash) {
                let _ = self.tx.send(match hold {
                    // Accounted as held, also if its own admit is still
                    // on the way (a racing admitter's).
                    Some(_) => Msg::Admit {
                        hash: *hash,
                        len: bytes.len() as u64,
                    },
                    None => Msg::Touch { hash: *hash },
                });
                continue;
            }
            let dir = self.write_chunk(hash, bytes, false)?;
            if let Some(i) = self.dirs.iter().position(|d| std::ptr::eq(d, dir)) {
                wrote[i] = true;
            }
            let _ = self.tx.send(Msg::Admit {
                hash: *hash,
                len: bytes.len() as u64,
            });
        }
        for (dir, _) in self.dirs.iter().zip(wrote).filter(|(_, w)| *w) {
            syncfs(&dir.cache)?;
        }
        Ok(())
    }

    /// `admit_batch` under a hold on `on`: every chunk onto `on`, those
    /// the cache has elsewhere copied there. A place that does not take
    /// them fails the batch: what only the node holds of a disk goes on the
    /// disk's place or nowhere.
    fn admit_batch_on(
        &self,
        chunks: &[(Hash, Vec<u8>)],
        hold: &Hold,
        on: CachePlace,
    ) -> Result<()> {
        let dir = &self.dirs[on.0];
        let (rtx, rrx) = mpsc::channel();
        self.tx
            .send(Msg::Hold {
                id: hold.id,
                hashes: chunks.iter().map(|(h, _)| *h).collect(),
                reply: rtx,
            })
            .map_err(|_| Error::Head("budget actor gone".into()))?;
        rrx.recv()
            .map_err(|_| Error::Head("budget actor gone".into()))?;
        let mut wrote = false;
        let mut copies = Vec::new();
        let written = chunks.iter().try_for_each(|(hash, bytes)| {
            if !dir.path(hash).is_file() {
                let elsewhere = self.contains(hash);
                write_into(dir, hash, bytes, false)?;
                wrote = true;
                if elsewhere {
                    copies.push(*hash);
                }
            }
            // Accounted as held, also if its own admit is still on the way.
            let _ = self.tx.send(Msg::Admit {
                hash: *hash,
                len: bytes.len() as u64,
            });
            io::Result::Ok(())
        });
        // The copies made, also of a batch that failed: an eviction takes
        // each of them.
        if !copies.is_empty() {
            let _ = self.tx.send(Msg::Copies { hashes: copies });
        }
        written?;
        if wrote {
            syncfs(&dir.cache)?;
        }
        Ok(())
    }

    /// The place whose directory is `dir`: a home, or the state directory,
    /// whose chunks root's disks pin. None for a directory the cache does
    /// not have.
    pub fn place(&self, dir: &Path) -> Option<CachePlace> {
        let cache = dir.join("cache");
        self.dirs
            .iter()
            .position(|d| d.cache == cache)
            .map(CachePlace)
    }

    /// Copies each of `hashes` that the cache has onto `on` where it is not
    /// there yet: the chunks a disk on the place pins, which must not hang
    /// on another place's disk (ADR 0074). The caller pins them first, so
    /// that no eviction takes them meanwhile. The place is synced once.
    /// Returns how many it copied; a chunk the cache does not have is
    /// passed over, and a place that does not take a copy fails the call.
    pub fn keep_on<'a>(
        &self,
        on: CachePlace,
        hashes: impl IntoIterator<Item = &'a Hash>,
    ) -> Result<usize> {
        if self.dirs.len() < 2 {
            return Ok(0);
        }
        let dir = &self.dirs[on.0];
        let mut copies = Vec::new();
        let written = hashes.into_iter().try_for_each(|hash| {
            if dir.path(hash).is_file() {
                return Ok(());
            }
            let read = self
                .dirs
                .iter()
                .filter(|d| !std::ptr::eq(*d, dir))
                .find_map(|d| fs::read(d.path(hash)).ok());
            if let Some(bytes) = read {
                write_into(dir, hash, &bytes, false)?;
                copies.push(*hash);
            }
            io::Result::Ok(())
        });
        let copied = copies.len();
        if copied > 0 {
            let _ = self.tx.send(Msg::Copies { hashes: copies });
        }
        written?;
        if copied > 0 {
            syncfs(&dir.cache)?;
        }
        Ok(copied)
    }

    /// fsync(2)s every directory of chunks: after a batch's renames, which
    /// `admit_batch`'s syncfs covers already where it wrote.
    pub fn fsync_dirs(&self) -> io::Result<()> {
        for dir in &self.dirs {
            fsync_dir(&dir.cache)?;
        }
        Ok(())
    }

    /// Note an access (read hit) for LRU purposes.
    pub fn touch(&self, hash: &Hash) {
        let _ = self.tx.send(Msg::Touch { hash: *hash });
    }

    /// Note accesses, in the order they happened, with one message: a
    /// reader that gathers its touches wakes the budget actor once for
    /// them, not once a read.
    pub fn touch_all(&self, hashes: Vec<Hash>) {
        if !hashes.is_empty() {
            let _ = self.tx.send(Msg::TouchAll { hashes });
        }
    }

    /// Drop a specific chunk from the LRU knowledge (used by GC after it
    /// unlinked the file).
    pub fn forget(&self, hash: &Hash) {
        let _ = self.tx.send(Msg::Remove { hash: *hash });
    }

    /// Pins `keep`, in place of what was pinned: these chunks are never
    /// evicted, and the budget does not count them. A chunk in `keep` that
    /// is not in the cache is pinned when it comes. The chunks that lose
    /// their pin are the most recently used ones then.
    pub fn pin(&self, keep: HashSet<Hash>) {
        let _ = self.tx.send(Msg::Pin { keep });
    }

    /// A new hold, for one seal's admits.
    pub fn hold(&self) -> Hold {
        self.hold_on(None)
    }

    /// A new hold whose chunks go on `on`, the place of the disk the seal
    /// is of (ADR 0074); spread by hash without one.
    pub fn hold_on(&self, on: Option<CachePlace>) -> Hold {
        Hold {
            id: self.next_hold.fetch_add(1, Ordering::Relaxed),
            tx: self.tx.clone(),
            on,
        }
    }

    /// Evicts down to `target`. Pinned and held chunks are never evicted.
    pub fn evict(&self, target: EvictTarget) -> Result<EvictStats> {
        self.evict_skip(target, &std::collections::HashSet::new())
    }

    /// Evict like [`Self::evict`], but chunks in `keep` are never removed
    /// (chunks of un-pushed layers and live devices are tenure-protected).
    pub fn evict_skip(
        &self,
        target: EvictTarget,
        keep: &std::collections::HashSet<Hash>,
    ) -> Result<EvictStats> {
        let (rtx, rrx) = mpsc::channel();
        self.tx
            .send(Msg::Evict {
                target,
                keep: keep.clone(),
                reply: rtx,
            })
            .map_err(|_| Error::Head("budget actor gone".into()))?;
        rrx.recv()
            .map_err(|_| Error::Head("budget actor gone".into()))
    }

    /// Evict like [`Self::evict_skip`], keeping what `keep` returns: what
    /// the caller reads from its own state, such as the layers it has not
    /// pushed. A hold that ends while `keep` reads ends after the eviction,
    /// so that a seal that names its layer and then drops its hold is in
    /// what `keep` read, or held throughout.
    pub fn evict_keeping(
        &self,
        target: EvictTarget,
        keep: impl FnOnce() -> HashSet<Hash>,
    ) -> Result<EvictStats> {
        self.tx
            .send(Msg::Freeze)
            .map_err(|_| Error::Head("budget actor gone".into()))?;
        let _thaw = Thaw(self.tx.clone());
        self.evict_skip(target, &keep())
    }

    pub fn stats(&self) -> Result<CacheStats> {
        let (rtx, rrx) = mpsc::channel();
        self.tx
            .send(Msg::Stats { reply: rtx })
            .map_err(|_| Error::Head("budget actor gone".into()))?;
        rrx.recv()
            .map_err(|_| Error::Head("budget actor gone".into()))
    }
}

impl Drop for Cache {
    fn drop(&mut self) {
        let _ = self.tx.send(Msg::Shutdown);
        if let Some(h) = self.actor.take() {
            let _ = h.join();
        }
    }
}

/// The budget actor's state. `lru` and `bytes` are the evictable chunks,
/// which the budget is about; `pinned` are the chunks in the cache that
/// are pinned or held, outside both.
struct Budget {
    /// The directories of chunks, the homes first.
    dirs: Vec<PathBuf>,
    homes: usize,
    budget: u64,
    lru: LinkedHashMap<Hash, u64>,
    bytes: u64,
    pinned: HashMap<Hash, u64>,
    pinned_bytes: u64,
    /// What the last `Pin` pinned, in the cache or not.
    pins: HashSet<Hash>,
    /// The open holds, with the chunks each of them holds.
    holds: HashMap<u64, HashSet<Hash>>,
    /// The chunks that may be in more than one directory: copied onto a
    /// place for a pin or a hold, or found twice at the start.
    copied: HashSet<Hash>,
    /// Evicts that read what they keep now (`Freeze`), and the holds that
    /// ended meanwhile, to end once none does.
    frozen: u32,
    ended: Vec<u64>,
    evicted_entries: u64,
    evicted_bytes: u64,
}

impl Budget {
    /// Ends holds: their chunks are pinned, or the budget's again.
    fn end_holds(&mut self, ids: impl IntoIterator<Item = u64>) {
        let mut ended = false;
        for id in ids {
            ended |= self.holds.remove(&id).is_some();
        }
        if ended {
            self.unpin_unwanted();
            self.trim_copies();
            self.evict_to(self.budget, &HashSet::new());
        }
    }

    /// Trims the copies of the chunks no pin or hold wants to one: the one
    /// in its home if it is there, else the first found.
    fn trim_copies(&mut self) {
        let unwanted: Vec<Hash> = self
            .copied
            .iter()
            .filter(|h| !self.wanted(h))
            .copied()
            .collect();
        for h in unwanted {
            self.copied.remove(&h);
            let rel = chunk::cache_rel_path(&h);
            let mut kept = false;
            for i in self.order(&h) {
                let path = self.dirs[i].join(&rel);
                if !kept {
                    kept = path.is_file();
                    continue;
                }
                match fs::remove_file(&path) {
                    Ok(()) => {}
                    Err(e) if e.kind() == io::ErrorKind::NotFound => {}
                    Err(e) => debug!(hash = %h.to_hex(), error = %e, "copy not trimmed"),
                }
            }
        }
    }

    /// The directories, the chunk's home first.
    fn order(&self, h: &Hash) -> impl Iterator<Item = usize> + use<> {
        let home = home_of(h, self.homes);
        std::iter::once(home).chain((0..self.dirs.len()).filter(move |&i| i != home))
    }

    fn wanted(&self, h: &Hash) -> bool {
        self.pins.contains(h) || self.holds.values().any(|held| held.contains(h))
    }

    /// A chunk that came into the cache: pinned, or the most recently used.
    fn place(&mut self, hash: Hash, len: u64) {
        if let Some(old) = self.lru.remove(&hash) {
            self.bytes = self.bytes.saturating_sub(old);
        }
        if let Some(old) = self.pinned.remove(&hash) {
            self.pinned_bytes = self.pinned_bytes.saturating_sub(old);
        }
        if self.wanted(&hash) {
            self.pinned.insert(hash, len);
            self.pinned_bytes += len;
        } else {
            self.lru.insert(hash, len);
            self.bytes += len;
        }
    }

    /// Takes these chunks out of the LRU, if they are in it, and pins them.
    fn pin_from_lru<'a>(&mut self, hashes: impl IntoIterator<Item = &'a Hash>) {
        for h in hashes {
            if let Some(len) = self.lru.remove(h) {
                self.bytes = self.bytes.saturating_sub(len);
                self.pinned.insert(*h, len);
                self.pinned_bytes += len;
            }
        }
    }

    /// Puts the pinned chunks that are no longer wanted back into the
    /// LRU, as its most recently used.
    fn unpin_unwanted(&mut self) {
        let unwanted: Vec<Hash> = self
            .pinned
            .keys()
            .filter(|h| !self.wanted(h))
            .copied()
            .collect();
        for h in unwanted {
            if let Some(len) = self.pinned.remove(&h) {
                self.pinned_bytes = self.pinned_bytes.saturating_sub(len);
                self.lru.insert(h, len);
                self.bytes += len;
            }
        }
    }

    /// Evicts the least recently used chunk that is not in `keep`, and
    /// returns its length.
    fn drop_oldest(&mut self, keep: &HashSet<Hash>) -> Option<u64> {
        // Skip over protected (protenured) entries without evicting them.
        let mut skipped: Vec<(Hash, u64)> = Vec::new();
        let mut next: Option<(Hash, u64)> = None;
        while let Some((h, len)) = self.lru.pop_front() {
            if keep.contains(&h) {
                skipped.push((h, len));
            } else {
                next = Some((h, len));
                break;
            }
        }
        self.lru.extend(skipped);
        let (h, len) = next?;
        self.unlink(&h);
        self.bytes = self.bytes.saturating_sub(len);
        Some(len)
    }

    /// Unlinks the chunk's file where it is: in its home, else in another
    /// directory; every copy of one that may have several.
    fn unlink(&mut self, h: &Hash) {
        let rel = chunk::cache_rel_path(h);
        let every = self.copied.remove(h);
        for i in self.order(h) {
            match fs::remove_file(self.dirs[i].join(&rel)) {
                Ok(()) if !every => return,
                Ok(()) => {}
                Err(e) if e.kind() == io::ErrorKind::NotFound => {}
                // A directory that fails holds nothing it serves: on.
                Err(e) => debug!(hash = %h.to_hex(), error = %e, "evict unlink failed"),
            }
        }
    }

    /// Evicts until the evictable bytes are within `goal`, never a chunk
    /// in `keep`, and returns what it freed.
    fn evict_to(&mut self, goal: u64, keep: &HashSet<Hash>) -> EvictStats {
        let before_e = self.evicted_entries;
        let before_b = self.evicted_bytes;
        while self.bytes > goal {
            match self.drop_oldest(keep) {
                Some(l) => {
                    self.evicted_entries += 1;
                    self.evicted_bytes += l;
                }
                None => break,
            }
        }
        EvictStats {
            removed_entries: self.evicted_entries - before_e,
            freed_bytes: self.evicted_bytes - before_b,
        }
    }

    fn stats(&self) -> CacheStats {
        CacheStats {
            entries: (self.lru.len() + self.pinned.len()) as u64,
            bytes: self.bytes + self.pinned_bytes,
            evicted_entries: self.evicted_entries,
            evicted_bytes: self.evicted_bytes,
            pinned_entries: self.pinned.len() as u64,
            pinned_bytes: self.pinned_bytes,
        }
    }
}

fn actor_loop(
    dirs: Vec<PathBuf>,
    homes: usize,
    budget: u64,
    rx: mpsc::Receiver<Msg>,
    lru: LinkedHashMap<Hash, u64>,
    bytes: u64,
    copied: HashSet<Hash>,
) -> CacheStats {
    let mut b = Budget {
        dirs,
        homes,
        budget,
        lru,
        bytes,
        pinned: HashMap::new(),
        pinned_bytes: 0,
        pins: HashSet::new(),
        holds: HashMap::new(),
        copied,
        frozen: 0,
        ended: Vec::new(),
        evicted_entries: 0,
        evicted_bytes: 0,
    };
    let nothing = HashSet::new();

    while let Ok(msg) = rx.recv() {
        match msg {
            Msg::Admit { hash, len } => {
                b.place(hash, len);
                b.evict_to(b.budget, &nothing);
            }
            Msg::Touch { hash } => {
                if let Some(len) = b.lru.remove(&hash) {
                    b.lru.insert(hash, len);
                }
            }
            Msg::TouchAll { hashes } => {
                for hash in hashes {
                    if let Some(len) = b.lru.remove(&hash) {
                        b.lru.insert(hash, len);
                    }
                }
            }
            Msg::Remove { hash } => {
                if let Some(len) = b.lru.remove(&hash) {
                    b.bytes = b.bytes.saturating_sub(len);
                }
                if let Some(len) = b.pinned.remove(&hash) {
                    b.pinned_bytes = b.pinned_bytes.saturating_sub(len);
                }
                b.copied.remove(&hash);
            }
            Msg::Copies { hashes } => b.copied.extend(hashes),
            Msg::Pin { keep } => {
                b.pin_from_lru(&keep);
                b.pins = keep;
                b.unpin_unwanted();
                b.trim_copies();
                b.evict_to(b.budget, &nothing);
            }
            Msg::Hold { id, hashes, reply } => {
                b.pin_from_lru(&hashes);
                b.holds.entry(id).or_default().extend(hashes);
                let _ = reply.send(());
            }
            Msg::Release { id } if b.frozen > 0 => b.ended.push(id),
            Msg::Release { id } => b.end_holds([id]),
            Msg::Freeze => b.frozen += 1,
            Msg::Thaw => {
                b.frozen = b.frozen.saturating_sub(1);
                if b.frozen == 0 {
                    let ended = std::mem::take(&mut b.ended);
                    b.end_holds(ended);
                }
            }
            Msg::Evict {
                target,
                keep,
                reply,
            } => {
                let goal = match target {
                    EvictTarget::All => 0,
                    EvictTarget::Budget => b.budget,
                };
                let _ = reply.send(b.evict_to(goal, &keep));
            }
            Msg::Stats { reply } => {
                let _ = reply.send(b.stats());
            }
            Msg::Shutdown => break,
        }
    }
    b.stats()
}

/// Walk `cache/<hh>/<hash>` returning (hash, len, mtime-secs) sorted by
/// ascending mtime.
pub fn scan_chunks(cache_dir: &Path) -> Result<Vec<(Hash, u64, i64)>> {
    let mut out = Vec::new();
    if !cache_dir.is_dir() {
        return Ok(out);
    }
    for sub in fs::read_dir(cache_dir)? {
        let sub = sub?;
        if !sub.file_type()?.is_dir() {
            continue;
        }
        for e in fs::read_dir(sub.path())? {
            let e = e?;
            if !e.file_type()?.is_file() {
                continue;
            }
            let name = e.file_name();
            let Some(name) = name.to_str() else { continue };
            let Ok(hash) = name.parse::<Hash>() else {
                continue;
            };
            let md = e.metadata()?;
            let mtime = md
                .modified()
                .ok()
                .and_then(|t| t.duration_since(std::time::UNIX_EPOCH).ok())
                .map(|d| d.as_secs() as i64)
                .unwrap_or(0);
            out.push((hash, md.len(), mtime));
        }
    }
    out.sort_by_key(|&(_, _, m)| m);
    Ok(out)
}

pub fn fsync_dir(p: &Path) -> io::Result<()> {
    fs::File::open(p)?.sync_all()
}

/// A staging file of its own for one write of `name` (a chunk's hash, a
/// layer's manifest) in `staging`. Two seals that write the same chunk at
/// once must not share one: the first rename would take it from under the
/// second. The process id keeps a second process on the same state dir
/// apart; [`Cache::open`] removes what an interrupted write left.
pub fn staging_tmp(staging: &Path, name: &str) -> PathBuf {
    static WRITES: AtomicU64 = AtomicU64::new(0);
    staging.join(format!(
        "{name}.{}-{}.tmp",
        std::process::id(),
        WRITES.fetch_add(1, Ordering::Relaxed)
    ))
}

/// Writes a chunk into `dir`: staged, fsynced if `sync`, renamed into its
/// `<hh>/` directory, which is fsynced too if `sync`.
fn write_into(dir: &ChunkDir, hash: &Hash, bytes: &[u8], sync: bool) -> io::Result<()> {
    let dst = dir.path(hash);
    if let Some(parent) = dst.parent() {
        fs::create_dir_all(parent)?;
    }
    let tmp = staging_tmp(&dir.staging, &hash.to_hex());
    let written = fs::write(&tmp, bytes).and_then(|()| match sync {
        true => fs::File::open(&tmp)?.sync_all(),
        false => Ok(()),
    });
    if let Err(e) = written.and_then(|()| fs::rename(&tmp, &dst)) {
        let _ = fs::remove_file(&tmp);
        return Err(e);
    }
    if sync {
        fsync_dir(dst.parent().unwrap_or_else(|| Path::new("/")))?;
    }
    Ok(())
}

/// syncfs(2) on the filesystem containing `p`. Production mounts a
/// dedicated XFS volume for diskd (ADR 0011), so flushing it flushes only
/// diskd's own data.
pub fn syncfs(p: &Path) -> io::Result<()> {
    let f = fs::File::open(p)?;
    let rc = unsafe { libc::syncfs(std::os::unix::io::AsRawFd::as_raw_fd(&f)) };
    if rc < 0 {
        return Err(io::Error::last_os_error());
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    const LEN: usize = 4096;

    /// A chunk of its own for each `i`.
    fn data(i: u32) -> Vec<u8> {
        let mut v = vec![0x5a; LEN];
        v[..4].copy_from_slice(&i.to_le_bytes());
        v
    }

    fn admit(cache: &Cache, i: u32) -> Hash {
        let d = data(i);
        let h = chunk::hash(&d);
        cache.admit(&h, &d).unwrap();
        h
    }

    /// The actor's state once it has handled every message sent so far.
    fn settled(cache: &Cache) -> CacheStats {
        cache.stats().unwrap()
    }

    fn three_chunks(dir: &Path) -> Cache {
        Cache::open(dir, 3 * LEN as u64).unwrap()
    }

    #[test]
    fn touches_sent_together_keep_their_chunks() {
        let dir = tempfile::tempdir().unwrap();
        let cache = three_chunks(dir.path());
        let h: Vec<Hash> = (0..3).map(|i| admit(&cache, i)).collect();
        // The oldest two, touched together: the third is the oldest now.
        cache.touch_all(vec![h[0], h[1]]);
        admit(&cache, 3);
        settled(&cache);
        assert!(cache.contains(&h[0]) && cache.contains(&h[1]));
        assert!(!cache.contains(&h[2]), "the untouched one is evicted");
        // In their order: h[0] is older than h[1] and goes first.
        admit(&cache, 4);
        settled(&cache);
        assert!(!cache.contains(&h[0]) && cache.contains(&h[1]));
    }

    #[test]
    fn a_chunk_opens_by_its_hash() {
        let dir = tempfile::tempdir().unwrap();
        let cache = three_chunks(dir.path());
        let h = admit(&cache, 7);
        let mut got = Vec::new();
        std::io::Read::read_to_end(&mut cache.open_chunk(&h).unwrap(), &mut got).unwrap();
        assert_eq!(got, data(7));
        let absent = chunk::hash(b"not in the cache");
        let e = cache.open_chunk(&absent).unwrap_err();
        assert_eq!(e.kind(), io::ErrorKind::NotFound);
    }

    #[test]
    fn pinned_chunks_survive_the_budget() {
        let dir = tempfile::tempdir().unwrap();
        let cache = three_chunks(dir.path());
        let first: Vec<Hash> = (0..3).map(|i| admit(&cache, i)).collect();
        cache.pin(first[..2].iter().copied().collect());
        let more: Vec<Hash> = (10..15).map(|i| admit(&cache, i)).collect();
        let st = settled(&cache);
        assert!(cache.contains(&first[0]) && cache.contains(&first[1]));
        assert!(!cache.contains(&first[2]), "the unpinned one is evicted");
        assert!(!cache.contains(&more[0]) && cache.contains(&more[4]));
        assert_eq!(st.bytes, 5 * LEN as u64, "2 pinned + 3 in the budget");
        assert_eq!(st.entries, 5);
        assert_eq!(st.pinned_entries, 2);
        assert_eq!(st.pinned_bytes, 2 * LEN as u64);
    }

    #[test]
    fn pinned_admits_survive_unpinned_admits() {
        let dir = tempfile::tempdir().unwrap();
        let cache = three_chunks(dir.path());
        let hold = cache.hold();
        let held: Vec<(Hash, Vec<u8>)> = (0..5)
            .map(|i| {
                let d = data(i);
                (chunk::hash(&d), d)
            })
            .collect();
        cache.admit_batch(&held, Some(&hold)).unwrap();
        for i in 100..110 {
            admit(&cache, i);
        }
        let st = settled(&cache);
        for (h, _) in &held {
            assert!(cache.contains(h), "a held chunk was evicted");
        }
        assert_eq!(st.pinned_entries, 5);
        assert_eq!(st.bytes, 8 * LEN as u64);
    }

    #[test]
    fn pin_replace_unpins() {
        let dir = tempfile::tempdir().unwrap();
        let cache = three_chunks(dir.path());
        let a = admit(&cache, 0);
        cache.pin([a].into_iter().collect());
        for i in 1..4 {
            admit(&cache, i);
        }
        assert!(cache.contains(&a));
        cache.pin(HashSet::new());
        assert_eq!(settled(&cache).pinned_entries, 0);
        for i in 10..13 {
            admit(&cache, i);
        }
        settled(&cache);
        assert!(!cache.contains(&a), "an unpinned chunk is evicted again");

        // A held chunk keeps its place while its hold lives, whatever is
        // pinned, and is evictable once the hold is gone.
        let hold = cache.hold();
        let d = data(20);
        let c = chunk::hash(&d);
        cache.admit_batch(&[(c, d)], Some(&hold)).unwrap();
        cache.pin(HashSet::new());
        for i in 30..35 {
            admit(&cache, i);
        }
        settled(&cache);
        assert!(cache.contains(&c), "a held chunk lost its hold to a pin");
        drop(hold);
        assert_eq!(settled(&cache).pinned_entries, 0);
        for i in 40..43 {
            admit(&cache, i);
        }
        settled(&cache);
        assert!(!cache.contains(&c), "a released chunk is evicted again");
    }

    #[test]
    fn a_hold_takes_chunks_the_cache_had() {
        let dir = tempfile::tempdir().unwrap();
        let cache = three_chunks(dir.path());
        let a = admit(&cache, 0);
        let hold = cache.hold();
        cache.admit_batch(&[(a, data(0))], Some(&hold)).unwrap();
        for i in 1..6 {
            admit(&cache, i);
        }
        let st = settled(&cache);
        assert!(cache.contains(&a));
        assert_eq!(st.pinned_entries, 1);
    }

    /// diskd reads what an evict keeps (the layers it has not pushed)
    /// beside the actor. A seal that commits its layer once that was read,
    /// and drops its hold before the eviction, would lose its chunks to it.
    #[test]
    fn a_hold_that_ends_while_an_evict_reads_what_it_keeps_ends_after_it() {
        let dir = tempfile::tempdir().unwrap();
        let cache = Cache::open(dir.path(), 1 << 30).unwrap();
        let hold = cache.hold();
        let held: Vec<(Hash, Vec<u8>)> = (0..3)
            .map(|i| {
                let d = data(i);
                (chunk::hash(&d), d)
            })
            .collect();
        cache.admit_batch(&held, Some(&hold)).unwrap();
        let other = admit(&cache, 10);

        let st = cache
            .evict_keeping(EvictTarget::All, || {
                drop(hold);
                HashSet::new()
            })
            .unwrap();
        assert_eq!(st.removed_entries, 1);
        assert!(!cache.contains(&other));
        for (h, _) in &held {
            assert!(cache.contains(h), "a chunk held while keep was read went");
        }
        // Then the hold is over.
        assert_eq!(settled(&cache).pinned_entries, 0);
        assert_eq!(cache.evict(EvictTarget::All).unwrap().removed_entries, 3);
    }

    #[test]
    fn evict_all_keeps_pinned() {
        let dir = tempfile::tempdir().unwrap();
        let cache = Cache::open(dir.path(), 1 << 30).unwrap();
        let hs: Vec<Hash> = (0..4).map(|i| admit(&cache, i)).collect();
        cache.pin(hs[..2].iter().copied().collect());
        let freed = cache.evict(EvictTarget::All).unwrap();
        assert_eq!(freed.removed_entries, 2);
        assert_eq!(freed.freed_bytes, 2 * LEN as u64);
        assert!(cache.contains(&hs[0]) && cache.contains(&hs[1]));
        assert!(!cache.contains(&hs[2]) && !cache.contains(&hs[3]));
        let st = settled(&cache);
        assert_eq!(st.entries, 2);
        assert_eq!(st.bytes, 2 * LEN as u64);
        assert_eq!(st.pinned_bytes, 2 * LEN as u64);
    }

    #[test]
    fn admit_of_a_pinned_hash_is_held() {
        let dir = tempfile::tempdir().unwrap();
        let cache = Cache::open(dir.path(), LEN as u64).unwrap();
        let h = chunk::hash(&data(0));
        cache.pin([h].into_iter().collect());
        assert_eq!(settled(&cache).pinned_entries, 0, "not in the cache yet");
        admit(&cache, 0);
        for i in 1..4 {
            admit(&cache, i);
        }
        let st = settled(&cache);
        assert!(cache.contains(&h));
        assert_eq!(st.pinned_entries, 1);
        assert_eq!(st.bytes, 2 * LEN as u64, "the pinned one and the budget's");
    }

    #[test]
    fn remove_of_a_pinned_chunk() {
        let dir = tempfile::tempdir().unwrap();
        let cache = three_chunks(dir.path());
        let a = admit(&cache, 0);
        cache.pin([a].into_iter().collect());
        assert_eq!(settled(&cache).pinned_entries, 1);
        // GC unlinks a chunk, then makes the cache forget it.
        fs::remove_file(cache.chunk_path(&a)).unwrap();
        cache.forget(&a);
        let st = settled(&cache);
        assert_eq!((st.entries, st.bytes, st.pinned_entries), (0, 0, 0));
        // Still pinned: it is held again when it comes back.
        admit(&cache, 0);
        assert_eq!(settled(&cache).pinned_entries, 1);
    }

    /// A chunk of its own for each `i` whose hash's first byte is `byte`.
    fn data_at(byte: u8, from: u32) -> (u32, Hash) {
        (from..)
            .map(|i| (i, chunk::hash(&data(i))))
            .find(|(_, h)| h.as_bytes()[0] == byte)
            .unwrap()
    }

    fn chunk_file(dir: &Path, h: &Hash) -> PathBuf {
        dir.join("cache").join(chunk::cache_rel_path(h))
    }

    #[test]
    fn one_place_keeps_the_layout_of_before() {
        let dir = tempfile::tempdir().unwrap();
        let cache = Cache::open_spread(dir.path(), &[dir.path().to_path_buf()], 1 << 30).unwrap();
        let h = admit(&cache, 1);
        assert!(chunk_file(dir.path(), &h).is_file());
        assert_eq!(cache.dirs().count(), 1);
        assert_eq!(home_of(&h, 1), 0);
    }

    #[test]
    fn chunks_go_where_their_hash_puts_them() {
        let state = tempfile::tempdir().unwrap();
        let (a, b) = (tempfile::tempdir().unwrap(), tempfile::tempdir().unwrap());
        let homes = [a.path().to_path_buf(), b.path().to_path_buf()];
        let cache = Cache::open_spread(state.path(), &homes, 1 << 30).unwrap();
        let (even, _) = data_at(0x10, 0);
        let (odd, _) = data_at(0x11, 0);
        let even = admit(&cache, even);
        let odd = admit(&cache, odd);
        assert!(chunk_file(a.path(), &even).is_file());
        assert!(chunk_file(b.path(), &odd).is_file());
        assert!(!chunk_file(state.path(), &even).exists());
        for h in [even, odd] {
            assert!(cache.contains(&h));
            assert!(cache.open_chunk(&h).is_ok());
        }
        // One budget over both: three chunks' worth keeps the newest three.
        drop(cache);
        let cache = Cache::open_spread(state.path(), &homes, 3 * LEN as u64).unwrap();
        assert_eq!(settled(&cache).entries, 2, "both places' chunks adopted");
        let more: Vec<Hash> = (100..102).map(|i| admit(&cache, i)).collect();
        let st = settled(&cache);
        assert_eq!(st.entries, 3);
        assert!(!cache.contains(&even) || !cache.contains(&odd));
        assert!(more.iter().all(|h| cache.contains(h)));
    }

    #[test]
    fn chunks_are_found_where_they_are_after_the_places_changed() {
        let state = tempfile::tempdir().unwrap();
        let (a, b) = (tempfile::tempdir().unwrap(), tempfile::tempdir().unwrap());
        // Before places: the state directory's own cache.
        let before = Cache::open(state.path(), 1 << 30).unwrap();
        let old: Vec<Hash> = (0..8).map(|i| admit(&before, i)).collect();
        drop(before);
        let homes = [a.path().to_path_buf(), b.path().to_path_buf()];
        let cache = Cache::open_spread(state.path(), &homes, 1 << 30).unwrap();
        assert_eq!(settled(&cache).entries, 8);
        for h in &old {
            assert!(cache.contains(h));
            assert!(cache.open_chunk(h).is_ok());
            assert!(cache.chunk_path(h).starts_with(state.path().join("cache")));
            // Admitted again: found, not written twice.
            cache.admit(h, &[]).unwrap();
            assert!(!chunk_file(a.path(), h).exists() && !chunk_file(b.path(), h).exists());
        }
        // New chunks never go into the state directory's cache.
        let new = admit(&cache, 50);
        assert!(!chunk_file(state.path(), &new).exists());
        // An eviction takes them where they are.
        assert_eq!(cache.evict(EvictTarget::All).unwrap().removed_entries, 9);
        for h in old.iter().chain([&new]) {
            assert!(!cache.contains(h));
        }
        drop(cache);

        // A third place: what the first two hold is found still.
        let c = tempfile::tempdir().unwrap();
        let cache = Cache::open_spread(state.path(), &homes, 1 << 30).unwrap();
        let kept: Vec<Hash> = (200..216).map(|i| admit(&cache, i)).collect();
        drop(cache);
        let homes3 = [homes[0].clone(), homes[1].clone(), c.path().to_path_buf()];
        let cache = Cache::open_spread(state.path(), &homes3, 1 << 30).unwrap();
        // c is not scanned for what a and b hold, but a and b are homes.
        assert_eq!(settled(&cache).entries, 16);
        assert!(kept.iter().all(|h| cache.open_chunk(h).is_ok()));
    }

    #[test]
    fn a_chunk_found_twice_is_kept_once_no_pin_wants_it() {
        let state = tempfile::tempdir().unwrap();
        let a = tempfile::tempdir().unwrap();
        let before = Cache::open(state.path(), 1 << 30).unwrap();
        let h = admit(&before, 3);
        let g = admit(&before, 4);
        drop(before);
        for x in [&h, &g] {
            let home = chunk_file(a.path(), x);
            fs::create_dir_all(home.parent().unwrap()).unwrap();
            fs::write(&home, data(if *x == h { 3 } else { 4 })).unwrap();
        }
        let cache = Cache::open_spread(state.path(), &[a.path().to_path_buf()], 1 << 30).unwrap();
        assert_eq!(settled(&cache).entries, 2, "accounted once");
        // What is pinned is not known yet: both copies stay.
        assert!(chunk_file(state.path(), &h).is_file());
        // The first pin trims the copies of what it does not pin, to the
        // one in the chunk's home.
        cache.pin(HashSet::from([g]));
        settled(&cache);
        assert!(chunk_file(a.path(), &h).is_file(), "kept in its home");
        assert!(!chunk_file(state.path(), &h).exists());
        assert!(chunk_file(a.path(), &g).is_file() && chunk_file(state.path(), &g).is_file());
        cache.pin(HashSet::new());
        settled(&cache);
        assert!(!chunk_file(state.path(), &g).exists());
        assert!(cache.contains(&g));
    }

    fn two_places() -> (tempfile::TempDir, [tempfile::TempDir; 2], Cache) {
        let state = tempfile::tempdir().unwrap();
        let places = [tempfile::tempdir().unwrap(), tempfile::tempdir().unwrap()];
        let homes = [
            places[0].path().to_path_buf(),
            places[1].path().to_path_buf(),
        ];
        let cache = Cache::open_spread(state.path(), &homes, 1 << 30).unwrap();
        (state, places, cache)
    }

    /// A seal's chunks go on the place of its disk, not where their hashes
    /// put them; one the cache has elsewhere is copied there; once the hold
    /// ends and no pin wants them, the copies go (ADR 0074).
    #[test]
    fn held_chunks_go_on_the_place_of_their_hold() {
        let (state, [a, b], cache) = two_places();
        let on_b = cache.place(b.path()).unwrap();
        let (i, even) = data_at(0x10, 0);
        let (j, shared) = data_at(0x12, i + 1);
        // shared is in the cache already, in its home a.
        cache.admit(&shared, &data(j)).unwrap();
        let hold = cache.hold_on(Some(on_b));
        cache
            .admit_batch(&[(even, data(i)), (shared, data(j))], Some(&hold))
            .unwrap();
        assert!(chunk_file(b.path(), &even).is_file(), "on its disk's place");
        assert!(!chunk_file(a.path(), &even).exists(), "not in its home");
        assert!(chunk_file(b.path(), &shared).is_file(), "copied there");
        assert!(chunk_file(a.path(), &shared).is_file());
        assert_eq!(settled(&cache).pinned_entries, 2);
        // Pinned by a disk on a too: on both while pinned.
        cache.pin(HashSet::from([shared]));
        drop(hold);
        settled(&cache);
        assert!(chunk_file(a.path(), &shared).is_file() && chunk_file(b.path(), &shared).is_file());
        assert!(chunk_file(b.path(), &even).is_file(), "one copy: kept");
        // Unpinned: one copy, in its home.
        cache.pin(HashSet::new());
        settled(&cache);
        assert!(chunk_file(a.path(), &shared).is_file());
        assert!(!chunk_file(b.path(), &shared).exists());
        // An eviction takes every copy.
        let on_state = cache.place(state.path()).unwrap();
        let hold = cache.hold_on(Some(on_state));
        cache
            .admit_batch(&[(shared, data(j))], Some(&hold))
            .unwrap();
        assert!(chunk_file(state.path(), &shared).is_file(), "root's place");
        drop(hold);
        assert_eq!(cache.evict(EvictTarget::All).unwrap().removed_entries, 2);
        for dir in [a.path(), b.path(), state.path()] {
            assert!(!chunk_file(dir, &shared).exists());
            assert!(!chunk_file(dir, &even).exists());
        }
        assert_eq!(cache.place(Path::new("/elsewhere")), None);
    }

    /// The chunks a disk pins are copied onto its place, which has them
    /// then, also when the place of their hash goes.
    #[test]
    fn pinned_chunks_are_kept_on_their_disks_place() {
        let (state, [a, b], cache) = two_places();
        let hashes: Vec<Hash> = (0..16).map(|i| admit(&cache, i)).collect();
        let on_a = cache.place(a.path()).unwrap();
        cache.pin(hashes.iter().copied().collect());
        let copied = cache.keep_on(on_a, &hashes).unwrap();
        let on_b_before = hashes
            .iter()
            .filter(|h| chunk_file(b.path(), h).is_file())
            .count();
        assert_eq!(copied, on_b_before, "those b had");
        assert!(copied > 0, "some hash puts its chunk on b");
        assert!(hashes.iter().all(|h| chunk_file(a.path(), h).is_file()));
        assert_eq!(cache.keep_on(on_a, &hashes).unwrap(), 0, "once");
        // b goes: a has them all.
        drop(cache);
        let cache = Cache::open_spread(state.path(), &[a.path().to_path_buf()], 1 << 30).unwrap();
        assert!(hashes.iter().all(|h| cache.open_chunk(h).is_ok()));
    }

    #[test]
    fn a_home_that_fails_leaves_its_chunks_to_another() {
        let state = tempfile::tempdir().unwrap();
        let (a, b) = (tempfile::tempdir().unwrap(), tempfile::tempdir().unwrap());
        let homes = [a.path().to_path_buf(), b.path().to_path_buf()];
        let cache = Cache::open_spread(state.path(), &homes, 1 << 30).unwrap();
        // a's <10>/ cannot be made: a file is in its way, also for root.
        fs::write(a.path().join("cache").join("10"), b"in the way").unwrap();
        let (i, h) = data_at(0x10, 0);
        cache.admit(&h, &data(i)).unwrap();
        assert!(chunk_file(b.path(), &h).is_file());
        assert!(cache.open_chunk(&h).is_ok());
        let (j, g) = data_at(0x10, i + 1);
        cache.admit_batch(&[(g, data(j))], None).unwrap();
        assert!(chunk_file(b.path(), &g).is_file());
        assert_eq!(cache.evict(EvictTarget::All).unwrap().removed_entries, 2);
        assert!(!cache.contains(&h) && !cache.contains(&g));
    }

    /// Two seals of like disks at once admit the same new chunks: each
    /// stages its own file, so that neither renames the other's away.
    #[test]
    fn racing_admitters_of_a_chunk_both_succeed() {
        let dir = tempfile::tempdir().unwrap();
        let cache = Cache::open(dir.path(), 1 << 30).unwrap();
        for round in 0..50u32 {
            let chunks: Vec<(Hash, Vec<u8>)> = (0..8)
                .map(|i| {
                    let d = data(round * 8 + i);
                    (chunk::hash(&d), d)
                })
                .collect();
            let start = std::sync::Barrier::new(4);
            std::thread::scope(|s| {
                for t in 0..4 {
                    let (cache, chunks, start) = (&cache, &chunks, &start);
                    s.spawn(move || {
                        start.wait();
                        if t % 2 == 0 {
                            cache.admit_batch(chunks, None).unwrap();
                        } else {
                            for (h, d) in chunks {
                                cache.admit(h, d).unwrap();
                            }
                        }
                    });
                }
            });
            for (h, d) in &chunks {
                assert_eq!(&fs::read(cache.chunk_path(h)).unwrap(), d);
            }
        }
        assert_eq!(settled(&cache).entries, 50 * 8);
        let staged = fs::read_dir(cache.staging_dir()).unwrap().count();
        assert_eq!(staged, 0, "staging files left");
    }
}
