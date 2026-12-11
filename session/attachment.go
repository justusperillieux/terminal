package session

import (
	"context"
	"errors"
	"io"
	"sync"

	terminal "github.com/justusperillieux/terminal"
)

var _ terminal.Attachment = (*Attachment)(nil)

// Attachment is a generation-bearing terminal attachment managed together
// with durable session state.
type Attachment struct {
	manager             *Manager
	raw                 terminal.Attachment
	id                  terminal.SessionID
	epoch               uint64
	closeContext        context.Context
	done                chan terminal.Exit
	exitPersistenceDone chan error

	closeOnce sync.Once
	closeErr  error
}

func newAttachment(
	manager *Manager,
	raw terminal.Attachment,
	id terminal.SessionID,
	epoch uint64,
	closeContext context.Context,
) *Attachment {
	return &Attachment{
		manager:             manager,
		raw:                 raw,
		id:                  id,
		epoch:               epoch,
		closeContext:        closeContext,
		done:                make(chan terminal.Exit, 1),
		exitPersistenceDone: make(chan error, 1),
	}
}

// Epoch returns the durable attachment generation used for stale-operation
// protection.
func (attachment *Attachment) Epoch() uint64 {
	if attachment == nil {
		return 0
	}
	return attachment.epoch
}

// Read reads terminal output from the underlying attachment.
func (attachment *Attachment) Read(value []byte) (int, error) {
	if attachment == nil || interfaceIsNil(attachment.raw) {
		return 0, io.ErrClosedPipe
	}
	return attachment.raw.Read(value)
}

// Write writes terminal input through the underlying attachment.
func (attachment *Attachment) Write(value []byte) (int, error) {
	if attachment == nil || interfaceIsNil(attachment.raw) {
		return 0, io.ErrClosedPipe
	}
	return attachment.raw.Write(value)
}

// Resize resizes this attachment if its generation is still current.
func (attachment *Attachment) Resize(ctx context.Context, size terminal.Size) error {
	if attachment == nil || attachment.manager == nil {
		return terminal.ErrDetached
	}
	return attachment.manager.Resize(ctx, attachment.id, attachment.epoch, size)
}

// Close detaches the backend client and then records the detached state. It is
// safe to call repeatedly.
func (attachment *Attachment) Close() error {
	if attachment == nil {
		return nil
	}
	return attachment.closeWithContext(attachment.closeContext)
}

func (attachment *Attachment) closeWithContext(ctx context.Context) error {
	attachment.closeOnce.Do(func() {
		rawErr := attachment.raw.Close()
		stateErr := attachment.manager.persistDetached(ctx, attachment.id, attachment.epoch)
		attachment.manager.unregisterAttachment(attachment)
		attachment.closeErr = errors.Join(rawErr, stateErr)
	})
	return attachment.closeErr
}

// Done returns a stable channel carrying the underlying process exit exactly
// once. Detaching does not complete it.
func (attachment *Attachment) Done() <-chan terminal.Exit {
	if attachment == nil {
		return nil
	}
	return attachment.done
}

// ExitPersistenceDone reports the result of durably recording an observed
// process exit. It yields exactly one result after Done reports an exit, then
// closes. If the backend closes Done without an exit, it closes without a
// result.
func (attachment *Attachment) ExitPersistenceDone() <-chan error {
	if attachment == nil {
		return nil
	}
	return attachment.exitPersistenceDone
}

func (attachment *Attachment) forwardDone() {
	go func() {
		exit, ok := <-attachment.raw.Done()
		if ok {
			attachment.done <- exit
		}
		close(attachment.done)
		attachment.manager.unregisterAttachment(attachment)
		if !ok {
			close(attachment.exitPersistenceDone)
			return
		}
		ctx, cancel := context.WithTimeout(
			attachment.closeContext,
			attachment.manager.exitPersistenceTimeout,
		)
		err := attachment.manager.persistObservedExit(ctx, attachment.id, exit)
		cancel()
		attachment.exitPersistenceDone <- err
		close(attachment.exitPersistenceDone)
	}()
}

func (manager *Manager) persistObservedExit(
	ctx context.Context,
	id terminal.SessionID,
	exit terminal.Exit,
) error {
	if err := exit.Validate(); err != nil {
		return err
	}
	for range maximumCASAttempts {
		current, err := manager.store.Get(ctx, id)
		if err != nil {
			return err
		}
		if current.State == terminal.StateExited {
			return nil
		}
		if current.State == terminal.StateFailed {
			return terminal.ErrExited
		}
		if current.State == terminal.StateStarting {
			return terminal.ErrConflict
		}
		updated := current.Clone()
		updated.State = terminal.StateExited
		updated.PID = 0
		observedAt := exit.At.UTC()
		if observedAt.IsZero() {
			observedAt = manager.clock().UTC()
		}
		updated.UpdatedAt = observedAt
		ownedExit := exit
		ownedExit.At = observedAt
		updated.Exit = &ownedExit
		if _, err := manager.store.CompareAndSwap(ctx, updated, current.Version); err == nil {
			return nil
		} else if !errors.Is(err, terminal.ErrConflict) {
			return err
		}
	}
	return terminal.ErrConflict
}
