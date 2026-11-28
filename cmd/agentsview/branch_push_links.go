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
)

func branchPushLinksJob(cfg config.Config, database *db.DB, idle *server.IdleTracker) *poller.Job {
	if !cfg.ResolvePushLinks || cfg.NoSync || cfg.ArchiveContent == config.ArchiveContentUsage || cfg.ArchiveContent == config.ArchiveContentTranscripts || database.ReadOnly() {
		return nil
	}
	return &poller.Job{Name: "branch-push-links", Interval: 10 * time.Minute, RunAtStart: true, Run: func(ctx context.Context) error {
		done, ok := idle.BeginWork()
		if !ok {
			return nil
		}
		defer done()
		if err := database.BackfillBranchPushes(ctx); err != nil {
			return err
		}
		token := resolveGitHubTokenForHost(ctx, "github.com")
		if token == "" {
			return errors.New("push link lookup needs a GitHub token; set AGENTSVIEW_GITHUB_TOKEN or run gh auth login")
		}
		return database.ResolveBranchPushes(ctx, func(ctx context.Context, host, repo, branch string) ([]gitlog.HeadBranchPR, error) {
			return gitlog.HeadBranchPRs(ctx, host, repo, branch, token)
		}, 50)
	}}
}
