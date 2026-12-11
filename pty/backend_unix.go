//go:build linux || darwin

// Package pty implements local pseudo-terminal sessions on Linux and macOS.
package pty

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	creackpty "github.com/creack/pty"

	terminal "github.com/justusperillieux/terminal"
)

const (
	backendName          = "pty"
	attachmentQueueLimit = 256 * 1024
	ptyReadBufferSize    = 32 * 1024
	ioRetryDelay         = 5 * time.Millisecond
)

// Clock supplies lifecycle timestamps.
type Clock func() time.Time

// Backend owns local PTY processes and fans each process's output out to its
// active attachments.
type Backend struct {
	clock   Clock
	clockMu sync.Mutex

	mu        sync.RWMutex
	processes map[terminal.SessionID]*process
	starting  map[terminal.SessionID]struct{}
}

type process struct {
	backend *Backend
	cmd     *exec.Cmd
	master  *os.File
	fd      int

	waitFinished   chan struct{}
	readerFinished chan struct{}
	done           chan struct{}

	writeMu sync.Mutex
	killMu  sync.Mutex

	mu          sync.Mutex
	session     terminal.Session
	attachments map[*attachment]struct{}
	doneWaiters map[chan terminal.Exit]struct{}
	writer      *attachment
	exited      bool
	killSent    bool
}

type attachment struct {
	process  *process
	readOnly bool
	output   *outputQueue
	done     chan terminal.Exit
	closed   chan struct{}
	close    sync.Once
}

type outputQueue struct {
	mu     sync.Mutex
	ready  *sync.Cond
	chunks [][]byte
	offset int
	bytes  int
	closed bool
	err    error
}

// New constructs an empty local PTY backend. A nil clock uses time.Now.
func New(clock Clock) *Backend {
	if clock == nil {
		clock = time.Now
	}
	return &Backend{
		clock:     clock,
		processes: make(map[terminal.SessionID]*process),
		starting:  make(map[terminal.SessionID]struct{}),
	}
}

// Name returns the stable backend identifier stored in terminal sessions.
func (*Backend) Name() string {
	return backendName
}

// Start validates and starts one command in a new PTY session.
func (backend *Backend) Start(ctx context.Context, spec terminal.Spec) (terminal.Session, error) {
	if err := ctx.Err(); err != nil {
		return terminal.Session{}, err
	}
	if err := spec.Validate(); err != nil {
		return terminal.Session{}, err
	}
	if spec.Backend != backendName {
		return terminal.Session{}, terminal.ErrInvalidSpec
	}

	owned := spec.Clone()
	if err := backend.reserve(owned.ID); err != nil {
		return terminal.Session{}, err
	}
	reserved := true
	defer func() {
		if reserved {
			backend.releaseReservation(owned.ID)
		}
	}()

	if err := ctx.Err(); err != nil {
		return terminal.Session{}, err
	}
	command := exec.CommandContext(ctx, owned.Command, owned.Args...)
	command.Dir = owned.Directory
	command.Env = mergedEnvironment(owned.Env)
	command.Cancel = func() error {
		if command.Process == nil {
			return os.ErrProcessDone
		}
		return ignoreMissingProcess(signalProcessGroup(command.Process.Pid, syscall.SIGKILL))
	}

	master, err := creackpty.StartWithSize(command, winsize(owned.Size))
	if err != nil {
		return terminal.Session{}, err
	}
	fd := int(master.Fd())
	if err := syscall.SetNonblock(fd, true); err != nil {
		_ = signalProcessGroup(command.Process.Pid, syscall.SIGKILL)
		_ = command.Wait()
		_ = master.Close()
		return terminal.Session{}, err
	}

	now := backend.now()
	current := terminal.Session{
		ID:        owned.ID,
		Owner:     owned.Owner,
		Backend:   backendName,
		Locator:   fmt.Sprintf("pid:%d", command.Process.Pid),
		Spec:      owned,
		State:     terminal.StateRunning,
		PID:       command.Process.Pid,
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := current.Validate(); err != nil {
		_ = signalProcessGroup(command.Process.Pid, syscall.SIGKILL)
		_ = command.Wait()
		_ = master.Close()
		return terminal.Session{}, err
	}

	running := &process{
		backend:        backend,
		cmd:            command,
		master:         master,
		fd:             fd,
		waitFinished:   make(chan struct{}),
		readerFinished: make(chan struct{}),
		done:           make(chan struct{}),
		session:        current,
		attachments:    make(map[*attachment]struct{}),
		doneWaiters:    make(map[chan terminal.Exit]struct{}),
	}
	backend.publish(running)
	reserved = false

	go running.readPTY()
	go running.wait()
	return current.Clone(), nil
}

// Inspect returns an independently owned snapshot of one session.
func (backend *Backend) Inspect(ctx context.Context, id terminal.SessionID) (terminal.Session, error) {
	if err := ctx.Err(); err != nil {
		return terminal.Session{}, err
	}
	if err := id.Validate(); err != nil {
		return terminal.Session{}, terminal.ErrInvalidSpec
	}
	running, err := backend.lookup(id)
	if err != nil {
		return terminal.Session{}, err
	}
	return running.snapshot(), nil
}

// List returns independently owned snapshots sorted by session ID.
func (backend *Backend) List(ctx context.Context) ([]terminal.Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	backend.mu.RLock()
	processes := make([]*process, 0, len(backend.processes))
	for _, running := range backend.processes {
		processes = append(processes, running)
	}
	backend.mu.RUnlock()

	sessions := make([]terminal.Session, 0, len(processes))
	for _, running := range processes {
		sessions = append(sessions, running.snapshot())
	}
	sort.Slice(sessions, func(left, right int) bool {
		return sessions[left].ID < sessions[right].ID
	})
	return sessions, nil
}

// Attach creates an independent output stream. Writable attachments also own
// the process's exclusive input and resize slot.
func (backend *Backend) Attach(ctx context.Context, id terminal.SessionID, readOnly bool) (terminal.Attachment, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := id.Validate(); err != nil {
		return nil, terminal.ErrInvalidSpec
	}
	running, err := backend.lookup(id)
	if err != nil {
		return nil, err
	}
	return running.attach(readOnly)
}

// Signal sends one of the portable process-control signals to the complete PTY
// process group. Accepted names are hangup, interrupt, quit, and terminate.
func (backend *Backend) Signal(ctx context.Context, id terminal.SessionID, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	signal, ok := portableSignals[name]
	if !ok {
		return terminal.ErrUnsupported
	}
	if err := id.Validate(); err != nil {
		return terminal.ErrInvalidSpec
	}
	running, err := backend.lookup(id)
	if err != nil {
		return err
	}
	pid, exited := running.processState()
	if exited {
		return terminal.ErrExited
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := signalProcessGroup(pid, signal); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return terminal.ErrExited
		}
		return err
	}
	return nil
}

// Kill sends SIGKILL to the complete PTY process group. Killing a process that
// has already exited is a successful no-op.
func (backend *Backend) Kill(ctx context.Context, id terminal.SessionID) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := id.Validate(); err != nil {
		return terminal.ErrInvalidSpec
	}
	running, err := backend.lookup(id)
	if err != nil {
		return err
	}
	return running.kill(ctx)
}

func (backend *Backend) now() time.Time {
	backend.clockMu.Lock()
	defer backend.clockMu.Unlock()
	return backend.clock().UTC()
}

func (backend *Backend) reserve(id terminal.SessionID) error {
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if _, exists := backend.processes[id]; exists {
		return terminal.ErrConflict
	}
	if _, exists := backend.starting[id]; exists {
		return terminal.ErrConflict
	}
	backend.starting[id] = struct{}{}
	return nil
}

func (backend *Backend) releaseReservation(id terminal.SessionID) {
	backend.mu.Lock()
	delete(backend.starting, id)
	backend.mu.Unlock()
}

func (backend *Backend) publish(running *process) {
	backend.mu.Lock()
	delete(backend.starting, running.session.ID)
	backend.processes[running.session.ID] = running
	backend.mu.Unlock()
}

func (backend *Backend) lookup(id terminal.SessionID) (*process, error) {
	backend.mu.RLock()
	running := backend.processes[id]
	backend.mu.RUnlock()
	if running == nil {
		return nil, terminal.ErrNotFound
	}
	return running, nil
}

func (running *process) snapshot() terminal.Session {
	running.mu.Lock()
	defer running.mu.Unlock()
	return running.session.Clone()
}

func (running *process) processState() (int, bool) {
	running.mu.Lock()
	defer running.mu.Unlock()
	return running.session.PID, running.exited
}

func (running *process) kill(ctx context.Context) error {
	running.killMu.Lock()
	defer running.killMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	running.mu.Lock()
	if running.exited || running.killSent {
		running.mu.Unlock()
		return nil
	}
	pid := running.session.PID
	running.mu.Unlock()
	if err := ignoreMissingProcess(signalProcessGroup(pid, syscall.SIGKILL)); err != nil {
		return err
	}
	running.mu.Lock()
	running.killSent = true
	running.mu.Unlock()
	return nil
}

func (running *process) attach(readOnly bool) (*attachment, error) {
	now := running.backend.now()
	running.mu.Lock()
	defer running.mu.Unlock()
	if running.exited {
		return nil, terminal.ErrExited
	}
	if !readOnly && running.writer != nil {
		return nil, terminal.ErrConflict
	}

	client := &attachment{
		process:  running,
		readOnly: readOnly,
		output:   newOutputQueue(),
		done:     make(chan terminal.Exit, 1),
		closed:   make(chan struct{}),
	}
	running.attachments[client] = struct{}{}
	running.doneWaiters[client.done] = struct{}{}
	if !readOnly {
		running.writer = client
	}
	running.session.AttachEpoch++
	running.session.State = terminal.StateRunning
	running.session.UpdatedAt = now
	return client, nil
}

func (running *process) detach(client *attachment) {
	now := running.backend.now()
	running.mu.Lock()
	defer running.mu.Unlock()
	if _, active := running.attachments[client]; !active {
		return
	}
	delete(running.attachments, client)
	if running.writer == client {
		running.writer = nil
	}
	if !running.exited && len(running.attachments) == 0 {
		running.session.State = terminal.StateDetached
		running.session.UpdatedAt = now
	}
}

func (running *process) readPTY() {
	defer close(running.readerFinished)
	buffer := make([]byte, ptyReadBufferSize)
	retry := time.NewTicker(ioRetryDelay)
	defer retry.Stop()
	waited := false
	for {
		count, err := syscall.Read(running.fd, buffer)
		if count > 0 {
			running.broadcast(buffer[:count])
		}
		switch {
		case err == nil && count > 0:
			continue
		case err == nil, errors.Is(err, syscall.EAGAIN), errors.Is(err, syscall.EWOULDBLOCK):
			if waited {
				return
			}
			select {
			case <-running.waitFinished:
				waited = true
				continue
			default:
			}
			select {
			case <-running.waitFinished:
				waited = true
			case <-retry.C:
			}
		case errors.Is(err, syscall.EINTR):
			continue
		case errors.Is(err, syscall.EIO), errors.Is(err, syscall.EBADF):
			return
		default:
			running.detachAll()
			_ = ignoreMissingProcess(signalProcessGroup(running.session.PID, syscall.SIGKILL))
			return
		}
	}
}

func (running *process) broadcast(data []byte) {
	running.mu.Lock()
	clients := make([]*attachment, 0, len(running.attachments))
	for client := range running.attachments {
		clients = append(clients, client)
	}
	running.mu.Unlock()

	for _, client := range clients {
		if !client.output.enqueue(data) {
			client.detach()
		}
	}
}

func (running *process) detachAll() {
	running.mu.Lock()
	clients := make([]*attachment, 0, len(running.attachments))
	for client := range running.attachments {
		clients = append(clients, client)
	}
	running.mu.Unlock()
	for _, client := range clients {
		client.detach()
	}
}

func (running *process) wait() {
	err := running.cmd.Wait()
	close(running.waitFinished)
	<-running.readerFinished
	running.finish(err)
}

func (running *process) finish(waitErr error) {
	now := running.backend.now()
	exit, state := normalizedExit(running.cmd.ProcessState, waitErr, now)

	running.mu.Lock()
	running.exited = true
	running.session.State = state
	running.session.UpdatedAt = now
	running.session.Exit = &exit
	clients := make([]*attachment, 0, len(running.attachments))
	for client := range running.attachments {
		clients = append(clients, client)
	}
	waiters := make([]chan terminal.Exit, 0, len(running.doneWaiters))
	for waiter := range running.doneWaiters {
		waiters = append(waiters, waiter)
	}
	running.attachments = make(map[*attachment]struct{})
	running.doneWaiters = nil
	running.writer = nil
	running.mu.Unlock()

	close(running.done)
	running.writeMu.Lock()
	_ = running.master.Close()
	running.writeMu.Unlock()
	for _, client := range clients {
		client.output.close(nil)
	}
	for _, waiter := range waiters {
		waiter <- exit
		close(waiter)
	}
}

func (client *attachment) Read(data []byte) (int, error) {
	return client.output.read(data)
}

func (client *attachment) Write(data []byte) (int, error) {
	if client.readOnly {
		return 0, terminal.ErrUnsupported
	}
	if client.isClosed() {
		return 0, terminal.ErrDetached
	}
	select {
	case <-client.process.done:
		return 0, terminal.ErrExited
	default:
	}

	client.process.writeMu.Lock()
	defer client.process.writeMu.Unlock()
	retry := time.NewTicker(ioRetryDelay)
	defer retry.Stop()
	written := 0
	for written < len(data) {
		if client.isClosed() {
			return written, terminal.ErrDetached
		}
		select {
		case <-client.process.done:
			return written, terminal.ErrExited
		default:
		}

		count, err := syscall.Write(client.process.fd, data[written:])
		written += count
		switch {
		case err == nil && count > 0:
			continue
		case err == nil, errors.Is(err, syscall.EAGAIN), errors.Is(err, syscall.EWOULDBLOCK):
			select {
			case <-client.closed:
				return written, terminal.ErrDetached
			case <-client.process.done:
				return written, terminal.ErrExited
			case <-retry.C:
			}
		case errors.Is(err, syscall.EINTR):
			continue
		default:
			if client.isClosed() {
				return written, terminal.ErrDetached
			}
			select {
			case <-client.process.done:
				return written, terminal.ErrExited
			default:
			}
			return written, err
		}
	}
	return written, nil
}

func (client *attachment) Resize(ctx context.Context, size terminal.Size) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if client.readOnly {
		return terminal.ErrUnsupported
	}
	if client.isClosed() {
		return terminal.ErrDetached
	}
	if err := size.Validate(); err != nil {
		return err
	}

	client.process.writeMu.Lock()
	defer client.process.writeMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if client.isClosed() {
		return terminal.ErrDetached
	}
	select {
	case <-client.process.done:
		return terminal.ErrExited
	default:
	}
	return creackpty.Setsize(client.process.master, winsize(size))
}

func (client *attachment) Close() error {
	client.detach()
	return nil
}

func (client *attachment) Done() <-chan terminal.Exit {
	return client.done
}

func (client *attachment) detach() {
	client.close.Do(func() {
		close(client.closed)
		client.process.detach(client)
		client.output.close(terminal.ErrDetached)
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

func newOutputQueue() *outputQueue {
	queue := &outputQueue{}
	queue.ready = sync.NewCond(&queue.mu)
	return queue
}

func (queue *outputQueue) enqueue(data []byte) bool {
	queue.mu.Lock()
	defer queue.mu.Unlock()
	if queue.closed {
		return false
	}
	if len(data) > attachmentQueueLimit-queue.bytes {
		queue.closed = true
		queue.err = terminal.ErrDetached
		queue.ready.Broadcast()
		return false
	}
	queue.chunks = append(queue.chunks, append([]byte(nil), data...))
	queue.bytes += len(data)
	queue.ready.Signal()
	return true
}

func (queue *outputQueue) read(data []byte) (int, error) {
	if len(data) == 0 {
		return 0, nil
	}
	queue.mu.Lock()
	defer queue.mu.Unlock()
	for len(queue.chunks) == 0 && !queue.closed {
		queue.ready.Wait()
	}
	if len(queue.chunks) == 0 {
		if queue.err != nil {
			return 0, queue.err
		}
		return 0, io.EOF
	}

	chunk := queue.chunks[0]
	count := copy(data, chunk[queue.offset:])
	queue.offset += count
	queue.bytes -= count
	if queue.offset == len(chunk) {
		queue.chunks[0] = nil
		queue.chunks = queue.chunks[1:]
		queue.offset = 0
		if len(queue.chunks) == 0 {
			queue.chunks = nil
		}
	}
	return count, nil
}

func (queue *outputQueue) close(err error) {
	queue.mu.Lock()
	if !queue.closed {
		queue.closed = true
		queue.err = err
		queue.ready.Broadcast()
	}
	queue.mu.Unlock()
}

func winsize(size terminal.Size) *creackpty.Winsize {
	return &creackpty.Winsize{
		Rows: size.Rows,
		Cols: size.Columns,
		X:    size.PixelWidth,
		Y:    size.PixelHeight,
	}
}

func mergedEnvironment(overrides map[string]string) []string {
	values := make(map[string]string)
	for _, entry := range os.Environ() {
		separator := strings.IndexByte(entry, '=')
		if separator <= 0 {
			continue
		}
		values[entry[:separator]] = entry[separator+1:]
	}
	for name, value := range overrides {
		values[name] = value
	}
	names := make([]string, 0, len(values))
	for name := range values {
		names = append(names, name)
	}
	sort.Strings(names)
	environment := make([]string, 0, len(names))
	for _, name := range names {
		environment = append(environment, name+"="+values[name])
	}
	return environment
}

func normalizedExit(state *os.ProcessState, waitErr error, at time.Time) (terminal.Exit, terminal.State) {
	exit := terminal.Exit{At: at, Code: -1}
	if state != nil {
		exit.Code = state.ExitCode()
		if status, ok := state.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			exit.Signal = status.Signal().String()
		}
	}
	if waitErr == nil {
		return exit, terminal.StateExited
	}
	var processExit *exec.ExitError
	if errors.As(waitErr, &processExit) {
		return exit, terminal.StateExited
	}
	exit.Err = waitErr.Error()
	return exit, terminal.StateFailed
}

func signalProcessGroup(pid int, signal syscall.Signal) error {
	return syscall.Kill(-pid, signal)
}

func ignoreMissingProcess(err error) error {
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}

var portableSignals = map[string]syscall.Signal{
	"hangup":    syscall.SIGHUP,
	"interrupt": syscall.SIGINT,
	"quit":      syscall.SIGQUIT,
	"terminate": syscall.SIGTERM,
}

var _ terminal.Backend = (*Backend)(nil)
var _ terminal.Attachment = (*attachment)(nil)
