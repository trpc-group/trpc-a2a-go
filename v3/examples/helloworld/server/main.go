// Tencent is pleased to support the open source community by making trpc-a2a-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-a2a-go is licensed under the Apache License Version 2.0.

// Package main provides a minimal helloworld A2A server built on
// trpc-a2a-go/v3 and the official a2a-go SDK, serving JSON-RPC and/or REST
// bindings from a single RequestHandler.
package main

import (
	"context"
	"flag"
	"fmt"
	"iter"
	"log"
	"net"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"

	"trpc.group/trpc-go/trpc-a2a-go/v3/server"
)

type manualTranslatorExecutor struct {
	chapterDelay time.Duration
}

var _ a2asrv.AgentExecutor = (*manualTranslatorExecutor)(nil)

func (e *manualTranslatorExecutor) Execute(ctx context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		input := extractText(execCtx.Message)

		// Short prompt -> direct Message reply (no Task created).
		if !strings.HasPrefix(input, "manual:") {
			reply := a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart("translated: "+input))
			yield(reply, nil)
			return
		}

		// Long manual -> stateful streaming Task with incremental Artifact chunks.
		if execCtx.StoredTask == nil {
			if !yield(a2a.NewSubmittedTask(execCtx, execCtx.Message), nil) {
				return
			}
		}
		if !yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateWorking, nil), nil) {
			return
		}

		body := strings.TrimSpace(strings.TrimPrefix(input, "manual:"))
		chapters := strings.Split(body, "|")
		if len(chapters) == 0 || (len(chapters) == 1 && chapters[0] == "") {
			chapters = []string{"Chapter 1", "Chapter 2"}
		}

		var artifactID a2a.ArtifactID
		for i, ch := range chapters {
			if i > 0 && e.chapterDelay > 0 {
				select {
				case <-ctx.Done():
					return
				case <-time.After(e.chapterDelay):
				}
			}
			part := a2a.NewTextPart(fmt.Sprintf("translated[%s]", strings.TrimSpace(ch)))
			var ev *a2a.TaskArtifactUpdateEvent
			if artifactID == "" {
				ev = a2a.NewArtifactEvent(execCtx, part)
				artifactID = ev.Artifact.ID
			} else {
				ev = a2a.NewArtifactUpdateEvent(execCtx, artifactID, part)
			}
			if !yield(ev, nil) {
				return
			}
		}

		yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCompleted, nil), nil)
	}
}

func (e *manualTranslatorExecutor) Cancel(_ context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCanceled, nil), nil)
	}
}

func extractText(msg *a2a.Message) string {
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

// resolveBaseURL converts wildcard listen addresses such as ":8080" or
// "0.0.0.0:8080" into a client-reachable loopback URL for the Agent Card.
func resolveBaseURL(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "http://" + addr
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port)
}

func main() {
	addr := flag.String("addr", "127.0.0.1:8080", "HTTP listen address")
	enableJSONRPC := flag.Bool("enable-jsonrpc", true, "Enable JSON-RPC protocol binding")
	jsonRPCPath := flag.String("jsonrpc-path", "/invoke", "JSON-RPC endpoint path")
	enableREST := flag.Bool("enable-rest", true, "Enable HTTP+JSON (REST) protocol binding")
	restPrefix := flag.String("rest-prefix", "/", "HTTP+JSON (REST) mount prefix")
	enableCORS := flag.Bool("cors", false, "Enable permissive CORS headers and OPTIONS preflight for browser clients")
	chapterDelay := flag.Duration("chapter-delay", 300*time.Millisecond, "Simulated delay between manual chapters")
	flag.Parse()

	baseURL := resolveBaseURL(*addr)
	restURL := baseURL
	if *restPrefix != "/" {
		restURL = baseURL + *restPrefix
	}

	var interfaces []*a2a.AgentInterface
	if *enableJSONRPC {
		interfaces = append(interfaces, a2a.NewAgentInterface(baseURL+*jsonRPCPath, a2a.TransportProtocolJSONRPC))
	}
	if *enableREST {
		interfaces = append(interfaces, a2a.NewAgentInterface(restURL, a2a.TransportProtocolHTTPJSON))
	}

	card := &a2a.AgentCard{
		Name:               "manual-translator",
		Description:        "Minimal A2A v1.0 example serving JSON-RPC and/or REST bindings",
		Version:            "1.0.0",
		DefaultInputModes:  []string{"text/plain"},
		DefaultOutputModes: []string{"text/plain"},
		Capabilities: a2a.AgentCapabilities{
			Streaming: true,
		},
		SupportedInterfaces: interfaces,
	}

	exec := &manualTranslatorExecutor{chapterDelay: *chapterDelay}
	srv, err := server.New(
		exec,
		card,
		server.WithJSONRPCEnabled(*enableJSONRPC),
		server.WithJSONRPCPath(*jsonRPCPath),
		server.WithRESTEnabled(*enableREST),
		server.WithRESTPrefix(*restPrefix),
		server.WithCORSEnabled(*enableCORS),
		server.WithSSEKeepAlive(15*time.Second),
	)
	if err != nil {
		log.Fatalf("create server: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		var bindings []string
		if *enableJSONRPC {
			bindings = append(bindings, fmt.Sprintf("jsonrpc: %s%s", baseURL, *jsonRPCPath))
		}
		if *enableREST {
			bindings = append(bindings, fmt.Sprintf("rest: %s", restURL))
		}
		log.Printf("listening on %s (card: %s%s, %s, cors: %v)",
			*addr, baseURL, a2asrv.WellKnownAgentCardPath, strings.Join(bindings, ", "), *enableCORS)
		errCh <- srv.Start(*addr)
	}()

	select {
	case err := <-errCh:
		if err != nil {
			log.Fatalf("server exited with error: %v", err)
		}
	case <-ctx.Done():
		log.Println("shutting down gracefully...")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Stop(shutdownCtx); err != nil {
			log.Fatalf("graceful stop failed: %v", err)
		}
		if err := <-errCh; err != nil {
			log.Fatalf("server exited with error: %v", err)
		}
	}
}
