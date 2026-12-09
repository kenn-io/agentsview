package db

import (
	"context"
	"crypto/sha256"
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

	"go.kenn.io/agentsview/internal/export"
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

func TestExportReadTimeFallbackForDeletedWorktrees(t *testing.T) {
	d := testSessionExportDB(t)
	ctx := t.Context()
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	seed := func(id, cwd string, obs export.ProjectIdentityObservation) {
		insertSession(t, d, id, "app", func(s *Session) {
			s.Agent = "claude"
			s.Machine = "local"
			s.Cwd = cwd
			s.StartedAt = Ptr("2026-07-28T10:00:00Z")
			s.EndedAt = Ptr("2026-07-28T10:05:00Z")
		})
		seedMessage(t, d, id, 0, "user", "2026-07-28T10:00:00Z", "")
		seedMessage(t, d, id, 1, "assistant", "2026-07-28T10:05:00Z", "opus")
		obs.SessionID = id
		obs.Project = "app"
		obs.Machine = "local"
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, obs))
	}

	// Surviving main checkout establishes the sole Git remote for (app, local).
	seed("main-1", "/work/app", export.ProjectIdentityObservation{
		RootPath:             "/work/app",
		RepositoryPath:       "/work/app",
		WorktreeRelationship: export.WorktreeMain,
		GitRemote:            "https://example.com/acme/app.git",
		GitRemoteName:        "origin",
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           now,
	})
	// Deleted opaque worktree (.codex/worktrees).
	seed("wt-codex", "/users/dev/.codex/worktrees/a1b2/app", export.ProjectIdentityObservation{
		RootPath:         "/users/dev/.codex/worktrees/a1b2/app",
		RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutMissing:  true,
		ObservedAt:       now,
	})
	// Deleted nested worktree (.claude/worktrees) with pre-upgrade default non_git_present = 0.
	seed("wt-claude", "/work/app/.claude/worktrees/gone", export.ProjectIdentityObservation{
		RootPath:         "/work/app/.claude/worktrees/gone",
		RemoteResolution: export.ProjectResolutionUnknown,
		ObservedAt:       now,
	})
	// Deleted plain directory outside any recognized worktree layout.
	seed("plain-gone", "/work/scratch-dir", export.ProjectIdentityObservation{
		RootPath:         "/work/scratch-dir",
		RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutMissing:  true,
		ObservedAt:       now,
	})
	// Deleted bare roborev CI barrier.
	seed("rb-barrier", "/users/dev/.roborev/ci-worktrees/roborev-ci-99-123456", export.ProjectIdentityObservation{
		RootPath:         "/users/dev/.roborev/ci-worktrees/roborev-ci-99-123456",
		RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutMissing:  true,
		ObservedAt:       now,
	})

	// Stored snapshots stay immutable in SQLite.
	snaps, err := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-codex", "wt-claude"})
	require.NoError(t, err)
	assert.Equal(t, export.ProjectResolutionUnknown, snaps["wt-codex"].RemoteResolution)
	assert.Empty(t, snaps["wt-codex"].GitRemote)
	assert.Equal(t, export.ProjectResolutionUnknown, snaps["wt-claude"].RemoteResolution)
	assert.Empty(t, snaps["wt-claude"].GitRemote)

	exported, err := d.ExportSessionSummaries(ctx, SessionExportOptions{Limit: 20})
	require.NoError(t, err)
	byID := make(map[string]SessionSummaryRow, len(exported.Rows))
	for _, row := range exported.Rows {
		byID[row.ID] = row
	}
	for _, id := range []string{"main-1", "wt-codex", "wt-claude"} {
		require.NotNil(t, byID[id].ProjectReference.Identity, "session %s", id)
		assert.Equal(t, export.ProjectResolutionResolved, byID[id].ProjectReference.Resolution, "session %s", id)
		assert.Equal(t, "example.com/acme/app", byID[id].ProjectReference.Identity.NormalizedRemote, "session %s", id)
	}
	assert.Equal(t, export.WorktreeLinked, byID["wt-codex"].ProjectReference.Worktree.Relationship)
	assert.Equal(t, export.ProjectResolutionUnknown, byID["plain-gone"].ProjectReference.Resolution)
	assert.Nil(t, byID["plain-gone"].ProjectReference.Identity)
	assert.Equal(t, export.ProjectResolutionUnknown, byID["rb-barrier"].ProjectReference.Resolution)
	assert.Nil(t, byID["rb-barrier"].ProjectReference.Identity)

	// Reporting export folds deleted worktree sessions into app's resolved group.
	day, err := d.ExportReportingDay(ctx, ReportingExportOptions{
		Date:          time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC),
		Now:           time.Date(2026, 7, 29, 12, 0, 0, 0, time.UTC),
		SchemaVersion: export.ReportingJointSchemaVersion,
	})
	require.NoError(t, err)
	hour10 := day.Hours[10]
	require.NotNil(t, hour10.Joint)
	var resolvedMinutes, unknownMinutes float64
	for _, row := range hour10.Activity.ByProject {
		entry := hour10.Joint.Projects[row.ProjectKey]
		switch entry.Resolution {
		case export.ProjectResolutionResolved:
			require.NotNil(t, entry.Identity)
			assert.Equal(t, "example.com/acme/app", entry.Identity.NormalizedRemote)
			resolvedMinutes += row.AgentMinutes
		case export.ProjectResolutionUnknown:
			unknownMinutes += row.AgentMinutes
		case export.ProjectResolutionAmbiguous:
			require.Failf(t, "unexpected ambiguous reporting group", "project key %s", row.ProjectKey)
		}
	}
	assert.InDelta(t, 15, resolvedMinutes, 0.01, "main-1, wt-codex, and wt-claude should share the resolved project group")
	assert.InDelta(t, 10, unknownMinutes, 0.01, "plain-gone and rb-barrier should stay unknown")

	// Live remote rename on main-1 immediately reflects in deleted worktrees without rewriting them.
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:            "main-1",
		Project:              "app",
		Machine:              "local",
		RootPath:             "/work/app",
		RepositoryPath:       "/work/app",
		WorktreeRelationship: export.WorktreeMain,
		GitRemote:            "https://example.com/acme/app-renamed.git",
		GitRemoteName:        "origin",
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           now.Add(time.Hour),
	}))
	renamedExport, err := d.ExportSessionSummaries(ctx, SessionExportOptions{Limit: 20})
	require.NoError(t, err)
	for _, row := range renamedExport.Rows {
		if row.ID == "wt-codex" || row.ID == "wt-claude" {
			require.NotNil(t, row.ProjectReference.Identity, "session %s", row.ID)
			assert.Equal(t, "example.com/acme/app-renamed", row.ProjectReference.Identity.NormalizedRemote, "session %s", row.ID)
		}
	}
}

func TestExportReadTimeFallbackBlockedByConflictsAndNonGitPresence(t *testing.T) {
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	t.Run("conflicting remotes block fallback", func(t *testing.T) {
		d := testSessionExportDB(t)
		ctx := t.Context()
		for _, tc := range []struct{ id, root, remote string }{
			{"m1", "/work/app-a", "https://example.com/acme/app-a.git"},
			{"m2", "/work/app-b", "https://example.com/acme/app-b.git"},
		} {
			insertSession(t, d, tc.id, "app", func(s *Session) { s.Machine, s.Cwd = "local", tc.root })
			require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
				SessionID: tc.id, Project: "app", Machine: "local",
				RootPath: tc.root, RepositoryPath: tc.root, WorktreeRelationship: export.WorktreeMain,
				GitRemote: tc.remote, GitRemoteName: "origin",
				RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
			}))
		}
		insertSession(t, d, "wt-gone", "app", func(s *Session) { s.Machine, s.Cwd = "local", "/users/dev/.codex/worktrees/ab/app" })
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: "wt-gone", Project: "app", Machine: "local",
			RootPath: "/users/dev/.codex/worktrees/ab/app", RemoteResolution: export.ProjectResolutionUnknown,
			CheckoutMissing: true, ObservedAt: now,
		}))

		exported, err := d.ExportSessionSummaries(ctx, SessionExportOptions{Limit: 10})
		require.NoError(t, err)
		for _, row := range exported.Rows {
			if row.ID == "wt-gone" {
				assert.Equal(t, export.ProjectResolutionUnknown, row.ProjectReference.Resolution)
				assert.Nil(t, row.ProjectReference.Identity)
			}
		}
	})

	t.Run("remote-less git repo blocks fallback", func(t *testing.T) {
		d := testSessionExportDB(t)
		ctx := t.Context()
		insertSession(t, d, "m-remote", "app", func(s *Session) { s.Machine, s.Cwd = "local", "/work/app-remote" })
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: "m-remote", Project: "app", Machine: "local",
			RootPath: "/work/app-remote", RepositoryPath: "/work/app-remote", WorktreeRelationship: export.WorktreeMain,
			GitRemote: "https://example.com/acme/app.git", GitRemoteName: "origin",
			RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
		}))
		insertSession(t, d, "m-local-only", "app", func(s *Session) { s.Machine, s.Cwd = "local", "/work/app-local" })
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: "m-local-only", Project: "app", Machine: "local",
			RootPath: "/work/app-local", RepositoryPath: "/work/app-local", WorktreeRelationship: export.WorktreeMain,
			RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
		}))
		insertSession(t, d, "wt-gone", "app", func(s *Session) { s.Machine, s.Cwd = "local", "/users/dev/.codex/worktrees/ab/app" })
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: "wt-gone", Project: "app", Machine: "local",
			RootPath: "/users/dev/.codex/worktrees/ab/app", RemoteResolution: export.ProjectResolutionUnknown,
			CheckoutMissing: true, ObservedAt: now,
		}))

		exported, err := d.ExportSessionSummaries(ctx, SessionExportOptions{Limit: 10})
		require.NoError(t, err)
		for _, row := range exported.Rows {
			if row.ID == "wt-gone" {
				assert.Equal(t, export.ProjectResolutionUnknown, row.ProjectReference.Resolution)
				assert.Nil(t, row.ProjectReference.Identity)
			}
		}
	})

	t.Run("ambiguous repo blocks fallback", func(t *testing.T) {
		d := testSessionExportDB(t)
		ctx := t.Context()
		insertSession(t, d, "m-remote", "app", func(s *Session) { s.Machine, s.Cwd = "local", "/work/app-remote" })
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: "m-remote", Project: "app", Machine: "local",
			RootPath: "/work/app-remote", RepositoryPath: "/work/app-remote", WorktreeRelationship: export.WorktreeMain,
			GitRemote: "https://example.com/acme/app.git", GitRemoteName: "origin",
			RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
		}))
		insertSession(t, d, "m-ambig", "app", func(s *Session) { s.Machine, s.Cwd = "local", "/work/app-ambig" })
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: "m-ambig", Project: "app", Machine: "local",
			RootPath: "/work/app-ambig", RepositoryPath: "/work/app-ambig", WorktreeRelationship: export.WorktreeMain,
			RemoteResolution: export.ProjectResolutionAmbiguous, RemoteCandidateCount: 2, ObservedAt: now,
		}))
		insertSession(t, d, "wt-gone", "app", func(s *Session) { s.Machine, s.Cwd = "local", "/users/dev/.codex/worktrees/ab/app" })
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: "wt-gone", Project: "app", Machine: "local",
			RootPath: "/users/dev/.codex/worktrees/ab/app", RemoteResolution: export.ProjectResolutionUnknown,
			CheckoutMissing: true, ObservedAt: now,
		}))

		exported, err := d.ExportSessionSummaries(ctx, SessionExportOptions{Limit: 10})
		require.NoError(t, err)
		for _, row := range exported.Rows {
			if row.ID == "wt-gone" {
				assert.Equal(t, export.ProjectResolutionUnknown, row.ProjectReference.Resolution)
				assert.Nil(t, row.ProjectReference.Identity)
			}
		}
	})

	t.Run("non_git_present blocks exact checkout siblings, spares nested worktrees, and clears on re-deletion", func(t *testing.T) {
		d := testSessionExportDB(t)
		ctx := t.Context()
		insertSession(t, d, "main-1", "app", func(s *Session) { s.Machine, s.Cwd = "local", "/work/app" })
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: "main-1", Project: "app", Machine: "local",
			RootPath: "/work/app", RepositoryPath: "/work/app", WorktreeRelationship: export.WorktreeMain,
			GitRemote: "https://example.com/acme/app.git", GitRemoteName: "origin",
			RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
		}))
		wtRoot := "/work/app/.claude/worktrees/wt1"
		insertSession(t, d, "s-missing", "app", func(s *Session) { s.Machine, s.Cwd = "local", wtRoot })
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: "s-missing", Project: "app", Machine: "local",
			RootPath: wtRoot, RemoteResolution: export.ProjectResolutionUnknown,
			CheckoutMissing: true, ObservedAt: now,
		}))
		// A newer non-Git observation on a subdir of wt1 blocks both itself and s-missing.
		wtSub := wtRoot + "/sub"
		insertSession(t, d, "s-nongit", "app", func(s *Session) { s.Machine, s.Cwd = "local", wtSub })
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: "s-nongit", Project: "app", Machine: "local",
			RootPath: wtSub, RemoteResolution: export.ProjectResolutionUnknown,
			NonGitPresent: true, ObservedAt: now.Add(time.Minute),
		}))
		// An independent nested worktree inside wt1 is not blocked by wt1's non-Git state.
		nestedWT := wtRoot + "/.worktrees/inner"
		insertSession(t, d, "s-nested", "app", func(s *Session) { s.Machine, s.Cwd = "local", nestedWT })
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: "s-nested", Project: "app", Machine: "local",
			RootPath: nestedWT, RemoteResolution: export.ProjectResolutionUnknown,
			CheckoutMissing: true, ObservedAt: now,
		}))

		checkResolutions := func() map[string]export.ProjectResolution {
			res, err := d.ExportSessionSummaries(ctx, SessionExportOptions{Limit: 10})
			require.NoError(t, err)
			out := make(map[string]export.ProjectResolution, len(res.Rows))
			for _, row := range res.Rows {
				out[row.ID] = row.ProjectReference.Resolution
			}
			return out
		}
		got := checkResolutions()
		assert.Equal(t, export.ProjectResolutionUnknown, got["s-missing"])
		assert.Equal(t, export.ProjectResolutionUnknown, got["s-nongit"])
		assert.Equal(t, export.ProjectResolutionResolved, got["s-nested"])

		// Re-deleting s-nongit at a newer timestamp clears non_git_present and unblocks both.
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: "s-nongit", Project: "app", Machine: "local",
			RootPath: wtSub, RemoteResolution: export.ProjectResolutionUnknown,
			CheckoutMissing: true, ObservedAt: now.Add(2 * time.Minute),
		}))
		got = checkResolutions()
		assert.Equal(t, export.ProjectResolutionResolved, got["s-missing"])
		assert.Equal(t, export.ProjectResolutionResolved, got["s-nongit"])
		assert.Equal(t, export.ProjectResolutionResolved, got["s-nested"])
	})
}

func TestExportReadTimeFallbackAndLabelAlignmentWithMappingsAndOverrides(t *testing.T) {
	d := testSessionExportDB(t)
	ctx := t.Context()
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	// Main checkout for app.
	insertSession(t, d, "app-main", "app", func(s *Session) { s.Machine, s.Cwd = "local", "/work/app" })
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID: "app-main", Project: "app", Machine: "local",
		RootPath: "/work/app", RepositoryPath: "/work/app", WorktreeRelationship: export.WorktreeMain,
		GitRemote: "https://example.com/acme/app.git", GitRemoteName: "origin",
		RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
	}))

	// Custom pool session (deleted) and a live resolved session whose snapshot kept its original leaf label.
	insertSession(t, d, "pool-gone", "slot-gone", func(s *Session) {
		s.Machine, s.Cwd = "local", "/pool/app/slot-gone"
	})
	seedMessage(t, d, "pool-gone", 0, "user", "2026-07-28T10:00:00Z", "")
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID: "pool-gone", Project: "slot-gone", Machine: "local",
		RootPath: "/pool/app/slot-gone", RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutMissing: true, ObservedAt: now,
	}))

	insertSession(t, d, "pool-live", "slot-live", func(s *Session) {
		s.Machine, s.Cwd = "local", "/pool/app/slot-live"
	})
	seedMessage(t, d, "pool-live", 0, "user", "2026-07-28T10:01:00Z", "")
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID: "pool-live", Project: "slot-live", Machine: "local",
		RootPath: "/pool/app/slot-live", RepositoryPath: "/work/app", WorktreeRelationship: export.WorktreeLinked,
		GitRemote: "https://example.com/acme/app.git", GitRemoteName: "origin",
		RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
	}))

	// Create and apply a dynamic custom mapping for /pool/{repo}/*.
	mapping, err := d.CreateWorktreeProjectMapping(ctx, WorktreeProjectMapping{
		Machine: "local", PathPrefix: "/pool", Layout: WorktreeMappingLayoutPattern, Pattern: "{repo}/*", Enabled: true,
	})
	require.NoError(t, err)
	applied, err := d.ApplyWorktreeProjectMappings(ctx, "local")
	require.NoError(t, err)
	assert.Equal(t, 2, applied.UpdatedSessions)

	exported, err := d.ExportSessionSummaries(ctx, SessionExportOptions{Limit: 10})
	require.NoError(t, err)
	byID := make(map[string]SessionSummaryRow, len(exported.Rows))
	for _, row := range exported.Rows {
		byID[row.ID] = row
	}
	appKey := byID["app-main"].ProjectReference.ProjectKey
	require.NotEmpty(t, appKey)
	require.NotNil(t, byID["pool-gone"].ProjectReference.Identity)
	assert.Equal(t, "example.com/acme/app", byID["pool-gone"].ProjectReference.Identity.NormalizedRemote)
	assert.Equal(t, appKey, byID["pool-gone"].ProjectReference.ProjectKey)
	assert.Equal(t, appKey, byID["pool-live"].ProjectReference.ProjectKey, "mapped resolved session should align export label to app")

	// Stored snapshot retains original source label.
	snaps, err := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"pool-live"})
	require.NoError(t, err)
	assert.Equal(t, "slot-live", snaps["pool-live"].Project)

	// Deleting the mapping immediately drops fallback on pool-gone without mutating snapshots.
	require.NoError(t, d.DeleteWorktreeProjectMapping(ctx, "local", mapping.ID))
	afterDelete, err := d.ExportSessionSummaries(ctx, SessionExportOptions{Limit: 10})
	require.NoError(t, err)
	for _, row := range afterDelete.Rows {
		if row.ID == "pool-gone" {
			assert.Equal(t, export.ProjectResolutionUnknown, row.ProjectReference.Resolution)
		}
		if row.ID == "pool-live" {
			assert.NotEqual(t, appKey, row.ProjectReference.ProjectKey, "deleting mapping restores original snapshot label key")
		}
	}

	// Manual project override never borrows the manually-assigned project's remote.
	insertSession(t, d, "manual-wt", "alpha", func(s *Session) {
		s.Machine, s.Cwd = "local", "/work/alpha/.claude/worktrees/gone"
	})
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID: "manual-wt", Project: "alpha", Machine: "local",
		RootPath: "/work/alpha/.claude/worktrees/gone", RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutMissing: true, ObservedAt: now,
	}))
	_, err = d.AssignSessionProject(ctx, "manual-wt", "app")
	require.NoError(t, err)

	afterManual, err := d.ExportSessionSummaries(ctx, SessionExportOptions{Limit: 20})
	require.NoError(t, err)
	for _, row := range afterManual.Rows {
		if row.ID == "manual-wt" {
			assert.Equal(t, export.ProjectResolutionUnknown, row.ProjectReference.Resolution)
			assert.Nil(t, row.ProjectReference.Identity)
		}
	}
	_, err = d.ClearSessionProjectAssignment(ctx, "manual-wt")
	require.NoError(t, err)
}

func TestUpgradeExportSchemaAndCopySessionMetadataNonGitPresent(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()

	// Pre-upgrade DB missing non_git_present upgrades cleanly in place.
	legacyPath := filepath.Join(dir, "legacy.db")
	legacyDB := testDBAtPath(t, legacyPath, "legacy")
	_, err := legacyDB.getWriter().ExecContext(ctx, `ALTER TABLE session_project_identity_snapshots DROP COLUMN non_git_present`)
	require.NoError(t, err)
	require.NoError(t, legacyDB.Close())

	err = UpgradeExportSchemaInPlace(ctx, legacyPath, &SchemaUpgradeRequiredError{
		Table: "session_project_identity_snapshots", Column: "non_git_present",
	})
	require.NoError(t, err)
	upgraded := testDBAtPath(t, legacyPath, "upgraded")
	t.Cleanup(func() { _ = upgraded.Close() })
	var hasCol int
	require.NoError(t, upgraded.getReader().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM pragma_table_info('session_project_identity_snapshots') WHERE name = 'non_git_present'`,
	).Scan(&hasCol))
	assert.Equal(t, 1, hasCol)

	// CopySessionMetadataFrom preserves fresh non_git_present transitions on the same unknown checkout.
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	oldPath := filepath.Join(dir, "old.db")
	oldDB := testDBAtPath(t, oldPath, "old")
	wtPath := "/work/app/.claude/worktrees/wt1"
	insertSession(t, oldDB, "s1", "app", func(s *Session) { s.Machine, s.Cwd = "local", wtPath })
	require.NoError(t, oldDB.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID: "s1", Project: "app", Machine: "local", RootPath: wtPath,
		RemoteResolution: export.ProjectResolutionUnknown, CheckoutMissing: true, ObservedAt: now,
	}))
	require.NoError(t, oldDB.Close())

	rebuilt := testDB(t)
	insertSession(t, rebuilt, "s1", "app", func(s *Session) { s.Machine, s.Cwd = "local", wtPath })
	require.NoError(t, rebuilt.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID: "s1", Project: "app", Machine: "local", RootPath: wtPath,
		RemoteResolution: export.ProjectResolutionUnknown, NonGitPresent: true, ObservedAt: now.Add(time.Hour),
	}))
	require.NoError(t, rebuilt.CopySessionMetadataFrom(ctx, oldPath))

	snaps, err := rebuilt.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"s1"})
	require.NoError(t, err)
	assert.True(t, snaps["s1"].NonGitPresent, "fresh non_git_present=1 must survive rebuild copy")
	assert.Equal(t, now.Add(time.Hour), snaps["s1"].ObservedAt)
}
