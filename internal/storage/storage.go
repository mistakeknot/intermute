package storage

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/mistakeknot/intermute/internal/core"
)

type Event = core.Event

// ThreadSummary represents a thread with aggregated metadata.
type ThreadSummary struct {
	ThreadID     string
	LastCursor   uint64
	MessageCount int
	LastFrom     string
	LastBody     string
	LastAt       time.Time
}

type PendingPoke struct {
	MessageID string
	Sender    string
	Body      string
	CreatedAt time.Time
}

type Store interface {
	AppendEvent(ctx context.Context, ev Event) (uint64, error)
	AppendEvents(ctx context.Context, evs ...Event) ([]uint64, error)
	InboxSince(ctx context.Context, project, agent string, cursor uint64, limit int) ([]core.Message, error)
	ThreadMessagesFor(ctx context.Context, project, threadID, reader string, cursor uint64) ([]core.Message, error)
	ListThreads(ctx context.Context, project, agent string, cursor uint64, limit int) ([]ThreadSummary, error)
	RegisterAgent(ctx context.Context, agent core.Agent) (core.Agent, error)
	Heartbeat(ctx context.Context, project, agentID string) (core.Agent, error)
	ListAgents(ctx context.Context, project string, capabilities []string) ([]core.Agent, error)
	// Per-recipient tracking
	MarkRead(ctx context.Context, project, messageID, agentID string) error
	MarkAck(ctx context.Context, project, messageID, agentID string) error
	RecipientStatus(ctx context.Context, project, messageID string) (map[string]*core.RecipientStatus, error)
	// Inbox counts
	InboxCounts(ctx context.Context, project, agentID string) (total int, unread int, err error)
	// Stale ack queries
	InboxStaleAcks(ctx context.Context, project, agentID string, ttlSeconds, limit int) ([]core.StaleAck, error)
	// Agent metadata merge (PATCH semantics: incoming keys overwrite, absent keys preserved)
	UpdateAgentMetadata(ctx context.Context, agentID string, meta map[string]string) (core.Agent, error)
	// Contact policy
	SetContactPolicy(ctx context.Context, agentID string, policy core.ContactPolicy) error
	GetContactPolicy(ctx context.Context, agentID string) (core.ContactPolicy, error)
	AddContact(ctx context.Context, agentID, contactAgentID string) error
	RemoveContact(ctx context.Context, agentID, contactAgentID string) error
	ListContacts(ctx context.Context, agentID string) ([]string, error)
	IsContact(ctx context.Context, agentID, senderID string) (bool, error)
	HasReservationOverlap(ctx context.Context, project, agentA, agentB string) (bool, error)
	IsThreadParticipant(ctx context.Context, project, threadID, agent string) (bool, error)
	// Topic-based message discovery
	TopicMessagesFor(ctx context.Context, project, topic, reader string, cursor uint64, limit int) ([]core.Message, error)
	// File reservations
	Reserve(ctx context.Context, r core.Reservation) (*core.Reservation, error)
	GetReservation(ctx context.Context, id string) (*core.Reservation, error)
	ReleaseReservation(ctx context.Context, id, agentID string) error
	ActiveReservations(ctx context.Context, project string) ([]core.Reservation, error)
	AgentReservations(ctx context.Context, agentID string) ([]core.Reservation, error)
	CheckConflicts(ctx context.Context, project, pathPattern string, exclusive bool) ([]core.ConflictDetail, error)
	// Window identity persistence
	UpsertWindowIdentity(ctx context.Context, wi core.WindowIdentity) (*core.WindowIdentity, error)
	ListWindowIdentities(ctx context.Context, project string) ([]core.WindowIdentity, error)
	ExpireWindowIdentity(ctx context.Context, project, windowUUID string) error
	LookupWindowIdentity(ctx context.Context, project, windowUUID string) (*core.WindowIdentity, error)
	// Agent focus + live policy
	SetAgentFocusState(ctx context.Context, agentID, state string) error
	GetAgentFocusState(ctx context.Context, agentID string) (state string, updatedAt time.Time, err error)
	GetLiveContactPolicy(ctx context.Context, agentID string) (core.ContactPolicy, error)
	SetLiveContactPolicy(ctx context.Context, agentID string, p core.ContactPolicy) error
	// Pending pokes
	ListPendingPokes(ctx context.Context, project, recipient string) ([]PendingPoke, error)
	MarkPokeSurfaced(ctx context.Context, project, recipient, messageID string) error
	// Live delivery status marker
	MarkMessageInjected(ctx context.Context, project, messageID, recipient string) error
	// Window ownership
	UpsertWindowIdentityWithToken(ctx context.Context, wi core.WindowIdentity, token string) (*core.WindowIdentity, error)
	// Feature flag
	LiveTransportEnabled(ctx context.Context) (bool, error)
	SetLiveTransportEnabled(ctx context.Context, enabled bool) error
	// Agent token verification
	AgentForToken(ctx context.Context, token string) (agentID string, err error)
	AgentProject(ctx context.Context, agentID string) (string, error)
}

// InMemory is a minimal in-memory store for tests.
type InMemory struct {
	cursor      uint64
	agents      map[string]core.Agent
	inbox       map[string]map[string][]core.Message
	messages    map[string]map[string]core.Message      // project -> messageID -> message
	threadIndex map[string]map[string]map[string]uint64 // project -> threadID -> agent -> lastCursor
}

func NewInMemory() *InMemory {
	return &InMemory{
		agents:      make(map[string]core.Agent),
		inbox:       make(map[string]map[string][]core.Message),
		messages:    make(map[string]map[string]core.Message),
		threadIndex: make(map[string]map[string]map[string]uint64),
	}
}

func (m *InMemory) AppendEvent(_ context.Context, ev Event) (uint64, error) {
	m.cursor++
	if ev.Type != core.EventMessageCreated {
		return m.cursor, nil
	}
	project := ev.Message.Project
	if project == "" {
		project = ev.Project
	}
	recipients := ev.Message.To
	if len(recipients) == 0 && ev.Agent != "" {
		recipients = []string{ev.Agent}
	}
	ev.Message.Cursor = m.cursor
	ev.Message.Project = project
	if _, ok := m.inbox[project]; !ok {
		m.inbox[project] = make(map[string][]core.Message)
	}
	if _, ok := m.messages[project]; !ok {
		m.messages[project] = make(map[string]core.Message)
	}
	m.messages[project][ev.Message.ID] = ev.Message
	for _, agent := range recipients {
		m.inbox[project][agent] = append(m.inbox[project][agent], ev.Message)
	}
	// Update thread index if message has a thread ID
	if ev.Message.ThreadID != "" {
		if _, ok := m.threadIndex[project]; !ok {
			m.threadIndex[project] = make(map[string]map[string]uint64)
		}
		if _, ok := m.threadIndex[project][ev.Message.ThreadID]; !ok {
			m.threadIndex[project][ev.Message.ThreadID] = make(map[string]uint64)
		}
		// Add sender and all recipients to thread index
		participants := append([]string{ev.Message.From}, recipients...)
		for _, agent := range participants {
			m.threadIndex[project][ev.Message.ThreadID][agent] = m.cursor
		}
	}
	return m.cursor, nil
}

func (m *InMemory) AppendEvents(ctx context.Context, evs ...Event) ([]uint64, error) {
	cursors := make([]uint64, 0, len(evs))
	for _, ev := range evs {
		cursor, err := m.AppendEvent(ctx, ev)
		if err != nil {
			return nil, err
		}
		cursors = append(cursors, cursor)
	}
	return cursors, nil
}

func (m *InMemory) InboxSince(_ context.Context, project, agent string, cursor uint64, limit int) ([]core.Message, error) {
	collect := func(msgs []core.Message) []core.Message {
		out := make([]core.Message, 0, len(msgs))
		for _, msg := range msgs {
			if msg.Cursor > cursor {
				out = append(out, msg)
			}
		}
		return out
	}
	var out []core.Message
	if project != "" {
		out = collect(m.inbox[project][agent])
	} else {
		for _, perAgent := range m.inbox {
			out = append(out, collect(perAgent[agent])...)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func visibleTo(msg core.Message, reader string) bool {
	return reader == "" || msg.From == reader || slices.Contains(msg.To, reader) || slices.Contains(msg.CC, reader) || slices.Contains(msg.BCC, reader)
}

func (m *InMemory) ThreadMessagesFor(_ context.Context, project, threadID, reader string, cursor uint64) ([]core.Message, error) {
	var out []core.Message
	projectMsgs := m.messages[project]
	if projectMsgs == nil {
		return out, nil
	}
	for _, msg := range projectMsgs {
		if msg.ThreadID == threadID && msg.Cursor > cursor && visibleTo(msg, reader) {
			out = append(out, msg)
		}
	}
	// Sort by cursor ascending
	for i := 0; i < len(out)-1; i++ {
		for j := i + 1; j < len(out); j++ {
			if out[i].Cursor > out[j].Cursor {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out, nil
}

func (m *InMemory) ListThreads(_ context.Context, project, agent string, cursor uint64, limit int) ([]ThreadSummary, error) {
	var out []ThreadSummary
	projectThreads := m.threadIndex[project]
	if projectThreads == nil {
		return out, nil
	}
	for threadID, agents := range projectThreads {
		lastCursor, ok := agents[agent]
		if !ok || lastCursor <= cursor {
			continue
		}
		// Find last message in thread
		var lastMsg core.Message
		var count int
		for _, msg := range m.messages[project] {
			if msg.ThreadID == threadID && visibleTo(msg, agent) {
				count++
				if lastMsg.Cursor < msg.Cursor {
					lastMsg = msg
				}
			}
		}
		out = append(out, ThreadSummary{
			ThreadID:     threadID,
			LastCursor:   lastCursor,
			MessageCount: count,
			LastFrom:     lastMsg.From,
			LastBody:     lastMsg.Body,
			LastAt:       lastMsg.CreatedAt,
		})
	}
	// Sort by last cursor descending
	for i := 0; i < len(out)-1; i++ {
		for j := i + 1; j < len(out); j++ {
			if out[i].LastCursor < out[j].LastCursor {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *InMemory) RegisterAgent(_ context.Context, agent core.Agent) (core.Agent, error) {
	// Check for session_id reuse
	if agent.SessionID != "" {
		if _, err := uuid.Parse(agent.SessionID); err != nil {
			return core.Agent{}, fmt.Errorf("%w: %q", core.ErrInvalidSessionID, agent.SessionID)
		}
		for _, existing := range m.agents {
			if existing.SessionID == agent.SessionID {
				if time.Since(existing.LastSeen) < core.SessionStaleThreshold {
					return core.Agent{}, core.ErrActiveSessionConflict
				}
				// Reuse: update existing agent
				existing.Name = agent.Name
				existing.Capabilities = agent.Capabilities
				existing.Metadata = agent.Metadata
				existing.Status = agent.Status
				existing.LastSeen = time.Now().UTC()
				m.agents[existing.ID] = existing
				return existing, nil
			}
		}
	}
	if agent.ID == "" {
		agent.ID = agent.Name
	}
	if agent.SessionID == "" {
		agent.SessionID = agent.ID + "-session"
	}
	m.agents[agent.ID] = agent
	return agent, nil
}

func (m *InMemory) AgentProject(_ context.Context, id string) (string, error) {
	a, ok := m.agents[id]
	if !ok {
		return "", core.ErrNotFound
	}
	return a.Project, nil
}

// AgentForToken returns the agent ID bound to the given token.
func (m *InMemory) AgentForToken(_ context.Context, token string) (string, error) {
	if token == "" {
		return "", fmt.Errorf("empty token")
	}
	for _, agent := range m.agents {
		if agent.Token == token {
			return agent.ID, nil
		}
	}
	return "", fmt.Errorf("token not found")
}

func (m *InMemory) Heartbeat(_ context.Context, project, agentID string) (core.Agent, error) {
	agent, ok := m.agents[agentID]
	if !ok {
		return core.Agent{}, fmt.Errorf("agent not found")
	}
	if project != "" && agent.Project != project {
		return core.Agent{}, fmt.Errorf("agent not found")
	}
	agent.LastSeen = time.Now().UTC()
	m.agents[agentID] = agent
	return agent, nil
}

func (m *InMemory) ListAgents(_ context.Context, project string, capabilities []string) ([]core.Agent, error) {
	var out []core.Agent
	for _, agent := range m.agents {
		if project != "" && agent.Project != project {
			continue
		}
		if len(capabilities) > 0 && !hasAnyCapability(agent.Capabilities, capabilities) {
			continue
		}
		out = append(out, agent)
	}
	return out, nil
}

// hasAnyCapability reports whether agentCaps contains at least one element from queryCaps.
func hasAnyCapability(agentCaps, queryCaps []string) bool {
	for _, qc := range queryCaps {
		for _, ac := range agentCaps {
			if ac == qc {
				return true
			}
		}
	}
	return false
}

// MarkRead marks a message as read by a specific recipient (stub for in-memory store)
func (m *InMemory) MarkRead(_ context.Context, project, messageID, agentID string) error {
	return nil // In-memory store doesn't track per-recipient status
}

// MarkAck marks a message as acknowledged by a specific recipient (stub for in-memory store)
func (m *InMemory) MarkAck(_ context.Context, project, messageID, agentID string) error {
	return nil // In-memory store doesn't track per-recipient status
}

// RecipientStatus returns the read/ack status for all recipients (stub for in-memory store)
func (m *InMemory) RecipientStatus(_ context.Context, project, messageID string) (map[string]*core.RecipientStatus, error) {
	return make(map[string]*core.RecipientStatus), nil // In-memory store doesn't track per-recipient status
}

// InboxCounts returns total and unread counts (stub for in-memory store)
func (m *InMemory) InboxCounts(_ context.Context, project, agentID string) (int, int, error) {
	msgs := m.inbox[project][agentID]
	return len(msgs), len(msgs), nil // In-memory doesn't track read status, so all are "unread"
}

// InboxStaleAcks returns ack-required messages older than ttlSeconds without ack (stub for in-memory store)
func (m *InMemory) InboxStaleAcks(_ context.Context, project, agentID string, ttlSeconds, limit int) ([]core.StaleAck, error) {
	return nil, nil // In-memory store doesn't track per-recipient status
}

// UpdateAgentMetadata merges metadata keys into an existing agent (stub for in-memory store)
func (m *InMemory) UpdateAgentMetadata(_ context.Context, agentID string, meta map[string]string) (core.Agent, error) {
	agent, ok := m.agents[agentID]
	if !ok {
		return core.Agent{}, fmt.Errorf("agent not found")
	}
	if agent.Metadata == nil {
		agent.Metadata = make(map[string]string)
	}
	for k, v := range meta {
		agent.Metadata[k] = v
	}
	agent.LastSeen = time.Now().UTC()
	m.agents[agentID] = agent
	return agent, nil
}

// SetContactPolicy sets agent policy (stub for in-memory store)
func (m *InMemory) SetContactPolicy(_ context.Context, agentID string, policy core.ContactPolicy) error {
	agent, ok := m.agents[agentID]
	if !ok {
		return fmt.Errorf("agent not found")
	}
	agent.ContactPolicy = policy
	m.agents[agentID] = agent
	return nil
}

// GetContactPolicy returns agent policy (stub for in-memory store)
func (m *InMemory) GetContactPolicy(_ context.Context, agentID string) (core.ContactPolicy, error) {
	agent, ok := m.agents[agentID]
	if !ok {
		return core.PolicyOpen, nil
	}
	if agent.ContactPolicy == "" {
		return core.PolicyOpen, nil
	}
	return agent.ContactPolicy, nil
}

// AddContact adds a contact (stub for in-memory store)
func (m *InMemory) AddContact(_ context.Context, _, _ string) error { return nil }

// RemoveContact removes a contact (stub for in-memory store)
func (m *InMemory) RemoveContact(_ context.Context, _, _ string) error { return nil }

// ListContacts lists contacts (stub for in-memory store)
func (m *InMemory) ListContacts(_ context.Context, _ string) ([]string, error) { return nil, nil }

// IsContact checks contact relationship (stub for in-memory store)
func (m *InMemory) IsContact(_ context.Context, _, _ string) (bool, error) { return false, nil }

// HasReservationOverlap checks file reservation overlap (stub for in-memory store)
func (m *InMemory) HasReservationOverlap(_ context.Context, _, _, _ string) (bool, error) {
	return false, nil
}

// IsThreadParticipant checks thread participation (stub for in-memory store)
func (m *InMemory) IsThreadParticipant(_ context.Context, project, threadID, agent string) (bool, error) {
	threads := m.threadIndex[project]
	if threads == nil {
		return false, nil
	}
	agents := threads[threadID]
	if agents == nil {
		return false, nil
	}
	_, ok := agents[agent]
	return ok, nil
}

// TopicMessages returns messages matching a topic, ordered by cursor.
func (m *InMemory) TopicMessagesFor(_ context.Context, project, topic, reader string, cursor uint64, limit int) ([]core.Message, error) {
	var result []core.Message
	for _, msg := range m.messages[project] {
		if msg.Topic == topic && msg.Cursor > cursor && visibleTo(msg, reader) {
			result = append(result, msg)
		}
	}
	if limit > 0 && len(result) > limit {
		result = result[:limit]
	}
	return result, nil
}

// Reserve creates a file reservation (stub for in-memory store)
func (m *InMemory) Reserve(_ context.Context, r core.Reservation) (*core.Reservation, error) {
	return &r, nil // In-memory store doesn't track reservations
}

// GetReservation returns a reservation by ID (stub for in-memory store)
func (m *InMemory) GetReservation(_ context.Context, id string) (*core.Reservation, error) {
	return nil, core.ErrNotFound
}

// ReleaseReservation releases a file reservation (stub for in-memory store)
func (m *InMemory) ReleaseReservation(_ context.Context, id, agentID string) error {
	return nil // In-memory store doesn't track reservations
}

// ActiveReservations returns active reservations (stub for in-memory store)
func (m *InMemory) ActiveReservations(_ context.Context, project string) ([]core.Reservation, error) {
	return nil, nil // In-memory store doesn't track reservations
}

// AgentReservations returns an agent's reservations (stub for in-memory store)
func (m *InMemory) AgentReservations(_ context.Context, agentID string) ([]core.Reservation, error) {
	return nil, nil // In-memory store doesn't track reservations
}

// CheckConflicts returns conflicting reservations (stub for in-memory store)
func (m *InMemory) CheckConflicts(_ context.Context, project, pathPattern string, exclusive bool) ([]core.ConflictDetail, error) {
	return nil, nil // In-memory store doesn't track reservations
}

// UpsertWindowIdentity upserts a window identity (stub for in-memory store)
func (m *InMemory) UpsertWindowIdentity(_ context.Context, wi core.WindowIdentity) (*core.WindowIdentity, error) {
	return &wi, nil
}

// ListWindowIdentities lists window identities (stub for in-memory store)
func (m *InMemory) ListWindowIdentities(_ context.Context, project string) ([]core.WindowIdentity, error) {
	return nil, nil
}

// ExpireWindowIdentity expires a window identity (stub for in-memory store)
func (m *InMemory) ExpireWindowIdentity(_ context.Context, project, windowUUID string) error {
	return nil
}

// LookupWindowIdentity looks up a window identity (stub for in-memory store)
func (m *InMemory) LookupWindowIdentity(_ context.Context, project, windowUUID string) (*core.WindowIdentity, error) {
	return nil, nil
}

// SetAgentFocusState is a no-op for the in-memory store.
func (m *InMemory) SetAgentFocusState(_ context.Context, _ string, _ string) error {
	return nil
}

// GetAgentFocusState returns a default "unknown" state for the in-memory store.
func (m *InMemory) GetAgentFocusState(_ context.Context, _ string) (string, time.Time, error) {
	return "unknown", time.Time{}, nil
}

// GetLiveContactPolicy returns the default live contact policy for the in-memory store.
func (m *InMemory) GetLiveContactPolicy(_ context.Context, _ string) (core.ContactPolicy, error) {
	return core.PolicyContactsOnly, nil
}

// SetLiveContactPolicy is a no-op for the in-memory store.
func (m *InMemory) SetLiveContactPolicy(_ context.Context, _ string, _ core.ContactPolicy) error {
	return nil
}

// ListPendingPokes returns an empty list for the in-memory store.
func (m *InMemory) ListPendingPokes(_ context.Context, _, _ string) ([]PendingPoke, error) {
	return []PendingPoke{}, nil
}

// MarkPokeSurfaced is a no-op for the in-memory store.
func (m *InMemory) MarkPokeSurfaced(_ context.Context, _, _, _ string) error {
	return nil
}

// MarkMessageInjected is a no-op for the in-memory store.
func (m *InMemory) MarkMessageInjected(_ context.Context, _, _, _ string) error {
	return nil
}

// UpsertWindowIdentityWithToken verifies that token is bound to the claimed
// agent_id (matches SQLite behavior) before delegating to UpsertWindowIdentity.
// Returns an "agent_token_mismatch" error on failure — callers map to 403.
func (m *InMemory) UpsertWindowIdentityWithToken(ctx context.Context, wi core.WindowIdentity, token string) (*core.WindowIdentity, error) {
	if token == "" {
		return nil, fmt.Errorf("empty token")
	}
	agentID, err := m.AgentForToken(ctx, token)
	if err != nil {
		return nil, fmt.Errorf("agent_token_mismatch")
	}
	if agentID != wi.AgentID {
		return nil, fmt.Errorf("agent_token_mismatch")
	}
	return m.UpsertWindowIdentity(ctx, wi)
}

// LiveTransportEnabled is always enabled in the in-memory store.
func (m *InMemory) LiveTransportEnabled(_ context.Context) (bool, error) {
	return true, nil
}

// SetLiveTransportEnabled is a no-op for the in-memory store.
func (m *InMemory) SetLiveTransportEnabled(_ context.Context, _ bool) error {
	return nil
}
