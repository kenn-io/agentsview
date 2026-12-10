package main

import (
	"context"
	"os"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/poller"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/sync"
)

var t3DelegationsPollInterval = time.Minute

// t3DelegationsJob lists each run T3 Code's delegate tool started under the
// session that started it. A link the session already has, or an explicit
// parent edit, is kept. active, when set, skips ticks while local collection
// is paused for idleness.
func t3DelegationsJob(path, dataDir string, database *db.DB, emitter sync.Emitter, idle *server.IdleTracker, active func() bool) poller.Job {
	return poller.Job{Name: "t3-delegated-runs", Interval: t3DelegationsPollInterval, RunAtStart: true, Run: func(ctx context.Context) error {
		if path == "" {
			return nil
		}
		if _, err := os.Stat(path); err != nil {
			return nil
		}
		if active != nil && !active() {
			return nil
		}
		done, ok := idle.BeginWork()
		if !ok {
			return nil
		}
		defer done()
		pairs, err := parser.ReadT3Delegations(ctx, path)
		if err != nil || len(pairs) == 0 {
			return err
		}
		children := make([]string, len(pairs))
		for i, pair := range pairs {
			children[i] = pair.Child
		}
		linked, err := database.SessionExternalParentsBySession(ctx, children)
		if err != nil {
			return err
		}
		var parents []string
		runs := make(map[string][]string)
		for _, pair := range pairs {
			if _, ok := linked[pair.Child]; ok {
				continue
			}
			if _, err := os.Stat(service.PendingLauncherEditPath(dataDir, pair.Child)); err == nil {
				continue
			}
			if runs[pair.Parent] == nil {
				parents = append(parents, pair.Parent)
			}
			runs[pair.Parent] = append(runs[pair.Parent], pair.Child)
		}
		moved := false
		for _, parent := range parents {
			changed, err := database.SaveLaunchedRuns(ctx, parent, runs[parent])
			if err != nil {
				return err
			}
			moved = moved || changed
		}
		if moved && emitter != nil {
			emitter.Emit("sessions")
		}
		return nil
	}}
}
