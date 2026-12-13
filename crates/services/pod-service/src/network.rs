// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

//! The pods' network (ADR 0010, 0012, 0013). Each pod has an IPv6 address
//! of the node's prefix, its address on the network, and an IPv4 address
//! of the node's link-local range for leaving through masquerade. Both are
//! routed to its TAP device, a link of its own between the node and the
//! pod, on which the node is `fe80::1` and answers ARP for `169.254.0.1`
//! by proxy. Names go through feosd's resolver, which answers those of the
//! pods' name tables itself; the pods' security groups become nftables
//! rules; a pod whose egress is restricted by name (ADR 0034, revised)
//! sends to the addresses its resolver admitted, in timed sets that live
//! in memory and the kernel alone; and their traffic becomes records.
//! Where the network routes the node no prefix, the node's prefix is a
//! /96 of the cluster's mesh (ADR 0017), which the control plane gives it,
//! maybe after feosd started: the network comes up then.

mod addresses;
mod devices;
mod mesh;
mod rules;

pub use mesh::PORT as MESH_PORT;
pub use mesh::{Assignment, Config as MeshConfig, DEVICE as MESH_DEVICE, MTU as MESH_MTU};
pub use rules::{HTTP_PORTS, OTLP_PORTS, TABLE};

use addresses::{Ipv4Addresses, Ipv6Addresses};
use devices::PodLink;
use dns_service::{Egress, HttpNames, Resolver};
use feos_proto::network_service::{
    traffic_record, Mesh as MeshInfo, PutMeshPeersRequest, SecurityGroup, TrafficRecord,
    UpdateMeshPeersRequest,
};
use feos_proto::pod_service::{PodInfo, PodNetwork, PodSpec};
use feos_utils::listen_fds;
use feos_utils::nft::{self, Edit, ElementOp, Family, Table};
use feos_utils::writer::Change;
use log::{debug, error, info, warn};
use mesh::Mesh;
use network_service::{
    compile, delta, Delta, NameTables, PodsChange, Policy, Prefix, SecurityGroups,
};
use rtnetlink::Handle;
use std::collections::{BTreeMap, BTreeSet, HashMap, HashSet};
use std::io;
use std::net::{IpAddr, Ipv4Addr, Ipv6Addr, SocketAddr};
use std::os::fd::{AsFd, OwnedFd};
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::sync::{Arc, Mutex, MutexGuard, OnceLock, PoisonError, RwLock};
use std::time::{Duration, Instant, SystemTime};
use tokio::net::{TcpListener, UdpSocket};
use tokio::sync::{broadcast, watch};
use tonic::Status;
use traffic_service::Collector;

/// The node's address on every pod's TAP device: the pods' IPv6 gateway.
pub const GATEWAY: Ipv6Addr = Ipv6Addr::new(0xfe80, 0, 0, 0, 0, 0, 0, 1);
/// The pods' IPv4 gateway, on their link although outside their /32. The
/// node answers ARP for it on every TAP device by proxy and never holds
/// it: where it is the gateway of the node's own network, as in some
/// clouds, the node would lose its own.
pub const GATEWAY4: Ipv4Addr = Ipv4Addr::new(169, 254, 0, 1);
/// The pods' IPv4 addresses by default (`--pod-ipv4-range`): 4096, of
/// which the first and the last are left out.
pub const POD_IPV4_RANGE: (Ipv4Addr, u8) = (Ipv4Addr::new(169, 254, 16, 0), 20);
/// The node's address for its pods' spans by default (`--otlp-address`,
/// docs/architecture/traces.md).
pub const OTLP_ADDRESS: Ipv4Addr = Ipv4Addr::new(169, 254, 169, 1);
/// The metadata service's address in many clouds, which the node does not
/// take for its own.
const METADATA: Ipv4Addr = Ipv4Addr::new(169, 254, 169, 254);
/// The device that holds the resolver's address, and OTLP's.
pub const DNS_DEVICE: &str = "feos-dns";
/// The node's default upstream resolvers: Google's and Cloudflare's.
pub const DNS_UPSTREAMS: [&str; 4] = [
    "2001:4860:4860::8888",
    "2606:4700:4700::1111",
    "8.8.8.8",
    "1.1.1.1",
];
/// Records kept for the calls of the traffic API that fall behind.
pub const RECORDS: usize = 4096;
/// The bridge of the first version of the network, with IPv4 on it.
const OLD_BRIDGE: &str = "feos-pods";
/// The NAT64 version's translator: its device, with its routes and its
/// program, the maps it pinned, and the counter of its IPv4 pool in the
/// pods' directory.
const OLD_NAT64_DEVICE: &str = "feos-nat64";
const OLD_NAT64_PINS: &str = "/sys/fs/bpf/feos/nat64";
const OLD_NAT64_COUNTER: &str = "next-address";
/// How often the network's setup is tried, and how long apart.
const SET_UP_ATTEMPTS: u32 = 3;
const SET_UP_PAUSE: Duration = Duration::from_secs(1);
const DNS_PORT: u16 = 53;
/// An address the resolver admits again is written again once its time
/// grows by this much: an application that asks every second costs a
/// write every few seconds, not two a second.
const ADMIT_AGAIN: Duration = Duration::from_secs(10);
/// The addresses a pod restricted by name has admitted at most.
const MAX_ADMITTED: usize = 4096;

/// How the node builds the pods' network: feosd's flags.
#[derive(Clone, Debug, PartialEq)]
pub struct Config {
    /// The prefix the network routes to the node (`--pod-prefix`).
    /// Without it or a mesh, pods with a network fail.
    pub pod_prefix: Option<(Ipv6Addr, u8)>,
    /// The cluster's mesh, whose /96 is the node's prefix when it has no
    /// `--pod-prefix`: with a control plane.
    pub mesh: Option<MeshConfig>,
    /// The pods' IPv4 addresses, a /32 of it each (`--pod-ipv4-range`).
    pub pod_ipv4_range: (Ipv4Addr, u8),
    /// The resolver's address on every node (`--dns-address`).
    pub dns_address: Ipv4Addr,
    /// Where pods send their spans, on every node (`--otlp-address`).
    pub otlp_address: Ipv4Addr,
    /// The upstreams of pods that name none (`--dns-upstream`).
    pub dns_upstreams: Vec<IpAddr>,
    /// What no pod reaches (`--deny-prefix`), of either family.
    pub deny_prefixes: Vec<Prefix>,
}

impl Default for Config {
    fn default() -> Self {
        Self {
            pod_prefix: None,
            mesh: None,
            pod_ipv4_range: POD_IPV4_RANGE,
            dns_address: dns_service::ADDRESS,
            otlp_address: OTLP_ADDRESS,
            dns_upstreams: DNS_UPSTREAMS
                .iter()
                .filter_map(|address| address.parse().ok())
                .collect(),
            deny_prefixes: Vec::new(),
        }
    }
}

impl Config {
    /// Checks what the flags say together: the node holds the resolver's
    /// address and OTLP's, so each must be one of a host and neither the
    /// pods' gateway nor in their range; OTLP's is neither the resolver's
    /// nor a metadata service's nor denied; and the range must not hold
    /// the gateway.
    pub fn check(&self) -> Result<(), String> {
        let (dns, otlp) = (self.dns_address, self.otlp_address);
        for (what, address) in [("DNS", dns), ("OTLP", otlp)] {
            if address.is_unspecified()
                || address.is_loopback()
                || address.is_multicast()
                || address.is_broadcast()
            {
                return Err(format!(
                    "the {what} address {address} is not one a host has"
                ));
            }
            if address == GATEWAY4 {
                return Err(format!(
                    "the {what} address {address} is the pods' gateway, which the node must not hold"
                ));
            }
        }
        if otlp == dns {
            return Err(format!("the OTLP address {otlp} is the DNS address"));
        }
        if otlp == METADATA {
            return Err(format!(
                "the OTLP address {otlp} is a metadata service's in many clouds"
            ));
        }
        let host = Prefix::V4(otlp, 32);
        if let Some(denied) = self
            .deny_prefixes
            .iter()
            .find(|denied| denied.contains(&host))
        {
            return Err(format!(
                "the OTLP address {otlp} is in the denied prefix {denied}"
            ));
        }
        let (range, len) = self.pod_ipv4_range;
        let range = Prefix::V4(range, len);
        for (what, address) in [
            ("the DNS address", dns),
            ("the OTLP address", otlp),
            ("the pods' gateway", GATEWAY4),
        ] {
            if range.contains(&Prefix::V4(address, 32)) {
                return Err(format!(
                    "the pods' IPv4 range {range} holds {what} {address}"
                ));
            }
        }
        Ok(())
    }
}

/// `--pod-prefix`: an IPv6 prefix with room for pods.
pub fn parse_pod_prefix(s: &str) -> Result<(Ipv6Addr, u8), String> {
    match s.parse::<Prefix>()? {
        Prefix::V6(address, len) if (1..=120).contains(&len) => Ok((address, len)),
        Prefix::V6(..) => Err(format!("pod prefix {s}: from /1 to /120")),
        Prefix::V4(..) => Err(format!(
            "pod prefix {s}: an IPv6 prefix; the pods' IPv4 range is --pod-ipv4-range"
        )),
    }
}

/// `--pod-ipv4-range`: an IPv4 prefix with room for pods besides its first
/// and last address.
pub fn parse_pod_ipv4_range(s: &str) -> Result<(Ipv4Addr, u8), String> {
    match s.parse::<Prefix>()? {
        Prefix::V4(address, len) if (1..=30).contains(&len) => Ok((address, len)),
        Prefix::V4(..) => Err(format!("pods' IPv4 range {s}: from /1 to /30")),
        Prefix::V6(..) => Err(format!("pods' IPv4 range {s}: an IPv4 prefix")),
    }
}

/// The unique local addresses (RFC 4193), which no network routes to the
/// internet.
pub const ULA: (Ipv6Addr, u8) = (Ipv6Addr::new(0xfc00, 0, 0, 0, 0, 0, 0, 0), 7);

/// A pod's place on the network, for its microVM.
#[derive(Clone, Debug, PartialEq)]
pub struct Attachment {
    pub tap: String,
    pub mac: [u8; 6],
    pub ipv6: Ipv6Addr,
    pub ipv4: Ipv4Addr,
    /// The resolver.
    pub dns: Ipv4Addr,
    /// The routes that replace the pod's default route over IPv6: none
    /// for a global address, one for the ULAs over `fe80::1` for a ULA
    /// (ADR 0017).
    pub routes: Vec<PodRoute>,
}

/// A route of a pod's, via a gateway on its link.
#[derive(Clone, Debug, PartialEq)]
pub struct PodRoute {
    pub destination: Prefix,
    pub gateway: IpAddr,
    /// 0 is the link's.
    pub mtu: u32,
}

/// The routes of a pod with `address` instead of its default route over
/// IPv6: a ULA has no route to the internet, so that a pod with one, given
/// none, takes IPv4 there at once (RFC 6724, rule 1). `mtu` is that of the
/// node's way to the other ULAs, 0 for the link's.
pub fn routes(address: Ipv6Addr, mtu: u32) -> Vec<PodRoute> {
    let (ula, len) = ULA;
    if !Prefix::V6(ula, len).contains(&Prefix::V6(address, 128)) {
        return Vec::new();
    }
    vec![PodRoute {
        destination: Prefix::V6(ula, len),
        gateway: IpAddr::V6(GATEWAY),
        mtu,
    }]
}

/// The pod's TAP device and its guest's MAC address, by its ID: `pod-<ID>`
/// for a short ID, `pod-` and the first 8 hex digits for a UUID
/// (ADR 0019).
pub use feos_utils::pod_id::{mac, tap_name};

pub fn mac_string(mac: [u8; 6]) -> String {
    mac.iter()
        .map(|byte| format!("{byte:02x}"))
        .collect::<Vec<_>>()
        .join(":")
}

/// Whether the pod has a network: unless its spec says none.
fn has_network(info: &PodInfo) -> bool {
    info.spec.as_ref().is_some_and(crate::spec::has_network)
}

/// The addresses the other pods hold, which a new pod's must not be
/// ([`taken`], [`Network::hand_out`]).
pub struct Taken {
    ipv6: HashSet<Ipv6Addr>,
    ipv4: HashSet<Ipv4Addr>,
}

/// The addresses that `pods`, the others, hold, read where they are: no
/// pod's record is copied and nothing is allocated for a pod, so that a
/// caller may read them under the pods' lock, in its one look at them,
/// however many pods there are and however busy the allocator is. An
/// error if one of them has the TAP device the pod `pod_id` would get.
pub fn taken<'a>(pods: impl Iterator<Item = &'a PodInfo>, pod_id: &str) -> Result<Taken, Status> {
    let pods = pods.filter(|pod| has_network(pod));
    let room = pods.size_hint().1.unwrap_or_default();
    let mut taken = Taken {
        ipv6: HashSet::with_capacity(room),
        ipv4: HashSet::with_capacity(room),
    };
    for pod in pods {
        if feos_utils::pod_id::same_tap(&pod.pod_id, pod_id) {
            return Err(Status::already_exists(format!(
                "pod {} has the TAP device {} already: the first 8 digits of a pod's ID tell it",
                pod.pod_id,
                tap_name(pod_id)
            )));
        }
        taken.ipv6.extend(pod.ipv6_address.parse::<Ipv6Addr>());
        taken.ipv4.extend(pod.ipv4_address.parse::<Ipv4Addr>());
    }
    Ok(taken)
}

/// What [`Network::allocate`] and [`Network::apply`] read of a pod's
/// record: its ID, its addresses and its spec's network. A copy of it,
/// rather than of the whole record, is what `apply` is given of every
/// pod, which is made under the pods' lock; the picks under `records`
/// read the records where they are ([`taken`]).
pub fn view(info: &PodInfo) -> PodInfo {
    PodInfo {
        pod_id: info.pod_id.clone(),
        spec: info.spec.as_ref().map(|spec| PodSpec {
            network: spec.network.clone(),
            ..Default::default()
        }),
        ipv4_address: info.ipv4_address.clone(),
        ipv6_address: info.ipv6_address.clone(),
        ..Default::default()
    }
}

/// The names of the pod's HTTP bindings, as its resolver answers them
/// (ADR 0028).
fn http_names(info: &PodInfo) -> HttpNames {
    info.spec
        .as_ref()
        .and_then(|spec| spec.http_bindings.as_ref())
        .map(|bindings| HttpNames {
            names: bindings.names.clone(),
            hosts: bindings.intercept_hosts.clone(),
        })
        .unwrap_or_default()
}

fn pod_network(info: &PodInfo) -> PodNetwork {
    info.spec
        .as_ref()
        .and_then(|spec| spec.network.clone())
        .unwrap_or_default()
}

/// The upstream names the pod's resolver answers (ADR 0034, revised).
fn egress(network: &PodNetwork) -> Egress {
    match network.restrict_egress_names {
        true => Egress::Names(network.egress_domains.clone()),
        false => Egress::Any,
    }
}

/// The addresses the resolver admitted to pods restricted by name (ADR
/// 0034, revised), by TAP, each until when: what their timed sets hold.
/// They live in memory alone: a restart of feosd starts with empty sets,
/// which the next answers fill. A pod's sets are written with what has
/// time left whenever the table writes them.
#[derive(Debug, Default)]
struct Admitted {
    pods: HashMap<String, HashMap<IpAddr, Instant>>,
    /// The pods that reached [`MAX_ADMITTED`], logged once.
    full: HashSet<String>,
    /// Moves with every address admitted and every pod forgotten: a write
    /// of the table that read the sets finds whether they changed since.
    changes: u64,
    /// The socket their writes go on, kept open (`nft::Socket`).
    socket: Option<nft::Socket>,
}

impl Admitted {
    /// Takes `addresses` for the pod at `tap`, each for its timeout from
    /// `now`. Returns those to write: new ones, and those whose time grows
    /// by [`ADMIT_AGAIN`] or more.
    fn admit(
        &mut self,
        tap: &str,
        addresses: &[(IpAddr, Duration)],
        now: Instant,
    ) -> Vec<(IpAddr, Duration)> {
        let pod = self.pods.entry(tap.to_string()).or_default();
        pod.retain(|_, until| *until > now);
        let mut fresh = Vec::new();
        for &(address, timeout) in addresses {
            let until = now + timeout;
            match pod.get(&address) {
                Some(old) if *old + ADMIT_AGAIN > until => continue,
                Some(_) => {}
                None if pod.len() >= MAX_ADMITTED => {
                    if self.full.insert(tap.to_string()) {
                        warn!(
                            "Network: The pod at {tap} has {MAX_ADMITTED} addresses of its \
                             egress names, and is admitted no more until they time out"
                        );
                    }
                    continue;
                }
                None => {}
            }
            pod.insert(address, until);
            fresh.push((address, timeout));
        }
        if !fresh.is_empty() {
            self.changes += 1;
        }
        fresh
    }

    /// Writes `ops` to the timed sets of the pod at `tap`.
    fn write(&mut self, tap: &str, ops: &[ElementOp]) -> io::Result<()> {
        let socket = match &mut self.socket {
            Some(socket) => socket,
            None => self.socket.insert(nft::Socket::open()?),
        };
        let written = socket.update(&rules::named_table(tap), ops);
        // Its sets are not there yet: the socket is as good as before.
        if written
            .as_ref()
            .is_err_and(|e| e.kind() != io::ErrorKind::NotFound)
        {
            self.socket = None;
        }
        written
    }

    /// Forgets what was admitted to the pod at `tap`.
    fn forget(&mut self, tap: &str) {
        self.pods.remove(tap);
        self.full.remove(tap);
        self.changes += 1;
    }

    /// What to write to the timed sets of the pod at `tap`, which a table
    /// wrote with `written`, what [`Admitted::named`] had for it at
    /// `then`, so that they hold what it has at `now`: what was admitted
    /// since, or, if something written was forgotten since, a flush and
    /// everything. Nothing if they hold it.
    fn since(
        &mut self,
        tap: &str,
        written: &[(IpAddr, Duration)],
        then: Instant,
        now: Instant,
    ) -> Vec<ElementOp> {
        let current: HashMap<IpAddr, Instant> = self
            .pods
            .get_mut(tap)
            .map(|pod| {
                pod.retain(|_, until| *until > now);
                pod.clone()
            })
            .unwrap_or_default();
        let written: HashMap<IpAddr, Instant> = written
            .iter()
            .map(|&(address, left)| (address, then + left))
            .collect();
        // What timed out meanwhile went from the kernel by itself.
        let forgotten = written
            .iter()
            .any(|(address, until)| *until > now && !current.contains_key(address));
        let mut fresh: Vec<(IpAddr, Duration)> = current
            .iter()
            .filter(|(address, until)| {
                forgotten || written.get(*address).is_none_or(|was| *until > was)
            })
            .map(|(address, until)| (*address, *until - now))
            .collect();
        fresh.sort();
        let mut ops = match forgotten {
            true => rules::named_flush(tap),
            false => Vec::new(),
        };
        ops.extend(rules::named_ops(tap, &fresh));
        ops
    }

    /// Keeps the pods `restricted` alone, and what has time left at `now`;
    /// returns that, as the rules take it, with every pod restricted.
    fn named(&mut self, restricted: &BTreeSet<String>, now: Instant) -> rules::Named {
        self.pods.retain(|tap, _| restricted.contains(tap));
        self.full.retain(|tap| restricted.contains(tap));
        restricted
            .iter()
            .map(|tap| {
                let mut addresses: Vec<(IpAddr, Duration)> = self
                    .pods
                    .get_mut(tap)
                    .map(|pod| {
                        pod.retain(|_, until| *until > now);
                        pod.iter()
                            .map(|(address, until)| (*address, *until - now))
                            .collect()
                    })
                    .unwrap_or_default();
                addresses.sort();
                (tap.clone(), addresses)
            })
            .collect()
    }
}

/// Admits the addresses the resolver answered the pod `pod_id` for an
/// allowed name: into memory, and into its timed sets in the kernel,
/// before the pod has the answer. Under the lock, so that a table written
/// meanwhile has them.
fn admit(admitted: &Mutex<Admitted>, pod_id: &str, addresses: &[(IpAddr, Duration)]) {
    let tap = tap_name(pod_id);
    let mut admitted = lock(admitted);
    let fresh = admitted.admit(&tap, addresses, Instant::now());
    if fresh.is_empty() {
        return;
    }
    match admitted.write(&tap, &rules::named_ops(&tap, &fresh)) {
        Ok(()) => {}
        // Its sets are not written yet: the table has them when it is.
        Err(e) if e.kind() == io::ErrorKind::NotFound => {
            debug!("Network: Pod {pod_id}'s egress sets are not there yet: {e}");
        }
        Err(e) => {
            warn!("Network: Pod {pod_id}'s egress sets do not take its resolver's addresses: {e}");
            // The next answer tries again.
            if let Some(pod) = admitted.pods.get_mut(&tap) {
                for (address, _) in &fresh {
                    pod.remove(address);
                }
            }
        }
    }
}

/// The pods' network on this node.
pub struct Network {
    config: Config,
    groups: SecurityGroups,
    /// The name tables, from which the resolver answers the pods that name
    /// them.
    names: NameTables,
    records: broadcast::Sender<TrafficRecord>,
    /// The pods' directory, which keeps their addresses.
    dir: PathBuf,
    /// What the network is made of, once it is there: pods with a network
    /// fail until then, for the reason in `unready`.
    parts: OnceLock<Parts>,
    unready: Mutex<String>,
    /// Whether the network is there, for what waits for it.
    ready: watch::Sender<bool>,
    /// The resolver's sockets that were handed to feosd, until the network
    /// comes up.
    handed: Mutex<Handed>,
    /// Sets the network up after the start, once.
    setting_up: tokio::sync::Mutex<()>,
    /// The cluster's mesh, if the node is on one.
    mesh: Option<Mesh>,
    /// Moves with every change of the mesh's peers.
    mesh_changes: watch::Sender<u64>,
    /// Set when the rules could not be written at the start.
    broken: Mutex<Option<String>>,
    directory: Arc<Directory>,
    /// The writes of the pods' rules, one at a time.
    applied: tokio::sync::Mutex<Applied>,
    /// The requests to write the pods' rules so far.
    requested: AtomicU64,
    /// Whether the next write replaces the table whole.
    resync: AtomicBool,
    /// What writes the table: nftables.
    kernel: Kernel,
    /// What the resolver admitted to the pods restricted by name.
    admitted: Arc<Mutex<Admitted>>,
    /// The node's addresses, as last read; None before they were.
    node_addresses: Mutex<Option<Vec<IpAddr>>>,
    collector: Mutex<Option<Collector>>,
}

struct Parts {
    /// The node's prefix.
    prefix: (Ipv6Addr, u8),
    ipv6: Ipv6Addresses,
    ipv4: Ipv4Addresses,
    resolver: Arc<Resolver>,
    /// The resolver's sockets until it serves on them.
    sockets: Mutex<Option<(UdpSocket, TcpListener)>>,
}

/// The resolver's sockets that were handed to `feosd`, if any.
type Handed = (Option<std::net::UdpSocket>, Option<std::net::TcpListener>);

/// A write of the pods' rules to the kernel.
enum Write<'a> {
    /// The table, whole.
    Replace(&'a Table),
    /// Edits of the table in the kernel, which the table describes as far
    /// as they need it.
    Edit(&'a Table, &'a [Edit]),
}

/// What writes the pods' rules to the kernel: nftables, or a test's.
type Kernel = Arc<dyn Fn(Write<'_>) -> io::Result<()> + Send + Sync>;

/// nftables, on a socket kept open (`nft::Socket`). Its lock is taken on
/// the blocking pool alone, by one write at a time.
fn nftables() -> Kernel {
    let socket: Mutex<Option<nft::Socket>> = Mutex::new(None);
    Arc::new(move |write| {
        let mut socket = lock(&socket);
        let open = match socket.as_mut() {
            Some(open) => open,
            None => socket.insert(nft::Socket::open()?),
        };
        let written = match write {
            Write::Replace(table) => open.replace(table),
            Write::Edit(table, edits) => open.edit(table, edits),
        };
        if written.is_err() {
            *socket = None;
        }
        written
    })
}

/// What a write of the pods' rules left in the kernel.
struct Written {
    policy: Policy,
    /// The TAPs of the pods whose timed sets the table has.
    named: BTreeSet<String>,
    options: rules::Options,
}

/// The writes of the pods' rules.
#[derive(Default)]
struct Applied {
    /// The requests the last write covered: those counted before it read
    /// the pods.
    covered: u64,
    /// Its error, if it failed.
    failed: Option<(io::ErrorKind, String)>,
    /// What is in the kernel; None if not known, and the next write
    /// replaces the table.
    written: Option<Written>,
}

impl Network {
    /// Sets the node up for pods: removes the first version's bridge and
    /// tables and the NAT64 version's translator, turns forwarding on,
    /// routes the pod prefix as unreachable, and gives the resolver its
    /// address and sockets: those of `sockets` that are bound to its
    /// address, which systemd or `feos-host-init` hold across restarts of
    /// `feosd` (ADR 0010), or new ones. On a mesh, the device comes up
    /// first, and the prefix is the /96 the control plane gave the node: a
    /// node that has none yet sets the rest up when it gets one
    /// ([`Network::join_mesh`]). A failure is logged, and fails the pods
    /// with a network from then on: feosd goes on serving the others.
    pub async fn start(
        config: Config,
        sockets: Vec<(OwnedFd, String)>,
        dir: &Path,
        groups: SecurityGroups,
        names: NameTables,
        records: broadcast::Sender<TrafficRecord>,
    ) -> Self {
        let resolver = SocketAddr::new(config.dns_address.into(), DNS_PORT);
        let (udp, tcp, refused) = listen_fds::bound_to(sockets, resolver);
        for reason in refused {
            warn!("Network: The resolver does not take the {reason}");
        }
        let mut handed = (udp, tcp);
        let mut prefix = config.pod_prefix;
        let mut unready = "feosd has no --pod-prefix: pods with a network cannot run".to_string();
        let mut mesh = None;
        if let (Some(mesh_config), None) = (&config.mesh, config.pod_prefix) {
            let opened = match devices::connect().await {
                Ok(handle) => Mesh::open(mesh_config.clone(), &handle).await,
                Err(e) => Err(e),
            };
            match opened {
                Ok(opened) => {
                    prefix = opened.assignment().map(|a| a.pod_prefix);
                    unready = "the node waits for the control plane to give it its /96 of the \
                               mesh: pods with a network cannot run yet"
                        .to_string();
                    mesh = Some(opened);
                }
                Err(e) => {
                    error!("Network: The mesh is not set up, pods with a network fail: {e}");
                    unready = format!("the mesh is not set up: {e}");
                }
            }
        }
        let parts = OnceLock::new();
        let admitted = Arc::default();
        match prefix {
            Some(prefix) => {
                let set_up = set_up_again(
                    &config,
                    prefix,
                    dir,
                    &names,
                    &records,
                    &admitted,
                    &mut handed,
                )
                .await;
                match set_up {
                    Ok(set_up) => {
                        log_set_up(&config, prefix);
                        let _ = parts.set(set_up);
                    }
                    Err(e) => {
                        error!(
                        "Network: The pods' network is not set up, pods with a network fail: {e}"
                    );
                        unready = format!("the pods' network is not set up: {e}");
                    }
                }
            }
            None => {
                if let Err(e) = remove_old_network(true, dir).await {
                    warn!("Network: Failed to remove the IPv4 network: {e}");
                }
                match &mesh {
                    Some(_) => info!(
                        "Network: Waiting for the control plane to give the node its /96 of the mesh"
                    ),
                    None => warn!("Network: No --pod-prefix: pods with a network fail"),
                }
            }
        }
        let ready = watch::Sender::new(parts.get().is_some());
        Self {
            config,
            groups,
            names,
            records,
            dir: dir.to_path_buf(),
            parts,
            unready: Mutex::new(unready),
            ready,
            handed: Mutex::new(handed),
            setting_up: tokio::sync::Mutex::new(()),
            mesh,
            mesh_changes: watch::Sender::new(0),
            broken: Mutex::new(None),
            directory: Arc::default(),
            applied: tokio::sync::Mutex::default(),
            requested: AtomicU64::new(0),
            resync: AtomicBool::new(false),
            kernel: nftables(),
            admitted,
            node_addresses: Mutex::new(None),
            collector: Mutex::new(None),
        }
    }

    /// For tests: a network that is not there, set up without touching
    /// the node. Pods without a network work; the rules are not written.
    #[cfg(test)]
    pub(crate) fn absent(dir: &Path) -> Self {
        let (records, _) = broadcast::channel(1);
        Self {
            config: Config::default(),
            groups: SecurityGroups::open(dir.join("groups")).unwrap(),
            names: NameTables::open(dir.join("names")).unwrap(),
            records,
            dir: dir.to_path_buf(),
            parts: OnceLock::new(),
            unready: Mutex::new("no network in this test".to_string()),
            ready: watch::Sender::new(false),
            handed: Mutex::new((None, None)),
            setting_up: tokio::sync::Mutex::new(()),
            mesh: None,
            mesh_changes: watch::Sender::new(0),
            broken: Mutex::new(None),
            directory: Arc::default(),
            applied: tokio::sync::Mutex::default(),
            requested: AtomicU64::new(0),
            resync: AtomicBool::new(false),
            kernel: nftables(),
            admitted: Arc::default(),
            node_addresses: Mutex::new(None),
            collector: Mutex::new(None),
        }
    }

    /// For tests: a network that is not there but hands out addresses of
    /// `fd00:fe05:1::/64` and the default IPv4 range, kept in `dir`. The
    /// rules are not written: what writes them fails.
    #[cfg(test)]
    pub(crate) fn addresses_only(dir: &Path) -> Self {
        let network = Self::absent(dir);
        let (prefix, len) = ("fd00:fe05:1::".parse().unwrap(), 64);
        let (range, range_len) = network.config.pod_ipv4_range;
        let _ = network.parts.set(Parts {
            prefix: (prefix, len),
            ipv6: Ipv6Addresses::new(dir, prefix, len),
            ipv4: Ipv4Addresses::new(dir, range, range_len),
            resolver: Resolver::new(dns_service::Config::default()),
            sockets: Mutex::new(None),
        });
        network
    }

    pub fn groups(&self) -> &SecurityGroups {
        &self.groups
    }

    pub fn names(&self) -> &NameTables {
        &self.names
    }

    /// Where the node takes its pods' spans (docs/architecture/traces.md),
    /// at [`OTLP_PORTS`]: an address it holds as it does the resolver's.
    pub fn otlp_address(&self) -> Ipv4Addr {
        self.config.otlp_address
    }

    /// Where the pods reach their HTTP bindings (ADR 0028), at
    /// [`HTTP_PORTS`]: the node's address of OTLP's.
    pub fn http_address(&self) -> Ipv4Addr {
        self.config.otlp_address
    }

    /// Has the resolver answer the names of the pod's HTTP bindings as its
    /// record has them now: after SetPodHttpBindings.
    pub fn set_http_names(&self, info: &PodInfo) {
        let (Ok(parts), Ok(address)) = (self.parts(), info.ipv4_address.parse::<Ipv4Addr>()) else {
            return;
        };
        if has_network(info) {
            parts
                .resolver
                .set_http(address.into(), &info.pod_id, &http_names(info));
        }
    }

    /// The node's upstream resolvers (`--dns-upstream`), which a pod's
    /// `feos-authn` resolves its upstreams with.
    pub fn dns_upstreams(&self) -> Vec<IpAddr> {
        self.config.dns_upstreams.clone()
    }

    /// What a pod's `feos-authn` dials none of (ADR 0014, "The jail"):
    /// `--deny-prefix`, the node's own addresses and the mesh's peers', the
    /// pods' IPv4 range, the node's prefix for pods, and what no pod
    /// reaches ever (loopback, link-local, multicast, unspecified). None
    /// before the node's addresses were read.
    pub fn authn_deny_prefixes(&self) -> Option<Vec<String>> {
        let node = lock(&self.node_addresses).clone()?;
        let mut denied = self.denied(&node);
        if let Some((prefix, len)) = self.pod_prefix().or(self.config.pod_prefix) {
            denied.push(Prefix::V6(prefix, len));
        }
        denied.extend(network_service::always_denied());
        let mut seen = HashSet::new();
        Some(
            denied
                .iter()
                .map(ToString::to_string)
                .filter(|prefix| seen.insert(prefix.clone()))
                .collect(),
        )
    }

    /// The pod that sends from `address`, as the pods' TAP devices pin it:
    /// for the HTTP bindings' listeners.
    pub fn pod_at(&self, address: IpAddr) -> Option<String> {
        self.directory.pod_at(address.to_canonical())
    }

    /// The parts, if the network works.
    fn parts(&self) -> Result<&Parts, Status> {
        if let Some(broken) = lock(&self.broken).as_ref() {
            return Err(Status::failed_precondition(broken.clone()));
        }
        self.parts
            .get()
            .ok_or_else(|| Status::failed_precondition(lock(&self.unready).clone()))
    }

    /// Whether the network is there, and when it comes.
    pub fn ready(&self) -> watch::Receiver<bool> {
        self.ready.subscribe()
    }

    /// The node's prefix for pods, once it has one.
    pub fn pod_prefix(&self) -> Option<(Ipv6Addr, u8)> {
        self.parts.get().map(|parts| parts.prefix)
    }

    /// The node's WireGuard key and port, if it is on a mesh.
    pub fn mesh_key(&self) -> Option<(feos_utils::wireguard::Key, u16)> {
        self.mesh
            .as_ref()
            .map(|mesh| (mesh.public_key(), mesh.port()))
    }

    /// Takes what the control plane answered to the node's JoinMesh: the
    /// cluster's ULA and the node's /96 of it, which become the node's
    /// prefix and the route to the other nodes. The first /96 sets the
    /// network up, if it is not yet; another one than the network has
    /// takes effect at feosd's next start. A node with `--pod-prefix`
    /// asks only whether the cluster is meshed, and refuses the prefix if
    /// it is (ADR 0017).
    pub async fn join_mesh(&self, pod_network: &str, pod_prefix: &str) -> Result<(), String> {
        let Some(mesh) = &self.mesh else {
            if !pod_network.is_empty() && self.config.pod_prefix.is_some() {
                self.fail(format!(
                    "the cluster's pods are on a mesh of {pod_network}, which refuses \
                     feosd's --pod-prefix"
                ));
            }
            return Ok(());
        };
        if pod_network.is_empty() {
            let reason = "the control plane routes the cluster's pods, and feosd has no \
                          --pod-prefix: pods with a network cannot run";
            if *lock(&self.unready) != reason {
                error!("Network: {reason}");
                *lock(&self.unready) = reason.to_string();
            }
            return Ok(());
        }
        let assignment = Assignment::parse(pod_network, pod_prefix)?;
        let handle = devices::connect().await.map_err(|e| e.to_string())?;
        if mesh
            .assign(assignment, &handle)
            .await
            .map_err(|e| e.to_string())?
        {
            info!("Network: The node has {pod_prefix} of the mesh's {pod_network}");
        }
        let _setting_up = self.setting_up.lock().await;
        match self.parts.get() {
            Some(parts) if parts.prefix == assignment.pod_prefix => {}
            Some(parts) => error!(
                "Network: The control plane gave the node {pod_prefix} in place of {}/{}: feosd \
                 takes it at its next start",
                parts.prefix.0, parts.prefix.1
            ),
            None => {
                let mut handed = std::mem::take(&mut *lock(&self.handed));
                let prefix = assignment.pod_prefix;
                match set_up_again(
                    &self.config,
                    prefix,
                    &self.dir,
                    &self.names,
                    &self.records,
                    &self.admitted,
                    &mut handed,
                )
                .await
                {
                    Ok(parts) => {
                        log_set_up(&self.config, prefix);
                        let _ = self.parts.set(parts);
                        self.ready.send_replace(true);
                    }
                    Err(e) => {
                        *lock(&self.handed) = handed;
                        let reason = format!("the pods' network is not set up: {e}");
                        *lock(&self.unready) = reason.clone();
                        return Err(reason);
                    }
                }
            }
        }
        Ok(())
    }

    /// The node's mesh, as `MeshService.GetMesh` shows it.
    pub fn mesh(&self) -> MeshInfo {
        self.mesh.as_ref().map(Mesh::info).unwrap_or_default()
    }

    pub async fn put_mesh_peers(&self, request: PutMeshPeersRequest) -> Result<(), Status> {
        self.on_mesh()?.put(request).await?;
        self.mesh_changes.send_modify(|n| *n = n.wrapping_add(1));
        Ok(())
    }

    pub async fn update_mesh_peers(&self, request: UpdateMeshPeersRequest) -> Result<(), Status> {
        self.on_mesh()?.update(request).await?;
        self.mesh_changes.send_modify(|n| *n = n.wrapping_add(1));
        Ok(())
    }

    /// A counter that moves with every change of the mesh's peers, whose
    /// endpoints the rules deny pods.
    pub fn subscribe_mesh(&self) -> watch::Receiver<u64> {
        self.mesh_changes.subscribe()
    }

    fn on_mesh(&self) -> Result<&Mesh, Status> {
        self.mesh
            .as_ref()
            .ok_or_else(|| Status::failed_precondition("the node is not on a mesh"))
    }

    /// Marks the network as not working.
    pub fn fail(&self, reason: String) {
        error!("Network: {reason}; pods with a network fail");
        *lock(&self.broken) = Some(reason);
    }

    /// Checks the network of a pod's spec: its security groups' and name
    /// tables' IDs, each table named once, and its upstream resolvers.
    pub fn check(&self, spec: &PodSpec) -> Result<(), Status> {
        let Some(network) = &spec.network else {
            return Ok(());
        };
        for id in &network.security_groups {
            network_service::check_id(id)?;
        }
        let mut tables = HashSet::new();
        for id in &network.name_tables {
            network_service::check_table_id(id)?;
            if !tables.insert(id) {
                return Err(Status::invalid_argument(format!(
                    "name table {id} is named twice"
                )));
            }
        }
        self.upstreams(network)?;
        for name in &network.egress_domains {
            dns_service::check_egress_name(name).map_err(Status::invalid_argument)?;
        }
        Ok(())
    }

    /// The pod's upstream resolvers, port 53.
    fn upstreams(&self, network: &PodNetwork) -> Result<Vec<SocketAddr>, Status> {
        network
            .dns_upstreams
            .iter()
            .map(|upstream| {
                let address = upstream.parse::<IpAddr>().map_err(|_| {
                    Status::invalid_argument(format!(
                        "DNS upstream {upstream:?} is not an IP address"
                    ))
                })?;
                if let Some(why) = self.refused_upstream(address) {
                    return Err(Status::invalid_argument(format!(
                        "DNS upstream {upstream}: {why}"
                    )));
                }
                Ok(SocketAddr::new(address, DNS_PORT))
            })
            .collect()
    }

    /// Why a pod may not have its queries sent to `address`: one it may not
    /// reach itself, or the resolver.
    fn refused_upstream(&self, address: IpAddr) -> Option<&'static str> {
        if address == IpAddr::V4(self.config.dns_address) {
            return Some("it is the resolver itself");
        }
        let special = match address {
            IpAddr::V4(v4) => {
                v4.is_loopback()
                    || v4.is_unspecified()
                    || v4.is_link_local()
                    || v4.is_multicast()
                    || v4.is_broadcast()
            }
            IpAddr::V6(v6) => {
                v6.is_loopback()
                    || v6.is_unspecified()
                    || v6.is_multicast()
                    || v6.is_unicast_link_local()
            }
        };
        if special {
            return Some("not an address a resolver has");
        }
        let host = match address {
            IpAddr::V4(v4) => Prefix::V4(v4, 32),
            IpAddr::V6(v6) => Prefix::V6(v6, 128),
        };
        if self
            .config
            .deny_prefixes
            .iter()
            .any(|denied| denied.contains(&host))
        {
            return Some("it is in a denied prefix");
        }
        let (range, len) = self.config.pod_ipv4_range;
        let pods = [
            self.pod_prefix()
                .or(self.config.pod_prefix)
                .map(|(prefix, len)| Prefix::V6(prefix, len)),
            Some(Prefix::V4(range, len)),
        ];
        if pods.iter().flatten().any(|pods| pods.contains(&host)) {
            return Some("it is a pod's");
        }
        if lock(&self.node_addresses)
            .as_ref()
            .is_some_and(|node| node.contains(&address))
        {
            return Some("it is the node's");
        }
        None
    }

    /// Gives a new pod its addresses: an IPv6 address of the prefix and an
    /// IPv4 address of the range. `pods` are the others. They are handed
    /// out in memory: the caller keeps [`Network::address_files`] before
    /// the pod has them, with its record.
    pub fn allocate<'a>(
        &self,
        pods: impl Iterator<Item = &'a PodInfo>,
        info: &mut PodInfo,
    ) -> Result<(), Status> {
        self.parts()?;
        let taken = taken(pods, &info.pod_id)?;
        self.hand_out(&taken, info)
    }

    /// Gives a new pod its addresses as [`Network::allocate`] does, none of
    /// those `taken` holds: the others', read before.
    pub fn hand_out(&self, taken: &Taken, info: &mut PodInfo) -> Result<(), Status> {
        let parts = self.parts()?;
        let exhausted = |e: io::Error| Status::resource_exhausted(format!("no address: {e}"));
        info.ipv6_address = parts
            .ipv6
            .allocate(&taken.ipv6)
            .map_err(exhausted)?
            .to_string();
        info.ipv4_address = parts
            .ipv4
            .allocate(&taken.ipv4)
            .map_err(exhausted)?
            .to_string();
        Ok(())
    }

    /// The files that keep which addresses were handed out and freed, for
    /// the record writer: each as it is when it is written. None without
    /// the network.
    pub fn address_files(&self) -> Vec<Change> {
        match self.parts.get() {
            Some(parts) => vec![parts.ipv6.kept(), parts.ipv4.kept()],
            None => Vec::new(),
        }
    }

    /// Gives pods kept from before what this network needs: an IPv6
    /// address of the prefix to those without one, such as those of the
    /// first version's IPv4 network, and an IPv4 address of the range to
    /// those without one, such as those of the IPv6 only network or with
    /// an address of the first version's pool. Returns the IDs of those
    /// changed.
    pub fn adopt(&self, pods: &mut [PodInfo]) -> Vec<String> {
        let Ok(parts) = self.parts() else {
            return Vec::new();
        };
        // What pods keep comes first; the others get what is left.
        let mut ipv6 = HashSet::new();
        let mut ipv4 = HashSet::new();
        let mut kept = Vec::with_capacity(pods.len());
        for pod in pods.iter() {
            let network = has_network(pod);
            let v6 = pod.ipv6_address.parse::<Ipv6Addr>().ok();
            let v6 = v6.filter(|a| network && parts.ipv6.contains(*a) && ipv6.insert(*a));
            let v4 = pod.ipv4_address.parse::<Ipv4Addr>().ok();
            let v4 = v4.filter(|a| network && parts.ipv4.contains(*a) && ipv4.insert(*a));
            kept.push((v6, v4));
        }
        // An address handed out that no pod kept is free.
        if let Err(e) = parts.ipv4.reconcile(&ipv4, SystemTime::now()) {
            warn!("Network: The pods' IPv4 addresses are not kept: {e}");
        }
        let mut changed = Vec::new();
        for (pod, (v6, v4)) in pods.iter_mut().zip(kept) {
            if !has_network(pod) {
                continue;
            }
            let before = (pod.ipv6_address.clone(), pod.ipv4_address.clone());
            if v6.is_none() {
                match parts.ipv6.allocate(&ipv6).and_then(|address| {
                    parts.ipv6.save()?;
                    Ok(address)
                }) {
                    Ok(address) => {
                        ipv6.insert(address);
                        pod.ipv6_address = address.to_string();
                    }
                    Err(e) => warn!("Network: No address for pod {}: {e}", pod.pod_id),
                }
            }
            if v4.is_none() {
                let kept = parts.ipv4.allocate(&ipv4).and_then(|address| {
                    parts.ipv4.save().inspect_err(|_| {
                        parts.ipv4.free(address, SystemTime::now());
                    })?;
                    Ok(address)
                });
                pod.ipv4_address = match kept {
                    Ok(address) => {
                        ipv4.insert(address);
                        address.to_string()
                    }
                    Err(e) => {
                        warn!("Network: No IPv4 address for pod {}: {e}", pod.pod_id);
                        String::new()
                    }
                };
            }
            if (&pod.ipv6_address, &pod.ipv4_address) != (&before.0, &before.1) {
                info!(
                    "Network: Pod {} has the addresses {} and {}",
                    pod.pod_id, pod.ipv6_address, pod.ipv4_address
                );
                changed.push(pod.pod_id.clone());
            }
        }
        changed
    }

    /// Lets the resolver answer on its sockets, once it knows the pods
    /// ([`Network::sync`]): a query that waited in them while `feosd`
    /// restarted is answered then, not refused.
    pub fn serve_dns(&self) {
        let Ok(parts) = self.parts() else {
            return;
        };
        let Some((udp, tcp)) = lock(&parts.sockets).take() else {
            return;
        };
        let serving = parts.resolver.clone();
        tokio::spawn(async move {
            if let Err(e) = serving.serve(udp, tcp).await {
                error!("Network: The resolver stopped: {e}");
            }
        });
    }

    /// Brings the resolver's pods in line with the pods kept: after a
    /// restart of feosd.
    pub fn sync(&self, pods: &[PodInfo]) {
        let Ok(parts) = self.parts() else {
            return;
        };
        for pod in pods.iter().filter(|pod| has_network(pod)) {
            let Ok(address) = pod.ipv4_address.parse::<Ipv4Addr>() else {
                continue;
            };
            let network = pod_network(pod);
            match self.upstreams(&network) {
                Ok(upstreams) => {
                    parts.resolver.set_client(
                        address.into(),
                        pod.ipv6_address.parse().ok(),
                        &pod.pod_id,
                        upstreams,
                        network.name_tables.clone(),
                        &egress(&network),
                    );
                    parts
                        .resolver
                        .set_http(address.into(), &pod.pod_id, &http_names(pod));
                }
                Err(e) => warn!("Network: Pod {} gets no DNS: {}", pod.pod_id, e.message()),
            }
        }
    }

    /// Puts the pod on the network, if it has one: before every boot and
    /// resume. Fails if the node does not have the pod's security groups or
    /// name tables.
    pub async fn attach(&self, info: &PodInfo) -> Result<Option<Attachment>, Status> {
        if !has_network(info) {
            return Ok(None);
        }
        let parts = self.parts()?;
        let pod_id = &info.pod_id;
        let ipv6 = info
            .ipv6_address
            .parse::<Ipv6Addr>()
            .ok()
            .filter(|address| parts.ipv6.contains(*address))
            .ok_or_else(|| {
                Status::failed_precondition(format!(
                    "pod {pod_id} has no address of the pod prefix"
                ))
            })?;
        let ipv4 = info
            .ipv4_address
            .parse::<Ipv4Addr>()
            .ok()
            .filter(|address| parts.ipv4.contains(*address))
            .ok_or_else(|| {
                Status::failed_precondition(format!(
                    "pod {pod_id} has no IPv4 address of the pods' range"
                ))
            })?;
        let network = pod_network(info);
        let missing = self.groups.missing(&network.security_groups);
        if !missing.is_empty() {
            return Err(Status::failed_precondition(format!(
                "the node does not have the security groups {}",
                missing.join(", ")
            )));
        }
        let missing = self.names.missing(&network.name_tables);
        if !missing.is_empty() {
            return Err(Status::failed_precondition(format!(
                "the node does not have the name tables {}",
                missing.join(", ")
            )));
        }
        let upstreams = self
            .upstreams(&network)
            .map_err(|e| Status::failed_precondition(e.message()))?;
        let tap = tap_name(pod_id);
        let handle = devices::connect()
            .await
            .map_err(|e| Status::internal(format!("netlink: {e}")))?;
        let link = PodLink {
            gateway: GATEWAY,
            gateway4: GATEWAY4,
            node4: self.config.dns_address,
            otlp4: self.config.otlp_address,
            ipv6,
            ipv4,
        };
        devices::tap(&handle, &tap, &link)
            .await
            .map_err(|e| Status::internal(format!("attach {tap}: {e}")))?;
        if network.restrict_egress_names {
            self.forget_admitted(&tap, true);
        }
        parts.resolver.set_client(
            ipv4.into(),
            Some(ipv6),
            pod_id,
            upstreams,
            network.name_tables.clone(),
            &egress(&network),
        );
        parts
            .resolver
            .set_http(ipv4.into(), pod_id, &http_names(info));
        Ok(Some(Attachment {
            tap,
            mac: mac(pod_id),
            ipv6,
            ipv4,
            dns: self.config.dns_address,
            routes: routes(ipv6, self.mesh.as_ref().map_or(0, |_| MESH_MTU)),
        }))
    }

    /// Forgets what the resolver admitted to the pod at `tap`, and with
    /// `flush`, empties its timed sets in the kernel: at a boot or a
    /// resume, whose pod starts from its record (ADR 0034, revised).
    fn forget_admitted(&self, tap: &str, flush: bool) {
        let mut admitted = lock(&self.admitted);
        admitted.forget(tap);
        if !flush {
            return;
        }
        match admitted.write(tap, &rules::named_flush(tap)) {
            Ok(()) => {}
            // Not written yet: they come empty.
            Err(e) if e.kind() == io::ErrorKind::NotFound => {}
            Err(e) => warn!("Network: The egress sets of {tap} are not emptied: {e}"),
        }
    }

    /// Takes a deleted pod off the network: its resolver, its TAP device
    /// with its routes and its proxy ARP, and the connections its addresses
    /// have in connection tracking, so that the next pod with its IPv4
    /// address finds none of them. Before the pod leaves the directory, so
    /// that their ends are recorded as the pod's.
    pub async fn detach(&self, info: &PodInfo) -> io::Result<()> {
        if !has_network(info) {
            return Ok(());
        }
        let ipv4 = match (self.parts.get(), info.ipv4_address.parse::<Ipv4Addr>()) {
            (Some(parts), Ok(address)) if parts.ipv4.contains(address) => {
                parts.resolver.remove_client(address.into());
                Some(address)
            }
            _ => None,
        };
        let ipv6 = match (self.parts.get(), info.ipv6_address.parse::<Ipv6Addr>()) {
            (Some(parts), Ok(address)) if parts.ipv6.contains(address) => Some(address),
            _ => None,
        };
        let tap = tap_name(&info.pod_id);
        self.forget_admitted(&tap, false);
        microvm_service::vmm::jail::tap::delete(&tap)
            .map_err(|e| io::Error::new(e.kind(), format!("delete {tap}: {e}")))?;
        let addresses = ipv4.map(IpAddr::V4).into_iter().chain(ipv6.map(IpAddr::V6));
        for address in addresses {
            let deleted =
                tokio::task::spawn_blocking(move || traffic_service::delete_connections(address))
                    .await
                    .map_err(io::Error::other)
                    .and_then(|deleted| deleted);
            match deleted {
                Ok(0) => {}
                Ok(n) => info!("Network: Deleted {n} connections of {address}"),
                Err(e) => warn!("Network: Failed to delete the connections of {address}: {e}"),
            }
        }
        Ok(())
    }

    /// Frees a deleted pod's IPv4 address, once the pod is off the network
    /// and out of the rules: it comes round again after the others free.
    /// Freed in memory: returns the file to keep, if it changed.
    pub fn release(&self, info: &PodInfo) -> Vec<Change> {
        if !has_network(info) {
            return Vec::new();
        }
        match (self.parts.get(), info.ipv4_address.parse::<Ipv4Addr>()) {
            (Some(parts), Ok(address)) => {
                parts.ipv4.free(address, SystemTime::now());
                vec![parts.ipv4.kept()]
            }
            _ => Vec::new(),
        }
    }

    /// Writes the rules for the pods that `pods` lists and the node's
    /// security groups. Writes go one at a time, and each lists the pods
    /// when its turn comes: no write has older pods than the one before
    /// it, and the requests that wait behind a write are all covered by the
    /// next one. Returns once a write that listed the pods after this call
    /// began ended, with its outcome.
    ///
    /// A write changes the table in the kernel by what changed since the
    /// last one: pods that came and went, each with its chains, its timed
    /// sets, its maps' elements and the sets only it looks up, and
    /// elements of sets. It replaces the table whole the first time, after
    /// a failed write, at a resync ([`Network::resync`]), when anything
    /// else changed, and when a change fails. The kernel's work runs on
    /// the blocking pool.
    pub async fn apply(&self, pods: impl FnOnce() -> Vec<PodInfo>) -> io::Result<()> {
        if self.parts().is_err() {
            return Ok(());
        }
        // What a caller changed before it asks is in the pods that a write
        // lists after it was counted.
        let request = self.requested.fetch_add(1, Ordering::SeqCst) + 1;
        let mut applied = self.applied.lock().await;
        if applied.covered >= request {
            return match &applied.failed {
                None => Ok(()),
                Some((kind, e)) => Err(io::Error::new(*kind, e.clone())),
            };
        }
        let covers = self.requested.load(Ordering::SeqCst);
        let whole = self.resync.swap(false, Ordering::SeqCst);
        let node = match devices::node_addresses().await {
            Ok(node) => {
                *lock(&self.node_addresses) = Some(node.clone());
                node
            }
            Err(e) => {
                warn!("Network: The node's addresses do not read: {e}");
                lock(&self.node_addresses).clone().unwrap_or_default()
            }
        };
        let write = Job {
            pods: pods(),
            directory: self.directory.clone(),
            groups: self.groups.snapshot(),
            denied: self.denied(&node),
            options: self.rules(),
            written: match whole {
                true => None,
                false => applied.written.take(),
            },
            admitted: self.admitted.clone(),
            kernel: self.kernel.clone(),
        };
        let (written, result) = match tokio::task::spawn_blocking(move || write.run()).await {
            Ok(done) => done,
            Err(e) => (None, Err(io::Error::other(format!("the write ended: {e}")))),
        };
        applied.written = written;
        applied.covered = covers;
        applied.failed = result.as_ref().err().map(|e| (e.kind(), e.to_string()));
        result
    }

    /// Has the next write replace the table whole, which undoes whatever
    /// else changed it.
    pub fn resync(&self) {
        self.resync.store(true, Ordering::SeqCst);
    }

    /// What no pod reaches: the denied prefixes, the node's own addresses
    /// and the mesh's peers', and the pods' IPv4 range, which link-local
    /// addresses cover unless `--pod-ipv4-range` moves it: pods reach each
    /// other over IPv6 alone, and other nodes' pods through the mesh.
    fn denied(&self, node: &[IpAddr]) -> Vec<Prefix> {
        let mut denied = self.config.deny_prefixes.clone();
        let peers = self.mesh.as_ref().map(Mesh::endpoints).unwrap_or_default();
        denied.extend(node.iter().chain(&peers).map(|address| match *address {
            IpAddr::V4(v4) => Prefix::V4(v4, 32),
            IpAddr::V6(v6) => Prefix::V6(v6, 128),
        }));
        let (range, len) = self.config.pod_ipv4_range;
        denied.push(Prefix::V4(range, len));
        denied
    }

    fn rules(&self) -> rules::Options {
        rules::Options {
            dns: IpAddr::V4(self.config.dns_address),
            otlp: IpAddr::V4(self.config.otlp_address),
            ipv4_range: self.config.pod_ipv4_range,
            mesh: self
                .mesh
                .as_ref()
                .and_then(Mesh::assignment)
                .map(|assignment| assignment.pod_network),
        }
    }

    /// Starts the records of flows, drops and server names: once the
    /// table is written, whose `ct` expressions load connection tracking.
    pub fn start_records(&self) {
        if self.parts().is_err() {
            return;
        }
        if let Err(e) = traffic_service::enable_accounting() {
            warn!("Network: Flows have no counters: {e}");
        }
        let (sender, receiver) = broadcast::channel(RECORDS);
        let config = traffic_service::Config::default();
        match Collector::start(self.directory.clone(), config, sender) {
            Ok(collector) => {
                *lock(&self.collector) = Some(collector);
                // The resolver records the pods' queries to it.
                let resolver = IpAddr::V4(self.config.dns_address);
                tokio::spawn(forward_records(
                    receiver,
                    self.records.clone(),
                    move |record| !is_dns_flow(record, resolver),
                ));
                info!("Network: Recording the pods' flows, drops and server names");
            }
            Err(e) => error!("Network: No records of flows, drops or server names: {e}"),
        }
    }
}

/// A write of the pods' rules, on the blocking pool with all its work,
/// which grows with the pods on the node.
struct Job {
    pods: Vec<PodInfo>,
    directory: Arc<Directory>,
    groups: BTreeMap<String, SecurityGroup>,
    denied: Vec<Prefix>,
    options: rules::Options,
    /// What the last write left in the kernel; None replaces the table.
    written: Option<Written>,
    admitted: Arc<Mutex<Admitted>>,
    kernel: Kernel,
}

impl Job {
    /// Writes, and returns what is in the kernel then, None if that is not
    /// known.
    fn run(self) -> (Option<Written>, io::Result<()>) {
        let start = Instant::now();
        let pods: Vec<&PodInfo> = self.pods.iter().filter(|pod| has_network(pod)).collect();
        self.directory.set(&pods);
        let members: Vec<network_service::Pod> = pods
            .iter()
            .filter_map(|pod| {
                Some(network_service::Pod {
                    pod_id: pod.pod_id.clone(),
                    tap: tap_name(&pod.pod_id),
                    address: pod.ipv6_address.parse().ok()?,
                    groups: pod_network(pod).security_groups,
                })
            })
            .collect();
        // The TAPs of the pods restricted by name.
        let restricted: BTreeSet<String> = pods
            .iter()
            .filter(|pod| pod_network(pod).restrict_egress_names)
            .map(|pod| tap_name(&pod.pod_id))
            .collect();
        let policy = compile(&self.groups, &members, &self.denied);
        let taps: BTreeSet<&str> = policy.pods.iter().map(|pod| pod.tap.as_str()).collect();
        // The pods whose timed sets the table has.
        let named_taps: BTreeSet<String> = restricted
            .iter()
            .filter(|tap| taps.contains(tap.as_str()))
            .cloned()
            .collect();
        // What the resolver admitted, read without holding it while the
        // kernel writes: neither the resolver nor a detach waits for a
        // write. What changed meanwhile is written after (`catch_up`).
        let then = Instant::now();
        let (named, changes) = {
            let mut admitted = lock(&self.admitted);
            (admitted.named(&restricted, then), admitted.changes)
        };
        let change = self
            .written
            .as_ref()
            .and_then(|old| plan(old, &policy, &named_taps, &self.options).map(|c| (old, c)));
        let (result, created, how) = match change {
            Some((_, change)) if change.is_empty() => (Ok(()), BTreeSet::new(), "nothing"),
            Some((old, change)) => {
                let (table, edits) = rules::edits(&policy, &change, &old.named, &named);
                match (self.kernel)(Write::Edit(&table, &edits)) {
                    Ok(()) => {
                        let created = change
                            .added
                            .iter()
                            .filter(|pod| named_taps.contains(&pod.tap))
                            .map(|pod| pod.tap.clone())
                            .collect();
                        (Ok(()), created, "changes")
                    }
                    Err(e) => {
                        warn!(
                            "Network: Failed to change the pods' rules, replacing the table: {e}"
                        );
                        (
                            self.replace(&policy, &named),
                            named_taps.clone(),
                            "the table",
                        )
                    }
                }
            }
            None => (
                self.replace(&policy, &named),
                named_taps.clone(),
                "the table",
            ),
        };
        let result = result
            .and_then(|()| self.catch_up(&policy, &restricted, &created, &named, then, changes));
        if let Err(e) = result {
            return (None, Err(e));
        }
        debug!(
            "Network: Wrote {how} of the rules of {} pods in {:.1} ms",
            policy.pods.len(),
            start.elapsed().as_secs_f64() * 1000.0
        );
        let written = Written {
            policy,
            named: named_taps,
            options: self.options,
        };
        (Some(written), Ok(()))
    }

    fn replace(&self, policy: &Policy, named: &rules::Named) -> io::Result<()> {
        let table = rules::table(policy, &self.options, named);
        (self.kernel)(Write::Replace(&table))
    }

    /// Writes to the timed sets that this write created, of the pods at
    /// `created`, what the resolver admitted or forgot since it read them
    /// at `then`, as `named`: under the lock, as the resolver writes. If
    /// that fails, the table is replaced with them, still under the lock;
    /// `restricted` are the TAPs of the pods restricted by name.
    fn catch_up(
        &self,
        policy: &Policy,
        restricted: &BTreeSet<String>,
        created: &BTreeSet<String>,
        named: &rules::Named,
        then: Instant,
        changes: u64,
    ) -> io::Result<()> {
        let mut admitted = lock(&self.admitted);
        if admitted.changes == changes || created.is_empty() {
            return Ok(());
        }
        let now = Instant::now();
        let mut table = Table {
            family: Family::Inet,
            name: rules::TABLE.to_string(),
            sets: Vec::new(),
            chains: Vec::new(),
        };
        let mut edits = Vec::new();
        for tap in created {
            let written = named.get(tap).map(Vec::as_slice).unwrap_or_default();
            let ops = admitted.since(tap, written, then, now);
            if ops.is_empty() {
                continue;
            }
            table.sets.extend(rules::named_table(tap).sets);
            edits.extend(ops.into_iter().map(Edit::Elements));
        }
        if edits.is_empty() {
            return Ok(());
        }
        match (self.kernel)(Write::Edit(&table, &edits)) {
            Ok(()) => Ok(()),
            Err(e) => {
                warn!(
                    "Network: The egress sets do not take what the resolver admitted \
                     meanwhile, replacing the table: {e}"
                );
                let named = admitted.named(restricted, Instant::now());
                self.replace(policy, &named)
            }
        }
    }
}

/// The change from what the last write left in the kernel to `policy`,
/// with timed sets for the pods at `named`, unless the table has to be
/// replaced: pods that come and go, and elements of sets.
fn plan(
    old: &Written,
    policy: &Policy,
    named: &BTreeSet<String>,
    options: &rules::Options,
) -> Option<PodsChange> {
    if old.options != *options {
        return None;
    }
    let change = match delta(&old.policy, policy) {
        Delta::Replace => return None,
        Delta::Elements(elements) => PodsChange {
            elements,
            ..Default::default()
        },
        Delta::Pods(change) => *change,
    };
    // A pod that stays keeps its timed sets, or its lack of them.
    let added: BTreeSet<&String> = change.added.iter().map(|pod| &pod.tap).collect();
    let removed: BTreeSet<&String> = change.removed.iter().map(|pod| &pod.tap).collect();
    let kept = named.difference(&old.named).all(|tap| added.contains(tap))
        && old.named.difference(named).all(|tap| removed.contains(tap));
    kept.then_some(change)
}

/// Sets the node up for pods, see [`Network::start`]. Every step can be
/// taken again; the resolver's sockets are taken from `handed` or bound
/// last.
async fn set_up(
    config: &Config,
    (prefix, len): (Ipv6Addr, u8),
    dir: &Path,
    names: &NameTables,
    records: &broadcast::Sender<TrafficRecord>,
    admitted: &Arc<Mutex<Admitted>>,
    handed: &mut Handed,
) -> io::Result<Parts> {
    config.check().map_err(io::Error::other)?;
    remove_old_network(false, dir).await?;
    let handle = devices::connect().await?;
    devices::enable_forwarding()?;
    devices::route_unreachable(&handle, prefix, len).await?;
    devices::dummy_with_addresses(
        &handle,
        DNS_DEVICE,
        &[config.dns_address.into(), config.otlp_address.into()],
    )
    .await?;

    let resolver = Resolver::new(dns_service::Config {
        default_upstreams: config
            .dns_upstreams
            .iter()
            .map(|address| SocketAddr::new(*address, DNS_PORT))
            .collect(),
        http_address: Some(config.otlp_address),
        ..Default::default()
    });
    let tables = names.clone();
    resolver.set_names(move |ids, name| tables.lookup(ids, name));
    let admitting = admitted.clone();
    resolver.set_admit(move |pod_id, addresses| admit(&admitting, pod_id, addresses));
    let address = SocketAddr::new(config.dns_address.into(), DNS_PORT);
    let udp = match handed.0.take() {
        Some(socket) => {
            info!("Network: The resolver takes the UDP socket handed to feosd");
            socket.set_nonblocking(true)?;
            UdpSocket::from_std(socket)?
        }
        None => UdpSocket::bind(address)
            .await
            .map_err(|e| io::Error::new(e.kind(), format!("DNS: bind udp {address}: {e}")))?,
    };
    let tcp = match handed.1.take() {
        Some(listener) => {
            info!("Network: The resolver takes the TCP socket handed to feosd");
            listener.set_nonblocking(true)?;
            TcpListener::from_std(listener)?
        }
        None => TcpListener::bind(address)
            .await
            .map_err(|e| io::Error::new(e.kind(), format!("DNS: bind tcp {address}: {e}")))?,
    };
    // A self-upgrade hands them to the next feosd.
    for fd in [udp.as_fd(), tcp.as_fd()] {
        if let Err(e) = listen_fds::hand_on(fd, listen_fds::DNS) {
            warn!("Network: A self-upgrade will not hand on the resolver's sockets: {e}");
        }
    }
    tokio::spawn(forward_records(
        resolver.subscribe(),
        records.clone(),
        |_| true,
    ));
    let (range, range_len) = config.pod_ipv4_range;
    Ok(Parts {
        prefix: (prefix, len),
        ipv6: Ipv6Addresses::new(dir, prefix, len),
        ipv4: Ipv4Addresses::new(dir, range, range_len),
        resolver,
        sockets: Mutex::new(Some((udp, tcp))),
    })
}

fn log_set_up(config: &Config, (prefix, len): (Ipv6Addr, u8)) {
    let (range, range_len) = config.pod_ipv4_range;
    info!(
        "Network: Pods get addresses of {prefix}/{len} and {range}/{range_len}, DNS at {}, \
         OTLP at {}",
        config.dns_address, config.otlp_address
    );
}

/// [`set_up`], taken again a few times after a failure: netlink may answer
/// a moment later.
async fn set_up_again(
    config: &Config,
    prefix: (Ipv6Addr, u8),
    dir: &Path,
    names: &NameTables,
    records: &broadcast::Sender<TrafficRecord>,
    admitted: &Arc<Mutex<Admitted>>,
    handed: &mut Handed,
) -> io::Result<Parts> {
    let mut attempt = 1;
    loop {
        match set_up(config, prefix, dir, names, records, admitted, handed).await {
            Err(e) if attempt < SET_UP_ATTEMPTS => {
                warn!("Network: Setting the pods' network up failed, trying again: {e}");
                attempt += 1;
                tokio::time::sleep(SET_UP_PAUSE).await;
            }
            result => return result,
        }
    }
}

/// Removes the first version of the network: its bridge and the table
/// `bridge feos`, on a node whose kernel has the bridge family; with
/// `inet`, the table `inet feos` too, which a working network replaces
/// anyway. Removes what the NAT64 version left, too.
async fn remove_old_network(inet: bool, dir: &Path) -> io::Result<()> {
    match nft::delete(Family::Bridge, TABLE) {
        Ok(()) => {}
        // No bridge family, as in feos-host-init's kernel.
        Err(e) if e.kind() == io::ErrorKind::NotFound => {}
        // EOPNOTSUPP, whose text musl gives as "Not supported".
        Err(e) if e.to_string().to_lowercase().contains("not supported") => {}
        Err(e) => warn!("Network: Failed to remove the table bridge {TABLE}: {e}"),
    }
    if inet && let Err(e) = nft::delete(Family::Inet, TABLE) {
        warn!("Network: Failed to remove the table inet {TABLE}: {e}");
    }
    let handle = devices::connect().await?;
    if devices::delete_link(&handle, OLD_BRIDGE).await? {
        info!("Network: Removed the bridge {OLD_BRIDGE} of the IPv4 network");
    }
    remove_old_nat64(&handle, Path::new(OLD_NAT64_PINS), dir).await;
    Ok(())
}

/// Removes what the NAT64 version left on the node: its device, which
/// takes its routes and its program with it, the maps pinned in `pins`,
/// and the counter of its IPv4 pool in `dir`. A failure is logged.
async fn remove_old_nat64(handle: &Handle, pins: &Path, dir: &Path) {
    match devices::delete_link(handle, OLD_NAT64_DEVICE).await {
        Ok(true) => info!("Network: Removed the device {OLD_NAT64_DEVICE} of NAT64"),
        Ok(false) => {}
        Err(e) => warn!("Network: Failed to remove the device {OLD_NAT64_DEVICE}: {e}"),
    }
    remove_old_pins(pins);
    match std::fs::remove_file(dir.join(OLD_NAT64_COUNTER)) {
        Ok(()) => info!("Network: Removed the counter of NAT64's IPv4 pool"),
        Err(e) if e.kind() == io::ErrorKind::NotFound => {}
        Err(e) => warn!("Network: Failed to remove the counter of NAT64's IPv4 pool: {e}"),
    }
}

/// Removes the maps that NAT64 pinned in `dir` on the bpf filesystem, the
/// directory, and its parent if that is empty then. Unlinking a pin needs
/// no bpf(2): the kernel frees a map that nothing holds.
fn remove_old_pins(dir: &Path) {
    let entries = match std::fs::read_dir(dir) {
        Ok(entries) => entries,
        Err(e) if e.kind() == io::ErrorKind::NotFound => return,
        Err(e) => {
            warn!("Network: Failed to read {}: {e}", dir.display());
            return;
        }
    };
    for entry in entries.flatten() {
        if let Err(e) = std::fs::remove_file(entry.path()) {
            warn!("Network: Failed to remove {}: {e}", entry.path().display());
        }
    }
    match std::fs::remove_dir(dir) {
        Ok(()) => info!("Network: Removed NAT64's maps in {}", dir.display()),
        Err(e) => warn!("Network: Failed to remove {}: {e}", dir.display()),
    }
    if let Some(parent) = dir.parent() {
        // Another program's pins may be there.
        let _ = std::fs::remove_dir(parent);
    }
}

/// Whether the record is the flow of a pod's query to the resolver, which
/// the resolver's own record covers.
fn is_dns_flow(record: &TrafficRecord, resolver: IpAddr) -> bool {
    let Some(traffic_record::Record::Flow(flow)) = &record.record else {
        return false;
    };
    flow.tuple.as_ref().is_some_and(|tuple| {
        tuple.destination_port == u32::from(DNS_PORT)
            && tuple.destination_address.parse::<IpAddr>().ok() == Some(resolver)
    })
}

/// Forwards the records that `keep` keeps, until `from` closes. What was
/// lost on the way is counted in the next record's missed, and so is what
/// a record left out counted.
async fn forward_records(
    mut from: broadcast::Receiver<TrafficRecord>,
    to: broadcast::Sender<TrafficRecord>,
    keep: impl Fn(&TrafficRecord) -> bool + Send + 'static,
) {
    let mut missed = 0;
    loop {
        match from.recv().await {
            Ok(mut record) => {
                if !keep(&record) {
                    missed += record.missed;
                    continue;
                }
                record.missed += std::mem::take(&mut missed);
                // Nobody may be listening.
                let _ = to.send(record);
            }
            Err(broadcast::error::RecvError::Lagged(lost)) => missed += lost,
            Err(broadcast::error::RecvError::Closed) => return,
        }
    }
}

/// Which pod an address, of either family, or a TAP device is, for the
/// records.
#[derive(Default)]
struct Directory {
    addresses: RwLock<HashMap<IpAddr, String>>,
    taps: RwLock<HashMap<String, String>>,
    /// The addresses of pods that left, with when, for [`DEPARTED`]: the
    /// ends of their connections come after they left, those that a
    /// delete ends among them. An address that a pod holds is its.
    departed: RwLock<HashMap<IpAddr, (String, Instant)>>,
}

/// How long the records know a pod by its addresses after it left.
const DEPARTED: Duration = Duration::from_secs(300);

impl Directory {
    /// Knows these pods, those with a network, and those that left in the
    /// last [`DEPARTED`].
    fn set(&self, pods: &[&PodInfo]) {
        self.set_at(pods, Instant::now());
    }

    fn set_at(&self, pods: &[&PodInfo], now: Instant) {
        let addresses: HashMap<IpAddr, String> = pods
            .iter()
            .flat_map(|pod| {
                [&pod.ipv6_address, &pod.ipv4_address]
                    .into_iter()
                    .filter_map(|address| address.parse::<IpAddr>().ok())
                    .map(|address| (address, pod.pod_id.clone()))
            })
            .collect();
        let taps = pods
            .iter()
            .map(|pod| (tap_name(&pod.pod_id), pod.pod_id.clone()))
            .collect();
        let left = std::mem::replace(
            &mut *self
                .addresses
                .write()
                .unwrap_or_else(PoisonError::into_inner),
            addresses.clone(),
        );
        *self.taps.write().unwrap_or_else(PoisonError::into_inner) = taps;
        let mut departed = self
            .departed
            .write()
            .unwrap_or_else(PoisonError::into_inner);
        departed.retain(|address, (_, since)| {
            !addresses.contains_key(address) && now.saturating_duration_since(*since) < DEPARTED
        });
        for (address, pod_id) in left {
            if !addresses.contains_key(&address) {
                departed.insert(address, (pod_id, now));
            }
        }
    }

    /// The pod that holds `address` now; none for one that left.
    fn pod_at(&self, address: IpAddr) -> Option<String> {
        self.addresses
            .read()
            .unwrap_or_else(PoisonError::into_inner)
            .get(&address)
            .cloned()
    }
}

impl traffic_service::Pods for Directory {
    fn by_address(&self, address: IpAddr) -> Option<String> {
        let address = address.to_canonical();
        let holder = self
            .addresses
            .read()
            .unwrap_or_else(PoisonError::into_inner)
            .get(&address)
            .cloned();
        holder.or_else(|| {
            self.departed
                .read()
                .unwrap_or_else(PoisonError::into_inner)
                .get(&address)
                .filter(|(_, since)| since.elapsed() < DEPARTED)
                .map(|(pod_id, _)| pod_id.clone())
        })
    }

    fn by_interface(&self, name: &str) -> Option<String> {
        self.taps
            .read()
            .unwrap_or_else(PoisonError::into_inner)
            .get(name)
            .cloned()
    }
}

fn lock<T>(mutex: &Mutex<T>) -> MutexGuard<'_, T> {
    mutex.lock().unwrap_or_else(PoisonError::into_inner)
}

#[cfg(test)]
mod tests {
    use super::*;
    use feos_proto::network_service::{Flow, Tuple};
    use std::fs;
    use traffic_service::Pods as _;

    fn network(config: Config) -> Network {
        let dir = tempfile::tempdir().unwrap();
        let groups = SecurityGroups::open(dir.path().join("groups")).unwrap();
        let names = NameTables::open(dir.path().join("names")).unwrap();
        Network {
            config,
            groups,
            names,
            records: broadcast::channel(4).0,
            dir: dir.path().to_path_buf(),
            parts: OnceLock::new(),
            unready: Mutex::new("not set up".to_string()),
            ready: watch::Sender::new(false),
            handed: Mutex::new((None, None)),
            setting_up: tokio::sync::Mutex::new(()),
            mesh: None,
            mesh_changes: watch::Sender::new(0),
            broken: Mutex::new(None),
            directory: Arc::default(),
            applied: tokio::sync::Mutex::default(),
            requested: AtomicU64::new(0),
            resync: AtomicBool::new(false),
            kernel: nftables(),
            admitted: Arc::default(),
            node_addresses: Mutex::new(Some(vec!["192.0.2.7".parse().unwrap()])),
            collector: Mutex::new(None),
        }
    }

    /// A network whose addresses are kept in `dir`, as if it were set up.
    fn set_up_in(dir: &Path, config: Config) -> Network {
        let (prefix, len) = config.pod_prefix.expect("a pod prefix");
        let (range, range_len) = config.pod_ipv4_range;
        let network = network(config);
        let _ = network.parts.set(Parts {
            prefix: (prefix, len),
            ipv6: Ipv6Addresses::new(dir, prefix, len),
            ipv4: Ipv4Addresses::new(dir, range, range_len),
            resolver: Resolver::new(dns_service::Config::default()),
            sockets: Mutex::new(None),
        });
        network
    }

    fn lab() -> Config {
        Config {
            pod_prefix: Some(("fd00:fe05:1::".parse().unwrap(), 64)),
            ..Config::default()
        }
    }

    /// A pod with a network and these addresses.
    fn pod(id: &str, ipv6: &str, ipv4: &str) -> PodInfo {
        PodInfo {
            pod_id: id.to_string(),
            spec: Some(PodSpec::default()),
            ipv6_address: ipv6.to_string(),
            ipv4_address: ipv4.to_string(),
            ..Default::default()
        }
    }

    fn with_upstreams(upstreams: &[&str]) -> PodNetwork {
        PodNetwork {
            dns_upstreams: upstreams.iter().map(|u| u.to_string()).collect(),
            ..Default::default()
        }
    }

    #[test]
    fn feos_authn_dials_none_of_the_nodes_or_what_no_pod_reaches() {
        let network = network(lab());
        let deny = network.authn_deny_prefixes().unwrap();
        for prefix in [
            "192.0.2.7/32",
            "fd00:fe05:1::/64",
            "127.0.0.0/8",
            "::1/128",
            "169.254.0.0/16",
            "fe80::/10",
        ] {
            assert!(deny.iter().any(|p| p == prefix), "{prefix} in {deny:?}");
        }
        let unique: HashSet<&String> = deny.iter().collect();
        assert_eq!(unique.len(), deny.len());
        // Before the node's addresses are read, there is no list to say.
        *lock(&network.node_addresses) = None;
        assert_eq!(network.authn_deny_prefixes(), None);
    }

    #[test]
    fn a_ula_has_no_default_route() {
        let ula = network_service::Prefix::V6("fc00::".parse().unwrap(), 7);
        assert_eq!(
            routes("fd5e:1b2c:93a0:7::2".parse().unwrap(), 1420),
            [PodRoute {
                destination: ula,
                gateway: "fe80::1".parse().unwrap(),
                mtu: 1420,
            }]
        );
        assert!(routes("2001:db8:1:2::2".parse().unwrap(), 0).is_empty());
        assert!(routes("fe80::2".parse().unwrap(), 0).is_empty());
    }

    #[test]
    fn names_and_macs_come_from_the_pod() {
        let id = "8d99e180-1694-4d94-a42e-097769b89510";
        assert_eq!(tap_name(id), "pod-8d99e180");
        assert!(tap_name(id).len() < libc::IFNAMSIZ);
        assert_eq!(mac_string(mac(id)), "06:00:8d:99:e1:80");
        // A short ID is its TAP device's name (ADR 0019).
        let id = "k7m2q9x4c1b";
        assert_eq!(tap_name(id), "pod-k7m2q9x4c1b");
        assert_eq!(tap_name(id).len(), libc::IFNAMSIZ - 1);
        assert_eq!(mac(id)[..2], [0x06, 0x00]);
    }

    #[test]
    fn flags_are_parsed() {
        assert_eq!(
            parse_pod_prefix("fd00:fe05:1::/64"),
            Ok(("fd00:fe05:1::".parse().unwrap(), 64))
        );
        assert!(parse_pod_prefix("fd00:fe05:1::1/64").is_err(), "host bits");
        assert!(parse_pod_prefix("fd00::/127").is_err(), "no room");
        assert!(parse_pod_prefix("10.0.0.0/8").is_err());
        assert_eq!(
            parse_pod_ipv4_range("169.254.16.0/20"),
            Ok((Ipv4Addr::new(169, 254, 16, 0), 20))
        );
        assert_eq!(
            parse_pod_ipv4_range("10.77.0.0/30"),
            Ok((Ipv4Addr::new(10, 77, 0, 0), 30))
        );
        assert!(parse_pod_ipv4_range("10.77.0.0/31").is_err(), "no room");
        assert!(parse_pod_ipv4_range("10.77.0.1/24").is_err(), "host bits");
        assert!(parse_pod_ipv4_range("fd00::/64").is_err());
        let config = Config::default();
        assert_eq!(config.dns_upstreams.len(), 4);
        assert_eq!(config.dns_address, Ipv4Addr::new(169, 254, 0, 53));
        assert_eq!(config.otlp_address, Ipv4Addr::new(169, 254, 169, 1));
        assert_eq!(config.pod_ipv4_range, (Ipv4Addr::new(169, 254, 16, 0), 20));
        assert_eq!(config.check(), Ok(()));
    }

    #[test]
    fn the_node_holds_neither_the_gateway_nor_a_pods_address() {
        let config = |dns: &str, range: &str| Config {
            dns_address: dns.parse().unwrap(),
            pod_ipv4_range: parse_pod_ipv4_range(range).unwrap(),
            ..Config::default()
        };
        assert_eq!(config("10.77.0.53", "10.78.0.0/20").check(), Ok(()));
        for (dns, range) in [
            // This very gateway may be the node's own network's.
            ("169.254.0.1", "169.254.16.0/20"),
            ("0.0.0.0", "169.254.16.0/20"),
            ("127.0.0.53", "169.254.16.0/20"),
            ("224.0.0.53", "169.254.16.0/20"),
            ("255.255.255.255", "169.254.16.0/20"),
            ("169.254.0.53", "169.254.0.0/16"),
            ("169.254.0.53", "169.254.0.0/24"),
            ("10.77.0.53", "169.254.0.0/30"),
        ] {
            assert!(config(dns, range).check().is_err(), "{dns} and {range}");
        }
        // OTLP's address, as the resolver's, and neither it nor a metadata
        // service's nor denied.
        let otlp = |otlp: &str, range: &str, denied: &[&str]| Config {
            otlp_address: otlp.parse().unwrap(),
            pod_ipv4_range: parse_pod_ipv4_range(range).unwrap(),
            deny_prefixes: denied.iter().map(|p| p.parse().unwrap()).collect(),
            ..Config::default()
        };
        assert_eq!(
            otlp("169.254.169.1", "169.254.16.0/20", &[]).check(),
            Ok(())
        );
        assert_eq!(otlp("10.77.0.17", "169.254.16.0/20", &[]).check(), Ok(()));
        for (address, range, denied) in [
            ("169.254.0.1", "169.254.16.0/20", &[][..]),
            ("169.254.0.53", "169.254.16.0/20", &[]),
            ("169.254.169.254", "169.254.16.0/20", &[]),
            ("0.0.0.0", "169.254.16.0/20", &[]),
            ("127.0.0.1", "169.254.16.0/20", &[]),
            ("169.254.16.9", "169.254.16.0/20", &[]),
            ("169.254.169.1", "169.254.0.0/16", &[]),
            ("169.254.169.1", "169.254.16.0/20", &["169.254.169.0/24"]),
            ("169.254.169.1", "169.254.16.0/20", &["169.254.169.1/32"]),
        ] {
            assert!(
                otlp(address, range, denied).check().is_err(),
                "{address} and {range}, denied {denied:?}"
            );
        }
    }

    #[test]
    fn upstreams_a_pod_may_not_reach_are_refused() {
        let network = network(Config {
            pod_prefix: Some(("fd00:fe05:1::".parse().unwrap(), 64)),
            pod_ipv4_range: (Ipv4Addr::new(10, 77, 0, 0), 20),
            deny_prefixes: vec![
                "169.254.169.254/32".parse().unwrap(),
                "2001:db8::/32".parse().unwrap(),
                "100.64.0.0/10".parse().unwrap(),
            ],
            ..Config::default()
        });
        let check = |upstreams: &[&str]| network.upstreams(&with_upstreams(upstreams));
        assert_eq!(
            check(&["2606:4700:4700::1111", "9.9.9.9"]).unwrap(),
            [
                "[2606:4700:4700::1111]:53".parse().unwrap(),
                "9.9.9.9:53".parse().unwrap()
            ]
        );
        for refused in [
            "169.254.0.53",
            "169.254.0.1",
            "100.64.1.1",
            "2001:db8::53",
            "127.0.0.1",
            "::1",
            "fe80::1",
            "fd00:fe05:1::2",
            "10.77.0.9",
            "192.0.2.7",
            "dns.google",
        ] {
            let error = check(&[refused]).unwrap_err();
            assert_eq!(error.code(), tonic::Code::InvalidArgument, "{refused}");
        }
        let spec = PodSpec {
            network: Some(PodNetwork {
                security_groups: vec!["a/b".to_string()],
                ..Default::default()
            }),
            ..Default::default()
        };
        assert!(network.check(&spec).is_err(), "a bad group ID");
        let tables = |ids: &[&str]| PodSpec {
            network: Some(PodNetwork {
                name_tables: ids.iter().map(|id| id.to_string()).collect(),
                ..Default::default()
            }),
            ..Default::default()
        };
        network.check(&tables(&["env-1", "sbx-1"])).unwrap();
        for bad in [&["a/b"][..], &["env-1", "env-1"], &[""]] {
            let error = network.check(&tables(bad)).unwrap_err();
            assert_eq!(error.code(), tonic::Code::InvalidArgument, "{bad:?}");
        }
    }

    #[test]
    fn denied_has_the_node_and_the_pods_ipv4() {
        let network = network(Config {
            deny_prefixes: vec!["169.254.169.254/32".parse().unwrap()],
            pod_ipv4_range: (Ipv4Addr::new(10, 77, 0, 0), 20),
            ..Config::default()
        });
        let node = ["192.0.2.7".parse().unwrap(), "2001:db8::7".parse().unwrap()];
        assert_eq!(
            network.denied(&node),
            [
                "169.254.169.254/32".parse().unwrap(),
                "192.0.2.7/32".parse().unwrap(),
                "2001:db8::7/128".parse().unwrap(),
                "10.77.0.0/20".parse().unwrap(),
            ]
        );
        assert_eq!(
            self::tests::network(Config::default()).denied(&[]),
            ["169.254.16.0/20".parse().unwrap()]
        );
        let rules = network.rules();
        assert_eq!(rules.dns, "169.254.0.53".parse::<IpAddr>().unwrap());
        assert_eq!(rules.ipv4_range, (Ipv4Addr::new(10, 77, 0, 0), 20));
    }

    #[test]
    fn without_a_prefix_pods_with_a_network_fail() {
        let network = network(Config::default());
        let mut info = PodInfo::default();
        let error = network.allocate(std::iter::empty(), &mut info).unwrap_err();
        assert_eq!(error.code(), tonic::Code::FailedPrecondition);
        network.fail("nftables: no".to_string());
        assert_eq!(network.parts().err().unwrap().message(), "nftables: no");
    }

    #[test]
    fn a_pod_gets_an_address_of_each_family() {
        let dir = tempfile::tempdir().unwrap();
        let network = set_up_in(dir.path(), lab());
        let others = [
            pod(
                "11111111-0000-0000-0000-000000000001",
                "fd00:fe05:1::2",
                "169.254.16.1",
            ),
            // Without a network, its addresses are no pod's.
            PodInfo {
                spec: Some(PodSpec {
                    network: Some(PodNetwork {
                        none: true,
                        ..Default::default()
                    }),
                    ..Default::default()
                }),
                ..pod("22222222-0000-0000-0000-000000000000", "", "169.254.16.2")
            },
        ];
        let mut info = pod("33333333-0000-0000-0000-000000000000", "", "");
        network.allocate(others.iter(), &mut info).unwrap();
        assert_eq!(
            (info.ipv6_address.as_str(), info.ipv4_address.as_str()),
            ("fd00:fe05:1::3", "169.254.16.2")
        );
        // A pod whose ID starts as another's would share its TAP device.
        let mut twin = pod("11111111-0000-0000-0000-000000000009", "", "");
        let error = network.allocate(others.iter(), &mut twin).unwrap_err();
        assert_eq!(error.code(), tonic::Code::AlreadyExists);
        // Short IDs do not: their TAP devices are named by all of them.
        let others = [
            pod("a1111111111", "fd00:fe05:1::2", "169.254.16.1"),
            pod(
                "a1111111-0000-0000-0000-000000000000",
                "fd00:fe05:1::3",
                "169.254.16.2",
            ),
        ];
        let mut info = pod("a1111111112", "", "");
        network.allocate(others.iter(), &mut info).unwrap();
        assert_eq!(info.ipv6_address, "fd00:fe05:1::4");
    }

    #[test]
    fn a_deleted_pods_ipv4_address_comes_round_last() {
        let dir = tempfile::tempdir().unwrap();
        let network = set_up_in(
            dir.path(),
            Config {
                pod_ipv4_range: (Ipv4Addr::new(10, 77, 0, 0), 30),
                ..lab()
            },
        );
        let ids = [
            "11111111-0000-0000-0000-000000000000",
            "22222222-0000-0000-0000-000000000000",
            "33333333-0000-0000-0000-000000000000",
        ];
        let mut pods: Vec<PodInfo> = Vec::new();
        for id in &ids[..2] {
            let mut info = pod(id, "", "");
            network.allocate(pods.iter(), &mut info).unwrap();
            pods.push(info);
        }
        assert_eq!(pods[1].ipv4_address, "10.77.0.2");
        let mut third = pod(ids[2], "", "");
        let error = network.allocate(pods.iter(), &mut third).unwrap_err();
        assert_eq!(error.code(), tonic::Code::ResourceExhausted);
        let deleted = pods.remove(0);
        network.release(&deleted);
        network.allocate(pods.iter(), &mut third).unwrap();
        assert_eq!(third.ipv4_address, "10.77.0.1");
        // Its IPv6 address never comes round.
        assert_eq!(third.ipv6_address, "fd00:fe05:1::5");
    }

    #[test]
    fn pods_kept_from_before_get_what_they_lack() {
        let dir = tempfile::tempdir().unwrap();
        let network = set_up_in(dir.path(), lab());
        let mut kept = vec![
            pod("a", "fd00:fe05:1::2", "169.254.16.1"),
            // An address of the first version's pool.
            pod("b", "fd00:fe05:1::3", "10.200.0.5"),
            // IPv6 only.
            pod("c", "fd00:fe05:1::4", ""),
            // The first version's: neither.
            pod("d", "", ""),
            // Another's IPv4 address.
            pod("e", "fd00:fe05:1::5", "169.254.16.1"),
            PodInfo {
                spec: Some(PodSpec {
                    network: Some(PodNetwork {
                        none: true,
                        ..Default::default()
                    }),
                    ..Default::default()
                }),
                ..pod("f", "", "10.200.0.6")
            },
        ];
        assert_eq!(network.adopt(&mut kept), ["b", "c", "d", "e"]);
        let addresses: Vec<(&str, &str)> = kept
            .iter()
            .map(|pod| (pod.ipv6_address.as_str(), pod.ipv4_address.as_str()))
            .collect();
        assert_eq!(
            addresses,
            [
                ("fd00:fe05:1::2", "169.254.16.1"),
                ("fd00:fe05:1::3", "169.254.16.2"),
                ("fd00:fe05:1::4", "169.254.16.3"),
                ("fd00:fe05:1::6", "169.254.16.4"),
                ("fd00:fe05:1::5", "169.254.16.5"),
                ("", "10.200.0.6"),
            ]
        );
        // A second start changes nothing.
        assert!(network.adopt(&mut kept).is_empty());
        assert_eq!(
            fs::read_to_string(dir.path().join("ipv4-addresses")).unwrap(),
            "next 169.254.16.6\n"
        );
    }

    #[tokio::test]
    async fn a_pod_without_its_addresses_is_not_attached() {
        let dir = tempfile::tempdir().unwrap();
        let network = set_up_in(dir.path(), lab());
        for (ipv6, ipv4) in [
            ("fd00:fe05:1::2", ""),
            ("fd00:fe05:1::2", "10.200.0.5"),
            ("", "169.254.16.1"),
        ] {
            let info = pod("11111111-0000-0000-0000-000000000000", ipv6, ipv4);
            let error = network.attach(&info).await.unwrap_err();
            assert_eq!(
                error.code(),
                tonic::Code::FailedPrecondition,
                "{ipv6} {ipv4}"
            );
        }
        let mut none = pod("11111111-0000-0000-0000-000000000000", "", "");
        none.spec = Some(PodSpec {
            network: Some(PodNetwork {
                none: true,
                ..Default::default()
            }),
            ..Default::default()
        });
        assert_eq!(network.attach(&none).await.unwrap(), None);
    }

    #[test]
    fn a_pods_egress_names_come_from_its_record_and_are_checked() {
        let restricted = PodNetwork {
            restrict_egress_names: true,
            egress_domains: vec!["api.stripe.com".to_string(), "*.example.com".to_string()],
            ..Default::default()
        };
        assert_eq!(
            egress(&restricted),
            Egress::Names(vec![
                "api.stripe.com".to_string(),
                "*.example.com".to_string()
            ])
        );
        let none = PodNetwork {
            restrict_egress_names: true,
            ..Default::default()
        };
        assert_eq!(egress(&none), Egress::Names(Vec::new()));
        // Not restricted: every name, whatever it lists.
        let open = PodNetwork {
            egress_domains: vec!["api.stripe.com".to_string()],
            ..Default::default()
        };
        assert_eq!(egress(&open), Egress::Any);

        let network = network(lab());
        let spec = |network: PodNetwork| PodSpec {
            network: Some(network),
            ..Default::default()
        };
        network.check(&spec(restricted)).unwrap();
        for bad in ["a.*.example.com", "https://api.example.com", ""] {
            let network_spec = spec(PodNetwork {
                restrict_egress_names: true,
                egress_domains: vec![bad.to_string()],
                ..Default::default()
            });
            let error = network.check(&network_spec).unwrap_err();
            assert_eq!(error.code(), tonic::Code::InvalidArgument, "{bad:?}");
        }
    }

    #[test]
    fn admitted_addresses_are_kept_until_their_time_is_up() {
        let now = Instant::now();
        let five = Duration::from_secs(300);
        let v4: IpAddr = "192.0.2.7".parse().unwrap();
        let v6: IpAddr = "2001:db8::7".parse().unwrap();
        let mut admitted = Admitted::default();
        // New addresses are written.
        assert_eq!(
            admitted.admit("pod-a", &[(v4, five), (v6, five)], now),
            [(v4, five), (v6, five)]
        );
        // Answered again soon: nothing to write; once the time grows by
        // ADMIT_AGAIN, again; a longer TTL at once.
        let soon = now + Duration::from_secs(3);
        assert!(admitted.admit("pod-a", &[(v4, five)], soon).is_empty());
        let later = now + ADMIT_AGAIN;
        assert_eq!(admitted.admit("pod-a", &[(v4, five)], later), [(v4, five)]);
        let hour = Duration::from_secs(3600);
        assert_eq!(admitted.admit("pod-a", &[(v6, hour)], soon), [(v6, hour)]);

        // The table takes what has time left, of the pods restricted
        // alone; one restricted with nothing yet has its sets all the same.
        let restricted = BTreeSet::from(["pod-a".to_string(), "pod-b".to_string()]);
        let at = now + Duration::from_secs(100);
        let named = admitted.named(&restricted, at);
        assert_eq!(
            named,
            rules::Named::from([
                (
                    "pod-a".to_string(),
                    vec![
                        (v4, five + ADMIT_AGAIN - Duration::from_secs(100)),
                        (v6, hour + Duration::from_secs(3) - Duration::from_secs(100)),
                    ]
                ),
                ("pod-b".to_string(), Vec::new()),
            ])
        );
        // Timed out, an address is gone; a pod no longer restricted, or
        // forgotten, has nothing.
        let named = admitted.named(&restricted, now + Duration::from_secs(400));
        assert_eq!(named["pod-a"].len(), 1);
        admitted.admit("pod-c", &[(v4, five)], now);
        assert!(!admitted.named(&restricted, now).contains_key("pod-c"));
        assert!(admitted.admit("pod-c", &[(v4, five)], now).len() == 1);
        admitted.forget("pod-a");
        assert!(admitted.named(&restricted, now)["pod-a"].is_empty());
    }

    #[test]
    fn a_pod_is_admitted_so_many_addresses_at_most() {
        let now = Instant::now();
        let five = Duration::from_secs(300);
        let many: Vec<(IpAddr, Duration)> = (0..MAX_ADMITTED as u32 + 2)
            .map(|i| (IpAddr::V4(Ipv4Addr::from(0xc633_0000 + i)), five))
            .collect();
        let mut admitted = Admitted::default();
        assert_eq!(admitted.admit("pod-a", &many, now).len(), MAX_ADMITTED);
        // Those it has are refreshed still; once they time out, there is
        // room again.
        let later = now + ADMIT_AGAIN;
        assert_eq!(admitted.admit("pod-a", &many[..1], later).len(), 1);
        let after = now + five + Duration::from_secs(1);
        assert_eq!(
            admitted.admit("pod-a", &many[MAX_ADMITTED..], after).len(),
            2
        );
    }

    #[test]
    fn the_directory_knows_pods_by_both_addresses_and_tap() {
        let directory = Directory::default();
        let pods = [
            pod(
                "aaaaaaaa-0000-0000-0000-000000000000",
                "fd00::2",
                "169.254.16.1",
            ),
            pod("bbbbbbbb-0000-0000-0000-000000000000", "fd00::3", ""),
            pod("k7m2q9x4c1b", "fd00::5", "169.254.16.5"),
        ];
        directory.set(&pods.iter().collect::<Vec<_>>());
        let id = |address: &str| directory.by_address(address.parse().unwrap());
        let a = Some(pods[0].pod_id.clone());
        assert_eq!(id("fd00::2"), a);
        assert_eq!(id("169.254.16.1"), a);
        assert_eq!(id("::ffff:169.254.16.1"), a);
        assert_eq!(id("fd00::3"), Some(pods[1].pod_id.clone()));
        assert_eq!(id("169.254.16.2"), None);
        assert_eq!(directory.by_interface("pod-aaaaaaaa"), a);
        assert_eq!(
            directory.by_interface("pod-k7m2q9x4c1b"),
            Some(pods[2].pod_id.clone())
        );
        assert_eq!(directory.by_interface("eth0"), None);

        // A pod that left is known by its addresses for a while: the ends
        // of its connections come after it left.
        let now = Instant::now();
        directory.set_at(&[&pods[1]], now);
        assert_eq!(id("fd00::2"), a);
        assert_eq!(id("::ffff:169.254.16.1"), a);
        assert_eq!(directory.by_interface("pod-aaaaaaaa"), None);
        // A pod that holds the address is its.
        let c = pod(
            "cccccccc-0000-0000-0000-000000000000",
            "fd00::4",
            "169.254.16.1",
        );
        directory.set_at(&[&pods[1], &c], now);
        assert_eq!(id("169.254.16.1"), Some(c.pod_id.clone()));
        directory.set_at(&[&pods[1]], now);
        assert_eq!(id("169.254.16.1"), Some(c.pod_id.clone()));
        assert_eq!(id("fd00::2"), a);
        // Until it has been gone too long.
        directory.set_at(&[&pods[1]], now + DEPARTED);
        assert_eq!(id("fd00::2"), None);
        assert_eq!(id("169.254.16.1"), None);
        assert_eq!(id("fd00::4"), None);
        let long_ago = Instant::now().checked_sub(DEPARTED).unwrap();
        directory.set_at(&[], long_ago);
        assert_eq!(id("fd00::3"), None);
    }

    #[tokio::test]
    async fn dns_flows_are_left_to_the_resolver() {
        let flow = |destination: &str, port: u32, missed: u64| TrafficRecord {
            pod_id: "a".to_string(),
            missed,
            record: Some(traffic_record::Record::Flow(Flow {
                tuple: Some(Tuple {
                    protocol: 17,
                    destination_address: destination.to_string(),
                    destination_port: port,
                    ..Default::default()
                }),
                ..Default::default()
            })),
            ..Default::default()
        };
        let resolver = IpAddr::V4(dns_service::ADDRESS);
        assert!(is_dns_flow(&flow("169.254.0.53", 53, 0), resolver));
        assert!(!is_dns_flow(&flow("169.254.0.53", 853, 0), resolver));
        assert!(!is_dns_flow(&flow("8.8.8.8", 53, 0), resolver));

        let (from, receiver) = broadcast::channel(8);
        let (to, mut records) = broadcast::channel(8);
        let forwarding = tokio::spawn(forward_records(receiver, to, move |record| {
            !is_dns_flow(record, resolver)
        }));
        from.send(flow("169.254.0.53", 53, 2)).unwrap();
        from.send(flow("8.8.8.8", 53, 1)).unwrap();
        drop(from);
        forwarding.await.unwrap();
        let record = records.recv().await.unwrap();
        // What was left out counts as missed.
        assert_eq!(record.missed, 3);
        assert!(records.try_recv().is_err());
    }

    #[test]
    fn nat64s_pins_go() {
        let bpffs = tempfile::tempdir().unwrap();
        let feos = bpffs.path().join("feos");
        let pins = feos.join("nat64");
        fs::create_dir_all(&pins).unwrap();
        for map in ["nat64_pod_ipv4", "nat64_ipv4_pod", "nat64_stats"] {
            fs::write(pins.join(map), "").unwrap();
        }
        // Another program's pins keep the parent.
        fs::write(feos.join("other"), "").unwrap();
        remove_old_pins(&pins);
        assert!(!pins.exists());
        assert!(feos.join("other").exists());

        fs::remove_file(feos.join("other")).unwrap();
        fs::create_dir(&pins).unwrap();
        remove_old_pins(&pins);
        assert!(!feos.exists());
        // Nothing to remove.
        remove_old_pins(&pins);
    }

    /// Removes a NAT64 device, its pins and its counter. Needs
    /// CAP_NET_ADMIN, in a network namespace of its own:
    /// `sudo unshare -n <the test binary> --ignored nat64s_device_goes`.
    #[tokio::test]
    #[ignore]
    async fn nat64s_device_goes() {
        let alone = fs::read_to_string("/proc/self/net/dev").is_ok_and(|dev| {
            dev.lines()
                .skip(2)
                .all(|line| line.trim_start().starts_with("lo:"))
        });
        assert!(alone, "run this in a network namespace of its own");
        let handle = devices::connect().await.unwrap();
        handle
            .link()
            .add(rtnetlink::LinkDummy::new(OLD_NAT64_DEVICE).build())
            .execute()
            .await
            .unwrap();
        let bpffs = tempfile::tempdir().unwrap();
        let pins = bpffs.path().join("feos/nat64");
        fs::create_dir_all(&pins).unwrap();
        fs::write(pins.join("nat64_stats"), "").unwrap();
        let dir = tempfile::tempdir().unwrap();
        fs::write(dir.path().join(OLD_NAT64_COUNTER), "10.200.0.9").unwrap();
        fs::write(dir.path().join("next-ipv6-address"), "7").unwrap();

        remove_old_nat64(&handle, &pins, dir.path()).await;
        assert!(!devices::delete_link(&handle, OLD_NAT64_DEVICE)
            .await
            .unwrap());
        assert!(!bpffs.path().join("feos").exists());
        assert!(!dir.path().join(OLD_NAT64_COUNTER).exists());
        assert!(dir.path().join("next-ipv6-address").exists());
        // Again, with nothing left.
        remove_old_nat64(&handle, &pins, dir.path()).await;
    }

    /// A pod of the default group with addresses of `lab`'s prefix, the
    /// `n`th.
    fn numbered(n: usize) -> PodInfo {
        pod(
            &format!("{n:08x}-0000-4000-8000-000000000000"),
            &Ipv6Addr::from(
                u128::from(Ipv6Addr::new(0xfd00, 0xfe05, 1, 0, 0, 0, 0, 2)) + n as u128,
            )
            .to_string(),
            &Ipv4Addr::from(u32::from(Ipv4Addr::new(169, 254, 16, 2)) + n as u32).to_string(),
        )
    }

    /// Whether this process has a network namespace of its own: no device
    /// but loopback and the fallback devices of tunnel modules, as
    /// `rules`' tests have it.
    fn namespaced() -> bool {
        const FALLBACK: [&str; 9] = [
            "tunl0", "sit0", "ip6tnl0", "gre0", "gretap0", "erspan0", "ip_vti0", "ip6_vti0",
            "ip6gre0",
        ];
        fs::read_to_string("/proc/self/net/dev").is_ok_and(|dev| {
            dev.lines().skip(2).all(|line| {
                let name = line.trim_start().split(':').next().unwrap_or_default();
                name == "lo" || FALLBACK.contains(&name)
            })
        })
    }

    fn median(mut times: Vec<Duration>) -> f64 {
        times.sort();
        times[times.len() / 2].as_secs_f64() * 1000.0
    }

    /// Times a write of the pods' rules for a create and for a delete,
    /// with so many pods on the node. Needs CAP_NET_ADMIN, in a network
    /// namespace of its own: `sudo unshare -n <the test binary> --ignored
    /// --nocapture writes_are_timed`.
    #[tokio::test(flavor = "multi_thread")]
    #[ignore]
    async fn writes_are_timed() {
        assert!(namespaced(), "run this in a network namespace of its own");
        const WRITES: usize = 21;
        for n in [0, 100, 500, 1000, 2000] {
            let dir = tempfile::tempdir().unwrap();
            let mut network = set_up_in(dir.path(), lab());
            // The kernel's part of each write.
            let kernel = Arc::new(Mutex::new(Vec::new()));
            let (inner, spent) = (nftables(), kernel.clone());
            network.kernel = Arc::new(move |write| {
                let start = Instant::now();
                let written = inner(write);
                lock(&spent).push(start.elapsed());
                written
            });
            let mut pods: Vec<PodInfo> = (0..n).map(numbered).collect();
            let time = async |pods: &Vec<PodInfo>| {
                lock(&kernel).clear();
                let start = Instant::now();
                network.apply(|| pods.clone()).await.unwrap();
                (start.elapsed(), lock(&kernel).iter().sum::<Duration>())
            };
            let first = time(&pods).await;
            let (mut creates, mut deletes) = (Vec::new(), Vec::new());
            for k in 0..WRITES {
                pods.push(numbered(n + k));
                creates.push(time(&pods).await);
            }
            for _ in 0..WRITES {
                pods.pop();
                deletes.push(time(&pods).await);
            }
            // Back where it started: two chains a pod, and the six others.
            let chains = nft::chains(Family::Inet, TABLE).unwrap();
            assert_eq!(chains.len(), 2 * n + 6);
            let both = |times: Vec<(Duration, Duration)>| {
                let (all, kernel): (Vec<_>, Vec<_>) = times.into_iter().unzip();
                format!("{:.2} ms (kernel {:.2} ms)", median(all), median(kernel))
            };
            println!(
                "{n} pods: first {}, create {}, delete {} (medians of {WRITES})",
                both(vec![first]),
                both(creates),
                both(deletes)
            );
        }
        nft::delete(Family::Inet, TABLE).unwrap();
    }

    /// Times what a create does on the network with so many pods attached
    /// on the node: a new pod's address (`allocate`) and its attach, of
    /// which its netlink socket and the listing of its TAP device's
    /// addresses; an attach again, as a resume does; a write's reading of
    /// the node's addresses, and the write. Needs CAP_NET_ADMIN, in a
    /// network namespace of its own: `sudo unshare -n <the test binary>
    /// --ignored --nocapture attaches_are_timed`.
    #[tokio::test(flavor = "multi_thread")]
    #[ignore]
    async fn attaches_are_timed() {
        assert!(namespaced(), "run this in a network namespace of its own");
        const ATTACHES: usize = 21;
        let dir = tempfile::tempdir().unwrap();
        let network = set_up_in(dir.path(), lab());
        let handle = devices::connect().await.unwrap();
        // The node's own devices: an uplink with an address of each
        // family, and the resolver's.
        handle
            .link()
            .add(rtnetlink::LinkDummy::new("uplink").build())
            .execute()
            .await
            .unwrap();
        let uplink = devices::index(&handle, "uplink").await.unwrap();
        devices::up(&handle, uplink, "uplink").await.unwrap();
        for (address, len) in [("192.0.2.7", 24), ("2001:db8::7", 64)] {
            handle
                .address()
                .add(uplink, address.parse().unwrap(), len)
                .execute()
                .await
                .unwrap();
        }
        let config = &network.config;
        devices::dummy_with_addresses(
            &handle,
            DNS_DEVICE,
            &[config.dns_address.into(), config.otlp_address.into()],
        )
        .await
        .unwrap();
        let ms = |times: &[Duration]| median(times.to_vec());
        let mut attached = 0;
        for n in [0, 300, 900, 1800] {
            while attached < n {
                network.attach(&numbered(attached)).await.unwrap();
                attached += 1;
            }
            let pods: Vec<PodInfo> = (0..n).map(numbered).collect();
            let mut times: [Vec<Duration>; 7] = Default::default();
            for k in 0..ATTACHES {
                let mut info = pod(&numbered(n + k).pod_id, "", "");
                let start = Instant::now();
                network.allocate(pods.iter(), &mut info).unwrap();
                times[0].push(start.elapsed());
                let start = Instant::now();
                network.attach(&info).await.unwrap().unwrap();
                times[1].push(start.elapsed());
                let start = Instant::now();
                let own = devices::connect_strict().await.unwrap();
                times[2].push(start.elapsed());
                let tap = tap_name(&info.pod_id);
                let index = devices::index(&own, &tap).await.unwrap();
                let start = Instant::now();
                let listed = devices::addresses(&own, index).await.unwrap();
                times[3].push(start.elapsed());
                assert_eq!(listed.len(), 3, "{listed:?}");
                let start = Instant::now();
                network.attach(&info).await.unwrap().unwrap();
                times[4].push(start.elapsed());
                let start = Instant::now();
                let node = devices::node_addresses().await.unwrap();
                times[5].push(start.elapsed());
                assert_eq!(node.len(), 4, "{node:?}");
                let mut with = pods.clone();
                with.push(info.clone());
                let start = Instant::now();
                network.apply(|| with).await.unwrap();
                times[6].push(start.elapsed());
            }
            for k in 0..ATTACHES {
                microvm_service::vmm::jail::tap::delete(&tap_name(&numbered(n + k).pod_id))
                    .unwrap();
            }
            println!(
                "{n} pods: allocate {:.2} ms, attach {:.2} ms (netlink socket {:.2} ms, \
                 its TAP's addresses {:.2} ms), again {:.2} ms, the node's addresses {:.2} ms, \
                 the rules {:.2} ms (medians of {ATTACHES})",
                ms(&times[0]),
                ms(&times[1]),
                ms(&times[2]),
                ms(&times[3]),
                ms(&times[4]),
                ms(&times[5]),
                ms(&times[6]),
            );
        }
        for k in 0..attached {
            microvm_service::vmm::jail::tap::delete(&tap_name(&numbered(k).pod_id)).unwrap();
        }
        nft::delete(Family::Inet, TABLE).unwrap();
    }

    use feos_proto::network_service as proto;

    /// The table in a kernel as a test's writes leave it. Edits are
    /// checked as the kernel checks them, what they refer to is there and
    /// what they delete is referred to no more, and apply whole or not at
    /// all.
    #[derive(Default)]
    struct Simulated {
        table: Option<Table>,
        replaces: usize,
        edits: usize,
        /// The kinds of the next writes that fail, in order: a write fails
        /// if it is of the first, "replace" or "edit".
        fail: std::collections::VecDeque<&'static str>,
        /// How long a write takes.
        delay: Duration,
        /// The pods in the table after each write.
        pods: Vec<usize>,
    }

    fn simulated(state: &Arc<Mutex<Simulated>>) -> Kernel {
        let state = state.clone();
        Arc::new(move |write| {
            let delay = lock(&state).delay;
            std::thread::sleep(delay);
            let mut state = lock(&state);
            let kind = match write {
                Write::Replace(_) => "replace",
                Write::Edit(..) => "edit",
            };
            if state.fail.front() == Some(&kind) {
                state.fail.pop_front();
                return Err(io::Error::other(format!("{kind} fails")));
            }
            let table = match write {
                Write::Replace(table) => {
                    state.replaces += 1;
                    table.clone()
                }
                Write::Edit(_, edits) => {
                    let mut table = state
                        .table
                        .clone()
                        .ok_or_else(|| io::Error::new(io::ErrorKind::NotFound, "no table"))?;
                    for edit in edits {
                        simulate(&mut table, edit)?;
                    }
                    state.edits += 1;
                    table
                }
            };
            let pods = table
                .sets
                .iter()
                .find(|set| set.name == rules::POD_OUT)
                .map_or(0, |map| map.elements.len());
            state.pods.push(pods);
            state.table = Some(table);
            Ok(())
        })
    }

    /// What a rule refers to: sets and chains.
    fn references(rule: &[nft::Expr]) -> impl Iterator<Item = &String> {
        rule.iter().filter_map(|expr| match expr {
            nft::Expr::Lookup { set, .. } => Some(set),
            nft::Expr::Vmap { map } => Some(map),
            nft::Expr::Verdict(nft::Verdict::Jump(chain) | nft::Verdict::Goto(chain)) => {
                Some(chain)
            }
            _ => None,
        })
    }

    fn simulate(table: &mut Table, edit: &Edit) -> io::Result<()> {
        let error = |kind: io::ErrorKind, what: String| Err(io::Error::new(kind, what));
        let chains: Vec<String> = table.chains.iter().map(|c| c.name.clone()).collect();
        let sets: Vec<String> = table.sets.iter().map(|s| s.name.clone()).collect();
        let refers = |name: &String| {
            table
                .chains
                .iter()
                .flat_map(|chain| &chain.rules)
                .any(|rule| references(rule).any(|r| r == name))
                || table.sets.iter().flat_map(|set| &set.elements).any(|e| {
                    matches!(&e.verdict,
                    Some(nft::Verdict::Goto(c) | nft::Verdict::Jump(c)) if c == name)
                })
        };
        match edit {
            Edit::AddSet(set) => {
                if sets.contains(&set.name) {
                    return error(io::ErrorKind::AlreadyExists, set.name.clone());
                }
                table.sets.push(set.clone());
            }
            Edit::AddChain(chain) => {
                if chains.contains(&chain.name) {
                    return error(io::ErrorKind::AlreadyExists, chain.name.clone());
                }
                for name in chain.rules.iter().flat_map(|rule| references(rule)) {
                    if !sets.contains(name) && !chains.contains(name) {
                        return error(io::ErrorKind::NotFound, name.clone());
                    }
                }
                table.chains.push(chain.clone());
            }
            Edit::DeleteChain(name) => {
                if !chains.contains(name) {
                    return error(io::ErrorKind::NotFound, name.clone());
                }
                let others = table.chains.iter().filter(|chain| chain.name != *name);
                let jumped = others
                    .flat_map(|chain| &chain.rules)
                    .any(|rule| references(rule).any(|r| r == name));
                let mapped = table.sets.iter().flat_map(|set| &set.elements).any(|e| {
                    matches!(&e.verdict,
                    Some(nft::Verdict::Goto(c) | nft::Verdict::Jump(c)) if c == name)
                });
                if jumped || mapped {
                    return error(io::ErrorKind::ResourceBusy, name.clone());
                }
                table.chains.retain(|chain| chain.name != *name);
            }
            Edit::DeleteSet(name) => {
                if !sets.contains(name) {
                    return error(io::ErrorKind::NotFound, name.clone());
                }
                if refers(name) {
                    return error(io::ErrorKind::ResourceBusy, name.clone());
                }
                table.sets.retain(|set| set.name != *name);
            }
            Edit::Elements(op) => {
                let name = match op {
                    ElementOp::Add { set, .. }
                    | ElementOp::Delete { set, .. }
                    | ElementOp::Flush { set } => set,
                };
                let Some(set) = table.sets.iter_mut().find(|set| set.name == *name) else {
                    return error(io::ErrorKind::NotFound, name.clone());
                };
                let span =
                    |e: &nft::Element| (e.key.clone(), e.last.clone().unwrap_or(e.key.clone()));
                match op {
                    ElementOp::Add { elements, .. } => {
                        for element in elements {
                            if let Some(nft::Verdict::Goto(chain)) = &element.verdict
                                && !chains.contains(chain)
                            {
                                return error(io::ErrorKind::NotFound, chain.clone());
                            }
                            let same =
                                |e: &nft::Element| e.key == element.key && e.last == element.last;
                            if let Some(there) = set.elements.iter_mut().find(|e| same(e)) {
                                there.timeout = element.timeout;
                                continue;
                            }
                            let (first, last) = span(element);
                            let overlaps = set.elements.iter().any(|e| {
                                let (f, l) = span(e);
                                f <= last && first <= l
                            });
                            if set.interval && overlaps {
                                return error(io::ErrorKind::AlreadyExists, name.clone());
                            }
                            set.elements.push(element.clone());
                        }
                    }
                    ElementOp::Delete { elements, .. } => {
                        for element in elements {
                            let at = set
                                .elements
                                .iter()
                                .position(|e| e.key == element.key && e.last == element.last);
                            match at {
                                Some(at) => {
                                    set.elements.remove(at);
                                }
                                None => return error(io::ErrorKind::NotFound, name.clone()),
                            }
                        }
                    }
                    ElementOp::Flush { .. } => set.elements.clear(),
                }
            }
        }
        Ok(())
    }

    /// A table in an order of its own: sets and chains by name, elements by
    /// key, without timeouts, which count from when they were written.
    fn normalized(state: &Arc<Mutex<Simulated>>) -> Table {
        let mut table = lock(state).table.clone().expect("a table");
        table.sets.sort_by(|a, b| a.name.cmp(&b.name));
        for set in &mut table.sets {
            for element in &mut set.elements {
                element.timeout = None;
            }
            set.elements
                .sort_by(|a, b| (&a.key, &a.last).cmp(&(&b.key, &b.last)));
        }
        table.chains.sort_by(|a, b| a.name.cmp(&b.name));
        table
    }

    fn rule(
        direction: proto::Direction,
        protocol: proto::Protocol,
        ports: &[u32],
        peer: proto::rule::Peer,
    ) -> proto::Rule {
        proto::Rule {
            direction: direction as i32,
            protocol: protocol as i32,
            ports: ports
                .iter()
                .map(|&first| proto::PortRange { first, last: 0 })
                .collect(),
            peer: Some(peer),
        }
    }

    fn block(cidr: &str, except: &[&str]) -> proto::rule::Peer {
        proto::rule::Peer::Block(proto::AddressBlock {
            cidr: cidr.to_string(),
            except: except.iter().map(|e| e.to_string()).collect(),
        })
    }

    /// Groups that make sets of blocks and of members, of both families.
    async fn put_groups(network: &Network) {
        use proto::{Direction::*, Protocol::*};
        let group = |id: &str, rules: Vec<proto::Rule>| SecurityGroup {
            id: id.to_string(),
            version: 1,
            rules,
            members: Vec::new(),
        };
        let lb = proto::rule::Peer::Group("lb".to_string());
        for group in [
            group(
                "web",
                vec![
                    rule(Ingress, Tcp, &[80, 443], lb),
                    rule(Egress, Tcp, &[443], block("0.0.0.0/0", &["10.0.0.0/8"])),
                    rule(Egress, Any, &[], proto::rule::Peer::Group("db".to_string())),
                ],
            ),
            group(
                "db",
                vec![
                    rule(Ingress, Any, &[], block("::/0", &[])),
                    rule(Egress, Udp, &[53], block("2001:4860:4860::8888/128", &[])),
                ],
            ),
            group("lb", Vec::new()),
            group("x", vec![rule(Egress, Icmp, &[], block("0.0.0.0/0", &[]))]),
        ] {
            network.groups.put(group).await.unwrap();
        }
    }

    /// A pod of `groups`, restricted by name or not, the `n`th.
    fn member(n: usize, groups: &[&str], restricted: bool) -> PodInfo {
        let mut info = numbered(n);
        info.spec = Some(PodSpec {
            network: Some(PodNetwork {
                security_groups: groups.iter().map(|g| g.to_string()).collect(),
                restrict_egress_names: restricted,
                ..Default::default()
            }),
            ..Default::default()
        });
        info
    }

    /// A xorshift: the same numbers on every run.
    struct Numbers(u64);

    impl Numbers {
        fn below(&mut self, n: usize) -> usize {
            self.0 ^= self.0 << 13;
            self.0 ^= self.0 >> 7;
            self.0 ^= self.0 << 17;
            (self.0 % n as u64) as usize
        }
    }

    /// Pods come and go, alone and several at once, while a group's
    /// members change: after every write of changes, the table is the one
    /// a whole write of the same pods makes, and the kernel took every
    /// edit in its order.
    #[tokio::test(flavor = "multi_thread")]
    async fn changes_end_where_a_whole_table_does() {
        const CHOICES: [&[&str]; 7] = [
            &[],
            &["web"],
            &["db"],
            &["web", "db"],
            &["x"],
            &["lb"],
            &["nope"],
        ];
        let dir = tempfile::tempdir().unwrap();
        let mut network = set_up_in(dir.path(), lab());
        network.groups = SecurityGroups::open(dir.path().join("groups")).unwrap();
        put_groups(&network).await;
        let changes = Arc::new(Mutex::new(Simulated::default()));
        let mut numbers = Numbers(0x9e37_79b9_7f4a_7c15);
        let mut pods: Vec<PodInfo> = Vec::new();
        let mut serial = 0;
        let mut lb_version = 1;
        for step in 0..400 {
            let times = match numbers.below(8) {
                0 => 1 + numbers.below(4),
                _ => 1,
            };
            for _ in 0..times {
                match numbers.below(10) {
                    0..=4 => {
                        let groups = CHOICES[numbers.below(CHOICES.len())];
                        pods.push(member(serial, groups, numbers.below(3) == 0));
                        serial += 1;
                    }
                    5..=7 if !pods.is_empty() => {
                        pods.remove(numbers.below(pods.len()));
                    }
                    _ => {
                        lb_version += 1;
                        let members = (0..numbers.below(4))
                            .map(|_| format!("fd00:fe05:2::{:x}", 1 + numbers.below(8)))
                            .collect();
                        let lb = SecurityGroup {
                            id: "lb".to_string(),
                            version: lb_version,
                            rules: Vec::new(),
                            members,
                        };
                        network.groups.put(lb).await.unwrap();
                    }
                }
            }
            network.kernel = simulated(&changes);
            network.apply(|| pods.clone()).await.unwrap();

            let whole = Arc::new(Mutex::new(Simulated::default()));
            network.kernel = simulated(&whole);
            network.resync();
            network.apply(|| pods.clone()).await.unwrap();
            assert_eq!(lock(&whole).replaces, 1);
            assert_eq!(normalized(&changes), normalized(&whole), "step {step}");
        }
        let changes = lock(&changes);
        assert_eq!(changes.replaces, 1, "the first write alone is whole");
        assert!(changes.edits > 300, "{} edits", changes.edits);
    }

    /// Writes requested while one is under way wait for it and are then
    /// covered by one write; a caller returns once a write has what it
    /// changed; and no write has fewer pods than the one before it.
    #[tokio::test(flavor = "multi_thread", worker_threads = 4)]
    async fn writes_coalesce_and_never_go_back() {
        const CREATES: usize = 40;
        let dir = tempfile::tempdir().unwrap();
        let mut network = set_up_in(dir.path(), lab());
        let state = Arc::new(Mutex::new(Simulated {
            delay: Duration::from_millis(20),
            ..Default::default()
        }));
        network.kernel = simulated(&state);
        let network = Arc::new(network);
        let pods = Arc::new(Mutex::new(Vec::new()));
        let mut creates = Vec::new();
        for n in 0..CREATES {
            let (network, pods, state) = (network.clone(), pods.clone(), state.clone());
            creates.push(tokio::spawn(async move {
                tokio::time::sleep(Duration::from_millis(n as u64 * 2)).await;
                lock(&pods).push(numbered(n));
                network.apply(|| lock(&pods).clone()).await.unwrap();
                // The table has the pod by now.
                let tap = tap_name(&numbered(n).pod_id);
                let state = lock(&state);
                let table = state.table.as_ref().unwrap();
                assert!(table
                    .chains
                    .iter()
                    .any(|c| c.name == rules::out_chain(&tap)));
            }));
        }
        for create in creates {
            create.await.unwrap();
        }
        let state = lock(&state);
        assert!(
            state.pods.windows(2).all(|w| w[0] <= w[1]),
            "{:?}",
            state.pods
        );
        assert_eq!(state.pods.last(), Some(&CREATES));
        assert!(
            state.pods.len() < CREATES / 2,
            "{} writes for {CREATES} creates",
            state.pods.len()
        );
    }

    /// The whole tables and the edits written so far.
    fn counts(state: &Arc<Mutex<Simulated>>) -> (usize, usize) {
        let state = lock(state);
        (state.replaces, state.edits)
    }

    /// A change the kernel refuses is written as a whole table at once; a
    /// whole table it refuses leaves the next write whole too, even with
    /// nothing changed.
    #[tokio::test]
    async fn failed_writes_fall_back_to_the_whole_table() {
        let dir = tempfile::tempdir().unwrap();
        let mut network = set_up_in(dir.path(), lab());
        let state = Arc::new(Mutex::new(Simulated::default()));
        network.kernel = simulated(&state);
        let mut pods = vec![numbered(0)];
        network.apply(|| pods.clone()).await.unwrap();
        pods.push(numbered(1));
        network.apply(|| pods.clone()).await.unwrap();
        assert_eq!(counts(&state), (1, 1));

        // A change fails: the table is replaced, in the same write.
        lock(&state).fail.push_back("edit");
        pods.push(numbered(2));
        network.apply(|| pods.clone()).await.unwrap();
        assert_eq!(counts(&state), (2, 1));
        assert_eq!(lock(&state).pods.last(), Some(&3));

        // The whole table fails too: the write fails, and the next one is
        // whole, with or without a change.
        lock(&state).fail.extend(["edit", "replace"]);
        pods.remove(0);
        let e = network.apply(|| pods.clone()).await.unwrap_err();
        assert!(e.to_string().contains("replace fails"), "{e}");
        assert_eq!(
            lock(&state).pods.last(),
            Some(&3),
            "the kernel kept its table"
        );
        network.apply(|| pods.clone()).await.unwrap();
        assert_eq!(counts(&state), (3, 1));
        assert_eq!(lock(&state).pods.last(), Some(&2));
        // Then changes again.
        pods.push(numbered(3));
        network.apply(|| pods.clone()).await.unwrap();
        assert_eq!(counts(&state), (3, 2));
    }

    /// The timed sets that a write created get what the resolver admitted
    /// while the write ran, or, if it forgot what the write had, a flush
    /// and what it has.
    #[test]
    fn timed_sets_catch_up_with_the_resolver() {
        let then = Instant::now();
        let five = Duration::from_secs(300);
        let (v4, v6): (IpAddr, IpAddr) =
            ("192.0.2.7".parse().unwrap(), "2001:db8::7".parse().unwrap());
        let restricted = BTreeSet::from(["pod-a".to_string()]);
        let mut admitted = Admitted::default();
        admitted.admit("pod-a", &[(v4, five)], then);
        let written = admitted.named(&restricted, then)["pod-a"].clone();
        let now = then + Duration::from_secs(1);
        assert!(admitted.since("pod-a", &written, then, now).is_empty());

        // Admitted meanwhile, and v4 again, which grows its time.
        let later = then + ADMIT_AGAIN + Duration::from_secs(1);
        admitted.admit("pod-a", &[(v6, five), (v4, five)], later);
        let ops = admitted.since("pod-a", &written, then, later);
        assert_eq!(ops, rules::named_ops("pod-a", &[(v4, five), (v6, five)]));

        // Forgotten meanwhile, as at a boot, and one admitted since.
        admitted.forget("pod-a");
        admitted.admit("pod-a", &[(v6, five)], later);
        let ops = admitted.since("pod-a", &written, then, later);
        let mut expected = rules::named_flush("pod-a");
        expected.extend(rules::named_ops("pod-a", &[(v6, five)]));
        assert_eq!(ops, expected);

        // What timed out went by itself.
        let gone = later + five + Duration::from_secs(1);
        assert!(admitted.since("pod-a", &written, then, gone).is_empty());
    }

    /// While the kernel writes, what the resolver admits for a pod whose
    /// timed sets the write creates is written right after it.
    #[tokio::test]
    async fn what_is_admitted_during_a_write_is_written_after_it() {
        let dir = tempfile::tempdir().unwrap();
        let mut network = set_up_in(dir.path(), lab());
        let state = Arc::new(Mutex::new(Simulated::default()));
        let admitted = network.admitted.clone();
        let address: IpAddr = "192.0.2.7".parse().unwrap();
        let tap = tap_name(&numbered(1).pod_id);
        let inner = simulated(&state);
        let during = tap.clone();
        network.kernel = Arc::new(move |write| {
            if let Write::Edit(_, edits) = &write
                && edits
                    .iter()
                    .any(|e| matches!(e, Edit::AddChain(c) if c.name == rules::out_chain(&during)))
            {
                // The resolver answers the pod while its sets are written.
                lock(&admitted).admit(
                    &during,
                    &[(address, Duration::from_secs(300))],
                    Instant::now(),
                );
            }
            inner(write)
        });
        let mut pods = vec![numbered(0)];
        network.apply(|| pods.clone()).await.unwrap();
        pods.push(member(1, &[], true));
        network.apply(|| pods.clone()).await.unwrap();
        let state = lock(&state);
        assert_eq!(
            (state.replaces, state.edits),
            (1, 2),
            "the change, then the catch-up"
        );
        let table = state.table.as_ref().unwrap();
        let set = table
            .sets
            .iter()
            .find(|set| set.name == rules::named_set(&tap, network_service::Family::V4))
            .unwrap();
        assert_eq!(set.elements.len(), 1);
        assert_eq!(set.elements[0].key, [192, 0, 2, 7]);
    }
}
