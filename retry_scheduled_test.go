package whatsmeow

import (
	"testing"

	"google.golang.org/protobuf/proto"

	"go.mau.fi/whatsmeow/proto/waE2E"
)

func TestParseRecentScheduledMessage(t *testing.T) {
	buf, err := proto.Marshal(&waE2E.Message{ConditionalRevealMessage: &waE2E.ConditionalRevealMessage{RevealKeyID: proto.String("k")}})
	if err != nil {
		t.Fatal(err)
	}
	rm, err := parseRecentMessage(recentScheduledFormatPrefix+"media:image", buf)
	if err != nil {
		t.Fatal(err)
	}
	if rm.scheduledType != "media" || rm.scheduledMediaType != "image" || rm.wa.GetConditionalRevealMessage().GetRevealKeyID() != "k" {
		t.Fatalf("unexpected %q %q %v", rm.scheduledType, rm.scheduledMediaType, rm.wa)
	}
	rm, err = parseRecentMessage(recentScheduledFormatPrefix+"text:", buf)
	if err != nil || rm.scheduledType != "text" || rm.scheduledMediaType != "" {
		t.Fatalf("text: %v %q %q", err, rm.scheduledType, rm.scheduledMediaType)
	}
	rm, err = parseRecentMessage("wa", buf)
	if err != nil || rm.scheduledType != "" {
		t.Fatalf("plain: %v %q", err, rm.scheduledType)
	}
}
