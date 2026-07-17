package terminal

import "errors"

var (
	// ErrInvalidSpec is returned directly when a Spec field other than Size is
	// invalid.
	ErrInvalidSpec = errors.New("terminal: invalid spec")
	// ErrInvalidSize is returned directly when terminal rows or columns fall
	// outside the supported range.
	ErrInvalidSize = errors.New("terminal: invalid size")
	// ErrNotFound indicates that a requested session does not exist.
	ErrNotFound = errors.New("terminal: not found")
	// ErrConflict indicates an incompatible concurrent or exclusive operation.
	ErrConflict = errors.New("terminal: conflict")
	// ErrDetached indicates that an operation requires an attached session.
	ErrDetached = errors.New("terminal: detached")
	// ErrExited indicates that an operation requires a live session.
	ErrExited = errors.New("terminal: exited")
	// ErrUnsupported indicates that a backend cannot provide an optional
	// operation.
	ErrUnsupported = errors.New("terminal: unsupported")
)
