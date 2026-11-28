package main

import (
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
)

func TestBranchPushLinksDisabled(t *testing.T) {
	assert.Nil(t, branchPushLinksJob(config.Config{}, nil, nil, nil))
	assert.Nil(t, branchPushLinksJob(config.Config{ResolvePushLinks: true, NoSync: true}, nil, nil, nil))
}

func TestBranchPushLinksMissingToken(t *testing.T) {
	t.Setenv("AGENTSVIEW_GITHUB_TOKEN", "")
	t.Setenv("PATH", t.TempDir())
	database, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "archive.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	require.NoError(t, branchPushLinksJob(config.Config{ResolvePushLinks: true}, database, nil, nil).Run(t.Context()))
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(t.Context(), `INSERT INTO sessions(id,project) VALUES('push','project')`); err != nil {
			return err
		}
		_, err := tx.ExecContext(t.Context(), `INSERT INTO branch_pushes(session_id,host,repo,branch,call_at) VALUES('push','github.com','example/project','feature','2025-01-01T00:00:00Z')`)
		return err
	}))
	job := branchPushLinksJob(config.Config{ResolvePushLinks: true}, database, nil, nil)
	require.NotNil(t, job)
	require.ErrorContains(t, job.Run(t.Context()), "push link lookup needs a GitHub token")
}

func TestBranchPushLinksTokenHost(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stub unsupported")
	}
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "gh"), []byte("#!/bin/sh\ncase \"$*\" in *'--hostname github.com'*) echo token ;; *) exit 1 ;; esac\n"), 0o755))
	t.Setenv("PATH", dir)
	t.Setenv("GH_HOST", "example.org")
	t.Setenv("AGENTSVIEW_GITHUB_TOKEN", "")
	assert.Equal(t, "token", resolveGitHubTokenForHost(t.Context(), "github.com"))
}

type branchPushTestEmitter struct{ scopes []string }

func (e *branchPushTestEmitter) Emit(scope string) { e.scopes = append(e.scopes, scope) }

func TestBranchPushLinksNotifiesAfterLookup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stub unsupported")
	}
	dir := t.TempDir()
	stub := `#!/bin/sh
case "$*" in
  *"/issues/"*) echo '[[]]' ;;
  *"/pulls"*) echo '[[{"html_url":"https://github.com/example/project/pull/1","number":1,"created_at":"2024-01-01T00:00:00Z","head":{"ref":"feature","repo":{"full_name":"example/project"}}}]]' ;;
  *) echo '{"full_name":"example/project"}' ;;
esac
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "gh"), []byte(stub), 0o755))
	t.Setenv("PATH", dir)
	t.Setenv("AGENTSVIEW_GITHUB_TOKEN", "token")
	database, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "archive.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(t.Context(), `INSERT INTO sessions(id,project) VALUES('push','project')`); err != nil {
			return err
		}
		_, err := tx.ExecContext(t.Context(), `INSERT INTO branch_pushes(session_id,host,repo,branch,call_at) VALUES('push','github.com','example/project','feature','2025-01-01T00:00:00Z')`)
		return err
	}))
	emitter := &branchPushTestEmitter{}
	job := branchPushLinksJob(config.Config{ResolvePushLinks: true}, database, nil, emitter)
	require.NoError(t, job.Run(t.Context()))
	assert.Equal(t, []string{"sessions"}, emitter.scopes)
	links, err := database.SessionBranchPushPRLinks(t.Context(), "push")
	require.NoError(t, err)
	require.Len(t, links, 1)
	assert.Equal(t, "https://github.com/example/project/pull/1", links[0].URL)
}
