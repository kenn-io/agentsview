package sessionwrite

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
)

// Two writes for one excluded session id in the same bulk batch must
// skip-cache both sources, not only whichever write used the id last.
func TestWriteBatchBulkSkipCachesEachExcludedSource(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	dir := t.TempDir()
	const sessionID = "gemini:shared"
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: sessionID, Project: "p", Machine: "local", Agent: string(parser.AgentGemini),
	}))
	require.NoError(t, database.DeleteSession(t.Context(), sessionID))

	startedAt := time.Unix(1_700_000_000, 0)
	makeWrite := func(name string) (PendingWrite, string) {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, []byte("{}"), 0o644))
		return PendingWrite{
			Sess: parser.ParsedSession{
				ID: sessionID, Project: "p", Machine: "local",
				Agent: parser.AgentGemini, StartedAt: startedAt, MessageCount: 1,
				File: parser.FileInfo{Path: path, Mtime: 1},
			},
			Msgs: []parser.ParsedMessage{{Role: parser.RoleUser, Content: "m", Timestamp: startedAt}},
		}, path
	}
	first, firstPath := makeWrite("first.json")
	second, secondPath := makeWrite("second.json")

	e := &Writer{DB: database, SkipCache: map[string]int64{}, SkipHashKeys: map[string]string{}}
	outcome := e.WriteBatchBulkWithOutcome([]PendingWrite{first, second}, true)

	assert.Zero(t, outcome.WrittenSessions)
	assert.Equal(t, []bool{true, true}, outcome.Resolved)
	assert.Contains(t, e.SkipCache, firstPath)
	assert.Contains(t, e.SkipCache, secondPath)
}

func TestWriteSessionFullReportsTrashedSessionAsSkipped(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	writer := newTestWriter(t, database, &Writer{Machine: "local"})
	pw := PendingWrite{Sess: parser.ParsedSession{ID: "warp:deleted", Project: "project", Machine: "local", Agent: parser.AgentWarp}}
	require.NoError(t, writer.writeSessionFull(pw))
	require.NoError(t, database.SoftDeleteSession(t.Context(), pw.Sess.ID))
	require.True(t, IsIntentionalSessionSkip(writer.writeSessionFull(pw)))
}

func TestWriteSessionFullPreservesLongerCopy(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	writer := newTestWriter(t, database, &Writer{Machine: "local"})
	pw := PendingWrite{
		Sess: parser.ParsedSession{ID: "pi:copy", Agent: parser.AgentPi, Project: "project", Machine: "local", MessageCount: 2,
			File: parser.FileInfo{Path: filepath.Join(t.TempDir(), "chat.jsonl")}},
		Msgs: []parser.ParsedMessage{{Role: parser.RoleUser, Content: "question"}, {Ordinal: 1, Role: parser.RoleAssistant, Content: "answer"}},
	}
	require.NoError(t, writer.writeSessionFull(pw))
	pw.Sess.File.Path = filepath.Join(t.TempDir(), "chat.jsonl")
	pw.Sess.MessageCount = 1
	pw.Msgs = pw.Msgs[:1]
	require.ErrorIs(t, writer.writeSessionFull(pw), ErrSessionPreserved)
}
