package stream_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	terminalstream "github.com/justusperillieux/terminal/stream"
)

func TestBridgeForwardsBothDirectionsAndReturnsOnDisconnect(t *testing.T) {
	t.Parallel()

	leftBridge, leftClient := net.Pipe()
	rightBridge, rightClient := net.Pipe()
	t.Cleanup(func() {
		_ = leftClient.Close()
		_ = rightClient.Close()
	})

	done := make(chan error, 1)
	go func() {
		done <- terminalstream.Bridge(context.Background(), leftBridge, rightBridge)
	}()

	assertForwarded(t, leftClient, rightClient, []byte("left to right"))
	assertForwarded(t, rightClient, leftClient, []byte("right to left"))
	if err := leftClient.Close(); err != nil {
		t.Fatal(err)
	}
	assertBridgeResult(t, done, nil)
}

func TestBridgeCancellationIsCleanAndClosesEachPeerOnce(t *testing.T) {
	t.Parallel()

	leftBridge, leftClient := net.Pipe()
	rightBridge, rightClient := net.Pipe()
	left := &countedPeer{ReadWriteCloser: leftBridge}
	right := &countedPeer{ReadWriteCloser: rightBridge}
	t.Cleanup(func() {
		_ = leftClient.Close()
		_ = rightClient.Close()
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- terminalstream.Bridge(ctx, left, right)
	}()
	cancel()

	assertBridgeResult(t, done, nil)
	if got := left.closes.Load(); got != 1 {
		t.Fatalf("left Close calls = %d, want 1", got)
	}
	if got := right.closes.Load(); got != 1 {
		t.Fatalf("right Close calls = %d, want 1", got)
	}
}

func TestBridgeAlreadyCanceledContextIsClean(t *testing.T) {
	t.Parallel()

	leftBridge, leftClient := net.Pipe()
	rightBridge, rightClient := net.Pipe()
	t.Cleanup(func() {
		_ = leftClient.Close()
		_ = rightClient.Close()
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	done := make(chan error, 1)
	go func() {
		done <- terminalstream.Bridge(ctx, leftBridge, rightBridge)
	}()
	assertBridgeResult(t, done, nil)
}

func TestBridgeReturnsCopyErrorAndUnblocksSibling(t *testing.T) {
	t.Parallel()

	want := errors.New("write failed")
	leftClosed := make(chan struct{})
	rightClosed := make(chan struct{})
	left := &functionPeer{
		read:  bytes.NewBufferString("payload").Read,
		write: func(value []byte) (int, error) { return len(value), nil },
		close: closeChannel(leftClosed),
	}
	right := &functionPeer{
		read: func([]byte) (int, error) {
			<-rightClosed
			return 0, net.ErrClosed
		},
		write: func([]byte) (int, error) { return 0, want },
		close: closeChannel(rightClosed),
	}

	done := make(chan error, 1)
	go func() {
		done <- terminalstream.Bridge(context.Background(), left, right)
	}()
	assertBridgeResult(t, done, want)
}

func assertForwarded(t *testing.T, source net.Conn, destination net.Conn, value []byte) {
	t.Helper()
	if err := destination.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	written := make(chan error, 1)
	go func() {
		_, err := source.Write(value)
		written <- err
	}()
	got := make([]byte, len(value))
	if _, err := io.ReadFull(destination, got); err != nil {
		t.Fatal(err)
	}
	if err := <-written; err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, value) {
		t.Fatalf("forwarded bytes = %q, want %q", got, value)
	}
}

func assertBridgeResult(t *testing.T, result <-chan error, want error) {
	t.Helper()
	select {
	case err := <-result:
		if !errors.Is(err, want) {
			t.Fatalf("Bridge() = %v, want %v", err, want)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Bridge did not return")
	}
}

type countedPeer struct {
	io.ReadWriteCloser
	closes atomic.Int32
}

func (peer *countedPeer) Close() error {
	peer.closes.Add(1)
	return peer.ReadWriteCloser.Close()
}

type functionPeer struct {
	read  func([]byte) (int, error)
	write func([]byte) (int, error)
	close func() error
}

func (peer *functionPeer) Read(value []byte) (int, error)  { return peer.read(value) }
func (peer *functionPeer) Write(value []byte) (int, error) { return peer.write(value) }
func (peer *functionPeer) Close() error                    { return peer.close() }

func closeChannel(channel chan struct{}) func() error {
	var once sync.Once
	return func() error {
		once.Do(func() { close(channel) })
		return nil
	}
}
