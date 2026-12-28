// Tencent is pleased to support the open source community by making trpc-a2a-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-a2a-go is licensed under the Apache License Version 2.0.

package redis

import "time"

// TaskPersistenceMode selects how often the current Task snapshot is persisted.
type TaskPersistenceMode int

const (
	// TaskPersistencePerEvent writes the complete Task snapshot with every
	// Task-changing stream event. This preserves the historical behavior.
	TaskPersistencePerEvent TaskPersistenceMode = iota
	// TaskPersistenceCoalesced writes every stream event immediately but
	// coalesces complete Task snapshots by time and event-count thresholds.
	TaskPersistenceCoalesced
)

// TaskPersistenceConfig configures Task snapshot write coalescing.
//
// Redis Stream events are never coalesced: every event is still appended
// immediately for cross-node subscriptions. Only the complete task:* snapshot
// SET is delayed. With coalescing enabled on all replicas, GetTask, takeover
// and no-live cancellation include committed deltas through a fixed Stream
// boundary. This requires the Task, cursor and journal to survive in Redis;
// it does not resume a failed processor or recover uncommitted output.
type TaskPersistenceConfig struct {
	Mode TaskPersistenceMode

	// SnapshotFlushInterval flushes a pending complete Task snapshot after the
	// stream becomes quiet for this duration. Zero disables time-based flushes.
	SnapshotFlushInterval time.Duration
	// MaxBufferedTaskEvents flushes after this many Task-changing artifact
	// events. Values <= 0 use the default of 32. The effective limit also
	// reserves a slot in TaskEventStreamMaxLen for the snapshot cursor.
	// A one-entry Stream requires full snapshots for every update.
	MaxBufferedTaskEvents int
	// FlushOnGetTask flushes a locally owned pending snapshot before tasks/get.
	// Off by default: reads replay committed deltas without writing a snapshot.
	// A remote reader never forces a flush on the executing replica.
	FlushOnGetTask bool
}

// DefaultTaskPersistenceConfig returns the historical per-event persistence mode.
func DefaultTaskPersistenceConfig() TaskPersistenceConfig {
	return TaskPersistenceConfig{
		Mode:                  TaskPersistencePerEvent,
		MaxBufferedTaskEvents: 32,
	}
}

// CoalescedTaskPersistenceDefaults returns recommended snapshot coalescing
// settings for high-volume artifact streams.
func CoalescedTaskPersistenceDefaults() TaskPersistenceConfig {
	return TaskPersistenceConfig{
		Mode:                  TaskPersistenceCoalesced,
		SnapshotFlushInterval: 200 * time.Millisecond,
		MaxBufferedTaskEvents: 32,
	}
}

func (c TaskPersistenceConfig) coalesced() bool {
	return c.Mode == TaskPersistenceCoalesced
}
