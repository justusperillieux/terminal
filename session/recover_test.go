package session_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	lifecycle "github.com/justusperillieux/lifecycle"
	lifecyclememory "github.com/justusperillieux/lifecycle/memory"

	terminal "github.com/justusperillieux/terminal"
	"github.com/justusperillieux/terminal/session"
	terminalstore "github.com/justusperillieux/terminal/store"
)

func TestRecoverMarksMissingRunningSessionFailed(t *testing.T) {
	t.Parallel()

	manager, sessions, backend := startedManager(t, "missing-1")
	backend.mu.Lock()
	delete(backend.sessions, "missing-1")
	backend.mu.Unlock()

	if err := manager.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	current, err := sessions.Get(context.Background(), "missing-1")
	if err != nil {
		t.Fatal(err)
	}
	if current.State != terminal.StateFailed || current.Exit == nil || current.Locator != "" || current.PID != 0 {
		t.Fatalf("recovered session = %#v, want sanitized failure", current)
	}
}

func TestRecoverDoesNotOverwriteConcurrentStoppingTransition(t *testing.T) {
	t.Parallel()

	backend := newFakeBackend("fake")
	baseStore := terminalstore.NewMemory()
	sessions := &recoveryStoppingStore{Memory: baseStore}
	manager, err := session.NewManager(session.Options{
		Store: sessions, LifecycleStore: lifecyclememory.NewStore(),
		Backends: []terminal.Backend{backend}, Clock: fixedClock(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Start(context.Background(), validSpec("recovery-stopping-race-1", "fake")); err != nil {
		t.Fatal(err)
	}
	backend.mu.Lock()
	delete(backend.sessions, "recovery-stopping-race-1")
	backend.mu.Unlock()

	if err := manager.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	current, err := baseStore.Get(context.Background(), "recovery-stopping-race-1")
	if err != nil {
		t.Fatal(err)
	}
	if current.State != terminal.StateStopping || current.Exit != nil {
		t.Fatalf("recovery overwrote concurrent stopping transition: %#v", current)
	}
}

func TestRecoverResumesStartingAndStoppingSessions(t *testing.T) {
	t.Parallel()

	backend := newFakeBackend("fake")
	sessions := terminalstore.NewMemory()
	lifecycles := lifecyclememory.NewStore()
	manager, err := session.NewManager(session.Options{
		Store:          sessions,
		LifecycleStore: lifecycles,
		Backends:       []terminal.Backend{backend},
		Clock:          fixedClock(),
	})
	if err != nil {
		t.Fatal(err)
	}
	spec := validSpec("starting-1", "fake")
	if _, err := sessions.CompareAndSwap(context.Background(), terminal.Session{
		ID:        spec.ID,
		Owner:     spec.Owner,
		Backend:   spec.Backend,
		Spec:      spec,
		State:     terminal.StateStarting,
		CreatedAt: fixedTime(),
		UpdatedAt: fixedTime(),
	}, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Start(context.Background(), validSpec("stopping-1", "fake")); err != nil {
		t.Fatal(err)
	}
	stopping, err := sessions.Get(context.Background(), "stopping-1")
	if err != nil {
		t.Fatal(err)
	}
	stopping.State = terminal.StateStopping
	if _, err := sessions.CompareAndSwap(context.Background(), stopping, stopping.Version); err != nil {
		t.Fatal(err)
	}

	if err := manager.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	started, err := sessions.Get(context.Background(), "starting-1")
	if err != nil {
		t.Fatal(err)
	}
	if started.State != terminal.StateRunning {
		t.Fatalf("starting recovery stored %#v", started)
	}
	stopped, err := sessions.Get(context.Background(), "stopping-1")
	if err != nil {
		t.Fatal(err)
	}
	if stopped.State != terminal.StateExited || stopped.Exit == nil {
		t.Fatalf("stopping recovery stored %#v", stopped)
	}
}

func TestRecoverRejectsDifferentLiveIncarnationWithoutAdoption(t *testing.T) {
	t.Parallel()

	manager, sessions, backend := startedManager(t, "live-1")
	stored, err := sessions.Get(context.Background(), "live-1")
	if err != nil {
		t.Fatal(err)
	}
	stored.State = terminal.StateDetached
	stored.AttachEpoch = 7
	if _, err := sessions.CompareAndSwap(context.Background(), stored, stored.Version); err != nil {
		t.Fatal(err)
	}
	backend.mu.Lock()
	live := backend.sessions["live-1"]
	live.Locator = "fake:replacement"
	live.PID = 99
	backend.sessions["live-1"] = live
	backend.mu.Unlock()

	if err := manager.Recover(context.Background()); !errors.Is(err, terminal.ErrConflict) {
		t.Fatalf("Recover() error = %v, want ErrConflict", err)
	}
	current, err := sessions.Get(context.Background(), "live-1")
	if err != nil {
		t.Fatal(err)
	}
	if current.State != terminal.StateDetached || current.AttachEpoch != 7 || current.Locator != stored.Locator || current.PID != stored.PID {
		t.Fatalf("live recovery adopted a different incarnation: %#v", current)
	}
}

func TestRecoverPersistsRetainedBackendExitSnapshot(t *testing.T) {
	t.Parallel()

	manager, sessions, backend := startedManager(t, "recover-exited-1")
	backend.mu.Lock()
	live := backend.sessions["recover-exited-1"]
	live.State = terminal.StateExited
	live.Exit = &terminal.Exit{Code: 9, Signal: "killed", At: fixedTime()}
	live.UpdatedAt = fixedTime()
	backend.sessions["recover-exited-1"] = live
	backend.mu.Unlock()

	if err := manager.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	current, err := sessions.Get(context.Background(), "recover-exited-1")
	if err != nil {
		t.Fatal(err)
	}
	if current.State != terminal.StateExited || current.Exit == nil || current.Exit.Code != 9 || current.Exit.Signal != "killed" {
		t.Fatalf("recovered session = %#v, want retained backend exit", current)
	}
}

func TestRecoverAttestsLiveBackendAfterResize(t *testing.T) {
	t.Parallel()

	manager, _, _ := startedManager(t, "recover-resized-live-1")
	attachment, err := manager.Attach(context.Background(), "recover-resized-live-1", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := attachment.Resize(context.Background(), terminal.Size{Rows: 40, Columns: 120}); err != nil {
		t.Fatal(err)
	}

	if err := manager.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestRecoverHonorsCancellationBeforeMutation(t *testing.T) {
	t.Parallel()

	manager, sessions, _ := startedManager(t, "cancel-1")
	before, err := sessions.Get(context.Background(), "cancel-1")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := manager.Recover(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Recover() error = %v, want context cancellation", err)
	}
	after, err := sessions.Get(context.Background(), "cancel-1")
	if err != nil {
		t.Fatal(err)
	}
	if after.Version != before.Version || after.State != before.State {
		t.Fatalf("canceled recovery changed session from %#v to %#v", before, after)
	}
}

func TestRecoverClearsInterruptedResizeLease(t *testing.T) {
	t.Parallel()

	manager, sessions, _ := startedManager(t, "recover-resize-lease-1")
	current, err := sessions.Get(context.Background(), "recover-resize-lease-1")
	if err != nil {
		t.Fatal(err)
	}
	current.ResizeLease = current.Version + 1
	if _, err := sessions.CompareAndSwap(context.Background(), current, current.Version); err != nil {
		t.Fatal(err)
	}

	if err := manager.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	current, err = sessions.Get(context.Background(), "recover-resize-lease-1")
	if err != nil {
		t.Fatal(err)
	}
	if current.ResizeLease != 0 {
		t.Fatalf("ResizeLease = %d, want cleared", current.ResizeLease)
	}
}

func TestRecoverDoesNotClearActiveResizeLeaseAcrossManagers(t *testing.T) {
	sessions := terminalstore.NewMemory()
	lifecycles := lifecyclememory.NewStore()
	backend := newFakeBackend("fake")
	newManager := func() *session.Manager {
		manager, err := session.NewManager(session.Options{
			Store: sessions, LifecycleStore: lifecycles,
			Backends: []terminal.Backend{backend}, Clock: fixedClock(),
		})
		if err != nil {
			t.Fatal(err)
		}
		return manager
	}
	firstManager := newManager()
	secondManager := newManager()
	if _, err := firstManager.Start(context.Background(), validSpec("recover-active-resize-1", "fake")); err != nil {
		t.Fatal(err)
	}
	attachment, err := firstManager.Attach(context.Background(), "recover-active-resize-1", false)
	if err != nil {
		t.Fatal(err)
	}
	backend.mu.Lock()
	raw := backend.attached["recover-active-resize-1"][0]
	raw.resizeEntered = make(chan struct{})
	raw.resizeRelease = make(chan struct{})
	backend.mu.Unlock()

	resizeResult := make(chan error, 1)
	go func() {
		resizeResult <- attachment.Resize(context.Background(), terminal.Size{Rows: 45, Columns: 132})
	}()
	select {
	case <-raw.resizeEntered:
	case <-time.After(time.Second):
		t.Fatal("Resize() did not reach the backend")
	}

	if err := secondManager.Recover(context.Background()); !errors.Is(err, lifecycle.ErrRunOwned) {
		close(raw.resizeRelease)
		t.Fatalf("concurrent Recover() error = %v, want ErrRunOwned", err)
	}
	current, err := sessions.Get(context.Background(), "recover-active-resize-1")
	if err != nil {
		close(raw.resizeRelease)
		t.Fatal(err)
	}
	if current.ResizeLease == 0 {
		close(raw.resizeRelease)
		t.Fatal("concurrent Recover() cleared the active resize lease")
	}
	concurrent, err := secondManager.Attach(context.Background(), "recover-active-resize-1", true)
	if concurrent != nil {
		_ = concurrent.Close()
	}
	if !errors.Is(err, terminal.ErrConflict) {
		close(raw.resizeRelease)
		t.Fatalf("concurrent Attach() error = %v, want ErrConflict", err)
	}

	close(raw.resizeRelease)
	if err := <-resizeResult; err != nil {
		t.Fatal(err)
	}
	if err := secondManager.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestRecoverSkipsTerminalSessionsBeforeResizeOwnership(t *testing.T) {
	sessions := terminalstore.NewMemory()
	lifecycles := lifecyclememory.NewStore()
	backend := newFakeBackend("fake")
	manager, err := session.NewManager(session.Options{
		Store: sessions, LifecycleStore: lifecycles,
		Backends: []terminal.Backend{backend}, Clock: fixedClock(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Start(context.Background(), validSpec("recover-terminal-1", "fake")); err != nil {
		t.Fatal(err)
	}
	current, err := sessions.Get(context.Background(), "recover-terminal-1")
	if err != nil {
		t.Fatal(err)
	}
	current.State = terminal.StateExited
	current.ResizeLease = current.Version
	current.Exit = &terminal.Exit{Code: 0, At: fixedTime()}
	if _, err := sessions.CompareAndSwap(context.Background(), current, current.Version); err != nil {
		t.Fatal(err)
	}
	ownership, err := lifecycles.Acquire(context.Background(), "terminal/recover-terminal-1/resize")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := ownership.Release(context.Background()); err != nil {
			t.Error(err)
		}
	}()

	if err := manager.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestRecoverMarksSessionWithUnavailableBackendFailed(t *testing.T) {
	t.Parallel()

	sessions := terminalstore.NewMemory()
	spec := validSpec("unavailable-1", "gone")
	if _, err := sessions.CompareAndSwap(context.Background(), terminal.Session{
		ID:        spec.ID,
		Owner:     spec.Owner,
		Backend:   spec.Backend,
		Locator:   "gone:unavailable-1",
		Spec:      spec,
		State:     terminal.StateRunning,
		PID:       81,
		CreatedAt: fixedTime(),
		UpdatedAt: fixedTime(),
	}, 0); err != nil {
		t.Fatal(err)
	}
	manager, err := session.NewManager(session.Options{
		Store:          sessions,
		LifecycleStore: lifecyclememory.NewStore(),
		Backends:       []terminal.Backend{newFakeBackend("other")},
		Clock:          fixedClock(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	current, err := sessions.Get(context.Background(), spec.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.State != terminal.StateFailed || current.Locator != "" || current.PID != 0 {
		t.Fatalf("recovered session = %#v, want unavailable failure", current)
	}
}

type recoveryStoppingStore struct {
	*terminalstore.Memory
	once sync.Once
}

func (store *recoveryStoppingStore) CompareAndSwap(
	ctx context.Context,
	current terminal.Session,
	expectedVersion uint64,
) (terminal.Session, error) {
	if current.State != terminal.StateFailed {
		return store.Memory.CompareAndSwap(ctx, current, expectedVersion)
	}
	injected := false
	store.once.Do(func() {
		injected = true
		latest, err := store.Memory.Get(ctx, current.ID)
		if err != nil {
			return
		}
		latest.State = terminal.StateStopping
		latest.UpdatedAt = fixedTime()
		_, _ = store.Memory.CompareAndSwap(ctx, latest, latest.Version)
	})
	if injected {
		return terminal.Session{}, terminal.ErrConflict
	}
	return store.Memory.CompareAndSwap(ctx, current, expectedVersion)
}
