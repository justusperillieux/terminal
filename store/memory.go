package store

import (
	"context"
	"math"
	"sort"
	"sync"

	"github.com/justusperillieux/terminal"
)

var _ Store = (*Memory)(nil)

// Memory is a race-safe, process-local Store implementation.
type Memory struct {
	mu       sync.RWMutex
	sessions map[terminal.SessionID]terminal.Session
}

// NewMemory returns an empty in-memory session store.
func NewMemory() *Memory {
	return &Memory{sessions: make(map[terminal.SessionID]terminal.Session)}
}

// Get returns an independently owned copy of one session.
func (memory *Memory) Get(ctx context.Context, id terminal.SessionID) (terminal.Session, error) {
	if err := ctx.Err(); err != nil {
		return terminal.Session{}, err
	}

	memory.mu.RLock()
	defer memory.mu.RUnlock()
	if err := ctx.Err(); err != nil {
		return terminal.Session{}, err
	}

	session, exists := memory.sessions[id]
	if !exists {
		return terminal.Session{}, terminal.ErrNotFound
	}
	return session.Clone(), nil
}

// CompareAndSwap creates or updates a validated session at one exact version.
func (memory *Memory) CompareAndSwap(
	ctx context.Context,
	session terminal.Session,
	expectedVersion uint64,
) (terminal.Session, error) {
	if err := ctx.Err(); err != nil {
		return terminal.Session{}, err
	}
	if err := session.Validate(); err != nil {
		return terminal.Session{}, err
	}

	memory.mu.Lock()
	defer memory.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return terminal.Session{}, err
	}

	current, exists := memory.sessions[session.ID]
	if expectedVersion == 0 {
		if exists || session.Version != 0 {
			return terminal.Session{}, terminal.ErrConflict
		}
		session.Version = 1
	} else {
		versionsMatch := exists && current.Version == expectedVersion && session.Version == expectedVersion
		if !versionsMatch || expectedVersion == math.MaxUint64 {
			return terminal.Session{}, terminal.ErrConflict
		}
		session.Version = expectedVersion + 1
	}

	if memory.sessions == nil {
		memory.sessions = make(map[terminal.SessionID]terminal.Session)
	}
	stored := session.Clone()
	memory.sessions[stored.ID] = stored
	return stored.Clone(), nil
}

// List returns defensive copies sorted by session ID. A zero state selects all
// sessions; a nonzero state selects exact matches.
func (memory *Memory) List(ctx context.Context, state terminal.State) ([]terminal.Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if state != "" {
		if err := state.Validate(); err != nil {
			return nil, err
		}
	}

	memory.mu.RLock()
	defer memory.mu.RUnlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	sessions := make([]terminal.Session, 0, len(memory.sessions))
	for _, session := range memory.sessions {
		if state == "" || session.State == state {
			sessions = append(sessions, session.Clone())
		}
	}
	sort.Slice(sessions, func(left, right int) bool {
		return sessions[left].ID < sessions[right].ID
	})
	return sessions, nil
}
