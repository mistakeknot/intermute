package core

import (
	"errors"
	"fmt"
	"time"
)

type EventType string

const (
	EventMessageCreated   EventType = "message.created"
	EventMessageAck       EventType = "message.ack"
	EventMessageRead      EventType = "message.read"
	EventMessageCompleted EventType = "message.completed"
	EventAgentHeartbeat   EventType = "agent.heartbeat"
)

var (
	ErrNotRecipient    = errors.New("not a message recipient")
	ErrMessageConflict = errors.New("message ID or request key already in use")
)

type Attachment struct {
	Name string
	Path string
}

type Message struct {
	ID          string
	ThreadID    string
	Project     string
	From        string
	To          []string
	CC          []string // Carbon copy recipients
	BCC         []string // Blind carbon copy recipients
	Subject     string   // Message subject line
	Topic       string   // Topic for cross-cutting discovery (lowercased at write time)
	Body        string
	Metadata    map[string]string
	Attachments []Attachment
	Importance  string
	Transport   TransportMode
	AckRequired bool
	Status      string
	CreatedAt   time.Time
	Cursor      uint64
}

// DistinctRecipients preserves first occurrence and To, CC, BCC precedence.
// Keep the original lists intact for hashing a keyed request.
func (m Message) DistinctRecipients() Message {
	seen := make(map[string]bool)
	distinct := func(ids []string) []string {
		var out []string
		for _, id := range ids {
			if !seen[id] {
				out = append(out, id)
				seen[id] = true
			}
		}
		return out
	}
	m.To = distinct(m.To)
	m.CC = distinct(m.CC)
	m.BCC = distinct(m.BCC)
	return m
}

type Event struct {
	// Legacy permits the original unkeyed send and best-effort read/ack semantics.
	Legacy    bool
	ID        string
	Type      EventType
	Agent     string
	Project   string
	Message   Message
	CreatedAt time.Time
	Cursor    uint64
}

type Agent struct {
	ID                string
	SessionID         string
	Name              string
	Project           string
	Token             string // Registration-time token for identity verification
	Capabilities      []string
	Metadata          map[string]string
	Status            string
	ContactPolicy     ContactPolicy
	FocusState        string
	LiveContactPolicy ContactPolicy
	FocusStateUpdated time.Time
	LastSeen          time.Time
	CreatedAt         time.Time
}

// RecipientStatus tracks read/ack status for a message recipient
type RecipientStatus struct {
	AgentID     string     // Recipient agent name
	Kind        string     // to, cc, or bcc
	ReadAt      *time.Time // When the recipient read the message
	AckAt       *time.Time // When the recipient acknowledged the message
	CompletedAt *time.Time
}

// IsRead returns true if the recipient has read the message
func (r *RecipientStatus) IsRead() bool { return r.ReadAt != nil }

// IsAcked returns true if the recipient has acknowledged the message
func (r *RecipientStatus) IsAcked() bool { return r.AckAt != nil }

// StaleAck represents a message requiring acknowledgment that hasn't been acked within a TTL.
type StaleAck struct {
	Message    Message    // The unacked message
	Kind       string     // Recipient kind: to, cc, or bcc
	ReadAt     *time.Time // When the recipient read the message (nil if unread)
	AgeSeconds int        // Seconds since message was created
}

// WindowIdentity maps a tmux window UUID to a stable agent identity.
// Survives session restarts — the agent_id stays the same so reservations,
// inbox, and contacts are preserved.
type WindowIdentity struct {
	ID           string
	Project      string
	WindowUUID   string
	AgentID      string
	DisplayName  string
	TmuxTarget   string
	CreatedAt    time.Time
	LastActiveAt time.Time
	ExpiresAt    *time.Time
}

// Reservation represents a file lock held by an agent
type Reservation struct {
	ID          string        // Unique reservation ID
	AgentID     string        // Agent holding the reservation
	Project     string        // Project scope
	PathPattern string        // Glob pattern for files (e.g., "pkg/events/*.go")
	Exclusive   bool          // True for exclusive lock, false for shared
	Reason      string        // Why this reservation was made
	TTL         time.Duration // Time-to-live (used when creating)
	CreatedAt   time.Time     // When the reservation was created
	ExpiresAt   time.Time     // When the reservation expires
	ReleasedAt  *time.Time    // When explicitly released (nil if not released)
}

// IsActive returns true if the reservation is still active
func (r *Reservation) IsActive() bool {
	return r.ReleasedAt == nil && time.Now().Before(r.ExpiresAt)
}

// ConflictDetail describes a single conflicting reservation.
type ConflictDetail struct {
	ReservationID string    `json:"reservation_id"`
	AgentID       string    `json:"agent_id"`
	AgentName     string    `json:"held_by"`
	Pattern       string    `json:"pattern"`
	Reason        string    `json:"reason,omitempty"`
	ExpiresAt     time.Time `json:"expires_at"`
}

// ConflictError is returned when a reservation conflicts with active reservations.
type ConflictError struct {
	Conflicts []ConflictDetail
}

func (e *ConflictError) Error() string {
	if len(e.Conflicts) == 1 {
		return fmt.Sprintf("reservation conflict with %s (%s)", e.Conflicts[0].AgentName, e.Conflicts[0].Pattern)
	}
	return fmt.Sprintf("reservation conflicts with %d active reservations", len(e.Conflicts))
}
