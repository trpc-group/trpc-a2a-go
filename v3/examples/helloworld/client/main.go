// Tencent is pleased to support the open source community by making trpc-a2a-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-a2a-go is licensed under the Apache License Version 2.0.

// Package main provides a minimal official a2aclient example exercising the
// helloworld manual-translator server over JSON-RPC or REST.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/a2aproject/a2a-go/v2/a2aclient/agentcard"
)

func main() {
	serverURL := flag.String("url", "http://127.0.0.1:8080", "Base URL of the helloworld A2A server")
	transport := flag.String("transport", "", `Preferred transport: "" (auto), "jsonrpc", or "rest"`)
	flag.Parse()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// 1. Discover Agent Card.
	card, err := agentcard.DefaultResolver.Resolve(ctx, *serverURL)
	if err != nil {
		log.Fatalf("resolve agent card: %v", err)
	}
	log.Printf("resolved card: name=%s version=%s interfaces=%d", card.Name, card.Version, len(card.SupportedInterfaces))

	var factoryOpts []a2aclient.FactoryOption
	switch strings.ToLower(strings.TrimSpace(*transport)) {
	case "":
	case "jsonrpc":
		factoryOpts = append(factoryOpts, a2aclient.WithConfig(a2aclient.Config{
			PreferredTransports: []a2a.TransportProtocol{a2a.TransportProtocolJSONRPC},
		}))
	case "rest":
		factoryOpts = append(factoryOpts, a2aclient.WithConfig(a2aclient.Config{
			PreferredTransports: []a2a.TransportProtocol{a2a.TransportProtocolHTTPJSON},
		}))
	default:
		log.Fatalf("unknown -transport %q (want empty, jsonrpc, or rest)", *transport)
	}

	client, err := a2aclient.NewFromCard(ctx, card, factoryOpts...)
	if err != nil {
		log.Fatalf("create client: %v", err)
	}

	// 2. Short prompt -> direct Message reply.
	shortRes, err := client.SendMessage(ctx, &a2a.SendMessageRequest{
		Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("Hello A2A")),
	})
	if err != nil {
		log.Fatalf("SendMessage: %v", err)
	}
	shortMsg, ok := shortRes.(*a2a.Message)
	if !ok {
		log.Fatalf("expected *a2a.Message, got %T", shortRes)
	}
	log.Printf("short reply: %s", extractText(shortMsg.Parts))

	// 3. Long manual -> SendStreamingMessage + in-flight GetTask + completion.
	var taskID a2a.TaskID
	var checkedInFlight bool
	for ev, err := range client.SendStreamingMessage(ctx, &a2a.SendMessageRequest{
		Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("manual: Chapter 1 | Chapter 2")),
	}) {
		if err != nil {
			log.Fatalf("SendStreamingMessage: %v", err)
		}
		switch v := ev.(type) {
		case *a2a.Task:
			taskID = v.ID
			log.Printf("stream task created: id=%s state=%s", v.ID, v.Status.State)
		case *a2a.TaskStatusUpdateEvent:
			log.Printf("stream status: id=%s state=%s", v.TaskID, v.Status.State)
		case *a2a.TaskArtifactUpdateEvent:
			log.Printf("stream artifact: id=%s append=%v text=%q", v.Artifact.ID, v.Append, extractText(v.Artifact.Parts))
			if !checkedInFlight && taskID != "" {
				checkedInFlight = true
				snap, err := client.GetTask(ctx, &a2a.GetTaskRequest{ID: taskID})
				if err != nil {
					log.Fatalf("GetTask (in-flight): %v", err)
				}
				log.Printf("in-flight GetTask: id=%s state=%s artifacts=%d", snap.ID, snap.Status.State, len(snap.Artifacts))
			}
		}
	}

	completed, err := client.GetTask(ctx, &a2a.GetTaskRequest{ID: taskID})
	if err != nil {
		log.Fatalf("GetTask (completed): %v", err)
	}
	if len(completed.Artifacts) == 0 {
		log.Fatalf("completed task %s has no artifacts", completed.ID)
	}
	log.Printf("completed GetTask: id=%s state=%s parts=%d", completed.ID, completed.Status.State, len(completed.Artifacts[0].Parts))

	// 4. Start another streaming manual and cancel it in-flight.
	streamCtx, streamCancel := context.WithCancel(ctx)
	defer streamCancel()

	var cancelID a2a.TaskID
	for ev, err := range client.SendStreamingMessage(streamCtx, &a2a.SendMessageRequest{
		Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("manual: Part 1 | Part 2 | Part 3")),
	}) {
		if err != nil {
			log.Fatalf("cancel-demo stream: %v", err)
		}
		if tk, ok := ev.(*a2a.Task); ok && cancelID == "" {
			cancelID = tk.ID
		}
		if _, ok := ev.(*a2a.TaskArtifactUpdateEvent); ok && cancelID != "" {
			canceled, err := client.CancelTask(ctx, &a2a.CancelTaskRequest{ID: cancelID})
			if err != nil {
				log.Fatalf("CancelTask: %v", err)
			}
			log.Printf("canceled task: id=%s state=%s", canceled.ID, canceled.Status.State)
			streamCancel()
			break
		}
	}

	fmt.Println("helloworld client finished successfully")
}

func extractText(parts a2a.ContentParts) string {
	var sb strings.Builder
	for _, p := range parts {
		if p == nil {
			continue
		}
		if txt, ok := p.Content.(a2a.Text); ok {
			sb.WriteString(string(txt))
		}
	}
	return sb.String()
}
