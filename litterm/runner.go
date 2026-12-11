package litterm

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"

	terminal "github.com/justusperillieux/terminal"
)

var errOutputLimit = errors.New("litterm: command output limit exceeded")

// Invocation is one independently owned LiTterm command invocation. Env holds
// overrides which runners merge with their inherited process environment.
type Invocation struct {
	Binary    string
	Args      []string
	Env       map[string]string
	Directory string
}

// Runner isolates subprocess execution from the LiTterm compatibility logic.
type Runner interface {
	Run(context.Context, Invocation, int64) ([]byte, error)
	Start(context.Context, Invocation) (Process, error)
}

// Process is one attached LiTterm client process. Close disconnects that client;
// it must not terminate the persistent terminal session.
type Process interface {
	Stdin() io.WriteCloser
	Stdout() io.ReadCloser
	Wait() error
	Close() error
}

// Resizer is implemented by process handles backed by a resize-capable PTY.
type Resizer interface {
	Resize(context.Context, terminal.Size) error
}

func cleanupStartedProcess(process Process) {
	waited := make(chan struct{})
	go func() {
		_ = process.Wait()
		close(waited)
	}()
	_ = process.Close()
	<-waited
}

type execRunner struct{}

func (execRunner) Run(ctx context.Context, invocation Invocation, maxOutput int64) ([]byte, error) {
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	owned := cloneInvocation(invocation)
	command := exec.CommandContext(ctx, owned.Binary, owned.Args...)
	command.Dir = owned.Directory
	command.Env = mergedEnvironment(owned.Env)
	command.Stdin = nil
	command.Stderr = io.Discard
	output := &boundedBuffer{limit: maxOutput}
	command.Stdout = output
	err := command.Run()
	if output.exceeded {
		return output.bytes(), errOutputLimit
	}
	return output.bytes(), err
}

func (execRunner) Start(ctx context.Context, invocation Invocation) (Process, error) {
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	owned := cloneInvocation(invocation)
	command := exec.CommandContext(ctx, owned.Binary, owned.Args...)
	command.Dir = owned.Directory
	command.Env = mergedEnvironment(owned.Env)
	command.Stderr = io.Discard
	stdin, err := command.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := command.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	if err := command.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, err
	}
	return &execProcess{command: command, stdin: stdin, stdout: stdout, waited: make(chan struct{})}, nil
}

type execProcess struct {
	command *exec.Cmd
	stdin   io.WriteCloser
	stdout  io.ReadCloser

	waitOnce sync.Once
	waitErr  error
	waited   chan struct{}

	closeOnce sync.Once
	closeErr  error
}

func (process *execProcess) Stdin() io.WriteCloser {
	return process.stdin
}

func (process *execProcess) Stdout() io.ReadCloser {
	return process.stdout
}

func (process *execProcess) Wait() error {
	process.waitOnce.Do(func() {
		process.waitErr = process.command.Wait()
		close(process.waited)
	})
	<-process.waited
	return process.waitErr
}

func (process *execProcess) Close() error {
	process.closeOnce.Do(func() {
		stdinErr := process.stdin.Close()
		stdoutErr := process.stdout.Close()
		var killErr error
		if process.command.Process != nil {
			killErr = process.command.Process.Kill()
			if errors.Is(killErr, os.ErrProcessDone) {
				killErr = nil
			}
		}
		process.closeErr = errors.Join(stdinErr, stdoutErr, killErr)
	})
	return process.closeErr
}

type boundedBuffer struct {
	buffer   bytes.Buffer
	limit    int64
	exceeded bool
}

func (buffer *boundedBuffer) Write(data []byte) (int, error) {
	if buffer.limit < 0 {
		buffer.exceeded = true
		return len(data), nil
	}
	remaining := buffer.limit - int64(buffer.buffer.Len())
	if remaining > 0 {
		stored := int64(len(data))
		if stored > remaining {
			stored = remaining
		}
		_, _ = buffer.buffer.Write(data[:stored])
	}
	if int64(len(data)) > remaining {
		buffer.exceeded = true
	}
	return len(data), nil
}

func (buffer *boundedBuffer) bytes() []byte {
	return bytes.Clone(buffer.buffer.Bytes())
}

func cloneInvocation(invocation Invocation) Invocation {
	invocation.Args = append([]string(nil), invocation.Args...)
	environment := make(map[string]string, len(invocation.Env))
	for name, value := range invocation.Env {
		environment[name] = value
	}
	invocation.Env = environment
	return invocation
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

var _ Runner = execRunner{}
var _ Process = (*execProcess)(nil)
