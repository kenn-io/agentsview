package db

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	gitlog "go.kenn.io/agentsview/internal/db/git"
)

func TestBranchPushLinks(t *testing.T) {
	d := testDB(t)
	insertSession(t, d, "push-session", "project-a")
	insertMessages(t, d, commitMessages("push-session", `{"command":"git push"}`, "To https://github.com/example/project.git\n   abc1234..def5678  HEAD -> feature")...)
	lookup := func(ctx context.Context, host, repo, branch string) ([]gitlog.HeadBranchPR, error) {
		assert.Equal(t, "github.com", host)
		assert.Equal(t, "example/project", repo)
		assert.Equal(t, "feature", branch)
		return []gitlog.HeadBranchPR{{URL: "https://github.com/example/project/pull/42", Repository: "example/project", Number: 42, CreatedAt: "2000-01-01T00:00:00Z"}}, nil
	}
	require.NoError(t, d.ResolveBranchPushes(t.Context(), lookup, 50))
	links, err := d.SessionBranchPushPRLinks(t.Context(), "push-session")
	require.NoError(t, err)
	require.Len(t, links, 1)
	assert.Equal(t, 42, links[0].Number)
	var encoded string
	require.NoError(t, d.getReader().QueryRowContext(t.Context(), `SELECT pr_links FROM sessions WHERE id=?`, "push-session").Scan(&encoded))
	assert.Equal(t, links, DecodePRLinks(encoded))
	page, err := d.ListSessions(t.Context(), SessionFilter{PR: PRFilter{Repository: "example/project", Number: 42}})
	require.NoError(t, err)
	require.Len(t, page.Sessions, 1)
	assert.Equal(t, "push-session", page.Sessions[0].ID)
}

func TestBranchPushLookupRetry(t *testing.T) {
	d := testDB(t)
	insertSession(t, d, "push-session", "project-a")
	insertMessages(t, d, commitMessages("push-session", `{"command":"git push"}`, "To git@github.com:example/project.git\n abc1234..def5678 HEAD -> feature")...)
	require.Error(t, d.ResolveBranchPushes(t.Context(), func(context.Context, string, string, string) ([]gitlog.HeadBranchPR, error) {
		return nil, errors.New("offline")
	}, 1))
	var pending int
	require.NoError(t, d.getReader().QueryRowContext(t.Context(), `SELECT count(*) FROM branch_pushes WHERE pr_links IS NULL AND attempted_at != ''`).Scan(&pending))
	assert.Equal(t, 1, pending)
}

func TestBranchPushTimeAndDryRun(t *testing.T) {
	for _, tt := range []struct {
		name, command, created, closed string
		want                           bool
	}{
		{"open", "git push", "2023-01-01T00:00:00Z", "", true},
		{"created later", "git push", "2025-01-01T00:00:00Z", "", false},
		{"closed before", "git push", "2023-01-01T00:00:00Z", "2023-12-31T00:00:00Z", false},
		{"dry run", "git push --dry-run", "2023-01-01T00:00:00Z", "", false},
		{"other dry run", "git add -n . && git push", "2023-01-01T00:00:00Z", "", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := testDB(t)
			insertSession(t, d, "push-session", "project-a")
			insertMessages(t, d, commitMessages("push-session", `{"command":"`+tt.command+`"}`, "To https://github.com/example/project.git\n abc1234..def5678 HEAD -> feature")...)
			require.NoError(t, d.ResolveBranchPushes(t.Context(), func(context.Context, string, string, string) ([]gitlog.HeadBranchPR, error) {
				pr := gitlog.HeadBranchPR{URL: "https://github.com/example/project/pull/42", Repository: "example/project", Number: 42, CreatedAt: tt.created}
				if tt.closed != "" {
					pr.Events = []gitlog.PRStateEvent{{Event: "closed", CreatedAt: tt.closed}}
				}
				return []gitlog.HeadBranchPR{pr}, nil
			}, 50))
			links, err := d.SessionBranchPushPRLinks(t.Context(), "push-session")
			require.NoError(t, err)
			assert.Equal(t, tt.want, len(links) > 0)
		})
	}
}

func TestBranchPushLateResultAndReplacement(t *testing.T) {
	d := testDB(t)
	insertSession(t, d, "push-session", "project-a")
	insertMessages(t, d, commitMessages("push-session", `{"command":"git push"}`, "")...)
	output := "To https://github.com/example/project.git\n abc1234..def5678 HEAD -> feature"
	_, err := d.WriteSessionIncremental(t.Context(), "push-session", nil, IncrementalSessionUpdate{MsgCount: 3, NextOrdinal: 3, ToolCallResultUpdates: []ToolCallResultUpdate{{ToolUseID: "commit-call", Position: ToolCallPosition{MessageOrdinal: 2}, Events: []ToolResultEvent{{Source: "tool_result", Content: output}}}}})
	require.NoError(t, err)
	lookup := func(context.Context, string, string, string) ([]gitlog.HeadBranchPR, error) {
		return []gitlog.HeadBranchPR{{URL: "https://github.com/example/project/pull/42", Repository: "example/project", Number: 42, CreatedAt: "2023-01-01T00:00:00Z"}}, nil
	}
	require.NoError(t, d.ResolveBranchPushes(t.Context(), lookup, 50))
	links, err := d.SessionBranchPushPRLinks(t.Context(), "push-session")
	require.NoError(t, err)
	require.Len(t, links, 1)
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "push-session", commitMessages("push-session", `{"command":"git push"}`, output)))
	links, err = d.SessionBranchPushPRLinks(t.Context(), "push-session")
	require.NoError(t, err)
	require.Len(t, links, 1)
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "push-session", commitMessages("push-session", `{"command":"true"}`, "")))
	links, err = d.SessionBranchPushPRLinks(t.Context(), "push-session")
	require.NoError(t, err)
	assert.Empty(t, links)
}

func TestBranchPushBackfill(t *testing.T) {
	d := testDB(t)
	insertSession(t, d, "push-session", "project-a")
	insertMessages(t, d, commitMessages("push-session", `{"command":"git push"}`, "To https://github.com/example/project.git\n abc1234..def5678 HEAD -> feature")...)
	_, err := d.getWriter().ExecContext(t.Context(), `DELETE FROM branch_pushes`)
	require.NoError(t, err)
	_, err = d.getWriter().ExecContext(t.Context(), `DELETE FROM stats WHERE key='branch_pushes_backfill_v1'`)
	require.NoError(t, err)
	require.NoError(t, d.backfillBranchPushesLocked(t.Context(), d.getWriter()))
	var count int
	require.NoError(t, d.getReader().QueryRowContext(t.Context(), `SELECT count(*) FROM branch_pushes`).Scan(&count))
	assert.Equal(t, 1, count)
	_, err = d.getWriter().ExecContext(t.Context(), `DELETE FROM branch_pushes`)
	require.NoError(t, err)
	require.NoError(t, d.backfillBranchPushesLocked(t.Context(), d.getWriter()))
	require.NoError(t, d.getReader().QueryRowContext(t.Context(), `SELECT count(*) FROM branch_pushes`).Scan(&count))
	assert.Zero(t, count)
}

func TestBranchPushLimitAndRetryOrder(t *testing.T) {
	d := testDB(t)
	insertSession(t, d, "push-session", "project-a")
	for _, branch := range []string{"a", "b"} {
		_, err := d.getWriter().ExecContext(t.Context(), `INSERT INTO branch_pushes(session_id,host,repo,branch,pushed_at) VALUES(?,?,?,?,?)`, "push-session", "github.com", "example/project", branch, tsZero)
		require.NoError(t, err)
	}
	var seen []string
	lookup := func(_ context.Context, _, _, branch string) ([]gitlog.HeadBranchPR, error) {
		seen = append(seen, branch)
		if branch == "a" {
			return nil, errors.New("offline")
		}
		return nil, nil
	}
	require.Error(t, d.ResolveBranchPushes(t.Context(), lookup, 1))
	assert.Equal(t, []string{"a"}, seen)
	require.NoError(t, d.ResolveBranchPushes(t.Context(), lookup, 1))
	assert.Equal(t, []string{"a", "b"}, seen)
}

func TestBranchPushOrphanPreservesResolvedLinks(t *testing.T) {
	source := testDB(t)
	insertSession(t, source, "orphan", "project-a")
	insertMessages(t, source, commitMessages("orphan", `{"command":"git push"}`, "To https://github.com/example/project.git\n abc1234..def5678 HEAD -> feature")...)
	require.NoError(t, source.ResolveBranchPushes(t.Context(), func(context.Context, string, string, string) ([]gitlog.HeadBranchPR, error) {
		return []gitlog.HeadBranchPR{{URL: "https://github.com/example/project/pull/42", Repository: "example/project", Number: 42, CreatedAt: "2023-01-01T00:00:00Z"}}, nil
	}, 50))
	_, err := source.getWriter().ExecContext(t.Context(), `INSERT INTO commit_links(session_id,sha,branch,subject,repository,message_ordinal,call_index,tool_use_id,committed_at,project) VALUES('orphan','abcdef0','main','Retained','project-a',0,0,'',?,'project-a')`, tsZero)
	require.NoError(t, err)
	destination := testDB(t)
	_, err = destination.CopyOrphanedDataFrom(t.Context(), source.Path())
	require.NoError(t, err)
	links, err := destination.SessionBranchPushPRLinks(t.Context(), "orphan")
	require.NoError(t, err)
	require.Len(t, links, 1)
	assert.Equal(t, 42, links[0].Number)
	var commits int
	require.NoError(t, destination.getReader().QueryRowContext(t.Context(), `SELECT count(*) FROM commit_links WHERE session_id='orphan' AND sha='abcdef0'`).Scan(&commits))
	assert.Equal(t, 1, commits)
	page, err := destination.ListSessions(t.Context(), SessionFilter{PR: PRFilter{Repository: "example/project", Number: 42}})
	require.NoError(t, err)
	require.Len(t, page.Sessions, 1)
	for _, policy := range []config.ArchiveContent{config.ArchiveContentTranscripts, config.ArchiveContentUsage} {
		t.Run(string(policy), func(t *testing.T) {
			limited := testDB(t)
			limited.SetArchiveContent(policy)
			_, err := limited.CopyOrphanedDataFrom(t.Context(), source.Path())
			require.NoError(t, err)
			var count int
			require.NoError(t, limited.getReader().QueryRowContext(t.Context(), `SELECT count(*) FROM branch_pushes`).Scan(&count))
			assert.Zero(t, count)
		})
	}
}

func TestBranchPushUsageOnlyDropsEvidence(t *testing.T) {
	d := testDB(t)
	d.SetArchiveContent(config.ArchiveContentUsage)
	insertSession(t, d, "usage", "project-a")
	insertMessages(t, d, commitMessages("usage", `{"command":"git push"}`, "To https://github.com/example/project.git\n abc1234..def5678 HEAD -> feature")...)
	calls := 0
	require.NoError(t, d.ResolveBranchPushes(t.Context(), func(context.Context, string, string, string) ([]gitlog.HeadBranchPR, error) { calls++; return nil, nil }, 50))
	assert.Zero(t, calls)
	var count int
	require.NoError(t, d.getReader().QueryRowContext(t.Context(), `SELECT count(*) FROM branch_pushes`).Scan(&count))
	assert.Zero(t, count)

	// Switching policy does not rewrite older rows, but must not derive new evidence from them.
	old := testDB(t)
	insertSession(t, old, "old", "project-a")
	insertMessages(t, old, commitMessages("old", `{"command":"git push"}`, "To https://github.com/example/project.git\n abc1234..def5678 HEAD -> feature")...)
	_, err := old.getWriter().ExecContext(t.Context(), `DELETE FROM branch_pushes`)
	require.NoError(t, err)
	_, err = old.getWriter().ExecContext(t.Context(), `DELETE FROM stats WHERE key='branch_pushes_backfill_v1'`)
	require.NoError(t, err)
	old.SetArchiveContent(config.ArchiveContentUsage)
	require.NoError(t, old.backfillBranchPushesLocked(t.Context(), old.getWriter()))
	require.NoError(t, old.getReader().QueryRowContext(t.Context(), `SELECT count(*) FROM branch_pushes`).Scan(&count))
	assert.Zero(t, count)
}
