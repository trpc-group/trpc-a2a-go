// Tencent is pleased to support the open source community by making trpc-a2a-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-a2a-go is licensed under the Apache License Version 2.0.

package interop_test

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/a2aproject/a2a-go/v2/a2aclient/agentcard"

	v2proto "trpc.group/trpc-go/trpc-a2a-go/v2/protocol"
	v2server "trpc.group/trpc-go/trpc-a2a-go/v2/server"
	v2tm "trpc.group/trpc-go/trpc-a2a-go/v2/taskmanager"
	v2mem "trpc.group/trpc-go/trpc-a2a-go/v2/taskmanager/memory"
)

type v2TranslatorProcessor struct {
	mu      sync.Mutex
	started map[string]chan struct{}
	release map[string]chan struct{}
}

func newV2TranslatorProcessor() *v2TranslatorProcessor {
	return &v2TranslatorProcessor{
		started: make(map[string]chan struct{}),
		release: make(map[string]chan struct{}),
	}
}

func (p *v2TranslatorProcessor) gate(id string, started bool) chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	m := p.release
	if started {
		m = p.started
	}
	ch, ok := m[id]
	if !ok {
		ch = make(chan struct{})
		m[id] = ch
	}
	return ch
}

func (p *v2TranslatorProcessor) waitStarted(ctx context.Context, id string) error {
	select {
	case <-p.gate(id, true):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *v2TranslatorProcessor) releaseTask(id string) {
	ch := p.gate(id, false)
	p.mu.Lock()
	defer p.mu.Unlock()
	select {
	case <-ch:
	default:
		close(ch)
	}
}

func (p *v2TranslatorProcessor) ProcessMessage(ctx context.Context, ec *v2tm.ExecContext) (<-chan v2proto.StreamEvent, error) {
	var sb strings.Builder
	for _, part := range ec.Message.Parts {
		if part != nil {
			sb.WriteString(part.TextContent())
		}
	}
	input := sb.String()
	out := make(chan v2proto.StreamEvent, 8)

	if !strings.HasPrefix(input, "manual:") {
		out <- &v2proto.Message{
			MessageID: v2proto.GenerateMessageID(),
			Role:      v2proto.MessageRoleAgent,
			Parts:     []*v2proto.Part{v2proto.NewTextPart("translated: " + input)},
		}
		close(out)
		return out, nil
	}

	taskID := ec.TaskID
	go func() {
		defer close(out)
		out <- &v2proto.TaskStatusUpdateEvent{
			Status: v2proto.TaskStatus{State: v2proto.TaskStateWorking},
		}

		artID := v2proto.GenerateArtifactID()
		appendFalse := false
		appendTrue := true
		lastTrue := true

		out <- &v2proto.TaskArtifactUpdateEvent{
			Artifact: v2proto.Artifact{
				ArtifactID: artID,
				Parts:      []*v2proto.Part{v2proto.NewTextPart("translated[Ch1]")},
			},
			Append: &appendFalse,
		}

		startedCh := p.gate(taskID, true)
		p.mu.Lock()
		select {
		case <-startedCh:
		default:
			close(startedCh)
		}
		p.mu.Unlock()

		select {
		case <-ctx.Done():
			return
		case <-p.gate(taskID, false):
		}

		out <- &v2proto.TaskArtifactUpdateEvent{
			Artifact: v2proto.Artifact{
				ArtifactID: artID,
				Parts:      []*v2proto.Part{v2proto.NewTextPart(" | translated[Ch2]")},
			},
			Append:    &appendTrue,
			LastChunk: &lastTrue,
		}
		out <- &v2proto.TaskStatusUpdateEvent{
			Status: v2proto.TaskStatus{State: v2proto.TaskStateCompleted},
		}
	}()

	return out, nil
}

func startV2Server(t *testing.T, proc v2tm.MessageProcessor) (baseURL string, stop func()) {
	t.Helper()

	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen probe: %v", err)
	}
	addr := probe.Addr().String()
	_ = probe.Close()

	baseURL = fmt.Sprintf("http://%s", addr)
	streamingTrue := true
	card := v2server.AgentCard{
		Name:        "manual-translator-v2",
		Description: "Existing trpc-a2a-go/v2 server for reverse interop check",
		Version:     "1.0.0",
		SupportedInterfaces: []v2server.AgentInterface{
			{
				URL:             baseURL + "/",
				ProtocolBinding: "JSONRPC",
				ProtocolVersion: "1.0",
			},
		},
		Capabilities: v2server.AgentCapabilities{
			Streaming: &streamingTrue,
		},
		DefaultInputModes:  []string{"text/plain"},
		DefaultOutputModes: []string{"text/plain"},
	}

	tm, err := v2mem.NewTaskManager(proc)
	if err != nil {
		t.Fatalf("v2mem.NewTaskManager: %v", err)
	}
	srv, err := v2server.NewA2AServer(tm, v2server.WithAgentCard(card))
	if err != nil {
		t.Fatalf("v2server.NewA2AServer: %v", err)
	}

	go func() {
		_ = srv.Start(addr)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for {
		resp, err := http.Get(baseURL + v2proto.AgentCardPath)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("v2 server did not become ready in time")
		}
		time.Sleep(10 * time.Millisecond)
	}

	return baseURL, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Stop(ctx)
		_ = tm.Close()
	}
}

// TestOfficialv25ClientToTRPCv2Server exercises the reverse interoperability
// path: official a2a-go/v2@v2.5.0 client calling the existing trpc-a2a-go/v2
// server over JSON-RPC, and records any wire-level differences observed.
func TestOfficialv25ClientToTRPCv2Server(t *testing.T) {
	proc := newV2TranslatorProcessor()
	baseURL, stop := startV2Server(t, proc)
	defer stop()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1. Official resolver fetches trpc-a2a-go/v2 Agent Card.
	card, err := agentcard.DefaultResolver.Resolve(ctx, baseURL)
	if err != nil {
		t.Fatalf("official Resolve(v2 server): %v", err)
	}
	if card.Name != "manual-translator-v2" {
		t.Fatalf("card.Name = %q, want manual-translator-v2", card.Name)
	}

	client, err := a2aclient.NewFromCard(ctx, card)
	if err != nil {
		t.Fatalf("official NewFromCard(v2 server): %v", err)
	}

	// 2. Short text -> direct Message reply.
	res, err := client.SendMessage(ctx, &a2a.SendMessageRequest{
		Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("hello v2")),
	})
	if err != nil {
		t.Fatalf("official SendMessage -> v2 server failed: %v", err)
	}
	msg, ok := res.(*a2a.Message)
	if !ok || extractA2AText(msg) != "translated: hello v2" {
		t.Fatalf("unexpected direct reply from v2 server: %#v", res)
	}

	// 3. Streaming task + GetTask + SubscribeToTask + completion.
	type item struct {
		ev  a2a.Event
		err error
	}
	streamCh := make(chan item, 16)
	go func() {
		defer close(streamCh)
		for ev, err := range client.SendStreamingMessage(ctx, &a2a.SendMessageRequest{
			Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("manual: Ch1 | Ch2")),
		}) {
			streamCh <- item{ev: ev, err: err}
		}
	}()

	var taskID a2a.TaskID
	var firstArtID a2a.ArtifactID
	for firstArtID == "" {
		it, ok := <-streamCh
		if !ok {
			t.Fatal("v2 stream closed before first artifact")
		}
		if it.err != nil {
			t.Fatalf("v2 stream error: %v", it.err)
		}
		switch v := it.ev.(type) {
		case *a2a.Task:
			taskID = v.ID
		case *a2a.TaskStatusUpdateEvent:
			if taskID == "" {
				taskID = v.TaskID
			}
		case *a2a.TaskArtifactUpdateEvent:
			if taskID == "" {
				taskID = v.TaskID
			}
			firstArtID = v.Artifact.ID
		}
	}
	if err := proc.waitStarted(ctx, string(taskID)); err != nil {
		t.Fatalf("waitStarted: %v", err)
	}

	inFlight, err := client.GetTask(ctx, &a2a.GetTaskRequest{ID: taskID})
	if err != nil {
		t.Fatalf("official GetTask -> v2 server failed: %v", err)
	}
	if inFlight.Status.State != a2a.TaskStateWorking {
		t.Fatalf("v2 GetTask state = %s, want WORKING", inFlight.Status.State)
	}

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
		t.Fatal("official SubscribeToTask -> v2 server did not emit initial event")
	}

	proc.releaseTask(string(taskID))

	var sawCompleted bool
	for it := range streamCh {
		if it.err != nil {
			t.Fatalf("v2 stream trailing error: %v", it.err)
		}
		if st, ok := it.ev.(*a2a.TaskStatusUpdateEvent); ok && st.Status.State == a2a.TaskStateCompleted {
			sawCompleted = true
		}
	}
	if !sawCompleted {
		t.Fatal("v2 stream did not observe COMPLETED")
	}

	var subCompleted bool
	for it := range subCh {
		if it.err != nil {
			t.Fatalf("v2 SubscribeToTask trailing error: %v", it.err)
		}
		if st, ok := it.ev.(*a2a.TaskStatusUpdateEvent); ok && st.Status.State == a2a.TaskStateCompleted {
			subCompleted = true
		}
	}
	if !subCompleted {
		t.Fatal("v2 SubscribeToTask did not observe COMPLETED")
	}

	// 4. CancelTask on another running task.
	cancelCh := make(chan item, 16)
	go func() {
		defer close(cancelCh)
		for ev, err := range client.SendStreamingMessage(ctx, &a2a.SendMessageRequest{
			Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("manual: Cancel")),
		}) {
			cancelCh <- item{ev: ev, err: err}
		}
	}()

	var cancelID a2a.TaskID
	for cancelID == "" {
		it, ok := <-cancelCh
		if !ok {
			t.Fatal("cancel stream closed before task ID")
		}
		if it.err != nil {
			t.Fatalf("cancel stream error: %v", it.err)
		}
		switch v := it.ev.(type) {
		case *a2a.Task:
			cancelID = v.ID
		case *a2a.TaskStatusUpdateEvent:
			cancelID = v.TaskID
		case *a2a.TaskArtifactUpdateEvent:
			cancelID = v.TaskID
		}
	}
	if err := proc.waitStarted(ctx, string(cancelID)); err != nil {
		t.Fatalf("waitStarted(cancel): %v", err)
	}

	// Wire-level behavioral difference (documented in README.md):
	// trpc-a2a-go/v2 memory.TaskManager.OnCancelTask signals cancellation and
	// returns the pre-cancellation snapshot (TASK_STATE_WORKING) immediately,
	// persisting TASK_STATE_CANCELED asynchronously once the processor exits.
	// By contrast, official a2a-go/v2@v2.5.0 returns TASK_STATE_CANCELED directly.
	canceled, err := client.CancelTask(ctx, &a2a.CancelTaskRequest{ID: cancelID})
	if err != nil {
		t.Fatalf("official CancelTask -> v2 server failed: %v", err)
	}
	if canceled.Status.State != a2a.TaskStateWorking && canceled.Status.State != a2a.TaskStateCanceled {
		t.Fatalf("v2 CancelTask immediate state = %s, want WORKING (async) or CANCELED", canceled.Status.State)
	}
	for it := range cancelCh {
		if it.err != nil {
			t.Fatalf("cancel stream trailing error: %v", it.err)
		}
	}

	// After the stream drains, GetTask observes the persisted CANCELED state.
	finalCanceled, err := client.GetTask(ctx, &a2a.GetTaskRequest{ID: cancelID})
	if err != nil {
		t.Fatalf("official GetTask(after cancel) -> v2 server failed: %v", err)
	}
	if finalCanceled.Status.State != a2a.TaskStateCanceled {
		t.Fatalf("v2 GetTask final state after cancel = %s, want CANCELED", finalCanceled.Status.State)
	}
}
