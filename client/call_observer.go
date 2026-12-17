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
	"io"
	"mime"
	"net/http"
	"sync/atomic"
	"time"

	"trpc.group/trpc-go/trpc-a2a-go/internal/jsonrpc"
	"trpc.group/trpc-go/trpc-a2a-go/protocol"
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

// ErrInvalidDirectMessage indicates that a direct reply was missing required
// Message fields or shared its stream with another result.
var ErrInvalidDirectMessage = errors.New("A2A response is not one valid direct message")

// JSONRPCError is an error response from the JSON-RPC binding. Use errors.As
// to inspect its Code, Message, or Data.
type JSONRPCError = jsonrpc.Error

// CallCompletion describes one SendMessage or StreamMessage call. A failed,
// rejected, or canceled Task is a valid protocol response and can have a nil Err.
type CallCompletion struct {
	Operation  string // The v0.2.x JSON-RPC method, message/send or message/stream.
	HTTPStatus int    // Status of the last Send POST, or zero if it received no response.
	ResultKind CallResultKind
	TaskState  protocol.TaskState // Last observed Task state, if any.
	Err        error              // Final request, response, or stream error, if any.
	// StreamEventError is the last skipped frame decoding error, if any.
	// A later Task frame can end the round with Err still nil.
	StreamEventError error
	CompletedAt      time.Time     // Local time at which the client observed the outcome.
	Duration         time.Duration // Elapsed time since entering the send method.
}

type callObservation struct {
	ctx           context.Context
	callback      func(context.Context, CallCompletion)
	started       time.Time
	result        CallCompletion
	invalidDirect bool
}

func (c *A2AClient) startCall(ctx context.Context, operation string) *callObservation {
	if c.callCompletionCallback == nil {
		return nil
	}
	return &callObservation{
		ctx:      ctx,
		callback: c.callCompletionCallback,
		started:  time.Now(),
		result:   CallCompletion{Operation: operation},
	}
}

func (c *A2AClient) handleRequest(ctx context.Context, req *http.Request, call *callObservation) (*http.Response, error) {
	if call == nil || c.httpClient == nil {
		return c.httpReqHandler.Handle(ctx, c.httpClient, req)
	}
	transport := c.httpClient.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	observed := &sendPostTransport{next: transport}
	if req.GetBody != nil {
		req = req.WithContext(req.Context())
		getBody := req.GetBody
		req.Body = observed.wrapBody(req.Body)
		req.GetBody = func() (io.ReadCloser, error) {
			body, err := getBody()
			if err != nil {
				return nil, err
			}
			return observed.wrapBody(body), nil
		}
	}
	client := *c.httpClient
	client.Transport = observed
	resp, err := c.httpReqHandler.Handle(ctx, &client, req)
	if resp != nil && (resp.Request == nil || resp.Request.Method == http.MethodPost) {
		call.result.HTTPStatus = resp.StatusCode
	} else {
		call.result.HTTPStatus = int(observed.status.Load())
	}
	return resp, err
}

// The request body survives req.Clone, even with a replacement context.
// GetBody marks replayed POSTs as well, including a 307 or 308 redirect.
type sendPostBody struct {
	io.ReadCloser
	owner *sendPostTransport
}

type sendPostTransport struct {
	next   http.RoundTripper
	status atomic.Int32
}

func (t *sendPostTransport) wrapBody(body io.ReadCloser) io.ReadCloser {
	return &sendPostBody{ReadCloser: body, owner: t}
}

func (t *sendPostTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	body, _ := req.Body.(*sendPostBody)
	resp, err := t.next.RoundTrip(req)
	if resp != nil && resp.Request == nil {
		resp.Request = req
	}
	if req.Method == http.MethodPost && body != nil && body.owner == t {
		var status int
		if resp != nil {
			status = resp.StatusCode
		}
		t.status.Store(int32(status))
	}
	return resp, err
}

// CancelRequest preserves http.Client.Timeout for legacy custom transports.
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

// observeStreamSetupError records JSON-RPC errors sent with HTTP 200 in place
// of SSE. Canceling the request also interrupts HTTP bodies whose Close waits
// for an in-flight read.
func (o *callObservation) observeStreamSetupError(resp *http.Response, cancel context.CancelFunc) {
	if o == nil {
		return
	}
	const maxBody = 64 * 1024
	mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" || resp.ContentLength > maxBody {
		return
	}
	body := resp.Body
	timer := time.AfterFunc(100*time.Millisecond, func() {
		cancel()
		_ = body.Close()
	})
	var response jsonrpc.RawResponse
	decoder := json.NewDecoder(io.LimitReader(body, maxBody))
	readErr := decoder.Decode(&response)
	if timer.Stop() {
		o.addError(streamContextError(o.ctx, responseRequestContext(resp)))
		o.addError(readErr)
	} else {
		o.addError(o.ctx.Err())
	}
	if readErr == nil && response.JSONRPC == jsonrpc.Version && response.Error != nil {
		o.addError(response.Error)
	}
}

func (o *callObservation) finishUnary(response *protocol.MessageResult, err error) {
	if response != nil {
		switch result := response.Result.(type) {
		case *protocol.Task:
			o.result.ResultKind = CallResultTask
			o.result.TaskState = result.Status.State
		case *protocol.Message:
			o.result.ResultKind = CallResultMessage
			if !validDirectMessage(result) {
				o.addError(ErrInvalidDirectMessage)
			}
		}
	}
	o.finish(err)
}

func (o *callObservation) pending() bool {
	return o != nil && o.result.CompletedAt.IsZero()
}

func (o *callObservation) skipStreamEvent(err error) {
	if o.pending() {
		o.result.StreamEventError = err
	}
}

func (o *callObservation) observeStreamEvent(event protocol.StreamingMessageEvent) {
	if !o.pending() {
		return
	}
	var final bool
	switch result := event.Result.(type) {
	case *protocol.Message:
		o.invalidDirect = o.invalidDirect || o.result.ResultKind != CallResultNone || !validDirectMessage(result)
		if o.result.ResultKind == CallResultNone {
			o.result.ResultKind = CallResultMessage
		}
		return // A direct Message stream must also end cleanly.
	case *protocol.Task:
		o.result.TaskState = result.Status.State
	case *protocol.TaskStatusUpdateEvent:
		o.result.TaskState = result.Status.State
		final = result.Final
	case *protocol.TaskArtifactUpdateEvent:
		// Artifact chunks carry no state. LastChunk ends only the artifact.
	}
	o.invalidDirect = o.invalidDirect || o.result.ResultKind == CallResultMessage
	o.result.ResultKind = CallResultTask
	if final || taskRoundEnded(o.result.TaskState) {
		o.finishStream(nil, true)
	}
}

func taskRoundEnded(state protocol.TaskState) bool {
	switch state {
	case protocol.TaskStateCompleted, protocol.TaskStateFailed, protocol.TaskStateRejected,
		protocol.TaskStateCanceled, protocol.TaskStateInputRequired, protocol.TaskStateAuthRequired:
		return true
	default:
		return false
	}
}

func (o *callObservation) finishStream(err error, roundEnded bool) {
	if !o.pending() {
		return
	}
	if err == nil && o.invalidDirect {
		err = ErrInvalidDirectMessage
	}
	if err == nil && !roundEnded {
		switch {
		case o.result.StreamEventError != nil:
			err = o.result.StreamEventError
		case o.result.ResultKind != CallResultMessage:
			err = ErrIncompleteStream
		}
	}
	o.finish(err)
}

func validDirectMessage(message *protocol.Message) bool {
	// The legacy decoder already rejects null and unrecognized parts.
	return message.MessageID != "" && message.Role == protocol.MessageRoleAgent && len(message.Parts) != 0
}

func (o *callObservation) finish(err error) {
	o.addError(err)
	o.result.CompletedAt = time.Now()
	o.result.Duration = o.result.CompletedAt.Sub(o.started)
	o.callback(o.ctx, o.result)
}
