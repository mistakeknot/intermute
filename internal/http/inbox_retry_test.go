package httpapi

import (
	"fmt"
	"strings"
	"testing"

	"github.com/mistakeknot/intermute/internal/core"
)

func TestRepeatedRecipients(t *testing.T) {
	for _, fields := range []string{`"to":["a","a"]`, `"to":["a"],"cc":["a"],"bcc":["a"]`} {
		t.Run(fields, func(t *testing.T) {
			e := newContractEnv(t, true)
			body := fmt.Sprintf(`{"from":"b","project":"p",%s,"body":"test","request_key":"key"}`, fields)
			sent := e.send(t, "b", body)
			if retry := e.send(t, "b", body); retry != sent {
				t.Fatalf("second receipt %+v", retry)
			}
			msgs, err := e.store.InboxSince(t.Context(), "p", "a", 0, 10)
			if err != nil || len(msgs) != 1 {
				t.Fatalf("got %v %v", msgs, err)
			}
		})
	}
}

func TestReceiptPrecedesPolicy(t *testing.T) {
	const body = `{"project":"p","from":"b","to":["a","c"],"body":"test","request_key":"key"}`
	for _, initialBlock := range []bool{false, true} {
		t.Run(fmt.Sprintf("partial=%v", initialBlock), func(t *testing.T) {
			e := newContractEnv(t, true)
			set := func(id string, policy core.ContactPolicy) {
				t.Helper()
				if err := e.store.SetContactPolicy(t.Context(), id, policy); err != nil {
					t.Fatal(err)
				}
			}
			if initialBlock {
				set("c", core.PolicyBlockAll)
			}
			send := func() string { return e.call(t, "b", "/api/messages", body, 200) }
			first := send()
			if initialBlock {
				set("c", core.PolicyOpen)
			} else {
				set("c", core.PolicyBlockAll)
			}
			if retry := send(); retry != first {
				t.Fatalf("first %s retry %s", first, retry)
			}
			set("a", core.PolicyBlockAll)
			set("c", core.PolicyBlockAll)
			if retry := send(); retry != first {
				t.Fatalf("all blocked retry %s", retry)
			}
			e.call(t, "b", "/api/messages", strings.Replace(body, "test", "different", 1), 409)
			e.call(t, "b", "/api/messages", strings.Replace(body, "key\"}", "fresh\"}", 1), 403)
			count, _, err := e.store.InboxCounts(t.Context(), "p", "c")
			if err != nil || initialBlock && count != 0 || !initialBlock && count != 1 {
				t.Fatalf("c count=%d err=%v", count, err)
			}
		})
	}
}

func TestLegacyMessageActions(t *testing.T) {
	e := newContractEnv(t, false)
	const body = `{"id":"original","project":"p","from":"b","to":["a"],"body":"first","ack_required":true}`
	e.send(t, "", body)
	for _, tc := range []struct{ name, path, body string }{
		{"unknown", "missing/ack?project=p", `{"agent":"a"}`},
		{"no-project", "original/ack", `{"agent":"a"}`},
		{"non-recipient", "original/ack?project=p", `{"agent":"c"}`},
		{"malformed", "original/ack?project=p&agent=a", "bad json"},
	} {
		t.Run(tc.name, func(t *testing.T) { e.call(t, "", "/api/messages/"+tc.path, tc.body, 200) })
	}
	e.send(t, "", strings.Replace(body, "first", "updated", 1))
	raw := e.call(t, "", "/api/inbox/a?project=p", "", 200)
	if !strings.Contains(raw, "updated") {
		t.Fatal(raw)
	}
	// A legacy resend may not invalidate a keyed receipt.
	keyed := e.send(t, "", contractSend)
	e.call(t, "", "/api/messages", strings.Replace(body, "original", keyed.MessageID, 1), 409)
}
