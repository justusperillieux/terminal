package terminal_test

import (
	"context"
	"fmt"
	"os"
	"time"

	terminal "github.com/justusperillieux/terminal"
	"github.com/justusperillieux/terminal/pty"
)

func Example_reconnectLocalPTY() {
	ctx := context.Background()
	backend := pty.New(nil)
	spec := terminal.Spec{
		ID:        "term-1",
		Owner:     "example",
		Command:   "/bin/sh",
		Directory: os.TempDir(),
		Size:      terminal.Size{Rows: 24, Columns: 80},
		Backend:   backend.Name(),
	}
	if _, err := backend.Start(ctx, spec); err != nil {
		panic(err)
	}
	attachment, err := backend.Attach(ctx, spec.ID, false)
	if err != nil {
		panic(err)
	}
	done := attachment.Done()
	if err := attachment.Close(); err != nil {
		panic(err)
	}
	sessions, err := backend.List(ctx)
	if err != nil {
		panic(err)
	}

	reconnected, err := backend.Attach(ctx, sessions[0].ID, false)
	if err != nil {
		panic(err)
	}
	if err := reconnected.Close(); err != nil {
		panic(err)
	}
	if err := backend.Kill(ctx, spec.ID); err != nil {
		panic(err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		panic("terminal did not exit")
	}
	fmt.Println("detached", sessions[0].ID)
	// Output: detached term-1
}
