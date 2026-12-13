// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

//! A thread of its own for blocking work that must keep its order, such as
//! the durable writes of records: `fsync(2)` can take seconds while the
//! disk writes back much else, as a snapshot's memory, and must neither
//! block a thread of the async runtime nor run under a lock that a reader
//! takes.
//!
//! [`Writer::keep`] queues changes of files, [`Writer::run`] other work;
//! both return at once, so they may be called under a lock: the jobs run
//! in the order they were queued, which is the order in which the lock saw
//! the changes they keep. The caller awaits the [`Done`] once it let go of
//! the lock. A job whose `Done` was dropped still runs, and its failure is
//! logged.
//!
//! The changes of files queued while the thread was busy are kept
//! together, a group commit: an fsync costs a journal commit of the
//! filesystem, and those that run at once share one, while one after
//! another each waits for its own. Each file that is to be replaced is
//! written beside itself and synced, all of them at once on threads of
//! their own; then each is renamed over its file, or removed, in the order
//! the files were first named; then their directories are synced, once
//! each. A file that several changes name is written once, as the last of
//! them has it. A change is kept once its renames and removals are synced;
//! a file is renamed only for a change whose files were all written, so a
//! change never lands without the files it names before it.

use log::warn;
use std::borrow::Cow;
use std::collections::HashMap;
use std::ffi::OsString;
use std::fs;
use std::future::Future;
use std::io::{self, Write};
use std::panic::{catch_unwind, AssertUnwindSafe};
use std::path::{Path, PathBuf};
use std::pin::Pin;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::mpsc;
use std::sync::{Arc, Mutex, PoisonError};
use std::task::{Context, Poll};
use tokio::sync::oneshot;

/// The jobs taken from the queue at once, at most.
const BATCH: usize = 512;
/// The threads that write and sync the files of a group commit, at most:
/// beyond them, a file waits for one of them.
const THREADS: usize = 64;
/// Their stacks: they make system calls, and the bytes of a file.
const STACK: usize = 256 << 10;

enum Job {
    Run(Box<dyn FnOnce() + Send>),
    Keep(Vec<Change>, oneshot::Sender<io::Result<()>>),
}

/// What a change makes of a file.
pub enum Content {
    /// These bytes.
    Bytes(Vec<u8>),
    /// What this gives when the file is written: a state as it is then,
    /// so that no write puts an older state back.
    Latest(Arc<dyn Fn() -> Vec<u8> + Send + Sync>),
    /// Nothing: the file is removed; one that is not there is fine.
    Removed,
}

/// A change of a file: replaced through `<path>.new`, synced and renamed,
/// or removed.
pub struct Change {
    pub path: PathBuf,
    pub content: Content,
}

impl Change {
    pub fn bytes(path: PathBuf, bytes: Vec<u8>) -> Self {
        Self {
            path,
            content: Content::Bytes(bytes),
        }
    }

    pub fn latest(path: PathBuf, state: Arc<dyn Fn() -> Vec<u8> + Send + Sync>) -> Self {
        Self {
            path,
            content: Content::Latest(state),
        }
    }

    pub fn removed(path: PathBuf) -> Self {
        Self {
            path,
            content: Content::Removed,
        }
    }
}

/// The handle of the thread; it ends once the last handle is gone and its
/// queue is done.
#[derive(Clone)]
pub struct Writer {
    jobs: mpsc::Sender<Job>,
    name: Arc<str>,
}

impl Writer {
    /// Starts the thread `name`.
    pub fn spawn(name: &str) -> io::Result<Self> {
        let (jobs, queue) = mpsc::channel::<Job>();
        let name: Arc<str> = name.into();
        let named = name.clone();
        std::thread::Builder::new()
            .name(name.to_string())
            .spawn(move || {
                while let Ok(first) = queue.recv() {
                    let mut jobs = vec![first];
                    while jobs.len() < BATCH
                        && let Ok(job) = queue.try_recv()
                    {
                        jobs.push(job);
                    }
                    work(jobs, &named);
                }
            })?;
        Ok(Self { jobs, name })
    }

    /// Queues `changes` behind the jobs queued before; never blocks. They
    /// land in their order, with the changes queued meanwhile.
    pub fn keep(&self, changes: Vec<Change>) -> Done<()> {
        let (answer, done) = oneshot::channel();
        match self.jobs.send(Job::Keep(changes, answer)) {
            Ok(()) => Done(Some(done)),
            Err(_) => Done(None),
        }
    }

    /// Queues `job` behind those queued before; never blocks.
    pub fn run<T: Send + 'static>(
        &self,
        job: impl FnOnce() -> io::Result<T> + Send + 'static,
    ) -> Done<T> {
        let (answer, done) = oneshot::channel();
        let name = self.name.clone();
        let queued = self.jobs.send(Job::Run(Box::new(move || {
            let result = catch_unwind(AssertUnwindSafe(job))
                .unwrap_or_else(|_| Err(io::Error::other("the job panicked")));
            if let Err(Err(e)) = answer.send(result) {
                warn!("Writer {name}: {e}");
            }
        })));
        match queued {
            Ok(()) => Done(Some(done)),
            Err(_) => Done(None),
        }
    }
}

/// Runs the jobs taken at once, in their order: the changes of files
/// between two other jobs together.
fn work(jobs: Vec<Job>, name: &str) {
    let mut keeps = Vec::new();
    for job in jobs {
        match job {
            Job::Keep(changes, answer) => keeps.push((changes, answer)),
            Job::Run(job) => {
                keep_together(std::mem::take(&mut keeps), name);
                job();
            }
        }
    }
    keep_together(keeps, name);
}

/// Why a file failed, for each change that names it.
type Failure = (io::ErrorKind, String);

fn failure(path: &Path, e: &io::Error) -> Failure {
    (e.kind(), format!("{}: {e}", path.display()))
}

/// A file of a group commit: what the last change that names it makes of
/// it, the changes that name it, and why it failed.
struct File {
    path: PathBuf,
    content: Content,
    named_by: Vec<usize>,
    failed: Option<Failure>,
}

/// Keeps the changes `keeps` together (see the module's documentation)
/// and answers each.
fn keep_together(keeps: Vec<(Vec<Change>, oneshot::Sender<io::Result<()>>)>, name: &str) {
    if keeps.is_empty() {
        return;
    }
    // The files in the order they are first named.
    let mut files: Vec<File> = Vec::new();
    let mut index: HashMap<PathBuf, usize> = HashMap::new();
    let mut names: Vec<Vec<usize>> = Vec::with_capacity(keeps.len());
    let mut answers = Vec::with_capacity(keeps.len());
    for (change, (changes, answer)) in keeps.into_iter().enumerate() {
        let mut named = Vec::with_capacity(changes.len());
        for Change { path, content } in changes {
            let i = match index.get(&path) {
                Some(i) => *i,
                None => {
                    index.insert(path.clone(), files.len());
                    files.push(File {
                        path,
                        content: Content::Removed,
                        named_by: Vec::new(),
                        failed: None,
                    });
                    files.len() - 1
                }
            };
            files[i].content = content;
            if files[i].named_by.last() != Some(&change) {
                files[i].named_by.push(change);
            }
            named.push(i);
        }
        names.push(named);
        answers.push(answer);
    }
    let written = write_synced(&files);
    for (file, failed) in files.iter_mut().zip(written) {
        file.failed = failed;
    }
    // The changes whose files were all written, and then renamed.
    let mut whole: Vec<bool> = names
        .iter()
        .map(|named| named.iter().all(|i| files[*i].failed.is_none()))
        .collect();
    let mut dirs: Vec<PathBuf> = Vec::new();
    for file in &mut files {
        if !file.named_by.iter().any(|change| whole[*change]) {
            continue;
        }
        let done = match file.content {
            Content::Removed => match fs::remove_file(&file.path) {
                Err(e) if e.kind() != io::ErrorKind::NotFound => Err(e),
                _ => Ok(()),
            },
            _ => fs::rename(temporary(&file.path), &file.path),
        };
        match done {
            Ok(()) => {
                let dir = parent(&file.path);
                if !dirs.iter().any(|known| known == dir) {
                    dirs.push(dir.to_path_buf());
                }
            }
            Err(e) => {
                file.failed = Some(failure(&file.path, &e));
                for change in &file.named_by {
                    whole[*change] = false;
                }
            }
        }
    }
    let synced: Vec<(PathBuf, Option<Failure>)> = dirs
        .into_iter()
        .map(|dir| {
            let failed = fs::File::open(&dir)
                .and_then(|dir| dir.sync_all())
                .err()
                .map(|e| failure(&dir, &e));
            (dir, failed)
        })
        .collect();
    for (named, answer) in names.iter().zip(answers) {
        let failed = named
            .iter()
            .find_map(|i| files[*i].failed.clone())
            .or_else(|| {
                named.iter().find_map(|i| {
                    let dir = parent(&files[*i].path);
                    synced
                        .iter()
                        .find(|(synced, _)| synced == dir)
                        .and_then(|(_, failed)| failed.clone())
                })
            });
        let result = match failed {
            None => Ok(()),
            Some((kind, message)) => Err(io::Error::new(kind, message)),
        };
        if let Err(Err(e)) = answer.send(result) {
            warn!("Writer {name}: {e}");
        }
    }
}

/// Writes each file that is to be replaced beside itself and syncs it, all
/// at once on threads of their own, [`THREADS`] at most: the filesystem
/// commits the files synced at once together. Why each failed, if it did.
fn write_synced(files: &[File]) -> Vec<Option<Failure>> {
    let written: Vec<usize> = (0..files.len())
        .filter(|i| !matches!(files[*i].content, Content::Removed))
        .collect();
    let failed = Mutex::new(vec![None; files.len()]);
    let next = AtomicUsize::new(0);
    let write = || {
        while let Some(&i) = written.get(next.fetch_add(1, Ordering::Relaxed)) {
            let file = &files[i];
            let result = catch_unwind(AssertUnwindSafe(|| write_one(file)))
                .unwrap_or_else(|_| Err(io::Error::other("its write panicked")));
            if let Err(e) = result {
                failed.lock().unwrap_or_else(PoisonError::into_inner)[i] =
                    Some(failure(&file.path, &e));
            }
        }
    };
    std::thread::scope(|scope| {
        for _ in 1..written.len().min(THREADS) {
            // One that does not start leaves its files to the others.
            let _ = std::thread::Builder::new()
                .stack_size(STACK)
                .spawn_scoped(scope, write);
        }
        write();
    });
    failed.into_inner().unwrap_or_else(PoisonError::into_inner)
}

fn write_one(file: &File) -> io::Result<()> {
    let bytes = match &file.content {
        Content::Bytes(bytes) => Cow::Borrowed(bytes),
        Content::Latest(state) => Cow::Owned(state()),
        Content::Removed => return Ok(()),
    };
    let mut written = fs::File::create(temporary(&file.path))?;
    written.write_all(&bytes)?;
    written.sync_all()
}

/// Where a file is written before it is renamed over `path`.
fn temporary(path: &Path) -> PathBuf {
    let mut name = OsString::from(path.as_os_str());
    name.push(".new");
    PathBuf::from(name)
}

fn parent(path: &Path) -> &Path {
    match path.parent() {
        Some(dir) if !dir.as_os_str().is_empty() => dir,
        _ => Path::new("."),
    }
}

/// The answer of a job: a future, or [`Done::wait`] off the runtime.
pub struct Done<T>(Option<oneshot::Receiver<io::Result<T>>>);

fn gone() -> io::Error {
    io::Error::other("the writer's thread is gone")
}

impl<T> Done<T> {
    /// Waits for the job, blocking the thread: for a caller that is not on
    /// the async runtime.
    pub fn wait(self) -> io::Result<T> {
        match self.0 {
            Some(done) => done.blocking_recv().unwrap_or_else(|_| Err(gone())),
            None => Err(gone()),
        }
    }
}

impl<T> Future for Done<T> {
    type Output = io::Result<T>;

    fn poll(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<io::Result<T>> {
        match self.0.as_mut() {
            Some(done) => Pin::new(done)
                .poll(cx)
                .map(|answer| answer.unwrap_or_else(|_| Err(gone()))),
            None => Poll::Ready(Err(gone())),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::Mutex;
    use std::time::Duration;

    #[tokio::test]
    async fn jobs_run_in_their_order_and_their_callers_go_on() {
        let writer = Writer::spawn("test-writer").unwrap();
        let (release, held) = std::sync::mpsc::channel::<()>();
        let order = Arc::new(Mutex::new(Vec::new()));
        let first = {
            let order = order.clone();
            writer.run(move || {
                held.recv_timeout(Duration::from_secs(5)).ok();
                order.lock().unwrap().push(1);
                Ok(1)
            })
        };
        let second = {
            let order = order.clone();
            writer.run(move || {
                order.lock().unwrap().push(2);
                Ok(2)
            })
        };
        // Queued while the first job holds the thread: nothing ran yet.
        assert!(order.lock().unwrap().is_empty());
        release.send(()).unwrap();
        assert_eq!(second.await.unwrap(), 2);
        assert_eq!(first.await.unwrap(), 1);
        assert_eq!(*order.lock().unwrap(), [1, 2]);
    }

    /// Holds the writer's thread until the sender is dropped or sends.
    fn hold(writer: &Writer) -> std::sync::mpsc::Sender<()> {
        let (release, held) = std::sync::mpsc::channel::<()>();
        drop(writer.run(move || {
            let _ = held.recv_timeout(Duration::from_secs(5));
            Ok(())
        }));
        release
    }

    #[test]
    fn changes_queued_meanwhile_land_together_in_their_order() {
        let dir = tempfile::tempdir().unwrap();
        let path = |name: &str| dir.path().join(name);
        std::fs::write(path("gone"), b"old").unwrap();
        let writer = Writer::spawn("test-writer").unwrap();
        let release = hold(&writer);
        let first = writer.keep(vec![
            Change::bytes(path("a"), b"a1".to_vec()),
            Change::bytes(path("b"), b"b1".to_vec()),
        ]);
        let second = writer.keep(vec![Change::bytes(path("a"), b"a2".to_vec())]);
        let third = writer.keep(vec![
            Change::removed(path("gone")),
            Change::removed(path("never")),
        ]);
        let fourth = writer.keep(vec![Change::bytes(path("gone"), b"back".to_vec())]);
        assert!(!path("a").exists(), "written while the thread was held");
        release.send(()).unwrap();
        for done in [first, second, third, fourth] {
            done.wait().unwrap();
        }
        // Each file as the last change that names it has it.
        assert_eq!(std::fs::read(path("a")).unwrap(), b"a2");
        assert_eq!(std::fs::read(path("b")).unwrap(), b"b1");
        assert_eq!(std::fs::read(path("gone")).unwrap(), b"back");
        let mut left: Vec<String> = std::fs::read_dir(dir.path())
            .unwrap()
            .map(|entry| entry.unwrap().file_name().to_string_lossy().into_owned())
            .collect();
        left.sort();
        assert_eq!(left, ["a", "b", "gone"], "no file was left beside");
    }

    #[test]
    fn a_change_whose_files_are_not_all_written_renames_none_of_them() {
        let dir = tempfile::tempdir().unwrap();
        let path = |name: &str| dir.path().join(name);
        let writer = Writer::spawn("test-writer").unwrap();
        let release = hold(&writer);
        let broken = writer.keep(vec![
            Change::bytes(path("first"), b"1".to_vec()),
            Change::bytes(path("no-dir/second"), b"2".to_vec()),
        ]);
        let shared = writer.keep(vec![
            Change::bytes(path("shared"), b"s".to_vec()),
            Change::bytes(path("no-dir/third"), b"3".to_vec()),
        ]);
        let whole = writer.keep(vec![Change::bytes(path("shared"), b"s".to_vec())]);
        release.send(()).unwrap();
        let e = broken.wait().unwrap_err();
        assert!(e.to_string().contains("no-dir/second"), "{e}");
        assert!(
            !path("first").exists(),
            "renamed without the file it came with"
        );
        assert!(shared.wait().is_err());
        // Renamed for the change that has all its files.
        whole.wait().unwrap();
        assert_eq!(std::fs::read(path("shared")).unwrap(), b"s");
    }

    #[test]
    fn a_state_is_written_as_it_is_when_its_write_runs() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("state");
        let state = Arc::new(Mutex::new(1));
        let latest: Arc<dyn Fn() -> Vec<u8> + Send + Sync> = {
            let state = state.clone();
            Arc::new(move || state.lock().unwrap().to_string().into_bytes())
        };
        let writer = Writer::spawn("test-writer").unwrap();
        let release = hold(&writer);
        let early = writer.keep(vec![Change::latest(path.clone(), latest.clone())]);
        *state.lock().unwrap() = 2;
        drop(release);
        early.wait().unwrap();
        assert_eq!(std::fs::read(&path).unwrap(), b"2");
        // A write that panics fails, and the thread goes on.
        let panics: Arc<dyn Fn() -> Vec<u8> + Send + Sync> = Arc::new(|| panic!("no"));
        let failed = writer
            .keep(vec![Change::latest(path.clone(), panics)])
            .wait();
        assert!(failed.unwrap_err().to_string().contains("panicked"));
        *state.lock().unwrap() = 3;
        writer
            .keep(vec![Change::latest(path.clone(), latest)])
            .wait()
            .unwrap();
        assert_eq!(std::fs::read(&path).unwrap(), b"3");
    }

    #[test]
    fn a_job_that_panics_fails_and_the_thread_goes_on() {
        let writer = Writer::spawn("test-writer").unwrap();
        let failed = writer.run(|| -> io::Result<()> { panic!("no") }).wait();
        assert!(failed.unwrap_err().to_string().contains("panicked"));
        assert_eq!(writer.run(|| Ok(7)).wait().unwrap(), 7);
        // A dropped answer: the job runs all the same.
        drop(writer.run(|| -> io::Result<()> { Err(io::Error::other("logged")) }));
        assert_eq!(writer.run(|| Ok(8)).wait().unwrap(), 8);
    }
}
