package session_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	lifecyclememory "github.com/justusperillieux/lifecycle/memory"

	terminal "github.com/justusperillieux/terminal"
	"github.com/justusperillieux/terminal/session"
	terminalstore "github.com/justusperillieux/terminal/store"
)

func TestStartPersistsFiniteLifecycleTransaction(t *testing.T) {
	t.Parallel()

	backend := newFakeBackend("fake")
	sessions := terminalstore.NewMemory()
	manager, err := session.NewManager(session.Options{
		Store:          sessions,
		LifecycleStore: lifecyclememory.NewStore(),
		Backends:       []terminal.Backend{backend},
		Clock:          fixedClock(),
	})
	if err != nil {
		t.Fatal(err)
	}

	started, err := manager.Start(context.Background(), validSpec("start-1", "fake"))
	if err != nil {
		t.Fatal(err)
	}
	if started.State != terminal.StateRunning || started.Version != 2 || started.Locator != "fake:start-1" || started.PID != 42 {
		t.Fatalf("Start() = %#v", started)
	}
	stored, err := sessions.Get(context.Background(), started.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.State != terminal.StateRunning || stored.Version != 2 || stored.Spec.ID != started.ID {
		t.Fatalf("stored session = %#v", stored)
	}
	starts, kills := backend.counts()
	if starts != 1 || kills != 0 {
		t.Fatalf("backend calls = starts %d, kills %d", starts, kills)
	}
}

func TestStartFailurePersistsSanitizedFailedState(t *testing.T) {
	t.Parallel()

	backend := newFakeBackend("fake")
	backend.startErr = errInjected
	sessions := terminalstore.NewMemory()
	manager, err := session.NewManager(session.Options{
		Store:          sessions,
		LifecycleStore: lifecyclememory.NewStore(),
		Backends:       []terminal.Backend{backend},
		Clock:          fixedClock(),
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := manager.Start(context.Background(), validSpec("failed-1", "fake")); !errors.Is(err, errInjected) {
		t.Fatalf("Start() error = %v, want injected error", err)
	}
	stored, err := sessions.Get(context.Background(), "failed-1")
	if err != nil {
		t.Fatal(err)
	}
	if stored.State != terminal.StateFailed || stored.Exit == nil {
		t.Fatalf("stored session = %#v, want failed outcome", stored)
	}
	if strings.Contains(stored.Exit.Err, errInjected.Error()) {
		t.Fatalf("stored failure leaked backend error: %#v", stored.Exit)
	}
	starts, kills := backend.counts()
	if starts != 1 || kills != 0 {
		t.Fatalf("backend calls = starts %d, kills %d", starts, kills)
	}
}

func TestStartLifecycleMetadataSanitizesHookErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		id       terminal.SessionID
		backend  *fakeBackend
		sessions terminalstore.Store
	}{
		{
			name: "backend start", id: "sanitize-backend-start-1",
			backend: func() *fakeBackend {
				backend := newFakeBackend("fake")
				backend.startErr = errInjected
				return backend
			}(),
			sessions: terminalstore.NewMemory(),
		},
		{
			name: "persist starting", id: "sanitize-persist-starting-1",
			backend:  newFakeBackend("fake"),
			sessions: &getErrorStore{Store: terminalstore.NewMemory(), err: errInjected},
		},
		{
			name: "persist running", id: "sanitize-persist-running-1",
			backend:  newFakeBackend("fake"),
			sessions: &committedErrorStore{Store: terminalstore.NewMemory()},
		},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			lifecycles := lifecyclememory.NewStore()
			manager, err := session.NewManager(session.Options{
				Store: test.sessions, LifecycleStore: lifecycles,
				Backends: []terminal.Backend{test.backend}, Clock: fixedClock(),
			})
			if err != nil {
				t.Fatal(err)
			}

			if _, err := manager.Start(context.Background(), validSpec(test.id, "fake")); err == nil {
				t.Fatal("Start() unexpectedly succeeded")
			}
			snapshot, err := lifecycles.Load(context.Background(), "terminal/"+string(test.id)+"/start")
			if err != nil {
				t.Fatal(err)
			}
			foundFailure := false
			for name, phase := range snapshot.Phases {
				if phase.LastError == "" {
					continue
				}
				foundFailure = true
				if strings.Contains(phase.LastError, errInjected.Error()) || strings.Contains(phase.LastError, errInspectInjected.Error()) {
					t.Fatalf("phase %q leaked hook detail in LastError: %q", name, phase.LastError)
				}
			}
			if !foundFailure {
				t.Fatalf("snapshot = %#v, want a recorded sanitized failure", snapshot)
			}
		})
	}
}

func TestStartRollsBackAfterAmbiguousRunningPersistence(t *testing.T) {
	t.Parallel()

	backend := newFakeBackend("fake")
	baseStore := terminalstore.NewMemory()
	sessions := &committedErrorStore{Store: baseStore}
	manager, err := session.NewManager(session.Options{
		Store:          sessions,
		LifecycleStore: lifecyclememory.NewStore(),
		Backends:       []terminal.Backend{backend},
		Clock:          fixedClock(),
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := manager.Start(context.Background(), validSpec("rollback-1", "fake")); !errors.Is(err, errInjected) {
		t.Fatalf("Start() error = %v, want injected persistence error", err)
	}
	stored, err := baseStore.Get(context.Background(), "rollback-1")
	if err != nil {
		t.Fatal(err)
	}
	if stored.State != terminal.StateFailed || stored.Locator != "" || stored.PID != 0 {
		t.Fatalf("stored session = %#v, want sanitized failed state", stored)
	}
	starts, kills := backend.counts()
	if starts != 1 || kills != 1 {
		t.Fatalf("backend calls = starts %d, kills %d", starts, kills)
	}
}

func TestStartAdoptsMatchingProcessAfterPostCreateError(t *testing.T) {
	t.Parallel()

	backend := newFakeBackend("fake")
	backend.startErrAfterCreate = errInjected
	sessions := terminalstore.NewMemory()
	manager, err := session.NewManager(session.Options{
		Store: sessions, LifecycleStore: lifecyclememory.NewStore(),
		Backends: []terminal.Backend{backend}, Clock: fixedClock(),
	})
	if err != nil {
		t.Fatal(err)
	}

	started, err := manager.Start(context.Background(), validSpec("post-create-adopt-1", "fake"))
	if err != nil {
		t.Fatal(err)
	}
	if started.State != terminal.StateRunning || started.PID != 42 {
		t.Fatalf("Start() = %#v, want adopted running process", started)
	}
	starts, kills := backend.counts()
	if starts != 1 || kills != 0 {
		t.Fatalf("backend calls = starts %d, kills %d", starts, kills)
	}
}

func TestStartRollsBackWhenPostCreateInspectionRemainsAmbiguous(t *testing.T) {
	t.Parallel()

	backend := newFakeBackend("fake")
	backend.startErrAfterCreate = errInjected
	backend.inspectAfterStartErr = errInspectInjected
	backend.inspectAfterStartFailures = 2
	sessions := terminalstore.NewMemory()
	manager, err := session.NewManager(session.Options{
		Store: sessions, LifecycleStore: lifecyclememory.NewStore(),
		Backends: []terminal.Backend{backend}, Clock: fixedClock(),
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := manager.Start(context.Background(), validSpec("post-create-rollback-1", "fake")); err == nil {
		t.Fatal("Start() unexpectedly succeeded")
	}
	stored, err := sessions.Get(context.Background(), "post-create-rollback-1")
	if err != nil {
		t.Fatal(err)
	}
	if stored.State != terminal.StateFailed || stored.Locator != "" || stored.PID != 0 {
		t.Fatalf("stored session = %#v, want sanitized failed state", stored)
	}
	starts, kills := backend.counts()
	if starts != 1 || kills != 1 {
		t.Fatalf("backend calls = starts %d, kills %d; ambiguous process must be rolled back", starts, kills)
	}
}

func TestAttachCloseUsesGenerationToProtectNewerAttachment(t *testing.T) {
	t.Parallel()

	manager, sessions, _ := startedManager(t, "attach-1")
	first, err := manager.Attach(context.Background(), "attach-1", true)
	if err != nil {
		t.Fatal(err)
	}
	second, err := manager.Attach(context.Background(), "attach-1", true)
	if err != nil {
		t.Fatal(err)
	}
	if first.Epoch() != 1 || second.Epoch() != 2 {
		t.Fatalf("attachment epochs = %d, %d", first.Epoch(), second.Epoch())
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	current, err := sessions.Get(context.Background(), "attach-1")
	if err != nil {
		t.Fatal(err)
	}
	if current.State != terminal.StateRunning || current.AttachEpoch != 2 {
		t.Fatalf("stale close stored %#v", current)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	current, err = sessions.Get(context.Background(), "attach-1")
	if err != nil {
		t.Fatal(err)
	}
	if current.State != terminal.StateDetached || current.AttachEpoch != 2 {
		t.Fatalf("latest close stored %#v", current)
	}
}

func TestAttachAdoptsDurableGenerationAfterCommitThenError(t *testing.T) {
	t.Parallel()

	backend := newFakeBackend("fake")
	baseStore := terminalstore.NewMemory()
	sessions := &committedAttachErrorStore{Store: baseStore}
	manager, err := session.NewManager(session.Options{
		Store: sessions, LifecycleStore: lifecyclememory.NewStore(),
		Backends: []terminal.Backend{backend}, Clock: fixedClock(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Start(context.Background(), validSpec("attach-commit-error-1", "fake")); err != nil {
		t.Fatal(err)
	}

	attachment, err := manager.Attach(context.Background(), "attach-commit-error-1", true)
	if err != nil {
		t.Fatal(err)
	}
	if attachment.Epoch() != 1 {
		t.Fatalf("attachment epoch = %d, want committed epoch 1", attachment.Epoch())
	}
	backend.mu.Lock()
	raw := backend.attached["attach-commit-error-1"][0]
	backend.mu.Unlock()
	raw.mu.Lock()
	closed := raw.closed
	raw.mu.Unlock()
	if closed {
		t.Fatal("Attach() closed the backend handle after its durable generation committed")
	}
	if err := attachment.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestResizePersistsOnlyTheCurrentAttachmentGeneration(t *testing.T) {
	t.Parallel()

	manager, sessions, _ := startedManager(t, "resize-1")
	attachment, err := manager.Attach(context.Background(), "resize-1", false)
	if err != nil {
		t.Fatal(err)
	}
	resized := terminal.Size{Rows: 40, Columns: 120}
	if err := manager.Resize(context.Background(), "resize-1", attachment.Epoch(), resized); err != nil {
		t.Fatal(err)
	}
	current, err := sessions.Get(context.Background(), "resize-1")
	if err != nil {
		t.Fatal(err)
	}
	if current.Spec.Size != resized {
		t.Fatalf("stored size = %#v, want %#v", current.Spec.Size, resized)
	}
	if err := manager.Resize(context.Background(), "resize-1", attachment.Epoch()+1, resized); !errors.Is(err, terminal.ErrDetached) {
		t.Fatalf("stale Resize() error = %v, want ErrDetached", err)
	}
}

func TestResizeLeaseFencesConcurrentAttachAcrossManagers(t *testing.T) {
	t.Parallel()

	firstManager, sessions, backend := startedManager(t, "resize-fence-1")
	attachment, err := firstManager.Attach(context.Background(), "resize-fence-1", false)
	if err != nil {
		t.Fatal(err)
	}
	backend.mu.Lock()
	raw := backend.attached["resize-fence-1"][0]
	raw.resizeEntered = make(chan struct{})
	raw.resizeRelease = make(chan struct{})
	backend.mu.Unlock()

	secondManager, err := session.NewManager(session.Options{
		Store: sessions, LifecycleStore: lifecyclememory.NewStore(),
		Backends: []terminal.Backend{backend}, Clock: fixedClock(),
	})
	if err != nil {
		t.Fatal(err)
	}
	wantSize := terminal.Size{Rows: 45, Columns: 132}
	resizeResult := make(chan error, 1)
	go func() {
		resizeResult <- firstManager.Resize(context.Background(), "resize-fence-1", attachment.Epoch(), wantSize)
	}()
	select {
	case <-raw.resizeEntered:
	case <-time.After(time.Second):
		t.Fatal("Resize() did not reach the backend")
	}

	concurrent, err := secondManager.Attach(context.Background(), "resize-fence-1", true)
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
	current, err := sessions.Get(context.Background(), "resize-fence-1")
	if err != nil {
		t.Fatal(err)
	}
	if current.AttachEpoch != attachment.Epoch() || current.Spec.Size != wantSize {
		t.Fatalf("stored session = %#v, want fenced resize at epoch %d", current, attachment.Epoch())
	}
}

func TestKillPersistsStoppingBeforeBackendEffectAndExitedAfterAbsence(t *testing.T) {
	t.Parallel()

	manager, sessions, backend := startedManager(t, "kill-1")
	backend.mu.Lock()
	backend.onKill = func() {
		current, err := sessions.Get(context.Background(), "kill-1")
		if err != nil {
			t.Errorf("Get during Kill() error = %v", err)
			return
		}
		if current.State != terminal.StateStopping {
			t.Errorf("state during backend Kill() = %q, want stopping", current.State)
		}
	}
	backend.mu.Unlock()

	if err := manager.Kill(context.Background(), "kill-1"); err != nil {
		t.Fatal(err)
	}
	current, err := sessions.Get(context.Background(), "kill-1")
	if err != nil {
		t.Fatal(err)
	}
	if current.State != terminal.StateExited || current.Exit == nil || current.Exit.Signal != "kill" {
		t.Fatalf("stored session = %#v, want killed exit", current)
	}
	if err := manager.Kill(context.Background(), "kill-1"); err != nil {
		t.Fatal(err)
	}
	_, kills := backend.counts()
	if kills != 1 {
		t.Fatalf("backend kill calls = %d, want 1", kills)
	}
}

func TestKillPersistsRetainedBackendExitSnapshot(t *testing.T) {
	t.Parallel()

	manager, sessions, backend := startedManager(t, "kill-retained-1")
	backend.mu.Lock()
	backend.retainExited = true
	backend.mu.Unlock()

	if err := manager.Kill(context.Background(), "kill-retained-1"); err != nil {
		t.Fatal(err)
	}
	current, err := sessions.Get(context.Background(), "kill-retained-1")
	if err != nil {
		t.Fatal(err)
	}
	if current.State != terminal.StateExited || current.Exit == nil || current.Exit.Code != 137 || current.Exit.Signal != "killed" {
		t.Fatalf("stored session = %#v, want retained backend exit", current)
	}
}

func TestKillAttestsRetainedBackendAfterResize(t *testing.T) {
	t.Parallel()

	manager, sessions, backend := startedManager(t, "kill-resized-retained-1")
	attachment, err := manager.Attach(context.Background(), "kill-resized-retained-1", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := attachment.Resize(context.Background(), terminal.Size{Rows: 40, Columns: 120}); err != nil {
		t.Fatal(err)
	}
	backend.mu.Lock()
	backend.retainExited = true
	backend.mu.Unlock()

	if err := manager.Kill(context.Background(), "kill-resized-retained-1"); err != nil {
		t.Fatal(err)
	}
	current, err := sessions.Get(context.Background(), "kill-resized-retained-1")
	if err != nil {
		t.Fatal(err)
	}
	if current.State != terminal.StateExited || current.Exit == nil || current.Exit.Code != 137 {
		t.Fatalf("stored session = %#v, want retained backend exit after resize", current)
	}
}

func TestStartRejectsExistingBackendSessionWithDifferentFullSpec(t *testing.T) {
	t.Parallel()

	tests := map[string]func(*terminal.Spec){
		"owner": func(spec *terminal.Spec) { spec.Owner = "different-owner" },
		"arguments": func(spec *terminal.Spec) {
			spec.Args = []string{"different-argument"}
		},
		"environment": func(spec *terminal.Spec) {
			spec.Env = map[string]string{"TERM_IDENTITY": "different-value"}
		},
	}
	for name, mutate := range tests {
		name, mutate := name, mutate
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			backend := newFakeBackend("fake")
			requested := validSpec(terminal.SessionID("identity-"+name), "fake")
			requested.Args = []string{"requested-argument"}
			requested.Env = map[string]string{"TERM_IDENTITY": "requested-value"}
			other := requested.Clone()
			mutate(&other)
			backend.sessions[requested.ID] = terminal.Session{
				ID: requested.ID, Owner: other.Owner, Backend: other.Backend,
				Locator: "fake:" + string(requested.ID), Spec: other,
				State: terminal.StateRunning, PID: 42,
				CreatedAt: fixedTime(), UpdatedAt: fixedTime(),
			}
			manager, err := session.NewManager(session.Options{
				Store: terminalstore.NewMemory(), LifecycleStore: lifecyclememory.NewStore(),
				Backends: []terminal.Backend{backend}, Clock: fixedClock(),
			})
			if err != nil {
				t.Fatal(err)
			}

			if _, err := manager.Start(context.Background(), requested); !errors.Is(err, terminal.ErrConflict) {
				t.Fatalf("Start() error = %v, want ErrConflict", err)
			}
			starts, kills := backend.counts()
			if starts != 0 || kills != 0 {
				t.Fatalf("backend calls = starts %d, kills %d; mismatched process must not be adopted or killed", starts, kills)
			}
		})
	}
}

func TestAttachmentForwardsAndPersistsProcessExit(t *testing.T) {
	t.Parallel()

	manager, sessions, backend := startedManager(t, "exit-1")
	attachment, err := manager.Attach(context.Background(), "exit-1", true)
	if err != nil {
		t.Fatal(err)
	}
	wantExit := terminal.Exit{Code: 17, At: fixedTime()}
	backend.exit("exit-1", wantExit)
	gotExit, ok := <-attachment.Done()
	if !ok || gotExit.Code != wantExit.Code || !gotExit.At.Equal(wantExit.At) {
		t.Fatalf("Done() = (%#v, %t), want %#v", gotExit, ok, wantExit)
	}
	if _, ok := <-attachment.Done(); ok {
		t.Fatal("Done() yielded more than one exit")
	}
	current := waitForState(t, sessions, "exit-1", terminal.StateExited)
	if current.State != terminal.StateExited || current.Exit == nil || current.Exit.Code != wantExit.Code {
		t.Fatalf("stored session = %#v, want observed exit", current)
	}
}

func TestAttachmentDeliversExitWithoutWaitingForDurableStore(t *testing.T) {
	t.Parallel()

	backend := newFakeBackend("fake")
	baseStore := terminalstore.NewMemory()
	sessions := &blockingExitStore{
		Store:     baseStore,
		entered:   make(chan struct{}),
		release:   make(chan struct{}),
		completed: make(chan struct{}),
	}
	manager, err := session.NewManager(session.Options{
		Store:          sessions,
		LifecycleStore: lifecyclememory.NewStore(),
		Backends:       []terminal.Backend{backend},
		Clock:          fixedClock(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Start(context.Background(), validSpec("blocked-exit-1", "fake")); err != nil {
		t.Fatal(err)
	}
	attachment, err := manager.Attach(context.Background(), "blocked-exit-1", true)
	if err != nil {
		t.Fatal(err)
	}
	wantExit := terminal.Exit{Code: 23, At: fixedTime()}
	backend.exit("blocked-exit-1", wantExit)
	select {
	case <-sessions.entered:
	case <-time.After(time.Second):
		t.Fatal("exit observer did not reach durable store")
	}
	defer func() {
		select {
		case <-sessions.release:
		default:
			close(sessions.release)
		}
	}()

	select {
	case got := <-attachment.Done():
		if got.Code != wantExit.Code {
			t.Fatalf("Done() exit = %#v, want %#v", got, wantExit)
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("Done() waited for blocked durable persistence")
	}
	close(sessions.release)
	select {
	case <-sessions.completed:
	case <-time.After(time.Second):
		t.Fatal("exit persistence did not resume")
	}
}

func TestAttachmentReportsSuccessfulExitPersistence(t *testing.T) {
	t.Parallel()

	manager, _, backend := startedManager(t, "exit-persistence-success-1")
	attachment, err := manager.Attach(context.Background(), "exit-persistence-success-1", true)
	if err != nil {
		t.Fatal(err)
	}
	backend.exit("exit-persistence-success-1", terminal.Exit{Code: 0, At: fixedTime()})
	if _, ok := <-attachment.Done(); !ok {
		t.Fatal("Done() closed without an exit")
	}
	if err, ok := <-attachment.ExitPersistenceDone(); !ok || err != nil {
		t.Fatalf("ExitPersistenceDone() = (%v, %t), want successful result", err, ok)
	}
	if _, ok := <-attachment.ExitPersistenceDone(); ok {
		t.Fatal("ExitPersistenceDone() yielded more than one result")
	}
}

func TestAttachmentBoundsAndReportsBlockedExitPersistence(t *testing.T) {
	t.Parallel()

	backend := newFakeBackend("fake")
	baseStore := terminalstore.NewMemory()
	sessions := &blockingExitStore{
		Store: baseStore, entered: make(chan struct{}), release: make(chan struct{}), completed: make(chan struct{}),
	}
	manager, err := session.NewManager(session.Options{
		Store: sessions, LifecycleStore: lifecyclememory.NewStore(),
		Backends: []terminal.Backend{backend}, Clock: fixedClock(),
		ExitPersistenceTimeout: 25 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Start(context.Background(), validSpec("exit-persistence-timeout-1", "fake")); err != nil {
		t.Fatal(err)
	}
	attachment, err := manager.Attach(context.Background(), "exit-persistence-timeout-1", true)
	if err != nil {
		t.Fatal(err)
	}
	backend.exit("exit-persistence-timeout-1", terminal.Exit{Code: 7, At: fixedTime()})
	select {
	case <-sessions.entered:
	case <-time.After(time.Second):
		t.Fatal("exit observer did not reach durable store")
	}
	defer close(sessions.release)
	if _, ok := <-attachment.Done(); !ok {
		t.Fatal("Done() closed without an exit")
	}
	select {
	case persistErr, ok := <-attachment.ExitPersistenceDone():
		if !ok || !errors.Is(persistErr, context.DeadlineExceeded) {
			t.Fatalf("ExitPersistenceDone() = (%v, %t), want DeadlineExceeded", persistErr, ok)
		}
	case <-time.After(time.Second):
		t.Fatal("blocked exit persistence was not bounded")
	}
}

func validSpec(id terminal.SessionID, backend string) terminal.Spec {
	return terminal.Spec{
		ID:        id,
		Owner:     "owner",
		Backend:   backend,
		Command:   "/bin/sh",
		Directory: "/tmp",
		Size:      terminal.Size{Rows: 24, Columns: 80},
	}
}

func startedManager(t *testing.T, id terminal.SessionID) (*session.Manager, *terminalstore.Memory, *fakeBackend) {
	t.Helper()
	backend := newFakeBackend("fake")
	sessions := terminalstore.NewMemory()
	manager, err := session.NewManager(session.Options{
		Store:          sessions,
		LifecycleStore: lifecyclememory.NewStore(),
		Backends:       []terminal.Backend{backend},
		Clock:          fixedClock(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Start(context.Background(), validSpec(id, "fake")); err != nil {
		t.Fatal(err)
	}
	return manager, sessions, backend
}

func waitForState(
	t *testing.T,
	sessions terminalstore.Store,
	id terminal.SessionID,
	want terminal.State,
) terminal.Session {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for {
		current, err := sessions.Get(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if current.State == want {
			return current
		}
		if time.Now().After(deadline) {
			t.Fatalf("session %q state = %q, want %q", id, current.State, want)
		}
		time.Sleep(time.Millisecond)
	}
}

type committedErrorStore struct {
	terminalstore.Store
	once sync.Once
}

type committedAttachErrorStore struct {
	terminalstore.Store
	once sync.Once
}

func (store *committedAttachErrorStore) CompareAndSwap(
	ctx context.Context,
	current terminal.Session,
	expectedVersion uint64,
) (terminal.Session, error) {
	stored, err := store.Store.CompareAndSwap(ctx, current, expectedVersion)
	if err != nil || current.State != terminal.StateRunning || current.AttachEpoch == 0 {
		return stored, err
	}
	failed := false
	store.once.Do(func() { failed = true })
	if failed {
		return terminal.Session{}, errInjected
	}
	return stored, nil
}

type getErrorStore struct {
	terminalstore.Store
	err error
}

func (store *getErrorStore) Get(context.Context, terminal.SessionID) (terminal.Session, error) {
	return terminal.Session{}, store.err
}

type blockingExitStore struct {
	terminalstore.Store
	entered   chan struct{}
	release   chan struct{}
	completed chan struct{}
	once      sync.Once
}

func (store *blockingExitStore) CompareAndSwap(
	ctx context.Context,
	current terminal.Session,
	expectedVersion uint64,
) (terminal.Session, error) {
	if current.State != terminal.StateExited {
		return store.Store.CompareAndSwap(ctx, current, expectedVersion)
	}
	store.once.Do(func() { close(store.entered) })
	select {
	case <-store.release:
	case <-ctx.Done():
		return terminal.Session{}, ctx.Err()
	}
	stored, err := store.Store.CompareAndSwap(ctx, current, expectedVersion)
	select {
	case <-store.completed:
	default:
		close(store.completed)
	}
	return stored, err
}

func (store *committedErrorStore) CompareAndSwap(
	ctx context.Context,
	current terminal.Session,
	expectedVersion uint64,
) (terminal.Session, error) {
	stored, err := store.Store.CompareAndSwap(ctx, current, expectedVersion)
	if err != nil || current.State != terminal.StateRunning {
		return stored, err
	}
	failed := false
	store.once.Do(func() { failed = true })
	if failed {
		return terminal.Session{}, errInjected
	}
	return stored, nil
}
