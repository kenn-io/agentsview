package db

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/worktree"
)

func TestProjectObservationDatabaseIDIsCreatedAndStable(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()

	first, err := d.GetDatabaseID(ctx)
	require.NoError(t, err)
	assert.Regexp(t, `^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`, first)

	second, err := d.GetOrCreateDatabaseID(ctx)
	require.NoError(t, err)
	assert.Equal(t, first, second)

	require.NoError(t, d.SetDatabaseIDForTest(ctx, "test-database-id"))
	overridden, err := d.GetOrCreateDatabaseID(ctx)
	require.NoError(t, err)
	assert.Equal(t, "test-database-id", overridden)
}

func TestProjectObservationArchiveIDIsCreatedAndStable(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()

	first, err := d.GetArchiveID(ctx)
	require.NoError(t, err)
	assert.Regexp(t, `^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`, first)

	second, err := d.GetOrCreateArchiveID(ctx)
	require.NoError(t, err)
	assert.Equal(t, first, second)
}

func TestProjectIdentityPublicationRevisionTracksSnapshotChanges(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	before, err := d.ProjectIdentityPublicationRevision(ctx)
	require.NoError(t, err)

	require.NoError(t, d.UpsertSession(ctx, Session{
		ID: "revision-session", Project: "app", Machine: "local", Agent: "codex",
	}))
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			SessionID: "revision-session", Project: "app", Machine: "local",
			RootPath: "/tmp/app", ObservedAt: time.Now().UTC(),
		}))
	afterInsert, err := d.ProjectIdentityPublicationRevision(ctx)
	require.NoError(t, err)
	assert.Greater(t, afterInsert, before)

	require.NoError(t, d.DeleteSession(ctx, "revision-session"))
	afterDelete, err := d.ProjectIdentityPublicationRevision(ctx)
	require.NoError(t, err)
	assert.Greater(t, afterDelete, afterInsert)
}

func TestCopySessionMetadataPreservesRecordedMachineAttribution(
	t *testing.T,
) {
	dir := t.TempDir()
	sourcePath := filepath.Join(dir, "source.db")
	source := testDBAtPath(t, sourcePath, "source")
	require.NoError(t, source.UpsertSession(t.Context(), Session{
		ID: "resynced-session", Project: "app",
		Machine: "oldbox", Agent: "claude",
	}))
	require.NoError(t, source.UpsertProjectIdentityObservation(
		t.Context(), export.ProjectIdentityObservation{
			SessionID: "resynced-session", Project: "app", Machine: "oldbox",
			RootPath: "/workspace/app", ObservedAt: time.Now().UTC(),
		},
	))
	require.NoError(t, source.Close())

	destinationPath := filepath.Join(dir, "destination.db")
	destination := testDBAtPath(t, destinationPath, "destination")
	t.Cleanup(func() { _ = destination.Close() })
	require.NoError(t, destination.UpsertSession(t.Context(), Session{
		ID: "resynced-session", Project: "app",
		Machine: "newbox", Agent: "claude",
	}))
	require.NoError(t, destination.UpsertProjectIdentityObservation(
		t.Context(), export.ProjectIdentityObservation{
			SessionID: "resynced-session", Project: "app", Machine: "newbox",
			RootPath: "/workspace/app", ObservedAt: time.Now().UTC(),
		},
	))

	require.NoError(t, destination.CopySessionMetadataFrom(t.Context(), sourcePath))

	session, err := destination.GetSessionFull(
		t.Context(), "resynced-session",
	)
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, "newbox", session.Machine)
	snapshots, err := destination.ListSessionProjectIdentitySnapshots(
		t.Context(),
	)
	require.NoError(t, err)
	require.Len(t, snapshots, 1)
	assert.Equal(t, "oldbox", snapshots[0].Machine)
	observations, err := destination.ListProjectIdentityObservations(
		t.Context(), []string{"app"},
	)
	require.NoError(t, err)
	require.Len(t, observations, 2)
	assert.ElementsMatch(t, []string{"newbox", "oldbox"}, []string{
		observations[0].Machine,
		observations[1].Machine,
	})
}

func TestSessionProjectIdentitySnapshotPreservesFirstRootKeyUntilRemoteEvidence(
	t *testing.T,
) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(ctx, Session{
		ID: "root-snapshot", Project: "app", Machine: "local", Agent: "codex",
	}))
	firstObservedAt := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			SessionID: "root-snapshot", Project: "app", Machine: "local",
			RootPath: "/first/app", ObservedAt: firstObservedAt,
		}))
	first, err := d.listSessionProjectIdentitySnapshots(
		ctx, []string{"root-snapshot"},
	)
	require.NoError(t, err)
	require.Contains(t, first, "root-snapshot")
	require.NotEmpty(t, first["root-snapshot"].Key)

	require.NoError(t, d.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			SessionID: "root-snapshot", Project: "app", Machine: "local",
			RootPath: "/later/app", ObservedAt: firstObservedAt.Add(time.Hour),
		}))
	afterRoot, err := d.listSessionProjectIdentitySnapshots(
		ctx, []string{"root-snapshot"},
	)
	require.NoError(t, err)
	assert.Equal(t, "/first/app", afterRoot["root-snapshot"].RootPath)
	assert.Equal(t, first["root-snapshot"].Key,
		afterRoot["root-snapshot"].Key)

	require.NoError(t, d.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			SessionID: "root-snapshot", Project: "app", Machine: "local",
			RootPath: "/later/app", GitRemote: "https://example.com/example/app.git",
			ObservedAt: firstObservedAt.Add(2 * time.Hour),
		}))
	afterRemote, err := d.listSessionProjectIdentitySnapshots(
		ctx, []string{"root-snapshot"},
	)
	require.NoError(t, err)
	assert.Equal(t, export.ProjectResolutionResolved,
		afterRemote["root-snapshot"].RemoteResolution)
	assert.Equal(t, "https://example.com/example/app.git",
		afterRemote["root-snapshot"].GitRemote)
	assert.NotEqual(t, first["root-snapshot"].Key,
		afterRemote["root-snapshot"].Key)

	require.NoError(t, d.UpsertSession(ctx, Session{
		ID: "ambiguous-snapshot", Project: "app", Machine: "local", Agent: "codex",
	}))
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			SessionID: "ambiguous-snapshot", Project: "app", Machine: "local",
			RootPath: "/first/ambiguous", ObservedAt: firstObservedAt,
		}))
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			SessionID: "ambiguous-snapshot", Project: "app", Machine: "local",
			RootPath: "/later/ambiguous", RemoteCandidateCount: 2,
			RemoteResolution: export.ProjectResolutionAmbiguous,
			ObservedAt:       firstObservedAt.Add(time.Hour),
		}))
	afterAmbiguous, err := d.listSessionProjectIdentitySnapshots(
		ctx, []string{"ambiguous-snapshot"},
	)
	require.NoError(t, err)
	assert.Equal(t, export.ProjectResolutionAmbiguous,
		afterAmbiguous["ambiguous-snapshot"].RemoteResolution)
	assert.Equal(t, 2,
		afterAmbiguous["ambiguous-snapshot"].RemoteCandidateCount)
}

func TestLoadProjectIdentityPublicationDeltaReturnsRowsAndTombstones(
	t *testing.T,
) {
	d := testDB(t)
	ctx := t.Context()
	observedAt := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	for _, project := range []string{"alpha", "beta"} {
		sessionID := "identity-" + project
		require.NoError(t, d.UpsertSession(ctx, Session{
			ID: sessionID, Project: project, Machine: "local", Agent: "codex",
		}))
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx,
			export.ProjectIdentityObservation{
				SessionID: sessionID, Project: project, Machine: "local",
				RootPath:         "/workspace/" + project,
				GitRemote:        "https://example.com/" + project + ".git",
				GitRemoteName:    "origin",
				RemoteResolution: export.ProjectResolutionResolved,
				ObservedAt:       observedAt,
			},
		))
	}
	baseline, err := d.ProjectIdentityPublicationRevision(ctx)
	require.NoError(t, err)

	require.NoError(t, d.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			SessionID: "identity-alpha", Project: "alpha", Machine: "local",
			RootPath:         "/workspace/alpha",
			GitRemote:        "https://example.com/alpha.git",
			GitRemoteName:    "upstream",
			RemoteResolution: export.ProjectResolutionResolved,
			ObservedAt:       observedAt.Add(time.Hour),
		},
	))
	_, err = d.rawWriter().ExecContext(ctx, `
		DELETE FROM project_identity_observations
		WHERE project = ? AND machine = ? AND root_path = ? AND git_remote = ?`,
		"beta", "local", "/workspace/beta", "https://example.com/beta.git",
	)
	require.NoError(t, err)
	require.NoError(t, d.DeleteSession(ctx, "identity-alpha"))
	through, err := d.ProjectIdentityPublicationRevision(ctx)
	require.NoError(t, err)

	delta, err := d.LoadProjectIdentityPublicationDelta(
		ctx, baseline, through, nil, nil,
	)
	require.NoError(t, err)
	require.Len(t, delta.Observations, 1)
	assert.Equal(t, "alpha", delta.Observations[0].Project)
	assert.Equal(t, "upstream", delta.Observations[0].GitRemoteName)
	assert.Equal(t, []ProjectIdentityObservationKey{{
		Project: "beta", Machine: "local", RootPath: "/workspace/beta",
		GitRemote: "https://example.com/beta.git",
	}}, delta.ObservationDeletes)
	assert.Empty(t, delta.Snapshots)
	assert.Equal(t, []SessionProjectIdentitySnapshotKey{{
		SessionID: "identity-alpha", Project: "alpha",
	}}, delta.SnapshotDeletes)

	betaDelta, err := d.LoadProjectIdentityPublicationDelta(
		ctx, baseline, through, []string{"beta"}, nil,
	)
	require.NoError(t, err)
	assert.Empty(t, betaDelta.Observations)
	assert.Equal(t, delta.ObservationDeletes, betaDelta.ObservationDeletes)
	assert.Empty(t, betaDelta.Snapshots)
	assert.Equal(t, delta.SnapshotDeletes, betaDelta.SnapshotDeletes,
		"snapshot tombstones must reach scopes selected by the live session project")
}

func TestCopyArchiveIdentityFromPreservesLogicalArchiveAndNewGeneration(
	t *testing.T,
) {
	ctx := t.Context()
	dir := t.TempDir()
	sourcePath := filepath.Join(dir, "source.db")
	source, err := Open(ctx, sourcePath)
	require.NoError(t, err)
	require.NoError(t, source.SetDatabaseIDForTest(ctx, "source-generation"))
	require.NoError(t, source.SetArchiveIdentityForTest(
		ctx, "stable-archive", strings.Repeat("a", 64),
	))
	require.NoError(t, source.Close())

	target := testDB(t)
	require.NoError(t, target.SetDatabaseIDForTest(ctx, "new-generation"))
	require.NoError(t, target.SetArchiveIdentityForTest(
		ctx, "temporary-archive", strings.Repeat("b", 64),
	))
	require.NoError(t, target.CopyArchiveIdentityFrom(t.Context(), sourcePath))

	archiveID, err := target.GetArchiveID(ctx)
	require.NoError(t, err)
	assert.Equal(t, "stable-archive", archiveID)
	archiveSalt, err := target.GetArchiveSalt(ctx)
	require.NoError(t, err)
	assert.Equal(t, strings.Repeat("a", 64), archiveSalt)
	databaseID, err := target.GetDatabaseID(ctx)
	require.NoError(t, err)
	assert.Equal(t, "new-generation", databaseID)
}

func TestProjectObservationArchiveSaltIsCreatedAndStable(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()

	first, err := d.GetArchiveSalt(ctx)
	require.NoError(t, err)
	assert.Regexp(t, `^[0-9a-f]{64}$`, first)

	second, err := d.GetOrCreateArchiveSalt(ctx)
	require.NoError(t, err)
	assert.Equal(t, first, second)
}

func TestProjectObservationArchiveSaltRejectsCorruptPersistedValue(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.SetArchiveIdentityForTest(ctx, "archive", "not-a-salt"))

	_, err := d.GetArchiveSalt(ctx)
	require.ErrorIs(t, err, ErrArchiveSaltInvalid)
	_, err = d.GetOrCreateArchiveSalt(ctx)
	require.ErrorIs(t, err, ErrArchiveSaltInvalid,
		"a corrupt established salt must not be silently replaced")
}

func TestCopyArchiveIdentityFromRejectsCorruptSalt(t *testing.T) {
	ctx := t.Context()
	sourcePath := filepath.Join(t.TempDir(), "source.db")
	source, err := Open(ctx, sourcePath)
	require.NoError(t, err)
	require.NoError(t, source.SetArchiveIdentityForTest(
		ctx, "archive", "truncated",
	))
	require.NoError(t, source.Close())

	target := testDB(t)
	err = target.CopyArchiveIdentityFrom(t.Context(), sourcePath)
	require.ErrorIs(t, err, ErrArchiveSaltInvalid)
}

func TestProjectIdentityObservationRoundTripsRepositoryContext(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	want := export.ProjectIdentityObservation{
		SourceArchiveID:      "archive-source",
		SourceArchiveSalt:    "archive-salt",
		Project:              "app",
		Machine:              "host",
		RootPath:             "/private/app/worktree",
		RepositoryPath:       "/private/app/.git",
		WorktreeRootPath:     "/private/app/worktree",
		WorktreeRelationship: export.WorktreeLinked,
		CheckoutState:        export.CheckoutDetached,
		GitBranch:            "",
		RemoteResolution:     export.ProjectResolutionAmbiguous,
		RemoteCandidateCount: 2,
		ObservedAt:           time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC),
	}

	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, want))
	got, err := d.ListProjectIdentityObservations(ctx, []string{"app"})
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, want.RepositoryPath, got[0].RepositoryPath)
	assert.Equal(t, want.SourceArchiveID, got[0].SourceArchiveID)
	assert.Equal(t, want.SourceArchiveSalt, got[0].SourceArchiveSalt)
	assert.Equal(t, want.WorktreeRelationship, got[0].WorktreeRelationship)
	assert.Equal(t, want.CheckoutState, got[0].CheckoutState)
	assert.Equal(t, want.RemoteResolution, got[0].RemoteResolution)
	assert.Equal(t, want.RemoteCandidateCount, got[0].RemoteCandidateCount)
}

func TestProjectObservationDatabaseIDInitializedForReadOnlyOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	writable := testDBAtPath(t, path, "read-only database id seed")
	seeded, err := writable.GetDatabaseID(t.Context())
	require.NoError(t, err)
	require.NotEmpty(t, seeded)
	require.NoError(t, writable.Close())

	readonly, err := OpenReadOnly(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, readonly.Close()) })

	got, err := readonly.GetDatabaseID(t.Context())
	require.NoError(t, err)
	assert.Equal(t, seeded, got)
}

func TestProjectObservationDatabaseIDReadOnlyExisting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	writable := testDBAtPath(t, path, "read-only database id seed")
	require.NoError(t, writable.SetDatabaseIDForTest(
		t.Context(), "read-only-db-id"))
	require.NoError(t, writable.Close())

	readonly, err := OpenReadOnly(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, readonly.Close()) })

	got, err := readonly.GetDatabaseID(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "read-only-db-id", got)
}

func TestProjectObservationDatabaseIDMissingDoesNotCreate(t *testing.T) {
	d := testDB(t)
	_, err := d.rawWriter().ExecContext(t.Context(), `
		DELETE FROM archive_metadata WHERE key = ?`,
		archiveMetadataDatabaseIDKey,
	)
	require.NoError(t, err)

	_, err = d.GetDatabaseID(t.Context())
	require.ErrorIs(t, err, ErrDatabaseIDMissing)

	var count int
	require.NoError(t, d.rawReader().QueryRowContext(t.Context(), `
		SELECT COUNT(*) FROM archive_metadata
		WHERE key = ?`, archiveMetadataDatabaseIDKey).Scan(&count))
	assert.Zero(t, count)
}

func TestProjectObservationRawValuesAreAuthoritativeForExportKeys(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	obs := export.ProjectIdentityObservation{
		Project:          "app",
		Machine:          "laptop",
		RootPath:         "/tmp/app",
		GitRemote:        "git@github.com:Org/Repo.git",
		GitRemoteName:    "origin",
		ObservedAt:       time.Date(2026, 7, 3, 12, 0, 0, 0, time.UTC),
		NormalizedRemote: "stale/normalized",
		KeySource:        "root_path",
		Key:              "stale-key",
	}
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, obs))

	got, err := d.ListProjectIdentityObservations(ctx, []string{"app"})
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "github.com:Org/Repo.git", got[0].GitRemote)
	assert.Equal(t, "/tmp/app", got[0].RootPath)

	projects := export.BuildProjectsMap([]string{"app"}, got)
	require.Equal(t, export.ProjectResolutionResolved, projects["app"].Resolution)
	require.NotNil(t, projects["app"].Identity)
	assert.Equal(t, "github.com/Org/Repo", projects["app"].Identity.NormalizedRemote)
	assert.Equal(t, export.ProjectKindGitRemote, projects["app"].Identity.Kind)
	assert.NotEmpty(t, projects["app"].Identity.Key)
}

func TestProjectObservationStripsGitRemoteCredentialsBeforeStorage(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			Project:       "app",
			Machine:       "laptop",
			RootPath:      "/tmp/app",
			GitRemote:     "https://" + "user:token@" + "example.com/acme/app.git",
			GitRemoteName: "origin",
		},
	))

	got, err := d.ListProjectIdentityObservations(ctx, []string{"app"})
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "https://example.com/acme/app.git", got[0].GitRemote)
	assert.Equal(t, "example.com/acme/app", got[0].NormalizedRemote)
	assert.Equal(t, export.ProjectIdentityKeySourceGitRemote, got[0].KeySource)
}

func TestProjectObservationMigrationStripsStoredGitRemoteCredentials(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	d := testDBAtPath(t, path, "credential migration seed")
	_, err := d.rawWriter().ExecContext(t.Context(), `
		INSERT INTO project_identity_observations (
			project, machine, root_path, git_remote, git_remote_name,
			worktree_name, worktree_root_path, observed_at,
			normalized_remote, key_source, key
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		"app", "laptop", "/tmp/app",
		"https://"+"user:token@"+"example.com/acme/app.git", "origin",
		"", "", "2026-07-03T12:00:00Z",
		"example.com/acme/app", export.ProjectIdentityKeySourceGitRemote,
		projectIdentitySHA("git_remote\n"+"example.com/acme/app"),
	)
	require.NoError(t, err)
	_, err = d.rawWriter().ExecContext(t.Context(), `DELETE FROM stats WHERE key = ?`,
		projectIdentityRemoteScrubCompletedKey)
	require.NoError(t, err)
	require.NoError(t, d.Close())

	reopened, err := Open(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })

	got, err := reopened.ListProjectIdentityObservations(
		t.Context(), []string{"app"})
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "https://example.com/acme/app.git", got[0].GitRemote)
	assert.Equal(t, "example.com/acme/app", got[0].NormalizedRemote)
	var scrubbed string
	require.NoError(t, reopened.getReader().QueryRowContext(
		t.Context(), `SELECT value FROM stats WHERE key = ?`,
		projectIdentityRemoteScrubCompletedKey,
	).Scan(&scrubbed))
	assert.Equal(t, "1", scrubbed)
}

func TestProjectObservationListFiltersLabelsAndKeepsPersistedRemoteMachineRows(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			Project:   "old-project",
			Machine:   "remote-host",
			RootPath:  "remote-host:/srv/app",
			GitRemote: "https://github.com/acme/old-project.git",
		},
	))
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			Project:   "other",
			Machine:   "remote-host",
			RootPath:  "s3://bucket/archive",
			GitRemote: "https://github.com/acme/other.git",
		},
	))

	got, err := d.ListProjectIdentityObservations(ctx, []string{"old-project"})
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "remote-host", got[0].Machine)
	assert.Equal(t, "remote-host:/srv/app", got[0].RootPath)
	assert.Equal(t, "https://github.com/acme/old-project.git", got[0].GitRemote)
}

func TestProjectIdentityNilLabelsListAllButEmptyLabelsMapEmpty(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	seedProjectIdentityObservation(t, d, "observed-project")

	all, err := d.ListProjectIdentityObservations(ctx, nil)
	require.NoError(t, err)
	require.Len(t, all, 1)
	assert.Equal(t, "observed-project", all[0].Project)

	empty, err := d.BuildProjectIdentityMap(ctx, []string{})
	require.NoError(t, err)
	assert.Empty(t, empty)
}

func TestListProjectIdentityObservationsChunksLargeLabelLists(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()

	// Cross the maxSQLVars chunk boundary and include duplicate labels that
	// straddle it, proving chunked queries return each row exactly once and
	// preserve the single-query (project, machine, ...) ordering.
	const labelCount = maxSQLVars + 50
	labels := make([]string, 0, 2*labelCount)
	var sb strings.Builder
	sb.WriteString(`INSERT INTO project_identity_observations
		(project, machine, root_path, observed_at) VALUES `)
	args := make([]any, 0, labelCount)
	for i := range labelCount {
		label := fmt.Sprintf("chunked-project-%04d", i)
		labels = append(labels, label, label)
		if i > 0 {
			sb.WriteString(",")
		}
		sb.WriteString("(?, 'host.example', '/srv/app', '2025-06-02T10:00:00Z')")
		args = append(args, label)
	}
	_, err := d.getWriter().Exec(ctx, sb.String(), args...)
	require.NoError(t, err, "seed chunked observations")

	// Reverse the (duplicated) label list to prove the lookup sorts it
	// before partitioning into chunks.
	slices.Reverse(labels)
	got, err := d.ListProjectIdentityObservations(ctx, labels)
	require.NoError(t, err)
	all, err := d.ListProjectIdentityObservations(ctx, nil)
	require.NoError(t, err)
	require.Len(t, all, labelCount)
	assert.Equal(t, all, got,
		"chunked label lookup must match the unfiltered scan, order included")
}

func TestProjectIdentityGoldenFixtureObservationsAreDeterministic(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	observedAt := time.Date(2026, 7, 3, 12, 0, 0, 0, time.UTC)
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			Project:          "remote-project",
			Machine:          "golden-host",
			RootPath:         "/fixtures/remote-project/worktrees/feature",
			GitRemote:        "https://github.com/acme/remote-project.git",
			GitRemoteName:    "origin",
			WorktreeName:     "feature",
			WorktreeRootPath: "/fixtures/remote-project",
			ObservedAt:       observedAt,
		},
	))
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			Project:              "path-project",
			Machine:              "golden-host",
			RootPath:             "/fixtures/path-project",
			RepositoryPath:       "/fixtures/path-project/.git",
			WorktreeRelationship: export.WorktreeMain,
			ObservedAt:           observedAt,
		},
	))

	got, err := d.BuildProjectIdentityMap(ctx,
		[]string{"remote-project", "path-project", "unknown-project"})
	require.NoError(t, err)
	require.Equal(t, export.ProjectResolutionResolved,
		got["remote-project"].Resolution)
	require.NotNil(t, got["remote-project"].Identity)
	assert.Equal(t, export.ProjectKindGitRemote, got["remote-project"].Identity.Kind)
	assert.Equal(t, "github.com/acme/remote-project",
		got["remote-project"].Identity.NormalizedRemote)
	assert.NotEmpty(t, got["remote-project"].Identity.Key)

	require.Equal(t, export.ProjectResolutionResolved,
		got["path-project"].Resolution)
	require.NotNil(t, got["path-project"].Identity)
	assert.Equal(t, export.ProjectKindMachineRoot, got["path-project"].Identity.Kind)
	assert.Empty(t, got["path-project"].Identity.NormalizedRemote)
	encoded, err := json.Marshal(got["path-project"])
	require.NoError(t, err)
	assert.NotContains(t, string(encoded), "/fixtures/path-project")

	assert.Equal(t, export.ProjectResolutionUnknown,
		got["unknown-project"].Resolution)
	assert.Nil(t, got["unknown-project"].Identity)
}

func TestProjectObservationSessionBatchWritePersistsObservation(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	result, err := d.WriteSessionBatch([]SessionBatchWrite{{
		Session: Session{
			ID:      "batch-observation",
			Project: "mapped-project",
			Machine: "laptop",
			Agent:   "codex",
		},
		IdentityObservation: export.ProjectIdentityObservation{
			Project:          "mapped-project",
			Machine:          "laptop",
			RootPath:         "/tmp/worktree",
			WorktreeName:     "feature",
			WorktreeRootPath: "/tmp/worktree",
		},
		DataVersion:     CurrentDataVersion(),
		ReplaceMessages: true,
	}})
	require.NoError(t, err)
	assert.Equal(t, 1, result.WrittenSessions)

	got, err := d.ListProjectIdentityObservations(ctx, []string{"mapped-project"})
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "/tmp/worktree", got[0].RootPath)
	assert.Empty(t, got[0].GitRemote)
	snapshots, err := d.ListSessionProjectIdentitySnapshots(ctx)
	require.NoError(t, err)
	require.Len(t, snapshots, 1)
	assert.Equal(t, "mapped-project", snapshots[0].Project,
		"an omitted snapshot project keeps the legacy same-label default")

	projects := export.BuildProjectsMap([]string{"mapped-project"}, got)
	require.Equal(t, export.ProjectResolutionUnknown, projects["mapped-project"].Resolution)
	assert.Nil(t, projects["mapped-project"].Identity)
}

func TestProjectObservationSessionBatchExplicitEmptyProjectOmitsSnapshot(
	t *testing.T,
) {
	d := testDB(t)
	ctx := t.Context()
	emptySourceProject := ""
	result, err := d.WriteSessionBatch([]SessionBatchWrite{{
		Session: Session{
			ID:      "batch-empty-source",
			Project: "mapped-project",
			Machine: "laptop",
			Agent:   "codex",
		},
		IdentityObservation: export.ProjectIdentityObservation{
			SessionID: "batch-empty-source",
			Project:   "mapped-project",
			Machine:   "laptop",
			RootPath:  "/tmp/worktree",
		},
		IdentitySnapshotProject: &emptySourceProject,
		DataVersion:             CurrentDataVersion(),
		ReplaceMessages:         true,
	}})
	require.NoError(t, err)
	assert.Equal(t, 1, result.WrittenSessions)

	observations, err := d.ListProjectIdentityObservations(
		ctx, []string{"mapped-project"},
	)
	require.NoError(t, err)
	require.Len(t, observations, 1)
	assert.Equal(t, "mapped-project", observations[0].Project)

	snapshots, err := d.ListSessionProjectIdentitySnapshots(ctx)
	require.NoError(t, err)
	assert.Empty(t, snapshots,
		"an explicit empty source must not become mapped snapshot evidence")
}

func TestSessionBatchWritesRejectMismatchedIdentityOwnership(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		name       string
		writeBatch func(*DB, []SessionBatchWrite) (SessionBatchResult, error)
		wantErr    bool
	}{
		{
			name: "savepoint batch",
			writeBatch: func(
				d *DB, writes []SessionBatchWrite,
			) (SessionBatchResult, error) {
				return d.WriteSessionBatch(writes)
			},
		},
		{
			name: "atomic batch",
			writeBatch: func(
				d *DB, writes []SessionBatchWrite,
			) (SessionBatchResult, error) {
				return d.WriteSessionBatchAtomic(ctx, writes)
			},
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			recordedAt := time.Date(2026, 7, 17, 8, 0, 0, 0, time.UTC)
			require.NoError(t, d.UpsertSession(ctx, Session{
				ID: "unrelated", Project: "unrelated-target",
				Machine: "laptop", Agent: "codex", Cwd: "/tmp/unrelated",
			}))
			require.NoError(t, d.UpsertProjectIdentityObservationWithSnapshotProject(
				ctx,
				export.ProjectIdentityObservation{
					SessionID: "unrelated", Project: "unrelated-target",
					Machine: "laptop", RootPath: "/tmp/unrelated",
					ObservedAt: recordedAt,
				},
				"unrelated-source",
			))
			before, err := d.ListSessionProjectIdentitySnapshots(ctx)
			require.NoError(t, err)
			require.Len(t, before, 1)

			candidateSource := "candidate-source"
			result, err := tc.writeBatch(d, []SessionBatchWrite{{
				Session: Session{
					ID: "candidate", Project: "candidate-target",
					Machine: "laptop", Agent: "codex", Cwd: "/tmp/candidate",
				},
				IdentityObservation: export.ProjectIdentityObservation{
					SessionID: "unrelated", Project: "candidate-target",
					Machine: "laptop", RootPath: "/tmp/candidate",
					ObservedAt: recordedAt.Add(time.Minute),
				},
				IdentitySnapshotProject: &candidateSource,
				DataVersion:             CurrentDataVersion(),
				ReplaceMessages:         true,
			}})
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, 1, result.FailedSessions)
			assert.Equal(t, 0, result.WrittenSessions)
			require.Len(t, result.Errors, 1)
			require.ErrorContains(t, result.Errors[0],
				"does not match session id")

			candidate, getErr := d.GetSession(ctx, "candidate")
			require.NoError(t, getErr)
			assert.Nil(t, candidate,
				"invalid identity ownership must reject the session write")
			after, listErr := d.ListSessionProjectIdentitySnapshots(ctx)
			require.NoError(t, listErr)
			assert.Equal(t, before, after,
				"invalid identity ownership must not relabel another session")
		})
	}
}

func TestUpsertSessionWithProjectIdentityUsesCurrentTransactionInsertionState(
	t *testing.T,
) {
	d := testDB(t)
	ctx := t.Context()
	session := Session{
		ID:      "atomic-identity",
		Project: "mapped-project",
		Machine: "laptop",
		Agent:   "codex",
		Cwd:     "/tmp/worktree",
	}
	observation := export.ProjectIdentityObservation{
		SessionID: "atomic-identity",
		Project:   "mapped-project",
		Machine:   "laptop",
		RootPath:  "/tmp/worktree",
	}

	require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx,
		session, observation, "",
	))
	snapshots, err := d.ListSessionProjectIdentitySnapshots(ctx)
	require.NoError(t, err)
	assert.Empty(t, snapshots,
		"fresh empty source must remove its own trigger fallback")

	require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx,
		session, observation, "source-project",
	))
	require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx,
		session, observation, "",
	))

	stored, err := d.GetSession(ctx, "atomic-identity")
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, "mapped-project", stored.Project)
	observations, err := d.ListProjectIdentityObservations(
		ctx, []string{"mapped-project"},
	)
	require.NoError(t, err)
	require.Len(t, observations, 1)
	assert.Equal(t, "mapped-project", observations[0].Project)
	snapshots, err = d.ListSessionProjectIdentitySnapshots(ctx)
	require.NoError(t, err)
	require.Len(t, snapshots, 1)
	assert.Equal(t, "source-project", snapshots[0].Project,
		"existing source evidence must survive an empty reparse")
}

func TestUpsertSessionWithProjectIdentityRejectsInvalidIdentityBeforeWrite(
	t *testing.T,
) {
	ctx := t.Context()
	for _, tc := range []struct {
		name        string
		sessionID   string
		observation export.ProjectIdentityObservation
	}{
		{
			name:      "empty session id",
			sessionID: "",
			observation: export.ProjectIdentityObservation{
				SessionID: "candidate", Project: "candidate-project",
				Machine: "laptop", RootPath: "/tmp/candidate",
			},
		},
		{
			name:      "empty observation session id",
			sessionID: "candidate",
			observation: export.ProjectIdentityObservation{
				Project: "candidate-project", Machine: "laptop",
				RootPath: "/tmp/candidate",
			},
		},
		{
			name:      "mismatched observation session id",
			sessionID: "candidate",
			observation: export.ProjectIdentityObservation{
				SessionID: "unrelated", Project: "candidate-project",
				Machine: "laptop", RootPath: "/tmp/candidate",
			},
		},
		{
			name:      "empty observation project",
			sessionID: "candidate",
			observation: export.ProjectIdentityObservation{
				SessionID: "candidate", Machine: "laptop",
				RootPath: "/tmp/candidate",
			},
		},
		{
			name:      "empty observation machine",
			sessionID: "candidate",
			observation: export.ProjectIdentityObservation{
				SessionID: "candidate", Project: "candidate-project",
				RootPath: "/tmp/candidate",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			recordedAt := time.Date(2026, 7, 17, 8, 0, 0, 0, time.UTC)
			require.NoError(t, d.UpsertSession(ctx, Session{
				ID: "unrelated", Project: "unrelated-target",
				Machine: "laptop", Agent: "codex", Cwd: "/tmp/unrelated",
			}))
			require.NoError(t, d.UpsertProjectIdentityObservationWithSnapshotProject(
				ctx,
				export.ProjectIdentityObservation{
					SessionID: "unrelated", Project: "unrelated-target",
					Machine: "laptop", RootPath: "/tmp/unrelated",
					GitRemote:  "https://example.com/acme/unrelated.git",
					ObservedAt: recordedAt,
				},
				"unrelated-source",
			))
			before, err := d.ListSessionProjectIdentitySnapshots(ctx)
			require.NoError(t, err)
			require.Len(t, before, 1)

			err = d.UpsertSessionWithProjectIdentity(ctx,
				Session{
					ID: tc.sessionID, Project: "candidate-project",
					Machine: "laptop", Agent: "codex", Cwd: "/tmp/candidate",
				},
				tc.observation,
				"",
			)
			require.Error(t, err)

			candidate, getErr := d.GetSession(ctx, tc.sessionID)
			require.NoError(t, getErr)
			assert.Nil(t, candidate, "invalid input must not persist a session")
			after, listErr := d.ListSessionProjectIdentitySnapshots(ctx)
			require.NoError(t, listErr)
			assert.Equal(t, before, after,
				"invalid input must not alter unrelated immutable evidence")
		})
	}
}

func TestExplicitSnapshotProjectCorrectsOnlyLegacyProjectLabel(t *testing.T) {
	ctx := t.Context()
	recordedAt := time.Date(2026, 7, 17, 9, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name     string
		existing export.ProjectIdentityObservation
		incoming export.ProjectIdentityObservation
	}{
		{
			name: "resolved",
			existing: export.ProjectIdentityObservation{
				RootPath:         "/legacy/resolved",
				GitRemote:        "https://example.com/acme/legacy.git",
				RemoteResolution: export.ProjectResolutionResolved,
			},
			incoming: export.ProjectIdentityObservation{
				RootPath:         "/incoming/resolved",
				GitRemote:        "https://example.com/acme/incoming.git",
				RemoteResolution: export.ProjectResolutionResolved,
			},
		},
		{
			name: "ambiguous",
			existing: export.ProjectIdentityObservation{
				RootPath: "/legacy/ambiguous", RemoteCandidateCount: 2,
				RemoteResolution: export.ProjectResolutionAmbiguous,
			},
			incoming: export.ProjectIdentityObservation{
				RootPath: "/incoming/ambiguous", RemoteCandidateCount: 3,
				RemoteResolution: export.ProjectResolutionAmbiguous,
			},
		},
		{
			name: "established unknown",
			existing: export.ProjectIdentityObservation{
				RootPath:         "/legacy/unknown",
				RemoteResolution: export.ProjectResolutionUnknown,
			},
			incoming: export.ProjectIdentityObservation{
				RootPath:         "/incoming/unknown",
				RemoteResolution: export.ProjectResolutionUnknown,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			sessionID := "legacy-" + strings.ReplaceAll(tc.name, " ", "-")
			require.NoError(t, d.UpsertSession(ctx, Session{
				ID: sessionID, Project: "mapped-target", Machine: "laptop",
				Agent: "codex", Cwd: "/legacy/worktree",
			}))
			existing := tc.existing
			existing.SessionID = sessionID
			existing.Project = "mapped-target"
			existing.Machine = "laptop"
			existing.ObservedAt = recordedAt
			require.NoError(t, d.UpsertProjectIdentityObservation(ctx, existing))

			beforeByID, err := d.listSessionProjectIdentitySnapshots(
				ctx, []string{sessionID},
			)
			require.NoError(t, err)
			before, ok := beforeByID[sessionID]
			require.True(t, ok)

			incoming := tc.incoming
			incoming.SessionID = sessionID
			incoming.Project = "mapped-target"
			incoming.Machine = "laptop"
			incoming.ObservedAt = recordedAt.Add(time.Hour)
			require.NoError(t, d.UpsertProjectIdentityObservationWithSnapshotProject(
				ctx, incoming, "parser-source",
			))

			afterByID, err := d.listSessionProjectIdentitySnapshots(
				ctx, []string{sessionID},
			)
			require.NoError(t, err)
			after, ok := afterByID[sessionID]
			require.True(t, ok)
			want := before
			want.Project = "parser-source"
			assert.Equal(t, want, after,
				"explicit correction must preserve all immutable evidence fields")

			require.NoError(t, d.UpsertProjectIdentityObservation(ctx, incoming))
			legacyByID, err := d.listSessionProjectIdentitySnapshots(
				ctx, []string{sessionID},
			)
			require.NoError(t, err)
			assert.Equal(t, want, legacyByID[sessionID],
				"legacy same-label publication must not relabel the snapshot")
		})
	}
}

func seedProjectIdentityObservation(t *testing.T, d *DB, project string) {
	t.Helper()
	require.NoError(t, d.UpsertProjectIdentityObservation(t.Context(),
		export.ProjectIdentityObservation{
			Project:   project,
			Machine:   "test-machine",
			RootPath:  "/tmp/" + project,
			GitRemote: "https://github.com/acme/" + project + ".git",
		},
	))
}

func TestResyncKeepsMappedProjectForTrashedSession(t *testing.T) {
	dir := t.TempDir()
	ctx := t.Context()
	sourcePath := filepath.Join(dir, "source.db")
	source, err := Open(ctx, sourcePath)
	require.NoError(t, err)

	require.NoError(t, source.UpsertSession(ctx, Session{
		ID: "trashed-mapped", Project: "parser-source", Machine: "local",
		Agent: "codex", Cwd: "/workspace/repository/feature",
	}))
	require.NoError(t, source.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			SessionID: "trashed-mapped", Project: "parser-source",
			Machine: "local", RootPath: "/workspace/repository",
			GitRemote:        "https://example.com/team/repository.git",
			RemoteResolution: export.ProjectResolutionResolved,
			ObservedAt:       time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC),
		},
	))
	_, err = source.CreateWorktreeProjectMapping(ctx, WorktreeProjectMapping{
		Machine: "local", PathPrefix: "/workspace/repository",
		Layout: WorktreeMappingLayoutExplicit, Project: "mapped_project",
		OriginalProject: "parser-source", Enabled: true,
	})
	require.NoError(t, err)
	applied, err := source.ApplyWorktreeProjectMappings(ctx, "local")
	require.NoError(t, err)
	require.Equal(t, 1, applied.UpdatedSessions)
	require.NoError(t, source.SoftDeleteSession(ctx, "trashed-mapped"))
	require.NoError(t, source.Close())

	destination := testDB(t)
	copied, err := destination.CopyTrashedDataFrom(t.Context(), sourcePath)
	require.NoError(t, err)
	require.Len(t, copied, 1)
	require.NoError(t, destination.CopySessionMetadataFrom(t.Context(), sourcePath))

	restoredProjects, err := destination.RestoreSessionProjectsFromIdentitySnapshots(ctx)
	require.NoError(t, err)
	assert.Zero(t, restoredProjects,
		"resync identity restore must leave trashed classifications untouched")
	applied, err = destination.ApplyWorktreeProjectMappings(ctx, "local")
	require.NoError(t, err)
	assert.Zero(t, applied.UpdatedSessions,
		"mapping application intentionally excludes trashed sessions")

	restored, err := destination.RestoreSession(ctx, "trashed-mapped")
	require.NoError(t, err)
	require.Equal(t, int64(1), restored)
	var project string
	require.NoError(t, destination.getReader().QueryRowContext(ctx,
		`SELECT project FROM sessions WHERE id = ?`, "trashed-mapped",
	).Scan(&project))
	assert.Equal(t, "mapped_project", project)
}

func TestSessionIdentityWritesReconcileChangedProject(t *testing.T) {
	const (
		sessionID     = "reclassified-session"
		sourceProject = "source-project"
		targetProject = "target-project"
		machine       = "host.example"
		root          = "/srv/repository"
		remote        = "https://example.com/team/repository.git"
	)
	for _, tc := range []struct {
		name  string
		write func(
			*testing.T,
			*DB,
			Session,
			export.ProjectIdentityObservation,
		)
	}{
		{
			name: "standalone",
			write: func(
				t *testing.T,
				d *DB,
				session Session,
				observation export.ProjectIdentityObservation,
			) {
				t.Helper()
				require.NoError(t, d.UpsertSessionWithProjectIdentity(t.Context(),
					session, observation, sourceProject,
				))
			},
		},
		{
			name: "batch",
			write: func(
				t *testing.T,
				d *DB,
				session Session,
				observation export.ProjectIdentityObservation,
			) {
				t.Helper()
				result, err := d.WriteSessionBatch([]SessionBatchWrite{{
					Session:                 session,
					IdentityObservation:     observation,
					IdentitySnapshotProject: new(sourceProject),
					DataVersion:             CurrentDataVersion(),
					ReplaceMessages:         true,
				}})
				require.NoError(t, err)
				require.Equal(t, 1, result.WrittenSessions)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			observation := export.ProjectIdentityObservation{
				SessionID: sessionID, Project: targetProject, Machine: machine,
				RootPath: root, GitRemote: remote,
				RemoteResolution: export.ProjectResolutionResolved,
				ObservedAt:       time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC),
			}
			tc.write(t, d, Session{
				ID: sessionID, Project: targetProject, Machine: machine,
				Agent: "codex", Cwd: root,
			}, observation)

			observation.Project = sourceProject
			tc.write(t, d, Session{
				ID: sessionID, Project: sourceProject, Machine: machine,
				Agent: "codex", Cwd: root,
			}, observation)

			stale, err := d.ListProjectIdentityObservations(
				ctx, []string{targetProject},
			)
			require.NoError(t, err)
			assert.Empty(t, stale,
				"the former project must not retain the moved session's evidence")
			current, err := d.ListProjectIdentityObservations(
				ctx, []string{sourceProject},
			)
			require.NoError(t, err)
			require.Len(t, current, 1)
			assert.Equal(t, root, current[0].RootPath)
			assert.Equal(t, remote, current[0].GitRemote)
		})
	}
}

func TestProjectObservationRemoteReplacesSameRootFallback(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	root := filepath.Join(t.TempDir(), "repo")
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			Project:  "app",
			Machine:  "laptop",
			RootPath: root,
		},
	))
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			Project:       "app",
			Machine:       "laptop",
			RootPath:      root,
			GitRemote:     "https://github.com/acme/app.git",
			GitRemoteName: "origin",
		},
	))

	got, err := d.ListProjectIdentityObservations(ctx, []string{"app"})
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "https://github.com/acme/app.git", got[0].GitRemote)

	projects := export.BuildProjectsMap([]string{"app"}, got)
	require.Equal(t, export.ProjectResolutionResolved, projects["app"].Resolution)
	require.NotNil(t, projects["app"].Identity)
	assert.Equal(t, "github.com/acme/app", projects["app"].Identity.NormalizedRemote)
}

func TestProjectObservationFallbackDoesNotRecreateSameRootWhenRemoteExists(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	root := filepath.Join(t.TempDir(), "repo")
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			Project:       "app",
			Machine:       "laptop",
			RootPath:      root,
			GitRemote:     "https://github.com/acme/app.git",
			GitRemoteName: "origin",
		},
	))
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			Project:  "app",
			Machine:  "laptop",
			RootPath: root,
		},
	))

	got, err := d.ListProjectIdentityObservations(ctx, []string{"app"})
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "https://github.com/acme/app.git", got[0].GitRemote)
}

func TestProjectObservationAmbiguousSupersedesResolvedAggregate(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	root := filepath.Join(t.TempDir(), "repo")
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			Project: "app", Machine: "laptop", RootPath: root,
			GitRemote: "https://github.com/acme/app.git",
		},
	))
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			Project: "app", Machine: "laptop", RootPath: root,
			RemoteResolution:     export.ProjectResolutionAmbiguous,
			RemoteCandidateCount: 2,
		},
	))

	got, err := d.BuildProjectIdentityMap(ctx, []string{"app"})
	require.NoError(t, err)
	assert.Equal(t, export.ProjectResolutionAmbiguous, got["app"].Resolution)
	assert.Nil(t, got["app"].Identity)
}

func TestProjectObservationResolvedDoesNotDiscardAmbiguousEvidence(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	root := filepath.Join(t.TempDir(), "repo")
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			Project: "app", Machine: "laptop", RootPath: root,
			RemoteResolution:     export.ProjectResolutionAmbiguous,
			RemoteCandidateCount: 2,
		},
	))
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			Project: "app", Machine: "laptop", RootPath: root,
			GitRemote: "https://github.com/acme/app.git",
		},
	))

	got, err := d.BuildProjectIdentityMap(ctx, []string{"app"})
	require.NoError(t, err)
	assert.Equal(t, export.ProjectResolutionAmbiguous, got["app"].Resolution)
	assert.Nil(t, got["app"].Identity)
}

func TestProjectObservationUnknownDoesNotReplaceAmbiguousEvidence(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	root := filepath.Join(t.TempDir(), "repo")
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			Project: "app", Machine: "laptop", RootPath: root,
			RemoteResolution:     export.ProjectResolutionAmbiguous,
			RemoteCandidateCount: 2,
		},
	))
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			Project: "app", Machine: "laptop", RootPath: root,
			RemoteResolution: export.ProjectResolutionUnknown,
		},
	))

	got, err := d.BuildProjectIdentityMap(ctx, []string{"app"})
	require.NoError(t, err)
	assert.Equal(t, export.ProjectResolutionAmbiguous, got["app"].Resolution)
	assert.Nil(t, got["app"].Identity)
}

func TestProjectObservationScrubDowngradesUnusableRemoteToFallback(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	root := filepath.Join(t.TempDir(), "repo")
	_, err := d.getWriter().ExecContext(ctx, `
		INSERT INTO project_identity_observations (
			project, machine, root_path, git_remote, git_remote_name,
			worktree_name, worktree_root_path, observed_at,
			normalized_remote, key_source, key
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		"app", "laptop", root, "file:///tmp/app.git", "origin",
		"", "", "2026-07-03T12:00:00Z", "", "", "",
	)
	require.NoError(t, err)

	tx, err := d.getWriter().BeginTx(ctx, nil)
	require.NoError(t, err)
	require.NoError(t, scrubProjectIdentityGitRemoteCredentialsTx(ctx, tx))
	require.NoError(t, tx.Commit())

	got, err := d.ListProjectIdentityObservations(ctx, []string{"app"})
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Empty(t, got[0].GitRemote)
	assert.Equal(t, export.ProjectIdentityKeySourceRootPath, got[0].KeySource)
	assert.NotEmpty(t, got[0].Key)
}

func TestProjectObservationExportReadsDoNotMutateArchive(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			Project:   "app",
			Machine:   "laptop",
			RootPath:  "/tmp/app",
			GitRemote: "https://github.com/acme/app.git",
		},
	))

	before := projectObservationRowCount(t, d)
	_, err := d.ListProjectIdentityObservations(ctx, []string{"app"})
	require.NoError(t, err)
	_, err = d.ListProjectIdentityObservations(ctx, []string{"missing"})
	require.NoError(t, err)
	assert.Equal(t, before, projectObservationRowCount(t, d))
}

func TestProjectObservationDatabaseIDConcurrentCreateReturnsSingleID(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	const workers = 64
	var wg sync.WaitGroup
	start := make(chan struct{})
	ids := make(chan string, workers)
	errs := make(chan error, workers)

	for range workers {
		wg.Go(func() {
			<-start
			id, err := d.GetOrCreateDatabaseID(ctx)
			if err != nil {
				errs <- err
				return
			}
			ids <- id
		})
	}
	close(start)
	wg.Wait()
	close(ids)
	close(errs)
	require.Empty(t, errs)

	seen := map[string]bool{}
	for id := range ids {
		seen[id] = true
	}
	require.Len(t, seen, 1)
}

func TestProjectIdentityMapUsesPersistedFactsWithoutFilesystemInference(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses POSIX-style temp git paths")
	}
	d := testDB(t)
	ctx := t.Context()

	persistedRoot := filepath.Join(t.TempDir(), "persisted")
	liveRoot := filepath.Join(t.TempDir(), "live")
	mappedRoot := filepath.Join(t.TempDir(), "mapped")
	fileParentRoot := filepath.Join(t.TempDir(), "file-parent")
	require.NoError(t, os.MkdirAll(filepath.Join(persistedRoot, ".git"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(liveRoot, ".git"), 0o755))
	require.NoError(t, os.MkdirAll(mappedRoot, 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(fileParentRoot, ".git"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(persistedRoot, ".git", "config"),
		[]byte("[remote \"origin\"]\n\turl = https://github.com/live/wrong.git\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(liveRoot, ".git", "config"),
		[]byte("[remote \"origin\"]\n\turl = https://github.com/acme/live.git\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(fileParentRoot, ".git", "config"),
		[]byte("[remote \"origin\"]\n\turl = https://github.com/acme/file-parent.git\n"),
		0o644,
	))

	require.NoError(t, d.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			Project:   "persisted",
			Machine:   "laptop",
			RootPath:  persistedRoot,
			GitRemote: "git@github.com:acme/persisted.git",
		},
	))
	require.NoError(t, d.UpsertSession(ctx, Session{
		ID:      "persisted-session",
		Project: "persisted",
		Machine: "laptop",
		Agent:   "codex",
		Cwd:     persistedRoot,
	}))
	require.NoError(t, d.UpsertSession(ctx, Session{
		ID:      "live-session",
		Project: "live",
		Machine: "laptop",
		Agent:   "codex",
		Cwd:     liveRoot,
	}))
	require.NoError(t, d.UpsertSession(ctx, Session{
		ID:      "mapped-session",
		Project: "mapped",
		Machine: "laptop",
		Agent:   "codex",
		Cwd:     filepath.Join(mappedRoot, "feature"),
	}))
	fileParentPath := filepath.Join(fileParentRoot, "session.jsonl")
	require.NoError(t, d.UpsertSession(ctx, Session{
		ID:       "file-parent-session",
		Project:  "file-parent",
		Machine:  "laptop",
		Agent:    "codex",
		FilePath: &fileParentPath,
	}))
	_, err := d.CreateWorktreeProjectMapping(ctx, WorktreeProjectMapping{
		Machine:    "laptop",
		PathPrefix: mappedRoot,
		Project:    "mapped",
		Enabled:    true,
	})
	require.NoError(t, err)
	require.NoError(t, d.UpsertSession(ctx, Session{
		ID:      "remote-session",
		Project: "remote",
		Machine: "remote-host",
		Agent:   "codex",
		Cwd:     "remote-host:/srv/app",
	}))

	before := projectObservationRowCount(t, d)
	got, err := d.BuildProjectIdentityMap(ctx,
		[]string{"persisted", "live", "mapped", "file-parent", "remote", "unknown"},
	)
	require.NoError(t, err)
	assert.Equal(t, before, projectObservationRowCount(t, d))

	require.Equal(t, export.ProjectResolutionResolved, got["persisted"].Resolution)
	require.NotNil(t, got["persisted"].Identity)
	assert.Equal(t, "github.com/acme/persisted", got["persisted"].Identity.NormalizedRemote)

	require.Equal(t, export.ProjectResolutionUnknown, got["live"].Resolution)
	assert.Nil(t, got["live"].Identity)

	require.Equal(t, export.ProjectResolutionUnknown, got["mapped"].Resolution)
	assert.Nil(t, got["mapped"].Identity)

	require.Equal(t, export.ProjectResolutionUnknown, got["file-parent"].Resolution)
	assert.Nil(t, got["file-parent"].Identity)

	assert.Equal(t, export.ProjectResolutionUnknown, got["remote"].Resolution)
	assert.Nil(t, got["remote"].Identity)
	assert.Equal(t, export.ProjectResolutionUnknown, got["unknown"].Resolution)
	assert.Nil(t, got["unknown"].Identity)
}

func TestProjectIdentityMapLegacyFallbackAcceptsWindowsDriveRoots(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()

	require.NoError(t, d.UpsertSession(ctx, Session{
		ID:      "windows-backslash-session",
		Project: "windows-backslash",
		Machine: "windows-host",
		Agent:   "codex",
		Cwd:     `C:\repo\`,
	}))
	require.NoError(t, d.UpsertSession(ctx, Session{
		ID:      "windows-slash-session",
		Project: "windows-slash",
		Machine: "windows-host",
		Agent:   "codex",
		Cwd:     "C:/repo/",
	}))
	require.NoError(t, d.UpsertSession(ctx, Session{
		ID:      "remote-prefixed-session",
		Project: "remote-prefixed",
		Machine: "remote-host",
		Agent:   "codex",
		Cwd:     "host:/srv/repo",
	}))

	got, err := d.BuildProjectIdentityMap(ctx,
		[]string{"windows-backslash", "windows-slash", "remote-prefixed"},
	)
	require.NoError(t, err)

	require.Equal(t, export.ProjectResolutionUnknown, got["windows-backslash"].Resolution)
	assert.Nil(t, got["windows-backslash"].Identity)

	require.Equal(t, export.ProjectResolutionUnknown, got["windows-slash"].Resolution)
	assert.Nil(t, got["windows-slash"].Identity)

	assert.Equal(t, export.ProjectResolutionUnknown, got["remote-prefixed"].Resolution)
	assert.Nil(t, got["remote-prefixed"].Identity)
}

func TestProjectIdentityMapUnknownPersistedObservationUsesLegacyFallback(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	root := filepath.Join(t.TempDir(), "fallback")
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".git"), 0o755))

	require.NoError(t, d.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			Project:    "fallback",
			Machine:    "laptop",
			RootPath:   "remote-host:/srv/app",
			ObservedAt: time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC),
		}), "upsert unresolved persisted observation")
	require.NoError(t, d.UpsertSession(ctx, Session{
		ID:      "fallback-session",
		Project: "fallback",
		Machine: "laptop",
		Agent:   "codex",
		Cwd:     root,
	}))

	got, err := d.BuildProjectIdentityMap(ctx, []string{"fallback"})
	require.NoError(t, err)
	require.Equal(t, export.ProjectResolutionUnknown,
		got["fallback"].Resolution)
	assert.Nil(t, got["fallback"].Identity)
}

func TestProjectIdentityMapLegacyFallbackUsesNoRemoteGitRoot(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	repo := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(repo, ".git"), 0o755))
	subdir := filepath.Join(repo, "pkg", "feature")
	require.NoError(t, os.MkdirAll(subdir, 0o755))

	require.NoError(t, d.UpsertSession(ctx, Session{
		ID:      "git-root-session",
		Project: "git-root",
		Machine: "laptop",
		Agent:   "codex",
		Cwd:     subdir,
	}))

	got, err := d.BuildProjectIdentityMap(ctx, []string{"git-root"})
	require.NoError(t, err)
	require.Equal(t, export.ProjectResolutionUnknown,
		got["git-root"].Resolution)
	assert.Nil(t, got["git-root"].Identity)
}

func TestProjectIdentityMapLegacyFallbackUsesRepoDotWorktreesMapping(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	parent := t.TempDir()
	worktreesDir := filepath.Join(parent, "acme-app.worktrees")

	_, err := d.CreateWorktreeProjectMapping(ctx, WorktreeProjectMapping{
		Machine:    "laptop",
		PathPrefix: parent,
		Layout:     WorktreeMappingLayoutRepoDotWorktrees,
		Enabled:    true,
	})
	require.NoError(t, err)
	require.NoError(t, d.UpsertSession(ctx, Session{
		ID:      "branch-a-session",
		Project: "acme_app",
		Machine: "laptop",
		Agent:   "codex",
		Cwd:     filepath.Join(worktreesDir, "branch-a"),
	}))
	require.NoError(t, d.UpsertSession(ctx, Session{
		ID:      "branch-b-session",
		Project: "acme_app",
		Machine: "laptop",
		Agent:   "codex",
		Cwd:     filepath.Join(worktreesDir, "branch-b"),
	}))

	got, err := d.BuildProjectIdentityMap(ctx, []string{"acme_app"})
	require.NoError(t, err)
	require.Equal(t, export.ProjectResolutionUnknown, got["acme_app"].Resolution)
	assert.Nil(t, got["acme_app"].Identity)
}

func TestProjectIdentityMapLegacyFallbackClosesRowsBeforeMappingLookup(t *testing.T) {
	d := testDB(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	reader := d.rawReader()
	oldMaxOpen := reader.Stats().MaxOpenConnections
	reader.SetMaxOpenConns(1)
	t.Cleanup(func() { reader.SetMaxOpenConns(oldMaxOpen) })

	root := t.TempDir()
	_, err := d.CreateWorktreeProjectMapping(ctx,
		WorktreeProjectMapping{
			Machine:    "laptop",
			PathPrefix: root,
			Project:    "mapped",
			Enabled:    true,
		})
	require.NoError(t, err, "CreateWorktreeProjectMapping")
	require.NoError(t, d.UpsertSession(ctx, Session{
		ID:      "mapped-session",
		Project: "mapped",
		Machine: "laptop",
		Agent:   "codex",
		Cwd:     filepath.Join(root, "pkg"),
	}))

	got, err := d.BuildProjectIdentityMap(ctx, []string{"mapped"})
	require.NoError(t, err)
	require.Equal(t, export.ProjectResolutionUnknown,
		got["mapped"].Resolution)
	assert.Nil(t, got["mapped"].Identity)
}

func projectObservationRowCount(t *testing.T, d *DB) int {
	t.Helper()
	var n int
	require.NoError(t, d.getReader().QueryRow(t.Context(),
		`SELECT COUNT(*) FROM project_identity_observations`,
	).Scan(&n))
	return n
}

func projectIdentitySHA(s string) string {
	sum := sha256.Sum256([]byte(s))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func TestCopySessionMetadataKeepsFreshIdentityOverEmptyPlaceholder(t *testing.T) {
	dir := t.TempDir()
	ctx := t.Context()
	oldPath := filepath.Join(dir, "old.db")
	oldDB, err := Open(ctx, oldPath)
	require.NoError(t, err)
	// The insert trigger leaves a keyless placeholder with no root.
	require.NoError(t, oldDB.UpsertSession(ctx, Session{
		ID: "session-a", Project: "app", Machine: "host", Agent: "antigravity",
	}))
	require.NoError(t, oldDB.Close())

	fresh := testDB(t)
	root := filepath.Join(dir, "workspace")
	require.NoError(t, fresh.UpsertSession(ctx, Session{
		ID: "session-a", Project: "app", Machine: "host", Agent: "antigravity", Cwd: root,
	}))
	require.NoError(t, fresh.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID: "session-a", Project: "app", Machine: "host", RootPath: root,
	}))

	require.NoError(t, fresh.CopySessionMetadataFrom(ctx, oldPath))
	publishable, err := fresh.ListPublishableSessionProjectIdentitySnapshots(ctx, []string{"session-a"}, nil, nil)
	require.NoError(t, err)
	require.Len(t, publishable, 1, "an evidence-free placeholder must not replace the fresh identity")
	assert.Equal(t, root, publishable[0].RootPath)
}

func seedLiveCheckoutSession(t *testing.T, d *DB, id, project, cwd, root, remote string, recorded bool, at time.Time) {
	t.Helper()
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(ctx, Session{ID: id, Project: project, Machine: "local", Agent: "claude", Cwd: cwd}))
	obs := export.ProjectIdentityObservation{
		SessionID: id, Project: project, Machine: "local", RootPath: root, RepositoryPath: root,
		WorktreeRelationship: export.WorktreeMain, GitRemote: remote, SourceRecorded: recorded,
		RemoteResolution: export.ProjectResolutionResolved, ObservedAt: at,
	}
	if !recorded {
		obs.GitRemoteName = "origin"
	}
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, obs))
}

func TestLiveCheckoutRemoteChangeUpdatesSnapshotAndAggregate(t *testing.T) {
	ctx := t.Context()
	d := testDB(t)
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	seedLiveCheckoutSession(t, d, "live-1", "old-name", "/workspace/repo", "/workspace/repo", "https://example.com/org/old-name.git", false, now)
	seedLiveCheckoutSession(t, d, "live-2", "old-name", "/workspace/repo", "/workspace/repo", "https://example.com/org/old-name.git", false, now)
	seedLiveCheckoutSession(t, d, "recorded", "recorded-proj", "/workspace/repo", "/workspace/repo", "https://example.com/org/old-name.git", true, now)

	// Refreshing live-1 with the renamed remote updates live-1 and live-2,
	// prunes superseded aggregates, and keeps source-recorded fixed.
	seedLiveCheckoutSession(t, d, "live-1", "old-name", "/workspace/repo", "/workspace/repo", "https://example.com/org/new-name.git", false, now.Add(time.Hour))

	snaps, err := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"live-1", "live-2", "recorded"})
	require.NoError(t, err)
	assert.Equal(t, "example.com/org/new-name", snaps["live-1"].NormalizedRemote)
	assert.Equal(t, "example.com/org/new-name", snaps["live-2"].NormalizedRemote)
	assert.Equal(t, "example.com/org/old-name", snaps["recorded"].NormalizedRemote)

	// Re-confirming new-name at t3 advances observed_at so a delayed t2 observation is rejected.
	seedLiveCheckoutSession(t, d, "live-1", "old-name", "/workspace/repo", "/workspace/repo", "https://example.com/org/new-name.git", false, now.Add(3*time.Hour))
	applied, err := d.UpsertProjectIdentityObservationWithSnapshotProjectApplied(ctx, export.ProjectIdentityObservation{
		SessionID: "live-1", Project: "old-name", Machine: "local",
		RootPath: "/workspace/repo", RepositoryPath: "/workspace/repo",
		GitRemote: "https://example.com/org/stale-name.git", GitRemoteName: "origin",
		RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now.Add(2 * time.Hour),
	}, "old-name")
	require.NoError(t, err)
	assert.False(t, applied)

	snaps, err = d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"live-1"})
	require.NoError(t, err)
	assert.Equal(t, "example.com/org/new-name", snaps["live-1"].NormalizedRemote)

	// An unseen local session arriving from a stale cache adopts new-name instead of staying unknown.
	seedLiveCheckoutSession(t, d, "unseen-stale", "old-name", "/workspace/repo", "/workspace/repo", "https://example.com/org/stale-name.git", false, now.Add(2*time.Hour))
	snaps, err = d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"unseen-stale"})
	require.NoError(t, err)
	assert.Equal(t, "example.com/org/new-name", snaps["unseen-stale"].NormalizedRemote)

	// Origin-imported sessions keep their authoritative remote even at an older timestamp.
	insertSession(t, d, "origin-old", "origin-proj", func(s *Session) {
		s.Machine, s.Cwd = "local", "/workspace/repo"
	})
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID: "origin-old", Project: "origin-proj", Machine: "local",
		RootPath: "/workspace/repo", RepositoryPath: "/workspace/repo",
		GitRemote: "https://example.com/org/origin-name.git", GitRemoteName: "origin",
		RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now.Add(time.Minute),
		OriginImported: true,
	}))
	snaps, err = d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"origin-old"})
	require.NoError(t, err)
	assert.Equal(t, "example.com/org/origin-name", snaps["origin-old"].NormalizedRemote)

	// Freshness compares root_path and repository_path chronologically across real linked worktrees.
	for _, wt := range []struct {
		id, root, remote string
		at               time.Time
	}{
		{"wt-1", "/workspace/wt-repo/wt1", "https://example.com/org/wt-b.git", now.Add(2 * time.Hour)},
		{"wt-2", "/workspace/wt-repo/wt2", "https://example.com/org/wt-a.git", now.Add(3 * time.Hour)},
		{"wt-stale", "/workspace/wt-repo/wt1", "https://example.com/org/wt-c.git", now.Add(time.Hour)},
	} {
		require.NoError(t, d.UpsertSession(ctx, Session{ID: wt.id, Project: "wt-proj", Machine: "local", Agent: "claude", Cwd: wt.root}))
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: wt.id, Project: "wt-proj", Machine: "local",
			RootPath: wt.root, RepositoryPath: "/workspace/wt-repo",
			WorktreeRelationship: export.WorktreeLinked, GitRemote: wt.remote, GitRemoteName: "origin",
			RemoteResolution: export.ProjectResolutionResolved, ObservedAt: wt.at,
		}))
	}
	snaps, err = d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-1", "wt-2", "wt-stale"})
	require.NoError(t, err)
	assert.Equal(t, "example.com/org/wt-b", snaps["wt-1"].NormalizedRemote)
	assert.Equal(t, "example.com/org/wt-a", snaps["wt-2"].NormalizedRemote)
	assert.Equal(t, "example.com/org/wt-a", snaps["wt-stale"].NormalizedRemote)

	obs, err := d.ListProjectIdentityObservations(ctx, []string{"old-name"})
	require.NoError(t, err)
	require.Len(t, obs, 1)
	assert.Equal(t, "example.com/org/new-name", obs[0].NormalizedRemote)
}

func TestCopySessionMetadataKeepsRenamedCheckoutRemoteAndReconcilesPrunedSiblings(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	oldPath := filepath.Join(dir, "old.db")
	oldDB, err := Open(ctx, oldPath)
	require.NoError(t, err)
	require.NoError(t, oldDB.ConfigureArtifactLocalMachine(ctx, testLocalInstallation))
	oldLiveObs := export.ProjectIdentityObservation{
		SessionID: "s-live", Project: "repo", Machine: "local",
		RootPath: "/workspace/repo", RepositoryPath: "/workspace/repo",
		WorktreeRelationship: export.WorktreeMain, GitRemote: "https://example.com/org/old-name.git",
		GitRemoteName: "origin", RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
	}
	seedTouchSession(t, oldDB, "s-live", "claude", "repo", "/workspace/repo", oldLiveObs, [][]export.ProjectReference{
		repositoryTouchRefsWithRoot(t, oldDB, oldLiveObs),
	})
	oldPrunedObs := oldLiveObs
	oldPrunedObs.SessionID = "s-pruned"
	seedTouchSession(t, oldDB, "s-pruned", "claude", "repo", "/workspace/repo", oldPrunedObs, [][]export.ProjectReference{
		repositoryTouchRefsWithRoot(t, oldDB, oldPrunedObs),
	})
	// Checkout that initially had no remote (machine_root) and gains one before rebuild.
	seedLiveCheckoutSession(t, oldDB, "m-live", "local-repo", "/workspace/local-repo", "/workspace/local-repo", "", false, now)
	seedLiveCheckoutSession(t, oldDB, "m-pruned", "local-repo", "/workspace/local-repo", "/workspace/local-repo", "", false, now)
	// Nested child directory that gains its own .git before rebuild.
	seedLiveCheckoutSession(t, oldDB, "p-keep", "parent", "/workspace/parent", "/workspace/parent", "https://example.com/org/parent.git", false, now)
	seedLiveCheckoutSession(t, oldDB, "c-nested", "parent", "/workspace/parent/child", "/workspace/parent", "https://example.com/org/parent.git", false, now)
	require.NoError(t, oldDB.Close())

	// Fresh DB re-parsed live sessions with updated/new remotes; pruned siblings are restored from old.db.
	fresh := testDB(t)
	require.NoError(t, fresh.ConfigureArtifactLocalMachine(ctx, testLocalInstallation))
	newLiveObs := oldLiveObs
	newLiveObs.GitRemote = "https://example.com/org/new-name.git"
	newLiveObs.ObservedAt = now.Add(time.Hour)
	seedTouchSession(t, fresh, "s-live", "claude", "repo", "/workspace/repo", newLiveObs, [][]export.ProjectReference{nil})
	// Give s-live a tool_call matching old.db's tool_use_id without touches so rebuild recovers old touches.
	_, err = fresh.getWriter().ExecContext(ctx,
		`INSERT INTO tool_calls (message_id, session_id, tool_name, category, tool_use_id, input_json)
		 SELECT id, session_id, 'Read', 'Read', 't0', '{}' FROM messages WHERE session_id = 's-live' AND ordinal = 1`,
	)
	require.NoError(t, err)
	seedLiveCheckoutSession(t, fresh, "m-live", "local-repo", "/workspace/local-repo", "/workspace/local-repo", "https://example.com/org/first-remote.git", false, now.Add(time.Hour))
	seedLiveCheckoutSession(t, fresh, "c-nested", "child", "/workspace/parent/child", "/workspace/parent/child", "https://example.com/org/child.git", false, now.Add(time.Hour))
	_, err = fresh.CopyOrphanedDataFrom(ctx, oldPath)
	require.NoError(t, err)
	require.NoError(t, fresh.CopySessionMetadataFrom(ctx, oldPath))

	snaps, err := fresh.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"s-live", "s-pruned", "m-live", "m-pruned", "p-keep", "c-nested"})
	require.NoError(t, err)
	assert.Equal(t, "example.com/org/new-name", snaps["s-live"].NormalizedRemote)
	assert.Equal(t, "example.com/org/new-name", snaps["s-pruned"].NormalizedRemote)
	assert.Equal(t, "example.com/org/first-remote", snaps["m-live"].NormalizedRemote)
	assert.Equal(t, "example.com/org/first-remote", snaps["m-pruned"].NormalizedRemote)
	assert.Equal(t, "example.com/org/parent", snaps["p-keep"].NormalizedRemote)
	assert.Equal(t, "example.com/org/child", snaps["c-nested"].NormalizedRemote)

	for _, id := range []string{"s-live", "s-pruned"} {
		var rawTouches string
		require.NoError(t, fresh.getReader().QueryRowContext(ctx,
			`SELECT repository_touches FROM tool_calls WHERE session_id = ?`, id,
		).Scan(&rawTouches))
		stored, err := decodeRepositoryTouches(rawTouches)
		require.NoError(t, err)
		require.Len(t, stored, 1, "session %s", id)
		assert.Equal(t, "example.com/org/new-name", stored[0].Identity.NormalizedRemote, "session %s", id)
	}

	obs, err := fresh.ListProjectIdentityObservations(ctx, []string{"repo"})
	require.NoError(t, err)
	require.Len(t, obs, 1)
	assert.Equal(t, "example.com/org/new-name", obs[0].NormalizedRemote)
}

func TestNestedCheckoutBoundariesOnLiveRemoteUpdates(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	t.Run("missing nested git does not adopt parent remote", func(t *testing.T) {
		d := testDB(t)
		seedLiveCheckoutSession(t, d, "nested", "child", "/workspace/parent/child/sub", "/workspace/parent/child", "https://example.com/org/child.git", false, now)
		seedLiveCheckoutSession(t, d, "nested", "parent", "/workspace/parent/child/sub", "/workspace/parent", "https://example.com/org/parent.git", false, now.Add(time.Hour))
		snaps, err := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"nested"})
		require.NoError(t, err)
		assert.Equal(t, "example.com/org/child", snaps["nested"].NormalizedRemote)
		assert.Equal(t, "/workspace/parent/child", snaps["nested"].RootPath)
	})

	t.Run("nested child gaining git preserves parent siblings including Windows paths", func(t *testing.T) {
		for _, pair := range [][2]string{
			{"/workspace/parent", "/workspace/parent/child"},
			{`C:\workspace\parent`, `C:\workspace\parent\child`},
		} {
			d := testDB(t)
			parent, child := pair[0], pair[1]
			seedLiveCheckoutSession(t, d, "parent-1", "parent", parent, parent, "https://example.com/org/parent.git", false, now)
			seedLiveCheckoutSession(t, d, "child-sess", "parent", child, parent, "https://example.com/org/parent.git", false, now.Add(time.Minute))
			seedLiveCheckoutSession(t, d, "child-sess", "child", child, child, "https://example.com/org/child.git", false, now.Add(time.Hour))

			snaps, err := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"parent-1", "child-sess"})
			require.NoError(t, err)
			assert.Equal(t, "example.com/org/parent", snaps["parent-1"].NormalizedRemote)
			assert.Equal(t, "example.com/org/child", snaps["child-sess"].NormalizedRemote)
		}
	})
}

func TestWriteSessionBatchPromotesCarriedStaleTouchesToLiveRemote(t *testing.T) {
	ctx := t.Context()
	d := testDB(t)
	require.NoError(t, d.ConfigureArtifactLocalMachine(ctx, testLocalInstallation))
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	oldObs := export.ProjectIdentityObservation{
		SessionID: "batch-1", Project: "repo", Machine: "local",
		RootPath: "/workspace/repo", RepositoryPath: "/workspace/repo",
		WorktreeRelationship: export.WorktreeMain, GitRemote: "https://example.com/org/old-name.git",
		GitRemoteName: "origin", RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
	}
	staleTouches := repositoryTouchRefsWithRoot(t, d, oldObs)
	seedTouchSession(t, d, "batch-1", "claude", "repo", "/workspace/repo", oldObs, [][]export.ProjectReference{staleTouches})

	// Batch reparse carries stale A touches while live session observation sees B.
	newObs := oldObs
	newObs.GitRemote = "https://example.com/org/new-name.git"
	newObs.ObservedAt = now.Add(time.Hour)
	snapProj := "repo"
	_, err := d.WriteSessionBatchContext(ctx, []SessionBatchWrite{{
		Session: Session{
			ID: "batch-1", Project: "repo", Machine: "local", Agent: "claude", Cwd: "/workspace/repo",
			StartedAt: Ptr("2026-07-28T12:00:00Z"), EndedAt: Ptr("2026-07-28T12:02:00Z"),
		},
		Messages: []Message{
			{SessionID: "batch-1", Ordinal: 0, Role: "user", Timestamp: "2026-07-28T12:00:00Z"},
			{SessionID: "batch-1", Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:01:00Z", ToolCalls: []ToolCall{{ToolUseID: "t0", ToolName: "Read", RepositoryTouches: staleTouches}}},
		},
		ReplaceMessages:         true,
		IdentityObservation:     newObs,
		IdentitySnapshotProject: &snapProj,
	}})
	require.NoError(t, err)

	var raw string
	require.NoError(t, d.getReader().QueryRowContext(ctx,
		`SELECT repository_touches FROM tool_calls WHERE session_id = 'batch-1'`,
	).Scan(&raw))
	stored, err := decodeRepositoryTouches(raw)
	require.NoError(t, err)
	require.Len(t, stored, 1)
	assert.Equal(t, "example.com/org/new-name", stored[0].Identity.NormalizedRemote)

	// An unseen session arriving from a stale cache adopts new-name for both snapshot and touches.
	staleNewObs := oldObs
	staleNewObs.SessionID = "batch-stale-new"
	staleNewObs.ObservedAt = now.Add(30 * time.Minute)
	_, err = d.WriteSessionBatchContext(ctx, []SessionBatchWrite{{
		Session: Session{
			ID: "batch-stale-new", Project: "repo", Machine: "local", Agent: "claude", Cwd: "/workspace/repo",
			StartedAt: Ptr("2026-07-28T12:00:00Z"), EndedAt: Ptr("2026-07-28T12:02:00Z"),
		},
		Messages: []Message{
			{SessionID: "batch-stale-new", Ordinal: 0, Role: "user", Timestamp: "2026-07-28T12:00:00Z"},
			{SessionID: "batch-stale-new", Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:01:00Z", ToolCalls: []ToolCall{{ToolUseID: "t0", ToolName: "Read", RepositoryTouches: staleTouches}}},
		},
		ReplaceMessages:         true,
		IdentityObservation:     staleNewObs,
		IdentitySnapshotProject: &snapProj,
	}})
	require.NoError(t, err)
	require.NoError(t, d.getReader().QueryRowContext(ctx,
		`SELECT repository_touches FROM tool_calls WHERE session_id = 'batch-stale-new'`,
	).Scan(&raw))
	stored, err = decodeRepositoryTouches(raw)
	require.NoError(t, err)
	require.Len(t, stored, 1)
	assert.Equal(t, "example.com/org/new-name", stored[0].Identity.NormalizedRemote)

	// Unchanged cached session observation must not overwrite a freshly discovered touch.
	freshRepoObs := export.ProjectIdentityObservation{
		SessionID: "batch-fresh-touch", Project: "other", Machine: "local",
		RootPath: "/workspace/other", RepositoryPath: "/workspace/other",
		WorktreeRelationship: export.WorktreeMain, GitRemote: "https://example.com/org/other-old.git",
		GitRemoteName: "origin", RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
	}
	seedTouchSession(t, d, "batch-fresh-touch", "claude", "other", "/workspace/other", freshRepoObs, nil)
	freshTouchObs := freshRepoObs
	freshTouchObs.GitRemote = "https://example.com/org/other-new.git"
	freshTouches := repositoryTouchRefsWithRoot(t, d, freshTouchObs)
	otherProj := "other"
	_, err = d.WriteSessionBatchContext(ctx, []SessionBatchWrite{{
		Session: Session{
			ID: "batch-fresh-touch", Project: "other", Machine: "local", Agent: "claude", Cwd: "/workspace/other",
			StartedAt: Ptr("2026-07-28T12:00:00Z"), EndedAt: Ptr("2026-07-28T12:02:00Z"),
		},
		Messages: []Message{
			{SessionID: "batch-fresh-touch", Ordinal: 0, Role: "user", Timestamp: "2026-07-28T12:00:00Z"},
			{SessionID: "batch-fresh-touch", Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:01:00Z", ToolCalls: []ToolCall{{ToolUseID: "t0", ToolName: "Read", RepositoryTouches: freshTouches}}},
		},
		ReplaceMessages:         true,
		IdentityObservation:     freshRepoObs,
		IdentitySnapshotProject: &otherProj,
	}})
	require.NoError(t, err)
	require.NoError(t, d.getReader().QueryRowContext(ctx,
		`SELECT repository_touches FROM tool_calls WHERE session_id = 'batch-fresh-touch'`,
	).Scan(&raw))
	stored, err = decodeRepositoryTouches(raw)
	require.NoError(t, err)
	require.Len(t, stored, 1)
	assert.Equal(t, "example.com/org/other-new", stored[0].Identity.NormalizedRemote)

	// A delayed stale-rejected batch must not replace saved new-name touches with old-name.
	delayedObs := oldObs
	delayedObs.ObservedAt = now.Add(30 * time.Minute)
	_, err = d.WriteSessionBatchContext(ctx, []SessionBatchWrite{{
		Session: Session{
			ID: "batch-1", Project: "repo", Machine: "local", Agent: "claude", Cwd: "/workspace/repo",
			StartedAt: Ptr("2026-07-28T12:00:00Z"), EndedAt: Ptr("2026-07-28T12:03:00Z"),
		},
		Messages: []Message{
			{SessionID: "batch-1", Ordinal: 0, Role: "user", Timestamp: "2026-07-28T12:00:00Z"},
			{SessionID: "batch-1", Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:01:00Z", ToolCalls: []ToolCall{{ToolUseID: "t0", ToolName: "Edit", RepositoryTouches: staleTouches}}},
		},
		ReplaceMessages:         true,
		IdentityObservation:     delayedObs,
		IdentitySnapshotProject: &snapProj,
	}})
	require.NoError(t, err)
	require.NoError(t, d.getReader().QueryRowContext(ctx,
		`SELECT repository_touches FROM tool_calls WHERE session_id = 'batch-1'`,
	).Scan(&raw))
	stored, err = decodeRepositoryTouches(raw)
	require.NoError(t, err)
	require.Len(t, stored, 1)
	assert.Equal(t, "example.com/org/new-name", stored[0].Identity.NormalizedRemote)

	// Two existing sibling sessions arriving in one batch with fresh B and cached A touches both end on B.
	sibOld := export.ProjectIdentityObservation{
		SessionID: "sib-1", Project: "sib", Machine: "local",
		RootPath: "/workspace/sib", RepositoryPath: "/workspace/sib",
		WorktreeRelationship: export.WorktreeMain, GitRemote: "https://example.com/org/sib-old.git",
		GitRemoteName: "origin", RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
	}
	sibStaleTouches := repositoryTouchRefsWithRoot(t, d, sibOld)
	seedTouchSession(t, d, "sib-1", "claude", "sib", "/workspace/sib", sibOld, [][]export.ProjectReference{sibStaleTouches})
	sibOld2 := sibOld
	sibOld2.SessionID = "sib-2"
	seedTouchSession(t, d, "sib-2", "claude", "sib", "/workspace/sib", sibOld2, [][]export.ProjectReference{sibStaleTouches})

	sibNew1 := sibOld
	sibNew1.GitRemote = "https://example.com/org/sib-new.git"
	sibNew1.ObservedAt = now.Add(time.Hour)
	sibNew2 := sibNew1
	sibNew2.SessionID = "sib-2"
	sibProj := "sib"
	_, err = d.WriteSessionBatchContext(ctx, []SessionBatchWrite{
		{
			Session: Session{ID: "sib-1", Project: "sib", Machine: "local", Agent: "claude", Cwd: "/workspace/sib", StartedAt: Ptr("2026-07-28T12:00:00Z"), EndedAt: Ptr("2026-07-28T12:02:00Z")},
			Messages: []Message{
				{SessionID: "sib-1", Ordinal: 0, Role: "user", Timestamp: "2026-07-28T12:00:00Z"},
				{SessionID: "sib-1", Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:01:00Z", ToolCalls: []ToolCall{{ToolUseID: "t0", ToolName: "Edit", RepositoryTouches: sibStaleTouches}}},
			},
			ReplaceMessages: true, IdentityObservation: sibNew1, IdentitySnapshotProject: &sibProj,
		},
		{
			Session: Session{ID: "sib-2", Project: "sib", Machine: "local", Agent: "claude", Cwd: "/workspace/sib", StartedAt: Ptr("2026-07-28T12:00:00Z"), EndedAt: Ptr("2026-07-28T12:02:00Z")},
			Messages: []Message{
				{SessionID: "sib-2", Ordinal: 0, Role: "user", Timestamp: "2026-07-28T12:00:00Z"},
				{SessionID: "sib-2", Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:01:00Z", ToolCalls: []ToolCall{{ToolUseID: "t0", ToolName: "Edit", RepositoryTouches: sibStaleTouches}}},
			},
			ReplaceMessages: true, IdentityObservation: sibNew2, IdentitySnapshotProject: &sibProj,
		},
	})
	require.NoError(t, err)
	for _, id := range []string{"sib-1", "sib-2"} {
		require.NoError(t, d.getReader().QueryRowContext(ctx,
			`SELECT repository_touches FROM tool_calls WHERE session_id = ?`, id,
		).Scan(&raw))
		stored, err = decodeRepositoryTouches(raw)
		require.NoError(t, err)
		require.Len(t, stored, 1, "session %s", id)
		assert.Equal(t, "example.com/org/sib-new", stored[0].Identity.NormalizedRemote, "session %s", id)
	}

	// Distinct linked worktrees sharing one repository in one batch promote each worktree's own root touches.
	wtOld1 := export.ProjectIdentityObservation{
		SessionID: "wt-batch-1", Project: "wt-b", Machine: "local",
		RootPath: "/workspace/wt-batch/wt1", RepositoryPath: "/workspace/wt-batch",
		WorktreeRelationship: export.WorktreeLinked, GitRemote: "https://example.com/org/wt-old.git",
		GitRemoteName: "origin", RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
	}
	wtOld2 := wtOld1
	wtOld2.SessionID, wtOld2.RootPath = "wt-batch-2", "/workspace/wt-batch/wt2"
	wtTouches1 := repositoryTouchRefsWithRoot(t, d, wtOld1)
	wtTouches2 := repositoryTouchRefsWithRoot(t, d, wtOld2)
	seedTouchSession(t, d, "wt-batch-1", "claude", "wt-b", wtOld1.RootPath, wtOld1, [][]export.ProjectReference{wtTouches1})
	seedTouchSession(t, d, "wt-batch-2", "claude", "wt-b", wtOld2.RootPath, wtOld2, [][]export.ProjectReference{wtTouches2})

	wtNew1 := wtOld1
	wtNew1.GitRemote, wtNew1.ObservedAt = "https://example.com/org/wt-new.git", now.Add(time.Hour)
	wtNew2 := wtOld2
	wtNew2.GitRemote, wtNew2.ObservedAt = "https://example.com/org/wt-new.git", now.Add(time.Hour)
	wtProj := "wt-b"
	_, err = d.WriteSessionBatchContext(ctx, []SessionBatchWrite{
		{
			Session: Session{ID: "wt-batch-1", Project: "wt-b", Machine: "local", Agent: "claude", Cwd: wtOld1.RootPath, StartedAt: Ptr("2026-07-28T12:00:00Z"), EndedAt: Ptr("2026-07-28T12:02:00Z")},
			Messages: []Message{
				{SessionID: "wt-batch-1", Ordinal: 0, Role: "user", Timestamp: "2026-07-28T12:00:00Z"},
				{SessionID: "wt-batch-1", Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:01:00Z", ToolCalls: []ToolCall{{ToolUseID: "t0", ToolName: "Edit", RepositoryTouches: wtTouches1}}},
			},
			ReplaceMessages: true, IdentityObservation: wtNew1, IdentitySnapshotProject: &wtProj,
		},
		{
			Session: Session{ID: "wt-batch-2", Project: "wt-b", Machine: "local", Agent: "claude", Cwd: wtOld2.RootPath, StartedAt: Ptr("2026-07-28T12:00:00Z"), EndedAt: Ptr("2026-07-28T12:02:00Z")},
			Messages: []Message{
				{SessionID: "wt-batch-2", Ordinal: 0, Role: "user", Timestamp: "2026-07-28T12:00:00Z"},
				{SessionID: "wt-batch-2", Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:01:00Z", ToolCalls: []ToolCall{{ToolUseID: "t0", ToolName: "Edit", RepositoryTouches: wtTouches2}}},
			},
			ReplaceMessages: true, IdentityObservation: wtNew2, IdentitySnapshotProject: &wtProj,
		},
	})
	require.NoError(t, err)
	for _, id := range []string{"wt-batch-1", "wt-batch-2"} {
		require.NoError(t, d.getReader().QueryRowContext(ctx,
			`SELECT repository_touches FROM tool_calls WHERE session_id = ?`, id,
		).Scan(&raw))
		stored, err = decodeRepositoryTouches(raw)
		require.NoError(t, err)
		require.Len(t, stored, 1, "session %s", id)
		assert.Equal(t, "example.com/org/wt-new", stored[0].Identity.NormalizedRemote, "session %s", id)
	}
}

func TestDeletedEphemeralWorktreeInheritsUnambiguousRemote(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name           string
		worktreePath   string
		worktreeFirst  bool
		seedExtra      func(t *testing.T, d *DB)
		wantRemote     string
		wantKeySource  string
		wantResolution export.ProjectResolution
	}{
		{
			name:           "main then deleted roborev worktree",
			worktreePath:   "/home/user/.roborev/ci-worktrees/my_app/roborev-ci-10-20",
			wantRemote:     "example.com/org/my-app",
			wantKeySource:  export.ProjectIdentityKeySourceGitRemote,
			wantResolution: export.ProjectResolutionResolved,
		},
		{
			name:           "deleted roborev worktree then main",
			worktreePath:   "/home/user/.roborev/ci-worktrees/my_app/roborev-ci-10-21",
			worktreeFirst:  true,
			wantRemote:     "example.com/org/my-app",
			wantKeySource:  export.ProjectIdentityKeySourceGitRemote,
			wantResolution: export.ProjectResolutionResolved,
		},
		{
			name:           "deleted claude worktree",
			worktreePath:   "/workspace/my-app/.claude/worktrees/wt-1",
			wantRemote:     "example.com/org/my-app",
			wantKeySource:  export.ProjectIdentityKeySourceGitRemote,
			wantResolution: export.ProjectResolutionResolved,
		},
		{
			name:         "active worktree mapping",
			worktreePath: "/custom/ephemeral/run-1",
			seedExtra: func(t *testing.T, d *DB) {
				t.Helper()
				_, err := d.CreateWorktreeProjectMapping(ctx, WorktreeProjectMapping{
					Machine:    "local",
					PathPrefix: "/custom/ephemeral",
					Layout:     WorktreeMappingLayoutExplicit,
					Project:    "my_app",
					Enabled:    true,
				})
				require.NoError(t, err)
			},
			wantRemote:     "example.com/org/my-app",
			wantKeySource:  export.ProjectIdentityKeySourceGitRemote,
			wantResolution: export.ProjectResolutionResolved,
		},
		{
			name:         "conflicting remotes block inheritance",
			worktreePath: "/home/user/.roborev/ci-worktrees/my_app/roborev-ci-10-22",
			seedExtra: func(t *testing.T, d *DB) {
				t.Helper()
				require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
					Project:          "my_app",
					Machine:          "local",
					RootPath:         "/workspace/other-clone",
					RepositoryPath:   "/workspace/other-clone",
					GitRemote:        "https://example.com/other/my-app.git",
					RemoteResolution: export.ProjectResolutionResolved,
					ObservedAt:       now,
				}))
			},
			wantKeySource:  export.ProjectIdentityKeySourceRootPath,
			wantResolution: export.ProjectResolutionUnknown,
		},
		{
			name:         "ambiguous observation blocks inheritance",
			worktreePath: "/home/user/.roborev/ci-worktrees/my_app/roborev-ci-10-23",
			seedExtra: func(t *testing.T, d *DB) {
				t.Helper()
				require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
					Project:              "my_app",
					Machine:              "local",
					RootPath:             "/workspace/ambig",
					RepositoryPath:       "/workspace/ambig",
					RemoteResolution:     export.ProjectResolutionAmbiguous,
					RemoteCandidateCount: 2,
					ObservedAt:           now,
				}))
			},
			wantKeySource:  export.ProjectIdentityKeySourceRootPath,
			wantResolution: export.ProjectResolutionUnknown,
		},
		{
			name:         "remote-less machine_root repo blocks inheritance",
			worktreePath: "/home/user/.roborev/ci-worktrees/my_app/roborev-ci-10-24",
			seedExtra: func(t *testing.T, d *DB) {
				t.Helper()
				require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
					Project:              "my_app",
					Machine:              "local",
					RootPath:             "/workspace/local-only",
					RepositoryPath:       "/workspace/local-only",
					WorktreeRelationship: export.WorktreeMain,
					RemoteResolution:     export.ProjectResolutionResolved,
					ObservedAt:           now,
				}))
			},
			wantKeySource:  export.ProjectIdentityKeySourceRootPath,
			wantResolution: export.ProjectResolutionUnknown,
		},
		{
			name:           "bare roborev leaf without repo does not inherit",
			worktreePath:   "/home/user/.roborev/ci-worktrees/roborev-ci-10-25",
			wantKeySource:  export.ProjectIdentityKeySourceRootPath,
			wantResolution: export.ProjectResolutionUnknown,
		},
		{
			name:           "ordinary non-worktree directory does not inherit",
			worktreePath:   "/tmp/my_app",
			wantKeySource:  export.ProjectIdentityKeySourceRootPath,
			wantResolution: export.ProjectResolutionUnknown,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			writeMain := func() {
				require.NoError(t, d.UpsertSession(ctx, Session{
					ID: "main-sess", Project: "my_app", Machine: "local",
					Agent: "claude", Cwd: "/workspace/my-app",
				}))
				require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
					SessionID:            "main-sess",
					Project:              "my_app",
					Machine:              "local",
					RootPath:             "/workspace/my-app",
					RepositoryPath:       "/workspace/my-app",
					WorktreeRelationship: export.WorktreeMain,
					GitRemote:            "https://example.com/org/my-app.git",
					GitRemoteName:        "origin",
					RemoteResolution:     export.ProjectResolutionResolved,
					ObservedAt:           now,
				}))
			}
			writeWorktree := func() {
				require.NoError(t, d.UpsertSession(ctx, Session{
					ID: "wt-sess", Project: "my_app", Machine: "local",
					Agent: "codex", Cwd: tc.worktreePath,
				}))
				require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
					SessionID:        "wt-sess",
					Project:          "my_app",
					Machine:          "local",
					RootPath:         tc.worktreePath,
					RemoteResolution: export.ProjectResolutionUnknown,
					CheckoutMissing:  true,
					ObservedAt:       now.Add(time.Minute),
				}))
			}

			if tc.seedExtra != nil {
				tc.seedExtra(t, d)
			}
			if tc.worktreeFirst {
				writeWorktree()
				writeMain()
			} else {
				writeMain()
				writeWorktree()
			}

			snaps, err := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-sess"})
			require.NoError(t, err)
			require.Contains(t, snaps, "wt-sess")
			assert.Equal(t, tc.wantRemote, snaps["wt-sess"].NormalizedRemote)
			assert.Equal(t, tc.wantKeySource, snaps["wt-sess"].KeySource)
			assert.Equal(t, tc.wantResolution, snaps["wt-sess"].RemoteResolution)
			if tc.wantRemote != "" {
				assert.Equal(t, export.WorktreeLinked, snaps["wt-sess"].WorktreeRelationship)
				// Ensure stale unknown observation was superseded in the aggregate table.
				obs, err := d.ListProjectIdentityObservations(ctx, []string{"my_app"})
				require.NoError(t, err)
				for _, row := range obs {
					if row.RootPath == tc.worktreePath {
						assert.Equal(t, tc.wantRemote, row.NormalizedRemote)
						assert.Equal(t, export.ProjectResolutionResolved, row.RemoteResolution)
					}
				}
			}
		})
	}

	t.Run("different machine does not inherit", func(t *testing.T) {
		d := testDB(t)
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			Project:          "my_app",
			Machine:          "other-host",
			RootPath:         "/workspace/my-app",
			RepositoryPath:   "/workspace/my-app",
			GitRemote:        "https://example.com/org/my-app.git",
			RemoteResolution: export.ProjectResolutionResolved,
			ObservedAt:       now,
		}))
		wtPath := "/home/user/.roborev/ci-worktrees/my_app/roborev-ci-10-30"
		require.NoError(t, d.UpsertSession(ctx, Session{
			ID: "wt-other-machine", Project: "my_app", Machine: "local",
			Agent: "codex", Cwd: wtPath,
		}))
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID:        "wt-other-machine",
			Project:          "my_app",
			Machine:          "local",
			RootPath:         wtPath,
			RemoteResolution: export.ProjectResolutionUnknown,
			CheckoutMissing:  true,
			ObservedAt:       now.Add(time.Minute),
		}))
		snaps, err := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-other-machine"})
		require.NoError(t, err)
		assert.Empty(t, snaps["wt-other-machine"].NormalizedRemote)
		assert.Equal(t, export.ProjectResolutionUnknown, snaps["wt-other-machine"].RemoteResolution)
	})
}

func TestInheritedWorktreeRemoteReevaluatesAndRetracts(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	seedMainAndInherited := func(t *testing.T, d *DB) string {
		t.Helper()
		require.NoError(t, d.UpsertSession(ctx, Session{
			ID: "main-sess", Project: "my_app", Machine: "local",
			Agent: "claude", Cwd: "/workspace/my-app",
		}))
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID:            "main-sess",
			Project:              "my_app",
			Machine:              "local",
			RootPath:             "/workspace/my-app",
			RepositoryPath:       "/workspace/my-app",
			WorktreeRelationship: export.WorktreeMain,
			GitRemote:            "https://example.com/org/old-app.git",
			GitRemoteName:        "origin",
			RemoteResolution:     export.ProjectResolutionResolved,
			ObservedAt:           now,
		}))
		wtPath := "/home/user/.roborev/ci-worktrees/my_app/roborev-ci-10-1"
		require.NoError(t, d.UpsertSession(ctx, Session{
			ID: "wt-1", Project: "my_app", Machine: "local",
			Agent: "codex", Cwd: wtPath,
		}))
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID:        "wt-1",
			Project:          "my_app",
			Machine:          "local",
			RootPath:         wtPath,
			RemoteResolution: export.ProjectResolutionUnknown,
			CheckoutMissing:  true,
			ObservedAt:       now.Add(time.Minute),
		}))
		snaps, err := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-1"})
		require.NoError(t, err)
		require.Equal(t, "example.com/org/old-app", snaps["wt-1"].NormalizedRemote)
		return wtPath
	}

	t.Run("supporting checkout rename updates inherited worktrees and allows new inheritance", func(t *testing.T) {
		d := testDB(t)
		seedMainAndInherited(t, d)

		// Rename the surviving checkout from old-app to new-app.
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID:            "main-sess",
			Project:              "my_app",
			Machine:              "local",
			RootPath:             "/workspace/my-app",
			RepositoryPath:       "/workspace/my-app",
			WorktreeRelationship: export.WorktreeMain,
			GitRemote:            "https://example.com/org/new-app.git",
			GitRemoteName:        "origin",
			RemoteResolution:     export.ProjectResolutionResolved,
			ObservedAt:           now.Add(time.Hour),
		}))

		snaps, err := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-1"})
		require.NoError(t, err)
		assert.Equal(t, "example.com/org/new-app", snaps["wt-1"].NormalizedRemote)
		assert.Equal(t, export.ProjectResolutionResolved, snaps["wt-1"].RemoteResolution)

		// A new deleted worktree must cleanly inherit new-app without being blocked by old-app.
		wt2 := "/home/user/.roborev/ci-worktrees/my_app/roborev-ci-10-2"
		require.NoError(t, d.UpsertSession(ctx, Session{
			ID: "wt-2", Project: "my_app", Machine: "local",
			Agent: "codex", Cwd: wt2,
		}))
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID:        "wt-2",
			Project:          "my_app",
			Machine:          "local",
			RootPath:         wt2,
			RemoteResolution: export.ProjectResolutionUnknown,
			CheckoutMissing:  true,
			ObservedAt:       now.Add(2 * time.Hour),
		}))
		snaps2, err := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-2"})
		require.NoError(t, err)
		assert.Equal(t, "example.com/org/new-app", snaps2["wt-2"].NormalizedRemote)
	})

	t.Run("later conflicting remote retracts inherited worktree without touching direct observations", func(t *testing.T) {
		d := testDB(t)
		seedMainAndInherited(t, d)

		// A directly observed worktree must remain untouched on retraction.
		require.NoError(t, d.UpsertSession(ctx, Session{
			ID: "direct-wt", Project: "my_app", Machine: "local",
			Agent: "codex", Cwd: "/workspace/my-app/.claude/worktrees/direct",
		}))
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID:            "direct-wt",
			Project:              "my_app",
			Machine:              "local",
			RootPath:             "/workspace/my-app/.claude/worktrees/direct",
			RepositoryPath:       "/workspace/my-app",
			WorktreeRelationship: export.WorktreeLinked,
			GitRemote:            "https://example.com/org/old-app.git",
			GitRemoteName:        "origin",
			RemoteResolution:     export.ProjectResolutionResolved,
			ObservedAt:           now.Add(2 * time.Minute),
		}))

		// Conflicting repository with the same project label arrives.
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			Project:              "my_app",
			Machine:              "local",
			RootPath:             "/workspace/other-my-app",
			RepositoryPath:       "/workspace/other-my-app",
			WorktreeRelationship: export.WorktreeMain,
			GitRemote:            "https://example.com/other/my-app.git",
			GitRemoteName:        "origin",
			RemoteResolution:     export.ProjectResolutionResolved,
			ObservedAt:           now.Add(time.Hour),
		}))

		snaps, err := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-1", "direct-wt"})
		require.NoError(t, err)
		assert.Empty(t, snaps["wt-1"].NormalizedRemote)
		assert.Equal(t, export.ProjectResolutionUnknown, snaps["wt-1"].RemoteResolution)
		assert.Equal(t, export.ProjectIdentityKeySourceRootPath, snaps["wt-1"].KeySource)
		assert.Equal(t, "example.com/org/old-app", snaps["direct-wt"].NormalizedRemote)
		assert.Equal(t, export.ProjectResolutionResolved, snaps["direct-wt"].RemoteResolution)
	})

	t.Run("later remote-less machine_root retracts inherited worktree", func(t *testing.T) {
		d := testDB(t)
		seedMainAndInherited(t, d)

		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			Project:              "my_app",
			Machine:              "local",
			RootPath:             "/workspace/local-only-my-app",
			RepositoryPath:       "/workspace/local-only-my-app",
			WorktreeRelationship: export.WorktreeMain,
			RemoteResolution:     export.ProjectResolutionResolved,
			ObservedAt:           now.Add(time.Hour),
		}))

		snaps, err := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-1"})
		require.NoError(t, err)
		assert.Empty(t, snaps["wt-1"].NormalizedRemote)
		assert.Equal(t, export.ProjectResolutionUnknown, snaps["wt-1"].RemoteResolution)
	})
}

func TestCopySessionMetadataPreservesRecoveredWorktreeRemote(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	wtPath := "/home/user/.roborev/ci-worktrees/my_app/roborev-ci-40-1"

	oldPath := filepath.Join(dir, "old.db")
	oldDB, err := Open(ctx, oldPath)
	require.NoError(t, err)
	require.NoError(t, oldDB.UpsertSession(ctx, Session{
		ID: "wt-old", Project: "my_app", Machine: "local",
		Agent: "codex", Cwd: wtPath,
	}))
	require.NoError(t, oldDB.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:        "wt-old",
		Project:          "my_app",
		Machine:          "local",
		RootPath:         wtPath,
		RemoteResolution: export.ProjectResolutionUnknown,
		ObservedAt:       now,
	}))
	require.NoError(t, oldDB.Close())

	fresh := testDB(t)
	require.NoError(t, fresh.UpsertSession(ctx, Session{
		ID: "main-sess", Project: "my_app", Machine: "local",
		Agent: "claude", Cwd: "/workspace/my-app",
	}))
	require.NoError(t, fresh.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:            "main-sess",
		Project:              "my_app",
		Machine:              "local",
		RootPath:             "/workspace/my-app",
		RepositoryPath:       "/workspace/my-app",
		WorktreeRelationship: export.WorktreeMain,
		GitRemote:            "https://example.com/org/my-app.git",
		GitRemoteName:        "origin",
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           now.Add(time.Hour),
	}))
	require.NoError(t, fresh.UpsertSession(ctx, Session{
		ID: "wt-old", Project: "my_app", Machine: "local",
		Agent: "codex", Cwd: wtPath,
	}))
	require.NoError(t, fresh.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:        "wt-old",
		Project:          "my_app",
		Machine:          "local",
		RootPath:         wtPath,
		RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutMissing:  true,
		ObservedAt:       now.Add(time.Hour),
	}))

	require.NoError(t, fresh.CopySessionMetadataFrom(ctx, oldPath))

	snaps, err := fresh.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-old"})
	require.NoError(t, err)
	require.Contains(t, snaps, "wt-old")
	assert.Equal(t, "example.com/org/my-app", snaps["wt-old"].NormalizedRemote)
	assert.Equal(t, export.ProjectResolutionResolved, snaps["wt-old"].RemoteResolution)
	assert.Equal(t, export.ProjectIdentityKeySourceGitRemote, snaps["wt-old"].KeySource)
}

func TestInheritedWorktreeAggregatePreservesDirectEvidenceAndMixedProvenance(t *testing.T) {
	ctx := t.Context()
	d := testDB(t)
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	sharedWT := "/workspace/my-app/.claude/worktrees/shared"

	// Direct observation on a worktree creates authoritative aggregate evidence.
	require.NoError(t, d.UpsertSession(ctx, Session{
		ID: "direct-wt", Project: "my_app", Machine: "local",
		Agent: "codex", Cwd: sharedWT,
	}))
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:            "direct-wt",
		Project:              "my_app",
		Machine:              "local",
		RootPath:             sharedWT,
		RepositoryPath:       "/workspace/my-app",
		WorktreeRelationship: export.WorktreeLinked,
		GitRemote:            "https://example.com/org/my-app.git",
		GitRemoteName:        "origin",
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           now,
	}))

	// Refreshing direct-wt after the worktree disappears must not downgrade its
	// aggregate to remote_inherited=1 or erase direct metadata.
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:        "direct-wt",
		Project:          "my_app",
		Machine:          "local",
		RootPath:         sharedWT,
		RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutMissing:  true,
		ObservedAt:       now.Add(5 * time.Minute),
	}))

	var aggInherited int
	var aggRemoteName, aggRepoPath string
	require.NoError(t, d.getReader().QueryRowContext(ctx, `
		SELECT remote_inherited, git_remote_name, repository_path
		FROM project_identity_observations
		WHERE project = 'my_app' AND machine = 'local' AND root_path = ?`,
		sharedWT,
	).Scan(&aggInherited, &aggRemoteName, &aggRepoPath))
	assert.Equal(t, 0, aggInherited, "direct aggregate must stay authoritative")
	assert.Equal(t, "origin", aggRemoteName)
	assert.Equal(t, "/workspace/my-app", aggRepoPath)

	// A second session parsed after deletion on the same worktree root inherits
	// the remote, creating mixed provenance under the same direct aggregate.
	require.NoError(t, d.UpsertSession(ctx, Session{
		ID: "inherited-same-root", Project: "my_app", Machine: "local",
		Agent: "codex", Cwd: sharedWT,
	}))
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:        "inherited-same-root",
		Project:          "my_app",
		Machine:          "local",
		RootPath:         sharedWT,
		RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutMissing:  true,
		ObservedAt:       now.Add(10 * time.Minute),
	}))
	// Another deleted worktree can also still inherit from the preserved direct aggregate.
	require.NoError(t, d.UpsertSession(ctx, Session{
		ID: "other-wt", Project: "my_app", Machine: "local",
		Agent: "codex", Cwd: "/workspace/my-app/.claude/worktrees/other",
	}))
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:        "other-wt",
		Project:          "my_app",
		Machine:          "local",
		RootPath:         "/workspace/my-app/.claude/worktrees/other",
		RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutMissing:  true,
		ObservedAt:       now.Add(15 * time.Minute),
	}))

	beforeConflict, err := d.ListSessionProjectIdentitySnapshotsByID(
		ctx, []string{"direct-wt", "inherited-same-root", "other-wt"},
	)
	require.NoError(t, err)
	assert.Equal(t, "example.com/org/my-app", beforeConflict["inherited-same-root"].NormalizedRemote)
	assert.Equal(t, "example.com/org/my-app", beforeConflict["other-wt"].NormalizedRemote)

	// Conflicting repo arrives: inherited-same-root must still be retracted even
	// though its shared aggregate had remote_inherited=0, while direct-wt stays resolved.
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		Project:              "my_app",
		Machine:              "local",
		RootPath:             "/workspace/other-my-app",
		RepositoryPath:       "/workspace/other-my-app",
		WorktreeRelationship: export.WorktreeMain,
		GitRemote:            "https://example.com/other/my-app.git",
		GitRemoteName:        "origin",
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           now.Add(time.Hour),
	}))

	afterConflict, err := d.ListSessionProjectIdentitySnapshotsByID(
		ctx, []string{"direct-wt", "inherited-same-root", "other-wt"},
	)
	require.NoError(t, err)
	assert.Equal(t, "example.com/org/my-app", afterConflict["direct-wt"].NormalizedRemote)
	assert.Equal(t, export.ProjectResolutionResolved, afterConflict["direct-wt"].RemoteResolution)
	assert.Empty(t, afterConflict["inherited-same-root"].NormalizedRemote)
	assert.Equal(t, export.ProjectResolutionUnknown, afterConflict["inherited-same-root"].RemoteResolution)
	assert.Empty(t, afterConflict["other-wt"].NormalizedRemote)
	assert.Equal(t, export.ProjectResolutionUnknown, afterConflict["other-wt"].RemoteResolution)
}

func TestSupportingCheckoutLosingRemoteRetractsInheritedWorktree(t *testing.T) {
	ctx := t.Context()
	d := testDB(t)
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	require.NoError(t, d.UpsertSession(ctx, Session{
		ID: "main-1", Project: "my_app", Machine: "local",
		Agent: "claude", Cwd: "/workspace/my-app",
	}))
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:            "main-1",
		Project:              "my_app",
		Machine:              "local",
		RootPath:             "/workspace/my-app",
		RepositoryPath:       "/workspace/my-app",
		WorktreeRelationship: export.WorktreeMain,
		GitRemote:            "https://example.com/org/my-app.git",
		GitRemoteName:        "origin",
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           now,
	}))
	require.NoError(t, d.UpsertSession(ctx, Session{
		ID: "recorded-1", Project: "my_app", Machine: "local",
		Agent: "codex", Cwd: "/workspace/my-app",
	}))
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:            "recorded-1",
		Project:              "my_app",
		Machine:              "local",
		RootPath:             "/workspace/my-app",
		RepositoryPath:       "/workspace/my-app",
		WorktreeRelationship: export.WorktreeMain,
		GitRemote:            "https://example.com/org/my-app.git",
		SourceRecorded:       true,
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           now.Add(time.Minute),
	}))
	require.NoError(t, d.UpsertSession(ctx, Session{
		ID: "wt-1", Project: "my_app", Machine: "local",
		Agent: "codex", Cwd: "/home/user/.roborev/ci-worktrees/my_app/run-1",
	}))
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:        "wt-1",
		Project:          "my_app",
		Machine:          "local",
		RootPath:         "/home/user/.roborev/ci-worktrees/my_app/run-1",
		RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutMissing:  true,
		ObservedAt:       now.Add(2 * time.Minute),
	}))

	// The same supporting checkout loses its configured remote; a new session
	// records a resolved remote-less observation on the same root.
	require.NoError(t, d.UpsertSession(ctx, Session{
		ID: "main-2", Project: "my_app", Machine: "local",
		Agent: "claude", Cwd: "/workspace/my-app",
	}))
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:            "main-2",
		Project:              "my_app",
		Machine:              "local",
		RootPath:             "/workspace/my-app",
		RepositoryPath:       "/workspace/my-app",
		WorktreeRelationship: export.WorktreeMain,
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           now.Add(time.Hour),
	}))

	// A newly discovered deleted worktree must stay unknown too.
	require.NoError(t, d.UpsertSession(ctx, Session{
		ID: "wt-2", Project: "my_app", Machine: "local",
		Agent: "codex", Cwd: "/home/user/.roborev/ci-worktrees/my_app/run-2",
	}))
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:        "wt-2",
		Project:          "my_app",
		Machine:          "local",
		RootPath:         "/home/user/.roborev/ci-worktrees/my_app/run-2",
		RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutMissing:  true,
		ObservedAt:       now.Add(2 * time.Hour),
	}))

	snaps, err := d.ListSessionProjectIdentitySnapshotsByID(
		ctx, []string{"main-1", "recorded-1", "wt-1", "wt-2"},
	)
	require.NoError(t, err)
	assert.Equal(t, "example.com/org/my-app", snaps["main-1"].NormalizedRemote)
	assert.Equal(t, "example.com/org/my-app", snaps["recorded-1"].NormalizedRemote)
	assert.Empty(t, snaps["wt-1"].NormalizedRemote)
	assert.Equal(t, export.ProjectResolutionUnknown, snaps["wt-1"].RemoteResolution)
	assert.Empty(t, snaps["wt-2"].NormalizedRemote)
	assert.Equal(t, export.ProjectResolutionUnknown, snaps["wt-2"].RemoteResolution)
}

func TestMultiSessionCheckoutRenameReconcilesInheritedWorktree(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	seedMultiSession := func(t *testing.T, d *DB) {
		t.Helper()
		for i, id := range []string{"main-1", "main-2"} {
			require.NoError(t, d.UpsertSession(ctx, Session{
				ID: id, Project: "my_app", Machine: "local",
				Agent: "claude", Cwd: "/workspace/my-app",
			}))
			require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
				SessionID:            id,
				Project:              "my_app",
				Machine:              "local",
				RootPath:             "/workspace/my-app",
				RepositoryPath:       "/workspace/my-app",
				WorktreeRelationship: export.WorktreeMain,
				GitRemote:            "https://example.com/org/old-app.git",
				GitRemoteName:        "origin",
				RemoteResolution:     export.ProjectResolutionResolved,
				ObservedAt:           now.Add(time.Duration(i) * time.Minute),
			}))
		}
		require.NoError(t, d.UpsertSession(ctx, Session{
			ID: "recorded-main", Project: "my_app", Machine: "local",
			Agent: "codex", Cwd: "/workspace/my-app",
		}))
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID:            "recorded-main",
			Project:              "my_app",
			Machine:              "local",
			RootPath:             "/workspace/my-app",
			RepositoryPath:       "/workspace/my-app",
			WorktreeRelationship: export.WorktreeMain,
			GitRemote:            "https://example.com/org/old-app.git",
			SourceRecorded:       true,
			RemoteResolution:     export.ProjectResolutionResolved,
			ObservedAt:           now.Add(2 * time.Minute),
		}))
		require.NoError(t, d.UpsertSession(ctx, Session{
			ID: "wt-1", Project: "my_app", Machine: "local",
			Agent: "codex", Cwd: "/home/user/.roborev/ci-worktrees/my_app/run-1",
		}))
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID:        "wt-1",
			Project:          "my_app",
			Machine:          "local",
			RootPath:         "/home/user/.roborev/ci-worktrees/my_app/run-1",
			RemoteResolution: export.ProjectResolutionUnknown,
			CheckoutMissing:  true,
			ObservedAt:       now.Add(3 * time.Minute),
		}))
	}

	t.Run("refreshing one session updates inherited worktree", func(t *testing.T) {
		d := testDB(t)
		seedMultiSession(t, d)

		// Only main-1 refreshes after /workspace/my-app renames to new-app.
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID:            "main-1",
			Project:              "my_app",
			Machine:              "local",
			RootPath:             "/workspace/my-app",
			RepositoryPath:       "/workspace/my-app",
			WorktreeRelationship: export.WorktreeMain,
			GitRemote:            "https://example.com/org/new-app.git",
			GitRemoteName:        "origin",
			RemoteResolution:     export.ProjectResolutionResolved,
			ObservedAt:           now.Add(time.Hour),
		}))

		snaps, err := d.ListSessionProjectIdentitySnapshotsByID(
			ctx, []string{"recorded-main", "wt-1"},
		)
		require.NoError(t, err)
		assert.Equal(t, "example.com/org/old-app", snaps["recorded-main"].NormalizedRemote,
			"source-recorded sibling must stay fixed")
		assert.Equal(t, "example.com/org/new-app", snaps["wt-1"].NormalizedRemote)
	})

	t.Run("newly inserted session with renamed remote updates inherited worktree", func(t *testing.T) {
		d := testDB(t)
		seedMultiSession(t, d)

		require.NoError(t, d.UpsertSession(ctx, Session{
			ID: "main-3", Project: "my_app", Machine: "local",
			Agent: "claude", Cwd: "/workspace/my-app",
		}))
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID:            "main-3",
			Project:              "my_app",
			Machine:              "local",
			RootPath:             "/workspace/my-app",
			RepositoryPath:       "/workspace/my-app",
			WorktreeRelationship: export.WorktreeMain,
			GitRemote:            "https://example.com/org/new-app.git",
			GitRemoteName:        "origin",
			RemoteResolution:     export.ProjectResolutionResolved,
			ObservedAt:           now.Add(time.Hour),
		}))

		// New deleted worktree should also inherit the renamed remote.
		require.NoError(t, d.UpsertSession(ctx, Session{
			ID: "wt-2", Project: "my_app", Machine: "local",
			Agent: "codex", Cwd: "/home/user/.roborev/ci-worktrees/my_app/run-2",
		}))
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID:        "wt-2",
			Project:          "my_app",
			Machine:          "local",
			RootPath:         "/home/user/.roborev/ci-worktrees/my_app/run-2",
			RemoteResolution: export.ProjectResolutionUnknown,
			CheckoutMissing:  true,
			ObservedAt:       now.Add(2 * time.Hour),
		}))

		snaps, err := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-1", "wt-2"})
		require.NoError(t, err)
		assert.Equal(t, "example.com/org/new-app", snaps["wt-1"].NormalizedRemote)
		assert.Equal(t, "example.com/org/new-app", snaps["wt-2"].NormalizedRemote)
	})
}

func TestCopySessionMetadataAndApplyMappingsRecoverCustomMappedWorktree(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	customWT := "/custom/pool/run-1"

	oldPath := filepath.Join(dir, "old.db")
	oldDB, err := Open(ctx, oldPath)
	require.NoError(t, err)
	_, err = oldDB.CreateWorktreeProjectMapping(ctx, WorktreeProjectMapping{
		Machine:    "local",
		PathPrefix: "/custom/pool",
		Project:    "my_app",
		Enabled:    true,
	})
	require.NoError(t, err)
	require.NoError(t, oldDB.UpsertSession(ctx, Session{
		ID: "wt-custom", Project: "my_app", Machine: "local",
		Agent: "codex", Cwd: customWT,
	}))
	require.NoError(t, oldDB.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:        "wt-custom",
		Project:          "run-1",
		Machine:          "local",
		RootPath:         customWT,
		RemoteResolution: export.ProjectResolutionUnknown,
		ObservedAt:       now,
	}))
	require.NoError(t, oldDB.Close())

	// Fresh DB simulates a full resync before custom mappings have been applied.
	fresh := testDB(t)
	require.NoError(t, fresh.UpsertSession(ctx, Session{
		ID: "main-sess", Project: "my_app", Machine: "local",
		Agent: "claude", Cwd: "/workspace/my-app",
	}))
	require.NoError(t, fresh.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:            "main-sess",
		Project:              "my_app",
		Machine:              "local",
		RootPath:             "/workspace/my-app",
		RepositoryPath:       "/workspace/my-app",
		WorktreeRelationship: export.WorktreeMain,
		GitRemote:            "https://example.com/org/my-app.git",
		GitRemoteName:        "origin",
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           now.Add(time.Hour),
	}))
	require.NoError(t, fresh.UpsertSession(ctx, Session{
		ID: "wt-custom", Project: "run-1", Machine: "local",
		Agent: "codex", Cwd: customWT,
	}))
	require.NoError(t, fresh.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:        "wt-custom",
		Project:          "run-1",
		Machine:          "local",
		RootPath:         customWT,
		RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutMissing:  true,
		ObservedAt:       now.Add(time.Hour),
	}))

	require.NoError(t, fresh.CopySessionMetadataFrom(ctx, oldPath))
	_, err = fresh.ApplyWorktreeProjectMappingsFromSync(ctx, "local")
	require.NoError(t, err)

	snaps, err := fresh.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-custom"})
	require.NoError(t, err)
	require.Contains(t, snaps, "wt-custom")
	assert.Equal(t, "example.com/org/my-app", snaps["wt-custom"].NormalizedRemote)
	assert.Equal(t, export.ProjectResolutionResolved, snaps["wt-custom"].RemoteResolution)
	assert.Equal(t, export.ProjectIdentityKeySourceGitRemote, snaps["wt-custom"].KeySource)
}

func TestSourceRecordedReparseDoesNotSupersedeLiveRenamedRemote(t *testing.T) {
	ctx := t.Context()
	d := testDB(t)
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	require.NoError(t, d.UpsertSession(ctx, Session{
		ID: "live-main", Project: "my_app", Machine: "local",
		Agent: "claude", Cwd: "/workspace/my-app",
	}))
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:            "live-main",
		Project:              "my_app",
		Machine:              "local",
		RootPath:             "/workspace/my-app",
		RepositoryPath:       "/workspace/my-app",
		WorktreeRelationship: export.WorktreeMain,
		GitRemote:            "https://example.com/org/new-app.git",
		GitRemoteName:        "origin",
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           now,
	}))
	require.NoError(t, d.UpsertSession(ctx, Session{
		ID: "wt-1", Project: "my_app", Machine: "local",
		Agent: "codex", Cwd: "/home/user/.roborev/ci-worktrees/my_app/run-1",
	}))
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:        "wt-1",
		Project:          "my_app",
		Machine:          "local",
		RootPath:         "/home/user/.roborev/ci-worktrees/my_app/run-1",
		RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutMissing:  true,
		ObservedAt:       now.Add(time.Minute),
	}))

	// A historical transcript that source-recorded old-app is ingested later.
	require.NoError(t, d.UpsertSession(ctx, Session{
		ID: "historical-codex", Project: "my_app", Machine: "local",
		Agent: "codex", Cwd: "/workspace/my-app",
	}))
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:            "historical-codex",
		Project:              "my_app",
		Machine:              "local",
		RootPath:             "/workspace/my-app",
		RepositoryPath:       "/workspace/my-app",
		WorktreeRelationship: export.WorktreeMain,
		GitRemote:            "https://example.com/org/old-app.git",
		SourceRecorded:       true,
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           now.Add(2 * time.Hour),
	}))

	snaps, err := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"historical-codex", "wt-1"})
	require.NoError(t, err)
	assert.Equal(t, "example.com/org/old-app", snaps["historical-codex"].NormalizedRemote)
	assert.Equal(t, "example.com/org/new-app", snaps["wt-1"].NormalizedRemote)
}

func TestExistingSessionRemoteRemovalRestorationAndResync(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	wtPath := "/home/user/.roborev/ci-worktrees/my_app/run-1"

	t.Run("refreshing existing supporting session after remote removal retracts inherited worktree", func(t *testing.T) {
		d := testDB(t)
		require.NoError(t, d.UpsertSession(ctx, Session{
			ID: "main-1", Project: "my_app", Machine: "local",
			Agent: "claude", Cwd: "/workspace/my-app",
		}))
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID:            "main-1",
			Project:              "my_app",
			Machine:              "local",
			RootPath:             "/workspace/my-app",
			RepositoryPath:       "/workspace/my-app",
			WorktreeRelationship: export.WorktreeMain,
			GitRemote:            "https://example.com/org/my-app.git",
			GitRemoteName:        "origin",
			RemoteResolution:     export.ProjectResolutionResolved,
			ObservedAt:           now,
		}))
		require.NoError(t, d.UpsertSession(ctx, Session{
			ID: "wt-1", Project: "my_app", Machine: "local",
			Agent: "codex", Cwd: wtPath,
		}))
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID:        "wt-1",
			Project:          "my_app",
			Machine:          "local",
			RootPath:         wtPath,
			RemoteResolution: export.ProjectResolutionUnknown,
			CheckoutMissing:  true,
			ObservedAt:       now.Add(time.Minute),
		}))

		// Existing session main-1 refreshes after /workspace/my-app loses its remote.
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID:            "main-1",
			Project:              "my_app",
			Machine:              "local",
			RootPath:             "/workspace/my-app",
			RepositoryPath:       "/workspace/my-app",
			WorktreeRelationship: export.WorktreeMain,
			RemoteResolution:     export.ProjectResolutionResolved,
			ObservedAt:           now.Add(time.Hour),
		}))

		snaps, err := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"main-1", "wt-1"})
		require.NoError(t, err)
		assert.Equal(t, "example.com/org/my-app", snaps["main-1"].NormalizedRemote)
		assert.Empty(t, snaps["wt-1"].NormalizedRemote)
		assert.Equal(t, export.ProjectResolutionUnknown, snaps["wt-1"].RemoteResolution)
	})

	t.Run("restoring remote through existing session overrides older remote-less snapshot", func(t *testing.T) {
		d := testDB(t)
		require.NoError(t, d.UpsertSession(ctx, Session{
			ID: "main-1", Project: "my_app", Machine: "local",
			Agent: "claude", Cwd: "/workspace/my-app",
		}))
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID:            "main-1",
			Project:              "my_app",
			Machine:              "local",
			RootPath:             "/workspace/my-app",
			RepositoryPath:       "/workspace/my-app",
			WorktreeRelationship: export.WorktreeMain,
			GitRemote:            "https://example.com/org/my-app.git",
			GitRemoteName:        "origin",
			RemoteResolution:     export.ProjectResolutionResolved,
			ObservedAt:           now,
		}))
		require.NoError(t, d.UpsertSession(ctx, Session{
			ID: "wt-1", Project: "my_app", Machine: "local",
			Agent: "codex", Cwd: wtPath,
		}))
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID:        "wt-1",
			Project:          "my_app",
			Machine:          "local",
			RootPath:         wtPath,
			RemoteResolution: export.ProjectResolutionUnknown,
			CheckoutMissing:  true,
			ObservedAt:       now.Add(time.Minute),
		}))
		// New session observes remote removal.
		require.NoError(t, d.UpsertSession(ctx, Session{
			ID: "main-2", Project: "my_app", Machine: "local",
			Agent: "claude", Cwd: "/workspace/my-app",
		}))
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID:            "main-2",
			Project:              "my_app",
			Machine:              "local",
			RootPath:             "/workspace/my-app",
			RepositoryPath:       "/workspace/my-app",
			WorktreeRelationship: export.WorktreeMain,
			RemoteResolution:     export.ProjectResolutionResolved,
			ObservedAt:           now.Add(time.Hour),
		}))
		// Remote is restored and existing main-1 refreshes.
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID:            "main-1",
			Project:              "my_app",
			Machine:              "local",
			RootPath:             "/workspace/my-app",
			RepositoryPath:       "/workspace/my-app",
			WorktreeRelationship: export.WorktreeMain,
			GitRemote:            "https://example.com/org/my-app.git",
			GitRemoteName:        "origin",
			RemoteResolution:     export.ProjectResolutionResolved,
			ObservedAt:           now.Add(2 * time.Hour),
		}))

		snaps, err := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-1"})
		require.NoError(t, err)
		assert.Equal(t, "example.com/org/my-app", snaps["wt-1"].NormalizedRemote)
		assert.Equal(t, export.ProjectResolutionResolved, snaps["wt-1"].RemoteResolution)
	})

	t.Run("full resync after remote removal retracts inherited worktree while preserving direct provenance", func(t *testing.T) {
		dir := t.TempDir()
		oldPath := filepath.Join(dir, "old.db")
		oldDB, err := Open(ctx, oldPath)
		require.NoError(t, err)
		require.NoError(t, oldDB.UpsertSession(ctx, Session{
			ID: "main-1", Project: "my_app", Machine: "local",
			Agent: "claude", Cwd: "/workspace/my-app",
		}))
		require.NoError(t, oldDB.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID:            "main-1",
			Project:              "my_app",
			Machine:              "local",
			RootPath:             "/workspace/my-app",
			RepositoryPath:       "/workspace/my-app",
			WorktreeRelationship: export.WorktreeMain,
			GitRemote:            "https://example.com/org/my-app.git",
			GitRemoteName:        "origin",
			RemoteResolution:     export.ProjectResolutionResolved,
			ObservedAt:           now,
		}))
		require.NoError(t, oldDB.UpsertSession(ctx, Session{
			ID: "wt-1", Project: "my_app", Machine: "local",
			Agent: "codex", Cwd: wtPath,
		}))
		require.NoError(t, oldDB.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID:        "wt-1",
			Project:          "my_app",
			Machine:          "local",
			RootPath:         wtPath,
			RemoteResolution: export.ProjectResolutionUnknown,
			CheckoutMissing:  true,
			ObservedAt:       now.Add(time.Minute),
		}))
		require.NoError(t, oldDB.Close())

		// Fresh DB observes /workspace/my-app as remote-less during resync.
		fresh := testDB(t)
		require.NoError(t, fresh.UpsertSession(ctx, Session{
			ID: "main-1", Project: "my_app", Machine: "local",
			Agent: "claude", Cwd: "/workspace/my-app",
		}))
		require.NoError(t, fresh.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID:            "main-1",
			Project:              "my_app",
			Machine:              "local",
			RootPath:             "/workspace/my-app",
			RepositoryPath:       "/workspace/my-app",
			WorktreeRelationship: export.WorktreeMain,
			RemoteResolution:     export.ProjectResolutionResolved,
			ObservedAt:           now.Add(time.Hour),
		}))
		require.NoError(t, fresh.UpsertSession(ctx, Session{
			ID: "wt-1", Project: "my_app", Machine: "local",
			Agent: "codex", Cwd: wtPath,
		}))
		require.NoError(t, fresh.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID:        "wt-1",
			Project:          "my_app",
			Machine:          "local",
			RootPath:         wtPath,
			RemoteResolution: export.ProjectResolutionUnknown,
			CheckoutMissing:  true,
			ObservedAt:       now.Add(time.Hour),
		}))

		require.NoError(t, fresh.CopySessionMetadataFrom(ctx, oldPath))

		snaps, err := fresh.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"main-1", "wt-1"})
		require.NoError(t, err)
		assert.Equal(t, "example.com/org/my-app", snaps["main-1"].NormalizedRemote)
		assert.Empty(t, snaps["wt-1"].NormalizedRemote)
		assert.Equal(t, export.ProjectResolutionUnknown, snaps["wt-1"].RemoteResolution)
	})
}

func TestCopySessionMetadataPreservesDirectProvenanceOverOldInheritedSameRemote(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	wtPath := "/workspace/my-app/.claude/worktrees/direct-wt"

	oldPath := filepath.Join(dir, "old.db")
	oldDB, err := Open(ctx, oldPath)
	require.NoError(t, err)
	require.NoError(t, oldDB.UpsertSession(ctx, Session{
		ID: "main-1", Project: "my_app", Machine: "local",
		Agent: "claude", Cwd: "/workspace/my-app",
	}))
	require.NoError(t, oldDB.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:            "main-1",
		Project:              "my_app",
		Machine:              "local",
		RootPath:             "/workspace/my-app",
		RepositoryPath:       "/workspace/my-app",
		WorktreeRelationship: export.WorktreeMain,
		GitRemote:            "https://example.com/org/my-app.git",
		GitRemoteName:        "origin",
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           now,
	}))
	require.NoError(t, oldDB.UpsertSession(ctx, Session{
		ID: "wt-1", Project: "my_app", Machine: "local",
		Agent: "codex", Cwd: wtPath,
	}))
	// Old archive had inherited provenance for wt-1.
	require.NoError(t, oldDB.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:        "wt-1",
		Project:          "my_app",
		Machine:          "local",
		RootPath:         wtPath,
		RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutMissing:  true,
		ObservedAt:       now.Add(time.Minute),
	}))
	require.NoError(t, oldDB.Close())

	// Fresh resync directly observes wt-1 on disk with the same remote.
	fresh := testDB(t)
	require.NoError(t, fresh.UpsertSession(ctx, Session{
		ID: "wt-1", Project: "my_app", Machine: "local",
		Agent: "codex", Cwd: wtPath,
	}))
	require.NoError(t, fresh.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:            "wt-1",
		Project:              "my_app",
		Machine:              "local",
		RootPath:             wtPath,
		RepositoryPath:       "/workspace/my-app",
		WorktreeRelationship: export.WorktreeLinked,
		GitRemote:            "https://example.com/org/my-app.git",
		GitRemoteName:        "origin",
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           now.Add(time.Hour),
	}))

	require.NoError(t, fresh.CopySessionMetadataFrom(ctx, oldPath))

	var snapInherited int
	require.NoError(t, fresh.getReader().QueryRowContext(ctx,
		`SELECT remote_inherited FROM session_project_identity_snapshots WHERE session_id = 'wt-1'`,
	).Scan(&snapInherited))
	assert.Equal(t, 0, snapInherited, "fresh direct provenance must not be downgraded to inherited")
}

func TestAssignAndClearSessionProjectReconcilesInheritedWorktrees(t *testing.T) {
	ctx := t.Context()
	d := testDB(t)
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	wtPath := "/home/user/.roborev/ci-worktrees/my_app/run-1"

	require.NoError(t, d.UpsertSession(ctx, Session{
		ID: "main-a", Project: "my_app", Machine: "local",
		Agent: "claude", Cwd: "/workspace/my-app",
	}))
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:            "main-a",
		Project:              "my_app",
		Machine:              "local",
		RootPath:             "/workspace/my-app",
		RepositoryPath:       "/workspace/my-app",
		WorktreeRelationship: export.WorktreeMain,
		GitRemote:            "https://example.com/org/repo-a.git",
		GitRemoteName:        "origin",
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           now,
	}))
	require.NoError(t, d.UpsertSession(ctx, Session{
		ID: "wt-1", Project: "my_app", Machine: "local",
		Agent: "codex", Cwd: wtPath,
	}))
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:        "wt-1",
		Project:          "my_app",
		Machine:          "local",
		RootPath:         wtPath,
		RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutMissing:  true,
		ObservedAt:       now.Add(time.Minute),
	}))
	require.NoError(t, d.UpsertSession(ctx, Session{
		ID: "repo-b", Project: "other_app", Machine: "local",
		Agent: "claude", Cwd: "/workspace/repo-b",
	}))
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:            "repo-b",
		Project:              "other_app",
		Machine:              "local",
		RootPath:             "/workspace/repo-b",
		RepositoryPath:       "/workspace/repo-b",
		WorktreeRelationship: export.WorktreeMain,
		GitRemote:            "https://example.com/org/repo-b.git",
		GitRemoteName:        "origin",
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           now.Add(2 * time.Minute),
	}))

	// Assigning repo-b into my_app introduces a conflict and retracts wt-1.
	_, err := d.AssignSessionProject(ctx, "repo-b", "my_app")
	require.NoError(t, err)
	snaps, err := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-1"})
	require.NoError(t, err)
	assert.Empty(t, snaps["wt-1"].NormalizedRemote)
	assert.Equal(t, export.ProjectResolutionUnknown, snaps["wt-1"].RemoteResolution)

	// Clearing the assignment removes the conflict and restores wt-1 to repo-a.
	_, err = d.ClearSessionProjectAssignment(ctx, "repo-b")
	require.NoError(t, err)
	snaps, err = d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-1"})
	require.NoError(t, err)
	assert.Equal(t, "example.com/org/repo-a", snaps["wt-1"].NormalizedRemote)
	assert.Equal(t, export.ProjectResolutionResolved, snaps["wt-1"].RemoteResolution)
}

func TestRemoteRemovalPersistsAcrossSubsequentWritesAndResync(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	wt1 := "/home/user/.roborev/ci-worktrees/my_app/run-1"
	wt2 := "/home/user/.roborev/ci-worktrees/my_app/run-2"

	d := testDB(t)
	require.NoError(t, d.UpsertSession(ctx, Session{
		ID: "main-1", Project: "my_app", Machine: "local",
		Agent: "claude", Cwd: "/workspace/my-app",
	}))
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:            "main-1",
		Project:              "my_app",
		Machine:              "local",
		RootPath:             "/workspace/my-app",
		RepositoryPath:       "/workspace/my-app",
		WorktreeRelationship: export.WorktreeMain,
		GitRemote:            "https://example.com/org/my-app.git",
		GitRemoteName:        "origin",
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           now,
	}))
	require.NoError(t, d.UpsertSession(ctx, Session{
		ID: "wt-1", Project: "my_app", Machine: "local",
		Agent: "codex", Cwd: wt1,
	}))
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:        "wt-1",
		Project:          "my_app",
		Machine:          "local",
		RootPath:         wt1,
		RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutMissing:  true,
		ObservedAt:       now.Add(time.Minute),
	}))
	snaps, err := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-1"})
	require.NoError(t, err)
	require.Equal(t, "example.com/org/my-app", snaps["wt-1"].NormalizedRemote)

	// Existing supporting session observes remote removal.
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:            "main-1",
		Project:              "my_app",
		Machine:              "local",
		RootPath:             "/workspace/my-app",
		RepositoryPath:       "/workspace/my-app",
		WorktreeRelationship: export.WorktreeMain,
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           now.Add(time.Hour),
	}))

	// Re-syncing wt-1 and adding wt-2 in later transactions must NOT re-inherit the removed remote.
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:        "wt-1",
		Project:          "my_app",
		Machine:          "local",
		RootPath:         wt1,
		RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutMissing:  true,
		ObservedAt:       now.Add(2 * time.Hour),
	}))
	require.NoError(t, d.UpsertSession(ctx, Session{
		ID: "wt-2", Project: "my_app", Machine: "local",
		Agent: "codex", Cwd: wt2,
	}))
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:        "wt-2",
		Project:          "my_app",
		Machine:          "local",
		RootPath:         wt2,
		RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutMissing:  true,
		ObservedAt:       now.Add(2 * time.Hour),
	}))
	snaps, err = d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"main-1", "wt-1", "wt-2"})
	require.NoError(t, err)
	assert.Equal(t, "example.com/org/my-app", snaps["main-1"].NormalizedRemote, "historical snapshot must stay preserved")
	assert.Empty(t, snaps["wt-1"].NormalizedRemote)
	assert.Equal(t, export.ProjectResolutionUnknown, snaps["wt-1"].RemoteResolution)
	assert.Empty(t, snaps["wt-2"].NormalizedRemote)
	assert.Equal(t, export.ProjectResolutionUnknown, snaps["wt-2"].RemoteResolution)

	// Restoring the remote at a newer timestamp re-resolves both deleted worktrees.
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:            "main-1",
		Project:              "my_app",
		Machine:              "local",
		RootPath:             "/workspace/my-app",
		RepositoryPath:       "/workspace/my-app",
		WorktreeRelationship: export.WorktreeMain,
		GitRemote:            "https://example.com/org/my-app.git",
		GitRemoteName:        "origin",
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           now.Add(3 * time.Hour),
	}))
	snaps, err = d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-1", "wt-2"})
	require.NoError(t, err)
	assert.Equal(t, "example.com/org/my-app", snaps["wt-1"].NormalizedRemote)
	assert.Equal(t, "example.com/org/my-app", snaps["wt-2"].NormalizedRemote)
}

func TestExistingNonGitMappedDirectoryDoesNotInheritRemote(t *testing.T) {
	ctx := t.Context()
	d := testDB(t)
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	_, err := d.CreateWorktreeProjectMapping(ctx, WorktreeProjectMapping{
		Machine:    "local",
		PathPrefix: "/custom/pool",
		Layout:     WorktreeMappingLayoutExplicit,
		Project:    "my_app",
		Enabled:    true,
	})
	require.NoError(t, err)

	require.NoError(t, d.UpsertSession(ctx, Session{
		ID: "main-1", Project: "my_app", Machine: "local",
		Agent: "claude", Cwd: "/workspace/my-app",
	}))
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:            "main-1",
		Project:              "my_app",
		Machine:              "local",
		RootPath:             "/workspace/my-app",
		RepositoryPath:       "/workspace/my-app",
		WorktreeRelationship: export.WorktreeMain,
		GitRemote:            "https://example.com/org/my-app.git",
		GitRemoteName:        "origin",
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           now,
	}))

	// Existing non-Git folder covered by the mapping has CheckoutMissing=false.
	require.NoError(t, d.UpsertSession(ctx, Session{
		ID: "existing-dir", Project: "my_app", Machine: "local",
		Agent: "codex", Cwd: "/custom/pool/scratch",
	}))
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:        "existing-dir",
		Project:          "my_app",
		Machine:          "local",
		RootPath:         "/custom/pool/scratch",
		RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutMissing:  false,
		ObservedAt:       now.Add(time.Minute),
	}))
	_, err = d.ApplyWorktreeProjectMappings(ctx, "local")
	require.NoError(t, err)

	snaps, err := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"existing-dir"})
	require.NoError(t, err)
	assert.Empty(t, snaps["existing-dir"].NormalizedRemote)
	assert.Equal(t, export.ProjectResolutionUnknown, snaps["existing-dir"].RemoteResolution)
}

func TestMappedCustomWorktreeExportsResolvedUnderEffectiveProject(t *testing.T) {
	ctx := t.Context()
	d := testDB(t)
	_, err := d.GetOrCreateArchiveID(ctx)
	require.NoError(t, err)
	_, err = d.GetOrCreateArchiveSalt(ctx)
	require.NoError(t, err)

	day := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	customWT := "/custom/pool/run-1"

	require.NoError(t, d.UpsertSession(ctx, Session{
		ID: "main-1", Project: "my_app", Machine: "local",
		Agent: "claude", Cwd: "/workspace/my-app",
		StartedAt: new(day.Format(time.RFC3339)),
		EndedAt:   new(day.Add(5 * time.Minute).Format(time.RFC3339)),
	}))
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:            "main-1",
		Project:              "my_app",
		Machine:              "local",
		RootPath:             "/workspace/my-app",
		RepositoryPath:       "/workspace/my-app",
		WorktreeRelationship: export.WorktreeMain,
		GitRemote:            "https://example.com/org/my-app.git",
		GitRemoteName:        "origin",
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           day,
	}))

	// Custom worktree initially synced under source project run-1 before mapping exists.
	require.NoError(t, d.UpsertSession(ctx, Session{
		ID: "wt-mapped", Project: "run-1", Machine: "local",
		Agent: "codex", Cwd: customWT,
		MessageCount:     2,
		UserMessageCount: 1,
		StartedAt:        new(day.Add(10 * time.Minute).Format(time.RFC3339)),
		EndedAt:          new(day.Add(15 * time.Minute).Format(time.RFC3339)),
	}))
	require.NoError(t, d.InsertMessages(ctx, []Message{
		{SessionID: "wt-mapped", Ordinal: 0, Role: "user", Content: "check", Timestamp: day.Add(10 * time.Minute).Format(time.RFC3339)},
		{SessionID: "wt-mapped", Ordinal: 1, Role: "assistant", Content: "done", Timestamp: day.Add(12 * time.Minute).Format(time.RFC3339)},
	}))
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:        "wt-mapped",
		Project:          "run-1",
		Machine:          "local",
		RootPath:         customWT,
		RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutMissing:  true,
		ObservedAt:       day.Add(10 * time.Minute),
	}))

	// Create and apply explicit mapping run-1 -> my_app.
	_, err = d.CreateWorktreeProjectMapping(ctx, WorktreeProjectMapping{
		Machine:    "local",
		PathPrefix: "/custom/pool",
		Layout:     WorktreeMappingLayoutExplicit,
		Project:    "my_app",
		Enabled:    true,
	})
	require.NoError(t, err)
	_, err = d.ApplyWorktreeProjectMappings(ctx, "local")
	require.NoError(t, err)

	// Stored snapshot keeps source project run-1 while holding inherited remote.
	snaps, err := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-mapped"})
	require.NoError(t, err)
	assert.Equal(t, "run-1", snaps["wt-mapped"].Project)
	assert.Equal(t, "example.com/org/my-app", snaps["wt-mapped"].NormalizedRemote)

	// Reporting export resolves wt-mapped under effective project my_app instead of unknown.
	reportDate := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
	report, err := d.ExportReportingDay(ctx, ReportingExportOptions{
		Date:          reportDate,
		Now:           day.Add(24 * time.Hour),
		SchemaVersion: export.ReportingJointSchemaVersion,
	})
	require.NoError(t, err)
	foundResolved := false
	for _, hour := range report.Hours {
		if !hour.HasData || hour.Joint == nil {
			continue
		}
		for _, entry := range hour.Joint.Projects {
			if entry.DisplayLabel == "my_app" && entry.Resolution == export.ProjectResolutionResolved &&
				entry.Identity != nil && entry.Identity.NormalizedRemote == "example.com/org/my-app" {
				foundResolved = true
			}
			assert.NotEqual(t, export.ProjectResolutionUnknown, entry.Resolution,
				"mapped inherited worktree must not export as unknown")
		}
	}
	assert.True(t, foundResolved, "expected resolved my_app entry in reporting export")

	// A manual session assignment to the same project the mapping produces
	// must still disable mapping-derived export resolution.
	_, err = d.AssignSessionProject(ctx, "wt-mapped", "my_app")
	require.NoError(t, err)
	reportManual, err := d.ExportReportingDay(ctx, ReportingExportOptions{
		Date:          reportDate,
		Now:           day.Add(24 * time.Hour),
		SchemaVersion: export.ReportingJointSchemaVersion,
	})
	require.NoError(t, err)
	foundManualUnknown := false
	for _, hour := range reportManual.Hours {
		if hour.Joint == nil {
			continue
		}
		for _, entry := range hour.Joint.Projects {
			if entry.DisplayLabel == "my_app" && entry.Resolution == export.ProjectResolutionUnknown {
				foundManualUnknown = true
			}
		}
	}
	assert.True(t, foundManualUnknown, "expected manual assignment on my_app to export as unknown")
}

func TestDynamicWorktreeMappingReconcilesMatchingUnchangedProject(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	t.Run("ApplyWorktreeProjectMappings", func(t *testing.T) {
		d := testDB(t)
		require.NoError(t, d.UpsertSession(ctx, Session{
			ID: "main-1", Project: "my_app", Machine: "local",
			Agent: "claude", Cwd: "/workspace/my-app",
		}))
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID:            "main-1",
			Project:              "my_app",
			Machine:              "local",
			RootPath:             "/workspace/my-app",
			RepositoryPath:       "/workspace/my-app",
			WorktreeRelationship: export.WorktreeMain,
			GitRemote:            "https://example.com/org/my-app.git",
			GitRemoteName:        "origin",
			RemoteResolution:     export.ProjectResolutionResolved,
			ObservedAt:           now,
		}))
		customWT := "/custom/dyn/my_app/slot-1"
		require.NoError(t, d.UpsertSession(ctx, Session{
			ID: "wt-dyn", Project: "my_app", Machine: "local",
			Agent: "codex", Cwd: customWT,
		}))
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID:        "wt-dyn",
			Project:          "my_app",
			Machine:          "local",
			RootPath:         customWT,
			RemoteResolution: export.ProjectResolutionUnknown,
			CheckoutMissing:  true,
			ObservedAt:       now.Add(time.Minute),
		}))

		// Dynamic pattern mapping has empty Project; session already has project "my_app".
		_, err := d.CreateWorktreeProjectMapping(ctx, WorktreeProjectMapping{
			Machine:    "local",
			PathPrefix: "/custom/dyn",
			Layout:     WorktreeMappingLayoutPattern,
			Pattern:    "{repo}/*",
			Enabled:    true,
		})
		require.NoError(t, err)
		snaps, err := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-dyn"})
		require.NoError(t, err)
		assert.Equal(t, "example.com/org/my-app", snaps["wt-dyn"].NormalizedRemote)

		// Reset wt-dyn back to unknown so this subtest specifically exercises
		// ApplyWorktreeProjectMappings reconciliation for unchanged projects.
		_, err = d.getWriter().ExecContext(ctx, `
			UPDATE session_project_identity_snapshots
			SET git_remote = '', git_remote_name = '', remote_inherited = 0,
				checkout_missing = 1, remote_resolution = 'unknown',
				remote_candidate_count = 0, normalized_remote = '', key_source = '', key = ''
			WHERE session_id = 'wt-dyn'`)
		require.NoError(t, err)

		res, err := d.ApplyWorktreeProjectMappings(ctx, "local")
		require.NoError(t, err)
		assert.Equal(t, 1, res.MatchedSessions)
		assert.Equal(t, 0, res.UpdatedSessions)

		snaps, err = d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-dyn"})
		require.NoError(t, err)
		assert.Equal(t, "example.com/org/my-app", snaps["wt-dyn"].NormalizedRemote)
		assert.Equal(t, export.ProjectResolutionResolved, snaps["wt-dyn"].RemoteResolution)
	})

	t.Run("ApplyWorktreeReclassification", func(t *testing.T) {
		d := testDB(t)
		require.NoError(t, d.UpsertSession(ctx, Session{
			ID: "main-1", Project: "my_app", Machine: "local",
			Agent: "claude", Cwd: "/workspace/my-app",
		}))
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID:            "main-1",
			Project:              "my_app",
			Machine:              "local",
			RootPath:             "/workspace/my-app",
			RepositoryPath:       "/workspace/my-app",
			WorktreeRelationship: export.WorktreeMain,
			GitRemote:            "https://example.com/org/my-app.git",
			GitRemoteName:        "origin",
			RemoteResolution:     export.ProjectResolutionResolved,
			ObservedAt:           now,
		}))
		customWT := "/custom/dyn/my_app/slot-2"
		require.NoError(t, d.UpsertSession(ctx, Session{
			ID: "wt-dyn", Project: "my_app", Machine: "local",
			Agent: "codex", Cwd: customWT,
		}))
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID:        "wt-dyn",
			Project:          "my_app",
			Machine:          "local",
			RootPath:         customWT,
			RemoteResolution: export.ProjectResolutionUnknown,
			CheckoutMissing:  true,
			ObservedAt:       now.Add(time.Minute),
		}))

		draft := WorktreeReclassificationDraft{
			Machine:    "local",
			PathPrefix: "/custom/dyn",
			Layout:     WorktreeMappingLayoutPattern,
			Pattern:    "{repo}/*",
			Enabled:    true,
		}
		preview, err := d.PreviewWorktreeReclassification(ctx, draft)
		require.NoError(t, err)
		_, _, err = d.ApplyWorktreeReclassification(ctx, draft, preview.MappingToken, preview.ExistingMappingID)
		require.NoError(t, err)

		snaps, err := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-dyn"})
		require.NoError(t, err)
		assert.Equal(t, "example.com/org/my-app", snaps["wt-dyn"].NormalizedRemote)
		assert.Equal(t, export.ProjectResolutionResolved, snaps["wt-dyn"].RemoteResolution)
	})
}

func TestLegacyDirectAggregateNotSuppressedOrErasedByInheritedSnapshot(t *testing.T) {
	ctx := t.Context()
	d := testDB(t)
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	sharedWT := "/workspace/my-app/.claude/worktrees/shared"

	// Legacy direct aggregate-only observation (no session snapshot).
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		Project:              "my_app",
		Machine:              "local",
		RootPath:             sharedWT,
		RepositoryPath:       "/workspace/my-app",
		WorktreeRelationship: export.WorktreeLinked,
		GitRemote:            "https://example.com/org/my-app.git",
		GitRemoteName:        "origin",
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           now,
	}))

	// First deleted-worktree session on the same root inherits from the direct aggregate.
	require.NoError(t, d.UpsertSession(ctx, Session{
		ID: "wt-1", Project: "my_app", Machine: "local",
		Agent: "codex", Cwd: sharedWT,
	}))
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:        "wt-1",
		Project:          "my_app",
		Machine:          "local",
		RootPath:         sharedWT,
		RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutMissing:  true,
		ObservedAt:       now.Add(time.Minute),
	}))
	// Second deleted-worktree session triggers reevaluation: wt-1's inherited snapshot
	// must NOT suppress the legacy direct aggregate.
	require.NoError(t, d.UpsertSession(ctx, Session{
		ID: "wt-2", Project: "my_app", Machine: "local",
		Agent: "codex", Cwd: "/workspace/my-app/.claude/worktrees/other",
	}))
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:        "wt-2",
		Project:          "my_app",
		Machine:          "local",
		RootPath:         "/workspace/my-app/.claude/worktrees/other",
		RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutMissing:  true,
		ObservedAt:       now.Add(2 * time.Minute),
	}))

	snaps, err := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-1", "wt-2"})
	require.NoError(t, err)
	assert.Equal(t, "example.com/org/my-app", snaps["wt-1"].NormalizedRemote)
	assert.Equal(t, "example.com/org/my-app", snaps["wt-2"].NormalizedRemote)

	// Conflicting repo retracts wt-1 and wt-2, but must NOT delete the legacy direct
	// aggregate-only observation on sharedWT.
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		Project:              "my_app",
		Machine:              "local",
		RootPath:             "/workspace/other-my-app",
		RepositoryPath:       "/workspace/other-my-app",
		WorktreeRelationship: export.WorktreeMain,
		GitRemote:            "https://example.com/other/my-app.git",
		GitRemoteName:        "origin",
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           now.Add(time.Hour),
	}))

	var directCount int
	require.NoError(t, d.getReader().QueryRowContext(ctx, `
		SELECT COUNT(*) FROM project_identity_observations
		WHERE project = 'my_app' AND machine = 'local'
		  AND root_path = ? AND git_remote = 'https://example.com/org/my-app.git'
		  AND remote_inherited = 0`, sharedWT,
	).Scan(&directCount))
	assert.Equal(t, 1, directCount, "legacy direct aggregate-only observation must survive inherited retraction")
}

func TestSessionProjectMoveReconcilesPreviousProjectInheritedWorktrees(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	wtPath := "/home/user/.roborev/ci-worktrees/old_proj/run-1"

	for _, viaBatch := range []bool{false, true} {
		name := "single_upsert"
		if viaBatch {
			name = "batch_upsert"
		}
		t.Run(name, func(t *testing.T) {
			d := testDB(t)
			mainSess := Session{
				ID: "main-1", Project: "old_proj", Machine: "local",
				Agent: "claude", Cwd: "/workspace/my-app",
			}
			mainObs := export.ProjectIdentityObservation{
				SessionID:            "main-1",
				Project:              "old_proj",
				Machine:              "local",
				RootPath:             "/workspace/my-app",
				RepositoryPath:       "/workspace/my-app",
				WorktreeRelationship: export.WorktreeMain,
				GitRemote:            "https://example.com/org/my-app.git",
				GitRemoteName:        "origin",
				RemoteResolution:     export.ProjectResolutionResolved,
				ObservedAt:           now,
			}
			require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, mainSess, mainObs, "old_proj"))
			require.NoError(t, d.UpsertSession(ctx, Session{
				ID: "wt-1", Project: "old_proj", Machine: "local",
				Agent: "codex", Cwd: wtPath,
			}))
			require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
				SessionID:        "wt-1",
				Project:          "old_proj",
				Machine:          "local",
				RootPath:         wtPath,
				RemoteResolution: export.ProjectResolutionUnknown,
				CheckoutMissing:  true,
				ObservedAt:       now.Add(time.Minute),
			}))
			snaps, err := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-1"})
			require.NoError(t, err)
			require.Equal(t, "example.com/org/my-app", snaps["wt-1"].NormalizedRemote)

			// Move main-1 from old_proj to new_proj during session write.
			movedSess := mainSess
			movedSess.Project = "new_proj"
			movedObs := mainObs
			movedObs.Project = "new_proj"
			movedObs.ObservedAt = now.Add(time.Hour)
			snapProj := "new_proj"
			if viaBatch {
				_, err = d.WriteSessionBatchContext(ctx, []SessionBatchWrite{{
					Session:                 movedSess,
					IdentityObservation:     movedObs,
					IdentitySnapshotProject: &snapProj,
				}})
				require.NoError(t, err)
			} else {
				require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, movedSess, movedObs, snapProj))
			}

			snaps, err = d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-1"})
			require.NoError(t, err)
			assert.Empty(t, snaps["wt-1"].NormalizedRemote)
			assert.Equal(t, export.ProjectResolutionUnknown, snaps["wt-1"].RemoteResolution)
		})
	}
}

func TestAggregateOnlyRecordedRemoteDoesNotOverrideLiveRemote(t *testing.T) {
	ctx := t.Context()
	d := testDB(t)
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	wtPath := "/home/user/.roborev/ci-worktrees/my_app/run-1"

	require.NoError(t, d.UpsertSession(ctx, Session{
		ID: "main-1", Project: "my_app", Machine: "local",
		Agent: "claude", Cwd: "/workspace/my-app",
	}))
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:            "main-1",
		Project:              "my_app",
		Machine:              "local",
		RootPath:             "/workspace/my-app",
		RepositoryPath:       "/workspace/my-app",
		WorktreeRelationship: export.WorktreeMain,
		GitRemote:            "https://example.com/org/new-app.git",
		GitRemoteName:        "origin",
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           now,
	}))
	require.NoError(t, d.UpsertSession(ctx, Session{
		ID: "wt-1", Project: "my_app", Machine: "local",
		Agent: "codex", Cwd: wtPath,
	}))
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:        "wt-1",
		Project:          "my_app",
		Machine:          "local",
		RootPath:         wtPath,
		RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutMissing:  true,
		ObservedAt:       now.Add(time.Minute),
	}))

	// Reparse main-1 with a source-recorded historical URL (creates an aggregate row
	// for old-app while main-1's snapshot preserves new-app).
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:            "main-1",
		Project:              "my_app",
		Machine:              "local",
		RootPath:             "/workspace/my-app",
		RepositoryPath:       "/workspace/my-app",
		WorktreeRelationship: export.WorktreeMain,
		GitRemote:            "https://example.com/org/old-app.git",
		SourceRecorded:       true,
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           now.Add(time.Hour),
	}))

	snaps, err := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-1"})
	require.NoError(t, err)
	assert.Equal(t, "example.com/org/new-app", snaps["wt-1"].NormalizedRemote)
}

func TestCopySessionMetadataPreservesFreshRestoredRemoteTimestampOverOlderRemoteLessOrphan(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	wtPath := "/home/user/.roborev/ci-worktrees/my_app/run-1"

	oldPath := filepath.Join(dir, "old.db")
	oldDB, err := Open(ctx, oldPath)
	require.NoError(t, err)
	require.NoError(t, oldDB.UpsertSession(ctx, Session{
		ID: "main-1", Project: "my_app", Machine: "local",
		Agent: "claude", Cwd: "/workspace/my-app",
	}))
	require.NoError(t, oldDB.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:            "main-1",
		Project:              "my_app",
		Machine:              "local",
		RootPath:             "/workspace/my-app",
		RepositoryPath:       "/workspace/my-app",
		WorktreeRelationship: export.WorktreeMain,
		GitRemote:            "https://example.com/org/my-app.git",
		GitRemoteName:        "origin",
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           now,
	}))
	// Orphaned session observed remote removal at t2 > t1.
	require.NoError(t, oldDB.UpsertSession(ctx, Session{
		ID: "orphan-removed", Project: "my_app", Machine: "local",
		Agent: "claude", Cwd: "/workspace/my-app",
	}))
	require.NoError(t, oldDB.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:            "orphan-removed",
		Project:              "my_app",
		Machine:              "local",
		RootPath:             "/workspace/my-app",
		RepositoryPath:       "/workspace/my-app",
		WorktreeRelationship: export.WorktreeMain,
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           now.Add(time.Hour),
	}))
	require.NoError(t, oldDB.UpsertSession(ctx, Session{
		ID: "wt-1", Project: "my_app", Machine: "local",
		Agent: "codex", Cwd: wtPath,
	}))
	require.NoError(t, oldDB.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:        "wt-1",
		Project:          "my_app",
		Machine:          "local",
		RootPath:         wtPath,
		RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutMissing:  true,
		ObservedAt:       now.Add(time.Hour),
	}))
	require.NoError(t, oldDB.Close())

	// Full resync at t3 > t2 freshly verifies restored remote on main-1.
	fresh := testDB(t)
	require.NoError(t, fresh.UpsertSession(ctx, Session{
		ID: "main-1", Project: "my_app", Machine: "local",
		Agent: "claude", Cwd: "/workspace/my-app",
	}))
	require.NoError(t, fresh.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:            "main-1",
		Project:              "my_app",
		Machine:              "local",
		RootPath:             "/workspace/my-app",
		RepositoryPath:       "/workspace/my-app",
		WorktreeRelationship: export.WorktreeMain,
		GitRemote:            "https://example.com/org/my-app.git",
		GitRemoteName:        "origin",
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           now.Add(2 * time.Hour),
	}))
	require.NoError(t, fresh.UpsertSession(ctx, Session{
		ID: "wt-1", Project: "my_app", Machine: "local",
		Agent: "codex", Cwd: wtPath,
	}))
	require.NoError(t, fresh.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:        "wt-1",
		Project:          "my_app",
		Machine:          "local",
		RootPath:         wtPath,
		RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutMissing:  true,
		ObservedAt:       now.Add(2 * time.Hour),
	}))
	// Simulate orphan-removed being copied as a retained orphan session before metadata overlay.
	require.NoError(t, fresh.UpsertSession(ctx, Session{
		ID: "orphan-removed", Project: "my_app", Machine: "local",
		Agent: "claude", Cwd: "/workspace/my-app",
	}))

	require.NoError(t, fresh.CopySessionMetadataFrom(ctx, oldPath))

	snaps, err := fresh.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"main-1", "wt-1"})
	require.NoError(t, err)
	assert.Equal(t, now.Add(2*time.Hour), snaps["main-1"].ObservedAt)
	assert.Equal(t, "example.com/org/my-app", snaps["wt-1"].NormalizedRemote)
	assert.Equal(t, export.ProjectResolutionResolved, snaps["wt-1"].RemoteResolution)
}

func TestStaleLiveObservationDoesNotRevertNewerCheckoutEvidence(t *testing.T) {
	ctx := t.Context()
	d := testDB(t)
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	wtPath := "/home/user/.roborev/ci-worktrees/my_app/run-1"

	require.NoError(t, d.UpsertSession(ctx, Session{
		ID: "s1", Project: "my_app", Machine: "local",
		Agent: "claude", Cwd: "/workspace/my-app/sub",
	}))
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:            "s1",
		Project:              "my_app",
		Machine:              "local",
		RootPath:             "/workspace/my-app",
		RepositoryPath:       "/workspace/my-app",
		WorktreeRelationship: export.WorktreeMain,
		GitRemote:            "https://example.com/org/old-app.git",
		GitRemoteName:        "origin",
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           now,
	}))
	require.NoError(t, d.UpsertSession(ctx, Session{
		ID: "wt-1", Project: "my_app", Machine: "local",
		Agent: "codex", Cwd: wtPath,
	}))
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:        "wt-1",
		Project:          "my_app",
		Machine:          "local",
		RootPath:         wtPath,
		RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutMissing:  true,
		ObservedAt:       now.Add(time.Second),
	}))

	// Fresh discovery at t1 updates checkout to new-app.
	require.NoError(t, d.UpsertSession(ctx, Session{
		ID: "s2", Project: "my_app", Machine: "local",
		Agent: "claude", Cwd: "/workspace/my-app",
	}))
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:            "s2",
		Project:              "my_app",
		Machine:              "local",
		RootPath:             "/workspace/my-app",
		RepositoryPath:       "/workspace/my-app",
		WorktreeRelationship: export.WorktreeMain,
		GitRemote:            "https://example.com/org/new-app.git",
		GitRemoteName:        "origin",
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           now.Add(time.Minute),
	}))
	snaps, err := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-1"})
	require.NoError(t, err)
	require.Equal(t, "example.com/org/new-app", snaps["wt-1"].NormalizedRemote)

	// Stale cached observation (t0 + 10s < t1) for old-app arrives later; must not revert wt-1.
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:            "s1",
		Project:              "my_app",
		Machine:              "local",
		RootPath:             "/workspace/my-app",
		RepositoryPath:       "/workspace/my-app",
		WorktreeRelationship: export.WorktreeMain,
		GitRemote:            "https://example.com/org/old-app.git",
		GitRemoteName:        "origin",
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           now.Add(10 * time.Second),
	}))
	// Stale cached remote-less observation (t0 + 20s < t1) must not retract wt-1 either.
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:            "s1",
		Project:              "my_app",
		Machine:              "local",
		RootPath:             "/workspace/my-app",
		RepositoryPath:       "/workspace/my-app",
		WorktreeRelationship: export.WorktreeMain,
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           now.Add(20 * time.Second),
	}))

	snaps, err = d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"s1", "wt-1"})
	require.NoError(t, err)
	assert.Equal(t, now, snaps["s1"].ObservedAt, "stale live observation must not advance snapshot timestamp")
	assert.Equal(t, "example.com/org/new-app", snaps["wt-1"].NormalizedRemote)
}

func TestWriteSessionBatchReconcilesDeletedWorktreeWrittenBeforeMain(t *testing.T) {
	ctx := t.Context()
	d := testDB(t)
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	wtPath := "/home/user/.roborev/ci-worktrees/my_app/run-batch-1"
	proj := "my_app"

	_, err := d.WriteSessionBatchContext(ctx, []SessionBatchWrite{
		{
			Session: Session{
				ID: "wt-batch", Project: proj, Machine: "local",
				Agent: "codex", Cwd: wtPath,
			},
			IdentityObservation: export.ProjectIdentityObservation{
				SessionID:        "wt-batch",
				Project:          proj,
				Machine:          "local",
				RootPath:         wtPath,
				RemoteResolution: export.ProjectResolutionUnknown,
				CheckoutMissing:  true,
				ObservedAt:       now,
			},
			IdentitySnapshotProject: &proj,
		},
		{
			Session: Session{
				ID: "main-batch", Project: proj, Machine: "local",
				Agent: "claude", Cwd: "/workspace/my-app",
			},
			IdentityObservation: export.ProjectIdentityObservation{
				SessionID:            "main-batch",
				Project:              proj,
				Machine:              "local",
				RootPath:             "/workspace/my-app",
				RepositoryPath:       "/workspace/my-app",
				WorktreeRelationship: export.WorktreeMain,
				GitRemote:            "https://example.com/org/my-app.git",
				GitRemoteName:        "origin",
				RemoteResolution:     export.ProjectResolutionResolved,
				ObservedAt:           now.Add(time.Second),
			},
			IdentitySnapshotProject: &proj,
		},
	})
	require.NoError(t, err)

	snaps, err := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-batch"})
	require.NoError(t, err)
	assert.Equal(t, "example.com/org/my-app", snaps["wt-batch"].NormalizedRemote)
	assert.Equal(t, export.ProjectResolutionResolved, snaps["wt-batch"].RemoteResolution)
}

func TestOpenUpgradesPreInheritanceArchiveInPlace(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	seedLegacyArchive := func(t *testing.T, dbPath string) {
		t.Helper()
		d, err := Open(ctx, dbPath)
		require.NoError(t, err)
		require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, Session{
			ID: "legacy-s1", Project: "my_app", Machine: "local", Agent: "claude", Cwd: "/workspace/my-app",
		}, export.ProjectIdentityObservation{
			SessionID:            "legacy-s1",
			Project:              "my_app",
			Machine:              "local",
			RootPath:             "/workspace/my-app",
			RepositoryPath:       "/workspace/my-app",
			WorktreeRelationship: export.WorktreeMain,
			GitRemote:            "https://example.com/org/my-app.git",
			GitRemoteName:        "origin",
			RemoteResolution:     export.ProjectResolutionResolved,
			ObservedAt:           now,
		}, "my_app"))

		// Downgrade the identity tables to the pre-inheritance schema (no
		// remote_inherited, checkout_missing, project_identity_checkouts, or
		// partial candidate index) while keeping the existing row intact.
		_, err = d.getWriter().ExecContext(ctx, `
			PRAGMA foreign_keys = OFF;
			DROP TRIGGER IF EXISTS trg_sessions_create_project_identity_snapshot;
			DROP TRIGGER IF EXISTS trg_session_project_identity_snapshots_revision_insert;
			DROP TRIGGER IF EXISTS trg_session_project_identity_snapshots_revision_update;
			DROP TRIGGER IF EXISTS trg_session_project_identity_snapshots_revision_delete;
			DROP TRIGGER IF EXISTS trg_project_identity_observations_revision_insert;
			DROP TRIGGER IF EXISTS trg_project_identity_observations_revision_update;
			DROP TRIGGER IF EXISTS trg_project_identity_observations_revision_delete;
			DROP TRIGGER IF EXISTS conversation_project_insert;
			DROP TRIGGER IF EXISTS conversation_project_update;
			DROP TRIGGER IF EXISTS conversation_project_delete;
			DROP INDEX IF EXISTS idx_session_project_identity_snapshots_inherit_candidates;
			DROP TABLE IF EXISTS project_identity_checkouts;

			CREATE TABLE project_identity_observations_old (
				source_archive_id      TEXT NOT NULL DEFAULT '',
				source_archive_salt    TEXT NOT NULL DEFAULT '',
				project                TEXT NOT NULL,
				machine                TEXT NOT NULL,
				root_path              TEXT NOT NULL DEFAULT '',
				git_remote             TEXT NOT NULL DEFAULT '',
				git_remote_name        TEXT NOT NULL DEFAULT '',
				repository_path        TEXT NOT NULL DEFAULT '',
				worktree_name          TEXT NOT NULL DEFAULT '',
				worktree_root_path     TEXT NOT NULL DEFAULT '',
				worktree_relationship  TEXT NOT NULL DEFAULT 'unknown',
				checkout_state         TEXT NOT NULL DEFAULT 'unknown',
				git_branch             TEXT NOT NULL DEFAULT '',
				remote_resolution      TEXT NOT NULL DEFAULT 'unknown',
				remote_candidate_count INTEGER NOT NULL DEFAULT 0,
				observed_at            TEXT NOT NULL,
				normalized_remote      TEXT NOT NULL DEFAULT '',
				key_source             TEXT NOT NULL DEFAULT '',
				key                    TEXT NOT NULL DEFAULT '',
				PRIMARY KEY (project, machine, root_path, git_remote)
			);
			INSERT INTO project_identity_observations_old
			SELECT source_archive_id, source_archive_salt, project, machine, root_path,
				git_remote, git_remote_name, repository_path, worktree_name, worktree_root_path,
				worktree_relationship, checkout_state, git_branch, remote_resolution,
				remote_candidate_count, observed_at, normalized_remote, key_source, key
			FROM project_identity_observations;
			DROP TABLE project_identity_observations;
			ALTER TABLE project_identity_observations_old RENAME TO project_identity_observations;

			CREATE TABLE session_project_identity_snapshots_old (
				session_id             TEXT PRIMARY KEY,
				project                TEXT NOT NULL,
				machine                TEXT NOT NULL,
				root_path              TEXT NOT NULL DEFAULT '',
				git_remote             TEXT NOT NULL DEFAULT '',
				git_remote_name        TEXT NOT NULL DEFAULT '',
				recorded_git_remote    TEXT NOT NULL DEFAULT '',
				repository_path        TEXT NOT NULL DEFAULT '',
				worktree_name          TEXT NOT NULL DEFAULT '',
				worktree_root_path     TEXT NOT NULL DEFAULT '',
				worktree_relationship  TEXT NOT NULL DEFAULT 'unknown',
				checkout_state         TEXT NOT NULL DEFAULT 'unknown',
				git_branch             TEXT NOT NULL DEFAULT '',
				remote_resolution      TEXT NOT NULL DEFAULT 'unknown',
				remote_candidate_count INTEGER NOT NULL DEFAULT 0,
				observed_at            TEXT NOT NULL,
				normalized_remote      TEXT NOT NULL DEFAULT '',
				key_source             TEXT NOT NULL DEFAULT '',
				key                    TEXT NOT NULL DEFAULT '',
				FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE
			);
			INSERT INTO session_project_identity_snapshots_old
			SELECT session_id, project, machine, root_path, git_remote, git_remote_name,
				recorded_git_remote, repository_path, worktree_name, worktree_root_path,
				worktree_relationship, checkout_state, git_branch, remote_resolution,
				remote_candidate_count, observed_at, normalized_remote, key_source, key
			FROM session_project_identity_snapshots;
			DROP TABLE session_project_identity_snapshots;
			ALTER TABLE session_project_identity_snapshots_old RENAME TO session_project_identity_snapshots;
			PRAGMA foreign_keys = ON;
		`)
		require.NoError(t, err)
		require.NoError(t, d.Close())
	}

	t.Run("Open upgrades legacy archive in place", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "legacy.db")
		seedLegacyArchive(t, dbPath)

		reopened, err := Open(ctx, dbPath)
		require.NoError(t, err)
		defer reopened.Close()

		snaps, err := reopened.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"legacy-s1"})
		require.NoError(t, err)
		require.Contains(t, snaps, "legacy-s1")
		assert.Equal(t, "example.com/org/my-app", snaps["legacy-s1"].NormalizedRemote)

		var tableCount int
		require.NoError(t, reopened.getReader().QueryRowContext(ctx, `
			SELECT COUNT(*) FROM sqlite_master
			WHERE type = 'table' AND name = 'project_identity_checkouts'`,
		).Scan(&tableCount))
		assert.Equal(t, 1, tableCount)
	})

	t.Run("UpgradeExportSchemaInPlace upgrades legacy archive in place", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "legacy-export.db")
		seedLegacyArchive(t, dbPath)

		_, openErr := OpenReadOnly(ctx, dbPath)
		require.Error(t, openErr)
		require.NoError(t, UpgradeExportSchemaInPlace(ctx, dbPath, openErr))
		ro, err := OpenReadOnly(ctx, dbPath)
		require.NoError(t, err)
		defer ro.Close()

		snaps, err := ro.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"legacy-s1"})
		require.NoError(t, err)
		require.Contains(t, snaps, "legacy-s1")
		assert.Equal(t, "example.com/org/my-app", snaps["legacy-s1"].NormalizedRemote)
	})
}

func TestCheckoutStateChangeReconcilesOtherProjectsSharingCheckout(t *testing.T) {
	ctx := t.Context()
	d := testDB(t)
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	// Checkout /workspace/shared is observed under proj-a and also referenced
	// by a session assigned to proj-b.
	require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, Session{
		ID: "s-a", Project: "proj-a", Machine: "local", Agent: "claude", Cwd: "/workspace/shared",
	}, export.ProjectIdentityObservation{
		SessionID:            "s-a",
		Project:              "proj-a",
		Machine:              "local",
		RootPath:             "/workspace/shared",
		RepositoryPath:       "/workspace/shared",
		WorktreeRelationship: export.WorktreeMain,
		GitRemote:            "https://example.com/org/shared.git",
		GitRemoteName:        "origin",
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           now,
	}, "proj-a"))
	require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, Session{
		ID: "s-b", Project: "proj-a", Machine: "local", Agent: "claude", Cwd: "/workspace/shared",
	}, export.ProjectIdentityObservation{
		SessionID:            "s-b",
		Project:              "proj-a",
		Machine:              "local",
		RootPath:             "/workspace/shared",
		RepositoryPath:       "/workspace/shared",
		WorktreeRelationship: export.WorktreeMain,
		GitRemote:            "https://example.com/org/shared.git",
		GitRemoteName:        "origin",
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           now,
	}, "proj-a"))
	_, err := d.AssignSessionProject(ctx, "s-b", "proj_b")
	require.NoError(t, err)

	// Deleted ephemeral worktree under proj_b inherits org/shared.
	require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, Session{
		ID: "wt-b", Project: "proj_b", Machine: "local", Agent: "claude",
		Cwd: "/home/user/.roborev/ci-worktrees/proj_b/roborev-ci-1-2",
	}, export.ProjectIdentityObservation{
		SessionID:        "wt-b",
		Project:          "proj_b",
		Machine:          "local",
		RootPath:         "/home/user/.roborev/ci-worktrees/proj_b/roborev-ci-1-2",
		RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutMissing:  true,
		ObservedAt:       now.Add(time.Second),
	}, "proj_b"))

	snaps, err := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-b"})
	require.NoError(t, err)
	assert.Equal(t, "example.com/org/shared", snaps["wt-b"].NormalizedRemote)

	// /workspace/shared loses its remote via a proj-a observation; proj-b's
	// inherited worktree must retract too because both projects share that checkout.
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:            "s-a",
		Project:              "proj-a",
		Machine:              "local",
		RootPath:             "/workspace/shared",
		RepositoryPath:       "/workspace/shared",
		WorktreeRelationship: export.WorktreeMain,
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           now.Add(2 * time.Second),
	}))

	snaps, err = d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-b"})
	require.NoError(t, err)
	assert.Empty(t, snaps["wt-b"].NormalizedRemote)
	assert.Equal(t, export.ProjectResolutionUnknown, snaps["wt-b"].RemoteResolution)
}

func TestWorktreeMappingDisableDeleteNarrowRetractsInheritedRemote(t *testing.T) {
	ctx := t.Context()
	d := testDB(t)
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	rule, err := d.CreateWorktreeProjectMapping(ctx, WorktreeProjectMapping{
		Machine:    "local",
		PathPrefix: "/custom/pool",
		Layout:     WorktreeMappingLayoutExplicit,
		Project:    "my_app",
		Enabled:    true,
	})
	require.NoError(t, err)

	require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, Session{
		ID: "main-1", Project: "my_app", Machine: "local", Agent: "claude", Cwd: "/workspace/my-app",
	}, export.ProjectIdentityObservation{
		SessionID:            "main-1",
		Project:              "my_app",
		Machine:              "local",
		RootPath:             "/workspace/my-app",
		RepositoryPath:       "/workspace/my-app",
		WorktreeRelationship: export.WorktreeMain,
		GitRemote:            "https://example.com/org/my-app.git",
		GitRemoteName:        "origin",
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           now,
	}, "my_app"))
	require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, Session{
		ID: "wt-custom", Project: "my_app", Machine: "local", Agent: "claude", Cwd: "/custom/pool/run-1",
	}, export.ProjectIdentityObservation{
		SessionID:        "wt-custom",
		Project:          "my_app",
		Machine:          "local",
		RootPath:         "/custom/pool/run-1",
		RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutMissing:  true,
		ObservedAt:       now.Add(time.Second),
	}, "run-1"))

	assertInherited := func(wantRemote string, wantRes export.ProjectResolution) {
		t.Helper()
		snaps, snapErr := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-custom"})
		require.NoError(t, snapErr)
		assert.Equal(t, wantRemote, snaps["wt-custom"].NormalizedRemote)
		assert.Equal(t, wantRes, snaps["wt-custom"].RemoteResolution)
	}
	assertInherited("example.com/org/my-app", export.ProjectResolutionResolved)

	// Disabling the supporting rule retracts the inherited remote.
	disabled := rule
	disabled.Enabled = false
	_, err = d.UpdateWorktreeProjectMapping(ctx, "local", rule.ID, disabled)
	require.NoError(t, err)
	assertInherited("", export.ProjectResolutionUnknown)

	// Re-enabling restores inheritance.
	_, err = d.UpdateWorktreeProjectMapping(ctx, "local", rule.ID, rule)
	require.NoError(t, err)
	assertInherited("example.com/org/my-app", export.ProjectResolutionResolved)

	// Narrowing the prefix so /custom/pool/run-1 no longer matches retracts it.
	narrowed := rule
	narrowed.PathPrefix = "/custom/pool/other"
	_, err = d.UpdateWorktreeProjectMapping(ctx, "local", rule.ID, narrowed)
	require.NoError(t, err)
	assertInherited("", export.ProjectResolutionUnknown)

	// Widening back restores it, then deleting retracts it.
	_, err = d.UpdateWorktreeProjectMapping(ctx, "local", rule.ID, rule)
	require.NoError(t, err)
	assertInherited("example.com/org/my-app", export.ProjectResolutionResolved)

	require.NoError(t, d.DeleteWorktreeProjectMapping(ctx, "local", rule.ID))
	assertInherited("", export.ProjectResolutionUnknown)
}

func TestAdoptMachineIdentityMigratesCheckoutsAndReconcilesWorktrees(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	t.Run("migrated remote-less checkout blocks inheritance on adopted identity", func(t *testing.T) {
		d := testDB(t)
		require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, Session{
			ID: "old-main", Project: "my_app", Machine: "old-box", Agent: "claude", Cwd: "/workspace/my-app",
		}, export.ProjectIdentityObservation{
			SessionID:            "old-main",
			Project:              "my_app",
			Machine:              "old-box",
			RootPath:             "/workspace/my-app",
			RepositoryPath:       "/workspace/my-app",
			WorktreeRelationship: export.WorktreeMain,
			GitRemote:            "https://example.com/org/my-app.git",
			GitRemoteName:        "origin",
			RemoteResolution:     export.ProjectResolutionResolved,
			ObservedAt:           now,
		}, "my_app"))
		// Checkout loses its remote at t+1 on old-box.
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID:            "old-main",
			Project:              "my_app",
			Machine:              "old-box",
			RootPath:             "/workspace/my-app",
			RepositoryPath:       "/workspace/my-app",
			WorktreeRelationship: export.WorktreeMain,
			RemoteResolution:     export.ProjectResolutionResolved,
			ObservedAt:           now.Add(time.Minute),
		}))
		// Deleted worktree already recorded on new-box.
		require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, Session{
			ID: "wt-new", Project: "my_app", Machine: "new-box", Agent: "claude",
			Cwd: "/home/user/.roborev/ci-worktrees/my_app/roborev-ci-7-1",
		}, export.ProjectIdentityObservation{
			SessionID:        "wt-new",
			Project:          "my_app",
			Machine:          "new-box",
			RootPath:         "/home/user/.roborev/ci-worktrees/my_app/roborev-ci-7-1",
			RemoteResolution: export.ProjectResolutionUnknown,
			CheckoutMissing:  true,
			ObservedAt:       now.Add(2 * time.Minute),
		}, "my_app"))

		require.NoError(t, d.AdoptMachineIdentity(ctx, "new-box", []string{"old-box"}))

		var oldCheckoutCount, newCheckoutCount int
		var newCheckoutRemote string
		require.NoError(t, d.getReader().QueryRowContext(ctx,
			`SELECT COUNT(*) FROM project_identity_checkouts WHERE machine = 'old-box'`,
		).Scan(&oldCheckoutCount))
		require.NoError(t, d.getReader().QueryRowContext(ctx,
			`SELECT COUNT(*), COALESCE(MAX(git_remote), '') FROM project_identity_checkouts WHERE machine = 'new-box' AND checkout_path = '/workspace/my-app'`,
		).Scan(&newCheckoutCount, &newCheckoutRemote))
		assert.Zero(t, oldCheckoutCount)
		assert.Equal(t, 1, newCheckoutCount)
		assert.Empty(t, newCheckoutRemote)

		snaps, err := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-new"})
		require.NoError(t, err)
		assert.Empty(t, snaps["wt-new"].NormalizedRemote)
		assert.Equal(t, export.ProjectResolutionUnknown, snaps["wt-new"].RemoteResolution)
	})

	t.Run("adopting machine with unambiguous remote upgrades pending deleted worktree", func(t *testing.T) {
		d := testDB(t)
		require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, Session{
			ID: "old-main", Project: "my_app", Machine: "old-box", Agent: "claude", Cwd: "/workspace/my-app",
		}, export.ProjectIdentityObservation{
			SessionID:            "old-main",
			Project:              "my_app",
			Machine:              "old-box",
			RootPath:             "/workspace/my-app",
			RepositoryPath:       "/workspace/my-app",
			WorktreeRelationship: export.WorktreeMain,
			GitRemote:            "https://example.com/org/my-app.git",
			GitRemoteName:        "origin",
			RemoteResolution:     export.ProjectResolutionResolved,
			ObservedAt:           now,
		}, "my_app"))
		require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, Session{
			ID: "wt-new", Project: "my_app", Machine: "new-box", Agent: "claude",
			Cwd: "/home/user/.roborev/ci-worktrees/my_app/roborev-ci-7-2",
		}, export.ProjectIdentityObservation{
			SessionID:        "wt-new",
			Project:          "my_app",
			Machine:          "new-box",
			RootPath:         "/home/user/.roborev/ci-worktrees/my_app/roborev-ci-7-2",
			RemoteResolution: export.ProjectResolutionUnknown,
			CheckoutMissing:  true,
			ObservedAt:       now.Add(time.Minute),
		}, "my_app"))

		require.NoError(t, d.AdoptMachineIdentity(ctx, "new-box", []string{"old-box"}))

		snaps, err := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-new"})
		require.NoError(t, err)
		assert.Equal(t, "example.com/org/my-app", snaps["wt-new"].NormalizedRemote)
		assert.Equal(t, export.ProjectResolutionResolved, snaps["wt-new"].RemoteResolution)
	})
}

func TestWriteSessionBatchDefersDeletedWorktreeInheritanceUntilEndOfBatch(t *testing.T) {
	ctx := t.Context()
	d := testDB(t)
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	// Pre-existing unambiguous remote for my_app.
	require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, Session{
		ID: "main-existing", Project: "my_app", Machine: "local", Agent: "claude", Cwd: "/workspace/my-app",
	}, export.ProjectIdentityObservation{
		SessionID:            "main-existing",
		Project:              "my_app",
		Machine:              "local",
		RootPath:             "/workspace/my-app",
		RepositoryPath:       "/workspace/my-app",
		WorktreeRelationship: export.WorktreeMain,
		GitRemote:            "https://example.com/org/my-app.git",
		GitRemoteName:        "origin",
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           now,
	}, "my_app"))

	lookups := 0
	d.onUnambiguousRemoteLookup = func(project, machine string) {
		if project == "my_app" && machine == "local" {
			lookups++
		}
	}
	t.Cleanup(func() { d.onUnambiguousRemoteLookup = nil })

	proj := "my_app"
	_, err := d.WriteSessionBatch([]SessionBatchWrite{
		{
			Session: Session{
				ID: "wt-1", Project: proj, Machine: "local", Agent: "claude",
				Cwd: "/home/user/.roborev/ci-worktrees/my_app/roborev-ci-9-1",
			},
			IdentityObservation: export.ProjectIdentityObservation{
				SessionID:        "wt-1",
				Project:          proj,
				Machine:          "local",
				RootPath:         "/home/user/.roborev/ci-worktrees/my_app/roborev-ci-9-1",
				RemoteResolution: export.ProjectResolutionUnknown,
				CheckoutMissing:  true,
				ObservedAt:       now.Add(time.Second),
			},
			IdentitySnapshotProject: &proj,
		},
		{
			Session: Session{
				ID: "wt-2", Project: proj, Machine: "local", Agent: "claude",
				Cwd: "/home/user/.roborev/ci-worktrees/my_app/roborev-ci-9-2",
			},
			IdentityObservation: export.ProjectIdentityObservation{
				SessionID:        "wt-2",
				Project:          proj,
				Machine:          "local",
				RootPath:         "/home/user/.roborev/ci-worktrees/my_app/roborev-ci-9-2",
				RemoteResolution: export.ProjectResolutionUnknown,
				CheckoutMissing:  true,
				ObservedAt:       now.Add(2 * time.Second),
			},
			IdentitySnapshotProject: &proj,
		},
	})
	require.NoError(t, err)
	assert.Equal(t, 1, lookups, "batch write must run exactly one inheritance evidence lookup per (project, machine)")

	snaps, err := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-1", "wt-2"})
	require.NoError(t, err)
	for _, id := range []string{"wt-1", "wt-2"} {
		assert.Equal(t, "example.com/org/my-app", snaps[id].NormalizedRemote, "session %s", id)
		assert.Equal(t, export.ProjectResolutionResolved, snaps[id].RemoteResolution, "session %s", id)
	}
}

func TestCopySessionMetadataFromDirectAggregateReplacesInheritedAggregate(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	oldPath := filepath.Join(t.TempDir(), "old.db")
	oldDB, err := Open(ctx, oldPath)
	require.NoError(t, err)
	require.NoError(t, oldDB.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		Project:              "my_app",
		Machine:              "local",
		RootPath:             "/home/user/.roborev/ci-worktrees/my_app/roborev-ci-8-1",
		RepositoryPath:       "/workspace/my-app",
		WorktreeRelationship: export.WorktreeLinked,
		GitRemote:            "https://example.com/org/my-app.git",
		GitRemoteName:        "origin",
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           now,
	}))
	require.NoError(t, oldDB.Close())

	fresh := testDB(t)
	require.NoError(t, fresh.UpsertSessionWithProjectIdentity(ctx, Session{
		ID: "main-1", Project: "my_app", Machine: "local", Agent: "claude", Cwd: "/workspace/my-app",
	}, export.ProjectIdentityObservation{
		SessionID:            "main-1",
		Project:              "my_app",
		Machine:              "local",
		RootPath:             "/workspace/my-app",
		RepositoryPath:       "/workspace/my-app",
		WorktreeRelationship: export.WorktreeMain,
		GitRemote:            "https://example.com/org/my-app.git",
		GitRemoteName:        "origin",
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           now,
	}, "my_app"))
	require.NoError(t, fresh.UpsertSessionWithProjectIdentity(ctx, Session{
		ID: "wt-1", Project: "my_app", Machine: "local", Agent: "claude",
		Cwd: "/home/user/.roborev/ci-worktrees/my_app/roborev-ci-8-1",
	}, export.ProjectIdentityObservation{
		SessionID:        "wt-1",
		Project:          "my_app",
		Machine:          "local",
		RootPath:         "/home/user/.roborev/ci-worktrees/my_app/roborev-ci-8-1",
		RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutMissing:  true,
		ObservedAt:       now.Add(time.Second),
	}, "my_app"))

	var beforeInherited int
	require.NoError(t, fresh.getReader().QueryRowContext(ctx, `
		SELECT remote_inherited FROM project_identity_observations
		WHERE project = 'my_app' AND machine = 'local'
		  AND root_path = '/home/user/.roborev/ci-worktrees/my_app/roborev-ci-8-1'
		  AND git_remote = 'https://example.com/org/my-app.git'`,
	).Scan(&beforeInherited))
	require.Equal(t, 1, beforeInherited)

	require.NoError(t, fresh.CopySessionMetadataFrom(ctx, oldPath))

	var afterInherited int
	var afterRemoteName string
	require.NoError(t, fresh.getReader().QueryRowContext(ctx, `
		SELECT remote_inherited, git_remote_name FROM project_identity_observations
		WHERE project = 'my_app' AND machine = 'local'
		  AND root_path = '/home/user/.roborev/ci-worktrees/my_app/roborev-ci-8-1'
		  AND git_remote = 'https://example.com/org/my-app.git'`,
	).Scan(&afterInherited, &afterRemoteName))
	assert.Zero(t, afterInherited, "direct legacy aggregate must replace colliding inherited aggregate")
	assert.Equal(t, "origin", afterRemoteName)
}

func TestOriginMetadataImportPreservesMappedCustomWorktreeExport(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	origin := testDB(t)
	_, err := origin.CreateWorktreeProjectMapping(ctx, WorktreeProjectMapping{
		Machine:    "devbox",
		PathPrefix: "/custom/pool",
		Layout:     WorktreeMappingLayoutExplicit,
		Project:    "my_app",
		Enabled:    true,
	})
	require.NoError(t, err)
	require.NoError(t, origin.UpsertSessionWithProjectIdentity(ctx, Session{
		ID: "main-1", Project: "my_app", Machine: "devbox", Agent: "claude", Cwd: "/workspace/my-app",
	}, export.ProjectIdentityObservation{
		SessionID:            "main-1",
		Project:              "my_app",
		Machine:              "devbox",
		RootPath:             "/workspace/my-app",
		RepositoryPath:       "/workspace/my-app",
		WorktreeRelationship: export.WorktreeMain,
		GitRemote:            "https://example.com/org/my-app.git",
		GitRemoteName:        "origin",
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           now,
	}, "my_app"))
	require.NoError(t, origin.UpsertSessionWithProjectIdentity(ctx, Session{
		ID: "wt-origin", Project: "my_app", Machine: "devbox", Agent: "claude", Cwd: "/custom/pool/run-1",
	}, export.ProjectIdentityObservation{
		SessionID:        "wt-origin",
		Project:          "my_app",
		Machine:          "devbox",
		RootPath:         "/custom/pool/run-1",
		RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutMissing:  true,
		ObservedAt:       now.Add(time.Second),
	}, "run-1"))

	originMeta, err := origin.LoadLocalOriginMetadata(ctx, RemoteOriginMetadataCursor{}, []string{"devbox"})
	require.NoError(t, err)
	require.True(t, originMeta.Available)

	collector := testDB(t)
	_, err = collector.CreateWorktreeProjectMapping(ctx, WorktreeProjectMapping{
		Machine:    "devbox",
		PathPrefix: "/custom/pool",
		Layout:     WorktreeMappingLayoutExplicit,
		Project:    "my_app",
		Enabled:    true,
	})
	require.NoError(t, err)
	startedAt := now.Format(time.RFC3339)
	endedAt := now.Add(time.Minute).Format(time.RFC3339)
	require.NoError(t, collector.UpsertSessionWithProjectIdentity(ctx, Session{
		ID: "devbox~wt-origin", Project: "run-1", Machine: "devbox", Agent: "claude",
		Cwd: "/custom/pool/run-1", StartedAt: &startedAt, EndedAt: &endedAt, MessageCount: 2,
	}, export.ProjectIdentityObservation{
		SessionID:        "devbox~wt-origin",
		Project:          "run-1",
		Machine:          "devbox",
		RootPath:         "/custom/pool/run-1",
		RemoteResolution: export.ProjectResolutionUnknown,
		ObservedAt:       now,
	}, "run-1"))
	require.NoError(t, collector.InsertMessages(ctx, []Message{
		{SessionID: "devbox~wt-origin", Ordinal: 0, Role: "user", Content: "hi", Timestamp: startedAt},
		{SessionID: "devbox~wt-origin", Ordinal: 1, Role: "assistant", Content: "hello", Timestamp: endedAt},
	}))

	applied, err := collector.ApplyRemoteOriginMetadata(ctx, "devbox", originMeta, true)
	require.NoError(t, err)
	assert.Equal(t, 1, applied)

	// Session export and reporting export must resolve under my_app even though
	// ApplyRemoteOriginMetadata cleared remote_inherited to 0 and kept snapshot.project = "run-1".
	sessExport, err := collector.ExportSessionSummaries(ctx, SessionExportOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, sessExport.Rows, 1)
	assert.Equal(t, "my_app", sessExport.Rows[0].Project)
	assert.Equal(t, export.ProjectResolutionResolved, sessExport.Rows[0].ProjectReference.Resolution)
	require.NotNil(t, sessExport.Rows[0].ProjectReference.Identity)
	assert.Equal(t, "example.com/org/my-app", sessExport.Rows[0].ProjectReference.Identity.NormalizedRemote)

	day, err := collector.ExportReportingDay(ctx, ReportingExportOptions{
		Date:          time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC),
		Now:           now.Add(24 * time.Hour),
		SchemaVersion: export.ReportingJointSchemaVersion,
	})
	require.NoError(t, err)
	var foundResolved bool
	for _, h := range day.Hours {
		if h.Joint == nil {
			continue
		}
		for _, entry := range h.Joint.Projects {
			if entry.DisplayLabel == "my_app" && entry.Resolution == export.ProjectResolutionResolved &&
				entry.Identity != nil && entry.Identity.NormalizedRemote == "example.com/org/my-app" {
				foundResolved = true
			}
		}
	}
	assert.True(t, foundResolved, "reporting export must resolve origin-imported mapped worktree under my_app")

	// Manual assignment to the exact project the mapping produces ("my_app")
	// must disable mapping-derived export alignment via the assigned check.
	_, err = collector.AssignSessionProject(ctx, "devbox~wt-origin", "my_app")
	require.NoError(t, err)
	dayAfterManual, err := collector.ExportReportingDay(ctx, ReportingExportOptions{
		Date:          time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC),
		Now:           now.Add(24 * time.Hour),
		SchemaVersion: export.ReportingJointSchemaVersion,
	})
	require.NoError(t, err)
	var manualUnknown, manualResolved bool
	for _, h := range dayAfterManual.Hours {
		if h.Joint == nil {
			continue
		}
		for _, entry := range h.Joint.Projects {
			if entry.DisplayLabel != "my_app" {
				continue
			}
			if entry.Resolution == export.ProjectResolutionUnknown {
				manualUnknown = true
			}
			if entry.Resolution == export.ProjectResolutionResolved {
				manualResolved = true
			}
		}
	}
	assert.True(t, manualUnknown, "manual assignment on my_app must export as unknown")
	assert.False(t, manualResolved, "manual assignment must not inherit worktree mapping alignment")
}

func TestApplyWorktreeReclassificationRetractsProjectsLosingEligibility(t *testing.T) {
	ctx := t.Context()
	d := testDB(t)
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, Session{
		ID: "main-a", Project: "my_app", Machine: "local", Agent: "claude", Cwd: "/workspace/my-app",
	}, export.ProjectIdentityObservation{
		SessionID:            "main-a",
		Project:              "my_app",
		Machine:              "local",
		RootPath:             "/workspace/my-app",
		RepositoryPath:       "/workspace/my-app",
		WorktreeRelationship: export.WorktreeMain,
		GitRemote:            "https://example.com/org/my-app.git",
		GitRemoteName:        "origin",
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           now,
	}, "my_app"))
	require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, Session{
		ID: "wt-a", Project: "my_app", Machine: "local", Agent: "codex", Cwd: "/custom/dyn/my_app/slot-1",
	}, export.ProjectIdentityObservation{
		SessionID:        "wt-a",
		Project:          "my_app",
		Machine:          "local",
		RootPath:         "/custom/dyn/my_app/slot-1",
		RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutMissing:  true,
		ObservedAt:       now.Add(time.Second),
	}, "my_app"))

	_, err := d.CreateWorktreeProjectMapping(ctx, WorktreeProjectMapping{
		Machine:    "local",
		PathPrefix: "/custom/dyn",
		Layout:     WorktreeMappingLayoutPattern,
		Pattern:    "{repo}/*",
		Enabled:    true,
	})
	require.NoError(t, err)

	snaps, err := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-a"})
	require.NoError(t, err)
	require.Equal(t, "example.com/org/my-app", snaps["wt-a"].NormalizedRemote)

	// Narrow the dynamic rule via ApplyWorktreeReclassification by replacing it
	// with a disabled rule on the same prefix; my_app loses eligibility and must
	// retract even though evaluation.projects is empty.
	replacement := WorktreeReclassificationDraft{
		Machine:    "local",
		PathPrefix: "/custom/dyn",
		Layout:     WorktreeMappingLayoutPattern,
		Pattern:    "{repo}/*",
		Enabled:    false,
	}
	preview, err := d.PreviewWorktreeReclassification(ctx, replacement)
	require.NoError(t, err)
	_, _, err = d.ApplyWorktreeReclassification(ctx, replacement, preview.MappingToken, preview.ExistingMappingID)
	require.NoError(t, err)

	snaps, err = d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-a"})
	require.NoError(t, err)
	assert.Empty(t, snaps["wt-a"].NormalizedRemote)
	assert.Equal(t, export.ProjectResolutionUnknown, snaps["wt-a"].RemoteResolution)
}

func TestConfiguredWorktreeMappingRemovalRetractsInheritedRemote(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	t.Run("ApplyWorktreeProjectMappings retracts when last config rule is removed", func(t *testing.T) {
		d := testDB(t)
		require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, Session{
			ID: "main-1", Project: "my_app", Machine: "local", Agent: "claude", Cwd: "/workspace/my-app",
		}, export.ProjectIdentityObservation{
			SessionID:            "main-1",
			Project:              "my_app",
			Machine:              "local",
			RootPath:             "/workspace/my-app",
			RepositoryPath:       "/workspace/my-app",
			WorktreeRelationship: export.WorktreeMain,
			GitRemote:            "https://example.com/org/my-app.git",
			GitRemoteName:        "origin",
			RemoteResolution:     export.ProjectResolutionResolved,
			ObservedAt:           now,
		}, "my_app"))
		require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, Session{
			ID: "wt-cfg", Project: "my_app", Machine: "local", Agent: "claude", Cwd: "/cfg-pool/run-1",
		}, export.ProjectIdentityObservation{
			SessionID:        "wt-cfg",
			Project:          "my_app",
			Machine:          "local",
			RootPath:         "/cfg-pool/run-1",
			RemoteResolution: export.ProjectResolutionUnknown,
			CheckoutMissing:  true,
			ObservedAt:       now.Add(time.Second),
		}, "run-1"))

		d.SetConfiguredWorktreeMappings("local", []worktree.Rule{{
			PathPrefix: "/cfg-pool",
			Layout:     worktree.LayoutExplicit,
			Project:    "my_app",
		}})
		_, err := d.ApplyWorktreeProjectMappings(ctx, "local")
		require.NoError(t, err)

		snaps, err := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-cfg"})
		require.NoError(t, err)
		require.Equal(t, "example.com/org/my-app", snaps["wt-cfg"].NormalizedRemote)

		d.SetConfiguredWorktreeMappings("local", nil)
		_, err = d.ApplyWorktreeProjectMappings(ctx, "local")
		require.NoError(t, err)

		snaps, err = d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-cfg"})
		require.NoError(t, err)
		assert.Empty(t, snaps["wt-cfg"].NormalizedRemote)
		assert.Equal(t, export.ProjectResolutionUnknown, snaps["wt-cfg"].RemoteResolution)
	})

	t.Run("BindConfiguredWorktreeMappings retracts when config rules are cleared", func(t *testing.T) {
		d := testDB(t)
		require.NoError(t, d.SetSyncState(ctx, artifactLocalInstallationStateKey, "workstation"))
		require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, Session{
			ID: "main-1", Project: "my_app", Machine: "workstation", Agent: "claude", Cwd: "/workspace/my-app",
		}, export.ProjectIdentityObservation{
			SessionID:            "main-1",
			Project:              "my_app",
			Machine:              "workstation",
			RootPath:             "/workspace/my-app",
			RepositoryPath:       "/workspace/my-app",
			WorktreeRelationship: export.WorktreeMain,
			GitRemote:            "https://example.com/org/my-app.git",
			GitRemoteName:        "origin",
			RemoteResolution:     export.ProjectResolutionResolved,
			ObservedAt:           now,
		}, "my_app"))
		require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, Session{
			ID: "wt-cfg", Project: "my_app", Machine: "workstation", Agent: "claude", Cwd: "/cfg-pool/run-1",
		}, export.ProjectIdentityObservation{
			SessionID:        "wt-cfg",
			Project:          "my_app",
			Machine:          "workstation",
			RootPath:         "/cfg-pool/run-1",
			RemoteResolution: export.ProjectResolutionUnknown,
			CheckoutMissing:  true,
			ObservedAt:       now.Add(time.Second),
		}, "run-1"))

		require.NoError(t, d.BindConfiguredWorktreeMappings(ctx, []worktree.Rule{{
			PathPrefix: "/cfg-pool",
			Layout:     worktree.LayoutExplicit,
			Project:    "my_app",
		}}))
		snaps, err := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-cfg"})
		require.NoError(t, err)
		require.Equal(t, "example.com/org/my-app", snaps["wt-cfg"].NormalizedRemote)

		// Binding the exact same rules again must be a steady-state no-op
		// (zero inheritance lookups).
		rebindLookups := 0
		d.onUnambiguousRemoteLookup = func(string, string) { rebindLookups++ }
		require.NoError(t, d.BindConfiguredWorktreeMappings(ctx, []worktree.Rule{{
			PathPrefix: "/cfg-pool",
			Layout:     worktree.LayoutExplicit,
			Project:    "my_app",
		}}))
		d.onUnambiguousRemoteLookup = nil
		assert.Zero(t, rebindLookups, "unchanged configured rules must skip reconciliation")

		require.NoError(t, d.BindConfiguredWorktreeMappings(ctx, nil))
		snaps, err = d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-cfg"})
		require.NoError(t, err)
		assert.Empty(t, snaps["wt-cfg"].NormalizedRemote)
		assert.Equal(t, export.ProjectResolutionUnknown, snaps["wt-cfg"].RemoteResolution)
	})
}

func TestCopySessionMetadataFromPreservesRecreatedNonGitDirectoryOverInheritedRemote(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	oldPath := filepath.Join(t.TempDir(), "old.db")
	oldDB, err := Open(ctx, oldPath)
	require.NoError(t, err)
	_, err = oldDB.CreateWorktreeProjectMapping(ctx, WorktreeProjectMapping{
		Machine: "local", PathPrefix: "/custom/pool", Layout: WorktreeMappingLayoutExplicit,
		Project: "my_app", Enabled: true,
	})
	require.NoError(t, err)
	require.NoError(t, oldDB.UpsertSessionWithProjectIdentity(ctx, Session{
		ID: "main-1", Project: "my_app", Machine: "local", Agent: "claude", Cwd: "/workspace/my-app",
	}, export.ProjectIdentityObservation{
		SessionID: "main-1", Project: "my_app", Machine: "local",
		RootPath: "/workspace/my-app", RepositoryPath: "/workspace/my-app",
		WorktreeRelationship: export.WorktreeMain, GitRemote: "https://example.com/org/my-app.git",
		GitRemoteName: "origin", RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
	}, "my_app"))
	// Previously deleted custom worktree with inherited remote.
	require.NoError(t, oldDB.UpsertSessionWithProjectIdentity(ctx, Session{
		ID: "wt-recreated", Project: "my_app", Machine: "local", Agent: "claude", Cwd: "/custom/pool/run-1",
	}, export.ProjectIdentityObservation{
		SessionID: "wt-recreated", Project: "my_app", Machine: "local",
		RootPath: "/custom/pool/run-1", RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutMissing: true, ObservedAt: now.Add(time.Second),
	}, "run-1"))
	// Previously directly observed checkout that was later stripped of .git.
	require.NoError(t, oldDB.UpsertSessionWithProjectIdentity(ctx, Session{
		ID: "direct-recreated", Project: "my_app", Machine: "local", Agent: "claude", Cwd: "/custom/pool/direct-1",
	}, export.ProjectIdentityObservation{
		SessionID: "direct-recreated", Project: "my_app", Machine: "local",
		RootPath: "/custom/pool/direct-1", RepositoryPath: "/custom/pool/direct-1",
		WorktreeRelationship: export.WorktreeMain, GitRemote: "https://example.com/org/my-app.git",
		GitRemoteName: "origin", RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
	}, "direct-1"))
	require.NoError(t, oldDB.Close())

	fresh := testDB(t)
	_, err = fresh.CreateWorktreeProjectMapping(ctx, WorktreeProjectMapping{
		Machine: "local", PathPrefix: "/custom/pool", Layout: WorktreeMappingLayoutExplicit,
		Project: "my_app", Enabled: true,
	})
	require.NoError(t, err)
	require.NoError(t, fresh.UpsertSessionWithProjectIdentity(ctx, Session{
		ID: "main-1", Project: "my_app", Machine: "local", Agent: "claude", Cwd: "/workspace/my-app",
	}, export.ProjectIdentityObservation{
		SessionID: "main-1", Project: "my_app", Machine: "local",
		RootPath: "/workspace/my-app", RepositoryPath: "/workspace/my-app",
		WorktreeRelationship: export.WorktreeMain, GitRemote: "https://example.com/org/my-app.git",
		GitRemoteName: "origin", RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now.Add(time.Hour),
	}, "my_app"))
	// Fresh rebuild sees both directories existing on disk without .git (CheckoutPresent=true).
	require.NoError(t, fresh.UpsertSessionWithProjectIdentity(ctx, Session{
		ID: "wt-recreated", Project: "my_app", Machine: "local", Agent: "claude", Cwd: "/custom/pool/run-1",
	}, export.ProjectIdentityObservation{
		SessionID: "wt-recreated", Project: "my_app", Machine: "local",
		RootPath: "/custom/pool/run-1", RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutPresent: true, ObservedAt: now.Add(time.Hour),
	}, "run-1"))
	require.NoError(t, fresh.UpsertSessionWithProjectIdentity(ctx, Session{
		ID: "direct-recreated", Project: "my_app", Machine: "local", Agent: "claude", Cwd: "/custom/pool/direct-1",
	}, export.ProjectIdentityObservation{
		SessionID: "direct-recreated", Project: "my_app", Machine: "local",
		RootPath: "/custom/pool/direct-1", RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutPresent: true, ObservedAt: now.Add(time.Hour),
	}, "direct-1"))

	require.NoError(t, fresh.CopySessionMetadataFrom(ctx, oldPath))

	snaps, err := fresh.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-recreated", "direct-recreated"})
	require.NoError(t, err)
	assert.Empty(t, snaps["wt-recreated"].NormalizedRemote, "recreated non-Git folder must not keep old inherited remote")
	assert.Equal(t, export.ProjectResolutionUnknown, snaps["wt-recreated"].RemoteResolution)
	assert.Equal(t, "example.com/org/my-app", snaps["direct-recreated"].NormalizedRemote, "historical direct remote must still survive rebuild")

	var staleInheritedAgg int
	require.NoError(t, fresh.getReader().QueryRowContext(ctx, `
		SELECT COUNT(*) FROM project_identity_observations
		WHERE machine = 'local' AND root_path = '/custom/pool/run-1' AND remote_inherited = 1`,
	).Scan(&staleInheritedAgg))
	assert.Zero(t, staleInheritedAgg, "stale inherited aggregate for recreated non-Git folder must be cleaned")
}

func TestCopySessionMetadataFromPreservesRecreatedRemoteLessRepoOverInheritedRemote(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	oldPath := filepath.Join(t.TempDir(), "old-remoteless.db")
	oldDB, err := Open(ctx, oldPath)
	require.NoError(t, err)
	_, err = oldDB.CreateWorktreeProjectMapping(ctx, WorktreeProjectMapping{
		Machine: "local", PathPrefix: "/custom/pool", Layout: WorktreeMappingLayoutExplicit,
		Project: "my_app", Enabled: true,
	})
	require.NoError(t, err)
	require.NoError(t, oldDB.UpsertSessionWithProjectIdentity(ctx, Session{
		ID: "main-1", Project: "my_app", Machine: "local", Agent: "claude", Cwd: "/workspace/my-app",
	}, export.ProjectIdentityObservation{
		SessionID: "main-1", Project: "my_app", Machine: "local",
		RootPath: "/workspace/my-app", RepositoryPath: "/workspace/my-app",
		WorktreeRelationship: export.WorktreeMain, GitRemote: "https://example.com/org/my-app.git",
		GitRemoteName: "origin", RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
	}, "my_app"))
	require.NoError(t, oldDB.UpsertSessionWithProjectIdentity(ctx, Session{
		ID: "wt-recreated-git", Project: "my_app", Machine: "local", Agent: "claude", Cwd: "/custom/pool/run-git",
	}, export.ProjectIdentityObservation{
		SessionID: "wt-recreated-git", Project: "my_app", Machine: "local",
		RootPath: "/custom/pool/run-git", RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutMissing: true, ObservedAt: now.Add(time.Second),
	}, "run-git"))
	require.NoError(t, oldDB.UpsertSessionWithProjectIdentity(ctx, Session{
		ID: "wt-recreated-git-sub", Project: "my_app", Machine: "local", Agent: "claude", Cwd: "/custom/pool/run-git/src",
	}, export.ProjectIdentityObservation{
		SessionID: "wt-recreated-git-sub", Project: "my_app", Machine: "local",
		RootPath: "/custom/pool/run-git/src", RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutMissing: true, ObservedAt: now.Add(2 * time.Second),
	}, "src"))
	snaps, err := oldDB.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-recreated-git", "wt-recreated-git-sub"})
	require.NoError(t, err)
	require.Equal(t, "example.com/org/my-app", snaps["wt-recreated-git"].NormalizedRemote)
	require.Equal(t, "example.com/org/my-app", snaps["wt-recreated-git-sub"].NormalizedRemote)
	// An unrelated sessionless inherited aggregate-only observation on another
	// project whose remote remains unambiguous must survive rebuilding my_app.
	_, err = oldDB.CreateWorktreeProjectMapping(ctx, WorktreeProjectMapping{
		Machine: "local", PathPrefix: "/other/pool", Layout: WorktreeMappingLayoutExplicit,
		Project: "other_app", Enabled: true,
	})
	require.NoError(t, err)
	require.NoError(t, oldDB.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		Project: "other_app", Machine: "local",
		RootPath: "/workspace/other-app", RepositoryPath: "/workspace/other-app",
		WorktreeRelationship: export.WorktreeMain, GitRemote: "https://example.com/org/other-app.git",
		GitRemoteName: "origin", RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
	}))
	require.NoError(t, oldDB.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		Project: "other_app", Machine: "local",
		RootPath: "/other/pool/unrelated-agg", RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutMissing: true, ObservedAt: now.Add(3 * time.Second),
	}))
	var unrelatedBefore int
	require.NoError(t, oldDB.getReader().QueryRowContext(ctx, `
		SELECT COUNT(*) FROM project_identity_observations
		WHERE machine = 'local' AND root_path = '/other/pool/unrelated-agg' AND remote_inherited = 1`,
	).Scan(&unrelatedBefore))
	require.Equal(t, 1, unrelatedBefore)
	require.NoError(t, oldDB.Close())

	// Fresh rebuild sees /custom/pool/run-git recreated as a remote-less local
	// Git repo (which discovery records as ProjectResolutionResolved with empty
	// GitRemote and non-empty RepositoryPath) while /src stays absent.
	fresh := testDB(t)
	require.NoError(t, fresh.UpsertSessionWithProjectIdentity(ctx, Session{
		ID: "main-1", Project: "my_app", Machine: "local", Agent: "claude", Cwd: "/workspace/my-app",
	}, export.ProjectIdentityObservation{
		SessionID: "main-1", Project: "my_app", Machine: "local",
		RootPath: "/workspace/my-app", RepositoryPath: "/workspace/my-app",
		WorktreeRelationship: export.WorktreeMain, GitRemote: "https://example.com/org/my-app.git",
		GitRemoteName: "origin", RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now.Add(time.Hour),
	}, "my_app"))
	require.NoError(t, fresh.UpsertSessionWithProjectIdentity(ctx, Session{
		ID: "wt-recreated-git", Project: "my_app", Machine: "local", Agent: "claude", Cwd: "/custom/pool/run-git",
	}, export.ProjectIdentityObservation{
		SessionID: "wt-recreated-git", Project: "my_app", Machine: "local",
		RootPath: "/custom/pool/run-git", RepositoryPath: "/custom/pool/run-git",
		WorktreeRelationship: export.WorktreeMain,
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           now.Add(time.Hour),
	}, "run-git"))
	require.NoError(t, fresh.UpsertSessionWithProjectIdentity(ctx, Session{
		ID: "wt-recreated-git-sub", Project: "my_app", Machine: "local", Agent: "claude", Cwd: "/custom/pool/run-git/src",
	}, export.ProjectIdentityObservation{
		SessionID: "wt-recreated-git-sub", Project: "my_app", Machine: "local",
		RootPath: "/custom/pool/run-git", RepositoryPath: "/custom/pool/run-git",
		WorktreeRelationship: export.WorktreeMain,
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           now.Add(time.Hour),
	}, "src"))

	require.NoError(t, fresh.CopySessionMetadataFrom(ctx, oldPath))

	snaps, err = fresh.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-recreated-git", "wt-recreated-git-sub"})
	require.NoError(t, err)
	for _, id := range []string{"wt-recreated-git", "wt-recreated-git-sub"} {
		assert.Equal(t, export.ProjectResolutionResolved, snaps[id].RemoteResolution, id)
		assert.Equal(t, export.ProjectIdentityKeySourceRootPath, snaps[id].KeySource, id)
		assert.Empty(t, snaps[id].NormalizedRemote, id)
		assert.Equal(t, "/custom/pool/run-git", snaps[id].RepositoryPath, id)
		assert.Equal(t, export.WorktreeMain, snaps[id].WorktreeRelationship, id)
	}

	var staleInheritedAgg int
	require.NoError(t, fresh.getReader().QueryRowContext(ctx, `
		SELECT COUNT(*) FROM project_identity_observations
		WHERE machine = 'local' AND root_path IN ('/custom/pool/run-git', '/custom/pool/run-git/src')
		  AND remote_inherited = 1`,
	).Scan(&staleInheritedAgg))
	assert.Zero(t, staleInheritedAgg, "stale inherited aggregates for recreated remote-less Git repo must be cleaned")

	var unrelatedAfter int
	require.NoError(t, fresh.getReader().QueryRowContext(ctx, `
		SELECT COUNT(*) FROM project_identity_observations
		WHERE machine = 'local' AND root_path = '/other/pool/unrelated-agg' AND remote_inherited = 1`,
	).Scan(&unrelatedAfter))
	assert.Equal(t, 1, unrelatedAfter, "unrelated sessionless inherited aggregate-only observation must survive rebuild")
}

func TestCheckoutPresentRetractsSiblingInheritedSessionsOnSamePath(t *testing.T) {
	ctx := t.Context()
	d := testDB(t)
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	_, err := d.CreateWorktreeProjectMapping(ctx, WorktreeProjectMapping{
		Machine: "local", PathPrefix: "/custom/pool", Layout: WorktreeMappingLayoutExplicit,
		Project: "my_app", Enabled: true,
	})
	require.NoError(t, err)
	require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, Session{
		ID: "main-1", Project: "my_app", Machine: "local", Agent: "claude", Cwd: "/workspace/my-app",
	}, export.ProjectIdentityObservation{
		SessionID: "main-1", Project: "my_app", Machine: "local",
		RootPath: "/workspace/my-app", RepositoryPath: "/workspace/my-app",
		WorktreeRelationship: export.WorktreeMain, GitRemote: "https://example.com/org/my-app.git",
		GitRemoteName: "origin", RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
	}, "my_app"))
	for _, id := range []string{"wt-s1", "wt-s2"} {
		require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, Session{
			ID: id, Project: "my_app", Machine: "local", Agent: "claude", Cwd: "/custom/pool/run-shared",
		}, export.ProjectIdentityObservation{
			SessionID: id, Project: "my_app", Machine: "local",
			RootPath: "/custom/pool/run-shared", RemoteResolution: export.ProjectResolutionUnknown,
			CheckoutMissing: true, ObservedAt: now.Add(time.Second),
		}, "run-shared"))
	}
	// Subdirectory session beneath /custom/pool/run-shared also borrowed the remote.
	require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, Session{
		ID: "wt-sub", Project: "my_app", Machine: "local", Agent: "claude", Cwd: "/custom/pool/run-shared/sub",
	}, export.ProjectIdentityObservation{
		SessionID: "wt-sub", Project: "my_app", Machine: "local",
		RootPath: "/custom/pool/run-shared/sub", RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutMissing: true, ObservedAt: now.Add(time.Second),
	}, "sub"))
	// Historical direct observation on the same path must not be touched.
	require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, Session{
		ID: "wt-direct", Project: "my_app", Machine: "local", Agent: "claude", Cwd: "/custom/pool/run-shared",
	}, export.ProjectIdentityObservation{
		SessionID: "wt-direct", Project: "my_app", Machine: "local",
		RootPath: "/custom/pool/run-shared", RepositoryPath: "/custom/pool/run-shared",
		WorktreeRelationship: export.WorktreeLinked, GitRemote: "https://example.com/org/my-app.git",
		GitRemoteName: "origin", RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
	}, "run-shared"))

	snaps, err := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-s1", "wt-s2", "wt-sub", "wt-direct"})
	require.NoError(t, err)
	require.Equal(t, "example.com/org/my-app", snaps["wt-s1"].NormalizedRemote)
	require.Equal(t, "example.com/org/my-app", snaps["wt-s2"].NormalizedRemote)
	require.Equal(t, "example.com/org/my-app", snaps["wt-sub"].NormalizedRemote)

	// Refresh only wt-s1 after the directory is recreated without .git.
	require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, Session{
		ID: "wt-s1", Project: "my_app", Machine: "local", Agent: "claude", Cwd: "/custom/pool/run-shared",
	}, export.ProjectIdentityObservation{
		SessionID: "wt-s1", Project: "my_app", Machine: "local",
		RootPath: "/custom/pool/run-shared", RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutPresent: true, ObservedAt: now.Add(time.Hour),
	}, "run-shared"))

	snaps, err = d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-s1", "wt-s2", "wt-sub", "wt-direct"})
	require.NoError(t, err)
	for _, id := range []string{"wt-s1", "wt-s2", "wt-sub"} {
		assert.Empty(t, snaps[id].NormalizedRemote, id)
		assert.Equal(t, export.ProjectResolutionUnknown, snaps[id].RemoteResolution, id)
	}
	assert.Equal(t, "example.com/org/my-app", snaps["wt-direct"].NormalizedRemote, "historical direct observation must remain intact")

	// Subsequent mapping reconciliation must not re-borrow for wt-s2 or wt-sub.
	_, err = d.ApplyWorktreeProjectMappings(ctx, "local")
	require.NoError(t, err)
	snaps, err = d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-s2", "wt-sub"})
	require.NoError(t, err)
	assert.Empty(t, snaps["wt-s2"].NormalizedRemote)
	assert.Empty(t, snaps["wt-sub"].NormalizedRemote)

	var staleInheritedAgg int
	require.NoError(t, d.getReader().QueryRowContext(ctx, `
		SELECT COUNT(*) FROM project_identity_observations
		WHERE machine = 'local' AND root_path IN ('/custom/pool/run-shared', '/custom/pool/run-shared/sub')
		  AND remote_inherited = 1`,
	).Scan(&staleInheritedAgg))
	assert.Zero(t, staleInheritedAgg)
}

func TestCopySessionMetadataFromRetractsRestoredOrphanedSiblingOnNonGitPresent(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	oldPath := filepath.Join(t.TempDir(), "old-orphan.db")
	oldDB, err := Open(ctx, oldPath)
	require.NoError(t, err)
	_, err = oldDB.CreateWorktreeProjectMapping(ctx, WorktreeProjectMapping{
		Machine: "local", PathPrefix: "/custom/pool", Layout: WorktreeMappingLayoutExplicit,
		Project: "my_app", Enabled: true,
	})
	require.NoError(t, err)
	require.NoError(t, oldDB.UpsertSessionWithProjectIdentity(ctx, Session{
		ID: "main-1", Project: "my_app", Machine: "local", Agent: "claude", Cwd: "/workspace/my-app",
	}, export.ProjectIdentityObservation{
		SessionID: "main-1", Project: "my_app", Machine: "local",
		RootPath: "/workspace/my-app", RepositoryPath: "/workspace/my-app",
		WorktreeRelationship: export.WorktreeMain, GitRemote: "https://example.com/org/my-app.git",
		GitRemoteName: "origin", RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
	}, "my_app"))
	for _, id := range []string{"wt-live", "wt-orphan"} {
		require.NoError(t, oldDB.UpsertSessionWithProjectIdentity(ctx, Session{
			ID: id, Project: "my_app", Machine: "local", Agent: "claude", Cwd: "/custom/pool/run-1",
		}, export.ProjectIdentityObservation{
			SessionID: id, Project: "my_app", Machine: "local",
			RootPath: "/custom/pool/run-1", RemoteResolution: export.ProjectResolutionUnknown,
			CheckoutMissing: true, ObservedAt: now.Add(time.Second),
		}, "run-1"))
	}
	require.NoError(t, oldDB.Close())

	// Full resync: wt-live is freshly synced seeing CheckoutPresent=true, while
	// wt-orphan's transcript is gone so it is restored from old_db.
	fresh := testDB(t)
	require.NoError(t, fresh.UpsertSessionWithProjectIdentity(ctx, Session{
		ID: "main-1", Project: "my_app", Machine: "local", Agent: "claude", Cwd: "/workspace/my-app",
	}, export.ProjectIdentityObservation{
		SessionID: "main-1", Project: "my_app", Machine: "local",
		RootPath: "/workspace/my-app", RepositoryPath: "/workspace/my-app",
		WorktreeRelationship: export.WorktreeMain, GitRemote: "https://example.com/org/my-app.git",
		GitRemoteName: "origin", RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now.Add(time.Hour),
	}, "my_app"))
	require.NoError(t, fresh.UpsertSessionWithProjectIdentity(ctx, Session{
		ID: "wt-live", Project: "my_app", Machine: "local", Agent: "claude", Cwd: "/custom/pool/run-1",
	}, export.ProjectIdentityObservation{
		SessionID: "wt-live", Project: "my_app", Machine: "local",
		RootPath: "/custom/pool/run-1", RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutPresent: true, ObservedAt: now.Add(time.Hour),
	}, "run-1"))
	_, err = fresh.CopyOrphanedDataFrom(ctx, oldPath)
	require.NoError(t, err)
	require.NoError(t, fresh.CopySessionMetadataFrom(ctx, oldPath))

	snaps, err := fresh.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-live", "wt-orphan"})
	require.NoError(t, err)
	assert.Empty(t, snaps["wt-live"].NormalizedRemote)
	assert.Empty(t, snaps["wt-orphan"].NormalizedRemote, "restored orphaned sibling must retract when fresh CheckoutPresent exists on same root")
	assert.Equal(t, export.ProjectResolutionUnknown, snaps["wt-orphan"].RemoteResolution)
}

func TestWorktreeMappingCRUDRepublishesMappedSessionChangeStream(t *testing.T) {
	ctx := t.Context()
	d := testDB(t)
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	created, err := d.CreateWorktreeProjectMapping(ctx, WorktreeProjectMapping{
		Machine: "remote-box", PathPrefix: "/custom/pool", Layout: WorktreeMappingLayoutExplicit,
		Project: "my_app", Enabled: true,
	})
	require.NoError(t, err)

	// Imported resolved session whose effective project (my_app) differs from
	// its stored snapshot source label (run-1), with a published change entry.
	require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, Session{
		ID: "imp-1", Project: "my_app", Machine: "remote-box", Agent: "claude", Cwd: "/custom/pool/run-1",
	}, export.ProjectIdentityObservation{
		SessionID: "imp-1", Project: "my_app", Machine: "remote-box",
		RootPath: "/custom/pool/run-1", RepositoryPath: "/workspace/my-app",
		WorktreeRelationship: export.WorktreeLinked, GitRemote: "https://example.com/org/my-app.git",
		GitRemoteName: "origin", RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
	}, "run-1"))
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		if _, execErr := tx.ExecContext(ctx, `
			INSERT INTO archive_metadata(key, value)
			VALUES ('conversation_publication_revision', '1')
			ON CONFLICT(key) DO UPDATE SET value = '1'`); execErr != nil {
			return execErr
		}
		_, execErr := tx.ExecContext(ctx, `
			INSERT INTO conversation_session_changes(session_id, revision, deleted)
			VALUES ('imp-1', 1, 0)
			ON CONFLICT(session_id) DO UPDATE SET revision = 1, deleted = 0`)
		return execErr
	}))

	var revBefore int64
	require.NoError(t, d.getReader().QueryRowContext(ctx, `
		SELECT revision FROM conversation_session_changes WHERE session_id = 'imp-1'`,
	).Scan(&revBefore))

	// Deleting the mapping changes imp-1's computed export project ref without
	// altering its stored snapshot source label, so its change-stream revision must advance.
	require.NoError(t, d.DeleteWorktreeProjectMapping(ctx, "remote-box", created.ID))

	var revAfterDelete int64
	require.NoError(t, d.getReader().QueryRowContext(ctx, `
		SELECT revision FROM conversation_session_changes WHERE session_id = 'imp-1'`,
	).Scan(&revAfterDelete))
	assert.Greater(t, revAfterDelete, revBefore, "deleting worktree mapping must publish a conversation_session_changes revision")

	var storedSnapProj string
	require.NoError(t, d.getReader().QueryRowContext(ctx, `
		SELECT project FROM session_project_identity_snapshots WHERE session_id = 'imp-1'`,
	).Scan(&storedSnapProj))
	assert.Equal(t, "run-1", storedSnapProj, "stored snapshot source label must remain untouched")

	// Re-creating the rule must also advance the change-stream revision.
	_, err = d.CreateWorktreeProjectMapping(ctx, WorktreeProjectMapping{
		Machine: "remote-box", PathPrefix: "/custom/pool", Layout: WorktreeMappingLayoutExplicit,
		Project: "my_app", Enabled: true,
	})
	require.NoError(t, err)
	var revAfterCreate int64
	require.NoError(t, d.getReader().QueryRowContext(ctx, `
		SELECT revision FROM conversation_session_changes WHERE session_id = 'imp-1'`,
	).Scan(&revAfterCreate))
	assert.Greater(t, revAfterCreate, revAfterDelete, "creating worktree mapping must publish a conversation_session_changes revision")
}

func TestAdoptMachineIdentityPrefersDirectAggregateOverNewerInheritedAggregate(t *testing.T) {
	ctx := t.Context()
	d := testDB(t)
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	root := "/home/user/.roborev/ci-worktrees/my_app/roborev-ci-5-1"
	remote := "https://example.com/org/my-app.git"
	// Older direct aggregate-only observation on old-box.
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		Project:              "my_app",
		Machine:              "old-box",
		RootPath:             root,
		RepositoryPath:       "/workspace/my-app",
		WorktreeRelationship: export.WorktreeLinked,
		GitRemote:            remote,
		GitRemoteName:        "origin",
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           now,
	}))
	// Newer inherited observation on new-box for the same (project, root, remote).
	require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, Session{
		ID: "new-main", Project: "my_app", Machine: "new-box", Agent: "claude", Cwd: "/workspace/my-app",
	}, export.ProjectIdentityObservation{
		SessionID: "new-main", Project: "my_app", Machine: "new-box",
		RootPath: "/workspace/my-app", RepositoryPath: "/workspace/my-app",
		WorktreeRelationship: export.WorktreeMain, GitRemote: remote,
		GitRemoteName: "origin", RemoteResolution: export.ProjectResolutionResolved,
		ObservedAt: now.Add(time.Minute),
	}, "my_app"))
	require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, Session{
		ID: "new-wt", Project: "my_app", Machine: "new-box", Agent: "claude", Cwd: root,
	}, export.ProjectIdentityObservation{
		SessionID: "new-wt", Project: "my_app", Machine: "new-box",
		RootPath: root, RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutMissing: true, ObservedAt: now.Add(2 * time.Minute),
	}, "my_app"))

	require.NoError(t, d.AdoptMachineIdentity(ctx, "new-box", []string{"old-box"}))

	var inherited int
	var remoteName string
	require.NoError(t, d.getReader().QueryRowContext(ctx, `
		SELECT remote_inherited, git_remote_name FROM project_identity_observations
		WHERE project = 'my_app' AND machine = 'new-box'
		  AND root_path = ? AND git_remote = ?`, root, remote,
	).Scan(&inherited, &remoteName))
	assert.Zero(t, inherited, "direct observation must win over newer inherited observation on adoption")
	assert.Equal(t, "origin", remoteName)
}

func TestCopySessionMetadataFromPresentToMissingAndMainCheckoutDescendantRecovery(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	t.Run("present-to-missing rebuild restores checkout_missing=1 over stale -1", func(t *testing.T) {
		oldPath := filepath.Join(t.TempDir(), "old.db")
		oldDB, err := Open(ctx, oldPath)
		require.NoError(t, err)
		// Historical direct aggregate in old_db provides remote evidence after rebuild.
		require.NoError(t, oldDB.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			Project: "my_app", Machine: "local",
			RootPath: "/workspace/my-app", RepositoryPath: "/workspace/my-app",
			WorktreeRelationship: export.WorktreeMain, GitRemote: "https://example.com/org/my-app.git",
			GitRemoteName: "origin", RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
		}))
		// Old snapshot recorded the directory as present without .git (checkout_missing = -1).
		require.NoError(t, oldDB.UpsertSessionWithProjectIdentity(ctx, Session{
			ID: "wt-gone", Project: "my_app", Machine: "local", Agent: "claude",
			Cwd: "/home/user/.roborev/ci-worktrees/my_app/roborev-ci-4-1",
		}, export.ProjectIdentityObservation{
			SessionID: "wt-gone", Project: "my_app", Machine: "local",
			RootPath:         "/home/user/.roborev/ci-worktrees/my_app/roborev-ci-4-1",
			RemoteResolution: export.ProjectResolutionUnknown,
			CheckoutPresent:  true, ObservedAt: now,
		}, "my_app"))
		require.NoError(t, oldDB.Close())

		// Before rebuild, the folder was deleted so fresh discovery records CheckoutMissing=true.
		fresh := testDB(t)
		require.NoError(t, fresh.UpsertSessionWithProjectIdentity(ctx, Session{
			ID: "wt-gone", Project: "my_app", Machine: "local", Agent: "claude",
			Cwd: "/home/user/.roborev/ci-worktrees/my_app/roborev-ci-4-1",
		}, export.ProjectIdentityObservation{
			SessionID: "wt-gone", Project: "my_app", Machine: "local",
			RootPath:         "/home/user/.roborev/ci-worktrees/my_app/roborev-ci-4-1",
			RemoteResolution: export.ProjectResolutionUnknown,
			CheckoutMissing:  true, ObservedAt: now.Add(time.Hour),
		}, "my_app"))

		require.NoError(t, fresh.CopySessionMetadataFrom(ctx, oldPath))

		snaps, err := fresh.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-gone"})
		require.NoError(t, err)
		assert.Equal(t, "example.com/org/my-app", snaps["wt-gone"].NormalizedRemote)
		assert.Equal(t, export.ProjectResolutionResolved, snaps["wt-gone"].RemoteResolution)
	})

	t.Run("ordinary main checkout recovered from deleted subfolder survives old unknown descendant snapshot", func(t *testing.T) {
		oldPath := filepath.Join(t.TempDir(), "old-main.db")
		oldDB, err := Open(ctx, oldPath)
		require.NoError(t, err)
		require.NoError(t, oldDB.UpsertSessionWithProjectIdentity(ctx, Session{
			ID: "sub-s1", Project: "my_app", Machine: "local", Agent: "claude",
			Cwd: "/workspace/my-app/deleted-sub",
		}, export.ProjectIdentityObservation{
			SessionID: "sub-s1", Project: "my_app", Machine: "local",
			RootPath:         "/workspace/my-app/deleted-sub",
			RemoteResolution: export.ProjectResolutionUnknown,
			ObservedAt:       now,
		}, "my_app"))
		require.NoError(t, oldDB.Close())

		fresh := testDB(t)
		require.NoError(t, fresh.UpsertSessionWithProjectIdentity(ctx, Session{
			ID: "sub-s1", Project: "my_app", Machine: "local", Agent: "claude",
			Cwd: "/workspace/my-app/deleted-sub",
		}, export.ProjectIdentityObservation{
			SessionID: "sub-s1", Project: "my_app", Machine: "local",
			RootPath: "/workspace/my-app", RepositoryPath: "/workspace/my-app",
			WorktreeRelationship: export.WorktreeMain,
			GitRemote:            "https://example.com/org/my-app.git", GitRemoteName: "origin",
			RemoteResolution: export.ProjectResolutionResolved,
			ObservedAt:       now.Add(time.Hour),
		}, "my_app"))

		require.NoError(t, fresh.CopySessionMetadataFrom(ctx, oldPath))

		snaps, err := fresh.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"sub-s1"})
		require.NoError(t, err)
		assert.Equal(t, "example.com/org/my-app", snaps["sub-s1"].NormalizedRemote)
		assert.Equal(t, export.ProjectResolutionResolved, snaps["sub-s1"].RemoteResolution)
	})
}

func TestReassigningInheritedSessionPreservesLegacyDirectAggregateEvidence(t *testing.T) {
	ctx := t.Context()
	d := testDB(t)
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	sharedRoot := "/home/user/.roborev/ci-worktrees/my_app/roborev-ci-3-1"
	remote := "https://example.com/org/my-app.git"
	// Independent legacy direct aggregate-only observation (no backing session
	// snapshot) provides my_app's sole supporting remote evidence.
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		Project:              "my_app",
		Machine:              "local",
		RootPath:             sharedRoot,
		RepositoryPath:       "/workspace/my-app",
		WorktreeRelationship: export.WorktreeLinked,
		GitRemote:            remote,
		GitRemoteName:        "origin",
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           now,
	}))
	// Deleted worktree wt-1 on the exact same root borrows the remote, and wt-2
	// on another root borrows the remote from the legacy direct aggregate too.
	require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, Session{
		ID: "wt-1", Project: "my_app", Machine: "local", Agent: "claude", Cwd: sharedRoot,
	}, export.ProjectIdentityObservation{
		SessionID: "wt-1", Project: "my_app", Machine: "local",
		RootPath: sharedRoot, RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutMissing: true, ObservedAt: now.Add(time.Second),
	}, "my_app"))
	require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, Session{
		ID: "wt-2", Project: "my_app", Machine: "local", Agent: "claude",
		Cwd: "/home/user/.roborev/ci-worktrees/my_app/roborev-ci-3-2",
	}, export.ProjectIdentityObservation{
		SessionID: "wt-2", Project: "my_app", Machine: "local",
		RootPath:         "/home/user/.roborev/ci-worktrees/my_app/roborev-ci-3-2",
		RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutMissing:  true, ObservedAt: now.Add(2 * time.Second),
	}, "my_app"))

	snaps, err := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-1", "wt-2"})
	require.NoError(t, err)
	require.Equal(t, "example.com/org/my-app", snaps["wt-1"].NormalizedRemote)
	require.Equal(t, "example.com/org/my-app", snaps["wt-2"].NormalizedRemote)

	// Reassigning wt-1 to another project must preserve my_app's independent
	// direct legacy aggregate so wt-2 remains resolved.
	_, err = d.AssignSessionProject(ctx, "wt-1", "other_app")
	require.NoError(t, err)

	var directCount int
	require.NoError(t, d.getReader().QueryRowContext(ctx, `
		SELECT COUNT(*) FROM project_identity_observations
		WHERE project = 'my_app' AND machine = 'local'
		  AND root_path = ? AND git_remote = ? AND remote_inherited = 0`,
		sharedRoot, remote,
	).Scan(&directCount))
	assert.Equal(t, 1, directCount, "independent direct legacy aggregate must survive inherited session move")

	snaps, err = d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-1", "wt-2"})
	require.NoError(t, err)
	assert.Empty(t, snaps["wt-1"].NormalizedRemote)
	assert.Equal(t, "example.com/org/my-app", snaps["wt-2"].NormalizedRemote)
}

func TestConfiguredWorktreeMappingsDigestAcrossResyncAndAdoption(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	rules := []worktree.Rule{{
		PathPrefix: "/cfg-pool",
		Layout:     worktree.LayoutExplicit,
		Project:    "my_app",
	}}
	seed := func(t *testing.T, d *DB) {
		t.Helper()
		require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, Session{
			ID: "main-1", Project: "my_app", Machine: "workstation", Agent: "claude", Cwd: "/workspace/my-app",
		}, export.ProjectIdentityObservation{
			SessionID: "main-1", Project: "my_app", Machine: "workstation",
			RootPath: "/workspace/my-app", RepositoryPath: "/workspace/my-app",
			WorktreeRelationship: export.WorktreeMain, GitRemote: "https://example.com/org/my-app.git",
			GitRemoteName: "origin", RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
		}, "my_app"))
		require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, Session{
			ID: "wt-cfg", Project: "my_app", Machine: "workstation", Agent: "claude", Cwd: "/cfg-pool/run-1",
		}, export.ProjectIdentityObservation{
			SessionID: "wt-cfg", Project: "my_app", Machine: "workstation",
			RootPath: "/cfg-pool/run-1", RemoteResolution: export.ProjectResolutionUnknown,
			CheckoutMissing: true, ObservedAt: now.Add(time.Second),
		}, "run-1"))
	}

	t.Run("removing rules after full resync still retracts inherited remote", func(t *testing.T) {
		dir := t.TempDir()
		oldPath := filepath.Join(dir, "old.db")
		oldDB, err := Open(ctx, oldPath)
		require.NoError(t, err)
		require.NoError(t, oldDB.SetSyncState(ctx, artifactLocalInstallationStateKey, "workstation"))
		seed(t, oldDB)
		require.NoError(t, oldDB.BindConfiguredWorktreeMappings(ctx, rules))
		snaps, err := oldDB.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-cfg"})
		require.NoError(t, err)
		require.Equal(t, "example.com/org/my-app", snaps["wt-cfg"].NormalizedRemote)

		// Simulate a full rebuild into a fresh archive while configured rules are active.
		newPath := filepath.Join(dir, "rebuilt.db")
		rebuilt, err := Open(ctx, newPath)
		require.NoError(t, err)
		rebuilt.UseConfiguredWorktreeMappingsFrom(oldDB)
		require.NoError(t, oldDB.Close())
		require.NoError(t, rebuilt.CopySyncStateFrom(ctx, oldPath))
		seed(t, rebuilt)
		require.NoError(t, rebuilt.CopySessionMetadataFrom(ctx, oldPath))
		require.NoError(t, rebuilt.Close())

		// Reopen without configured rules: reconciliation must retract wt-cfg.
		reopened, err := OpenWithProgress(ctx, newPath, config.ArchiveContentFull, nil, WithConfiguredWorktreeMappings(nil))
		require.NoError(t, err)
		t.Cleanup(func() { _ = reopened.Close() })
		snaps, err = reopened.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-cfg"})
		require.NoError(t, err)
		assert.Empty(t, snaps["wt-cfg"].NormalizedRemote)
		assert.Equal(t, export.ProjectResolutionUnknown, snaps["wt-cfg"].RemoteResolution)

		// A subsequent bind with unchanged empty rules must skip reconciliation.
		lookups := 0
		reopened.onUnambiguousRemoteLookup = func(string, string) { lookups++ }
		require.NoError(t, reopened.BindConfiguredWorktreeMappings(ctx, nil))
		reopened.onUnambiguousRemoteLookup = nil
		assert.Zero(t, lookups)
	})

	t.Run("ownership adoption during Open preserves unchanged configured rule inheritance", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "adopt.db")
		d, err := Open(ctx, dbPath)
		require.NoError(t, err)
		require.NoError(t, d.SetSyncState(ctx, artifactLocalInstallationStateKey, "workstation"))
		seed(t, d)
		require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, Session{
			ID: "old-hist", Project: "other_app", Machine: "old-box", Agent: "claude", Cwd: "/workspace/other",
		}, export.ProjectIdentityObservation{
			SessionID: "old-hist", Project: "other_app", Machine: "old-box",
			RootPath: "/workspace/other", RemoteResolution: export.ProjectResolutionUnknown,
			ObservedAt: now,
		}, "other_app"))
		require.NoError(t, d.BindConfiguredWorktreeMappings(ctx, rules))
		snaps, err := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-cfg"})
		require.NoError(t, err)
		require.Equal(t, "example.com/org/my-app", snaps["wt-cfg"].NormalizedRemote)
		require.NoError(t, d.Close())

		// Reopen with archive ownership adoption plus the same unchanged rules.
		// Adoption runs before BindConfiguredWorktreeMappings, so invalidating
		// the digest ensures BindConfiguredWorktreeMappings restores wt-cfg.
		reopened, err := OpenWithProgress(ctx, dbPath, config.ArchiveContentFull, nil,
			WithArchiveOwnership(func(ctx context.Context, db *DB) error {
				return db.AdoptMachineIdentity(ctx, "workstation", []string{"old-box"})
			}),
			WithConfiguredWorktreeMappings(rules),
		)
		require.NoError(t, err)
		t.Cleanup(func() { _ = reopened.Close() })

		snaps, err = reopened.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-cfg"})
		require.NoError(t, err)
		assert.Equal(t, "example.com/org/my-app", snaps["wt-cfg"].NormalizedRemote)
		assert.Equal(t, export.ProjectResolutionResolved, snaps["wt-cfg"].RemoteResolution)
	})
}

func TestWorktreeReclassificationAndManualAssignmentRepublishUnchangedProject(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	seedMappedSession := func(t *testing.T, d *DB) WorktreeProjectMapping {
		t.Helper()
		created, err := d.CreateWorktreeProjectMapping(ctx, WorktreeProjectMapping{
			Machine: "remote-box", PathPrefix: "/custom/pool", Layout: WorktreeMappingLayoutExplicit,
			Project: "my_app", Enabled: true,
		})
		require.NoError(t, err)
		require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, Session{
			ID: "imp-1", Project: "my_app", Machine: "remote-box", Agent: "claude", Cwd: "/custom/pool/run-1",
		}, export.ProjectIdentityObservation{
			SessionID: "imp-1", Project: "my_app", Machine: "remote-box",
			RootPath: "/custom/pool/run-1", RepositoryPath: "/workspace/my-app",
			WorktreeRelationship: export.WorktreeLinked, GitRemote: "https://example.com/org/my-app.git",
			GitRemoteName: "origin", RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
		}, "run-1"))
		require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
			if _, execErr := tx.ExecContext(ctx, `
				INSERT INTO archive_metadata(key, value)
				VALUES ('conversation_publication_revision', '1')
				ON CONFLICT(key) DO UPDATE SET value = '1'`); execErr != nil {
				return execErr
			}
			_, execErr := tx.ExecContext(ctx, `
				INSERT INTO conversation_session_changes(session_id, revision, deleted)
				VALUES ('imp-1', 1, 0)
				ON CONFLICT(session_id) DO UPDATE SET revision = 1, deleted = 0`)
			return execErr
		}))
		return created
	}

	readRevision := func(t *testing.T, d *DB) int64 {
		t.Helper()
		var rev int64
		require.NoError(t, d.getReader().QueryRowContext(ctx, `
			SELECT revision FROM conversation_session_changes WHERE session_id = 'imp-1'`,
		).Scan(&rev))
		return rev
	}

	t.Run("disabling mapping via reclassification republishes unchanged session project", func(t *testing.T) {
		d := testDB(t)
		created := seedMappedSession(t, d)
		revBefore := readRevision(t, d)

		draft := WorktreeReclassificationDraft{
			Machine: "remote-box", PathPrefix: "/custom/pool", Layout: WorktreeMappingLayoutExplicit,
			Project: "my_app", Enabled: false,
		}
		preview, err := d.PreviewWorktreeReclassification(ctx, draft)
		require.NoError(t, err)
		require.Zero(t, preview.UpdatedSessions)

		_, applied, err := d.ApplyWorktreeReclassification(ctx, draft, preview.MappingToken, &created.ID)
		require.NoError(t, err)
		assert.Zero(t, applied.UpdatedSessions)
		assert.Greater(t, readRevision(t, d), revBefore, "disabling rule via reclassification must advance change-stream revision")
	})

	t.Run("manual assign and clear keeping same project string republish mapped session", func(t *testing.T) {
		d := testDB(t)
		seedMappedSession(t, d)
		revInitial := readRevision(t, d)

		_, err := d.AssignSessionProject(ctx, "imp-1", "my_app")
		require.NoError(t, err)
		revAfterAssign := readRevision(t, d)
		assert.Greater(t, revAfterAssign, revInitial, "manual override disabling mapping alignment must advance revision")

		// Assigning again while already manually assigned does not change export alignment.
		_, err = d.AssignSessionProject(ctx, "imp-1", "my_app")
		require.NoError(t, err)
		assert.Equal(t, revAfterAssign, readRevision(t, d))

		_, err = d.ClearSessionProjectAssignment(ctx, "imp-1")
		require.NoError(t, err)
		revAfterClear := readRevision(t, d)
		assert.Greater(t, revAfterClear, revAfterAssign, "clearing manual override restoring mapping alignment must advance revision")
	})
}

func TestPresentParentDirectoryPreservesIndependentNestedWorktrees(t *testing.T) {
	ctx := t.Context()
	d := testDB(t)
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	remote := "https://example.com/org/my-app.git"
	require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, Session{
		ID: "main-1", Project: "my_app", Machine: "local", Agent: "claude", Cwd: "/workspace/my-app",
	}, export.ProjectIdentityObservation{
		SessionID: "main-1", Project: "my_app", Machine: "local",
		RootPath: "/workspace/my-app", RepositoryPath: "/workspace/my-app",
		WorktreeRelationship: export.WorktreeMain, GitRemote: remote,
		GitRemoteName: "origin", RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
	}, "my_app"))

	_, err := d.CreateWorktreeProjectMapping(ctx, WorktreeProjectMapping{
		Machine: "local", PathPrefix: "/custom/pool", Layout: WorktreeMappingLayoutExplicit,
		Project: "my_app", Enabled: true,
	})
	require.NoError(t, err)

	codexRoot := "/scratch/.codex/worktrees/ab12/my-app"
	codexSub := codexRoot + "/sub"
	innerClaude := codexRoot + "/.claude/worktrees/inner-wt"
	sessionlessCodex := "/scratch/.codex/worktrees/cd34/my-app"
	mappedSlot := "/custom/pool/slot-1"

	for _, tc := range []struct {
		id, root string
	}{
		{"wt-codex", codexRoot},
		{"wt-codex-sub", codexSub},
		{"wt-inner", innerClaude},
		{"wt-mapped", mappedSlot},
	} {
		require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, Session{
			ID: tc.id, Project: "my_app", Machine: "local", Agent: "claude", Cwd: tc.root,
		}, export.ProjectIdentityObservation{
			SessionID: tc.id, Project: "my_app", Machine: "local",
			RootPath: tc.root, RemoteResolution: export.ProjectResolutionUnknown,
			CheckoutMissing: true, ObservedAt: now.Add(time.Minute),
		}, "my_app"))
	}
	// Sessionless inherited aggregate beneath /scratch.
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		Project: "my_app", Machine: "local", RootPath: sessionlessCodex,
		RemoteResolution: export.ProjectResolutionUnknown, CheckoutMissing: true, ObservedAt: now.Add(time.Minute),
	}))

	// Observing plain non-Git parent /scratch and explicit prefix container /custom/pool
	// must NOT retract independently deleted worktrees beneath them.
	require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, Session{
		ID: "parent-scratch", Project: "scratch", Machine: "local", Agent: "claude", Cwd: "/scratch",
	}, export.ProjectIdentityObservation{
		SessionID: "parent-scratch", Project: "scratch", Machine: "local",
		RootPath: "/scratch", RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutPresent: true, ObservedAt: now.Add(2 * time.Minute),
	}, "scratch"))
	require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, Session{
		ID: "parent-pool", Project: "my_app", Machine: "local", Agent: "claude", Cwd: "/custom/pool",
	}, export.ProjectIdentityObservation{
		SessionID: "parent-pool", Project: "my_app", Machine: "local",
		RootPath: "/custom/pool", RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutPresent: true, ObservedAt: now.Add(2 * time.Minute),
	}, "my_app"))

	snaps, err := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-codex", "wt-codex-sub", "wt-inner", "wt-mapped"})
	require.NoError(t, err)
	assert.Equal(t, "example.com/org/my-app", snaps["wt-codex"].NormalizedRemote)
	assert.Equal(t, "example.com/org/my-app", snaps["wt-codex-sub"].NormalizedRemote)
	assert.Equal(t, "example.com/org/my-app", snaps["wt-inner"].NormalizedRemote)
	assert.Equal(t, "example.com/org/my-app", snaps["wt-mapped"].NormalizedRemote)

	var aggCount int
	require.NoError(t, d.getReader().QueryRowContext(ctx, `
		SELECT COUNT(*) FROM project_identity_observations
		WHERE machine = 'local' AND root_path = ? AND remote_inherited = 1`,
		sessionlessCodex,
	).Scan(&aggCount))
	assert.Equal(t, 1, aggCount, "sessionless inherited aggregate for nested worktree must survive parent non-Git observation")

	// Recreating codexRoot itself as non-Git retracts codexRoot and its ordinary
	// subdir codexSub, while preserving the independent inner .claude/worktrees/inner-wt.
	require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, Session{
		ID: "wt-codex-recreated", Project: "my_app", Machine: "local", Agent: "claude", Cwd: codexRoot,
	}, export.ProjectIdentityObservation{
		SessionID: "wt-codex-recreated", Project: "my_app", Machine: "local",
		RootPath: codexRoot, RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutPresent: true, ObservedAt: now.Add(3 * time.Minute),
	}, "my_app"))

	snaps, err = d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-codex", "wt-codex-sub", "wt-inner"})
	require.NoError(t, err)
	assert.Empty(t, snaps["wt-codex"].NormalizedRemote)
	assert.Empty(t, snaps["wt-codex-sub"].NormalizedRemote)
	assert.Equal(t, "example.com/org/my-app", snaps["wt-inner"].NormalizedRemote, "independent nested worktree inside recreated checkout must survive")
}

func TestStaleMissingObservationDoesNotOverwriteNewerCheckoutPresence(t *testing.T) {
	ctx := t.Context()
	d := testDB(t)
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	codexRoot := "/home/user/.codex/worktrees/ab12/my-app"
	codexSub1 := codexRoot + "/sub1"
	codexSub2 := codexRoot + "/sub2"
	remote := "https://example.com/org/my-app.git"

	require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, Session{
		ID: "main-1", Project: "my_app", Machine: "local", Agent: "claude", Cwd: "/workspace/my-app",
	}, export.ProjectIdentityObservation{
		SessionID: "main-1", Project: "my_app", Machine: "local",
		RootPath: "/workspace/my-app", RepositoryPath: "/workspace/my-app",
		WorktreeRelationship: export.WorktreeMain, GitRemote: remote,
		GitRemoteName: "origin", RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
	}, "my_app"))

	// Initial missing observation at t1 inherits remote, then newer presence at t2 retracts it.
	t1 := now.Add(10 * time.Minute)
	t2 := now.Add(20 * time.Minute)
	require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, Session{
		ID: "sub-existing", Project: "my_app", Machine: "local", Agent: "claude", Cwd: codexSub1,
	}, export.ProjectIdentityObservation{
		SessionID: "sub-existing", Project: "my_app", Machine: "local",
		RootPath: codexSub1, RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutMissing: true, ObservedAt: t1,
	}, "my_app"))
	require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, Session{
		ID: "root-present", Project: "my_app", Machine: "local", Agent: "claude", Cwd: codexRoot,
	}, export.ProjectIdentityObservation{
		SessionID: "root-present", Project: "my_app", Machine: "local",
		RootPath: codexRoot, RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutPresent: true, ObservedAt: t2,
	}, "my_app"))

	// A delayed batch with cached missing observations older than t2 must not
	// overwrite checkout_missing = -1 or re-inherit the remote during deferred reconciliation.
	_, err := d.WriteSessionBatchContext(ctx, []SessionBatchWrite{
		{
			Session: Session{ID: "sub-existing", Project: "my_app", Machine: "local", Agent: "claude", Cwd: codexSub1},
			IdentityObservation: export.ProjectIdentityObservation{
				SessionID: "sub-existing", Project: "my_app", Machine: "local",
				RootPath: codexSub1, RemoteResolution: export.ProjectResolutionUnknown,
				CheckoutMissing: true, ObservedAt: t1.Add(time.Minute),
			},
		},
		{
			Session: Session{ID: "sub-new", Project: "my_app", Machine: "local", Agent: "claude", Cwd: codexSub2},
			IdentityObservation: export.ProjectIdentityObservation{
				SessionID: "sub-new", Project: "my_app", Machine: "local",
				RootPath: codexSub2, RemoteResolution: export.ProjectResolutionUnknown,
				CheckoutMissing: true, ObservedAt: t1.Add(time.Minute),
			},
		},
	})
	require.NoError(t, err)

	snaps, err := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"sub-existing", "sub-new"})
	require.NoError(t, err)
	assert.Empty(t, snaps["sub-existing"].NormalizedRemote, "stale missing batch must not re-inherit remote")
	assert.Equal(t, export.ProjectResolutionUnknown, snaps["sub-existing"].RemoteResolution)
	assert.Empty(t, snaps["sub-new"].NormalizedRemote, "new session with stale missing timestamp must not inherit over newer root presence")
	assert.Equal(t, export.ProjectResolutionUnknown, snaps["sub-new"].RemoteResolution)

	// A genuinely newer missing observation (t3 > t2) after the directory is deleted again
	// is allowed to update checkout_missing = 1 and inherit.
	t3 := now.Add(30 * time.Minute)
	require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, Session{
		ID: "sub-existing", Project: "my_app", Machine: "local", Agent: "claude", Cwd: codexSub1,
	}, export.ProjectIdentityObservation{
		SessionID: "sub-existing", Project: "my_app", Machine: "local",
		RootPath: codexSub1, RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutMissing: true, ObservedAt: t3,
	}, "my_app"))

	snaps, err = d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"sub-existing"})
	require.NoError(t, err)
	assert.Equal(t, "example.com/org/my-app", snaps["sub-existing"].NormalizedRemote)
	assert.Equal(t, export.ProjectResolutionResolved, snaps["sub-existing"].RemoteResolution)
}

func TestCopySessionMetadataFromRestoresNewerMissingTimestampAndCheckoutBoundary(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	t.Run("rebuilt missing snapshot restores newer timestamp over intervening presence", func(t *testing.T) {
		dir := t.TempDir()
		oldPath := filepath.Join(dir, "old.db")
		oldDB, err := Open(ctx, oldPath)
		require.NoError(t, err)

		codexRoot := "/home/user/.codex/worktrees/ab12/my-app"
		remote := "https://example.com/org/my-app.git"
		t1 := now
		t2 := now.Add(time.Hour)
		t3 := now.Add(2 * time.Hour)

		require.NoError(t, oldDB.UpsertSessionWithProjectIdentity(ctx, Session{
			ID: "main-1", Project: "my_app", Machine: "local", Agent: "claude", Cwd: "/workspace/my-app",
		}, export.ProjectIdentityObservation{
			SessionID: "main-1", Project: "my_app", Machine: "local",
			RootPath: "/workspace/my-app", RepositoryPath: "/workspace/my-app",
			WorktreeRelationship: export.WorktreeMain, GitRemote: remote,
			GitRemoteName: "origin", RemoteResolution: export.ProjectResolutionResolved, ObservedAt: t1,
		}, "my_app"))
		// Older missing snapshot s1 at t1, followed by intervening presence s2 at t2.
		require.NoError(t, oldDB.UpsertSessionWithProjectIdentity(ctx, Session{
			ID: "s1", Project: "my_app", Machine: "local", Agent: "claude", Cwd: codexRoot,
		}, export.ProjectIdentityObservation{
			SessionID: "s1", Project: "my_app", Machine: "local",
			RootPath: codexRoot, RemoteResolution: export.ProjectResolutionUnknown,
			CheckoutMissing: true, ObservedAt: t1,
		}, "my_app"))
		require.NoError(t, oldDB.UpsertSessionWithProjectIdentity(ctx, Session{
			ID: "s2", Project: "my_app", Machine: "local", Agent: "claude", Cwd: codexRoot,
		}, export.ProjectIdentityObservation{
			SessionID: "s2", Project: "my_app", Machine: "local",
			RootPath: codexRoot, RemoteResolution: export.ProjectResolutionUnknown,
			CheckoutPresent: true, ObservedAt: t2,
		}, "my_app"))
		// Keep s1's old row with checkout_missing = 1 at t1 to simulate an earlier missing record.
		require.NoError(t, oldDB.Update(ctx, func(tx *sql.Tx) error {
			_, execErr := tx.ExecContext(ctx, `
				UPDATE session_project_identity_snapshots
				SET checkout_missing = 1, observed_at = ?
				WHERE session_id = 's1'`, t1.UTC().Format(time.RFC3339Nano))
			return execErr
		}))
		require.NoError(t, oldDB.Close())

		// Full rebuild re-observes s1 as missing at t3 > t2 after the folder disappeared again.
		fresh := testDB(t)
		require.NoError(t, fresh.UpsertSessionWithProjectIdentity(ctx, Session{
			ID: "s1", Project: "my_app", Machine: "local", Agent: "claude", Cwd: codexRoot,
		}, export.ProjectIdentityObservation{
			SessionID: "s1", Project: "my_app", Machine: "local",
			RootPath: codexRoot, RemoteResolution: export.ProjectResolutionUnknown,
			CheckoutMissing: true, ObservedAt: t3,
		}, "my_app"))

		_, err = fresh.CopyOrphanedDataFrom(ctx, oldPath)
		require.NoError(t, err)
		require.NoError(t, fresh.CopySessionMetadataFrom(ctx, oldPath))

		snaps, err := fresh.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"s1"})
		require.NoError(t, err)
		assert.Equal(t, "example.com/org/my-app", snaps["s1"].NormalizedRemote, "newer confirmed-missing timestamp t3 must beat intervening presence t2")
		assert.Equal(t, export.ProjectResolutionResolved, snaps["s1"].RemoteResolution)
	})

	t.Run("explicit mapping rebuild persists checkout boundary to retract orphaned root sibling", func(t *testing.T) {
		dir := t.TempDir()
		oldPath := filepath.Join(dir, "old-boundary.db")
		oldDB, err := Open(ctx, oldPath)
		require.NoError(t, err)

		remote := "https://example.com/org/my-app.git"
		_, err = oldDB.CreateWorktreeProjectMapping(ctx, WorktreeProjectMapping{
			Machine: "local", PathPrefix: "/custom/pool", Layout: WorktreeMappingLayoutExplicit,
			Project: "my_app", Enabled: true,
		})
		require.NoError(t, err)
		require.NoError(t, oldDB.UpsertSessionWithProjectIdentity(ctx, Session{
			ID: "main-1", Project: "my_app", Machine: "local", Agent: "claude", Cwd: "/workspace/my-app",
		}, export.ProjectIdentityObservation{
			SessionID: "main-1", Project: "my_app", Machine: "local",
			RootPath: "/workspace/my-app", RepositoryPath: "/workspace/my-app",
			WorktreeRelationship: export.WorktreeMain, GitRemote: remote,
			GitRemoteName: "origin", RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
		}, "my_app"))
		for _, tc := range []struct {
			id, cwd string
		}{
			{"wt-orphan-root", "/custom/pool/wt1"},
			{"wt-live-sub", "/custom/pool/wt1/sub"},
			{"wt-other-slot", "/custom/pool/wt2"},
		} {
			require.NoError(t, oldDB.UpsertSessionWithProjectIdentity(ctx, Session{
				ID: tc.id, Project: "my_app", Machine: "local", Agent: "claude", Cwd: tc.cwd,
			}, export.ProjectIdentityObservation{
				SessionID: tc.id, Project: "my_app", Machine: "local",
				RootPath: tc.cwd, RemoteResolution: export.ProjectResolutionUnknown,
				CheckoutMissing: true, ObservedAt: now.Add(time.Minute),
			}, "my_app"))
		}
		require.NoError(t, oldDB.Close())

		// Rebuild sees wt-live-sub with surviving non-Git parent /custom/pool/wt1,
		// while wt-orphan-root and wt-other-slot arrive via orphan copy.
		fresh := testDB(t)
		require.NoError(t, fresh.CopyWorktreeProjectMappingsFrom(ctx, oldPath))
		require.NoError(t, fresh.UpsertSessionWithProjectIdentity(ctx, Session{
			ID: "wt-live-sub", Project: "my_app", Machine: "local", Agent: "claude", Cwd: "/custom/pool/wt1/sub",
		}, export.ProjectIdentityObservation{
			SessionID: "wt-live-sub", Project: "my_app", Machine: "local",
			RootPath: "/custom/pool/wt1/sub", RemoteResolution: export.ProjectResolutionUnknown,
			CheckoutPresent: true, CheckoutBoundaryPath: "/custom/pool/wt1",
			ObservedAt: now.Add(time.Hour),
		}, "my_app"))

		_, err = fresh.CopyOrphanedDataFrom(ctx, oldPath)
		require.NoError(t, err)
		require.NoError(t, fresh.CopySessionMetadataFrom(ctx, oldPath))

		snaps, err := fresh.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-live-sub", "wt-orphan-root", "wt-other-slot"})
		require.NoError(t, err)
		assert.Empty(t, snaps["wt-live-sub"].NormalizedRemote)
		assert.Empty(t, snaps["wt-orphan-root"].NormalizedRemote, "orphaned root sibling must retract via persisted checkout_boundary_path")
		assert.Equal(t, export.ProjectResolutionUnknown, snaps["wt-orphan-root"].RemoteResolution)
		assert.Equal(t, "example.com/org/my-app", snaps["wt-other-slot"].NormalizedRemote, "independent sibling slot under explicit prefix must survive")
	})
}
