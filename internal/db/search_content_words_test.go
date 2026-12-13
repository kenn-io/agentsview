package db

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// seedWordSearch stores one session per entry, newest first, each holding one
// assistant message. A tool result is attached when result is set.
func seedWordSearch(t *testing.T, d *DB, project string, entries ...[3]string) {
	t.Helper()
	for i, e := range entries {
		id, content, result := e[0], e[1], e[2]
		ended := "2026-05-20T12:00:" + itoa(59-i) + "Z"
		insertSession(t, d, id, project, func(s *Session) {
			s.Agent = "claude"
			s.UserMessageCount = 2
			s.EndedAt = &ended
		})
		msg := Message{SessionID: id, Role: "assistant", Content: content, Timestamp: ended}
		if result != "" {
			msg.ToolCalls = []ToolCall{{ToolName: "Bash", Category: "Bash", ToolUseID: "tu-" + id, ResultContent: result}}
		}
		require.NoError(t, d.ReplaceSessionMessages(t.Context(), id, []Message{msg}))
	}
}

func TestSearchContentWordsFallsBackWhenImportDropsFTS(t *testing.T) {
	d := testDB(t)
	requireFTS(t, d)
	seedWordSearch(t, d, "proj", [3]string{"exact", "invoice rounding decision", ""})
	f := ContentSearchFilter{Pattern: "invoice rounding decision", Limit: 50, Sources: []string{"messages"}}
	q, ok := contentWordsQuery(f.Pattern)
	require.True(t, ok)
	require.NoError(t, d.DropFTS(t.Context()))

	page, err := d.searchContentWordsOrSubstring(t.Context(), f, q)
	require.NoError(t, err)
	require.Len(t, page.Matches, 1)
	assert.Equal(t, "exact", page.Matches[0].SessionID)
	assert.Contains(t, page.Matches[0].Snippet, f.Pattern)
}

func TestRankedWordSessionScope(t *testing.T) {
	oldProbe, oldScoped := wordRareProbeLimit, wordScopedIndexMaxMessages
	t.Cleanup(func() { wordRareProbeLimit, wordScopedIndexMaxMessages = oldProbe, oldScoped })
	wordRareProbeLimit = 2
	d := testDB(t)
	requireFTS(t, d)
	seedWordSearch(t, d, "chosen",
		[3]string{"a", "alpha beta gamma delta", ""},
		[3]string{"b", "alpha beta gamma", ""},
		[3]string{"c", "alpha beta gamma", ""},
		[3]string{"d", "alpha beta", ""},
		[3]string{"e", "alpha beta", ""},
		[3]string{"f", "alpha", ""},
	)
	seedWordSearch(t, d, "other", [3]string{"outside", "alpha beta gamma delta", ""})
	_, err := d.getWriter().ExecContext(t.Context(), `UPDATE sessions SET started_at = ended_at`)
	require.NoError(t, err)
	_, err = d.getWriter().ExecContext(t.Context(), `UPDATE sessions SET started_at = '2026-05-19T12:00:00Z', ended_at = '2026-05-19T12:00:00Z' WHERE id = 'f'`)
	require.NoError(t, err)
	_, err = d.getWriter().ExecContext(t.Context(), `UPDATE stats SET value = 1000000 WHERE key = 'message_count'`)
	require.NoError(t, err)
	for _, mode := range []string{"fts", "hybrid"} {
		for _, filter := range []ContentSearchFilter{
			{Project: "chosen", ExcludeSessionIDs: []string{"b"}},
			{Project: "chosen", DateFrom: "2026-05-20", DateTo: "2026-05-20"},
			{},
		} {
			filter.Mode, filter.Pattern, filter.Limit = mode, "alpha beta gamma delta epsilon", 20
			filter.KeywordOnly = mode == "hybrid"
			wordScopedIndexMaxMessages = 1000
			want, err := d.SearchContent(t.Context(), filter)
			require.NoError(t, err)
			require.NotEmpty(t, want.Matches, "mode=%s filter=%+v", mode, filter)
			wordScopedIndexMaxMessages = 0
			got, err := d.SearchContent(t.Context(), filter)
			require.NoError(t, err)
			assert.Equal(t, want, got, "mode=%s filter=%+v", mode, filter)
			if filter.DateFrom != "" {
				var ids []string
				for _, match := range got.Matches {
					ids = append(ids, match.SessionID)
				}
				assert.ElementsMatch(t, []string{"a", "b", "c", "d", "e"}, ids)
			}
		}
	}
}

func TestRankedWordPageUsesSelectedSessions(t *testing.T) {
	oldProbe, oldScoped := wordRareProbeLimit, wordScopedIndexMaxMessages
	t.Cleanup(func() { wordRareProbeLimit, wordScopedIndexMaxMessages = oldProbe, oldScoped })
	wordRareProbeLimit, wordScopedIndexMaxMessages = 2, 0
	d := testDB(t)
	requireFTS(t, d)
	seedWordSearch(t, d, "proj",
		[3]string{"a", "alpha beta gamma", ""},
		[3]string{"b", "alpha beta gamma", ""},
		[3]string{"c", "alpha beta gamma", ""},
		[3]string{"outside", "alpha beta gamma", ""},
	)
	f := ContentSearchFilter{Pattern: "alpha beta gamma", Mode: "fts", Limit: 20}
	q, ok := contentWordsQuery(f.Pattern)
	require.True(t, ok)
	filter := lexicalMessageFilter(f)
	tx, err := d.BeginReadTx(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })
	sessions, ranks, count, err := listWordScopeSessions(t.Context(), tx, filter)
	require.NoError(t, err)
	for i, session := range sessions {
		if session.id == "outside" {
			sessions = append(sessions[:i], sessions[i+1:]...)
			delete(ranks, session.id)
			break
		}
	}
	for _, pattern := range []string{"alpha beta gamma", "alpha beta gamma delta"} {
		f.Pattern = pattern
		q, ok = contentWordsQuery(pattern)
		require.True(t, ok)
		where, args := filter.fullWhere(q)
		matches, err := selectRankedWordPage(t.Context(), tx, f, q, sessions, ranks, count, where, args, 0, 20)
		require.NoError(t, err)
		var ids []string
		for _, match := range matches {
			ids = append(ids, match.SessionID)
		}
		assert.ElementsMatch(t, []string{"a", "b", "c"}, ids, pattern)
	}
}

func TestRankedWordSessionScopeInvalidUTF8(t *testing.T) {
	oldProbe, oldScoped := wordRareProbeLimit, wordScopedIndexMaxMessages
	t.Cleanup(func() { wordRareProbeLimit, wordScopedIndexMaxMessages = oldProbe, oldScoped })
	wordRareProbeLimit, wordScopedIndexMaxMessages = 2, 0
	d := testDB(t)
	requireFTS(t, d)
	invalidID := "session-\xff"
	seedWordSearch(t, d, "chosen",
		[3]string{invalidID, "alpha beta", ""},
		[3]string{"b", "alpha beta", ""},
		[3]string{"c", "alpha beta", ""},
	)
	page, err := d.SearchContent(t.Context(), ContentSearchFilter{Pattern: "alpha beta gamma", Mode: "fts", Limit: 20})
	require.NoError(t, err)
	require.Len(t, page.Matches, 3)
	assert.Equal(t, invalidID, page.Matches[0].SessionID)
}

type wordHit struct {
	session, location string
	words             int
}

func wordHits(page ContentSearchPage) []wordHit {
	out := make([]wordHit, len(page.Matches))
	for i, m := range page.Matches {
		out[i] = wordHit{m.SessionID, m.Location, m.MatchedWords}
	}
	return out
}

func TestSearchContentKeepsSubstringSearch(t *testing.T) {
	d := testDB(t)
	requireFTS(t, d)
	seedWordSearch(t, d, "proj",
		[3]string{"curly-tool", "no match", "found “invoices need” here"},
		[3]string{"tool", "ran the report", "invoice rounding decision recorded"},
	)
	for _, tc := range []struct {
		name   string
		filter ContentSearchFilter
		want   []wordHit
	}{
		{
			"fully quoted substring includes tool results",
			ContentSearchFilter{Pattern: `“invoice rounding decision”`},
			[]wordHit{{"tool", "tool_result", 0}},
		},
		{
			"curly quotes without messages are literal",
			ContentSearchFilter{Pattern: `“invoices need”`, Sources: []string{"tool_result"}},
			[]wordHit{{"curly-tool", "tool_result", 0}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			page, err := d.SearchContent(t.Context(), tc.filter)
			require.NoError(t, err)
			assert.Equal(t, tc.want, wordHits(page))
		})
	}
}

func TestSearchContentExplicitFTSKeepsFTS5(t *testing.T) {
	d := testDB(t)
	requireFTS(t, d)
	seedWordSearch(t, d, "proj",
		[3]string{"forms", "the build fixes missed files", ""},
		[3]string{"other", "a missing semicolon", ""},
	)
	for pattern, want := range map[string][]wordHit{
		`"fix" "missing"`:      {{"forms", "message", 0}},
		`"fix" OR "semicolon"`: {{"forms", "message", 0}, {"other", "message", 0}},
		`"fix" NOT "build"`:    {},
	} {
		page, err := d.SearchContent(t.Context(), ContentSearchFilter{Pattern: pattern, Mode: "fts"})
		require.NoError(t, err)
		assert.ElementsMatch(t, want, wordHits(page), pattern)
	}
}

func TestSearchContentNaturalPhrasesMatchText(t *testing.T) {
	d := testDB(t)
	requireFTS(t, d)
	seedWordSearch(t, d, "proj",
		[3]string{"phrase", "rounding, of invoices decision", ""},
		[3]string{"stemmed", "round of invoice decision", ""},
		[3]string{"curly", "alpha beta gamma", ""},
		[3]string{"separated", "alpha beta then gamma", ""},
	)
	for _, tc := range []struct {
		pattern, mode string
		want          []wordHit
	}{
		{`decision "rounding of invoices"`, "", []wordHit{{"phrase", "message", 4}}},
		{`decision "rounding of invoices"`, "fts", []wordHit{{"phrase", "message", 4}}},
		{`decision "rounding of invoices"`, "hybrid", []wordHit{{"phrase", "message", 4}}},
		{`"rounding of invoices" decision`, "fts", []wordHit{{"phrase", "message", 4}}},
		{`missing "rounding of invoices"`, "fts", []wordHit{{"phrase", "message", 3}}},
		{"alpha “beta gamma”", "", []wordHit{{"curly", "message", 3}}},
	} {
		page, err := d.SearchContent(t.Context(), ContentSearchFilter{Pattern: tc.pattern, Mode: tc.mode, KeywordOnly: tc.mode == "hybrid"})
		require.NoError(t, err)
		assert.Equal(t, tc.want, wordHits(page), "%s mode %q", tc.pattern, tc.mode)
	}
}

func TestSearchContentPhraseWordPages(t *testing.T) {
	d := testDB(t)
	requireFTS(t, d)
	seedWordSearch(t, d, "proj",
		[3]string{"phrase-heavy", "alpha beta alpha beta alpha beta gamma", ""},
		[3]string{"word-heavy", "alpha beta gamma gamma gamma gamma", ""},
		[3]string{"balanced", "alpha beta gamma", ""},
		[3]string{"partial", "alpha beta", ""},
		[3]string{"partial2", "alpha beta", ""},
		[3]string{"partial3", "alpha beta", ""},
		[3]string{"partial4", "alpha beta", ""},
		[3]string{"partial5", "alpha beta", ""},
	)
	filter := ContentSearchFilter{Pattern: `"alpha beta" gamma`, Mode: "fts", Limit: 20}
	whole, err := d.SearchContent(t.Context(), filter)
	require.NoError(t, err)
	require.Len(t, whole.Matches, 8)
	filter.Limit = 2
	var paged []wordHit
	for range 10 {
		page, err := d.SearchContent(t.Context(), filter)
		require.NoError(t, err)
		paged = append(paged, wordHits(page)...)
		if page.NextCursor == 0 {
			break
		}
		filter.Cursor = page.NextCursor
	}
	assert.Equal(t, wordHits(whole), paged)
}

func TestSearchContentWordPagesFollowExactTotal(t *testing.T) {
	d := testDB(t)
	requireFTS(t, d)
	seedWordSearch(t, d, "proj",
		[3]string{"exact-1", "alpha beta gamma one", ""},
		[3]string{"all-1", "gamma beta alpha", ""},
		[3]string{"exact-2", "alpha beta gamma two", ""},
		[3]string{"some-1", "alpha only", ""},
		[3]string{"exact-3", "alpha beta gamma three", ""},
		[3]string{"all-2", "beta gamma alpha", ""},
		[3]string{"some-2", "beta and gamma", ""},
	)
	var paged []wordHit
	cursor := 0
	for range 10 {
		page, err := d.SearchContent(t.Context(), ContentSearchFilter{Pattern: "alpha beta gamma", Limit: 2, Cursor: cursor})
		require.NoError(t, err)
		paged = append(paged, wordHits(page)...)
		if page.NextCursor == 0 {
			break
		}
		assert.Equal(t, cursor+2, page.NextCursor)
		cursor = page.NextCursor
	}
	whole, err := d.SearchContent(t.Context(), ContentSearchFilter{Pattern: "alpha beta gamma", Limit: 50})
	require.NoError(t, err)
	assert.Equal(t, wordHits(whole), paged)
	sessions := make([]string, len(paged))
	for i, h := range paged {
		sessions[i] = h.session
	}
	assert.Equal(t, []string{"exact-1", "exact-2", "exact-3"}, sessions[:3])
	assert.Equal(t, []string{"all-1", "all-2"}, sessions[3:5])
	assert.Equal(t, []string{"some-2", "some-1"}, sessions[5:])
	assert.Equal(t, []int{3, 3, 2, 1}, []int{paged[3].words, paged[4].words, paged[5].words, paged[6].words})

	page, err := d.SearchContent(t.Context(), ContentSearchFilter{Pattern: "alpha beta gamma", Limit: 2, Cursor: 7})
	require.NoError(t, err)
	assert.Empty(t, page.Matches)
	assert.Zero(t, page.NextCursor)
}

func TestSearchContentWordTierOrder(t *testing.T) {
	for _, tc := range []struct {
		name    string
		filter  ContentSearchFilter
		entries [][3]string
		want    []wordHit
		update  string
	}{
		{"default", ContentSearchFilter{Pattern: "alpha beta missing"}, [][3]string{{"newer", "alpha beta long", ""}, {"older", "alpha beta", ""}}, []wordHit{{"newer", "message", 2}, {"older", "message", 2}}, ""},
		{"fts", ContentSearchFilter{Pattern: "alpha beta missing", Mode: "fts"}, [][3]string{{"older", "alpha beta", ""}, {"newer", "alpha beta filler filler filler filler filler filler filler filler", ""}}, []wordHit{{"older", "message", 2}, {"newer", "message", 2}}, `UPDATE sessions SET ended_at = CASE id WHEN 'older' THEN '2026-01-01T00:00:00Z' ELSE '2026-06-01T00:00:00Z' END`},
		{"hybrid", ContentSearchFilter{Pattern: "alpha beta missing", Mode: "hybrid", KeywordOnly: true}, [][3]string{{"older", "alpha beta", ""}, {"newer", "alpha beta filler filler filler filler filler filler filler filler", ""}}, []wordHit{{"older", "message", 2}, {"newer", "message", 2}}, `UPDATE sessions SET ended_at = CASE id WHEN 'older' THEN '2026-01-01T00:00:00Z' ELSE '2026-06-01T00:00:00Z' END`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			requireFTS(t, d)
			seedWordSearch(t, d, "proj", tc.entries...)
			if tc.update != "" {
				_, err := d.getWriter().Exec(t.Context(), tc.update)
				require.NoError(t, err)
			}
			page, err := d.SearchContent(t.Context(), tc.filter)
			require.NoError(t, err)
			assert.Equal(t, tc.want, wordHits(page))
		})
	}
	t.Run("fts-ordinal", func(t *testing.T) {
		d := testDB(t)
		requireFTS(t, d)
		for _, tc := range []struct {
			id      string
			ordinal int
		}{{"later", 5}, {"earlier", 1}} {
			insertSession(t, d, tc.id, "proj", func(s *Session) { s.UserMessageCount = 2 })
			require.NoError(t, d.InsertMessages(t.Context(), []Message{{SessionID: tc.id, Ordinal: tc.ordinal, Role: "user", Content: "alpha beta"}}))
		}
		page, err := d.SearchContent(t.Context(), ContentSearchFilter{Pattern: "alpha beta", Mode: "fts"})
		require.NoError(t, err)
		assert.Equal(t, []wordHit{{"earlier", "message", 2}, {"later", "message", 2}}, wordHits(page))
	})
}

func TestSearchContentWordPagesWithFilteredTiers(t *testing.T) {
	d := testDB(t)
	requireFTS(t, d)
	seedWordSearch(t, d, "other", [3]string{"excluded-1", "alpha beta", ""}, [3]string{"excluded-2", "alpha beta", ""})
	seedWordSearch(t, d, "chosen", [3]string{"partial-2", "alpha beta", ""}, [3]string{"partial-1", "gamma", ""})
	for _, tc := range []struct {
		cursor int
		want   []wordHit
	}{
		{0, []wordHit{{"partial-2", "message", 2}, {"partial-1", "message", 1}}},
		{1, []wordHit{{"partial-1", "message", 1}}},
	} {
		page, err := d.SearchContent(t.Context(), ContentSearchFilter{Pattern: "alpha beta gamma", Project: "chosen", Limit: 2, Cursor: tc.cursor})
		require.NoError(t, err)
		assert.Equal(t, tc.want, wordHits(page), "cursor %d", tc.cursor)
	}
}

func TestSearchContentWordPagesSkipFilteredMessages(t *testing.T) {
	d := testDB(t)
	requireFTS(t, d)
	for i, m := range []Message{
		{SessionID: "system", Role: "user", Content: "alpha beta gamma", IsSystem: true},
		{SessionID: "two", Role: "assistant", Content: "alpha beta"},
		{SessionID: "one", Role: "assistant", Content: "gamma"},
	} {
		ended := "2026-05-20T12:00:" + itoa(59-i) + "Z"
		insertSession(t, d, m.SessionID, "proj", func(s *Session) {
			s.UserMessageCount = 2
			s.EndedAt = &ended
		})
		m.Timestamp = ended
		require.NoError(t, d.ReplaceSessionMessages(t.Context(), m.SessionID, []Message{m}))
	}
	for _, mode := range []string{"substring", "fts", "hybrid"} {
		page, err := d.SearchContent(t.Context(), ContentSearchFilter{
			Pattern: "gamma beta alpha", Mode: mode, Sources: []string{"messages"},
			ExcludeSystem: true, KeywordOnly: mode == "hybrid", Limit: 2,
		})
		require.NoError(t, err)
		assert.Equal(t, []wordHit{{"two", "message", 2}, {"one", "message", 1}}, wordHits(page), mode)
	}
}

// TestSearchContentWordsRareCommonAndBatchBoundaries shrinks the probe,
// batch, and scoped-index thresholds so a compact fixture exercises every
// word-ranking path (all-rare, 1-common+rare, 2-common+rare with both rare and
// common intersections, 3-common multi-batch with lower-tier spillover, common
// quoted phrases, ExcludeSystem across batches, and scoped vs unscoped BM25).
func TestSearchContentWordsRareCommonAndBatchBoundaries(t *testing.T) {
	prevProbe := wordRareProbeLimit
	prevBatch := wordWalkFirstBatch
	prevScoped := wordScopedIndexMaxMessages
	t.Cleanup(func() {
		wordRareProbeLimit = prevProbe
		wordWalkFirstBatch = prevBatch
		wordScopedIndexMaxMessages = prevScoped
	})
	wordRareProbeLimit = 3
	wordWalkFirstBatch = 4
	wordScopedIndexMaxMessages = 10

	d := testDB(t)
	requireFTS(t, d)
	ctx := t.Context()

	type seedRow struct {
		id, project, content string
		isSystem             bool
	}
	// Ordered newest first (s00 newest .. s23 oldest).
	rows := []seedRow{
		{"s00", "chosen", "ask opus common phrase here", false},
		{"s01", "chosen", "ask opus common phrase system", true},
		{"s02", "chosen", "ask only common phrase", false},
		{"s03", "chosen", "opus only common phrase", false},
		{"s04", "chosen", "build only common phrase", false},
		{"s05", "chosen", "ask build pair in batch two", false},
		{"s06", "chosen", "opus build pair in batch two", false},
		{"s07", "chosen", "ask opus pair in batch two", false},
		{"s08", "chosen", "ask fable pair in batch three", false},
		{"s09", "chosen", "fable opus ask all three", false},
		{"s10", "chosen", "quartz fable rare pair", false},
		{"s11", "chosen", "ask build opus all three common", false},
		{"s12", "other", "ask opus common phrase out of project", false},
		{"s13", "other", "ask opus common phrase out of project", false},
		{"s14", "other", "ask opus build common phrase out of project", false},
		{"s15", "other", "ask opus build common phrase out of project", false},
		{"s16", "other", "ask build out of project", false},
		{"s17", "other", "opus build out of project", false},
		{"s18", "other", "ask out of project", false},
		{"s19", "other", "opus out of project", false},
		{"s20", "other", "build out of project", false},
		{"s21", "other", "quartz only out of project", false},
		{"s22", "other", "fable only out of project", false},
		{"s23", "other", "xylophone rare out of project", false},
	}
	for i, r := range rows {
		ended := fmt.Sprintf("2026-05-20T12:00:%02dZ", 59-i)
		insertSession(t, d, r.id, r.project, func(s *Session) {
			s.Agent = "claude"
			s.UserMessageCount = 2
			s.EndedAt = &ended
		})
		require.NoError(t, d.ReplaceSessionMessages(ctx, r.id, []Message{{
			SessionID: r.id, Role: "assistant", Content: r.content, Timestamp: ended, IsSystem: r.isSystem,
		}}))
	}

	t.Run("2 common + 1 rare substring order and paging", func(t *testing.T) {
		f := ContentSearchFilter{Pattern: "ask opus and fable", Project: "chosen", Limit: 2}
		var paged []wordHit
		for range 10 {
			page, err := d.SearchContent(ctx, f)
			require.NoError(t, err)
			paged = append(paged, wordHits(page)...)
			if page.NextCursor == 0 {
				break
			}
			f.Cursor = page.NextCursor
		}
		want := []wordHit{
			{"s09", "message", 3},
			{"s00", "message", 2},
			{"s01", "message", 2},
			{"s07", "message", 2},
			{"s08", "message", 2},
			{"s11", "message", 2},
			{"s02", "message", 1},
			{"s03", "message", 1},
			{"s05", "message", 1},
			{"s06", "message", 1},
			{"s10", "message", 1},
		}
		assert.Equal(t, want, paged)
	})

	t.Run("1 common + 2 rare pigeonhole bound", func(t *testing.T) {
		page, err := d.SearchContent(ctx, ContentSearchFilter{
			Pattern: "ask quartz and fable", Project: "chosen", Limit: 5,
		})
		require.NoError(t, err)
		assert.Equal(t, []wordHit{
			{"s08", "message", 2},
			{"s09", "message", 2},
			{"s10", "message", 2},
			{"s00", "message", 1},
			{"s01", "message", 1},
		}, wordHits(page))
	})

	t.Run("all rare terms", func(t *testing.T) {
		page, err := d.SearchContent(ctx, ContentSearchFilter{
			Pattern: "xylophone quartz fable", Limit: 10,
		})
		require.NoError(t, err)
		assert.Equal(t, []wordHit{
			{"s10", "message", 2},
			{"s08", "message", 1},
			{"s09", "message", 1},
			{"s21", "message", 1},
			{"s22", "message", 1},
			{"s23", "message", 1},
		}, wordHits(page))
	})

	t.Run("3 common terms keep batch-two tier-2 matches ahead of batch-one tier-1", func(t *testing.T) {
		// Batch 1 (s00..s03) has 2 tier-2 matches (s00, s01) and 2 tier-1 matches (s02, s03).
		// With Limit=4, batch 2's tier-2 matches (s05, s06, s07) and tier-3 match (s11)
		// must still rank ahead of batch 1's tier-1 matches.
		page, err := d.SearchContent(ctx, ContentSearchFilter{
			Pattern: "ask opus build", Project: "chosen", Limit: 4,
		})
		require.NoError(t, err)
		assert.Equal(t, []wordHit{
			{"s11", "message", 3},
			{"s00", "message", 2},
			{"s01", "message", 2},
			{"s05", "message", 2},
		}, wordHits(page))
	})

	t.Run("exclude system advances across batches", func(t *testing.T) {
		page, err := d.SearchContent(ctx, ContentSearchFilter{
			Pattern: "ask opus and fable", Project: "chosen", ExcludeSystem: true, Limit: 3,
		})
		require.NoError(t, err)
		assert.Equal(t, []wordHit{
			{"s09", "message", 3},
			{"s00", "message", 2},
			{"s07", "message", 2},
		}, wordHits(page))
	})

	t.Run("common quoted phrase across substring fts and hybrid", func(t *testing.T) {
		// "common phrase" matches 9 rows (> wordRareProbeLimit=3), exercising
		// the non-rare phrase path in both recency and ranked modes.
		for _, tc := range []struct {
			name, mode, project string
			wantSessions        []string
		}{
			{"substring scoped", "substring", "chosen", []string{"s00", "s01", "s02", "s03", "s04"}},
			{"fts scoped", "fts", "chosen", []string{"s00", "s01", "s02", "s03", "s04"}},
			{"fts unscoped", "fts", "", []string{"s00", "s01", "s12", "s13", "s14", "s15", "s02", "s03", "s04"}},
			{"hybrid unscoped", "hybrid", "", []string{"s00", "s12", "s13", "s14", "s15", "s02", "s03", "s04"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				page, err := d.SearchContent(ctx, ContentSearchFilter{
					Pattern:     `"common phrase" ask opus`,
					Mode:        tc.mode,
					Project:     tc.project,
					Sources:     []string{"messages"},
					Limit:       20,
					KeywordOnly: tc.mode == "hybrid",
				})
				require.NoError(t, err)
				got := make([]string, len(page.Matches))
				for i, m := range page.Matches {
					got[i] = m.SessionID
				}
				assert.ElementsMatch(t, tc.wantSessions, got)
				// Verify tiers are strictly non-increasing.
				for i := 1; i < len(page.Matches); i++ {
					assert.GreaterOrEqual(t, page.Matches[i-1].MatchedWords, page.Matches[i].MatchedWords)
				}
			})
		}
	})

	t.Run("fts and hybrid unscoped and scoped parity", func(t *testing.T) {
		for _, mode := range []string{"fts", "hybrid"} {
			for _, project := range []string{"chosen", ""} {
				page, err := d.SearchContent(ctx, ContentSearchFilter{
					Pattern:     "ask opus and fable",
					Mode:        mode,
					Project:     project,
					Sources:     []string{"messages"},
					Limit:       5,
					KeywordOnly: mode == "hybrid",
				})
				require.NoError(t, err)
				require.Len(t, page.Matches, 5, "%s project=%q", mode, project)
				assert.Equal(t, "s09", page.Matches[0].SessionID, "%s project=%q", mode, project)
				assert.Equal(t, 3, page.Matches[0].MatchedWords)
				for i := 1; i < len(page.Matches); i++ {
					assert.Equal(t, 2, page.Matches[i].MatchedWords, "%s project=%q idx=%d", mode, project, i)
				}
			}
		}
	})
}

func TestSearchContentWordsSnippetFallbackForStemmedAndDiacriticMatch(t *testing.T) {
	d := testDB(t)
	requireFTS(t, d)
	ctx := t.Context()

	filler := strings.Repeat("padding ", 60)
	seedWordSearch(t, d, "proj",
		[3]string{"diacritic", filler + "café espresso " + filler, ""},
		[3]string{"stemmed", filler + "organizing schedules " + filler, ""},
	)
	for _, tc := range []struct {
		pattern, wantSession, wantSub string
	}{
		{"cafe absentword", "diacritic", "café"},
		{"organization absentword", "stemmed", "organizing"},
	} {
		page, err := d.SearchContent(ctx, ContentSearchFilter{
			Pattern: tc.pattern, Mode: "substring", Project: "proj", Limit: 10,
		})
		require.NoError(t, err)
		require.Len(t, page.Matches, 1, tc.pattern)
		assert.Equal(t, tc.wantSession, page.Matches[0].SessionID)
		assert.Contains(t, page.Matches[0].Snippet, tc.wantSub)
	}
}
