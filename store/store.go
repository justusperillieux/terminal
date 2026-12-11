// Package store defines versioned terminal session persistence contracts.
// The provided Memory implementation is process-local; callers requiring
// restart recovery must supply a durable Store implementation.
package store

import (
	"context"

	"github.com/justusperillieux/terminal"
)

// Store persists validated terminal sessions without retaining or returning
// aliases to caller-owned data.
type Store interface {
	// Get returns ErrNotFound when id has no stored session.
	Get(context.Context, terminal.SessionID) (terminal.Session, error)
	// CompareAndSwap creates a version-zero session when expectedVersion is zero,
	// or updates an existing session whose input and stored versions both equal
	// a positive expectedVersion. Version conflicts and overflow return
	// ErrConflict.
	CompareAndSwap(context.Context, terminal.Session, uint64) (terminal.Session, error)
	// List returns all sessions for a zero state, or exact matches for a valid
	// nonzero state, sorted by session ID.
	List(context.Context, terminal.State) ([]terminal.Session, error)
}
