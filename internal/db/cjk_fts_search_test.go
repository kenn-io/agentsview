package db

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCJKFTSRenderedTranscript(t *testing.T) {
	t.Parallel()
	if !simpleFTSRuntimeConfig.available() {
		t.Skip("simple FTS5 runtime is not installed for this test process")
	}
	d := testDB(t)
	seedSearchSession(t, d, "classified", "proj", nil)
	insertMessages(t, d, Message{
		SessionID: "classified", Role: "assistant",
		Content:      "かな [Thinking] consider options [/Thinking] カタカナ [Read: 検索方法]",
		DialogueText: new("かな カタカナ"),
	})
	page, err := d.Search(t.Context(), SearchFilter{Query: `"かな カタカナ"`})
	require.NoError(t, err)
	assert.Empty(t, page.Results)

	page, err = d.Search(t.Context(), SearchFilter{Query: `"検索方法"`})
	require.NoError(t, err)
	require.Len(t, page.Results, 1)
	assert.Equal(t, "classified", page.Results[0].SessionID)
}

// These searches exercise the store's choice of query preparation against the
// real optional index. Chinese segmentation must not turn kana or Hangul terms
// into unordered character matches.
func TestCJKFTSJapaneseAndKoreanSearch(t *testing.T) {
	if !simpleFTSRuntimeConfig.available() {
		t.Skip("simple FTS5 runtime is not installed for this test process")
	}
	for _, tc := range []struct {
		name  string
		query string
		match string
		miss  string
	}{
		{"hiragana order", "かな", "かなを探します。", "なかを探します。"},
		{"katakana adjacency", "カタカナ", "カタカナを探します。", "カナとカタを探します。"},
		{"kanji and kana", "検索方法を", "検索方法を説明します。", "方法を変えて検索します。"},
		{"quoted kanji", `"検索方法"`, "検索方法を説明します。", "方法を変えて検索します。"},
		{"single kana", "ぬ", "いぬを探します。", "ねこを探します。"},
		{"hangul adjacency", "검색", "검색합니다.", "색상 검토입니다."},
		{"hangul order", "검색", "검색합니다.", "색검합니다."},
		{"single hangul syllable", "검", "검색합니다.", "색상입니다."},
		{"japanese with latin", "SQLite 検索します", "SQLiteで検索します。", "SQLiteで検索し、別の作業をします。"},
		{"korean with latin", "SQLite 검색", "SQLite로 검색합니다.", "SQLite 색상 검토입니다."},
		{"separate japanese terms", "かな カタカナ", "カタカナとかなを探します。", "カタカナを探します。"},
		{"separate korean terms", "검색 기능", "기능을 추가해 검색합니다.", "검색합니다."},
		{"quoted japanese phrase", `"かな カタカナ"`, "かな カタカナを探します。", "カタカナとかなを探します。"},
		{"quoted korean phrase", `"검색 기능"`, "검색 기능을 추가합니다.", "기능을 추가해 검색합니다."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			seedSearchSession(t, d, "match", "proj", [][2]string{{"user", tc.match}})
			seedSearchSession(t, d, "miss", "proj", [][2]string{{"user", tc.miss}})

			results, err := d.Search(t.Context(), SearchFilter{Query: tc.query, Limit: 20})
			require.NoError(t, err)
			require.Len(t, results.Results, 1, "session search must preserve term adjacency and order")
			assert.Equal(t, "match", results.Results[0].SessionID)

			content, err := d.SearchContent(t.Context(), ContentSearchFilter{
				Pattern: tc.query,
				Mode:    "fts",
				Sources: []string{"messages"},
				Limit:   20,
			})
			require.NoError(t, err)
			require.Len(t, content.Matches, 1, "content search must use the same CJK query preparation")
			assert.Equal(t, "match", content.Matches[0].SessionID)
		})
	}
}

func TestSearchUnspacedWords(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	for _, tc := range []struct{ id, body, word string }{
		{"thai", "แก้ไขข้อผิดพลาดในการเข้าสู่ระบบ", "เข้าสู่ระบบ"},
		{"lao", "ຂ້ອຍຮັກພາສາລາວ", "ພາສາ"},
		{"khmer", "ខ្ញុំស្រឡាញ់ភាសាខ្មែរ", "ភាសា"},
		{"burmese", "မြန်မာဘာသာစကား", "ဘာသာ"},
	} {
		seedSearchSession(t, d, tc.id, "proj", [][2]string{{"assistant", tc.body}})
		page, err := d.Search(t.Context(), SearchFilter{Query: tc.word})
		require.NoError(t, err)
		require.Len(t, page.Results, 1, tc.id)
		assert.Equal(t, tc.id, page.Results[0].SessionID)
		assert.Contains(t, page.Results[0].Snippet, "<mark>"+tc.word+"</mark>")
	}
	seedSearchSession(t, d, "partial", "proj", [][2]string{{"assistant", "สวัสดี"}})
	content, err := d.SearchContent(t.Context(), ContentSearchFilter{Pattern: "สวัสดี ขอบคุณ"})
	require.NoError(t, err)
	require.Len(t, content.Matches, 1)
	assert.Equal(t, "partial", content.Matches[0].SessionID)
}

func TestCJKSearchWithoutExtension(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	if d.HasCJKFTS(ctx) {
		t.Skip("requires default tokenizer")
	}
	seedSearchSession(t, d, "match", "proj", [][2]string{{"assistant", "修复登录页面崩溃问题。über 設定画面を開く。검색합니다."}})
	seedSearchSession(t, d, "other", "proj", [][2]string{{"assistant", "登录失败"}})
	for _, query := range []string{"画面", "검색", "登录 画面", "登录 Über", `"画面"`} {
		for _, sort := range []string{"relevance", "recency"} {
			page, err := d.Search(ctx, SearchFilter{Query: query, Sort: sort})
			require.NoError(t, err)
			require.Len(t, page.Results, 1)
			assert.Equal(t, "match", page.Results[0].SessionID)
			assert.Contains(t, page.Results[0].Snippet, "<mark>")
		}
		f := ContentSearchFilter{Pattern: query, Mode: "fts", Limit: 10}
		content, err := d.SearchContent(ctx, f)
		require.NoError(t, err)
		require.Len(t, content.Matches, 1)
		assert.Equal(t, "match", content.Matches[0].SessionID)
		hits, err := d.fetchHybridFTSBatch(ctx, f, 10, 0)
		require.NoError(t, err)
		require.Len(t, hits, 1)
		assert.Equal(t, "match", hits[0].sessionID)
	}
}

func TestCJKSearchImage(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	if d.HasCJKFTS(ctx) {
		t.Skip("requires default tokenizer")
	}
	seedSearchSession(t, d, "image", "proj", [][2]string{{"assistant", "screenshot"}})
	_, err := d.getWriter().ExecContext(ctx, `
 INSERT INTO image_text_cache(image_hash,processor,provider,model,revision,text,succeeded)
 VALUES ('img','processor','provider','model','revision','修复登录页面',1);
 INSERT INTO image_text_occurrences(session_id,message_id,image_index,image_hash)
 SELECT session_id,id,0,'img' FROM messages WHERE session_id='image'`)
	require.NoError(t, err)
	page, err := d.Search(ctx, SearchFilter{Query: "登录"})
	require.NoError(t, err)
	require.Len(t, page.Results, 1)
	assert.Contains(t, page.Results[0].Snippet, "<mark>登录</mark>")
}

func TestCJKLiteralPunctuation(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	if d.HasCJKFTS(ctx) {
		t.Skip("requires default tokenizer")
	}
	seedSearchSession(t, d, "other", "proj", [][2]string{{"assistant", "登录 check"}})
	page, err := d.Search(ctx, SearchFilter{Query: "C++ 登录"})
	require.NoError(t, err)
	assert.Empty(t, page.Results)
	_, err = d.getWriter().ExecContext(ctx, "UPDATE sessions SET display_name='修复 登录-页面' WHERE id='other'")
	require.NoError(t, err)
	page, err = d.Search(ctx, SearchFilter{Query: "登录-页面"})
	require.NoError(t, err)
	require.Len(t, page.Results, 1)
	assert.Equal(t, "other", page.Results[0].SessionID)
}

func TestCJKLiteralSnippets(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	if d.HasCJKFTS(ctx) {
		t.Skip("requires default tokenizer")
	}
	padding := strings.Repeat("正文", 500)
	body := padding + "修复" + padding + "问题"
	seedSearchSession(t, d, "match", "proj", [][2]string{{"assistant", body}})
	f := ContentSearchFilter{Pattern: "修复 问题", Mode: "fts", Limit: 10}
	query, err := d.prepareMessageFTSQuery(ctx, f.Pattern)
	require.NoError(t, err)
	assert.Equal(t, "修复", query.snippetTerm)
	content, err := d.SearchContent(ctx, f)
	require.NoError(t, err)
	require.Len(t, content.Matches, 1)
	assert.Contains(t, content.Matches[0].Snippet, "修复")
	hits, err := d.fetchHybridFTSBatch(ctx, f, 10, 0)
	require.NoError(t, err)
	require.Len(t, hits, 1)
	assert.Equal(t, "修复", hits[0].snippet)
	assert.Contains(t, f.SemanticSnippet(body, hits[0].snippet), "修复")
}

func TestUncasedCJKLongVowel(t *testing.T) {
	assert.True(t, uncasedUnspacedTerm("サーバー"))
}

func TestCJKLiteralKeepsWordMatches(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	if d.HasCJKFTS(ctx) {
		t.Skip("requires default tokenizer")
	}
	seedSearchSession(t, d, "punctuation", "proj", [][2]string{{"assistant", "see 登录。"}})
	seedSearchSession(t, d, "stem", "proj", [][2]string{{"assistant", "please test the 退出 flow"}})
	seedSearchSession(t, d, "separator", "proj", [][2]string{{"assistant", "修复 页面"}})
	seedSearchSession(t, d, "accent", "proj", [][2]string{{"assistant", "café 菜单"}})
	seedSearchSession(t, d, "dotted", "proj", [][2]string{{"assistant", "搜索 İtem"}})
	for query, want := range map[string]string{
		"登录，":          "punctuation",
		"tests 退出":     "stem",
		"修复-页面":        "separator",
		"cafe 菜单":      "accent",
		"搜索 item İtem": "dotted",
		"搜索 İtem item": "dotted",
	} {
		for _, sort := range []string{"relevance", "recency"} {
			page, err := d.Search(ctx, SearchFilter{Query: query, Sort: sort})
			require.NoError(t, err, query)
			require.Len(t, page.Results, 1, query)
			assert.Equal(t, want, page.Results[0].SessionID)
		}
		f := ContentSearchFilter{Pattern: query, Mode: "fts", Limit: 10}
		content, err := d.SearchContent(ctx, f)
		require.NoError(t, err, query)
		require.Len(t, content.Matches, 1, query)
		assert.Equal(t, want, content.Matches[0].SessionID)
		hits, err := d.fetchHybridFTSBatch(ctx, f, 10, 0)
		require.NoError(t, err, query)
		require.Len(t, hits, 1, query)
		assert.Equal(t, want, hits[0].sessionID)
	}
}

func TestCJKSearchLongQuery(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	if d.HasCJKFTS(ctx) {
		t.Skip("requires default tokenizer")
	}
	var terms []string
	for r := rune(0x4e00); len(terms) < 1100; r++ {
		terms = append(terms, string(r))
	}
	seedSearchSession(t, d, "match", "proj", [][2]string{{"assistant", strings.Join(terms, "")}})
	page, err := d.Search(ctx, SearchFilter{Query: strings.Join(terms, " ")})
	require.NoError(t, err)
	assert.Len(t, page.Results, 1)
}

func TestSearchContentCJKWords(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	requireFTS(t, d)
	seedSearchSession(t, d, "partial", "proj", [][2]string{{"user", "崩溃 C 검색"}, {"user", "修复 기능"}})
	seedSearchSession(t, d, "both", "proj", [][2]string{{"user", "修复崩溃，기능을검색합니다。使用C++"}})
	for _, pattern := range []string{"崩溃 修复", "검색 기능", "崩溃 C++"} {
		page, err := d.SearchContent(t.Context(), ContentSearchFilter{
			Pattern: pattern, Sources: []string{"messages"}, Limit: 10,
		})
		require.NoError(t, err)
		assert.Equal(t, []wordHit{{"both", "message", 2}}, wordHits(page), pattern)
	}
}

func TestSearchContentCJKQuotedTerms(t *testing.T) {
	t.Parallel()
	const exact = `修复 "login page"`
	for _, tc := range []struct {
		patterns []string
		records  [][2]string
		want     []wordHit
	}{
		{
			patterns: []string{`崩溃 修复 "login page"`, `“login page” 修复 "崩溃"`, `崩溃 修复 "" "login page"`},
			records:  [][2]string{{"both", "修复崩溃时出现 login page 错误"}, {"split", "修复崩溃时出现 login on page 错误"}},
			want:     []wordHit{{"both", "message", 4}},
		},
		{
			patterns: []string{exact},
			records:  [][2]string{{"exact", exact}, {"fallback", "login page 已修复"}},
			want:     []wordHit{{"exact", "message", 3}, {"fallback", "message", 3}},
		},
		{
			patterns: []string{`修复 "login ""try again"" page"`},
			records:  [][2]string{{"phrase", `修复 login "try again" page`}, {"split", "修复 login page please try again"}},
			want:     []wordHit{{"phrase", "message", 5}},
		},
	} {
		d := testDB(t)
		for _, record := range tc.records {
			seedSearchSession(t, d, record[0], "proj", [][2]string{{"user", record[1]}})
		}
		for _, pattern := range tc.patterns {
			page, err := d.SearchContent(t.Context(), ContentSearchFilter{Pattern: pattern, Sources: []string{"messages"}, Limit: 10})
			require.NoError(t, err, pattern)
			assert.Equal(t, tc.want, wordHits(page), pattern)
		}
	}
}

func TestSearchContentCJKExactFirst(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	requireFTS(t, d)
	seedWordSearch(t, d, "proj",
		[3]string{"new", "修复崩溃", "修复崩溃"},
		[3]string{"old", "崩溃 修复", "崩溃 修复"},
	)
	d.messageFTSRepairPending.Store(true)
	f := ContentSearchFilter{Pattern: "崩溃 修复", Sources: []string{"messages"}, Limit: 1}
	page, err := d.SearchContent(t.Context(), f)
	require.NoError(t, err)
	assert.Equal(t, []wordHit{{"old", "message", 2}}, wordHits(page))
	require.Equal(t, 1, page.NextCursor)
	f.Cursor = page.NextCursor
	page, err = d.SearchContent(t.Context(), f)
	require.NoError(t, err)
	assert.Equal(t, []wordHit{{"new", "message", 2}}, wordHits(page))
	assert.Zero(t, page.NextCursor)

	for _, tc := range []struct{ source, pattern string }{
		{"messages", `"崩溃 修复"`},
		{"tool_result", "崩溃 修复"},
	} {
		page, err := d.SearchContent(t.Context(), ContentSearchFilter{
			Pattern: tc.pattern, Sources: []string{tc.source}, Limit: 10,
		})
		require.NoError(t, err)
		require.Len(t, page.Matches, 1)
		assert.Equal(t, "old", page.Matches[0].SessionID)
	}
}

func TestSearchContentCJKStopsAfterPage(t *testing.T) {
	old := substringWalkFirstBatch
	substringWalkFirstBatch = 1
	t.Cleanup(func() { substringWalkFirstBatch = old })
	d := testDB(t)
	for _, id := range []string{"a", "b"} {
		seedSearchSession(t, d, id, "proj", [][2]string{{"user", "修复登录页面"}})
	}
	_, err := d.getWriter().ExecContext(t.Context(), "UPDATE sessions SET ended_at = '2026-01-01' WHERE project = 'proj'")
	require.NoError(t, err)
	snapshot, err := d.BeginMessageSnapshot(t.Context())
	require.NoError(t, err)
	defer snapshot.Close()
	f := ContentSearchFilter{Pattern: "页面 修复", Sources: []string{"messages"}}
	filter := lexicalMessageFilter(f)
	// Fail if the search evaluates a message in the second batch.
	filter.where += " AND CASE WHEN m.session_id = 'b' THEN json('invalid') ELSE 1 END"
	sessions, err := newContentSessions(t.Context(), snapshot.tx, f)
	require.NoError(t, err)
	rows, err := d.literalWordRows(t.Context(), snapshot.tx, f, contentWords{literal: true, terms: []string{"页面", "修复"}}, filter, sessions, 0, 1)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, "a", rows[0].SessionID)
}

func TestCJKFTSFoldsMessagesAndImageText(t *testing.T) {
	t.Parallel()
	if !simpleFTSRuntimeConfig.available() {
		t.Skip("simple FTS5 runtime is not installed for this test process")
	}
	ctx := t.Context()
	d := testDB(t)
	require.True(t, d.HasCJKFTS(ctx))

	seedSearchSession(t, d, "image", "proj", [][2]string{{"assistant", "screenshot"}})
	_, err := d.getWriter().ExecContext(ctx, `
		INSERT INTO image_text_cache(image_hash,processor,provider,model,revision,text,succeeded)
		VALUES ('img','processor','provider','model','revision','合同 Müller Straße ＡＢＣ',1);
		INSERT INTO image_text_occurrences(session_id,message_id,image_index,image_hash)
		SELECT session_id,id,0,'img' FROM messages WHERE session_id='image'`)
	require.NoError(t, err)

	body := "合同 " + strings.Repeat("正文 ", 80) + "Müller Straße ＡＢＣ"
	seedSearchSession(t, d, "msg", "proj", [][2]string{{"user", body}})

	for _, query := range []string{"合同 muller", "合同 strasse", "合同 abc", `"合同" AND "strasse"`} {
		page, err := d.Search(ctx, SearchFilter{Query: query, Limit: 10})
		require.NoError(t, err, query)
		var ids []string
		for _, r := range page.Results {
			ids = append(ids, r.SessionID)
		}
		assert.ElementsMatch(t, []string{"image", "msg"}, ids, "Search %q", query)

		content, err := d.SearchContent(ctx, ContentSearchFilter{
			Pattern: query, Mode: "fts", Sources: []string{"messages"}, Limit: 10,
		})
		require.NoError(t, err, query)
		require.Len(t, content.Matches, 1, "SearchContent %q", query)
		assert.Equal(t, "msg", content.Matches[0].SessionID, query)
	}

	orFilter := ContentSearchFilter{
		Pattern: `"合同不存在" OR "strasse"`, Mode: "fts", Sources: []string{"messages"}, Limit: 10,
	}
	orPage, err := d.SearchContent(ctx, orFilter)
	require.NoError(t, err)
	require.Len(t, orPage.Matches, 1)
	assert.Contains(t, orPage.Matches[0].Snippet, "Straße")

	hybridFilter := ContentSearchFilter{
		Pattern: "strasse 合同", Mode: "fts", Sources: []string{"messages"}, Limit: 10,
	}
	hits, err := d.fetchHybridFTSBatch(ctx, hybridFilter, 10, 0)
	require.NoError(t, err)
	require.Len(t, hits, 1)
	assert.Equal(t, "strasse", hits[0].snippet)
	assert.Contains(t, hybridFilter.SemanticSnippet(body, hits[0].snippet), "Straße")

	_, err = d.getWriter().ExecContext(ctx, `UPDATE image_text_cache SET text = '合同 其他' WHERE image_hash = 'img'`)
	require.NoError(t, err)
	page, err := d.Search(ctx, SearchFilter{Query: "合同 strasse", Limit: 10})
	require.NoError(t, err)
	var ids []string
	for _, r := range page.Results {
		ids = append(ids, r.SessionID)
	}
	assert.Equal(t, []string{"msg"}, ids)
	page, err = d.Search(ctx, SearchFilter{Query: "合同 其他", Limit: 10})
	require.NoError(t, err)
	require.Len(t, page.Results, 1)
	assert.Equal(t, "image", page.Results[0].SessionID)
	_, err = d.getWriter().ExecContext(ctx, `DELETE FROM image_text_cache WHERE image_hash = 'img'`)
	require.NoError(t, err)
	page, err = d.Search(ctx, SearchFilter{Query: "合同 其他", Limit: 10})
	require.NoError(t, err)
	assert.Empty(t, page.Results)
	_, err = d.getWriter().ExecContext(ctx, `INSERT INTO messages_cjk_fts(messages_cjk_fts, rank) VALUES('integrity-check', 0)`)
	require.NoError(t, err)
}

func TestCJKFTSHybridSplitSnippet(t *testing.T) {
	t.Parallel()
	if !simpleFTSRuntimeConfig.available() {
		t.Skip("simple FTS5 runtime is not installed for this test process")
	}
	ctx := t.Context()
	d := testDB(t)
	require.True(t, d.HasCJKFTS(ctx))

	padding := strings.Repeat("正文", 500)
	seedSearchSession(t, d, "split", "proj", [][2]string{{"assistant", padding + "数据库的迁移" + padding}})
	page, err := d.SearchContent(ctx, ContentSearchFilter{
		Pattern: "数据库迁移", Mode: "hybrid", KeywordOnly: true, Limit: 10,
	})
	require.NoError(t, err)
	require.Len(t, page.Matches, 1)
	assert.Contains(t, page.Matches[0].Snippet, "数据库")
}
