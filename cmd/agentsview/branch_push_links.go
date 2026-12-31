package main

import (
	"context"
	"errors"
	"time"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/cli/query"
	"go.kenn.io/agentsview/internal/config"
	gitlog "go.kenn.io/agentsview/internal/db/git"
	"go.kenn.io/agentsview/internal/poller"
	"go.kenn.io/agentsview/internal/server"
)

func branchPushLinksJob(cfg config.Config, database *archivedb.DB, idle *server.IdleTracker) *poller.Job {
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
		return database.ResolveBranchPushes(ctx, func(ctx context.Context, repo, branch string, calls []time.Time) ([]gitlog.HeadBranchPR, error) {
			ctx, cancel := context.WithTimeout(ctx, time.Minute)
			defer cancel()
			if !tokenChecked {
				tokenChecked = true
				token = query.ResolveGitHubTokenForHost(ctx, "github.com")
				if token == "" {
					tokenErr = errors.New("push link lookup needs a GitHub token; set AGENTSVIEW_GITHUB_TOKEN or run gh auth login")
				}
			}
			if tokenErr != nil {
				return nil, tokenErr
			}
			return gitlog.HeadBranchPRs(ctx, repo, branch, token, calls)
		})
	}}
}
