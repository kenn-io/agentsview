//go:build pgtest

package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/storage"
	"go.kenn.io/agentsview/internal/testutil"
)

// pgPushTestSchema is the schema push tests write to. Each test that asks for
// a database gets its own or an ancestor's, so tests share this name and start
// from one template copy in which EnsureSchema already created it.
const pgPushTestSchema = "agentsview_push_test"

func TestPushPreservesLegacyOffsetTimestamps(t *testing.T) {
	t.Parallel()
	const schema = pgPushTestSchema
	pgURL := testPGSchemaURL(t, schema)

	ctx := t.Context()
	pg, err := Open(t.Context(), pgURL, schema, true)
	require.NoError(t, err)
	defer pg.Close()
	require.NoError(t, EnsureSchema(ctx, pg, schema))

	local, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "local.db"))
	require.NoError(t, err)
	defer local.Close()

	const sessionID = "legacy-offset-time"
	started := "2026-03-09 22:48:29.937+00"
	ended := "2026-03-14 00:32:16.577+00"
	created := "2026-04-14 04:09:28.922+00"
	require.NoError(t, local.UpsertSession(t.Context(), db.Session{
		ID: sessionID, Project: "project", Machine: "machine", Agent: "claude",
		StartedAt: &started, EndedAt: &ended, MessageCount: 1,
		UserMessageCount: 1,
	}))
	require.NoError(t, local.InsertMessages(t.Context(), []db.Message{{
		SessionID: sessionID, Ordinal: 0, Role: "user", Content: "message",
		ContentLength: len("message"), Timestamp: started,
	}}))
	raw, err := sql.Open("sqlite3", local.Path())
	require.NoError(t, err)
	_, err = raw.ExecContext(ctx,
		`UPDATE sessions SET created_at = ? WHERE id = ?`, created, sessionID)
	require.NoError(t, err)
	require.NoError(t, raw.Close())

	syncer := &Sync{
		pg: pg, local: local, machine: "machine", schema: schema, schemaDone: true,
	}
	_, err = syncer.Push(ctx, true, nil)
	require.NoError(t, err)

	var gotCreated, gotStarted, gotEnded, gotMessage time.Time
	require.NoError(t, pg.QueryRowContext(ctx, `
		SELECT created_at, started_at, ended_at
		FROM sessions WHERE id = $1`, sessionID,
	).Scan(&gotCreated, &gotStarted, &gotEnded))
	require.NoError(t, pg.QueryRowContext(ctx, `
		SELECT timestamp FROM messages
		WHERE session_id = $1 AND ordinal = 0`, sessionID,
	).Scan(&gotMessage))

	assert.Equal(t, "2026-04-14T04:09:28.922Z", FormatISO8601(gotCreated))
	assert.Equal(t, "2026-03-09T22:48:29.937Z", FormatISO8601(gotStarted))
	assert.Equal(t, "2026-03-14T00:32:16.577Z", FormatISO8601(gotEnded))
	assert.Equal(t, "2026-03-09T22:48:29.937Z", FormatISO8601(gotMessage))

	_, err = pg.ExecContext(ctx, `
		UPDATE sessions
		SET created_at = '0001-01-01T00:00:00Z',
			started_at = NULL,
			ended_at = NULL
		WHERE id = $1`, sessionID)
	require.NoError(t, err)
	_, err = pg.ExecContext(ctx,
		`UPDATE messages SET timestamp = NULL WHERE session_id = $1`, sessionID)
	require.NoError(t, err)
	require.NoError(t, local.SetSyncState(t.Context(), timestampNormalizationBackfillStateKey, ""))

	result, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, result.SessionsPushed)
	require.NoError(t, pg.QueryRowContext(ctx, `
		SELECT created_at, started_at, ended_at
		FROM sessions WHERE id = $1`, sessionID,
	).Scan(&gotCreated, &gotStarted, &gotEnded))
	require.NoError(t, pg.QueryRowContext(ctx, `
		SELECT timestamp FROM messages
		WHERE session_id = $1 AND ordinal = 0`, sessionID,
	).Scan(&gotMessage))
	assert.Equal(t, "2026-04-14T04:09:28.922Z", FormatISO8601(gotCreated))
	assert.Equal(t, "2026-03-09T22:48:29.937Z", FormatISO8601(gotStarted))
	assert.Equal(t, "2026-03-14T00:32:16.577Z", FormatISO8601(gotEnded))
	assert.Equal(t, "2026-03-09T22:48:29.937Z", FormatISO8601(gotMessage))
	marker, err := local.GetSyncState(t.Context(), timestampNormalizationBackfillStateKey)
	require.NoError(t, err)
	assert.Equal(t, "1", marker)
}

func TestPGUsageEventFingerprintsPreserveExactMicrodollars(t *testing.T) {
	t.Parallel()
	const schema = pgPushTestSchema
	pgURL := testPGSchemaURL(t, schema)

	ctx := t.Context()
	pg, err := Open(t.Context(), pgURL, schema, true)
	require.NoError(t, err)
	defer pg.Close()
	require.NoError(t, EnsureSchema(ctx, pg, schema))

	local, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "local.db"))
	require.NoError(t, err)
	defer local.Close()
	require.NoError(t, local.UpsertSession(t.Context(), db.Session{
		ID: "exact-money", Project: "project", Machine: "machine", Agent: "codex",
	}))
	cost := money.Money{Microdollars: 9_007_199_254_740_993}
	require.NoError(t, local.ReplaceSessionUsageEvents(t.Context(), "exact-money", []db.UsageEvent{{
		SessionID: "exact-money", Source: "provider", Model: "model",
		InputTokens: 11, OutputTokens: 7, Cost: &cost,
		CostStatus: "priced", CostSource: "provider",
		OccurredAt: "2026-07-22T12:00:00Z", DedupKey: "exact-cost",
	}}))
	want, err := localUsageEventPGFingerprint(ctx, local, "exact-money")
	require.NoError(t, err)

	_, err = pg.ExecContext(ctx, `
		INSERT INTO sessions (id, machine, project, agent)
		VALUES ('exact-money', 'machine', 'project', 'codex');
		INSERT INTO usage_events (
			session_id, source, model, input_tokens, output_tokens,
			cost_microdollars, cost_status, cost_source, occurred_at, dedup_key
		) VALUES (
			'exact-money', 'provider', 'model', 11, 7,
			9007199254740993, 'priced', 'provider',
			'2026-07-22T12:00:00Z', 'exact-cost'
		)`)
	require.NoError(t, err)

	tx, err := pg.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	fingerprints := make(map[string]string, 1)
	require.NoError(t, loadPushUsageEventFingerprints(ctx, tx, []string{"exact-money"}, fingerprints))
	assert.Equal(t, want, fingerprints["exact-money"])
}

func TestPushMirrorsSessionProjectIdentitySnapshotsByArchiveGeneration(
	t *testing.T,
) {
	t.Parallel()
	const schema = pgPushTestSchema
	pgURL := testPGSchemaURL(t, schema)
	pg, err := Open(t.Context(), pgURL, schema, true)
	require.NoError(t, err)
	defer pg.Close()
	ctx := t.Context()
	require.NoError(t, EnsureSchema(ctx, pg, schema))

	local, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "local.db"))
	require.NoError(t, err)
	defer local.Close()
	require.NoError(t, local.UpsertSession(t.Context(), db.Session{
		ID: "snapshot-session", Project: "app", Machine: "laptop", Agent: "codex",
	}))
	require.NoError(t, local.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			SessionID: "snapshot-session", Project: "app", Machine: "laptop",
			RootPath: "/workspace/app", GitRemote: "https://github.com/acme/app.git",
			GitRemoteName: "origin", RepositoryPath: "/workspace/app/.git",
			WorktreeRootPath:     "/workspace/app",
			WorktreeRelationship: export.WorktreeMain,
			CheckoutState:        export.CheckoutDetached,
			RemoteResolution:     export.ProjectResolutionResolved,
			ObservedAt:           time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC),
		},
	))
	archiveID, err := local.GetArchiveID(ctx)
	require.NoError(t, err)
	generation, err := local.GetDatabaseID(ctx)
	require.NoError(t, err)

	syncer := &Sync{
		pg: pg, local: local, machine: "laptop", schema: schema, schemaDone: true,
	}
	require.NoError(t, syncer.syncProjectIdentityObservations(ctx, false, nil))
	var identityGeneration int64
	require.NoError(t, pg.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM sync_metadata
		WHERE key = 'activity_report_project_identity_generation'
	`).Scan(&identityGeneration))
	assert.Equal(t, int64(1), identityGeneration,
		"identity publication must advance the target report generation")

	var gotArchive, gotGeneration, gotSession, gotRemote string
	var gotRelationship export.WorktreeRelationship
	var gotCheckout export.CheckoutState
	err = pg.QueryRowContext(ctx, `
		SELECT source_archive_id, source_database_generation,
			source_session_id, git_remote, worktree_relationship, checkout_state
		FROM source_session_project_identity_snapshots
		WHERE source_session_id = $1`, "snapshot-session",
	).Scan(
		&gotArchive, &gotGeneration, &gotSession, &gotRemote,
		&gotRelationship, &gotCheckout,
	)
	require.NoError(t, err)
	assert.Equal(t, archiveID, gotArchive)
	assert.Equal(t, generation, gotGeneration)
	assert.Equal(t, "snapshot-session", gotSession)
	assert.Equal(t, "https://github.com/acme/app.git", gotRemote)
	assert.Equal(t, export.WorktreeMain, gotRelationship)
	assert.Equal(t, export.CheckoutDetached, gotCheckout)

	_, err = pg.ExecContext(ctx, `
		UPDATE source_session_project_identity_snapshots
		SET git_remote = 'sentinel'
		WHERE source_session_id = $1`, "snapshot-session")
	require.NoError(t, err)
	require.NoError(t, syncer.syncProjectIdentityObservations(ctx, false, nil))
	require.NoError(t, pg.QueryRowContext(ctx, `
		SELECT git_remote FROM source_session_project_identity_snapshots
		WHERE source_session_id = $1`, "snapshot-session").Scan(&gotRemote))
	assert.Equal(t, "sentinel", gotRemote,
		"unchanged local revision should skip PG publication")
	require.NoError(t, syncer.syncProjectIdentityObservations(ctx, true, nil))
	require.NoError(t, pg.QueryRowContext(ctx, `
		SELECT git_remote FROM source_session_project_identity_snapshots
		WHERE source_session_id = $1`, "snapshot-session").Scan(&gotRemote))
	assert.Equal(t, "https://github.com/acme/app.git", gotRemote,
		"forced publication should rebuild PG identity rows")

	require.NoError(t, local.DeleteSession(t.Context(), "snapshot-session"))
	require.NoError(t, syncer.syncProjectIdentityObservations(ctx, false, nil))
	var snapshotCount int
	require.NoError(t, pg.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM source_session_project_identity_snapshots
		WHERE source_archive_id = $1`, archiveID,
	).Scan(&snapshotCount))
	assert.Zero(t, snapshotCount)
}

func TestFilteredIdentityPublicationPreservesUnfilteredMetadata(t *testing.T) {
	t.Parallel()
	const (
		schema            = pgPushTestSchema
		includedSessionID = "snapshot-included"
		excludedSessionID = "snapshot-excluded"
		includedProject   = "included_project"
		excludedProject   = "excluded_project"
	)
	pgURL := testPGSchemaURL(t, schema)
	ctx := t.Context()
	local, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "local.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, local.Close()) })
	for _, fixture := range []struct {
		sessionID string
		project   string
		root      string
	}{
		{includedSessionID, includedProject, "/workspace/included"},
		{excludedSessionID, excludedProject, "/workspace/excluded"},
	} {
		require.NoError(t, local.UpsertSession(t.Context(), db.Session{
			ID: fixture.sessionID, Project: fixture.project,
			Machine: "test-machine", Agent: "codex",
		}))
		require.NoError(t, local.UpsertProjectIdentityObservation(
			ctx, export.ProjectIdentityObservation{
				SessionID: fixture.sessionID, Project: fixture.project,
				Machine: "test-machine", RootPath: fixture.root,
				WorktreeRootPath: fixture.root,
				RemoteResolution: export.ProjectResolutionResolved,
				ObservedAt:       time.Date(2026, 7, 17, 12, 0, 0, 0, time.UTC),
			},
		))
	}
	archiveID, err := local.GetArchiveID(ctx)
	require.NoError(t, err)

	unfiltered, err := New(t.Context(), pgURL, schema, local, "test-machine", true, storage.PusherOptions{})
	require.NoError(t, err)
	require.NoError(t, unfiltered.EnsureSchema(ctx))
	require.NoError(t, unfiltered.syncProjectIdentityObservations(ctx, false, nil))
	require.NoError(t, unfiltered.Close())

	filtered, err := New(t.Context(), pgURL, schema, local, "test-machine", true, storage.PusherOptions{
		Projects: []string{includedProject},
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, filtered.Close()) })
	require.NoError(t, filtered.EnsureSchema(ctx))
	require.NoError(t, filtered.syncProjectIdentityObservations(ctx, false, nil))

	for _, table := range []string{
		"source_project_identity_observations",
		"source_session_project_identity_snapshots",
	} {
		rows, queryErr := filtered.pg.QueryContext(ctx,
			"SELECT project FROM "+table+
				" WHERE source_archive_id = $1 ORDER BY project",
			archiveID,
		)
		require.NoError(t, queryErr)
		var projects []string
		for rows.Next() {
			var project string
			require.NoError(t, rows.Scan(&project))
			projects = append(projects, project)
		}
		require.NoError(t, rows.Err())
		require.NoError(t, rows.Close())
		assert.Equal(t, []string{excludedProject, includedProject}, projects)
	}
}

func TestFilteredIdentityPublicationAdoptsLegacyOwnerlessScope(t *testing.T) {
	t.Parallel()
	const (
		schema          = pgPushTestSchema
		includedProject = "included_project"
		excludedProject = "excluded_project"
	)
	pgURL := testPGSchemaURL(t, schema)
	ctx := t.Context()
	local, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "local.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, local.Close()) })
	for _, fixture := range []struct {
		project string
		root    string
	}{
		{includedProject, "/workspace/included"},
		{excludedProject, "/workspace/excluded"},
	} {
		sessionID := "identity-" + fixture.project
		require.NoError(t, local.UpsertSession(t.Context(), db.Session{
			ID: sessionID, Project: fixture.project,
			Machine: "test-machine", Agent: "codex", Cwd: fixture.root,
		}))
		require.NoError(t, local.UpsertProjectIdentityObservation(
			ctx, export.ProjectIdentityObservation{
				SessionID: sessionID, Project: fixture.project,
				Machine: "test-machine", RootPath: fixture.root,
				GitRemote:        "https://example.com/team/" + fixture.project + ".git",
				RemoteResolution: export.ProjectResolutionResolved,
				ObservedAt:       time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC),
			},
		))
	}

	unfiltered, err := New(
		t.Context(), pgURL, schema, local, "test-machine", true, storage.PusherOptions{},
	)
	require.NoError(t, err)
	require.NoError(t, unfiltered.EnsureSchema(ctx))
	require.NoError(t, unfiltered.syncProjectIdentityObservations(ctx, false, nil))
	require.NoError(t, unfiltered.Close())

	pg, err := Open(t.Context(), pgURL, schema, true)
	require.NoError(t, err)
	_, err = pg.ExecContext(ctx, `
		DELETE FROM source_project_identity_observation_scopes;
		DELETE FROM source_session_project_identity_snapshot_scopes`)
	require.NoError(t, err)
	require.NoError(t, pg.Close())

	filtered, err := New(
		t.Context(), pgURL, schema, local, "test-machine", true,
		storage.PusherOptions{Projects: []string{includedProject}},
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, filtered.Close()) })
	require.NoError(t, filtered.EnsureSchema(ctx))
	generation, err := local.GetDatabaseID(ctx)
	require.NoError(t, err)
	require.NoError(t, filtered.effectiveSyncState().SetSyncState(t.Context(),
		legacyProjectIdentityStateKey+":"+generation, "1",
	))
	_, err = local.CreateWorktreeProjectMapping(ctx, db.WorktreeProjectMapping{
		Machine: "test-machine", PathPrefix: "/workspace/included",
		Layout: db.WorktreeMappingLayoutExplicit, Project: excludedProject,
		OriginalProject: includedProject, Enabled: true,
	})
	require.NoError(t, err)
	applied, err := local.ApplyWorktreeProjectMappings(ctx, "test-machine")
	require.NoError(t, err)
	require.Equal(t, 1, applied.UpdatedSessions)

	require.NoError(t, filtered.syncProjectIdentityObservations(ctx, false, nil))
	for _, table := range []string{
		"source_project_identity_observations",
		"source_session_project_identity_snapshots",
	} {
		rows, queryErr := filtered.pg.QueryContext(ctx,
			"SELECT project FROM "+table+" ORDER BY project",
		)
		require.NoError(t, queryErr)
		var projects []string
		for rows.Next() {
			var project string
			require.NoError(t, rows.Scan(&project))
			projects = append(projects, project)
		}
		require.NoError(t, rows.Err())
		require.NoError(t, rows.Close())
		assert.Equal(t, []string{excludedProject}, projects,
			"first v3 publication must remove stale rows from its legacy scope")
	}
}

func TestFilteredThenUnfilteredIdentityPublicationIncludesExcludedProject(
	t *testing.T,
) {
	t.Parallel()
	const schema = pgPushTestSchema
	pgURL := testPGSchemaURL(t, schema)
	ctx := t.Context()
	local, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "local.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, local.Close()) })
	for _, project := range []string{"alpha", "beta"} {
		sessionID := "identity-" + project
		require.NoError(t, local.UpsertSession(t.Context(), db.Session{
			ID: sessionID, Project: project, Machine: "laptop", Agent: "codex",
		}))
		require.NoError(t, local.UpsertProjectIdentityObservation(ctx,
			export.ProjectIdentityObservation{
				SessionID: sessionID, Project: project, Machine: "laptop",
				RootPath:         "/workspace/" + project,
				GitRemote:        "https://example.com/" + project + ".git",
				RemoteResolution: export.ProjectResolutionResolved,
				ObservedAt:       time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC),
			},
		))
	}
	filtered, err := New(
		t.Context(), pgURL, schema, local, "laptop", true,
		storage.PusherOptions{Projects: []string{"alpha"}},
	)
	require.NoError(t, err)
	require.NoError(t, filtered.EnsureSchema(ctx))
	require.NoError(t, filtered.syncProjectIdentityObservations(ctx, false, nil))
	_, err = filtered.pg.ExecContext(ctx, `
		UPDATE source_project_identity_observations
		SET git_remote_name = 'sentinel'
		WHERE project = 'alpha'`)
	require.NoError(t, err)
	require.NoError(t, local.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			SessionID: "identity-beta", Project: "beta", Machine: "laptop",
			RootPath:         "/workspace/beta",
			GitRemote:        "https://example.com/beta.git",
			GitRemoteName:    "upstream",
			RemoteResolution: export.ProjectResolutionResolved,
			ObservedAt:       time.Date(2026, 7, 11, 13, 0, 0, 0, time.UTC),
		},
	))
	require.NoError(t, filtered.syncProjectIdentityObservations(ctx, false, nil))
	var alphaRemoteName string
	require.NoError(t, filtered.pg.QueryRowContext(ctx, `
		SELECT git_remote_name FROM source_project_identity_observations
		WHERE project = 'alpha'`).Scan(&alphaRemoteName))
	assert.Equal(t, "sentinel", alphaRemoteName,
		"out-of-scope changes must not republish the filtered identity scope")
	require.NoError(t, filtered.Close())

	unfiltered, err := New(
		t.Context(), pgURL, schema, local, "laptop", true, storage.PusherOptions{},
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, unfiltered.Close()) })
	require.NoError(t, unfiltered.EnsureSchema(ctx))
	require.NoError(t, unfiltered.syncProjectIdentityObservations(ctx, false, nil))
	var betaSnapshots int
	require.NoError(t, unfiltered.pg.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM source_session_project_identity_snapshots
		WHERE project = $1`, "beta").Scan(&betaSnapshots))
	assert.Equal(t, 1, betaSnapshots)
}

func TestAlternatingFilteredPublicationsPreserveEachScopesMetadata(
	t *testing.T,
) {
	t.Parallel()
	const schema = pgPushTestSchema
	pgURL := testPGSchemaURL(t, schema)
	ctx := t.Context()
	local, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "local.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, local.Close()) })

	for _, project := range []string{"alpha", "beta"} {
		sessionID := "identity-" + project
		require.NoError(t, local.UpsertSession(t.Context(), db.Session{
			ID: sessionID, Project: project, Machine: "laptop", Agent: "codex",
		}))
		require.NoError(t, local.UpsertProjectIdentityObservation(ctx,
			export.ProjectIdentityObservation{
				SessionID: sessionID, Project: project, Machine: "laptop",
				RootPath:         "/workspace/" + project,
				GitRemote:        "https://example.com/team/" + project + ".git",
				RemoteResolution: export.ProjectResolutionResolved,
				ObservedAt:       time.Date(2026, 7, 24, 12, 0, 0, 0, time.UTC),
			},
		))
		_, err = local.CreateWorktreeProjectMapping(
			ctx, db.WorktreeProjectMapping{
				Machine: "laptop", PathPrefix: "/workspace/" + project,
				Layout:  db.WorktreeMappingLayoutExplicit,
				Project: project, Enabled: true,
			},
		)
		require.NoError(t, err)
	}
	archiveID, err := local.GetArchiveID(ctx)
	require.NoError(t, err)

	alpha, err := New(t.Context(), pgURL, schema, local, "laptop", true, storage.PusherOptions{
		Projects: []string{"alpha"},
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, alpha.Close()) })
	beta, err := New(t.Context(), pgURL, schema, local, "laptop", true, storage.PusherOptions{
		Projects: []string{"beta"},
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, beta.Close()) })
	for _, syncer := range []*Sync{alpha, beta} {
		syncer.archiveID = archiveID
		require.NoError(t, syncer.EnsureSchema(ctx))
	}

	require.NoError(t, alpha.syncProjectIdentityObservations(ctx, false, nil))
	require.NoError(t, alpha.syncWorktreeMappings(ctx, false))
	require.NoError(t, beta.syncProjectIdentityObservations(ctx, false, nil))
	require.NoError(t, beta.syncWorktreeMappings(ctx, false))
	// Alpha's identity cursor is already current, while filtered mappings
	// intentionally reconcile their small scope on every publication. Neither
	// path may erase beta's independently published metadata.
	require.NoError(t, alpha.syncProjectIdentityObservations(ctx, false, nil))
	require.NoError(t, alpha.syncWorktreeMappings(ctx, false))

	for _, query := range []string{
		`SELECT project FROM source_project_identity_observations
		 ORDER BY project`,
		`SELECT project FROM source_session_project_identity_snapshots
		 ORDER BY project`,
		`SELECT project FROM source_worktree_project_mappings
		 ORDER BY project`,
	} {
		rows, queryErr := alpha.pg.QueryContext(ctx, query)
		require.NoError(t, queryErr)
		var projects []string
		for rows.Next() {
			var project string
			require.NoError(t, rows.Scan(&project))
			projects = append(projects, project)
		}
		require.NoError(t, rows.Err())
		require.NoError(t, rows.Close())
		assert.Equal(t, []string{"alpha", "beta"}, projects)
	}
}

func TestPushProjectMoveReconcilesFilteredScope(t *testing.T) {
	t.Parallel()
	const (
		sessionID     = "pg-project-move"
		sourceProject = "source_project"
		targetProject = "target_project"
		root          = "/srv/custom-worktrees/sample-branch"
	)
	tests := []struct {
		name            string
		projects        []string
		excludeProjects []string
		wantSession     bool
		wantTargetObs   bool
		wantSnapshot    bool
	}{
		{name: "unfiltered", wantSession: true, wantTargetObs: true, wantSnapshot: true},
		{name: "include former", projects: []string{sourceProject}},
		{name: "include target", projects: []string{targetProject}, wantSession: true, wantTargetObs: true, wantSnapshot: true},
		{name: "exclude former", excludeProjects: []string{sourceProject}, wantSession: true, wantTargetObs: true, wantSnapshot: true},
		{name: "exclude target", excludeProjects: []string{targetProject}},
	}
	const schema = pgPushTestSchema
	pgURL := testPGSchemaURL(t, schema)
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if !takeFreshSchemaCopy(t, pgURL, schema) {
				cleanNamedPGSchema(t, pgURL, schema)
			}
			ctx := t.Context()
			local, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "local.db"))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, local.Close()) })
			startedAt := "2026-07-16T12:00:00.000Z"
			localModifiedAt := startedAt
			require.NoError(t, local.UpsertSession(t.Context(), db.Session{
				ID: sessionID, Project: sourceProject, Machine: "local",
				Agent: "claude", Cwd: root, StartedAt: &startedAt,
				LocalModifiedAt: &localModifiedAt, MessageCount: 1,
				UserMessageCount: 1,
			}))
			require.NoError(t, local.InsertMessages(t.Context(), []db.Message{{
				SessionID: sessionID, Ordinal: 0, Role: "user",
				Content: "project move", ContentLength: len("project move"),
				Timestamp: startedAt,
			}}))
			require.NoError(t, local.UpsertProjectIdentityObservation(ctx,
				export.ProjectIdentityObservation{
					SessionID: sessionID, Project: sourceProject, Machine: "local",
					RootPath:   root,
					ObservedAt: time.Date(2026, 7, 16, 12, 0, 0, 0, time.UTC),
				},
			))
			syncer, err := New(t.Context(), pgURL, schema, local, "test-machine", true, storage.PusherOptions{
				Projects: tc.projects, ExcludeProjects: tc.excludeProjects,
			})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, syncer.Close()) })
			_, err = syncer.Push(ctx, true, nil)
			require.NoError(t, err)
			_, err = syncer.pg.ExecContext(ctx, `
				INSERT INTO sessions (
					id, machine, owner_marker, project, agent, created_at
				) VALUES ($1, $2, $3, $4, $5, NOW())`,
				"other-owner-session", "other-machine", "other-owner-marker",
				"unrelated_project", "claude",
			)
			require.NoError(t, err)

			_, err = syncer.pg.ExecContext(ctx, `INSERT INTO commit_links (session_id,sha,branch,subject,repository,message_ordinal,call_index,tool_use_id,committed_at,turn_ordinal,turn_text,project,retained)
                SELECT id, 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa', '', '', '', 0, 0, '', '', 0, 'prompt', '', false FROM sessions WHERE id=ANY($1)`, []string{sessionID, "other-owner-session"})
			require.NoError(t, err)
			_, err = local.CreateWorktreeProjectMapping(ctx, db.WorktreeProjectMapping{
				Machine: "local", PathPrefix: "/srv/custom-worktrees",
				Layout: db.WorktreeMappingLayoutExplicit, Project: targetProject,
				OriginalProject: sourceProject, Enabled: true,
			})
			require.NoError(t, err)
			applied, err := local.ApplyWorktreeProjectMappings(ctx, "local")
			require.NoError(t, err)
			require.Equal(t, 1, applied.UpdatedSessions)

			_, err = syncer.Push(ctx, false, nil)
			require.NoError(t, err)
			var count int
			require.NoError(t, syncer.pg.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM sessions WHERE id = $1`, sessionID,
			).Scan(&count))
			if tc.wantSession {
				assert.Equal(t, 1, count)
				var project string
				require.NoError(t, syncer.pg.QueryRowContext(ctx,
					`SELECT project FROM sessions WHERE id = $1`, sessionID,
				).Scan(&project))
				assert.Equal(t, targetProject, project)
			} else {
				assert.Zero(t, count)
			}
			require.NoError(t, syncer.pg.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM sessions WHERE id = $1`, "other-owner-session",
			).Scan(&count))
			assert.Equal(t, 1, count, "reconciliation must preserve another archive owner")
			require.NoError(t, syncer.pg.QueryRowContext(ctx, `SELECT count(*) FROM commit_links WHERE session_id='other-owner-session' AND NOT retained`).Scan(&count))
			assert.Equal(t, 1, count)
			if !tc.wantSession {
				require.NoError(t, syncer.pg.QueryRowContext(ctx, `SELECT count(*) FROM commit_links WHERE session_id=$1 AND NOT retained`, sessionID).Scan(&count))
				assert.Zero(t, count)
			}

			targetObsCount := 0
			if tc.wantTargetObs {
				targetObsCount = 1
			}
			require.NoError(t, syncer.pg.QueryRowContext(ctx, `
				SELECT COUNT(*) FROM source_project_identity_observations
				WHERE project = $1`, targetProject).Scan(&count))
			assert.Equal(t, targetObsCount, count)
			require.NoError(t, syncer.pg.QueryRowContext(ctx, `
				SELECT COUNT(*) FROM source_project_identity_observations
				WHERE project = $1`, sourceProject).Scan(&count))
			assert.Zero(t, count, "former aggregate observation must be tombstoned")
			snapshotCount := 0
			if tc.wantSnapshot {
				snapshotCount = 1
			}
			require.NoError(t, syncer.pg.QueryRowContext(ctx, `
				SELECT COUNT(*) FROM source_session_project_identity_snapshots
				WHERE project = $1`, sourceProject).Scan(&count))
			assert.Equal(t, snapshotCount, count)
			require.NoError(t, syncer.pg.QueryRowContext(ctx, `
				SELECT COUNT(*) FROM source_session_project_identity_snapshots
				WHERE project = $1`, targetProject).Scan(&count))
			assert.Zero(t, count, "immutable snapshot must remain source-labelled")
			if tc.wantSnapshot {
				require.NoError(t, local.DeleteSession(t.Context(), sessionID))
				_, err = syncer.Push(ctx, false, nil)
				require.NoError(t, err)
				require.NoError(t, syncer.pg.QueryRowContext(ctx, `
					SELECT COUNT(*)
					FROM source_session_project_identity_snapshots
					WHERE source_session_id = $1`, sessionID).Scan(&count))
				assert.Zero(t, count,
					"hard deletion must remove the filtered source-labelled snapshot")
			}
		})
	}
}

func TestIdentityPublicationUpdatesOnlyChangedRowsAndAppliesTombstones(
	t *testing.T,
) {
	t.Parallel()
	const schema = pgPushTestSchema
	pgURL := testPGSchemaURL(t, schema)
	ctx := t.Context()
	local, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "local.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, local.Close()) })
	observedAt := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	for _, project := range []string{"alpha", "beta"} {
		sessionID := "identity-" + project
		require.NoError(t, local.UpsertSession(t.Context(), db.Session{
			ID: sessionID, Project: project, Machine: "laptop", Agent: "codex",
		}))
		require.NoError(t, local.UpsertProjectIdentityObservation(ctx,
			export.ProjectIdentityObservation{
				SessionID: sessionID, Project: project, Machine: "laptop",
				RootPath:         "/workspace/" + project,
				GitRemote:        "https://example.com/" + project + ".git",
				GitRemoteName:    "origin",
				RemoteResolution: export.ProjectResolutionResolved,
				ObservedAt:       observedAt,
			},
		))
	}
	require.NoError(t, local.UpsertSession(t.Context(), db.Session{
		ID: "identity-gamma", Project: "gamma", Machine: "laptop", Agent: "codex",
	}))
	require.NoError(t, local.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			SessionID: "identity-gamma", Project: "gamma", Machine: "laptop",
			RootPath:         "/workspace/gamma",
			RemoteResolution: export.ProjectResolutionUnknown,
			ObservedAt:       observedAt,
		},
	))

	syncer, err := New(t.Context(), pgURL, schema, local, "laptop", true, storage.PusherOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, syncer.Close()) })
	require.NoError(t, syncer.EnsureSchema(ctx))
	require.NoError(t, syncer.syncProjectIdentityObservations(ctx, false, nil))
	_, err = syncer.pg.ExecContext(ctx, `
		UPDATE source_project_identity_observations
		SET git_remote_name = 'sentinel'
		WHERE project = 'beta'`)
	require.NoError(t, err)

	require.NoError(t, local.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			SessionID: "identity-alpha", Project: "alpha", Machine: "laptop",
			RootPath:         "/workspace/alpha",
			GitRemote:        "https://example.com/alpha.git",
			GitRemoteName:    "upstream",
			RemoteResolution: export.ProjectResolutionResolved,
			ObservedAt:       observedAt.Add(time.Hour),
		},
	))
	require.NoError(t, local.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			SessionID: "identity-gamma", Project: "gamma", Machine: "laptop",
			RootPath:         "/workspace/gamma",
			GitRemote:        "https://example.com/gamma.git",
			GitRemoteName:    "origin",
			RemoteResolution: export.ProjectResolutionResolved,
			ObservedAt:       observedAt.Add(time.Hour),
		},
	))
	require.NoError(t, syncer.syncProjectIdentityObservations(ctx, false, nil))

	var alphaRemoteName, betaRemoteName string
	require.NoError(t, syncer.pg.QueryRowContext(ctx, `
		SELECT git_remote_name FROM source_project_identity_observations
		WHERE project = 'alpha'`).Scan(&alphaRemoteName))
	require.NoError(t, syncer.pg.QueryRowContext(ctx, `
		SELECT git_remote_name FROM source_project_identity_observations
		WHERE project = 'beta'`).Scan(&betaRemoteName))
	assert.Equal(t, "upstream", alphaRemoteName)
	assert.Equal(t, "sentinel", betaRemoteName,
		"incremental publication must not rewrite unchanged rows")
	var gammaFallbacks, gammaRemotes int
	require.NoError(t, syncer.pg.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM source_project_identity_observations
		WHERE project = 'gamma' AND git_remote = ''`).Scan(&gammaFallbacks))
	require.NoError(t, syncer.pg.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM source_project_identity_observations
		WHERE project = 'gamma' AND git_remote = $1`,
		"https://example.com/gamma.git").Scan(&gammaRemotes))
	assert.Zero(t, gammaFallbacks)
	assert.Equal(t, 1, gammaRemotes)

	require.NoError(t, local.DeleteSession(t.Context(), "identity-alpha"))
	require.NoError(t, syncer.syncProjectIdentityObservations(ctx, false, nil))
	var snapshotCount int
	require.NoError(t, syncer.pg.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM source_session_project_identity_snapshots
		WHERE source_session_id = $1`, "identity-alpha").Scan(&snapshotCount))
	assert.Zero(t, snapshotCount)
}

// TestPushSystemReclassificationRepublishes verifies that an is_system
// reclassification at unchanged content length reaches the flags stream
// and republishes the updated message flags.
func TestPushSystemReclassificationRepublishes(t *testing.T) {
	t.Parallel()
	const schema = pgPushTestSchema
	pgURL := testPGSchemaURL(t, schema)
	pg, err := Open(t.Context(), pgURL, schema, true)
	require.NoError(t, err, "Open")
	defer pg.Close()

	ctx := t.Context()
	require.NoError(t, EnsureSchema(ctx, pg, schema), "EnsureSchema")

	// Local SQLite DB.
	localDB, err := db.Open(t.Context(),
		filepath.Join(t.TempDir(), "local.db"),
	)
	require.NoError(t, err, "db.Open")
	defer localDB.Close()

	sync := &Sync{
		pg:      pg,
		local:   localDB,
		machine: "test-machine",
		schema:  schema,
		// Mark schema done so Push skips EnsureSchema.
		schemaDone: true,
	}

	const sessID = "system-reclassification-001"
	sess := db.Session{
		ID:           sessID,
		Project:      "test-proj",
		Machine:      "test-machine",
		Agent:        "claude",
		MessageCount: 7,
		CreatedAt:    "2026-01-01T00:00:00Z",
	}
	require.NoError(t, localDB.UpsertSession(t.Context(), sess), "UpsertSession")

	// First set: system ordinals {0,4,5}.
	firstSet := map[int]bool{0: true, 4: true, 5: true}
	msgs := make([]db.Message, 7)
	for i := range 7 {
		msgs[i] = db.Message{
			SessionID:     sessID,
			Ordinal:       i,
			Role:          "user",
			Content:       "x",
			ContentLength: 1,
			IsSystem:      firstSet[i],
		}
	}
	require.NoError(t, localDB.InsertMessages(t.Context(), msgs), "InsertMessages (first set)")

	// First push.
	_, err = sync.Push(ctx, false, nil)
	require.NoError(t, err, "Push (first)")

	// Verify PG reflects system ordinals {0,4,5}.
	checkIsSystem(t, pg, sessID, firstSet, 7)

	// Reclassify system messages without changing content or its length.
	secondSet := map[int]bool{1: true, 2: true, 6: true}
	for i := range 7 {
		msgs[i].IsSystem = secondSet[i]
	}
	require.NoError(t, localDB.ReplaceSessionMessages(t.Context(), sessID, msgs),
		"ReplaceSessionMessages (second set)")

	// Clear push history so the incremental push compares the flags stream.
	forgetPushHistory(t, localDB)

	// The changed flags stream must trigger republication.
	_, err = sync.Push(ctx, false, nil)
	require.NoError(t, err, "Push (second)")

	// Verify PG now reflects updated system ordinals {1,2,6}.
	checkIsSystem(t, pg, sessID, secondSet, 7)
}

func TestPushMessageNanosecondTimestampNoRewriteRegression(t *testing.T) {
	t.Parallel()
	const schema = pgPushTestSchema
	pgURL := testPGSchemaURL(t, schema)
	pg, err := Open(t.Context(), pgURL, schema, true)
	require.NoError(t, err, "Open")
	defer pg.Close()

	ctx := t.Context()
	require.NoError(t, EnsureSchema(ctx, pg, schema), "EnsureSchema")

	localDB, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "local.db"))
	require.NoError(t, err, "db.Open")
	defer localDB.Close()

	sync := &Sync{
		pg:         pg,
		local:      localDB,
		machine:    "test-machine",
		schema:     schema,
		schemaDone: true,
	}

	const sessID = "message-nanotime-rewrite-001"
	sess := db.Session{
		ID:               sessID,
		Project:          "test-proj",
		Machine:          "test-machine",
		Agent:            "shelley",
		MessageCount:     1,
		UserMessageCount: 1,
		CreatedAt:        "2026-01-01T00:00:00Z",
	}
	require.NoError(t, localDB.UpsertSession(t.Context(), sess), "UpsertSession")
	require.NoError(t, localDB.InsertMessages(t.Context(), []db.Message{{
		SessionID:     sessID,
		Ordinal:       1,
		Role:          "user",
		Content:       "question",
		ContentLength: len("question"),
		Timestamp:     "2026-01-01T00:00:00.123456789Z",
	}}), "InsertMessages")

	_, err = sync.Push(ctx, false, nil)
	require.NoError(t, err, "Push first timestamp")
	assertPGMessageTimestamp(t, pg, sessID, 1,
		"2026-01-01T00:00:00.123456Z")

	ctidBefore := pgMessageCTID(t, pg, sessID, 1)
	forgetPushHistory(t, localDB)

	_, err = sync.Push(ctx, false, nil)
	require.NoError(t, err, "Push same timestamp")
	assert.Equal(t, ctidBefore, pgMessageCTID(t, pg, sessID, 1),
		"microsecond-equivalent timestamps should hit the fast path")
}

// TestPushSessionTerminationStatus verifies that pushSession round-trips
// the termination_status column to PG: a non-nil value writes the string,
// and a subsequent push with nil clears the column back to NULL via the
// ON CONFLICT DO UPDATE path.
func TestPushSessionTerminationStatus(t *testing.T) {
	t.Parallel()
	const schema = pgPushTestSchema
	pgURL := testPGSchemaURL(t, schema)
	pg, err := Open(t.Context(), pgURL, schema, true)
	require.NoError(t, err, "Open")
	defer pg.Close()

	ctx := t.Context()
	require.NoError(t, EnsureSchema(ctx, pg, schema), "EnsureSchema")

	localDB, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "local.db"))
	require.NoError(t, err, "db.Open")
	defer localDB.Close()

	sync := &Sync{
		pg:         pg,
		local:      localDB,
		machine:    "test-machine",
		schema:     schema,
		schemaDone: true,
	}
	markerID, err := sync.pushMarkerID(t.Context())
	require.NoError(t, err, "pushMarkerID")

	pending := "tool_call_pending"
	sess := db.Session{
		ID:               "term-test-1",
		Project:          "p",
		Machine:          "test-machine",
		Agent:            "claude",
		MessageCount:     1,
		UserMessageCount: 1,
		// CreatedAt must be parseable by ParseSQLiteTimestamp;
		// PG's NOT NULL on created_at would otherwise reject NULL.
		CreatedAt:         "2024-01-01T00:00:00Z",
		TerminationStatus: &pending,
	}

	pushOnce := func(s db.Session) {
		t.Helper()
		tx, err := pg.BeginTx(ctx, nil)
		require.NoError(t, err, "BeginTx")
		if err := sync.pushSession(ctx, tx, s, markerID, nil); err != nil {
			_ = tx.Rollback()
			t.Fatalf("pushSession: %v", err)
		}
		require.NoError(t, tx.Commit(), "Commit")
	}

	pushOnce(sess)

	var got *string
	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT termination_status FROM sessions WHERE id = $1`,
		sess.ID,
	).Scan(&got), "read back")
	require.NotNil(t, got)
	assert.Equal(t, "tool_call_pending", *got)

	// Update to NULL and verify ON CONFLICT clears it.
	sess.TerminationStatus = nil
	pushOnce(sess)

	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT termination_status FROM sessions WHERE id = $1`,
		sess.ID,
	).Scan(&got), "read back 2")
	assert.Nil(t, got)
}

func TestPushSessionPreservesSourceMachine(t *testing.T) {
	t.Parallel()
	const schema = pgPushTestSchema
	pgURL := testPGSchemaURL(t, schema)
	pg, err := Open(t.Context(), pgURL, schema, true)
	require.NoError(t, err, "Open")
	defer pg.Close()

	ctx := t.Context()
	require.NoError(t, EnsureSchema(ctx, pg, schema), "EnsureSchema")

	localDB, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "local.db"))
	require.NoError(t, err, "db.Open")
	defer localDB.Close()

	sync := &Sync{
		pg:         pg,
		local:      localDB,
		machine:    "push-host",
		schema:     schema,
		schemaDone: true,
	}

	remoteSession := db.Session{
		ID:           "remote-source-machine-1",
		Project:      "proj",
		Machine:      "remote-host",
		Agent:        "claude",
		MessageCount: 1,
		CreatedAt:    "2026-01-01T00:00:00Z",
	}

	tx, err := pg.BeginTx(ctx, nil)
	require.NoError(t, err, "BeginTx")
	markerID, err := sync.pushMarkerID(t.Context())
	require.NoError(t, err, "pushMarkerID")
	require.NoError(t, sync.pushSession(ctx, tx, remoteSession, markerID, nil), "pushSession")
	require.NoError(t, tx.Commit(), "Commit")

	var got string
	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT machine FROM sessions WHERE id = $1`,
		remoteSession.ID,
	).Scan(&got), "read back machine")
	assert.Equal(t, "remote-host", got)
}

func TestPushPreservesPGServeLocalCurationFields(t *testing.T) {
	t.Parallel()
	const schema = pgPushTestSchema
	pgURL := testPGSchemaURL(t, schema)
	pg, err := Open(t.Context(), pgURL, schema, true)
	require.NoError(t, err, "Open")
	defer pg.Close()

	ctx := t.Context()
	require.NoError(t, EnsureSchema(ctx, pg, schema), "EnsureSchema")

	localDB, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "local.db"))
	require.NoError(t, err, "db.Open")
	defer localDB.Close()

	sync := &Sync{
		pg:         pg,
		local:      localDB,
		machine:    "test-machine",
		schema:     schema,
		schemaDone: true,
	}

	const sessID = "pg-curation-preserve-001"
	firstMessage := "source before"
	sess := db.Session{
		ID:               sessID,
		Project:          "test-proj",
		Machine:          "test-machine",
		Agent:            "claude",
		FirstMessage:     &firstMessage,
		MessageCount:     1,
		UserMessageCount: 1,
		CreatedAt:        "2026-01-01T00:00:00Z",
	}
	require.NoError(t, localDB.UpsertSession(t.Context(), sess), "UpsertSession")
	require.NoError(t, localDB.InsertMessages(t.Context(), []db.Message{{
		SessionID:     sessID,
		Ordinal:       0,
		Role:          "user",
		Content:       firstMessage,
		ContentLength: len(firstMessage),
	}}), "InsertMessages")

	_, err = sync.Push(ctx, false, nil)
	require.NoError(t, err, "Push before local PG curation")

	store, err := NewStore(t.Context(), pgURL, schema, true)
	require.NoError(t, err, "NewStore")
	defer store.Close()

	renamed := "Renamed in PG serve"
	require.NoError(t, store.RenameSession(t.Context(), sessID, &renamed),
		"RenameSession")
	require.NoError(t, store.SoftDeleteSession(t.Context(), sessID),
		"SoftDeleteSession")

	updatedFirstMessage := "source after"
	sess.FirstMessage = &updatedFirstMessage
	require.NoError(t, localDB.UpsertSession(t.Context(), sess),
		"UpsertSession updated source row")
	require.NoError(t, localDB.SetSyncState(t.Context(), "last_push_at", ""),
		"clearing last_push_at")
	require.NoError(t, localDB.SetSyncState(t.Context(), lastPushBoundaryStateKey, ""),
		"clearing boundary state")

	_, err = sync.Push(ctx, false, nil)
	require.NoError(t, err, "Push after local PG curation")

	var gotDisplayName sql.NullString
	var gotDeleted bool
	var gotFirstMessage sql.NullString
	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT display_name, deleted_at IS NOT NULL, first_message
		 FROM sessions WHERE id = $1`,
		sessID,
	).Scan(&gotDisplayName, &gotDeleted, &gotFirstMessage),
		"reading pushed curation row")
	require.True(t, gotDisplayName.Valid, "display_name should persist")
	assert.Equal(t, renamed, gotDisplayName.String)
	assert.True(t, gotDeleted, "PG-local trash state should persist")
	require.True(t, gotFirstMessage.Valid, "first_message should remain visible")
	assert.Equal(t, updatedFirstMessage, gotFirstMessage.String,
		"source-owned fields should still update")
}

func TestPushKeepsSourceAvailabilityLocalAndPreservesPGUserTrash(t *testing.T) {
	t.Parallel()
	const schema = pgPushTestSchema
	pgURL := testPGSchemaURL(t, schema)
	pg, err := Open(t.Context(), pgURL, schema, true)
	require.NoError(t, err)
	defer pg.Close()
	require.NoError(t, EnsureSchema(t.Context(), pg, schema))

	local, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "local.db"))
	require.NoError(t, err)
	defer local.Close()
	syncer := &Sync{
		pg: pg, local: local, machine: "test-machine",
		schema: schema, schemaDone: true,
	}
	paths := map[string]string{}
	for _, id := range []string{
		"source-revive", "source-protected", "user-delete", "user-empty",
	} {
		path := filepath.Join(t.TempDir(), id+".jsonl")
		paths[id] = path
		mtime := time.Now().UnixNano()
		require.NoError(t, local.UpsertSession(t.Context(), db.Session{
			ID: id, Project: "project", Machine: "test-machine", Agent: "claude",
			CreatedAt: "2026-07-14T00:00:00Z", FilePath: &path, FileMtime: &mtime,
		}))
	}
	_, err = syncer.Push(t.Context(), false, nil)
	require.NoError(t, err, "initial push")

	store, err := NewStore(t.Context(), pgURL, schema, true)
	require.NoError(t, err)
	defer store.Close()
	for _, id := range []string{"user-delete", "user-empty"} {
		require.NoError(t, store.SoftDeleteSession(t.Context(), id), "PG user trash %s", id)
	}
	sources := make([]db.SessionSourcePath, 0, len(paths))
	for _, path := range paths {
		sources = append(sources, db.SessionSourcePath{
			Agent: "claude", FilePath: path,
		})
	}
	require.NoError(t, local.BaselineActiveSessionSourcePaths(
		t.Context(), "test-machine", sources,
	))
	for id, path := range paths {
		changed, tombstoneErr := local.MarkSessionSourceMissing(
			t.Context(), "test-machine", "claude", id, path,
		)
		require.NoError(t, tombstoneErr)
		require.True(t, changed)
	}
	_, err = syncer.Push(t.Context(), false, nil)
	require.NoError(t, err, "push source-missing state")

	for _, id := range []string{"source-revive", "source-protected"} {
		active, getErr := store.GetSession(t.Context(), id)
		require.NoError(t, getErr)
		require.NotNil(t, active, "%s must remain browsable", id)
		var deleted bool
		var cause sql.NullString
		require.NoError(t, pg.QueryRowContext(t.Context(), `
			SELECT deleted_at IS NOT NULL, deletion_cause
			FROM sessions WHERE id = $1`, id,
		).Scan(&deleted, &cause))
		assert.False(t, deleted)
		assert.False(t, cause.Valid)
	}
	trashed, err := store.ListTrashedSessions(t.Context())
	require.NoError(t, err)
	trashIDs := sessionIDs(trashed)
	assert.NotContains(t, trashIDs, "source-revive")
	assert.NotContains(t, trashIDs, "source-protected")
	assert.Contains(t, trashIDs, "user-delete")
	assert.Contains(t, trashIDs, "user-empty")

	restored, err := store.RestoreSession(t.Context(), "source-protected")
	require.NoError(t, err)
	assert.Zero(t, restored, "a visible session is not in user trash")
	deleted, err := store.DeleteSessionIfTrashed(t.Context(), "source-protected")
	require.NoError(t, err)
	assert.Zero(t, deleted, "a visible session cannot be emptied from trash")
	deleted, err = store.DeleteSessionIfTrashed(t.Context(), "user-delete")
	require.NoError(t, err)
	assert.EqualValues(t, 1, deleted, "ordinary PG user trash remains deletable")

	for _, id := range []string{"source-revive", "user-empty"} {
		path := paths[id]
		mtime := time.Now().UnixNano()
		require.NoError(t, local.UpsertSession(t.Context(), db.Session{
			ID: id, Project: "project", Machine: "test-machine", Agent: "claude",
			CreatedAt: "2026-07-14T00:00:00Z", FilePath: &path, FileMtime: &mtime,
		}), "revive local source %s", id)
	}
	_, err = syncer.Push(t.Context(), false, nil)
	require.NoError(t, err, "push local source revival")

	active, err := store.GetSession(t.Context(), "source-revive")
	require.NoError(t, err)
	require.NotNil(t, active, "recoverable source must become visible after revival")
	var deletedAt sql.NullTime
	var cause sql.NullString
	require.NoError(t, pg.QueryRowContext(t.Context(), `
		SELECT deleted_at, deletion_cause
		FROM sessions WHERE id = 'source-revive'`,
	).Scan(&deletedAt, &cause))
	assert.False(t, deletedAt.Valid)
	assert.False(t, cause.Valid)

	trashed, err = store.ListTrashedSessions(t.Context())
	require.NoError(t, err)
	assert.Contains(t, sessionIDs(trashed), "user-empty",
		"newer PG user trash must survive an older local revival")
	emptied, err := store.EmptyTrash(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, emptied)
	protected, err := store.GetSessionFull(t.Context(), "source-protected")
	require.NoError(t, err)
	assert.NotNil(t, protected,
		"EmptyTrash must not purge a visible session with a missing local source")
}

func TestPushPreservesPGServePermanentDeletes(t *testing.T) {
	t.Parallel()
	const schema = pgPushTestSchema
	pgURL := testPGSchemaURL(t, schema)
	pg, err := Open(t.Context(), pgURL, schema, true)
	require.NoError(t, err, "Open")
	defer pg.Close()

	ctx := t.Context()
	require.NoError(t, EnsureSchema(ctx, pg, schema), "EnsureSchema")

	localDB, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "local.db"))
	require.NoError(t, err, "db.Open")
	defer localDB.Close()

	sync := &Sync{
		pg:         pg,
		local:      localDB,
		machine:    "test-machine",
		schema:     schema,
		schemaDone: true,
	}

	const deleteIfTrashedID = "pg-delete-preserve-001"
	const emptyTrashID = "pg-delete-preserve-002"
	sourceRows := []db.Session{
		{
			ID:               deleteIfTrashedID,
			Project:          "test-proj",
			Machine:          "test-machine",
			Agent:            "claude",
			MessageCount:     1,
			UserMessageCount: 1,
			CreatedAt:        "2026-01-01T00:00:00Z",
		},
		{
			ID:               emptyTrashID,
			Project:          "test-proj",
			Machine:          "test-machine",
			Agent:            "claude",
			MessageCount:     1,
			UserMessageCount: 1,
			CreatedAt:        "2026-01-01T00:00:01Z",
		},
	}
	for _, sess := range sourceRows {
		require.NoError(t, localDB.UpsertSession(t.Context(), sess),
			"UpsertSession "+sess.ID)
		require.NoError(t, localDB.InsertMessages(t.Context(), []db.Message{{
			SessionID:     sess.ID,
			Ordinal:       0,
			Role:          "user",
			Content:       sess.ID,
			ContentLength: len(sess.ID),
		}}), "InsertMessages "+sess.ID)
	}

	_, err = sync.Push(ctx, false, nil)
	require.NoError(t, err, "Push before PG permanent deletes")

	store, err := NewStore(t.Context(), pgURL, schema, true)
	require.NoError(t, err, "NewStore")
	defer store.Close()

	require.NoError(t, store.SoftDeleteSession(t.Context(), deleteIfTrashedID),
		"SoftDeleteSession deleteIfTrashedID")
	deleted, err := store.DeleteSessionIfTrashed(t.Context(), deleteIfTrashedID)
	require.NoError(t, err, "DeleteSessionIfTrashed")
	assert.EqualValues(t, 1, deleted)

	deletedCount, err := store.SoftDeleteSessions(t.Context(), []string{emptyTrashID})
	require.NoError(t, err, "SoftDeleteSessions")
	assert.Equal(t, 1, deletedCount)
	emptied, err := store.EmptyTrash(t.Context())
	require.NoError(t, err, "EmptyTrash")
	assert.Equal(t, 1, emptied)

	for _, sess := range sourceRows {
		updated := sess
		updated.MessageCount = 2
		require.NoError(t, localDB.UpsertSession(t.Context(), updated),
			"UpsertSession updated "+sess.ID)
		require.NoError(t, localDB.ReplaceSessionMessages(t.Context(), sess.ID, []db.Message{
			{
				SessionID:     sess.ID,
				Ordinal:       0,
				Role:          "user",
				Content:       sess.ID + "-updated",
				ContentLength: len(sess.ID + "-updated"),
			},
			{
				SessionID:     sess.ID,
				Ordinal:       1,
				Role:          "assistant",
				Content:       "reply",
				ContentLength: len("reply"),
			},
		}), "ReplaceSessionMessages "+sess.ID)
	}

	_, err = sync.Push(ctx, true, nil)
	require.NoError(t, err, "full Push after PG permanent deletes")

	for _, sessionID := range []string{deleteIfTrashedID, emptyTrashID} {
		var count int
		require.NoError(t, pg.QueryRowContext(t.Context(),
			`SELECT COUNT(*) FROM sessions WHERE id = $1`,
			sessionID,
		).Scan(&count), "count deleted session "+sessionID)
		assert.Zero(t, count, "permanently deleted session should stay absent")
	}

	var excludedCount int
	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM excluded_sessions
		 WHERE id IN ($1, $2)`,
		deleteIfTrashedID, emptyTrashID,
	).Scan(&excludedCount), "count pg excluded sessions")
	assert.Equal(t, 2, excludedCount)
}

func TestPushPurgesRowsForPGExcludedSessions(t *testing.T) {
	t.Parallel()
	const schema = pgPushTestSchema
	pgURL := testPGSchemaURL(t, schema)
	pg, err := Open(t.Context(), pgURL, schema, true)
	require.NoError(t, err, "Open")
	defer pg.Close()

	ctx := t.Context()
	require.NoError(t, EnsureSchema(ctx, pg, schema), "EnsureSchema")

	localDB, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "local.db"))
	require.NoError(t, err, "db.Open")
	defer localDB.Close()

	sync := &Sync{
		pg:         pg,
		local:      localDB,
		machine:    "test-machine",
		schema:     schema,
		schemaDone: true,
	}

	const sessionID = "pg-excluded-purge-001"
	sess := db.Session{
		ID:               sessionID,
		Project:          "test-proj",
		Machine:          "test-machine",
		Agent:            "claude",
		MessageCount:     1,
		UserMessageCount: 1,
		CreatedAt:        "2026-01-01T00:00:00Z",
	}
	require.NoError(t, localDB.UpsertSession(t.Context(), sess), "UpsertSession")
	require.NoError(t, localDB.InsertMessages(t.Context(), []db.Message{{
		SessionID:     sessionID,
		Ordinal:       0,
		Role:          "user",
		Content:       "hello",
		ContentLength: len("hello"),
	}}), "InsertMessages")

	_, err = sync.Push(ctx, false, nil)
	require.NoError(t, err, "initial Push")

	_, err = pg.ExecContext(ctx, `INSERT INTO commit_links (session_id,sha,branch,subject,repository,message_ordinal,call_index,tool_use_id,committed_at,turn_ordinal,turn_text,project,retained) VALUES ($1,'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa','','','',0,-1,'','',0,'prompt','',false),($1,'bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb','','','',-1,-1,'','',NULL,'','',true)`, sessionID)
	require.NoError(t, err)
	_, err = pg.ExecContext(t.Context(),
		`INSERT INTO excluded_sessions (id) VALUES ($1)`,
		sessionID,
	)
	require.NoError(t, err, "insert excluded session")

	updated := sess
	updated.MessageCount = 2
	require.NoError(t, localDB.UpsertSession(t.Context(), updated), "update local session")
	require.NoError(t, localDB.ReplaceSessionMessages(t.Context(), sessionID, []db.Message{
		{
			SessionID:     sessionID,
			Ordinal:       0,
			Role:          "user",
			Content:       "hello updated",
			ContentLength: len("hello updated"),
		},
		{
			SessionID:     sessionID,
			Ordinal:       1,
			Role:          "assistant",
			Content:       "reply",
			ContentLength: len("reply"),
		},
	}), "ReplaceSessionMessages")

	res, err := sync.Push(ctx, true, nil)
	require.NoError(t, err, "full Push with excluded row")
	assert.Zero(t, res.SessionsPushed)

	var count int
	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM sessions WHERE id = $1`,
		sessionID,
	).Scan(&count), "count purged session")
	assert.Zero(t, count, "excluded session row should be purged")
	var retained int
	require.NoError(t, pg.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE NOT retained), count(*) FILTER (WHERE retained) FROM commit_links WHERE session_id=$1`, sessionID).Scan(&count, &retained))
	assert.Zero(t, count)
	assert.Equal(t, 1, retained)

}

func TestPushSessionSkipsPGExcludedSession(t *testing.T) {
	t.Parallel()
	const schema = pgPushTestSchema
	pgURL := testPGSchemaURL(t, schema)
	pg, err := Open(t.Context(), pgURL, schema, true)
	require.NoError(t, err, "Open")
	defer pg.Close()

	ctx := t.Context()
	require.NoError(t, EnsureSchema(ctx, pg, schema), "EnsureSchema")

	localDB, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "local.db"))
	require.NoError(t, err, "db.Open")
	defer localDB.Close()

	sync := &Sync{
		pg:         pg,
		local:      localDB,
		machine:    "test-machine",
		schema:     schema,
		schemaDone: true,
	}

	const sessionID = "pg-excluded-push-session-001"
	_, err = pg.ExecContext(t.Context(),
		`INSERT INTO excluded_sessions (id) VALUES ($1)`,
		sessionID,
	)
	require.NoError(t, err, "insert excluded session")

	tx, err := pg.BeginTx(ctx, nil)
	require.NoError(t, err, "BeginTx")
	markerID, err := sync.pushMarkerID(t.Context())
	require.NoError(t, err, "pushMarkerID")
	err = sync.pushSession(ctx, tx, db.Session{
		ID:        sessionID,
		Project:   "test-proj",
		Machine:   "test-machine",
		Agent:     "claude",
		CreatedAt: "2026-01-01T00:00:00Z",
	}, markerID, nil)
	require.ErrorIs(t, err, errSessionExcluded)
	require.NoError(t, tx.Rollback(), "Rollback")

	var count int
	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM sessions WHERE id = $1`,
		sessionID,
	).Scan(&count), "count skipped session")
	assert.Zero(t, count)
}

func TestPushUpdatesSourceCurationFieldsWithoutPGOverride(t *testing.T) {
	t.Parallel()
	const schema = pgPushTestSchema
	pgURL := testPGSchemaURL(t, schema)
	pg, err := Open(t.Context(), pgURL, schema, true)
	require.NoError(t, err, "Open")
	defer pg.Close()

	ctx := t.Context()
	require.NoError(t, EnsureSchema(ctx, pg, schema), "EnsureSchema")

	localDB, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "local.db"))
	require.NoError(t, err, "db.Open")
	defer localDB.Close()

	sync := &Sync{
		pg:         pg,
		local:      localDB,
		machine:    "test-machine",
		schema:     schema,
		schemaDone: true,
	}

	const renamedID = "pg-source-curation-rename-001"
	sourceNameOne := "Source name one"
	sourceNameTwo := "Source name two"
	renamed := db.Session{
		ID:               renamedID,
		Project:          "test-proj",
		Machine:          "test-machine",
		Agent:            "claude",
		MessageCount:     1,
		UserMessageCount: 1,
		CreatedAt:        "2026-01-01T00:00:00Z",
	}
	require.NoError(t, localDB.UpsertSession(t.Context(), renamed), "UpsertSession renamed")
	require.NoError(t, localDB.RenameSession(t.Context(), renamedID, &sourceNameOne),
		"RenameSession renamed initial source name")
	require.NoError(t, localDB.InsertMessages(t.Context(), []db.Message{{
		SessionID:     renamedID,
		Ordinal:       0,
		Role:          "user",
		Content:       renamedID,
		ContentLength: len(renamedID),
	}}), "InsertMessages renamed")

	const restoredID = "pg-source-curation-restore-001"
	restored := db.Session{
		ID:               restoredID,
		Project:          "test-proj",
		Machine:          "test-machine",
		Agent:            "claude",
		MessageCount:     1,
		UserMessageCount: 1,
		CreatedAt:        "2026-01-01T00:00:01Z",
	}
	require.NoError(t, localDB.UpsertSession(t.Context(), restored), "UpsertSession restored")
	require.NoError(t, localDB.InsertMessages(t.Context(), []db.Message{{
		SessionID:     restoredID,
		Ordinal:       0,
		Role:          "user",
		Content:       restoredID,
		ContentLength: len(restoredID),
	}}), "InsertMessages restored")
	require.NoError(t, localDB.SoftDeleteSession(t.Context(), restoredID),
		"SoftDeleteSession restored")

	_, err = sync.Push(ctx, false, nil)
	require.NoError(t, err, "Push initial source curation")

	require.NoError(t, localDB.RenameSession(t.Context(), renamedID, &sourceNameTwo),
		"RenameSession renamed source update")
	restoredCount, err := localDB.RestoreSession(t.Context(), restoredID)
	require.NoError(t, err, "RestoreSession restoredID")
	assert.EqualValues(t, 1, restoredCount)

	_, err = sync.Push(ctx, false, nil)
	require.NoError(t, err, "Push source curation update")

	var gotDisplayName sql.NullString
	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT display_name FROM sessions WHERE id = $1`,
		renamedID,
	).Scan(&gotDisplayName), "read renamed display_name")
	require.True(t, gotDisplayName.Valid, "display_name should remain populated")
	assert.Equal(t, sourceNameTwo, gotDisplayName.String)

	var deletedAt sql.NullTime
	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT deleted_at FROM sessions WHERE id = $1`,
		restoredID,
	).Scan(&deletedAt), "read restored deleted_at")
	assert.False(t, deletedAt.Valid, "source restore should clear deleted_at")
}

func TestPushPreservesLegacyPGCurationWithoutSourceBaseline(t *testing.T) {
	t.Parallel()
	const schema = pgPushTestSchema
	pgURL := testPGSchemaURL(t, schema)
	pg, err := Open(t.Context(), pgURL, schema, true)
	require.NoError(t, err, "Open")
	defer pg.Close()

	ctx := t.Context()
	require.NoError(t, EnsureSchema(ctx, pg, schema), "EnsureSchema")

	localDB, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "local.db"))
	require.NoError(t, err, "db.Open")
	defer localDB.Close()

	sync := &Sync{
		pg:         pg,
		local:      localDB,
		machine:    "test-machine",
		schema:     schema,
		schemaDone: true,
	}

	const renamedID = "pg-legacy-curation-rename-001"
	sourceNameOne := "Source name one"
	sourceNameTwo := "Source name two"
	renamed := db.Session{
		ID:               renamedID,
		Project:          "test-proj",
		Machine:          "test-machine",
		Agent:            "claude",
		MessageCount:     1,
		UserMessageCount: 1,
		CreatedAt:        "2026-01-01T00:00:00Z",
	}
	require.NoError(t, localDB.UpsertSession(t.Context(), renamed), "UpsertSession renamed")
	require.NoError(t, localDB.RenameSession(t.Context(), renamedID, &sourceNameOne),
		"RenameSession renamed initial source name")
	require.NoError(t, localDB.InsertMessages(t.Context(), []db.Message{{
		SessionID:     renamedID,
		Ordinal:       0,
		Role:          "user",
		Content:       renamedID,
		ContentLength: len(renamedID),
	}}), "InsertMessages renamed")

	const trashedID = "pg-legacy-curation-trash-001"
	trashed := db.Session{
		ID:               trashedID,
		Project:          "test-proj",
		Machine:          "test-machine",
		Agent:            "claude",
		MessageCount:     1,
		UserMessageCount: 1,
		CreatedAt:        "2026-01-01T00:00:01Z",
	}
	require.NoError(t, localDB.UpsertSession(t.Context(), trashed), "UpsertSession trashed")
	require.NoError(t, localDB.InsertMessages(t.Context(), []db.Message{{
		SessionID:     trashedID,
		Ordinal:       0,
		Role:          "user",
		Content:       trashedID,
		ContentLength: len(trashedID),
	}}), "InsertMessages trashed")

	_, err = sync.Push(ctx, false, nil)
	require.NoError(t, err, "Push initial legacy source rows")

	pgName := "PG curated name"
	_, err = pg.ExecContext(t.Context(),
		`UPDATE sessions
		 SET display_name = $2,
		     source_display_name = NULL
		 WHERE id = $1`,
		renamedID, pgName,
	)
	require.NoError(t, err, "simulate legacy PG rename")

	_, err = pg.ExecContext(t.Context(),
		`UPDATE sessions
		 SET deleted_at = NOW(),
		     source_deleted_at = NULL
		 WHERE id = $1`,
		trashedID,
	)
	require.NoError(t, err, "simulate legacy PG trash")

	require.NoError(t, localDB.RenameSession(t.Context(), renamedID, &sourceNameTwo),
		"RenameSession renamed source update")

	_, err = sync.Push(ctx, false, nil)
	require.NoError(t, err, "Push legacy source curation update")

	var gotDisplayName sql.NullString
	var gotSourceDisplayName sql.NullString
	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT display_name, source_display_name
		 FROM sessions WHERE id = $1`,
		renamedID,
	).Scan(&gotDisplayName, &gotSourceDisplayName),
		"read renamed legacy curation state")
	require.True(t, gotDisplayName.Valid, "legacy display_name should remain populated")
	assert.Equal(t, pgName, gotDisplayName.String)
	require.True(t, gotSourceDisplayName.Valid,
		"legacy source_display_name should capture the source baseline")
	assert.Equal(t, sourceNameTwo, gotSourceDisplayName.String)

	var deletedAt sql.NullTime
	var sourceDeletedAt sql.NullTime
	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT deleted_at, source_deleted_at
		 FROM sessions WHERE id = $1`,
		trashedID,
	).Scan(&deletedAt, &sourceDeletedAt),
		"read trashed legacy curation state")
	assert.True(t, deletedAt.Valid,
		"legacy PG delete should remain in place without a source baseline")
	assert.False(t, sourceDeletedAt.Valid,
		"active source row should keep a null source_deleted_at baseline")
}

// TestPushSyncsUsageEventsForZeroMessageSession verifies that a session
// carrying token/cost accounting as a usage_event but no transcript
// messages still has its usage_event pushed to PG. This is the shape of a
// hermes state.db-only session: parseHermesStateSession emits a single
// usage_event (model + tokens) with MessageCount 0. The session row (and
// its aggregate token columns) pushes via pushSession, but pushMessages
// must not skip usage_event syncing just because the message count is 0 --
// otherwise the dashboard shows tokens with a $0 cost.
func TestPushSyncsUsageEventsForZeroMessageSession(t *testing.T) {
	t.Parallel()
	const schema = pgPushTestSchema
	pgURL := testPGSchemaURL(t, schema)
	pg, err := Open(t.Context(), pgURL, schema, true)
	require.NoError(t, err, "Open")
	defer pg.Close()

	ctx := t.Context()
	require.NoError(t, EnsureSchema(ctx, pg, schema), "EnsureSchema")

	localDB, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "local.db"))
	require.NoError(t, err, "db.Open")
	defer localDB.Close()

	sync := &Sync{
		pg:         pg,
		local:      localDB,
		machine:    "test-machine",
		schema:     schema,
		schemaDone: true,
	}

	const sessID = "hermes:zero-msg-001"
	started := "2026-05-26T10:00:00Z"
	sess := db.Session{
		ID:                   sessID,
		Project:              "hermes-proj",
		Machine:              "test-machine",
		Agent:                "hermes",
		MessageCount:         0,
		StartedAt:            &started,
		CreatedAt:            started,
		TotalOutputTokens:    500000,
		HasTotalOutputTokens: true,
	}
	require.NoError(t, localDB.UpsertSession(t.Context(), sess), "UpsertSession")

	// gpt-5.5 usage event with NULL cost so it is priced from the catalog.
	usage := db.UsageEvent{
		SessionID:    sessID,
		Source:       "session",
		Model:        "gpt-5.5",
		InputTokens:  1000000,
		OutputTokens: 500000,
		Cost:         nil,
		OccurredAt:   started,
		DedupKey:     "session:" + sessID,
	}
	require.NoError(t, localDB.ReplaceSessionUsageEvents(t.Context(), sessID, []db.UsageEvent{usage}), "ReplaceSessionUsageEvents")

	_, err = sync.Push(ctx, false, nil)
	require.NoError(t, err, "Push")

	// The usage_event must reach PG even though the session has no messages.
	var pgUsageCount int
	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM usage_events WHERE session_id = $1`,
		sessID,
	).Scan(&pgUsageCount), "count pg usage_events")
	assert.Equal(t, 1, pgUsageCount,
		"usage_event for a zero-message session was not pushed")

	// And the read side prices it from the gpt-5.5 catalog rate:
	// input 5/Mtok, output 30/Mtok -> 1.0*5 + 0.5*30 = 20.
	store, err := NewStore(t.Context(), pgURL, schema, true)
	require.NoError(t, err, "NewStore")
	defer store.Close()

	result, err := store.GetDailyUsage(ctx, db.UsageFilter{
		From:     "2026-05-26",
		To:       "2026-05-26",
		Timezone: "UTC",
	})
	require.NoError(t, err, "GetDailyUsage")
	assert.Equal(t, money.MustParseDollars("20"), result.Totals.TotalCost,
		"gpt-5.5 usage should be priced from the catalog")

	_, err = pg.ExecContext(ctx, `UPDATE sessions SET updated_at='2000-01-01T00:00:00Z' WHERE id=$1`, sessID)
	require.NoError(t, err)
	var before time.Time
	require.NoError(t, pg.QueryRowContext(ctx, "SELECT updated_at FROM sessions WHERE id=$1", sessID).Scan(&before))

	// Change only accounting, leaving the zero-message session's metadata intact.
	usage.OutputTokens = 600000
	require.NoError(t, localDB.ReplaceSessionUsageEvents(t.Context(), sessID, []db.UsageEvent{usage}))
	pushed, err := sync.Push(ctx, true, nil)
	require.NoError(t, err)
	require.Zero(t, pushed.Errors)
	var outputTokens int
	require.NoError(t, pg.QueryRowContext(ctx,
		"SELECT output_tokens FROM usage_events WHERE session_id=$1", sessID,
	).Scan(&outputTokens))
	assert.Equal(t, 600000, outputTokens, "full push must replace changed usage without messages")
	var after time.Time
	require.NoError(t, pg.QueryRowContext(ctx, "SELECT updated_at FROM sessions WHERE id=$1", sessID).Scan(&after))
	assert.True(t, after.After(before), "full push of changed usage must advance updated_at and wake remote session viewers")
}

func TestPushSyncsCursorUsageEventsIntoPGDailyUsage(t *testing.T) {
	t.Parallel()
	const schema = pgPushTestSchema
	pgURL := testPGSchemaURL(t, schema)
	pg, err := Open(t.Context(), pgURL, schema, true)
	require.NoError(t, err, "Open")
	defer pg.Close()

	ctx := t.Context()
	require.NoError(t, EnsureSchema(ctx, pg, schema), "EnsureSchema")

	localDB, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "sessions.db"))
	require.NoError(t, err, "open local db")
	defer localDB.Close()
	require.NoError(t, localDB.UpsertModelPricing([]db.ModelPricing{{
		ModelPattern:         "claude-4.6-opus-high-thinking",
		InputPerMTok:         money.MustParseDollars("5.0"),
		OutputPerMTok:        money.MustParseDollars("25.0"),
		CacheCreationPerMTok: money.MustParseDollars("6.25"),
		CacheReadPerMTok:     money.MustParseDollars("0.5"),
	}}), "UpsertModelPricing")
	require.NoError(t, localDB.InsertCursorUsageEvents(t.Context(), []db.CursorUsageEvent{{
		OccurredAt:       "2026-05-14T10:05:00Z",
		Model:            "claude-4.6-opus-high-thinking",
		Kind:             "USAGE_EVENT_KIND_USAGE_BASED",
		InputTokens:      1234,
		OutputTokens:     567,
		CacheWriteTokens: 12,
		CacheReadTokens:  34,
		Charged:          money.MustParseDollars("0.1566"),
		CursorTokenFee:   money.MustParseDollars("0.0332"),
		UserID:           "152683922",
		UserEmail:        "member@example.com",
		IsHeadless:       false,
	}}), "InsertCursorUsageEvents")

	sync := &Sync{
		local:      localDB,
		pg:         pg,
		machine:    "test-machine",
		schema:     schema,
		schemaDone: true,
	}

	_, err = sync.Push(ctx, false, nil)
	require.NoError(t, err, "Push")

	assert.Equal(t, 1, pgTableCount(t, ctx, pg, "cursor_usage_events"))

	store, err := NewStore(t.Context(), pgURL, schema, true)
	require.NoError(t, err, "NewStore")
	defer store.Close()

	result, err := store.GetDailyUsage(ctx, db.UsageFilter{
		From:       "2026-05-14",
		To:         "2026-05-14",
		Timezone:   "UTC",
		Breakdowns: true,
	})
	require.NoError(t, err, "GetDailyUsage")
	require.Len(t, result.Daily, 1, "daily entries")
	assert.Equal(t, 1234, result.Daily[0].InputTokens)
	assert.Equal(t, 567, result.Daily[0].OutputTokens)
	assert.Equal(t, 12, result.Daily[0].CacheCreationTokens)
	assert.Equal(t, 34, result.Daily[0].CacheReadTokens)
	assert.Equal(t, money.MustParseDollars("0.1566"), result.Daily[0].TotalCost)
	assert.Empty(t, result.Projects, "cursor-only usage should not emit project identities")
	assert.NotContains(t, result.Projects, "")
	assert.Equal(t, 0, result.SessionCounts.Total)
	assert.Empty(t, result.SessionCounts.ByAgent)
	assert.Empty(t, result.SessionCounts.ByProject)
	require.Len(t, result.Daily[0].AgentBreakdowns, 1)
	assert.Equal(t, "cursor", result.Daily[0].AgentBreakdowns[0].Agent)
}

func TestPushCursorUsageEventsDedupsAfterLegacyMoneyMigration(t *testing.T) {
	t.Parallel()
	pgURL := testPGURL(t)

	const schema = "agentsview_cursor_usage_money_migration_push_test"
	pg, err := Open(t.Context(), pgURL, schema, true)
	require.NoError(t, err, "Open")
	defer pg.Close()

	ctx := t.Context()
	_, err = pg.ExecContext(t.Context(), `DROP SCHEMA IF EXISTS `+schema+` CASCADE`)
	require.NoError(t, err, "drop schema")
	require.NoError(t, EnsureSchema(ctx, pg, schema), "EnsureSchema")

	_, err = pg.ExecContext(ctx, `
		ALTER TABLE cursor_usage_events
			ALTER COLUMN charged_microdollars TYPE DOUBLE PRECISION
			USING charged_microdollars / 10000.0;
		ALTER TABLE cursor_usage_events
			RENAME COLUMN charged_microdollars TO charged_cents;
		ALTER TABLE cursor_usage_events
			ALTER COLUMN cursor_token_fee_microdollars TYPE DOUBLE PRECISION
			USING cursor_token_fee_microdollars / 10000.0;
		ALTER TABLE cursor_usage_events
			RENAME COLUMN cursor_token_fee_microdollars TO cursor_token_fee;
	`)
	require.NoError(t, err, "restore legacy Cursor money columns")
	legacyTimestamp, err := time.Parse(
		time.RFC3339Nano, "2026-05-14T10:05:00.123456789Z",
	)
	require.NoError(t, err)
	_, err = pg.ExecContext(ctx, `
		INSERT INTO cursor_usage_events (
			occurred_at, model, kind,
			input_tokens, output_tokens,
			cache_write_tokens, cache_read_tokens,
			charged_cents, cursor_token_fee,
			user_id, user_email, is_headless, dedup_key
		) VALUES (
			$1,
			'claude-4.6-opus-high-thinking',
			'USAGE_EVENT_KIND_USAGE_BASED',
			1234, 567, 12, 34,
			15.66001, 3.32001,
			'152683922', 'member@example.com', false,
			'legacy-fractional-cent-key'
		)`, legacyTimestamp)
	require.NoError(t, err, "seed legacy Cursor usage")
	require.NoError(t, EnsureSchema(ctx, pg, schema),
		"migrate legacy Cursor money")

	localDB, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "sessions.db"))
	require.NoError(t, err, "open local db")
	defer localDB.Close()
	require.NoError(t, localDB.InsertCursorUsageEvents(t.Context(), []db.CursorUsageEvent{{
		OccurredAt:       "2026-05-14T10:05:00.123456789Z",
		Model:            "claude-4.6-opus-high-thinking",
		Kind:             "USAGE_EVENT_KIND_USAGE_BASED",
		InputTokens:      1234,
		OutputTokens:     567,
		CacheWriteTokens: 12,
		CacheReadTokens:  34,
		Charged:          money.MustParseDollars("0.1566"),
		CursorTokenFee:   money.MustParseDollars("0.0332"),
		UserID:           "152683922",
		UserEmail:        "member@example.com",
	}}), "insert refetched local Cursor usage")

	sync := &Sync{
		local: localDB, pg: pg, machine: "test-machine",
		schema: schema, schemaDone: true,
	}
	_, err = sync.Push(ctx, false, nil)
	require.NoError(t, err, "Push")

	assert.Equal(t, 1, pgTableCount(t, ctx, pg, "cursor_usage_events"),
		"refetched quantized event must not duplicate its migrated PG row")
}

func TestPushCursorUsageEventsPreservesRowsFromOtherMachines(t *testing.T) {
	t.Parallel()
	const schema = pgPushTestSchema
	pgURL := testPGSchemaURL(t, schema)
	pg, err := Open(t.Context(), pgURL, schema, true)
	require.NoError(t, err, "Open")
	defer pg.Close()

	ctx := t.Context()
	require.NoError(t, EnsureSchema(ctx, pg, schema), "EnsureSchema")

	_, err = pg.ExecContext(ctx, `
		INSERT INTO cursor_usage_events (
			occurred_at, model, kind,
			input_tokens, output_tokens,
			cache_write_tokens, cache_read_tokens,
			charged_microdollars, cursor_token_fee_microdollars,
			user_id, user_email, is_headless, dedup_key
		) VALUES (
			'2026-05-14T09:05:00Z'::timestamptz,
			'claude-4.6-opus-high-thinking',
			'USAGE_EVENT_KIND_USAGE_BASED',
			10, 20, 0, 30,
			12500, 2500,
			'other-user', 'other@example.com', false, 'other-machine-row'
		)`)
	require.NoError(t, err, "seed existing pg row")

	localDB, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "sessions.db"))
	require.NoError(t, err, "open local db")
	defer localDB.Close()
	require.NoError(t, localDB.InsertCursorUsageEvents(t.Context(), []db.CursorUsageEvent{{
		OccurredAt:       "2026-05-14T10:05:00Z",
		Model:            "claude-4.6-opus-high-thinking",
		Kind:             "USAGE_EVENT_KIND_USAGE_BASED",
		InputTokens:      1234,
		OutputTokens:     567,
		CacheWriteTokens: 12,
		CacheReadTokens:  34,
		Charged:          money.MustParseDollars("0.1566"),
		CursorTokenFee:   money.MustParseDollars("0.0332"),
		UserID:           "152683922",
		UserEmail:        "member@example.com",
		IsHeadless:       false,
		DedupKey:         "local-machine-row",
	}}), "InsertCursorUsageEvents")

	sync := &Sync{
		local:      localDB,
		pg:         pg,
		machine:    "test-machine",
		schema:     schema,
		schemaDone: true,
	}

	_, err = sync.Push(ctx, false, nil)
	require.NoError(t, err, "Push")

	assert.Equal(t, 2, pgTableCount(t, ctx, pg, "cursor_usage_events"))
}

// An incremental push sends only the Cursor rows added since the last one;
// a full push sends them all again.
func TestPushSendsOnlyNewCursorUsageEvents(t *testing.T) {
	t.Parallel()
	const schema = pgPushTestSchema
	pgURL := testPGSchemaURL(t, schema)
	pg, err := Open(t.Context(), pgURL, schema, true)
	require.NoError(t, err, "Open")
	defer pg.Close()

	ctx := t.Context()
	require.NoError(t, EnsureSchema(ctx, pg, schema), "EnsureSchema")

	localDB, err := db.Open(ctx, filepath.Join(t.TempDir(), "sessions.db"))
	require.NoError(t, err, "open local db")
	defer localDB.Close()
	event := func(dedupKey string) []db.CursorUsageEvent {
		return []db.CursorUsageEvent{{
			OccurredAt: "2026-05-14T10:05:00Z", Model: "claude-4.6-opus-high-thinking",
			Kind: "USAGE_EVENT_KIND_USAGE_BASED", InputTokens: 1234, OutputTokens: 567,
			Charged: money.MustParseDollars("0.1566"), DedupKey: dedupKey,
		}}
	}
	pgDedupKeys := func() []string {
		rows, err := pg.QueryContext(ctx, `SELECT dedup_key FROM cursor_usage_events ORDER BY dedup_key`)
		require.NoError(t, err)
		defer rows.Close()
		var keys []string
		for rows.Next() {
			var key string
			require.NoError(t, rows.Scan(&key))
			keys = append(keys, key)
		}
		require.NoError(t, rows.Err())
		return keys
	}
	sync := &Sync{
		local:      localDB,
		pg:         pg,
		machine:    "test-machine",
		schema:     schema,
		schemaDone: true,
	}

	require.NoError(t, localDB.InsertCursorUsageEvents(ctx, event("first")))
	_, err = sync.Push(ctx, false, nil)
	require.NoError(t, err, "first push")
	// A row the target lost stays lost until a full push, which shows the
	// next incremental push did not resend it.
	_, err = pg.ExecContext(ctx, `DELETE FROM cursor_usage_events`)
	require.NoError(t, err)

	require.NoError(t, localDB.InsertCursorUsageEvents(ctx, event("second")))
	_, err = sync.Push(ctx, false, nil)
	require.NoError(t, err, "incremental push")
	assert.Equal(t, []string{"second"}, pgDedupKeys())

	_, err = sync.Push(ctx, true, nil)
	require.NoError(t, err, "full push")
	assert.Equal(t, []string{"first", "second"}, pgDedupKeys())

	// A rebuild renumbers local ids under a new database generation, so an
	// id recorded under another generation sends every row again.
	_, err = pg.ExecContext(ctx, `DELETE FROM cursor_usage_events`)
	require.NoError(t, err)
	_, err = pg.ExecContext(ctx, `UPDATE sync_metadata SET value = '2:rebuilt-away'
		WHERE key LIKE 'cursor_usage_max_id:%'`)
	require.NoError(t, err)
	_, err = sync.Push(ctx, false, nil)
	require.NoError(t, err, "push after a rebuild")
	assert.Equal(t, []string{"first", "second"}, pgDedupKeys())
}

// checkIsSystem asserts that PG contains exactly wantTotal rows for the
// session with ordinals 0..wantTotal-1, and that each row's is_system
// matches wantSystem. Tracking the exact ordinal set prevents false
// positives from wrong-but-equal-count row sets.
func checkIsSystem(
	t *testing.T,
	pg *sql.DB,
	sessID string,
	wantSystem map[int]bool,
	wantTotal int,
) {
	t.Helper()
	rows, err := pg.QueryContext(t.Context(),
		`SELECT ordinal, is_system FROM messages
		 WHERE session_id = $1 ORDER BY ordinal`,
		sessID,
	)
	require.NoError(t, err, "querying PG messages")
	defer rows.Close()
	seen := make(map[int]bool, wantTotal)
	for rows.Next() {
		var ordinal int
		var isSystem bool
		require.NoError(t, rows.Scan(&ordinal, &isSystem), "scanning row")
		seen[ordinal] = true
		want := wantSystem[ordinal]
		assert.Equal(t, want, isSystem, "ordinal %d is_system", ordinal)
	}
	require.NoError(t, rows.Err(), "rows error")
	assert.Len(t, seen, wantTotal,
		"PG has %d message rows for session %s, want %d",
		len(seen), sessID, wantTotal)
	// Verify every expected ordinal was present (no gaps or substitutions).
	for i := range wantTotal {
		assert.True(t, seen[i], "ordinal %d missing from PG messages", i)
	}
}

func assertPGMessageTimestamp(
	t *testing.T,
	pg *sql.DB,
	sessionID string,
	ordinal int,
	want string,
) {
	t.Helper()
	var gotTime sql.NullTime
	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT timestamp FROM messages
		  WHERE session_id = $1 AND ordinal = $2`,
		sessionID, ordinal,
	).Scan(&gotTime), "read pg message timestamp")
	require.True(t, gotTime.Valid, "timestamp should be non-NULL")
	assert.Equal(t, want, FormatISO8601(gotTime.Time))
}

// forgetPushHistory makes the next push look like this archive's first push to
// a database that already holds its sessions, so that push compares
// fingerprints. Clearing only the watermark would force a full push, because
// the saved-state mark shows this archive pushed before.
func forgetPushHistory(t *testing.T, localDB *db.DB) {
	t.Helper()
	require.NoError(t, localDB.SetSyncState(t.Context(), "last_push_at", ""),
		"clearing last_push_at")
	require.NoError(t, localDB.SetSyncState(t.Context(), lastPushBoundaryStateKey, ""),
		"clearing boundary state")
	require.NoError(t, localDB.SetSyncState(t.Context(), pushStateSavedKey, ""),
		"clearing the saved-state mark")
}

func pgMessageCTID(
	t *testing.T,
	pg *sql.DB,
	sessionID string,
	ordinal int,
) string {
	t.Helper()
	var ctid string
	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT ctid::text FROM messages
		  WHERE session_id = $1 AND ordinal = $2`,
		sessionID, ordinal,
	).Scan(&ctid), "read pg message ctid")
	return ctid
}

// TestPushMessagesSanitizesNULBytes verifies that a message whose
// model and source fields carry NUL bytes (observed in production:
// the Antigravity gen_metadata heuristic persisted a raw protobuf
// fragment as the model name) pushes to PG without the whole-session
// rollback caused by SQLSTATE 22021 (invalid byte sequence for
// encoding "UTF8": 0x00). Model and source fields come from
// third-party session files, so the push boundary must be defensive
// regardless of any single parser fix.
func TestPushMessagesSanitizesNULBytes(t *testing.T) {
	t.Parallel()
	const schema = pgPushTestSchema
	pgURL := testPGSchemaURL(t, schema)
	pg, err := Open(t.Context(), pgURL, schema, true)
	require.NoError(t, err, "Open")
	defer pg.Close()

	ctx := t.Context()
	require.NoError(t, EnsureSchema(ctx, pg, schema), "EnsureSchema")

	localDB, err := db.Open(t.Context(),
		filepath.Join(t.TempDir(), "local.db"),
	)
	require.NoError(t, err, "db.Open")
	defer localDB.Close()

	sync := &Sync{
		pg:         pg,
		local:      localDB,
		machine:    "test-machine",
		schema:     schema,
		schemaDone: true,
	}

	// The exact 10-byte protobuf fragment persisted as a model
	// name by the pre-fix Antigravity parser (hex
	// 080020022A0201024001, contains 0x00).
	badModel := "\x08\x00\x20\x02\x2a\x02\x01\x02\x40\x01"

	const sessID = "nul-bytes-001"
	sess := db.Session{
		ID:           sessID,
		Project:      "test-proj",
		Machine:      "test-machine",
		Agent:        "antigravity",
		MessageCount: 1,
		CreatedAt:    "2026-01-01T00:00:00Z",
		Cwd:          "/tmp/with\x00nul",
		GitBranch:    "main\x00",
	}
	require.NoError(t, localDB.UpsertSession(t.Context(), sess), "UpsertSession")

	msgs := []db.Message{{
		SessionID:     sessID,
		Ordinal:       0,
		Role:          "assistant",
		Content:       "thinking summary",
		ContentLength: 16,
		Model:         badModel,
		SourceUUID:    "uuid\x00tail",
	}}
	require.NoError(t, localDB.InsertMessages(t.Context(), msgs), "InsertMessages")

	res, err := sync.Push(ctx, false, nil)
	require.NoError(t, err, "Push")
	assert.Zero(t, res.Errors, "push should report no failed sessions")

	var model, sourceUUID string
	err = pg.QueryRowContext(t.Context(),
		`SELECT model, source_uuid FROM messages
		 WHERE session_id = $1 AND ordinal = 0`, sessID,
	).Scan(&model, &sourceUUID)
	require.NoError(t, err, "querying pushed message")
	assert.Equal(t, sanitizePG(badModel), model, "model stripped of NUL")
	assert.NotContains(t, model, "\x00")
	assert.Equal(t, "uuidtail", sourceUUID, "source_uuid stripped of NUL")

	// Second push with sync state cleared: the local token
	// fingerprint (sanitized, see db.SanitizeUTF8) must match the
	// PG-readback fingerprint despite the NUL bytes still stored
	// locally, so the metadata fast path skips the rewrite. ctid
	// changes on DELETE+reinsert, so an unchanged ctid proves the
	// row was left alone.
	var ctidBefore string
	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT ctid::text FROM messages
		 WHERE session_id = $1 AND ordinal = 0`, sessID,
	).Scan(&ctidBefore), "reading ctid before second push")

	forgetPushHistory(t, localDB)

	res, err = sync.Push(ctx, false, nil)
	require.NoError(t, err, "Push (second)")
	assert.Zero(t, res.Errors, "second push should report no failures")

	var ctidAfter string
	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT ctid::text FROM messages
		 WHERE session_id = $1 AND ordinal = 0`, sessID,
	).Scan(&ctidAfter), "reading ctid after second push")
	assert.Equal(t, ctidBefore, ctidAfter,
		"fast path should skip rewriting a NUL-field session")
}

// TestPushBoundaryStateKeepsOnlyWindowFingerprints verifies an incremental
// push carries forward only fingerprints for sessions in its window, so the
// boundary state stays bounded instead of growing with the whole archive.
func TestPushBoundaryStateKeepsOnlyWindowFingerprints(t *testing.T) {
	t.Parallel()
	const schema = pgPushTestSchema
	pg, err := Open(t.Context(), testPGSchemaURL(t, schema), schema, true)
	require.NoError(t, err, "Open")
	defer pg.Close()
	ctx := t.Context()
	require.NoError(t, EnsureSchema(ctx, pg, schema), "EnsureSchema")

	localDB, err := db.Open(ctx, filepath.Join(t.TempDir(), "local.db"))
	require.NoError(t, err, "db.Open")
	defer localDB.Close()

	sync := &Sync{
		pg: pg, local: localDB, machine: "test-machine",
		schema: schema, schemaDone: true,
	}
	session := func(id string) db.Session {
		return db.Session{
			ID: id, Project: "proj", Machine: "local", Agent: "claude",
			MessageCount: 1, CreatedAt: "2026-01-01T00:00:00Z",
		}
	}
	for _, id := range []string{"window-old", "window-changed"} {
		require.NoError(t, localDB.UpsertSession(ctx, session(id)))
		require.NoError(t, localDB.InsertMessages(ctx, []db.Message{{
			SessionID: id, Role: "user", Content: "hi", ContentLength: 2,
		}}))
	}
	boundaryIDs := func(t *testing.T) []string {
		t.Helper()
		raw, err := sync.effectiveSyncState().GetSyncState(
			ctx, lastPushBoundaryStateKey,
		)
		require.NoError(t, err)
		var state pushBoundaryState
		require.NoError(t, json.Unmarshal([]byte(raw), &state))
		return slices.Sorted(maps.Keys(state.Fingerprints))
	}

	res, err := sync.Push(ctx, false, nil)
	require.NoError(t, err, "first Push")
	require.Equal(t, 2, res.SessionsPushed)
	require.Equal(t, []string{"window-changed", "window-old"}, boundaryIDs(t))

	// Only window-changed moves past the first push's cutoff, so the
	// boundary state must drop window-old's fingerprint instead of
	// carrying it forward.
	changed := session("window-changed")
	changed.MessageCount = 2
	mtime := time.Now().UnixNano()
	changed.FileMtime = &mtime
	require.NoError(t, localDB.UpsertSession(ctx, changed))
	res, err = sync.Push(ctx, false, nil)
	require.NoError(t, err, "second Push")
	assert.Equal(t, 1, res.SessionsPushed)
	assert.Equal(t, []string{"window-changed"}, boundaryIDs(t))
}

// TestPushIncrementalWithOnlyForeignMachineSessions verifies reset detection
// does not misfire when every local session carries a machine value other than
// s.machine (e.g. orphan-copied sessions kept from a previous machine name).
// The push marker, not a per-machine row count, drives reset detection, so the
// second incremental push is a no-op rather than a forced full re-push.
func TestPushIncrementalWithOnlyForeignMachineSessions(t *testing.T) {
	t.Parallel()
	const schema = pgPushTestSchema
	pgURL := testPGSchemaURL(t, schema)
	pg, err := Open(t.Context(), pgURL, schema, true)
	require.NoError(t, err, "Open")
	defer pg.Close()

	ctx := t.Context()
	require.NoError(t, EnsureSchema(ctx, pg, schema), "EnsureSchema")

	localDB, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "local.db"))
	require.NoError(t, err, "db.Open")
	defer localDB.Close()

	sync := &Sync{
		pg:         pg,
		local:      localDB,
		machine:    "new-host",
		schema:     schema,
		schemaDone: true,
	}

	const sessID = "foreign-machine-001"
	sess := db.Session{
		ID:           sessID,
		Project:      "proj",
		Machine:      "old-host",
		Agent:        "claude",
		MessageCount: 1,
		CreatedAt:    "2026-01-01T00:00:00Z",
	}
	require.NoError(t, localDB.UpsertSession(t.Context(), sess), "UpsertSession")
	require.NoError(t, localDB.InsertMessages(t.Context(), []db.Message{{
		SessionID:     sessID,
		Ordinal:       0,
		Role:          "assistant",
		Content:       "hello",
		ContentLength: 5,
	}}), "InsertMessages")

	res, err := sync.Push(ctx, false, nil)
	require.NoError(t, err, "first Push")
	assert.Zero(t, res.Errors, "first push should report no failures")

	var machine string
	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT machine FROM sessions WHERE id = $1`, sessID,
	).Scan(&machine), "reading pushed machine")
	require.Equal(t, "old-host", machine, "source machine preserved")

	var ctidBefore string
	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT ctid::text FROM messages
		 WHERE session_id = $1 AND ordinal = 0`, sessID,
	).Scan(&ctidBefore), "reading ctid before second push")

	// Second incremental push with sync state intact. Reset detection counts
	// machine = "new-host" plus "old-host", finds the row, and the fingerprint
	// fast path skips the session entirely; the unchanged ctid proves the
	// message row was left alone instead of being rewritten by a forced full.
	res, err = sync.Push(ctx, false, nil)
	require.NoError(t, err, "second Push")
	assert.Zero(t, res.Errors, "second push should report no failures")
	assert.Zero(t, res.SessionsPushed,
		"unchanged foreign-machine session should not be re-pushed")

	var ctidAfter string
	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT ctid::text FROM messages
		 WHERE session_id = $1 AND ordinal = 0`, sessID,
	).Scan(&ctidAfter), "reading ctid after second push")
	assert.Equal(t, ctidBefore, ctidAfter,
		"second incremental push must not rewrite the session")
}

// TestPushDetectsResetWhenCompetingMachineRowsExist verifies that a PG reset is
// detected even when another pusher has repopulated rows under a machine value
// this host also writes. The local session carries Machine "remote-host" (as a
// remote host's sessions synced from a remote would); after the first push the PG
// rows and this host's push marker are removed and a competing "remote-host"
// row is inserted, simulating the remote host re-pushing first after a shared
// PG reset. A machine-count check would see the competing row and skip the full
// push, leaving this host's session missing; the push marker is per-pusher, so
// the reset is detected and the session is re-pushed.
func TestPushDetectsResetWhenCompetingMachineRowsExist(t *testing.T) {
	t.Parallel()
	const schema = pgPushTestSchema
	pgURL := testPGSchemaURL(t, schema)
	pg, err := Open(t.Context(), pgURL, schema, true)
	require.NoError(t, err, "Open")
	defer pg.Close()

	ctx := t.Context()
	require.NoError(t, EnsureSchema(ctx, pg, schema), "EnsureSchema")

	localDB, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "local.db"))
	require.NoError(t, err, "db.Open")
	defer localDB.Close()

	sync := &Sync{
		pg:         pg,
		local:      localDB,
		machine:    "this-host",
		schema:     schema,
		schemaDone: true,
	}

	const sessID = "remote-host~sess-1"
	require.NoError(t, localDB.UpsertSession(t.Context(), db.Session{
		ID:           sessID,
		Project:      "proj",
		Machine:      "remote-host",
		Agent:        "claude",
		MessageCount: 1,
		CreatedAt:    "2026-01-01T00:00:00Z",
	}), "UpsertSession")
	require.NoError(t, localDB.InsertMessages(t.Context(), []db.Message{{
		SessionID:     sessID,
		Ordinal:       0,
		Role:          "assistant",
		Content:       "hello",
		ContentLength: 5,
	}}), "InsertMessages")

	res, err := sync.Push(ctx, false, nil)
	require.NoError(t, err, "first Push")
	assert.Zero(t, res.Errors, "first push should report no failures")

	// Simulate a PG reset where the real remote host re-pushed first: drop this
	// host's rows and its push marker, then insert a competing "remote-host"
	// row under a different id.
	_, err = pg.ExecContext(t.Context(), `DELETE FROM sessions WHERE id = $1`, sessID)
	require.NoError(t, err, "delete pushed session")
	_, err = pg.ExecContext(t.Context(),
		`DELETE FROM sync_metadata WHERE key LIKE 'push_marker:%'`,
	)
	require.NoError(t, err, "delete push marker")
	_, err = pg.ExecContext(t.Context(),
		`INSERT INTO sessions (id, machine, project, agent, created_at)
		 VALUES ('remote-host-native-1', 'remote-host', 'proj', 'claude', NOW())`,
	)
	require.NoError(t, err, "insert competing remote-host row")

	res, err = sync.Push(ctx, false, nil)
	require.NoError(t, err, "second Push")
	assert.Zero(t, res.Errors, "second push should report no failures")

	var exists bool
	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT EXISTS (SELECT 1 FROM sessions WHERE id = $1)`, sessID,
	).Scan(&exists), "checking re-pushed session")
	assert.True(t, exists,
		"reset must be detected and this host's session re-pushed")
}

// TestPushMarkerNotWrittenWhenResetRecoveryFails verifies the push marker is
// written only after a push finalizes. When a reset is detected but the
// recovery push fails before finalization, the marker must stay absent so the
// next push re-detects the reset; otherwise the local watermark would remain at
// the old value while PG holds a fresh marker, and reset-lost sessions would be
// skipped indefinitely.
func TestPushMarkerNotWrittenWhenResetRecoveryFails(t *testing.T) {
	t.Parallel()
	const schema = pgPushTestSchema
	pgURL := testPGSchemaURL(t, schema)
	pg, err := Open(t.Context(), pgURL, schema, true)
	require.NoError(t, err, "Open")
	defer pg.Close()

	ctx := t.Context()
	require.NoError(t, EnsureSchema(ctx, pg, schema), "EnsureSchema")

	localDB, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "local.db"))
	require.NoError(t, err, "db.Open")
	defer localDB.Close()

	sync := &Sync{
		pg:         pg,
		local:      localDB,
		machine:    "this-host",
		schema:     schema,
		schemaDone: true,
	}

	const sessID = "reset-recovery-1"
	require.NoError(t, localDB.UpsertSession(t.Context(), db.Session{
		ID:           sessID,
		Project:      "proj",
		Machine:      "this-host",
		Agent:        "claude",
		MessageCount: 1,
		CreatedAt:    "2026-01-01T00:00:00Z",
	}), "UpsertSession")
	require.NoError(t, localDB.InsertMessages(t.Context(), []db.Message{{
		SessionID:     sessID,
		Ordinal:       0,
		Role:          "assistant",
		Content:       "hello",
		ContentLength: 5,
	}}), "InsertMessages")

	res, err := sync.Push(ctx, false, nil)
	require.NoError(t, err, "first Push")
	assert.Zero(t, res.Errors, "first push should report no failures")

	markerCount := func() int {
		var n int
		require.NoError(t, pg.QueryRowContext(t.Context(),
			`SELECT COUNT(*) FROM sync_metadata
			 WHERE key LIKE 'push_marker:%'`,
		).Scan(&n), "counting push markers")
		return n
	}
	require.Equal(t, 1, markerCount(), "marker present after first push")

	// Simulate a PG reset: drop this host's row and marker, keeping the local
	// watermark and boundary state so the session would otherwise be skipped.
	_, err = pg.ExecContext(t.Context(), `DELETE FROM sessions WHERE id = $1`, sessID)
	require.NoError(t, err, "delete pushed session")
	_, err = pg.ExecContext(t.Context(),
		`DELETE FROM sync_metadata WHERE key LIKE 'push_marker:%'`,
	)
	require.NoError(t, err, "delete push marker")
	require.Equal(t, 0, markerCount(), "marker cleared for reset simulation")

	// Sabotage the recovery push so it fails after reset detection but before
	// finalization: drop a model_pricing column syncModelPricing reads. The
	// reset branch re-runs EnsureSchema, but CREATE TABLE IF NOT EXISTS does
	// not re-add a column to an existing table, so the failure persists.
	_, err = pg.ExecContext(t.Context(),
		`ALTER TABLE model_pricing DROP COLUMN cache_read_microdollars_per_mtok`,
	)
	require.NoError(t, err, "drop model_pricing column")

	_, err = sync.Push(ctx, false, nil)
	require.Error(t, err, "recovery push should fail at model pricing sync")
	assert.Equal(t, 0, markerCount(),
		"marker must not be written when recovery push fails")

	// Repair the column; the next push must re-detect the reset (marker still
	// absent) and re-push the session.
	_, err = pg.ExecContext(t.Context(),
		`ALTER TABLE model_pricing
		 ADD COLUMN cache_read_microdollars_per_mtok BIGINT NOT NULL DEFAULT 0`,
	)
	require.NoError(t, err, "restore model_pricing column")

	res, err = sync.Push(ctx, false, nil)
	require.NoError(t, err, "recovery push after repair")
	assert.Zero(t, res.Errors, "repaired push should report no failures")

	var exists bool
	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT EXISTS (SELECT 1 FROM sessions WHERE id = $1)`, sessID,
	).Scan(&exists), "checking re-pushed session")
	assert.True(t, exists, "session must be re-pushed after reset recovery")
	assert.Equal(t, 1, markerCount(), "marker restored after successful push")
}

// TestPushUpdatesSentinelMachineWhenSyncMachineChanges verifies that a session
// stored with the "local" sentinel machine is re-pushed under the new fallback
// when Sync.machine changes, rather than being skipped by a fingerprint that
// ignored the resolved machine. The second push clears the local watermark so
// the session is re-evaluated; without the resolved machine in the fingerprint
// it would match and be skipped, leaving PG with the stale machine name.
func TestPushUpdatesSentinelMachineWhenSyncMachineChanges(t *testing.T) {
	t.Parallel()
	const schema = pgPushTestSchema
	pgURL := testPGSchemaURL(t, schema)
	pg, err := Open(t.Context(), pgURL, schema, true)
	require.NoError(t, err, "Open")
	defer pg.Close()

	ctx := t.Context()
	require.NoError(t, EnsureSchema(ctx, pg, schema), "EnsureSchema")

	localDB, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "local.db"))
	require.NoError(t, err, "db.Open")
	defer localDB.Close()

	sync := &Sync{
		pg:         pg,
		local:      localDB,
		machine:    "host-a",
		schema:     schema,
		schemaDone: true,
	}

	const sessID = "sentinel-machine-1"
	require.NoError(t, localDB.UpsertSession(t.Context(), db.Session{
		ID:           sessID,
		Project:      "proj",
		Machine:      "local",
		Agent:        "claude",
		MessageCount: 1,
		CreatedAt:    "2026-01-01T00:00:00Z",
	}), "UpsertSession")
	require.NoError(t, localDB.InsertMessages(t.Context(), []db.Message{{
		SessionID:     sessID,
		Ordinal:       0,
		Role:          "assistant",
		Content:       "hello",
		ContentLength: 5,
	}}), "InsertMessages")

	res, err := sync.Push(ctx, false, nil)
	require.NoError(t, err, "first Push")
	assert.Zero(t, res.Errors, "first push should report no failures")

	machine := func() string {
		var m string
		require.NoError(t, pg.QueryRowContext(t.Context(),
			`SELECT machine FROM sessions WHERE id = $1`, sessID,
		).Scan(&m), "reading machine")
		return m
	}
	require.Equal(t, "host-a", machine(), "sentinel pushed under host-a")

	// Rename: change the fallback machine and re-evaluate the session by
	// clearing the watermark, mirroring any path that re-lists it.
	sync.machine = "host-b"
	require.NoError(t, localDB.SetSyncState(t.Context(), "last_push_at", ""),
		"clearing last_push_at")

	res, err = sync.Push(ctx, false, nil)
	require.NoError(t, err, "second Push")
	assert.Zero(t, res.Errors, "second push should report no failures")
	assert.Equal(t, "host-b", machine(),
		"sentinel machine must follow the new fallback")
}

func TestPushAdoptsOwnerlessRowsFromPreviousMarkerMachine(t *testing.T) {
	t.Parallel()
	const schema = pgPushTestSchema
	pgURL := testPGSchemaURL(t, schema)
	pg, err := Open(t.Context(), pgURL, schema, true)
	require.NoError(t, err, "Open")
	defer pg.Close()

	ctx := t.Context()
	require.NoError(t, EnsureSchema(ctx, pg, schema), "EnsureSchema")

	localDB, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "local.db"))
	require.NoError(t, err, "db.Open")
	defer localDB.Close()

	const markerID = "legacy-marker-1"
	require.NoError(t, localDB.SetSyncState(t.Context(), "pg_push_marker_id", markerID),
		"seed local push marker")

	sync := &Sync{
		pg:         pg,
		local:      localDB,
		machine:    "host-b",
		schema:     schema,
		schemaDone: true,
	}

	const sessID = "legacy-previous-machine-1"
	require.NoError(t, localDB.UpsertSession(t.Context(), db.Session{
		ID:           sessID,
		Project:      "proj",
		Machine:      "host-b",
		Agent:        "claude",
		MessageCount: 1,
		CreatedAt:    "2026-01-01T00:00:00Z",
	}), "UpsertSession")
	require.NoError(t, localDB.InsertMessages(t.Context(), []db.Message{{
		SessionID:     sessID,
		Ordinal:       0,
		Role:          "assistant",
		Content:       "hello",
		ContentLength: 5,
	}}), "InsertMessages")

	_, err = pg.ExecContext(ctx, `
		INSERT INTO sync_metadata (key, value)
		VALUES ($1, $2)
	`, pushMarkerKeyPrefix+markerID, "host-a")
	require.NoError(t, err, "seed previous marker machine")
	_, err = pg.ExecContext(ctx, `
		INSERT INTO sessions (
			id, machine, owner_marker, project, agent, created_at
		) VALUES ($1, $2, $3, $4, $5, NOW())
	`, sessID, "host-a", "", "proj", "claude")
	require.NoError(t, err, "seed ownerless legacy session")

	res, err := sync.Push(ctx, true, nil)
	require.NoError(t, err, "Push")
	assert.Zero(t, res.Errors, "push should report no failed sessions")
	assert.Zero(t, res.SkippedConflicts,
		"previous-marker-machine legacy row should be adopted")
	assert.Equal(t, 1, res.SessionsPushed,
		"legacy row should be counted as pushed")

	var machine, ownerMarker string
	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT machine, owner_marker FROM sessions WHERE id = $1`, sessID,
	).Scan(&machine, &ownerMarker), "reading adopted row")
	assert.Equal(t, "host-b", machine)
	assert.Equal(t, markerID, ownerMarker)

	var markerMachine string
	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT value FROM sync_metadata WHERE key = $1`,
		pushMarkerKeyPrefix+markerID,
	).Scan(&markerMachine), "reading marker machine")
	assert.Equal(t, "host-b", markerMachine)

	var aliases string
	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT value FROM sync_metadata WHERE key = $1`,
		pushMarkerMachineAliasesKeyPrefix+markerID,
	).Scan(&aliases), "reading marker aliases")
	assert.JSONEq(t, `["host-a"]`, aliases)

	const laterSessID = "legacy-previous-machine-2"
	require.NoError(t, localDB.UpsertSession(t.Context(), db.Session{
		ID:           laterSessID,
		Project:      "proj",
		Machine:      "host-b",
		Agent:        "claude",
		MessageCount: 1,
		CreatedAt:    "2026-01-01T00:00:00Z",
	}), "UpsertSession later legacy row")
	require.NoError(t, localDB.InsertMessages(t.Context(), []db.Message{{
		SessionID:     laterSessID,
		Ordinal:       0,
		Role:          "assistant",
		Content:       "later",
		ContentLength: 5,
	}}), "InsertMessages later legacy row")
	_, err = pg.ExecContext(ctx, `
		INSERT INTO sessions (
			id, machine, owner_marker, project, agent, created_at
		) VALUES ($1, $2, $3, $4, $5, NOW())
	`, laterSessID, "host-a", "", "proj", "claude")
	require.NoError(t, err, "seed later ownerless legacy session")

	res, err = sync.Push(ctx, true, nil)
	require.NoError(t, err, "second Push")
	assert.Zero(t, res.Errors, "second push should report no failed sessions")
	assert.Zero(t, res.SkippedConflicts,
		"preserved marker alias should adopt later legacy row")

	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT machine, owner_marker FROM sessions WHERE id = $1`,
		laterSessID,
	).Scan(&machine, &ownerMarker), "reading later adopted row")
	assert.Equal(t, "host-b", machine)
	assert.Equal(t, markerID, ownerMarker)
}

func TestFilteredPushAdoptsOwnerlessRowsFromLegacyUnscopedMarker(t *testing.T) {
	t.Parallel()
	const schema = pgPushTestSchema
	pgURL := testPGSchemaURL(t, schema)
	pg, err := Open(t.Context(), pgURL, schema, true)
	require.NoError(t, err, "Open")
	defer pg.Close()

	ctx := t.Context()
	require.NoError(t, EnsureSchema(ctx, pg, schema), "EnsureSchema")

	localDB, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "local.db"))
	require.NoError(t, err, "db.Open")
	defer localDB.Close()

	const markerID = "legacy-marker-filtered-1"
	require.NoError(t, localDB.SetSyncState(t.Context(), "pg_push_marker_id", markerID),
		"seed local push marker")

	projects := []string{"proj"}
	scope := pushSyncStateScope("team-target", projects, nil)
	sync := &Sync{
		pg:              pg,
		local:           localDB,
		syncState:       newScopedSyncStateStore(localDB, scope, false),
		machine:         "host-b",
		schema:          schema,
		schemaDone:      true,
		syncStateTarget: scope,
		projects:        projects,
	}
	require.NoError(t, sync.effectiveSyncState().SetSyncState(t.Context(),
		"last_push_at", "2025-12-31T00:00:00.000Z",
	), "seed scoped local push state")

	const sessID = "legacy-filtered-previous-machine-1"
	require.NoError(t, localDB.UpsertSession(t.Context(), db.Session{
		ID:           sessID,
		Project:      "proj",
		Machine:      "host-b",
		Agent:        "claude",
		MessageCount: 1,
		CreatedAt:    "2026-01-01T00:00:00Z",
	}), "UpsertSession")
	require.NoError(t, localDB.InsertMessages(t.Context(), []db.Message{{
		SessionID:     sessID,
		Ordinal:       0,
		Role:          "assistant",
		Content:       "hello",
		ContentLength: 5,
	}}), "InsertMessages")

	_, err = pg.ExecContext(ctx, `
		INSERT INTO sync_metadata (key, value)
		VALUES ($1, $2)
	`, pushMarkerKeyPrefix+markerID, "host-a")
	require.NoError(t, err, "seed legacy unscoped marker machine")
	_, err = pg.ExecContext(ctx, `
		INSERT INTO sessions (
			id, machine, owner_marker, project, agent, created_at
		) VALUES ($1, $2, $3, $4, $5, NOW())
	`, sessID, "host-a", "", "proj", "claude")
	require.NoError(t, err, "seed ownerless legacy session")

	res, err := sync.Push(ctx, false, nil)
	require.NoError(t, err, "Push")
	assert.Zero(t, res.Errors, "push should report no failed sessions")
	assert.Zero(t, res.SkippedConflicts,
		"legacy unscoped marker machine should be used as an alias")
	assert.Equal(t, 1, res.SessionsPushed,
		"legacy row should be counted as pushed")

	var machine, ownerMarker string
	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT machine, owner_marker FROM sessions WHERE id = $1`, sessID,
	).Scan(&machine, &ownerMarker), "reading adopted row")
	assert.Equal(t, "host-b", machine)
	assert.Equal(t, markerID, ownerMarker)

	var markerMachine string
	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT value FROM sync_metadata WHERE key = $1`,
		sync.pushMarkerMetadataKey(pushMarkerKeyPrefix, markerID),
	).Scan(&markerMachine), "reading scoped marker machine")
	assert.Equal(t, "host-b", markerMachine)

	var aliases string
	require.NoError(t, pg.QueryRowContext(t.Context(),
		`SELECT value FROM sync_metadata WHERE key = $1`,
		sync.pushMarkerMetadataKey(
			pushMarkerMachineAliasesKeyPrefix, markerID,
		),
	).Scan(&aliases), "reading scoped marker aliases")
	assert.JSONEq(t, `["host-a"]`, aliases)
}

func TestPushReportsSkippedConflicts(t *testing.T) {
	t.Parallel()
	const schema = pgPushTestSchema
	pgURL := testPGSchemaURL(t, schema)
	pg, err := Open(t.Context(), pgURL, schema, true)
	require.NoError(t, err, "Open")
	defer pg.Close()

	ctx := t.Context()
	require.NoError(t, EnsureSchema(ctx, pg, schema), "EnsureSchema")

	localDB, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "local.db"))
	require.NoError(t, err, "db.Open")
	defer localDB.Close()

	sync := &Sync{
		pg:         pg,
		local:      localDB,
		machine:    "machine-b",
		schema:     schema,
		schemaDone: true,
	}

	const sessID = "conflict-001"
	require.NoError(t, localDB.UpsertSession(t.Context(), db.Session{
		ID:           sessID,
		Project:      "proj",
		Machine:      "machine-b",
		Agent:        "claude",
		MessageCount: 1,
		CreatedAt:    "2026-01-01T00:00:00Z",
	}), "UpsertSession")
	require.NoError(t, localDB.InsertMessages(t.Context(), []db.Message{{
		SessionID:     sessID,
		Ordinal:       0,
		Role:          "assistant",
		Content:       "hello",
		ContentLength: 5,
	}}), "InsertMessages")

	_, err = pg.ExecContext(ctx, `
		INSERT INTO sessions (
			id, machine, owner_marker, project, agent, created_at
		) VALUES ($1, $2, $3, $4, $5, NOW())
	`, sessID, "machine-a", "other-owner", "proj", "claude")
	require.NoError(t, err, "insert conflicting owner")

	res, err := sync.Push(ctx, false, nil)
	require.NoError(t, err, "Push")
	assert.Zero(t, res.Errors, "push should not report failed sessions")
	assert.Zero(t, res.SessionsPushed, "conflicting session should not be counted as pushed")
	assert.Equal(t, 1, res.SkippedConflicts, "skipped conflicts should be observable in storage.PushResult")
}

// newSessionProvenancePushSync creates a fresh schema and a Sync wired to a
// local SQLite DB, for tests exercising session provenance push behavior.
// The test's first call starts from a template copy holding schema; callers
// that pass pgPushTestSchema share one template.
func newSessionProvenancePushSync(
	t *testing.T, schema string,
) (*Sync, *db.DB, *sql.DB, context.Context) {
	t.Helper()
	pgURL := testPGSchemaURL(t, schema)
	pg, err := Open(t.Context(), pgURL, schema, true)
	require.NoError(t, err, "Open")
	t.Cleanup(func() { _ = pg.Close() })

	ctx := t.Context()
	if !takeFreshSchemaCopy(t, pgURL, schema) {
		_, err = pg.ExecContext(t.Context(), `DROP SCHEMA IF EXISTS `+schema+` CASCADE`)
		require.NoError(t, err, "drop schema")
		require.NoError(t, EnsureSchema(ctx, pg, schema), "EnsureSchema")
	}

	localDB, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "local.db"))
	require.NoError(t, err, "db.Open")
	t.Cleanup(func() { _ = localDB.Close() })

	sync := &Sync{
		pg:         pg,
		local:      localDB,
		machine:    "workstation",
		schema:     schema,
		schemaDone: true,
	}
	return sync, localDB, pg, ctx
}

// seedProvenanceSession inserts a minimal session with one message, carrying
// filePath as its source file path when non-empty.
func seedProvenanceSession(
	t *testing.T, localDB *db.DB, id, machine, project, filePath string,
) {
	t.Helper()
	sess := db.Session{
		ID:           id,
		Project:      project,
		Machine:      machine,
		Agent:        "claude",
		MessageCount: 1,
		CreatedAt:    "2026-01-01T00:00:00Z",
	}
	if filePath != "" {
		sess.FilePath = &filePath
	}
	require.NoError(t, localDB.UpsertSession(t.Context(), sess), "UpsertSession")
	require.NoError(t, localDB.InsertMessages(t.Context(), []db.Message{{
		SessionID:     id,
		Ordinal:       0,
		Role:          "assistant",
		Content:       "hello",
		ContentLength: 5,
	}}), "InsertMessages")
}

// TestPushWritesSessionProvenance verifies that a push stamps the local
// archive id and source file path onto the pushed PG sessions row.
func TestPushWritesSessionProvenance(t *testing.T) {
	t.Parallel()
	const schema = pgPushTestSchema
	sync, localDB, pg, ctx := newSessionProvenancePushSync(t, schema)

	seedProvenanceSession(t, localDB, "sess-1", "workstation", "proj",
		"/home/user/.claude/projects/sample/sess-1.jsonl")

	_, err := sync.Push(ctx, false, nil)
	require.NoError(t, err, "Push")

	var archiveID, filePath string
	require.NoError(t, pg.QueryRowContext(ctx,
		`SELECT source_archive_id, COALESCE(file_path, '')
		 FROM sessions WHERE id = $1`, "sess-1",
	).Scan(&archiveID, &filePath), "read back provenance")
	localArchiveID, err := localDB.GetArchiveID(ctx)
	require.NoError(t, err, "GetArchiveID")
	assert.Equal(t, localArchiveID, archiveID)
	assert.Equal(t,
		"/home/user/.claude/projects/sample/sess-1.jsonl", filePath)
}

func TestArchiveIdentityChangeRepublishesUnchangedSessions(t *testing.T) {
	t.Parallel()
	const schema = pgPushTestSchema
	syncer, localDB, pg, ctx := newSessionProvenancePushSync(t, schema)
	seedProvenanceSession(t, localDB, "sess-1", "workstation", "proj", "")
	dbtest.SeedRetainedCommitLink(t, localDB, "retained", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	require.NoError(t, localDB.UpsertProjectIdentityObservation(
		ctx, export.ProjectIdentityObservation{
			SessionID: "sess-1", Project: "proj", Machine: "workstation",
			RootPath:         "/workspace/proj",
			GitRemote:        "https://example.com/team/proj.git",
			WorktreeRootPath: "/workspace/proj",
			RemoteResolution: export.ProjectResolutionResolved,
			ObservedAt:       time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC),
		},
	))
	_, err := localDB.CreateWorktreeProjectMapping(
		ctx, db.WorktreeProjectMapping{
			Machine: "workstation", PathPrefix: "/workspace/proj",
			Layout: db.WorktreeMappingLayoutExplicit, Project: "proj",
			Enabled: true,
		},
	)
	require.NoError(t, err)

	first, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Equal(t, 1, first.SessionsPushed)
	oldArchiveID, err := localDB.GetArchiveID(ctx)
	require.NoError(t, err)

	const repairedArchiveID = "repaired-archive-id"
	require.NoError(t, localDB.SetArchiveIdentityForTest(
		ctx, repairedArchiveID,
		"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
	))
	_, err = pg.ExecContext(ctx, `
		INSERT INTO source_archives (source_archive_id, source_archive_salt)
		VALUES ($1, $2)`, repairedArchiveID,
		"cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc",
	)
	require.NoError(t, err)

	_, err = syncer.Push(ctx, false, nil)
	require.ErrorContains(t, err, "archive salt mismatch")
	persistedArchiveID, err := localDB.GetSyncState(t.Context(), lastPushSourceArchiveIDKey)
	require.NoError(t, err)
	assert.Equal(t, oldArchiveID, persistedArchiveID,
		"failed metadata publication must leave archive repair retryable")
	_, err = pg.ExecContext(ctx,
		`DELETE FROM source_archives WHERE source_archive_id = $1`,
		repairedArchiveID,
	)
	require.NoError(t, err)

	// The failed push committed sess-1 under the repaired archive before
	// metadata publication failed, so the retry resumes that run.
	second, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Zero(t, second.SessionsPushed)
	assert.Equal(t, 1, second.SkippedResumed)
	var gotArchiveID string
	require.NoError(t, pg.QueryRowContext(ctx, `
		SELECT source_archive_id FROM sessions WHERE id = 'sess-1'`,
	).Scan(&gotArchiveID))
	assert.Equal(t, repairedArchiveID, gotArchiveID)
	for _, table := range []string{
		"source_archives",
		"source_project_identity_observations",
		"source_project_identity_observation_scopes",
		"source_session_project_identity_snapshots",
		"source_session_project_identity_snapshot_scopes",
		"retained_commit_links",
		"source_worktree_project_mappings",
		"source_worktree_project_mapping_scopes",
	} {
		var oldCount int
		require.NoError(t, pg.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM "+table+" WHERE source_archive_id = $1",
			oldArchiveID,
		).Scan(&oldCount))
		assert.Zero(t, oldCount, "%s must not retain the old archive id", table)
	}
	for _, table := range []string{
		"source_archives",
		"source_project_identity_observations",
		"source_session_project_identity_snapshots",
		"retained_commit_links",
		"source_worktree_project_mappings",
	} {
		var repairedCount int
		require.NoError(t, pg.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM "+table+" WHERE source_archive_id = $1",
			repairedArchiveID,
		).Scan(&repairedCount))
		assert.Equal(t, 1, repairedCount,
			"%s must be republished under the repaired archive id", table)
	}
}

func TestFilteredArchiveIdentityRepairPreservesOtherPublicationScope(
	t *testing.T,
) {
	t.Parallel()
	const schema = pgPushTestSchema
	pgURL := testPGSchemaURL(t, schema)
	ctx := t.Context()
	local, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "local.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, local.Close()) })
	for _, project := range []string{"alpha", "beta"} {
		sessionID := "session-" + project
		seedProvenanceSession(t, local, sessionID, "workstation", project, "")
		require.NoError(t, local.UpsertProjectIdentityObservation(
			ctx, export.ProjectIdentityObservation{
				SessionID: sessionID, Project: project, Machine: "workstation",
				RootPath:         "/workspace/" + project,
				GitRemote:        "https://example.com/team/" + project + ".git",
				WorktreeRootPath: "/workspace/" + project,
				RemoteResolution: export.ProjectResolutionResolved,
				ObservedAt: time.Date(
					2026, 7, 31, 12, 0, 0, 0, time.UTC,
				),
			},
		))
		_, err = local.CreateWorktreeProjectMapping(
			ctx, db.WorktreeProjectMapping{
				Machine: "workstation", PathPrefix: "/workspace/" + project,
				Layout: db.WorktreeMappingLayoutExplicit, Project: project,
				Enabled: true,
			},
		)
		require.NoError(t, err)
	}

	alpha, err := New(t.Context(), pgURL, schema, local, "workstation", true, storage.PusherOptions{
		Projects: []string{"alpha"},
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, alpha.Close()) })
	beta, err := New(t.Context(), pgURL, schema, local, "workstation", true, storage.PusherOptions{
		Projects: []string{"beta"},
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, beta.Close()) })
	for _, syncer := range []*Sync{alpha, beta} {
		require.NoError(t, syncer.EnsureSchema(ctx))
		_, err = syncer.Push(ctx, false, nil)
		require.NoError(t, err)
	}
	oldArchiveID, err := local.GetArchiveID(ctx)
	require.NoError(t, err)
	_, err = alpha.pg.ExecContext(ctx, `INSERT INTO retained_commit_links (source_archive_id,session_id,sha,branch,subject,repository,message_ordinal,call_index,tool_use_id,committed_at) VALUES ($1,'retained','aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa','','','',0,0,'','')`, oldArchiveID)
	require.NoError(t, err)
	const repairedArchiveID = "filtered-repaired-archive-id"
	require.NoError(t, local.SetArchiveIdentityForTest(
		ctx, repairedArchiveID,
		"dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd",
	))

	_, err = alpha.Push(ctx, false, nil)
	require.NoError(t, err)
	for _, fixture := range []struct {
		query string
		args  []any
	}{
		{
			`SELECT COUNT(*) FROM sessions
			 WHERE id = 'session-beta' AND source_archive_id = $1`,
			[]any{oldArchiveID},
		},
		{
			`SELECT COUNT(*) FROM source_project_identity_observations
			 WHERE project = 'beta' AND source_archive_id = $1`,
			[]any{oldArchiveID},
		},
		{
			`SELECT COUNT(*) FROM source_session_project_identity_snapshots
			 WHERE project = 'beta' AND source_archive_id = $1`,
			[]any{oldArchiveID},
		},
		{
			`SELECT COUNT(*) FROM source_worktree_project_mappings
			 WHERE project = 'beta' AND source_archive_id = $1`,
			[]any{oldArchiveID},
		},
		{
			`SELECT COUNT(*) FROM source_archives WHERE source_archive_id = $1`,
			[]any{oldArchiveID},
		},
	} {
		var count int
		require.NoError(t, alpha.pg.QueryRowContext(
			ctx, fixture.query, fixture.args...,
		).Scan(&count))
		assert.Equal(t, 1, count,
			"repairing alpha must preserve beta's old archive metadata")
	}
	for _, table := range []string{
		"source_project_identity_observations",
		"source_session_project_identity_snapshots",
		"source_worktree_project_mappings",
	} {
		var oldAlphaCount, repairedAlphaCount int
		require.NoError(t, alpha.pg.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM "+table+
				" WHERE project = 'alpha' AND source_archive_id = $1",
			oldArchiveID,
		).Scan(&oldAlphaCount))
		assert.Zero(t, oldAlphaCount)
		require.NoError(t, alpha.pg.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM "+table+
				" WHERE project = 'alpha' AND source_archive_id = $1",
			repairedArchiveID,
		).Scan(&repairedAlphaCount))
		assert.Equal(t, 1, repairedAlphaCount)
	}

	_, err = beta.Push(ctx, false, nil)
	require.NoError(t, err)
	for _, table := range []string{
		"retained_commit_links",
		"source_archives",
		"source_project_identity_observations",
		"source_project_identity_observation_scopes",
		"source_session_project_identity_snapshots",
		"source_session_project_identity_snapshot_scopes",
		"source_worktree_project_mappings",
		"source_worktree_project_mapping_scopes",
	} {
		var oldCount int
		require.NoError(t, alpha.pg.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM "+table+" WHERE source_archive_id = $1",
			oldArchiveID,
		).Scan(&oldCount))
		assert.Zero(t, oldCount,
			"last repaired scope must retire old rows from %s", table)
	}
	var repairedSessions int
	require.NoError(t, alpha.pg.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM sessions WHERE source_archive_id = $1`,
		repairedArchiveID,
	).Scan(&repairedSessions))
	assert.Equal(t, 2, repairedSessions)
}

// TestSessionProvenanceBackfillForcesOneFullPush verifies that the provenance
// backfill marker forces exactly one full push, then stays complete: a
// second push must not re-touch a session whose provenance was cleared
// out-of-band after the marker was written.
func TestSessionProvenanceBackfillForcesOneFullPush(t *testing.T) {
	t.Parallel()
	const schema = pgPushTestSchema
	sync, localDB, pg, ctx := newSessionProvenancePushSync(t, schema)

	seedProvenanceSession(t, localDB, "sess-1", "workstation", "proj", "")

	// First push: marker absent -> full push forced, marker written after.
	_, err := sync.Push(ctx, false, nil)
	require.NoError(t, err, "first Push")
	marker, err := localDB.GetSyncState(t.Context(), sessionProvenanceBackfillStateKey)
	require.NoError(t, err, "GetSyncState")
	assert.Equal(t, "1", marker)

	// Clear provenance to prove the next push does NOT re-run the backfill.
	_, err = pg.ExecContext(ctx,
		`UPDATE sessions SET source_archive_id = '' WHERE id = 'sess-1'`)
	require.NoError(t, err, "clear provenance")
	_, err = sync.Push(ctx, false, nil)
	require.NoError(t, err, "second Push")
	var archiveID string
	require.NoError(t, pg.QueryRowContext(ctx,
		`SELECT source_archive_id FROM sessions WHERE id = 'sess-1'`,
	).Scan(&archiveID), "read back cleared provenance")
	assert.Equal(t, "", archiveID,
		"unchanged session must not be re-pushed after backfill completion")
}

// TestSessionProvenanceBackfillMarkerNotWrittenOnFailure verifies that a
// failed push leaves the provenance backfill marker unset, so the next push
// retries the one-time backfill instead of silently skipping it.
func TestSessionProvenanceBackfillMarkerNotWrittenOnFailure(t *testing.T) {
	t.Parallel()
	const schema = pgPushTestSchema
	sync, localDB, pg, ctx := newSessionProvenancePushSync(t, schema)

	seedProvenanceSession(t, localDB, "sess-1", "workstation", "proj", "")

	// Sabotage the push so it fails after the provenance backfill
	// requirement is applied but before the marker can be written, mirroring
	// TestPushMarkerNotWrittenWhenResetRecoveryFails' model_pricing sabotage.
	_, err := pg.ExecContext(t.Context(),
		`ALTER TABLE model_pricing
		 DROP COLUMN cache_read_microdollars_per_mtok`,
	)
	require.NoError(t, err, "drop model_pricing column")

	_, err = sync.Push(ctx, false, nil)
	require.Error(t, err, "push should fail at model pricing sync")
	marker, err := localDB.GetSyncState(t.Context(), sessionProvenanceBackfillStateKey)
	require.NoError(t, err, "GetSyncState")
	assert.Equal(t, "", marker,
		"failed push must not mark the provenance backfill done")
}

// TestSessionProvenanceBackfillCompletesPerFilterScope verifies that an
// established filtered push repairs fingerprint-matched rows whose
// provenance predates source_archive_id, without completing the target-wide
// marker for sessions outside that filter.
func TestSessionProvenanceBackfillCompletesPerFilterScope(t *testing.T) {
	t.Parallel()
	const schema = pgPushTestSchema
	unfiltered, localDB, _, ctx := newSessionProvenancePushSync(t, schema)

	seedProvenanceSession(t, localDB, "sess-in", "workstation", "proj", "")
	seedProvenanceSession(t, localDB, "sess-out", "workstation", "other", "")

	// Mirror New()'s wiring: per-filter watermark scope, but the backfill
	// marker scoped to the target only ("" here), shared with the
	// unfiltered sync's unscoped keys.
	projects := []string{"proj"}
	filterScope := pushSyncStateScope("", projects, nil)
	filtered := &Sync{
		pg:                 unfiltered.pg,
		local:              localDB,
		machine:            "workstation",
		schema:             schema,
		schemaDone:         true,
		syncState:          newScopedSyncStateStore(localDB, filterScope, false),
		aliasBackfillState: newScopedSyncStateStore(localDB, "", false),
		syncStateTarget:    filterScope,
		projects:           projects,
	}

	_, err := filtered.Push(ctx, false, nil)
	require.NoError(t, err, "initial filtered Push")

	// Simulate upgrading an established filtered destination: its session
	// fingerprint already matches, but the new scope-local provenance marker
	// is absent and the old destination row has no source archive.
	_, err = filtered.pg.ExecContext(ctx, `
		UPDATE sessions SET source_archive_id = ''
		WHERE id = 'sess-in'`)
	require.NoError(t, err, "clear filtered session provenance")
	require.NoError(t, filtered.syncState.SetSyncState(t.Context(),
		sessionProvenanceBackfillStateKey, "",
	), "clear filter-scoped provenance marker")

	_, err = filtered.Push(ctx, false, nil)
	require.NoError(t, err, "backfill filtered Push")

	var archiveID string
	require.NoError(t, filtered.pg.QueryRowContext(ctx, `
		SELECT source_archive_id FROM sessions WHERE id = 'sess-in'`,
	).Scan(&archiveID), "read repaired filtered provenance")
	assert.NotEmpty(t, archiveID,
		"missing scoped marker must force the fingerprint-matched row to push")
	scopedMarker, err := filtered.syncState.GetSyncState(t.Context(),
		sessionProvenanceBackfillStateKey,
	)
	require.NoError(t, err, "read filter-scoped provenance marker")
	assert.Equal(t, "1", scopedMarker)

	marker, err := localDB.GetSyncState(t.Context(), sessionProvenanceBackfillStateKey)
	require.NoError(t, err, "read target-wide provenance marker")
	assert.Empty(t, marker,
		"filtered completion must not mark the unfiltered target complete")

	_, err = unfiltered.Push(ctx, false, nil)
	require.NoError(t, err, "unfiltered Push")
	marker, err = localDB.GetSyncState(t.Context(), sessionProvenanceBackfillStateKey)
	require.NoError(t, err, "GetSyncState after unfiltered push")
	assert.Equal(t, "1", marker,
		"unfiltered push must complete the provenance marker")
}

type usagePushFixture struct {
	local   *db.DB
	pusher  *Sync
	session db.Session
}

// newUsagePushFixture stores one session with a single message and the given
// usage events, then completes an initial push.
func newUsagePushFixture(
	t *testing.T, events []db.UsageEvent,
) usagePushFixture {
	t.Helper()
	ctx := t.Context()
	const schema = pgPushTestSchema
	pgURL := testPGSchemaURL(t, schema)
	if !takeFreshSchemaCopy(t, pgURL, schema) {
		cleanNamedPGSchema(t, pgURL, schema)
	}

	local := testDB(t)
	session := db.Session{
		ID: "hermes:usage", Project: "project", Machine: "machine",
		Agent: "hermes", MessageCount: 1,
		FileMtime: new(time.Now().Add(time.Hour).UnixNano()),
		FileHash:  new("first-source"),
	}
	require.NoError(t, local.UpsertSession(ctx, session))
	require.NoError(t, local.InsertMessages(ctx, []db.Message{{
		SessionID: session.ID, Ordinal: 0, Role: "user",
		Content: "unchanged message", ContentLength: 17,
	}}))
	for i := range events {
		events[i].SessionID = session.ID
	}
	require.NoError(t, local.ReplaceSessionUsageEvents(ctx, session.ID, events))

	pusher, err := New(t.Context(), pgURL, schema, local, "machine", true, storage.PusherOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = pusher.Close() })
	_, err = pusher.Push(ctx, false, nil)
	require.NoError(t, err)
	return usagePushFixture{local: local, pusher: pusher, session: session}
}

// pushMetadataChange renames the session and changes its source hash without
// touching messages or usage, then pushes.
func (f *usagePushFixture) pushMetadataChange(
	t *testing.T, name, fileHash string,
) storage.PushResult {
	t.Helper()
	f.session.SessionName = new(name)
	f.session.FileHash = new(fileHash)
	require.NoError(t, f.local.UpsertSession(t.Context(), f.session))
	result, err := f.pusher.Push(t.Context(), false, nil)
	require.NoError(t, err)
	return result
}

func TestPGPushMetadataChangesPreserveUnchangedUsage(t *testing.T) {
	t.Parallel()
	type mirroredMessage struct {
		Version     string
		SessionName string
	}
	readMessage := func(t *testing.T, f usagePushFixture) mirroredMessage {
		t.Helper()
		var got mirroredMessage
		require.NoError(t, f.pusher.DB().QueryRowContext(t.Context(), `
			SELECT m.xmin::text, COALESCE(s.session_name, '')
			FROM messages m JOIN sessions s ON s.id = m.session_id
			WHERE m.session_id = $1 AND m.ordinal = 0`, f.session.ID,
		).Scan(&got.Version, &got.SessionName))
		return got
	}
	for _, test := range []struct {
		name       string
		timestamps []string
	}{
		{name: "nanoseconds", timestamps: []string{"2026-07-01T12:00:00.123456789Z"}},
		{name: "trailing zeroes", timestamps: []string{"2026-07-01T12:00:00.000Z"}},
		{name: "offset", timestamps: []string{"2026-07-01T13:00:00.123456789+01:00"}},
		{name: "empty", timestamps: []string{""}},
		{name: "whole and fractional seconds", timestamps: []string{
			"2026-07-01T12:00:00Z", "2026-07-01T12:00:00.5Z",
		}},
		{name: "different offsets", timestamps: []string{
			"2026-07-01T13:00:00+01:00", "2026-07-01T12:30:00Z",
		}},
		{name: "same microsecond", timestamps: []string{
			"2026-07-01T12:00:00.123456900Z", "2026-07-01T12:00:00.123456100Z",
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			events := make([]db.UsageEvent, len(test.timestamps))
			for i, timestamp := range test.timestamps {
				events[i] = db.UsageEvent{
					Source: "session", Model: "model", InputTokens: i + 1,
					OccurredAt: timestamp, DedupKey: fmt.Sprintf("event-%d", i),
				}
			}
			f := newUsagePushFixture(t, events)
			archived, err := f.local.UsageEventFingerprints(t.Context(), []string{f.session.ID})
			require.NoError(t, err)
			before := readMessage(t, f)

			result := f.pushMetadataChange(t, "Renamed session", "second-source")

			assert.Zero(t, result.MessagesPushed)
			assert.Equal(t, mirroredMessage{
				Version: before.Version, SessionName: "Renamed session",
			}, readMessage(t, f), "metadata changes must not replace messages")
			after, err := f.local.UsageEventFingerprints(t.Context(), []string{f.session.ID})
			require.NoError(t, err)
			assert.Equal(t, archived, after,
				"pushing must keep the archive's timestamp text")
		})
	}
}

func TestPGPushReplacesChangedUsage(t *testing.T) {
	t.Parallel()
	type mirroredUsage struct {
		OutputTokens int
		OccurredAt   sql.NullTime
	}
	usage := db.UsageEvent{
		Source: "session", Model: "model", InputTokens: 10, OutputTokens: 2,
		DedupKey: "session:usage",
	}
	f := newUsagePushFixture(t, []db.UsageEvent{usage})
	usage.SessionID = f.session.ID

	_, err := f.pusher.DB().ExecContext(t.Context(), `UPDATE sessions SET updated_at='2000-01-01T00:00:00Z' WHERE id=$1`, f.session.ID)
	require.NoError(t, err)
	var before time.Time
	require.NoError(t, f.pusher.DB().QueryRowContext(t.Context(), "SELECT updated_at FROM sessions WHERE id=$1", f.session.ID).Scan(&before))

	usage.OutputTokens = 3
	require.NoError(t, f.local.ReplaceSessionUsageEvents(
		t.Context(), f.session.ID, []db.UsageEvent{usage},
	))
	_, err = f.pusher.Push(t.Context(), false, nil)
	require.NoError(t, err)
	var after time.Time
	require.NoError(t, f.pusher.DB().QueryRowContext(t.Context(), "SELECT updated_at FROM sessions WHERE id=$1", f.session.ID).Scan(&after))
	assert.True(t, after.After(before), "changed usage must advance updated_at and wake remote session viewers")

	var got mirroredUsage
	require.NoError(t, f.pusher.DB().QueryRowContext(t.Context(),
		"SELECT output_tokens, occurred_at FROM usage_events WHERE session_id = $1",
		f.session.ID,
	).Scan(&got.OutputTokens, &got.OccurredAt))
	assert.Equal(t, mirroredUsage{OutputTokens: 3}, got,
		"accounting changes must replace mirrored usage")

	// PostgreSQL holds a NULL timestamp for this event, so a malformed local
	// timestamp must not compare equal to it after normalization.
	usage.OccurredAt = "invalid"
	require.NoError(t, f.local.ReplaceSessionUsageEvents(
		t.Context(), f.session.ID, []db.UsageEvent{usage},
	))
	result := f.pushMetadataChange(t, "Renamed session", "second-source")
	assert.Equal(t, 1, result.Errors,
		"a malformed usage timestamp must fail the push and remain retryable")
}

// A filtered push that starts while a local sync is moving a session out of
// scope must reconcile the move. The push lists move candidates and takes its
// cutoff; if it listed before the move committed and took the cutoff after,
// the session would stay remote under its old project with the watermark
// already past the move.
func TestFilteredPushReconcilesProjectMoveCommittedDuringPush(t *testing.T) {
	t.Parallel()
	const (
		sessionID     = "pg-concurrent-move"
		sourceProject = "source_project"
		targetProject = "target_project"
		schema        = pgPushTestSchema
	)
	pgURL := testPGSchemaURL(t, schema)
	ctx := t.Context()
	local, err := db.Open(ctx, filepath.Join(t.TempDir(), "local.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, local.Close()) })
	startedAt := "2026-07-16T12:00:00.000Z"
	require.NoError(t, local.UpsertSession(ctx, db.Session{
		ID: sessionID, Project: sourceProject, Machine: "local",
		Agent: "claude", StartedAt: &startedAt, LocalModifiedAt: &startedAt,
		MessageCount: 1, UserMessageCount: 1,
	}))
	syncer, err := New(t.Context(), pgURL, schema, local, "test-machine", true, storage.PusherOptions{
		Projects: []string{sourceProject},
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, syncer.Close()) })
	_, err = syncer.Push(ctx, true, nil)
	require.NoError(t, err)

	// A local sync moves the session to an excluded project and holds its
	// transaction open. Its stamp is after the first push's cutoff.
	stamp := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	moved := make(chan struct{})
	release := make(chan struct{})
	committed := make(chan error, 1)
	go func() {
		committed <- local.Update(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `
				UPDATE sessions SET project = ?, local_modified_at = ?
				WHERE id = ?`, targetProject, stamp, sessionID,
			); err != nil {
				return err
			}
			close(moved)
			<-release
			return nil
		})
	}()
	<-moved

	pushed := make(chan error, 1)
	go func() {
		_, err := syncer.Push(ctx, false, nil)
		pushed <- err
	}()
	// Commit the move once the push waits for its cutoff, or once it has
	// finished without waiting.
	var pushErr error
	finished := false
	for !finished && !testutil.GoroutineBlockedOnMutexIn("lockctx.Lock") {
		select {
		case pushErr = <-pushed:
			finished = true
		default:
			runtime.Gosched()
		}
	}
	close(release)
	require.NoError(t, <-committed)
	if !finished {
		pushErr = <-pushed
	}
	require.NoError(t, pushErr)

	var count int
	require.NoError(t, syncer.pg.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sessions WHERE id = $1`, sessionID,
	).Scan(&count))
	assert.Zero(t, count, "a session moved out of scope during the push must leave the remote")
}

func TestPushKeepsExternalParentFromPreparation(t *testing.T) {
	t.Parallel()
	local, syncer, _ := newUsageJournalFixture(t)
	ctx := t.Context()
	pgKeptSession(t, local, "launcher", "project-a", "2026-06-14")
	pgKeptSession(t, local, "run", "project-a", "2026-06-14")
	_, err := local.SetSessionExternalParent(ctx, "run", "launcher")
	require.NoError(t, err)
	changed := false
	_, err = syncer.Push(ctx, true, func(progress storage.PushProgress) {
		if !changed && progress.Phase == "preparing" && progress.SessionsTotal > 0 && progress.SessionsDone == progress.SessionsTotal {
			changed = true
			_, err := local.ClearSessionExternalParent(ctx, "run")
			require.NoError(t, err)
		}
	})
	require.NoError(t, err)
	require.True(t, changed)
	var parent string
	require.NoError(t, syncer.pg.QueryRowContext(ctx, `SELECT COALESCE(external_parent_session_id, '') FROM sessions WHERE id='run'`).Scan(&parent))
	assert.Equal(t, "launcher", parent)
	_, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	require.NoError(t, syncer.pg.QueryRowContext(ctx, `SELECT COALESCE(external_parent_session_id, '') FROM sessions WHERE id='run'`).Scan(&parent))
	assert.Empty(t, parent)
}

func TestUnchangedUpsertAfterClockBackStaysIncremental(t *testing.T) {
	t.Parallel()
	syncer, local, _, ctx := newSessionProvenancePushSync(t, pgPushTestSchema)
	seedProvenanceSession(t, local, "session", "workstation", "project", "")
	_, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	before, err := local.GetSessionFull(ctx, "session")
	require.NoError(t, err)
	future := time.Now().UTC().Add(24 * time.Hour).Format("2006-01-02T15:04:05.000Z")
	require.NoError(t, local.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE archive_metadata SET value = ? WHERE key = 'mirror_clock_high_water'`, future)
		return err
	}))
	require.NoError(t, syncer.effectiveSyncState().SetSyncState(ctx, "last_push_at", future))
	require.NoError(t, local.UpsertSession(ctx, db.Session{ID: "session", Project: "project", Machine: "workstation", Agent: "claude", MessageCount: 1, CreatedAt: "2026-01-01T00:00:00Z"}))
	after, err := local.GetSessionFull(ctx, "session")
	require.NoError(t, err)
	assert.Equal(t, before, after)
	result, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.False(t, result.Full)
	assert.Zero(t, result.SessionsPushed)
}

func TestPushAfterClockBack(t *testing.T) {
	t.Parallel()
	first, local, firstPG, ctx := newSessionProvenancePushSync(t, pgPushTestSchema)
	second, _, secondPG, _ := newSessionProvenancePushSync(t, "agentsview_push_test_second")
	second.local = local
	first.syncState = newScopedSyncStateStore(handoffSyncState{local}, "mirror-a", false)
	second.syncState = newScopedSyncStateStore(handoffSyncState{local}, "mirror-b", false)
	seedProvenanceSession(t, local, "session", "workstation", "project", "")
	seedProvenanceSession(t, local, "label", "workstation", "project", "")
	seedProvenanceSession(t, local, "message", "workstation", "project", "")
	for _, mirror := range []*Sync{first, second} {
		_, err := mirror.Push(ctx, false, nil)
		require.NoError(t, err)
	}
	future := time.Now().UTC().Add(24 * time.Hour).Format("2006-01-02T15:04:05.000Z")
	require.NoError(t, local.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE archive_metadata SET value = ? WHERE key = 'mirror_clock_high_water'`, future)
		return err
	}))
	name := "renamed"
	require.NoError(t, local.RenameSession(ctx, "session", &name))
	_, err := local.SetSessionLabels(ctx, "label", []string{"example"})
	require.NoError(t, err)
	require.NoError(t, local.UpsertSession(ctx, db.Session{ID: "message", Project: "project", Machine: "workstation", Agent: "claude", MessageCount: 2, CreatedAt: "2026-01-01T00:00:00Z"}))
	require.NoError(t, local.InsertMessages(ctx, []db.Message{{SessionID: "message", Ordinal: 1, Role: "user", Content: "new message", ContentLength: 11}}))
	for _, entry := range []struct {
		mirror *Sync
		pg     *sql.DB
	}{{first, firstPG}, {second, secondPG}} {
		require.NoError(t, entry.mirror.effectiveSyncState().SetSyncState(ctx, "last_push_at", future))
		result, err := entry.mirror.Push(ctx, false, nil)
		require.NoError(t, err)
		require.True(t, result.Full)
		assert.Equal(t, "an edit was made while the clock was behind the last push", result.FullReason)
		var got string
		require.NoError(t, entry.pg.QueryRowContext(ctx, `SELECT display_name FROM sessions WHERE id = $1`, "session").Scan(&got))
		assert.Equal(t, name, got)
		var labels []string
		require.NoError(t, entry.pg.QueryRowContext(ctx, `SELECT labels FROM sessions WHERE id = $1`, "label").Scan(&labels))
		assert.Equal(t, []string{"example"}, labels)
		var count int
		require.NoError(t, entry.pg.QueryRowContext(ctx, `SELECT count(*) FROM messages WHERE session_id = $1 AND content = $2`, "message", "new message").Scan(&count))
		assert.Equal(t, 1, count)
		result, err = entry.mirror.Push(ctx, false, nil)
		require.NoError(t, err)
		assert.False(t, result.Full)
		assert.Zero(t, result.SessionsPushed)
	}
}

func TestPushAfterClockBackFailedFullRetries(t *testing.T) {
	t.Parallel()
	syncer, local, pg, ctx := newSessionProvenancePushSync(t, pgPushTestSchema)
	seedProvenanceSession(t, local, "refused", "workstation", "project", "")
	_, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	future := time.Now().UTC().Add(24 * time.Hour).Format("2006-01-02T15:04:05.000Z")
	require.NoError(t, local.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE archive_metadata SET value = ? WHERE key = 'mirror_clock_high_water'`, future)
		return err
	}))
	name := "renamed"
	require.NoError(t, local.RenameSession(ctx, "refused", &name))
	require.NoError(t, syncer.effectiveSyncState().SetSyncState(ctx, "last_push_at", future))
	_, err = pg.ExecContext(ctx, `ALTER TABLE sessions ADD CONSTRAINT refuse_test_session CHECK (display_name <> 'renamed')`)
	require.NoError(t, err)
	result, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	require.True(t, result.Full)
	require.Positive(t, result.Errors)
	_, err = pg.ExecContext(ctx, `ALTER TABLE sessions DROP CONSTRAINT refuse_test_session`)
	require.NoError(t, err)
	result, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.True(t, result.Full)
	assert.Zero(t, result.Errors)
	var got string
	require.NoError(t, pg.QueryRowContext(ctx, `SELECT display_name FROM sessions WHERE id = $1`, "refused").Scan(&got))
	assert.Equal(t, name, got)
}

func TestPushLegacyCutoffRunsOneFullPush(t *testing.T) {
	t.Parallel()
	syncer, local, pg, ctx := newSessionProvenancePushSync(t, pgPushTestSchema)
	seedProvenanceSession(t, local, "session", "workstation", "project", "")
	_, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	require.NoError(t, syncer.effectiveSyncState().SetSyncState(ctx, "pg_clock_back_generation_seen", ""))
	name := "renamed"
	require.NoError(t, local.RenameSession(ctx, "session", &name))
	future := time.Now().UTC().Add(24 * time.Hour).Format("2006-01-02T15:04:05.000Z")
	require.NoError(t, syncer.effectiveSyncState().SetSyncState(ctx, "last_push_at", future))
	result, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	require.True(t, result.Full)
	var got string
	require.NoError(t, pg.QueryRowContext(ctx, `SELECT display_name FROM sessions WHERE id = $1`, "session").Scan(&got))
	assert.Equal(t, name, got)
	result, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.False(t, result.Full)
	assert.Zero(t, result.SessionsPushed)
}

func TestRepeatedClockRollbackGeneration(t *testing.T) {
	t.Parallel()
	syncer, local, pg, ctx := newSessionProvenancePushSync(t, pgPushTestSchema)
	seedProvenanceSession(t, local, "session", "workstation", "project", "")
	_, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	future := time.Now().UTC().Add(24 * time.Hour).Format("2006-01-02T15:04:05.000Z")
	for _, name := range []string{"first", "second"} {
		require.NoError(t, local.Update(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE archive_metadata SET value = ? WHERE key = 'mirror_clock_high_water'`, future)
			return err
		}))
		require.NoError(t, local.RenameSession(ctx, "session", &name))
		require.NoError(t, syncer.effectiveSyncState().SetSyncState(ctx, "last_push_at", future))
		result, err := syncer.Push(ctx, false, nil)
		require.NoError(t, err)
		require.True(t, result.Full)
		var got string
		require.NoError(t, pg.QueryRowContext(ctx, `SELECT display_name FROM sessions WHERE id='session'`).Scan(&got))
		assert.Equal(t, name, got)
	}
	var stateRows int
	require.NoError(t, local.Update(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT count(*) FROM pg_sync_state WHERE key LIKE 'pg_clock_back_%'`).Scan(&stateRows)
	}))
	assert.Equal(t, 1, stateRows)
}
