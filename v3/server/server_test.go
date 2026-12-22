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
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"

	"trpc.group/trpc-go/trpc-a2a-go/v3/internal/testutil"
)

func testCard(rpcURL string) *a2a.AgentCard {
	return &a2a.AgentCard{
		Name:               "manual-translator",
		Description:        "Translates short prompts and multi-chapter manuals",
		Version:            "1.0.0",
		DefaultInputModes:  []string{"text/plain"},
		DefaultOutputModes: []string{"text/plain"},
		Capabilities: a2a.AgentCapabilities{
			Streaming: true,
		},
		SupportedInterfaces: []*a2a.AgentInterface{
			a2a.NewAgentInterface(rpcURL, a2a.TransportProtocolJSONRPC),
		},
	}
}

func TestNewValidation(t *testing.T) {
	card := testCard("http://127.0.0.1:8080/invoke")
	exec := testutil.NewControlledExecutor()

	var typedNilExec *testutil.ControlledExecutor
	var typedNilFn a2asrv.AgentExecutorFunc

	cases := []struct {
		name     string
		executor a2asrv.AgentExecutor
		card     *a2a.AgentCard
		opts     []Option
	}{
		{
			name:     "nil executor",
			executor: nil,
			card:     card,
		},
		{
			name:     "typed-nil pointer executor",
			executor: typedNilExec,
			card:     card,
		},
		{
			name:     "typed-nil func executor",
			executor: typedNilFn,
			card:     card,
		},
		{
			name:     "nil card",
			executor: exec,
			card:     nil,
		},
		{
			name:     "empty jsonrpc path",
			executor: exec,
			card:     card,
			opts:     []Option{WithJSONRPCPath("")},
		},
		{
			name:     "jsonrpc path without leading slash",
			executor: exec,
			card:     card,
			opts:     []Option{WithJSONRPCPath("invoke")},
		},
		{
			name:     "root jsonrpc path rejected",
			executor: exec,
			card:     card,
			opts:     []Option{WithJSONRPCPath("/")},
		},
		{
			name:     "jsonrpc path conflicts with well-known card",
			executor: exec,
			card:     card,
			opts:     []Option{WithJSONRPCPath(a2asrv.WellKnownAgentCardPath)},
		},
		{
			name:     "jsonrpc path with query",
			executor: exec,
			card:     card,
			opts:     []Option{WithJSONRPCPath("/invoke?foo=bar")},
		},
		{
			name:     "jsonrpc path with ServeMux wildcard",
			executor: exec,
			card:     card,
			opts:     []Option{WithJSONRPCPath("/invoke/{taskID}")},
		},
		{
			name:     "jsonrpc path with encoded ServeMux wildcard",
			executor: exec,
			card:     card,
			opts:     []Option{WithJSONRPCPath("/invoke/%7BtaskID%7D")},
		},
		{
			name:     "jsonrpc path with invalid escape",
			executor: exec,
			card:     card,
			opts:     []Option{WithJSONRPCPath("/invoke/%zz")},
		},
		{
			name:     "negative read timeout",
			executor: exec,
			card:     card,
			opts:     []Option{WithReadTimeout(-time.Second)},
		},
		{
			name:     "negative write timeout",
			executor: exec,
			card:     card,
			opts:     []Option{WithWriteTimeout(-time.Second)},
		},
		{
			name:     "negative idle timeout",
			executor: exec,
			card:     card,
			opts:     []Option{WithIdleTimeout(-time.Second)},
		},
		{
			name:     "negative sse keepalive",
			executor: exec,
			card:     card,
			opts:     []Option{WithSSEKeepAlive(-time.Second)},
		},
		{
			name:     "empty rest prefix",
			executor: exec,
			card:     card,
			opts:     []Option{WithRESTPrefix("")},
		},
		{
			name:     "rest prefix without leading slash",
			executor: exec,
			card:     card,
			opts:     []Option{WithRESTPrefix("a2a")},
		},
		{
			name:     "rest prefix with trailing slash",
			executor: exec,
			card:     card,
			opts:     []Option{WithRESTPrefix("/a2a/")},
		},
		{
			name:     "rest prefix with query",
			executor: exec,
			card:     card,
			opts:     []Option{WithRESTPrefix("/a2a?x=1")},
		},
		{
			name:     "rest prefix with ServeMux wildcard",
			executor: exec,
			card:     card,
			opts:     []Option{WithRESTPrefix("/a2a/{tenant}")},
		},
		{
			name:     "rest prefix conflicts with well-known card",
			executor: exec,
			card:     card,
			opts:     []Option{WithRESTPrefix(a2asrv.WellKnownAgentCardPath)},
		},
		{
			name:     "jsonrpc path overlaps root REST /message:send",
			executor: exec,
			card:     card,
			opts:     []Option{WithJSONRPCPath("/message:send")},
		},
		{
			name:     "jsonrpc path overlaps root REST /message:stream",
			executor: exec,
			card:     card,
			opts:     []Option{WithJSONRPCPath("/message:stream")},
		},
		{
			name:     "jsonrpc path overlaps root REST /tasks",
			executor: exec,
			card:     card,
			opts:     []Option{WithJSONRPCPath("/tasks")},
		},
		{
			name:     "jsonrpc path overlaps root REST /tasks/{id}",
			executor: exec,
			card:     card,
			opts:     []Option{WithJSONRPCPath("/tasks/123")},
		},
		{
			name:     "jsonrpc path overlaps root REST /extendedAgentCard",
			executor: exec,
			card:     card,
			opts:     []Option{WithJSONRPCPath("/extendedAgentCard")},
		},
		{
			name:     "jsonrpc path overlaps custom REST prefix exact",
			executor: exec,
			card:     card,
			opts:     []Option{WithRESTPrefix("/a2a"), WithJSONRPCPath("/a2a")},
		},
		{
			name:     "jsonrpc path overlaps custom REST prefix subtree",
			executor: exec,
			card:     card,
			opts:     []Option{WithRESTPrefix("/a2a"), WithJSONRPCPath("/a2a/invoke")},
		},
		{
			name:     "both protocol bindings disabled",
			executor: exec,
			card:     card,
			opts:     []Option{WithJSONRPCEnabled(false), WithRESTEnabled(false)},
		},
		{
			name:     "empty cors allowed origins",
			executor: exec,
			card:     card,
			opts:     []Option{WithCORSAllowedOrigins()},
		},
		{
			name:     "blank cors allowed origin",
			executor: exec,
			card:     card,
			opts:     []Option{WithCORSAllowedOrigins("https://app.example.com", "   ")},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, err := New(tc.executor, tc.card, tc.opts...)
			if err == nil || srv != nil {
				t.Fatalf("expected error, got srv=%v err=%v", srv, err)
			}
		})
	}
}

func TestNewDefaultAndOptions(t *testing.T) {
	card := testCard("http://127.0.0.1:8080/invoke")
	exec := testutil.NewControlledExecutor()

	srv, err := New(
		exec,
		card,
		nil, // nil option should be ignored safely
		WithReadTimeout(15*time.Second),
		WithWriteTimeout(0),
		WithIdleTimeout(45*time.Second),
	)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	if srv.Handler() == nil {
		t.Fatal("Handler() must not be nil")
	}
	if srv.requestHandler == nil {
		t.Fatal("requestHandler must not be nil")
	}
	if srv.readTimeout != 15*time.Second {
		t.Fatalf("readTimeout = %v, want 15s", srv.readTimeout)
	}
	if srv.writeTimeout != 0 {
		t.Fatalf("writeTimeout = %v, want 0", srv.writeTimeout)
	}
	if srv.idleTimeout != 45*time.Second {
		t.Fatalf("idleTimeout = %v, want 45s", srv.idleTimeout)
	}
}

func TestAgentCardAndRouting(t *testing.T) {
	card := testCard("http://127.0.0.1:8080/custom/rpc")
	exec := testutil.NewControlledExecutor()
	exec.DirectReply = "hello"

	srv, err := New(exec, card, WithJSONRPCPath("/custom/rpc"))
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. Agent Card served at /.well-known/agent-card.json.
	resp, err := http.Get(ts.URL + a2asrv.WellKnownAgentCardPath)
	if err != nil {
		t.Fatalf("GET agent card: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET agent card status = %d, want 200", resp.StatusCode)
	}
	var gotCard a2a.AgentCard
	if err := json.NewDecoder(resp.Body).Decode(&gotCard); err != nil {
		t.Fatalf("decode agent card: %v", err)
	}
	if gotCard.Name != card.Name || gotCard.Version != card.Version {
		t.Fatalf("unexpected card: %+v", gotCard)
	}
	if len(gotCard.SupportedInterfaces) != 1 || gotCard.SupportedInterfaces[0].URL != card.SupportedInterfaces[0].URL {
		t.Fatalf("unexpected supported interfaces: %+v", gotCard.SupportedInterfaces)
	}

	// 2. Default /invoke should return 404 when overridden with /custom/rpc.
	respDefault, err := http.Post(ts.URL+"/invoke", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("POST /invoke: %v", err)
	}
	_ = respDefault.Body.Close()
	if respDefault.StatusCode != http.StatusNotFound {
		t.Fatalf("POST /invoke status = %d, want 404", respDefault.StatusCode)
	}

	// 3. Unknown path returns 404 with text/plain Content-Type (even after REST is mounted at "/").
	respUnknown, err := http.Get(ts.URL + "/does-not-exist")
	if err != nil {
		t.Fatalf("GET unknown: %v", err)
	}
	_ = respUnknown.Body.Close()
	if respUnknown.StatusCode != http.StatusNotFound {
		t.Fatalf("GET /does-not-exist status = %d, want 404", respUnknown.StatusCode)
	}
	if ct := respUnknown.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Fatalf("GET /does-not-exist Content-Type = %q, want text/plain*", ct)
	}

	// 4. Unknown JSON-RPC method returns JSON-RPC method-not-found error (-32601).
	rpcReq := `{"jsonrpc":"2.0","id":"1","method":"NonExistentMethod","params":{}}`
	respRPC, err := http.Post(ts.URL+"/custom/rpc", "application/json", strings.NewReader(rpcReq))
	if err != nil {
		t.Fatalf("POST /custom/rpc: %v", err)
	}
	defer func() { _ = respRPC.Body.Close() }()
	if respRPC.StatusCode != http.StatusOK {
		t.Fatalf("POST /custom/rpc status = %d, want 200", respRPC.StatusCode)
	}
	var rpcResp struct {
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(respRPC.Body).Decode(&rpcResp); err != nil {
		t.Fatalf("decode jsonrpc error: %v", err)
	}
	if rpcResp.Error == nil || rpcResp.Error.Code != -32601 {
		t.Fatalf("expected JSON-RPC -32601 error, got %+v", rpcResp.Error)
	}
}

func TestSSEKeepAliveOption(t *testing.T) {
	exec := testutil.NewControlledExecutor()
	srv, err := New(exec, testCard("http://127.0.0.1:8080/invoke"), WithSSEKeepAlive(25*time.Millisecond))
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	defer close(exec.Release)

	reqBody := `{"jsonrpc":"2.0","id":"1","method":"SendStreamingMessage","params":{"message":{"messageId":"m1","role":"ROLE_USER","parts":[{"text":"manual: chapter1"}]}}}`
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/invoke", strings.NewReader(reqBody))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("do streaming request: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	select {
	case <-exec.Started:
	case <-time.After(2 * time.Second):
		t.Fatal("executor did not start in time")
	}

	// Read lines from the SSE stream until we observe at least one keep-alive comment line.
	foundKeepAlive := false
	scanner := bufio.NewScanner(resp.Body)
	doneCh := make(chan bool, 1)
	go func() {
		for scanner.Scan() {
			line := scanner.Text()
			if strings.HasPrefix(line, ":") {
				doneCh <- true
				return
			}
		}
		doneCh <- false
	}()

	select {
	case foundKeepAlive = <-doneCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SSE keep-alive comment")
	}
	if !foundKeepAlive {
		t.Fatalf("expected SSE keep-alive comment, scanner err=%v", scanner.Err())
	}
}

func TestStartStopLifecycle(t *testing.T) {
	exec := testutil.NewControlledExecutor()
	exec.DirectReply = "ok"
	srv, err := New(exec, testCard("http://127.0.0.1:0/invoke"))
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}

	// Pick an open port cleanly, close probe listener, then Start on it.
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen probe: %v", err)
	}
	addr := probe.Addr().String()
	_ = probe.Close()

	startErrCh := make(chan error, 1)
	go func() {
		startErrCh <- srv.Start(addr)
	}()

	// Wait until server accepts HTTP requests.
	deadline := time.Now().Add(2 * time.Second)
	for {
		resp, err := http.Get("http://" + addr + a2asrv.WellKnownAgentCardPath)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("server did not start accepting requests in time")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Second Start while running must fail.
	if err := srv.Start(addr); !errors.Is(err, errServerAlreadyStarted) {
		t.Fatalf("second Start err = %v, want %v", err, errServerAlreadyStarted)
	}

	// Stop gracefully and verify Start returns nil.
	stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := srv.Stop(stopCtx); err != nil {
		t.Fatalf("Stop failed: %v", err)
	}
	// Idempotent second Stop.
	if err := srv.Stop(stopCtx); err != nil {
		t.Fatalf("second Stop failed: %v", err)
	}

	select {
	case err := <-startErrCh:
		if err != nil {
			t.Fatalf("Start returned error on graceful stop: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Start to return")
	}

	// Cannot restart a stopped server.
	if err := srv.Start(addr); !errors.Is(err, errServerAlreadyStopped) {
		t.Fatalf("Start after Stop err = %v, want %v", err, errServerAlreadyStopped)
	}
}

func TestStopWaitsForInFlightRequests(t *testing.T) {
	inHandler := make(chan struct{})
	releaseHandler := make(chan struct{})

	exec := testutil.NewControlledExecutor()
	srv, err := New(exec, testCard("http://127.0.0.1:0/invoke"))
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}

	// Wrap handler to hold an in-flight HTTP request deterministically.
	origHandler := srv.handler
	srv.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			close(inHandler)
			<-releaseHandler
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "done")
			return
		}
		origHandler.ServeHTTP(w, r)
	})

	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen probe: %v", err)
	}
	addr := probe.Addr().String()
	_ = probe.Close()

	startErrCh := make(chan error, 1)
	go func() {
		startErrCh <- srv.Start(addr)
	}()

	reqDone := make(chan int, 1)
	go func() {
		for {
			resp, err := http.Get("http://" + addr + "/slow")
			if err != nil {
				time.Sleep(10 * time.Millisecond)
				continue
			}
			_ = resp.Body.Close()
			reqDone <- resp.StatusCode
			return
		}
	}()

	select {
	case <-inHandler:
	case <-time.After(2 * time.Second):
		t.Fatal("slow request did not reach handler")
	}

	// Short Stop deadline while request is still blocked must time out.
	shortCtx, shortCancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer shortCancel()
	if err := srv.Stop(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded during blocked request, got %v", err)
	}

	// Release in-flight request; subsequent Stop completes cleanly and request gets 200.
	close(releaseHandler)
	if status := <-reqDone; status != http.StatusOK {
		t.Fatalf("slow request status = %d, want 200", status)
	}

	stopCtx, stopCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer stopCancel()
	if err := srv.Stop(stopCtx); err != nil {
		t.Fatalf("final Stop failed: %v", err)
	}
	if err := <-startErrCh; err != nil {
		t.Fatalf("Start returned error: %v", err)
	}
}

func TestStopBeforeStartAndInvalidStart(t *testing.T) {
	exec := testutil.NewControlledExecutor()
	srv, err := New(exec, testCard("http://127.0.0.1:0/invoke"))
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}

	if err := srv.Start("   "); err == nil {
		t.Fatal("expected error for empty address")
	}
	var nilCtx context.Context
	if err := srv.Stop(nilCtx); err != nil {
		t.Fatalf("Stop before Start should succeed, got %v", err)
	}
	if err := srv.Start("127.0.0.1:0"); !errors.Is(err, errServerAlreadyStopped) {
		t.Fatalf("Start after Stop err = %v, want %v", err, errServerAlreadyStopped)
	}
}

func TestSingleProtocolBindings(t *testing.T) {
	t.Run("JSON-RPC only disables REST routes", func(t *testing.T) {
		exec := testutil.NewControlledExecutor()
		exec.DirectReply = "rpc-only"

		srv, err := New(
			exec,
			testCard("http://127.0.0.1:8080/message:send"),
			WithRESTEnabled(false),
			WithRESTPrefix(""),               // ignored when REST is disabled
			WithJSONRPCPath("/message:send"), // allowed when REST is disabled
		)
		if err != nil {
			t.Fatalf("New failed: %v", err)
		}

		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		// Agent Card still works.
		cardResp, err := http.Get(ts.URL + a2asrv.WellKnownAgentCardPath)
		if err != nil {
			t.Fatalf("GET agent card: %v", err)
		}
		_ = cardResp.Body.Close()
		if cardResp.StatusCode != http.StatusOK {
			t.Fatalf("GET agent card status = %d, want 200", cardResp.StatusCode)
		}

		// JSON-RPC works on /message:send (even though that path would overlap REST).
		rpcReq := `{"jsonrpc":"2.0","id":"1","method":"SendMessage","params":{"message":{"messageId":"m1","role":"ROLE_USER","parts":[{"text":"hi"}]}}}`
		rpcResp, err := http.Post(ts.URL+"/message:send", "application/json", strings.NewReader(rpcReq))
		if err != nil {
			t.Fatalf("POST JSON-RPC: %v", err)
		}
		defer func() { _ = rpcResp.Body.Close() }()
		if rpcResp.StatusCode != http.StatusOK {
			t.Fatalf("POST JSON-RPC status = %d, want 200", rpcResp.StatusCode)
		}
		var rpcOut map[string]any
		if err := json.NewDecoder(rpcResp.Body).Decode(&rpcOut); err != nil {
			t.Fatalf("decode JSON-RPC response: %v", err)
		}
		if _, ok := rpcOut["result"]; !ok {
			t.Fatalf("expected JSON-RPC result, got %v", rpcOut)
		}

		// REST endpoints must not be mounted (404).
		restTasksResp, err := http.Get(ts.URL + "/tasks/t1")
		if err != nil {
			t.Fatalf("GET /tasks/t1: %v", err)
		}
		_ = restTasksResp.Body.Close()
		if restTasksResp.StatusCode != http.StatusNotFound {
			t.Fatalf("GET /tasks/t1 status = %d, want 404", restTasksResp.StatusCode)
		}

		restStreamResp, err := http.Post(ts.URL+"/message:stream", "application/json", strings.NewReader(`{}`))
		if err != nil {
			t.Fatalf("POST /message:stream: %v", err)
		}
		_ = restStreamResp.Body.Close()
		if restStreamResp.StatusCode != http.StatusNotFound {
			t.Fatalf("POST /message:stream status = %d, want 404", restStreamResp.StatusCode)
		}
	})

	t.Run("REST only disables JSON-RPC route", func(t *testing.T) {
		exec := testutil.NewControlledExecutor()
		exec.DirectReply = "rest-only"

		restOnlyCard := &a2a.AgentCard{
			Name:               "manual-translator",
			Description:        "REST-only test agent",
			Version:            "1.0.0",
			DefaultInputModes:  []string{"text/plain"},
			DefaultOutputModes: []string{"text/plain"},
			Capabilities:       a2a.AgentCapabilities{Streaming: true},
			SupportedInterfaces: []*a2a.AgentInterface{
				a2a.NewAgentInterface("http://127.0.0.1:8080/invoke", a2a.TransportProtocolHTTPJSON),
			},
		}

		srv, err := New(
			exec,
			restOnlyCard,
			WithJSONRPCEnabled(false),
			WithJSONRPCPath(""),       // ignored when JSON-RPC is disabled
			WithRESTPrefix("/invoke"), // allowed when JSON-RPC is disabled
		)
		if err != nil {
			t.Fatalf("New failed: %v", err)
		}

		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		// Default JSON-RPC path /invoke (POST /invoke) is NOT handled by JSON-RPC.
		rpcResp, err := http.Post(ts.URL+"/invoke", "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":"1","method":"SendMessage"}`))
		if err != nil {
			t.Fatalf("POST /invoke: %v", err)
		}
		_ = rpcResp.Body.Close()
		if rpcResp.StatusCode != http.StatusNotFound {
			t.Fatalf("POST /invoke status = %d, want 404", rpcResp.StatusCode)
		}

		// REST route under /invoke prefix works.
		restBody := `{"message":{"messageId":"m1","role":"ROLE_USER","parts":[{"text":"hi"}]}}`
		restResp, err := http.Post(ts.URL+"/invoke/message:send", "application/json", strings.NewReader(restBody))
		if err != nil {
			t.Fatalf("POST /invoke/message:send: %v", err)
		}
		defer func() { _ = restResp.Body.Close() }()
		if restResp.StatusCode != http.StatusOK {
			t.Fatalf("POST /invoke/message:send status = %d, want 200", restResp.StatusCode)
		}
		var restOut map[string]any
		if err := json.NewDecoder(restResp.Body).Decode(&restOut); err != nil {
			t.Fatalf("decode REST response: %v", err)
		}
		if _, ok := restOut["message"]; !ok {
			t.Fatalf("expected message field in REST StreamResponse, got %v", restOut)
		}
	})
}

func TestCORSOptions(t *testing.T) {
	t.Run("non-CORS and denied OPTIONS pass through", func(t *testing.T) {
		cfg := corsOptions{
			enabled:        true,
			useAllowlist:   true,
			allowedOrigins: []string{"https://app.example.com"},
		}
		for _, tc := range []struct {
			name   string
			origin string
		}{
			{name: "missing origin"},
			{name: "denied origin", origin: "https://evil.example.com"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				called := false
				next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					called = true
					w.WriteHeader(http.StatusTeapot)
				})
				req := httptest.NewRequest(http.MethodOptions, "/invoke", nil)
				if tc.origin != "" {
					req.Header.Set("Origin", tc.origin)
				}
				rec := httptest.NewRecorder()

				wrapCORS(next, cfg).ServeHTTP(rec, req)

				if !called {
					t.Fatal("OPTIONS request did not reach wrapped handler")
				}
				if rec.Code != http.StatusTeapot {
					t.Fatalf("status = %d, want %d", rec.Code, http.StatusTeapot)
				}
				if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
					t.Fatalf("unexpected Allow-Origin %q", got)
				}
			})
		}
	})

	t.Run("disabled by default on JSON-RPC and REST", func(t *testing.T) {
		exec := testutil.NewControlledExecutor()
		exec.DirectReply = "ok"

		srv, err := New(exec, testCard("http://127.0.0.1:8080/invoke"))
		if err != nil {
			t.Fatalf("New failed: %v", err)
		}
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/invoke", strings.NewReader(`{"jsonrpc":"2.0","id":"1","method":"SendMessage","params":{"message":{"messageId":"m1","role":"ROLE_USER","parts":[{"text":"hi"}]}}}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "https://app.example.com")
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("POST /invoke: %v", err)
		}
		_ = resp.Body.Close()
		if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "" {
			t.Fatalf("expected no CORS header by default on JSON-RPC, got %q", got)
		}

		restReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/message:send", strings.NewReader(`{"message":{"messageId":"m1","role":"ROLE_USER","parts":[{"text":"hi"}]}}`))
		restReq.Header.Set("Content-Type", "application/json")
		restReq.Header.Set("Origin", "https://app.example.com")
		restResp, err := ts.Client().Do(restReq)
		if err != nil {
			t.Fatalf("POST /message:send: %v", err)
		}
		_ = restResp.Body.Close()
		if got := restResp.Header.Get("Access-Control-Allow-Origin"); got != "" {
			t.Fatalf("expected no CORS header by default on REST, got %q", got)
		}

		// Agent Card still has official CORS by default.
		cardReq, _ := http.NewRequest(http.MethodOptions, ts.URL+a2asrv.WellKnownAgentCardPath, nil)
		cardReq.Header.Set("Origin", "https://app.example.com")
		cardResp, err := ts.Client().Do(cardReq)
		if err != nil {
			t.Fatalf("OPTIONS agent card: %v", err)
		}
		_ = cardResp.Body.Close()
		if got := cardResp.Header.Get("Access-Control-Allow-Origin"); got != "https://app.example.com" {
			t.Fatalf("agent card CORS origin = %q, want %q", got, "https://app.example.com")
		}
	})

	t.Run("WithCORSEnabled(true) enables wildcard CORS and OPTIONS preflight", func(t *testing.T) {
		exec := testutil.NewControlledExecutor()
		exec.DirectReply = "cors-ok"

		srv, err := New(
			exec,
			testCard("http://127.0.0.1:8080/invoke"),
			WithCORSEnabled(true),
			WithRESTPrefix("/a2a"),
		)
		if err != nil {
			t.Fatalf("New failed: %v", err)
		}
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		for _, path := range []string{"/invoke", "/a2a/message:send"} {
			preReq, _ := http.NewRequest(http.MethodOptions, ts.URL+path, nil)
			preReq.Header.Set("Origin", "https://browser.example.com")
			preResp, err := ts.Client().Do(preReq)
			if err != nil {
				t.Fatalf("OPTIONS %s: %v", path, err)
			}
			_ = preResp.Body.Close()
			if preResp.StatusCode != http.StatusNoContent {
				t.Fatalf("OPTIONS %s status = %d, want 204", path, preResp.StatusCode)
			}
			if got := preResp.Header.Get("Access-Control-Allow-Origin"); got != "*" {
				t.Fatalf("OPTIONS %s Allow-Origin = %q, want *", path, got)
			}
			if got := preResp.Header.Get("Access-Control-Allow-Credentials"); got != "" {
				t.Fatalf("OPTIONS %s must not set Allow-Credentials with wildcard origin, got %q", path, got)
			}
			if got := preResp.Header.Get("Access-Control-Allow-Headers"); !strings.Contains(got, "A2A-Version") {
				t.Fatalf("OPTIONS %s Allow-Headers = %q, expected A2A-Version", path, got)
			}
		}

		// POST over JSON-RPC and REST SSE both receive Access-Control-Allow-Origin: *.
		rpcReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/invoke", strings.NewReader(`{"jsonrpc":"2.0","id":"1","method":"SendMessage","params":{"message":{"messageId":"m1","role":"ROLE_USER","parts":[{"text":"hi"}]}}}`))
		rpcReq.Header.Set("Content-Type", "application/json")
		rpcReq.Header.Set("Origin", "https://browser.example.com")
		rpcResp, err := ts.Client().Do(rpcReq)
		if err != nil {
			t.Fatalf("POST /invoke: %v", err)
		}
		_ = rpcResp.Body.Close()
		if rpcResp.StatusCode != http.StatusOK || rpcResp.Header.Get("Access-Control-Allow-Origin") != "*" {
			t.Fatalf("POST /invoke status=%d origin=%q", rpcResp.StatusCode, rpcResp.Header.Get("Access-Control-Allow-Origin"))
		}

		close(exec.Release)
		sseReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/a2a/message:stream", strings.NewReader(`{"message":{"messageId":"m2","role":"ROLE_USER","parts":[{"text":"manual: ch1"}]}}`))
		sseReq.Header.Set("Content-Type", "application/json")
		sseReq.Header.Set("Origin", "https://browser.example.com")
		sseResp, err := ts.Client().Do(sseReq)
		if err != nil {
			t.Fatalf("POST /a2a/message:stream: %v", err)
		}
		_ = sseResp.Body.Close()
		if sseResp.StatusCode != http.StatusOK || sseResp.Header.Get("Access-Control-Allow-Origin") != "*" {
			t.Fatalf("POST /a2a/message:stream status=%d origin=%q", sseResp.StatusCode, sseResp.Header.Get("Access-Control-Allow-Origin"))
		}
	})

	t.Run("WithCORSAllowedOrigins restricts origins and sets credentials + Vary", func(t *testing.T) {
		exec := testutil.NewControlledExecutor()
		exec.DirectReply = "allowlist-ok"

		srv, err := New(
			exec,
			testCard("http://127.0.0.1:8080/invoke"),
			WithCORSAllowedOrigins("https://app.example.com"),
		)
		if err != nil {
			t.Fatalf("New failed: %v", err)
		}
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		// Allowed origin.
		allowedPre, _ := http.NewRequest(http.MethodOptions, ts.URL+"/invoke", nil)
		allowedPre.Header.Set("Origin", "https://app.example.com")
		allowedResp, err := ts.Client().Do(allowedPre)
		if err != nil {
			t.Fatalf("allowed OPTIONS: %v", err)
		}
		_ = allowedResp.Body.Close()
		if allowedResp.StatusCode != http.StatusNoContent {
			t.Fatalf("allowed OPTIONS status = %d, want 204", allowedResp.StatusCode)
		}
		if got := allowedResp.Header.Get("Access-Control-Allow-Origin"); got != "https://app.example.com" {
			t.Fatalf("Allow-Origin = %q, want https://app.example.com", got)
		}
		if got := allowedResp.Header.Get("Access-Control-Allow-Credentials"); got != "true" {
			t.Fatalf("Allow-Credentials = %q, want true", got)
		}
		if got := allowedResp.Header.Get("Vary"); got != "Origin" {
			t.Fatalf("Vary = %q, want Origin", got)
		}

		// Disallowed origin must not receive Allow-Origin or Allow-Credentials.
		deniedReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/message:send", strings.NewReader(`{"message":{"messageId":"m1","role":"ROLE_USER","parts":[{"text":"hi"}]}}`))
		deniedReq.Header.Set("Content-Type", "application/json")
		deniedReq.Header.Set("Origin", "https://evil.example.com")
		deniedResp, err := ts.Client().Do(deniedReq)
		if err != nil {
			t.Fatalf("denied POST: %v", err)
		}
		_ = deniedResp.Body.Close()
		if got := deniedResp.Header.Get("Access-Control-Allow-Origin"); got != "" {
			t.Fatalf("disallowed origin unexpectedly received Allow-Origin=%q", got)
		}
		if got := deniedResp.Header.Get("Vary"); got != "Origin" {
			t.Fatalf("Vary = %q, want Origin", got)
		}
	})
}
