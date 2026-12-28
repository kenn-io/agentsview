//go:build pgtest

package postgres

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/friction"
	"go.kenn.io/agentsview/internal/storage"
)

func TestCodexPageUpgradeRetiresMissingPostgresHead(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name              string
		pinned            bool
		trashAction       string
		localTrash        bool
		newerPage         bool
		precedingSessions int
		restoreLocal      string
		promptLink        bool
	}{
		{name: "unpinned"},
		{name: "pinned", pinned: true},
		// Migrates the page directly to check that it carries the page's
		// stored prompt links; the push that follows has no migration left.
		{name: "pinned_prompt_link", pinned: true, promptLink: true},
		{name: "newer_page_curation", pinned: true, newerPage: true},
		{name: "restore_page", pinned: true, trashAction: "page"},
		{name: "restore_thread", pinned: true, trashAction: "thread"},
		{name: "purge_thread", pinned: true, trashAction: "purge"},
		{name: "local_trash_restore_page", pinned: true, trashAction: "page", localTrash: true},
		{name: "local_trash_same_batch", pinned: true, trashAction: "page", localTrash: true, precedingSessions: 48},
		{name: "local_trash_cross_batch", pinned: true, trashAction: "page", localTrash: true, precedingSessions: 49},
		{name: "restored_anchor_cross_batch", pinned: true, trashAction: "page", localTrash: true, precedingSessions: 49, restoreLocal: "thread"},
		{name: "restored_page_cross_batch", pinned: true, trashAction: "page", localTrash: true, precedingSessions: 49, restoreLocal: "page"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const thread = "codex:11111111-1111-4111-8111-111111111111"
			const page = thread + "_22222222-2222-4222-8222-222222222222"
			const schema = "agentsview_codex_page_retirement_test"
			ctx := t.Context()
			pgURL := testPGURL(t)
			cleanNamedPGSchema(t, pgURL, schema)
			source := testDB(t)
			sourcePath := source.Path()
			pagePath := filepath.Join(t.TempDir(), "rollout-2026-09-25T12-00-00-"+page[len("codex:"):]+".jsonl")
			sess := db.Session{
				ID: thread, Agent: "codex", Project: "sample", Machine: "machine",
				FilePath: &pagePath, MessageCount: 1, CreatedAt: "2026-09-25T12:00:00Z",
				StartedAt: new("2026-09-25T12:00:00Z"), TotalOutputTokens: 5, HasTotalOutputTokens: true,
			}
			require.NoError(t, source.UpsertSession(ctx, sess))
			// Codex messages have no source UUID. Usage must disappear with the
			// stale transcript, rather than depending on cross-session dedup.
			message := db.Message{
				SessionID: thread, Role: "assistant", Content: "retained page answer",
				Timestamp: "2026-09-25T12:00:00Z", Model: "gpt-5",
				TokenUsage: []byte(`{"input_tokens":10,"output_tokens":5}`), OutputTokens: 5, HasOutputTokens: true,
			}
			require.NoError(t, source.InsertMessages(ctx, []db.Message{message}))
			require.NoError(t, source.SetSessionDataVersion(ctx, thread, 130))
			syncer, err := New(t.Context(), pgURL, schema, source, "machine", true, storage.PusherOptions{})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, syncer.Close()) })
			pushed, err := syncer.Push(ctx, true, nil)
			require.NoError(t, err)
			require.Zero(t, pushed.Errors)
			store := &Store{pg: syncer.pg}
			require.NoError(t, store.RenameSession(ctx, thread, new("remote page title")))
			starred, err := store.StarSession(ctx, thread)
			require.NoError(t, err)
			require.True(t, starred)
			if tc.pinned {
				_, err = store.PinMessage(ctx, thread, 0, new("remote note"))
				require.NoError(t, err)
			}
			filter := usagedb.UsageFilter{From: "2026-09-25", To: "2026-09-25", Timezone: "UTC"}
			before, err := store.GetDailyUsage(ctx, filter)
			require.NoError(t, err)
			require.Equal(t, 10, before.Totals.InputTokens)
			require.Equal(t, 5, before.Totals.OutputTokens)
			if tc.trashAction != "" {
				if tc.localTrash {
					require.NoError(t, source.SoftDeleteSession(ctx, thread))
					_, err = syncer.Push(ctx, true, nil)
					require.NoError(t, err)
				} else {
					require.NoError(t, store.SoftDeleteSession(ctx, thread))
				}
				// Run the actual one-time PostgreSQL upgrade on legacy trash.
				_, err = syncer.pg.ExecContext(ctx, `ALTER TABLE sessions DROP COLUMN trash_includes_codex_pages, DROP COLUMN source_trash_includes_codex_pages;
					ALTER TABLE excluded_sessions DROP COLUMN include_codex_pages`)
				require.NoError(t, err)
				_, err = syncer.pg.ExecContext(ctx, `DELETE FROM sync_metadata WHERE key=$1`, codexThreadScopeMetadataKey)
				require.NoError(t, err)
				require.NoError(t, EnsureSchema(ctx, syncer.pg, schema))
			}
			require.NoError(t, source.Close())
			raw, err := sql.Open("sqlite3", sourcePath)
			require.NoError(t, err)
			_, err = raw.ExecContext(ctx, "PRAGMA user_version=130")
			require.NoError(t, err)
			require.NoError(t, raw.Close())
			rebuilt := testDB(t)
			require.NoError(t, rebuilt.CopyArchiveIdentityFrom(t.Context(), sourcePath))
			require.NoError(t, rebuilt.CopySyncStateFrom(t.Context(), sourcePath))
			// Resync copies trash before parsing; trashed files are not reparsed.
			_, err = rebuilt.CopyTrashedDataFrom(t.Context(), sourcePath)
			require.NoError(t, err)
			sess.ID = page
			sess.ParentSessionID = new(thread)
			sess.RelationshipType = "continuation"
			if !tc.localTrash {
				require.NoError(t, rebuilt.UpsertSession(ctx, sess))
				message.SessionID = page
				require.NoError(t, rebuilt.InsertMessages(ctx, []db.Message{message}))
				if tc.promptLink {
					require.NoError(t, rebuilt.InsertMessages(ctx, []db.Message{{SessionID: page, Ordinal: 1, Role: "user", Content: "Review https://github.com/o/r/pull/7"}}))
				}
				require.NoError(t, rebuilt.SetSessionDataVersion(ctx, page, db.CurrentDataVersion()))
			}
			_, err = rebuilt.CopyOrphanedDataFromExcluding(t.Context(), sourcePath, nil)
			require.NoError(t, err)
			require.NoError(t, rebuilt.CopySessionMetadataFrom(t.Context(), sourcePath))
			localHead, err := rebuilt.GetSessionFull(ctx, thread)
			require.NoError(t, err)
			if tc.localTrash {
				require.NotNil(t, localHead)
				require.Nil(t, localHead.FilePath)
				require.Zero(t, localHead.MessageCount)
				require.Zero(t, localHead.DataVersion)
			} else {
				require.Nil(t, localHead)
			}
			if tc.restoreLocal != "" {
				restoredID := page
				if tc.restoreLocal == "thread" {
					restoredID = thread
				}
				n, err := rebuilt.RestoreSession(ctx, restoredID)
				require.NoError(t, err)
				require.EqualValues(t, 1, n)
				localHead, err = rebuilt.GetSessionFull(ctx, thread)
				require.NoError(t, err)
				require.NotNil(t, localHead)
				require.False(t, localHead.TrashIncludesCodexPages)
				require.Less(t, localHead.DataVersion, db.CurrentDataVersion())
			}
			// Lexical push order puts 48 earlier sessions and the anchor/page in
			// one batch; 49 puts the empty anchor at the end of the first batch.
			for i := range tc.precedingSessions {
				require.NoError(t, rebuilt.UpsertSession(ctx, db.Session{
					ID: fmt.Sprintf("claude:earlier-%03d", i), Agent: "claude", Project: "sample", Machine: "machine",
				}))
			}
			upgraded, err := New(t.Context(), pgURL, schema, rebuilt, "machine", true, storage.PusherOptions{})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, upgraded.Close()) })
			if tc.promptLink {
				upgraded.archiveID, err = rebuilt.GetArchiveID(ctx)
				require.NoError(t, err)
				marker, err := upgraded.pushMarkerID(ctx)
				require.NoError(t, err)
				pageSession, err := rebuilt.GetArtifactExportSession(ctx, page)
				require.NoError(t, err)
				require.NotNil(t, pageSession)
				tx, err := upgraded.pg.BeginTx(ctx, nil)
				require.NoError(t, err)
				t.Cleanup(func() { _ = tx.Rollback() })
				require.NoError(t, upgraded.migrateCodexPages(ctx, tx, []db.Session{*pageSession}, marker, nil))
				require.NoError(t, tx.Commit())
				migrated, err := store.GetSessionFull(ctx, page)
				require.NoError(t, err)
				require.NotNil(t, migrated)
				assert.Equal(t, []db.PRLink{{URL: "https://github.com/o/r/pull/7", Host: "github.com", Repository: "o/r", Number: 7}}, migrated.PRLinks)
			}
			if tc.newerPage {
				// A page already published by an earlier push has its own newer
				// curation. Seed it through the normal session/message writers.
				upgraded.archiveID, err = rebuilt.GetArchiveID(ctx)
				require.NoError(t, err)
				marker, err := upgraded.pushMarkerID(ctx)
				require.NoError(t, err)
				pageSession, err := rebuilt.GetArtifactExportSession(ctx, page)
				require.NoError(t, err)
				require.NotNil(t, pageSession)
				tx, err := upgraded.pg.BeginTx(ctx, nil)
				require.NoError(t, err)
				t.Cleanup(func() { _ = tx.Rollback() })
				require.NoError(t, upgraded.pushSession(ctx, tx, *pageSession, marker, nil))
				_, _, err = upgraded.pushMessages(ctx, tx, page, true, nil, nil)
				require.NoError(t, err)
				require.NoError(t, tx.Commit())
				require.NoError(t, store.RenameSession(ctx, page, new("newer page title")))
				starred, err := store.StarSession(ctx, page)
				require.NoError(t, err)
				require.True(t, starred)
				require.NoError(t, store.UnstarSession(ctx, page))
				_, err = store.PinMessage(ctx, page, 0, new("newer note"))
				require.NoError(t, err)
				require.NoError(t, store.SoftDeleteSession(ctx, page))
			}
			if tc.name == "restore_page" {
				anchor := thread + "-anchor"
				_, err = syncer.pg.ExecContext(ctx, `INSERT INTO sessions(id,project,agent,machine,deleted_at,trash_includes_codex_pages) VALUES($1,'sample','codex','machine',NOW(),true)`, anchor)
				require.NoError(t, err)
				_, err = syncer.pg.ExecContext(ctx, `INSERT INTO commit_links (session_id,sha,branch,subject,repository,message_ordinal,call_index,tool_use_id,committed_at,turn_ordinal,turn_text,project,retained) VALUES ($1,'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa','','','',0,0,'','',0,'prompt','',false)`, anchor)
				require.NoError(t, err)
				tx, err := syncer.pg.BeginTx(ctx, nil)
				require.NoError(t, err)
				require.NoError(t, retireCodexPageThread(ctx, tx, anchor, page, true))
				require.NoError(t, tx.Commit())
				var anchors, links int
				require.NoError(t, syncer.pg.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM sessions WHERE id=$1 AND deleted_at IS NOT NULL AND trash_includes_codex_pages), (SELECT count(*) FROM commit_links WHERE session_id=$1 AND turn_text='prompt')`, anchor).Scan(&anchors, &links))
				assert.Equal(t, 1, anchors)
				assert.Equal(t, 1, links)
			}
			for range 2 {
				var batchEnds []int
				pushed, err = upgraded.Push(ctx, true, func(progress storage.PushProgress) {
					if progress.Phase == "" && progress.SessionsDone > 0 {
						batchEnds = append(batchEnds, progress.SessionsDone)
					}
				})
				require.NoError(t, err)
				require.Zero(t, pushed.Errors)
				switch tc.precedingSessions {
				case 48:
					assert.Equal(t, []int{50}, batchEnds)
				case 49:
					assert.Equal(t, []int{50, 51}, batchEnds)
				}
			}
			visible, err := store.ListSessions(ctx, db.SessionFilter{IDs: []string{thread, page}, IDsExact: true})
			require.NoError(t, err)
			headMessages, err := store.GetMessages(ctx, thread, 0, 10, true)
			require.NoError(t, err)
			assert.Empty(t, headMessages, "the retired thread must not retain the page transcript")
			pageMessages, err := store.GetMessages(ctx, page, 0, 10, true)
			require.NoError(t, err)
			wantMessages := 1
			if tc.promptLink {
				wantMessages = 2
			}
			require.Len(t, pageMessages, wantMessages)
			assert.Equal(t, "retained page answer", pageMessages[0].Content)
			pageRow, err := store.GetSessionFull(ctx, page)
			require.NoError(t, err)
			require.NotNil(t, pageRow)
			wantTitle := "remote page title"
			if tc.newerPage {
				wantTitle = "newer page title"
			}
			require.NotNil(t, pageRow.DisplayName)
			assert.Equal(t, wantTitle, *pageRow.DisplayName)
			// Retirement moves stored curation even when the surviving page is
			// in Trash. A visible-list read cannot distinguish a hidden star
			// from a star that was lost or incorrectly kept on the old anchor.
			var storedStars, storedPageStars int
			require.NoError(t, syncer.pg.QueryRowContext(ctx, `
				SELECT count(*), count(CASE WHEN session_id = $1 THEN 1 END)
				FROM starred_sessions`, page).Scan(&storedStars, &storedPageStars))
			wantStored := 1
			if tc.newerPage {
				wantStored = 0 // The newer explicit unstar wins.
			}
			assert.Equal(t, wantStored, storedStars, "no star remains on the old anchor")
			assert.Equal(t, wantStored, storedPageStars, "the page retains the correct stored curation")

			stars, err := store.ListStarredSessionIDs(ctx)
			require.NoError(t, err)
			if wantStored > 0 && pageRow.DeletedAt == nil {
				assert.Equal(t, []string{page}, stars)
			} else {
				assert.Empty(t, stars, "trashed or unstarred pages are not listed")
			}
			pins, err := store.ListPinnedMessages(ctx, page, "")
			require.NoError(t, err)
			if tc.pinned {
				require.Len(t, pins, 1)
				assert.Equal(t, page, pins[0].SessionID)
				require.NotNil(t, pins[0].Note)
				wantNote := "remote note"
				if tc.newerPage {
					wantNote = "newer note"
				}
				assert.Equal(t, wantNote, *pins[0].Note)
			} else {
				assert.Empty(t, pins)
			}
			if tc.restoreLocal != "" {
				anchor, err := store.GetSessionFull(ctx, thread)
				require.NoError(t, err)
				require.NotNil(t, anchor)
				if tc.restoreLocal == "thread" {
					assert.Nil(t, anchor.DeletedAt)
					assert.NotNil(t, pageRow.DeletedAt)
				} else {
					assert.NotNil(t, anchor.DeletedAt)
					assert.Nil(t, pageRow.DeletedAt)
				}
				return
			}
			if tc.trashAction == "" {
				if tc.newerPage {
					assert.Zero(t, visible.Total, "the existing page must retain its own trash state")
					require.NotNil(t, pageRow.DeletedAt)
					n, err := store.RestoreSession(ctx, page)
					require.NoError(t, err)
					require.EqualValues(t, 1, n)
					_, err = upgraded.Push(ctx, true, nil)
					require.NoError(t, err)
					visible, err = store.ListSessions(ctx, db.SessionFilter{})
					require.NoError(t, err)
				}
				assert.Equal(t, 1, visible.Total, "only the surviving rollout remains visible")
				after, err := store.GetDailyUsage(ctx, filter)
				require.NoError(t, err)
				assert.Equal(t, before.Totals, after.Totals, "the upgrade must not double billed usage")
				return
			}
			assert.Zero(t, visible.Total)
			require.NotNil(t, pageRow.DeletedAt)
			anchor, err := store.GetSessionFull(ctx, thread)
			require.NoError(t, err)
			require.NotNil(t, anchor)
			assert.Zero(t, anchor.MessageCount)
			assert.Zero(t, anchor.TotalOutputTokens)
			require.NotNil(t, anchor.DeletedAt)
			if tc.trashAction == "purge" {
				n, err := store.DeleteSessionIfTrashed(ctx, thread)
				require.NoError(t, err)
				assert.EqualValues(t, 2, n)
			} else {
				restoredID := page
				if tc.trashAction == "thread" {
					restoredID = thread
				}
				n, err := store.RestoreSession(ctx, restoredID)
				require.NoError(t, err)
				assert.EqualValues(t, 1, n)
				stars, err := store.ListStarredSessionIDs(ctx)
				require.NoError(t, err)
				if restoredID == page {
					assert.Equal(t, []string{page}, stars, "restoring the page shows its retained star")
				} else {
					assert.Empty(t, stars, "restoring only the anchor does not show the trashed page's star")
				}
			}
			returning := thread + "_33333333-3333-4333-8333-333333333333"
			err = rebuilt.UpsertSession(ctx, db.Session{ID: returning, Agent: "codex", Project: "sample", Machine: "machine"})
			if tc.localTrash {
				require.ErrorIs(t, err, db.ErrSessionTrashed)
			} else {
				require.NoError(t, err)
			}
			pushed, err = upgraded.Push(ctx, true, nil)
			require.NoError(t, err)
			require.Zero(t, pushed.Errors)
			returned, err := store.GetSessionFull(ctx, returning)
			require.NoError(t, err)
			if tc.localTrash {
				assert.Nil(t, returned, "the source still blocks imports covered by its own trash scope")
			} else if tc.trashAction == "purge" {
				assert.Nil(t, returned, "purging the empty anchor must exclude returning pages")
			} else {
				require.NotNil(t, returned)
				assert.Nil(t, returned.DeletedAt, "restoring a member must end inherited trash")
			}
			after, err := store.GetDailyUsage(ctx, filter)
			require.NoError(t, err)
			if tc.trashAction == "page" {
				assert.Equal(t, before.Totals, after.Totals, "restoring the page must count the saved usage once")
			} else {
				assert.Zero(t, after.Totals.InputTokens)
				assert.Zero(t, after.Totals.OutputTokens)
			}
		})
	}
}

// An archive can split a legacy Codex thread in place, so the next push is
// incremental. That push publishes the page row inside the migration, and
// the later friction comparison then sees current metadata. The migration
// must also carry the findings that metadata describes.
func TestCodexPageUpgradeIncrementalPushCopiesFriction(t *testing.T) {
	t.Parallel()
	const threadUUID = "11111111-1111-4111-8111-111111111111"
	const thread = "codex:" + threadUUID
	const page = thread + "_22222222-2222-4222-8222-222222222222"
	const schema = pgPushTestSchema
	ctx := t.Context()
	pgURL := testPGSchemaURL(t, schema)
	local := testDB(t)
	pagePath := filepath.Join(t.TempDir(), "rollout-2026-09-25T12-00-00-"+page[len("codex:"):]+".jsonl")
	headPath := filepath.Join(t.TempDir(), "rollout-2026-09-25T11-00-00-"+threadUUID+".jsonl")
	require.NoError(t, local.UpsertSession(ctx, db.Session{
		ID: thread, Agent: "codex", Project: "sample", Machine: "machine",
		FilePath: &pagePath, MessageCount: 1, CreatedAt: "2026-09-25T12:00:00Z",
	}))
	require.NoError(t, local.InsertMessages(ctx, []db.Message{{
		SessionID: thread, Role: "assistant", Content: "answer saved only on page", SourceUUID: "page-answer",
	}}))
	require.NoError(t, local.SetSessionDataVersion(ctx, thread, 130))
	syncer, err := New(t.Context(), pgURL, schema, local, "machine", true, storage.PusherOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, syncer.Close()) })
	pushed, err := syncer.Push(ctx, true, nil)
	require.NoError(t, err)
	require.Zero(t, pushed.Errors)
	// A remote pin makes the push publish the page before replacing the thread.
	store := &Store{pg: syncer.pg}
	_, err = store.PinMessage(ctx, thread, 0, new("saved remotely"))
	require.NoError(t, err)

	for _, row := range []struct{ id, path, content, uuid string }{
		{thread, headPath, "original answer", "head-answer"},
		{page, pagePath, "answer saved only on page", "page-answer"},
	} {
		require.NoError(t, local.UpsertSession(ctx, db.Session{
			ID: row.id, Agent: "codex", Project: "sample", Machine: "machine",
			FilePath: new(row.path), MessageCount: 1, CreatedAt: "2026-09-25T12:00:00Z",
		}))
		require.NoError(t, local.ReplaceSessionMessages(ctx, row.id, []db.Message{{
			SessionID: row.id, Role: "assistant", Content: row.content, SourceUUID: row.uuid,
		}}))
		require.NoError(t, local.SetSessionDataVersion(ctx, row.id, db.CurrentDataVersion()))
	}
	findings := []db.FrictionFinding{{
		Kind: "deferral", Detector: "deferral", Label: "come back later",
		Title: "[friction/deferral] " + page + ": come back later", Fingerprint: "fl1:page", Seq: 0,
	}}
	require.NoError(t, local.UpdateSessionSignals(ctx, page, db.SessionSignalUpdate{
		Friction: &db.SessionFrictionUpdate{
			Findings: findings, RulesVersion: friction.RulesVersion,
			Hash: db.FrictionHash(findings, friction.RulesVersion),
		},
	}))

	pushed, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Zero(t, pushed.Errors)
	got := pgFrictionFindings(t, syncer, page)
	require.Len(t, got, 1)
	assert.Equal(t, "come back later", got[0].Label)
}

// A rebuild can turn a legacy Codex thread into a page in another project. A
// full push that filters that project out must not delete a thread row that
// holds the only copy of its pins, star, and title. A thread with no curation
// has nothing to lose, so the push deletes it and succeeds.
func TestFilteredFullPushKeepsCuratedCodexThreadWhosePageIsExcluded(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"curated", "uncurated", "pinned during push"} {
		t.Run(mode, func(t *testing.T) {
			curated := mode == "curated"
			const thread = "codex:11111111-1111-4111-8111-111111111111"
			const page = thread + "_22222222-2222-4222-8222-222222222222"
			const schema = pgPushTestSchema
			ctx := t.Context()
			pgURL := testPGSchemaURL(t, schema)
			if !takeFreshSchemaCopy(t, pgURL, schema) {
				cleanNamedPGSchema(t, pgURL, schema)
			}
			source := testDB(t)
			sourcePath := source.Path()
			pagePath := filepath.Join(t.TempDir(), "rollout-2026-09-25T12-00-00-"+page[len("codex:"):]+".jsonl")
			sess := db.Session{
				ID: thread, Agent: "codex", Project: "sample", Machine: "machine",
				FilePath: &pagePath, MessageCount: 1, CreatedAt: "2026-09-25T12:00:00Z",
			}
			require.NoError(t, source.UpsertSession(ctx, sess))
			message := db.Message{
				SessionID: thread, Role: "assistant", Content: "retained page answer",
				Timestamp: "2026-09-25T12:00:00Z",
			}
			require.NoError(t, source.InsertMessages(ctx, []db.Message{message}))
			require.NoError(t, source.SetSessionDataVersion(ctx, thread, 130))
			projects := storage.PusherOptions{Projects: []string{"sample"}}
			syncer, err := New(t.Context(), pgURL, schema, source, "machine", true, projects)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, syncer.Close()) })
			pushed, err := syncer.Push(ctx, true, nil)
			require.NoError(t, err)
			require.Zero(t, pushed.Errors)
			store := &Store{pg: syncer.pg}
			if curated {
				require.NoError(t, store.RenameSession(ctx, thread, new("remote page title")))
				starred, err := store.StarSession(ctx, thread)
				require.NoError(t, err)
				require.True(t, starred)
				_, err = store.PinMessage(ctx, thread, 0, new("remote note"))
				require.NoError(t, err)
			}

			require.NoError(t, source.Close())
			raw, err := sql.Open("sqlite3", sourcePath)
			require.NoError(t, err)
			_, err = raw.ExecContext(ctx, "PRAGMA user_version=130")
			require.NoError(t, err)
			require.NoError(t, raw.Close())
			rebuilt := testDB(t)
			require.NoError(t, rebuilt.CopyArchiveIdentityFrom(t.Context(), sourcePath))
			require.NoError(t, rebuilt.CopySyncStateFrom(t.Context(), sourcePath))
			sess.ID = page
			sess.Project = "other"
			sess.ParentSessionID = new(thread)
			sess.RelationshipType = "continuation"
			require.NoError(t, rebuilt.UpsertSession(ctx, sess))
			message.SessionID = page
			require.NoError(t, rebuilt.InsertMessages(ctx, []db.Message{message}))
			require.NoError(t, rebuilt.SetSessionDataVersion(ctx, page, db.CurrentDataVersion()))

			upgraded, err := New(t.Context(), pgURL, schema, rebuilt, "machine", true, projects)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, upgraded.Close()) })
			if mode == "pinned during push" {
				// A pin that commits while the push runs must reach the
				// curation check, or the push deletes it with the thread.
				pin, err := syncer.pg.BeginTx(ctx, nil)
				require.NoError(t, err)
				t.Cleanup(func() { _ = pin.Rollback() })
				require.NoError(t, lockPinnedMessagesSession(ctx, pin, thread))
				_, err = pinMessageTx(ctx, pin, thread, 0, new("remote note"))
				require.NoError(t, err)
				pushed := make(chan error, 1)
				go func() {
					_, err := upgraded.Push(ctx, true, nil)
					pushed <- err
				}()
				require.Eventually(t, func() bool {
					var waiting bool
					require.NoError(t, syncer.pg.QueryRowContext(ctx, `
						SELECT EXISTS (SELECT 1 FROM pg_stat_activity
						WHERE datname = current_database() AND pid <> pg_backend_pid()
							AND wait_event_type = 'Lock')`).Scan(&waiting))
					return waiting
				}, 30*time.Second, 10*time.Millisecond, "the push never waited for the pin's row lock")
				require.NoError(t, pin.Commit())
				err = <-pushed
				require.ErrorContains(t, err,
					`push stopped: Codex thread `+thread+` has pins or other edits that must move to its page in project "other"`)
				pins, err := store.ListPinnedMessages(ctx, thread, "")
				require.NoError(t, err)
				assert.Len(t, pins, 1, "the push deleted a pin added while it ran")
				return
			}
			_, err = upgraded.Push(ctx, true, nil)
			row, getErr := store.GetSessionFull(ctx, thread)
			require.NoError(t, getErr)
			if !curated {
				require.NoError(t, err)
				assert.Nil(t, row, "the push kept a thread row with nothing to preserve")
				return
			}
			require.ErrorContains(t, err,
				`push stopped: Codex thread `+thread+` has pins or other edits that must move to its page in project "other"`)
			require.NotNil(t, row, "the push deleted the thread row")
			require.NotNil(t, row.DisplayName)
			assert.Equal(t, "remote page title", *row.DisplayName)
			pins, err := store.ListPinnedMessages(ctx, thread, "")
			require.NoError(t, err)
			assert.Len(t, pins, 1)
		})
	}
}

// Restoring a legacy Codex thread remotely stamps it with a current data
// version, so page migration no longer recognizes it. A push after an archive
// rebuild must keep the thread and its curation rather than delete it, also when
// it excludes the project the thread was in. Only when it excludes the page too
// does the conversation go.
func TestPushKeepsRemotelyRestoredCodexThread(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, pageProject string
		full              bool
		trashed           bool // the thread was in the trash here before the rebuild
		exclude           []string
		pins              int
	}{
		{"full push", "sample", true, false, nil, 1},
		{"thread project excluded", "other", false, false, []string{"sample"}, 1},
		{"full push with thread project excluded", "other", true, false, []string{"sample"}, 1},
		{"trashed thread project excluded", "other", false, true, []string{"sample"}, 1},
		{"thread and page projects excluded", "other", false, false, []string{"sample", "other"}, 0},
		{"trashed thread and page projects excluded", "other", false, true, []string{"sample", "other"}, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			const thread = "codex:11111111-1111-4111-8111-111111111111"
			const page = thread + "_22222222-2222-4222-8222-222222222222"
			const schema = pgPushTestSchema
			ctx := t.Context()
			pgURL := testPGSchemaURL(t, schema)
			if !takeFreshSchemaCopy(t, pgURL, schema) {
				cleanNamedPGSchema(t, pgURL, schema)
			}
			source := testDB(t)
			sourcePath := source.Path()
			pagePath := filepath.Join(t.TempDir(), "rollout-2026-09-25T12-00-00-"+page[len("codex:"):]+".jsonl")
			sess := db.Session{
				ID: thread, Agent: "codex", Project: "sample", Machine: "machine",
				FilePath: &pagePath, MessageCount: 1, CreatedAt: "2026-09-25T12:00:00Z",
			}
			require.NoError(t, source.UpsertSession(ctx, sess))
			message := db.Message{
				SessionID: thread, Role: "assistant", Content: "retained page answer",
				Timestamp: "2026-09-25T12:00:00Z",
			}
			require.NoError(t, source.InsertMessages(ctx, []db.Message{message}))
			require.NoError(t, source.SetSessionDataVersion(ctx, thread, 130))
			syncer, err := New(t.Context(), pgURL, schema, source, "machine", true, storage.PusherOptions{})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, syncer.Close()) })
			pushed, err := syncer.Push(ctx, true, nil)
			require.NoError(t, err)
			require.Zero(t, pushed.Errors)
			store := &Store{pg: syncer.pg}
			_, err = store.PinMessage(ctx, thread, 0, new("remote note"))
			require.NoError(t, err)
			if tt.trashed {
				require.NoError(t, source.SoftDeleteSession(ctx, thread))
				_, err = syncer.Push(ctx, false, nil)
				require.NoError(t, err)
			} else {
				require.NoError(t, store.SoftDeleteSession(ctx, thread))
			}
			_, err = store.RestoreSession(ctx, thread)
			require.NoError(t, err)

			require.NoError(t, source.Close())
			raw, err := sql.Open("sqlite3", sourcePath)
			require.NoError(t, err)
			_, err = raw.ExecContext(ctx, "PRAGMA user_version=130")
			require.NoError(t, err)
			require.NoError(t, raw.Close())
			rebuilt := testDB(t)
			require.NoError(t, rebuilt.CopyArchiveIdentityFrom(t.Context(), sourcePath))
			require.NoError(t, rebuilt.CopySyncStateFrom(t.Context(), sourcePath))
			if tt.trashed {
				_, err = rebuilt.CopyTrashedDataFrom(ctx, sourcePath)
				require.NoError(t, err)
				// The rebuild gave the page a row of its own and left the thread
				// an empty one.
				restored, err := rebuilt.RestoreSession(ctx, page)
				require.NoError(t, err)
				require.EqualValues(t, 1, restored)
			}
			sess.ID = page
			sess.Project = tt.pageProject
			sess.ParentSessionID = new(thread)
			sess.RelationshipType = "continuation"
			require.NoError(t, rebuilt.UpsertSession(ctx, sess))
			message.SessionID = page
			require.NoError(t, rebuilt.ReplaceSessionMessages(ctx, page, []db.Message{message}))
			require.NoError(t, rebuilt.SetSessionDataVersion(ctx, page, db.CurrentDataVersion()))

			upgraded, err := New(t.Context(), pgURL, schema, rebuilt, "machine", true, storage.PusherOptions{ExcludeProjects: tt.exclude})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, upgraded.Close()) })
			_, err = upgraded.Push(ctx, tt.full, nil)
			require.NoError(t, err)

			pins, err := store.ListPinnedMessages(ctx, thread, "")
			require.NoError(t, err)
			pagePins, err := store.ListPinnedMessages(ctx, page, "")
			require.NoError(t, err)
			assert.Len(t, append(pins, pagePins...), tt.pins)
		})
	}
}
