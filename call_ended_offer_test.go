package whatsmeow

import (
	"context"
	"testing"

	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func endedGroupOffer(creator, peer, self types.JID, hint bool) waBinary.Node {
	content := []waBinary.Node{{
		Tag: "group_info",
		Attrs: waBinary.Attrs{
			"call-id": "ENDED-GROUP-CALL", "call-creator": creator,
			"transaction-id": "9", "media": "audio", "connected-limit": "32",
		},
		Content: []waBinary.Node{
			groupInviteAcceptRouterParticipant(creator.ToNonAD(), creator, "connected", "web", true),
			groupInviteAcceptRouterParticipant(peer.ToNonAD(), peer, "connected", "iphone", true),
			groupInviteAcceptRouterParticipant(self.ToNonAD(), self, "outgoing", "", false),
		},
	}}
	if hint {
		content = append(content, waBinary.Node{Tag: "terminate_hint", Attrs: waBinary.Attrs{"reason": "group_call_ended", "transaction-id": "9"}})
	}
	return waBinary.Node{
		Tag:     "offer",
		Attrs:   waBinary.Attrs{"call-id": "ENDED-GROUP-CALL", "call-creator": creator, "is_call_ended": "1"},
		Content: content,
	}
}

func TestOnCallOfferPassesEndedGroupOfferWithTerminateHint(t *testing.T) {
	self := mustGroupInviteAcceptRouterJID(t, "300003:14@lid")
	creator := mustGroupInviteAcceptRouterJID(t, "100001:1@lid")
	peer := mustGroupInviteAcceptRouterJID(t, "200002@lid")
	for _, hint := range []bool{true, false} {
		cli, _, captured := routerTestClient()
		cli.Store = &store.Device{LID: self}
		offer := endedGroupOffer(creator, peer, self, hint)
		meta := types.BasicCallMeta{From: creator, CallCreator: creator, CallID: "ENDED-GROUP-CALL"}
		cli.onCallOffer(context.Background(), &offer, meta, types.CallRemoteMeta{})

		if cs := cli.getCall(meta.CallID); cs != nil {
			t.Fatalf("hint=%t: ended offer registered call state", hint)
		}
		offers := captured.filter(isCallOffer)
		if !hint {
			if len(offers) != 0 {
				t.Fatalf("ended offer without terminate_hint dispatched %d CallOffer events", len(offers))
			}
			continue
		}
		if len(offers) != 1 {
			t.Fatalf("CallOffer dispatch count = %d, want 1", len(offers))
		}
		got := offers[0].(*events.CallOffer)
		if !got.Ended || got.Group == nil || len(got.CallKey) != 0 {
			t.Fatalf("ended offer event = ended %t, group %v, key %d bytes", got.Ended, got.Group != nil, len(got.CallKey))
		}
	}
}
