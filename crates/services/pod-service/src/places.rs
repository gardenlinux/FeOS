// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

//! The node's places as the pods use them (ADR 0074). A pod lives on one
//! place: its disk's top, its volumes' new disks and its microVM's
//! directory, with the memory a suspend writes. feosd picks it when the
//! pod is created, and again when it is restored; the pod keeps it until
//! then, and its record names it. Among the places that are healthy and
//! have their share free, and room above it for the pod's disk if it has
//! a size of its own, the one with the fewest pods, then the one with the
//! most free bytes.
//!
//! A place whose IO fails (not a full one) takes no new pods until feosd
//! starts again; its pods fail as they fail when their disk does.

use std::collections::{HashMap, HashSet};
use std::io::Write as _;
use std::path::{Path, PathBuf};
use std::sync::Mutex;

use feos_utils::places::{self, Place, Places};
use log::{info, warn};
use tonic::Status;

/// The free share a place keeps by default, in percent of its filesystem:
/// one with less takes no new pods.
pub const FREE_PERCENT: u8 = 10;

/// A place as the placement weighs it.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Candidate {
    pub name: String,
    pub total_bytes: u64,
    pub free_bytes: u64,
    pub pods: usize,
    pub healthy: bool,
}

impl Candidate {
    /// What a new pod's disk may take of the place: its free bytes above
    /// the `free_percent` of its filesystem it keeps free. None for a place
    /// below that share, one that is not healthy, and one whose size
    /// statvfs did not tell.
    pub fn room(&self, free_percent: u8) -> Option<u64> {
        if !self.healthy || self.total_bytes == 0 {
            return None;
        }
        let keep = (u128::from(self.total_bytes) * u128::from(free_percent)).div_ceil(100);
        u64::try_from(u128::from(self.free_bytes).checked_sub(keep)?).ok()
    }
}

/// What the node reports of a place.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Report {
    pub name: String,
    pub total_bytes: u64,
    pub free_bytes: u64,
    pub pods: usize,
    pub healthy: bool,
    /// What one new pod may take of it: its room ([`Candidate::room`]); 0
    /// for a place that takes no new pods, root beside places among them.
    /// Root alone keeps no free share: its free bytes.
    pub available_bytes: u64,
}

/// The place a new pod goes on, of `candidates`: among the healthy ones
/// with `free_percent` of their filesystem free and `need` bytes above
/// that, for the pod's disk, the one with the fewest pods, then the one
/// with the most free bytes, then by name. None when no place qualifies.
pub fn choose(candidates: &[Candidate], free_percent: u8, need: u64) -> Option<&Candidate> {
    candidates
        .iter()
        .filter(|c| c.room(free_percent).is_some_and(|room| room >= need))
        .min_by(|a, b| {
            a.pods
                .cmp(&b.pods)
                .then(b.free_bytes.cmp(&a.free_bytes))
                .then(a.name.cmp(&b.name))
        })
}

/// Whether an error's message says that a filesystem's IO failed: EIO or a
/// filesystem that went read-only, not one that is full.
pub fn io_failed(message: &str) -> bool {
    [
        "os error 5)",
        "os error 30)",
        "Input/output error",
        "Read-only file system",
    ]
    .iter()
    .any(|m| message.contains(m))
}

/// The node's places, for the pods.
pub struct PodPlaces {
    places: Places,
    free_percent: u8,
    /// The places whose IO failed, by name: no new pods until feosd starts
    /// again.
    unhealthy: Mutex<HashSet<String>>,
}

impl PodPlaces {
    pub fn new(places: Places, free_percent: u8) -> Self {
        let this = Self {
            places,
            free_percent,
            unhealthy: Mutex::default(),
        };
        for place in this.places.list() {
            if !place.dir.is_dir() {
                this.mark_unhealthy(&place.name, "its directory is not there");
            }
        }
        this
    }

    /// The node with root alone, as before places.
    pub fn root_only() -> Self {
        Self::new(Places::root_only(), FREE_PERCENT)
    }

    /// The places file's places, by name; root alone without them.
    pub fn list(&self) -> &[Place] {
        self.places.list()
    }

    /// The place `name` names (empty: root); None for a place that is not
    /// on the node.
    pub fn get(&self, name: &str) -> Option<&Place> {
        self.places.get(name)
    }

    /// The directory a microVM on place `name` lives in, as its
    /// configuration names it (`VmConfig.place_dir`): empty for root, whose
    /// jails are where they were before places. Err for a place that is not
    /// on the node: the pod on it is lost.
    pub fn vm_dir(&self, name: &str) -> Result<String, Status> {
        match self.get(name) {
            Some(place) if place.is_root() => Ok(String::new()),
            Some(place) => Ok(place.dir.to_string_lossy().into_owned()),
            None => Err(lost(name)),
        }
    }

    /// Whether place `name` takes new pods.
    pub fn healthy(&self, name: &str) -> bool {
        !self
            .unhealthy
            .lock()
            .unwrap_or_else(|e| e.into_inner())
            .contains(places::name_of(name))
    }

    /// Takes place `name` out of the placement until feosd starts again.
    pub fn mark_unhealthy(&self, name: &str, why: &str) {
        let name = places::name_of(name);
        if self
            .unhealthy
            .lock()
            .unwrap_or_else(|e| e.into_inner())
            .insert(name.to_string())
        {
            warn!("Places: Place {name} takes no new pods: {why}");
        }
    }

    /// The places as the placement weighs them, given the pods on each:
    /// the places file's, and root if pods are on it still.
    pub fn candidates(&self, pods: &HashMap<String, usize>) -> Vec<Candidate> {
        let mut places: Vec<&Place> = self.places.list().iter().collect();
        if !self.places.is_root_only() && pods.get(places::ROOT).is_some_and(|n| *n > 0) {
            places.push(self.places.root());
        }
        places
            .into_iter()
            .map(|place| {
                let (total_bytes, free_bytes) = places::space(&place.dir).unwrap_or_default();
                Candidate {
                    name: place.name.clone(),
                    total_bytes,
                    free_bytes,
                    pods: pods.get(&place.name).copied().unwrap_or_default(),
                    healthy: self.healthy(&place.name) && place.dir.is_dir(),
                }
            })
            .collect()
    }

    /// The places as the node reports them, given the pods on each: the
    /// candidates, with what one new pod may take of each.
    pub fn report(&self, pods: &HashMap<String, usize>) -> Vec<Report> {
        self.candidates(pods)
            .into_iter()
            .map(|c| {
                let available_bytes = if self.places.is_root_only() {
                    c.free_bytes
                } else if c.name == places::ROOT {
                    0
                } else {
                    c.room(self.free_percent).unwrap_or_default()
                };
                Report {
                    available_bytes,
                    name: c.name,
                    total_bytes: c.total_bytes,
                    free_bytes: c.free_bytes,
                    pods: c.pods,
                    healthy: c.healthy,
                }
            })
            .collect()
    }

    /// Picks the place of a new pod, given the pods on each place, on the
    /// blocking pool: statvfs(2) and a probe of the place. A place whose
    /// probe fails, but for a full filesystem, is unhealthy from then on,
    /// and the next is taken. Root on a node without places of its own, as
    /// before places: without a free share, a probe or a health of its own.
    /// `need` is the size of the pod's disk if it has one of its own, which
    /// must fit above the place's free share; 0 for a disk of the guest's
    /// size.
    pub fn pick(&self, pods: &HashMap<String, usize>, need: u64) -> Result<String, Status> {
        if self.places.is_root_only() {
            return Ok(places::ROOT.to_string());
        }
        let mut candidates: Vec<Candidate> = self
            .candidates(pods)
            .into_iter()
            // Root takes no new pods on a node with places of its own.
            .filter(|c| self.places.is_root_only() || c.name != places::ROOT)
            .collect();
        loop {
            let Some(chosen) = choose(&candidates, self.free_percent, need).cloned() else {
                return Err(no_room(&candidates, self.free_percent, need));
            };
            let Some(place) = self.get(&chosen.name) else {
                return Err(Status::internal(format!("no place {}", chosen.name)));
            };
            match probe(&place.dir) {
                Ok(()) => return Ok(chosen.name),
                Err(e) if full(&e) => {
                    info!("Places: Place {} is full: {e}", chosen.name);
                }
                Err(e) => self.mark_unhealthy(&chosen.name, &format!("its IO fails: {e}")),
            }
            candidates.retain(|c| c.name != chosen.name);
        }
    }
}

/// A pod's place that is not on the node.
fn lost(name: &str) -> Status {
    Status::data_loss(format!(
        "its place {} is not on this node: the pod is lost",
        places::name_of(name)
    ))
}

/// Why no place takes a new pod.
fn no_room(candidates: &[Candidate], free_percent: u8, need: u64) -> Status {
    if !candidates.iter().any(|c| c.healthy) {
        return Status::unavailable("no place on this node takes pods: their IO failed");
    }
    if need > 0 && candidates.iter().any(|c| c.room(free_percent).is_some()) {
        return Status::resource_exhausted(format!(
            "no place on this node has room for a disk of {} GiB beside the {free_percent}% of its filesystem it keeps free",
            need.div_ceil(1 << 30)
        ));
    }
    Status::resource_exhausted(format!(
        "no place on this node has {free_percent}% of its filesystem free"
    ))
}

/// Writes a byte into a file of the place's directory and removes it: a
/// filesystem whose IO failed refuses it (XFS, once it shut down, with EIO).
fn probe(dir: &Path) -> std::io::Result<()> {
    let path: PathBuf = dir.join(".feos-probe");
    let written = std::fs::File::create(&path).and_then(|mut file| file.write_all(b"\0"));
    let removed = std::fs::remove_file(&path);
    written.and(removed)
}

/// Whether an error is a full filesystem's, which is no failure of its IO.
fn full(e: &std::io::Error) -> bool {
    matches!(e.raw_os_error(), Some(libc::ENOSPC) | Some(libc::EDQUOT))
}

#[cfg(test)]
mod tests {
    use super::*;

    fn c(name: &str, total: u64, free: u64, pods: usize) -> Candidate {
        Candidate {
            name: name.into(),
            total_bytes: total,
            free_bytes: free,
            pods,
            healthy: true,
        }
    }

    fn chosen(candidates: &[Candidate]) -> Option<&str> {
        choose(candidates, 10, 0).map(|c| c.name.as_str())
    }

    #[test]
    fn the_fewest_pods_then_the_most_free() {
        let places = [c("a", 100, 50, 3), c("b", 100, 20, 1), c("c", 100, 90, 2)];
        assert_eq!(chosen(&places), Some("b"));
        let places = [c("a", 100, 50, 1), c("b", 100, 20, 1), c("c", 100, 90, 1)];
        assert_eq!(chosen(&places), Some("c"));
        // A tie of both: by name.
        let places = [c("b", 100, 50, 0), c("a", 100, 50, 0)];
        assert_eq!(chosen(&places), Some("a"));
    }

    #[test]
    fn a_place_without_its_free_share_takes_no_pods() {
        let places = [c("a", 1000, 99, 0), c("b", 1000, 100, 7)];
        assert_eq!(chosen(&places), Some("b"));
        let places = [c("a", 1000, 99, 0)];
        assert_eq!(chosen(&places), None);
        assert_eq!(choose(&places, 0, 0).map(|c| c.name.as_str()), Some("a"));
        // Huge filesystems do not overflow.
        let places = [c("a", u64::MAX, u64::MAX / 2, 0)];
        assert_eq!(chosen(&places), Some("a"));
    }

    /// A disk of its own size goes on a place with room for it above the
    /// free share; the room is what the node reports one pod can get.
    #[test]
    fn a_disk_of_its_own_size_goes_where_it_fits() {
        assert_eq!(c("a", 1000, 99, 0).room(10), None);
        assert_eq!(c("a", 1000, 100, 0).room(10), Some(0));
        assert_eq!(c("a", 1000, 350, 0).room(10), Some(250));
        assert_eq!(
            c("a", 1001, 350, 0).room(10),
            Some(249),
            "the share rounded up"
        );
        assert_eq!(c("a", 0, 0, 0).room(10), None);
        let places = [c("a", 1000, 350, 0), c("b", 1000, 900, 4)];
        let pick = |need| choose(&places, 10, need).map(|c| c.name.as_str());
        assert_eq!(pick(0), Some("a"), "the fewest pods");
        assert_eq!(pick(250), Some("a"));
        assert_eq!(pick(251), Some("b"), "where it fits");
        assert_eq!(pick(800), Some("b"));
        assert_eq!(pick(801), None);
    }

    #[test]
    fn an_unhealthy_place_takes_no_pods() {
        let mut sick = c("a", 100, 90, 0);
        sick.healthy = false;
        let places = [sick.clone(), c("b", 100, 20, 5)];
        assert_eq!(chosen(&places), Some("b"));
        assert_eq!(chosen(&[sick]), None);
        // Nor one whose size statvfs did not tell.
        assert_eq!(chosen(&[c("a", 0, 0, 0)]), None);
    }

    #[test]
    fn io_failures_are_told_from_a_full_disk() {
        assert!(io_failed(
            "diskd: write top.img: Input/output error (os error 5)"
        ));
        assert!(io_failed("mkdir: Read-only file system (os error 30)"));
        assert!(!io_failed("No space left on device (os error 28)"));
        assert!(!io_failed("os error 52)"));
    }

    fn places_in(dirs: &[(&str, &Path)]) -> Places {
        let text: String = dirs
            .iter()
            .map(|(name, dir)| format!("{name} {}\n", dir.display()))
            .collect();
        let (places, refused) = Places::parse(&text);
        assert!(refused.is_empty());
        places
    }

    #[test]
    fn a_pick_spreads_pods_and_passes_over_a_place_that_fails() {
        let (a, b) = (tempfile::tempdir().unwrap(), tempfile::tempdir().unwrap());
        let places = PodPlaces::new(places_in(&[("a", a.path()), ("b", b.path())]), 0);
        let mut pods = HashMap::new();
        let first = places.pick(&pods, 0).unwrap();
        *pods.entry(first.clone()).or_default() += 1;
        let second = places.pick(&pods, 0).unwrap();
        assert_ne!(first, second, "the second pod goes on the other place");
        assert_eq!(places.vm_dir("a").unwrap(), a.path().to_string_lossy());
        assert_eq!(places.vm_dir("root").unwrap(), "");
        assert_eq!(places.vm_dir("").unwrap(), "");
        assert_eq!(
            places.vm_dir("gone").unwrap_err().code(),
            tonic::Code::DataLoss
        );

        // a's probe fails (a directory where its file goes): b, and a is
        // unhealthy from then on.
        std::fs::create_dir(a.path().join(".feos-probe")).unwrap();
        std::fs::write(a.path().join(".feos-probe/x"), b"").unwrap();
        let pods = HashMap::from([("b".to_string(), 5)]);
        assert_eq!(places.pick(&pods, 0).unwrap(), "b");
        assert!(!places.healthy("a"));
        std::fs::remove_dir_all(a.path().join(".feos-probe")).unwrap();
        assert_eq!(
            places.pick(&pods, 0).unwrap(),
            "b",
            "until feosd starts again"
        );
        places.mark_unhealthy("b", "test");
        let e = places.pick(&pods, 0).unwrap_err();
        assert_eq!(e.code(), tonic::Code::Unavailable, "{e}");
    }

    #[test]
    fn root_takes_no_new_pods_beside_places_but_is_reported_with_its_pods() {
        let a = tempfile::tempdir().unwrap();
        let places = PodPlaces::new(places_in(&[("a", a.path())]), 0);
        let pods = HashMap::from([("root".to_string(), 3)]);
        assert_eq!(places.pick(&pods, 0).unwrap(), "a");
        // A disk larger than a's filesystem fits nowhere.
        let e = places.pick(&pods, u64::MAX).unwrap_err();
        assert_eq!(e.code(), tonic::Code::ResourceExhausted, "{e}");
        assert!(e.message().contains("room for a disk"), "{e}");
        // Root is reported, but takes no new pod.
        let report = places.report(&pods);
        assert_eq!(report.len(), 2);
        assert_eq!(report[1].name, "root");
        assert_eq!(report[1].available_bytes, 0);
        assert!(report[0].available_bytes > 0 && report[0].available_bytes <= report[0].free_bytes);
        let names: Vec<String> = places
            .candidates(&pods)
            .into_iter()
            .map(|c| c.name)
            .collect();
        assert_eq!(names, ["a", "root"]);
        let names: Vec<String> = places
            .candidates(&HashMap::new())
            .into_iter()
            .map(|c| c.name)
            .collect();
        assert_eq!(names, ["a"]);
    }

    #[test]
    fn a_place_whose_directory_is_not_there_is_unhealthy() {
        let a = tempfile::tempdir().unwrap();
        let gone = a.path().join("not-mounted");
        let places = PodPlaces::new(places_in(&[("a", a.path()), ("b", &gone)]), 0);
        assert!(!places.healthy("b"));
        assert_eq!(places.pick(&HashMap::new(), 0).unwrap(), "a");
        let report = places.report(&HashMap::new());
        assert_eq!(report[1].name, "b");
        assert_eq!(report[1].available_bytes, 0, "takes no new pods");
    }

    #[test]
    fn root_alone_takes_every_pod() {
        let places = PodPlaces::root_only();
        assert_eq!(places.list().len(), 1);
        assert_eq!(places.vm_dir("").unwrap(), "");
        let pods = HashMap::from([("root".to_string(), 1000)]);
        assert_eq!(places.pick(&pods, u64::MAX).unwrap(), "root");
    }
}
