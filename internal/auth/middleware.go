package auth

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"strings"
)

type Mode string

const (
	ModeLocalhost Mode = "localhost"
	ModeAPIKey    Mode = "api_key"
	ModeDigest    Mode = "digest"
)

type Info struct {
	Mode              Mode
	Project           string
	AgentID           string
	Localhost         bool
	RequireAgentToken bool
}

type contextKey struct{}

// ProjectBound reports whether requests must stay in the authenticated project.
func (i Info) ProjectBound() bool {
	return i.Mode == ModeAPIKey || i.RequireAgentToken
}

// BindProject runs after authentication on both routers, including WebSockets.
// A local caller's registration constrains its project even without a bearer key.
func BindProject(next http.Handler, lookup func(context.Context, string) (string, error)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		info, _ := FromContext(r.Context())
		if info.RequireAgentToken {
			project, err := lookup(r.Context(), info.AgentID)
			if err != nil || project == "" || (info.Mode == ModeAPIKey && info.Project != project) {
				writeForbidden(w, "registered project required")
				return
			}
			for _, value := range r.URL.Query()["project"] {
				if value != project {
					writeForbidden(w, "project mismatch")
					return
				}
			}
			info.Project = project
			r = r.WithContext(context.WithValue(r.Context(), contextKey{}, info))
		}
		next.ServeHTTP(w, r)
	})
}

func FromContext(ctx context.Context) (Info, bool) {
	v, ok := ctx.Value(contextKey{}).(Info)
	return v, ok
}

// TokenLookup resolves a registration token to its bound agent ID.
// Returns ("", error) if the token is not found.
type TokenLookup func(ctx context.Context, token string) (agentID string, err error)

func Middleware(ring *Keyring, lookupToken ...TokenLookup) func(http.Handler) http.Handler {
	if ring == nil {
		ring = defaultKeyring()
	}
	var lookup TokenLookup
	if len(lookupToken) > 0 {
		lookup = lookupToken[0]
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			agentID := strings.TrimSpace(r.Header.Get("X-Agent-ID"))
			agentToken := strings.TrimSpace(r.Header.Get("X-Agent-Token"))

			// Check digest credentials before the localhost shortcut. They confer
			// only one read operation and cannot be combined with agent authority.
			key := bearerKey(r)
			if project, ok := ring.digestProjects[key]; ok {
				agent, action, found := strings.Cut(strings.TrimPrefix(r.URL.Path, "/api/inbox/"), "/")
				if r.Method != http.MethodGet || !strings.HasPrefix(r.URL.Path, "/api/inbox/") ||
					!found || agent == "" || agent == "pokes" || action != "stale-acks" ||
					agentID != "" || agentToken != "" || (r.URL.Query().Has("project") && r.URL.Query().Get("project") != project) {
					writeForbidden(w, "digest key is restricted to project stale acknowledgments")
					return
				}
				info := Info{Mode: ModeDigest, Project: project}
				next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), contextKey{}, info)))
				return
			}
			if ring.RequireAgentToken && (lookup == nil || agentID == "" || agentToken == "") {
				writeForbidden(w, "registered agent required")
				return
			}
			if lookup != nil && agentToken != "" {
				if err := verifyAgentToken(r.Context(), lookup, agentID, agentToken, ring.RequireAgentToken); err != nil {
					writeForbidden(w, err.Error())
					return
				}
			}

			info := Info{AgentID: agentID, RequireAgentToken: ring.RequireAgentToken}
			if ring.AllowLocalhostWithoutAuth && isLocalRequest(r) && (!ring.RequireAgentToken || key == "") {
				info.Mode, info.Localhost = ModeLocalhost, true
			} else {
				project, ok := ring.ProjectForKey(key)
				if key == "" || !ok {
					writeUnauthorized(w)
					return
				}
				info.Mode, info.Project = ModeAPIKey, project
			}
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), contextKey{}, info)))
		})
	}
}

// verifyAgentToken checks that X-Agent-Token is bound to X-Agent-ID.
func verifyAgentToken(ctx context.Context, lookup TokenLookup, agentID, token string, strict bool) error {
	registered, err := lookup(ctx, token)
	if err != nil {
		if strict {
			return &identityError{msg: "registered agent required"}
		}
		// Token not found — let it pass (could be pre-upgrade agent)
		return nil
	}
	if agentID == "" {
		// Token is bound but X-Agent-ID omitted — reject (header-omission bypass)
		return &identityError{msg: "agent token is bound but X-Agent-ID header is missing"}
	}
	if registered != agentID {
		return &identityError{msg: "agent identity mismatch"}
	}
	return nil
}

type identityError struct{ msg string }

func (e *identityError) Error() string { return e.msg }

func writeForbidden(w http.ResponseWriter, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusForbidden)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func bearerKey(r *http.Request) string {
	header := strings.TrimSpace(r.Header.Get("Authorization"))
	parts := strings.SplitN(header, " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return ""
	}
	return strings.TrimSpace(parts[1])
}

func writeUnauthorized(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnauthorized)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": "unauthorized"})
}

func isLocalRequest(r *http.Request) bool {
	host := r.RemoteAddr
	if h, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		host = h
	}
	host = strings.TrimSpace(host)
	remoteIsLoopback := strings.EqualFold(host, "localhost")
	if !remoteIsLoopback {
		if parsed := net.ParseIP(host); parsed != nil {
			remoteIsLoopback = parsed.IsLoopback()
		}
	}
	if !remoteIsLoopback {
		return false
	}
	if ip := forwardedFor(r.Header.Get("X-Forwarded-For")); ip != "" {
		if parsed := net.ParseIP(ip); parsed != nil {
			return parsed.IsLoopback()
		}
		return strings.EqualFold(ip, "localhost")
	}
	return true
}

func forwardedFor(v string) string {
	if v == "" {
		return ""
	}
	parts := strings.Split(v, ",")
	return strings.TrimSpace(parts[0])
}
