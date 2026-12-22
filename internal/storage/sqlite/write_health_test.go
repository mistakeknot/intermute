package sqlite

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func healthStore(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "health.db")
	s, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, path
}

// A rollback-journal reader can block COMMIT even after all writes succeeded.
// database/sql considers the Tx done at that point, so deferred Rollback
// cannot rescue a driver that returns a still-locked connection to the pool.
func TestFailedCommitReleasesWriter(t *testing.T) {
	for _, mode := range []string{"DELETE", "WAL"} {
		t.Run(mode, func(t *testing.T) {
			s, path := healthStore(t)
			var got string
			if err := s.db.QueryRow("PRAGMA journal_mode=" + mode).Scan(&got); err != nil || !strings.EqualFold(got, mode) {
				t.Fatalf("mode %q: %v", got, err)
			}
			if _, err := s.db.Exec(`PRAGMA busy_timeout=10; PRAGMA foreign_keys=ON;
                CREATE TABLE parent(id INTEGER PRIMARY KEY);
                CREATE TABLE child(id INTEGER REFERENCES parent(id) DEFERRABLE INITIALLY DEFERRED)`); err != nil {
				t.Fatal(err)
			}
			peer, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			defer peer.Close()
			var reader *sql.Tx
			// WAL readers don't block writers. Force a deferred constraint failure instead.
			id, want := 1, "FOREIGN KEY"
			if mode == "DELETE" {
				id, want = 0, "SQLITE_BUSY"
				reader, err = peer.Begin()
				if err != nil {
					t.Fatal(err)
				}
				defer reader.Rollback()
				var n int
				if err := reader.QueryRow("SELECT count(*) FROM child").Scan(&n); err != nil {
					t.Fatal(err)
				}
			}
			tx, err := s.db.Begin()
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if _, err = tx.Exec("INSERT INTO parent VALUES(0)"); err != nil {
				t.Fatal(err)
			}
			if _, err = tx.Exec("INSERT INTO child VALUES(?)", id); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("expected %s at commit, got %v", want, err)
			}
			if reader != nil {
				if err := reader.Rollback(); err != nil {
					t.Fatal(err)
				}
			}
			if _, err = peer.Exec("INSERT INTO parent VALUES(0)"); err != nil {
				t.Errorf("failed commit blocked another writer or persisted changes: %v", err)
			}
			next, err := s.db.Begin()
			if err != nil {
				t.Fatalf("pool returned an open transaction: %v", err)
			}
			if err := next.Rollback(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestPingDuringStuckTransaction(t *testing.T) {
	s, _ := healthStore(t)
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.Exec("DELETE FROM file_reservations"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err = s.Ping(ctx); err == nil || ctx.Err() == nil {
		t.Fatalf("expected timeout waiting for pinned writer, got %v", err)
	}
	if err = tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err = s.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestPingRejectsOrphanTransaction(t *testing.T) {
	s, _ := healthStore(t)
	// Simulate a driver returning a connection with an uncommitted write.
	if _, err := s.db.Exec("BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	defer s.db.Exec("ROLLBACK")
	if err := s.Ping(context.Background()); err == nil {
		t.Fatal("healthy inside orphan transaction")
	}
}

// Check the result from another connection: acquiring the lock and rolling
// back would miss a failed commit. A timed-out probe must leave no lock or
// shortened busy timeout behind for normal writers.
func TestPingCommitsAndRestoresWriter(t *testing.T) {
	s, path := healthStore(t)
	peer, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for i := 0; i < 3; i++ {
		if err := s.Ping(ctx); err != nil {
			t.Fatal(err)
		}
		var bit int
		if err := peer.QueryRow("SELECT bit FROM write_probe WHERE id=1").Scan(&bit); err != nil || bit != i%2 {
			t.Fatalf("probe %d: bit=%d, err=%v", i, bit, err)
		}
	}
	if _, err := peer.Exec("BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	short, stop := context.WithTimeout(ctx, 50*time.Millisecond)
	defer stop()
	if err := s.Ping(short); err != context.DeadlineExceeded {
		t.Fatalf("expected deadline, got %v", err)
	}
	if _, err := peer.Exec("ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	var timeout int
	if err := s.db.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&timeout); err != nil || timeout != 5000 {
		t.Fatalf("busy_timeout=%d, err=%v", timeout, err)
	}
	if err := s.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := peer.Exec("UPDATE write_probe SET bit=0"); err != nil {
		t.Fatal(err)
	}
}
