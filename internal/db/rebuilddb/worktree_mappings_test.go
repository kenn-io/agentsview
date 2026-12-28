package rebuilddb

import (
	"database/sql"
	"path/filepath"
	"testing"

	"go.kenn.io/agentsview/internal/db/projectdb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestWorktreeProjectMappingsFinalMetadataCopyRefreshesStalePrecopy(
	t *testing.T,
) {
	dir := t.TempDir()
	ctx := t.Context()

	srcPath := filepath.Join(dir, "src.db")
	srcDB, err := db.Open(ctx, srcPath)
	require.NoError(t, err, "Open src")
	defer srcDB.Close()

	prefix := filepath.Join(dir, "app.worktrees")
	sourceMapping, err := projectdb.New(srcDB).CreateWorktreeProjectMapping(
		ctx,
		db.WorktreeProjectMapping{
			Machine:         "laptop",
			PathPrefix:      prefix,
			Project:         "old-project",
			OriginalProject: "activity-label",
			Enabled:         true,
		},
	)
	require.NoError(t, err, "CreateWorktreeProjectMapping src")

	dstPath := filepath.Join(dir, "dst.db")
	dstDBCore, err := db.Open(ctx, dstPath)
	require.NoError(t, err, "Open dst")
	dstDB := New(dstDBCore)
	defer dstDB.Close()

	require.NoError(t,
		projectdb.New(dstDB.DB).CopyWorktreeProjectMappingsFrom(t.Context(), srcPath),
		"CopyWorktreeProjectMappingsFrom",
	)
	preCopied, err := projectdb.New(dstDB.DB).ListWorktreeProjectMappings(ctx, "laptop")
	require.NoError(t, err, "list pre-copied mappings")
	require.Len(t, preCopied, 1)
	assert.Equal(t, "activity-label", preCopied[0].OriginalProject,
		"pre-copy preserves original project")

	_, err = projectdb.New(srcDB).UpdateWorktreeProjectMapping(
		ctx,
		"laptop",
		sourceMapping.ID,
		db.WorktreeProjectMapping{
			PathPrefix:      prefix,
			Project:         "new-project",
			OriginalProject: "replacement-label",
			Enabled:         false,
		},
	)
	require.NoError(t, err, "UpdateWorktreeProjectMapping src")
	require.NoError(t, srcDB.CloseConnections(ctx), "CloseConnections src")

	_, err = dstDB.Writer().ExecContext(ctx, `
		UPDATE worktree_project_mappings
		SET updated_at = '9999-12-31T23:59:59.999Z'
		WHERE machine = ? AND path_prefix = ?`,
		"laptop",
		prefix,
	)
	require.NoError(t, err, "force dst updated_at ahead")

	require.NoError(t,
		dstDB.CopySessionMetadataFrom(t.Context(), srcPath),
		"CopySessionMetadataFrom",
	)

	got, err := projectdb.New(dstDB.DB).ListWorktreeProjectMappings(ctx, "laptop")
	require.NoError(t, err, "ListWorktreeProjectMappings")
	require.Len(t, got, 1, "mapping count")
	assert.Equal(t, "new_project", got[0].Project, "project")
	assert.Equal(t, "activity-label", got[0].OriginalProject, "original project")
	assert.False(t, got[0].Enabled, "mapping should reflect disabled source row")
}

func TestCopySessionMetadataFromPreservesExistingMappingOriginalProject(
	t *testing.T,
) {
	ctx := t.Context()
	tests := []struct {
		name         string
		createSource func(*testing.T, string, string)
		wantProject  string
		wantEnabled  bool
	}{
		{
			name: "different non-empty source",
			createSource: func(t *testing.T, path, prefix string) {
				t.Helper()

				src, err := db.Open(ctx, path)
				require.NoError(t, err, "open source")
				_, err = projectdb.New(src).CreateWorktreeProjectMapping(
					ctx,
					db.WorktreeProjectMapping{
						Machine:         "host-a.example",
						PathPrefix:      prefix,
						Project:         "source-service",
						OriginalProject: "source-label",
						Enabled:         false,
					},
				)
				require.NoError(t, err, "create source mapping")
				require.NoError(t, src.Close(), "close source")
			},
			wantProject: "source_service",
			wantEnabled: false,
		},
		{
			name: "legacy source without original project",
			createSource: func(t *testing.T, path, prefix string) {
				t.Helper()
				createWorktreeMappingDBWithoutOriginalProject(t, path, prefix)
			},
			wantProject: "service",
			wantEnabled: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			prefix := filepath.Join(dir, "service.worktrees")
			srcPath := filepath.Join(dir, "src.db")
			tt.createSource(t, srcPath, prefix)

			dstCore, err := db.Open(ctx, filepath.Join(dir, "dst.db"))
			require.NoError(t, err, "open destination")
			dst := New(dstCore)
			defer dst.Close()
			_, err = projectdb.New(dst.DB).CreateWorktreeProjectMapping(
				ctx,
				db.WorktreeProjectMapping{
					Machine:         "host-a.example",
					PathPrefix:      prefix,
					Project:         "destination-service",
					OriginalProject: "destination-label",
					Enabled:         true,
				},
			)
			require.NoError(t, err, "create destination mapping")

			require.NoError(t,
				dst.CopySessionMetadataFrom(t.Context(), srcPath),
				"copy source metadata",
			)

			mappings, err := projectdb.New(dst.DB).ListWorktreeProjectMappings(
				ctx, "host-a.example",
			)
			require.NoError(t, err, "list destination mappings")
			require.Len(t, mappings, 1)
			assert.Equal(t, "destination-label", mappings[0].OriginalProject)
			assert.Equal(t, tt.wantProject, mappings[0].Project,
				"other source fields are still reconciled")
			assert.Equal(t, tt.wantEnabled, mappings[0].Enabled,
				"other source fields are still reconciled")
		})
	}
}

func TestWorktreeProjectMappingsFinalMetadataCopyRemovesDeletedPrecopy(
	t *testing.T,
) {
	dir := t.TempDir()
	ctx := t.Context()

	srcPath := filepath.Join(dir, "src.db")
	srcDB, err := db.Open(ctx, srcPath)
	require.NoError(t, err, "Open src")
	defer srcDB.Close()

	prefix := filepath.Join(dir, "app.worktrees")
	sourceMapping, err := projectdb.New(srcDB).CreateWorktreeProjectMapping(
		ctx,
		db.WorktreeProjectMapping{
			Machine:    "laptop",
			PathPrefix: prefix,
			Project:    "old-project",
			Enabled:    true,
		},
	)
	require.NoError(t, err, "CreateWorktreeProjectMapping src")

	dstPath := filepath.Join(dir, "dst.db")
	dstDBCore, err := db.Open(ctx, dstPath)
	require.NoError(t, err, "Open dst")
	dstDB := New(dstDBCore)
	defer dstDB.Close()

	require.NoError(t,
		projectdb.New(dstDB.DB).CopyWorktreeProjectMappingsFrom(t.Context(), srcPath),
		"CopyWorktreeProjectMappingsFrom",
	)

	require.NoError(t,
		projectdb.New(srcDB).DeleteWorktreeProjectMapping(
			ctx, "laptop", sourceMapping.ID,
		),
		"DeleteWorktreeProjectMapping src",
	)
	require.NoError(t, srcDB.CloseConnections(ctx), "CloseConnections src")

	require.NoError(t,
		dstDB.CopySessionMetadataFrom(t.Context(), srcPath),
		"CopySessionMetadataFrom",
	)

	got, err := projectdb.New(dstDB.DB).ListWorktreeProjectMappings(ctx, "laptop")
	require.NoError(t, err, "ListWorktreeProjectMappings")
	assert.Empty(t, got, "mapping count")
}

func TestCopySessionMetadataFromOldWorktreeMappingSchemaDefaultsLayout(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx := t.Context()
	srcPath := filepath.Join(dir, "old-src.db")
	prefix := filepath.Join(dir, "app.worktrees")
	coretest.CreateOldWorktreeMappingDB(t, srcPath, prefix)

	dstPath := filepath.Join(dir, "dst.db")
	dstDBCore, err := db.Open(ctx, dstPath)
	require.NoError(t, err, "Open dst")
	dstDB := New(dstDBCore)
	defer dstDB.Close()

	require.NoError(t,
		dstDB.CopySessionMetadataFrom(t.Context(), srcPath),
		"CopySessionMetadataFrom",
	)

	got, err := projectdb.New(dstDB.DB).ListWorktreeProjectMappings(ctx, "laptop")
	require.NoError(t, err, "ListWorktreeProjectMappings")
	require.Len(t, got, 1, "mapping count")
	assert.Equal(t, db.WorktreeMappingLayoutExplicit, got[0].Layout, "layout")
	assert.Equal(t, "old_project", got[0].Project, "project")
	assert.Empty(t, got[0].OriginalProject, "legacy original project")
	assert.True(t, got[0].Enabled, "enabled")
}

func TestCopyWorktreeMappingFromSchemaWithoutOriginalProjectDefaultsEmpty(
	t *testing.T,
) {
	dir := t.TempDir()
	ctx := t.Context()
	srcPath := filepath.Join(dir, "legacy-with-layout.db")
	prefix := filepath.Join(dir, "service.worktrees")
	createWorktreeMappingDBWithoutOriginalProject(t, srcPath, prefix)

	tests := []struct {
		name string
		copy func(*Rebuild, string) error
	}{
		{
			name: "resync pre-copy",
			copy: func(dst *Rebuild, source string) error {
				return projectdb.New(dst.DB).CopyWorktreeProjectMappingsFrom(t.Context(), source)
			},
		},
		{
			name: "final metadata reconciliation",
			copy: func(dst *Rebuild, source string) error {
				return dst.CopySessionMetadataFrom(t.Context(), source)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dst, err := db.Open(ctx, filepath.Join(dir, tt.name+".db"))
			require.NoError(t, err, "open destination")
			defer dst.Close()
			require.NoError(t, tt.copy(New(dst), srcPath), "copy legacy mapping")

			mappings, err := projectdb.New(dst).ListWorktreeProjectMappings(ctx, "host-a.example")
			require.NoError(t, err, "list copied mappings")
			require.Len(t, mappings, 1)
			assert.Equal(t, db.WorktreeMappingLayoutExplicit, mappings[0].Layout)
			assert.Empty(t, mappings[0].OriginalProject)
		})
	}
}

func createWorktreeMappingDBWithoutOriginalProject(
	t *testing.T,
	path string,
	prefix string,
) {
	t.Helper()
	conn, err := sql.Open("sqlite3", path)
	require.NoError(t, err, "open legacy sqlite")
	defer conn.Close()
	_, err = conn.ExecContext(t.Context(), `
		CREATE TABLE worktree_project_mappings (
			id INTEGER PRIMARY KEY,
			machine TEXT NOT NULL,
			path_prefix TEXT NOT NULL,
			layout TEXT NOT NULL DEFAULT 'explicit',
			project TEXT NOT NULL,
			enabled INTEGER NOT NULL DEFAULT 1,
			created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
			updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
			UNIQUE(machine, path_prefix)
		);
		INSERT INTO worktree_project_mappings (
			machine, path_prefix, layout, project, enabled
		) VALUES (
			'host-a.example', ?, 'explicit', 'service', 1
		);`, prefix)
	require.NoError(t, err, "seed legacy worktree mapping")
}
