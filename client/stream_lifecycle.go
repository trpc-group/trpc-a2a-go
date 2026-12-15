// Tencent is pleased to support the open source community by making trpc-a2a-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-a2a-go is licensed under the Apache License Version 2.0.

package client

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"sync"

	"trpc.group/trpc-go/trpc-a2a-go/v2/protocol"
)

// observedReadAhead is the total capacity budget an observed stream shares
// between its consumer channel and internal read-ahead queue.
const observedReadAhead = 1024

// observedReadAheadCapacity returns the internal queue capacity that keeps an
// observed stream's two queues within the observedReadAhead budget.
func observedReadAheadCapacity(channelSize int) int {
	if channelSize >= observedReadAhead {
		return 0
	}
	return observedReadAhead - channelSize
}

// streamSignal reports when an established SSE stream must stop: the caller's
// context ended, or the HTTP request behind it ended, as an http.Client
// timeout does. The response request carries that deadline, so the stream
// does not wait for the caller to notice a transport that already gave up.
type streamSignal struct {
	caller  context.Context
	request context.Context
	done    chan struct{}
}

func newStreamSignal(ctx context.Context, resp *http.Response) *streamSignal {
	s := &streamSignal{caller: ctx, done: make(chan struct{})}
	if resp != nil && resp.Request != nil {
		s.request = resp.Request.Context()
	}
	return s
}

// watch closes done on the first stop reason and returns a function that ends
// the watch and waits for it to exit once the reader is finished.
func (s *streamSignal) watch() func() {
	finished := make(chan struct{})
	exited := make(chan struct{})
	var request <-chan struct{}
	if s.request != nil {
		request = s.request.Done()
	}
	go func() {
		defer close(exited)
		select {
		case <-s.caller.Done():
		case <-request:
		case <-finished:
			return
		}
		close(s.done)
	}()
	return func() {
		close(finished)
		<-exited
	}
}

// err reports why the stream stopped, or nil while it is still running.
func (s *streamSignal) err() error {
	if err := s.caller.Err(); err != nil {
		return err
	}
	if s.request != nil {
		return s.request.Err()
	}
	return nil
}

// aborted reports whether the transport stopped the stream while the caller is
// still active. It is checked before the reader closes the body, so the
// request-context cancellation http.Client performs on a normal body Close is
// not mistaken for a transport failure.
func (s *streamSignal) aborted(err error) bool {
	if s.caller.Err() != nil {
		return false
	}
	if s.request != nil && s.request.Err() != nil {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// cancelStreamBody closes the response body when the caller cancels, so a read
// that is blocked on the body returns instead of pinning the reader goroutine
// and its connection. Close stays idempotent because the reader closes the
// body on its way out as well.
type cancelStreamBody struct {
	io.ReadCloser
	once    sync.Once
	stopped chan struct{}
	err     error
}

func newCancelStreamBody(ctx context.Context, body io.ReadCloser) io.ReadCloser {
	b := &cancelStreamBody{ReadCloser: body, stopped: make(chan struct{})}
	if ctx.Err() != nil {
		b.Close()
		return b
	}
	if ctx.Done() == nil {
		return b
	}
	go func() {
		select {
		case <-ctx.Done():
			b.Close()
		case <-b.stopped:
		}
	}()
	return b
}

func (b *cancelStreamBody) Close() error {
	b.once.Do(func() {
		close(b.stopped)
		b.err = b.ReadCloser.Close()
	})
	return b.err
}

// deliverEvents forwards read-ahead events to the consumer in order and owns
// closing eventsChan. After a normal EOF it drains every queued event. A caller
// cancellation or a genuine transport abort stops delivery immediately.
func deliverEvents(
	ctx context.Context,
	abort <-chan struct{},
	ahead <-chan protocol.StreamResponse,
	eventsChan chan<- protocol.StreamResponse,
) {
	defer close(eventsChan)
	for {
		select {
		case <-ctx.Done():
			return
		case <-abort:
			return
		case event, ok := <-ahead:
			if !ok {
				return
			}
			select {
			case eventsChan <- event:
			case <-ctx.Done():
				return
			case <-abort:
				return
			}
		}
	}
}
