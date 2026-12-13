// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

//! `diskd prepare`: the node's setup before diskd and feosd start
//! (ADR 0074). It finds the node's local disks, formats the empty ones,
//! mounts them as places under /var/lib/feos/local and writes
//! /var/lib/feos/places (`feos_utils::local_disks`). Under systemd
//! `diskd-prepare.service` runs it, in the feos-node pod its init
//! container (`run prepare`); feos-host-init calls the same function
//! itself. It exits 0 whatever it could take: a node without a local
//! place still works.

use clap::Parser;
use feos_utils::local_disks::{self, Config};

#[derive(Parser, Debug)]
#[command(
    name = "diskd prepare",
    about = "The node's local disks as places for diskd and feosd (ADR 0074)"
)]
struct Args {
    /// Which disks: auto, the local NVMe disks that are empty or FeOS's;
    /// off, none; or devices, comma-separated, which still must be empty
    /// or FeOS's. An empty disk is formatted with mkfs.xfs, labelled
    /// feos-<n>; a disk with anything on it is left alone.
    #[arg(long, env = "LOCAL_DISKS", default_value = "auto")]
    local_disks: Config,
}

/// Runs `diskd prepare` with the arguments after `prepare`.
pub async fn run() -> Result<(), String> {
    let args = Args::parse_from(
        std::iter::once("diskd prepare".into()).chain(std::env::args_os().skip(2)),
    );
    tokio::task::spawn_blocking(move || local_disks::prepare(&args.local_disks))
        .await
        .map_err(|e| e.to_string())?;
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn local_disks_is_auto_by_default() {
        let a = Args::try_parse_from(["diskd prepare"]).unwrap();
        if std::env::var_os("LOCAL_DISKS").is_none() {
            assert_eq!(a.local_disks, Config::Auto);
        }
        let a = Args::try_parse_from(["diskd prepare", "--local-disks", "off"]).unwrap();
        assert_eq!(a.local_disks, Config::Off);
        let a = Args::try_parse_from(["diskd prepare", "--local-disks=/dev/nvme1n1,/dev/nvme2n1"])
            .unwrap();
        assert_eq!(
            a.local_disks,
            Config::Devices(vec!["/dev/nvme1n1".into(), "/dev/nvme2n1".into()])
        );
        assert!(Args::try_parse_from(["diskd prepare", "--local-disks", "nvme1n1"]).is_err());
        assert!(Args::try_parse_from(["diskd prepare", "--nope"]).is_err());
    }
}
