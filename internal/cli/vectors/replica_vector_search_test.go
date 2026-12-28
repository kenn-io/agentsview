package vectors

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/postgres"
	"go.kenn.io/agentsview/internal/storage"
)

func TestReplicaVectorReasons(t *testing.T) {
	t.Parallel()
	backend := postgres.Backend{}
	assert.Equal(t,
		"semantic search: PostgreSQL has no embedding generation matching fingerprint "+
			"abc123 (present: def456, ghi789); run 'agentsview replica pg push' from a machine "+
			"with a matching [vector.embeddings] config",
		replicaVectorUnavailableReason(backend,
			"PostgreSQL has no embedding generation matching fingerprint abc123",
			[]storage.VectorGenerationInfo{{Fingerprint: "def456"}, {Fingerprint: "ghi789"}}))
	assert.Equal(t,
		"semantic search: no match (present: ); run 'agentsview replica pg push' from a "+
			"machine with a matching [vector.embeddings] config",
		replicaVectorUnavailableReason(backend, "no match", nil))
}

func TestWireReplicaVectorSearchRecordsVectorDisabledReason(t *testing.T) {
	store := &postgres.Store{}
	require.NoError(t, WireReplicaVectorSearch(
		t.Context(), config.Config{}, postgres.Backend{}, store, "pg serve", nil))

	_, err := store.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "hello", Mode: "semantic",
	})
	require.ErrorIs(t, err, db.ErrSemanticUnavailable)
	assert.Contains(t, err.Error(), "PostgreSQL requires [vector] enabled")
	assert.Contains(t, err.Error(), "agentsview replica pg push")
	assert.NotContains(t, err.Error(), "agentsview index embeddings build")
}

// nonVectorReplica is a replica that does not implement
// storage.VectorSearchProvider; only DisplayName is reachable from the gate.
type nonVectorReplica struct{ storage.Replica }

func (nonVectorReplica) DisplayName() string { return "Other" }

// TestWireReplicaVectorSearchRecordsUnsupportedBackend pins that a replica
// without a vector search provider leaves its store explaining the modes are
// unsupported, even when [vector] is enabled locally.
func TestWireReplicaVectorSearchRecordsUnsupportedBackend(t *testing.T) {
	store := &postgres.Store{}
	cfg := config.Config{}
	cfg.Vector.Enabled = true
	require.NoError(t, WireReplicaVectorSearch(
		t.Context(), cfg, nonVectorReplica{}, store, "other serve", nil))

	_, err := store.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "hello", Mode: "hybrid",
	})
	require.ErrorIs(t, err, db.ErrSemanticUnavailable)
	assert.Contains(t, err.Error(), "not supported by the Other backend")
}

// TestWireReplicaReadVectorSearchIgnoresNonReplicaStore covers the CLI wiring
// guard for stores that are not replica stores: tests stub the store opener
// with a SQLite-backed fake, so the guard must leave such stores untouched.
func TestWireReplicaReadVectorSearchIgnoresNonReplicaStore(t *testing.T) {
	t.Parallel()
	fakeStore := dbtest.OpenTestDBAt(t, filepath.Join(t.TempDir(), "pg.db"))
	cfg := config.Config{}
	cfg.Vector.Enabled = true

	require.NotPanics(t, func() {
		wireReplicaReadVectorSearch(t.Context(), cfg, postgres.Backend{}, fakeStore, nil)
	})
}
