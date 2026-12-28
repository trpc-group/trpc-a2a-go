// Tencent is pleased to support the open source community by making trpc-a2a-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-a2a-go is licensed under the Apache License Version 2.0.

package redis

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	redisclient "github.com/redis/go-redis/v9"

	"trpc.group/trpc-go/trpc-a2a-go/taskmanager/redis/v2/internal/executionlease"
	"trpc.group/trpc-go/trpc-a2a-go/v2/log"
	"trpc.group/trpc-go/trpc-a2a-go/v2/protocol"
	"trpc.group/trpc-go/trpc-a2a-go/v2/taskmanager"
)

// taskEventTransport distributes Task events between Redis TaskManager
// instances. Cursors are opaque and implementations must preserve event order.
// Task snapshots carry the Stream cursor they represent. LoadTaskAndCursor plus
// ReadAfter therefore returns coalesced events after an older snapshot instead
// of losing them behind the current Stream tail.
type taskEventTransport interface {
	// CommitTaskEvent atomically stores a Task snapshot and the event that
	// produced it. allowCreate is true only for a task's first event; later
	// events must not recreate a Task that expired while execution was silent.
	CommitTaskEvent(
		ctx context.Context,
		tenant string,
		owner string,
		task *protocol.Task,
		event protocol.StreamResponse,
		allowCreate bool,
	) error
	// AppendEvent stores an event that does not modify the Task snapshot.
	AppendEvent(
		ctx context.Context,
		tenant string,
		owner string,
		taskID string,
		event protocol.StreamResponse,
	) error
	// LoadTaskAndCursor atomically loads a Task snapshot and the event cursor
	// represented by that snapshot. A subscriber replays later events.
	LoadTaskAndCursor(
		ctx context.Context,
		tenant string,
		owner string,
		taskID string,
	) (*protocol.Task, string, error)
	// ReadAfter returns an ordered batch strictly after cursor and the cursor for
	// the next call. An empty batch is not an error; callers must wait or back off
	// when the cursor also did not advance.
	ReadAfter(
		ctx context.Context,
		tenant string,
		owner string,
		taskID string,
		cursor string,
	) ([]protocol.StreamResponse, string, error)
	// RefreshTaskLease extends an existing live Task and its event journal. It
	// must not create a missing Task.
	RefreshTaskLease(ctx context.Context, tenant string, owner string, taskID string) error
	// FlushExecutionTaskSnapshot writes a complete Task snapshot and its
	// represented Stream cursor without appending another event.
	FlushExecutionTaskSnapshot(
		ctx context.Context,
		tenant, owner, runID string,
		task *protocol.Task,
		cursor string,
	) error
	CommitExecutionTaskEventWithOptions(
		ctx context.Context,
		tenant, owner string,
		runID string,
		task *protocol.Task,
		event protocol.StreamResponse,
		allowCreate bool,
		release bool,
		terminalCanWinCancel bool,
		commitOpts taskCommitOptions,
	) error
}

const (
	// streamPrefix keys the per-task event stream used for cross-node resubscribe.
	// streamKey adds the task key as a Redis Cluster hash tag so the task and
	// stream can be read or written atomically by one script.
	streamPrefix = "stream:"
	// streamDedupePrefix keys the bounded operation journal that makes a Lua
	// write safe when go-redis retries after an ambiguous network failure.
	streamDedupePrefix = "stream-dedupe:"
	// streamField is the single XADD field carrying the JSON-encoded StreamResponse.
	streamField         = "e"
	defaultStreamMaxLen = 10000
	// snapshotCursorPrefix stores the Stream event ID reflected by task:*.
	snapshotCursorPrefix = "task-snapshot-cursor:"
	// streamReadCount caps entries returned per read.
	streamReadCount = 64
)

// taskCommitOptions controls whether commitTaskEventScript writes the complete
// Task snapshot together with the event.
type taskCommitOptions struct {
	skipTaskSet bool
	committedID *string // optional output for a buffered artifact
}

func taskCommitOptionsEmpty(opts taskCommitOptions) bool {
	return !opts.skipTaskSet
}

// Only consult the cache after fencing the run. Acquire replaces task_state
// on every takeover and terminal commits delete the whole execution record.
// Older executions populate the field once from their persisted snapshot.
const executionTaskStateLua = `
local function execution_task_state()
    local state = redis.call('HGET', KEYS[4], 'task_state')
    if not state then
        local task = redis.call('GET', KEYS[1])
        if not task then return '' end
        local decoded = cjson.decode(task)
        state = decoded.status and decoded.status.state or ''
        redis.call('HSET', KEYS[4], 'task_state', state)
    end
    return state
end
local function terminal(state)
    return state == 'TASK_STATE_COMPLETED' or state == 'TASK_STATE_FAILED' or
           state == 'TASK_STATE_CANCELED' or state == 'TASK_STATE_REJECTED'
end
`

const streamTailLua = `
local function stream_tail()
    local tail = redis.call('XREVRANGE', KEYS[2], '+', '-', 'COUNT', 1)
    if #tail == 0 then return '0-0' end
    return tail[1][1]
end
`

// commitTaskEventScript atomically persists a Task snapshot and its event. The
// stream type is checked before either write because Redis scripts are atomic
// with respect to other clients but do not roll back commands after a runtime
// error. The task and stream keys share one Redis Cluster slot (see streamKey).
// The caller supplies the next Task state separately so lease checks do not
// decode its full snapshot. Calls without that argument retain a decode fallback.
var commitTaskEventScript = redisclient.NewScript(executionTaskStateLua + streamTailLua + `
local task_type = redis.call('TYPE', KEYS[1]).ok
if task_type ~= 'none' and task_type ~= 'string' then
    return redis.error_reply('task has wrong type')
end
local stream_type = redis.call('TYPE', KEYS[2]).ok
if stream_type ~= 'none' and stream_type ~= 'stream' then
    return redis.error_reply('task event stream has wrong type')
end
local dedupe_type = redis.call('TYPE', KEYS[3]).ok
if dedupe_type ~= 'none' and dedupe_type ~= 'zset' then
    return redis.error_reply('task event dedupe journal has wrong type')
end
local execution_type = redis.call('TYPE', KEYS[4]).ok
if execution_type ~= 'none' and execution_type ~= 'hash' then
    return redis.error_reply('execution record has wrong type')
end
local existing = redis.call('ZSCORE', KEYS[3], ARGV[7])
if existing then
    -- ZSCORE is a journal sequence, not a Stream ID. Only the latest
    -- operation can safely recover its ID from the tail on a retry.
    if ARGV[14] == '1' then
        if existing ~= redis.call('ZSCORE', KEYS[3], '__seq') then
            return redis.error_reply('buffered commit superseded')
        end
        return stream_tail()
    end
    return existing
end
local next_state = ARGV[13] or ''
local current_state
if ARGV[8] ~= '' then
    local current_run = redis.call('HGET', KEYS[4], 'run_id')
    local lease_until = tonumber(redis.call('HGET', KEYS[4], 'lease_until_ms') or '0')
    local redis_time = redis.call('TIME')
    local now_ms = tonumber(redis_time[1]) * 1000 + math.floor(tonumber(redis_time[2]) / 1000)
    if current_run ~= ARGV[8] or lease_until <= now_ms then
        return redis.error_reply('EXECUTION_STALE')
    end
    if not ARGV[13] then
        local next_task = cjson.decode(ARGV[1])
        next_state = next_task.status and next_task.status.state or ''
    end
    local next_terminal = terminal(next_state)
    if redis.call('HGET', KEYS[4], 'cancel_requested') == '1' then
        local cancel_terminal = next_state == 'TASK_STATE_CANCELED'
        if not cancel_terminal and (not next_terminal or ARGV[12] ~= '1') then
            return redis.error_reply('EXECUTION_CANCEL_REQUESTED')
        end
    end
    current_state = execution_task_state()
    if terminal(current_state) then
        return redis.error_reply('EXECUTION_STALE')
    end
end
if ARGV[6] ~= '1' and task_type == 'none' then
    return redis.error_reply('task does not exist')
end
-- A pre-cursor snapshot covers the old tail, not the event about to be added.
if ARGV[14] == '1' and redis.call('EXISTS', KEYS[5]) == 0 then
    redis.call('SET', KEYS[5], stream_tail(), 'PX', ARGV[5])
end
local event_id = redis.call(
    'XADD', KEYS[2], 'MAXLEN', '~', ARGV[3], '*', ARGV[4], ARGV[2]
)
if (ARGV[14] or '') ~= '1' then
    redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[5])
    redis.call('SET', KEYS[5], event_id, 'PX', ARGV[5])
else
    redis.call('PEXPIRE', KEYS[1], ARGV[5])
    redis.call('PEXPIRE', KEYS[5], ARGV[5])
end
redis.call('PEXPIRE', KEYS[2], ARGV[5])
local sequence = redis.call('ZINCRBY', KEYS[3], 1, '__seq')
redis.call('ZADD', KEYS[3], sequence, ARGV[7])
local excess = redis.call('ZCARD', KEYS[3]) - (tonumber(ARGV[3]) + 1)
if excess > 0 then
    redis.call('ZREMRANGEBYRANK', KEYS[3], 0, excess - 1)
end
redis.call('PEXPIRE', KEYS[3], ARGV[5])
if ARGV[8] ~= '' then
    if terminal(next_state) then
        redis.call('DEL', KEYS[4])
    elseif current_state ~= next_state then
        redis.call('HSET', KEYS[4], 'task_state', next_state)
    end
    if not terminal(next_state) and ARGV[10] == '1' then
        local redis_time = redis.call('TIME')
        local now_ms = tonumber(redis_time[1]) * 1000 + math.floor(tonumber(redis_time[2]) / 1000)
        redis.call('HSET', KEYS[4],
            'yielding', '1',
            'lease_until_ms', now_ms + tonumber(ARGV[9]))
        redis.call('PEXPIRE', KEYS[4], ARGV[11])
    end
elseif execution_type == 'hash' then
    redis.call('HDEL', KEYS[4], 'task_state')
end
return event_id
`)

// flushTaskSnapshotScript persists a task snapshot without appending a stream event.
var flushTaskSnapshotScript = redisclient.NewScript(executionTaskStateLua + streamTailLua + `
local task_type = redis.call('TYPE', KEYS[1]).ok
if task_type ~= 'none' and task_type ~= 'string' then
    return redis.error_reply('task has wrong type')
end
local execution_type = redis.call('TYPE', KEYS[4]).ok
if execution_type ~= 'none' and execution_type ~= 'hash' then
    return redis.error_reply('execution record has wrong type')
end
if ARGV[3] ~= '' then
    local current_run = redis.call('HGET', KEYS[4], 'run_id')
    local lease_until = tonumber(redis.call('HGET', KEYS[4], 'lease_until_ms') or '0')
    local redis_time = redis.call('TIME')
    local now_ms = tonumber(redis_time[1]) * 1000 + math.floor(tonumber(redis_time[2]) / 1000)
    if current_run ~= ARGV[3] or lease_until <= now_ms then
        return redis.error_reply('EXECUTION_STALE')
    end
    if task_type == 'none' or terminal(execution_task_state()) then
        return redis.error_reply('EXECUTION_STALE')
    end
end
local cursor = ARGV[4]
if cursor ~= stream_tail() then
    return redis.error_reply('snapshot does not cover stream tail')
end
redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[2])
redis.call('SET', KEYS[5], cursor, 'PX', ARGV[2])
redis.call('PEXPIRE', KEYS[2], ARGV[2])
redis.call('PEXPIRE', KEYS[3], ARGV[2])
return 1
`)

// appendEventScript persists an event that does not change the Task snapshot.
// Its TTL is capped to the Task's remaining TTL so an event-only write cannot
// leave an orphan stream after the Task expires.
var appendEventScript = redisclient.NewScript(executionTaskStateLua + `
local task_type = redis.call('TYPE', KEYS[1]).ok
if task_type ~= 'none' and task_type ~= 'string' then
    return redis.error_reply('task has wrong type')
end
local stream_type = redis.call('TYPE', KEYS[2]).ok
if stream_type ~= 'none' and stream_type ~= 'stream' then
    return redis.error_reply('task event stream has wrong type')
end
local dedupe_type = redis.call('TYPE', KEYS[3]).ok
if dedupe_type ~= 'none' and dedupe_type ~= 'zset' then
    return redis.error_reply('task event dedupe journal has wrong type')
end
local execution_type = redis.call('TYPE', KEYS[4]).ok
if execution_type ~= 'none' and execution_type ~= 'hash' then
    return redis.error_reply('execution record has wrong type')
end
local existing = redis.call('ZSCORE', KEYS[3], ARGV[4])
if existing then
    return existing
end
if task_type == 'none' then
    return redis.error_reply('task does not exist')
end
if ARGV[5] ~= '' then
    local current_run = redis.call('HGET', KEYS[4], 'run_id')
    local lease_until = tonumber(redis.call('HGET', KEYS[4], 'lease_until_ms') or '0')
    local redis_time = redis.call('TIME')
    local now_ms = tonumber(redis_time[1]) * 1000 + math.floor(tonumber(redis_time[2]) / 1000)
    if current_run ~= ARGV[5] or lease_until <= now_ms then
        return redis.error_reply('EXECUTION_STALE')
    end
    if redis.call('HGET', KEYS[4], 'cancel_requested') == '1' then
        return redis.error_reply('EXECUTION_CANCEL_REQUESTED')
    end
    if terminal(execution_task_state()) then
        return redis.error_reply('EXECUTION_STALE')
    end
end
local task_ttl = redis.call('PTTL', KEYS[1])
local event_id = redis.call(
    'XADD', KEYS[2], 'MAXLEN', '~', ARGV[2], '*', ARGV[3], ARGV[1]
)
-- The engine flushed pending artifacts before this message. Moving the
-- anchor keeps even a long series of messages from trimming it away.
if ARGV[6] == '1' then
    redis.call('SET', KEYS[5], event_id)
    if task_ttl ~= -1 then redis.call('PEXPIRE', KEYS[5], math.max(1, task_ttl)) end
end
local sequence = redis.call('ZINCRBY', KEYS[3], 1, '__seq')
redis.call('ZADD', KEYS[3], sequence, ARGV[4])
local excess = redis.call('ZCARD', KEYS[3]) - (tonumber(ARGV[2]) + 1)
if excess > 0 then
    redis.call('ZREMRANGEBYRANK', KEYS[3], 0, excess - 1)
end
if task_ttl == -1 then
    redis.call('PERSIST', KEYS[2])
    redis.call('PERSIST', KEYS[3])
else
    redis.call('PEXPIRE', KEYS[2], math.max(1, task_ttl))
    redis.call('PEXPIRE', KEYS[3], math.max(1, task_ttl))
end
return event_id
`)

// readAfterScript reads strictly after the cursor and checks Task existence at
// the same Redis linearization point. Keeping both operations in one script
// halves idle subscriber traffic without pinning a shared pool connection.
var readAfterScript = redisclient.NewScript(`
local entries = redis.call('XRANGE', KEYS[2], ARGV[1], '+', 'COUNT', tonumber(ARGV[2]) + 1)
local result = {}
local event_count = 0
for _, entry in ipairs(entries) do
    if entry[1] ~= ARGV[1] and event_count < tonumber(ARGV[2]) then
        local payload = ''
        for field_index = 1, #entry[2], 2 do
            if entry[2][field_index] == ARGV[3] then
                payload = entry[2][field_index + 1]
                break
            end
        end
        table.insert(result, entry[1])
        table.insert(result, payload)
        event_count = event_count + 1
    end
end
if #result == 0 and redis.call('EXISTS', KEYS[1]) == 0 then
    return redis.error_reply('task does not exist')
end
return result
`)

// refreshTaskLeaseScript conditionally renews the Task, Stream, and dedupe
// journal in one cluster slot. PEXPIRE returns zero for a missing Task, so a
// late heartbeat cannot resurrect an expired execution.
var refreshTaskLeaseScript = redisclient.NewScript(`
if redis.call('PEXPIRE', KEYS[1], ARGV[1]) == 0 then
    return 0
end
redis.call('PEXPIRE', KEYS[2], ARGV[1])
redis.call('PEXPIRE', KEYS[3], ARGV[1])
redis.call('PEXPIRE', KEYS[4], ARGV[1])
return 1
`)

// loadTaskAndCursorScript returns a Task snapshot and the event cursor stored
// with that exact snapshot. Coalesced events after the cursor are replayed by
// the subscriber instead of being skipped.
var loadTaskAndCursorScript = redisclient.NewScript(streamTailLua + `
local task = redis.call('GET', KEYS[1])
if not task then
    return {0, '', '0-0'}
end
if ARGV[1] == 'tail' then return {1, task, stream_tail()} end
local cursor = redis.call('GET', KEYS[3])
if ARGV[1] == 'view' then
    local tail = stream_tail()
    return {1, task, cursor or tail, tail}
end
return {1, task, cursor or stream_tail()}
`)

type redisTaskEventTransport struct {
	client                 redisclient.UniversalClient
	coalesced              bool
	expiration             time.Duration
	streamMaxLen           int64
	executionLeaseDuration time.Duration
	executionRetention     time.Duration
}

var _ taskEventTransport = (*redisTaskEventTransport)(nil)
var _ executionlease.Backend = (*redisTaskEventTransport)(nil)

func newRedisTaskEventTransport(
	client redisclient.UniversalClient,
	expiration time.Duration,
	streamMaxLen int64,
) *redisTaskEventTransport {
	if streamMaxLen <= 0 {
		streamMaxLen = defaultStreamMaxLen
	}
	leaseDuration := 30 * time.Second
	if expiration < 2*leaseDuration {
		leaseDuration = expiration / 2
	}
	if leaseDuration < 30*time.Millisecond {
		leaseDuration = 30 * time.Millisecond
	}
	executionRetention := expiration
	if executionRetention < 2*leaseDuration {
		executionRetention = 2 * leaseDuration
	}
	return &redisTaskEventTransport{
		client:                 client,
		expiration:             expiration,
		streamMaxLen:           streamMaxLen,
		executionLeaseDuration: leaseDuration,
		executionRetention:     executionRetention,
	}
}

// streamKey shares the task key's Redis Cluster slot without changing the
// existing task key. taskCompanionKey preserves the established key format for
// generated IDs and handles braces in legacy/custom IDs.
func streamKey(tenant, owner, taskID string) string {
	return taskCompanionKey(streamPrefix, taskKey(tenant, owner, taskID))
}

func streamDedupeKey(tenant, owner, taskID string) string {
	return taskCompanionKey(streamDedupePrefix, taskKey(tenant, owner, taskID))
}

func snapshotCursorKey(tenant, owner, taskID string) string {
	return taskCompanionKey(snapshotCursorPrefix, taskKey(tenant, owner, taskID))
}

func (t *redisTaskEventTransport) CommitTaskEvent(
	ctx context.Context,
	tenant string,
	owner string,
	task *protocol.Task,
	event protocol.StreamResponse,
	allowCreate bool,
) error {
	return t.commitTaskEventWithOperationID(
		ctx, tenant, owner, task, event, allowCreate, "op-"+protocol.GenerateMessageID(),
	)
}

func (t *redisTaskEventTransport) commitTaskEventWithOperationID(
	ctx context.Context,
	tenant string,
	owner string,
	task *protocol.Task,
	event protocol.StreamResponse,
	allowCreate bool,
	operationID string,
) error {
	return t.commitTaskEventWithLease(
		ctx, tenant, owner, task, event, allowCreate, operationID, "", false, false, taskCommitOptions{},
	)
}

func (t *redisTaskEventTransport) commitTaskEventWithLease(
	ctx context.Context,
	tenant string,
	owner string,
	task *protocol.Task,
	event protocol.StreamResponse,
	allowCreate bool,
	operationID string,
	runID string,
	release bool,
	terminalCanWinCancel bool,
	commitOpts taskCommitOptions,
) error {
	var taskBytes []byte
	if !commitOpts.skipTaskSet {
		var err error
		taskBytes, err = json.Marshal(task)
		if err != nil {
			return fmt.Errorf("failed to serialize task: %w", err)
		}
	}
	eventBytes, err := json.Marshal(event)
	if err != nil {
		return fmt.Errorf("failed to serialize task event: %w", err)
	}
	allowCreateFlag := 0
	if allowCreate {
		allowCreateFlag = 1
	}
	releaseFlag := 0
	if release {
		releaseFlag = 1
	}
	terminalCanWinCancelFlag := 0
	if terminalCanWinCancel {
		terminalCanWinCancelFlag = 1
	}
	skipTaskSetFlag := 0
	if commitOpts.skipTaskSet {
		skipTaskSetFlag = 1
	}
	id, err := commitTaskEventScript.Run(
		ctx,
		t.client,
		[]string{
			taskKey(tenant, owner, task.ID),
			streamKey(tenant, owner, task.ID),
			streamDedupeKey(tenant, owner, task.ID),
			executionKey(tenant, owner, task.ID),
			snapshotCursorKey(tenant, owner, task.ID),
		},
		taskBytes,
		eventBytes,
		t.streamMaxLen,
		streamField,
		t.expiration.Milliseconds(),
		allowCreateFlag,
		operationID,
		runID,
		t.executionLeaseDuration.Milliseconds(),
		releaseFlag,
		t.executionRetention.Milliseconds(),
		terminalCanWinCancelFlag,
		string(task.Status.State),
		skipTaskSetFlag,
	).Text()
	if err != nil {
		return fmt.Errorf("failed to store task and event: %w", mapExecutionScriptError(err))
	}
	if commitOpts.committedID != nil {
		*commitOpts.committedID = id
	}
	return nil
}

func (t *redisTaskEventTransport) CommitExecutionTaskEvent(
	ctx context.Context,
	tenant, owner string,
	runID string,
	task *protocol.Task,
	event protocol.StreamResponse,
	allowCreate bool,
	release bool,
	terminalCanWinCancel bool,
) error {
	return t.commitTaskEventWithLease(
		ctx, tenant, owner, task, event, allowCreate,
		"op-"+protocol.GenerateMessageID(), runID, release, terminalCanWinCancel, taskCommitOptions{},
	)
}

func (t *redisTaskEventTransport) CommitExecutionTaskEventWithOptions(
	ctx context.Context,
	tenant, owner string,
	runID string,
	task *protocol.Task,
	event protocol.StreamResponse,
	allowCreate bool,
	release bool,
	terminalCanWinCancel bool,
	commitOpts taskCommitOptions,
) error {
	return t.commitTaskEventWithLease(
		ctx, tenant, owner, task, event, allowCreate,
		"op-"+protocol.GenerateMessageID(), runID, release, terminalCanWinCancel, commitOpts,
	)
}

func (t *redisTaskEventTransport) FlushExecutionTaskSnapshot(
	ctx context.Context,
	tenant, owner, runID string,
	task *protocol.Task,
	cursor string,
) error {
	taskBytes, err := json.Marshal(task)
	if err != nil {
		return fmt.Errorf("failed to serialize task: %w", err)
	}
	if _, err := flushTaskSnapshotScript.Run(
		ctx,
		t.client,
		[]string{
			taskKey(tenant, owner, task.ID),
			streamKey(tenant, owner, task.ID),
			streamDedupeKey(tenant, owner, task.ID),
			executionKey(tenant, owner, task.ID),
			snapshotCursorKey(tenant, owner, task.ID),
		},
		taskBytes,
		t.expiration.Milliseconds(),
		runID,
		cursor,
	).Result(); err != nil {
		return fmt.Errorf("failed to flush task snapshot: %w", mapExecutionScriptError(err))
	}
	return nil
}

func (t *redisTaskEventTransport) AppendEvent(
	ctx context.Context,
	tenant string,
	owner string,
	taskID string,
	event protocol.StreamResponse,
) error {
	return t.appendEventWithOperationID(
		ctx, tenant, owner, taskID, event, "op-"+protocol.GenerateMessageID(),
	)
}

func (t *redisTaskEventTransport) appendEventWithOperationID(
	ctx context.Context,
	tenant string,
	owner string,
	taskID string,
	event protocol.StreamResponse,
	operationID string,
) error {
	return t.appendEventWithLease(ctx, tenant, owner, taskID, event, operationID, "")
}

func (t *redisTaskEventTransport) appendEventWithLease(
	ctx context.Context,
	tenant string,
	owner string,
	taskID string,
	event protocol.StreamResponse,
	operationID string,
	runID string,
) error {
	payload, err := json.Marshal(event)
	if err != nil {
		return fmt.Errorf("failed to marshal stream event for task %s: %w", taskID, err)
	}
	if _, err := appendEventScript.Run(
		ctx,
		t.client,
		[]string{
			taskKey(tenant, owner, taskID),
			streamKey(tenant, owner, taskID),
			streamDedupeKey(tenant, owner, taskID),
			executionKey(tenant, owner, taskID),
			snapshotCursorKey(tenant, owner, taskID),
		},
		payload,
		t.streamMaxLen,
		streamField,
		operationID,
		runID,
		t.coalesced && runID != "" && event.GetMessage() != nil,
	).Result(); err != nil {
		return fmt.Errorf("failed to append stream event for task %s: %w", taskID, mapExecutionScriptError(err))
	}
	return nil
}

func (t *redisTaskEventTransport) AppendExecutionEvent(
	ctx context.Context,
	tenant, owner, taskID, runID string,
	event protocol.StreamResponse,
) error {
	return t.appendEventWithLease(
		ctx, tenant, owner, taskID, event,
		"op-"+protocol.GenerateMessageID(), runID,
	)
}

func (t *redisTaskEventTransport) LoadTaskAndCursor(
	ctx context.Context,
	tenant string,
	owner string,
	taskID string,
) (*protocol.Task, string, error) {
	// PerEvent snapshots are current even when standalone messages follow.
	mode := "tail"
	if t.coalesced {
		mode = "snapshot"
	}
	values, err := loadTaskAndCursorScript.Run(
		ctx,
		t.client,
		[]string{
			taskKey(tenant, owner, taskID),
			streamKey(tenant, owner, taskID),
			snapshotCursorKey(tenant, owner, taskID),
		}, mode,
	).Slice()
	if err != nil {
		return nil, "", fmt.Errorf("failed to load task %s and stream cursor: %w", taskID, err)
	}
	if len(values) != 3 {
		return nil, "", fmt.Errorf("failed to load task %s and stream cursor: unexpected result", taskID)
	}
	exists, ok := values[0].(int64)
	if !ok {
		return nil, "", fmt.Errorf("failed to load task %s and stream cursor: invalid existence flag", taskID)
	}
	if exists == 0 {
		return nil, "", taskmanager.ErrTaskNotFound(taskID)
	}
	taskJSON, ok := values[1].(string)
	if !ok {
		return nil, "", fmt.Errorf("failed to load task %s and stream cursor: invalid task payload", taskID)
	}
	cursor, ok := values[2].(string)
	if !ok || cursor == "" {
		return nil, "", fmt.Errorf("failed to load task %s and stream cursor: invalid cursor", taskID)
	}
	var task protocol.Task
	if err := json.Unmarshal([]byte(taskJSON), &task); err != nil {
		return nil, "", fmt.Errorf("failed to deserialize task: %w", err)
	}
	return &task, cursor, nil
}

func (t *redisTaskEventTransport) ReadAfter(
	ctx context.Context,
	tenant string,
	owner string,
	taskID string,
	cursor string,
) ([]protocol.StreamResponse, string, error) {
	values, err := readAfterScript.Run(
		ctx,
		t.client,
		[]string{taskKey(tenant, owner, taskID), streamKey(tenant, owner, taskID)},
		cursor,
		streamReadCount,
		streamField,
	).Slice()
	if err != nil {
		if errors.Is(err, redisclient.Nil) || strings.Contains(err.Error(), "task does not exist") {
			return nil, cursor, taskmanager.ErrTaskNotFound(taskID)
		}
		return nil, cursor, err
	}

	nextCursor := cursor
	events := make([]protocol.StreamResponse, 0, len(values)/2)
	for i := 0; i+1 < len(values); i += 2 {
		entryID, ok := values[i].(string)
		if !ok || entryID == "" {
			continue
		}
		nextCursor = entryID
		var payload []byte
		switch raw := values[i+1].(type) {
		case string:
			payload = []byte(raw)
		case []byte:
			payload = raw
		default:
			continue
		}
		var event protocol.StreamResponse
		if err := json.Unmarshal(payload, &event); err != nil {
			log.Warnf("RedisTaskManager: discarding malformed stream entry for task %s: %v", taskID, err)
			continue
		}
		events = append(events, event)
	}
	return events, nextCursor, nil
}

func (t *redisTaskEventTransport) RefreshTaskLease(
	ctx context.Context,
	tenant string,
	owner string,
	taskID string,
) error {
	refreshed, err := refreshTaskLeaseScript.Run(
		ctx,
		t.client,
		[]string{
			taskKey(tenant, owner, taskID),
			streamKey(tenant, owner, taskID),
			streamDedupeKey(tenant, owner, taskID),
			snapshotCursorKey(tenant, owner, taskID),
		},
		t.expiration.Milliseconds(),
	).Int()
	if err != nil {
		return fmt.Errorf("failed to refresh task %s lease: %w", taskID, err)
	}
	if refreshed == 0 {
		return taskmanager.ErrTaskNotFound(taskID)
	}
	return nil
}
