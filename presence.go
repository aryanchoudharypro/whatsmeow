// Copyright (c) 2021 Tulir Asokan
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package whatsmeow

import (
	"context"
	"fmt"
	"slices"
	"time"

	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// Server feature flags for showing how many group members are online, by
// config code, as WA Web's WAWebABPropsConfigs names them.
const (
	ABPropWebSmallGroupPresenceEnabled = 29280 // wa_web_small_group_presence_enabled (default false)
	ABPropWebLargeGroupPresenceEnabled = 29279 // wa_web_large_group_presence_enabled (default false)
)

func (cli *Client) handleChatState(ctx context.Context, node *waBinary.Node) {
	source, err := cli.parseMessageSource(node, true)
	if err != nil {
		cli.Log.Warnf("Failed to parse chat state update: %v", err)
	} else if len(node.GetChildren()) != 1 {
		cli.Log.Warnf("Failed to parse chat state update: unexpected number of children in element (%d)", len(node.GetChildren()))
	} else {
		child := node.GetChildren()[0]
		presence := types.ChatPresence(child.Tag)
		if presence != types.ChatPresenceComposing && presence != types.ChatPresencePaused {
			cli.Log.Warnf("Unrecognized chat presence state %s", child.Tag)
		}
		media := types.ChatPresenceMedia(child.AttrGetter().OptionalString("media"))
		cli.dispatchEvent(&events.ChatPresence{
			MessageSource: source,
			State:         presence,
			Media:         media,
		})
	}
}

func (cli *Client) handlePresence(ctx context.Context, node *waBinary.Node) {
	var evt events.Presence
	ag := node.AttrGetter()
	evt.From = ag.JID("from")
	presenceType := ag.OptionalString("type")
	if presenceType == "unavailable" {
		evt.Unavailable = true
	} else if presenceType != "" {
		cli.Log.Debugf("Unrecognized presence type '%s' in presence event from %s", presenceType, evt.From)
	}
	if evt.From.Server == types.GroupServer {
		evt.GroupOnlineCount = ag.OptionalInt("count")
	}
	lastSeen := ag.OptionalString("last")
	if lastSeen != "" && lastSeen != "deny" {
		evt.LastSeen = ag.UnixTime("last")
	}
	if !ag.OK() {
		cli.Log.Warnf("Error parsing presence event: %+v", ag.Errors)
	} else {
		cli.dispatchEvent(&evt)
	}
}

// SendPresence updates the user's presence status on WhatsApp.
//
// You should call this at least once after connecting so that the server has your pushname.
// Otherwise, other users will see "-" as the name.
func (cli *Client) SendPresence(ctx context.Context, state types.Presence) error {
	if cli == nil {
		return ErrClientIsNil
	} else if len(cli.Store.PushName) == 0 && cli.MessengerConfig == nil {
		return ErrNoPushName
	}
	if state == types.PresenceAvailable {
		go cli.sendUnifiedSession(false)
		cli.sendActiveReceipts.CompareAndSwap(0, 1)
	} else {
		cli.sendActiveReceipts.CompareAndSwap(1, 0)
	}
	attrs := waBinary.Attrs{
		"type": string(state),
	}
	// PushName not set when using WhatsApp for Messenger E2EE
	if cli.MessengerConfig == nil {
		attrs["name"] = cli.Store.PushName
	}
	return cli.sendNode(ctx, waBinary.Node{
		Tag:   "presence",
		Attrs: attrs,
	})
}

// SubscribePresence asks the WhatsApp servers to send presence updates of a specific user to this client.
//
// After subscribing to this event, you should start receiving *events.Presence for that user in normal event handlers.
//
// Also, it seems that the WhatsApp servers require you to be online to receive presence status from other users,
// so you should mark yourself as online before trying to use this function:
//
//	cli.SendPresence(types.PresenceAvailable)
func (cli *Client) SubscribePresence(ctx context.Context, jid types.JID) error {
	if cli == nil {
		return ErrClientIsNil
	}
	privacyToken, err := cli.ensureTCToken(ctx, jid)
	if err != nil {
		return fmt.Errorf("failed to get privacy token: %w", err)
	} else if privacyToken == nil {
		if cli.ErrorOnSubscribePresenceWithoutToken {
			return fmt.Errorf("%w for %v", ErrNoPrivacyToken, jid.ToNonAD())
		} else {
			cli.Log.Debugf("Trying to subscribe to presence of %s without privacy token", jid)
		}
	}
	req := waBinary.Node{
		Tag: "presence",
		Attrs: waBinary.Attrs{
			"type": "subscribe",
			"to":   jid,
		},
	}
	if privacyToken != nil {
		req.Content = []waBinary.Node{{
			Tag:     "tctoken",
			Content: privacyToken,
		}}
	}
	if err = cli.sendNode(ctx, req); err != nil {
		return err
	}
	cli.trackPresenceSubscription(jid, true)
	return nil
}

// SubscribeGroupPresence asks the server how many members of a group are
// online, like WA Web does for groups of 9 to 1024 members while the group is
// open (WAWebGroupPresencePoller, resent every 30 seconds). The answer arrives
// as an events.Presence from the group JID with GroupOnlineCount set. It is not
// renewed on reconnect.
func (cli *Client) SubscribeGroupPresence(ctx context.Context, group types.JID) error {
	if cli == nil {
		return ErrClientIsNil
	}
	return cli.sendNode(ctx, waBinary.Node{
		Tag: "presence",
		Attrs: waBinary.Attrs{
			"type": "subscribe",
			"to":   group.ToNonAD(),
		},
	})
}

// UnsubscribePresence stops presence updates for the given user, and stops
// them being renewed on reconnect.
func (cli *Client) UnsubscribePresence(ctx context.Context, jid types.JID) error {
	if cli == nil {
		return ErrClientIsNil
	}
	cli.trackPresenceSubscription(jid, false)
	return cli.sendNode(ctx, waBinary.Node{
		Tag: "presence",
		Attrs: waBinary.Attrs{
			"type": "unsubscribe",
			"to":   jid,
		},
	})
}

// The server forgets presence subscriptions whenever the connection drops, so
// subscriptions are remembered and the most recent ones renewed after each
// reconnect - without that, presence and typing updates silently stopped after
// the first network blip. Ported from whatsapp-rust's presence subscription
// tracking.
func (cli *Client) trackPresenceSubscription(jid types.JID, subscribed bool) {
	jid = jid.ToNonAD()
	cli.presenceSubsLock.Lock()
	defer cli.presenceSubsLock.Unlock()
	if subscribed {
		if cli.presenceSubs == nil {
			cli.presenceSubs = make(map[types.JID]time.Time)
		}
		cli.presenceSubs[jid] = time.Now()
	} else {
		delete(cli.presenceSubs, jid)
	}
}

func (cli *Client) isPresenceSubscriptionTracked(jid types.JID) bool {
	cli.presenceSubsLock.Lock()
	defer cli.presenceSubsLock.Unlock()
	_, ok := cli.presenceSubs[jid.ToNonAD()]
	return ok
}

// PresenceResubscribeLimit is how many of the most recently subscribed
// contacts get their presence subscription renewed after a reconnect. WA Web
// renews none on its own - it subscribes again only when a chat is looked at -
// so renewing every contact ever opened in one burst on each reconnect looks
// nothing like it. Older subscriptions are forgotten; subscribe again when the
// chat is opened.
const PresenceResubscribeLimit = 3

// presenceResubscribeGap spaces the renewals out.
const presenceResubscribeGap = 500 * time.Millisecond

// resubscribePresences renews the most recent presence subscriptions on a
// fresh connection and forgets the rest.
func (cli *Client) resubscribePresences(ctx context.Context) {
	cli.presenceSubsLock.Lock()
	jids := make([]types.JID, 0, len(cli.presenceSubs))
	for jid := range cli.presenceSubs {
		jids = append(jids, jid)
	}
	slices.SortFunc(jids, func(a, b types.JID) int {
		return cli.presenceSubs[b].Compare(cli.presenceSubs[a])
	})
	if len(jids) > PresenceResubscribeLimit {
		for _, jid := range jids[PresenceResubscribeLimit:] {
			delete(cli.presenceSubs, jid)
		}
		jids = jids[:PresenceResubscribeLimit]
	}
	cli.presenceSubsLock.Unlock()
	if len(jids) == 0 {
		return
	}
	cli.Log.Debugf("Re-subscribing to presence of %d users", len(jids))
	for i, jid := range jids {
		if i > 0 {
			select {
			case <-time.After(presenceResubscribeGap):
			case <-ctx.Done():
				return
			}
		}
		if !cli.IsConnected() {
			return
		}
		// An unsubscribe that landed mid-walk must not be undone.
		if !cli.isPresenceSubscriptionTracked(jid) {
			continue
		}
		if err := cli.SubscribePresence(ctx, jid); err != nil {
			cli.Log.Debugf("Failed to re-subscribe to presence of %s: %v", jid, err)
		}
	}
}

// SendChatPresence updates the user's typing status in a specific chat.
//
// The media parameter can be set to indicate the user is recording media (like a voice message) rather than typing a text message.
func (cli *Client) SendChatPresence(ctx context.Context, jid types.JID, state types.ChatPresence, media types.ChatPresenceMedia) error {
	content := []waBinary.Node{{Tag: string(state)}}
	if state == types.ChatPresenceComposing && len(media) > 0 {
		content[0].Attrs = waBinary.Attrs{
			"media": string(media),
		}
	}
	return cli.sendNode(ctx, waBinary.Node{
		Tag: "chatstate",
		Attrs: waBinary.Attrs{
			"to": jid,
		},
		Content: content,
	})
}
