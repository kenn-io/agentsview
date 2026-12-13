package db

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
)

// insertTitledSession adds a session whose transcript never matches a search,
// so only its title or opening message can. A negative day leaves it undated.
func insertTitledSession(t *testing.T, d *DB, id, project, display, name, opening string, day int) {
	t.Helper()
	insertSession(t, d, id, project, func(s *Session) {
		if day >= 0 {
			s.EndedAt = Ptr(fmt.Sprintf("2026-06-%02dT00:00:00Z", day+1))
		}
		s.FirstMessage = Ptr(opening)
	})
	_, err := d.getWriter().ExecContext(t.Context(),
		"UPDATE sessions SET display_name=NULLIF(?, ''), session_name=NULLIF(?, '') WHERE id=?", display, name, id)
	require.NoError(t, err)
	insertMessages(t, d, asstMsg(id, 0, "unrelated"))
}

func titleIndexFixture(t *testing.T, d *DB) {
	t.Helper()
	requireFTS(t, d)
	insertTitledSession(t, d, "shown", "project-a", "malwarescan report", "", "hello", 8)
	insertTitledSession(t, d, "hidden", "project-a", "quiet title", "malwarescan hidden", "hello", 9)
	insertTitledSession(t, d, "opening", "project-b", "", "", "run MalwareScan on C:\\100%_done now", 6)
	insertTitledSession(t, d, "unicode", "project-a", "", "Überprüfung läuft", "hello", 4)
	insertTitledSession(t, d, "words", "project-b", "fix login bug", "", "hello", 2)
	insertTitledSession(t, d, "undated", "project-a", "", "malwarescan undated", "hello", -1)
	for i := range 24 {
		insertTitledSession(t, d, fmt.Sprintf("filler%02d", i), "project-a", "", "", "common opening", i%5)
	}
}

var titleIndexFilters = []SearchFilter{
	{Query: "malwarescan"},
	{Query: "malwarescan", Project: "project-a"},
	{Query: "malwarescan", DateFrom: "2026-06-05", DateTo: "2026-06-09"},
	{Query: "ÜBERPRÜFUNG"},
	{Query: "Überprüfung"},
	{Query: "100%_done"},
	{Query: "login bug"},
	{Query: `"fix login"`},
	{Query: "ix"},
	{Query: "common"},
	{Query: "midbuild"},
}

// titleIndexPages returns pages 1 and 3 of every filter in both sorts.
func titleIndexPages(t *testing.T, d *DB) []SearchPage {
	t.Helper()
	var pages []SearchPage
	for _, f := range titleIndexFilters {
		for _, sort := range []string{"relevance", "recency"} {
			for _, cursor := range []int{0, 2} {
				f.Sort, f.Cursor, f.Limit = sort, cursor, 1
				page, err := d.search(t.Context(), f, false)
				require.NoError(t, err)
				pages = append(pages, page)
			}
		}
	}
	return pages
}

// scanTitlePages returns the pages search gives without the title index.
func scanTitlePages(t *testing.T, d *DB) []SearchPage {
	t.Helper()
	setState := func(value string) {
		_, err := d.getWriter().ExecContext(t.Context(),
			"UPDATE stats SET value=? WHERE key=?", value, sessionNameIndexStateKey)
		require.NoError(t, err)
	}
	var state string
	require.NoError(t, d.getReader().QueryRow(t.Context(),
		"SELECT CAST(value AS TEXT) FROM stats WHERE key=?", sessionNameIndexStateKey).Scan(&state))
	setState(sessionNameIndexVersion + ":0")
	defer setState(state)
	return titleIndexPages(t, d)
}

func TestSearchSessionNameIndexReadsOnlyListedOpenings(t *testing.T) {
	d := testDB(t)
	titleIndexFixture(t, d)
	require.True(t, hasSessionNameIndex(t.Context(), d.getReader()))
	read := recordOpeningReads(t, d)
	for _, sort := range []string{"relevance", "recency"} {
		for _, project := range []string{"", "project-a"} {
			clear(read)
			page, err := d.Search(t.Context(), SearchFilter{
				Query: "malwarescan", Sort: sort, Project: project, Limit: 10,
			})
			require.NoError(t, err)
			assert.NotEmpty(t, page.Results)
			assert.NotContains(t, read, "common opening", "%s %q", sort, project)
			assert.NotContains(t, read, "quiet title", "%s %q", sort, project)
		}
	}
}

func TestSearchSessionNameIndexMatchesScan(t *testing.T) {
	d := testDB(t)
	titleIndexFixture(t, d)
	require.True(t, hasSessionNameIndex(t.Context(), d.getReader()))
	assert.Equal(t, scanTitlePages(t, d), titleIndexPages(t, d))
}

// The title index's rowid list drives the name select. A project filter uses
// the project index instead, which holds the rowid too.
func TestSearchSessionNameIndexPlanUsesRowidList(t *testing.T) {
	d := testDB(t)
	titleIndexFixture(t, d)
	for _, sort := range []string{"relevance", "recency"} {
		for project, step := range map[string]string{
			"":          `(?m)^SEARCH s USING INTEGER PRIMARY KEY \(rowid=\?\)`,
			"project-a": `(?m)^SEARCH s USING (COVERING )?INDEX idx_sessions_project `,
		} {
			plan := strings.Join(searchPlan(t, d, SearchFilter{
				Query: "malwarescan", Sort: sort, Project: project, Limit: 2,
			}), "\n")
			assert.Regexp(t, step, plan, "%s %q", sort, project)
			assert.NotRegexp(t, `(?m)^SCAN s($| )`, plan, "%s %q", sort, project)
		}
	}
}

// Searching a small project must not read the matching titles of another.
func TestSearchSessionNameIndexSkipsOtherProjects(t *testing.T) {
	d := testDB(t)
	titleIndexFixture(t, d)
	insertTitledSession(t, d, "small", "project-small", "", "", "malwarescan small", 3)
	read := recordOpeningReads(t, d)
	for _, sort := range []string{"relevance", "recency"} {
		f := SearchFilter{Query: "malwarescan", Sort: sort, Project: "project-small", Limit: 2}
		clear(read)
		page, err := d.Search(t.Context(), f)
		require.NoError(t, err)
		assert.Equal(t, []string{"small"}, searchResultIDs(page.Results), sort)
		assert.Equal(t, map[string]bool{"malwarescan small": true}, read, sort)
	}
}

func TestSearchSessionNameIndexTracksWrites(t *testing.T) {
	d := testDB(t)
	titleIndexFixture(t, d)
	ctx := t.Context()
	ids := func(query string) []string {
		t.Helper()
		page, err := d.Search(ctx, SearchFilter{Query: query, Sort: "recency", Limit: 10})
		require.NoError(t, err)
		return searchResultIDs(page.Results)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := d.getWriter().ExecContext(ctx, query, args...)
		require.NoError(t, err)
	}
	insertTitledSession(t, d, "new", "project-a", "", "zebrafish", "hello", 1)
	assert.Equal(t, []string{"new"}, ids("zebrafish"))
	exec("UPDATE sessions SET display_name='pangolin' WHERE id='new'")
	assert.Empty(t, ids("zebrafish"))
	assert.Equal(t, []string{"new"}, ids("pangolin"))
	exec("UPDATE sessions SET display_name=NULL WHERE id='new'")
	assert.Empty(t, ids("pangolin"))
	assert.Equal(t, []string{"new"}, ids("zebrafish"))
	exec("UPDATE sessions SET first_message='axolotl' WHERE id='new'")
	assert.Equal(t, []string{"new"}, ids("axolotl"))
	exec("DELETE FROM sessions WHERE id='new'")
	assert.Empty(t, ids("zebrafish"))
	require.NoError(t, d.Vacuum(ctx))
	assert.Equal(t, []string{"shown", "opening", "undated"}, ids("malwarescan"))
}

func TestSearchSessionNameIndexBuildsInBackground(t *testing.T) {
	for _, tc := range []struct{ name, toolState string }{
		{"current tool index", ""},
		{"newer tool index", "99:ready"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Cleanup(SetToolSubstringBatchRowsForTest(4))
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "archive.db")
			d := testDBAtPath(t, path, "source")
			titleIndexFixture(t, d)
			for _, stmt := range []string{
				"DROP TRIGGER session_name_trigram_fts_ai",
				"DROP TRIGGER session_name_trigram_fts_ad",
				"DROP TRIGGER session_name_trigram_fts_au",
				"DROP TABLE session_name_trigram_fts",
				"DELETE FROM stats WHERE key='session_name_index_ready'",
			} {
				_, err := d.getWriter().ExecContext(ctx, stmt)
				require.NoError(t, err)
			}
			if tc.toolState != "" {
				_, err := d.getWriter().ExecContext(ctx,
					"UPDATE stats SET value=? WHERE key=?", tc.toolState, toolSubstringStateKey)
				require.NoError(t, err)
			}
			want := titleIndexPages(t, d)
			require.NoError(t, d.Close())

			d, err := OpenWithProgress(ctx, path, config.ArchiveContentFull, nil, WithDeferredToolIndex())
			require.NoError(t, err)
			defer func() { assert.NoError(t, d.Close()) }()
			require.True(t, d.SearchRepairPending())
			assert.Equal(t, want, titleIndexPages(t, d))

			done, err := buildToolSubstringBatch(ctx, d.getWriter(), newToolSubstringBuilder())
			require.NoError(t, err)
			require.False(t, done)
			assert.False(t, hasSessionNameIndex(ctx, d.getReader()))
			insertTitledSession(t, d, "midbuild", "project-a", "", "midbuild session", "hello", 3)
			want = titleIndexPages(t, d)

			require.NoError(t, d.RepairMessageFTS(ctx))
			assert.False(t, d.SearchRepairPending())
			require.True(t, hasSessionNameIndex(ctx, d.getReader()))
			assert.Equal(t, want, titleIndexPages(t, d))
		})
	}
}
