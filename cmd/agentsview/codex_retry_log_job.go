package main

import (
	"context"
	"time"

	"go.kenn.io/agentsview/internal/poller"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/agentsview/internal/sync"
)

// Codex keeps about an hour of rows in logs_2.sqlite, so a minute leaves a
// wide margin before a retry warning rotates out.
var codexRetryLogPollInterval = time.Minute

func codexRetryLogJob(engine *sync.Engine, idle *server.IdleTracker) poller.Job {
	return poller.Job{Name: "codex-retry-logs", Interval: codexRetryLogPollInterval, RunAtStart: true, Run: func(ctx context.Context) error {
		done, ok := idle.BeginWork()
		if !ok {
			return nil
		}
		defer done()
		return engine.SyncCodexRetryLogs(ctx)
	}}
}
