package dbtest_test

import (
	"database/sql"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
)

func seedCJKSearchSession(t *testing.T, d *archivedb.DB, id, project string, role, content string) {
	t.Helper()
	dbtest.SeedSession(t, d, id, project, func(s *db.Session) {
		s.Agent = "claude"
		s.UserMessageCount = 2
	})
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), id, []db.Message{{
		SessionID: id, Ordinal: 0, Role: role, Content: content, Timestamp: "2026-05-20T12:00:00Z",
	}}))
}

func TestCJKFTSFoldsMessagesAndImageText(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := dbtest.OpenTestDB(t)
	if !d.HasCJKFTS(ctx) {
		t.Skip("simple FTS5 runtime is not installed for this test process")
	}

	seedCJKSearchSession(t, d, "image", "proj", "assistant", "screenshot")
	err := d.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO image_text_cache(image_hash,processor,provider,model,revision,text,succeeded)
			VALUES ('img','processor','provider','model','revision','合同 Müller Straße ＡＢＣ',1);
			INSERT INTO image_text_occurrences(session_id,message_id,image_index,image_hash)
			SELECT session_id,id,0,'img' FROM messages WHERE session_id='image'`)
		return err
	})
	require.NoError(t, err)

	body := "合同 " + strings.Repeat("正文 ", 80) + "Müller Straße ＡＢＣ"
	seedCJKSearchSession(t, d, "msg", "proj", "user", body)

	for _, query := range []string{"合同 muller", "合同 strasse", "合同 abc", `"合同" AND "strasse"`} {
		page, err := d.Search(ctx, db.SearchFilter{Query: query, Limit: 10})
		require.NoError(t, err, query)
		var ids []string
		for _, r := range page.Results {
			ids = append(ids, r.SessionID)
		}
		assert.ElementsMatch(t, []string{"image", "msg"}, ids, "Search %q", query)

		content, err := d.SearchContent(ctx, db.ContentSearchFilter{
			Pattern: query, Mode: "fts", Sources: []string{"messages"}, Limit: 10,
		})
		require.NoError(t, err, query)
		require.Len(t, content.Matches, 1, "SearchContent %q", query)
		assert.Equal(t, "msg", content.Matches[0].SessionID, query)
	}

	orFilter := db.ContentSearchFilter{
		Pattern: `"合同不存在" OR "strasse"`, Mode: "fts", Sources: []string{"messages"}, Limit: 10,
	}
	orPage, err := d.SearchContent(ctx, orFilter)
	require.NoError(t, err)
	require.Len(t, orPage.Matches, 1)
	assert.Contains(t, orPage.Matches[0].Snippet, "Straße")

	hybridPage, err := d.SearchContent(ctx, db.ContentSearchFilter{
		Pattern: "strasse 合同", Mode: "hybrid", KeywordOnly: true, Sources: []string{"messages"}, Limit: 10,
	})
	require.NoError(t, err)
	require.Len(t, hybridPage.Matches, 1)
	assert.Contains(t, hybridPage.Matches[0].Snippet, "Straße")

	err = d.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE image_text_cache SET text = '合同 其他' WHERE image_hash = 'img'`)
		return err
	})
	require.NoError(t, err)
	page, err := d.Search(ctx, db.SearchFilter{Query: "合同 strasse", Limit: 10})
	require.NoError(t, err)
	var ids []string
	for _, r := range page.Results {
		ids = append(ids, r.SessionID)
	}
	assert.Equal(t, []string{"msg"}, ids)
	page, err = d.Search(ctx, db.SearchFilter{Query: "合同 其他", Limit: 10})
	require.NoError(t, err)
	require.Len(t, page.Results, 1)
	assert.Equal(t, "image", page.Results[0].SessionID)
	err = d.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM image_text_cache WHERE image_hash = 'img'`)
		return err
	})
	require.NoError(t, err)
	page, err = d.Search(ctx, db.SearchFilter{Query: "合同 其他", Limit: 10})
	require.NoError(t, err)
	assert.Empty(t, page.Results)
	err = d.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO messages_cjk_fts(messages_cjk_fts, rank) VALUES('integrity-check', 0)`)
		return err
	})
	require.NoError(t, err)
}

func TestCJKFTSHybridSplitSnippet(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := dbtest.OpenTestDB(t)
	if !d.HasCJKFTS(ctx) {
		t.Skip("simple FTS5 runtime is not installed for this test process")
	}

	padding := strings.Repeat("正文", 500)
	seedCJKSearchSession(t, d, "split", "proj", "assistant", padding+"数据库的迁移"+padding)
	page, err := d.SearchContent(ctx, db.ContentSearchFilter{
		Pattern: "数据库迁移", Mode: "hybrid", KeywordOnly: true, Limit: 10,
	})
	require.NoError(t, err)
	require.Len(t, page.Matches, 1)
	assert.Contains(t, page.Matches[0].Snippet, "数据库")
}

func TestCJKFallbackFoldsAccentsWithTrigramIndex(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := dbtest.OpenTestDB(t)

	for _, tc := range []struct {
		id, content, query string
	}{
		{"contract", "请检查合同，随后联系 Müller", "合同 muller"},
		{"login", "修复登录页面 Müller", "登录 muller"},
	} {
		dbtest.SeedSession(t, d, tc.id, "proj", func(s *db.Session) {
			s.Agent = "claude"
			s.UserMessageCount = 2
		})
		require.NoError(t, d.ReplaceSessionMessages(ctx, tc.id, []db.Message{
			{SessionID: tc.id, Ordinal: 0, Role: "user", Content: "unrelated opening", Timestamp: "2026-05-20T12:00:00Z"},
			{SessionID: tc.id, Ordinal: 1, Role: "assistant", Content: tc.content, Timestamp: "2026-05-20T12:01:00Z"},
		}))
	}

	var trigramRows int
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM stats WHERE key = 'messages_cjk_fts_fingerprint_v1'`); err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, `SELECT count(*) FROM message_trigram_fts`).Scan(&trigramRows)
	}))
	require.Positive(t, trigramRows, "substring/trigram index must be populated")
	require.False(t, d.HasCJKFTS(ctx), "CJK extension path must be disabled")

	for _, tc := range []struct {
		id, query string
	}{
		{"contract", "合同 muller"},
		{"login", "登录 muller"},
	} {
		t.Run(tc.id, func(t *testing.T) {
			t.Parallel()
			for _, sort := range []string{"relevance", "recency"} {
				page, err := d.Search(ctx, db.SearchFilter{Query: tc.query, Sort: sort, Limit: 10})
				require.NoError(t, err, "%s %s", tc.query, sort)
				if assert.Len(t, page.Results, 1, "Search %q (%s)", tc.query, sort) {
					assert.Equal(t, tc.id, page.Results[0].SessionID)
				}
			}

			content, err := d.SearchContent(ctx, db.ContentSearchFilter{
				Pattern: tc.query, Mode: "fts", Sources: []string{"messages"}, Limit: 10,
			})
			require.NoError(t, err, tc.query)
			if assert.Len(t, content.Matches, 1, "SearchContent %q", tc.query) {
				assert.Equal(t, tc.id, content.Matches[0].SessionID)
			}
		})
	}
}
