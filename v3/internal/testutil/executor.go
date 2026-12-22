// Tencent is pleased to support the open source community by making trpc-a2a-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-a2a-go is licensed under the Apache License Version 2.0.

// Package testutil provides internal test executors for trpc-a2a-go/v3 tests.
package testutil

import (
	"context"
	"iter"
	"strings"
	"sync"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
)

// ControlledExecutor is a deterministic test AgentExecutor whose execution
// progress, chunk emission, completion, and cancellation can be synchronized
// by tests via channels.
type ControlledExecutor struct {
	Started  chan struct{}
	Chunks   chan string
	Release  chan struct{}
	Canceled chan struct{}

	// DirectReply, if non-empty, makes Execute immediately return a direct
	// agent Message without creating a Task.
	DirectReply string

	// FailBeforeTaskErr, if non-nil, makes Execute yield an error immediately
	// before emitting any Task event.
	FailBeforeTaskErr error

	// FailAfterTaskErr, if non-nil, makes Execute emit a TaskStatusUpdateEvent
	// in TaskStateFailed when Release is signaled instead of TaskStateCompleted.
	FailAfterTaskErr error

	startedOnce  sync.Once
	canceledOnce sync.Once
}

var _ a2asrv.AgentExecutor = (*ControlledExecutor)(nil)

// NewControlledExecutor creates a ControlledExecutor with initialized channels.
func NewControlledExecutor() *ControlledExecutor {
	return &ControlledExecutor{
		Started:  make(chan struct{}),
		Chunks:   make(chan string, 16),
		Release:  make(chan struct{}),
		Canceled: make(chan struct{}),
	}
}

func (e *ControlledExecutor) markStarted() {
	if e.Started != nil {
		e.startedOnce.Do(func() { close(e.Started) })
	}
}

func (e *ControlledExecutor) markCanceled() {
	if e.Canceled != nil {
		e.canceledOnce.Do(func() { close(e.Canceled) })
	}
}

// Execute implements a2asrv.AgentExecutor.
func (e *ControlledExecutor) Execute(ctx context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		if e.FailBeforeTaskErr != nil {
			yield(nil, e.FailBeforeTaskErr)
			return
		}
		if e.DirectReply != "" {
			yield(a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart(e.DirectReply)), nil)
			return
		}

		if execCtx.StoredTask == nil {
			if !yield(a2a.NewSubmittedTask(execCtx, execCtx.Message), nil) {
				return
			}
		}
		if !yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateWorking, nil), nil) {
			return
		}
		e.markStarted()

		var artifactID a2a.ArtifactID
		emitChunk := func(chunk string) bool {
			var ev *a2a.TaskArtifactUpdateEvent
			if artifactID == "" {
				ev = a2a.NewArtifactEvent(execCtx, a2a.NewTextPart(chunk))
				artifactID = ev.Artifact.ID
			} else {
				ev = a2a.NewArtifactUpdateEvent(execCtx, artifactID, a2a.NewTextPart(chunk))
			}
			return yield(ev, nil)
		}

		for {
			select {
			case <-ctx.Done():
				e.markCanceled()
				return
			case chunk, ok := <-e.Chunks:
				if !ok {
					e.Chunks = nil
					continue
				}
				if !emitChunk(chunk) {
					return
				}
			case <-e.Release:
				// Drain buffered chunks queued before Release so tests can
				// enqueue chunks and close Release back-to-back deterministically.
				for e.Chunks != nil {
					select {
					case chunk, ok := <-e.Chunks:
						if !ok {
							e.Chunks = nil
							continue
						}
						if !emitChunk(chunk) {
							return
						}
					default:
						goto finish
					}
				}
			finish:
				if e.FailAfterTaskErr != nil {
					msg := a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart(e.FailAfterTaskErr.Error()))
					yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateFailed, msg), nil)
					return
				}
				yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCompleted, nil), nil)
				return
			}
		}
	}
}

// Cancel implements a2asrv.AgentExecutor.
func (e *ControlledExecutor) Cancel(_ context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCanceled, nil), nil)
	}
}

// ManualTranslatorExecutor simulates a manual translation agent for E2E tests:
//   - Short prompts without the "manual:" prefix return a direct Message.
//   - Prompts prefixed with "manual:" start a stateful Task, emit chapters as
//     incremental Artifact updates, and pause until released via ReleaseTask or
//     canceled via CancelTask.
type ManualTranslatorExecutor struct {
	mu      sync.Mutex
	started map[a2a.TaskID]chan struct{}
	release map[a2a.TaskID]chan struct{}
}

var _ a2asrv.AgentExecutor = (*ManualTranslatorExecutor)(nil)

// NewManualTranslatorExecutor creates a ManualTranslatorExecutor.
func NewManualTranslatorExecutor() *ManualTranslatorExecutor {
	return &ManualTranslatorExecutor{
		started: make(map[a2a.TaskID]chan struct{}),
		release: make(map[a2a.TaskID]chan struct{}),
	}
}

// WaitTaskStarted blocks until the given task enters working state or ctx is done.
func (m *ManualTranslatorExecutor) WaitTaskStarted(ctx context.Context, taskID a2a.TaskID) error {
	ch := m.ensureGate(taskID, true)
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ReleaseTask allows a paused manual translation task to finish and emit COMPLETED.
func (m *ManualTranslatorExecutor) ReleaseTask(taskID a2a.TaskID) {
	ch := m.ensureGate(taskID, false)
	m.mu.Lock()
	defer m.mu.Unlock()
	select {
	case <-ch:
	default:
		close(ch)
	}
}

func (m *ManualTranslatorExecutor) ensureGate(taskID a2a.TaskID, isStarted bool) chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	target := m.release
	if isStarted {
		target = m.started
	}
	ch, ok := target[taskID]
	if !ok {
		ch = make(chan struct{})
		target[taskID] = ch
	}
	return ch
}

// Execute implements a2asrv.AgentExecutor.
func (m *ManualTranslatorExecutor) Execute(ctx context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		input := ExtractText(execCtx.Message)
		if !strings.HasPrefix(input, "manual:") {
			yield(a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart("translated: "+input)), nil)
			return
		}

		if execCtx.StoredTask == nil {
			if !yield(a2a.NewSubmittedTask(execCtx, execCtx.Message), nil) {
				return
			}
		}
		if !yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateWorking, nil), nil) {
			return
		}

		body := strings.TrimSpace(strings.TrimPrefix(input, "manual:"))
		chapters := strings.Split(body, "|")
		if len(chapters) == 0 || (len(chapters) == 1 && chapters[0] == "") {
			chapters = []string{"chapter-1"}
		}

		firstEv := a2a.NewArtifactEvent(execCtx, a2a.NewTextPart("translated["+strings.TrimSpace(chapters[0])+"]"))
		artifactID := firstEv.Artifact.ID
		if !yield(firstEv, nil) {
			return
		}

		startedCh := m.ensureGate(execCtx.TaskID, true)
		m.mu.Lock()
		select {
		case <-startedCh:
		default:
			close(startedCh)
		}
		m.mu.Unlock()

		releaseCh := m.ensureGate(execCtx.TaskID, false)
		select {
		case <-ctx.Done():
			return
		case <-releaseCh:
		}

		for _, ch := range chapters[1:] {
			ev := a2a.NewArtifactUpdateEvent(execCtx, artifactID, a2a.NewTextPart(" | translated["+strings.TrimSpace(ch)+"]"))
			if !yield(ev, nil) {
				return
			}
		}

		yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCompleted, nil), nil)
	}
}

// Cancel implements a2asrv.AgentExecutor.
func (m *ManualTranslatorExecutor) Cancel(_ context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCanceled, nil), nil)
	}
}

// ExtractText concatenates all text parts from a message.
func ExtractText(msg *a2a.Message) string {
	if msg == nil {
		return ""
	}
	var sb strings.Builder
	for _, p := range msg.Parts {
		if p == nil {
			continue
		}
		if txt, ok := p.Content.(a2a.Text); ok {
			sb.WriteString(string(txt))
		}
	}
	return sb.String()
}
