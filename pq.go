package whatsmeow

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"time"

	"go.mau.fi/libsignal/keys/identity"
	"go.mau.fi/libsignal/keys/prekey"
	"go.mau.fi/libsignal/signalerror"

	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/pqsignal"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// The server flags of post-quantum encryption (WAWebPQGatingUtils). All of
// them are off by default.
const (
	ABPropPQKeysUpload         = 21198 // pq_keys_upload (default false)
	ABPropPQ1on1MessageEnabled = 24160 // pq_1on1_message_enabled (default false)
	ABPropPQBatchUploadSize    = 21201 // pq_batch_upload_size (default 10)
	ABPropPQMaxKeysOnServer    = 21200 // pq_max_keys_on_server (default 200)
)

const (
	defaultPQBatchSize = 10
	defaultPQMaxKeys   = 200
	// The server's sizes are only followed up to these.
	maxPQBatchSize = 100
	maxPQMaxKeys   = 1000

	// kyberPreKeyLifetime is how long the private halves of uploaded Kyber
	// prekeys are kept. Every full upload replaces the ones on the server.
	kyberPreKeyLifetime = 90 * 24 * time.Hour

	encSessionTypePQ = "pq"
	hostedDeviceID   = 99
)

type pqGates struct {
	// keysUpload is whether to keep Kyber prekeys on the server, which is
	// what lets others start post-quantum sessions with us.
	keysUpload bool
	// messages is whether to use post-quantum sessions in 1:1 chats.
	messages  bool
	batchSize uint32
	maxKeys   uint32
}

func newPQGates(props ABProps) pqGates {
	size := func(code int, def, limit uint32) uint32 {
		value, err := strconv.ParseUint(props[code], 10, 32)
		if err != nil || value == 0 {
			return def
		}
		return min(uint32(value), limit)
	}
	gates := pqGates{
		keysUpload: props.Bool(ABPropPQKeysUpload, false),
		batchSize:  size(ABPropPQBatchUploadSize, defaultPQBatchSize, maxPQBatchSize),
		maxKeys:    size(ABPropPQMaxKeysOnServer, defaultPQMaxKeys, maxPQMaxKeys),
	}
	gates.messages = gates.keysUpload && props.Bool(ABPropPQ1on1MessageEnabled, false)
	gates.batchSize = min(gates.batchSize, gates.maxKeys)
	return gates
}

func (cli *Client) pqGates() pqGates {
	if cli.DisablePQ || cli.MessengerConfig != nil || cli.Store.PQ == nil || cli.Store.ConnState == nil {
		return pqGates{}
	}
	cli.abPropsLock.Lock()
	defer cli.abPropsLock.Unlock()
	return newPQGates(cli.abPropsCache)
}

// canHavePQSession is whether there can be a post-quantum session with the
// device. Only LID addresses have them, and hosted devices and bots don't.
func canHavePQSession(device types.JID) bool {
	return device.Server == types.HiddenUserServer && device.Device != hostedDeviceID && !device.IsBot()
}

// isPQChat is whether messages to the chat may use post-quantum sessions.
func isPQChat(chat types.JID) bool {
	return (chat.Server == types.DefaultUserServer || chat.Server == types.HiddenUserServer) && !chat.IsBot()
}

// ---- Kyber prekeys ----

func kyberPreKeyToNode(tag string, key *pqsignal.PublicPreKey) waBinary.Node {
	var id [4]byte
	binary.BigEndian.PutUint32(id[:], key.ID)
	return waBinary.Node{
		Tag: tag,
		Content: []waBinary.Node{
			{Tag: "id", Content: id[1:]},
			{Tag: "value", Content: key.Public},
			{Tag: "signature", Content: key.Signature[:]},
		},
	}
}

// kyberPreKeyFromBundle reads the Kyber prekey in a prekey bundle or retry
// receipt. Like in WhatsApp Web, a malformed one counts as none.
func kyberPreKeyFromBundle(node *waBinary.Node) *pqsignal.PublicPreKey {
	keysNode, ok := node.GetOptionalChildByTag("keys")
	if !ok {
		keysNode = *node
	}
	keyNode, ok := keysNode.GetOptionalChildByTag("pqkey")
	if !ok {
		if keyNode, ok = keysNode.GetOptionalChildByTag("pq"); !ok {
			return nil
		}
	}
	id, _ := keyNode.GetChildByTag("id").Content.([]byte)
	public, _ := keyNode.GetChildByTag("value").Content.([]byte)
	signature, _ := keyNode.GetChildByTag("signature").Content.([]byte)
	if len(id) != 3 || len(public) != pqsignal.KyberPublicKeySize || len(signature) != 64 {
		return nil
	}
	return &pqsignal.PublicPreKey{
		ID:        binary.BigEndian.Uint32([]byte{0, id[0], id[1], id[2]}),
		Public:    public,
		Signature: [64]byte(signature),
	}
}

// resetPQMigration makes the next uploadPQPreKeys upload a full set again.
// WhatsApp Web does this before every upload of classic prekeys, as that
// replaces the whole key bundle. The caller holds uploadPreKeysLock.
func (cli *Client) resetPQMigration(ctx context.Context) error {
	if cli.Store.ConnState == nil {
		return nil
	}
	return cli.Store.ConnState.PutConnState(ctx, connStatePQMigrated, nil)
}

func (cli *Client) isPQMigrated(ctx context.Context) (bool, error) {
	value, err := cli.Store.ConnState.GetConnState(ctx, connStatePQMigrated)
	return value != nil, err
}

// reserveKyberPreKeyIDs returns the first of count IDs that weren't used
// recently. The caller holds uploadPreKeysLock.
func (cli *Client) reserveKyberPreKeyIDs(ctx context.Context, count uint32) (uint32, error) {
	raw, err := cli.Store.ConnState.GetConnState(ctx, connStateNextKyberPreKeyID)
	if err != nil {
		return 0, fmt.Errorf("failed to get next kyber prekey ID: %w", err)
	}
	next := uint64(1)
	if raw != nil {
		next, err = strconv.ParseUint(string(raw), 10, 32)
		if err != nil {
			return 0, fmt.Errorf("failed to parse next kyber prekey ID: %w", err)
		}
	}
	after := strconv.AppendUint(nil, uint64(kyberPreKeyIDAt(uint32(next), count)), 10)
	if err = cli.Store.ConnState.PutConnState(ctx, connStateNextKyberPreKeyID, after); err != nil {
		return 0, fmt.Errorf("failed to save next kyber prekey ID: %w", err)
	}
	return uint32(next), nil
}

func kyberPreKeyIDAt(start, offset uint32) uint32 {
	return (start + offset) % pqsignal.KyberPreKeyIDLimit
}

// uploadPQPreKeys puts a full set of Kyber prekeys on the server if the server
// flag is on and it hasn't been done since the last classic prekey upload:
// first a last-resort key and one batch, then the rest in batches
// (WAWebUploadPQPrekeysJob).
func (cli *Client) uploadPQPreKeys(ctx context.Context) error {
	gates := cli.pqGates()
	if !gates.keysUpload {
		return nil
	}
	cli.uploadPreKeysLock.Lock()
	defer cli.uploadPreKeysLock.Unlock()
	if migrated, err := cli.isPQMigrated(ctx); err != nil {
		return fmt.Errorf("failed to check if kyber prekeys are uploaded: %w", err)
	} else if migrated {
		return nil
	}
	start, err := cli.reserveKyberPreKeyIDs(ctx, gates.maxKeys+1)
	if err != nil {
		return err
	}
	lastResort, err := pqsignal.NewPreKey(kyberPreKeyIDAt(start, gates.maxKeys), cli.Store.IdentityKey, true)
	if err != nil {
		return err
	}
	if err = cli.sendKyberPreKeys(ctx, start, gates.batchSize, lastResort); err != nil {
		return fmt.Errorf("failed to upload kyber prekeys: %w", err)
	}
	if err = cli.Store.ConnState.PutConnState(ctx, connStatePQMigrated, []byte{1}); err != nil {
		return fmt.Errorf("failed to save that kyber prekeys are uploaded: %w", err)
	}
	if err = cli.Store.PQ.DeleteOldKyberPreKeys(ctx, time.Now().Add(-kyberPreKeyLifetime)); err != nil {
		cli.Log.Warnf("Failed to delete old kyber prekeys: %v", err)
	}
	uploaded := gates.batchSize
	for uploaded < gates.maxKeys {
		count := min(gates.batchSize, gates.maxKeys-uploaded)
		if err = cli.sendKyberPreKeys(ctx, kyberPreKeyIDAt(start, uploaded), count, nil); err != nil {
			// The server asks for more with <pq_count> when these run low.
			return fmt.Errorf("failed to upload more than %d of %d kyber prekeys: %w", uploaded, gates.maxKeys, err)
		}
		uploaded += count
	}
	cli.Log.Infof("Uploaded %d kyber prekeys", uploaded)
	return nil
}

// addPQPreKeys uploads one more batch when the server says it's running low.
func (cli *Client) addPQPreKeys(ctx context.Context) error {
	gates := cli.pqGates()
	if !gates.keysUpload {
		return nil
	}
	cli.uploadPreKeysLock.Lock()
	defer cli.uploadPreKeysLock.Unlock()
	if migrated, err := cli.isPQMigrated(ctx); err != nil {
		return fmt.Errorf("failed to check if kyber prekeys are uploaded: %w", err)
	} else if !migrated {
		return nil
	}
	start, err := cli.reserveKyberPreKeyIDs(ctx, gates.batchSize)
	if err != nil {
		return err
	}
	return cli.sendKyberPreKeys(ctx, start, gates.batchSize, nil)
}

// sendKyberPreKeys generates, stores and uploads prekeys. With a last-resort
// key they replace what the server has, without one they're added to it.
func (cli *Client) sendKyberPreKeys(ctx context.Context, start, count uint32, lastResort *pqsignal.PreKey) error {
	newKeys := make([]*pqsignal.PreKey, 0, count+1)
	ids := make([]uint32, 0, count+1)
	nodes := make([]waBinary.Node, 0, count)
	for i := range count {
		key, err := pqsignal.NewPreKey(kyberPreKeyIDAt(start, i), cli.Store.IdentityKey, false)
		if err != nil {
			return err
		}
		public, err := key.PublicPreKey()
		if err != nil {
			return err
		}
		newKeys = append(newKeys, key)
		ids = append(ids, key.ID)
		nodes = append(nodes, kyberPreKeyToNode("key", public))
	}
	first := waBinary.Node{Tag: "op", Attrs: waBinary.Attrs{"mode": "add"}}
	if lastResort != nil {
		public, err := lastResort.PublicPreKey()
		if err != nil {
			return err
		}
		newKeys = append(newKeys, lastResort)
		ids = append(ids, lastResort.ID)
		first = kyberPreKeyToNode("pq_last_resort_key", public)
	}
	// Stored first: once the server has them, others may use them.
	if err := cli.Store.PQ.PutKyberPreKeys(ctx, newKeys); err != nil {
		return fmt.Errorf("failed to store kyber prekeys: %w", err)
	}
	_, err := cli.sendIQ(ctx, infoQuery{
		Namespace: "encrypt",
		Type:      iqSet,
		To:        types.ServerJID,
		Content:   []waBinary.Node{first, {Tag: "pq_list", Content: nodes}},
	})
	if err != nil {
		var iqErr *IQError
		// Only a refusal proves that the server didn't keep them.
		if errors.As(err, &iqErr) && iqErr.Code >= 400 && iqErr.Code < 500 {
			if delErr := cli.Store.PQ.DeleteKyberPreKeys(ctx, ids); delErr != nil {
				cli.Log.Warnf("Failed to delete refused kyber prekeys: %v", delErr)
			}
		}
		return err
	}
	if err = cli.Store.PQ.MarkKyberPreKeysUploaded(ctx, ids); err != nil {
		return fmt.Errorf("failed to mark kyber prekeys as uploaded: %w", err)
	}
	return nil
}

// getRetryReceiptKyberKey returns the <pqkey> for a retry receipt to the
// sender of a message, or nil if there shouldn't be one.
func (cli *Client) getRetryReceiptKyberKey(ctx context.Context, info *types.MessageInfo) *waBinary.Node {
	if info.IsGroup || info.IsFromMe || !isPQChat(info.Chat) || !isPQChat(info.Sender) || !cli.pqGates().messages {
		return nil
	}
	migrated, err := cli.isPQMigrated(ctx)
	if err != nil {
		cli.Log.Warnf("Failed to check if kyber prekeys are uploaded: %v", err)
		return nil
	} else if !migrated {
		return nil
	}
	key, err := cli.Store.PQ.GetLatestKyberLastResort(ctx)
	if err != nil {
		cli.Log.Warnf("Failed to get kyber last-resort key for retry receipt: %v", err)
		return nil
	} else if key == nil {
		return nil
	}
	public, err := key.PublicPreKey()
	if err != nil {
		cli.Log.Warnf("Failed to load kyber last-resort key for retry receipt: %v", err)
		return nil
	}
	node := kyberPreKeyToNode("pqkey", public)
	return &node
}

// ---- Sessions ----

func (cli *Client) pqLocal() pqsignal.Local {
	return pqsignal.Local{Identity: cli.Store.GetIdentityKeyPair(), RegistrationID: cli.Store.RegistrationID}
}

func (cli *Client) loadPQSession(ctx context.Context, address string) (*pqsignal.Session, error) {
	raw, err := cli.Store.PQ.GetPQSession(ctx, address)
	if err != nil {
		return nil, fmt.Errorf("failed to load post-quantum session with %s: %w", address, err)
	}
	return pqsignal.ParseSession(raw)
}

// trustPQIdentity checks the identity key of a device before a new session is
// set up with it. If the key is new and gets trusted, both kinds of sessions
// with the old one are deleted, and cleared is true.
func (cli *Client) trustPQIdentity(ctx context.Context, device types.JID, key *identity.Key) (cleared bool, err error) {
	trusted, err := cli.Store.IsTrustedIdentity(ctx, device.SignalAddress(), key)
	if err != nil {
		return false, err
	} else if trusted {
		return false, nil
	} else if !cli.AutoTrustIdentity {
		return false, signalerror.ErrUntrustedIdentity
	}
	cli.Log.Warnf("Identity of %s changed in post-quantum session setup, clearing stored identity", device)
	if err = cli.clearUntrustedIdentity(ctx, device); err != nil {
		return false, fmt.Errorf("failed to clear untrusted identity: %w", err)
	}
	return true, nil
}

// encryptPQMessageForDevice encrypts a message in the post-quantum session
// with a device. If there's a kyber key, a new session is set up from it and
// the bundle: always with replace, else only if there's none yet.
func (cli *Client) encryptPQMessageForDevice(
	ctx context.Context,
	plaintext []byte,
	to types.JID,
	bundle *prekey.Bundle,
	kyber *pqsignal.PublicPreKey,
	replace bool,
	extraAttrs waBinary.Attrs,
) (*waBinary.Node, bool, error) {
	cli.pqSessionLock.Lock()
	defer cli.pqSessionLock.Unlock()
	address := to.SignalAddress()
	sess, err := cli.loadPQSession(ctx, address.String())
	if err != nil {
		return nil, false, err
	}
	if bundle != nil && kyber != nil && (replace || !sess.Exists()) {
		cleared, err := cli.trustPQIdentity(ctx, to, bundle.IdentityKey())
		if err != nil {
			return nil, false, err
		} else if cleared {
			sess = &pqsignal.Session{}
		}
		if err = sess.Start(cli.pqLocal(), bundle, kyber); err != nil {
			return nil, false, fmt.Errorf("failed to start post-quantum session: %w", err)
		}
	} else if !sess.Exists() {
		return nil, false, fmt.Errorf("%w with %s", ErrNoSession, address)
	}
	if trusted, err := cli.Store.IsTrustedIdentity(ctx, address, sess.RemoteIdentity()); err != nil {
		return nil, false, err
	} else if !trusted {
		return nil, false, signalerror.ErrUntrustedIdentity
	}
	ciphertext, isPreKey, err := sess.Encrypt(padMessage(plaintext))
	if err != nil {
		return nil, false, fmt.Errorf("cipher encryption failed: %w", err)
	}
	if err = cli.Store.SaveIdentity(ctx, address, sess.RemoteIdentity()); err != nil {
		return nil, false, err
	}
	if err = cli.Store.PQ.PutPQSession(ctx, address.String(), sess.Serialize()); err != nil {
		return nil, false, fmt.Errorf("failed to store post-quantum session with %s: %w", address, err)
	}
	encAttrs := waBinary.Attrs{
		"v":            "2",
		"type":         "msg",
		"session_type": encSessionTypePQ,
	}
	if isPreKey {
		encAttrs["type"] = "pkmsg"
	}
	maps.Copy(encAttrs, extraAttrs)
	return &waBinary.Node{Tag: "enc", Attrs: encAttrs, Content: ciphertext}, isPreKey, nil
}

// deletePQSession removes the post-quantum session with a device, so that
// messages to it use the classic one.
func (cli *Client) deletePQSession(ctx context.Context, device types.JID) error {
	cli.pqSessionLock.Lock()
	defer cli.pqSessionLock.Unlock()
	return cli.Store.PQ.DeletePQSession(ctx, device.SignalAddress().String())
}

// deleteAllPQSessions removes the post-quantum sessions with all devices of a
// user.
func (cli *Client) deleteAllPQSessions(ctx context.Context, user types.JID) error {
	if user.Server == types.DefaultUserServer {
		lid, err := cli.Store.LIDs.GetLIDForPN(ctx, user)
		if err != nil {
			return fmt.Errorf("failed to get LID for %s: %w", user, err)
		}
		user = lid
	}
	if cli.Store.PQ == nil || user.Server != types.HiddenUserServer {
		return nil
	}
	cli.pqSessionLock.Lock()
	defer cli.pqSessionLock.Unlock()
	return cli.Store.PQ.DeleteAllPQSessions(ctx, user.SignalAddressUser())
}

// decryptPQMessage decrypts an <enc session_type="pq">. The flags don't matter
// here: whoever has a Kyber prekey of ours may use it.
func (cli *Client) decryptPQMessage(
	ctx context.Context, content []byte, from types.JID, isPreKey, stateless bool, serverTS time.Time,
) ([]byte, [32]byte, error) {
	if cli.Store.PQ == nil || !canHavePQSession(from) {
		return nil, [32]byte{}, fmt.Errorf("unexpected post-quantum message from %s", from)
	}
	address := from.SignalAddress()
	var preKeyMsg *pqsignal.PreKeyMessage
	hashType := "pq-normal"
	if isPreKey {
		var err error
		if preKeyMsg, err = pqsignal.ParsePreKeyMessage(content); err != nil {
			return nil, [32]byte{}, fmt.Errorf("failed to parse prekey message: %w", err)
		}
		hashType = "pq-prekey"
	}
	// Taken before the transaction that bufferedDecrypt starts: sending has
	// this lock when it writes to the database.
	cli.pqSessionLock.Lock()
	defer cli.pqSessionLock.Unlock()
	return cli.bufferedDecrypt(ctx, content, serverTS, func(ctx context.Context) (plaintext []byte, err error) {
		sess, err := cli.loadPQSession(ctx, address.String())
		if err != nil {
			return nil, err
		}
		var usedKeys *pqsignal.ReceiverKeys
		if isPreKey {
			cleared, err := cli.trustPQIdentity(ctx, from, preKeyMsg.IdentityKey)
			if err != nil {
				return nil, err
			} else if cleared {
				sess = &pqsignal.Session{}
			}
			plaintext, usedKeys, err = sess.DecryptPreKey(ctx, cli.pqLocal(), preKeyMsg, func(ctx context.Context) (*pqsignal.ReceiverKeys, error) {
				return cli.loadPQReceiverKeys(ctx, preKeyMsg)
			})
			if err != nil {
				return nil, err
			}
		} else {
			plaintext, err = sess.Decrypt(ctx, content)
			if err != nil {
				return nil, err
			}
			if trusted, err := cli.Store.IsTrustedIdentity(ctx, address, sess.RemoteIdentity()); err != nil {
				return nil, err
			} else if !trusted {
				return nil, signalerror.ErrUntrustedIdentity
			}
		}
		if err = cli.Store.SaveIdentity(ctx, address, sess.RemoteIdentity()); err != nil {
			return nil, err
		}
		if stateless {
			cli.Log.Debugf("Not storing session from stateless prekey message from %s", from)
		} else if err = cli.Store.PQ.PutPQSession(ctx, address.String(), sess.Serialize()); err != nil {
			return nil, fmt.Errorf("failed to store post-quantum session with %s: %w", address, err)
		}
		if usedKeys != nil {
			if preKeyMsg.PreKeyID != nil {
				if err = cli.Store.RemovePreKey(ctx, *preKeyMsg.PreKeyID); err != nil {
					return nil, err
				}
			}
			if !usedKeys.Kyber.LastResort {
				if err = cli.Store.PQ.DeleteKyberPreKeys(ctx, []uint32{usedKeys.Kyber.ID}); err != nil {
					return nil, fmt.Errorf("failed to delete used kyber prekey: %w", err)
				}
			}
		}
		return plaintext, nil
	}, hashType, from.String())
}

func (cli *Client) loadPQReceiverKeys(ctx context.Context, msg *pqsignal.PreKeyMessage) (*pqsignal.ReceiverKeys, error) {
	var out pqsignal.ReceiverKeys
	signedPreKey, err := cli.Store.LoadSignedPreKey(ctx, msg.SignedPreKeyID)
	if err != nil {
		return nil, err
	} else if signedPreKey != nil {
		out.SignedPreKey = signedPreKey.KeyPair()
	}
	if msg.PreKeyID != nil {
		oneTimePreKey, err := cli.Store.LoadPreKey(ctx, *msg.PreKeyID)
		if err != nil {
			return nil, err
		} else if oneTimePreKey != nil {
			out.OneTimePreKey = oneTimePreKey.KeyPair()
		}
	}
	out.Kyber, err = cli.Store.PQ.GetKyberPreKey(ctx, *msg.KyberPreKeyID)
	if err != nil {
		return nil, fmt.Errorf("failed to load kyber prekey %d: %w", *msg.KyberPreKeyID, err)
	}
	return &out, nil
}

// ---- Sending ----

// pqFanout decides which devices of an outgoing 1:1 message get it in a
// post-quantum session: those that already have one, and those without any
// session whose prekey bundle has a Kyber key (WAWebManageE2ESessionsJob). A
// classic session that already exists is kept.
type pqFanout struct {
	sessions map[string]bool
	kyber    map[types.JID]*pqsignal.PublicPreKey
}

// newPQFanout returns nil when post-quantum sessions aren't to be used.
func (cli *Client) newPQFanout(ctx context.Context, encryptionIdentities map[types.JID]types.JID) *pqFanout {
	if !cli.pqGates().messages {
		return nil
	}
	addresses := make([]string, 0, len(encryptionIdentities))
	for _, device := range encryptionIdentities {
		if canHavePQSession(device) {
			addresses = append(addresses, device.SignalAddress().String())
		}
	}
	sessions, err := cli.Store.PQ.GetExistingPQSessions(ctx, addresses)
	if err != nil {
		cli.Log.Warnf("Failed to check for post-quantum sessions, using classic ones: %v", err)
		return nil
	}
	return &pqFanout{sessions: sessions, kyber: make(map[types.JID]*pqsignal.PublicPreKey)}
}

func (pq *pqFanout) hasSession(device types.JID) bool {
	return pq != nil && canHavePQSession(device) && pq.sessions[device.SignalAddress().String()]
}

// fetchPQFanoutBundles is fetchPreKeysNoError for a post-quantum fanout. It also
// collects the Kyber keys, which are only there when asked for by LID.
func (cli *Client) fetchPQFanoutBundles(
	ctx context.Context, pq *pqFanout, devices []types.JID, encryptionIdentities map[types.JID]types.JID,
) map[types.JID]*prekey.Bundle {
	if len(devices) == 0 {
		return nil
	}
	wanted := make([]types.JID, len(devices))
	for i, device := range devices {
		wanted[i] = device
		if identity := encryptionIdentities[device]; canHavePQSession(identity) {
			wanted[i] = identity
		}
	}
	responses, err := cli.fetchPreKeysWithPQ(ctx, wanted, true)
	if err != nil {
		cli.Log.Warnf("Failed to fetch post-quantum prekeys, trying classic ones: %v", err)
		return cli.fetchPreKeysNoError(ctx, devices)
	}
	bundles := make(map[types.JID]*prekey.Bundle, len(devices))
	for i, device := range devices {
		resp := responses[wanted[i]]
		if resp.err != nil {
			cli.Log.Warnf("Failed to fetch prekey for %s: %v", device, resp.err)
			continue
		}
		bundles[device] = resp.bundle
		if resp.bundle != nil && resp.kyber != nil && canHavePQSession(wanted[i]) {
			pq.kyber[device] = resp.kyber
		}
	}
	return bundles
}

// encryptForFanoutDevice encrypts for one device, in its post-quantum session
// if it has one or is to get one. When that fails it falls back to a classic
// session.
func (cli *Client) encryptForFanoutDevice(
	ctx context.Context,
	plaintext []byte,
	pq *pqFanout,
	device, encryptionIdentity types.JID,
	bundle *prekey.Bundle,
	encAttrs waBinary.Attrs,
	existingSessions map[string]bool,
) (*waBinary.Node, bool, error) {
	if pq != nil && (pq.hasSession(encryptionIdentity) || pq.kyber[device] != nil) {
		node, isPreKey, err := cli.encryptPQMessageForDevice(
			ctx, plaintext, encryptionIdentity, bundle, pq.kyber[device], false, encAttrs,
		)
		if err == nil {
			return &waBinary.Node{
				Tag:     "to",
				Attrs:   waBinary.Attrs{"jid": device},
				Content: []waBinary.Node{*node},
			}, isPreKey, nil
		} else if ctx.Err() != nil {
			return nil, false, err
		}
		cli.Log.Warnf("Failed to use post-quantum session with %s, using a classic one: %v", device, err)
		if pq.hasSession(encryptionIdentity) {
			if err = cli.deletePQSession(ctx, encryptionIdentity); err != nil {
				cli.Log.Warnf("Failed to delete post-quantum session with %s: %v", device, err)
			}
		}
		if bundle == nil && !existingSessions[encryptionIdentity.SignalAddress().String()] {
			bundle = cli.fetchPreKeysNoError(ctx, []types.JID{device})[device]
		}
	}
	return cli.encryptMessageForDeviceAndWrap(ctx, plaintext, device, encryptionIdentity, bundle, encAttrs, existingSessions)
}

// ---- Retries ----

// pqRetryDevice returns the address that the sender of a retry receipt can
// have a post-quantum session under, or false if those aren't to be used for
// it. Like in WhatsApp Web, that's only for others' devices in 1:1 chats.
func (cli *Client) pqRetryDevice(ctx context.Context, receipt *events.Receipt) (types.JID, bool) {
	if receipt.IsGroup || receipt.IsFromMe || !isPQChat(receipt.Chat) || !isPQChat(receipt.Sender) || !cli.pqGates().messages {
		return types.EmptyJID, false
	}
	device := receipt.Sender
	if device.Server == types.DefaultUserServer {
		lid, err := cli.Store.LIDs.GetLIDForPN(ctx, device)
		if err != nil {
			cli.Log.Warnf("Failed to get LID for %s: %v", device, err)
			return types.EmptyJID, false
		}
		device = lid
	}
	return device, canHavePQSession(device)
}

func (cli *Client) hasPQSession(ctx context.Context, device types.JID) bool {
	address := device.SignalAddress().String()
	sessions, err := cli.Store.PQ.GetExistingPQSessions(ctx, []string{address})
	if err != nil {
		cli.Log.Warnf("Failed to check for post-quantum session with %s: %v", device, err)
	}
	return sessions[address]
}

// encryptPQRetry encrypts a message that a device asked for again. A bundle
// replaces the post-quantum session if it has a Kyber key, and ends it if not.
// It returns nil when the message is to be sent in the classic session.
func (cli *Client) encryptPQRetry(
	ctx context.Context,
	plaintext []byte,
	device types.JID,
	bundle *prekey.Bundle,
	kyber *pqsignal.PublicPreKey,
	encAttrs waBinary.Attrs,
) (*waBinary.Node, bool) {
	if bundle == nil && !cli.hasPQSession(ctx, device) {
		return nil, false
	}
	if bundle == nil || kyber != nil {
		node, isPreKey, err := cli.encryptPQMessageForDevice(ctx, plaintext, device, bundle, kyber, true, encAttrs)
		if err == nil {
			return node, isPreKey
		}
		cli.Log.Warnf("Failed to resend to %s in post-quantum session, using the classic one: %v", device, err)
	}
	if err := cli.deletePQSession(ctx, device); err != nil {
		cli.Log.Warnf("Failed to delete post-quantum session with %s: %v", device, err)
	}
	return nil, false
}
