package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/mistakeknot/intermute/internal/core"
	"github.com/mistakeknot/intermute/internal/storage"
)

// The first statement claims a recipient key under SQLite's writer lock.
// A matching replay returns before any event, index or notification is emitted.
// The metadata digest binds all recipient lists, so partial overlaps conflict
// and disjoint lists can independently use the same key.
func (s *Store) AppendKeyedMessage(ctx context.Context, msg core.Message, key string) (storage.MessageReceipt, error) {
	var receipt storage.MessageReceipt
	if msg.ID == "" {
		msg.ID = uuid.NewString()
	}
	recipients := slices.Concat(msg.To, msg.CC, msg.BCC)
	if len(recipients) == 0 || key == "" || core.TransportOrDefault(msg.Transport) != core.TransportAsync {
		return receipt, errors.New("invalid keyed message")
	}
	bodyHash := sha256.Sum256([]byte(msg.Body))
	// Use an explicit, stable set of fields. Server IDs and timestamps change on retry.
	metadata, err := json.Marshal(struct {
		To, CC, BCC                          []string
		ThreadID, Subject, Topic, Importance string
		AckRequired                          bool
	}{msg.To, msg.CC, msg.BCC, msg.ThreadID, msg.Subject, msg.Topic, msg.Importance, msg.AckRequired})
	if err != nil {
		return receipt, err
	}
	metaHash := sha256.Sum256(metadata)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return receipt, err
	}
	defer tx.Rollback()
	for i, recipient := range recipients {
		res, err := tx.Exec(`INSERT INTO message_requests
			(project, sender, recipient, request_key, body_sha256, metadata_sha256, message_id, cursor)
			VALUES (?, ?, ?, ?, ?, ?, ?, 0) ON CONFLICT DO NOTHING`,
			msg.Project, msg.From, recipient, key, bodyHash[:], metaHash[:], msg.ID)
		if err != nil {
			return receipt, fmt.Errorf("claim message request: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return receipt, err
		}
		if n != 0 {
			continue
		}
		if i != 0 {
			return receipt, core.ErrMessageConflict
		}
		err = tx.QueryRow(`SELECT message_id,cursor FROM message_requests
			WHERE project=? AND sender=? AND recipient=? AND request_key=?
			AND body_sha256=? AND metadata_sha256=?`,
			msg.Project, msg.From, recipient, key, bodyHash[:], metaHash[:]).Scan(&receipt.MessageID, &receipt.Cursor)
		if errors.Is(err, sql.ErrNoRows) {
			return receipt, core.ErrMessageConflict
		}
		if err != nil {
			return receipt, err
		}
		receipt.Replay = true
		return receipt, nil
	}
	cursor, err := s.appendEventTx(tx, core.Event{Project: msg.Project, Type: core.EventMessageCreated, Message: msg})
	if err != nil {
		return receipt, err
	}
	if _, err := tx.Exec(`UPDATE message_requests SET cursor=? WHERE project=? AND message_id=?`, cursor, msg.Project, msg.ID); err != nil {
		return receipt, fmt.Errorf("record message cursor: %w", err)
	}
	return storage.MessageReceipt{MessageID: msg.ID, Cursor: cursor}, tx.Commit()
}

func (r *ResilientStore) AppendKeyedMessage(ctx context.Context, msg core.Message, key string) (storage.MessageReceipt, error) {
	var result storage.MessageReceipt
	err := r.messageWrite(func() error {
		var err error
		result, err = r.inner.AppendKeyedMessage(ctx, msg, key)
		return err
	})
	return result, err
}

// Application-level refusals are healthy database responses.
func (r *ResilientStore) messageWrite(write func() error) error {
	var refused error
	err := r.cb.Execute(func() error {
		err := RetryOnDBLock(write)
		if errors.Is(err, core.ErrNotRecipient) || errors.Is(err, core.ErrMessageConflict) {
			refused = err
			return nil
		}
		return err
	})
	if err != nil {
		return err
	}
	return refused
}
