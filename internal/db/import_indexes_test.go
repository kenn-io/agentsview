package db_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestFirstImportKeepsMessageIndexOfExistingArchive(t *testing.T) {
	t.Parallel()
	d := coretest.OpenDaemonArchive(t, filepath.Join(t.TempDir(), "archive.db"))
	require.NoError(t, d.RepairMessageFTS(t.Context()))
	coretest.SeedSearchSession(t, d, "s", "project", [][2]string{{"user", "find the needleword"}})
	require.NoError(t, d.SuspendImportIndexes(t.Context()))
	assert.True(t, d.HasSubstringIndex(t.Context(), d.Reader()))
	require.NoError(t, d.ResumeImportIndexes(t.Context()))
	require.NoError(t, d.RepairMessageFTS(t.Context()))
	coretest.RequireSubstringIndexMatchesMessages(t, d)
}

func TestSubstringIndexBuildSurvivesChangesBetweenBatches(t *testing.T) {
	t.Cleanup(db.SetToolSubstringBatchRowsForTest(40))
	const rows = 3 * 40
	for name, reopen := range map[string]bool{"one run": false, "stopped after the first batch": true} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "archive.db")
			d := coretest.OpenDaemonArchive(t, path)
			require.NoError(t, d.RepairMessageFTS(ctx))
			require.NoError(t, d.SuspendImportIndexes(ctx))
			coretest.InsertSession(t, d, "s", "project")
			exec := func(d *db.DB, query string, args ...any) {
				_, err := d.Writer().Exec(ctx, query, args...)
				require.NoError(t, err, query)
			}
			const insert = `INSERT INTO messages(id, session_id, ordinal, role, content, thinking_text, content_length)
				VALUES(?1, 's', ?1, 'assistant', 'content ' || hex(?1 * 7919), CASE ?1 % 3 WHEN 0 THEN 'thought ' || ?1 ELSE '' END, 20)`
			for id := range rows {
				exec(d, insert, id+1)
			}
			// Each change touches one message that is indexed and one that is not.
			change := func(d *db.DB, batch int) {
				done, waiting := batch*5+3, rows-batch*5
				exec(d, `UPDATE messages SET content='changed needle', thinking_text='new thought' WHERE id IN (?, ?)`, done, waiting)
				exec(d, `UPDATE messages SET dialogue_text='shown text' WHERE id IN (?, ?)`, done+1, waiting-1)
				exec(d, `DELETE FROM messages WHERE id IN (?, ?)`, done+2, waiting-2)
				exec(d, insert, done+2) // SQLite can reuse the ID of a deleted message.
				exec(d, insert, rows+batch)
			}
			require.NoError(t, d.ResumeImportIndexes(ctx))
			if reopen {
				done, err := db.BuildSubstringIndexBatchForTest(ctx, d.Writer())
				require.NoError(t, err)
				require.False(t, done)
				change(d, 1)
				require.NoError(t, d.Close())
				d = coretest.OpenDaemonArchive(t, path)
				require.True(t, d.SearchRepairPending())
			}
			batches := 1
			d.SetRepairBatchHookForTest(func() {
				if !d.SearchIndexRepairPending.Load() {
					return
				}
				assert.False(t, d.HasSubstringIndex(ctx, d.Reader()), "an unfinished index must stay hidden")
				if batches++; batches <= 3 {
					change(d, batches)
				}
			})
			require.NoError(t, d.RepairMessageFTS(ctx))
			assert.GreaterOrEqual(t, batches, 4)
			coretest.RequireSubstringIndexMatchesMessages(t, d)
			for object := range coretest.ArchiveSchema(t, d) {
				assert.NotContains(t, object, "trigram_build")
			}
			exec(d, `DELETE FROM sessions WHERE id = 's'`)
			coretest.RequireSubstringIndexMatchesMessages(t, d)
		})
	}
}

func TestRetireUnfinishedLegacySubstringBuild(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "archive.db")
	d := coretest.OpenDaemonArchive(t, path)
	require.NoError(t, d.SuspendImportIndexes(ctx))
	coretest.SeedSearchSession(t, d, "s", "project", [][2]string{{"assistant", "needle"}})
	require.NoError(t, d.ResumeImportIndexes(ctx))
	done, err := db.BuildSubstringIndexBatchForTest(ctx, d.Writer())
	require.NoError(t, err)
	require.False(t, done)
	// An interrupted build from before inline images were filtered used this view.
	_, err = d.Writer().Exec(ctx, `DROP VIEW message_trigram_source;
 CREATE VIEW message_trigram_source AS SELECT id, session_id,
 COALESCE(dialogue_text, content) AS content, thinking_text AS thinking FROM messages`)
	require.NoError(t, err)
	require.NoError(t, d.Close())

	d = coretest.OpenDaemonArchive(t, path)
	done, err = db.BuildSubstringIndexBatchForTest(ctx, d.Writer())
	require.NoError(t, err)
	require.False(t, done)
	schema := coretest.ArchiveSchema(t, d)
	require.NotEmpty(t, schema["table message_trigram_build_retired_data"])
	require.NotEmpty(t, schema["table thinking_trigram_build_retired_data"])
	require.NoError(t, d.RepairMessageFTS(ctx))
	coretest.RequireSubstringIndexMatchesMessages(t, d)
	for name := range coretest.ArchiveSchema(t, d) {
		require.NotContains(t, name, "_retired_data")
	}
}

func TestOpenRemovesBuildBesideCompleteIndex(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "archive.db")
	d := coretest.OpenDaemonArchive(t, path)
	require.NoError(t, d.RepairMessageFTS(t.Context()))
	want := coretest.ArchiveSchema(t, d)
	for _, stmt := range []string{"INSERT INTO stats(key, value) VALUES('" + db.SubstringBuildCursorKeyForTest + "', 0)", db.SubstringBuildSchemaForTest} {
		_, err := d.Writer().Exec(t.Context(), stmt)
		require.NoError(t, err)
	}
	require.NoError(t, d.Close())
	d = coretest.OpenDaemonArchive(t, path)
	assert.Equal(t, want, coretest.ArchiveSchema(t, d))
}

func TestMessageFTSBatchSize(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := coretest.Open(t)
	for _, detail := range coretest.ExplainQueryPlan(t, d, db.MessageFTSBatchSQLForTest, -2, 1024) {
		require.NotContains(t, detail, "TEMP B-TREE")
	}
	require.NoError(t, d.DropFTS(ctx))
	coretest.InsertSession(t, d, "s", "project")
	// Each row fits separately, but pairing any two exceeds 1 MiB only
	// when both fields of each message and the screenshot are counted.
	_, err := d.Writer().Exec(ctx, `INSERT INTO image_text_cache(id,image_hash,processor,provider,model,revision,text)
 VALUES(-1,'hash','p','','','',printf('%600000s',''));
 INSERT INTO messages(id,session_id,ordinal,role,content,content_length)
 VALUES(1,'s',1,'user',printf('%300000s',''),300000),(2,'s',2,'assistant',printf('%300000s',''),300000)`)
	require.NoError(t, err)
	d.MessageFTSRepairPending.Store(true)
	var ends []int
	d.SetRepairBatchHookForTest(func() {
		if d.MessageFTSRepairPending.Load() {
			var last int
			require.NoError(t, d.Reader().QueryRow(ctx, "SELECT value FROM stats WHERE key=?", "message_fts_build_"+db.SearchCorpusVersion).Scan(&last))
			ends = append(ends, last)
		}
	})
	require.NoError(t, d.RepairMessageFTS(ctx))
	require.Equal(t, []int{-1, 1, 2}, ends)
}
