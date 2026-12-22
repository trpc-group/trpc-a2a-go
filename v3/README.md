# trpc-a2a-go/v3

English | [简体中文](./README.zh_CN.md)

`trpc.group/trpc-go/trpc-a2a-go/v3` is a server integration layer for the official [A2A Go SDK](https://github.com/a2aproject/a2a-go/tree/v2.5.0). It does not redefine the A2A protocol. Instead, it builds on the official `a2a`, `a2asrv`, and `a2aclient` packages and adds dual-protocol routing, HTTP lifecycle management, and production-oriented validation.

If you are new to A2A, start with this mental model:

> You implement the Agent's business logic and Agent Card. This module publishes it over both JSON-RPC and REST, while callers continue to use the official `a2aclient`.

This guide uses a manual translation Agent throughout the server implementation, service publication, and client invocation sections. By the end, you should be able to integrate your own Agent rather than merely run the included example.

## 1. What Problem Does This SDK Solve?

Suppose you are building a `manual-translator`:

- When a user sends `Hello A2A`, it immediately returns a translated sentence.
- When a user sends `manual: Chapter 1 | Chapter 2`, it creates a long-running task and streams the translated chapters.
- Some callers use JSON-RPC, while others use REST.
- Long-running tasks must support streaming, querying, subscription, and cancellation.

The official A2A Go SDK already defines the protocol models, executor, and client. This module does not duplicate those capabilities. It addresses the remaining integration concerns when publishing an Agent as a service:

| Integration responsibility | Provided by |
| --- | --- |
| Protocol types such as `Message`, `Task`, `Artifact`, and `AgentCard` | Official `a2a` package |
| Agent execution and cancellation interfaces | Official `a2asrv.AgentExecutor` |
| Agent Card discovery and service invocation | Official `a2aclient` |
| JSON-RPC and REST endpoints sharing the same task state | This module's `server` package |
| HTTP startup, graceful shutdown, timeouts, and SSE keep-alive | This module's `server` package |
| Translation, retrieval, model invocation, and other business logic | Your `AgentExecutor` |

The current `/v3` public API is concentrated in the `server` package. It is an A2A server shell built on the standard library's `net/http`. At this stage, it does not include `trpc.Server` registration, authentication, OpenTelemetry, Redis TaskStore integration, or a custom client facade.

## 2. Why Is It Designed This Way?

### 2.1 Why Use the Official Protocol Types Directly?

Both server and client code use the official types directly:

```go
import (
    "github.com/a2aproject/a2a-go/v2/a2a"
    "github.com/a2aproject/a2a-go/v2/a2aclient"
    "github.com/a2aproject/a2a-go/v2/a2asrv"
    "trpc.group/trpc-go/trpc-a2a-go/v3/server"
)
```

This has two advantages:

1. Business code can use the official SDK and its documentation directly, without converting between two sets of types.
2. `trpc-a2a-go/v3` remains a production integration layer instead of becoming a second protocol model that gradually diverges from the official implementation.

For the same reason, do not introduce protocol aliases such as `type Message = a2a.Message`.

### 2.2 Why Does One Server Expose Two Protocols?

`server.New` creates one official `a2asrv.RequestHandler`, shared by the JSON-RPC and REST bindings:

```text
                         ┌─ JSON-RPC: /invoke
Client ── HTTP ── Server ┤
                         ├─ REST: /message:send, /message:stream, /tasks/...
                         └─ Agent Card: /.well-known/agent-card.json
                                      │
                                      ▼
                         One shared RequestHandler
                                      │
                                      ▼
                              Your AgentExecutor
```

Sharing the Handler matters. For example, a caller can create a translation task through JSON-RPC and then query the same Task through REST without creating two separate task states.

### 2.3 What Are Message, Task, and Artifact?

- **Message**: A conversational input or output. A short translation can return an Agent Message directly without creating a task.
- **Task**: A stateful unit of work with states such as `SUBMITTED`, `WORKING`, `COMPLETED`, and `CANCELED`.
- **Artifact**: A business result produced by a Task. In the manual translation example, each translated chapter can be appended to the same Artifact.
- **Event**: A Message, Task, status update, or artifact update emitted by the executor. Streaming calls deliver these events to the client one by one.

The manual translation Agent has two execution paths:

```text
"Hello A2A"
    └─ Agent Message("translated: Hello A2A")

"manual: Chapter 1 | Chapter 2"
    └─ Task(SUBMITTED)
       └─ Status(WORKING)
          └─ Artifact("translated[Chapter 1]")
             └─ Artifact append("translated[Chapter 2]")
                └─ Status(COMPLETED)
```

The same `AgentExecutor` supports both blocking and streaming calls. `SendMessage` waits for a Task to reach a terminal state and then returns the complete Task, while `SendStreamingMessage` continuously returns intermediate events.

## 3. Run the Complete Flow in Five Minutes

The repository includes a runnable `manual-translator`. Running it first makes the interaction between the Agent Card, JSON-RPC, and REST concrete.

### 3.1 Start the Server

From `v3/` in the first terminal:

```bash
cd v3
GOTOOLCHAIN=go1.25.0 go run ./examples/helloworld/server
```

The server listens on `127.0.0.1:8080` by default.

### 3.2 Inspect the Agent Card

An Agent Card is the Agent's service profile. It tells clients who the Agent is, which capabilities it supports, and where it can be reached.

```bash
curl -s http://127.0.0.1:8080/.well-known/agent-card.json | jq .
```

The result should contain:

- JSON-RPC: `http://127.0.0.1:8080/invoke`
- HTTP+JSON: `http://127.0.0.1:8080`
- `streaming: true`

### 3.3 Call a Short Request over JSON-RPC

```bash
curl -s -X POST http://127.0.0.1:8080/invoke \
  -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":"1","method":"SendMessage","params":{"message":{"messageId":"m1","role":"ROLE_USER","parts":[{"text":"Hello A2A"}]}}}' | jq .
```

This request returns an Agent Message containing `translated: Hello A2A` without creating a Task.

### 3.4 Call a Streaming Task over REST

```bash
curl -N -X POST http://127.0.0.1:8080/message:stream \
  -H 'Content-Type: application/json' \
  -d '{"message":{"messageId":"m2","role":"ROLE_USER","parts":[{"text":"manual: Chapter 1 | Chapter 2"}]}}'
```

`-N` disables response buffering. You should see the Task being created, entering the working state, producing two chapter artifacts, and reaching the completed state.

For JSON-RPC streaming, REST blocking calls, Task queries, and cancellation commands, see [`examples/helloworld/README.md`](./examples/helloworld/README.md).

## 4. How Do I Integrate My Own Agent?

A complete integration has four steps:

1. Implement `AgentExecutor`.
2. Create an `AgentCard`.
3. Publish the service with `server.New`.
4. Discover and invoke it with the official `a2aclient`.

### 4.1 Step 1: Implement AgentExecutor

`AgentExecutor` is the boundary between your business logic and the A2A protocol. It contains:

- `Execute`, which handles a new Message or continues an existing Task.
- `Cancel`, which responds to a client's Task cancellation request.

The core structure of the manual translation logic looks like this:

```go
type translatorExecutor struct{}

var _ a2asrv.AgentExecutor = (*translatorExecutor)(nil)

func (e *translatorExecutor) Execute(
    ctx context.Context,
    execCtx *a2asrv.ExecutorContext,
) iter.Seq2[a2a.Event, error] {
    return func(yield func(a2a.Event, error) bool) {
        input := readText(execCtx.Message)

        if !strings.HasPrefix(input, "manual:") {
            yield(a2a.NewMessage(
                a2a.MessageRoleAgent,
                a2a.NewTextPart("translated: "+input),
            ), nil)
            return
        }

        if execCtx.StoredTask == nil {
            if !yield(a2a.NewSubmittedTask(execCtx, execCtx.Message), nil) {
                return
            }
        }
        if !yield(a2a.NewStatusUpdateEvent(
            execCtx, a2a.TaskStateWorking, nil,
        ), nil) {
            return
        }
        if !yield(a2a.NewArtifactEvent(
            execCtx,
            a2a.NewTextPart("translated manual"),
        ), nil) {
            return
        }
        yield(a2a.NewStatusUpdateEvent(
            execCtx, a2a.TaskStateCompleted, nil,
        ), nil)
    }
}

func (e *translatorExecutor) Cancel(
    _ context.Context,
    execCtx *a2asrv.ExecutorContext,
) iter.Seq2[a2a.Event, error] {
    return func(yield func(a2a.Event, error) bool) {
        yield(a2a.NewStatusUpdateEvent(
            execCtx, a2a.TaskStateCanceled, nil,
        ), nil)
    }
}
```

`iter.Seq2[a2a.Event, error]` is a Go event iterator. Every call to `yield` hands a protocol event to the official Handler. When the client disconnects or stops receiving events, `yield` returns `false`, and the executor should stop further work promptly.

Keep the following rules in mind when implementing long-running tasks:

- On the first execution, `execCtx.StoredTask == nil`, so emit `NewSubmittedTask` first.
- Do not create the Task again when continuing an existing task.
- Long-running business operations should observe `ctx.Done()`.
- Use `NewArtifactEvent` for the first artifact chunk, then append subsequent content with `NewArtifactUpdateEvent` and the same Artifact ID.
- Always finish with a terminal state such as `COMPLETED`, `FAILED`, or `CANCELED`.

See [`examples/helloworld/server/main.go`](./examples/helloworld/server/main.go) for the complete implementation.

### 4.2 Step 2: Create the Agent Card

`server.New` does not generate the Agent Card automatically. The integration must populate it with the actual deployment addresses:

```go
baseURL := "http://127.0.0.1:8080"

card := &a2a.AgentCard{
    Name:               "manual-translator",
    Description:        "Translate short text and long manuals",
    Version:            "1.0.0",
    DefaultInputModes:  []string{"text/plain"},
    DefaultOutputModes: []string{"text/plain"},
    Capabilities: a2a.AgentCapabilities{
        Streaming: true,
    },
    SupportedInterfaces: []*a2a.AgentInterface{
        a2a.NewAgentInterface(
            baseURL+"/invoke",
            a2a.TransportProtocolJSONRPC,
        ),
        a2a.NewAgentInterface(
            baseURL,
            a2a.TransportProtocolHTTPJSON,
        ),
    },
}
```

Clients choose the transport from `SupportedInterfaces`. The URLs in the Card must therefore be reachable by clients, rather than addresses that are valid only inside a container.

### 4.3 Step 3: Create and Start the Server

```go
srv, err := server.New(
    &translatorExecutor{},
    card,
    server.WithJSONRPCPath("/invoke"),
    server.WithRESTPrefix("/"),
    server.WithSSEKeepAlive(15*time.Second),
)
if err != nil {
    log.Fatal(err)
}

if err := srv.Start("127.0.0.1:8080"); err != nil {
    log.Fatal(err)
}
```

`Start` blocks until the server exits. A production program usually starts it in a goroutine and calls the following after receiving `SIGINT` or `SIGTERM`:

```go
shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
defer cancel()
if err := srv.Stop(shutdownCtx); err != nil {
    log.Printf("graceful stop failed: %v", err)
}
```

If the application already manages its own `http.Server`, use the Handler directly:

```go
httpServer := &http.Server{
    Addr:    "127.0.0.1:8080",
    Handler: srv.Handler(),
}
```

In this form, the outer application is responsible for HTTP timeouts and shutdown.

### 4.4 Step 4: Call the Service with the Official Client

`/v3` does not currently provide its own client facade. Callers use the official `a2aclient` directly.

Resolve the Agent Card from the base URL, then create a client from the Card:

```go
ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
defer cancel()

card, err := agentcard.DefaultResolver.Resolve(
    ctx,
    "http://127.0.0.1:8080",
)
if err != nil {
    return err
}

client, err := a2aclient.NewFromCard(ctx, card)
if err != nil {
    return err
}

result, err := client.SendMessage(ctx, &a2a.SendMessageRequest{
    Message: a2a.NewMessage(
        a2a.MessageRoleUser,
        a2a.NewTextPart("Hello A2A"),
    ),
})
```

When a Card advertises both transports, the official client selects JSON-RPC by default. To explicitly select REST:

```go
client, err := a2aclient.NewFromCard(
    ctx,
    card,
    a2aclient.WithConfig(a2aclient.Config{
        PreferredTransports: []a2a.TransportProtocol{
            a2a.TransportProtocolHTTPJSON,
        },
    }),
)
```

A streaming call returns an event iterator:

```go
stream := client.SendStreamingMessage(ctx, &a2a.SendMessageRequest{
    Message: a2a.NewMessage(
        a2a.MessageRoleUser,
        a2a.NewTextPart("manual: Chapter 1 | Chapter 2"),
    ),
})

for event, err := range stream {
    if err != nil {
        return err
    }
    switch value := event.(type) {
    case *a2a.Task:
        log.Printf("task created: %s", value.ID)
    case *a2a.TaskStatusUpdateEvent:
        log.Printf("task state: %s", value.Status.State)
    case *a2a.TaskArtifactUpdateEvent:
        log.Printf("artifact updated: %s", value.Artifact.ID)
    }
}
```

After obtaining a Task ID, the same client can also call:

- `GetTask` to retrieve a Task snapshot, optionally controlling the returned history with `HistoryLength`.
- `SubscribeToTask` to receive the current snapshot followed by subsequent incremental events.
- `CancelTask` to cancel a Task that is still cancelable.

These operations are covered by end-to-end tests over both JSON-RPC and REST.

## 5. What Does the server Package Do?

### 5.1 Routes

| Route | Default | Description |
| --- | --- | --- |
| Agent Card | `/.well-known/agent-card.json` | Fixed path |
| JSON-RPC | `/invoke` | Configurable with `WithJSONRPCPath` |
| REST | `/` | Mount under `/a2a` or another prefix with `WithRESTPrefix` |

The official SDK defines the individual REST operation paths, including `/message:send`, `/message:stream`, `/tasks/{id}`, and `/tasks/{id}:cancel`.

Server construction rejects invalid paths and collisions between JSON-RPC and REST routes. For example, the JSON-RPC path cannot be `/message:send`.

### 5.2 Options

| Option | Default | Purpose |
| --- | --- | --- |
| `WithJSONRPCEnabled` | `true` | Enables or disables the JSON-RPC binding (at least one binding must remain enabled) |
| `WithJSONRPCPath` | `/invoke` | Changes the JSON-RPC path |
| `WithRESTEnabled` | `true` | Enables or disables the HTTP+JSON (REST) binding (at least one binding must remain enabled) |
| `WithRESTPrefix` | `/` | Changes the REST mount prefix |
| `WithCORSEnabled` | `false` | Enables CORS headers and `OPTIONS` preflight on JSON-RPC and REST endpoints (defaults to `*`) |
| `WithCORSAllowedOrigins` | none | Enables CORS for an explicit origin allowlist (recommended for browser-facing production) |
| `WithReadTimeout` | `60s` | Limits the time spent reading a complete request |
| `WithWriteTimeout` | `0` | Limits response writes; disabled by default to protect SSE |
| `WithIdleTimeout` | `120s` | Sets the HTTP keep-alive idle timeout |
| `WithSSEKeepAlive` | `0` | Sends periodic SSE comments; disabled by default |

If you only want to expose a single protocol in production (for example REST-only or JSON-RPC-only), disable the other binding via `server.WithJSONRPCEnabled(false)` or `server.WithRESTEnabled(false)` and keep `AgentCard.SupportedInterfaces` aligned with the enabled binding.

### 5.3 Why Is WriteTimeout Disabled by Default?

SSE (Server-Sent Events) is a long-lived response through which the server continuously pushes events to the client. A stream may remain open for minutes. `net/http.Server.WriteTimeout` applies to the complete response write duration, not a single write, so a short timeout can terminate a healthy streaming Task.

Therefore:

- `WithWriteTimeout` defaults to `0`.
- Business execution deadlines should primarily be controlled through the request `context.Context`.
- Enable `WithSSEKeepAlive` if a gateway closes idle connections.

### 5.4 Why Must the REST Prefix Match the Agent Card?

If the server uses:

```go
server.WithRESTPrefix("/a2a")
```

the REST URL in the Card must be:

```go
a2a.NewAgentInterface(
    "http://host/a2a",
    a2a.TransportProtocolHTTPJSON,
)
```

The official REST client appends paths such as `/message:send` to the URL from the Card. Omitting the prefix sends requests to the wrong address.

## 6. What Is Available Now, and What Is Planned?

### Implemented and Verified

- Static Agent Card publication.
- JSON-RPC and REST dual bindings.
- `SendMessage`, returning either a direct Message or a Task after it reaches a terminal state.
- `SendStreamingMessage`, streaming Task events over SSE.
- `GetTask`, `SubscribeToTask`, and `CancelTask`.
- Shared Task state across both bindings.
- Custom routes, HTTP timeouts, and SSE keep-alive.
- `Start`, `Stop`, and `Handler` integration styles.
- Interoperability with the official A2A Go SDK.

### Not Included Yet

- `trpc.Server` registration or tRPC plugins.
- A `/v3` client facade; use the official `a2aclient`.
- Authentication and multi-tenant Task listing.
- Push Notification and Extended Agent Card configuration.
- Redis TaskStore, cluster event queues, or work queues.
- OpenTelemetry and TTFT metrics.
- A2A v0.2.x wire compatibility.

The default Handler uses the official SDK's in-memory Task state, which is suitable for development and single-instance integration. The current `server.New` does not expose `a2asrv.RequestHandlerOption` values such as a custom `TaskStore`, so it should not be described as already supporting persistence or clustered deployment.

## 7. Which Version Should I Use?

| Module | Protocol and positioning | Go baseline |
| --- | --- | --- |
| `trpc.group/trpc-go/trpc-a2a-go` | Existing A2A v0.2.x implementation | Go 1.20 |
| `trpc.group/trpc-go/trpc-a2a-go/v2` | Self-hosted A2A v1.0 implementation | Go 1.20 |
| `trpc.group/trpc-go/trpc-a2a-go/v3` | New integration layer based on the official A2A Go SDK | Go 1.25.0 |

Current `/v3` baseline:

| Item | Baseline |
| --- | --- |
| Go module | `trpc.group/trpc-go/trpc-a2a-go/v3` |
| Go toolchain | `Go 1.25.0` |
| Official SDK | `github.com/a2aproject/a2a-go/v2 v2.5.0` |
| A2A protocol | A2A `1.0`, taken from the official `a2a.Version` |

Two version numbers are easy to confuse:

- The `v2` in `a2a-go/v2` is the official SDK's Go module major version.
- The `v3` in `trpc-a2a-go/v3` is this repository's Go module major version.
- Both target the A2A 1.0 protocol.

The official `a2a-go/v2` `v2.6.0` release and `main` branch require Go 1.26.0, while this module targets Go 1.25.0. This module is therefore pinned to `v2.5.0`. Do not use a pseudo-version or `main`, and do not add a `replace` directive pointing to another version.

## 8. Where Should I Go Next?

```text
v3/
├── server/                       # Public server integration layer
├── examples/helloworld/          # Runnable manual translation Agent
├── tests/e2e/                    # JSON-RPC, REST, and cross-binding E2E tests
├── tests/interop/                # Cross-version tests in a separate Go module
└── internal/
    ├── testutil/                 # Repository tests only
    └── version/                  # Internal version baseline, not a public API
```

Recommended reading order:

1. [`examples/helloworld/server/main.go`](./examples/helloworld/server/main.go): complete server integration.
2. [`examples/helloworld/README.md`](./examples/helloworld/README.md): all invocation commands and transport selection.
3. [`tests/e2e/jsonrpc_test.go`](./tests/e2e/jsonrpc_test.go): the complete Task lifecycle using the official client.
4. [`tests/e2e/rest_test.go`](./tests/e2e/rest_test.go): REST client use and custom prefixes.
5. [`tests/interop/README.md`](./tests/interop/README.md): cross-version limitations.

## 9. Contributing

Validate the main module from `v3/`:

```bash
cd v3
GOTOOLCHAIN=go1.25.0 go build ./...
GOTOOLCHAIN=go1.25.0 go test ./...
GOTOOLCHAIN=go1.25.0 go test -race ./...
GOTOOLCHAIN=go1.25.0 go vet ./...
GOTOOLCHAIN=go1.25.0 go mod tidy -diff
```

Validate the separate interoperability module:

```bash
cd v3/tests/interop
GOTOOLCHAIN=go1.25.0 go test -race ./...
GOTOOLCHAIN=go1.25.0 go vet ./...
GOTOOLCHAIN=go1.25.0 go mod tidy -diff
```

You may use a local `go.work` for cross-module development, but do not commit `go.work` or `go.work.sum`. Dependencies from `v3/` must not be added to the repository root module, because doing so would raise the Go 1.20 baseline of existing modules.
