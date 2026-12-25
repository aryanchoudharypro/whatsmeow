package pqsignal

import (
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"

	"go.mau.fi/libsignal/ecc"
	"go.mau.fi/libsignal/keys/identity"
	"go.mau.fi/libsignal/keys/message"
	"go.mau.fi/libsignal/protocol"
	"go.mau.fi/libsignal/serialize"
	"google.golang.org/protobuf/proto"
)

const (
	// versionByte is session version 4 as both the current and the message version.
	versionByte = 4<<4 | 4
	macLength   = 8
	pubKeySize  = 33
)

// ErrInvalidMessage is returned for messages that can't be parsed.
var ErrInvalidMessage = errors.New("invalid signal message")

var serializer = serialize.NewProtoBufSerializer()

// PreKeyMessage is a received message that carries what is needed to set up
// the session it was encrypted in.
type PreKeyMessage struct {
	RegistrationID  uint32
	PreKeyID        *uint32
	SignedPreKeyID  uint32
	KyberPreKeyID   *uint32
	KyberCiphertext []byte
	BaseKey         ecc.ECPublicKeyable
	IdentityKey     *identity.Key

	message *protocol.SignalMessage
}

// WhatsApp accepts both versions in any session, whichever it was set up with.
func checkVersion(data []byte) error {
	if len(data) == 0 {
		return fmt.Errorf("%w: empty", ErrInvalidMessage)
	} else if version := data[0] >> 4; version != 3 && version != 4 {
		return fmt.Errorf("%w: unsupported version %d", ErrInvalidMessage, version)
	}
	return nil
}

func parsePublicKey(raw []byte, name string) (ecc.ECPublicKeyable, error) {
	if len(raw) != pubKeySize || raw[0] != ecc.DjbType {
		return nil, fmt.Errorf("%w: malformed %s", ErrInvalidMessage, name)
	}
	return ecc.NewDjbECPublicKey([32]byte(raw[1:])), nil
}

// isCanonicalPoint is whether the key is the one encoding of its curve point.
// Sessions are recognized by the base key's bytes, so a second encoding of the
// same key would pass for a new session.
func isCanonicalPoint(key [32]byte) bool {
	if key[31] != 0x7F {
		return key[31] < 0x7F
	}
	for i := 30; i > 0; i-- {
		if key[i] != 0xFF {
			return true
		}
	}
	return key[0] < 0xED
}

// ParsePreKeyMessage parses the content of an <enc type="pkmsg">.
func ParsePreKeyMessage(data []byte) (*PreKeyMessage, error) {
	if err := checkVersion(data); err != nil {
		return nil, err
	}
	var parsed serialize.PreKeySignalMessage
	if err := proto.Unmarshal(data[1:], &parsed); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidMessage, err)
	}
	if parsed.SignedPreKeyId == nil {
		return nil, fmt.Errorf("%w: no signed prekey ID", ErrInvalidMessage)
	}
	baseKey, err := parsePublicKey(parsed.GetBaseKey(), "base key")
	if err != nil {
		return nil, err
	} else if !isCanonicalPoint(baseKey.PublicKey()) {
		return nil, fmt.Errorf("%w: non-canonical base key", ErrInvalidMessage)
	}
	identityKey, err := parsePublicKey(parsed.GetIdentityKey(), "identity key")
	if err != nil {
		return nil, err
	}
	inner, err := parseMessage(parsed.GetMessage())
	if err != nil {
		return nil, err
	}
	return &PreKeyMessage{
		RegistrationID:  parsed.GetRegistrationId(),
		PreKeyID:        parsed.PreKeyId,
		SignedPreKeyID:  parsed.GetSignedPreKeyId(),
		KyberPreKeyID:   parsed.KyberPreKeyId,
		KyberCiphertext: parsed.GetKyberCiphertext(),
		BaseKey:         baseKey,
		IdentityKey:     identity.NewKey(identityKey),
		message:         inner,
	}, nil
}

// parseMessage reads a ratchet message into libsignal's form. libsignal only
// takes version 3, which is also what the session states say, but it checks
// the MAC over MacInput, which has the version byte that was received.
func parseMessage(data []byte) (*protocol.SignalMessage, error) {
	if err := checkVersion(data); err != nil {
		return nil, err
	} else if len(data) <= 1+macLength {
		return nil, fmt.Errorf("%w: too short", ErrInvalidMessage)
	}
	body, mac := data[:len(data)-macLength], data[len(data)-macLength:]
	var parsed serialize.SignalMessage
	if err := proto.Unmarshal(body[1:], &parsed); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidMessage, err)
	}
	if _, err := parsePublicKey(parsed.GetRatchetKey(), "ratchet key"); err != nil {
		return nil, err
	} else if parsed.Counter == nil || len(parsed.GetCiphertext()) == 0 {
		return nil, fmt.Errorf("%w: incomplete", ErrInvalidMessage)
	}
	return protocol.NewSignalMessageFromStruct(&protocol.SignalMessageStructure{
		RatchetKey:      parsed.GetRatchetKey(),
		Counter:         parsed.GetCounter(),
		PreviousCounter: parsed.GetPreviousCounter(),
		CipherText:      parsed.GetCiphertext(),
		Version:         protocol.CurrentVersion,
		Mac:             mac,
		MacInput:        body,
	}, serializer.SignalMessage)
}

func buildMessage(
	msgKeys *message.Keys,
	counter, previousCounter uint32,
	ratchetKey ecc.ECPublicKeyable,
	ciphertext []byte,
	sender, receiver *identity.Key,
) ([]byte, error) {
	body, err := proto.MarshalOptions{}.MarshalAppend([]byte{versionByte}, &serialize.SignalMessage{
		RatchetKey:      ratchetKey.Serialize(),
		Counter:         &counter,
		PreviousCounter: &previousCounter,
		Ciphertext:      ciphertext,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to marshal signal message: %w", err)
	}
	mac := hmac.New(sha256.New, msgKeys.MacKey())
	mac.Write(sender.PublicKey().Serialize())
	mac.Write(receiver.PublicKey().Serialize())
	mac.Write(body)
	return append(body, mac.Sum(nil)[:macLength]...), nil
}

func buildPreKeyMessage(state *sessionState, inner []byte) ([]byte, error) {
	if state.kyberCiphertext == nil {
		return nil, fmt.Errorf("%w: unacknowledged session has no kyber ciphertext", ErrNoKyberKey)
	}
	items, err := state.signal.UnackPreKeyMessageItems()
	if err != nil {
		return nil, err
	}
	out := &serialize.PreKeySignalMessage{
		RegistrationId:  proto.Uint32(state.signal.LocalRegistrationID()),
		SignedPreKeyId:  proto.Uint32(items.SignedPreKeyID()),
		KyberPreKeyId:   proto.Uint32(state.kyberID),
		KyberCiphertext: state.kyberCiphertext,
		BaseKey:         items.BaseKey().Serialize(),
		IdentityKey:     state.signal.LocalIdentityKey().PublicKey().Serialize(),
		Message:         inner,
	}
	if preKeyID := items.PreKeyID(); preKeyID != nil && !preKeyID.IsEmpty {
		out.PreKeyId = proto.Uint32(preKeyID.Value)
	}
	data, err := proto.MarshalOptions{}.MarshalAppend([]byte{versionByte}, out)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal prekey signal message: %w", err)
	}
	return data, nil
}
