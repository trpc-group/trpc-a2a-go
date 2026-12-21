// Tencent is pleased to support the open source community by making trpc-a2a-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-a2a-go is licensed under the Apache License Version 2.0.

package client_test

import (
	"context"
	"encoding/json"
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
	"trpc.group/trpc-go/trpc-a2a-go/v2/taskmanager"
)

const (
	messageResponse = `{"message":{"messageId":"answer","role":"ROLE_AGENT","parts":[{"text":"hello"}]}}`
	rpcError        = `{"jsonrpc":"2.0","id":"call","error":{"code":-32603,"message":"remote failed"}}`
)

var bindings = []string{protocol.ProtocolBindingJSONRPC, protocol.ProtocolBindingHTTPJSON}

type requestHandlerFunc func(context.Context, *http.Client, *http.Request) (*http.Response, error)

func (f requestHandlerFunc) Handle(ctx context.Context, c *http.Client, r *http.Request) (*http.Response, error) {
	return f(ctx, c, r)
}

func reply(status int, mediaType string, body io.ReadCloser) client.Option {
	return client.WithHTTPReqHandler(requestHandlerFunc(func(context.Context, *http.Client, *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {mediaType}}, Body: body}, nil
	}))
}

func observeClient(t *testing.T, url, binding string, opts ...client.Option) (*client.A2AClient, <-chan client.CallCompletion) {
	t.Helper()
	completions := make(chan client.CallCompletion, 32)
	options := []client.Option{
		client.WithProtocolBinding(binding),
		client.WithCallCompletionCallback(func(_ context.Context, result client.CallCompletion) {
			completions <- result
		}),
	}
	c, err := client.NewA2AClient(url, append(options, opts...)...)
	require.NoError(t, err)
	return c, completions
}

func observedClient(t *testing.T, binding string, opts ...client.Option) (*client.A2AClient, <-chan client.CallCompletion) {
	t.Helper()
	return observeClient(t, "https://example.test/a2a", binding, opts...)
}

func takeCompletion(t *testing.T, ch <-chan client.CallCompletion, operation string) client.CallCompletion {
	t.Helper()
	select {
	case got := <-ch:
		assert.Equal(t, operation, got.Operation)
		assert.False(t, got.CompletedAt.IsZero())
		assert.GreaterOrEqual(t, got.Duration, time.Duration(0))
		return got
	case <-time.After(3 * time.Second):
		t.Fatal("no call completion")
		return client.CallCompletion{}
	}
}

func assertNoCompletion(t *testing.T, ch <-chan client.CallCompletion) {
	t.Helper()
	select {
	case extra := <-ch:
		t.Errorf("unexpected extra observation: %+v", extra)
	default:
	}
}

func drainStream(t *testing.T, events <-chan protocol.StreamResponse) []protocol.StreamResponse {
	t.Helper()
	var results []protocol.StreamResponse
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	for {
		select {
		case event, ok := <-events:
			if !ok {
				return results
			}
			results = append(results, event)
		case <-timer.C:
			t.Fatal("stream did not close")
			return nil
		}
	}
}

func boundResult(binding, result string) string {
	if binding == protocol.ProtocolBindingJSONRPC {
		return `{"jsonrpc":"2.0","id":"call","result":` + result + `}`
	}
	return result
}

func sseFrame(data string) string { return "data: " + data + "\n\n" }

func statusFrame(binding string, state protocol.TaskState) string {
	return sseFrame(boundResult(binding, fmt.Sprintf(
		`{"statusUpdate":{"taskId":"task","contextId":"context","status":{"state":%q}}}`, state,
	)))
}

func TestCallObserverUnaryResults(t *testing.T) {
	for _, binding := range bindings {
		t.Run(binding, func(t *testing.T) {
			for _, tc := range []struct {
				name   string
				body   string
				kind   client.CallResultKind
				state  protocol.TaskState
				status int
			}{
				{"message", messageResponse, client.CallResultMessage, "", 200},
				{"submitted", `{"task":{"status":{"state":"TASK_STATE_SUBMITTED"}}}`, client.CallResultTask, protocol.TaskStateSubmitted, 200},
				{"failed", `{"task":{"status":{"state":"TASK_STATE_FAILED"}}}`, client.CallResultTask, protocol.TaskStateFailed, 200},
				{"no content", "", client.CallResultNone, "", 204},
			} {
				t.Run(tc.name, func(t *testing.T) {
					var body io.ReadCloser = http.NoBody
					if tc.body != "" {
						body = io.NopCloser(strings.NewReader(boundResult(binding, tc.body)))
					}
					c, reports := observedClient(t, binding, reply(tc.status, protocol.MediaTypeJSON, body))
					response, err := c.SendMessage(context.Background(), protocol.SendMessageParams{})
					if tc.status == 204 && binding == protocol.ProtocolBindingJSONRPC {
						require.Error(t, err)
						require.Nil(t, response)
					} else {
						require.NoError(t, err)
						require.NotNil(t, response)
					}
					got := takeCompletion(t, reports, protocol.MethodMessageSend)
					assert.Equal(t, tc.status, got.HTTPStatus)
					assert.Equal(t, tc.kind, got.ResultKind)
					assert.Equal(t, tc.state, got.TaskState)
					if tc.status == 204 {
						assert.Error(t, got.Err)
					} else {
						assert.NoError(t, got.Err)
					}
					assertNoCompletion(t, reports)
				})
			}
		})
	}
}

func TestCallObserverSetupFailures(t *testing.T) {
	for _, binding := range bindings {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", binding, stream), func(t *testing.T) {
				for _, status := range []int{0, 403, 503} {
					t.Run(fmt.Sprint(status), func(t *testing.T) {
						body := rpcError
						if binding == protocol.ProtocolBindingHTTPJSON {
							body = `{"error":{"message":"remote failed"}}`
						}
						option := reply(status, protocol.MediaTypeJSON, io.NopCloser(strings.NewReader(body)))
						if status == 0 {
							option = client.WithHTTPReqHandler(requestHandlerFunc(func(context.Context, *http.Client, *http.Request) (*http.Response, error) {
								return nil, context.DeadlineExceeded
							}))
						}
						c, reports := observedClient(t, binding, option)
						operation := protocol.MethodMessageSend
						if stream {
							_, err := c.StreamMessage(context.Background(), protocol.SendMessageParams{})
							require.Error(t, err)
							operation = protocol.MethodMessageStream
						} else {
							_, err := c.SendMessage(context.Background(), protocol.SendMessageParams{})
							require.Error(t, err)
						}
						got := takeCompletion(t, reports, operation)
						assert.Equal(t, status, got.HTTPStatus)
						assert.Equal(t, client.CallResultNone, got.ResultKind)
						if status == 0 {
							assert.ErrorIs(t, got.Err, context.DeadlineExceeded)
						} else if binding == protocol.ProtocolBindingJSONRPC {
							var err *client.JSONRPCError
							require.ErrorAs(t, got.Err, &err)
							assert.Equal(t, -32603, err.Code)
						} else {
							var err *taskmanager.Error
							require.ErrorAs(t, got.Err, &err)
							assert.Equal(t, "remote failed", err.Message)
						}
						assertNoCompletion(t, reports)
					})
				}
			})
		}
	}
}

type terminalReader struct {
	io.Reader
	err error
}

func (r terminalReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err == io.EOF {
		err = r.err
	}
	return n, err
}

func TestCallObserverBodyReadFailure(t *testing.T) {
	for _, binding := range bindings {
		t.Run(binding, func(t *testing.T) {
			readErr := errors.New("body read failed after valid JSON")
			body := terminalReader{strings.NewReader(boundResult(binding, messageResponse)), readErr}
			c, reports := observedClient(t, binding, reply(200, protocol.MediaTypeJSON, io.NopCloser(body)))
			response, err := c.SendMessage(context.Background(), protocol.SendMessageParams{})
			got := takeCompletion(t, reports, protocol.MethodMessageSend)
			if binding == protocol.ProtocolBindingJSONRPC {
				require.NoError(t, err, "preserve existing successful decoding")
				require.NotNil(t, response.GetMessage())
				assert.Equal(t, client.CallResultMessage, got.ResultKind)
			} else {
				require.ErrorIs(t, err, readErr)
				assert.Equal(t, client.CallResultNone, got.ResultKind)
			}
			assert.Equal(t, 200, got.HTTPStatus)
			assert.ErrorIs(t, got.Err, readErr)
			assertNoCompletion(t, reports)
		})
	}
}

func TestCallObserverRedirectRejected(t *testing.T) {
	redirectErr := errors.New("redirect denied")
	body := &readCloseTracker{reader: strings.NewReader("redirect")}
	httpClient := &http.Client{
		Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			_ = req.Body.Close()
			return &http.Response{
				StatusCode: http.StatusTemporaryRedirect,
				Header:     http.Header{"Location": {"/other"}},
				Body:       body,
			}, nil
		}),
		CheckRedirect: func(*http.Request, []*http.Request) error { return redirectErr },
	}
	c, reports := observedClient(t, protocol.ProtocolBindingJSONRPC, client.WithHTTPClient(httpClient))
	_, err := c.SendMessage(context.Background(), protocol.SendMessageParams{})
	require.ErrorIs(t, err, redirectErr)
	got := takeCompletion(t, reports, protocol.MethodMessageSend)
	assert.ErrorIs(t, got.Err, redirectErr)
	assert.Equal(t, http.StatusTemporaryRedirect, got.HTTPStatus)
	assert.Equal(t, int32(1), body.closes.Load())
	assertNoCompletion(t, reports)
}

func TestCallObserverUsesFinalRedirectResponseStatus(t *testing.T) {
	for _, binding := range bindings {
		for _, streaming := range []bool{false, true} {
			for _, redirect := range []int{http.StatusFound, http.StatusTemporaryRedirect} {
				t.Run(fmt.Sprintf("%s/stream=%t/redirect=%d", binding, streaming, redirect), func(t *testing.T) {
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if strings.HasSuffix(r.URL.Path, "/followed") {
							wantMethod := http.MethodGet
							if redirect == http.StatusTemporaryRedirect {
								wantMethod = http.MethodPost
							}
							assert.Equal(t, wantMethod, r.Method)
							w.WriteHeader(http.StatusForbidden)
							return
						}
						assert.Equal(t, http.MethodPost, r.Method)
						http.Redirect(w, r, "/followed", redirect)
					}))
					defer server.Close()
					c, reports := observeClient(t, server.URL, binding)
					params := protocol.SendMessageParams{}
					operation := protocol.MethodMessageSend
					var err error
					if streaming {
						operation = protocol.MethodMessageStream
						_, err = c.StreamMessage(context.Background(), params)
					} else {
						_, err = c.SendMessage(context.Background(), params)
					}
					require.ErrorContains(t, err, "403")
					got := takeCompletion(t, reports, operation)
					assert.ErrorContains(t, got.Err, "403")
					assert.Equal(t, http.StatusForbidden, got.HTTPStatus)
					assertNoCompletion(t, reports)
				})
			}
		}
	}
}

type readCloseTracker struct {
	reader io.Reader
	reads  atomic.Int32
	closes atomic.Int32
}

func (b *readCloseTracker) Read(p []byte) (int, error) {
	b.reads.Add(1)
	return b.reader.Read(p)
}

func (b *readCloseTracker) Close() error {
	b.closes.Add(1)
	return nil
}

func TestCallObserverClosesUnreadStreamSetupErrorBody(t *testing.T) {
	for _, binding := range bindings {
		t.Run(binding, func(t *testing.T) {
			body := &readCloseTracker{reader: strings.NewReader(rpcError)}
			c, reports := observedClient(t, binding,
				reply(http.StatusOK, protocol.MediaTypeJSON+"; charset=utf-8", body))
			_, err := c.StreamMessage(context.Background(), protocol.SendMessageParams{})
			require.ErrorContains(t, err, "Content-Type")
			got := takeCompletion(t, reports, protocol.MethodMessageStream)
			assert.Equal(t, http.StatusOK, got.HTTPStatus)
			assert.Equal(t, client.CallResultNone, got.ResultKind)
			assert.ErrorContains(t, got.Err, "Content-Type")
			var rpc *client.JSONRPCError
			assert.False(t, errors.As(got.Err, &rpc), "the unread error body must not be parsed")
			assert.Zero(t, body.reads.Load())
			assert.Equal(t, int32(1), body.closes.Load())
			assertNoCompletion(t, reports)
		})
	}
}

func TestCallObserverStreamOutcomes(t *testing.T) {
	for _, binding := range bindings {
		t.Run(binding, func(t *testing.T) {
			message := sseFrame(boundResult(binding, messageResponse))
			working := statusFrame(binding, protocol.TaskStateWorking)
			completed := statusFrame(binding, protocol.TaskStateCompleted)
			badFrame := sseFrame(`{`)
			if binding == protocol.ProtocolBindingJSONRPC {
				badFrame = sseFrame(rpcError)
			}
			for _, tc := range []struct {
				name     string
				frames   string
				count    int
				kind     client.CallResultKind
				state    protocol.TaskState
				frameErr bool
				endErr   error
			}{
				{name: "message", frames: message, count: 1, kind: client.CallResultMessage},
				{name: "message then error", frames: message + badFrame, count: 1, kind: client.CallResultMessage, frameErr: true},
				{name: "error only", frames: badFrame, frameErr: true},
				{name: "empty", endErr: client.ErrIncompleteStream},
				{name: "working then EOF", frames: working, count: 1, kind: client.CallResultTask, state: protocol.TaskStateWorking, endErr: client.ErrIncompleteStream},
				{name: "submitted then EOF", frames: statusFrame(binding, protocol.TaskStateSubmitted), count: 1, kind: client.CallResultTask, state: protocol.TaskStateSubmitted, endErr: client.ErrIncompleteStream},
				{name: "partial event after message", frames: message + "data: {", count: 1, kind: client.CallResultMessage, endErr: io.ErrUnexpectedEOF},
				{name: "working then complete", frames: working + completed, count: 2, kind: client.CallResultTask, state: protocol.TaskStateCompleted},
				{name: "recover then complete", frames: working + badFrame + completed, count: 2, kind: client.CallResultTask, state: protocol.TaskStateCompleted, frameErr: true},
				{name: "working then protocol failure", frames: working + badFrame, count: 1, kind: client.CallResultTask, state: protocol.TaskStateWorking, frameErr: true},
				{name: "complete then EOF", frames: sseFrame(boundResult(binding, `{"task":{"status":{"state":"TASK_STATE_COMPLETED"}}}`)), count: 1, kind: client.CallResultTask, state: protocol.TaskStateCompleted},
				{name: "input required", frames: statusFrame(binding, protocol.TaskStateInputRequired), count: 1, kind: client.CallResultTask, state: protocol.TaskStateInputRequired},
				{name: "auth required", frames: statusFrame(binding, protocol.TaskStateAuthRequired), count: 1, kind: client.CallResultTask, state: protocol.TaskStateAuthRequired},
				{name: "canceled task", frames: statusFrame(binding, protocol.TaskStateCanceled), count: 1, kind: client.CallResultTask, state: protocol.TaskStateCanceled},
				{name: "last artifact is not terminal", frames: sseFrame(boundResult(binding, `{"artifactUpdate":{"taskId":"task","artifact":{},"lastChunk":true}}`)), count: 1, kind: client.CallResultTask, endErr: client.ErrIncompleteStream},
			} {
				t.Run(tc.name, func(t *testing.T) {
					body := io.NopCloser(strings.NewReader(tc.frames))
					c, reports := observedClient(t, binding, reply(200, protocol.MediaTypeEventStream, body))
					events, err := c.StreamMessage(context.Background(), protocol.SendMessageParams{})
					require.NoError(t, err)
					require.Len(t, drainStream(t, events), tc.count, "keep delivering the same events")
					got := takeCompletion(t, reports, protocol.MethodMessageStream)
					assert.Equal(t, 200, got.HTTPStatus)
					assert.Equal(t, tc.kind, got.ResultKind)
					assert.Equal(t, tc.state, got.TaskState)
					if tc.frameErr {
						require.Error(t, got.StreamEventError)
						if binding == protocol.ProtocolBindingJSONRPC {
							var rpc *client.JSONRPCError
							require.ErrorAs(t, got.StreamEventError, &rpc)
							assert.Equal(t, "remote failed", rpc.Message)
						} else {
							var syntax *json.SyntaxError
							require.ErrorAs(t, got.StreamEventError, &syntax)
						}
					} else {
						assert.NoError(t, got.StreamEventError)
					}
					switch {
					case tc.endErr != nil:
						assert.ErrorIs(t, got.Err, tc.endErr)
					case tc.frameErr && tc.state != protocol.TaskStateCompleted:
						assert.ErrorIs(t, got.Err, got.StreamEventError)
					default:
						assert.NoError(t, got.Err)
					}
					assertNoCompletion(t, reports)
				})
			}
		})
	}
}

func TestCallObserverBeforeDeliveringTerminalFrame(t *testing.T) {
	for _, binding := range bindings {
		t.Run(binding, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			body := io.NopCloser(strings.NewReader(statusFrame(binding, protocol.TaskStateCompleted)))
			c, reports := observedClient(t, binding, reply(200, protocol.MediaTypeEventStream, body), client.WithChannelSize(0))
			events, err := c.StreamMessage(ctx, protocol.SendMessageParams{})
			require.NoError(t, err)
			// Nobody is receiving from this unbuffered stream yet.
			got := takeCompletion(t, reports, protocol.MethodMessageStream)
			assert.Equal(t, protocol.TaskStateCompleted, got.TaskState)
			assert.NoError(t, got.Err)
			frames := drainStream(t, events)
			require.Len(t, frames, 1)
			require.NotNil(t, frames[0].GetStatusUpdate())
			assertNoCompletion(t, reports)
		})
	}
}

func TestCallObserverStreamCancellation(t *testing.T) {
	for _, binding := range bindings {
		t.Run(binding, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			bodyReader := io.MultiReader(strings.NewReader(statusFrame(binding, protocol.TaskStateWorking)), cancelReader{ctx})
			c, reports := observedClient(t, binding, reply(200, protocol.MediaTypeEventStream, io.NopCloser(bodyReader)), client.WithChannelSize(0))
			events, err := c.StreamMessage(ctx, protocol.SendMessageParams{})
			require.NoError(t, err)
			select {
			case event := <-events:
				require.NotNil(t, event.GetStatusUpdate())
			case <-time.After(3 * time.Second):
				t.Fatal("no working frame")
			}
			// Cancel while the next network read is waiting rather than using a
			// finite data source that could race cancellation with clean EOF.
			cancel()
			drainStream(t, events)
			got := takeCompletion(t, reports, protocol.MethodMessageStream)
			assert.ErrorIs(t, got.Err, context.Canceled)
			assert.Equal(t, protocol.TaskStateWorking, got.TaskState)
			assertNoCompletion(t, reports)
		})
	}
}

type cancelReader struct{ ctx context.Context }

func (r cancelReader) Read([]byte) (int, error) {
	<-r.ctx.Done()
	return 0, r.ctx.Err()
}

func TestCallObserverHTTPClientTimeout(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				response := boundResult(protocol.ProtocolBindingJSONRPC, messageResponse)
				if stream {
					w.Header().Set("Content-Type", protocol.MediaTypeEventStream)
					response = sseFrame(response)
				} else {
					w.Header().Set("Content-Type", protocol.MediaTypeJSON)
				}
				_, _ = io.WriteString(w, response)
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}))
			defer srv.Close()
			c, reports := observeClient(t, srv.URL, protocol.ProtocolBindingJSONRPC, client.WithTimeout(500*time.Millisecond))
			operation := protocol.MethodMessageSend
			if stream {
				events, err := c.StreamMessage(context.Background(), protocol.SendMessageParams{})
				require.NoError(t, err)
				require.Len(t, drainStream(t, events), 1)
				operation = protocol.MethodMessageStream
			} else {
				response, err := c.SendMessage(context.Background(), protocol.SendMessageParams{})
				require.NoError(t, err)
				require.NotNil(t, response.GetMessage())
			}
			got := takeCompletion(t, reports, operation)
			assert.Equal(t, 200, got.HTTPStatus)
			assert.Equal(t, client.CallResultMessage, got.ResultKind)
			// Some supported Go versions expose a body timeout only through net.Error.
			var timeout net.Error
			require.ErrorAs(t, got.Err, &timeout)
			assert.True(t, timeout.Timeout())
			assertNoCompletion(t, reports)
		})
	}
}

func TestCallObserverConcurrentCallsAndScope(t *testing.T) {
	const calls = 16
	option := client.WithHTTPReqHandler(requestHandlerFunc(func(_ context.Context, _ *http.Client, req *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		mediaType, response := protocol.MediaTypeJSON, boundResult(protocol.ProtocolBindingJSONRPC, messageResponse)
		if strings.Contains(string(body), protocol.MethodTasksGet) {
			response = boundResult(protocol.ProtocolBindingJSONRPC, `{"id":"task"}`)
		}
		if req.Header.Get("Accept") == protocol.MediaTypeEventStream {
			mediaType = protocol.MediaTypeEventStream
			response = statusFrame(protocol.ProtocolBindingJSONRPC, protocol.TaskStateCompleted)
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {mediaType}}, Body: io.NopCloser(strings.NewReader(response))}, nil
	}))
	c, reports := observedClient(t, protocol.ProtocolBindingJSONRPC, option)
	ctx := context.Background()
	var wg sync.WaitGroup
	for i := 0; i < calls; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := c.SendMessage(ctx, protocol.SendMessageParams{})
			assert.NoError(t, err)
		}()
	}
	wg.Wait()
	_, err := c.GetTasks(ctx, protocol.TaskQueryParams{ID: "task"})
	require.NoError(t, err)
	events, err := c.ResubscribeTask(ctx, protocol.TaskIDParams{ID: "task"})
	require.NoError(t, err)
	require.Len(t, drainStream(t, events), 1)
	for i := 0; i < calls; i++ {
		got := takeCompletion(t, reports, protocol.MethodMessageSend)
		assert.NoError(t, got.Err)
	}
	assertNoCompletion(t, reports)
}

func TestCallObserverDisabled(t *testing.T) {
	body := io.NopCloser(strings.NewReader(boundResult(protocol.ProtocolBindingJSONRPC, messageResponse)))
	c, reports := observedClient(t, protocol.ProtocolBindingJSONRPC, reply(200, protocol.MediaTypeJSON, body), client.WithCallCompletionCallback(nil))
	response, err := c.SendMessage(context.Background(), protocol.SendMessageParams{})
	require.NoError(t, err)
	require.NotNil(t, response.GetMessage())
	assertNoCompletion(t, reports)
}
