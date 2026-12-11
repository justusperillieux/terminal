package terminal_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	terminal "github.com/justusperillieux/terminal"
	"github.com/justusperillieux/terminal/litterm"
)

const liTtermHelperEnvironment = "GO_TERMINAL_LITTERM_HELPER"

func TestDependencyBoundary(t *testing.T) {
	command := exec.Command("go", "list", "-deps", "-f", "{{.ImportPath}}", "./...")
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("go list -deps ./...: %v\n%s", err, output)
	}

	for _, dependency := range strings.Fields(string(output)) {
		if forbiddenDependency(dependency) {
			t.Errorf("dependency graph contains forbidden import %q", dependency)
		}
	}
}

func TestForbiddenDependency(t *testing.T) {
	for _, test := range []struct {
		path      string
		forbidden bool
	}{
		{path: "github.com/justusperillieux/grid/session", forbidden: true},
		{path: "github.com/justusschock/grid", forbidden: true},
		{path: "github.com/justusperillieux/cache/store", forbidden: true},
		{path: "github.com/justusperillieux/auth", forbidden: true},
		{path: "github.com/justusperillieux/resources/handoff", forbidden: true},
		{path: "github.com/justusperillieux/lifecycle/handoff"},
		{path: "github.com/example/grid-independent"},
	} {
		if got := forbiddenDependency(test.path); got != test.forbidden {
			t.Errorf("forbiddenDependency(%q) = %t, want %t", test.path, got, test.forbidden)
		}
	}
}

func forbiddenDependency(path string) bool {
	for _, root := range []string{
		"github.com/justusschock/grid",
		"github.com/justusperillieux/grid",
		"github.com/justusperillieux/auth",
		"github.com/justusperillieux/cache",
		"github.com/justusperillieux/resources",
	} {
		if path == root || strings.HasPrefix(path, root+"/") {
			return true
		}
	}
	return false
}

func TestREADMEContainsInstallableExecutableExample(t *testing.T) {
	contents, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatal(err)
	}
	readme := string(contents)
	for _, required := range []string{
		"go get github.com/justusperillieux/terminal@v0.1.2",
		"Go 1.25 or newer",
		"package main",
		"pty.New(nil)",
		"backend.Start(",
		"backend.Attach(",
		"backend.Kill(",
		"go run .",
	} {
		if !strings.Contains(readme, required) {
			t.Errorf("README is missing %q", required)
		}
	}
	for _, forbidden := range []string{"GOPRIVATE", "GONOSUMDB", "github.com/justusschock/"} {
		if strings.Contains(readme, forbidden) {
			t.Errorf("README must not mention %q", forbidden)
		}
	}

	example, err := readmeGoExample(readme, "## Quick start")
	if err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	root, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	absoluteDirectory, err := filepath.Abs(directory)
	if err != nil {
		t.Fatal(err)
	}
	if strings.HasPrefix(absoluteDirectory, root+string(os.PathSeparator)) {
		t.Fatalf("README example directory %q is inside the module", absoluteDirectory)
	}
	module := "module readme-example\n\ngo 1.25\n\nrequire github.com/justusperillieux/terminal v0.0.0\n\nreplace github.com/justusperillieux/terminal => " + strconv.Quote(root) + "\n"
	if err := os.WriteFile(filepath.Join(directory, "go.mod"), []byte(module), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "main.go"), []byte(example), 0o600); err != nil {
		t.Fatal(err)
	}
	command := exec.Command("go", "run", "-mod=mod", ".")
	command.Dir = directory
	command.Env = append(os.Environ(), "GOWORK=off")
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("run README example: %v\n%s", err, output)
	}
	if got := strings.TrimSpace(string(output)); got != "detached term-1" {
		t.Fatalf("README example output = %q", got)
	}
}

// TestReleaseConfiguration pins the public release setup: the Go 1.25 floor,
// dependencies on the public modules only, no replace directives or
// committed workspace, and a CI workflow that tests the supported Go
// releases with SHA-pinned actions and without private-module credentials.
func TestReleaseConfiguration(t *testing.T) {
	command := exec.Command("go", "mod", "edit", "-json")
	command.Env = append(os.Environ(), "GOWORK=off")
	output, err := command.Output()
	if err != nil {
		t.Fatalf("go mod edit -json: %v", err)
	}
	var module struct {
		Module struct {
			Path string
		}
		Go      string
		Require []struct {
			Path string
		}
		Replace   []json.RawMessage
		Toolchain *json.RawMessage
	}
	if err := json.Unmarshal(output, &module); err != nil {
		t.Fatal(err)
	}
	if module.Module.Path != "github.com/justusperillieux/terminal" {
		t.Errorf("module path = %q, want github.com/justusperillieux/terminal", module.Module.Path)
	}
	if module.Go != "1.25" {
		t.Errorf("minimum Go version = %q, want 1.25", module.Go)
	}
	if module.Toolchain != nil {
		t.Error("go.mod must not contain a toolchain directive")
	}
	if len(module.Replace) != 0 {
		t.Errorf("go.mod contains %d replace directives", len(module.Replace))
	}
	publicModules := 0
	for _, requirement := range module.Require {
		if strings.HasPrefix(requirement.Path, "github.com/justusschock/") {
			t.Errorf("go.mod requires former private module %s", requirement.Path)
		}
		if strings.HasPrefix(requirement.Path, "github.com/justusperillieux/") {
			publicModules++
		}
	}
	if publicModules == 0 {
		t.Error("go.mod has no github.com/justusperillieux/* dependencies")
	}
	trackedWorkspace, err := exec.Command("git", "ls-files", "--", "go.work", "go.work.sum").Output()
	if err != nil {
		t.Fatalf("check tracked workspace files: %v", err)
	}
	if len(trackedWorkspace) != 0 {
		t.Errorf("workspace files must not be committed: %s", trackedWorkspace)
	}

	workflow, err := os.ReadFile(".github/workflows/ci.yml")
	if err != nil {
		t.Fatalf("read CI workflow: %v", err)
	}
	ci := string(workflow)
	for _, required := range []string{
		"'1.25.x'", "'oldstable'", "'stable'",
		"persist-credentials: false",
		"go mod verify",
		"go vet ./...",
		"go test -race -count=1 ./...",
		"GOOS=windows GOARCH=amd64 go test -exec=true ./... -run '^$'",
		"golangci/golangci-lint-action@",
	} {
		if !strings.Contains(ci, required) {
			t.Errorf("CI workflow is missing %q", required)
		}
	}
	for _, forbidden := range []string{"pull_request_target", "secrets.", "GOPRIVATE", "GONOSUMDB"} {
		if strings.Contains(ci, forbidden) {
			t.Errorf("CI workflow must not contain %q", forbidden)
		}
	}
	pinned := regexp.MustCompile(`^uses: [\w.-]+/[\w./-]+@[0-9a-f]{40} # v\S+$`)
	for _, line := range strings.Split(ci, "\n") {
		line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "- "))
		if strings.HasPrefix(line, "uses:") && !pinned.MatchString(line) {
			t.Errorf("CI action is not pinned to a full commit SHA: %q", line)
		}
	}
}

func readmeGoExample(readme, heading string) (string, error) {
	start := strings.Index(readme, heading)
	if start < 0 {
		return "", fmt.Errorf("README is missing heading %q", heading)
	}
	fence := strings.Index(readme[start:], "```go\n")
	if fence < 0 {
		return "", fmt.Errorf("README section %q has no Go block", heading)
	}
	start += fence + len("```go\n")
	end := strings.Index(readme[start:], "\n```")
	if end < 0 {
		return "", fmt.Errorf("README section %q has an unterminated Go block", heading)
	}
	return readme[start : start+end], nil
}

func TestLiTtermReconnectsAcrossBackendInstances(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell wrapper is POSIX-only")
	}

	socketDir := t.TempDir()
	binary := writeLiTtermHelper(t)
	first := newLiTtermBackend(t, binary, socketDir)
	spec := terminal.Spec{
		ID:        "persistent",
		Owner:     "conformance",
		Command:   "/bin/sh",
		Directory: socketDir,
		Size:      terminal.Size{Rows: 24, Columns: 80},
		Backend:   "litterm",
	}
	if _, err := first.Start(context.Background(), spec); err != nil {
		t.Fatalf("Start: %v", err)
	}
	attachment, err := first.Attach(context.Background(), spec.ID, false)
	if err != nil {
		t.Fatalf("first Attach: %v", err)
	}
	if err := attachment.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}

	second := newLiTtermBackend(t, binary, socketDir)
	session, err := second.Inspect(context.Background(), spec.ID)
	if err != nil {
		t.Fatalf("Inspect from new backend: %v", err)
	}
	if session.ID != spec.ID || session.State != terminal.StateDetached {
		t.Fatalf("recovered session = %#v", session)
	}
	reconnected, err := second.Attach(context.Background(), spec.ID, false)
	if err != nil {
		t.Fatalf("reconnect Attach: %v", err)
	}
	if err := reconnected.Close(); err != nil {
		t.Fatalf("reconnect Close: %v", err)
	}
	if err := second.Kill(context.Background(), spec.ID); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	if _, err := second.Inspect(context.Background(), spec.ID); !errors.Is(err, terminal.ErrNotFound) {
		t.Fatalf("Inspect after Kill = %v, want ErrNotFound", err)
	}
}

func newLiTtermBackend(t *testing.T, binary, socketDir string) *litterm.Backend {
	t.Helper()
	backend, err := litterm.New(litterm.Options{
		Binary:       binary,
		SocketDir:    socketDir,
		PollInterval: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	return backend
}

func writeLiTtermHelper(t *testing.T) string {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "litterm")
	script := fmt.Sprintf("#!/bin/sh\n%s=1 exec %s -test.run '^TestLiTtermHelperProcess$' -- \"$@\"\n",
		liTtermHelperEnvironment, shellQuote(executable))
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}

func TestLiTtermHelperProcess(t *testing.T) {
	if os.Getenv(liTtermHelperEnvironment) != "1" {
		return
	}
	arguments := os.Args
	for len(arguments) > 0 && arguments[0] != "--" {
		arguments = arguments[1:]
	}
	if len(arguments) == 0 || runLiTtermHelper(arguments[1:]) != nil {
		os.Exit(2)
	}
	os.Exit(0)
}

type fakeRegistryEntry struct {
	Name    string `json:"name"`
	PID     int64  `json:"pid"`
	Epoch   int64  `json:"epoch"`
	CWD     string `json:"cwd"`
	Command string `json:"command"`
}

func runLiTtermHelper(arguments []string) error {
	registryPath := filepath.Join(os.Getenv("LITTERM_SOCKET_DIR"), "registry.json")
	entries, err := readFakeRegistry(registryPath)
	if err != nil {
		return err
	}
	switch {
	case len(arguments) == 1 && arguments[0] == "--json":
		return json.NewEncoder(os.Stdout).Encode(entries)
	case len(arguments) >= 3 && arguments[0] == "-n":
		entries = append(entries, fakeRegistryEntry{
			Name: arguments[1], PID: int64(os.Getpid()), Epoch: time.Now().Unix(),
			CWD: mustWorkingDirectory(), Command: arguments[2],
		})
		return writeFakeRegistry(registryPath, entries)
	case len(arguments) >= 4 && arguments[0] == "-A" && arguments[1] == "-E":
		_, err := io.Copy(io.Discard, os.Stdin)
		return err
	case len(arguments) == 2 && arguments[0] == "-k":
		kept := entries[:0]
		for _, entry := range entries {
			if entry.Name != arguments[1] {
				kept = append(kept, entry)
			}
		}
		return writeFakeRegistry(registryPath, kept)
	default:
		return fmt.Errorf("unsupported arguments: %q", arguments)
	}
}

func readFakeRegistry(path string) ([]fakeRegistryEntry, error) {
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return []fakeRegistryEntry{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	var entries []fakeRegistryEntry
	if err := json.NewDecoder(file).Decode(&entries); err != nil {
		return nil, err
	}
	return entries, nil
}

func writeFakeRegistry(path string, entries []fakeRegistryEntry) error {
	file, err := os.CreateTemp(filepath.Dir(path), "registry-*")
	if err != nil {
		return err
	}
	temporary := file.Name()
	// After a successful rename the temporary name no longer exists.
	defer func() { _ = os.Remove(temporary) }()
	if err := json.NewEncoder(file).Encode(entries); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(temporary, path)
}

func mustWorkingDirectory() string {
	directory, err := os.Getwd()
	if err != nil {
		os.Exit(2)
	}
	return directory
}
