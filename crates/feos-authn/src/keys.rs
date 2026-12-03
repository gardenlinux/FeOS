// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

//! The run's keys, made in memory at every start and never written
//! anywhere (ADR 0014): the pod's identity key, Ed25519 or ECDSA P-256 as
//! its control plane chose, whose signing request goes to the control
//! plane, and the X25519 key to which the control plane seals the pod's
//! bindings.

use rcgen::{PublicKeyData, SigningKey};
use ring::rand::{SecureRandom, SystemRandom};
use x25519_dalek::{PublicKey, StaticSecret};

use crate::hpke;

/// The type of the pod's identity key: its control plane's choice, which
/// `feosd` passes as `--key-type` (ADR 0014).
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub enum KeyType {
    #[default]
    Ed25519,
    /// ECDSA on P-256, for peers that do not verify Ed25519.
    P256,
}

impl KeyType {
    /// `ed25519` or `p256`, as `--key-type` takes it.
    pub fn parse(s: &str) -> Result<KeyType, String> {
        match s {
            "ed25519" => Ok(KeyType::Ed25519),
            "p256" => Ok(KeyType::P256),
            other => Err(format!("{other:?} is no key type: ed25519 or p256")),
        }
    }

    pub fn as_str(self) -> &'static str {
        match self {
            KeyType::Ed25519 => "ed25519",
            KeyType::P256 => "p256",
        }
    }

    /// The TLS 1.3 signature scheme a key of the type signs with.
    pub fn scheme(self) -> rustls::SignatureScheme {
        match self {
            KeyType::Ed25519 => rustls::SignatureScheme::ED25519,
            KeyType::P256 => rustls::SignatureScheme::ECDSA_NISTP256_SHA256,
        }
    }

    fn algorithm(self) -> &'static rcgen::SignatureAlgorithm {
        match self {
            KeyType::Ed25519 => &rcgen::PKCS_ED25519,
            KeyType::P256 => &rcgen::PKCS_ECDSA_P256_SHA256,
        }
    }
}

pub struct Keys {
    /// The pod's identity key, with which FeID's signer signs.
    identity: rcgen::KeyPair,
    key_type: KeyType,
    csr_der: Vec<u8>,
    hpke: StaticSecret,
    hpke_public: [u8; 32],
}

impl Keys {
    /// Both key pairs, the identity key Ed25519, and the signing request.
    pub fn generate() -> Result<Keys, String> {
        Keys::generate_for(KeyType::Ed25519)
    }

    /// Makes both key pairs, the identity key of `key_type`, and the
    /// signing request. Its subject and names are placeholders: the
    /// control plane ignores them and names the pod's SPIFFE ID itself.
    pub fn generate_for(key_type: KeyType) -> Result<Keys, String> {
        let identity = rcgen::KeyPair::generate_for(key_type.algorithm())
            .map_err(|e| format!("make the identity key: {e}"))?;
        let mut params = rcgen::CertificateParams::new(Vec::<String>::new())
            .map_err(|e| format!("signing request: {e}"))?;
        params
            .distinguished_name
            .push(rcgen::DnType::CommonName, "feos-authn");
        let csr_der = params
            .serialize_request(&identity)
            .map_err(|e| format!("signing request: {e}"))?
            .der()
            .to_vec();
        let mut seed = [0u8; 32];
        SystemRandom::new()
            .fill(&mut seed)
            .map_err(|_| "the system's random source failed".to_string())?;
        let hpke = StaticSecret::from(seed);
        let hpke_public = PublicKey::from(&hpke).to_bytes();
        Ok(Keys {
            identity,
            key_type,
            csr_der,
            hpke,
            hpke_public,
        })
    }

    /// Keys with a given HPKE secret, for tests that open a vector.
    pub fn with_hpke_secret(secret: [u8; 32]) -> Result<Keys, String> {
        let mut k = Keys::generate()?;
        k.hpke = StaticSecret::from(secret);
        k.hpke_public = PublicKey::from(&k.hpke).to_bytes();
        Ok(k)
    }

    pub fn csr_der(&self) -> &[u8] {
        &self.csr_der
    }

    pub fn hpke_public(&self) -> [u8; 32] {
        self.hpke_public
    }

    pub fn key_type(&self) -> KeyType {
        self.key_type
    }

    /// The identity key's public half as a certificate's key holds it: the
    /// 32 bytes of Ed25519, or P-256's uncompressed point.
    pub fn identity_public(&self) -> &[u8] {
        self.identity.der_bytes()
    }

    /// Signs `message` with the identity key, as TLS 1.3 wants it of the
    /// key's type: Ed25519 over the message itself; ECDSA P-256 over its
    /// SHA-256, which this hashes itself, the signature DER-encoded
    /// (`ecdsa_secp256r1_sha256`, ring's `ECDSA_P256_SHA256_ASN1_SIGNING`).
    /// It is never given a digest. Only FeID's signer and the bindings
    /// that present the pod's identity call it, with an input that passed
    /// feid-proto's check.
    pub fn sign_identity(&self, message: &[u8]) -> Result<Vec<u8>, String> {
        self.identity
            .sign(message)
            .map_err(|e| format!("sign with the identity key: {e}"))
    }

    /// Opens a SealedBindings of this run for the pod.
    pub fn open_bindings(
        &self,
        pod_id: &str,
        enc: &[u8],
        ciphertext: &[u8],
        version: &str,
    ) -> Result<Vec<u8>, hpke::Error> {
        hpke::open(
            &self.hpke,
            enc,
            hpke::BINDINGS_INFO,
            &hpke::bindings_aad(pod_id, version),
            ciphertext,
        )
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use x509_parser::prelude::FromDer;

    #[test]
    fn signing_request_is_ed25519_and_self_signed() {
        let k = Keys::generate().unwrap();
        let (_, csr) =
            x509_parser::certification_request::X509CertificationRequest::from_der(k.csr_der())
                .unwrap();
        csr.verify_signature().unwrap();
        assert_eq!(
            csr.certification_request_info
                .subject_pki
                .algorithm
                .algorithm
                .to_id_string(),
            "1.3.101.112"
        );
        // Every run has keys of its own.
        let other = Keys::generate().unwrap();
        assert_ne!(k.hpke_public(), other.hpke_public());
        assert_ne!(k.identity_public(), other.identity_public());
    }

    #[test]
    fn a_p256_signing_request_and_signature() {
        let k = Keys::generate_for(KeyType::P256).unwrap();
        assert_eq!(k.key_type(), KeyType::P256);
        let (_, csr) =
            x509_parser::certification_request::X509CertificationRequest::from_der(k.csr_der())
                .unwrap();
        csr.verify_signature().unwrap();
        let spki = &csr.certification_request_info.subject_pki;
        assert_eq!(spki.algorithm.algorithm.to_id_string(), "1.2.840.10045.2.1");
        let curve = spki
            .algorithm
            .parameters
            .as_ref()
            .unwrap()
            .as_oid()
            .unwrap();
        assert_eq!(curve.to_id_string(), "1.2.840.10045.3.1.7");
        assert_eq!(spki.subject_public_key.data.as_ref(), k.identity_public());
        // The uncompressed point; the message is hashed by the signer.
        assert_eq!(k.identity_public().len(), 65);
        let sig = k.sign_identity(b"message").unwrap();
        ring::signature::UnparsedPublicKey::new(
            &ring::signature::ECDSA_P256_SHA256_ASN1,
            k.identity_public(),
        )
        .verify(b"message", &sig)
        .unwrap();
        assert_eq!(
            k.key_type().scheme(),
            rustls::SignatureScheme::ECDSA_NISTP256_SHA256
        );
    }

    #[test]
    fn key_types_parse_as_feosd_passes_them() {
        assert_eq!(KeyType::parse("ed25519").unwrap(), KeyType::Ed25519);
        assert_eq!(KeyType::parse("p256").unwrap(), KeyType::P256);
        for bad in ["", "P256", "rsa", "ecdsa"] {
            assert!(KeyType::parse(bad).is_err(), "{bad}");
        }
        assert_eq!(KeyType::default(), KeyType::Ed25519);
        for t in [KeyType::Ed25519, KeyType::P256] {
            assert_eq!(KeyType::parse(t.as_str()).unwrap(), t);
        }
    }

    #[test]
    fn the_identity_key_signs_ed25519() {
        let k = Keys::generate().unwrap();
        assert_eq!(k.key_type(), KeyType::Ed25519);
        assert_eq!(k.identity_public().len(), 32);
        let sig = k.sign_identity(b"message").unwrap();
        ring::signature::UnparsedPublicKey::new(&ring::signature::ED25519, k.identity_public())
            .verify(b"message", &sig)
            .unwrap();
    }
}
