package pqsignal

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"go.mau.fi/libsignal/cipher"
	"go.mau.fi/libsignal/ecc"
	"go.mau.fi/libsignal/kdf"
	"go.mau.fi/libsignal/keys/chain"
	"go.mau.fi/libsignal/keys/identity"
	"go.mau.fi/libsignal/keys/prekey"
	"go.mau.fi/libsignal/keys/root"
	"go.mau.fi/libsignal/protocol"
	"go.mau.fi/libsignal/session"
	"go.mau.fi/libsignal/signalerror"
	"go.mau.fi/libsignal/state/record"
	"golang.org/x/crypto/curve25519"
	"google.golang.org/protobuf/encoding/protowire"
)

const (
	kdfInfo = "WhisperText_X25519_SHA-256_CRYSTALS-KYBER-1024"
	// maxArchivedStates is how many replaced session states are kept for
	// messages still on their way, as many as libsignal keeps.
	maxArchivedStates = 40
)

// ErrNoKyberKey is returned for a message that sets up a session without
// naming a Kyber prekey, or names one that we don't have (anymore).
var ErrNoKyberKey = errors.New("no kyber prekey")

// Local is what a session needs to know about our own device.
type Local struct {
	Identity       *identity.KeyPair
	RegistrationID uint32
}

// ReceiverKeys are our prekeys that a [PreKeyMessage] names.
type ReceiverKeys struct {
	SignedPreKey *ecc.ECKeyPair
	// OneTimePreKey is nil if the message doesn't name one.
	OneTimePreKey *ecc.ECKeyPair
	Kyber         *PreKey
}

// sessionState is one run of the ratchet. The Kyber fields are repeated in
// every message until the other side has answered.
type sessionState struct {
	signal          *record.State
	kyberID         uint32
	kyberCiphertext []byte
}

// Session is the record of the post-quantum session with one device. The zero
// value is an empty record. It isn't safe for concurrent use.
type Session struct {
	// The first state is the current one.
	states []*sessionState
}

const (
	fieldState           protowire.Number = 1
	fieldSignalState     protowire.Number = 1
	fieldKyberID         protowire.Number = 2
	fieldKyberCiphertext protowire.Number = 3
)

// Serialize encodes the session for the store.
func (s *Session) Serialize() []byte {
	var out []byte
	for _, state := range s.states {
		out = protowire.AppendTag(out, fieldState, protowire.BytesType)
		out = protowire.AppendBytes(out, state.serialize())
	}
	return out
}

func (state *sessionState) serialize() []byte {
	out := protowire.AppendTag(nil, fieldSignalState, protowire.BytesType)
	out = protowire.AppendBytes(out, state.signal.Serialize())
	if state.kyberCiphertext != nil && state.signal.HasUnacknowledgedPreKeyMessage() {
		out = protowire.AppendTag(out, fieldKyberID, protowire.VarintType)
		out = protowire.AppendVarint(out, uint64(state.kyberID))
		out = protowire.AppendTag(out, fieldKyberCiphertext, protowire.BytesType)
		out = protowire.AppendBytes(out, state.kyberCiphertext)
	}
	return out
}

// ParseSession decodes a session from the store.
func ParseSession(data []byte) (*Session, error) {
	var s Session
	err := forEachField(data, func(num protowire.Number, value []byte, _ uint64) error {
		if num != fieldState {
			return nil
		}
		state, err := parseState(value)
		if err != nil {
			return err
		}
		s.states = append(s.states, state)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to parse session: %w", err)
	}
	return &s, nil
}

func parseState(data []byte) (*sessionState, error) {
	var state sessionState
	err := forEachField(data, func(num protowire.Number, value []byte, number uint64) (err error) {
		switch num {
		case fieldSignalState:
			state.signal, err = record.NewStateFromBytes(value, serializer.State)
		case fieldKyberID:
			state.kyberID = uint32(number)
		case fieldKyberCiphertext:
			state.kyberCiphertext = bytes.Clone(value)
		}
		return
	})
	if err != nil {
		return nil, err
	} else if state.signal == nil {
		return nil, errors.New("state is empty")
	}
	return &state, nil
}

func forEachField(data []byte, fn func(num protowire.Number, value []byte, number uint64) error) error {
	for len(data) > 0 {
		num, typ, n := protowire.ConsumeTag(data)
		if n < 0 {
			return protowire.ParseError(n)
		}
		data = data[n:]
		var value []byte
		var number uint64
		switch typ {
		case protowire.BytesType:
			value, n = protowire.ConsumeBytes(data)
		case protowire.VarintType:
			number, n = protowire.ConsumeVarint(data)
		default:
			n = protowire.ConsumeFieldValue(num, typ, data)
		}
		if n < 0 {
			return protowire.ParseError(n)
		}
		data = data[n:]
		if err := fn(num, value, number); err != nil {
			return err
		}
	}
	return nil
}

// Exists is whether messages can be encrypted in the session.
func (s *Session) Exists() bool {
	return len(s.states) > 0
}

// RemoteIdentity is the identity key of the device the session is with, or
// nil if the session is empty.
func (s *Session) RemoteIdentity() *identity.Key {
	if !s.Exists() {
		return nil
	}
	return s.states[0].signal.RemoteIdentityKey()
}

// push makes state the current one and archives the ones before it.
func (s *Session) push(state *sessionState) {
	s.states = append([]*sessionState{state}, s.states...)
	if len(s.states) > maxArchivedStates+1 {
		s.states = s.states[:maxArchivedStates+1]
	}
	for _, archived := range s.states[1:] {
		// An archived state is only sent in again once a message was
		// decrypted with it, and by then the other side has these.
		archived.kyberCiphertext = nil
	}
}

type agreement struct {
	secret []byte
	err    error
}

// newAgreement starts the key agreement's input with the 32 bytes of 0xFF
// that X3DH puts before the shared secrets.
func newAgreement() *agreement {
	return &agreement{secret: bytes.Repeat([]byte{0xFF}, 32)}
}

func (a *agreement) add(public ecc.ECPublicKeyable, private ecc.ECPrivateKeyable) {
	if a.err != nil {
		return
	}
	pub, priv := public.PublicKey(), private.Serialize()
	secret, err := curve25519.X25519(priv[:], pub[:])
	if err != nil {
		a.err = fmt.Errorf("key agreement failed: %w", err)
		return
	}
	a.secret = append(a.secret, secret...)
}

func (a *agreement) derive(kyberSecret []byte) (*root.Key, *chain.Key, error) {
	if a.err != nil {
		return nil, nil, a.err
	}
	derived, err := kdf.DeriveSecrets(append(a.secret, kyberSecret...), nil, []byte(kdfInfo), root.DerivedSecretsSize)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to derive session keys: %w", err)
	}
	return root.NewKey(kdf.DeriveSecrets, derived[:32]), chain.NewKey(kdf.DeriveSecrets, derived[32:], 0), nil
}

func newState(local Local, remote *identity.Key, remoteRegistrationID uint32, baseKey ecc.ECPublicKeyable) *record.State {
	state := record.NewState(serializer.State)
	state.SetVersion(protocol.CurrentVersion)
	state.SetLocalIdentityKey(local.Identity.PublicKey())
	state.SetRemoteIdentityKey(remote)
	state.SetLocalRegistrationID(local.RegistrationID)
	state.SetRemoteRegistrationID(remoteRegistrationID)
	state.SetSenderBaseKey(baseKey.Serialize())
	return state
}

// Start sets up a session with a device from its prekey bundle and signed
// Kyber prekey. The caller must have checked that the identity is trusted.
func (s *Session) Start(local Local, bundle *prekey.Bundle, kyber *PublicPreKey) error {
	theirIdentity := bundle.IdentityKey()
	if bundle.SignedPreKey() == nil {
		return signalerror.ErrNoSignedPreKey
	} else if !ecc.VerifySignature(theirIdentity.PublicKey(), bundle.SignedPreKey().Serialize(), bundle.SignedPreKeySignature()) {
		return signalerror.ErrInvalidSignature
	}
	kyberSecret, kyberCiphertext, err := kyber.encapsulate(theirIdentity.PublicKey())
	if err != nil {
		return err
	}
	baseKey, err := ecc.GenerateKeyPair()
	if err != nil {
		return err
	}
	ratchetKey, err := ecc.GenerateKeyPair()
	if err != nil {
		return err
	}

	dh := newAgreement()
	dh.add(bundle.SignedPreKey(), local.Identity.PrivateKey())
	dh.add(theirIdentity.PublicKey(), baseKey.PrivateKey())
	dh.add(bundle.SignedPreKey(), baseKey.PrivateKey())
	if bundle.PreKey() != nil {
		dh.add(bundle.PreKey(), baseKey.PrivateKey())
	}
	rootKey, receiverChain, err := dh.derive(kyberSecret)
	if err != nil {
		return err
	}
	sending, err := rootKey.CreateChain(bundle.SignedPreKey(), ratchetKey)
	if err != nil {
		return err
	}

	state := newState(local, theirIdentity, bundle.RegistrationID(), baseKey.PublicKey())
	state.AddReceiverChain(bundle.SignedPreKey(), receiverChain)
	state.SetSenderChain(ratchetKey, sending.ChainKey)
	state.SetRootKey(sending.RootKey)
	state.SetUnacknowledgedPreKeyMessage(bundle.PreKeyID(), bundle.SignedPreKeyID(), baseKey.PublicKey())
	s.push(&sessionState{signal: state, kyberID: kyber.ID, kyberCiphertext: kyberCiphertext})
	return nil
}

// Encrypt encrypts a message in the current session state. isPreKey is whether
// it has to be sent as a prekey message.
func (s *Session) Encrypt(plaintext []byte) (ciphertext []byte, isPreKey bool, err error) {
	if !s.Exists() || !s.states[0].signal.HasSenderChain() {
		return nil, false, signalerror.ErrUninitializedSession
	}
	current := s.states[0]
	state := current.signal
	chainKey := state.SenderChainKey()
	msgKeys := chainKey.MessageKeys()
	body, err := cipher.EncryptCbc(msgKeys.Iv(), msgKeys.CipherKey(), plaintext)
	if err != nil {
		return nil, false, err
	}
	out, err := buildMessage(
		msgKeys, chainKey.Index(), state.PreviousCounter(), state.SenderRatchetKey(), body,
		state.LocalIdentityKey(), state.RemoteIdentityKey(),
	)
	if err != nil {
		return nil, false, err
	}
	if state.HasUnacknowledgedPreKeyMessage() {
		isPreKey = true
		if out, err = buildPreKeyMessage(current, out); err != nil {
			return nil, false, err
		}
	}
	state.SetSenderChainKey(chainKey.NextKey())
	return out, isPreKey, nil
}

// startFrom sets up the session that a received prekey message belongs to.
func (s *Session) startFrom(local Local, msg *PreKeyMessage, ours *ReceiverKeys) (*sessionState, error) {
	if ours.SignedPreKey == nil {
		return nil, fmt.Errorf("%w with ID %d", signalerror.ErrNoSignedPreKey, msg.SignedPreKeyID)
	} else if msg.PreKeyID != nil && ours.OneTimePreKey == nil {
		return nil, fmt.Errorf("%w with ID %d", signalerror.ErrNoOneTimeKeyFound, *msg.PreKeyID)
	} else if ours.Kyber == nil {
		return nil, ErrNoKyberKey
	}
	kyberSecret, err := ours.Kyber.decapsulate(msg.KyberCiphertext)
	if err != nil {
		return nil, err
	}
	dh := newAgreement()
	dh.add(msg.IdentityKey.PublicKey(), ours.SignedPreKey.PrivateKey())
	dh.add(msg.BaseKey, local.Identity.PrivateKey())
	dh.add(msg.BaseKey, ours.SignedPreKey.PrivateKey())
	if msg.PreKeyID != nil {
		dh.add(msg.BaseKey, ours.OneTimePreKey.PrivateKey())
	}
	rootKey, senderChain, err := dh.derive(kyberSecret)
	if err != nil {
		return nil, err
	}
	state := newState(local, msg.IdentityKey, msg.RegistrationID, msg.BaseKey)
	state.SetSenderChain(ours.SignedPreKey, senderChain)
	state.SetRootKey(rootKey)
	return &sessionState{signal: state}, nil
}

func (s *Session) findBaseKey(baseKey ecc.ECPublicKeyable) int {
	raw := baseKey.Serialize()
	for i, state := range s.states {
		if bytes.Equal(state.signal.SenderBaseKey(), raw) {
			return i
		}
	}
	return -1
}

// DecryptPreKey decrypts a message that carries its session's setup. loadKeys
// is asked for our prekeys if the session is new to us. Those that can be used
// only once must be deleted together with storing the session, and usedKeys has
// them for that; it's nil if the session was already known. The session is
// unchanged if there's an error.
func (s *Session) DecryptPreKey(
	ctx context.Context, local Local, msg *PreKeyMessage, loadKeys func(context.Context) (*ReceiverKeys, error),
) (plaintext []byte, usedKeys *ReceiverKeys, err error) {
	if i := s.findBaseKey(msg.BaseKey); i >= 0 {
		known := s.states[i].signal.RemoteIdentityKey().PublicKey().PublicKey()
		if known != msg.IdentityKey.PublicKey().PublicKey() {
			return nil, nil, fmt.Errorf("%w: identity key doesn't match the session", ErrInvalidMessage)
		}
		plaintext, err = s.decryptAt(ctx, i, msg.message)
		return plaintext, nil, err
	}
	if msg.KyberPreKeyID == nil || len(msg.KyberCiphertext) == 0 {
		return nil, nil, ErrNoKyberKey
	}
	ours, err := loadKeys(ctx)
	if err != nil {
		return nil, nil, err
	}
	state, err := s.startFrom(local, msg, ours)
	if err != nil {
		return nil, nil, err
	}
	plaintext, err = decryptWith(ctx, state.signal, msg.message)
	if err != nil {
		return nil, nil, err
	}
	s.push(state)
	return plaintext, ours, nil
}

// Decrypt decrypts the content of an <enc type="msg">. The session is
// unchanged if there's an error.
func (s *Session) Decrypt(ctx context.Context, data []byte) ([]byte, error) {
	msg, err := parseMessage(data)
	if err != nil {
		return nil, err
	} else if !s.Exists() {
		return nil, signalerror.ErrNoSessionForUser
	}
	for i := range s.states {
		plaintext, err := s.decryptAt(ctx, i, msg)
		if err == nil || errors.Is(err, signalerror.ErrOldCounter) {
			return plaintext, err
		} else if len(s.states) == 1 {
			return nil, err
		}
	}
	return nil, signalerror.ErrNoValidSessions
}

// decryptAt decrypts with one of the states and makes it the current one.
func (s *Session) decryptAt(ctx context.Context, i int, msg *protocol.SignalMessage) ([]byte, error) {
	// A failed attempt leaves its marks on the state, so use a copy.
	attempt, err := record.NewStateFromBytes(s.states[i].signal.Serialize(), serializer.State)
	if err != nil {
		return nil, err
	}
	plaintext, err := decryptWith(ctx, attempt, msg)
	if err != nil {
		return nil, err
	}
	s.states = append(s.states[:i:i], s.states[i+1:]...)
	s.push(&sessionState{signal: attempt})
	return plaintext, nil
}

func decryptWith(ctx context.Context, state *record.State, msg *protocol.SignalMessage) ([]byte, error) {
	plaintext, _, err := (&session.Cipher{}).DecryptWithState(ctx, state, msg)
	return plaintext, err
}
