package litterm

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"unicode/utf8"

	terminal "github.com/justusschock/go-terminal"
)

const registryOutputLimit int64 = 4 * 1024 * 1024

type registryEntry struct {
	Name    terminal.SessionID `json:"name"`
	PID     int64              `json:"pid"`
	Epoch   int64              `json:"epoch"`
	CWD     string             `json:"cwd"`
	Command string             `json:"command"`
}

func parseRegistry(output []byte) ([]registryEntry, error) {
	if int64(len(output)) > registryOutputLimit || !utf8.Valid(output) {
		return nil, invalidRegistryError()
	}
	decoder := json.NewDecoder(bytes.NewReader(output))
	decoder.DisallowUnknownFields()
	var entries []registryEntry
	if err := decoder.Decode(&entries); err != nil {
		return nil, invalidRegistryError()
	}
	if entries == nil {
		return nil, invalidRegistryError()
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, invalidRegistryError()
	}
	names := make(map[terminal.SessionID]struct{}, len(entries))
	for _, entry := range entries {
		if err := validateRegistryEntry(entry); err != nil {
			return nil, err
		}
		if _, duplicate := names[entry.Name]; duplicate {
			return nil, invalidRegistryError()
		}
		names[entry.Name] = struct{}{}
	}
	return entries, nil
}

func validateRegistryEntry(entry registryEntry) error {
	if err := entry.Name.Validate(); err != nil || entry.PID <= 0 || entry.Epoch < 0 {
		return invalidRegistryError()
	}
	if !validRegistryText(entry.CWD) || !validRegistryText(entry.Command) {
		return invalidRegistryError()
	}
	return nil
}

func validRegistryText(value string) bool {
	return utf8.ValidString(value) && !strings.ContainsRune(value, '\x00')
}

func invalidRegistryError() error {
	return errors.Join(terminal.ErrInvalidSpec, errors.New("litterm: invalid registry output"))
}
