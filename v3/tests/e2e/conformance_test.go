// Tencent is pleased to support the open source community by making trpc-a2a-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-a2a-go is licensed under the Apache License Version 2.0.

package e2e_test

import (
	"context"
	"errors"
	"iter"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/a2aproject/a2a-go/v2/a2aclient/agentcard"
	"github.com/a2aproject/a2a-go/v2/a2asrv"

	"trpc.group/trpc-go/trpc-a2a-go/v3/internal/testutil"
)

// TestConformanceBothBindings runs TCK/ACTS-aligned conformance scenarios
// across both JSON-RPC and HTTP+JSON (REST) bindings:
// Agent Card discovery, SendMessage (Message & Task shapes),
// SendStreamingMessage, GetTask (including historyLength), SubscribeToTask,
// CancelTask (including idempotency and terminal non-cancelable error), and
// standard protocol error responses.
func TestConformanceBothBindings(t *testing.T) {
	bindings := []struct {
		name     string
		protocol a2a.TransportProtocol
	}{
		{name: "JSON-RPC", protocol: a2a.TransportProtocolJSONRPC},
		{name: "REST", protocol: a2a.TransportProtocolHTTPJSON},
	}

	for _, b := range bindings {
		t.Run(b.name, func(t *testing.T) {
			exec := testutil.NewManualTranslatorExecutor()
			baseURL, stop := startDualBindingServer(t, exec, "/")
			defer stop()

			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()

			// 1. Agent Card discovery & required metadata.
			card, err := agentcard.DefaultResolver.Resolve(ctx, baseURL)
			if err != nil {
				t.Fatalf("resolve agent card: %v", err)
			}
			if card.Name == "" || card.Version == "" || !card.Capabilities.Streaming {
				t.Fatalf("incomplete agent card: %+v", card)
			}
			if len(card.SupportedInterfaces) < 2 {
				t.Fatalf("expected both JSON-RPC and REST interfaces in card, got %+v", card.SupportedInterfaces)
			}

			client, err := a2aclient.NewFromCard(
				ctx,
				card,
				a2aclient.WithConfig(a2aclient.Config{
					PreferredTransports: []a2a.TransportProtocol{b.protocol},
				}),
			)
			if err != nil {
				t.Fatalf("create %s client: %v", b.name, err)
			}

			// 2. SendMessage -> direct Message shape.
			t.Run("SendMessage_DirectMessage", func(t *testing.T) {
				res, err := client.SendMessage(ctx, &a2a.SendMessageRequest{
					Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("ping")),
				})
				if err != nil {
					t.Fatalf("SendMessage failed: %v", err)
				}
				msg, ok := res.(*a2a.Message)
				if !ok {
					t.Fatalf("expected *a2a.Message, got %T", res)
				}
				if got := testutil.ExtractText(msg); got != "translated: ping" {
					t.Fatalf("text = %q, want %q", got, "translated: ping")
				}
			})

			// 3. SendStreamingMessage + GetTask + SubscribeToTask + Artifact reassembly.
			t.Run("Streaming_Get_Subscribe_Complete", func(t *testing.T) {
				type item struct {
					ev  a2a.Event
					err error
				}
				streamCh := make(chan item, 16)
				go func() {
					defer close(streamCh)
					for ev, err := range client.SendStreamingMessage(ctx, &a2a.SendMessageRequest{
						Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("manual: A | B")),
					}) {
						streamCh <- item{ev: ev, err: err}
					}
				}()

				var taskID a2a.TaskID
				var artifactID a2a.ArtifactID
				var sawSubmitted, sawWorking bool
				for artifactID == "" {
					it, ok := <-streamCh
					if !ok {
						t.Fatal("stream closed before first artifact")
					}
					if it.err != nil {
						t.Fatalf("stream error: %v", it.err)
					}
					switch v := it.ev.(type) {
					case *a2a.Task:
						taskID = v.ID
						if v.Status.State == a2a.TaskStateSubmitted {
							sawSubmitted = true
						}
					case *a2a.TaskStatusUpdateEvent:
						if v.Status.State == a2a.TaskStateWorking {
							sawWorking = true
						}
					case *a2a.TaskArtifactUpdateEvent:
						if v.Append {
							t.Fatal("first artifact chunk must have Append=false")
						}
						artifactID = v.Artifact.ID
					}
				}
				if !sawSubmitted || !sawWorking {
					t.Fatalf("missing lifecycle events: submitted=%v working=%v", sawSubmitted, sawWorking)
				}

				if err := exec.WaitTaskStarted(ctx, taskID); err != nil {
					t.Fatalf("WaitTaskStarted: %v", err)
				}

				// GetTask while in-flight.
				inFlight, err := client.GetTask(ctx, &a2a.GetTaskRequest{ID: taskID})
				if err != nil {
					t.Fatalf("GetTask in-flight: %v", err)
				}
				if inFlight.Status.State != a2a.TaskStateWorking {
					t.Fatalf("in-flight state = %s, want WORKING", inFlight.Status.State)
				}

				// SubscribeToTask receives snapshot first.
				subCh := make(chan item, 16)
				subReady := make(chan struct{})
				go func() {
					defer close(subCh)
					first := true
					for ev, err := range client.SubscribeToTask(ctx, &a2a.SubscribeToTaskRequest{ID: taskID}) {
						subCh <- item{ev: ev, err: err}
						if first {
							close(subReady)
							first = false
						}
					}
				}()

				select {
				case <-subReady:
				case <-time.After(2 * time.Second):
					t.Fatal("SubscribeToTask did not emit snapshot")
				}

				exec.ReleaseTask(taskID)

				var primaryCompleted bool
				for it := range streamCh {
					if it.err != nil {
						t.Fatalf("primary stream error: %v", it.err)
					}
					if ev, ok := it.ev.(*a2a.TaskStatusUpdateEvent); ok && ev.Status.State == a2a.TaskStateCompleted {
						primaryCompleted = true
					}
				}
				if !primaryCompleted {
					t.Fatal("primary stream did not observe COMPLETED")
				}

				var subSnap, subAppend, subCompleted bool
				for it := range subCh {
					if it.err != nil {
						t.Fatalf("sub stream error: %v", it.err)
					}
					switch v := it.ev.(type) {
					case *a2a.Task:
						subSnap = v.ID == taskID
					case *a2a.TaskArtifactUpdateEvent:
						if v.Artifact.ID == artifactID && v.Append {
							subAppend = true
						}
					case *a2a.TaskStatusUpdateEvent:
						if v.Status.State == a2a.TaskStateCompleted {
							subCompleted = true
						}
					}
				}
				if !subSnap || !subAppend || !subCompleted {
					t.Fatalf("sub stream mismatch: snap=%v append=%v completed=%v", subSnap, subAppend, subCompleted)
				}

				// Cancel on completed task must return ErrTaskNotCancelable.
				if _, err := client.CancelTask(ctx, &a2a.CancelTaskRequest{ID: taskID}); !errors.Is(err, a2a.ErrTaskNotCancelable) {
					t.Fatalf("CancelTask(completed) err = %v, want %v", err, a2a.ErrTaskNotCancelable)
				}
			})

			// 4. CancelTask on running task + idempotent duplicate cancel.
			t.Run("CancelTask_Running_And_Idempotent", func(t *testing.T) {
				streamDone := make(chan error, 1)
				taskIDCh := make(chan a2a.TaskID, 1)
				go func() {
					var sent bool
					for ev, err := range client.SendStreamingMessage(ctx, &a2a.SendMessageRequest{
						Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("manual: Cancel")),
					}) {
						if err != nil {
							streamDone <- err
							return
						}
						if tk, ok := ev.(*a2a.Task); ok && !sent {
							taskIDCh <- tk.ID
							sent = true
						}
					}
					streamDone <- nil
				}()

				var taskID a2a.TaskID
				select {
				case taskID = <-taskIDCh:
				case <-time.After(2 * time.Second):
					t.Fatal("timed out waiting for task ID")
				}
				if err := exec.WaitTaskStarted(ctx, taskID); err != nil {
					t.Fatalf("WaitTaskStarted: %v", err)
				}

				canceled, err := client.CancelTask(ctx, &a2a.CancelTaskRequest{ID: taskID})
				if err != nil {
					t.Fatalf("CancelTask: %v", err)
				}
				if canceled.Status.State != a2a.TaskStateCanceled {
					t.Fatalf("state = %s, want CANCELED", canceled.Status.State)
				}
				if err := <-streamDone; err != nil {
					t.Fatalf("stream after cancel error: %v", err)
				}

				// Duplicate cancel is idempotent in official SDK v2.5.0.
				dup, err := client.CancelTask(ctx, &a2a.CancelTaskRequest{ID: taskID})
				if err != nil {
					t.Fatalf("duplicate CancelTask err = %v, want nil", err)
				}
				if dup.Status.State != a2a.TaskStateCanceled {
					t.Fatalf("duplicate CancelTask state = %s, want CANCELED", dup.Status.State)
				}
			})

			// 5. Standard error responses across both bindings.
			t.Run("StandardErrors", func(t *testing.T) {
				unknown := a2a.TaskID("conformance-unknown-task")
				if _, err := client.GetTask(ctx, &a2a.GetTaskRequest{ID: unknown}); !errors.Is(err, a2a.ErrTaskNotFound) {
					t.Fatalf("GetTask(unknown) err = %v, want %v", err, a2a.ErrTaskNotFound)
				}
				if _, err := client.CancelTask(ctx, &a2a.CancelTaskRequest{ID: unknown}); !errors.Is(err, a2a.ErrTaskNotFound) {
					t.Fatalf("CancelTask(unknown) err = %v, want %v", err, a2a.ErrTaskNotFound)
				}
				var subErr error
				for _, err := range client.SubscribeToTask(ctx, &a2a.SubscribeToTaskRequest{ID: unknown}) {
					if err != nil {
						subErr = err
						break
					}
				}
				if !errors.Is(subErr, a2a.ErrTaskNotFound) {
					t.Fatalf("SubscribeToTask(unknown) err = %v, want %v", subErr, a2a.ErrTaskNotFound)
				}
				if _, err := client.ListTaskPushConfigs(ctx, &a2a.ListTaskPushConfigRequest{TaskID: unknown}); !errors.Is(err, a2a.ErrPushNotificationNotSupported) {
					t.Fatalf("ListTaskPushConfigs err = %v, want %v", err, a2a.ErrPushNotificationNotSupported)
				}
				if _, err := client.GetExtendedAgentCard(ctx, &a2a.GetExtendedAgentCardRequest{}); !errors.Is(err, a2a.ErrExtendedCardNotConfigured) {
					t.Fatalf("GetExtendedAgentCard err = %v, want %v", err, a2a.ErrExtendedCardNotConfigured)
				}
			})
		})
	}

	// 6. Blocking SendMessage returning Task + historyLength across both bindings.
	t.Run("BlockingTaskAndHistoryLength", func(t *testing.T) {
		exec := a2asrv.AgentExecutorFunc(func(_ context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
			return func(yield func(a2a.Event, error) bool) {
				if !yield(a2a.NewSubmittedTask(execCtx, execCtx.Message), nil) {
					return
				}
				if !yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateWorking, a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart("step 1"))), nil) {
					return
				}
				if !yield(a2a.NewArtifactEvent(execCtx, a2a.NewTextPart("result")), nil) {
					return
				}
				yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCompleted, a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart("step 2"))), nil)
			}
		})

		baseURL, stop := startDualBindingServer(t, exec, "/")
		defer stop()

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		card, err := agentcard.DefaultResolver.Resolve(ctx, baseURL)
		if err != nil {
			t.Fatalf("resolve agent card: %v", err)
		}

		for _, b := range bindings {
			t.Run(b.name, func(t *testing.T) {
				client, err := a2aclient.NewFromCard(
					ctx,
					card,
					a2aclient.WithConfig(a2aclient.Config{
						PreferredTransports: []a2a.TransportProtocol{b.protocol},
					}),
				)
				if err != nil {
					t.Fatalf("create %s client: %v", b.name, err)
				}

				res, err := client.SendMessage(ctx, &a2a.SendMessageRequest{
					Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("run")),
				})
				if err != nil {
					t.Fatalf("SendMessage: %v", err)
				}
				task, ok := res.(*a2a.Task)
				if !ok || task.Status.State != a2a.TaskStateCompleted || len(task.Artifacts) != 1 {
					t.Fatalf("unexpected blocking task result: %#v", res)
				}

				zero := 0
				gotZero, err := client.GetTask(ctx, &a2a.GetTaskRequest{ID: task.ID, HistoryLength: &zero})
				if err != nil {
					t.Fatalf("GetTask(historyLength=0): %v", err)
				}
				if len(gotZero.History) != 0 {
					t.Fatalf("historyLength=0 returned %d items, want 0", len(gotZero.History))
				}

				one := 1
				gotOne, err := client.GetTask(ctx, &a2a.GetTaskRequest{ID: task.ID, HistoryLength: &one})
				if err != nil {
					t.Fatalf("GetTask(historyLength=1): %v", err)
				}
				if len(gotOne.History) != 1 {
					t.Fatalf("historyLength=1 returned %d items, want 1", len(gotOne.History))
				}
			})
		}
	})
}
