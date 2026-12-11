package transfer_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	lifecycle "github.com/justusperillieux/lifecycle"
	"github.com/justusperillieux/lifecycle/handoff"

	terminal "github.com/justusperillieux/terminal"
	"github.com/justusperillieux/terminal/transfer"
)

func TestHandoffRoundTripPreservesReconnectableSession(t *testing.T) {
	want := handoffSession()
	artifact, err := (transfer.Exporter{}).Export(context.Background(), want)
	if err != nil {
		t.Fatal(err)
	}
	if artifact.MediaType != transfer.MediaType || artifact.Version != 1 || artifact.Metadata["session_id"] != string(want.ID) {
		t.Fatalf("artifact = %#v", artifact)
	}

	got, err := (transfer.Adopter{}).Adopt(context.Background(), artifact)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != want.ID || got.Version != want.Version || got.Locator != want.Locator || got.AttachEpoch != want.AttachEpoch || len(got.Spec.Env) != 0 {
		t.Fatalf("Adopt() = %#v, want %#v", got, want)
	}
	if want.Spec.Env["API_TOKEN"] != "must-not-transfer" {
		t.Fatal("Adopt() result aliases source session")
	}
	if strings.Contains(string(artifact.Data), "API_TOKEN") || strings.Contains(string(artifact.Data), "must-not-transfer") {
		t.Fatal("artifact contains explicit session environment")
	}
}

func TestHandoffRejectsTamperedSession(t *testing.T) {
	artifact, err := (transfer.Exporter{}).Export(context.Background(), handoffSession())
	if err != nil {
		t.Fatal(err)
	}
	artifact.Data[0] ^= 1
	if _, err := (transfer.Adopter{}).Adopt(context.Background(), artifact); !errors.Is(err, lifecycle.ErrIntegrity) {
		t.Fatalf("Adopt() error = %v, want ErrIntegrity", err)
	}
}

func TestHandoffRejectsIncompatibleEnvelopeAndSession(t *testing.T) {
	valid, err := (transfer.Exporter{}).Export(context.Background(), handoffSession())
	if err != nil {
		t.Fatal(err)
	}
	tests := map[string]handoff.Artifact{}
	tests["media type"], _ = handoff.NewArtifact("application/octet-stream", 1, valid.Data, valid.Metadata)
	tests["version"], _ = handoff.NewArtifact(transfer.MediaType, 2, valid.Data, valid.Metadata)
	tests["metadata"], _ = handoff.NewArtifact(transfer.MediaType, 1, valid.Data, map[string]string{"session_id": "other"})

	for name, artifact := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := (transfer.Adopter{}).Adopt(context.Background(), artifact); !errors.Is(err, lifecycle.ErrInvalidArtifact) {
				t.Fatalf("Adopt() error = %v, want ErrInvalidArtifact", err)
			}
		})
	}

	for _, state := range []terminal.State{terminal.StateStarting, terminal.StateStopping, terminal.StateExited, terminal.StateFailed} {
		t.Run(string(state), func(t *testing.T) {
			session := handoffSession()
			session.State = state
			if _, err := (transfer.Exporter{}).Export(context.Background(), session); !errors.Is(err, lifecycle.ErrInvalidArtifact) {
				t.Fatalf("Export() error = %v, want ErrInvalidArtifact", err)
			}
		})
	}

	missingLocator := handoffSession()
	missingLocator.Locator = ""
	if _, err := (transfer.Exporter{}).Export(context.Background(), missingLocator); !errors.Is(err, lifecycle.ErrInvalidArtifact) {
		t.Fatalf("Export() error = %v, want ErrInvalidArtifact", err)
	}

	activeResize := handoffSession()
	activeResize.ResizeLease = 9
	if _, err := (transfer.Exporter{}).Export(context.Background(), activeResize); !errors.Is(err, lifecycle.ErrInvalidArtifact) {
		t.Fatalf("Export() error = %v, want ErrInvalidArtifact", err)
	}
}

func TestHandoffHonorsCancellationAndDoesNotLeakAmbientEnvironment(t *testing.T) {
	t.Setenv("GO_TERMINAL_HANDOFF_SECRET", "must-not-transfer")
	artifact, err := (transfer.Exporter{}).Export(context.Background(), handoffSession())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(artifact.Data), "must-not-transfer") {
		t.Fatal("artifact contains ambient environment")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := (transfer.Exporter{}).Export(ctx, handoffSession()); !errors.Is(err, context.Canceled) {
		t.Fatalf("Export() error = %v, want context cancellation", err)
	}
	if _, err := (transfer.Adopter{}).Adopt(ctx, artifact); !errors.Is(err, context.Canceled) {
		t.Fatalf("Adopt() error = %v, want context cancellation", err)
	}
}

func handoffSession() terminal.Session {
	now := time.Date(2026, time.July, 17, 12, 0, 0, 0, time.UTC)
	spec := terminal.Spec{
		ID: "term-1", Owner: "owner", Backend: "litterm",
		Command: "/bin/sh", Directory: "/tmp", Args: []string{"-l"},
		Env:  map[string]string{"API_TOKEN": "must-not-transfer"},
		Size: terminal.Size{Rows: 24, Columns: 80},
	}
	return terminal.Session{
		ID: spec.ID, Version: 3, Owner: spec.Owner, Backend: spec.Backend,
		Locator: "term-1", Spec: spec, State: terminal.StateDetached, PID: 42,
		AttachEpoch: 7, CreatedAt: now, UpdatedAt: now,
	}
}
