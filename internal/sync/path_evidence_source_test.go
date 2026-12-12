package sync

import (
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
