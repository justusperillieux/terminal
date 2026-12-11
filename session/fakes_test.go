package session_test

import (
	"context"
	"errors"
	"io"
	"sort"
	"sync"
	"time"

	terminal "github.com/justusperillieux/terminal"
)

type fakeBackend struct {
	name string

	mu                        sync.Mutex
	sessions                  map[terminal.SessionID]terminal.Session
	startErr                  error
	startErrAfterCreate       error
	inspectAfterStartErr      error
	inspectAfterStartFailures int
	starts                    int
	kills                     int
	attaches                  int
	onKill                    func()
	retainExited              bool
	attached                  map[terminal.SessionID][]*fakeAttachment
}

func newFakeBackend(name string) *fakeBackend {
	return &fakeBackend{
		name:     name,
		sessions: make(map[terminal.SessionID]terminal.Session),
		attached: make(map[terminal.SessionID][]*fakeAttachment),
	}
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
	if backend.startErrAfterCreate != nil {
		return terminal.Session{}, backend.startErrAfterCreate
	}
	return started, nil
}

func (backend *fakeBackend) Inspect(ctx context.Context, id terminal.SessionID) (terminal.Session, error) {
	if err := ctx.Err(); err != nil {
		return terminal.Session{}, err
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if backend.starts > 0 && backend.inspectAfterStartFailures > 0 {
		backend.inspectAfterStartFailures--
		return terminal.Session{}, backend.inspectAfterStartErr
	}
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

func (backend *fakeBackend) Attach(ctx context.Context, id terminal.SessionID, readOnly bool) (terminal.Attachment, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if _, exists := backend.sessions[id]; !exists {
		return nil, terminal.ErrNotFound
	}
	attachment := &fakeAttachment{
		readOnly: readOnly,
		done:     make(chan terminal.Exit, 1),
	}
	backend.attaches++
	backend.attached[id] = append(backend.attached[id], attachment)
	return attachment, nil
}

func (*fakeBackend) Signal(context.Context, terminal.SessionID, string) error {
	return terminal.ErrUnsupported
}

func (backend *fakeBackend) Kill(ctx context.Context, id terminal.SessionID) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	backend.mu.Lock()
	backend.kills++
	onKill := backend.onKill
	backend.mu.Unlock()
	if onKill != nil {
		onKill()
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if backend.retainExited {
		current, exists := backend.sessions[id]
		if !exists {
			return terminal.ErrNotFound
		}
		current.State = terminal.StateExited
		current.UpdatedAt = fixedTime()
		current.Exit = &terminal.Exit{Code: 137, Signal: "killed", At: fixedTime()}
		backend.sessions[id] = current
		return nil
	}
	delete(backend.sessions, id)
	return nil
}

func (backend *fakeBackend) counts() (starts, kills int) {
	backend.mu.Lock()
	defer backend.mu.Unlock()
	return backend.starts, backend.kills
}

func (backend *fakeBackend) exit(id terminal.SessionID, exit terminal.Exit) {
	backend.mu.Lock()
	delete(backend.sessions, id)
	attachments := append([]*fakeAttachment(nil), backend.attached[id]...)
	backend.mu.Unlock()
	for _, attachment := range attachments {
		attachment.done <- exit
		close(attachment.done)
	}
}

type fakeAttachment struct {
	readOnly bool
	done     chan terminal.Exit

	mu            sync.Mutex
	closed        bool
	closeN        int
	lastSize      terminal.Size
	resizeEntered chan struct{}
	resizeRelease chan struct{}
	resizeOnce    sync.Once
}

func (*fakeAttachment) Read([]byte) (int, error) {
	return 0, io.EOF
}

func (attachment *fakeAttachment) Write(value []byte) (int, error) {
	attachment.mu.Lock()
	defer attachment.mu.Unlock()
	if attachment.closed {
		return 0, io.ErrClosedPipe
	}
	if attachment.readOnly {
		return 0, terminal.ErrUnsupported
	}
	return len(value), nil
}

func (attachment *fakeAttachment) Resize(ctx context.Context, size terminal.Size) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := size.Validate(); err != nil {
		return err
	}
	attachment.mu.Lock()
	defer attachment.mu.Unlock()
	if attachment.closed {
		return io.ErrClosedPipe
	}
	if attachment.readOnly {
		return terminal.ErrUnsupported
	}
	attachment.resizeOnce.Do(func() {
		if attachment.resizeEntered != nil {
			close(attachment.resizeEntered)
		}
	})
	if attachment.resizeRelease != nil {
		select {
		case <-attachment.resizeRelease:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	attachment.lastSize = size
	return nil
}

func (attachment *fakeAttachment) Close() error {
	attachment.mu.Lock()
	defer attachment.mu.Unlock()
	attachment.closeN++
	attachment.closed = true
	return nil
}

func (attachment *fakeAttachment) Done() <-chan terminal.Exit {
	return attachment.done
}

func fixedTime() time.Time {
	return time.Date(2026, time.July, 16, 12, 0, 0, 0, time.UTC)
}

func fixedClock() func() time.Time {
	return fixedTime
}

var errInjected = errors.New("injected secret backend detail")
var errInspectInjected = errors.New("injected secret inspection detail")
