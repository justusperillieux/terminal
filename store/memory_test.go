package store

import (
	"context"
	"errors"
	"math"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/justusperillieux/terminal"
)

func TestMemoryCompareAndSwapCreatesAndUpdates(t *testing.T) {
	memory := NewMemory()
	input := validSession("term-1", terminal.StateStarting)

	created, err := memory.CompareAndSwap(context.Background(), input, 0)
	if err != nil {
		t.Fatalf("create error = %v", err)
	}
	if created.Version != 1 {
		t.Fatalf("create version = %d, want 1", created.Version)
	}
	if input.Version != 0 {
		t.Fatalf("create mutated input version to %d", input.Version)
	}

	created.State = terminal.StateRunning
	updated, err := memory.CompareAndSwap(context.Background(), created, 1)
	if err != nil {
		t.Fatalf("update error = %v", err)
	}
	if updated.Version != 2 || updated.State != terminal.StateRunning {
		t.Fatalf("update = %#v, want version 2 and running", updated)
	}
}

func TestMemoryCompareAndSwapRejectsConflicts(t *testing.T) {
	t.Run("create existing", func(t *testing.T) {
		memory := NewMemory()
		input := validSession("term-1", terminal.StateStarting)
		if _, err := memory.CompareAndSwap(context.Background(), input, 0); err != nil {
			t.Fatal(err)
		}
		assertErrorIs(t, compareAndSwapError(memory, input, 0), terminal.ErrConflict)
	})

	t.Run("create with nonzero input version", func(t *testing.T) {
		memory := NewMemory()
		input := validSession("term-1", terminal.StateStarting)
		input.Version = 1
		assertErrorIs(t, compareAndSwapError(memory, input, 0), terminal.ErrConflict)
	})

	t.Run("update missing", func(t *testing.T) {
		memory := NewMemory()
		input := validSession("term-1", terminal.StateRunning)
		input.Version = 1
		assertErrorIs(t, compareAndSwapError(memory, input, 1), terminal.ErrConflict)
	})

	t.Run("stale expected version", func(t *testing.T) {
		memory := NewMemory()
		created := mustCreate(t, memory, validSession("term-1", terminal.StateStarting))
		created.Version = 2
		assertErrorIs(t, compareAndSwapError(memory, created, 2), terminal.ErrConflict)
	})

	t.Run("input version differs from expected", func(t *testing.T) {
		memory := NewMemory()
		created := mustCreate(t, memory, validSession("term-1", terminal.StateStarting))
		created.Version = 0
		assertErrorIs(t, compareAndSwapError(memory, created, 1), terminal.ErrConflict)
	})
}

func TestMemoryCompareAndSwapRejectsVersionOverflow(t *testing.T) {
	memory := NewMemory()
	stored := validSession("term-1", terminal.StateRunning)
	stored.Version = math.MaxUint64
	memory.sessions[stored.ID] = stored.Clone()

	assertErrorIs(t, compareAndSwapError(memory, stored, math.MaxUint64), terminal.ErrConflict)
	got, err := memory.Get(context.Background(), stored.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Version != math.MaxUint64 {
		t.Fatalf("stored version = %d, want MaxUint64", got.Version)
	}
}

func TestMemoryCompareAndSwapValidatesCompleteSession(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*terminal.Session)
		want   error
	}{
		{name: "identity mismatch", mutate: func(session *terminal.Session) { session.Spec.ID = "other" }, want: terminal.ErrInvalidSpec},
		{name: "owner mismatch", mutate: func(session *terminal.Session) { session.Spec.Owner = "other" }, want: terminal.ErrInvalidSpec},
		{name: "backend mismatch", mutate: func(session *terminal.Session) { session.Spec.Backend = "other" }, want: terminal.ErrInvalidSpec},
		{name: "invalid state", mutate: func(session *terminal.Session) { session.State = "future" }, want: terminal.ErrInvalidSpec},
		{name: "invalid exit text", mutate: func(session *terminal.Session) { session.Exit = &terminal.Exit{Err: "bad\x00error"} }, want: terminal.ErrInvalidSpec},
		{name: "invalid size", mutate: func(session *terminal.Session) { session.Spec.Size.Rows = 0 }, want: terminal.ErrInvalidSize},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			memory := NewMemory()
			input := validSession("term-1", terminal.StateStarting)
			test.mutate(&input)
			assertErrorIs(t, compareAndSwapError(memory, input, 0), test.want)
			assertErrorIs(t, getError(memory, input.ID), terminal.ErrNotFound)
		})
	}
}

func TestMemoryInvalidUpdatePreservesStoredSession(t *testing.T) {
	memory := NewMemory()
	created := mustCreate(t, memory, validSession("term-1", terminal.StateStarting))
	invalid := created.Clone()
	invalid.Locator = "bad\x00locator"

	assertErrorIs(t, compareAndSwapError(memory, invalid, created.Version), terminal.ErrInvalidSpec)
	got, err := memory.Get(context.Background(), created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, created) {
		t.Fatalf("stored session changed after invalid update: got %#v, want %#v", got, created)
	}
}

func TestMemoryReturnsNotFoundForMissingSession(t *testing.T) {
	assertErrorIs(t, getError(NewMemory(), "missing"), terminal.ErrNotFound)
}

func TestMemoryClonesInputsAndOutputs(t *testing.T) {
	memory := NewMemory()
	input := validSession("term-1", terminal.StateExited)
	input.Exit = &terminal.Exit{Code: 7, At: input.UpdatedAt, Err: "failed"}
	want := input.Clone()
	want.Version = 1

	created := mustCreate(t, memory, input)
	input.Spec.Args[0] = "mutated input"
	input.Spec.Env["LANG"] = "mutated input"
	input.Exit.Err = "mutated input"
	created.Spec.Args[0] = "mutated result"
	created.Spec.Env["LANG"] = "mutated result"
	created.Exit.Err = "mutated result"

	got, err := memory.Get(context.Background(), want.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Get() = %#v, want %#v", got, want)
	}
	got.Spec.Args[0] = "mutated get"
	got.Spec.Env["LANG"] = "mutated get"
	got.Exit.Err = "mutated get"

	listed, err := memory.List(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	listed[0].Spec.Args[0] = "mutated list"
	listed[0].Spec.Env["LANG"] = "mutated list"
	listed[0].Exit.Err = "mutated list"

	again, err := memory.Get(context.Background(), want.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(again, want) {
		t.Fatalf("stored session aliases an output: got %#v, want %#v", again, want)
	}
}

func TestMemoryListFiltersAndSortsBySessionID(t *testing.T) {
	memory := NewMemory()
	mustCreate(t, memory, validSession("term-c", terminal.StateRunning))
	mustCreate(t, memory, validSession("term-a", terminal.StateRunning))
	mustCreate(t, memory, validSession("term-b", terminal.StateStarting))

	all, err := memory.List(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	assertSessionIDs(t, all, []terminal.SessionID{"term-a", "term-b", "term-c"})

	running, err := memory.List(context.Background(), terminal.StateRunning)
	if err != nil {
		t.Fatal(err)
	}
	assertSessionIDs(t, running, []terminal.SessionID{"term-a", "term-c"})

	_, err = memory.List(context.Background(), "future")
	assertErrorIs(t, err, terminal.ErrInvalidSpec)
}

func TestMemoryChecksCanceledContextBeforeLocking(t *testing.T) {
	memory := NewMemory()
	created := mustCreate(t, memory, validSession("term-1", terminal.StateStarting))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := memory.Get(ctx, created.ID)
	assertErrorIs(t, err, context.Canceled)
	_, err = memory.List(ctx, "")
	assertErrorIs(t, err, context.Canceled)
	created.State = terminal.StateRunning
	_, err = memory.CompareAndSwap(ctx, created, created.Version)
	assertErrorIs(t, err, context.Canceled)
}

func TestMemoryChecksCanceledContextInsideLocks(t *testing.T) {
	memory := NewMemory()
	created := mustCreate(t, memory, validSession("term-1", terminal.StateStarting))

	_, err := memory.Get(newCancelOnSecondErrContext(), created.ID)
	assertErrorIs(t, err, context.Canceled)
	_, err = memory.List(newCancelOnSecondErrContext(), "")
	assertErrorIs(t, err, context.Canceled)
	created.State = terminal.StateRunning
	_, err = memory.CompareAndSwap(newCancelOnSecondErrContext(), created, created.Version)
	assertErrorIs(t, err, context.Canceled)

	got, err := memory.Get(context.Background(), created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Version != 1 || got.State != terminal.StateStarting {
		t.Fatalf("canceled update changed stored session: %#v", got)
	}
}

func TestMemoryConcurrentCreateHasOneWinner(t *testing.T) {
	memory := NewMemory()
	results := runConcurrentCAS(memory, validSession("term-1", terminal.StateStarting), 0, 32)
	assertCASResults(t, results, 1)

	got, err := memory.Get(context.Background(), "term-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Version != 1 {
		t.Fatalf("stored version = %d, want 1", got.Version)
	}
}

func TestMemoryConcurrentUpdateHasOneWinner(t *testing.T) {
	memory := NewMemory()
	created := mustCreate(t, memory, validSession("term-1", terminal.StateStarting))
	created.State = terminal.StateRunning
	results := runConcurrentCAS(memory, created, created.Version, 32)
	assertCASResults(t, results, 2)

	got, err := memory.Get(context.Background(), created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Version != 2 || got.State != terminal.StateRunning {
		t.Fatalf("stored session = %#v, want version 2 and running", got)
	}
}

func validSession(id terminal.SessionID, state terminal.State) terminal.Session {
	now := time.Date(2026, 7, 17, 12, 0, 0, 0, time.UTC)
	spec := terminal.Spec{
		ID:        id,
		Owner:     "owner-1",
		Command:   "/bin/sh",
		Directory: "/tmp",
		Args:      []string{"-c", "printf ok"},
		Env:       map[string]string{"LANG": "C"},
		Size:      terminal.Size{Rows: 24, Columns: 80},
		Backend:   "pty",
	}
	return terminal.Session{
		ID:        spec.ID,
		Owner:     spec.Owner,
		Backend:   spec.Backend,
		Locator:   "local:" + string(id),
		Spec:      spec,
		State:     state,
		CreatedAt: now,
		UpdatedAt: now,
	}
}

func mustCreate(t *testing.T, memory *Memory, session terminal.Session) terminal.Session {
	t.Helper()
	created, err := memory.CompareAndSwap(context.Background(), session, 0)
	if err != nil {
		t.Fatalf("create error = %v", err)
	}
	return created
}

func compareAndSwapError(memory *Memory, session terminal.Session, expectedVersion uint64) error {
	_, err := memory.CompareAndSwap(context.Background(), session, expectedVersion)
	return err
}

func getError(memory *Memory, id terminal.SessionID) error {
	_, err := memory.Get(context.Background(), id)
	return err
}

func assertErrorIs(t *testing.T, got, want error) {
	t.Helper()
	if !errors.Is(got, want) {
		t.Fatalf("error = %v, want %v", got, want)
	}
}

func assertSessionIDs(t *testing.T, sessions []terminal.Session, want []terminal.SessionID) {
	t.Helper()
	got := make([]terminal.SessionID, len(sessions))
	for index := range sessions {
		got[index] = sessions[index].ID
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("session IDs = %v, want %v", got, want)
	}
}

type casResult struct {
	session terminal.Session
	err     error
}

func runConcurrentCAS(memory *Memory, session terminal.Session, expectedVersion uint64, workers int) []casResult {
	start := make(chan struct{})
	results := make(chan casResult, workers)
	var ready sync.WaitGroup
	var done sync.WaitGroup
	ready.Add(workers)
	done.Add(workers)
	for range workers {
		go func() {
			defer done.Done()
			ready.Done()
			<-start
			stored, err := memory.CompareAndSwap(context.Background(), session, expectedVersion)
			results <- casResult{session: stored, err: err}
		}()
	}
	ready.Wait()
	close(start)

	collected := make([]casResult, 0, workers)
	for range workers {
		collected = append(collected, <-results)
	}
	done.Wait()
	return collected
}

func assertCASResults(t *testing.T, results []casResult, wantVersion uint64) {
	t.Helper()
	successes := 0
	conflicts := 0
	for _, result := range results {
		switch {
		case result.err == nil:
			successes++
			if result.session.Version != wantVersion {
				t.Fatalf("winning version = %d, want %d", result.session.Version, wantVersion)
			}
		case errors.Is(result.err, terminal.ErrConflict):
			conflicts++
		default:
			t.Fatalf("unexpected CAS error: %v", result.err)
		}
	}
	if successes != 1 || conflicts != len(results)-1 {
		t.Fatalf("successes = %d, conflicts = %d; want 1 and %d", successes, conflicts, len(results)-1)
	}
}

type cancelOnSecondErrContext struct {
	calls atomic.Int32
	done  chan struct{}
	once  sync.Once
}

func newCancelOnSecondErrContext() *cancelOnSecondErrContext {
	return &cancelOnSecondErrContext{done: make(chan struct{})}
}

func (ctx *cancelOnSecondErrContext) Deadline() (time.Time, bool) {
	return time.Time{}, false
}

func (ctx *cancelOnSecondErrContext) Done() <-chan struct{} {
	return ctx.done
}

func (ctx *cancelOnSecondErrContext) Err() error {
	if ctx.calls.Add(1) < 2 {
		return nil
	}
	ctx.once.Do(func() { close(ctx.done) })
	return context.Canceled
}

func (*cancelOnSecondErrContext) Value(any) any {
	return nil
}
