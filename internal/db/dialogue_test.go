package db

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
)

func TestDialogueFTSUpgradePreservesMessages(t *testing.T) {
	const total, needle = 21, 12
	path := filepath.Join(t.TempDir(), "archive.db")
	d := testDBAtPath(t, path, "source")
	insertSession(t, d, "legacy", "project", func(s *Session) { s.Agent = "pi"; s.UserMessageCount = 2 })
	require.NoError(t, d.DropFTS(t.Context()))
	_, err := d.getWriter().Exec(t.Context(), fmt.Sprintf(`DROP VIEW message_search_content;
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
 PRAGMA user_version=%d; UPDATE sessions SET data_version=%d;`, total, needle, needle, CurrentDataVersion()-1, CurrentDataVersion()-1))
	require.NoError(t, err)
	var beforeID int64
	require.NoError(t, d.getReader().QueryRow(t.Context(),
		"SELECT id FROM messages WHERE session_id = 'legacy' AND ordinal = ?", needle).Scan(&beforeID))
	require.NoError(t, d.Close())

	var details []string
	d, err = OpenWithProgress(t.Context(), path, config.ArchiveContentFull, func(progress OpenProgress) {
		details = append(details, progress.Detail)
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })

	stored, err := d.GetAllMessages(t.Context(), "legacy")
	require.NoError(t, err)
	require.Len(t, stored, total)
	assert.Equal(t, "answerneedle [Thinking] reasoningneedle", stored[needle].Content)
	assert.Nil(t, stored[needle].DialogueText)
	assert.Equal(t, beforeID, stored[needle].ID)
	assert.Equal(t, "reasoningneedle", stored[needle].ThinkingText)
	for _, term := range []string{"answerneedle", "reasoningneedle"} {
		ordinary, err := d.Search(t.Context(), SearchFilter{Query: term})
		require.NoError(t, err)
		assert.Len(t, ordinary.Results, 1, term)
	}

	assert.Contains(t, details, "Updating full-text search")
}

func TestDialogueFTSCorpusVersion(t *testing.T) {
	for _, tc := range []struct {
		name, marker string
		rebuild      bool
		trigger      string
	}{
		{name: "older", marker: "0", rebuild: true},
		{
			name: "current", marker: searchCorpusVersion,
			trigger: `CREATE TRIGGER messages_au AFTER UPDATE ON messages BEGIN
 INSERT INTO messages_fts(messages_fts, rowid, rendered, content)
 VALUES('delete', old.id, old.content, COALESCE(old.dialogue_text, old.content));
 INSERT INTO messages_fts(rowid, rendered, content)
 VALUES(new.id, new.content, COALESCE(new.dialogue_text, new.content));
END`,
		},
		{
			name: "newer", marker: "10",
			trigger: `CREATE TRIGGER messages_au AFTER UPDATE ON messages
BEGIN
 SELECT 1;
END`,
		},
		{name: "invalid", marker: "invalid", rebuild: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			seedSearchSession(t, d, "version", "proj", nil)
			insertMessages(t, d, Message{SessionID: "version", Role: "user", Content: "needle"})
			_, err := d.getWriter().Exec(t.Context(), "UPDATE stats SET value = ? WHERE key = ?", tc.marker, searchCorpusVersionStatsKey)
			require.NoError(t, err)
			if tc.trigger != "" {
				_, err := d.getWriter().Exec(t.Context(), "DROP TRIGGER messages_au;"+tc.trigger)
				require.NoError(t, err)
			}
			needsRepair, err := refreshDialogueFTS(t.Context(), d.getWriter())
			require.NoError(t, err)
			assert.Equal(t, tc.rebuild, needsRepair)
			if tc.trigger != "" {
				var triggerAfter string
				require.NoError(t, d.getReader().QueryRow(t.Context(), "SELECT sql FROM sqlite_master WHERE name = 'messages_au'").Scan(&triggerAfter))
				if tc.marker == searchCorpusVersion {
					assert.Contains(t, triggerAfter, "WHEN", "upgrade the current corpus's trigger")
				} else {
					assert.Equal(t, tc.trigger, triggerAfter, "preserve the newer build's trigger")
				}
			}
			if !tc.rebuild {
				var marker string
				require.NoError(t, d.getReader().QueryRow(t.Context(), "SELECT value FROM stats WHERE key = ?", searchCorpusVersionStatsKey).Scan(&marker))
				assert.Equal(t, tc.marker, marker)
			}
		})
	}
}

func TestDialogueFTSRefreshImageText(t *testing.T) {
	d := testDB(t)
	seedSearchSession(t, d, "version", "proj", nil)
	insertMessages(t, d, Message{SessionID: "version", Role: "user", Content: "existingneedle"})
	var err error
	_, err = d.getWriter().Exec(t.Context(), `DROP TRIGGER image_text_ai; DROP TRIGGER image_text_ad; DROP TRIGGER image_text_au;
 DROP VIEW message_search_content;
 CREATE VIEW message_search_content AS SELECT id, session_id, content AS rendered, COALESCE(dialogue_text, content) AS content FROM messages;`)
	require.NoError(t, err)
	needsRepair, err := refreshDialogueFTS(t.Context(), d.getWriter())
	require.NoError(t, err)
	require.False(t, needsRepair)
	_, err = d.getWriter().Exec(t.Context(), `INSERT INTO image_text_cache(id,image_hash,processor,provider,model,revision,text) VALUES(-1,'hash','processor','provider','model','revision','oldneedle')`)
	require.NoError(t, err)
	_, err = d.getWriter().Exec(t.Context(), `UPDATE image_text_cache SET text='newneedle' WHERE id=-1`)
	require.NoError(t, err)
	for _, item := range []struct {
		term  string
		count int
	}{{"oldneedle", 0}, {"newneedle", 1}, {"existingneedle", 1}} {
		var count int
		require.NoError(t, d.getReader().QueryRow(t.Context(), `SELECT count(*) FROM messages_fts WHERE messages_fts MATCH ?`, item.term).Scan(&count))
		require.Equal(t, item.count, count, item.term)
	}
	_, err = d.getWriter().Exec(t.Context(), `INSERT INTO messages_fts(messages_fts, rank) VALUES('integrity-check', 1)`)
	require.NoError(t, err)
}

func TestDropFTSInterruptedKeepsIndexConsistent(t *testing.T) {
	d := testDB(t)
	_, err := d.getWriter().Exec(t.Context(), `CREATE TRIGGER stats_fail BEFORE DELETE ON stats
 BEGIN SELECT RAISE(ABORT, 'interrupted'); END`)
	require.NoError(t, err)
	require.Error(t, d.DropFTS(t.Context()))

	var objects, marker int
	require.NoError(t, d.getReader().QueryRow(t.Context(),
		`SELECT COUNT(*) FROM sqlite_master WHERE name IN ('messages_fts', 'messages_ai', 'messages_ad', 'messages_au')`,
	).Scan(&objects))
	require.NoError(t, d.getReader().QueryRow(t.Context(),
		"SELECT COUNT(*) FROM stats WHERE key = ?", searchCorpusVersionStatsKey,
	).Scan(&marker))
	assert.Equal(t, 4, objects)
	assert.Equal(t, 1, marker)
}

func TestDialogueProjectionSeparatesMessagesAndThinking(t *testing.T) {
	for _, classified := range []bool{true, false} {
		t.Run(strconv.FormatBool(classified), func(t *testing.T) {
			d := testDB(t)
			insertSession(t, d, "search", "project", func(s *Session) { s.UserMessageCount = 2 })
			message := Message{
				SessionID: "search", Ordinal: 1, Role: "assistant",
				Content:      "answerneedle [Thinking] reasoningneedle [/Thinking] [Read: file.txt]",
				ThinkingText: "reasoningneedle",
			}
			if classified {
				message.DialogueText = new("answerneedle")
			}
			insertMessages(t, d, Message{SessionID: "search", Role: "user", Content: "Question"}, message)
			for _, mode := range []string{"substring", "regex", "fts", "terms"} {
				for _, term := range []string{"answerneedle", "reasoningneedle", "file.txt"} {
					page, err := d.SearchContent(t.Context(), ContentSearchFilter{Pattern: term, Mode: mode, Sources: []string{"messages"}})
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
						page, err := d.SearchContent(t.Context(), ContentSearchFilter{Pattern: "reasoningneedle", Mode: mode, Sources: sources})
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
		_, err := d.SearchContent(t.Context(), ContentSearchFilter{Pattern: "reasoningneedle", Mode: mode, Sources: []string{"thinking"}})
		var inputErr *SearchInputError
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
			if tc.name == "cjk" && !simpleFTSRuntimeConfig.available() {
				t.Skip("simple FTS5 runtime is not installed for this test process")
			}
			d := testDB(t)
			insertSession(t, d, "search", "project", func(s *Session) { s.UserMessageCount = 2 })
			messages := []Message{
				{SessionID: "search", Ordinal: 0, Role: "user", Content: "Question"},
				{SessionID: "search", Ordinal: 1, Role: "assistant", Content: tc.dialogue + " [Thinking] " + tc.hidden},
				{SessionID: "search", Ordinal: 2, Role: "assistant", Content: "Done"},
			}
			insertMessages(t, d, messages...)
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
					var markerBefore, markerAfter string
					require.NoError(t, d.getWriter().QueryRow(t.Context(), "SELECT sync_marker FROM sessions WHERE id='search'").Scan(&markerBefore))
					before := totalWriterChanges(t, d)
					_, err := d.getWriter().Exec(t.Context(), `UPDATE messages
SET content = content, dialogue_text = dialogue_text, output_tokens = output_tokens
WHERE session_id = 'search' AND ordinal = 1`)
					require.NoError(t, err)
					require.NoError(t, d.getWriter().QueryRow(t.Context(), "SELECT sync_marker FROM sessions WHERE id='search'").Scan(&markerAfter))
					// The message write also rotates its source witness and may
					// advance the session marker when the clock has moved.
					expectedChanges := int64(2)
					if markerAfter != markerBefore {
						expectedChanges++
					}
					assert.Equal(t, expectedChanges, totalWriterChanges(t, d)-before, "unchanged text must skip both FTS indexes")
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
				_, err := d.getWriter().Exec(t.Context(), "INSERT INTO messages_fts(messages_fts, rank) VALUES('integrity-check', 1)")
				require.NoError(t, err, phase)
				if tc.name == "cjk" {
					_, err := d.getWriter().Exec(t.Context(), "INSERT INTO messages_cjk_fts(messages_cjk_fts, rank) VALUES('integrity-check', 1)")
					require.NoError(t, err, phase)
				}
				for _, term := range terms {
					page, err := d.SearchContent(t.Context(), ContentSearchFilter{Pattern: term, Mode: "fts", Sources: []string{"messages"}})
					require.NoError(t, err, "%s %s", phase, term)
					if phase != "delete" && dialogue != "" && strings.Contains(dialogue, term) {
						require.Len(t, page.Matches, 1, "%s %s", phase, term)
						assert.Equal(t, dialogue, page.Matches[0].Snippet, phase)
					} else {
						assert.Empty(t, page.Matches, "%s %s", phase, term)
					}
				}
				for _, term := range []string{"Question", tc.hidden, tc.replacement} {
					page, err := d.Search(t.Context(), SearchFilter{Query: term})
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

func TestProjectionOnlyReparsePreservesTranscriptFreshness(t *testing.T) {
	d := testDB(t)
	insertSession(t, d, "projection", "project")
	messages := []Message{{SessionID: "projection", Role: "assistant", Content: "Answer [Thinking] reasoning"}}
	insertMessages(t, d, messages...)
	_, err := d.getWriter().Exec(t.Context(), `UPDATE sessions SET
		secrets_rules_version = 'secrets-current', friction_rules_version = 'friction-current',
		local_modified_at = '2026-05-01T10:00:00Z' WHERE id = 'projection'`)
	require.NoError(t, err)
	storedBefore, err := d.GetAllMessages(t.Context(), "projection")
	require.NoError(t, err)
	require.Len(t, storedBefore, 1)
	before, err := d.GetSession(t.Context(), "projection")
	require.NoError(t, err)
	for _, dialogue := range []string{"Answer", ""} {
		messages[0].DialogueText = new(dialogue)
		require.NoError(t, d.ReplaceSessionMessages(t.Context(), "projection", messages))
		stored, err := d.GetAllMessages(t.Context(), "projection")
		require.NoError(t, err)
		require.Len(t, stored, 1)
		assert.Equal(t, storedBefore[0].ID, stored[0].ID)
		assert.Equal(t, new(dialogue), stored[0].DialogueText)
		after, err := d.GetSession(t.Context(), "projection")
		require.NoError(t, err)
		assert.Equal(t, before.TranscriptRevision, after.TranscriptRevision)
		var secretVersion, frictionVersion, modified string
		require.NoError(t, d.getReader().QueryRow(t.Context(), `SELECT secrets_rules_version,
			friction_rules_version, local_modified_at FROM sessions WHERE id = 'projection'`).Scan(&secretVersion, &frictionVersion, &modified))
		assert.Equal(t, "secrets-current", secretVersion)
		assert.Equal(t, "friction-current", frictionVersion)
		assert.Equal(t, "2026-05-01T10:00:00Z", modified)
	}
}

func TestDaemonOpenDefersMessageFTSRepair(t *testing.T) {
	for _, state := range []string{"missing", "stale", "current"} {
		t.Run(state, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "archive.db")
			d := testDBAtPath(t, path, "source")
			seedSearchSession(t, d, "session", "project", nil)
			insertMessages(t, d, Message{SessionID: "session", Role: "user", Content: "needle deploy window"})
			if state == "missing" {
				require.NoError(t, d.DropFTS(t.Context()))
			}
			if state == "stale" {
				_, err := d.getWriter().Exec(t.Context(), `DROP TRIGGER messages_ai; DROP TRIGGER messages_ad; DROP TRIGGER messages_au; DROP TABLE messages_fts;
 CREATE VIRTUAL TABLE messages_fts USING fts5(content, content='messages', content_rowid='id');
 UPDATE stats SET value='0' WHERE key='message_search_corpus_version'`)
				require.NoError(t, err)
			}
			require.NoError(t, d.Close())
			d, err := OpenDaemonWithProgress(t.Context(), path, config.ArchiveContentFull, nil)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, d.Close()) })
			assert.Equal(t, state == "current", d.HasFTS(t.Context()))
			if state != "current" {
				filter := ContentSearchFilter{Pattern: "deploy window", Limit: 50, Sources: []string{"messages"}}
				_, err := d.SearchContent(t.Context(), filter)
				require.ErrorIs(t, err, errFTSUnavailable)
				filter.Pattern = `"deploy window"`
				page, err := d.SearchContent(t.Context(), filter)
				require.NoError(t, err)
				require.Len(t, page.Matches, 1)
				assert.Equal(t, "session", page.Matches[0].SessionID)
			}
			var tokenBefore, tokenAfter string
			require.NoError(t, d.getReader().QueryRow(t.Context(), `SELECT value FROM archive_metadata WHERE key='search_history_token'`).Scan(&tokenBefore))
			require.NoError(t, d.RepairMessageFTS(t.Context()))
			require.NoError(t, d.getReader().QueryRow(t.Context(), `SELECT value FROM archive_metadata WHERE key='search_history_token'`).Scan(&tokenAfter))
			if state == "current" {
				assert.Equal(t, tokenBefore, tokenAfter)
			}
			assert.True(t, d.HasFTS(t.Context()))
			content, err := d.SearchContent(t.Context(), ContentSearchFilter{Pattern: "deploy window", Limit: 50, Sources: []string{"messages"}})
			require.NoError(t, err)
			require.Len(t, content.Matches, 1)
			assert.Equal(t, "session", content.Matches[0].SessionID)
			page, err := d.Search(t.Context(), SearchFilter{Query: "needle"})
			require.NoError(t, err)
			assert.Len(t, page.Results, 1)
		})
	}
}

func TestRepairMessageFTSInvalidatesSavedSearchPage(t *testing.T) {
	t.Run("deferred rebuild", func(t *testing.T) {
		d := testDB(t)
		seedSearchSession(t, d, "session", "project", nil)
		insertMessages(t, d, Message{SessionID: "session", Role: "user", Content: "needle"})
		page, err := d.Search(t.Context(), SearchFilter{Query: "needle"})
		require.NoError(t, err)
		require.Len(t, page.Results, 1)
		require.NoError(t, prepareMessageFTSRepair(t.Context(), d.getWriter()))
		d.messageFTSRepairPending.Store(true)
		_, err = d.getWriter().Exec(t.Context(), `UPDATE messages SET content='other' WHERE session_id='session'`)
		require.NoError(t, err)
		require.NoError(t, d.RepairMessageFTS(t.Context()))
		page, err = d.Search(t.Context(), SearchFilter{Query: "needle"})
		require.NoError(t, err)
		assert.Empty(t, page.Results)
	})
	t.Run("worker handoff", func(t *testing.T) {
		d := testDB(t)
		seedSearchSession(t, d, "first", "project", nil)
		seedSearchSession(t, d, "second", "project", nil)
		insertMessages(t, d, Message{SessionID: "first", Role: "user", Content: "needle"})
		insertMessages(t, d, Message{SessionID: "second", Role: "user", Content: "needle"})
		_, err := d.getWriter().Exec(t.Context(), `INSERT INTO messages_fts(messages_fts, rowid, rendered, content)
 SELECT 'delete', id, content, COALESCE(dialogue_text, content) FROM messages WHERE session_id='second'`)
		require.NoError(t, err)
		filter := SearchFilter{Query: "needle"}
		page, err := d.Search(t.Context(), filter)
		require.NoError(t, err)
		require.Len(t, page.Results, 1)
		require.NoError(t, prepareMessageFTSRepair(t.Context(), d.getWriter()))
		d.messageFTSRepairPending.Store(true)
		require.NoError(t, d.CloseWriter())
		worker, err := Open(t.Context(), d.Path())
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

func TestRepairMessageFTSWaitsForWriter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := testDB(t)
		require.NoError(t, d.DropFTS(t.Context()))
		d.messageFTSRepairPending.Store(true)
		require.NoError(t, d.CloseWriter())
		result := make(chan error, 1)
		go func() { result <- d.RepairMessageFTS(t.Context()) }()
		synctest.Wait()
		select {
		case err := <-result:
			require.FailNow(t, "repair returned while the writer was closed", "error: %v", err)
		default:
		}
		require.NoError(t, d.ReopenWriter())
		require.NoError(t, <-result)
		assert.True(t, d.HasFTS(t.Context()))
	})
}

func TestPromptImageFTSUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "archive.db")
	d := testDBAtPath(t, path, "source")
	insertSession(t, d, "legacy", "project")
	content := "![image](asset://uniqueimagehash.png)\n\ntypedpromptword"
	insertMessages(t, d, Message{SessionID: "legacy", Role: "user", Content: content, DialogueText: new("typedpromptword")})
	_, err := d.getWriter().Exec(t.Context(), `DROP TRIGGER messages_ai; DROP TRIGGER messages_ad; DROP TRIGGER messages_au;
 DROP VIEW message_search_content;
 CREATE VIEW message_search_content AS SELECT id, session_id, content AS rendered, COALESCE(dialogue_text, content) AS content FROM messages
 UNION ALL SELECT id, NULL, text, '' FROM image_text_cache;
 INSERT INTO messages_fts(messages_fts) VALUES('rebuild');
 UPDATE stats SET value='1' WHERE key='message_search_corpus_version';`)
	require.NoError(t, err)
	require.NoError(t, d.Close())
	d, err = OpenWithProgress(t.Context(), path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	page, err := d.Search(t.Context(), SearchFilter{Query: "uniqueimagehash"})
	require.NoError(t, err)
	assert.Empty(t, page.Results)
	_, err = d.getWriter().Exec(t.Context(), `UPDATE messages SET content = content || ' changed' WHERE session_id='legacy';
 INSERT INTO messages_fts(messages_fts, rank) VALUES('integrity-check', 1)`)
	require.NoError(t, err)
	page, err = d.Search(t.Context(), SearchFilter{Query: "typedpromptword"})
	require.NoError(t, err)
	require.Len(t, page.Results, 1)
	assert.NotContains(t, page.Results[0].Snippet, "asset://")
}

func TestDialogueDedupePreservesOlderFTSTrigger(t *testing.T) {
	d := testDB(t)
	insertSession(t, d, "legacy", "project")
	insertMessages(t, d, Message{SessionID: "legacy", Role: "user", Content: "![image](asset://oldimage.png)\n\nlegacy prompt", DialogueText: new("legacy prompt")})
	const oldTrigger = `CREATE TRIGGER messages_au AFTER UPDATE OF content, dialogue_text ON messages
 BEGIN
 INSERT INTO messages_fts(messages_fts, rowid, rendered, content) VALUES('delete', old.id, old.content, COALESCE(old.dialogue_text, old.content));
 INSERT INTO messages_fts(rowid, rendered, content) VALUES(new.id, new.content, COALESCE(new.dialogue_text, new.content));
 END`
	_, err := d.getWriter().Exec(t.Context(), `DROP TRIGGER messages_au; DROP VIEW message_search_content;
 CREATE VIEW message_search_content AS SELECT id, session_id, content AS rendered, COALESCE(dialogue_text, content) AS content FROM messages
 UNION ALL SELECT id, NULL, text, '' FROM image_text_cache;
 INSERT INTO messages_fts(messages_fts) VALUES('rebuild');
 INSERT INTO stats(key, value) VALUES('dialogue_dedupe_cursor', 0);`+oldTrigger)
	require.NoError(t, err)
	done, err := dedupeDialogueBatchLocked(t.Context(), d.getWriter())
	require.NoError(t, err)
	require.True(t, done)
	_, err = d.getWriter().Exec(t.Context(), `UPDATE messages SET content = 'updated prompt' WHERE session_id='legacy';
 INSERT INTO messages_fts(messages_fts, rank) VALUES('integrity-check', 1);`)
	require.NoError(t, err)
}
