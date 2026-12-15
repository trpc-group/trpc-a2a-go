// Tencent is pleased to support the open source community by making trpc-a2a-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-a2a-go is licensed under the Apache License Version 2.0.

// Package client provides a basic client implementation for the A2A protocol.
package client

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"

	"trpc.group/trpc-go/trpc-a2a-go/v2/auth"
	"trpc.group/trpc-go/trpc-a2a-go/v2/internal/jsonrpc"
	"trpc.group/trpc-go/trpc-a2a-go/v2/internal/sse"
	"trpc.group/trpc-go/trpc-a2a-go/v2/log"
	"trpc.group/trpc-go/trpc-a2a-go/v2/protocol"
	"trpc.group/trpc-go/trpc-a2a-go/v2/server"
)

const (
	defaultTimeout   = 0 // Default to no timeout for client, let user decide the timeout.
	defaultUserAgent = "trpc-a2a-go-client/0.1"
)

// A2AClient provides methods to interact with an A2A agent server over the
// JSON-RPC or HTTP+JSON protocol binding.
type A2AClient struct {
	baseURL         *url.URL            // Exact JSON-RPC endpoint or HTTP+JSON route base.
	httpClient      *http.Client        // Underlying HTTP client.
	userAgent       string              // User-Agent header string.
	authProvider    auth.ClientProvider // Authentication provider.
	httpReqHandler  HTTPReqHandler      // Custom HTTP request handler.
	protocolBinding string
	binding         clientBinding
	tenant          string

	callCompletionCallback func(context.Context, CallCompletion)

	maxBufSize     int
	initialBufSize int
	channelSize    int
}

// NewA2AClient creates a new A2A client targeting the specified agentURL.
// JSON-RPC requests use agentURL as the exact endpoint. HTTP+JSON requests use
// it as the base URL for operation routes.
// Options can be provided to configure the client, such as setting a custom http.Client or timeout.
// Returns an error if the agentURL is invalid.
func NewA2AClient(agentURL string, opts ...Option) (*A2AClient, error) {
	parsedURL, err := parseAgentURL(agentURL)
	if err != nil {
		return nil, fmt.Errorf("invalid agent URL %q: %w", agentURL, err)
	}
	client := &A2AClient{
		baseURL: parsedURL,
		httpClient: &http.Client{
			Timeout: defaultTimeout,
		},
		userAgent:       defaultUserAgent,
		httpReqHandler:  &httpRequestHandler{},
		protocolBinding: protocol.ProtocolBindingJSONRPC,
		binding:         jsonRPCBinding{},
		initialBufSize:  4096,
		maxBufSize:      bufio.MaxScanTokenSize * 10,
		channelSize:     1024,
	}
	// Apply functional options.
	for _, opt := range opts {
		opt(client)
	}
	canonicalBinding, binding, err := clientBindingForName(client.protocolBinding)
	if err != nil {
		return nil, err
	}
	client.protocolBinding = canonicalBinding
	client.binding = binding
	return client, nil
}

func parseAgentURL(agentURL string) (*url.URL, error) {
	parsedURL, err := url.ParseRequestURI(agentURL)
	if err != nil {
		return nil, fmt.Errorf("invalid agent URL %q: %w", agentURL, err)
	}
	return parsedURL, nil
}

// SendMessage sends a message using the message/send method.
func (c *A2AClient) SendMessage(
	ctx context.Context,
	params protocol.SendMessageParams,
	opts ...RequestOption,
) (response *protocol.SendMessageResponse, err error) {
	call := c.startCall(protocol.MethodMessageSend)
	if call != nil {
		defer func() {
			if response != nil || err != nil {
				call.finishUnary(ctx, response, err)
			}
		}()
	}
	if err := c.applySelectedTenant(&params.Tenant); err != nil {
		return nil, fmt.Errorf("a2aClient.SendMessage: %w", err)
	}
	result := &protocol.SendMessageResponse{}
	if err := c.binding.request(ctx, c, params.RPCID, protocol.MethodMessageSend, params, result, call, opts...); err != nil {
		return nil, fmt.Errorf("a2aClient.SendMessage: %w", err)
	}
	return result, nil
}

// GetTasks retrieves the status of a task using the tasks_get method.
func (c *A2AClient) GetTasks(ctx context.Context, params protocol.TaskQueryParams, opts ...RequestOption) (*protocol.Task, error) {
	if err := c.applySelectedTenant(&params.Tenant); err != nil {
		return nil, fmt.Errorf("a2aClient.GetTasks: %w", err)
	}
	result := &protocol.Task{}
	if err := c.binding.request(ctx, c, params.RPCID, protocol.MethodTasksGet, params, result, nil, opts...); err != nil {
		return nil, fmt.Errorf("a2aClient.GetTasks: %w", err)
	}
	return result, nil
}

// ListTasks lists tasks using the v1.0 ListTasks method, with optional
// filtering and pagination.
func (c *A2AClient) ListTasks(
	ctx context.Context,
	params protocol.ListTasksParams,
	opts ...RequestOption,
) (*protocol.ListTasksResult, error) {
	if err := c.applySelectedTenant(&params.Tenant); err != nil {
		return nil, fmt.Errorf("a2aClient.ListTasks: %w", err)
	}
	result := &protocol.ListTasksResult{}
	if err := c.binding.request(ctx, c, params.RPCID, protocol.MethodTasksList, params, result, nil, opts...); err != nil {
		return nil, fmt.Errorf("a2aClient.ListTasks: %w", err)
	}
	return result, nil
}

// CancelTasks cancels an in-progress task using the tasks/cancel method.
// It returns the task state immediately after the cancellation request.
func (c *A2AClient) CancelTasks(
	ctx context.Context,
	params protocol.TaskIDParams,
	opts ...RequestOption,
) (*protocol.Task, error) {
	if err := c.applySelectedTenant(&params.Tenant); err != nil {
		return nil, fmt.Errorf("a2aClient.CancelTasks: %w", err)
	}
	result := &protocol.Task{}
	if err := c.binding.request(ctx, c, params.RPCID, protocol.MethodTasksCancel, params, result, nil, opts...); err != nil {
		return nil, fmt.Errorf("a2aClient.CancelTasks: %w", err)
	}
	return result, nil
}

// ResubscribeTask sends a message using tasks/resubscribe and returns a channel for receiving SSE events.
// It handles reconnecting to an SSE stream for an ongoing task after a previous connection was interrupted.
// The returned channel will be closed when the stream ends (task completion, error, or context cancellation).
func (c *A2AClient) ResubscribeTask(
	ctx context.Context,
	params protocol.TaskIDParams,
	opts ...RequestOption,
) (<-chan protocol.StreamResponse, error) {
	if err := c.applySelectedTenant(&params.Tenant); err != nil {
		return nil, fmt.Errorf("a2aClient.ResubscribeTask: %w", err)
	}
	resp, err := c.binding.stream(ctx, c, params.RPCID, protocol.MethodTasksResubscribe, params, nil, opts...)
	if err != nil {
		return nil, fmt.Errorf("a2aClient.ResubscribeTask: failed to build stream request: %w", err)
	}
	// Create the channel to send events back to the caller.
	eventsChan := make(chan protocol.StreamResponse, c.channelSize) // Buffered channel.
	// Start a goroutine to read from the SSE stream.
	go c.processSSEStream(ctx, resp, params.ID, eventsChan, nil)
	return eventsChan, nil
}

// StreamMessage sends a message using message/streamSubscribe and returns a channel for receiving SSE events.
// It handles setting up the SSE connection and parsing events.
// The returned channel will be closed when the stream ends (task completion, error, or context cancellation).
func (c *A2AClient) StreamMessage(
	ctx context.Context,
	params protocol.SendMessageParams,
	opts ...RequestOption,
) (_ <-chan protocol.StreamResponse, err error) {
	call := c.startCall(protocol.MethodMessageStream)
	if call != nil {
		defer func() {
			if err != nil {
				call.finish(ctx, err)
			}
		}()
	}
	if err := c.applySelectedTenant(&params.Tenant); err != nil {
		return nil, fmt.Errorf("a2aClient.StreamMessage: %w", err)
	}
	resp, err := c.binding.stream(ctx, c, params.RPCID, protocol.MethodMessageStream, params, call, opts...)
	if err != nil {
		return nil, fmt.Errorf("a2aClient.StreamMessage: failed to build stream request: %w", err)
	}
	eventsChan := make(chan protocol.StreamResponse, c.channelSize) // Buffered channel.
	// Start a goroutine to read from the SSE stream.
	go c.processSSEStream(ctx, resp, params.RPCID, eventsChan, call)
	return eventsChan, nil
}

func (c *A2AClient) sendA2AStreamRequest(
	ctx context.Context,
	id, method string,
	paramsBytes []byte,
	call *callObservation,
	opts ...RequestOption,
) (*http.Response, error) {
	// Apply request options
	cfg := &requestConfig{}
	for _, opt := range opts {
		opt(cfg)
	}

	// Create the JSON-RPC request.
	request := jsonrpc.NewRequest(method, id)
	request.Params = paramsBytes
	reqBody, err := json.Marshal(request)
	if err != nil {
		return nil, fmt.Errorf("a2aClient.sendA2AStreamRequest: failed to marshal request body: %w", err)
	}
	// Construct the target URL.
	targetURL := c.baseURL.String()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(reqBody))
	if err != nil {
		return nil, fmt.Errorf("a2aClient.sendA2AStreamRequest: failed to create http request: %w", err)
	}
	// Set headers, including Accept for event stream.
	req.Header.Set("Content-Type", protocol.MediaTypeJSON+"; charset=utf-8")
	req.Header.Set("Accept", protocol.MediaTypeEventStream) // Crucial for SSE.
	req.Header.Set("A2A-Version", protocol.ProtocolVersionV1)
	if c.userAgent != "" {
		req.Header.Set("User-Agent", c.userAgent)
	}
	// Apply custom headers from request options
	for key, value := range cfg.headers {
		req.Header.Set(key, value)
	}
	log.Debugf("A2A Client Stream Request -> Method: %s, ID: %v, URL: %s", request.Method, request.ID, targetURL)

	resp, err := c.handleRequest(ctx, req, call)
	if err != nil {
		return nil, fmt.Errorf("a2aClient.sendA2AStreamRequest: http request failed: %w", err)
	}
	if resp == nil || resp.Body == nil {
		return nil, fmt.Errorf("a2aClient.sendA2AStreamRequest: unexpected nil response")
	}
	// Check for non-success HTTP status codes.
	// For SSE, a successful setup should result in 200 OK.
	if resp.StatusCode != http.StatusOK {
		// Read body for error details if possible.
		bodyBytes, readErr := io.ReadAll(resp.Body)
		call.addError(readErr)
		call.observeJSONRPCError(bodyBytes)
		_ = resp.Body.Close()
		return nil, fmt.Errorf(
			"a2aClient.sendA2AStreamRequest: unexpected http status %d establishing stream: %s",
			resp.StatusCode, string(bodyBytes),
		)
	}
	// Check if the response is actually an event stream.
	if !strings.Contains(resp.Header.Get("Content-Type"), protocol.MediaTypeEventStream) {
		resp.Body.Close()
		return nil, fmt.Errorf(
			"a2aClient.sendA2AStreamRequest: server did not respond with Content-Type 'text/event-stream', got %s",
			resp.Header.Get("Content-Type"),
		)
	}
	log.Debugf("A2A Client Stream Response <- Status: %d, ID: %v. Stream established.", resp.StatusCode, id)
	return resp, nil
}

// processSSEStream reads Server-Sent Events from the response body and sends them
// onto the provided channel. It handles closing the channel and response body.
// Runs in its own goroutine.
func (c *A2AClient) processSSEStream(
	ctx context.Context,
	resp *http.Response,
	reqID string,
	eventsChan chan<- protocol.StreamResponse,
	call *callObservation,
) {
	signal := newStreamSignal(ctx, resp)
	stopWatching := signal.watch()
	// Cancellation closes the body, so a read blocked on it returns instead
	// of pinning this goroutine and its connection.
	resp.Body = newCancelStreamBody(ctx, resp.Body)
	// Ensure resources are cleaned up when the goroutine exits. Stop the
	// watcher before closing a completed body because http.Client cancels the
	// request context on body Close when a timeout is configured.
	defer resp.Body.Close()
	defer stopWatching()
	// A callback reports the round end when the protocol reaches it, so an
	// observed stream reads ahead of a slow consumer through a bounded queue
	// that a delivery goroutine drains in order. Without a callback the
	// reader delivers directly and keeps applying backpressure.
	var streamErr error
	var ahead chan protocol.StreamResponse
	var abort chan struct{}
	if call != nil {
		ahead = make(chan protocol.StreamResponse, observedReadAheadCapacity(c.channelSize))
		abort = make(chan struct{})
		go deliverEvents(ctx, abort, ahead, eventsChan)
		defer func() {
			if signal.aborted(streamErr) {
				close(abort)
			}
			close(ahead)
		}()
		defer func() { call.finishStream(ctx, streamErr) }()
	} else {
		defer close(eventsChan)
	}

	reader := sse.NewEventReader(resp.Body, sse.WithBuffer(make([]byte, c.initialBufSize), c.maxBufSize))
	log.Debugf("SSE Processor started for request %s", reqID)
	for {
		select {
		case <-signal.done:
			// The caller canceled, or the HTTP request ended behind it.
			log.Debugf("SSE stream stopped for request %s: %v", reqID, signal.err())
			streamErr = signal.err()
			return
		default:
			// Read the next event from the stream.
			eventBytes, eventType, err := reader.ReadEvent()
			if err != nil {
				// ReadEvent returns a non-nil, empty slice with io.EOF for an
				// unterminated data line, and nil for a clean end of stream.
				streamErr = call.streamReadError(ctx, err, eventBytes != nil)
				switch {
				case err == io.EOF:
					log.Debugf("SSE stream ended (EOF) for request %s", reqID)
				case errors.Is(err, context.Canceled), strings.Contains(err.Error(), "connection reset by peer"):
					// Client disconnected normally
					log.Debugf("Client disconnected from SSE stream for request %s", reqID)
				default:
					// Log unexpected errors (like network issues or parsing problems)
					log.Errorf("Error reading SSE stream for request %s: %v", reqID, err)
				}
				return // Stop processing on any error or EOF.
			}
			// Skip comments or events without data.
			if len(eventBytes) == 0 {
				continue
			}
			// Handle close event immediately before any other processing.
			if eventType == protocol.EventClose {
				streamErr = signal.err()
				log.Debugf(
					"Received explicit '%s' event from server for request %s. Data: %s",
					protocol.EventClose, reqID, string(eventBytes),
				)
				return // Exit immediately, do not process any more events
			}

			eventBytes, err = c.binding.decodeSSEData(eventBytes)
			if err != nil {
				call.skipStreamEvent(err)
				log.Errorf("Error decoding SSE event for request %s: %v", reqID, err)
				continue
			}

			// Deserialize the event data based on the event type from SSE.
			event, err := unmarshalSSEEvent(eventBytes, eventType)
			if err != nil {
				call.skipStreamEvent(err)
				log.Errorf("Error unmarshaling event for request:%s data:%s, error:%v", reqID, string(eventBytes), err)
				continue
			}

			call.observeStreamEvent(ctx, event)
			log.Debugf("Received event for task %s: %v", reqID, event)

			// Hand the deserialized event to the caller's channel, or to the
			// read-ahead queue when one is in use. Use a select to avoid
			// blocking if the caller isn't reading fast enough or if the
			// stream stopped concurrently.
			target := eventsChan
			if ahead != nil {
				target = ahead
			}
			select {
			case target <- event:
				// Event handed off successfully.
			case <-signal.done:
				streamErr = signal.err()
				log.Debugf(
					"SSE stream stopped while sending event for task %s: %v",
					reqID, signal.err(),
				)
				return // Stop processing.
			}
		}
	}
}

func unmarshalSSEEvent(eventBytes []byte, _ string) (protocol.StreamResponse, error) {
	var result protocol.StreamResponse
	if err := json.Unmarshal(eventBytes, &result); err != nil {
		return result, fmt.Errorf("failed to unmarshal event: %w", err)
	}
	return result, nil
}

func (c *A2AClient) doRequestAndDecodeTask(
	ctx context.Context,
	request *jsonrpc.Request,
	opts ...RequestOption,
) (*protocol.Task, error) {
	// Perform the HTTP request and basic JSON unmarshaling into fullResponse.
	fullResponse, err := c.doRequest(ctx, request, nil, opts...)
	if err != nil {
		return nil, err // Error is already contextualized by doRequest.
	}
	// Check for JSON-RPC level error included in the response.
	if fullResponse.Error != nil {
		return nil, fullResponse.Error // Return the specific JSONRPCError.
	}
	// Check if the result field is missing (and not null).
	if len(fullResponse.Result) == 0 {
		// Allow empty/null result only if responseTarget is nil interface or pointer to nil.
		// This is tricky to check reliably. A missing result is generally an error for non-notification calls.
		return nil, fmt.Errorf("rpc response missing required 'result' field for id %v", request.ID)
	}
	// Unmarshal the raw JSON 'result' field directly into the specific target structure provided by the caller.
	task := &protocol.Task{}
	if err := json.Unmarshal(fullResponse.Result, task); err != nil {
		return nil, fmt.Errorf(
			"failed to unmarshal rpc result: %w. Raw result: %s", err, string(fullResponse.Result),
		)
	}
	return task, nil
}

func (c *A2AClient) doRequestAndDecodeMessage(
	ctx context.Context,
	request *jsonrpc.Request,
	opts ...RequestOption,
) (*protocol.SendMessageResponse, error) {
	fullResponse, err := c.doRequest(ctx, request, nil, opts...)
	if err != nil {
		return nil, err
	}
	if fullResponse.Error != nil {
		return nil, fullResponse.Error
	}
	if len(fullResponse.Result) == 0 {
		return nil, fmt.Errorf("rpc response missing required 'result' field for id %v", request.ID)
	}
	messageResp := &protocol.SendMessageResponse{}
	if err := json.Unmarshal(fullResponse.Result, messageResp); err != nil {
		return nil, fmt.Errorf(
			"failed to unmarshal rpc result: %w. Raw result: %s", err, string(fullResponse.Result),
		)
	}
	return messageResp, nil
}

// doRequest performs the HTTP POST request for a JSON-RPC call.
// It handles request marshaling, setting headers, sending the request,
// checking the HTTP status, and decoding the base JSON response structure.
// It does NOT specifically handle the 'result' or 'error' fields, leaving that
// to the caller or doRequestAndDecodeResult.
func (c *A2AClient) doRequest(
	ctx context.Context,
	request *jsonrpc.Request,
	call *callObservation,
	opts ...RequestOption,
) (*jsonrpc.RawResponse, error) {
	// Apply request options
	cfg := &requestConfig{}
	for _, opt := range opts {
		opt(cfg)
	}

	reqBody, err := json.Marshal(request)
	if err != nil {
		// Use a more specific error message prefix.
		return nil, fmt.Errorf("a2aClient.doRequest: failed to marshal request: %w", err)
	}
	// Use the exact JSON-RPC endpoint supplied by the caller.
	targetURL := c.baseURL.String()
	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		targetURL,
		bytes.NewReader(reqBody),
	)
	if err != nil {
		return nil, fmt.Errorf("a2aClient.doRequest: failed to create http request: %w", err)
	}
	// Set required headers.
	req.Header.Set("Content-Type", protocol.MediaTypeJSON+"; charset=utf-8")
	req.Header.Set("Accept", protocol.MediaTypeJSON)
	req.Header.Set("A2A-Version", protocol.ProtocolVersionV1)
	if c.userAgent != "" {
		req.Header.Set("User-Agent", c.userAgent)
	}
	// Apply custom headers from request options
	for key, value := range cfg.headers {
		req.Header.Set(key, value)
	}
	log.Debugf("A2A Client Request -> Method: %s, ID: %v, URL: %s", request.Method, request.ID, targetURL)
	resp, err := c.handleRequest(ctx, req, call)
	if err != nil {
		return nil, fmt.Errorf("a2aClient.doRequest: http request failed: %w", err)
	}
	if resp == nil || resp.Body == nil {
		return nil, fmt.Errorf("a2aClient.doRequest: unexpected nil response")
	}
	// Ensure body is always closed.
	defer resp.Body.Close()
	// Read the body first for potential error reporting.
	respBodyBytes, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		call.addError(readErr)
		log.Warnf(
			"Warning: a2aClient.doRequest: failed to read response body (status %d): %v",
			resp.StatusCode, readErr,
		)
		// Continue to check status code, but decoding will likely fail.
	}
	log.Debugf("A2A Client Response <- Status: %d, ID: %v", resp.StatusCode, request.ID)
	// Check for non-success HTTP status codes. This is separate from JSON-RPC errors.
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		call.observeJSONRPCError(respBodyBytes)
		return nil, fmt.Errorf(
			"a2aClient.doRequest: unexpected http status %d: %s",
			resp.StatusCode, string(respBodyBytes),
		)
	}
	response := &jsonrpc.RawResponse{}
	// Decode the full JSON response body into the provided target.
	if err := json.Unmarshal(respBodyBytes, response); err != nil {
		// Provide more context in the decode error message.
		return nil, fmt.Errorf(
			"a2aClient.doRequest: failed to decode response body (status %d): %w. Body: %s",
			resp.StatusCode, err, string(respBodyBytes),
		)
	}
	return response, nil
}

// SetPushNotification configures push notifications for a task.
// It allows specifying a callback URL where task status updates will be sent.
func (c *A2AClient) SetPushNotification(
	ctx context.Context,
	params protocol.TaskPushNotificationConfig,
	opts ...RequestOption,
) (*protocol.TaskPushNotificationConfig, error) {
	if err := c.applySelectedTenant(&params.Tenant); err != nil {
		return nil, fmt.Errorf("a2aClient.SetPushNotification: %w", err)
	}
	result := &protocol.TaskPushNotificationConfig{}
	if err := c.binding.request(
		ctx, c, params.RPCID, protocol.MethodTasksPushNotificationConfigSet, params, result, nil, opts...,
	); err != nil {
		return nil, fmt.Errorf("a2aClient.SetPushNotification: %w", err)
	}
	return result, nil
}

// GetPushNotification retrieves the push notification configuration for a task.
func (c *A2AClient) GetPushNotification(
	ctx context.Context,
	params protocol.GetTaskPushNotificationConfigParams,
	opts ...RequestOption,
) (*protocol.TaskPushNotificationConfig, error) {
	if err := c.applySelectedTenant(&params.Tenant); err != nil {
		return nil, fmt.Errorf("a2aClient.GetPushNotification: %w", err)
	}
	result := &protocol.TaskPushNotificationConfig{}
	if err := c.binding.request(
		ctx, c, params.RPCID, protocol.MethodTasksPushNotificationConfigGet, params, result, nil, opts...,
	); err != nil {
		return nil, fmt.Errorf("a2aClient.GetPushNotification: %w", err)
	}
	return result, nil
}

// ListPushNotifications lists the push notification configurations of a task
// using the v1.0 ListTaskPushNotificationConfigs method.
func (c *A2AClient) ListPushNotifications(
	ctx context.Context,
	params protocol.ListTaskPushNotificationConfigsParams,
	opts ...RequestOption,
) (*protocol.ListTaskPushNotificationConfigsResult, error) {
	if err := c.applySelectedTenant(&params.Tenant); err != nil {
		return nil, fmt.Errorf("a2aClient.ListPushNotifications: %w", err)
	}
	result := &protocol.ListTaskPushNotificationConfigsResult{}
	if err := c.binding.request(
		ctx, c, params.RPCID, protocol.MethodTasksPushNotificationConfigList, params, result, nil, opts...,
	); err != nil {
		return nil, fmt.Errorf("a2aClient.ListPushNotifications: %w", err)
	}
	return result, nil
}

// DeletePushNotification removes a push notification configuration from a task
// using the v1.0 DeleteTaskPushNotificationConfig method.
func (c *A2AClient) DeletePushNotification(
	ctx context.Context,
	params protocol.DeleteTaskPushNotificationConfigParams,
	opts ...RequestOption,
) error {
	if err := c.applySelectedTenant(&params.Tenant); err != nil {
		return fmt.Errorf("a2aClient.DeletePushNotification: %w", err)
	}
	if err := c.binding.request(
		ctx, c, params.RPCID, protocol.MethodTasksPushNotificationConfigDelete, params, nil, nil, opts...,
	); err != nil {
		return fmt.Errorf("a2aClient.DeletePushNotification: %w", err)
	}
	return nil
}

// GetAgentCard retrieves the public agent card from the A2A server.
// This is a standard HTTP GET request, not a JSON-RPC call.
//
// agentCardURL supports three modes:
//   - Empty string "": Uses baseURL + standard paths with fallback
//     (tries baseURL + /.well-known/agent-card.json first,
//     then falls back to baseURL + /.well-known/agent.json)
//   - Relative path: Uses baseURL + agentCardURL + standard paths with fallback
//     (e.g., "api" -> baseURL/api/.well-known/agent-card.json, then baseURL/api/.well-known/agent.json)
//   - Absolute URL: Used as-is without fallback (e.g., "https://cdn.example.com/card.json")
func (c *A2AClient) GetAgentCard(
	ctx context.Context,
	agentCardURL string,
	opts ...RequestOption) (*server.AgentCard, error) {
	// Parse the provided URL to determine if it's absolute
	var baseForCard url.URL

	if agentCardURL == "" {
		// Use client's baseURL (make a copy)
		baseForCard = *c.baseURL
	} else {
		parsedURL, err := url.Parse(agentCardURL)
		if err != nil {
			return nil, fmt.Errorf("a2aClient.GetAgentCard: invalid agent card URL: %w", err)
		}

		if parsedURL.IsAbs() {
			// Absolute URL: use directly without fallback
			return c.getAgentCardFromURL(ctx, agentCardURL, opts...)
		}

		// Relative Agent Card locations are appended to the client endpoint.
		// Treat the endpoint as a directory for this discovery-only operation;
		// JSON-RPC requests still use the exact endpoint URL.
		resolveBase := *c.baseURL
		if !strings.HasSuffix(resolveBase.EscapedPath(), "/") {
			resolveBase.Path += "/"
			if resolveBase.RawPath != "" {
				resolveBase.RawPath += "/"
			}
		}
		baseForCard = *resolveBase.ResolveReference(parsedURL)
	}

	// Try the new path first (A2A spec v0.2.5+)
	newPathURL := baseForCard
	newPathURL.RawPath = path.Join(baseForCard.EscapedPath(), protocol.AgentCardPath)
	newPathURL.Path, _ = url.PathUnescape(newPathURL.RawPath)
	card, err := c.getAgentCardFromURL(ctx, newPathURL.String(), opts...)
	if err == nil {
		return card, nil
	}

	// Log the first attempt failure
	log.Debugf("A2A Client GetAgentCard: failed to fetch from %s: %v, trying fallback path", newPathURL.String(), err)

	// Fallback to the old path for backward compatibility
	oldPathURL := baseForCard
	oldPathURL.RawPath = path.Join(baseForCard.EscapedPath(), protocol.OldAgentCardPath)
	oldPathURL.Path, _ = url.PathUnescape(oldPathURL.RawPath)
	card, fallbackErr := c.getAgentCardFromURL(ctx, oldPathURL.String(), opts...)
	if fallbackErr == nil {
		log.Debugf("A2A Client GetAgentCard: successfully fetched from fallback path %s", oldPathURL.String())
		return card, nil
	}

	// Both attempts failed, return the original error
	return nil, fmt.Errorf("a2aClient.GetAgentCard: failed to fetch agent card from both %s and %s: %w",
		newPathURL.String(), oldPathURL.String(), err)
}

// GetTenantAgentCard retrieves the public agent card for a tenant.
// It first uses the tenant query parameter and then falls back to a
// tenant-prefixed path.
func (c *A2AClient) GetTenantAgentCard(
	ctx context.Context,
	tenant string,
	opts ...RequestOption,
) (*server.AgentCard, error) {
	if tenant == "" {
		return nil, fmt.Errorf("a2aClient.GetTenantAgentCard: tenant is required")
	}

	queryURL := *c.baseURL
	queryURL.Path = path.Join(queryURL.Path, protocol.AgentCardPath)
	query := queryURL.Query()
	query.Set("tenant", tenant)
	queryURL.RawQuery = query.Encode()
	card, queryErr := c.getAgentCardFromURL(ctx, queryURL.String(), opts...)
	if queryErr == nil {
		return card, nil
	}

	pathURL := *c.baseURL
	baseEscapedPath := pathURL.EscapedPath()
	pathURL.Path = path.Join(pathURL.Path, tenant, protocol.AgentCardPath)
	pathURL.RawPath = path.Join(baseEscapedPath, url.PathEscape(tenant), protocol.AgentCardPath)
	card, pathErr := c.getAgentCardFromURL(ctx, pathURL.String(), opts...)
	if pathErr == nil {
		return card, nil
	}
	return nil, fmt.Errorf(
		"a2aClient.GetTenantAgentCard: query endpoint failed: %v; tenant path failed: %w",
		queryErr,
		pathErr,
	)
}

// getAgentCardFromURL is a helper function that fetches the agent card from a specific URL.
func (c *A2AClient) getAgentCardFromURL(
	ctx context.Context,
	fullURL string,
	opts ...RequestOption) (*server.AgentCard, error) {
	// Apply request options to get custom headers
	cfg := &requestConfig{}
	for _, opt := range opts {
		opt(cfg)
	}

	// Create HTTP request
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fullURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	// Set standard headers
	req.Header.Set("Accept", protocol.MediaTypeJSON)
	req.Header.Set("User-Agent", c.userAgent)

	// Apply custom headers from request options
	for key, value := range cfg.headers {
		req.Header.Set(key, value)
	}

	log.Debugf("A2A Client GetAgentCard Request -> URL: %s", fullURL)

	// Execute the request through httpReqHandler
	// Note: Authentication is handled automatically by the httpClient's Transport
	// if an authProvider was configured via WithJWTAuth, WithAPIKeyAuth, etc.
	resp, err := c.httpReqHandler.Handle(ctx, c.httpClient, req)
	if err != nil {
		return nil, fmt.Errorf("http request failed: %w", err)
	}
	if resp == nil || resp.Body == nil {
		return nil, fmt.Errorf("unexpected nil response")
	}
	defer resp.Body.Close()

	// Read the body first for potential error reporting
	bodyBytes, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		log.Warnf("Warning: a2aClient.getAgentCardFromURL: failed to read response body (status %d): %v", resp.StatusCode, readErr)
		return nil, fmt.Errorf("failed to read response body: %w", readErr)
	}

	// Check HTTP status
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(bodyBytes))
	}

	// Parse the response
	var agentCard server.AgentCard
	if err := json.Unmarshal(bodyBytes, &agentCard); err != nil {
		return nil, fmt.Errorf("failed to unmarshal agent card: %w. Raw response: %s", err, string(bodyBytes))
	}

	return &agentCard, nil
}

// GetAuthenticatedExtendedCard retrieves the extended agent card for authenticated users.
func (c *A2AClient) GetAuthenticatedExtendedCard(ctx context.Context, opts ...RequestOption) (*server.AgentCard, error) {
	result := &server.AgentCard{}
	if err := c.binding.request(
		ctx, c, "", protocol.MethodAgentAuthenticatedExtendedCard, extendedCardParams{Tenant: c.tenant}, result, nil, opts...,
	); err != nil {
		return nil, fmt.Errorf("a2aClient.GetExtendedCard: %w", err)
	}
	return result, nil
}

// httpRequestHandler is the HTTP request handler for a2a client.
type httpRequestHandler struct {
}

// Handle is the HTTP request handler for a2a client.
func (h *httpRequestHandler) Handle(
	_ context.Context,
	client *http.Client,
	req *http.Request,
) (*http.Response, error) {
	if client == nil {
		return nil, fmt.Errorf("a2aClient.httpRequestHandler: http client is nil")
	}

	resp, err := client.Do(req)
	if err != nil {
		// A rejected redirect can return a response with an already closed body.
		return resp, fmt.Errorf("a2aClient.httpRequestHandler: http request failed: %w", err)
	}

	return resp, nil
}
