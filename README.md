# go-terminal

Portable PTY, terminal session, persistence, attach, and reconnect abstractions for Go.

> **Status:** Initial repository scaffold; the public API has not been implemented yet.

Module path: `github.com/justusschock/go-terminal`

## Scope

PTY process control, terminal streams, resize, attach and detach, LiTterm-compatible persistence, reconnect, and lifecycle-aware session handoff.

This library is private, Grid-independent, and intended for reuse by future Go projects.

## Target platform dependencies

Required imports:

- [`go-concurrency`](https://github.com/justusschock/go-concurrency)
- [`go-lifecycle`](https://github.com/justusschock/go-lifecycle)

Optional adapter imports:

- [`go-systemd`](https://github.com/justusschock/go-systemd)
- [`go-log-store`](https://github.com/justusschock/go-log-store)

Optional integrations must remain one-way: concrete adapters import their neutral contracts, never the reverse.

## Design constraints

- Keep public contracts independent of Grid and product-specific resource types.
- Keep the dependency graph acyclic; imports point toward lower-level mechanisms.
- Put generic lifecycle transfer in `go-lifecycle/handoff` and finite resource-right transfer in `go-resources/handoff`.
- Use `go-cache` only for reconstructible, disposable state, never correctness-critical state.

## Development

Install and run the repository hooks:

```bash
pre-commit install
pre-commit run --all-files
```

Once the module implementation exists, run its Go checks with:

```bash
go test ./...
```

Local implementation plans live under `docs/` and are intentionally excluded from Git.

## License

Apache License 2.0. See [LICENSE](LICENSE).
