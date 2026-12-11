//go:build !linux && !darwin

// Package pty reports unsupported local PTY operations on platforms without
// the Linux or macOS backend.
package pty

import (
	"context"
	"time"

	terminal "github.com/justusperillieux/terminal"
)

const backendName = "pty"

// Clock supplies lifecycle timestamps on supported platforms.
type Clock func() time.Time

// Backend is the portable placeholder for the unavailable local PTY backend.
type Backend struct{}

// New constructs an unsupported-platform backend.
func New(Clock) *Backend {
	return &Backend{}
}

// Name returns the stable backend identifier.
func (*Backend) Name() string {
	return backendName
}

// Start reports that local PTYs are unavailable on this platform.
func (*Backend) Start(ctx context.Context, _ terminal.Spec) (terminal.Session, error) {
	if err := ctx.Err(); err != nil {
		return terminal.Session{}, err
	}
	return terminal.Session{}, terminal.ErrUnsupported
}

// Inspect reports that local PTYs are unavailable on this platform.
func (*Backend) Inspect(ctx context.Context, _ terminal.SessionID) (terminal.Session, error) {
	if err := ctx.Err(); err != nil {
		return terminal.Session{}, err
	}
	return terminal.Session{}, terminal.ErrUnsupported
}

// List reports that local PTYs are unavailable on this platform.
func (*Backend) List(ctx context.Context) ([]terminal.Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, terminal.ErrUnsupported
}

// Attach reports that local PTYs are unavailable on this platform.
func (*Backend) Attach(ctx context.Context, _ terminal.SessionID, _ bool) (terminal.Attachment, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, terminal.ErrUnsupported
}

// Signal reports that local PTYs are unavailable on this platform.
func (*Backend) Signal(ctx context.Context, _ terminal.SessionID, _ string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return terminal.ErrUnsupported
}

// Kill reports that local PTYs are unavailable on this platform.
func (*Backend) Kill(ctx context.Context, _ terminal.SessionID) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return terminal.ErrUnsupported
}

var _ terminal.Backend = (*Backend)(nil)
