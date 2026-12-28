package parsediff_test

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/sync/parsediff"
	"go.kenn.io/agentsview/internal/sync/syncenv"
)

func TestParseDiffCursorCwdDoesNotWriteOnParseError(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	workspaceRoot := syncenv.CursorWorkspaceTempDir(t)
	workspace := filepath.Join(workspaceRoot, "Code", "app")
	projectDir := syncenv.EncodeCursorProjectDir(workspace)
	sessionID := "56565656-7878-4901-8222-bbbbbbbbbbbb"
	path := filepath.Join(root, projectDir, "agent-transcripts", sessionID+".jsonl")
	require.NoError(t, os.MkdirAll(workspace, 0o755))
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(
		`{"role":"user","message":{"content":"parse diff"}}`+"\n",
	), 0o644))

	d := dbtest.OpenTestDB(t)
	initial := sync.NewEngine(t.Context(), d, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCursor: {root}},
		Machine:   "local",
	})
	initial.SyncAll(t.Context(), nil)
	initial.Close()
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(),
			"UPDATE sessions SET local_modified_at = 'before' WHERE id = ?",
			"cursor:"+sessionID,
		)
		return err
	}))
	before, err := d.GetSessionFull(t.Context(), "cursor:"+sessionID)
	require.NoError(t, err)
	require.NotNil(t, before)
	require.NotNil(t, before.LocalModifiedAt)

	require.NoError(t, os.Truncate(path, 10<<20+1))
	diff := sync.NewDiffEngine(t.Context(), d, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCursor: {root}},
		Machine:   "local",
		ProviderFactories: []parser.ProviderFactory{
			syncenv.UnavailableCursorFactory{
				Base: syncenv.CursorProviderFactoryForTest(t),
				Resolution: parser.SourceCwdResolution{
					State: parser.SourceCwdResolved, Path: filepath.Join(workspaceRoot, "Code", "new"),
				},
			},
		},
	})
	t.Cleanup(func() { diff.Close() })
	_, err = parsediff.Run(t.Context(), diff, parsediff.Options{
		Agents: []parser.AgentType{parser.AgentCursor},
	})
	require.NoError(t, err)

	after, err := d.GetSessionFull(t.Context(), "cursor:"+sessionID)
	require.NoError(t, err)
	require.NotNil(t, after)
	assert.Equal(t, workspace, after.Cwd)
	assert.Equal(t, *before.LocalModifiedAt, *after.LocalModifiedAt)
}
