package session_test

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"

	lifecycle "github.com/justusperillieux/lifecycle"
	lifecyclememory "github.com/justusperillieux/lifecycle/memory"

	"github.com/justusperillieux/terminal/session"
)

func TestNewPlanBuildsExactStartTransaction(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var calls []string
	record := func(name string) lifecycle.Action {
		return func(context.Context) error {
			mu.Lock()
			calls = append(calls, name)
			mu.Unlock()
			return nil
		}
	}
	plan, err := session.NewPlan(session.Hooks{
		PersistStarting:      record("persist-starting"),
		BackendStart:         record("backend-start"),
		PersistRunning:       record("persist-running"),
		RollbackBackendStart: record("rollback-backend-start"),
	})
	if err != nil {
		t.Fatal(err)
	}

	levels := plan.Levels()
	if len(levels) != 3 {
		t.Fatalf("plan levels = %#v, want three serial levels", levels)
	}
	wantNames := []string{"persist-starting", "backend-start", "persist-running"}
	wantDependencies := [][]string{nil, {"persist-starting"}, {"backend-start"}}
	for index, level := range levels {
		if len(level) != 1 || level[0].Name != wantNames[index] || !reflect.DeepEqual(level[0].DependsOn, wantDependencies[index]) {
			t.Fatalf("level %d = %#v, want name %q dependencies %v", index, level, wantNames[index], wantDependencies[index])
		}
	}

	engine, err := lifecycle.NewEngine(plan, lifecyclememory.NewStore(), lifecycle.Options{MaxParallel: 1})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := engine.Run(context.Background(), "terminal/term-1/start")
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Status != lifecycle.RunSucceeded {
		t.Fatalf("run status = %q, want %q", snapshot.Status, lifecycle.RunSucceeded)
	}
	if !reflect.DeepEqual(calls, wantNames) {
		t.Fatalf("hook calls = %v, want %v", calls, wantNames)
	}
}

func TestStartPlanRollsBackBackendOnlyAfterSuccessfulStart(t *testing.T) {
	t.Parallel()

	injected := errors.New("injected")
	tests := []struct {
		name           string
		backendStart   lifecycle.Action
		persistRunning lifecycle.Action
		wantRollbacks  int
	}{
		{
			name:           "backend start failed",
			backendStart:   func(context.Context) error { return injected },
			persistRunning: func(context.Context) error { return nil },
			wantRollbacks:  0,
		},
		{
			name:           "later persistence failed",
			backendStart:   func(context.Context) error { return nil },
			persistRunning: func(context.Context) error { return injected },
			wantRollbacks:  1,
		},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			rollbacks := 0
			plan, err := session.NewPlan(session.Hooks{
				PersistStarting: func(context.Context) error { return nil },
				BackendStart:    test.backendStart,
				PersistRunning:  test.persistRunning,
				RollbackBackendStart: func(context.Context) error {
					mu.Lock()
					rollbacks++
					mu.Unlock()
					return nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			engine, err := lifecycle.NewEngine(plan, lifecyclememory.NewStore(), lifecycle.Options{MaxParallel: 1})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := engine.Run(context.Background(), "terminal/term-1/start"); !errors.Is(err, injected) {
				t.Fatalf("Run() error = %v, want injected error", err)
			}
			mu.Lock()
			gotRollbacks := rollbacks
			mu.Unlock()
			if gotRollbacks != test.wantRollbacks {
				t.Fatalf("backend rollback calls = %d, want %d", gotRollbacks, test.wantRollbacks)
			}
		})
	}
}

func TestNewPlanRejectsMissingHooks(t *testing.T) {
	t.Parallel()

	noop := func(context.Context) error { return nil }
	valid := session.Hooks{
		PersistStarting:      noop,
		BackendStart:         noop,
		PersistRunning:       noop,
		RollbackBackendStart: noop,
	}
	tests := map[string]func(*session.Hooks){
		"persist starting":       func(hooks *session.Hooks) { hooks.PersistStarting = nil },
		"backend start":          func(hooks *session.Hooks) { hooks.BackendStart = nil },
		"persist running":        func(hooks *session.Hooks) { hooks.PersistRunning = nil },
		"rollback backend start": func(hooks *session.Hooks) { hooks.RollbackBackendStart = nil },
	}
	for name, mutate := range tests {
		name, mutate := name, mutate
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			hooks := valid
			mutate(&hooks)
			if _, err := session.NewPlan(hooks); !errors.Is(err, lifecycle.ErrInvalidPhase) {
				t.Fatalf("NewPlan() error = %v, want ErrInvalidPhase", err)
			}
		})
	}
}
