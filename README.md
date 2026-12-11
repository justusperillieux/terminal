# terminal

`terminal` provides backend-neutral contracts for reconnectable terminal
sessions in Go, with two backends behind them: local pseudo-terminals on
Linux and macOS, and an adapter for the external LiTterm executable. On top
of the backends it coordinates durable session records that survive a
restart of the controlling process, and exports reconnectable sessions as
integrity-checked handoff artifacts. It is for authors of terminal servers,
remote shells and development tools who want to start, detach from and
reconnect to terminal processes without tying their code to one backend.

## Features

- Validated session types: `Spec`, `Session`, `Size`, `State` and `Exit`,
  with a stable JSON schema and validation that rejects text a JSON or
  storage round trip would alter.
- One `Backend` interface (start, inspect, list, attach, signal, kill) and
  an `Attachment` byte stream with resize and exit notification. Closing an
  attachment detaches; it never kills the session.
- `pty`: local PTY processes with independent output streams per
  attachment, one exclusive writer, process-group signals and bounded
  per-attachment buffering.
- `litterm`: sessions that outlive the client process, through the LiTterm
  command line and its JSON registry.
- `session.Manager`: durable state transitions for start, attach, detach,
  resize and kill, run as `lifecycle` transactions and fenced by attachment
  generations, plus `Recover` to reconcile records after a crash.
- `store`: a versioned compare-and-swap `Store` contract and an in-memory
  implementation.
- `transfer`: export and adopt reconnectable session metadata as SHA-256
  checked `lifecycle/handoff` artifacts, without environment values.
- `stream.Bridge`: full-duplex copying between an attachment and a client
  connection.

## Installation

```sh
go get github.com/justusperillieux/terminal@v0.1.0
```

Requires Go 1.25 or newer. Dependencies outside the standard library:

- [`github.com/creack/pty`](https://github.com/creack/pty) to allocate
  pseudo-terminals in package `pty`;
- [`github.com/justusperillieux/lifecycle`](https://github.com/justusperillieux/lifecycle)
  for the start transaction and the handoff artifacts;
- [`github.com/justusperillieux/concurrency`](https://github.com/justusperillieux/concurrency)
  for `stream.Bridge`.

### Optional: LiTterm

The `litterm` backend drives an external `litterm` executable, which this
module neither ships nor installs. You need it only if you use that
backend; everything else, including the tests, works without it. Pass the
absolute path of the executable in `litterm.Options.Binary`. The adapter
relies on this command-line contract:

| Invocation | Purpose |
|---|---|
| `litterm --json` | Print the session registry: a JSON array of objects with exactly the fields `name`, `pid`, `epoch`, `cwd` and `command`. |
| `litterm -n <name> <command> [args…]` | Create a detached session. |
| `litterm -A -E [-r] <name> <command>` | Attach to a session, creating it if absent; `-r` attaches read-only. Terminal I/O flows over the client's stdin and stdout. |
| `litterm -k <name>` | Kill a session. |

Every invocation gets `LITTERM_SOCKET_DIR` (from `Options.SocketDir`) and
`LITTERM_CMD` in its environment. A custom `litterm.Runner` can replace
process execution, for example to run the client inside a PTY; resizing
works only when the runner's processes implement `litterm.Resizer`. The
default runner uses pipes, so `Resize` on its attachments returns
`terminal.ErrUnsupported`.

## Quick start

Start a shell in a local PTY, detach, and reconnect (Linux and macOS).
Save it as `main.go` in a module, then run it with `go run .`:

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

Closing an attachment detaches only that client. The process keeps running
until it exits or the backend kills it, and a later writable attachment can
reconnect to it. The same program works with a `litterm.Backend`, whose
sessions also stay discoverable through LiTterm's registry after the client
process exits.

### Durable sessions

`session.Manager` records each transition durably in a `store.Store`, so
that after a restart `Recover` can complete or fail interrupted starts and
kills and reconcile live sessions with their backend:

```go
manager, err := session.NewManager(session.Options{
	Store:          sessions,   // store.Store, durable in production
	LifecycleStore: lifecycles, // lifecycle.Store for start and resize runs
	Backends:       []terminal.Backend{pty.New(nil)},
})
if err != nil {
	return err
}
if err := manager.Recover(ctx); err != nil {
	return err
}
started, err := manager.Start(ctx, spec)
if err != nil {
	return err
}
attachment, err := manager.Attach(ctx, started.ID, false)
if err != nil {
	return err
}
// Bridge copies both ways and closes both peers when either side ends.
return stream.Bridge(ctx, attachment, clientConnection)
```

Each `Attach` records a new attachment generation (`Attachment.Epoch`).
Closing, detaching and resizing an older generation never overwrites the
state of a newer one.

### Handoff

`transfer.Exporter` turns a running or detached session with a locator into
a `handoff.Artifact` of media type
`application/vnd.justusperillieux.terminal-session+json`; `transfer.Adopter` verifies the
digest, the canonical encoding and the session before returning it, so
another process can reconnect to the same backend session. Environment
values are never exported.

## Packages

| Package | Import path | Purpose |
|---|---|---|
| `terminal` | `github.com/justusperillieux/terminal` | Session types, validation, `Backend` and `Attachment`, errors. |
| `pty` | `github.com/justusperillieux/terminal/pty` | Local PTY backend for Linux and macOS. |
| `litterm` | `github.com/justusperillieux/terminal/litterm` | Backend adapter for the external LiTterm executable. |
| `session` | `github.com/justusperillieux/terminal/session` | Durable coordination and crash recovery. |
| `store` | `github.com/justusperillieux/terminal/store` | Versioned session `Store` contract and in-memory implementation. |
| `stream` | `github.com/justusperillieux/terminal/stream` | Full-duplex byte bridge. |
| `transfer` | `github.com/justusperillieux/terminal/transfer` | Handoff export and adoption. |

## Design and guarantees

- **Concurrency.** The `pty` and `litterm` backends, their attachments and
  `store.Memory` are safe for concurrent use. `session.Manager` changes
  records only through compare-and-swap, so concurrent calls, or several
  managers sharing one store, cannot overwrite each other's transitions. A
  session has at most one writable attachment, which also owns resizing;
  read-only attachments get independent output streams.
- **Cancellation.** Backend, `Manager` and `Store` operations take a
  `context.Context` and check it before acting. Attachment `Read` and
  `Write` follow `io` semantics and are unblocked by `Close`.
- **Bounded resources.** A PTY attachment buffers at most 256 KiB of
  unread output; a reader that falls further behind is detached with
  `ErrDetached` instead of stalling the process or silently losing bytes.
  LiTterm command output is limited to 4 MiB.
- **Errors.** Sentinel errors (`ErrInvalidSpec`, `ErrInvalidSize`,
  `ErrNotFound`, `ErrConflict`, `ErrDetached`, `ErrExited`,
  `ErrUnsupported`) are matched with `errors.Is`. Failed LiTterm commands
  are reported without their output. The library never logs.
- **Platforms.** `pty` works on Linux and macOS; elsewhere its operations
  return `ErrUnsupported`. The other packages are portable.
- **Not provided.** A durable `Store` implementation, scrollback or output
  replay for new attachments, a network protocol, authentication, and
  non-kill signals for LiTterm sessions.
- **Stability.** The module is `v0.x`: minor releases may break the API.
  Every break is listed in the [changelog](CHANGELOG.md).

## Documentation

- API reference: [pkg.go.dev/github.com/justusperillieux/terminal](https://pkg.go.dev/github.com/justusperillieux/terminal)
- Requirements and design decisions: [docs/](docs/README.md)

## Contributing

Contributions go through pull requests; nothing is pushed to `main`
directly. Read [AGENTS.md](AGENTS.md) first: it describes the docs-first
process (PRDs and ADRs), the public API rules, and the checks to run before
opening a pull request.

## License

Apache License 2.0. See [LICENSE](LICENSE) and [NOTICE](NOTICE).
