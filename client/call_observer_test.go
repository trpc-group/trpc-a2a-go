// Tencent is pleased to support the open source community by making trpc-a2a-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-a2a-go is licensed under the Apache License Version 2.0.

package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-a2a-go/protocol"
)

const (
	directReply = `{"kind":"message","role":"agent","messageId":"reply","parts":[{"kind":"text","text":"hello"}]}`
	rpcFailure  = `{"jsonrpc":"2.0","id":"test","error":{"code":-32603,"message":"remote failed"}}`
)

type completionReport struct {
	ctx context.Context
	CallCompletion
}

func newObservedClient(t *testing.T, url string, opts ...Option) (*A2AClient, <-chan completionReport) {
	t.Helper()
	reports := make(chan completionReport, 64)
	options := append([]Option{WithCallCompletionCallback(func(ctx context.Context, call CallCompletion) {
		reports <- completionReport{ctx, call}
	})}, opts...)
	c, err := NewA2AClient(url, options...)
	require.NoError(t, err)
	return c, reports
}

func takeCompletion(t *testing.T, reports <-chan completionReport, operation string) completionReport {
	t.Helper()
	select {
	case got := <-reports:
		require.Equal(t, operation, got.Operation)
		require.False(t, got.CompletedAt.IsZero())
		require.GreaterOrEqual(t, got.Duration, time.Duration(0))
		return got
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for call completion")
		return completionReport{}
	}
}

func requireNoCompletion(t *testing.T, reports <-chan completionReport) {
	t.Helper()
	select {
	case got := <-reports:
		t.Fatalf("unexpected completion: %+v", got.CallCompletion)
	default:
	}
}

func drainObservedStream(t *testing.T, events <-chan protocol.StreamingMessageEvent) []protocol.StreamingMessageEvent {
	t.Helper()
	var received []protocol.StreamingMessageEvent
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	for {
		select {
		case event, ok := <-events:
			if !ok {
				return received
			}
			received = append(received, event)
		case <-timer.C:
			t.Fatal("timed out draining SSE events")
			return nil
		}
	}
}

func observedReply(status int, mediaType string, body io.ReadCloser) Option {
	return WithHTTPReqHandler(httpReqHandlerFunc(func(context.Context, *http.Client, *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {mediaType}}, Body: body}, nil
	}))
}

func rpcResult(result string) string {
	return `{"jsonrpc":"2.0","id":"test","result":` + result + "}"
}

func sseData(data string) string {
	return "data: " + data + "\n\n"
}

func statusFrame(state protocol.TaskState, final bool) string {
	status := fmt.Sprintf(`{"kind":"status-update","taskId":"task","contextId":"ctx","status":{"state":%q},"final":%t}`, state, final)
	return sseData(rpcResult(status))
}

func TestCallObserverUnary(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		body       string
		kind       CallResultKind
		state      protocol.TaskState
		returnsErr bool
		reportErr  error
		rpcErr     bool
	}{
		{name: "direct message", status: 200, body: rpcResult(directReply), kind: CallResultMessage},
		{name: "empty reply", status: 200, body: rpcResult(`{"kind":"message"}`), kind: CallResultMessage, reportErr: ErrInvalidDirectMessage},
		{name: "returned task failure", status: 200, body: rpcResult(`{"kind":"task","status":{"state":"failed"}}`), kind: CallResultTask, state: protocol.TaskStateFailed},
		{name: "nonblocking task", status: 200, body: rpcResult(`{"kind":"task","status":{"state":"submitted"}}`), kind: CallResultTask, state: protocol.TaskStateSubmitted},
		{name: "RPC error in HTTP 200", status: 200, body: rpcFailure, returnsErr: true, rpcErr: true},
		{name: "RPC error in HTTP 403", status: 403, body: rpcFailure, returnsErr: true, rpcErr: true},
		{name: "malformed body", status: 200, body: "{", returnsErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, reports := newObservedClient(t, "http://unused.test", observedReply(tc.status, "application/json", io.NopCloser(strings.NewReader(tc.body))))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			response, err := c.SendMessage(ctx, protocol.SendMessageParams{RPCID: "test"})
			if tc.returnsErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.NotNil(t, response)
			}
			got := takeCompletion(t, reports, "message/send")
			assert.Same(t, ctx, got.ctx)
			assert.Equal(t, tc.status, got.HTTPStatus)
			assert.Equal(t, tc.kind, got.ResultKind)
			assert.Equal(t, tc.state, got.TaskState)
			switch {
			case tc.rpcErr:
				var rpc *JSONRPCError
				require.ErrorAs(t, got.Err, &rpc)
				assert.Equal(t, -32603, rpc.Code)
			case tc.reportErr != nil:
				assert.ErrorIs(t, got.Err, tc.reportErr)
			default:
				assert.ErrorIs(t, got.Err, err)
			}
			requireNoCompletion(t, reports)
		})
	}
}

func TestCallObserverSetupFailures(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		t.Run(fmt.Sprintf("streaming=%t", streaming), func(t *testing.T) {
			requestErr := errors.New("no upstream response")
			c, reports := newObservedClient(t, "http://unused.test", WithHTTPReqHandler(httpReqHandlerFunc(
				func(context.Context, *http.Client, *http.Request) (*http.Response, error) {
					return nil, requestErr
				})))
			ctx := context.Background()
			operation := "message/send"
			send := func(params protocol.SendMessageParams) error {
				_, err := c.SendMessage(ctx, params)
				return err
			}
			if streaming {
				operation = "message/stream"
				send = func(params protocol.SendMessageParams) error {
					_, err := c.StreamMessage(ctx, params)
					return err
				}
			}
			err := send(protocol.SendMessageParams{Metadata: map[string]interface{}{"unsupported": make(chan int)}})
			require.ErrorContains(t, err, "failed to marshal params")
			got := takeCompletion(t, reports, operation)
			assert.Zero(t, got.HTTPStatus)
			assert.ErrorIs(t, got.Err, err)

			err = send(protocol.SendMessageParams{})
			require.ErrorIs(t, err, requestErr)
			got = takeCompletion(t, reports, operation)
			assert.Zero(t, got.HTTPStatus)
			assert.ErrorIs(t, got.Err, requestErr)
			requireNoCompletion(t, reports)
		})
	}
}

func TestCallObserverJSONRPCStreamSetupError(t *testing.T) {
	t.Run("HTTP 200 application/json", func(t *testing.T) {
		c, reports := newObservedClient(t, "http://unused.test", observedReply(http.StatusOK, "application/json; charset=utf-8",
			io.NopCloser(strings.NewReader(rpcFailure))))
		_, err := c.StreamMessage(context.Background(), protocol.SendMessageParams{})
		require.ErrorContains(t, err, "Content-Type")
		got := takeCompletion(t, reports, "message/stream")
		assert.Equal(t, http.StatusOK, got.HTTPStatus)
		assert.ErrorContains(t, got.Err, "Content-Type")
		var rpc *JSONRPCError
		assert.False(t, errors.As(got.Err, &rpc), "setup failure must not read the non-SSE body")
		requireNoCompletion(t, reports)
	})
	t.Run("HTTP 403 application/json", func(t *testing.T) {
		c, reports := newObservedClient(t, "http://unused.test", observedReply(http.StatusForbidden, "application/json; charset=utf-8",
			io.NopCloser(strings.NewReader(rpcFailure))))
		_, err := c.StreamMessage(context.Background(), protocol.SendMessageParams{})
		require.Error(t, err)
		got := takeCompletion(t, reports, "message/stream")
		assert.Equal(t, http.StatusForbidden, got.HTTPStatus)
		var rpc *JSONRPCError
		require.ErrorAs(t, got.Err, &rpc)
		assert.Equal(t, -32603, rpc.Code)
		requireNoCompletion(t, reports)
	})
}

type blockedSetupBody struct {
	release   chan struct{}
	closeOnce sync.Once
	reads     atomic.Int32
	closes    atomic.Int32
}

func newBlockedSetupBody() *blockedSetupBody {
	return &blockedSetupBody{release: make(chan struct{})}
}

func (b *blockedSetupBody) Read([]byte) (int, error) {
	b.reads.Add(1)
	<-b.release
	return 0, io.EOF
}

func (b *blockedSetupBody) Close() error {
	b.closes.Add(1)
	b.closeOnce.Do(func() { close(b.release) })
	return nil
}

func TestCallObserverStreamSetupFailureDoesNotReadBlockedBody(t *testing.T) {
	body := newBlockedSetupBody()
	c, reports := newObservedClient(t, "http://unused.test",
		observedReply(http.StatusOK, "application/json", body))
	start := time.Now()
	_, err := c.StreamMessage(context.Background(), protocol.SendMessageParams{})
	require.ErrorContains(t, err, "Content-Type")
	assert.Less(t, time.Since(start), 200*time.Millisecond,
		"setup failure must not wait for a background body read")
	got := takeCompletion(t, reports, "message/stream")
	assert.Equal(t, http.StatusOK, got.HTTPStatus)
	assert.ErrorContains(t, got.Err, "Content-Type")
	assert.Zero(t, body.reads.Load(), "setup failure must not start reading the error body")
	assert.Equal(t, int32(1), body.closes.Load())
	requireNoCompletion(t, reports)
}

func TestCallObserverLegacyStream(t *testing.T) {
	message := sseData(rpcResult(directReply))
	working := statusFrame(protocol.TaskStateWorking, false)
	done := statusFrame(protocol.TaskStateCompleted, true)
	badFrame := sseData(rpcFailure)
	for _, tc := range []struct {
		name     string
		frames   string
		count    int
		kind     CallResultKind
		state    protocol.TaskState
		frameErr bool
		err      error
	}{
		{name: "direct message", frames: message, count: 1, kind: CallResultMessage},
		{name: "plain legacy frame and explicit close", frames: sseData(directReply) + "event: close\ndata: done\n\n", count: 1, kind: CallResultMessage},
		{name: "streamed messages", frames: message + message, count: 2, kind: CallResultMessage, err: ErrInvalidDirectMessage},
		{name: "metadata-only message", frames: sseData(rpcResult(`{"kind":"message","messageId":"reply","role":"agent","metadata":{"stateDelta":{}}}`)), count: 1, kind: CallResultMessage},
		{name: "empty message", frames: sseData(`{"kind":"message"}`), count: 1, kind: CallResultMessage, err: ErrInvalidDirectMessage},
		{name: "mixed direct and task", frames: message + done, count: 2, kind: CallResultTask, state: protocol.TaskStateCompleted},
		{name: "streaming messages in task round", frames: statusFrame(protocol.TaskStateSubmitted, false) + message + message + statusFrame(protocol.TaskStateCompleted, false), count: 4, kind: CallResultTask, state: protocol.TaskStateCompleted},
		{name: "empty", err: ErrIncompleteStream},
		{name: "unfinished task", frames: working, count: 1, kind: CallResultTask, state: protocol.TaskStateWorking, err: ErrIncompleteStream},
		{name: "truncated empty data", frames: message + "data:", count: 1, kind: CallResultMessage, err: io.ErrUnexpectedEOF},
		{name: "recover from bad frame", frames: working + badFrame + done, count: 2, kind: CallResultTask, state: protocol.TaskStateCompleted, frameErr: true},
		{name: "error instead of complete reply", frames: message + badFrame, count: 1, kind: CallResultMessage, frameErr: true},
		{name: "legacy final marker", frames: statusFrame(protocol.TaskStateWorking, true), count: 1, kind: CallResultTask, state: protocol.TaskStateWorking},
		{name: "input required", frames: statusFrame(protocol.TaskStateInputRequired, false), count: 1, kind: CallResultTask, state: protocol.TaskStateInputRequired},
		{name: "auth required", frames: statusFrame(protocol.TaskStateAuthRequired, false), count: 1, kind: CallResultTask, state: protocol.TaskStateAuthRequired},
		{name: "rejected task", frames: statusFrame(protocol.TaskStateRejected, false), count: 1, kind: CallResultTask, state: protocol.TaskStateRejected},
		{name: "unknown status update", frames: statusFrame(protocol.TaskStateUnknown, false), count: 1, kind: CallResultTask, state: protocol.TaskStateUnknown},
		{name: "complete task snapshot", frames: sseData(rpcResult(`{"kind":"task","status":{"state":"completed"}}`)), count: 1, kind: CallResultTask, state: protocol.TaskStateCompleted},
		{name: "unknown task snapshot", frames: sseData(rpcResult(`{"kind":"task","status":{"state":"unknown"}}`)), count: 1, kind: CallResultTask, state: protocol.TaskStateUnknown},
		{name: "last artifact only", frames: sseData(`{"kind":"artifact-update","artifact":{},"lastChunk":true}`), count: 1, kind: CallResultTask, err: ErrIncompleteStream},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, reports := newObservedClient(t, "http://unused.test",
				observedReply(http.StatusOK, "text/event-stream", io.NopCloser(strings.NewReader(tc.frames))))
			events, err := c.StreamMessage(context.Background(), protocol.SendMessageParams{RPCID: "test"})
			require.NoError(t, err)
			require.Len(t, drainObservedStream(t, events), tc.count)
			got := takeCompletion(t, reports, "message/stream")
			assert.Equal(t, http.StatusOK, got.HTTPStatus)
			assert.Equal(t, tc.kind, got.ResultKind)
			assert.Equal(t, tc.state, got.TaskState)
			wantErr := tc.err
			if tc.frameErr {
				var rpc *JSONRPCError
				require.ErrorAs(t, got.StreamEventError, &rpc)
				assert.Equal(t, -32603, rpc.Code)
				if tc.state != protocol.TaskStateCompleted {
					wantErr = got.StreamEventError
				}
			} else {
				assert.NoError(t, got.StreamEventError)
			}
			assert.ErrorIs(t, got.Err, wantErr)
			requireNoCompletion(t, reports)
		})
	}
}

func TestCallObserverBeforeSlowConsumer(t *testing.T) {
	for _, task := range []bool{false, true} {
		t.Run(fmt.Sprintf("task=%t", task), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			frames := sseData(rpcResult(directReply))
			release := make(chan struct{})
			if task {
				frames = statusFrame(protocol.TaskStateWorking, false) + statusFrame(protocol.TaskStateCompleted, true)
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, frames)
				w.(http.Flusher).Flush()
				if task {
					<-release
				}
			}))
			t.Cleanup(func() {
				cancel()
				close(release)
				srv.Close()
			})
			c, reports := newObservedClient(t, srv.URL, WithChannelSize(2), WithTimeout(time.Second))
			events, err := c.StreamMessage(ctx, protocol.SendMessageParams{})
			require.NoError(t, err)
			assert.Equal(t, 2, cap(events))
			got := takeCompletion(t, reports, "message/stream")
			require.NoError(t, got.Err)
			received := drainObservedStream(t, events)
			if task {
				require.Len(t, received, 2)
				assert.Equal(t, protocol.TaskStateCompleted, got.TaskState)
				assert.Equal(t, protocol.TaskStateWorking, received[0].Result.(*protocol.TaskStatusUpdateEvent).Status.State)
				assert.True(t, received[1].Result.(*protocol.TaskStatusUpdateEvent).Final)
			} else {
				require.Len(t, received, 1)
				assert.Equal(t, CallResultMessage, got.ResultKind)
			}
			requireNoCompletion(t, reports)
		})
	}
}

func TestCallObserverHTTPClientTimeout(t *testing.T) {
	t.Run("unary", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, rpcResult(directReply))
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}))
		t.Cleanup(srv.Close)
		c, reports := newObservedClient(t, srv.URL, WithTimeout(200*time.Millisecond))
		response, err := c.SendMessage(context.Background(), protocol.SendMessageParams{})
		require.NoError(t, err, "preserve the decoded legacy response")
		require.IsType(t, &protocol.Message{}, response.Result)
		got := takeCompletion(t, reports, "message/send")
		assert.Equal(t, http.StatusOK, got.HTTPStatus)
		var timeout net.Error
		require.ErrorAs(t, got.Err, &timeout)
		assert.True(t, timeout.Timeout())
		requireNoCompletion(t, reports)
	})

	t.Run("stream with no consumer", func(t *testing.T) {
		remoteCanceled := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, statusFrame(protocol.TaskStateWorking, false))
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			close(remoteCanceled)
		}))
		t.Cleanup(srv.Close)
		c, reports := newObservedClient(t, srv.URL, WithTimeout(200*time.Millisecond), WithChannelSize(0))
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		events, err := c.StreamMessage(ctx, protocol.SendMessageParams{})
		require.NoError(t, err)
		select {
		case <-remoteCanceled:
		case <-time.After(2 * time.Second):
			t.Fatal("server did not observe the HTTP client timeout")
		}
		frames := drainObservedStream(t, events)
		require.Len(t, frames, 1, "decoded frame must still reach the caller")
		got := takeCompletion(t, reports, "message/stream")
		assert.Equal(t, http.StatusOK, got.HTTPStatus)
		assert.Equal(t, protocol.TaskStateWorking, got.TaskState)
		assert.Equal(t, protocol.TaskStateWorking, frames[0].Result.(*protocol.TaskStatusUpdateEvent).Status.State)
		var timeout net.Error
		require.ErrorAs(t, got.Err, &timeout)
		assert.True(t, timeout.Timeout())
		requireNoCompletion(t, reports)
	})
}

func TestCallObserverCallerStopsStream(t *testing.T) {
	for _, expected := range []error{context.Canceled, context.DeadlineExceeded} {
		t.Run(expected.Error(), func(t *testing.T) {
			blocked := make(chan struct{})
			body, writer := io.Pipe()
			defer writer.Close()
			defer body.Close()
			go func() {
				_, _ = io.WriteString(writer, statusFrame(protocol.TaskStateWorking, false))
				close(blocked)
			}()
			ctx, cancel := context.WithCancel(context.Background())
			if expected == context.DeadlineExceeded {
				cancel()
				ctx, cancel = context.WithTimeout(context.Background(), 200*time.Millisecond)
			}
			defer cancel()
			c, reports := newObservedClient(t, "http://unused.test", observedReply(http.StatusOK, "text/event-stream", body))
			events, err := c.StreamMessage(ctx, protocol.SendMessageParams{})
			require.NoError(t, err)
			select {
			case <-blocked:
			case <-time.After(time.Second):
				t.Fatal("stream never started reading")
			}
			if expected == context.Canceled {
				cancel()
			}
			drainObservedStream(t, events)
			got := takeCompletion(t, reports, "message/stream")
			assert.ErrorIs(t, got.Err, expected)
			requireNoCompletion(t, reports)
		})
	}
}

// This transport depends on the legacy cancel hook instead of request context.
type legacyTimeoutTransport struct {
	canceled chan struct{}
}

func (r legacyTimeoutTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	defer req.Body.Close()
	select {
	case <-r.canceled:
		return nil, errors.New("transport canceled")
	case <-time.After(2 * time.Second):
		return nil, errors.New("transport did not receive CancelRequest")
	}
}

func (r legacyTimeoutTransport) CancelRequest(*http.Request) {
	close(r.canceled)
}

func TestCallObserverForwardsLegacyTransportCancellation(t *testing.T) {
	transport := legacyTimeoutTransport{canceled: make(chan struct{})}
	c, reports := newObservedClient(t, "http://unused.test",
		WithHTTPClient(&http.Client{Transport: transport, Timeout: 100 * time.Millisecond}))
	_, err := c.SendMessage(context.Background(), protocol.SendMessageParams{})
	require.Error(t, err)
	got := takeCompletion(t, reports, "message/send")
	assert.Zero(t, got.HTTPStatus)
	var timeout net.Error
	require.ErrorAs(t, got.Err, &timeout)
	assert.True(t, timeout.Timeout())
	select {
	case <-transport.canceled:
	default:
		t.Error("HTTP client timeout did not reach the transport")
	}
	requireNoCompletion(t, reports)
}

func TestCallObserverTracksLastSendPOST(t *testing.T) {
	for _, status := range []int{http.StatusFound, http.StatusTemporaryRedirect} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("X-Auxiliary") != "" {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				switch r.URL.Path {
				case "/":
					http.Redirect(w, r, "/followed", status)
				case "/followed":
					w.WriteHeader(http.StatusForbidden)
				default:
					w.WriteHeader(http.StatusServiceUnavailable)
				}
			}))
			t.Cleanup(srv.Close)
			handlerErr := errors.New("middleware returned no Send response")
			middleware := middlewareFunc(func(next HTTPReqHandler) HTTPReqHandler {
				return httpReqHandlerFunc(func(ctx context.Context, hc *http.Client, req *http.Request) (*http.Response, error) {
					resp, err := next.Handle(ctx, hc, req.Clone(ctx))
					if err != nil {
						return nil, err
					}
					_ = resp.Body.Close()
					aux, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL, nil)
					if err != nil {
						return nil, err
					}
					aux.Header.Set("X-Auxiliary", "1")
					resp, err = next.Handle(ctx, hc, aux)
					if err != nil {
						return nil, err
					}
					_ = resp.Body.Close()
					return nil, handlerErr
				})
			})
			c, reports := newObservedClient(t, srv.URL, WithMiddleware(middleware))
			_, err := c.SendMessage(context.Background(), protocol.SendMessageParams{})
			require.ErrorIs(t, err, handlerErr)
			got := takeCompletion(t, reports, "message/send")
			assert.ErrorIs(t, got.Err, handlerErr)
			want := http.StatusFound
			if status == http.StatusTemporaryRedirect {
				want = http.StatusForbidden
			}
			assert.Equal(t, want, got.HTTPStatus)
			requireNoCompletion(t, reports)
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestSendPostTransportMatchesRedirectWithoutGetBody(t *testing.T) {
	const target = "http://example.test/"
	initialReq, err := http.NewRequest(http.MethodPost, target,
		strings.NewReader(`{"jsonrpc":"2.0","id":"1","method":"message/send","params":{}}`))
	require.NoError(t, err)
	initialResp := &http.Response{
		StatusCode: http.StatusTemporaryRedirect,
		Body:       io.NopCloser(strings.NewReader("")),
	}
	var calls int
	observed := &sendPostTransport{
		next: roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++
			if calls == 1 {
				return initialResp, nil
			}
			return &http.Response{
				StatusCode: http.StatusForbidden,
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		}),
		target: target,
		method: protocol.MethodMessageSend,
	}

	resp, err := observed.RoundTrip(initialReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusTemporaryRedirect, resp.StatusCode)

	redirectReq, err := http.NewRequest(http.MethodPost, "http://example.test/followed", nil)
	require.NoError(t, err)
	redirectReq.Response = initialResp
	redirectReq.GetBody = nil

	resp, err = observed.RoundTrip(redirectReq)
	require.NoError(t, err)
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)
	status, ok := observed.statusCode()
	require.True(t, ok)
	assert.Equal(t, http.StatusForbidden, status)
}

func TestCallObserverConcurrentScopeAndWireFormat(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Empty(t, r.Header.Get("A2A-Version"))
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `{"name":"agent","protocolVersion":"0.2.5"}`)
			return
		}
		var request struct {
			JSONRPC string `json:"jsonrpc"`
			Method  string `json:"method"`
			Params  struct {
				Message protocol.Message `json:"message"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); !assert.NoError(t, err) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		assert.Equal(t, "2.0", request.JSONRPC)
		switch request.Method {
		case "message/send", "message/stream":
			assert.Equal(t, protocol.KindMessage, request.Params.Message.Kind)
			assert.Equal(t, protocol.MessageRoleUser, request.Params.Message.Role)
			assert.Equal(t, "observer-test", r.Header.Get("X-Client"))
			response := rpcResult(directReply)
			if request.Method == "message/stream" {
				w.Header().Set("Content-Type", "text/event-stream")
				response = sseData(response)
			}
			_, _ = io.WriteString(w, response)
		case "tasks/get":
			_, _ = io.WriteString(w, rpcResult(`{"kind":"task","id":"task","status":{"state":"completed"}}`))
		case "tasks/resubscribe":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, statusFrame(protocol.TaskStateCompleted, true))
		default:
			t.Errorf("unexpected method %q", request.Method)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(srv.Close)
	c, reports := newObservedClient(t, srv.URL, WithTimeout(time.Second), WithAPIKeyAuth("observer-test", "X-Client"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	params := protocol.SendMessageParams{RPCID: "test", Message: protocol.NewMessage(protocol.MessageRoleUser, []protocol.Part{protocol.NewTextPart("hello")})}
	const calls = 12
	var wg sync.WaitGroup
	for i := 0; i < calls; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := c.SendMessage(ctx, params)
			assert.NoError(t, err)
		}()
	}
	wg.Wait()
	for i := 0; i < calls; i++ {
		got := takeCompletion(t, reports, "message/send")
		assert.NoError(t, got.Err)
	}
	events, err := c.StreamMessage(ctx, params)
	require.NoError(t, err)
	require.Len(t, drainObservedStream(t, events), 1)
	assert.NoError(t, takeCompletion(t, reports, "message/stream").Err)

	card, err := c.GetAgentCard(ctx, "")
	require.NoError(t, err)
	require.NotNil(t, card.ProtocolVersion)
	assert.Equal(t, "0.2.5", *card.ProtocolVersion)
	_, err = c.GetTasks(ctx, protocol.TaskQueryParams{ID: "task"})
	require.NoError(t, err)
	events, err = c.ResubscribeTask(ctx, protocol.TaskIDParams{ID: "task"})
	require.NoError(t, err)
	require.Len(t, drainObservedStream(t, events), 1)
	requireNoCompletion(t, reports)
}

// A client timeout while the caller is not reading must not discard an event
// the reader already decoded. Delivery keeps the existing backpressure: the
// decoded frame stays pending until the consumer receives it, and the stream
// then ends with the timeout error (or keeps the terminal report when the
// callback already completed on a terminal frame).
func TestStreamKeepsDecodedEventAfterClientTimeout(t *testing.T) {
	const timeout = 120 * time.Millisecond
	for _, observe := range []bool{false, true} {
		for _, terminal := range []bool{false, true} {
			t.Run(fmt.Sprintf("observe=%t/terminal=%t", observe, terminal), func(t *testing.T) {
				state := protocol.TaskStateWorking
				if terminal {
					state = protocol.TaskStateCompleted
				}
				remoteCanceled := make(chan struct{})
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, statusFrame(state, false))
					w.(http.Flusher).Flush()
					<-r.Context().Done()
					close(remoteCanceled)
				}))
				t.Cleanup(srv.Close)

				var c *A2AClient
				var reports <-chan completionReport
				var err error
				if observe {
					c, reports = newObservedClient(t, srv.URL, WithChannelSize(0), WithTimeout(timeout))
				} else {
					c, err = NewA2AClient(srv.URL, WithChannelSize(0), WithTimeout(timeout))
					require.NoError(t, err)
				}
				events, err := c.StreamMessage(context.Background(), protocol.SendMessageParams{})
				require.NoError(t, err)
				// The caller neither reads nor cancels until the HTTP client
				// timeout has fired.
				select {
				case <-remoteCanceled:
				case <-time.After(2 * time.Second):
					t.Fatal("server did not observe the HTTP client timeout")
				}
				frames := drainObservedStream(t, events)
				require.Len(t, frames, 1, "decoded frame must still reach the caller")
				assert.Equal(t, state, frames[0].Result.(*protocol.TaskStatusUpdateEvent).Status.State)
				if observe {
					got := takeCompletion(t, reports, "message/stream")
					assert.Equal(t, state, got.TaskState)
					if terminal {
						assert.NoError(t, got.Err)
					} else {
						var netErr net.Error
						require.ErrorAs(t, got.Err, &netErr)
						assert.True(t, netErr.Timeout())
					}
					requireNoCompletion(t, reports)
				}
			})
		}
	}
}

func TestCallObserverIgnoresRedirectedAuxiliaryPOSTStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			if r.Header.Get("X-Auxiliary") != "" {
				http.Redirect(w, r, "/aux-followed", http.StatusTemporaryRedirect)
				return
			}
			w.WriteHeader(http.StatusForbidden)
		case "/aux-followed":
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	handlerErr := errors.New("handler returns only an error")
	handler := httpReqHandlerFunc(func(ctx context.Context, hc *http.Client, req *http.Request) (*http.Response, error) {
		resp, err := hc.Do(req)
		if err != nil {
			return nil, err
		}
		_ = resp.Body.Close()
		aux, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/", nil)
		if err != nil {
			return nil, err
		}
		aux.Header.Set("X-Auxiliary", "1")
		resp, err = hc.Do(aux)
		if err != nil {
			return nil, err
		}
		_ = resp.Body.Close()
		return nil, handlerErr
	})
	c, reports := newObservedClient(t, srv.URL, WithHTTPReqHandler(handler))
	_, err := c.SendMessage(context.Background(), protocol.SendMessageParams{})
	require.ErrorIs(t, err, handlerErr)
	got := takeCompletion(t, reports, "message/send")
	assert.ErrorIs(t, got.Err, handlerErr)
	assert.Equal(t, http.StatusForbidden, got.HTTPStatus)
	requireNoCompletion(t, reports)
}

func TestCallObserverIgnoresSameURLAuxiliaryMethodStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), `"tasks/get"`) {
			if r.URL.Path == "/" {
				http.Redirect(w, r, "/aux-followed", http.StatusTemporaryRedirect)
				return
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(srv.Close)
	handlerErr := errors.New("handler returns only an error")
	handler := httpReqHandlerFunc(func(ctx context.Context, hc *http.Client, req *http.Request) (*http.Response, error) {
		resp, err := hc.Do(req)
		if err != nil {
			return nil, err
		}
		_ = resp.Body.Close()
		auxBody := `{"jsonrpc":"2.0","id":"aux","method":"tasks/get","params":{"id":"task"}}`
		aux, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/", strings.NewReader(auxBody))
		if err != nil {
			return nil, err
		}
		aux.Header.Set("Content-Type", "application/json")
		auxResp, err := hc.Do(aux)
		if err != nil {
			return nil, err
		}
		_ = auxResp.Body.Close()
		return nil, handlerErr
	})
	c, reports := newObservedClient(t, srv.URL, WithHTTPReqHandler(handler))
	_, err := c.SendMessage(context.Background(), protocol.SendMessageParams{})
	require.ErrorIs(t, err, handlerErr)
	got := takeCompletion(t, reports, "message/send")
	assert.ErrorIs(t, got.Err, handlerErr)
	assert.Equal(t, http.StatusForbidden, got.HTTPStatus,
		"an auxiliary RPC method on the same URL must not replace the Send status")
	requireNoCompletion(t, reports)
}

func TestCallObserverUsesTrackedSendStatusOverAuxiliaryResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Auxiliary") != "" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(srv.Close)
	handler := httpReqHandlerFunc(func(ctx context.Context, hc *http.Client, req *http.Request) (*http.Response, error) {
		resp, err := hc.Do(req)
		if err != nil {
			return nil, err
		}
		_ = resp.Body.Close()
		aux, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/aux", nil)
		if err != nil {
			return nil, err
		}
		aux.Header.Set("X-Auxiliary", "1")
		return hc.Do(aux)
	})
	c, reports := newObservedClient(t, srv.URL, WithHTTPReqHandler(handler))
	_, err := c.SendMessage(context.Background(), protocol.SendMessageParams{})
	require.Error(t, err)
	got := takeCompletion(t, reports, "message/send")
	assert.Equal(t, http.StatusForbidden, got.HTTPStatus,
		"an auxiliary POST response must not replace the tracked Send status")
	requireNoCompletion(t, reports)
}

func TestCallObserverTracksSendStatusThroughBodyRewritingMiddleware(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(srv.Close)
	requestErr := errors.New("non-2xx response")
	handler := httpReqHandlerFunc(func(ctx context.Context, hc *http.Client, req *http.Request) (*http.Response, error) {
		resp, err := hc.Do(req)
		if err != nil {
			return nil, err
		}
		_ = resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, fmt.Errorf("%w: %d", requestErr, resp.StatusCode)
		}
		return resp, nil
	})
	middleware := middlewareFunc(func(next HTTPReqHandler) HTTPReqHandler {
		return httpReqHandlerFunc(func(ctx context.Context, hc *http.Client, req *http.Request) (*http.Response, error) {
			if _, err := httputil.DumpRequestOut(req, true); err != nil {
				return nil, err
			}
			return next.Handle(ctx, hc, req)
		})
	})
	c, reports := newObservedClient(t, srv.URL, WithHTTPReqHandler(handler), WithMiddleware(middleware))
	_, err := c.SendMessage(context.Background(), protocol.SendMessageParams{})
	require.ErrorIs(t, err, requestErr)
	got := takeCompletion(t, reports, "message/send")
	assert.Equal(t, http.StatusForbidden, got.HTTPStatus,
		"replacing the request body in middleware must not lose the Send status")
	assert.ErrorIs(t, got.Err, requestErr)
	requireNoCompletion(t, reports)
}

func TestCallObserverSnapshotsJSONRPCError(t *testing.T) {
	c, reports := newObservedClient(t, "http://unused.test",
		observedReply(http.StatusOK, "application/json", io.NopCloser(strings.NewReader(rpcFailure))))
	_, err := c.SendMessage(context.Background(), protocol.SendMessageParams{})
	var callerErr *JSONRPCError
	require.ErrorAs(t, err, &callerErr)
	got := takeCompletion(t, reports, "message/send")
	var reportErr *JSONRPCError
	require.ErrorAs(t, got.Err, &reportErr)
	require.NotSame(t, callerErr, reportErr)
	reportErr.Code = 1234
	reportErr.Data = "redacted"
	var still *JSONRPCError
	require.ErrorAs(t, err, &still)
	assert.Equal(t, -32603, still.Code)
	assert.Nil(t, still.Data)
	requireNoCompletion(t, reports)
}

type sliceHandlerError []string

func (e sliceHandlerError) Error() string { return "slice handler error: " + strings.Join(e, ",") }

func TestCallObserverHandlesNonComparableHandlerError(t *testing.T) {
	for name, handlerErr := range map[string]error{
		"single": sliceHandlerError{"handler", "failed"},
		"joined": errors.Join(sliceHandlerError{"handler", "failed"}, errors.New("other")),
	} {
		t.Run(name, func(t *testing.T) {
			handler := httpReqHandlerFunc(func(context.Context, *http.Client, *http.Request) (*http.Response, error) {
				return nil, handlerErr
			})
			c, reports := newObservedClient(t, "http://unused.test", WithHTTPReqHandler(handler))
			_, err := c.SendMessage(context.Background(), protocol.SendMessageParams{})
			require.Error(t, err)
			var callerSlice sliceHandlerError
			require.ErrorAs(t, err, &callerSlice)
			got := takeCompletion(t, reports, "message/send")
			var reportSlice sliceHandlerError
			require.ErrorAs(t, got.Err, &reportSlice)
			assert.Equal(t, err.Error(), got.Err.Error())
			requireNoCompletion(t, reports)
		})
	}
}

type timeoutErrorWrapper struct {
	err error
}

func (w timeoutErrorWrapper) Error() string   { return w.err.Error() }
func (w timeoutErrorWrapper) Unwrap() error   { return w.err }
func (w timeoutErrorWrapper) Timeout() bool   { return true }
func (w timeoutErrorWrapper) Temporary() bool { return false }

func TestCallObserverPreservesWrapperClassification(t *testing.T) {
	rpcErr := &JSONRPCError{Code: -32603, Message: "remote failed", Data: map[string]interface{}{"trace": "abc"}}
	handler := httpReqHandlerFunc(func(context.Context, *http.Client, *http.Request) (*http.Response, error) {
		return nil, timeoutErrorWrapper{err: rpcErr}
	})
	c, reports := newObservedClient(t, "http://unused.test", WithHTTPReqHandler(handler))
	_, err := c.SendMessage(context.Background(), protocol.SendMessageParams{})
	require.Error(t, err)
	var callerTimeout net.Error
	require.ErrorAs(t, err, &callerTimeout)
	got := takeCompletion(t, reports, "message/send")
	var reportTimeout net.Error
	require.ErrorAs(t, got.Err, &reportTimeout, "wrapper classification must survive the snapshot")
	assert.True(t, reportTimeout.Timeout())
	var callerRPC, reportRPC *JSONRPCError
	require.ErrorAs(t, err, &callerRPC)
	require.ErrorAs(t, got.Err, &reportRPC)
	require.NotSame(t, callerRPC, reportRPC)
	reportRPC.Code = 1
	reportRPC.Data = "redacted"
	require.ErrorAs(t, err, &callerRPC)
	assert.Equal(t, -32603, callerRPC.Code)
	assert.Equal(t, map[string]interface{}{"trace": "abc"}, callerRPC.Data)
	requireNoCompletion(t, reports)
}

func TestCallObserverSnapshotsStreamSetupJSONRPCError(t *testing.T) {
	handler := httpReqHandlerFunc(func(context.Context, *http.Client, *http.Request) (*http.Response, error) {
		return nil, &JSONRPCError{Code: -32603, Message: "remote failed", Data: map[string]interface{}{"x": "y"}}
	})
	c, reports := newObservedClient(t, "http://unused.test", WithHTTPReqHandler(handler))
	_, err := c.StreamMessage(context.Background(), protocol.SendMessageParams{})
	var callerErr *JSONRPCError
	require.ErrorAs(t, err, &callerErr)
	got := takeCompletion(t, reports, "message/stream")
	var reportErr *JSONRPCError
	require.ErrorAs(t, got.Err, &reportErr)
	require.NotSame(t, callerErr, reportErr)
	reportErr.Code = 1
	reportErr.Data = "redacted"
	var still *JSONRPCError
	require.ErrorAs(t, err, &still)
	assert.Equal(t, -32603, still.Code)
	assert.Equal(t, map[string]interface{}{"x": "y"}, still.Data)
	requireNoCompletion(t, reports)
}

type errAfterReader struct {
	data []byte
	err  error
}

func (r *errAfterReader) Read(p []byte) (int, error) {
	if len(r.data) > 0 {
		n := copy(p, r.data)
		r.data = r.data[n:]
		return n, nil
	}
	return 0, r.err
}

func (r *errAfterReader) Close() error { return nil }

type bodyProbeTransport struct {
	gotErr chan error
}

func (t *bodyProbeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	_, err := io.ReadAll(req.Body)
	t.gotErr <- err
	return nil, err
}

func TestCallObserverPreservesRequestBodyReadErrors(t *testing.T) {
	bodyErr := errors.New("body read failed")
	transport := &bodyProbeTransport{gotErr: make(chan error, 1)}
	middleware := middlewareFunc(func(next HTTPReqHandler) HTTPReqHandler {
		return httpReqHandlerFunc(func(ctx context.Context, hc *http.Client, req *http.Request) (*http.Response, error) {
			req.Body = &errAfterReader{
				data: []byte(`{"jsonrpc":"2.0","id":"1","method":"message/send"}`),
				err:  bodyErr,
			}
			req.GetBody = nil
			return next.Handle(ctx, hc, req)
		})
	})
	c, reports := newObservedClient(t, "http://unused.test",
		WithHTTPClient(&http.Client{Transport: transport}), WithMiddleware(middleware))
	_, err := c.SendMessage(context.Background(), protocol.SendMessageParams{})
	require.ErrorIs(t, err, bodyErr)
	select {
	case got := <-transport.gotErr:
		require.ErrorIs(t, got, bodyErr, "the transport must still see the original body read error")
	case <-time.After(time.Second):
		t.Fatal("transport was not called")
	}
	got := takeCompletion(t, reports, "message/send")
	require.ErrorIs(t, got.Err, bodyErr)
	requireNoCompletion(t, reports)
}

type blockingReadCloser struct {
	release chan struct{}
	closed  chan struct{}
	once    sync.Once
}

func newBlockingReadCloser() *blockingReadCloser {
	return &blockingReadCloser{release: make(chan struct{}), closed: make(chan struct{})}
}

func (b *blockingReadCloser) Read([]byte) (int, error) {
	select {
	case <-b.release:
		return 0, io.EOF
	case <-b.closed:
		return 0, errors.New("closed")
	}
}

func (b *blockingReadCloser) Close() error {
	b.once.Do(func() { close(b.closed) })
	return nil
}

func (b *blockingReadCloser) unblock() {
	b.once.Do(func() { close(b.closed) })
	select {
	case <-b.release:
	default:
		close(b.release)
	}
}

func TestCallObserverBodyInspectionRespectsCancellation(t *testing.T) {
	live := newBlockingReadCloser()
	bodyCopy := newBlockingReadCloser()
	t.Cleanup(func() {
		live.unblock()
		bodyCopy.unblock()
	})
	middleware := middlewareFunc(func(next HTTPReqHandler) HTTPReqHandler {
		return httpReqHandlerFunc(func(ctx context.Context, hc *http.Client, req *http.Request) (*http.Response, error) {
			req.Body = live
			req.GetBody = func() (io.ReadCloser, error) { return bodyCopy, nil }
			return next.Handle(ctx, hc, req)
		})
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	c, reports := newObservedClient(t, srv.URL, WithMiddleware(middleware))
	start := time.Now()
	_, err := c.SendMessage(ctx, protocol.SendMessageParams{})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(start), 2*time.Second,
		"body inspection must respect cancellation instead of blocking")
	got := takeCompletion(t, reports, "message/send")
	require.ErrorIs(t, got.Err, context.DeadlineExceeded)
	requireNoCompletion(t, reports)
}

func TestCallObserverHandlerResponseStatusWithoutGetBody(t *testing.T) {
	for _, tc := range []struct {
		name      string
		stream    bool
		status    int
		operation string
	}{
		{name: "unary 403", stream: false, status: http.StatusForbidden, operation: "message/send"},
		{name: "stream 503", stream: true, status: http.StatusServiceUnavailable, operation: "message/stream"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
			}))
			t.Cleanup(srv.Close)
			handler := httpReqHandlerFunc(func(_ context.Context, hc *http.Client, req *http.Request) (*http.Response, error) {
				req.GetBody = nil
				resp, err := hc.Do(req)
				if err != nil {
					return nil, err
				}
				_ = resp.Body.Close()
				if resp.StatusCode < 200 || resp.StatusCode >= 300 {
					return resp, fmt.Errorf("A2A endpoint returned HTTP status %d", resp.StatusCode)
				}
				return resp, nil
			})
			c, reports := newObservedClient(t, srv.URL, WithHTTPReqHandler(handler))
			var err error
			if tc.stream {
				_, err = c.StreamMessage(context.Background(), protocol.SendMessageParams{})
			} else {
				_, err = c.SendMessage(context.Background(), protocol.SendMessageParams{})
			}
			require.Error(t, err)
			got := takeCompletion(t, reports, tc.operation)
			assert.Equal(t, tc.status, got.HTTPStatus)
			assert.ErrorContains(t, got.Err, fmt.Sprintf("HTTP status %d", tc.status))
			requireNoCompletion(t, reports)
		})
	}
}

func TestCallObserverHandlerResponseStatusAfterRedirectWithoutGetBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			http.Redirect(w, r, "/followed", http.StatusFound)
		case "/followed":
			w.WriteHeader(http.StatusForbidden)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	handler := httpReqHandlerFunc(func(_ context.Context, hc *http.Client, req *http.Request) (*http.Response, error) {
		req.GetBody = nil
		resp, err := hc.Do(req)
		if err != nil {
			return nil, err
		}
		_ = resp.Body.Close()
		return resp, fmt.Errorf("A2A endpoint returned HTTP status %d", resp.StatusCode)
	})
	c, reports := newObservedClient(t, srv.URL, WithHTTPReqHandler(handler))
	_, err := c.SendMessage(context.Background(), protocol.SendMessageParams{})
	require.Error(t, err)
	got := takeCompletion(t, reports, "message/send")
	assert.Equal(t, http.StatusForbidden, got.HTTPStatus,
		"handler-returned response after a redirect must still provide the status")
	requireNoCompletion(t, reports)
}

type countCloseBody struct {
	io.Reader
	closes atomic.Int32
}

func (b *countCloseBody) Close() error {
	b.closes.Add(1)
	return nil
}

func TestCallObserverClosesHandlerReturnedResponseBodyOnError(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			body := &countCloseBody{Reader: strings.NewReader("error body")}
			handlerErr := errors.New("status error")
			handler := httpReqHandlerFunc(func(context.Context, *http.Client, *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusBadGateway, Body: body}, handlerErr
			})
			c, reports := newObservedClient(t, "http://unused.test", WithHTTPReqHandler(handler))
			operation := "message/send"
			var err error
			if stream {
				operation = "message/stream"
				_, err = c.StreamMessage(context.Background(), protocol.SendMessageParams{})
			} else {
				_, err = c.SendMessage(context.Background(), protocol.SendMessageParams{})
			}
			require.ErrorIs(t, err, handlerErr)
			got := takeCompletion(t, reports, operation)
			assert.Equal(t, http.StatusBadGateway, got.HTTPStatus)
			assert.Equal(t, int32(1), body.closes.Load(), "client must close the response body returned with an error")
			requireNoCompletion(t, reports)
		})
	}
}
