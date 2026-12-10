package main

import (
	"context"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/poller"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/sync"
)

// t3DelegationsJob lists each run T3 Code's delegate tool started under the
// session that started it, as a launcher-supplied parent. A run whose parent
// the user edited with `agentsview session parent` is left alone while the
// edit marker lasts. active, when set, skips ticks while local collection is
// paused for idleness.
func t3DelegationsJob(path, dataDir string, database *db.DB, emitter sync.Emitter, idle *server.IdleTracker, active func() bool) poller.Job {
	return poller.Job{Name: "t3-delegated-runs", Interval: time.Minute, RunAtStart: true, Run: func(ctx context.Context) error {
		if path == "" || (active != nil && !active()) {
			return nil
		}
		done, ok := idle.BeginWork()
		if !ok {
			return nil
		}
		defer done()
		moved, err := service.ReplayT3Delegations(ctx, path, dataDir, database)
		if moved && emitter != nil {
			emitter.Emit("sessions")
		}
		return err
	}}
}
