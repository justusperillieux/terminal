# Changelog

All notable changes to this project are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).
While the major version is `0`, a minor release may break the API.

## [Unreleased]

## [0.1.2] - 2026-12-11

### Changed

- Requires `github.com/justusperillieux/concurrency` v0.4.0 and
  `github.com/justusperillieux/lifecycle` v0.2.1.

## [0.1.1] - 2026-12-11

### Fixed

- Managed PTY sessions survive completion of their startup phase and can be
  attached to after the calling request ends.

## [0.1.0] - 2026-12-11

First public release.

### Added

- Session types `SessionID`, `State`, `Size`, `Spec`, `Exit` and `Session`
  with validation, `Clone` and a stable JSON schema. Validation rejects
  invalid UTF-8 and NUL bytes in every persisted string.
- The `Backend` interface (`Start`, `Inspect`, `List`, `Attach`, `Signal`,
  `Kill`) and the `Attachment` byte stream with `Resize` and `Done`.
- Package `pty`: a local pseudo-terminal backend for Linux and macOS with
  independent output streams per attachment, one exclusive writer,
  process-group signals and bounded per-attachment buffering; a placeholder
  returning `ErrUnsupported` on other platforms.
- Package `litterm`: a backend for the external LiTterm executable, with
  persistent sessions discovered through its JSON registry, strict registry
  parsing, redacted command errors and a replaceable `Runner`.
- Package `session`: `Manager` with durable `Start`, `Attach`, `Detach`,
  `Resize` and `Kill`, attachment generations that fence stale operations,
  and `Recover` for interrupted work; `NewPlan` builds the start
  transaction on `github.com/justusperillieux/lifecycle`.
- Package `store`: the versioned compare-and-swap `Store` contract and the
  in-memory `Memory` implementation.
- Package `stream`: `Bridge`, a full-duplex byte copier.
- Package `transfer`: `Exporter` and `Adopter` for reconnectable sessions as
  `lifecycle/handoff` artifacts of media type
  `application/vnd.justusperillieux.terminal-session+json` (ADR-0002), without environment values.
- Sentinel errors for `errors.Is`: `ErrInvalidSpec`, `ErrInvalidSize`,
  `ErrNotFound`, `ErrConflict`, `ErrDetached`, `ErrExited` and
  `ErrUnsupported`.
- Requirements and architecture decision records under `docs/`.

Requires Go 1.25 or newer.

[Unreleased]: https://github.com/justusperillieux/terminal/compare/v0.1.2...HEAD
[0.1.2]: https://github.com/justusperillieux/terminal/compare/v0.1.1...v0.1.2
[0.1.1]: https://github.com/justusperillieux/terminal/compare/v0.1.0...v0.1.1
[0.1.0]: https://github.com/justusperillieux/terminal/releases/tag/v0.1.0
