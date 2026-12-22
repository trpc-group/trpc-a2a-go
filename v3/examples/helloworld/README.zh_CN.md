# Hello World (`trpc-a2a-go/v3`)

[English](./README.md) | 简体中文

这个最小示例用于演示基于 `trpc-a2a-go/v3` 与官方 A2A Go SDK 的完整服务端/客户端闭环：

- 使用官方 `a2asrv.AgentExecutor`（`manual-translator`，手册翻译示例）；
- 单个 `a2asrv.RequestHandler` 同时对外提供 **JSON-RPC**（`/invoke`）和/或 **REST / HTTP+JSON**（`/`）两种协议绑定；
- 发送短文本直接返回 `Message`；以 `manual:` 开头的请求会创建流式 `Task`，按章节逐步推送 `Artifact` 增量；
- 提供可直接运行的官方 `a2aclient` 客户端示例（`./examples/helloworld/client`），以及覆盖全部操作的 `curl` 命令；
- 提供单文件可视化交互页面（`./examples/helloworld/index.html`），可离线动画演示或直连服务端体验双协议与流式 Task 生命周期；
- 支持收到 `SIGINT`/`SIGTERM` 后优雅停机。

## 终端 1：启动服务端

进入 `v3/` 目录运行：

```bash
cd v3
GOTOOLCHAIN=go1.25.0 go run ./examples/helloworld/server
```

常用启动参数：

- `-addr 127.0.0.1:8080`（传入 `:8080` 等通配监听地址时，Agent Card 会自动填为 `127.0.0.1` 便于客户端访问）
- `-enable-jsonrpc=true`（设为 `-enable-jsonrpc=false` 可切换为纯 REST 模式）
- `-jsonrpc-path /invoke`
- `-enable-rest=true`（设为 `-enable-rest=false` 可切换为纯 JSON-RPC 模式）
- `-rest-prefix /`（例如传入 `-rest-prefix /a2a` 将 REST 挂载到 `/a2a` 前缀下）
- `-cors=false`（设为 `-cors=true` 可为浏览器直连调试开启 CORS 响应头与 `OPTIONS` 预检）
- `-chapter-delay 300ms`（在终端用 `curl` 手动测试在途 `GetTask` / `SubscribeToTask` / `CancelTask` 时，建议调大为例如 `10s`）

## 终端 2（方式 A）：运行官方 Go 客户端

在 `v3/` 目录下执行：

```bash
cd v3
# 默认传输方式（根据 Agent Card 自动选择；双协议同时开启时优先选 JSON-RPC）
GOTOOLCHAIN=go1.25.0 go run ./examples/helloworld/client

# 显式指定使用 REST（HTTP+JSON）
GOTOOLCHAIN=go1.25.0 go run ./examples/helloworld/client -transport rest
```

客户端会自动完成：发现 Agent Card → 发送短消息 → 发起流式 `Task` 并在任务运行中调用 `GetTask` → 再发起第二个任务并调用 `CancelTask` 取消。

## 终端 2（方式 B）：打开可视化交互页面（`index.html`）

带上 `-cors` 启动服务端（建议配合 `-chapter-delay 2s`，方便直观观察运行中的 `WORKING` 状态并手动点击 `GetTask` / `CancelTask`）：

```bash
cd v3
GOTOOLCHAIN=go1.25.0 go run ./examples/helloworld/server -cors -chapter-delay 2s
```

然后用浏览器直接打开 `v3/examples/helloworld/index.html`（也可以不启动服务端，直接点击页面右上角的“离线模拟”按钮动画演示两条执行路径）。

## 终端 2（方式 C）：使用 `curl` 手动调用

### 1. 查看 Agent Card

```bash
curl -s http://127.0.0.1:8080/.well-known/agent-card.json | jq .
```

默认参数下，返回的 Agent Card 会同时声明 `JSONRPC`（`http://127.0.0.1:8080/invoke`）和 `HTTP+JSON`（`http://127.0.0.1:8080`）。

### 2. 通过 JSON-RPC 调用

短文本直接返回 `Message`：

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

长手册流式 `Task`：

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

查询、订阅或取消 JSON-RPC 创建的 `Task`（注意启动服务端时加上 `-chapter-delay 10s`，留出足够时间在终端输入以下命令）：

```bash
# GetTask 查询任务快照
curl -s -X POST http://127.0.0.1:8080/invoke \
  -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":"3","method":"GetTask","params":{"id":"<TASK_ID>"}}' | jq .

# SubscribeToTask 订阅后续事件
curl -N -X POST http://127.0.0.1:8080/invoke \
  -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":"4","method":"SubscribeToTask","params":{"id":"<TASK_ID>"}}'

# CancelTask 取消运行中的任务
curl -s -X POST http://127.0.0.1:8080/invoke \
  -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":"5","method":"CancelTask","params":{"id":"<TASK_ID>"}}' | jq .
```

### 3. 切换到 REST（HTTP+JSON）调用

短文本直接返回 `Message`：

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

长手册流式 `Task`：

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

查询、订阅或取消由任意协议创建的 `Task`（将 `<TASK_ID>` 替换为实际任务 ID；测试在途取消或订阅时请配合 `-chapter-delay 10s`）：

```bash
curl -s http://127.0.0.1:8080/tasks/<TASK_ID> | jq .
curl -N -X POST http://127.0.0.1:8080/tasks/<TASK_ID>:subscribe
curl -s -X POST http://127.0.0.1:8080/tasks/<TASK_ID>:cancel | jq .
```
