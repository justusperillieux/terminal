package session

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"time"

	lifecycle "github.com/justusschock/go-lifecycle"
	terminal "github.com/justusschock/go-terminal"
	terminalstore "github.com/justusschock/go-terminal/store"
)

const maximumCASAttempts = 8

// Options supplies the durable stores and concrete terminal backends used by
// a Manager.
type Options struct {
	Store          terminalstore.Store
	LifecycleStore lifecycle.Store
	Backends       []terminal.Backend
	Clock          func() time.Time
}

// Manager coordinates terminal backend effects with durable session state.
type Manager struct {
	store          terminalstore.Store
	lifecycleStore lifecycle.Store
	backends       map[string]terminal.Backend
	clock          func() time.Time
}

// NewManager validates dependencies and constructs a terminal session manager.
func NewManager(options Options) (*Manager, error) {
	if interfaceIsNil(options.Store) {
		return nil, invalidOption("terminal store")
	}
	if interfaceIsNil(options.LifecycleStore) {
		return nil, invalidOption("lifecycle store")
	}
	if len(options.Backends) == 0 {
		return nil, invalidOption("backends")
	}

	backends := make(map[string]terminal.Backend, len(options.Backends))
	for _, backend := range options.Backends {
		if interfaceIsNil(backend) || backend.Name() == "" {
			return nil, invalidOption("backend")
		}
		if _, exists := backends[backend.Name()]; exists {
			return nil, invalidOption("duplicate backend")
		}
		backends[backend.Name()] = backend
	}
	clock := options.Clock
	if clock == nil {
		clock = time.Now
	}
	return &Manager{
		store:          options.Store,
		lifecycleStore: options.LifecycleStore,
		backends:       backends,
		clock:          clock,
	}, nil
}

// Start durably records and executes one finite process-start transaction.
func (manager *Manager) Start(ctx context.Context, spec terminal.Spec) (terminal.Session, error) {
	if manager == nil {
		return terminal.Session{}, invalidOption("manager")
	}
	if err := context.Cause(ctx); err != nil {
		return terminal.Session{}, err
	}
	if err := spec.Validate(); err != nil {
		return terminal.Session{}, err
	}
	backend, exists := manager.backends[spec.Backend]
	if !exists {
		return terminal.Session{}, terminal.ErrUnsupported
	}

	ownedSpec := spec.Clone()
	var live terminal.Session
	plan, err := NewPlan(Hooks{
		PersistStarting: func(actionCtx context.Context) error {
			return manager.persistStarting(actionCtx, ownedSpec)
		},
		BackendStart: func(actionCtx context.Context) error {
			started, startErr := ensureBackendStarted(actionCtx, backend, ownedSpec)
			if startErr == nil {
				live = started
			}
			return startErr
		},
		PersistRunning: func(actionCtx context.Context) error {
			if live.ID == "" {
				inspected, inspectErr := backend.Inspect(actionCtx, ownedSpec.ID)
				if inspectErr != nil {
					return inspectErr
				}
				if inspectErr = validateLiveSession(inspected, ownedSpec); inspectErr != nil {
					return inspectErr
				}
				live = inspected
			}
			return manager.persistRunning(actionCtx, ownedSpec, live)
		},
		RollbackBackendStart: func(actionCtx context.Context) error {
			killErr := backend.Kill(actionCtx, ownedSpec.ID)
			if errors.Is(killErr, terminal.ErrNotFound) {
				killErr = nil
			}
			if killErr != nil {
				return killErr
			}
			return manager.markStartFailed(actionCtx, ownedSpec.ID)
		},
	})
	if err != nil {
		return terminal.Session{}, err
	}
	engine, err := lifecycle.NewEngine(plan, manager.lifecycleStore, lifecycle.Options{
		MaxParallel: 1,
		Clock:       manager.clock,
	})
	if err != nil {
		return terminal.Session{}, err
	}

	snapshot, runErr := engine.Run(ctx, startRunID(ownedSpec.ID))
	if runErr != nil {
		if snapshot.Status == lifecycle.RunRolledBack {
			failureErr := manager.markStartFailed(context.WithoutCancel(ctx), ownedSpec.ID)
			return terminal.Session{}, errors.Join(runErr, failureErr)
		}
		return terminal.Session{}, runErr
	}
	return manager.store.Get(ctx, ownedSpec.ID)
}

func (manager *Manager) persistStarting(ctx context.Context, spec terminal.Spec) error {
	current, err := manager.store.Get(ctx, spec.ID)
	if err == nil {
		if current.State == terminal.StateStarting && reflect.DeepEqual(current.Spec, spec) {
			return nil
		}
		return terminal.ErrConflict
	}
	if !errors.Is(err, terminal.ErrNotFound) {
		return err
	}

	now := manager.clock().UTC()
	_, err = manager.store.CompareAndSwap(ctx, terminal.Session{
		ID:        spec.ID,
		Owner:     spec.Owner,
		Backend:   spec.Backend,
		Spec:      spec.Clone(),
		State:     terminal.StateStarting,
		CreatedAt: now,
		UpdatedAt: now,
	}, 0)
	return err
}

func ensureBackendStarted(ctx context.Context, backend terminal.Backend, spec terminal.Spec) (terminal.Session, error) {
	current, err := backend.Inspect(ctx, spec.ID)
	if err == nil {
		if err := validateLiveSession(current, spec); err != nil {
			return terminal.Session{}, err
		}
		return current, nil
	}
	if !errors.Is(err, terminal.ErrNotFound) {
		return terminal.Session{}, err
	}

	started, err := backend.Start(ctx, spec.Clone())
	if errors.Is(err, terminal.ErrConflict) {
		started, err = backend.Inspect(ctx, spec.ID)
	}
	if err != nil {
		return terminal.Session{}, err
	}
	if err := validateLiveSession(started, spec); err != nil {
		return terminal.Session{}, err
	}
	return started, nil
}

func validateLiveSession(current terminal.Session, spec terminal.Spec) error {
	if err := current.Validate(); err != nil {
		return err
	}
	if current.ID != spec.ID || current.Backend != spec.Backend ||
		current.Spec.ID != spec.ID || current.Spec.Backend != spec.Backend ||
		current.Spec.Command != spec.Command || current.Spec.Directory != spec.Directory {
		return terminal.ErrConflict
	}
	if current.State != terminal.StateRunning && current.State != terminal.StateDetached {
		return terminal.ErrExited
	}
	return nil
}

func (manager *Manager) persistRunning(
	ctx context.Context,
	spec terminal.Spec,
	live terminal.Session,
) error {
	for range maximumCASAttempts {
		current, err := manager.store.Get(ctx, spec.ID)
		if err != nil {
			return err
		}
		if current.State == terminal.StateRunning {
			if current.Locator == live.Locator && current.PID == live.PID {
				return nil
			}
			return terminal.ErrConflict
		}
		if current.State != terminal.StateStarting || !reflect.DeepEqual(current.Spec, spec) {
			return terminal.ErrConflict
		}
		updated := current.Clone()
		updated.State = terminal.StateRunning
		updated.Locator = live.Locator
		updated.PID = live.PID
		updated.UpdatedAt = manager.clock().UTC()
		updated.Exit = nil
		if _, err := manager.store.CompareAndSwap(ctx, updated, current.Version); err == nil {
			return nil
		} else if !errors.Is(err, terminal.ErrConflict) {
			return err
		}
	}
	return terminal.ErrConflict
}

func (manager *Manager) markStartFailed(ctx context.Context, id terminal.SessionID) error {
	for range maximumCASAttempts {
		current, err := manager.store.Get(ctx, id)
		if errors.Is(err, terminal.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if current.State == terminal.StateFailed {
			return nil
		}
		if current.State != terminal.StateStarting && current.State != terminal.StateRunning {
			return nil
		}
		now := manager.clock().UTC()
		failed := current.Clone()
		failed.State = terminal.StateFailed
		failed.Locator = ""
		failed.PID = 0
		failed.UpdatedAt = now
		failed.Exit = &terminal.Exit{Code: -1, At: now, Err: "terminal start failed"}
		if _, err := manager.store.CompareAndSwap(ctx, failed, current.Version); err == nil {
			return nil
		} else if !errors.Is(err, terminal.ErrConflict) {
			return err
		}
	}
	return terminal.ErrConflict
}

func startRunID(id terminal.SessionID) string {
	return "terminal/" + string(id) + "/start"
}

func invalidOption(name string) error {
	return fmt.Errorf("%w: invalid %s", terminal.ErrInvalidSpec, name)
}

func interfaceIsNil(value any) bool {
	if value == nil {
		return true
	}
	reflected := reflect.ValueOf(value)
	switch reflected.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return reflected.IsNil()
	default:
		return false
	}
}
