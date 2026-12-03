// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

//! An HTTP binding whose credential is the pod's own identity (ADR 0028,
//! ADR 0014): `feos-authn` presents the pod's certificate chain to the
//! upstream with the key it holds, in TLS 1.3, and adds nothing else. The
//! upstream is verified by the roots and the SPIFFE IDs the binding
//! states, never by its name and never by the WebPKI.
//!
//! The certificate is the one FeID's signer serves ([`crate::feid`]),
//! valid now; the key is the run's, Ed25519 or P-256. Each signature is
//! checked as a TLS 1.3 CertificateVerify, as feid/1's are, and recorded
//! before it is made (`tls_signature` with the binding's name).

use std::fmt;
use std::net::SocketAddr;
use std::sync::{Arc, Mutex};

use feid_proto::error::code;
use feid_proto::Refusal;
use rustls::client::danger::{HandshakeSignatureValid, ServerCertVerified, ServerCertVerifier};
use rustls::client::ResolvesClientCert;
use rustls::pki_types::pem::PemObject;
use rustls::pki_types::{CertificateDer, ServerName, UnixTime};
use rustls::sign::CertifiedKey;
use rustls::{
    ClientConfig, DigitallySignedStruct, RootCertStore, SignatureAlgorithm, SignatureScheme,
};
use tokio::sync::watch;

use crate::audit::Audit;
use crate::feid::{self, Identity};
use crate::keys::{KeyType, Keys};
use crate::upstream::{self, ALPN_H2, ALPN_HTTP11};
use feos_proto::fleet_service::PodIdentityCredential;

/// The most SPIFFE IDs and ALPN protocols a binding states.
const MAX_SERVER_IDS: usize = 64;
const MAX_ALPN: usize = 8;

/// The pod's identity as its bindings present it: the run's key, the
/// certificate in place, the audit.
#[derive(Clone)]
pub struct Source {
    keys: Arc<Keys>,
    audit: Arc<Audit>,
    identity: watch::Receiver<Option<Arc<Identity>>>,
}

impl Source {
    pub fn new(
        keys: Arc<Keys>,
        audit: Arc<Audit>,
        identity: watch::Receiver<Option<Arc<Identity>>>,
    ) -> Source {
        Source {
            keys,
            audit,
            identity,
        }
    }

    /// The pod's certificate valid now, if any.
    pub fn valid(&self) -> Option<Arc<Identity>> {
        self.identity
            .borrow()
            .clone()
            .filter(|id| id.valid_at(feid::unix_now()))
    }
}

/// What a binding with the pod's identity dials with: the TLS
/// configurations of its two pools (the second for upgrades, without
/// HTTP/2), the address stated for it, and the name it sends.
pub struct Dialing {
    pub tls: Arc<ClientConfig>,
    pub tls_h1: Arc<ClientConfig>,
    pub address: Option<SocketAddr>,
    pub server_name: Option<ServerName<'static>>,
}

/// Checks the credential and makes what the binding dials with. Its
/// errors never repeat a PEM.
pub fn dialing(
    source: &Source,
    binding: &str,
    c: &PodIdentityCredential,
) -> Result<Dialing, String> {
    let mut roots = RootCertStore::empty();
    for cert in CertificateDer::pem_slice_iter(c.roots_pem.as_bytes()) {
        let cert = cert.map_err(|e| format!("the identity's roots: {e}"))?;
        roots
            .add(cert)
            .map_err(|e| format!("the identity's roots: {e}"))?;
    }
    if roots.is_empty() {
        return Err("the pod's identity is presented with roots to verify the upstream by".into());
    }
    if c.server_ids.is_empty() {
        return Err("the pod's identity is presented with the upstream's SPIFFE IDs".into());
    }
    if c.server_ids.len() > MAX_SERVER_IDS {
        return Err(format!("more than {MAX_SERVER_IDS} server IDs"));
    }
    if let Some(bad) = c.server_ids.iter().find(|id| !is_spiffe_id(id)) {
        let shown: String = bad.chars().take(64).collect();
        return Err(format!("{shown:?} is no SPIFFE ID"));
    }
    let address = match c.address.as_str() {
        "" => None,
        a => Some(
            a.parse::<SocketAddr>()
                .map_err(|_| format!("the address {a:?} is no ip:port"))?,
        ),
    };
    let server_name = match c.server_name.as_str() {
        "" => None,
        n => Some(
            ServerName::try_from(n.to_string()).map_err(|_| format!("{n:?} is no server name"))?,
        ),
    };
    if c.alpn.len() > MAX_ALPN {
        return Err(format!("more than {MAX_ALPN} ALPN protocols"));
    }
    if c.alpn.iter().any(|p| p.is_empty() || p.len() > 255) {
        return Err("an ALPN protocol of 1 to 255 bytes".into());
    }
    let alpn: Vec<Vec<u8>> = match c.alpn.is_empty() {
        true => vec![ALPN_H2.to_vec(), ALPN_HTTP11.to_vec()],
        false => c.alpn.iter().map(|p| p.as_bytes().to_vec()).collect(),
    };
    let alpn_h1: Vec<Vec<u8>> = alpn
        .iter()
        .filter(|p| !upstream::speaks_h2(p))
        .cloned()
        .collect();
    let verifier = Arc::new(ServerIds {
        roots: Arc::new(roots),
        ids: c.server_ids.clone(),
        provider: upstream::provider(),
    });
    let resolver = Arc::new(Presenting {
        source: source.clone(),
        binding: binding.to_string(),
        cached: Mutex::new(None),
    });
    let config = |alpn: Vec<Vec<u8>>| -> Result<Arc<ClientConfig>, String> {
        let mut c = ClientConfig::builder_with_provider(upstream::provider())
            .with_protocol_versions(&[&rustls::version::TLS13])
            .map_err(|e| format!("TLS: {e}"))?
            .dangerous()
            .with_custom_certificate_verifier(verifier.clone())
            .with_client_cert_resolver(resolver.clone());
        c.alpn_protocols = alpn;
        Ok(Arc::new(c))
    };
    Ok(Dialing {
        tls: config(alpn)?,
        tls_h1: config(alpn_h1)?,
        address,
        server_name,
    })
}

/// `spiffe://<trust domain>/<path>`, a trust domain of lowercase letters,
/// digits, `.`, `-` and `_`, and a path without whitespace or controls.
fn is_spiffe_id(s: &str) -> bool {
    let Some(rest) = s.strip_prefix("spiffe://") else {
        return false;
    };
    let domain = rest.split('/').next().unwrap_or_default();
    s.len() <= 2048
        && !domain.is_empty()
        && domain
            .bytes()
            .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b"-._".contains(&b))
        && rest.bytes().all(|b| b.is_ascii_graphic())
}

/// The one URI name of a certificate; None with none or more than one.
fn uri_name(der: &[u8]) -> Option<String> {
    use x509_parser::prelude::{FromDer, GeneralName, X509Certificate};
    let (_, cert) = X509Certificate::from_der(der).ok()?;
    let san = cert.subject_alternative_name().ok()??;
    let mut uris = san.value.general_names.iter().filter_map(|n| match n {
        GeneralName::URI(u) => Some(*u),
        _ => None,
    });
    let (first, second) = (uris.next()?, uris.next());
    second.is_none().then(|| first.to_string())
}

/// Verifies the upstream's chain against the binding's roots and its one
/// URI name against the IDs it may present. Its DNS names are not looked
/// at.
struct ServerIds {
    roots: Arc<RootCertStore>,
    ids: Vec<String>,
    provider: Arc<rustls::crypto::CryptoProvider>,
}

impl fmt::Debug for ServerIds {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "ServerIds({:?})", self.ids)
    }
}

impl ServerCertVerifier for ServerIds {
    fn verify_server_cert(
        &self,
        end_entity: &CertificateDer<'_>,
        intermediates: &[CertificateDer<'_>],
        _server_name: &ServerName<'_>,
        _ocsp: &[u8],
        now: UnixTime,
    ) -> Result<ServerCertVerified, rustls::Error> {
        let cert = rustls::server::ParsedCertificate::try_from(end_entity)?;
        rustls::client::verify_server_cert_signed_by_trust_anchor(
            &cert,
            &self.roots,
            intermediates,
            now,
            self.provider.signature_verification_algorithms.all,
        )?;
        match uri_name(end_entity.as_ref()) {
            Some(id) if self.ids.contains(&id) => Ok(ServerCertVerified::assertion()),
            Some(id) => Err(rustls::Error::General(format!(
                "the upstream is {id}, none of the IDs it may present"
            ))),
            None => Err(rustls::Error::General(
                "the upstream's certificate has not one URI name".into(),
            )),
        }
    }

    fn verify_tls12_signature(
        &self,
        _message: &[u8],
        _cert: &CertificateDer<'_>,
        _dss: &DigitallySignedStruct,
    ) -> Result<HandshakeSignatureValid, rustls::Error> {
        Err(rustls::Error::General(
            "the pod's identity is presented in TLS 1.3 only".into(),
        ))
    }

    fn verify_tls13_signature(
        &self,
        message: &[u8],
        cert: &CertificateDer<'_>,
        dss: &DigitallySignedStruct,
    ) -> Result<HandshakeSignatureValid, rustls::Error> {
        rustls::crypto::verify_tls13_signature(
            message,
            cert,
            dss,
            &self.provider.signature_verification_algorithms,
        )
    }

    fn supported_verify_schemes(&self) -> Vec<SignatureScheme> {
        self.provider
            .signature_verification_algorithms
            .supported_schemes()
    }
}

/// Presents the pod's certificate valid now, in every handshake: a
/// renewed one from the handshake after it came.
struct Presenting {
    source: Source,
    binding: String,
    /// The certificate last presented, and rustls's form of it.
    cached: Mutex<Option<(Arc<Identity>, Arc<CertifiedKey>)>>,
}

impl fmt::Debug for Presenting {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "Presenting({})", self.binding)
    }
}

impl ResolvesClientCert for Presenting {
    fn resolve(
        &self,
        _root_hint_subjects: &[&[u8]],
        schemes: &[SignatureScheme],
    ) -> Option<Arc<CertifiedKey>> {
        let Some(id) = self.source.valid() else {
            log::warn!(
                "binding {}: the pod has no valid certificate to present",
                self.binding
            );
            return None;
        };
        let scheme = self.source.keys.key_type().scheme();
        if !schemes.contains(&scheme) {
            log::warn!(
                "binding {}: the upstream does not take the pod's key ({scheme:?}); no \
                 certificate is presented",
                self.binding
            );
            return None;
        }
        let mut cached = self.cached.lock().unwrap_or_else(|e| e.into_inner());
        if let Some((for_id, key)) = cached.as_ref()
            && Arc::ptr_eq(for_id, &id)
        {
            return Some(key.clone());
        }
        let chain = CertificateDer::pem_slice_iter(id.chain_pem.as_bytes())
            .collect::<Result<Vec<_>, _>>()
            .ok()
            .filter(|c| !c.is_empty());
        let Some(chain) = chain else {
            log::error!("binding {}: the pod's chain does not parse", self.binding);
            return None;
        };
        let key = Arc::new(CertifiedKey::new(
            chain,
            Arc::new(PodKey {
                source: self.source.clone(),
                spiffe_id: id.spiffe_id.clone(),
                binding: self.binding.clone(),
            }),
        ));
        *cached = Some((id, key.clone()));
        Some(key)
    }

    fn has_certs(&self) -> bool {
        true
    }
}

/// The run's key, as rustls signs a binding's CertificateVerify with it.
#[derive(Clone)]
struct PodKey {
    source: Source,
    spiffe_id: String,
    binding: String,
}

impl fmt::Debug for PodKey {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "PodKey({})", self.binding)
    }
}

impl rustls::sign::SigningKey for PodKey {
    fn choose_scheme(&self, offered: &[SignatureScheme]) -> Option<Box<dyn rustls::sign::Signer>> {
        let scheme = self.source.keys.key_type().scheme();
        offered
            .contains(&scheme)
            .then(|| Box::new(self.clone()) as Box<dyn rustls::sign::Signer>)
    }

    fn algorithm(&self) -> SignatureAlgorithm {
        match self.source.keys.key_type() {
            KeyType::Ed25519 => SignatureAlgorithm::ED25519,
            KeyType::P256 => SignatureAlgorithm::ECDSA,
        }
    }
}

impl rustls::sign::Signer for PodKey {
    /// rustls hands the whole CertificateVerify input, for either type of
    /// key; it is checked as feid/1's are and recorded before it is
    /// signed, and the P-256 key hashes it itself ([`Keys::sign_identity`]).
    fn sign(&self, message: &[u8]) -> Result<Vec<u8>, rustls::Error> {
        let audit = &self.source.audit;
        let binding = Some(self.binding.as_str());
        let id = Some(self.spiffe_id.as_str());
        let cv = match feid_proto::cv::check(message) {
            Ok(cv) => cv,
            Err(r) => {
                if let Err(e) = feid::record_signature(audit, id, None, 0, binding, Some(&r)) {
                    log::error!("audit: a refused signature: {e}");
                }
                return Err(rustls::Error::General(r.message));
            }
        };
        let role = Some(cv.role.as_str());
        if let Err(e) = feid::record_signature(audit, id, role, 0, binding, None) {
            log::error!("audit: a binding's signature, which is therefore not given: {e}");
            let r = Refusal::new(
                code::UNAVAILABLE_AUDIT_LOG,
                "the signature's audit record cannot be written",
                true,
            );
            return Err(rustls::Error::General(r.message));
        }
        self.source
            .keys
            .sign_identity(cv.message)
            .map_err(rustls::Error::General)
    }

    fn scheme(&self) -> SignatureScheme {
        self.source.keys.key_type().scheme()
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn spiffe_ids() {
        for ok in [
            "spiffe://cluster.local/ns/payments/sa/billing",
            "spiffe://run.example/project/a/env/b/service/c",
            "spiffe://td",
        ] {
            assert!(is_spiffe_id(ok), "{ok}");
        }
        for bad in [
            "https://cluster.local/ns/x",
            "spiffe://",
            "spiffe:///x",
            "spiffe://Cluster.local/x",
            "spiffe://cluster.local/a b",
        ] {
            assert!(!is_spiffe_id(bad), "{bad}");
        }
    }

    fn source() -> Source {
        let f = tempfile::tempfile().unwrap();
        Source::new(
            Arc::new(Keys::generate().unwrap()),
            Arc::new(Audit::new(std::os::fd::OwnedFd::from(f))),
            watch::channel(None).1,
        )
    }

    #[test]
    fn a_credential_without_roots_or_ids_is_refused() {
        let pki = crate::testkit::Pki::new();
        let good = PodIdentityCredential {
            roots_pem: pki.ca_pem.clone(),
            server_ids: vec!["spiffe://cluster.local/ns/p/sa/b".into()],
            ..Default::default()
        };
        let d = dialing(&source(), "b", &good).unwrap();
        assert_eq!(
            d.tls.alpn_protocols,
            vec![b"h2".to_vec(), b"http/1.1".to_vec()]
        );
        assert_eq!(d.tls_h1.alpn_protocols, vec![b"http/1.1".to_vec()]);
        assert!(d.address.is_none() && d.server_name.is_none());
        let istio = PodIdentityCredential {
            alpn: vec!["istio-h2".into(), "istio-http/1.1".into()],
            address: "10.96.0.12:8080".into(),
            server_name: "billing.payments.svc.cluster.local".into(),
            ..good.clone()
        };
        let d = dialing(&source(), "b", &istio).unwrap();
        assert_eq!(d.tls_h1.alpn_protocols, vec![b"istio-http/1.1".to_vec()]);
        assert_eq!(d.address, Some("10.96.0.12:8080".parse().unwrap()));
        let bad = [
            PodIdentityCredential {
                roots_pem: String::new(),
                ..good.clone()
            },
            PodIdentityCredential {
                roots_pem: "-----BEGIN CERTIFICATE-----\nnope\n-----END CERTIFICATE-----\n".into(),
                ..good.clone()
            },
            PodIdentityCredential {
                server_ids: vec![],
                ..good.clone()
            },
            PodIdentityCredential {
                server_ids: vec!["billing".into()],
                ..good.clone()
            },
            PodIdentityCredential {
                address: "billing:8080".into(),
                ..good.clone()
            },
            PodIdentityCredential {
                server_name: "not a name".into(),
                ..good.clone()
            },
            PodIdentityCredential {
                alpn: vec![String::new()],
                ..good.clone()
            },
        ];
        for c in bad {
            assert!(dialing(&source(), "b", &c).is_err(), "{c:?}");
        }
    }
}
