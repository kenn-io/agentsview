package coretest

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func AssertSessionProject(t *testing.T, d *db.DB, id, want string) {
	t.Helper()
	got, err := d.GetSession(t.Context(), id)
	require.NoError(t, err, "GetSession %s", id)
	require.NotNil(t, got, "GetSession %s", id)
	assert.Equal(t, want, got.Project, "session %s project", id)
}

func CreateOldWorktreeMappingDB(t *testing.T, path string, prefix string) {
	t.Helper()
	conn, err := sql.Open("sqlite3", path)
	require.NoError(t, err, "open old sqlite")
	defer conn.Close()
	_, err = conn.ExecContext(t.Context(), `
		CREATE TABLE worktree_project_mappings (
			id INTEGER PRIMARY KEY,
			machine TEXT NOT NULL,
			path_prefix TEXT NOT NULL,
			project TEXT NOT NULL,
			enabled INTEGER NOT NULL DEFAULT 1,
			created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
			updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
			UNIQUE(machine, path_prefix)
		);
		INSERT INTO worktree_project_mappings (
			machine, path_prefix, project, enabled
		) VALUES (
			'laptop', ?, 'old_project', 1
		);`,
		prefix,
	)
	require.NoError(t, err, "seed old worktree mapping db")
}
