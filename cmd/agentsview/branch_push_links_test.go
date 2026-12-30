package main

import (
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
)

func TestBranchPushLinksDisabled(t *testing.T) {
	t.Parallel()
	assert.Nil(t, branchPushLinksJob(config.Config{}, nil, nil))
	assert.Nil(t, branchPushLinksJob(config.Config{ResolvePushLinks: true, NoSync: true}, nil, nil))
}

func openBranchPushTestDB(t *testing.T) *archivedb.DB {
	t.Helper()
	database, err := archivedb.Wrap(db.Open(t.Context(), filepath.Join(t.TempDir(), "archive.db")))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	return database
}

func seedBranchPush(t *testing.T, database *archivedb.DB) {
	t.Helper()
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(t.Context(), `INSERT INTO sessions(id,project) VALUES('push','project')`); err != nil {
			return err
		}
		_, err := tx.ExecContext(t.Context(), `INSERT INTO branch_pushes(session_id,repo,branch,call_at) VALUES('push','example/project','feature','2025-01-01T00:00:00Z')`)
		return err
	}))
}

func TestBranchPushLinksMissingToken(t *testing.T) {
	t.Setenv("AGENTSVIEW_GITHUB_TOKEN", "")
	t.Setenv("PATH", t.TempDir())
	database := openBranchPushTestDB(t)
	require.NoError(t, branchPushLinksJob(config.Config{ResolvePushLinks: true}, database, nil).Run(t.Context()))
	seedBranchPush(t, database)
	job := branchPushLinksJob(config.Config{ResolvePushLinks: true}, database, nil)
	require.NotNil(t, job)
	require.ErrorContains(t, job.Run(t.Context()), "push link lookup needs a GitHub token")
}

func TestBranchPushLinksTokenHost(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stub unsupported")
	}
	dir := t.TempDir()
	stub := `#!/bin/sh
case "$*" in
  "auth token --hostname github.com") echo token ;;
  *"--hostname github.com"*"/pulls"*) printf '%s' "$GH_TOKEN" > "$GH_LOG"; echo '[[]]' ;;
  *"--hostname github.com"*) echo '{}' ;;
  *) exit 1 ;;
esac
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "gh"), []byte(stub), 0o755))
	t.Setenv("PATH", dir)
	t.Setenv("AGENTSVIEW_GITHUB_TOKEN", "")
	logPath := filepath.Join(dir, "token-used")
	t.Setenv("GH_LOG", logPath)
	database := openBranchPushTestDB(t)
	seedBranchPush(t, database)
	job := branchPushLinksJob(config.Config{ResolvePushLinks: true}, database, nil)
	require.NotNil(t, job)
	require.NoError(t, job.Run(t.Context()))
	var links sql.NullString
	require.NoError(t, database.Reader().QueryRow(t.Context(), `SELECT pr_links FROM branch_pushes WHERE session_id='push'`).Scan(&links))
	assert.True(t, links.Valid)
	usedToken, err := os.ReadFile(logPath)
	require.NoError(t, err)
	assert.Equal(t, "token", string(usedToken))
}
