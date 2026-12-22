package storage

import (
	"context"

	"github.com/mistakeknot/intermute/internal/core"
)

// KeyedMessageStore commits an async message and its retry receipt atomically.
type KeyedMessageStore interface {
	AppendKeyedMessage(context.Context, core.Message, string) (MessageReceipt, error)
}

type MessageReceipt struct {
	MessageID string
	Cursor    uint64
	Replay    bool
}
