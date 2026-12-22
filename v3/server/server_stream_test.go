// Tencent is pleased to support the open source community by making trpc-a2a-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-a2a-go is licensed under the Apache License Version 2.0.

package server

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"go.uber.org/goleak"

	"trpc.group/trpc-go/trpc-a2a-go/v3/internal/testutil"
)

func TestSendMessageShapes(t *testing.T) {
	t.Run("direct message reply", func(t *testing.T) {
		exec := testutil.NewControlledExecutor()
		exec.DirectReply = "hello -> 你好"

		srv, err := New(exec, testCard("http://127.0.0.1:8080/invoke"))
		if err != nil {
			t.Fatalf("New failed: %v", err)
		}

		res, err := srv.requestHandler.SendMessage(context.Background(), &a2a.SendMessageRequest{
			Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("hello")),
		})
		if err != nil {
			t.Fatalf("SendMessage failed: %v", err)
		}

		msg, ok := res.(*a2a.Message)
		if !ok {
			t.Fatalf("expected *a2a.Message, got %T", res)
		}
		if got := testutil.ExtractText(msg); got != "hello -> 你好" {
			t.Fatalf("message text = %q, want %q", got, "hello -> 你好")
		}
	})

	t.Run("blocking task completion", func(t *testing.T) {
		exec := testutil.NewControlledExecutor()
		exec.Chunks <- "chapter 1 "
		exec.Chunks <- "chapter 2"
		close(exec.Release)

		srv, err := New(exec, testCard("http://127.0.0.1:8080/invoke"))
		if err != nil {
			t.Fatalf("New failed: %v", err)
		}

		res, err := srv.requestHandler.SendMessage(context.Background(), &a2a.SendMessageRequest{
			Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("manual: ch1 | ch2")),
		})
		if err != nil {
			t.Fatalf("SendMessage failed: %v", err)
		}

		task, ok := res.(*a2a.Task)
		if !ok {
			t.Fatalf("expected *a2a.Task, got %T", res)
		}
		if task.Status.State != a2a.TaskStateCompleted {
			t.Fatalf("task state = %s, want %s", task.Status.State, a2a.TaskStateCompleted)
		}
		if len(task.Artifacts) != 1 {
			t.Fatalf("artifacts len = %d, want 1", len(task.Artifacts))
		}
		if len(task.Artifacts[0].Parts) != 2 {
			t.Fatalf("artifact parts len = %d, want 2", len(task.Artifacts[0].Parts))
		}
	})
}

func TestStreamOrderAndArtifactChunking(t *testing.T) {
	exec := testutil.NewControlledExecutor()
	srv, err := New(exec, testCard("http://127.0.0.1:8080/invoke"))
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	go func() {
		<-exec.Started
		exec.Chunks <- "第一章：安装"
		exec.Chunks <- "第二章：配置"
		close(exec.Release)
	}()

	var events []a2a.Event
	for ev, err := range srv.requestHandler.SendStreamingMessage(ctx, &a2a.SendMessageRequest{
		Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("manual: full")),
	}) {
		if err != nil {
			t.Fatalf("stream error: %v", err)
		}
		events = append(events, ev)
	}

	if len(events) != 5 {
		t.Fatalf("events len = %d, want 5: %#v", len(events), events)
	}

	taskEv, ok := events[0].(*a2a.Task)
	if !ok || taskEv.Status.State != a2a.TaskStateSubmitted {
		t.Fatalf("event[0] = %T (%+v), want submitted Task", events[0], events[0])
	}

	workingEv, ok := events[1].(*a2a.TaskStatusUpdateEvent)
	if !ok || workingEv.Status.State != a2a.TaskStateWorking {
		t.Fatalf("event[1] = %T (%+v), want working status update", events[1], events[1])
	}

	chunk1, ok := events[2].(*a2a.TaskArtifactUpdateEvent)
	if !ok || chunk1.Append {
		t.Fatalf("event[2] = %T (append=%v), want initial artifact event with Append=false", events[2], chunk1 != nil && chunk1.Append)
	}

	chunk2, ok := events[3].(*a2a.TaskArtifactUpdateEvent)
	if !ok || !chunk2.Append || chunk2.Artifact.ID != chunk1.Artifact.ID {
		t.Fatalf("event[3] = %+v, want append=true and matching artifact ID %q", events[3], chunk1.Artifact.ID)
	}

	completedEv, ok := events[4].(*a2a.TaskStatusUpdateEvent)
	if !ok || completedEv.Status.State != a2a.TaskStateCompleted {
		t.Fatalf("event[4] = %T (%+v), want completed status update", events[4], events[4])
	}
}

func TestStreamEarlyBreakNoGoroutineLeak(t *testing.T) {
	t.Run("direct RequestHandler iterator break", func(t *testing.T) {
		defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

		exec := testutil.NewControlledExecutor()
		srv, err := New(exec, testCard("http://127.0.0.1:8080/invoke"))
		if err != nil {
			t.Fatalf("New failed: %v", err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		var count int
		for _, err := range srv.requestHandler.SendStreamingMessage(ctx, &a2a.SendMessageRequest{
			Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("manual: long")),
		}) {
			if err != nil {
				t.Fatalf("stream error: %v", err)
			}
			count++
			if count == 2 {
				break
			}
		}
		if count != 2 {
			t.Fatalf("expected to break after 2 events, got %d", count)
		}

		// Background execution continues in detached context; releasing it
		// must let all server-side goroutines exit cleanly.
		close(exec.Release)
	})

	t.Run("HTTP SSE client disconnect", func(t *testing.T) {
		defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

		exec := testutil.NewControlledExecutor()
		srv, err := New(exec, testCard("http://127.0.0.1:8080/invoke"))
		if err != nil {
			t.Fatalf("New failed: %v", err)
		}

		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		card := testCard(ts.URL + "/invoke")
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		client, err := a2aclient.NewFromCard(ctx, card, a2aclient.WithJSONRPCTransport(ts.Client()))
		if err != nil {
			t.Fatalf("NewFromCard failed: %v", err)
		}

		streamCtx, streamCancel := context.WithCancel(ctx)
		defer streamCancel()
		seen := 0
		for _, err := range client.SendStreamingMessage(streamCtx, &a2a.SendMessageRequest{
			Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("manual: long")),
		}) {
			if err != nil {
				break
			}
			seen++
			if seen == 2 {
				streamCancel()
				break
			}
		}
		if seen < 2 {
			t.Fatalf("expected at least 2 events before disconnect, got %d", seen)
		}

		close(exec.Release)
		// Wait briefly for detached execution & HTTP handler goroutines to wind down
		// before goleak.VerifyNone checks.
		ts.CloseClientConnections()
	})
}

func TestStreamSingleTerminalOutcomeOnErrors(t *testing.T) {
	t.Run("error before task creation", func(t *testing.T) {
		exec := testutil.NewControlledExecutor()
		boom := errors.New("executor init failed")
		exec.FailBeforeTaskErr = boom

		srv, err := New(exec, testCard("http://127.0.0.1:8080/invoke"))
		if err != nil {
			t.Fatalf("New failed: %v", err)
		}

		var gotErr error
		var gotEvents int
		for ev, err := range srv.requestHandler.SendStreamingMessage(context.Background(), &a2a.SendMessageRequest{
			Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("hello")),
		}) {
			if err != nil {
				gotErr = err
				break
			}
			if ev != nil {
				gotEvents++
			}
		}
		if !errors.Is(gotErr, boom) {
			t.Fatalf("gotErr = %v, want %v", gotErr, boom)
		}
		if gotEvents != 0 {
			t.Fatalf("expected 0 events before failure, got %d", gotEvents)
		}
	})

	t.Run("error after task creation emits single FAILED terminal state", func(t *testing.T) {
		exec := testutil.NewControlledExecutor()
		exec.FailAfterTaskErr = errors.New("translator backend crashed")

		srv, err := New(exec, testCard("http://127.0.0.1:8080/invoke"))
		if err != nil {
			t.Fatalf("New failed: %v", err)
		}

		go func() {
			<-exec.Started
			exec.Chunks <- "partial chapter"
			close(exec.Release)
		}()

		var taskID a2a.TaskID
		var terminalCount int
		var lastState a2a.TaskState
		for ev, err := range srv.requestHandler.SendStreamingMessage(context.Background(), &a2a.SendMessageRequest{
			Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("manual: crash")),
		}) {
			if err != nil {
				t.Fatalf("expected FAILED status event rather than stream error, got %v", err)
			}
			switch v := ev.(type) {
			case *a2a.Task:
				taskID = v.ID
				if v.Status.State.Terminal() {
					terminalCount++
					lastState = v.Status.State
				}
			case *a2a.TaskStatusUpdateEvent:
				if v.Status.State.Terminal() {
					terminalCount++
					lastState = v.Status.State
				}
			}
		}

		if terminalCount != 1 {
			t.Fatalf("terminalCount = %d, want 1", terminalCount)
		}
		if lastState != a2a.TaskStateFailed {
			t.Fatalf("lastState = %s, want %s", lastState, a2a.TaskStateFailed)
		}

		stored, err := srv.requestHandler.GetTask(context.Background(), &a2a.GetTaskRequest{ID: taskID})
		if err != nil {
			t.Fatalf("GetTask failed: %v", err)
		}
		if stored.Status.State != a2a.TaskStateFailed {
			t.Fatalf("stored state = %s, want %s", stored.Status.State, a2a.TaskStateFailed)
		}
	})
}
