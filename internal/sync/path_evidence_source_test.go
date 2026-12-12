package sync

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

// Only the cwd a Grok source recorded, read as the source recorded it, is
// verified by the source's git root.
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
		s := db.Session{ID: tc.id, Project: "project", Machine: "machine", Agent: "grok", Cwd: tc.storedCwd}
		pw := pendingWrite{
			sess:                parser.ParsedSession{Project: "project", Cwd: tc.parsedCwd, StartCwd: tc.parsedCwd, SourceRootPath: cwd},
			sourceCwdResolution: tc.resolved,
		}
		_, err := e.upsertSessionPendingContentForWrite(t.Context(), pw, s)
		require.NoError(t, err)
		var exact bool
		require.NoError(t, archive.Reader().QueryRow(t.Context(), `SELECT path_exact FROM session_project_identity_snapshots WHERE session_id = ?`, tc.id).Scan(&exact))
		require.Equal(t, tc.want, exact, tc.id)
	}
}
