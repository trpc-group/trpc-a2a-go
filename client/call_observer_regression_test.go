// Tencent is pleased to support the open source community by making trpc-a2a-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-a2a-go is licensed under the Apache License Version 2.0.

package client_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-a2a-go/v2/client"
	"trpc.group/trpc-go/trpc-a2a-go/v2/protocol"
)

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

// auxiliaryPOSTTransport answers the Send POST with a valid result and any
// other path with a service-unavailable response.
func auxiliaryPOSTTransport(binding string) http.RoundTripper {
	return roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		if req.URL.Path == "/aux" {
			return &http.Response{StatusCode: http.StatusServiceUnavailable, Request: req, Body: http.NoBody}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {protocol.MediaTypeJSON}},
			Request:    req,
			Body:       io.NopCloser(strings.NewReader(boundResult(binding, messageResponse))),
		}, nil
	})
}

// postAuxiliaryRequest issues one more POST through the same client, as a
// custom handler may do for its own bookkeeping.
func postAuxiliaryRequest(ctx context.Context, c *http.Client) error {
	aux, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://example.test/aux", nil)
	if err != nil {
		return err
	}
	auxResp, err := c.Do(aux)
	if err != nil {
		return err
	}
	return auxResp.Body.Close()
}

func TestCallObserverIgnoresAuxiliaryPOSTStatus(t *testing.T) {
	for _, binding := range bindings {
		t.Run(binding, func(t *testing.T) {
			handler := requestHandlerFunc(func(ctx context.Context, c *http.Client, req *http.Request) (*http.Response, error) {
				resp, err := c.Do(req) //nolint:gosec // The test transport only answers the fixed example.test URLs.
				if err != nil {
					return resp, err
				}
				if err := postAuxiliaryRequest(ctx, c); err != nil {
					return nil, err
				}
				return resp, nil
			})
			c, reports := observedClient(t, binding,
				client.WithHTTPClient(&http.Client{Transport: auxiliaryPOSTTransport(binding)}),
				client.WithHTTPReqHandler(handler))
			response, err := c.SendMessage(context.Background(), protocol.SendMessageParams{})
			require.NoError(t, err)
			require.NotNil(t, response.GetMessage())
			got := takeCompletion(t, reports, protocol.MethodMessageSend)
			assert.Equal(t, http.StatusOK, got.HTTPStatus)
			assert.NoError(t, got.Err)
			assertNoCompletion(t, reports)
		})
		t.Run(binding+"/handler reports no response", func(t *testing.T) {
			handlerErr := errors.New("handler gave up")
			handler := requestHandlerFunc(func(ctx context.Context, c *http.Client, req *http.Request) (*http.Response, error) {
				resp, err := c.Do(req) //nolint:gosec // The test transport only answers the fixed example.test URLs.
				if err != nil {
					return nil, err
				}
				_ = resp.Body.Close()
				if err := postAuxiliaryRequest(ctx, c); err != nil {
					return nil, err
				}
				return nil, handlerErr
			})
			c, reports := observedClient(t, binding,
				client.WithHTTPClient(&http.Client{Transport: auxiliaryPOSTTransport(binding)}),
				client.WithHTTPReqHandler(handler))
			_, err := c.SendMessage(context.Background(), protocol.SendMessageParams{})
			require.ErrorIs(t, err, handlerErr)
			got := takeCompletion(t, reports, protocol.MethodMessageSend)
			assert.Equal(t, http.StatusOK, got.HTTPStatus)
			assert.ErrorIs(t, got.Err, handlerErr)
			assertNoCompletion(t, reports)
		})
	}
}

type legacyCancelTransport struct {
	canceled chan struct{}
	unblock  chan struct{}
	once     sync.Once
}

func (r *legacyCancelTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	defer req.Body.Close()
	select {
	case <-r.canceled:
		return nil, errors.New("transport canceled")
	case <-r.unblock:
		return nil, errors.New("test cleanup")
	}
}

func (r *legacyCancelTransport) CancelRequest(*http.Request) {
	r.once.Do(func() { close(r.canceled) })
}

func TestCallObserverPreservesLegacyTransportTimeout(t *testing.T) {
	for _, observe := range []bool{false, true} {
		t.Run(fmt.Sprintf("observe=%t", observe), func(t *testing.T) {
			transport := &legacyCancelTransport{canceled: make(chan struct{}), unblock: make(chan struct{})}
			opts := []client.Option{
				client.WithHTTPClient(&http.Client{Transport: transport, Timeout: 60 * time.Millisecond}),
			}
			if observe {
				opts = append(opts, client.WithCallCompletionCallback(func(context.Context, client.CallCompletion) {}))
			}
			c, err := client.NewA2AClient("https://example.test/a2a", opts...)
			require.NoError(t, err)
			sent := make(chan struct{})
			go func() {
				defer close(sent)
				_, _ = c.SendMessage(context.Background(), protocol.SendMessageParams{})
			}()
			defer func() {
				close(transport.unblock)
				<-sent
			}()
			select {
			case <-transport.canceled:
			case <-time.After(time.Second):
				t.Error("HTTP client timeout did not reach the custom transport")
			}
		})
	}
}

type startedReader struct {
	io.Reader
	once sync.Once
	read chan struct{}
}

func (r *startedReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.once.Do(func() { close(r.read) })
	return n, err
}

func TestCallObserverCompletesBeforeSlowConsumer(t *testing.T) {
	for _, binding := range bindings {
		for _, task := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/task=%t", binding, task), func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				frames := sseFrame(boundResult(binding, messageResponse))
				want := 1
				if task {
					frames = statusFrame(binding, protocol.TaskStateWorking) +
						statusFrame(binding, protocol.TaskStateCompleted)
					want = 2
				}
				body := &startedReader{Reader: strings.NewReader(frames), read: make(chan struct{})}
				c, reports := observedClient(t, binding,
					reply(http.StatusOK, protocol.MediaTypeEventStream, io.NopCloser(body)),
					client.WithChannelSize(0))
				events, err := c.StreamMessage(ctx, protocol.SendMessageParams{})
				require.NoError(t, err)
				select {
				case <-body.read:
				case <-time.After(time.Second):
					t.Fatal("did not read response bytes")
				}
				// Nobody receives from the unbuffered channel yet, so the
				// completion has to come from the reader alone.
				got := takeCompletion(t, reports, protocol.MethodMessageStream)
				assert.NoError(t, got.Err)
				if task {
					assert.Equal(t, protocol.TaskStateCompleted, got.TaskState)
				} else {
					assert.Equal(t, client.CallResultMessage, got.ResultKind)
				}
				require.Len(t, drainStream(t, events), want, "the frames still reach the consumer")
				assertNoCompletion(t, reports)
			})
		}
	}
}

func TestCallObserverHTTPClientTimeoutWithSlowConsumer(t *testing.T) {
	const timeout = 120 * time.Millisecond
	binding := protocol.ProtocolBindingJSONRPC
	remoteCanceled := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", protocol.MediaTypeEventStream)
		_, _ = io.WriteString(w, statusFrame(binding, protocol.TaskStateWorking))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(remoteCanceled)
	}))
	defer server.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c, reports := observeClient(t, server.URL, binding, client.WithChannelSize(0), client.WithTimeout(timeout))
	events, err := c.StreamMessage(ctx, protocol.SendMessageParams{})
	require.NoError(t, err)
	select {
	case <-remoteCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("server did not observe the HTTP client timeout")
	}
	// The caller never reads and never cancels, so only the transport
	// timeout can end the stream.
	got := takeCompletion(t, reports, protocol.MethodMessageStream)
	require.Error(t, got.Err)
	var netErr net.Error
	require.ErrorAs(t, got.Err, &netErr)
	assert.True(t, netErr.Timeout())
	cancel()
	drainStream(t, events)
	assertNoCompletion(t, reports)
}

func TestCallObserverDrainsReadAheadOnNormalEOFWithClientTimeout(t *testing.T) {
	const (
		trials     = 10
		eventCount = 1025 // One more than the shared pending-event budget.
	)
	binding := protocol.ProtocolBindingJSONRPC
	wire := strings.Repeat(statusFrame(binding, protocol.TaskStateWorking), eventCount-1) +
		statusFrame(binding, protocol.TaskStateCompleted)
	requests := make(chan context.Context, 1)
	transport := &http.Transport{
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			clientConn, serverConn := net.Pipe()
			go func() {
				defer serverConn.Close()
				req, err := http.ReadRequest(bufio.NewReader(serverConn))
				if err != nil {
					return
				}
				_, _ = io.Copy(io.Discard, req.Body)
				_ = req.Body.Close()
				_, _ = fmt.Fprintf(
					serverConn,
					"HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
					len(wire),
					wire,
				)
			}()
			return clientConn, nil
		},
	}
	defer transport.CloseIdleConnections()
	handler := client.WithHTTPReqHandler(requestHandlerFunc(
		func(_ context.Context, hc *http.Client, req *http.Request) (*http.Response, error) {
			resp, err := hc.Do(req) //nolint:gosec // The test transport only answers the fixed example.test URL.
			if err == nil {
				requests <- resp.Request.Context()
			}
			return resp, err
		},
	))
	c, reports := observeClient(t, "http://example.test/a2a", binding,
		client.WithHTTPClient(&http.Client{Timeout: 5 * time.Second, Transport: transport}),
		handler,
	)
	for i := 0; i < trials; i++ {
		events, err := c.StreamMessage(context.Background(), protocol.SendMessageParams{})
		require.NoError(t, err)
		call := takeCompletion(t, reports, protocol.MethodMessageStream)
		require.NoError(t, call.Err)
		require.Equal(t, client.CallResultTask, call.ResultKind)
		require.Equal(t, protocol.TaskStateCompleted, call.TaskState)
		requestCtx := <-requests
		select {
		case <-requestCtx.Done():
		case <-time.After(time.Second):
			t.Fatal("request context did not end on ordinary response body close")
		}
		frames := drainStream(t, events)
		require.Len(t, frames, eventCount)
		last := frames[len(frames)-1].GetStatusUpdate()
		require.NotNil(t, last)
		require.Equal(t, protocol.TaskStateCompleted, last.Status.State)
		assertNoCompletion(t, reports)
	}
}

type closeSignalBody struct {
	io.Reader
	closed chan struct{}
	once   sync.Once
}

func (b *closeSignalBody) Close() error {
	b.once.Do(func() { close(b.closed) })
	return nil
}

func TestCallObserverStopsDeliveryOnCancelAfterReaderExit(t *testing.T) {
	for _, binding := range bindings {
		t.Run(binding, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			body := &closeSignalBody{
				Reader: strings.NewReader(statusFrame(binding, protocol.TaskStateCompleted)),
				closed: make(chan struct{}),
			}
			c, reports := observedClient(t, binding,
				reply(http.StatusOK, protocol.MediaTypeEventStream, body),
				client.WithChannelSize(0),
			)
			events, err := c.StreamMessage(ctx, protocol.SendMessageParams{})
			require.NoError(t, err)
			got := takeCompletion(t, reports, protocol.MethodMessageStream)
			require.NoError(t, got.Err)
			select {
			case <-body.closed:
			case <-time.After(time.Second):
				t.Fatal("reader did not close the response body")
			}
			// The reader has exited, so only the caller context can stop a
			// delivery goroutine blocked on the consumer.
			cancel()
			select {
			case _, ok := <-events:
				require.False(t, ok, "cancelled stream must close")
			case <-time.After(time.Second):
				t.Fatal("events channel did not close after caller cancellation")
			}
			assertNoCompletion(t, reports)
		})
	}
}

type closeUnblocksBody struct {
	started chan struct{}
	closed  chan struct{}
	once    sync.Once
}

func (r *closeUnblocksBody) Read([]byte) (int, error) {
	close(r.started)
	<-r.closed
	return 0, io.ErrClosedPipe
}

func (r *closeUnblocksBody) Close() error {
	r.once.Do(func() { close(r.closed) })
	return nil
}

func TestCallObserverCancelInterruptsBlockedBody(t *testing.T) {
	for _, binding := range bindings {
		t.Run(binding, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			body := &closeUnblocksBody{started: make(chan struct{}), closed: make(chan struct{})}
			defer body.Close()
			c, reports := observedClient(t, binding, reply(http.StatusOK, protocol.MediaTypeEventStream, body))
			events, err := c.StreamMessage(ctx, protocol.SendMessageParams{})
			require.NoError(t, err)
			select {
			case <-body.started:
			case <-time.After(time.Second):
				t.Fatal("reader did not start")
			}
			cancel()
			got := takeCompletion(t, reports, protocol.MethodMessageStream)
			assert.ErrorIs(t, got.Err, context.Canceled)
			drainStream(t, events)
			assertNoCompletion(t, reports)
		})
	}
}

func TestCallObserverRejectsMalformedDirectMessages(t *testing.T) {
	for name, payload := range map[string]string{
		"missing messageId": `{"message":{"role":"ROLE_AGENT","parts":[{"text":"hello"}]}}`,
		"missing role":      `{"message":{"messageId":"m","parts":[{"text":"hello"}]}}`,
		"user role":         `{"message":{"messageId":"m","role":"ROLE_USER","parts":[{"text":"hello"}]}}`,
		"unspecified role":  `{"message":{"messageId":"m","role":"ROLE_UNSPECIFIED","parts":[{"text":"hello"}]}}`,
		"missing parts":     `{"message":{"messageId":"m","role":"ROLE_AGENT"}}`,
		"empty parts":       `{"message":{"messageId":"m","role":"ROLE_AGENT","parts":[]}}`,
		"null part":         `{"message":{"messageId":"m","role":"ROLE_AGENT","parts":[null]}}`,
	} {
		t.Run(name, func(t *testing.T) {
			for _, binding := range bindings {
				t.Run(binding+"/unary", func(t *testing.T) {
					c, reports := observedClient(t, binding,
						reply(http.StatusOK, protocol.MediaTypeJSON,
							io.NopCloser(strings.NewReader(boundResult(binding, payload)))))
					response, err := c.SendMessage(context.Background(), protocol.SendMessageParams{})
					require.NoError(t, err, "the caller still receives the decoded response")
					require.NotNil(t, response.GetMessage())
					got := takeCompletion(t, reports, protocol.MethodMessageSend)
					assert.Equal(t, client.CallResultMessage, got.ResultKind)
					assert.ErrorIs(t, got.Err, client.ErrInvalidDirectMessage)
					assertNoCompletion(t, reports)
				})
				t.Run(binding+"/stream", func(t *testing.T) {
					c, reports := observedClient(t, binding,
						reply(http.StatusOK, protocol.MediaTypeEventStream,
							io.NopCloser(strings.NewReader(sseFrame(boundResult(binding, payload))))))
					events, err := c.StreamMessage(context.Background(), protocol.SendMessageParams{})
					require.NoError(t, err)
					require.Len(t, drainStream(t, events), 1)
					got := takeCompletion(t, reports, protocol.MethodMessageStream)
					assert.Equal(t, client.CallResultMessage, got.ResultKind)
					assert.ErrorIs(t, got.Err, client.ErrInvalidDirectMessage)
					assertNoCompletion(t, reports)
				})
			}
		})
	}
}

func TestCallObserverRejectsInvalidDirectMessages(t *testing.T) {
	const emptyMessage = `{"message":{}}`
	for _, binding := range bindings {
		t.Run(binding+"/empty unary", func(t *testing.T) {
			c, reports := observedClient(t, binding,
				reply(http.StatusOK, protocol.MediaTypeJSON,
					io.NopCloser(strings.NewReader(boundResult(binding, emptyMessage)))))
			response, err := c.SendMessage(context.Background(), protocol.SendMessageParams{})
			require.NoError(t, err, "the caller still receives the decoded response")
			require.NotNil(t, response.GetMessage())
			got := takeCompletion(t, reports, protocol.MethodMessageSend)
			assert.Equal(t, client.CallResultMessage, got.ResultKind)
			assert.ErrorIs(t, got.Err, client.ErrInvalidDirectMessage)
			assertNoCompletion(t, reports)
		})
		t.Run(binding+"/empty stream", func(t *testing.T) {
			c, reports := observedClient(t, binding,
				reply(http.StatusOK, protocol.MediaTypeEventStream,
					io.NopCloser(strings.NewReader(sseFrame(boundResult(binding, emptyMessage))))))
			events, err := c.StreamMessage(context.Background(), protocol.SendMessageParams{})
			require.NoError(t, err)
			require.Len(t, drainStream(t, events), 1)
			got := takeCompletion(t, reports, protocol.MethodMessageStream)
			assert.ErrorIs(t, got.Err, client.ErrInvalidDirectMessage)
			assertNoCompletion(t, reports)
		})
		t.Run(binding+"/repeated stream", func(t *testing.T) {
			frame := sseFrame(boundResult(binding, messageResponse))
			c, reports := observedClient(t, binding,
				reply(http.StatusOK, protocol.MediaTypeEventStream,
					io.NopCloser(strings.NewReader(frame+frame))))
			events, err := c.StreamMessage(context.Background(), protocol.SendMessageParams{})
			require.NoError(t, err)
			require.Len(t, drainStream(t, events), 2, "both frames still reach the caller")
			got := takeCompletion(t, reports, protocol.MethodMessageStream)
			assert.ErrorIs(t, got.Err, client.ErrInvalidDirectMessage)
			assertNoCompletion(t, reports)
		})
		t.Run(binding+"/message then task frame", func(t *testing.T) {
			frames := sseFrame(boundResult(binding, messageResponse)) +
				statusFrame(binding, protocol.TaskStateCompleted)
			c, reports := observedClient(t, binding,
				reply(http.StatusOK, protocol.MediaTypeEventStream, io.NopCloser(strings.NewReader(frames))))
			events, err := c.StreamMessage(context.Background(), protocol.SendMessageParams{})
			require.NoError(t, err)
			require.Len(t, drainStream(t, events), 2)
			got := takeCompletion(t, reports, protocol.MethodMessageStream)
			assert.ErrorIs(t, got.Err, client.ErrInvalidDirectMessage)
			assertNoCompletion(t, reports)
		})
		t.Run(binding+"/valid message", func(t *testing.T) {
			c, reports := observedClient(t, binding,
				reply(http.StatusOK, protocol.MediaTypeEventStream,
					io.NopCloser(strings.NewReader(sseFrame(boundResult(binding, messageResponse))))))
			events, err := c.StreamMessage(context.Background(), protocol.SendMessageParams{})
			require.NoError(t, err)
			require.Len(t, drainStream(t, events), 1)
			got := takeCompletion(t, reports, protocol.MethodMessageStream)
			assert.Equal(t, client.CallResultMessage, got.ResultKind)
			assert.NoError(t, got.Err)
			assertNoCompletion(t, reports)
		})
		t.Run(binding+"/truncated frame after message", func(t *testing.T) {
			// The stream ends in the middle of an empty data line, so the
			// reply is not followed by a clean closure.
			frames := sseFrame(boundResult(binding, messageResponse)) + "data:"
			c, reports := observedClient(t, binding,
				reply(http.StatusOK, protocol.MediaTypeEventStream, io.NopCloser(strings.NewReader(frames))))
			events, err := c.StreamMessage(context.Background(), protocol.SendMessageParams{})
			require.NoError(t, err)
			require.Len(t, drainStream(t, events), 1)
			got := takeCompletion(t, reports, protocol.MethodMessageStream)
			assert.ErrorIs(t, got.Err, io.ErrUnexpectedEOF)
			assertNoCompletion(t, reports)
		})
	}
}

type blockedSetupBody struct {
	reads   atomic.Int32
	closes  atomic.Int32
	release chan struct{}
}

func (b *blockedSetupBody) Read([]byte) (int, error) {
	b.reads.Add(1)
	<-b.release
	return 0, io.EOF
}

func (b *blockedSetupBody) Close() error {
	b.closes.Add(1)
	return nil
}

func TestCallObserverStreamSetupFailureDoesNotReadBlockedBody(t *testing.T) {
	body := &blockedSetupBody{release: make(chan struct{})}
	defer close(body.release)
	c, reports := observedClient(t, protocol.ProtocolBindingJSONRPC,
		reply(http.StatusOK, protocol.MediaTypeJSON, body))
	start := time.Now()
	_, err := c.StreamMessage(context.Background(), protocol.SendMessageParams{})
	require.ErrorContains(t, err, "Content-Type")
	assert.Less(t, time.Since(start), 200*time.Millisecond,
		"setup failure must not wait for a background body read")
	got := takeCompletion(t, reports, protocol.MethodMessageStream)
	assert.Equal(t, http.StatusOK, got.HTTPStatus)
	assert.ErrorContains(t, got.Err, "Content-Type")
	assert.Zero(t, body.reads.Load(), "setup failure must not start reading the error body")
	assert.Equal(t, int32(1), body.closes.Load())
	assertNoCompletion(t, reports)
}
