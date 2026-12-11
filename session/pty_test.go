//go:build darwin || linux

package session_test

import (
	"context"
	"testing"
	"time"

	lifecyclememory "github.com/justusperillieux/lifecycle/memory"

	terminal "github.com/justusperillieux/terminal"
	terminalpty "github.com/justusperillieux/terminal/pty"
	"github.com/justusperillieux/terminal/session"
	terminalstore "github.com/justusperillieux/terminal/store"
)

// FR-TERM-22
func TestManagedPTYOutlivesStart(t *testing.T) {
	ctx := context.Background()
	backend := terminalpty.New(time.Now)
	manager, err := session.NewManager(session.Options{
		Store:          terminalstore.NewMemory(),
		LifecycleStore: lifecyclememory.NewStore(),
		Backends:       []terminal.Backend{backend},
	})
	if err != nil {
		t.Fatal(err)
	}
	spec := validSpec("managed-pty", backend.Name())
	spec.Command = "/bin/sh"
	spec.Args = []string{"-c", `read -r line && [ "$line" = finish ]`}
	spec.Directory = t.TempDir()
	startCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	started, err := manager.Start(startCtx, spec)
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	t.Cleanup(func() {
		if err := backend.Kill(ctx, started.ID); err != nil {
			t.Errorf("clean up managed PTY: %v", err)
		}
	})
	cancel()

	attachment, err := manager.Attach(ctx, started.ID, false)
	if err != nil {
		t.Fatalf("Attach() after Start = %v", err)
	}
	t.Cleanup(func() {
		if err := attachment.Close(); err != nil {
			t.Errorf("close attachment: %v", err)
		}
	})
	if _, err := attachment.Write([]byte("finish\n")); err != nil {
		t.Fatalf("Write() after Start = %v", err)
	}
	select {
	case exit, ok := <-attachment.Done():
		if !ok || exit.Code != 0 || exit.Signal != "" || exit.Err != "" {
			t.Fatalf("command exit = %#v (received %t), want a successful exit", exit, ok)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("managed PTY did not complete after receiving input")
	}
}
