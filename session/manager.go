package session

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"sync"
	"time"

	lifecycle "github.com/justusperillieux/lifecycle"

	terminal "github.com/justusperillieux/terminal"
	terminalstore "github.com/justusperillieux/terminal/store"
)

const (
	maximumCASAttempts            = 8
	defaultExitPersistenceTimeout = time.Second
)

// Options supplies the durable stores and concrete terminal backends used by
// a Manager.
type Options struct {
	Store                  terminalstore.Store
	LifecycleStore         lifecycle.Store
	Backends               []terminal.Backend
	Clock                  func() time.Time
	ExitPersistenceTimeout time.Duration
}

// Manager coordinates terminal backend effects with durable session state.
type Manager struct {
	store                  terminalstore.Store
	lifecycleStore         lifecycle.Store
	backends               map[string]terminal.Backend
	clock                  func() time.Time
	exitPersistenceTimeout time.Duration

	attachmentMu sync.RWMutex
	attachments  map[terminal.SessionID]map[uint64]*Attachment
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
	exitPersistenceTimeout := options.ExitPersistenceTimeout
	if exitPersistenceTimeout < 0 {
		return nil, invalidOption("exit persistence timeout")
	}
	if exitPersistenceTimeout == 0 {
		exitPersistenceTimeout = defaultExitPersistenceTimeout
	}
	return &Manager{
		store:                  options.Store,
		lifecycleStore:         options.LifecycleStore,
		backends:               backends,
		clock:                  clock,
		exitPersistenceTimeout: exitPersistenceTimeout,
		attachments:            make(map[terminal.SessionID]map[uint64]*Attachment),
	}, nil
}

// Start durably records and executes one finite process-start transaction.
// After startup the manager owns the session's lifetime.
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
			return sanitizeLifecycleError(
				"terminal start persistence failed",
				manager.persistStarting(actionCtx, ownedSpec),
			)
		},
		BackendStart: func(actionCtx context.Context) error {
			started, startErr := ensureBackendStarted(actionCtx, backend, ownedSpec)
			if startErr == nil {
				live = started
			}
			return sanitizeLifecycleError("terminal backend start failed", startErr)
		},
		PersistRunning: func(actionCtx context.Context) error {
			if live.ID == "" {
				inspected, inspectErr := backend.Inspect(actionCtx, ownedSpec.ID)
				if inspectErr != nil {
					return sanitizeLifecycleError("terminal running persistence failed", inspectErr)
				}
				if inspectErr = validateLiveSession(inspected, ownedSpec); inspectErr != nil {
					return sanitizeLifecycleError("terminal running persistence failed", inspectErr)
				}
				live = inspected
			}
			return sanitizeLifecycleError(
				"terminal running persistence failed",
				manager.persistRunning(actionCtx, ownedSpec, live),
			)
		},
		RollbackBackendStart: func(actionCtx context.Context) error {
			return sanitizeLifecycleError(
				"terminal backend rollback failed",
				manager.rollbackBackendStart(actionCtx, backend, ownedSpec),
			)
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

	if cause := context.Cause(ctx); cause != nil {
		return terminal.Session{}, cause
	}
	// The engine cancels the phase context when the phase completes. Relay
	// cancellation during startup without tying the process to phase cleanup.
	startCtx, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, func() { cancel(context.Cause(ctx)) })
	defer func() {
		stop()
		if cause := context.Cause(ctx); cause != nil {
			cancel(cause)
		}
	}()
	started, startErr := backend.Start(startCtx, spec.Clone())
	if startErr == nil {
		if err := validateLiveSession(started, spec); err != nil {
			return terminal.Session{}, err
		}
		return started, nil
	}

	inspected, inspectErr := backend.Inspect(ctx, spec.ID)
	if inspectErr == nil {
		if err := validateLiveSession(inspected, spec); err != nil {
			return terminal.Session{}, err
		}
		return inspected, nil
	}
	if errors.Is(inspectErr, terminal.ErrNotFound) {
		return terminal.Session{}, startErr
	}

	// A later phase re-inspects so ambiguous creation remains rollback-eligible.
	return terminal.Session{}, nil
}

func (manager *Manager) rollbackBackendStart(
	ctx context.Context,
	backend terminal.Backend,
	spec terminal.Spec,
) error {
	current, err := backend.Inspect(ctx, spec.ID)
	if errors.Is(err, terminal.ErrNotFound) {
		return manager.markStartFailed(ctx, spec.ID)
	}
	if err != nil {
		return errors.Join(err, manager.markStartFailed(ctx, spec.ID))
	}
	if err := validateBackendSession(current, spec); err != nil {
		return manager.markStartFailed(ctx, spec.ID)
	}
	if current.State == terminal.StateRunning || current.State == terminal.StateDetached {
		if err := backend.Kill(ctx, spec.ID); err != nil && !errors.Is(err, terminal.ErrNotFound) {
			return errors.Join(err, manager.markStartFailed(ctx, spec.ID))
		}
	}
	return manager.markStartFailed(ctx, spec.ID)
}

func validateLiveSession(current terminal.Session, spec terminal.Spec) error {
	if err := validateBackendSession(current, spec); err != nil {
		return err
	}
	if current.State != terminal.StateRunning && current.State != terminal.StateDetached {
		return terminal.ErrExited
	}
	return nil
}

func validateBackendSession(current terminal.Session, spec terminal.Spec) error {
	if err := current.Validate(); err != nil {
		return err
	}
	if current.ID != spec.ID || current.Owner != spec.Owner || current.Backend != spec.Backend ||
		!reflect.DeepEqual(current.Spec, spec) {
		return terminal.ErrConflict
	}
	return nil
}

func validateBackendIncarnation(current, expected terminal.Session) error {
	expectedSpec := expected.Spec.Clone()
	expectedSpec.Size = current.Spec.Size
	if err := validateBackendSession(current, expectedSpec); err != nil {
		return err
	}
	if current.Locator != expected.Locator || current.PID != expected.PID ||
		!current.CreatedAt.Equal(expected.CreatedAt) {
		return terminal.ErrConflict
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
		updated.CreatedAt = live.CreatedAt.UTC()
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

// Attach opens a backend attachment and records a new durable attachment
// generation. Closing the returned attachment records a detached state only
// while that generation is still current.
func (manager *Manager) Attach(
	ctx context.Context,
	id terminal.SessionID,
	readOnly bool,
) (*Attachment, error) {
	if manager == nil {
		return nil, invalidOption("manager")
	}
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	if err := id.Validate(); err != nil {
		return nil, err
	}
	current, err := manager.store.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if current.State != terminal.StateRunning && current.State != terminal.StateDetached {
		return nil, terminal.ErrExited
	}
	backend, exists := manager.backends[current.Backend]
	if !exists {
		return nil, terminal.ErrUnsupported
	}
	raw, err := backend.Attach(ctx, id, readOnly)
	if err != nil {
		return nil, err
	}
	if interfaceIsNil(raw) || raw.Done() == nil {
		if !interfaceIsNil(raw) {
			_ = raw.Close()
		}
		return nil, invalidOption("backend attachment")
	}

	attached, err := manager.persistAttached(ctx, id)
	if err != nil {
		return nil, errors.Join(err, raw.Close())
	}
	attachment := newAttachment(manager, raw, id, attached.AttachEpoch, context.WithoutCancel(ctx))
	manager.registerAttachment(attachment)

	latest, err := manager.store.Get(ctx, id)
	if err != nil || latest.State != terminal.StateRunning || latest.AttachEpoch != attachment.epoch {
		closeErr := attachment.closeWithContext(context.WithoutCancel(ctx))
		if err == nil {
			err = terminal.ErrExited
		}
		return nil, errors.Join(err, closeErr)
	}
	attachment.forwardDone()
	return attachment, nil
}

// Detach closes an active attachment generation, or records a detached state
// for a generation whose live handle is no longer held by this Manager.
func (manager *Manager) Detach(ctx context.Context, id terminal.SessionID, epoch uint64) error {
	if manager == nil {
		return invalidOption("manager")
	}
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if err := id.Validate(); err != nil || epoch == 0 {
		return terminal.ErrInvalidSpec
	}
	if attachment := manager.lookupAttachment(id, epoch); attachment != nil {
		return attachment.closeWithContext(ctx)
	}
	return manager.persistDetached(ctx, id, epoch)
}

// Resize resizes and durably records the current writable attachment
// generation.
func (manager *Manager) Resize(
	ctx context.Context,
	id terminal.SessionID,
	epoch uint64,
	size terminal.Size,
) (resultErr error) {
	if manager == nil {
		return invalidOption("manager")
	}
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if err := id.Validate(); err != nil || epoch == 0 {
		return terminal.ErrInvalidSpec
	}
	if err := size.Validate(); err != nil {
		return err
	}
	attachment := manager.lookupAttachment(id, epoch)
	if attachment == nil {
		return terminal.ErrDetached
	}
	ownership, err := manager.lifecycleStore.Acquire(ctx, resizeRunID(id))
	if err != nil {
		return err
	}
	defer func() {
		resultErr = errors.Join(resultErr, ownership.Release(context.WithoutCancel(ctx)))
	}()
	lease, err := manager.acquireResizeLease(ctx, id, epoch)
	if err != nil {
		return err
	}
	resizeErr := attachment.raw.Resize(ctx, size)
	finishErr := manager.finishResize(
		context.WithoutCancel(ctx),
		id,
		epoch,
		lease,
		size,
		resizeErr == nil,
	)
	return errors.Join(resizeErr, finishErr)
}

// Kill records a recoverable stopping state before requesting idempotent
// backend termination, then records exited only after confirming absence.
func (manager *Manager) Kill(ctx context.Context, id terminal.SessionID) error {
	if manager == nil {
		return invalidOption("manager")
	}
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if err := id.Validate(); err != nil {
		return err
	}
	stopping, terminalState, err := manager.persistStopping(ctx, id)
	if err != nil || terminalState {
		return err
	}
	backend, exists := manager.backends[stopping.Backend]
	if !exists {
		return terminal.ErrUnsupported
	}
	if err := backend.Kill(ctx, id); err != nil && !errors.Is(err, terminal.ErrNotFound) {
		return err
	}
	inspected, err := backend.Inspect(ctx, id)
	if errors.Is(err, terminal.ErrNotFound) {
		return manager.persistKilled(ctx, id)
	}
	if err != nil {
		return err
	}
	if err := validateBackendIncarnation(inspected, stopping); err != nil {
		return err
	}
	switch inspected.State {
	case terminal.StateExited, terminal.StateFailed:
		return manager.persistBackendTerminal(ctx, id, inspected)
	case terminal.StateRunning, terminal.StateDetached:
		return nil
	default:
		return terminal.ErrConflict
	}
}

func (manager *Manager) persistAttached(ctx context.Context, id terminal.SessionID) (terminal.Session, error) {
	for range maximumCASAttempts {
		current, err := manager.store.Get(ctx, id)
		if err != nil {
			return terminal.Session{}, err
		}
		if current.State != terminal.StateRunning && current.State != terminal.StateDetached {
			return terminal.Session{}, terminal.ErrExited
		}
		if current.ResizeLease != 0 {
			return terminal.Session{}, terminal.ErrConflict
		}
		if current.AttachEpoch == math.MaxUint64 {
			return terminal.Session{}, terminal.ErrConflict
		}
		updated := current.Clone()
		updated.AttachEpoch++
		updated.State = terminal.StateRunning
		updated.UpdatedAt = manager.clock().UTC()
		updated.Exit = nil
		stored, err := manager.store.CompareAndSwap(ctx, updated, current.Version)
		if err == nil {
			return stored, nil
		}
		if !errors.Is(err, terminal.ErrConflict) {
			committed, reconcileErr := manager.reconcileAttachedCommit(
				context.WithoutCancel(ctx),
				updated,
				current.Version+1,
			)
			if reconcileErr == nil {
				return committed, nil
			}
			return terminal.Session{}, errors.Join(err, reconcileErr)
		}
	}
	return terminal.Session{}, terminal.ErrConflict
}

func (manager *Manager) reconcileAttachedCommit(
	ctx context.Context,
	expected terminal.Session,
	expectedVersion uint64,
) (terminal.Session, error) {
	current, err := manager.store.Get(ctx, expected.ID)
	if err != nil {
		return terminal.Session{}, err
	}
	expected.Version = expectedVersion
	if !reflect.DeepEqual(current, expected) {
		return terminal.Session{}, terminal.ErrConflict
	}
	return current, nil
}

func (manager *Manager) persistDetached(ctx context.Context, id terminal.SessionID, epoch uint64) error {
	for range maximumCASAttempts {
		current, err := manager.store.Get(ctx, id)
		if err != nil {
			return err
		}
		if current.AttachEpoch != epoch {
			return nil
		}
		switch current.State {
		case terminal.StateDetached, terminal.StateStopping, terminal.StateExited, terminal.StateFailed:
			return nil
		case terminal.StateRunning:
		default:
			return terminal.ErrConflict
		}
		updated := current.Clone()
		updated.State = terminal.StateDetached
		updated.UpdatedAt = manager.clock().UTC()
		if _, err := manager.store.CompareAndSwap(ctx, updated, current.Version); err == nil {
			return nil
		} else if !errors.Is(err, terminal.ErrConflict) {
			return err
		}
	}
	return terminal.ErrConflict
}

func (manager *Manager) acquireResizeLease(
	ctx context.Context,
	id terminal.SessionID,
	epoch uint64,
) (uint64, error) {
	for range maximumCASAttempts {
		current, err := manager.store.Get(ctx, id)
		if err != nil {
			return 0, err
		}
		if current.State != terminal.StateRunning || current.AttachEpoch != epoch {
			return 0, terminal.ErrDetached
		}
		if current.ResizeLease != 0 || current.Version == 0 || current.Version == math.MaxUint64 {
			return 0, terminal.ErrConflict
		}
		updated := current.Clone()
		updated.ResizeLease = current.Version
		updated.UpdatedAt = manager.clock().UTC()
		stored, err := manager.store.CompareAndSwap(ctx, updated, current.Version)
		if err == nil {
			return stored.ResizeLease, nil
		} else if !errors.Is(err, terminal.ErrConflict) {
			return 0, err
		}
	}
	return 0, terminal.ErrConflict
}

func (manager *Manager) finishResize(
	ctx context.Context,
	id terminal.SessionID,
	epoch uint64,
	lease uint64,
	size terminal.Size,
	resized bool,
) error {
	for range maximumCASAttempts {
		current, err := manager.store.Get(ctx, id)
		if err != nil {
			return err
		}
		if current.ResizeLease != lease {
			return terminal.ErrConflict
		}
		updated := current.Clone()
		updated.ResizeLease = 0
		updated.UpdatedAt = manager.clock().UTC()
		currentGeneration := current.AttachEpoch == epoch
		if resized && currentGeneration {
			updated.Spec.Size = size
		}
		if _, err := manager.store.CompareAndSwap(ctx, updated, current.Version); err == nil {
			if !currentGeneration || current.State != terminal.StateRunning {
				return terminal.ErrDetached
			}
			return nil
		} else if !errors.Is(err, terminal.ErrConflict) {
			return err
		}
	}
	return terminal.ErrConflict
}

func (manager *Manager) persistStopping(
	ctx context.Context,
	id terminal.SessionID,
) (terminal.Session, bool, error) {
	for range maximumCASAttempts {
		current, err := manager.store.Get(ctx, id)
		if err != nil {
			return terminal.Session{}, false, err
		}
		switch current.State {
		case terminal.StateExited:
			return current, true, nil
		case terminal.StateFailed:
			return terminal.Session{}, false, terminal.ErrExited
		case terminal.StateStopping:
			return current, false, nil
		case terminal.StateRunning, terminal.StateDetached:
		default:
			return terminal.Session{}, false, terminal.ErrConflict
		}
		if current.ResizeLease != 0 {
			return terminal.Session{}, false, terminal.ErrConflict
		}
		updated := current.Clone()
		updated.State = terminal.StateStopping
		updated.UpdatedAt = manager.clock().UTC()
		stored, err := manager.store.CompareAndSwap(ctx, updated, current.Version)
		if err == nil {
			return stored, false, nil
		}
		if !errors.Is(err, terminal.ErrConflict) {
			return terminal.Session{}, false, err
		}
	}
	return terminal.Session{}, false, terminal.ErrConflict
}

func (manager *Manager) persistKilled(ctx context.Context, id terminal.SessionID) error {
	for range maximumCASAttempts {
		current, err := manager.store.Get(ctx, id)
		if err != nil {
			return err
		}
		if current.State == terminal.StateExited {
			return nil
		}
		if current.State != terminal.StateStopping {
			return terminal.ErrConflict
		}
		now := manager.clock().UTC()
		updated := current.Clone()
		updated.State = terminal.StateExited
		updated.PID = 0
		updated.ResizeLease = 0
		updated.UpdatedAt = now
		updated.Exit = &terminal.Exit{Code: -1, Signal: "kill", At: now}
		if _, err := manager.store.CompareAndSwap(ctx, updated, current.Version); err == nil {
			return nil
		} else if !errors.Is(err, terminal.ErrConflict) {
			return err
		}
	}
	return terminal.ErrConflict
}

func (manager *Manager) persistBackendTerminal(
	ctx context.Context,
	id terminal.SessionID,
	inspected terminal.Session,
) error {
	if inspected.State != terminal.StateExited && inspected.State != terminal.StateFailed {
		return terminal.ErrConflict
	}
	for range maximumCASAttempts {
		current, err := manager.store.Get(ctx, id)
		if err != nil {
			return err
		}
		if current.State == terminal.StateExited || current.State == terminal.StateFailed {
			return nil
		}
		if current.State != terminal.StateRunning && current.State != terminal.StateDetached &&
			current.State != terminal.StateStopping {
			return terminal.ErrConflict
		}
		if err := validateBackendIncarnation(inspected, current); err != nil {
			return err
		}
		updated := current.Clone()
		updated.State = inspected.State
		updated.PID = 0
		updated.ResizeLease = 0
		updated.UpdatedAt = inspected.UpdatedAt.UTC()
		if updated.UpdatedAt.IsZero() {
			updated.UpdatedAt = manager.clock().UTC()
		}
		if inspected.Exit == nil {
			updated.Exit = &terminal.Exit{Code: -1, At: updated.UpdatedAt}
			if inspected.State == terminal.StateFailed {
				updated.Exit.Err = "terminal process failed"
			}
		} else {
			exit := *inspected.Exit
			exit.At = exit.At.UTC()
			if exit.At.IsZero() {
				exit.At = updated.UpdatedAt
			}
			updated.Exit = &exit
		}
		if _, err := manager.store.CompareAndSwap(ctx, updated, current.Version); err == nil {
			return nil
		} else if !errors.Is(err, terminal.ErrConflict) {
			return err
		}
	}
	return terminal.ErrConflict
}

func (manager *Manager) registerAttachment(attachment *Attachment) {
	manager.attachmentMu.Lock()
	defer manager.attachmentMu.Unlock()
	byEpoch := manager.attachments[attachment.id]
	if byEpoch == nil {
		byEpoch = make(map[uint64]*Attachment)
		manager.attachments[attachment.id] = byEpoch
	}
	byEpoch[attachment.epoch] = attachment
}

func (manager *Manager) lookupAttachment(id terminal.SessionID, epoch uint64) *Attachment {
	manager.attachmentMu.RLock()
	defer manager.attachmentMu.RUnlock()
	return manager.attachments[id][epoch]
}

func (manager *Manager) unregisterAttachment(attachment *Attachment) {
	manager.attachmentMu.Lock()
	defer manager.attachmentMu.Unlock()
	byEpoch := manager.attachments[attachment.id]
	if byEpoch[attachment.epoch] != attachment {
		return
	}
	delete(byEpoch, attachment.epoch)
	if len(byEpoch) == 0 {
		delete(manager.attachments, attachment.id)
	}
}

func startRunID(id terminal.SessionID) string {
	return "terminal/" + string(id) + "/start"
}

func resizeRunID(id terminal.SessionID) string {
	return "terminal/" + string(id) + "/resize"
}

func invalidOption(name string) error {
	return fmt.Errorf("%w: invalid %s", terminal.ErrInvalidSpec, name)
}

type lifecycleHookError struct {
	message string
	cause   error
}

func (err lifecycleHookError) Error() string {
	return err.message
}

func (err lifecycleHookError) Unwrap() error {
	return err.cause
}

func sanitizeLifecycleError(message string, err error) error {
	if err == nil {
		return nil
	}
	return lifecycleHookError{message: message, cause: err}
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
