package terminal_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"testing"
	"time"

	"github.com/justusschock/go-terminal"
)

func validSpec() terminal.Spec {
	return terminal.Spec{
		ID:        "term-1",
		Owner:     "owner-1",
		Command:   "/bin/sh",
		Directory: "/tmp",
		Args:      []string{"-c", "printf ok"},
		Env:       map[string]string{"LANG": "C"},
		Size:      terminal.Size{Rows: 24, Columns: 80},
		Backend:   "pty",
	}
}

func TestSpecValidateAcceptsCompleteSpec(t *testing.T) {
	if err := validSpec().Validate(); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
}

func TestSpecValidateRejectsMalformedValues(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*terminal.Spec)
		want   error
	}{
		{name: "empty ID", mutate: func(spec *terminal.Spec) { spec.ID = "" }, want: terminal.ErrInvalidSpec},
		{name: "unsafe ID", mutate: func(spec *terminal.Spec) { spec.ID = "../../term" }, want: terminal.ErrInvalidSpec},
		{name: "long ID", mutate: func(spec *terminal.Spec) {
			spec.ID = "a23456789012345678901234567890123456789012345678901234567890123456789012345678901234567890123456789012345678901234567890123456789"
		}, want: terminal.ErrInvalidSpec},
		{name: "empty owner", mutate: func(spec *terminal.Spec) { spec.Owner = "" }, want: terminal.ErrInvalidSpec},
		{name: "relative command", mutate: func(spec *terminal.Spec) { spec.Command = "sh" }, want: terminal.ErrInvalidSpec},
		{name: "NUL command", mutate: func(spec *terminal.Spec) { spec.Command = "/bin/sh\x00ignored" }, want: terminal.ErrInvalidSpec},
		{name: "relative directory", mutate: func(spec *terminal.Spec) { spec.Directory = "tmp" }, want: terminal.ErrInvalidSpec},
		{name: "NUL argument", mutate: func(spec *terminal.Spec) { spec.Args = []string{"bad\x00arg"} }, want: terminal.ErrInvalidSpec},
		{name: "empty environment name", mutate: func(spec *terminal.Spec) { spec.Env = map[string]string{"": "value"} }, want: terminal.ErrInvalidSpec},
		{name: "environment name with equals", mutate: func(spec *terminal.Spec) { spec.Env = map[string]string{"A=B": "value"} }, want: terminal.ErrInvalidSpec},
		{name: "environment name with NUL", mutate: func(spec *terminal.Spec) { spec.Env = map[string]string{"A\x00B": "value"} }, want: terminal.ErrInvalidSpec},
		{name: "environment value with NUL", mutate: func(spec *terminal.Spec) { spec.Env = map[string]string{"A": "bad\x00value"} }, want: terminal.ErrInvalidSpec},
		{name: "empty backend", mutate: func(spec *terminal.Spec) { spec.Backend = "" }, want: terminal.ErrInvalidSpec},
		{name: "zero rows", mutate: func(spec *terminal.Spec) { spec.Size.Rows = 0 }, want: terminal.ErrInvalidSize},
		{name: "zero columns", mutate: func(spec *terminal.Spec) { spec.Size.Columns = 0 }, want: terminal.ErrInvalidSize},
		{name: "too many rows", mutate: func(spec *terminal.Spec) { spec.Size.Rows = 4097 }, want: terminal.ErrInvalidSize},
		{name: "too many columns", mutate: func(spec *terminal.Spec) { spec.Size.Columns = 4097 }, want: terminal.ErrInvalidSize},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			spec := validSpec()
			test.mutate(&spec)
			if err := spec.Validate(); !errors.Is(err, test.want) {
				t.Fatalf("Validate() error = %v, want %v", err, test.want)
			}
		})
	}
}

func TestSessionIDBoundary(t *testing.T) {
	valid := terminal.SessionID("a234567890123456789012345678901234567890123456789012345678901234567890123456789012345678901234567890123456789012345678901234567")
	if err := valid.Validate(); err != nil {
		t.Fatalf("128-byte ID rejected: %v", err)
	}
	if err := terminal.SessionID(string(valid) + "8").Validate(); !errors.Is(err, terminal.ErrInvalidSpec) {
		t.Fatalf("129-byte ID error = %v, want ErrInvalidSpec", err)
	}
}

func TestSizeAllowsOptionalPixelsAtBounds(t *testing.T) {
	for _, size := range []terminal.Size{
		{Rows: 1, Columns: 1},
		{Rows: 4096, Columns: 4096, PixelWidth: 65535, PixelHeight: 65535},
	} {
		if err := size.Validate(); err != nil {
			t.Fatalf("Validate(%#v) error = %v", size, err)
		}
	}
}

func TestSpecCloneOwnsCollections(t *testing.T) {
	original := validSpec()
	clone := original.Clone()
	clone.Args[0] = "changed"
	clone.Env["LANG"] = "changed"
	if original.Args[0] != "-c" || original.Env["LANG"] != "C" {
		t.Fatalf("Clone() aliases original: %#v", original)
	}
}

func TestSessionCloneOwnsSpecAndExit(t *testing.T) {
	exitedAt := time.Date(2026, 7, 17, 12, 0, 0, 0, time.UTC)
	original := terminal.Session{Spec: validSpec(), Exit: &terminal.Exit{Code: 1, At: exitedAt, Err: "failed"}}
	clone := original.Clone()
	clone.Spec.Args[0] = "changed"
	clone.Exit.Err = "changed"
	if original.Spec.Args[0] != "-c" || original.Exit.Err != "failed" {
		t.Fatalf("Clone() aliases original: %#v", original)
	}
}

func TestSessionStateAndExitJSONRoundTrip(t *testing.T) {
	now := time.Date(2026, 7, 17, 12, 0, 0, 123, time.UTC)
	want := terminal.Session{
		ID:          "term-1",
		Version:     3,
		Owner:       "owner-1",
		Backend:     "pty",
		Locator:     "local:42",
		Spec:        validSpec(),
		State:       terminal.StateExited,
		PID:         42,
		AttachEpoch: 2,
		CreatedAt:   now,
		UpdatedAt:   now.Add(time.Second),
		Exit:        &terminal.Exit{Code: 7, Signal: "TERM", At: now.Add(time.Second), Err: "exit status 7"},
	}
	encoded, err := json.Marshal(want)
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	var got terminal.Session
	if err := json.Unmarshal(encoded, &got); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("round trip = %#v, want %#v", got, want)
	}
}

type compileAttachment interface {
	io.Reader
	io.Writer
	Resize(context.Context, terminal.Size) error
	Close() error
	Done() <-chan terminal.Exit
}

var _ compileAttachment = (terminal.Attachment)(nil)
