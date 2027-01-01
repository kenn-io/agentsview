package db

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
)

func TestWriteSessionIncrementalAttemptReturnsStaleWhenPRLinksChange(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d, err := Open(ctx, filepath.Join(t.TempDir(), "sessions.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })

	require.NoError(t, d.UpsertSession(ctx, Session{
		ID:      "s1",
		Project: "proj",
		Machine: "local",
		Agent:   "claude",
	}))
	initial := []Message{
		{
			SessionID: "s1",
			Ordinal:   0,
			Role:      "user",
			Content:   "Start",
			Timestamp: "2026-07-30T10:00:00Z",
		},
		{
			SessionID: "s1",
			Ordinal:   1,
			Role:      "assistant",
			Content:   "Working",
			Timestamp: "2026-07-30T10:00:01Z",
			ToolCalls: []ToolCall{
				{
					SessionID: "s1",
					ToolName:  "Bash",
					Category:  "Bash",
					InputJSON: `{"command":"gh pr view https://github.com/owner/repo/pull/41"}`,
				},
			},
		},
	}
	require.NoError(t, d.ReplaceSessionMessages(ctx, "s1", initial))

	appended := []Message{
		{
			SessionID: "s1",
			Ordinal:   2,
			Role:      "user",
			Content:   "Also see https://github.com/owner/repo/pull/42",
			Timestamp: "2026-07-30T10:00:02Z",
		},
	}
	pre, err := d.precomputeIncrementalPRLinks(ctx, "s1", appended, nil, true)
	require.NoError(t, err)
	require.NotNil(t, pre)

	// Simulate a concurrent branch-push PR resolution updating pr_links after
	// read-pool precomputation and before acquiring db.Mu.
	resolved := EncodePRLinks([]PRLink{
		{Host: "github.com", Repository: "owner/repo", Number: 41, URL: "https://github.com/owner/repo/pull/41"},
		{Host: "github.com", Repository: "owner/repo", Number: 99, URL: "https://github.com/owner/repo/pull/99"},
	})
	_, err = d.Writer().ExecContext(ctx, `UPDATE sessions SET pr_links=? WHERE id=?`, resolved, "s1")
	require.NoError(t, err)

	var lockWait time.Duration
	_, err = d.writeSessionIncrementalAttempt(
		ctx, "s1", appended,
		IncrementalSessionUpdate{
			EndedAt:            new("2026-07-30T10:00:02Z"),
			MsgCount:           1,
			UserMsgCount:       1,
			NextOrdinal:        3,
			precomputedPRLinks: pre,
		},
		config.ToolResultImagesKeep, time.Now(), &lockWait,
	)
	require.ErrorIs(t, err, errStalePrecomputedPRLinks)

	// Confirm the rolled-back attempt wrote no message row.
	var count int
	require.NoError(t, d.Reader().QueryRowContext(ctx, `SELECT count(*) FROM messages WHERE session_id='s1'`).Scan(&count))
	assert.Equal(t, 2, count)

	// Recomputing outside db.Mu succeeds cleanly with the fresh snapshot.
	pre2, err := d.precomputeIncrementalPRLinks(ctx, "s1", appended, nil, true)
	require.NoError(t, err)
	require.NotNil(t, pre2)
	_, err = d.writeSessionIncrementalAttempt(
		ctx, "s1", appended,
		IncrementalSessionUpdate{
			EndedAt:            new("2026-07-30T10:00:02Z"),
			MsgCount:           1,
			UserMsgCount:       1,
			NextOrdinal:        3,
			precomputedPRLinks: pre2,
		},
		config.ToolResultImagesKeep, time.Now(), &lockWait,
	)
	require.NoError(t, err)
	require.NoError(t, d.Reader().QueryRowContext(ctx, `SELECT count(*) FROM messages WHERE session_id='s1'`).Scan(&count))
	assert.Equal(t, 3, count)
}
