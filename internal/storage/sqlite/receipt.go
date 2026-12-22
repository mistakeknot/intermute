package sqlite

import (
	"bytes"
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

type requestIdentity struct {
	project, sender, key string
	recipients           []string
	bodyHash, metaHash   [sha256.Size]byte
}

func identifyRequest(msg core.Message, key string) (requestIdentity, error) {
	distinct := msg.DistinctRecipients()
	recipients := slices.Concat(distinct.To, distinct.CC, distinct.BCC)
	if len(recipients) == 0 || key == "" || core.TransportOrDefault(msg.Transport) != core.TransportAsync {
		return requestIdentity{}, errors.New("invalid keyed message")
	}
	// Use an explicit, stable set of fields. Server IDs and timestamps change on retry.
	metadata, err := json.Marshal(struct {
		To, CC, BCC                          []string
		ThreadID, Subject, Topic, Importance string
		AckRequired                          bool
	}{msg.To, msg.CC, msg.BCC, msg.ThreadID, msg.Subject, msg.Topic, msg.Importance, msg.AckRequired})
	if err != nil {
		return requestIdentity{}, err
	}
	return requestIdentity{project: msg.Project, sender: msg.From, key: key, recipients: recipients, bodyHash: sha256.Sum256([]byte(msg.Body)), metaHash: sha256.Sum256(metadata)}, nil
}

func (s *Store) LookupMessageReceipt(ctx context.Context, requested core.Message, key string) (storage.MessageReceipt, error) {
	id, err := identifyRequest(requested, key)
	if err != nil {
		return storage.MessageReceipt{}, err
	}
	return id.lookup(ctx, s.db)
}

// Any overlap is enough to detect a conflict. A matching digest covers the
// complete requested lists, including recipients denied on the first send.
func (id requestIdentity) lookup(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) (storage.MessageReceipt, error) {
	var receipt storage.MessageReceipt
	recipients, err := json.Marshal(id.recipients)
	if err != nil {
		return receipt, err
	}
	var bodyHash, metaHash, to, cc, bcc []byte
	err = db.QueryRowContext(ctx, `SELECT r.message_id, r.cursor, r.body_sha256, r.metadata_sha256,
			m.to_json, m.cc_json, m.bcc_json
		FROM message_requests r JOIN messages m ON m.project=r.project AND m.message_id=r.message_id
		WHERE r.project=? AND r.sender=? AND r.request_key=?
		  AND r.recipient IN (SELECT value FROM json_each(?)) LIMIT 1`,
		id.project, id.sender, id.key, string(recipients)).Scan(
		&receipt.MessageID, &receipt.Cursor, &bodyHash, &metaHash, &to, &cc, &bcc)
	if errors.Is(err, sql.ErrNoRows) {
		return receipt, nil
	}
	if err != nil {
		return receipt, err
	}
	if !bytes.Equal(bodyHash, id.bodyHash[:]) || !bytes.Equal(metaHash, id.metaHash[:]) {
		return storage.MessageReceipt{}, core.ErrMessageConflict
	}
	allowed := make(map[string]bool)
	for i, data := range [][]byte{to, cc, bcc} {
		var ids []string
		if err := json.Unmarshal(data, &ids); err != nil {
			return receipt, err
		}
		if i == 0 {
			receipt.To = ids
		}
		for _, recipient := range ids {
			allowed[recipient] = true
		}
	}
	for _, recipient := range id.recipients {
		if !allowed[recipient] {
			receipt.Denied = append(receipt.Denied, recipient)
		}
	}
	receipt.Replay = true
	return receipt, nil
}

func (s *Store) AppendKeyedMessage(ctx context.Context, msg core.Message, key string) (storage.MessageReceipt, error) {
	return s.CommitKeyedMessage(ctx, msg, msg.DistinctRecipients(), key)
}

// Claim requested recipients under the writer lock. A concurrent winner
// between the initial lookup and this transaction is handled here too.
func (s *Store) CommitKeyedMessage(ctx context.Context, requested, msg core.Message, key string) (storage.MessageReceipt, error) {
	var receipt storage.MessageReceipt
	id, err := identifyRequest(requested, key)
	if err != nil {
		return receipt, err
	}
	if msg.ID == "" {
		msg.ID = uuid.NewString()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return receipt, err
	}
	defer tx.Rollback()
	for i, recipient := range id.recipients {
		res, err := tx.Exec(`INSERT INTO message_requests
			(project, sender, recipient, request_key, body_sha256, metadata_sha256, message_id, cursor)
			VALUES (?, ?, ?, ?, ?, ?, ?, 0) ON CONFLICT DO NOTHING`,
			id.project, id.sender, recipient, key, id.bodyHash[:], id.metaHash[:], msg.ID)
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
		return id.lookup(ctx, tx)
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

func (r *ResilientStore) LookupMessageReceipt(ctx context.Context, requested core.Message, key string) (storage.MessageReceipt, error) {
	var result storage.MessageReceipt
	err := r.messageOperation(func() error {
		var err error
		result, err = r.inner.LookupMessageReceipt(ctx, requested, key)
		return err
	})
	return result, err
}

func (r *ResilientStore) CommitKeyedMessage(ctx context.Context, requested, msg core.Message, key string) (storage.MessageReceipt, error) {
	var result storage.MessageReceipt
	err := r.messageOperation(func() error {
		var err error
		result, err = r.inner.CommitKeyedMessage(ctx, requested, msg, key)
		return err
	})
	return result, err
}

// Application-level refusals are healthy database responses.
func (r *ResilientStore) messageOperation(operation func() error) error {
	var refused error
	err := r.cb.Execute(func() error {
		err := RetryOnDBLock(operation)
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
