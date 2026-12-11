# go-terminal

`go-terminal` provides Grid-independent terminal contracts, local PTY process
control, LiTterm-backed reconnectable sessions, durable session coordination,
and sanitized lifecycle handoff artifacts.

The module requires Go 1.22 or newer.

## Installation

```bash
go get github.com/justusperillieux/terminal@v0.2.0
```

The module uses `github.com/justusperillieux/concurrency` and
`github.com/justusperillieux/lifecycle` at v0.2.0. Consumers need access to
those private modules through their normal Go module credentials.

## Local PTY reconnect example

This example runs on Linux and macOS. Save it as `main.go` in a module, then
run it with `go run .`.

```go
package main

import (
	"context"
	"fmt"
	"os"
	"time"

	terminal "github.com/justusperillieux/terminal"
	"github.com/justusperillieux/terminal/pty"
)

func main() {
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
	fmt.Println("detached", sessions[0].ID)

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
}
```

Closing an attachment detaches only that client. The process continues until
it exits or the backend kills it, and a later writable attachment can reconnect
to the same session. LiTterm sessions use the same `terminal.Backend` contract
and remain discoverable through LiTterm's persistent registry after a client
process exits.

## Packages

- `terminal` defines portable session, attachment, sizing, and backend contracts.
- `pty` runs local pseudo-terminal processes on Linux and macOS.
- `litterm` adapts the LiTterm executable and its persistent JSON registry.
- `session` coordinates durable lifecycle state and recovery.
- `transfer` exports and adopts integrity-protected, secret-free handoffs.
- `store` and `stream` provide neutral persistence and byte-stream helpers.

## Development

Run the repository checks with:

```bash
go mod verify
go vet ./...
go test -race ./...
pre-commit run --all-files
```

Local implementation plans under `docs/` are intentionally excluded from Git.

## License

Apache License 2.0. See [LICENSE](LICENSE).
