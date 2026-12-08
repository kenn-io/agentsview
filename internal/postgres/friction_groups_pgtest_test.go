//go:build pgtest

package postgres

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/friction"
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
	require.ErrorIs(t, err, db.ErrFrictionGroupsUnavailable)
	legacy, _, err := store.ListFrictionFindings(ctx, db.FrictionFindingFilter{Kind: "error"})
	require.NoError(t, err)
	require.Len(t, legacy, 2)

	// The writable preparer migrates the replica, while a read of old rows
	// reports pending coverage instead of grouping empty keys together.
	require.NoError(t, EnsureSchema(ctx, pusher.pg, "agentsview"))
	pending, err := store.FrictionErrorGroups(ctx, "", 100)
	require.NoError(t, err)
	assert.Equal(t, 2, pending.PendingSessions)
	assert.Empty(t, pending.Groups)
	for _, id := range ids {
		u := computePushFriction(t, local, id)
		require.NoError(t, local.UpdateSessionSignals(ctx, id, db.SessionSignalUpdate{Friction: &u}))
	}
	next, err := pusher.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Equal(t, 2, next.SessionsPushed)
	want, err := local.FrictionErrorGroups(ctx, "", 100)
	require.NoError(t, err)
	require.Len(t, want.Groups, 1)
	assert.Equal(t, 2, want.Groups[0].OccurrenceCount)
	assert.Equal(t, 2, want.Groups[0].SessionCount)
	// Both occurrences floor to the exact second, even the one at 999 ns.
	// The coordinate tie-break picks the title and position from groups-a.
	assert.Equal(t, "[friction/error] Bash: "+frictionGroupText("src/item.ts", 17), want.Groups[0].Title)
	assert.Equal(t, []db.FrictionErrorRef{
		{SessionID: "groups-a", MessageOrdinal: 1, CallIndex: 0, OccurredAt: &second},
		{SessionID: "groups-b", MessageOrdinal: 1, CallIndex: 0, OccurredAt: &second},
	}, want.Groups[0].References)
	got, err := store.FrictionErrorGroups(ctx, "", 100)
	require.NoError(t, err)
	assert.Equal(t, want, got)
	legacy, _, err = local.ListFrictionFindings(ctx, db.FrictionFindingFilter{Kind: "error", SessionID: "groups-b"})
	require.NoError(t, err)
	require.Len(t, legacy, 1)
	assert.Equal(t, new(second.Add(999*time.Nanosecond)), legacy[0].OccurredAt)
	repeated, err := pusher.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Zero(t, repeated.SessionsPushed)
}

func TestPGFrictionGroupsTimeTiesAtLimits(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pgURL := testPGSchemaURL(t, "agentsview")
	local := testDB(t)
	pusher, err := New(ctx, pgURL, "agentsview", local, "machine-friction-groups", true, storage.PusherOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = pusher.Close() })
	store, err := NewStore(ctx, pgURL, "agentsview", true)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	// At equal count and microsecond, the lower bucket key wins even if
	// the other group's original latest timestamp had more nanoseconds.
	files := []string{"src/item.ts", "src/other.ts"}
	groupKey := func(file string) string {
		return friction.ErrorGroupKey("claude", "Bash", "tool_result", frictionGroupText(file, 1))
	}
	if groupKey(files[0]) > groupKey(files[1]) {
		files[0], files[1] = files[1], files[0]
	}
	const (
		a = "groups-a"
		b = "groups-b"
		z = "groups-z"
	)
	messages := make(map[string][]db.Message)
	var expected []db.FrictionErrorGroup
	// Exercise adjacent microseconds across the Unix epoch as well.
	latest := time.Unix(0, 0).UTC()
	older := latest.Add(-time.Microsecond)
	offsets := []time.Duration{time.Nanosecond, 999 * time.Nanosecond}
	for i, file := range files {
		offset := i * 100
		top := latest.Add(offsets[i])
		m := frictionGroupMessage(a, file, offset+1, 10, 1, top)
		messages[a] = append(messages[a], m,
			frictionGroupMessage(a, file, offset+2, 11, 1, older.Add(time.Nanosecond)))
		messages[b] = append(messages[b], frictionGroupMessage(b, file, offset+1, 12, 1, older.Add(999*time.Nanosecond)))
		refs := []db.FrictionErrorRef{{SessionID: a, MessageOrdinal: m.Ordinal, OccurredAt: &latest}}
		// 98 more high-time calls, tied exactly across sessions and ordered
		// by ordinal, then call index. The final slot goes to a, not b.
		for ordinal := offset + 1; ordinal <= offset+97; ordinal++ {
			calls := 1
			if ordinal == offset+1 {
				calls = 2
			}
			messages[z] = append(messages[z], frictionGroupMessage(z, file, ordinal, 20, calls, top))
			for call := range calls {
				refs = append(refs, db.FrictionErrorRef{SessionID: z, MessageOrdinal: ordinal, CallIndex: call, OccurredAt: &latest})
			}
		}
		refs = append(refs, db.FrictionErrorRef{SessionID: a, MessageOrdinal: offset + 2, OccurredAt: &older})
		expected = append(expected, db.FrictionErrorGroup{
			GroupKey: groupKey(file), ToolName: "Bash", Title: "[friction/error] Bash: " + frictionGroupText(file, 10),
			OccurrenceCount: 101, SessionCount: 3, References: refs,
		})
	}
	for _, id := range []string{z, b, a} {
		seedFrictionSession(t, local, id)
		require.NoError(t, local.InsertMessages(ctx, messages[id]))
		u := computePushFriction(t, local, id)
		require.NoError(t, local.UpdateSessionSignals(ctx, id, db.SessionSignalUpdate{Friction: &u}))
	}
	pushed, err := pusher.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Equal(t, 3, pushed.SessionsPushed)
	for _, reader := range []db.FrictionErrorGroupReader{local, store} {
		for _, limit := range []int{1, len(expected)} {
			got, err := reader.FrictionErrorGroups(ctx, "", limit)
			require.NoError(t, err)
			assert.Equal(t, db.FrictionErrorGroupReport{Groups: expected[:limit]}, got, "%T limit %d", reader, limit)
		}
	}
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

func computePushFriction(t *testing.T, archive *db.DB, id string) db.SessionFrictionUpdate {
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
