// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

//! diskd's places (ADR 0074): where the tops of disks go and where the
//! chunk cache is spread. A place of the node's places file keeps diskd's
//! files in `<directory>/disk/`: the tops in `live/<disk>/`, its share of
//! the cache in `cache/`, beside a `staging/` of its own. Root keeps them
//! in diskd's state directory, as before places. Everything else, the
//! device table, the manifests, the markers, the socket and the lock,
//! stays in the state directory.

use std::path::{Path, PathBuf};

use feos_proto::disk_service as pb;
use feos_utils::places::{Place, Places};
use tracing::warn;

/// A place as diskd has it.
#[derive(Clone, Debug)]
struct DiskPlace {
    place: Place,
    /// Where diskd keeps the place's files; None when the place's
    /// directory is not there, as a disk that is not mounted.
    dir: Option<PathBuf>,
}

/// diskd's places.
#[derive(Clone, Debug)]
pub struct DiskPlaces {
    state_dir: PathBuf,
    /// The places file's places, by name; root alone without them.
    places: Vec<DiskPlace>,
}

impl DiskPlaces {
    /// The places of `places`, on a diskd with its state in `state_dir`.
    /// A place's `disk/` is made in its directory; a place whose directory
    /// is not there is not made, so that nothing is written where its disk
    /// is not mounted: it takes no disks and no chunks, and the disks on it
    /// are lost until it is there again.
    pub fn new(state_dir: &Path, places: &Places) -> Self {
        let places = places
            .list()
            .iter()
            .map(|place| {
                let dir = match place.is_root() {
                    true => Some(state_dir.to_path_buf()),
                    false if place.dir.is_dir() => {
                        let dir = place.dir.join("disk");
                        match std::fs::create_dir_all(&dir) {
                            Ok(()) => Some(dir),
                            Err(e) => {
                                warn!(place = %place.name, dir = %dir.display(), error = %e,
                                    "the place does not take diskd's files");
                                None
                            }
                        }
                    }
                    false => {
                        warn!(place = %place.name, dir = %place.dir.display(),
                            "the place's directory is not there: it takes no disks and no chunks");
                        None
                    }
                };
                DiskPlace {
                    place: place.clone(),
                    dir,
                }
            })
            .collect();
        Self {
            state_dir: state_dir.to_path_buf(),
            places,
        }
    }

    /// The directory the place `name` keeps diskd's files in: the state
    /// directory for root, also when the places file names other places;
    /// Err with why for a place diskd does not have.
    pub fn dir(&self, name: &str) -> Result<PathBuf, String> {
        let name = feos_utils::places::name_of(name);
        match self.places.iter().find(|p| p.place.name == name) {
            Some(DiskPlace { dir: Some(dir), .. }) => Ok(dir.clone()),
            Some(DiskPlace { place, dir: None }) => Err(format!(
                "the directory {} of place {name} is not there",
                place.dir.display()
            )),
            None if name == feos_utils::places::ROOT => Ok(self.state_dir.clone()),
            None => Err(format!("place {name} is not in the places file")),
        }
    }

    /// The directory diskd keeps the files of the place that `path` is on
    /// in: the place whose directory holds it, the deepest one; root's,
    /// the state directory, for a path in `/var/lib/feos` that is on no
    /// place of the file. None for a path elsewhere, or on a place whose
    /// directory is not there.
    pub fn containing(&self, path: &Path) -> Option<PathBuf> {
        let on = self
            .places
            .iter()
            .filter(|p| path.starts_with(&p.place.dir))
            .max_by_key(|p| p.place.dir.as_os_str().len());
        match on {
            Some(p) => p.dir.clone(),
            None if path.starts_with(feos_utils::places::ROOT_DIR) => Some(self.state_dir.clone()),
            None => None,
        }
    }

    /// The places the cache is spread over, in the order the chunks'
    /// hashes select them by: those whose directory is there, by name.
    pub fn cache_homes(&self) -> Vec<PathBuf> {
        self.places.iter().filter_map(|p| p.dir.clone()).collect()
    }

    /// As Stats lists them.
    pub fn listed(&self) -> Vec<pb::DiskPlace> {
        self.places
            .iter()
            .map(|p| pb::DiskPlace {
                name: p.place.name.clone(),
                dir: p.dir.as_ref().unwrap_or(&p.place.dir).display().to_string(),
                cache: p.dir.is_some(),
            })
            .collect()
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn root_is_the_state_directory() {
        let state = tempfile::tempdir().unwrap();
        let places = DiskPlaces::new(state.path(), &Places::root_only());
        assert_eq!(places.dir("").unwrap(), state.path());
        assert_eq!(places.dir("root").unwrap(), state.path());
        assert_eq!(places.cache_homes(), [state.path().to_path_buf()]);
        assert!(places.dir("feos-0").is_err());
    }

    #[test]
    fn a_place_keeps_diskds_files_in_its_disk_directory() {
        let state = tempfile::tempdir().unwrap();
        let (a, b) = (tempfile::tempdir().unwrap(), tempfile::tempdir().unwrap());
        let text = format!(
            "b {}\na {}\nc {}/not-mounted\n",
            b.path().display(),
            a.path().display(),
            a.path().display()
        );
        let (parsed, refused) = Places::parse(&text);
        assert!(refused.is_empty());
        let places = DiskPlaces::new(state.path(), &parsed);
        assert_eq!(places.dir("a").unwrap(), a.path().join("disk"));
        assert!(a.path().join("disk").is_dir());
        // By name: a, then b; c is not there and takes nothing.
        assert_eq!(
            places.cache_homes(),
            [a.path().join("disk"), b.path().join("disk")]
        );
        let e = places.dir("c").unwrap_err();
        assert!(e.contains("not there"), "{e}");
        assert!(!a.path().join("not-mounted").exists(), "nothing is made");
        // Root is the state directory still, for the rows of before.
        assert_eq!(places.dir("root").unwrap(), state.path());
        assert!(places
            .dir("d")
            .unwrap_err()
            .contains("not in the places file"));
        // A file's place: the deepest place it is in.
        let memory = a.path().join("vms/firecracker/p/root/snapshot/memory");
        assert_eq!(places.containing(&memory), Some(a.path().join("disk")));
        assert_eq!(places.containing(&a.path().join("not-mounted/x")), None);
        assert_eq!(
            places.containing(Path::new("/var/lib/feos/vms/firecracker/p/root/memory")),
            Some(state.path().to_path_buf()),
            "root's"
        );
        assert_eq!(places.containing(Path::new("/tmp/memory")), None);
        let listed = places.listed();
        assert_eq!(listed.len(), 3);
        assert!(listed[0].cache && listed[1].cache && !listed[2].cache);
    }
}
