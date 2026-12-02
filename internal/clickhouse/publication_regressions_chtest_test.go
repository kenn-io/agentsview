//go:build chtest

package clickhouse

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/clickhouse/chtest"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/storage"
)

func TestFuturePublicationSchemaRefused(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	s := newTestSync(t, local, target, storage.PusherOptions{})
	_, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	conn := chtest.Open(t, target.URL, target.Database)
	require.NoError(t, writeMetadata(ctx, conn, map[string]string{schemaVersionKey: "15"}))
	_, err = NewStore(ctx, target)
	require.Error(t, err)
	require.Error(t, EnsureSchemaOn(ctx, conn))
	// A push whose schema step already ran checks the marker again.
	growSession(t, local, fixtureAlphaID, "new message", "2026-01-11T00:10:00.000Z")
	_, err = s.Push(ctx, false, nil)
	require.Error(t, err)
	meta, err := readMetadata(ctx, conn, schemaVersionKey)
	require.NoError(t, err)
	require.Equal(t, "15", meta[schemaVersionKey])
}

func TestPublicationSchemaWithoutTableExchange(t *testing.T) {
	t.Parallel()
	dsn, database := chtest.FreshDatabaseOn(t, chtest.NoExchangeServerURL(t))
	conn := chtest.Open(t, dsn, database)
	require.NoError(t, EnsureSchemaOn(t.Context(), conn))
	require.NoError(t, EnsureSchemaOn(t.Context(), conn))
}

func TestPublicationRetryAfterCleanupWithInsertDeduplication(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, s, conn := changedOnlyFixture(t)
	for _, table := range []string{"messages", "tool_calls", "tool_result_events", "usage_messages"} {
		_, err := conn.ExecContext(ctx, "ALTER TABLE "+table+" MODIFY SETTING non_replicated_deduplication_window = 100")
		require.NoError(t, err)
	}
	growSession(t, local, fixtureBetaID, "new message", "2026-01-11T00:10:00.000Z")
	failed := false
	s.hooks = &pushHooks{afterUsageSnapshots: func([]db.Session) error {
		if !failed {
			failed = true
			return errors.New("transient refusal")
		}
		return nil
	}}
	result, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	require.True(t, failed)
	require.Zero(t, result.Errors)
	store := newTestStore(t, conn, s.target)
	messages, err := store.GetAllMessages(ctx, fixtureBetaID)
	require.NoError(t, err)
	require.Len(t, messages, 2)
	require.Equal(t, "new message", messages[1].Content)
}

func TestPublicationRetryDoesNotRestoreRemovedPin(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, s, conn := changedOnlyFixture(t)
	messages, err := local.GetAllMessages(ctx, fixtureBetaID)
	require.NoError(t, err)
	other, err := local.GetAllMessages(ctx, fixtureAlphaID)
	require.NoError(t, err)
	_, err = local.PinMessage(ctx, fixtureAlphaID, other[0].ID, nil)
	require.NoError(t, err)
	_, err = local.PinMessage(ctx, fixtureBetaID, messages[0].ID, nil)
	require.NoError(t, err)
	growSession(t, local, fixtureBetaID, "new message", "2026-01-11T00:10:00.000Z")
	failed := false
	s.hooks = &pushHooks{afterUsageSnapshots: func([]db.Session) error {
		if !failed {
			failed = true
			if err := local.UnpinMessage(ctx, fixtureBetaID, messages[0].ID); err != nil {
				return err
			}
			return errors.New("transient refusal")
		}
		return nil
	}}
	result, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	require.True(t, failed)
	require.Zero(t, result.Errors)
	require.Zero(t, chtest.Count(t, conn, "pinned_messages", "session_id = ?", fixtureBetaID))
}

func TestRefusedPublicationKeepsRecentEditsAndModelFilter(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store, s, local := newPushedStore(t)
	before, err := store.RecentEdits(ctx, db.RecentEditsParams{})
	require.NoError(t, err)
	require.Len(t, before.Files, 1)
	session, err := local.GetSessionFull(ctx, fixtureAlphaID)
	require.NoError(t, err)
	messages, err := local.GetAllMessages(ctx, fixtureAlphaID)
	require.NoError(t, err)
	messages[1].Content = "replacement"
	messages[1].Model = "unpublished-model"
	_, err = local.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{Session: *session, Messages: messages, ReplaceMessages: true, DataVersion: 1}})
	require.NoError(t, err)
	s.hooks = &pushHooks{
		afterUsageSnapshots:      func([]db.Session) error { return errors.New("refused") },
		beforePublicationCleanup: func() error { return errors.New("cleanup failed") },
	}
	result, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Positive(t, result.Errors)
	t.Run("recent edits", func(t *testing.T) {
		after, err := store.RecentEdits(ctx, db.RecentEditsParams{})
		require.NoError(t, err)
		require.Equal(t, before, after)
	})
	t.Run("model filter", func(t *testing.T) {
		signals, err := store.GetAnalyticsSignals(ctx, db.AnalyticsFilter{Model: "unpublished-model", Timezone: "UTC"})
		require.NoError(t, err)
		require.Zero(t, signals.ScoredSessions+signals.UnscoredSessions)
	})
}

func TestOldWriterKeepsPublishedRowsAfterRefusal(t *testing.T) {
	t.Parallel()
	for _, upgraded := range []bool{false, true} {
		t.Run(fmt.Sprintf("upgraded=%t", upgraded), func(t *testing.T) {
			t.Parallel()
			testOldWriterKeepsPublishedRows(t, upgraded)
		})
	}
}

func testOldWriterKeepsPublishedRows(t *testing.T, upgraded bool) {
	t.Helper()
	ctx := t.Context()
	local, target := seedFixture(t)
	s := newTestSync(t, local, target, storage.PusherOptions{})
	_, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	conn := chtest.Open(t, target.URL, target.Database)
	if upgraded {
		restoreVersion13Tables(t, conn, []string{"messages", "tool_calls", "tool_result_events"})
		require.NoError(t, writeMetadata(ctx, conn, map[string]string{schemaVersionKey: "13"}))
		require.NoError(t, EnsureSchemaOn(ctx, conn))
	}
	store, err := NewStore(ctx, target)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	before, err := store.GetAllMessages(ctx, fixtureAlphaID)
	require.NoError(t, err)
	require.Len(t, before, 2)
	var version uint64
	require.NoError(t, conn.QueryRowContext(ctx, "SELECT rows_version FROM sessions WHERE id = ?", fixtureAlphaID).Scan(&version))
	for _, v := range []uint64{version + 1, version + 2} {
		for _, table := range []string{"messages", "tool_calls", "tool_result_events"} {
			columns, err := storedColumns(ctx, conn, table)
			require.NoError(t, err)
			var oldColumns []string
			for _, c := range columns {
				if c != "publication" {
					oldColumns = append(oldColumns, c)
				}
			}
			list := strings.Join(oldColumns, ", ")
			_, err = conn.ExecContext(ctx, "INSERT INTO "+table+" ("+list+") SELECT * EXCEPT (publication) REPLACE (? AS push_version) FROM published_"+table+" WHERE session_id = ?", v, fixtureAlphaID)
			require.NoError(t, err)
		}
		if v == version+1 {
			_, err = conn.ExecContext(ctx, "INSERT INTO sessions SELECT * REPLACE (? AS push_version, ? AS rows_version, ? AS content_version) FROM sessions WHERE id = ?", v, v, v, fixtureAlphaID)
			require.NoError(t, err)
		}
	}
	for _, table := range []string{"messages", "tool_calls", "tool_result_events"} {
		_, err = conn.ExecContext(ctx, "OPTIMIZE TABLE "+table+" FINAL")
		require.NoError(t, err)
	}
	after, err := store.GetAllMessages(ctx, fixtureAlphaID)
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestPublicationAppendAfterManyPushesWritesOnlyNewRows(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	s := newTestSync(t, local, target, storage.PusherOptions{})
	_, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	for i := 0; i < 20; i++ {
		growSession(t, local, fixtureAlphaID, fmt.Sprintf("append %d", i), "2026-01-11T00:10:00.000Z")
		result, err := s.Push(ctx, false, nil)
		require.NoError(t, err)
		require.Equal(t, 1, result.MessagesPushed, "append %d", i)
	}
	store, err := NewStore(ctx, target)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	got, err := store.GetAllMessages(ctx, fixtureAlphaID)
	require.NoError(t, err)
	want, err := local.GetAllMessages(ctx, fixtureAlphaID)
	require.NoError(t, err)
	require.Len(t, got, len(want))
	for i := range want {
		require.Equal(t, want[i].Content, got[i].Content)
	}
	require.Equal(t, "clickhouse result", got[1].ToolCalls[0].ResultContent)
	require.Equal(t, "clickhouse result", got[1].ToolCalls[0].ResultEvents[0].Content)
}
