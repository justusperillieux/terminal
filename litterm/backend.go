// Package litterm adapts the LiTterm command-line contract to terminal.Backend.
package litterm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	terminal "github.com/justusperillieux/terminal"
)

const (
	backendName         = "litterm"
	defaultOwner        = "litterm"
	defaultCommand      = "/bin/sh"
	defaultDirectory    = "/"
	defaultPollInterval = 250 * time.Millisecond
)

var externalExitMessage = "litterm session no longer registered"

// Clock supplies exit timestamps and registry polling timers.
type Clock interface {
	Now() time.Time
	After(time.Duration) <-chan time.Time
}

// Options configures the LiTterm CLI boundary and external-session fallbacks.
type Options struct {
	Binary       string
	SocketDir    string
	Runner       Runner
	Clock        Clock
	PollInterval time.Duration

	Owner     string
	Command   string
	Directory string
	Size      terminal.Size
}

// Backend owns LiTterm client processes and observes persistent sessions through
// the stable JSON registry.
type Backend struct {
	binary       string
	socketDir    string
	runner       Runner
	clock        Clock
	pollInterval time.Duration
	fallback     terminal.Spec

	mu                 sync.Mutex
	specs              map[terminal.SessionID]terminal.Spec
	attachEpochs       map[terminal.SessionID]uint64
	active             map[terminal.SessionID]int
	writers            map[terminal.SessionID]*attachment
	writerReservations map[terminal.SessionID]struct{}
	monitors           map[terminal.SessionID]*registryMonitor
}

type registryMonitor struct {
	ctx         context.Context
	cancel      context.CancelFunc
	generation  uint64
	subscribers map[*attachment]uint64
}

type attachment struct {
	backend  *Backend
	id       terminal.SessionID
	process  Process
	stdin    io.WriteCloser
	stdout   io.ReadCloser
	readOnly bool

	done      chan terminal.Exit
	doneOnce  sync.Once
	exited    chan struct{}
	closed    chan struct{}
	close     sync.Once
	closeErr  error
	releaseMu sync.Mutex
	closing   bool
	released  sync.Once
	client    chan struct{}
	clientMu  sync.Once
}

// New validates options and constructs a LiTterm backend. A nil Runner uses the
// local os/exec implementation; zero fallback fields use portable defaults.
func New(options Options) (*Backend, error) {
	if !validAbsolutePath(options.Binary) || !validAbsolutePath(options.SocketDir) {
		return nil, invalidOptionsError()
	}

	runner := options.Runner
	if runner == nil {
		runner = execRunner{}
	} else if interfaceIsNil(runner) {
		return nil, invalidOptionsError()
	}
	clock := options.Clock
	if clock == nil {
		clock = realClock{}
	} else if interfaceIsNil(clock) {
		return nil, invalidOptionsError()
	}
	pollInterval := options.PollInterval
	if pollInterval == 0 {
		pollInterval = defaultPollInterval
	}
	if pollInterval < 0 {
		return nil, invalidOptionsError()
	}

	owner := options.Owner
	if owner == "" {
		owner = defaultOwner
	}
	command := options.Command
	if command == "" {
		command = defaultCommand
	}
	directory := options.Directory
	if directory == "" {
		directory = defaultDirectory
	}
	size := options.Size
	if size == (terminal.Size{}) {
		size = terminal.Size{Rows: 24, Columns: 80}
	}
	fallback := terminal.Spec{
		ID:        "fallback",
		Owner:     owner,
		Command:   command,
		Directory: directory,
		Size:      size,
		Backend:   backendName,
	}
	if err := fallback.Validate(); err != nil {
		return nil, invalidOptionsError()
	}

	return &Backend{
		binary:             options.Binary,
		socketDir:          options.SocketDir,
		runner:             runner,
		clock:              clock,
		pollInterval:       pollInterval,
		fallback:           fallback,
		specs:              make(map[terminal.SessionID]terminal.Spec),
		attachEpochs:       make(map[terminal.SessionID]uint64),
		active:             make(map[terminal.SessionID]int),
		writers:            make(map[terminal.SessionID]*attachment),
		writerReservations: make(map[terminal.SessionID]struct{}),
		monitors:           make(map[terminal.SessionID]*registryMonitor),
	}, nil
}

// Name returns the stable backend identifier stored in terminal sessions.
func (*Backend) Name() string {
	return backendName
}

// Start creates a detached LiTterm session and verifies it through the registry.
func (backend *Backend) Start(ctx context.Context, spec terminal.Spec) (terminal.Session, error) {
	if err := context.Cause(ctx); err != nil {
		return terminal.Session{}, err
	}
	if err := spec.Validate(); err != nil || spec.Backend != backendName {
		if errors.Is(err, terminal.ErrInvalidSize) {
			return terminal.Session{}, terminal.ErrInvalidSize
		}
		return terminal.Session{}, terminal.ErrInvalidSpec
	}
	owned := spec.Clone()
	arguments := []string{"-n", string(owned.ID), owned.Command}
	arguments = append(arguments, owned.Args...)
	invocation := backend.invocation(owned.Command, owned.Directory, owned.Env, arguments)
	output, runErr := backend.runner.Run(ctx, invocation, registryOutputLimit)
	if runErr != nil || int64(len(output)) > registryOutputLimit {
		return terminal.Session{}, commandError(ctx, "start")
	}

	entries, err := backend.listEntries(ctx)
	if err != nil {
		return terminal.Session{}, err
	}
	entry, exists := findEntry(entries, owned.ID)
	if !exists {
		return terminal.Session{}, terminal.ErrNotFound
	}
	backend.mu.Lock()
	backend.specs[owned.ID] = owned
	backend.mu.Unlock()
	return backend.session(entry)
}

// Inspect returns the current registry-backed snapshot for one session.
func (backend *Backend) Inspect(ctx context.Context, id terminal.SessionID) (terminal.Session, error) {
	if err := context.Cause(ctx); err != nil {
		return terminal.Session{}, err
	}
	if err := id.Validate(); err != nil {
		return terminal.Session{}, terminal.ErrInvalidSpec
	}
	sessions, err := backend.List(ctx)
	if err != nil {
		return terminal.Session{}, err
	}
	for _, session := range sessions {
		if session.ID == id {
			return session.Clone(), nil
		}
	}
	return terminal.Session{}, terminal.ErrNotFound
}

// List parses and returns all live LiTterm sessions sorted by name.
func (backend *Backend) List(ctx context.Context) ([]terminal.Session, error) {
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	entries, err := backend.listEntries(ctx)
	if err != nil {
		return nil, err
	}
	sessions := make([]terminal.Session, 0, len(entries))
	for _, entry := range entries {
		session, err := backend.session(entry)
		if err != nil {
			return nil, err
		}
		sessions = append(sessions, session)
	}
	sort.Slice(sessions, func(left, right int) bool {
		return sessions[left].ID < sessions[right].ID
	})
	return sessions, nil
}

// Attach starts an attach-or-create LiTterm client. Writable attachments own an
// exclusive local input and resize slot until their client disconnects.
func (backend *Backend) Attach(ctx context.Context, id terminal.SessionID, readOnly bool) (terminal.Attachment, error) {
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	if err := id.Validate(); err != nil {
		return nil, terminal.ErrInvalidSpec
	}
	reserved := false
	if !readOnly {
		backend.mu.Lock()
		_, starting := backend.writerReservations[id]
		if backend.writers[id] != nil || starting {
			backend.mu.Unlock()
			return nil, terminal.ErrConflict
		}
		backend.writerReservations[id] = struct{}{}
		backend.mu.Unlock()
		reserved = true
		defer func() {
			if reserved {
				backend.releaseWriterReservation(id)
			}
		}()
	}

	spec, err := backend.attachmentSpec(ctx, id)
	if err != nil {
		return nil, err
	}
	arguments := []string{"-A", "-E"}
	if readOnly {
		arguments = append(arguments, "-r")
	}
	arguments = append(arguments, string(id), spec.Command)
	invocation := backend.invocation(spec.Command, spec.Directory, spec.Env, arguments)
	process, err := backend.runner.Start(ctx, invocation)
	if err != nil {
		return nil, commandError(ctx, "attach")
	}
	if interfaceIsNil(process) {
		return nil, invalidOptionsError()
	}
	stdin := process.Stdin()
	stdout := process.Stdout()
	if interfaceIsNil(stdin) || interfaceIsNil(stdout) {
		cleanupStartedProcess(process)
		return nil, invalidOptionsError()
	}
	if err := context.Cause(ctx); err != nil {
		cleanupStartedProcess(process)
		return nil, err
	}

	client := &attachment{
		backend:  backend,
		id:       id,
		process:  process,
		stdin:    stdin,
		stdout:   stdout,
		readOnly: readOnly,
		done:     make(chan terminal.Exit, 1),
		exited:   make(chan struct{}),
		closed:   make(chan struct{}),
		client:   make(chan struct{}),
	}
	monitor, startMonitor := backend.register(client, reserved)
	reserved = false
	if startMonitor {
		go backend.monitor(id, monitor)
	}
	go client.wait()
	return client, nil
}

// Signal reports that LiTterm does not expose portable non-kill signaling.
func (*Backend) Signal(ctx context.Context, id terminal.SessionID, _ string) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if err := id.Validate(); err != nil {
		return terminal.ErrInvalidSpec
	}
	return terminal.ErrUnsupported
}

// Kill terminates a named LiTterm session and confirms registry absence. A
// session already absent from the registry is a successful no-op.
func (backend *Backend) Kill(ctx context.Context, id terminal.SessionID) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if err := id.Validate(); err != nil {
		return terminal.ErrInvalidSpec
	}
	initialMonitor, initialGeneration := backend.monitorSnapshot(id)
	entries, err := backend.listEntries(ctx)
	if err != nil {
		return err
	}
	entry, exists := findEntry(entries, id)
	if !exists {
		backend.finishObserved(id, backend.externalExit(), initialMonitor, initialGeneration)
		return nil
	}
	spec := backend.specForEntry(entry)
	invocation := backend.invocation(spec.Command, spec.Directory, spec.Env, []string{"-k", string(id)})
	output, runErr := backend.runner.Run(ctx, invocation, registryOutputLimit)
	if contextErr := context.Cause(ctx); contextErr != nil {
		return contextErr
	}
	if int64(len(output)) > registryOutputLimit {
		runErr = errOutputLimit
	}
	confirmationMonitor, confirmationGeneration := backend.monitorSnapshot(id)
	confirmed, confirmErr := backend.listEntries(ctx)
	if confirmErr != nil {
		return confirmErr
	}
	if _, stillPresent := findEntry(confirmed, id); !stillPresent {
		backend.finishObserved(id, backend.killedExit(), confirmationMonitor, confirmationGeneration)
		return nil
	}
	if runErr != nil {
		return commandError(ctx, "kill")
	}
	return terminal.ErrConflict
}

func (backend *Backend) listEntries(ctx context.Context) ([]registryEntry, error) {
	invocation := backend.invocation(backend.fallback.Command, backend.fallback.Directory, nil, []string{"--json"})
	output, err := backend.runner.Run(ctx, invocation, registryOutputLimit)
	if contextErr := context.Cause(ctx); contextErr != nil {
		return nil, contextErr
	}
	if errors.Is(err, errOutputLimit) || int64(len(output)) > registryOutputLimit {
		return nil, invalidRegistryError()
	}
	if err != nil {
		return nil, commandError(ctx, "list")
	}
	return parseRegistry(output)
}

func (backend *Backend) session(entry registryEntry) (terminal.Session, error) {
	if entry.PID > int64(^uint(0)>>1) {
		return terminal.Session{}, invalidRegistryError()
	}
	spec := backend.specForEntry(entry)
	backend.mu.Lock()
	active := backend.active[entry.Name]
	attachEpoch := backend.attachEpochs[entry.Name]
	backend.mu.Unlock()
	state := terminal.StateDetached
	if active > 0 {
		state = terminal.StateRunning
	}
	updatedAt := time.Unix(entry.Epoch, 0).UTC()
	session := terminal.Session{
		ID:          entry.Name,
		Owner:       spec.Owner,
		Backend:     backendName,
		Locator:     string(entry.Name),
		Spec:        spec,
		State:       state,
		PID:         int(entry.PID),
		AttachEpoch: attachEpoch,
		CreatedAt:   updatedAt,
		UpdatedAt:   updatedAt,
	}
	if err := session.Validate(); err != nil {
		return terminal.Session{}, invalidRegistryError()
	}
	return session.Clone(), nil
}

func (backend *Backend) specForEntry(entry registryEntry) terminal.Spec {
	backend.mu.Lock()
	cached, exists := backend.specs[entry.Name]
	backend.mu.Unlock()
	if exists {
		return cached.Clone()
	}
	spec := backend.fallback.Clone()
	spec.ID = entry.Name
	if validAbsolutePath(entry.Command) {
		spec.Command = entry.Command
	}
	if validAbsolutePath(entry.CWD) {
		spec.Directory = entry.CWD
	}
	return spec
}

func (backend *Backend) attachmentSpec(ctx context.Context, id terminal.SessionID) (terminal.Spec, error) {
	backend.mu.Lock()
	cached, exists := backend.specs[id]
	backend.mu.Unlock()
	if exists {
		return cached.Clone(), nil
	}
	entries, err := backend.listEntries(ctx)
	if err != nil {
		return terminal.Spec{}, err
	}
	if entry, found := findEntry(entries, id); found {
		return backend.specForEntry(entry), nil
	}
	spec := backend.fallback.Clone()
	spec.ID = id
	return spec, nil
}

func (backend *Backend) invocation(command, directory string, environment map[string]string, arguments []string) Invocation {
	overrides := make(map[string]string, len(environment)+2)
	for name, value := range environment {
		overrides[name] = value
	}
	overrides["LITTERM_SOCKET_DIR"] = backend.socketDir
	overrides["LITTERM_CMD"] = command
	return Invocation{
		Binary:    backend.binary,
		Args:      append([]string(nil), arguments...),
		Env:       overrides,
		Directory: directory,
	}
}

func (backend *Backend) register(client *attachment, writerReserved bool) (*registryMonitor, bool) {
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if writerReserved {
		delete(backend.writerReservations, client.id)
		backend.writers[client.id] = client
	}
	backend.active[client.id]++
	backend.attachEpochs[client.id]++
	monitor := backend.monitors[client.id]
	startMonitor := false
	if monitor == nil {
		monitorContext, cancel := context.WithCancel(context.Background())
		monitor = &registryMonitor{
			ctx:         monitorContext,
			cancel:      cancel,
			subscribers: make(map[*attachment]uint64),
		}
		backend.monitors[client.id] = monitor
		startMonitor = true
	}
	monitor.generation++
	monitor.subscribers[client] = monitor.generation
	return monitor, startMonitor
}

func (backend *Backend) releaseWriterReservation(id terminal.SessionID) {
	backend.mu.Lock()
	delete(backend.writerReservations, id)
	backend.mu.Unlock()
}

func (backend *Backend) release(client *attachment) {
	backend.mu.Lock()
	if backend.writers[client.id] == client {
		delete(backend.writers, client.id)
	}
	if backend.active[client.id] > 1 {
		backend.active[client.id]--
	} else {
		delete(backend.active, client.id)
	}
	backend.mu.Unlock()
}

func (backend *Backend) monitor(id terminal.SessionID, monitor *registryMonitor) {
	for {
		select {
		case <-monitor.ctx.Done():
			return
		case <-backend.clock.After(backend.pollInterval):
		}
		generation, current := backend.monitorGeneration(id, monitor)
		if !current {
			return
		}
		entries, err := backend.listEntries(monitor.ctx)
		if err != nil {
			if context.Cause(monitor.ctx) != nil {
				return
			}
			continue
		}
		if _, exists := findEntry(entries, id); !exists {
			if backend.finishObserved(id, backend.externalExit(), monitor, generation) {
				return
			}
		}
	}
}

func (backend *Backend) monitorGeneration(id terminal.SessionID, expected *registryMonitor) (uint64, bool) {
	backend.mu.Lock()
	defer backend.mu.Unlock()
	monitor := backend.monitors[id]
	if monitor == nil || monitor != expected {
		return 0, false
	}
	return monitor.generation, true
}

func (backend *Backend) monitorSnapshot(id terminal.SessionID) (*registryMonitor, uint64) {
	backend.mu.Lock()
	defer backend.mu.Unlock()
	monitor := backend.monitors[id]
	if monitor == nil {
		return nil, 0
	}
	return monitor, monitor.generation
}

func (backend *Backend) finishObserved(
	id terminal.SessionID,
	exit terminal.Exit,
	expected *registryMonitor,
	generation uint64,
) bool {
	backend.mu.Lock()
	monitor := backend.monitors[id]
	if monitor == nil || monitor != expected {
		backend.mu.Unlock()
		return true
	}
	subscribers := make([]*attachment, 0, len(monitor.subscribers))
	for client, subscribedAt := range monitor.subscribers {
		if subscribedAt <= generation {
			subscribers = append(subscribers, client)
			delete(monitor.subscribers, client)
		}
	}
	finished := len(monitor.subscribers) == 0
	if finished {
		delete(backend.monitors, id)
	}
	backend.mu.Unlock()
	if finished {
		monitor.cancel()
	}
	for _, client := range subscribers {
		client.release()
		client.complete(exit)
	}
	return finished
}

func (backend *Backend) externalExit() terminal.Exit {
	return terminal.Exit{Code: -1, At: backend.clock.Now().UTC(), Err: externalExitMessage}
}

func (backend *Backend) killedExit() terminal.Exit {
	return terminal.Exit{Code: -1, Signal: "killed", At: backend.clock.Now().UTC()}
}

func (client *attachment) Read(data []byte) (int, error) {
	if client.isClosed() {
		return 0, terminal.ErrDetached
	}
	count, err := client.stdout.Read(data)
	if err != nil && client.isClosed() {
		return count, terminal.ErrDetached
	}
	return count, err
}

func (client *attachment) Write(data []byte) (int, error) {
	if client.readOnly {
		return 0, terminal.ErrUnsupported
	}
	if client.isClosed() || client.clientFinished() {
		return 0, terminal.ErrDetached
	}
	select {
	case <-client.exited:
		return 0, terminal.ErrExited
	default:
	}
	count, err := client.stdin.Write(data)
	if err != nil {
		if client.isClosed() || client.clientFinished() {
			return count, terminal.ErrDetached
		}
		select {
		case <-client.exited:
			return count, terminal.ErrExited
		default:
		}
	}
	return count, err
}

func (client *attachment) Resize(ctx context.Context, size terminal.Size) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if client.readOnly {
		return terminal.ErrUnsupported
	}
	if client.isClosed() || client.clientFinished() {
		return terminal.ErrDetached
	}
	if err := size.Validate(); err != nil {
		return err
	}
	select {
	case <-client.exited:
		return terminal.ErrExited
	default:
	}
	resizer, supported := client.process.(Resizer)
	if !supported || interfaceIsNil(resizer) {
		return terminal.ErrUnsupported
	}
	if err := resizer.Resize(ctx, size); err != nil {
		if client.isClosed() || client.clientFinished() {
			return terminal.ErrDetached
		}
		select {
		case <-client.exited:
			return terminal.ErrExited
		default:
		}
		return err
	}
	return nil
}

func (client *attachment) Close() error {
	client.close.Do(func() {
		client.releaseMu.Lock()
		client.closing = true
		close(client.closed)
		client.releaseMu.Unlock()

		closeErr := client.process.Close()

		client.releaseMu.Lock()
		client.closeErr = closeErr
		client.closing = false
		client.released.Do(func() { client.backend.release(client) })
		client.releaseMu.Unlock()
	})
	return client.closeErr
}

func (client *attachment) Done() <-chan terminal.Exit {
	return client.done
}

func (client *attachment) wait() {
	_ = client.process.Wait()
	client.clientMu.Do(func() { close(client.client) })
	client.release()
}

func (client *attachment) release() {
	client.releaseMu.Lock()
	defer client.releaseMu.Unlock()
	if client.closing {
		return
	}
	client.released.Do(func() { client.backend.release(client) })
}

func (client *attachment) complete(exit terminal.Exit) {
	client.doneOnce.Do(func() {
		close(client.exited)
		client.done <- exit
		close(client.done)
	})
}

func (client *attachment) isClosed() bool {
	select {
	case <-client.closed:
		return true
	default:
		return false
	}
}

func (client *attachment) clientFinished() bool {
	select {
	case <-client.client:
		return true
	default:
		return false
	}
}

func findEntry(entries []registryEntry, id terminal.SessionID) (registryEntry, bool) {
	for _, entry := range entries {
		if entry.Name == id {
			return entry, true
		}
	}
	return registryEntry{}, false
}

func validAbsolutePath(value string) bool {
	if !validOptionText(value) {
		return false
	}
	if filepath.IsAbs(value) || strings.HasPrefix(value, "/") {
		return true
	}
	if len(value) >= 3 && isASCIIAlpha(value[0]) && value[1] == ':' && (value[2] == '/' || value[2] == '\\') {
		return true
	}
	normalized := strings.ReplaceAll(value, `\`, "/")
	parts := strings.Split(strings.TrimPrefix(normalized, "//"), "/")
	return strings.HasPrefix(normalized, "//") && len(parts) >= 2 && parts[0] != "" && parts[1] != ""
}

func validOptionText(value string) bool {
	return value != "" && utf8.ValidString(value) && !strings.ContainsRune(value, '\x00')
}

func isASCIIAlpha(value byte) bool {
	return value >= 'A' && value <= 'Z' || value >= 'a' && value <= 'z'
}

func interfaceIsNil(value any) bool {
	if value == nil {
		return true
	}
	reflected := reflect.ValueOf(value)
	switch reflected.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return reflected.IsNil()
	default:
		return false
	}
}

func invalidOptionsError() error {
	return errors.Join(terminal.ErrInvalidSpec, errors.New("litterm: invalid options or dependency"))
}

func commandError(ctx context.Context, operation string) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}
	return fmt.Errorf("litterm: %s command failed", operation)
}

type realClock struct{}

func (realClock) Now() time.Time {
	return time.Now()
}

func (realClock) After(duration time.Duration) <-chan time.Time {
	return time.After(duration)
}

var _ terminal.Backend = (*Backend)(nil)
var _ terminal.Attachment = (*attachment)(nil)
var _ Clock = realClock{}
