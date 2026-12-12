package sync

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

func TestPendingContentPathEvidence(t *testing.T) {
	archive := openTestDB(t)
	e := &Engine{db: archive, machine: "machine"}
	cwd := t.TempDir()
	for _, tc := range []struct {
		id        string
		parsedCwd string
		startCwd  string
		resolved  parser.SourceCwdResolution
		want      bool
	}{
		{id: "recorded", parsedCwd: cwd, want: false},
		{id: "relocated", parsedCwd: cwd, startCwd: "/elsewhere", want: false},
		{id: "stored", want: false},
		{id: "unavailable", parsedCwd: cwd, resolved: parser.SourceCwdResolution{State: parser.SourceCwdUnavailable}, want: false},
	} {
		s := db.Session{ID: tc.id, Project: "project", Machine: "machine", Agent: "codex", Cwd: cwd}
		start := tc.startCwd
		if start == "" {
			start = tc.parsedCwd
		}
		pw := pendingWrite{sess: parser.ParsedSession{Project: "project", Cwd: tc.parsedCwd, StartCwd: start}, sourceCwdResolution: tc.resolved}
		_, err := e.upsertSessionPendingContentForWrite(t.Context(), pw, s)
		require.NoError(t, err)
		var exact bool
		require.NoError(t, archive.Reader().QueryRow(t.Context(), `SELECT path_exact FROM session_project_identity_snapshots WHERE session_id = ?`, tc.id).Scan(&exact))
		require.Equal(t, tc.want, exact, tc.id)
	}
}
