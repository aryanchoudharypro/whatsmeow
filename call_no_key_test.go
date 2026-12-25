package whatsmeow

import (
	"context"
	"testing"
	"time"

	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func TestOnCallOfferWithoutKeyIsMissed(t *testing.T) {
	for _, queued := range []time.Duration{0, 2 * time.Minute} {
		cli, log, captured := routerTestClient()
		meta := routerCallMeta()
		meta.Queued = queued
		offer := waBinary.Node{Tag: "offer", Attrs: waBinary.Attrs{"call-id": meta.CallID, "call-creator": meta.CallCreator}}
		cli.onCallOffer(context.Background(), &offer, meta, types.CallRemoteMeta{})

		if cli.getCall(meta.CallID) != nil {
			t.Fatalf("queued %s: offer without a key registered call state", queued)
		}
		offers := captured.filter(isCallOffer)
		if len(offers) != 1 || !offers[0].(*events.CallOffer).NoKey {
			t.Fatalf("queued %s: want one CallOffer marked NoKey, got %v", queued, offers)
		}
		if tried := log.hasWarn("Failed to decline call"); tried != (queued == 0) {
			t.Fatalf("queued %s: decline attempted = %t", queued, tried)
		}
	}
}

func TestDeferredAcceptMetadataFollowsOffer(t *testing.T) {
	meta := routerCallMeta()
	for _, offered := range []bool{true, false} {
		accept := buildDeferredCallAccept(&callState{to: meta.From, offerMetadata: offered, abtestBuckets: "164285"}, meta, false)
		child := accept.GetChildByTag("accept")
		metadata, ok := child.GetOptionalChildByTag("metadata")
		if ok != offered {
			t.Fatalf("offer metadata %t: accept metadata %t", offered, ok)
		}
		if ok && metadata.Attrs["peer_abtest_bucket_id_list"] != "164285" {
			t.Fatalf("metadata = %v", metadata.Attrs)
		}
	}
}
