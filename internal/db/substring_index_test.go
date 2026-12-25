package db

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"log"
	"math/rand/v2"
	"path/filepath"
	"regexp"
	"regexp/syntax"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"go.kenn.io/agentsview/internal/config"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document/ocr"
)

func dropToolSubstringIndexForTest(t *testing.T, d *DB) {
	t.Helper()
	for _, stmt := range dropToolSubstringSQL() {
		_, err := d.getWriter().ExecContext(t.Context(), stmt)
		require.NoError(t, err)
	}
	_, err := d.getWriter().ExecContext(t.Context(), "DELETE FROM stats WHERE key=?", toolSubstringStateKey)
	require.NoError(t, err)
}

func TestToolSubstringSynchronousBuildReportsProgress(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "archive.db")
	d := testDBAtPath(t, path, "source")
	seedSearchSession(t, d, "s", "project", [][2]string{{"assistant", "running"}})
	_, err := d.getWriter().ExecContext(ctx, `INSERT INTO tool_calls(message_id,session_id,tool_name,category,input_json)
 SELECT id,session_id,'Read','Read','needle' FROM messages WHERE session_id='s'`)
	require.NoError(t, err)
	dropToolSubstringIndexForTest(t, d)
	require.NoError(t, d.Close())

	var output bytes.Buffer
	previousWriter := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previousWriter) })
	var details []string
	d, err = OpenWithProgress(ctx, path, config.ArchiveContentFull, func(progress OpenProgress) {
		details = append(details, progress.Detail)
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	assert.Contains(t, details, "Building tool search index")
	assert.Contains(t, output.String(), "building SQLite tool search index")
	assert.Len(t, substringHits(t, d, ContentSearchFilter{Pattern: "needle", Sources: []string{"tool_input"}, Limit: 10}), 1)
}

func TestToolSubstringReadOnlyScansWhenIndexModuleUnavailable(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "archive.db")
	d := testDBAtPath(t, path, "source")
	t.Cleanup(func() { _ = d.Close() })
	seedSearchSession(t, d, "s", "project", [][2]string{{"assistant", "running"}})
	_, err := d.getWriter().ExecContext(ctx, `INSERT INTO tool_calls(message_id,session_id,tool_name,category,input_json,result_content)
 SELECT id,session_id,'Read','Read','needle input','needle result' FROM messages WHERE session_id='s'`)
	require.NoError(t, err)
	_, err = d.getWriter().ExecContext(ctx, `INSERT INTO tool_result_events(session_id,tool_call_message_ordinal,tool_use_id,source,status,content,content_length,event_index)
 VALUES('s',0,'','stdout','success','needle event',12,0)`)
	require.NoError(t, err)
	require.NoError(t, d.Close())

	// Simulate an unavailable tool index module; the message FTS tables remain available.
	raw, err := sql.Open("sqlite3", makeDSN(path, false))
	require.NoError(t, err)
	t.Cleanup(func() { _ = raw.Close() })
	for _, stmt := range []string{
		"PRAGMA writable_schema=ON",
		`UPDATE sqlite_master SET sql=replace(sql, 'USING fts5(', 'USING fts5_absent(') WHERE name IN ('tool_input_trigram_fts','tool_result_trigram_fts','tool_event_trigram_fts')`,
		"PRAGMA writable_schema=OFF",
	} {
		_, err = raw.ExecContext(ctx, stmt)
		require.NoError(t, err)
	}
	require.NoError(t, raw.Close())
	reader, err := OpenReadOnly(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reader.Close()) })
	hits := substringHits(t, reader, ContentSearchFilter{Pattern: "needle", Sources: []string{"tool_input", "tool_result"}, Limit: 10})
	assert.Len(t, hits, 3)
}

type substringHit struct {
	Location string
	Ordinal  int
}

type countedRows struct {
	steps *atomic.Int64
	count int64
}

func (a *countedRows) Step()       { a.steps.Add(1); a.count++ }
func (a *countedRows) Done() int64 { return a.count }

func TestToolSubstringSelectivityBoundsSizing(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	seedSearchSession(t, d, "s", "project", [][2]string{{"assistant", "running"}})
	_, err := d.getWriter().ExecContext(ctx, `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<100)
 INSERT INTO tool_calls(message_id,session_id,tool_name,category,input_json,result_content)
 SELECT m.id,m.session_id,'Read','Read',CASE WHEN i=1 THEN 'needle' WHEN i<=6 THEN 'review agent' ELSE 'other' END,CASE WHEN i=1 THEN 'needle' ELSE 'other' END FROM messages m,n WHERE m.session_id='s'`)
	require.NoError(t, err)
	_, err = d.getWriter().ExecContext(ctx, `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<100)
 INSERT INTO tool_result_events(session_id,tool_call_message_ordinal,tool_use_id,source,status,content,content_length,event_index)
 SELECT 's',0,'','stdout','success',CASE WHEN i=1 THEN 'needle' ELSE 'other' END,6,i FROM n`)
	require.NoError(t, err)
	reader := d.rawReader()
	reader.SetMaxOpenConns(1)
	conn, err := reader.Conn(ctx)
	require.NoError(t, err)
	var steps atomic.Int64
	require.NoError(t, conn.Raw(func(raw any) error {
		return raw.(*diagnosticReaderConn).RegisterAggregator("count", func() *countedRows { return &countedRows{steps: &steps} }, true)
	}))
	require.NoError(t, conn.Close())
	for _, source := range []string{"tool_input", "tool_result"} {
		steps.Store(0)
		f := ContentSearchFilter{Pattern: "needle", Sources: []string{source}}
		candidates, err := testSubstringCandidates(t, d, ctx, f, []string{f.Pattern})
		require.NoError(t, err)
		if source == "tool_input" {
			require.NotEmpty(t, candidates.toolInput.sql)
			assert.LessOrEqual(t, steps.Load(), int64(5))
		} else {
			require.NotEmpty(t, candidates.toolResult.sql)
			require.NotEmpty(t, candidates.toolEvent.sql)
			assert.LessOrEqual(t, steps.Load(), int64(10))
		}
	}
	steps.Store(0)
	f := ContentSearchFilter{Pattern: "review agent", Sources: []string{"tool_input"}}
	snapshot, err := d.BeginMessageSnapshot(ctx)
	require.NoError(t, err)
	candidates, err := d.substringCandidates(ctx, snapshot.tx, f, [][]string{{f.Pattern}}, 2, 64, 4)
	require.NoError(t, err)
	require.NotEmpty(t, candidates.toolInput.sql)
	// Sizing must inspect much less than the 100-row scope.
	require.Less(t, steps.Load(), int64(50))
	require.NoError(t, snapshot.Close())
}

func TestToolSubstringGrowthRespectsKnownScope(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	seedSearchSession(t, d, "local", "local", [][2]string{{"assistant", "running"}})
	seedSearchSession(t, d, "remote", "remote", [][2]string{{"assistant", "running"}})
	_, err := d.getWriter().ExecContext(ctx, `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<30)
INSERT INTO tool_calls(message_id,session_id,tool_name,category,input_json,result_content)
SELECT m.id,m.session_id,'Read','Read',CASE WHEN m.session_id='local' AND i<=6 THEN 'needle' ELSE 'other' END,CASE WHEN m.session_id='remote' OR i<=5 THEN 'needle' ELSE 'other' END FROM messages m,n WHERE m.session_id='remote' OR i<=20`)
	require.NoError(t, err)
	f := ContentSearchFilter{Pattern: "needle", Project: "local", Sources: []string{"tool_input", "tool_result"}, Limit: 2}
	snapshot, err := d.BeginMessageSnapshot(ctx)
	require.NoError(t, err)
	defer snapshot.Close()
	_, err = d.substringCandidates(ctx, snapshot.tx, f, [][]string{{f.Pattern}}, 2, 64, 4)
	require.NoError(t, err)
	var cached int
	require.NoError(t, snapshot.tx.QueryRowContext(ctx, "SELECT count(*) FROM content_sub_cands_tr").Scan(&cached))
	require.Equal(t, 6, cached)
}

func TestToolSubstringGrowthCountsScopeBeforeFill(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	seedSearchSession(t, d, "local", "local", [][2]string{{"assistant", "running"}})
	seedSearchSession(t, d, "remote", "remote", [][2]string{{"assistant", "running"}})
	_, err := d.getWriter().ExecContext(ctx, `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<20)
INSERT INTO tool_calls(message_id,session_id,tool_name,category,input_json)
SELECT m.id,m.session_id,'Read','Read',CASE WHEN m.session_id='remote' OR i<=2 THEN 'needle' ELSE 'other' END FROM messages m,n WHERE m.session_id='remote' OR i<=10`)
	require.NoError(t, err)
	f := ContentSearchFilter{Pattern: "needle", Project: "local", Sources: []string{"tool_input"}, Limit: 1}
	snapshot, err := d.BeginMessageSnapshot(ctx)
	require.NoError(t, err)
	defer snapshot.Close()
	_, err = d.substringCandidates(ctx, snapshot.tx, f, [][]string{{f.Pattern}}, 1, 64, 1)
	require.NoError(t, err)
	var cached int
	require.NoError(t, snapshot.tx.QueryRowContext(ctx, "SELECT count(*) FROM content_sub_cands_ti").Scan(&cached))
	require.Equal(t, 3, cached)
}

func TestToolSubstringSelectivityThreshold(t *testing.T) {
	for _, tc := range []struct {
		name       string
		rows       int
		wantInput  bool
		wantResult bool
	}{
		{"below quarter", 3, false, false},
		{"at quarter", 4, true, false},
		{"below quarter for two matches", 7, true, false},
		{"at quarter for two matches", 8, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			seedSearchSession(t, d, "s", "project", [][2]string{{"assistant", "running"}})
			_, err := d.getWriter().ExecContext(ctx, `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<?)
 INSERT INTO tool_calls(message_id,session_id,tool_name,category,input_json,result_content)
 SELECT m.id,m.session_id,'Read','Read',CASE WHEN i=1 THEN 'needle' ELSE 'other' END,CASE WHEN i<=2 THEN 'needle' ELSE 'other' END FROM messages m,n WHERE m.session_id='s'`, tc.rows)
			require.NoError(t, err)
			f := ContentSearchFilter{Pattern: "needle", Sources: []string{"tool_input", "tool_result"}}
			candidates, err := testSubstringCandidates(t, d, ctx, f, []string{f.Pattern})
			require.NoError(t, err)
			assert.Equal(t, tc.wantInput, candidates.toolInput.sql != "")
			assert.Equal(t, tc.wantResult, candidates.toolResult.sql != "")
		})
	}
}

func substringHits(t *testing.T, d *DB, f ContentSearchFilter) []substringHit {
	t.Helper()
	page, err := d.SearchContent(t.Context(), f)
	require.NoError(t, err, "%s %q", f.Mode, f.Pattern)
	hits := []substringHit{}
	for _, m := range page.Matches {
		hits = append(hits, substringHit{m.Location, m.Ordinal})
	}
	return hits
}

// countMessagesForSubstringIndex sets a session's message count high enough
// that searches over it take the index for patterns that list a few
// messages.
func countMessagesForSubstringIndex(t *testing.T, d *DB, id string) {
	t.Helper()
	_, err := d.getWriter().Exec(t.Context(), `UPDATE sessions SET message_count = 100 WHERE id = ?`, id)
	require.NoError(t, err)
}

func requireSubstringIndexIntact(t *testing.T, d *DB) {
	t.Helper()
	for _, table := range []string{"message_trigram_fts", "thinking_trigram_fts"} {
		_, err := d.getWriter().Exec(t.Context(),
			fmt.Sprintf("INSERT INTO %[1]s(%[1]s) VALUES('integrity-check')", table))
		require.NoError(t, err, table)
	}
}

// The index only narrows the rows to check, so every search must return
// what a full scan returns: ASCII and Unicode case folding,
// LIKE wildcards and quotes taken literally, patterns too short
// for the index, patterns longer than the trigram cap, and thinking text.
func TestSearchContentSubstringIndexMatchesScan(t *testing.T) {
	oldBatch, oldThreshold, oldLimit := substringWalkFirstBatch, substringCandidateBatchThreshold, substringMaterializeLimit
	substringWalkFirstBatch = 2
	substringCandidateBatchThreshold = 2
	substringMaterializeLimit = 8
	t.Cleanup(func() {
		substringWalkFirstBatch = oldBatch
		substringCandidateBatchThreshold = oldThreshold
		substringMaterializeLimit = oldLimit
	})
	d := testDB(t)
	seedSearchSession(t, d, "s1", "proj", [][2]string{
		{"user", "Please check the Deploy-Window settings"},
		{"assistant", `Done: 100% complete_now and "ship it" twice`},
		{"user", "\u00dcber alles"},
		{"assistant", "\u00fcber alles"},
		{"user", "ab cd"},
	})
	insertMessages(t, d, Message{
		SessionID: "s1", Ordinal: 5, Role: "assistant", Content: "answer",
		ThinkingText: "private plan mentions zebra-crossing",
		Timestamp:    "2026-05-20T12:00:05Z",
	})
	countMessagesForSubstringIndex(t, d, "s1")
	for _, pattern := range []string{"deploy-window", "zebra-crossing"} {
		candidates, err := testSubstringCandidates(t, d, t.Context(), ContentSearchFilter{Pattern: pattern, Sources: []string{"messages", "thinking"}}, []string{pattern})
		require.NoError(t, err)
		require.True(t, candidates.message.sql != "" || candidates.message.empty, pattern)
		require.True(t, candidates.thinking.sql != "" || candidates.thinking.empty, pattern)
	}

	patterns := map[string][]substringHit{
		"deploy-window":  {{"message", 0}},
		"100% complete_": {{"message", 1}},
		`"ship it"`:      {{"message", 1}},
		"\u00fcber":      {{"message", 2}, {"message", 3}},
		"\u00dcBER":      {{"message", 2}, {"message", 3}},
		"ab":             {{"message", 4}},
		"zebra-crossing": {{"thinking", 5}},
		`Done: 100% complete_now and "ship it" twice`: {{"message", 1}},
		"nothing-here": {},
	}
	indexed := map[string][]substringHit{}
	for pattern, want := range patterns {
		got := substringHits(t, d, ContentSearchFilter{Pattern: pattern, Limit: 50})
		assert.Equal(t, want, got, "substring %q", pattern)
		indexed["substring "+pattern] = got
		indexed["regex "+pattern] = substringHits(t, d,
			ContentSearchFilter{Pattern: regexQuoteForTest(pattern), Mode: "regex", Limit: 50})
	}
	for i, id := range []string{"s2", "s3", "s4", "s5", "s6", "s7"} {
		project, agent := "proj", "claude"
		if i == 5 {
			project, agent = "other", "codex"
		}
		insertSession(t, d, id, project, func(s *Session) {
			s.Agent = agent
			s.UserMessageCount = 2
			s.StartedAt = new("2026-05-20T10:00:00Z")
			if i < 4 {
				s.EndedAt = new("2026-05-20T12:00:00Z")
			}
		})
		text := "shared needle overflowtoken"
		if id == "s2" {
			text += " selectiveword"
		}
		insertMessages(t, d, Message{SessionID: id, Ordinal: 0, Role: "user", Content: text, ThinkingText: text})
	}
	// Overflow the cache limit while keeping the quarter-of-scope limit higher.
	_, err := d.getWriter().ExecContext(t.Context(), `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i < ?)
 INSERT INTO messages(session_id, ordinal, role, content, thinking_text)
 SELECT 's2', i, 'user', 'overflowtoken selectiveword', 'overflowtoken selectiveword' FROM n`, substringMaterializeLimit)
	require.NoError(t, err)
	_, err = d.getWriter().ExecContext(t.Context(), `UPDATE sessions SET message_count = 8 WHERE id IN ('s2','s3','s4','s5','s6','s7')`)
	require.NoError(t, err)
	_, err = d.getWriter().ExecContext(t.Context(), `UPDATE sessions SET message_count = 6 WHERE id = 's1'`)
	require.NoError(t, err)
	type pageCase struct {
		mode, project, agent, date, pattern string
		cursor                              int
	}
	pages := make(map[pageCase]ContentSearchPage)
	for _, mode := range []string{"substring", "regex"} {
		for _, scope := range [][2]string{{"", ""}, {"proj", ""}, {"", "claude"}} {
			for _, pattern := range []string{"shared needle", "selectiveword", "overflowtoken", "absentxyz"} {
				for _, date := range []string{"", "2026-05-20"} {
					for _, cursor := range []int{0, 2} {
						tc := pageCase{mode, scope[0], scope[1], date, pattern, cursor}
						f := ContentSearchFilter{Mode: mode, Project: scope[0], Agent: scope[1], Date: date, Pattern: pattern, Limit: 1, Cursor: cursor, Sources: []string{"messages", "thinking"}, IncludeOneShot: true}
						page, err := d.SearchContent(t.Context(), f)
						require.NoError(t, err)
						if pattern != "absentxyz" {
							require.Len(t, page.Matches, 1, "%+v", tc)
							require.Equal(t, cursor+1, page.NextCursor, "%+v", tc)
						}
						pages[tc] = page
					}
				}
			}
		}
	}

	for _, stmt := range dropSubstringIndexSQL {
		_, err := d.getWriter().Exec(t.Context(), stmt)
		require.NoError(t, err, stmt)
	}
	require.False(t, d.hasSubstringIndex(t.Context(), d.getReader()))
	for tc, want := range pages {
		got, err := d.SearchContent(t.Context(), ContentSearchFilter{Mode: tc.mode, Project: tc.project, Agent: tc.agent, Date: tc.date, Pattern: tc.pattern, Limit: 1, Cursor: tc.cursor, Sources: []string{"messages", "thinking"}, IncludeOneShot: true})
		require.NoError(t, err)
		assert.Equal(t, want, got, "%+v", tc)
	}
	for pattern := range patterns {
		assert.Equal(t, indexed["substring "+pattern],
			substringHits(t, d, ContentSearchFilter{Pattern: pattern, Limit: 50}), "substring %q", pattern)
		assert.Equal(t, indexed["regex "+pattern],
			substringHits(t, d, ContentSearchFilter{Pattern: regexQuoteForTest(pattern), Mode: "regex", Limit: 50}),
			"regex %q", pattern)
	}
}

func regexQuoteForTest(pattern string) string {
	out := make([]rune, 0, len(pattern))
	for _, r := range pattern {
		switch r {
		case '\\', '.', '+', '*', '?', '(', ')', '|', '[', ']', '{', '}', '^', '$':
			out = append(out, '\\')
		}
		out = append(out, r)
	}
	return string(out)
}

// Inserts, edits to message, dialogue, and thinking text, transcript
// replacement, and session deletion must each keep the index equal to the
// stored text; a missing entry would hide a real match.
func TestSubstringIndexFollowsMessageWrites(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	seedSearchSession(t, d, "s1", "proj", [][2]string{
		{"user", "original request"},
		{"assistant", "original answer"},
	})
	countMessagesForSubstringIndex(t, d, "s1")
	assert.Len(t, substringHits(t, d, ContentSearchFilter{Pattern: "original", Limit: 50}), 2)

	for _, stmt := range []string{
		`UPDATE messages SET content = 'rewritten request' WHERE session_id = 's1' AND ordinal = 0`,
		`UPDATE messages SET dialogue_text = 'projected answer' WHERE session_id = 's1' AND ordinal = 1`,
		`UPDATE messages SET thinking_text = 'quiet reasoning' WHERE session_id = 's1' AND ordinal = 1`,
	} {
		_, err := d.getWriter().Exec(ctx, stmt)
		require.NoError(t, err, stmt)
	}
	requireSubstringIndexIntact(t, d)
	assert.Equal(t, []substringHit{{"message", 0}},
		substringHits(t, d, ContentSearchFilter{Pattern: "rewritten", Limit: 50}))
	assert.Equal(t, []substringHit{{"message", 1}},
		substringHits(t, d, ContentSearchFilter{Pattern: "projected", Limit: 50}))
	assert.Equal(t, []substringHit{{"thinking", 1}},
		substringHits(t, d, ContentSearchFilter{Pattern: "quiet reasoning", Limit: 50}))
	assert.Empty(t, substringHits(t, d, ContentSearchFilter{Pattern: "original", Limit: 50}))

	require.NoError(t, d.ReplaceSessionMessages(ctx, "s1", []Message{
		userMsg("s1", 0, "replacement prompt"),
		{SessionID: "s1", Ordinal: 1, Role: "assistant", Content: "replacement reply", ThinkingText: "fresh reasoning"},
	}))
	requireSubstringIndexIntact(t, d)
	assert.Len(t, substringHits(t, d, ContentSearchFilter{Pattern: "replacement", Limit: 50}), 2)
	assert.Equal(t, []substringHit{{"thinking", 1}},
		substringHits(t, d, ContentSearchFilter{Pattern: "fresh reasoning", Limit: 50}))

	require.NoError(t, d.DeleteSession(ctx, "s1"))
	requireSubstringIndexIntact(t, d)
	var rows int
	require.NoError(t, d.getReader().QueryRow(ctx,
		`SELECT count(*) FROM message_trigram_fts WHERE message_trigram_fts MATCH '"rep" AND "lac"'`).Scan(&rows))
	assert.Zero(t, rows)
}

// An archive from before the index gets it on its next writable open, and a
// bulk import that drops the search indexes falls back to scanning until it
// rebuilds them.
func TestSubstringIndexBuiltForExistingArchiveAndBulkImport(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "archive.db")
	d, err := Open(ctx, path)
	require.NoError(t, err)
	for _, stmt := range dropSubstringIndexSQL {
		_, err := d.getWriter().Exec(ctx, stmt)
		require.NoError(t, err, stmt)
	}
	seedSearchSession(t, d, "s1", "proj", [][2]string{
		{"user", "written before the upgrade"},
		{"assistant", "kept answer"},
	})
	require.NoError(t, d.Close())

	d, err = Open(ctx, path)
	require.NoError(t, err)
	defer d.Close()
	require.True(t, d.hasSubstringIndex(ctx, d.getReader()))
	countMessagesForSubstringIndex(t, d, "s1")
	requireSubstringIndexIntact(t, d)
	assert.Equal(t, []substringHit{{"message", 0}},
		substringHits(t, d, ContentSearchFilter{Pattern: "before the upgrade", Limit: 50}))

	require.NoError(t, d.DropFTS(ctx))
	require.False(t, d.hasSubstringIndex(ctx, d.getReader()))
	insertMessages(t, d, asstMsg("s1", 2, "imported while dropped"))
	assert.Equal(t, []substringHit{{"message", 2}},
		substringHits(t, d, ContentSearchFilter{Pattern: "while dropped", Limit: 50}))

	require.NoError(t, d.RebuildFTS(ctx))
	require.True(t, hasToolSubstringIndex(ctx, d.getReader()))
	assert.False(t, d.SearchRepairPending())
	require.True(t, d.hasSubstringIndex(ctx, d.getReader()))
	requireSubstringIndexIntact(t, d)
	assert.Equal(t, []substringHit{{"message", 2}},
		substringHits(t, d, ContentSearchFilter{Pattern: "while dropped", Limit: 50}))
}

// A pattern the index lists for few messages drives the search from the
// index; one it lists for more than a quarter of the scope's messages, and
// patterns or scopes the index cannot help, keep the scan.
func testSubstringCandidates(t *testing.T, d *DB, ctx context.Context, f ContentSearchFilter, literals []string) (substringCandidateFilters, error) {
	t.Helper()
	snapshot, err := d.BeginMessageSnapshot(ctx)
	if err != nil {
		return substringCandidateFilters{}, err
	}
	defer snapshot.Close()
	return d.substringCandidates(ctx, snapshot.tx, f, [][]string{literals}, substringMaterializeLimit, toolSubstringCandidateLimit, 1024)
}

func TestSubstringCandidatesOnlyForSelectivePatterns(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	insertSession(t, d, "s1", "proj", func(s *Session) {
		s.MessageCount = 8
		s.UserMessageCount = 4
	})
	for i := range 8 {
		content := "common words here"
		if i == 3 {
			content = "rare-token here"
		}
		insertMessages(t, d, asstMsg("s1", i, content))
	}
	candidates := func(f ContentSearchFilter) substringCandidateFilters {
		t.Helper()
		f.Sources = []string{"messages", "thinking"}
		got, err := testSubstringCandidates(t, d, ctx, f, []string{f.Pattern})
		require.NoError(t, err)
		return got
	}

	rare := candidates(ContentSearchFilter{Pattern: "rare-token"})
	require.NotEmpty(t, rare.message.sql)
	for _, tc := range []struct {
		source            string
		message, thinking bool
	}{
		{"messages", true, false},
		{"thinking", false, true},
	} {
		got, err := testSubstringCandidates(t, d, ctx, ContentSearchFilter{Sources: []string{tc.source}}, []string{"rare-token"})
		require.NoError(t, err)
		assert.Equal(t, tc.message, got.message.sql != "")
		assert.Equal(t, tc.thinking, got.thinking.sql != "" || got.thinking.empty)
	}

	assert.Empty(t, candidates(ContentSearchFilter{Pattern: "common"}).message.sql)
	snapshot, err := d.BeginMessageSnapshot(ctx)
	require.NoError(t, err)
	_, err = d.substringCandidates(ctx, snapshot.tx, ContentSearchFilter{Sources: []string{"messages"}}, [][]string{{"common"}}, substringMaterializeLimit, toolSubstringCandidateLimit, 1024)
	require.NoError(t, err)
	var listed int
	require.NoError(t, snapshot.tx.QueryRowContext(ctx, "SELECT count(*) FROM content_sub_cands_msg").Scan(&listed))
	assert.Equal(t, 3, listed)
	require.NoError(t, snapshot.Close())
	assert.Empty(t, candidates(ContentSearchFilter{Pattern: "ra"}).message.sql)
	assert.Empty(t, candidates(ContentSearchFilter{Pattern: "rare-token", SessionID: "s1"}).message.sql)
	assert.Equal(t, []substringHit{{"message", 3}},
		substringHits(t, d, ContentSearchFilter{Pattern: "rare-token", Limit: 50}))
	assert.Len(t, substringHits(t, d, ContentSearchFilter{Pattern: "common", Limit: 50}), 7)
	// A capture splits the prefix into runs too short for the index.
	_, err = d.getWriter().Exec(ctx, `UPDATE messages SET content = 'common rare-token foo here' WHERE session_id = 's1' AND ordinal = 3`)
	require.NoError(t, err)
	re := regexp.MustCompile(`(fo)o`)
	prefix := regexBodyLiterals(re, requiredLiterals(re.String()))
	got, err := testSubstringCandidates(t, d, ctx, ContentSearchFilter{Sources: []string{"messages"}}, regexLiteralTexts(prefix))
	require.NoError(t, err)
	require.NotEmpty(t, got.message.sql)
}

// A search that covers tool output narrows messages by what TrimmedLiteral
// keeps of the word, which must be all of a word no neighbor can change.
func TestSubstringCandidatesKeepUncasedWordsWithToolOutput(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	insertSession(t, d, "s1", "proj", func(s *Session) {
		s.MessageCount = 8
		s.UserMessageCount = 4
	})
	for i := range 8 {
		content := "common words here"
		if i == 3 {
			content = "李小龙"
		}
		insertMessages(t, d, asstMsg("s1", i, content))
	}
	f := ContentSearchFilter{Pattern: "李小龙", Sources: []string{"messages", "tool_result"}}
	got, err := testSubstringCandidates(t, d, t.Context(), f, []string{f.Pattern})
	require.NoError(t, err)
	assert.NotEmpty(t, got.message.sql)
}

func TestSubstringCandidatesAboveCacheLimit(t *testing.T) {
	old := substringCandidateBatchThreshold
	substringCandidateBatchThreshold = 2
	t.Cleanup(func() { substringCandidateBatchThreshold = old })
	d := testDB(t)
	ctx := t.Context()
	insertSession(t, d, "s1", "proj", func(s *Session) { s.MessageCount = 40 })
	for i := range 5 {
		text := "common "
		if i < 4 {
			text += "four "
		}
		if i < 3 {
			text += "three "
		}
		if i < 2 {
			text += "two "
		}
		insertMessages(t, d, Message{SessionID: "s1", Ordinal: i, Role: "assistant", Content: text, ThinkingText: text})
	}
	_, err := d.getWriter().ExecContext(ctx, `UPDATE sessions SET message_count=40, user_message_count=4 WHERE id='s1'`)
	require.NoError(t, err)
	snapshot, err := d.BeginMessageSnapshot(ctx)
	require.NoError(t, err)
	defer snapshot.Close()
	for _, source := range []string{"messages", "thinking"} {
		for _, tc := range []struct {
			pattern, want string
			empty         bool
		}{
			{"absent", "", true},
			{"two", "m.id IN", false},
			{"three", "+m.id IN", false},
			{"four", "+m.id IN", false},
			{"common", "", false},
		} {
			t.Run(source+"/"+tc.pattern, func(t *testing.T) {
				f := ContentSearchFilter{Pattern: tc.pattern, Sources: []string{source}}
				got, err := d.substringCandidates(ctx, snapshot.tx, f, [][]string{{tc.pattern}}, 4, toolSubstringCandidateLimit, 1024)
				require.NoError(t, err)
				filter := got.message
				if source == "thinking" {
					filter = got.thinking
				}
				assert.Equal(t, tc.empty, filter.empty)
				if tc.want == "" {
					assert.Empty(t, filter.sql)
				} else {
					assert.Contains(t, filter.sql, tc.want)
				}
				if tc.pattern == "two" {
					assert.NotContains(t, filter.sql, "+m.id IN")
				}
				if tc.pattern != "three" && tc.pattern != "common" {
					return
				}
				union, args := substringUnion(f, "session_id IN (?)", []any{"s1"}, got)
				if source == "messages" {
					union, _, _ = strings.Cut(union, " UNION ALL ")
					args = args[:len(args)-2]
				}
				rows, err := snapshot.tx.QueryContext(ctx, "EXPLAIN QUERY PLAN "+union, args...)
				require.NoError(t, err)
				defer rows.Close()
				var details []string
				for rows.Next() {
					var id, parent, unused int
					var detail string
					require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
					details = append(details, detail)
				}
				require.NoError(t, rows.Err())
				assert.Contains(t, strings.Join(details, " "), "SEARCH m USING INDEX idx_messages_session")
				assert.NotContains(t, strings.Join(details, " "), "SEARCH m USING INTEGER PRIMARY KEY")
			})
		}
	}
	require.NoError(t, snapshot.Close())
	_, err = d.getWriter().ExecContext(ctx, `UPDATE sessions SET message_count=8 WHERE id='s1'`)
	require.NoError(t, err)
	snapshot, err = d.BeginMessageSnapshot(ctx)
	require.NoError(t, err)
	defer snapshot.Close()
	got, err := d.substringCandidates(ctx, snapshot.tx, ContentSearchFilter{Sources: []string{"messages", "thinking"}}, [][]string{{"three"}}, 4, toolSubstringCandidateLimit, 1024)
	require.NoError(t, err)
	assert.Empty(t, got.message.sql)
	assert.Empty(t, got.thinking.sql)
}

// An archive import drops the index with the other FTS tables. A search that
// chose index filters just before the drop must rerun as a scan instead of
// failing on the missing tables.
func TestSubstringSearchScansWhenImportDropsIndexMidSearch(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	seedSearchSession(t, d, "s1", "proj", [][2]string{
		{"user", "where is the rare-token"},
		{"assistant", "nothing to see"},
	})
	countMessagesForSubstringIndex(t, d, "s1")
	f := ContentSearchFilter{
		Pattern: "rare-token", Limit: 50,
		Sources: []string{"messages", "thinking", "tool_input", "tool_result"},
	}

	var usedIndex []bool
	page, err := searchWithSubstringCandidates(ctx, d, f, [][]string{{f.Pattern}},
		func(tx *sql.Tx, candidates substringCandidateFilters) ([]ContentMatch, error) {
			usedIndex = append(usedIndex, candidates.message.sql != "")
			if len(usedIndex) == 1 {
				require.NoError(t, d.DropFTS(ctx))
			}
			matches, _, err := exactContentRows(ctx, tx, f, candidates, 0)
			return matches, err
		})
	require.NoError(t, err)
	assert.Equal(t, []bool{true}, usedIndex)
	require.Len(t, page, 1)
	assert.Equal(t, "message", page[0].Location)
	assert.Equal(t, 0, page[0].Ordinal)
}

// Import can drop the search index after candidate selection but before the
// query starts. Both serving and cold read-only queries must retry as a scan.
func TestRegexSearchScansWhenImportDropsIndexBeforeFirstRow(t *testing.T) {
	for _, tc := range []struct {
		name      string
		cold      bool
		wantIndex []bool
	}{
		{"serving", false, []bool{true}},
		{"cold read-only", true, []bool{true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			archive := testDB(t)
			ctx := t.Context()
			seedSearchSession(t, archive, "s1", "proj", [][2]string{
				{"user", "where is the rare-token"},
				{"assistant", "nothing to see"},
			})
			countMessagesForSubstringIndex(t, archive, "s1")
			d := archive
			if tc.cold {
				reader, err := OpenReadOnly(ctx, archive.Path())
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, reader.Close()) })
				d = reader
			}
			f := ContentSearchFilter{
				Pattern: `\brare-tok(en)`, Mode: "regex", Limit: 50,
				Sources: []string{"messages", "thinking", "tool_input", "tool_result"},
			}
			re, err := regexp.Compile(f.Pattern)
			require.NoError(t, err)
			literals := regexBodyLiterals(re, requiredLiterals(f.Pattern))

			var usedIndex []bool
			matches, err := searchWithSubstringCandidates(ctx, d, f, [][]string{regexLiteralTexts(literals)},
				func(tx *sql.Tx, candidates substringCandidateFilters) ([]ContentMatch, error) {
					usedIndex = append(usedIndex, candidates.message.sql != "")
					if len(usedIndex) == 1 {
						require.NoError(t, archive.DropFTS(ctx))
					}
					return d.matchSearchRows(ctx, tx, f, RegexMatcher(re), [][]RegexText{literals}, candidates)
				})
			require.NoError(t, err)
			assert.Equal(t, tc.wantIndex, usedIndex)
			require.Len(t, matches, 1)
			assert.Equal(t, "message", matches[0].Location)
			assert.Equal(t, 0, matches[0].Ordinal)
		})
	}
}

// Terms search matches the scan for case folding, wildcard escaping, and non-ASCII text.
func TestSearchContentTermsIndexMatchesScan(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	for i, msgs := range [][2]string{
		{"Deploy-Window opened", "the beta setting is required"},
		{"alpha%_ marker here", "beta follows"},
		{"nothing relevant", "still nothing"},
		{"Über alles", "über reply"},
	} {
		id := fmt.Sprintf("terms-%d", i)
		seedSearchSession(t, d, id, "proj", [][2]string{{"user", msgs[0]}, {"assistant", msgs[1]}})
		countMessagesForSubstringIndex(t, d, id)
	}
	filter := func(pattern string) ContentSearchFilter {
		return ContentSearchFilter{Pattern: pattern, Mode: "terms", Scope: "all", Limit: 50}
	}
	indexed, err := d.termsIndexQueries(ctx, d.getReader(), filter("deploy-window beta"), []string{"deploy-window", "beta", "ab"})
	require.NoError(t, err)
	assert.Contains(t, indexed, "deploy-window")
	assert.NotContains(t, indexed, "ab")

	patterns := map[string][]substringHit{
		"deploy-window beta": {{"message", 0}},
		"alpha%_ beta":       {{"message", 0}},
		"über":               {{"message", 0}},
		"missing beta":       {},
	}
	before := map[string][]substringHit{}
	for pattern, want := range patterns {
		got := substringHits(t, d, filter(pattern))
		assert.Equal(t, want, got, pattern)
		before[pattern] = got
	}
	for _, stmt := range dropSubstringIndexSQL {
		_, err := d.getWriter().Exec(ctx, stmt)
		require.NoError(t, err, stmt)
	}
	for pattern := range patterns {
		assert.Equal(t, before[pattern], substringHits(t, d, filter(pattern)), pattern)
	}
}

func TestDaemonOpenDefersSubstringIndexRepair(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "archive.db")
	d := testDBAtPath(t, path, "source")
	seedSearchSession(t, d, "session", "project", [][2]string{{"user", "needle before repair"}})
	for _, stmt := range dropSubstringIndexSQL {
		_, err := d.getWriter().Exec(t.Context(), stmt)
		require.NoError(t, err)
	}
	require.NoError(t, d.Close())
	d, err := OpenDaemonWithProgress(t.Context(), path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	require.False(t, d.hasSubstringIndex(t.Context(), d.getReader()))
	seedSearchSession(t, d, "new", "project", [][2]string{{"user", "needle after open"}})
	filter := ContentSearchFilter{Pattern: "needle", Limit: 50}
	before := substringHits(t, d, filter)
	require.Len(t, before, 2)
	var loads atomic.Int32
	d.searchKept.Size = func(SearchPage) int64 { loads.Add(1); return 1 }
	search := SearchFilter{Query: "needle"}
	page, err := d.Search(t.Context(), search)
	require.NoError(t, err)
	var token, after string
	require.NoError(t, d.getReader().QueryRow(t.Context(), `SELECT value FROM archive_metadata WHERE key='search_history_token'`).Scan(&token))
	require.NoError(t, d.RepairMessageFTS(t.Context()))
	require.NoError(t, d.getReader().QueryRow(t.Context(), `SELECT value FROM archive_metadata WHERE key='search_history_token'`).Scan(&after))
	assert.Equal(t, token, after)
	require.True(t, d.hasSubstringIndex(t.Context(), d.getReader()))
	requireSubstringIndexIntact(t, d)
	assert.Equal(t, before, substringHits(t, d, filter))
	repeat, err := d.Search(t.Context(), search)
	require.NoError(t, err)
	assert.Equal(t, page, repeat)
	assert.EqualValues(t, 1, loads.Load())
}

func TestDaemonOpenBuildsIndexesForEmptyArchive(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "archive.db")
	d, err := OpenDaemonWithProgress(t.Context(), path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	assert.True(t, d.hasSubstringIndex(t.Context(), d.getReader()))
	if simpleFTSRuntimeConfig.available() {
		assert.True(t, d.HasCJKFTS(t.Context()))
	}
	assert.False(t, d.searchIndexRepairPending.Load())
	seedSearchSession(t, d, "session", "project", [][2]string{{"user", "中文搜索 needleexample"}})
	requireSubstringIndexIntact(t, d)
	assert.Len(t, substringHits(t, d, ContentSearchFilter{Pattern: "needleexample", Limit: 50}), 1)
	require.NoError(t, d.RepairMessageFTS(t.Context()))
	if simpleFTSRuntimeConfig.available() {
		page, err := d.SearchContent(t.Context(), ContentSearchFilter{Pattern: "中文搜索", Mode: "fts", Sources: []string{"messages"}, Limit: 20})
		require.NoError(t, err)
		assert.Len(t, page.Matches, 1)
	}
}

func TestRequiredLiterals(t *testing.T) {
	for _, tc := range []struct {
		pattern string
		want    []RegexText
	}{
		{`\bdeploy-window`, []RegexText{{Text: "deploy-window"}}},
		{`unique-rare.*common fixed portion`, []RegexText{{Text: "unique-rare"}, {Text: "common fixed portion"}}},
		{`foo(?:alpha|zebra)bar`, []RegexText{{Text: "foo"}, {Text: "bar"}}},
		{`fo(o)`, []RegexText{{Text: "fo"}, {Text: "o"}}},
		{`abc*`, []RegexText{{Text: "ab"}}},
		{`(?:abc){2,3}`, []RegexText{{Text: "abc"}}},
		{`(?i)KELVIN`, []RegexText{{Text: "elvin", Fold: true}}},
		{`(?i)sk`, nil},
		{`ab\x00cdef`, []RegexText{{Text: "ab"}, {Text: "cdef"}}},
		{`abc\x{FFFD}def`, []RegexText{{Text: "abc"}, {Text: "def"}}},
	} {
		t.Run(tc.pattern, func(t *testing.T) { assert.Equal(t, tc.want, requiredLiterals(tc.pattern)) })
	}
	re := regexp.MustCompile(`fo(o)`)
	assert.Equal(t, []RegexText{{Text: "foo"}}, regexBodyLiterals(re, requiredLiterals(re.String())))
}

// An uncapped regex prefilter adds an SQL condition per required literal, so
// a pattern with more literals than SQLite's expression depth limit fails
// with "Expression tree is too large". The reader's depth limit is lowered
// from the default 1000 so a 200-literal pattern crosses it.
func TestRegexSearchCapsSQLLiterals(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	forceReaderLimit(t, d, sqlite3.SQLITE_LIMIT_EXPR_DEPTH, 100)
	var pattern, body strings.Builder
	for i := range 200 {
		word := fmt.Sprintf("word%04d ", i)
		pattern.WriteString(`\b` + word)
		body.WriteString(word)
	}
	for i := range 3 {
		seedSearchSession(t, d, fmt.Sprintf("long-%d", i), "proj", [][2]string{{"user", body.String()}})
	}
	page, err := d.SearchContent(t.Context(), ContentSearchFilter{Pattern: pattern.String(), Mode: "regex", Limit: 10, Sources: []string{"messages"}})
	require.NoError(t, err)
	assert.Len(t, page.Matches, 3)
}

func TestSubstringIndexQueryReachesLaterLiterals(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	common := "abcdefghijklmnopqrstuvwxyz0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	insertSession(t, d, "suffix", "proj", func(s *Session) { s.MessageCount = 8; s.UserMessageCount = 4 })
	for i := range 8 {
		body := common
		if i == 3 {
			body += " rare-needle"
		}
		insertMessages(t, d, asstMsg("suffix", i, body))
	}
	literals := []string{common, "rare-needle"}
	query, ok := substringIndexQuery(literals...)
	require.True(t, ok)
	assert.Contains(t, query, `"rar"`)
	candidates, err := testSubstringCandidates(t, d, t.Context(), ContentSearchFilter{Sources: []string{"messages"}}, literals)
	require.NoError(t, err)
	require.NotEmpty(t, candidates.message.sql)
	query, ok = substringIndexQuery(strings.Repeat("0", 40) + "needle")
	require.True(t, ok)
	assert.Contains(t, query, `"nee"`)
}

func TestRegexRequiredLiteralPrefiltersToolSources(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	insertSession(t, d, "s1", "proj", func(s *Session) { s.UserMessageCount = 2 })
	require.NoError(t, d.ReplaceSessionMessages(ctx, "s1", []Message{
		{SessionID: "s1", Ordinal: 0, Role: "user", Content: "rare-needle in message zzfive function failed ENOSPC"},
		{SessionID: "s1", Ordinal: 1, Role: "user", Content: "another question ſearch zzold zzſeed funding failed EPIPE"},
		{SessionID: "s1", Ordinal: 2, Role: "assistant", Content: "Foo then bar", ThinkingText: "rare-needle in thought", ToolCalls: []ToolCall{
			{ToolName: "Bash", Category: "Bash", ToolUseID: "a", InputJSON: `{"cmd":"rare-needle"}`, ResultContent: "rare-needle output"},
			{ToolName: "Bash", Category: "Bash", ToolUseID: "b", InputJSON: `{"cmd":"other"}`, ResultContent: "panic in tool output"},
			{ToolName: "Bash", Category: "Bash", ToolUseID: "c", InputJSON: `{"cmd":"other"}`, ResultEvents: []ToolResultEvent{{ToolUseID: "c", Source: "stdout", Status: "success", Content: "rare-needle event", EventIndex: 0}}},
		}},
	}))
	// The orphan-copy sanitizer leaves legacy thinking text unchanged.
	_, err := d.getWriter().Exec(ctx, `UPDATE messages SET thinking_text = ? WHERE session_id = 's1' AND ordinal = 2`, "before\x00rare-needle in thought foo\xffbar")
	require.NoError(t, err)
	// The two image occurrence paths join cached text to a call or an event.
	identity, err := ocr.NewIdentity("test", "model", "revision")
	require.NoError(t, err)
	for _, image := range []struct {
		hash, text, occurrenceSQL string
	}{
		{"call-image", "before\x00rare-needle ImageOnly call image foo\xffbar", `INSERT INTO image_text_occurrences(session_id, call_id, image_index, image_hash) SELECT session_id, id, 0, ? FROM tool_calls WHERE session_id = 's1' AND tool_use_id = 'a'`},
		{"event-image", "before\x00rare-needle event image ksk", `INSERT INTO image_text_occurrences(session_id, event_id, image_index, image_hash) SELECT session_id, id, 0, ? FROM tool_result_events WHERE session_id = 's1' AND tool_use_id = 'c'`},
	} {
		result, err := d.getWriter().Exec(ctx, image.occurrenceSQL, image.hash)
		require.NoError(t, err)
		count, err := result.RowsAffected()
		require.NoError(t, err)
		require.EqualValues(t, 1, count)
		require.NoError(t, d.SaveImageText(ctx, image.hash, identity, image.text, false))
	}

	f := ContentSearchFilter{Pattern: `\brare-needle`, Mode: "regex", Limit: 50, Sources: []string{"messages", "thinking", "tool_input", "tool_result"}}
	countMessagesForSubstringIndex(t, d, "s1")
	// Observe the queries prepared by the public search path on its reader.
	reader := d.rawReader()
	reader.SetMaxOpenConns(1)
	conn, err := reader.Conn(ctx)
	require.NoError(t, err)
	var indexQueries atomic.Int64
	var sqlite *sqlite3.SQLiteConn
	require.NoError(t, conn.Raw(func(raw any) error {
		sqlite = raw.(*diagnosticReaderConn).SQLiteConn
		sqlite.RegisterAuthorizer(func(op int, _, name, _ string) int {
			if op == sqlite3.SQLITE_FUNCTION && strings.EqualFold(name, "match") {
				indexQueries.Add(1)
			}
			return sqlite3.SQLITE_OK
		})
		return nil
	}))
	require.NoError(t, conn.Close())
	defer sqlite.RegisterAuthorizer(nil)
	page, err := d.SearchContent(ctx, ContentSearchFilter{Pattern: f.Pattern, Mode: "regex", Limit: 50})
	require.NoError(t, err)
	require.NotEmpty(t, page.Matches)
	assert.Positive(t, indexQueries.Load(), "search must query the substring index")
	re := regexp.MustCompile(f.Pattern)
	literals := regexBodyLiterals(re, requiredLiterals(f.Pattern))
	snapshot, err := d.BeginMessageSnapshot(ctx)
	require.NoError(t, err)
	defer snapshot.Close()
	scope, scopeArgs := sessionScopeSubquery(f)
	count := func(source string, literal []RegexText) int {
		filter := f
		filter.Sources = []string{source}
		rows, err := regexCandidateRows(ctx, snapshot.tx, filter, [][]RegexText{literal}, scope, scopeArgs, substringCandidateFilters{})
		require.NoError(t, err)
		defer rows.Close()
		n := 0
		for rows.Next() {
			n++
		}
		require.NoError(t, rows.Err())
		return n
	}
	for _, source := range []string{"tool_input", "tool_result"} {
		assert.Less(t, count(source, literals), count(source, nil), source)
	}
	require.NoError(t, snapshot.Close())
	locations := make(map[string]int)
	for _, hit := range page.Matches {
		locations[hit.Location]++
	}
	assert.Equal(t, map[string]int{"message": 1, "thinking": 1, "tool_input": 1, "tool_result": 4}, locations)
	snapshot, err = d.BeginMessageSnapshot(ctx)
	require.NoError(t, err)
	sessions, err := newContentSessions(ctx, snapshot.tx, f)
	require.NoError(t, err)
	toolOnly, err := d.matchSearchRows(ctx, snapshot.tx, f, RegexMatcher(re), [][]RegexText{literals}, substringCandidateFilters{
		message: substringFilter{empty: true}, thinking: substringFilter{empty: true}, sessions: sessions,
	})
	require.NoError(t, snapshot.Close())
	require.NoError(t, err)
	for _, hit := range toolOnly {
		assert.Contains(t, []string{"tool_input", "tool_result"}, hit.Location)
	}
	assert.Len(t, toolOnly, 5)
	patterns := []string{f.Pattern, `function.*ENOSPC|funding.*EPIPE`, `(?i)PANIC`, `(?i)search`, `Foo.*(?i)bar`, `foo\x{FFFD}bar`, `ImageOnly`, `(?i)ks(abc|k)`, `zzfive|zzold`, `zz(five|old)`, `(?i)zz(seed|old)`, `zz(five|o.d)`, `zz(five|(?i)old)`}
	pages := make(map[string]ContentSearchPage)
	for _, pattern := range patterns {
		page, err := d.SearchContent(ctx, ContentSearchFilter{Pattern: pattern, Mode: "regex", Limit: 50})
		require.NoError(t, err)
		require.NotEmpty(t, page.Matches, pattern)
		pages[pattern] = page
	}
	require.NoError(t, d.DropFTS(ctx))
	for _, pattern := range patterns {
		f.Pattern = pattern
		snapshot, err := d.BeginMessageSnapshot(ctx)
		require.NoError(t, err)
		sessions, err := newContentSessions(ctx, snapshot.tx, f)
		require.NoError(t, err)
		fullScan, err := d.matchSearchRows(ctx, snapshot.tx, f, RegexMatcher(regexp.MustCompile(pattern)), [][]RegexText{nil}, substringCandidateFilters{sessions: sessions})
		require.NoError(t, snapshot.Close())
		require.NoError(t, err)
		scanPage := f.Page(fullScan)
		require.NoError(t, d.deriveLexicalUnits(ctx, scanPage.Matches))
		assert.Equal(t, scanPage, pages[pattern], pattern)
	}
}

func seedToolSubstringRows(t *testing.T, d *DB, input, result, event string) {
	t.Helper()
	ctx := t.Context()
	_, err := d.getWriter().ExecContext(ctx, `WITH n(i) AS (VALUES(0),(1),(2),(3))
	 INSERT INTO tool_calls(message_id,session_id,tool_name,category,input_json,result_content)
	 SELECT m.id,m.session_id,'Read','Read',CASE WHEN i=0 THEN ? ELSE 'other' END,
	 CASE WHEN i=0 THEN ? ELSE 'other' END FROM messages m,n WHERE m.session_id='tools'`, input, result)
	require.NoError(t, err)
	_, err = d.getWriter().ExecContext(ctx, `WITH n(i) AS (VALUES(0),(1),(2),(3))
	 INSERT INTO tool_result_events(session_id,tool_call_message_ordinal,tool_use_id,source,status,content,content_length,event_index)
	 SELECT 'tools',0,'','stdout','success',CASE WHEN i=0 THEN ? ELSE 'other' END,
	 CASE WHEN i=0 THEN length(CAST(? AS BLOB)) ELSE 5 END,i FROM n`, event, event)
	require.NoError(t, err)
}

func TestRegexToolSubstringIndexMatchesScan(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	seedSearchSession(t, d, "tools", "proj", [][2]string{{"assistant", "RareNeedle message"}})
	_, err := d.getWriter().ExecContext(ctx, `UPDATE messages SET dialogue_text = content, thinking_text = 'RareNeedle thought' WHERE session_id = 'tools'`)
	require.NoError(t, err)
	countMessagesForSubstringIndex(t, d, "tools")
	seedToolSubstringRows(t, d, "RareNeedle ToolOnly abcx input", "RareNeedle ToolOnly abcyz result", "RareNeedle ToolOnly abcx event")
	seedSearchSession(t, d, "outside", "proj", [][2]string{{"assistant", "ToolOnly outside"}})
	f := ContentSearchFilter{Pattern: "RareNeedle.*", Mode: "regex", Limit: 2, Sources: []string{"messages", "thinking", "tool_input", "tool_result"}}
	reader := d.rawReader()
	reader.SetMaxOpenConns(1)
	conn, err := reader.Conn(ctx)
	require.NoError(t, err)
	var reads [3]atomic.Int64
	var sqlite *sqlite3.SQLiteConn
	require.NoError(t, conn.Raw(func(raw any) error {
		sqlite = raw.(*diagnosticReaderConn).SQLiteConn
		sqlite.RegisterAuthorizer(func(op int, table, _, _ string) int {
			if op == sqlite3.SQLITE_READ {
				for i, name := range []string{"content_sub_cands_ti", "content_sub_cands_tr", "content_sub_cands_te"} {
					if table == name {
						reads[i].Add(1)
					}
				}
			}
			return sqlite3.SQLITE_OK
		})
		return nil
	}))
	require.NoError(t, conn.Close())
	defer sqlite.RegisterAuthorizer(nil)

	patterns := []string{`RareNeedle.*`, `(?i)rareneedle`, `ToolOnly`, `RareNeedle|ToolOnly`, `(?i)rareneedle|toolonly`, `ToolOnly|x.*`, `(a)(b)(c)(x|yz)`}
	indexed := make(map[string][]ContentSearchPage)
	for _, pattern := range patterns {
		for i := range reads {
			reads[i].Store(0)
		}
		f.Pattern, f.Cursor = pattern, 0
		for {
			page, err := d.SearchContent(ctx, f)
			require.NoError(t, err)
			if f.Cursor == 0 && (pattern == `RareNeedle|ToolOnly` || pattern == `(?i)rareneedle|toolonly`) {
				for i, name := range []string{"content_sub_cands_ti", "content_sub_cands_tr", "content_sub_cands_te"} {
					assert.Zero(t, reads[i].Load(), "%s: first page should scan recent sessions without materializing %s", pattern, name)
				}
			}
			indexed[pattern] = append(indexed[pattern], page)
			if page.NextCursor == 0 {
				break
			}
			f.Cursor = page.NextCursor
		}
		for i, name := range []string{"content_sub_cands_ti", "content_sub_cands_tr", "content_sub_cands_te"} {
			if pattern == `ToolOnly|x.*` {
				assert.Zero(t, reads[i].Load(), "%s: %s", pattern, name)
			} else {
				assert.Positive(t, reads[i].Load(), "%s: %s", pattern, name)
			}
		}
	}
	assert.Len(t, indexed[patterns[0]], 3)
	assert.Len(t, indexed[patterns[2]], 2)
	locations := make(map[string]int)
	for _, page := range indexed[patterns[0]] {
		for _, match := range page.Matches {
			locations[match.Location]++
		}
	}
	assert.Equal(t, map[string]int{"message": 1, "thinking": 1, "tool_input": 1, "tool_result": 2}, locations)
	type identity struct {
		session, location string
		ordinal           int
	}
	want := []identity{
		{"tools", "message", 0},
		{"tools", "thinking", 0},
		{"tools", "tool_input", 0},
		{"tools", "tool_result", 0},
		{"tools", "tool_result", 0},
		{"outside", "message", 0},
	}
	for _, pattern := range []string{`RareNeedle|ToolOnly`, `(?i)rareneedle|toolonly`} {
		var got []identity
		for _, page := range indexed[pattern] {
			for _, match := range page.Matches {
				got = append(got, identity{match.SessionID, match.Location, match.Ordinal})
			}
		}
		assert.ElementsMatch(t, want, got, pattern)
	}
	scoped := f
	scoped.Pattern, scoped.Cursor, scoped.SessionID, scoped.Limit = `RareNeedle|ToolOnly`, 0, "tools", 50
	page, err := d.SearchContent(ctx, scoped)
	require.NoError(t, err)
	require.NotEmpty(t, page.Matches)
	for _, match := range page.Matches {
		assert.Equal(t, "tools", match.SessionID)
	}
	for _, pattern := range patterns {
		f.Pattern, f.Cursor = pattern, 0
		for _, want := range indexed[pattern] {
			snapshot, err := d.BeginMessageSnapshot(ctx)
			require.NoError(t, err)
			sessions, err := newContentSessions(ctx, snapshot.tx, f)
			require.NoError(t, err)
			matches, err := d.matchSearchRows(ctx, snapshot.tx, f, RegexMatcher(regexp.MustCompile(pattern)), [][]RegexText{nil}, substringCandidateFilters{sessions: sessions})
			require.NoError(t, err)
			require.NoError(t, snapshot.Close())
			page := f.Page(matches)
			require.NoError(t, d.deriveLexicalUnits(ctx, page.Matches))
			assert.Equal(t, want, page, pattern)
			f.Cursor = page.NextCursor
		}
	}
}

func TestToolSubstringIndexMatchesScanAndTracksWrites(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	seedSearchSession(t, d, "tools", "proj", [][2]string{{"assistant", "running"}})
	countMessagesForSubstringIndex(t, d, "tools")
	seedToolSubstringRows(t, d, "RareNeedle input", "RareNeedle result", "RareNeedle event")
	f := ContentSearchFilter{Pattern: "rareneedle", Limit: 50, Sources: []string{"tool_input", "tool_result"}}
	candidates, err := testSubstringCandidates(t, d, ctx, f, []string{f.Pattern})
	require.NoError(t, err)
	require.NotEmpty(t, candidates.toolInput.sql)
	require.NotEmpty(t, candidates.toolResult.sql)
	require.NotEmpty(t, candidates.toolEvent.sql)

	indexed := substringHits(t, d, f)
	require.Len(t, indexed, 3)
	_, err = d.getWriter().ExecContext(ctx, `UPDATE tool_calls SET input_json='changedtext', result_content='changedtext' WHERE session_id='tools' AND input_json='RareNeedle input'`)
	require.NoError(t, err)
	_, err = d.getWriter().ExecContext(ctx, `UPDATE tool_result_events SET content='changedtext' WHERE session_id='tools' AND content='RareNeedle event'`)
	require.NoError(t, err)
	changed := ContentSearchFilter{Pattern: "changedtext", Sources: []string{"tool_input", "tool_result"}, Limit: 50}
	candidates, err = testSubstringCandidates(t, d, ctx, changed, []string{changed.Pattern})
	require.NoError(t, err)
	require.NotEmpty(t, candidates.toolInput.sql)
	require.NotEmpty(t, candidates.toolResult.sql)
	require.NotEmpty(t, candidates.toolEvent.sql)
	assert.Len(t, substringHits(t, d, changed), 3)
	_, err = d.getWriter().ExecContext(ctx, `DELETE FROM tool_result_events WHERE session_id='tools'`)
	require.NoError(t, err)
	updated := substringHits(t, d, changed)
	require.Len(t, updated, 2)
	_, err = d.getWriter().ExecContext(ctx, `DELETE FROM stats WHERE key=?`, toolSubstringStateKey)
	require.NoError(t, err)
	assert.Equal(t, updated, substringHits(t, d, changed))
}

func TestToolSubstringMultiwordMatchesScan(t *testing.T) {
	for _, tc := range []struct {
		name, pattern string
		indexed       bool
		matches       int
	}{
		{"selective mixed case", "rArE NeEdLe", true, 4},
		{"non-ASCII literal", "café NeEdLe", true, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			seedSearchSession(t, d, "tools", "proj", [][2]string{{"assistant", "rare needle words café needle"}})
			seedToolSubstringRows(t, d, "Rare needle input café needle", "Rare needle result café needle", "Rare needle event café needle")
			f := ContentSearchFilter{Pattern: tc.pattern, Limit: 2, Sources: []string{"messages", "tool_input", "tool_result"}}
			candidates, err := testSubstringCandidates(t, d, ctx, f, []string{f.Pattern})
			require.NoError(t, err)
			for _, filter := range []substringFilter{candidates.toolInput, candidates.toolResult, candidates.toolEvent} {
				assert.Equal(t, tc.indexed, filter.sql != "")
			}
			// Compare complete pages after disabling the index.
			var pages []ContentSearchPage
			count := 0
			for {
				page, err := d.SearchContent(ctx, f)
				require.NoError(t, err)
				pages = append(pages, page)
				count += len(page.Matches)
				if page.NextCursor == 0 {
					break
				}
				f.Cursor = page.NextCursor
			}
			assert.Equal(t, tc.matches, count)
			_, err = d.getWriter().ExecContext(ctx, "DELETE FROM stats WHERE key=?", toolSubstringStateKey)
			require.NoError(t, err)
			f.Cursor = 0
			for _, want := range pages {
				page, err := d.SearchContent(ctx, f)
				require.NoError(t, err)
				assert.Equal(t, want, page)
				f.Cursor = page.NextCursor
			}
		})
	}
}

func TestToolSubstringBuildScansUntilReady(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	seedSearchSession(t, d, "s", "proj", [][2]string{{"assistant", "running"}})
	countMessagesForSubstringIndex(t, d, "s")
	_, err := d.getWriter().ExecContext(ctx, `INSERT INTO tool_calls(message_id, session_id, tool_name, category, input_json)
 SELECT id, session_id, 'Read', 'Read', 'unindexedneedle' FROM messages WHERE session_id='s'`)
	require.NoError(t, err)
	_, err = d.getWriter().ExecContext(ctx, `WITH n(i) AS (VALUES(1),(2),(3)) INSERT INTO tool_calls(message_id,session_id,tool_name,category,input_json) SELECT m.id,m.session_id,'Read','Read','other' FROM messages m,n WHERE m.session_id='s'`)
	require.NoError(t, err)
	f := ContentSearchFilter{Pattern: "unindexedneedle", Sources: []string{"tool_input"}, Limit: 10}
	candidates, err := testSubstringCandidates(t, d, ctx, f, []string{f.Pattern})
	require.NoError(t, err)
	require.NotEmpty(t, candidates.toolInput.sql)
	dropToolSubstringIndexForTest(t, d)
	pending, err := prepareToolSubstringIndex(ctx, d.getWriter())
	require.NoError(t, err)
	require.True(t, pending)
	snapshot, err := d.BeginMessageSnapshot(ctx)
	require.NoError(t, err)
	candidates, err = d.substringCandidates(ctx, snapshot.tx, f, [][]string{{f.Pattern}}, substringMaterializeLimit, toolSubstringCandidateLimit, 1024)
	require.NoError(t, err)
	hits, _, err := exactContentRows(ctx, snapshot.tx, f, candidates, 0)
	require.NoError(t, err)
	require.NoError(t, snapshot.Close())
	require.Len(t, hits, 1)
	done, err := buildToolSubstringBatch(ctx, d.getWriter(), newToolSubstringBuilder())
	require.NoError(t, err)
	require.False(t, done)
	_, err = d.getWriter().ExecContext(ctx, `UPDATE tool_calls SET input_json='updatedneedle' WHERE session_id='s' AND input_json='unindexedneedle'`)
	require.NoError(t, err)
	for !done {
		done, err = buildToolSubstringBatch(ctx, d.getWriter(), newToolSubstringBuilder())
		require.NoError(t, err)
	}
	assert.Empty(t, substringHits(t, d, f))
	assert.Len(t, substringHits(t, d, ContentSearchFilter{Pattern: "updatedneedle", Sources: []string{"tool_input"}, Limit: 10}), 1)
}

func TestToolSubstringCursorSurvivesAnotherHandleRebuild(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "archive.db")
	d := testDBAtPath(t, path, "source")
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	seedSearchSession(t, d, "s", "project", [][2]string{{"assistant", "running"}})
	_, err := d.getWriter().ExecContext(ctx, `WITH n(i) AS (VALUES(1),(2),(3),(4))
 INSERT INTO tool_calls(message_id,session_id,tool_name,category,input_json)
 SELECT m.id,m.session_id,'Read','Read',CASE WHEN i=1 THEN ? ELSE 'later' END FROM messages m,n WHERE m.session_id='s'`, "earlyneedle"+strings.Repeat("x", 1<<20))
	require.NoError(t, err)
	other, err := OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, other.Close()) })
	dropToolSubstringIndexForTest(t, d)
	pending, err := prepareToolSubstringIndex(ctx, d.getWriter())
	require.NoError(t, err)
	require.True(t, pending)
	done, err := buildToolSubstringBatch(ctx, d.getWriter(), newToolSubstringBuilder())
	require.NoError(t, err)
	require.False(t, done)
	var progress string
	require.NoError(t, d.getReader().QueryRow(ctx, "SELECT CAST(value AS TEXT) FROM stats WHERE key=?", toolSubstringStateKey).Scan(&progress))
	firstProgress := progress
	pending, err = prepareToolSubstringIndex(ctx, other.getWriter())
	require.NoError(t, err)
	require.True(t, pending)
	require.NoError(t, other.getReader().QueryRow(ctx, "SELECT CAST(value AS TEXT) FROM stats WHERE key=?", toolSubstringStateKey).Scan(&progress))
	assert.Equal(t, firstProgress, progress)
	dropToolSubstringIndexForTest(t, other)
	pending, err = prepareToolSubstringIndex(ctx, other.getWriter())
	require.NoError(t, err)
	require.True(t, pending)
	for !done {
		done, err = buildToolSubstringBatch(ctx, d.getWriter(), newToolSubstringBuilder())
		require.NoError(t, err)
	}
	var matches int
	require.NoError(t, d.getReader().QueryRow(ctx, `SELECT count(*) FROM tool_input_trigram_fts WHERE tool_input_trigram_fts MATCH '"ear" AND "arl"'`).Scan(&matches))
	assert.Equal(t, 1, matches)
	assert.True(t, hasToolSubstringIndex(ctx, d.getReader()))
	assert.Len(t, substringHits(t, d, ContentSearchFilter{Pattern: "earlyneedle", Sources: []string{"tool_input"}, Limit: 10}), 1)
}

func TestToolSubstringConcurrentBuilds(t *testing.T) {
	// Mutates package-level toolSubstringBatchRows; keep this test serial.
	origBatchRows := toolSubstringBatchRows
	toolSubstringBatchRows = 32
	t.Cleanup(func() { toolSubstringBatchRows = origBatchRows })

	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "archive.db")
	d := testDBAtPath(t, path, "source")
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	seedSearchSession(t, d, "s", "project", [][2]string{{"assistant", "running"}})
	_, err := d.getWriter().ExecContext(ctx, `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<256)
 INSERT INTO tool_calls(message_id,session_id,tool_name,category,input_json)
 SELECT m.id,m.session_id,'Read','Read',CASE WHEN i=1 THEN 'earlyneedle' ELSE 'other' END FROM messages m,n WHERE m.session_id='s'`)
	require.NoError(t, err)
	other, err := OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, other.Close()) })
	dropToolSubstringIndexForTest(t, d)
	pending, err := prepareToolSubstringIndex(ctx, d.getWriter())
	require.NoError(t, err)
	require.True(t, pending)
	start := make(chan struct{})
	errs := make(chan error, 2)
	for _, store := range []*DB{d, other} {
		go func() {
			<-start
			if _, err := prepareToolSubstringIndex(ctx, store.getWriter()); err != nil {
				errs <- err
				return
			}
			for {
				done, err := buildToolSubstringBatch(ctx, store.getWriter(), newToolSubstringBuilder())
				if err != nil || done {
					errs <- err
					return
				}
			}
		}()
	}
	close(start)
	first, second := <-errs, <-errs
	require.NoError(t, first)
	require.NoError(t, second)
	assert.True(t, hasToolSubstringIndex(ctx, d.getReader()))
	assert.Len(t, substringHits(t, d, ContentSearchFilter{Pattern: "earlyneedle", Sources: []string{"tool_input"}, Limit: 10}), 1)
}

func TestToolSubstringUnknownVersionsRemainUntouched(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	seedSearchSession(t, d, "s", "project", [][2]string{{"assistant", "running"}})
	_, err := d.getWriter().ExecContext(ctx, `WITH n(i) AS (VALUES(1),(2),(3),(4)) INSERT INTO tool_calls(message_id,session_id,tool_name,category,input_json) SELECT m.id,m.session_id,'Read','Read',CASE WHEN i=1 THEN 'futureword' ELSE 'other' END FROM messages m,n WHERE m.session_id='s'`)
	require.NoError(t, err)
	for _, state := range []string{"1", "2:ready", "2:0:7"} {
		t.Run(state, func(t *testing.T) {
			_, err := d.getWriter().ExecContext(ctx, "INSERT OR REPLACE INTO stats(key,value) VALUES(?,?)", toolSubstringStateKey, state)
			require.NoError(t, err)
			assert.False(t, hasToolSubstringIndex(ctx, d.getReader()))
			f := ContentSearchFilter{Pattern: "futureword", Sources: []string{"tool_input"}, Limit: 10}
			candidates, err := testSubstringCandidates(t, d, ctx, f, []string{f.Pattern})
			require.NoError(t, err)
			assert.Empty(t, candidates.toolInput.sql)
			assert.Len(t, substringHits(t, d, f), 1)
			pending, err := prepareToolSubstringIndex(ctx, d.getWriter())
			require.NoError(t, err)
			assert.False(t, pending)

			require.NoError(t, d.DropToolIndex(ctx))
			var got string
			require.NoError(t, d.getReader().QueryRow(ctx, "SELECT value FROM stats WHERE key=?", toolSubstringStateKey).Scan(&got))
			assert.Equal(t, state, got)
			var objects int
			require.NoError(t, d.getReader().QueryRow(ctx, `SELECT count(*) FROM sqlite_master WHERE (type='table' AND name GLOB 'tool_*_trigram_fts') OR (type='trigger' AND name GLOB 'tool_*_trigram_fts_a?')`).Scan(&objects))
			assert.Equal(t, 12, objects)
		})
	}
}

func TestToolSubstringSelectivity(t *testing.T) {
	t.Run("scope and fields", func(t *testing.T) {
		d := testDB(t)
		ctx := t.Context()
		seedSearchSession(t, d, "local", "local", [][2]string{{"assistant", "running"}})
		seedSearchSession(t, d, "remote", "remote", [][2]string{{"assistant", "running"}})
		countMessagesForSubstringIndex(t, d, "local")
		countMessagesForSubstringIndex(t, d, "remote")
		_, err := d.getWriter().ExecContext(ctx, `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<100)
	 INSERT INTO tool_calls(message_id, session_id, tool_name, category, input_json, result_content)
	 SELECT m.id, m.session_id, 'Read', 'Read', 'scopeword', 'scopeword' FROM messages m, n WHERE m.session_id='remote'`)
		require.NoError(t, err)
		_, err = d.getWriter().ExecContext(ctx, `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<30)
	 INSERT INTO tool_calls(message_id, session_id, tool_name, category, input_json, result_content)
	 SELECT m.id, m.session_id, 'Read', 'Read', CASE WHEN i=1 THEN 'scopeword' ELSE 'other' END, 'scopeword' FROM messages m, n WHERE m.session_id='local'`)
		require.NoError(t, err)
		f := ContentSearchFilter{Pattern: "scopeword", Project: "local", Sources: []string{"tool_input", "tool_result"}, Limit: 50}
		candidates, err := testSubstringCandidates(t, d, ctx, f, []string{f.Pattern})
		require.NoError(t, err)
		assert.Empty(t, candidates.toolInput.sql)
		assert.Empty(t, candidates.toolResult.sql)
		archive := f
		archive.Project = ""
		archiveCandidates, err := testSubstringCandidates(t, d, ctx, archive, []string{f.Pattern})
		require.NoError(t, err)
		assert.Empty(t, archiveCandidates.toolInput.sql)
		excluded := archive
		excluded.ExcludeProject = "remote"
		excludedCandidates, err := testSubstringCandidates(t, d, ctx, excluded, []string{f.Pattern})
		require.NoError(t, err)
		assert.Empty(t, excludedCandidates.toolInput.sql)
		indexed := substringHits(t, d, f)
		assert.Equal(t, indexed, substringHits(t, d, excluded))
		require.Len(t, indexed, 31)
	})
	t.Run("index within project", func(t *testing.T) {
		d := testDB(t)
		ctx := t.Context()
		seedSearchSession(t, d, "local", "local", [][2]string{{"assistant", "running"}})
		seedSearchSession(t, d, "remote", "remote", [][2]string{{"assistant", "running"}})
		_, err := d.getWriter().ExecContext(ctx, `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<120)
	 INSERT INTO tool_calls(message_id,session_id,tool_name,category,input_json)
	 SELECT m.id,m.session_id,'Read','Read',CASE WHEN n.i=1 THEN 'scopedneedle' ELSE 'other' END FROM messages m,n WHERE m.session_id='local'`)
		require.NoError(t, err)
		_, err = d.getWriter().ExecContext(ctx, `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<20)
	 INSERT INTO tool_calls(message_id,session_id,tool_name,category,input_json)
	 SELECT m.id,m.session_id,'Read','Read','scopedneedle' FROM messages m,n WHERE m.session_id='remote'`)
		require.NoError(t, err)
		f := ContentSearchFilter{Pattern: "scopedneedle", Project: "local", Sources: []string{"tool_input"}, Limit: 20}
		candidates, err := testSubstringCandidates(t, d, ctx, f, []string{f.Pattern})
		require.NoError(t, err)
		require.NotEmpty(t, candidates.toolInput.sql)
		indexed := substringHits(t, d, f)
		require.Len(t, indexed, 1)
		_, err = d.getWriter().ExecContext(ctx, "DELETE FROM stats WHERE key=?", toolSubstringStateKey)
		require.NoError(t, err)
		assert.Equal(t, indexed, substringHits(t, d, f))
	})
	for _, tc := range []struct {
		name       string
		remoteRows int
		allMatch   bool
	}{
		{"small scope scans global matches", 40, true},
		{"scoped share differs from global", 20, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			seedSearchSession(t, d, "local", "local", [][2]string{{"assistant", "running"}})
			seedSearchSession(t, d, "remote", "remote", [][2]string{{"assistant", "running"}})
			_, err := d.getWriter().ExecContext(ctx, `WITH n(i) AS (VALUES(1),(2),(3),(4))
	 INSERT INTO tool_calls(message_id,session_id,tool_name,category,input_json)
	 SELECT m.id,m.session_id,'Read','Read',CASE WHEN n.i=1 THEN 'scopedneedle' ELSE 'other' END FROM messages m,n WHERE m.session_id='local'`)
			require.NoError(t, err)
			_, err = d.getWriter().ExecContext(ctx, `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<?)
	 INSERT INTO tool_calls(message_id,session_id,tool_name,category,input_json)
	 SELECT m.id,m.session_id,'Read','Read',CASE WHEN i=1 OR ? THEN 'scopedneedle' ELSE 'other' END FROM messages m,n WHERE m.session_id='remote'`, tc.remoteRows, tc.allMatch)
			require.NoError(t, err)
			f := ContentSearchFilter{Pattern: "scopedneedle", Project: "local", Sources: []string{"tool_input"}, Limit: 20}
			candidates, err := testSubstringCandidates(t, d, ctx, f, []string{f.Pattern})
			require.NoError(t, err)
			assert.Empty(t, candidates.toolInput.sql)
			page, err := d.SearchContent(ctx, f)
			require.NoError(t, err)
			require.Len(t, page.Matches, 1)
			assert.Equal(t, "tool_input", page.Matches[0].Location)
		})
	}
}

func TestToolSubstringBuildBatchBounds(t *testing.T) {
	t.Run("large row", func(t *testing.T) {
		origLarge := toolSubstringLargeBatchBytes
		toolSubstringLargeBatchBytes = 1 << 20
		t.Cleanup(func() { toolSubstringLargeBatchBytes = origLarge })

		d := testDB(t)
		ctx := t.Context()
		seedSearchSession(t, d, "s", "proj", [][2]string{{"assistant", "running"}})
		_, err := d.getWriter().ExecContext(ctx, `INSERT INTO tool_calls(message_id, session_id, tool_name, category, input_json)
	 SELECT id, session_id, 'Read', 'Read', ? FROM messages WHERE session_id='s'`, "small")
		require.NoError(t, err)
		_, err = d.getWriter().ExecContext(ctx, `INSERT INTO tool_calls(message_id, session_id, tool_name, category, input_json)
	 SELECT id, session_id, 'Read', 'Read', ? FROM messages WHERE session_id='s'`, strings.Repeat("x", (1<<20)+1))
		require.NoError(t, err)
		dropToolSubstringIndexForTest(t, d)
		pending, err := prepareToolSubstringIndex(ctx, d.getWriter())
		require.NoError(t, err)
		require.True(t, pending)
		done, err := buildToolSubstringBatch(ctx, d.getWriter(), newToolSubstringBuilder())
		require.NoError(t, err)
		require.False(t, done)
		var cursor string
		require.NoError(t, d.getReader().QueryRow(ctx, "SELECT CAST(value AS TEXT) FROM stats WHERE key=?", toolSubstringStateKey).Scan(&cursor))
		assert.Equal(t, "1:0:1", cursor)
		done, err = buildToolSubstringBatch(ctx, d.getWriter(), newToolSubstringBuilder())
		require.NoError(t, err)
		require.False(t, done)
		require.NoError(t, d.getReader().QueryRow(ctx, "SELECT CAST(value AS TEXT) FROM stats WHERE key=?", toolSubstringStateKey).Scan(&cursor))
		assert.Equal(t, "1:0:2", cursor)
	})
	t.Run("large rows packed byte bound", func(t *testing.T) {
		d := testDB(t)
		ctx := t.Context()
		seedSearchSession(t, d, "s", "proj", [][2]string{{"assistant", "running"}})
		// Random text over 64 symbols has almost no repeated trigrams, so
		// packing keeps each 8 KiB row as is. 128 rows reach the 1 MiB packed
		// budget; the 64 MiB raw bound alone would take all 160.
		const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ-_"
		rng := rand.New(rand.NewPCG(1, 2))
		body := make([]byte, 8192)
		for range 160 {
			for i := range body {
				body[i] = alphabet[rng.IntN(len(alphabet))]
			}
			_, err := d.getWriter().ExecContext(ctx, `INSERT INTO tool_calls(message_id, session_id, tool_name, category, input_json)
	 SELECT id, session_id, 'Read', 'Read', ? FROM messages WHERE session_id='s'`, string(body))
			require.NoError(t, err)
		}
		dropToolSubstringIndexForTest(t, d)
		pending, err := prepareToolSubstringIndex(ctx, d.getWriter())
		require.NoError(t, err)
		require.True(t, pending)
		builder := newToolSubstringBuilder()
		var cursor string
		for _, want := range []string{"1:0:128", "1:0:160"} {
			done, err := buildToolSubstringBatch(ctx, d.getWriter(), builder)
			require.NoError(t, err)
			require.False(t, done)
			require.NoError(t, d.getReader().QueryRow(ctx, "SELECT CAST(value AS TEXT) FROM stats WHERE key=?", toolSubstringStateKey).Scan(&cursor))
			assert.Equal(t, want, cursor)
		}
	})
	t.Run("small rows byte bound", func(t *testing.T) {
		d := testDB(t)
		ctx := t.Context()
		seedSearchSession(t, d, "s", "proj", [][2]string{{"assistant", "running"}})
		body := strings.Repeat("a", 4096)
		// 257 * 4 KiB = 1 MiB + 4 KiB: first batch takes 256 rows (1 MiB), second takes row 257.
		_, err := d.getWriter().ExecContext(ctx, `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<257)
	 INSERT INTO tool_calls(message_id,session_id,tool_name,category,input_json)
	 SELECT m.id,m.session_id,'Read','Read',? FROM messages m,n WHERE m.session_id='s'`, body)
		require.NoError(t, err)
		dropToolSubstringIndexForTest(t, d)
		pending, err := prepareToolSubstringIndex(ctx, d.getWriter())
		require.NoError(t, err)
		require.True(t, pending)
		done, err := buildToolSubstringBatch(ctx, d.getWriter(), newToolSubstringBuilder())
		require.NoError(t, err)
		require.False(t, done)
		var cursor string
		require.NoError(t, d.getReader().QueryRow(ctx, "SELECT CAST(value AS TEXT) FROM stats WHERE key=?", toolSubstringStateKey).Scan(&cursor))
		assert.Equal(t, "1:0:256", cursor)
		done, err = buildToolSubstringBatch(ctx, d.getWriter(), newToolSubstringBuilder())
		require.NoError(t, err)
		require.False(t, done)
		require.NoError(t, d.getReader().QueryRow(ctx, "SELECT CAST(value AS TEXT) FROM stats WHERE key=?", toolSubstringStateKey).Scan(&cursor))
		assert.Equal(t, "1:0:257", cursor)
	})
	t.Run("empty rows", func(t *testing.T) {
		d := testDB(t)
		ctx := t.Context()
		seedSearchSession(t, d, "s", "project", [][2]string{{"assistant", "running"}})
		_, err := d.getWriter().ExecContext(ctx, `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<?)
	 INSERT INTO tool_calls(message_id,session_id,tool_name,category,input_json)
	 SELECT m.id,m.session_id,'Read','Read',CASE WHEN i%2=0 THEN NULL ELSE '' END FROM messages m,n WHERE m.session_id='s'`, toolSubstringBatchRows+1)
		require.NoError(t, err)
		dropToolSubstringIndexForTest(t, d)
		pending, err := prepareToolSubstringIndex(ctx, d.getWriter())
		require.NoError(t, err)
		require.True(t, pending)
		done, err := buildToolSubstringBatch(ctx, d.getWriter(), newToolSubstringBuilder())
		require.NoError(t, err)
		require.False(t, done)
		var cursor string
		require.NoError(t, d.getReader().QueryRow(ctx, "SELECT CAST(value AS TEXT) FROM stats WHERE key=?", toolSubstringStateKey).Scan(&cursor))
		assert.Equal(t, fmt.Sprintf("1:0:%d", toolSubstringBatchRows), cursor)
		done, err = buildToolSubstringBatch(ctx, d.getWriter(), newToolSubstringBuilder())
		require.NoError(t, err)
		require.False(t, done)
		require.NoError(t, d.getReader().QueryRow(ctx, "SELECT CAST(value AS TEXT) FROM stats WHERE key=?", toolSubstringStateKey).Scan(&cursor))
		assert.Equal(t, fmt.Sprintf("1:0:%d", toolSubstringBatchRows+1), cursor)
	})
}

func TestRegexRequiredText(t *testing.T) {
	for _, tc := range []struct {
		pattern string
		want    []RegexText
	}{
		{`\bdeadline`, []RegexText{{Text: "deadline"}}},
		{`(?i)invoice`, []RegexText{{Text: "invoice", Fold: true}}},
		{`\d+`, nil},
		{`\bresult.*\bdeadline`, nil},
		{`fo(o).*deadline`, []RegexText{{Text: "foo"}}},
		{`fo(o)`, []RegexText{{Text: "foo"}}},
		{`(?i)KELVINs中文ABC`, nil},
		{`ab\x00cdef`, nil},
		{`\x00abc`, []RegexText{{Text: "abc"}}},
	} {
		t.Run(tc.pattern, func(t *testing.T) {
			assert.Equal(t, tc.want, RegexRequiredText(regexp.MustCompile(tc.pattern)))
		})
	}
	var pattern strings.Builder
	for i := range 20 {
		fmt.Fprintf(&pattern, `\bword%04d `, i)
	}
	re := regexp.MustCompile(pattern.String())
	assert.Empty(t, RegexRequiredText(re))
	sqliteLiterals := regexBodyLiterals(re, requiredLiterals(re.String()))
	assert.Greater(t, len(sqliteLiterals), 8)
	assert.Len(t, capRegexLiterals(sqliteLiterals), 8)
}

func TestToolSubstringScopedUpgrade(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "archive.db")
	openArchive := func() *DB {
		d, err := Open(ctx, path)
		require.NoError(t, err)
		t.Cleanup(func() { _ = d.Close() })
		return d
	}
	d := openArchive()
	seedSearchSession(t, d, "s", "proj", [][2]string{{"assistant", "running"}})
	_, err := d.getWriter().ExecContext(ctx, "UPDATE sessions SET agent='codex', data_version=169 WHERE id='s'")
	require.NoError(t, err)
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		if err := writeUserVersion(ctx, tx, 169); err != nil {
			return err
		}
		return advanceDataVersion(ctx, tx, 170)
	}))
	require.NoError(t, d.Close())
	d = openArchive()
	require.True(t, hasToolSubstringIndex(ctx, d.getReader()))
	_, err = d.getWriter().ExecContext(ctx, `INSERT INTO tool_result_events(session_id,tool_call_message_ordinal,tool_use_id,source,status,content,content_length,event_index)
 VALUES('s',0,'','stdout','success','newneedle',9,0)`)
	require.NoError(t, err)
	_, err = d.getWriter().ExecContext(ctx, `INSERT INTO tool_result_events(session_id,tool_call_message_ordinal,tool_use_id,source,status,content,content_length,event_index)
 SELECT 's',0,'','stdout','success','unrelated',9,i FROM (SELECT 1 AS i UNION ALL SELECT 2 UNION ALL SELECT 3 UNION ALL SELECT 4)`)
	require.NoError(t, err)
	filter := ContentSearchFilter{Pattern: "newneedle", Sources: []string{"tool_result"}, Limit: 10}
	candidates, err := testSubstringCandidates(t, d, ctx, filter, []string{filter.Pattern})
	require.NoError(t, err)
	require.NotEmpty(t, candidates.toolEvent.sql)
	require.Len(t, substringHits(t, d, filter), 1)

	dropToolSubstringIndexForTest(t, d)
	require.NoError(t, d.Close())
	d = openArchive()
	var tables int
	require.NoError(t, d.getReader().QueryRow(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN ('tool_input_trigram_fts','tool_result_trigram_fts','tool_event_trigram_fts')`).Scan(&tables))
	assert.Zero(t, tables)
}

func TestToolSubstringUpgradeRetry(t *testing.T) {
	for _, tc := range []struct {
		name, trigger, triggerName string
		pending, repairPending     bool
	}{
		{"preparation", `CREATE TRIGGER fail_tool_state BEFORE INSERT ON stats WHEN new.key='tool_substring_index_ready' BEGIN SELECT RAISE(FAIL,'injected'); END`, "fail_tool_state", true, false},
		{"repair", `CREATE TRIGGER fail_tool_ready BEFORE UPDATE ON stats WHEN new.key='tool_substring_index_ready' AND new.value='1:ready' BEGIN SELECT RAISE(FAIL,'injected'); END`, "fail_tool_ready", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			d := testDB(t)
			seedSearchSession(t, d, "s", "proj", [][2]string{{"assistant", "running"}})
			require.NoError(t, d.SetSessionDataVersion(ctx, "s", 193))
			_, err := d.getWriter().ExecContext(ctx, `INSERT INTO tool_result_events(session_id,tool_call_message_ordinal,tool_use_id,source,status,content,content_length,event_index) VALUES('s',0,'','stdout','success','needle',6,0)`)
			require.NoError(t, err)
			require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
				if err := writeUserVersion(ctx, tx, 193); err != nil {
					return err
				}
				return advanceDataVersion(ctx, tx, 194)
			}))
			// Older builds dropped the index during a scoped upgrade.
			dropToolSubstringIndexForTest(t, d)
			_, err = d.getWriter().ExecContext(ctx, tc.trigger)
			require.NoError(t, err)
			require.ErrorContains(t, d.CompleteScopedUpgrade(ctx), "injected")
			pending, err := d.ScopedUpgradePending(ctx)
			require.NoError(t, err)
			assert.Equal(t, tc.pending, pending)
			assert.Equal(t, tc.repairPending, d.SearchRepairPending())
			_, err = d.getWriter().ExecContext(ctx, "DROP TRIGGER "+tc.triggerName)
			require.NoError(t, err)
			require.NoError(t, d.CompleteScopedUpgrade(ctx))
			assert.True(t, hasToolSubstringIndex(ctx, d.getReader()))
			assert.False(t, d.SearchRepairPending())
		})
	}
}

func TestToolSubstringDiscoveryFailureRetries(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d, err := Open(ctx, filepath.Join(t.TempDir(), "archive.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	seedSearchSession(t, d, "tools", "proj", [][2]string{{"assistant", "running"}})
	seedToolSubstringRows(t, d, "needle input", "needle result", "needle event")
	for _, stmt := range dropToolSubstringSQL() {
		_, err := d.getWriter().ExecContext(ctx, stmt)
		require.NoError(t, err)
	}
	_, err = d.getWriter().ExecContext(ctx, `DELETE FROM stats WHERE key='tool_substring_index_ready';
		CREATE TRIGGER fail_tool_state BEFORE INSERT ON stats WHEN new.key='tool_substring_index_ready' BEGIN SELECT RAISE(FAIL,'injected'); END`)
	require.NoError(t, err)
	require.ErrorContains(t, d.QueueToolIndexRepair(ctx), "injected")
	select {
	case <-d.SearchRepairQueued():
	default:
		require.FailNow(t, "failed discovery did not queue repair")
	}
	require.ErrorContains(t, d.RepairMessageFTS(ctx), "injected")
	_, err = d.getWriter().ExecContext(ctx, "DROP TRIGGER fail_tool_state")
	require.NoError(t, err)
	require.NoError(t, d.RepairMessageFTS(ctx))
	assert.True(t, hasToolSubstringIndex(ctx, d.getReader()))
	assert.Len(t, substringHits(t, d, ContentSearchFilter{Pattern: "needle event", Sources: []string{"tool_result"}, Limit: 10}), 1)
}

func TestToolSubstringDeferredUpgradeResumesBatch(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "archive.db")
	d := testDBAtPath(t, path, "source")
	seedSearchSession(t, d, "tools", "proj", [][2]string{{"assistant", "running"}})
	seedToolSubstringRows(t, d, "needle input", "needle result", "needle event")
	dropToolSubstringIndexForTest(t, d)
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		if err := writeUserVersion(ctx, tx, 193); err != nil {
			return err
		}
		return advanceDataVersion(ctx, tx, 194)
	}))
	require.NoError(t, d.Close())
	d, err := OpenWithProgress(ctx, path, config.ArchiveContentFull, nil, WithDeferredToolIndex())
	require.NoError(t, err)
	select {
	case <-d.SearchRepairQueued():
		require.FailNow(t, "repair was queued before scoped completion")
	default:
	}
	require.NoError(t, d.CompleteScopedUpgrade(ctx))
	select {
	case <-d.SearchRepairQueued():
	default:
		require.FailNow(t, "scoped completion did not queue repair")
	}
	done, err := buildToolSubstringBatch(ctx, d.getWriter(), newToolSubstringBuilder())
	require.NoError(t, err)
	require.False(t, done)
	var cursor string
	require.NoError(t, d.getReader().QueryRow(ctx, "SELECT value FROM stats WHERE key=?", toolSubstringStateKey).Scan(&cursor))
	require.NoError(t, d.Close())
	d, err = OpenWithProgress(ctx, path, config.ArchiveContentFull, nil, WithDeferredToolIndex())
	require.NoError(t, err)
	defer d.Close()
	var resumed string
	require.NoError(t, d.getReader().QueryRow(ctx, "SELECT value FROM stats WHERE key=?", toolSubstringStateKey).Scan(&resumed))
	assert.Equal(t, cursor, resumed)
	require.NoError(t, d.RepairMessageFTS(ctx))
	assert.True(t, hasToolSubstringIndex(ctx, d.getReader()))
}

func TestSubstringCandidatesLookUpOnce(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	seedSearchSession(t, d, "tools", "proj", [][2]string{{"assistant", "running"}})
	seedToolSubstringRows(t, d, "review agent", "review agent", "review agent")
	reader := d.openReaderDSN(makeDSN(d.path, true))
	original := d.reader.Swap(reader)
	defer func() {
		d.reader.Store(original)
		require.NoError(t, reader.Close())
	}()
	reader.SetMaxOpenConns(1)
	conn, err := reader.Conn(ctx)
	require.NoError(t, err)
	var count atomic.Int64
	var sqlite *sqlite3.SQLiteConn
	require.NoError(t, conn.Raw(func(raw any) error {
		sqlite = raw.(*diagnosticReaderConn).SQLiteConn
		sqlite.RegisterAuthorizer(func(op int, _, name, _ string) int {
			if op == sqlite3.SQLITE_FUNCTION && strings.EqualFold(name, "match") {
				count.Add(1)
			}
			return sqlite3.SQLITE_OK
		})
		return nil
	}))
	require.NoError(t, conn.Close())
	defer sqlite.RegisterAuthorizer(nil)
	f := ContentSearchFilter{Pattern: "review agent", Sources: []string{"tool_input", "tool_result"}, Limit: 50}
	matches, err := searchWithSubstringCandidates(ctx, d, f, [][]string{{f.Pattern}}, func(tx *sql.Tx, candidates substringCandidateFilters) ([]ContentMatch, error) {
		rows, _, err := exactContentRows(ctx, tx, f, candidates, 2)
		return rows, err
	})
	require.NoError(t, err)
	require.NotEmpty(t, matches)
	// SQLite authorizes MATCH twice while preparing each virtual-table query.
	assert.EqualValues(t, 8, count.Load())
}

func TestSubstringCandidatesShareSearchSnapshot(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	seedSearchSession(t, d, "tools", "proj", [][2]string{{"assistant", "review agent"}})
	countMessagesForSubstringIndex(t, d, "tools")
	seedToolSubstringRows(t, d, "review agent", "other", "other")
	f := ContentSearchFilter{Pattern: "review agent", Sources: []string{"messages", "tool_input"}, Limit: 50}
	got, err := searchWithSubstringCandidates(ctx, d, f, [][]string{{f.Pattern}}, func(tx *sql.Tx, candidates substringCandidateFilters) ([]ContentMatch, error) {
		_, err := d.getWriter().ExecContext(ctx, `INSERT INTO tool_calls(message_id,session_id,tool_name,category,input_json) SELECT id,session_id,'Read','Read','review agent' FROM messages WHERE session_id='tools'`)
		require.NoError(t, err)
		_, err = d.getWriter().ExecContext(ctx, `INSERT INTO messages(session_id,ordinal,role,content) VALUES('tools',1,'assistant','review agent')`)
		require.NoError(t, err)
		indexed, _, err := exactContentRows(ctx, tx, f, candidates, 0)
		require.NoError(t, err)
		scanned, _, err := exactContentRows(ctx, tx, f, substringCandidateFilters{sessions: candidates.sessions}, 0)
		require.NoError(t, err)
		assert.Equal(t, scanned, indexed)
		return indexed, nil
	})
	require.NoError(t, err)
	page, err := d.SearchContent(ctx, f)
	require.NoError(t, err)
	assert.Greater(t, len(page.Matches), len(got))
}

func seedToolCandidateFixture(t *testing.T, d *DB, rows, count int) {
	t.Helper()
	ctx := t.Context()
	seedSearchSession(t, d, "tools", "proj", [][2]string{{"assistant", "running"}})
	_, err := d.getWriter().ExecContext(ctx, `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<?)
INSERT INTO tool_calls(message_id,session_id,tool_name,category,input_json,result_content)
SELECT m.id,m.session_id,'Read','Read',CASE WHEN i<=? THEN 'review agent' ELSE 'other' END,CASE WHEN i<=? THEN 'review agent' ELSE 'other' END FROM messages m,n WHERE m.session_id='tools'`, rows, count, count)
	require.NoError(t, err)
	_, err = d.getWriter().ExecContext(ctx, `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<?)
INSERT INTO tool_result_events(session_id,tool_call_message_ordinal,tool_use_id,source,status,content,content_length,event_index)
SELECT 'tools',0,'','stdout','success',CASE WHEN i<=? THEN 'review agent' ELSE 'other' END,12,i FROM n`, rows, count)
	require.NoError(t, err)
}

func TestToolSubstringCandidateLimitFallsBackToScan(t *testing.T) {
	oldPage := contentSessionPage
	contentSessionPage = 1
	t.Cleanup(func() { contentSessionPage = oldPage })
	for _, count := range []int{0, 4, 5} {
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			seedToolCandidateFixture(t, d, 40, count)
			for _, id := range []string{"a", "b", "c"} {
				seedSearchSession(t, d, id, "proj", [][2]string{{"user", "other"}})
			}
			for _, source := range []string{"tool_input", "tool_result"} {
				for _, cursor := range []int{0, 2} {
					f := ContentSearchFilter{Pattern: "review agent", Sources: []string{source}, Limit: 2, Cursor: cursor}
					snapshot, err := d.BeginMessageSnapshot(ctx)
					require.NoError(t, err)
					candidates, err := d.substringCandidates(ctx, snapshot.tx, f, [][]string{{f.Pattern}}, 2, 4, 2)
					require.NoError(t, err)
					filters := []substringFilter{candidates.toolInput}
					tables := []string{"content_sub_cands_ti"}
					if source == "tool_result" {
						filters = []substringFilter{candidates.toolResult, candidates.toolEvent}
						tables = []string{"content_sub_cands_tr", "content_sub_cands_te"}
					}
					for _, table := range tables {
						var cached int
						require.NoError(t, snapshot.tx.QueryRowContext(ctx, "SELECT count(*) FROM "+table).Scan(&cached))
						require.LessOrEqual(t, cached, 5)
					}
					for _, filter := range filters {
						switch count {
						case 0:
							require.True(t, filter.empty)
						case 5:
							require.Empty(t, filter.sql)
						default:
							require.NotEmpty(t, filter.sql)
						}
					}
					indexed, total, err := exactContentRows(ctx, snapshot.tx, f, candidates, 2)
					require.NoError(t, err)
					scanned, scanTotal, err := exactContentRows(ctx, snapshot.tx, f, substringCandidateFilters{sessions: candidates.sessions}, 2)
					require.NoError(t, err)
					require.Equal(t, scanned, indexed)
					require.Equal(t, scanTotal, total)
					if count == 4 {
						table, alias := "tool_calls", "tc"
						if source == "tool_result" {
							table, alias = "tool_result_events", "tre"
						}
						union, args := substringUnion(f, "session_id IN (?)", []any{"tools"}, candidates)
						var details []string
						func() {
							rows, err := snapshot.tx.QueryContext(ctx, "EXPLAIN QUERY PLAN "+union, args...)
							require.NoError(t, err)
							defer rows.Close()
							for rows.Next() {
								var id, parent, unused int
								var detail string
								require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
								details = append(details, detail)
							}
							require.NoError(t, rows.Err())
						}()
						require.Contains(t, strings.Join(details, " "), "SEARCH "+alias+" USING INDEX idx_"+table+"_session")
					}
					require.NoError(t, snapshot.Close())
				}
			}
		})
	}
}

func TestToolSubstringCandidateScope(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	seedSearchSession(t, d, "local", "local", [][2]string{{"assistant", "running"}})
	seedSearchSession(t, d, "remote", "remote", [][2]string{{"assistant", "running"}})
	_, err := d.getWriter().ExecContext(ctx, `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<20)
INSERT INTO tool_calls(message_id,session_id,tool_name,category,input_json)
SELECT m.id,m.session_id,'Read','Read',CASE WHEN m.session_id='local' AND i<=2 THEN 'review agent' ELSE 'other' END FROM messages m,n WHERE m.session_id='remote' OR i<=4`)
	require.NoError(t, err)
	f := ContentSearchFilter{Pattern: "review agent", Project: "local", Sources: []string{"tool_input"}}
	snapshot, err := d.BeginMessageSnapshot(ctx)
	require.NoError(t, err)
	defer snapshot.Close()
	candidates, err := d.substringCandidates(ctx, snapshot.tx, f, [][]string{{f.Pattern}}, 3, toolSubstringCandidateLimit, 1024)
	require.NoError(t, err)
	require.Empty(t, candidates.toolInput.sql)
}

func TestPrefixedAlternativesLimit(t *testing.T) {
	re, err := syntax.Parse(`prefix(aa|bb|cc|dd|ee|ff|gg|hh|ii)`, syntax.Perl)
	require.NoError(t, err)
	assert.Nil(t, prefixedAlternatives(re.Sub[0], re.Sub[1]))
}

func TestNestedRegexAlternatives(t *testing.T) {
	pattern := strings.Repeat("a(", 64) + "b(xx|.)" + strings.Repeat("|.)", 64)
	assert.Equal(t, [][]RegexText{{{Text: "a"}}}, requiredLiteralGroups(pattern))
}

func TestRequiredLiteralGroups(t *testing.T) {
	for _, tc := range []struct {
		pattern string
		want    [][]RegexText
	}{
		{`function.*ENOSPC|funding.*EPIPE`, [][]RegexText{{{Text: "function"}, {Text: "ENOSPC"}}, {{Text: "funding"}, {Text: "EPIPE"}}}},
		{`.*needle(foo(one|two|three|four|five)|bar(six|seven|eight|nine|ten))`, [][]RegexText{{{Text: "needle"}}}},
		{`(a1x|b2y|c3z)needle(foo|qux|zap)`, [][]RegexText{{{Text: "a1x"}, {Text: "needle"}}, {{Text: "b2y"}, {Text: "needle"}}, {{Text: "c3z"}, {Text: "needle"}}}},
		{`zzfive|zzold`, [][]RegexText{{{Text: "zzfive"}}, {{Text: "zzold"}}}},
		{`zz(five|old)`, [][]RegexText{{{Text: "zzfive"}}, {{Text: "zzold"}}}},
		{`zzfive|zzold|zzoak`, [][]RegexText{{{Text: "zzfive"}}, {{Text: "zzold"}}, {{Text: "zzoak"}}}},
		{`zzfive|zzoa[kr]`, [][]RegexText{{{Text: "zzfive"}}, {{Text: "zzoa"}}}},
		{`function|funding`, [][]RegexText{{{Text: "function"}}, {{Text: "funding"}}}},
		{`foo(?:alpha|zebra)bar`, [][]RegexText{{{Text: "fooalpha"}, {Text: "bar"}}, {{Text: "foozebra"}, {Text: "bar"}}}},
		{`(?i)(alpha|beta)`, [][]RegexText{{{Text: "alpha", Fold: true}}, {{Text: "beta", Fold: true}}}},
		{`foo|.*`, [][]RegexText{nil}},
		{`(?i)sk|abcdef`, [][]RegexText{nil}},
		{`common(?:a1|a2|a3|a4|a5|a6|a7|a8|a9)`, [][]RegexText{{{Text: "common"}, {Text: "a"}}}},
		{`common(?:alpha|bravo|charlie|delta|echo|foxtrot|golf|hotel|india)`, [][]RegexText{{{Text: "common"}}}},
	} {
		t.Run(tc.pattern, func(t *testing.T) { assert.Equal(t, tc.want, requiredLiteralGroups(tc.pattern)) })
	}
	reporter := `/model.{0,50}(astra|xhigh)|model_reasoning_effort.{0,12}(medium|high)|/effort xhigh|/effort.{0,20}xhigh|xhigh.{0,30}enter`
	groups := requiredLiteralGroups(reporter)
	require.Len(t, groups, 7)
	for _, group := range groups {
		assert.NotEmpty(t, group)
	}
	pattern := `unique-rare.*common fixed portion`
	assert.Equal(t, [][]RegexText{requiredLiterals(pattern)}, requiredLiteralGroups(pattern))
	query, ok := substringIndexGroupsQuery([][]string{{"alpha"}, {"zebra"}})
	require.True(t, ok)
	assert.Contains(t, query, " OR ")
	assert.Contains(t, query, `"alp"`)
	assert.Contains(t, query, `"zeb"`)
	long := "abcdefghijklmnopqrstuvwxyz0123456789ABCDEFGHIJ"
	query, ok = substringIndexGroupsQuery([][]string{{long}, {long}})
	require.True(t, ok)
	parts := strings.Split(query, " OR ")
	require.Len(t, parts, 2)
	for _, part := range parts {
		assert.Equal(t, maxSubstringIndexTrigrams, strings.Count(part, `" AND "`)+1)
	}
	_, ok = substringIndexGroupsQuery([][]string{{"alpha"}, {"xy"}})
	assert.False(t, ok)
}

func TestLiteralPrefilterCandidateRows(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	insertSession(t, d, "literal-candidates", "proj", func(s *Session) { s.UserMessageCount = 1 })
	require.NoError(t, d.ReplaceSessionMessages(ctx, "literal-candidates", []Message{{SessionID: "literal-candidates", Ordinal: 0, Role: "assistant", HasToolUse: true, ToolCalls: []ToolCall{
		{ToolName: "Bash", InputJSON: `{"command":"needle"}`},
		{ToolName: "Bash", InputJSON: `{"command":"\\u006e eedle"}`},
		{ToolName: "Bash", InputJSON: `tools.exec_command({cmd:"else"})`},
		{ToolName: "Bash", InputJSON: `{"command":"unrelated"}`},
	}}}))
	f := ContentSearchFilter{Pattern: "needle", Mode: "literal", Sources: []string{"tool_input"}, SessionID: "literal-candidates", IncludeOneShot: true}
	snapshot, err := d.BeginMessageSnapshot(ctx)
	require.NoError(t, err)
	defer snapshot.Close()
	scope, args := sessionScopeSubquery(f)
	rows, err := regexCandidateRows(ctx, snapshot.tx, f, [][]RegexText{LiteralRequiredText(f.Pattern)}, scope, args, substringCandidateFilters{})
	require.NoError(t, err)
	defer rows.Close()
	count := 0
	for rows.Next() {
		count++
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, 3, count)
	query, _ := substringIndexQuery("needle")
	escapeQuery, _ := substringIndexQuery(`\u00`)
	codeQuery, _ := substringIndexQuery("tools.")
	var indexed int
	err = snapshot.tx.QueryRowContext(ctx, `SELECT count(*) FROM tool_input_trigram_fts WHERE tool_input_trigram_fts MATCH ?`, "("+query+") OR ("+escapeQuery+") OR ("+codeQuery+")").Scan(&indexed)
	require.NoError(t, err)
	assert.Equal(t, 3, indexed)
}
