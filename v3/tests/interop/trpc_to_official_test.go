// Tencent is pleased to support the open source community by making trpc-a2a-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-a2a-go is licensed under the Apache License Version 2.0.

package interop_test

import (
	"context"
	"encoding/json"
	"iter"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"

	v2client "trpc.group/trpc-go/trpc-a2a-go/v2/client"
	v2proto "trpc.group/trpc-go/trpc-a2a-go/v2/protocol"
	v3server "trpc.group/trpc-go/trpc-a2a-go/v3/server"
)

// interopTranslatorExecutor is a deterministic official AgentExecutor for
// cross-version interoperability tests against trpc-a2a-go/v3 server.
type interopTranslatorExecutor struct {
	mu      sync.Mutex
	started map[a2a.TaskID]chan struct{}
	release map[a2a.TaskID]chan struct{}
}

func newInteropTranslatorExecutor() *interopTranslatorExecutor {
	return &interopTranslatorExecutor{
		started: make(map[a2a.TaskID]chan struct{}),
		release: make(map[a2a.TaskID]chan struct{}),
	}
}

func (e *interopTranslatorExecutor) gate(id a2a.TaskID, started bool) chan struct{} {
	e.mu.Lock()
	defer e.mu.Unlock()
	m := e.release
	if started {
		m = e.started
	}
	ch, ok := m[id]
	if !ok {
		ch = make(chan struct{})
		m[id] = ch
	}
	return ch
}

func (e *interopTranslatorExecutor) waitStarted(ctx context.Context, id a2a.TaskID) error {
	select {
	case <-e.gate(id, true):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (e *interopTranslatorExecutor) releaseTask(id a2a.TaskID) {
	ch := e.gate(id, false)
	e.mu.Lock()
	defer e.mu.Unlock()
	select {
	case <-ch:
	default:
		close(ch)
	}
}

func (e *interopTranslatorExecutor) Execute(ctx context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		input := extractA2AText(execCtx.Message)
		if !strings.HasPrefix(input, "manual:") {
			yield(a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart("translated: "+input)), nil)
			return
		}

		if execCtx.StoredTask == nil {
			if !yield(a2a.NewSubmittedTask(execCtx, execCtx.Message), nil) {
				return
			}
		}
		if !yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateWorking, nil), nil) {
			return
		}

		body := strings.TrimSpace(strings.TrimPrefix(input, "manual:"))
		blocking := strings.HasPrefix(body, "instant:")
		body = strings.TrimSpace(strings.TrimPrefix(body, "instant:"))
		chapters := strings.Split(body, "|")
		if len(chapters) == 0 || chapters[0] == "" {
			chapters = []string{"ch1", "ch2"}
		}

		firstEv := a2a.NewArtifactEvent(execCtx, a2a.NewTextPart("translated["+strings.TrimSpace(chapters[0])+"]"))
		artID := firstEv.Artifact.ID
		if !yield(firstEv, nil) {
			return
		}

		if !blocking {
			startedCh := e.gate(execCtx.TaskID, true)
			e.mu.Lock()
			select {
			case <-startedCh:
			default:
				close(startedCh)
			}
			e.mu.Unlock()

			select {
			case <-ctx.Done():
				return
			case <-e.gate(execCtx.TaskID, false):
			}
		}

		for _, ch := range chapters[1:] {
			ev := a2a.NewArtifactUpdateEvent(execCtx, artID, a2a.NewTextPart(" | translated["+strings.TrimSpace(ch)+"]"))
			if !yield(ev, nil) {
				return
			}
		}

		yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCompleted, nil), nil)
	}
}

func (e *interopTranslatorExecutor) Cancel(_ context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCanceled, nil), nil)
	}
}

func extractA2AText(msg *a2a.Message) string {
	if msg == nil {
		return ""
	}
	var sb strings.Builder
	for _, p := range msg.Parts {
		if p == nil {
			continue
		}
		if txt, ok := p.Content.(a2a.Text); ok {
			sb.WriteString(string(txt))
		}
	}
	return sb.String()
}

func startV3Server(t *testing.T, exec a2asrv.AgentExecutor, rpcPath string) (baseURL, rpcURL string, stop func()) {
	t.Helper()

	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen probe: %v", err)
	}
	addr := probe.Addr().String()
	_ = probe.Close()

	baseURL = "http://" + addr
	rpcURL = baseURL + rpcPath

	card := &a2a.AgentCard{
		Name:               "manual-translator-v3",
		Description:        "v3 server for interop matrix",
		Version:            "1.0.0",
		DefaultInputModes:  []string{"text/plain"},
		DefaultOutputModes: []string{"text/plain"},
		Capabilities: a2a.AgentCapabilities{
			Streaming: true,
		},
		SupportedInterfaces: []*a2a.AgentInterface{
			a2a.NewAgentInterface(rpcURL, a2a.TransportProtocolJSONRPC),
			a2a.NewAgentInterface(baseURL, a2a.TransportProtocolHTTPJSON),
		},
	}

	srv, err := v3server.New(exec, card, v3server.WithJSONRPCPath(rpcPath))
	if err != nil {
		t.Fatalf("v3server.New: %v", err)
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Start(addr)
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
			t.Fatal("v3 server did not become ready in time")
		}
		time.Sleep(10 * time.Millisecond)
	}

	return baseURL, rpcURL, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := srv.Stop(ctx); err != nil {
			t.Errorf("v3server.Stop: %v", err)
		}
		if err := <-errCh; err != nil {
			t.Errorf("v3server.Start returned error: %v", err)
		}
	}
}

// TestTRPCv2ClientToV3Server verifies A2A v1.0 wire compatibility between the
// existing trpc-a2a-go/v2 JSON-RPC client and the new trpc-a2a-go/v3 server.
//
// Known v2.0.0-alpha.3 client quirk: NewA2AClient appends a trailing "/" to
// agentURL if missing, so v2.0.0-alpha.3 callers targeting a v3 server either
// need a trailing-slash JSON-RPC route (e.g. "/invoke/") or a newer v2 client
// that preserves the exact endpoint URL.
func TestTRPCv2ClientToV3Server(t *testing.T) {
	t.Run("v2.0.0-alpha.3 client trailing-slash mismatch on default /invoke", func(t *testing.T) {
		exec := newInteropTranslatorExecutor()
		_, rpcURL, stop := startV3Server(t, exec, "/invoke")
		defer stop()

		cli, err := v2client.NewA2AClient(rpcURL)
		if err != nil {
			t.Fatalf("v2client.NewA2AClient: %v", err)
		}
		_, err = cli.SendMessage(context.Background(), v2proto.SendMessageParams{
			Message: v2proto.Message{
				MessageID: v2proto.GenerateMessageID(),
				Role:      v2proto.MessageRoleUser,
				Parts:     []*v2proto.Part{v2proto.NewTextPart("hello")},
			},
		})
		if err == nil || !strings.Contains(err.Error(), "404") {
			t.Fatalf("expected 404 due to v2.0.0-alpha.3 trailing slash normalization, got %v", err)
		}
	})

	exec := newInteropTranslatorExecutor()
	baseURL, rpcURL, stop := startV3Server(t, exec, "/invoke/")
	defer stop()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Note: trpc-a2a-go/v2 client resolves /.well-known/agent-card.json relative
	// to its base URL, whereas JSON-RPC POST goes directly to the configured URL.
	cardClient, err := v2client.NewA2AClient(baseURL)
	if err != nil {
		t.Fatalf("v2client.NewA2AClient(baseURL): %v", err)
	}
	card, err := cardClient.GetAgentCard(ctx, "")
	if err != nil {
		t.Fatalf("v2 GetAgentCard failed: %v", err)
	}
	if card.Name != "manual-translator-v3" {
		t.Fatalf("card.Name = %q, want manual-translator-v3", card.Name)
	}

	cli, err := v2client.NewA2AClient(rpcURL)
	if err != nil {
		t.Fatalf("v2client.NewA2AClient(rpcURL): %v", err)
	}

	// 1. SendMessage -> direct Message reply.
	shortResp, err := cli.SendMessage(ctx, v2proto.SendMessageParams{
		Message: v2proto.Message{
			MessageID: v2proto.GenerateMessageID(),
			Role:      v2proto.MessageRoleUser,
			Parts:     []*v2proto.Part{v2proto.NewTextPart("hello v3")},
		},
	})
	if err != nil {
		t.Fatalf("v2 SendMessage(short) failed: %v", err)
	}
	msg := shortResp.GetMessage()
	if msg == nil || len(msg.Parts) == 0 || msg.Parts[0].TextContent() != "translated: hello v3" {
		t.Fatalf("unexpected v2 short SendMessage response: %+v", shortResp)
	}

	// 2. SendMessage -> blocking Task reply.
	taskResp, err := cli.SendMessage(ctx, v2proto.SendMessageParams{
		Message: v2proto.Message{
			MessageID: v2proto.GenerateMessageID(),
			Role:      v2proto.MessageRoleUser,
			Parts:     []*v2proto.Part{v2proto.NewTextPart("manual: instant: Ch1 | Ch2")},
		},
	})
	if err != nil {
		t.Fatalf("v2 SendMessage(blocking task) failed: %v", err)
	}
	doneTask := taskResp.GetTask()
	if doneTask == nil || doneTask.Status.State != v2proto.TaskStateCompleted || len(doneTask.Artifacts) != 1 {
		t.Fatalf("unexpected v2 blocking Task response: %+v", taskResp)
	}

	// 3. StreamMessage + GetTasks + ResubscribeTask + completion.
	streamCh, err := cli.StreamMessage(ctx, v2proto.SendMessageParams{
		Message: v2proto.Message{
			MessageID: v2proto.GenerateMessageID(),
			Role:      v2proto.MessageRoleUser,
			Parts:     []*v2proto.Part{v2proto.NewTextPart("manual: Ch1 | Ch2")},
		},
	})
	if err != nil {
		t.Fatalf("v2 StreamMessage failed: %v", err)
	}

	var taskID string
	var firstArtID string
	for firstArtID == "" {
		ev, ok := <-streamCh
		if !ok {
			t.Fatal("v2 StreamMessage closed before first artifact")
		}
		if tk := ev.GetTask(); tk != nil {
			taskID = tk.ID
		}
		if art := ev.GetArtifactUpdate(); art != nil {
			firstArtID = art.Artifact.ArtifactID
		}
	}
	if err := exec.waitStarted(ctx, a2a.TaskID(taskID)); err != nil {
		t.Fatalf("waitStarted: %v", err)
	}

	inFlight, err := cli.GetTasks(ctx, v2proto.TaskQueryParams{ID: taskID})
	if err != nil {
		t.Fatalf("v2 GetTasks failed: %v", err)
	}
	if inFlight.Status.State != v2proto.TaskStateWorking {
		t.Fatalf("v2 GetTasks state = %s, want TASK_STATE_WORKING", inFlight.Status.State)
	}

	resubCh, err := cli.ResubscribeTask(ctx, v2proto.TaskIDParams{ID: taskID})
	if err != nil {
		t.Fatalf("v2 ResubscribeTask failed: %v", err)
	}
	firstSubEv, ok := <-resubCh
	if !ok || firstSubEv.GetTask() == nil || firstSubEv.GetTask().ID != taskID {
		t.Fatalf("v2 ResubscribeTask first event = %+v, want Task snapshot %s", firstSubEv, taskID)
	}

	exec.releaseTask(a2a.TaskID(taskID))

	var primaryCompleted bool
	for ev := range streamCh {
		if st := ev.GetStatusUpdate(); st != nil && st.Status.State == v2proto.TaskStateCompleted {
			primaryCompleted = true
		}
	}
	if !primaryCompleted {
		t.Fatal("v2 StreamMessage did not observe COMPLETED")
	}

	var subArt2, subCompleted bool
	for ev := range resubCh {
		if art := ev.GetArtifactUpdate(); art != nil && art.Artifact.ArtifactID == firstArtID {
			subArt2 = true
		}
		if st := ev.GetStatusUpdate(); st != nil && st.Status.State == v2proto.TaskStateCompleted {
			subCompleted = true
		}
	}
	if !subArt2 || !subCompleted {
		t.Fatalf("v2 ResubscribeTask mismatch: art2=%v completed=%v", subArt2, subCompleted)
	}

	// 4. CancelTasks on another in-flight task.
	cancelStream, err := cli.StreamMessage(ctx, v2proto.SendMessageParams{
		Message: v2proto.Message{
			MessageID: v2proto.GenerateMessageID(),
			Role:      v2proto.MessageRoleUser,
			Parts:     []*v2proto.Part{v2proto.NewTextPart("manual: CancelMe")},
		},
	})
	if err != nil {
		t.Fatalf("v2 StreamMessage(cancel) failed: %v", err)
	}
	var cancelID string
	for cancelID == "" {
		ev, ok := <-cancelStream
		if !ok {
			t.Fatal("cancel stream closed before task ID")
		}
		if tk := ev.GetTask(); tk != nil {
			cancelID = tk.ID
		}
	}
	if err := exec.waitStarted(ctx, a2a.TaskID(cancelID)); err != nil {
		t.Fatalf("waitStarted(cancel): %v", err)
	}

	canceled, err := cli.CancelTasks(ctx, v2proto.TaskIDParams{ID: cancelID})
	if err != nil {
		t.Fatalf("v2 CancelTasks failed: %v", err)
	}
	if canceled.Status.State != v2proto.TaskStateCanceled {
		t.Fatalf("v2 CancelTasks state = %s, want TASK_STATE_CANCELED", canceled.Status.State)
	}
	for range cancelStream {
	}

	// 5. Unknown task returns an error.
	if _, err := cli.GetTasks(ctx, v2proto.TaskQueryParams{ID: "non-existent-task"}); err == nil {
		t.Fatal("expected error for unknown task, got nil")
	}
}

// TestLegacyV02MethodsRejected documents and guards that A2A v0.2.x
// slash-delimited JSON-RPC methods (message/send, tasks/get) are not currently
// supported (planned for compat/v0).
func TestLegacyV02MethodsRejected(t *testing.T) {
	exec := newInteropTranslatorExecutor()
	_, rpcURL, stop := startV3Server(t, exec, "/invoke")
	defer stop()

	legacyMethods := []string{"message/send", "message/stream", "tasks/get", "tasks/cancel"}
	for _, method := range legacyMethods {
		t.Run(method, func(t *testing.T) {
			reqBody := `{"jsonrpc":"2.0","id":"legacy-1","method":"` + method + `","params":{}}`
			resp, err := http.Post(rpcURL, "application/json", strings.NewReader(reqBody))
			if err != nil {
				t.Fatalf("POST %s: %v", method, err)
			}
			defer func() { _ = resp.Body.Close() }()

			var rpcResp struct {
				Error *struct {
					Code    int    `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&rpcResp); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			if rpcResp.Error == nil || rpcResp.Error.Code != -32601 {
				t.Fatalf("method %q expected JSON-RPC -32601 Method not found, got %+v", method, rpcResp.Error)
			}
		})
	}
}
