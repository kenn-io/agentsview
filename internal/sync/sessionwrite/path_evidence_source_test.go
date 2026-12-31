package sessionwrite

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
)

// Only a source-recorded cwd is verified.
func TestPendingContentPathEvidence(t *testing.T) {
	t.Parallel()
	archive := dbtest.OpenTestDB(t)
	e := &Writer{DB: archive, Machine: "machine"}
	cwd := t.TempDir()
	for _, tc := range []struct {
		id        string
		agent     string
		parsedCwd string
		storedCwd string
		resolved  parser.SourceCwdResolution
		want      bool
	}{
		{id: "recorded", agent: "claude", parsedCwd: cwd, storedCwd: cwd, want: true},
		{id: "relocated", agent: "claude", parsedCwd: cwd, storedCwd: cwd, resolved: parser.SourceCwdResolution{State: parser.SourceCwdResolved, Path: "/elsewhere"}, want: false},
		{id: "stored", agent: "claude", storedCwd: cwd, want: false},
		{id: "unavailable", agent: "claude", parsedCwd: cwd, storedCwd: cwd, resolved: parser.SourceCwdResolution{State: parser.SourceCwdUnavailable}, want: false},
		{id: "guessed from history", agent: string(parser.AgentAntigravityCLI), parsedCwd: cwd, storedCwd: cwd, want: false},
	} {
		s := db.Session{ID: tc.id, Project: "project", Machine: "machine", Agent: tc.agent, Cwd: tc.storedCwd}
		pw := PendingWrite{
			Sess:                parser.ParsedSession{Project: "project", Cwd: tc.parsedCwd, StartCwd: tc.parsedCwd},
			SourceCwdResolution: tc.resolved,
		}
		_, err := e.upsertSessionPendingContentForWrite(t.Context(), pw, s)
		require.NoError(t, err)
		var exact bool
		require.NoError(t, archive.Reader().QueryRow(t.Context(), `SELECT path_exact FROM session_project_identity_snapshots WHERE session_id = ?`, tc.id).Scan(&exact))
		require.Equal(t, tc.want, exact, tc.id)
	}
}

func TestSourcePathEvidenceThroughSymlink(t *testing.T) {
	t.Parallel()
	checkout, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.Mkdir(filepath.Join(checkout, ".git"), 0o755))
	require.NoError(t, os.Mkdir(filepath.Join(checkout, "nested"), 0o755))
	alias := filepath.Join(t.TempDir(), "checkout")
	require.NoError(t, os.Symlink(checkout, alias))
	for _, agent := range []string{"claude", "codex", "grok", string(parser.AgentAntigravityCLI)} {
		for _, nested := range []bool{false, true} {
			cwd := alias
			if nested {
				cwd = filepath.Join(alias, "nested")
			}
			e := &Writer{Machine: "local"}
			s := db.Session{ID: agent, Project: "project", Machine: "local", Agent: agent, Cwd: cwd}
			pw := PendingWrite{Sess: parser.ParsedSession{Cwd: cwd, SourceRootPath: alias}}
			if agent == string(parser.AgentAntigravityCLI) {
				pw.SourceCwdResolution = parser.SourceCwdResolution{State: parser.SourceCwdResolved, Path: cwd}
			}
			obs, ok := e.projectIdentityObservationForFullParse(t.Context(), pw, s)
			require.True(t, ok)
			require.Equal(t, checkout, obs.RootPath)
			require.True(t, obs.PathExact, "%s nested=%v", agent, nested)
		}
	}
}

func (w *Writer) upsertSessionPendingContentForWrite(ctx context.Context,
	pw PendingWrite,
	s db.Session,
) (bool, error) {
	obs, ok := w.projectIdentityObservationForFullParse(ctx, pw, s)
	if !ok {
		return w.DB.UpsertSessionPendingContent(ctx, s)
	}
	return w.DB.UpsertSessionPendingContentWithProjectIdentity(ctx,
		s, obs, w.snapshotProjectForWrite(ctx, pw, s),
	)
}
