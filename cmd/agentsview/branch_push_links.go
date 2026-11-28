package main

import (
	"context"
	"time"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	gitlog "go.kenn.io/agentsview/internal/db/git"
	"go.kenn.io/agentsview/internal/poller"
	"go.kenn.io/agentsview/internal/server"
)

func branchPushLinksJob(cfg config.Config, database *db.DB, idle *server.IdleTracker) *poller.Job {
	if !cfg.ResolvePushLinks || cfg.NoSync || database.ReadOnly() {
		return nil
	}
	return &poller.Job{Name: "branch-push-links", Interval: 10 * time.Minute, RunAtStart: true, Run: func(ctx context.Context) error {
		done, ok := idle.BeginWork()
		if !ok {
			return nil
		}
		defer done()
		token := resolveGitHubToken(ctx)
		if token == "" {
			return nil
		}
		return database.ResolveBranchPushes(ctx, func(ctx context.Context, host, repo, branch string) ([]gitlog.HeadBranchPR, error) {
			return gitlog.HeadBranchPRs(ctx, host, repo, branch, token)
		}, 50)
	}}
}
