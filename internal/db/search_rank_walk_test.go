package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type tierQueryCounter struct {
	messageRowsQuerier
	queries int
}

func (q *tierQueryCounter) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	q.queries++
	return q.messageRowsQuerier.QueryContext(ctx, query, args...)
}

// The rank walk must return the pages that ranking every match returns.
// Compare fallback ranking with pages served by the walk for sessions with
// tied and distinct ranks, many tied matches, and title-only matches that
// follow every message match.
func TestSearchRankWalkMatchesFullRanking(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	seed := func(id, title string, contents ...string) {
		t.Helper()
		insertSession(t, d, id, "proj", func(s *Session) {
			s.FirstMessage = new(title)
			s.EndedAt = new(fmt.Sprintf("2026-05-%02dT12:00:00Z", 1+len(id)%28))
		})
		var msgs []Message
		for i, content := range contents {
			msgs = append(msgs, userMsg(id, i, content))
		}
		insertMessages(t, d, msgs...)
	}
	for i := range 100 {
		seed(fmt.Sprintf("tie-%03d", i), "untitled", "intro", "deploy the handler", "middle", "deploy the handler")
	}
	for i := range 10 {
		seed(fmt.Sprintf("varied-%02d", i), "untitled",
			"handler "+strings.Repeat("word ", i), strings.Repeat("filler ", 3)+"handler")
	}
	for i := range 3 {
		seed(fmt.Sprintf("title-%d", i), "the handler title", "nothing relevant")
	}
	// Equal ranks resolve to the lowest ordinal even when that message was
	// stored, and so read, after its tie.
	for i := range 3 {
		id := fmt.Sprintf("late-%d", i)
		insertSession(t, d, id, "proj", func(s *Session) { s.FirstMessage = new("untitled") })
		insertMessages(t, d, userMsg(id, 5, "handler"))
		insertMessages(t, d, userMsg(id, 2, "handler"))
	}

	walk, _, err := walkSearchRanks(ctx, d.getReader(), "messages_fts", "messages_fts.rendered MATCH ?", []any{`"handler"`}, 2, math.MinInt64)
	require.NoError(t, err)
	require.NotNil(t, walk, "the walk must serve a page with distinct ranks")
	assert.False(t, walk.complete)

	walk, _, err = walkSearchRanks(ctx, d.getReader(), "messages_fts", "messages_fts.rendered MATCH ?", []any{`"deploy"`}, 1, math.MinInt64)
	require.NoError(t, err)
	require.NotNil(t, walk, "the walk must finish the tie group for one session")
	assert.True(t, walk.complete)
	assert.Len(t, walk.best, 100)

	origMaxSessions := searchRankWalkMaxSessions
	t.Cleanup(func() { searchRankWalkMaxSessions = origMaxSessions })
	for _, query := range []string{"handler", "deploy"} {
		// Force the fallback query to rank every match.
		searchRankWalkMaxSessions = 0
		full, err := d.Search(ctx, SearchFilter{Query: query, Limit: 500})
		searchRankWalkMaxSessions = origMaxSessions
		require.NoError(t, err)
		for _, limit := range []int{1, 2, 7, 50} {
			var walked []SearchResult
			for cursor := 0; ; cursor += limit {
				got, err := d.Search(ctx, SearchFilter{Query: query, Limit: limit, Cursor: cursor})
				require.NoError(t, err)
				walked = append(walked, got.Results...)
				if got.NextCursor == 0 {
					break
				}
			}
			assert.Equal(t, full.Results, walked, "%s limit %d", query, limit)
			if query == "handler" {
				require.Len(t, walked, 116, "limit %d", limit)
				assert.Equal(t, -1, walked[len(walked)-1].Ordinal, "title-only rows come last")
			}
		}
	}
}

func TestSearchRankWalkTiers(t *testing.T) {
	// Mutates package-level searchTierMatches; keep this test serial.
	origTier := searchTierMatches
	searchTierMatches = 16
	t.Cleanup(func() { searchTierMatches = origTier })

	d := testDB(t)
	ctx := t.Context()
	tx, err := d.getWriter().BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, fmt.Sprintf(`
	INSERT INTO sessions(id,project) VALUES ('session-0','proj'),('session-1','proj'),('session-2','proj'),('session-3','proj'),('session-4','proj'),('session-5','proj'),('session-6','proj'),('title','proj'),('boundary','proj'),('eligible','proj'),('eligible-old','proj'),('eligible-edge','proj'),('deleted','proj'),('image','proj'),('message-0','proj'),('message-1','proj'),('message-2','proj');
 UPDATE sessions SET first_message='tiers title' WHERE id='title';
 UPDATE sessions SET started_at='2026-06-15T00:00:00Z', ended_at='2026-06-15T01:00:00Z';
 UPDATE sessions SET project='other', started_at='2026-05-15T00:00:00Z', ended_at='2026-05-15T01:00:00Z' WHERE id IN ('session-3','session-4','session-5');
 UPDATE sessions SET deleted_at='2026-01-01' WHERE id='deleted';
 INSERT INTO messages(session_id,ordinal,role,content) VALUES
 ('session-0',0,'user','boundaryword tiers tiers tiers tiers tiers tiers tiers tiers tiers tiers tiers tiers tiers tiers tiers tiers tiers tiers tiers tiers'),
 ('session-1',0,'user','boundaryword tiers tiers tiers tiers tiers tiers tiers tiers tiers tiers tiers tiers tiers tiers tiers tiers tiers tiers tiers tiers'),
 ('session-2',0,'user','boundaryword tiers filler filler filler filler filler filler filler filler filler filler filler filler filler filler filler filler filler filler filler filler');
 WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<%[1]d)
 INSERT INTO messages(session_id,ordinal,role,content) SELECT 'session-6',i,'user','boundaryword tiers filler filler filler filler filler filler filler filler filler filler filler filler filler filler filler filler filler filler filler filler' FROM n;
 INSERT INTO messages(session_id,ordinal,role,content) VALUES
 ('session-3',0,'user','boundaryword tiers filler filler filler filler filler filler filler filler filler filler filler filler filler filler filler filler filler filler filler filler'),
 ('session-4',0,'user','tiers filler filler filler filler filler filler filler filler filler filler filler filler filler filler filler filler filler filler filler filler'),
 ('session-5',0,'user','tiers filler filler filler filler filler filler filler filler filler filler filler filler filler filler filler filler filler filler filler filler'),
 ('session-6',0,'user','tiers filler filler filler filler filler filler filler filler filler filler filler filler filler filler filler filler filler filler filler filler'),
 ('title',0,'user','other');
	INSERT INTO messages(session_id,ordinal,role,content) VALUES ('eligible-old',0,'user','eligibleword eligibleword eligibleword eligibleword eligibleword');
	WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM n WHERE i<4)
 INSERT INTO messages(session_id,ordinal,role,content) SELECT 'eligible',i,'user','eligibleword' FROM n;
	INSERT INTO messages(session_id,ordinal,role,content) VALUES ('eligible-edge',0,'user','eligibleword eligibleword eligibleword eligibleword eligibleword');
	WITH RECURSIVE n(i) AS (SELECT 5 UNION ALL SELECT i+1 FROM n WHERE i<%[2]d)
	INSERT INTO messages(session_id,ordinal,role,content) SELECT 'eligible',i,'user','eligibleword' FROM n;
 WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM n WHERE i<5)
 INSERT INTO messages(session_id,ordinal,role,content,is_system) SELECT CASE WHEN i<2 THEN 'deleted' ELSE 'eligible' END,%[3]d+i,'user','eligibleword',CASE WHEN i>=2 THEN 1 ELSE 0 END FROM n;
 INSERT INTO messages(session_id,ordinal,role,content,is_system) VALUES ('deleted',100,'user','smallword',0),('eligible',100,'user','smallword',1),('eligible-edge',100,'user','smallword',0);
 INSERT INTO messages(session_id,ordinal,role,content) VALUES ('image',0,'user','other'),('message-0',0,'user','imageword');
 WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<%[4]d)
 INSERT INTO messages(session_id,ordinal,role,content) SELECT 'message-2',i,'user','imageword' FROM n;
 INSERT INTO messages(session_id,ordinal,role,content) VALUES ('message-1',0,'user','imageword'),('message-2',0,'user','imageword');
 INSERT INTO tool_calls(message_id,session_id,tool_name,category) SELECT id,'image','tool','other' FROM messages WHERE session_id='image';
 INSERT INTO image_text_cache(id,image_hash,processor,provider,model,revision,text,succeeded) VALUES(-1,'hash','processor','provider','model','revision','imageword imageword imageword',1);
 INSERT INTO image_text_occurrences(session_id,call_id,image_index,image_hash) SELECT 'image',id,0,'hash' FROM tool_calls WHERE session_id='image';`,
		searchTierMatches-4, searchTierMatches, searchTierMatches+1, searchTierMatches-2))
	require.NoError(t, err)
	require.NoError(t, tx.Commit())

	t.Run("too few newest sessions", func(t *testing.T) {
		d.readOnly = true // Bypass the search cache while changing the walk limit.
		t.Cleanup(func() { d.readOnly = false })
		origMaxSessions := searchRankWalkMaxSessions
		t.Cleanup(func() { searchRankWalkMaxSessions = origMaxSessions })
		for _, filter := range []SearchFilter{
			{Query: "imageword", Limit: 4},
			{Query: "tiers", Limit: 8},
		} {
			searchRankWalkMaxSessions = 0
			want, err := d.Search(ctx, filter)
			require.NoError(t, err)
			searchRankWalkMaxSessions = 10
			got, retry, _, err := d.searchAttempt(ctx, filter, false, 1)
			require.NoError(t, err)
			assert.False(t, retry)
			assert.Equal(t, want, got)
			page, err := d.Search(ctx, filter)
			require.NoError(t, err)
			assert.Equal(t, want, page)
			ids := make([]string, 0, len(page.Results))
			for _, result := range page.Results {
				ids = append(ids, result.SessionID)
			}
			if filter.Query == "imageword" {
				assert.Contains(t, ids, "image")
				assert.Contains(t, ids, "message-0")
			} else {
				assert.Contains(t, ids, "title")
			}
		}
	})

	t.Run("pages", func(t *testing.T) {
		for _, limit := range []int{1, 2, 7} {
			var results []SearchResult
			for cursor := 0; ; cursor += limit {
				page, err := d.Search(ctx, SearchFilter{Query: "tiers", Limit: limit, Cursor: cursor})
				require.NoError(t, err)
				results = append(results, page.Results...)
				if page.NextCursor == 0 {
					break
				}
			}
			require.Len(t, results, 8)
			seen := map[string]bool{}
			for i, result := range results {
				assert.False(t, seen[result.SessionID])
				seen[result.SessionID] = true
				if i < 4 {
					assert.Contains(t, []string{"session-3", "session-4", "session-5", "session-6"}, result.SessionID)
				}
			}
			assert.Equal(t, "title", results[7].SessionID)
		}
	})
	t.Run("filtered tiers", func(t *testing.T) {
		for _, filter := range []SearchFilter{
			{Query: "tiers", Limit: 1, Project: "proj"},
			{Query: "tiers", Limit: 1, DateFrom: "2026-06-01", DateTo: "2026-06-30"},
		} {
			page, err := d.Search(ctx, filter)
			require.NoError(t, err)
			require.Len(t, page.Results, 1)
			assert.Contains(t, []string{"session-0", "session-1"}, page.Results[0].SessionID)
		}
	})
	t.Run("boundary", func(t *testing.T) {
		_, err := d.getWriter().ExecContext(ctx, `CREATE VIRTUAL TABLE test_fts USING fts5(content, rendered); INSERT INTO test_fts(rowid, content, rendered) SELECT id, content, content FROM messages`)
		require.NoError(t, err)
		check := func(table, match string, expectedQueries int, expectedFloor int64) {
			t.Helper()
			q := &tierQueryCounter{messageRowsQuerier: d.getReader()}
			floor, err := searchTierFloor(ctx, q, table, match, `"boundaryword"`, match, []any{`"boundaryword"`}, nil)
			require.NoError(t, err)
			assert.Equal(t, expectedFloor, floor)
			assert.Equal(t, expectedQueries, q.queries)
		}
		for _, table := range []string{"messages_fts", "test_fts"} {
			for _, match := range []string{"messages_fts.rendered MATCH ?", "messages_fts MATCH ?"} {
				check(table, match, 1, math.MinInt64)
			}
		}
		_, err = d.getWriter().ExecContext(ctx, `INSERT INTO messages(session_id,ordinal,role,content) VALUES ('boundary',65536,'user','boundaryword')`)
		require.NoError(t, err)
		t.Cleanup(func() {
			_, err := d.getWriter().ExecContext(ctx, `DELETE FROM messages WHERE session_id='boundary'; DROP TABLE test_fts`)
			assert.NoError(t, err)
		})
		_, err = d.getWriter().ExecContext(ctx, `INSERT INTO test_fts(rowid, content, rendered) SELECT id, content, content FROM messages WHERE session_id='boundary'`)
		require.NoError(t, err)
		var oldest int64
		require.NoError(t, d.getReader().QueryRowContext(ctx, `SELECT min(id) FROM messages WHERE content LIKE '%boundaryword%'`).Scan(&oldest))
		for _, table := range []string{"messages_fts", "test_fts"} {
			for _, match := range []string{"messages_fts.rendered MATCH ?", "messages_fts MATCH ?"} {
				check(table, match, 2, oldest+1)
			}
		}
	})
	t.Run("posting upper bound includes ineligible matches", func(t *testing.T) {
		for _, tc := range []struct {
			match, filter string
			filterArgs    []any
		}{
			{`messages_fts.rendered MATCH ?`, ``, nil},
			{`messages_fts MATCH ?`, ` AND s2.project = ?`, []any{"other"}},
			{`messages_fts.rendered MATCH ?`, ` AND s2.started_at >= ?`, []any{"2026-07-01"}},
		} {
			args := append([]any{`"eligibleword"`}, tc.filterArgs...)
			where := tc.match + ` AND s2.deleted_at IS NULL AND m2.is_system = 0` + tc.filter
			q := &tierQueryCounter{messageRowsQuerier: d.getReader()}
			floor, err := searchTierFloor(ctx, q, "messages_fts", tc.match, `"eligibleword"`, where, args, nil)
			require.NoError(t, err)
			assert.Equal(t, 2, q.queries)
			if len(args) > 1 {
				assert.Equal(t, int64(math.MinInt64), floor)
			} else {
				var cutoff int64
				require.NoError(t, d.getReader().QueryRowContext(ctx, `SELECT m.id FROM messages m JOIN sessions s ON s.id=m.session_id WHERE m.content LIKE '%eligibleword%' AND s.deleted_at IS NULL AND m.is_system=0 ORDER BY m.id DESC LIMIT 1 OFFSET ?`, searchTierMatches).Scan(&cutoff))
				assert.Equal(t, cutoff+1, floor)
			}
		}
	})
	t.Run("eligible", func(t *testing.T) {
		page, err := d.Search(ctx, SearchFilter{Query: "eligibleword", Limit: 1})
		require.NoError(t, err)
		require.Len(t, page.Results, 1)
		assert.Equal(t, "eligible-edge", page.Results[0].SessionID)
	})
	t.Run("small posting list excludes hidden and deleted matches", func(t *testing.T) {
		q := &tierQueryCounter{messageRowsQuerier: d.getReader()}
		floor, err := searchTierFloor(ctx, q, "messages_fts", `messages_fts.rendered MATCH ?`, `"smallword"`, `messages_fts.rendered MATCH ? AND s2.deleted_at IS NULL AND m2.is_system = 0`, []any{`"smallword"`}, nil)
		require.NoError(t, err)
		assert.Equal(t, int64(math.MinInt64), floor)
		assert.Equal(t, 1, q.queries)
		page, err := d.Search(ctx, SearchFilter{Query: "smallword", Limit: 1})
		require.NoError(t, err)
		require.Len(t, page.Results, 1)
		assert.Equal(t, "eligible-edge", page.Results[0].SessionID)
	})
	t.Run("small posting list filtered pages", func(t *testing.T) {
		_, err := d.getWriter().ExecContext(ctx, `
			INSERT INTO sessions(id, project, started_at, ended_at, deleted_at) VALUES
			('page-a', 'pages', '2026-06-01', '2026-06-03', NULL),
			('page-b', 'pages', '2026-06-01', '2026-06-02', NULL),
			('page-c', 'pages', '2026-06-01', '2026-06-01', NULL),
			('page-other', 'other', '2026-06-01', '2026-06-04', NULL),
			('page-old', 'pages', '2026-05-01', '2026-05-02', NULL),
			('page-deleted', 'pages', '2026-06-01', '2026-06-05', '2026-06-06'),
			('page-hidden', 'pages', '2026-06-01', '2026-06-06', NULL);
			INSERT INTO messages(session_id, ordinal, role, content, is_system) VALUES
			('page-a', 0, 'user', 'pageword alpha', 0),
			('page-b', 0, 'user', 'pageword bravo', 0),
			('page-c', 0, 'user', 'pageword charl', 0),
			('page-other', 0, 'user', 'pageword other', 0),
			('page-old', 0, 'user', 'pageword older', 0),
			('page-deleted', 0, 'user', 'pageword delet', 0),
			('page-hidden', 0, 'user', 'pageword hidde', 1),
			('page-a', 1, 'user', 'pageword pageword pageword', 1)`)
		require.NoError(t, err)
		q := &tierQueryCounter{messageRowsQuerier: d.getReader()}
		floor, err := searchTierFloor(ctx, q, "messages_fts", `messages_fts.rendered MATCH ?`, `"pageword"`, `messages_fts.rendered MATCH ? AND s2.deleted_at IS NULL AND m2.is_system = 0 AND s2.project = ? AND s2.started_at >= ?`, []any{`"pageword"`, "pages", "2026-06-01"}, nil)
		require.NoError(t, err)
		assert.Equal(t, int64(math.MinInt64), floor)
		assert.Equal(t, 1, q.queries)

		filter := SearchFilter{Query: "pageword", Project: "pages", DateFrom: "2026-06-01", DateTo: "2026-06-30", Limit: 1}
		for i, want := range []struct{ id, snippet string }{
			{"page-a", "<mark>pageword</mark> alpha"}, {"page-b", "<mark>pageword</mark> bravo"}, {"page-c", "<mark>pageword</mark> charl"},
		} {
			page, err := d.Search(ctx, filter)
			require.NoError(t, err)
			require.Len(t, page.Results, 1)
			assert.Equal(t, want.id, page.Results[0].SessionID)
			assert.Equal(t, want.snippet, page.Results[0].Snippet)
			if i < 2 {
				require.Equal(t, i+1, page.NextCursor)
			} else {
				assert.Zero(t, page.NextCursor)
			}
			filter.Cursor = page.NextCursor
		}
	})
	t.Run("image tier", func(t *testing.T) {
		page, err := d.Search(ctx, SearchFilter{Query: "imageword", Limit: 1})
		require.NoError(t, err)
		require.Len(t, page.Results, 1)
		assert.Equal(t, "message-1", page.Results[0].SessionID)
		page, err = d.Search(ctx, SearchFilter{Query: "imageword", Limit: 10})
		require.NoError(t, err)
		require.Len(t, page.Results, 4)
		var ids []string
		for _, result := range page.Results {
			ids = append(ids, result.SessionID)
		}
		assert.Equal(t, []string{"message-1", "message-2", "image", "message-0"}, ids)
	})
}

// Record the page query so its SQLite plan can be checked without production hooks.
type rankPageConnector struct {
	base  driver.Driver
	dsn   string
	query string
	args  []any
}

func (c *rankPageConnector) Driver() driver.Driver { return c.base }
func (c *rankPageConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.base.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &rankPageConn{SQLiteConn: conn.(*sqlite3.SQLiteConn), recorder: c}, nil
}

type rankPageConn struct {
	*sqlite3.SQLiteConn
	recorder *rankPageConnector
}

func (c *rankPageConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if strings.Contains(query, "page AS MATERIALIZED") {
		c.recorder.query = query
		c.recorder.args = nil
		for _, arg := range args {
			c.recorder.args = append(c.recorder.args, arg.Value)
		}
	}
	return c.SQLiteConn.QueryContext(ctx, query, args)
}

func TestSearchRankWalkTierOverflow(t *testing.T) {
	oldTier, oldMax := searchTierMatches, searchRankWalkMaxSessions
	searchTierMatches = 8
	t.Cleanup(func() { searchTierMatches, searchRankWalkMaxSessions = oldTier, oldMax })
	d := testDB(t)
	ctx := t.Context()
	for i := range 12 {
		id := fmt.Sprintf("overflow-%02d", i)
		insertSession(t, d, id, "proj", func(s *Session) {
			s.StartedAt = new("2026-06-15T00:00:00Z")
			s.EndedAt = new("2026-06-15T01:00:00Z")
		})
		insertMessages(t, d, userMsg(id, 0, "overflowword same text"))
	}
	d.readOnly = true // Bypass the search cache while changing the walk limit.
	t.Cleanup(func() { d.readOnly = false })
	original := d.rawReader()
	recorder := &rankPageConnector{base: original.Driver(), dsn: makeDSN(d.Path(), true)}
	reader := sql.OpenDB(recorder)
	reader.SetMaxOpenConns(1)
	d.reader.Store(reader)
	t.Cleanup(func() { d.reader.Store(original); assert.NoError(t, reader.Close()) })
	for _, tc := range []struct {
		name   string
		filter SearchFilter
		max    int
	}{
		{"first page", SearchFilter{Query: "overflowword", Limit: 1}, 2},
		{"third page", SearchFilter{Query: "overflowword", Limit: 1, Cursor: 2}, 4},
		{"project", SearchFilter{Query: "overflowword", Limit: 1, Project: "proj"}, 2},
		{"date", SearchFilter{Query: "overflowword", Limit: 1, DateFrom: "2026-06-01", DateTo: "2026-06-30"}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			searchRankWalkMaxSessions = 0
			want, err := d.Search(ctx, tc.filter)
			require.NoError(t, err)
			searchRankWalkMaxSessions = tc.max
			recorder.query = ""
			got, err := d.Search(ctx, tc.filter)
			require.NoError(t, err)
			assert.Equal(t, want, got)
			require.NotEmpty(t, recorder.query, "overflow must use the page query")
			rows, err := reader.QueryContext(ctx, "EXPLAIN QUERY PLAN "+recorder.query, recorder.args...)
			require.NoError(t, err)
			plan := strings.Join(explainQueryPlanDetails(t, rows), "\n")
			require.NoError(t, rows.Close())
			// FTS5's > constraint seeks to the lower rowid bound.
			assert.Contains(t, plan, "SCAN messages_fts VIRTUAL TABLE INDEX 0:M1>")
			var floor int64
			require.NoError(t, reader.QueryRowContext(ctx, `SELECT id + 1 FROM messages WHERE content LIKE '%overflowword%' ORDER BY id DESC LIMIT 1 OFFSET ?`, searchTierMatches).Scan(&floor))
			assert.Contains(t, recorder.args, floor)
		})
	}
}
