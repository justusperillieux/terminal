package session

import (
	"context"
	"errors"
	"sort"

	lifecycle "github.com/justusschock/go-lifecycle"
	terminal "github.com/justusschock/go-terminal"
)

// Recover reconciles every nonterminal durable session in stable ID order.
func (manager *Manager) Recover(ctx context.Context) error {
	if manager == nil {
		return invalidOption("manager")
	}
	if err := context.Cause(ctx); err != nil {
		return err
	}
	sessions, err := manager.store.List(ctx, "")
	if err != nil {
		return err
	}
	sort.Slice(sessions, func(left, right int) bool {
		return sessions[left].ID < sessions[right].ID
	})
	for _, current := range sessions {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		switch current.State {
		case terminal.StateStarting:
			err = manager.recoverStarting(ctx, current)
		case terminal.StateRunning, terminal.StateDetached:
			err = manager.recoverLive(ctx, current)
		case terminal.StateStopping:
			if _, exists := manager.backends[current.Backend]; !exists {
				err = manager.markRecoveryFailed(ctx, current.ID)
			} else {
				err = manager.Kill(ctx, current.ID)
			}
		case terminal.StateExited, terminal.StateFailed:
			continue
		default:
			err = terminal.ErrInvalidSpec
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (manager *Manager) recoverStarting(ctx context.Context, current terminal.Session) error {
	backend, exists := manager.backends[current.Backend]
	if !exists {
		return manager.markRecoveryFailed(ctx, current.ID)
	}
	if _, err := manager.Start(ctx, current.Spec); err == nil {
		return nil
	} else if cause := context.Cause(ctx); cause != nil {
		return cause
	} else if !errors.Is(err, lifecycle.ErrRunTerminal) {
		return err
	}

	latest, err := manager.store.Get(ctx, current.ID)
	if err != nil {
		return err
	}
	if latest.State != terminal.StateStarting {
		return nil
	}
	live, err := backend.Inspect(ctx, current.ID)
	if errors.Is(err, terminal.ErrNotFound) {
		return manager.markRecoveryFailed(ctx, current.ID)
	}
	if err != nil {
		return err
	}
	if err := validateLiveSession(live, current.Spec); err != nil {
		return err
	}
	return manager.persistRunning(ctx, current.Spec, live)
}

func (manager *Manager) recoverLive(ctx context.Context, current terminal.Session) error {
	backend, exists := manager.backends[current.Backend]
	if !exists {
		return manager.markRecoveryFailed(ctx, current.ID)
	}
	live, err := backend.Inspect(ctx, current.ID)
	if errors.Is(err, terminal.ErrNotFound) {
		return manager.markRecoveryFailed(ctx, current.ID)
	}
	if err != nil {
		return err
	}
	if err := validateLiveSession(live, current.Spec); err != nil {
		return err
	}
	return manager.reconcileLive(ctx, current.ID, live)
}

func (manager *Manager) reconcileLive(
	ctx context.Context,
	id terminal.SessionID,
	live terminal.Session,
) error {
	for range maximumCASAttempts {
		current, err := manager.store.Get(ctx, id)
		if err != nil {
			return err
		}
		if current.State != terminal.StateRunning && current.State != terminal.StateDetached {
			return nil
		}
		if current.Locator == live.Locator && current.PID == live.PID {
			return nil
		}
		updated := current.Clone()
		updated.Locator = live.Locator
		updated.PID = live.PID
		updated.UpdatedAt = manager.clock().UTC()
		if _, err := manager.store.CompareAndSwap(ctx, updated, current.Version); err == nil {
			return nil
		} else if !errors.Is(err, terminal.ErrConflict) {
			return err
		}
	}
	return terminal.ErrConflict
}

func (manager *Manager) markRecoveryFailed(ctx context.Context, id terminal.SessionID) error {
	for range maximumCASAttempts {
		current, err := manager.store.Get(ctx, id)
		if err != nil {
			return err
		}
		if current.State == terminal.StateExited || current.State == terminal.StateFailed {
			return nil
		}
		now := manager.clock().UTC()
		failed := current.Clone()
		failed.State = terminal.StateFailed
		failed.Locator = ""
		failed.PID = 0
		failed.UpdatedAt = now
		failed.Exit = &terminal.Exit{Code: -1, At: now, Err: "terminal process unavailable"}
		if _, err := manager.store.CompareAndSwap(ctx, failed, current.Version); err == nil {
			return nil
		} else if !errors.Is(err, terminal.ErrConflict) {
			return err
		}
	}
	return terminal.ErrConflict
}
