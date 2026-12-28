// Tencent is pleased to support the open source community by making trpc-a2a-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-a2a-go is licensed under the Apache License Version 2.0.

package redis

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/redis/go-redis/v9"

	"trpc.group/trpc-go/trpc-a2a-go/v2/protocol"
)

// taskView keeps the original bytes for cancellation CAS. task includes only
// events through tail, even if the producer keeps appending during replay.
type taskView struct {
	task         *protocol.Task
	raw          string
	cursor, tail string
}

var errReplayGap = errors.New("task snapshot no longer covered by event stream")

// loadTaskView returns a nil task for a missing key: cancel must still be able
// to record intent against a live execution before its first Task event.
func loadTaskView(ctx context.Context, client redis.UniversalClient, tenant, owner, id string) (taskView, error) {
	keys := []string{taskKey(tenant, owner, id), streamKey(tenant, owner, id), snapshotCursorKey(tenant, owner, id)}
	// A concurrent flush followed by trimming can invalidate an old anchor.
	// Restart from a newer snapshot, but never chase an unbounded stream.
	for attempt := 0; attempt < 3; attempt++ {
		result, err := loadTaskAndCursorScript.Run(ctx, client, keys, "view").Slice()
		if err != nil {
			return taskView{}, fmt.Errorf("load task %s for replay: %w", id, err)
		}
		if len(result) == 3 && result[0] == int64(0) {
			return taskView{}, nil
		}
		if len(result) != 4 {
			return taskView{}, fmt.Errorf("invalid replay response for task %s", id)
		}
		raw, okRaw := result[1].(string)
		cursor, okCursor := result[2].(string)
		tail, okTail := result[3].(string)
		if !okRaw || !okCursor || !okTail || cursor == "" || tail == "" {
			return taskView{}, fmt.Errorf("invalid replay boundary for task %s", id)
		}
		task, err := decodeOptionalExecutionTask(raw)
		if err != nil || task == nil {
			return taskView{}, fmt.Errorf("invalid task %s snapshot: %v", id, err)
		}
		view := taskView{task: task, raw: raw, cursor: cursor, tail: tail}
		if cursor == tail || isFinalState(task.Status.State) {
			return view, nil
		}
		err = view.replay(ctx, client, keys[1])
		if !errors.Is(err, errReplayGap) {
			return view, err
		}
	}
	return taskView{}, fmt.Errorf("replay task %s: %w", id, errReplayGap)
}

// Unlike subscription reads, a snapshot reconstruction may not skip malformed
// entries. Inclusive XRANGE also checks the previous page's anchor on Redis 5.
func (v *taskView) replay(ctx context.Context, client redis.UniversalClient, key string) error {
	for cursor := v.cursor; cursor != v.tail; {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := client.XRangeN(ctx, key, cursor, v.tail, streamReadCount+1).Result()
		if err != nil {
			return fmt.Errorf("read task %s events: %w", v.task.ID, err)
		}
		if cursor != "0-0" {
			if len(page) == 0 || page[0].ID != cursor {
				return errReplayGap
			}
			page = page[1:]
		}
		if len(page) == 0 {
			return errReplayGap
		}
		for _, entry := range page {
			payload, _ := entry.Values[streamField].(string)
			var event protocol.StreamResponse
			if err := json.Unmarshal([]byte(payload), &event); err != nil {
				return fmt.Errorf("decode task %s event %s: %w", v.task.ID, entry.ID, err)
			}
			switch {
			case event.GetArtifactUpdate() != nil:
				ev := event.GetArtifactUpdate()
				v.task.Artifacts, _ = protocol.AppendArtifact(v.task.Artifacts, ev.Artifact, ev.Append != nil && *ev.Append)
			case event.GetStatusUpdate() != nil:
				v.task.Status = event.GetStatusUpdate().Status
			case event.GetMessage() != nil:
				// Messages belong to conversation history, not the Task snapshot.
			default:
				return fmt.Errorf("unexpected task %s event %s", v.task.ID, entry.ID)
			}
			cursor = entry.ID
		}
	}
	return nil
}
