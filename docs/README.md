# terminal documentation

Requirements (PRDs) say *what* the library does; architecture decision
records (ADRs) say *how and why*. The process is described in
[ADR-0001](adr/0001-record-architecture-decisions.md) and
[AGENTS.md](../AGENTS.md). New documents start from the templates:
[PRD template](prd/TEMPLATE.md), [ADR template](adr/TEMPLATE.md).

## Product requirements

| PRD | Title | Status | Implementation |
|---|---|---|---|
| [0001](prd/0001-terminal.md) | Reconnectable terminal sessions | Accepted | Complete |

Requirement area code: `TERM` (`FR-TERM-NN`, `NFR-TERM-NN`).

## Architecture decisions

| ADR | Title | Status |
|---|---|---|
| [0001](adr/0001-record-architecture-decisions.md) | Record architecture decisions | Accepted |
| [0002](adr/0002-handoff-media-type.md) | Handoff media type in the justusperillieux namespace | Accepted |
| [0003](adr/0003-managed-start-cancellation.md) | Managed start cancellation and process ownership | Proposed |
