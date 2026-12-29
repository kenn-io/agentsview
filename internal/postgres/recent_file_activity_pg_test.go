//go:build pgtest

package postgres

import (
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/analyticsdb"
	"go.kenn.io/agentsview/internal/signals"
)

const reTestSchema = "agentsview_recentedits_test"

func reEnsureSchema(t *testing.T, pgURL string) *sql.DB {
	t.Helper()
	pg, err := Open(t.Context(), pgURL, reTestSchema, true)
	require.NoError(t, err, "Open")
	if takeFreshSchemaCopy(t, pgURL, reTestSchema) {
		return pg
	}
	ctx := t.Context()
	_, err = pg.ExecContext(ctx,
		`DROP SCHEMA IF EXISTS `+reTestSchema+` CASCADE`,
	)
	require.NoError(t, err, "drop schema")
	require.NoError(t, EnsureSchema(ctx, pg, reTestSchema), "EnsureSchema")
	return pg
}

// reInsertSession inserts a session into the test schema.
func reInsertSession(
	t *testing.T, pg *sql.DB,
	id, project, deletedAt string,
) {
	t.Helper()
	var da any
	if deletedAt != "" {
		da = deletedAt
	}
	_, err := pg.ExecContext(t.Context(), `
		INSERT INTO sessions
			(id, machine, project, agent,
			 message_count, user_message_count, deleted_at)
		VALUES ($1, 'test', $2, 'claude', 1, 1, $3::timestamptz)
	`, id, project, da)
	require.NoError(t, err, "insert session %s", id)
}

// reInsertMessage inserts a message and returns its ordinal.
func reInsertMessage(
	t *testing.T, pg *sql.DB,
	sessionID string, ordinal int, ts string,
) {
	t.Helper()
	var tsAny any
	if ts != "" {
		tsAny = ts
	}
	_, err := pg.ExecContext(t.Context(), `
		INSERT INTO messages
			(session_id, ordinal, role, content,
			 timestamp, content_length)
		VALUES ($1, $2, 'assistant', '[Edit]', $3::timestamptz, 6)
	`, sessionID, ordinal, tsAny)
	require.NoError(t, err, "insert message %s/%d", sessionID, ordinal)
}

// reInsertToolCall inserts one tool_call row.
func reInsertToolCall(
	t *testing.T, pg *sql.DB,
	sessionID string, msgOrdinal, callIndex int,
	filePath, category string,
) {
	t.Helper()
	var fp any
	if filePath != "" {
		fp = filePath
	}
	_, err := pg.ExecContext(t.Context(), `
		INSERT INTO tool_calls
			(session_id, tool_name, category, call_index,
			 message_ordinal, file_path)
		VALUES ($1, $5, $5, $2, $3, $4)
	`, sessionID, callIndex, msgOrdinal, fp, category)
	require.NoError(t, err,
		"insert tool_call %s/%d ci=%d fp=%s", sessionID, msgOrdinal, callIndex, filePath)
}

// reSeedEdit seeds one session + message + tool_call in one call.
func reSeedEdit(
	t *testing.T, pg *sql.DB,
	project, sessionID string,
	ordinal, callIndex int,
	filePath, ts string,
) {
	t.Helper()
	reInsertSession(t, pg, sessionID, project, "")
	reInsertMessage(t, pg, sessionID, ordinal, ts)
	reInsertToolCall(t, pg, sessionID, ordinal, callIndex, filePath, "Edit")
}

// reSeedEditTrashed seeds a trashed session.
func reSeedEditTrashed(
	t *testing.T, pg *sql.DB,
	project, sessionID string,
	ordinal, callIndex int,
	filePath, ts string,
) {
	t.Helper()
	deletedAt := time.Now().UTC().Format(time.RFC3339)
	reInsertSession(t, pg, sessionID, project, deletedAt)
	reInsertMessage(t, pg, sessionID, ordinal, ts)
	reInsertToolCall(t, pg, sessionID, ordinal, callIndex, filePath, "Edit")
}

func reNewStore(t *testing.T, pgURL string) *Store {
	t.Helper()
	store, err := NewStore(t.Context(), pgURL, reTestSchema, true)
	require.NoError(t, err, "NewStore")
	return store
}

// reUpsertSession is used when the same sessionID needs multiple messages —
// the INSERT above has no ON CONFLICT, so call this before the second seed.
func reUpsertSession(t *testing.T, pg *sql.DB, id, project string) {
	t.Helper()
	_, err := pg.ExecContext(t.Context(), `
		INSERT INTO sessions
			(id, machine, project, agent,
			 message_count, user_message_count)
		VALUES ($1, 'test', $2, 'claude', 1, 1)
		ON CONFLICT (id) DO NOTHING
	`, id, project)
	require.NoError(t, err, "upsert session %s", id)
}

// reAddMessage adds an additional message + tool_call to an already-inserted
// session (used when building multi-edit scenarios).
func reAddEdit(
	t *testing.T, pg *sql.DB,
	sessionID string, ordinal, callIndex int,
	filePath, ts string,
) {
	t.Helper()
	reInsertMessage(t, pg, sessionID, ordinal, ts)
	reInsertToolCall(t, pg, sessionID, ordinal, callIndex, filePath, "Edit")
}

func TestPGRecentFileActivityCategoryAndSessionCount(t *testing.T) {
	t.Parallel()
	pgURL := testPGSchemaURL(t, reTestSchema)
	pg := reEnsureSchema(t, pgURL)
	t.Cleanup(func() { require.NoError(t, pg.Close()) })

	const path = "config.go"
	reSeedEdit(t, pg, "proj", "first", 1, 0, path, "2026-06-24T10:00:00Z")
	reInsertToolCall(t, pg, "first", 1, 1, path, "Read")
	reInsertToolCall(t, pg, "first", 1, 2, path, "Read")
	reInsertSession(t, pg, "second", "proj", "")
	reInsertMessage(t, pg, "second", 1, "2026-06-24T09:00:00Z")
	reInsertToolCall(t, pg, "second", 1, 0, path, "Read")

	store := reNewStore(t, pgURL)
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	reads, err := store.RecentFileActivity(t.Context(), analyticsdb.RecentFileActivityParams{Category: "Read", MaxCallsPerFile: 1})
	require.NoError(t, err)
	require.Len(t, reads.Files, 1)
	f := reads.Files[0]
	assert.Equal(t, 3, f.CallCount)
	assert.Equal(t, 2, f.SessionCount)
	assert.True(t, f.CallsTruncated)
	require.Len(t, f.Calls, 1)
	assert.Equal(t, "Read", f.Calls[0].Category)
	assert.Equal(t, "first", f.Calls[0].SessionID)
	assert.Equal(t, 2, f.Calls[0].CallIndex)

	edits, err := store.RecentFileActivity(t.Context(), analyticsdb.RecentFileActivityParams{})
	require.NoError(t, err)
	require.Len(t, edits.Files, 1)
	assert.Equal(t, 1, edits.Files[0].CallCount)
	assert.Equal(t, 1, edits.Files[0].SessionCount)
}

// TestPGRecentFileActivityGroupingAndOrdering mirrors TestRecentFileActivityGroupingAndOrdering.
func TestPGRecentFileActivityGroupingAndOrdering(t *testing.T) {
	t.Parallel()
	pgURL := testPGSchemaURL(t, reTestSchema)
	pg := reEnsureSchema(t, pgURL)
	defer pg.Close()
	defer func() {
		_, _ = pg.ExecContext(t.Context(),
			`DROP SCHEMA IF EXISTS `+reTestSchema+` CASCADE`,
		)
	}()
	ctx := t.Context()

	// projA: same session, two messages editing config.go.
	reUpsertSession(t, pg, "sA1", "projA")
	reAddEdit(t, pg, "sA1", 1, 0, "config.go", "2026-06-24T10:00:00Z")
	reAddEdit(t, pg, "sA1", 2, 0, "config.go", "2026-06-24T12:00:00Z")
	// projB: one message editing config.go.
	reSeedEdit(t, pg, "projB", "sB1", 1, 0, "config.go", "2026-06-24T11:00:00Z")

	store := reNewStore(t, pgURL)
	defer store.Close()

	res, err := store.RecentFileActivity(ctx, analyticsdb.RecentFileActivityParams{})
	require.NoError(t, err)
	require.Len(t, res.Files, 2, "same relative path in two projects = 2 rows")
	assert.Equal(t, "projA", res.Files[0].Project)
	assert.Equal(t, "config.go", res.Files[0].FilePath)
	assert.Equal(t, 2, res.Files[0].CallCount)
	assert.Equal(t, "projB", res.Files[1].Project)
	assert.Equal(t, "config.go", res.Files[1].FilePath)
	assert.Equal(t, 1, res.Files[1].CallCount)
	assert.False(t, res.HasMore)
}

// TestPGRecentFileActivityExcludesTrash mirrors TestRecentFileActivityExcludesTrash.
func TestPGRecentFileActivityExcludesTrash(t *testing.T) {
	t.Parallel()
	pgURL := testPGSchemaURL(t, reTestSchema)
	pg := reEnsureSchema(t, pgURL)
	defer pg.Close()
	defer func() {
		_, _ = pg.ExecContext(t.Context(),
			`DROP SCHEMA IF EXISTS `+reTestSchema+` CASCADE`,
		)
	}()
	ctx := t.Context()

	reSeedEdit(t, pg, "proj", "sLive", 1, 0, "main.go", "2026-06-24T10:00:00Z")
	reSeedEditTrashed(t, pg, "proj", "sDead", 1, 0, "deleted.go", "2026-06-24T11:00:00Z")

	store := reNewStore(t, pgURL)
	defer store.Close()

	res, err := store.RecentFileActivity(ctx, analyticsdb.RecentFileActivityParams{})
	require.NoError(t, err)
	require.Len(t, res.Files, 1, "trashed session's edits must be excluded")
	assert.Equal(t, "main.go", res.Files[0].FilePath)
}

// TestPGRecentFileActivityProjectFilter mirrors TestRecentFileActivityProjectFilter.
func TestPGRecentFileActivityProjectFilter(t *testing.T) {
	t.Parallel()
	pgURL := testPGSchemaURL(t, reTestSchema)
	pg := reEnsureSchema(t, pgURL)
	defer pg.Close()
	defer func() {
		_, _ = pg.ExecContext(t.Context(),
			`DROP SCHEMA IF EXISTS `+reTestSchema+` CASCADE`,
		)
	}()
	ctx := t.Context()

	reSeedEdit(t, pg, "alpha", "sAlpha", 1, 0, "a.go", "2026-06-24T10:00:00Z")
	reSeedEdit(t, pg, "beta", "sBeta", 1, 0, "b.go", "2026-06-24T10:00:00Z")

	store := reNewStore(t, pgURL)
	defer store.Close()

	res, err := store.RecentFileActivity(ctx, analyticsdb.RecentFileActivityParams{Project: "alpha"})
	require.NoError(t, err)
	require.Len(t, res.Files, 1, "project filter should narrow to alpha only")
	assert.Equal(t, "alpha", res.Files[0].Project)
	assert.Equal(t, "a.go", res.Files[0].FilePath)
}

// TestPGRecentFileActivitySearchFilter mirrors TestRecentFileActivitySearchFilter.
func TestPGRecentFileActivitySearchFilter(t *testing.T) {
	t.Parallel()
	pgURL := testPGSchemaURL(t, reTestSchema)
	pg := reEnsureSchema(t, pgURL)
	defer pg.Close()
	defer func() {
		_, _ = pg.ExecContext(t.Context(),
			`DROP SCHEMA IF EXISTS `+reTestSchema+` CASCADE`,
		)
	}()
	ctx := t.Context()

	reSeedEdit(t, pg, "proj", "s1", 1, 0, "internal/db/Recent.go", "2026-06-24T10:00:00Z")
	reSeedEdit(t, pg, "proj", "s2", 1, 0, "internal/server/handler.go", "2026-06-24T09:00:00Z")
	reSeedEdit(t, pg, "proj", "s3", 1, 0, "x/a_b.go", "2026-06-24T08:00:00Z")
	reSeedEdit(t, pg, "proj", "s4", 1, 0, "x/axb.go", "2026-06-24T07:00:00Z")
	reSeedEdit(t, pg, "other", "s5", 1, 0, "internal/db/Recent.go", "2026-06-24T06:00:00Z")

	store := reNewStore(t, pgURL)
	defer store.Close()

	// Case-insensitive substring over the full path (ILIKE), across projects.
	res, err := store.RecentFileActivity(ctx, analyticsdb.RecentFileActivityParams{Search: "recent"})
	require.NoError(t, err)
	require.Len(t, res.Files, 2, "matches Recent.go in both projects case-insensitively")

	// Matches a directory segment, not just the basename.
	res, err = store.RecentFileActivity(ctx, analyticsdb.RecentFileActivityParams{Search: "server/"})
	require.NoError(t, err)
	require.Len(t, res.Files, 1)
	assert.Equal(t, "internal/server/handler.go", res.Files[0].FilePath)

	// Underscores are literal, not wildcards (db.EscapeLikePattern + ESCAPE).
	res, err = store.RecentFileActivity(ctx, analyticsdb.RecentFileActivityParams{Search: "a_b"})
	require.NoError(t, err)
	require.Len(t, res.Files, 1, "escaped underscore matches literally, not as a wildcard")
	assert.Equal(t, "x/a_b.go", res.Files[0].FilePath)

	// Project and search compose.
	res, err = store.RecentFileActivity(ctx, analyticsdb.RecentFileActivityParams{Project: "proj", Search: "recent"})
	require.NoError(t, err)
	require.Len(t, res.Files, 1, "project and search both apply")
	assert.Equal(t, "proj", res.Files[0].Project)
}

// TestPGRecentFileActivityTruncationAndHasMore mirrors TestRecentFileActivityTruncationAndHasMore.
func TestPGRecentFileActivityTruncationAndHasMore(t *testing.T) {
	t.Parallel()
	pgURL := testPGSchemaURL(t, reTestSchema)
	pg := reEnsureSchema(t, pgURL)
	defer pg.Close()
	defer func() {
		_, _ = pg.ExecContext(t.Context(),
			`DROP SCHEMA IF EXISTS `+reTestSchema+` CASCADE`,
		)
	}()
	ctx := t.Context()

	reSeedEdit(t, pg, "proj", "s1", 1, 0, "a.go", "2026-06-24T10:00:00Z")
	reSeedEdit(t, pg, "proj", "s2", 1, 0, "b.go", "2026-06-24T09:00:00Z")
	reSeedEdit(t, pg, "proj", "s3", 1, 0, "c.go", "2026-06-24T08:00:00Z")

	store := reNewStore(t, pgURL)
	defer store.Close()

	res, err := store.RecentFileActivity(ctx, analyticsdb.RecentFileActivityParams{Limit: 2})
	require.NoError(t, err)
	assert.Len(t, res.Files, 2, "only Limit files should be returned")
	assert.True(t, res.HasMore, "HasMore should be true when more files exist")

	// Second edit on a.go => CallsTruncated when MaxCallsPerFile=1.
	reUpsertSession(t, pg, "s1", "proj")
	reAddEdit(t, pg, "s1", 2, 0, "a.go", "2026-06-24T11:00:00Z")

	res2, err := store.RecentFileActivity(ctx, analyticsdb.RecentFileActivityParams{MaxCallsPerFile: 1})
	require.NoError(t, err)
	var found bool
	for _, f := range res2.Files {
		if f.FilePath == "a.go" {
			assert.True(t, f.CallsTruncated, "a.go has 2 edits, MaxCallsPerFile=1 => truncated")
			assert.Len(t, f.Calls, 1, "only 1 edit inlined")
			found = true
		}
	}
	assert.True(t, found, "a.go should appear in result")
}

// TestPGRecentFileActivityNullTimestampsSortLast mirrors TestRecentFileActivityNullTimestampsSortLast.
func TestPGRecentFileActivityNullTimestampsSortLast(t *testing.T) {
	t.Parallel()
	pgURL := testPGSchemaURL(t, reTestSchema)
	pg := reEnsureSchema(t, pgURL)
	defer pg.Close()
	defer func() {
		_, _ = pg.ExecContext(t.Context(),
			`DROP SCHEMA IF EXISTS `+reTestSchema+` CASCADE`,
		)
	}()
	ctx := t.Context()

	reSeedEdit(t, pg, "proj", "sReal", 1, 0, "real.go", "2026-06-24T10:00:00Z")
	// Empty ts → NULL timestamp in both message and tool_call.
	reSeedEdit(t, pg, "proj", "sNull", 1, 0, "null.go", "")

	store := reNewStore(t, pgURL)
	defer store.Close()

	res, err := store.RecentFileActivity(ctx, analyticsdb.RecentFileActivityParams{})
	require.NoError(t, err)
	require.Len(t, res.Files, 2, "both files should appear")
	assert.Equal(t, "real.go", res.Files[0].FilePath, "timestamped file first")
	assert.Equal(t, "null.go", res.Files[1].FilePath, "null-timestamp file last")
}

// TestPGRecentFileActivityTieByCallIndex mirrors TestRecentFileActivityTieByCallIndex.
func TestPGRecentFileActivityTieByCallIndex(t *testing.T) {
	t.Parallel()
	pgURL := testPGSchemaURL(t, reTestSchema)
	pg := reEnsureSchema(t, pgURL)
	defer pg.Close()
	defer func() {
		_, _ = pg.ExecContext(t.Context(),
			`DROP SCHEMA IF EXISTS `+reTestSchema+` CASCADE`,
		)
	}()
	ctx := t.Context()

	// Insert session and one message.
	reUpsertSession(t, pg, "sTie", "proj")
	ts := "2026-06-24T10:00:00Z"
	reInsertMessage(t, pg, "sTie", 1, ts)
	// Two tool_calls at same ordinal with different call_index.
	reInsertToolCall(t, pg, "sTie", 1, 0, "tie.go", "Edit")
	reInsertToolCall(t, pg, "sTie", 1, 1, "tie.go", "Edit")

	store := reNewStore(t, pgURL)
	defer store.Close()

	res, err := store.RecentFileActivity(ctx, analyticsdb.RecentFileActivityParams{MaxCallsPerFile: 5})
	require.NoError(t, err)
	require.Len(t, res.Files, 1)
	require.Len(t, res.Files[0].Calls, 2, "both edits inlined")
	assert.Equal(t, 1, res.Files[0].Calls[0].CallIndex,
		"higher call_index ranks first")
	assert.Equal(t, 0, res.Files[0].Calls[1].CallIndex)
}

func TestPGRecentFileActivityFingerprint(t *testing.T) {
	t.Parallel()
	pgURL := testPGSchemaURL(t, reTestSchema)
	pg := reEnsureSchema(t, pgURL)
	t.Cleanup(func() { require.NoError(t, pg.Close()) })
	reSeedEdit(t, pg, "proj", "s1", 1, 0, "a.go", "2026-06-24T10:00:00Z")
	reInsertToolCall(t, pg, "s1", 1, 1, "a.go", "Edit")
	reAddEdit(t, pg, "s1", 2, 0, "a.go", "2026-06-24T11:00:00Z")
	_, err := pg.ExecContext(t.Context(), `UPDATE tool_calls SET tool_use_id = 'same', input_json = CASE WHEN message_ordinal = 2 THEN '{"text":"three"}' WHEN call_index = 1 THEN '{"text":"two"}' ELSE '{"text":"one"}' END`)
	require.NoError(t, err)
	store := reNewStore(t, pgURL)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	res, err := store.RecentFileActivity(t.Context(), analyticsdb.RecentFileActivityParams{})
	require.NoError(t, err)
	require.Len(t, res.Files, 1)
	require.Len(t, res.Files[0].Calls, 3)
	calls := res.Files[0].Calls
	assert.Equal(t, "same", calls[0].ToolUseID)
	assert.Equal(t, calls[0].ToolUseID, calls[1].ToolUseID)
	assert.Equal(t, (signals.ToolCallRow{ToolName: "Edit", InputJSON: `{"text":"three"}`}).Fingerprint(), calls[0].CallFingerprint)
	assert.Equal(t, (signals.ToolCallRow{ToolName: "Edit", InputJSON: `{"text":"two"}`}).Fingerprint(), calls[1].CallFingerprint)
	assert.Equal(t, (signals.ToolCallRow{ToolName: "Edit", InputJSON: `{"text":"one"}`}).Fingerprint(), calls[2].CallFingerprint)
	assert.NotEqual(t, calls[0].CallFingerprint, calls[1].CallFingerprint)
}

func TestPGRecentFileActivityRecordedDirectories(t *testing.T) {
	t.Parallel()
	url := testPGSchemaURL(t, reTestSchema)
	pg := reEnsureSchema(t, url)
	defer pg.Close()
	reSeedEdit(t, pg, "proj", "one", 1, 0, "a.go", "2026-06-24T10:00:00Z")
	reSeedEdit(t, pg, "proj", "two", 1, 0, "a.go", "2026-06-24T11:00:00Z")
	reSeedEdit(t, pg, "proj", "absolute", 1, 0, "/proj/one/a.go", "2026-06-24T12:00:00Z")
	_, err := pg.ExecContext(t.Context(), "UPDATE sessions SET cwd = '/proj/' || id")
	require.NoError(t, err)
	store := reNewStore(t, url)
	defer store.Close()
	res, err := store.RecentFileActivity(t.Context(), analyticsdb.RecentFileActivityParams{Search: "/proj/", Project: "proj"})
	require.NoError(t, err)
	require.Len(t, res.Files, 2)
	assert.Equal(t, "/proj/one/a.go", res.Files[0].FilePath)
	assert.Equal(t, 2, res.Files[0].SessionCount)
	assert.Len(t, res.Files[0].Calls, 2)
	assert.Equal(t, "/proj/two/a.go", res.Files[1].FilePath)
}

func TestPGRecentFileActivityPagePaths(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	url := testPGSchemaURL(t, reTestSchema)
	pg := reEnsureSchema(t, url)
	defer pg.Close()
	reInsertSession(t, pg, "edits", "proj", "")
	_, err := pg.ExecContext(ctx, "UPDATE sessions SET cwd = '/proj/sub'")
	require.NoError(t, err)
	for i, edit := range []struct{ path, ts string }{
		{"../a.go", "2026-06-24T10:00:00Z"},
		{"/proj/a.go", "2026-06-24T12:00:00Z"},
		{"../b.go", "2026-06-24T11:00:00.31Z"},
		{"../c.go", "2026-06-24T11:00:00.310Z"},
		{"../d.go", "2026-06-24T11:00:00Z"},
	} {
		reAddEdit(t, pg, "edits", i, 0, edit.path, edit.ts)
	}
	store := reNewStore(t, url)
	defer store.Close()

	var paths []string
	offset, hasMore, err := analyticsdb.ResolveActivityPaths(ctx, analyticsdb.RecentFileActivityParams{Limit: 1}, db.PostgresQueryDialect(), pg.QueryContext, func(_, _, recorded, _, _ string) error {
		paths = append(paths, recorded)
		return nil
	})
	require.NoError(t, err)
	assert.True(t, hasMore)
	assert.Zero(t, offset)
	assert.ElementsMatch(t, []string{"../a.go", "/proj/a.go"}, paths)

	p := analyticsdb.RecentFileActivityParams{Limit: 200, Search: "../"}
	all, err := store.RecentFileActivity(ctx, p)
	require.NoError(t, err)
	require.Len(t, all.Files, 4)
	assert.Equal(t, "/proj/a.go", all.Files[0].FilePath)
	assert.Len(t, all.Files[0].Calls, 2)

	p.Limit = 2
	var files []analyticsdb.FileActivity
	for p.Offset = 0; p.Offset < len(all.Files); p.Offset += p.Limit {
		page, err := store.RecentFileActivity(ctx, p)
		require.NoError(t, err)
		assert.Equal(t, p.Offset+p.Limit < len(all.Files), page.HasMore)
		files = append(files, page.Files...)
	}
	assert.Equal(t, all.Files, files)
}

func TestPGRecentFileActivityPageWithoutTimestamps(t *testing.T) {
	t.Parallel()
	url := testPGSchemaURL(t, reTestSchema)
	pg := reEnsureSchema(t, url)
	defer pg.Close()
	reSeedEdit(t, pg, "proj", "a", 5, 0, "z.go", "")
	reSeedEdit(t, pg, "proj", "b", 1, 0, "y.go", "")
	reAddEdit(t, pg, "b", 2, 0, "x.go", "")
	reInsertToolCall(t, pg, "b", 2, 1, "a.go", "Edit")

	for i, want := range []string{"a.go", "x.go", "y.go", "z.go"} {
		var paths []string
		p := analyticsdb.RecentFileActivityParams{Limit: 1, Offset: i}
		offset, more, err := analyticsdb.ResolveActivityPaths(t.Context(), p, db.PostgresQueryDialect(), pg.QueryContext, func(_, _, recorded, _, _ string) error {
			paths = append(paths, recorded)
			return nil
		})
		require.NoError(t, err)
		assert.Equal(t, []string{want}, paths)
		assert.Zero(t, offset)
		assert.Equal(t, i < 3, more)
	}
}
