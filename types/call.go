// Copyright (c) 2021 Tulir Asokan
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package types

import "time"

type BasicCallMeta struct {
	From           JID
	Timestamp      time.Time
	CallCreator    JID
	CallCreatorAlt JID
	CallID         string
	GroupJID       JID
	// Offline is set when the server replayed this stanza from the offline
	// queue on reconnect, rather than delivering it live. An offline offer
	// can still be ringing on the caller's side: OfferExpired decides.
	Offline bool
	// Queued is how long the server held this stanza before delivering it
	// (the <call> e attribute, in seconds).
	Queued time.Duration
}

// How long after it was placed WhatsApp Web still rings a call. The 1:1 value is
// also the default (and only value seen) of the caller_timeout voip setting.
const (
	offerRingWindow      = 90 * time.Second
	groupOfferRingWindow = 45 * time.Second
)

// OfferExpired reports whether an offer waited in the server queue long enough
// that WhatsApp Web no longer rings it and logs a missed call instead: 90 s for
// a 1:1 call, 45 s for a group call, whether it was delivered live or from the
// offline queue. An e shaped like a Unix timestamp is never read as an age, so a
// misread can't drop a live call. An offline offer without a queued time is
// judged by its own timestamp.
func (meta BasicCallMeta) OfferExpired(group bool) bool {
	// Source of truth: WA Web WAWebVoipCallOfferRingWindow canCallOfferStillRing (9e4 ms, 45e3 ms for a group call)
	// Source of truth: WA Web VoIP wasm 42d4208f wa_call_is_offer_expired (func 12724, message_utils.cc)
	queued := meta.Queued
	if queued >= offerQueuedTimestampFloor {
		return false
	}
	if meta.Offline && queued <= 0 && !meta.Timestamp.IsZero() {
		queued = time.Since(meta.Timestamp)
	}
	if group {
		return queued >= groupOfferRingWindow
	}
	return queued >= offerRingWindow
}

// offerQueuedTimestampFloor is a queued time no offline queue reaches (about 3
// years); an e at or past it is a Unix timestamp, not seconds queued.
const offerQueuedTimestampFloor = 100_000_000 * time.Second

type CallRemoteMeta struct {
	RemotePlatform string
	RemoteVersion  string
}

// CallLinkMedia identifies the media mode encoded in a WhatsApp call link.
type CallLinkMedia string

const (
	CallLinkMediaAudio CallLinkMedia = "audio"
	CallLinkMediaVideo CallLinkMedia = "video"
)

// CallLink is a reusable token returned by the call-link service.
type CallLink struct {
	Token string
	Media CallLinkMedia
}

// CallLinkPreview is the service metadata returned before joining a link.
type CallLinkPreview struct {
	Token              string
	Media              CallLinkMedia
	Creator            JID
	CreatorPN          JID
	WaitingRoomEnabled bool
	IsAdmin            bool
}

// CallLinkJoin is the result of joining a reusable link.
type CallLinkJoin struct {
	Token              string
	Media              CallLinkMedia
	CallID             string
	CallCreator        JID
	WaitingRoomEnabled bool
	InWaitingRoom      bool
	IsAdmin            bool
	Group              *GroupCallUpdate
}

// CallLinkWaitingRoom is one authoritative waiting-room snapshot.
type CallLinkWaitingRoom struct {
	CallID        string
	CallCreator   JID
	LinkToken     string
	Media         CallLinkMedia
	Enabled       bool
	IsAdmin       bool
	TransactionID uint32
	Users         []CallLinkWaitingRoomUser
}

// CallLinkWaitingRoomUser is one user in a waiting-room snapshot.
type CallLinkWaitingRoomUser struct {
	JID   JID
	PN    JID
	State string
}

// CallDirection identifies which side originated a 1:1 call.
type CallDirection uint8

const (
	CallDirectionIncoming CallDirection = iota
	CallDirectionOutgoing
)

// CallVideoState is the state value carried by an in-call video stanza. Local and
// remote video flows are independent: stopping one does not stop the other.
type CallVideoState int

const (
	CallVideoStateDisabled         CallVideoState = 0
	CallVideoStateEnabled          CallVideoState = 1
	CallVideoStateUpgradeRequest   CallVideoState = 3
	CallVideoStateUpgradeAccept    CallVideoState = 4
	CallVideoStateUpgradeReject    CallVideoState = 5
	CallVideoStateStopped          CallVideoState = 6
	CallVideoStateUpgradeCancel    CallVideoState = 8
	CallVideoStateUpgradeRequestV2 CallVideoState = 11
)

// CallScreenShareState identifies one independent screen-share transition.
type CallScreenShareState int

const (
	CallScreenShareStateStarted CallScreenShareState = 1
	CallScreenShareStateStopped CallScreenShareState = 2
)

// CallScreenShare is the parsed state of one participant's screen-share stream.
type CallScreenShare struct {
	State            CallScreenShareState
	Version          uint32
	ScreenShareID    uint32
	HasScreenShareID bool
}

// CallCodec identifies which media codec a 1:1 call negotiated.
type CallCodec uint8

const (
	CallCodecMLow CallCodec = iota
	CallCodecOpus
)

// String returns a human-readable name for the codec.
func (c CallCodec) String() string {
	switch c {
	case CallCodecMLow:
		return "mlow"
	case CallCodecOpus:
		return "opus"
	default:
		return "unknown"
	}
}

// RelayEndpoint is the elected media relay for a 1:1 call.
type RelayEndpoint struct {
	RelayID     uint32
	TokenID     uint32
	AuthTokenID uint32
	RelayName   string
	IsFNA       bool
	IPv4        string
	Port        uint16

	Key       []byte
	Token     []byte
	AuthToken []byte
}

// GroupCallUpdate is a server snapshot of group-call membership and transport state.
type GroupCallUpdate struct {
	CallID         string
	CallCreator    JID
	GroupJID       JID
	TransactionID  uint32
	Media          string
	ConnectedLimit uint32
	Joinable       bool
	AVUpgradable   bool
	RekeyRequested bool
	Participants   []GroupCallParticipant
	Relay          *GroupCallRelay
}

// GroupCallEncRekey is one encrypted shared key epoch for a group-call transaction.
type GroupCallEncRekey struct {
	CallID            string
	CallCreator       JID
	TransactionID     uint32
	KeyGeneration     uint32
	EncryptionType    string
	EncryptionVersion uint32
	Ciphertext        []byte
}

// GroupCallParticipant is one user in a group-call roster snapshot.
type GroupCallParticipant struct {
	JID     JID
	PN      JID
	State   string
	Type    string
	Devices []GroupCallDevice
}

// GroupCallDevice is one participant device advertised in a group-call roster.
type GroupCallDevice struct {
	JID               JID
	Platform          string
	PID               uint32
	HasPID            bool
	CapabilityVersion uint32
	Capability        []byte
}

// GroupCallRelay is the relay allocation attached to a group-call update.
type GroupCallRelay struct {
	TransactionID      uint32
	SelfPID            uint32
	HasSelfPID         bool
	UUID               string
	ParticipantUUID    string
	AttributePadding   bool
	WarpMITagLength    uint32
	HasWarpMITagLength bool
	Key                []byte
	HBHKey             []byte
	Tokens             [][]byte
	AuthTokens         [][]byte
	Endpoints          []GroupCallRelayEndpoint
}

// GroupCallRelayEndpoint is one address record in a group-call relay allocation.
type GroupCallRelayEndpoint struct {
	RelayID     uint32
	TokenID     uint32
	AuthTokenID uint32
	RelayName   string
	DomainName  string
	RTT         uint32
	IsFNA       bool
	Address     []byte
}
