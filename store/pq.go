package store

import (
	"context"
	"time"

	"go.mau.fi/whatsmeow/pqsignal"
)

// PQStore keeps the post-quantum sessions and Kyber prekeys (see package
// pqsignal). A device can have a session here next to the classic one in the
// SessionStore, under the same address. DeleteSession and DeleteAllSessions of
// the SessionStore delete both.
type PQStore interface {
	// GetPQSession returns nil when there's no session.
	GetPQSession(ctx context.Context, address string) ([]byte, error)
	// GetExistingPQSessions returns which of the addresses have a session.
	GetExistingPQSessions(ctx context.Context, addresses []string) (map[string]bool, error)
	PutPQSession(ctx context.Context, address string, session []byte) error
	DeletePQSession(ctx context.Context, address string) error
	DeleteAllPQSessions(ctx context.Context, user string) error

	PutKyberPreKeys(ctx context.Context, keys []*pqsignal.PreKey) error
	// GetKyberPreKey returns nil when there's no such key.
	GetKyberPreKey(ctx context.Context, id uint32) (*pqsignal.PreKey, error)
	// GetLatestKyberLastResort returns the newest last-resort key that the
	// server has, or nil.
	GetLatestKyberLastResort(ctx context.Context) (*pqsignal.PreKey, error)
	MarkKyberPreKeysUploaded(ctx context.Context, ids []uint32) error
	DeleteKyberPreKeys(ctx context.Context, ids []uint32) error
	DeleteOldKyberPreKeys(ctx context.Context, before time.Time) error
}
