package session_test

import (
	"context"
	"errors"
	"sort"
	"sync"
	"time"

	terminal "github.com/justusschock/go-terminal"
)

type fakeBackend struct {
	name string

	mu       sync.Mutex
	sessions map[terminal.SessionID]terminal.Session
	startErr error
	starts   int
	kills    int
}

func newFakeBackend(name string) *fakeBackend {
	return &fakeBackend{name: name, sessions: make(map[terminal.SessionID]terminal.Session)}
}

func (backend *fakeBackend) Name() string {
	return backend.name
}

func (backend *fakeBackend) Start(ctx context.Context, spec terminal.Spec) (terminal.Session, error) {
	if err := ctx.Err(); err != nil {
		return terminal.Session{}, err
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	backend.starts++
	if backend.startErr != nil {
		return terminal.Session{}, backend.startErr
	}
	if _, exists := backend.sessions[spec.ID]; exists {
		return terminal.Session{}, terminal.ErrConflict
	}
	now := fixedTime()
	started := terminal.Session{
		ID:        spec.ID,
		Owner:     spec.Owner,
		Backend:   spec.Backend,
		Locator:   "fake:" + string(spec.ID),
		Spec:      spec.Clone(),
		State:     terminal.StateRunning,
		PID:       42,
		CreatedAt: now,
		UpdatedAt: now,
	}
	backend.sessions[spec.ID] = started.Clone()
	return started, nil
}

func (backend *fakeBackend) Inspect(ctx context.Context, id terminal.SessionID) (terminal.Session, error) {
	if err := ctx.Err(); err != nil {
		return terminal.Session{}, err
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	current, exists := backend.sessions[id]
	if !exists {
		return terminal.Session{}, terminal.ErrNotFound
	}
	return current.Clone(), nil
}

func (backend *fakeBackend) List(ctx context.Context) ([]terminal.Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	sessions := make([]terminal.Session, 0, len(backend.sessions))
	for _, current := range backend.sessions {
		sessions = append(sessions, current.Clone())
	}
	sort.Slice(sessions, func(left, right int) bool { return sessions[left].ID < sessions[right].ID })
	return sessions, nil
}

func (*fakeBackend) Attach(context.Context, terminal.SessionID, bool) (terminal.Attachment, error) {
	return nil, terminal.ErrUnsupported
}

func (*fakeBackend) Signal(context.Context, terminal.SessionID, string) error {
	return terminal.ErrUnsupported
}

func (backend *fakeBackend) Kill(ctx context.Context, id terminal.SessionID) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	backend.kills++
	delete(backend.sessions, id)
	return nil
}

func (backend *fakeBackend) counts() (starts, kills int) {
	backend.mu.Lock()
	defer backend.mu.Unlock()
	return backend.starts, backend.kills
}

func fixedTime() time.Time {
	return time.Date(2026, time.July, 16, 12, 0, 0, 0, time.UTC)
}

func fixedClock() func() time.Time {
	return fixedTime
}

var errInjected = errors.New("injected secret backend detail")
