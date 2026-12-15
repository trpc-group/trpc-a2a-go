// Tencent is pleased to support the open source community by making trpc-a2a-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-a2a-go is licensed under the Apache License Version 2.0.

package client

import (
	"context"
	"io"
	"net/http"
	"sync"

	"trpc.group/trpc-go/trpc-a2a-go/v2/protocol"
)

// observedReadAhead bounds how many parsed events an observed stream holds
// for a consumer that is slower than the stream. It matches the default
// channel size, so an observed stream buffers no more than the client already
// does by default.
const observedReadAhead = 1024

// streamSignal reports when an established SSE stream must stop: the caller's
// context ended, or the HTTP request behind it ended, as an http.Client
// timeout does. The response request carries that deadline, so the stream
// does not wait for the caller to notice a transport that already gave up.
type streamSignal struct {
	caller  context.Context
	request context.Context
	done    chan struct{}
	once    sync.Once
}

func newStreamSignal(ctx context.Context, resp *http.Response) *streamSignal {
	s := &streamSignal{caller: ctx, done: make(chan struct{})}
	if resp != nil && resp.Request != nil {
		s.request = resp.Request.Context()
	}
	return s
}

// watch closes done on the first stop reason and returns a function that ends
// the watch once the reader is finished.
func (s *streamSignal) watch() func() {
	finished := make(chan struct{})
	var request <-chan struct{}
	if s.request != nil {
		request = s.request.Done()
	}
	go func() {
		select {
		case <-s.caller.Done():
		case <-request:
		case <-finished:
			return
		}
		s.once.Do(func() { close(s.done) })
	}()
	return func() { close(finished) }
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
// closing eventsChan, so the reader can keep observing a stream whose consumer
// is slower than the stream itself.
func deliverEvents(
	signal *streamSignal,
	ahead <-chan protocol.StreamResponse,
	eventsChan chan<- protocol.StreamResponse,
) {
	defer close(eventsChan)
	for {
		select {
		case event, ok := <-ahead:
			if !ok {
				return
			}
			select {
			case eventsChan <- event:
			case <-signal.done:
				return
			}
		case <-signal.done:
			return
		}
	}
}
