package sqlite

import (
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"

	"github.com/mistakeknot/intermute/internal/core"
)

func TestInboxUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	// Use the previous recipient table, including an ack without a read.
	_, err = db.Exec(`CREATE TABLE message_recipients (
 project TEXT NOT NULL DEFAULT '', message_id TEXT NOT NULL, agent_id TEXT NOT NULL,
 kind TEXT NOT NULL DEFAULT 'to', read_at TEXT, ack_at TEXT, injected_at TEXT,
 PRIMARY KEY(project,message_id,agent_id));
 INSERT INTO message_recipients(project,message_id,agent_id,read_at,ack_at) VALUES
 ('p','old','a',NULL,NULL),
 ('p','old','b','2026-01-01T00:00:00Z',NULL),
 ('p','old','c',NULL,'2026-01-01T00:00:00Z');`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(schema); err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO messages(project,message_id,thread_id,from_agent,to_json,body,ack_required,created_at)
 VALUES('p','old','','source','["a","b","c"]','before',1,'2026-01-01T00:00:00Z');
 INSERT INTO inbox_index(project,agent,cursor,message_id) VALUES ('p','a',1,'old'),('p','b',1,'old'),('p','c',1,'old');`)
	if err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	verifyInboxUpgrade(t, path)
}

func verifyInboxUpgrade(t *testing.T, path string) {
	t.Helper()
	ctx := t.Context()
	for attempt := range 2 {
		s, err := New(path)
		if err != nil {
			t.Fatal(err)
		}
		for id, state := range map[string]string{"a": "recorded", "b": "read", "c": "accepted"} {
			msgs, err := s.InboxSince(ctx, "p", id, 0, 10)
			if err != nil || len(msgs) != 1 || msgs[0].Status != state || msgs[0].Body != "before" || msgs[0].Cursor != 1 {
				t.Fatalf("recipient %s: %+v %v", id, msgs, err)
			}
			stale, err := s.InboxStaleAcks(ctx, "p", id, 0, 10)
			wantStale := 1
			if id == "c" {
				wantStale = 0
			}
			if err != nil || len(stale) != wantStale {
				t.Fatalf("stale %s: %+v %v", id, stale, err)
			}
		}
		receipt, err := s.AppendKeyedMessage(ctx, core.Message{Project: "p", From: "source", To: []string{"next"}, Body: "after"}, "new-key")
		if err != nil || receipt.MessageID == "" || receipt.Replay != (attempt == 1) {
			t.Fatalf("receipt after upgrade: %+v %v", receipt, err)
		}
		var check string
		if err := s.db.QueryRow("PRAGMA integrity_check").Scan(&check); err != nil || check != "ok" {
			t.Fatalf("integrity: %s %v", check, err)
		}
		if err = s.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestConcurrentInboxReceipts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "race.db")
	var stores []*Store
	for range 2 {
		s, err := New(path)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		stores = append(stores, s)
	}
	ctx := t.Context()
	msg := core.Message{Project: "p", From: "s", To: []string{"a", "b"}, CC: []string{"c"}, BCC: []string{"d"}, Body: "body"}
	var wg sync.WaitGroup
	var created int
	var mu sync.Mutex
	var id string
	for i := range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			attempt := msg
			attempt.ID = fmt.Sprint(i)
			got, err := stores[i%2].AppendKeyedMessage(ctx, attempt, "key")
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			if !got.Replay {
				created++
			}
			if id == "" {
				id = got.MessageID
			}
			if got.Cursor != 1 || got.MessageID != id {
				t.Errorf("unexpected receipt %+v", got)
			}
		}()
	}
	wg.Wait()
	if created != 1 {
		t.Fatalf("created %d messages", created)
	}
	s := stores[0]
	hash := sha256.Sum256([]byte(msg.Body))
	var count int
	if err := s.db.QueryRow("SELECT count(*) FROM message_requests WHERE body_sha256=? AND cursor=1", hash[:]).Scan(&count); err != nil || count != 4 {
		t.Fatalf("claims: %d %v", count, err)
	}
	// A partial overlap must roll back the new recipient claim too.
	msg.ID = "next"
	msg.To = []string{"new", "d"}
	msg.CC = nil
	msg.BCC = nil
	if _, err := s.AppendKeyedMessage(ctx, msg, "key"); !errors.Is(err, core.ErrMessageConflict) {
		t.Fatalf("overlap: %v", err)
	}
	msg.To = []string{"new"}
	if _, err := s.AppendKeyedMessage(ctx, msg, "key"); err != nil {
		t.Fatal(err)
	}
	msg.Project = "other"
	if _, err := s.AppendKeyedMessage(ctx, msg, "key"); err != nil {
		t.Fatal(err)
	}
}
