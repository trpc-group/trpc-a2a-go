# trpc-a2a-go/v3

[English](./README.md) | 简体中文

`trpc.group/trpc-go/trpc-a2a-go/v3` 是官方 [A2A Go SDK](https://github.com/a2aproject/a2a-go/tree/v2.5.0) 的服务端集成层。它不重新定义 A2A 协议，而是在官方 `a2a`、`a2asrv` 和 `a2aclient` 之上，补充双协议路由、HTTP 生命周期和面向生产环境的防御校验。

如果你第一次接触 A2A，可以先记住一句话：

> 你负责实现 Agent 的业务逻辑和名片，本模块负责把它同时发布成 JSON-RPC 与 REST 服务；调用方继续使用官方 `a2aclient`。

本文用一个“手册翻译 Agent”贯穿服务端实现、服务发布和客户端调用。读完后，你应该能够独立接入自己的 Agent，而不只是运行仓库里的示例。

## 1. 这个 SDK 解决什么问题？

假设你正在开发一个 `manual-translator`：

- 用户输入 `Hello A2A` 时，它立即返回一句翻译；
- 用户输入 `manual: Chapter 1 | Chapter 2` 时，它创建一个长任务，逐章返回翻译结果；
- 有的调用方使用 JSON-RPC，有的调用方使用 REST；
- 长任务需要支持流式输出、查询、订阅和取消。

官方 A2A Go SDK 已经定义了协议模型、执行器和客户端。本模块不复制这些能力，而是解决服务接入时仍需处理的工程问题：

| 接入职责 | 由谁提供 |
| --- | --- |
| `Message`、`Task`、`Artifact`、`AgentCard` 等协议类型 | 官方 `a2a` 包 |
| Agent 的执行与取消接口 | 官方 `a2asrv.AgentExecutor` |
| Agent Card 发现和服务调用 | 官方 `a2aclient` |
| 共享同一任务状态的 JSON-RPC 与 REST 入口 | 本模块 `server` 包 |
| HTTP 启停、优雅退出、超时和 SSE 保活 | 本模块 `server` 包 |
| 翻译、检索、调用模型等业务逻辑 | 你的 `AgentExecutor` |

当前 `/v3` 的公开能力集中在 `server` 包。它是基于标准库 `net/http` 的 A2A 服务端外壳，当前版本暂不包含 `trpc.Server` 服务注册、鉴权、OpenTelemetry、Redis TaskStore 或自有客户端封装。

## 2. 为什么这样设计？

### 2.1 为什么直接使用官方协议类型？

服务端和客户端都直接使用官方类型：

```go
import (
    "github.com/a2aproject/a2a-go/v2/a2a"
    "github.com/a2aproject/a2a-go/v2/a2aclient"
    "github.com/a2aproject/a2a-go/v2/a2asrv"
    "trpc.group/trpc-go/trpc-a2a-go/v3/server"
)
```

这样做有两个好处：

1. 业务代码可以直接查阅和复用官方 SDK，不需要在两套类型之间转换；
2. `trpc-a2a-go/v3` 只负责生产集成，不会形成第二套与官方协议逐渐偏离的模型。

因此，请不要再定义 `type Message = a2a.Message` 之类的协议别名。

### 2.2 为什么一个服务同时提供两种协议？

`server.New` 只创建一个官方 `a2asrv.RequestHandler`，JSON-RPC 与 REST 绑定共享它：

```text
                         ┌─ JSON-RPC: /invoke
客户端 ── HTTP ── Server ┤
                         ├─ REST: /message:send、/message:stream、/tasks/...
                         └─ Agent Card: /.well-known/agent-card.json
                                      │
                                      ▼
                         同一个 RequestHandler
                                      │
                                      ▼
                             你的 AgentExecutor
```

共享 Handler 很重要。例如，调用方可以通过 JSON-RPC 创建翻译任务，再通过 REST 查询同一个 Task，而不会出现两套任务状态。

### 2.3 `Message`、`Task` 和 `Artifact` 有什么区别？

- **Message（消息）**：一次对话输入或输出。短句翻译可以直接返回 Agent Message，不需要创建任务。
- **Task（任务）**：需要状态管理的工作单元，具有 `SUBMITTED`、`WORKING`、`COMPLETED`、`CANCELED` 等状态。
- **Artifact（产物）**：Task 生成的业务结果。手册翻译中，每个章节的翻译可以追加到同一个 Artifact。
- **Event（事件）**：执行器按顺序产生的 Message、Task、状态更新或产物更新。流式调用会把这些事件逐个发送给客户端。

手册翻译 Agent 的两条执行路径如下：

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

同一个 `AgentExecutor` 同时支持阻塞与流式调用：`SendMessage` 会等待任务进入终态后返回完整 Task，`SendStreamingMessage` 会持续返回中间事件。

## 3. 先用五分钟跑通完整链路

本仓库已经提供可运行的 `manual-translator`。先运行它，可以直观看到 Agent Card、JSON-RPC 和 REST 如何协作。

### 3.1 启动服务

在第一个终端进入 `v3/`：

```bash
cd v3
GOTOOLCHAIN=go1.25.0 go run ./examples/helloworld/server
```

默认监听 `127.0.0.1:8080`。

### 3.2 查看 Agent Card

Agent Card 可以理解为 Agent 的“服务名片”：它告诉客户端 Agent 是谁、支持什么能力、可以通过哪些地址访问。

```bash
curl -s http://127.0.0.1:8080/.well-known/agent-card.json | jq .
```

结果中应同时包含：

- JSON-RPC：`http://127.0.0.1:8080/invoke`
- HTTP+JSON：`http://127.0.0.1:8080`
- `streaming: true`

### 3.3 通过 JSON-RPC 调用短任务

```bash
curl -s -X POST http://127.0.0.1:8080/invoke \
  -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":"1","method":"SendMessage","params":{"message":{"messageId":"m1","role":"ROLE_USER","parts":[{"text":"Hello A2A"}]}}}' | jq .
```

这条请求会直接得到包含 `translated: Hello A2A` 的 Agent Message，不创建 Task。

### 3.4 通过 REST 调用流式任务

```bash
curl -N -X POST http://127.0.0.1:8080/message:stream \
  -H 'Content-Type: application/json' \
  -d '{"message":{"messageId":"m2","role":"ROLE_USER","parts":[{"text":"manual: Chapter 1 | Chapter 2"}]}}'
```

`-N` 表示不要缓冲响应。你会依次看到 Task 创建、进入工作状态、两个章节产物和任务完成事件。

更多 JSON-RPC 流式调用、REST 非流式调用、任务查询与取消命令，见 [`examples/helloworld/README.md`](./examples/helloworld/README.md)。

## 4. 如何接入自己的 Agent？

完整接入分为四步：

1. 实现 `AgentExecutor`；
2. 创建 `AgentCard`；
3. 通过 `server.New` 发布服务；
4. 使用官方 `a2aclient` 发现并调用服务。

### 4.1 第一步：实现 AgentExecutor

`AgentExecutor` 是业务逻辑与 A2A 协议之间的边界。它包含：

- `Execute`：处理新消息或继续处理已有 Task；
- `Cancel`：响应客户端的任务取消请求。

下面是手册翻译逻辑的核心结构：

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

`iter.Seq2[a2a.Event, error]` 是 Go 的事件迭代器。每次调用 `yield`，就是向官方 Handler 交付一个协议事件；当客户端断开或不再接收时，`yield` 会返回 `false`，执行器应尽快停止后续工作。

实现长任务时要特别注意：

- 首次执行时，`execCtx.StoredTask == nil`，需要先产生 `NewSubmittedTask`；
- 继续已有任务时不要重复创建 Task；
- 业务中的耗时操作应监听 `ctx.Done()`；
- Artifact 首块使用 `NewArtifactEvent`，后续内容可用相同 Artifact ID 调用 `NewArtifactUpdateEvent` 追加；
- 最后必须产生终态，例如 `COMPLETED`、`FAILED` 或 `CANCELED`。

可直接参考完整实现：[`examples/helloworld/server/main.go`](./examples/helloworld/server/main.go)。

### 4.2 第二步：创建 Agent Card

Agent Card 不是 `server.New` 自动生成的，必须由接入方根据真实部署地址填写：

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

客户端会按照 `SupportedInterfaces` 选择传输协议，因此 Card 中的 URL 必须是客户端实际可访问的地址，而不是仅在容器内有效的监听地址。

### 4.3 第三步：创建并启动服务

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

`Start` 会阻塞到服务退出。生产程序通常在 goroutine 中启动它，收到 `SIGINT` 或 `SIGTERM` 后调用：

```go
shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
defer cancel()
if err := srv.Stop(shutdownCtx); err != nil {
    log.Printf("graceful stop failed: %v", err)
}
```

如果应用已经管理自己的 `http.Server`，可以只取出 Handler：

```go
httpServer := &http.Server{
    Addr:    "127.0.0.1:8080",
    Handler: srv.Handler(),
}
```

此时 HTTP Server 的超时与关闭行为由外部应用负责。

### 4.4 第四步：使用官方客户端调用

`/v3` 当前不提供自有 Client facade，调用方直接使用官方 `a2aclient`。

先通过基础地址发现 Agent Card，再根据 Card 创建客户端：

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

Card 同时声明两种协议时，官方客户端默认选择 JSON-RPC。要明确选择 REST：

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

流式调用返回事件迭代器：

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

拿到 Task ID 后，同一个客户端还可以调用：

- `GetTask`：查询任务快照，可通过 `HistoryLength` 控制返回的历史长度；
- `SubscribeToTask`：先获得当前快照，再接收后续增量事件；
- `CancelTask`：取消仍可取消的任务。

这些操作已经在 JSON-RPC 与 REST 两条链路上完成端到端验证。

## 5. server 包到底做了什么？

### 5.1 路由

| 路由 | 默认值 | 说明 |
| --- | --- | --- |
| Agent Card | `/.well-known/agent-card.json` | 固定路径 |
| JSON-RPC | `/invoke` | 可用 `WithJSONRPCPath` 修改 |
| REST | `/` | 可用 `WithRESTPrefix` 挂载到 `/a2a` 等前缀 |

REST 的具体操作路径由官方 SDK 定义，包括 `/message:send`、`/message:stream`、`/tasks/{id}` 和 `/tasks/{id}:cancel` 等。

构造服务时会拒绝非法路径以及 JSON-RPC 与 REST 路由冲突。例如，不能把 JSON-RPC 路径设为 `/message:send`。

### 5.2 配置项

| 配置 | 默认值 | 用途 |
| --- | --- | --- |
| `WithJSONRPCEnabled` | `true` | 开启或关闭 JSON-RPC 绑定（至少保留一种协议） |
| `WithJSONRPCPath` | `/invoke` | 修改 JSON-RPC 路径 |
| `WithRESTEnabled` | `true` | 开启或关闭 HTTP+JSON（REST）绑定（至少保留一种协议） |
| `WithRESTPrefix` | `/` | 修改 REST 挂载前缀 |
| `WithCORSEnabled` | `false` | 开启 JSON-RPC 与 REST 接口的 CORS 预检与响应头（默认 `*`） |
| `WithCORSAllowedOrigins` | 无 | 指定允许跨域的 Origin 白名单并开启 CORS（生产推荐） |
| `WithReadTimeout` | `60s` | 限制读取整个请求的时间 |
| `WithWriteTimeout` | `0` | 限制写响应的时间；默认关闭以保护 SSE |
| `WithIdleTimeout` | `120s` | HTTP keep-alive 空闲超时 |
| `WithSSEKeepAlive` | `0` | 定期发送 SSE 注释；默认关闭 |

如果生产环境只希望暴露一种协议（例如只开 REST 或只开 JSON-RPC），可通过 `server.WithJSONRPCEnabled(false)` 或 `server.WithRESTEnabled(false)` 关闭另一方，并让 `AgentCard.SupportedInterfaces` 只保留对应的接口声明。

### 5.3 为什么默认不设置 WriteTimeout？

SSE（Server-Sent Events，服务端持续向客户端推送事件的长连接）可能持续数分钟。`net/http.Server.WriteTimeout` 约束的是整个响应写入周期，不是单次写操作；设置过短会把正常执行的流式任务提前切断。

因此：

- `WithWriteTimeout` 默认是 `0`；
- 业务执行超时优先由请求 `context.Context` 控制；
- 如果网关会关闭空闲连接，可启用 `WithSSEKeepAlive`。

### 5.4 REST 前缀为什么必须和 Agent Card 一致？

如果服务使用：

```go
server.WithRESTPrefix("/a2a")
```

那么 Card 中的 REST 地址必须是：

```go
a2a.NewAgentInterface(
    "http://host/a2a",
    a2a.TransportProtocolHTTPJSON,
)
```

官方 REST 客户端会以 Card 中的 URL 为基址拼接 `/message:send` 等路径。前缀遗漏会导致客户端请求到错误地址。

## 6. 当前能用什么，哪些还在规划中？

### 已实现并验证

- Agent Card 静态发布；
- JSON-RPC 与 REST 双绑定；
- `SendMessage`：直接返回 Message 或等待 Task 终态；
- `SendStreamingMessage`：通过 SSE 推送任务事件；
- `GetTask`、`SubscribeToTask`、`CancelTask`；
- 双绑定共享 Task 状态；
- 自定义路由、HTTP 超时和 SSE 保活；
- `Start`、`Stop` 与 `Handler` 三种集成方式；
- 与官方 A2A Go SDK 的互操作测试。

### 当前不包含

- `trpc.Server` 服务注册或 tRPC 插件；
- `/v3` 自有客户端封装，请直接使用官方 `a2aclient`；
- 鉴权与多租户任务列表；
- Push Notification 和 Extended Agent Card 配置；
- Redis TaskStore、集群事件队列和任务队列；
- OpenTelemetry 与 TTFT 指标封装；
- A2A v0.2.x 线协议兼容。

默认 Handler 使用官方 SDK 的内存任务状态，适合开发和单实例接入。当前 `server.New` 没有暴露自定义 `TaskStore` 等 `a2asrv.RequestHandlerOption`，因此不要把它描述为已经支持持久化或集群部署。

## 7. 应该选择哪个版本？

| 模块 | 协议与定位 | Go 基线 |
| --- | --- | --- |
| `trpc.group/trpc-go/trpc-a2a-go` | 存量 A2A v0.2.x | Go 1.20 |
| `trpc.group/trpc-go/trpc-a2a-go/v2` | 自研 A2A v1.0 实现 | Go 1.20 |
| `trpc.group/trpc-go/trpc-a2a-go/v3` | 基于官方 A2A Go SDK 的新接入层 | Go 1.25.0 |

`/v3` 当前版本基线：

| 项目 | 基线 |
| --- | --- |
| Go 模块 | `trpc.group/trpc-go/trpc-a2a-go/v3` |
| Go 工具链 | `Go 1.25.0` |
| 官方 SDK | `github.com/a2aproject/a2a-go/v2 v2.5.0` |
| A2A 协议 | A2A `1.0`，取自官方 `a2a.Version` |

这里有两个容易混淆的版本号：

- `a2a-go/v2` 中的 `v2` 是官方 SDK 的 Go 模块主版本；
- `trpc-a2a-go/v3` 中的 `v3` 是本仓库的 Go 模块主版本；
- 两者面向的都是 A2A 1.0 协议。

官方 `a2a-go/v2` 的 `v2.6.0` 及 `main` 已要求 Go 1.26.0，而本模块目标工具链是 Go 1.25.0，因此当前精确锁定 `v2.5.0`。请勿改用伪版本、`main`，或在 `go.mod` 中添加指向其他版本的 `replace`。

## 8. 从哪里继续深入？

```text
v3/
├── server/                       # 对外公开的服务端集成层
├── examples/helloworld/          # 可运行的手册翻译 Agent
├── tests/e2e/                    # JSON-RPC、REST 与跨绑定端到端测试
├── tests/interop/                # 与其他版本的互操作测试（独立 Go module）
└── internal/
    ├── testutil/                 # 仅供仓库测试使用
    └── version/                  # 内部版本基线，不是公开 API
```

推荐按以下顺序阅读：

1. [`examples/helloworld/server/main.go`](./examples/helloworld/server/main.go)：完整服务端接入；
2. [`examples/helloworld/README.md`](./examples/helloworld/README.md)：所有调用命令和协议切换；
3. [`tests/e2e/jsonrpc_test.go`](./tests/e2e/jsonrpc_test.go)：官方客户端的完整任务生命周期；
4. [`tests/e2e/rest_test.go`](./tests/e2e/rest_test.go)：REST 客户端与自定义前缀；
5. [`tests/interop/README.md`](./tests/interop/README.md)：跨版本限制。

## 9. 参与开发

在 `v3/` 目录验证主模块：

```bash
cd v3
GOTOOLCHAIN=go1.25.0 go build ./...
GOTOOLCHAIN=go1.25.0 go test ./...
GOTOOLCHAIN=go1.25.0 go test -race ./...
GOTOOLCHAIN=go1.25.0 go vet ./...
GOTOOLCHAIN=go1.25.0 go mod tidy -diff
```

在独立的互操作模块中验证：

```bash
cd v3/tests/interop
GOTOOLCHAIN=go1.25.0 go test -race ./...
GOTOOLCHAIN=go1.25.0 go vet ./...
GOTOOLCHAIN=go1.25.0 go mod tidy -diff
```

本地跨模块开发可以使用 `go.work`，但不要提交 `go.work` 或 `go.work.sum`。`v3/` 的依赖也不得写入仓库根模块，以免抬高存量模块的 Go 1.20 基线。
