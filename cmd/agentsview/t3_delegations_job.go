package main

import (
	"context"
	"errors"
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
// session that started it, as a launcher-supplied parent. A run whose parent
// the user edited with `agentsview session parent` is left alone while the
// edit marker lasts. active, when set, skips ticks while local collection is
// paused for idleness.
func t3DelegationsJob(path, dataDir string, database *db.DB, emitter sync.Emitter, idle *server.IdleTracker, active func() bool) poller.Job {
	return poller.Job{Name: "t3-delegated-runs", Interval: t3DelegationsPollInterval, RunAtStart: true, Run: func(ctx context.Context) error {
		if path == "" || (active != nil && !active()) {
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
			if runs[pair.Parent] == nil {
				parents = append(parents, pair.Parent)
			}
			runs[pair.Parent] = append(runs[pair.Parent], pair.Child)
		}
		skip := func(id string) bool {
			return service.PendingLauncherEditedSince(dataDir, id, time.Time{})
		}
		moved := false
		var errs []error
		for _, parent := range parents {
			changed, err := database.SaveLaunchedRuns(ctx, parent, runs[parent], skip)
			if err != nil {
				errs = append(errs, err)
				break
			}
			moved = moved || changed
		}
		if moved && emitter != nil {
			emitter.Emit("sessions")
		}
		return errors.Join(errs...)
	}}
}
