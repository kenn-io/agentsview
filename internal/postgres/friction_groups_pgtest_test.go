//go:build pgtest

package postgres

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/frictiondb"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/storage"
)

func TestPGFrictionGroupsIncrementalUpgrade(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pgURL := testPGSchemaURL(t, "agentsview")
	local := testDB(t)
	pusher, err := New(ctx, pgURL, "agentsview", local, "machine-friction-groups", true, storage.PusherOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = pusher.Close() })

	const oldVersion = "friction-v2"
	second := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ids := []string{"groups-a", "groups-b"}
	offsets := []time.Duration{time.Nanosecond, 999 * time.Nanosecond}
	for i, id := range ids {
		seedFrictionSession(t, local, id)
		require.NoError(t, local.InsertMessages(ctx, []db.Message{
			frictionGroupMessage(id, "src/item.ts", 1, 17+i, 1, second.Add(offsets[i])),
		}))
		u := computePushFriction(t, local, id)
		require.Len(t, u.Findings, 1)
		u.Findings[0].RulesVersion, u.Findings[0].ErrorGroupKey = oldVersion, nil
		u.RulesVersion, u.Hash = oldVersion, db.FrictionHash(u.Findings, oldVersion)
		require.NoError(t, local.UpdateSessionSignals(ctx, id, db.SessionSignalUpdate{Friction: &u}))
	}
	first, err := pusher.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Equal(t, 2, first.SessionsPushed)

	_, err = pusher.pg.ExecContext(ctx, `ALTER TABLE friction_findings DROP COLUMN error_group_key`)
	require.NoError(t, err)
	assert.False(t, pushSchemaCurrent(ctx, pusher.pg))
	store, err := NewStore(ctx, pgURL, "agentsview", true)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	_, err = store.FrictionErrorGroups(ctx, "", 100)
	require.ErrorIs(t, err, frictiondb.ErrFrictionGroupsUnavailable)
	legacy, _, err := store.ListFrictionFindings(ctx, frictiondb.FrictionFindingFilter{Kind: "error"})
	require.NoError(t, err)
	require.Len(t, legacy, 2)

	// The writable preparer migrates the replica, while a read of old rows
	// reports pending coverage instead of grouping empty keys together.
	require.NoError(t, EnsureSchema(ctx, pusher.pg, "agentsview"))
	pending, err := store.FrictionErrorGroups(ctx, "", 100)
	require.NoError(t, err)
	assert.Empty(t, pending, "old rows stay pending until the next push")
	for _, id := range ids {
		u := computePushFriction(t, local, id)
		require.NoError(t, local.UpdateSessionSignals(ctx, id, db.SessionSignalUpdate{Friction: &u}))
	}
	next, err := pusher.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Equal(t, 2, next.SessionsPushed)
	want, err := local.FrictionErrorGroups(ctx, "", 100)
	require.NoError(t, err)
	require.Len(t, want, 1)
	assert.Equal(t, 2, want[0].OccurrenceCount)
	assert.Equal(t, 2, want[0].SessionCount)
	got, err := store.FrictionErrorGroups(ctx, "", 100)
	require.NoError(t, err)
	assert.Equal(t, want, got)
	repeated, err := pusher.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Zero(t, repeated.SessionsPushed)
}

func frictionGroupText(file string, line int) string {
	return fmt.Sprintf("%s:%d:3: error TS2304: Cannot find name 'item'.", file, line)
}

func frictionGroupMessage(session, file string, ordinal, line, calls int, at time.Time) db.Message {
	m := db.Message{SessionID: session, Ordinal: ordinal, Role: "assistant", Timestamp: at.Format(time.RFC3339Nano)}
	for i := range calls {
		text := frictionGroupText(file, line+i)
		m.ToolCalls = append(m.ToolCalls, db.ToolCall{
			ToolName: "Bash", Category: "Bash", ResultContent: text,
			ResultEvents: []db.ToolResultEvent{{Source: "tool_result", Status: "errored", Content: text}},
		})
	}
	return m
}

func computePushFriction(t *testing.T, archive *archivedb.DB, id string) db.SessionFrictionUpdate {
	t.Helper()
	s, err := archive.GetSessionFull(t.Context(), id)
	require.NoError(t, err)
	require.NotNil(t, s)
	msgs, ok, err := archive.GetFrictionMessages(t.Context(), id)
	require.NoError(t, err)
	require.True(t, ok)
	u, err := ingest.ComputeSessionFriction(*s, msgs, nil, ingest.FrictionOptions{})
	require.NoError(t, err)
	return u
}
