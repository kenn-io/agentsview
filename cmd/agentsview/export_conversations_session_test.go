package main

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/assets"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
)

func TestExportConversationSessionWritesJSONLines(t *testing.T) {
	database := dbtest.OpenTestDBAt(t, filepath.Join(testDataDir(t), "sessions.db"))
	insertExportSessionsTestSession(t, database, db.Session{
		ID: "chat", Project: "sample", Machine: "local", Agent: "claude", MessageCount: 2, UserMessageCount: 1,
	})
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{
		{SessionID: "chat", Ordinal: 0, Role: "user", Content: "Check the build.", SourceUUID: "ask"},
		{SessionID: "chat", Ordinal: 1, Role: "assistant", Content: "It passes.", SourceUUID: "reply"},
	}))
	require.NoError(t, database.Close())

	// The archive is cold: the command builds its index before reading.
	stdout, stderr, err := executeExportSessionsCommand(newRootCommand(), "export", "conversations", "session", "chat", "--max-bytes", "4")
	require.NoError(t, err)
	assert.Empty(t, stderr)
	lines := strings.Split(strings.TrimSuffix(stdout, "\n"), "\n")
	var types, text []string
	for _, line := range lines {
		var record struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		require.NoError(t, json.Unmarshal([]byte(line), &record), "each line is one JSON record: %s", line)
		types = append(types, record.Type)
		text = append(text, record.Text)
	}
	assert.Equal(t, []string{"header", "message", "text", "text", "text", "text", "message", "text", "text", "text", "trailer"}, types)
	assert.Equal(t, "Check the build.", strings.Join(text[2:6], ""))
	assert.Equal(t, "It passes.", strings.Join(text[7:10], ""))
	assert.JSONEq(t, `{"type":"trailer","messages":2}`, lines[len(lines)-1])
}

func TestExportConversationSessionReportsUnknownSession(t *testing.T) {
	database := dbtest.OpenTestDBAt(t, filepath.Join(testDataDir(t), "sessions.db"))
	require.NoError(t, database.Close())

	stdout, stderr, err := executeExportSessionsCommand(newRootCommand(), "export", "conversations", "session", "missing")
	require.Error(t, err)
	assert.Equal(t, conversationSessionNotFoundExitCode, exitCodeFromError(err))
	assert.Empty(t, stdout)
	assert.JSONEq(t, `{"error":"session_not_found","message":"the archive has no record of this session"}`, stderr)
}

func TestExportConversationSessionImages(t *testing.T) {
	dir := testDataDir(t)
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	insertExportSessionsTestSession(t, database, db.Session{ID: "chat", Project: "sample", Machine: "local", Agent: "claude", MessageCount: 1, UserMessageCount: 1})
	image := []byte("\x89PNG\r\n\x1a\nimage data")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "assets"), 0o700))
	ref, _, err := assets.Put(filepath.Join(dir, "assets"), "image/png", image)
	require.NoError(t, err)
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{SessionID: "chat", Role: "user", Content: "![image](" + ref + ")", SourceUUID: "ask"}}))
	require.NoError(t, database.Close())
	stdout, _, err := executeExportSessionsCommand(newRootCommand(), "export", "conversations", "session", "chat", "--text-mode", "visible", "--images")
	require.NoError(t, err)
	hash := strings.TrimSuffix(strings.TrimPrefix(ref, "asset://"), ".png")
	assert.Contains(t, stdout, `"sha256":"`+hash+`"`)
	assert.Contains(t, stdout, `"media_type":"image/png"`)
	stdout, _, err = executeExportSessionsCommand(newRootCommand(), "export", "conversations", "image", hash)
	require.NoError(t, err)
	assert.Equal(t, string(image), stdout)
}

func TestExportConversationMessageImages(t *testing.T) {
	dir := testDataDir(t)
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	insertExportSessionsTestSession(t, database, db.Session{ID: "chat", Project: "sample", Machine: "local", Agent: "claude", MessageCount: 1, UserMessageCount: 1})
	image := []byte("\x89PNG\r\n\x1a\nimage data")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "assets"), 0o700))
	ref, _, err := assets.Put(filepath.Join(dir, "assets"), "image/png", image)
	require.NoError(t, err)
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{SessionID: "chat", Role: "user", Content: "![image](" + ref + ")", SourceUUID: "ask"}}))
	require.NoError(t, database.Close())
	stdout, _, err := executeExportSessionsCommand(newRootCommand(), "export", "conversations", "changes", "--text-mode", "visible")
	require.NoError(t, err)
	var page db.ConversationExportResult
	require.NoError(t, json.Unmarshal([]byte(stdout), &page))
	require.Len(t, page.Changes, 1)
	change := page.Changes[0]
	stdout, _, err = executeExportSessionsCommand(newRootCommand(), "export", "conversations", "message", "chat", change.MessageID, "--text-mode", "visible", "--revision", change.Revision, "--database-id", page.DatabaseID, "--images")
	require.NoError(t, err)
	var message db.ConversationMessage
	require.NoError(t, json.Unmarshal([]byte(stdout), &message))
	assert.Equal(t, []db.ConversationImage{{SHA256: strings.TrimSuffix(strings.TrimPrefix(ref, "asset://"), ".png"), MediaType: "image/png", ByteSize: int64(len(image))}}, message.Images)
}
