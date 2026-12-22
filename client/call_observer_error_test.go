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
	"net"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-a2a-go/protocol"
)

type timeoutErrorWrapper struct {
	err error
}

func (w timeoutErrorWrapper) Error() string { return w.err.Error() }
func (w timeoutErrorWrapper) Unwrap() error { return w.err }
func (timeoutErrorWrapper) Timeout() bool   { return true }
func (timeoutErrorWrapper) Temporary() bool { return false }

func TestCallObserverSnapshotsWrappedJSONRPCError(t *testing.T) {
	for _, operation := range []string{protocol.MethodMessageSend, protocol.MethodMessageStream} {
		t.Run(operation, func(t *testing.T) {
			const largeNumber = json.Number("1e1000")
			const originalCode = -32603
			originalData := map[string]any{"large": largeNumber, "nested": map[string]any{"detail": "remote"}}
			const preciseInteger = json.Number("9007199254740993")
			cause := &JSONRPCError{Code: -32602, Message: "cause", Data: preciseInteger}
			cause.WithWrappedError(context.DeadlineExceeded)
			rpcErr := (&JSONRPCError{Code: originalCode, Message: "remote failed", Data: originalData}).WithWrappedError(cause)
			var typedNil *JSONRPCError
			handlerErr := timeoutErrorWrapper{err: errors.Join(sliceHandlerError{"handler"}, typedNil, rpcErr)}
			err, got := observeHandlerError(t, operation, handlerErr)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			assert.Equal(t, err.Error(), got.Err.Error())
			assert.ErrorIs(t, got.Err, context.DeadlineExceeded)

			var classified net.Error
			require.ErrorAs(t, got.Err, &classified)
			assert.True(t, classified.Timeout())
			assert.False(t, classified.Temporary())
			var sliceError sliceHandlerError
			assert.ErrorAs(t, got.Err, &sliceError)
			var reportedRPC, classifiedRPC, reportedCause *JSONRPCError
			require.ErrorAs(t, got.Err, &reportedRPC)
			require.NotNil(t, reportedRPC)
			require.ErrorAs(t, classified, &classifiedRPC)
			require.Same(t, reportedRPC, classifiedRPC)
			require.ErrorAs(t, classifiedRPC.Unwrap(), &reportedCause)
			assert.NotSame(t, cause, reportedCause)
			assert.Equal(t, preciseInteger, reportedCause.Data)
			assert.NotSame(t, rpcErr, classifiedRPC)

			reportData, ok := classifiedRPC.Data.(map[string]any)
			require.True(t, ok)
			assert.Equal(t, largeNumber, reportData["large"])
			reportData["nested"].(map[string]any)["detail"] = "redacted"
			classifiedRPC.Code = 1
			reportedCause.Code = 2
			assert.Equal(t, "remote", originalData["nested"].(map[string]any)["detail"])
			assert.Equal(t, originalCode, rpcErr.Code)
			assert.Equal(t, -32602, cause.Code)
		})
	}
}

func TestCallObserverHandlesTypedNilJSONRPCError(t *testing.T) {
	for _, operation := range []string{protocol.MethodMessageSend, protocol.MethodMessageStream} {
		t.Run(operation, func(t *testing.T) {
			var typedNil *JSONRPCError
			err, got := observeHandlerError(t, operation, typedNil)
			require.ErrorIs(t, err, typedNil)
			assert.ErrorIs(t, got.Err, typedNil)
			var reported *JSONRPCError
			assert.False(t, errors.As(got.Err, &reported))
		})
	}
}

func TestCallObserverDropsUncopyableErrorData(t *testing.T) {
	originalData := map[string]any{"uncopyable": make(chan int)}
	rpcErr := &JSONRPCError{Code: -32603, Message: "remote failed", Data: originalData}
	err, got := observeHandlerError(t, protocol.MethodMessageSend, rpcErr)
	require.ErrorIs(t, err, rpcErr)
	var reported *JSONRPCError
	require.ErrorAs(t, got.Err, &reported)
	assert.Nil(t, reported.Data)
	assert.Equal(t, originalData, rpcErr.Data)
}

func observeHandlerError(t *testing.T, operation string, handlerErr error) (error, completionReport) {
	t.Helper()
	handler := httpReqHandlerFunc(func(context.Context, *http.Client, *http.Request) (*http.Response, error) {
		return nil, handlerErr
	})
	c, reports := newObservedClient(t, "http://unused.test", WithHTTPReqHandler(handler))
	var err error
	if operation == protocol.MethodMessageStream {
		_, err = c.StreamMessage(context.Background(), protocol.SendMessageParams{})
	} else {
		_, err = c.SendMessage(context.Background(), protocol.SendMessageParams{})
	}
	require.Error(t, err)
	got := takeCompletion(t, reports, operation)
	requireNoCompletion(t, reports)
	return err, got
}
