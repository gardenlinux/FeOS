// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

//! The feos-authn binary, jailed (seccomp, no_new_privs, no capabilities),
//! as feosd starts it: the audit file as fd 3, the listening control socket
//! as fd 4, the pod's connections passed over it. Names resolve with the
//! system's resolver.

#[path = "../src/testkit.rs"]
mod testkit;

use std::fs::OpenOptions;
use std::os::fd::AsRawFd;
use std::os::unix::process::CommandExt;
use std::path::Path;
use std::process::{Child, Command};

use bytes::Bytes;
use feos_proto::fleet_service::{
    http_binding, HeaderCredential, HttpBinding, HttpBindingMode, InterceptCa, PodBindings,
};
use http::StatusCode;
use http_body_util::Full;
use testkit::*;

struct Process(Child);

impl Drop for Process {
    fn drop(&mut self) {
        let _ = self.0.kill();
        let _ = self.0.wait();
    }
}

fn spawn(dir: &Path) -> (Process, Feosd) {
    spawn_with(dir, None)
}

/// As [`spawn`], with the vsock listener of FeID's signer as fd 5.
fn spawn_with(dir: &Path, vsock: Option<std::os::unix::net::UnixListener>) -> (Process, Feosd) {
    let sock = dir.join("authn.sock");
    let listener = seqpacket_listener(&sock);
    let audit = OpenOptions::new()
        .create(true)
        .append(true)
        .open(dir.join("authn-audit.ndjson"))
        .unwrap();
    let (afd, lfd) = (audit.as_raw_fd(), listener.as_raw_fd());
    let vfd = vsock.as_ref().map(|v| v.as_raw_fd());
    let mut cmd = Command::new(env!("CARGO_BIN_EXE_feos-authn"));
    // The test's upstreams are on the loopback address.
    cmd.args(["--pod-id", POD_ID, "--audit-fd", "3", "--control-fd", "4"])
        .arg("--allow-loopback")
        .env("RUST_LOG", "debug");
    if vfd.is_some() {
        cmd.args(["--vsock-fd", "5"]);
    }
    // SAFETY: only async-signal-safe calls between fork and exec.
    unsafe {
        cmd.pre_exec(move || {
            // Out of the way first, so that neither lands on the other.
            let a = libc::fcntl(afd, libc::F_DUPFD, 100);
            let l = libc::fcntl(lfd, libc::F_DUPFD, 100);
            if a < 0 || l < 0 || libc::dup2(a, 3) < 0 || libc::dup2(l, 4) < 0 {
                return Err(std::io::Error::last_os_error());
            }
            if let Some(v) = vfd {
                let v = libc::fcntl(v, libc::F_DUPFD, 100);
                if v < 0 || libc::dup2(v, 5) < 0 {
                    return Err(std::io::Error::last_os_error());
                }
            }
            Ok(())
        });
    }
    let child = cmd.spawn().unwrap();
    drop((audit, listener, vsock));
    (Process(child), Feosd::connect(&sock))
}

fn status_field(pid: u32, field: &str) -> String {
    let s = std::fs::read_to_string(format!("/proc/{pid}/status")).unwrap();
    s.lines()
        .find_map(|l| l.strip_prefix(&format!("{field}:")))
        .unwrap_or_default()
        .trim()
        .to_string()
}

/// Whether a thread of this process without capabilities can read the
/// environment of process `pid`, which the kernel lets a user read of a
/// process of its own that has no capabilities the reader lacks, and only
/// while that is dumpable. Root reads it always, by CAP_SYS_PTRACE, and
/// the tests run as root: the thread drops its effective capabilities
/// first, which are its own (the other threads of the test keep theirs).
fn readable_without_capabilities(pid: u32) -> bool {
    #[repr(C)]
    struct Header {
        version: u32,
        pid: i32,
    }
    #[repr(C)]
    #[derive(Default, Clone, Copy)]
    struct Data {
        effective: u32,
        permitted: u32,
        inheritable: u32,
    }
    std::thread::spawn(move || {
        let mut header = Header {
            version: 0x2008_0522, // _LINUX_CAPABILITY_VERSION_3
            pid: 0,
        };
        let mut data = [Data::default(); 2];
        // SAFETY: a version 3 header and its two data structs.
        let got = unsafe { libc::syscall(libc::SYS_capget, &mut header, data.as_mut_ptr()) };
        assert_eq!(got, 0, "capget: {}", std::io::Error::last_os_error());
        for d in &mut data {
            d.effective = 0;
        }
        // SAFETY: as above; it sets the calling thread's capabilities.
        let set = unsafe { libc::syscall(libc::SYS_capset, &mut header, data.as_ptr()) };
        assert_eq!(set, 0, "capset: {}", std::io::Error::last_os_error());
        std::fs::read(format!("/proc/{pid}/environ")).is_ok()
    })
    .join()
    .unwrap()
}

/// A `sleep` of this process's user that is dumpable and has no
/// capabilities, also when the user is root: its bounding set is empty.
fn dumpable_without_capabilities() -> Child {
    let last: libc::c_ulong = std::fs::read_to_string("/proc/sys/kernel/cap_last_cap")
        .unwrap()
        .trim()
        .parse()
        .unwrap();
    let mut cmd = Command::new("sleep");
    cmd.arg("30");
    // SAFETY: only prctl between fork and exec. A user without
    // CAP_SETPCAP may not drop any, and has none to drop.
    unsafe {
        cmd.pre_exec(move || {
            for cap in 0..=last {
                libc::prctl(libc::PR_CAPBSET_DROP, cap, 0, 0, 0);
            }
            Ok(())
        });
    }
    cmd.spawn().unwrap()
}

fn binding(name: &str, upstream: &str, ca: &str) -> HttpBinding {
    HttpBinding {
        name: name.into(),
        upstream: upstream.into(),
        ca_pem: ca.into(),
        credential: Some(http_binding::Credential::Headers(HeaderCredential {
            headers: [("X-API-Key".to_string(), "s3cret".to_string())].into(),
        })),
        ..Default::default()
    }
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn the_jailed_binary_serves_both_modes() {
    let dir = tempfile::tempdir().unwrap();
    let pki = Pki::new();
    let up = Upstream::start(pki.server_config(&["127.0.0.1", "localhost"])).await;
    let port = up.addr.port();
    let (ca, ca_key) = intercept_ca(&["localhost"]);
    let (proc, feosd) = spawn(dir.path());
    let pid = proc.0.id();
    let mut partner = binding("partner", "https://localhost", &pki.ca_pem);
    partner.mode = HttpBindingMode::Intercept as i32;
    // A key long enough to be redacted.
    let mut echo = binding("echo", &format!("https://127.0.0.1:{port}"), &pki.ca_pem);
    echo.credential = Some(http_binding::Credential::Headers(HeaderCredential {
        headers: [("X-API-Key".to_string(), "s3cret-0123456789".to_string())].into(),
    }));
    let set = PodBindings {
        http: vec![
            binding("erp", &format!("https://127.0.0.1:{port}"), &pki.ca_pem),
            // getaddrinfo in the jail.
            binding("local", &format!("https://localhost:{port}"), &pki.ca_pem),
            binding("internal", "https://10.1.2.3", &pki.ca_pem),
            partner,
            echo,
        ],
        intercept_cas: vec![InterceptCa {
            cert_pem: ca.clone(),
            key_pem: ca_key,
        }],
        ..Default::default()
    };
    feosd.hello(&["10.0.0.0/8"], Some("127.0.0.1"));
    feosd.answer(&set, "v1");
    feosd.ready("v1");

    // The jail holds.
    assert_eq!(status_field(pid, "Seccomp"), "2");
    assert_eq!(status_field(pid, "NoNewPrivs"), "1");
    assert_eq!(status_field(pid, "CapEff"), "0000000000000000");
    assert_eq!(status_field(pid, "CapPrm"), "0000000000000000");
    // Not dumpable: its user may not read its environment (nor its memory
    // or descriptors), as it may that of a dumpable process of its own
    // without capabilities, which shows that the check tells them apart.
    let mut dumpable = dumpable_without_capabilities();
    assert_eq!(status_field(dumpable.id(), "CapPrm"), "0000000000000000");
    assert!(
        readable_without_capabilities(dumpable.id()),
        "the check checks"
    );
    let _ = dumpable.kill();
    let _ = dumpable.wait();
    assert!(!readable_without_capabilities(pid));

    let node = Node::new().await;
    let mut s = h1(node.connect(&feosd, 80).await).await;
    for name in ["erp", "local"] {
        let (status, _, body) = read(send1(&mut s, get(name, "/x")).await).await;
        assert_eq!(status, StatusCode::OK, "{name}");
        assert_eq!(&body[..], b"ok");
        let seen = up.last();
        assert_eq!(seen.headers["x-api-key"], "s3cret");
    }
    let (status, hdrs, _) = read(send1(&mut s, get("internal", "/")).await).await;
    assert_eq!(status, StatusCode::FORBIDDEN);
    assert_eq!(hdrs["feos-binding-error"], "denied_destination");
    let post = http::Request::post("/upload")
        .header("host", "erp")
        .body(Full::new(Bytes::from_static(b"body")))
        .unwrap();
    let (status, _, _) = read(send1(&mut s, post).await).await;
    assert_eq!(status, StatusCode::OK);
    assert_eq!(&up.last().body[..], b"body");

    // An answer that repeats the key, cut in its middle: masked in the
    // jail as well.
    let (status, hdrs, body) = read(send1(&mut s, get("echo", "/fault")).await).await;
    assert_eq!(status, StatusCode::INTERNAL_SERVER_ERROR);
    let body = String::from_utf8(body.to_vec()).unwrap();
    assert!(body.contains("Identifier : redacted*********\""), "{body}");
    assert_eq!(hdrs["x-quota-key"], "redacted*********");

    // The intercept mode: the leaf for exactly the name, then the request
    // goes on to localhost:443, where nothing of the test answers.
    let tls = tls_connect(
        node.connect(&feosd, 443).await,
        tls_client(&ca, &[b"http/1.1"]),
        "localhost",
    )
    .await
    .unwrap();
    let (mut send, conn) = hyper::client::conn::http1::handshake(hyper_util::rt::TokioIo::new(tls))
        .await
        .unwrap();
    tokio::spawn(conn);
    let (status, hdrs, _) = read(send1(&mut send, get("localhost", "/")).await).await;
    assert_eq!(status, StatusCode::BAD_GATEWAY);
    let code = hdrs["feos-binding-error"].to_str().unwrap();
    assert!(code == "unreachable" || code == "tls", "{code}");
    assert!(tls_connect(
        node.connect(&feosd, 443).await,
        tls_client(&ca, &[b"http/1.1"]),
        "other.test",
    )
    .await
    .is_err());

    // Every request has its record; none holds the credential.
    let audit = dir.path().join("authn-audit.ndjson");
    let rec = await_record(&audit, |r| r["type"] == "http" && r["binding"] == "local").await;
    assert_eq!(rec["status"], 200);
    await_record(&audit, |r| r["type"] == "http" && r["binding"] == "partner").await;
    await_record(&audit, |r| r["type"] == "http_end" && r["binding"] == "erp").await;
    assert!(!std::fs::read_to_string(&audit).unwrap().contains("s3cret"));
    assert!(proc.0.id() == pid);
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn the_jailed_binary_signs_for_the_pod_over_vsock() {
    use std::io::Write;
    let dir = tempfile::tempdir().unwrap();
    let vsock_path = dir.path().join("v.sock_10002");
    let vsock = std::os::unix::net::UnixListener::bind(&vsock_path).unwrap();
    let (proc, feosd) = spawn_with(dir.path(), Some(vsock));
    let pid = proc.0.id();
    feosd.hello(&[], None);
    let pki = IdentityPki::new();
    let spiffe = "spiffe://run.example/project/acme/env/prod/service/api";
    feosd.answer_identity(&pki, spiffe, 2700);
    feosd.ready("");
    assert_eq!(status_field(pid, "Seccomp"), "2");

    let (chain, message, signature) = tokio::task::spawn_blocking(move || {
        let mut s = std::os::unix::net::UnixStream::connect(&vsock_path).unwrap();
        s.set_read_timeout(Some(std::time::Duration::from_secs(10)))
            .unwrap();
        s.write_all(b"feid\n").unwrap();
        let mut c = feid_proto::Client::connect(s, "e2e").unwrap();
        let chain = c.certificate().unwrap();
        let mut message = vec![0x20u8; 64];
        message.extend_from_slice(b"TLS 1.3, server CertificateVerify\0");
        message.extend_from_slice(&[5; 32]);
        let signature = c.sign(&message).unwrap();
        (chain, message, signature)
    })
    .await
    .unwrap();
    // The signature is by the key of the certificate the pod got.
    let der = rustls::pki_types::pem::PemObject::from_pem_slice(chain.as_bytes())
        .map(|c: rustls::pki_types::CertificateDer<'static>| c.to_vec())
        .unwrap();
    let (_, cert) = <x509_parser::certificate::X509Certificate as x509_parser::prelude::FromDer<
        _,
    >>::from_der(&der)
    .unwrap();
    ring::signature::UnparsedPublicKey::new(
        &ring::signature::ED25519,
        cert.public_key().subject_public_key.data.as_ref(),
    )
    .verify(&message, &signature)
    .unwrap();
    let signed = await_record(&dir.path().join("authn-audit.ndjson"), |r| {
        r["type"] == "tls_signature"
    })
    .await;
    assert_eq!(signed["identity"], spiffe);
    assert_eq!(signed["role"], "server");
    assert!(signed["error"].is_null());
}
