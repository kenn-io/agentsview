//go:build pgtest

package postgres

import (
	"database/sql"
	"encoding/json/v2"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/storage"
)

type backfillSnapshotRow struct {
	ID                     string
	DialogueIsContent      bool
	ExternalParent         sql.NullString
	ParserRelationshipType sql.NullString
	RelationshipInferred   bool
	SpawnLinked            bool
	RelationshipType       string
}

func readBackfillSnapshot(t *testing.T, pg *sql.DB, ids []string) map[string]backfillSnapshotRow {
	t.Helper()
	rows, err := pg.QueryContext(t.Context(), `
		SELECT id,
		       EXISTS (SELECT 1 FROM messages m WHERE m.session_id = sessions.id AND m.dialogue_is_content),
		       external_parent_session_id,
		       parser_relationship_type,
		       relationship_inferred,
		       spawn_linked,
		       relationship_type
		FROM sessions
		WHERE id = ANY($1::text[])
		ORDER BY id`, ids)
	require.NoError(t, err)
	defer rows.Close()
	out := make(map[string]backfillSnapshotRow, len(ids))
	for rows.Next() {
		var r backfillSnapshotRow
		require.NoError(t, rows.Scan(
			&r.ID, &r.DialogueIsContent, &r.ExternalParent, &r.ParserRelationshipType,
			&r.RelationshipInferred, &r.SpawnLinked, &r.RelationshipType,
		))
		out[r.ID] = r
	}
	require.NoError(t, rows.Err())
	return out
}

func seedBackfillParityFixture(t *testing.T, schema string, projects []string) (*archivedb.DB, *Sync, *sql.DB) {
	t.Helper()
	pgURL := testPGSchemaURL(t, schema)
	fresh := takeFreshSchemaCopy(t, pgURL, schema)
	if !fresh {
		cleanNamedPGSchema(t, pgURL, schema)
	}
	pg, err := Open(t.Context(), pgURL, schema, true)
	require.NoError(t, err)
	t.Cleanup(func() { _ = pg.Close() })
	if !fresh {
		require.NoError(t, EnsureSchema(t.Context(), pg, schema))
	}

	local, err := archivedb.Wrap(db.Open(t.Context(), filepath.Join(t.TempDir(), "local.db")))
	require.NoError(t, err)
	t.Cleanup(func() { _ = local.Close() })
	ctx := t.Context()

	seedSession := func(s db.Session) {
		require.NoError(t, local.UpsertSession(ctx, s))
		require.NoError(t, local.InsertMessages(ctx, []db.Message{{
			SessionID: s.ID, Ordinal: 0, Role: "user", Content: "hi " + s.ID,
			DialogueText:  new("hi " + s.ID),
			ContentLength: len("hi " + s.ID), Timestamp: "2026-06-01T10:00:00Z",
		}}))
	}

	started := "2026-06-01T10:00:00Z"
	ended := "2026-06-01T10:05:00Z"
	seedSession(db.Session{
		ID: "launcher", Project: "proj-a", Machine: "local", Agent: "claude",
		StartedAt: &started, EndedAt: &ended, MessageCount: 1, UserMessageCount: 1,
	})
	seedSession(db.Session{
		ID: "child-ext", Project: "proj-a", Machine: "local", Agent: "codex",
		StartedAt: &started, EndedAt: &ended, MessageCount: 1, UserMessageCount: 1,
	})
	_, err = local.SetSessionExternalParent(ctx, "child-ext", "launcher")
	require.NoError(t, err)

	seedSession(db.Session{
		ID: "stale-ext", Project: "proj-a", Machine: "local", Agent: "claude",
		StartedAt: &started, EndedAt: &ended, MessageCount: 1, UserMessageCount: 1,
	})
	seedSession(db.Session{
		ID: "empty-ext", Project: "proj-a", Machine: "local", Agent: "claude",
		StartedAt: &started, EndedAt: &ended, MessageCount: 1, UserMessageCount: 1,
	})
	seedSession(db.Session{
		ID: "headless-auto", Project: "proj-a", Machine: "local", Agent: "claude",
		Entrypoint: "sdk-cli", RelationshipType: "subagent", IsAutomated: true,
		StartedAt: &started, EndedAt: &ended, MessageCount: 1, UserMessageCount: 1,
	})
	seedSession(db.Session{
		ID: "out-of-scope", Project: "proj-b", Machine: "local", Agent: "claude",
		StartedAt: &started, EndedAt: &ended, MessageCount: 1, UserMessageCount: 1,
	})
	_, err = local.SetSessionExternalParent(ctx, "out-of-scope", "launcher")
	require.NoError(t, err)

	// Resident sessions that will be excluded after the initial push (exact +
	// inherited Codex page exclusion).
	seedSession(db.Session{
		ID: "resident-excluded", Project: "proj-a", Machine: "local", Agent: "claude",
		StartedAt: &started, EndedAt: &ended, MessageCount: 1, UserMessageCount: 1,
	})
	_, err = local.SetSessionExternalParent(ctx, "resident-excluded", "launcher")
	require.NoError(t, err)

	const codexThreadID = "codex:019c0000-0000-7000-8000-000000000001"
	const codexPageID = codexThreadID + "_019c0000-0000-7000-8000-000000000002"
	seedSession(db.Session{
		ID: codexPageID, Project: "proj-a", Machine: "local", Agent: "codex",
		StartedAt: &started, EndedAt: &ended, MessageCount: 1, UserMessageCount: 1,
	})
	_, err = local.SetSessionExternalParent(ctx, codexPageID, "launcher")
	require.NoError(t, err)

	// Record a full-SHA trailer commit link on launcher.
	sha := strings.Repeat("a", 40)
	require.NoError(t, local.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO commit_trailers (session_id, sha, branch, subject, repository, origin, committed_at, project)
			VALUES ('claude:launcher', ?, 'main', 'feat: test', '/repo', 'github.com/example/repo', '2026-06-01T10:02:00Z', 'proj-a')`,
			sha,
		)
		return err
	}))

	syncer, err := New(ctx, pgURL, schema, local, "host-a", true, storage.PusherOptions{Projects: projects})
	require.NoError(t, err)
	t.Cleanup(func() { _ = syncer.Close() })

	// Initial push puts everything into PG and sets all legacy backfill markers.
	_, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	markerID, err := syncer.pushMarkerID(ctx)
	require.NoError(t, err)

	// Exclude the two resident rows in PG (exact + owner-scoped Codex thread).
	_, err = pg.ExecContext(ctx, `
		INSERT INTO excluded_sessions (id) VALUES ('resident-excluded')`)
	require.NoError(t, err)
	_, err = pg.ExecContext(ctx, `
		INSERT INTO excluded_sessions (id, agent, owner_marker, machine, include_codex_pages)
		VALUES ($1, 'codex', $2, 'host-a', TRUE)`,
		codexThreadID, markerID,
	)
	require.NoError(t, err)

	// Seed a foreign-owned session in PG that shares no ownership with host-a.
	_, err = pg.ExecContext(ctx, `
		INSERT INTO sessions (
			id, machine, owner_marker, project, agent, created_at,
			external_parent_session_id, parser_relationship_type, relationship_type
		) VALUES (
			'foreign-sess', 'other-host', 'other-marker', 'proj-a', 'claude', NOW(),
			'foreign-parent', 'subagent', 'subagent'
		)`)
	require.NoError(t, err)
	// Also put a local row with the same ID so a broken ownership check would overwrite it.
	seedSession(db.Session{
		ID: "foreign-sess", Project: "proj-a", Machine: "local", Agent: "claude",
		StartedAt: &started, EndedAt: &ended, MessageCount: 1, UserMessageCount: 1,
	})

	// Seed a PG-only row with legacy empty owner_marker and machine 'local'
	// (belongs to another archive, absent locally) — targeted passes must not
	// clear its external parent or commit links.
	_, err = pg.ExecContext(ctx, `
		INSERT INTO sessions (
			id, machine, owner_marker, project, agent, created_at,
			external_parent_session_id, relationship_type
		) VALUES (
			'other-archive-local', 'local', '', 'proj-a', 'claude', NOW(),
			'other-parent', ''
		)`)
	require.NoError(t, err)
	otherSHA := strings.Repeat("b", 40)
	_, err = pg.ExecContext(ctx, `
		INSERT INTO commit_links (session_id, sha, branch, subject, repository, origin, turn_text, message_ordinal, call_index, tool_use_id, committed_at, project, retained)
		VALUES ('other-archive-local', $1, 'main', 'other archive commit', '/repo', 'github.com/example/repo', 'keep', -1, -1, '', '2026-06-01T10:01:00Z', 'proj-a', FALSE)`,
		otherSHA,
	)
	require.NoError(t, err)

	// Seed a locally-purged session still present in PG with a live commit link
	// and external parent — targeted passes must not erase its visible link.
	_, err = pg.ExecContext(ctx, `
		INSERT INTO sessions (
			id, machine, owner_marker, project, agent, created_at,
			external_parent_session_id, relationship_type
		) VALUES (
			'locally-purged', 'host-a', $1, 'proj-a', 'claude', NOW(),
			'launcher', ''
		)`, markerID)
	require.NoError(t, err)
	purgedSHA := strings.Repeat("c", 40)
	_, err = pg.ExecContext(ctx, `
		INSERT INTO commit_links (session_id, sha, branch, subject, repository, origin, turn_text, message_ordinal, call_index, tool_use_id, committed_at, project, retained)
		VALUES ('locally-purged', $1, 'main', 'purged session commit', '/repo', 'github.com/example/repo', 'keep', -1, -1, '', '2026-06-01T10:01:00Z', 'proj-a', FALSE)`,
		purgedSHA,
	)
	require.NoError(t, err)

	// Seed a genuine retained commit link for an already-deleted session (no
	// sessions row) — must survive untouched.
	retainedSHA := strings.Repeat("d", 40)
	_, err = pg.ExecContext(ctx, `
		INSERT INTO commit_links (session_id, sha, branch, subject, repository, origin, turn_text, message_ordinal, call_index, tool_use_id, committed_at, project, retained)
		VALUES ('deleted-retained', $1, 'main', 'retained commit', '/repo', 'github.com/example/repo', '', -1, -1, '', '2026-06-01T10:01:00Z', 'proj-a', TRUE)`,
		retainedSHA,
	)
	require.NoError(t, err)

	// Seed an absent excluded session that must never be resurrected.
	_, err = pg.ExecContext(ctx, `INSERT INTO excluded_sessions (id) VALUES ('excluded-sess')`)
	require.NoError(t, err)
	seedSession(db.Session{
		ID: "excluded-sess", Project: "proj-a", Machine: "local", Agent: "claude",
		StartedAt: &started, EndedAt: &ended, MessageCount: 1, UserMessageCount: 1,
	})
	_, err = local.SetSessionExternalParent(ctx, "excluded-sess", "launcher")
	require.NoError(t, err)

	// Simulate pre-0.50 PG state: NULL out new columns, set stale/empty external
	// parents, add legacy scraped commit_links, strip origin from trailer links,
	// and attach a stray retained=true row onto live session launcher.
	_, err = pg.ExecContext(ctx, `
		UPDATE sessions
		SET external_parent_session_id = CASE
		        WHEN id = 'stale-ext' THEN 'old-parent'
		        WHEN id = 'empty-ext' THEN ''
		        ELSE NULL
		    END,
		    parser_relationship_type = NULL,
		    relationship_inferred = FALSE,
		    spawn_linked = FALSE
		WHERE id IN ('launcher', 'child-ext', 'stale-ext', 'empty-ext', 'headless-auto', 'out-of-scope', 'resident-excluded', $1)`,
		codexPageID,
	)
	require.NoError(t, err)
	_, err = pg.ExecContext(ctx, `UPDATE commit_links SET origin = '' WHERE session_id = 'launcher'`)
	require.NoError(t, err)
	straySHA := strings.Repeat("e", 40)
	_, err = pg.ExecContext(ctx, `
		INSERT INTO commit_links (session_id, sha, branch, subject, repository, origin, turn_text, message_ordinal, call_index, tool_use_id, committed_at, project, retained)
		VALUES ('launcher', $1, 'main', 'stray retained on live', '/repo', '', '', -1, -1, '', '2026-06-01T10:01:00Z', 'proj-a', TRUE)`,
		straySHA,
	)
	require.NoError(t, err)
	_, err = pg.ExecContext(ctx, `
		INSERT INTO commit_links (session_id, sha, branch, subject, repository, origin, turn_text, message_ordinal, call_index, tool_use_id, committed_at, project, retained)
		VALUES ('stale-ext', 'abc1234', 'main', 'legacy scraped', '/repo', '', '', 0, 0, 'tc-1', '2026-06-01T10:01:00Z', 'proj-a', FALSE)`)
	require.NoError(t, err)

	// Older mirrors deduplicated these messages without retaining the marker.
	_, err = pg.ExecContext(ctx, `UPDATE messages SET dialogue_is_content = FALSE`)
	require.NoError(t, err)
	state := syncer.effectiveSyncState()
	for _, key := range []string{
		externalParentBackfillStateKey,
		relationshipProvenanceBackfillStateKey,
		commitLinksBackfillStateKey,
		dialogueCopyBackfillStateKey,
	} {
		require.NoError(t, state.SetSyncState(ctx, key, ""))
	}

	// Add a brand-new local session to prove incremental push delivers it
	// without forcing a full push.
	seedSession(db.Session{
		ID: "fresh-new", Project: "proj-a", Machine: "local", Agent: "claude",
		StartedAt: &started, EndedAt: &ended, MessageCount: 1, UserMessageCount: 1,
	})
	return local, syncer, pg
}

func TestTargetedBackfillsMatchFullPush(t *testing.T) {
	t.Parallel()
	const codexPageID = "codex:019c0000-0000-7000-8000-000000000001_019c0000-0000-7000-8000-000000000002"
	cases := []struct {
		name     string
		projects []string
		checkIDs []string
	}{
		{
			name:     "unfiltered",
			checkIDs: []string{"launcher", "child-ext", "stale-ext", "empty-ext", "headless-auto", "out-of-scope", "fresh-new"},
		},
		{
			name:     "filtered",
			projects: []string{"proj-a"},
			checkIDs: []string{"launcher", "child-ext", "stale-ext", "empty-ext", "headless-auto", "fresh-new"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()

			_, targetedSyncer, targetedPG := seedBackfillParityFixture(t, pgPushTestSchema, tc.projects)
			_, fullSyncer, fullPG := seedBackfillParityFixture(t, "backfill_full_test", tc.projects)

			targetedRes, err := targetedSyncer.Push(ctx, false, nil)
			require.NoError(t, err)
			assert.False(t, targetedRes.Full, "missing targeted backfill markers must NOT force a full push")
			assert.Equal(t, 1, targetedRes.SessionsPushed, "only the newly added session should take the per-session push path")

			fullRes, err := fullSyncer.Push(ctx, true, nil)
			require.NoError(t, err)
			assert.True(t, fullRes.Full)

			// Exact nullable differential parity on all owned in-scope session rows.
			gotRows := readBackfillSnapshot(t, targetedPG, tc.checkIDs)
			wantRows := readBackfillSnapshot(t, fullPG, tc.checkIDs)
			assert.Equal(t, wantRows, gotRows, "targeted backfills must match a forced full push row-for-row")
			assert.True(t, gotRows["launcher"].DialogueIsContent)
			assert.False(t, gotRows["empty-ext"].ExternalParent.Valid, "empty external_parent_session_id must normalize to NULL")

			// Commit links: launcher origin restored + stray retained removed, stale-ext legacy scraped row removed.
			gotLinks, err := publishedCommitLinks(ctx, targetedPG, tc.checkIDs)
			require.NoError(t, err)
			wantLinks, err := publishedCommitLinks(ctx, fullPG, tc.checkIDs)
			require.NoError(t, err)
			assert.Equal(t, wantLinks, gotLinks, "targeted commit links backfill must match a forced full push")
			assert.Empty(t, gotLinks["stale-ext"], "legacy scraped commit link must be deleted")
			require.Len(t, gotLinks["launcher"], 1)

			// Resident excluded sessions (exact + inherited Codex page) must NOT
			// receive targeted backfill writes.
			excludedSnap := readBackfillSnapshot(t, targetedPG, []string{"resident-excluded", codexPageID})
			assert.False(t, excludedSnap["resident-excluded"].ExternalParent.Valid)
			assert.False(t, excludedSnap["resident-excluded"].DialogueIsContent)
			assert.False(t, excludedSnap[codexPageID].DialogueIsContent)
			assert.False(t, excludedSnap["resident-excluded"].ParserRelationshipType.Valid)
			assert.False(t, excludedSnap[codexPageID].ExternalParent.Valid)
			assert.False(t, excludedSnap[codexPageID].ParserRelationshipType.Valid)

			// Foreign-owned session must remain untouched.
			foreign := readBackfillSnapshot(t, targetedPG, []string{"foreign-sess"})["foreign-sess"]
			assert.Equal(t, sql.NullString{String: "foreign-parent", Valid: true}, foreign.ExternalParent)
			assert.Equal(t, sql.NullString{String: "subagent", Valid: true}, foreign.ParserRelationshipType)

			// PG-only legacy-local row, locally-purged row, and genuine retained link
			// must all remain untouched by targeted backfills.
			preserved := readBackfillSnapshot(t, targetedPG, []string{"other-archive-local", "locally-purged"})
			assert.Equal(t, sql.NullString{String: "other-parent", Valid: true}, preserved["other-archive-local"].ExternalParent)
			assert.Equal(t, sql.NullString{String: "launcher", Valid: true}, preserved["locally-purged"].ExternalParent)
			preservedLinks, err := publishedCommitLinks(ctx, targetedPG, []string{"other-archive-local", "locally-purged", "deleted-retained"})
			require.NoError(t, err)
			assert.Len(t, preservedLinks["other-archive-local"], 1)
			assert.Len(t, preservedLinks["locally-purged"], 1)
			assert.Len(t, preservedLinks["deleted-retained"], 1)

			// Absent excluded session must not be resurrected.
			var excludedCount int
			require.NoError(t, targetedPG.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM sessions WHERE id = 'excluded-sess'`,
			).Scan(&excludedCount))
			assert.Zero(t, excludedCount)

			// Subsequent push is an empty incremental no-op.
			nextRes, err := targetedSyncer.Push(ctx, false, nil)
			require.NoError(t, err)
			assert.False(t, nextRes.Full)
			assert.Zero(t, nextRes.SessionsPushed)
		})
	}
}

func TestRetireInterruptedV50FullPushRunOnUpgrade(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	_, syncer, pg := seedBackfillParityFixture(t, pgPushTestSchema, nil)
	state := syncer.effectiveSyncState()
	markerID, err := syncer.pushMarkerID(ctx)
	require.NoError(t, err)

	// Persist a faithful interrupted full push record like v0.50.0 leaves behind
	// (matching identity, older DataVersion).
	interrupted := fullPushRun{
		Reason:             "backfilling external parents",
		TargetFingerprint:  syncer.targetFingerprint,
		ArchiveID:          syncer.archiveID,
		DatabaseGeneration: syncer.databaseGeneration,
		MarkerID:           markerID,
		DataVersion:        206,
		Backfills: []string{
			commitLinksBackfillStateKey,
			externalParentBackfillStateKey,
			relationshipProvenanceBackfillStateKey,
		},
		Sessions: map[string]string{"launcher": "deadbeef"},
	}
	raw, err := json.Marshal(interrupted)
	require.NoError(t, err)
	require.NoError(t, state.SetSyncState(ctx, fullPushRunStateKey, string(raw)))

	res, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.False(t, res.Full, "interrupted targeted-backfill-only full push must retire instead of resuming")
	assert.Equal(t, 1, res.SessionsPushed, "only the newly added session should push per-session")

	storedRun, err := state.GetSyncState(ctx, fullPushRunStateKey)
	require.NoError(t, err)
	assert.Empty(t, storedRun, "retired full push run record must be cleared after targeted backfills finish")

	got := readBackfillSnapshot(t, pg, []string{"child-ext", "stale-ext"})
	assert.Equal(t, sql.NullString{String: "launcher", Valid: true}, got["child-ext"].ExternalParent)
	assert.False(t, got["stale-ext"].ExternalParent.Valid)

	// Verify a changed database generation does NOT retire the interrupted run.
	mismatch := interrupted
	mismatch.DatabaseGeneration = "other-generation"
	mismatchRaw, err := json.Marshal(mismatch)
	require.NoError(t, err)
	require.NoError(t, state.SetSyncState(ctx, fullPushRunStateKey, string(mismatchRaw)))
	mismatchRes, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.True(t, mismatchRes.Full)

	// Verify PG reset still triggers a full push even if a retired run was present.
	require.NoError(t, state.SetSyncState(ctx, fullPushRunStateKey, string(raw)))
	_, err = pg.ExecContext(ctx, `DELETE FROM sync_metadata WHERE key LIKE 'push_marker:%'`)
	require.NoError(t, err)
	resetRes, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.True(t, resetRes.Full)
	assert.Equal(t, "PG push marker missing", resetRes.FullReason)
}
