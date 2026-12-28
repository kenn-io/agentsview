package vectors

import (
	"errors"
	"maps"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/storage"
)

// publishedRecipe is a generation row as a configured workstation's push
// publishes it.
func publishedRecipe() storage.VectorGenerationInfo {
	gen := VectorGeneration(clitest.PublishedRecipeConfig("published-model"))
	return storage.VectorGenerationInfo{
		Fingerprint: gen.Fingerprint(), Model: gen.Model, Dimension: gen.Dimensions,
		Params: maps.Clone(gen.Params),
	}
}

func TestAdoptReplicaRecipe(t *testing.T) {
	t.Parallel()
	cfg := clitest.DeploymentRecipeConfig()
	gen := publishedRecipe()
	legacy := storage.VectorGenerationInfo{Fingerprint: "legacy", Model: "old", Dimension: 4}
	got, err := AdoptReplicaVectorConfig(t.Context(), cfg,
		clitest.RecipeProvider{Gens: []storage.VectorGenerationInfo{legacy, gen}}, nil)
	require.NoError(t, err)
	assert.True(t, got.Vector.Enabled)
	assert.Equal(t, clitest.PublishedRecipeConfig("published-model").QueryPrefix, got.Vector.Embeddings.QueryPrefix)
	assert.Equal(t, "passage: ", got.Vector.Embeddings.DocumentPrefix)
	assert.Equal(t, 8192, got.Vector.Embeddings.MaxInputChars)
	assert.True(t, got.Vector.Embeddings.RequestDimensions)
	assert.Equal(t, gen.Fingerprint, VectorGeneration(got.Vector.Embeddings).Fingerprint())
	assert.Equal(t, "deployment", got.Vector.Embeddings.ResolvedDefaultServer())
	assert.Equal(t, *cfg.DeploymentEmbeddings, got.Vector.Embeddings.Servers["deployment"])
	assert.False(t, cfg.Vector.Enabled, "adoption must not mutate the caller")
}

func TestAdoptReplicaRecipeFailsClosed(t *testing.T) {
	other := func() storage.VectorGenerationInfo {
		gen := VectorGeneration(clitest.PublishedRecipeConfig("other-model"))
		return storage.VectorGenerationInfo{
			Fingerprint: gen.Fingerprint(), Model: gen.Model, Dimension: 4, Params: gen.Params,
		}
	}
	for _, tc := range []struct {
		name    string
		mutate  func([]storage.VectorGenerationInfo) []storage.VectorGenerationInfo
		listErr error
		want    string
	}{
		{name: "zero", mutate: func([]storage.VectorGenerationInfo) []storage.VectorGenerationInfo { return nil }, want: "generation (found 0); push the first generation from a configured workstation; 'pg serve' adopts it on restart and 'pg push --watch --embed' on a later push"},
		{name: "two", mutate: func(g []storage.VectorGenerationInfo) []storage.VectorGenerationInfo { return append(g, other()) }, want: "generation (found 2); remove obsolete generations with 'agentsview replica pg vectors drop <id>'"},
		{name: "legacy null params", mutate: func(g []storage.VectorGenerationInfo) []storage.VectorGenerationInfo {
			g[0].Params = nil
			return g
		}, want: "found 0"},
		{name: "fingerprint mismatch", mutate: func(g []storage.VectorGenerationInfo) []storage.VectorGenerationInfo {
			g[0].Params["query_prefix"] = "search: "
			return g
		}, want: "found 0"},
		{name: "unknown param", mutate: func(g []storage.VectorGenerationInfo) []storage.VectorGenerationInfo {
			g[0].Params["future_recipe"] = "x"
			return g
		}, want: "found 0"},
		{name: "overlap", mutate: func(g []storage.VectorGenerationInfo) []storage.VectorGenerationInfo {
			g[0].Params["chunk_overlap_chars"] = "0"
			return g
		}, want: "found 0"},
		{name: "zero dimension", mutate: func(g []storage.VectorGenerationInfo) []storage.VectorGenerationInfo {
			g[0].Dimension = 0
			return g
		}, want: "found 0"},
		{name: "list error", listErr: errors.New("connection refused"), want: "connection refused"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gens := []storage.VectorGenerationInfo{publishedRecipe()}
			if tc.mutate != nil {
				gens = tc.mutate(gens)
			}
			got, err := AdoptReplicaVectorConfig(t.Context(), clitest.DeploymentRecipeConfig(),
				clitest.RecipeProvider{Gens: gens, ListErr: tc.listErr}, nil)
			require.ErrorContains(t, err, tc.want)
			assert.False(t, got.Vector.Enabled)
		})
	}
}

func TestDecodeReplicaRecipeRoundTrip(t *testing.T) {
	t.Parallel()
	for _, c := range []config.VectorEmbeddingsConfig{
		{Model: "m", Dimension: 8, MaxInputChars: 1000},
		{Model: "m", Dimension: 8, MaxInputChars: 2000, InputSuffix: "</s>"},
		clitest.PublishedRecipeConfig("m"),
	} {
		gen := VectorGeneration(c)
		got, ok := decodeReplicaRecipe(storage.VectorGenerationInfo{
			Fingerprint: gen.Fingerprint(), Model: gen.Model, Dimension: gen.Dimensions,
			Params: gen.Params,
		})
		require.True(t, ok)
		assert.Equal(t, c, got)
	}
}
