# Hello World (`trpc-a2a-go/v3`)

English | [简体中文](./README.zh_CN.md)

This minimal example demonstrates a complete server and client loop built on `trpc-a2a-go/v3` and the official A2A Go SDK:

- Official `a2asrv.AgentExecutor` (`manual-translator`);
- Single `a2asrv.RequestHandler` serving **JSON-RPC** (`/invoke`) and/or **REST / HTTP+JSON** (`/`);
- Short prompts return a direct `Message`; prompts prefixed with `manual:` run as a streaming `Task` emitting incremental chapter `Artifact` chunks;
- Runnable official `a2aclient` demo (`./examples/helloworld/client`) plus `curl` commands for all operations;
- Self-contained visual playground (`./examples/helloworld/index.html`) showing the architecture and live SSE/cross-binding calls;
- Graceful shutdown on `SIGINT`/`SIGTERM`.

## Terminal 1: Start the Server

Run from the `v3/` directory:

```bash
cd v3
GOTOOLCHAIN=go1.25.0 go run ./examples/helloworld/server
```

Optional flags:

- `-addr 127.0.0.1:8080` (wildcard addresses like `:8080` automatically advertise `127.0.0.1` in the Agent Card)
- `-enable-jsonrpc=true` (set `-enable-jsonrpc=false` for REST-only mode)
- `-jsonrpc-path /invoke`
- `-enable-rest=true` (set `-enable-rest=false` for JSON-RPC-only mode)
- `-rest-prefix /` (e.g. `-rest-prefix /a2a` to mount REST under `/a2a`)
- `-cors=false` (set `-cors=true` to enable permissive CORS and `OPTIONS` preflight for browser testing)
- `-chapter-delay 300ms` (increase to e.g. `10s` when manually testing `GetTask` / `SubscribeToTask` / `CancelTask` with `curl`)

## Terminal 2 (Option A): Run the Official Go Client

From `v3/`:

```bash
cd v3
# Default transport (auto-selected from Agent Card; prefers JSON-RPC when both are enabled)
GOTOOLCHAIN=go1.25.0 go run ./examples/helloworld/client

# Explicitly test REST (HTTP+JSON)
GOTOOLCHAIN=go1.25.0 go run ./examples/helloworld/client -transport rest
```

The client discovers the Agent Card, sends a direct `Message`, runs a streaming `Task` with an in-flight `GetTask`, and starts + cancels a second `Task`.

## Terminal 2 (Option B): Open the Visual Playground (`index.html`)

Start the server with `-cors` (and optionally `-chapter-delay 2s` so you have time to observe in-flight `WORKING` states and click `GetTask` / `CancelTask`):

```bash
cd v3
GOTOOLCHAIN=go1.25.0 go run ./examples/helloworld/server -cors -chapter-delay 2s
```

Then open `v3/examples/helloworld/index.html` directly in a browser (or click the built-in offline simulation buttons without starting the server).

## Terminal 2 (Option C): Call with `curl`

### 1. Inspect the Agent Card

```bash
curl -s http://127.0.0.1:8080/.well-known/agent-card.json | jq .
```

With default flags, the card advertises both `JSONRPC` (`http://127.0.0.1:8080/invoke`) and `HTTP+JSON` (`http://127.0.0.1:8080`).

### 2. Call via JSON-RPC

Direct `Message` (short prompt):

```bash
curl -s -X POST http://127.0.0.1:8080/invoke \
  -H 'Content-Type: application/json' \
  -d '{
    "jsonrpc": "2.0",
    "id": "1",
    "method": "SendMessage",
    "params": {
      "message": {
        "messageId": "m1",
        "role": "ROLE_USER",
        "parts": [{"text": "Hello A2A"}]
      }
    }
  }' | jq .
```

Streaming `Task` (multi-chapter manual):

```bash
curl -N -X POST http://127.0.0.1:8080/invoke \
  -H 'Content-Type: application/json' \
  -d '{
    "jsonrpc": "2.0",
    "id": "2",
    "method": "SendStreamingMessage",
    "params": {
      "message": {
        "messageId": "m2",
        "role": "ROLE_USER",
        "parts": [{"text": "manual: Chapter 1 | Chapter 2"}]
      }
    }
  }'
```

Query, subscribe to, or cancel a JSON-RPC `Task` (start the server with `-chapter-delay 10s` so the task stays `WORKING` long enough to type the commands):

```bash
# GetTask
curl -s -X POST http://127.0.0.1:8080/invoke \
  -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":"3","method":"GetTask","params":{"id":"<TASK_ID>"}}' | jq .

# SubscribeToTask
curl -N -X POST http://127.0.0.1:8080/invoke \
  -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":"4","method":"SubscribeToTask","params":{"id":"<TASK_ID>"}}'

# CancelTask
curl -s -X POST http://127.0.0.1:8080/invoke \
  -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":"5","method":"CancelTask","params":{"id":"<TASK_ID>"}}' | jq .
```

### 3. Switch to REST (HTTP+JSON)

Direct `Message`:

```bash
curl -s -X POST http://127.0.0.1:8080/message:send \
  -H 'Content-Type: application/json' \
  -d '{
    "message": {
      "messageId": "m3",
      "role": "ROLE_USER",
      "parts": [{"text": "Hello REST"}]
    }
  }' | jq .
```

Streaming `Task`:

```bash
curl -N -X POST http://127.0.0.1:8080/message:stream \
  -H 'Content-Type: application/json' \
  -d '{
    "message": {
      "messageId": "m4",
      "role": "ROLE_USER",
      "parts": [{"text": "manual: Chapter 1 | Chapter 2"}]
    }
  }'
```

Query, subscribe to, or cancel a Task created by either binding (replace `<TASK_ID>`; use `-chapter-delay 10s` if testing while `WORKING`):

```bash
curl -s http://127.0.0.1:8080/tasks/<TASK_ID> | jq .
curl -N -X POST http://127.0.0.1:8080/tasks/<TASK_ID>:subscribe
curl -s -X POST http://127.0.0.1:8080/tasks/<TASK_ID>:cancel | jq .
```
