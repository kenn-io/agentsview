package sync

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

func TestFullParseDoesNotCertifyStoredCwd(t *testing.T) {
	e := &Engine{machine: "machine"}
	cwd := t.TempDir()
	s := db.Session{ID: "session", Project: "project", Machine: "machine", Cwd: cwd}
	for _, pw := range []pendingWrite{
		{},
		{sess: parser.ParsedSession{Cwd: cwd}, sourceCwdResolution: parser.SourceCwdResolution{State: parser.SourceCwdUnavailable}},
	} {
		obs, ok := e.projectIdentityObservationForFullParse(pw, s)
		require.True(t, ok)
		require.False(t, obs.PathExact)
	}
}
