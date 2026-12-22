package sqlite

import (
	"context"
	"crypto/rand"
	"database/sql"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"github.com/google/uuid"
	"github.com/mistakeknot/intermute/internal/core"
	"github.com/mistakeknot/intermute/internal/glob"
	"github.com/mistakeknot/intermute/internal/storage"
)

//go:embed schema.sql
var schema string

const (
	// MaxReservationsPerAgent is the maximum number of active (unreleased, unexpired)
	// reservations a single agent can hold simultaneously.
	MaxReservationsPerAgent = 10

	// MaxReservationTTL is the maximum allowed TTL for a reservation.
	MaxReservationTTL = 24 * time.Hour

	// StalenessFocusThreshold is the maximum age for a stored focus state before
	// it is treated as unknown by GetAgentFocusState.
	StalenessFocusThreshold = 2 * time.Second
)

type Store struct {
	db     dbHandle
	bridge *CoordinationBridge
}

func New(path string) (*Store, error) {
	if path == "" {
		return nil, fmt.Errorf("db path required")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return nil, fmt.Errorf("create db dir: %w", err)
	}
	// busy_timeout is connection-local. Apply it on replacement connections too.
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	db, err := sql.Open("sqlite", path+sep+"_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}
	// Serialize writers. WAL lets readers coexist with a committing writer.
	db.SetMaxOpenConns(1)
	if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("enable WAL: %w", err)
	}
	if err := applySchema(db); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &Store{db: &queryLogger{inner: db}}, nil
}

// SetCoordinationBridge enables dual-write to Intercore's coordination_locks table.
// If not called, the bridge is nil and dual-write is silently skipped.
func (s *Store) SetCoordinationBridge(b *CoordinationBridge) {
	s.bridge = b
}

// Bridge returns the coordination bridge, or nil if not configured.
func (s *Store) Bridge() *CoordinationBridge {
	return s.bridge
}

func NewInMemory() (*Store, error) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}
	if err := applySchema(db); err != nil {
		return nil, err
	}
	return &Store{db: &queryLogger{inner: db}}, nil
}

func applySchema(db *sql.DB) error {
	if _, err := db.Exec(schema); err != nil {
		return fmt.Errorf("apply schema: %w", err)
	}
	if err := migrateMessages(db); err != nil {
		return err
	}
	if err := migrateInboxIndex(db); err != nil {
		return err
	}
	if err := migrateThreadIndex(db); err != nil {
		return err
	}
	if err := migrateMessagesMetadata(db); err != nil {
		return err
	}
	if err := migrateMessageTransport(db); err != nil {
		return err
	}
	if err := migrateMessageRecipientsInjectedAt(db); err != nil {
		return err
	}
	if !tableHasColumn(db, "message_recipients", "completed_at") {
		if _, err := db.Exec("ALTER TABLE message_recipients ADD COLUMN completed_at TEXT"); err != nil {
			return fmt.Errorf("migrate recipient completion: %w", err)
		}
	}
	if err := migrateDomainVersions(db); err != nil {
		return err
	}
	if err := migrateAgentSessionID(db); err != nil {
		return err
	}
	if err := migrateContactPolicy(db); err != nil {
		return err
	}
	if err := migrateAgentFocusState(db); err != nil {
		return err
	}
	if err := migrateTopicColumn(db); err != nil {
		return err
	}
	if err := migrateWindowIdentities(db); err != nil {
		return err
	}
	if err := migrateWindowTmuxTarget(db); err != nil {
		return err
	}
	if err := migrateAgentToken(db); err != nil {
		return err
	}
	if err := migratePendingPokes(db); err != nil {
		return err
	}
	if err := migrateConfigTable(db); err != nil {
		return err
	}
	return nil
}

func migrateTopicColumn(db *sql.DB) error {
	if !tableExists(db, "messages") {
		return nil
	}
	if !tableHasColumn(db, "messages", "topic") {
		if _, err := db.Exec(`ALTER TABLE messages ADD COLUMN topic TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("add topic column: %w", err)
		}
	}
	_, err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_messages_project_topic ON messages(project, topic)`)
	if err != nil {
		return fmt.Errorf("create topic index: %w", err)
	}
	return nil
}

func migrateAgentSessionID(db *sql.DB) error {
	if !tableExists(db, "agents") {
		return nil
	}
	_, err := db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_agents_session_id
		ON agents(session_id) WHERE session_id IS NOT NULL AND session_id != ''`)
	if err != nil {
		return fmt.Errorf("create session_id index: %w", err)
	}
	return nil
}

func migrateContactPolicy(db *sql.DB) error {
	if !tableExists(db, "agents") {
		return nil
	}
	if !tableHasColumn(db, "agents", "contact_policy") {
		if _, err := db.Exec(`ALTER TABLE agents ADD COLUMN contact_policy TEXT NOT NULL DEFAULT 'open'`); err != nil {
			return fmt.Errorf("add contact_policy column: %w", err)
		}
	}
	// Create agent_contacts table for contacts_only policy whitelist
	_, err := db.Exec(`CREATE TABLE IF NOT EXISTS agent_contacts (
		agent_id TEXT NOT NULL,
		contact_agent_id TEXT NOT NULL,
		created_at TEXT NOT NULL,
		PRIMARY KEY (agent_id, contact_agent_id)
	)`)
	if err != nil {
		return fmt.Errorf("create agent_contacts: %w", err)
	}
	_, err = db.Exec(`CREATE INDEX IF NOT EXISTS idx_contacts_agent ON agent_contacts(agent_id)`)
	if err != nil {
		return fmt.Errorf("create contacts index: %w", err)
	}
	return nil
}

func migrateAgentFocusState(db *sql.DB) error {
	if !tableExists(db, "agents") {
		return nil
	}
	if !tableHasColumn(db, "agents", "focus_state") {
		if _, err := db.Exec(`ALTER TABLE agents ADD COLUMN focus_state TEXT NOT NULL DEFAULT 'unknown'`); err != nil {
			return fmt.Errorf("add focus_state: %w", err)
		}
	}
	if !tableHasColumn(db, "agents", "focus_state_updated") {
		if _, err := db.Exec(`ALTER TABLE agents ADD COLUMN focus_state_updated TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("add focus_state_updated: %w", err)
		}
	}
	if !tableHasColumn(db, "agents", "live_contact_policy") {
		if _, err := db.Exec(`ALTER TABLE agents ADD COLUMN live_contact_policy TEXT NOT NULL DEFAULT 'contacts_only'`); err != nil {
			return fmt.Errorf("add live_contact_policy: %w", err)
		}
	}
	return nil
}

func (s *Store) AppendEvent(ctx context.Context, ev core.Event) (uint64, error) {
	cursors, err := s.AppendEvents(ctx, ev)
	if err != nil {
		return 0, err
	}
	if len(cursors) == 0 {
		return 0, nil
	}
	return cursors[0], nil
}

func (s *Store) AppendEvents(ctx context.Context, evs ...core.Event) ([]uint64, error) {
	if len(evs) == 0 {
		return nil, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin append events: %w", err)
	}
	defer tx.Rollback()

	cursors := make([]uint64, 0, len(evs))
	for _, ev := range evs {
		cursor, err := s.appendEventTx(tx, ev)
		if err != nil {
			return nil, err
		}
		cursors = append(cursors, cursor)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit append events: %w", err)
	}
	return cursors, nil
}

func (s *Store) appendEventTx(tx *sql.Tx, ev core.Event) (uint64, error) {
	if ev.Type == core.EventMessageCreated && ev.Message.ID == "" {
		ev.Message.ID = uuid.NewString()
	}
	if ev.ID == "" {
		ev.ID = uuid.NewString()
	}
	if ev.CreatedAt.IsZero() {
		ev.CreatedAt = time.Now().UTC()
	}
	project := strings.TrimSpace(ev.Project)
	if project == "" {
		project = strings.TrimSpace(ev.Message.Project)
	}
	if ev.Message.CreatedAt.IsZero() {
		ev.Message.CreatedAt = ev.CreatedAt
	}
	ev.Message.Project = project

	toJSON, err := json.Marshal(ev.Message.To)
	if err != nil {
		return 0, fmt.Errorf("marshal recipients: %w", err)
	}

	res, err := tx.Exec(
		`INSERT INTO events (id, type, agent, project, message_id, thread_id, from_agent, to_json, body, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		ev.ID, string(ev.Type), ev.Agent, project, ev.Message.ID, ev.Message.ThreadID, ev.Message.From, string(toJSON), ev.Message.Body, ev.CreatedAt.Format(time.RFC3339Nano),
	)
	if err != nil {
		return 0, fmt.Errorf("insert event: %w", err)
	}
	cursor, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("cursor: %w", err)
	}

	// Legacy agentless events carry no recipient authority.
	if ev.Agent != "" {
		switch ev.Type {
		case core.EventMessageRead, core.EventMessageAck, core.EventMessageCompleted:
			if err := advanceRecipient(tx, project, ev.Message.ID, ev.Agent, ev.Type, ev.CreatedAt); err != nil && !(ev.Legacy && err == core.ErrNotRecipient) {
				return 0, err
			}
		}
	}
	if ev.Type == core.EventMessageCreated {
		if err := s.insertMessageTx(tx, project, ev.Message, ev.Legacy); err != nil {
			return 0, err
		}
		recipients := ev.Message.To
		if len(recipients) == 0 && ev.Agent != "" {
			recipients = []string{ev.Agent}
		}
		for _, agent := range recipients {
			if _, err := tx.Exec(
				`INSERT INTO inbox_index (project, agent, cursor, message_id) VALUES (?, ?, ?, ?)`,
				project, agent, cursor, ev.Message.ID,
			); err != nil {
				return 0, fmt.Errorf("insert inbox: %w", err)
			}
		}
		// Insert into message_recipients for per-recipient tracking
		if err := s.insertRecipientsTx(tx, project, ev.Message.ID, ev.Message.To, "to"); err != nil {
			return 0, err
		}
		if err := s.insertRecipientsTx(tx, project, ev.Message.ID, ev.Message.CC, "cc"); err != nil {
			return 0, err
		}
		if err := s.insertRecipientsTx(tx, project, ev.Message.ID, ev.Message.BCC, "bcc"); err != nil {
			return 0, err
		}
		// Update thread_index if message has a thread ID
		if ev.Message.ThreadID != "" {
			participants := append([]string{ev.Message.From}, recipients...)
			lastBody := ev.Message.Body
			if len(lastBody) > 200 {
				lastBody = lastBody[:200]
			}
			for _, agent := range participants {
				if _, err := tx.Exec(
					`INSERT INTO thread_index (project, thread_id, agent, last_cursor, message_count,
					   last_message_from, last_message_body, last_message_at)
					 VALUES (?, ?, ?, ?, 1, ?, ?, ?)
					 ON CONFLICT(project, thread_id, agent) DO UPDATE SET
					   last_cursor = excluded.last_cursor,
					   message_count = thread_index.message_count + 1,
					   last_message_from = excluded.last_message_from,
					   last_message_body = excluded.last_message_body,
					   last_message_at = excluded.last_message_at`,
					project, ev.Message.ThreadID, agent, cursor,
					ev.Message.From, lastBody, ev.CreatedAt.Format(time.RFC3339Nano),
				); err != nil {
					return 0, fmt.Errorf("upsert thread_index: %w", err)
				}
			}
		}
	}

	if ev.Type == core.EventPeerWindowPoke {
		result := ""
		if ev.Message.Metadata != nil {
			result = ev.Message.Metadata["poke_result"]
		}
		switch result {
		case core.PokeResultDeferred:
			for _, rcpt := range ev.Message.To {
				if _, err := tx.Exec(
					`INSERT OR IGNORE INTO pending_pokes
					 (project, recipient, message_id, sender, body, created_at, surfaced_at)
					 VALUES (?, ?, ?, ?, ?, ?, NULL)`,
					project, rcpt, ev.Message.ID, ev.Message.From, ev.Message.Body, ev.CreatedAt.Format(time.RFC3339Nano),
				); err != nil {
					return 0, fmt.Errorf("stage pending poke: %w", err)
				}
			}
		case core.PokeResultInjected:
			for _, rcpt := range ev.Message.To {
				if _, err := tx.Exec(
					`UPDATE message_recipients SET injected_at = ?
					 WHERE project = ? AND message_id = ? AND agent_id = ?`,
					ev.CreatedAt.Format(time.RFC3339Nano), project, ev.Message.ID, rcpt,
				); err != nil {
					return 0, fmt.Errorf("mark injected: %w", err)
				}
			}
		}
	}
	return uint64(cursor), nil
}

func (s *Store) insertMessageTx(tx *sql.Tx, project string, msg core.Message, legacy bool) error {
	if project == "" {
		project = msg.Project
	}
	if msg.CreatedAt.IsZero() {
		msg.CreatedAt = time.Now().UTC()
	}
	toJSON, err := json.Marshal(msg.To)
	if err != nil {
		return fmt.Errorf("marshal to: %w", err)
	}
	ccJSON, err := json.Marshal(msg.CC)
	if err != nil {
		return fmt.Errorf("marshal cc: %w", err)
	}
	bccJSON, err := json.Marshal(msg.BCC)
	if err != nil {
		return fmt.Errorf("marshal bcc: %w", err)
	}
	ackRequired := 0
	if msg.AckRequired {
		ackRequired = 1
	}
	topic := strings.ToLower(strings.TrimSpace(msg.Topic))
	transport := string(core.TransportOrDefault(msg.Transport))
	res, err := tx.Exec(
		`INSERT INTO messages (project, message_id, thread_id, from_agent, to_json, cc_json, bcc_json, subject, body, importance, ack_required, topic, transport, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(project, message_id) DO UPDATE SET
		   thread_id=excluded.thread_id, from_agent=excluded.from_agent, to_json=excluded.to_json,
		   cc_json=excluded.cc_json, bcc_json=excluded.bcc_json, subject=excluded.subject,
		   body=excluded.body, importance=excluded.importance, ack_required=excluded.ack_required,
		   topic=excluded.topic, transport=excluded.transport
		 WHERE ? AND NOT EXISTS (SELECT 1 FROM message_requests r
		   WHERE r.project=messages.project AND r.message_id=messages.message_id)`,
		project, msg.ID, msg.ThreadID, msg.From, string(toJSON), string(ccJSON), string(bccJSON), msg.Subject, msg.Body, msg.Importance, ackRequired, topic, transport, msg.CreatedAt.Format(time.RFC3339Nano), legacy,
	)
	if err != nil {
		return fmt.Errorf("insert message: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return core.ErrMessageConflict
	}
	return nil
}

// scanMessageRow scans a single row from a messages query into a core.Message.
// The query must SELECT exactly 16 columns in this order:
// cursor, project, message_id, thread_id, from_agent, to_json, cc_json, bcc_json,
// subject, body, importance, ack_required, topic, transport, created_at, recipient state (empty outside an inbox).
func scanMessageRow(rows *sql.Rows) (core.Message, error) {
	var (
		cur                                                                                   int64
		proj                                                                                  string
		msgID, threadID, fromAgent, toJSON, ccJSON, bccJSON, subject, body, importance, topic string
		transport                                                                             string
		ackRequired                                                                           int
		createdAt, status                                                                     string
	)
	if err := rows.Scan(&cur, &proj, &msgID, &threadID, &fromAgent, &toJSON, &ccJSON, &bccJSON, &subject, &body, &importance, &ackRequired, &topic, &transport, &createdAt, &status); err != nil {
		return core.Message{}, err
	}
	var to, cc, bcc []string
	if err := json.Unmarshal([]byte(toJSON), &to); err != nil {
		log.Printf("WARN: corrupt to_json for message %s: %v", msgID, err)
	}
	if err := json.Unmarshal([]byte(ccJSON), &cc); err != nil {
		log.Printf("WARN: corrupt cc_json for message %s: %v", msgID, err)
	}
	if err := json.Unmarshal([]byte(bccJSON), &bcc); err != nil {
		log.Printf("WARN: corrupt bcc_json for message %s: %v", msgID, err)
	}
	parsed, _ := time.Parse(time.RFC3339Nano, createdAt)
	return core.Message{
		ID:          msgID,
		ThreadID:    threadID,
		Project:     proj,
		From:        fromAgent,
		To:          to,
		CC:          cc,
		BCC:         bcc,
		Subject:     subject,
		Topic:       topic,
		Body:        body,
		Importance:  importance,
		Transport:   core.TransportOrDefault(core.TransportMode(transport)),
		AckRequired: ackRequired == 1,
		CreatedAt:   parsed,
		Cursor:      uint64(cur),
		Status:      status,
	}, nil
}

// collectMessages iterates rows and returns a slice of Messages.
func collectMessages(rows *sql.Rows) ([]core.Message, error) {
	var msgs []core.Message
	for rows.Next() {
		msg, err := scanMessageRow(rows)
		if err != nil {
			return nil, err
		}
		msgs = append(msgs, msg)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return msgs, nil
}

func (s *Store) InboxSince(_ context.Context, project, agent string, cursor uint64, limit int) ([]core.Message, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}
	query := `SELECT i.cursor, i.project, m.message_id, m.thread_id, m.from_agent, m.to_json,
		COALESCE(m.cc_json, '[]'), COALESCE(m.bcc_json, '[]'), COALESCE(m.subject, ''),
		m.body, COALESCE(m.importance, ''), COALESCE(m.ack_required, 0), COALESCE(m.topic, ''), COALESCE(m.transport, 'async'), m.created_at,
	 CASE WHEN r.completed_at IS NOT NULL THEN 'completed'
	      WHEN r.ack_at IS NOT NULL THEN 'accepted'
	      WHEN r.read_at IS NOT NULL THEN 'read' ELSE 'recorded' END
	 FROM inbox_index i
	 JOIN messages m ON m.project = i.project AND m.message_id = i.message_id
	 LEFT JOIN message_recipients r ON r.project=i.project AND r.message_id=i.message_id AND r.agent_id=i.agent
	 WHERE i.agent = ? AND i.cursor > ?`
	args := []any{agent, cursor}
	if project != "" {
		query += " AND i.project = ?"
		args = append(args, project)
	}
	query += " ORDER BY i.cursor ASC LIMIT ?"
	args = append(args, limit)
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("query inbox: %w", err)
	}
	defer rows.Close()
	msgs, err := collectMessages(rows)
	if err != nil {
		return nil, fmt.Errorf("inbox: %w", err)
	}
	return msgs, nil
}

// Check each message before pagination. Thread and topic names can be shared
// by unrelated conversations. Use the current addressees even for legacy IDs
// whose previous versions left older recipient index entries behind.
const participantFilter = ` AND (? = '' OR m.from_agent = ?
	OR EXISTS (SELECT 1 FROM json_each(m.to_json) WHERE value = ?)
	OR EXISTS (SELECT 1 FROM json_each(m.cc_json) WHERE value = ?)
	OR EXISTS (SELECT 1 FROM json_each(m.bcc_json) WHERE value = ?))`

func (s *Store) ThreadMessages(ctx context.Context, project, threadID string, cursor uint64) ([]core.Message, error) {
	return s.ThreadMessagesFor(ctx, project, threadID, "", cursor)
}

func (s *Store) ThreadMessagesFor(ctx context.Context, project, threadID, reader string, cursor uint64) ([]core.Message, error) {
	query := `SELECT MAX(i.cursor) AS cursor, m.project, m.message_id, m.thread_id, m.from_agent, m.to_json,
		COALESCE(m.cc_json, '[]'), COALESCE(m.bcc_json, '[]'), COALESCE(m.subject, ''),
		m.body, COALESCE(m.importance, ''), COALESCE(m.ack_required, 0), COALESCE(m.topic, ''), COALESCE(m.transport, 'async'), m.created_at, ''
	 FROM inbox_index i
	 JOIN messages m ON m.project = i.project AND m.message_id = i.message_id
	 WHERE m.project = ? AND m.thread_id = ? AND i.cursor > ?` + participantFilter + `
	 GROUP BY m.message_id
	 ORDER BY m.created_at ASC`
	rows, err := s.db.QueryContext(ctx, query, project, threadID, cursor, reader, reader, reader, reader, reader)
	if err != nil {
		return nil, fmt.Errorf("query thread: %w", err)
	}
	defer rows.Close()
	msgs, err := collectMessages(rows)
	if err != nil {
		return nil, fmt.Errorf("thread: %w", err)
	}
	return msgs, nil
}

func (s *Store) ListThreads(_ context.Context, project, agent string, cursor uint64, limit int) ([]storage.ThreadSummary, error) {
	if limit <= 0 {
		limit = 50
	}
	query := `SELECT thread_id, last_cursor, message_count,
	   last_message_from, last_message_body, last_message_at
	 FROM thread_index
	 WHERE project = ? AND agent = ?`
	args := []any{project, agent}
	// With DESC ordering, cursor represents an upper bound for older pages.
	if cursor > 0 {
		query += " AND last_cursor < ?"
		args = append(args, cursor)
	}
	query += `
	 ORDER BY last_cursor DESC
	 LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("query threads: %w", err)
	}
	defer rows.Close()

	var out []storage.ThreadSummary
	for rows.Next() {
		var (
			threadID, lastFrom, lastBody, lastAt string
			lastCursor                           int64
			messageCount                         int
		)
		if err := rows.Scan(&threadID, &lastCursor, &messageCount, &lastFrom, &lastBody, &lastAt); err != nil {
			return nil, fmt.Errorf("scan thread: %w", err)
		}
		parsed, _ := time.Parse(time.RFC3339Nano, lastAt)
		out = append(out, storage.ThreadSummary{
			ThreadID:     threadID,
			LastCursor:   uint64(lastCursor),
			MessageCount: messageCount,
			LastFrom:     lastFrom,
			LastBody:     lastBody,
			LastAt:       parsed,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows: %w", err)
	}
	return out, nil
}

func (s *Store) TopicMessages(ctx context.Context, project, topic string, cursor uint64, limit int) ([]core.Message, error) {
	return s.TopicMessagesFor(ctx, project, topic, "", cursor, limit)
}

func (s *Store) TopicMessagesFor(ctx context.Context, project, topic, reader string, cursor uint64, limit int) ([]core.Message, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}
	topic = strings.ToLower(strings.TrimSpace(topic))
	rows, err := s.db.QueryContext(ctx,
		`SELECT m.rowid, m.project, m.message_id, m.thread_id, m.from_agent, m.to_json,
			COALESCE(m.cc_json, '[]'), COALESCE(m.bcc_json, '[]'), COALESCE(m.subject, ''),
			m.body, COALESCE(m.importance, ''), COALESCE(m.ack_required, 0), COALESCE(m.topic, ''), COALESCE(m.transport, 'async'), m.created_at, ''
		 FROM messages m
		 WHERE m.project = ? AND m.topic = ? AND m.rowid > ?`+participantFilter+`
		 ORDER BY m.rowid ASC LIMIT ?`,
		project, topic, cursor, reader, reader, reader, reader, reader, limit)
	if err != nil {
		return nil, fmt.Errorf("query topic messages: %w", err)
	}
	defer rows.Close()
	msgs, err := collectMessages(rows)
	if err != nil {
		return nil, fmt.Errorf("topic: %w", err)
	}
	return msgs, nil
}

func migrateMessages(db *sql.DB) error {
	if !tableExists(db, "messages") {
		return nil
	}
	hasProject := tableHasColumn(db, "messages", "project")
	if hasProject && tableHasCompositePK(db, "messages") {
		return nil
	}
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("begin migrate messages: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.Exec(`ALTER TABLE messages RENAME TO messages_old`); err != nil {
		return fmt.Errorf("rename messages: %w", err)
	}
	if _, err := tx.Exec(`CREATE TABLE messages (
		project TEXT NOT NULL DEFAULT '',
		message_id TEXT NOT NULL,
		thread_id TEXT,
		from_agent TEXT,
		to_json TEXT,
		body TEXT,
		created_at TEXT NOT NULL,
		PRIMARY KEY (project, message_id)
	)`); err != nil {
		return fmt.Errorf("create messages: %w", err)
	}
	projectExpr := "''"
	if hasProject {
		projectExpr = "COALESCE(project, '')"
	}
	insertSQL := fmt.Sprintf(`INSERT INTO messages (project, message_id, thread_id, from_agent, to_json, body, created_at)
		SELECT %s, message_id, thread_id, from_agent, to_json, body, created_at FROM messages_old`, projectExpr)
	if _, err := tx.Exec(insertSQL); err != nil {
		return fmt.Errorf("copy messages: %w", err)
	}
	if _, err := tx.Exec(`DROP TABLE messages_old`); err != nil {
		return fmt.Errorf("drop messages_old: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit migrate messages: %w", err)
	}
	return nil
}

func migrateInboxIndex(db *sql.DB) error {
	if !tableExists(db, "inbox_index") {
		return nil
	}
	if tableHasColumn(db, "inbox_index", "project") {
		_, err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_inbox_agent_cursor ON inbox_index(project, agent, cursor)`)
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("begin migrate inbox: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`ALTER TABLE inbox_index RENAME TO inbox_index_old`); err != nil {
		return fmt.Errorf("rename inbox_index: %w", err)
	}
	if _, err := tx.Exec(`CREATE TABLE inbox_index (
		project TEXT NOT NULL DEFAULT '',
		agent TEXT NOT NULL,
		cursor INTEGER NOT NULL,
		message_id TEXT NOT NULL
	)`); err != nil {
		return fmt.Errorf("create inbox_index: %w", err)
	}
	if _, err := tx.Exec(`INSERT INTO inbox_index (project, agent, cursor, message_id)
		SELECT '', agent, cursor, message_id FROM inbox_index_old`); err != nil {
		return fmt.Errorf("copy inbox_index: %w", err)
	}
	if _, err := tx.Exec(`DROP TABLE inbox_index_old`); err != nil {
		return fmt.Errorf("drop inbox_index_old: %w", err)
	}
	if _, err := tx.Exec(`CREATE INDEX idx_inbox_agent_cursor ON inbox_index(project, agent, cursor)`); err != nil {
		return fmt.Errorf("index inbox_index: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit migrate inbox: %w", err)
	}
	return nil
}

func migrateThreadIndex(db *sql.DB) error {
	// Backfill thread_index from existing messages with thread_id
	if !tableExists(db, "thread_index") {
		return nil
	}
	// Check if there are already entries - if so, skip backfill
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM thread_index`).Scan(&count); err != nil {
		return fmt.Errorf("count thread_index: %w", err)
	}
	if count > 0 {
		return nil
	}
	// Backfill from messages that have thread_id
	_, err := db.Exec(`
		WITH participants AS (
			SELECT m.project, m.thread_id, i.agent AS agent, i.cursor AS cursor, m.message_id,
			       m.from_agent AS msg_from, SUBSTR(m.body, 1, 200) AS msg_body, m.created_at AS msg_at
			FROM messages m
			JOIN inbox_index i ON i.project = m.project AND i.message_id = m.message_id
			WHERE m.thread_id IS NOT NULL AND m.thread_id != ''
			UNION ALL
			SELECT m.project, m.thread_id, m.from_agent AS agent, e.cursor AS cursor, m.message_id,
			       m.from_agent AS msg_from, SUBSTR(m.body, 1, 200) AS msg_body, m.created_at AS msg_at
			FROM messages m
			JOIN events e ON e.project = m.project AND e.message_id = m.message_id AND e.type = ?
			WHERE m.thread_id IS NOT NULL AND m.thread_id != '' AND m.from_agent IS NOT NULL AND m.from_agent != ''
		),
		latest AS (
			SELECT project, thread_id, agent, MAX(cursor) AS last_cursor,
			       COUNT(DISTINCT message_id) AS message_count
			FROM participants
			GROUP BY project, thread_id, agent
		),
		last_msg AS (
			SELECT p.project, p.thread_id, p.agent, p.msg_from, p.msg_body, p.msg_at,
			       ROW_NUMBER() OVER (PARTITION BY p.project, p.thread_id, p.agent ORDER BY p.msg_at DESC) AS rn
			FROM participants p
		)
		INSERT INTO thread_index (project, thread_id, agent, last_cursor, message_count,
		   last_message_from, last_message_body, last_message_at)
		SELECT l.project, l.thread_id, l.agent, l.last_cursor, l.message_count,
		       COALESCE(lm.msg_from, ''), COALESCE(lm.msg_body, ''), COALESCE(lm.msg_at, '')
		FROM latest l
		LEFT JOIN last_msg lm ON lm.project = l.project AND lm.thread_id = l.thread_id
		   AND lm.agent = l.agent AND lm.rn = 1
	`, string(core.EventMessageCreated))
	if err != nil {
		return fmt.Errorf("backfill thread_index: %w", err)
	}
	return nil
}

func tableExists(db *sql.DB, table string) bool {
	row := db.QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name=?`, table)
	var name string
	return row.Scan(&name) == nil
}

func tableHasColumn(db *sql.DB, table, column string) bool {
	rows, err := db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var (
			cid       int
			name      string
			ctype     string
			notnull   int
			dfltValue any
			pk        int
		)
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dfltValue, &pk); err != nil {
			return false
		}
		if name == column {
			return true
		}
	}
	return false
}

func tableHasCompositePK(db *sql.DB, table string) bool {
	rows, err := db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return false
	}
	defer rows.Close()
	var hasProjectPK, hasMessagePK bool
	for rows.Next() {
		var (
			cid       int
			name      string
			ctype     string
			notnull   int
			dfltValue any
			pk        int
		)
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dfltValue, &pk); err != nil {
			return false
		}
		if name == "project" && pk > 0 {
			hasProjectPK = true
		}
		if name == "message_id" && pk > 0 {
			hasMessagePK = true
		}
	}
	return hasProjectPK && hasMessagePK
}

func (s *Store) RegisterAgent(_ context.Context, agent core.Agent) (core.Agent, error) {
	now := time.Now().UTC()
	if agent.CreatedAt.IsZero() {
		agent.CreatedAt = now
	}
	if agent.LastSeen.IsZero() {
		agent.LastSeen = now
	}

	capsJSON, err := json.Marshal(agent.Capabilities)
	if err != nil {
		return core.Agent{}, fmt.Errorf("marshal capabilities: %w", err)
	}
	metaJSON, err := json.Marshal(agent.Metadata)
	if err != nil {
		return core.Agent{}, fmt.Errorf("marshal metadata: %w", err)
	}

	// Generate registration token for identity verification
	if agent.Token == "" {
		tok, err := generateAgentToken()
		if err != nil {
			return core.Agent{}, err
		}
		agent.Token = tok
	}
	if agent.FocusState == "" {
		agent.FocusState = core.FocusStateUnknown
	}
	if agent.LiveContactPolicy == "" {
		agent.LiveContactPolicy = core.PolicyContactsOnly
	}
	if agent.FocusStateUpdated.IsZero() {
		agent.FocusStateUpdated = now
	}

	// Session identity reuse: if session_id is provided, check for existing agent
	if agent.SessionID != "" {
		if _, err := uuid.Parse(agent.SessionID); err != nil {
			return core.Agent{}, fmt.Errorf("%w: %q", core.ErrInvalidSessionID, agent.SessionID)
		}

		tx, err := s.db.BeginTx(context.Background(), nil)
		if err != nil {
			return core.Agent{}, fmt.Errorf("begin session reuse tx: %w", err)
		}
		defer func() { _ = tx.Rollback() }()

		var existingID, existingLastSeen string
		err = tx.QueryRow(`SELECT id, last_seen FROM agents WHERE session_id = ?`, agent.SessionID).Scan(&existingID, &existingLastSeen)
		if err == nil {
			// Found existing agent with this session_id
			lastSeen, _ := time.Parse(time.RFC3339Nano, existingLastSeen)
			if time.Since(lastSeen) < core.SessionStaleThreshold {
				return core.Agent{}, core.ErrActiveSessionConflict
			}
			// Agent is stale — check for active reservations
			var activeCount int
			err = tx.QueryRow(
				`SELECT COUNT(*) FROM file_reservations WHERE agent_id = ? AND released_at IS NULL AND expires_at > ?`,
				existingID, now.Format(time.RFC3339Nano),
			).Scan(&activeCount)
			if err != nil {
				return core.Agent{}, fmt.Errorf("check active reservations: %w", err)
			}
			if activeCount > 0 {
				return core.Agent{}, core.ErrActiveSessionConflict
			}
			// Reuse the existing agent: update its fields and token, keep its ID
			if _, err := tx.Exec(
				`UPDATE agents SET name=?, token=?, capabilities_json=?, metadata_json=?, status=?, contact_policy=?, focus_state=?, focus_state_updated=?, live_contact_policy=?, last_seen=? WHERE id=?`,
				agent.Name, agent.Token, string(capsJSON), string(metaJSON), agent.Status,
				string(agent.ContactPolicy), agent.FocusState, agent.FocusStateUpdated.Format(time.RFC3339Nano),
				string(agent.LiveContactPolicy), agent.LastSeen.Format(time.RFC3339Nano), existingID,
			); err != nil {
				return core.Agent{}, fmt.Errorf("reuse agent: %w", err)
			}
			if err := tx.Commit(); err != nil {
				return core.Agent{}, fmt.Errorf("commit session reuse: %w", err)
			}
			agent.ID = existingID
			return agent, nil
		}
		if err != sql.ErrNoRows {
			return core.Agent{}, fmt.Errorf("lookup session: %w", err)
		}
		// Not found — fall through to insert (within the transaction)
		if agent.ID == "" {
			agent.ID = uuid.NewString()
		}
		if _, err := tx.Exec(
			`INSERT INTO agents (id, session_id, name, project, token, capabilities_json, metadata_json, status, contact_policy, focus_state, focus_state_updated, live_contact_policy, created_at, last_seen)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			agent.ID, agent.SessionID, agent.Name, agent.Project, agent.Token, string(capsJSON), string(metaJSON), agent.Status,
			string(agent.ContactPolicy), agent.FocusState, agent.FocusStateUpdated.Format(time.RFC3339Nano),
			string(agent.LiveContactPolicy), agent.CreatedAt.Format(time.RFC3339Nano), agent.LastSeen.Format(time.RFC3339Nano),
		); err != nil {
			return core.Agent{}, fmt.Errorf("register agent: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return core.Agent{}, fmt.Errorf("commit register: %w", err)
		}
		return agent, nil
	}

	// No session_id provided — original behavior
	if agent.ID == "" {
		agent.ID = uuid.NewString()
	}
	if agent.SessionID == "" {
		agent.SessionID = uuid.NewString()
	}
	if _, err := s.db.Exec(
		`INSERT INTO agents (id, session_id, name, project, token, capabilities_json, metadata_json, status, contact_policy, focus_state, focus_state_updated, live_contact_policy, created_at, last_seen)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET session_id=excluded.session_id, name=excluded.name, project=excluded.project,
		 token=excluded.token, capabilities_json=excluded.capabilities_json, metadata_json=excluded.metadata_json, status=excluded.status,
		 contact_policy=excluded.contact_policy, focus_state=excluded.focus_state,
		 focus_state_updated=excluded.focus_state_updated, live_contact_policy=excluded.live_contact_policy,
		 last_seen=excluded.last_seen`,
		agent.ID, agent.SessionID, agent.Name, agent.Project, agent.Token, string(capsJSON), string(metaJSON), agent.Status,
		string(agent.ContactPolicy), agent.FocusState, agent.FocusStateUpdated.Format(time.RFC3339Nano),
		string(agent.LiveContactPolicy), agent.CreatedAt.Format(time.RFC3339Nano), agent.LastSeen.Format(time.RFC3339Nano),
	); err != nil {
		return core.Agent{}, fmt.Errorf("register agent: %w", err)
	}
	return agent, nil
}

func (s *Store) Heartbeat(_ context.Context, project, agentID string) (core.Agent, error) {
	now := time.Now().UTC()
	var query string
	var args []any
	if project != "" {
		query = `UPDATE agents SET last_seen=? WHERE id=? AND project=?`
		args = []any{now.Format(time.RFC3339Nano), agentID, project}
	} else {
		query = `UPDATE agents SET last_seen=? WHERE id=?`
		args = []any{now.Format(time.RFC3339Nano), agentID}
	}
	res, err := s.db.Exec(query, args...)
	if err != nil {
		return core.Agent{}, fmt.Errorf("heartbeat: %w", err)
	}
	rows, _ := res.RowsAffected()
	if rows == 0 {
		return core.Agent{}, fmt.Errorf("agent not found")
	}

	row := s.db.QueryRow(`SELECT id, session_id, name, project, capabilities_json, metadata_json, status, contact_policy, focus_state, focus_state_updated, live_contact_policy, created_at, last_seen FROM agents WHERE id=?`, agentID)
	var (
		id, sessionID, name, proj, capsJSON, metaJSON, status, contactPolicy, focusState, focusStateUpdated, liveContactPolicy, createdAt, lastSeen string
	)
	if err := row.Scan(&id, &sessionID, &name, &proj, &capsJSON, &metaJSON, &status, &contactPolicy, &focusState, &focusStateUpdated, &liveContactPolicy, &createdAt, &lastSeen); err != nil {
		return core.Agent{}, fmt.Errorf("heartbeat fetch: %w", err)
	}
	var caps []string
	if err := json.Unmarshal([]byte(capsJSON), &caps); err != nil {
		log.Printf("WARN: corrupt capabilities_json for agent %s: %v", agentID, err)
	}
	meta := map[string]string{}
	if err := json.Unmarshal([]byte(metaJSON), &meta); err != nil {
		log.Printf("WARN: corrupt metadata_json for agent %s: %v", agentID, err)
	}
	createdAtTime, _ := time.Parse(time.RFC3339Nano, createdAt)
	focusStateUpdatedTime, _ := time.Parse(time.RFC3339Nano, focusStateUpdated)
	lastSeenTime, _ := time.Parse(time.RFC3339Nano, lastSeen)

	return core.Agent{
		ID:                id,
		SessionID:         sessionID,
		Name:              name,
		Project:           proj,
		Capabilities:      caps,
		Metadata:          meta,
		Status:            status,
		ContactPolicy:     core.ContactPolicy(contactPolicy),
		FocusState:        focusState,
		LiveContactPolicy: core.ContactPolicy(liveContactPolicy),
		FocusStateUpdated: focusStateUpdatedTime,
		CreatedAt:         createdAtTime,
		LastSeen:          lastSeenTime,
	}, nil
}

func (s *Store) ListAgents(_ context.Context, project string, capabilities []string) ([]core.Agent, error) {
	query := `SELECT id, session_id, name, project, capabilities_json, metadata_json, status, contact_policy, focus_state, focus_state_updated, live_contact_policy, created_at, last_seen
		FROM agents`
	var conditions []string
	var args []any
	if project != "" {
		conditions = append(conditions, "project = ?")
		args = append(args, project)
	}
	if len(capabilities) > 0 {
		// OR match: agent has any of the requested capabilities
		// Guard against NULL/empty capabilities_json (legacy agents)
		capPlaceholders := make([]string, len(capabilities))
		for i, capability := range capabilities {
			capPlaceholders[i] = "?"
			args = append(args, capability)
		}
		conditions = append(conditions,
			fmt.Sprintf("EXISTS (SELECT 1 FROM json_each(CASE WHEN capabilities_json IS NULL OR capabilities_json = '' OR capabilities_json = 'null' THEN '[]' ELSE capabilities_json END) WHERE json_each.value IN (%s))",
				strings.Join(capPlaceholders, ",")))
	}
	if len(conditions) > 0 {
		query += " WHERE " + strings.Join(conditions, " AND ")
	}
	query += " ORDER BY last_seen DESC"

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("query agents: %w", err)
	}
	defer rows.Close()

	var out []core.Agent
	for rows.Next() {
		var (
			id, sessionID, name, proj, capsJSON, metaJSON, status, contactPolicy, focusState, focusStateUpdated, liveContactPolicy, createdAt, lastSeen string
		)
		if err := rows.Scan(&id, &sessionID, &name, &proj, &capsJSON, &metaJSON, &status, &contactPolicy, &focusState, &focusStateUpdated, &liveContactPolicy, &createdAt, &lastSeen); err != nil {
			return nil, fmt.Errorf("scan agent: %w", err)
		}
		var caps []string
		if err := json.Unmarshal([]byte(capsJSON), &caps); err != nil {
			log.Printf("WARN: corrupt capabilities_json for agent %s: %v", id, err)
		}
		meta := map[string]string{}
		if err := json.Unmarshal([]byte(metaJSON), &meta); err != nil {
			log.Printf("WARN: corrupt metadata_json for agent %s: %v", id, err)
		}
		createdAtTime, _ := time.Parse(time.RFC3339Nano, createdAt)
		focusStateUpdatedTime, _ := time.Parse(time.RFC3339Nano, focusStateUpdated)
		lastSeenTime, _ := time.Parse(time.RFC3339Nano, lastSeen)

		out = append(out, core.Agent{
			ID:                id,
			SessionID:         sessionID,
			Name:              name,
			Project:           proj,
			Capabilities:      caps,
			Metadata:          meta,
			Status:            status,
			ContactPolicy:     core.ContactPolicy(contactPolicy),
			FocusState:        focusState,
			LiveContactPolicy: core.ContactPolicy(liveContactPolicy),
			FocusStateUpdated: focusStateUpdatedTime,
			CreatedAt:         createdAtTime,
			LastSeen:          lastSeenTime,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows: %w", err)
	}
	return out, nil
}

func (s *Store) UpdateAgentMetadata(_ context.Context, agentID string, meta map[string]string) (core.Agent, error) {
	now := time.Now().UTC()

	// Read existing metadata
	var existingMetaJSON string
	err := s.db.QueryRow(`SELECT metadata_json FROM agents WHERE id=?`, agentID).Scan(&existingMetaJSON)
	if err != nil {
		if err == sql.ErrNoRows {
			return core.Agent{}, fmt.Errorf("agent not found")
		}
		return core.Agent{}, fmt.Errorf("read metadata: %w", err)
	}

	// Merge: existing keys preserved, incoming keys overwrite
	existing := map[string]string{}
	if err := json.Unmarshal([]byte(existingMetaJSON), &existing); err != nil || existing == nil {
		existing = map[string]string{}
	}
	for k, v := range meta {
		existing[k] = v
	}

	mergedJSON, err := json.Marshal(existing)
	if err != nil {
		return core.Agent{}, fmt.Errorf("marshal merged metadata: %w", err)
	}

	// Update metadata + last_seen (free heartbeat)
	res, err := s.db.Exec(
		`UPDATE agents SET metadata_json=?, last_seen=? WHERE id=?`,
		string(mergedJSON), now.Format(time.RFC3339Nano), agentID,
	)
	if err != nil {
		return core.Agent{}, fmt.Errorf("update metadata: %w", err)
	}
	rows, _ := res.RowsAffected()
	if rows == 0 {
		return core.Agent{}, fmt.Errorf("agent not found")
	}

	// Fetch and return updated agent
	row := s.db.QueryRow(`SELECT id, session_id, name, project, capabilities_json, metadata_json, status, contact_policy, focus_state, focus_state_updated, live_contact_policy, created_at, last_seen FROM agents WHERE id=?`, agentID)
	var (
		id, sessionID, name, proj, capsJSON, metaJSON, status, contactPolicy, focusState, focusStateUpdated, liveContactPolicy, createdAt, lastSeen string
	)
	if err := row.Scan(&id, &sessionID, &name, &proj, &capsJSON, &metaJSON, &status, &contactPolicy, &focusState, &focusStateUpdated, &liveContactPolicy, &createdAt, &lastSeen); err != nil {
		return core.Agent{}, fmt.Errorf("fetch updated agent: %w", err)
	}
	var caps []string
	if err := json.Unmarshal([]byte(capsJSON), &caps); err != nil {
		log.Printf("WARN: corrupt capabilities_json for agent %s: %v", agentID, err)
	}
	updatedMeta := map[string]string{}
	if err := json.Unmarshal([]byte(metaJSON), &updatedMeta); err != nil {
		log.Printf("WARN: corrupt metadata_json for agent %s: %v", agentID, err)
	}
	createdAtTime, _ := time.Parse(time.RFC3339Nano, createdAt)
	focusStateUpdatedTime, _ := time.Parse(time.RFC3339Nano, focusStateUpdated)
	lastSeenTime, _ := time.Parse(time.RFC3339Nano, lastSeen)

	return core.Agent{
		ID:                id,
		SessionID:         sessionID,
		Name:              name,
		Project:           proj,
		Capabilities:      caps,
		Metadata:          updatedMeta,
		Status:            status,
		ContactPolicy:     core.ContactPolicy(contactPolicy),
		FocusState:        focusState,
		LiveContactPolicy: core.ContactPolicy(liveContactPolicy),
		FocusStateUpdated: focusStateUpdatedTime,
		CreatedAt:         createdAtTime,
		LastSeen:          lastSeenTime,
	}, nil
}

// --- Contact policy methods ---

func (s *Store) SetContactPolicy(_ context.Context, agentID string, policy core.ContactPolicy) error {
	res, err := s.db.Exec(`UPDATE agents SET contact_policy=? WHERE id=?`, string(policy), agentID)
	if err != nil {
		return fmt.Errorf("set contact policy: %w", err)
	}
	rows, _ := res.RowsAffected()
	if rows == 0 {
		return fmt.Errorf("agent not found")
	}
	return nil
}

func (s *Store) GetContactPolicy(_ context.Context, agentID string) (core.ContactPolicy, error) {
	var policy string
	err := s.db.QueryRow(`SELECT contact_policy FROM agents WHERE id=?`, agentID).Scan(&policy)
	if err != nil {
		if err == sql.ErrNoRows {
			return core.PolicyOpen, nil
		}
		return core.PolicyOpen, fmt.Errorf("get contact policy: %w", err)
	}
	if policy == "" {
		return core.PolicyOpen, nil
	}
	return core.ContactPolicy(policy), nil
}

func (s *Store) SetAgentFocusState(_ context.Context, agentID, state string) error {
	if state == "" {
		state = core.FocusStateUnknown
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	res, err := s.db.Exec(`UPDATE agents SET focus_state=?, focus_state_updated=? WHERE id=?`, state, now, agentID)
	if err != nil {
		return fmt.Errorf("set agent focus state: %w", err)
	}
	rows, _ := res.RowsAffected()
	if rows == 0 {
		return fmt.Errorf("agent not found")
	}
	return nil
}

func (s *Store) GetAgentFocusState(_ context.Context, agentID string) (string, time.Time, error) {
	var state string
	var updatedStr string
	err := s.db.QueryRow(`SELECT focus_state, focus_state_updated FROM agents WHERE id=?`, agentID).Scan(&state, &updatedStr)
	if err != nil {
		if err == sql.ErrNoRows {
			return core.FocusStateUnknown, time.Time{}, nil
		}
		return core.FocusStateUnknown, time.Time{}, fmt.Errorf("get agent focus state: %w", err)
	}
	if updatedStr == "" {
		return core.FocusStateUnknown, time.Time{}, nil
	}
	updatedAt, err := time.Parse(time.RFC3339Nano, updatedStr)
	if err != nil {
		return core.FocusStateUnknown, time.Time{}, nil
	}
	if time.Since(updatedAt) > StalenessFocusThreshold {
		return core.FocusStateUnknown, updatedAt, nil
	}
	if state == "" {
		state = core.FocusStateUnknown
	}
	return state, updatedAt, nil
}

func (s *Store) GetLiveContactPolicy(_ context.Context, agentID string) (core.ContactPolicy, error) {
	var policy string
	err := s.db.QueryRow(`SELECT live_contact_policy FROM agents WHERE id=?`, agentID).Scan(&policy)
	if err != nil {
		if err == sql.ErrNoRows {
			return core.PolicyContactsOnly, nil
		}
		return core.PolicyContactsOnly, fmt.Errorf("get live contact policy: %w", err)
	}
	if policy == "" {
		return core.PolicyContactsOnly, nil
	}
	return core.ContactPolicy(policy), nil
}

func (s *Store) SetLiveContactPolicy(_ context.Context, agentID string, policy core.ContactPolicy) error {
	res, err := s.db.Exec(`UPDATE agents SET live_contact_policy=? WHERE id=?`, string(policy), agentID)
	if err != nil {
		return fmt.Errorf("set live contact policy: %w", err)
	}
	rows, _ := res.RowsAffected()
	if rows == 0 {
		return fmt.Errorf("agent not found")
	}
	return nil
}

func (s *Store) ListPendingPokes(_ context.Context, project, recipient string) ([]storage.PendingPoke, error) {
	rows, err := s.db.Query(
		`SELECT message_id, sender, body, created_at FROM pending_pokes
		 WHERE project = ? AND recipient = ? AND surfaced_at IS NULL
		 ORDER BY created_at ASC`,
		project, recipient,
	)
	if err != nil {
		return nil, fmt.Errorf("list pending pokes: %w", err)
	}
	defer rows.Close()

	var out []storage.PendingPoke
	for rows.Next() {
		var poke storage.PendingPoke
		var createdAt string
		if err := rows.Scan(&poke.MessageID, &poke.Sender, &poke.Body, &createdAt); err != nil {
			return nil, fmt.Errorf("scan pending poke: %w", err)
		}
		poke.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdAt)
		out = append(out, poke)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("pending poke rows: %w", err)
	}
	return out, nil
}

func (s *Store) MarkPokeSurfaced(_ context.Context, project, recipient, messageID string) error {
	_, err := s.db.Exec(
		`UPDATE pending_pokes SET surfaced_at = ?
		 WHERE project = ? AND recipient = ? AND message_id = ? AND surfaced_at IS NULL`,
		time.Now().UTC().Format(time.RFC3339Nano), project, recipient, messageID,
	)
	if err != nil {
		return fmt.Errorf("mark poke surfaced: %w", err)
	}
	return nil
}

func (s *Store) MarkMessageInjected(_ context.Context, project, messageID, recipient string) error {
	_, err := s.db.Exec(
		`UPDATE message_recipients SET injected_at = ?
		 WHERE project = ? AND message_id = ? AND agent_id = ?`,
		time.Now().UTC().Format(time.RFC3339Nano), project, messageID, recipient,
	)
	if err != nil {
		return fmt.Errorf("mark message injected: %w", err)
	}
	return nil
}

func (s *Store) LiveTransportEnabled(_ context.Context) (bool, error) {
	var enabled int
	err := s.db.QueryRow(`SELECT live_transport_enabled FROM config WHERE id = 1`).Scan(&enabled)
	if err != nil {
		if err == sql.ErrNoRows {
			return true, nil
		}
		return true, fmt.Errorf("read feature flag: %w", err)
	}
	return enabled == 1, nil
}

func (s *Store) SetLiveTransportEnabled(_ context.Context, enabled bool) error {
	value := 0
	if enabled {
		value = 1
	}
	if _, err := s.db.Exec(`UPDATE config SET live_transport_enabled = ? WHERE id = 1`, value); err != nil {
		return fmt.Errorf("set feature flag: %w", err)
	}
	return nil
}

func (s *Store) AddContact(_ context.Context, agentID, contactAgentID string) error {
	_, err := s.db.Exec(
		`INSERT OR IGNORE INTO agent_contacts (agent_id, contact_agent_id, created_at) VALUES (?, ?, ?)`,
		agentID, contactAgentID, time.Now().UTC().Format(time.RFC3339Nano),
	)
	if err != nil {
		return fmt.Errorf("add contact: %w", err)
	}
	return nil
}

func (s *Store) RemoveContact(_ context.Context, agentID, contactAgentID string) error {
	_, err := s.db.Exec(`DELETE FROM agent_contacts WHERE agent_id=? AND contact_agent_id=?`, agentID, contactAgentID)
	if err != nil {
		return fmt.Errorf("remove contact: %w", err)
	}
	return nil
}

func (s *Store) ListContacts(_ context.Context, agentID string) ([]string, error) {
	rows, err := s.db.Query(`SELECT contact_agent_id FROM agent_contacts WHERE agent_id=?`, agentID)
	if err != nil {
		return nil, fmt.Errorf("list contacts: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var contact string
		if err := rows.Scan(&contact); err != nil {
			return nil, fmt.Errorf("scan contact: %w", err)
		}
		out = append(out, contact)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("contacts rows: %w", err)
	}
	return out, nil
}

func (s *Store) IsContact(_ context.Context, agentID, senderID string) (bool, error) {
	var exists int
	err := s.db.QueryRow(
		`SELECT 1 FROM agent_contacts WHERE agent_id=? AND contact_agent_id=? LIMIT 1`,
		agentID, senderID,
	).Scan(&exists)
	if err != nil {
		if err == sql.ErrNoRows {
			return false, nil
		}
		return false, fmt.Errorf("is contact: %w", err)
	}
	return true, nil
}

func (s *Store) HasReservationOverlap(_ context.Context, project, agentA, agentB string) (bool, error) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	// Fetch active reservations for both agents
	reservationsA, err := s.activeReservationPatterns(project, agentA, now)
	if err != nil {
		return false, err
	}
	if len(reservationsA) == 0 {
		return false, nil
	}
	reservationsB, err := s.activeReservationPatterns(project, agentB, now)
	if err != nil {
		return false, err
	}
	// Check pairwise overlap using existing glob package
	for _, patA := range reservationsA {
		for _, patB := range reservationsB {
			if overlaps, err := glob.PatternsOverlap(patA, patB); err == nil && overlaps {
				return true, nil
			}
		}
	}
	return false, nil
}

func (s *Store) activeReservationPatterns(project, agentID, now string) ([]string, error) {
	rows, err := s.db.Query(
		`SELECT path_pattern FROM file_reservations
		 WHERE project=? AND agent_id=? AND released_at IS NULL AND expires_at > ?`,
		project, agentID, now,
	)
	if err != nil {
		return nil, fmt.Errorf("reservation patterns: %w", err)
	}
	defer rows.Close()
	var patterns []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, fmt.Errorf("scan pattern: %w", err)
		}
		patterns = append(patterns, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("patterns rows: %w", err)
	}
	return patterns, nil
}

func (s *Store) IsThreadParticipant(_ context.Context, project, threadID, agent string) (bool, error) {
	var exists int
	err := s.db.QueryRow(
		`SELECT 1 FROM thread_index WHERE project=? AND thread_id=? AND agent=? LIMIT 1`,
		project, threadID, agent,
	).Scan(&exists)
	if err != nil {
		if err == sql.ErrNoRows {
			return false, nil
		}
		return false, fmt.Errorf("is thread participant: %w", err)
	}
	return true, nil
}

// migrateMessagesMetadata adds cc_json, bcc_json, subject, importance, ack_required columns to messages table
func migrateMessagesMetadata(db *sql.DB) error {
	if !tableExists(db, "messages") {
		return nil
	}
	// Check if new columns already exist
	if tableHasColumn(db, "messages", "subject") {
		return nil
	}
	// Add new columns one at a time
	cols := []struct {
		name string
		def  string
	}{
		{"cc_json", "TEXT"},
		{"bcc_json", "TEXT"},
		{"subject", "TEXT"},
		{"importance", "TEXT"},
		{"ack_required", "INTEGER NOT NULL DEFAULT 0"},
	}
	for _, col := range cols {
		if !tableHasColumn(db, "messages", col.name) {
			if _, err := db.Exec(fmt.Sprintf("ALTER TABLE messages ADD COLUMN %s %s", col.name, col.def)); err != nil {
				return fmt.Errorf("add column %s: %w", col.name, err)
			}
		}
	}
	return nil
}

func migrateMessageTransport(db *sql.DB) error {
	if !tableExists(db, "messages") {
		return nil
	}
	if !tableHasColumn(db, "messages", "transport") {
		if _, err := db.Exec(`ALTER TABLE messages ADD COLUMN transport TEXT NOT NULL DEFAULT 'async'`); err != nil {
			return fmt.Errorf("add transport column: %w", err)
		}
	}
	return nil
}

func migrateMessageRecipientsInjectedAt(db *sql.DB) error {
	if !tableExists(db, "message_recipients") {
		return nil
	}
	if !tableHasColumn(db, "message_recipients", "injected_at") {
		if _, err := db.Exec(`ALTER TABLE message_recipients ADD COLUMN injected_at TEXT`); err != nil {
			return fmt.Errorf("add injected_at column: %w", err)
		}
	}
	return nil
}

func migratePendingPokes(db *sql.DB) error {
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS pending_pokes (
		project TEXT NOT NULL,
		recipient TEXT NOT NULL,
		message_id TEXT NOT NULL,
		sender TEXT NOT NULL,
		body TEXT NOT NULL,
		created_at TEXT NOT NULL,
		surfaced_at TEXT,
		PRIMARY KEY (project, recipient, message_id)
	)`); err != nil {
		return fmt.Errorf("create pending_pokes: %w", err)
	}
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_pending_pokes_unread ON pending_pokes(project, recipient, surfaced_at)`); err != nil {
		return fmt.Errorf("create pending_pokes index: %w", err)
	}
	return nil
}

func migrateConfigTable(db *sql.DB) error {
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS config (
		id INTEGER PRIMARY KEY CHECK (id = 1),
		live_transport_enabled INTEGER NOT NULL DEFAULT 1
	)`); err != nil {
		return fmt.Errorf("create config: %w", err)
	}
	if _, err := db.Exec(`INSERT OR IGNORE INTO config (id, live_transport_enabled) VALUES (1, 1)`); err != nil {
		return fmt.Errorf("seed config row: %w", err)
	}
	return nil
}

// insertRecipientsTx adds recipients to the message_recipients table within a transaction
func (s *Store) insertRecipientsTx(tx *sql.Tx, project, messageID string, agents []string, kind string) error {
	for _, agent := range agents {
		if _, err := tx.Exec(
			`INSERT INTO message_recipients (project, message_id, agent_id, kind)
			 VALUES (?, ?, ?, ?)
			 ON CONFLICT(project, message_id, agent_id) DO NOTHING`,
			project, messageID, agent, kind,
		); err != nil {
			return fmt.Errorf("insert recipient %s: %w", agent, err)
		}
	}
	return nil
}

// Set milestones once. An acknowledgment implies read and completion implies
// acceptance. Late or repeated legacy actions cannot lower the state.
func advanceRecipient(db interface {
	Exec(string, ...any) (sql.Result, error)
}, project, messageID, agentID string, action core.EventType, at time.Time) error {
	now := at.UTC().Format(time.RFC3339Nano)
	res, err := db.Exec(`UPDATE message_recipients SET
		read_at=COALESCE(read_at,ack_at,?),
		ack_at=CASE WHEN ? THEN COALESCE(ack_at,?) ELSE ack_at END,
		completed_at=CASE WHEN ? THEN COALESCE(completed_at,?) ELSE completed_at END
		WHERE project=? AND message_id=? AND agent_id=?`,
		now, action != core.EventMessageRead, now, action == core.EventMessageCompleted, now, project, messageID, agentID)
	if err != nil {
		return fmt.Errorf("advance recipient: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return core.ErrNotRecipient
	}
	return nil
}

func (s *Store) MarkRead(_ context.Context, project, messageID, agentID string) error {
	return advanceRecipient(s.db, project, messageID, agentID, core.EventMessageRead, time.Now())
}

func (s *Store) MarkAck(_ context.Context, project, messageID, agentID string) error {
	return advanceRecipient(s.db, project, messageID, agentID, core.EventMessageAck, time.Now())
}

// RecipientStatus returns the read/ack status for all recipients of a message
func (s *Store) RecipientStatus(_ context.Context, project, messageID string) (map[string]*core.RecipientStatus, error) {
	rows, err := s.db.Query(
		`SELECT agent_id, kind, COALESCE(read_at,ack_at), ack_at, completed_at FROM message_recipients WHERE project = ? AND message_id = ?`,
		project, messageID,
	)
	if err != nil {
		return nil, fmt.Errorf("query recipients: %w", err)
	}
	defer rows.Close()

	result := make(map[string]*core.RecipientStatus)
	for rows.Next() {
		var (
			agentID, kind              string
			readAt, ackAt, completedAt sql.NullString
		)
		if err := rows.Scan(&agentID, &kind, &readAt, &ackAt, &completedAt); err != nil {
			return nil, fmt.Errorf("scan recipient: %w", err)
		}
		status := &core.RecipientStatus{
			AgentID: agentID,
			Kind:    kind,
		}
		if readAt.Valid {
			t, _ := time.Parse(time.RFC3339Nano, readAt.String)
			status.ReadAt = &t
		}
		if ackAt.Valid {
			t, _ := time.Parse(time.RFC3339Nano, ackAt.String)
			status.AckAt = &t
		}
		if completedAt.Valid {
			t, _ := time.Parse(time.RFC3339Nano, completedAt.String)
			status.CompletedAt = &t
		}
		result[agentID] = status
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows: %w", err)
	}
	return result, nil
}

// InboxCounts returns the total and unread message counts for an agent.
// Both counts are read within a single transaction for snapshot consistency.
func (s *Store) InboxCounts(_ context.Context, project, agentID string) (total int, unread int, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, 0, fmt.Errorf("begin inbox counts: %w", err)
	}
	defer tx.Rollback()

	// Total count from inbox_index
	if err := tx.QueryRow(
		`SELECT COUNT(*) FROM inbox_index WHERE project = ? AND agent = ?`,
		project, agentID,
	).Scan(&total); err != nil {
		return 0, 0, fmt.Errorf("count total: %w", err)
	}

	// Unread count from message_recipients (where read_at IS NULL)
	if err := tx.QueryRow(
		`SELECT COUNT(*) FROM message_recipients WHERE project = ? AND agent_id = ? AND read_at IS NULL AND ack_at IS NULL`,
		project, agentID,
	).Scan(&unread); err != nil {
		return 0, 0, fmt.Errorf("count unread: %w", err)
	}

	return total, unread, nil
}

// InboxStaleAcks returns messages requiring ack that haven't been acked within ttlSeconds.
func (s *Store) InboxStaleAcks(_ context.Context, project, agentID string, ttlSeconds, limit int) ([]core.StaleAck, error) {
	if limit <= 0 {
		limit = 20
	}
	if limit > 1000 {
		limit = 1000
	}
	// Join messages with message_recipients to find ack-required messages
	// where ack_at IS NULL and the message is older than ttlSeconds.
	query := `SELECT m.message_id, m.thread_id, m.project, m.from_agent, m.to_json,
		COALESCE(m.cc_json, '[]'), COALESCE(m.bcc_json, '[]'), COALESCE(m.subject, ''),
		m.body, COALESCE(m.importance, ''), COALESCE(m.topic, ''), COALESCE(m.transport, 'async'), m.created_at,
		r.kind, r.read_at
	 FROM message_recipients r
	 JOIN messages m ON m.project = r.project AND m.message_id = r.message_id
	 WHERE r.project = ? AND r.agent_id = ?
	   AND m.ack_required = 1
	   AND r.ack_at IS NULL
	   AND (strftime('%s', 'now') - strftime('%s', m.created_at)) >= ?
	 ORDER BY m.created_at ASC
	 LIMIT ?`
	rows, err := s.db.Query(query, project, agentID, ttlSeconds, limit)
	if err != nil {
		return nil, fmt.Errorf("query stale acks: %w", err)
	}
	defer rows.Close()

	now := time.Now().UTC()
	var out []core.StaleAck
	for rows.Next() {
		var (
			msgID, threadID, proj, fromAgent                   string
			toJSON, ccJSON, bccJSON, subject, body, importance string
			topic, transport, createdAtStr, kind               string
			readAt                                             sql.NullString
		)
		if err := rows.Scan(&msgID, &threadID, &proj, &fromAgent,
			&toJSON, &ccJSON, &bccJSON, &subject,
			&body, &importance, &topic, &transport, &createdAtStr,
			&kind, &readAt); err != nil {
			return nil, fmt.Errorf("scan stale ack: %w", err)
		}
		var to, cc, bcc []string
		_ = json.Unmarshal([]byte(toJSON), &to)
		_ = json.Unmarshal([]byte(ccJSON), &cc)
		_ = json.Unmarshal([]byte(bccJSON), &bcc)
		createdAt, _ := time.Parse(time.RFC3339Nano, createdAtStr)

		sa := core.StaleAck{
			Message: core.Message{
				ID:          msgID,
				ThreadID:    threadID,
				Project:     proj,
				From:        fromAgent,
				To:          to,
				CC:          cc,
				BCC:         bcc,
				Subject:     subject,
				Topic:       topic,
				Body:        body,
				Importance:  importance,
				Transport:   core.TransportOrDefault(core.TransportMode(transport)),
				AckRequired: true,
				CreatedAt:   createdAt,
			},
			Kind:       kind,
			AgeSeconds: int(now.Sub(createdAt).Seconds()),
		}
		if readAt.Valid {
			t, _ := time.Parse(time.RFC3339Nano, readAt.String)
			sa.ReadAt = &t
		}
		out = append(out, sa)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows: %w", err)
	}
	return out, nil
}

// Reserve creates a new file reservation
func (s *Store) Reserve(_ context.Context, r core.Reservation) (*core.Reservation, error) {
	if r.ID == "" {
		r.ID = uuid.NewString()
	}
	now := time.Now().UTC()
	r.CreatedAt = now
	if r.TTL == 0 {
		r.TTL = 30 * time.Minute // Default TTL
	}
	// Cap TTL to maximum allowed
	if r.TTL > MaxReservationTTL {
		r.TTL = MaxReservationTTL
	}
	r.ExpiresAt = now.Add(r.TTL) // Negative TTL will create already-expired reservation

	// Validate pattern complexity to prevent NFA state explosion.
	if err := glob.ValidateComplexity(r.PathPattern); err != nil {
		return nil, fmt.Errorf("invalid reservation pattern %q: %w", r.PathPattern, err)
	}

	// Validate the incoming pattern early so callers get deterministic failures.
	if _, err := glob.PatternsOverlap(r.PathPattern, r.PathPattern); err != nil {
		return nil, fmt.Errorf("invalid reservation pattern %q: %w", r.PathPattern, err)
	}

	exclusive := 0
	if r.Exclusive {
		exclusive = 1
	}

	// IMMEDIATE transaction: acquires write lock immediately so per-agent count
	// check is not vulnerable to TOCTOU with concurrent Reserve() calls.
	tx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return nil, fmt.Errorf("begin reservation tx: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()

	// Sweep expired reservations (opportunistic cleanup, same transaction)
	_, _ = tx.Exec(
		`UPDATE file_reservations SET released_at = ? WHERE project = ? AND released_at IS NULL AND expires_at <= ?`,
		now.Format(time.RFC3339Nano), r.Project, now.Format(time.RFC3339Nano),
	)

	// Per-agent limit check
	var activeCount int
	err = tx.QueryRow(
		`SELECT COUNT(*) FROM file_reservations WHERE agent_id = ? AND project = ? AND released_at IS NULL AND expires_at > ?`,
		r.AgentID, r.Project, now.Format(time.RFC3339Nano),
	).Scan(&activeCount)
	if err != nil {
		return nil, fmt.Errorf("count agent reservations: %w", err)
	}
	if activeCount >= MaxReservationsPerAgent {
		return nil, fmt.Errorf("agent %q has %d active reservations (max %d): release existing reservations first",
			r.AgentID, activeCount, MaxReservationsPerAgent)
	}

	activeRows, err := tx.Query(
		`SELECT r.id, r.agent_id, COALESCE(a.name, r.agent_id), r.path_pattern, r.exclusive, r.reason, r.expires_at
		 FROM file_reservations r
		 LEFT JOIN agents a ON r.agent_id = a.id
		 WHERE r.project = ? AND r.released_at IS NULL AND r.expires_at > ? AND r.agent_id != ?`,
		r.Project, now.Format(time.RFC3339Nano), r.AgentID,
	)
	if err != nil {
		return nil, fmt.Errorf("query active reservations: %w", err)
	}
	defer activeRows.Close()

	var conflicts []core.ConflictDetail
	for activeRows.Next() {
		var (
			existingID      string
			existingAgentID string
			existingName    string
			existingPattern string
			existingExcl    int
			existingReason  sql.NullString
			existingExpires string
		)
		if err := activeRows.Scan(&existingID, &existingAgentID, &existingName, &existingPattern, &existingExcl, &existingReason, &existingExpires); err != nil {
			return nil, fmt.Errorf("scan active reservation: %w", err)
		}
		// Shared reservations can overlap each other.
		if !r.Exclusive && existingExcl == 0 {
			continue
		}
		overlap, err := glob.PatternsOverlap(r.PathPattern, existingPattern)
		if err != nil {
			return nil, fmt.Errorf("check reservation overlap against %q: %w", existingPattern, err)
		}
		if overlap {
			expiresAt, _ := time.Parse(time.RFC3339Nano, existingExpires)
			conflicts = append(conflicts, core.ConflictDetail{
				ReservationID: existingID,
				AgentID:       existingAgentID,
				AgentName:     existingName,
				Pattern:       existingPattern,
				Reason:        existingReason.String,
				ExpiresAt:     expiresAt,
			})
		}
	}
	if err := activeRows.Err(); err != nil {
		return nil, fmt.Errorf("iterate active reservations: %w", err)
	}
	if err := activeRows.Close(); err != nil {
		return nil, fmt.Errorf("close active reservations: %w", err)
	}
	if len(conflicts) > 0 {
		return nil, &core.ConflictError{Conflicts: conflicts}
	}

	_, err = tx.Exec(
		`INSERT INTO file_reservations (id, agent_id, project, path_pattern, exclusive, reason, created_at, expires_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ID, r.AgentID, r.Project, r.PathPattern, exclusive, r.Reason,
		r.CreatedAt.Format(time.RFC3339Nano), r.ExpiresAt.Format(time.RFC3339Nano),
	)
	if err != nil {
		return nil, fmt.Errorf("insert reservation: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit reservation tx: %w", err)
	}

	// Dual-write to Intercore coordination_locks (best-effort).
	if s.bridge != nil {
		ttlSec := int(r.TTL.Seconds())
		s.bridge.MirrorReserve(r.ID, r.AgentID, r.Project, r.PathPattern, r.Exclusive, r.Reason, ttlSec, r.CreatedAt, r.ExpiresAt)
	}

	return &r, nil
}

// GetReservation returns a reservation by ID
func (s *Store) GetReservation(_ context.Context, id string) (*core.Reservation, error) {
	var (
		res                  core.Reservation
		exclusive            int
		createdAt, expiresAt string
		releasedAt           sql.NullString
	)
	err := s.db.QueryRow(
		`SELECT id, agent_id, project, path_pattern, exclusive, reason, created_at, expires_at, released_at
		 FROM file_reservations
		 WHERE id = ?`,
		id,
	).Scan(
		&res.ID, &res.AgentID, &res.Project, &res.PathPattern, &exclusive, &res.Reason, &createdAt, &expiresAt, &releasedAt,
	)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, core.ErrNotFound
		}
		return nil, fmt.Errorf("get reservation: %w", err)
	}

	res.Exclusive = exclusive == 1
	res.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdAt)
	res.ExpiresAt, _ = time.Parse(time.RFC3339Nano, expiresAt)
	if releasedAt.Valid {
		t, _ := time.Parse(time.RFC3339Nano, releasedAt.String)
		res.ReleasedAt = &t
	}
	return &res, nil
}

// ReleaseReservation marks a reservation as released, enforcing agent ownership atomically
func (s *Store) ReleaseReservation(_ context.Context, id, agentID string) error {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	res, err := s.db.Exec(
		`UPDATE file_reservations SET released_at = ? WHERE id = ? AND agent_id = ? AND released_at IS NULL`,
		now, id, agentID,
	)
	if err != nil {
		return fmt.Errorf("release reservation: %w", err)
	}
	rows, _ := res.RowsAffected()
	if rows == 0 {
		return core.ErrNotFound
	}

	// Dual-write: mirror release to Intercore coordination_locks.
	if s.bridge != nil {
		s.bridge.MirrorRelease(id)
	}

	return nil
}

// ActiveReservations returns all non-expired, non-released reservations for a project
func (s *Store) ActiveReservations(_ context.Context, project string) ([]core.Reservation, error) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	rows, err := s.db.Query(
		`SELECT id, agent_id, project, path_pattern, exclusive, reason, created_at, expires_at
		 FROM file_reservations
		 WHERE project = ? AND released_at IS NULL AND expires_at > ?
		 ORDER BY created_at DESC`,
		project, now,
	)
	if err != nil {
		return nil, fmt.Errorf("query reservations: %w", err)
	}
	defer rows.Close()

	return s.scanReservations(rows)
}

// AgentReservations returns all reservations held by an agent (including expired but not released)
func (s *Store) AgentReservations(_ context.Context, agentID string) ([]core.Reservation, error) {
	rows, err := s.db.Query(
		`SELECT id, agent_id, project, path_pattern, exclusive, reason, created_at, expires_at, released_at
		 FROM file_reservations
		 WHERE agent_id = ?
		 ORDER BY created_at DESC`,
		agentID,
	)
	if err != nil {
		return nil, fmt.Errorf("query agent reservations: %w", err)
	}
	defer rows.Close()

	return s.scanReservationsWithRelease(rows)
}

func (s *Store) scanReservations(rows *sql.Rows) ([]core.Reservation, error) {
	var out []core.Reservation
	for rows.Next() {
		var (
			id, agentID, project, pattern, reason string
			exclusive                             int
			createdAt, expiresAt                  string
		)
		if err := rows.Scan(&id, &agentID, &project, &pattern, &exclusive, &reason, &createdAt, &expiresAt); err != nil {
			return nil, fmt.Errorf("scan reservation: %w", err)
		}
		created, _ := time.Parse(time.RFC3339Nano, createdAt)
		expires, _ := time.Parse(time.RFC3339Nano, expiresAt)
		out = append(out, core.Reservation{
			ID:          id,
			AgentID:     agentID,
			Project:     project,
			PathPattern: pattern,
			Exclusive:   exclusive == 1,
			Reason:      reason,
			CreatedAt:   created,
			ExpiresAt:   expires,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows: %w", err)
	}
	return out, nil
}

func (s *Store) scanReservationsWithRelease(rows *sql.Rows) ([]core.Reservation, error) {
	var out []core.Reservation
	for rows.Next() {
		var (
			id, agentID, project, pattern, reason string
			exclusive                             int
			createdAt, expiresAt                  string
			releasedAt                            sql.NullString
		)
		if err := rows.Scan(&id, &agentID, &project, &pattern, &exclusive, &reason, &createdAt, &expiresAt, &releasedAt); err != nil {
			return nil, fmt.Errorf("scan reservation: %w", err)
		}
		created, _ := time.Parse(time.RFC3339Nano, createdAt)
		expires, _ := time.Parse(time.RFC3339Nano, expiresAt)
		r := core.Reservation{
			ID:          id,
			AgentID:     agentID,
			Project:     project,
			PathPattern: pattern,
			Exclusive:   exclusive == 1,
			Reason:      reason,
			CreatedAt:   created,
			ExpiresAt:   expires,
		}
		if releasedAt.Valid {
			t, _ := time.Parse(time.RFC3339Nano, releasedAt.String)
			r.ReleasedAt = &t
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows: %w", err)
	}
	return out, nil
}

// CheckConflicts returns active reservations that would conflict with the given pattern.
func (s *Store) CheckConflicts(_ context.Context, project, pathPattern string, exclusive bool) ([]core.ConflictDetail, error) {
	if err := glob.ValidateComplexity(pathPattern); err != nil {
		return nil, fmt.Errorf("invalid pattern %q: %w", pathPattern, err)
	}

	now := time.Now().UTC()
	rows, err := s.db.Query(
		`SELECT r.id, r.agent_id, COALESCE(a.name, r.agent_id), r.path_pattern, r.exclusive, r.reason, r.expires_at
		 FROM file_reservations r
		 LEFT JOIN agents a ON r.agent_id = a.id
		 WHERE r.project = ? AND r.released_at IS NULL AND r.expires_at > ?`,
		project, now.Format(time.RFC3339Nano),
	)
	if err != nil {
		return nil, fmt.Errorf("query active reservations: %w", err)
	}
	defer rows.Close()

	var conflicts []core.ConflictDetail
	for rows.Next() {
		var (
			id, agentID, name, pattern string
			excl                       int
			reasonNull                 sql.NullString
			expiresStr                 string
		)
		if err := rows.Scan(&id, &agentID, &name, &pattern, &excl, &reasonNull, &expiresStr); err != nil {
			return nil, fmt.Errorf("scan: %w", err)
		}
		if !exclusive && excl == 0 {
			continue // shared-shared is always allowed
		}
		overlap, err := glob.PatternsOverlap(pathPattern, pattern)
		if err != nil {
			continue // skip invalid patterns
		}
		if overlap {
			expiresAt, _ := time.Parse(time.RFC3339Nano, expiresStr)
			conflicts = append(conflicts, core.ConflictDetail{
				ReservationID: id,
				AgentID:       agentID,
				AgentName:     name,
				Pattern:       pattern,
				Reason:        reasonNull.String,
				ExpiresAt:     expiresAt,
			})
		}
	}
	return conflicts, rows.Err()
}

// SweepExpired deletes unreleased reservations that have expired and whose
// owning agent has not heartbeated recently. Returns deleted reservations.
func (s *Store) SweepExpired(_ context.Context, expiredBefore time.Time, heartbeatAfter time.Time) ([]core.Reservation, error) {
	rows, err := s.db.Query(
		`DELETE FROM file_reservations
		 WHERE released_at IS NULL
		   AND expires_at < ?
		   AND agent_id NOT IN (
		     SELECT id FROM agents WHERE last_seen > ?
		   )
		 RETURNING id, agent_id, project, path_pattern, exclusive, reason, created_at, expires_at`,
		expiredBefore.Format(time.RFC3339Nano),
		heartbeatAfter.Format(time.RFC3339Nano),
	)
	if err != nil {
		return nil, fmt.Errorf("sweep expired reservations: %w", err)
	}
	defer rows.Close()

	return s.scanReservations(rows)
}

// Ping must acquire the service's writer and commit a change. A read can
// succeed even when another process has held the write lock indefinitely.
func (s *Store) Ping(ctx context.Context) error {
	ql, ok := s.db.(*queryLogger)
	if !ok {
		return fmt.Errorf("store backed by unexpected handle type")
	}
	conn, err := ql.inner.Conn(ctx)
	if err != nil {
		return err
	}
	// SQLite lock waits and fsync may outlast context cancellation. Only
	// start a worker after acquiring the sole connection, so a stalled
	// disk cannot accumulate workers. Finish cleanup even if HTTP times out.
	done := make(chan error, 1)
	go func() {
		err := probeWrite(conn)
		conn.Close()
		done <- err
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-done:
		return err
	}
}

func probeWrite(conn *sql.Conn) (err error) {
	ctx := context.Background()
	// Don't tie up the writer for the normal five-second busy timeout.
	var previous int
	if err := conn.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&previous); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "PRAGMA busy_timeout=350"); err != nil {
		return err
	}
	defer func() {
		_, restore := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA busy_timeout=%d", previous))
		if err == nil {
			err = restore
		}
	}()

	// An explicit BEGIN also rejects a pooled connection that is already
	// inside an orphan transaction. Never commit someone else's writes.
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO write_probe(id, bit) VALUES(1, 0)
		ON CONFLICT(id) DO UPDATE SET bit = 1 - bit`); err != nil {
		return err
	}
	return tx.Commit()
}

// Close checkpoints the WAL and closes the database connection.
func (s *Store) Close() error {
	if ql, ok := s.db.(*queryLogger); ok {
		_, _ = ql.inner.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
		return ql.inner.Close()
	}
	return nil
}

// migrateDomainVersions adds version columns to domain tables (specs, epics, stories, tasks)
func migrateDomainVersions(db *sql.DB) error {
	tables := []string{"specs", "epics", "stories", "tasks"}
	for _, table := range tables {
		if !tableExists(db, table) {
			continue
		}
		if tableHasColumn(db, table, "version") {
			continue
		}
		if _, err := db.Exec(fmt.Sprintf("ALTER TABLE %s ADD COLUMN version INTEGER NOT NULL DEFAULT 1", table)); err != nil {
			return fmt.Errorf("add version column to %s: %w", table, err)
		}
	}
	return nil
}

// migrateWindowIdentities creates the window_identities table if it doesn't exist.
func migrateWindowIdentities(db *sql.DB) error {
	_, err := db.Exec(`CREATE TABLE IF NOT EXISTS window_identities (
		id TEXT PRIMARY KEY,
		project TEXT NOT NULL,
		window_uuid TEXT NOT NULL,
		agent_id TEXT NOT NULL,
		display_name TEXT NOT NULL,
		tmux_target TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL,
		last_active_at TEXT NOT NULL,
		expires_at TEXT,
		UNIQUE(project, window_uuid)
	)`)
	if err != nil {
		return fmt.Errorf("create window_identities: %w", err)
	}
	// Index kept for query performance on the unique constraint columns.
	_, err = db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS uq_window_project
		ON window_identities(project, window_uuid)`)
	if err != nil {
		return fmt.Errorf("create window identity index: %w", err)
	}
	return nil
}

func migrateWindowTmuxTarget(db *sql.DB) error {
	if !tableExists(db, "window_identities") {
		return nil
	}
	if !tableHasColumn(db, "window_identities", "tmux_target") {
		if _, err := db.Exec(`ALTER TABLE window_identities ADD COLUMN tmux_target TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("add tmux_target column: %w", err)
		}
	}
	return nil
}

// UpsertWindowIdentity inserts or updates a window identity by (project, window_uuid).
// On conflict, it updates agent_id, display_name, and touches last_active_at.
// The insert and read-back are wrapped in a transaction for atomicity.
func (s *Store) UpsertWindowIdentity(ctx context.Context, wi core.WindowIdentity) (*core.WindowIdentity, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin upsert window tx: %w", err)
	}
	defer tx.Rollback()

	result, err := upsertWindowIdentityTx(ctx, tx, wi)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit upsert window tx: %w", err)
	}
	return result, nil
}

// UpsertWindowIdentityWithToken validates the caller's registration token before
// allowing a window identity to be created or updated for an agent.
func (s *Store) UpsertWindowIdentityWithToken(ctx context.Context, wi core.WindowIdentity, token string) (*core.WindowIdentity, error) {
	if strings.TrimSpace(token) == "" {
		return nil, fmt.Errorf("agent_token_mismatch")
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin upsert window tx: %w", err)
	}
	defer tx.Rollback()

	var agentID string
	err = tx.QueryRowContext(ctx, `SELECT id FROM agents WHERE token = ?`, token).Scan(&agentID)
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("agent_token_mismatch")
	}
	if err != nil {
		return nil, fmt.Errorf("lookup agent token: %w", err)
	}
	if agentID != wi.AgentID {
		return nil, fmt.Errorf("agent_token_mismatch")
	}

	result, err := upsertWindowIdentityTx(ctx, tx, wi)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit upsert window tx: %w", err)
	}
	return result, nil
}

func upsertWindowIdentityTx(ctx context.Context, tx *sql.Tx, wi core.WindowIdentity) (*core.WindowIdentity, error) {
	now := time.Now().UTC()
	if wi.ID == "" {
		wi.ID = uuid.NewString()
	}
	if wi.CreatedAt.IsZero() {
		wi.CreatedAt = now
	}
	wi.LastActiveAt = now

	var expiresAt sql.NullString
	if wi.ExpiresAt != nil {
		expiresAt = sql.NullString{String: wi.ExpiresAt.Format(time.RFC3339Nano), Valid: true}
	}

	_, err := tx.ExecContext(ctx, `INSERT INTO window_identities (id, project, window_uuid, agent_id, display_name, tmux_target, created_at, last_active_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(project, window_uuid) DO UPDATE SET
			agent_id = excluded.agent_id,
			display_name = excluded.display_name,
			tmux_target = excluded.tmux_target,
			last_active_at = excluded.last_active_at,
			expires_at = NULL`,
		wi.ID, wi.Project, wi.WindowUUID, wi.AgentID, wi.DisplayName, wi.TmuxTarget,
		wi.CreatedAt.Format(time.RFC3339Nano), wi.LastActiveAt.Format(time.RFC3339Nano),
		expiresAt)
	if err != nil {
		return nil, fmt.Errorf("upsert window identity: %w", err)
	}

	// Read back the actual row within the same transaction for atomicity.
	row := tx.QueryRowContext(ctx, `SELECT id, project, window_uuid, agent_id, display_name, tmux_target, created_at, last_active_at, expires_at
		FROM window_identities
		WHERE project = ? AND window_uuid = ? AND (expires_at IS NULL OR expires_at > ?)`,
		wi.Project, wi.WindowUUID, now.Format(time.RFC3339Nano))

	result, err := scanWindowIdentityRow(row)
	if err != nil {
		return nil, fmt.Errorf("read-back window identity: %w", err)
	}
	return result, nil
}

// ListWindowIdentities returns non-expired window identities for a project.
func (s *Store) ListWindowIdentities(ctx context.Context, project string) ([]core.WindowIdentity, error) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	rows, err := s.db.Query(`SELECT id, project, window_uuid, agent_id, display_name, tmux_target, created_at, last_active_at, expires_at
		FROM window_identities
		WHERE project = ? AND (expires_at IS NULL OR expires_at > ?)
		ORDER BY last_active_at DESC`, project, now)
	if err != nil {
		return nil, fmt.Errorf("list window identities: %w", err)
	}
	defer rows.Close()

	var out []core.WindowIdentity
	for rows.Next() {
		wi, err := scanWindowIdentity(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *wi)
	}
	return out, rows.Err()
}

// ExpireWindowIdentity sets expires_at = now for a window identity.
// Uses Go-formatted RFC3339Nano timestamp for consistency with other timestamp storage.
func (s *Store) ExpireWindowIdentity(ctx context.Context, project, windowUUID string) error {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := s.db.Exec(`UPDATE window_identities SET expires_at = ?
		WHERE project = ? AND window_uuid = ?`, now, project, windowUUID)
	if err != nil {
		return fmt.Errorf("expire window identity: %w", err)
	}
	return nil
}

// LookupWindowIdentity finds a non-expired window identity by (project, window_uuid).
func (s *Store) LookupWindowIdentity(ctx context.Context, project, windowUUID string) (*core.WindowIdentity, error) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	row := s.db.QueryRow(`SELECT id, project, window_uuid, agent_id, display_name, tmux_target, created_at, last_active_at, expires_at
		FROM window_identities
		WHERE project = ? AND window_uuid = ? AND (expires_at IS NULL OR expires_at > ?)`,
		project, windowUUID, now)

	wi, err := scanWindowIdentityRow(row)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, fmt.Errorf("lookup window identity: %w", err)
	}
	return wi, nil
}

// scanWindowIdentity scans a WindowIdentity from a row set.
func scanWindowIdentity(rows *sql.Rows) (*core.WindowIdentity, error) {
	var (
		id, project, windowUUID, agentID, displayName, tmuxTarget string
		createdAt, lastActiveAt                                   string
		expiresAt                                                 sql.NullString
	)
	if err := rows.Scan(&id, &project, &windowUUID, &agentID, &displayName, &tmuxTarget, &createdAt, &lastActiveAt, &expiresAt); err != nil {
		return nil, fmt.Errorf("scan window identity: %w", err)
	}
	return parseWindowIdentity(id, project, windowUUID, agentID, displayName, tmuxTarget, createdAt, lastActiveAt, expiresAt)
}

// scanWindowIdentityRow scans a WindowIdentity from a single row.
func scanWindowIdentityRow(row *sql.Row) (*core.WindowIdentity, error) {
	var (
		id, project, windowUUID, agentID, displayName, tmuxTarget string
		createdAt, lastActiveAt                                   string
		expiresAt                                                 sql.NullString
	)
	if err := row.Scan(&id, &project, &windowUUID, &agentID, &displayName, &tmuxTarget, &createdAt, &lastActiveAt, &expiresAt); err != nil {
		return nil, err
	}
	return parseWindowIdentity(id, project, windowUUID, agentID, displayName, tmuxTarget, createdAt, lastActiveAt, expiresAt)
}

func parseWindowIdentity(id, project, windowUUID, agentID, displayName, tmuxTarget, createdAt, lastActiveAt string, expiresAt sql.NullString) (*core.WindowIdentity, error) {
	ca, err := time.Parse(time.RFC3339Nano, createdAt)
	if err != nil {
		return nil, fmt.Errorf("parse window created_at %q: %w", createdAt, err)
	}
	la, err := time.Parse(time.RFC3339Nano, lastActiveAt)
	if err != nil {
		return nil, fmt.Errorf("parse window last_active_at %q: %w", lastActiveAt, err)
	}
	wi := &core.WindowIdentity{
		ID:           id,
		Project:      project,
		WindowUUID:   windowUUID,
		AgentID:      agentID,
		DisplayName:  displayName,
		TmuxTarget:   tmuxTarget,
		CreatedAt:    ca,
		LastActiveAt: la,
	}
	if expiresAt.Valid {
		t, err := time.Parse(time.RFC3339Nano, expiresAt.String)
		if err != nil {
			return nil, fmt.Errorf("parse window expires_at %q: %w", expiresAt.String, err)
		}
		wi.ExpiresAt = &t
	}
	return wi, nil
}

// migrateAgentToken adds the token column to the agents table if missing.
func migrateAgentToken(db *sql.DB) error {
	if !tableExists(db, "agents") {
		return nil
	}
	if !tableHasColumn(db, "agents", "token") {
		if _, err := db.Exec(`ALTER TABLE agents ADD COLUMN token TEXT`); err != nil {
			return fmt.Errorf("add token column: %w", err)
		}
	}
	_, err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_agents_token ON agents(token) WHERE token IS NOT NULL AND token != ''`)
	if err != nil {
		return fmt.Errorf("create token index: %w", err)
	}
	return nil
}

// generateAgentToken creates a cryptographically random URL-safe token.
func generateAgentToken() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate agent token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// AgentForToken returns the agent ID bound to the given registration token.
func (s *Store) AgentForToken(_ context.Context, token string) (string, error) {
	if token == "" {
		return "", fmt.Errorf("empty token")
	}
	var agentID string
	err := s.db.QueryRow(`SELECT id FROM agents WHERE token = ?`, token).Scan(&agentID)
	if err == sql.ErrNoRows {
		return "", fmt.Errorf("token not found")
	}
	if err != nil {
		return "", fmt.Errorf("lookup agent token: %w", err)
	}
	return agentID, nil
}

func (s *Store) AgentProject(ctx context.Context, id string) (string, error) {
	var project string
	err := s.db.QueryRowContext(ctx, "SELECT project FROM agents WHERE id=?", id).Scan(&project)
	return project, err
}
