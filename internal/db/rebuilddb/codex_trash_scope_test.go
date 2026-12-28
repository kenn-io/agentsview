package rebuilddb

import (
	"testing"

	"go.kenn.io/agentsview/internal/db/projectdb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

const (
	legacyTrashThread      = "codex:11111111-1111-4111-8111-111111111111"
	legacyTrashPage        = legacyTrashThread + "_22222222-2222-4222-8222-222222222222"
	legacyTrashSibling     = legacyTrashThread + "_33333333-3333-4333-8333-333333333333"
	legacyTrashMissingPage = legacyTrashThread + "_44444444-4444-4444-8444-444444444444"
)

// Reproduce the rebuild order: preserve old trash, parse available pages, then
// apply the user's metadata. The absent page has never had its own archive row.
func upgradedCodexTrash(t *testing.T) *Rebuild {
	t.Helper()
	ctx := t.Context()
	source := testDB(t)
	coretest.InsertSession(t, source.DB, legacyTrashThread, "sample", func(s *db.Session) { s.Agent = "codex" })
	require.NoError(t, source.SoftDeleteSession(ctx, legacyTrashThread))
	_, err := source.Writer().Exec(ctx, "PRAGMA user_version = 130")
	require.NoError(t, err)
	path := source.Path()
	require.NoError(t, source.Close())

	d := testDB(t)
	require.NoError(t, projectdb.New(d.DB).CopyArchiveIdentityFrom(t.Context(), path))
	_, err = d.CopyTrashedDataFrom(t.Context(), path)
	require.NoError(t, err)
	for _, id := range []string{legacyTrashPage, legacyTrashSibling} {
		coretest.InsertSession(t, d.DB, id, "sample", func(s *db.Session) { s.Agent = "codex" })
		coretest.InsertMessages(t, d.DB, db.Message{SessionID: id, Role: "user", Content: "Saved page"})
	}
	require.NoError(t, d.CopySessionMetadataFrom(t.Context(), path))
	return d
}

func TestFindPruneCandidatesLegacyCodexTrash(t *testing.T) {
	t.Parallel()
	d := upgradedCodexTrash(t)
	ctx := t.Context()
	_, err := d.Writer().Exec(ctx, `UPDATE sessions SET ended_at =
		CASE WHEN id = ? THEN '2025-02-01' ELSE '2024-01-01' END`, legacyTrashPage)
	require.NoError(t, err)

	candidates, err := d.FindPruneCandidates(ctx, db.PruneFilter{Agent: "codex", Before: "2025-01-01"})
	require.NoError(t, err)
	ids := coretest.CollectIDs(candidates)
	assert.ElementsMatch(t, []string{legacyTrashSibling}, ids, "a kept page must protect its thread anchor")
}

func TestLegacyCodexTrashBlocksAbsentPageWrites(t *testing.T) {
	t.Parallel()
	d := upgradedCodexTrash(t)
	ctx := t.Context()
	page := db.Session{ID: legacyTrashMissingPage, Agent: "codex", Project: "sample", Machine: "local"}
	assert.True(t, d.IsSessionTrashed(ctx, page.ID))
	require.ErrorIs(t, d.UpsertSession(ctx, page), db.ErrSessionTrashed)
	require.ErrorIs(t, d.InsertSessionIfAbsent(ctx, page), db.ErrSessionTrashed)
	conn, err := d.Writer().Conn(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	require.ErrorIs(t, db.ValidateRecallImportPlaceholderSessionStateWithQueryer(ctx, conn, page.ID), db.ErrSessionTrashed)
	require.NoError(t, conn.Close())

	page.ID = "host_b~" + page.ID
	require.NoError(t, d.UpsertSession(ctx, page), "another source's same thread is independent")
}

func TestRestoreLegacyCodexTrashEndsThreadScope(t *testing.T) {
	for _, restoreID := range []string{legacyTrashThread, legacyTrashPage} {
		t.Run(restoreID, func(t *testing.T) {
			d := upgradedCodexTrash(t)
			ctx := t.Context()
			n, err := d.RestoreSession(ctx, restoreID)
			require.NoError(t, err)
			require.EqualValues(t, 1, n)
			assert.True(t, d.IsSessionTrashed(ctx, legacyTrashSibling), "other saved trash stays hidden")
			assert.False(t, d.IsSessionTrashed(ctx, legacyTrashMissingPage), "restore ends inherited scope")
			require.NoError(t, d.UpsertSession(ctx, db.Session{ID: restoreID, Agent: "codex", Project: "sample", Machine: "local"}))
			_, err = d.EmptyTrash(ctx)
			require.NoError(t, err)
			assert.False(t, d.IsSessionExcluded(ctx, restoreID), "emptying remaining trash must preserve the restored file")
			assert.False(t, d.IsSessionExcluded(ctx, legacyTrashMissingPage))

			path := d.Path()
			require.NoError(t, d.Close())
			rebuilt := testDB(t)
			require.NoError(t, projectdb.New(rebuilt.DB).CopyArchiveIdentityFrom(t.Context(), path))
			require.NoError(t, rebuilt.CopyExcludedSessionsFrom(t.Context(), path))
			_, err = rebuilt.CopyTrashedDataFrom(t.Context(), path)
			require.NoError(t, err)
			_, err = rebuilt.CopyOrphanedDataFrom(t.Context(), path)
			require.NoError(t, err)
			require.NoError(t, rebuilt.CopySessionMetadataFrom(t.Context(), path))
			restored, err := rebuilt.GetSession(ctx, restoreID)
			require.NoError(t, err)
			require.NotNil(t, restored)
			require.NoError(t, rebuilt.UpsertSession(ctx, db.Session{ID: legacyTrashMissingPage, Agent: "codex", Project: "sample", Machine: "local"}))
		})
	}
}

func TestPurgeLegacyCodexTrashRetainsThreadExclusion(t *testing.T) {
	for _, method := range []string{"delete", "delete_trashed", "delete_many", "empty_trash"} {
		t.Run(method, func(t *testing.T) {
			d := upgradedCodexTrash(t)
			ctx := t.Context()
			coretest.InsertSession(t, d.DB, "unrelated", "sample")
			for _, id := range []string{"launched", "spawned"} {
				coretest.InsertSession(t, d.DB, id, "sample")
				if id == "spawned" {
					coretest.InsertMessages(t, d.DB, db.Message{
						SessionID: legacyTrashPage, Ordinal: 1, Role: "assistant", Content: "spawn", HasToolUse: true,
						ToolCalls: []db.ToolCall{{ToolName: "Agent", Category: "Task", SubagentSessionID: id}},
					})
					require.NoError(t, d.LinkSubagentSessions())
				}
				link, err := d.SetSessionExternalParent(ctx, id, legacyTrashPage)
				require.NoError(t, err)
				require.Equal(t, id == "launched", link.Applied)
				worker, err := d.GetSession(ctx, id)
				require.NoError(t, err)
				require.NotNil(t, worker.ParentSessionID)
				require.Equal(t, legacyTrashPage, *worker.ParentSessionID)
				require.Equal(t, "subagent", worker.RelationshipType)
				_, err = d.Writer().ExecContext(ctx, "UPDATE sessions SET sync_marker='2000-01-01T00:00:00.000Z' WHERE id=?", id)
				require.NoError(t, err)
			}
			switch method {
			case "delete":
				require.NoError(t, d.DeleteSession(ctx, legacyTrashThread))
			case "delete_trashed":
				n, err := d.DeleteSessionIfTrashed(ctx, legacyTrashThread)
				require.NoError(t, err)
				require.EqualValues(t, 3, n)
			case "delete_many":
				n, err := d.DeleteSessions(ctx, []string{legacyTrashThread, "absent"})
				require.NoError(t, err)
				require.Equal(t, 3, n)
			case "empty_trash":
				n, err := d.EmptyTrash(ctx)
				require.NoError(t, err)
				require.Equal(t, 3, n)
			}
			for _, id := range []string{legacyTrashThread, legacyTrashPage, legacyTrashSibling} {
				session, err := d.GetSessionFull(ctx, id)
				require.NoError(t, err)
				assert.Nil(t, session, "covered trash cannot remain restorable")
			}
			for _, id := range []string{"launched", "spawned"} {
				session, err := d.GetSession(ctx, id)
				require.NoError(t, err)
				require.NotNil(t, session)
				assert.Nil(t, session.ParentSessionID)
				assert.Empty(t, session.RelationshipType)
				var marker string
				require.NoError(t, d.Reader().QueryRowContext(ctx, "SELECT sync_marker FROM sessions WHERE id=?", id).Scan(&marker))
				assert.Greater(t, marker, "2000-01-01T00:00:00.000Z")
				link, err := d.GetSessionExternalParent(ctx, id)
				require.NoError(t, err)
				assert.Equal(t, legacyTrashPage, link.ParentSessionID)
				assert.False(t, link.Applied)
			}
			unrelated, err := d.GetSession(ctx, "unrelated")
			require.NoError(t, err)
			require.NotNil(t, unrelated)
			assert.True(t, d.IsSessionExcluded(ctx, legacyTrashMissingPage))
			assert.False(t, d.IsSessionExcluded(ctx, "absent"))

			path := d.Path()
			require.NoError(t, d.Close())
			rebuilt := testDB(t)
			require.NoError(t, rebuilt.CopyExcludedSessionsFrom(t.Context(), path))
			require.ErrorIs(t, rebuilt.UpsertSession(ctx, db.Session{ID: legacyTrashMissingPage, Agent: "codex", Project: "sample", Machine: "local"}), db.ErrSessionExcluded)
		})
	}
}

func TestPurgeLegacyCodexTrashPageKeepsSiblingScope(t *testing.T) {
	t.Parallel()
	d := upgradedCodexTrash(t)
	ctx := t.Context()
	n, err := d.DeleteSessionIfTrashed(ctx, legacyTrashPage)
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	assert.True(t, d.IsSessionExcluded(ctx, legacyTrashPage))
	assert.False(t, d.IsSessionExcluded(ctx, legacyTrashMissingPage))
	assert.True(t, d.IsSessionTrashed(ctx, legacyTrashMissingPage))
	_, err = d.RestoreSession(ctx, legacyTrashThread)
	require.NoError(t, err)
	require.NoError(t, d.UpsertSession(ctx, db.Session{ID: legacyTrashMissingPage, Agent: "codex", Project: "sample", Machine: "local"}))
}
