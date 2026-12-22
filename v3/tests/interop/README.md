# Cross-Version Interoperability Tests (`v3/tests/interop`)

This standalone Go module validates A2A v1.0 wire interoperability across `trpc-a2a-go/v3`, the official `a2a-go/v2@v2.5.0` SDK, and `trpc-a2a-go/v2@v2.0.0-alpha.3` without pulling legacy `v2` dependencies into the main `v3/go.mod`.

## Interoperability Matrix

| Client | Server | Binding | Location | Status |
| --- | --- | --- | --- | --- |
| Official `a2a-go/v2@v2.5.0` | `trpc-a2a-go/v3` | JSON-RPC | `v3/tests/e2e/jsonrpc_test.go`, `conformance_test.go` | Pass |
| Official `a2a-go/v2@v2.5.0` | `trpc-a2a-go/v3` | REST (`HTTP+JSON`) | `v3/tests/e2e/rest_test.go`, `cross_binding_test.go`, `conformance_test.go` | Pass |
| `trpc-a2a-go/v2@v2.0.0-alpha.3` | `trpc-a2a-go/v3` | JSON-RPC | `trpc_to_official_test.go` | Pass (see Difference #1) |
| Official `a2a-go/v2@v2.5.0` | `trpc-a2a-go/v2@v2.0.0-alpha.3` | JSON-RPC | `official_to_trpc_test.go` | Pass (see Difference #2) |
| Legacy `main` / A2A `v0.2.x` | `trpc-a2a-go/v3` | JSON-RPC | `trpc_to_official_test.go` (`TestLegacyV02MethodsRejected`) | Rejected (`-32601`, not supported yet) |

## Observed Wire & Behavioral Differences

### 1. `trpc-a2a-go/v2@v2.0.0-alpha.3` Client Trailing-Slash Normalization (`v2 -> v3`)

- **Observation**: `v2.0.0-alpha.3`'s `client.NewA2AClient(agentURL)` unconditionally appends `"/"` to `agentURL` when it does not end with `"/"`. Calling a `v3` server at its default exact path `"/invoke"` sends `POST /invoke/`, which hits Go's `http.ServeMux` as `404 Not Found`.
- **Verification**: Covered by `TestTRPCv2ClientToV3Server`:
  - `v2.0.0-alpha.3` targeting `"/invoke"` returns HTTP 404.
  - `v2.0.0-alpha.3` targeting `WithJSONRPCPath("/invoke/")` completes all five operations (`SendMessage` for both `Message` & `Task`, `StreamMessage`, `GetTasks`, `ResubscribeTask`, `CancelTasks`) plus `GetAgentCard` without error.
- **Note**: Later commits on the `v2` branch preserve the exact JSON-RPC endpoint URL without appending a trailing slash.

### 2. `CancelTask` Immediate Return State (`Official v2.5 -> trpc-a2a-go/v2`)

- **Observation**: When canceling an in-flight task, `trpc-a2a-go/v2`'s `memory.TaskManager.OnCancelTask` signals cancellation to the live `MessageProcessor` and immediately returns the pre-cancellation snapshot (`TASK_STATE_WORKING`); `TASK_STATE_CANCELED` is persisted asynchronously once the processor exits. By contrast, official `a2a-go/v2@v2.5.0` waits for cancellation to settle and returns `TASK_STATE_CANCELED` synchronously from `CancelTask`.
- **Verification**: `TestOfficialv25ClientToTRPCv2Server` asserts the immediate return is `WORKING` (or `CANCELED`) and verifies that a follow-up `GetTask` after the stream closes observes `TASK_STATE_CANCELED`.

### 3. `v0.2.x` Slash-Delimited Methods Not Yet Supported

- **Observation**: Legacy v0.2.x JSON-RPC methods (`message/send`, `message/stream`, `tasks/get`, `tasks/cancel`) are not currently accepted by `v3` and return JSON-RPC error `-32601` (`Method not found`).
- **Plan**: Wire compatibility for `v0.2.x` clients is planned under `v3/compat/v0/`.

## Running Locally

```bash
cd v3/tests/interop
GOTOOLCHAIN=go1.25.0 go test -race -v ./...
GOTOOLCHAIN=go1.25.0 go vet ./...
```
