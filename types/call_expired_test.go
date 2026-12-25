package types

import (
	"testing"
	"time"
)

func TestOfferExpired(t *testing.T) {
	cases := []struct {
		meta  BasicCallMeta
		group bool
		want  bool
	}{
		{BasicCallMeta{}, false, false},
		{BasicCallMeta{Queued: 40 * time.Second}, false, false},
		{BasicCallMeta{Queued: 89 * time.Second}, false, false},
		{BasicCallMeta{Queued: 90 * time.Second}, false, true},
		{BasicCallMeta{Queued: 44 * time.Second}, true, false},
		{BasicCallMeta{Queued: 45 * time.Second}, true, true},
		{BasicCallMeta{Queued: 1_765_000_000 * time.Second}, false, false},
		{BasicCallMeta{Queued: 40 * time.Second, Offline: true, Timestamp: time.Now().Add(-time.Hour)}, false, false},
		{BasicCallMeta{Queued: 242 * time.Second, Offline: true}, false, true},
		{BasicCallMeta{Offline: true, Timestamp: time.Now().Add(-time.Hour)}, false, true},
		{BasicCallMeta{Offline: true, Timestamp: time.Now()}, false, false},
		{BasicCallMeta{Timestamp: time.Now().Add(-time.Hour)}, false, false},
	}
	for i, tc := range cases {
		if got := tc.meta.OfferExpired(tc.group); got != tc.want {
			t.Errorf("case %d group %v: got %v, want %v", i, tc.group, got, tc.want)
		}
	}
}
