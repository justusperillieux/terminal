package terminal

import (
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

const maximumTerminalDimension = 4096

var sessionIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// SessionID identifies one terminal session within a backend. Valid IDs contain
// 1–128 ASCII letters, digits, dots, underscores, or hyphens and must begin
// with a letter or digit.
type SessionID string

// Validate verifies that the ID is safe to pass through supported backend
// naming boundaries.
func (id SessionID) Validate() error {
	if !sessionIDPattern.MatchString(string(id)) {
		return ErrInvalidSpec
	}
	return nil
}

// State is the durable lifecycle state of a terminal session.
type State string

const (
	StateStarting State = "starting"
	StateRunning  State = "running"
	StateDetached State = "detached"
	StateStopping State = "stopping"
	StateExited   State = "exited"
	StateFailed   State = "failed"
)

// Validate verifies that the state is part of the stable terminal lifecycle.
func (state State) Validate() error {
	switch state {
	case StateStarting, StateRunning, StateDetached, StateStopping, StateExited, StateFailed:
		return nil
	default:
		return ErrInvalidSpec
	}
}

// Size describes a terminal's character-cell and optional pixel dimensions.
// Rows and Columns must each be in the inclusive range 1–4096.
type Size struct {
	Rows        uint16 `json:"rows"`
	Columns     uint16 `json:"columns"`
	PixelWidth  uint16 `json:"pixel_width,omitempty"`
	PixelHeight uint16 `json:"pixel_height,omitempty"`
}

// Validate verifies the supported character-cell bounds. Pixel dimensions are
// optional metadata and span the complete uint16 range.
func (size Size) Validate() error {
	if size.Rows < 1 || size.Rows > maximumTerminalDimension ||
		size.Columns < 1 || size.Columns > maximumTerminalDimension {
		return ErrInvalidSize
	}
	return nil
}

// Spec describes a terminal process and its initial dimensions.
type Spec struct {
	ID        SessionID         `json:"id"`
	Owner     string            `json:"owner"`
	Command   string            `json:"command"`
	Directory string            `json:"directory"`
	Args      []string          `json:"args,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
	Size      Size              `json:"size"`
	Backend   string            `json:"backend"`
}

// Validate verifies portable identity, process, environment, and size
// constraints.
func (spec Spec) Validate() error {
	if err := spec.ID.Validate(); err != nil {
		return ErrInvalidSpec
	}
	if invalidText(spec.Owner) || invalidText(spec.Backend) {
		return ErrInvalidSpec
	}
	if !validPersistedText(spec.Command) || !isPortableAbsolutePath(spec.Command) {
		return ErrInvalidSpec
	}
	if !validPersistedText(spec.Directory) || !isPortableAbsolutePath(spec.Directory) {
		return ErrInvalidSpec
	}
	for _, argument := range spec.Args {
		if !validPersistedText(argument) {
			return ErrInvalidSpec
		}
	}
	for name, value := range spec.Env {
		if invalidText(name) || strings.ContainsRune(name, '=') || !validPersistedText(value) {
			return ErrInvalidSpec
		}
	}
	return spec.Size.Validate()
}

// Clone returns a value with independently owned argument and environment
// collections.
func (spec Spec) Clone() Spec {
	spec.Args = slices.Clone(spec.Args)
	spec.Env = maps.Clone(spec.Env)
	return spec
}

// Exit is the terminal process's final outcome.
type Exit struct {
	Code   int       `json:"code"`
	Signal string    `json:"signal,omitempty"`
	At     time.Time `json:"at"`
	Err    string    `json:"error,omitempty"`
}

// Validate verifies that the optional durable outcome text can be encoded
// without normalization or truncation at JSON and storage boundaries.
func (exit Exit) Validate() error {
	if exit.Signal != "" && !validPersistedText(exit.Signal) {
		return ErrInvalidSpec
	}
	if exit.Err != "" && !validPersistedText(exit.Err) {
		return ErrInvalidSpec
	}
	return nil
}

// Session is the durable lifecycle record for a terminal session.
type Session struct {
	ID          SessionID `json:"id"`
	Version     uint64    `json:"version"`
	Owner       string    `json:"owner"`
	Backend     string    `json:"backend"`
	Locator     string    `json:"locator,omitempty"`
	Spec        Spec      `json:"spec"`
	State       State     `json:"state"`
	PID         int       `json:"pid,omitempty"`
	AttachEpoch uint64    `json:"attach_epoch"`
	ResizeLease uint64    `json:"resize_lease,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
	Exit        *Exit     `json:"exit,omitempty"`
}

// Validate verifies the complete durable record. The duplicated identity
// fields must agree with Spec so adapters cannot persist two identities for
// one session.
func (session Session) Validate() error {
	if err := session.ID.Validate(); err != nil {
		return ErrInvalidSpec
	}
	if err := session.Spec.Validate(); err != nil {
		return err
	}
	if session.ID != session.Spec.ID || session.Owner != session.Spec.Owner || session.Backend != session.Spec.Backend {
		return ErrInvalidSpec
	}
	if session.Locator != "" && !validPersistedText(session.Locator) {
		return ErrInvalidSpec
	}
	if err := session.State.Validate(); err != nil {
		return ErrInvalidSpec
	}
	if session.Exit != nil {
		if err := session.Exit.Validate(); err != nil {
			return ErrInvalidSpec
		}
	}
	return nil
}

// Clone returns a session with independently owned spec collections and exit
// storage.
func (session Session) Clone() Session {
	session.Spec = session.Spec.Clone()
	if session.Exit != nil {
		exit := *session.Exit
		session.Exit = &exit
	}
	return session
}

func invalidText(value string) bool {
	return value == "" || !validPersistedText(value)
}

func validPersistedText(value string) bool {
	return utf8.ValidString(value) && !strings.ContainsRune(value, '\x00')
}

func isPortableAbsolutePath(value string) bool {
	if strings.HasPrefix(value, "/") {
		return true
	}
	if len(value) >= 3 && isASCIIAlpha(value[0]) && value[1] == ':' && isPathSeparator(value[2]) {
		return true
	}
	normalized := strings.ReplaceAll(value, `\`, "/")
	if !strings.HasPrefix(normalized, "//") {
		return false
	}
	parts := strings.Split(strings.TrimPrefix(normalized, "//"), "/")
	return len(parts) >= 2 && parts[0] != "" && parts[1] != ""
}

func isASCIIAlpha(value byte) bool {
	return value >= 'A' && value <= 'Z' || value >= 'a' && value <= 'z'
}

func isPathSeparator(value byte) bool {
	return value == '/' || value == '\\'
}
