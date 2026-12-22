// Tencent is pleased to support the open source community by making trpc-a2a-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-a2a-go is licensed under the Apache License Version 2.0.

package server

import (
	"context"
	"errors"
	"iter"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"

	"trpc.group/trpc-go/trpc-a2a-go/v3/internal/testutil"
)

func TestTaskLifecycleFiveOperations(t *testing.T) {
	exec := testutil.NewControlledExecutor()
	srv, err := New(exec, testCard("http://127.0.0.1:8080/invoke"))
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	type streamMsg struct {
		ev  a2a.Event
		err error
	}
	primaryCh := make(chan streamMsg, 16)
	go func() {
		defer close(primaryCh)
		for ev, err := range srv.requestHandler.SendStreamingMessage(ctx, &a2a.SendMessageRequest{
			Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("manual: long")),
		}) {
			primaryCh <- streamMsg{ev: ev, err: err}
		}
	}()

	select {
	case <-exec.Started:
	case <-time.After(2 * time.Second):
		t.Fatal("executor did not start")
	}

	// Inject chapter 1 and wait until primary stream sees SUBMITTED, WORKING, and chapter 1.
	exec.Chunks <- "chapter 1"

	var taskID a2a.TaskID
	var firstArtifactID a2a.ArtifactID
	for len(firstArtifactID) == 0 {
		msg, ok := <-primaryCh
		if !ok {
			t.Fatal("primary stream closed unexpectedly")
		}
		if msg.err != nil {
			t.Fatalf("primary stream error: %v", msg.err)
		}
		switch v := msg.ev.(type) {
		case *a2a.Task:
			taskID = v.ID
		case *a2a.TaskArtifactUpdateEvent:
			firstArtifactID = v.Artifact.ID
		}
	}

	// GetTask sees WORKING with chapter 1 already stored.
	snap, err := srv.requestHandler.GetTask(ctx, &a2a.GetTaskRequest{ID: taskID})
	if err != nil {
		t.Fatalf("GetTask failed: %v", err)
	}
	if snap.Status.State != a2a.TaskStateWorking {
		t.Fatalf("GetTask state = %s, want %s", snap.Status.State, a2a.TaskStateWorking)
	}
	if len(snap.Artifacts) != 1 || snap.Artifacts[0].ID != firstArtifactID {
		t.Fatalf("GetTask artifacts = %+v, want artifact ID %q", snap.Artifacts, firstArtifactID)
	}

	// SubscribeToTask: first frame must be current snapshot, followed by incremental updates.
	subCh := make(chan streamMsg, 16)
	subStarted := make(chan struct{})
	go func() {
		defer close(subCh)
		first := true
		for ev, err := range srv.requestHandler.SubscribeToTask(ctx, &a2a.SubscribeToTaskRequest{ID: taskID}) {
			subCh <- streamMsg{ev: ev, err: err}
			if first {
				close(subStarted)
				first = false
			}
		}
	}()

	select {
	case <-subStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("SubscribeToTask did not emit snapshot")
	}

	firstSub := <-subCh
	if firstSub.err != nil {
		t.Fatalf("SubscribeToTask initial error: %v", firstSub.err)
	}
	subSnap, ok := firstSub.ev.(*a2a.Task)
	if !ok || subSnap.ID != taskID || subSnap.Status.State != a2a.TaskStateWorking {
		t.Fatalf("SubscribeToTask first event = %T (%+v), want WORKING snapshot for %s", firstSub.ev, firstSub.ev, taskID)
	}

	// Inject chapter 2 and release; both readers must see the same artifact ID and COMPLETED.
	exec.Chunks <- "chapter 2"
	close(exec.Release)

	collectRest := func(ch <-chan streamMsg) (sawArtifactID a2a.ArtifactID, finalState a2a.TaskState) {
		for m := range ch {
			if m.err != nil {
				t.Fatalf("stream error: %v", m.err)
			}
			switch v := m.ev.(type) {
			case *a2a.TaskArtifactUpdateEvent:
				sawArtifactID = v.Artifact.ID
			case *a2a.TaskStatusUpdateEvent:
				finalState = v.Status.State
			}
		}
		return sawArtifactID, finalState
	}

	pArtID, pState := collectRest(primaryCh)
	sArtID, sState := collectRest(subCh)

	if pArtID != firstArtifactID || sArtID != firstArtifactID {
		t.Fatalf("artifact IDs mismatch: first=%q primary=%q sub=%q", firstArtifactID, pArtID, sArtID)
	}
	if pState != a2a.TaskStateCompleted || sState != a2a.TaskStateCompleted {
		t.Fatalf("final states mismatch: primary=%s sub=%s", pState, sState)
	}
}

func TestCancelTaskAndRaces(t *testing.T) {
	t.Run("cancel running task", func(t *testing.T) {
		exec := testutil.NewControlledExecutor()
		srv, err := New(exec, testCard("http://127.0.0.1:8080/invoke"))
		if err != nil {
			t.Fatalf("New failed: %v", err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		streamDone := make(chan a2a.TaskState, 1)
		taskIDCh := make(chan a2a.TaskID, 1)
		go func() {
			var finalState a2a.TaskState
			var sentID bool
			for ev, err := range srv.requestHandler.SendStreamingMessage(ctx, &a2a.SendMessageRequest{
				Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("manual: cancel me")),
			}) {
				if err != nil {
					t.Errorf("stream error: %v", err)
					break
				}
				switch v := ev.(type) {
				case *a2a.Task:
					if !sentID {
						taskIDCh <- v.ID
						sentID = true
					}
					finalState = v.Status.State
				case *a2a.TaskStatusUpdateEvent:
					finalState = v.Status.State
				}
			}
			streamDone <- finalState
		}()

		var taskID a2a.TaskID
		select {
		case taskID = <-taskIDCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for task ID")
		}
		select {
		case <-exec.Started:
		case <-time.After(2 * time.Second):
			t.Fatal("executor did not start")
		}

		canceledTask, err := srv.requestHandler.CancelTask(ctx, &a2a.CancelTaskRequest{ID: taskID})
		if err != nil {
			t.Fatalf("CancelTask failed: %v", err)
		}
		if canceledTask.Status.State != a2a.TaskStateCanceled {
			t.Fatalf("canceledTask state = %s, want %s", canceledTask.Status.State, a2a.TaskStateCanceled)
		}

		select {
		case <-exec.Canceled:
		case <-time.After(2 * time.Second):
			t.Fatal("executor context was not canceled")
		}

		if got := <-streamDone; got != a2a.TaskStateCanceled {
			t.Fatalf("stream final state = %s, want %s", got, a2a.TaskStateCanceled)
		}

		// Duplicate cancel after terminal CANCELED is idempotent in official SDK v2.5.0.
		dupCanceled, err := srv.requestHandler.CancelTask(ctx, &a2a.CancelTaskRequest{ID: taskID})
		if err != nil {
			t.Fatalf("duplicate CancelTask err = %v, want nil (idempotent)", err)
		}
		if dupCanceled.Status.State != a2a.TaskStateCanceled {
			t.Fatalf("duplicate CancelTask state = %s, want %s", dupCanceled.Status.State, a2a.TaskStateCanceled)
		}
	})

	t.Run("cancel after completed does not overwrite terminal state", func(t *testing.T) {
		exec := testutil.NewControlledExecutor()
		close(exec.Release)
		srv, err := New(exec, testCard("http://127.0.0.1:8080/invoke"))
		if err != nil {
			t.Fatalf("New failed: %v", err)
		}

		res, err := srv.requestHandler.SendMessage(context.Background(), &a2a.SendMessageRequest{
			Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("manual: done")),
		})
		if err != nil {
			t.Fatalf("SendMessage failed: %v", err)
		}
		task := res.(*a2a.Task)
		if task.Status.State != a2a.TaskStateCompleted {
			t.Fatalf("state = %s, want COMPLETED", task.Status.State)
		}

		_, err = srv.requestHandler.CancelTask(context.Background(), &a2a.CancelTaskRequest{ID: task.ID})
		if !errors.Is(err, a2a.ErrTaskNotCancelable) {
			t.Fatalf("CancelTask on completed task err = %v, want %v", err, a2a.ErrTaskNotCancelable)
		}

		got, err := srv.requestHandler.GetTask(context.Background(), &a2a.GetTaskRequest{ID: task.ID})
		if err != nil {
			t.Fatalf("GetTask failed: %v", err)
		}
		if got.Status.State != a2a.TaskStateCompleted {
			t.Fatalf("GetTask state = %s, want COMPLETED", got.Status.State)
		}
	})

	t.Run("unknown task returns ErrTaskNotFound", func(t *testing.T) {
		exec := testutil.NewControlledExecutor()
		srv, err := New(exec, testCard("http://127.0.0.1:8080/invoke"))
		if err != nil {
			t.Fatalf("New failed: %v", err)
		}

		unknownID := a2a.TaskID("unknown-task-id")

		if _, err := srv.requestHandler.GetTask(context.Background(), &a2a.GetTaskRequest{ID: unknownID}); !errors.Is(err, a2a.ErrTaskNotFound) {
			t.Fatalf("GetTask unknown err = %v, want %v", err, a2a.ErrTaskNotFound)
		}

		if _, err := srv.requestHandler.CancelTask(context.Background(), &a2a.CancelTaskRequest{ID: unknownID}); !errors.Is(err, a2a.ErrTaskNotFound) {
			t.Fatalf("CancelTask unknown err = %v, want %v", err, a2a.ErrTaskNotFound)
		}

		var subErr error
		for _, err := range srv.requestHandler.SubscribeToTask(context.Background(), &a2a.SubscribeToTaskRequest{ID: unknownID}) {
			if err != nil {
				subErr = err
				break
			}
		}
		if !errors.Is(subErr, a2a.ErrTaskNotFound) {
			t.Fatalf("SubscribeToTask unknown err = %v, want %v", subErr, a2a.ErrTaskNotFound)
		}
	})

	t.Run("cancel vs complete concurrent race yields single stable terminal state", func(t *testing.T) {
		for range 10 {
			exec := testutil.NewControlledExecutor()
			srv, err := New(exec, testCard("http://127.0.0.1:8080/invoke"))
			if err != nil {
				t.Fatalf("New failed: %v", err)
			}

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			taskIDCh := make(chan a2a.TaskID, 1)
			streamDone := make(chan struct{})
			go func() {
				defer close(streamDone)
				var sent bool
				for ev, err := range srv.requestHandler.SendStreamingMessage(ctx, &a2a.SendMessageRequest{
					Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("manual: race")),
				}) {
					if err != nil {
						return
					}
					if taskEv, ok := ev.(*a2a.Task); ok && !sent {
						taskIDCh <- taskEv.ID
						sent = true
					}
				}
			}()

			var taskID a2a.TaskID
			select {
			case taskID = <-taskIDCh:
			case <-time.After(2 * time.Second):
				cancel()
				t.Fatal("timed out waiting for task ID")
			}
			select {
			case <-exec.Started:
			case <-time.After(2 * time.Second):
				cancel()
				t.Fatal("executor did not start")
			}

			// Race Release (COMPLETED) against CancelTask (CANCELED).
			startGate := make(chan struct{})
			cancelDone := make(chan error, 1)
			go func() {
				<-startGate
				_, err := srv.requestHandler.CancelTask(ctx, &a2a.CancelTaskRequest{ID: taskID})
				cancelDone <- err
			}()
			go func() {
				<-startGate
				close(exec.Release)
			}()
			close(startGate)

			cancelErr := <-cancelDone
			<-streamDone

			got, err := srv.requestHandler.GetTask(ctx, &a2a.GetTaskRequest{ID: taskID})
			cancel()
			if err != nil {
				t.Fatalf("GetTask failed: %v", err)
			}
			switch got.Status.State {
			case a2a.TaskStateCompleted:
				if cancelErr != nil && !errors.Is(cancelErr, a2a.ErrTaskNotCancelable) {
					t.Fatalf("completed task saw unexpected cancel error: %v", cancelErr)
				}
			case a2a.TaskStateCanceled:
				if cancelErr != nil {
					t.Fatalf("canceled task saw unexpected cancel error: %v", cancelErr)
				}
			default:
				t.Fatalf("expected terminal COMPLETED or CANCELED, got %s", got.Status.State)
			}
		}
	})
}

func TestGetTaskHistoryLength(t *testing.T) {
	exec := a2asrv.AgentExecutorFunc(func(_ context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
		return func(yield func(a2a.Event, error) bool) {
			if !yield(a2a.NewSubmittedTask(execCtx, execCtx.Message), nil) {
				return
			}
			workingMsg := a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart("working on it"))
			if !yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateWorking, workingMsg), nil) {
				return
			}
			doneMsg := a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart("done"))
			yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCompleted, doneMsg), nil)
		}
	})

	srv, err := New(exec, testCard("http://127.0.0.1:8080/invoke"))
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}

	ctx := context.Background()
	res, err := srv.requestHandler.SendMessage(ctx, &a2a.SendMessageRequest{
		Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("turn 1")),
	})
	if err != nil {
		t.Fatalf("SendMessage failed: %v", err)
	}
	task := res.(*a2a.Task)
	if len(task.History) < 2 {
		t.Fatalf("expected at least 2 history messages, got %d", len(task.History))
	}

	// Zero historyLength returns empty history.
	zero := 0
	gotZero, err := srv.requestHandler.GetTask(ctx, &a2a.GetTaskRequest{ID: task.ID, HistoryLength: &zero})
	if err != nil {
		t.Fatalf("GetTask(historyLength=0) failed: %v", err)
	}
	if len(gotZero.History) != 0 {
		t.Fatalf("history len = %d, want 0", len(gotZero.History))
	}

	// Positive historyLength returns only the N most recent messages.
	one := 1
	gotOne, err := srv.requestHandler.GetTask(ctx, &a2a.GetTaskRequest{ID: task.ID, HistoryLength: &one})
	if err != nil {
		t.Fatalf("GetTask(historyLength=1) failed: %v", err)
	}
	if len(gotOne.History) != 1 {
		t.Fatalf("history len = %d, want 1", len(gotOne.History))
	}
	if got, want := testutil.ExtractText(gotOne.History[0]), testutil.ExtractText(task.History[len(task.History)-1]); got != want {
		t.Fatalf("most recent history message = %q, want %q", got, want)
	}
}
