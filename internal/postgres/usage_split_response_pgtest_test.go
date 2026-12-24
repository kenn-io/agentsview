//go:build pgtest

package postgres

import (
	"encoding/json/jsontext"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/storage"
)

func TestSessionUsageSplitResponseCountsOnce(t *testing.T) {
	t.Parallel()
	const schema = usageTestSchema
	ctx := t.Context()
	pgURL := testPGSchemaURL(t, schema)

	local := testDB(t)
	dbtest.SeedSplitResponseSession(t, local)
	syncer, err := New(
		ctx, pgURL, schema, local, "split-response-machine", true, storage.PusherOptions{},
	)
	require.NoError(t, err, "create PostgreSQL sync")
	t.Cleanup(func() { require.NoError(t, syncer.Close()) })
	_, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err, "push split-response session")

	remote, err := NewStore(ctx, pgURL, schema, true)
	require.NoError(t, err, "open PostgreSQL store")
	t.Cleanup(func() { require.NoError(t, remote.Close()) })
	dbtest.AssertSplitResponseSession(t, remote)
}

func seedSplitResponseSessionAtVersion(
	t *testing.T, local *archivedb.DB, id string, version, stored int,
) {
	t.Helper()
	started := "2026-12-01T09:00:00Z"
	at := "2026-12-01T09:01:00Z"
	_, err := local.WriteSessionBatchAtomic(t.Context(), []db.SessionBatchWrite{{
		Session: db.Session{
			ID: id, Project: "split-response", Machine: "local",
			Agent: "claude", StartedAt: &started, EndedAt: &at,
			MessageCount: 2, UserMessageCount: 0,
			TotalOutputTokens: stored, HasTotalOutputTokens: true,
		},
		DataVersion: version,
		Messages: []db.Message{
			{
				SessionID: id, Ordinal: 0, Role: "assistant",
				Timestamp: at, Model: "claude-opus-4-6",
				ClaudeMessageID: "msg-split", ClaudeRequestID: "req-1",
				HasOutputTokens: true, OutputTokens: 460,
				TokenUsage: jsontext.Value(`{"output_tokens":460}`),
			},
			{
				SessionID: id, Ordinal: 1, Role: "assistant",
				Timestamp: at, Model: "claude-opus-4-6",
				ClaudeMessageID: "msg-split", ClaudeRequestID: "req-1",
				HasOutputTokens: true, OutputTokens: 465,
				TokenUsage: jsontext.Value(`{"output_tokens":465}`),
			},
		},
	}})
	require.NoError(t, err, "seed split-response session %s", id)
}

func TestSessionUsageSplitResponseRestoreKeepsOutputTotal(t *testing.T) {
	t.Parallel()
	const schema = usageTestSchema
	ctx := t.Context()
	pgURL := testPGSchemaURL(t, schema)

	local := testDB(t)
	const legacyID = "split-response-restore-legacy"
	const normalizedID = "split-response-restore-normalized"
	seedSplitResponseSessionAtVersion(
		t, local, legacyID, db.ClaudeSplitResponseDataVersion-1, 925,
	)
	seedSplitResponseSessionAtVersion(
		t, local, normalizedID, db.CurrentDataVersion(), 465,
	)
	syncer, err := New(
		ctx, pgURL, schema, local, "split-response-machine", true, storage.PusherOptions{},
	)
	require.NoError(t, err, "create PostgreSQL sync")
	t.Cleanup(func() { require.NoError(t, syncer.Close()) })
	_, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err, "push split-response sessions")

	remote, err := NewStore(ctx, pgURL, schema, true)
	require.NoError(t, err, "open PostgreSQL store")
	t.Cleanup(func() { require.NoError(t, remote.Close()) })

	for _, tc := range []struct {
		id          string
		wantVersion int
	}{
		{id: legacyID, wantVersion: db.ClaudeSplitResponseDataVersion - 1},
		{id: normalizedID, wantVersion: db.CurrentDataVersion() - 1},
	} {
		require.NoError(t, remote.SoftDeleteSession(ctx, tc.id))
		n, err := remote.RestoreSession(ctx, tc.id)
		require.NoError(t, err)
		require.EqualValues(t, 1, n)

		sess, err := remote.GetSession(ctx, tc.id)
		require.NoError(t, err)
		require.NotNil(t, sess)
		require.Equal(t, tc.wantVersion, sess.DataVersion)

		usage, err := remote.GetSessionUsage(ctx, tc.id, false)
		require.NoError(t, err)
		require.NotNil(t, usage)
		require.Equal(t, 465, usage.TotalOutputTokens)
	}
}
