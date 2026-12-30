package remotesync

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

// Legacy remote import parses Pi and OMP sessions with a per-parse
// machine-qualified StoredPathResolver, so cross-directory header parents and
// structural subagent parents keep their links.
func TestImporterKeepsPiParentLinks(t *testing.T) {
	database, err := archivedb.Wrap(db.Open(t.Context(), filepath.Join(t.TempDir(), "test.db")))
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

func TestImporterUpgradeReparsesUnchangedPiParentLinks(t *testing.T) {
	const previous = 217
	archivePath := filepath.Join(t.TempDir(), "test.db")
	database, err := archivedb.Wrap(db.OpenIsolated(t.Context(), archivePath))
	require.NoError(t, err)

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
	write(piLocal, "sub/fork.jsonl", `{"type":"session","id":"fork","timestamp":"2026-01-01T00:00:00Z","cwd":"/work/project","parentSession":"`+piRemote+`/project/parent.jsonl"}`)

	ompRemote := "/home/dev/.omp/agent/sessions"
	ompLocal := filepath.Join(tmp, filepath.FromSlash(ompRemote), "project")
	write(ompLocal, "parent.jsonl", `{"type":"session","id":"omp-parent-header","timestamp":"2026-01-01T00:00:00Z","cwd":"/work/project"}`)
	write(ompLocal, "sub/child.jsonl", `{"type":"session","id":"omp-child","timestamp":"2026-01-01T00:00:00Z","cwd":"/work/project","parentSession":"`+ompRemote+`/project/parent.jsonl"}`)

	targets := TargetSet{
		Dirs: map[parser.AgentType][]string{
			parser.AgentPi:  {piRemote},
			parser.AgentOMP: {ompRemote},
		},
	}
	_, err = Importer{Host: "devbox", DB: database}.ImportExtracted(t.Context(), targets, tmp)
	require.NoError(t, err)
	require.NoError(t, database.Close())

	// Model an archive produced by parser version 217 where cross-directory
	// remote parents fell back to the filename stem (Pi) or empty (OMP).
	conn, err := sql.Open("sqlite3", archivePath)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), `UPDATE sessions SET parent_session_id = 'devbox~pi:parent' WHERE id = 'devbox~pi:fork'`)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), `UPDATE sessions SET parent_session_id = NULL WHERE id = 'devbox~omp:omp-child'`)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), `UPDATE sessions SET data_version = ?`, previous)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), `PRAGMA user_version = 217`)
	require.NoError(t, err)
	require.NoError(t, conn.Close())

	require.ElementsMatch(t,
		[]parser.AgentType{parser.AgentPi, parser.AgentOMP, parser.AgentOMO, parser.AgentStepCode, parser.AgentPrimeAgent},
		db.ScopedDataVersionProviders(previous, previous+1),
	)
	_, fullRebuild, _, err := db.ArchiveResyncState(t.Context(), archivePath)
	require.NoError(t, err)
	assert.False(t, fullRebuild, "version 218 must reparse Pi-family sources in place")

	reopened, err := archivedb.Wrap(db.OpenIsolated(t.Context(), archivePath))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })

	_, err = Importer{Host: "devbox", DB: reopened}.ImportExtracted(t.Context(), targets, tmp)
	require.NoError(t, err)

	for _, tc := range []struct{ id, wantParent string }{
		{"devbox~pi:fork", "devbox~pi:parent-header"},
		{"devbox~omp:omp-child", "devbox~omp:omp-parent-header"},
	} {
		session, err := reopened.GetSessionFull(t.Context(), tc.id)
		require.NoError(t, err)
		require.NotNil(t, session, tc.id)
		require.NotNil(t, session.ParentSessionID, tc.id)
		assert.Equal(t, tc.wantParent, *session.ParentSessionID, tc.id)
	}
}
