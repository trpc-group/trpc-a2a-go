// Tencent is pleased to support the open source community by making trpc-a2a-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-a2a-go is licensed under the Apache License Version 2.0.

package e2e_test

import (
	"context"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/a2aproject/a2a-go/v2/a2aclient/agentcard"

	"trpc.group/trpc-go/trpc-a2a-go/v3/internal/testutil"
)

func TestCrossBindingConsistency(t *testing.T) {
	exec := testutil.NewManualTranslatorExecutor()
	baseURL, stop := startDualBindingServer(t, exec, "/")
	defer stop()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	card, err := agentcard.DefaultResolver.Resolve(ctx, baseURL)
	if err != nil {
		t.Fatalf("resolve agent card: %v", err)
	}

	rpcClient, err := a2aclient.NewFromCard(
		ctx,
		card,
		a2aclient.WithConfig(a2aclient.Config{
			PreferredTransports: []a2a.TransportProtocol{a2a.TransportProtocolJSONRPC},
		}),
	)
	if err != nil {
		t.Fatalf("create JSON-RPC client: %v", err)
	}

	restClient, err := a2aclient.NewFromCard(
		ctx,
		card,
		a2aclient.WithConfig(a2aclient.Config{
			PreferredTransports: []a2a.TransportProtocol{a2a.TransportProtocolHTTPJSON},
		}),
	)
	if err != nil {
		t.Fatalf("create REST client: %v", err)
	}

	type eventItem struct {
		ev  a2a.Event
		err error
	}

	// Direction 1: JSON-RPC creates -> REST reads & subscribes -> both see completion.
	t.Run("JSON-RPC create -> REST get & subscribe -> complete", func(t *testing.T) {
		streamCh := make(chan eventItem, 16)
		go func() {
			defer close(streamCh)
			for ev, err := range rpcClient.SendStreamingMessage(ctx, &a2a.SendMessageRequest{
				Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("manual: Ch1 | Ch2")),
			}) {
				streamCh <- eventItem{ev: ev, err: err}
			}
		}()

		var taskID a2a.TaskID
		var firstArtifactID a2a.ArtifactID
		for firstArtifactID == "" {
			item := <-streamCh
			if item.err != nil {
				t.Fatalf("JSON-RPC stream error: %v", item.err)
			}
			switch v := item.ev.(type) {
			case *a2a.Task:
				taskID = v.ID
			case *a2a.TaskArtifactUpdateEvent:
				firstArtifactID = v.Artifact.ID
			}
		}
		if err := exec.WaitTaskStarted(ctx, taskID); err != nil {
			t.Fatalf("WaitTaskStarted: %v", err)
		}

		// REST GetTask observes the exact same in-flight task.
		restTask, err := restClient.GetTask(ctx, &a2a.GetTaskRequest{ID: taskID})
		if err != nil {
			t.Fatalf("REST GetTask: %v", err)
		}
		if restTask.ID != taskID || restTask.Status.State != a2a.TaskStateWorking {
			t.Fatalf("REST GetTask = %+v, want ID=%s WORKING", restTask, taskID)
		}
		if len(restTask.Artifacts) != 1 || restTask.Artifacts[0].ID != firstArtifactID {
			t.Fatalf("REST GetTask artifacts = %+v, want ID %q", restTask.Artifacts, firstArtifactID)
		}

		// REST SubscribeToTask receives snapshot + chapter 2 + COMPLETED.
		subCh := make(chan eventItem, 16)
		subSnapReady := make(chan struct{})
		go func() {
			defer close(subCh)
			first := true
			for ev, err := range restClient.SubscribeToTask(ctx, &a2a.SubscribeToTaskRequest{ID: taskID}) {
				subCh <- eventItem{ev: ev, err: err}
				if first {
					close(subSnapReady)
					first = false
				}
			}
		}()

		select {
		case <-subSnapReady:
		case <-time.After(2 * time.Second):
			t.Fatal("REST SubscribeToTask did not emit initial snapshot")
		}

		exec.ReleaseTask(taskID)

		for item := range streamCh {
			if item.err != nil {
				t.Fatalf("JSON-RPC stream trailing error: %v", item.err)
			}
		}

		var sawCh2 bool
		var finalState a2a.TaskState
		for item := range subCh {
			if item.err != nil {
				t.Fatalf("REST sub stream error: %v", item.err)
			}
			switch v := item.ev.(type) {
			case *a2a.TaskArtifactUpdateEvent:
				if v.Artifact.ID == firstArtifactID && v.Append {
					sawCh2 = true
				}
			case *a2a.TaskStatusUpdateEvent:
				finalState = v.Status.State
			}
		}
		if !sawCh2 || finalState != a2a.TaskStateCompleted {
			t.Fatalf("REST sub results: sawCh2=%v finalState=%s", sawCh2, finalState)
		}

		// Both bindings read identical completed task snapshots.
		fromRPC, err := rpcClient.GetTask(ctx, &a2a.GetTaskRequest{ID: taskID})
		if err != nil {
			t.Fatalf("JSON-RPC GetTask: %v", err)
		}
		fromREST, err := restClient.GetTask(ctx, &a2a.GetTaskRequest{ID: taskID})
		if err != nil {
			t.Fatalf("REST GetTask: %v", err)
		}
		if fromRPC.Status.State != a2a.TaskStateCompleted || fromREST.Status.State != a2a.TaskStateCompleted {
			t.Fatalf("final states mismatch: rpc=%s rest=%s", fromRPC.Status.State, fromREST.Status.State)
		}
		if len(fromRPC.Artifacts) != 1 || len(fromREST.Artifacts) != 1 ||
			len(fromRPC.Artifacts[0].Parts) != 2 || len(fromREST.Artifacts[0].Parts) != 2 {
			t.Fatalf("final artifacts mismatch: rpc=%+v rest=%+v", fromRPC.Artifacts, fromREST.Artifacts)
		}
	})

	// Direction 2: JSON-RPC creates -> REST cancels -> JSON-RPC observes CANCELED.
	t.Run("JSON-RPC create -> REST cancel -> JSON-RPC get CANCELED", func(t *testing.T) {
		streamCh := make(chan eventItem, 16)
		go func() {
			defer close(streamCh)
			for ev, err := range rpcClient.SendStreamingMessage(ctx, &a2a.SendMessageRequest{
				Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("manual: Cancel via REST")),
			}) {
				streamCh <- eventItem{ev: ev, err: err}
			}
		}()

		var taskID a2a.TaskID
		for taskID == "" {
			item := <-streamCh
			if item.err != nil {
				t.Fatalf("JSON-RPC stream error: %v", item.err)
			}
			if tk, ok := item.ev.(*a2a.Task); ok {
				taskID = tk.ID
			}
		}
		if err := exec.WaitTaskStarted(ctx, taskID); err != nil {
			t.Fatalf("WaitTaskStarted: %v", err)
		}

		canceled, err := restClient.CancelTask(ctx, &a2a.CancelTaskRequest{ID: taskID})
		if err != nil {
			t.Fatalf("REST CancelTask: %v", err)
		}
		if canceled.Status.State != a2a.TaskStateCanceled {
			t.Fatalf("REST CancelTask state = %s, want CANCELED", canceled.Status.State)
		}

		for item := range streamCh {
			if item.err != nil {
				t.Fatalf("JSON-RPC stream trailing error: %v", item.err)
			}
		}

		rpcTask, err := rpcClient.GetTask(ctx, &a2a.GetTaskRequest{ID: taskID})
		if err != nil {
			t.Fatalf("JSON-RPC GetTask: %v", err)
		}
		if rpcTask.Status.State != a2a.TaskStateCanceled {
			t.Fatalf("JSON-RPC GetTask state = %s, want CANCELED", rpcTask.Status.State)
		}
	})

	// Direction 3 (reverse): REST creates -> JSON-RPC gets & cancels -> REST observes CANCELED.
	t.Run("REST create -> JSON-RPC get & cancel -> REST get CANCELED", func(t *testing.T) {
		streamCh := make(chan eventItem, 16)
		go func() {
			defer close(streamCh)
			for ev, err := range restClient.SendStreamingMessage(ctx, &a2a.SendMessageRequest{
				Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("manual: Cancel via JSON-RPC")),
			}) {
				streamCh <- eventItem{ev: ev, err: err}
			}
		}()

		var taskID a2a.TaskID
		var sawFirstArtifact bool
		for !sawFirstArtifact {
			item := <-streamCh
			if item.err != nil {
				t.Fatalf("REST stream error: %v", item.err)
			}
			switch v := item.ev.(type) {
			case *a2a.Task:
				taskID = v.ID
			case *a2a.TaskArtifactUpdateEvent:
				sawFirstArtifact = true
			}
		}
		if err := exec.WaitTaskStarted(ctx, taskID); err != nil {
			t.Fatalf("WaitTaskStarted: %v", err)
		}

		rpcInFlight, err := rpcClient.GetTask(ctx, &a2a.GetTaskRequest{ID: taskID})
		if err != nil {
			t.Fatalf("JSON-RPC GetTask: %v", err)
		}
		if rpcInFlight.Status.State != a2a.TaskStateWorking {
			t.Fatalf("JSON-RPC GetTask state = %s, want WORKING", rpcInFlight.Status.State)
		}

		canceled, err := rpcClient.CancelTask(ctx, &a2a.CancelTaskRequest{ID: taskID})
		if err != nil {
			t.Fatalf("JSON-RPC CancelTask: %v", err)
		}
		if canceled.Status.State != a2a.TaskStateCanceled {
			t.Fatalf("JSON-RPC CancelTask state = %s, want CANCELED", canceled.Status.State)
		}

		for item := range streamCh {
			if item.err != nil {
				t.Fatalf("REST stream trailing error: %v", item.err)
			}
		}

		restAfter, err := restClient.GetTask(ctx, &a2a.GetTaskRequest{ID: taskID})
		if err != nil {
			t.Fatalf("REST GetTask: %v", err)
		}
		if restAfter.Status.State != a2a.TaskStateCanceled {
			t.Fatalf("REST GetTask state = %s, want CANCELED", restAfter.Status.State)
		}
	})
}
