package db

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRecentFileActivityCoveringIndex(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	for _, tc := range []struct{ name, category, project string }{
		{"edits", "", ""},
		{"reads", "Read", ""},
		{"edits_whitespace_project", "", " "},
		{"edits_project", "", "alpha"},
		{"reads_project", "Read", "alpha"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := NormalizeRecentFileActivityParams(RecentFileActivityParams{
				Category: tc.category,
				Project:  tc.project,
			})
			dialect := SQLiteQueryDialect()
			dialect.fileActivityCopy = true
			check := func(query string, args ...any) {
				t.Helper()
				plan := queryPlanOf(t, d, query, args...)
				if strings.TrimSpace(tc.project) != "" {
					assert.Contains(t, plan, "SEARCH s USING INDEX idx_sessions_project")
					assert.Contains(t, plan, "SEARCH tc_idx USING COVERING INDEX idx_tool_calls_session_category")
					assert.Contains(t, plan, "SEARCH tc USING INTEGER PRIMARY KEY")
					assert.NotContains(t, plan, "SCAN tool_calls")
				} else {
					assert.Contains(t, plan, "USING COVERING INDEX idx_tool_call_files_activity")
					assert.Contains(t, plan, "USING COVERING INDEX idx_sessions_file_activity")
				}
				assert.NotRegexp(t, `(SEARCH|SCAN) m\b`, plan)
			}
			_, _, err := ResolveActivityPaths(t.Context(), p, dialect, func(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
				check(q, args...)
				return d.getReader().QueryContext(ctx, q, args...)
			}, nil)
			require.NoError(t, err)
			b := NewQueryBuilder(dialect, 0)
			query := BuildRecentFileActivityQuery(p, b, b.Add(`[["","a","a","a","a"]]`))
			check(query, b.Args()...)

			if strings.TrimSpace(tc.project) == "" {
				dialect.fileActivityCopy = false
				b = NewQueryBuilder(dialect, 0)
				query = BuildRecentFileActivityQuery(p, b, b.Add(`[["","a","a","a","a"]]`))
				plan := queryPlanOf(t, d, query, b.Args()...)
				assert.Contains(t, plan, "USING COVERING INDEX idx_tool_calls_category_file_path")
				assert.Regexp(t, `(?s)SEARCH paths .*SEARCH m USING COVERING INDEX idx_messages_analytics_metadata`, plan)
			}
		})
	}
}

func TestRecentFileActivityWithoutMetadataIndex(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	seedEdit(t, d, "proj", "s1", 1, 0, "config.go", "2026-06-24T10:00:00Z")
	_, err := d.getWriter().Exec(ctx, `DELETE FROM stats WHERE key = 'tool_call_files_v1'; DROP INDEX idx_messages_analytics_metadata`)
	require.NoError(t, err)

	res, err := d.RecentFileActivity(ctx, RecentFileActivityParams{})
	require.NoError(t, err)
	require.Len(t, res.Files, 1)
	assert.Equal(t, "config.go", res.Files[0].FilePath)
}

// Releases before source_subtype built a five-column index that covers this
// query. The older four-column index lacks ordinal.
func TestRecentFileActivityOlderMetadataIndex(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, columns string
		forced        bool
	}{
		{"five columns", "session_id, id, timestamp, model, ordinal", true},
		{"four columns", "session_id, id, timestamp, model", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := testDB(t)
			ctx := t.Context()
			seedEdit(t, d, "proj", "s1", 1, 0, "config.go", "2026-06-24T10:00:00Z")
			_, err := d.getWriter().Exec(ctx, `DELETE FROM stats WHERE key = 'tool_call_files_v1'; DROP INDEX idx_messages_analytics_metadata;
				CREATE INDEX idx_messages_analytics_metadata ON messages(`+tc.columns+`)`)
			require.NoError(t, err)

			res, err := d.RecentFileActivity(ctx, RecentFileActivityParams{})
			require.NoError(t, err)
			require.Len(t, res.Files, 1)

			p := NormalizeRecentFileActivityParams(RecentFileActivityParams{})
			b := NewQueryBuilder(SQLiteQueryDialect(), 0)
			query := BuildRecentFileActivityQuery(p, b, b.Add(`[["proj","","config.go","config.go","config.go"]]`))
			rows, err := queryFileActivity(ctx, d.getReader(), "EXPLAIN QUERY PLAN "+query, b.Args())
			require.NoError(t, err)
			defer rows.Close()
			plan := strings.Join(explainQueryPlanDetails(t, rows), "\n")
			if tc.forced {
				assert.Contains(t, plan, "SEARCH m USING COVERING INDEX idx_messages_analytics_metadata")
			} else {
				assert.NotContains(t, plan, "idx_messages_analytics_metadata")
			}
		})
	}
}

func TestRecentFileActivityPathJoinWithStaleStats(t *testing.T) {
	t.Parallel()
	for _, useCopy := range []bool{false, true} {
		d := testDB(t)
		ctx := t.Context()
		// Before importing many folders with shared filenames, most names were unique.
		table, index, stats := "tool_calls", "idx_tool_calls_category_file_path", "400000 80000 2 1 1 1 1 1"
		if useCopy {
			table, index, stats = "tool_call_files", "idx_tool_call_files_activity", "400000 80000 2 1 1 1 1 1 1"
		}
		_, err := d.getWriter().Exec(ctx, `ANALYZE;
		DELETE FROM sqlite_stat1 WHERE idx = ?;
		INSERT INTO sqlite_stat1(tbl, idx, stat) VALUES
			(?, ?, ?),
			('sessions', 'idx_sessions_project', '16000 4000');
		ANALYZE sqlite_schema;`, index, table, index, stats)
		require.NoError(t, err)
		reader, err := OpenReadOnly(ctx, d.Path())
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, reader.Close()) })

		dialect := SQLiteQueryDialect()
		dialect.fileActivityCopy = useCopy
		b := NewQueryBuilder(dialect, 0)
		p := NormalizeRecentFileActivityParams(RecentFileActivityParams{})
		query := BuildRecentFileActivityQuery(p, b, b.Add(`[["p","/a","main.go","/a/main.go","/a/main.go"]]`))
		plan := queryPlanOf(t, reader, query, b.Args()...)
		assert.Regexp(t, `SEARCH paths USING AUTOMATIC .*INDEX .*project=\? AND cwd=\? AND recorded=\?`, plan, "copy=%t", useCopy)
	}
}

func TestRecentFileActivityMessageUpdatePlan(t *testing.T) {
	t.Parallel()
	w := testDB(t).getWriter()
	ctx := t.Context()
	// Stale statistics can make a session look cheaper than a message.
	_, err := w.Exec(ctx, `ANALYZE;
		DELETE FROM sqlite_stat1 WHERE tbl = 'tool_calls';
		INSERT INTO sqlite_stat1(tbl, idx, stat) VALUES
			('tool_calls', 'idx_tool_calls_session', '400000 2'),
			('tool_calls', 'idx_tool_calls_message', '400000 10');
		ANALYZE sqlite_schema;`)
	require.NoError(t, err)
	var root int
	require.NoError(t, w.QueryRow(ctx, "SELECT rootpage FROM sqlite_schema WHERE name = 'idx_tool_calls_message'").Scan(&root))
	// EXPLAIN QUERY PLAN omits triggers. Inspect the indexes opened by the update.
	rows, err := w.Query(ctx, "EXPLAIN UPDATE messages SET timestamp = ? WHERE id = ?", "2026-06-24T12:00:00Z", 1)
	require.NoError(t, err)
	defer rows.Close()
	var indexes []int
	for rows.Next() {
		var op string
		var page int
		var unused any
		require.NoError(t, rows.Scan(&unused, &op, &unused, &page, &unused, &unused, &unused, &unused))
		if op == "OpenRead" {
			indexes = append(indexes, page)
		}
	}
	require.NoError(t, rows.Err())
	assert.Contains(t, indexes, root, "message update should use idx_tool_calls_message")
}

func TestRecentFileActivityCopy(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	w := d.getWriter()
	exec := func(q string) {
		t.Helper()
		_, err := w.Exec(ctx, q)
		require.NoError(t, err)
	}
	count := func(want int) {
		t.Helper()
		var n int
		require.NoError(t, w.QueryRow(ctx, "SELECT count(*) FROM tool_call_files").Scan(&n))
		require.Equal(t, want, n)
	}
	seedEdit(t, d, "proj", "a", 1, 0, "old.go", "2026-06-24T10:00:00Z")
	seedEdit(t, d, "proj", "b", 1, 0, "other.go", "2026-06-24T11:00:00Z")
	count(2)
	exec(`UPDATE tool_calls SET file_path = 'new.go' WHERE session_id = 'a';
		UPDATE messages SET ordinal = 3, timestamp = '2026-06-24T12:00:00Z' WHERE session_id = 'a'`)
	var path, stamp string
	var ordinal int
	require.NoError(t, w.QueryRow(ctx, "SELECT file_path, ordinal, timestamp FROM tool_call_files WHERE session_id = 'a'").Scan(&path, &ordinal, &stamp))
	assert.Equal(t, "new.go", path)
	assert.Equal(t, 3, ordinal)
	assert.Equal(t, "2026-06-24T12:00:00Z", stamp)

	exec(`DELETE FROM stats WHERE key = 'tool_call_files_v1'; DELETE FROM tool_call_files WHERE session_id = 'a'`)
	before, err := d.RecentFileActivity(ctx, RecentFileActivityParams{})
	require.NoError(t, err)
	require.Len(t, before.Files, 2)
	require.NoError(t, backfillToolCallFilesLocked(ctx, w))
	count(2)
	after, err := d.RecentFileActivity(ctx, RecentFileActivityParams{})
	require.NoError(t, err)
	assert.Equal(t, before, after)
	exec("DELETE FROM tool_calls WHERE session_id = 'a'")
	count(1)
	exec("DELETE FROM sessions WHERE id = 'b'")
	count(0)
}

// seedEdit inserts a session (project, deleted_at NULL), a message (ordinal,
// timestamp), and one Edit tool_call (filePath, callIndex) using the real
// insert paths.
func seedEdit(
	t *testing.T, d *DB,
	project, sessionID string,
	ordinal, callIndex int,
	filePath, ts string,
) {
	t.Helper()
	// UpsertSession is idempotent; call for every seedEdit so the same
	// sessionID can accumulate multiple messages across calls.
	s := Session{
		ID:           sessionID,
		Project:      project,
		Machine:      defaultMachine,
		Agent:        defaultAgent,
		MessageCount: 1,
	}
	require.NoError(t, d.UpsertSession(t.Context(), s), "seedEdit upsertSession %s", sessionID)

	msg := Message{
		SessionID:     sessionID,
		Ordinal:       ordinal,
		Role:          "assistant",
		Content:       "[Edit: " + filePath + "]",
		ContentLength: 10,
		Timestamp:     ts,
		HasToolUse:    true,
		ToolCalls: []ToolCall{
			{
				SessionID: sessionID,
				ToolName:  "Edit",
				Category:  "Edit",
				FilePath:  filePath,
				CallIndex: callIndex,
			},
		},
	}
	require.NoError(t, d.InsertMessages(t.Context(), []Message{msg}), "seedEdit insertMessages %s/%d", sessionID, ordinal)
}

// seedEditTrashed is like seedEdit but marks the session as deleted.
func seedEditTrashed(
	t *testing.T, d *DB,
	project, sessionID string,
	ordinal, callIndex int,
	filePath, ts string,
) {
	t.Helper()
	seedEdit(t, d, project, sessionID, ordinal, callIndex, filePath, ts)
	_, err := d.getWriter().Exec(t.Context(),
		`UPDATE sessions SET deleted_at = ? WHERE id = ?`,
		time.Now().UTC().Format(time.RFC3339), sessionID,
	)
	require.NoError(t, err, "seedEditTrashed mark deleted %s", sessionID)
}

func TestRecentFileActivityProjectFilter(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	seedEdit(t, d, "alpha", "sAlpha", 1, 0, "a.go", "2026-06-24T10:00:00Z")
	seedEdit(t, d, "beta", "sBeta", 1, 0, "b.go", "2026-06-24T10:00:00Z")

	res, err := d.RecentFileActivity(ctx, RecentFileActivityParams{Project: "alpha"})
	require.NoError(t, err)
	require.Len(t, res.Files, 1, "project filter should narrow to alpha only")
	assert.Equal(t, "alpha", res.Files[0].Project)
	assert.Equal(t, "a.go", res.Files[0].FilePath)

	res, err = d.RecentFileActivity(ctx, RecentFileActivityParams{Project: "alpha,beta"})
	require.NoError(t, err)
	require.Len(t, res.Files, 2)
	assert.ElementsMatch(t, []string{"a.go", "b.go"}, []string{res.Files[0].FilePath, res.Files[1].FilePath})

	seedEdit(t, d, ",", "sComma", 1, 0, "comma.go", "2026-06-24T10:00:00Z")
	res, err = d.RecentFileActivity(ctx, RecentFileActivityParams{Project: ","})
	require.NoError(t, err)
	require.Len(t, res.Files, 1)
	assert.Equal(t, ",", res.Files[0].Project)
	assert.Equal(t, "comma.go", res.Files[0].FilePath)

	res, err = d.RecentFileActivity(ctx, RecentFileActivityParams{Project: " "})
	require.NoError(t, err)
	require.Len(t, res.Files, 3)
	assert.ElementsMatch(t, []string{"a.go", "b.go", "comma.go"}, []string{res.Files[0].FilePath, res.Files[1].FilePath, res.Files[2].FilePath})

	// Explicit category + project exercises both ON and WHERE placeholders.
	require.NoError(t, d.InsertMessages(ctx, []Message{{
		SessionID: "sAlpha", Ordinal: 2, Role: "assistant", Content: "[Read: r.go]", ContentLength: 12,
		Timestamp: "2026-06-24T10:05:00Z", HasToolUse: true,
		ToolCalls: []ToolCall{{SessionID: "sAlpha", ToolName: "Read", Category: "Read", FilePath: "r.go", CallIndex: 0}},
	}}))
	res, err = d.RecentFileActivity(ctx, RecentFileActivityParams{Project: "alpha", Category: "Read"})
	require.NoError(t, err)
	require.Len(t, res.Files, 1)
	assert.Equal(t, "alpha", res.Files[0].Project)
	assert.Equal(t, "r.go", res.Files[0].FilePath)

	// Project filters read the copy when it is ready.
	_, err = d.getWriter().Exec(ctx, "DELETE FROM tool_call_files")
	require.NoError(t, err)

	res, err = d.RecentFileActivity(ctx, RecentFileActivityParams{})
	require.NoError(t, err)
	require.Empty(t, res.Files)

	res, err = d.RecentFileActivity(ctx, RecentFileActivityParams{Project: "alpha"})
	require.NoError(t, err)
	require.Empty(t, res.Files)

	// Without tool_call_files_v1, project-filtered queries fall back to tool_calls.
	_, err = d.getWriter().Exec(ctx, "DELETE FROM stats WHERE key = 'tool_call_files_v1'")
	require.NoError(t, err)

	res, err = d.RecentFileActivity(ctx, RecentFileActivityParams{Project: "alpha"})
	require.NoError(t, err)
	require.Len(t, res.Files, 1)
	assert.Equal(t, "alpha", res.Files[0].Project)
	assert.Equal(t, "a.go", res.Files[0].FilePath)
}

func TestRecentFileActivityProjectFilterWithoutSessionCategoryIndex(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	seedEdit(t, d, "alpha", "sAlpha", 1, 0, "a.go", "2026-06-24T10:00:00Z")
	seedEdit(t, d, "beta", "sBeta", 1, 0, "b.go", "2026-06-24T10:00:00Z")

	_, err := d.getWriter().Exec(ctx, "DROP INDEX idx_tool_calls_session_category")
	require.NoError(t, err)

	res, err := d.RecentFileActivity(ctx, RecentFileActivityParams{Project: "alpha"})
	require.NoError(t, err)
	require.Len(t, res.Files, 1)
	assert.Equal(t, "alpha", res.Files[0].Project)
	assert.Equal(t, "a.go", res.Files[0].FilePath)
}

func TestRecentFileActivityResolveActivityPathsNarrowsToPage(t *testing.T) {
	t.Parallel()
	d, ctx := testDB(t), t.Context()
	seedEdit(t, d, "proj", "rel", 1, 0, "pkg/a.go", "2026-06-24T10:00:00Z")
	seedEdit(t, d, "proj", "abs", 1, 0, "/repo/pkg/a.go", "2026-06-24T12:00:00Z")
	seedEdit(t, d, "proj", "second", 1, 0, "/repo/pkg/b.go", "2026-06-24T11:00:00Z")
	seedEdit(t, d, "proj", "older", 1, 0, "/repo/pkg/c.go", "2026-06-24T09:00:00Z")
	seedEdit(t, d, "proj", "tied", 1, 0, "/repo/pkg/d.go", "2026-06-24T09:00:00Z")
	_, err := d.getWriter().Exec(ctx, "UPDATE sessions SET cwd = '/repo' WHERE id = 'rel'")
	require.NoError(t, err)
	dialect := SQLiteQueryDialect()
	dialect.fileActivityCopy = true
	p := NormalizeRecentFileActivityParams(RecentFileActivityParams{Limit: 2})
	resolve := func(params RecentFileActivityParams) ([][5]string, bool) {
		t.Helper()
		var paths [][5]string
		offset, hasMore, err := ResolveActivityPaths(ctx, params, dialect, d.getReader().QueryContext, func(project, cwd, recorded, resolved, display string) error {
			paths = append(paths, [5]string{project, cwd, recorded, resolved, display})
			return nil
		})
		require.NoError(t, err)
		assert.Zero(t, offset)
		assert.True(t, hasMore)
		return paths, hasMore
	}
	second, _ := resolve(RecentFileActivityParams{Limit: 1, Offset: 1})
	assert.ElementsMatch(t, [][5]string{
		{"proj", "", "/repo/pkg/b.go", "/repo/pkg/b.go", "/repo/pkg/b.go"},
	}, second)
	paths, hasMore := resolve(p)
	assert.ElementsMatch(t, [][5]string{
		{"proj", "/repo", "pkg/a.go", "/repo/pkg/a.go", "/repo/pkg/a.go"},
		{"proj", "", "/repo/pkg/a.go", "/repo/pkg/a.go", "/repo/pkg/a.go"},
		{"proj", "", "/repo/pkg/b.go", "/repo/pkg/b.go", "/repo/pkg/b.go"},
	}, paths)

	// Mirrors can lose a file between discovery and ranking.
	_, err = d.getWriter().Exec(ctx, "UPDATE sessions SET deleted_at = '2026-06-24T14:00:00Z' WHERE id = 'second'")
	require.NoError(t, err)
	data, err := json.Marshal(paths)
	require.NoError(t, err)
	b := NewQueryBuilder(dialect, 0)
	query := BuildRecentFileActivityQuery(p, b, b.Add(string(data)))
	rows, err := d.getReader().QueryContext(ctx, query, b.Args()...)
	require.NoError(t, err)
	defer rows.Close()
	page, err := ScanRecentFileActivity(rows, p, hasMore)
	require.NoError(t, err)
	require.Len(t, page.Files, 1)
	assert.True(t, page.HasMore)
}

func TestRecentFileActivityCopyPagingParity(t *testing.T) {
	t.Parallel()
	d, ctx := testDB(t), t.Context()
	// Fractional seconds (including equal instants .31/.310), alias whose newest spelling misses search, and null timestamp.
	seedEdit(t, d, "proj", "s-frac-500", 1, 0, "frac-a.go", "2026-06-24T12:00:02.5Z")
	seedEdit(t, d, "proj", "s-frac-310", 1, 0, "frac-b.go", "2026-06-24T12:00:02.310Z")
	seedEdit(t, d, "proj", "s-frac-031", 1, 0, "frac-c.go", "2026-06-24T12:00:02.31Z")
	seedEdit(t, d, "proj", "s-frac-000", 1, 0, "frac-d.go", "2026-06-24T12:00:02Z")
	seedEdit(t, d, "proj", "s-rel", 1, 0, "../match.go", "2026-06-24T06:00:00Z")
	seedEdit(t, d, "proj", "s-abs", 1, 0, "/proj/match.go", "2026-06-24T11:00:00Z")
	seedEdit(t, d, "proj", "s-rel", 2, 0, "../older-1.go", "2026-06-24T08:00:00Z")
	seedEdit(t, d, "proj", "s-rel", 3, 0, "../older-2.go", "2026-06-24T08:00:00Z")
	seedEdit(t, d, "proj", "s-rel", 4, 0, "../older-3.go", "2026-06-24T07:00:00Z")
	seedEdit(t, d, "proj", "s-rel", 5, 0, "../null-match.go", "")
	_, err := d.getWriter().Exec(ctx, `
		UPDATE sessions SET cwd = '/proj/sub' WHERE id = 's-rel';
		UPDATE messages SET timestamp = NULL WHERE session_id = 's-rel' AND ordinal = 5`)
	require.NoError(t, err)
	var nullTS sql.NullString
	require.NoError(t, d.getWriter().QueryRow(ctx, "SELECT timestamp FROM tool_call_files WHERE session_id = 's-rel' AND file_path = '../null-match.go'").Scan(&nullTS))
	require.False(t, nullTS.Valid)
	collectPages := func(search string) (pages []RecentFileActivityResult) {
		t.Helper()
		for offset := 0; offset < 100; offset += 2 {
			page, err := d.RecentFileActivity(ctx, RecentFileActivityParams{Search: search, Limit: 2, Offset: offset})
			require.NoError(t, err)
			pages = append(pages, page)
			if !page.HasMore {
				return pages
			}
		}
		return pages
	}
	withCopyAll, withCopySearch := collectPages(""), collectPages("../")
	require.GreaterOrEqual(t, len(withCopyAll), 4)
	require.GreaterOrEqual(t, len(withCopySearch), 3)
	require.NotEmpty(t, withCopySearch[0].Files)
	assert.Equal(t, "/proj/match.go", withCopySearch[0].Files[0].FilePath)
	assert.Equal(t, 2, withCopySearch[0].Files[0].CallCount)
	_, err = d.getWriter().Exec(ctx, "DELETE FROM stats WHERE key = 'tool_call_files_v1'")
	require.NoError(t, err)
	assert.Equal(t, collectPages(""), withCopyAll)
	assert.Equal(t, collectPages("../"), withCopySearch)
}

func TestRecentFileActivityConsistentSnapshotOnConcurrentTrash(t *testing.T) {
	t.Parallel()
	d, ctx := testDB(t), t.Context()
	seedEdit(t, d, "proj", "s1", 1, 0, "file-1.go", "2026-06-24T13:00:00Z")
	seedEdit(t, d, "proj", "s2", 1, 0, "file-2.go", "2026-06-24T12:00:00Z")
	res, err := d.recentFileActivity(ctx, RecentFileActivityParams{Limit: 1}, func() {
		_, err := d.getWriter().Exec(ctx, "UPDATE sessions SET deleted_at = '2026-06-24T14:00:00Z' WHERE id = 's1'")
		require.NoError(t, err)
	})
	require.NoError(t, err)
	require.Len(t, res.Files, 1)
	assert.Equal(t, "file-1.go", res.Files[0].FilePath)
	assert.True(t, res.HasMore, "read snapshot must not drop HasMore when a write commits after discovery")
	after, err := d.RecentFileActivity(ctx, RecentFileActivityParams{Limit: 1})
	require.NoError(t, err)
	require.Len(t, after.Files, 1)
	assert.Equal(t, "file-2.go", after.Files[0].FilePath)
}
