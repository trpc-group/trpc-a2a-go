// Tencent is pleased to support the open source community by making trpc-a2a-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-a2a-go is licensed under the Apache License Version 2.0.

package redis

import (
	"context"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"trpc.group/trpc-go/trpc-a2a-go/v2/protocol"
)

func BenchmarkArtifactCommitsPerEvent(b *testing.B) {
	benchmarkArtifactCommits(b, miniredis.RunT(b).Addr(), DefaultTaskPersistenceConfig(), 64, false)
}

func BenchmarkArtifactCommitsCoalesced(b *testing.B) {
	benchmarkArtifactCommits(b, miniredis.RunT(b).Addr(), CoalescedTaskPersistenceDefaults(), 64, false)
}

// BenchmarkRealRedisArtifactStream needs a disposable, idle Redis instance:
// INFO CPU measures the whole server. One iteration is a full 1500 x 256B
// stream, including admission, coalescer flushes and the terminal commit.
func BenchmarkRealRedisArtifactStream(b *testing.B) {
	addr := os.Getenv("A2A_REDIS_BENCH_ADDR")
	if addr == "" {
		b.Skip("set A2A_REDIS_BENCH_ADDR to a dedicated Redis address")
	}
	noMidStream := CoalescedTaskPersistenceDefaults()
	noMidStream.SnapshotFlushInterval = 0
	noMidStream.MaxBufferedTaskEvents = 2000
	for _, tc := range []struct {
		name string
		cfg  TaskPersistenceConfig
	}{
		{"PerEvent", DefaultTaskPersistenceConfig()},
		{"Coalesced", CoalescedTaskPersistenceDefaults()},
		{"TerminalOnly", noMidStream},
	} {
		b.Run(tc.name, func(b *testing.B) {
			benchmarkArtifactCommits(b, addr, tc.cfg, 1500, true)
		})
	}
}

func benchmarkArtifactCommits(b *testing.B, addr string, cfg TaskPersistenceConfig, chunks int, realRedis bool) {
	client := redis.NewClient(&redis.Options{Addr: addr})
	b.Cleanup(func() { _ = client.Close() })
	manager, err := NewTaskManager(streamingArtifactProcessor(chunks, nil), client,
		WithTaskPersistence(cfg), WithExpireTime(5*time.Minute))
	if err != nil {
		b.Fatalf("NewTaskManager: %v", err)
	}
	b.Cleanup(func() { _ = manager.Close() })
	counter := &countingFlushTransport{taskEventTransport: manager.eventTransport}
	manager.eventTransport = counter
	ctx := context.Background()
	var startCPU float64
	if realRedis {
		startCPU = redisCPUSeconds(b, client)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		params := sendParams("start", protocol.GenerateMessageID())
		params.Tenant = "redis-bench-" + protocol.GenerateMessageID()
		response, err := manager.OnSendMessage(ctx, params)
		if err != nil {
			b.Fatal(err)
		}
		task := response.GetTask()
		if task == nil || task.Status.State != protocol.TaskStateCompleted ||
			len(task.Artifacts) != 1 || len(task.Artifacts[0].Parts) != chunks {
			b.Fatal("incomplete benchmark stream")
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(counter.flushes.Load())/float64(b.N), "flushes/op")
	if realRedis {
		b.ReportMetric((redisCPUSeconds(b, client)-startCPU)*1000/float64(b.N), "redis-ms/op")
	}
}

func redisCPUSeconds(b *testing.B, client *redis.Client) float64 {
	b.Helper()
	info, err := client.Info(context.Background(), "cpu").Result()
	if err != nil {
		b.Fatal(err)
	}
	var total float64
	fields := 0
	for _, line := range strings.Split(info, "\r\n") {
		key, value, _ := strings.Cut(line, ":")
		if key == "used_cpu_user" || key == "used_cpu_sys" {
			seconds, err := strconv.ParseFloat(value, 64)
			if err != nil {
				b.Fatal(err)
			}
			total += seconds
			fields++
		}
	}
	if fields != 2 {
		b.Fatal("missing INFO CPU counters")
	}
	return total
}
