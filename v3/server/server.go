// Tencent is pleased to support the open source community by making trpc-a2a-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-a2a-go is licensed under the Apache License Version 2.0.

// Package server provides the tRPC HTTP server wrapper for the official A2A Go SDK.
package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
)

var (
	errServerAlreadyStarted = errors.New("server: already started")
	errServerAlreadyStopped = errors.New("server: already stopped")
)

// Server wraps the official A2A RequestHandler and protocol bindings with tRPC
// HTTP lifecycle management.
type Server struct {
	requestHandler a2asrv.RequestHandler
	handler        http.Handler

	readTimeout  time.Duration
	writeTimeout time.Duration
	idleTimeout  time.Duration

	mu         sync.Mutex
	httpServer *http.Server
	started    bool
	stopped    bool
}

// New constructs a Server backed by the official A2A RequestHandler, serving
// the Agent Card at "/.well-known/agent-card.json", and by default enabling
// both JSON-RPC requests at the configured path (default "/invoke") and
// HTTP+JSON (REST) requests at the configured prefix (default "/"). Use
// [WithJSONRPCEnabled] and [WithRESTEnabled] to expose only one binding.
func New(executor a2asrv.AgentExecutor, card *a2a.AgentCard, opts ...Option) (*Server, error) {
	if isNilExecutor(executor) {
		return nil, errors.New("server: executor must not be nil")
	}
	if card == nil {
		return nil, errors.New("server: agent card must not be nil")
	}

	cfg := defaultOptions()
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	if err := validateOptions(cfg); err != nil {
		return nil, err
	}

	requestHandler := a2asrv.NewHandler(executor)

	var transportOpts []a2asrv.TransportOption
	if cfg.sseKeepAlive > 0 {
		transportOpts = append(transportOpts, a2asrv.WithTransportKeepAlive(cfg.sseKeepAlive))
	}

	mux := http.NewServeMux()
	mux.Handle(a2asrv.WellKnownAgentCardPath, a2asrv.NewStaticAgentCardHandler(card))
	if cfg.jsonRPCEnabled {
		rpcHandler := a2asrv.NewJSONRPCHandler(requestHandler, transportOpts...)
		if cfg.cors.enabled {
			rpcHandler = wrapCORS(rpcHandler, cfg.cors)
		}
		mux.Handle(cfg.jsonRPCPath, rpcHandler)
	}

	if cfg.restEnabled {
		restHandler := a2asrv.NewRESTHandler(requestHandler, transportOpts...)
		if cfg.cors.enabled {
			restHandler = wrapCORS(restHandler, cfg.cors)
		}
		if cfg.restPrefix == "/" {
			mux.Handle("/", restHandler)
		} else {
			mux.Handle(cfg.restPrefix+"/", http.StripPrefix(cfg.restPrefix, restHandler))
		}
	}

	return &Server{
		requestHandler: requestHandler,
		handler:        mux,
		readTimeout:    cfg.readTimeout,
		writeTimeout:   cfg.writeTimeout,
		idleTimeout:    cfg.idleTimeout,
	}, nil
}

// Handler returns the HTTP handler for embedding into an existing http.Server.
func (s *Server) Handler() http.Handler {
	return s.handler
}

// Start listens on address and serves A2A requests until Stop is called or a
// fatal listener error occurs. Calling Stop causes Start to return nil after
// active connections drain.
func (s *Server) Start(address string) error {
	if strings.TrimSpace(address) == "" {
		return errors.New("server: address must not be empty")
	}

	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return errServerAlreadyStopped
	}
	if s.started {
		s.mu.Unlock()
		return errServerAlreadyStarted
	}

	ln, err := net.Listen("tcp", address)
	if err != nil {
		s.mu.Unlock()
		return fmt.Errorf("server: listen %s: %w", address, err)
	}

	httpSrv := &http.Server{
		Addr:         address,
		Handler:      s.handler,
		ReadTimeout:  s.readTimeout,
		WriteTimeout: s.writeTimeout,
		IdleTimeout:  s.idleTimeout,
	}
	s.httpServer = httpSrv
	s.started = true
	s.mu.Unlock()

	if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("server: serve: %w", err)
	}
	return nil
}

// Stop gracefully shuts down the HTTP server, waiting for in-flight requests to
// finish until ctx expires. Calling Stop on an unstarted or already-stopped
// server is safe and prevents future Start calls.
func (s *Server) Stop(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	s.mu.Lock()
	s.stopped = true
	httpSrv := s.httpServer
	s.mu.Unlock()

	if httpSrv == nil {
		return nil
	}
	return httpSrv.Shutdown(ctx)
}

func isNilExecutor(executor a2asrv.AgentExecutor) bool {
	if executor == nil {
		return true
	}
	v := reflect.ValueOf(executor)
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Func, reflect.Map, reflect.Slice, reflect.Chan:
		return v.IsNil()
	default:
		return false
	}
}

func wrapCORS(next http.Handler, cfg corsOptions) http.Handler {
	allowAll := !cfg.useAllowlist || slices.Contains(cfg.allowedOrigins, "*")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		originAllowed := origin != "" && (allowAll || slices.Contains(cfg.allowedOrigins, origin))
		if allowAll && origin != "" {
			w.Header().Set("Access-Control-Allow-Origin", "*")
		} else {
			w.Header().Add("Vary", "Origin")
			if originAllowed {
				w.Header().Set("Access-Control-Allow-Origin", origin)
				w.Header().Set("Access-Control-Allow-Credentials", "true")
			}
		}

		if r.Method == http.MethodOptions && originAllowed {
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, A2A-Version, A2A-Extensions")
			w.Header().Set("Access-Control-Max-Age", "86400")
			w.WriteHeader(http.StatusNoContent)
			return
		}

		next.ServeHTTP(w, r)
	})
}
