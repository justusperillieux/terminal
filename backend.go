package terminal

import (
	"context"
	"io"
)

// Attachment is one live byte stream attached to a terminal session.
type Attachment interface {
	io.Reader
	io.Writer
	Resize(context.Context, Size) error
	Close() error
	Done() <-chan Exit
}

// Backend owns concrete terminal processes and their live attachments.
type Backend interface {
	Name() string
	Start(context.Context, Spec) (Session, error)
	Inspect(context.Context, SessionID) (Session, error)
	List(context.Context) ([]Session, error)
	Attach(context.Context, SessionID, bool) (Attachment, error)
	Signal(context.Context, SessionID, string) error
	Kill(context.Context, SessionID) error
}
