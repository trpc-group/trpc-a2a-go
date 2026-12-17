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

	"trpc.group/trpc-go/trpc-a2a-go/auth"
	"trpc.group/trpc-go/trpc-a2a-go/internal/jsonrpc"
	"trpc.group/trpc-go/trpc-a2a-go/internal/sse"
	"trpc.group/trpc-go/trpc-a2a-go/log"
	"trpc.group/trpc-go/trpc-a2a-go/protocol"
	"trpc.group/trpc-go/trpc-a2a-go/server"
)

const (
	defaultTimeout   = 0 // Default to no timeout for client, let user decide the timeout.
	defaultUserAgent = "trpc-a2a-go-client/0.1"
)

// A2AClient provides methods to interact with an A2A agent server.
// It handles making HTTP requests and encoding/decoding JSON-RPC messages.
type A2AClient struct {
	baseURL                *url.URL            // Parsed base URL of the agent server.
	httpClient             *http.Client        // Underlying HTTP client.
	userAgent              string              // User-Agent header string.
	authProvider           auth.ClientProvider // Authentication provider.
	httpReqHandler         HTTPReqHandler      // Custom HTTP request handler.
	middlewares            []Middleware        // HTTP request middleware.
	callCompletionCallback func(context.Context, CallCompletion)

	maxBufSize     int
	initialBufSize int
	channelSize    int
}

// NewA2AClient creates a new A2A client targeting the specified agentURL.
// The agentURL should be the base endpoint for the agent (e.g., "http://localhost:8080/").
// Options can be provided to configure the client, such as setting a custom http.Client or timeout.
// Returns an error if the agentURL is invalid.
func NewA2AClient(agentURL string, opts ...Option) (*A2AClient, error) {
	if !strings.HasSuffix(agentURL, "/") {
		agentURL += "/" // Ensure base URL ends with a slash for correct path joining.
	}
	parsedURL, err := url.ParseRequestURI(agentURL)
	if err != nil {
		return nil, fmt.Errorf("invalid agent URL %q: %w", agentURL, err)
	}
	client := &A2AClient{
		baseURL: parsedURL,
		httpClient: &http.Client{
			Timeout: defaultTimeout,
		},
		userAgent:      defaultUserAgent,
		httpReqHandler: &httpRequestHandler{},
		initialBufSize: 4096,
		maxBufSize:     bufio.MaxScanTokenSize * 10,
		channelSize:    defaultStreamChannelSize,
	}
	// Apply functional options.
	for _, opt := range opts {
		opt(client)
	}
	if len(client.middlewares) > 0 {
		client.httpReqHandler = MiddlewareChain(client.middlewares).Wrap(client.httpReqHandler)
	}
	return client, nil
}

// SendMessage sends a message using the message/send method.
func (c *A2AClient) SendMessage(
	ctx context.Context,
	params protocol.SendMessageParams,
	opts ...RequestOption,
) (message *protocol.MessageResult, err error) {
	call := c.startCall(ctx, protocol.MethodMessageSend)
	if call != nil {
		defer func() {
			if message != nil || err != nil {
				call.finishUnary(message, err)
			}
		}()
	}
	request := jsonrpc.NewRequest(protocol.MethodMessageSend, params.RPCID)
	paramsBytes, err := json.Marshal(params)
	if err != nil {
		return nil, fmt.Errorf("a2aClient.SendMessage: failed to marshal params: %w", err)
	}
	request.Params = paramsBytes
	message, err = c.doRequestAndDecodeMessage(ctx, request, call, opts...)
	if err != nil {
		return nil, fmt.Errorf("a2aClient.SendMessage: %w", err)
	}
	return message, nil
}

// GetTasks retrieves the status of a task using the tasks_get method.
func (c *A2AClient) GetTasks(ctx context.Context, params protocol.TaskQueryParams, opts ...RequestOption) (*protocol.Task, error) {
	request := jsonrpc.NewRequest(protocol.MethodTasksGet, params.RPCID)
	paramsBytes, err := json.Marshal(params)
	if err != nil {
		return nil, fmt.Errorf("a2aClient.GetTasks: failed to marshal params: %w", err)
	}
	request.Params = paramsBytes
	task, err := c.doRequestAndDecodeTask(ctx, request, opts...)
	if err != nil {
		return nil, fmt.Errorf("a2aClient.GetTasks: %w", err)
	}
	return task, nil
}

// CancelTasks cancels an in-progress task using the tasks/cancel method.
// It returns the task state immediately after the cancellation request.
func (c *A2AClient) CancelTasks(
	ctx context.Context,
	params protocol.TaskIDParams,
	opts ...RequestOption,
) (*protocol.Task, error) {
	request := jsonrpc.NewRequest(protocol.MethodTasksCancel, params.RPCID)
	paramsBytes, err := json.Marshal(params)
	if err != nil {
		return nil, fmt.Errorf("a2aClient.CancelTasks: failed to marshal params: %w", err)
	}
	request.Params = paramsBytes
	task, err := c.doRequestAndDecodeTask(ctx, request, opts...)
	if err != nil {
		return nil, fmt.Errorf("a2aClient.CancelTasks: %w", err)
	}
	return task, nil
}

// ResubscribeTask sends a message using tasks/resubscribe and returns a channel for receiving SSE events.
// It handles reconnecting to an SSE stream for an ongoing task after a previous connection was interrupted.
// The returned channel will be closed when the stream ends (task completion, error, or context cancellation).
func (c *A2AClient) ResubscribeTask(
	ctx context.Context,
	params protocol.TaskIDParams,
	opts ...RequestOption,
) (<-chan protocol.StreamingMessageEvent, error) {
	// Create the JSON-RPC request.
	paramsBytes, err := json.Marshal(params)
	if err != nil {
		return nil, fmt.Errorf("a2aClient.ResubscribeTask: failed to marshal params: %w", err)
	}
	resp, err := c.sendA2AStreamRequest(ctx, params.RPCID, protocol.MethodTasksResubscribe, paramsBytes, nil, opts...)
	if err != nil {
		return nil, fmt.Errorf("a2aClient.ResubscribeTask: failed to build stream request: %w", err)
	}
	// Create the channel to send events back to the caller.
	eventsChan := make(chan protocol.StreamingMessageEvent, c.channelSize) // Buffered channel.
	// Start a goroutine to read from the SSE stream.
	go c.processSSEStream(ctx, resp, params.ID, eventsChan, nil)
	return eventsChan, nil
}

// StreamMessage sends a message using message/stream and returns a channel for receiving SSE events.
// It handles setting up the SSE connection and parsing events.
// The returned channel will be closed when the stream ends (task completion, error, or context cancellation).
func (c *A2AClient) StreamMessage(
	ctx context.Context,
	params protocol.SendMessageParams,
	opts ...RequestOption,
) (_ <-chan protocol.StreamingMessageEvent, err error) {
	call := c.startCall(ctx, protocol.MethodMessageStream)
	if call != nil {
		defer func() {
			if err != nil {
				call.finish(err)
			}
		}()
	}
	// Create the JSON-RPC request.
	paramsBytes, err := json.Marshal(params)
	if err != nil {
		return nil, fmt.Errorf("a2aClient.StreamMessage: failed to marshal params: %w", err)
	}
	resp, err := c.sendA2AStreamRequest(ctx, params.RPCID, protocol.MethodMessageStream, paramsBytes, call, opts...)
	if err != nil {
		return nil, fmt.Errorf("a2aClient.StreamMessage: failed to build stream request: %w", err)
	}
	eventsChan := make(chan protocol.StreamingMessageEvent, c.channelSize) // Buffered channel.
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
) (_ *http.Response, err error) {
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
	requestCtx := ctx
	var cancelRequest context.CancelFunc
	if call != nil {
		requestCtx, cancelRequest = context.WithCancel(ctx)
		req = req.WithContext(requestCtx)
		defer func() {
			if err != nil {
				cancelRequest()
			}
		}()
	}
	// Set headers, including Accept for event stream.
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("Accept", "text/event-stream") // Crucial for SSE.
	if c.userAgent != "" {
		req.Header.Set("User-Agent", c.userAgent)
	}
	// Apply custom headers from request options
	for key, value := range cfg.headers {
		req.Header.Set(key, value)
	}
	log.Debugf("A2A Client Stream Request -> Method: %s, ID: %v, URL: %s", request.Method, request.ID, targetURL)

	resp, err := c.handleRequest(requestCtx, req, call)
	if err != nil {
		return nil, fmt.Errorf("a2aClient.sendA2AStreamRequest: http request failed: %w", err)
	}
	if resp == nil || resp.Body == nil {
		return nil, fmt.Errorf("a2aClient.sendA2AStreamRequest: unexpected nil response")
	}
	var requestContext context.Context
	if call != nil {
		requestContext = responseRequestContext(resp)
	}
	resp.Body = newCancelStreamBody(ctx, requestContext, resp.Body, cancelRequest)
	// Check for non-success HTTP status codes.
	// For SSE, a successful setup should result in 200 OK.
	if resp.StatusCode != http.StatusOK {
		// Read body for error details if possible.
		bodyBytes, readErr := io.ReadAll(resp.Body)
		call.addError(streamContextError(ctx, requestContext))
		_ = resp.Body.Close()
		call.addError(readErr)
		call.observeJSONRPCError(bodyBytes)
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("a2aClient.sendA2AStreamRequest: read error response: %w", err)
		}
		return nil, fmt.Errorf(
			"a2aClient.sendA2AStreamRequest: unexpected http status %d establishing stream: %s",
			resp.StatusCode, string(bodyBytes),
		)
	}
	// Check if the response is actually an event stream.
	if !strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		call.observeStreamSetupError(resp, cancelRequest)
		_ = resp.Body.Close()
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
	eventsChan chan<- protocol.StreamingMessageEvent,
	call *callObservation,
) {
	var requestContext context.Context
	var abort chan struct{}
	output := eventsChan
	if call != nil {
		requestContext = responseRequestContext(resp)
		if capacity := defaultStreamChannelSize - cap(eventsChan); capacity > 0 {
			ahead := make(chan protocol.StreamingMessageEvent, capacity)
			abort = make(chan struct{})
			go deliverStreamEvents(ctx, abort, ahead, eventsChan)
			output = ahead
		}
	}
	defer close(output)
	defer resp.Body.Close()

	reader := sse.NewEventReader(resp.Body, sse.WithBuffer(make([]byte, c.initialBufSize), c.maxBufSize))
	streamErr := readSSEStream(ctx, requestContext, reader, reqID, output, call)
	call.finishStream(streamErr, false)
	if abort != nil && streamTransportAborted(streamErr) {
		close(abort)
	}
}

func readSSEStream(
	ctx context.Context,
	requestContext context.Context,
	reader *sse.EventReader,
	reqID string,
	eventsChan chan<- protocol.StreamingMessageEvent,
	call *callObservation,
) error {
	var requestDone <-chan struct{}
	if requestContext != nil {
		requestDone = requestContext.Done()
	}
	log.Debugf("SSE Processor started for request %s", reqID)
	for {
		select {
		case <-ctx.Done():
			log.Debugf("SSE context canceled for request %s: %v", reqID, ctx.Err())
			return ctx.Err()
		case <-requestDone:
			return streamContextError(ctx, requestContext)
		default:
		}

		eventBytes, eventType, err := reader.ReadEvent()
		if err != nil {
			if ctxErr := streamContextError(ctx, requestContext); ctxErr != nil {
				log.Debugf("SSE canceled for request %s: %v", reqID, ctxErr)
				return ctxErr
			}
			if err == io.EOF {
				// A non-nil slice, even if empty, marks a truncated event.
				if eventBytes != nil {
					return io.ErrUnexpectedEOF
				}
				log.Debugf("SSE stream ended (EOF) for request %s", reqID)
				return nil
			}
			if errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "connection reset by peer") {
				log.Debugf("Client disconnected from SSE stream for request %s", reqID)
			} else {
				log.Errorf("Error reading SSE stream for request %s: %v", reqID, err)
			}
			return err
		}
		if len(eventBytes) == 0 {
			continue
		}
		if eventType == protocol.EventClose {
			log.Debugf("Received explicit '%s' event from server for request %s", eventType, reqID)
			return streamContextError(ctx, requestContext)
		}

		var jsonRPCResponse jsonrpc.RawResponse
		if err := json.Unmarshal(eventBytes, &jsonRPCResponse); err == nil && jsonRPCResponse.JSONRPC == jsonrpc.Version {
			log.Debugf("Received JSON-RPC wrapped event for request %s. Type: %s", reqID, eventType)
			if jsonRPCResponse.Error != nil {
				call.skipStreamEvent(jsonRPCResponse.Error)
				log.Errorf("JSON-RPC error in SSE event for request %s: %v", reqID, jsonRPCResponse.Error)
				continue
			}
			eventBytes = jsonRPCResponse.Result
		}

		event, err := unmarshalSSEEvent(eventBytes, eventType)
		if err != nil {
			call.skipStreamEvent(err)
			log.Errorf("Error unmarshaling event for request:%s data:%s, error:%v", reqID, string(eventBytes), err)
			continue
		}

		call.observeStreamEvent(event)
		log.Debugf("Received event for task %s: %v", reqID, event)
		select {
		case eventsChan <- event:
		case <-ctx.Done():
			return ctx.Err()
		case <-requestDone:
			return streamContextError(ctx, requestContext)
		}
	}
}

func unmarshalSSEEvent(eventBytes []byte, _ string) (protocol.StreamingMessageEvent, error) {
	var result protocol.StreamingMessageEvent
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
	call *callObservation,
	opts ...RequestOption,
) (*protocol.MessageResult, error) {
	fullResponse, err := c.doRequest(ctx, request, call, opts...)
	if err != nil {
		return nil, err
	}
	if fullResponse.Error != nil {
		return nil, fullResponse.Error
	}
	if len(fullResponse.Result) == 0 {
		return nil, fmt.Errorf("rpc response missing required 'result' field for id %v", request.ID)
	}
	messageResp := &protocol.MessageResult{}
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
	// Construct the target URL using the base URL.
	// Assume the RPC endpoint is at the root of the baseURL.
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
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("Accept", "application/json")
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
	request := jsonrpc.NewRequest(protocol.MethodTasksPushNotificationConfigSet, params.RPCID)
	paramsBytes, err := json.Marshal(params)
	if err != nil {
		return nil, fmt.Errorf("a2aClient.SetPushNotification: failed to marshal params: %w", err)
	}
	request.Params = paramsBytes

	// Perform the HTTP request and basic JSON unmarshaling
	fullResponse, err := c.doRequest(ctx, request, nil, opts...)
	if err != nil {
		return nil, fmt.Errorf("a2aClient.SetPushNotification: %w", err)
	}

	// Check for JSON-RPC level error included in the response
	if fullResponse.Error != nil {
		return nil, fullResponse.Error
	}

	// Check if the result field is missing
	if len(fullResponse.Result) == 0 {
		return nil, fmt.Errorf("rpc response missing required 'result' field for id %v", request.ID)
	}

	// Unmarshal the result into a TaskPushNotificationConfig
	config := &protocol.TaskPushNotificationConfig{}
	if err := json.Unmarshal(fullResponse.Result, config); err != nil {
		return nil, fmt.Errorf(
			"failed to unmarshal push notification config: %w. Raw result: %s",
			err, string(fullResponse.Result),
		)
	}

	return config, nil
}

// GetPushNotification retrieves the push notification configuration for a task.
func (c *A2AClient) GetPushNotification(
	ctx context.Context,
	params protocol.TaskIDParams,
	opts ...RequestOption,
) (*protocol.TaskPushNotificationConfig, error) {
	request := jsonrpc.NewRequest(protocol.MethodTasksPushNotificationConfigGet, params.RPCID)
	paramsBytes, err := json.Marshal(params)
	if err != nil {
		return nil, fmt.Errorf("a2aClient.GetPushNotification: failed to marshal params: %w", err)
	}
	request.Params = paramsBytes

	// Perform the HTTP request and basic JSON unmarshaling
	fullResponse, err := c.doRequest(ctx, request, nil, opts...)
	if err != nil {
		return nil, fmt.Errorf("a2aClient.GetPushNotification: %w", err)
	}

	// Check for JSON-RPC level error included in the response
	if fullResponse.Error != nil {
		return nil, fullResponse.Error
	}

	// Check if the result field is missing
	if len(fullResponse.Result) == 0 {
		return nil, fmt.Errorf("rpc response missing required 'result' field for id %v", request.ID)
	}

	// Unmarshal the result into a TaskPushNotificationConfig
	config := &protocol.TaskPushNotificationConfig{}
	if err := json.Unmarshal(fullResponse.Result, config); err != nil {
		return nil, fmt.Errorf(
			"failed to unmarshal push notification config: %w. Raw result: %s",
			err, string(fullResponse.Result),
		)
	}

	return config, nil
}

// GetAgentCard retrieves the public agent card from the A2A server.
// This is a standard HTTP GET request, not a JSON-RPC call.
//
// agentCardURL supports three modes:
//   - Empty string "": Uses baseURL + standard paths with fallback
//     (tries baseURL + /.well-known/agent-card.json first,
//     then falls back to baseURL + /.well-known/agent.json)
//   - Relative path: Uses baseURL + agentCardURL + standard paths with fallback
//     (e.g., "/api" -> baseURL/api/.well-known/agent-card.json, then baseURL/api/.well-known/agent.json)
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

		// Relative path: resolve against baseURL to create new base
		baseForCard = *c.baseURL.ResolveReference(parsedURL)
	}

	// Try the new path first (A2A spec v0.2.5+)
	newPathURL := baseForCard
	newPathURL.Path = path.Join(baseForCard.Path, protocol.AgentCardPath)
	card, err := c.getAgentCardFromURL(ctx, newPathURL.String(), opts...)
	if err == nil {
		return card, nil
	}

	// Log the first attempt failure
	log.Debugf("A2A Client GetAgentCard: failed to fetch from %s: %v, trying fallback path", newPathURL.String(), err)

	// Fallback to the old path for backward compatibility
	oldPathURL := baseForCard
	oldPathURL.Path = path.Join(baseForCard.Path, protocol.OldAgentCardPath)
	card, fallbackErr := c.getAgentCardFromURL(ctx, oldPathURL.String(), opts...)
	if fallbackErr == nil {
		log.Debugf("A2A Client GetAgentCard: successfully fetched from fallback path %s", oldPathURL.String())
		return card, nil
	}

	// Both attempts failed, return the original error
	return nil, fmt.Errorf("a2aClient.GetAgentCard: failed to fetch agent card from both %s and %s: %w",
		newPathURL.String(), oldPathURL.String(), err)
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
	req.Header.Set("Accept", "application/json")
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
	request := jsonrpc.NewRequest(protocol.MethodAgentAuthenticatedExtendedCard, "")
	fullResponse, err := c.doRequest(ctx, request, nil, opts...)
	if err != nil {
		return nil, fmt.Errorf("a2aClient.GetExtendedCard: %w", err)
	}
	if fullResponse.Error != nil {
		return nil, fullResponse.Error
	}
	if len(fullResponse.Result) == 0 {
		return nil, fmt.Errorf("rpc response missing required 'result' field for id %v", request.ID)
	}
	extendedCard := &server.AgentCard{}
	if err := json.Unmarshal(fullResponse.Result, extendedCard); err != nil {
		return nil, fmt.Errorf("failed to unmarshal extended card: %w. Raw result: %s", err, string(fullResponse.Result))
	}
	return extendedCard, nil
}

// httpRequestHandler is the HTTP request handler for a2a client.
type httpRequestHandler struct {
}

// Handle is the HTTP request handler for a2a client.
func (h *httpRequestHandler) Handle(
	ctx context.Context,
	client *http.Client,
	req *http.Request,
) (*http.Response, error) {
	var err error
	var resp *http.Response
	defer func() {
		if err != nil && resp != nil {
			resp.Body.Close()
		}
	}()

	if client == nil {
		return nil, fmt.Errorf("a2aClient.httpRequestHandler: http client is nil")
	}

	resp, err = client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("a2aClient.httpRequestHandler: http request failed: %w", err)
	}

	return resp, nil
}
