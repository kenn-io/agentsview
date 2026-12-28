package sourcefile

import (
	"os"
	gosync "sync"
	"testing"

	"go.kenn.io/agentsview/internal/archivedb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
)

// The orphan copy leaves out sessions that a parser excluded. Removing the
// rebuilt one as well would lose the session.
func TestRestoreLongerCopiesKeepsExcludedSession(t *testing.T) {
	t.Parallel()
	rebuilt, archive := dbtest.OpenTestDB(t), dbtest.OpenTestDB(t)
	for _, id := range []string{"pi:carried", "pi:excluded"} {
		for path, database := range map[string]*archivedb.DB{"/backup/a.jsonl": rebuilt, "/live/a.jsonl": archive} {
			messages := map[*archivedb.DB]int{rebuilt: 2, archive: 8}[database]
			require.NoError(t, database.UpsertSession(t.Context(), db.Session{
				ID: id, Agent: "pi", Machine: "local", Project: "app", FilePath: &path, MessageCount: messages,
			}))
			require.NoError(t, database.SetSessionDataVersion(t.Context(), id, db.CurrentDataVersion()))
		}
	}
	processor := newTestProcessor(t, rebuilt, testConfig{Machine: "local"})
	processor.Writer.LongerArchived = &gosync.Map{}
	processor.Writer.LongerArchived.Store("pi:carried", nil)
	processor.Writer.LongerArchived.Store("pi:excluded", nil)
	require.NoError(t, processor.RestoreLongerCopies(t.Context(), rebuilt, archive, []string{"pi:excluded"}))

	carried, err := rebuilt.GetSessionFull(t.Context(), "pi:carried")
	require.NoError(t, err)
	assert.Nil(t, carried, "removed for the orphan copy")
	excluded, err := rebuilt.GetSessionFull(t.Context(), "pi:excluded")
	require.NoError(t, err)
	assert.NotNil(t, excluded)
}

// A shorter copy can grow between the read and the note that it lost, and some
// file systems keep times too coarse to show it.
func TestShorterCopyThatGrewAfterReadIsReadAgain(t *testing.T) {
	t.Parallel()
	const id = "0198c0de-0000-7000-8000-000000004719"
	root := t.TempDir()
	path := syncfixture.WritePiCopy(t, root, id, 2)
	read, err := os.Stat(path)
	require.NoError(t, err)
	processor := newTestProcessor(t, dbtest.OpenTestDB(t), testConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentPi: {root}}, Machine: "local",
	})
	lost := sessionwrite.PendingWrite{Sess: parser.ParsedSession{Agent: parser.AgentPi, File: parser.FileInfo{
		Path: path, Size: read.Size(), Mtime: read.ModTime().UnixNano(),
	}}}
	file := parser.DiscoveredFile{Path: path, Agent: parser.AgentPi}

	syncfixture.WritePiCopy(t, root, id, 9)
	require.NoError(t, os.Chtimes(path, read.ModTime(), read.ModTime()))
	processor.Writer.CacheLongerCopyKept(lost)
	assert.False(t, processor.longerCopyKept(file), "grown since the read")

	syncfixture.WritePiCopy(t, root, id, 2)
	require.NoError(t, os.Chtimes(path, read.ModTime(), read.ModTime()))
	processor.Writer.CacheLongerCopyKept(lost)
	assert.True(t, processor.longerCopyKept(file), "unchanged since the read")
}
