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
	"net/http"
	"sync"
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
// Message fields.
var ErrInvalidDirectMessage = errors.New("A2A response is not a valid direct message")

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
	ctx            context.Context
	callback       func(context.Context, CallCompletion)
	started        time.Time
	result         CallCompletion
	sawTask        bool // A Task, status update, or artifact frame was decoded.
	messages       int  // Direct Message frames decoded.
	invalidMessage bool // At least one Message frame was missing required fields.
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
	if call == nil || c.httpClient == nil || req.Method != http.MethodPost {
		return c.httpReqHandler.Handle(ctx, c.httpClient, req)
	}
	transport := c.httpClient.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	observed := &sendPostTransport{next: transport, target: req.URL.String(), method: call.result.Operation}
	client := *c.httpClient
	client.Transport = observed
	resp, err := c.httpReqHandler.Handle(ctx, &client, req)
	// Prefer the Send status correlated by the transport whenever a Send POST
	// was attempted, so a handler's own auxiliary response cannot replace it.
	// Otherwise use the response the handler returned. Custom handlers should
	// return the Send response together with any status-derived error; this
	// fallback also covers redirects, where the returned response may be the
	// final GET hop rather than the original POST.
	if status, ok := observed.statusCode(); ok {
		call.result.HTTPStatus = status
	} else if resp != nil {
		call.result.HTTPStatus = resp.StatusCode
	}
	return resp, err
}

type sendPostTransport struct {
	next   http.RoundTripper
	target string
	method string
	status atomic.Value // int
	// verified records Send requests whose JSON-RPC method was checked from
	// a replayable body copy. Redirect hops use this to avoid reading their
	// live body, which may not retain GetBody on older Go versions.
	verified sync.Map // *http.Request -> struct{}
}

func (t *sendPostTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	send := t.belongsToSend(req)
	resp, err := t.next.RoundTrip(req)
	if resp != nil && resp.Request == nil {
		resp.Request = req
	}
	if send {
		var status int
		if resp != nil {
			status = resp.StatusCode
		}
		t.status.Store(status)
	}
	return resp, err
}

// belongsToSend reports whether req is the Send POST or a redirect hop the
// http.Client created for it. JSON-RPC methods share one endpoint URL, and a
// custom handler can issue auxiliary requests through the same client, so the
// request must carry the Send JSON-RPC method in its body as well as target
// the Send URL through its redirect chain.
func (t *sendPostTransport) belongsToSend(req *http.Request) bool {
	if req.Method != http.MethodPost || !t.chainTargetsSend(req) {
		return false
	}
	if req.Response != nil {
		return t.isVerifiedRedirect(req)
	}
	if !t.requestMethodMatches(req) {
		return false
	}
	t.verified.Store(req, struct{}{})
	return true
}

func (t *sendPostTransport) isVerifiedRedirect(req *http.Request) bool {
	for previous := req.Response.Request; previous != nil; {
		if _, ok := t.verified.Load(previous); ok {
			return true
		}
		if previous.Response == nil {
			return false
		}
		previous = previous.Response.Request
	}
	return false
}

func (t *sendPostTransport) chainTargetsSend(req *http.Request) bool {
	if req.Response == nil {
		return req.URL.String() == t.target
	}
	return req.Response.Request != nil && t.chainTargetsSend(req.Response.Request)
}

// requestMethodMatches inspects the JSON-RPC method from a replayable copy of
// the request body. It never consumes the live request body, so body read
// errors, cancellation, and the transport's own body handling are unaffected.
// Body-rewriting middleware keeps GetBody replayable with the JSON content, so
// the method still identifies the Send request.
func (t *sendPostTransport) requestMethodMatches(req *http.Request) bool {
	if req.GetBody == nil {
		return false
	}
	body, err := req.GetBody()
	if err != nil {
		return false
	}
	var closeOnce sync.Once
	closeBody := func() { closeOnce.Do(func() { _ = body.Close() }) }
	done := make(chan bool, 1)
	go func() {
		defer closeBody()
		method, ok := decodeJSONRPCMethod(body)
		done <- ok && method == t.method
	}()
	select {
	case match := <-done:
		return match
	case <-req.Context().Done():
		closeBody()
		return false
	}
}

func decodeJSONRPCMethod(body io.Reader) (string, bool) {
	decoder := json.NewDecoder(body)
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return "", false
	}
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return "", false
		}
		name, ok := key.(string)
		if !ok {
			return "", false
		}
		if name == "method" {
			var method string
			if err := decoder.Decode(&method); err != nil {
				return "", false
			}
			return method, true
		}
		var skipped json.RawMessage
		if err := decoder.Decode(&skipped); err != nil {
			return "", false
		}
	}
	return "", false
}

func (t *sendPostTransport) statusCode() (int, bool) {
	status, ok := t.status.Load().(int)
	return status, ok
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

// snapshotError returns an error for the completion report that does not share
// mutable JSON-RPC error values with the error returned to the caller. The
// error text and the rest of the chain stay reachable for errors.Is and
// errors.As, so wrapper classifications such as net.Error are preserved.
func snapshotError(err error) error {
	if err == nil {
		return nil
	}
	if rpc, ok := err.(*JSONRPCError); ok {
		return cloneJSONRPCError(rpc)
	}
	clone := findJSONRPCError(err)
	if clone == nil {
		return err
	}
	return detachedError{original: err, clone: clone}
}

// findJSONRPCError returns a detached copy of the first *JSONRPCError in err's
// chain, or nil when the chain has none.
func findJSONRPCError(err error) error {
	if err == nil {
		return nil
	}
	if rpc, ok := err.(*JSONRPCError); ok {
		return cloneJSONRPCError(rpc)
	}
	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		for _, child := range multi.Unwrap() {
			if clone := findJSONRPCError(child); clone != nil {
				return clone
			}
		}
		return nil
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return findJSONRPCError(wrapped.Unwrap())
	}
	return nil
}

// detachedError exposes a cloned JSON-RPC error before the original chain so
// errors.As selects the detached value, while the original chain stays
// reachable for other classifications and errors.Is.
type detachedError struct {
	original error
	clone    error
}

func (e detachedError) Error() string   { return e.original.Error() }
func (e detachedError) Unwrap() []error { return []error{e.clone, e.original} }

func cloneJSONRPCError(err *JSONRPCError) *JSONRPCError {
	clone := *err
	if err.Data != nil {
		if data, marshalErr := json.Marshal(err.Data); marshalErr == nil {
			var copied interface{}
			if json.Unmarshal(data, &copied) == nil {
				clone.Data = copied
			}
		}
	}
	if inner := err.Unwrap(); inner != nil {
		clone.WithWrappedError(snapshotError(inner))
	}
	return &clone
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

func (o *callObservation) finishUnary(response *protocol.MessageResult, err error) {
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
			if err == nil {
				err = errors.New("A2A SendMessage response is missing a message or task")
			}
		}
	}
	// Detach JSON-RPC error values from the error chain returned to the caller
	// so a callback that redacts the report cannot alter SendMessage's result.
	o.finish(snapshotError(err))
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
		o.messages++
		if !validDirectMessage(result) {
			o.invalidMessage = true
		}
		if !o.sawTask && o.result.ResultKind == CallResultNone {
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
	o.sawTask = true
	o.result.ResultKind = CallResultTask
	if final || taskRoundEnded(o.result.TaskState) {
		o.finishStream(nil, true)
	}
}

func taskRoundEnded(state protocol.TaskState) bool {
	switch state {
	case protocol.TaskStateCompleted, protocol.TaskStateFailed, protocol.TaskStateRejected,
		protocol.TaskStateCanceled, protocol.TaskStateInputRequired, protocol.TaskStateAuthRequired,
		protocol.TaskStateUnknown:
		return true
	default:
		return false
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

func (o *callObservation) finishStream(err error, roundEnded bool) {
	if !o.pending() {
		return
	}
	if err == nil && !roundEnded {
		switch {
		case o.result.StreamEventError != nil:
			err = o.result.StreamEventError
		case o.sawTask:
			err = ErrIncompleteStream
		case o.messages == 0:
			err = ErrIncompleteStream
		case o.invalidMessage || o.messages > 1:
			err = ErrInvalidDirectMessage
		}
	}
	o.finish(err)
}

// validDirectMessage reports whether a direct reply carries the required A2A
// Message fields: a non-empty messageId and the agent role. Parts may be
// empty for metadata-only messages.
func validDirectMessage(message *protocol.Message) bool {
	if message == nil || message.MessageID == "" || message.Role != protocol.MessageRoleAgent {
		return false
	}
	for _, part := range message.Parts {
		if part == nil {
			return false
		}
	}
	return true
}

func (o *callObservation) finish(err error) {
	o.addError(err)
	o.result.CompletedAt = time.Now()
	o.result.Duration = o.result.CompletedAt.Sub(o.started)
	o.callback(o.ctx, o.result)
}
