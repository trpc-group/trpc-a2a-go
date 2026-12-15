// Tencent is pleased to support the open source community by making trpc-a2a-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-a2a-go is licensed under the Apache License Version 2.0.

package client_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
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

func TestCallObserverSetupErrorReadIsBounded(t *testing.T) {
	for _, observe := range []bool{false, true} {
		t.Run(fmt.Sprintf("observe=%t", observe), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", protocol.MediaTypeJSON)
				w.WriteHeader(http.StatusOK)
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}))
			defer server.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			var opts []client.Option
			if observe {
				opts = append(opts, client.WithCallCompletionCallback(func(context.Context, client.CallCompletion) {}))
			}
			c, err := client.NewA2AClient(server.URL, opts...)
			require.NoError(t, err)
			start := time.Now()
			_, err = c.StreamMessage(ctx, protocol.SendMessageParams{})
			require.ErrorContains(t, err, "Content-Type")
			assert.Less(t, time.Since(start), 200*time.Millisecond,
				"observation must not wait on a response that already failed setup")
		})
	}
}
