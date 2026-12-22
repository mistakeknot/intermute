package httpapi

import (
	"bufio"
	"context"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/mistakeknot/intermute/internal/storage/sqlite"
)

// Hold the write lock in a separate process until the parent closes stdin.
func TestHealthLockedDatabase(t *testing.T) {
	if path := os.Getenv("INTERMUTE_TEST_LOCK_DB"); path != "" {
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if _, err := db.Exec("BEGIN IMMEDIATE"); err != nil {
			t.Fatal(err)
		}
		fmt.Println("locked")
		io.Copy(io.Discard, os.Stdin)
		if _, err := db.Exec("ROLLBACK"); err != nil {
			t.Fatal(err)
		}
		return
	}
	path := filepath.Join(t.TempDir(), "locked.db")
	s, err := sqlite.New(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	h := NewDomainRouter(NewDomainService(s).WithPinger(s), nil, nil)
	check := func(want int) {
		t.Helper()
		start := time.Now()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/health", nil))
		if w.Code != want {
			t.Errorf("got %d, want %d", w.Code, want)
		}
		if d := time.Since(start); d > 2*healthPingTimeout {
			t.Errorf("health took %v", d)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestHealthLockedDatabase$")
	cmd.Env = append(os.Environ(), "INTERMUTE_TEST_LOCK_DB="+path)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		stdin.Close()
		if err := cmd.Wait(); err != nil {
			t.Errorf("lock holder: %v", err)
		}
	}()
	reader := bufio.NewReader(stdout)
	if line, err := reader.ReadString('\n'); err != nil || line != "locked\n" {
		t.Fatalf("writer failed: %q, %v", line, err)
	}
	check(http.StatusServiceUnavailable)
	stdin.Close()
	io.Copy(io.Discard, reader)
	check(http.StatusOK)
}
