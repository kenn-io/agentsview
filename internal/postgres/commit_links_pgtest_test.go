//go:build pgtest

package postgres

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db/annotationdb"
	"go.kenn.io/agentsview/internal/dbtest"
)

func TestPGPurgeWithoutCommitLinksTable(t *testing.T) {
	t.Parallel()
	for _, emptyTrash := range []bool{false, true} {
		t.Run(map[bool]string{false: "delete-session", true: "empty-trash"}[emptyTrash], func(t *testing.T) {
			syncer, _, pg, ctx := newSessionProvenancePushSync(t, "agentsview")
			_, err := pg.ExecContext(ctx, `DROP TABLE commit_links;
				INSERT INTO sessions(id,project,machine,agent,deleted_at)
				VALUES ('trashed','project','test','claude',NOW());
				INSERT INTO sessions(id,project,machine,agent)
				VALUES ('live','project','test','claude')`)
			require.NoError(t, err)
			store, err := NewStore(t.Context(), testPGURL(t), syncer.schema, true)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, store.Close()) })
			if emptyTrash {
				deleted, err := store.EmptyTrash(ctx)
				require.NoError(t, err)
				assert.Equal(t, 1, deleted)
			} else {
				deleted, err := store.DeleteSessionIfTrashed(ctx, "trashed")
				require.NoError(t, err)
				assert.EqualValues(t, 1, deleted)
			}
			var id string
			require.NoError(t, pg.QueryRowContext(ctx, `SELECT id FROM sessions`).Scan(&id))
			assert.Equal(t, "live", id)
			require.NoError(t, pg.QueryRowContext(ctx, `SELECT id FROM excluded_sessions`).Scan(&id))
			assert.Equal(t, "trashed", id)
		})
	}
}

func TestPGPurgeKeepsMissingCommitLinks(t *testing.T) {
	t.Parallel()
	for _, emptyTrash := range []bool{false, true} {
		t.Run(map[bool]string{false: "delete-session", true: "empty-trash"}[emptyTrash], func(t *testing.T) {
			syncer, local, pg, ctx := newSessionProvenancePushSync(t, "agentsview")
			dbtest.SeedCommitLinks(t, local)
			_, err := syncer.Push(ctx, false, nil)
			require.NoError(t, err)
			store, err := NewStore(t.Context(), testPGURL(t), syncer.schema, true)
			require.NoError(t, err)
			defer store.Close()
			err = store.SoftDeleteSession(ctx, "commit-live")
			require.NoError(t, err)
			if emptyTrash {
				_, err = store.EmptyTrash(ctx)
			} else {
				_, err = store.DeleteSessionIfTrashed(ctx, "commit-live")
			}
			require.NoError(t, err)
			for _, afterPush := range []bool{false, true} {
				if afterPush {
					_, err = syncer.Push(ctx, true, nil)
					require.NoError(t, err)
				}
				links, err := store.SessionCommitLinks(ctx, "commit-live")
				require.NoError(t, err)
				require.Len(t, links.Commits, 1)
				assert.Equal(t, "abc1234567890123456789012345678901234567", links.Commits[0].SHA)
				assert.True(t, links.Commits[0].Missing)
				assert.Nil(t, links.Commits[0].Turn)
				matches, err := store.CommitSessionLinks(ctx, []string{"abc1234567890123456789012345678901234567"}, "")
				require.NoError(t, err)
				assert.Contains(t, matches.Commits[0].Links, links.Commits[0])
				var ordinal sql.NullInt64
				var prompt string
				require.NoError(t, pg.QueryRowContext(ctx, `SELECT turn_ordinal,turn_text FROM commit_links WHERE session_id='commit-live'`).Scan(&ordinal, &prompt))
				assert.False(t, ordinal.Valid)
				assert.Empty(t, prompt)
			}
		})
	}
}

func TestPGCommitLinkParity(t *testing.T) {
	t.Parallel()
	syncer, local, pg, ctx := newSessionProvenancePushSync(t, "agentsview")
	dbtest.SeedCommitLinks(t, local)
	_, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	store, err := NewStore(t.Context(), testPGURL(t), syncer.schema, true)
	require.NoError(t, err)
	defer store.Close()
	dbtest.AssertCommitLinkParity(t, local, store)
	trailerUpdatedAt := func() string {
		var at string
		require.NoError(t, pg.QueryRowContext(ctx, `SELECT to_char(updated_at AT TIME ZONE 'UTC','YYYY-MM-DD') FROM sessions WHERE id='commit-trailer'`).Scan(&at))
		return at
	}
	_, err = pg.ExecContext(ctx, `UPDATE sessions SET updated_at='2000-01-01T00:00:00Z' WHERE id='commit-trailer'`)
	require.NoError(t, err)
	dbtest.AssertTrailerIncrementalPush(t, local, func() annotationdb.CommitLinkReader { return store }, func() {
		_, err := syncer.Push(t.Context(), false, nil)
		require.NoError(t, err)
	})
	assert.NotEqual(t, "2000-01-01", trailerUpdatedAt(), "a trailer-only change must advance updated_at for session watchers")
	_, err = pg.ExecContext(ctx, `UPDATE messages SET content='different revision' WHERE session_id='commit-live' AND ordinal=0`)
	require.NoError(t, err)
	links, err := store.SessionCommitLinks(ctx, "commit-live")
	require.NoError(t, err)
	assert.Equal(t, "Record the parser fix", links.Commits[0].Turn.Text)
	// The rollout marker must republish sessions whose cursor already exists.
	_, err = pg.ExecContext(ctx, `UPDATE commit_links SET turn_text='damaged' WHERE session_id='commit-live'`)
	require.NoError(t, err)
	require.NoError(t, local.SetSyncState(ctx, "pg_commit_links_backfill_v3", ""))
	require.NoError(t, local.SetSyncState(ctx, "pg_commit_links_backfill_v2", "1"))
	result, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Zero(t, result.Errors)
	dbtest.AssertCommitLinkParity(t, local, store)
	require.NoError(t, local.DeleteSession(ctx, "commit-delete"))
	_, err = syncer.Push(ctx, true, nil)
	require.NoError(t, err)
	// Deleting a published session must replace its live link with a retained link.
	wantDeleted, err := local.SessionCommitLinks(ctx, "commit-delete")
	require.NoError(t, err)
	gotDeleted, err := store.SessionCommitLinks(ctx, "commit-delete")
	require.NoError(t, err)
	assert.Equal(t, wantDeleted, gotDeleted)
	wantLookup, err := local.CommitSessionLinks(ctx, []string{"abc1234567890123456789012345678901234567"}, "")
	require.NoError(t, err)
	gotLookup, err := store.CommitSessionLinks(ctx, []string{"abc1234567890123456789012345678901234567"}, "")
	require.NoError(t, err)
	assert.Equal(t, wantLookup, gotLookup)
	// Refresh retained metadata, including an already retained row.
	_, err = pg.ExecContext(ctx, `UPDATE retained_commit_links SET subject='stale' WHERE session_id='commit-delete'`)
	require.NoError(t, err)
	_, err = syncer.Push(ctx, true, nil)
	require.NoError(t, err)
	dbtest.AssertCommitLinkParity(t, local, store)
	// A legacy copy loses to owned evidence; an orphan live row stays hidden.
	_, err = pg.ExecContext(ctx, `INSERT INTO commit_links (session_id,sha,branch,subject,repository,message_ordinal,call_index,tool_use_id,committed_at,turn_ordinal,turn_text,project,retained) SELECT session_id,sha,branch,'legacy',repository,message_ordinal,call_index,tool_use_id,committed_at,NULL,'','',true FROM retained_commit_links WHERE session_id='commit-delete'`)
	require.NoError(t, err)
	links, err = store.SessionCommitLinks(ctx, "commit-delete")
	require.NoError(t, err)
	require.Len(t, links.Commits, 1)
	assert.Equal(t, wantDeleted.Commits[0].Subject, links.Commits[0].Subject)
	_, err = pg.ExecContext(ctx, `INSERT INTO commit_links (session_id,sha,branch,subject,repository,message_ordinal,call_index,tool_use_id,committed_at,turn_ordinal,turn_text,project,retained) SELECT 'orphan',sha,branch,subject,repository,message_ordinal,call_index,tool_use_id,committed_at,NULL,'','',false FROM retained_commit_links WHERE session_id='commit-delete'`)
	require.NoError(t, err)
	links, err = store.SessionCommitLinks(ctx, "orphan")
	require.NoError(t, err)
	assert.Empty(t, links.Commits)
	_, err = pg.ExecContext(ctx, `INSERT INTO retained_commit_links (source_archive_id,session_id,sha,branch,subject,repository,message_ordinal,call_index,tool_use_id,committed_at) SELECT source_archive_id,'orphan',sha,branch,subject,repository,message_ordinal,call_index,tool_use_id,committed_at FROM retained_commit_links WHERE session_id='commit-delete'`)
	require.NoError(t, err)
	links, err = store.SessionCommitLinks(ctx, "orphan")
	require.NoError(t, err)
	require.Len(t, links.Commits, 1)
	assert.Equal(t, wantDeleted.Commits[0].Subject, links.Commits[0].Subject)
	// PostgreSQL's restore decision reveals the prompt copied while locally trashed.
	_, err = store.RestoreSession(ctx, "commit-trash")
	require.NoError(t, err)
	links, err = store.SessionCommitLinks(ctx, "commit-trash")
	require.NoError(t, err)
	require.Len(t, links.Commits, 1)
	require.NotNil(t, links.Commits[0].Turn)
	assert.False(t, links.Commits[0].Missing)
	assert.Equal(t, "Record the parser fix", links.Commits[0].Turn.Text)
}

func TestPGCommitLinksBeforeUpgradePush(t *testing.T) {
	t.Parallel()
	syncer, _, pg, ctx := newSessionProvenancePushSync(t, "agentsview")
	store, err := NewStore(t.Context(), testPGURL(t), syncer.schema, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	_, err = pg.ExecContext(ctx, `DROP TABLE commit_links`)
	require.NoError(t, err)
	_, err = store.SessionCommitLinks(ctx, "commit-live")
	require.ErrorIs(t, err, annotationdb.ErrCommitLinksUnavailable)
	_, err = store.CommitSessionLinks(ctx, []string{"abc1234"}, "")
	require.ErrorIs(t, err, annotationdb.ErrCommitLinksUnavailable)
}

func TestPGCommitLinkScopeAndOwnership(t *testing.T) {
	t.Parallel()
	syncer, local, pg, ctx := newSessionProvenancePushSync(t, "agentsview")
	dbtest.SeedCommitLinks(t, local)
	syncer.projects = []string{"commit-project"}
	_, err := syncer.Push(ctx, true, nil)
	require.NoError(t, err)
	store, err := NewStore(t.Context(), testPGURL(t), syncer.schema, true)
	require.NoError(t, err)
	defer store.Close()
	// A resident row belonging to another archive must keep its own summary.
	_, err = pg.ExecContext(ctx, `UPDATE sessions SET owner_marker='another-archive' WHERE id='commit-live'`)
	require.NoError(t, err)
	require.NoError(t, local.DeleteSession(ctx, "commit-live"))
	_, err = pg.ExecContext(ctx, `UPDATE commit_links SET subject='Other archive' WHERE session_id='commit-live'`)
	require.NoError(t, err)
	_, err = syncer.Push(ctx, true, nil)
	require.NoError(t, err)
	links, err := store.SessionCommitLinks(ctx, "commit-live")
	require.NoError(t, err)
	require.Len(t, links.Commits, 1)
	assert.Equal(t, "Other archive", links.Commits[0].Subject)
	assert.False(t, links.Commits[0].Missing)
	// Moving a local session out of scope removes its visible link.
	session, err := local.GetSession(ctx, "commit-clash")
	require.NoError(t, err)
	session.Project = "other"
	require.NoError(t, local.UpsertSession(ctx, *session))
	_, err = syncer.Push(ctx, true, nil)
	require.NoError(t, err)
	links, err = store.SessionCommitLinks(ctx, "commit-clash")
	require.NoError(t, err)
	assert.Empty(t, links.Commits)
}

func TestPGRetainedCommitLinkScope(t *testing.T) {
	t.Parallel()
	syncer, local, _, ctx := newSessionProvenancePushSync(t, "agentsview")
	dbtest.SeedCommitLinks(t, local)
	require.NoError(t, syncer.EnsureSchema(ctx))
	store, err := NewStore(t.Context(), testPGURL(t), syncer.schema, true)
	require.NoError(t, err)
	defer func() { require.NoError(t, store.Close()) }()
	dbtest.AssertRetainedCommitLinkScope(t, local, func() annotationdb.CommitLinkReader { return store }, func(projects, exclude []string) {
		syncer.projects, syncer.excludeProjects = projects, exclude
		_, err := syncer.Push(ctx, true, nil)
		require.NoError(t, err)
	})
}

func TestPGCommitLinksRemovedWithDeletedSession(t *testing.T) {
	t.Parallel()
	syncer, local, pg, ctx := newSessionProvenancePushSync(t, "agentsview")
	dbtest.SeedCommitLinks(t, local)
	_, err := syncer.Push(ctx, true, nil)
	require.NoError(t, err)
	_, err = pg.ExecContext(ctx, `INSERT INTO commit_links (session_id,sha,branch,subject,repository,message_ordinal,call_index,tool_use_id,committed_at,turn_ordinal,turn_text,project,retained) VALUES ('commit-live','ffffffffffffffffffffffffffffffffffffffff','','legacy','',-1,-1,'','',NULL,'','',true)`)
	require.NoError(t, err)
	require.NoError(t, local.DeleteSession(ctx, "commit-live"))
	_, err = syncer.Push(ctx, true, nil)
	require.NoError(t, err)
	var live, retained int
	require.NoError(t, pg.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE NOT retained),count(*) FILTER (WHERE retained) FROM commit_links WHERE session_id='commit-live'`).Scan(&live, &retained))
	require.Zero(t, live)
	require.Equal(t, 1, retained)
}

func TestPGUpgradeCleansRetainedTranscriptLinksAndRefreshesOrigin(t *testing.T) {
	t.Parallel()
	syncer, local, pg, ctx := newSessionProvenancePushSync(t, "agentsview")
	dbtest.SeedCommitLinks(t, local)
	_, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	store, err := NewStore(t.Context(), testPGURL(t), syncer.schema, true)
	require.NoError(t, err)
	defer func() { require.NoError(t, store.Close()) }()

	// Purge commit-live in PostgreSQL while keeping it locally, and delete
	// commit-delete locally, then simulate pre-upgrade PostgreSQL state:
	// retained trailer rows with empty origin plus retained 40-char abbreviated
	// SHA-256 transcript rows (call_index >= 0), plus an unrelated legacy
	// retained trailer row unknown to this archive.
	require.NoError(t, store.SoftDeleteSession(ctx, "commit-live"))
	_, err = store.DeleteSessionIfTrashed(ctx, "commit-live")
	require.NoError(t, err)
	require.NoError(t, local.DeleteSession(ctx, "commit-delete"))
	_, err = syncer.Push(ctx, true, nil)
	require.NoError(t, err)

	const (
		fullSHA        = "abc1234567890123456789012345678901234567"
		abbrevSHA256A  = "1111111111111111111111111111111111111111"
		abbrevSHA256B  = "2222222222222222222222222222222222222222"
		legacyOtherSHA = "3333333333333333333333333333333333333333"
		origin         = "github.com/example/commit-repo"
	)
	_, err = pg.ExecContext(ctx, `DELETE FROM retained_commit_links`)
	require.NoError(t, err)
	_, err = pg.ExecContext(ctx, `UPDATE commit_links SET origin='' WHERE session_id='commit-live'`)
	require.NoError(t, err)
	_, err = pg.ExecContext(ctx, `INSERT INTO commit_links (session_id,sha,branch,subject,repository,origin,message_ordinal,call_index,tool_use_id,committed_at,turn_ordinal,turn_text,project,retained) VALUES
		('commit-live',$1,'main','Abbreviated SHA-256','/work/commit-repo','',1,0,'call-1','2026-01-01T00:01:00Z',NULL,'','commit-project',true),
		('commit-delete',$2,'main','Save the change','/work/commit-repo','',-1,-1,'','2026-01-01T00:01:00Z',NULL,'','commit-project',true),
		('commit-delete',$3,'main','Abbreviated SHA-256','/work/commit-repo','',1,0,'call-2','2026-01-01T00:01:00Z',NULL,'','commit-project',true),
		('legacy-only',$4,'main','Legacy trailer','/work/legacy','',-1,-1,'','2026-01-01T00:01:00Z',NULL,'','commit-project',true)`,
		abbrevSHA256A, fullSHA, abbrevSHA256B, legacyOtherSHA)
	require.NoError(t, err)
	require.NoError(t, local.SetSyncState(ctx, "pg_commit_links_backfill_v3", ""))
	require.NoError(t, local.SetSyncState(ctx, "pg_commit_links_backfill_v2", "1"))

	result, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Zero(t, result.Errors)

	// Deleted sessions must not be restored to sessions.
	var restored int
	require.NoError(t, pg.QueryRowContext(ctx, `SELECT count(*) FROM sessions WHERE id IN ('commit-live','commit-delete')`).Scan(&restored))
	assert.Zero(t, restored)

	// Retained transcript rows must be physically removed from commit_links.
	var transcriptRows int
	require.NoError(t, pg.QueryRowContext(ctx, `SELECT count(*) FROM commit_links WHERE sha IN ($1,$2)`, abbrevSHA256A, abbrevSHA256B).Scan(&transcriptRows))
	assert.Zero(t, transcriptRows)

	for _, id := range []string{"commit-live", "commit-delete"} {
		links, err := store.SessionCommitLinks(ctx, id)
		require.NoError(t, err)
		require.Len(t, links.Commits, 1, "session=%s", id)
		assert.Equal(t, fullSHA, links.Commits[0].SHA)
		assert.Equal(t, origin, links.Commits[0].Origin)
		assert.Equal(t, "trailer", links.Commits[0].Source)
		assert.True(t, links.Commits[0].Missing)
		assert.Nil(t, links.Commits[0].Turn)
	}

	// Origin-scoped lookups must match both deleted sessions and omit abbreviated rows.
	matches, err := store.CommitSessionLinks(ctx, []string{fullSHA, abbrevSHA256A, abbrevSHA256B}, origin)
	require.NoError(t, err)
	require.Len(t, matches.Commits, 3)
	var matchedSessions []string
	for _, link := range matches.Commits[0].Links {
		if link.SessionID == "commit-live" || link.SessionID == "commit-delete" {
			matchedSessions = append(matchedSessions, link.SessionID)
			assert.True(t, link.Missing)
			assert.Nil(t, link.Turn)
		}
	}
	assert.ElementsMatch(t, []string{"commit-live", "commit-delete"}, matchedSessions)
	assert.Empty(t, matches.Commits[1].Links)
	assert.Empty(t, matches.Commits[2].Links)

	// Genuine legacy trailer links unknown to this archive must survive.
	legacy, err := store.SessionCommitLinks(ctx, "legacy-only")
	require.NoError(t, err)
	require.Len(t, legacy.Commits, 1)
	assert.Equal(t, legacyOtherSHA, legacy.Commits[0].SHA)
	assert.True(t, legacy.Commits[0].Missing)
	assert.Nil(t, legacy.Commits[0].Turn)
}
