// Tencent is pleased to support the open source community by making trpc-a2a-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-a2a-go is licensed under the Apache License Version 2.0.

package client_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-a2a-go/v2/client"
	"trpc.group/trpc-go/trpc-a2a-go/v2/protocol"
	"trpc.group/trpc-go/trpc-a2a-go/v2/taskmanager"
)

type sliceHandlerError []string

func (sliceHandlerError) Error() string { return "handler error with a non-comparable type" }

type timeoutErrorWrapper struct {
	err error
}

func (w timeoutErrorWrapper) Error() string { return w.err.Error() }
func (w timeoutErrorWrapper) Unwrap() error { return w.err }
func (timeoutErrorWrapper) Timeout() bool   { return true }
func (timeoutErrorWrapper) Temporary() bool { return false }

func TestCallObserverSnapshotsWrappedJSONRPCError(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", streaming), func(t *testing.T) {
			const largeNumber = json.Number("1e1000")
			const originalCode = -32603
			originalData := map[string]any{"large": largeNumber, "nested": map[string]any{"detail": "remote"}}
			const preciseInteger = json.Number("9007199254740993")
			cause := &client.JSONRPCError{Code: -32602, Message: "cause", Data: preciseInteger}
			cause.WithWrappedError(context.DeadlineExceeded)
			rpcErr := (&client.JSONRPCError{Code: originalCode, Message: "remote failed", Data: originalData}).WithWrappedError(cause)
			var typedNil *client.JSONRPCError
			handlerErr := timeoutErrorWrapper{err: errors.Join(sliceHandlerError{"handler"}, typedNil, rpcErr)}
			handler := requestHandlerFunc(func(context.Context, *http.Client, *http.Request) (*http.Response, error) {
				return nil, handlerErr
			})

			c, reports := observedClient(t, protocol.ProtocolBindingJSONRPC, client.WithHTTPReqHandler(handler))
			operation := protocol.MethodMessageSend
			var err error
			if streaming {
				operation = protocol.MethodMessageStream
				_, err = c.StreamMessage(context.Background(), protocol.SendMessageParams{})
			} else {
				_, err = c.SendMessage(context.Background(), protocol.SendMessageParams{})
			}
			require.ErrorIs(t, err, context.DeadlineExceeded)

			got := takeCompletion(t, reports, operation)
			assert.Equal(t, err.Error(), got.Err.Error())
			assert.ErrorIs(t, got.Err, context.DeadlineExceeded)
			var classified net.Error
			require.ErrorAs(t, got.Err, &classified)
			assert.True(t, classified.Timeout())
			assert.False(t, classified.Temporary())
			var sliceError sliceHandlerError
			assert.ErrorAs(t, got.Err, &sliceError)
			var reportedRPC, classifiedRPC, reportedCause *client.JSONRPCError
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
			assertNoCompletion(t, reports)
		})
	}
}

func TestCallObserverHandlesTypedNilJSONRPCError(t *testing.T) {
	var nilRPC *client.JSONRPCError
	handler := requestHandlerFunc(func(context.Context, *http.Client, *http.Request) (*http.Response, error) {
		return nil, nilRPC
	})
	c, reports := observedClient(t, protocol.ProtocolBindingJSONRPC, client.WithHTTPReqHandler(handler))
	_, err := c.SendMessage(context.Background(), protocol.SendMessageParams{})
	require.ErrorIs(t, err, nilRPC)
	got := takeCompletion(t, reports, protocol.MethodMessageSend)
	assert.ErrorIs(t, got.Err, nilRPC)
	assertNoCompletion(t, reports)
}

func TestCallObserverDropsUncopyableErrorData(t *testing.T) {
	originalData := map[string]any{"uncopyable": make(chan int)}
	rpcErr := &client.JSONRPCError{Code: -32603, Message: "remote failed", Data: originalData}
	handler := requestHandlerFunc(func(context.Context, *http.Client, *http.Request) (*http.Response, error) {
		return nil, rpcErr
	})
	c, reports := observedClient(t, protocol.ProtocolBindingHTTPJSON, client.WithHTTPReqHandler(handler))
	_, err := c.SendMessage(context.Background(), protocol.SendMessageParams{})
	require.ErrorIs(t, err, rpcErr)
	got := takeCompletion(t, reports, protocol.MethodMessageSend)
	var reported *client.JSONRPCError
	require.ErrorAs(t, got.Err, &reported)
	assert.Nil(t, reported.Data)
	assert.Equal(t, originalData, rpcErr.Data)
	assertNoCompletion(t, reports)
}

func TestCallObserverSnapshotsHTTPJSONError(t *testing.T) {
	originalData := map[string]any{"detail": "remote"}
	original := taskmanager.NewError(taskmanager.ErrCodeInternalError, "remote failed", originalData)
	handler := requestHandlerFunc(func(context.Context, *http.Client, *http.Request) (*http.Response, error) {
		return nil, original
	})
	c, reports := observedClient(t, protocol.ProtocolBindingHTTPJSON, client.WithHTTPReqHandler(handler))
	_, err := c.SendMessage(context.Background(), protocol.SendMessageParams{})
	require.ErrorIs(t, err, taskmanager.ErrInternalErrorSentinel)
	got := takeCompletion(t, reports, protocol.MethodMessageSend)
	assert.ErrorIs(t, got.Err, taskmanager.ErrInternalErrorSentinel)
	var reported *taskmanager.Error
	require.ErrorAs(t, got.Err, &reported)
	assert.NotSame(t, original, reported)
	reported.Data.(map[string]any)["detail"] = "redacted"
	reported.Message = "redacted"
	assert.Equal(t, "remote failed", original.Message)
	assert.Equal(t, "remote", originalData["detail"])
	assertNoCompletion(t, reports)
}
