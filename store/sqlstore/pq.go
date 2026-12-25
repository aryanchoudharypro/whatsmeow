package sqlstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.mau.fi/util/dbutil"

	"go.mau.fi/whatsmeow/pqsignal"
)

const createPQSessionsTableQuery = `
CREATE TABLE IF NOT EXISTS whatsmeow_fork_pq_sessions (
	our_jid  TEXT,
	their_id TEXT,
	session  bytea NOT NULL,

	PRIMARY KEY (our_jid, their_id),
	FOREIGN KEY (our_jid) REFERENCES whatsmeow_device(jid) ON DELETE CASCADE ON UPDATE CASCADE
)`

const createKyberPreKeysTableQuery = `
CREATE TABLE IF NOT EXISTS whatsmeow_fork_kyber_pre_keys (
	our_jid     TEXT,
	key_id      INTEGER,
	seed        bytea   NOT NULL,
	signature   bytea   NOT NULL,
	last_resort BOOLEAN NOT NULL,
	uploaded    BOOLEAN NOT NULL,
	created_at  BIGINT  NOT NULL,

	PRIMARY KEY (our_jid, key_id),
	FOREIGN KEY (our_jid) REFERENCES whatsmeow_device(jid) ON DELETE CASCADE ON UPDATE CASCADE
)`

const (
	getPQSessionQuery          = `SELECT session FROM whatsmeow_fork_pq_sessions WHERE our_jid=$1 AND their_id=$2`
	getExistingPQSessionsQuery = `SELECT their_id FROM whatsmeow_fork_pq_sessions WHERE our_jid=$1 AND their_id IN (%s)`
	putPQSessionQuery          = `
		INSERT INTO whatsmeow_fork_pq_sessions (our_jid, their_id, session) VALUES ($1, $2, $3)
		ON CONFLICT (our_jid, their_id) DO UPDATE SET session=excluded.session
	`
	deletePQSessionQuery     = `DELETE FROM whatsmeow_fork_pq_sessions WHERE our_jid=$1 AND their_id=$2`
	deleteAllPQSessionsQuery = `DELETE FROM whatsmeow_fork_pq_sessions WHERE our_jid=$1 AND their_id LIKE $2`

	// IDs wrap around, so a key can take over the ID of an ancient one.
	putKyberPreKeyQuery = `
		INSERT INTO whatsmeow_fork_kyber_pre_keys (our_jid, key_id, seed, signature, last_resort, uploaded, created_at)
		VALUES ($1, $2, $3, $4, $5, false, $6)
		ON CONFLICT (our_jid, key_id) DO UPDATE
			SET seed=excluded.seed, signature=excluded.signature, last_resort=excluded.last_resort,
			    uploaded=false, created_at=excluded.created_at
	`
	getKyberPreKeyQuery           = `SELECT key_id, seed, signature, last_resort FROM whatsmeow_fork_kyber_pre_keys WHERE our_jid=$1 AND key_id=$2`
	getLatestKyberLastResortQuery = `
		SELECT key_id, seed, signature, last_resort FROM whatsmeow_fork_kyber_pre_keys
		WHERE our_jid=$1 AND last_resort=true AND uploaded=true
		ORDER BY created_at DESC LIMIT 1
	`
	markKyberPreKeyUploadedQuery = `UPDATE whatsmeow_fork_kyber_pre_keys SET uploaded=true WHERE our_jid=$1 AND key_id=$2`
	deleteKyberPreKeyQuery       = `DELETE FROM whatsmeow_fork_kyber_pre_keys WHERE our_jid=$1 AND key_id=$2`
	deleteOldKyberPreKeysQuery   = `DELETE FROM whatsmeow_fork_kyber_pre_keys WHERE our_jid=$1 AND created_at<$2`
)

func (s *SQLStore) GetPQSession(ctx context.Context, address string) (session []byte, err error) {
	err = s.db.QueryRow(ctx, getPQSessionQuery, s.JID, address).Scan(&session)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return
}

func (s *SQLStore) GetExistingPQSessions(ctx context.Context, addresses []string) (map[string]bool, error) {
	if len(addresses) == 0 {
		return nil, nil
	}
	args := make([]any, len(addresses)+1)
	placeholders := make([]string, len(addresses))
	args[0] = s.JID
	for i, addr := range addresses {
		args[i+1] = addr
		placeholders[i] = fmt.Sprintf("$%d", i+2)
	}
	rows, err := s.db.Query(ctx, fmt.Sprintf(getExistingPQSessionsQuery, strings.Join(placeholders, ",")), args...)
	found := make(map[string]bool)
	err = dbutil.NewRowIterWithError(rows, dbutil.ScanSingleColumn[string], err).Iter(func(addr string) (bool, error) {
		found[addr] = true
		return true, nil
	})
	return found, err
}

func (s *SQLStore) PutPQSession(ctx context.Context, address string, session []byte) error {
	_, err := s.db.Exec(ctx, putPQSessionQuery, s.JID, address, session)
	return err
}

func (s *SQLStore) DeletePQSession(ctx context.Context, address string) error {
	_, err := s.db.Exec(ctx, deletePQSessionQuery, s.JID, address)
	return err
}

func (s *SQLStore) DeleteAllPQSessions(ctx context.Context, user string) error {
	_, err := s.db.Exec(ctx, deleteAllPQSessionsQuery, s.JID, user+":%")
	return err
}

func (s *SQLStore) PutKyberPreKeys(ctx context.Context, keys []*pqsignal.PreKey) error {
	now := time.Now().UnixMilli()
	return s.db.DoTxn(ctx, nil, func(ctx context.Context) error {
		for _, key := range keys {
			_, err := s.db.Exec(ctx, putKyberPreKeyQuery, s.JID, key.ID, key.Seed[:], key.Signature[:], key.LastResort, now)
			if err != nil {
				return err
			}
		}
		return nil
	})
}

func scanKyberPreKey(row dbutil.Scannable) (*pqsignal.PreKey, error) {
	var key pqsignal.PreKey
	var seed, signature []byte
	err := row.Scan(&key.ID, &seed, &signature, &key.LastResort)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	} else if err != nil {
		return nil, err
	} else if len(seed) != len(key.Seed) || len(signature) != len(key.Signature) {
		return nil, ErrInvalidLength
	}
	copy(key.Seed[:], seed)
	copy(key.Signature[:], signature)
	return &key, nil
}

func (s *SQLStore) GetKyberPreKey(ctx context.Context, id uint32) (*pqsignal.PreKey, error) {
	return scanKyberPreKey(s.db.QueryRow(ctx, getKyberPreKeyQuery, s.JID, id))
}

func (s *SQLStore) GetLatestKyberLastResort(ctx context.Context) (*pqsignal.PreKey, error) {
	return scanKyberPreKey(s.db.QueryRow(ctx, getLatestKyberLastResortQuery, s.JID))
}

func (s *SQLStore) forKyberPreKeys(ctx context.Context, query string, ids []uint32) error {
	return s.db.DoTxn(ctx, nil, func(ctx context.Context) error {
		for _, id := range ids {
			if _, err := s.db.Exec(ctx, query, s.JID, id); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *SQLStore) MarkKyberPreKeysUploaded(ctx context.Context, ids []uint32) error {
	return s.forKyberPreKeys(ctx, markKyberPreKeyUploadedQuery, ids)
}

func (s *SQLStore) DeleteKyberPreKeys(ctx context.Context, ids []uint32) error {
	return s.forKyberPreKeys(ctx, deleteKyberPreKeyQuery, ids)
}

func (s *SQLStore) DeleteOldKyberPreKeys(ctx context.Context, before time.Time) error {
	_, err := s.db.Exec(ctx, deleteOldKyberPreKeysQuery, s.JID, before.UnixMilli())
	return err
}
