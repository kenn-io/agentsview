package main

import (
	"context"
	"errors"
	"time"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	gitlog "go.kenn.io/agentsview/internal/db/git"
	"go.kenn.io/agentsview/internal/poller"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/agentsview/internal/sync"
)

func branchPushLinksJob(cfg config.Config, database *db.DB, idle *server.IdleTracker, emitter sync.Emitter) *poller.Job {
	if !cfg.ResolvePushLinks || cfg.NoSync || database.ReadOnly() {
		return nil
	}
	return &poller.Job{Name: "branch-push-links", Interval: 10 * time.Minute, RunAtStart: true, Run: func(ctx context.Context) error {
		done, ok := idle.BeginWork()
		if !ok {
			return nil
		}
		defer done()
		ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
		token := ""
		var tokenErr error
		tokenChecked := false
		err := database.ResolveBranchPushes(ctx, func(ctx context.Context, host, repo, branch string, calls []time.Time) ([]gitlog.HeadBranchPR, error) {
			if !tokenChecked {
				tokenChecked = true
				token = resolveGitHubTokenForHost(ctx, "github.com")
				if token == "" {
					tokenErr = errors.New("push link lookup needs a GitHub token; set AGENTSVIEW_GITHUB_TOKEN or run gh auth login")
				}
			}
			if tokenErr != nil {
				return nil, tokenErr
			}
			return gitlog.HeadBranchPRs(ctx, host, repo, branch, token, calls)
		})
		if tokenChecked && emitter != nil {
			emitter.Emit("sessions")
		}
		return err
	}}
}
