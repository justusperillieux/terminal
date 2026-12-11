# PRD 0001: Reconnectable terminal sessions

| Field | Value |
|---|---|
| Status | Accepted |
| Implementation | Complete |
| Owners | Justus Perillieux |
| Related ADRs | ADR-0001 – ADR-0003 |
| Last updated | 2026-12-11 |

Recorded retrospectively for the first public release; describes the library
as implemented.

## 1. Problem and context

Programs that host interactive terminals (terminal servers, remote shells,
development environments) need more than `os/exec`: a pseudo-terminal with a
size, several clients watching the same output, exactly one client typing,
detaching without killing the process, and reconnecting later, possibly from
another process. When the controlling process crashes halfway through
starting or killing a terminal, it must be able to tell afterwards what
state each terminal is in.

terminal separates these concerns. A small set of validated types and a
`Backend` interface describe sessions independently of how they run. Two
backends implement it: local PTYs, and the external LiTterm executable,
whose sessions outlive the client process. A `session.Manager` keeps a
durable record of every session next to the backend effects and reconciles
the two after a restart, and package `transfer` hands a reconnectable
session to another process as an integrity-checked artifact.

## 2. Users and use cases

- As a terminal server author, I want to start a shell in a PTY, stream its
  output to several clients and accept input from one, so that viewers and
  the controlling user see the same session.
- As a terminal server author, I want clients to detach and reattach without
  ending the process, so that a dropped connection does not lose work.
- As an operator of a long-running service, I want session state persisted
  and recovered after a crash, so that no terminal is left half-started or
  orphaned without a record.
- As a tool author, I want sessions that survive my process through LiTterm,
  so that a new process can find and reattach to them.
- As a platform developer, I want to pass a live session to another process
  as a verified artifact that carries no environment values, so that a
  handoff cannot leak secrets or be tampered with.

## 3. Goals and non-goals

### Goals

- G1 Backend-neutral, validated session types with a stable JSON schema.
- G2 One `Backend`/`Attachment` contract with detach, reconnect, a single
  writer and independent readers.
- G3 A local PTY backend for Linux and macOS.
- G4 An adapter for persistent LiTterm sessions.
- G5 Durable, fenced session state with crash recovery.
- G6 Integrity-checked, secret-free handoff of reconnectable sessions.

### Non-goals

- NG1 A durable `Store` implementation: callers bring their own database
  adapter; `store.Memory` is process-local.
- NG2 Scrollback or replay of output produced before an attachment exists.
- NG3 A network protocol, authentication or authorization for clients.
- NG4 Installing, building or shipping LiTterm.
- NG5 Non-kill signals for LiTterm sessions: its command line has none.
- NG6 A PTY backend for Windows.

## 4. Functional requirements

| ID | Requirement | Priority |
|---|---|---|
| FR-TERM-01 | `SessionID.Validate` accepts 1–128 ASCII letters, digits, `.`, `_` and `-` starting with a letter or digit, and returns `ErrInvalidSpec` otherwise. | MUST |
| FR-TERM-02 | `Spec.Validate` requires a valid ID, non-empty owner and backend, absolute command and directory paths (POSIX `/…`, drive-letter `C:\…` or `C:/…`, or UNC `\\server\share…`), environment names that are non-empty and contain no `=`, and rows and columns in 1–4096. Size violations return `ErrInvalidSize`; every other violation returns `ErrInvalidSpec`. Pixel dimensions are optional and unrestricted. | MUST |
| FR-TERM-03 | Every string a `Session` persists (spec fields, arguments, environment, locator, exit signal and error) must be valid UTF-8 without NUL bytes, so that JSON and storage round trips preserve it exactly. `Session.Validate` also requires a valid spec, a known `State`, and `ID`, `Owner` and `Backend` equal to the spec's; violations return `ErrInvalidSpec`. | MUST |
| FR-TERM-04 | `Spec.Clone` and `Session.Clone` return values that share no arguments, environment or exit storage with the original. Backends, stores and the manager copy specs and sessions at their boundaries. | MUST |
| FR-TERM-05 | `Session`, `Spec`, `Size` and `Exit` encode to JSON with the fixed snake_case field names of their struct tags and round-trip without loss. | MUST |
| FR-TERM-06 | An `Attachment` is an independent byte stream. `Close` detaches only that client, never ends the session, unblocks pending I/O, releases the writer slot before returning and is safe to repeat. `Done` returns the same channel on every call; it yields one `Exit` and closes when the process exits, and detaching does not complete it. A read-only attachment rejects `Write` and `Resize` with `ErrUnsupported`. | MUST |
| FR-TERM-07 | A session has at most one writable attachment, which also owns resizing; a second writable `Attach` returns `ErrConflict`. Read-only attachments do not take the writer slot. | MUST |
| FR-TERM-08 | `pty.Backend.Start` validates the spec, requires backend `pty`, and runs the command in a new PTY of the requested size in the requested directory, with the inherited environment plus the spec's overrides, in its own process group. The session is `running` with locator `pid:<pid>`. Starting an ID that exists or is being started returns `ErrConflict`. | MUST |
| FR-TERM-09 | The PTY backend copies output to every attachment independently. An attachment with more than 256 KiB of unread output is detached and its reader gets `ErrDetached`; the process and other attachments are not stalled. | MUST |
| FR-TERM-10 | The PTY backend reports `running` while at least one client is attached, `detached` after the last detaches, and `exited` with the exit code and terminating signal name when the process ends (`failed` with the error text if waiting fails otherwise). Exited sessions stay inspectable. `List` returns copies sorted by ID; an unknown ID returns `ErrNotFound`. | MUST |
| FR-TERM-11 | `pty.Backend.Signal` sends `hangup`, `interrupt`, `quit` or `terminate` to the whole process group, rejects other names with `ErrUnsupported` and an exited session with `ErrExited`. `Kill` sends `SIGKILL` to the process group and is a successful no-op once the process has exited. | MUST |
| FR-TERM-12 | `litterm.New` requires absolute `Binary` and `SocketDir` paths and a non-negative `PollInterval` (zero means 250 ms). A nil `Runner` uses `os/exec`, a nil `Clock` uses the system clock. Fallbacks for sessions this backend did not start default to owner `litterm`, command `/bin/sh`, directory `/` and size 24×80. Invalid options return an error matching `ErrInvalidSpec`. | MUST |
| FR-TERM-13 | The LiTterm backend uses exactly these invocations: `--json` to list, `-n <id> <command> [args…]` to start detached, `-A -E [-r] <id> <command>` to attach (creating the session if absent; `-r` for read-only), and `-k <id>` to kill. Each invocation runs with `LITTERM_SOCKET_DIR` and `LITTERM_CMD` added to the environment. `Start` verifies the new session in the registry and remembers its exact spec. | MUST |
| FR-TERM-14 | The LiTterm registry must be a JSON array of objects that each contain `name`, `pid`, `epoch`, `cwd` and `command` exactly once, non-null, with no other fields; names must be valid, unique session IDs, `pid` positive, `epoch` non-negative and text valid UTF-8 without NUL. Output is limited to 4 MiB. Violations return an error matching `ErrInvalidSpec` that contains no registry values. | MUST |
| FR-TERM-15 | A LiTterm session is `running` while this backend holds an attachment to it and `detached` otherwise, with the registry name as locator and the registry epoch as creation and update time. Its spec is the one remembered from `Start`, otherwise the fallback with the registry's command and directory when they are absolute. `List` returns sessions sorted by ID. | MUST |
| FR-TERM-16 | LiTterm `Kill` runs `-k` only for a listed session and succeeds once the registry no longer lists it (immediately if it never did), completing the attachments' `Done` with an exit (signal `killed` after its own `-k`); if the session is still listed afterwards, it returns `ErrConflict`. While attachments exist, the backend polls the registry and completes `Done` with an exit when the session disappears. Attachments added during a poll or lookup are not completed by it. | MUST |
| FR-TERM-17 | LiTterm `Signal` returns `ErrUnsupported` for valid IDs. `Resize` works only when the runner's process implements `litterm.Resizer`, and returns `ErrUnsupported` otherwise. | MUST |
| FR-TERM-18 | Failed LiTterm commands return a fixed `litterm: <operation> command failed` error, or the context's cause when the context ended, never the command's output. | MUST |
| FR-TERM-19 | `store.Store.CompareAndSwap` creates a session only with expected version 0 and input version 0, and updates one only when the stored and input versions both equal the positive expected version; the stored version becomes expected + 1. Any other case, including version overflow, returns `ErrConflict`. Invalid sessions are rejected before any change. `Get` returns `ErrNotFound` for missing IDs; `List` returns all sessions for a zero state or exact matches, sorted by ID. Stores never return or keep aliases of caller data. | MUST |
| FR-TERM-20 | `store.Memory` implements FR-TERM-19, is safe for concurrent use (one winner per contested create or update) and checks the context before and after taking its lock. | MUST |
| FR-TERM-21 | `session.NewPlan` builds the serial start transaction `persist-starting` → `backend-start` → `persist-running`, in which only a completed `backend-start` is rolled back. A missing hook returns an error wrapping `lifecycle.ErrInvalidPhase`. | MUST |
| FR-TERM-22 | `Manager.Start` validates the spec, returns `ErrUnsupported` for an unknown backend, and runs the start transaction as lifecycle run `terminal/<id>/start`: it records `starting`, adopts a matching live backend session or starts one, and records `running` with the backend's locator, PID and creation time. A managed launch observes phase cancellation while in flight. Once the launch phase returns, the manager owns the session lifetime. A backend session whose full spec differs returns `ErrConflict`. When the transaction rolls back, a started backend session is killed and the record becomes `failed`. Error text stored in lifecycle snapshots is a fixed message per phase. | MUST |
| FR-TERM-23 | `Manager.Attach` requires a `running` or `detached` record (`ErrExited` otherwise) and no active resize lease (`ErrConflict`), opens a backend attachment and records a new attachment generation (`AttachEpoch` + 1, state `running`). `Attachment.Close` and `Manager.Detach` record `detached` only while that generation is current, so an older client never overwrites a newer attachment's state. | MUST |
| FR-TERM-24 | `Manager.Resize` resizes only the current attachment generation held by this manager (`ErrDetached` otherwise). It holds lifecycle ownership of `terminal/<id>/resize`, records a resize lease, resizes the backend, then clears the lease and records the new size if the resize succeeded and the generation is still current. | MUST |
| FR-TERM-25 | A manager attachment forwards the backend's exit on `Done` without waiting for storage, then records `exited` with that exit and reports the result once on `ExitPersistenceDone`, bounded by `Options.ExitPersistenceTimeout` (default 1 s). | MUST |
| FR-TERM-26 | `Manager.Kill` records `stopping` before asking the backend to kill, and records `exited` (exit code −1, signal `kill`) only after the backend no longer has the session, or the backend's own exit when it retains one; while the backend still reports the session live, the record stays `stopping` for a later `Kill` or `Recover`. Killing an `exited` record is a no-op; killing a `failed` one returns `ErrExited`. | MUST |
| FR-TERM-27 | `Manager.Recover` visits non-terminal records in ID order: it clears interrupted resize leases, resumes `starting` records through the start transaction, kills `stopping` records again, and checks `running` and `detached` records against the backend. Missing backend sessions, and records whose backend is not configured, become `failed`; a backend exit is recorded; a different live incarnation (locator, PID or creation time) returns `ErrConflict` without adopting it. | MUST |
| FR-TERM-28 | `transfer.Exporter.Export` accepts only valid sessions that are `running` or `detached`, have a locator and no resize lease; it removes the environment and returns an artifact of media type `application/vnd.justusperillieux.terminal-session+json`, version 1, with the canonical JSON session as data and `session_id` as the only metadata. | MUST |
| FR-TERM-29 | `transfer.Adopter.Adopt` verifies the artifact's integrity, media type, version and metadata, decodes strictly (no unknown fields, no trailing data), requires the data to be the canonical encoding of a reconnectable session without environment whose ID matches the metadata, and returns `lifecycle.ErrInvalidArtifact` on any mismatch. | MUST |
| FR-TERM-30 | `stream.Bridge` copies bytes in both directions until either direction ends or the context is cancelled, closes both peers exactly once, treats end of stream, closed peers and cancellation as a clean return, and otherwise returns the first copy error. | MUST |
| FR-TERM-31 | Backend, manager, store and handoff operations return the context's error without side effects when called with an ended context. | MUST |

## 5. Non-functional requirements

| ID | Requirement | Measure |
|---|---|---|
| NFR-TERM-01 | Backends, their attachments and `store.Memory` are safe for concurrent use; `Manager` changes records only through compare-and-swap, so concurrent calls and managers sharing a store cannot lose each other's transitions. | `go test -race -count=3 ./...` passes. |
| NFR-TERM-02 | Resources are bounded: 256 KiB of queued output per PTY attachment, 4 MiB of output per LiTterm command, eight compare-and-swap attempts per manager transition before `ErrConflict`. Repeated start/attach/kill cycles release processes and descriptors. | FR-TERM-09 and FR-TERM-14 tests; `TestBackendRepeatedLifecycleReleasesResources`. |
| NFR-TERM-03 | Dependencies are limited to the standard library, `github.com/creack/pty`, `github.com/justusperillieux/concurrency` and `github.com/justusperillieux/lifecycle`; the module never depends on Grid or application modules. | `TestDependencyBoundary`, `TestForbiddenDependency`. |
| NFR-TERM-04 | The library never logs. Handoff artifacts contain no environment values, and error messages contain no command output or registry values. | Code review; FR-TERM-18 and FR-TERM-28 tests. |
| NFR-TERM-05 | The module supports Go 1.25 and newer and carries no replace directives or workspace files. | CI matrix `1.25.x`, `oldstable`, `stable`; `TestReleaseConfiguration`. |
| NFR-TERM-06 | `pty` runs on Linux and macOS; on other platforms it compiles and its operations return `ErrUnsupported` after checking the context. All other packages are portable. | CI cross-compiles every package and test for `windows/amd64`. |
| NFR-TERM-07 | The test suite needs no LiTterm installation; LiTterm behaviour is tested against fake runners and a helper process that imitates its command line. | `go test ./...` on a machine without LiTterm. |
| NFR-TERM-08 | The README example compiles and runs against the module as a separate module. | `TestREADMEContainsInstallableExecutableExample`. |

## 6. API sketch

```go
package terminal

type SessionID string
type State string // starting, running, detached, stopping, exited, failed
type Size struct{ Rows, Columns, PixelWidth, PixelHeight uint16 }
type Spec struct {
	ID        SessionID
	Owner     string
	Command   string
	Directory string
	Args      []string
	Env       map[string]string
	Size      Size
	Backend   string
}
type Exit struct {
	Code   int
	Signal string
	At     time.Time
	Err    string
}
type Session struct {
	ID          SessionID
	Version     uint64
	Owner       string
	Backend     string
	Locator     string
	Spec        Spec
	State       State
	PID         int
	AttachEpoch uint64
	ResizeLease uint64
	CreatedAt   time.Time
	UpdatedAt   time.Time
	Exit        *Exit
}

type Attachment interface {
	io.Reader
	io.Writer
	Resize(context.Context, Size) error
	Close() error
	Done() <-chan Exit
}
type Backend interface {
	Name() string
	Start(context.Context, Spec) (Session, error)
	Inspect(context.Context, SessionID) (Session, error)
	List(context.Context) ([]Session, error)
	Attach(ctx context.Context, id SessionID, readOnly bool) (Attachment, error)
	Signal(context.Context, SessionID, string) error
	Kill(context.Context, SessionID) error
}

package pty
func New(clock Clock) *Backend

package litterm
func New(options Options) (*Backend, error)
type Runner interface {
	Run(context.Context, Invocation, int64) ([]byte, error)
	Start(context.Context, Invocation) (Process, error)
}

package store
type Store interface {
	Get(context.Context, terminal.SessionID) (terminal.Session, error)
	CompareAndSwap(context.Context, terminal.Session, uint64) (terminal.Session, error)
	List(context.Context, terminal.State) ([]terminal.Session, error)
}
func NewMemory() *Memory

package session
func NewManager(options Options) (*Manager, error)
func (*Manager) Start(context.Context, terminal.Spec) (terminal.Session, error)
func (*Manager) Attach(ctx context.Context, id terminal.SessionID, readOnly bool) (*Attachment, error)
func (*Manager) Detach(ctx context.Context, id terminal.SessionID, epoch uint64) error
func (*Manager) Resize(ctx context.Context, id terminal.SessionID, epoch uint64, size terminal.Size) error
func (*Manager) Kill(context.Context, terminal.SessionID) error
func (*Manager) Recover(context.Context) error
func NewPlan(hooks Hooks) (*lifecycle.Plan, error)

package stream
func Bridge(ctx context.Context, left, right io.ReadWriteCloser) error

package transfer
func (Exporter) Export(context.Context, terminal.Session) (handoff.Artifact, error)
func (Adopter) Adopt(context.Context, handoff.Artifact) (terminal.Session, error)
```

## 7. Acceptance criteria

| Criterion | Requirement(s) | Test(s) |
|---|---|---|
| Session ID grammar and length | FR-TERM-01 | `TestSessionIDBoundary`, `TestSessionIDGrammar` |
| Spec validation and path flavours | FR-TERM-02 | `TestSpecValidateAcceptsCompleteSpec`, `TestSpecValidateRejectsMalformedValues`, `TestSpecValidateAcceptsPortableAbsolutePathFlavors`, `TestSpecValidateRejectsNonAbsolutePathFlavors`, `TestSizeAllowsOptionalPixelsAtBounds` |
| Durable records reject lossy and inconsistent fields | FR-TERM-03 | `TestSessionValidateAcceptsCompleteDurableRecord`, `TestSessionValidateRejectsLossyAndInconsistentDurableFields`, `TestSessionValidationPreventsJSONUTF8Replacement`, `TestStateValidateAcceptsEveryLifecycleState`, `TestMemoryCompareAndSwapValidatesCompleteSession` |
| Clones and boundary copies | FR-TERM-04 | `TestSpecCloneOwnsCollections`, `TestSessionCloneOwnsSpecAndExit`, `TestBackendValidatesAndOwnsSpecsAndSessions`, `TestStartValidatesOwnsAndCachesExactSpec`, `TestMemoryClonesInputsAndOutputs` |
| JSON schema | FR-TERM-05 | `TestSessionJSONSchema`, `TestSessionStateAndExitJSONRoundTrip` |
| Attachment contract and detach/reconnect | FR-TERM-06 | `TestBackendAttachmentOwnershipDetachAndDone`, `TestBackendCloseUnblocksIOAndReleasesWriter`, `TestCloseRetainsWriterUntilProcessTeardownCompletes`, `TestCloseUnblocksIOButDoneWaitsForSharedRegistryMonitor`, `TestClientExitReleasesWriterWithoutCompletingSessionDone`, `TestCompletedAttachmentOperationsDoNotConsumeDoneExit`, `TestLiTtermReconnectsAcrossBackendInstances`, `Example_reconnectLocalPTY` |
| One exclusive writer | FR-TERM-07 | `TestBackendAttachmentOwnershipDetachAndDone`, `TestWritableAttachmentIsExclusiveAndCloseReleasesItSynchronously` |
| PTY start | FR-TERM-08 | `TestBackendStartsInteractivePTYAndReportsExit`, `TestBackendValidatesAndOwnsSpecsAndSessions`, `TestBackendRejectsConcurrentDuplicateStarts` |
| Independent output and slow readers | FR-TERM-09 | `TestBackendFansOutIndependentOutput`, `TestBackendSlowReaderDoesNotStallOrSilentlyLoseOutput`, `TestBackendConcurrentCloseBroadcastAndExit` |
| PTY states, exits and listing | FR-TERM-10 | `TestBackendStartsInteractivePTYAndReportsExit`, `TestBackendNormalizesExitSignalsAndKillIsIdempotent`, `TestBackendListIsSortedAndReturnsDeepCopies` |
| PTY signals and kill | FR-TERM-11 | `TestBackendSignalsTheWholeProcessGroup`, `TestBackendNormalizesExitSignalsAndKillIsIdempotent` |
| LiTterm options | FR-TERM-12 | `TestNewValidatesOptionsAndAppliesFallbacks` |
| LiTterm command line | FR-TERM-13 | `TestListParsesStableJSONAndStartUsesDetachedFlag`, `TestAttachUsesExactFlagsAndTransparentlyBridgesStreams`, `TestAttachUsesRegistryThenFallbackCommandAndReadOnlyMode`, `TestDefaultRunnerUsesScopedEnvironment`, `TestStartValidatesOwnsAndCachesExactSpec` |
| Strict registry parsing | FR-TERM-14 | `TestListStrictlyValidatesRegistryAndBoundsOutput`, `TestListRequiresExactlyOneCanonicalRegistryField`, `TestListRegistryErrorsDoNotExposeRawValues`, `TestListAcceptsRegistryAtOutputLimit` |
| LiTterm session mapping | FR-TERM-15 | `TestListSortsMapsAndOwnsExternalRegistry`, `TestStartValidatesOwnsAndCachesExactSpec`, `TestLiTtermReconnectsAcrossBackendInstances` |
| LiTterm kill and registry monitoring | FR-TERM-16 | `TestKillConfirmsAbsenceIsIdempotentAndCompletesSubscribers`, `TestKillInitialAbsenceDoesNotCompleteAttachmentAddedDuringLookup`, `TestKillConfirmedAbsenceDoesNotCompleteAttachmentAddedDuringLookup`, `TestRegistryAbsenceDoesNotCompleteAttachmentAddedDuringPoll` |
| LiTterm signal and resize support | FR-TERM-17 | `TestInspectSignalContextsAndErrorsAreSafe`, `TestAttachUsesExactFlagsAndTransparentlyBridgesStreams`, `TestAttachUsesRegistryThenFallbackCommandAndReadOnlyMode` |
| Redacted command errors | FR-TERM-18 | `TestCommandFailuresAreRedactedAcrossOperations`, `TestInspectSignalContextsAndErrorsAreSafe` |
| Store contract | FR-TERM-19 | `TestMemoryCompareAndSwapCreatesAndUpdates`, `TestMemoryCompareAndSwapRejectsConflicts`, `TestMemoryCompareAndSwapRejectsVersionOverflow`, `TestMemoryInvalidUpdatePreservesStoredSession`, `TestMemoryReturnsNotFoundForMissingSession`, `TestMemoryListFiltersAndSortsBySessionID`, `TestMemoryClonesInputsAndOutputs` |
| Memory store concurrency and context | FR-TERM-20 | `TestMemoryConcurrentCreateHasOneWinner`, `TestMemoryConcurrentUpdateHasOneWinner`, `TestMemoryChecksCanceledContextBeforeLocking`, `TestMemoryChecksCanceledContextInsideLocks` |
| Start plan | FR-TERM-21 | `TestNewPlanBuildsExactStartTransaction`, `TestStartPlanRollsBackBackendOnlyAfterSuccessfulStart`, `TestNewPlanRejectsMissingHooks` |
| Durable start | FR-TERM-22 | `TestStartPersistsFiniteLifecycleTransaction`, `TestManagedPTYOutlivesStart`, `TestStartFailurePersistsSanitizedFailedState`, `TestStartLifecycleMetadataSanitizesHookErrors`, `TestStartRollsBackAfterAmbiguousRunningPersistence`, `TestStartAdoptsMatchingProcessAfterPostCreateError`, `TestStartRollsBackWhenPostCreateInspectionRemainsAmbiguous`, `TestStartRejectsExistingBackendSessionWithDifferentFullSpec` |
| Attachment generations | FR-TERM-23 | `TestAttachCloseUsesGenerationToProtectNewerAttachment`, `TestAttachAdoptsDurableGenerationAfterCommitThenError`, `TestResizeLeaseFencesConcurrentAttachAcrossManagers` |
| Fenced resize | FR-TERM-24 | `TestResizePersistsOnlyTheCurrentAttachmentGeneration`, `TestResizeLeaseFencesConcurrentAttachAcrossManagers` |
| Exit observation and persistence | FR-TERM-25 | `TestAttachmentForwardsAndPersistsProcessExit`, `TestAttachmentDeliversExitWithoutWaitingForDurableStore`, `TestAttachmentReportsSuccessfulExitPersistence`, `TestAttachmentBoundsAndReportsBlockedExitPersistence` |
| Durable kill | FR-TERM-26 | `TestKillPersistsStoppingBeforeBackendEffectAndExitedAfterAbsence`, `TestKillPersistsRetainedBackendExitSnapshot`, `TestKillAttestsRetainedBackendAfterResize` |
| Recovery | FR-TERM-27 | `TestRecoverMarksMissingRunningSessionFailed`, `TestRecoverDoesNotOverwriteConcurrentStoppingTransition`, `TestRecoverResumesStartingAndStoppingSessions`, `TestRecoverRejectsDifferentLiveIncarnationWithoutAdoption`, `TestRecoverPersistsRetainedBackendExitSnapshot`, `TestRecoverAttestsLiveBackendAfterResize`, `TestRecoverClearsInterruptedResizeLease`, `TestRecoverDoesNotClearActiveResizeLeaseAcrossManagers`, `TestRecoverSkipsTerminalSessionsBeforeResizeOwnership`, `TestRecoverMarksSessionWithUnavailableBackendFailed` |
| Handoff export | FR-TERM-28 | `TestHandoffRoundTripPreservesReconnectableSession`, `TestHandoffHonorsCancellationAndDoesNotLeakAmbientEnvironment` |
| Handoff adoption | FR-TERM-29 | `TestHandoffRoundTripPreservesReconnectableSession`, `TestHandoffRejectsTamperedSession`, `TestHandoffRejectsIncompatibleEnvelopeAndSession` |
| Byte bridge | FR-TERM-30 | `TestBridgeForwardsBothDirectionsAndReturnsOnDisconnect`, `TestBridgeCancellationIsCleanAndClosesEachPeerOnce`, `TestBridgeAlreadyCanceledContextIsClean`, `TestBridgeReturnsCopyErrorAndUnblocksSibling` |
| Ended contexts cause no side effects | FR-TERM-31 | `TestBackendHonorsCanceledContextsBeforeSideEffects`, `TestInspectSignalContextsAndErrorsAreSafe`, `TestRecoverHonorsCancellationBeforeMutation`, `TestMemoryChecksCanceledContextBeforeLocking`, `TestHandoffHonorsCancellationAndDoesNotLeakAmbientEnvironment` |

## 8. Source references

- [`github.com/creack/pty`](https://github.com/creack/pty): PTY allocation
  and window-size control.
- [`github.com/justusperillieux/lifecycle`](https://github.com/justusperillieux/lifecycle):
  the restartable engine behind the start transaction, run ownership for
  resizes, and the `handoff` artifact format.
- LiTterm: the external session tool whose command line and registry the
  `litterm` package adapts (FR-TERM-13 and FR-TERM-14 state the contract
  relied on).

## 9. Open questions

- Q1 Resolved by ADR-0002: the handoff media type is
  `application/vnd.justusperillieux.terminal-session+json`.
- Q2 `session.NewManager`'s validation of its options (non-nil stores, at
  least one backend, unique non-empty backend names, non-negative
  `ExitPersistenceTimeout`) has no dedicated test.
- Q3 There is no public conformance suite for `Backend` or `Store`
  implementations; whether to extract one from the package tests is open.
- Q4 The design decisions behind the backend contract, the durable state
  machine and the handoff format are not yet recorded as ADRs.
