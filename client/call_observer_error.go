// Tencent is pleased to support the open source community by making trpc-a2a-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-a2a-go is licensed under the Apache License Version 2.0.

package client

import (
	"bytes"
	"encoding/json"
	"errors"
	"net"

	"trpc.group/trpc-go/trpc-a2a-go/v2/taskmanager"
)

// snapshotProtocolError isolates protocol errors shared with the caller.
// Wrappers around them remain inspectable without exposing the original
// protocol error through the report's unwrap chain.
func snapshotProtocolError(err error) error {
	_, snapshot := detachProtocolError(err)
	return snapshot
}

func detachProtocolError(err error) (bool, error) {
	switch typed := err.(type) {
	case *JSONRPCError:
		if typed == nil {
			return true, newObservedError(err, nil)
		}
		clone := *typed
		clone.Data = copyErrorData(typed.Data)
		_, cause := detachProtocolError(typed.Unwrap())
		return true, clone.WithWrappedError(cause)
	case *taskmanager.Error:
		if typed == nil {
			return true, newObservedError(err, nil)
		}
		// The cause of a taskmanager.Error is a stable sentinel.
		clone := *typed
		clone.Data = copyErrorData(typed.Data)
		return true, &clone
	case interface{ Unwrap() error }:
		if detached, cause := detachProtocolError(typed.Unwrap()); detached {
			return true, newObservedError(err, []error{cause})
		}
	case interface{ Unwrap() []error }:
		children := typed.Unwrap()
		var causes []error
		for i, child := range children {
			if detached, cause := detachProtocolError(child); detached {
				if causes == nil {
					causes = append([]error(nil), children...)
				}
				causes[i] = cause
			}
		}
		if causes != nil {
			return true, newObservedError(err, causes)
		}
	}
	return false, err
}

func copyErrorData(data any) any {
	if data == nil {
		return nil
	}
	encoded, err := json.Marshal(data)
	if err != nil {
		return nil
	}
	var snapshot any
	if json.Unmarshal(encoded, &snapshot) == nil {
		return snapshot
	}
	// A custom handler can supply JSON numbers outside the float64 range.
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.UseNumber()
	if decoder.Decode(&snapshot) != nil {
		return nil
	}
	return snapshot
}

type observedError struct {
	original error
	message  string
	causes   []error
}

func (e *observedError) Error() string        { return e.message }
func (e *observedError) Is(target error) bool { return errors.Is(e.original, target) }
func (e *observedError) Unwrap() []error      { return e.causes }

type observedNetError struct {
	*observedError
	networkError net.Error
}

func (e *observedNetError) Timeout() bool   { return e.networkError.Timeout() }
func (e *observedNetError) Temporary() bool { return e.networkError.Temporary() }

func newObservedError(err error, causes []error) error {
	snapshot := &observedError{original: err, message: err.Error(), causes: causes}
	if networkError, ok := err.(net.Error); ok {
		return &observedNetError{observedError: snapshot, networkError: networkError}
	}
	return snapshot
}
