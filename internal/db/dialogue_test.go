package db_test

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestDialogueFTSCorpusVersion(t *testing.T) {
	for _, tc := range []struct {
		name, marker string
		rebuild      bool
		trigger      string
	}{
		{name: "older", marker: "0", rebuild: true},
		{
			name: "current", marker: db.SearchCorpusVersion,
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
			d := coretest.Open(t)
			coretest.SeedSearchSession(t, d, "version", "proj", nil)
			coretest.InsertMessages(t, d, db.Message{SessionID: "version", Role: "user", Content: "needle"})
			_, err := d.Writer().Exec(t.Context(), "UPDATE stats SET value = ? WHERE key = ?", tc.marker, db.SearchCorpusVersionStatsKey)
			require.NoError(t, err)
			if tc.trigger != "" {
				_, err := d.Writer().Exec(t.Context(), "DROP TRIGGER messages_au;"+tc.trigger)
				require.NoError(t, err)
			}
			needsRepair, err := db.RefreshDialogueFTSForTest(t.Context(), d.Writer())
			require.NoError(t, err)
			assert.Equal(t, tc.rebuild, needsRepair)
			if tc.trigger != "" {
				var triggerAfter string
				require.NoError(t, d.Reader().QueryRow(t.Context(), "SELECT sql FROM sqlite_master WHERE name = 'messages_au'").Scan(&triggerAfter))
				if tc.marker == db.SearchCorpusVersion {
					assert.Contains(t, triggerAfter, "WHEN", "upgrade the current corpus's trigger")
				} else {
					assert.Equal(t, tc.trigger, triggerAfter, "preserve the newer build's trigger")
				}
			}
			if !tc.rebuild {
				var marker string
				require.NoError(t, d.Reader().QueryRow(t.Context(), "SELECT value FROM stats WHERE key = ?", db.SearchCorpusVersionStatsKey).Scan(&marker))
				assert.Equal(t, tc.marker, marker)
			}
		})
	}
}

func TestDialogueFTSRefreshImageText(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	coretest.SeedSearchSession(t, d, "version", "proj", nil)
	coretest.InsertMessages(t, d, db.Message{SessionID: "version", Role: "user", Content: "existingneedle"})
	var err error
	_, err = d.Writer().Exec(t.Context(), `DROP TRIGGER image_text_ai; DROP TRIGGER image_text_ad; DROP TRIGGER image_text_au;
 DROP VIEW message_search_content;
 CREATE VIEW message_search_content AS SELECT id, session_id, content AS rendered, COALESCE(dialogue_text, content) AS content FROM messages;`)
	require.NoError(t, err)
	needsRepair, err := db.RefreshDialogueFTSForTest(t.Context(), d.Writer())
	require.NoError(t, err)
	require.False(t, needsRepair)
	_, err = d.Writer().Exec(t.Context(), `INSERT INTO image_text_cache(id,image_hash,processor,provider,model,revision,text) VALUES(-1,'hash','processor','provider','model','revision','oldneedle')`)
	require.NoError(t, err)
	_, err = d.Writer().Exec(t.Context(), `UPDATE image_text_cache SET text='newneedle' WHERE id=-1`)
	require.NoError(t, err)
	for _, item := range []struct {
		term  string
		count int
	}{{"oldneedle", 0}, {"newneedle", 1}, {"existingneedle", 1}} {
		var count int
		require.NoError(t, d.Reader().QueryRow(t.Context(), `SELECT count(*) FROM messages_fts WHERE messages_fts MATCH ?`, item.term).Scan(&count))
		require.Equal(t, item.count, count, item.term)
	}
	_, err = d.Writer().Exec(t.Context(), `INSERT INTO messages_fts(messages_fts, rank) VALUES('integrity-check', 1)`)
	require.NoError(t, err)
}

func TestDropFTSInterruptedKeepsIndexConsistent(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	_, err := d.Writer().Exec(t.Context(), `CREATE TRIGGER stats_fail BEFORE DELETE ON stats
 BEGIN SELECT RAISE(ABORT, 'interrupted'); END`)
	require.NoError(t, err)
	require.Error(t, d.DropFTS(t.Context()))

	var objects, marker int
	require.NoError(t, d.Reader().QueryRow(t.Context(),
		`SELECT COUNT(*) FROM sqlite_master WHERE name IN ('messages_fts', 'messages_ai', 'messages_ad', 'messages_au')`,
	).Scan(&objects))
	require.NoError(t, d.Reader().QueryRow(t.Context(),
		"SELECT COUNT(*) FROM stats WHERE key = ?", db.SearchCorpusVersionStatsKey,
	).Scan(&marker))
	assert.Equal(t, 4, objects)
	assert.Equal(t, 1, marker)
}

func TestProjectionOnlyReparsePreservesTranscriptFreshness(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	coretest.InsertSession(t, d, "projection", "project")
	messages := []db.Message{{SessionID: "projection", Role: "assistant", Content: "Answer [Thinking] reasoning"}}
	coretest.InsertMessages(t, d, messages...)
	_, err := d.Writer().Exec(t.Context(), `UPDATE sessions SET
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
		require.NoError(t, d.Reader().QueryRow(t.Context(), `SELECT secrets_rules_version,
			friction_rules_version, local_modified_at FROM sessions WHERE id = 'projection'`).Scan(&secretVersion, &frictionVersion, &modified))
		assert.Equal(t, "secrets-current", secretVersion)
		assert.Equal(t, "friction-current", frictionVersion)
		assert.Equal(t, "2026-05-01T10:00:00Z", modified)
	}
}

func TestRepairMessageFTSWaitsForWriter(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		d := coretest.Open(t)
		require.NoError(t, d.DropFTS(t.Context()))
		d.MessageFTSRepairPending.Store(true)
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

func TestDialogueDedupeLeavesMessageFTSBuildUntouched(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := coretest.Open(t)
	coretest.SeedSearchSession(t, d, "s", "project", [][2]string{{"user", "needle"}})
	require.NoError(t, d.DropFTS(ctx))
	_, err := d.Writer().Exec(ctx, `UPDATE messages SET dialogue_text=content, dialogue_is_content=0;
 INSERT INTO stats(key,value) VALUES('dialogue_dedupe_cursor',0)`)
	require.NoError(t, err)
	d.MessageFTSRepairPending.Store(true)
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	d.SetRepairBatchHookForTest(cancel)
	require.ErrorIs(t, d.RepairMessageFTS(run), context.Canceled)

	// Rewriting an indexed row adds a new FTS5 segment even for identical text.
	const segments = "SELECT count(DISTINCT segid) FROM messages_fts_build_idx"
	var before, after int
	require.NoError(t, d.Reader().QueryRow(ctx, segments).Scan(&before))
	require.Positive(t, before)
	done, err := db.DedupeDialogueBatchLockedForTest(ctx, d.Writer())
	require.NoError(t, err)
	require.True(t, done)
	var deduped bool
	require.NoError(t, d.Reader().QueryRow(ctx, "SELECT dialogue_text IS NULL AND dialogue_is_content FROM messages WHERE session_id='s'").Scan(&deduped))
	require.True(t, deduped)
	require.NoError(t, d.Reader().QueryRow(ctx, segments).Scan(&after))
	require.Equal(t, before, after)
}

func TestDialogueDedupePreservesOlderFTSTrigger(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	coretest.InsertSession(t, d, "legacy", "project")
	coretest.InsertMessages(t, d, db.Message{SessionID: "legacy", Role: "user", Content: "![image](asset://oldimage.png)\n\nlegacy prompt", DialogueText: new("legacy prompt")})
	const oldTrigger = `CREATE TRIGGER messages_au AFTER UPDATE OF content, dialogue_text ON messages
 BEGIN
 INSERT INTO messages_fts(messages_fts, rowid, rendered, content) VALUES('delete', old.id, old.content, COALESCE(old.dialogue_text, old.content));
 INSERT INTO messages_fts(rowid, rendered, content) VALUES(new.id, new.content, COALESCE(new.dialogue_text, new.content));
 END`
	_, err := d.Writer().Exec(t.Context(), `DROP TRIGGER messages_au; DROP VIEW message_search_content;
 CREATE VIEW message_search_content AS SELECT id, session_id, content AS rendered, COALESCE(dialogue_text, content) AS content FROM messages
 UNION ALL SELECT id, NULL, text, '' FROM image_text_cache;
 INSERT INTO messages_fts(messages_fts) VALUES('rebuild');
 INSERT INTO stats(key, value) VALUES('dialogue_dedupe_cursor', 0);`+oldTrigger)
	require.NoError(t, err)
	done, err := db.DedupeDialogueBatchLockedForTest(t.Context(), d.Writer())
	require.NoError(t, err)
	require.True(t, done)
	_, err = d.Writer().Exec(t.Context(), `UPDATE messages SET content = 'updated prompt' WHERE session_id='legacy';
 INSERT INTO messages_fts(messages_fts, rank) VALUES('integrity-check', 1);`)
	require.NoError(t, err)
}
