// Package pqsignal implements the post-quantum variant of the Signal pairwise
// sessions that WhatsApp uses for 1:1 messages (PQXDH with ML-KEM-1024,
// session version 4). It adds the key agreement, the session record and the
// message framing; the double ratchet itself is libsignal's.
package pqsignal

import (
	"crypto/mlkem"
	"crypto/rand"
	"errors"
	"fmt"

	"go.mau.fi/libsignal/ecc"

	"go.mau.fi/whatsmeow/util/keys"
)

const (
	// KyberPublicKeySize is the size of an ML-KEM-1024 public key.
	KyberPublicKeySize = mlkem.EncapsulationKeySize1024
	// KyberSeedSize is the size of the seed a private key is kept as.
	KyberSeedSize = mlkem.SeedSize
	// KyberPreKeyIDLimit is the first Kyber prekey ID WhatsApp doesn't allow.
	KyberPreKeyIDLimit = 0xFFFFFF
)

// ErrInvalidKyberKey is returned for Kyber prekeys that can't be used: a bad
// ID, a malformed public key or a signature that doesn't match.
var ErrInvalidKyberKey = errors.New("invalid kyber prekey")

// PublicPreKey is the part of a signed Kyber prekey that others see.
type PublicPreKey struct {
	ID        uint32
	Public    []byte
	Signature [64]byte
}

// PreKey is one of our own signed Kyber prekeys.
type PreKey struct {
	ID         uint32
	Seed       [KyberSeedSize]byte
	Signature  [64]byte
	LastResort bool
}

// NewPreKey generates a Kyber prekey signed with the given identity key.
func NewPreKey(id uint32, identityKey *keys.KeyPair, lastResort bool) (*PreKey, error) {
	if id >= KyberPreKeyIDLimit {
		return nil, fmt.Errorf("%w: ID %d is out of range", ErrInvalidKyberKey, id)
	}
	key := &PreKey{ID: id, LastResort: lastResort}
	if _, err := rand.Read(key.Seed[:]); err != nil {
		return nil, fmt.Errorf("failed to generate kyber seed: %w", err)
	}
	public, err := key.publicBytes()
	if err != nil {
		return nil, err
	}
	// Unlike the signature of a signed prekey, this one covers the bare key
	// without a type byte.
	key.Signature = ecc.CalculateSignature(ecc.NewDjbECPrivateKey(*identityKey.Priv), public)
	return key, nil
}

func (key *PreKey) publicBytes() ([]byte, error) {
	private, err := mlkem.NewDecapsulationKey1024(key.Seed[:])
	if err != nil {
		return nil, fmt.Errorf("failed to load kyber seed: %w", err)
	}
	return private.EncapsulationKey().Bytes(), nil
}

// PublicPreKey returns the part of the key that is uploaded to the server.
func (key *PreKey) PublicPreKey() (*PublicPreKey, error) {
	public, err := key.publicBytes()
	if err != nil {
		return nil, err
	}
	return &PublicPreKey{ID: key.ID, Public: public, Signature: key.Signature}, nil
}

func (key *PreKey) decapsulate(ciphertext []byte) ([]byte, error) {
	private, err := mlkem.NewDecapsulationKey1024(key.Seed[:])
	if err != nil {
		return nil, fmt.Errorf("failed to load kyber seed: %w", err)
	}
	secret, err := private.Decapsulate(ciphertext)
	if err != nil {
		return nil, fmt.Errorf("%w: bad kyber ciphertext: %w", ErrInvalidMessage, err)
	}
	return secret, nil
}

// encapsulate checks the key against the identity that should have signed it
// and makes a shared secret for its owner.
func (key *PublicPreKey) encapsulate(signer ecc.ECPublicKeyable) (secret, ciphertext []byte, err error) {
	if key.ID >= KyberPreKeyIDLimit {
		return nil, nil, fmt.Errorf("%w: ID %d is out of range", ErrInvalidKyberKey, key.ID)
	} else if !ecc.VerifySignature(signer, key.Public, key.Signature) {
		return nil, nil, fmt.Errorf("%w: signature doesn't match", ErrInvalidKyberKey)
	}
	public, err := mlkem.NewEncapsulationKey1024(key.Public)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", ErrInvalidKyberKey, err)
	}
	secret, ciphertext = public.Encapsulate()
	return secret, ciphertext, nil
}
