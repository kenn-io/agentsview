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
	t.Parallel()
	d := testDB(t)
	requireFTS(t, d)
	seedWordSearch(t, d, "proj", [3]string{"exact", "invoice rounding decision", ""})
	f := ContentSearchFilter{Pattern: "invoice rounding decision", Limit: 50, Sources: []string{"messages"}}
	q, ok := contentWordsQuery(f.Pattern, foldFTSQuery)
	require.True(t, ok)
	require.NoError(t, d.DropFTS(t.Context()))

	page, err := d.searchContentWordsOrSubstring(t.Context(), f, q)
	require.NoError(t, err)
	require.Len(t, page.Matches, 1)
	assert.Equal(t, "exact", page.Matches[0].SessionID)
	assert.Contains(t, page.Matches[0].Snippet, f.Pattern)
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
		[3]string{"curly-tool", "他说“你好”", "found invoices need here"},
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
			"curly quotes inside guillemets are part of the substring",
			ContentSearchFilter{Pattern: `«他说“你好”»`},
			[]wordHit{{"curly-tool", "message", 0}},
		},
		{
			"spaces just inside guillemets are not part of the substring",
			ContentSearchFilter{Pattern: "«\u00a0invoice rounding decision\u202f»"},
			[]wordHit{{"tool", "tool_result", 0}},
		},
		{
			"closing curly quotes on both sides",
			ContentSearchFilter{Pattern: `”invoice rounding decision”`},
			[]wordHit{{"tool", "tool_result", 0}},
		},
		{
			"curly quotes also delimit tool-only substrings",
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
	t.Parallel()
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
	t.Parallel()
	d := testDB(t)
	requireFTS(t, d)
	seedWordSearch(t, d, "proj",
		[3]string{"phrase", "rounding, of invoices decision", ""},
		[3]string{"stemmed", "round of invoice decision", ""},
		[3]string{"curly", "alpha beta gamma", ""},
		[3]string{"separated", "alpha beta then gamma", ""},
		[3]string{"both", "connection refused server.example", ""},
		[3]string{"partial", "connection refused", ""},
		[3]string{"nested", "bug release v2 notes", ""},
		[3]string{"inner", "bug v2", ""},
	)
	for _, tc := range []struct {
		pattern, mode string
		want          []wordHit
	}{
		{`decision "rounding of invoices"`, "", []wordHit{{"phrase", "message", 4}}},
		{`decision "rounding of invoices"`, "fts", []wordHit{{"phrase", "message", 4}}},
		{`decision "rounding of invoices"`, "hybrid", []wordHit{{"phrase", "message", 4}}},
		{`"rounding of invoices" decision`, "fts", []wordHit{{"phrase", "message", 4}}},
		{`"connection refused" server.example`, "fts", []wordHit{{"both", "message", 3}, {"partial", "message", 2}}},
		{`missing "rounding of invoices"`, "fts", []wordHit{{"phrase", "message", 3}}},
		{"alpha “beta gamma”", "", []wordHit{{"curly", "message", 3}}},
		{"bug «release “v2” notes»", "", []wordHit{{"nested", "message", 4}}},
		{"bug «release “v2” notes»", "fts", []wordHit{{"nested", "message", 4}}},
		{"bug «release “v2” notes»", "hybrid", []wordHit{{"nested", "message", 4}}},
	} {
		page, err := d.SearchContent(t.Context(), ContentSearchFilter{Pattern: tc.pattern, Mode: tc.mode, KeywordOnly: tc.mode == "hybrid"})
		require.NoError(t, err)
		assert.Equal(t, tc.want, wordHits(page), "%s mode %q", tc.pattern, tc.mode)
	}
}

func TestSearchContentPhraseWordPages(t *testing.T) {
	t.Parallel()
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

func TestSearchContentWordsListAccentedExactMatchOnce(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	requireFTS(t, d)
	seedWordSearch(t, d, "proj",
		[3]string{"exact", "café menu", ""},
		[3]string{"words", "menu of the cafe", ""},
	)
	for _, limit := range []int{1, 50} {
		var sessions []string
		for cursor := 0; ; {
			page, err := d.SearchContent(t.Context(), ContentSearchFilter{Pattern: "cafe menu", Limit: limit, Cursor: cursor})
			require.NoError(t, err)
			for _, hit := range wordHits(page) {
				sessions = append(sessions, hit.session)
			}
			if cursor = page.NextCursor; cursor == 0 {
				break
			}
		}
		assert.Equal(t, []string{"exact", "words"}, sessions, "limit %d", limit)
	}
}

func TestSearchContentWordPagesFollowExactTotal(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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

	t.Run("multiple common terms plus a rare term stay session scoped", func(t *testing.T) {
		page, err := d.SearchContent(ctx, ContentSearchFilter{
			Pattern: "ask opus quartz", Mode: "fts", Project: "chosen",
			ExcludeSessionIDs: []string{"s02"}, Limit: 20,
		})
		require.NoError(t, err)
		got := make([]string, len(page.Matches))
		for i, m := range page.Matches {
			got[i] = m.SessionID
		}
		assert.ElementsMatch(t, []string{"s00", "s01", "s03", "s05", "s06", "s07", "s08", "s09", "s10", "s11"}, got)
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
	t.Parallel()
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

func TestSearchContentRankedWordStreamBatchesScores(t *testing.T) {
	oldBatch := wordStreamVerifyBatch
	t.Cleanup(func() { wordStreamVerifyBatch = oldBatch })
	wordStreamVerifyBatch = 4
	d := testDB(t)
	requireFTS(t, d)
	insertSession(t, d, "batch", "chosen")
	// Four distinct scores with three ties each make two batches of six.
	messages := make([]Message, 12)
	for i := range messages {
		messages[i] = Message{SessionID: "batch", Ordinal: i, Role: "assistant", Content: "alpha " + strings.Repeat("filler ", i%4)}
	}
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "batch", messages))
	snapshot, err := d.BeginMessageSnapshot(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, snapshot.Close()) })

	for _, mode := range []string{"fts", "hybrid"} {
		t.Run(mode, func(t *testing.T) {
			order := "f.rank, m.ordinal, m.id"
			if mode == "hybrid" {
				order = "f.rank, m.id"
			}
			rows, err := snapshot.tx.QueryContext(t.Context(), `SELECT m.id FROM messages_fts f JOIN messages m ON m.id = f.rowid WHERE f.content MATCH 'alpha' ORDER BY `+order)
			require.NoError(t, err)
			defer rows.Close()
			var expected []int64
			for rows.Next() {
				var id int64
				require.NoError(t, rows.Scan(&id))
				expected = append(expected, id)
			}
			require.NoError(t, rows.Err())
			require.NoError(t, rows.Close())
			require.Len(t, expected, len(messages))

			// The filter sees the JSON array supplied to each verification query
			// and rejects the single-score arrays that unbatched queries send.
			picked, err := streamRankedCandidates(t.Context(), snapshot.tx, mode, "alpha", "json_array_length(j.json) >= 4", nil, 1, len(messages), nil)
			require.NoError(t, err)
			require.Len(t, picked, len(messages))
			var actual []int64
			for _, c := range picked {
				actual = append(actual, c.id)
			}
			assert.Equal(t, expected, actual)
		})
	}
}

func TestSearchContentRankedWordStream(t *testing.T) {
	oldCap, oldStreamLimit := wordScopedIndexMaxMessages, wordStreamMaxPostings
	t.Cleanup(func() { wordScopedIndexMaxMessages, wordStreamMaxPostings = oldCap, oldStreamLimit })
	d := testDB(t)
	requireFTS(t, d)
	for i := range 12 {
		id := fmt.Sprintf("stream-%02d", i)
		project := "chosen"
		if i >= 6 {
			project = "other"
		}
		insertSession(t, d, id, project, func(s *Session) {
			s.Agent = "claude"
			s.MessageCount = 3
			if i == 1 {
				s.Agent = "codex"
			}
			s.UserMessageCount = 2
		})
		messages := []Message{
			{SessionID: id, Role: "assistant", Content: "alpha alpha", IsSystem: i == 2},
			{SessionID: id, Ordinal: 1, Role: "user", Content: "alpha alpha"},
			{SessionID: id, Ordinal: 2, Role: "assistant", Content: "alpha other padding"},
		}
		if i < 3 {
			messages[2].Content = "rareword alpha padding"
		}
		require.NoError(t, d.ReplaceSessionMessages(t.Context(), id, messages))
	}
	_, err := d.getWriter().ExecContext(t.Context(), `UPDATE sessions SET deleted_at = '2026-05-20T12:00:00Z' WHERE id = 'stream-03'`)
	require.NoError(t, err)
	for _, tc := range []struct {
		name         string
		filter       ContentSearchFilter
		cap          int64
		streamLimit  int
		ftsStream    bool
		hybridStream bool
	}{
		{"archive incomplete stream", ContentSearchFilter{}, 1, 12000, true, true},
		{"archive complete stream", ContentSearchFilter{}, 1000, 12000, true, true},
		{"project sparse stream at limit", ContentSearchFilter{Project: "chosen", Pattern: "rareword"}, 1000, 3, true, false},
		{"project sparse scoped above limit", ContentSearchFilter{Project: "chosen", Pattern: "rareword"}, 1000, 2, false, false},
		{"project no matches", ContentSearchFilter{Project: "chosen", Pattern: "absentword"}, 1000, 3, true, false},
		{"agent", ContentSearchFilter{Agent: "codex"}, 1, 12000, false, true},
		{"exclude system", ContentSearchFilter{ExcludeSystem: true}, 1, 12000, true, true},
		{"excluded session", ContentSearchFilter{ExcludeSessionIDs: []string{"stream-00"}}, 1, 30, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wordScopedIndexMaxMessages = tc.cap
			wordStreamMaxPostings = tc.streamLimit
			if tc.filter.Pattern == "" {
				tc.filter.Pattern = "alpha"
			}
			for _, mode := range []string{"fts", "hybrid"} {
				stream := tc.ftsStream
				if mode == "hybrid" {
					stream = tc.hybridStream
				}
				f := tc.filter
				f.Mode = mode
				q, ok := contentWordsQuery(f.Pattern, foldFTSQuery)
				require.True(t, ok)
				filter := lexicalMessageFilter(f)
				if mode == "hybrid" {
					hybridFilter := f
					hybridFilter.ExcludeSystem = true
					filter = lexicalMessageFilter(hybridFilter)
					filter.sessionsWhere, filter.sessionsArgs = semanticContentScopeWhere(f)
					filter.where += " AND m.role IN ('user','assistant')"
				}
				snapshot, err := d.BeginMessageSnapshot(t.Context())
				require.NoError(t, err)
				where, args := filter.fullWhere(q)
				order := "f.rank, m.ordinal, m.id"
				if mode == "hybrid" {
					order = "f.rank, m.id"
				}
				query := `SELECT m.session_id, m.ordinal FROM messages_fts f JOIN messages m ON m.id = f.rowid JOIN sessions s ON s.id = m.session_id WHERE f.content MATCH ? AND ` + where + ` AND EXISTS (SELECT 1 FROM sessions WHERE id = m.session_id AND ` + filter.sessionsWhere + `) ORDER BY ` + order
				queryArgs := append([]any{q.terms[0]}, args...)
				queryArgs = append(queryArgs, filter.sessionsArgs...)
				rows, err := snapshot.tx.QueryContext(t.Context(), query, queryArgs...)
				require.NoError(t, err)
				defer rows.Close()
				var expected []string
				for rows.Next() {
					var session string
					var ordinal int
					require.NoError(t, rows.Scan(&session, &ordinal))
					expected = append(expected, fmt.Sprintf("%s:%d", session, ordinal))
				}
				require.NoError(t, rows.Err())
				require.NoError(t, rows.Close())
				var actual []string
				for offset := 0; offset <= len(expected); offset += 2 {
					_, err := snapshot.tx.ExecContext(t.Context(), `DROP TABLE IF EXISTS temp.content_word_rows`)
					require.NoError(t, err)
					matches, err := selectContentWordPage(t.Context(), snapshot.tx, f, q, filter, offset, 2)
					require.NoError(t, err)
					var scopedRows int
					require.NoError(t, snapshot.tx.QueryRowContext(t.Context(), `SELECT count(*) FROM sqlite_temp_master WHERE type = 'table' AND name = 'content_word_rows'`).Scan(&scopedRows))
					assert.Equal(t, !stream, scopedRows == 1, mode)
					if stream {
						sessions, scopeMessages, _, err := listWordScopeSessions(t.Context(), snapshot.tx, filter, f.SessionID, 0)
						require.NoError(t, err)
						ranks := make(map[string]int, len(sessions))
						for i, s := range sessions {
							ranks[s.id] = i
						}
						baseline, err := selectRankedWordPage(t.Context(), snapshot.tx, f, q, sessions, ranks, scopeMessages, where, args, offset, 2)
						require.NoError(t, err)
						assert.Equal(t, baseline, matches, mode)
					}
					for _, m := range matches {
						actual = append(actual, fmt.Sprintf("%s:%d", m.SessionID, m.Ordinal))
					}
				}
				assert.Equal(t, expected, actual, mode)
				switch tc.name {
				case "agent":
					assert.ElementsMatch(t, []string{"stream-01:0", "stream-01:1", "stream-01:2"}, actual, mode)
				case "exclude system":
					assert.NotContains(t, actual, "stream-02:0", mode)
					assert.Contains(t, actual, "stream-02:1", mode)
				case "excluded session":
					assert.NotContains(t, actual, "stream-00:0", mode)
					assert.NotContains(t, actual, "stream-00:1", mode)
					assert.NotContains(t, actual, "stream-00:2", mode)
					assert.Contains(t, actual, "stream-01:1", mode)
				}
				assert.NotContains(t, actual, "stream-03:0", mode)
				assert.NotContains(t, actual, "stream-03:1", mode)
				assert.NotContains(t, actual, "stream-03:2", mode)
				require.NoError(t, snapshot.Close())
			}
		})
	}
}

func TestSearchContentWordTierStream(t *testing.T) {
	oldProbe, oldScoped := wordRareProbeLimit, wordScopedIndexMaxMessages
	t.Cleanup(func() { wordRareProbeLimit, wordScopedIndexMaxMessages = oldProbe, oldScoped })
	wordRareProbeLimit, wordScopedIndexMaxMessages = 3, 1
	d := testDB(t)
	requireFTS(t, d)
	ctx := t.Context()
	contents := []string{
		"rare alpha bravo " + strings.Repeat("filler ", 1000), "alpha", "bravo filler filler", "alpha bravo filler",
		"alpha filler filler", "bravo filler filler", "alpha bravo filler", "alpha filler filler",
		"rare", "alpha bravo filler", "rare rare alpha", "alpha bravo filler",
	}
	for i, content := range contents {
		id := fmt.Sprintf("tier-%02d", len(contents)-i)
		insertSession(t, d, id, "chosen", func(s *Session) {
			s.Agent = "claude"
			s.UserMessageCount = 2
			if i == 1 {
				s.ParentSessionID = Ptr("tier-12")
			}
			if i >= 5 && i <= 7 {
				s.Project = "other"
			}
		})
		require.NoError(t, d.ReplaceSessionMessages(ctx, id, []Message{{SessionID: id, Role: "assistant", Content: content, IsSystem: i == 4}}))
	}
	_, err := d.getWriter().ExecContext(ctx, `UPDATE sessions SET deleted_at = '2026-05-20T12:00:00Z' WHERE id = 'tier-09'`)
	require.NoError(t, err)
	for _, tc := range []struct {
		name, pattern, mode string
		filter              ContentSearchFilter
		path                string
		useDefaultCap       bool
		checkHybridHits     bool
	}{
		{"two words", "rare alpha", "hybrid", ContentSearchFilter{}, "stream", false, false},
		{"narrow project", "rare alpha", "hybrid", ContentSearchFilter{Project: "other"}, "scoped", true, false},
		{"majority project", "rare alpha", "hybrid", ContentSearchFilter{Project: "chosen"}, "stream", true, false},
		{"top scope", "rare alpha", "hybrid", ContentSearchFilter{Scope: "top"}, "stream", false, true},
		{"three words", "rare alpha bravo", "hybrid", ContentSearchFilter{}, "full", false, false},
		{"keyword", "rare alpha", "fts", ContentSearchFilter{}, "stream", false, false},
		{"keyword majority project", "rare alpha", "fts", ContentSearchFilter{Project: "chosen"}, "stream", true, false},
		{"phrase", `"alpha bravo" filler`, "hybrid", ContentSearchFilter{}, "full", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wordScopedIndexMaxMessages = 1
			if tc.useDefaultCap {
				wordScopedIndexMaxMessages = oldScoped
			}
			f := tc.filter
			f.Pattern, f.Mode = tc.pattern, tc.mode
			q, ok := contentWordsQuery(f.Pattern, foldFTSQuery)
			require.True(t, ok)
			filter := lexicalMessageFilter(f)
			if f.Mode == "hybrid" {
				hybridFilter := f
				hybridFilter.ExcludeSystem = true
				hybridFilter.Scope = ""
				filter = lexicalMessageFilter(hybridFilter)
				filter.sessionsWhere, filter.sessionsArgs = semanticContentScopeWhere(f)
				filter.where += " AND m.role IN ('user','assistant')"
			}
			snapshot, err := d.BeginMessageSnapshot(ctx)
			require.NoError(t, err)
			defer snapshot.Close()
			where, args := filter.fullWhere(q)
			count := make([]string, len(q.terms))
			queryArgs := []any{}
			for i, term := range q.terms {
				count[i] = `(m.id IN (SELECT rowid FROM messages_fts WHERE content MATCH ?))`
				queryArgs = append(queryArgs, term)
			}
			queryArgs = append(queryArgs, q.snippetTerm())
			queryArgs = append(queryArgs, args...)
			queryArgs = append(queryArgs, filter.sessionsArgs...)
			phrase := ""
			if q.match != "" {
				phrase = ` AND m.id IN (SELECT rowid FROM messages_fts WHERE content MATCH ?)`
				queryArgs = append(queryArgs, q.match)
			}
			order := "n DESC, f.rank, m.id"
			if f.Mode == "fts" {
				order = "n DESC, f.rank, m.ordinal, m.id"
			}
			query := `SELECT m.session_id, m.ordinal, ` + strings.Join(count, " + ") + ` AS n FROM messages_fts f JOIN messages m ON m.id = f.rowid JOIN sessions s ON s.id = m.session_id WHERE f.content MATCH ? AND ` + where + ` AND EXISTS (SELECT 1 FROM sessions WHERE id = m.session_id AND ` + filter.sessionsWhere + `)` + phrase + ` ORDER BY ` + order
			rows, err := snapshot.tx.QueryContext(ctx, query, queryArgs...)
			require.NoError(t, err)
			defer rows.Close()
			var expected []string
			for rows.Next() {
				var session string
				var ordinal, n int
				require.NoError(t, rows.Scan(&session, &ordinal, &n))
				expected = append(expected, fmt.Sprintf("%s:%d:%d", session, ordinal, n))
			}
			require.NoError(t, rows.Err())
			require.NoError(t, rows.Close())
			require.NotEmpty(t, expected)
			if tc.checkHybridHits {
				hits, err := d.hybridWordHits(ctx, f, q, len(expected))
				require.NoError(t, err)
				var actual []string
				for _, hit := range hits {
					actual = append(actual, fmt.Sprintf("%s:%d:%d", hit.sessionID, hit.ordinal, hit.matchedWords))
				}
				assert.Equal(t, expected, actual)
			}
			for _, size := range []int{2, 3} {
				var actual []string
				for offset := 0; offset <= len(expected); offset += size {
					_, err := snapshot.tx.ExecContext(ctx, `DROP TABLE IF EXISTS temp.content_word_hits`)
					require.NoError(t, err)
					_, err = snapshot.tx.ExecContext(ctx, `DROP TABLE IF EXISTS temp.content_word_batch`)
					require.NoError(t, err)
					matches, err := selectContentWordPage(ctx, snapshot.tx, f, q, filter, offset, size)
					require.NoError(t, err)
					for _, m := range matches {
						actual = append(actual, fmt.Sprintf("%s:%d:%d", m.SessionID, m.Ordinal, m.MatchedWords))
					}
					if offset+size > len(expected) {
						var tables int
						require.NoError(t, snapshot.tx.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_temp_master WHERE name = 'content_word_hits'`).Scan(&tables))
						assert.Equal(t, tc.path == "full", tables == 1)
						require.NoError(t, snapshot.tx.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_temp_master WHERE name = 'content_word_batch'`).Scan(&tables))
						assert.Equal(t, tc.path == "scoped", tables == 1)
					}
				}
				assert.Equal(t, expected, actual)
			}
		})
	}
}
