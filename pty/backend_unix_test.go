//go:build linux || darwin

package pty_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	terminal "github.com/justusperillieux/terminal"
	terminalpty "github.com/justusperillieux/terminal/pty"
)

const operationTimeout = 10 * time.Second

var _ terminal.Backend = (*terminalpty.Backend)(nil)

type readResult struct {
	data []byte
	err  error
}

func TestBackendStartsInteractivePTYAndReportsExit(t *testing.T) {
	fixed := time.Date(2026, time.July, 16, 12, 30, 0, 0, time.FixedZone("west", -7*60*60))
	backend := terminalpty.New(func() time.Time { return fixed })
	session, err := backend.Start(context.Background(), testSpec("pty-interactive", `stty -echo; read value; printf 'got:%s' "$value"`))
	if err != nil {
		t.Fatal(err)
	}
	if err := session.Validate(); err != nil {
		t.Fatalf("invalid session: %v (%#v)", err, session)
	}
	if session.PID <= 0 || session.Locator == "" || session.State != terminal.StateRunning {
		t.Fatalf("incomplete running session: %#v", session)
	}
	if session.CreatedAt.Location() != time.UTC || session.UpdatedAt.Location() != time.UTC {
		t.Fatalf("timestamps are not UTC: created=%v updated=%v", session.CreatedAt, session.UpdatedAt)
	}

	attachment, err := backend.Attach(context.Background(), session.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := attachment.Resize(context.Background(), terminal.Size{Rows: 40, Columns: 120}); err != nil {
		t.Fatal(err)
	}
	if _, err := attachment.Write([]byte("hello\n")); err != nil {
		t.Fatal(err)
	}
	output, err := readAll(t, attachment)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(output, []byte("got:hello")) {
		t.Fatalf("output %q does not contain response", output)
	}

	exit := receiveExit(t, attachment.Done())
	if exit.Code != 0 || exit.Signal != "" || exit.Err != "" {
		t.Fatalf("unexpected exit: %#v", exit)
	}
	if exit.At.Location() != time.UTC {
		t.Fatalf("exit time is not UTC: %v", exit.At)
	}
	assertDoneClosed(t, attachment.Done())

	inspected, err := backend.Inspect(context.Background(), session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if inspected.State != terminal.StateExited || inspected.Exit == nil || *inspected.Exit != exit {
		t.Fatalf("exit not recorded: %#v", inspected)
	}
}

func TestBackendValidatesAndOwnsSpecsAndSessions(t *testing.T) {
	backend := terminalpty.New(nil)

	invalid := []struct {
		name string
		spec terminal.Spec
		want error
	}{
		{name: "root spec", spec: func() terminal.Spec {
			spec := testSpec("bad-owner", "read value")
			spec.Owner = ""
			return spec
		}(), want: terminal.ErrInvalidSpec},
		{name: "size", spec: func() terminal.Spec {
			spec := testSpec("bad-size", "read value")
			spec.Size.Rows = 0
			return spec
		}(), want: terminal.ErrInvalidSize},
		{name: "backend", spec: func() terminal.Spec {
			spec := testSpec("bad-backend", "read value")
			spec.Backend = "other"
			return spec
		}(), want: terminal.ErrInvalidSpec},
	}
	for _, test := range invalid {
		t.Run(test.name, func(t *testing.T) {
			if _, err := backend.Start(context.Background(), test.spec); !errors.Is(err, test.want) {
				t.Fatalf("Start error = %v, want %v", err, test.want)
			}
		})
	}

	spec := testSpec("owned", `stty -echo; read value; printf '%s:%s' "$PTY_OWNED" "$1"`)
	spec.Args = append(spec.Args, "ignored-zero", "original-argument")
	spec.Env["PTY_OWNED"] = "original-environment"
	session, err := backend.Start(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	spec.Args[3] = "mutated-argument"
	spec.Env["PTY_OWNED"] = "mutated-environment"
	session.Spec.Args[3] = "mutated-return"
	session.Spec.Env["PTY_OWNED"] = "mutated-return"

	inspected, err := backend.Inspect(context.Background(), session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := inspected.Spec.Args[3]; got != "original-argument" {
		t.Fatalf("owned argument = %q", got)
	}
	if got := inspected.Spec.Env["PTY_OWNED"]; got != "original-environment" {
		t.Fatalf("owned environment = %q", got)
	}
	inspected.Spec.Args[3] = "mutated-inspection"
	inspected.Spec.Env["PTY_OWNED"] = "mutated-inspection"

	attachment, err := backend.Attach(context.Background(), session.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := attachment.Write([]byte("continue\n")); err != nil {
		t.Fatal(err)
	}
	output, err := readAll(t, attachment)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(output, []byte("original-environment:original-argument")) {
		t.Fatalf("process did not receive owned spec: %q", output)
	}
	receiveExit(t, attachment.Done())

	again, err := backend.Inspect(context.Background(), session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if again.Spec.Args[3] != "original-argument" || again.Spec.Env["PTY_OWNED"] != "original-environment" {
		t.Fatalf("inspection aliases backend state: %#v", again.Spec)
	}

	missing := testSpec("reservation-cleanup", "read value")
	missing.Command = "/definitely/missing/go-terminal-command"
	if _, err := backend.Start(context.Background(), missing); err == nil {
		t.Fatal("missing executable unexpectedly started")
	}
	valid := testSpec("reservation-cleanup", "stty -echo; read value")
	cleaned, err := backend.Start(context.Background(), valid)
	if err != nil {
		t.Fatalf("failed start retained ID reservation: %v", err)
	}
	if err := backend.Kill(context.Background(), cleaned.ID); err != nil {
		t.Fatal(err)
	}
	waitForExitedSession(t, backend, cleaned.ID)
}

func TestBackendRejectsConcurrentDuplicateStarts(t *testing.T) {
	backend := terminalpty.New(time.Now)
	spec := testSpec("duplicate", "stty -echo; read value")

	const attempts = 12
	results := make(chan struct {
		session terminal.Session
		err     error
	}, attempts)
	var start sync.WaitGroup
	start.Add(1)
	var workers sync.WaitGroup
	workers.Add(attempts)
	for range attempts {
		go func() {
			defer workers.Done()
			start.Wait()
			session, err := backend.Start(context.Background(), spec)
			results <- struct {
				session terminal.Session
				err     error
			}{session: session, err: err}
		}()
	}
	start.Done()
	workers.Wait()
	close(results)

	var winner terminal.Session
	successes := 0
	for result := range results {
		if result.err == nil {
			successes++
			winner = result.session
			continue
		}
		if !errors.Is(result.err, terminal.ErrConflict) {
			t.Fatalf("duplicate Start error = %v", result.err)
		}
	}
	if successes != 1 {
		t.Fatalf("successful starts = %d, want 1", successes)
	}
	if err := backend.Kill(context.Background(), winner.ID); err != nil {
		t.Fatal(err)
	}
	waitForExitedSession(t, backend, winner.ID)
}

func TestBackendAttachmentOwnershipDetachAndDone(t *testing.T) {
	backend := terminalpty.New(time.Now)
	session, err := backend.Start(context.Background(), testSpec("attachments", `stty -echo; read value; [ "$value" = quit ]`))
	if err != nil {
		t.Fatal(err)
	}

	writer, err := backend.Attach(context.Background(), session.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	readonlyOne, err := backend.Attach(context.Background(), session.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	readonlyTwo, err := backend.Attach(context.Background(), session.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := readonlyOne.Write([]byte("forbidden")); !errors.Is(err, terminal.ErrUnsupported) {
		t.Fatalf("read-only Write error = %v", err)
	}
	if err := readonlyOne.Resize(context.Background(), terminal.Size{Rows: 30, Columns: 90}); !errors.Is(err, terminal.ErrUnsupported) {
		t.Fatalf("read-only Resize error = %v", err)
	}
	if _, err := backend.Attach(context.Background(), session.ID, false); !errors.Is(err, terminal.ErrConflict) {
		t.Fatalf("second writer error = %v", err)
	}

	detachedDone := writer.Done()
	if detachedDone != writer.Done() {
		t.Fatal("Done returned different channels")
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("repeated Close: %v", err)
	}
	if _, err := writer.Write([]byte("closed")); !errors.Is(err, terminal.ErrDetached) {
		t.Fatalf("closed Write error = %v", err)
	}
	if err := writer.Resize(context.Background(), terminal.Size{Rows: 30, Columns: 90}); !errors.Is(err, terminal.ErrDetached) {
		t.Fatalf("closed Resize error = %v", err)
	}
	assertDonePending(t, detachedDone)

	if err := readonlyOne.Close(); err != nil {
		t.Fatal(err)
	}
	if err := readonlyTwo.Close(); err != nil {
		t.Fatal(err)
	}
	detached, err := backend.Inspect(context.Background(), session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if detached.State != terminal.StateDetached {
		t.Fatalf("state after last detach = %q", detached.State)
	}

	reconnected, err := backend.Attach(context.Background(), session.ID, false)
	if err != nil {
		t.Fatalf("writer slot was not released: %v", err)
	}
	running, err := backend.Inspect(context.Background(), session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if running.State != terminal.StateRunning || running.AttachEpoch != 4 {
		t.Fatalf("reconnected session = %#v", running)
	}
	if _, err := reconnected.Write([]byte("quit\n")); err != nil {
		t.Fatal(err)
	}

	exitOne := receiveExit(t, detachedDone)
	exitTwo := receiveExit(t, readonlyOne.Done())
	exitThree := receiveExit(t, readonlyTwo.Done())
	exitFour := receiveExit(t, reconnected.Done())
	if exitOne != exitTwo || exitOne != exitThree || exitOne != exitFour {
		t.Fatalf("attachment exits differ: %#v %#v %#v %#v", exitOne, exitTwo, exitThree, exitFour)
	}
	exitOne.Err = "locally-mutated"
	if exitTwo.Err != "" {
		t.Fatalf("Done results alias: %#v", exitTwo)
	}
	assertDoneClosed(t, detachedDone)
}

func TestBackendFansOutIndependentOutput(t *testing.T) {
	backend := terminalpty.New(time.Now)
	session, err := backend.Start(context.Background(), testSpec("fanout", `stty -echo; read value; printf 'fanout:%s' "$value"`))
	if err != nil {
		t.Fatal(err)
	}
	first, err := backend.Attach(context.Background(), session.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	second, err := backend.Attach(context.Background(), session.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	writer, err := backend.Attach(context.Background(), session.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	firstRead := readAllAsync(first)
	secondRead := readAllAsync(second)
	if _, err := writer.Write([]byte("shared\n")); err != nil {
		t.Fatal(err)
	}

	firstResult := receiveRead(t, firstRead)
	secondResult := receiveRead(t, secondRead)
	if firstResult.err != nil || secondResult.err != nil {
		t.Fatalf("fanout errors: first=%v second=%v", firstResult.err, secondResult.err)
	}
	for name, output := range map[string][]byte{"first": firstResult.data, "second": secondResult.data} {
		if !bytes.Contains(output, []byte("fanout:shared")) {
			t.Fatalf("%s output = %q", name, output)
		}
	}
	if !bytes.Equal(firstResult.data, secondResult.data) {
		t.Fatalf("readers competed: first=%q second=%q", firstResult.data, secondResult.data)
	}
	receiveExit(t, first.Done())
	receiveExit(t, second.Done())
	receiveExit(t, writer.Done())
}

func TestBackendSlowReaderDoesNotStallOrSilentlyLoseOutput(t *testing.T) {
	backend := terminalpty.New(time.Now)
	const chunks = 24
	const chunkBytes = 16 * 1024
	script := fmt.Sprintf(`stty -echo; read value; i=0; while [ "$i" -lt %d ]; do dd if=/dev/zero bs=%d count=1 2>/dev/null; i=$((i+1)); sleep 0.005; done; printf END; read finish`, chunks, chunkBytes)
	session, err := backend.Start(context.Background(), testSpec("slow-reader", script))
	if err != nil {
		t.Fatal(err)
	}
	slow, err := backend.Attach(context.Background(), session.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	fast, err := backend.Attach(context.Background(), session.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	writer, err := backend.Attach(context.Background(), session.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write([]byte("begin\n")); err != nil {
		t.Fatal(err)
	}

	fastOutput := readUntil(t, fast, []byte("END"))
	if got := bytes.Count(fastOutput, []byte{0}); got != chunks*chunkBytes {
		t.Fatalf("fast reader received %d NUL bytes, want %d", got, chunks*chunkBytes)
	}
	if !bytes.Contains(fastOutput, []byte("END")) {
		t.Fatal("fast reader missed final marker")
	}

	var replacement terminal.Attachment
	deadline := time.Now().Add(time.Second)
	for {
		replacement, err = backend.Attach(context.Background(), session.ID, false)
		if err == nil {
			break
		}
		if !errors.Is(err, terminal.ErrConflict) || time.Now().After(deadline) {
			t.Fatalf("overflow did not release writable slot: %v", err)
		}
		time.Sleep(time.Millisecond)
	}
	if writerOutput, writerErr := readAll(t, writer); !errors.Is(writerErr, terminal.ErrDetached) {
		t.Fatalf("overflowed writer error = %v; output bytes = %d", writerErr, len(writerOutput))
	}
	if _, err := replacement.Write([]byte("finish\n")); err != nil {
		t.Fatal(err)
	}

	slowOutput, slowErr := readAll(t, slow)
	if !errors.Is(slowErr, terminal.ErrDetached) {
		t.Fatalf("slow reader error = %v; output bytes = %d", slowErr, len(slowOutput))
	}
	if bytes.Count(slowOutput, []byte{0}) >= chunks*chunkBytes {
		t.Fatal("slow reader was not bounded")
	}
	if exit := receiveExit(t, slow.Done()); exit.Code != 0 {
		t.Fatalf("detached slow reader exit = %#v", exit)
	}
	receiveExit(t, fast.Done())
	receiveExit(t, writer.Done())
	receiveExit(t, replacement.Done())
}

func TestBackendConcurrentCloseBroadcastAndExit(t *testing.T) {
	backend := terminalpty.New(time.Now)
	const chunks = 64
	const chunkBytes = 1024
	script := fmt.Sprintf(`stty -echo; read value; dd if=/dev/zero bs=%d count=%d 2>/dev/null; printf END`, chunkBytes, chunks)

	for index := range 10 {
		id := terminal.SessionID(fmt.Sprintf("close-race-%02d", index))
		session, err := backend.Start(context.Background(), testSpec(id, script))
		if err != nil {
			t.Fatal(err)
		}
		closing, err := backend.Attach(context.Background(), session.ID, true)
		if err != nil {
			t.Fatal(err)
		}
		survivor, err := backend.Attach(context.Background(), session.ID, true)
		if err != nil {
			t.Fatal(err)
		}
		writer, err := backend.Attach(context.Background(), session.ID, false)
		if err != nil {
			t.Fatal(err)
		}
		survivorRead := readAllAsync(survivor)
		if _, err := writer.Write([]byte("begin\n")); err != nil {
			t.Fatal(err)
		}

		var closers sync.WaitGroup
		closers.Add(4)
		for range 4 {
			go func() {
				defer closers.Done()
				for range 8 {
					if err := closing.Close(); err != nil {
						t.Errorf("Close: %v", err)
					}
				}
			}()
		}
		closers.Wait()
		closingOutput, closingErr := readAll(t, closing)
		if closingErr != nil && !errors.Is(closingErr, terminal.ErrDetached) {
			t.Fatalf("closed stream error = %v; output bytes = %d", closingErr, len(closingOutput))
		}

		result := receiveRead(t, survivorRead)
		if result.err != nil {
			t.Fatalf("surviving reader failed: %v", result.err)
		}
		if got := bytes.Count(result.data, []byte{0}); got != chunks*chunkBytes {
			t.Fatalf("surviving reader received %d NUL bytes, want %d", got, chunks*chunkBytes)
		}
		if !bytes.Contains(result.data, []byte("END")) {
			t.Fatal("surviving reader missed final marker")
		}
		receiveExit(t, closing.Done())
		receiveExit(t, survivor.Done())
		receiveExit(t, writer.Done())
	}
}

func TestBackendCloseUnblocksIOAndReleasesWriter(t *testing.T) {
	backend := terminalpty.New(time.Now)
	session, err := backend.Start(context.Background(), testSpec("close-io", `stty -echo -icanon; printf READY; sleep 30`))
	if err != nil {
		t.Fatal(err)
	}
	first, err := backend.Attach(context.Background(), session.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if output := readUntil(t, first, []byte("READY")); !bytes.Contains(output, []byte("READY")) {
		t.Fatalf("terminal did not become ready: %q", output)
	}

	readStarted := make(chan struct{})
	readFinished := make(chan error, 1)
	go func() {
		close(readStarted)
		buffer := make([]byte, 1)
		_, err := first.Read(buffer)
		readFinished <- err
	}()
	<-readStarted
	assertStillBlocked(t, readFinished, "Read")
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if err := receiveError(t, readFinished); !errors.Is(err, terminal.ErrDetached) {
		t.Fatalf("unblocked Read error = %v", err)
	}

	second, err := backend.Attach(context.Background(), session.ID, false)
	if err != nil {
		t.Fatalf("writer slot not synchronously released: %v", err)
	}
	largeWrite := bytes.Repeat([]byte("x"), 4<<20)
	writeFinished := make(chan error, 1)
	go func() {
		_, err := second.Write(largeWrite)
		writeFinished <- err
	}()
	assertStillBlocked(t, writeFinished, "Write")
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	if err := receiveError(t, writeFinished); !errors.Is(err, terminal.ErrDetached) {
		t.Fatalf("unblocked Write error = %v", err)
	}
	third, err := backend.Attach(context.Background(), session.ID, false)
	if err != nil {
		t.Fatalf("writer slot retained by blocked Write: %v", err)
	}
	if err := backend.Kill(context.Background(), session.ID); err != nil {
		t.Fatal(err)
	}
	receiveExit(t, first.Done())
	receiveExit(t, second.Done())
	receiveExit(t, third.Done())
}

func TestBackendHonorsCanceledContextsBeforeSideEffects(t *testing.T) {
	backend := terminalpty.New(time.Now)
	canceled, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := backend.Start(canceled, testSpec("canceled-start", "read value")); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Start error = %v", err)
	}
	sessions, err := backend.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 0 {
		t.Fatalf("canceled Start changed state: %#v", sessions)
	}

	session, err := backend.Start(context.Background(), testSpec("context", "stty -echo; read value"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backend.Inspect(canceled, session.ID); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Inspect error = %v", err)
	}
	if _, err := backend.List(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled List error = %v", err)
	}
	if _, err := backend.Attach(canceled, session.ID, false); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Attach error = %v", err)
	}
	if err := backend.Signal(canceled, session.ID, "not-a-signal"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Signal error = %v", err)
	}
	if err := backend.Kill(canceled, session.ID); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Kill error = %v", err)
	}

	attachment, err := backend.Attach(context.Background(), session.ID, false)
	if err != nil {
		t.Fatalf("canceled Attach reserved writer: %v", err)
	}
	if err := attachment.Resize(canceled, terminal.Size{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Resize error = %v", err)
	}
	if err := attachment.Resize(context.Background(), terminal.Size{Rows: 30, Columns: 100}); err != nil {
		t.Fatalf("canceled Resize changed attachment: %v", err)
	}
	if err := backend.Kill(context.Background(), session.ID); err != nil {
		t.Fatal(err)
	}
	receiveExit(t, attachment.Done())

	commandContext, commandCancel := context.WithCancel(context.Background())
	contextSession, err := backend.Start(commandContext, testSpec("command-context", "stty -echo; read value"))
	if err != nil {
		t.Fatal(err)
	}
	contextAttachment, err := backend.Attach(context.Background(), contextSession.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	commandCancel()
	if exit := receiveExit(t, contextAttachment.Done()); exit.Signal == "" {
		t.Fatalf("command context did not terminate process: %#v", exit)
	}
}

func TestBackendNormalizesExitSignalsAndKillIsIdempotent(t *testing.T) {
	t.Run("exit code", func(t *testing.T) {
		backend := terminalpty.New(time.Now)
		session, err := backend.Start(context.Background(), testSpec("exit-code", "stty -echo; read value; exit 7"))
		if err != nil {
			t.Fatal(err)
		}
		attachment, err := backend.Attach(context.Background(), session.ID, false)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := attachment.Write([]byte("exit\n")); err != nil {
			t.Fatal(err)
		}
		exit := receiveExit(t, attachment.Done())
		if exit.Code != 7 || exit.Signal != "" || exit.Err != "" {
			t.Fatalf("exit = %#v", exit)
		}
	})

	t.Run("signal and kill", func(t *testing.T) {
		backend := terminalpty.New(time.Now)
		session, err := backend.Start(context.Background(), testSpec("signal", "stty -echo; read value"))
		if err != nil {
			t.Fatal(err)
		}
		attachment, err := backend.Attach(context.Background(), session.ID, true)
		if err != nil {
			t.Fatal(err)
		}
		if err := backend.Signal(context.Background(), session.ID, "kill"); !errors.Is(err, terminal.ErrUnsupported) {
			t.Fatalf("non-portable signal error = %v", err)
		}
		if err := backend.Signal(context.Background(), session.ID, "terminate"); err != nil {
			t.Fatal(err)
		}
		exit := receiveExit(t, attachment.Done())
		if exit.Signal == "" || exit.Code == 0 || exit.Err != "" {
			t.Fatalf("signal exit = %#v", exit)
		}
		if err := backend.Kill(context.Background(), session.ID); err != nil {
			t.Fatalf("Kill after exit: %v", err)
		}
		if err := backend.Kill(context.Background(), session.ID); err != nil {
			t.Fatalf("repeated Kill after exit: %v", err)
		}
	})
}

func TestBackendSignalsTheWholeProcessGroup(t *testing.T) {
	backend := terminalpty.New(time.Now)
	script := `stty -echo; sleep 30 & child=$!; printf 'CHILD:%s\n' "$child"; wait "$child"`
	session, err := backend.Start(context.Background(), testSpec("process-group", script))
	if err != nil {
		t.Fatal(err)
	}
	attachment, err := backend.Attach(context.Background(), session.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	output := readUntil(t, attachment, []byte("\n"))
	match := regexp.MustCompile(`CHILD:([0-9]+)`).FindSubmatch(output)
	if len(match) != 2 {
		t.Fatalf("child PID output = %q", output)
	}
	childPID, err := strconv.Atoi(string(match[1]))
	if err != nil {
		t.Fatal(err)
	}
	if err := backend.Kill(context.Background(), session.ID); err != nil {
		t.Fatal(err)
	}
	if err := backend.Kill(context.Background(), session.ID); err != nil {
		t.Fatalf("concurrent/repeated Kill: %v", err)
	}
	receiveExit(t, attachment.Done())
	waitForProcessGone(t, childPID)
}

func TestBackendListIsSortedAndReturnsDeepCopies(t *testing.T) {
	backend := terminalpty.New(time.Now)
	ids := []terminal.SessionID{"z-last", "a-first", "m-middle"}
	for _, id := range ids {
		if _, err := backend.Start(context.Background(), testSpec(id, "stty -echo; read value")); err != nil {
			t.Fatal(err)
		}
	}
	sessions, err := backend.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != len(ids) {
		t.Fatalf("List length = %d", len(sessions))
	}
	gotIDs := make([]string, len(sessions))
	for index, session := range sessions {
		gotIDs[index] = string(session.ID)
	}
	if !sort.StringsAreSorted(gotIDs) {
		t.Fatalf("List order = %v", gotIDs)
	}
	originalArgument := sessions[0].Spec.Args[1]
	originalEnvironment := sessions[0].Spec.Env["PTY_TEST_ID"]
	sessions[0].Spec.Args[1] = "mutated-list"
	sessions[0].Spec.Env["PTY_TEST_ID"] = "mutated-list"
	again, err := backend.Inspect(context.Background(), sessions[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if again.Spec.Args[1] != originalArgument || again.Spec.Env["PTY_TEST_ID"] != originalEnvironment {
		t.Fatalf("List aliases backend state: %#v", again.Spec)
	}
	for _, id := range ids {
		if err := backend.Kill(context.Background(), id); err != nil {
			t.Fatal(err)
		}
		waitForExitedSession(t, backend, id)
	}
}

func TestBackendRepeatedLifecycleReleasesResources(t *testing.T) {
	baselineFDs, fdCountAvailable := descriptorCount()
	baselineGoroutines := runtime.NumGoroutine()
	backend := terminalpty.New(time.Now)

	for index := range 20 {
		id := terminal.SessionID(fmt.Sprintf("leak-%02d", index))
		session, err := backend.Start(context.Background(), testSpec(id, "stty -echo; read value"))
		if err != nil {
			t.Fatal(err)
		}
		attachment, err := backend.Attach(context.Background(), session.ID, false)
		if err != nil {
			t.Fatal(err)
		}
		if err := attachment.Close(); err != nil {
			t.Fatal(err)
		}
		if err := backend.Kill(context.Background(), session.ID); err != nil {
			t.Fatal(err)
		}
		receiveExit(t, attachment.Done())
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		runtime.GC()
		goroutinesOK := runtime.NumGoroutine() <= baselineGoroutines+4
		fdsOK := true
		if fdCountAvailable {
			current, ok := descriptorCount()
			fdsOK = ok && current <= baselineFDs+3
		}
		if goroutinesOK && fdsOK {
			break
		}
		if time.Now().After(deadline) {
			currentFDs, _ := descriptorCount()
			t.Fatalf("resources not released: goroutines baseline=%d current=%d; fds baseline=%d current=%d", baselineGoroutines, runtime.NumGoroutine(), baselineFDs, currentFDs)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func testSpec(id terminal.SessionID, script string) terminal.Spec {
	return terminal.Spec{
		ID:        id,
		Owner:     "pty-test",
		Command:   "/bin/sh",
		Directory: "/tmp",
		Args:      []string{"-c", script},
		Env:       map[string]string{"PTY_TEST_ID": string(id)},
		Size:      terminal.Size{Rows: 24, Columns: 80},
		Backend:   "pty",
	}
}

func readAll(t *testing.T, reader io.Reader) ([]byte, error) {
	t.Helper()
	returnResult := readAllAsync(reader)
	result := receiveRead(t, returnResult)
	return result.data, result.err
}

func readAllAsync(reader io.Reader) <-chan readResult {
	result := make(chan readResult, 1)
	go func() {
		data, err := io.ReadAll(reader)
		result <- readResult{data: data, err: err}
	}()
	return result
}

func receiveRead(t *testing.T, result <-chan readResult) readResult {
	t.Helper()
	select {
	case value := <-result:
		return value
	case <-time.After(operationTimeout):
		t.Fatal("timed out waiting for terminal output")
		return readResult{}
	}
}

func readUntil(t *testing.T, reader io.Reader, marker []byte) []byte {
	t.Helper()
	result := make(chan readResult, 1)
	go func() {
		var output bytes.Buffer
		buffer := make([]byte, 512)
		for {
			count, err := reader.Read(buffer)
			if count > 0 {
				_, _ = output.Write(buffer[:count])
				if bytes.Contains(output.Bytes(), marker) {
					result <- readResult{data: output.Bytes()}
					return
				}
			}
			if err != nil {
				result <- readResult{data: output.Bytes(), err: err}
				return
			}
		}
	}()
	value := receiveRead(t, result)
	if value.err != nil {
		t.Fatalf("Read before marker %q: %v (output bytes=%d prefix=%q)", marker, value.err, len(value.data), bytePrefix(value.data, 128))
	}
	return value.data
}

func receiveExit(t *testing.T, done <-chan terminal.Exit) terminal.Exit {
	t.Helper()
	select {
	case exit, ok := <-done:
		if !ok {
			t.Fatal("Done closed without an Exit")
		}
		return exit
	case <-time.After(operationTimeout):
		t.Fatal("timed out waiting for process exit")
		return terminal.Exit{}
	}
}

func assertDonePending(t *testing.T, done <-chan terminal.Exit) {
	t.Helper()
	select {
	case exit, ok := <-done:
		t.Fatalf("Done completed on detach: exit=%#v open=%t", exit, ok)
	case <-time.After(50 * time.Millisecond):
	}
}

func assertDoneClosed(t *testing.T, done <-chan terminal.Exit) {
	t.Helper()
	select {
	case exit, ok := <-done:
		if ok {
			t.Fatalf("Done yielded a second Exit: %#v", exit)
		}
	case <-time.After(time.Second):
		t.Fatal("Done did not close after its Exit")
	}
}

func assertStillBlocked(t *testing.T, finished <-chan error, operation string) {
	t.Helper()
	select {
	case err := <-finished:
		t.Fatalf("%s returned before Close: %v", operation, err)
	case <-time.After(50 * time.Millisecond):
	}
}

func receiveError(t *testing.T, result <-chan error) error {
	t.Helper()
	select {
	case err := <-result:
		return err
	case <-time.After(operationTimeout):
		t.Fatal("timed out waiting for I/O to unblock")
		return nil
	}
}

func waitForExitedSession(t *testing.T, backend *terminalpty.Backend, id terminal.SessionID) terminal.Session {
	t.Helper()
	deadline := time.Now().Add(operationTimeout)
	for {
		session, err := backend.Inspect(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if session.State == terminal.StateExited || session.State == terminal.StateFailed {
			return session
		}
		if time.Now().After(deadline) {
			t.Fatalf("session %q did not exit: %#v", id, session)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func waitForProcessGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) || processIsZombie(pid) {
			return
		}
		if err != nil && !errors.Is(err, syscall.EPERM) {
			t.Fatalf("probe child process %d: %v", pid, err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("child process %d survived process-group Kill", pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func processIsZombie(pid int) bool {
	if runtime.GOOS != "linux" {
		return false
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	closing := strings.LastIndexByte(string(data), ')')
	return closing >= 0 && len(data) > closing+2 && data[closing+2] == 'Z'
}

func descriptorCount() (int, bool) {
	entries, err := os.ReadDir("/dev/fd")
	if err != nil {
		return 0, false
	}
	return len(entries), true
}

func bytePrefix(data []byte, limit int) []byte {
	if len(data) <= limit {
		return data
	}
	return data[:limit]
}
