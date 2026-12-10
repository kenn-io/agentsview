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

// Legacy remote import parses Pi and OMP sessions with a per-parse
// machine-qualified StoredPathResolver, so cross-directory header parents and
// structural subagent parents keep their links.
func TestImporterKeepsPiParentLinks(t *testing.T) {
	database, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "test.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })

	tmp := t.TempDir()
	message := `{"type":"message","id":"u1","timestamp":"2026-01-01T00:00:01Z","message":{"role":"user","content":"remote lineage"}}` + "\n"
	write := func(dir, rel, header string) {
		path := filepath.Join(dir, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(header+"\n"+message), 0o644))
	}

	piRemote := "/home/dev/.pi/agent/sessions"
	piLocal := filepath.Join(tmp, filepath.FromSlash(piRemote), "project")
	write(piLocal, "parent.jsonl", `{"type":"session","id":"parent-header","timestamp":"2026-01-01T00:00:00Z","cwd":"/work/project"}`)
	write(piLocal, "parent/task/run-0/session.jsonl", `{"type":"session","id":"delegated","timestamp":"2026-01-01T00:00:00Z","cwd":"/work/project"}`)
	// Place fork in a subdirectory so sibling lookup cannot satisfy parentSession.
	write(piLocal, "sub/fork.jsonl", `{"type":"session","id":"fork","timestamp":"2026-01-01T00:00:00Z","cwd":"/work/project","parentSession":"`+piRemote+`/project/parent.jsonl"}`)

	ompRemote := "/home/dev/.omp/agent/sessions"
	ompLocal := filepath.Join(tmp, filepath.FromSlash(ompRemote), "project")
	write(ompLocal, "parent.jsonl", `{"type":"session","id":"omp-parent-header","timestamp":"2026-01-01T00:00:00Z","cwd":"/work/project"}`)
	write(ompLocal, "sub/child.jsonl", `{"type":"session","id":"omp-child","timestamp":"2026-01-01T00:00:00Z","cwd":"/work/project","parentSession":"`+ompRemote+`/project/parent.jsonl"}`)

	_, err = Importer{Host: "devbox", DB: database}.ImportExtracted(t.Context(), TargetSet{
		Dirs: map[parser.AgentType][]string{
			parser.AgentPi:  {piRemote},
			parser.AgentOMP: {ompRemote},
		},
	}, tmp)
	require.NoError(t, err)
	for _, tc := range []struct{ id, wantParent, relationship string }{
		{"devbox~pi:delegated", "devbox~pi:parent-header", "subagent"},
		{"devbox~pi:fork", "devbox~pi:parent-header", "fork"},
		{"devbox~omp:omp-child", "devbox~omp:omp-parent-header", ""},
	} {
		session, err := database.GetSessionFull(t.Context(), tc.id)
		require.NoError(t, err)
		require.NotNil(t, session, tc.id)
		require.NotNil(t, session.ParentSessionID, tc.id)
		assert.Equal(t, tc.wantParent, *session.ParentSessionID, tc.id)
		assert.Equal(t, tc.relationship, session.RelationshipType, tc.id)
	}
}
