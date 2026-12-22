package main

import "testing"

func TestThreadBinding(t *testing.T) {
	for _, tt := range []struct {
		parent, mode, host, inherited, marker, child string
		ok                                           bool
	}{
		{"claude", "--input-format", "t3", "a", "", "a", true},
		{"agy", "acp", "t3", "a", "", "a", true},
		{"codex", "app-server", "t3", "", "1", "a", true},
		{"codex", "app-server", "t3", "a", "1", "a", false},
		{"codex", "app-server", "t3", "", "", "a", false},
		{"codex", "app-server", "t3", "", "1", "", false},
		{"claude", "--input-format", "t3", "a", "", "b", false},
		{"agy", "acp", "t3", "", "", "a", false},
		{"agy", "acp", "shell", "a", "", "a", false},
		{"shell", "acp", "t3", "a", "", "a", false},
	} {
		got := bound(tt.parent, []string{tt.parent, tt.mode}, tt.host, tt.inherited, tt.marker, tt.child)
		if got != tt.ok {
			t.Errorf("launch %+v got %t", tt, got)
		}
	}
}
