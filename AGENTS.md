# AGENTS.md

Rules for anyone, human or agent, changing terminal. They are binding. If a
change has to break one, say so in the pull request and, where it is a design
decision, record it in an ADR.

terminal is a Go library of backend-neutral terminal session contracts, with
a local PTY backend for Linux and macOS, an adapter for the external LiTterm
executable, durable session coordination with crash recovery, and
integrity-checked handoff artifacts for reconnectable sessions. Its
requirements and design decisions are recorded in [docs/](docs/README.md).

## Docs first

No behaviour is added or changed before the documents that govern it say so.

- **PRDs** (`docs/prd/NNNN-title.md`, from [the template](docs/prd/TEMPLATE.md))
  state *what* the library does: problem, use cases, goals and non-goals,
  functional requirements `FR-TERM-NN`, non-functional requirements
  `NFR-TERM-NN`, API sketch, acceptance criteria mapped to named tests, open
  questions. This library's area code is `TERM`.
- **ADRs** (`docs/adr/NNNN-title.md`, MADR style, from
  [the template](docs/adr/TEMPLATE.md)) state *how and why*: context, decision
  drivers, considered options with pros and cons, decision, consequences.
- **Lifecycle.** New PRDs and ADRs start as `Proposed` and are reviewed in a
  pull request; merged, they become `Accepted`. Implementation follows
  acceptance — for small changes in the same pull request, as separate
  commits, documents first.
- A decision made while implementing gets a new ADR **in the same pull
  request as the code**. Changing public API, adding a dependency, changing a
  wire or persistence format (the `Session` JSON schema, the handoff media
  type, the LiTterm command-line contract), or changing error, concurrency or
  cancellation semantics always needs one.
- **Accepted ADRs are never edited**, except for their status line. To change
  a decision, add a new ADR with `Supersedes: ADR-NNNN` and set the old one to
  `Superseded by ADR-MMMM`.
- PRDs are kept current: a pull request that changes behaviour updates the
  requirements it touches. Requirement IDs are never reused or renumbered.
- [docs/README.md](docs/README.md) indexes every PRD and ADR with its status;
  update it whenever a document is added or changes status.
- **Traceability.** New tests cite the requirement they verify in a comment
  (`// FR-TERM-03`). Every functional requirement has at least one test;
  PRD-0001 maps the existing tests to their requirements.

## Public API

- The public API is every exported identifier outside `internal/`. It is
  documented, covered by tests and examples, and changed only through an ADR.
- Implementation details live under `internal/` or stay unexported. Do not
  export something only to test it; test from inside the package instead.
- Conformance suites for implementers of the library's interfaces are public;
  test helpers used only by this repository are internal.
- Versioning follows semver. While the major version is `0`, a minor release
  may break the API; every break is listed in `CHANGELOG.md` and backed by an
  ADR.

## Layout

One Go module, `github.com/justusperillieux/terminal`:

- `.` (package `terminal`): `SessionID`, `State`, `Size`, `Spec`, `Exit`,
  `Session` and their validation, the `Backend` and `Attachment`
  interfaces, and the sentinel errors.
- `pty/`: local PTY `Backend` for Linux and macOS; on other platforms a
  placeholder whose operations return `terminal.ErrUnsupported`.
- `litterm/`: `Backend` adapter for the external LiTterm executable and its
  JSON session registry, with a replaceable `Runner`.
- `session/`: `Manager`, which coordinates backend effects with durable
  `Session` records and recovers them after a restart, and `NewPlan`, the
  start transaction on `github.com/justusperillieux/lifecycle`.
- `store/`: the versioned `Store` contract and the in-memory `Memory`
  implementation.
- `stream/`: `Bridge`, a full-duplex byte copier between two peers.
- `transfer/`: `Exporter` and `Adopter` for lifecycle handoff artifacts.
- `internal/`: does not exist yet; implementation-only packages go here.
- `docs/`: PRDs, ADRs and their index.

## Engineering rules

1. **Small, explicit contracts.** Every exported type and function documents
   its behaviour, errors, concurrency safety and cancellation.
2. **Dependencies.** Standard library plus `github.com/creack/pty` (PTY
   allocation), `github.com/justusperillieux/concurrency` and
   `github.com/justusperillieux/lifecycle` only. A new dependency needs an
   ADR. The library must not depend on Grid or on application modules;
   `TestDependencyBoundary` enforces this.
3. **Errors.** Sentinel errors and typed errors are part of the API; wrap
   with `%w` and test with `errors.Is`/`errors.As`. Failed LiTterm commands
   and malformed registry output are reported without the command's output
   or the raw registry values, and the text that lifecycle hook errors leave
   in durable lifecycle snapshots is a fixed message (the cause stays
   matchable with `errors.Is`).
4. **Context.** Operations that block or do I/O take `ctx context.Context`
   first and honour cancellation.
5. **No logging in the library.** Report through return values or channels;
   never write to stdout/stderr or a global logger.
6. **Concurrency.** Every exported type states whether it is safe for
   concurrent use; tests run with the race detector.
7. **Durable text.** Every string a `Session` persists must survive JSON and
   storage round trips unchanged: valid UTF-8 and no NUL bytes.

## Testing

- Unit tests for every package; examples (`example_test.go`) for every
  public entry point, kept in sync with the README. The README example is
  compiled and run by `TestREADMEContainsInstallableExecutableExample`.
- The `pty` tests start real processes in real pseudo-terminals and use
  bounded wall-clock deadlines. The LiTterm tests use a fake `Runner` or a
  helper process that imitates the LiTterm command line; they never need a
  real LiTterm installation.
- New tests of purely in-process time or concurrency (no real processes or
  file descriptors) use `testing/synctest` instead of `time.Sleep`.
- There is no public conformance suite yet. A new `Backend` or `Store`
  implementation mirrors the `pty`, `litterm` and `store` package tests.
- Tests are deterministic and pass with `go test -race -count=3 ./...`.

## Workflow

- Branch from `main`, open a pull request, merge only with green CI. Nothing
  is pushed to `main` directly.
- Commit subjects use conventional-commit prefixes (`feat:`, `fix:`,
  `refactor:`, `docs:`, `test:`, `ci:`, `chore:`; `!` for breaking changes)
  and say what changed; the body says why.
- Before opening a pull request:

  ```sh
  gofmt -l .                     # prints nothing
  go vet ./...
  go test -race -count=1 ./...
  GOOS=windows GOARCH=amd64 go test -exec=true ./... -run '^$'
  golangci-lint run ./...
  go mod tidy && git diff --exit-code go.mod go.sum
  ```

  This repository is a single module. The optional `.pre-commit-config.yaml`
  runs gofmt, vet and the tests as local hooks.
- CI workflows pin every action to a full commit SHA, use only `push` and
  `pull_request` triggers (never `pull_request_target`) and read-only
  permissions. Dependabot keeps Go modules and actions current.
- Releases are tags `vX.Y.Z` on `main`, with the changelog section as
  release notes.
