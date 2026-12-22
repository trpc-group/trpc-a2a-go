// Tencent is pleased to support the open source community by making trpc-a2a-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-a2a-go is licensed under the Apache License Version 2.0.

package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"iter"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"go.uber.org/goleak"

	"trpc.group/trpc-go/trpc-a2a-go/v3/internal/testutil"
)

func dualBindingCard(baseURL, rpcPath, restPrefix string) *a2a.AgentCard {
	restURL := baseURL
	if restPrefix != "" && restPrefix != "/" {
		restURL = baseURL + restPrefix
	}
	return &a2a.AgentCard{
		Name:               "manual-translator",
		Description:        "Translates short prompts and multi-chapter manuals over JSON-RPC and REST",
		Version:            "1.0.0",
		DefaultInputModes:  []string{"text/plain"},
		DefaultOutputModes: []string{"text/plain"},
		Capabilities: a2a.AgentCapabilities{
			Streaming: true,
		},
		SupportedInterfaces: []*a2a.AgentInterface{
			a2a.NewAgentInterface(baseURL+rpcPath, a2a.TransportProtocolJSONRPC),
			a2a.NewAgentInterface(restURL, a2a.TransportProtocolHTTPJSON),
		},
	}
}

func TestRESTRoutingAndPrefix(t *testing.T) {
	t.Run("default root prefix", func(t *testing.T) {
		exec := testutil.NewControlledExecutor()
		exec.DirectReply = "rest-ok"

		var srv *Server
		var err error
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			srv.Handler().ServeHTTP(w, r)
		}))
		defer ts.Close()

		card := dualBindingCard(ts.URL, "/invoke", "/")
		srv, err = New(exec, card)
		if err != nil {
			t.Fatalf("New failed: %v", err)
		}

		// Agent Card advertises both JSONRPC and HTTP+JSON interfaces.
		cardResp, err := http.Get(ts.URL + a2asrv.WellKnownAgentCardPath)
		if err != nil {
			t.Fatalf("GET agent card: %v", err)
		}
		defer func() { _ = cardResp.Body.Close() }()
		var gotCard a2a.AgentCard
		if err := json.NewDecoder(cardResp.Body).Decode(&gotCard); err != nil {
			t.Fatalf("decode agent card: %v", err)
		}
		if len(gotCard.SupportedInterfaces) != 2 {
			t.Fatalf("supported interfaces len = %d, want 2", len(gotCard.SupportedInterfaces))
		}
		if gotCard.SupportedInterfaces[0].ProtocolBinding != a2a.TransportProtocolJSONRPC ||
			gotCard.SupportedInterfaces[1].ProtocolBinding != a2a.TransportProtocolHTTPJSON {
			t.Fatalf("unexpected protocol bindings: %+v", gotCard.SupportedInterfaces)
		}

		// POST /message:send works at root.
		body := `{"message":{"messageId":"m1","role":"ROLE_USER","parts":[{"text":"hi"}]}}`
		resp, err := http.Post(ts.URL+"/message:send", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatalf("POST /message:send: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("POST /message:send status = %d, want 200", resp.StatusCode)
		}
		var out map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if _, ok := out["message"]; !ok {
			t.Fatalf("expected message field in REST StreamResponse, got %v", out)
		}
	})

	t.Run("custom prefix with StripPrefix", func(t *testing.T) {
		exec := testutil.NewControlledExecutor()
		exec.DirectReply = "prefixed-ok"

		var srv *Server
		var err error
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			srv.Handler().ServeHTTP(w, r)
		}))
		defer ts.Close()

		card := dualBindingCard(ts.URL, "/invoke", "/a2a")
		srv, err = New(exec, card, WithRESTPrefix("/a2a"))
		if err != nil {
			t.Fatalf("New failed: %v", err)
		}

		// Unprefixed /message:send must return 404 when REST is mounted under /a2a.
		body := `{"message":{"messageId":"m1","role":"ROLE_USER","parts":[{"text":"hi"}]}}`
		unprefixed, err := http.Post(ts.URL+"/message:send", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatalf("POST unprefixed /message:send: %v", err)
		}
		_ = unprefixed.Body.Close()
		if unprefixed.StatusCode != http.StatusNotFound {
			t.Fatalf("unprefixed POST /message:send status = %d, want 404", unprefixed.StatusCode)
		}

		// Official REST client built from card URL (base+"/a2a") reaches /a2a/message:send.
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		client, err := a2aclient.NewFromCard(
			ctx,
			card,
			a2aclient.WithRESTTransport(ts.Client()),
			a2aclient.WithConfig(a2aclient.Config{
				PreferredTransports: []a2a.TransportProtocol{a2a.TransportProtocolHTTPJSON},
			}),
		)
		if err != nil {
			t.Fatalf("NewFromCard failed: %v", err)
		}
		res, err := client.SendMessage(ctx, &a2a.SendMessageRequest{
			Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("hi")),
		})
		if err != nil {
			t.Fatalf("prefixed REST SendMessage failed: %v", err)
		}
		msg, ok := res.(*a2a.Message)
		if !ok || testutil.ExtractText(msg) != "prefixed-ok" {
			t.Fatalf("unexpected reply: %#v", res)
		}
	})
}

func TestRESTErrorMapping(t *testing.T) {
	t.Run("protocol and store errors", func(t *testing.T) {
		exec := testutil.NewControlledExecutor()
		close(exec.Release)

		srv, err := New(exec, dualBindingCard("http://127.0.0.1:8080", "/invoke", "/"))
		if err != nil {
			t.Fatalf("New failed: %v", err)
		}
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		// Create a completed task to test ErrTaskNotCancelable (400).
		res, err := srv.requestHandler.SendMessage(context.Background(), &a2a.SendMessageRequest{
			Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("manual: done")),
		})
		if err != nil {
			t.Fatalf("SendMessage failed: %v", err)
		}
		completedTask := res.(*a2a.Task)

		cases := []struct {
			name       string
			method     string
			path       string
			body       string
			wantStatus int
		}{
			{
				name:       "unknown task -> 404",
				method:     http.MethodGet,
				path:       "/tasks/does-not-exist",
				wantStatus: http.StatusNotFound,
			},
			{
				name:       "malformed JSON body -> 400 ErrParseError",
				method:     http.MethodPost,
				path:       "/message:send",
				body:       "{not-json",
				wantStatus: http.StatusBadRequest,
			},
			{
				name:       "invalid params (missing message) -> 400 ErrInvalidParams",
				method:     http.MethodPost,
				path:       "/message:send",
				body:       `{}`,
				wantStatus: http.StatusBadRequest,
			},
			{
				name:       "invalid historyLength query -> 400",
				method:     http.MethodGet,
				path:       "/tasks/" + string(completedTask.ID) + "?historyLength=abc",
				wantStatus: http.StatusBadRequest,
			},
			{
				name:       "cancel completed task -> 400 ErrTaskNotCancelable",
				method:     http.MethodPost,
				path:       "/tasks/" + string(completedTask.ID) + ":cancel",
				wantStatus: http.StatusBadRequest,
			},
			{
				name:       "push notification not supported -> 400",
				method:     http.MethodGet,
				path:       "/tasks/" + string(completedTask.ID) + "/pushNotificationConfigs",
				wantStatus: http.StatusBadRequest,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				req, err := http.NewRequest(tc.method, ts.URL+tc.path, strings.NewReader(tc.body))
				if err != nil {
					t.Fatalf("new request: %v", err)
				}
				if tc.body != "" {
					req.Header.Set("Content-Type", "application/json")
				}
				resp, err := ts.Client().Do(req)
				if err != nil {
					t.Fatalf("do request: %v", err)
				}
				defer func() { _ = resp.Body.Close() }()

				if resp.StatusCode != tc.wantStatus {
					t.Fatalf("status = %d, want %d", resp.StatusCode, tc.wantStatus)
				}
				if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
					t.Fatalf("Content-Type = %q, want application/json", ct)
				}
				var errBody struct {
					Error struct {
						Code    int    `json:"code"`
						Status  string `json:"status"`
						Message string `json:"message"`
					} `json:"error"`
				}
				if err := json.NewDecoder(resp.Body).Decode(&errBody); err != nil {
					t.Fatalf("decode error body: %v", err)
				}
				if errBody.Error.Code != tc.wantStatus {
					t.Fatalf("error.code = %d, want %d (body=%+v)", errBody.Error.Code, tc.wantStatus, errBody)
				}
			})
		}
	})

	t.Run("executor error status mappings including 501/500/401/403/499/504", func(t *testing.T) {
		cases := []struct {
			name       string
			execErr    error
			wantStatus int
		}{
			{name: "ErrMethodNotFound -> 501", execErr: a2a.ErrMethodNotFound, wantStatus: http.StatusNotImplemented},
			{name: "ErrInternalError -> 500", execErr: a2a.ErrInternalError, wantStatus: http.StatusInternalServerError},
			{name: "ErrUnauthenticated -> 401", execErr: a2a.ErrUnauthenticated, wantStatus: http.StatusUnauthorized},
			{name: "ErrUnauthorized -> 403", execErr: a2a.ErrUnauthorized, wantStatus: http.StatusForbidden},
			{name: "context.Canceled -> 499", execErr: context.Canceled, wantStatus: 499},
			{name: "context.DeadlineExceeded -> 504", execErr: context.DeadlineExceeded, wantStatus: http.StatusGatewayTimeout},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				exec := testutil.NewControlledExecutor()
				exec.FailBeforeTaskErr = tc.execErr

				srv, err := New(exec, dualBindingCard("http://127.0.0.1:8080", "/invoke", "/"))
				if err != nil {
					t.Fatalf("New failed: %v", err)
				}
				ts := httptest.NewServer(srv.Handler())
				defer ts.Close()

				body := `{"message":{"messageId":"m1","role":"ROLE_USER","parts":[{"text":"trigger"}]}}`
				resp, err := http.Post(ts.URL+"/message:send", "application/json", strings.NewReader(body))
				if err != nil {
					t.Fatalf("POST /message:send: %v", err)
				}
				defer func() { _ = resp.Body.Close() }()

				if resp.StatusCode != tc.wantStatus {
					t.Fatalf("status = %d, want %d", resp.StatusCode, tc.wantStatus)
				}
			})
		}
	})
}

func TestRESTUnconfiguredCapabilities(t *testing.T) {
	exec := testutil.NewControlledExecutor()
	srv, err := New(exec, dualBindingCard("http://127.0.0.1:8080", "/invoke", "/"))
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// ListTasks without an authenticated user context is rejected by official
	// in-memory TaskStore with ErrUnauthenticated (HTTP 401). Pin this
	// default behavior until auth/tenant support is introduced.
	listResp, err := http.Get(ts.URL + "/tasks")
	if err != nil {
		t.Fatalf("GET /tasks: %v", err)
	}
	defer func() { _ = listResp.Body.Close() }()
	if listResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET /tasks status = %d, want 401", listResp.StatusCode)
	}

	// Push notification config creation without push store -> 400 ErrPushNotificationNotSupported.
	pushResp, err := http.Post(
		ts.URL+"/tasks/t1/pushNotificationConfigs",
		"application/json",
		strings.NewReader(`{"id":"cfg1","url":"https://example.com/hook"}`),
	)
	if err != nil {
		t.Fatalf("POST pushNotificationConfigs: %v", err)
	}
	defer func() { _ = pushResp.Body.Close() }()
	if pushResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("POST pushNotificationConfigs status = %d, want 400", pushResp.StatusCode)
	}

	// Extended Agent Card without producer configured -> 400 ErrExtendedCardNotConfigured.
	extResp, err := http.Get(ts.URL + "/extendedAgentCard")
	if err != nil {
		t.Fatalf("GET /extendedAgentCard: %v", err)
	}
	defer func() { _ = extResp.Body.Close() }()
	if extResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("GET /extendedAgentCard status = %d, want 400", extResp.StatusCode)
	}
}

func TestRESTHistoryLengthQuery(t *testing.T) {
	exec := a2asrv.AgentExecutorFunc(func(_ context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
		return func(yield func(a2a.Event, error) bool) {
			if !yield(a2a.NewSubmittedTask(execCtx, execCtx.Message), nil) {
				return
			}
			workingMsg := a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart("working"))
			if !yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateWorking, workingMsg), nil) {
				return
			}
			doneMsg := a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart("done"))
			yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCompleted, doneMsg), nil)
		}
	})

	srv, err := New(exec, dualBindingCard("http://127.0.0.1:8080", "/invoke", "/"))
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	res, err := srv.requestHandler.SendMessage(context.Background(), &a2a.SendMessageRequest{
		Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("turn 1")),
	})
	if err != nil {
		t.Fatalf("SendMessage failed: %v", err)
	}
	task := res.(*a2a.Task)

	// historyLength=0 -> empty history.
	resp0, err := http.Get(ts.URL + "/tasks/" + string(task.ID) + "?historyLength=0")
	if err != nil {
		t.Fatalf("GET historyLength=0: %v", err)
	}
	defer func() { _ = resp0.Body.Close() }()
	if resp0.StatusCode != http.StatusOK {
		t.Fatalf("GET historyLength=0 status = %d, want 200", resp0.StatusCode)
	}
	var got0 a2a.Task
	if err := json.NewDecoder(resp0.Body).Decode(&got0); err != nil {
		t.Fatalf("decode task: %v", err)
	}
	if len(got0.History) != 0 {
		t.Fatalf("historyLength=0 got %d items, want 0", len(got0.History))
	}

	// historyLength=1 -> only the latest message.
	resp1, err := http.Get(ts.URL + "/tasks/" + string(task.ID) + "?historyLength=1")
	if err != nil {
		t.Fatalf("GET historyLength=1: %v", err)
	}
	defer func() { _ = resp1.Body.Close() }()
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("GET historyLength=1 status = %d, want 200", resp1.StatusCode)
	}
	var got1 a2a.Task
	if err := json.NewDecoder(resp1.Body).Decode(&got1); err != nil {
		t.Fatalf("decode task: %v", err)
	}
	if len(got1.History) != 1 {
		t.Fatalf("historyLength=1 got %d items, want 1", len(got1.History))
	}
}

func TestRESTSSEFrameShapeAndKeepAlive(t *testing.T) {
	t.Run("message:stream emits StreamResponse frames and keep-alive comments", func(t *testing.T) {
		exec := testutil.NewControlledExecutor()
		srv, err := New(
			exec,
			dualBindingCard("http://127.0.0.1:8080", "/invoke", "/"),
			WithSSEKeepAlive(25*time.Millisecond),
		)
		if err != nil {
			t.Fatalf("New failed: %v", err)
		}
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		body := `{"message":{"messageId":"m1","role":"ROLE_USER","parts":[{"text":"manual: ch1"}]}}`
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/message:stream", strings.NewReader(body))
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		req.Header.Set("Content-Type", "application/json")

		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("POST /message:stream: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()

		if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
			t.Fatalf("Content-Type = %q, want text/event-stream", ct)
		}
		if cc := resp.Header.Get("Cache-Control"); cc != "no-cache" {
			t.Fatalf("Cache-Control = %q, want no-cache", cc)
		}
		if xb := resp.Header.Get("X-Accel-Buffering"); xb != "no" {
			t.Fatalf("X-Accel-Buffering = %q, want no", xb)
		}

		var sawTaskFrame bool
		var sawKeepAlive bool
		var taskID a2a.TaskID
		doneCh := make(chan error, 1)
		go func() {
			scanner := bufio.NewScanner(resp.Body)
			for scanner.Scan() {
				line := scanner.Text()
				if strings.HasPrefix(line, ":") {
					sawKeepAlive = true
					if sawTaskFrame {
						close(exec.Release)
					}
					continue
				}
				if data, ok := strings.CutPrefix(line, "data: "); ok {
					var frame map[string]json.RawMessage
					if err := json.Unmarshal([]byte(data), &frame); err != nil {
						doneCh <- err
						return
					}
					// REST SSE data must NOT be wrapped in a JSON-RPC envelope.
					if _, hasJSONRPC := frame["jsonrpc"]; hasJSONRPC {
						doneCh <- errors.New("unexpected jsonrpc envelope in REST SSE frame")
						return
					}
					if rawTask, ok := frame["task"]; ok {
						var tk a2a.Task
						if err := json.Unmarshal(rawTask, &tk); err != nil {
							doneCh <- err
							return
						}
						taskID = tk.ID
						sawTaskFrame = true
					}
				}
			}
			doneCh <- scanner.Err()
		}()

		select {
		case err := <-doneCh:
			if err != nil {
				t.Fatalf("stream read error: %v", err)
			}
		case <-time.After(4 * time.Second):
			t.Fatal("timed out waiting for REST SSE stream to finish")
		}
		if !sawTaskFrame || taskID == "" {
			t.Fatal("expected initial task frame in REST SSE stream")
		}
		if !sawKeepAlive {
			t.Fatal("expected at least one SSE keep-alive comment on /message:stream")
		}
	})

	t.Run("tasks/{id}:subscribe also receives keep-alive comments", func(t *testing.T) {
		exec := testutil.NewControlledExecutor()
		srv, err := New(
			exec,
			dualBindingCard("http://127.0.0.1:8080", "/invoke", "/"),
			WithSSEKeepAlive(25*time.Millisecond),
		)
		if err != nil {
			t.Fatalf("New failed: %v", err)
		}
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()
		defer close(exec.Release)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		taskIDCh := make(chan a2a.TaskID, 1)
		go func() {
			for ev, err := range srv.requestHandler.SendStreamingMessage(ctx, &a2a.SendMessageRequest{
				Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("manual: keepalive")),
			}) {
				if err != nil {
					return
				}
				if tk, ok := ev.(*a2a.Task); ok {
					select {
					case taskIDCh <- tk.ID:
					default:
					}
				}
			}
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

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/tasks/"+string(taskID)+":subscribe", nil)
		if err != nil {
			t.Fatalf("new subscribe request: %v", err)
		}
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("POST :subscribe: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()

		foundKeepAlive := make(chan bool, 1)
		go func() {
			scanner := bufio.NewScanner(resp.Body)
			for scanner.Scan() {
				if strings.HasPrefix(scanner.Text(), ":") {
					foundKeepAlive <- true
					return
				}
			}
			foundKeepAlive <- false
		}()

		select {
		case ok := <-foundKeepAlive:
			if !ok {
				t.Fatal("did not observe keep-alive comment on /tasks/{id}:subscribe")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for keep-alive on /tasks/{id}:subscribe")
		}
	})

	t.Run("stream error frame is serialized as RESTError", func(t *testing.T) {
		exec := testutil.NewControlledExecutor()
		exec.FailBeforeTaskErr = a2a.ErrInternalError

		srv, err := New(exec, dualBindingCard("http://127.0.0.1:8080", "/invoke", "/"))
		if err != nil {
			t.Fatalf("New failed: %v", err)
		}
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		body := `{"message":{"messageId":"m1","role":"ROLE_USER","parts":[{"text":"boom"}]}}`
		resp, err := http.Post(ts.URL+"/message:stream", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatalf("POST /message:stream: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()

		scanner := bufio.NewScanner(resp.Body)
		var sawRESTError bool
		for scanner.Scan() {
			if data, ok := strings.CutPrefix(scanner.Text(), "data: "); ok {
				var frame map[string]json.RawMessage
				if err := json.Unmarshal([]byte(data), &frame); err != nil {
					t.Fatalf("unmarshal SSE frame: %v", err)
				}
				if _, hasErr := frame["error"]; hasErr {
					sawRESTError = true
				}
			}
		}
		if !sawRESTError {
			t.Fatal("expected RESTError frame in SSE data")
		}
	})

	t.Run("HTTP REST SSE client disconnect leaves no goroutine leak", func(t *testing.T) {
		defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

		exec := testutil.NewControlledExecutor()
		var srv *Server
		var err error
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			srv.Handler().ServeHTTP(w, r)
		}))
		defer ts.Close()

		card := dualBindingCard(ts.URL, "/invoke", "/")
		srv, err = New(exec, card)
		if err != nil {
			t.Fatalf("New failed: %v", err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		client, err := a2aclient.NewFromCard(
			ctx,
			card,
			a2aclient.WithRESTTransport(ts.Client()),
			a2aclient.WithConfig(a2aclient.Config{
				PreferredTransports: []a2a.TransportProtocol{a2a.TransportProtocolHTTPJSON},
			}),
		)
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
		ts.CloseClientConnections()
	})
}
