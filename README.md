# tRPC-A2A-Go

[![Go Reference](https://pkg.go.dev/badge/trpc.group/trpc-go/trpc-a2a-go.svg)](https://pkg.go.dev/trpc.group/trpc-go/trpc-a2a-go)
[![Go Report Card](https://goreportcard.com/badge/github.com/trpc-group/trpc-a2a-go)](https://goreportcard.com/report/github.com/trpc-group/trpc-a2a-go)
[![LICENSE](https://img.shields.io/badge/license-Apache--2.0-green.svg)](https://github.com/trpc-group/trpc-a2a-go/blob/main/LICENSE)
[![Releases](https://img.shields.io/github/release/trpc-group/trpc-a2a-go.svg?style=flat-square)](https://github.com/trpc-group/trpc-a2a-go/releases)
[![Tests](https://github.com/trpc-group/trpc-a2a-go/actions/workflows/prc.yml/badge.svg)](https://github.com/trpc-group/trpc-a2a-go/actions/workflows/prc.yml)
[![Coverage](https://codecov.io/gh/trpc-group/trpc-a2a-go/branch/main/graph/badge.svg)](https://app.codecov.io/gh/trpc-group/trpc-a2a-go/tree/main)

This is tRPC group's Go implementation of the [A2A protocol](https://google.github.io/A2A/), enabling different AI agents to discover and collaborate with each other.

> **Looking for A2A protocol v1.0?** It is developed on the [`v2`](https://github.com/trpc-group/trpc-a2a-go/tree/v2) branch.
>
> This `main` branch is the **v0.x** line (Go module `trpc.group/trpc-go/trpc-a2a-go`), tracking the A2A v0.2.x spec. The **v1.0** release — Go module `trpc.group/trpc-go/trpc-a2a-go/v2` — implements the A2A v1.0 specification with a redesigned event-stream API and lives on the [`v2`](https://github.com/trpc-group/trpc-a2a-go/tree/v2) branch. See its [README](https://github.com/trpc-group/trpc-a2a-go/blob/v2/README.md) for details.

## Related Projects

tRPC AI ecosystem

+ [**trpc-agent-go**](https://github.com/trpc-group/trpc-agent-go) : A powerful Go framework for building intelligent agent systems with large language models (LLMs), hierarchical planners, memory, telemetry and a rich tool ecosystem. If you want to create autonomous or semi-autonomous agents that reason, call tools, collaborate with sub-agents and keep long-term state, [**tRPC-Agent-Go**](https://github.com/trpc-group/trpc-agent-go) has you covered.

+ [**trpc-mcp-go**](https://github.com/trpc-group/trpc-mcp-go) : If you're interested in **streamable MCP development**, check out [**trpc-mcp-go**](https://github.com/trpc-group/trpc-mcp-go) - our Go implementation of the Model Context Protocol (MCP) with streaming capabilities.

## Table of Contents

- [Quick Start](#quick-start)
- [Client Call Completion](#client-call-completion)
- [Examples](#examples)
  - [Simple Example](#1-simple-example-examplessimple)
  - [Streaming Examples](#2-streaming-examples-examplesstreaming)
  - [Basic Example](#3-basic-example-examplesbasic)
  - [Authentication Examples](#4-authentication-examples-examplesauth)
- [Creating Your Own Agent](#creating-your-own-agent)
- [Authentication](#authentication)
- [Session Management](#session-management)
- [Telemetry Metrics](#telemetry-metrics)
- [Future Enhancements](#future-enhancements)
- [Contributing](#contributing)
- [Acknowledgements](#acknowledgements)
- [Copyright](#copyright)

## Quick Start

### Running the Basic Server Example

```bash
# Start the example server on default port 8080
cd examples/basic/server
go run main.go

# Specify different host and port
go run main.go --host 0.0.0.0 --port 9000

# Disable streaming capability
go run main.go --no-stream

# Disable CORS headers
go run main.go --no-cors
```

### Using the Basic CLI Client

```bash
# Connect to a local agent
cd examples/basic/client
go run main.go

# Connect to a specific agent
go run main.go --agent http://localhost:9000/

# Specify request timeout
go run main.go --timeout 30s

# Disable streaming mode
go run main.go --no-stream

# Use a specific session ID
go run main.go --session "your-session-id"
```

## Client Call Completion

Pass `client.WithCallCompletionCallback` to `client.NewA2AClient` with a
`func(context.Context, client.CallCompletion)`. The callback runs once for
each `SendMessage` (`message/send`) or `StreamMessage` (`message/stream`)
call, including request and stream setup failures. It is disabled by default.
Agent Card requests, task queries, and resubscriptions generate no callbacks.

`CallCompletion` reports the operation, the HTTP status of the response the
request handler returned for the Send (zero without a response), result kind,
last task state, error, completion time, and duration.
Check both `Err` and `TaskState`. A `failed` task may have HTTP 200 and a nil
`Err`. A `submitted` task from a nonblocking call is a snapshot. Use
`errors.As` for `*client.JSONRPCError` or `net.Error` and
`errors.Is` for cancellation, `client.ErrIncompleteStream`, and
`client.ErrInvalidDirectMessage`.
JSON-RPC errors shared with the caller are copied for the callback. A copy
keeps JSON-compatible error data and omits data that cannot be copied.
JSON numbers in the copy's `Data` use `json.Number`.

`HTTPStatus` comes from the response the `HTTPReqHandler` returns for the Send,
so it reflects handler retries and redirects. A custom handler that converts a
non-2xx Send response into an error should return the Send response together
with the error (`return response, err`). When the handler returns no response,
`HTTPStatus` is zero and the original error is kept. When the handler returns
an error, it is responsible for closing any response body it still owns. The
client uses an accompanying response only for status metadata. When the
handler returns a response with a nil error, the client owns and closes its
body.

A v0.2.x task stream is reported when the client decodes a status update with
`final: true`, a terminal state (including `unknown`), or a state waiting for
input or authentication. A direct Message stream completes when the stream ends
cleanly after exactly one valid agent message. Direct messages may omit parts
or use an empty array. A metadata-only reply can also use `parts: null` when
its metadata is non-empty, as produced by legacy agents. Other direct replies
with explicit `parts: null` report `ErrInvalidDirectMessage` in the callback
while the SDK still returns or delivers the decoded message. Message frames
that arrive alongside Task events, such as streamed chunks, do not invalidate
the Task result. A later task round end can still complete a call with a
skipped frame error in `StreamEventError`.
Observation does not change how a stream reads or delivers events: frames are
handed to the consumer channel in order, slow consumers apply backpressure, and
a caller cancellation or HTTP client timeout can stop the stream before the
round end is observed. Callbacks must be safe for concurrent use and return
promptly.

## Examples

The repository includes several examples demonstrating different aspects of the A2A protocol:

### 1. Simple Example ([examples/simple](examples/simple))

A minimal example demonstrating the core A2A functionality:
- Simple server that reverses text input
- Simple client that sends non-streaming requests
- Basic task lifecycle (submission, processing, completion)
- Text processing with artifacts

```bash
# Start the simple server
cd examples/simple/server
go run main.go

# Run the simple client
cd examples/simple/client
go run main.go

# Send a custom message
go run main.go --message "Text to be reversed"
```

### 2. Streaming Examples ([examples/streaming](examples/streaming))

Examples focused on streaming capabilities:
- Server implementation with streaming response support
- Client implementation for handling streaming data

```bash
# Start the streaming server
cd examples/streaming/server
go run main.go

# Run the streaming client
cd examples/streaming/client
go run main.go
```

### 3. Basic Example ([examples/basic](examples/basic))

A comprehensive example showcasing:
- A versatile text processing server with multiple operations
- A feature-rich CLI client with support for all core A2A protocol APIs
- Streaming and non-streaming modes
- Multi-turn conversations with session management
- Task management (create, cancel, get)
- Agent capability discovery

### 4. Authentication Examples ([examples/auth](examples/auth))

Complete examples demonstrating authentication:
- Server implementation with various authentication methods
- Client examples showing how to connect with different auth methods
- JWT, API key, and OAuth2 implementations
- Command-line options for all authentication parameters

```bash
# Start the authentication server with OAuth2 support enabled
cd examples/auth/server
go run main.go --enable-oauth true

# Run client with JWT authentication
cd examples/auth/client
go run main.go --auth jwt --jwt-secret "your-secret-key"

# Run client with API key authentication
go run main.go --auth apikey --api-key "test-api-key"

# Run client with OAuth2 authentication
go run main.go --auth oauth2 \
  --oauth2-client-id "my-client-id" \
  --oauth2-client-secret "my-client-secret"

# Run client with JWT from a file
go run main.go --auth jwt --jwt-secret-file "path/to/jwt-secret.key"

# Specify custom message and session ID
go run main.go --auth jwt --message "Custom message" --session-id "session123"
```

## Creating Your Own Agent

### 1. Implement the MessageProcessor Interface

This interface defines how your agent processes incoming messages:

```go
import (
    "context"

    "trpc.group/trpc-go/trpc-a2a-go/protocol"
    "trpc.group/trpc-go/trpc-a2a-go/taskmanager"
)

// Implement the MessageProcessor interface
type myMessageProcessor struct {
    // Add your custom fields here
}

func (p *myMessageProcessor) ProcessMessage(
    ctx context.Context,
    message protocol.Message,
    options taskmanager.ProcessOptions,
    handle taskmanager.TaskHandler,
) (*taskmanager.MessageProcessingResult, error) {
    // Extract text from the incoming message
    text := extractTextFromMessage(message)
    
    // Process the text (example: reverse it)
    result := reverseString(text)
    
    // Return a simple response message
    responseMessage := protocol.NewMessage(
        protocol.MessageRoleAgent,
        []protocol.Part{protocol.NewTextPart("Processed: " + result)},
    )
    
    return &taskmanager.MessageProcessingResult{
        Result: &responseMessage,
    }, nil
}

func extractTextFromMessage(message protocol.Message) string {
    for _, part := range message.Parts {
        if textPart, ok := part.(*protocol.TextPart); ok {
            return textPart.Text
        }
    }
    return ""
}

func reverseString(s string) string {
    runes := []rune(s)
    for i, j := 0, len(runes)-1; i < j; i, j = i+1, j-1 {
        runes[i], runes[j] = runes[j], runes[i]
    }
    return string(runes)
}
```

### 2. Create an Agent Card

The agent card describes your agent's capabilities:

```go
import (
    "trpc.group/trpc-go/trpc-a2a-go/server"
    "trpc.group/trpc-go/trpc-a2a-go/protocol"
)

// Helper function to create string pointers
func stringPtr(s string) *string {
    return &s
}

// Helper function to create bool pointers
func boolPtr(b bool) *bool {
    return &b
}

agentCard := server.AgentCard{
    Name: "My Agent",
    Description: stringPtr("Agent description"),
    URL: "http://localhost:8080/",
    Version: "1.0.0",
    Provider: &server.AgentProvider{
        Name: "Provider name",
    },
    Capabilities: server.AgentCapabilities{
        Streaming: boolPtr(true),
    },
    DefaultInputModes:  []string{protocol.KindText},
    DefaultOutputModes: []string{protocol.KindText},
    Skills: []server.AgentSkill{
        {
            ID:          "text_processing",
            Name:        "Text Processing",
            Description: stringPtr("Process and transform text input"),
            InputModes:  []string{protocol.KindText},
            OutputModes: []string{protocol.KindText},
        },
    },
}
```

### 3. Create and Start the Server

Initialize the server with your task processor and agent card:

```go
import (
    "log"

    "trpc.group/trpc-go/trpc-a2a-go/server"
    "trpc.group/trpc-go/trpc-a2a-go/taskmanager"
)

// Create the task processor
processor := &myMessageProcessor{}

// Create task manager, inject processor
taskManager, err := taskmanager.NewMemoryTaskManager(processor)
if err != nil {
    log.Fatalf("Failed to create task manager: %v", err)
}

// Create the server
srv, err := server.NewA2AServer(agentCard, taskManager)
if err != nil {
    log.Fatalf("Failed to create server: %v", err)
}

// Start the server
log.Printf("Agent server started on :8080")
if err := srv.Start(":8080"); err != nil {
    log.Fatalf("Server start failed: %v", err)
}
```

## Authentication

The tRPC-A2A-Go framework supports multiple authentication methods for securing communication between agents and clients:

### Supported Authentication Methods

- **JWT (JSON Web Tokens)**: Secure token-based authentication with support for audience and issuer validation
- **API Keys**: Simple key-based authentication using custom headers
- **OAuth 2.0**: Support for various OAuth2 flows, including:
  - Client Credentials flow
  - Password Credentials flow
  - Custom token sources
  - Token validation

### Server-Side Authentication

#### Adding Authentication to Your Server

```go
import (
    "time"
    
    "trpc.group/trpc-go/trpc-a2a-go/auth"
    "trpc.group/trpc-go/trpc-a2a-go/server"
)

// Create a JWT authentication provider
jwtSecret := []byte("your-secret-key")
jwtProvider := auth.NewJWTAuthProvider(
    jwtSecret,
    "your-audience",
    "your-issuer",
    24*time.Hour, // token lifetime
)

// Or create an API key authentication provider
apiKeys := map[string]string{
    "api-key-1": "user1",
    "api-key-2": "user2",
}
apiKeyProvider := auth.NewAPIKeyAuthProvider(apiKeys, "X-API-Key")

// OAuth2 token validation provider
oauth2Provider := auth.NewOAuth2AuthProviderWithConfig(
    nil,   // No config needed for simple validation
    "",    // No userinfo endpoint for this example
    "sub", // Default subject field for identifying users
)

// Chain multiple authentication methods
chainProvider := auth.NewChainAuthProvider(
    jwtProvider, 
    apiKeyProvider,
    oauth2Provider,
)

// Create the server with authentication
srv, err := server.NewA2AServer(
    agentCard,
    taskManager,
    server.WithAuthProvider(chainProvider),
)
```

#### Using Authentication Middleware

```go
// Create an authentication provider
jwtProvider := auth.NewJWTAuthProvider(secretKey, audience, issuer, tokenLifetime)

// Create middleware
authMiddleware := auth.NewMiddleware(jwtProvider)

// Wrap your handler
http.Handle("/protected", authMiddleware.Wrap(yourHandler))
```

### Client-Side Authentication

Create authenticated clients using the appropriate options:

```go
import (
    "trpc.group/trpc-go/trpc-a2a-go/client"
)

// JWT Authentication
client, err := client.NewA2AClient(
    "https://agent.example.com/",
    client.WithJWTAuth(secretKey, audience, issuer, tokenLifetime),
)

// API Key Authentication
client, err := client.NewA2AClient(
    "https://agent.example.com/",
    client.WithAPIKeyAuth("your-api-key", "X-API-Key"),
)

// OAuth2 Client Credentials
client, err := client.NewA2AClient(
    "https://agent.example.com/",
    client.WithOAuth2ClientCredentials(
        "client-id",
        "client-secret",
        "https://auth.example.com/token",
        []string{"scope1", "scope2"},
    ),
)
```

See the [examples/auth/client](examples/auth/client) directory for complete examples of using different authentication methods.

### Push Notification Authentication

The framework includes support for secure push notifications:

```go
// Create an authenticator for push notifications
notifAuth := auth.NewPushNotificationAuthenticator()

// Generate a key pair
if err := notifAuth.GenerateKeyPair(); err != nil {
    // Handle error
}

// Expose JWKS endpoint
http.HandleFunc("/.well-known/jwks.json", notifAuth.HandleJWKS)

// Enable JWKS endpoint when creating the server
srv, err := server.NewA2AServer(
    agentCard,
    taskManager,
    server.WithJWKSEndpoint(true, "/.well-known/jwks.json"),
)
```

## Session Management

The A2A protocol supports session management to group related messages and tasks:

```go
// Client-side: Sending a message with session ID
sessionID := "your-session-id" // Or generate one with uuid.New().String()
message := protocol.NewMessage(
    protocol.MessageRoleUser,
    []protocol.Part{protocol.NewTextPart("Hello, agent!")},
)
message.SessionID = &sessionID

// Send the message with the session ID
result, err := client.SendMessage(ctx, message, nil)
if err != nil {
    log.Fatalf("Failed to send message: %v", err)
}

// Server-side: Messages with the same sessionID are recognized
// as belonging to the same conversation or workflow
```

This allows for:
- Grouping related messages under a single session
- Multi-turn conversations across different message exchanges
- Better organization and retrieval of conversation history

## Telemetry Metrics

The server can emit OpenTelemetry metrics for each A2A request lifecycle. This helps you observe throughput, latency, and streaming first-token responsiveness.

### Built-in Metrics

- `a2a.server.request_cnt` (`Counter`)
- `a2a.server.operation.duration` (`Histogram`, seconds)
- `a2a.server.time_to_first_token` (`Histogram`, seconds)

Default attributes:
- `a2a.method` (JSON-RPC method, e.g. `message/send`, `message/stream`)
- `a2a.is_stream` (whether request is streaming)
- `error.type` (set only when request handling fails)

### Option 1: Let Server Build OTLP Meter Provider

```go
import (
    "trpc.group/trpc-go/trpc-a2a-go/server"
    "trpc.group/trpc-go/trpc-a2a-go/telemetry/metrics"
)

srv, err := server.NewA2AServer(
    agentCard,
    taskManager,
    server.WithTelemetryMeterProviderOptions(
        metrics.WithProtocol("grpc"),            // "grpc" (default) or "http"
        metrics.WithEndpoint("localhost:4317"), // OTLP collector endpoint
        metrics.WithServiceName("my-a2a-server"),
        metrics.WithServiceVersion("1.0.0"),
        metrics.WithServiceNamespace("my-team"),
    ),
)
if err != nil {
    panic(err)
}
```

Notes:
- `Start()` calls telemetry initialization automatically.
- If telemetry initialization fails, `Start()` returns an error immediately.
- Endpoint can also come from environment variables:
  - `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT` (higher priority)
  - `OTEL_EXPORTER_OTLP_ENDPOINT`

### Option 2: Inject an Existing Meter Provider

```go
import (
    "context"

    "go.opentelemetry.io/otel/metric/noop"
    "trpc.group/trpc-go/trpc-a2a-go/server"
)

provider := noop.NewMeterProvider()

srv, err := server.NewA2AServer(
    agentCard,
    taskManager,
    server.WithTelemetryMeterProvider(provider),
)
if err != nil {
    panic(err)
}

// You can also inject later:
srv.SetTelemetryMeterProvider(provider)
if err := srv.InitTelemetry(context.Background()); err != nil {
    panic(err)
}
```

### Customize TTFT Detection

You can override first-token matching logic for `time_to_first_token` using `WithFirstTokenPolicy`.

```go
import (
    "trpc.group/trpc-go/trpc-a2a-go/protocol"
    "trpc.group/trpc-go/trpc-a2a-go/server"
)

type customFirstTokenPolicy struct{}

func (customFirstTokenPolicy) IsStreamingFirstToken(event protocol.StreamingMessageResult) bool {
    e, ok := event.(*protocol.TaskStatusUpdateEvent)
    return ok && e.Status.State == protocol.TaskStateWorking && e.Status.Message != nil
}

func (customFirstTokenPolicy) IsNonStreamingFirstToken(_ *protocol.MessageResult) bool {
    return true
}

srv, err := server.NewA2AServer(
    agentCard,
    taskManager,
    server.WithFirstTokenPolicy(customFirstTokenPolicy{}),
)
if err != nil {
    panic(err)
}
```

`WithFirstTokenMatcher` is still available for backward compatibility.

## Future Enhancements

- Persistent storage options for message history
- More utilities and helper functions for message processing
- More telemetry integrations (dashboards, alerts, and presets)
- Comprehensive test suite
- Advanced session management capabilities

## Contributing

Contributions and improvement suggestions are welcome! Please ensure your code follows Go coding standards and includes appropriate tests. See the [CONTRIBUTING.md](CONTRIBUTING.md) file for more details.

## Acknowledgements

This project's protocol design is based on Google's open-source A2A protocol ([original repository](https://github.com/google/A2A)), following the Apache 2.0 license. This is an unofficial implementation.

## Copyright

The copyright notice pertaining to the Tencent code in this repo was previously in the name of “THL A29 Limited.”  That entity has now been de-registered.  You should treat all previously distributed copies of the code as if the copyright notice was in the name of “Tencent.”
