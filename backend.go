package terminal

import (
	"context"
	"io"
)

// Attachment is one live byte stream attached to a terminal session. Backends
// permitting concurrent attachments provide independent output streams: a
// Read on one attachment does not consume bytes from another. Close detaches
// only this client, never terminates the session, unblocks pending I/O, and is
// safe to call repeatedly. It synchronously releases the backend's writable
// attachment slot before returning.
//
// Done returns the same channel on every call. That channel yields exactly one
// process Exit and then closes when the underlying session exits; detaching
// does not complete Done. A read-only attachment rejects both Write and Resize
// with ErrUnsupported.
type Attachment interface {
	io.Reader
	io.Writer
	Resize(context.Context, Size) error
	Close() error
	Done() <-chan Exit
}

// Backend owns concrete terminal processes and their live attachments. Attach
// with readOnly=false requests the backend's exclusive writable attachment and
// resize authority; readOnly=true does not consume that exclusive writer slot.
type Backend interface {
	Name() string
	Start(context.Context, Spec) (Session, error)
	Inspect(context.Context, SessionID) (Session, error)
	List(context.Context) ([]Session, error)
	Attach(ctx context.Context, id SessionID, readOnly bool) (Attachment, error)
	Signal(context.Context, SessionID, string) error
	Kill(context.Context, SessionID) error
}
