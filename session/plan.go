// Package session coordinates durable terminal session state transitions.
package session

import (
	"context"
	"fmt"

	lifecycle "github.com/justusperillieux/lifecycle"
)

// Hooks contains the effects performed by the finite terminal start
// transaction. Each hook must be safe to retry after process interruption.
type Hooks struct {
	PersistStarting      lifecycle.Action
	BackendStart         lifecycle.Action
	PersistRunning       lifecycle.Action
	RollbackBackendStart lifecycle.Action
}

// NewPlan builds the serial lifecycle transaction used to start a terminal.
// Only a successfully completed backend start is rolled back if a later phase
// fails.
func NewPlan(hooks Hooks) (*lifecycle.Plan, error) {
	if hooks.PersistStarting == nil {
		return nil, missingHook("persist-starting")
	}
	if hooks.BackendStart == nil {
		return nil, missingHook("backend-start")
	}
	if hooks.PersistRunning == nil {
		return nil, missingHook("persist-running")
	}
	if hooks.RollbackBackendStart == nil {
		return nil, missingHook("rollback-backend-start")
	}

	return lifecycle.NewPlan([]lifecycle.Phase{
		{
			Name:     "persist-starting",
			Enter:    hooks.PersistStarting,
			Exit:     noop,
			Rollback: noop,
		},
		{
			Name:      "backend-start",
			DependsOn: []string{"persist-starting"},
			Enter:     hooks.BackendStart,
			Exit:      noop,
			Rollback:  hooks.RollbackBackendStart,
		},
		{
			Name:      "persist-running",
			DependsOn: []string{"backend-start"},
			Enter:     hooks.PersistRunning,
			Exit:      noop,
			Rollback:  noop,
		},
	})
}

func missingHook(name string) error {
	return fmt.Errorf("%w: missing %s hook", lifecycle.ErrInvalidPhase, name)
}

func noop(context.Context) error {
	return nil
}
