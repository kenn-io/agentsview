//go:build chtest

package clickhouse

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/clickhouse/chtest"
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
		for _, table := range []string{"messages", "tool_calls", "tool_result_events"} {
			_, key := publicationKey(table)
			old := table + "_v13_writer_test"
			_, err := conn.ExecContext(ctx, "CREATE TABLE "+old+" AS "+table+" ENGINE = ReplacingMergeTree(push_version) ORDER BY ("+strings.Join(key[:len(key)-1], ", ")+")")
			require.NoError(t, err)
			_, err = conn.ExecContext(ctx, "ALTER TABLE "+old+" DROP COLUMN publication")
			require.NoError(t, err)
			_, err = conn.ExecContext(ctx, "INSERT INTO "+old+" SELECT * EXCEPT (publication) FROM "+table)
			require.NoError(t, err)
			_, err = conn.ExecContext(ctx, "EXCHANGE TABLES "+old+" AND "+table)
			require.NoError(t, err)
			_, err = conn.ExecContext(ctx, "DROP TABLE "+old+" SYNC")
			require.NoError(t, err)
		}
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

func TestPublicationGenerationsStayBounded(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, target := seedFixture(t)
	s := newTestSync(t, local, target, storage.PusherOptions{})
	_, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	conn := chtest.Open(t, target.URL, target.Database)
	for i := 0; i < 20; i++ {
		growSession(t, local, fixtureAlphaID, fmt.Sprintf("append %d", i), "2026-01-11T00:10:00.000Z")
		_, err = s.Push(ctx, false, nil)
		require.NoError(t, err)
		var count uint64
		require.NoError(t, conn.QueryRowContext(ctx, "SELECT length(kept_versions) FROM sessions WHERE id = ?", fixtureAlphaID).Scan(&count))
		require.LessOrEqual(t, count, uint64(16), "append %d", i)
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
