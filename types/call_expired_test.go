package types

import (
	"testing"
	"time"
)

func TestOfferExpired(t *testing.T) {
	cases := []struct {
		queued time.Duration
		group  bool
		want   bool
	}{
		{0, false, false},
		{29 * time.Second, false, false},
		{30 * time.Second, false, true},
		{29 * time.Second, true, false},
		{30 * time.Second, true, true},
		{1_765_000_000 * time.Second, false, false},
	}
	for _, tc := range cases {
		if got := (BasicCallMeta{Queued: tc.queued}).OfferExpired(tc.group); got != tc.want {
			t.Errorf("queued %s group %v: got %v, want %v", tc.queued, tc.group, got, tc.want)
		}
	}
}
