package rebuilddb

import (
	"database/sql"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/artifactdb"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestArtifactRequeueLifecycleClearsRejection(t *testing.T) {
	t.Run("origin adoption", func(t *testing.T) {
		database := testDB(t)
		ctx := t.Context()
		require.NoError(t, database.AdoptArtifactOrigin(ctx, "origin-a1b2c3"))
		require.NoError(t, database.UpsertSession(ctx, db.Session{
			ID: "session", Project: "project", Machine: "local", Agent: "claude",
		}))
		claims, err := artifactdb.New(database.DB).PendingArtifactExports(ctx, 10)
		require.NoError(t, err)
		require.Len(t, claims, 1)
		require.NoError(t, artifactdb.New(database.DB).FinalizeArtifactExports(ctx, []artifactdb.ArtifactExportOutcome{{
			Item: claims[0], Rejection: "message limit exceeded",
		}}))

		require.NoError(t, database.AdoptArtifactOrigin(ctx, "origin-d4e5f6"))
		pending, err := artifactdb.New(database.DB).PendingArtifactExports(ctx, 10)
		require.NoError(t, err)
		require.Len(t, pending, 1)
		assert.Greater(t, pending[0].Generation, claims[0].Generation)
		_, ok, err := artifactdb.New(database.DB).GetArtifactExportRejection(ctx, "session")
		require.NoError(t, err)
		assert.False(t, ok)
	})

	t.Run("resync", func(t *testing.T) {
		dir := t.TempDir()
		sourcePath := filepath.Join(dir, "source.db")
		source, err := db.Open(t.Context(), sourcePath)
		require.NoError(t, err)
		require.NoError(t, source.AdoptArtifactOrigin(t.Context(), "origin-a1b2c3"))
		require.NoError(t, source.UpsertSession(t.Context(), db.Session{
			ID: "session", Project: "project", Machine: "local", Agent: "claude",
		}))
		claims, err := artifactdb.New(source).PendingArtifactExports(t.Context(), 10)
		require.NoError(t, err)
		require.Len(t, claims, 1)
		require.NoError(t, artifactdb.New(source).FinalizeArtifactExports(
			t.Context(), []artifactdb.ArtifactExportOutcome{{
				Item: claims[0], Rejection: "message limit exceeded",
			}},
		))
		require.NoError(t, source.Close())

		targetCore, err := db.Open(t.Context(), filepath.Join(dir, "target.db"))
		require.NoError(t, err)
		target := New(targetCore)
		t.Cleanup(func() { require.NoError(t, target.Close()) })
		require.NoError(t, target.CopySyncStateFrom(t.Context(), sourcePath))
		pending, err := artifactdb.New(target.DB).PendingArtifactExports(t.Context(), 10)
		require.NoError(t, err)
		require.Len(t, pending, 1)
		assert.Greater(t, pending[0].Generation, claims[0].Generation)
		_, ok, err := artifactdb.New(target.DB).GetArtifactExportRejection(t.Context(), "session")
		require.NoError(t, err)
		assert.False(t, ok)
	})
}

func TestArtifactPublicationStateSurvivesFullResyncCopy(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sourcePath := filepath.Join(dir, "source.db")
	source, err := db.Open(t.Context(), sourcePath)
	require.NoError(t, err)
	coretest.SeedArtifactOrigin(t, source)

	ctx := t.Context()
	require.NoError(t, source.UpsertSession(ctx, db.Session{
		ID: "queued", Project: "project", Machine: "local", Agent: "claude",
	}))
	require.NoError(t, source.UpsertSession(ctx, db.Session{
		ID: "published", Project: "project", Machine: "local", Agent: "claude",
	}))
	claims, err := artifactdb.New(source).PendingArtifactExports(ctx, 10)
	require.NoError(t, err)
	var publishedClaim artifactdb.ArtifactExportQueueItem
	for _, claim := range claims {
		if claim.SessionID == "published" {
			publishedClaim = claim
		}
	}
	require.NotZero(t, publishedClaim.Generation)
	revision, _, err := artifactdb.New(source).ApplyArtifactPublicationChanges(ctx, "desktop-a1b2c3", []artifactdb.ArtifactPublicationChange{{
		SessionID: "published", Generation: publishedClaim.Generation,
		ManifestHash: "manifest", SourceFingerprint: "source",
	}})
	require.NoError(t, err)
	require.NoError(t, artifactdb.New(source).AcknowledgeArtifactExports(ctx, []artifactdb.ArtifactExportQueueItem{publishedClaim}))
	require.NoError(t, artifactdb.New(source).RecordArtifactCheckpointHead(ctx, artifactdb.ArtifactCheckpointHead{
		Origin: "desktop-a1b2c3", Sequence: 4, PublicationRevision: revision,
		SessionMapSHA256: "map", CheckpointSHA256: "checkpoint",
	}, nil))
	sequence, err := artifactdb.New(source).ReserveArtifactCheckpointSequence(ctx, "desktop-a1b2c3", 8)
	require.NoError(t, err)
	require.Equal(t, 9, sequence)
	require.NoError(t, source.Close())

	targetCore, err := db.Open(ctx, filepath.Join(dir, "target.db"))
	require.NoError(t, err)
	target := New(targetCore)
	t.Cleanup(func() { require.NoError(t, target.Close()) })
	require.NoError(t, target.CopySyncStateFrom(t.Context(), sourcePath))

	// A resync re-verifies every copied session, so the acknowledged
	// "published" row is re-dirtied alongside the still-pending "queued" row.
	pending, err := artifactdb.New(target.DB).PendingArtifactExports(ctx, 10)
	require.NoError(t, err)
	require.Len(t, pending, 2)
	assert.ElementsMatch(t, []string{"queued", "published"}, []string{
		pending[0].SessionID, pending[1].SessionID,
	})
	var publications []artifactdb.ArtifactPublication
	streamedRevision, err := artifactdb.New(target.DB).StreamArtifactPublications(ctx, "desktop-a1b2c3", func(row artifactdb.ArtifactPublication) error {
		publications = append(publications, row)
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, revision, streamedRevision)
	require.Len(t, publications, 1)
	assert.Equal(t, "published", publications[0].SessionID)
	head, ok, err := artifactdb.New(target.DB).GetArtifactCheckpointHead(ctx, "desktop-a1b2c3")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, 4, head.Sequence)
	next, err := artifactdb.New(target.DB).ReserveArtifactCheckpointSequence(ctx, "desktop-a1b2c3", 0)
	require.NoError(t, err)
	assert.Equal(t, 10, next)

	// Clean authority rows survive the swap and copied generations are advanced,
	// so an in-flight claim against the source database cannot become valid in
	// the replacement archive after the same session is dirtied again.
	require.NoError(t, target.UpsertSession(ctx, db.Session{
		ID: "published", Project: "project", Machine: "local", Agent: "claude",
	}))
	pending, err = artifactdb.New(target.DB).PendingArtifactExports(ctx, 10)
	require.NoError(t, err)
	var republished artifactdb.ArtifactExportQueueItem
	for _, item := range pending {
		if item.SessionID == "published" {
			republished = item
		}
	}
	require.Greater(t, republished.Generation, publishedClaim.Generation)
	_, _, err = artifactdb.New(target.DB).ApplyArtifactPublicationChanges(ctx, "desktop-a1b2c3", []artifactdb.ArtifactPublicationChange{{
		SessionID: "published", Generation: publishedClaim.Generation,
		ManifestHash: "stale", SourceFingerprint: "stale",
	}})
	require.ErrorIs(t, err, artifactdb.ErrArtifactExportClaimStale)
}

// TestCopySyncStateForcesPendingOnFreshCopiedQueueRows models the shipped
// resync flow: the old DB holds acknowledged (pending=0) queue rows, the fresh
// DB has no origin key so the triggers stay gated and the queue is empty, and
// CopySyncStateFrom must re-dirty every copied row so the exporter re-verifies
// the rebuilt archive. Covers the fresh-insert branch of the queue copy.
func TestCopySyncStateForcesPendingOnFreshCopiedQueueRows(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sourcePath := filepath.Join(dir, "source.db")
	source, err := db.Open(t.Context(), sourcePath)
	require.NoError(t, err)
	coretest.SeedArtifactOrigin(t, source)
	ctx := t.Context()

	for _, id := range []string{"sess-1", "sess-2"} {
		require.NoError(t, source.UpsertSession(ctx, db.Session{
			ID: id, Project: "project", Machine: "local", Agent: "claude",
		}))
	}
	claims, err := artifactdb.New(source).PendingArtifactExports(ctx, 10)
	require.NoError(t, err)
	require.Len(t, claims, 2)
	require.NoError(t, artifactdb.New(source).AcknowledgeArtifactExports(ctx, claims))
	drained, err := artifactdb.New(source).PendingArtifactExports(ctx, 10)
	require.NoError(t, err)
	require.Empty(t, drained, "old queue rows are acknowledged before the resync")
	oldGen := map[string]int64{}
	for _, claim := range claims {
		oldGen[claim.SessionID] = claim.Generation
	}
	require.NoError(t, source.Close())

	targetCore, err := db.Open(ctx, filepath.Join(dir, "target.db"))
	require.NoError(t, err)
	target := New(targetCore)
	t.Cleanup(func() { require.NoError(t, target.Close()) })
	for _, id := range []string{"sess-1", "sess-2"} {
		require.NoError(t, target.UpsertSession(ctx, db.Session{
			ID: id, Project: "project", Machine: "local", Agent: "claude",
		}))
	}
	emptyBefore, err := artifactdb.New(target.DB).PendingArtifactExports(ctx, 10)
	require.NoError(t, err)
	require.Empty(t, emptyBefore, "no origin key: queue triggers stay gated during resync")

	require.NoError(t, target.CopySyncStateFrom(t.Context(), sourcePath))

	pending, err := artifactdb.New(target.DB).PendingArtifactExports(ctx, 10)
	require.NoError(t, err)
	require.Len(t, pending, 2, "a resync must re-verify every copied session")
	assert.ElementsMatch(t, []string{"sess-1", "sess-2"}, []string{
		pending[0].SessionID, pending[1].SessionID,
	})
	for _, item := range pending {
		assert.Greater(t, item.Generation, oldGen[item.SessionID],
			"copied generation must advance and never regress")
	}
}

func TestCopySyncStateQueuesSessionsDiscoveredDuringRebuild(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sourcePath := filepath.Join(dir, "source.db")
	source, err := db.Open(t.Context(), sourcePath)
	require.NoError(t, err)
	coretest.SeedArtifactOrigin(t, source)
	ctx := t.Context()

	require.NoError(t, source.UpsertSession(ctx, db.Session{
		ID: "existing", Project: "project", Machine: "local", Agent: "claude",
	}))
	sourceClaims, err := artifactdb.New(source).PendingArtifactExports(ctx, 10)
	require.NoError(t, err)
	require.Len(t, sourceClaims, 1)
	require.NoError(t, artifactdb.New(source).AcknowledgeArtifactExports(ctx, sourceClaims))
	require.NoError(t, source.Close())

	targetCore, err := db.Open(ctx, filepath.Join(dir, "target.db"))
	require.NoError(t, err)
	target := New(targetCore)
	t.Cleanup(func() { require.NoError(t, target.Close()) })
	for _, id := range []string{"existing", "discovered-during-rebuild"} {
		require.NoError(t, target.UpsertSession(ctx, db.Session{
			ID: id, Project: "project", Machine: "local", Agent: "claude",
		}))
	}
	before, err := artifactdb.New(target.DB).PendingArtifactExports(ctx, 10)
	require.NoError(t, err)
	require.Empty(t, before, "the rebuild has no origin until sync state is restored")

	require.NoError(t, target.CopySyncStateFrom(t.Context(), sourcePath))

	pending, err := artifactdb.New(target.DB).PendingArtifactExports(ctx, 10)
	require.NoError(t, err)
	require.Len(t, pending, 2)
	generations := make(map[string]int64, len(pending))
	for _, item := range pending {
		generations[item.SessionID] = item.Generation
	}
	assert.Equal(t, sourceClaims[0].Generation+1, generations["existing"],
		"queue completion must preserve the copied ledger generation")
	assert.Equal(t, int64(1), generations["discovered-during-rebuild"],
		"a rebuilt-only session must receive a fresh queue row")
}

// TestCopySyncStateMergesQueueRowsAsPending exercises the ON CONFLICT merge
// branch of the queue copy (previously untested). The fresh DB already has the
// origin key and a trigger-created row that has itself been acknowledged, and
// the old DB carries an acknowledged row for the same session at a different
// generation. After the copy the row is pending again and its generation is the
// advanced maximum of both sources.
func TestCopySyncStateMergesQueueRowsAsPending(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sourcePath := filepath.Join(dir, "source.db")
	source, err := db.Open(t.Context(), sourcePath)
	require.NoError(t, err)
	coretest.SeedArtifactOrigin(t, source)
	ctx := t.Context()

	require.NoError(t, source.UpsertSession(ctx, db.Session{
		ID: "overlap", Project: "project", Machine: "local", Agent: "claude",
	}))
	for i := range 3 {
		_, err = source.Writer().Exec(ctx,
			`UPDATE sessions SET display_name = ? WHERE id = 'overlap'`, "v"+strconv.Itoa(i))
		require.NoError(t, err)
	}
	oldClaims, err := artifactdb.New(source).PendingArtifactExports(ctx, 10)
	require.NoError(t, err)
	require.Len(t, oldClaims, 1)
	oldGen := oldClaims[0].Generation
	require.Greater(t, oldGen, int64(1))
	require.NoError(t, artifactdb.New(source).AcknowledgeArtifactExports(ctx, oldClaims))
	require.NoError(t, source.Close())

	targetCore, err := db.Open(ctx, filepath.Join(dir, "target.db"))
	require.NoError(t, err)
	target := New(targetCore)
	t.Cleanup(func() { require.NoError(t, target.Close()) })
	coretest.SeedArtifactOrigin(t, target.DB)
	require.NoError(t, target.UpsertSession(ctx, db.Session{
		ID: "overlap", Project: "project", Machine: "local", Agent: "claude",
	}))
	newClaims, err := artifactdb.New(target.DB).PendingArtifactExports(ctx, 10)
	require.NoError(t, err)
	require.Len(t, newClaims, 1)
	newGen := newClaims[0].Generation
	require.NoError(t, artifactdb.New(target.DB).AcknowledgeArtifactExports(ctx, newClaims))
	acked, err := artifactdb.New(target.DB).PendingArtifactExports(ctx, 10)
	require.NoError(t, err)
	require.Empty(t, acked, "both queue rows are acknowledged before the merge")

	require.NoError(t, target.CopySyncStateFrom(t.Context(), sourcePath))

	pending, err := artifactdb.New(target.DB).PendingArtifactExports(ctx, 10)
	require.NoError(t, err)
	require.Len(t, pending, 1, "the merged row is re-dirtied by the resync")
	assert.Equal(t, "overlap", pending[0].SessionID)
	expected := max(oldGen+1, newGen) + 1
	assert.Equal(t, expected, pending[0].Generation,
		"merged generation is the advanced maximum of both sources")
}

func TestArtifactPublicationStateCopyAcceptsPreRevisionCheckpointHead(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sourcePath := filepath.Join(dir, "legacy.db")
	legacy, err := sql.Open("sqlite3", sourcePath)
	require.NoError(t, err)
	_, err = legacy.ExecContext(t.Context(), `
		CREATE TABLE artifact_checkpoint_heads (
			origin TEXT PRIMARY KEY,
			sequence INTEGER NOT NULL,
			session_map_sha256 TEXT NOT NULL,
			checkpoint_sha256 TEXT NOT NULL
		);
		INSERT INTO artifact_checkpoint_heads VALUES (
			'desktop-a1b2c3', 4, 'map', 'checkpoint'
		);`)
	require.NoError(t, err)
	require.NoError(t, legacy.Close())

	target := testDB(t)
	require.NoError(t, target.CopySyncStateFrom(t.Context(), sourcePath))
	head, ok, err := artifactdb.New(target.DB).GetArtifactCheckpointHead(t.Context(), "desktop-a1b2c3")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, 4, head.Sequence)
	assert.Zero(t, head.PublicationRevision)
	assert.Zero(t, head.CheckpointSize)
	floor, ok, err := artifactdb.New(target.DB).GetArtifactCheckpointFloor(
		t.Context(), "desktop-a1b2c3",
	)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, 4, floor)
	next, err := artifactdb.New(target.DB).ReserveArtifactCheckpointSequence(
		t.Context(), "desktop-a1b2c3", 0,
	)
	require.NoError(t, err)
	assert.Equal(t, 5, next)
}
