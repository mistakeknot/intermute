package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/mistakeknot/intermute/internal/auth"
	"github.com/mistakeknot/intermute/internal/core"
	"github.com/mistakeknot/intermute/internal/names"
)

type registerAgentRequest struct {
	Name         string            `json:"name"`
	SessionID    string            `json:"session_id,omitempty"`
	Project      string            `json:"project"`
	Capabilities []string          `json:"capabilities"`
	Metadata     map[string]string `json:"metadata"`
	Status       string            `json:"status"`
}

type registerAgentResponse struct {
	AgentID   string `json:"agent_id"`
	SessionID string `json:"session_id"`
	Name      string `json:"name"`
	Token     string `json:"token,omitempty"`
	Cursor    uint64 `json:"cursor"`
}

type listAgentsResponse struct {
	Agents []agentJSON `json:"agents"`
}

type agentJSON struct {
	AgentID      string            `json:"agent_id"`
	SessionID    string            `json:"session_id"`
	Name         string            `json:"name"`
	Project      string            `json:"project"`
	Capabilities []string          `json:"capabilities"`
	Metadata     map[string]string `json:"metadata"`
	Status       string            `json:"status"`
	LastSeen     string            `json:"last_seen"`
	CreatedAt    string            `json:"created_at"`
}

type agentPresenceResponse struct {
	Agents []agentPresenceJSON `json:"agents"`
}

type agentPresenceJSON struct {
	AgentID      string   `json:"agent_id"`
	Kind         string   `json:"kind"`
	Status       string   `json:"status"`
	LastSeen     string   `json:"last_seen"`
	Repo         string   `json:"repo"`
	Files        []string `json:"files"`
	Objective    string   `json:"objective"`
	Confidence   string   `json:"confidence"`
	ActiveBeadID string   `json:"active_bead_id"`
	ThreadID     string   `json:"thread_id"`
}

func (s *Service) handleAgents(w http.ResponseWriter, r *http.Request) {
	dispatchByMethod(w, r, methodHandlers{
		get:  s.handleListAgents,
		post: s.handleRegisterAgent,
	})
}

func (s *Service) handleListAgents(w http.ResponseWriter, r *http.Request) {
	project := r.URL.Query().Get("project")
	info, _ := auth.FromContext(r.Context())

	if info.ProjectBound() {
		if project == "" {
			project = info.Project
		} else if project != info.Project {
			w.WriteHeader(http.StatusForbidden)
			return
		}
	}

	var capabilities []string
	if capParam := r.URL.Query().Get("capability"); capParam != "" {
		for _, c := range strings.Split(capParam, ",") {
			if c = strings.TrimSpace(c); c != "" {
				capabilities = append(capabilities, c)
			}
		}
	}

	agents, err := s.store.ListAgents(r.Context(), project, capabilities)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	out := make([]agentJSON, 0, len(agents))
	for _, a := range agents {
		out = append(out, agentJSON{
			AgentID:      a.ID,
			SessionID:    a.SessionID,
			Name:         a.Name,
			Project:      a.Project,
			Capabilities: a.Capabilities,
			Metadata:     a.Metadata,
			Status:       a.Status,
			LastSeen:     a.LastSeen.Format(time.RFC3339),
			CreatedAt:    a.CreatedAt.Format(time.RFC3339),
		})
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(listAgentsResponse{Agents: out})
}

func (s *Service) handleAgentPresence(w http.ResponseWriter, r *http.Request) {
	dispatchByMethod(w, r, methodHandlers{get: s.handleListAgentPresence})
}

func (s *Service) handleListAgentPresence(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	project := strings.TrimSpace(query.Get("project"))
	repo := strings.TrimSpace(query.Get("repo"))
	activeBeadID := strings.TrimSpace(query.Get("active_bead_id"))

	info, _ := auth.FromContext(r.Context())
	if info.ProjectBound() {
		if project == "" {
			project = info.Project
		} else if project != info.Project {
			w.WriteHeader(http.StatusForbidden)
			return
		}
	}

	agents, err := s.store.ListAgents(r.Context(), project, nil)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	out := make([]agentPresenceJSON, 0, len(agents))
	for _, a := range agents {
		meta := a.Metadata
		if repo != "" && strings.TrimSpace(meta["repo"]) != repo {
			continue
		}
		if activeBeadID != "" && strings.TrimSpace(meta["active_bead_id"]) != activeBeadID {
			continue
		}

		out = append(out, agentPresenceJSON{
			AgentID:      a.ID,
			Kind:         presenceMetadataValue(meta, "agent_kind"),
			Status:       presenceStatus(a),
			LastSeen:     a.LastSeen.Format(time.RFC3339),
			Repo:         presenceMetadataValue(meta, "repo"),
			Files:        parsePresenceFiles(meta["files_touched"]),
			Objective:    presenceMetadataValue(meta, "objective"),
			Confidence:   presenceConfidence(a),
			ActiveBeadID: presenceMetadataValue(meta, "active_bead_id"),
			ThreadID:     presenceMetadataValue(meta, "thread_id"),
		})
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(agentPresenceResponse{Agents: out})
}

func presenceStatus(agent core.Agent) string {
	if status := strings.TrimSpace(agent.Metadata["status"]); status != "" {
		return status
	}
	return strings.TrimSpace(agent.Status)
}

func presenceConfidence(agent core.Agent) string {
	if confidence := strings.TrimSpace(agent.Metadata["active_bead_confidence"]); confidence != "" {
		return confidence
	}
	return "unknown"
}

func presenceMetadataValue(metadata map[string]string, key string) string {
	return strings.TrimSpace(metadata[key])
}

func parsePresenceFiles(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return []string{}
	}
	var files []string
	if err := json.Unmarshal([]byte(raw), &files); err != nil {
		return []string{}
	}
	out := make([]string, 0, len(files))
	for _, file := range files {
		if file = strings.TrimSpace(file); file != "" {
			out = append(out, file)
		}
	}
	return out
}

func (s *Service) handleRegisterAgent(w http.ResponseWriter, r *http.Request) {
	var req registerAgentRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		req.Name = names.Generate()
	}
	info, _ := auth.FromContext(r.Context())
	// Session reuse rotates the target's token. A session ID alone is
	// insufficient proof of ownership when identities are enforced.
	if info.RequireAgentToken && strings.TrimSpace(req.SessionID) != "" {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if info.ProjectBound() {
		if strings.TrimSpace(req.Project) == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if req.Project != info.Project {
			w.WriteHeader(http.StatusForbidden)
			return
		}
	}

	now := time.Now().UTC()
	agent, err := s.store.RegisterAgent(r.Context(), core.Agent{
		Name:         req.Name,
		SessionID:    strings.TrimSpace(req.SessionID),
		Project:      strings.TrimSpace(req.Project),
		Capabilities: req.Capabilities,
		Metadata:     req.Metadata,
		Status:       req.Status,
		CreatedAt:    now,
		LastSeen:     now,
	})
	if err != nil {
		if errors.Is(err, core.ErrActiveSessionConflict) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"error": "session_id is in use by an active agent",
				"code":  "active_session_conflict",
			})
			return
		}
		if errors.Is(err, core.ErrInvalidSessionID) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"error": err.Error(),
				"code":  "invalid_session_id",
			})
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(registerAgentResponse{
		AgentID:   agent.ID,
		SessionID: agent.SessionID,
		Name:      agent.Name,
		Token:     agent.Token,
		Cursor:    0,
	})
}

func (s *Service) handleAgentSubpath(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/agents/")
	path = strings.Trim(path, "/")

	// Parse: "<agent-id>/<action>"
	parts := strings.SplitN(path, "/", 2)
	if len(parts) != 2 || parts[0] == "" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	agentID := parts[0]
	action := parts[1]
	if info, _ := auth.FromContext(r.Context()); info.RequireAgentToken && agentID != info.AgentID {
		w.WriteHeader(http.StatusForbidden)
		return
	}

	switch action {
	case "heartbeat":
		s.handleAgentHeartbeat(w, r, agentID)
	case "metadata":
		s.handleAgentMetadata(w, r, agentID)
	case "policy":
		s.handleAgentPolicy(w, r, agentID)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (s *Service) handleAgentHeartbeat(w http.ResponseWriter, r *http.Request, agentID string) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	limitBody(w, r)

	var req struct {
		FocusState string `json:"focus_state"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if !core.ValidFocusState(req.FocusState) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid focus_state"})
		return
	}
	if req.FocusState != "" {
		if err := s.store.SetAgentFocusState(r.Context(), agentID, req.FocusState); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
	}

	// Enforce project scoping for API key auth
	var project string
	info, _ := auth.FromContext(r.Context())
	if info.ProjectBound() {
		project = info.Project
	}

	agent, err := s.store.Heartbeat(r.Context(), project, agentID)
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"agent_id": agent.ID})
}

type updateMetadataRequest struct {
	Metadata map[string]string `json:"metadata"`
}

func (s *Service) handleAgentMetadata(w http.ResponseWriter, r *http.Request, agentID string) {
	if r.Method != http.MethodPatch {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}

	var req updateMetadataRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if len(req.Metadata) == 0 {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "metadata map required"})
		return
	}

	agent, err := s.store.UpdateAgentMetadata(r.Context(), agentID, req.Metadata)
	if err != nil {
		if strings.Contains(err.Error(), "not found") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(agentJSON{
		AgentID:      agent.ID,
		SessionID:    agent.SessionID,
		Name:         agent.Name,
		Project:      agent.Project,
		Capabilities: agent.Capabilities,
		Metadata:     agent.Metadata,
		Status:       agent.Status,
		LastSeen:     agent.LastSeen.Format(time.RFC3339),
		CreatedAt:    agent.CreatedAt.Format(time.RFC3339),
	})
}

type setPolicyRequest struct {
	Policy            string `json:"policy"`
	LiveContactPolicy string `json:"live_contact_policy"`
}

type getPolicyResponse struct {
	AgentID           string `json:"agent_id"`
	Policy            string `json:"policy"`
	LiveContactPolicy string `json:"live_contact_policy"`
}

func (s *Service) handleAgentPolicy(w http.ResponseWriter, r *http.Request, agentID string) {
	setPolicy := func(w http.ResponseWriter, r *http.Request) {
		limitBody(w, r)
		var req setPolicyRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if req.Policy == "" && req.LiveContactPolicy == "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"error": "policy or live_contact_policy required",
			})
			return
		}
		if req.Policy != "" && !core.ValidContactPolicy(req.Policy) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"error": "invalid policy: must be open, auto, contacts_only, or block_all",
			})
			return
		}
		if req.LiveContactPolicy != "" && !core.ValidContactPolicy(req.LiveContactPolicy) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"error": "invalid live_contact_policy: must be open, auto, contacts_only, or block_all",
			})
			return
		}
		if req.Policy != "" {
			if err := s.store.SetContactPolicy(r.Context(), agentID, core.ContactPolicy(req.Policy)); err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
		}
		if req.LiveContactPolicy != "" {
			if err := s.store.SetLiveContactPolicy(r.Context(), agentID, core.ContactPolicy(req.LiveContactPolicy)); err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
		}
		policy, err := s.store.GetContactPolicy(r.Context(), agentID)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		livePolicy, err := s.store.GetLiveContactPolicy(r.Context(), agentID)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(getPolicyResponse{
			AgentID:           agentID,
			Policy:            string(policy),
			LiveContactPolicy: string(livePolicy),
		})
	}

	dispatchByMethod(w, r, methodHandlers{
		get: func(w http.ResponseWriter, r *http.Request) {
			policy, err := s.store.GetContactPolicy(r.Context(), agentID)
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			livePolicy, err := s.store.GetLiveContactPolicy(r.Context(), agentID)
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(getPolicyResponse{
				AgentID:           agentID,
				Policy:            string(policy),
				LiveContactPolicy: string(livePolicy),
			})
		},
		post: setPolicy,
		put:  setPolicy,
	})
}
