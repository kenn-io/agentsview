package parsediff

import (
	"context"
	"testing"

	"go.kenn.io/agentsview/internal/archivedb"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/sync"
)

// newTestDiffer returns a differ for a new engine that may write.
func newTestDiffer(t *testing.T, database *archivedb.DB, cfg sync.EngineConfig) *comparer {
	t.Helper()
	engine := sync.NewEngine(t.Context(), database, cfg)
	t.Cleanup(engine.Close)
	return differOf(t, engine)
}

// differOf returns a differ with the writer and file processor of engine.
func differOf(t *testing.T, engine *sync.Engine) *comparer {
	t.Helper()
	var differ *comparer
	require.NoError(t, engine.ParseOnly(t.Context(), func(_ context.Context, run sync.ParseRun) error {
		differ = &comparer{writer: run.Writer, files: run.Files, run: run}
		return nil
	}))
	return differ
}
