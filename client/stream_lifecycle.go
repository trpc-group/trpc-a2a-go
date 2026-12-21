// Tencent is pleased to support the open source community by making trpc-a2a-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-a2a-go is licensed under the Apache License Version 2.0.

package client

import (
	"context"
	"io"
	"sync"
)

// cancelStreamBody closes the response body when the caller cancels, including
// during stream setup. The listener exits when the body has been closed.
type cancelStreamBody struct {
	io.ReadCloser
	once sync.Once
	done chan struct{}
	err  error
}

func newCancelStreamBody(ctx context.Context, body io.ReadCloser) io.ReadCloser {
	if ctx.Done() == nil {
		return body
	}
	wrapped := &cancelStreamBody{ReadCloser: body, done: make(chan struct{})}
	if ctx.Err() != nil {
		_ = wrapped.Close()
	} else {
		go func() {
			select {
			case <-ctx.Done():
				_ = wrapped.Close()
			case <-wrapped.done:
			}
		}()
	}
	return wrapped
}

func (b *cancelStreamBody) Close() error {
	b.once.Do(func() {
		close(b.done)
		b.err = b.ReadCloser.Close()
	})
	return b.err
}
