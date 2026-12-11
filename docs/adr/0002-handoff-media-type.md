# ADR 0002: Handoff media type in the justusperillieux namespace

| Field | Value |
|---|---|
| Status | Accepted |
| Date | 2026-12-11 |
| Deciders | Justus Perillieux |
| Supersedes | — |
| Related | PRD-0001 (FR-TERM-28) |

## Context

The handoff media type was `application/vnd.go-terminal.session+json`, named after the module's former path. The executor and
reconciliation modules use `application/vnd.justusperillieux.*` media types
for their artifacts.

## Decision drivers

- D1 Media types name the module's current owner, consistently across the
  libraries.
- D2 Avoid breaking artifacts that already exist in the wild.

## Considered options

1. **Rename before the first public release**
   - Pro: D1; no public release ever exported the old type.
   - Con: artifacts exported by pre-release builds can no longer be adopted.
2. **Keep the old name**
   - Pro: D2.
   - Con: a permanent name from a former namespace.

## Decision

We will use `application/vnd.justusperillieux.terminal-session+json` from v0.1.0 on.

## Consequences

### Positive
- Consistent naming with the other justusperillieux libraries.

### Negative
- Artifacts written by earlier private builds are rejected by `transfer.Adopter`.

### Follow-ups
- None.
