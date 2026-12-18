// Tencent is pleased to support the open source community by making trpc-a2a-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-a2a-go is licensed under the Apache License Version 2.0.

package client

import (
	"context"
	"net/http"
	"time"

	"golang.org/x/oauth2"
	"trpc.group/trpc-go/trpc-a2a-go/auth"
)

// Option is a functional option type for configuring the A2AClient.
type Option func(*A2AClient)

// HTTPReqHandler is a custom HTTP request handler for a2a client.
//
// When the handler receives an HTTP response for the send request
// (message/send or message/stream) and reports an error for its status, it
// should return that response together with the error, as in
// "return response, err". Call completion observation uses the returned
// response status when the SDK cannot correlate the Send POST at the transport
// layer. The response body may be closed before returning; the client also
// closes any non-nil response body returned with an error. Returning a nil
// response with an error leaves HTTPStatus zero when the transport could not
// observe the Send POST.
//
// For streaming requests, the returned response body (including error responses)
// must support Close being called concurrently with Read. Close must unblock a
// pending Read so that request cancellation can finish. Handlers and middleware
// that wrap response bodies must preserve these properties; implementing
// io.ReadCloser alone, such as io.NopCloser around a blocking reader, is not enough.
type HTTPReqHandler interface {
	Handle(ctx context.Context, client *http.Client, req *http.Request) (*http.Response, error)
}

// Middleware wraps an HTTPReqHandler with additional request behavior.
// When configured with WithMiddleware, Wrap is called once when the A2AClient
// is constructed. The returned handler may be called concurrently and must be
// safe for concurrent use.
type Middleware interface {
	Wrap(next HTTPReqHandler) HTTPReqHandler
}

// MiddlewareChain represents HTTP request middleware that can be composed.
type MiddlewareChain []Middleware

// Wrap applies the chain to handler. Middleware is applied in reverse order,
// so the first middleware in the chain becomes the outermost wrapper. Nil
// middleware is ignored.
func (chain MiddlewareChain) Wrap(handler HTTPReqHandler) HTTPReqHandler {
	for i := len(chain) - 1; i >= 0; i-- {
		if chain[i] == nil {
			continue
		}
		handler = chain[i].Wrap(handler)
	}
	return handler
}

// WithHTTPClient sets a custom http.Client for the A2AClient.
func WithHTTPClient(client *http.Client) Option {
	return func(c *A2AClient) {
		if client != nil {
			c.httpClient = client
		}
	}
}

// WithChannelSize sets the size of the channel for the EventReader.
// The default value is 1024.
func WithChannelSize(channelSize int) Option {
	return func(c *A2AClient) {
		c.channelSize = channelSize
	}
}

// WithBuffer configures the buffer for the EventReader.
// It sets the initial buffer size and the maximum buffer size.
func WithBuffer(initialBufSize, maxBufSize int) Option {
	return func(c *A2AClient) {
		c.initialBufSize = initialBufSize
		c.maxBufSize = maxBufSize
	}
}

// WithTimeout sets the timeout for the underlying http.Client.
// If a custom client was provided via WithHTTPClient, this modifies its timeout.
func WithTimeout(timeout time.Duration) Option {
	return func(c *A2AClient) {
		if timeout > 0 && c.httpClient != nil {
			c.httpClient.Timeout = timeout
		}
	}
}

// WithUserAgent sets a custom User-Agent header for requests.
func WithUserAgent(userAgent string) Option {
	return func(c *A2AClient) {
		c.userAgent = userAgent
	}
}

// Authentication options

// WithJWTAuth configures the client to use JWT authentication.
func WithJWTAuth(secret []byte, audience, issuer string, lifetime time.Duration) Option {
	return func(c *A2AClient) {
		provider := auth.NewJWTAuthProvider(secret, audience, issuer, lifetime)
		c.authProvider = provider
		c.httpClient = provider.ConfigureClient(c.httpClient)
	}
}

// WithAPIKeyAuth configures the client to use API key authentication.
func WithAPIKeyAuth(apiKey, headerName string) Option {
	return func(c *A2AClient) {
		provider := auth.NewAPIKeyAuthProvider(make(map[string]string), headerName)
		provider.SetClientAPIKey(apiKey)
		c.authProvider = provider
		c.httpClient = provider.ConfigureClient(c.httpClient)
	}
}

// WithOAuth2ClientCredentials configures the client to use OAuth2 client credentials flow.
func WithOAuth2ClientCredentials(clientID, clientSecret, tokenURL string, scopes []string) Option {
	return func(c *A2AClient) {
		provider := auth.NewOAuth2ClientCredentialsProvider(
			clientID,
			clientSecret,
			tokenURL,
			scopes,
		)
		c.authProvider = provider
		c.httpClient = provider.ConfigureClient(c.httpClient)
	}
}

// WithOAuth2TokenSource configures the client to use a custom OAuth2 token source.
func WithOAuth2TokenSource(config *oauth2.Config, tokenSource oauth2.TokenSource) Option {
	return func(c *A2AClient) {
		provider := auth.NewOAuth2AuthProviderWithConfig(config, "", "")
		provider.SetTokenSource(tokenSource)
		c.authProvider = provider
		c.httpClient = provider.ConfigureClient(c.httpClient)
	}
}

// WithAuthProvider allows using a custom auth provider that implements the ClientProvider interface.
func WithAuthProvider(provider auth.ClientProvider) Option {
	return func(c *A2AClient) {
		c.authProvider = provider
		c.httpClient = provider.ConfigureClient(c.httpClient)
	}
}

// WithHTTPReqHandler sets the terminal HTTP request handler for the A2AClient.
// HTTP request middleware is applied around this handler after all client
// options have been processed.
// Custom streaming response bodies must satisfy the concurrent Read/Close and
// read-unblocking requirements documented on HTTPReqHandler.
func WithHTTPReqHandler(handler HTTPReqHandler) Option {
	return func(c *A2AClient) {
		c.httpReqHandler = handler
	}
}

// WithMiddleware adds HTTP request middleware to the A2AClient.
// Multiple middleware are applied in registration order, with the first
// middleware becoming the outermost wrapper. Nil middleware is ignored.
func WithMiddleware(middlewares ...Middleware) Option {
	return func(c *A2AClient) {
		c.middlewares = append(c.middlewares, middlewares...)
	}
}

// WithCallCompletionCallback reports one observation per SendMessage or
// StreamMessage call. A nil callback disables observation (the default).
//
// The callback runs inline in the caller for unary calls and stream setup
// failures, or in the SSE reader for established streams. The reader reports
// a Task round end before handing the corresponding event to the caller.
// The callback must be safe for concurrent use and return promptly without
// waiting for stream events. Agent Card lookup, task operations, and
// resubscription do not generate observations.
func WithCallCompletionCallback(callback func(context.Context, CallCompletion)) Option {
	return func(c *A2AClient) {
		c.callCompletionCallback = callback
	}
}

// RequestOption is a functional option type for configuring individual requests.
type RequestOption func(*requestConfig)

// requestConfig holds per-request configuration.
type requestConfig struct {
	headers map[string]string
}

// WithRequestHeaders sets custom HTTP headers for a single request.
// These headers will be added to the specific request only.
// If a header key already exists (e.g., Content-Type, Accept), it will be overwritten.
//
// Example:
//
//	client.SendMessage(ctx, params, client.WithRequestHeaders(map[string]string{
//	    "X-Request-ID": "12345",
//	    "X-Custom-Header": "value",
//	}))
func WithRequestHeaders(headers map[string]string) RequestOption {
	return func(rc *requestConfig) {
		if rc.headers == nil {
			rc.headers = make(map[string]string)
		}
		for k, v := range headers {
			rc.headers[k] = v
		}
	}
}

// WithRequestHeader sets a single custom HTTP header for a single request.
// This is a convenience function for setting one header at a time.
//
// Example:
//
//	client.SendMessage(ctx, params, client.WithRequestHeader("X-Request-ID", "12345"))
func WithRequestHeader(key, value string) RequestOption {
	return func(rc *requestConfig) {
		if rc.headers == nil {
			rc.headers = make(map[string]string)
		}
		rc.headers[key] = value
	}
}
