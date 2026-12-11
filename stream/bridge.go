// Package stream forwards opaque terminal bytes between full-duplex peers.
package stream

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"

	"github.com/justusperillieux/concurrency"
)

// Bridge copies bytes in both directions until either direction finishes or
// ctx is canceled. It closes both peers exactly once before returning.
// End-of-stream, peer closure, and context cancellation are clean shutdowns;
// otherwise Bridge returns the first copy error.
func Bridge(ctx context.Context, left, right io.ReadWriteCloser) error {
	group, err := concurrency.NewGroup(ctx, 2)
	if err != nil {
		return err
	}

	var closeOnce sync.Once
	closePeers := func() {
		closeOnce.Do(func() {
			_ = left.Close()
			_ = right.Close()
		})
	}
	stopCancelClose := context.AfterFunc(ctx, closePeers)

	var firstErrorOnce sync.Once
	var firstError error
	copyDirection := func(destination io.Writer, source io.Reader) func(context.Context) error {
		return func(copyContext context.Context) error {
			_, copyError := io.Copy(destination, source)
			copyError = normalizeCopyError(copyContext, copyError)
			if copyError != nil {
				firstErrorOnce.Do(func() { firstError = copyError })
			}
			closePeers()
			return copyError
		}
	}

	var startError error
	for _, task := range []func(context.Context) error{
		copyDirection(right, left),
		copyDirection(left, right),
	} {
		if err := group.Go(task); err != nil {
			startError = err
			closePeers()
			break
		}
	}

	waitError := group.Wait()
	stopCancelClose()
	closePeers()
	if firstError != nil {
		return firstError
	}
	if normalized := normalizeCopyError(ctx, startError); normalized != nil {
		return normalized
	}
	return normalizeCopyError(ctx, waitError)
}

func normalizeCopyError(ctx context.Context, err error) error {
	if err == nil || errors.Is(err, io.EOF) || errors.Is(err, io.ErrClosedPipe) || errors.Is(err, net.ErrClosed) {
		return nil
	}
	if context.Cause(ctx) != nil {
		return nil
	}
	return err
}
