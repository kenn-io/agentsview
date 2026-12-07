package remotesync

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

// A legacy remote import parses Pi sessions from the copied tree with the
// import's stored-path resolver, so a header parent named by its remote path
// and a pi-subagents directory parent keep their links and labels.
func TestImporterKeepsPiParentLinks(t *testing.T) {
	database, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "test.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })

	tmp := t.TempDir()
	remoteDir := "/home/dev/.pi/agent/sessions"
	localDir := filepath.Join(tmp, filepath.FromSlash(remoteDir), "project")
	message := `{"type":"message","id":"u1","timestamp":"2026-01-01T00:00:01Z","message":{"role":"user","content":"remote lineage"}}` + "\n"
	write := func(rel, header string) {
		path := filepath.Join(localDir, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(header+"\n"+message), 0o644))
	}
	write("parent.jsonl", `{"type":"session","id":"parent-header","timestamp":"2026-01-01T00:00:00Z","cwd":"/work/project"}`)
	write("parent/task/run-0/session.jsonl", `{"type":"session","id":"delegated","timestamp":"2026-01-01T00:00:00Z","cwd":"/work/project"}`)
	write("fork.jsonl", `{"type":"session","id":"fork","timestamp":"2026-01-01T00:00:00Z","cwd":"/work/project","parentSession":"`+remoteDir+`/project/parent.jsonl"}`)

	_, err = Importer{Host: "devbox", DB: database}.ImportExtracted(t.Context(), TargetSet{
		Dirs: map[parser.AgentType][]string{parser.AgentPi: {remoteDir}},
	}, tmp)
	require.NoError(t, err)
	for _, tc := range []struct{ id, relationship string }{
		{"delegated", "subagent"},
		{"fork", "fork"},
	} {
		session, err := database.GetSessionFull(t.Context(), "devbox~pi:"+tc.id)
		require.NoError(t, err)
		require.NotNil(t, session, tc.id)
		require.NotNil(t, session.ParentSessionID, tc.id)
		assert.Equal(t, "devbox~pi:parent-header", *session.ParentSessionID, tc.id)
		assert.Equal(t, tc.relationship, session.RelationshipType, tc.id)
	}
}
