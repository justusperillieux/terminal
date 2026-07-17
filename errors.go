package terminal

import "errors"

var (
	ErrInvalidSpec = errors.New("terminal: invalid spec")
	ErrInvalidSize = errors.New("terminal: invalid size")
	ErrNotFound    = errors.New("terminal: not found")
	ErrConflict    = errors.New("terminal: conflict")
	ErrDetached    = errors.New("terminal: detached")
	ErrExited      = errors.New("terminal: exited")
	ErrUnsupported = errors.New("terminal: unsupported")
)
