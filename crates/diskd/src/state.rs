// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

//! Device table (`diskd.state`): pod ↔ device rows. Single writer
//! (control plane), atomic commit; the recovery path at startup is the
//! reader.

use std::collections::BTreeMap;
use std::fs;
use std::path::{Path, PathBuf};

use serde::{Deserialize, Serialize};

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct State {
    #[serde(default)]
    pub devices: BTreeMap<String, DeviceRow>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct DeviceRow {
    /// None when the device was created but the id is not yet known, or
    /// after a planned stop.
    pub dev_id: Option<i32>,
    /// Layer ids, L0 first.
    pub chain: Vec<String>,
    pub logical_size: u64,
    pub chunk_size: u32,
    pub has_top: bool,
    /// Number of leading chain entries that are shared/immutable
    /// (flatten-on-seal never merges below this depth; ADR 0011: fixed
    /// chain shape `<shared…, S, top>`). Rows without the field are [L0]
    /// or [L0, S], so the correct default is 1.
    #[serde(default = "default_shared_depth")]
    pub shared_depth: usize,
    /// The place the disk's top is on, by its name in the places file
    /// (ADR 0074). Rows without one, of a diskd before places, are on
    /// root: the state directory.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub place: Option<String>,
}

impl DeviceRow {
    /// The name of the place the row's disk is on.
    pub fn place(&self) -> &str {
        feos_utils::places::name_of(self.place.as_deref().unwrap_or_default())
    }
}

fn default_shared_depth() -> usize {
    1
}

impl State {
    pub fn path(state_dir: &Path) -> PathBuf {
        state_dir.join("diskd.state")
    }

    pub fn load(state_dir: &Path) -> std::io::Result<State> {
        match fs::read(Self::path(state_dir)) {
            Ok(buf) => serde_json::from_slice(&buf)
                .map_err(|e| std::io::Error::new(std::io::ErrorKind::InvalidData, e)),
            Err(e) if e.kind() == std::io::ErrorKind::NotFound => Ok(State::default()),
            Err(e) => Err(e),
        }
    }

    pub fn store(state_dir: &Path, st: &State) -> std::io::Result<()> {
        let p = Self::path(state_dir);
        let tmp = p.with_extension("state.tmp");
        let buf = serde_json::to_vec_pretty(st)
            .map_err(|e| std::io::Error::new(std::io::ErrorKind::InvalidData, e))?;
        fs::write(&tmp, &buf)?;
        fs::File::open(&tmp)?.sync_all()?;
        fs::rename(&tmp, &p)?;
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_row_without_a_place_is_on_root() {
        // A row as a diskd before places stored it.
        let old = r#"{"devices":{"p":{"dev_id":3,"chain":["a"],"logical_size":4096,
            "chunk_size":65536,"has_top":true,"shared_depth":1}}}"#;
        let st: State = serde_json::from_str(old).unwrap();
        let row = &st.devices["p"];
        assert_eq!(row.place, None);
        assert_eq!(row.place(), "root");
        // And it is stored as it was.
        let again = serde_json::to_string(&st).unwrap();
        assert!(!again.contains("place"), "{again}");

        let mut row = row.clone();
        row.place = Some("feos-1".into());
        assert_eq!(row.place(), "feos-1");
        let json = serde_json::to_string(&row).unwrap();
        let back: DeviceRow = serde_json::from_str(&json).unwrap();
        assert_eq!(back.place(), "feos-1");
    }
}
