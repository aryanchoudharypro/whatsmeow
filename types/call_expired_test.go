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
		{89 * time.Second, false, false},
		{90 * time.Second, false, true},
		{44 * time.Second, true, false},
		{45 * time.Second, true, true},
	}
	for _, tc := range cases {
		if got := (BasicCallMeta{Queued: tc.queued}).OfferExpired(tc.group); got != tc.want {
			t.Errorf("queued %s group %v: got %v, want %v", tc.queued, tc.group, got, tc.want)
		}
	}
}
