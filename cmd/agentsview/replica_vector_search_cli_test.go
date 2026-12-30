package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.kenn.io/agentsview/internal/archivedb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli/agenttools"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/query"
	"go.kenn.io/agentsview/internal/cli/vectors"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/storage"
)

// Preserve deployment recipe adoption at the PG service boundary, while a
// missing listener token file and invalid listener host remain irrelevant.
func TestScopedConfigPGVectorConsumersAdoptDeploymentRecipe(t *testing.T) {
	for _, args := range [][]string{
		{"session", "search", "task", "--pg", "--semantic"},
		{"session", "search", "task", "--pg", "--hybrid"},
		{"mcp", "--pg"},
		{"doctor", "memory", "--pg"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			clitest.SeedScopedConfigArchive(t)
			t.Setenv("AGENTSVIEW_MODE", "pg-serve")
			t.Setenv("AGENTSVIEW_PG_URL", "postgres://example.test/archive")
			t.Setenv("AGENTSVIEW_AUTH_TOKEN_FILE", filepath.Join(os.Getenv("HOME"), "missing-token"))
			t.Setenv("AGENTSVIEW_HOST", "")
			t.Setenv("AGENTSVIEW_EMBEDDINGS_ENDPOINT", "http://127.0.0.1:30000/v1")
			store := dbtest.OpenTestDBAt(t, filepath.Join(t.TempDir(), "pg.db"))
			clitest.StubPGReadStore(t, &query.OpenPGReadStore, store)
			orig := vectors.WireReplicaReadVectorSearchFn
			var adopted config.Config
			var warmer *vectors.QueryWarmer
			vectors.WireReplicaReadVectorSearchFn = func(_ context.Context, cfg config.Config, backend storage.Replica, got archivedb.Store, gotWarmer *vectors.QueryWarmer) {
				warmer = gotWarmer
				assert.Same(t, archivedb.Store(store), got)
				assert.Equal(t, "pg", backend.Name())
				require.NotNil(t, cfg.DeploymentEmbeddings, "PG vector reads need the deployment embeddings transport")
				var err error
				adopted, err = vectors.AdoptReplicaVectorConfig(t.Context(), cfg,
					clitest.RecipeProvider{Gens: []storage.VectorGenerationInfo{clitest.PublishedRecipe(vectors.VectorGeneration)}}, nil)
				require.NoError(t, err)
			}
			t.Cleanup(func() { vectors.WireReplicaReadVectorSearchFn = orig })
			cmd := parseCommand(t, args)
			cmd.SetContext(t.Context())
			resolve := query.ResolveService
			if args[0] == "mcp" {
				resolve = agenttools.ResolveMCPService
			}
			var cleanup func()
			var err error
			if args[0] == "doctor" {
				_, cleanup, err = agenttools.ResolveDoctorMemoryService(cmd, agenttools.DoctorMemorySelection(cmd))
			} else {
				_, cleanup, err = resolve(cmd)
			}
			require.NoError(t, err)
			if args[0] == "mcp" {
				require.NotNil(t, warmer)
				require.NoError(t, warmer.Ctx.Err())
				cleanup()
				require.ErrorIs(t, warmer.Ctx.Err(), context.Canceled)
			} else {
				assert.Nil(t, warmer)
				cleanup()
			}
			assert.True(t, adopted.Vector.Enabled)
			assert.Equal(t, clitest.PublishedRecipe(vectors.VectorGeneration).Fingerprint, vectors.VectorGeneration(adopted.Vector.Embeddings).Fingerprint())
			assert.Equal(t, "http://127.0.0.1:30000/v1", adopted.Vector.Embeddings.Servers["deployment"].Endpoint)
		})
	}
}

func TestScopedConfigPGDeploymentEmbeddingsValidation(t *testing.T) {
	for _, args := range [][]string{
		{"session", "list", "--pg"},
		{"session", "search", "task", "--pg", "--semantic"},
		{"mcp", "--pg"},
		{"doctor", "memory", "--pg"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			clitest.SeedScopedConfigArchive(t)
			t.Setenv("AGENTSVIEW_MODE", "pg-serve")
			t.Setenv("AGENTSVIEW_PG_URL", "postgres://example.test/archive")
			t.Setenv("AGENTSVIEW_EMBEDDINGS_BATCH_SIZE", "invalid")
			clitest.StubPGReadStore(t, &query.OpenPGReadStore, dbtest.OpenTestDBAt(t, filepath.Join(t.TempDir(), "pg.db")))
			resolve := query.ResolveService
			if args[0] == "mcp" {
				resolve = agenttools.ResolveMCPService
			}
			cmd := parseCommand(t, args)
			var cleanup func()
			var err error
			if args[0] == "doctor" {
				_, cleanup, err = agenttools.ResolveDoctorMemoryService(cmd, agenttools.DoctorMemorySelection(cmd))
			} else {
				_, cleanup, err = resolve(cmd)
			}
			if args[1] == "list" {
				require.NoError(t, err, "plain PG reads do not use deployment embeddings")
				t.Cleanup(cleanup)
			} else {
				require.ErrorContains(t, err, "AGENTSVIEW_EMBEDDINGS_ENDPOINT is required")
			}
		})
	}
}

// TestNewPGReadServiceRunsVectorWiring proves the CLI direct-read constructor
// (shared by `session search --pg` and `mcp --pg`) runs the replica vector
// gate on the store it opened, with the caller's config and the PostgreSQL
// backend. Dropping the wiring call from NewPGReadService, or passing it a
// different store, backend, or config, fails this test.
func TestNewPGReadServiceRunsVectorWiring(t *testing.T) {
	fakeStore := dbtest.OpenTestDBAt(t, filepath.Join(t.TempDir(), "pg.db"))
	clitest.StubPGReadStore(t, &query.OpenPGReadStore, fakeStore)

	var gotCfg config.Config
	var gotStore archivedb.Store
	var gotBackend storage.Replica
	calls := 0
	orig := vectors.WireReplicaReadVectorSearchFn
	vectors.WireReplicaReadVectorSearchFn = func(_ context.Context, cfg config.Config, backend storage.Replica, store archivedb.Store, _ *vectors.QueryWarmer) {
		calls++
		gotCfg = cfg
		gotBackend = backend
		gotStore = store
	}
	t.Cleanup(func() { vectors.WireReplicaReadVectorSearchFn = orig })

	cfg := config.Config{}
	cfg.Vector.Enabled = true
	svc, cleanup, err := query.NewPGReadService(t.Context(), cfg, config.PGConfig{
		URL:    "postgres://example.test/agentsview",
		Schema: "agentsview",
	}, false)
	require.NoError(t, err)
	require.NotNil(t, svc)
	t.Cleanup(cleanup)

	require.Equal(t, 1, calls, "vector wiring must run exactly once per service")
	assert.Same(t, archivedb.Store(fakeStore), gotStore,
		"wiring must target the store the service serves reads from")
	assert.Equal(t, "pg", gotBackend.Name())
	assert.True(t, gotCfg.Vector.Enabled,
		"wiring must see the caller's vector config")
}
