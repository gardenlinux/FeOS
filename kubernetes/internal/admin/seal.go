// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package admin

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"time"
)

// A seal is how a browser keeps a kubeconfig without holding it: the
// backend encrypts the one context's kubeconfig under a key only it has,
// together with the public key of a key pair the browser made and cannot
// export (WebCrypto, non-extractable). The browser stores the seal; to
// sign in with it again, it signs a fresh challenge of the backend with
// that key. A seal copied out of the browser is of no use without the
// key, which never leaves it, and its credentials are never readable by
// the page.
//
//	seal       = "v1." base64url(nonce || AES-256-GCM(sealBody, aad))
//	challenge  = base64url(unix seconds || 16 random bytes || HMAC-SHA256)
//	signature  = ECDSA P-256 SHA-256 over unsealPrefix + challenge, r || s

const (
	sealPrefix    = "v1."
	sealAAD       = "feos-admin/seal/v1"
	unsealPrefix  = "feos-admin unseal v1\n"
	challengeLife = 60 * time.Second
)

type sealBody struct {
	Kubeconfig []byte `json:"k"`
	Context    string `json:"c"`
	// Device is the browser's public key, PKIX DER.
	Device  []byte `json:"d"`
	Expires int64  `json:"e"`
}

type sealer struct {
	aead cipher.AEAD
	mac  []byte
	ttl  time.Duration

	mu   sync.Mutex
	used map[string]time.Time
}

// newSealer takes a key of 32 bytes; the challenges' MAC key is derived
// from it.
func newSealer(key []byte, ttl time.Duration) (*sealer, error) {
	if len(key) != 32 {
		return nil, fmt.Errorf("a seal key has 32 bytes, not %d", len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	m := hmac.New(sha256.New, key)
	m.Write([]byte("feos-admin/challenge/v1"))
	return &sealer{aead: aead, mac: m.Sum(nil), ttl: ttl, used: map[string]time.Time{}}, nil
}

// deviceKey parses a browser's public key: ECDSA on P-256, PKIX DER.
func deviceKey(der []byte) (*ecdsa.PublicKey, error) {
	k, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return nil, fmt.Errorf("the device key: %w", err)
	}
	ec, ok := k.(*ecdsa.PublicKey)
	if !ok || ec.Curve != elliptic.P256() {
		return nil, errors.New("the device key is no ECDSA P-256 key")
	}
	return ec, nil
}

func (s *sealer) seal(kubeconfig []byte, context string, device []byte) (string, time.Time, error) {
	if _, err := deviceKey(device); err != nil {
		return "", time.Time{}, err
	}
	exp := time.Now().Add(s.ttl)
	body, err := json.Marshal(sealBody{Kubeconfig: kubeconfig, Context: context, Device: device, Expires: exp.Unix()})
	if err != nil {
		return "", time.Time{}, err
	}
	nonce := make([]byte, s.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", time.Time{}, err
	}
	out := s.aead.Seal(nonce, nonce, body, []byte(sealAAD))
	return sealPrefix + base64.RawURLEncoding.EncodeToString(out), exp, nil
}

var errSeal = errors.New("the stored kubeconfig cannot be opened here: add it again")

func (s *sealer) open(seal string) (*sealBody, error) {
	b64, ok := strings.CutPrefix(seal, sealPrefix)
	if !ok {
		return nil, errSeal
	}
	raw, err := base64.RawURLEncoding.DecodeString(b64)
	if err != nil || len(raw) < s.aead.NonceSize() {
		return nil, errSeal
	}
	body, err := s.aead.Open(nil, raw[:s.aead.NonceSize()], raw[s.aead.NonceSize():], []byte(sealAAD))
	if err != nil {
		return nil, errSeal
	}
	var b sealBody
	if err := json.Unmarshal(body, &b); err != nil {
		return nil, errSeal
	}
	if time.Now().Unix() > b.Expires {
		return nil, errors.New("the stored kubeconfig is past its time here: add it again")
	}
	return &b, nil
}

func (s *sealer) challenge() string {
	b := make([]byte, 24, 24+sha256.Size)
	binary.BigEndian.PutUint64(b, uint64(time.Now().Unix()))
	rand.Read(b[8:24]) // never fails since Go 1.24
	m := hmac.New(sha256.New, s.mac)
	m.Write(b)
	return base64.RawURLEncoding.EncodeToString(m.Sum(b))
}

// verify checks that a challenge is this backend's, fresh and unused, and
// that the device key of a seal signed it.
func (s *sealer) verify(body *sealBody, challenge string, sig []byte) error {
	raw, err := base64.RawURLEncoding.DecodeString(challenge)
	if err != nil || len(raw) != 24+sha256.Size {
		return errors.New("no challenge of this backend")
	}
	m := hmac.New(sha256.New, s.mac)
	m.Write(raw[:24])
	if !hmac.Equal(m.Sum(nil), raw[24:]) {
		return errors.New("no challenge of this backend")
	}
	at := time.Unix(int64(binary.BigEndian.Uint64(raw[:8])), 0)
	if time.Since(at) > challengeLife || time.Until(at) > 5*time.Second {
		return errors.New("the challenge is past its time")
	}
	pub, err := deviceKey(body.Device)
	if err != nil {
		return err
	}
	if len(sig) != 64 {
		return errors.New("the signature is no P-256 signature (r || s)")
	}
	h := sha256.Sum256([]byte(unsealPrefix + challenge))
	if !ecdsa.Verify(pub, h[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		return errors.New("the signature is not the device's")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for c, t := range s.used {
		if now.Sub(t) > 2*challengeLife {
			delete(s.used, c)
		}
	}
	if _, ok := s.used[challenge]; ok {
		return errors.New("the challenge was used")
	}
	s.used[challenge] = now
	return nil
}
