package session

import (
	"context"
	"errors"
	"sort"

	lifecycle "github.com/justusperillieux/lifecycle"

	terminal "github.com/justusperillieux/terminal"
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
		if current.State == terminal.StateExited || current.State == terminal.StateFailed {
			continue
		}
		current, err = manager.clearResizeLease(ctx, current.ID)
		if err != nil {
			return err
		}
		switch current.State {
		case terminal.StateStarting:
			err = manager.recoverStarting(ctx, current)
		case terminal.StateRunning, terminal.StateDetached:
			err = manager.recoverLive(ctx, current)
		case terminal.StateStopping:
			if _, exists := manager.backends[current.Backend]; !exists {
				err = manager.markRecoveryFailed(ctx, current.ID, terminal.StateStopping)
			} else {
				err = manager.Kill(ctx, current.ID)
			}
		default:
			err = terminal.ErrInvalidSpec
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (manager *Manager) clearResizeLease(
	ctx context.Context,
	id terminal.SessionID,
) (result terminal.Session, resultErr error) {
	ownership, err := manager.lifecycleStore.Acquire(ctx, resizeRunID(id))
	if err != nil {
		return terminal.Session{}, err
	}
	defer func() {
		resultErr = errors.Join(resultErr, ownership.Release(context.WithoutCancel(ctx)))
	}()
	for range maximumCASAttempts {
		current, err := manager.store.Get(ctx, id)
		if err != nil {
			return terminal.Session{}, err
		}
		if current.ResizeLease == 0 {
			return current, nil
		}
		updated := current.Clone()
		updated.ResizeLease = 0
		updated.UpdatedAt = manager.clock().UTC()
		stored, err := manager.store.CompareAndSwap(ctx, updated, current.Version)
		if err == nil {
			return stored, nil
		}
		if !errors.Is(err, terminal.ErrConflict) {
			return terminal.Session{}, err
		}
	}
	return terminal.Session{}, terminal.ErrConflict
}

func (manager *Manager) recoverStarting(ctx context.Context, current terminal.Session) error {
	backend, exists := manager.backends[current.Backend]
	if !exists {
		return manager.markRecoveryFailed(ctx, current.ID, terminal.StateStarting)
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
		return manager.markRecoveryFailed(ctx, current.ID, terminal.StateStarting)
	}
	if err != nil {
		return err
	}
	if err := validateBackendSession(live, current.Spec); err != nil {
		return err
	}
	if live.State != terminal.StateRunning && live.State != terminal.StateDetached {
		return manager.markRecoveryFailed(ctx, current.ID, terminal.StateStarting)
	}
	return manager.persistRunning(ctx, current.Spec, live)
}

func (manager *Manager) recoverLive(ctx context.Context, current terminal.Session) error {
	backend, exists := manager.backends[current.Backend]
	if !exists {
		return manager.markRecoveryFailed(ctx, current.ID, current.State)
	}
	live, err := backend.Inspect(ctx, current.ID)
	if errors.Is(err, terminal.ErrNotFound) {
		return manager.markRecoveryFailed(ctx, current.ID, current.State)
	}
	if err != nil {
		return err
	}
	if err := validateBackendIncarnation(live, current); err != nil {
		return err
	}
	switch live.State {
	case terminal.StateRunning, terminal.StateDetached:
		return nil
	case terminal.StateExited, terminal.StateFailed:
		return manager.persistBackendTerminal(ctx, current.ID, live)
	default:
		return terminal.ErrConflict
	}
}

func (manager *Manager) markRecoveryFailed(
	ctx context.Context,
	id terminal.SessionID,
	expected terminal.State,
) error {
	for range maximumCASAttempts {
		current, err := manager.store.Get(ctx, id)
		if err != nil {
			return err
		}
		if current.State == terminal.StateExited || current.State == terminal.StateFailed {
			return nil
		}
		if current.State != expected {
			return nil
		}
		now := manager.clock().UTC()
		failed := current.Clone()
		failed.State = terminal.StateFailed
		failed.Locator = ""
		failed.PID = 0
		failed.ResizeLease = 0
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
