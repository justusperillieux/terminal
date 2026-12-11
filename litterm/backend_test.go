package litterm_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	terminal "github.com/justusperillieux/terminal"
	"github.com/justusperillieux/terminal/litterm"
)

const (
	commandOutputLimit = 4 * 1024 * 1024
	testTimeout        = 3 * time.Second
)

var _ terminal.Backend = (*litterm.Backend)(nil)

type registryRecord struct {
	Name    string `json:"name"`
	PID     int    `json:"pid"`
	Epoch   int64  `json:"epoch"`
	CWD     string `json:"cwd"`
	Command string `json:"command"`
}

type runResponse struct {
	output []byte
	err    error
}

type runCall struct {
	invocation litterm.Invocation
	maxOutput  int64
}

type fakeRunner struct {
	mu sync.Mutex

	runResponses []runResponse
	runDefault   runResponse
	runHook      func(litterm.Invocation, int64) ([]byte, error)
	runCalls     []runCall

	processes []litterm.Process
	startErr  error
	starts    []litterm.Invocation
}

func (runner *fakeRunner) Run(ctx context.Context, invocation litterm.Invocation, maxOutput int64) ([]byte, error) {
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	owned := cloneInvocation(invocation)
	runner.mu.Lock()
	runner.runCalls = append(runner.runCalls, runCall{invocation: owned, maxOutput: maxOutput})
	hook := runner.runHook
	response := runner.runDefault
	if len(runner.runResponses) > 0 {
		response = runner.runResponses[0]
		runner.runResponses = runner.runResponses[1:]
	}
	runner.mu.Unlock()
	if hook != nil {
		return hook(cloneInvocation(owned), maxOutput)
	}
	return bytes.Clone(response.output), response.err
}

func (runner *fakeRunner) Start(ctx context.Context, invocation litterm.Invocation) (litterm.Process, error) {
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	runner.mu.Lock()
	defer runner.mu.Unlock()
	runner.starts = append(runner.starts, cloneInvocation(invocation))
	if runner.startErr != nil {
		return nil, runner.startErr
	}
	if len(runner.processes) == 0 {
		return nil, errors.New("fake runner: no process")
	}
	process := runner.processes[0]
	runner.processes = runner.processes[1:]
	return process, nil
}

func (runner *fakeRunner) calls() ([]runCall, []litterm.Invocation) {
	runner.mu.Lock()
	defer runner.mu.Unlock()
	runs := make([]runCall, len(runner.runCalls))
	for index, call := range runner.runCalls {
		runs[index] = runCall{invocation: cloneInvocation(call.invocation), maxOutput: call.maxOutput}
	}
	starts := make([]litterm.Invocation, len(runner.starts))
	for index, invocation := range runner.starts {
		starts[index] = cloneInvocation(invocation)
	}
	return runs, starts
}

func (runner *fakeRunner) setDefault(output []byte, err error) {
	runner.mu.Lock()
	runner.runDefault = runResponse{output: bytes.Clone(output), err: err}
	runner.mu.Unlock()
}

type fakeProcess struct {
	stdinReader  *io.PipeReader
	stdinWriter  *io.PipeWriter
	stdoutReader *io.PipeReader
	stdoutWriter *io.PipeWriter

	waitOnce  sync.Once
	wait      chan error
	closeOnce sync.Once
	closes    atomic.Int32
}

type earlyCleanupProcess struct {
	*fakeProcess
	missingStdin  bool
	missingStdout bool
	waits         atomic.Int32
}

func newEarlyCleanupProcess(missingStdin, missingStdout bool) *earlyCleanupProcess {
	return &earlyCleanupProcess{
		fakeProcess:   newFakeProcess(),
		missingStdin:  missingStdin,
		missingStdout: missingStdout,
	}
}

func (process *earlyCleanupProcess) Stdin() io.WriteCloser {
	if process.missingStdin {
		return nil
	}
	return process.fakeProcess.Stdin()
}

func (process *earlyCleanupProcess) Stdout() io.ReadCloser {
	if process.missingStdout {
		return nil
	}
	return process.fakeProcess.Stdout()
}

func (process *earlyCleanupProcess) Wait() error {
	process.waits.Add(1)
	return process.fakeProcess.Wait()
}

type cancelAfterStartRunner struct {
	*fakeRunner
	cancel context.CancelFunc
}

func (runner *cancelAfterStartRunner) Start(ctx context.Context, invocation litterm.Invocation) (litterm.Process, error) {
	process, err := runner.fakeRunner.Start(ctx, invocation)
	runner.cancel()
	return process, err
}

type closeWaitInterlockProcess struct {
	waitCalled  chan struct{}
	closeCalled chan struct{}
	forceClose  chan struct{}
	waitOnce    sync.Once
	closeOnce   sync.Once
	waits       atomic.Int32
	closes      atomic.Int32
}

func newCloseWaitInterlockProcess() *closeWaitInterlockProcess {
	return &closeWaitInterlockProcess{
		waitCalled:  make(chan struct{}),
		closeCalled: make(chan struct{}),
		forceClose:  make(chan struct{}),
	}
}

func (*closeWaitInterlockProcess) Stdin() io.WriteCloser {
	return nil
}

func (*closeWaitInterlockProcess) Stdout() io.ReadCloser {
	return io.NopCloser(strings.NewReader(""))
}

func (process *closeWaitInterlockProcess) Wait() error {
	process.waits.Add(1)
	process.waitOnce.Do(func() { close(process.waitCalled) })
	<-process.closeCalled
	return nil
}

func (process *closeWaitInterlockProcess) Close() error {
	process.closes.Add(1)
	process.closeOnce.Do(func() { close(process.closeCalled) })
	select {
	case <-process.waitCalled:
	case <-process.forceClose:
	}
	return nil
}

func newFakeProcess() *fakeProcess {
	stdinReader, stdinWriter := io.Pipe()
	stdoutReader, stdoutWriter := io.Pipe()
	return &fakeProcess{
		stdinReader:  stdinReader,
		stdinWriter:  stdinWriter,
		stdoutReader: stdoutReader,
		stdoutWriter: stdoutWriter,
		wait:         make(chan error, 1),
	}
}

func (process *fakeProcess) Stdin() io.WriteCloser {
	return process.stdinWriter
}

func (process *fakeProcess) Stdout() io.ReadCloser {
	return process.stdoutReader
}

func (process *fakeProcess) Wait() error {
	return <-process.wait
}

func (process *fakeProcess) Close() error {
	process.closeOnce.Do(func() {
		process.closes.Add(1)
		_ = process.stdinWriter.CloseWithError(terminal.ErrDetached)
		_ = process.stdinReader.CloseWithError(terminal.ErrDetached)
		_ = process.stdoutWriter.CloseWithError(terminal.ErrDetached)
		_ = process.stdoutReader.CloseWithError(terminal.ErrDetached)
		process.finish(terminal.ErrDetached)
	})
	return nil
}

func (process *fakeProcess) finish(err error) {
	process.waitOnce.Do(func() {
		_ = process.stdoutWriter.Close()
		process.wait <- err
		close(process.wait)
	})
}

func (process *fakeProcess) writeOutput(data []byte) error {
	_, err := process.stdoutWriter.Write(data)
	return err
}

func (process *fakeProcess) readInput(size int) ([]byte, error) {
	data := make([]byte, size)
	count, err := io.ReadFull(process.stdinReader, data)
	return data[:count], err
}

type resizableProcess struct {
	*fakeProcess
	mu        sync.Mutex
	sizes     []terminal.Size
	resizeErr error
}

type blockingWriteCloser struct {
	started   chan struct{}
	detached  chan struct{}
	startOnce sync.Once
	closeOnce sync.Once
}

func newBlockingWriteCloser() *blockingWriteCloser {
	return &blockingWriteCloser{started: make(chan struct{}), detached: make(chan struct{})}
}

func (writer *blockingWriteCloser) Write(_ []byte) (int, error) {
	writer.startOnce.Do(func() { close(writer.started) })
	<-writer.detached
	return 0, terminal.ErrDetached
}

func (writer *blockingWriteCloser) Close() error {
	writer.closeOnce.Do(func() { close(writer.detached) })
	return nil
}

type blockingCloseProcess struct {
	*resizableProcess
	stdin        *blockingWriteCloser
	closeStarted chan struct{}
	releaseClose chan struct{}
	closeErr     error
}

func newBlockingCloseProcess(closeErr error) *blockingCloseProcess {
	return &blockingCloseProcess{
		resizableProcess: &resizableProcess{fakeProcess: newFakeProcess()},
		stdin:            newBlockingWriteCloser(),
		closeStarted:     make(chan struct{}),
		releaseClose:     make(chan struct{}),
		closeErr:         closeErr,
	}
}

func (process *blockingCloseProcess) Stdin() io.WriteCloser {
	return process.stdin
}

func (process *blockingCloseProcess) Close() error {
	_ = process.stdin.Close()
	_ = process.fakeProcess.Close()
	close(process.closeStarted)
	<-process.releaseClose
	return process.closeErr
}

func (process *resizableProcess) Resize(ctx context.Context, size terminal.Size) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}
	process.mu.Lock()
	process.sizes = append(process.sizes, size)
	process.mu.Unlock()
	return process.resizeErr
}

func (process *resizableProcess) recordedSizes() []terminal.Size {
	process.mu.Lock()
	defer process.mu.Unlock()
	return slices.Clone(process.sizes)
}

type fakeClock struct {
	mu        sync.Mutex
	now       time.Time
	waiters   []chan time.Time
	durations []time.Duration
	added     chan struct{}
}

func newFakeClock() *fakeClock {
	return &fakeClock{
		now:   time.Date(2026, time.July, 17, 10, 0, 0, 0, time.FixedZone("west", -7*60*60)),
		added: make(chan struct{}, 32),
	}
}

func (clock *fakeClock) Now() time.Time {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	return clock.now
}

func (clock *fakeClock) After(duration time.Duration) <-chan time.Time {
	waiter := make(chan time.Time, 1)
	clock.mu.Lock()
	clock.waiters = append(clock.waiters, waiter)
	clock.durations = append(clock.durations, duration)
	clock.mu.Unlock()
	select {
	case clock.added <- struct{}{}:
	default:
	}
	return waiter
}

func (clock *fakeClock) waitForTimers(t *testing.T, count int) {
	t.Helper()
	deadline := time.NewTimer(testTimeout)
	defer deadline.Stop()
	for {
		clock.mu.Lock()
		got := len(clock.waiters)
		clock.mu.Unlock()
		if got >= count {
			return
		}
		select {
		case <-clock.added:
		case <-deadline.C:
			t.Fatalf("clock received %d timers, want at least %d", got, count)
		}
	}
}

func (clock *fakeClock) fireNext(t *testing.T) {
	t.Helper()
	clock.mu.Lock()
	if len(clock.waiters) == 0 {
		clock.mu.Unlock()
		t.Fatal("clock has no pending timer")
	}
	waiter := clock.waiters[0]
	duration := clock.durations[0]
	clock.waiters = clock.waiters[1:]
	clock.durations = clock.durations[1:]
	clock.now = clock.now.Add(duration)
	now := clock.now
	clock.mu.Unlock()
	waiter <- now
}

func (clock *fakeClock) timerCount() int {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	return len(clock.waiters)
}

func TestListParsesStableJSONAndStartUsesDetachedFlag(t *testing.T) {
	runner := &fakeRunner{runResponses: []runResponse{
		{output: []byte(`[{"name":"term-1","pid":42,"epoch":100,"cwd":"/tmp","command":"bash"}]`)},
		{},
		{output: []byte(`[{"name":"term-2","pid":43,"epoch":101,"cwd":"/tmp","command":"bash"}]`)},
	}}
	backend, err := litterm.New(litterm.Options{
		Binary:    "/usr/local/bin/litterm",
		SocketDir: "/run/litterm",
		Runner:    runner,
	})
	if err != nil {
		t.Fatal(err)
	}
	items, err := backend.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].ID != "term-1" || items[0].PID != 42 {
		t.Fatalf("items=%#v", items)
	}
	if items[0].UpdatedAt != time.Unix(100, 0).UTC() {
		t.Fatalf("UpdatedAt = %v", items[0].UpdatedAt)
	}

	spec := testSpec("term-2")
	session, err := backend.Start(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	if session.ID != spec.ID || session.PID != 43 || session.State != terminal.StateDetached {
		t.Fatalf("session=%#v", session)
	}
	runs, _ := runner.calls()
	last := runs[len(runs)-2]
	if !slices.Equal(last.invocation.Args, []string{"-n", "term-2", "/bin/bash", "--norc"}) {
		t.Fatalf("args=%q", last.invocation.Args)
	}
	assertInvocation(t, last.invocation, "/usr/local/bin/litterm", "/tmp", "/run/litterm", "/bin/bash")
	if last.maxOutput != commandOutputLimit {
		t.Fatalf("max output = %d", last.maxOutput)
	}
}

func TestNewValidatesOptionsAndAppliesFallbacks(t *testing.T) {
	tests := []struct {
		name    string
		options litterm.Options
	}{
		{name: "relative binary", options: litterm.Options{Binary: "litterm", SocketDir: "/run/litterm", Runner: &fakeRunner{}}},
		{name: "relative socket dir", options: litterm.Options{Binary: "/bin/litterm", SocketDir: "run/litterm", Runner: &fakeRunner{}}},
		{name: "binary NUL", options: litterm.Options{Binary: "/bin/litterm\x00bad", SocketDir: "/run/litterm", Runner: &fakeRunner{}}},
		{name: "owner NUL", options: litterm.Options{Binary: "/bin/litterm", SocketDir: "/run/litterm", Owner: "bad\x00owner", Runner: &fakeRunner{}}},
		{name: "relative fallback command", options: litterm.Options{Binary: "/bin/litterm", SocketDir: "/run/litterm", Command: "sh", Runner: &fakeRunner{}}},
		{name: "relative fallback directory", options: litterm.Options{Binary: "/bin/litterm", SocketDir: "/run/litterm", Directory: "tmp", Runner: &fakeRunner{}}},
		{name: "invalid fallback size", options: litterm.Options{Binary: "/bin/litterm", SocketDir: "/run/litterm", Size: terminal.Size{Rows: 1}, Runner: &fakeRunner{}}},
		{name: "negative poll interval", options: litterm.Options{Binary: "/bin/litterm", SocketDir: "/run/litterm", PollInterval: -time.Second, Runner: &fakeRunner{}}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := litterm.New(test.options); !errors.Is(err, terminal.ErrInvalidSpec) {
				t.Fatalf("New() error = %v, want ErrInvalidSpec", err)
			}
		})
	}

	var typedNil *fakeRunner
	if _, err := litterm.New(litterm.Options{Binary: "/bin/litterm", SocketDir: "/run/litterm", Runner: typedNil}); !errors.Is(err, terminal.ErrInvalidSpec) {
		t.Fatalf("typed-nil runner error = %v", err)
	}

	runner := &fakeRunner{runDefault: runResponse{output: mustRegistry(t, registryRecord{
		Name: "external", PID: 7, Epoch: 200, CWD: "", Command: "git status",
	})}}
	backend, err := litterm.New(litterm.Options{Binary: "/bin/litterm", SocketDir: "/run/litterm", Runner: runner})
	if err != nil {
		t.Fatal(err)
	}
	sessions, err := backend.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := terminal.Spec{
		ID: "external", Owner: "litterm", Backend: "litterm", Command: "/bin/sh", Directory: "/",
		Size: terminal.Size{Rows: 24, Columns: 80},
	}
	if len(sessions) != 1 || !reflect.DeepEqual(sessions[0].Spec, want) {
		t.Fatalf("fallback session = %#v, want spec %#v", sessions, want)
	}
	if err := sessions[0].Validate(); err != nil {
		t.Fatalf("fallback session invalid: %v", err)
	}
}

func TestListStrictlyValidatesRegistryAndBoundsOutput(t *testing.T) {
	tests := []struct {
		name   string
		output []byte
	}{
		{name: "unknown field", output: []byte(`[{"name":"term","pid":1,"epoch":1,"cwd":"/","command":"/bin/sh","extra":true}]`)},
		{name: "missing name", output: []byte(`[{"pid":1,"epoch":1,"cwd":"/","command":"/bin/sh"}]`)},
		{name: "unsafe name", output: mustRegistry(t, registryRecord{Name: "../term", PID: 1, Epoch: 1, CWD: "/", Command: "/bin/sh"})},
		{name: "zero pid", output: mustRegistry(t, registryRecord{Name: "term", PID: 0, Epoch: 1, CWD: "/", Command: "/bin/sh"})},
		{name: "negative epoch", output: mustRegistry(t, registryRecord{Name: "term", PID: 1, Epoch: -1, CWD: "/", Command: "/bin/sh"})},
		{name: "NUL cwd", output: mustRegistry(t, registryRecord{Name: "term", PID: 1, Epoch: 1, CWD: "/tmp\x00bad", Command: "/bin/sh"})},
		{name: "NUL command", output: mustRegistry(t, registryRecord{Name: "term", PID: 1, Epoch: 1, CWD: "/tmp", Command: "bad\x00command"})},
		{name: "null instead of array", output: []byte(`null`)},
		{name: "duplicate name", output: mustRegistry(t,
			registryRecord{Name: "term", PID: 1, Epoch: 1, CWD: "/", Command: "/bin/sh"},
			registryRecord{Name: "term", PID: 2, Epoch: 2, CWD: "/", Command: "/bin/sh"},
		)},
		{name: "invalid UTF-8", output: append([]byte(`[{"name":"term","pid":1,"epoch":1,"cwd":"/","command":"`), []byte{0xff, '"', '}', ']'}...)},
		{name: "trailing value", output: []byte(`[] {}`)},
		{name: "over limit", output: bytes.Repeat([]byte{'x'}, commandOutputLimit+1)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			runner := &fakeRunner{runDefault: runResponse{output: test.output}}
			backend := newBackend(t, runner, nil)
			if _, err := backend.List(context.Background()); !errors.Is(err, terminal.ErrInvalidSpec) {
				t.Fatalf("List() error = %v, want ErrInvalidSpec", err)
			}
			runs, _ := runner.calls()
			if len(runs) != 1 || runs[0].maxOutput != commandOutputLimit {
				t.Fatalf("run calls = %#v", runs)
			}
		})
	}
}

func TestListRequiresExactlyOneCanonicalRegistryField(t *testing.T) {
	fields := []struct {
		name      string
		value     string
		wrongType string
	}{
		{name: "name", value: `"term"`, wrongType: `7`},
		{name: "pid", value: `1`, wrongType: `"1"`},
		{name: "epoch", value: `1`, wrongType: `"1"`},
		{name: "cwd", value: `"/"`, wrongType: `7`},
		{name: "command", value: `"/bin/sh"`, wrongType: `false`},
	}
	object := func(fieldParts []string) []byte {
		return []byte(`[{` + strings.Join(fieldParts, ",") + `}]`)
	}
	canonical := make([]string, len(fields))
	for index, field := range fields {
		canonical[index] = `"` + field.name + `":` + field.value
	}
	assertInvalid := func(t *testing.T, output []byte) {
		t.Helper()
		runner := &fakeRunner{runDefault: runResponse{output: output}}
		backend := newBackend(t, runner, nil)
		if _, err := backend.List(context.Background()); !errors.Is(err, terminal.ErrInvalidSpec) {
			t.Fatalf("List() error = %v, want ErrInvalidSpec", err)
		}
	}

	for index, field := range fields {
		t.Run("missing "+field.name, func(t *testing.T) {
			parts := append(slices.Clone(canonical[:index]), canonical[index+1:]...)
			assertInvalid(t, object(parts))
		})
		t.Run("duplicate "+field.name, func(t *testing.T) {
			parts := append(slices.Clone(canonical), canonical[index])
			assertInvalid(t, object(parts))
		})
		t.Run("wrong case "+field.name, func(t *testing.T) {
			parts := slices.Clone(canonical)
			parts[index] = `"` + strings.ToUpper(field.name) + `":` + field.value
			assertInvalid(t, object(parts))
		})
		t.Run("null "+field.name, func(t *testing.T) {
			parts := slices.Clone(canonical)
			parts[index] = `"` + field.name + `":null`
			assertInvalid(t, object(parts))
		})
		t.Run("wrong type "+field.name, func(t *testing.T) {
			parts := slices.Clone(canonical)
			parts[index] = `"` + field.name + `":` + field.wrongType
			assertInvalid(t, object(parts))
		})
	}

	canonicalArray := object(canonical)
	for name, output := range map[string][]byte{
		"top-level object": canonicalArray[1 : len(canonicalArray)-1],
		"null element":     []byte(`[null]`),
		"scalar element":   []byte(`[1]`),
		"array element":    []byte(`[[]]`),
	} {
		t.Run(name, func(t *testing.T) { assertInvalid(t, output) })
	}
}

func TestListRegistryErrorsDoNotExposeRawValues(t *testing.T) {
	const secret = "registry-secret-value"
	runner := &fakeRunner{runDefault: runResponse{output: []byte(
		`[{"name":"../` + secret + `","pid":1,"epoch":1,"cwd":"/","command":"/bin/sh"}]`,
	)}}
	backend := newBackend(t, runner, nil)
	_, err := backend.List(context.Background())
	if !errors.Is(err, terminal.ErrInvalidSpec) {
		t.Fatalf("List() error = %v, want ErrInvalidSpec", err)
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("List() error exposed registry value: %v", err)
	}
}

func TestListAcceptsRegistryAtOutputLimit(t *testing.T) {
	output := append([]byte(`[]`), bytes.Repeat([]byte{' '}, commandOutputLimit-2)...)
	runner := &fakeRunner{runDefault: runResponse{output: output}}
	backend := newBackend(t, runner, nil)
	sessions, err := backend.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 0 {
		t.Fatalf("sessions = %#v", sessions)
	}
}

func TestListSortsMapsAndOwnsExternalRegistry(t *testing.T) {
	output := mustRegistry(t,
		registryRecord{Name: "zeta", PID: 3, Epoch: 300, CWD: "/z", Command: "/usr/bin/zsh"},
		registryRecord{Name: "alpha", PID: 2, Epoch: 100, CWD: "relative", Command: "git status"},
	)
	runner := &fakeRunner{runDefault: runResponse{output: output}}
	backend, err := litterm.New(litterm.Options{
		Binary: "/bin/litterm", SocketDir: "/run/litterm", Runner: runner,
		Owner: "fallback-owner", Command: "/bin/fallback", Directory: "/fallback", Size: terminal.Size{Rows: 40, Columns: 120},
	})
	if err != nil {
		t.Fatal(err)
	}
	sessions, err := backend.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := []terminal.SessionID{sessions[0].ID, sessions[1].ID}; !slices.Equal(got, []terminal.SessionID{"alpha", "zeta"}) {
		t.Fatalf("order = %q", got)
	}
	if sessions[0].Spec.Command != "/bin/fallback" || sessions[0].Spec.Directory != "/fallback" {
		t.Fatalf("unrepresentable fields did not use fallbacks: %#v", sessions[0].Spec)
	}
	if sessions[1].Spec.Command != "/usr/bin/zsh" || sessions[1].Spec.Directory != "/z" {
		t.Fatalf("representable fields did not use registry: %#v", sessions[1].Spec)
	}
	for _, session := range sessions {
		if session.State != terminal.StateDetached || session.Locator != string(session.ID) {
			t.Fatalf("unexpected external session: %#v", session)
		}
		if err := session.Validate(); err != nil {
			t.Fatalf("invalid external session: %v (%#v)", err, session)
		}
	}
	sessions[0].Spec.Args = []string{"changed"}
	sessions[0].Spec.Env = map[string]string{"CHANGED": "1"}
	again, err := backend.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(again[0].Spec.Args) != 0 || len(again[0].Spec.Env) != 0 {
		t.Fatalf("List aliases prior result: %#v", again[0].Spec)
	}
}

func TestStartValidatesOwnsAndCachesExactSpec(t *testing.T) {
	spec := testSpec("owned")
	runner := &fakeRunner{runDefault: runResponse{output: mustRegistry(t, registryRecord{
		Name: "owned", PID: 91, Epoch: 500, CWD: "/reported", Command: "last typed command",
	})}}
	backend := newBackend(t, runner, nil)
	session, err := backend.Start(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	if session.Spec.ID != spec.ID || !slices.Equal(session.Spec.Args, spec.Args) || session.Spec.Env["TERM_TEST"] != "original" {
		t.Fatalf("Start did not preserve exact spec: %#v", session.Spec)
	}
	if err := session.Validate(); err != nil {
		t.Fatalf("started session invalid: %v", err)
	}
	spec.Args[0] = "changed"
	spec.Env["TERM_TEST"] = "changed"
	inspected, err := backend.Inspect(context.Background(), "owned")
	if err != nil {
		t.Fatal(err)
	}
	if inspected.Spec.Args[0] != "--norc" || inspected.Spec.Env["TERM_TEST"] != "original" {
		t.Fatalf("cached spec aliases caller: %#v", inspected.Spec)
	}
	runs, _ := runner.calls()
	create := runs[0].invocation
	if !slices.Equal(create.Args, []string{"-n", "owned", "/bin/bash", "--norc"}) {
		t.Fatalf("create args = %q", create.Args)
	}
	if create.Env["TERM_TEST"] != "original" || create.Env["LITTERM_SOCKET_DIR"] != "/run/litterm" || create.Env["LITTERM_CMD"] != "/bin/bash" {
		t.Fatalf("create env = %#v", create.Env)
	}

	invalid := testSpec("bad-backend")
	invalid.Backend = "pty"
	if _, err := backend.Start(context.Background(), invalid); !errors.Is(err, terminal.ErrInvalidSpec) {
		t.Fatalf("wrong backend error = %v", err)
	}
	missingRunner := &fakeRunner{runDefault: runResponse{output: []byte(`[]`)}}
	missingBackend := newBackend(t, missingRunner, nil)
	if _, err := missingBackend.Start(context.Background(), testSpec("missing")); !errors.Is(err, terminal.ErrNotFound) {
		t.Fatalf("unverified start error = %v, want ErrNotFound", err)
	}
}

func TestAttachUsesExactFlagsAndTransparentlyBridgesStreams(t *testing.T) {
	clock := newFakeClock()
	process := &resizableProcess{fakeProcess: newFakeProcess()}
	runner := &fakeRunner{
		runDefault: runResponse{output: mustRegistry(t, registryRecord{Name: "attached", PID: 12, Epoch: 1, CWD: "/tmp", Command: "/bin/other"})},
		processes:  []litterm.Process{process},
	}
	backend := newBackend(t, runner, clock)
	if _, err := backend.Start(context.Background(), testSpec("attached")); err != nil {
		t.Fatal(err)
	}
	attachment, err := backend.Attach(context.Background(), "attached", false)
	if err != nil {
		t.Fatal(err)
	}
	_, starts := runner.calls()
	if len(starts) != 1 || !slices.Equal(starts[0].Args, []string{"-A", "-E", "attached", "/bin/bash"}) {
		t.Fatalf("attach invocations = %#v", starts)
	}
	assertInvocation(t, starts[0], "/bin/litterm", "/tmp", "/run/litterm", "/bin/bash")
	if starts[0].Env["TERM_TEST"] != "original" {
		t.Fatalf("attach omitted cached environment: %#v", starts[0].Env)
	}

	output := []byte{0, 1, 2, 0xff, '\n'}
	writeFinished := make(chan error, 1)
	go func() { writeFinished <- process.writeOutput(output) }()
	got := make([]byte, len(output))
	if _, err := io.ReadFull(attachment, got); err != nil {
		t.Fatal(err)
	}
	if err := <-writeFinished; err != nil || !bytes.Equal(got, output) {
		t.Fatalf("transparent output = %v, write error = %v", got, err)
	}

	input := []byte{0xfe, 0, 3, '\n'}
	readFinished := make(chan struct {
		data []byte
		err  error
	}, 1)
	go func() {
		data, readErr := process.readInput(len(input))
		readFinished <- struct {
			data []byte
			err  error
		}{data: data, err: readErr}
	}()
	if _, err := attachment.Write(input); err != nil {
		t.Fatal(err)
	}
	read := <-readFinished
	if read.err != nil || !bytes.Equal(read.data, input) {
		t.Fatalf("transparent input = %v, read error = %v", read.data, read.err)
	}

	size := terminal.Size{Rows: 50, Columns: 160}
	if err := attachment.Resize(context.Background(), size); err != nil {
		t.Fatal(err)
	}
	if gotSizes := process.recordedSizes(); !slices.Equal(gotSizes, []terminal.Size{size}) {
		t.Fatalf("resize calls = %#v", gotSizes)
	}
	finishAttachmentSession(t, runner, clock, attachment)
}

func TestAttachReapsStartedProcessDuringEarlyCleanup(t *testing.T) {
	tests := []struct {
		name          string
		missingStdin  bool
		missingStdout bool
		cancel        bool
		wantErr       error
	}{
		{name: "missing stdin", missingStdin: true, wantErr: terminal.ErrInvalidSpec},
		{name: "missing stdout", missingStdout: true, wantErr: terminal.ErrInvalidSpec},
		{name: "canceled after start", cancel: true, wantErr: context.Canceled},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			process := newEarlyCleanupProcess(test.missingStdin, test.missingStdout)
			record := mustRegistry(t, registryRecord{Name: "early-cleanup", PID: 12, Epoch: 1, CWD: "/", Command: "/bin/sh"})
			baseRunner := &fakeRunner{runDefault: runResponse{output: record}, processes: []litterm.Process{process}}
			var runner litterm.Runner = baseRunner
			ctx := context.Background()
			if test.cancel {
				cancelCtx, cancel := context.WithCancel(ctx)
				ctx = cancelCtx
				runner = &cancelAfterStartRunner{fakeRunner: baseRunner, cancel: cancel}
			}
			backend := newBackend(t, runner, nil)
			if _, err := backend.Attach(ctx, "early-cleanup", false); !errors.Is(err, test.wantErr) {
				t.Fatalf("Attach error = %v, want %v", err, test.wantErr)
			}
			if got := process.waits.Load(); got != 1 {
				t.Fatalf("Process.Wait calls = %d, want 1", got)
			}
			if got := process.closes.Load(); got != 1 {
				t.Fatalf("Process.Close calls = %d, want 1", got)
			}
		})
	}
}

func TestAttachEarlyCleanupStartsWaitBeforeBlockingClose(t *testing.T) {
	process := newCloseWaitInterlockProcess()
	var forceOnce sync.Once
	forceClose := func() { forceOnce.Do(func() { close(process.forceClose) }) }
	defer forceClose()
	record := mustRegistry(t, registryRecord{Name: "cleanup-order", PID: 12, Epoch: 1, CWD: "/", Command: "/bin/sh"})
	runner := &fakeRunner{runDefault: runResponse{output: record}, processes: []litterm.Process{process}}
	backend := newBackend(t, runner, nil)
	result := make(chan error, 1)
	go func() {
		_, err := backend.Attach(context.Background(), "cleanup-order", false)
		result <- err
	}()
	select {
	case err := <-result:
		if !errors.Is(err, terminal.ErrInvalidSpec) {
			t.Fatalf("Attach error = %v, want ErrInvalidSpec", err)
		}
	case <-time.After(100 * time.Millisecond):
		forceClose()
		t.Fatalf("early cleanup blocked in Close before starting Wait (Attach error after forced close: %v)", <-result)
	}
	if got := process.waits.Load(); got != 1 {
		t.Fatalf("Process.Wait calls = %d, want 1", got)
	}
	if got := process.closes.Load(); got != 1 {
		t.Fatalf("Process.Close calls = %d, want 1", got)
	}
}

func TestCompletedAttachmentOperationsDoNotConsumeDoneExit(t *testing.T) {
	tests := []struct {
		name      string
		operation func(terminal.Attachment) error
	}{
		{
			name: "write",
			operation: func(attachment terminal.Attachment) error {
				_, err := attachment.Write([]byte("after exit"))
				return err
			},
		},
		{
			name: "resize",
			operation: func(attachment terminal.Attachment) error {
				return attachment.Resize(context.Background(), terminal.Size{Rows: 40, Columns: 120})
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			clock := newFakeClock()
			process := &resizableProcess{fakeProcess: newFakeProcess()}
			id := terminal.SessionID("done-" + test.name)
			record := mustRegistry(t, registryRecord{Name: string(id), PID: 12, Epoch: 1, CWD: "/", Command: "/bin/sh"})
			runner := &fakeRunner{runDefault: runResponse{output: record}, processes: []litterm.Process{process}}
			backend := newBackend(t, runner, clock)
			attachment, err := backend.Attach(context.Background(), id, false)
			if err != nil {
				t.Fatal(err)
			}

			runner.setDefault([]byte(`[]`), nil)
			clock.waitForTimers(t, 1)
			clock.fireNext(t)
			waitForBufferedExit(t, attachment.Done())
			if err := test.operation(attachment); !errors.Is(err, terminal.ErrExited) {
				t.Fatalf("operation error = %v, want ErrExited", err)
			}
			exit := receiveExit(t, attachment.Done())
			if exit.Code != -1 || exit.Err != "litterm session no longer registered" {
				t.Fatalf("Done exit = %#v", exit)
			}
			if err := attachment.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestAttachUsesRegistryThenFallbackCommandAndReadOnlyMode(t *testing.T) {
	clock := newFakeClock()
	first := newFakeProcess()
	second := newFakeProcess()
	registry := mustRegistry(t, registryRecord{Name: "external", PID: 5, Epoch: 1, CWD: "/work", Command: "/usr/bin/zsh"})
	runner := &fakeRunner{runDefault: runResponse{output: registry}, processes: []litterm.Process{first, second}}
	backend := newBackend(t, runner, clock)
	readOnly, err := backend.Attach(context.Background(), "external", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := readOnly.Write([]byte("denied")); !errors.Is(err, terminal.ErrUnsupported) {
		t.Fatalf("read-only Write error = %v", err)
	}
	if err := readOnly.Resize(context.Background(), terminal.Size{Rows: 10, Columns: 10}); !errors.Is(err, terminal.ErrUnsupported) {
		t.Fatalf("read-only Resize error = %v", err)
	}

	runner.setDefault(mustRegistry(t, registryRecord{Name: "fallback", PID: 6, Epoch: 1, CWD: "relative", Command: "git status"}), nil)
	fallback, err := backend.Attach(context.Background(), "fallback", false)
	if err != nil {
		t.Fatal(err)
	}
	_, starts := runner.calls()
	if !slices.Equal(starts[0].Args, []string{"-A", "-E", "-r", "external", "/usr/bin/zsh"}) {
		t.Fatalf("read-only args = %q", starts[0].Args)
	}
	if starts[0].Directory != "/work" {
		t.Fatalf("registry directory = %q", starts[0].Directory)
	}
	if !slices.Equal(starts[1].Args, []string{"-A", "-E", "fallback", "/bin/sh"}) || starts[1].Directory != "/" {
		t.Fatalf("fallback invocation = %#v", starts[1])
	}
	if err := fallback.Resize(context.Background(), terminal.Size{Rows: 10, Columns: 10}); !errors.Is(err, terminal.ErrUnsupported) {
		t.Fatalf("non-resizable process error = %v", err)
	}

	runner.setDefault([]byte(`[]`), nil)
	clock.waitForTimers(t, 2)
	clock.fireNext(t)
	clock.fireNext(t)
	receiveExit(t, readOnly.Done())
	receiveExit(t, fallback.Done())
	_ = readOnly.Close()
	_ = fallback.Close()
}

func TestWritableAttachmentIsExclusiveAndCloseReleasesItSynchronously(t *testing.T) {
	clock := newFakeClock()
	first := newFakeProcess()
	second := newFakeProcess()
	runner := &fakeRunner{
		runDefault: runResponse{output: mustRegistry(t, registryRecord{Name: "exclusive", PID: 8, Epoch: 1, CWD: "/", Command: "/bin/sh"})},
		processes:  []litterm.Process{first, second},
	}
	backend := newBackend(t, runner, clock)
	attachment, err := backend.Attach(context.Background(), "exclusive", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backend.Attach(context.Background(), "exclusive", false); !errors.Is(err, terminal.ErrConflict) {
		t.Fatalf("second writer error = %v", err)
	}
	if err := attachment.Close(); err != nil {
		t.Fatal(err)
	}
	if err := attachment.Close(); err != nil {
		t.Fatal(err)
	}
	if first.closes.Load() != 1 {
		t.Fatalf("client close count = %d", first.closes.Load())
	}
	if _, err := attachment.Write([]byte("closed")); !errors.Is(err, terminal.ErrDetached) {
		t.Fatalf("detached Write error = %v", err)
	}
	if err := attachment.Resize(context.Background(), terminal.Size{Rows: 10, Columns: 10}); !errors.Is(err, terminal.ErrDetached) {
		t.Fatalf("detached Resize error = %v", err)
	}
	reconnected, err := backend.Attach(context.Background(), "exclusive", false)
	if err != nil {
		t.Fatalf("writer slot not released: %v", err)
	}
	runner.setDefault([]byte(`[]`), nil)
	clock.waitForTimers(t, 1)
	clock.fireNext(t)
	receiveExit(t, attachment.Done())
	receiveExit(t, reconnected.Done())
	_ = reconnected.Close()
}

func TestCloseRetainsWriterUntilProcessTeardownCompletes(t *testing.T) {
	clock := newFakeClock()
	closeFailure := errors.New("close failed")
	first := newBlockingCloseProcess(closeFailure)
	var unblockOnce sync.Once
	unblockClose := func() { unblockOnce.Do(func() { close(first.releaseClose) }) }
	defer unblockClose()
	second := newFakeProcess()
	runner := &fakeRunner{
		runDefault: runResponse{output: mustRegistry(t, registryRecord{Name: "close-handoff", PID: 10, Epoch: 1, CWD: "/", Command: "/bin/sh"})},
		processes:  []litterm.Process{first, second},
	}
	backend := newBackend(t, runner, clock)
	attachment, err := backend.Attach(context.Background(), "close-handoff", false)
	if err != nil {
		t.Fatal(err)
	}
	writeResult := make(chan error, 1)
	go func() {
		_, writeErr := attachment.Write([]byte("blocked"))
		writeResult <- writeErr
	}()
	select {
	case <-first.stdin.started:
	case <-time.After(testTimeout):
		t.Fatal("Write did not block in the process stream")
	}
	closeResult := make(chan error, 1)
	go func() { closeResult <- attachment.Close() }()
	select {
	case <-first.closeStarted:
	case <-time.After(testTimeout):
		t.Fatal("Process.Close did not reach its blocking point")
	}
	if err := receiveError(t, writeResult); !errors.Is(err, terminal.ErrDetached) {
		t.Errorf("blocked Write error = %v, want ErrDetached", err)
	}
	if err := attachment.Resize(context.Background(), terminal.Size{Rows: 10, Columns: 10}); !errors.Is(err, terminal.ErrDetached) {
		t.Errorf("Resize during Close error = %v, want ErrDetached", err)
	}
	earlyReplacement, earlyErr := backend.Attach(context.Background(), "close-handoff", false)
	if earlyErr != nil && !errors.Is(earlyErr, terminal.ErrConflict) {
		t.Errorf("replacement during Close error = %v, want ErrConflict", earlyErr)
	}
	unblockClose()
	if err := receiveError(t, closeResult); !errors.Is(err, closeFailure) {
		t.Errorf("Close error = %v, want process Close error", err)
	}
	if err := attachment.Close(); !errors.Is(err, closeFailure) {
		t.Errorf("repeated Close error = %v, want process Close error", err)
	}
	if first.closes.Load() != 1 {
		t.Errorf("process close count = %d, want 1", first.closes.Load())
	}
	if earlyReplacement != nil {
		_ = earlyReplacement.Close()
		t.Fatal("replacement attached before Process.Close completed")
	}
	replacement, err := backend.Attach(context.Background(), "close-handoff", false)
	if err != nil {
		t.Fatalf("replacement after Close = %v", err)
	}
	assertNoExit(t, attachment.Done())
	_ = replacement.Close()
}

func TestCloseUnblocksIOButDoneWaitsForSharedRegistryMonitor(t *testing.T) {
	clock := newFakeClock()
	first := newFakeProcess()
	second := newFakeProcess()
	registry := mustRegistry(t, registryRecord{Name: "shared", PID: 9, Epoch: 1, CWD: "/", Command: "/bin/sh"})
	runner := &fakeRunner{runDefault: runResponse{output: registry}, processes: []litterm.Process{first, second}}
	backend := newBackend(t, runner, clock)
	attachmentOne, err := backend.Attach(context.Background(), "shared", true)
	if err != nil {
		t.Fatal(err)
	}
	attachmentTwo, err := backend.Attach(context.Background(), "shared", true)
	if err != nil {
		t.Fatal(err)
	}
	clock.waitForTimers(t, 1)
	if got := clock.timerCount(); got != 1 {
		t.Fatalf("shared monitor has %d pending timers, want 1", got)
	}

	readFinished := make(chan error, 1)
	go func() {
		buffer := make([]byte, 1)
		_, readErr := attachmentOne.Read(buffer)
		readFinished <- readErr
	}()
	if err := attachmentOne.Close(); err != nil {
		t.Fatal(err)
	}
	if err := receiveError(t, readFinished); !errors.Is(err, terminal.ErrDetached) {
		t.Fatalf("blocked Read error = %v", err)
	}
	assertNoExit(t, attachmentOne.Done())
	assertNoExit(t, attachmentTwo.Done())

	runner.setDefault([]byte(`[]`), nil)
	clock.fireNext(t)
	exitOne := receiveExit(t, attachmentOne.Done())
	exitTwo := receiveExit(t, attachmentTwo.Done())
	wantAt := clock.Now().UTC()
	for _, exit := range []terminal.Exit{exitOne, exitTwo} {
		if exit.Code != -1 || exit.Signal != "" || exit.At != wantAt || exit.Err != "litterm session no longer registered" {
			t.Fatalf("external exit = %#v", exit)
		}
	}
	_ = attachmentTwo.Close()
}

func TestClientExitReleasesWriterWithoutCompletingSessionDone(t *testing.T) {
	clock := newFakeClock()
	first := newFakeProcess()
	second := newFakeProcess()
	registry := mustRegistry(t, registryRecord{Name: "client-exit", PID: 11, Epoch: 1, CWD: "/", Command: "/bin/sh"})
	runner := &fakeRunner{runDefault: runResponse{output: registry}, processes: []litterm.Process{first, second}}
	backend := newBackend(t, runner, clock)
	attachment, err := backend.Attach(context.Background(), "client-exit", false)
	if err != nil {
		t.Fatal(err)
	}
	first.finish(errors.New("client disconnected"))

	var replacement terminal.Attachment
	deadline := time.Now().Add(testTimeout)
	for time.Now().Before(deadline) {
		replacement, err = backend.Attach(context.Background(), "client-exit", false)
		if err == nil {
			break
		}
		if !errors.Is(err, terminal.ErrConflict) {
			t.Fatalf("replacement Attach error = %v", err)
		}
		time.Sleep(time.Millisecond)
	}
	if err != nil {
		t.Fatalf("client exit did not release writer: %v", err)
	}
	assertNoExit(t, attachment.Done())
	runner.setDefault([]byte(`[]`), nil)
	clock.waitForTimers(t, 1)
	clock.fireNext(t)
	receiveExit(t, attachment.Done())
	receiveExit(t, replacement.Done())
	_ = attachment.Close()
	_ = replacement.Close()
}

func TestRegistryAbsenceDoesNotCompleteAttachmentAddedDuringPoll(t *testing.T) {
	clock := newFakeClock()
	first := newFakeProcess()
	second := newFakeProcess()
	record := mustRegistry(t, registryRecord{Name: "recreated", PID: 11, Epoch: 1, CWD: "/", Command: "/bin/sh"})
	pollEntered := make(chan struct{})
	releasePoll := make(chan struct{})
	var listCalls atomic.Int32
	var finalAbsence atomic.Bool
	runner := &fakeRunner{processes: []litterm.Process{first, second}}
	runner.runHook = func(invocation litterm.Invocation, _ int64) ([]byte, error) {
		if invocation.Args[0] == "-n" {
			return nil, nil
		}
		if invocation.Args[0] != "--json" {
			return nil, errors.New("unexpected invocation")
		}
		switch listCalls.Add(1) {
		case 1:
			return bytes.Clone(record), nil
		case 2:
			close(pollEntered)
			<-releasePoll
			return []byte(`[]`), nil
		default:
			if finalAbsence.Load() {
				return []byte(`[]`), nil
			}
			return bytes.Clone(record), nil
		}
	}
	backend := newBackend(t, runner, clock)
	if _, err := backend.Start(context.Background(), testSpec("recreated")); err != nil {
		t.Fatal(err)
	}
	oldAttachment, err := backend.Attach(context.Background(), "recreated", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := oldAttachment.Close(); err != nil {
		t.Fatal(err)
	}
	clock.waitForTimers(t, 1)
	clock.fireNext(t)
	select {
	case <-pollEntered:
	case <-time.After(testTimeout):
		t.Fatal("registry poll did not start")
	}
	newAttachment, err := backend.Attach(context.Background(), "recreated", true)
	if err != nil {
		t.Fatal(err)
	}
	close(releasePoll)
	receiveExit(t, oldAttachment.Done())
	assertNoExit(t, newAttachment.Done())

	finalAbsence.Store(true)
	clock.waitForTimers(t, 1)
	clock.fireNext(t)
	receiveExit(t, newAttachment.Done())
	_ = newAttachment.Close()
}

func TestKillConfirmsAbsenceIsIdempotentAndCompletesSubscribers(t *testing.T) {
	clock := newFakeClock()
	process := newFakeProcess()
	present := atomic.Bool{}
	present.Store(true)
	var killCalls atomic.Int32
	record := mustRegistry(t, registryRecord{Name: "kill-me", PID: 13, Epoch: 1, CWD: "/", Command: "/bin/sh"})
	runner := &fakeRunner{processes: []litterm.Process{process}}
	runner.runHook = func(invocation litterm.Invocation, _ int64) ([]byte, error) {
		switch invocation.Args[0] {
		case "--json":
			if present.Load() {
				return bytes.Clone(record), nil
			}
			return []byte(`[]`), nil
		case "-k":
			killCalls.Add(1)
			present.Store(false)
			return nil, errors.New("secret kill diagnostic")
		default:
			return nil, errors.New("unexpected invocation")
		}
	}
	backend := newBackend(t, runner, clock)
	attachment, err := backend.Attach(context.Background(), "kill-me", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := backend.Kill(context.Background(), "kill-me"); err != nil {
		t.Fatalf("Kill after confirming absence = %v", err)
	}
	exit := receiveExit(t, attachment.Done())
	if exit.Code != -1 || exit.Signal != "killed" || exit.Err != "" || exit.At != clock.Now().UTC() {
		t.Fatalf("killed exit = %#v", exit)
	}
	if err := backend.Kill(context.Background(), "kill-me"); err != nil {
		t.Fatalf("idempotent Kill = %v", err)
	}
	if killCalls.Load() != 1 {
		t.Fatalf("kill command calls = %d", killCalls.Load())
	}
	_ = attachment.Close()
}

func TestKillInitialAbsenceDoesNotCompleteAttachmentAddedDuringLookup(t *testing.T) {
	clock := newFakeClock()
	oldProcess := newFakeProcess()
	newProcess := newFakeProcess()
	record := mustRegistry(t, registryRecord{Name: "initial-race", PID: 17, Epoch: 1, CWD: "/", Command: "/bin/sh"})
	lookupEntered := make(chan struct{})
	releaseLookup := make(chan struct{})
	var listCalls atomic.Int32
	runner := &fakeRunner{processes: []litterm.Process{oldProcess, newProcess}}
	runner.runHook = func(invocation litterm.Invocation, _ int64) ([]byte, error) {
		switch invocation.Args[0] {
		case "-n":
			return nil, nil
		case "--json":
			switch listCalls.Add(1) {
			case 1:
				return bytes.Clone(record), nil
			case 2:
				close(lookupEntered)
				<-releaseLookup
				return []byte(`[]`), nil
			default:
				return bytes.Clone(record), nil
			}
		default:
			return nil, errors.New("unexpected invocation")
		}
	}
	backend := newBackend(t, runner, clock)
	if _, err := backend.Start(context.Background(), testSpec("initial-race")); err != nil {
		t.Fatal(err)
	}
	oldAttachment, err := backend.Attach(context.Background(), "initial-race", true)
	if err != nil {
		t.Fatal(err)
	}
	killResult := make(chan error, 1)
	go func() { killResult <- backend.Kill(context.Background(), "initial-race") }()
	select {
	case <-lookupEntered:
	case <-time.After(testTimeout):
		t.Fatal("initial registry lookup did not start")
	}
	newAttachment, err := backend.Attach(context.Background(), "initial-race", true)
	if err != nil {
		t.Fatal(err)
	}
	close(releaseLookup)
	if err := <-killResult; err != nil {
		t.Fatalf("Kill = %v", err)
	}
	receiveExit(t, oldAttachment.Done())
	assertNoExit(t, newAttachment.Done())
	_ = oldAttachment.Close()
	_ = newAttachment.Close()
}

func TestKillConfirmedAbsenceDoesNotCompleteAttachmentAddedDuringLookup(t *testing.T) {
	clock := newFakeClock()
	oldProcess := newFakeProcess()
	newProcess := newFakeProcess()
	record := mustRegistry(t, registryRecord{Name: "confirm-race", PID: 19, Epoch: 1, CWD: "/", Command: "/bin/sh"})
	lookupEntered := make(chan struct{})
	releaseLookup := make(chan struct{})
	var listCalls atomic.Int32
	runner := &fakeRunner{processes: []litterm.Process{oldProcess, newProcess}}
	runner.runHook = func(invocation litterm.Invocation, _ int64) ([]byte, error) {
		switch invocation.Args[0] {
		case "-n", "-k":
			return nil, nil
		case "--json":
			switch listCalls.Add(1) {
			case 1, 2:
				return bytes.Clone(record), nil
			case 3:
				close(lookupEntered)
				<-releaseLookup
				return []byte(`[]`), nil
			default:
				return bytes.Clone(record), nil
			}
		default:
			return nil, errors.New("unexpected invocation")
		}
	}
	backend := newBackend(t, runner, clock)
	if _, err := backend.Start(context.Background(), testSpec("confirm-race")); err != nil {
		t.Fatal(err)
	}
	oldAttachment, err := backend.Attach(context.Background(), "confirm-race", true)
	if err != nil {
		t.Fatal(err)
	}
	killResult := make(chan error, 1)
	go func() { killResult <- backend.Kill(context.Background(), "confirm-race") }()
	select {
	case <-lookupEntered:
	case <-time.After(testTimeout):
		t.Fatal("confirmation registry lookup did not start")
	}
	newAttachment, err := backend.Attach(context.Background(), "confirm-race", true)
	if err != nil {
		t.Fatal(err)
	}
	close(releaseLookup)
	if err := <-killResult; err != nil {
		t.Fatalf("Kill = %v", err)
	}
	receiveExit(t, oldAttachment.Done())
	assertNoExit(t, newAttachment.Done())
	_ = oldAttachment.Close()
	_ = newAttachment.Close()
}

func TestInspectSignalContextsAndErrorsAreSafe(t *testing.T) {
	secret := "raw-secret-token"
	runner := &fakeRunner{runDefault: runResponse{err: errors.New(secret)}}
	backend := newBackend(t, runner, nil)
	if _, err := backend.List(context.Background()); err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("List error leaked command output: %v", err)
	}

	runner = &fakeRunner{runDefault: runResponse{output: []byte(`[]`)}}
	backend = newBackend(t, runner, nil)
	if _, err := backend.Inspect(context.Background(), "missing"); !errors.Is(err, terminal.ErrNotFound) {
		t.Fatalf("Inspect missing error = %v", err)
	}
	if err := backend.Signal(context.Background(), "missing", "terminate"); !errors.Is(err, terminal.ErrUnsupported) {
		t.Fatalf("Signal error = %v", err)
	}

	canceled, cancel := context.WithCancelCause(context.Background())
	cause := errors.New("stop before command")
	cancel(cause)
	if _, err := backend.List(canceled); !errors.Is(err, cause) {
		t.Fatalf("List context error = %v", err)
	}
	if _, err := backend.Start(canceled, testSpec("canceled")); !errors.Is(err, cause) {
		t.Fatalf("Start context error = %v", err)
	}
	if _, err := backend.Attach(canceled, "canceled", false); !errors.Is(err, cause) {
		t.Fatalf("Attach context error = %v", err)
	}
	if err := backend.Kill(canceled, "canceled"); !errors.Is(err, cause) {
		t.Fatalf("Kill context error = %v", err)
	}
	if err := backend.Signal(canceled, "canceled", "terminate"); !errors.Is(err, cause) {
		t.Fatalf("Signal context error = %v", err)
	}
	runs, starts := runner.calls()
	if len(runs) != 1 || len(starts) != 0 {
		t.Fatalf("canceled operations reached runner: runs=%d starts=%d", len(runs), len(starts))
	}
}

func TestCommandFailuresAreRedactedAcrossOperations(t *testing.T) {
	secret := "password=hunter2"
	tests := []struct {
		name string
		run  func(*litterm.Backend) error
		make func() *fakeRunner
	}{
		{
			name: "start",
			run: func(backend *litterm.Backend) error {
				_, err := backend.Start(context.Background(), testSpec("secret-start"))
				return err
			},
			make: func() *fakeRunner { return &fakeRunner{runDefault: runResponse{err: errors.New(secret)}} },
		},
		{
			name: "attach",
			run: func(backend *litterm.Backend) error {
				_, err := backend.Attach(context.Background(), "secret-attach", false)
				return err
			},
			make: func() *fakeRunner {
				return &fakeRunner{
					runDefault: runResponse{output: mustRegistry(t, registryRecord{Name: "secret-attach", PID: 1, Epoch: 1, CWD: "/", Command: "/bin/sh"})},
					startErr:   errors.New(secret),
				}
			},
		},
		{
			name: "kill still present",
			run:  func(backend *litterm.Backend) error { return backend.Kill(context.Background(), "secret-kill") },
			make: func() *fakeRunner {
				record := mustRegistry(t, registryRecord{Name: "secret-kill", PID: 1, Epoch: 1, CWD: "/", Command: "/bin/sh"})
				return &fakeRunner{runResponses: []runResponse{{output: record}, {err: errors.New(secret)}, {output: record}}}
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			backend := newBackend(t, test.make(), nil)
			err := test.run(backend)
			if err == nil {
				t.Fatal("operation unexpectedly succeeded")
			}
			for _, forbidden := range []string{secret, "hunter2", "secret-start", "secret-attach", "secret-kill"} {
				if strings.Contains(err.Error(), forbidden) {
					t.Fatalf("error leaked %q: %v", forbidden, err)
				}
			}
		})
	}
}

func TestDefaultRunnerUsesScopedEnvironment(t *testing.T) {
	if os.PathSeparator != '/' {
		t.Skip("shell fixture requires a Unix host")
	}
	directory := t.TempDir()
	binary := filepath.Join(directory, "litterm")
	script := []byte("#!/bin/sh\nprintf '%s' \"$LITTERM_CMD\" > \"$LITTERM_SOCKET_DIR/seen-command\"\nprintf '[{\"name\":\"real\",\"pid\":21,\"epoch\":1,\"cwd\":\"/\",\"command\":\"/bin/sh\"}]'\n")
	if err := os.WriteFile(binary, script, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LITTERM_SOCKET_DIR", "unchanged-socket")
	t.Setenv("LITTERM_CMD", "unchanged-command")
	backend, err := litterm.New(litterm.Options{Binary: binary, SocketDir: directory})
	if err != nil {
		t.Fatal(err)
	}
	items, err := backend.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].ID != "real" {
		t.Fatalf("real runner list = %#v", items)
	}
	seen, err := os.ReadFile(filepath.Join(directory, "seen-command"))
	if err != nil {
		t.Fatal(err)
	}
	if string(seen) != "/bin/sh" {
		t.Fatalf("subprocess LITTERM_CMD = %q", seen)
	}
	if os.Getenv("LITTERM_SOCKET_DIR") != "unchanged-socket" || os.Getenv("LITTERM_CMD") != "unchanged-command" {
		t.Fatal("default runner mutated global environment")
	}
}

func newBackend(t *testing.T, runner litterm.Runner, clock litterm.Clock) *litterm.Backend {
	t.Helper()
	backend, err := litterm.New(litterm.Options{
		Binary: "/bin/litterm", SocketDir: "/run/litterm", Runner: runner, Clock: clock,
		PollInterval: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	return backend
}

func testSpec(id terminal.SessionID) terminal.Spec {
	return terminal.Spec{
		ID: id, Owner: "owner", Backend: "litterm", Command: "/bin/bash", Directory: "/tmp",
		Args: []string{"--norc"}, Env: map[string]string{"TERM_TEST": "original", "LITTERM_CMD": "must-be-overridden"},
		Size: terminal.Size{Rows: 30, Columns: 100},
	}
}

func mustRegistry(t *testing.T, records ...registryRecord) []byte {
	t.Helper()
	output, err := json.Marshal(records)
	if err != nil {
		t.Fatal(err)
	}
	return output
}

func cloneInvocation(invocation litterm.Invocation) litterm.Invocation {
	invocation.Args = slices.Clone(invocation.Args)
	environment := invocation.Env
	invocation.Env = make(map[string]string, len(environment))
	for name, value := range environment {
		invocation.Env[name] = value
	}
	return invocation
}

func assertInvocation(t *testing.T, invocation litterm.Invocation, binary, directory, socketDir, command string) {
	t.Helper()
	if invocation.Binary != binary || invocation.Directory != directory {
		t.Fatalf("invocation = %#v", invocation)
	}
	if invocation.Env["LITTERM_SOCKET_DIR"] != socketDir || invocation.Env["LITTERM_CMD"] != command {
		t.Fatalf("invocation env = %#v", invocation.Env)
	}
}

func finishAttachmentSession(t *testing.T, runner *fakeRunner, clock *fakeClock, attachment terminal.Attachment) {
	t.Helper()
	runner.setDefault([]byte(`[]`), nil)
	clock.waitForTimers(t, 1)
	clock.fireNext(t)
	receiveExit(t, attachment.Done())
	if err := attachment.Close(); err != nil {
		t.Fatal(err)
	}
}

func receiveExit(t *testing.T, done <-chan terminal.Exit) terminal.Exit {
	t.Helper()
	select {
	case exit, open := <-done:
		if !open {
			t.Fatal("Done closed without an exit")
		}
		select {
		case _, stillOpen := <-done:
			if stillOpen {
				t.Fatal("Done yielded more than one exit")
			}
		case <-time.After(testTimeout):
			t.Fatal("Done did not close after exit")
		}
		return exit
	case <-time.After(testTimeout):
		t.Fatal("timed out waiting for exit")
		return terminal.Exit{}
	}
}

func assertNoExit(t *testing.T, done <-chan terminal.Exit) {
	t.Helper()
	select {
	case exit, open := <-done:
		t.Fatalf("Done completed while session remained registered: exit=%#v open=%v", exit, open)
	case <-time.After(20 * time.Millisecond):
	}
}

func waitForBufferedExit(t *testing.T, done <-chan terminal.Exit) {
	t.Helper()
	deadline := time.Now().Add(testTimeout)
	for len(done) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for buffered Done exit")
		}
		time.Sleep(time.Millisecond)
	}
}

func receiveError(t *testing.T, result <-chan error) error {
	t.Helper()
	select {
	case err := <-result:
		return err
	case <-time.After(testTimeout):
		t.Fatal("timed out waiting for I/O")
		return nil
	}
}
