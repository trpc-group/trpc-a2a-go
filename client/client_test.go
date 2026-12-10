// Tencent is pleased to support the open source community by making trpc-a2a-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-a2a-go is licensed under the Apache License Version 2.0.

package client

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-a2a-go/v2/internal/jsonrpc"
	"trpc.group/trpc-go/trpc-a2a-go/v2/protocol"
	"trpc.group/trpc-go/trpc-a2a-go/v2/server"
	"trpc.group/trpc-go/trpc-a2a-go/v2/taskmanager/stateless"
)

// TestA2AClient_ResubscribeTask tests the ResubscribeTask client method for SSE.
func TestA2AClient_ResubscribeTask(t *testing.T) {
	taskID := protocol.GenerateTaskID()
	params := protocol.TaskIDParams{
		RPCID: taskID,
		ID:    taskID,
	}
	paramsBytes, err := json.Marshal(params)
	require.NoError(t, err)

	expectedRequest := &jsonrpc.Request{
		Message: jsonrpc.Message{JSONRPC: "2.0", ID: taskID},
		Method:  protocol.MethodTasksResubscribe,
		Params:  json.RawMessage(paramsBytes),
	}

	t.Run("ResubscribeTask Success", func(t *testing.T) {
		// Prepare mock SSE stream data.
		sseEvent1Data, _ := json.Marshal(protocol.StreamResponse{
			Result: &protocol.TaskStatusUpdateEvent{
				TaskID: taskID,
				Status: protocol.TaskStatus{State: protocol.TaskStateWorking},
				Final:  false,
			},
		})
		sseEvent2Data, _ := json.Marshal(protocol.StreamResponse{
			Result: &protocol.TaskArtifactUpdateEvent{
				TaskID:   taskID,
				Artifact: protocol.Artifact{ArtifactID: "0", Parts: []*protocol.Part{protocol.NewTextPart("SSE data")}},
			},
		})
		sseEvent3Data, _ := json.Marshal(protocol.StreamResponse{
			Result: &protocol.TaskStatusUpdateEvent{
				TaskID: taskID,
				Status: protocol.TaskStatus{State: protocol.TaskStateCompleted},
				Final:  true,
			},
		})

		// Format the mock SSE stream string.
		sseStream := fmt.Sprintf("event: statusUpdate\ndata: %s\n\n"+
			"event: artifactUpdate\ndata: %s\n\n"+
			"event: statusUpdate\ndata: %s\n\n",
			string(sseEvent1Data), string(sseEvent2Data), string(sseEvent3Data))

		// Define required SSE headers.
		sseHeaders := map[string]string{
			"Content-Type":  "text/event-stream",
			"Cache-Control": "no-cache",
			"Connection":    "keep-alive",
		}

		mockHandler := createMockServerHandler(
			t,
			protocol.MethodTasksResubscribe,
			expectedRequest,
			sseStream,
			http.StatusOK,
			sseHeaders,
		)
		server := httptest.NewServer(mockHandler)
		defer server.Close()

		client, err := NewA2AClient(server.URL)
		require.NoError(t, err)

		// Call the client method.
		eventChan, err := client.ResubscribeTask(context.Background(), params)

		// Assertions for successful stream initiation.
		require.NoError(t, err, "ResubscribeTask should not return an error on success")
		require.NotNil(t, eventChan, "Event channel should not be nil")

		// Read events from channel with timeout.
		var receivedEvents []protocol.StreamResponse
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
	loop:
		for {
			select {
			case event, ok := <-eventChan:
				if !ok {
					break loop // Channel closed, exit loop.
				}
				receivedEvents = append(receivedEvents, event)
			case <-ctx.Done():
				t.Fatal("Timeout waiting for events from StreamTask channel")
			}
		}

		// Assert the content and order of received events.
		require.Len(t, receivedEvents, 3, "Should receive exactly 3 events")
		assert.NotNil(t, receivedEvents[0].GetStatusUpdate(), "First event should be StatusUpdate")
		assert.NotNil(t, receivedEvents[1].GetArtifactUpdate(), "Second event should be ArtifactUpdate")
		assert.NotNil(t, receivedEvents[2].GetStatusUpdate(), "Third event should be StatusUpdate")
		assert.Equal(t, protocol.TaskStateWorking,
			receivedEvents[0].GetStatusUpdate().Status.State, "First event state mismatch")
		assert.False(t, receivedEvents[0].GetStatusUpdate().IsFinal(), "First event should not be final")
		assert.False(t, receivedEvents[1].GetArtifactUpdate().IsFinal(), "Second event should not be final")
		assert.Equal(t, protocol.TaskStateCompleted,
			receivedEvents[2].GetStatusUpdate().Status.State, "Third event state mismatch")
		assert.True(t, receivedEvents[2].GetStatusUpdate().IsFinal(), "Last event should be final")
	})

	t.Run("ResubscribeTask HTTP Error", func(t *testing.T) {
		// Prepare mock server HTTP error response.
		mockHandler := createMockServerHandler(
			t, protocol.MethodTasksResubscribe, expectedRequest, "Not Found", http.StatusNotFound, nil,
		)
		server := httptest.NewServer(mockHandler)
		defer server.Close()

		client, err := NewA2AClient(server.URL)
		require.NoError(t, err)

		// Call the client method.
		eventChan, err := client.ResubscribeTask(context.Background(), params)

		// Assertions.
		require.Error(t, err, "ResubscribeTask should return an error on HTTP error")
		assert.Nil(t, eventChan, "Event channel should be nil on error")
		assert.Contains(t, err.Error(), "unexpected http status 404")
	})

	t.Run("ResubscribeTask Non-SSE Response", func(t *testing.T) {
		// Prepare mock server response without proper SSE headers.
		mockHandler := createMockServerHandler(
			t, protocol.MethodTasksResubscribe, expectedRequest, "Not an SSE response", http.StatusOK, nil,
		)
		server := httptest.NewServer(mockHandler)
		defer server.Close()

		client, err := NewA2AClient(server.URL)
		require.NoError(t, err)

		// Call the client method.
		eventChan, err := client.ResubscribeTask(context.Background(), params)

		// Assertions.
		require.Error(t, err, "ResubscribeTask should return an error for non-SSE response")
		assert.Nil(t, eventChan, "Event channel should be nil on error")
		assert.Contains(t, err.Error(), "did not respond with Content-Type 'text/event-stream'")
	})
}

// TestA2AClient_GetTasks tests the GetTasks client method covering success and error scenarios.
func TestA2AClient_GetTasks(t *testing.T) {
	taskID := "client-get-task-1"
	params := protocol.TaskQueryParams{
		RPCID: taskID,
		ID:    taskID,
	}
	paramsBytes, err := json.Marshal(params)
	require.NoError(t, err)

	expectedRequest := &jsonrpc.Request{
		Message: jsonrpc.Message{JSONRPC: "2.0", ID: taskID},
		Method:  "GetTask",
		Params:  paramsBytes,
	}

	t.Run("GetTasks Success", func(t *testing.T) {
		// Prepare mock server response
		respTask := protocol.Task{
			ID:     taskID,
			Status: protocol.TaskStatus{State: protocol.TaskStateCompleted},
			Artifacts: []protocol.Artifact{
				{
					Name:  stringPtr("test-artifact"),
					Parts: []*protocol.Part{protocol.NewTextPart("Test result")},
				},
			},
		}
		respResultBytes, err := json.Marshal(respTask)
		require.NoError(t, err)
		respBody := fmt.Sprintf(`{"jsonrpc":"2.0","id":"%s","result":%s}`, taskID, string(respResultBytes))

		mockHandler := createMockServerHandler(
			t,
			"GetTask",
			expectedRequest,
			respBody,
			http.StatusOK,
			nil,
		)
		server := httptest.NewServer(mockHandler)
		defer server.Close()

		client, err := NewA2AClient(server.URL)
		require.NoError(t, err)

		// Call the client method
		result, err := client.GetTasks(context.Background(), params)

		// Assertions
		require.NoError(t, err, "GetTasks should not return an error on success")
		require.NotNil(t, result, "Result should not be nil on success")

		assert.Equal(t, taskID, result.ID)
		assert.Equal(t, protocol.TaskStateCompleted, result.Status.State)
		assert.Len(t, result.Artifacts, 1)
		assert.Equal(t, "test-artifact", *result.Artifacts[0].Name)
	})

	t.Run("GetTasks JSON-RPC Error", func(t *testing.T) {
		// Prepare mock server error response
		errorResp := fmt.Sprintf(`{
			"jsonrpc":"2.0",
			"id":"%s",
			"error":{
				"code":-32001,
				"message":"Task not found",
				"data":"The requested task ID does not exist"
			}
		}`, taskID)

		mockHandler := createMockServerHandler(
			t,
			"GetTask",
			expectedRequest,
			errorResp,
			http.StatusOK,
			nil,
		)
		server := httptest.NewServer(mockHandler)
		defer server.Close()

		client, err := NewA2AClient(server.URL)
		require.NoError(t, err)

		// Call the client method
		result, err := client.GetTasks(context.Background(), params)

		// Assertions
		require.Error(t, err, "GetTasks should return an error on JSON-RPC error")
		assert.Nil(t, result, "Result should be nil on error")
		assert.Contains(t, err.Error(), "Task not found")
	})
}

// TestA2AClient_CancelTasks tests the CancelTasks client method.
func TestA2AClient_CancelTasks(t *testing.T) {
	taskID := "client-cancel-task-1"
	params := protocol.TaskIDParams{
		RPCID: taskID,
		ID:    taskID,
	}
	paramsBytes, err := json.Marshal(params)
	require.NoError(t, err)

	expectedRequest := &jsonrpc.Request{
		Message: jsonrpc.Message{JSONRPC: "2.0", ID: taskID},
		Method:  "CancelTask",
		Params:  paramsBytes,
	}

	t.Run("CancelTasks Success", func(t *testing.T) {
		// Prepare mock server response
		respTask := protocol.Task{
			ID:     taskID,
			Status: protocol.TaskStatus{State: protocol.TaskStateCanceled},
		}
		respResultBytes, err := json.Marshal(respTask)
		require.NoError(t, err)
		respBody := fmt.Sprintf(`{"jsonrpc":"2.0","id":"%s","result":%s}`, taskID, string(respResultBytes))

		mockHandler := createMockServerHandler(
			t,
			"CancelTask",
			expectedRequest,
			respBody,
			http.StatusOK,
			nil,
		)
		server := httptest.NewServer(mockHandler)
		defer server.Close()

		client, err := NewA2AClient(server.URL)
		require.NoError(t, err)

		// Call the client method
		result, err := client.CancelTasks(context.Background(), params)

		// Assertions
		require.NoError(t, err, "CancelTasks should not return an error on success")
		require.NotNil(t, result, "Result should not be nil on success")

		assert.Equal(t, taskID, result.ID)
		assert.Equal(t, protocol.TaskStateCanceled, result.Status.State)
	})

	t.Run("CancelTasks Non-Existent Task", func(t *testing.T) {
		// Prepare mock server error response
		errorResp := fmt.Sprintf(`{
			"jsonrpc":"2.0",
			"id":"%s",
			"error":{
				"code":-32001,
				"message":"Task not found",
				"data":"Cannot cancel non-existent task"
			}
		}`, taskID)

		mockHandler := createMockServerHandler(
			t,
			"CancelTask",
			expectedRequest,
			errorResp,
			http.StatusOK,
			nil,
		)
		server := httptest.NewServer(mockHandler)
		defer server.Close()

		client, err := NewA2AClient(server.URL)
		require.NoError(t, err)

		// Call the client method
		result, err := client.CancelTasks(context.Background(), params)

		// Assertions
		require.Error(t, err, "CancelTasks should return an error for non-existent task")
		assert.Nil(t, result, "Result should be nil on error")
		assert.Contains(t, err.Error(), "Task not found")
	})
}

// TestA2AClient_SetPushNotification tests the SetPushNotification client method.
func TestA2AClient_SetPushNotification(t *testing.T) {
	taskID := "client-push-task-1"
	params := protocol.TaskPushNotificationConfig{
		RPCID:  taskID,
		TaskID: taskID,
		URL:    "https://example.com/webhook",
		Token:  "test-token",
	}
	paramsBytes, err := json.Marshal(params)
	require.NoError(t, err)

	expectedRequest := &jsonrpc.Request{
		Message: jsonrpc.Message{JSONRPC: "2.0", ID: taskID},
		Method:  "CreateTaskPushNotificationConfig",
		Params:  paramsBytes,
	}

	t.Run("SetPushNotification Success", func(t *testing.T) {
		// Prepare mock server response
		respConfig := protocol.TaskPushNotificationConfig{
			TaskID: taskID,
			URL:    "https://example.com/webhook",
		}
		respResultBytes, err := json.Marshal(respConfig)
		require.NoError(t, err)
		respBody := fmt.Sprintf(`{"jsonrpc":"2.0","id":"%s","result":%s}`, taskID, string(respResultBytes))

		mockHandler := createMockServerHandler(
			t,
			"CreateTaskPushNotificationConfig",
			expectedRequest,
			respBody,
			http.StatusOK,
			nil,
		)
		server := httptest.NewServer(mockHandler)
		defer server.Close()

		client, err := NewA2AClient(server.URL)
		require.NoError(t, err)

		// Call the client method
		result, err := client.SetPushNotification(context.Background(), params)

		// Assertions
		require.NoError(t, err, "SetPushNotification should not return an error on success")
		require.NotNil(t, result, "Result should not be nil on success")

		assert.Equal(t, taskID, result.TaskID)
		assert.Equal(t, "https://example.com/webhook", result.URL)
	})

	t.Run("SetPushNotification Invalid URL", func(t *testing.T) {
		// Prepare mock server error response
		errorResp := fmt.Sprintf(`{
			"jsonrpc":"2.0",
			"id":"%s",
			"error":{
				"code":-32602,
				"message":"Invalid params",
				"data":"Invalid webhook URL"
			}
		}`, taskID)

		mockHandler := createMockServerHandler(
			t,
			"CreateTaskPushNotificationConfig",
			expectedRequest,
			errorResp,
			http.StatusOK,
			nil,
		)
		server := httptest.NewServer(mockHandler)
		defer server.Close()

		client, err := NewA2AClient(server.URL)
		require.NoError(t, err)

		// Call the client method
		result, err := client.SetPushNotification(context.Background(), params)

		// Assertions
		require.Error(t, err, "SetPushNotification should return an error for invalid URL")
		assert.Nil(t, result, "Result should be nil on error")
		assert.Contains(t, err.Error(), "Invalid params")
	})
}

// TestA2AClient_GetPushNotification tests the GetPushNotification client method.
func TestA2AClient_GetPushNotification(t *testing.T) {
	taskID := "client-push-get-1"
	params := protocol.GetTaskPushNotificationConfigParams{
		RPCID:  taskID,
		TaskID: taskID,
		ID:     "cfg-1",
	}
	paramsBytes, err := json.Marshal(params)
	require.NoError(t, err)

	expectedRequest := &jsonrpc.Request{
		Message: jsonrpc.Message{JSONRPC: "2.0", ID: taskID},
		Method:  "GetTaskPushNotificationConfig",
		Params:  paramsBytes,
	}

	t.Run("GetPushNotification Success", func(t *testing.T) {
		respConfig := protocol.TaskPushNotificationConfig{
			TaskID: taskID,
			URL:    "https://example.com/webhook",
			Token:  "test-token",
		}
		respResultBytes, err := json.Marshal(respConfig)
		require.NoError(t, err)
		respBody := fmt.Sprintf(`{"jsonrpc":"2.0","id":"%s","result":%s}`, taskID, string(respResultBytes))

		mockHandler := createMockServerHandler(
			t,
			"GetTaskPushNotificationConfig",
			expectedRequest,
			respBody,
			http.StatusOK,
			nil,
		)
		server := httptest.NewServer(mockHandler)
		defer server.Close()

		client, err := NewA2AClient(server.URL)
		require.NoError(t, err)

		// Call the client method
		result, err := client.GetPushNotification(context.Background(), params)

		// Assertions
		require.NoError(t, err, "GetPushNotification should not return an error on success")
		require.NotNil(t, result, "Result should not be nil on success")

		assert.Equal(t, taskID, result.TaskID)
		assert.Equal(t, "https://example.com/webhook", result.URL)
		assert.Equal(t, "test-token", result.Token)
	})

	t.Run("GetPushNotification Not Found", func(t *testing.T) {
		// Prepare mock server error response
		errorResp := fmt.Sprintf(`{
			"jsonrpc":"2.0",
			"id":"%s",
			"error":{
				"code":-32001,
				"message":"Not found",
				"data":"No push notification configuration found for task"
			}
		}`, taskID)

		mockHandler := createMockServerHandler(
			t,
			"GetTaskPushNotificationConfig",
			expectedRequest,
			errorResp,
			http.StatusOK,
			nil,
		)
		server := httptest.NewServer(mockHandler)
		defer server.Close()

		client, err := NewA2AClient(server.URL)
		require.NoError(t, err)

		// Call the client method
		result, err := client.GetPushNotification(context.Background(), params)

		// Assertions
		require.Error(t, err, "GetPushNotification should return an error for not found")
		assert.Nil(t, result, "Result should be nil on error")
		assert.Contains(t, err.Error(), "Not found")
	})
}

// Helper function to get string pointer for tests
func stringPtr(s string) *string {
	return &s
}

// createMockServerHandler provides a configurable mock HTTP handler for testing
// client interactions. It verifies the incoming request method, headers, and
// body (if expectedReqBody is provided) before sending a configured response.
func createMockServerHandler(
	t *testing.T,
	expectedMethod string,
	expectedReqBody *jsonrpc.Request,
	responseBody string,
	statusCode int,
	responseHeaders map[string]string,
) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		// Check method and content type header.
		assert.Equal(t, http.MethodPost, r.Method, "MockHandler: Expected POST method")
		assert.Equal(t, "application/json; charset=utf-8",
			r.Header.Get("Content-Type"), "MockHandler: Content-Type header mismatch")

		// Read request body.
		bodyBytes, err := io.ReadAll(r.Body)
		require.NoError(t, err, "MockHandler: Failed to read request body")

		// Verify request body if expectedReqBody is provided.
		if expectedReqBody != nil {
			var receivedReq jsonrpc.Request
			err = json.Unmarshal(bodyBytes, &receivedReq)
			require.NoError(t, err, "MockHandler: Failed to unmarshal request body. Body: %s", string(bodyBytes))

			assert.Equal(t, expectedReqBody.JSONRPC, receivedReq.JSONRPC,
				"MockHandler: Request JSONRPC version mismatch")
			assert.Equal(t, expectedReqBody.ID, receivedReq.ID, "MockHandler: Request ID mismatch")
			assert.Equal(t, expectedMethod, receivedReq.Method, "MockHandler: Request method mismatch")
			assert.JSONEq(t, string(expectedReqBody.Params), string(receivedReq.Params),
				"MockHandler: Request params mismatch")
		}

		// Set response headers.
		if responseHeaders != nil {
			for k, v := range responseHeaders {
				w.Header().Set(k, v)
			}
		} else {
			// Default to JSON response header if none provided.
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
		}

		// Write status code and response body.
		w.WriteHeader(statusCode)
		_, err = w.Write([]byte(responseBody))
		assert.NoError(t, err, "MockHandler: Failed to write response body")
	}
}

func TestA2AClient_JSONRPCUsesExactEndpointURL(t *testing.T) {
	tests := []struct {
		name     string
		endpoint string
	}{
		{name: "without trailing slash", endpoint: "https://agent.example.com/a2a/v1?token=secret"},
		{name: "with trailing slash", endpoint: "https://agent.example.com/a2a/v1/?token=secret"},
		{name: "with escaped path", endpoint: "https://agent.example.com/a2a%2Fv1?token=secret"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotURLs []string
			handler := &mockHTTPReqHandler{handleFunc: func(
				_ context.Context,
				_ *http.Client,
				req *http.Request,
			) (*http.Response, error) {
				gotURLs = append(gotURLs, req.URL.String())
				resp := &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       http.NoBody,
				}
				if req.Header.Get("Accept") == protocol.MediaTypeEventStream {
					resp.Header.Set("Content-Type", protocol.MediaTypeEventStream)
					return resp, nil
				}
				resp.Header.Set("Content-Type", protocol.MediaTypeJSON)
				resp.Body = io.NopCloser(strings.NewReader(
					`{"jsonrpc":"2.0","id":"request-1","result":{}}`,
				))
				return resp, nil
			}}

			client, err := NewA2AClient(tt.endpoint, WithHTTPReqHandler(handler))
			require.NoError(t, err)

			_, err = client.doRequest(
				context.Background(), jsonrpc.NewRequest(protocol.MethodTasksGet, "request-1"), nil,
			)
			require.NoError(t, err)

			streamResp, err := client.sendA2AStreamRequest(
				context.Background(), "request-2", protocol.MethodMessageStream, []byte(`{}`), nil,
			)
			require.NoError(t, err)
			require.NoError(t, streamResp.Body.Close())

			assert.Equal(t, []string{tt.endpoint, tt.endpoint}, gotURLs)
		})
	}
}

func TestA2AClient_JSONRPCUsesAdvertisedSubpathEndpoint(t *testing.T) {
	const basePath = "/api/v1/agent"
	testServer := httptest.NewUnstartedServer(nil)
	t.Cleanup(testServer.Close)
	endpoint := "http://" + testServer.Listener.Addr().String() + basePath + "/"

	manager, err := stateless.NewTaskManager(httpJSONEchoProcessor{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, manager.Close()) })
	card := protocol.AgentCard{
		Name:               "Subpath Agent",
		Description:        "test",
		Version:            "1",
		DefaultInputModes:  []string{"text/plain"},
		DefaultOutputModes: []string{"text/plain"},
		Skills:             []protocol.AgentSkill{},
		SupportedInterfaces: []protocol.AgentInterface{{
			URL:             endpoint,
			ProtocolBinding: protocol.ProtocolBindingJSONRPC,
			ProtocolVersion: protocol.ProtocolVersionV1,
		}},
	}
	a2aServer, err := server.NewA2AServer(
		manager,
		server.WithAgentCard(card),
		server.WithBasePath(basePath),
	)
	require.NoError(t, err)
	testServer.Config.Handler = a2aServer.Handler()
	testServer.Start()

	discoveryClient, err := NewA2AClient(testServer.URL + basePath)
	require.NoError(t, err)
	discovered, err := discoveryClient.GetAgentCard(context.Background(), "")
	require.NoError(t, err)
	require.Len(t, discovered.SupportedInterfaces, 1)
	iface := discovered.SupportedInterfaces[0]
	assert.Equal(t, endpoint, iface.URL)

	rpcClient, err := NewA2AClient(iface.URL, WithProtocolBinding(iface.ProtocolBinding))
	require.NoError(t, err)
	response, err := rpcClient.SendMessage(context.Background(), protocol.SendMessageParams{
		Message: protocol.Message{
			MessageID: "message-1",
			Role:      protocol.MessageRoleUser,
			Parts:     []*protocol.Part{protocol.NewTextPart("hello")},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, response.GetMessage())
	assert.Equal(t, "echo: hello", response.GetMessage().Parts[0].TextContent())
}

// TestA2AClient_GetAgentCard tests the GetAgentCard client method.
func TestA2AClient_GetAgentCard(t *testing.T) {
	t.Run("GetAgentCard Success - Default URL (New Path)", func(t *testing.T) {
		// Create a mock agent card
		mockCard := server.AgentCard{
			Name:        "Test Agent",
			Description: "A test agent for unit testing",
			URL:         "http://localhost:8080/",
			Version:     "1.0.0",
			Capabilities: server.AgentCapabilities{
				Streaming: boolPtr(true),
			},
			DefaultInputModes:  []string{"text"},
			DefaultOutputModes: []string{"text"},
			Skills: []server.AgentSkill{
				{
					ID:   "test-skill",
					Name: "Test Skill",
					Tags: []string{"test"},
				},
			},
		}

		// Create a mock server that serves the agent card at the new path
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Verify the request
			assert.Equal(t, http.MethodGet, r.Method)
			assert.Equal(t, protocol.AgentCardPath, r.URL.Path)
			assert.Equal(t, "application/json", r.Header.Get("Accept"))

			// Serve the agent card
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			err := json.NewEncoder(w).Encode(mockCard)
			assert.NoError(t, err)
		}))
		defer server.Close()

		// Create client
		client, err := NewA2AClient(server.URL)
		require.NoError(t, err)

		// Call GetAgentCard with empty URL (use default)
		card, err := client.GetAgentCard(context.Background(), "")

		// Assertions
		require.NoError(t, err)
		require.NotNil(t, card)
		assert.Equal(t, mockCard.Name, card.Name)
		assert.Equal(t, mockCard.Description, card.Description)
		assert.Equal(t, mockCard.Version, card.Version)
		assert.Equal(t, len(mockCard.Skills), len(card.Skills))
	})

	t.Run("GetAgentCard Success - Fallback to Old Path", func(t *testing.T) {
		// Create a mock agent card
		mockCard := server.AgentCard{
			Name:               "Legacy Agent",
			Description:        "Agent using old path",
			URL:                "http://localhost:8080/",
			Version:            "0.9.0",
			DefaultInputModes:  []string{"text"},
			DefaultOutputModes: []string{"text"},
			Skills:             []server.AgentSkill{},
		}

		// Create a mock server that only serves the old path
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodGet, r.Method)

			if r.URL.Path == protocol.AgentCardPath {
				// New path returns 404
				w.WriteHeader(http.StatusNotFound)
				w.Write([]byte("Not found"))
			} else if r.URL.Path == protocol.OldAgentCardPath {
				// Old path returns the agent card
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(mockCard)
			} else {
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer server.Close()

		// Create client
		client, err := NewA2AClient(server.URL)
		require.NoError(t, err)

		// Call GetAgentCard with empty URL (should fallback to old path)
		card, err := client.GetAgentCard(context.Background(), "")

		// Assertions
		require.NoError(t, err)
		require.NotNil(t, card)
		assert.Equal(t, "Legacy Agent", card.Name)
		assert.Equal(t, "0.9.0", card.Version)
	})

	t.Run("GetAgentCard Failure - Both Paths Fail", func(t *testing.T) {
		// Create a mock server that returns 404 for both paths
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte("Not found"))
		}))
		defer server.Close()

		// Create client
		client, err := NewA2AClient(server.URL)
		require.NoError(t, err)

		// Call GetAgentCard
		card, err := client.GetAgentCard(context.Background(), "")

		// Assertions
		require.Error(t, err)
		assert.Nil(t, card)
		assert.Contains(t, err.Error(), "failed to fetch agent card from both")
		assert.Contains(t, err.Error(), protocol.AgentCardPath)
		assert.Contains(t, err.Error(), protocol.OldAgentCardPath)
	})

	t.Run("GetAgentCard Success - Custom Absolute URL", func(t *testing.T) {
		// Create a mock server for the agent card at a different location
		cardServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "/custom/path/agent-card.json", r.URL.Path)

			mockCard := server.AgentCard{
				Name:               "Custom Agent",
				Description:        "Agent from custom URL",
				URL:                "http://custom.example.com/",
				Version:            "2.0.0",
				DefaultInputModes:  []string{"text"},
				DefaultOutputModes: []string{"text"},
				Skills:             []server.AgentSkill{},
			}

			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(mockCard)
		}))
		defer cardServer.Close()

		// Create client with a different base URL
		client, err := NewA2AClient("http://localhost:8080/")
		require.NoError(t, err)

		// Call GetAgentCard with custom absolute URL
		customURL := cardServer.URL + "/custom/path/agent-card.json"
		card, err := client.GetAgentCard(context.Background(), customURL)

		// Assertions
		require.NoError(t, err)
		require.NotNil(t, card)
		assert.Equal(t, "Custom Agent", card.Name)
		assert.Equal(t, "2.0.0", card.Version)
	})

	t.Run("GetAgentCard Success - Custom Relative Path with New Path", func(t *testing.T) {
		mockCard := server.AgentCard{
			Name:               "Custom Path Agent",
			Description:        "Agent with custom relative path",
			URL:                "http://localhost:8080/",
			Version:            "1.0.0",
			DefaultInputModes:  []string{"text"},
			DefaultOutputModes: []string{"text"},
			Skills:             []server.AgentSkill{},
		}

		// Create a mock server that serves the agent card below a JSON-RPC endpoint.
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodGet, r.Method)
			assert.Equal(t, "/rpc/api/v1/.well-known/agent-card.json", r.URL.Path)

			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(mockCard)
		}))
		defer server.Close()

		// Create client
		client, err := NewA2AClient(server.URL + "/rpc")
		require.NoError(t, err)

		// Call GetAgentCard with custom relative path
		card, err := client.GetAgentCard(context.Background(), "api/v1")

		// Assertions
		require.NoError(t, err)
		require.NotNil(t, card)
		assert.Equal(t, "Custom Path Agent", card.Name)
	})

	t.Run("GetAgentCard Success - Escaped Endpoint with Relative Path", func(t *testing.T) {
		tests := []struct {
			name             string
			endpointPath     string
			expectedCardPath string
		}{
			{
				name:             "escaped slash",
				endpointPath:     "/rpc%2Fv1",
				expectedCardPath: "/rpc%2Fv1/child/.well-known/agent-card.json",
			},
			{
				name:             "escaped dot segments",
				endpointPath:     "/rpc/%2e%2e/v1",
				expectedCardPath: "/rpc/%2e%2e/v1/child/.well-known/agent-card.json",
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				mockCard := server.AgentCard{
					Name:               "Escaped Path Agent",
					Description:        "Agent discovered below an escaped endpoint",
					Version:            "1.0.0",
					DefaultInputModes:  []string{"text"},
					DefaultOutputModes: []string{"text"},
					Skills:             []server.AgentSkill{},
				}

				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					assert.Equal(t, http.MethodGet, r.Method)
					assert.Equal(t, tt.expectedCardPath, r.URL.EscapedPath())
					w.Header().Set("Content-Type", "application/json; charset=utf-8")
					require.NoError(t, json.NewEncoder(w).Encode(mockCard))
				}))
				defer server.Close()

				client, err := NewA2AClient(server.URL + tt.endpointPath)
				require.NoError(t, err)
				card, err := client.GetAgentCard(context.Background(), "child")
				require.NoError(t, err)
				require.NotNil(t, card)
				assert.Equal(t, "Escaped Path Agent", card.Name)
			})
		}
	})

	t.Run("GetAgentCard Success - Custom Relative Path with Fallback to Old Path", func(t *testing.T) {
		mockCard := server.AgentCard{
			Name:               "Legacy Custom Path Agent",
			Description:        "Agent with custom relative path using old endpoint",
			URL:                "http://localhost:8080/",
			Version:            "0.9.0",
			DefaultInputModes:  []string{"text"},
			DefaultOutputModes: []string{"text"},
			Skills:             []server.AgentSkill{},
		}

		// Create a mock server that only serves the old path at custom location
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodGet, r.Method)

			if r.URL.Path == "/api/v1/.well-known/agent-card.json" {
				// New path returns 404
				w.WriteHeader(http.StatusNotFound)
				w.Write([]byte("Not found"))
			} else if r.URL.Path == "/api/v1/.well-known/agent.json" {
				// Old path returns the agent card
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(mockCard)
			} else {
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer server.Close()

		// Create client
		client, err := NewA2AClient(server.URL)
		require.NoError(t, err)

		// Call GetAgentCard with custom relative path (should fallback to old path)
		card, err := client.GetAgentCard(context.Background(), "/api/v1")

		// Assertions
		require.NoError(t, err)
		require.NotNil(t, card)
		assert.Equal(t, "Legacy Custom Path Agent", card.Name)
		assert.Equal(t, "0.9.0", card.Version)
	})

	t.Run("GetAgentCard with Custom Headers", func(t *testing.T) {
		// Create a mock server that checks for custom headers
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Verify custom headers
			assert.Equal(t, "test-value", r.Header.Get("X-Custom-Header"))
			assert.Equal(t, "Bearer test-token", r.Header.Get("Authorization"))

			// Serve a minimal agent card
			mockCard := server.AgentCard{
				Name:               "Test Agent",
				Description:        "Test",
				URL:                "http://localhost:8080/",
				Version:            "1.0.0",
				DefaultInputModes:  []string{"text"},
				DefaultOutputModes: []string{"text"},
				Skills:             []server.AgentSkill{},
			}

			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(mockCard)
		}))
		defer server.Close()

		// Create client
		client, err := NewA2AClient(server.URL)
		require.NoError(t, err)

		// Call GetAgentCard with custom headers
		card, err := client.GetAgentCard(
			context.Background(),
			"", // Use default URL
			WithRequestHeader("X-Custom-Header", "test-value"),
			WithRequestHeader("Authorization", "Bearer test-token"),
		)

		// Assertions
		require.NoError(t, err)
		require.NotNil(t, card)
	})

	t.Run("GetAgentCard HTTP Error", func(t *testing.T) {
		// Create a mock server that returns an error
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte("Agent card not found"))
		}))
		defer server.Close()

		// Create client
		client, err := NewA2AClient(server.URL)
		require.NoError(t, err)

		// Call GetAgentCard
		card, err := client.GetAgentCard(context.Background(), "")

		// Assertions
		require.Error(t, err)
		assert.Nil(t, card)
		assert.Contains(t, err.Error(), "HTTP 404")
	})

	t.Run("GetAgentCard Invalid JSON", func(t *testing.T) {
		// Create a mock server that returns invalid JSON
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			w.Write([]byte("invalid json"))
		}))
		defer server.Close()

		// Create client
		client, err := NewA2AClient(server.URL)
		require.NoError(t, err)

		// Call GetAgentCard
		card, err := client.GetAgentCard(context.Background(), "")

		// Assertions
		require.Error(t, err)
		assert.Nil(t, card)
		assert.Contains(t, err.Error(), "failed to unmarshal agent card")
	})

	t.Run("GetAgentCard Invalid URL", func(t *testing.T) {
		// Create client
		client, err := NewA2AClient("http://localhost:8080/")
		require.NoError(t, err)

		// Call GetAgentCard with invalid URL
		card, err := client.GetAgentCard(context.Background(), "://invalid-url")

		// Assertions
		require.Error(t, err)
		assert.Nil(t, card)
		assert.Contains(t, err.Error(), "invalid agent card URL")
	})
}

func TestA2AClient_GetTenantAgentCard(t *testing.T) {
	t.Run("Query Parameter", func(t *testing.T) {
		cardServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, protocol.AgentCardPath, r.URL.Path)
			assert.Equal(t, "tenant-a", r.URL.Query().Get("tenant"))
			assert.Equal(t, "test-value", r.Header.Get("X-Custom-Header"))
			require.NoError(t, json.NewEncoder(w).Encode(server.AgentCard{Name: "Tenant A"}))
		}))
		defer cardServer.Close()

		client, err := NewA2AClient(cardServer.URL)
		require.NoError(t, err)
		card, err := client.GetTenantAgentCard(
			context.Background(),
			"tenant-a",
			WithRequestHeader("X-Custom-Header", "test-value"),
		)
		require.NoError(t, err)
		assert.Equal(t, "Tenant A", card.Name)
	})

	t.Run("Tenant Path Fallback", func(t *testing.T) {
		cardServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == protocol.AgentCardPath {
				assert.Equal(t, "tenant/a", r.URL.Query().Get("tenant"))
				http.NotFound(w, r)
				return
			}
			assert.Equal(t, "/tenant%2Fa"+protocol.AgentCardPath, r.URL.EscapedPath())
			require.NoError(t, json.NewEncoder(w).Encode(server.AgentCard{Name: "Tenant A/B"}))
		}))
		defer cardServer.Close()

		client, err := NewA2AClient(cardServer.URL)
		require.NoError(t, err)
		card, err := client.GetTenantAgentCard(context.Background(), "tenant/a")
		require.NoError(t, err)
		assert.Equal(t, "Tenant A/B", card.Name)
	})

	t.Run("Empty Tenant", func(t *testing.T) {
		client, err := NewA2AClient("http://localhost:8080/")
		require.NoError(t, err)
		card, err := client.GetTenantAgentCard(context.Background(), "")
		require.Error(t, err)
		assert.Nil(t, card)
	})
}

// boolPtr returns a pointer to a bool value.
func boolPtr(b bool) *bool {
	return &b
}

// mockHTTPReqHandler is a mock implementation of HTTPReqHandler for testing.
type mockHTTPReqHandler struct {
	handleFunc func(ctx context.Context, client *http.Client, req *http.Request) (*http.Response, error)
}

func (m *mockHTTPReqHandler) Handle(ctx context.Context, client *http.Client, req *http.Request) (*http.Response, error) {
	if m.handleFunc != nil {
		return m.handleFunc(ctx, client, req)
	}
	return client.Do(req)
}
