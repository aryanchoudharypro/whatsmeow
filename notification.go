// Copyright (c) 2021 Tulir Asokan
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package whatsmeow

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"go.mau.fi/whatsmeow/appstate"
	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func (cli *Client) handleEncryptNotification(ctx context.Context, node *waBinary.Node) {
	from := node.AttrGetter().JID("from")
	if from == types.ServerJID {
		if _, hasCount := node.GetOptionalChildByTag("count"); !hasCount {
			if _, ok := node.GetOptionalChildByTag("pq_count"); ok {
				cli.Log.Infof("Got kyber prekey count from server: %s", node)
				if err := cli.addPQPreKeys(ctx); err != nil {
					cli.Log.Warnf("Failed to upload more kyber prekeys: %v", err)
				}
				return
			}
		}
		count := node.GetChildByTag("count")
		ag := count.AttrGetter()
		otksLeft := ag.Int("value")
		if !ag.OK() {
			cli.Log.Warnf("Didn't get number of OTKs left in encryption notification %s", node)
			return
		}
		cli.Log.Infof("Got prekey count from server: %s", node)
		if otksLeft < MinPreKeyCount {
			cli.uploadPreKeys(ctx, false)
			if err := cli.uploadPQPreKeys(ctx); err != nil {
				cli.Log.Warnf("Kyber prekey upload failed: %v", err)
			}
		}
	} else if _, ok := node.GetOptionalChildByTag("identity"); ok {
		cli.Log.Debugf("Got identity change for %s: %s, deleting all identities/sessions for that number", from, node)
		err := cli.Store.Identities.DeleteAllIdentities(ctx, from.User)
		if err != nil {
			cli.Log.Warnf("Failed to delete all identities of %s from store after identity change: %v", from, err)
		}
		err = cli.Store.Sessions.DeleteAllSessions(ctx, from.User)
		if err != nil {
			cli.Log.Warnf("Failed to delete all sessions of %s from store after identity change: %v", from, err)
		}
		if err = cli.deleteAllPQSessions(ctx, from); err != nil {
			cli.Log.Warnf("Failed to delete post-quantum sessions of %s after identity change: %v", from, err)
		}
		cli.forgetSKDMUser(ctx, from)
		ts := node.AttrGetter().UnixTime("t")
		storageLID := cli.resolveTCTokenStorageLID(ctx, from)
		pt, err := cli.Store.PrivacyTokens.GetPrivacyToken(ctx, storageLID)
		if err != nil {
			cli.Log.Debugf("Failed to load tctoken for identity change re-issue %s: %v", storageLID, err)
		}
		storedSenderTS := time.Time{}
		if pt != nil {
			storedSenderTS = pt.SenderTimestamp
		}
		if cli.validateAndSetTCTokenSenderTS(storageLID, storedSenderTS) {
			senderTS := cli.getTCTokenSenderTS(storageLID)
			if !senderTS.IsZero() {
				cli.Log.Debugf("Identity changed for %s, re-issuing tctoken", from)
				go cli.issuePrivacyTokenAndSave(storageLID, senderTS, false)
			}
		}
		cli.dispatchEvent(&events.IdentityChange{JID: from, Timestamp: ts})
	} else {
		cli.Log.Debugf("Got unknown encryption notification from server: %s", node)
	}
}

func (cli *Client) handleAppStateNotification(ctx context.Context, node *waBinary.Node) bool {
	for _, collection := range node.GetChildrenByTag("collection") {
		ag := collection.AttrGetter()
		name := appstate.WAPatchName(ag.String("name"))
		version := ag.Uint64("version")
		cli.Log.Debugf("Got server sync notification that app state %s has updated to version %d", name, version)
		err := cli.FetchAppState(ctx, name, false, false)
		if errors.Is(err, ErrIQDisconnected) || errors.Is(err, ErrNotConnected) {
			// There are some app state changes right before a remote logout, so stop syncing if we're disconnected.
			cli.Log.Debugf("Failed to sync app state after notification: %v, not trying to sync other states", err)
			return false
		} else if errors.Is(err, ErrAppStateRateLimited) {
			cli.Log.Debugf("Not syncing app state after notification: %v", err)
		} else if err != nil {
			cli.Log.Errorf("Failed to sync app state after notification: %v", err)
		}
	}
	return true
}

func (cli *Client) handlePictureNotification(ctx context.Context, node *waBinary.Node) {
	ts := node.AttrGetter().UnixTime("t")
	for _, child := range node.GetChildren() {
		ag := child.AttrGetter()
		var evt events.Picture
		evt.Timestamp = ts
		evt.JID = ag.JID("jid")
		evt.Author = ag.OptionalJIDOrEmpty("author")
		if child.Tag == "delete" {
			evt.Remove = true
		} else if child.Tag == "add" {
			evt.PictureID = ag.String("id")
		} else if child.Tag == "set" {
			// TODO sometimes there's a hash and no ID?
			evt.PictureID = ag.String("id")
		} else {
			continue
		}
		if !ag.OK() {
			cli.Log.Debugf("Ignoring picture change notification with unexpected attributes: %v", ag.Error())
			continue
		}
		cli.dispatchEvent(&evt)
	}
}

func (cli *Client) handleDeviceNotification(ctx context.Context, node *waBinary.Node) {
	cli.userDevicesCacheLock.Lock()
	defer cli.userDevicesCacheLock.Unlock()
	ag := node.AttrGetter()
	from := ag.JID("from")
	fromLID := ag.OptionalJID("lid")
	if fromLID != nil {
		cli.StoreLIDPNMapping(ctx, *fromLID, from)
	}
	cached, ok := cli.userDevicesCache.Get(from)
	if !ok {
		cli.Log.Debugf("No device list cached for %s, ignoring device list notification", from)
		return
	}
	var cachedLID deviceCache
	var cachedLIDHash string
	if fromLID != nil {
		cachedLID, _ = cli.userDevicesCache.Get(*fromLID)
		cachedLIDHash = participantListHashV2(cachedLID.devices)
	}
	cachedParticipantHash := participantListHashV2(cached.devices)
	for _, child := range node.GetChildren() {
		cag := child.AttrGetter()
		deviceHash := cag.String("device_hash")
		deviceLIDHash := cag.OptionalString("device_lid_hash")
		deviceChild, _ := child.GetOptionalChildByTag("device")
		changedDeviceJID := deviceChild.AttrGetter().JID("jid")
		changedDeviceLID := deviceChild.AttrGetter().OptionalJID("lid")
		// A device that comes, goes or changes may be a fresh install that
		// doesn't have our sender keys, whatever we recorded for that ID.
		cli.forgetSKDMDevice(ctx, types.EmptyJID, changedDeviceJID)
		if changedDeviceLID != nil {
			cli.forgetSKDMDevice(ctx, types.EmptyJID, *changedDeviceLID)
		}
		switch child.Tag {
		case "add":
			cached.devices = append(cached.devices, changedDeviceJID)
			if changedDeviceLID != nil {
				cachedLID.devices = append(cachedLID.devices, *changedDeviceLID)
			}
		case "remove":
			cached.devices = slices.DeleteFunc(cached.devices, func(existing types.JID) bool {
				return existing == changedDeviceJID
			})
			if changedDeviceLID != nil {
				cachedLID.devices = slices.DeleteFunc(cachedLID.devices, func(existing types.JID) bool {
					return existing == *changedDeviceLID
				})
			}
		case "update":
			// Exact meaning of "update" is unknown, clear device list cache to be safe
			cli.Log.Debugf("%s's device list updated, dropping cached devices", from)
			cli.forgetSKDMUser(ctx, from)
			cli.userDevicesCache.Delete(from)
			continue
		default:
			cli.Log.Debugf("Unknown device list change tag %s", child.Tag)
			continue
		}
		newParticipantHash := participantListHashV2(cached.devices)
		if newParticipantHash == deviceHash {
			cli.Log.Debugf("%s's device list hash changed from %s to %s (%s). New hash matches", from, cachedParticipantHash, deviceHash, child.Tag)
			cli.userDevicesCache.Set(from, cached)
		} else {
			cli.Log.Warnf("%s's device list hash changed from %s to %s (%s). New hash doesn't match (%s)", from, cachedParticipantHash, deviceHash, child.Tag, newParticipantHash)
			cli.userDevicesCache.Delete(from)
		}
		if fromLID != nil && changedDeviceLID != nil && deviceLIDHash != "" {
			newLIDParticipantHash := participantListHashV2(cachedLID.devices)
			if newLIDParticipantHash == deviceLIDHash {
				cli.Log.Debugf("%s's device list hash changed from %s to %s (%s). New hash matches", fromLID, cachedLIDHash, deviceLIDHash, child.Tag)
				cli.userDevicesCache.Set(*fromLID, cachedLID)
			} else {
				cli.Log.Warnf("%s's device list hash changed from %s to %s (%s). New hash doesn't match (%s)", fromLID, cachedLIDHash, deviceLIDHash, child.Tag, newLIDParticipantHash)
				cli.userDevicesCache.Delete(*fromLID)
			}
		}
	}
}

func (cli *Client) handleFBCallNotification(ctx context.Context, node *waBinary.Node) bool {
	callEvent, ok := node.GetOptionalChildByTag("call_event")
	if !ok {
		cli.Log.Debugf("Got fb:call notification without call_event: %s", node)
		return false
	}
	nag := node.AttrGetter()
	ag := callEvent.AttrGetter()
	evt := &events.FBCallEvent{
		ID:             nag.String("id"),
		From:           nag.JID("from"),
		Chat:           ag.JID("jid"),
		Actor:          ag.JID("event_actor_id"),
		Timestamp:      ag.UnixMilli("event_time"),
		CallType:       ag.String("call_type"),
		EventType:      ag.String("event_type"),
		Duration:       time.Duration(ag.OptionalInt("duration")) * time.Second,
		ParentID:       ag.OptionalString("parent_id"),
		ServerInfoData: ag.OptionalString("server_info_data"),
		Data:           &callEvent,
	}
	if !nag.OK() || !ag.OK() {
		cli.Log.Warnf("Failed to parse fb:call notification: %v %v", nag.Error(), ag.Error())
		return false
	}
	return cli.dispatchEvent(evt)
}

func (cli *Client) handleFBDeviceNotification(ctx context.Context, node *waBinary.Node) {
	cli.userDevicesCacheLock.Lock()
	defer cli.userDevicesCacheLock.Unlock()
	jid := node.AttrGetter().JID("from")
	userDevices := parseFBDeviceList(jid, node.GetChildByTag("devices"))
	cli.userDevicesCache.Set(jid, userDevices)
}

func (cli *Client) handleOwnDevicesNotification(ctx context.Context, node *waBinary.Node, fromJID types.JID) {
	cli.userDevicesCacheLock.Lock()
	defer cli.userDevicesCacheLock.Unlock()
	ownLID := cli.getOwnLID().ToNonAD()
	ownID := cli.getOwnID().ToNonAD()
	if ownID.IsEmpty() {
		cli.Log.Debugf("Ignoring own device change notification, session was deleted")
		return
	}
	fromJIDPlain := fromJID.ToNonAD()
	var altJID types.JID
	switch fromJIDPlain {
	case ownID:
		altJID = ownLID
	case ownLID:
		altJID = ownID
	default:
		cli.Log.Warnf("Unexpected own device notification sender %s", fromJID)
		return
	}
	var oldHash string
	if cached, ok := cli.userDevicesCache.Get(fromJIDPlain); ok {
		oldHash = participantListHashV2(cached.devices)
	}
	expectedNewHash := node.AttrGetter().String("dhash")
	var newDeviceList, altDeviceList []types.JID
	for _, child := range node.GetChildren() {
		jid := child.AttrGetter().JID("jid")
		if child.Tag == "device" && !jid.IsEmpty() {
			newDeviceList = append(newDeviceList, jid)
			altDeviceJID := altJID
			altDeviceJID.Device = jid.Device
			altDeviceList = append(altDeviceList, altDeviceJID)
		}
	}
	newHash := participantListHashV2(newDeviceList)
	cli.forgetSKDMUser(ctx, ownID)
	if newHash != expectedNewHash {
		cli.Log.Debugf("Received own device list change notification %s -> %s from %s, but expected hash was %s", oldHash, newHash, fromJID, expectedNewHash)
		cli.userDevicesCache.Delete(ownID, ownLID)
	} else {
		cli.Log.Debugf("Received own device list change notification %s -> %s from %s", oldHash, newHash, fromJID)
		cli.userDevicesCache.SetMany(map[types.JID]deviceCache{
			fromJIDPlain: {devices: newDeviceList, dhash: expectedNewHash},
			altJID:       {devices: altDeviceList, dhash: participantListHashV2(altDeviceList)},
		})
	}
}

func (cli *Client) handleBlocklist(ctx context.Context, node *waBinary.Node) {
	ag := node.AttrGetter()
	evt := events.Blocklist{
		Action:    events.BlocklistAction(ag.OptionalString("action")),
		DHash:     ag.String("dhash"),
		PrevDHash: ag.OptionalString("prev_dhash"),
	}
	for _, child := range node.GetChildren() {
		ag := child.AttrGetter()
		change := events.BlocklistChange{
			JID:    ag.JID("jid"),
			Action: events.BlocklistChangeAction(ag.String("action")),
		}
		if !ag.OK() {
			cli.Log.Warnf("Unexpected data in blocklist event child %s: %v", &child, ag.Error())
			continue
		}
		evt.Changes = append(evt.Changes, change)
	}
	cli.dispatchEvent(&evt)
}

func (cli *Client) handleAccountSyncNotification(ctx context.Context, node *waBinary.Node) {
	for _, child := range node.GetChildren() {
		switch child.Tag {
		case "privacy":
			cli.handlePrivacySettingsNotification(ctx, &child)
		case "devices":
			cli.handleOwnDevicesNotification(ctx, &child, node.AttrGetter().JID("from"))
		case "picture":
			cli.dispatchEvent(&events.Picture{
				Timestamp: node.AttrGetter().UnixTime("t"),
				JID:       cli.getOwnID().ToNonAD(),
			})
		case "blocklist":
			cli.handleBlocklist(ctx, &child)
		case "disappearing_mode":
			cli.handleOwnDisappearingMode(ctx, &child)
		default:
			cli.Log.Debugf("Unhandled account sync item %s", child.Tag)
		}
	}
}

// handleOwnDisappearingMode handles our default disappearing message timer
// changing on another device. As in WA Web's account_sync parser, the
// stanza has either the new duration and t, or only an action ("modify"),
// in which case the setting is queried again.
func (cli *Client) handleOwnDisappearingMode(ctx context.Context, node *waBinary.Node) {
	ag := node.AttrGetter()
	if action, ok := ag.GetString("action", false); ok {
		if action != "modify" {
			cli.Log.Debugf("Unhandled own disappearing_mode action %s", action)
			return
		}
		timer, err := cli.GetDefaultDisappearingTimer(ctx)
		if err != nil {
			cli.Log.Warnf("Failed to refresh default disappearing timer: %v", err)
			return
		}
		cli.dispatchEvent(&events.DefaultDisappearingTimer{Timer: timer, Timestamp: time.Now()})
		return
	}
	duration := ag.OptionalInt("duration")
	ts := ag.OptionalUnixTime("t")
	if !ag.OK() {
		cli.Log.Warnf("Failed to parse own disappearing_mode: %v", ag.Error())
		return
	}
	cli.dispatchEvent(&events.DefaultDisappearingTimer{Timer: time.Duration(duration) * time.Second, Timestamp: ts})
}

func (cli *Client) handlePrivacyTokenNotification(ctx context.Context, node *waBinary.Node) {
	if cli.getOwnID().IsEmpty() {
		cli.Log.Debugf("Ignoring privacy token notification, session was deleted")
		return
	}
	tokens := node.GetChildByTag("tokens")
	if tokens.Tag != "tokens" {
		cli.Log.Warnf("privacy_token notification didn't contain <tokens> tag")
		return
	}
	parentAG := node.AttrGetter()
	sender := parentAG.JID("from").ToNonAD()
	senderLID := parentAG.OptionalJIDOrEmpty("sender_lid").ToNonAD()
	if senderLID.IsEmpty() {
		senderLID = cli.resolveTCTokenStorageLID(ctx, sender)
	}
	if !parentAG.OK() {
		cli.Log.Warnf("privacy_token notification didn't have a sender (%v)", parentAG.Error())
		return
	}
	for _, child := range tokens.GetChildren() {
		ag := child.AttrGetter()
		if child.Tag != "token" {
			cli.Log.Warnf("privacy_token notification contained unexpected <%s> tag", child.Tag)
			continue
		}
		if tokenType := ag.String("type"); tokenType != "trusted_contact" {
			cli.Log.Warnf("privacy_token notification contained unexpected token type %s", tokenType)
			continue
		}
		token, ok := child.Content.([]byte)
		if !ok {
			cli.Log.Warnf("privacy_token notification contained non-binary token")
			continue
		}
		timestamp := ag.UnixTime("t")
		if !ag.OK() {
			cli.Log.Warnf("privacy_token notification is missing some fields: %v", ag.Error())
		}
		err := cli.Store.PrivacyTokens.PutPrivacyTokens(ctx, store.PrivacyToken{
			User:      senderLID,
			Token:     token,
			Timestamp: timestamp,
		})
		if err != nil {
			cli.Log.Errorf("Failed to save privacy token from %s: %v", senderLID, err)
		} else {
			cli.Log.Debugf("Received privacy token from %s (ts: %v)", senderLID, timestamp)
		}
	}
}

func (cli *Client) parseNewsletterMessages(node *waBinary.Node) []*types.NewsletterMessage {
	children := node.GetChildren()
	output := make([]*types.NewsletterMessage, 0, len(children))
	for _, child := range children {
		if child.Tag != "message" {
			continue
		}
		ag := child.AttrGetter()
		msg := types.NewsletterMessage{
			MessageServerID: ag.Int("server_id"),
			MessageID:       ag.String("id"),
			Type:            ag.String("type"),
			Timestamp:       ag.UnixTime("t"),
			ViewsCount:      0,
			ReactionCounts:  nil,
			IsSender:        ag.OptionalBool("is_sender"),
			Edit:            types.EditAttribute(ag.OptionalString("edit")),
		}
		for _, subchild := range child.GetChildren() {
			switch subchild.Tag {
			case "plaintext":
				// A deleted post carries an empty plaintext: no message.
				byteContent, ok := subchild.Content.([]byte)
				if ok && len(byteContent) > 0 {
					msg.Message = new(waE2E.Message)
					err := proto.Unmarshal(byteContent, msg.Message)
					if err != nil {
						cli.Log.Warnf("Failed to unmarshal newsletter message: %v", err)
						msg.Message = nil
					}
				}
			case "votes":
				msg.PollVotes = make(map[[32]byte]int)
				for _, vote := range subchild.GetChildren() {
					hash, ok := vote.Content.([]byte)
					if vote.Tag == "vote" && ok && len(hash) == 32 {
						msg.PollVotes[[32]byte(hash)] = vote.AttrGetter().OptionalInt("count")
					}
				}
			case "forwards_count":
				msg.ForwardsCount = subchild.AttrGetter().Int("count")
			case "views_count":
				msg.ViewsCount = subchild.AttrGetter().Int("count")
			case "reactions":
				msg.ReactionCounts = make(map[string]int)
				for _, reaction := range subchild.GetChildren() {
					rag := reaction.AttrGetter()
					msg.ReactionCounts[rag.String("code")] = rag.Int("count")
				}
			}
		}
		output = append(output, &msg)
	}
	return output
}

func (cli *Client) handleNewsletterNotification(ctx context.Context, node *waBinary.Node) {
	ag := node.AttrGetter()
	liveUpdates := node.GetChildByTag("live_updates")
	messages, ok := liveUpdates.GetOptionalChildByTag("messages")
	if !ok {
		messages = liveUpdates
	}
	cli.dispatchEvent(&events.NewsletterLiveUpdate{
		JID:      ag.JID("from"),
		Time:     ag.UnixTime("t"),
		Messages: cli.parseNewsletterMessages(&messages),
	})
}

type newsLetterEventWrapper struct {
	Data newsletterEvent `json:"data"`
}

type newsletterEvent struct {
	Join       *events.NewsletterJoin       `json:"xwa2_notify_newsletter_on_join"`
	Leave      *events.NewsletterLeave      `json:"xwa2_notify_newsletter_on_leave"`
	MuteChange *events.NewsletterMuteChange `json:"xwa2_notify_newsletter_on_mute_change"`
	Milestone  *events.NewsletterMilestone  `json:"xwa2_notify_newsletter_milestone"`
	// _on_admin_metadata_update -> id, thread_metadata, messages
	// _on_metadata_update
	// _on_state_change -> id, is_requestor, state
	NotifyAccountReachoutTimelock *events.NotifyAccountReachoutTimelock `json:"xwa2_notify_account_reachout_timelock"`
	// Shared by every group property op; only NotificationGroupLimitSharingPropertyUpdate
	// is dispatched (as GroupLimitSharingUpdate).
	GroupPropChange *events.GroupLimitSharingUpdate `json:"xwa2_notify_group_on_prop_change"`

	ScheduledMessageReveal *scheduledMessageRevealPayload `json:"xwa2_notify_scheduled_message_reveal"`
	ScheduledMessagePost   *scheduledMessagePostPayload   `json:"xwa2_notify_scheduled_message_post"`

	UsernameOnChange *struct {
		Username string `json:"username"`
		LID      string `json:"lid"`
	} `json:"xwa2_notify_username_on_change"`
	UsernameDelete *struct {
		LID         string `json:"lid"`
		DisplayName string `json:"display_name"`
	} `json:"xwa2_notify_username_delete"`
	UsernameSideSub *struct {
		Hash string `json:"hash"`
	} `json:"xwa2_notify_username_on_update_side_sub"`
	WAUser *struct {
		LIDJID       string            `json:"lid_jid"`
		UsernameInfo *respUsernameInfo `json:"username_info"`
	} `json:"xwa2_notify_wa_user"`
}

// parseUsernameLID reads the lid field of a username notification, which may
// be a bare user or a full JID.
func parseUsernameLID(raw string) types.JID {
	if raw == "" {
		return types.EmptyJID
	}
	if strings.Contains(raw, "@") {
		jid, err := types.ParseJID(raw)
		if err != nil {
			return types.EmptyJID
		}
		return jid.ToNonAD()
	}
	return types.NewJID(raw, types.HiddenUserServer)
}

// The payloads WA Web's WAWebScheduledMsgRevealNotificationHandler and
// WAWebScheduledMsgPostNotificationHandler read.
type scheduledMessageRevealPayload struct {
	ChatJID string      `json:"chat_jid"`
	RK      string      `json:"rk"`
	RKID    string      `json:"rkid"`
	ST      json.Number `json:"st"`
}

type scheduledMessagePostPayload struct {
	RKID   string `json:"rkid"`
	Status string `json:"status"`
}

// decodeURLSafeBase64 decodes base64 in either alphabet, padded or not
// (WA Web's urlSafeBase64ToStandard + decodeB64).
func decodeURLSafeBase64(value string) ([]byte, error) {
	value = strings.TrimRight(value, "=")
	value = strings.NewReplacer("-", "+", "_", "/").Replace(value)
	return base64.RawStdEncoding.DecodeString(value)
}

func (cli *Client) dispatchScheduledMessageReveal(node *waBinary.Node, mnd events.MexNotificationData, payload *scheduledMessageRevealPayload) (cancelled bool) {
	if payload.RKID == "" || payload.RK == "" {
		cli.Log.Warnf("Scheduled message reveal notification is missing rkid or rk")
		return false
	}
	key, err := decodeURLSafeBase64(payload.RK)
	if err != nil {
		cli.Log.Warnf("Failed to decode scheduled message reveal key: %v", err)
		return false
	}
	evt := &events.ScheduledMessageReveal{
		Mex:         mnd,
		From:        node.AttrGetter().OptionalJIDOrEmpty("from"),
		RevealKeyID: payload.RKID,
		RevealKey:   key,
	}
	if payload.ChatJID != "" {
		evt.Chat, err = types.ParseJID(payload.ChatJID)
		if err != nil {
			cli.Log.Warnf("Failed to parse chat JID in scheduled message reveal: %v", err)
		}
	}
	if st, err := payload.ST.Int64(); err == nil && st > 0 {
		evt.Time = time.Unix(st, 0)
	}
	return cli.dispatchEvent(evt)
}

func (cli *Client) handleMexNotification(ctx context.Context, node *waBinary.Node) (cancelled bool) {
	for _, child := range node.GetChildren() {
		if child.Tag != "update" {
			continue
		}
		mnd := events.MexNotificationData{
			Timestamp: node.AttrGetter().OptionalUnixTime("t"),
			OpName:    child.AttrGetter().OptionalString("op_name"),
		}
		childData, ok := child.Content.([]byte)
		if !ok {
			continue
		}
		var wrapper newsLetterEventWrapper
		err := json.Unmarshal(childData, &wrapper)
		if err != nil {
			cli.Log.Errorf("Failed to unmarshal JSON in mex event: %v", err)
			continue
		}
		if wrapper.Data.Join != nil {
			wrapper.Data.Join.Mex = mnd
			cli.dispatchEvent(wrapper.Data.Join)
		} else if wrapper.Data.Leave != nil {
			wrapper.Data.Leave.Mex = mnd
			cli.dispatchEvent(wrapper.Data.Leave)
		} else if wrapper.Data.MuteChange != nil {
			wrapper.Data.MuteChange.Mex = mnd
			cli.dispatchEvent(wrapper.Data.MuteChange)
		} else if wrapper.Data.Milestone != nil {
			wrapper.Data.Milestone.Mex = mnd
			cli.dispatchEvent(wrapper.Data.Milestone)
		} else if wrapper.Data.NotifyAccountReachoutTimelock != nil {
			wrapper.Data.NotifyAccountReachoutTimelock.Mex = mnd
			cli.dispatchEvent(wrapper.Data.NotifyAccountReachoutTimelock)
		} else if wrapper.Data.ScheduledMessageReveal != nil {
			cancelled = cli.dispatchScheduledMessageReveal(node, mnd, wrapper.Data.ScheduledMessageReveal) || cancelled
		} else if wrapper.Data.ScheduledMessagePost != nil {
			post := wrapper.Data.ScheduledMessagePost
			if post.RKID == "" || post.Status == "" {
				cli.Log.Warnf("Scheduled message post notification is missing rkid or status")
				continue
			}
			cancelled = cli.dispatchEvent(&events.ScheduledMessagePost{Mex: mnd, RevealKeyID: post.RKID, Status: post.Status}) || cancelled
		} else if d := wrapper.Data.UsernameOnChange; d != nil {
			if lid := parseUsernameLID(d.LID); !lid.IsEmpty() {
				cli.dispatchEvent(&events.UsernameChange{Mex: mnd, LID: lid, Username: StripUsernameAt(d.Username)})
			}
		} else if d := wrapper.Data.UsernameDelete; d != nil {
			if lid := parseUsernameLID(d.LID); !lid.IsEmpty() {
				cli.dispatchEvent(&events.UsernameChange{Mex: mnd, LID: lid, Deleted: true, DisplayName: d.DisplayName})
			}
		} else if d := wrapper.Data.UsernameSideSub; d != nil {
			cli.dispatchEvent(&events.UsernameSideSubChange{Mex: mnd, Hash: d.Hash})
		} else if d := wrapper.Data.WAUser; d != nil {
			evt := &events.OwnUsernameSync{Mex: mnd, LID: parseUsernameLID(d.LIDJID)}
			if info := d.UsernameInfo; info != nil {
				evt.Info = &events.OwnUsernameInfo{}
				if info.Username != nil {
					evt.Info.Username = StripUsernameAt(*info.Username)
				}
				if info.State != nil {
					evt.Info.State = *info.State
				}
				if info.Pin != nil {
					evt.Info.Key = *info.Pin
				}
			}
			cli.dispatchEvent(evt)
		} else if wrapper.Data.GroupPropChange != nil && mnd.OpName == "NotificationGroupLimitSharingPropertyUpdate" {
			evt := wrapper.Data.GroupPropChange
			evt.Mex = mnd
			evt.JID = node.AttrGetter().OptionalJIDOrEmpty("from")
			if evt.JID.IsEmpty() && evt.ID != "" {
				if strings.Contains(evt.ID, "@") {
					evt.JID, _ = types.ParseJID(evt.ID)
				} else {
					evt.JID = types.NewJID(evt.ID, types.GroupServer)
				}
			}
			cli.dispatchEvent(evt)
		}
	}
	return
}

func (cli *Client) handleStatusNotification(ctx context.Context, node *waBinary.Node) {
	ag := node.AttrGetter()
	child, found := node.GetOptionalChildByTag("set")
	if !found {
		cli.Log.Debugf("Status notifcation did not contain child with tag 'set'")
		return
	}
	status, ok := child.Content.([]byte)
	if !ok {
		cli.Log.Warnf("Set status notification has unexpected content (%T)", child.Content)
		return
	}
	cli.dispatchEvent(&events.UserAbout{
		JID:       ag.JID("from"),
		Timestamp: ag.UnixTime("t"),
		Status:    string(status),
	})
}

func (cli *Client) handleNotification(ctx context.Context, node *waBinary.Node) {
	var cancelled bool
	defer cli.maybeDeferredAck(ctx, node)(&cancelled)
	ag := node.AttrGetter()
	notifType := ag.String("type")
	if !ag.OK() {
		return
	}
	switch notifType {
	case "encrypt":
		go cli.handleEncryptNotification(ctx, node)
	case "server_sync":
		if cli.SynchronousAck {
			cancelled = !cli.handleAppStateNotification(ctx, node)
		} else {
			go cli.handleAppStateNotification(ctx, node)
		}
	case "account_sync":
		go cli.handleAccountSyncNotification(ctx, node)
	case "devices":
		cli.handleDeviceNotification(ctx, node)
	case "fbid:devices":
		cli.handleFBDeviceNotification(ctx, node)
	case "fb:call":
		cancelled = cli.handleFBCallNotification(ctx, node)
	case "w:gp2":
		evt, lidPairs, redactedPhones, err := cli.parseGroupNotification(node)
		if err != nil {
			cli.Log.Errorf("Failed to parse group notification: %v", err)
		} else {
			err = cli.Store.LIDs.PutManyLIDMappings(ctx, lidPairs)
			if err != nil {
				cli.Log.Errorf("Failed to store LID mappings from group notification: %v", err)
			}
			err = cli.Store.Contacts.PutManyRedactedPhones(ctx, redactedPhones)
			if err != nil {
				cli.Log.Warnf("Failed to store redacted phones from group notification: %v", err)
			}
			if groupChange, ok := evt.(*events.GroupInfo); ok {
				cli.afterGroupChange(ctx, groupChange)
				// WA Web's updateDBForGroupAction: the notification's notify
				// attribute is the acting member's push name.
				if groupChange.Notify != "" && groupChange.Notify != "-" && groupChange.Sender != nil && !groupChange.Sender.IsEmpty() {
					go cli.updatePushName(ctx, *groupChange.Sender, derefJID(groupChange.SenderPN), nil, groupChange.Notify)
				}
			} else if joined, ok := evt.(*events.JoinedGroup); ok {
				// WA Web's handleGroupCreation does the same for the creator.
				if joined.Notify != "" && joined.Notify != "-" && joined.Sender != nil && !joined.Sender.IsEmpty() {
					go cli.updatePushName(ctx, *joined.Sender, derefJID(joined.SenderPN), nil, joined.Notify)
				}
			}
			cancelled = cli.dispatchEvent(evt)
		}
	case "picture":
		cli.handlePictureNotification(ctx, node)
	case "mediaretry":
		cli.handleMediaRetryNotification(ctx, node)
	case "privacy_token":
		cli.handlePrivacyTokenNotification(ctx, node)
	case "link_code_companion_reg":
		go cli.tryHandleCodePairNotification(ctx, node)
	case "newsletter":
		cli.handleNewsletterNotification(ctx, node)
	case "mex":
		cancelled = cli.handleMexNotification(ctx, node)
	case "status":
		cli.handleStatusNotification(ctx, node)
	case "contacts":
		cli.handleContactsNotification(ctx, node)
	case "passkey_prologue_request":
		cli.handlePasskeyNotification(ctx, node)
	case "crsc_continuation":
		go cli.tryHandlePasskeyContinuationNotification(ctx, node)
	case "companion_reg_refresh":
		_, refresh := node.GetOptionalChildByTag("companion_reg_refresh")
		_, rotateQR := node.GetOptionalChildByTag("pair-device-rotate-qr")
		if refresh || rotateQR {
			cli.rotateADVSecret(ctx)
		} else {
			cli.Log.Debugf("Unrecognized companion reg refresh notification: %s", node)
		}
	// Other types: business, disappearing_mode, server, status, pay, psa
	default:
		cli.Log.Debugf("Unhandled notification with type %s", notifType)
	}
}

func derefJID(jid *types.JID) types.JID {
	if jid == nil {
		return types.EmptyJID
	}
	return *jid
}
