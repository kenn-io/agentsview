//go:build pgtest

package postgres

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/storage"
)

func TestCodexPageUpgradePreservesPostgresPins(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, prefix, agent string
		wantPushError       bool
		wantSessionErrors   bool
	}{
		{name: "full_push", prefix: "codex:", agent: "codex"},
		{name: "head_first", prefix: "host~traex:", agent: "traex"},
		{name: "page_first", prefix: "augure-code:", agent: "augure-code"},
		{name: "page_only", prefix: "codex:", agent: "codex"},
		{name: "other_owner", prefix: "codex:", agent: "codex"},
		{name: "changed_page", prefix: "codex:", agent: "codex"},
		{name: "filtered_page", prefix: "codex:", agent: "codex", wantPushError: true},
		{name: "filtered_head", prefix: "codex:", agent: "codex"},
		{name: "excluded_head", prefix: "codex:", agent: "codex"},
		{name: "filtered_head_excluded_page", prefix: "codex:", agent: "codex", wantPushError: true},
		{name: "excluded_page", prefix: "codex:", agent: "codex", wantPushError: true},
		{name: "foreign_page", prefix: "codex:", agent: "codex", wantSessionErrors: true},
		{name: "missing_page", prefix: "codex:", agent: "codex", wantPushError: true},
		{name: "missing_unpinned_page", prefix: "codex:", agent: "codex"},
		{name: "filtered_unpinned_page", prefix: "codex:", agent: "codex"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const threadUUID = "11111111-1111-4111-8111-111111111111"
			thread := tc.prefix + threadUUID
			page := thread + "_22222222-2222-4222-8222-222222222222"
			const schema = pgPushTestSchema
			ctx := t.Context()
			pgURL := testPGSchemaURL(t, schema)
			if !takeFreshSchemaCopy(t, pgURL, schema) {
				cleanNamedPGSchema(t, pgURL, schema)
			}
			source := testDB(t)
			sourcePath := source.Path()
			pagePath := filepath.Join(t.TempDir(), "rollout-2026-09-25T12-00-00-"+threadUUID+"_22222222-2222-4222-8222-222222222222.jsonl")
			headPath := filepath.Join(t.TempDir(), "rollout-2026-09-25T11-00-00-"+threadUUID+".jsonl")
			require.NoError(t, source.UpsertSession(ctx, db.Session{
				ID: thread, Agent: tc.agent, Project: "sample", Machine: "machine",
				FilePath: &pagePath, MessageCount: 1, CreatedAt: "2026-09-25T12:00:00Z",
			}))
			require.NoError(t, source.InsertMessages(ctx, []db.Message{{
				SessionID: thread, Role: "assistant", Content: "answer saved only on page", SourceUUID: "page-answer",
			}}))
			require.NoError(t, source.SetSessionDataVersion(ctx, thread, 130))
			syncer, err := New(t.Context(), pgURL, schema, source, "machine", true, storage.PusherOptions{})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, syncer.Close()) })
			result, err := syncer.Push(ctx, true, nil)
			require.NoError(t, err)
			require.Zero(t, result.Errors)
			store := &Store{pg: syncer.pg}
			pinID, err := store.PinMessage(ctx, thread, 0, new("saved remotely"))
			require.NoError(t, err)
			require.NotZero(t, pinID)
			before, err := store.ListPinnedMessages(ctx, thread, "")
			require.NoError(t, err)
			require.Len(t, before, 1)
			if tc.name == "page_only" || tc.name == "other_owner" {
				_, err = syncer.pg.ExecContext(ctx, `INSERT INTO commit_links (session_id,sha,branch,subject,repository,message_ordinal,call_index,tool_use_id,committed_at,turn_ordinal,turn_text,project,retained) VALUES ($1,'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa','','','',0,-1,'','',0,'prompt','',false),($1,'bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb','','','',-1,-1,'','',NULL,'','',true)`, thread)
				require.NoError(t, err)
			}
			if tc.name == "missing_unpinned_page" || tc.name == "filtered_unpinned_page" {
				require.NoError(t, store.UnpinMessage(ctx, thread, before[0].MessageID))
			}
			if tc.name == "other_owner" {
				_, err = syncer.pg.ExecContext(ctx, `UPDATE sessions SET owner_marker='another-archive' WHERE id=$1`, thread)
				require.NoError(t, err)
			}
			require.NoError(t, source.Close())
			raw, err := sql.Open("sqlite3", sourcePath)
			require.NoError(t, err)
			_, err = raw.ExecContext(ctx, "PRAGMA user_version = 130")
			require.NoError(t, err)
			require.NoError(t, raw.Close())

			rebuilt := testDB(t)
			require.NoError(t, rebuilt.CopyArchiveIdentityFrom(t.Context(), sourcePath))
			require.NoError(t, rebuilt.CopySyncStateFrom(t.Context(), sourcePath))
			for _, row := range []struct{ id, path, content, uuid string }{
				{thread, headPath, "original answer", "head-answer"},
				{page, pagePath, "answer saved only on page", "page-answer"},
			} {
				if tc.name == "page_only" && row.id == thread {
					continue
				}
				if tc.name == "changed_page" && row.id == page {
					row.content, row.uuid = "unrelated replacement", "replacement-answer"
				}
				require.NoError(t, rebuilt.UpsertSession(ctx, db.Session{
					ID: row.id, Agent: tc.agent, Project: "sample", Machine: "machine",
					FilePath: new(row.path), MessageCount: 1, CreatedAt: "2026-09-25T12:00:00Z",
				}))
				require.NoError(t, rebuilt.InsertMessages(ctx, []db.Message{{
					SessionID: row.id, Role: "assistant", Content: row.content, SourceUUID: row.uuid,
				}}))
				require.NoError(t, rebuilt.SetSessionDataVersion(ctx, row.id, db.CurrentDataVersion()))
			}
			_, err = rebuilt.CopyOrphanedDataFromExcluding(t.Context(), sourcePath, nil)
			require.NoError(t, err)
			require.NoError(t, rebuilt.CopySessionMetadataFrom(t.Context(), sourcePath))
			opts := storage.PusherOptions{}
			blocked := false
			switch tc.name {
			case "filtered_head", "excluded_head", "filtered_head_excluded_page":
				_, err = rebuilt.AssignSessionProject(ctx, thread, "head_project")
				require.NoError(t, err)
				if tc.name == "excluded_head" {
					opts.ExcludeProjects = []string{"head_project"}
				} else {
					opts.Projects = []string{"sample"}
				}
				if tc.name == "filtered_head_excluded_page" {
					_, err = syncer.pg.ExecContext(ctx, `INSERT INTO excluded_sessions(id) VALUES($1)`, page)
					require.NoError(t, err)
					blocked = true
				}
			case "filtered_page", "filtered_unpinned_page":
				_, err = rebuilt.AssignSessionProject(ctx, page, "page_project")
				require.NoError(t, err)
				opts.ExcludeProjects = []string{"page_project"}
				blocked = true
			case "excluded_page":
				_, err = syncer.pg.ExecContext(ctx, `INSERT INTO excluded_sessions(id) VALUES($1)`, page)
				require.NoError(t, err)
				blocked = true
			case "foreign_page":
				_, err = syncer.pg.ExecContext(ctx, `INSERT INTO sessions(id, project, agent, machine, owner_marker) VALUES($1,'sample','codex','another-machine','another-owner')`, page)
				require.NoError(t, err)
				blocked = true
			case "missing_page", "missing_unpinned_page":
				require.NoError(t, rebuilt.DeleteSession(ctx, page))
				blocked = true
			}
			if tc.name == "missing_unpinned_page" || tc.name == "filtered_unpinned_page" {
				blocked = false
			}
			upgraded, err := New(t.Context(), pgURL, schema, rebuilt, "machine", true, opts)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, upgraded.Close()) })
			if tc.name == "head_first" || tc.name == "page_first" {
				// Drive separate real transactions to exercise both batch orders.
				upgraded.archiveID, err = rebuilt.GetArchiveID(ctx)
				require.NoError(t, err)
				upgraded.databaseGeneration, err = rebuilt.GetDatabaseID(ctx)
				require.NoError(t, err)
				marker, err := upgraded.pushMarkerID(ctx)
				require.NoError(t, err)
				order := []string{thread, page}
				if tc.name == "page_first" {
					order = []string{page, thread}
				}
				var pushed []db.Session
				for _, id := range order {
					sess, err := rebuilt.GetSessionFull(ctx, id)
					require.NoError(t, err)
					require.NotNil(t, sess)
					result, err := upgraded.pushBatch(ctx, []db.Session{*sess}, true, marker, nil, nil, nil, &pushed)
					require.NoError(t, err)
					require.True(t, result.ok)
				}
			}
			result, err = upgraded.Push(ctx, true, nil)
			if blocked {
				if tc.wantPushError {
					require.Error(t, err)
				} else {
					require.NoError(t, err)
				}
				if tc.wantSessionErrors {
					require.Positive(t, result.Errors)
				} else {
					require.Zero(t, result.Errors)
				}
				retained, err := store.ListPinnedMessages(ctx, "", "")
				require.NoError(t, err)
				require.Len(t, retained, 1)
				assert.Equal(t, thread, retained[0].SessionID)
				require.NotNil(t, retained[0].Note)
				assert.Equal(t, "saved remotely", *retained[0].Note)
				require.NotNil(t, retained[0].Content)
				assert.Equal(t, "answer saved only on page", *retained[0].Content)
				return
			}
			require.NoError(t, err)
			require.Zero(t, result.Errors)
			if tc.name == "page_only" || tc.name == "other_owner" {
				var live, retained int
				require.NoError(t, syncer.pg.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE NOT retained), count(*) FILTER (WHERE retained) FROM commit_links WHERE session_id=$1`, thread).Scan(&live, &retained))
				assert.Equal(t, map[string]int{"page_only": 0, "other_owner": 1}[tc.name], live)
				assert.Equal(t, 1, retained)

			}
			if tc.name == "filtered_head" || tc.name == "excluded_head" {
				head, err := store.GetSessionFull(ctx, thread)
				require.NoError(t, err)
				assert.Nil(t, head, "the original rollout's project is outside the push scope")
				result, err = upgraded.Push(ctx, false, nil)
				require.NoError(t, err)
				require.Zero(t, result.Errors)
			}
			if tc.name == "missing_unpinned_page" || tc.name == "filtered_unpinned_page" {
				messages, err := store.GetMessages(ctx, thread, 0, 10, true)
				require.NoError(t, err)
				require.Len(t, messages, 1)
				assert.Equal(t, "original answer", messages[0].Content)
				return
			}
			pageMessages, err := store.GetMessages(ctx, page, 0, 10, true)
			require.NoError(t, err)
			require.Len(t, pageMessages, 1)
			after, err := store.ListPinnedMessages(ctx, "", "")
			require.NoError(t, err)
			if tc.name == "changed_page" {
				assert.Empty(t, after, "a removed message must not pin an unrelated replacement")
				return
			}
			require.Len(t, after, 1, "the remote-only pin must survive the page split and a later full push")
			wantSession := page
			if tc.name == "other_owner" {
				wantSession = thread
			}
			assert.Equal(t, wantSession, after[0].SessionID)
			assert.Equal(t, pinID, after[0].ID)
			assert.Equal(t, before[0].CreatedAt, after[0].CreatedAt)
			require.NotNil(t, after[0].Note)
			assert.Equal(t, "saved remotely", *after[0].Note)
			require.NotNil(t, after[0].Content)
			assert.Equal(t, "answer saved only on page", *after[0].Content)
		})
	}
}
