// Copyright (c) 2022 Tulir Asokan
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package whatsmeow

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/libsignal/groups"
	"go.mau.fi/libsignal/keys/prekey"
	"go.mau.fi/libsignal/protocol"
	"go.mau.fi/libsignal/session"
	"go.mau.fi/libsignal/signalerror"
	"go.mau.fi/util/random"
	"google.golang.org/protobuf/proto"

	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/proto/waAICommon"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

const WebMessageIDPrefix = "3EB0"

// GenerateMessageID generates a random string that can be used as a message ID on WhatsApp.
//
//	msgID := cli.GenerateMessageID()
//	cli.SendMessage(context.Background(), targetJID, &waE2E.Message{...}, whatsmeow.SendRequestExtra{ID: msgID})
func (cli *Client) GenerateMessageID() types.MessageID {
	if cli != nil && cli.MessengerConfig != nil {
		return types.MessageID(strconv.FormatInt(GenerateFacebookMessageID(), 10))
	}
	data := make([]byte, 8, 8+20+16)
	binary.BigEndian.PutUint64(data, uint64(time.Now().Unix()))
	ownID := cli.getOwnID()
	if !ownID.IsEmpty() {
		data = append(data, []byte(ownID.User)...)
		data = append(data, []byte("@c.us")...)
	}
	data = append(data, random.Bytes(16)...)
	hash := sha256.Sum256(data)
	return WebMessageIDPrefix + strings.ToUpper(hex.EncodeToString(hash[:9]))
}

func GenerateFacebookMessageID() int64 {
	const randomMask = (1 << 22) - 1
	return (time.Now().UnixMilli() << 22) | (int64(binary.BigEndian.Uint32(random.Bytes(4))) & randomMask)
}

// GenerateMessageID generates a random string that can be used as a message ID on WhatsApp.
//
//	msgID := whatsmeow.GenerateMessageID()
//	cli.SendMessage(context.Background(), targetJID, &waE2E.Message{...}, whatsmeow.SendRequestExtra{ID: msgID})
//
// Deprecated: WhatsApp web has switched to using a hash of the current timestamp, user id and random bytes. Use Client.GenerateMessageID instead.
func GenerateMessageID() types.MessageID {
	return WebMessageIDPrefix + strings.ToUpper(hex.EncodeToString(random.Bytes(8)))
}

type MessageDebugTimings struct {
	LIDFetch time.Duration
	Queue    time.Duration

	Marshal         time.Duration
	GetParticipants time.Duration
	GetDevices      time.Duration
	GroupEncrypt    time.Duration
	PeerEncrypt     time.Duration

	Send  time.Duration
	Resp  time.Duration
	Retry time.Duration
}

func (mdt MessageDebugTimings) MarshalZerologObject(evt *zerolog.Event) {
	if mdt.LIDFetch != 0 {
		evt.Dur("lid_fetch", mdt.LIDFetch)
	}
	evt.Dur("queue", mdt.Queue)
	evt.Dur("marshal", mdt.Marshal)
	if mdt.GetParticipants != 0 {
		evt.Dur("get_participants", mdt.GetParticipants)
	}
	evt.Dur("get_devices", mdt.GetDevices)
	if mdt.GroupEncrypt != 0 {
		evt.Dur("group_encrypt", mdt.GroupEncrypt)
	}
	evt.Dur("peer_encrypt", mdt.PeerEncrypt)
	evt.Dur("send", mdt.Send)
	evt.Dur("resp", mdt.Resp)
	if mdt.Retry != 0 {
		evt.Dur("retry", mdt.Retry)
	}
}

type SendResponse struct {
	// The message timestamp returned by the server
	Timestamp time.Time

	// The ID of the sent message
	ID types.MessageID

	// The server-specified ID of the sent message. Only present for newsletter messages.
	ServerID types.MessageServerID

	// Message handling duration, used for debugging
	DebugTimings MessageDebugTimings

	// The identity the message was sent with (LID or PN)
	// This is currently not reliable in all cases.
	Sender types.JID

	// The chat JID the message was actually sent to.
	Chat types.JID
}

// SendRequestExtra contains the optional parameters for SendMessage.
//
// By default, optional parameters don't have to be provided at all, e.g.
//
//	cli.SendMessage(ctx, to, message)
//
// When providing optional parameters, add a single instance of this struct as the last parameter:
//
//	cli.SendMessage(ctx, to, message, whatsmeow.SendRequestExtra{...})
//
// Trying to add multiple extra parameters will return an error.
type SendRequestExtra struct {
	// The message ID to use when sending. If this is not provided, a random message ID will be generated
	ID types.MessageID
	// JID of the bot to be invoked (optional)
	InlineBotJID types.JID
	// Should the message be sent as a peer message (protocol messages to your own devices, e.g. app state key requests)
	Peer bool
	// A timeout for the send request. Unlike timeouts using the context parameter, this only applies
	// to the actual response waiting and not preparing/encrypting the message.
	// Defaults to 75 seconds. The timeout can be disabled by using a negative value.
	Timeout time.Duration
	// When sending media to newsletters, the Handle field returned by the file upload.
	MediaHandle string

	Meta *types.MsgMetaInfo
	// use this only if you know what you are doing
	AdditionalNodes *[]waBinary.Node

	CheckPermissions bool

	// Who a status update (sent to types.StatusBroadcastJID) goes to. When
	// nil, it's worked out from the status privacy the server reports.
	StatusRecipients []types.JID
	// The status privacy setting a status update (sent to
	// types.StatusBroadcastJID) was posted with: StatusSettingAllowList,
	// StatusSettingDenyList or StatusSettingContacts. It goes into the
	// stanza's <meta status_setting> the way WA Web's
	// WAWebEncryptAndSendStatusMsg.buildStatusMetaNode does. Empty leaves it
	// out. It's ignored for other chats and for status revokes.
	StatusSetting string

	// Set by SendScheduledMessage and UnscheduleMessage.
	scheduled *scheduledSendMeta
}

// Values for SendRequestExtra.StatusSetting, as WA Web's
// WAWebStatusPublishRequestArgs.toStatusSettingMetaAttribute names them.
const (
	StatusSettingAllowList = "allowlist"
	StatusSettingDenyList  = "denylist"
	StatusSettingContacts  = "contacts"
)

// statusSettingAttr returns the <meta status_setting> value a message to to
// carries, or "" for none.
func statusSettingAttr(to types.JID, message *waE2E.Message, setting string) (string, error) {
	if setting == "" || to != types.StatusBroadcastJID ||
		(message.GetProtocolMessage() != nil && message.GetProtocolMessage().GetType() == waE2E.ProtocolMessage_REVOKE) {
		return "", nil
	}
	switch setting {
	case StatusSettingAllowList, StatusSettingDenyList, StatusSettingContacts:
		return setting, nil
	default:
		return "", fmt.Errorf("invalid status setting %q", setting)
	}
}

// SendMessage sends the given message.
//
// This method will wait for the server to acknowledge the message before returning.
// The return value is the timestamp of the message from the server.
//
// Optional parameters like the message ID can be specified with the SendRequestExtra struct.
// Only one extra parameter is allowed, put all necessary parameters in the same struct.
//
// The message itself can contain anything you want (within the protobuf schema).
// e.g. for a simple text message, use the Conversation field:
//
//	cli.SendMessage(context.Background(), targetJID, &waE2E.Message{
//		Conversation: proto.String("Hello, World!"),
//	})
//
// Things like replies, mentioning users and the "forwarded" flag are stored in ContextInfo,
// which can be put in ExtendedTextMessage and any of the media message types.
//
// For uploading and sending media/attachments, see the Upload method.
//
// For other message types, you'll have to figure it out yourself. Looking at the protobuf schema
// in binary/proto/def.proto may be useful to find out all the allowed fields. Printing the RawMessage
// field in incoming message events to figure out what it contains is also a good way to learn how to
// send the same kind of message.
func (cli *Client) SendMessage(ctx context.Context, to types.JID, message *waE2E.Message, extra ...SendRequestExtra) (resp SendResponse, err error) {
	if cli == nil {
		err = ErrClientIsNil
		return
	}
	var req SendRequestExtra
	if len(extra) > 1 {
		err = errors.New("only one extra parameter may be provided to SendMessage")
		return
	} else if len(extra) == 1 {
		req = extra[0]
	}
	if to.Device > 0 && !req.Peer {
		err = ErrRecipientADJID
		return
	}
	ownID := cli.getOwnID()
	if ownID.IsEmpty() {
		err = ErrNotLoggedIn
		return
	}

	if req.Timeout == 0 {
		req.Timeout = defaultRequestTimeout
	}
	if len(req.ID) == 0 {
		req.ID = cli.GenerateMessageID()
	}
	if to.Server == types.NewsletterServer {
		// TODO somehow deduplicate this with the code in sendNewsletter?
		if message.EditedMessage != nil {
			req.ID = types.MessageID(message.GetEditedMessage().GetMessage().GetProtocolMessage().GetKey().GetID())
		} else if message.ProtocolMessage != nil && message.ProtocolMessage.GetType() == waE2E.ProtocolMessage_REVOKE {
			req.ID = types.MessageID(message.GetProtocolMessage().GetKey().GetID())
		}
	}
	resp.ID = req.ID

	// Meta AI can be a member of a group (an "open" bot group, or one with
	// private processing). WA Web then stamps every message to the group
	// with that bot (WAWebGenerateBotGroupMetadata) and counts it in the
	// participant hash (WAWebPhashUtils.phashV2), but never sends it the
	// group message itself.
	var groupBot types.JID
	if to.Server == types.GroupServer {
		if cached, cacheErr := cli.getCachedGroupData(ctx, to); cacheErr == nil {
			groupBot = groupMetaAIParticipant(cached.Members)
		}
	}
	if !groupBot.IsEmpty() && carriesBotGroupMetadata(message) {
		if message.MessageContextInfo == nil {
			message.MessageContextInfo = &waE2E.MessageContextInfo{}
		}
		if message.MessageContextInfo.BotMetadata == nil {
			message.MessageContextInfo.BotMetadata = &waAICommon.BotMetadata{}
		}
		message.MessageContextInfo.BotMetadata.BotGroupMetadata = &waAICommon.BotGroupMetadata{
			ParticipantsMetadata: []*waAICommon.BotGroupParticipantMetadata{{BotFbid: proto.String(groupBot.User)}},
		}
	}

	isInlineBotMode := false

	if !req.InlineBotJID.IsEmpty() {
		if !req.InlineBotJID.IsBot() {
			err = ErrInvalidInlineBotID
			return
		}
		isInlineBotMode = true
	}

	isBotMode := isInlineBotMode || to.IsBot()
	needsMessageSecret := isBotMode || cli.shouldIncludeReportingToken(message)
	var extraParams nodeExtraParams
	// The secret of a message that mentions a bot, which stays on this device
	// only (it isn't sent to the chat) but is needed to read the bot's reply.
	var inlineBotSecret []byte

	if needsMessageSecret {
		if message.MessageContextInfo == nil {
			message.MessageContextInfo = &waE2E.MessageContextInfo{}
		}
		if message.MessageContextInfo.MessageSecret == nil {
			message.MessageContextInfo.MessageSecret = random.Bytes(32)
		}
		// WhatsApp Web stamps the version of the <reporting> token it sends
		// next to the secret, and receivers validate the token against it.
		// A scheduled message's wrapper carries only the secret (WA Web's
		// WAWebScheduledMsgSenderJob); the version is in the inner message.
		if cli.shouldIncludeReportingToken(message) && (req.scheduled == nil || req.scheduled.unschedule) {
			message.MessageContextInfo.ReportingTokenVersion = proto.Int32(reportingTokenVersion)
		}
	}

	if isBotMode {
		if message.MessageContextInfo.BotMetadata == nil {
			message.MessageContextInfo.BotMetadata = &waAICommon.BotMetadata{}
		}
		// The persona belongs to the bot being talked to; Meta AI as a
		// private-processing group member has its own, which we don't know.
		if message.MessageContextInfo.BotMetadata.PersonaID == nil && req.InlineBotJID != types.TeeMetaAIJID {
			personaID := "867051314767696$760019659443059"
			if to == types.MuseJID {
				personaID = "1807055946647697$1"
			}
			message.MessageContextInfo.BotMetadata.PersonaID = new(personaID)
		}

		if isInlineBotMode {
			// Mentioning a bot in a chat, the way WA Web does it
			// (WAWebSendTextMsgChatAction, WAWebE2EProtoGenerator,
			// WAWebSendGroupSkmsgJob): the chat gets the message as it is,
			// minus its secret, and the bot gets its own copy with the
			// secret swapped for the derived bot secret and the mentions
			// written as push names.
			inlineBotSecret = message.GetMessageContextInfo().GetMessageSecret()
			message = proto.Clone(message).(*waE2E.Message)
			message.MessageContextInfo.MessageSecret = nil
			// With the secret gone there is no <reporting> token to go with it.
			message.MessageContextInfo.ReportingTokenVersion = nil
			if message.MessageContextInfo.BotMetadata.CapabilityMetadata == nil {
				message.MessageContextInfo.BotMetadata.CapabilityMetadata = &waAICommon.BotCapabilityMetadata{
					Capabilities: inlineBotCapabilities,
				}
			}

			botMessage := proto.Clone(message).(*waE2E.Message)
			botMessage.MessageContextInfo.BotMessageSecret = applyBotMessageHKDF(inlineBotSecret)
			cli.prepareInlineBotCopy(ctx, botMessage)

			messagePlaintext, _, marshalErr := marshalMessage(req.InlineBotJID, botMessage)
			if marshalErr != nil {
				err = marshalErr
				return
			}

			var participantNodes []waBinary.Node
			participantNodes, _, err = cli.encryptMessageForDevices(ctx, []types.JID{req.InlineBotJID}, resp.ID, messagePlaintext, nil, waBinary.Attrs{})
			if err != nil {
				return
			}
			extraParams.botNode = &waBinary.Node{
				Tag:     "bot",
				Attrs:   nil,
				Content: participantNodes,
			}
		}
	}

	var groupParticipants []types.JID
	var cachedData *groupMetaCache
	if to.Server == types.GroupServer || to.Server == types.BroadcastServer {
		start := time.Now()
		if to.Server == types.GroupServer {
			cachedData, err = cli.getCachedGroupData(ctx, to)
			if err != nil {
				err = fmt.Errorf("failed to get group members: %w", err)
				return
			}
			groupParticipants = cachedData.Members
			if !groupBot.IsEmpty() {
				groupParticipants = withoutMetaAIParticipants(groupParticipants)
				extraParams.phashExtra = []types.JID{groupBot}
			}
			// TODO this is fairly hacky, is there a proper way to determine which identity the message is sent with?
			if cachedData.AddressingMode == types.AddressingModeLID {
				ownID = cli.getOwnLID()
				extraParams.addressingMode = types.AddressingModeLID
			} else if cachedData.CommunityAnnouncementGroup && req.Meta != nil {
				ownID = cli.getOwnLID()
				// Why is this set to PN?
				extraParams.addressingMode = types.AddressingModePN
			}
		} else {
			groupParticipants, err = cli.getBroadcastListParticipants(ctx, to, req.StatusRecipients)
			if err != nil {
				err = fmt.Errorf("failed to get broadcast list members: %w", err)
				return
			}
		}
		resp.DebugTimings.GetParticipants = time.Since(start)
	} else if to.Server == types.HiddenUserServer {
		ownID = cli.getOwnLID()
		extraParams.peerRecipientPN, err = cli.Store.LIDs.GetPNForLID(ctx, to)
		if err != nil {
			cli.Log.Warnf("Failed to get peer recipient PN for %s: %v", to, err)
		}
	} else if to.Server == types.BotServer {
		ownID = cli.getOwnLID()
	} else if to.Server == types.DefaultUserServer && !req.Peer {
		start := time.Now()
		var toLID types.JID
		toLID, err = cli.Store.LIDs.GetLIDForPN(ctx, to)
		if err != nil {
			err = fmt.Errorf("failed to get LID for PN %s: %w", to, err)
			return
		} else if toLID.IsEmpty() {
			var info map[types.JID]types.UserInfo
			cli.Log.Debugf("LID for %s not found, fetching user info", to)
			info, err = cli.GetUserInfo(ctx, []types.JID{to})
			if err != nil {
				err = fmt.Errorf("failed to get user info for %s to fill LID cache: %w", to, err)
				return
			} else if toLID = info[to].LID; toLID.IsEmpty() {
				err = fmt.Errorf("%w: no LID found for %s from server", ErrRecipientNotOnWhatsApp, to)
				return
			}
		}
		resp.DebugTimings.LIDFetch = time.Since(start)
		cli.Log.Debugf("Replacing SendMessage destination with LID %s -> %s", to, toLID)
		extraParams.peerRecipientPN = to
		to = toLID
		ownID = cli.getOwnLID()
	}
	if req.Meta != nil {
		extraParams.metaNode = &waBinary.Node{
			Tag:   "meta",
			Attrs: waBinary.Attrs{},
		}
		if req.Meta.DeprecatedLIDSession != nil {
			extraParams.metaNode.Attrs["deprecated_lid_session"] = *req.Meta.DeprecatedLIDSession
		}
		if req.Meta.ThreadMessageID != "" {
			extraParams.metaNode.Attrs["thread_msg_id"] = req.Meta.ThreadMessageID
			extraParams.metaNode.Attrs["thread_msg_sender_jid"] = req.Meta.ThreadMessageSenderJID
		}
	}
	// A member label change says so in <meta> (WA Web's genMetaNode), or the
	// server doesn't treat it as one.
	if pm := message.GetProtocolMessage(); pm.GetType() == waE2E.ProtocolMessage_GROUP_MEMBER_LABEL_CHANGE && pm.GetMemberLabel() != nil {
		if extraParams.metaNode == nil {
			extraParams.metaNode = &waBinary.Node{Tag: "meta", Attrs: waBinary.Attrs{}}
		}
		reason := "user_update"
		if pm.GetMemberLabel().GetLabel() == "" {
			reason = "user_delete"
		}
		extraParams.metaNode.Attrs["appdata"] = "member_tag"
		extraParams.metaNode.Attrs["tag_reason"] = reason
	}

	// View-once media says so in <meta> as well (WA Web's genMetaNode reads
	// the media's isViewOnce).
	if isViewOnceMedia(message) {
		if extraParams.metaNode == nil {
			extraParams.metaNode = &waBinary.Node{Tag: "meta", Attrs: waBinary.Attrs{}}
		}
		extraParams.metaNode.Attrs["view_once"] = "true"
	}

	// A status update says which privacy setting it went out under (WA Web's
	// buildStatusMetaNode); a revoke goes to the status' own recipients and
	// carries none.
	var statusSetting string
	statusSetting, err = statusSettingAttr(to, message, req.StatusSetting)
	if err != nil {
		return
	} else if statusSetting != "" {
		if extraParams.metaNode == nil {
			extraParams.metaNode = &waBinary.Node{Tag: "meta", Attrs: waBinary.Attrs{}}
		}
		extraParams.metaNode.Attrs["status_setting"] = statusSetting
	}

	// A scheduled message (or an unschedule) says so in <meta>, and is sent
	// with the type and media type of the message inside it (WA Web's
	// WAWebSendMsgMetaNode and WAWebSendUserMsgJob).
	if req.scheduled != nil {
		if extraParams.metaNode == nil {
			extraParams.metaNode = &waBinary.Node{Tag: "meta", Attrs: waBinary.Attrs{}}
		}
		req.scheduled.addTo(extraParams.metaNode)
		if !req.scheduled.unschedule {
			extraParams.msgType = req.scheduled.stanzaType
			extraParams.mediaType = req.scheduled.mediaType
			extraParams.reportingPlaintext = req.scheduled.innerPlaintext
		}
	}

	if req.AdditionalNodes != nil {
		extraParams.additionalNodes = req.AdditionalNodes
	}

	resp.Sender = ownID
	resp.Chat = to

	start := time.Now()
	// Sending multiple messages at a time can cause weird issues and makes it harder to retry safely
	// This is also required for the session prefetching that makes group sends faster
	// (everything will explode if you send a message to the same user twice in parallel)
	cli.messageSendLock.Lock()
	resp.DebugTimings.Queue = time.Since(start)
	defer cli.messageSendLock.Unlock()

	// Peer message retries aren't implemented yet
	if !req.Peer {
		recent := RecentMessage{wa: message}
		if req.scheduled != nil && !req.scheduled.unschedule {
			recent.scheduledType = req.scheduled.stanzaType
			recent.scheduledMediaType = req.scheduled.mediaType
		}
		err = cli.addRecentMessageWithAttrs(ctx, to, req.ID, recent)
		if err != nil {
			return
		}
	}

	if secret := message.GetMessageContextInfo().GetMessageSecret(); secret != nil || inlineBotSecret != nil {
		if secret == nil {
			secret = inlineBotSecret
		}
		err = cli.Store.MsgSecrets.PutMessageSecret(ctx, to, ownID, req.ID, secret)
		if err != nil {
			cli.Log.Warnf("Failed to store message secret key for outgoing message %s: %v", req.ID, err)
		} else {
			cli.Log.Debugf("Stored message secret key for outgoing message %s", req.ID)
		}
	}

	if req.CheckPermissions && !cachedData.CanSend(ownID, message) {
		return resp, ErrNoPermissionInGroup
	}

	respChan := cli.waitResponse(req.ID)
	var phash string
	var data []byte
	var onAccepted func()
	switch to.Server {
	case types.GroupServer, types.BroadcastServer:
		phash, data, onAccepted, err = cli.sendGroup(ctx, ownID, to, groupParticipants, req.ID, message, &resp.DebugTimings, extraParams)
	case types.DefaultUserServer, types.BotServer, types.HiddenUserServer:
		if req.Peer {
			data, err = cli.sendPeerMessage(ctx, to, req.ID, message, &resp.DebugTimings)
		} else {
			phash, data, err = cli.sendDM(ctx, ownID, to, req.ID, message, &resp.DebugTimings, extraParams)
		}
	case types.NewsletterServer:
		data, err = cli.sendNewsletter(ctx, to, req.ID, message, req.MediaHandle, &resp.DebugTimings)
	default:
		err = fmt.Errorf("%w %s", ErrUnknownServer, to.Server)
	}
	start = time.Now()
	if err != nil {
		cli.cancelResponse(req.ID, respChan)
		return
	}
	var respNode *waBinary.Node
	var timeoutChan <-chan time.Time
	if req.Timeout > 0 {
		timeoutChan = time.After(req.Timeout)
	} else {
		timeoutChan = make(<-chan time.Time)
	}
	select {
	case respNode = <-respChan:
	case <-timeoutChan:
		cli.cancelResponse(req.ID, respChan)
		err = ErrMessageTimedOut
		return
	case <-ctx.Done():
		cli.cancelResponse(req.ID, respChan)
		err = ctx.Err()
		return
	}
	resp.DebugTimings.Resp = time.Since(start)
	if isDisconnectNode(respNode) {
		start = time.Now()
		respNode, err = cli.retryFrame(ctx, "message send", req.ID, data, respNode, 0)
		resp.DebugTimings.Retry = time.Since(start)
		if err != nil {
			return
		}
	}
	ag := respNode.AttrGetter()
	resp.ServerID = types.MessageServerID(ag.OptionalInt("server_id"))
	resp.Timestamp = ag.UnixTime("t")
	expectedPHash := ag.OptionalString("phash")
	if errorCode := ag.Int("error"); errorCode == ScheduledMessageLimitNackCode && req.scheduled != nil && !req.scheduled.unschedule {
		err = fmt.Errorf("%w (%w %d)", ErrScheduledMessageLimitReached, ErrServerReturnedError, errorCode)
	} else if errorCode != 0 {
		err = fmt.Errorf("%w %d", ErrServerReturnedError, errorCode)
	} else if onAccepted != nil && (expectedPHash == "" || expectedPHash == phash) {
		// A participant hash mismatch means our member list was wrong, so
		// who actually got the message isn't known.
		onAccepted()
	}
	if len(expectedPHash) > 0 && phash != expectedPHash {
		cli.Log.Warnf("Server returned different participant list hash (%s != %s) when sending to %s. Some devices may not have received the message.", phash, expectedPHash, to)
		switch to.Server {
		case types.GroupServer:
			cli.dropGroupAndMemberDevices(to)
		case types.BroadcastServer:
			// TODO do something
		case types.DefaultUserServer, types.HiddenUserServer, types.BotServer, types.HostedServer, types.HostedLIDServer:
			// The hash covers our own devices too, and both lists are saved
			// across restarts now, so drop ours as well.
			drop := []types.JID{to.ToNonAD()}
			for _, own := range []types.JID{cli.getOwnID().ToNonAD(), cli.getOwnLID().ToNonAD()} {
				if !own.IsEmpty() {
					drop = append(drop, own)
				}
			}
			cli.userDevicesCacheLock.Lock()
			cli.userDevicesCache.Delete(drop...)
			cli.userDevicesCacheLock.Unlock()
		}
	}
	return
}

func (cli *Client) SendPeerMessage(ctx context.Context, message *waE2E.Message) (SendResponse, error) {
	ownID := cli.getOwnID().ToNonAD()
	if ownID.IsEmpty() {
		return SendResponse{}, ErrNotLoggedIn
	}
	return cli.SendMessage(ctx, ownID, message, SendRequestExtra{Peer: true})
}

// RevokeMessage deletes the given message from everyone in the chat.
//
// This method will wait for the server to acknowledge the revocation message before returning.
// The return value is the timestamp of the message from the server.
//
// Deprecated: This method is deprecated in favor of BuildRevoke
func (cli *Client) RevokeMessage(ctx context.Context, chat types.JID, id types.MessageID) (SendResponse, error) {
	return cli.SendMessage(ctx, chat, cli.BuildRevoke(chat, types.EmptyJID, id))
}

// BuildMessageKey builds a MessageKey object, which is used to refer to previous messages
// for things such as replies, revocations and reactions.
func (cli *Client) BuildMessageKey(chat, sender types.JID, id types.MessageID) *waCommon.MessageKey {
	key := &waCommon.MessageKey{
		FromMe:    new(true),
		ID:        new(id),
		RemoteJID: new(chat.String()),
	}
	if !sender.IsEmpty() && sender.User != cli.getOwnID().User && sender.User != cli.getOwnLID().User {
		key.FromMe = new(false)
		if chat.Server != types.DefaultUserServer && chat.Server != types.HiddenUserServer && chat.Server != types.MessengerServer {
			key.Participant = new(sender.ToNonAD().String())
		}
	}
	return key
}

// BuildRevoke builds a message revocation message using the given variables.
// The built message can be sent normally using Client.SendMessage.
//
// To revoke your own messages, pass your JID or an empty JID as the second parameter (sender).
//
//	resp, err := cli.SendMessage(context.Background(), chat, cli.BuildRevoke(chat, types.EmptyJID, originalMessageID)
//
// To revoke someone else's messages when you are group admin, pass the message sender's JID as the second parameter.
//
//	resp, err := cli.SendMessage(context.Background(), chat, cli.BuildRevoke(chat, senderJID, originalMessageID)
func (cli *Client) BuildRevoke(chat, sender types.JID, id types.MessageID) *waE2E.Message {
	return &waE2E.Message{
		ProtocolMessage: &waE2E.ProtocolMessage{
			Type: waE2E.ProtocolMessage_REVOKE.Enum(),
			Key:  cli.BuildMessageKey(chat, sender, id),
		},
	}
}

// BuildReaction builds a message reaction message using the given variables.
// The built message can be sent normally using Client.SendMessage.
//
//	resp, err := cli.SendMessage(context.Background(), chat, cli.BuildReaction(chat, senderJID, targetMessageID, "🐈️")
//
// Note that for newsletter messages, you need to use NewsletterSendReaction instead of BuildReaction + SendMessage.
func (cli *Client) BuildReaction(chat, sender types.JID, id types.MessageID, reaction string) *waE2E.Message {
	return &waE2E.Message{
		ReactionMessage: &waE2E.ReactionMessage{
			Key:               cli.BuildMessageKey(chat, sender, id),
			Text:              new(reaction),
			SenderTimestampMS: new(time.Now().UnixMilli()),
		},
	}
}

// BuildUnavailableMessageRequest builds a message to request the user's primary device to send
// the copy of a message that this client was unable to decrypt.
//
// The built message can be sent using Client.SendPeerMessage.
// The full response will come as a ProtocolMessage with type `PEER_DATA_OPERATION_REQUEST_RESPONSE_MESSAGE`.
// The response events will also be dispatched as normal *events.Message's with UnavailableRequestID set to the request message ID.
func (cli *Client) BuildUnavailableMessageRequest(chat, sender types.JID, id string) *waE2E.Message {
	return &waE2E.Message{
		ProtocolMessage: &waE2E.ProtocolMessage{
			Type: waE2E.ProtocolMessage_PEER_DATA_OPERATION_REQUEST_MESSAGE.Enum(),
			PeerDataOperationRequestMessage: &waE2E.PeerDataOperationRequestMessage{
				PeerDataOperationRequestType: waE2E.PeerDataOperationRequestType_PLACEHOLDER_MESSAGE_RESEND.Enum(),
				PlaceholderMessageResendRequest: []*waE2E.PeerDataOperationRequestMessage_PlaceholderMessageResendRequest{{
					MessageKey: cli.BuildMessageKey(chat, sender, id),
				}},
			},
		},
	}
}

// BuildHistorySyncRequest builds a message to request additional history from the user's primary device.
//
// The built message can be sent using Client.SendPeerMessage.
// The response will come as an *events.HistorySync with type `ON_DEMAND`.
//
// The response will contain to `count` messages immediately before the given message.
// The recommended number of messages to request at a time is 50.
func (cli *Client) BuildHistorySyncRequest(lastKnownMessageInfo *types.MessageInfo, count int) *waE2E.Message {
	return &waE2E.Message{
		ProtocolMessage: &waE2E.ProtocolMessage{
			Type: waE2E.ProtocolMessage_PEER_DATA_OPERATION_REQUEST_MESSAGE.Enum(),
			PeerDataOperationRequestMessage: &waE2E.PeerDataOperationRequestMessage{
				PeerDataOperationRequestType: waE2E.PeerDataOperationRequestType_HISTORY_SYNC_ON_DEMAND.Enum(),
				HistorySyncOnDemandRequest: &waE2E.PeerDataOperationRequestMessage_HistorySyncOnDemandRequest{
					ChatJID:          new(lastKnownMessageInfo.Chat.String()),
					OldestMsgID:      new(lastKnownMessageInfo.ID),
					OldestMsgFromMe:  new(lastKnownMessageInfo.IsFromMe),
					OnDemandMsgCount: new(int32(count)),
					// Milliseconds, as the name says: WA Web sends the oldest
					// message's time (seconds) multiplied by 1000.
					OldestMsgTimestampMS: new(lastKnownMessageInfo.Timestamp.UnixMilli()),
					// Lets the phone put the history in the notification itself
					// rather than uploading it for a separate download, as WA Web
					// allows; DownloadHistorySync reads either.
					SupportInlineResponse: new(true),
				},
			},
		},
	}
}

// EditWindow specifies how long a message can be edited for after it was sent.
const EditWindow = 20 * time.Minute

// BuildEdit builds a message edit message using the given variables.
// The built message can be sent normally using Client.SendMessage.
//
//	resp, err := cli.SendMessage(context.Background(), chat, cli.BuildEdit(chat, originalMessageID, &waE2E.Message{
//		Conversation: proto.String("edited message"),
//	})
func (cli *Client) BuildEdit(chat types.JID, id types.MessageID, newContent *waE2E.Message) *waE2E.Message {
	return &waE2E.Message{
		EditedMessage: &waE2E.FutureProofMessage{
			Message: &waE2E.Message{
				ProtocolMessage: &waE2E.ProtocolMessage{
					Key: &waCommon.MessageKey{
						FromMe:    new(true),
						ID:        new(id),
						RemoteJID: new(chat.String()),
					},
					Type:          waE2E.ProtocolMessage_MESSAGE_EDIT.Enum(),
					EditedMessage: newContent,
					TimestampMS:   new(time.Now().UnixMilli()),
				},
			},
		},
	}
}

const (
	DisappearingTimerOff     = time.Duration(0)
	DisappearingTimer24Hours = 24 * time.Hour
	DisappearingTimer7Days   = 7 * 24 * time.Hour
	DisappearingTimer90Days  = 90 * 24 * time.Hour
)

// ParseDisappearingTimerString parses common human-readable disappearing message timer strings into Duration values.
// If the string doesn't look like one of the allowed values (0, 24h, 7d, 90d), the second return value is false.
func ParseDisappearingTimerString(val string) (time.Duration, bool) {
	switch strings.ReplaceAll(strings.ToLower(val), " ", "") {
	case "0d", "0h", "0s", "0", "off":
		return DisappearingTimerOff, true
	case "1day", "day", "1d", "1", "24h", "24", "86400s", "86400":
		return DisappearingTimer24Hours, true
	case "1week", "week", "7d", "7", "168h", "168", "604800s", "604800":
		return DisappearingTimer7Days, true
	case "3months", "3m", "3mo", "90d", "90", "2160h", "2160", "7776000s", "7776000":
		return DisappearingTimer90Days, true
	default:
		return 0, false
	}
}

// SetDisappearingTimer sets the disappearing timer in a chat. Both private chats and groups are supported, but they're
// set with different methods.
//
// Note that while this function allows passing non-standard durations, official WhatsApp apps will ignore those,
// and in groups the server will just reject the change. You can use the DisappearingTimer<Duration> constants for convenience.
//
// In groups, the server will echo the change as a notification, so it'll show up as a *events.GroupInfo update.
func (cli *Client) SetDisappearingTimer(ctx context.Context, chat types.JID, timer time.Duration, settingTS time.Time) (err error) {
	switch chat.Server {
	case types.DefaultUserServer, types.HiddenUserServer:
		if settingTS.IsZero() {
			settingTS = time.Now()
		}
		_, err = cli.SendMessage(ctx, chat, &waE2E.Message{
			ProtocolMessage: &waE2E.ProtocolMessage{
				Type:                      waE2E.ProtocolMessage_EPHEMERAL_SETTING.Enum(),
				EphemeralExpiration:       new(uint32(timer.Seconds())),
				EphemeralSettingTimestamp: new(settingTS.Unix()),
			},
		})
	case types.GroupServer:
		if timer == 0 {
			_, err = cli.sendGroupIQ(ctx, iqSet, chat, waBinary.Node{Tag: "not_ephemeral"})
		} else {
			_, err = cli.sendGroupIQ(ctx, iqSet, chat, waBinary.Node{
				Tag: "ephemeral",
				Attrs: waBinary.Attrs{
					"expiration": strconv.Itoa(int(timer.Seconds())),
				},
			})
			if errors.Is(err, ErrIQBadRequest) {
				err = wrapIQError(ErrInvalidDisappearingTimer, err)
			}
		}
	default:
		err = fmt.Errorf("can't set disappearing time in a %s chat", chat.Server)
	}
	return
}

func participantListHashV2(participants []types.JID) string {
	participantsStrings := make([]string, len(participants))
	for i, part := range participants {
		participantsStrings[i] = part.ADString()
	}

	sort.Strings(participantsStrings)
	hash := sha256.Sum256([]byte(strings.Join(participantsStrings, "")))
	return fmt.Sprintf("2:%s", base64.RawStdEncoding.EncodeToString(hash[:6]))
}

func (cli *Client) sendNewsletter(
	ctx context.Context,
	to types.JID,
	id types.MessageID,
	message *waE2E.Message,
	mediaID string,
	timings *MessageDebugTimings,
) ([]byte, error) {
	attrs := waBinary.Attrs{
		"to":   to,
		"id":   id,
		"type": getTypeFromMessage(message),
	}
	isPoll := isPollCreation(message)
	if isPoll {
		attrs["type"] = "poll"
	}
	if mediaID != "" {
		attrs["media_id"] = mediaID
	}
	if message.EditedMessage != nil {
		attrs["edit"] = string(types.EditAttributeAdminEdit)
		message = message.GetEditedMessage().GetMessage().GetProtocolMessage().GetEditedMessage()
	} else if message.ProtocolMessage != nil && message.ProtocolMessage.GetType() == waE2E.ProtocolMessage_REVOKE {
		attrs["edit"] = string(types.EditAttributeAdminRevoke)
		message = nil
	}
	start := time.Now()
	plaintext, _, err := marshalMessage(to, message)
	timings.Marshal = time.Since(start)
	if err != nil {
		return nil, err
	}
	plaintextNode := waBinary.Node{
		Tag:     "plaintext",
		Content: plaintext,
		Attrs:   waBinary.Attrs{},
	}
	if message != nil {
		if mediaType := getMediaTypeFromMessage(message); mediaType != "" {
			plaintextNode.Attrs["mediatype"] = mediaType
		}
	}
	content := []waBinary.Node{plaintextNode}
	if isPoll {
		// Like WhatsApp Web, a channel poll says it's one in a meta node.
		content = append(content, waBinary.Node{Tag: "meta", Attrs: waBinary.Attrs{"polltype": pollStanzaType(message)}})
	}
	node := waBinary.Node{
		Tag:     "message",
		Attrs:   attrs,
		Content: content,
	}
	start = time.Now()
	data, err := cli.sendNodeAndGetData(ctx, node)
	timings.Send = time.Since(start)
	if err != nil {
		return nil, fmt.Errorf("failed to send message node: %w", err)
	}
	return data, nil
}

type nodeExtraParams struct {
	botNode         *waBinary.Node
	metaNode        *waBinary.Node
	additionalNodes *[]waBinary.Node
	addressingMode  types.AddressingMode
	peerRecipientPN types.JID
	// deviceFilter, if set, limits which devices get the pairwise-encrypted
	// payload (in a group, the sender key distribution message).
	deviceFilter func(device types.JID, hasSession bool) bool
	// encryptedFor, if set, receives the devices it was encrypted for.
	encryptedFor *[]types.JID
	// phashExtra is counted in a group's participant hash without being
	// sent to (Meta AI as a group member).
	phashExtra []types.JID
	// msgType and mediaType replace the type and mediatype attributes
	// worked out from the message (a scheduled message's wrapper is sent
	// as the message inside it).
	msgType   string
	mediaType string
	// reportingPlaintext, if set, is what the reporting token is computed
	// over instead of the sent plaintext (a scheduled message's inner one).
	reportingPlaintext []byte
}

func (p *nodeExtraParams) typeOf(message *waE2E.Message) string {
	if p.msgType != "" {
		return p.msgType
	}
	return getTypeFromMessage(message)
}

func (p *nodeExtraParams) mediaTypeOf(message *waE2E.Message) string {
	if p.mediaType != "" {
		return p.mediaType
	}
	return getMediaTypeFromMessage(message)
}

func (p *nodeExtraParams) reportingSource(plaintext []byte) []byte {
	if p.reportingPlaintext != nil {
		return p.reportingPlaintext
	}
	return plaintext
}

// groupMetaAIParticipant returns Meta AI if it's a member of the group, the
// way WA Web's getSendGroupBotParticipant picks it: the open-group bot first,
// then the private-processing one.
func groupMetaAIParticipant(members []types.JID) types.JID {
	var tee bool
	for _, m := range members {
		switch m.ToNonAD() {
		case types.NewMetaAIJID:
			return types.NewMetaAIJID
		case types.TeeMetaAIJID:
			tee = true
		}
	}
	if tee {
		return types.TeeMetaAIJID
	}
	return types.EmptyJID
}

func withoutMetaAIParticipants(members []types.JID) []types.JID {
	out := make([]types.JID, 0, len(members))
	for _, m := range members {
		if nonAD := m.ToNonAD(); nonAD != types.NewMetaAIJID && nonAD != types.TeeMetaAIJID {
			out = append(out, m)
		}
	}
	return out
}

// carriesBotGroupMetadata reports whether WA Web would stamp this message
// with the group's bot: messages people write and their edits, not
// receipts-like protocol messages, reactions or poll votes.
func carriesBotGroupMetadata(message *waE2E.Message) bool {
	switch {
	case message.GetEditedMessage() != nil:
		return true
	case message.ProtocolMessage != nil, message.ReactionMessage != nil, message.EncReactionMessage != nil,
		message.PollUpdateMessage != nil, message.SenderKeyDistributionMessage != nil:
		return false
	}
	return true
}

func (cli *Client) sendGroup(
	ctx context.Context,
	ownID,
	to types.JID,
	participants []types.JID,
	id types.MessageID,
	message *waE2E.Message,
	timings *MessageDebugTimings,
	extraParams nodeExtraParams,
) (string, []byte, func(), error) {
	start := time.Now()
	plaintext, _, err := marshalMessage(to, message)
	timings.Marshal = time.Since(start)
	if err != nil {
		return "", nil, nil, err
	}

	start = time.Now()
	builder := groups.NewGroupSessionBuilder(cli.Store, pbSerializer)
	senderKeyName := protocol.NewSenderKeyName(to.String(), cli.getOwnLID().SignalAddress())
	signalSKDMessage, err := builder.Create(ctx, senderKeyName)
	if err != nil {
		return "", nil, nil, fmt.Errorf("failed to create sender key distribution message to send %s to %s: %w", id, to, err)
	}
	skdMessage := &waE2E.Message{
		SenderKeyDistributionMessage: &waE2E.SenderKeyDistributionMessage{
			GroupID:                             new(to.String()),
			AxolotlSenderKeyDistributionMessage: signalSKDMessage.Serialize(),
		},
	}
	skdPlaintext, err := proto.Marshal(skdMessage)
	if err != nil {
		return "", nil, nil, fmt.Errorf("failed to marshal sender key distribution message to send %s to %s: %w", id, to, err)
	}

	cipher := groups.NewGroupCipher(builder, senderKeyName, cli.Store)
	encrypted, err := cipher.Encrypt(ctx, padMessage(plaintext))
	if err != nil {
		return "", nil, nil, fmt.Errorf("failed to encrypt group message to send %s to %s: %w", id, to, err)
	}
	ciphertext := encrypted.SignedSerialize()
	timings.GroupEncrypt = time.Since(start)

	fingerprint := senderKeyFingerprint(signalSKDMessage)
	var skdmRecipients []types.JID
	extraParams.deviceFilter = cli.skdmNeededFilter(ctx, to, fingerprint)
	extraParams.encryptedFor = &skdmRecipients
	node, allDevices, err := cli.prepareMessageNode(
		ctx, to, id, message, participants, skdPlaintext, nil, timings, extraParams,
	)
	if err != nil {
		return "", nil, nil, err
	}

	phash := participantListHashV2(append(allDevices, extraParams.phashExtra...))
	node.Attrs["phash"] = phash
	skMsg := waBinary.Node{
		Tag:     "enc",
		Content: ciphertext,
		Attrs:   waBinary.Attrs{"v": "2", "type": "skmsg"},
	}
	if mediaType := extraParams.mediaTypeOf(message); mediaType != "" {
		skMsg.Attrs["mediatype"] = mediaType
	}
	node.Content = append(node.GetChildren(), skMsg)
	if cli.shouldIncludeReportingToken(message) && message.GetMessageContextInfo().GetMessageSecret() != nil {
		node.Content = append(node.GetChildren(), cli.getMessageReportingToken(extraParams.reportingSource(plaintext), message, ownID, to, id))
	}

	start = time.Now()
	data, err := cli.sendNodeAndGetData(ctx, *node)
	timings.Send = time.Since(start)
	if err != nil {
		return "", nil, nil, fmt.Errorf("failed to send message node: %w", err)
	}
	// Only once the server accepts the message do its recipients count as
	// having our sender key.
	onAccepted := func() {
		cli.markSKDMDelivered(context.WithoutCancel(ctx), to, fingerprint, skdmRecipients)
	}
	return phash, data, onAccepted, nil
}

func (cli *Client) sendPeerMessage(
	ctx context.Context,
	to types.JID,
	id types.MessageID,
	message *waE2E.Message,
	timings *MessageDebugTimings,
) ([]byte, error) {
	node, err := cli.preparePeerMessageNode(ctx, to, id, message, timings)
	if err != nil {
		return nil, err
	}
	start := time.Now()
	data, err := cli.sendNodeAndGetData(ctx, *node)
	timings.Send = time.Since(start)
	if err != nil {
		return nil, fmt.Errorf("failed to send message node: %w", err)
	}
	return data, nil
}

func (cli *Client) sendDM(
	ctx context.Context,
	ownID,
	to types.JID,
	id types.MessageID,
	message *waE2E.Message,
	timings *MessageDebugTimings,
	extraParams nodeExtraParams,
) (string, []byte, error) {
	start := time.Now()
	messagePlaintext, deviceSentMessagePlaintext, err := marshalMessage(to, message)
	timings.Marshal = time.Since(start)
	if err != nil {
		return "", nil, err
	}

	recipientPlaintext := messagePlaintext
	if to == types.MuseJID {
		recipientPlaintext, err = cli.encryptWASAMessage(ctx, to, id, message)
		if err != nil {
			return "", nil, err
		}
	}
	node, allDevices, err := cli.prepareMessageNode(
		ctx, to, id, message, []types.JID{to, ownID.ToNonAD()},
		recipientPlaintext, deviceSentMessagePlaintext, timings, extraParams,
	)
	if err != nil {
		return "", nil, err
	}
	phash := participantListHashV2(allDevices)

	if cli.shouldIncludeReportingToken(message) && message.GetMessageContextInfo().GetMessageSecret() != nil {
		node.Content = append(node.GetChildren(), cli.getMessageReportingToken(extraParams.reportingSource(messagePlaintext), message, ownID, to, id))
	}

	tcTokenBytes, tcErr := cli.ensureTCToken(ctx, to)
	if tcErr != nil {
		cli.Log.Warnf("Failed to get privacy token for %s: %v", to, tcErr)
	}
	if len(tcTokenBytes) > 0 {
		node.Content = append(node.GetChildren(), waBinary.Node{
			Tag:     "tctoken",
			Content: tcTokenBytes,
		})
	} else if csToken := cli.generateCsToken(ctx, to); len(csToken) > 0 {
		node.Content = append(node.GetChildren(), waBinary.Node{
			Tag:     "cstoken",
			Content: csToken,
		})
	}

	start = time.Now()
	data, err := cli.sendNodeAndGetData(ctx, *node)
	timings.Send = time.Since(start)
	if err != nil {
		return "", nil, fmt.Errorf("failed to send message node: %w", err)
	}

	storageJID := cli.resolveTCTokenStorageLID(ctx, to)
	if shouldSendTCTokenInChatAction(to) && shouldSendNewTCToken(cli.getTCTokenSenderTS(storageJID)) {
		go cli.issuePrivacyTokenAndSave(storageJID, time.Now(), true)
	}

	return phash, data, nil
}

func getTypeFromMessage(msg *waE2E.Message) string {
	msg = events.UnwrapMessage(msg)
	switch {
	case msg.ReactionMessage != nil, msg.EncReactionMessage != nil:
		return "reaction"
	case msg.EventMessage != nil, msg.GetSecretEncryptedMessage().GetSecretEncType() == waE2E.SecretEncryptedMessage_EVENT_EDIT:
		return "event"
	case isPollCreation(msg), msg.PollUpdateMessage != nil,
		msg.GetSecretEncryptedMessage().GetSecretEncType() == waE2E.SecretEncryptedMessage_POLL_EDIT:
		return "poll"
	case getMediaTypeFromMessage(msg) != "":
		return "media"
	case msg.Conversation != nil, msg.ExtendedTextMessage != nil, msg.ProtocolMessage != nil:
		return "text"
	default:
		return "text"
	}
}

func getMediaTypeFromMessage(msg *waE2E.Message) string {
	msg = events.UnwrapMessage(msg)
	switch {
	case msg.ExtendedTextMessage != nil && msg.ExtendedTextMessage.Title != nil:
		return "url"
	case msg.ImageMessage != nil:
		return "image"
	case msg.MessageHistoryBundle != nil:
		return "group_history"
	case msg.StickerMessage != nil:
		return "sticker"
	case msg.DocumentMessage != nil:
		return "document"
	case msg.AudioMessage != nil:
		if msg.AudioMessage.GetPTT() {
			return "ptt"
		} else {
			return "audio"
		}
	case msg.VideoMessage != nil:
		if msg.VideoMessage.GetGifPlayback() {
			return "gif"
		} else {
			return "video"
		}
	case msg.ContactMessage != nil:
		return "vcard"
	case msg.ContactsArrayMessage != nil:
		return "contact_array"
	case msg.ListMessage != nil:
		return "list"
	case msg.ListResponseMessage != nil:
		return "list_response"
	case msg.ButtonsResponseMessage != nil:
		return "buttons_response"
	case msg.OrderMessage != nil:
		return "order"
	case msg.ProductMessage != nil:
		return "product"
	case msg.InteractiveResponseMessage != nil:
		return "native_flow_response"
	default:
		return ""
	}
}

func getButtonTypeFromMessage(msg *waE2E.Message) string {
	msg = events.UnwrapMessage(msg)
	switch {
	case msg.ButtonsMessage != nil:
		return "buttons"
	case msg.ListMessage != nil:
		return "list"
	default:
		return ""
	}
}

func getButtonAttributes(msg *waE2E.Message) waBinary.Attrs {
	msg = events.UnwrapMessage(msg)
	switch {
	case msg.TemplateMessage != nil:
		return waBinary.Attrs{}
	case msg.ListMessage != nil:
		return waBinary.Attrs{
			"v":    "2",
			"type": strings.ToLower(waE2E.ListMessage_ListType_name[int32(msg.ListMessage.GetListType())]),
		}
	default:
		return waBinary.Attrs{}
	}
}

const RemoveReactionText = ""

func getEditAttribute(msg *waE2E.Message) types.EditAttribute {
	switch {
	case msg.EditedMessage != nil && msg.EditedMessage.Message != nil:
		return getEditAttribute(msg.EditedMessage.Message)
	case msg.ProtocolMessage != nil && msg.ProtocolMessage.GetKey() != nil:
		switch msg.ProtocolMessage.GetType() {
		case waE2E.ProtocolMessage_REVOKE:
			if msg.ProtocolMessage.GetKey().GetFromMe() {
				return types.EditAttributeSenderRevoke
			} else {
				return types.EditAttributeAdminRevoke
			}
		case waE2E.ProtocolMessage_MESSAGE_EDIT:
			if msg.ProtocolMessage.EditedMessage != nil {
				return types.EditAttributeMessageEdit
			}
		case waE2E.ProtocolMessage_MESSAGE_UNSCHEDULE:
			// WA Web's WAWebSendMsgCommonApi.getEditAttrValue
			return types.EditAttributeSenderRevoke
		}
	case msg.ReactionMessage != nil && msg.ReactionMessage.GetText() == RemoveReactionText:
		return types.EditAttributeSenderRevoke
	case msg.KeepInChatMessage != nil && msg.KeepInChatMessage.GetKey().GetFromMe() && msg.KeepInChatMessage.GetKeepType() == waE2E.KeepType_UNDO_KEEP_FOR_ALL:
		return types.EditAttributeSenderRevoke
	case msg.PinInChatMessage != nil:
		return types.EditAttributePinInChat
	case msg.GetSecretEncryptedMessage().GetSecretEncType() == waE2E.SecretEncryptedMessage_EVENT_EDIT,
		msg.GetSecretEncryptedMessage().GetSecretEncType() == waE2E.SecretEncryptedMessage_POLL_EDIT:
		return types.EditAttributeMessageEdit
	}
	return types.EditAttributeEmpty
}

// isPollCreation is true for a poll in any of its message versions.
func isPollCreation(msg *waE2E.Message) bool {
	return msg.PollCreationMessage != nil || msg.PollCreationMessageV2 != nil || msg.PollCreationMessageV3 != nil ||
		msg.PollCreationMessageV5 != nil || msg.PollCreationMessageV6 != nil
}

// pollStanzaType is the meta polltype WA Web sends (WAWebHandleMsgCommon):
// creation, quiz_creation, vote or edit.
func pollStanzaType(msg *waE2E.Message) string {
	msg = events.UnwrapMessage(msg)
	switch {
	case msg.PollUpdateMessage != nil:
		return "vote"
	case msg.GetSecretEncryptedMessage().GetSecretEncType() == waE2E.SecretEncryptedMessage_POLL_EDIT:
		return "edit"
	}
	for _, pc := range []*waE2E.PollCreationMessage{msg.PollCreationMessage, msg.PollCreationMessageV2, msg.PollCreationMessageV3, msg.PollCreationMessageV5, msg.PollCreationMessageV6} {
		if pc.GetPollType() == waE2E.PollType_QUIZ {
			return "quiz_creation"
		}
	}
	return "creation"
}

func (cli *Client) preparePeerMessageNode(
	ctx context.Context,
	to types.JID,
	id types.MessageID,
	message *waE2E.Message,
	timings *MessageDebugTimings,
) (*waBinary.Node, error) {
	attrs := waBinary.Attrs{
		"id":       id,
		"type":     "text",
		"category": "peer",
		"to":       to,
	}
	if message.GetProtocolMessage().GetType() == waE2E.ProtocolMessage_APP_STATE_SYNC_KEY_REQUEST {
		attrs["push_priority"] = "high"
	} else if message.GetProtocolMessage().GetPeerDataOperationRequestMessage().GetPeerDataOperationRequestType() == waE2E.PeerDataOperationRequestType_HISTORY_SYNC_ON_DEMAND {
		attrs["push_priority"] = "high_force"
		attrs["privacy_sensitive"] = "1"
	} else if pdo := message.GetProtocolMessage().GetPeerDataOperationRequestMessage(); pdo != nil {
		// whatsapp-rust's peer_message_options_from_message (from WA Web's
		// WAWebSendNonMessageDataRequest): these three at "high_force", every
		// other peer data operation request at "high".
		switch pdo.GetPeerDataOperationRequestType() {
		case waE2E.PeerDataOperationRequestType_GENERATE_LINK_PREVIEW,
			waE2E.PeerDataOperationRequestType_PLACEHOLDER_MESSAGE_RESEND,
			waE2E.PeerDataOperationRequestType_COMPANION_CANONICAL_USER_NONCE_FETCH:
			attrs["push_priority"] = "high_force"
		default:
			attrs["push_priority"] = "high"
		}
	}
	start := time.Now()
	plaintext, err := proto.Marshal(message)
	timings.Marshal = time.Since(start)
	if err != nil {
		err = fmt.Errorf("failed to marshal message: %w", err)
		return nil, err
	}
	encryptionIdentity := to
	if to.Server == types.DefaultUserServer {
		encryptionIdentity, err = cli.Store.LIDs.GetLIDForPN(ctx, to)
		if err != nil {
			return nil, fmt.Errorf("failed to get LID for PN %s: %w", to, err)
		}
	}
	start = time.Now()
	encrypted, isPreKey, err := cli.encryptMessageForDevice(ctx, plaintext, encryptionIdentity, nil, nil, nil)
	if errors.Is(err, ErrNoSession) && !encryptionIdentity.IsEmpty() {
		// Peer messages always go in the classic session, which is missing if
		// the other device has only used a post-quantum one so far.
		if bundle := cli.fetchPreKeysNoError(ctx, []types.JID{to})[to]; bundle != nil {
			encrypted, isPreKey, err = cli.encryptMessageForDevice(ctx, plaintext, encryptionIdentity, bundle, nil, nil)
		}
	}
	timings.PeerEncrypt = time.Since(start)
	if err != nil {
		return nil, fmt.Errorf("failed to encrypt peer message for %s: %v", to, err)
	}
	content := []waBinary.Node{{
		Tag: "meta",
		Attrs: waBinary.Attrs{
			"appdata": "default",
		},
	}, *encrypted}
	if isPreKey && cli.MessengerConfig == nil {
		content = append(content, cli.makeDeviceIdentityNode())
	}
	return &waBinary.Node{
		Tag:     "message",
		Attrs:   attrs,
		Content: content,
	}, nil
}

func (cli *Client) getMessageContent(
	baseNode waBinary.Node,
	message *waE2E.Message,
	msgAttrs waBinary.Attrs,
	includeIdentity bool,
	extraParams nodeExtraParams,
) []waBinary.Node {
	content := []waBinary.Node{baseNode}
	if includeIdentity {
		content = append(content, cli.makeDeviceIdentityNode())
	}
	switch msgAttrs["type"] {
	case "poll":
		pollType := pollStanzaType(message)
		content = append(content, waBinary.Node{
			Tag: "meta",
			Attrs: waBinary.Attrs{
				"polltype": pollType,
			},
		})
	case "event":
		eventType := "creation"
		if message.GetSecretEncryptedMessage().GetSecretEncType() == waE2E.SecretEncryptedMessage_EVENT_EDIT {
			eventType = "edit"
		}
		content = append(content, waBinary.Node{
			Tag: "meta",
			Attrs: waBinary.Attrs{
				"event_type": eventType,
			},
		})
	}

	if extraParams.botNode != nil {
		content = append(content, *extraParams.botNode)
	}
	if extraParams.metaNode != nil {
		content = append(content, *extraParams.metaNode)
	}
	if extraParams.additionalNodes != nil {
		content = append(content, *extraParams.additionalNodes...)
	}

	// Replies to list and button messages must not carry a biz child: the
	// server rejects <biz><list_response/></biz> and <biz><buttons_response/></biz>
	// with error 479 (seen in the app logs).
	if buttonType := getButtonTypeFromMessage(message); buttonType != "" && buttonType != "list_response" && buttonType != "buttons_response" {
		content = append(content, waBinary.Node{
			Tag: "biz",
			Content: []waBinary.Node{{
				Tag:   buttonType,
				Attrs: getButtonAttributes(message),
			}},
		})
	}
	return content
}

func (cli *Client) prepareMessageNode(
	ctx context.Context,
	to types.JID,
	id types.MessageID,
	message *waE2E.Message,
	participants []types.JID,
	plaintext, dsmPlaintext []byte,
	timings *MessageDebugTimings,
	extraParams nodeExtraParams,
) (*waBinary.Node, []types.JID, error) {
	start := time.Now()
	allDevices, err := cli.GetUserDevices(ctx, participants)
	timings.GetDevices = time.Since(start)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get device list: %w", err)
	}

	if to.Server == types.GroupServer {
		allDevices = slices.DeleteFunc(allDevices, func(jid types.JID) bool {
			return jid.Server == types.HostedServer || jid.Server == types.HostedLIDServer
		})
	}

	msgType := extraParams.typeOf(message)
	encAttrs := waBinary.Attrs{}
	// Only include encMediaType for 1:1 messages (groups don't have a device-sent message plaintext)
	if encMediaType := extraParams.mediaTypeOf(message); dsmPlaintext != nil && encMediaType != "" {
		encAttrs["mediatype"] = encMediaType
	}
	attrs := waBinary.Attrs{
		"id":   id,
		"type": msgType,
		"to":   to,
	}
	if !extraParams.peerRecipientPN.IsEmpty() {
		attrs["peer_recipient_pn"] = extraParams.peerRecipientPN
	}
	// TODO this is a very hacky hack for announcement group messages, why is it pn anyway?
	if extraParams.addressingMode != "" {
		attrs["addressing_mode"] = string(extraParams.addressingMode)
	}
	if editAttr := getEditAttribute(message); editAttr != "" {
		attrs["edit"] = string(editAttr)
		encAttrs["decrypt-fail"] = string(events.DecryptFailHide)
	}
	// WA Web hides a failed decrypt of these too (decryptFailAttributeFromProtobuf).
	if msgType == "reaction" || message.GetPollUpdateMessage() != nil || message.ConditionalRevealMessage != nil {
		encAttrs["decrypt-fail"] = string(events.DecryptFailHide)
	}

	start = time.Now()
	participantNodes, includeIdentity, encryptedFor, err := cli.encryptMessageForSomeDevices(
		ctx, allDevices, id, plaintext, dsmPlaintext, encAttrs, extraParams.deviceFilter, isPQChat(to),
	)
	timings.PeerEncrypt = time.Since(start)
	if err != nil {
		return nil, nil, err
	}
	if extraParams.encryptedFor != nil {
		*extraParams.encryptedFor = encryptedFor
	}
	participantNode := waBinary.Node{
		Tag:     "participants",
		Content: participantNodes,
	}
	content := cli.getMessageContent(participantNode, message, attrs, includeIdentity, extraParams)
	if extraParams.deviceFilter != nil && len(participantNodes) == 0 {
		// Every device already has our sender key: like WA Web, send no
		// <participants> at all rather than an empty one.
		content = content[1:]
	}
	return &waBinary.Node{
		Tag:     "message",
		Attrs:   attrs,
		Content: content,
	}, allDevices, nil
}

func marshalMessage(to types.JID, message *waE2E.Message) (plaintext, dsmPlaintext []byte, err error) {
	if message == nil && to.Server == types.NewsletterServer {
		return
	}
	plaintext, err = proto.Marshal(message)
	if err != nil {
		err = fmt.Errorf("failed to marshal message: %w", err)
		return
	}

	if to.Server != types.GroupServer && to.Server != types.NewsletterServer {
		dsmPlaintext, err = proto.Marshal(&waE2E.Message{
			DeviceSentMessage: &waE2E.DeviceSentMessage{
				DestinationJID: new(to.String()),
				Message:        message,
			},
			MessageContextInfo: message.MessageContextInfo,
		})
		if err != nil {
			err = fmt.Errorf("failed to marshal message (for own devices): %w", err)
			return
		}
	}

	return
}

func (cli *Client) makeDeviceIdentityNode() waBinary.Node {
	deviceIdentity, err := proto.Marshal(cli.Store.Account)
	if err != nil {
		panic(fmt.Errorf("failed to marshal device identity: %w", err))
	}
	return waBinary.Node{
		Tag:     "device-identity",
		Content: deviceIdentity,
	}
}

func (cli *Client) encryptMessageForDevices(
	ctx context.Context,
	allDevices []types.JID,
	id string,
	msgPlaintext, dsmPlaintext []byte,
	encAttrs waBinary.Attrs,
) ([]waBinary.Node, bool, error) {
	nodes, includeIdentity, _, err := cli.encryptMessageForSomeDevices(ctx, allDevices, id, msgPlaintext, dsmPlaintext, encAttrs, nil, false)
	return nodes, includeIdentity, err
}

// encryptMessageForSomeDevices is encryptMessageForDevices for the devices
// that filter keeps (all of them if it's nil); filter is told whether a
// session with the device already exists. allowPQ is whether post-quantum
// sessions may be used, if the server flags are on too. It also returns the
// devices the message was encrypted for.
func (cli *Client) encryptMessageForSomeDevices(
	ctx context.Context,
	allDevices []types.JID,
	id string,
	msgPlaintext, dsmPlaintext []byte,
	encAttrs waBinary.Attrs,
	filter func(device types.JID, hasSession bool) bool,
	allowPQ bool,
) ([]waBinary.Node, bool, []types.JID, error) {
	ownJID := cli.getOwnID()
	ownLID := cli.getOwnLID()
	includeIdentity := false
	participantNodes := make([]waBinary.Node, 0, len(allDevices))

	var pnDevices []types.JID
	for _, jid := range allDevices {
		if jid.Server == types.DefaultUserServer {
			pnDevices = append(pnDevices, jid)
		}
	}
	lidMappings, err := cli.Store.LIDs.GetManyLIDsForPNs(ctx, pnDevices)
	if err != nil {
		return nil, false, nil, fmt.Errorf("failed to fetch LID mappings: %w", err)
	}

	encryptionIdentities := make(map[types.JID]types.JID, len(allDevices))
	sessionAddressToJID := make(map[string]types.JID, len(allDevices))
	sessionAddresses := make([]string, 0, len(allDevices))
	for _, jid := range allDevices {
		if jid == ownJID || jid == ownLID {
			continue
		}
		encryptionIdentity := jid
		if jid.Server == types.DefaultUserServer {
			// TODO query LID from server for missing entries
			if lidForPN, ok := lidMappings[jid]; ok && !lidForPN.IsEmpty() {
				cli.migrateSessionStore(ctx, jid, lidForPN)
				encryptionIdentity = lidForPN
			}
		}
		encryptionIdentities[jid] = encryptionIdentity
		addr := encryptionIdentity.SignalAddress().String()
		sessionAddresses = append(sessionAddresses, addr)
		sessionAddressToJID[addr] = jid
	}

	existingSessions, ctx, err := cli.Store.WithCachedSessions(ctx, sessionAddresses)
	if err != nil {
		return nil, false, nil, fmt.Errorf("failed to prefetch sessions: %w", err)
	}
	var pq *pqFanout
	if allowPQ {
		pq = cli.newPQFanout(ctx, encryptionIdentities)
	}
	var encryptedFor []types.JID
	var retryDevices []types.JID
	for addr, exists := range existingSessions {
		if jid := sessionAddressToJID[addr]; !exists && !pq.hasSession(encryptionIdentities[jid]) {
			retryDevices = append(retryDevices, jid)
		}
	}
	var bundles map[types.JID]*prekey.Bundle
	if pq != nil {
		bundles = cli.fetchPQFanoutBundles(ctx, pq, retryDevices, encryptionIdentities)
	} else {
		bundles = cli.fetchPreKeysNoError(ctx, retryDevices)
	}

	for _, jid := range allDevices {
		plaintext := msgPlaintext
		if jid == ownJID || jid == ownLID {
			continue
		}
		if filter != nil && !filter(jid, existingSessions[encryptionIdentities[jid].SignalAddress().String()]) {
			continue
		}
		if (jid.User == ownJID.User || jid.User == ownLID.User) && dsmPlaintext != nil {
			plaintext = dsmPlaintext
		}
		encrypted, isPreKey, err := cli.encryptForFanoutDevice(
			ctx, plaintext, pq, jid, encryptionIdentities[jid], bundles[jid], encAttrs, existingSessions,
		)
		if err != nil {
			// TODO return these errors if it's a fatal one (like context cancellation or database)
			cli.Log.Warnf("Failed to encrypt %s for %s: %v", id, jid, err)
			if ctx.Err() != nil {
				return nil, false, nil, err
			}
			continue
		}

		participantNodes = append(participantNodes, *encrypted)
		encryptedFor = append(encryptedFor, jid)
		if isPreKey {
			includeIdentity = true
		}
	}
	err = cli.Store.PutCachedSessions(ctx)
	if err != nil {
		return nil, false, nil, fmt.Errorf("failed to save cached sessions: %w", err)
	}
	return participantNodes, includeIdentity, encryptedFor, nil
}

func (cli *Client) encryptMessageForDeviceAndWrap(
	ctx context.Context,
	plaintext []byte,
	wireIdentity,
	encryptionIdentity types.JID,
	bundle *prekey.Bundle,
	encAttrs waBinary.Attrs,
	existingSessions map[string]bool,
) (*waBinary.Node, bool, error) {
	node, includeDeviceIdentity, err := cli.encryptMessageForDevice(
		ctx, plaintext, encryptionIdentity, bundle, encAttrs, existingSessions,
	)
	if err != nil {
		return nil, false, err
	}
	return &waBinary.Node{
		Tag:     "to",
		Attrs:   waBinary.Attrs{"jid": wireIdentity},
		Content: []waBinary.Node{*node},
	}, includeDeviceIdentity, nil
}

func (cli *Client) encryptMessageForDevice(
	ctx context.Context,
	plaintext []byte,
	to types.JID,
	bundle *prekey.Bundle,
	extraAttrs waBinary.Attrs,
	existingSessions map[string]bool,
) (*waBinary.Node, bool, error) {
	builder := session.NewBuilderFromSignal(cli.Store, to.SignalAddress(), pbSerializer)
	if bundle != nil {
		cli.Log.Debugf("Processing prekey bundle for %s", to)
		err := builder.ProcessBundle(ctx, bundle)
		if cli.AutoTrustIdentity && errors.Is(err, signalerror.ErrUntrustedIdentity) {
			cli.Log.Warnf("Got %v error while trying to process prekey bundle for %s, clearing stored identity and retrying", err, to)
			err = cli.clearUntrustedIdentity(ctx, to)
			if err != nil {
				return nil, false, fmt.Errorf("failed to clear untrusted identity: %w", err)
			}
			err = builder.ProcessBundle(ctx, bundle)
		}
		if err != nil {
			return nil, false, fmt.Errorf("failed to process prekey bundle: %w", err)
		}
	} else {
		sessionExists, checked := existingSessions[to.SignalAddress().String()]
		if !checked {
			var err error
			sessionExists, err = cli.Store.ContainsSession(ctx, to.SignalAddress())
			if err != nil {
				return nil, false, err
			}
		}
		if !sessionExists {
			return nil, false, fmt.Errorf("%w with %s", ErrNoSession, to.SignalAddress().String())
		}
	}
	cipher := session.NewCipher(builder, to.SignalAddress())
	ciphertext, err := cipher.Encrypt(ctx, padMessage(plaintext))
	if err != nil {
		return nil, false, fmt.Errorf("cipher encryption failed: %w", err)
	}

	encAttrs := waBinary.Attrs{
		"v":    "2",
		"type": "msg",
	}
	if ciphertext.Type() == protocol.PREKEY_TYPE {
		encAttrs["type"] = "pkmsg"
	}
	maps.Copy(encAttrs, extraAttrs)

	includeDeviceIdentity := encAttrs["type"] == "pkmsg" && cli.MessengerConfig == nil
	return &waBinary.Node{
		Tag:     "enc",
		Attrs:   encAttrs,
		Content: ciphertext.Serialize(),
	}, includeDeviceIdentity, nil
}

// isViewOnceMedia reports whether a message is a photo, video or audio sent
// view once: inside a view-once wrapper, or with the media's own flag set.
func isViewOnceMedia(msg *waE2E.Message) bool {
	wrapped := false
	for _, wrapper := range []*waE2E.FutureProofMessage{msg.GetViewOnceMessage(), msg.GetViewOnceMessageV2(), msg.GetViewOnceMessageV2Extension()} {
		if wrapper.GetMessage() != nil {
			msg, wrapped = wrapper.GetMessage(), true
			break
		}
	}
	switch {
	case msg.GetImageMessage() != nil:
		return wrapped || msg.GetImageMessage().GetViewOnce()
	case msg.GetVideoMessage() != nil:
		return wrapped || msg.GetVideoMessage().GetViewOnce()
	case msg.GetAudioMessage() != nil:
		return wrapped || msg.GetAudioMessage().GetViewOnce()
	case msg.GetPtvMessage() != nil:
		return wrapped || msg.GetPtvMessage().GetViewOnce()
	}
	return false
}
