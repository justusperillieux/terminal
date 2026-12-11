package litterm

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"unicode/utf8"

	terminal "github.com/justusperillieux/terminal"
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
	token, err := decoder.Token()
	if err != nil || token != json.Delim('[') {
		return nil, invalidRegistryError()
	}
	entries := make([]registryEntry, 0)
	for decoder.More() {
		entry, err := parseRegistryEntry(decoder)
		if err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	token, err = decoder.Token()
	if err != nil || token != json.Delim(']') {
		return nil, invalidRegistryError()
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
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

func parseRegistryEntry(decoder *json.Decoder) (registryEntry, error) {
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return registryEntry{}, invalidRegistryError()
	}
	const (
		nameField uint8 = 1 << iota
		pidField
		epochField
		cwdField
		commandField
		allFields = nameField | pidField | epochField | cwdField | commandField
	)
	var entry registryEntry
	var seen uint8
	for decoder.More() {
		fieldToken, err := decoder.Token()
		field, ok := fieldToken.(string)
		if err != nil || !ok {
			return registryEntry{}, invalidRegistryError()
		}
		var bit uint8
		var target any
		switch field {
		case "name":
			bit, target = nameField, &entry.Name
		case "pid":
			bit, target = pidField, &entry.PID
		case "epoch":
			bit, target = epochField, &entry.Epoch
		case "cwd":
			bit, target = cwdField, &entry.CWD
		case "command":
			bit, target = commandField, &entry.Command
		default:
			return registryEntry{}, invalidRegistryError()
		}
		if seen&bit != 0 {
			return registryEntry{}, invalidRegistryError()
		}
		if err := decodeRegistryValue(decoder, target); err != nil {
			return registryEntry{}, err
		}
		seen |= bit
	}
	token, err = decoder.Token()
	if err != nil || token != json.Delim('}') || seen != allFields {
		return registryEntry{}, invalidRegistryError()
	}
	return entry, nil
}

func decodeRegistryValue(decoder *json.Decoder, target any) error {
	var raw json.RawMessage
	if err := decoder.Decode(&raw); err != nil || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return invalidRegistryError()
	}
	if err := json.Unmarshal(raw, target); err != nil {
		return invalidRegistryError()
	}
	return nil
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
