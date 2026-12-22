package main

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// A guard against missing or stale inherited identity on a trusted Linux
// host. Process metadata is not an attestation against another same-uid process.
func bound(parent string, args []string, host, inherited, marker, child string) bool {
	if host != "t3" || child == "" || strings.TrimSpace(child) != child || len(args) < 2 {
		return false
	}
	switch parent {
	case "claude":
		return inherited == child && slices.Contains(args, "--input-format")
	case "agy":
		return inherited == child && args[1] == "acp"
	case "codex":
		// The app-server is shared. Only its per-thread stdio children have IDs.
		return inherited == "" && marker == "1" && args[1] == "app-server"
	}
	return false
}

func sessionThread() string {
	parent := filepath.Join("/proc", strconv.Itoa(os.Getppid()))
	status, err := os.ReadFile(filepath.Join(parent, "status"))
	if err != nil {
		return ""
	}
	_, rest, ok := strings.Cut(string(status), "\nPPid:")
	if !ok {
		return ""
	}
	pid, _, _ := strings.Cut(rest, "\n")
	host, err := os.Readlink(filepath.Join("/proc", strings.TrimSpace(pid), "exe"))
	if err != nil {
		return ""
	}
	command, err := os.ReadFile(filepath.Join(parent, "cmdline"))
	if err != nil {
		return ""
	}
	args := strings.Split(strings.TrimSuffix(string(command), "\x00"), "\x00")
	comm, err := os.ReadFile(filepath.Join(parent, "comm"))
	if err != nil {
		return ""
	}
	name := strings.TrimSpace(string(comm))
	if filepath.Base(args[0]) != name {
		return ""
	}
	env, err := os.ReadFile(filepath.Join(parent, "environ"))
	if err != nil {
		return ""
	}
	var inherited string
	for _, entry := range strings.Split(string(env), "\x00") {
		if id, ok := strings.CutPrefix(entry, "T3CODE_THREAD_ID="); ok {
			inherited = id
		}
	}
	id := os.Getenv("T3CODE_THREAD_ID")
	if !bound(name, args, filepath.Base(host), inherited, os.Getenv("T3CODE_MCP_SERVER"), id) {
		return ""
	}
	return id
}
