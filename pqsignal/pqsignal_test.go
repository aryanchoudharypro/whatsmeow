package pqsignal

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"testing"

	"go.mau.fi/libsignal/ecc"
	"go.mau.fi/libsignal/keys/identity"
	"go.mau.fi/libsignal/keys/prekey"
	"go.mau.fi/libsignal/serialize"
	"go.mau.fi/libsignal/signalerror"
	"go.mau.fi/libsignal/util/optional"
	"google.golang.org/protobuf/proto"

	"go.mau.fi/whatsmeow/util/keys"
)

type hexBytes []byte

func (h *hexBytes) UnmarshalText(text []byte) (err error) {
	*h, err = hex.DecodeString(string(text))
	return
}

type vectorKey struct {
	ID         uint32   `json:"id"`
	Private    hexBytes `json:"privateKeyHex"`
	Public33   hexBytes `json:"publicKey33Hex"`
	Public     hexBytes `json:"publicKeyHex"`
	PKCS8      hexBytes `json:"pkcs8Hex"`
	Ciphertext hexBytes `json:"ciphertextHex"`
	Secret     hexBytes `json:"sharedSecretHex"`
	Signature  hexBytes `json:"signatureHex"`
}

// vectors is testdata/pqxdh-wa.json: output of WhatsApp Web 2.3000.1055010747.
type vectors struct {
	KEM   vectorKey `json:"kem"`
	PKMsg struct {
		Bob struct {
			RegistrationID  uint32    `json:"registrationId"`
			IdentityPrivate hexBytes  `json:"identityPrivateKeyHex"`
			SignedPreKey    vectorKey `json:"signedPreKey"`
			OneTimePreKey   vectorKey `json:"oneTimePreKey"`
			KyberPreKey     vectorKey `json:"kyberPreKey"`
		} `json:"bob"`
		Alice struct {
			RegistrationID uint32   `json:"registrationId"`
			Identity       hexBytes `json:"identityPublicKey33Hex"`
		} `json:"alice"`
		KEMCiphertext hexBytes `json:"kemCiphertextHex"`
		Messages      []struct {
			Counter   uint32   `json:"counter"`
			Plaintext hexBytes `json:"plaintextHex"`
			PKMsg     hexBytes `json:"pkmsgHex"`
		} `json:"messages"`
	} `json:"pkmsg"`
	Signature struct {
		Identity  hexBytes `json:"identityPublicKey33Hex"`
		Kyber     hexBytes `json:"kyberPublicKeyHex"`
		Signature hexBytes `json:"signatureHex"`
	} `json:"signature"`
}

func loadVectors(t *testing.T) (v vectors) {
	t.Helper()
	raw, err := os.ReadFile("testdata/pqxdh-wa.json")
	must(t, err)
	must(t, json.Unmarshal(raw, &v))
	return
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// seedOf finds the 64-byte seed in a PKCS#8 key that has both forms.
func seedOf(t *testing.T, pkcs8 []byte) (seed [KyberSeedSize]byte) {
	t.Helper()
	at := bytes.Index(pkcs8, []byte{0x04, 0x40})
	if at < 0 {
		t.Fatal("no seed in key")
	}
	copy(seed[:], pkcs8[at+2:])
	return
}

func TestKyberMatchesWhatsAppWeb(t *testing.T) {
	v := loadVectors(t)
	key := &PreKey{Seed: seedOf(t, v.KEM.PKCS8)}
	public, err := key.PublicPreKey()
	must(t, err)
	if !bytes.Equal(public.Public, v.KEM.Public) {
		t.Error("public key derived from the seed doesn't match")
	}
	secret, err := key.decapsulate(v.KEM.Ciphertext)
	must(t, err)
	if !bytes.Equal(secret, v.KEM.Secret) {
		t.Error("shared secret doesn't match")
	}
	signed := &PublicPreKey{Public: v.Signature.Kyber, Signature: [64]byte(v.Signature.Signature)}
	signer := ecc.NewDjbECPublicKey([32]byte(v.Signature.Identity[1:]))
	if _, _, err = signed.encapsulate(signer); err != nil {
		t.Errorf("WhatsApp Web's signature was refused: %v", err)
	}
	signed.Signature[5] ^= 1
	if _, _, err = signed.encapsulate(signer); !errors.Is(err, ErrInvalidKyberKey) {
		t.Errorf("a broken signature gave %v", err)
	}
}

func TestDecryptsWhatsAppWebMessages(t *testing.T) {
	v := loadVectors(t).PKMsg
	pair := ecc.CreateKeyPair(v.Bob.IdentityPrivate)
	local := Local{
		Identity:       identity.NewKeyPair(identity.NewKey(pair.PublicKey()), pair.PrivateKey()),
		RegistrationID: v.Bob.RegistrationID,
	}
	ours := &ReceiverKeys{
		SignedPreKey:  ecc.CreateKeyPair(v.Bob.SignedPreKey.Private),
		OneTimePreKey: ecc.CreateKeyPair(v.Bob.OneTimePreKey.Private),
		Kyber:         &PreKey{ID: v.Bob.KyberPreKey.ID, Seed: seedOf(t, v.Bob.KyberPreKey.PKCS8)},
	}
	// Last message first: the ratchet has to keep the skipped key.
	for _, order := range [][]int{{0, 1}, {1, 0}} {
		var sess Session
		for n, i := range order {
			msg, err := ParsePreKeyMessage(v.Messages[i].PKMsg)
			must(t, err)
			if *msg.PreKeyID != v.Bob.OneTimePreKey.ID || msg.SignedPreKeyID != v.Bob.SignedPreKey.ID ||
				*msg.KyberPreKeyID != v.Bob.KyberPreKey.ID || msg.RegistrationID != v.Alice.RegistrationID {
				t.Fatalf("unexpected message fields: %+v", msg)
			}
			if !bytes.Equal(msg.KyberCiphertext, v.KEMCiphertext) || !bytes.Equal(msg.IdentityKey.Serialize(), v.Alice.Identity) {
				t.Fatal("message keys don't match")
			}
			plaintext, used, err := sess.DecryptPreKey(t.Context(), local, msg, func(context.Context) (*ReceiverKeys, error) {
				return ours, nil
			})
			must(t, err)
			if !bytes.Equal(plaintext, v.Messages[i].Plaintext) {
				t.Errorf("message %d decrypted to %x", i, plaintext)
			}
			if (used != nil) != (n == 0) {
				t.Errorf("message %d: used keys = %v", i, used)
			}
			sess = *reload(t, &sess)
		}
	}
}

// reload is a round trip through the stored form.
func reload(t *testing.T, sess *Session) *Session {
	t.Helper()
	loaded, err := ParseSession(sess.Serialize())
	must(t, err)
	return loaded
}

// party is one side of a conversation, with its session kept as stored bytes.
type party struct {
	t       *testing.T
	pair    *keys.KeyPair
	local   Local
	signed  *keys.PreKey
	oneTime *keys.PreKey
	kyber   *PreKey
	session []byte
	loads   int
}

func ecPair(kp keys.KeyPair) *ecc.ECKeyPair {
	return ecc.NewECKeyPair(ecc.NewDjbECPublicKey(*kp.Pub), ecc.NewDjbECPrivateKey(*kp.Priv))
}

func newParty(t *testing.T) *party {
	t.Helper()
	pair := keys.NewKeyPair()
	kyber, err := NewPreKey(77, pair, false)
	must(t, err)
	ec := ecPair(*pair)
	return &party{
		t: t, pair: pair, signed: pair.CreateSignedPreKey(5), oneTime: keys.NewPreKey(9), kyber: kyber,
		local: Local{Identity: identity.NewKeyPair(identity.NewKey(ec.PublicKey()), ec.PrivateKey()), RegistrationID: 1234},
	}
}

func (p *party) bundle() (*prekey.Bundle, *PublicPreKey) {
	p.t.Helper()
	kyber, err := p.kyber.PublicPreKey()
	must(p.t, err)
	id, oneTime := optional.NewEmptyUint32(), ecc.ECPublicKeyable(nil)
	if p.oneTime != nil {
		id, oneTime = optional.NewOptionalUint32(p.oneTime.KeyID), ecc.NewDjbECPublicKey(*p.oneTime.Pub)
	}
	return prekey.NewBundle(p.local.RegistrationID, 0, id, p.signed.KeyID, oneTime,
		ecc.NewDjbECPublicKey(*p.signed.Pub), *p.signed.Signature, p.local.Identity.PublicKey()), kyber
}

func (p *party) load() *Session {
	p.t.Helper()
	sess, err := ParseSession(p.session)
	must(p.t, err)
	return sess
}

func (p *party) start(with *party) {
	p.t.Helper()
	sess := p.load()
	bundle, kyber := with.bundle()
	must(p.t, sess.Start(p.local, bundle, kyber))
	p.session = sess.Serialize()
}

type sealed struct {
	data     []byte
	isPreKey bool
}

func (p *party) encrypt(text string) sealed {
	p.t.Helper()
	sess := p.load()
	data, isPreKey, err := sess.Encrypt([]byte(text))
	must(p.t, err)
	p.session = sess.Serialize()
	if data[0] != 0x44 {
		p.t.Fatalf("version byte is %x", data[0])
	}
	return sealed{data, isPreKey}
}

func (p *party) decrypt(msg sealed) (string, error) {
	p.t.Helper()
	sess := p.load()
	var plaintext []byte
	var err error
	if msg.isPreKey {
		var parsed *PreKeyMessage
		if parsed, err = ParsePreKeyMessage(msg.data); err != nil {
			return "", err
		}
		plaintext, _, err = sess.DecryptPreKey(p.t.Context(), p.local, parsed, func(context.Context) (*ReceiverKeys, error) {
			p.loads++
			out := &ReceiverKeys{SignedPreKey: ecPair(p.signed.KeyPair), Kyber: p.kyber}
			if parsed.PreKeyID != nil && p.oneTime != nil {
				out.OneTimePreKey = ecPair(p.oneTime.KeyPair)
			}
			return out, nil
		})
	} else {
		plaintext, err = sess.Decrypt(p.t.Context(), msg.data)
	}
	if err != nil {
		if !bytes.Equal(sess.Serialize(), p.session) {
			p.t.Error("a failed decryption changed the session")
		}
		return "", err
	}
	p.session = sess.Serialize()
	return string(plaintext), nil
}

func (p *party) expect(msg sealed, want string) {
	p.t.Helper()
	got, err := p.decrypt(msg)
	if err != nil {
		p.t.Fatalf("failed to decrypt %q: %v", want, err)
	} else if got != want {
		p.t.Fatalf("got %q, want %q", got, want)
	}
}

func TestConversation(t *testing.T) {
	for _, withOneTime := range []bool{true, false} {
		t.Run(fmt.Sprintf("one-time prekey %t", withOneTime), func(t *testing.T) {
			alice, bob := newParty(t), newParty(t)
			if !withOneTime {
				bob.oneTime = nil
			}
			alice.start(bob)
			first, second := alice.encrypt("one"), alice.encrypt("two")
			if !first.isPreKey || !second.isPreKey {
				t.Fatal("messages before an answer must be prekey messages")
			}
			bob.expect(second, "two")
			bob.expect(first, "one")
			if bob.loads != 1 {
				t.Errorf("prekeys were loaded %d times", bob.loads)
			}
			if _, err := bob.decrypt(first); !errors.Is(err, signalerror.ErrOldCounter) {
				t.Errorf("a repeated message gave %v", err)
			}
			var late []sealed
			for i := range 5 {
				reply := bob.encrypt(fmt.Sprint("reply ", i))
				if reply.isPreKey {
					t.Fatal("the answering side sent a prekey message")
				}
				alice.expect(reply, fmt.Sprint("reply ", i))
				late = append(late, alice.encrypt(fmt.Sprint("late ", i)))
				msg := alice.encrypt(fmt.Sprint("message ", i))
				if msg.isPreKey {
					t.Fatal("still a prekey message after an answer")
				}
				bob.expect(msg, fmt.Sprint("message ", i))
			}
			for i, msg := range late[2:] {
				bob.expect(msg, fmt.Sprint("late ", i+2))
			}
		})
	}
}

func TestBothSidesStart(t *testing.T) {
	alice, bob := newParty(t), newParty(t)
	alice.start(bob)
	bob.start(alice)
	fromAlice, fromBob := alice.encrypt("from alice"), bob.encrypt("from bob")
	bob.expect(fromAlice, "from alice")
	alice.expect(fromBob, "from bob")
	for i := range 4 {
		text := fmt.Sprint("later ", i)
		bob.expect(alice.encrypt(text), text)
		alice.expect(bob.encrypt(text), text)
	}
}

func TestReplacedSessionStillDecrypts(t *testing.T) {
	alice, bob := newParty(t), newParty(t)
	alice.start(bob)
	bob.expect(alice.encrypt("a"), "a")
	alice.expect(bob.encrypt("b"), "b")
	onItsWay := alice.encrypt("old session")
	alice.start(bob)
	bob.expect(alice.encrypt("new session"), "new session")
	bob.expect(onItsWay, "old session")
	for range maxArchivedStates + 5 {
		alice.start(bob)
	}
	if n := len(alice.load().states); n != maxArchivedStates+1 {
		t.Errorf("%d states are kept", n)
	}
}

func TestVersionByteIsAuthenticated(t *testing.T) {
	alice, bob := newParty(t), newParty(t)
	alice.start(bob)
	bob.expect(alice.encrypt("a"), "a")
	alice.expect(bob.encrypt("b"), "b")
	msg := alice.encrypt("c")
	msg.data[0] = 0x33
	if _, err := bob.decrypt(msg); !errors.Is(err, signalerror.ErrBadMAC) {
		t.Errorf("a changed version byte gave %v", err)
	}
	msg.data[0] = 0x22
	if _, err := bob.decrypt(msg); !errors.Is(err, ErrInvalidMessage) {
		t.Errorf("an unknown version gave %v", err)
	}
	msg.data[0] = 0x44
	bob.expect(msg, "c")
}

func TestRefusedBundles(t *testing.T) {
	alice, bob := newParty(t), newParty(t)
	bundle, kyber := bob.bundle()
	bad := func(change func(*PublicPreKey)) *PublicPreKey {
		out := *kyber
		out.Public = bytes.Clone(kyber.Public)
		change(&out)
		return &out
	}
	resign := func(k *PublicPreKey) {
		k.Signature = ecc.CalculateSignature(ecc.NewDjbECPrivateKey(*bob.pair.Priv), k.Public)
	}
	for name, key := range map[string]*PublicPreKey{
		"signature":       bad(func(k *PublicPreKey) { k.Signature[0] ^= 1 }),
		"unsigned change": bad(func(k *PublicPreKey) { k.Public[0] ^= 1 }),
		"out of range ID": bad(func(k *PublicPreKey) { k.ID = KyberPreKeyIDLimit }),
		"short key":       bad(func(k *PublicPreKey) { k.Public = k.Public[1:]; resign(k) }),
		"not a key":       bad(func(k *PublicPreKey) { k.Public = bytes.Repeat([]byte{0xFF}, KyberPublicKeySize); resign(k) }),
	} {
		var sess Session
		if err := sess.Start(alice.local, bundle, key); !errors.Is(err, ErrInvalidKyberKey) || sess.Exists() {
			t.Errorf("%s: got %v, session exists: %t", name, err, sess.Exists())
		}
	}
}

func TestMissingKeys(t *testing.T) {
	alice, bob := newParty(t), newParty(t)
	alice.start(bob)
	msg := alice.encrypt("a")
	kyber, oneTime := bob.kyber, bob.oneTime
	bob.kyber = nil
	if _, err := bob.decrypt(msg); !errors.Is(err, ErrNoKyberKey) {
		t.Errorf("without the kyber key: %v", err)
	}
	bob.kyber, bob.oneTime = kyber, nil
	if _, err := bob.decrypt(msg); !errors.Is(err, signalerror.ErrNoOneTimeKeyFound) {
		t.Errorf("without the one-time key: %v", err)
	}
	other, err := NewPreKey(77, bob.pair, false)
	must(t, err)
	bob.kyber, bob.oneTime = other, oneTime
	if _, err = bob.decrypt(msg); err == nil {
		t.Error("decrypted with another kyber key")
	}
	bob.kyber = kyber
	bob.expect(msg, "a")
}

func TestMalformedMessages(t *testing.T) {
	alice, bob := newParty(t), newParty(t)
	alice.start(bob)
	msg := alice.encrypt("a")
	for i := range len(msg.data) {
		// Cut between two fields it can still parse, but without the last one.
		if parsed, err := ParsePreKeyMessage(msg.data[:i]); err == nil && parsed.KyberCiphertext != nil {
			t.Fatalf("parsed a message cut to %d bytes", i)
		}
		_, _ = parseMessage(msg.data[:i])
	}
	change := func(fn func(*serialize.PreKeySignalMessage)) []byte {
		var parsed serialize.PreKeySignalMessage
		must(t, proto.Unmarshal(msg.data[1:], &parsed))
		fn(&parsed)
		out, err := proto.Marshal(&parsed)
		must(t, err)
		return append([]byte{versionByte}, out...)
	}
	// The same point with the top bit set, and the field's order plus one.
	highBit := change(func(m *serialize.PreKeySignalMessage) { m.BaseKey[32] |= 0x80 })
	overflow := change(func(m *serialize.PreKeySignalMessage) {
		m.BaseKey = append([]byte{5, 0xEE}, bytes.Repeat([]byte{0xFF}, 31)...)
		m.BaseKey[32] = 0x7F
	})
	for _, data := range [][]byte{highBit, overflow, change(func(m *serialize.PreKeySignalMessage) { m.IdentityKey = nil })} {
		if _, err := ParsePreKeyMessage(data); !errors.Is(err, ErrInvalidMessage) {
			t.Errorf("got %v", err)
		}
	}
	noKyber := sealed{change(func(m *serialize.PreKeySignalMessage) { m.KyberPreKeyId, m.KyberCiphertext = nil, nil }), true}
	if _, err := bob.decrypt(noKyber); !errors.Is(err, ErrNoKyberKey) {
		t.Errorf("without kyber fields: %v", err)
	}
	bob.expect(msg, "a")
	// Once the session is known the setup fields don't matter, but the
	// identity still has to be the session's.
	msg = alice.encrypt("b")
	mallory := newParty(t)
	forged := sealed{change(func(m *serialize.PreKeySignalMessage) {
		m.IdentityKey = mallory.local.Identity.PublicKey().Serialize()
	}), true}
	if _, err := bob.decrypt(forged); !errors.Is(err, ErrInvalidMessage) {
		t.Errorf("another identity: %v", err)
	}
	bob.expect(sealed{change(func(m *serialize.PreKeySignalMessage) { m.KyberPreKeyId, m.KyberCiphertext = nil, nil }), true}, "b")
}
