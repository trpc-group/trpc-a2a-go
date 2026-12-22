// Tencent is pleased to support the open source community by making trpc-a2a-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-a2a-go is licensed under the Apache License Version 2.0.

package server

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2asrv"
)

const (
	defaultJSONRPCPath = "/invoke"
	defaultRESTPrefix  = "/"
	defaultReadTimeout = 60 * time.Second
	defaultIdleTimeout = 120 * time.Second
)

// options holds build-time configuration for constructing a [Server] in [New].
type options struct {
	// Protocol bindings. At least one of JSON-RPC or REST must be enabled.
	jsonRPCEnabled bool   // Mounts the official JSON-RPC handler when true.
	jsonRPCPath    string // HTTP path for JSON-RPC (default "/invoke").
	restEnabled    bool   // Mounts the official HTTP+JSON (REST) handler when true.
	restPrefix     string // URL prefix for REST (default "/"; non-root prefixes are stripped).

	// CORS settings applied to JSON-RPC and REST endpoints (Agent Card uses official CORS).
	cors corsOptions

	// HTTP server and SSE timeouts.
	readTimeout  time.Duration // HTTP request read timeout.
	writeTimeout time.Duration // HTTP response write timeout; 0 disables it to avoid cutting long SSE streams.
	idleTimeout  time.Duration // HTTP keep-alive idle timeout.
	sseKeepAlive time.Duration // Periodic SSE keep-alive comment interval; <= 0 disables keep-alive.
}

type corsOptions struct {
	enabled        bool     // Enables CORS headers and OPTIONS preflight handling.
	useAllowlist   bool     // True enforces allowedOrigins; false allows "*".
	allowedOrigins []string // Explicit origin allowlist when useAllowlist is true.
}

func defaultOptions() options {
	return options{
		jsonRPCEnabled: true,
		jsonRPCPath:    defaultJSONRPCPath,
		restEnabled:    true,
		restPrefix:     defaultRESTPrefix,
		readTimeout:    defaultReadTimeout,
		idleTimeout:    defaultIdleTimeout,
	}
}

// Option configures a [Server].
type Option func(*options)

// WithJSONRPCEnabled enables or disables the JSON-RPC protocol binding.
// Enabled by default. At least one of JSON-RPC or REST must remain enabled.
func WithJSONRPCEnabled(enabled bool) Option {
	return func(o *options) {
		o.jsonRPCEnabled = enabled
	}
}

// WithJSONRPCPath overrides the HTTP path used for the JSON-RPC endpoint.
// Defaults to "/invoke". Ignored when JSON-RPC is disabled.
func WithJSONRPCPath(path string) Option {
	return func(o *options) {
		o.jsonRPCPath = path
	}
}

// WithRESTEnabled enables or disables the HTTP+JSON (REST) protocol binding.
// Enabled by default. At least one of JSON-RPC or REST must remain enabled.
func WithRESTEnabled(enabled bool) Option {
	return func(o *options) {
		o.restEnabled = enabled
	}
}

// WithRESTPrefix configures the URL path prefix where the official HTTP+JSON
// (REST) handler is mounted. Defaults to "/" (mounted directly at the root).
// When set to a non-root prefix such as "/a2a", the prefix is stripped with
// [http.StripPrefix] before forwarding to the official REST handler.
// Ignored when REST is disabled.
func WithRESTPrefix(prefix string) Option {
	return func(o *options) {
		o.restPrefix = prefix
	}
}

// WithReadTimeout sets the HTTP server read timeout. Defaults to 60s.
func WithReadTimeout(d time.Duration) Option {
	return func(o *options) {
		o.readTimeout = d
	}
}

// WithWriteTimeout sets the HTTP server write timeout.
//
// Note that net/http applies WriteTimeout to the entire response write
// duration, including long-lived SSE streams. It defaults to 0 (disabled) so
// streaming tasks are not terminated prematurely; manage execution timeouts
// through the request context instead.
func WithWriteTimeout(d time.Duration) Option {
	return func(o *options) {
		o.writeTimeout = d
	}
}

// WithIdleTimeout sets the HTTP server idle keep-alive timeout. Defaults to 120s.
func WithIdleTimeout(d time.Duration) Option {
	return func(o *options) {
		o.idleTimeout = d
	}
}

// WithSSEKeepAlive enables periodic SSE keep-alive comments at the specified
// interval to prevent intermediate proxies or gateways from closing idle streams.
// A value of 0 disables keep-alive (default); negative values are rejected.
func WithSSEKeepAlive(interval time.Duration) Option {
	return func(o *options) {
		o.sseKeepAlive = interval
	}
}

// WithCORSEnabled enables or disables CORS headers and preflight (OPTIONS)
// handling on the JSON-RPC and REST endpoints. Disabled by default; the
// public Agent Card endpoint already serves official CORS headers.
//
// When enabled without [WithCORSAllowedOrigins], Access-Control-Allow-Origin
// defaults to "*". For browser-facing production deployments, prefer
// [WithCORSAllowedOrigins] to restrict origins explicitly.
func WithCORSEnabled(enabled bool) Option {
	return func(o *options) {
		o.cors.enabled = enabled
	}
}

// WithCORSAllowedOrigins enables CORS on the JSON-RPC and REST endpoints for
// the specified origin allowlist (for example "https://app.example.com").
// Passing "*" allows any origin without credentials. Passing an empty list or
// blank origin fails server construction.
func WithCORSAllowedOrigins(origins ...string) Option {
	return func(o *options) {
		o.cors.enabled = true
		o.cors.useAllowlist = true
		o.cors.allowedOrigins = append([]string(nil), origins...)
	}
}

func validateOptions(cfg options) error {
	if !cfg.jsonRPCEnabled && !cfg.restEnabled {
		return errors.New("server: at least one protocol binding (JSON-RPC or REST) must be enabled")
	}
	if cfg.jsonRPCEnabled {
		if err := validateJSONRPCPath(cfg.jsonRPCPath); err != nil {
			return err
		}
	}
	if cfg.restEnabled {
		if err := validateRESTPrefix(cfg.restPrefix); err != nil {
			return err
		}
	}
	if cfg.jsonRPCEnabled && cfg.restEnabled && overlapsRESTSpace(cfg.jsonRPCPath, cfg.restPrefix) {
		return fmt.Errorf("server: jsonrpc path %q conflicts with REST route space under prefix %q", cfg.jsonRPCPath, cfg.restPrefix)
	}
	if cfg.cors.useAllowlist {
		if len(cfg.cors.allowedOrigins) == 0 {
			return errors.New("server: cors allowed origins must not be empty")
		}
		for _, origin := range cfg.cors.allowedOrigins {
			if strings.TrimSpace(origin) == "" {
				return errors.New("server: cors allowed origin must not be empty")
			}
		}
	}
	if cfg.readTimeout < 0 {
		return errors.New("server: read timeout must not be negative")
	}
	if cfg.writeTimeout < 0 {
		return errors.New("server: write timeout must not be negative")
	}
	if cfg.idleTimeout < 0 {
		return errors.New("server: idle timeout must not be negative")
	}
	if cfg.sseKeepAlive < 0 {
		return errors.New("server: sse keep-alive interval must not be negative")
	}
	return nil
}

func validateHTTPPath(name, path string) error {
	if path == "" {
		return fmt.Errorf("server: %s must not be empty", name)
	}
	if !strings.HasPrefix(path, "/") {
		return fmt.Errorf("server: %s %q must start with '/'", name, path)
	}
	// ServeMux treats braces as wildcard syntax and unescapes percent-encoded
	// path segments before matching. Server endpoints are fixed literal paths,
	// so reject both forms instead of allowing ambiguous or panicking patterns.
	if strings.ContainsAny(path, " \t\r\n?#{}%") {
		return fmt.Errorf("server: %s %q contains invalid characters", name, path)
	}
	if path == a2asrv.WellKnownAgentCardPath {
		return fmt.Errorf("server: %s must not conflict with %s", name, a2asrv.WellKnownAgentCardPath)
	}
	return nil
}

func validateJSONRPCPath(path string) error {
	if err := validateHTTPPath("jsonrpc path", path); err != nil {
		return err
	}
	if path == "/" {
		return errors.New("server: jsonrpc path must not be \"/\"")
	}
	return nil
}

func validateRESTPrefix(prefix string) error {
	if err := validateHTTPPath("rest prefix", prefix); err != nil {
		return err
	}
	if prefix != "/" && strings.HasSuffix(prefix, "/") {
		return fmt.Errorf("server: rest prefix %q must not end with '/'", prefix)
	}
	return nil
}

func overlapsRESTSpace(jsonRPCPath, restPrefix string) bool {
	if restPrefix != "/" {
		return jsonRPCPath == restPrefix || strings.HasPrefix(jsonRPCPath, restPrefix+"/")
	}
	// Keep this namespace list in sync with the routes registered by
	// a2asrv.NewRESTHandler in the pinned official SDK v2.5.0. The SDK keeps
	// its path builders internal, so these route spaces cannot be imported.
	switch {
	case jsonRPCPath == "/message:send",
		jsonRPCPath == "/message:stream",
		jsonRPCPath == "/tasks",
		strings.HasPrefix(jsonRPCPath, "/tasks/"),
		jsonRPCPath == "/extendedAgentCard":
		return true
	default:
		return false
	}
}
