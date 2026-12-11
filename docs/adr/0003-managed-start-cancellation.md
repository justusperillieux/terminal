# ADR 0003: Managed start cancellation and process ownership

| Field | Value |
|---|---|
| Status | Accepted |
| Date | 2026-12-11 |
| Deciders | Justus Perillieux |
| Supersedes | — |
| Related | PRD-0001 (FR-TERM-22, FR-TERM-27) |

## Context

The lifecycle engine cancels a phase's execution context when that phase
finishes. A local PTY started through the manager inherits that context and
the cancellation can kill the child as soon as the start phase succeeds.

## Decision drivers

- Let a canceled or expired phase interrupt an in-progress backend start.
- Keep an established session owned by the manager until exit, explicit kill
  or rollback.
- Preserve the direct PTY backend's caller-owned process context.

## Considered options

- Give backend starts an uncancellable context. This prevents a phase deadline
  from interrupting a blocked external invocation.
- Change the PTY backend's context contract. Existing direct callers use it to
  cancel the process, and the manager still has to support other backends.
- Relay phase cancellation only while the managed backend launch is in flight.
  The manager can then use its existing rollback and recovery paths.

## Decision

Run the backend launch with a child context carrying the phase's values. Relay
phase cancellation until the backend returns and startup inspection completes.
On return, stop the relay and apply any cancellation already observed. The
lifecycle rollback path calls the backend's explicit kill operation when needed.

## Consequences

Managed PTYs survive successful start and can be attached to after the calling
request ends. A canceled startup still signals the backend. Backends receive
that cancellation through the context's `Done` channel and cause, with the
deadline enforced by the phase context.
