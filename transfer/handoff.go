// Package transfer converts reconnectable terminal session metadata to and
// from integrity-protected lifecycle handoff artifacts.
package transfer

import (
	"bytes"
	"context"
	"encoding/json"
	"io"

	lifecycle "github.com/justusperillieux/lifecycle"
	"github.com/justusperillieux/lifecycle/handoff"

	terminal "github.com/justusperillieux/terminal"
)

const (
	// MediaType identifies the canonical terminal session handoff payload.
	MediaType       = "application/vnd.justusperillieux.terminal-session+json"
	artifactVersion = 1
)

// Exporter creates lifecycle handoff artifacts from durable terminal sessions.
type Exporter struct{}

// Export serializes only the supplied session metadata into a canonical JSON
// artifact. It does not capture ambient process state or live terminal data.
func (Exporter) Export(ctx context.Context, session terminal.Session) (handoff.Artifact, error) {
	if cause := context.Cause(ctx); cause != nil {
		return handoff.Artifact{}, cause
	}
	if err := validateReconnectable(session); err != nil {
		return handoff.Artifact{}, err
	}
	owned := session.Clone()
	owned.Spec.Env = nil
	data, err := json.Marshal(owned)
	if err != nil {
		return handoff.Artifact{}, lifecycle.ErrInvalidArtifact
	}
	if cause := context.Cause(ctx); cause != nil {
		return handoff.Artifact{}, cause
	}
	return handoff.NewArtifact(
		MediaType,
		artifactVersion,
		data,
		map[string]string{"session_id": string(session.ID)},
	)
}

// Adopter validates and decodes reconnectable terminal session artifacts.
type Adopter struct{}

// Adopt verifies artifact integrity and returns independently owned session
// metadata suitable for reconnecting to an existing backend session.
func (Adopter) Adopt(ctx context.Context, artifact handoff.Artifact) (terminal.Session, error) {
	if cause := context.Cause(ctx); cause != nil {
		return terminal.Session{}, cause
	}
	if err := artifact.Validate(); err != nil {
		return terminal.Session{}, err
	}
	if artifact.MediaType != MediaType || artifact.Version != artifactVersion || len(artifact.Metadata) != 1 {
		return terminal.Session{}, lifecycle.ErrInvalidArtifact
	}

	decoder := json.NewDecoder(bytes.NewReader(artifact.Data))
	decoder.DisallowUnknownFields()
	var session terminal.Session
	if err := decoder.Decode(&session); err != nil {
		return terminal.Session{}, lifecycle.ErrInvalidArtifact
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return terminal.Session{}, lifecycle.ErrInvalidArtifact
	}
	canonical, err := json.Marshal(session)
	if err != nil || !bytes.Equal(canonical, artifact.Data) {
		return terminal.Session{}, lifecycle.ErrInvalidArtifact
	}
	if err := validateReconnectable(session); err != nil {
		return terminal.Session{}, lifecycle.ErrInvalidArtifact
	}
	if artifact.Metadata["session_id"] != string(session.ID) || len(session.Spec.Env) != 0 {
		return terminal.Session{}, lifecycle.ErrInvalidArtifact
	}
	if cause := context.Cause(ctx); cause != nil {
		return terminal.Session{}, cause
	}
	return session.Clone(), nil
}

func validateReconnectable(session terminal.Session) error {
	if err := session.Validate(); err != nil {
		return lifecycle.ErrInvalidArtifact
	}
	if session.Locator == "" || session.ResizeLease != 0 {
		return lifecycle.ErrInvalidArtifact
	}
	if session.State != terminal.StateRunning && session.State != terminal.StateDetached {
		return lifecycle.ErrInvalidArtifact
	}
	return nil
}

var _ handoff.Exporter[terminal.Session] = Exporter{}
var _ handoff.Adopter[terminal.Session] = Adopter{}
