package rebuilddb

import (
	"path/filepath"
	"testing"

	"go.kenn.io/agentsview/internal/db/projectdb"

	"go.kenn.io/agentsview/internal/db/annotationdb"

	_ "github.com/mattn/go-sqlite3"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestOpenReadOnlyCopyHelpersReturnErrReadOnly(t *testing.T) {
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "source.db")
	coretest.CreateClosedTestDB(t, srcPath, nil)

	dstPath := filepath.Join(dir, "dest.db")
	coretest.CreateClosedTestDB(t, dstPath, nil)
	readonly := New(coretest.OpenReadOnlyTestDB(t, dstPath))

	coretest.RequireReadOnlyOp(t, "CopyInsightsFrom", func() error {
		return annotationdb.New(readonly.DB).CopyInsightsFrom(t.Context(), srcPath)
	})
	coretest.RequireReadOnlyOp(t, "CopyOrphanedDataFrom", func() error {
		_, err := readonly.CopyOrphanedDataFrom(t.Context(), srcPath)
		return err
	})
	coretest.RequireReadOnlyOp(t, "CopyTrashedDataFrom", func() error {
		_, err := readonly.CopyTrashedDataFrom(t.Context(), srcPath)
		return err
	})
	coretest.RequireReadOnlyOp(t, "CopySyncStateFrom", func() error {
		return readonly.CopySyncStateFrom(t.Context(), srcPath)
	})
	coretest.RequireReadOnlyOp(t, "CopyExcludedSessionsFrom", func() error {
		return readonly.CopyExcludedSessionsFrom(t.Context(), srcPath)
	})
	coretest.RequireReadOnlyOp(t, "CopySessionMetadataFrom", func() error {
		return readonly.CopySessionMetadataFrom(t.Context(), srcPath)
	})
	coretest.RequireReadOnlyOp(t, "CopyWorktreeProjectMappingsFrom", func() error {
		return projectdb.New(readonly.DB).CopyWorktreeProjectMappingsFrom(t.Context(), srcPath)
	})
	coretest.RequireReadOnlyOp(t, "AssignSessionProject", func() error {
		_, err := projectdb.New(readonly.DB).AssignSessionProject(
			t.Context(), "session", "project",
		)
		return err
	})
}
