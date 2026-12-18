//go:build chtest

package clickhouse

import (
	"encoding/json/jsontext"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/clickhouse/chtest"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/storage"
)

func TestClickHouseChildSessionsMultiPartAndRollupParity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)

	insertSess := func(s db.Session) {
		t.Helper()
		require.NoError(t, local.UpsertSession(ctx, s))
	}
	insertMsg := func(sessionID string, ordinal int, ts, model, tokenUsage string) {
		t.Helper()
		require.NoError(t, local.InsertMessages(ctx, []db.Message{{
			SessionID:     sessionID,
			Ordinal:       ordinal,
			Role:          "assistant",
			Content:       "work",
			ContentLength: 4,
			Timestamp:     ts,
			Model:         model,
			TokenUsage:    jsontext.Value(tokenUsage),
			OutputTokens:  500,
		}}))
	}

	const (
		rootID        = "ch-tree-root"
		otherParentID = "ch-tree-other"
		sub1ID        = "ch-tree-sub1"
		sub1ForkID    = "ch-tree-sub1-fork"
		contID        = "ch-tree-cont"
		nestedSubID   = "ch-tree-nested-sub"
		trashedID     = "ch-tree-trashed"
		reparentedID  = "ch-tree-reparented"
		addedLaterID  = "ch-tree-added-later"
	)

	insertSess(db.Session{
		ID: rootID, Project: "alpha", Machine: fixtureMachine, Agent: "claude",
		StartedAt: new("2026-02-01T10:00:00Z"), MessageCount: 1, UserMessageCount: 1,
		TotalOutputTokens: 500, HasTotalOutputTokens: true,
	})
	insertSess(db.Session{
		ID: otherParentID, Project: "alpha", Machine: fixtureMachine, Agent: "claude",
		StartedAt: new("2026-02-01T10:00:00Z"), MessageCount: 1, UserMessageCount: 1,
	})
	insertSess(db.Session{
		ID: sub1ID, Project: "alpha", Machine: fixtureMachine, Agent: "claude",
		ParentSessionID: new(rootID), RelationshipType: "subagent",
		StartedAt: new("2026-02-01T10:05:00Z"), MessageCount: 1, UserMessageCount: 2,
		TotalOutputTokens: 500, PeakContextTokens: 1500,
		HasTotalOutputTokens: true, HasPeakContextTokens: true,
	})
	insertSess(db.Session{
		ID: contID, Project: "alpha", Machine: fixtureMachine, Agent: "claude",
		ParentSessionID: new(rootID), RelationshipType: "continuation",
		StartedAt: new("2026-02-01T10:02:00Z"), MessageCount: 1, UserMessageCount: 1,
	})
	insertSess(db.Session{
		ID: trashedID, Project: "alpha", Machine: fixtureMachine, Agent: "claude",
		ParentSessionID: new(rootID), RelationshipType: "subagent",
		StartedAt: new("2026-02-01T10:03:00Z"), MessageCount: 1, UserMessageCount: 1,
	})
	insertSess(db.Session{
		ID: reparentedID, Project: "alpha", Machine: fixtureMachine, Agent: "claude",
		RelationshipType: "subagent",
		StartedAt:        new("2026-02-01T10:04:00Z"), MessageCount: 1, UserMessageCount: 1,
	})
	_, err := local.SetSessionExternalParent(ctx, reparentedID, rootID)
	require.NoError(t, err)
	insertSess(db.Session{
		ID: sub1ForkID, Project: "alpha", Machine: fixtureMachine, Agent: "claude",
		ParentSessionID: new(sub1ID), RelationshipType: "fork",
		StartedAt: new("2026-02-01T10:06:00Z"), MessageCount: 1, UserMessageCount: 1,
		TotalOutputTokens: 500, HasTotalOutputTokens: true,
	})
	insertSess(db.Session{
		ID: nestedSubID, Project: "alpha", Machine: fixtureMachine, Agent: "claude",
		ParentSessionID: new(contID), RelationshipType: "subagent",
		StartedAt: new("2026-02-01T10:07:00Z"), MessageCount: 1, UserMessageCount: 1,
		TotalOutputTokens: 500, HasTotalOutputTokens: true,
	})

	tokJSON := `{"input_tokens":1000,"output_tokens":500}`
	insertMsg(rootID, 0, "2026-02-01T10:00:10Z", "claude-test", tokJSON)
	insertMsg(sub1ID, 0, "2026-02-01T10:05:10Z", "claude-test", tokJSON)
	insertMsg(sub1ForkID, 0, "2026-02-01T10:06:10Z", "claude-test", tokJSON)
	insertMsg(nestedSubID, 0, "2026-02-01T10:07:10Z", "claude-test", tokJSON)

	syncer := newTestSync(t, local, target, storage.PusherOptions{})
	_, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err)

	// Freeze merges on sessions so pre-trash and pre-reparent versions remain
	// in an older part. The inner final=0 subquery will return those stale IDs,
	// and the outer final=1 check must drop them.
	conn := chtest.Open(t, target.URL, target.Database)
	_, err = conn.ExecContext(ctx, "SYSTEM STOP MERGES sessions")
	require.NoError(t, err)

	store, err := NewStore(ctx, target)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	markerBefore, err := store.GetSessionTreeMarker(ctx, rootID)
	require.NoError(t, err)

	require.NoError(t, local.SoftDeleteSession(ctx, trashedID))
	_, err = local.SetSessionExternalParent(ctx, reparentedID, otherParentID)
	require.NoError(t, err)
	insertSess(db.Session{
		ID: addedLaterID, Project: "alpha", Machine: fixtureMachine, Agent: "claude",
		ParentSessionID: new(rootID), RelationshipType: "subagent",
		StartedAt: new("2026-02-01T10:08:00Z"), MessageCount: 1, UserMessageCount: 3,
		TotalOutputTokens: 500, HasTotalOutputTokens: true,
	})
	insertMsg(addedLaterID, 0, "2026-02-01T10:08:10Z", "claude-test", tokJSON)

	_, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err)

	// Confirm the stale versions are still unmerged in older parts alongside
	// the newly pushed versions in newer parts.
	var staleLive, staleReparented, movedReparented int
	require.NoError(t, conn.QueryRowContext(ctx, `SELECT toInt64(count()) FROM sessions
		WHERE id = ? AND deleted_at IS NULL SETTINGS final = 0`, trashedID).Scan(&staleLive))
	require.Equal(t, 1, staleLive, "pre-trash row must remain unmerged")
	require.NoError(t, conn.QueryRowContext(ctx, `SELECT toInt64(count()) FROM sessions
		WHERE id = ? AND parent_session_id = ? SETTINGS final = 0`, reparentedID, rootID).Scan(&staleReparented))
	require.Equal(t, 1, staleReparented, "pre-reparent row must remain unmerged")
	require.NoError(t, conn.QueryRowContext(ctx, `SELECT toInt64(count()) FROM sessions
		WHERE id = ? AND parent_session_id = ? SETTINGS final = 0`, reparentedID, otherParentID).Scan(&movedReparented))
	require.Equal(t, 1, movedReparented, "reparented row must be pushed into a new part")

	// Single-ID GetChildSessions must exclude trashed and reparented rows and
	// include the newly pushed child in chronological order.
	rootChildren, err := store.GetChildSessions(ctx, rootID)
	require.NoError(t, err)
	gotRootChildIDs := make([]string, len(rootChildren))
	for i, c := range rootChildren {
		gotRootChildIDs[i] = c.ID
	}
	assert.Equal(t, []string{contID, sub1ID, addedLaterID}, gotRootChildIDs)

	otherChildren, err := store.GetChildSessions(ctx, otherParentID)
	require.NoError(t, err)
	require.Len(t, otherChildren, 1)
	assert.Equal(t, reparentedID, otherChildren[0].ID)

	// Batched GetChildSessionsForUsage must match SQLite across multiple
	// parents, duplicates, and absent leaves.
	parentIDs := []string{rootID, contID, sub1ID, otherParentID, "absent-leaf", rootID}
	gotBatch, err := store.GetChildSessionsForUsage(ctx, parentIDs)
	require.NoError(t, err)
	wantBatch, err := local.GetChildSessionsForUsage(ctx, parentIDs)
	require.NoError(t, err)
	assert.Equal(t, wantBatch, gotBatch)

	// Tree marker must reflect the updated direct children and match the
	// canonical marker computed from current versions.
	markerAfter, err := store.GetSessionTreeMarker(ctx, rootID)
	require.NoError(t, err)
	assert.NotEqual(t, markerBefore.Marker, markerAfter.Marker)
	entries := make([]db.SessionTreeEntry, 0, 1+len(gotRootChildIDs))
	for _, id := range append([]string{rootID}, gotRootChildIDs...) {
		count, version, ok := store.GetSessionVersion(ctx, id)
		require.True(t, ok)
		entries = append(entries, db.SessionTreeEntry{ID: id, Count: count, Version: version})
	}
	wantMarker, err := db.SessionTreeMarker(entries)
	require.NoError(t, err)
	assert.Equal(t, wantMarker, markerAfter.Marker)

	// End-to-end service rollup and combined usage parity against SQLite.
	chRollup, err := service.GetSessionUsageRollup(ctx, store, rootID, false)
	require.NoError(t, err)
	sqliteRollup, err := service.GetSessionUsageRollup(ctx, local, rootID, false)
	require.NoError(t, err)
	require.NotNil(t, chRollup)
	require.NotNil(t, sqliteRollup)
	assert.Equal(t, 3, chRollup.SubagentCount)
	assert.Equal(t, sqliteRollup.SubagentCount, chRollup.SubagentCount)
	assert.Equal(t, sqliteRollup.HasCost, chRollup.HasCost)
	assert.Equal(t, sqliteRollup.Cost, chRollup.Cost)

	chCombined, err := service.SessionUsageWithSubagents(ctx, store, rootID, true)
	require.NoError(t, err)
	sqliteCombined, err := service.SessionUsageWithSubagents(ctx, local, rootID, true)
	require.NoError(t, err)
	require.NotNil(t, chCombined)
	require.NotNil(t, sqliteCombined)
	assert.Equal(t, sqliteCombined.SubagentCount, chCombined.SubagentCount)
	assert.Equal(t, sqliteCombined.TotalOutputTokens, chCombined.TotalOutputTokens)
	assert.Equal(t, sqliteCombined.PeakContextTokens, chCombined.PeakContextTokens)
	assert.Equal(t, sqliteCombined.HasCost, chCombined.HasCost)
	assert.Equal(t, sqliteCombined.Cost, chCombined.Cost)
}

func TestClickHouseChildSessionsForUsageChunks(t *testing.T) {
	// Not parallel because this mutates package-level chChildUsageBatchSize.
	ctx := t.Context()
	store := newClonedReadStore(t)

	prevBatch := chChildUsageBatchSize
	chChildUsageBatchSize = 2
	t.Cleanup(func() { chChildUsageBatchSize = prevBatch })

	got, err := store.GetChildSessionsForUsage(
		ctx, []string{"absent-1", "absent-2", fixtureAlphaID, "absent-3", fixtureAlphaID},
	)
	require.NoError(t, err)
	require.Len(t, got[fixtureAlphaID], 1)
	assert.Equal(t, fixtureChildID, got[fixtureAlphaID][0].ID)
	assert.Empty(t, got["absent-1"])
	assert.Empty(t, got["absent-3"])
}

// A mirror created before the parent_session_id index gains it on the next
// schema setup, and later setups do not rebuild it.
func TestClickHouseParentSessionIDIndexUpgrade(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dsn, database := chtest.FreshDatabase(t)
	conn := chtest.Open(t, dsn, database)
	for _, table := range mirrorTables {
		table.indexes = nil
		_, err := conn.ExecContext(ctx, table.createSQL())
		require.NoError(t, err)
	}
	_, err := conn.ExecContext(ctx,
		"INSERT INTO sessions (id, parent_session_id, push_version) VALUES ('child-upgrade', 'parent-upgrade', 1)")
	require.NoError(t, err)

	materializations := func() int {
		t.Helper()
		var n int
		require.NoError(t, conn.QueryRowContext(ctx, `SELECT toInt64(count()) FROM system.mutations
			WHERE database = currentDatabase() AND table = 'sessions'
			  AND command LIKE '%MATERIALIZE INDEX parent_session_id%'`).Scan(&n))
		return n
	}
	require.NoError(t, EnsureSchemaOn(ctx, conn))
	require.NoError(t, EnsureSchemaOn(ctx, conn))
	var indexes int
	require.NoError(t, conn.QueryRowContext(ctx, `SELECT toInt64(count()) FROM system.data_skipping_indices
		WHERE database = currentDatabase() AND table = 'sessions' AND name = 'parent_session_id'`).Scan(&indexes))
	assert.Equal(t, 1, indexes)
	assert.Equal(t, 1, materializations())
}
