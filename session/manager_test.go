package session_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	lifecyclememory "github.com/justusschock/go-lifecycle/memory"
	terminal "github.com/justusschock/go-terminal"
	"github.com/justusschock/go-terminal/session"
	terminalstore "github.com/justusschock/go-terminal/store"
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

type committedErrorStore struct {
	terminalstore.Store
	once sync.Once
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
