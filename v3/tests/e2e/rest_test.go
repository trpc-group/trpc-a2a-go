// Tencent is pleased to support the open source community by making trpc-a2a-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-a2a-go is licensed under the Apache License Version 2.0.

package e2e_test

import (
	"context"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/a2aproject/a2a-go/v2/a2aclient/agentcard"
	"github.com/a2aproject/a2a-go/v2/a2asrv"

	"trpc.group/trpc-go/trpc-a2a-go/v3/internal/testutil"
	"trpc.group/trpc-go/trpc-a2a-go/v3/server"
)

func startDualBindingServer(
	t *testing.T,
	exec a2asrv.AgentExecutor,
	restPrefix string,
	extraOpts ...server.Option,
) (baseURL string, stopFn func()) {
	t.Helper()

	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen probe: %v", err)
	}
	addr := probe.Addr().String()
	_ = probe.Close()

	baseURL = "http://" + addr
	restURL := baseURL
	if restPrefix != "" && restPrefix != "/" {
		restURL = baseURL + restPrefix
	}
	card := &a2a.AgentCard{
		Name:               "manual-translator",
		Description:        "End-to-end dual-binding (JSON-RPC + REST) manual translation agent",
		Version:            "1.0.0",
		DefaultInputModes:  []string{"text/plain"},
		DefaultOutputModes: []string{"text/plain"},
		Capabilities: a2a.AgentCapabilities{
			Streaming: true,
		},
		SupportedInterfaces: []*a2a.AgentInterface{
			a2a.NewAgentInterface(baseURL+"/invoke", a2a.TransportProtocolJSONRPC),
			a2a.NewAgentInterface(restURL, a2a.TransportProtocolHTTPJSON),
		},
	}

	opts := make([]server.Option, 0, len(extraOpts)+1)
	if restPrefix != "" {
		opts = append(opts, server.WithRESTPrefix(restPrefix))
	}
	opts = append(opts, extraOpts...)

	srv, err := server.New(exec, card, opts...)
	if err != nil {
		t.Fatalf("server.New failed: %v", err)
	}

	startErrCh := make(chan error, 1)
	go func() {
		startErrCh <- srv.Start(addr)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for {
		resp, err := http.Get(baseURL + a2asrv.WellKnownAgentCardPath)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("server did not become ready in time")
		}
		time.Sleep(10 * time.Millisecond)
	}

	return baseURL, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := srv.Stop(ctx); err != nil {
			t.Errorf("server.Stop failed: %v", err)
		}
		select {
		case err := <-startErrCh:
			if err != nil {
				t.Errorf("server.Start returned error: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Error("timed out waiting for server.Start to exit")
		}
	}
}

func TestRESTEndToEnd(t *testing.T) {
	prefixes := []string{"/", "/a2a"}

	for _, prefix := range prefixes {
		t.Run("restPrefix="+prefix, func(t *testing.T) {
			exec := testutil.NewManualTranslatorExecutor()
			baseURL, stop := startDualBindingServer(t, exec, prefix)
			defer stop()

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			// 1. Resolve Agent Card and create official client preferring HTTP+JSON (REST).
			card, err := agentcard.DefaultResolver.Resolve(ctx, baseURL)
			if err != nil {
				t.Fatalf("resolve agent card: %v", err)
			}
			client, err := a2aclient.NewFromCard(
				ctx,
				card,
				a2aclient.WithConfig(a2aclient.Config{
					PreferredTransports: []a2a.TransportProtocol{a2a.TransportProtocolHTTPJSON},
				}),
			)
			if err != nil {
				t.Fatalf("create official REST client from card: %v", err)
			}

			// 2. Short text -> direct Message response.
			shortRes, err := client.SendMessage(ctx, &a2a.SendMessageRequest{
				Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("Hello REST")),
			})
			if err != nil {
				t.Fatalf("short SendMessage failed: %v", err)
			}
			shortMsg, ok := shortRes.(*a2a.Message)
			if !ok {
				t.Fatalf("expected *a2a.Message, got %T", shortRes)
			}
			if got := testutil.ExtractText(shortMsg); got != "translated: Hello REST" {
				t.Fatalf("short reply = %q, want %q", got, "translated: Hello REST")
			}

			// 3. Long manual via SendStreamingMessage -> SUBMITTED, WORKING, chapter 1,
			//    then GetTask & SubscribeToTask, then chapter 2 & COMPLETED.
			type eventItem struct {
				ev  a2a.Event
				err error
			}
			streamCh := make(chan eventItem, 16)
			go func() {
				defer close(streamCh)
				for ev, err := range client.SendStreamingMessage(ctx, &a2a.SendMessageRequest{
					Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("manual: Chapter 1 | Chapter 2")),
				}) {
					streamCh <- eventItem{ev: ev, err: err}
				}
			}()

			var taskID a2a.TaskID
			var firstArtifactID a2a.ArtifactID
			for firstArtifactID == "" {
				item, ok := <-streamCh
				if !ok {
					t.Fatal("streaming response closed before first artifact")
				}
				if item.err != nil {
					t.Fatalf("streaming error: %v", item.err)
				}
				switch v := item.ev.(type) {
				case *a2a.Task:
					taskID = v.ID
				case *a2a.TaskArtifactUpdateEvent:
					if v.Append {
						t.Fatal("first artifact chunk should have Append=false")
					}
					firstArtifactID = v.Artifact.ID
				}
			}

			if err := exec.WaitTaskStarted(ctx, taskID); err != nil {
				t.Fatalf("WaitTaskStarted failed: %v", err)
			}

			// 4. GetTask while in-flight shows WORKING and chapter 1.
			inFlight, err := client.GetTask(ctx, &a2a.GetTaskRequest{ID: taskID})
			if err != nil {
				t.Fatalf("GetTask in-flight failed: %v", err)
			}
			if inFlight.Status.State != a2a.TaskStateWorking {
				t.Fatalf("in-flight state = %s, want WORKING", inFlight.Status.State)
			}
			if len(inFlight.Artifacts) != 1 || inFlight.Artifacts[0].ID != firstArtifactID {
				t.Fatalf("in-flight artifacts = %+v, want artifact ID %q", inFlight.Artifacts, firstArtifactID)
			}

			// 5. SubscribeToTask gets snapshot + chapter 2 + COMPLETED.
			subCh := make(chan eventItem, 16)
			subGotSnap := make(chan struct{})
			go func() {
				defer close(subCh)
				first := true
				for ev, err := range client.SubscribeToTask(ctx, &a2a.SubscribeToTaskRequest{ID: taskID}) {
					subCh <- eventItem{ev: ev, err: err}
					if first {
						close(subGotSnap)
						first = false
					}
				}
			}()

			select {
			case <-subGotSnap:
			case <-time.After(2 * time.Second):
				t.Fatal("SubscribeToTask did not emit initial snapshot")
			}

			exec.ReleaseTask(taskID)

			var primaryFinal a2a.TaskState
			for item := range streamCh {
				if item.err != nil {
					t.Fatalf("primary stream error: %v", item.err)
				}
				if ev, ok := item.ev.(*a2a.TaskStatusUpdateEvent); ok {
					primaryFinal = ev.Status.State
				}
			}
			if primaryFinal != a2a.TaskStateCompleted {
				t.Fatalf("primary final state = %s, want COMPLETED", primaryFinal)
			}

			var subSnapSeen bool
			var subChapter2Seen bool
			var subFinal a2a.TaskState
			for item := range subCh {
				if item.err != nil {
					t.Fatalf("sub stream error: %v", item.err)
				}
				switch v := item.ev.(type) {
				case *a2a.Task:
					subSnapSeen = v.ID == taskID
				case *a2a.TaskArtifactUpdateEvent:
					if v.Artifact.ID == firstArtifactID && v.Append {
						subChapter2Seen = true
					}
				case *a2a.TaskStatusUpdateEvent:
					subFinal = v.Status.State
				}
			}
			if !subSnapSeen || !subChapter2Seen || subFinal != a2a.TaskStateCompleted {
				t.Fatalf("sub assertions failed: snap=%v ch2=%v final=%s", subSnapSeen, subChapter2Seen, subFinal)
			}

			completed, err := client.GetTask(ctx, &a2a.GetTaskRequest{ID: taskID})
			if err != nil {
				t.Fatalf("GetTask completed failed: %v", err)
			}
			if completed.Status.State != a2a.TaskStateCompleted {
				t.Fatalf("completed state = %s, want COMPLETED", completed.Status.State)
			}
			if len(completed.Artifacts) != 1 || len(completed.Artifacts[0].Parts) != 2 {
				t.Fatalf("completed artifact = %+v, want 1 artifact with 2 parts", completed.Artifacts)
			}

			// 6. Cancel another in-flight task over REST.
			cancelStreamCh := make(chan eventItem, 16)
			go func() {
				defer close(cancelStreamCh)
				for ev, err := range client.SendStreamingMessage(ctx, &a2a.SendMessageRequest{
					Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("manual: Cancel REST")),
				}) {
					cancelStreamCh <- eventItem{ev: ev, err: err}
				}
			}()

			var cancelTaskID a2a.TaskID
			for cancelTaskID == "" {
				item, ok := <-cancelStreamCh
				if !ok {
					t.Fatal("cancel stream closed before task ID")
				}
				if item.err != nil {
					t.Fatalf("cancel stream error: %v", item.err)
				}
				if taskEv, ok := item.ev.(*a2a.Task); ok {
					cancelTaskID = taskEv.ID
				}
			}
			if err := exec.WaitTaskStarted(ctx, cancelTaskID); err != nil {
				t.Fatalf("WaitTaskStarted cancelTask failed: %v", err)
			}

			canceled, err := client.CancelTask(ctx, &a2a.CancelTaskRequest{ID: cancelTaskID})
			if err != nil {
				t.Fatalf("CancelTask failed: %v", err)
			}
			if canceled.Status.State != a2a.TaskStateCanceled {
				t.Fatalf("canceled state = %s, want CANCELED", canceled.Status.State)
			}

			for item := range cancelStreamCh {
				if item.err != nil {
					t.Fatalf("cancel stream trailing error: %v", item.err)
				}
			}
		})
	}
}

func TestRESTOnlyServerEndToEnd(t *testing.T) {
	exec := testutil.NewManualTranslatorExecutor()

	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen probe: %v", err)
	}
	addr := probe.Addr().String()
	_ = probe.Close()

	baseURL := "http://" + addr
	card := &a2a.AgentCard{
		Name:               "manual-translator",
		Description:        "End-to-end REST-only manual translation agent",
		Version:            "1.0.0",
		DefaultInputModes:  []string{"text/plain"},
		DefaultOutputModes: []string{"text/plain"},
		Capabilities:       a2a.AgentCapabilities{Streaming: true},
		SupportedInterfaces: []*a2a.AgentInterface{
			a2a.NewAgentInterface(baseURL, a2a.TransportProtocolHTTPJSON),
		},
	}

	srv, err := server.New(exec, card, server.WithJSONRPCEnabled(false))
	if err != nil {
		t.Fatalf("server.New failed: %v", err)
	}

	startErrCh := make(chan error, 1)
	go func() {
		startErrCh <- srv.Start(addr)
	}()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := srv.Stop(ctx); err != nil {
			t.Errorf("server.Stop failed: %v", err)
		}
		if err := <-startErrCh; err != nil {
			t.Errorf("server.Start returned error: %v", err)
		}
	}()

	deadline := time.Now().Add(2 * time.Second)
	for {
		resp, err := http.Get(baseURL + a2asrv.WellKnownAgentCardPath)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("server did not become ready in time")
		}
		time.Sleep(10 * time.Millisecond)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Official client auto-selects HTTP+JSON from the REST-only card without PreferredTransports.
	resolvedCard, err := agentcard.DefaultResolver.Resolve(ctx, baseURL)
	if err != nil {
		t.Fatalf("resolve agent card: %v", err)
	}
	client, err := a2aclient.NewFromCard(ctx, resolvedCard)
	if err != nil {
		t.Fatalf("create official client from REST-only card: %v", err)
	}

	res, err := client.SendMessage(ctx, &a2a.SendMessageRequest{
		Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("Hello REST-only")),
	})
	if err != nil {
		t.Fatalf("SendMessage failed: %v", err)
	}
	msg, ok := res.(*a2a.Message)
	if !ok || testutil.ExtractText(msg) != "translated: Hello REST-only" {
		t.Fatalf("unexpected reply: %#v", res)
	}

	// JSON-RPC endpoint must be disabled (404).
	rpcResp, err := http.Post(baseURL+"/invoke", "application/json", nil)
	if err != nil {
		t.Fatalf("POST /invoke: %v", err)
	}
	_ = rpcResp.Body.Close()
	if rpcResp.StatusCode != http.StatusNotFound {
		t.Fatalf("POST /invoke status = %d, want 404", rpcResp.StatusCode)
	}
}
