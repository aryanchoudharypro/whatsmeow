// Copyright (c) 2021 Tulir Asokan
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package whatsmeow

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"strconv"
	"time"

	"go.mau.fi/libsignal/signalerror"

	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"go.mau.fi/whatsmeow/voip"
)

func (cli *Client) handleCallEvent(ctx context.Context, node *waBinary.Node) {
	children := node.GetChildren()
	if len(children) != 1 {
		defer cli.maybeDeferredAck(ctx, node)()
		cli.dispatchEvent(&events.UnknownCallEvent{Node: node})
		return
	}
	if children[0].Tag == "waiting_room_update" {
		cli.handleCallWaitingRoomUpdate(ctx, node, cli.sendNode)
		return
	} else if children[0].Tag == "user_action" || children[0].Tag == "screen_share" {
		cli.handleCallParticipantState(ctx, node, cli.sendNode)
		return
	} else if children[0].Tag == "video" {
		cli.sendCallVideoAck(ctx, node)
	} else if isReceiptedCallAction(children[0].Tag) {
		cli.sendCallReceipt(ctx, node, &children[0])
	} else {
		defer cli.maybeDeferredAck(ctx, typedCallAckNode(node, children[0].Tag))()
	}
	ag := node.AttrGetter()
	child := children[0]
	cag := child.AttrGetter()
	basicMeta := types.BasicCallMeta{
		From:        ag.JID("from"),
		Timestamp:   ag.UnixTime("t"),
		CallCreator: cag.JID("call-creator"),
		CallID:      cag.String("call-id"),
		GroupJID:    cag.OptionalJIDOrEmpty("group-jid"),
		// WA Web's callParser: is_offline = hasAttr("offline") on the <call>.
		// Not the `e` attribute, which is a timestamp.
		Offline: hasAttr(node, "offline"),
		Queued:  time.Duration(ag.OptionalInt("e")) * time.Second,
	}
	if basicMeta.CallCreator.Server == types.HiddenUserServer {
		basicMeta.CallCreatorAlt = cag.OptionalJIDOrEmpty("caller_pn")
	} else {
		basicMeta.CallCreatorAlt = cag.OptionalJIDOrEmpty("caller_lid")
	}
	switch child.Tag {
	case "offer":
		cli.learnCallerLIDPN(ctx, basicMeta.From, &child)
		cli.onCallOffer(ctx, &child, basicMeta, types.CallRemoteMeta{
			RemotePlatform: ag.String("platform"),
			RemoteVersion:  ag.String("version"),
		})
	case "offer_notice":
		cli.dispatchEvent(&events.CallOfferNotice{
			BasicCallMeta: basicMeta,
			Media:         cag.String("media"),
			Type:          cag.String("type"),
			Data:          &child,
		})
	case "relaylatency":
		cli.dispatchEvent(&events.CallRelayLatency{
			BasicCallMeta: basicMeta,
			Data:          &child,
		})
		cli.onRelayLatency(ctx, basicMeta, &child)
	case "accept":
		cli.onCallAccept(basicMeta, types.CallRemoteMeta{
			RemotePlatform: ag.String("platform"),
			RemoteVersion:  ag.String("version"),
		}, &child)
	case "preaccept":
		// Source of truth: https://github.com/purpshell/meowcaller/blob/1ebd064663ac336ff3d1fc65d9baa974148fe73e/datasheets/voip-group-participant-invite.md#L36-L72
		if err := cli.capturePeerInviteDevice(basicMeta.CallID, basicMeta.From, &child); err != nil {
			cli.Log.Warnf("Failed to capture peer invite device, call_id: %s: %v", basicMeta.CallID, err)
		}
		cli.dispatchEvent(&events.CallPreAccept{
			BasicCallMeta: basicMeta,
			CallRemoteMeta: types.CallRemoteMeta{
				RemotePlatform: ag.String("platform"),
				RemoteVersion:  ag.String("version"),
			},
			Data: &child,
		})
	case "transport":
		cli.dispatchEvent(&events.CallTransport{
			BasicCallMeta: basicMeta,
			CallRemoteMeta: types.CallRemoteMeta{
				RemotePlatform: ag.String("platform"),
				RemoteVersion:  ag.String("version"),
			},
			Data: &child,
		})
		if cs := cli.getCall(basicMeta.CallID); cs != nil {
			cli.captureCallRelay(cs, &child)
		}
	case "terminate":
		cli.onCallTerminate(&child, basicMeta, cag.String("reason"))
	case "reject":
		cli.onCallReject(&child, basicMeta)
	case "mute_v2":
		cli.onCallMuteV2(ctx, basicMeta, cag)
	case "video":
		cli.onCallVideo(basicMeta, &child)
	// Source of truth: https://github.com/purpshell/meowcaller/blob/48c2391ce9f7dcc2b3f223f72f1b5f0c627ad943/datasheets/voip-group-update-ingest.md#L112-L129
	case "group_update":
		cli.onCallGroupUpdate(ctx, &child, basicMeta)
	// Source of truth: https://github.com/purpshell/meowcaller/blob/747c6a1b8a0370358ef18bbaa5e029b960c2f836/datasheets/voip-group-enc-rekey-ingest.md#L39-L73
	case "enc_rekey":
		cli.onCallEncRekey(ctx, &child, basicMeta)
	default:
		cli.dispatchEvent(&events.UnknownCallEvent{Node: node})
	}
}

// learnCallerLIDPN stores the caller's LID-PN pair from an incoming offer, so a
// call from someone only ever seen by LID can be shown under their number and
// contact name. As in WhatsApp Web, the offer's caller_pn belongs to the outer
// from address, whoever the call creator is, and an offer that carries a
// username is left alone: that caller's number is not for the callee to keep.
func (cli *Client) learnCallerLIDPN(ctx context.Context, from types.JID, offer *waBinary.Node) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/b8f33086/src/handlers/call.rs (learn_offer_identity)
	ag := offer.AttrGetter()
	pn := ag.OptionalJIDOrEmpty("caller_pn")
	if from.Server != types.HiddenUserServer || pn.Server != types.DefaultUserServer ||
		from.User == "" || pn.User == "" || ag.OptionalString("username") != "" {
		return
	}
	cli.StoreLIDPNMapping(ctx, from.ToNonAD(), pn.ToNonAD())
}

func (cli *Client) onCallOffer(ctx context.Context, child *waBinary.Node, meta types.BasicCallMeta, remote types.CallRemoteMeta) {
	// Source of truth: https://github.com/purpshell/meowcaller/blob/33854919e64bdd4b053054ac9764d8fc63027b57/datasheets/voip-group-invite-accept.md#L21-L54
	cag := child.AttrGetter()
	ended := cag.OptionalString("is_call_ended") == "1" || cag.OptionalString("terminate_reason") != ""
	group, isGroupInvite, err := voip.ParseGroupInviteSnapshot(child)
	if err != nil {
		if ended {
			cli.Log.Debugf("Ignoring already-ended call offer, call_id: %s", meta.CallID)
			return
		}
		cli.Log.Warnf("Failed to parse group invite snapshot, call_id: %s: %v", meta.CallID, err)
		return
	}
	if ended {
		// Source of truth: WA Web VoIP wasm rEjXwUYzMaj preprocess_offer_for_ended_call (func 13712, offer.cc) ignores an ended offer without <terminate_hint>, and for a group call with one sends send_update_joinable_call_log_event_from_offer_terminate_hint (call_log.cc).
		if _, hasHint := child.GetOptionalChildByTag("terminate_hint"); !hasHint || !isGroupInvite {
			cli.Log.Debugf("Ignoring already-ended call offer, call_id: %s, terminate_hint: %v", meta.CallID, hasHint)
			return
		}
		cli.Log.Debugf("Ended group call offer with terminate_hint, updating its call log, call_id: %s", meta.CallID)
		cli.dispatchEvent(&events.CallOffer{
			BasicCallMeta:  meta,
			CallRemoteMeta: remote,
			Data:           child,
			Video:          voip.OfferHasVideo(child),
			Group:          group,
			Ended:          true,
		})
		return
	}
	// The callKey is decrypted even for an offer that won't ring, so the
	// Signal session keeps up with the caller.
	expired := meta.OfferExpired(isGroupInvite)
	var callKey []byte
	var noKey bool
	if !isGroupInvite {
		callKey, err = cli.decryptIncomingCallKey(ctx, &events.CallOffer{BasicCallMeta: meta, CallRemoteMeta: remote, Data: child})
		if err != nil {
			cli.Log.Warnf("Failed to decrypt call key, call_id: %s: %v", meta.CallID, err)
			if errors.Is(err, signalerror.ErrOldCounter) {
				return
			}
			if !expired {
				if errors.Is(err, errCallKeyMissing) {
					cli.rejectCallWithoutKey(ctx, meta)
				} else if errors.Is(err, errCallKeyDecrypt) && cli.rejectCallWithReasonEnc(ctx, meta, child) {
					return
				}
			}
			noKey = true
		}
	}
	if expired || noKey {
		// Nothing rings: no preaccept and no call state. WA Web passes it on
		// only to log a missed call.
		cli.Log.Debugf("Call offer queued too long (%s, offline: %t) or without a key (%t), not ringing, call_id: %s", meta.Queued, meta.Offline, noKey, meta.CallID)
		cli.dispatchEvent(&events.CallOffer{
			BasicCallMeta:  meta,
			CallRemoteMeta: remote,
			Data:           child,
			Video:          voip.OfferHasVideo(child),
			Group:          group,
			NoKey:          noKey,
		})
		return
	}
	cli.acceptInboundOffer(ctx, child, meta, remote, callKey, group)
}

func hasAttr(node *waBinary.Node, key string) bool {
	_, ok := node.Attrs[key]
	return ok
}

func (cli *Client) acceptInboundOffer(
	ctx context.Context,
	child *waBinary.Node,
	meta types.BasicCallMeta,
	remote types.CallRemoteMeta,
	callKey []byte,
	group ...*types.GroupCallUpdate,
) *callState {
	// Source of truth: https://github.com/purpshell/meowcaller/blob/1ebd064663ac336ff3d1fc65d9baa974148fe73e/datasheets/voip-group-participant-invite.md#L36-L72
	// Source of truth: https://github.com/purpshell/meowcaller/blob/33854919e64bdd4b053054ac9764d8fc63027b57/datasheets/voip-group-invite-accept.md#L56-L88
	peer := meta.CallCreator
	if peer.IsEmpty() {
		peer = meta.From
	}
	if relayPeer := voip.ParseRelayPeer(child); !relayPeer.IsEmpty() {
		peer = relayPeer
	}
	peerDevice := meta.From
	if peerDevice.IsEmpty() {
		peerDevice = peer
	}
	invitePeerDevice, invitePeerErr := parseCallInviteDevice(peerDevice, child)
	if invitePeerErr != nil {
		cli.Log.Warnf("Failed to capture inbound peer invite device, call_id: %s: %v", meta.CallID, invitePeerErr)
	}
	self := cli.getOwnLID()
	inviteSelfDevice := types.GroupCallDevice{
		JID:               self,
		CapabilityVersion: 1,
		Capability:        bytes.Clone(voip.CapabilityOffer),
	}
	relay := voip.ParseRelay(child, types.CallDirectionIncoming)
	isVideo := voip.OfferHasVideo(child)
	// Source of truth: https://github.com/purpshell/meowcaller/blob/7cb6045001dafd2514f53e85cd8c3e419c13adbe/datasheets/voip-initial-group-call.md#L190-L191
	var groupSnapshot *types.GroupCallUpdate
	if len(group) > 0 && group[0] != nil {
		cloned := cloneGroupCallUpdate(*group[0])
		groupSnapshot = &cloned
	}

	cs := cli.getCall(meta.CallID)
	isNew := cs == nil
	if isNew {
		cs = &callState{
			meta:             meta,
			selfLID:          self,
			peerLID:          peer,
			to:               meta.From,
			creator:          meta.CallCreator,
			callKey:          callKey,
			relay:            relay,
			localVideo:       isVideo,
			remoteVideo:      isVideo,
			inviteSelfDevice: inviteSelfDevice,
			invitePeerDevice: invitePeerDevice,
			offerMetadata:    voip.FindChild(child, "metadata") != nil,
		}
		if groupSnapshot != nil {
			cs.group = &groupCallState{snapshot: *groupSnapshot}
		}
		cli.putCall(meta.CallID, cs)
	} else {
		cli.callsLock.Lock()
		if callKey != nil {
			cs.callKey = callKey
		}
		if relay != nil {
			cs.relay = relay
		}
		if !peer.IsEmpty() {
			cs.peerLID = preferQualifiedCallPeer(cs.peerLID, peer)
		}
		cs.inviteSelfDevice = inviteSelfDevice
		if invitePeerErr == nil {
			cs.invitePeerDevice = invitePeerDevice
		}
		if groupSnapshot != nil &&
			(cs.group == nil || groupSnapshot.TransactionID > cs.group.snapshot.TransactionID) {
			cs.group = &groupCallState{snapshot: *groupSnapshot}
		}
		cli.callsLock.Unlock()
	}
	cli.applyVoipSettingsCodec(cs, child, meta.CallID)

	if !cli.ExternalCallSignaling {
		pre := buildInboundPreaccept(cs, meta, cli.generateRequestID(), isVideo)
		if err := cli.sendNode(ctx, pre); err != nil {
			cli.Log.Warnf("Failed to send call preaccept, call_id: %s: %v", meta.CallID, err)
		}
	}

	if isNew {
		var eventGroup *types.GroupCallUpdate
		if groupSnapshot != nil {
			cloned := cloneGroupCallUpdate(*groupSnapshot)
			eventGroup = &cloned
		}
		cli.dispatchEvent(&events.CallOffer{
			BasicCallMeta:  meta,
			CallRemoteMeta: remote,
			Data:           child,
			CallKey:        callKey,
			Video:          isVideo,
			Group:          eventGroup,
		})
	}
	cli.maybeEmitMediaReady(cs)
	return cs
}

func buildInboundPreaccept(cs *callState, meta types.BasicCallMeta, requestID string, video bool) waBinary.Node {
	// Source of truth: https://github.com/purpshell/meowcaller/blob/33854919e64bdd4b053054ac9764d8fc63027b57/datasheets/voip-group-invite-accept.md#L35-L39
	target := meta.From
	if cs != nil {
		target = cs.signalingTarget()
	}
	return voip.BuildEagerPreaccept(meta.CallID, target, meta.CallCreator, requestID, video)
}

func (cli *Client) applyVoipSettingsCodec(cs *callState, node *waBinary.Node, callID string) {
	vsNode := voip.FindChild(node, "voip_settings")
	if vsNode == nil {
		return
	}
	codec, err := voip.ParseCodec(voip.NodeBytes(vsNode))
	if err != nil {
		cli.Log.Debugf("Failed to parse voip_settings, call_id: %s: %v", callID, err)
		return
	}
	cli.callsLock.Lock()
	cs.codec = codec
	cs.abtestBuckets = voip.ParseABTestBuckets(voip.NodeBytes(vsNode))
	cli.callsLock.Unlock()
	cli.Log.Debugf("Selected call codec, call_id: %s, codec: %s", callID, codec)
}

func (cli *Client) onRelayLatency(ctx context.Context, meta types.BasicCallMeta, child *waBinary.Node) {
	cs := cli.getCall(meta.CallID)
	if cs == nil {
		return
	}
	cli.captureCallRelay(cs, child)
	if cs.outgoing || cli.ExternalCallSignaling {
		return
	}

	kids := child.GetChildren()
	for i := range kids {
		te := &kids[i]
		if te.Tag != "te" {
			continue
		}
		tag := te.AttrGetter()
		resp := voip.BuildRelayLatency(&voip.RelayLatencyParams{
			CallID:       meta.CallID,
			To:           meta.From,
			CallCreator:  meta.CallCreator,
			LatencyMs:    voip.DecodeLatency(tag.String("latency")),
			RelayName:    tag.String("relay_name"),
			AddressBytes: voip.NodeBytes(te),
		})
		resp.Attrs["id"] = cli.GenerateMessageID()
		if err := cli.sendNode(ctx, resp); err != nil {
			cli.Log.Warnf("Failed to send relaylatency response, call_id: %s: %v", meta.CallID, err)
			return
		}
	}
}

func (cli *Client) onCallTerminate(child *waBinary.Node, meta types.BasicCallMeta, reason string) {
	cli.dropCall(meta.CallID)
	cli.dispatchEvent(&events.CallMediaStop{BasicCallMeta: meta, Reason: reason})
	cli.dispatchEvent(&events.CallTerminate{BasicCallMeta: meta, Reason: reason, Data: child})
}

func (cli *Client) onCallReject(child *waBinary.Node, meta types.BasicCallMeta) {
	cs := cli.getCall(meta.CallID)
	cli.dropCall(meta.CallID)
	cli.dispatchEvent(&events.CallReject{BasicCallMeta: meta, Data: child})
	if cs != nil {
		cli.dispatchEvent(&events.CallMediaStop{BasicCallMeta: cs.meta, Reason: "rejected"})
	}
}

func (cli *Client) onCallMuteV2(ctx context.Context, meta types.BasicCallMeta, mv *waBinary.AttrUtility) {
	// Source of truth: https://github.com/purpshell/meowcaller/blob/1ebd064663ac336ff3d1fc65d9baa974148fe73e/datasheets/voip-group-participant-invite.md#L36-L72
	cli.dispatchEvent(&events.CallMute{BasicCallMeta: meta, Muted: mv.String("mute-state") == "1"})

	cs := cli.getCall(meta.CallID)
	if cs == nil {
		return
	}
	cli.callsLock.Lock()
	pending := cs.acceptPending
	cs.acceptPending = false
	video := cs.localVideo || cs.remoteVideo
	cli.callsLock.Unlock()
	if !pending {
		return
	}

	accept := buildDeferredCallAccept(cs, meta, video)
	accept.Attrs["id"] = cli.generateRequestID()
	if err := cli.sendNode(ctx, accept); err != nil {
		cli.Log.Warnf("Failed to send call accept, call_id: %s: %v", meta.CallID, err)
		return
	}
	// NOT VALIDATED: live incoming-call E2E validates the successful deferred accept send boundary.
	cli.markCallConnected(meta.CallID, cs)
}

func buildDeferredCallAccept(cs *callState, meta types.BasicCallMeta, video bool) waBinary.Node {
	// Source of truth: https://github.com/purpshell/meowcaller/blob/33854919e64bdd4b053054ac9764d8fc63027b57/datasheets/voip-group-invite-accept.md#L35-L39
	target := meta.From
	if cs != nil {
		target = cs.signalingTarget()
	}
	var metadata waBinary.Attrs
	if cs != nil && cs.offerMetadata {
		metadata = waBinary.Attrs{"peer_abtest_bucket_id_list": cs.abtestBuckets}
	}
	return voip.BuildAccept(&voip.AcceptParams{
		CallID:      meta.CallID,
		To:          target,
		CallCreator: meta.CallCreator,
		AudioRates:  []string{"16000"},
		Metadata:    metadata,
		Video:       video,
	})
}

func (cli *Client) markCallConnected(callID string, expected *callState) bool {
	// Source of truth: https://github.com/purpshell/meowcaller/blob/1ebd064663ac336ff3d1fc65d9baa974148fe73e/datasheets/voip-group-participant-invite.md#L36-L72
	cli.callsLock.Lock()
	defer cli.callsLock.Unlock()
	if cli.calls[callID] != expected {
		return false
	}
	expected.connected = true
	return true
}

func (cli *Client) captureCallRelay(cs *callState, node *waBinary.Node) {
	direction := types.CallDirectionIncoming
	if cs.outgoing {
		direction = types.CallDirectionOutgoing
	}
	ep := voip.ParseRelay(node, direction)
	if ep == nil {
		return
	}
	peer := voip.ParseRelayPeer(node)
	cli.callsLock.Lock()
	cs.relay = ep
	if !peer.IsEmpty() {
		cs.peerLID = preferQualifiedCallPeer(cs.peerLID, peer)
	}
	cli.callsLock.Unlock()
	cli.maybeEmitMediaReady(cs)
}

func (cli *Client) maybeEmitMediaReady(cs *callState) {
	// Source of truth: https://github.com/purpshell/meowcaller/blob/7cb6045001dafd2514f53e85cd8c3e419c13adbe/datasheets/voip-initial-group-call.md#L183-L189
	cli.callsLock.Lock()
	if cs.callKey == nil || cs.mediaReadySent {
		cli.callsLock.Unlock()
		return
	}
	peer := cs.peerLID
	var relay types.RelayEndpoint
	if cs.group == nil {
		if cs.relay == nil {
			cli.callsLock.Unlock()
			return
		}
		relay = *cs.relay
	} else {
		// NOT VALIDATED: clear when live group transport emits media readiness after its first installed key epoch.
		var ok bool
		if !cs.hasGroupKeyEpoch || len(cs.callKey) != 32 {
			cli.callsLock.Unlock()
			return
		}
		peer, relay, ok = groupMediaReadyFields(cs.selfLID, cs.group.snapshot)
		if !ok {
			cli.callsLock.Unlock()
			return
		}
	}
	cs.mediaReadySent = true
	meta, self, callKey, codec := cs.meta, cs.selfLID, bytes.Clone(cs.callKey), cs.codec
	direction := types.CallDirectionIncoming
	if cs.outgoing {
		direction = types.CallDirectionOutgoing
	}
	video := cs.localVideo || cs.remoteVideo
	cli.callsLock.Unlock()

	cli.dispatchEvent(&events.CallMediaReady{
		BasicCallMeta: meta,
		SelfLID:       self,
		PeerLID:       peer,
		CallKey:       callKey,
		Relay:         relay,
		Codec:         codec,
		Direction:     direction,
		Video:         video,
	})
	cli.Log.Debugf("Call media ready, call_id: %s, codec: %s", meta.CallID, codec)
}

func (cli *Client) onCallAccept(meta types.BasicCallMeta, remote types.CallRemoteMeta, child *waBinary.Node) {
	// Source of truth: https://github.com/purpshell/meowcaller/blob/1ebd064663ac336ff3d1fc65d9baa974148fe73e/datasheets/voip-group-participant-invite.md#L36-L72
	peer := meta.From
	if cs := cli.getCall(meta.CallID); cs != nil {
		cli.callsLock.Lock()
		// Source of truth: https://github.com/purpshell/meowcaller/blob/7cb6045001dafd2514f53e85cd8c3e419c13adbe/datasheets/voip-initial-group-call.md#L181-L182
		if cs.group == nil && !meta.From.IsEmpty() {
			cs.peerLID = preferQualifiedCallPeer(cs.peerLID, meta.From)
			cs.to = meta.From
		}
		cs.connected = true
		peer = cs.peerLID
		cli.callsLock.Unlock()
	}
	cli.dispatchEvent(&events.CallAccept{BasicCallMeta: meta, CallRemoteMeta: remote, Data: child, PeerLID: peer})
}

func preferQualifiedCallPeer(current, signaled types.JID) types.JID {
	if signaled.IsEmpty() {
		return current
	}
	if current.User == signaled.User &&
		current.Server == signaled.Server &&
		current.Device != 0 &&
		signaled.Device == 0 {
		return current
	}
	return signaled
}

// RejectCall reject an incoming call.
func (cli *Client) RejectCall(ctx context.Context, callFrom types.JID, callID string) error {
	ownID := cli.getOwnID()
	if ownID.IsEmpty() {
		return ErrNotLoggedIn
	}
	ownID, callFrom = ownID.ToNonAD(), callFrom.ToNonAD()
	cs := cli.getCall(callID)
	rejectNode := waBinary.Node{
		Tag:     "reject",
		Attrs:   waBinary.Attrs{"call-id": callID, "call-creator": callFrom, "count": "0"},
		Content: nil,
	}
	if token, err := cli.ensureTCToken(ctx, callFrom); err != nil {
		cli.Log.Warnf("Failed to get privacy token for call reject to %s: %v", callFrom, err)
	} else if len(token) > 0 {
		rejectNode.Content = []waBinary.Node{{
			Tag:     "tctoken",
			Content: token,
		}}
	}
	sendErr := cli.sendNode(ctx, waBinary.Node{
		Tag:     "call",
		Attrs:   waBinary.Attrs{"id": cli.GenerateMessageID(), "from": ownID, "to": callFrom},
		Content: []waBinary.Node{rejectNode},
	})
	if cs != nil {
		cli.dispatchEvent(&events.CallMediaStop{BasicCallMeta: cs.meta, Reason: "rejected"})
	}
	if sendErr != nil {
		return sendErr
	}
	cli.dropCall(callID)
	return nil
}

// isReceiptedCallAction reports whether WA Web answers a call action with a
// receipt instead of an ack, sent before the action is handled
// (WAWebHandleVoipCall: offer, accept and reject;
// enc_rekey is answered by the call stack once its key is handled).
func isReceiptedCallAction(tag string) bool {
	return tag == "offer" || tag == "accept" || tag == "reject"
}

// sendCallReceipt answers a call action with <receipt to id><action call-id
// call-creator/></receipt>, the way WA Web does in place of an ack.
func (cli *Client) sendCallReceipt(ctx context.Context, node, action *waBinary.Node) {
	// Source of truth: WA Web WAWebHandleVoipCall (bundle 2.3000.1054751086) sendCallReceipt
	ag := node.AttrGetter()
	cag := action.AttrGetter()
	from := ag.OptionalJIDOrEmpty("from")
	id := ag.OptionalString("id")
	callID := cag.OptionalString("call-id")
	creator := cag.OptionalJIDOrEmpty("call-creator")
	if from.IsEmpty() || id == "" || callID == "" || creator.IsEmpty() {
		cli.Log.Warnf("Not sending %s call receipt: incomplete stanza", action.Tag)
		return
	}
	err := cli.sendNode(ctx, waBinary.Node{
		Tag:   "receipt",
		Attrs: waBinary.Attrs{"to": from, "id": id},
		Content: []waBinary.Node{{
			Tag:   action.Tag,
			Attrs: waBinary.Attrs{"call-id": callID, "call-creator": creator},
		}},
	})
	if err != nil {
		cli.Log.Warnf("Failed to send %s call receipt, call_id: %s: %v", action.Tag, callID, err)
	}
}

// typedCallAckNode returns node with its type set to the call action's tag, so
// its ack reads <ack class="call" type="<action>">, as WA Web acks every call
// action it does not answer with a receipt.
func typedCallAckNode(node *waBinary.Node, action string) *waBinary.Node {
	// Source of truth: WA Web WAWebHandleVoipCall (bundle 2.3000.1054751086) buildCallAck: <ack to id class="call" type=payloadTag>
	if _, ok := node.Attrs["type"]; ok || action == "" {
		return node
	}
	attrs := make(waBinary.Attrs, len(node.Attrs)+1)
	for k, v := range node.Attrs {
		attrs[k] = v
	}
	attrs["type"] = action
	typed := *node
	typed.Attrs = attrs
	return &typed
}

// maxCallEncRetries is the last count an enc reject is sent with; WA Web
// stops there ("rejectCallWithReasonEnc max retry").
const maxCallEncRetries = 5

// rejectCallWithoutKey declines a 1:1 offer that came without a callKey the way
// WhatsApp Web's call engine does: <reject call-id call-creator count="0"
// reason="no-raw-e2e"/>.
func (cli *Client) rejectCallWithoutKey(ctx context.Context, meta types.BasicCallMeta) {
	// Source of truth: WA Web VoIP wasm 42d4208f process_offer (func 12713, offer.cc): "No raw e2e in offer"
	err := cli.sendNode(ctx, waBinary.Node{
		Tag:   "call",
		Attrs: waBinary.Attrs{"to": meta.From, "id": cli.GenerateMessageID()},
		Content: []waBinary.Node{{
			Tag: "reject",
			Attrs: waBinary.Attrs{
				"call-id": meta.CallID, "call-creator": meta.CallCreator,
				"count": "0", "reason": "no-raw-e2e",
			},
		}},
	})
	if err != nil {
		cli.Log.Warnf("Failed to decline call %s that has no key: %v", meta.CallID, err)
	}
}

// rejectCallWithReasonEnc tells the caller's device that its offer could not
// be decrypted, so it rebuilds our Signal session and sends the offer again:
// <reject call-id call-creator count reason="enc"><registration/></reject>,
// count being the offer's enc count plus one. It reports false once the caller
// has no retries left, when the call can only be logged as missed.
func (cli *Client) rejectCallWithReasonEnc(ctx context.Context, meta types.BasicCallMeta, offer *waBinary.Node) bool {
	// Source of truth: WA Web WAWebVoipRejectCallWithReasonEnc (bundle 2.3000.1054751086): count = enc count + 1, ENC_RETRY_RECEIPT_ATTRS.SINGLE_PARTICIPANT, registrationId; WAWebHandleVoipCall stops at 5.
	enc, ok := offer.GetOptionalChildByTag("enc")
	if !ok || cli.Store == nil {
		return false
	}
	count := enc.AttrGetter().OptionalInt("count") + 1
	if count > maxCallEncRetries {
		cli.Log.Warnf("Not asking for call offer %s again: retry count %d reached", meta.CallID, count)
		return false
	}
	registration := make([]byte, 4)
	binary.BigEndian.PutUint32(registration, cli.Store.RegistrationID)
	err := cli.sendNode(ctx, waBinary.Node{
		Tag:   "call",
		Attrs: waBinary.Attrs{"to": meta.From, "id": cli.GenerateMessageID()},
		Content: []waBinary.Node{{
			Tag: "reject",
			Attrs: waBinary.Attrs{
				"call-id": meta.CallID, "call-creator": meta.CallCreator,
				"count": strconv.Itoa(count), "reason": "enc",
			},
			Content: []waBinary.Node{{Tag: "registration", Content: registration}},
		}},
	})
	if err != nil {
		cli.Log.Warnf("Failed to send enc reject for call %s: %v", meta.CallID, err)
		return false
	}
	cli.Log.Infof("Asked %s to send call offer %s again (count %d)", meta.From, meta.CallID, count)
	return true
}
