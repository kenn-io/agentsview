//go:build chtest

package clickhouse

import (
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/clickhouse/chtest"
	"go.kenn.io/agentsview/internal/db"
)

// seedTextIndexSessions writes one session per body, newest first, each
// holding its body in one message.
func seedTextIndexSessions(t *testing.T, conn *sql.DB, bodies ...string) {
	t.Helper()
	for i, body := range bodies {
		id := fmt.Sprintf("s%d", i+1)
		ended := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC).Add(-time.Duration(i) * time.Hour)
		_, err := conn.ExecContext(t.Context(), `INSERT INTO sessions (id, project, machine, agent, started_at, ended_at, created_at, message_count, user_message_count, push_version)
			VALUES (?, 'project', 'machine', 'claude', ?, ?, ?, 2, 2, 1)`, id, ended, ended, ended)
		require.NoError(t, err)
		insertTextIndexMessage(t, conn, id, body, 1)
	}
}

func insertTextIndexMessage(t *testing.T, conn *sql.DB, session, body string, version int) {
	t.Helper()
	_, err := conn.ExecContext(t.Context(), `INSERT INTO messages (id, session_id, ordinal, role, content, timestamp, content_length, is_system, push_version)
		VALUES (1, ?, 0, 'user', ?, toDateTime64('2026-01-01 00:00:00', 6, 'UTC'), length(?), false, ?)`, session, body, body, version)
	require.NoError(t, err)
}

func matchedSessions(t *testing.T, store *Store, f db.ContentSearchFilter) []string {
	t.Helper()
	page, err := store.SearchContent(t.Context(), f)
	require.NoError(t, err)
	ids := []string{}
	for _, m := range page.Matches {
		ids = append(ids, m.SessionID)
	}
	return ids
}

func TestTextIndexSearch(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dsn, database := chtest.FreshDatabase(t)
	target := Target{URL: dsn, Database: database}
	require.NoError(t, EnsureSchema(ctx, target))
	conn := chtest.Open(t, dsn, database)
	seedTextIndexSessions(t, conn,
		"abc bcd",                      // every piece of "abcd", not the text
		"abc then bcd",                 // as above
		"replaced abcd",                // the current row no longer has it
		"xABCDx",                       // s4
		"old abcd",                     // s5
		"alpha beta gamma",             // s6
		"gamma, then beta, then ALPHA", // s7
		"alphabet betas gammas",        // s8
		"beta alone",                   // s9
		"ΟΔΟΣΑ CAFÉ",                   // s10
		"50% off_sale",                 // s11
		`it\'s ? $1 @p \\ done`,        // s12
	)
	insertTextIndexMessage(t, conn, "s3", "nothing here", 2)
	store, err := NewStore(ctx, target)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	ready, err := store.textIndexesReady(ctx)
	require.NoError(t, err)
	require.True(t, ready)

	for _, tc := range []struct {
		name string
		f    db.ContentSearchFilter
		want []string
	}{
		{"widens past false candidates", db.ContentSearchFilter{Pattern: "abcd", Limit: 1}, []string{"s4"}},
		{"second page", db.ContentSearchFilter{Pattern: "abcd", Limit: 1, Cursor: 1}, []string{"s5"}},
		{"page past the end", db.ContentSearchFilter{Pattern: "abcd", Limit: 1, Cursor: 9}, []string{}},
		{"exact text, then every word, then fewer", db.ContentSearchFilter{Pattern: "alpha beta"}, []string{"s6", "s7", "s8", "s9"}},
		{"page across ranks", db.ContentSearchFilter{Pattern: "alpha beta", Limit: 2, Cursor: 1}, []string{"s7", "s8"}},
		{"fts words", db.ContentSearchFilter{Pattern: "gamma alpha", Mode: "fts"}, []string{"s6", "s7", "s8"}},
		{"regex", db.ContentSearchFilter{Pattern: `ab+cd\b`, Mode: "regex"}, []string{"s5"}},
		{"regex page", db.ContentSearchFilter{Pattern: `(?i)abcd`, Mode: "regex", Limit: 1, Cursor: 1}, []string{"s5"}},
		{"case folds beyond ASCII", db.ContentSearchFilter{Pattern: "café"}, []string{"s10"}},
		{"sigma is scanned", db.ContentSearchFilter{Pattern: "ΟΔΟΣ"}, []string{"s10"}},
		{"wildcards are literal", db.ContentSearchFilter{Pattern: "0% off_s"}, []string{"s11"}},
		{"short text is scanned", db.ContentSearchFilter{Pattern: "0%"}, []string{"s11"}},
		{"SQL syntax is literal", db.ContentSearchFilter{Pattern: `\'s ? $1 @p \\ d`, Sources: []string{"tool_input", "thinking", "messages"}}, []string{"s12"}},
		{"SQL syntax in a regex", db.ContentSearchFilter{Pattern: `\\'s \? \$1`, Mode: "regex"}, []string{"s12"}},
		{"session filter", db.ContentSearchFilter{Pattern: "abcd", ExcludeSessionIDs: []string{"s4"}}, []string{"s5"}},
		{"hybrid keywords", db.ContentSearchFilter{Pattern: "alpha gamma", Mode: "hybrid", KeywordOnly: true}, []string{"s6", "s7", "s8"}},
		{"no match", db.ContentSearchFilter{Pattern: "absent text"}, []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, matchedSessions(t, store, tc.f))
		})
	}
}

// A mirror from before the text indexes keeps answering searches while they
// are built, and uses them once every part has them.
func TestTextIndexUpgrade(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dsn, database := chtest.FreshDatabase(t)
	target := Target{URL: dsn, Database: database}
	require.NoError(t, EnsureSchema(ctx, target))
	conn := chtest.Open(t, dsn, database)
	for _, spec := range mirrorTables {
		for _, index := range spec.textIndexes {
			_, err := conn.ExecContext(ctx, "ALTER TABLE "+spec.name+" DROP INDEX "+index.name)
			require.NoError(t, err)
		}
	}
	_, err := conn.ExecContext(ctx, "DELETE FROM sync_metadata WHERE startsWith(key, ?)", textIndexReadyKeyBase)
	require.NoError(t, err)
	seedTextIndexSessions(t, conn, "stored before the upgrade")
	store, err := NewStore(ctx, target)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	ready := func() bool {
		ok, err := store.textIndexesReady(ctx)
		require.NoError(t, err)
		return ok
	}
	search := db.ContentSearchFilter{Pattern: "upgrade"}
	assert.False(t, ready())

	// Stopping merges holds the index build back.
	_, err = conn.ExecContext(ctx, "SYSTEM STOP MERGES messages")
	require.NoError(t, err)
	require.NoError(t, EnsureSchemaOn(ctx, conn))
	insertTextIndexMessage(t, conn, "s1", "stored during the upgrade", 2)
	assert.False(t, ready())
	assert.Equal(t, []string{"s1"}, matchedSessions(t, store, search))

	_, err = conn.ExecContext(ctx, "SYSTEM START MERGES messages")
	require.NoError(t, err)
	require.Eventually(t, ready, time.Minute, 20*time.Millisecond)
	assert.Equal(t, []string{"s1"}, matchedSessions(t, store, search))

	require.NoError(t, EnsureSchemaOn(ctx, conn))
	var builds int
	require.NoError(t, conn.QueryRowContext(ctx, `SELECT toInt64(uniqExact(mutation_id)) FROM system.mutations
		WHERE database = currentDatabase() AND table = 'messages' AND command LIKE '%MATERIALIZE INDEX%'`).Scan(&builds))
	assert.Equal(t, 1, builds, "a later schema setup must not rebuild the indexes")
}
