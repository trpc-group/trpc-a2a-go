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

	"trpc.group/trpc-go/trpc-a2a-go/protocol"
)

const defaultStreamChannelSize = 1024

func responseRequestContext(resp *http.Response) context.Context {
	if resp.Request != nil {
		return resp.Request.Context()
	}
	return nil
}

func streamContextError(ctx, requestContext context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if requestContext != nil {
		return requestContext.Err()
	}
	return nil
}

func streamTransportAborted(err error) bool {
	var timeout net.Error
	return errors.Is(err, context.Canceled) || (errors.As(err, &timeout) && timeout.Timeout())
}

// deliverStreamEvents drains successfully decoded frames in order after
// normal EOF. Caller cancellation or a transport abort also unblocks delivery
// when the consumer has stopped reading.
func deliverStreamEvents(
	ctx context.Context,
	abort <-chan struct{},
	ahead <-chan protocol.StreamingMessageEvent,
	eventsChan chan<- protocol.StreamingMessageEvent,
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

// cancelStreamBody owns one cancellation listener for the entire response,
// including error-body validation. The listener ends when the body is closed.
type cancelStreamBody struct {
	io.ReadCloser
	cancel context.CancelFunc
	once   sync.Once
	done   chan struct{}
	err    error
}

func newCancelStreamBody(ctx, requestContext context.Context, body io.ReadCloser, cancel context.CancelFunc) io.ReadCloser {
	b := &cancelStreamBody{ReadCloser: body, cancel: cancel, done: make(chan struct{})}
	var requestDone <-chan struct{}
	if requestContext != nil {
		requestDone = requestContext.Done()
	}
	if streamContextError(ctx, requestContext) != nil {
		_ = b.Close()
	} else if ctx.Done() != nil || requestDone != nil {
		go func() {
			select {
			case <-ctx.Done():
			case <-requestDone:
			case <-b.done:
				return
			}
			_ = b.Close()
		}()
	}
	return b
}

func (b *cancelStreamBody) Close() error {
	b.once.Do(func() {
		close(b.done)
		b.err = b.ReadCloser.Close()
		if b.cancel != nil {
			b.cancel()
		}
	})
	return b.err
}
