package storage

import (
	"context"

	"github.com/mistakeknot/intermute/internal/core"
)

// KeyedMessageStore commits an async message and its retry receipt atomically.
type KeyedMessageStore interface {
	LookupMessageReceipt(ctx context.Context, requested core.Message, key string) (MessageReceipt, error)
	CommitKeyedMessage(ctx context.Context, requested, delivered core.Message, key string) (MessageReceipt, error)
}

type MessageReceipt struct {
	MessageID  string
	Cursor     uint64
	Replay     bool
	To, Denied []string // Original delivery outcome on replay
}
