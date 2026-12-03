// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

//! The key rustls signs with, which is not here: its signature is the
//! signer's answer to feid/1's `sign`. The key is Ed25519 or ECDSA P-256,
//! as the workload's certificate says. rustls hands either the whole
//! CertificateVerify input, unhashed, which the signer checks before it
//! signs; for P-256 the signer hashes it itself.

use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::Arc;
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use rustls::sign::{Signer, SigningKey};
use rustls::{SignatureAlgorithm, SignatureScheme};

use crate::{Error, Inner};

/// The type of the workload's key, which its platform chose.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) enum KeyType {
    Ed25519,
    P256,
}

impl KeyType {
    /// The type of the key a certificate in DER is for.
    pub(crate) fn of_certificate(der: &[u8]) -> Result<KeyType, Error> {
        use x509_parser::prelude::{FromDer, X509Certificate};
        let (_, cert) = X509Certificate::from_der(der)
            .map_err(|e| Error::Certificate(format!("the workload's certificate: {e}")))?;
        let spki = cert.public_key();
        let algorithm = spki.algorithm.algorithm.to_id_string();
        let curve = spki
            .algorithm
            .parameters
            .as_ref()
            .and_then(|p| p.as_oid().ok())
            .map(|o| o.to_id_string());
        match (algorithm.as_str(), curve.as_deref()) {
            ("1.3.101.112", _) => Ok(KeyType::Ed25519),
            ("1.2.840.10045.2.1", Some("1.2.840.10045.3.1.7")) => Ok(KeyType::P256),
            _ => Err(Error::Certificate(format!(
                "the workload's key is of a type FeID does not sign with ({algorithm}); \
                 Ed25519 or ECDSA P-256 only"
            ))),
        }
    }

    pub(crate) fn scheme(self) -> SignatureScheme {
        match self {
            KeyType::Ed25519 => SignatureScheme::ED25519,
            KeyType::P256 => SignatureScheme::ECDSA_NISTP256_SHA256,
        }
    }
}

/// The workload's key, held by the signer.
pub(crate) struct DelegatedKey {
    inner: Arc<Inner>,
    key_type: KeyType,
}

impl DelegatedKey {
    pub(crate) fn new(inner: Arc<Inner>, key_type: KeyType) -> DelegatedKey {
        DelegatedKey { inner, key_type }
    }
}

impl std::fmt::Debug for DelegatedKey {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "DelegatedKey({})", self.inner.socket.display())
    }
}

impl SigningKey for DelegatedKey {
    fn choose_scheme(&self, offered: &[SignatureScheme]) -> Option<Box<dyn Signer>> {
        let scheme = self.key_type.scheme();
        offered
            .contains(&scheme)
            .then(|| Box::new(Delegated(self.inner.clone(), scheme)) as Box<dyn Signer>)
    }

    fn algorithm(&self) -> SignatureAlgorithm {
        match self.key_type {
            KeyType::Ed25519 => SignatureAlgorithm::ED25519,
            KeyType::P256 => SignatureAlgorithm::ECDSA,
        }
    }
}

struct Delegated(Arc<Inner>, SignatureScheme);

impl std::fmt::Debug for Delegated {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str("Delegated")
    }
}

impl Signer for Delegated {
    fn sign(&self, message: &[u8]) -> Result<Vec<u8>, rustls::Error> {
        self.0
            .call("sign", |c| c.sign(message))
            .map_err(|e| rustls::Error::General(format!("the signer: {e}")))
    }

    fn scheme(&self) -> SignatureScheme {
        self.1
    }
}

/// `d` by 0.75 to 1.25, so that retries of many workloads do not fall in
/// step. Not for anything secret: the clock and a counter seed it.
pub(crate) fn jitter(d: Duration) -> Duration {
    static COUNTER: AtomicU64 = AtomicU64::new(0);
    let nanos = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map_or(0, |t| t.subsec_nanos() as u64);
    let mut x = nanos ^ COUNTER.fetch_add(0x9e37_79b9_7f4a_7c15, Ordering::Relaxed);
    x ^= x >> 33;
    x = x.wrapping_mul(0xff51_afd7_ed55_8ccd);
    x ^= x >> 33;
    let unit = (x % 1_000_000) as f64 / 1_000_000.0;
    d.mul_f64(0.75 + unit * 0.5)
}
