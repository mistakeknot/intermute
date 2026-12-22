package httpapi

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mistakeknot/intermute/client"
	"github.com/mistakeknot/intermute/internal/auth"
	"github.com/mistakeknot/intermute/internal/core"
	"github.com/mistakeknot/intermute/internal/storage/sqlite"
)

type contractEnv struct {
	dbPath  string
	store   *sqlite.Store
	handler http.Handler
	live    fakeLiveDelivery
	agents  map[string]core.Agent
	ring    *auth.Keyring
}

func newContractEnv(t *testing.T, strict bool) *contractEnv {
	t.Helper()
	dir := t.TempDir()
	cfg := filepath.Join(dir, "auth.yaml")
	if err := os.WriteFile(cfg, []byte(fmt.Sprintf("default_policy:\n  require_agent_token: %t\nprojects:\n  p:\n    keys: [regular]\n    digest_keys: [digest]\n", strict)), 0600); err != nil {
		t.Fatal(err)
	}
	ring, err := auth.LoadKeyring(cfg)
	if err != nil {
		t.Fatal(err)
	}
	e := &contractEnv{dbPath: filepath.Join(dir, "messages.db"), ring: ring, agents: map[string]core.Agent{}}
	e.open(t)
	t.Cleanup(func() { e.store.Close() })
	for _, id := range []string{"a", "b", "c"} {
		a, err := e.store.RegisterAgent(t.Context(), core.Agent{ID: id, Name: id, Project: "p"})
		if err != nil {
			t.Fatal(err)
		}
		e.agents[id] = a
	}
	return e
}

func (e *contractEnv) open(t *testing.T) {
	t.Helper()
	st, err := sqlite.New(e.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	e.store = st
	svc := NewDomainService(sqlite.NewResilient(st)).WithLiveDelivery(&e.live)
	e.handler = NewDomainRouter(svc, nil, auth.Middleware(e.ring, st.AgentForToken))
}

func (e *contractEnv) call(t *testing.T, actor, path, body string, want int) string {
	t.Helper()
	method := http.MethodGet
	if body != "" {
		method = http.MethodPost
	}
	return e.request(t, method, actor, path, body, want)
}

func (e *contractEnv) request(t *testing.T, method, actor, path, body string, want int) string {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.RemoteAddr = "127.0.0.1:45678"
	switch actor {
	case "digest", "regular":
		req.Header.Set("Authorization", "Bearer "+actor)
	case "missing":
		req.Header.Set("X-Agent-ID", "a")
	case "unknown":
		req.Header.Set("X-Agent-ID", "a")
		req.Header.Set("X-Agent-Token", "unknown")
	case "mismatch":
		req.Header.Set("X-Agent-ID", "a")
		req.Header.Set("X-Agent-Token", e.agents["b"].Token)
	default:
		req.Header.Set("X-Agent-ID", actor)
		req.Header.Set("X-Agent-Token", e.agents[actor].Token)
	}
	w := httptest.NewRecorder()
	e.handler.ServeHTTP(w, req)
	if w.Code != want {
		t.Fatalf("%s %s as %q: got %d %s, want %d", method, path, actor, w.Code, w.Body.String(), want)
	}
	return w.Body.String()
}

const contractSend = `{"project":"p","from":"b","to":["a"],"body":"--- marker","ack_required":true,"transport":"async","request_key":"k"}`

func (e *contractEnv) send(t *testing.T, actor, body string) client.SendResponse {
	t.Helper()
	var result client.SendResponse
	raw := e.call(t, actor, "/api/messages", body, 200)
	if err := json.Unmarshal([]byte(raw), &result); err != nil || result.MessageID == "" || result.Cursor == 0 {
		t.Fatalf("send: %s (%v)", raw, err)
	}
	return result
}

func TestInboxStrictAccess(t *testing.T) {
	e := newContractEnv(t, true)
	msg := e.send(t, "b", contractSend)
	for _, actor := range []string{"", "missing", "unknown", "mismatch", "regular", "b"} {
		t.Run("read-"+actor, func(t *testing.T) {
			for _, suffix := range []string{"", "/counts", "/stale-acks"} {
				e.call(t, actor, "/api/inbox/a"+suffix+"?project=p", "", 403)
			}
		})
	}
	e.call(t, "a", "/api/messages", contractSend, 403)
	e.call(t, "b", "/api/inbox/pokes?project=p&agent=a", "", 403)
	e.call(t, "b", "/api/inbox/pokes/item/ack?project=p&agent=a", "{}", 403)
	e.call(t, "b", "/api/agents", fmt.Sprintf(`{"project":"p","session_id":%q}`, e.agents["a"].SessionID), 403)
	e.call(t, "a", "/api/broadcast", `{"from":"b","project":"p","topic":"news","body":"hello"}`, 403)
	base := "/api/messages/" + msg.MessageID
	for _, action := range []string{"read", "ack", "state"} {
		for _, actor := range []string{"b", "digest"} {
			e.call(t, actor, base+"/"+action+"?project=p", `{"agent":"a","state":"accepted"}`, 403)
			e.call(t, actor, base+"/"+action+"?project=p&agent=a", `{"state":"accepted"}`, 403)
			e.call(t, actor, base+"/"+action+"?project=p", `{"state":"completed"}`, 403)
		}
	}
	e.call(t, "digest", "/api/messages", contractSend, 403)
	e.call(t, "digest", "/api/inbox/a", "", 403)
	e.call(t, "digest", "/api/inbox/a/counts", "", 403)
	e.call(t, "digest", "/api/inbox/a/stale-acks?project=other", "", 403)
	e.call(t, "digest", "/api/inbox/pokes/stale-acks", "", 403)
	if raw := e.call(t, "digest", "/api/inbox/a/stale-acks?ttl_seconds=0", "", 200); !strings.Contains(raw, msg.MessageID) {
		t.Fatal(raw)
	}
	if counts := e.call(t, "a", "/api/inbox/a/counts?project=p", "", 200); !strings.Contains(counts, `"unread":1`) {
		t.Fatal(counts)
	}
	e.call(t, "a", base+"/state?project=p", `{"state":"unknown"}`, 400)
	e.call(t, "a", base+"/state?project=p&agent=b", `{"agent":"a","state":"accepted"}`, 403)
	e.call(t, "a", base+"/read?project=p", "{}", 200)
	e.call(t, "a", base+"/ack?project=p", "{}", 200)
	if raw := e.call(t, "a", "/api/inbox/a?project=p", "", 200); !strings.Contains(raw, `"state":"accepted"`) {
		t.Fatal(raw)
	}
	if raw := e.call(t, "digest", "/api/inbox/a/stale-acks?ttl_seconds=0", "", 200); strings.Contains(raw, msg.MessageID) {
		t.Fatal(raw)
	}
}

func TestInboxKeyedSend(t *testing.T) {
	e := newContractEnv(t, true)
	first := e.send(t, "b", contractSend)
	if got := e.send(t, "b", contractSend); got != first {
		t.Fatalf("retry = %+v, want %+v", got, first)
	}
	e.call(t, "b", "/api/messages", strings.Replace(contractSend, "marker", "changed", 1), 409)
	e.call(t, "b", "/api/messages", strings.Replace(contractSend, "true", "false", 1), 409)
	e.call(t, "b", "/api/messages", strings.Replace(contractSend, "async", "both", 1), 400)
	e.call(t, "c", "/api/messages", fmt.Sprintf(`{"id":%q,"from":"c","to":["a"],"project":"p","body":"replacement"}`, first.MessageID), 409)
	db, err := sql.Open("sqlite", e.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var events, inbox int
	var journal string
	if err := db.QueryRow("PRAGMA journal_mode").Scan(&journal); err != nil || journal != "wal" {
		t.Fatalf("journal: %s %v", journal, err)
	}
	if err := db.QueryRow("SELECT (SELECT count(*) FROM events), (SELECT count(*) FROM inbox_index)").Scan(&events, &inbox); err != nil || events != 1 || inbox != 1 || len(e.live.calls) != 0 {
		t.Fatalf("events=%d inbox=%d live=%d err=%v", events, inbox, len(e.live.calls), err)
	}
	second := e.send(t, "c", strings.Replace(contractSend, `"b"`, `"c"`, 1))
	if second.MessageID == first.MessageID || second.Cursor == first.Cursor {
		t.Fatal("sender shared a receipt")
	}
}

func TestInboxLifecycle(t *testing.T) {
	e := newContractEnv(t, true)
	msg := e.send(t, "b", contractSend)
	base := "/api/messages/" + msg.MessageID
	for _, state := range []string{"recorded", "read", "accepted", "completed"} {
		if state != "recorded" {
			e.call(t, "a", base+"/state?project=p", fmt.Sprintf(`{"state":%q}`, state), 200)
		}
		if err := e.store.Close(); err != nil {
			t.Fatal(err)
		}
		e.open(t)
		raw := e.call(t, "a", "/api/inbox/a?project=p&envelope=true", "", 200)
		var inbox struct {
			Messages []struct{ State, Body string }
		}
		if err := json.Unmarshal([]byte(raw), &inbox); err != nil || len(inbox.Messages) != 1 || inbox.Messages[0].State != state || inbox.Messages[0].Body != core.WrapEnvelope("b", "", "--- marker") || !strings.Contains(inbox.Messages[0].Body, `\-\-\- marker`) {
			t.Fatalf("want %s, got %s", state, raw)
		}
		stale := e.call(t, "a", "/api/inbox/a/stale-acks?project=p&ttl_seconds=0", "", 200)
		if strings.Contains(stale, msg.MessageID) != (state == "recorded" || state == "read") {
			t.Fatalf("%s stale: %s", state, stale)
		}
	}
	e.call(t, "a", base+"/ack?project=p", "{}", 200)
	e.call(t, "a", base+"/read?project=p", "{}", 200)
	if raw := e.call(t, "a", "/api/inbox/a?project=p", "", 200); !strings.Contains(raw, "completed") {
		t.Fatal(raw)
	}
	if got := e.send(t, "b", contractSend); got != msg {
		t.Fatal("receipt lost on reopen")
	}
}

func TestInboxLegacyClient(t *testing.T) {
	e := newContractEnv(t, false)
	server := httptest.NewServer(e.handler)
	defer server.Close()
	c := client.New(server.URL, client.WithProject("p"))
	ctx := t.Context()
	a, err := c.RegisterAgent(ctx, client.Agent{Name: "legacy"})
	if err != nil {
		t.Fatal(err)
	}
	sent, err := c.SendMessage(ctx, client.Message{From: "sender", To: []string{a.ID}, Body: "plain"})
	if err != nil {
		t.Fatal(err)
	}
	inbox, err := c.InboxSince(ctx, a.ID, 0)
	if err != nil || len(inbox.Messages) != 1 || inbox.Messages[0].Body != "plain" || inbox.Cursor != sent.Cursor {
		t.Fatalf("%+v %v", inbox, err)
	}
	if err = c.Read(ctx, sent.MessageID); err != nil {
		t.Fatal(err)
	}
	if err = c.Ack(ctx, sent.MessageID); err != nil {
		t.Fatal(err)
	}
	e.call(t, "unknown", "/api/inbox/a?project=p", "", 200)
}
