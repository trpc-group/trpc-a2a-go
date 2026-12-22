# 基于官方 A2A Go SDK 的 v3 服务端集成

本文面向准备接入 `trpc-a2a-go/v3` 的开发者，介绍本次改动解决了什么问题、为什么这样设计，以及怎样把一个 Agent 发布成可被其他 Agent 调用的 A2A 服务。

全文使用“手册翻译 Agent”作为例子：

- 输入 `Hello A2A` 时，直接返回一句译文；
- 输入 `manual: Chapter 1 | Chapter 2` 时，创建一个长任务，逐章返回翻译结果；
- Web 页面使用 REST，内部服务使用 JSON-RPC，但两端需要查询和操作同一个任务。

## 1. 背景

### 1.1 用户原来遇到了什么问题？

`trpc-a2a-go` 已经存在两条代码线：

- 根模块面向存量 A2A v0.2.x 用户；
- `/v2` 模块实现 A2A v1.0，并提供了一套 tRPC 自有协议类型和任务管理模型。

随着 A2A 协议和官方 Go SDK 持续演进，如果项目继续独立维护协议类型、传输层和任务执行内核，就需要不断追赶官方行为，还可能出现“线上的 JSON 看起来一致，但默认值、错误码或任务状态不一致”的问题。

对手册翻译 Agent 的开发者来说，真正想做的是翻译业务，而不是重复处理以下问题：

- JSON-RPC 和 REST 应该怎样暴露；
- Agent Card 应该从哪个固定地址获取；
- 流式任务如何通过 SSE 持续返回事件；
- 一个协议创建的任务能否被另一个协议查询或取消；
- 服务怎样优雅启动、停止，并避免网关提前关闭流。

因此，本次新增独立的 `trpc-a2a-go/v3` 模块，将项目定位调整为：

> 官方 A2A Go SDK 负责协议、任务处理和客户端；`trpc-a2a-go/v3` 负责服务发布及 tRPC 生产环境所需的接入能力。

### 1.2 为什么要新增 `/v3`，而不是直接修改 `/v2`？

这不是一次普通依赖升级。`/v2` 使用自有协议类型和执行模型，而 `/v3` 直接使用官方 SDK 的 `a2a`、`a2asrv` 和 `a2aclient`。公开类型与业务接口都发生了变化，属于破坏性升级。

另外，官方 SDK `github.com/a2aproject/a2a-go/v2@v2.5.0` 要求 Go 1.25，而根模块和现有 `/v2` 的 Go 基线仍是 1.20。独立模块可以让新用户使用官方 SDK，同时不强迫存量用户立刻升级工具链。

本次版本关系如下：

| 模块 | 定位 | Go 基线 |
| --- | --- | --- |
| `trpc.group/trpc-go/trpc-a2a-go` | 存量 A2A v0.2.x | Go 1.20 |
| `trpc.group/trpc-go/trpc-a2a-go/v2` | tRPC 自研 A2A v1.0 实现 | Go 1.20 |
| `trpc.group/trpc-go/trpc-a2a-go/v3` | 基于官方 A2A Go SDK 的服务端集成层 | Go 1.25 |

`trpc-a2a-go/v3` 和官方 `a2a-go/v2` 中的数字是各自 Go 模块的主版本号，两者实现的协议都是 A2A v1.0。

## 2. 需求

### 2.1 作为 Agent 开发者，我需要什么？

以手册翻译 Agent 为例，开发者只应关注两类输入：

1. 短文本立即返回 Agent Message；
2. 长手册创建 Task，并按“已提交、处理中、产物更新、已完成”的顺序产生事件。

服务接入层需要提供以下能力：

- 直接使用官方 `a2a` 协议类型，不再维护一套重复模型；
- 接收官方 `a2asrv.AgentExecutor` 业务执行器；
- 发布标准的 Agent Card；
- 同时支持 JSON-RPC 和 REST（官方名称为 HTTP+JSON）；
- 支持 `SendMessage`、`SendStreamingMessage`、`GetTask`、`SubscribeToTask` 和 `CancelTask`；
- 让两种协议共享任务状态；
- 提供 HTTP 启停、优雅退出、超时、CORS 和 SSE 保活配置；
- 对非法路径、冲突路由和无效配置尽早报错；
- 提供可运行的服务端、客户端、页面示例和端到端测试。

### 2.2 调用方需要什么？

调用方不需要学习一套新的 tRPC 客户端。它可以先发现 Agent Card，再由官方 `a2aclient` 根据 Card 中声明的接口选择 JSON-RPC 或 REST。

例如，内部服务可以优先使用 JSON-RPC，浏览器页面可以使用 REST。只要它们连接同一个 `/v3` 服务端，就可以共同完成下面的操作：

1. JSON-RPC 创建翻译任务；
2. REST 查询任务当前进度；
3. REST 订阅后续章节；
4. JSON-RPC 或 REST 取消任务；
5. 两端读取相同的最终状态和翻译产物。

### 2.3 本次改动不解决哪些问题？

本次目标是完成官方 SDK 服务端的最小可用闭环，不包含以下能力：

- `trpc.Server` 服务注册或 tRPC 插件接入；
- `/v3` 自有客户端封装；
- JWT、API Key、OAuth2 和多租户鉴权；
- Redis TaskStore、集群事件队列和任务队列；
- OpenTelemetry、TTFT 等可观测性封装；
- Push Notification 和 Extended Agent Card 配置；
- A2A v0.2.x 线协议兼容。

当前任务状态由官方 SDK 的内存实现维护，适合开发验证和单实例服务。需要持久化、跨实例订阅或故障恢复的生产场景，仍需等待后续存储与队列扩展。

## 3. 方案

### 3.1 整体调用链是什么？

`server.New` 只创建一个官方 `a2asrv.RequestHandler`，JSON-RPC 和 REST 绑定共同使用它：

```text
                                    ┌─ JSON-RPC：/invoke
调用方 ── 发现 Agent Card ── HTTP ──┼─ REST：/message:send、/message:stream、/tasks/...
                                    └─ Agent Card：/.well-known/agent-card.json
                                                   │
                                                   ▼
                                      同一个 RequestHandler
                                                   │
                                                   ▼
                                         业务 AgentExecutor
                                                   │
                                                   ▼
                                  官方内存任务状态与事件管理
```

共享 `RequestHandler` 是双协议一致性的关键。如果为两种协议分别创建 Handler，JSON-RPC 创建的翻译任务就可能无法被 REST 查询。

### 3.2 为什么直接暴露官方类型？

`/v3` 的公开 API 直接接收官方 `a2asrv.AgentExecutor` 和 `a2a.AgentCard`，调用方也直接使用官方 `a2aclient`。

这样设计有三个目的：

1. 业务代码只维护一套 A2A 类型；
2. 协议行为和错误语义由官方 SDK 提供；
3. 将来升级官方 SDK 时，可以聚焦服务集成层，而不是再次转换整套领域模型。

因此，新业务不需要定义 `Message`、`Task` 或 `AgentCard` 的 tRPC 别名。

### 3.3 短请求和长任务怎样统一？

官方 `AgentExecutor` 使用 `iter.Seq2[a2a.Event, error]` 返回事件。可以把它理解为“业务每完成一步，就向协议层交付一个事件”。

手册翻译 Agent 有两条执行路径：

```text
短文本：
Message("Hello A2A")
  └─ Message("translated: Hello A2A")

长手册：
Message("manual: Chapter 1 | Chapter 2")
  └─ Task(SUBMITTED)
     └─ Status(WORKING)
        └─ Artifact("translated[Chapter 1]")
           └─ Artifact append("translated[Chapter 2]")
              └─ Status(COMPLETED)
```

同一个执行器可以同时服务阻塞和流式请求：

- `SendMessage` 会等待任务进入终态，再返回完整 Task；
- `SendStreamingMessage` 会通过 SSE 逐个返回中间事件；
- `GetTask` 查询当前快照；
- `SubscribeToTask` 先返回快照，再返回后续增量；
- `CancelTask` 调用执行器的 `Cancel`，将任务推进到 `CANCELED`。

### 3.4 为什么把 HTTP 生命周期放在集成层？

官方 SDK 提供协议 Handler，但一个可运行的服务还需要监听端口、设置超时和优雅退出。本次新增的 `Server` 将这些通用逻辑封装起来，同时保留 `Handler()`，方便已有应用接管 `http.Server`。

流式任务需要特别处理写超时。Go 的 `http.Server.WriteTimeout` 约束整个响应周期，设置过短会把正常的 SSE 长连接切断。因此默认值为 `0`，业务超时应优先通过请求上下文控制；如果网关会关闭空闲连接，可以启用 SSE keep-alive。

## 4. 具体实现

### 4.1 模块与版本基线

新增 `v3/go.mod`，形成可独立构建和发布的 Go 模块：

```text
module trpc.group/trpc-go/trpc-a2a-go/v3
go 1.25.0
github.com/a2aproject/a2a-go/v2 v2.5.0
```

官方 SDK v2.6.0 及其后续主线要求 Go 1.26，不符合本模块 Go 1.25 的约束，因此当前精确锁定 v2.5.0。`internal/version` 同步记录 SDK、Go 和协议版本基线，测试会防止版本信息意外漂移。

### 4.2 服务端封装

`server/server.go` 实现了 `Server`：

- `New(executor, card, opts...)`：校验配置并组装官方 Handler；
- `Handler()`：返回 `http.Handler`，供现有 HTTP 服务挂载；
- `Start(address)`：监听地址并阻塞提供服务；
- `Stop(ctx)`：等待在途请求完成后优雅退出。

创建服务时，默认挂载三类入口：

| 入口 | 默认路径 | 作用 |
| --- | --- | --- |
| Agent Card | `/.well-known/agent-card.json` | 供客户端发现服务能力 |
| JSON-RPC | `/invoke` | 提供 A2A JSON-RPC 操作 |
| REST | `/` | 提供 `/message:send`、`/message:stream`、`/tasks/...` 等操作 |

服务可以只启用一种协议，但不能同时关闭 JSON-RPC 和 REST。

### 4.3 配置与防御校验

`server/options.go` 提供以下配置：

- `WithJSONRPCEnabled`、`WithJSONRPCPath`；
- `WithRESTEnabled`、`WithRESTPrefix`；
- `WithCORSEnabled`、`WithCORSAllowedOrigins`；
- `WithReadTimeout`、`WithWriteTimeout`、`WithIdleTimeout`；
- `WithSSEKeepAlive`。

构造阶段会拒绝以下高风险配置：

- 执行器或 Agent Card 为空，包括接口中包装的 typed nil；
- 路径不以 `/` 开头、携带查询串或包含空白字符；
- JSON-RPC 使用根路径 `/`；
- 自定义路径覆盖 Agent Card；
- JSON-RPC 路径与 REST 的 `/message:send`、`/tasks/...` 等路由冲突；
- 两种协议同时关闭；
- CORS 白名单为空；
- 超时或 SSE 保活间隔为负数。

这些错误在启动前返回，避免服务上线后才发现部分路由不可用。

### 4.4 CORS、超时与 SSE

CORS 默认关闭，公开的 Agent Card 继续使用官方 Handler 的跨域行为。浏览器需要直连 JSON-RPC 或 REST 时，可以：

```go
server.WithCORSEnabled(true)
```

该写法允许任意来源，适合本地调试。生产环境应显式设置来源白名单：

```go
server.WithCORSAllowedOrigins("https://translator.example.com")
```

HTTP 默认配置为：

- 读取超时 `60s`；
- 写超时 `0`，避免中断长时间 SSE；
- keep-alive 空闲超时 `120s`；
- SSE 保活默认关闭，可按网关空闲连接策略开启。

### 4.5 手册翻译 Agent 如何接入？

第一步，实现官方 `AgentExecutor`。短文本产生 Agent Message，长手册依次产生 Task、状态和 Artifact 事件；耗时操作需要监听 `ctx.Done()`，并在 `yield` 返回 `false` 时尽快停止。

第二步，创建 Agent Card，并填写客户端真实可访问的地址：

```go
baseURL := "http://127.0.0.1:8080"
card := &a2a.AgentCard{
    Name:        "manual-translator",
    Version:     "1.0.0",
    Capabilities: a2a.AgentCapabilities{Streaming: true},
    SupportedInterfaces: []*a2a.AgentInterface{
        a2a.NewAgentInterface(baseURL+"/invoke", a2a.TransportProtocolJSONRPC),
        a2a.NewAgentInterface(baseURL, a2a.TransportProtocolHTTPJSON),
    },
}
```

第三步，创建并启动服务：

```go
srv, err := server.New(
    &manualTranslatorExecutor{},
    card,
    server.WithJSONRPCPath("/invoke"),
    server.WithRESTPrefix("/"),
    server.WithSSEKeepAlive(15*time.Second),
)
if err != nil {
    return err
}
return srv.Start("127.0.0.1:8080")
```

第四步，调用方使用官方客户端发现 Card 并调用：

```go
card, err := agentcard.DefaultResolver.Resolve(ctx, "http://127.0.0.1:8080")
if err != nil {
    return err
}
client, err := a2aclient.NewFromCard(ctx, card)
if err != nil {
    return err
}
result, err := client.SendMessage(ctx, &a2a.SendMessageRequest{
    Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("Hello A2A")),
})
```

Card 同时声明两种协议时，官方客户端默认优先选择 JSON-RPC。需要使用 REST 时，可以通过 `PreferredTransports` 显式指定 `a2a.TransportProtocolHTTPJSON`。

### 4.6 示例与测试覆盖了什么？

`examples/helloworld` 提供完整的手册翻译示例：

- 服务端可切换双协议、纯 JSON-RPC 或纯 REST；
- 官方 Go 客户端演示 Card 发现、短消息、流式任务、在途查询和取消；
- `index.html` 可以离线演示，也可以开启 CORS 后直连服务端；
- 服务端响应 `SIGINT` 和 `SIGTERM`，执行优雅退出。

测试覆盖四个层次：

1. `server` 单元与协议测试：配置校验、路由、CORS、启停、SSE、错误映射和任务生命周期；
2. `tests/e2e`：官方客户端分别通过 JSON-RPC 和 REST 完成发送、流式处理、查询、订阅和取消；
3. 跨协议测试：一个协议创建任务，另一个协议查询、订阅或取消；
4. `tests/interop` 独立模块：验证官方 SDK、`trpc-a2a-go/v2` 与新 `/v3` 的 A2A v1.0 线协议互操作。

可在 `v3/` 目录执行：

```bash
GOTOOLCHAIN=go1.25.0 go build ./...
GOTOOLCHAIN=go1.25.0 go test ./...
GOTOOLCHAIN=go1.25.0 go test -race ./...
GOTOOLCHAIN=go1.25.0 go vet ./...
GOTOOLCHAIN=go1.25.0 go mod tidy -diff
```

互操作测试使用独立 Go 模块，避免将 `/v2` 的旧依赖带入 `/v3` 主模块：

```bash
cd tests/interop
GOTOOLCHAIN=go1.25.0 go test -race ./...
GOTOOLCHAIN=go1.25.0 go vet ./...
GOTOOLCHAIN=go1.25.0 go mod tidy -diff
```

## 5. 常见问题

### 5.1 `/v3` 是不是已经替代根模块和 `/v2`？

不是。根模块和 `/v2` 仍服务存量用户；`/v3` 是基于官方 SDK 的新接入路径。新业务可以优先评估 `/v3`，存量业务应根据所用协议、Go 版本和缺失能力安排迁移。

### 5.2 为什么模块叫 `/v3`，依赖却是官方 `/v2`？

它们属于不同仓库，各自的数字只是 Go 模块主版本号：

- `trpc-a2a-go/v3`：本项目的新主版本；
- `a2a-go/v2`：官方 SDK 的主版本。

两者当前都面向 A2A v1.0 协议。

### 5.3 可以继续使用 `trpc-a2a-go/v2` 客户端吗？

A2A v1.0 的主要 JSON-RPC 操作已经通过互操作测试，包括消息发送、流式处理、查询、重新订阅和取消。

但 `trpc-a2a-go/v2@v2.0.0-alpha.3` 客户端会自动在 endpoint 后追加 `/`。如果服务端是默认精确路径 `/invoke`，实际请求会发往 `/invoke/` 并得到 404。可以升级到保留精确 endpoint 的较新 `/v2` 版本；如果必须使用 alpha.3，则服务端需要将 JSON-RPC 路径配置为 `/invoke/`。

### 5.4 根模块的 A2A v0.2.x 客户端可以直接访问吗？

不可以。v0.2.x 使用 `message/send`、`message/stream`、`tasks/get` 等斜杠分隔的方法名，当前 `/v3` 会返回 JSON-RPC `-32601 Method not found`。该兼容层属于后续规划，不能用官方面向其他旧协议版本的兼容包代替。

### 5.5 为什么没有提供 `/v3` 自有客户端？

本次优先打通官方服务端闭环，调用方直接使用官方 `a2aclient`。这样可以先验证协议与任务行为，避免在服务端语义尚未稳定时固化另一套客户端 API。

### 5.6 能否直接用于多实例生产环境？

当前不建议把内存任务状态当作多实例生产方案。实例重启后任务数据会丢失，不同实例也无法共享任务和订阅事件。生产接入还需要结合负载均衡策略，并等待或实现 Redis TaskStore、事件队列、鉴权与可观测性扩展。

### 5.7 为什么 `WriteTimeout` 默认是 0？

因为 SSE 是长连接。`WriteTimeout` 限制的是整个响应写入周期，而不是两次事件之间的单次写操作。非零值过短时，会在任务仍正常执行时切断连接。业务执行时限应通过 `context.Context` 管理，链路空闲问题可通过 `WithSSEKeepAlive` 处理。

### 5.8 REST 使用自定义前缀时为什么访问失败？

服务端路由和 Agent Card 必须保持一致。例如：

```go
server.WithRESTPrefix("/a2a")
```

对应的 Card 地址必须是 `http://host/a2a`，而不是 `http://host`。官方客户端会以 Card 中的地址为基址拼接 `/message:send` 等路径。

### 5.9 可以只开放一种协议吗？

可以。通过 `WithJSONRPCEnabled(false)` 或 `WithRESTEnabled(false)` 关闭不需要的协议，同时从 Agent Card 的 `SupportedInterfaces` 中移除对应声明。至少要保留一种协议。

### 5.10 Agent Card 会根据监听地址自动生成吗？

不会。`server.New` 只负责发布传入的 Card，不负责推断外部地址。容器监听地址、网关地址和客户端可访问地址可能不同，因此必须由应用填写真实可访问 URL。

### 5.11 这次改动最终给用户带来了什么？

对手册翻译 Agent 的开发者来说，接入流程被收敛为四件事：

1. 用官方类型实现 `AgentExecutor`；
2. 描述真实能力和地址，创建 Agent Card；
3. 用 `server.New` 同时发布 JSON-RPC 与 REST；
4. 让调用方使用官方 `a2aclient` 完成发现和调用。

协议解析、任务状态、SSE 事件和客户端选择交给官方 SDK，`/v3` 则补齐服务路由、配置校验和 HTTP 生命周期。这样既减少了重复协议实现，也为后续接入鉴权、遥测、Redis 和 tRPC 服务治理保留了清晰边界。
