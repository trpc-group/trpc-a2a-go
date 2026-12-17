// Tencent is pleased to support the open source community by making trpc-a2a-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-a2a-go is licensed under the Apache License Version 2.0.

package redis

import (
	"context"
	"errors"
	"sync"
	"time"

	"trpc.group/trpc-go/trpc-a2a-go/taskmanager/redis/v2/internal/executionlease"
	"trpc.group/trpc-go/trpc-a2a-go/v2/protocol"
)

type snapshotCoalescer struct {
	manager *TaskManager
	tenant  string
	owner   string
	taskID  string
	runID   string

	mu             sync.Mutex
	pending        *protocol.Task
	dirty          bool
	bufferedEvents int
	timer          *time.Timer
}

func newSnapshotCoalescer(
	m *TaskManager,
	tenant, owner, taskID, runID string,
) *snapshotCoalescer {
	return &snapshotCoalescer{
		manager: m,
		tenant:  tenant,
		owner:   owner,
		taskID:  taskID,
		runID:   runID,
	}
}

// beginCommit serializes Task-changing commits with snapshot flushes. This
// keeps a pending Task paired with the Stream tail it represents and lets a
// later full status commit consume that pending snapshot without a second SET.
func (c *snapshotCoalescer) beginCommit() bool {
	cfg := c.manager.options.Persistence
	if !cfg.coalesced() {
		return false
	}
	c.mu.Lock()
	return true
}

func (c *snapshotCoalescer) abortCommit() {
	c.mu.Unlock()
}

// failCommit releases a commit lock while retaining pending data for retry on
// transient failures. A stale execution can never flush its snapshot again, so
// discard it rather than letting tasks/get hide the new owner's Redis state.
func (c *snapshotCoalescer) failCommit(err error) {
	if errors.Is(err, executionlease.ErrStale) {
		c.clearPendingLocked()
	}
	c.mu.Unlock()
}

func (c *snapshotCoalescer) completeCommit(task *protocol.Task) error {
	defer c.mu.Unlock()
	c.pending = copyTask(task)
	c.dirty = true
	c.bufferedEvents++
	cfg := c.manager.options.Persistence
	maxEvents := cfg.MaxBufferedTaskEvents
	if maxEvents <= 0 {
		maxEvents = 32
	}
	if c.bufferedEvents >= maxEvents {
		return c.flushLocked(context.Background())
	}
	interval := cfg.SnapshotFlushInterval
	if interval <= 0 {
		return nil
	}
	if c.timer == nil {
		c.timer = time.AfterFunc(interval, func() {
			_ = c.Flush(context.Background())
		})
		return nil
	}
	c.timer.Reset(interval)
	return nil
}

func (c *snapshotCoalescer) Flush(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.flushLocked(ctx)
}

func (c *snapshotCoalescer) flushLocked(ctx context.Context) error {
	if !c.dirty || c.pending == nil {
		return nil
	}
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	task := c.pending
	if err := c.manager.flushTaskSnapshot(ctx, c.tenant, c.owner, c.runID, task); err != nil {
		if errors.Is(err, executionlease.ErrStale) {
			c.clearPendingLocked()
		}
		return err
	}
	c.clearPendingLocked()
	return nil
}

// completeFullCommit records that a full Task/event commit subsumed every
// pending artifact snapshot. beginCommit must hold c.mu.
func (c *snapshotCoalescer) completeFullCommit() {
	c.clearPendingLocked()
	c.mu.Unlock()
}

func (c *snapshotCoalescer) clearPendingLocked() {
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	c.pending = nil
	c.dirty = false
	c.bufferedEvents = 0
}

func (c *snapshotCoalescer) stop() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
}

func (c *snapshotCoalescer) pendingTask() *protocol.Task {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.dirty || c.pending == nil {
		return nil
	}
	return copyTask(c.pending)
}

func (c *snapshotCoalescer) discard() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.clearPendingLocked()
}
