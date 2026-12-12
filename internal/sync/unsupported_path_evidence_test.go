package sync

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

func TestUnsupportedProviderCheckoutIsUnverified(t *testing.T) {
	root := t.TempDir()
	s := db.Session{ID: "session", Project: "project", Machine: "machine", Agent: "other", Cwd: root}
	pw := pendingWrite{sess: parser.ParsedSession{Cwd: root, StartCwd: root, GitRemote: "https://example.com/org/repo.git"}}
	e := &Engine{machine: "machine"}
	obs, ok := e.projectIdentityObservationForFullParse(pw, s)
	require.True(t, ok)
	assert.False(t, obs.PathExact)
	assert.Equal(t, pw.sess.GitRemote, obs.GitRemote)
}
