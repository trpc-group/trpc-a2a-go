// Tencent is pleased to support the open source community by making trpc-a2a-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-a2a-go is licensed under the Apache License Version 2.0.

package redis

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"trpc.group/trpc-go/trpc-a2a-go/taskmanager/redis/v2/internal/executionlease"
	"trpc.group/trpc-go/trpc-a2a-go/v2/protocol"
)

func TestCoalescedCrossNodeTaskView(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		streamLen                    int64
		threshold, chunks, persisted int
	}{
		{"multiple pages", 500, 100, 171, 100},
		{"small stream retains anchor", 4, 100, 8, 6},
		{"single entry forces full writes", 1, 100, 3, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			cfg := CoalescedTaskPersistenceDefaults()
			cfg.SnapshotFlushInterval = 0
			cfg.MaxBufferedTaskEvents = tc.threshold
			release := make(chan struct{})
			a, b := twoNodeManagers(t, streamingArtifactProcessor(tc.chunks, release),
				WithTaskPersistence(cfg), WithTaskEventStreamMaxLen(tc.streamLen))
			params := sendParams("start", "ctx-view")
			params.Tenant = "tenant-view"
			stream, err := a.OnSendMessageStream(ctx, params)
			if err != nil {
				t.Fatal(err)
			}
			first := recvEvent(t, stream)
			id := first.GetTask().ID
			waitForArtifacts(t, stream, tc.chunks)
			for _, node := range []*TaskManager{b, a, b} {
				got, err := node.OnGetTask(ctx, protocol.TaskQueryParams{Tenant: params.Tenant, ID: id})
				if err != nil || got.Status.State != protocol.TaskStateWorking || len(got.Artifacts) != 1 ||
					len(got.Artifacts[0].Parts) != tc.chunks {
					t.Fatalf("live view: task=%+v err=%v", got, err)
				}
			}
			persisted, err := b.getPersistedTaskInternal(ctx, params.Tenant, "", id)
			if err != nil || len(persisted.Artifacts) != 1 || len(persisted.Artifacts[0].Parts) != tc.persisted {
				t.Fatalf("read changed stored snapshot: task=%+v err=%v", persisted, err)
			}
			close(release)
			if !drainForState(t, stream, protocol.TaskStateCompleted) {
				t.Fatal("missing terminal event")
			}
			got, err := b.OnGetTask(ctx, protocol.TaskQueryParams{Tenant: params.Tenant, ID: id})
			if err != nil || got.Status.State != protocol.TaskStateCompleted || len(got.Artifacts[0].Parts) != tc.chunks {
				t.Fatalf("terminal view: task=%+v err=%v", got, err)
			}
		})
	}
}

// Simulate a dead writer without a graceful Close (which would flush/cancel).
// The Redis lease and journal are real; there is no registered renewal loop.
func abandonedStream(t *testing.T) (*TaskManager, *TaskManager, *protocol.Task) {
	t.Helper()
	ctx := context.Background()
	a, b := twoNodeManagers(t, scriptedExecutor(), WithTaskPersistence(CoalescedTaskPersistenceDefaults()))
	task := &protocol.Task{ID: "abandoned", ContextID: "ctx", Status: protocol.TaskStatus{State: protocol.TaskStateWorking}}
	if _, ok, _, err := a.executionLease.AcquireExecution(ctx, "", "", task.ID, "old"); err != nil || !ok {
		t.Fatalf("acquire old: ok=%v err=%v", ok, err)
	}
	status := &protocol.TaskStatusUpdateEvent{TaskID: task.ID, ContextID: task.ContextID, Status: task.Status}
	if err := a.commitExecutionTaskEvent(ctx, "", "", "old", task,
		protocol.NewStreamResponseStatusUpdate(status), true, false, false); err != nil {
		t.Fatal(err)
	}
	// A legacy execution has no cached state. Its first delta must backfill it.
	lease := executionKey("", "", task.ID)
	if err := a.client.HDel(ctx, lease, "task_state").Err(); err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"first", "second"} {
		appendPart := text != "first"
		update := &protocol.TaskArtifactUpdateEvent{
			TaskID: task.ID, ContextID: task.ContextID, Append: &appendPart,
			Artifact: protocol.Artifact{ArtifactID: "report", Parts: []*protocol.Part{protocol.NewTextPart(text)}},
		}
		task.Artifacts, _ = protocol.AppendArtifact(task.Artifacts, update.Artifact, appendPart)
		if err := a.commitExecutionTaskEventWithOptions(ctx, "", "", "old", task,
			protocol.NewStreamResponseArtifactUpdate(update), false, false, false, a.buildTaskCommitOptions(false)); err != nil {
			t.Fatal(err)
		}
	}
	if got := a.client.HGet(ctx, lease, "task_state").Val(); got != string(task.Status.State) {
		t.Fatalf("cached state = %q", got)
	}
	if err := a.client.HSet(ctx, lease, "lease_until_ms", "0").Err(); err != nil {
		t.Fatal(err)
	}
	return a, b, task
}

func TestCoalescedRecoverAfterOwnerLoss(t *testing.T) {
	for _, action := range []string{"takeover", "cancel"} {
		t.Run(action, func(t *testing.T) {
			a, b, original := abandonedStream(t)
			ctx := context.Background()
			id := original.ID
			check := func(task *protocol.Task, err error) {
				t.Helper()
				if err != nil || task == nil || len(task.Artifacts) != 1 || len(task.Artifacts[0].Parts) != 2 ||
					task.Artifacts[0].Parts[0].TextContent() != "first" || task.Artifacts[0].Parts[1].TextContent() != "second" {
					t.Fatalf("lost or duplicated committed artifacts: task=%+v err=%v", task, err)
				}
			}
			check(b.OnGetTask(ctx, protocol.TaskQueryParams{ID: id}))
			if action == "cancel" {
				task, err := b.OnCancelTask(ctx, protocol.TaskIDParams{ID: id})
				check(task, err)
				if task.Status.State != protocol.TaskStateCanceled {
					t.Fatalf("state = %s", task.Status.State)
				}
			} else {
				task, acquired, _, err := b.executionLease.AcquireExecution(ctx, "", "", id, "new")
				check(task, err)
				if !acquired {
					t.Fatal("takeover refused")
				}
			}
			check(b.getPersistedTaskInternal(ctx, "", "", id))
			check(a.OnGetTask(ctx, protocol.TaskQueryParams{ID: id}))
			if err := a.flushTaskSnapshot(ctx, "", "", "old", original, "0-0"); !errors.Is(err, executionlease.ErrStale) {
				t.Fatalf("old owner flush: %v", err)
			}
		})
	}
}

func TestCoalescedMissingAnchorFailsClosed(t *testing.T) {
	_, b, task := abandonedStream(t)
	ctx := context.Background()
	key := streamKey("", "", task.ID)
	if err := b.client.XTrimMaxLen(ctx, key, 1).Err(); err != nil {
		t.Fatal(err)
	}
	if _, err := b.OnGetTask(ctx, protocol.TaskQueryParams{ID: task.ID}); !errors.Is(err, errReplayGap) {
		t.Fatalf("get: %v", err)
	}
	if _, err := b.OnCancelTask(ctx, protocol.TaskIDParams{ID: task.ID}); !errors.Is(err, errReplayGap) {
		t.Fatalf("cancel: %v", err)
	}
	if _, _, _, err := b.executionLease.AcquireExecution(ctx, "", "", task.ID, "new"); !errors.Is(err, errReplayGap) {
		t.Fatalf("takeover: %v", err)
	}
	if b.client.Exists(ctx, executionKey("", "", task.ID)).Val() != 0 {
		t.Fatal("failed recovery leaked its lease")
	}
	stored, err := b.getPersistedTaskInternal(ctx, "", "", task.ID)
	if err != nil || stored.Status.State != protocol.TaskStateWorking || len(stored.Artifacts) != 0 {
		t.Fatalf("incomplete recovery changed the snapshot: task=%+v err=%v", stored, err)
	}
}

// A new delta committed after the read boundary must not be silently lost
// when the same snapshot bytes are used for no-live cancellation.
type appendDuringReplay struct {
	redis.UniversalClient
	appendOnce func()
}

func (c *appendDuringReplay) XRangeN(ctx context.Context, stream, start, stop string, count int64) *redis.XMessageSliceCmd {
	if c.appendOnce != nil {
		c.appendOnce()
		c.appendOnce = nil
	}
	return c.UniversalClient.XRangeN(ctx, stream, start, stop, count)
}

func TestCoalescedCancelComparesStreamTail(t *testing.T) {
	for _, active := range []bool{false, true} {
		checkCancelBoundary(t, active)
	}
}

func checkCancelBoundary(t *testing.T, active bool) {
	t.Helper()
	a, b, task := abandonedStream(t)
	ctx := context.Background()
	if active {
		if err := a.client.HSet(ctx, executionKey("", "", task.ID), "lease_until_ms", time.Now().Add(time.Hour).UnixMilli()).Err(); err != nil {
			t.Fatal(err)
		}
	}
	transport := *b.executionLease.(*redisTaskEventTransport)
	transport.client = &appendDuringReplay{UniversalClient: b.client, appendOnce: func() {
		appendPart := true
		update := &protocol.TaskArtifactUpdateEvent{
			TaskID: task.ID, ContextID: task.ContextID, Append: &appendPart,
			Artifact: protocol.Artifact{ArtifactID: "report", Parts: []*protocol.Part{protocol.NewTextPart("third")}},
		}
		if err := a.appendTaskEvent(ctx, "", "", task.ID, protocol.NewStreamResponseArtifactUpdate(update)); err != nil {
			t.Fatal(err)
		}
	}}
	got, committed, _, err := transport.RequestExecutionCancel(ctx, "", "", task.ID)
	if err != nil || committed == active || len(got.Artifacts) != 1 || len(got.Artifacts[0].Parts) != 3 {
		t.Fatalf("cancel: task=%+v committed=%v err=%v", got, committed, err)
	}
}

func TestCoalescedArtifactSkipsIndexAndDisabledPush(t *testing.T) {
	ctx := context.Background()
	m, _ := setupTest(t, scriptedExecutor(), WithTaskPersistence(CoalescedTaskPersistenceDefaults()))
	defer m.Close()
	task := storedTask(t, m, "no-extra-writes", "ctx", protocol.TaskStateWorking)
	if _, ok, _, err := m.executionLease.AcquireExecution(ctx, "", "", task.ID, "run"); err != nil || !ok {
		t.Fatalf("acquire: ok=%v err=%v", ok, err)
	}
	index := taskIndexKey("", "")
	push := pushNotificationKey("", "", task.ID)
	if err := m.client.ZAdd(ctx, index, redis.Z{Score: 42, Member: task.ID}).Err(); err != nil {
		t.Fatal(err)
	}
	if err := m.client.HSet(ctx, push, "config", "disabled").Err(); err != nil {
		t.Fatal(err)
	}
	update := &protocol.TaskArtifactUpdateEvent{
		TaskID: task.ID, ContextID: task.ContextID,
		Artifact: protocol.Artifact{ArtifactID: "a", Parts: []*protocol.Part{protocol.NewTextPart("text")}},
	}
	commit := func() error {
		return m.commitExecutionTaskEventWithOptions(ctx, "", "", "run", task,
			protocol.NewStreamResponseArtifactUpdate(update), false, false, false, m.buildTaskCommitOptions(false))
	}
	if err := commit(); err != nil {
		t.Fatal(err)
	}
	if score, err := m.client.ZScore(ctx, index, task.ID).Result(); err != nil || score != 42 {
		t.Fatalf("artifact rewrote index: score=%v err=%v", score, err)
	}
	if err := m.refreshTaskLease(ctx, "", "", task.ID); err != nil {
		t.Fatal(err)
	}
	if score, err := m.client.ZScore(ctx, index, task.ID).Result(); err != nil || score <= float64(time.Now().UnixMilli()) {
		t.Fatalf("lease failed to refresh index: score=%v err=%v", score, err)
	}
	if ttl, err := m.client.TTL(ctx, push).Result(); err != nil || ttl != -1 {
		t.Fatalf("disabled push key changed: ttl=%v err=%v", ttl, err)
	}
	// A direct replacement must invalidate the lease's old WORKING cache.
	canceled := copyTask(task)
	canceled.Status.State = protocol.TaskStateCanceled
	if err := m.storeTask(ctx, "", "", canceled); err != nil {
		t.Fatal(err)
	}
	if err := commit(); !errors.Is(err, executionlease.ErrStale) {
		t.Fatalf("artifact after terminal replacement: %v", err)
	}
}

func TestPerEventResubscribeSkipsPastMessages(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a, b := twoNodeManagers(t, scriptedExecutor())
	task := &protocol.Task{ID: "resub", ContextID: "ctx", Status: protocol.TaskStatus{State: protocol.TaskStateWorking}}
	if _, ok, _, err := a.executionLease.AcquireExecution(ctx, "", "", task.ID, "run"); err != nil || !ok {
		t.Fatalf("acquire: %v", err)
	}
	status := &protocol.TaskStatusUpdateEvent{TaskID: task.ID, ContextID: task.ContextID, Status: task.Status}
	if err := a.commitExecutionTaskEvent(ctx, "", "", "run", task, protocol.NewStreamResponseStatusUpdate(status), true, false, false); err != nil {
		t.Fatal(err)
	}
	send := func(id string) {
		msg := protocol.Message{MessageID: id, Parts: []*protocol.Part{protocol.NewTextPart(id)}}
		if err := a.appendExecutionEvent(ctx, "", "", task.ID, "run", protocol.NewStreamResponseMessage(&msg)); err != nil {
			t.Fatal(err)
		}
	}
	send("old")
	send("older")
	stream, err := b.OnResubscribe(ctx, protocol.TaskIDParams{ID: task.ID})
	if err != nil {
		t.Fatal(err)
	}
	first := recvEvent(t, stream)
	if first.GetTask() == nil {
		t.Fatal("missing snapshot")
	}
	send("new")
	next := recvEvent(t, stream)
	if msg := next.GetMessage(); msg == nil || msg.MessageID != "new" {
		t.Fatalf("unexpected message: %+v", msg)
	}
}

type lostArtifactReply struct {
	*redisTaskEventTransport
	chunks int
}

func (l *lostArtifactReply) CommitExecutionTaskEventWithOptions(ctx context.Context, tenant, owner, runID string, task *protocol.Task, event protocol.StreamResponse, create, release, terminal bool, opts taskCommitOptions) error {
	err := l.redisTaskEventTransport.CommitExecutionTaskEventWithOptions(ctx, tenant, owner, runID, task, event, create, release, terminal, opts)
	if err == nil && opts.skipTaskSet {
		l.chunks++
		if l.chunks == 2 {
			return context.DeadlineExceeded
		}
	}
	return err
}
func TestCoalescedLostArtifactReply(t *testing.T) {
	ctx := context.Background()
	cfg := CoalescedTaskPersistenceDefaults()
	cfg.SnapshotFlushInterval = time.Hour
	a, b := twoNodeManagers(t, streamingArtifactProcessor(2, nil), WithTaskPersistence(cfg))
	a.executionLease = &lostArtifactReply{redisTaskEventTransport: a.executionLease.(*redisTaskEventTransport)}
	stream, err := a.OnSendMessageStream(ctx, sendParams("start", "ctx-lost"))
	if err != nil {
		t.Fatal(err)
	}
	first := recvEvent(t, stream)
	id := first.GetTask().ID
	waitForArtifacts(t, stream, 1)
	deadline := time.Now().Add(3 * time.Second)
	for liveExecutionCount(a) != 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if liveExecutionCount(a) != 0 {
		t.Fatal("execution did not finish")
	}
	view, err := loadTaskView(ctx, b.client, "", "", id)
	if err != nil || view.cursor == view.tail || len(view.task.Artifacts) != 1 || len(view.task.Artifacts[0].Parts) != 2 {
		t.Fatalf("after lost response: %+v err=%v", view, err)
	}
	got, ok, _, err := b.executionLease.AcquireExecution(ctx, "", "", id, "next")
	if err != nil || !ok || len(got.Artifacts) != 1 || len(got.Artifacts[0].Parts) != 2 {
		t.Fatalf("takeover: %+v err=%v", got, err)
	}
}

func TestCoalescedActiveCancelSnapshot(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cfg := CoalescedTaskPersistenceDefaults()
	cfg.SnapshotFlushInterval = time.Hour
	release := make(chan struct{})
	defer close(release)
	a, b := twoNodeManagers(t, streamingArtifactProcessor(2, release), WithTaskPersistence(cfg))
	stream, err := a.OnSendMessageStream(ctx, sendParams("start", "ctx-active"))
	if err != nil {
		t.Fatal(err)
	}
	first := recvEvent(t, stream)
	id := first.GetTask().ID
	waitForArtifacts(t, stream, 2)
	view, err := loadTaskView(ctx, b.client, "", "", id)
	if err != nil || view.cursor == view.tail {
		t.Fatalf("expected pending events: %v", err)
	}
	live := a.liveRun("", "", id)
	if live == nil {
		t.Fatal("missing owner")
	}
	stored, err := b.getPersistedTaskInternal(ctx, "", "", id)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.flushTaskSnapshot(ctx, "", "", live.runID, stored, view.cursor); err == nil {
		t.Fatal("stale snapshot accepted")
	}
	got, err := a.OnCancelTask(ctx, protocol.TaskIDParams{ID: id})
	if err != nil || got == nil || len(got.Artifacts) != 1 || len(got.Artifacts[0].Parts) != 2 {
		t.Fatalf("cancel: %+v err=%v", got, err)
	}
}
