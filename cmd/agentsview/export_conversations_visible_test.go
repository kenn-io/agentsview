package main

import (
	"database/sql"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/kit/daemon"
)

func TestExportConversationsVisibleDialogue(t *testing.T) {
	database := dbtest.OpenTestDBAt(t, filepath.Join(testDataDir(t), "sessions.db"))
	insertExportSessionsTestSession(t, database, db.Session{ID: "chat", Project: "sample", Machine: "local", Agent: "sample-agent"})
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{
		{SessionID: "chat", Ordinal: 0, Role: "assistant", SourceUUID: "reply", Content: "[Thinking]\nprivate reasoning\n[/Thinking]\nThe literal [Tool: Read] is an example.", DialogueText: new("The literal [Tool: Read] is an example.")},
		{SessionID: "chat", Ordinal: 1, Role: "assistant", SourceUUID: "old", Content: "Older unclassified content"},
		{SessionID: "chat", Ordinal: 2, Role: "assistant", SourceUUID: "tool-only", Content: "[Tool: Read] arguments", DialogueText: new("")},
	}))
	require.NoError(t, database.Close())
	stdout, _, err := executeExportSessionsCommand(newRootCommand(), "export", "conversations", "changes", "--text-mode", "visible")
	require.NoError(t, err)
	var page struct {
		TextMode   string                  `json:"text_mode"`
		DatabaseID string                  `json:"database_id"`
		Checkpoint string                  `json:"checkpoint"`
		Changes    []db.ConversationChange `json:"changes"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &page))
	assert.Equal(t, "visible", page.TextMode)
	require.Len(t, page.Changes, 3)
	for _, change := range page.Changes {
		stdout, _, err = executeExportSessionsCommand(newRootCommand(), "export", "conversations", "message", "chat", change.MessageID, "--database-id", page.DatabaseID, "--revision", change.Revision, "--text-mode", "visible")
		require.NoError(t, err)
		var body db.ConversationMessage
		require.NoError(t, json.Unmarshal([]byte(stdout), &body))
		switch change.Ordinal {
		case 0:
			require.NotNil(t, body.Text)
			assert.Equal(t, "The literal [Tool: Read] is an example.", *body.Text)
		case 1:
			assert.Equal(t, "visible_text_unavailable", body.Gap)
			assert.Nil(t, body.Text)
		case 2:
			assert.Equal(t, "no_visible_text", body.Gap)
			assert.Nil(t, body.Text)
		}
	}
	stdout, _, err = executeExportSessionsCommand(newRootCommand(), "export", "conversations", "changes", "--checkpoint", page.Checkpoint)
	require.ErrorIs(t, err, db.ErrInvalidCursor)
	assert.Empty(t, stdout)
}

func TestExportConversationsVisibleAntigravity(t *testing.T) {
	const id = "ffffffff-0000-1111-2222-333333333333"
	corpus := filepath.Join("..", "..", "internal", "parser", "testdata", "data-version-corpus", "antigravity-cli")
	dbBytes, err := os.ReadFile(filepath.Join(corpus, "conversations", id+".db"))
	require.NoError(t, err)
	transcriptRel := filepath.Join("brain", id, ".system_generated", "logs", "transcript.jsonl")
	transcriptBytes, err := os.ReadFile(filepath.Join(corpus, transcriptRel))
	require.NoError(t, err)

	for _, agent := range []parser.AgentType{parser.AgentAntigravity, parser.AgentAntigravityCLI} {
		t.Run(string(agent), func(t *testing.T) {
			root := t.TempDir()
			source := filepath.Join(root, "conversations", id+".db")
			require.NoError(t, os.MkdirAll(filepath.Dir(source), 0o755))
			require.NoError(t, os.WriteFile(source, dbBytes, 0o600))
			transcript := filepath.Join(root, transcriptRel)
			require.NoError(t, os.MkdirAll(filepath.Dir(transcript), 0o755))
			require.NoError(t, os.WriteFile(transcript, transcriptBytes, 0o600))

			database := dbtest.OpenTestDBAt(t, filepath.Join(testDataDir(t), "sessions.db"))
			engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{agent: {root}},
				Machine:   "local",
			})
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
			engine.Close()
			require.NoError(t, database.Close())

			stdout, _, err := executeExportSessionsCommand(newRootCommand(), "export", "conversations", "changes", "--text-mode", "visible")
			require.NoError(t, err)
			var page struct {
				TextMode   string                  `json:"text_mode"`
				DatabaseID string                  `json:"database_id"`
				Changes    []db.ConversationChange `json:"changes"`
			}
			require.NoError(t, json.Unmarshal([]byte(stdout), &page))
			assert.Equal(t, "visible", page.TextMode)
			sessionID := string(agent) + ":" + id

			// The corpus fixture has:
			//   - user prompt: "/plan Check the test suite"
			//   - thinking+tool-only planner step (no visible dialogue)
			//   - tool output (paired and dropped)
			//   - system message: "Background task finished." (excluded)
			//   - assistant reply: "All tests pass."
			require.Len(t, page.Changes, 3)
			var texts []string
			var gaps []string
			for _, change := range page.Changes {
				assert.Equal(t, sessionID, change.SessionID)
				assert.NotEqual(t, "visible_text_unavailable", change.Gap)
				stdout, _, err = executeExportSessionsCommand(newRootCommand(), "export", "conversations", "message", sessionID, change.MessageID, "--database-id", page.DatabaseID, "--revision", change.Revision, "--text-mode", "visible")
				require.NoError(t, err)
				var body db.ConversationMessage
				require.NoError(t, json.Unmarshal([]byte(stdout), &body))
				assert.NotEqual(t, "visible_text_unavailable", body.Gap)
				gaps = append(gaps, body.Gap)
				if body.Text != nil {
					texts = append(texts, *body.Text)
				} else {
					texts = append(texts, "")
				}
			}
			assert.Equal(t, []string{"/plan Check the test suite", "", "All tests pass."}, texts)
			assert.Equal(t, []string{"identity_unavailable", "no_visible_text", "identity_unavailable"}, gaps)
		})
	}
}

func TestExportConversationVisibleMessageInitializesPendingProjection(t *testing.T) {
	dir := testDataDir(t)
	path := filepath.Join(dir, "sessions.db")
	database := dbtest.OpenTestDBAt(t, path)
	insertExportSessionsTestSession(t, database, db.Session{ID: "chat", Project: "sample", Machine: "local", Agent: "claude"})
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{SessionID: "chat", Role: "assistant", Content: "Display", DialogueText: new("Archived dialogue"), SourceUUID: "reply"}}))
	page, err := database.ExportConversationChanges(t.Context(), db.ConversationExportOptions{TextMode: "visible"})
	require.NoError(t, err)
	require.Len(t, page.Changes, 1)
	require.NoError(t, database.Close())
	raw, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	_, err = raw.ExecContext(t.Context(), `INSERT INTO archive_metadata(key,value) VALUES ('conversation_visible_backfill_pending','1')`)
	require.NoError(t, err)
	require.NoError(t, raw.Close())
	owner, err := db.OpenDaemonWithProgress(t.Context(), path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, owner.Close()) })
	ping := daemon.NewPingHandler(daemon.PingHandlerOptions{Service: daemonService, Version: "test"})
	var initialized atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/ping" {
			ping.ServeHTTP(w, r)
			return
		}
		if r.URL.Path != "/api/v1/export/conversations/initialize" {
			http.NotFound(w, r)
			return
		}
		_, err := owner.EnsureConversationExportInitialized(r.Context())
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		initialized.Store(true)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(server.Close)
	endpoint := serverEndpoint(t, server)
	writeDaemonRuntimeForTest(t, dir, endpoint.Host, endpoint.Port, "test", false)
	change := page.Changes[0]
	stdout, _, err := executeExportSessionsCommand(newRootCommand(), "export", "conversations", "message", "chat", change.MessageID, "--database-id", page.DatabaseID, "--revision", change.Revision, "--text-mode", "visible")
	require.NoError(t, err)
	assert.True(t, initialized.Load())
	var body db.ConversationMessage
	require.NoError(t, json.Unmarshal([]byte(stdout), &body))
	require.NotNil(t, body.Text)
	assert.Equal(t, "Archived dialogue", *body.Text)
}
