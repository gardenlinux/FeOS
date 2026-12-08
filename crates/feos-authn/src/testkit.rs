// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

//! What the end-to-end tests play: a fake `feosd` on the control socket
//! (hello, the sealed bindings, the pod's connections as descriptors), a
//! test PKI, an HTTPS upstream that tells what it received, and an OAuth
//! token endpoint. Shared by the in-process tests (`src/tests.rs`) and
//! the test of the jailed binary (`tests/e2e.rs`), which includes this
//! file.

#![allow(dead_code)]

use std::collections::HashMap;
use std::convert::Infallible;
use std::io::{IoSlice, IoSliceMut};
use std::net::SocketAddr;
use std::os::fd::{AsRawFd, FromRawFd, OwnedFd, RawFd};
use std::path::Path;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, Mutex};
use std::time::Duration;

use base64::Engine;
use bytes::Bytes;
use feos_proto::fleet_service::PodBindings;
use http::{HeaderMap, Request, Response, StatusCode};
use http_body::Frame;
use http_body_util::combinators::BoxBody;
use http_body_util::{BodyExt, Full};
use hyper::body::Incoming;
use hyper::service::service_fn;
use hyper_util::rt::{TokioExecutor, TokioIo};
use nix::sys::socket::{
    bind, connect, listen, recvmsg, sendmsg, setsockopt, socket, sockopt, AddressFamily, Backlog,
    ControlMessage, ControlMessageOwned, MsgFlags, SockFlag, SockType, UnixAddr,
};
use prost::Message;
use rustls::pki_types::{CertificateDer, PrivateKeyDer, PrivatePkcs8KeyDer, ServerName};
use serde_json::{json, Value};
use tokio::io::{AsyncRead, AsyncReadExt, AsyncWrite, AsyncWriteExt};
use tokio::net::{TcpListener, TcpStream};
use x25519_dalek::StaticSecret;

pub const POD_ID: &str = "k2v8d0h3q9x";

/// A CA for the upstreams' server certificates.
pub struct Pki {
    issuer: rcgen::Issuer<'static, rcgen::KeyPair>,
    pub ca_pem: String,
}

impl Pki {
    pub fn new() -> Pki {
        let key = rcgen::KeyPair::generate_for(&rcgen::PKCS_ECDSA_P256_SHA256).unwrap();
        let mut p = rcgen::CertificateParams::new(Vec::<String>::new()).unwrap();
        p.distinguished_name
            .push(rcgen::DnType::CommonName, "test upstream CA");
        p.is_ca = rcgen::IsCa::Ca(rcgen::BasicConstraints::Unconstrained);
        p.key_usages = vec![
            rcgen::KeyUsagePurpose::KeyCertSign,
            rcgen::KeyUsagePurpose::CrlSign,
        ];
        let cert = p.self_signed(&key).unwrap();
        let ca_pem = cert.pem();
        Pki {
            issuer: rcgen::Issuer::new(p, key),
            ca_pem,
        }
    }

    /// A server certificate for `names` (DNS names or IP addresses).
    pub fn leaf(&self, names: &[&str]) -> (Vec<CertificateDer<'static>>, PrivateKeyDer<'static>) {
        let key = rcgen::KeyPair::generate_for(&rcgen::PKCS_ECDSA_P256_SHA256).unwrap();
        let mut p =
            rcgen::CertificateParams::new(names.iter().map(|n| n.to_string()).collect::<Vec<_>>())
                .unwrap();
        p.extended_key_usages = vec![rcgen::ExtendedKeyUsagePurpose::ServerAuth];
        let cert = p.signed_by(&key, &self.issuer).unwrap();
        (
            vec![cert.der().clone()],
            PrivateKeyDer::Pkcs8(PrivatePkcs8KeyDer::from(key.serialize_der())),
        )
    }

    pub fn server_config(&self, names: &[&str]) -> Arc<rustls::ServerConfig> {
        self.server_config_alpn(names, &[b"h2", b"http/1.1"])
    }

    /// A server that speaks `alpn` only.
    pub fn server_config_alpn(&self, names: &[&str], alpn: &[&[u8]]) -> Arc<rustls::ServerConfig> {
        let (chain, key) = self.leaf(names);
        let mut c = rustls::ServerConfig::builder_with_provider(Arc::new(
            rustls::crypto::ring::default_provider(),
        ))
        .with_safe_default_protocol_versions()
        .unwrap()
        .with_no_client_auth()
        .with_single_cert(chain, key)
        .unwrap();
        c.alpn_protocols = alpn.iter().map(|p| p.to_vec()).collect();
        Arc::new(c)
    }
}

/// The first URI name of a certificate.
pub fn uri_name(der: &[u8]) -> Option<String> {
    use x509_parser::prelude::{FromDer, GeneralName, X509Certificate};
    let (_, cert) = X509Certificate::from_der(der).ok()?;
    let san = cert.subject_alternative_name().ok()??;
    san.value.general_names.iter().find_map(|n| match n {
        GeneralName::URI(u) => Some(u.to_string()),
        _ => None,
    })
}

/// The keys of a mesh's CA and workloads, as Istio's: RSA 2048 by
/// default, signed SHA-256 with RSA; P-256 with
/// `ECC_SIGNATURE_ALGORITHM=ECDSA` and a CA of the mesh owner's.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum MeshKeys {
    Rsa2048,
    P256,
}

impl MeshKeys {
    pub const ALL: [MeshKeys; 2] = [MeshKeys::Rsa2048, MeshKeys::P256];

    /// The CA's key, or a workload's. ring makes no RSA key, so the two
    /// RSA keys are fixed: made for these tests, and nothing else's. Every
    /// RSA mesh has the same CA, so another root is a P-256 mesh's.
    fn key(self, ca: bool) -> rcgen::KeyPair {
        match self {
            MeshKeys::Rsa2048 => rcgen::KeyPair::from_pem_and_sign_algo(
                if ca {
                    MESH_RSA_CA_KEY
                } else {
                    MESH_RSA_WORKLOAD_KEY
                },
                &rcgen::PKCS_RSA_SHA256,
            )
            .unwrap(),
            MeshKeys::P256 => rcgen::KeyPair::generate_for(&rcgen::PKCS_ECDSA_P256_SHA256).unwrap(),
        }
    }
}

const MESH_RSA_CA_KEY: &str = "\
-----BEGIN PRIVATE KEY-----\n\
MIIEvAIBADANBgkqhkiG9w0BAQEFAASCBKYwggSiAgEAAoIBAQC4cS+RIJA6UmfI\n\
F9tPaME1yaejmUAVVy1epT8vb1c3ZP34JxGvCZ9cEy5f59PkxJNw1qkYCT95pK+z\n\
y40ujslLi51Iq3b5yAJ4vmWJgJmLXmv9kC20bIT3WgwIv9P6XOt2QCeZ5Hans8+t\n\
B6t9d/4XdssQnfP1E4GA+RzINUxxxS0RKsSlavdW5dDHk0szPg6Kkb0hJ7EhncaB\n\
JmJDRHSP4pepmOj6HyRkt12W5JR0zqxNLdNH7hBYIcfoV4Je7OmnjqR4e1pRDe6m\n\
vBwDLH8xB75/f2siWJiX09xo1vXIEkZkHqNXT4jx7Rk+Utdfq8fchiFBwsZkrqSP\n\
MlCPvdsVAgMBAAECggEAANo9vksQfO3bFBzEyHvt4rCtK+9+JpXEfFVsB+0uPG+6\n\
JclmcUZB3I7WeMktR0zU9/aiCZ38qLRcaeAVEGPxZb4+NUhc8IAeaiOf0VrNEDdu\n\
QoSGADln2ZiACZKmE+2V2rImt1/L4EVk6ReUkRalem3JN/6G6A6ARidAnQ30AxWZ\n\
zNpIdPlfBKNPF7JMb54dUKD9QvP1Q5eCdXcNR0XXQOBhypTo/BTOPH262Fv9XUoI\n\
Ye4SDoNe1c3ufXBvc41Kdo7skgHJw3LXMM3BRjKa+OZM9XhHGSfH+vVwy0oiVD67\n\
LSViKEB1FYYQT3cWWfTcWyyupYQ7aDzAFVuS0/wa4QKBgQDjmzFqqYEaYT6BG/76\n\
uXJHYwZihY2srx03d1rzSO5Hn4cFmzuVSSb9LanmwPyXqd0c05OZIHZ90s9+WnIY\n\
zeg+FcdWbel1gCXLILWW/l+VIgawm3vwIUK3JyMTcApkPUbcKtam20m3AkPmJxeb\n\
6B0+Wn1ffzcGMM6dry8oc01HNQKBgQDPc4JZ1k9ssTRSRXuNmzSzKLIcVEkODbO3\n\
Re4EtjQ1NNasx0Zh2rK5366Y6sBKBq6CnlWSnAORPwWOMDi/tW9shkDkmcvEXFVk\n\
r9WT6zJTV4YjkJHTPBBX1ePFd6CXs3M8sPSgdrbeswotFIAxpAcf6K75OpWsynRb\n\
A4PzT/pgYQKBgEvBWshKlKroFPq6C7r9wFicUAK4uvfv7QSKGF6DNrPmF/W4vjMo\n\
/u4jpbolH62HHw46KZU85dNpOCCxD+rLlfIcI5XTzXGLbojWYTpZfgzQH3PmvHCn\n\
UWJOh3EvyHWmo5AiPgGZWUatXVYcStJchmc7jSEc4X6Q/iQjq8mF3wHFAoGAV1lw\n\
unkVqlOXD0k4c/C1KPbqwCjxNdypHnNwfEVoCDs+ZTPnO87FUKSRtMurub/EfTVE\n\
HN5aVi8uHKfLTVWNHCoPavIjLYQfZKzxBj6TSypgTdtSu5nf28wxAvWTBi1GSXjN\n\
GD/EUlMa5s5qB/zkDxh/jGuRmFcK1UPOrIWxjCECgYBehGQFSUIOe9GnXG8lBMWf\n\
k0mo/yaRjxIB5ZzTDS67BjVV0ZP39La0UxxCBX4L9IT9Z5BAZMZmKvTHYAxcDGdx\n\
WNHFlngqtqM9ksyH1x4mcpNucgBG4mNkWcFcuuyMAkSh6/Q3+TLtsXlfPbcFtoQz\n\
IB73ekPGHFXHO0dEJ0VRbA==\n\
-----END PRIVATE KEY-----\n";

const MESH_RSA_WORKLOAD_KEY: &str = "\
-----BEGIN PRIVATE KEY-----\n\
MIIEvwIBADANBgkqhkiG9w0BAQEFAASCBKkwggSlAgEAAoIBAQDRkKVz1fea4kgu\n\
hUsVzRzU9hRIOFDlbZuZTFE6YVT9xkT2CUqrYVNT+uol6V/Mz7c5+yUwChFOPLk+\n\
L1x9X/WP3/9gFqQ6Uw7vbAKcHpgw+y51G0UiTZzIzrI6eYHIJdVEbmUn9OXufxTS\n\
/R1JymMdmx4/F0C/VLgk02fyZwSfWaYujdE+yHLYvAMH2ZyNiP51zLqGKbZp5Ddg\n\
LU5t3zR6HEuq1rsIBZN/BWz/RQ8y5JJWognJA3Dq2WKmKwhkHqF1JZ0myiC5KqkC\n\
XOqzTNt18MrTYsi3KSYivj/doVguaDST3Fv7ekwjltkvOSeSzbjis0WcaQNYE6NS\n\
0fuLJEl/AgMBAAECggEAEux65FDoAQZ5+ilzNE7HUbu+7R6Yv378VAV+OEVdxWTI\n\
CWehZIRvX+ACkNXYHsiLBSNWolXmZig5mhHwyimGJS3XA7hHsDSb3qbkPXDN0W59\n\
LXn+7jAP/lob4gfi3k38Siel3svQj47ONJdCs80g0iWVv6C76gsebcThWBRRaIon\n\
84cb0OpfCcccH19w03D5qZm4tQHbBUHegbaOpKObi0z+f2nSUDrqraMHkVvnRs89\n\
jHBYIIyKMh6SQgB4DJp0B1G0qDS4hBnuuT76ER7FjEQEV/aHUHbLGJSIEujdmGby\n\
RrxCfjaM0+qvJqPCmxnXo5HG6dSHINqd7L57O1zYgQKBgQD5VVsbJbpVYjjOrpVu\n\
3Eer/iBK84sc3Ev3dmX+DgZ3u4OPQlz3DlMroBxtJouqu4oW4bIVBODc5LZBVq6a\n\
xNp0kg/05DyreUROcnVeWeZFn4mPhgHMY6HhpaQ85U9x92nZkwBjanBT+oMUHdl6\n\
dUlS5TFeB4a8T0Wyf2fylwSCIQKBgQDXKxUmvYNusdsb2AfeUcAbPtwBlGl6W/uU\n\
dQXZczceNVwCuk5Ci66lciwrhSxCAIuFa4MCIy/ekm66gUmkKstfP8Eh56bGoBX8\n\
/Nc5+2iL1+SRCkqb/clic0FC7eW7mCCWG3ugNqvhu5HG6fg8b0FRFDMniJ9yJV2c\n\
EW2rb9aXnwKBgQCSBelbltbwFpxKf3jI+n2HP0fOXaAFgQeEoHTPO4uSJ+G+zxD/\n\
KAaRsC21xzNZBIi1Ke1P3hGLjO8oiQmtXsjKKJjrxZe6nUTh5KrUXTY9ZFf+FG+N\n\
MnSmYIo1l97VUh9N64f4sWej5z1JVMn/rB0LTWuCNEo2kv6wsWlBbCyZwQKBgQCG\n\
oed/MQ+/QLxX5Mmvmzl4EtH4jxOcw1dcogiB8mynkz26WzbCvsINta3boV17AvpK\n\
BmaX/MpkGv375w/cEAbm126SN2+MUvjPLqnBFwVokzLqaiUbDCZpWrKYHWElC2BA\n\
bHvjWLId8Y6ahyWTMw4MnHYRo5QZCTZUhDc6ESWWAwKBgQCwNj3UWQbfeomnW72B\n\
Cwy/a1OhxyjCPk/Xo5BUTMAxRqP+PTdfTONDY/waVSoafIZGDLaRy2iN+0PF5/TH\n\
txoqwAeLOWBmRIAtPX5Uwv1FGOeGfi1F0S8aB8lcgJ9nzi4hKJzcVRqXhK99yHKu\n\
7o6EhqFgl/cJy2Fy48Yxfq/xaQ==\n\
-----END PRIVATE KEY-----\n";

/// A service mesh's CA, as Istio's: its workloads' certificates carry a
/// SPIFFE ID and no name that is checked.
pub struct MeshPki {
    issuer: rcgen::Issuer<'static, rcgen::KeyPair>,
    keys: MeshKeys,
    pub ca_pem: String,
}

impl MeshPki {
    /// A mesh with Istio's default keys, RSA 2048.
    pub fn new() -> MeshPki {
        MeshPki::of(MeshKeys::Rsa2048)
    }

    pub fn of(keys: MeshKeys) -> MeshPki {
        let key = keys.key(true);
        let mut p = rcgen::CertificateParams::new(Vec::<String>::new()).unwrap();
        p.distinguished_name
            .push(rcgen::DnType::CommonName, "test mesh CA");
        p.is_ca = rcgen::IsCa::Ca(rcgen::BasicConstraints::Unconstrained);
        p.key_usages = vec![
            rcgen::KeyUsagePurpose::KeyCertSign,
            rcgen::KeyUsagePurpose::CrlSign,
        ];
        let ca_pem = p.self_signed(&key).unwrap().pem();
        MeshPki {
            issuer: rcgen::Issuer::new(p, key),
            keys,
            ca_pem,
        }
    }

    /// A server of the mesh with the ID `spiffe` that requires a client
    /// certificate under `client_root` (DER), the platform's root: what a
    /// sidecar's inbound listener does under strict mutual TLS. With
    /// `no_ed25519`, it verifies no Ed25519 signature, as a proxy built on
    /// BoringSSL.
    pub fn server_config(
        &self,
        spiffe: &str,
        client_root: &[u8],
        no_ed25519: bool,
    ) -> Arc<rustls::ServerConfig> {
        let key = self.keys.key(false);
        let mut p = rcgen::CertificateParams::new(Vec::<String>::new()).unwrap();
        p.subject_alt_names = vec![rcgen::SanType::URI(spiffe.try_into().unwrap())];
        p.extended_key_usages = vec![
            rcgen::ExtendedKeyUsagePurpose::ServerAuth,
            rcgen::ExtendedKeyUsagePurpose::ClientAuth,
        ];
        let cert = p.signed_by(&key, &self.issuer).unwrap();
        let provider = Arc::new(rustls::crypto::ring::default_provider());
        let mut roots = rustls::RootCertStore::empty();
        roots
            .add(CertificateDer::from(client_root.to_vec()))
            .unwrap();
        let verifier = rustls::server::WebPkiClientVerifier::builder_with_provider(
            Arc::new(roots),
            provider.clone(),
        )
        .build()
        .unwrap();
        let verifier: Arc<dyn rustls::server::danger::ClientCertVerifier> = match no_ed25519 {
            true => Arc::new(NoEd25519(verifier)),
            false => verifier,
        };
        let mut c = rustls::ServerConfig::builder_with_provider(provider)
            .with_protocol_versions(&[&rustls::version::TLS13])
            .unwrap()
            .with_client_cert_verifier(verifier)
            .with_single_cert(
                vec![cert.der().clone()],
                PrivateKeyDer::Pkcs8(PrivatePkcs8KeyDer::from(key.serialize_der())),
            )
            .unwrap();
        c.alpn_protocols = vec![b"h2".to_vec(), b"http/1.1".to_vec()];
        Arc::new(c)
    }
}

/// A client verifier that takes no Ed25519 signature.
#[derive(Debug)]
struct NoEd25519(Arc<dyn rustls::server::danger::ClientCertVerifier>);

impl rustls::server::danger::ClientCertVerifier for NoEd25519 {
    fn root_hint_subjects(&self) -> &[rustls::DistinguishedName] {
        self.0.root_hint_subjects()
    }

    fn verify_client_cert(
        &self,
        end_entity: &CertificateDer<'_>,
        intermediates: &[CertificateDer<'_>],
        now: rustls::pki_types::UnixTime,
    ) -> Result<rustls::server::danger::ClientCertVerified, rustls::Error> {
        self.0.verify_client_cert(end_entity, intermediates, now)
    }

    fn verify_tls12_signature(
        &self,
        message: &[u8],
        cert: &CertificateDer<'_>,
        dss: &rustls::DigitallySignedStruct,
    ) -> Result<rustls::client::danger::HandshakeSignatureValid, rustls::Error> {
        self.0.verify_tls12_signature(message, cert, dss)
    }

    fn verify_tls13_signature(
        &self,
        message: &[u8],
        cert: &CertificateDer<'_>,
        dss: &rustls::DigitallySignedStruct,
    ) -> Result<rustls::client::danger::HandshakeSignatureValid, rustls::Error> {
        self.0.verify_tls13_signature(message, cert, dss)
    }

    fn supported_verify_schemes(&self) -> Vec<rustls::SignatureScheme> {
        self.0
            .supported_verify_schemes()
            .into_iter()
            .filter(|s| *s != rustls::SignatureScheme::ED25519)
            .collect()
    }
}

/// The platform's CA for the pods' identities, which issues a pod's
/// certificate from its run's signing request, as the control plane does.
pub struct IdentityPki {
    issuer: rcgen::Issuer<'static, rcgen::KeyPair>,
    pub ca_der: Vec<u8>,
}

impl IdentityPki {
    pub fn new() -> IdentityPki {
        let key = rcgen::KeyPair::generate_for(&rcgen::PKCS_ED25519).unwrap();
        let mut p = rcgen::CertificateParams::new(Vec::<String>::new()).unwrap();
        p.distinguished_name
            .push(rcgen::DnType::CommonName, "test platform CA");
        p.is_ca = rcgen::IsCa::Ca(rcgen::BasicConstraints::Unconstrained);
        p.key_usages = vec![
            rcgen::KeyUsagePurpose::KeyCertSign,
            rcgen::KeyUsagePurpose::CrlSign,
        ];
        let cert = p.self_signed(&key).unwrap();
        IdentityPki {
            ca_der: cert.der().to_vec(),
            issuer: rcgen::Issuer::new(p, key),
        }
    }

    /// The certificate for `csr` with `spiffe` as its URI name, valid from
    /// a minute ago for an hour and renewed `renew_in` seconds from now,
    /// as `feosd` relays it.
    pub fn issue(&self, csr: &[u8], spiffe: &str, renew_in: i64) -> Value {
        self.issue_named(csr, spiffe, &[], renew_in)
    }

    /// As [`IdentityPki::issue`], with the DNS names of the pod's service.
    pub fn issue_named(&self, csr: &[u8], spiffe: &str, dns: &[&str], renew_in: i64) -> Value {
        let mut req =
            rcgen::CertificateSigningRequestParams::from_der(&csr.to_vec().into()).unwrap();
        req.params.subject_alt_names = vec![rcgen::SanType::URI(spiffe.try_into().unwrap())];
        for name in dns {
            req.params
                .subject_alt_names
                .push(rcgen::SanType::DnsName((*name).try_into().unwrap()));
        }
        let now = time::OffsetDateTime::now_utc();
        req.params.not_before = now - time::Duration::minutes(1);
        req.params.not_after = now + time::Duration::hours(1);
        req.params.extended_key_usages = vec![
            rcgen::ExtendedKeyUsagePurpose::ClientAuth,
            rcgen::ExtendedKeyUsagePurpose::ServerAuth,
        ];
        let cert = req.signed_by(&self.issuer).unwrap();
        let b64 = base64::engine::general_purpose::STANDARD;
        let unix = now.unix_timestamp();
        json!({
            "spiffeId": spiffe,
            "chain": [b64.encode(cert.der())],
            "trustBundle": [b64.encode(&self.ca_der)],
            "notBefore": unix - 60,
            "notAfter": unix + 3600,
            "renewAfter": unix + renew_in,
        })
    }
}

/// An interception CA, ECDSA P-256, name-constrained to `names`: cert and
/// key PEM.
pub fn intercept_ca(names: &[&str]) -> (String, String) {
    let key = rcgen::KeyPair::generate_for(&rcgen::PKCS_ECDSA_P256_SHA256).unwrap();
    let mut p = rcgen::CertificateParams::new(Vec::<String>::new()).unwrap();
    p.distinguished_name
        .push(rcgen::DnType::CommonName, "FeOS interception CA");
    p.is_ca = rcgen::IsCa::Ca(rcgen::BasicConstraints::Constrained(0));
    p.key_usages = vec![
        rcgen::KeyUsagePurpose::KeyCertSign,
        rcgen::KeyUsagePurpose::CrlSign,
    ];
    p.name_constraints = Some(rcgen::NameConstraints {
        permitted_subtrees: names
            .iter()
            .map(|n| rcgen::GeneralSubtree::DnsName(n.to_string()))
            .collect(),
        excluded_subtrees: vec![],
    });
    let cert = p.self_signed(&key).unwrap();
    (cert.pem(), key.serialize_pem())
}

/// What an upstream received.
#[derive(Clone, Debug)]
pub struct Seen {
    pub method: String,
    pub uri: String,
    pub version: http::Version,
    pub headers: HeaderMap,
    pub body: Bytes,
    /// The URI name of the client's certificate, when it presented one.
    pub client_id: Option<String>,
}

/// An HTTPS upstream on 127.0.0.1 with h2 and http/1.1. Paths:
/// `/redirect` answers 302 to `https://<its own authority>/next`; `/ws` an
/// upgrade to WebSocket, when it is asked for one, that echoes each text
/// frame, and to "key" answers with the credential it received; `/big` 1
/// MiB; `/protected` 401 unless the bearer token is `tok-2` or later;
/// `/fault` and `/echo-header` repeat the credential they received
/// ([`echoed`]), `/fault` in a 500's JSON body cut in two chunks in the
/// middle of the credential, a header and a trailer, `/echo-header` in a
/// 401's `WWW-Authenticate`, another header and (HTTP/1.1) its reason;
/// `/gzip` answers whatever was asked a gzip body that repeats the
/// credential ([`gzip_body`]), cut in small frames, with a length and an
/// `ETag`; `/br` answers br, `/partial` 206; everything else 200 with
/// "ok".
pub struct Upstream {
    pub addr: SocketAddr,
    pub seen: Arc<Mutex<Vec<Seen>>>,
}

pub const BIG: usize = 1 << 20;

impl Upstream {
    pub async fn start(config: Arc<rustls::ServerConfig>) -> Upstream {
        let l = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = l.local_addr().unwrap();
        let seen = Arc::new(Mutex::new(Vec::new()));
        let acceptor = tokio_rustls::TlsAcceptor::from(config);
        let s = seen.clone();
        tokio::spawn(async move {
            loop {
                let Ok((tcp, _)) = l.accept().await else {
                    return;
                };
                let (acceptor, s) = (acceptor.clone(), s.clone());
                tokio::spawn(async move {
                    let Ok(tls) = acceptor.accept(tcp).await else {
                        return;
                    };
                    let h2 = tls.get_ref().1.alpn_protocol() == Some(b"h2");
                    let client_id = tls
                        .get_ref()
                        .1
                        .peer_certificates()
                        .and_then(|c| c.first())
                        .and_then(|c| uri_name(c.as_ref()));
                    let svc =
                        service_fn(move |req| upstream_handler(req, s.clone(), client_id.clone()));
                    let io = TokioIo::new(tls);
                    if h2 {
                        let _ = hyper::server::conn::http2::Builder::new(TokioExecutor::new())
                            .serve_connection(io, svc)
                            .await;
                    } else {
                        let _ = hyper::server::conn::http1::Builder::new()
                            .serve_connection(io, svc)
                            .with_upgrades()
                            .await;
                    }
                });
            }
        });
        Upstream { addr, seen }
    }

    pub fn last(&self) -> Seen {
        self.seen
            .lock()
            .unwrap()
            .last()
            .cloned()
            .expect("a request")
    }

    pub fn count(&self) -> usize {
        self.seen.lock().unwrap().len()
    }
}

/// The authority a request named: HTTP/2's, or HTTP/1.1's Host.
pub fn authority(s: &Seen) -> String {
    match s.headers.get(http::header::HOST) {
        Some(h) => h.to_str().unwrap().to_string(),
        None => s
            .uri
            .parse::<http::Uri>()
            .unwrap()
            .authority()
            .unwrap()
            .to_string(),
    }
}

/// An upstream's answer body.
pub type TestBody = BoxBody<Bytes, Infallible>;

fn full(b: impl Into<Bytes>) -> TestBody {
    Full::new(b.into()).boxed()
}

/// A body of frames that come with a pause between them.
struct Paced(tokio::sync::mpsc::Receiver<Frame<Bytes>>);

impl http_body::Body for Paced {
    type Data = Bytes;
    type Error = Infallible;

    fn poll_frame(
        self: std::pin::Pin<&mut Self>,
        cx: &mut std::task::Context<'_>,
    ) -> std::task::Poll<Option<Result<Frame<Bytes>, Infallible>>> {
        self.get_mut().0.poll_recv(cx).map(|f| f.map(Ok))
    }
}

fn paced(frames: Vec<Frame<Bytes>>) -> TestBody {
    paced_by(frames, Duration::from_millis(30))
}

/// Frames that come one at a time, each in a write of its own.
fn paced_fast(frames: Vec<Frame<Bytes>>) -> TestBody {
    paced_by(frames, Duration::from_millis(1))
}

fn paced_by(frames: Vec<Frame<Bytes>>, pause: Duration) -> TestBody {
    let (tx, rx) = tokio::sync::mpsc::channel(1);
    tokio::spawn(async move {
        for f in frames {
            if tx.send(f).await.is_err() {
                return;
            }
            tokio::time::sleep(pause).await;
        }
    });
    Paced(rx).boxed()
}

/// What `/gzip` packs: a JSON body that repeats `credential` a few times.
pub fn gzip_body(credential: &str) -> String {
    let rows: Vec<String> = (0..20)
        .map(|i| format!(r#"{{"PurchaseOrder":"45000001{i:02}","Note":"key {credential}"}}"#))
        .collect();
    format!(r#"{{"value":[{}]}}"#, rows.join(","))
}

fn gzip(data: &[u8]) -> Vec<u8> {
    use std::io::Write;
    let mut e = flate2::write::GzEncoder::new(Vec::new(), flate2::Compression::default());
    e.write_all(data).unwrap();
    e.finish().unwrap()
}

/// The credential a request carried, in every form an upstream may repeat
/// it in: `X-API-Key`'s value, or `Authorization`'s, and for Basic the
/// user and password decoded and the password alone, for Bearer the token
/// alone.
pub fn echoed(h: &HeaderMap) -> Vec<String> {
    let get = |n: &str| h.get(n).and_then(|v| v.to_str().ok()).map(String::from);
    let Some(v) = get("x-api-key").or_else(|| get("authorization")) else {
        return Vec::new();
    };
    let mut out = vec![v.clone()];
    if let Some(b) = v.strip_prefix("Basic ") {
        let pair = base64::engine::general_purpose::STANDARD.decode(b).unwrap();
        let pair = String::from_utf8(pair).unwrap();
        let password = pair.split_once(':').unwrap().1.to_string();
        out.push(pair);
        out.push(password);
    }
    if let Some(t) = v.strip_prefix("Bearer ") {
        out.push(t.to_string());
    }
    out
}

/// A WebSocket frame as a client sends it: final, text, masked.
pub fn ws_client_frame(payload: &[u8]) -> Vec<u8> {
    let key = [0x37, 0xfa, 0x21, 0x3d];
    let mut f = vec![0x81, 0x80 | payload.len() as u8];
    assert!(payload.len() < 126);
    f.extend_from_slice(&key);
    f.extend(payload.iter().enumerate().map(|(i, b)| b ^ key[i % 4]));
    f
}

/// A WebSocket frame as a server sends it: final, text, unmasked.
pub fn ws_server_frame(payload: &[u8]) -> Vec<u8> {
    let mut f = vec![0x81];
    if payload.len() < 126 {
        f.push(payload.len() as u8);
    } else {
        f.push(126);
        f.extend_from_slice(&(payload.len() as u16).to_be_bytes());
    }
    f.extend_from_slice(payload);
    f
}

/// One frame's payload, unmasked.
pub async fn ws_read<R: AsyncRead + Unpin>(r: &mut R) -> std::io::Result<Vec<u8>> {
    let mut head = [0u8; 2];
    r.read_exact(&mut head).await?;
    let mut len = u64::from(head[1] & 0x7f);
    if len == 126 {
        let mut l = [0u8; 2];
        r.read_exact(&mut l).await?;
        len = u64::from(u16::from_be_bytes(l));
    } else if len == 127 {
        let mut l = [0u8; 8];
        r.read_exact(&mut l).await?;
        len = u64::from_be_bytes(l);
    }
    let mut key = [0u8; 4];
    if head[1] & 0x80 != 0 {
        r.read_exact(&mut key).await?;
    }
    let mut payload = vec![0u8; len as usize];
    r.read_exact(&mut payload).await?;
    if head[1] & 0x80 != 0 {
        for (i, b) in payload.iter_mut().enumerate() {
            *b ^= key[i % 4];
        }
    }
    Ok(payload)
}

/// The upstream's end of a WebSocket: echoes each frame, and answers "key"
/// with the credential it received.
async fn ws_echo<T: AsyncRead + AsyncWrite + Unpin>(io: T, credential: String) {
    let (mut r, mut w) = tokio::io::split(io);
    while let Ok(p) = ws_read(&mut r).await {
        let reply = match &p[..] {
            b"key" => format!("your key is {credential}").into_bytes(),
            _ => p,
        };
        if w.write_all(&ws_server_frame(&reply)).await.is_err() {
            return;
        }
    }
}

async fn upstream_handler(
    req: Request<Incoming>,
    seen: Arc<Mutex<Vec<Seen>>>,
    client_id: Option<String>,
) -> Result<Response<TestBody>, Infallible> {
    let (mut parts, body) = req.into_parts();
    let path = parts.uri.path().to_string();
    let on_upgrade = parts.extensions.remove::<hyper::upgrade::OnUpgrade>();
    let body = body
        .collect()
        .await
        .map(|b| b.to_bytes())
        .unwrap_or_default();
    let s = Seen {
        method: parts.method.to_string(),
        uri: parts.uri.to_string(),
        version: parts.version,
        headers: parts.headers.clone(),
        body: body.clone(),
        client_id,
    };
    let location_host = authority(&s);
    seen.lock().unwrap().push(s);
    let credential = echoed(&parts.headers);
    let mut resp = Response::new(full(Bytes::from_static(b"ok")));
    match path.as_str() {
        "/redirect" => {
            *resp.status_mut() = StatusCode::FOUND;
            resp.headers_mut().insert(
                http::header::LOCATION,
                format!("https://{location_host}/next?page=2")
                    .parse()
                    .unwrap(),
            );
            resp.headers_mut().insert(
                http::header::CONTENT_LOCATION,
                "https://elsewhere.example/x".parse().unwrap(),
            );
        }
        "/ws" if parts.headers.contains_key(http::header::UPGRADE) => {
            if let Some(up) = on_upgrade {
                let credential = credential.first().cloned().unwrap_or_default();
                tokio::spawn(async move {
                    if let Ok(io) = up.await {
                        ws_echo(TokioIo::new(io), credential).await;
                    }
                });
            }
            *resp.status_mut() = StatusCode::SWITCHING_PROTOCOLS;
            *resp.body_mut() = full(Bytes::new());
            let h = resp.headers_mut();
            h.insert(http::header::CONNECTION, "Upgrade".parse().unwrap());
            h.insert(http::header::UPGRADE, "websocket".parse().unwrap());
        }
        "/big" => *resp.body_mut() = full(vec![b'x'; BIG]),
        "/fault" => {
            let first = credential.first().cloned().unwrap_or_default();
            let body = format!(
                r#"{{"fault":{{"faultstring":"Rate limit quota violation. Quota limit exceeded. Identifier : {}","detail":{{"errorcode":"policies.ratelimit.QuotaViolation"}}}}}}"#,
                credential.join(" / ")
            );
            // Cut in the middle of the credential's first form.
            let at = body.find(&first).unwrap_or(0) + first.len() / 2;
            let body = Bytes::from(body);
            let mut trailers = HeaderMap::new();
            trailers.insert("x-debug", format!("key={first}").parse().unwrap());
            *resp.status_mut() = StatusCode::INTERNAL_SERVER_ERROR;
            resp.headers_mut()
                .insert("content-type", "application/json".parse().unwrap());
            resp.headers_mut()
                .insert("x-quota-key", first.parse().unwrap());
            *resp.body_mut() = paced(vec![
                Frame::data(body.slice(..at)),
                Frame::data(body.slice(at..)),
                Frame::trailers(trailers),
            ]);
        }
        "/echo-header" => {
            let first = credential.first().cloned().unwrap_or_default();
            *resp.status_mut() = StatusCode::UNAUTHORIZED;
            let h = resp.headers_mut();
            h.insert(
                http::header::WWW_AUTHENTICATE,
                format!(r#"Bearer error="invalid_token", error_description="{first} is refused""#)
                    .parse()
                    .unwrap(),
            );
            h.insert("x-echo", first.parse().unwrap());
            resp.extensions_mut()
                .insert(hyper::ext::ReasonPhrase::try_from(format!("Refused {first}")).unwrap());
        }
        "/gzip" => {
            let first = credential.first().cloned().unwrap_or_default();
            let z = Bytes::from(gzip(gzip_body(&first).as_bytes()));
            let h = resp.headers_mut();
            h.insert(http::header::CONTENT_ENCODING, "gzip".parse().unwrap());
            h.insert(http::header::CONTENT_LENGTH, z.len().into());
            h.insert(http::header::ETAG, "\"v1\"".parse().unwrap());
            let frames = (0..z.len())
                .step_by(16)
                .map(|i| Frame::data(z.slice(i..(i + 16).min(z.len()))))
                .collect();
            *resp.body_mut() = paced_fast(frames);
        }
        "/br" => {
            resp.headers_mut()
                .insert(http::header::CONTENT_ENCODING, "br".parse().unwrap());
            *resp.body_mut() = full(vec![0x0b, 0x01, 0x80, 0x6f, 0x6b, 0x03]);
        }
        "/partial" => {
            *resp.status_mut() = StatusCode::PARTIAL_CONTENT;
            resp.headers_mut()
                .insert(http::header::CONTENT_RANGE, "bytes 0-1/10".parse().unwrap());
        }
        "/protected" => {
            let ok = parts
                .headers
                .get(http::header::AUTHORIZATION)
                .and_then(|v| v.to_str().ok())
                .and_then(|v| v.strip_prefix("Bearer tok-"))
                .and_then(|n| n.parse::<u64>().ok())
                .is_some_and(|n| n >= 2);
            if !ok {
                *resp.status_mut() = StatusCode::UNAUTHORIZED;
            }
        }
        _ => {
            resp.headers_mut()
                .insert("alt-svc", "h3=\":443\"".parse().unwrap());
        }
    }
    Ok(resp)
}

/// A token request: its form and its Authorization.
pub type TokenRequest = (String, Option<String>);

/// An OAuth 2.0 token endpoint over HTTPS at `/token`: tokens `tok-1`,
/// `tok-2`, … (or of another prefix) with the given lifetime; it records
/// each request's form and Authorization, and answers after `delay_ms`;
/// with `error` set, 400 with that OAuth error.
pub struct TokenServer {
    pub addr: SocketAddr,
    pub fetches: Arc<AtomicU64>,
    pub requests: Arc<Mutex<Vec<TokenRequest>>>,
    pub delay_ms: Arc<AtomicU64>,
    pub error: Arc<Mutex<Option<String>>>,
}

impl TokenServer {
    pub async fn start(config: Arc<rustls::ServerConfig>, expires_in: u64) -> TokenServer {
        TokenServer::start_with(config, expires_in, "tok-").await
    }

    pub async fn start_with(
        config: Arc<rustls::ServerConfig>,
        expires_in: u64,
        prefix: &str,
    ) -> TokenServer {
        let l = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = l.local_addr().unwrap();
        let fetches = Arc::new(AtomicU64::new(0));
        let requests = Arc::new(Mutex::new(Vec::new()));
        let delay_ms = Arc::new(AtomicU64::new(0));
        let error = Arc::new(Mutex::new(None::<String>));
        let prefix = prefix.to_string();
        let acceptor = tokio_rustls::TlsAcceptor::from(config);
        let (f, r, d, e) = (
            fetches.clone(),
            requests.clone(),
            delay_ms.clone(),
            error.clone(),
        );
        tokio::spawn(async move {
            loop {
                let Ok((tcp, _)) = l.accept().await else {
                    return;
                };
                let (acceptor, f, r, d, e, prefix) = (
                    acceptor.clone(),
                    f.clone(),
                    r.clone(),
                    d.clone(),
                    e.clone(),
                    prefix.clone(),
                );
                tokio::spawn(async move {
                    let Ok(tls) = acceptor.accept(tcp).await else {
                        return;
                    };
                    let h2 = tls.get_ref().1.alpn_protocol() == Some(b"h2");
                    let svc = service_fn(move |req: Request<Incoming>| {
                        let (f, r, d, e) = (f.clone(), r.clone(), d.clone(), e.clone());
                        let prefix = prefix.clone();
                        async move {
                            let delay = d.load(Ordering::SeqCst);
                            tokio::time::sleep(Duration::from_millis(delay)).await;
                            let auth = req
                                .headers()
                                .get(http::header::AUTHORIZATION)
                                .map(|v| v.to_str().unwrap().to_string());
                            let body = req.into_body().collect().await.unwrap().to_bytes();
                            r.lock()
                                .unwrap()
                                .push((String::from_utf8_lossy(&body).to_string(), auth));
                            if let Some(error) = e.lock().unwrap().clone() {
                                let mut resp = Response::new(Full::new(Bytes::from(
                                    json!({"error": error}).to_string(),
                                )));
                                *resp.status_mut() = StatusCode::BAD_REQUEST;
                                return Ok::<_, Infallible>(resp);
                            }
                            let n = f.fetch_add(1, Ordering::SeqCst) + 1;
                            let token = json!({
                                "access_token": format!("{prefix}{n}"),
                                "token_type": "bearer",
                                "expires_in": expires_in,
                            });
                            Ok::<_, Infallible>(Response::new(Full::new(Bytes::from(
                                token.to_string(),
                            ))))
                        }
                    });
                    let io = TokioIo::new(tls);
                    if h2 {
                        let _ = hyper::server::conn::http2::Builder::new(TokioExecutor::new())
                            .serve_connection(io, svc)
                            .await;
                    } else {
                        let _ = hyper::server::conn::http1::Builder::new()
                            .serve_connection(io, svc)
                            .await;
                    }
                });
            }
        });
        TokenServer {
            addr,
            fetches,
            requests,
            delay_ms,
            error,
        }
    }
}

/// feosd's side of the control socket.
pub fn seqpacket_listener(path: &Path) -> OwnedFd {
    let fd = socket(
        AddressFamily::Unix,
        SockType::SeqPacket,
        SockFlag::SOCK_CLOEXEC,
        None,
    )
    .unwrap();
    bind(fd.as_raw_fd(), &UnixAddr::new(path).unwrap()).unwrap();
    listen(&fd, Backlog::new(8).unwrap()).unwrap();
    fd
}

pub struct Feosd {
    pub fd: OwnedFd,
}

impl Feosd {
    /// Connects to the control socket at `path`.
    pub fn connect(path: &Path) -> Feosd {
        let fd = socket(
            AddressFamily::Unix,
            SockType::SeqPacket,
            SockFlag::SOCK_CLOEXEC,
            None,
        )
        .unwrap();
        setsockopt(
            &fd,
            sockopt::ReceiveTimeout,
            &nix::sys::time::TimeVal::new(15, 0),
        )
        .unwrap();
        let addr = UnixAddr::new(path).unwrap();
        for _ in 0..200 {
            if connect(fd.as_raw_fd(), &addr).is_ok() {
                return Feosd { fd };
            }
            std::thread::sleep(Duration::from_millis(25));
        }
        panic!("connect to {}", path.display());
    }

    pub fn send(&self, msg: &Value, fds: &[RawFd]) {
        let raw = msg.to_string();
        let iov = [IoSlice::new(raw.as_bytes())];
        let cmsg = [ControlMessage::ScmRights(fds)];
        let cmsgs: &[ControlMessage] = if fds.is_empty() { &[] } else { &cmsg };
        sendmsg::<()>(self.fd.as_raw_fd(), &iov, cmsgs, MsgFlags::empty(), None).unwrap();
    }

    /// The next message, within 15 seconds.
    pub fn recv(&self) -> Value {
        let mut buf = vec![0u8; 1 << 20];
        let mut iov = [IoSliceMut::new(&mut buf)];
        let mut cmsg = nix::cmsg_space!([RawFd; 4]);
        let msg = recvmsg::<()>(
            self.fd.as_raw_fd(),
            &mut iov,
            Some(&mut cmsg),
            MsgFlags::empty(),
        )
        .expect("a message from feos-authn");
        for c in msg.cmsgs().unwrap() {
            if let ControlMessageOwned::ScmRights(_) = c {
                panic!("feos-authn sent descriptors");
            }
        }
        let n = msg.bytes;
        assert!(n > 0, "feos-authn closed the control connection");
        serde_json::from_slice(&buf[..n]).unwrap()
    }

    /// Whether feos-authn closed the connection: the next read is its end.
    pub fn closed(&self) -> bool {
        let mut buf = [0u8; 64];
        let mut iov = [IoSliceMut::new(&mut buf)];
        matches!(
            recvmsg::<()>(self.fd.as_raw_fd(), &mut iov, None, MsgFlags::empty()),
            Ok(m) if m.bytes == 0
        )
    }

    pub fn hello(&self, deny: &[&str], source_v4: Option<&str>) {
        self.send(
            &json!({"v": 1, "op": "hello", "podId": POD_ID, "denyPrefixes": deny,
                "sourceV4": source_v4, "sourceV6": null}),
            &[],
        );
    }

    /// Answers a credentials request with `set` sealed to its key, as the
    /// control plane does; returns the request.
    pub fn answer(&self, set: &PodBindings, version: &str) -> Value {
        self.answer_for(set, version, POD_ID)
    }

    /// As [`Feosd::answer`], sealed for `pod`.
    pub fn answer_for(&self, set: &PodBindings, version: &str, pod: &str) -> Value {
        let req = self.recv();
        assert_eq!(req["op"], "credentials", "{req}");
        assert_eq!(req["v"], 1);
        let b64 = base64::engine::general_purpose::STANDARD;
        let pk: [u8; 32] = b64
            .decode(req["hpkePublicKey"].as_str().unwrap())
            .unwrap()
            .try_into()
            .unwrap();
        assert!(!b64.decode(req["csr"].as_str().unwrap()).unwrap().is_empty());
        let mut eph = [0u8; 32];
        ring::rand::SecureRandom::fill(&ring::rand::SystemRandom::new(), &mut eph).unwrap();
        let (enc, ct) = feos_authn::hpke::seal(
            pk,
            &StaticSecret::from(eph),
            feos_authn::hpke::BINDINGS_INFO,
            &feos_authn::hpke::bindings_aad(pod, version),
            &set.encode_to_vec(),
        )
        .unwrap();
        self.send(
            &json!({"v": 1, "op": "credentials", "certificate": null,
                "bindings": {"enc": b64.encode(enc), "ciphertext": b64.encode(ct),
                    "version": version}}),
            &[],
        );
        req
    }

    /// Answers a credentials request with `set` sealed to its key and a
    /// certificate that `pki` issued for its signing request with the URI
    /// name `spiffe`; returns the request.
    pub fn answer_both(
        &self,
        set: &PodBindings,
        version: &str,
        pki: &IdentityPki,
        spiffe: &str,
    ) -> Value {
        let req = self.recv();
        assert_eq!(req["op"], "credentials", "{req}");
        let b64 = base64::engine::general_purpose::STANDARD;
        let pk: [u8; 32] = b64
            .decode(req["hpkePublicKey"].as_str().unwrap())
            .unwrap()
            .try_into()
            .unwrap();
        let csr = b64.decode(req["csr"].as_str().unwrap()).unwrap();
        let mut eph = [0u8; 32];
        ring::rand::SecureRandom::fill(&ring::rand::SystemRandom::new(), &mut eph).unwrap();
        let (enc, ct) = feos_authn::hpke::seal(
            pk,
            &StaticSecret::from(eph),
            feos_authn::hpke::BINDINGS_INFO,
            &feos_authn::hpke::bindings_aad(POD_ID, version),
            &set.encode_to_vec(),
        )
        .unwrap();
        self.send(
            &json!({"v": 1, "op": "credentials",
                "certificate": pki.issue(&csr, spiffe, 2700),
                "bindings": {"enc": b64.encode(enc), "ciphertext": b64.encode(ct),
                    "version": version}}),
            &[],
        );
        req
    }

    /// Answers a credentials request with a certificate that `pki` issued
    /// for its signing request, and no bindings; returns the request.
    pub fn answer_identity(&self, pki: &IdentityPki, spiffe: &str, renew_in: i64) -> Value {
        self.answer_named(pki, spiffe, &[], renew_in)
    }

    /// As [`Feosd::answer_identity`], with the DNS names of the service.
    pub fn answer_named(
        &self,
        pki: &IdentityPki,
        spiffe: &str,
        dns: &[&str],
        renew_in: i64,
    ) -> Value {
        let req = self.recv();
        assert_eq!(req["op"], "credentials", "{req}");
        let csr = base64::engine::general_purpose::STANDARD
            .decode(req["csr"].as_str().unwrap())
            .unwrap();
        self.send(
            &json!({"v": 1, "op": "credentials",
                "certificate": pki.issue_named(&csr, spiffe, dns, renew_in), "bindings": null}),
            &[],
        );
        req
    }

    /// Expects the `ready` of `version`.
    pub fn ready(&self, version: &str) {
        let m = self.recv();
        assert_eq!(m, json!({"v": 1, "op": "ready", "version": version}));
    }
}

/// The node's address for the tests: connections of "the pod" to it are
/// accepted here and passed to feos-authn, as feosd does.
pub struct Node {
    pub listener: TcpListener,
}

impl Node {
    pub async fn new() -> Node {
        Node {
            listener: TcpListener::bind("127.0.0.1:0").await.unwrap(),
        }
    }

    /// A connection of the pod's to `port`, passed to feos-authn.
    pub async fn connect(&self, feosd: &Feosd, port: u16) -> TcpStream {
        let client = TcpStream::connect(self.listener.local_addr().unwrap())
            .await
            .unwrap();
        let (server, peer) = self.listener.accept().await.unwrap();
        let fd: OwnedFd = server.into_std().unwrap().into();
        feosd.send(
            &json!({"v": 1, "op": "conn", "port": port, "peer": peer.to_string()}),
            &[fd.as_raw_fd()],
        );
        drop(fd);
        client
    }
}

/// An HTTP/1.1 client on a pod's connection.
pub async fn h1(stream: TcpStream) -> hyper::client::conn::http1::SendRequest<Full<Bytes>> {
    let (send, conn) = hyper::client::conn::http1::handshake(TokioIo::new(stream))
        .await
        .unwrap();
    tokio::spawn(async move {
        let _ = conn.with_upgrades().await;
    });
    send
}

/// Sends on an HTTP/1.1 client once its connection is ready again.
pub async fn send1(
    s: &mut hyper::client::conn::http1::SendRequest<Full<Bytes>>,
    req: Request<Full<Bytes>>,
) -> Response<Incoming> {
    s.ready().await.unwrap();
    s.send_request(req).await.unwrap()
}

/// A request's answer: status, headers and the whole body.
pub async fn read(resp: Response<Incoming>) -> (StatusCode, HeaderMap, Bytes) {
    let (parts, body) = resp.into_parts();
    let body = body.collect().await.unwrap().to_bytes();
    (parts.status, parts.headers, body)
}

pub fn get(host: &str, path: &str) -> Request<Full<Bytes>> {
    Request::get(path)
        .header(http::header::HOST, host)
        .body(Full::new(Bytes::new()))
        .unwrap()
}

/// A TLS client config that trusts the PEM CA, with ALPN.
pub fn tls_client(ca_pem: &str, alpn: &[&[u8]]) -> Arc<rustls::ClientConfig> {
    let mut roots = rustls::RootCertStore::empty();
    for c in rustls::pki_types::pem::PemObject::pem_slice_iter(ca_pem.as_bytes()) {
        roots.add(c.unwrap()).unwrap();
    }
    let mut c = rustls::ClientConfig::builder_with_provider(Arc::new(
        rustls::crypto::ring::default_provider(),
    ))
    .with_safe_default_protocol_versions()
    .unwrap()
    .with_root_certificates(roots)
    .with_no_client_auth();
    c.alpn_protocols = alpn.iter().map(|p| p.to_vec()).collect();
    Arc::new(c)
}

pub async fn tls_connect(
    stream: TcpStream,
    config: Arc<rustls::ClientConfig>,
    sni: &str,
) -> std::io::Result<tokio_rustls::client::TlsStream<TcpStream>> {
    tokio_rustls::TlsConnector::from(config)
        .connect(ServerName::try_from(sni.to_string()).unwrap(), stream)
        .await
}

/// The audit file's records.
pub fn records(path: &Path) -> Vec<Value> {
    std::fs::read_to_string(path)
        .unwrap_or_default()
        .lines()
        .map(|l| serde_json::from_str(l).unwrap())
        .collect()
}

/// Waits until a record matches.
pub async fn await_record(path: &Path, f: impl Fn(&Value) -> bool) -> Value {
    for _ in 0..200 {
        if let Some(r) = records(path).into_iter().find(&f) {
            return r;
        }
        tokio::time::sleep(Duration::from_millis(25)).await;
    }
    panic!("no such record in {:#?}", records(path));
}

/// A resolver of fixed answers, (host, port) to addresses.
#[derive(Default)]
pub struct MapResolver(pub HashMap<(String, u16), Vec<SocketAddr>>);

impl feos_authn::dest::Resolve for MapResolver {
    fn resolve(&self, host: &str, port: u16) -> feos_authn::dest::ResolveFuture {
        let r = self
            .0
            .get(&(host.to_string(), port))
            .cloned()
            .ok_or_else(|| std::io::Error::other(format!("no test address for {host}:{port}")));
        Box::pin(async move { r })
    }
}

/// Takes the descriptor a test made, for a process that owns it.
pub fn owned(fd: RawFd) -> OwnedFd {
    // SAFETY: the caller hands over a descriptor nothing else owns.
    unsafe { OwnedFd::from_raw_fd(fd) }
}
