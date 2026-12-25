package whatsmeow

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/crypto/hkdf"
	"google.golang.org/protobuf/proto"

	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/pqsignal"
	"go.mau.fi/whatsmeow/proto/waAdv"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/socket"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"go.mau.fi/whatsmeow/util/gcmutil"
	"go.mau.fi/whatsmeow/util/keys"
	waLog "go.mau.fi/whatsmeow/util/log"
)

// memSignalStore keeps the encryption state of one device in memory.
type memSignalStore struct {
	store.NoopStore
	memConnState
	mu         sync.Mutex
	sessions   map[string][]byte
	pqSessions map[string][]byte
	identities map[string][32]byte
	preKeys    map[uint32]*keys.PreKey
	lastPreKey uint32
	kyber      map[uint32]*pqsignal.PreKey
	uploaded   map[uint32]int
	uploads    int
}

func (m *memSignalStore) GetConnState(ctx context.Context, key string) ([]byte, error) {
	return m.memConnState.GetConnState(ctx, key)
}

func (m *memSignalStore) PutConnState(ctx context.Context, key string, value []byte) error {
	return m.memConnState.PutConnState(ctx, key, value)
}

func (m *memSignalStore) lock() func() {
	m.mu.Lock()
	return m.mu.Unlock
}

func (m *memSignalStore) GetSession(_ context.Context, address string) ([]byte, error) {
	defer m.lock()()
	return m.sessions[address], nil
}

func (m *memSignalStore) HasSession(_ context.Context, address string) (bool, error) {
	defer m.lock()()
	return m.sessions[address] != nil, nil
}

func (m *memSignalStore) GetManySessions(_ context.Context, addresses []string) (map[string][]byte, error) {
	defer m.lock()()
	out := make(map[string][]byte)
	for _, address := range addresses {
		out[address] = m.sessions[address]
	}
	return out, nil
}

func (m *memSignalStore) PutSession(_ context.Context, address string, session []byte) error {
	defer m.lock()()
	m.sessions[address] = session
	return nil
}

func (m *memSignalStore) PutManySessions(_ context.Context, sessions map[string][]byte) error {
	defer m.lock()()
	maps.Copy(m.sessions, sessions)
	return nil
}

func (m *memSignalStore) DeleteSession(_ context.Context, address string) error {
	defer m.lock()()
	delete(m.sessions, address)
	delete(m.pqSessions, address)
	return nil
}

func (m *memSignalStore) GetPQSession(_ context.Context, address string) ([]byte, error) {
	defer m.lock()()
	return m.pqSessions[address], nil
}

func (m *memSignalStore) GetExistingPQSessions(_ context.Context, addresses []string) (map[string]bool, error) {
	defer m.lock()()
	out := make(map[string]bool)
	for _, address := range addresses {
		if m.pqSessions[address] != nil {
			out[address] = true
		}
	}
	return out, nil
}

func (m *memSignalStore) PutPQSession(_ context.Context, address string, session []byte) error {
	defer m.lock()()
	m.pqSessions[address] = session
	return nil
}

func (m *memSignalStore) DeletePQSession(_ context.Context, address string) error {
	defer m.lock()()
	delete(m.pqSessions, address)
	return nil
}

func (m *memSignalStore) DeleteAllPQSessions(_ context.Context, user string) error {
	defer m.lock()()
	maps.DeleteFunc(m.pqSessions, func(address string, _ []byte) bool { return strings.HasPrefix(address, user+":") })
	return nil
}

func (m *memSignalStore) PutIdentity(_ context.Context, address string, key [32]byte) error {
	defer m.lock()()
	m.identities[address] = key
	return nil
}

func (m *memSignalStore) DeleteIdentity(_ context.Context, address string) error {
	defer m.lock()()
	delete(m.identities, address)
	return nil
}

func (m *memSignalStore) IsTrustedIdentity(_ context.Context, address string, key [32]byte) (bool, error) {
	defer m.lock()()
	known, ok := m.identities[address]
	return !ok || known == key, nil
}

func (m *memSignalStore) GetOrGenPreKeys(ctx context.Context, count uint32) (out []*keys.PreKey, err error) {
	for range count {
		key, _ := m.GenOnePreKey(ctx)
		out = append(out, key)
	}
	return
}

func (m *memSignalStore) GenOnePreKey(context.Context) (*keys.PreKey, error) {
	defer m.lock()()
	m.lastPreKey++
	key := keys.NewPreKey(m.lastPreKey)
	m.preKeys[key.KeyID] = key
	return key, nil
}

func (m *memSignalStore) GetPreKey(_ context.Context, id uint32) (*keys.PreKey, error) {
	defer m.lock()()
	return m.preKeys[id], nil
}

func (m *memSignalStore) RemovePreKey(_ context.Context, id uint32) error {
	defer m.lock()()
	delete(m.preKeys, id)
	return nil
}

func (m *memSignalStore) PutKyberPreKeys(_ context.Context, keys []*pqsignal.PreKey) error {
	defer m.lock()()
	for _, key := range keys {
		m.kyber[key.ID] = key
	}
	return nil
}

func (m *memSignalStore) GetKyberPreKey(_ context.Context, id uint32) (*pqsignal.PreKey, error) {
	defer m.lock()()
	return m.kyber[id], nil
}

func (m *memSignalStore) GetLatestKyberLastResort(context.Context) (latest *pqsignal.PreKey, _ error) {
	defer m.lock()()
	for id, key := range m.kyber {
		if key.LastResort && m.uploaded[id] > 0 && (latest == nil || m.uploaded[id] > m.uploaded[latest.ID]) {
			latest = key
		}
	}
	return
}

func (m *memSignalStore) MarkKyberPreKeysUploaded(_ context.Context, ids []uint32) error {
	defer m.lock()()
	m.uploads++
	for _, id := range ids {
		m.uploaded[id] = m.uploads
	}
	return nil
}

func (m *memSignalStore) DeleteKyberPreKeys(_ context.Context, ids []uint32) error {
	defer m.lock()()
	for _, id := range ids {
		delete(m.kyber, id)
	}
	return nil
}

func (m *memSignalStore) DoDecryptionTxn(ctx context.Context, fn func(context.Context) error) error {
	return fn(ctx)
}

// memLIDs maps between the test users' phone numbers and LIDs.
type memLIDs struct{ store.NoopStore }

func (memLIDs) GetLIDForPN(_ context.Context, pn types.JID) (types.JID, error) {
	return types.JID{User: "9" + pn.User, Device: pn.Device, Server: types.HiddenUserServer}, nil
}

func (memLIDs) GetPNForLID(_ context.Context, lid types.JID) (types.JID, error) {
	return types.JID{User: lid.User[1:], Device: lid.Device, Server: types.DefaultUserServer}, nil
}

func (m memLIDs) GetManyLIDsForPNs(ctx context.Context, pns []types.JID) (map[types.JID]types.JID, error) {
	out := make(map[types.JID]types.JID)
	for _, pn := range pns {
		out[pn], _ = m.GetLIDForPN(ctx, pn)
	}
	return out, nil
}

// pqServer is a stand-in for the parts of the WhatsApp server that handle
// prekeys. It reads what the clients really write to their sockets.
type pqServer struct {
	t *testing.T
	sync.Mutex
	clients map[types.JID]*pqClient
	// refuse makes the server answer Kyber uploads with this error code.
	refuse  int
	iqs     []waBinary.Node
	stanzas []waBinary.Node
}

type pqClient struct {
	*Client
	server *pqServer
	store  *memSignalStore
	jid    types.JID

	registration, identity, signedPreKey waBinary.Node
	preKeys, kyber                       []waBinary.Node
	lastResort                           *waBinary.Node
}

func attr(node waBinary.Node, key string) string {
	ag := node.AttrGetter()
	return ag.OptionalString(key)
}

func hasChild(node waBinary.Node, tags ...string) bool {
	_, ok := node.GetOptionalChildByTag(tags...)
	return ok
}

func childrenOf(node waBinary.Node, tag string) []waBinary.Node {
	child := node.GetChildByTag(tag)
	return child.GetChildren()
}

func (srv *pqServer) handle(from *pqClient, node *waBinary.Node) {
	srv.Lock()
	defer srv.Unlock()
	if node.Tag != "iq" {
		srv.stanzas = append(srv.stanzas, *node)
		return
	}
	srv.iqs = append(srv.iqs, *node)
	resp := &waBinary.Node{Tag: "iq", Attrs: waBinary.Attrs{"id": attr(*node, "id"), "type": "result"}}
	switch {
	case hasChild(*node, "list"):
		from.registration, from.identity = node.GetChildByTag("registration"), node.GetChildByTag("identity")
		from.signedPreKey = node.GetChildByTag("skey")
		from.preKeys = append(from.preKeys, childrenOf(*node, "list")...)
		from.kyber, from.lastResort = nil, nil
	case hasChild(*node, "pq_list"):
		if srv.refuse != 0 {
			resp.Attrs["type"] = "error"
			resp.Content = []waBinary.Node{{Tag: "error", Attrs: waBinary.Attrs{"code": fmt.Sprint(srv.refuse), "text": "no"}}}
			break
		}
		children := node.GetChildren()
		if children[0].Tag == "pq_last_resort_key" {
			from.lastResort, from.kyber = &children[0], nil
		} else if children[0].Tag != "op" || attr(children[0], "mode") != "add" || from.lastResort == nil {
			srv.t.Errorf("unexpected kyber upload: %s", children[0].Tag)
		}
		from.kyber = append(from.kyber, children[1].GetChildren()...)
	case hasChild(*node, "key"):
		pq := attr(node.GetChildByTag("key"), "pqsupport") == "true"
		var users []waBinary.Node
		for _, user := range childrenOf(*node, "key") {
			jid := user.AttrGetter().JID("jid")
			lid := jid
			if jid.Server == types.DefaultUserServer {
				lid, _ = memLIDs{}.GetLIDForPN(context.Background(), jid)
			}
			target := srv.clients[lid]
			if target == nil || target.identity.Tag == "" {
				users = append(users, waBinary.Node{Tag: "user", Attrs: waBinary.Attrs{"jid": jid}, Content: []waBinary.Node{{Tag: "error"}}})
				continue
			}
			content := []waBinary.Node{target.registration, {Tag: "type", Content: []byte{5}}, target.identity, target.signedPreKey}
			if len(target.preKeys) > 0 {
				content = append(content, target.preKeys[0])
				target.preKeys = target.preKeys[1:]
			}
			if pq && target.lastResort != nil {
				key := *target.lastResort
				if len(target.kyber) > 0 {
					key = target.kyber[0]
					target.kyber = target.kyber[1:]
				}
				key.Tag = "pqkey"
				content = append(content, key)
			}
			users = append(users, waBinary.Node{Tag: "user", Attrs: waBinary.Attrs{"jid": jid}, Content: content})
		}
		resp.Content = []waBinary.Node{{Tag: "list", Content: users}}
	default:
		srv.t.Errorf("unexpected iq: %s", node)
	}
	go from.receiveResponse(context.Background(), resp)
}

// connect gives a client a socket whose other end is this server. The noise
// handshake is skipped by starting both ends from the same fixed state.
func (srv *pqServer) connect(client *pqClient) {
	srv.t.Helper()
	pattern := strings.Repeat("x", 32)
	writeKey := make([]byte, 32)
	_, err := io.ReadFull(hkdf.New(sha256.New, nil, []byte(pattern), nil), writeKey)
	must(srv.t, err)
	aead, err := gcmutil.Prepare(writeKey)
	must(srv.t, err)
	web := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		conn.SetReadLimit(1 << 24)
		defer conn.CloseNow()
		var pending []byte
		for count := uint32(0); ; {
			_, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			pending = append(pending, data...)
			if count == 0 {
				pending = bytes.TrimPrefix(pending, socket.WAConnHeader)
			}
			for len(pending) >= 3 {
				length := int(pending[0])<<16 | int(pending[1])<<8 | int(pending[2])
				if len(pending) < 3+length {
					break
				}
				iv := binary.BigEndian.AppendUint32(make([]byte, 8), count)
				plaintext, err := aead.Open(nil, iv, pending[3:3+length], nil)
				if err != nil {
					srv.t.Errorf("unreadable frame: %v", err)
					return
				}
				count++
				pending = pending[3+length:]
				node, err := waBinary.Unmarshal(plaintext[1:])
				if err != nil {
					srv.t.Errorf("unreadable stanza: %v", err)
					return
				}
				srv.handle(client, node)
			}
		}
	}))
	srv.t.Cleanup(web.Close)
	fs := socket.NewFrameSocket(waLog.Noop, (&fakeNoiseServer{server: web}).httpClient())
	must(srv.t, fs.Connect(srv.t.Context()))
	nh := socket.NewNoiseHandshake()
	nh.Start(pattern, nil)
	client.socket, err = nh.Finish(fs, func(context.Context, []byte) {}, func(context.Context, *socket.NoiseSocket, bool) {})
	must(srv.t, err)
}

func (srv *pqServer) newClient(phone string, pq bool) *pqClient {
	srv.t.Helper()
	signal := &memSignalStore{
		sessions: make(map[string][]byte), pqSessions: make(map[string][]byte), identities: make(map[string][32]byte),
		preKeys: make(map[uint32]*keys.PreKey), kyber: make(map[uint32]*pqsignal.PreKey), uploaded: make(map[uint32]int),
	}
	device := newTestDevice(signal)
	device.SetAllStores(signal)
	pn := types.NewJID(phone, types.DefaultUserServer)
	device.ID = &pn
	device.LID, _ = memLIDs{}.GetLIDForPN(context.Background(), pn)
	device.LIDs = &memLIDs{}
	device.Account = &waAdv.ADVSignedDeviceIdentity{Details: []byte{1}}
	client := &pqClient{Client: NewClient(device, nil), server: srv, store: signal, jid: device.LID}
	client.AutoTrustIdentity = true
	client.setPQ(pq)
	srv.Lock()
	srv.clients[client.jid] = client
	srv.Unlock()
	srv.connect(client)
	return client
}

func (c *pqClient) setPQ(on bool) {
	c.abPropsLock.Lock()
	defer c.abPropsLock.Unlock()
	c.abPropsCache = ABProps{}
	if on {
		c.abPropsCache = ABProps{
			ABPropPQKeysUpload: "1", ABPropPQ1on1MessageEnabled: "True", ABPropPQMaxKeysOnServer: "12", ABPropPQBatchUploadSize: "5",
		}
	}
}

func (c *pqClient) upload() {
	c.server.t.Helper()
	c.uploadPreKeys(c.server.t.Context(), false)
	c.lastPreKeyUpload = time.Time{}
	must(c.server.t, c.uploadPQPreKeys(c.server.t.Context()))
}

func (c *pqClient) address() string {
	return c.jid.SignalAddress().String()
}

func newPQPair(t *testing.T, alicePQ, bobPQ bool) (srv *pqServer, alice, bob *pqClient) {
	srv = &pqServer{t: t, clients: make(map[types.JID]*pqClient)}
	alice, bob = srv.newClient("1001", alicePQ), srv.newClient("1002", bobPQ)
	alice.upload()
	bob.upload()
	return
}

// send encrypts a 1:1 message the way sending does and returns its <enc>.
func (c *pqClient) send(to *pqClient, text string) waBinary.Node {
	c.server.t.Helper()
	pn := *to.Store.ID
	nodes, includeIdentity, _, err := c.encryptMessageForSomeDevices(
		c.server.t.Context(), []types.JID{pn}, "ID", []byte(text), nil, waBinary.Attrs{"mediatype": "image"}, nil, isPQChat(pn.ToNonAD()),
	)
	must(c.server.t, err)
	if len(nodes) != 1 || nodes[0].AttrGetter().JID("jid") != pn {
		c.server.t.Fatalf("unexpected participants: %v", nodes)
	}
	enc := nodes[0].GetChildByTag("enc")
	if includeIdentity != (attr(enc, "type") == "pkmsg") || attr(enc, "mediatype") != "image" {
		c.server.t.Errorf("identity included: %t, attributes: %v", includeIdentity, enc.Attrs)
	}
	return enc
}

func (c *pqClient) open(from *pqClient, enc waBinary.Node) (string, error) {
	plaintext, _, err := c.decryptDM(c.server.t.Context(), &enc, from.jid, attr(enc, "type") == "pkmsg", time.Now())
	return string(plaintext), err
}

func (c *pqClient) expect(from *pqClient, enc waBinary.Node, want string, wantPQ bool, wantType string) {
	c.server.t.Helper()
	if isPQ := attr(enc, "session_type") == "pq"; isPQ != wantPQ || attr(enc, "type") != wantType {
		c.server.t.Errorf("%q was sent with %v, want post-quantum %t, type %s", want, enc.Attrs, wantPQ, wantType)
	}
	if got, err := c.open(from, enc); err != nil || got != want {
		c.server.t.Fatalf("got %q, %v, want %q", got, err, want)
	}
}

func (srv *pqServer) countIQs(match func(waBinary.Node) bool) (count int) {
	srv.Lock()
	defer srv.Unlock()
	for _, iq := range srv.iqs {
		if match(iq) {
			count++
		}
	}
	return
}

func TestPQMessages(t *testing.T) {
	_, alice, bob := newPQPair(t, true, true)
	if len(bob.kyber) != 12 || bob.lastResort == nil || len(bob.store.kyber) != 13 {
		t.Fatalf("server has %d kyber keys, last resort %v, stored %d", len(bob.kyber), bob.lastResort, len(bob.store.kyber))
	}
	preKeys := len(bob.store.preKeys)
	bob.expect(alice, alice.send(bob, "one"), "one", true, "pkmsg")
	bob.expect(alice, alice.send(bob, "two"), "two", true, "pkmsg")
	if len(bob.store.kyber) != 12 || len(bob.store.preKeys) != preKeys-1 {
		t.Errorf("used one-time keys weren't deleted: %d kyber, %d classic", len(bob.store.kyber), len(bob.store.preKeys))
	}
	alice.expect(bob, bob.send(alice, "three"), "three", true, "msg")
	bob.expect(alice, alice.send(bob, "four"), "four", true, "msg")
	if len(alice.store.sessions)+len(bob.store.sessions) != 0 {
		t.Error("classic sessions were set up too")
	}

	// With the flag off again, sending goes back to classic sessions, and
	// what others still send in the post-quantum one can be read.
	alice.setPQ(false)
	bob.expect(alice, alice.send(bob, "five"), "five", false, "pkmsg")
	alice.expect(bob, bob.send(alice, "six"), "six", true, "msg")
}

func TestPQLastResortKeyIsReused(t *testing.T) {
	srv, alice, bob := newPQPair(t, true, true)
	srv.Lock()
	bob.kyber = nil
	srv.Unlock()
	carol := srv.newClient("1003", true)
	stored := len(bob.store.kyber)
	bob.expect(alice, alice.send(bob, "a"), "a", true, "pkmsg")
	bob.expect(carol, carol.send(bob, "b"), "b", true, "pkmsg")
	if len(bob.store.kyber) != stored {
		t.Error("the last-resort key was deleted")
	}
}

func TestPQOffChangesNothing(t *testing.T) {
	srv, alice, bob := newPQPair(t, false, false)
	bob.expect(alice, alice.send(bob, "one"), "one", false, "pkmsg")
	alice.expect(bob, bob.send(alice, "two"), "two", false, "msg")
	if n := srv.countIQs(func(iq waBinary.Node) bool {
		return hasChild(iq, "pq_list") || attr(iq.GetChildByTag("key"), "pqsupport") != ""
	}); n != 0 || len(bob.store.kyber) != 0 {
		t.Errorf("%d post-quantum requests, %d keys with the flags off", n, len(bob.store.kyber))
	}
	bob.handleEncryptNotification(t.Context(), &waBinary.Node{
		Attrs: waBinary.Attrs{"from": types.ServerJID}, Content: []waBinary.Node{{Tag: "pq_count", Attrs: waBinary.Attrs{"value": "1"}}},
	})
	if len(bob.store.kyber) != 0 {
		t.Error("kyber keys were made with the flags off")
	}
	alice.setPQ(true)
	alice.DisablePQ = true
	if alice.pqGates() != (pqGates{}) {
		t.Error("DisablePQ doesn't override the flags")
	}
}

func TestPQFallsBackToClassic(t *testing.T) {
	srv, alice, bob := newPQPair(t, true, false)
	bob.expect(alice, alice.send(bob, "no kyber keys"), "no kyber keys", false, "pkmsg")
	// Kyber keys that turn up later don't replace a working session.
	bob.setPQ(true)
	bob.upload()
	alice.expect(bob, bob.send(alice, "answer"), "answer", false, "msg")
	bob.expect(alice, alice.send(bob, "still classic"), "still classic", false, "msg")

	carol := srv.newClient("1003", true)
	carol.upload()
	srv.Lock()
	children := carol.kyber[0].GetChildren()
	children[2].Content = bytes.Repeat([]byte{1}, 64)
	children = carol.kyber[1].GetChildren()
	children[1].Content = []byte{1, 2, 3}
	srv.Unlock()
	carol.expect(alice, alice.send(carol, "bad signature"), "bad signature", false, "pkmsg")
	carol.expect(bob, bob.send(carol, "malformed"), "malformed", false, "pkmsg")

	// A stored session that can't be used is dropped.
	dave := srv.newClient("1004", true)
	dave.upload()
	alice.store.pqSessions[dave.address()] = []byte{0xFF}
	dave.expect(alice, alice.send(dave, "broken"), "broken", false, "pkmsg")
	if alice.store.pqSessions[dave.address()] != nil {
		t.Error("the broken session was kept")
	}
}

func TestPQKeyUpload(t *testing.T) {
	srv, _, bob := newPQPair(t, true, true)
	isUpload := func(iq waBinary.Node) bool { return hasChild(iq, "pq_list") }
	before := srv.countIQs(isUpload)
	must(t, bob.uploadPQPreKeys(t.Context()))
	if srv.countIQs(isUpload) != before {
		t.Error("the keys were uploaded again")
	}
	seen := make(map[uint32]bool)
	for id := range bob.store.kyber {
		seen[id] = true
	}
	bob.handleEncryptNotification(t.Context(), &waBinary.Node{
		Attrs: waBinary.Attrs{"from": types.ServerJID}, Content: []waBinary.Node{{Tag: "pq_count", Attrs: waBinary.Attrs{"value": "1"}}},
	})
	if len(bob.kyber) != 17 || len(bob.store.kyber) != 18 {
		t.Errorf("after replenishing the server has %d keys and we have %d", len(bob.kyber), len(bob.store.kyber))
	}
	for id := range bob.store.kyber {
		if delete(seen, id); id == 0 || id > 18 {
			t.Errorf("unexpected key ID %d", id)
		}
	}
	if len(seen) != 0 {
		t.Error("earlier keys were deleted")
	}

	// A classic upload replaces the bundle, so the Kyber keys go up again.
	bob.upload()
	if len(bob.kyber) != 12 || bob.lastResort == nil {
		t.Errorf("after a classic upload the server has %d keys", len(bob.kyber))
	}

	carol := srv.newClient("1003", true)
	for _, test := range []struct{ code, kept int }{{400, 0}, {500, 6}} {
		srv.Lock()
		srv.refuse = test.code
		srv.Unlock()
		var iqErr *IQError
		if err := carol.uploadPQPreKeys(t.Context()); !errors.As(err, &iqErr) || iqErr.Code != test.code {
			t.Errorf("error %d came back as %v", test.code, err)
		}
		if len(carol.store.kyber) != test.kept {
			t.Errorf("%d keys are kept after error %d, want %d", len(carol.store.kyber), test.code, test.kept)
		}
		if migrated, _ := carol.isPQMigrated(t.Context()); migrated {
			t.Error("a failed upload counts as done")
		}
	}
	if kyberPreKeyIDAt(pqsignal.KyberPreKeyIDLimit-1, 2) != 1 {
		t.Error("IDs don't wrap at the limit")
	}
}

func TestPQGates(t *testing.T) {
	for _, test := range []struct {
		props ABProps
		want  pqGates
	}{
		{nil, pqGates{false, false, 10, 200}},
		{ABProps{ABPropPQ1on1MessageEnabled: "1"}, pqGates{false, false, 10, 200}},
		{ABProps{ABPropPQKeysUpload: "1"}, pqGates{true, false, 10, 200}},
		{ABProps{ABPropPQKeysUpload: "1", ABPropPQ1on1MessageEnabled: "1", ABPropPQMaxKeysOnServer: "3"}, pqGates{true, true, 3, 3}},
		{ABProps{ABPropPQBatchUploadSize: "99999", ABPropPQMaxKeysOnServer: "-1"}, pqGates{false, false, maxPQBatchSize, 200}},
	} {
		if got := newPQGates(test.props); got != test.want {
			t.Errorf("%v: got %+v, want %+v", test.props, got, test.want)
		}
	}
	for jid, want := range map[string]bool{
		"123:4@lid": true, "123@lid": true, "123:99@lid": false, "123@s.whatsapp.net": false, "123@hosted.lid": false, "123@bot": false,
	} {
		parsed, err := types.ParseJID(jid)
		must(t, err)
		if canHavePQSession(parsed) != want {
			t.Errorf("canHavePQSession(%s) isn't %t", jid, want)
		}
	}
	if isPQChat(types.StatusBroadcastJID) || isPQChat(types.NewJID("1", types.GroupServer)) || isPQChat(types.MetaAIJID) {
		t.Error("post-quantum sessions are used outside of 1:1 chats")
	}
}

// waitStanza returns the next stanza that a client sent.
func (srv *pqServer) waitStanza() waBinary.Node {
	srv.t.Helper()
	for range 500 {
		srv.Lock()
		if len(srv.stanzas) > 0 {
			node := srv.stanzas[0]
			srv.stanzas = srv.stanzas[1:]
			srv.Unlock()
			return node
		}
		srv.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	srv.t.Fatal("nothing was sent")
	return waBinary.Node{}
}

// retry has c ask for a message again and to send it again, and returns the
// new <enc>.
func (c *pqClient) retry(from *pqClient, count int) (receipt, enc waBinary.Node) {
	t := c.server.t
	t.Helper()
	sender := *from.Store.ID
	info := &types.MessageInfo{MessageSource: types.MessageSource{Chat: sender, Sender: sender}, ID: "RETRY"}
	c.messageRetriesLock.Lock()
	c.messageRetries["RETRY"] = count - 1
	c.messageRetriesLock.Unlock()
	c.sendRetryReceipt(t.Context(), &waBinary.Node{Tag: "message", Attrs: waBinary.Attrs{"id": "RETRY", "from": sender, "t": "1"}}, info, false)
	receipt = c.server.waitStanza()
	receipt.Attrs["from"] = *c.Store.ID
	err := from.handleRetryReceipt(t.Context(), &events.Receipt{
		MessageSource: types.MessageSource{Chat: *c.Store.ID, Sender: *c.Store.ID},
	}, &receipt)
	if err != nil {
		t.Fatalf("retry %d failed: %v", count, err)
	}
	resent := c.server.waitStanza()
	enc = resent.GetChildByTag("enc")
	if attr(enc, "type") == "pkmsg" && !hasChild(resent, "device-identity") {
		t.Error("prekey message was resent without the device identity")
	}
	return receipt, enc
}

func TestPQRetries(t *testing.T) {
	_, alice, bob := newPQPair(t, true, true)
	msg := &waE2E.Message{Conversation: proto.String("again")}
	plaintext, err := proto.Marshal(msg)
	must(t, err)
	want := string(plaintext)
	must(t, alice.addRecentMessage(t.Context(), *bob.Store.ID, "RETRY", msg, nil))
	hasKyber := func(receipt waBinary.Node) bool { return hasChild(receipt, "keys", "pqkey") }

	bob.expect(alice, alice.send(bob, "a"), "a", true, "pkmsg")
	alice.expect(bob, bob.send(alice, "b"), "b", true, "msg")

	// The first retry has no keys and uses the session there is.
	receipt, enc := bob.retry(alice, 1)
	if hasChild(receipt, "keys") {
		t.Error("the first retry receipt has keys")
	}
	bob.expect(alice, enc, want, true, "msg")

	// Bob lost the session: the second retry's keys set up a new one.
	must(t, bob.store.DeletePQSession(t.Context(), alice.address()))
	receipt, enc = bob.retry(alice, 2)
	if !hasKyber(receipt) {
		t.Error("the second retry receipt has no kyber key")
	}
	bob.expect(alice, enc, want, true, "pkmsg")
	alice.expect(bob, bob.send(alice, "c"), "c", true, "msg")

	// A device that no longer offers a Kyber key gets the classic session.
	bob.setPQ(false)
	receipt, enc = bob.retry(alice, 2)
	if hasKyber(receipt) {
		t.Error("retry receipt has a kyber key with the flags off")
	}
	bob.expect(alice, enc, want, false, "pkmsg")
	if alice.store.pqSessions[bob.address()] != nil {
		t.Error("the post-quantum session was kept")
	}

	// Without any session or keys, the bundle comes from the server.
	bob.setPQ(true)
	bob.upload()
	must(t, alice.store.DeleteSession(t.Context(), bob.address()))
	_, enc = bob.retry(alice, 1)
	bob.expect(alice, enc, want, true, "pkmsg")

	// With the flags off on the sending side, nothing post-quantum happens.
	alice.setPQ(false)
	_, enc = bob.retry(alice, 2)
	bob.expect(alice, enc, want, false, "pkmsg")
}

func TestPQIdentityChange(t *testing.T) {
	srv, alice, bob := newPQPair(t, true, true)
	bob.expect(alice, alice.send(bob, "a"), "a", true, "pkmsg")
	alice.expect(bob, bob.send(alice, "b"), "b", true, "msg")

	// Bob registers again: a message from the new device is accepted, and
	// replaces the session with the old one.
	newBob := srv.newClient("1002", true)
	newBob.upload()
	alice.expect(newBob, newBob.send(alice, "new"), "new", true, "pkmsg")
	newBob.expect(alice, alice.send(newBob, "answer"), "answer", true, "msg")
	if _, err := alice.open(bob, bob.send(alice, "from the old one")); err == nil {
		t.Error("a message from the old identity was accepted")
	}

	// A bundle with a new identity is accepted too, once the old session is
	// gone, unless identities aren't trusted automatically.
	alice.handleEncryptNotification(t.Context(), &waBinary.Node{
		Attrs:   waBinary.Attrs{"from": newBob.Store.ID.ToNonAD(), "t": "1"},
		Content: []waBinary.Node{{Tag: "identity"}},
	})
	if len(alice.store.pqSessions) != 0 {
		t.Error("identity change kept the post-quantum session")
	}
	newerBob := srv.newClient("1002", true)
	newerBob.upload()
	newerBob.expect(alice, alice.send(newerBob, "hello"), "hello", true, "pkmsg")

	newestBob := srv.newClient("1002", true)
	newestBob.upload()
	alice.AutoTrustIdentity = false
	if _, err := alice.open(newestBob, newestBob.send(alice, "x")); err == nil {
		t.Error("an untrusted identity was accepted")
	}
}

func TestPQStatelessAndUnexpected(t *testing.T) {
	_, alice, bob := newPQPair(t, true, true)
	enc := alice.send(bob, "a")
	enc.Attrs["state"] = "false"
	bob.expect(alice, enc, "a", true, "pkmsg")
	if len(bob.store.pqSessions) != 0 {
		t.Error("a session from a stateless message was stored")
	}
	delete(enc.Attrs, "state")
	if _, err := bob.open(alice, enc); err == nil {
		t.Error("a used kyber key was accepted again")
	}
	hosted := alice.jid
	hosted.Device = 99
	for _, from := range []types.JID{hosted, *alice.Store.ID} {
		if _, _, err := bob.decryptDM(t.Context(), &enc, from, true, time.Now()); err == nil {
			t.Errorf("a post-quantum message from %s was accepted", from)
		}
	}
}

func TestPQPeerMessageWithoutClassicSession(t *testing.T) {
	_, alice, bob := newPQPair(t, true, true)
	alice.expect(bob, bob.send(alice, "a"), "a", true, "pkmsg")
	node, err := alice.preparePeerMessageNode(t.Context(), *bob.Store.ID, "PEER", &waE2E.Message{Conversation: proto.String("p")}, &MessageDebugTimings{})
	must(t, err)
	if enc := node.GetChildByTag("enc"); attr(enc, "session_type") != "" || attr(enc, "type") != "pkmsg" {
		t.Errorf("peer message was sent with %v", enc.Attrs)
	}
}

func TestPQConcurrentUse(t *testing.T) {
	_, alice, bob := newPQPair(t, true, true)
	bob.expect(alice, alice.send(bob, "a"), "a", true, "pkmsg")
	alice.expect(bob, bob.send(alice, "b"), "b", true, "msg")
	const count = 30
	var wg sync.WaitGroup
	var got []string
	toBob := make(chan waBinary.Node, count)
	wg.Go(func() {
		for i := range count {
			toBob <- alice.send(bob, fmt.Sprint(i))
		}
		close(toBob)
	})
	wg.Go(func() {
		for enc := range toBob {
			text, err := bob.open(alice, enc)
			if err != nil {
				t.Error(err)
			}
			got = append(got, text)
		}
	})
	wg.Go(func() {
		for i := range count {
			if _, err := alice.open(bob, bob.send(alice, fmt.Sprint("back ", i))); err != nil {
				t.Error(err)
			}
		}
	})
	wg.Wait()
	if len(got) != count || !slices.Contains(got, "0") || got[count-1] != fmt.Sprint(count-1) {
		t.Errorf("got %v", got)
	}
}
