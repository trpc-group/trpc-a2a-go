// Tencent is pleased to support the open source community by making trpc-a2a-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-a2a-go is licensed under the Apache License Version 2.0.

package client

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"sync/atomic"
	"time"

	"trpc.group/trpc-go/trpc-a2a-go/v2/internal/jsonrpc"
	"trpc.group/trpc-go/trpc-a2a-go/v2/protocol"
)

const (
	// streamSetupReadTimeout bounds how long an observation waits for the JSON
	// body of a response that already failed stream setup.
	streamSetupReadTimeout = 100 * time.Millisecond
	// maxStreamSetupErrorBody bounds how much of that body is read.
	maxStreamSetupErrorBody = 64 * 1024
)

// CallResultKind identifies the result observed by the protocol client.
type CallResultKind string

const (
	// CallResultNone indicates that no Message or Task was decoded.
	CallResultNone CallResultKind = ""
	// CallResultMessage indicates a direct Message response.
	CallResultMessage CallResultKind = "message"
	// CallResultTask indicates a Task response or a stream of Task events.
	CallResultTask CallResultKind = "task"
)

// ErrIncompleteStream indicates that the stream closed without a direct
// Message or a Task round end.
var ErrIncompleteStream = errors.New("A2A stream ended before a message or task round end")

// ErrInvalidDirectMessage indicates that a direct Message response did not
// carry exactly one valid Message. A2A answers a call with a single Message,
// after which the response ends.
var ErrInvalidDirectMessage = errors.New("A2A response is not one valid direct message")

// JSONRPCError is an error response from the JSON-RPC binding. Use errors.As
// to inspect its Code, Message, or Data.
type JSONRPCError = jsonrpc.Error

// CallCompletion describes one SendMessage or SendStreamingMessage call from
// the client's perspective. TaskState and Err are independent: a remote Task
// in a failed, rejected, or canceled state is a valid protocol result.
type CallCompletion struct {
	Operation  string // The A2A operation name, independent of the binding.
	HTTPStatus int    // Status of the last Send POST, or zero if it received no response.
	ResultKind CallResultKind
	TaskState  protocol.TaskState // Last observed Task state, if any.
	Err        error              // Final request, response, or stream error, if any.
	// StreamEventError is the last skipped frame decoding error, if any. It can
	// be non-nil even when a later Task event ends the round without an error.
	StreamEventError error
	CompletedAt      time.Time     // Local time at which the client observed the outcome.
	Duration         time.Duration // Elapsed time since entering the send method.
}

type callObservation struct {
	callback      func(context.Context, CallCompletion)
	started       time.Time
	result        CallCompletion
	frames        int  // Result frames decoded while the call was pending.
	direct        int  // Direct Message frames among them.
	invalidDirect bool // A direct Message frame was missing its required fields.
}

func (c *A2AClient) startCall(operation string) *callObservation {
	if c.callCompletionCallback == nil {
		return nil
	}
	return &callObservation{
		callback: c.callCompletionCallback,
		started:  time.Now(),
		result:   CallCompletion{Operation: operation},
	}
}

func (c *A2AClient) handleRequest(ctx context.Context, req *http.Request, call *callObservation) (*http.Response, error) {
	if call == nil || c.httpClient == nil || req.Method != http.MethodPost {
		return c.httpReqHandler.Handle(ctx, c.httpClient, req)
	}
	transport := c.httpClient.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	observed := &sendPostTransport{next: transport, target: req.URL.String()}
	observed.status.Store(-1)
	client := *c.httpClient
	client.Transport = observed
	resp, err := c.httpReqHandler.Handle(ctx, &client, req)
	// The response the handler returns is the final answer to the Send POST,
	// including after redirects and handler retries. The transport answers for
	// handlers that report no POST response, such as one that closes a non-2xx
	// body and returns only an error.
	if resp != nil && (resp.Request == nil || resp.Request.Method == http.MethodPost) {
		call.result.HTTPStatus = resp.StatusCode
	} else if status := observed.status.Load(); status >= 0 {
		call.result.HTTPStatus = int(status)
	}
	return resp, err
}

type sendPostTransport struct {
	next   http.RoundTripper
	target string
	status atomic.Int32
}

func (t *sendPostTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(req)
	if t.belongsToSend(req) {
		var status int
		if resp != nil {
			status = resp.StatusCode
		}
		t.status.Store(int32(status))
	}
	return resp, err
}

// belongsToSend reports whether req is the Send POST or a redirect hop the
// http.Client created for it. Other requests a custom handler issues through
// the same client, such as an auxiliary POST, are neither.
func (t *sendPostTransport) belongsToSend(req *http.Request) bool {
	if req.Method != http.MethodPost {
		return false
	}
	return req.Response != nil || req.URL.String() == t.target
}

// CancelRequest keeps the pre-Go 1.7 cancellation path working. http.Client
// calls it on the RoundTripper it was given, which is this wrapper, when the
// client Timeout expires.
func (t *sendPostTransport) CancelRequest(req *http.Request) {
	if canceler, ok := t.next.(interface{ CancelRequest(*http.Request) }); ok {
		canceler.CancelRequest(req)
	}
}

func (t *sendPostTransport) CloseIdleConnections() {
	if transport, ok := t.next.(interface{ CloseIdleConnections() }); ok {
		transport.CloseIdleConnections()
	}
}

// addError retains an error that the existing request path does not return.
func (o *callObservation) addError(err error) {
	if o == nil || err == nil {
		return
	}
	if o.result.Err == nil {
		o.result.Err = err
	} else {
		o.result.Err = errors.Join(o.result.Err, err)
	}
}

func (o *callObservation) observeJSONRPCError(body []byte) {
	if o == nil {
		return
	}
	var response jsonrpc.RawResponse
	if json.Unmarshal(body, &response) == nil && response.JSONRPC == jsonrpc.Version && response.Error != nil {
		o.addError(response.Error)
	}
}

// observeStreamSetupError inspects JSON responses to an SSE request within a
// bounded size and wait. The caller still returns its Content-Type error.
//
// The read runs in its own goroutine because setup has already failed and
// waiting on a stalled body would delay that error. The caller closes the body
// right after, which ends the read for every transport body. A custom body
// whose Close does not unblock Read keeps that goroutine until its Read
// returns; an arbitrary io.Reader cannot be interrupted otherwise.
func (o *callObservation) observeStreamSetupError(ctx context.Context, resp *http.Response) {
	if o == nil {
		return
	}
	mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	const maxBody = maxStreamSetupErrorBody
	if err != nil || mediaType != protocol.MediaTypeJSON || resp.ContentLength > maxBody {
		return
	}
	type readResult struct {
		body []byte
		err  error
	}
	result := make(chan readResult, 1)
	go func() {
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
		result <- readResult{body: body, err: err}
	}()
	timer := time.NewTimer(streamSetupReadTimeout)
	defer timer.Stop()
	select {
	case read := <-result:
		o.addError(read.err)
		if len(read.body) <= maxBody {
			o.observeJSONRPCError(read.body)
		}
	case <-ctx.Done():
		o.addError(ctx.Err())
	case <-timer.C:
		o.addError(errors.New("timed out reading A2A stream setup error"))
	}
}

func (o *callObservation) finishUnary(ctx context.Context, response *protocol.SendMessageResponse, err error) {
	if response != nil {
		switch result := response.Result.(type) {
		case *protocol.Task:
			o.result.ResultKind = CallResultTask
			o.result.TaskState = result.Status.State
		case *protocol.Message:
			o.result.ResultKind = CallResultMessage
			if err == nil && !validDirectMessage(result) {
				err = ErrInvalidDirectMessage
			}
		default:
			err = errors.New("A2A SendMessage response is missing a message or task")
		}
	}
	o.finish(ctx, err)
}

func (o *callObservation) pending() bool {
	return o != nil && o.result.CompletedAt.IsZero()
}

func (o *callObservation) skipStreamEvent(err error) {
	if o.pending() {
		o.result.StreamEventError = err
	}
}

func (o *callObservation) observeStreamEvent(ctx context.Context, event protocol.StreamResponse) {
	if !o.pending() {
		return
	}
	o.frames++
	var state protocol.TaskState
	switch result := event.Result.(type) {
	case *protocol.Message:
		o.direct++
		o.invalidDirect = o.invalidDirect || !validDirectMessage(result)
		if o.result.ResultKind == CallResultNone {
			o.result.ResultKind = CallResultMessage
		}
		return // A direct Message stream must also end cleanly.
	case *protocol.Task:
		state = result.Status.State
	case *protocol.TaskStatusUpdateEvent:
		state = result.Status.State
	case *protocol.TaskArtifactUpdateEvent:
		o.result.ResultKind = CallResultTask
		return // The last artifact chunk does not end a Task round.
	}
	o.result.ResultKind = CallResultTask
	o.result.TaskState = state
	if state.Terminal() || state == protocol.TaskStateInputRequired || state == protocol.TaskStateAuthRequired {
		o.finish(ctx, o.directReplyError())
	}
}

func (o *callObservation) streamReadError(ctx context.Context, err error, partialEvent bool) error {
	if !o.pending() {
		return nil
	}
	if err == io.EOF {
		if partialEvent {
			err = io.ErrUnexpectedEOF
		} else {
			err = nil
		}
	}
	if ctxErr := ctx.Err(); ctxErr != nil && !errors.Is(err, ctxErr) {
		o.addError(err)
		return ctxErr
	}
	return err
}

func (o *callObservation) finishStream(ctx context.Context, err error) {
	if !o.pending() {
		return
	}
	if err == nil {
		err = o.result.StreamEventError
	}
	if err == nil {
		err = o.directReplyError()
	}
	if err == nil && o.result.ResultKind != CallResultMessage {
		err = ErrIncompleteStream
	}
	o.finish(ctx, err)
}

// directReplyError reports why a stream that carried a direct Message is not
// a valid direct reply, or nil when it is one or carried no Message at all.
func (o *callObservation) directReplyError() error {
	if o.direct > 0 && !o.validDirectReply() {
		return ErrInvalidDirectMessage
	}
	return nil
}

// validDirectReply reports whether the stream carried exactly one valid
// direct Message and no other result frame.
func (o *callObservation) validDirectReply() bool {
	return o.frames == 1 && o.direct == 1 && !o.invalidDirect
}

// validDirectMessage reports whether a direct Message carries the fields the
// A2A schema requires. The client still hands the decoded response to the
// caller; this only keeps an empty reply from counting as a successful call.
func validDirectMessage(message *protocol.Message) bool {
	return message != nil && message.MessageID != "" && message.Role != ""
}

func (o *callObservation) finish(ctx context.Context, err error) {
	o.result.CompletedAt = time.Now()
	o.result.Duration = o.result.CompletedAt.Sub(o.started)
	o.addError(err)
	o.callback(ctx, o.result)
}
