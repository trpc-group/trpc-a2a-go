# Redis 合并快照持久化示例

演示 **`TaskPersistenceCoalesced`**：**每条 chunk 仍立即 `XADD` 流式事件**，**完整 `task:*` JSON** 仅在时间/条数阈值（或 status / 终态前）合并写入。

English version: [README.md](./README.md).

## 概览

| 组件 | 作用 |
|------|------|
| **Server** | 通过 Redis TaskManager 流式输出**不断增长的 Artifact**（多次 `AppendArtifact`），并启用合并快照 |
| **Client** | 调用 A2A `message/stream`，结束后 **`tasks/get`** 校验 Task 已完整落库 |

本示例演示如何减少大 `SET task:*` 操作。跨 Pod 查询与故障恢复用例见 [`task_replay_test.go`](../../taskmanager/redis/task_replay_test.go)。

与 [`examples/redis`](../redis/README_zh.md) 对照：后者使用默认 **`TaskPersistencePerEvent`**（每个 Task 变更事件都 SET 完整快照）。

### 持久化流程（Coalesced）

```text
每条 chunk：
  XADD 流式事件          （始终执行，单条约 KB 级）
  进程内合并完整 Task
  跳过 SET task:*        （多数情况，仅 PEXPIRE 续期）

达到阈值、提交状态或在有待刷增量时发送独立 Message：
  SET 完整 task:*
  SET task-snapshot-cursor:*（flush Lua 中与 Stream 尾部对齐）
```

不创建 `artifact-parts:*` Sidecar。

### 如果执行 Pod 在第 40 个分片后退出，会丢数据吗？

假设每 32 个分片写一次完整快照。Pod A 已向 Redis 提交 40 个分片，`task:*` 只保存了前 32 个。Pod B 调用 `tasks/get` 时，会同时读取快照、快照对应的事件位置（游标）和当时的 Stream 尾部，再按顺序补上第 33～40 个分片。查询不会一直追着新事件跑，也不会把结果写回 Redis。`FlushOnGetTask` 仅用于额外要求执行 Pod 在本地查询前刷新。`tasks/list` 仍读取已保存的快照。

如果 A 异常退出，执行租约到期后，新执行者会在接管时恢复并保存这 40 个分片。若此时直接取消，取消操作也会保留全部 40 个分片，并在提交前确认快照、游标和流尾都没变。这里恢复的是已提交的任务内容，不会自动重启模型，也无法恢复尚未提交的输出。

所有副本应使用相同的持久化模式、Stream 长度和 Push 开关。以上保证以 Redis 中的任务未过期、快照、游标和事件日志未被独立删除或驱逐为前提。SDK 为快照游标预留一个位置，实际刷新阈值不超过 `TaskEventStreamMaxLen - 1`；长度为 1 时逐事件写快照。独立 Message 发送前会先刷新待写内容。若并发裁剪导致游标不可用，SDK 会重新读取快照；仍无法回放或遇到损坏的事件时返回错误，不用不完整的结果覆盖快照。

### 如何测量完整写入路径？

在仓库根目录运行，Go 工作区需同时使用根模块和 `./taskmanager/redis`。请指定独占的临时 Redis 实例，测试会创建带过期时间的任务，并读取实例级 `INFO CPU`。

```bash
A2A_REDIS_BENCH_ADDR=127.0.0.1:6379 go test ./taskmanager/redis \
  -run '^$' -bench '^BenchmarkRealRedisArtifactStream$' -benchtime=1x -count=3
```

每次迭代通过执行引擎处理 1500 个 256 字节分片，包含初始状态和终态提交。`redis-ms/op` 是每条流的 Redis 进程 CPU 时间，`flushes/op` 是独立快照刷新次数，不包括状态提交。默认配置在没有超过 200ms 的停顿时会独立刷新 46 次。

## 前置条件

- Go 1.20+
- Redis 5.0+
- 在仓库 **`examples`** Go module 目录下运行

启动 Redis：

```bash
docker run --rm -p 6379:6379 redis:7-alpine
redis-cli ping   # 应返回 PONG
```

## 运行服务端

```bash
cd examples
go run ./redis-coalesced/server
```

默认**每个请求**：

| 参数 | 默认值 | 含义 |
|------|--------|------|
| `-chunks` | 64 | 流式 artifact 块数 |
| `-chunk-bytes` | 2048 | 每块文本字节数 |
| `-chunk-delay` | 10ms | 块间延迟 |
| `-flush-interval` | 200ms | Stream 静默该时长后刷 pending 快照 |
| `-max-buffered-events` | 32 | 累计多少条 artifact 事件后强制 flush |
| `-stream-max-len` | 1000 | 单 Task Stream 的近似 `MAXLEN ~` 上限 |
| `-addr` | `:8081` | 监听地址 |
| `-redis-addr` | `localhost:6379` | Redis 地址 |

完整参数示例：

```bash
go run ./redis-coalesced/server \
  -addr :8081 \
  -public-url http://localhost:8081/ \
  -redis-addr localhost:6379 \
  -redis-password '' \
  -chunks 128 \
  -chunk-bytes 4096 \
  -chunk-delay 10ms \
  -flush-interval 200ms \
  -max-buffered-events 32 \
  -stream-max-len 1000
```

## 运行客户端

另开终端：

```bash
cd examples
go run ./redis-coalesced/client
```

```bash
go run ./redis-coalesced/client \
  -addr http://localhost:8081/ \
  -text "generate a large streamed artifact" \
  -timeout 30s
```

客户端会打印 Task 快照、阶段性 artifact 进度；流结束后 **`tasks/get`** 核对持久化中的 artifact parts 数量。

## 观察 Redis 写入

第三个终端：

```bash
redis-cli MONITOR
```

预期现象：

- **每条** artifact chunk 都有 **`XADD`**（跨节点事件语义不变）
- **`SET task:*`** 主要在 flush 阈值附近及 **status / completed** 切换时
- 每次完整 Task flush 会更新 **`task-snapshot-cursor:*`**
- **没有** `HSET artifact-parts:*`

### 近似对比 PerEvent 写入频率

便于在 MONITOR 里对比「几乎每条都 SET task」的效果（与 `examples/redis` 不完全等同，但直观）：

```bash
go run ./redis-coalesced/server -max-buffered-events 1
```

持续高频 chunk 时，刷盘主要由 **`MaxBufferedTaskEvents`** 决定；**`SnapshotFlushInterval`** 在流式停顿后触发。

### 加重负载（更接近慢查询场景）

增大合并后的 Task JSON，更容易在 MONITOR 里看出合并写收益：

```bash
go run ./redis-coalesced/server -chunks 200 -chunk-bytes 8192 -max-buffered-events 32
```

## 库侧配置参考

```go
cfg := redis.CoalescedTaskPersistenceDefaults()
cfg.SnapshotFlushInterval = 200 * time.Millisecond
cfg.MaxBufferedTaskEvents = 32
cfg.FlushOnGetTask = false

manager, err := redis.NewTaskManager(
    processor,
    redisClient,
    redis.WithTaskPersistence(cfg),
    redis.WithTaskEventStreamMaxLen(1000),
)
```

未设置 `WithTaskPersistence` 时，仍为默认 **`TaskPersistencePerEvent`**，与升级前行为一致。
