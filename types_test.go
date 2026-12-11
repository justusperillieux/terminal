package terminal_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/justusperillieux/terminal"
)

func validSpec() terminal.Spec {
	command, directory := nativeAbsolutePaths()
	return terminal.Spec{
		ID:        "term-1",
		Owner:     "owner-1",
		Command:   command,
		Directory: directory,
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
		{name: "invalid UTF-8 owner", mutate: func(spec *terminal.Spec) { spec.Owner = string([]byte{'o', 0xff}) }, want: terminal.ErrInvalidSpec},
		{name: "invalid UTF-8 backend", mutate: func(spec *terminal.Spec) { spec.Backend = string([]byte{'b', 0xff}) }, want: terminal.ErrInvalidSpec},
		{name: "invalid UTF-8 command", mutate: func(spec *terminal.Spec) { spec.Command = string([]byte{'/', 0xff}) }, want: terminal.ErrInvalidSpec},
		{name: "invalid UTF-8 directory", mutate: func(spec *terminal.Spec) { spec.Directory = string([]byte{'/', 0xff}) }, want: terminal.ErrInvalidSpec},
		{name: "invalid UTF-8 argument", mutate: func(spec *terminal.Spec) { spec.Args = []string{string([]byte{'a', 0xff})} }, want: terminal.ErrInvalidSpec},
		{name: "invalid UTF-8 environment name", mutate: func(spec *terminal.Spec) { spec.Env = map[string]string{string([]byte{'A', 0xff}): "value"} }, want: terminal.ErrInvalidSpec},
		{name: "invalid UTF-8 environment value", mutate: func(spec *terminal.Spec) { spec.Env = map[string]string{"A": string([]byte{'v', 0xff})} }, want: terminal.ErrInvalidSpec},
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

func TestSpecValidateAcceptsPortableAbsolutePathFlavors(t *testing.T) {
	for _, paths := range [][2]string{
		{"/usr/bin/sh", "/var/tmp"},
		{`C:\Windows\System32\cmd.exe`, `C:\Windows`},
		{`D:/tools/shell.exe`, `D:/work`},
		{`\\server\share\shell.exe`, `\\server\share\work`},
	} {
		spec := validSpec()
		spec.Command = paths[0]
		spec.Directory = paths[1]
		if err := spec.Validate(); err != nil {
			t.Fatalf("Validate(%q, %q) error = %v", paths[0], paths[1], err)
		}
	}
}

func TestSpecValidateRejectsNonAbsolutePathFlavors(t *testing.T) {
	for _, value := range []string{"shell", `C:shell.exe`, `\rooted-on-current-drive`, `\\server`} {
		spec := validSpec()
		spec.Command = value
		if err := spec.Validate(); !errors.Is(err, terminal.ErrInvalidSpec) {
			t.Fatalf("Validate(command %q) error = %v, want ErrInvalidSpec", value, err)
		}
	}
}

func TestSessionIDBoundary(t *testing.T) {
	valid := terminal.SessionID(strings.Repeat("a", 128))
	if err := valid.Validate(); err != nil {
		t.Fatalf("128-byte ID rejected: %v", err)
	}
	if err := terminal.SessionID(string(valid) + "8").Validate(); !errors.Is(err, terminal.ErrInvalidSpec) {
		t.Fatalf("129-byte ID error = %v, want ErrInvalidSpec", err)
	}
}

func TestSessionIDGrammar(t *testing.T) {
	for _, value := range []terminal.SessionID{"a", "A._-09", "9-name.with_parts"} {
		if err := value.Validate(); err != nil {
			t.Fatalf("Validate(%q) error = %v", value, err)
		}
	}
	for _, value := range []terminal.SessionID{".leading", "_leading", "-leading", "has space", "path/name", "é"} {
		if err := value.Validate(); !errors.Is(err, terminal.ErrInvalidSpec) {
			t.Fatalf("Validate(%q) error = %v, want ErrInvalidSpec", value, err)
		}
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

func TestSessionValidateAcceptsCompleteDurableRecord(t *testing.T) {
	session := validSession()
	if err := session.Validate(); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
	if err := session.State.Validate(); err != nil {
		t.Fatalf("State.Validate() error = %v", err)
	}
	if err := session.Exit.Validate(); err != nil {
		t.Fatalf("Exit.Validate() error = %v", err)
	}
}

func TestStateValidateAcceptsEveryLifecycleState(t *testing.T) {
	t.Parallel()

	for _, state := range []terminal.State{
		terminal.StateStarting,
		terminal.StateRunning,
		terminal.StateDetached,
		terminal.StateStopping,
		terminal.StateExited,
		terminal.StateFailed,
	} {
		if err := state.Validate(); err != nil {
			t.Fatalf("State(%q).Validate() error = %v", state, err)
		}
	}
}

func TestSessionValidateRejectsLossyAndInconsistentDurableFields(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*terminal.Session)
	}{
		{name: "ID mismatch", mutate: func(session *terminal.Session) { session.ID = "other" }},
		{name: "owner mismatch", mutate: func(session *terminal.Session) { session.Owner = "other" }},
		{name: "backend mismatch", mutate: func(session *terminal.Session) { session.Backend = "other" }},
		{name: "locator NUL", mutate: func(session *terminal.Session) { session.Locator = "local:\x00bad" }},
		{name: "locator invalid UTF-8", mutate: func(session *terminal.Session) { session.Locator = string([]byte{'l', 0xff}) }},
		{name: "unknown state", mutate: func(session *terminal.Session) { session.State = "future" }},
		{name: "state invalid UTF-8", mutate: func(session *terminal.Session) { session.State = terminal.State(string([]byte{'r', 0xff})) }},
		{name: "exit signal NUL", mutate: func(session *terminal.Session) { session.Exit.Signal = "TE\x00RM" }},
		{name: "exit signal invalid UTF-8", mutate: func(session *terminal.Session) { session.Exit.Signal = string([]byte{'T', 0xff}) }},
		{name: "exit error NUL", mutate: func(session *terminal.Session) { session.Exit.Err = "bad\x00error" }},
		{name: "exit error invalid UTF-8", mutate: func(session *terminal.Session) { session.Exit.Err = string([]byte{'e', 0xff}) }},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			session := validSession()
			test.mutate(&session)
			if err := session.Validate(); !errors.Is(err, terminal.ErrInvalidSpec) {
				t.Fatalf("Validate() error = %v, want ErrInvalidSpec", err)
			}
		})
	}
}

// Session validation must reject exactly the text that a JSON round trip
// would alter. encoding/json replaces invalid UTF-8 with U+FFFD; how it spells
// the replacement differs between Go releases (the escape `�` before Go
// 1.27, the raw rune from Go 1.27 on), so the test compares decoded values
// rather than encoded bytes.
func TestSessionValidationPreventsJSONUTF8Replacement(t *testing.T) {
	for _, test := range []struct {
		name    string
		locator string
		lossy   bool
	}{
		{name: "ASCII", locator: "local:42"},
		{name: "HTML and JavaScript escapes", locator: "<a>&  \"\\"},
		{name: "control characters", locator: "tab\tnew\nline\x1b"},
		{name: "multi-byte UTF-8", locator: "lokal:größe-日本-🙂"},
		{name: "replacement rune", locator: "l�"},
		{name: "invalid byte", locator: string([]byte{'l', 0xff}), lossy: true},
		{name: "truncated sequence", locator: string([]byte{'l', 0xe6, 0x97}), lossy: true},
		{name: "UTF-8 encoded surrogate", locator: string([]byte{'l', 0xed, 0xa0, 0x80}), lossy: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			session := validSession()
			session.Locator = test.locator

			encoded, err := json.Marshal(session)
			if err != nil {
				t.Fatalf("Marshal() error = %v", err)
			}
			var decoded terminal.Session
			if err := json.Unmarshal(encoded, &decoded); err != nil {
				t.Fatalf("Unmarshal() error = %v", err)
			}
			if altered := decoded.Locator != test.locator; altered != test.lossy {
				t.Fatalf("JSON round trip altered locator = %t, want %t (decoded %q)", altered, test.lossy, decoded.Locator)
			}

			err = session.Validate()
			if test.lossy && !errors.Is(err, terminal.ErrInvalidSpec) {
				t.Fatalf("Validate() error = %v, want ErrInvalidSpec", err)
			}
			if !test.lossy && err != nil {
				t.Fatalf("Validate() error = %v, want nil", err)
			}
		})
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

func validSession() terminal.Session {
	now := time.Date(2026, 7, 17, 12, 0, 0, 0, time.UTC)
	spec := validSpec()
	return terminal.Session{
		ID:          spec.ID,
		Version:     3,
		Owner:       spec.Owner,
		Backend:     spec.Backend,
		Locator:     "local:42",
		Spec:        spec,
		State:       terminal.StateExited,
		PID:         42,
		AttachEpoch: 2,
		CreatedAt:   now,
		UpdatedAt:   now.Add(time.Second),
		Exit:        &terminal.Exit{Code: 7, Signal: "TERM", At: now.Add(time.Second), Err: "exit status 7"},
	}
}

func TestSessionJSONSchema(t *testing.T) {
	now := time.Date(2026, 7, 17, 12, 0, 0, 0, time.UTC)
	session := terminal.Session{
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
		UpdatedAt:   now,
		Exit:        &terminal.Exit{Code: 7, Signal: "TERM", At: now, Err: "failed"},
	}
	session.Spec.Size.PixelWidth = 640
	session.Spec.Size.PixelHeight = 480
	encoded, err := json.Marshal(session)
	if err != nil {
		t.Fatal(err)
	}
	assertJSONKeys(t, encoded, []string{"attach_epoch", "backend", "created_at", "exit", "id", "locator", "owner", "pid", "spec", "state", "updated_at", "version"})

	var root map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &root); err != nil {
		t.Fatal(err)
	}
	assertJSONKeys(t, root["spec"], []string{"args", "backend", "command", "directory", "env", "id", "owner", "size"})
	var spec map[string]json.RawMessage
	if err := json.Unmarshal(root["spec"], &spec); err != nil {
		t.Fatal(err)
	}
	assertJSONKeys(t, spec["size"], []string{"columns", "pixel_height", "pixel_width", "rows"})
	assertJSONKeys(t, root["exit"], []string{"at", "code", "error", "signal"})
}

func assertJSONKeys(t *testing.T, encoded []byte, want []string) {
	t.Helper()
	var object map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &object); err != nil {
		t.Fatalf("Unmarshal(%s) error = %v", encoded, err)
	}
	got := make([]string, 0, len(object))
	for key := range object {
		got = append(got, key)
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("JSON keys = %v, want %v; JSON=%s", got, want, encoded)
	}
}

func nativeAbsolutePaths() (string, string) {
	if runtime.GOOS == "windows" {
		return `C:\Windows\System32\cmd.exe`, `C:\Windows`
	}
	return "/bin/sh", "/tmp"
}

type compileAttachment interface {
	io.Reader
	io.Writer
	Resize(context.Context, terminal.Size) error
	Close() error
	Done() <-chan terminal.Exit
}

var _ compileAttachment = (terminal.Attachment)(nil)
