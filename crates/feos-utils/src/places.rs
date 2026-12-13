// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

//! The node's places (ADR 0074): directories, each on a local disk of its
//! own, that the pods live on. The node's setup writes them into
//! [`PLACES_FILE`] at every start of the node, one per line,
//! `<name> <absolute directory>`, such as
//! `feos-0 /var/lib/feos/local/feos-0`; diskd and feosd read it when they
//! start, and nothing changes it while they run.
//!
//! A node without the file, or with one that names no place, has one
//! place, [`ROOT`]: `/var/lib/feos` itself, the layout from before places.
//! A pod or a disk that names no place is on it. Root is always found by
//! its name, also on a node whose file names other places: the pods of
//! before stay where they are.

use std::collections::HashSet;
use std::io;
use std::path::{Path, PathBuf};

/// The places file, written by the node's setup.
pub const PLACES_FILE: &str = "/var/lib/feos/places";
/// The name of the place that is `/var/lib/feos` itself.
pub const ROOT: &str = "root";
/// The directory of [`ROOT`].
pub const ROOT_DIR: &str = "/var/lib/feos";
/// The longest name a place may have.
const NAME_MAX: usize = 63;

/// A place: a name, stable across the node's boots, and its directory.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Place {
    pub name: String,
    pub dir: PathBuf,
}

impl Place {
    fn root() -> Self {
        Self {
            name: ROOT.to_string(),
            dir: PathBuf::from(ROOT_DIR),
        }
    }

    pub fn is_root(&self) -> bool {
        self.name == ROOT
    }
}

/// The node's places, as its places file names them.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Places {
    /// The places new pods go on: the file's, or root alone.
    places: Vec<Place>,
    root: Place,
}

impl Default for Places {
    fn default() -> Self {
        Self::root_only()
    }
}

impl Places {
    /// The node without places: root alone.
    pub fn root_only() -> Self {
        Self {
            places: vec![Place::root()],
            root: Place::root(),
        }
    }

    /// The places the file at `path` names, and why lines of it were passed
    /// over. A file that is not there names none: root alone. One that is
    /// there and does not read is an error: its places would be lost.
    pub fn load(path: &Path) -> io::Result<(Self, Vec<String>)> {
        match std::fs::read_to_string(path) {
            Ok(text) => Ok(Self::parse(&text)),
            Err(e) if e.kind() == io::ErrorKind::NotFound => Ok((Self::root_only(), Vec::new())),
            Err(e) => Err(io::Error::new(
                e.kind(),
                format!("read {}: {e}", path.display()),
            )),
        }
    }

    /// The places `text` names, one per line, `<name> <absolute
    /// directory>`, and why lines were passed over. Blank lines and lines
    /// that start with `#` are skipped; a line that is not a place (a name
    /// of other characters than `[a-z0-9-]`, `root`, a directory that is
    /// not absolute, more or fewer fields, a name or directory named
    /// before) is passed over with its reason. Its place's pods and disks
    /// are then lost until the file names it again, not gone. Without a
    /// place, root alone.
    pub fn parse(text: &str) -> (Self, Vec<String>) {
        let mut places: Vec<Place> = Vec::new();
        let mut refused = Vec::new();
        let mut names = HashSet::new();
        let mut dirs = HashSet::new();
        for (n, line) in text.lines().enumerate() {
            let line = line.trim();
            if line.is_empty() || line.starts_with('#') {
                continue;
            }
            let fields: Vec<&str> = line.split_whitespace().collect();
            let why = match fields.as_slice() {
                [name, dir] => match check_name(name) {
                    Err(why) => Some(why),
                    Ok(()) if !dir.starts_with('/') => {
                        Some(format!("directory {dir:?} is not absolute"))
                    }
                    Ok(()) if !names.insert(name.to_string()) => {
                        Some(format!("place {name:?} is named before"))
                    }
                    Ok(()) => {
                        let dir = PathBuf::from(dir.trim_end_matches('/'));
                        if dirs.insert(dir.clone()) {
                            places.push(Place {
                                name: name.to_string(),
                                dir,
                            });
                            None
                        } else {
                            Some(format!("directory {} is named before", dir.display()))
                        }
                    }
                },
                _ => Some("not \"<name> <absolute directory>\"".to_string()),
            };
            if let Some(why) = why {
                refused.push(format!("line {}: {why}", n + 1));
            }
        }
        if places.is_empty() {
            return (Self::root_only(), refused);
        }
        places.sort_by(|a, b| a.name.cmp(&b.name));
        (
            Self {
                places,
                root: Place::root(),
            },
            refused,
        )
    }

    /// The places new pods go on, by name.
    pub fn list(&self) -> &[Place] {
        &self.places
    }

    /// The place `name` names: root for `root` and for no name, also when
    /// the file names other places; None for a place the file does not
    /// name.
    pub fn get(&self, name: &str) -> Option<&Place> {
        match name {
            "" | ROOT => Some(&self.root),
            name => self.places.iter().find(|p| p.name == name),
        }
    }

    /// Root, `/var/lib/feos`.
    pub fn root(&self) -> &Place {
        &self.root
    }

    /// Whether root is the only place: the node has no places of its own.
    pub fn is_root_only(&self) -> bool {
        matches!(self.places.as_slice(), [p] if p.is_root())
    }
}

/// The name a place is known by: `root` for no name.
pub fn name_of(name: &str) -> &str {
    if name.is_empty() {
        ROOT
    } else {
        name
    }
}

/// Whether `name` may name a place of the file: `[a-z0-9-]`, 1 to 63 of
/// them, and not `root`.
pub fn check_name(name: &str) -> Result<(), String> {
    if name.is_empty() || name.len() > NAME_MAX {
        return Err(format!("name {name:?} is not 1 to {NAME_MAX} characters"));
    }
    if !name
        .bytes()
        .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-')
    {
        return Err(format!("name {name:?} is not of [a-z0-9-]"));
    }
    if name == ROOT {
        return Err(format!("name {ROOT:?} is /var/lib/feos's"));
    }
    Ok(())
}

/// The size of the filesystem `dir` is on and what of it is free to
/// unprivileged users, in bytes (statvfs(2)).
pub fn space(dir: &Path) -> io::Result<(u64, u64)> {
    let stat = nix::sys::statvfs::statvfs(dir).map_err(io::Error::from)?;
    let fragment = stat.fragment_size();
    Ok((
        stat.blocks().saturating_mul(fragment),
        stat.blocks_available().saturating_mul(fragment),
    ))
}

#[cfg(test)]
mod tests {
    use super::*;

    fn names(places: &Places) -> Vec<&str> {
        places.list().iter().map(|p| p.name.as_str()).collect()
    }

    #[test]
    fn no_file_is_root_alone() {
        let dir = tempfile::tempdir().unwrap();
        let (places, refused) = Places::load(&dir.path().join("places")).unwrap();
        assert!(places.is_root_only());
        assert_eq!(names(&places), ["root"]);
        assert_eq!(places.get("").unwrap().dir, Path::new("/var/lib/feos"));
        assert!(refused.is_empty());
    }

    #[test]
    fn an_empty_file_is_root_alone() {
        for text in ["", "\n\n", "# nothing yet\n"] {
            let (places, refused) = Places::parse(text);
            assert!(places.is_root_only(), "{text:?}");
            assert!(refused.is_empty(), "{text:?}");
        }
    }

    #[test]
    fn a_file_names_its_places_by_name() {
        let text = "feos-1 /var/lib/feos/local/feos-1\nfeos-0 /var/lib/feos/local/feos-0/\n";
        let (places, refused) = Places::parse(text);
        assert!(refused.is_empty(), "{refused:?}");
        assert!(!places.is_root_only());
        assert_eq!(names(&places), ["feos-0", "feos-1"]);
        assert_eq!(
            places.get("feos-0").unwrap().dir,
            Path::new("/var/lib/feos/local/feos-0")
        );
        // Root is still found by its name, for the pods of before.
        assert_eq!(places.get("root").unwrap().dir, Path::new("/var/lib/feos"));
        assert_eq!(places.get("").unwrap().name, "root");
        assert!(places.get("feos-2").is_none());
    }

    #[test]
    fn garbage_lines_are_passed_over_with_their_reason() {
        let text = "\
feos-0 /var/lib/feos/local/feos-0
Feos-1 /var/lib/feos/local/feos-1
feos-2 relative/dir
feos-3
feos-4 /a /b
root /var/lib/feos
feos-0 /var/lib/feos/local/other
feos-5 /var/lib/feos/local/feos-0
\u{0}\u{1}garbage
";
        let (places, refused) = Places::parse(text);
        assert_eq!(names(&places), ["feos-0"]);
        assert_eq!(refused.len(), 8, "{refused:?}");
        assert!(refused[0].starts_with("line 2:"), "{refused:?}");
    }

    #[test]
    fn a_file_of_garbage_alone_is_root_alone() {
        let (places, refused) = Places::parse("what is this\n???\n");
        assert!(places.is_root_only());
        assert_eq!(refused.len(), 2);
    }

    #[test]
    fn a_file_that_does_not_read_is_an_error() {
        let dir = tempfile::tempdir().unwrap();
        // A directory where the file is: read(2) fails with EISDIR.
        assert!(Places::load(dir.path()).is_err());
    }

    #[test]
    fn place_names() {
        assert!(check_name("feos-0").is_ok());
        assert!(check_name("a").is_ok());
        assert!(check_name("").is_err());
        assert!(check_name("root").is_err());
        assert!(check_name("feos_0").is_err());
        assert!(check_name(&"a".repeat(64)).is_err());
        assert_eq!(name_of(""), "root");
        assert_eq!(name_of("feos-0"), "feos-0");
    }

    #[test]
    fn space_of_a_directory() {
        let dir = tempfile::tempdir().unwrap();
        let (total, free) = space(dir.path()).unwrap();
        assert!(total > 0 && free <= total);
    }
}
