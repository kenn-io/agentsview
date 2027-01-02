package db_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	gitlog "go.kenn.io/agentsview/internal/db/git"
)

func TestBranchPushLinks(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	coretest.SeedArtifactOrigin(t, d)
	coretest.InsertSession(t, d, "push-session", "project-a")
	coretest.InsertMessages(t, d, coretest.CommitMessages("push-session", `{"command":"git push --porcelain"}`, "To https://github.com/example/project.git\n \tHEAD:refs/heads/feature\tabc1234..def5678")...)
	_, err := d.Writer().ExecContext(t.Context(), `DELETE FROM artifact_export_queue`)
	require.NoError(t, err)
	lookup := func(ctx context.Context, repo, branch string, _ []time.Time) ([]gitlog.HeadBranchPR, error) {
		assert.Equal(t, "example/project", repo)
		assert.Equal(t, "feature", branch)
		return []gitlog.HeadBranchPR{
			{URL: "https://github.com/example/project/pull/42", Repository: "example/project", Number: 42, CreatedAt: "2000-01-01T00:00:00Z"},
			{URL: "https://github.com/example/project/pull/43", Repository: "example/project", Number: 43, CreatedAt: "2025-01-01T00:00:00Z"},
		}, nil
	}
	require.NoError(t, d.ResolveBranchPushes(t.Context(), lookup))
	links, err := d.SessionBranchPushPRLinks(t.Context(), "push-session")
	require.NoError(t, err)
	require.Len(t, links, 1)
	assert.Equal(t, 42, links[0].Number)
	var encoded string
	require.NoError(t, d.Reader().QueryRowContext(t.Context(), `SELECT pr_links FROM sessions WHERE id=?`, "push-session").Scan(&encoded))
	assert.Equal(t, links, db.DecodePRLinks(encoded))
	exported, err := d.GetArtifactExportSession(t.Context(), "push-session")
	require.NoError(t, err)
	require.Len(t, exported.PRLinks, 1)
	assert.Equal(t, 42, exported.PRLinks[0].Number)
	assert.Equal(t, []string{"push-session"}, coretest.ArtifactExportQueueIDs(t, d))

	// Links from commands precede branch discoveries, even when the
	// command is appended after the branch lookup completes.
	view := coretest.CommitMessages("push-session", `{"command":"gh pr view 12 -R example/project"}`, "")[2]
	view.Ordinal = 3
	view.ToolCalls[0].ToolUseID = "view"
	coretest.InsertMessages(t, d, view)
	session, err := d.GetSessionFull(t.Context(), "push-session")
	require.NoError(t, err)
	require.NotNil(t, session)
	require.Len(t, session.PRLinks, 2)
	assert.Equal(t, 12, session.PRLinks[0].Number)
	assert.Equal(t, 42, session.PRLinks[1].Number)
}

func TestBranchPushQuotedExecutable(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	coretest.InsertSession(t, d, "push-session", "project-a")
	coretest.InsertMessages(t, d, coretest.CommitMessages("push-session", `{"command":"\"/usr/bin/git\" push --porcelain"}`, "To https://github.com/example/project.git\n \tHEAD:refs/heads/feature\tabc1234..def5678")...)
	require.NoError(t, d.ResolveBranchPushes(t.Context(), func(context.Context, string, string, []time.Time) ([]gitlog.HeadBranchPR, error) {
		return []gitlog.HeadBranchPR{{URL: "https://github.com/example/project/pull/42", Repository: "example/project", Number: 42, CreatedAt: "2023-01-01T00:00:00Z"}}, nil
	}))
	links, err := d.SessionBranchPushPRLinks(t.Context(), "push-session")
	require.NoError(t, err)
	require.Len(t, links, 1)
	assert.Equal(t, 42, links[0].Number)
}

func TestBranchPushLateResultAndReplacement(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	coretest.SeedArtifactOrigin(t, d)
	coretest.InsertSession(t, d, "push-session", "project-a")
	coretest.InsertMessages(t, d, coretest.CommitMessages("push-session", `{"command":"git push --porcelain"}`, "")...)
	output := "To https://github.com/example/project.git\n \tHEAD:refs/heads/feature\tabc1234..def5678"
	_, err := d.WriteSessionIncremental(t.Context(), "push-session", nil, db.IncrementalSessionUpdate{MsgCount: 3, NextOrdinal: 3, ToolCallResultUpdates: []db.ToolCallResultUpdate{{ToolUseID: "commit-call", Position: db.ToolCallPosition{MessageOrdinal: 2}, Events: []db.ToolResultEvent{{Source: "tool_result", Content: output}}}}})
	require.NoError(t, err)
	lookup := func(context.Context, string, string, []time.Time) ([]gitlog.HeadBranchPR, error) {
		return []gitlog.HeadBranchPR{{URL: "https://github.com/example/project/pull/42", Repository: "example/project", Number: 42, CreatedAt: "2023-01-01T00:00:00Z"}}, nil
	}
	require.NoError(t, d.ResolveBranchPushes(t.Context(), lookup))
	links, err := d.SessionBranchPushPRLinks(t.Context(), "push-session")
	require.NoError(t, err)
	require.Len(t, links, 1)
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "push-session", coretest.CommitMessages("push-session", `{"command":"git push --porcelain"}`, output)))
	links, err = d.SessionBranchPushPRLinks(t.Context(), "push-session")
	require.NoError(t, err)
	require.Len(t, links, 1)
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "push-session", coretest.CommitMessages("push-session", `{"command":"true"}`, "")))
	links, err = d.SessionBranchPushPRLinks(t.Context(), "push-session")
	require.NoError(t, err)
	assert.Empty(t, links)
	exported, err := d.GetArtifactExportSession(t.Context(), "push-session")
	require.NoError(t, err)
	assert.Empty(t, exported.PRLinks)
}

func TestBranchPushUpgrade(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	coretest.InsertSession(t, d, "push-session", "project-a")
	coretest.InsertMessages(t, d, coretest.CommitMessages("push-session", `{"command":"git push --porcelain"}`, "To https://github.com/example/project.git\n \tHEAD:refs/heads/feature\tabc1234..def5678")...)
	_, err := d.Writer().ExecContext(t.Context(), `DELETE FROM branch_pushes`)
	require.NoError(t, err)
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
		if err := db.WriteUserVersion(t.Context(), tx, 194); err != nil {
			return err
		}
		return d.UpgradePRLinksTxForTest(t.Context(), tx)
	}))
	var count int
	require.NoError(t, d.Reader().QueryRowContext(t.Context(), `SELECT count(*) FROM branch_pushes`).Scan(&count))
	assert.Equal(t, 1, count)
}

func TestBranchPushResolvePending(t *testing.T) {
	t.Run("older groups are not starved", func(t *testing.T) {
		d := coretest.Open(t)
		coretest.InsertSession(t, d, "push-session", "project-a")
		for i := range 250 {
			_, err := d.Writer().ExecContext(t.Context(), `INSERT INTO branch_pushes(session_id,repo,branch,call_at) VALUES(?,?,?,?)`, "push-session", "example/project", fmt.Sprintf("old-%03d", i), "2024-01-01T00:00:00Z")
			require.NoError(t, err)
		}
		calls := 0
		lookup := func(context.Context, string, string, []time.Time) ([]gitlog.HeadBranchPR, error) {
			calls++
			return nil, nil
		}
		for cycle := range 3 {
			before := calls
			for i := range 50 {
				_, err := d.Writer().ExecContext(t.Context(), `INSERT INTO branch_pushes(session_id,repo,branch,call_at) VALUES(?,?,?,?)`, "push-session", "example/project", fmt.Sprintf("new-%d-%03d", cycle, i), "2025-01-01T00:00:00Z")
				require.NoError(t, err)
			}
			require.NoError(t, d.ResolveBranchPushes(t.Context(), lookup))
			assert.LessOrEqual(t, calls-before, 100)
		}
		var pending int
		require.NoError(t, d.Reader().QueryRowContext(t.Context(), `SELECT count(*) FROM branch_pushes WHERE branch LIKE 'old-%' AND pr_links IS NULL`).Scan(&pending))
		assert.Zero(t, pending)
		before := calls
		require.NoError(t, d.ResolveBranchPushes(t.Context(), lookup))
		assert.LessOrEqual(t, calls-before, 100)
		require.NoError(t, d.Reader().QueryRowContext(t.Context(), `SELECT count(*) FROM branch_pushes WHERE pr_links IS NULL`).Scan(&pending))
		assert.Zero(t, pending)
	})
	t.Run("lookup uses pending snapshot", func(t *testing.T) {
		d := coretest.Open(t)
		coretest.InsertSession(t, d, "push-session", "project-a")
		_, err := d.Writer().ExecContext(t.Context(), `INSERT INTO branch_pushes(session_id,repo,branch,call_at) VALUES('push-session','example/project','feature','2024-01-01T00:00:00Z')`)
		require.NoError(t, err)
		called := 0
		lookup := func(ctx context.Context, _, _ string, calls []time.Time) ([]gitlog.HeadBranchPR, error) {
			called++
			require.Len(t, calls, 1)
			if called == 1 {
				_, err := d.Writer().ExecContext(ctx, `INSERT INTO branch_pushes(session_id,repo,branch,call_at) VALUES('push-session','example/project','feature','2024-02-01T00:00:00Z')`)
				require.NoError(t, err)
			}
			return nil, nil
		}
		require.NoError(t, d.ResolveBranchPushes(t.Context(), lookup))
		var pending int
		require.NoError(t, d.Reader().QueryRowContext(t.Context(), `SELECT count(*) FROM branch_pushes WHERE pr_links IS NULL`).Scan(&pending))
		assert.Equal(t, 1, pending)
		require.NoError(t, d.ResolveBranchPushes(t.Context(), lookup))
		assert.Equal(t, 2, called)
	})
}

func TestBranchPushUsageOnlyDropsEvidence(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	coretest.InsertSession(t, d, "usage", "project-a")
	coretest.InsertMessages(t, d, coretest.CommitMessages("usage", `{"command":"git push --porcelain"}`, "To https://github.com/example/project.git\n \tHEAD:refs/heads/feature\tabc1234..def5678")...)
	var count int
	require.NoError(t, d.Reader().QueryRowContext(t.Context(), `SELECT count(*) FROM branch_pushes`).Scan(&count))
	require.Equal(t, 1, count)
	d.SetArchiveContent(config.ArchiveContentUsage)
	session, err := d.GetSession(t.Context(), "usage")
	require.NoError(t, err)
	require.NoError(t, d.UpsertSession(t.Context(), *session))
	require.NoError(t, d.Reader().QueryRowContext(t.Context(), `SELECT count(*) FROM branch_pushes`).Scan(&count))
	assert.Zero(t, count)
}

func TestBranchPushSplitOutput(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	coretest.InsertSession(t, d, "push-session", "project-a")
	messages := coretest.CommitMessages("push-session", `{"cmd":"git push --porcelain"}`, "Chunk ID: a\nProcess running with session ID 7\nFinal output:\nTo https://github.com/example/")
	messages[2].ToolCalls[0].ToolName = "exec_command"
	poll := coretest.CommitMessages("push-session", `{"session_id":7}`, "Chunk ID: b\nProcess exited with code 0\nFinal output:\nproject.git\n \trefs/heads/a:refs/heads/feature\tabc1234..def5678\n")[2]
	poll.Ordinal = 3
	poll.ToolCalls[0].ToolName = "write_stdin"
	poll.ToolCalls[0].ToolUseID = "poll"
	coretest.InsertMessages(t, d, append(messages, poll)...)
	var repo, branch string
	require.NoError(t, d.Reader().QueryRowContext(t.Context(), `SELECT repo,branch FROM branch_pushes WHERE session_id='push-session'`).Scan(&repo, &branch))
	assert.Equal(t, "example/project", repo)
	assert.Equal(t, "feature", branch)
}

func TestBranchPushMissingTimeCreatesNoEvidence(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	coretest.InsertSession(t, d, "push-session", "project-a")
	msgs := coretest.CommitMessages("push-session", `{"command":"git push --porcelain"}`, "To https://github.com/example/project.git\n \tHEAD:refs/heads/feature\tabc1234..def5678")
	msgs[2].Timestamp = ""
	coretest.InsertMessages(t, d, msgs...)
	var count int
	require.NoError(t, d.Reader().QueryRowContext(t.Context(), `SELECT count(*) FROM branch_pushes`).Scan(&count))
	assert.Zero(t, count)
}

func TestBranchPushCommandCandidates(t *testing.T) {
	t.Parallel()
	for _, input := range []string{
		`{"command":"bash -lc 'git push --porcelain'"}`,
		`{"command":["bash","-lc","git -C '/r' push"]}`,
		`{"command":"git -C \"$DIR\" push --porcelain"}`,
	} {
		assert.True(t, db.CommitLinkCandidateForTest(input, "Bash", "Bash"))
	}
}

func seedPendingBranchPush(t *testing.T, d *db.DB, session, branch, callAt, attemptedAt string) {
	t.Helper()
	_, err := d.Writer().ExecContext(t.Context(), `INSERT INTO branch_pushes(session_id,repo,branch,call_at,attempted_at) VALUES(?,?,?,?,?)`, session, "example/project", branch, callAt, attemptedAt)
	require.NoError(t, err)
}

func TestBranchPushFailedLookupsYieldToNewPushes(t *testing.T) {
	d := coretest.Open(t)
	coretest.InsertSession(t, d, "push", "project-a")
	coretest.InsertSession(t, d, "other", "project-a")
	for i := range 250 {
		seedPendingBranchPush(t, d, "push", fmt.Sprintf("old-%03d", i), coretest.TsZero, "")
	}
	seedPendingBranchPush(t, d, "other", "old-000", coretest.TsZero, "")
	failure := errors.New("refused")
	for range 3 {
		err := d.ResolveBranchPushes(t.Context(), func(context.Context, string, string, []time.Time) ([]gitlog.HeadBranchPR, error) { return nil, failure })
		require.ErrorIs(t, err, failure)
	}
	seedPendingBranchPush(t, d, "push", "new", time.Now().UTC().Format(time.RFC3339Nano), "")
	var seen []string
	err := d.ResolveBranchPushes(t.Context(), func(_ context.Context, _, branch string, _ []time.Time) ([]gitlog.HeadBranchPR, error) {
		seen = append(seen, branch)
		if branch == "new" {
			return []gitlog.HeadBranchPR{{URL: "https://github.com/example/project/pull/42", Repository: "example/project", Number: 42, CreatedAt: "2000-01-01T00:00:00Z"}}, nil
		}
		return nil, failure
	})
	require.ErrorContains(t, err, "250 branches wait for a link, 250 have failed a lookup")
	if assert.GreaterOrEqual(t, len(seen), 2) {
		assert.Equal(t, "new", seen[1])
	}
	links, err := d.SessionBranchPushPRLinks(t.Context(), "push")
	require.NoError(t, err)
	assert.Len(t, links, 1)
	for cycle := range 2 {
		for i := range 100 {
			seedPendingBranchPush(t, d, "push", fmt.Sprintf("arrival-%d-%03d", cycle, i), coretest.TsHour1, "")
		}
		seen = nil
		err = d.ResolveBranchPushes(t.Context(), func(_ context.Context, _, branch string, _ []time.Time) ([]gitlog.HeadBranchPR, error) {
			seen = append(seen, branch)
			if len(seen) == 1 {
				return []gitlog.HeadBranchPR{{URL: "https://github.com/example/project/pull/43", Repository: "example/project", Number: 43, CreatedAt: "2000-01-01T00:00:00Z"}}, nil
			}
			return nil, nil
		})
		require.NoError(t, err)
		require.Contains(t, seen[0], "old-")
	}
	links, err = d.SessionBranchPushPRLinks(t.Context(), "push")
	require.NoError(t, err)
	assert.Len(t, links, 2)
	t.Run("recent untried push", func(t *testing.T) {
		d := coretest.Open(t)
		coretest.InsertSession(t, d, "push", "project-a")
		for i := range 250 {
			seedPendingBranchPush(t, d, "push", fmt.Sprintf("old-%03d", i), coretest.TsZero, "")
		}
		require.NoError(t, d.ResolveBranchPushes(t.Context(), func(context.Context, string, string, []time.Time) ([]gitlog.HeadBranchPR, error) { return nil, nil }))
		seedPendingBranchPush(t, d, "push", "recent", "2025-01-03T00:00:00Z", "")
		var seen []string
		require.NoError(t, d.ResolveBranchPushes(t.Context(), func(_ context.Context, _, branch string, _ []time.Time) ([]gitlog.HeadBranchPR, error) {
			seen = append(seen, branch)
			return nil, nil
		}))
		require.Len(t, seen, 100)
		assert.Equal(t, "old-100", seen[0])
		assert.Equal(t, "recent", seen[1])
		assert.Equal(t, "old-101", seen[2])
	})
	t.Run("recent push on an untried branch", func(t *testing.T) {
		d := coretest.Open(t)
		coretest.InsertSession(t, d, "push", "project-a")
		seedPendingBranchPush(t, d, "push", "oldest", "2024-01-01T00:00:00Z", "")
		seedPendingBranchPush(t, d, "push", "pushed-again", "2024-01-02T00:00:00Z", "")
		for i := range 100 {
			seedPendingBranchPush(t, d, "push", fmt.Sprintf("middle-%03d", i), "2024-02-01T00:00:00Z", "")
		}
		seedPendingBranchPush(t, d, "push", "pushed-again", "2025-01-03T00:00:00Z", "")
		var seen []string
		require.NoError(t, d.ResolveBranchPushes(t.Context(), func(_ context.Context, _, branch string, _ []time.Time) ([]gitlog.HeadBranchPR, error) {
			seen = append(seen, branch)
			return nil, nil
		}))
		require.Len(t, seen, 100)
		assert.Equal(t, "oldest", seen[0])
		assert.Equal(t, "pushed-again", seen[1])
	})
	t.Run("recent push with fractional seconds", func(t *testing.T) {
		d := coretest.Open(t)
		coretest.InsertSession(t, d, "push", "project-a")
		seedPendingBranchPush(t, d, "push", "oldest", "2024-01-01T00:00:00Z", "")
		for i := range 100 {
			seedPendingBranchPush(t, d, "push", fmt.Sprintf("middle-%03d", i), "2025-01-01T00:00:00.1Z", "")
		}
		seedPendingBranchPush(t, d, "push", "recent", "2025-01-01T00:00:00.11Z", "")
		var seen []string
		require.NoError(t, d.ResolveBranchPushes(t.Context(), func(_ context.Context, _, branch string, _ []time.Time) ([]gitlog.HeadBranchPR, error) {
			seen = append(seen, branch)
			return nil, nil
		}))
		require.Len(t, seen, 100)
		assert.Equal(t, "oldest", seen[0])
		assert.Equal(t, "recent", seen[1])
	})
	t.Run("recent failed push", func(t *testing.T) {
		d := coretest.Open(t)
		coretest.InsertSession(t, d, "push", "project-a")
		for i := range 150 {
			seedPendingBranchPush(t, d, "push", fmt.Sprintf("old-%03d", i), coretest.TsZero, "2025-01-01T00:00:00Z")
		}
		seedPendingBranchPush(t, d, "push", "recent", "2025-01-03T00:00:00Z", "")
		failure := errors.New("refused")
		err := d.ResolveBranchPushes(t.Context(), func(context.Context, string, string, []time.Time) ([]gitlog.HeadBranchPR, error) { return nil, failure })
		require.ErrorIs(t, err, failure)
		var seen []string
		err = d.ResolveBranchPushes(t.Context(), func(_ context.Context, _, branch string, _ []time.Time) ([]gitlog.HeadBranchPR, error) {
			seen = append(seen, branch)
			return nil, failure
		})
		require.ErrorIs(t, err, failure)
		require.Len(t, seen, 100)
		assert.Contains(t, seen[0], "old-")
		assert.Equal(t, "recent", seen[1])
	})
	t.Run("remaining retry with fractional seconds", func(t *testing.T) {
		d := coretest.Open(t)
		coretest.InsertSession(t, d, "push", "project-a")
		seedPendingBranchPush(t, d, "push", "reserved", coretest.TsZero, "2025-01-01T00:00:00Z")
		for i := range 98 {
			seedPendingBranchPush(t, d, "push", fmt.Sprintf("new-%03d", i), coretest.TsZero, "")
		}
		seedPendingBranchPush(t, d, "push", "older", "2025-01-01T00:00:00.1Z", "2025-01-02T00:00:00Z")
		seedPendingBranchPush(t, d, "push", "newer", "2025-01-01T00:00:00.11Z", "2025-01-02T00:00:00Z")
		var seen []string
		require.NoError(t, d.ResolveBranchPushes(t.Context(), func(_ context.Context, _, branch string, _ []time.Time) ([]gitlog.HeadBranchPR, error) {
			seen = append(seen, branch)
			return nil, nil
		}))
		require.Len(t, seen, 100)
		assert.Equal(t, "reserved", seen[0])
		assert.Equal(t, "newer", seen[99])
	})
	t.Run("ordering and cancellation", func(t *testing.T) {
		d := coretest.Open(t)
		coretest.InsertSession(t, d, "push", "project-a")
		seedPendingBranchPush(t, d, "push", "retry-c", coretest.TsZero, "2025-01-01T00:00:00Z")
		seedPendingBranchPush(t, d, "push", "retry-b", coretest.TsZero, "2025-01-01T00:00:01Z")
		seedPendingBranchPush(t, d, "push", "retry-a", coretest.TsZero, "2025-01-01T00:00:02Z")
		seedPendingBranchPush(t, d, "push", "pushed-again", coretest.TsZero, "2025-01-01T00:00:01Z")
		seedPendingBranchPush(t, d, "push", "pushed-again", "2025-01-03T00:00:00Z", "")
		seedPendingBranchPush(t, d, "push", "fresh", "2025-01-02T00:00:00Z", "")
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		err := d.ResolveBranchPushes(ctx, func(ctx context.Context, _, _ string, _ []time.Time) ([]gitlog.HeadBranchPR, error) {
			cancel()
			return nil, ctx.Err()
		})
		require.ErrorIs(t, err, context.Canceled)
		require.ErrorContains(t, err, "5 branches wait for a link, 4 have failed a lookup")
		var seen []string
		require.NoError(t, d.ResolveBranchPushes(t.Context(), func(_ context.Context, _, branch string, _ []time.Time) ([]gitlog.HeadBranchPR, error) {
			seen = append(seen, branch)
			return nil, nil
		}))
		assert.Equal(t, []string{"retry-c", "fresh", "pushed-again", "retry-b", "retry-a"}, seen)
	})
}
