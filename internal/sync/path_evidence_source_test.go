package sync

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

// Only a source-recorded cwd is verified.
func TestPendingContentPathEvidence(t *testing.T) {
	archive := openTestDB(t)
	e := &Engine{db: archive, machine: "machine"}
	cwd := t.TempDir()
	for _, tc := range []struct {
		id        string
		parsedCwd string
		storedCwd string
		resolved  parser.SourceCwdResolution
		want      bool
	}{
		{id: "recorded", parsedCwd: cwd, storedCwd: cwd, want: true},
		{id: "relocated", parsedCwd: cwd, storedCwd: cwd, resolved: parser.SourceCwdResolution{State: parser.SourceCwdResolved, Path: "/elsewhere"}, want: false},
		{id: "stored", storedCwd: cwd, want: false},
		{id: "unavailable", parsedCwd: cwd, storedCwd: cwd, resolved: parser.SourceCwdResolution{State: parser.SourceCwdUnavailable}, want: false},
	} {
		s := db.Session{ID: tc.id, Project: "project", Machine: "machine", Agent: "claude", Cwd: tc.storedCwd}
		pw := pendingWrite{
			sess:                parser.ParsedSession{Project: "project", Cwd: tc.parsedCwd, StartCwd: tc.parsedCwd},
			sourceCwdResolution: tc.resolved,
		}
		_, err := e.upsertSessionPendingContentForWrite(t.Context(), pw, s)
		require.NoError(t, err)
		var exact bool
		require.NoError(t, archive.Reader().QueryRow(t.Context(), `SELECT path_exact FROM session_project_identity_snapshots WHERE session_id = ?`, tc.id).Scan(&exact))
		require.Equal(t, tc.want, exact, tc.id)
	}
}

func TestSourcePathEvidenceThroughSymlink(t *testing.T) {
	checkout, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.Mkdir(filepath.Join(checkout, ".git"), 0o755))
	require.NoError(t, os.Mkdir(filepath.Join(checkout, "nested"), 0o755))
	alias := filepath.Join(t.TempDir(), "checkout")
	require.NoError(t, os.Symlink(checkout, alias))
	for _, agent := range []string{"claude", "codex", "grok"} {
		for _, nested := range []bool{false, true} {
			cwd := alias
			if nested {
				cwd = filepath.Join(alias, "nested")
			}
			e := &Engine{machine: "local"}
			s := db.Session{ID: agent, Project: "project", Machine: "local", Agent: agent, Cwd: cwd}
			pw := pendingWrite{sess: parser.ParsedSession{Cwd: cwd, SourceRootPath: alias}}
			obs, ok := e.projectIdentityObservationForFullParse(pw, s)
			require.True(t, ok)
			require.Equal(t, checkout, obs.RootPath)
			require.True(t, obs.PathExact, "%s nested=%v", agent, nested)
		}
	}
}

// Antigravity CLI verifies only a workspace its source recorded.
func TestAntigravityCLIRecordedWorkspaceEvidence(t *testing.T) {
	checkout, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.Mkdir(filepath.Join(checkout, ".git"), 0o755))
	for _, tc := range []struct {
		name     string
		resolved parser.SourceCwdResolution
		want     bool
	}{
		{name: "recorded", resolved: parser.SourceCwdResolution{State: parser.SourceCwdResolved, Path: checkout}, want: true},
		{name: "guessed from history", want: false},
	} {
		e := &Engine{machine: "local"}
		s := db.Session{ID: "s", Project: "project", Machine: "local", Agent: string(parser.AgentAntigravityCLI), Cwd: checkout}
		pw := pendingWrite{sess: parser.ParsedSession{Cwd: checkout}, sourceCwdResolution: tc.resolved}
		obs, ok := e.projectIdentityObservationForFullParse(pw, s)
		require.True(t, ok)
		require.Equal(t, tc.want, obs.PathExact, tc.name)
	}
}
