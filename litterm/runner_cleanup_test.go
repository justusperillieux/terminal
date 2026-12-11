package litterm

import (
	"context"
	"errors"
	"io"
	"os"
	"testing"
	"time"

	terminal "github.com/justusperillieux/terminal"
)

const cleanupHelperEnvironment = "GO_TERMINAL_LITTERM_CLEANUP_HELPER"

type missingStdinExecProcess struct {
	*execProcess
}

func (*missingStdinExecProcess) Stdin() io.WriteCloser {
	return nil
}

type concreteCleanupRunner struct {
	process *execProcess
}

func (*concreteCleanupRunner) Run(context.Context, Invocation, int64) ([]byte, error) {
	return []byte(`[{"name":"concrete-cleanup","pid":23,"epoch":1,"cwd":"/","command":"/bin/sh"}]`), nil
}

func (runner *concreteCleanupRunner) Start(ctx context.Context, _ Invocation) (Process, error) {
	process, err := (execRunner{}).Start(ctx, Invocation{
		Binary: os.Args[0],
		Args:   []string{"-test.run=^TestExecCleanupHelperProcess$"},
		Env:    map[string]string{cleanupHelperEnvironment: "1"},
	})
	if err != nil {
		return nil, err
	}
	runner.process = process.(*execProcess)
	return &missingStdinExecProcess{execProcess: runner.process}, nil
}

func TestAttachEarlyCleanupReapsExecProcess(t *testing.T) {
	runner := &concreteCleanupRunner{}
	backend, err := New(Options{
		Binary: "/bin/litterm", SocketDir: "/run/litterm", Runner: runner,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backend.Attach(context.Background(), "concrete-cleanup", false); !errors.Is(err, terminal.ErrInvalidSpec) {
		t.Fatalf("Attach error = %v, want ErrInvalidSpec", err)
	}
	reaped := runner.process != nil && runner.process.command.ProcessState != nil
	if runner.process != nil && !reaped {
		_ = runner.process.Wait()
	}
	if !reaped {
		t.Fatal("early cleanup returned without reaping the exec process")
	}
}

func TestExecCleanupHelperProcess(t *testing.T) {
	if os.Getenv(cleanupHelperEnvironment) != "1" {
		return
	}
	for {
		time.Sleep(time.Hour)
	}
}
