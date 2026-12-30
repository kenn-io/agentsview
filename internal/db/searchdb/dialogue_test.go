package searchdb

import (
	"context"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestDialogueFTSUpgradePreservesMessages(t *testing.T) {
	t.Parallel()
	const total, needle = 21, 12
	path := filepath.Join(t.TempDir(), "archive.db")
	d := New(coretest.OpenUnmanaged(t, path, "source"))
	coretest.InsertSession(t, d.DB, "legacy", "project", func(s *db.Session) { s.Agent = "pi"; s.UserMessageCount = 2 })
	require.NoError(t, d.DropFTS(t.Context()))
	_, err := d.Writer().Exec(t.Context(), fmt.Sprintf(`DROP VIEW message_search_content;
 DROP TRIGGER IF EXISTS trg_messages_search_dialogue;
 ALTER TABLE messages DROP COLUMN dialogue_text;
 WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i + 1 FROM n WHERE i + 1 < %d)
 INSERT INTO messages (session_id, ordinal, role, content, content_length)
 SELECT 'legacy', i, CASE i %% 2 WHEN 0 THEN 'user' ELSE 'assistant' END,
  CASE i WHEN %d THEN 'answerneedle [Thinking] reasoningneedle' ELSE 'filler ' || i END, 0 FROM n;
 DELETE FROM stats WHERE key = 'message_search_corpus_version';
 CREATE VIRTUAL TABLE messages_fts USING fts5(content, content='messages', content_rowid='id', tokenize='porter unicode61');
 UPDATE messages SET thinking_text = 'reasoningneedle', has_thinking = 1 WHERE ordinal = %d;
 INSERT INTO messages_fts(messages_fts) VALUES('rebuild');
 PRAGMA user_version=%d; UPDATE sessions SET data_version=%d;`, total, needle, needle, db.CurrentDataVersion()-1, db.CurrentDataVersion()-1))
	require.NoError(t, err)
	var beforeID int64
	require.NoError(t, d.Reader().QueryRow(t.Context(),
		"SELECT id FROM messages WHERE session_id = 'legacy' AND ordinal = ?", needle).Scan(&beforeID))
	require.NoError(t, d.Close())

	var details []string
	dReopened43, err := db.OpenWithProgress(t.Context(), path, config.ArchiveContentFull, func(progress db.OpenProgress) {
		details = append(details, progress.Detail)
	})
	require.NoError(t, err)
	d = New(dReopened43)
	t.Cleanup(func() { require.NoError(t, d.Close()) })

	stored, err := d.GetAllMessages(t.Context(), "legacy")
	require.NoError(t, err)
	require.Len(t, stored, total)
	assert.Equal(t, "answerneedle [Thinking] reasoningneedle", stored[needle].Content)
	assert.Nil(t, stored[needle].DialogueText)
	assert.Equal(t, beforeID, stored[needle].ID)
	assert.Equal(t, "reasoningneedle", stored[needle].ThinkingText)
	for _, term := range []string{"answerneedle", "reasoningneedle"} {
		ordinary, err := d.Search(t.Context(), db.SearchFilter{Query: term})
		require.NoError(t, err)
		assert.Len(t, ordinary.Results, 1, term)
	}

	assert.Contains(t, details, "Updating full-text search")
}

func TestDialogueProjectionSeparatesMessagesAndThinking(t *testing.T) {
	for _, classified := range []bool{true, false} {
		t.Run(strconv.FormatBool(classified), func(t *testing.T) {
			d := testDB(t)
			coretest.InsertSession(t, d.DB, "search", "project", func(s *db.Session) { s.UserMessageCount = 2 })
			message := db.Message{
				SessionID: "search", Ordinal: 1, Role: "assistant",
				Content:      "answerneedle [Thinking] reasoningneedle [/Thinking] [Read: file.txt]",
				ThinkingText: "reasoningneedle",
			}
			if classified {
				message.DialogueText = new("answerneedle")
			}
			coretest.InsertMessages(t, d.DB, db.Message{SessionID: "search", Role: "user", Content: "Question"}, message)
			for _, mode := range []string{"substring", "regex", "fts", "terms"} {
				for _, term := range []string{"answerneedle", "reasoningneedle", "file.txt"} {
					page, err := d.SearchContent(t.Context(), db.ContentSearchFilter{Pattern: term, Mode: mode, Sources: []string{"messages"}})
					require.NoError(t, err)
					if classified && term != "answerneedle" {
						assert.Empty(t, page.Matches, "%s %s", mode, term)
					} else {
						require.Len(t, page.Matches, 1, "%s %s", mode, term)
						assert.Equal(t, "message", page.Matches[0].Location)
					}
				}
			}
			if classified {
				for _, mode := range []string{"substring", "regex"} {
					for _, sources := range [][]string{nil, {"thinking"}} {
						page, err := d.SearchContent(t.Context(), db.ContentSearchFilter{Pattern: "reasoningneedle", Mode: mode, Sources: sources})
						require.NoError(t, err)
						require.Len(t, page.Matches, 1)
						assert.Equal(t, "thinking", page.Matches[0].Location)
					}
				}
			}
		})
	}
	d := testDB(t)
	for _, mode := range []string{"terms", "semantic", "hybrid"} {
		_, err := d.SearchContent(t.Context(), db.ContentSearchFilter{Pattern: "reasoningneedle", Mode: mode, Sources: []string{"thinking"}})
		var inputErr *db.SearchInputError
		require.ErrorAs(t, err, &inputErr)
	}
}

func TestDialogueFTSTriggerSync(t *testing.T) {
	for _, tc := range []struct{ name, dialogue, hidden, replacement string }{
		{"porter", "answerneedle", "reasoningneedle", "replacementneedle"},
		{"cjk", "中文搜索", "工具输出", "秘密推理"},
		{"empty", "", "reasoningneedle", "replacementneedle"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "cjk" && !db.SimpleFTSRuntimeConfig.Available() {
				t.Skip("simple FTS5 runtime is not installed for this test process")
			}
			d := testDB(t)
			coretest.InsertSession(t, d.DB, "search", "project", func(s *db.Session) { s.UserMessageCount = 2 })
			messages := []db.Message{
				{SessionID: "search", Ordinal: 0, Role: "user", Content: "Question"},
				{SessionID: "search", Ordinal: 1, Role: "assistant", Content: tc.dialogue + " [Thinking] " + tc.hidden},
				{SessionID: "search", Ordinal: 2, Role: "assistant", Content: "Done"},
			}
			coretest.InsertMessages(t, d.DB, messages...)
			terms := []string{tc.hidden, tc.replacement}
			if tc.dialogue != "" {
				terms = append(terms, tc.dialogue)
			}
			dialogue, rendered := messages[1].Content, tc.hidden
			for _, phase := range []string{"insert", "metadata", "update", "dialogue", "delete"} {
				switch phase {
				case "metadata":
					messages[1].OutputTokens = 7
					messages[1].HasOutputTokens = true
					require.NoError(t, d.ReplaceSessionMessages(t.Context(), "search", messages))
					before := coretest.TotalWriterChanges(t, d.DB)
					_, err := d.Writer().Exec(t.Context(), `UPDATE messages
SET content = content, dialogue_text = dialogue_text, output_tokens = output_tokens
WHERE session_id = 'search' AND ordinal = 1`)
					require.NoError(t, err)
					assert.Equal(t, int64(1), coretest.TotalWriterChanges(t, d.DB)-before, "unchanged text must skip both FTS indexes")
				case "update":
					messages[1].Content = tc.dialogue + " [Thinking] " + tc.replacement
					require.NoError(t, d.ReplaceSessionMessages(t.Context(), "search", messages))
					dialogue, rendered = messages[1].Content, tc.replacement
				case "dialogue":
					// Classify the visible text without changing rendered content.
					messages[1].DialogueText = new(tc.dialogue)
					require.NoError(t, d.ReplaceSessionMessages(t.Context(), "search", messages))
					dialogue = tc.dialogue
				case "delete":
					require.NoError(t, d.ReplaceSessionMessages(t.Context(), "search", nil))
				}
				_, err := d.Writer().Exec(t.Context(), "INSERT INTO messages_fts(messages_fts, rank) VALUES('integrity-check', 1)")
				require.NoError(t, err, phase)
				if tc.name == "cjk" {
					_, err := d.Writer().Exec(t.Context(), "INSERT INTO messages_cjk_fts(messages_cjk_fts, rank) VALUES('integrity-check', 1)")
					require.NoError(t, err, phase)
				}
				for _, term := range terms {
					page, err := d.SearchContent(t.Context(), db.ContentSearchFilter{Pattern: term, Mode: "fts", Sources: []string{"messages"}})
					require.NoError(t, err, "%s %s", phase, term)
					if phase != "delete" && dialogue != "" && strings.Contains(dialogue, term) {
						require.Len(t, page.Matches, 1, "%s %s", phase, term)
						assert.Equal(t, dialogue, page.Matches[0].Snippet, phase)
					} else {
						assert.Empty(t, page.Matches, "%s %s", phase, term)
					}
				}
				for _, term := range []string{"Question", tc.hidden, tc.replacement} {
					page, err := d.Search(t.Context(), db.SearchFilter{Query: term})
					require.NoError(t, err, "%s %s", phase, term)
					if phase != "delete" && (term == "Question" || term == rendered) {
						require.Len(t, page.Results, 1, "%s %s", phase, term)
						assert.Equal(t, "search", page.Results[0].SessionID, "%s %s", phase, term)
					} else {
						assert.Empty(t, page.Results, "%s %s", phase, term)
					}
				}
			}
		})
	}
}

func TestDaemonOpenDefersMessageFTSRepair(t *testing.T) {
	for _, state := range []string{"missing", "stale", "current"} {
		t.Run(state, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "archive.db")
			d := New(coretest.OpenUnmanaged(t, path, "source"))
			coretest.SeedSearchSession(t, d.DB, "session", "project", nil)
			coretest.InsertMessages(t, d.DB, db.Message{SessionID: "session", Role: "user", Content: "needle deploy window"})
			if state == "missing" {
				require.NoError(t, d.DropFTS(t.Context()))
			}
			if state == "stale" {
				_, err := d.Writer().Exec(t.Context(), `DROP TRIGGER messages_ai; DROP TRIGGER messages_ad; DROP TRIGGER messages_au; DROP TABLE messages_fts;
 CREATE VIRTUAL TABLE messages_fts USING fts5(content, content='messages', content_rowid='id');
 CREATE VIEW legacy_view AS SELECT missing_column FROM messages;
 UPDATE stats SET value='0' WHERE key='message_search_corpus_version'`)
				require.NoError(t, err)
			}
			require.NoError(t, d.Close())
			reopened, err := db.OpenDaemonWithProgress(t.Context(), path, config.ArchiveContentFull, nil)
			require.NoError(t, err)
			d = New(reopened)
			t.Cleanup(func() { require.NoError(t, d.Close()) })
			assert.Equal(t, state == "current", d.HasFTS(t.Context()))
			const retiredSQL = `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE name='messages_fts_retired_data')`
			var retired bool
			require.NoError(t, d.Reader().QueryRow(t.Context(), retiredSQL).Scan(&retired))
			assert.Equal(t, state == "stale", retired)
			if state != "current" {
				filter := db.ContentSearchFilter{Pattern: "deploy window", Limit: 50, Sources: []string{"messages"}}
				_, err := d.SearchContent(t.Context(), filter)
				require.ErrorIs(t, err, ErrSearchRebuilding)
				filter.Pattern = `"deploy window"`
				page, err := d.SearchContent(t.Context(), filter)
				require.NoError(t, err)
				require.Len(t, page.Matches, 1)
				assert.Equal(t, "session", page.Matches[0].SessionID)
			}
			var tokenBefore, tokenAfter string
			require.NoError(t, d.Reader().QueryRow(t.Context(), `SELECT value FROM archive_metadata WHERE key='search_history_token'`).Scan(&tokenBefore))
			require.NoError(t, d.RepairMessageFTS(t.Context()))
			require.NoError(t, d.Reader().QueryRow(t.Context(), retiredSQL).Scan(&retired))
			assert.False(t, retired)
			require.NoError(t, d.Reader().QueryRow(t.Context(), `SELECT value FROM archive_metadata WHERE key='search_history_token'`).Scan(&tokenAfter))
			if state == "current" {
				assert.Equal(t, tokenBefore, tokenAfter)
			}
			assert.True(t, d.HasFTS(t.Context()))
			content, err := d.SearchContent(t.Context(), db.ContentSearchFilter{Pattern: "deploy window", Limit: 50, Sources: []string{"messages"}})
			require.NoError(t, err)
			require.Len(t, content.Matches, 1)
			assert.Equal(t, "session", content.Matches[0].SessionID)
			page, err := d.Search(t.Context(), db.SearchFilter{Query: "needle"})
			require.NoError(t, err)
			assert.Len(t, page.Results, 1)
		})
	}
}

func TestMessageFTSUpgradeFiltersInlineImagesBetweenBatches(t *testing.T) {
	t.Cleanup(db.SetToolSubstringBatchRowsForTest(1))
	// v0.53.0 used corpus 2. Corpus 3 folded text but still indexed inline images.
	for _, version := range []string{"2", "3"} {
		t.Run(version, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "archive.db")
			d := coretest.OpenAt(t, path)
			body := "caption data:image/png;base64," + strings.Repeat("a", 256) + " after"
			coretest.SeedSearchSession(t, d, "old", "project", [][2]string{{"user", body}, {"assistant", body}})
			_, err := d.Writer().Exec(ctx, `DROP VIEW message_search_content;
 CREATE VIEW message_search_content AS SELECT id, session_id, content AS rendered, content FROM messages;
 INSERT INTO messages_fts(messages_fts) VALUES('rebuild');
 UPDATE stats SET value=? WHERE key='message_search_corpus_version'`, version)
			require.NoError(t, err)
			require.NoError(t, d.Close())

			d = coretest.OpenDaemonArchive(t, path)
			require.False(t, d.HasFTS(ctx))
			var pages int
			require.NoError(t, d.Reader().QueryRow(ctx, "SELECT count(*) FROM messages_fts_retired_data").Scan(&pages))
			require.Positive(t, pages)
			saved := false
			d.SetRepairBatchHookForTest(func() {
				if saved || !d.MessageFTSRepairPending.Load() {
					return
				}
				var building bool
				require.NoError(t, d.Reader().QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE name='messages_fts_build')").Scan(&building))
				if building {
					coretest.SeedSearchSession(t, d, "new", "project", [][2]string{{"user", body}})
					saved = true
				}
			})
			require.NoError(t, d.RepairMessageFTS(ctx))
			require.True(t, saved)
			var marker string
			require.NoError(t, d.Reader().QueryRow(ctx, "SELECT value FROM stats WHERE key=?", db.SearchCorpusVersionStatsKey).Scan(&marker))
			require.Equal(t, db.SearchCorpusVersion, marker)
			for query, want := range map[string]int{"content:png": 0, "rendered:png": 3, "content:after": 3} {
				var hits int
				require.NoError(t, d.Reader().QueryRow(ctx, "SELECT count(*) FROM messages_fts WHERE messages_fts MATCH ?", query).Scan(&hits))
				require.Equal(t, want, hits, query)
			}
		})
	}
}

func TestRepairMessageFTSResumesRetiredIndexCleanup(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "archive.db")
	d := New(coretest.OpenAt(t, path))
	coretest.SeedSearchSession(t, d.DB, "session", "project", nil)
	coretest.InsertMessages(t, d.DB, db.Message{SessionID: "session", Role: "user", Content: "needle"})
	require.NoError(t, db.PrepareMessageFTSRepair(t.Context(), d.Writer()))
	d.MessageFTSRepairPending.Store(true)
	// Pad the retired index past one batch without building a large archive.
	_, err := d.Writer().Exec(t.Context(), `WITH RECURSIVE pages(id) AS (
 SELECT 1000000000000 UNION ALL SELECT id+1 FROM pages WHERE id < 1000000002000
) INSERT INTO messages_fts_retired_data(id, block) SELECT id, zeroblob(1) FROM pages`)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	d.SetRepairBatchHookForTest(cancel)
	require.ErrorIs(t, d.RepairMessageFTS(ctx), context.Canceled)
	var remaining int
	require.NoError(t, d.Reader().QueryRow(t.Context(), "SELECT count(*) FROM messages_fts_retired_data").Scan(&remaining))
	require.Positive(t, remaining)
	require.Less(t, remaining, 2001)
	require.NoError(t, d.Close())

	reopened, err := db.OpenDaemonWithProgress(t.Context(), path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	require.True(t, reopened.MessageFTSRepairPending.Load())
	// Compaction checks the copied archive even when cleanup is incomplete.
	var check string
	require.NoError(t, reopened.Reader().QueryRow(t.Context(), "PRAGMA quick_check").Scan(&check))
	require.Equal(t, "ok", check)
	require.NoError(t, reopened.RepairMessageFTS(t.Context()))
	page, err := New(reopened).Search(t.Context(), db.SearchFilter{Query: "needle"})
	require.NoError(t, err)
	require.Len(t, page.Results, 1)
}

func TestRepairMessageFTSInvalidatesSavedSearchPage(t *testing.T) {
	t.Run("deferred rebuild", func(t *testing.T) {
		d := testDB(t)
		coretest.SeedSearchSession(t, d.DB, "session", "project", nil)
		coretest.InsertMessages(t, d.DB, db.Message{SessionID: "session", Role: "user", Content: "needle"})
		page, err := d.Search(t.Context(), db.SearchFilter{Query: "needle"})
		require.NoError(t, err)
		require.Len(t, page.Results, 1)
		require.NoError(t, db.PrepareMessageFTSRepair(t.Context(), d.Writer()))
		d.MessageFTSRepairPending.Store(true)
		_, err = d.Writer().Exec(t.Context(), `UPDATE messages SET content='other' WHERE session_id='session'`)
		require.NoError(t, err)
		require.NoError(t, d.RepairMessageFTS(t.Context()))
		page, err = d.Search(t.Context(), db.SearchFilter{Query: "needle"})
		require.NoError(t, err)
		assert.Empty(t, page.Results)
	})
	t.Run("worker handoff", func(t *testing.T) {
		d := testDB(t)
		coretest.SeedSearchSession(t, d.DB, "first", "project", nil)
		coretest.SeedSearchSession(t, d.DB, "second", "project", nil)
		coretest.InsertMessages(t, d.DB, db.Message{SessionID: "first", Role: "user", Content: "needle"})
		coretest.InsertMessages(t, d.DB, db.Message{SessionID: "second", Role: "user", Content: "needle"})
		_, err := d.Writer().Exec(t.Context(), `INSERT INTO messages_fts(messages_fts, rowid, rendered, content)
 SELECT 'delete', id, content, COALESCE(dialogue_text, content) FROM messages WHERE session_id='second'`)
		require.NoError(t, err)
		filter := db.SearchFilter{Query: "needle"}
		page, err := d.Search(t.Context(), filter)
		require.NoError(t, err)
		require.Len(t, page.Results, 1)
		require.NoError(t, db.PrepareMessageFTSRepair(t.Context(), d.Writer()))
		d.MessageFTSRepairPending.Store(true)
		require.NoError(t, d.CloseWriter())
		worker, err := db.Open(t.Context(), d.Path())
		require.NoError(t, err)
		require.NoError(t, worker.Close())
		require.NoError(t, d.ReopenWriter())
		require.False(t, d.HasFTS(t.Context()))
		require.NoError(t, d.RepairMessageFTS(t.Context()))
		page, err = d.Search(t.Context(), filter)
		require.NoError(t, err)
		require.Len(t, page.Results, 2)
	})
}

func TestPromptImageFTSUpgrade(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "archive.db")
	d := New(coretest.OpenUnmanaged(t, path, "source"))
	coretest.InsertSession(t, d.DB, "legacy", "project")
	content := "![image](asset://uniqueimagehash.png)\n\ntypedpromptword"
	coretest.InsertMessages(t, d.DB, db.Message{SessionID: "legacy", Role: "user", Content: content, DialogueText: new("typedpromptword")})
	_, err := d.Writer().Exec(t.Context(), `DROP TRIGGER messages_ai; DROP TRIGGER messages_ad; DROP TRIGGER messages_au;
 DROP VIEW message_search_content;
 CREATE VIEW message_search_content AS SELECT id, session_id, content AS rendered, COALESCE(dialogue_text, content) AS content FROM messages
 UNION ALL SELECT id, NULL, text, '' FROM image_text_cache;
 INSERT INTO messages_fts(messages_fts) VALUES('rebuild');
 UPDATE stats SET value='1' WHERE key='message_search_corpus_version';`)
	require.NoError(t, err)
	require.NoError(t, d.Close())
	dReopened299, err := db.OpenWithProgress(t.Context(), path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	d = New(dReopened299)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	page, err := d.Search(t.Context(), db.SearchFilter{Query: "uniqueimagehash"})
	require.NoError(t, err)
	assert.Empty(t, page.Results)
	_, err = d.Writer().Exec(t.Context(), `UPDATE messages SET content = content || ' changed' WHERE session_id='legacy';
 INSERT INTO messages_fts(messages_fts, rank) VALUES('integrity-check', 1)`)
	require.NoError(t, err)
	page, err = d.Search(t.Context(), db.SearchFilter{Query: "typedpromptword"})
	require.NoError(t, err)
	require.Len(t, page.Results, 1)
	assert.NotContains(t, page.Results[0].Snippet, "asset://")
}

func TestMessageFTSBuildSurvivesChangesBetweenBatches(t *testing.T) {
	t.Cleanup(db.SetToolSubstringBatchRowsForTest(6))
	for _, mode := range []string{"one run", "restart", "older corpus"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "archive.db")
			d := New(coretest.OpenAt(t, path))
			coretest.SeedSearchSession(t, d.DB, "s", "project", nil)
			require.NoError(t, d.DropFTS(ctx))
			exec := func(query string, args ...any) {
				_, err := d.Writer().Exec(ctx, query, args...)
				require.NoError(t, err)
			}
			const message = `INSERT INTO messages(id,session_id,ordinal,role,content,content_length) VALUES(?1,'s',?1,'user','messageword',11)`
			const image = `INSERT INTO image_text_cache(id,image_hash,processor,provider,model,revision,text) VALUES(?1,?1,'p','','','','imageword')`
			for i := 1; i <= 18; i++ {
				exec(message, i)
				if i <= 12 {
					exec(image, -i)
				}
			}
			d.MessageFTSRepairPending.Store(true)
			run, cancel := context.WithCancel(ctx)
			defer cancel()
			var saved, changed, retired bool
			d.SetRepairBatchHookForTest(func() {
				if !d.MessageFTSRepairPending.Load() {
					return
				}
				require.NoError(t, d.Reader().QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE name='messages_fts_retired_data')").Scan(&retired))
				require.False(t, retired)
				require.False(t, d.HasFTS(ctx))
				if !saved {
					coretest.SeedSearchSession(t, d.DB, "new", "project", nil)
					coretest.InsertMessages(t, d.DB, db.Message{SessionID: "new", Role: "user", Content: "newconversation"})
					saved = true
					exec("UPDATE image_text_cache SET text='editedimage' WHERE id IN (-10,-4)")
					exec("DELETE FROM image_text_cache WHERE id IN (-11,-3)")
					exec(image, -11)
					exec(image, -3)
				}
				var cursor int64
				require.NoError(t, d.Reader().QueryRow(ctx, "SELECT value FROM stats WHERE key='message_fts_build_"+db.SearchCorpusVersion+"'").Scan(&cursor))
				if !changed && cursor > 0 {
					changed = true
					exec("UPDATE messages SET content='editedmessage' WHERE id IN (2,15)")
					exec("DELETE FROM messages WHERE id IN (3,16)")
					exec(message, 3)
					exec(message, 16)
					if mode != "one run" {
						cancel()
					}
				}
			})
			err := d.RepairMessageFTS(run)
			if mode == "one run" {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, context.Canceled)
				if mode == "older corpus" {
					exec("UPDATE stats SET key='message_fts_build_0' WHERE key GLOB 'message_fts_build_*'")
				}
				require.NoError(t, d.Close())
				d = New(coretest.OpenDaemonArchive(t, path))
				d.SetRepairBatchHookForTest(func() {
					if !retired {
						require.NoError(t, d.Reader().QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE name='messages_fts_retired_data')").Scan(&retired))
						if retired {
							coretest.SeedSearchSession(t, d.DB, "duringcleanup", "project", nil)
							coretest.InsertMessages(t, d.DB, db.Message{SessionID: "duringcleanup", Role: "user", Content: "cleanupword"})
						}
					}
				})
				require.NoError(t, d.RepairMessageFTS(ctx))
				require.Equal(t, mode == "older corpus", retired)
			}
			require.True(t, saved)
			require.True(t, changed)
			exec("INSERT INTO messages_fts(messages_fts, rank) VALUES('integrity-check', 1)")
			for word, count := range map[string]int{"editedimage": 2, "editedmessage": 2, "newconversation": 1} {
				var n int
				require.NoError(t, d.Reader().QueryRow(ctx, "SELECT count(*) FROM messages_fts WHERE messages_fts MATCH ?", word).Scan(&n))
				require.Equal(t, count, n, word)
			}
			for object := range coretest.ArchiveSchema(t, d.DB) {
				require.NotContains(t, object, "fts_build")
			}
		})
	}
}
