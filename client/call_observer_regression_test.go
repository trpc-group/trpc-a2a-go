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
			assert.Zero(t, got.HTTPStatus)
			assert.ErrorIs(t, got.Err, handlerErr)
			assertNoCompletion(t, reports)
		})
	}
}

// auxiliaryRedirectTransport answers the Send POST with a forbidden status,
// the auxiliary POST with a temporary redirect, and the redirect target with a
// service-unavailable response.
func auxiliaryRedirectTransport() http.RoundTripper {
	return roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		switch req.URL.Path {
		case "/aux":
			return &http.Response{
				StatusCode: http.StatusTemporaryRedirect,
				Header:     http.Header{"Location": {"/redirected"}},
				Request:    req,
				Body:       http.NoBody,
			}, nil
		case "/redirected":
			return &http.Response{StatusCode: http.StatusServiceUnavailable, Request: req, Body: http.NoBody}, nil
		default:
			return &http.Response{StatusCode: http.StatusForbidden, Request: req, Body: http.NoBody}, nil
		}
	})
}

func TestCallObserverIgnoresRedirectedAuxiliaryPOSTStatus(t *testing.T) {
	handlerErr := errors.New("handler gave up")
	for _, binding := range bindings {
		t.Run(binding, func(t *testing.T) {
			handler := requestHandlerFunc(func(ctx context.Context, c *http.Client, req *http.Request) (*http.Response, error) {
				resp, err := c.Do(req) //nolint:gosec // The test transport only answers the fixed example.test URLs.
				if err != nil {
					return nil, err
				}
				_ = resp.Body.Close()
				aux, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://example.test/aux", nil)
				if err != nil {
					return nil, err
				}
				auxResp, err := c.Do(aux) //nolint:gosec // The test transport only answers the fixed example.test URLs.
				if err != nil {
					return nil, err
				}
				_ = auxResp.Body.Close()
				return resp, handlerErr
			})
			c, reports := observedClient(t, binding,
				client.WithHTTPClient(&http.Client{Transport: auxiliaryRedirectTransport()}),
				client.WithHTTPReqHandler(handler))
			_, err := c.SendMessage(context.Background(), protocol.SendMessageParams{})
			require.ErrorIs(t, err, handlerErr)
			got := takeCompletion(t, reports, protocol.MethodMessageSend)
			assert.Equal(t, http.StatusForbidden, got.HTTPStatus,
				"a redirected auxiliary POST must not replace the Send status")
			assert.ErrorIs(t, got.Err, handlerErr)
			assertNoCompletion(t, reports)
		})
	}
}

func TestCallObserverUsesHandlerRetryResponse(t *testing.T) {
	for _, binding := range bindings {
		for _, streaming := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", binding, streaming), func(t *testing.T) {
				configuredClient := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					_ = req.Body.Close()
					if req.URL.Host == "example.test" {
						return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
					}
					result := boundResult(binding, messageResponse)
					contentType := protocol.MediaTypeJSON
					if streaming {
						result = sseFrame(result)
						contentType = protocol.MediaTypeEventStream
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {contentType}},
						Body:       io.NopCloser(strings.NewReader(result)),
					}, nil
				})}
				handler := requestHandlerFunc(func(ctx context.Context, hc *http.Client, req *http.Request) (*http.Response, error) {
					assert.Same(t, configuredClient, hc)
					first, err := hc.Do(req) //nolint:gosec // A test transport handles the fixed example.test URL.
					if err != nil {
						return first, err
					}
					_ = first.Body.Close()
					assert.Equal(t, http.StatusServiceUnavailable, first.StatusCode)

					retry := req.Clone(ctx)
					retry.URL.Host = "retry.example.test"
					retry.Host = retry.URL.Host
					retry.Body, err = req.GetBody()
					if err != nil {
						return nil, err
					}
					return hc.Do(retry) //nolint:gosec // The same test transport handles the retry URL.
				})
				c, reports := observedClient(t, binding, client.WithHTTPClient(configuredClient), client.WithHTTPReqHandler(handler))
				operation := protocol.MethodMessageSend
				if streaming {
					operation = protocol.MethodMessageStream
					events, err := c.StreamMessage(context.Background(), protocol.SendMessageParams{})
					require.NoError(t, err)
					require.Len(t, drainStream(t, events), 1)
				} else {
					response, err := c.SendMessage(context.Background(), protocol.SendMessageParams{})
					require.NoError(t, err)
					require.NotNil(t, response.GetMessage())
				}
				got := takeCompletion(t, reports, operation)
				assert.Equal(t, http.StatusOK, got.HTTPStatus)
				assert.Equal(t, client.CallResultMessage, got.ResultKind)
				assert.NoError(t, got.Err)
				assertNoCompletion(t, reports)
			})
		}
	}
}

func TestHandlerResponseBodyOwnership(t *testing.T) {
	for _, binding := range bindings {
		for _, streaming := range []bool{false, true} {
			for _, enabled := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/stream=%t/observed=%t", binding, streaming, enabled), func(t *testing.T) {
					handlerErr := errors.New("handler rejected Send response")
					body := &readCloseTracker{reader: strings.NewReader("")}
					handler := requestHandlerFunc(func(context.Context, *http.Client, *http.Request) (*http.Response, error) {
						_ = body.Close()
						return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: body}, handlerErr
					})
					opts := []client.Option{client.WithHTTPReqHandler(handler)}
					if !enabled {
						opts = append(opts, client.WithCallCompletionCallback(nil))
					}
					c, reports := observedClient(t, binding, opts...)
					operation := protocol.MethodMessageSend
					if streaming {
						operation = protocol.MethodMessageStream
						_, err := c.StreamMessage(context.Background(), protocol.SendMessageParams{})
						require.ErrorIs(t, err, handlerErr)
					} else {
						_, err := c.SendMessage(context.Background(), protocol.SendMessageParams{})
						require.ErrorIs(t, err, handlerErr)
					}
					if enabled {
						got := takeCompletion(t, reports, operation)
						assert.Equal(t, http.StatusServiceUnavailable, got.HTTPStatus)
						assert.ErrorIs(t, got.Err, handlerErr)
					}
					assert.Zero(t, body.reads.Load())
					assert.Equal(t, int32(1), body.closes.Load())
					assertNoCompletion(t, reports)
				})
			}
		}
	}
}

type streamCloseBody struct {
	io.Reader
	closing chan struct{}
	release chan struct{}
}

func (b *streamCloseBody) Close() error {
	close(b.closing)
	<-b.release
	return nil
}

func TestStreamBodyClosesBeforeEventsChannel(t *testing.T) {
	for _, subscribe := range []bool{false, true} {
		t.Run(fmt.Sprintf("resubscribe=%t", subscribe), func(t *testing.T) {
			body := &streamCloseBody{
				Reader:  strings.NewReader(""),
				closing: make(chan struct{}),
				release: make(chan struct{}),
			}
			var releaseOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(body.release) }) }
			defer release()
			c, reports := observedClient(t, protocol.ProtocolBindingJSONRPC, reply(http.StatusOK, protocol.MediaTypeEventStream, body))
			var events <-chan protocol.StreamResponse
			var err error
			if subscribe {
				events, err = c.ResubscribeTask(context.Background(), protocol.TaskIDParams{ID: "task"})
			} else {
				events, err = c.StreamMessage(context.Background(), protocol.SendMessageParams{})
			}
			require.NoError(t, err)
			select {
			case <-body.closing:
			case <-time.After(3 * time.Second):
				t.Fatal("the response body did not start closing")
			}
			select {
			case <-events:
				t.Error("the event channel closed before the response body")
			default:
			}
			release()
			require.Empty(t, drainStream(t, events))
			if !subscribe {
				assert.ErrorIs(t, takeCompletion(t, reports, protocol.MethodMessageStream).Err, client.ErrIncompleteStream)
			}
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

func TestCallObserverCompletesBeforeConsumerReads(t *testing.T) {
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
					reply(http.StatusOK, protocol.MediaTypeEventStream, io.NopCloser(body)))
				events, err := c.StreamMessage(ctx, protocol.SendMessageParams{})
				require.NoError(t, err)
				select {
				case <-body.read:
				case <-time.After(time.Second):
					t.Fatal("did not read response bytes")
				}
				// Nobody has received from the buffered channel yet; the
				// completion comes from the reader alone.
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

// A client timeout while the caller is not reading must not discard an event
// the reader already decoded. Delivery keeps the existing backpressure: the
// decoded frame stays pending until the consumer receives it, and the stream
// then ends with the timeout error.
func TestStreamKeepsDecodedEventAfterClientTimeout(t *testing.T) {
	const timeout = 120 * time.Millisecond
	binding := protocol.ProtocolBindingJSONRPC
	for _, observe := range []bool{false, true} {
		for _, terminal := range []bool{false, true} {
			t.Run(fmt.Sprintf("observe=%t/terminal=%t", observe, terminal), func(t *testing.T) {
				state := protocol.TaskStateWorking
				if terminal {
					state = protocol.TaskStateCompleted
				}
				remoteCanceled := make(chan struct{})
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
					w.Header().Set("Content-Type", protocol.MediaTypeEventStream)
					_, _ = io.WriteString(w, statusFrame(binding, state))
					w.(http.Flusher).Flush()
					<-r.Context().Done()
					close(remoteCanceled)
				}))
				defer server.Close()

				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				var reports <-chan client.CallCompletion
				var c *client.A2AClient
				if observe {
					c, reports = observeClient(t, server.URL, binding,
						client.WithChannelSize(0), client.WithTimeout(timeout))
				} else {
					var err error
					c, err = client.NewA2AClient(server.URL,
						client.WithProtocolBinding(binding),
						client.WithChannelSize(0),
						client.WithTimeout(timeout))
					require.NoError(t, err)
				}
				events, err := c.StreamMessage(ctx, protocol.SendMessageParams{})
				require.NoError(t, err)
				// The caller neither reads nor cancels until the HTTP client
				// timeout has fired.
				select {
				case <-remoteCanceled:
				case <-time.After(2 * time.Second):
					t.Fatal("server did not observe the HTTP client timeout")
				}
				// The decoded frame still reaches the caller, and the channel
				// closes afterwards.
				frames := drainStream(t, events)
				require.Len(t, frames, 1)
				update := frames[0].GetStatusUpdate()
				require.NotNil(t, update)
				assert.Equal(t, state, update.Status.State)
				if observe {
					got := takeCompletion(t, reports, protocol.MethodMessageStream)
					assert.Equal(t, state, got.TaskState)
					if terminal {
						assert.NoError(t, got.Err)
					} else {
						var netErr net.Error
						require.ErrorAs(t, got.Err, &netErr)
						assert.True(t, netErr.Timeout())
					}
					assertNoCompletion(t, reports)
				}
			})
		}
	}
}

func TestCallObserverRejectsMalformedDirectMessages(t *testing.T) {
	for name, payload := range map[string]string{
		"missing messageId": `{"message":{"role":"ROLE_AGENT","parts":[{"text":"hello"}]}}`,
		"missing role":      `{"message":{"messageId":"m","parts":[{"text":"hello"}]}}`,
		"user role":         `{"message":{"messageId":"m","role":"ROLE_USER","parts":[{"text":"hello"}]}}`,
		"unspecified role":  `{"message":{"messageId":"m","role":"ROLE_UNSPECIFIED","parts":[{"text":"hello"}]}}`,
		"missing parts":     `{"message":{"messageId":"m","role":"ROLE_AGENT"}}`,
		"null parts":        `{"message":{"messageId":"m","role":"ROLE_AGENT","parts":null}}`,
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
		t.Run(binding+"/task frame then message", func(t *testing.T) {
			// A Task round ends at its terminal frame. Frames that arrive
			// afterwards are still delivered, but they do not revise the
			// outcome already observed for the round.
			frames := statusFrame(binding, protocol.TaskStateCompleted) +
				sseFrame(boundResult(binding, messageResponse))
			c, reports := observedClient(t, binding,
				reply(http.StatusOK, protocol.MediaTypeEventStream, io.NopCloser(strings.NewReader(frames))))
			events, err := c.StreamMessage(context.Background(), protocol.SendMessageParams{})
			require.NoError(t, err)
			require.Len(t, drainStream(t, events), 2, "both frames still reach the caller")
			got := takeCompletion(t, reports, protocol.MethodMessageStream)
			assert.Equal(t, client.CallResultTask, got.ResultKind)
			assert.Equal(t, protocol.TaskStateCompleted, got.TaskState)
			assert.NoError(t, got.Err)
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

type cancelBlockingBody struct {
	reading chan struct{}
	closed  chan struct{}
	once    sync.Once
	closes  atomic.Int32
}

func (b *cancelBlockingBody) Read([]byte) (int, error) {
	close(b.reading)
	<-b.closed
	return 0, io.ErrClosedPipe
}

func (b *cancelBlockingBody) unblock() {
	b.once.Do(func() { close(b.closed) })
}

func (b *cancelBlockingBody) Close() error {
	b.closes.Add(1)
	b.unblock()
	return nil
}

func TestStreamCancellationClosesCustomResponseBody(t *testing.T) {
	for _, binding := range bindings {
		for _, status := range []int{http.StatusOK, http.StatusServiceUnavailable} {
			t.Run(fmt.Sprintf("%s/status=%d", binding, status), func(t *testing.T) {
				body := &cancelBlockingBody{reading: make(chan struct{}), closed: make(chan struct{})}
				t.Cleanup(body.unblock)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				c, reports := observedClient(t, binding, reply(status, protocol.MediaTypeEventStream, body))
				type streamResult struct {
					events <-chan protocol.StreamResponse
					err    error
				}
				result := make(chan streamResult, 1)
				go func() {
					events, err := c.StreamMessage(ctx, protocol.SendMessageParams{})
					result <- streamResult{events: events, err: err}
				}()

				select {
				case <-body.reading:
				case <-time.After(3 * time.Second):
					t.Fatal("the response body was not read")
				}
				cancel()

				select {
				case returned := <-result:
					if status == http.StatusOK {
						require.NoError(t, returned.err)
						require.Empty(t, drainStream(t, returned.events))
					} else {
						require.ErrorIs(t, returned.err, context.Canceled)
						require.Nil(t, returned.events)
					}
				case <-time.After(3 * time.Second):
					t.Fatal("stream setup did not stop after cancellation")
				}
				got := takeCompletion(t, reports, protocol.MethodMessageStream)
				assert.Equal(t, status, got.HTTPStatus)
				assert.ErrorIs(t, got.Err, context.Canceled)
				assert.Equal(t, int32(1), body.closes.Load())
				assertNoCompletion(t, reports)
			})
		}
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
