package rebuilddb

import (
	"path/filepath"
	"testing"

	"go.kenn.io/agentsview/internal/db/usagedb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestFullResyncKeepsOrphanAndTrashPlanUsage(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	sourcePath := filepath.Join(dir, "source.db")
	source := coretest.OpenUnmanaged(t, sourcePath, "source")
	coretest.InsertSession(t, source, "codex-cloud:orphan", "proj")
	coretest.InsertSession(t, source, "codex-cloud:trashed", "proj")
	require.NoError(t, usagedb.New(source).ReplaceSessionPlanUsage(ctx, "codex-cloud:orphan", coretest.RootPlanUsage()))
	coverageOnly := &db.SessionPlanUsage{HasCoverage: true, LastCaptureAt: "2026-10-01T12:30:00Z", UncapturedTurns: 1}
	require.NoError(t, usagedb.New(source).ReplaceSessionPlanUsage(ctx, "codex-cloud:trashed", coverageOnly))
	require.NoError(t, source.SoftDeleteSession(ctx, "codex-cloud:trashed"))
	require.NoError(t, source.Close())

	destination := New(coretest.OpenUnmanaged(t, filepath.Join(dir, "destination.db"), "destination"))
	defer destination.Close()
	require.NoError(t, destination.CopySyncStateFrom(t.Context(), sourcePath))
	trashed, err := destination.CopyTrashedDataFrom(t.Context(), sourcePath)
	require.NoError(t, err)
	require.Equal(t, []string{"codex-cloud:trashed"}, trashed)
	copied, err := destination.CopyOrphanedDataFrom(t.Context(), sourcePath)
	require.NoError(t, err)
	require.Equal(t, 1, copied)

	got, err := usagedb.New(destination.DB).GetSessionPlanUsage(ctx, "codex-cloud:orphan")
	require.NoError(t, err)
	assert.Equal(t, coretest.RootPlanUsage(), got)
	got, err = usagedb.New(destination.DB).GetSessionPlanUsage(ctx, "codex-cloud:trashed")
	require.NoError(t, err)
	assert.Equal(t, coverageOnly, got)
}
