package db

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
	gitlog "go.kenn.io/agentsview/internal/db/git"
)

func TestBranchPushLinks(t *testing.T) {
	d := testDB(t)
	seedArtifactOrigin(t, d)
	insertSession(t, d, "push-session", "project-a")
	insertMessages(t, d, commitMessages("push-session", `{"command":"git push --porcelain"}`, "To https://github.com/example/project.git\n \tHEAD:refs/heads/feature\tabc1234..def5678")...)
	_, err := d.getWriter().ExecContext(t.Context(), `DELETE FROM artifact_export_queue`)
	require.NoError(t, err)
	lookup := func(ctx context.Context, repo, branch string, _ []time.Time) ([]gitlog.HeadBranchPR, error) {
		assert.Equal(t, "example/project", repo)
		assert.Equal(t, "feature", branch)
		return []gitlog.HeadBranchPR{{URL: "https://github.com/example/project/pull/42", Repository: "example/project", Number: 42, CreatedAt: "2000-01-01T00:00:00Z"}}, nil
	}
	require.NoError(t, d.ResolveBranchPushes(t.Context(), lookup))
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
	exported, err := d.GetArtifactExportSession(t.Context(), "push-session")
	require.NoError(t, err)
	require.Len(t, exported.PRLinks, 1)
	assert.Equal(t, 42, exported.PRLinks[0].Number)
	assert.Equal(t, []string{"push-session"}, artifactExportQueueIDs(t, d))
}

func TestBranchPushPRStateAtCall(t *testing.T) {
	for _, tt := range []struct{ name, created string }{
		{"created later", "2025-01-01T00:00:00Z"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := testDB(t)
			insertSession(t, d, "push-session", "project-a")
			insertMessages(t, d, commitMessages("push-session", `{"command":"git push --porcelain"}`, "To https://github.com/example/project.git\n \tHEAD:refs/heads/feature\tabc1234..def5678")...)
			require.NoError(t, d.ResolveBranchPushes(t.Context(), func(context.Context, string, string, []time.Time) ([]gitlog.HeadBranchPR, error) {
				pr := gitlog.HeadBranchPR{URL: "https://github.com/example/project/pull/42", Repository: "example/project", Number: 42, CreatedAt: tt.created}
				return []gitlog.HeadBranchPR{pr}, nil
			}))
			links, err := d.SessionBranchPushPRLinks(t.Context(), "push-session")
			require.NoError(t, err)
			assert.Empty(t, links)
		})
	}
}

func TestBranchPushLateResultAndReplacement(t *testing.T) {
	d := testDB(t)
	seedArtifactOrigin(t, d)
	insertSession(t, d, "push-session", "project-a")
	insertMessages(t, d, commitMessages("push-session", `{"command":"git push --porcelain"}`, "")...)
	output := "To https://github.com/example/project.git\n \tHEAD:refs/heads/feature\tabc1234..def5678"
	_, err := d.WriteSessionIncremental(t.Context(), "push-session", nil, IncrementalSessionUpdate{MsgCount: 3, NextOrdinal: 3, ToolCallResultUpdates: []ToolCallResultUpdate{{ToolUseID: "commit-call", Position: ToolCallPosition{MessageOrdinal: 2}, Events: []ToolResultEvent{{Source: "tool_result", Content: output}}}}})
	require.NoError(t, err)
	lookup := func(context.Context, string, string, []time.Time) ([]gitlog.HeadBranchPR, error) {
		return []gitlog.HeadBranchPR{{URL: "https://github.com/example/project/pull/42", Repository: "example/project", Number: 42, CreatedAt: "2023-01-01T00:00:00Z"}}, nil
	}
	require.NoError(t, d.ResolveBranchPushes(t.Context(), lookup))
	links, err := d.SessionBranchPushPRLinks(t.Context(), "push-session")
	require.NoError(t, err)
	require.Len(t, links, 1)
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "push-session", commitMessages("push-session", `{"command":"git push --porcelain"}`, output)))
	links, err = d.SessionBranchPushPRLinks(t.Context(), "push-session")
	require.NoError(t, err)
	require.Len(t, links, 1)
	_, err = d.getWriter().ExecContext(t.Context(), `DELETE FROM artifact_export_queue`)
	require.NoError(t, err)
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "push-session", commitMessages("push-session", `{"command":"true"}`, "")))
	links, err = d.SessionBranchPushPRLinks(t.Context(), "push-session")
	require.NoError(t, err)
	assert.Empty(t, links)
	exported, err := d.GetArtifactExportSession(t.Context(), "push-session")
	require.NoError(t, err)
	assert.Empty(t, exported.PRLinks)
	assert.Equal(t, []string{"push-session"}, artifactExportQueueIDs(t, d))
}

func TestBranchPushUpgrade(t *testing.T) {
	d := testDB(t)
	insertSession(t, d, "push-session", "project-a")
	insertMessages(t, d, commitMessages("push-session", `{"command":"git push --porcelain"}`, "To https://github.com/example/project.git\n \tHEAD:refs/heads/feature\tabc1234..def5678")...)
	_, err := d.getWriter().ExecContext(t.Context(), `DELETE FROM branch_pushes`)
	require.NoError(t, err)
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
		if err := writeUserVersion(t.Context(), tx, 194); err != nil {
			return err
		}
		return d.upgradePRLinksTx(t.Context(), tx)
	}))
	var count int
	require.NoError(t, d.getReader().QueryRowContext(t.Context(), `SELECT count(*) FROM branch_pushes`).Scan(&count))
	assert.Equal(t, 1, count)
}

func TestBranchPushLimitAndRetryOrder(t *testing.T) {
	d := testDB(t)
	insertSession(t, d, "push-session", "project-a")
	for _, branch := range []string{"a", "b"} {
		_, err := d.getWriter().ExecContext(t.Context(), `INSERT INTO branch_pushes(session_id,repo,branch,call_at) VALUES(?,?,?,?)`, "push-session", "example/project", branch, tsZero)
		require.NoError(t, err)
	}
	var seen []string
	lookup := func(_ context.Context, _, branch string, _ []time.Time) ([]gitlog.HeadBranchPR, error) {
		seen = append(seen, branch)
		if branch == "a" {
			return nil, errors.New("offline")
		}
		return nil, nil
	}
	require.Error(t, d.ResolveBranchPushes(t.Context(), lookup))
	assert.Equal(t, []string{"a", "b"}, seen)
	require.Error(t, d.ResolveBranchPushes(t.Context(), lookup))
	assert.Equal(t, []string{"a", "b", "a"}, seen)
}

func TestBranchPushTimeoutsRotate(t *testing.T) {
	d := testDB(t)
	insertSession(t, d, "push-session", "project-a")
	for i := range 7 {
		_, err := d.getWriter().ExecContext(t.Context(), `INSERT INTO branch_pushes(session_id,repo,branch,call_at) VALUES(?,?,?,?)`, "push-session", "example/project", fmt.Sprintf("branch-%d", i), tsZero)
		require.NoError(t, err)
	}
	var seen []string
	lookup := func(_ context.Context, _, branch string, _ []time.Time) ([]gitlog.HeadBranchPR, error) {
		seen = append(seen, branch)
		if branch != "branch-6" {
			return nil, context.DeadlineExceeded
		}
		return nil, nil
	}
	require.ErrorIs(t, d.ResolveBranchPushes(t.Context(), lookup), context.DeadlineExceeded)
	assert.Equal(t, []string{"branch-0", "branch-1", "branch-2", "branch-3", "branch-4", "branch-5", "branch-6"}, seen)
	var pending int
	require.NoError(t, d.getReader().QueryRowContext(t.Context(), `SELECT count(*) FROM branch_pushes WHERE branch='branch-6' AND pr_links IS NULL`).Scan(&pending))
	assert.Zero(t, pending)
}

func TestBranchPushPassCancellationRotates(t *testing.T) {
	d := testDB(t)
	insertSession(t, d, "push-session", "project-a")
	for i := range 4 {
		_, err := d.getWriter().ExecContext(t.Context(), `INSERT INTO branch_pushes(session_id,repo,branch,call_at) VALUES(?,?,?,?)`, "push-session", "example/project", fmt.Sprintf("branch-%d", i), tsZero)
		require.NoError(t, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	lookup := func(_ context.Context, _, branch string, _ []time.Time) ([]gitlog.HeadBranchPR, error) {
		if branch == "branch-2" {
			cancel()
		}
		return nil, context.DeadlineExceeded
	}
	require.ErrorIs(t, d.ResolveBranchPushes(ctx, lookup), context.Canceled)
	var seen []string
	require.NoError(t, d.ResolveBranchPushes(t.Context(), func(_ context.Context, _, branch string, _ []time.Time) ([]gitlog.HeadBranchPR, error) {
		seen = append(seen, branch)
		return nil, nil
	}))
	assert.Equal(t, []string{"branch-2", "branch-3", "branch-0", "branch-1"}, seen)
}

func TestBranchPushOrphanPreservesResolvedLinks(t *testing.T) {
	source := testDB(t)
	insertSession(t, source, "orphan", "project-a")
	insertMessages(t, source, commitMessages("orphan", `{"command":"git push --porcelain"}`, "To https://github.com/example/project.git\n \tHEAD:refs/heads/feature\tabc1234..def5678")...)
	require.NoError(t, source.ResolveBranchPushes(t.Context(), func(context.Context, string, string, []time.Time) ([]gitlog.HeadBranchPR, error) {
		return []gitlog.HeadBranchPR{{URL: "https://github.com/example/project/pull/42", Repository: "example/project", Number: 42, CreatedAt: "2023-01-01T00:00:00Z"}}, nil
	}))
	destination := testDB(t)
	_, err := destination.CopyOrphanedDataFrom(t.Context(), source.Path())
	require.NoError(t, err)
	links, err := destination.SessionBranchPushPRLinks(t.Context(), "orphan")
	require.NoError(t, err)
	require.Len(t, links, 1)
	assert.Equal(t, 42, links[0].Number)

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
	insertSession(t, d, "usage", "project-a")
	insertMessages(t, d, commitMessages("usage", `{"command":"git push --porcelain"}`, "To https://github.com/example/project.git\n \tHEAD:refs/heads/feature\tabc1234..def5678")...)
	var count int
	require.NoError(t, d.getReader().QueryRowContext(t.Context(), `SELECT count(*) FROM branch_pushes`).Scan(&count))
	require.Equal(t, 1, count)
	d.SetArchiveContent(config.ArchiveContentUsage)
	session, err := d.GetSession(t.Context(), "usage")
	require.NoError(t, err)
	require.NoError(t, d.UpsertSession(t.Context(), *session))
	require.NoError(t, d.getReader().QueryRowContext(t.Context(), `SELECT count(*) FROM branch_pushes`).Scan(&count))
	assert.Zero(t, count)
}

func TestBranchPushSplitOutput(t *testing.T) {
	calls := []commitCall{
		{CommittedAt: tsZero, input: `{"command":"git push --porcelain"}`, result: `{"session_id":7,"output":"To https://github.com/example/"}`},
		{input: `{"session_id":8}`, toolName: "write_stdin", result: `{"output":"unrelated"}`},
		{input: `{"session_id":7}`, toolName: "write_stdin", result: `{"output":"project.git\n \trefs/heads/a:refs/heads/feature\tabc1234..def5678\n"}`},
	}
	owned := shellOutputs(calls)
	require.Len(t, owned, 1)
	assert.Equal(t, []string{"To https://github.com/example/", "project.git\n \trefs/heads/a:refs/heads/feature\tabc1234..def5678\n"}, owned[0].chunks)
	assert.Equal(t, "To https://github.com/example/project.git\n", shellOutputPayload("Chunk ID: a\nProcess running with session ID 7\nFinal output:\nTo https://github.com/example/")+shellOutputPayload("Chunk ID: b\nProcess exited with code 0\nFinal output:\nproject.git\n"))
}

func TestBranchPushOlderGroupsAreNotStarved(t *testing.T) {
	d := testDB(t)
	insertSession(t, d, "push-session", "project-a")
	for i := range 250 {
		_, err := d.getWriter().ExecContext(t.Context(), `INSERT INTO branch_pushes(session_id,repo,branch,call_at) VALUES(?,?,?,?)`, "push-session", "example/project", fmt.Sprintf("old-%03d", i), "2024-01-01T00:00:00Z")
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
			_, err := d.getWriter().ExecContext(t.Context(), `INSERT INTO branch_pushes(session_id,repo,branch,call_at) VALUES(?,?,?,?)`, "push-session", "example/project", fmt.Sprintf("new-%d-%03d", cycle, i), "2025-01-01T00:00:00Z")
			require.NoError(t, err)
		}
		require.NoError(t, d.ResolveBranchPushes(t.Context(), lookup))
		assert.LessOrEqual(t, calls-before, 100)
	}
	var pending int
	require.NoError(t, d.getReader().QueryRowContext(t.Context(), `SELECT count(*) FROM branch_pushes WHERE branch LIKE 'old-%' AND pr_links IS NULL`).Scan(&pending))
	assert.Zero(t, pending)
	before := calls
	require.NoError(t, d.ResolveBranchPushes(t.Context(), lookup))
	assert.LessOrEqual(t, calls-before, 100)
	require.NoError(t, d.getReader().QueryRowContext(t.Context(), `SELECT count(*) FROM branch_pushes WHERE pr_links IS NULL`).Scan(&pending))
	assert.Zero(t, pending)
}

func TestBranchPushLookupUsesPendingSnapshot(t *testing.T) {
	d := testDB(t)
	insertSession(t, d, "push-session", "project-a")
	_, err := d.getWriter().ExecContext(t.Context(), `INSERT INTO branch_pushes(session_id,repo,branch,call_at) VALUES('push-session','example/project','feature','2024-01-01T00:00:00Z')`)
	require.NoError(t, err)
	called := 0
	lookup := func(ctx context.Context, _, _ string, calls []time.Time) ([]gitlog.HeadBranchPR, error) {
		called++
		require.Len(t, calls, 1)
		if called == 1 {
			_, err := d.getWriter().ExecContext(ctx, `INSERT INTO branch_pushes(session_id,repo,branch,call_at) VALUES('push-session','example/project','feature','2024-02-01T00:00:00Z')`)
			require.NoError(t, err)
		}
		return nil, nil
	}
	require.NoError(t, d.ResolveBranchPushes(t.Context(), lookup))
	var pending int
	require.NoError(t, d.getReader().QueryRowContext(t.Context(), `SELECT count(*) FROM branch_pushes WHERE pr_links IS NULL`).Scan(&pending))
	assert.Equal(t, 1, pending)
	require.NoError(t, d.ResolveBranchPushes(t.Context(), lookup))
	assert.Equal(t, 2, called)
}

func TestBranchPushInvalidTimeSkipsLookup(t *testing.T) {
	d := testDB(t)
	insertSession(t, d, "push-session", "project-a")
	msgs := commitMessages("push-session", `{"command":"git push --porcelain"}`, "To https://github.com/example/project.git\n \tHEAD:refs/heads/feature\tabc1234..def5678")
	msgs[2].Timestamp = "invalid"
	insertMessages(t, d, msgs...)

	called := false
	require.NoError(t, d.ResolveBranchPushes(t.Context(), func(context.Context, string, string, []time.Time) ([]gitlog.HeadBranchPR, error) {
		called = true
		return nil, nil
	}))
	assert.False(t, called)
	var count int
	require.NoError(t, d.getReader().QueryRowContext(t.Context(), `SELECT count(*) FROM branch_pushes`).Scan(&count))
	assert.Zero(t, count)
}

func TestBranchPushCommandCandidates(t *testing.T) {
	for _, input := range []string{
		`{"command":"bash -lc 'git push --porcelain'"}`,
		`{"command":"git -C \"$DIR\" push --porcelain"}`,
	} {
		assert.True(t, commitLinkCandidate(input, "Bash", "Bash"))
	}
}
