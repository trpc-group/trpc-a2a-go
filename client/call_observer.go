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
	HTTPStatus int    // Status of the response the request handler returned for the Send, or zero if it returned none.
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

// handleRequest sends req through the configured request handler and records
// the status of the response the handler returned for the Send. The handler is
// the authority on which response answers the Send, including retries and
// redirects. A handler that returns no response leaves HTTPStatus zero.
func (c *A2AClient) handleRequest(ctx context.Context, req *http.Request, call *callObservation) (*http.Response, error) {
	resp, err := c.httpReqHandler.Handle(ctx, c.httpClient, req)
	if call != nil && resp != nil {
		call.result.HTTPStatus = resp.StatusCode
	}
	return resp, err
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
