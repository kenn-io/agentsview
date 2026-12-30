package remotesync

import (
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

func TestHTTPAntigravityCLISnapshotIncludesWALChanges(t *testing.T) {
	const id = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	remote := newMirrorTestRemote(t)
	root := remote.dir
	cliRoot := filepath.Join(root, "antigravity-cli")
	conversations := filepath.Join(cliRoot, "conversations")
	require.NoError(t, os.MkdirAll(conversations, 0o700))
	path := filepath.Join(conversations, id+".db")
	writer, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, writer.Close()) })
	writer.SetMaxOpenConns(1)
	for _, statement := range []string{
		"PRAGMA journal_mode=WAL",
		"PRAGMA wal_autocheckpoint=0",
		"CREATE TABLE steps (idx INTEGER PRIMARY KEY, step_type INTEGER, step_payload BLOB)",
	} {
		_, err = writer.ExecContext(t.Context(), statement)
		require.NoError(t, err)
	}
	field := func(num int, value []byte) []byte {
		out := binary.AppendUvarint(nil, uint64(num<<3|2))
		out = binary.AppendUvarint(out, uint64(len(value)))
		return append(out, value...)
	}
	appendMessage := func(idx int, text string) {
		t.Helper()
		// A gemini_coder.Step: type USER_INPUT (14) and
		// user_input (19) -> items (3) -> text (1).
		payload := binary.AppendUvarint([]byte{0x08}, 14)
		payload = append(payload, field(19, field(3, field(1, []byte(text))))...)
		_, err := writer.ExecContext(t.Context(),
			"INSERT INTO steps (idx, step_type, step_payload) VALUES (?, 14, ?)", idx, payload)
		require.NoError(t, err)
	}
	appendMessage(0, "Original user message for the remote fixture")
	geminiPath := filepath.Join(root, "tmp", "project", "chats", "session-fixture.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(geminiPath), 0o700))
	require.NoError(t, os.WriteFile(geminiPath, []byte(
		`{"sessionId":"gemini-fixture","startTime":"2026-09-01T00:00:00Z","messages":[{"type":"user","content":"Unchanged Gemini message","timestamp":"2026-09-01T00:00:00Z"}]}`,
	), 0o600))
	remote.targets.Dirs = map[parser.AgentType][]string{
		parser.AgentGemini:         {root},
		parser.AgentAntigravityCLI: {cliRoot},
	}
	database, hs := newMirrorSync(t, remote, t.TempDir())
	initial, err := hs.Run(t.Context())
	require.NoError(t, err)
	require.Zero(t, initial.Failed)
	require.Equal(t, 2, initial.SessionsSynced)
	sessionID := "devbox~antigravity-cli:" + id
	session, err := database.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, session)
	var schema string
	require.NoError(t, writer.QueryRowContext(t.Context(), "SELECT sql FROM sqlite_schema WHERE name='steps'").Scan(&schema))
	digest := sha256.Sum256([]byte(schema + "\n0\n"))
	assert.Equal(t, fmt.Sprintf("agy-schema:%x", digest[:6]), session.SourceVersion)
	messages, err := database.GetAllMessages(t.Context(), sessionID)
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(t, "Original user message for the remote fixture", messages[0].Content)
	gemini, err := database.GetSessionFull(t.Context(), "devbox~gemini:gemini-fixture")
	require.NoError(t, err)
	require.NotNil(t, gemini)

	mirrorDB := remappedRemotePath(MirrorDir(hs.DataDir, hs.Host), path)
	assert.NoFileExists(t, mirrorDB+"-wal")
	assert.NoFileExists(t, mirrorDB+"-shm")
	for i := range 3 {
		// Local changes to the source WAL index do not change the snapshot.
		mtime := time.Now().Add(time.Duration(i+1) * time.Hour)
		require.NoError(t, os.Chtimes(path+"-shm", mtime, mtime))
		idle, err := hs.Run(t.Context())
		require.NoError(t, err)
		assert.Zero(t, idle.Failed)
		assert.Zero(t, idle.SessionsSynced)
		assert.Zero(t, idle.FilesProcessed)
		assert.Zero(t, idle.FallbackProviders)
		assert.Zero(t, idle.FallbackSources)
	}

	for _, checkpoint := range []bool{false, true} {
		idx := 1
		if checkpoint {
			idx = 2
		}
		appendMessage(idx, "Another user message for the remote fixture")
		changedPath := path + "-wal"
		if checkpoint {
			_, err = writer.ExecContext(t.Context(), "PRAGMA wal_checkpoint(TRUNCATE)")
			require.NoError(t, err)
			changedPath = path
		}
		// Windows can defer metadata updates while the SQLite writer is open.
		mtime := time.Now().Add(time.Duration(idx) * time.Hour)
		require.NoError(t, os.Chtimes(changedPath, mtime, mtime))
		updated, err := hs.Run(t.Context())
		require.NoError(t, err)
		assert.Zero(t, updated.Failed)
		assert.Equal(t, 1, updated.SessionsSynced, "checkpointed=%t", checkpoint)
		assert.Zero(t, updated.FallbackProviders)
		messages, err = database.GetAllMessages(t.Context(), sessionID)
		require.NoError(t, err)
		assert.Len(t, messages, idx+1)
	}
	unchanged, err := database.GetSessionFull(t.Context(), gemini.ID)
	require.NoError(t, err)
	require.NotNil(t, unchanged)
	assert.Equal(t, gemini.LocalModifiedAt, unchanged.LocalModifiedAt,
		"nested Antigravity changes must not rewrite unrelated Gemini sessions")
}
