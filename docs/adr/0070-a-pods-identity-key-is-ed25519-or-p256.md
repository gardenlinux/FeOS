# ADR 0070: A pod's identity key is Ed25519 or ECDSA P-256, as its control plane says, and the signer signs no digest for either

**Status:** Proposed · **Date:** 2026-12-03

The type of a pod's identity key is its control plane's choice, stated
with the pod: Ed25519, which stays the default, or ECDSA on P-256, for
pods whose peers do not verify Ed25519. `feos-authn` makes the key of
the stated type at every start, and the issuer signs for a pod only the
type the pod was made with. The signer's rule holds for both: it is
given the CertificateVerify input itself, checks its shape, and for
P-256 hashes it before it signs. It never signs a digest, so a TLS
stack that hands its signer only a digest cannot use FeID with a P-256
key. This amends ADR 0014, which has every pod's key Ed25519.

## Context

- ADR 0014 chose Ed25519 for the pod's key for one reason beyond its
  size and speed: Ed25519 signs the message, not a digest of it, so the
  signer sees the CertificateVerify input and can refuse everything
  that is not one. It listed P-256 among the alternatives, refused
  because Go's TLS hands an ECDSA signer a digest.
- A pod's certificate is verified by more peers than FeOS's own. Inside
  the platform they are FeID's libraries, PostgreSQL and Valkey (ADR
  0038), which all verify Ed25519. Outside it, a peer may not: a TLS
  stack built on BoringSSL does not verify an Ed25519 signature in a
  handshake unless it is configured for it, older Java and FIPS modules
  lack it, and browsers do not have it.
- The first such peer is a service mesh. A control plane that runs
  FeOS's sandboxes in a Kubernetes cluster (ADR 0069) has them call
  services behind the mesh's Envoy proxies with the sandbox's own
  certificate. Those proxies are the cluster owner's, and their TLS
  settings are not FeOS's to change.
- The platform's root and its issuers have P-256 keys already. A peer
  that verifies P-256 follows a pod's chain today; what it cannot check
  is the one signature the pod's own key makes in the handshake.
- A pod's key lives for one run: `feos-authn` makes it at every start,
  resume and restore, and nothing stores it (ADR 0014).

## Decision

- **The control plane states the key's type with the pod**: Ed25519 or
  ECDSA P-256. A pod made without a type has Ed25519. The type belongs
  to the pod as its other spec does and holds for all its runs; `feosd`
  chooses none and has no setting for it.
- **Where a control plane takes the type from is its own decision**: a
  setting of its installation, of an environment, or a field of a pod.
  FeRun states none, so its pods keep Ed25519 until a peer of theirs
  needs otherwise.
- **`feos-authn` makes the key of the pod's type** at every start, and
  its signing request carries it. **The issuer signs for a pod only the
  type the pod was made with** and refuses a request of the other one:
  a node cannot move a pod to a key type its control plane did not
  choose.
- **The signer signs no digest.** A request for a signature carries the
  CertificateVerify input for both types. The signer checks that it has
  the exact shape of one, client or server, as ADR 0014 has it; for
  P-256 it then hashes the input with SHA-256 and signs, which is TLS
  1.3's `ecdsa_secp256r1_sha256`. The pod's key signs nothing else, and
  it is not a signing oracle for either type.
- **A TLS stack that hands its signer only a digest is not served with
  a P-256 key.** rustls hands the message, so the Rust library, the
  guest's TLS bindings and `feos-authn`'s own bindings work with both
  types. A library on a stack that hashes first reads the key's type
  from the pod's certificate and fails at start with the reason, not at
  its first handshake.
- TLS 1.3 only, as before. The certificate's names, its subject and its
  lifetime do not depend on the key (ADR 0014), and neither does an
  addon's map, which reads the subject and the URI (ADR 0038).

## Alternatives considered

- **P-256 for every pod**: one type and no setting. A Go application on
  FeID would lose the identity or the signer its check, since Go's
  `crypto.Signer` gets the digest for ECDSA; and every installation
  would give up the smaller key for peers most of them do not have.
- **Ed25519 only, and a proxy of the platform's in front of peers that
  lack it**: no change to the signer. The peer would see the proxy's
  certificate and not the pod's, which is what the pod's certificate is
  for.
- **A setting of the node**: `feosd` would start `feos-authn` with a
  flag. Every node and the issuer would have to agree by hand, and one
  control plane could not choose per environment.
- **Signing a digest for P-256**, as Go's signer interface wants it: the
  signer could not tell a handshake from anything else of 32 bytes, and
  code in a pod would have signatures of its workload's key over
  whatever it likes.
- **A second key of the pod, P-256, beside the Ed25519 one**: both
  peers served at once. Two certificates of one ID, and every client
  would have to know which peer wants which.
- **RSA**, which every peer verifies: keys and signatures many times
  the size, and a key made at every start of every pod.

## Consequences

- An installation whose pods call peers without Ed25519 sets one value
  and changes nothing else. Its pods lose nothing inside the platform:
  FeID's Rust library, the guest's bindings, PostgreSQL and Valkey work
  with P-256.
- A change of a control plane's setting reaches a pod when it is made
  anew. Pods that exist keep their type, and the issuer needs no rule
  for a transition.
- A Go library for FeID is tied to what Go's TLS hands a signer. Until
  it hands the message for ECDSA, a Go application in a pod with a
  P-256 key uses an outbound TLS binding.
- The signer has two signature schemes to keep correct, and the golden
  frames of feid/1 gain the second.
- A peer that verifies neither type, RSA only, is still not served.

## History

Proposed 2026-12-03, for sandboxes in a Kubernetes cluster that call
services of the cluster's mesh with their own certificate. Not built.
