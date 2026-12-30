package importer

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/assets"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/webchat"
	"go.kenn.io/agentsview/internal/testjsonl"
)

const testConversationsJSON = `[
  {
    "uuid": "import-test-001",
    "name": "First Chat",
    "summary": "",
    "created_at": "2026-02-01T09:00:00.000000Z",
    "updated_at": "2026-02-01T09:15:00.000000Z",
    "account": {"uuid": "acct-1"},
    "chat_messages": [
      {
        "uuid": "m1",
        "text": "Hello",
        "content": [{"type":"text","text":"Hello"}],
        "sender": "human",
        "created_at": "2026-02-01T09:00:00.000000Z",
        "updated_at": "2026-02-01T09:00:00.000000Z",
        "attachments": [],
        "files": []
      },
      {
        "uuid": "m2",
        "text": "Hi there!",
        "content": [{"type":"text","text":"Hi there!"}],
        "sender": "assistant",
        "created_at": "2026-02-01T09:00:05.000000Z",
        "updated_at": "2026-02-01T09:00:05.000000Z",
        "attachments": [],
        "files": []
      }
    ]
  }
]`

const testConversationsWithAttachmentJSON = `[{
  "uuid": "import-test-002",
  "name": "Attachment Chat",
  "summary": "",
  "created_at": "2026-02-02T09:00:00.000000Z",
  "updated_at": "2026-02-02T09:15:00.000000Z",
  "account": {"uuid":"acct-1"},
  "chat_messages": [
    {
      "uuid":"m1",
      "text":"Can you show me the config?",
      "content":[{"type":"text","text":"Can you show me the config?"}],
      "sender":"human",
      "created_at":"2026-02-02T09:00:00.000000Z",
      "updated_at":"2026-02-02T09:00:00.000000Z",
      "attachments":[],
      "files":[]
    },
    {
      "uuid":"m2",
      "text":"Sure, here it is.",
      "content":[{"type":"text","text":"Sure, here it is."}],
      "sender":"assistant",
      "created_at":"2026-02-02T09:00:05.000000Z",
      "updated_at":"2026-02-02T09:00:05.000000Z",
      "attachments":[
        {
          "file_name":"agent.yaml",
          "extracted_content":"model: claude-3.7\nmode: debug"
        }
      ],
      "files":[]
    }
  ]
}]`

const testConversationsWithoutAttachmentJSON = `[{
  "uuid": "import-test-002",
  "name": "Attachment Chat",
  "summary": "",
  "created_at": "2026-02-02T09:00:00.000000Z",
  "updated_at": "2026-02-02T09:15:00.000000Z",
  "account": {"uuid":"acct-1"},
  "chat_messages": [
    {
      "uuid":"m1",
      "text":"Can you show me the config?",
      "content":[{"type":"text","text":"Can you show me the config?"}],
      "sender":"human",
      "created_at":"2026-02-02T09:00:00.000000Z",
      "updated_at":"2026-02-02T09:00:00.000000Z",
      "attachments":[],
      "files":[]
    },
    {
      "uuid":"m2",
      "text":"Sure, here it is.",
      "content":[{"type":"text","text":"Sure, here it is."}],
      "sender":"assistant",
      "created_at":"2026-02-02T09:00:05.000000Z",
      "updated_at":"2026-02-02T09:00:05.000000Z",
      "attachments":[],
      "files":[]
    }
  ]
}]`

func testDB(t *testing.T) *archivedb.DB {
	t.Helper()
	return dbtest.OpenTestDB(t)
}

func preventChatGPTMessageIDReuse(t *testing.T, d *archivedb.DB) {
	t.Helper()
	// Keep a higher message ID in another session so replacement cannot reuse the original IDs.
	_, err := d.WriteSessionBatchAtomic(t.Context(), []db.SessionBatchWrite{{
		Session:  db.Session{ID: "another-chat", Agent: "chatgpt", Project: "chatgpt"},
		Messages: []db.Message{{SessionID: "another-chat", Ordinal: 0, Role: "assistant", Content: "Another chat"}},
	}})
	require.NoError(t, err)
	messages, err := d.GetAllMessages(t.Context(), "another-chat")
	require.NoError(t, err)
	require.Len(t, messages, 1)
}

func TestImportClaudeAI(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()

	stats, err := ImportClaudeAI(
		ctx, d, strings.NewReader(testConversationsJSON), nil, "workstation",
	)
	require.NoError(t, err)
	assert.Equal(t, 1, stats.Imported)
	assert.Equal(t, 0, stats.Updated)

	s, err := d.GetSession(ctx, "claude-ai:import-test-001")
	require.NoError(t, err)
	require.NotNil(t, s)
	assert.Equal(t, "claude.ai", s.Project)
	assert.Equal(t, "claude-ai", s.Agent)
	assert.Equal(t, "workstation", s.Machine)
	require.NotNil(t, s.DisplayName)
	assert.Equal(t, "First Chat", *s.DisplayName)

	msgs, err := d.GetAllMessages(ctx, "claude-ai:import-test-001")
	require.NoError(t, err)
	assert.Len(t, msgs, 2)
}

// One conversation with an unreadable timestamp is reported by ID and must not
// keep the conversations after it out of the archive.
func TestImportClaudeAIContinuesPastUnreadableConversation(t *testing.T) {
	first := strings.Trim(testConversationsJSON, "[]")
	second := strings.Replace(first, "import-test-001", "broken", 1)
	lastChat := strings.Replace(first, "import-test-001", "after", 1)
	for _, tt := range []struct{ name, date, replacement string }{
		{"empty created_at", `"2026-02-01T09:00:00.000000Z"`, `""`},
		{"numeric created_at", `"2026-02-01T09:00:00.000000Z"`, `123`},
		{"null updated_at", `"2026-02-01T09:15:00.000000Z"`, `null`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := testDB(t)
			broken := strings.Replace(second, tt.date, tt.replacement, 1)
			export := "[" + first + "," + broken + "," + lastChat + "]"
			var last ImportStats
			stats, err := ImportClaudeAI(t.Context(), d, strings.NewReader(export),
				&ImportCallbacks{OnProgress: func(s ImportStats) { last = s }})
			require.NoError(t, err)
			require.Len(t, stats.Refusals, 1)
			assert.Equal(t, ImportStats{
				Imported: 2,
				Errors:   1,
				Refusals: []ImportRefusal{{
					SessionID: "claude-ai:broken", Title: "First Chat",
					Reason: RefusalUnreadable, Detail: stats.Refusals[0].Detail,
				}},
			}, stats)
			assert.Equal(t, ImportStats{Imported: 2, Errors: 1}, last)

			retry, err := ImportClaudeAI(t.Context(), d, strings.NewReader(export), nil)
			require.NoError(t, err)
			assert.Equal(t, ImportStats{Skipped: 2, Errors: 1, Refusals: stats.Refusals}, retry)
		})
	}
}

func TestImportClaudeAICancelAfterUnreadableConversation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, err := ImportClaudeAI(ctx, testDB(t), strings.NewReader(`[{"uuid":"broken","created_at":"bad","chat_messages":[{}]},{}]`),
		&ImportCallbacks{OnProgress: func(ImportStats) { cancel() }})
	require.ErrorIs(t, err, context.Canceled)
}

func TestImportClaudeAICancelBeforeUnreadableConversation(t *testing.T) {
	first := strings.Trim(testConversationsJSON, "[]")
	broken := strings.Replace(first, "import-test-001", "broken", 1)
	broken = strings.Replace(broken, "2026-02-01T09:00:00.000000Z", "", 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stats, err := ImportClaudeAI(ctx, testDB(t), strings.NewReader("["+first+","+broken+"]"),
		&ImportCallbacks{OnProgress: func(ImportStats) { cancel() }})
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, ImportStats{Imported: 1}, stats)
}

func TestImportDuringScopedUpgradeKeepsToolSearch(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "INSERT OR REPLACE INTO stats(key, value) VALUES ('scoped_upgrade_pending', 1)")
		return err
	}))
	_, err := ImportClaudeAI(ctx, d, strings.NewReader(testConversationsJSON), nil)
	require.NoError(t, err)
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "SELECT 1 FROM tool_input_trigram_fts, tool_result_trigram_fts, tool_event_trigram_fts LIMIT 0")
		return err
	}))
}

func TestImportClaudeAI_CancelRestoresSearch(t *testing.T) {
	d := testDB(t)
	require.True(t, d.HasFTS(t.Context()))
	_, err := d.WriteSessionBatchAtomic(t.Context(), []db.SessionBatchWrite{{
		Session:  db.Session{ID: "claude-ai:seeded", Agent: "claude-ai", Project: "claude.ai"},
		Messages: []db.Message{{SessionID: "claude-ai:seeded", Ordinal: 0, Role: "user", Content: "seeduniqueword"}},
	}})
	require.NoError(t, err)

	first := strings.Trim(testConversationsJSON, "[]")
	first = strings.ReplaceAll(first, "Hi there!", "importuniqueword")
	second := strings.ReplaceAll(first, "import-test-001", "import-test-002")
	second = strings.ReplaceAll(second, "importuniqueword", "seconduniqueword")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, err = ImportClaudeAI(ctx, d, strings.NewReader("["+first+","+second+"]"), &ImportCallbacks{
		OnProgress: func(stats ImportStats) {
			if stats.Imported == 1 {
				assert.True(t, d.HasFTS(t.Context()))
				cancel()
			}
		},
	})
	require.ErrorIs(t, err, context.Canceled)
	secondSession, err := d.GetSession(t.Context(), "claude-ai:import-test-002")
	require.NoError(t, err)
	assert.Nil(t, secondSession)
	for word, sessionID := range map[string]string{
		"seeduniqueword":   "claude-ai:seeded",
		"importuniqueword": "claude-ai:import-test-001",
	} {
		page, err := d.Search(t.Context(), db.SearchFilter{Query: word})
		require.NoError(t, err)
		require.Len(t, page.Results, 1)
		assert.Equal(t, sessionID, page.Results[0].SessionID)
	}
}

func TestImportClaudeAIIncludesAttachmentContent(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()

	stats, err := ImportClaudeAI(
		ctx, d, strings.NewReader(testConversationsWithAttachmentJSON), nil,
	)
	require.NoError(t, err)
	assert.Equal(t, 1, stats.Imported)
	assert.Equal(t, 0, stats.Updated)

	msgs, err := d.GetAllMessages(
		ctx, "claude-ai:import-test-002",
	)
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	assert.Equal(t, "Can you show me the config?", msgs[0].Content)
	assert.Equal(t,
		"Sure, here it is.\n\n[Attachment: agent.yaml]\nmodel: claude-3.7\nmode: debug",
		msgs[1].Content,
	)
}

func TestImportClaudeAIReimportRefreshesAttachmentContent(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()

	stats, err := ImportClaudeAI(
		ctx, d, strings.NewReader(testConversationsWithoutAttachmentJSON), nil,
	)
	require.NoError(t, err)
	assert.Equal(t, 1, stats.Imported)

	msgs, err := d.GetAllMessages(
		ctx, "claude-ai:import-test-002",
	)
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	assert.Equal(t, "Sure, here it is.", msgs[1].Content)

	stats, err = ImportClaudeAI(
		ctx, d, strings.NewReader(testConversationsWithAttachmentJSON), nil,
	)
	require.NoError(t, err)
	assert.Equal(t, 0, stats.Imported)
	assert.Equal(t, 1, stats.Updated)
	assert.Equal(t, 0, stats.Skipped)

	msgs, err = d.GetAllMessages(
		ctx, "claude-ai:import-test-002",
	)
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	assert.Equal(t,
		"Sure, here it is.\n\n[Attachment: agent.yaml]\nmodel: claude-3.7\nmode: debug",
		msgs[1].Content,
	)
}

func rejectSessionUpdates(t *testing.T, d *archivedb.DB) {
	t.Helper()
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `CREATE TRIGGER reject_session_updates BEFORE UPDATE ON sessions BEGIN SELECT RAISE(ABORT, 'unexpected session update'); END`)
		return err
	}))
}

func TestImportClaudeAIReimportAutomated(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	export := strings.ReplaceAll(testConversationsJSON, "Hello", "You are a code reviewer. Here is a diff.")
	_, err := ImportClaudeAI(ctx, d, strings.NewReader(export), nil)
	require.NoError(t, err)
	session, err := d.GetSessionFull(ctx, "claude-ai:import-test-001")
	require.NoError(t, err)
	require.True(t, session.IsAutomated)

	rejectSessionUpdates(t, d)
	stats, err := ImportClaudeAI(ctx, d, strings.NewReader(export), nil)
	require.NoError(t, err)
	require.Equal(t, 1, stats.Skipped)
}

func TestImportClaudeAI_ReimportSkipsUnchanged(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()

	_, err := ImportClaudeAI(
		ctx, d, strings.NewReader(testConversationsJSON), nil,
	)
	require.NoError(t, err)

	rejectSessionUpdates(t, d)
	// Re-importing the same file skips conversations whose
	// message count has not changed.
	stats, err := ImportClaudeAI(
		ctx, d, strings.NewReader(testConversationsJSON), nil,
	)
	require.NoError(t, err)
	assert.Equal(t, 0, stats.Imported)
	assert.Equal(t, 0, stats.Updated)
	assert.Equal(t, 1, stats.Skipped)

	// Messages are still intact.
	msgs, err := d.GetAllMessages(
		ctx, "claude-ai:import-test-001",
	)
	require.NoError(t, err)
	assert.Len(t, msgs, 2)
}

func TestImportClaudeAI_PreservesDisplayNameOnReimport(
	t *testing.T,
) {
	d := testDB(t)
	ctx := t.Context()

	_, err := ImportClaudeAI(
		ctx, d, strings.NewReader(testConversationsJSON), nil,
	)
	require.NoError(t, err)

	newName := "My Custom Name"
	err = d.RenameSession(ctx,
		"claude-ai:import-test-001", &newName,
	)
	require.NoError(t, err)

	_, err = ImportClaudeAI(
		ctx, d, strings.NewReader(testConversationsJSON), nil,
	)
	require.NoError(t, err)

	s, err := d.GetSession(ctx, "claude-ai:import-test-001")
	require.NoError(t, err)
	require.NotNil(t, s)
	require.NotNil(t, s.DisplayName)
	assert.Equal(t, "My Custom Name", *s.DisplayName)
}

const testChatGPTConv = `[{
  "id":"cg-1","conversation_id":"cg-1","title":"Test",
  "create_time":1706745600.0,"update_time":1706745660.0,
  "current_node":"n1","mapping":{
    "r":{"id":"r","parent":null,"children":["n1"],
         "message":null},
    "n1":{"id":"n1","parent":"r","children":[],"message":{
      "id":"m1","create_time":1706745600.0,
      "author":{"role":"user","name":null,"metadata":{}},
      "content":{"content_type":"text","parts":["Hello"]},
      "status":"finished_successfully","metadata":{}}}
  }
}]`

func TestImportChatGPT(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "conversations-000.json"),
		[]byte(testChatGPTConv), 0o644,
	))
	assetsDir := filepath.Join(t.TempDir(), "assets")

	stats, err := ImportChatGPT(
		ctx, d, dir, assetsDir, nil, "workstation",
	)
	require.NoError(t, err)
	assert.Equal(t, 1, stats.Imported)
	assert.Equal(t, 0, stats.Skipped)

	s, err := d.GetSession(ctx, "chatgpt:cg-1")
	require.NoError(t, err)
	require.NotNil(t, s)
	assert.Equal(t, "chatgpt.com", s.Project)
	assert.Equal(t, "workstation", s.Machine)
}

func TestImportChatGPTSanitizesParserRows(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()

	longModel := strings.Repeat("m", db.MaxModelLen+16)
	conv := `[{
  "id":"cg-sanitize","conversation_id":"cg-sanitize",
  "title":"Sanitize","create_time":7258118400.0,
  "update_time":7258118460.0,"current_node":"n2",
  "mapping":{
    "r":{"id":"r","parent":null,"children":["n1"],"message":null},
    "n1":{"id":"n1","parent":"r","children":["n2"],"message":{
      "id":"m1","create_time":7258118400.0,
      "author":{"role":"user","name":null,"metadata":{}},
      "content":{"content_type":"text","parts":["Hello\u0000\u001b[31m"]},
      "status":"finished_successfully","metadata":{}}},
    "n2":{"id":"n2","parent":"n1","children":[],"message":{
      "id":"m2","create_time":7258118401.0,
      "author":{"role":"assistant","name":null,"metadata":{}},
      "content":{"content_type":"text","parts":["Hi"]},
      "status":"finished_successfully",
      "metadata":{"model_slug":"` + longModel + `"}}}
  }
}]`

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "conversations-000.json"),
		[]byte(conv), 0o644,
	))
	assetsDir := filepath.Join(t.TempDir(), "assets")

	stats, err := ImportChatGPT(ctx, d, dir, assetsDir, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, stats.Imported)

	s, err := d.GetSession(ctx, "chatgpt:cg-sanitize")
	require.NoError(t, err)
	require.NotNil(t, s)
	assert.Nil(t, s.StartedAt)
	assert.Nil(t, s.EndedAt)

	msgs, err := d.GetAllMessages(ctx, "chatgpt:cg-sanitize")
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	assert.Equal(t, "Hello[31m", msgs[0].Content)
	assert.Empty(t, msgs[0].Timestamp)
	assert.Empty(t, msgs[1].Timestamp)
	assert.Len(t, msgs[1].Model, db.MaxModelLen)
}

func TestUpsertConversationPreservesSessionIdentity(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()

	status, err := upsertConversation(
		ctx,
		d,
		parser.ParseResult{
			Session: parser.ParsedSession{
				ID:               "import-identity-001",
				Project:          "claude.ai",
				Machine:          "workstation",
				Agent:            parser.AgentClaude,
				AgentLabel:       " Claude Code ",
				Entrypoint:       " claude-sdk ",
				FirstMessage:     "hello",
				StartedAt:        time.Unix(1706745600, 0).UTC(),
				EndedAt:          time.Unix(1706745660, 0).UTC(),
				MessageCount:     1,
				UserMessageCount: 1,
			},
			Messages: []parser.ParsedMessage{
				{
					Ordinal:       0,
					Role:          parser.RoleUser,
					Content:       "hello",
					Timestamp:     time.Unix(1706745600, 0).UTC(),
					ContentLength: len("hello"),
				},
			},
		},
		newLazyFTS(ctx, d, nil),
		claudeAIMessages,
		sameMessages,
	)
	require.NoError(t, err)
	assert.Equal(t, importNew, status)

	s, err := d.GetSession(ctx, "import-identity-001")
	require.NoError(t, err)
	require.NotNil(t, s)
	assert.Equal(t, "claude", s.Agent)
	assert.Equal(t, " Claude Code ", s.AgentLabel)
	assert.Equal(t, " claude-sdk ", s.Entrypoint)
}

func TestImportAdvancesLocalModifiedAt(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()

	_, err := ImportClaudeAI(
		ctx, d, strings.NewReader(testConversationsJSON), nil,
	)
	require.NoError(t, err)

	// local_modified_at must be non-NULL after import so incremental PG push
	// picks up session_name changes without relying on file_mtime.
	// In practice this is set by replaceSecretFindingsTx which is called
	// inside ReplaceSessionMessages on every message-replacing import.
	full, err := d.GetSessionFull(ctx, "claude-ai:import-test-001")
	require.NoError(t, err)
	require.NotNil(t, full)
	require.NotNil(t, full.LocalModifiedAt,
		"local_modified_at must be set after import so PG push picks up session_name changes")
}

func TestImportClaudeAIRollsBackFailedSyncMarker(t *testing.T) {
	t.Parallel()
	for name, data := range map[string]string{
		"metadata": testConversationsJSON,
		"messages": strings.ReplaceAll(testConversationsJSON, "Hello", "Good morning"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := testDB(t)
			ctx := t.Context()
			_, err := ImportClaudeAI(ctx, d, strings.NewReader(testConversationsJSON), nil, "original")
			require.NoError(t, err)
			require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `CREATE TRIGGER reject_marker BEFORE UPDATE OF local_modified_at ON sessions
					WHEN NEW.id = 'claude-ai:import-test-001' BEGIN SELECT RAISE(ABORT, 'marker failed'); END`)
				return err
			}))
			stats, err := ImportClaudeAI(ctx, d, strings.NewReader(data), nil, "replacement")
			require.NoError(t, err)
			assert.Equal(t, 1, stats.Errors)
			session, err := d.GetSessionFull(ctx, "claude-ai:import-test-001")
			require.NoError(t, err)
			assert.Equal(t, "original", session.Machine)
		})
	}
}

func TestImportClaudeAIRetryRenameAfterFailedBump(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	_, err := ImportClaudeAI(ctx, d, strings.NewReader(testConversationsJSON), nil)
	require.NoError(t, err)
	const baseline = "2000-01-01T00:00:00.000Z"
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE sessions SET local_modified_at = '2000-01-01T00:00:00.000Z';
			CREATE TRIGGER reject_bump BEFORE UPDATE OF local_modified_at ON sessions
			BEGIN SELECT RAISE(ABORT, 'bump failed'); END`)
		return err
	}))
	renamed := strings.Replace(testConversationsJSON, "First Chat", "New title", 1)
	stats, err := ImportClaudeAI(ctx, d, strings.NewReader(renamed), nil)
	require.NoError(t, err)
	assert.Equal(t, 1, stats.Errors)
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "DROP TRIGGER reject_bump")
		return err
	}))
	stats, err = ImportClaudeAI(ctx, d, strings.NewReader(renamed), nil)
	require.NoError(t, err)
	require.Zero(t, stats.Errors)
	session, err := d.GetSessionFull(ctx, "claude-ai:import-test-001")
	require.NoError(t, err)
	require.Equal(t, "New title", *session.SessionName)
	assert.Greater(t, *session.LocalModifiedAt, baseline)
}

func TestImportClaudeAIRenameBumpsLocalModifiedAt(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()

	// First import — establishes session_name and local_modified_at.
	_, err := ImportClaudeAI(ctx, d, strings.NewReader(testConversationsJSON), nil)
	require.NoError(t, err)

	// Backdate the fixture so the skip-path bump is detectably later without
	// depending on wall-clock scheduling.
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			"UPDATE sessions SET local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now', '-1 second') "+
				"WHERE id = 'claude-ai:import-test-001'")
		return err
	}))

	full1, err := d.GetSessionFull(ctx, "claude-ai:import-test-001")
	require.NoError(t, err)
	require.NotNil(t, full1.LocalModifiedAt)
	t1 := *full1.LocalModifiedAt

	// A title change counts as an update even when the messages are identical.
	renamed := strings.ReplaceAll(testConversationsJSON, `"First Chat"`, `"Renamed Chat"`)
	stats, err := ImportClaudeAI(ctx, d, strings.NewReader(renamed), nil)
	require.NoError(t, err)
	assert.Equal(t, 1, stats.Updated)
	assert.Zero(t, stats.Skipped)

	full2, err := d.GetSessionFull(ctx, "claude-ai:import-test-001")
	require.NoError(t, err)
	require.NotNil(t, full2.LocalModifiedAt)
	t2 := *full2.LocalModifiedAt

	// Incremental PG push needs to pick up the new title.
	assert.Greater(t, t2, t1)

	// Confirm session_name was also updated.
	s, err := d.GetSession(ctx, "claude-ai:import-test-001")
	require.NoError(t, err)
	require.NotNil(t, s.DisplayName)
	assert.Equal(t, "Renamed Chat", *s.DisplayName)
}

func TestImportSetsDisplayName(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()

	stats, err := ImportClaudeAI(
		ctx, d, strings.NewReader(testConversationsJSON), nil,
	)
	require.NoError(t, err)
	assert.Equal(t, 1, stats.Imported)

	s, err := d.GetSession(ctx, "claude-ai:import-test-001")
	require.NoError(t, err)
	require.NotNil(t, s)
	require.NotNil(t, s.DisplayName)
	assert.Equal(t, "First Chat", *s.DisplayName)
}

func TestImportChatGPT_UpdatesSessionNameOnReimport(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "conversations-000.json"),
		[]byte(testChatGPTConv), 0o644,
	))
	assetsDir := filepath.Join(t.TempDir(), "assets")

	// First import.
	_, err := ImportChatGPT(ctx, d, dir, assetsDir, nil)
	require.NoError(t, err)

	// testChatGPTConv has title "Test" and id "cg-1".
	s, err := d.GetSession(ctx, "chatgpt:cg-1")
	require.NoError(t, err)
	require.NotNil(t, s)
	require.NotNil(t, s.DisplayName)
	assert.Equal(t, "Test", *s.DisplayName)

	// Re-import with updated title.
	updated := strings.ReplaceAll(testChatGPTConv, `"title":"Test"`, `"title":"Renamed GPT Session"`)
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "conversations-000.json"),
		[]byte(updated), 0o644,
	))
	stats, err := ImportChatGPT(ctx, d, dir, assetsDir, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, stats.Updated)
	assert.Zero(t, stats.Skipped)

	// session_name must be updated even though messages are skipped.
	s, err = d.GetSession(ctx, "chatgpt:cg-1")
	require.NoError(t, err)
	require.NotNil(t, s.DisplayName)
	assert.Equal(t, "Renamed GPT Session", *s.DisplayName,
		"session_name should be refreshed on ChatGPT re-import")
}

func TestImportChatGPTSanitizesSessionNameOnReimport(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "conversations-000.json"),
		[]byte(testChatGPTConv), 0o644,
	))
	assetsDir := filepath.Join(t.TempDir(), "assets")

	_, err := ImportChatGPT(ctx, d, dir, assetsDir, nil)
	require.NoError(t, err)

	dirty := strings.ReplaceAll(
		testChatGPTConv,
		`"title":"Test"`,
		`"title":"Renamed\u0000\u001b[31m"`,
	)
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "conversations-000.json"),
		[]byte(dirty), 0o644,
	))

	_, err = ImportChatGPT(ctx, d, dir, assetsDir, nil)
	require.NoError(t, err)

	s, err := d.GetSession(ctx, "chatgpt:cg-1")
	require.NoError(t, err)
	require.NotNil(t, s)
	require.NotNil(t, s.DisplayName)
	assert.Equal(t, "Renamed[31m", *s.DisplayName)
}

func TestImportChatGPT_ReimportPreservesExistingFields(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "conversations-000.json"),
		[]byte(testChatGPTConv), 0o644,
	))
	assetsDir := filepath.Join(t.TempDir(), "assets")

	_, err := ImportChatGPT(ctx, d, dir, assetsDir, nil)
	require.NoError(t, err)

	// Capture original fields.
	orig, err := d.GetSession(ctx, "chatgpt:cg-1")
	require.NoError(t, err)
	require.NotNil(t, orig)
	origFirstMsg := orig.FirstMessage
	origStarted := orig.StartedAt
	origEnded := orig.EndedAt
	origMsgCount := orig.MessageCount

	// Re-import with only the title changed.
	renamed := strings.ReplaceAll(testChatGPTConv, `"title":"Test"`, `"title":"New Title"`)
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "conversations-000.json"),
		[]byte(renamed), 0o644,
	))
	_, err = ImportChatGPT(ctx, d, dir, assetsDir, nil)
	require.NoError(t, err)

	after, err := d.GetSession(ctx, "chatgpt:cg-1")
	require.NoError(t, err)
	require.NotNil(t, after)

	// session_name updated.
	require.NotNil(t, after.DisplayName)
	assert.Equal(t, "New Title", *after.DisplayName)

	// All other fields preserved.
	assert.Equal(t, origFirstMsg, after.FirstMessage, "first_message must not change")
	assert.Equal(t, origStarted, after.StartedAt, "started_at must not change")
	assert.Equal(t, origEnded, after.EndedAt, "ended_at must not change")
	assert.Equal(t, origMsgCount, after.MessageCount, "message_count must not change")
}

func TestImportChatGPT_ReimportSkipsUnchanged(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "conversations-000.json"),
		[]byte(testChatGPTConv), 0o644,
	))
	assetsDir := filepath.Join(t.TempDir(), "assets")

	_, err := ImportChatGPT(ctx, d, dir, assetsDir, nil)
	require.NoError(t, err)

	rejectSessionUpdates(t, d)
	stats, err := ImportChatGPT(
		ctx, d, dir, assetsDir, nil,
	)
	require.NoError(t, err)
	assert.Equal(t, 0, stats.Imported)
	assert.Equal(t, 1, stats.Skipped)
}

func TestImportChatGPTAppendsVerifiedHistory(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	dir := t.TempDir()
	path := filepath.Join(dir, "conversations-000.json")
	assetsDir := filepath.Join(t.TempDir(), "assets")
	require.NoError(t, os.WriteFile(path, []byte(testChatGPTConv), 0o644))
	_, err := ImportChatGPT(ctx, d, dir, assetsDir, nil)
	require.NoError(t, err)

	name := "My saved title"
	require.NoError(t, d.RenameSession(ctx, "chatgpt:cg-1", &name))
	before, err := d.GetAllMessages(ctx, "chatgpt:cg-1")
	require.NoError(t, err)
	require.Len(t, before, 1)
	preventChatGPTMessageIDReuse(t, d)
	_, err = d.PinMessage(ctx, "chatgpt:cg-1", before[0].ID, nil)
	require.NoError(t, err)

	appended := testChatGPTConvWithAppend()
	require.NoError(t, os.WriteFile(path, []byte(appended), 0o644))

	stats, err := ImportChatGPT(ctx, d, dir, assetsDir, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, stats.Updated)
	assert.Zero(t, stats.Errors)
	after, err := d.GetAllMessages(ctx, "chatgpt:cg-1")
	require.NoError(t, err)
	require.Len(t, after, 2)
	assert.Equal(t, before[0].ID, after[0].ID)
	assert.Equal(t, before[0].Content, after[0].Content)

	session, err := d.GetSession(ctx, "chatgpt:cg-1")
	require.NoError(t, err)
	require.NotNil(t, session)
	require.NotNil(t, session.DisplayName)
	assert.Equal(t, name, *session.DisplayName)

	pins, err := d.ListPinnedMessages(ctx, "chatgpt:cg-1", "")
	require.NoError(t, err)
	require.Len(t, pins, 1)
	assert.Equal(t, before[0].ID, pins[0].MessageID)

	results, err := d.SearchContent(ctx, db.ContentSearchFilter{
		Pattern: "newly appended answer", Sources: []string{"messages"},
		IncludeOneShot: true, IncludeAutomated: true, Limit: 10,
	})
	require.NoError(t, err)
	require.NotEmpty(t, results.Matches)
	assert.Equal(t, "chatgpt:cg-1", results.Matches[0].SessionID)

	stats, err = ImportChatGPT(ctx, d, dir, assetsDir, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, stats.Skipped)
	assert.Zero(t, stats.Updated)
}

func TestImportChatGPTRejectsShorterOrDivergentHistory(t *testing.T) {
	for _, tc := range []struct {
		name    string
		initial string
		data    string
		reason  RefusalReason
	}{
		{name: "shorter", initial: testChatGPTConvWithAppend(), data: testChatGPTConv, reason: RefusalShorterExport},
		{name: "divergent", initial: testChatGPTConvWithAppend(), data: strings.Replace(testChatGPTConvWithAppend(), `"Hello"`, `"Changed archived message"`, 1), reason: RefusalDiverged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			dir := t.TempDir()
			path := filepath.Join(dir, "conversations-000.json")
			assetsDir := filepath.Join(t.TempDir(), "assets")
			require.NoError(t, os.WriteFile(path, []byte(tc.initial), 0o644))
			_, err := ImportChatGPT(ctx, d, dir, assetsDir, nil)
			require.NoError(t, err)
			before, err := d.GetAllMessages(ctx, "chatgpt:cg-1")
			require.NoError(t, err)
			preventChatGPTMessageIDReuse(t, d)
			require.NoError(t, d.RenameSession(ctx, "chatgpt:cg-1", new("My rename")))

			require.NoError(t, os.WriteFile(path, []byte(tc.data), 0o644))
			stats, err := ImportChatGPT(ctx, d, dir, assetsDir, nil)
			require.NoError(t, err)
			assert.Equal(t, 1, stats.Errors)
			assert.Zero(t, stats.Updated)
			assertImportRefusal(t, stats, "chatgpt:cg-1", tc.reason)
			assert.Equal(t, "My rename", stats.Refusals[0].Title)
			after, err := d.GetAllMessages(ctx, "chatgpt:cg-1")
			require.NoError(t, err)
			assert.Equal(t, before, after)
		})
	}
}

func TestImportChatGPTListsUntitledRefusalByFirstMessage(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	dir := t.TempDir()
	path := filepath.Join(dir, "conversations-000.json")
	assetsDir := filepath.Join(t.TempDir(), "assets")
	untitled := strings.Replace(testChatGPTConvWithAppend(), `"title":"Test"`, `"title":""`, 1)
	require.NoError(t, os.WriteFile(path, []byte(untitled), 0o644))
	_, err := ImportChatGPT(ctx, d, dir, assetsDir, nil)
	require.NoError(t, err)

	edited := strings.Replace(untitled, `"Hello"`, `"Changed archived message"`, 1)
	require.NoError(t, os.WriteFile(path, []byte(edited), 0o644))
	stats, err := ImportChatGPT(ctx, d, dir, assetsDir, nil)
	require.NoError(t, err)
	require.Len(t, stats.Refusals, 1)
	assert.Equal(t, "Hello", stats.Refusals[0].Title)
}

// An export imported before its uploads could be stored keeps
// placeholders; importing it again once they can restores the images in
// place instead of refusing the session as diverged.
func TestImportChatGPTReimportRestoresImages(t *testing.T) {
	t.Parallel()
	for _, document := range []string{"", "report.pdf"} {
		t.Run("image/"+document, func(t *testing.T) {
			t.Parallel()
			checkChatGPTImageRestore(t, document)
		})
	}
}

func checkChatGPTImageRestore(t *testing.T, document string) {
	t.Helper()
	d := testDB(t)
	ctx := t.Context()
	dir := t.TempDir()
	assetsDir := filepath.Join(t.TempDir(), "assets")
	conv := strings.Replace(testChatGPTConv,
		`"content":{"content_type":"text","parts":["Hello"]}`,
		`"content":{"content_type":"multimodal_text","parts":["Hello",{"content_type":"image_asset_pointer","asset_pointer":"sediment://file_0000000000000000000000000000abcd"}]}`,
		1)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "conversations-000.json"), []byte(conv), 0o644))

	// The upload is missing, so the first import stores a placeholder.
	_, err := ImportChatGPT(ctx, d, dir, assetsDir, nil)
	require.NoError(t, err)
	before, err := d.GetAllMessages(ctx, "chatgpt:cg-1")
	require.NoError(t, err)
	require.Len(t, before, 1)
	assert.Contains(t, before[0].Content, parser.ImageUnavailable)
	preventChatGPTMessageIDReuse(t, d)
	_, err = d.PinMessage(ctx, "chatgpt:cg-1", before[0].ID, nil)
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "file_0000000000000000000000000000abcd.dat"),
		[]byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"), 0o644,
	))
	suffix := ""
	if document != "" {
		conv = strings.Replace(conv, `"status":"finished_successfully","metadata":{}`, `"status":"finished_successfully","metadata":{"attachments":[{"name":"`+document+`"}]}`, 1)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "conversations-000.json"), []byte(conv), 0o644))
		suffix = "\n[Attachment: " + document + "]"
	}
	stats, err := ImportChatGPT(ctx, d, dir, assetsDir, nil)
	require.NoError(t, err)
	assert.Zero(t, stats.Errors)
	assert.Empty(t, stats.Refusals)
	assert.Equal(t, 1, stats.Updated)

	after, err := d.GetAllMessages(ctx, "chatgpt:cg-1")
	require.NoError(t, err)
	require.Len(t, after, 1)
	assert.Equal(t, before[0].ID, after[0].ID)
	assert.NotContains(t, after[0].Content, parser.ImageUnavailable)
	assert.Regexp(t, `^Hello\s*!\[image\]\(asset://[0-9a-f]{64}\.png\)$`, strings.TrimSuffix(after[0].Content, suffix))
	assert.True(t, strings.HasSuffix(after[0].Content, suffix))
	assert.Equal(t, len(after[0].Content), after[0].ContentLength)

	pins, err := d.ListPinnedMessages(ctx, "chatgpt:cg-1", "")
	require.NoError(t, err)
	require.Len(t, pins, 1)
	assert.Equal(t, before[0].ID, pins[0].MessageID)

	stats, err = ImportChatGPT(ctx, d, dir, assetsDir, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, stats.Skipped)
	assert.Zero(t, stats.Updated)
}

// chatGPTMarkupConv returns a conversation whose answer is the given text
// part, as JSON string content.
func chatGPTMarkupConv(answer string) string {
	return `[{
  "id":"cg-1","conversation_id":"cg-1","title":"Test",
  "create_time":1706745600.0,"update_time":1706745660.0,
  "current_node":"n2","mapping":{
    "r":{"id":"r","parent":null,"children":["n1"],"message":null},
    "n1":{"id":"n1","parent":"r","children":["n2"],"message":{
      "id":"m1","create_time":1706745600.0,
      "author":{"role":"user","name":null,"metadata":{}},
      "content":{"content_type":"text","parts":["Hello"]},
      "status":"finished_successfully","metadata":{}}},
    "n2":{"id":"n2","parent":"n1","children":[],"message":{
      "id":"m2","create_time":1706745660.0,
      "author":{"role":"assistant","name":null,"metadata":{}},
      "content":{"content_type":"text","parts":[` + answer + `]},
      "status":"finished_successfully","metadata":{}}}
  }
}]`
}

// storeOlderParse rewrites the archived answer as an earlier parser version
// stored it: the export text with its component markup left in.
func storeOlderParse(t *testing.T, d *archivedb.DB, text string) db.Message {
	t.Helper()
	ctx := t.Context()
	session, err := d.GetSession(ctx, "chatgpt:cg-1")
	require.NoError(t, err)
	require.NotNil(t, session)
	messages, err := d.GetAllMessages(ctx, "chatgpt:cg-1")
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(messages), 2)
	messages[1].Content, messages[1].ContentLength = text, len(text)
	_, err = d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
		Session: *session, Messages: messages, ReplaceMessages: true,
	}})
	require.NoError(t, err)
	messages, err = d.GetAllMessages(ctx, "chatgpt:cg-1")
	require.NoError(t, err)
	require.Equal(t, text, messages[1].Content)
	return messages[1]
}

// An archive an earlier parser version wrote holds answers with their
// component markup. Re-importing the same export converts those rows in
// place; an export whose text really changed is still refused.
func TestImportChatGPTReimportConvertsOlderParse(t *testing.T) {
	const raw = `Use <Entity category="software" value="Example Synth"/> now.`
	const rawJSON = `"Use <Entity category=\"software\" value=\"Example Synth\"/> now."`

	for _, tc := range []struct {
		name   string
		stored string
		want   string
		refuse bool
	}{
		{name: "same export text", stored: raw, want: "Use Example Synth now."},
		{name: "completed export text", stored: `Use <Entity category="software" value="Example Synth"/>`, want: "Use Example Synth now."},
		{name: "changed archived prefix", stored: `Use <Entity category="software" value="Another Synth"/>`, refuse: true},
		{name: "changed export text", stored: `Use <Entity value="Another Synth"/> now.`, refuse: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			dir := t.TempDir()
			assetsDir := filepath.Join(t.TempDir(), "assets")
			require.NoError(t, os.WriteFile(filepath.Join(dir, "conversations-000.json"), []byte(chatGPTMarkupConv(rawJSON)), 0o644))
			_, err := ImportChatGPT(ctx, d, dir, assetsDir, nil)
			require.NoError(t, err)

			before := storeOlderParse(t, d, tc.stored)
			preventChatGPTMessageIDReuse(t, d)
			_, err = d.PinMessage(ctx, "chatgpt:cg-1", before.ID, nil)
			require.NoError(t, err)

			stats, err := ImportChatGPT(ctx, d, dir, assetsDir, nil)
			require.NoError(t, err)
			after, err := d.GetAllMessages(ctx, "chatgpt:cg-1")
			require.NoError(t, err)
			require.Len(t, after, 2)
			assert.Equal(t, before.ID, after[1].ID)
			if tc.refuse {
				assertImportRefusal(t, stats, "chatgpt:cg-1", RefusalDiverged)
				assert.Equal(t, "Hello", stats.Refusals[0].Title)
				assert.Equal(t, tc.stored, after[1].Content)
				return
			}
			assert.Empty(t, stats.Refusals)
			assert.Equal(t, 1, stats.Updated)
			assert.Equal(t, tc.want, after[1].Content)
			assert.Equal(t, len(tc.want), after[1].ContentLength)

			pins, err := d.ListPinnedMessages(ctx, "chatgpt:cg-1", "")
			require.NoError(t, err)
			require.Len(t, pins, 1)
			assert.Equal(t, before.ID, pins[0].MessageID)

			results, err := d.SearchContent(ctx, db.ContentSearchFilter{
				Pattern: "Example Synth now", Sources: []string{"messages"},
				IncludeOneShot: true, IncludeAutomated: true, Limit: 10,
			})
			require.NoError(t, err)
			require.NotEmpty(t, results.Matches)

			stats, err = ImportChatGPT(ctx, d, dir, assetsDir, nil)
			require.NoError(t, err)
			assert.Equal(t, 1, stats.Skipped)
		})
	}
}

func TestImportChatGPTReimportKeepsLegacyEmptyReplies(t *testing.T) {
	const id = "chatgpt:cg-1"
	const raw = `Use <Entity value="Example"/> now.`
	const history = `[{
  "id":"cg-1","title":"Test","create_time":1706745600,"update_time":1706745660,
  "current_node":"answer","mapping":{
    "question":{"message":{"id":"q","create_time":1706745600,"author":{"role":"user"},
      "content":{"content_type":"text","parts":["Hello"]}}},
    "recap":{"parent":"question","message":{"id":"r","create_time":null,"author":{"role":"assistant"},
      "content":{"content_type":"reasoning_recap","content":"Thought for 4s"}}},
    "widget":{"parent":"recap","message":{"id":"w","create_time":1706745640,"author":{"role":"assistant"},
      "content":{"content_type":"text","parts":["<svg />"]}}},
    "answer":{"parent":"widget","message":{"id":"a","create_time":1706745660,"author":{"role":"assistant"},
      "content":{"content_type":"text","parts":["Use <Entity value=\"Example\"/> now."]}}},
    "next":{"parent":"answer","message":{"id":"n","create_time":1706745690,"author":{"role":"user"},
      "content":{"content_type":"text","parts":["Another question"]}}},
    "new-recap":{"parent":"next","message":{"id":"nr","create_time":1706745720,"author":{"role":"assistant"},
      "content":{"content_type":"reasoning_recap","content":"Thought for 2s"}}},
    "next-answer":{"parent":"new-recap","message":{"id":"na","create_time":1706745750,"author":{"role":"assistant"},
      "content":{"content_type":"text","parts":["Another answer"]}}}
  }
}]`

	t.Run("usage-only archive", func(t *testing.T) {
		ctx := t.Context()
		d := testDB(t)
		d.SetArchiveContent(config.ArchiveContentUsage)
		_, err := d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
			Session: db.Session{ID: id, Agent: "chatgpt", Project: "chatgpt.com", MessageCount: 4, UserMessageCount: 1},
			Messages: []db.Message{
				{SessionID: id, Ordinal: 0, Role: "user", Content: "Hello"},
				{SessionID: id, Ordinal: 1, Role: "assistant"},
				{SessionID: id, Ordinal: 2, Role: "assistant", Content: "<svg />", Timestamp: "2024-02-01T00:00:40Z"},
				{SessionID: id, Ordinal: 3, Role: "assistant", Content: raw, Timestamp: "2024-02-01T00:01:00Z"},
			},
		}})
		require.NoError(t, err)
		before, err := d.GetAllMessages(ctx, id)
		require.NoError(t, err)
		require.Len(t, before, 3)
		require.Equal(t, 3, before[2].Ordinal)
		preventChatGPTMessageIDReuse(t, d)
		_, err = d.PinMessage(ctx, id, before[2].ID, nil)
		require.NoError(t, err)

		for _, input := range []string{history, strings.Replace(history, `"current_node":"answer"`, `"current_node":"next-answer"`, 1)} {
			result, err := webchat.ParseChatGPTConversation([]byte(strings.Trim(input, "[]")))
			require.NoError(t, err)
			_, err = syncChatGPTConversation(ctx, d, result)
			require.NoError(t, err)
			assert.Empty(t, replacedCopies(t, d, id))
			rows, err := d.GetAllMessages(ctx, id)
			require.NoError(t, err)
			require.GreaterOrEqual(t, len(rows), 3)
			assert.Equal(t, before, rows[:3])
			pins, err := d.ListPinnedMessages(ctx, id, "")
			require.NoError(t, err)
			require.Len(t, pins, 1)
			assert.Equal(t, before[2].ID, pins[0].MessageID)
		}
		rows, err := d.GetAllMessages(ctx, id)
		require.NoError(t, err)
		require.Len(t, rows, 4)
		assert.Equal(t, 5, rows[3].Ordinal)
	})

	ctx := t.Context()
	d := testDB(t)
	_, err := d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
		Session: db.Session{ID: id, Agent: "chatgpt", Project: "chatgpt.com", MessageCount: 4, UserMessageCount: 1},
		Messages: []db.Message{
			{SessionID: id, Ordinal: 0, Role: "user", Content: "Hello", ContentLength: 5, Timestamp: "2024-02-01T00:00:00Z", SourceUUID: "q"},
			{SessionID: id, Ordinal: 1, Role: "assistant"},
			{SessionID: id, Ordinal: 2, Role: "assistant", Content: "<svg />", ContentLength: 7, Timestamp: "2024-02-01T00:00:40Z"},
			{SessionID: id, Ordinal: 3, Role: "assistant", Content: raw, ContentLength: len(raw), Timestamp: "2024-02-01T00:01:00Z"},
		},
	}})
	require.NoError(t, err)
	before, err := d.GetAllMessages(ctx, id)
	require.NoError(t, err)
	require.Len(t, before, 4)
	preventChatGPTMessageIDReuse(t, d)
	for _, row := range before[1:] {
		_, err := d.PinMessage(ctx, id, row.ID, new("Saved note"))
		require.NoError(t, err)
	}

	dir, assets := t.TempDir(), t.TempDir()
	path := filepath.Join(dir, "conversations.json")
	require.NoError(t, os.WriteFile(path, []byte(history), 0o644))
	stats, err := ImportChatGPT(ctx, d, dir, assets, nil)
	require.NoError(t, err)
	assert.Empty(t, stats.Refusals)
	assert.Equal(t, 1, stats.Updated)

	extended := strings.Replace(history, `"current_node":"answer"`, `"current_node":"next-answer"`, 1)
	require.NoError(t, os.WriteFile(path, []byte(extended), 0o644))
	stats, err = ImportChatGPT(ctx, d, dir, assets, nil)
	require.NoError(t, err)
	assert.Empty(t, stats.Refusals)
	assert.Equal(t, 1, stats.Updated)
	stats, err = ImportChatGPT(ctx, d, dir, assets, nil)
	require.NoError(t, err)
	assert.Empty(t, stats.Refusals)
	assert.Equal(t, 1, stats.Skipped)

	result, err := webchat.ParseChatGPTConversation([]byte(strings.Trim(extended, "[]")))
	require.NoError(t, err)
	status, err := syncChatGPTConversation(ctx, d, result)
	require.NoError(t, err)
	assert.Equal(t, importSkipped, status)

	after, err := d.GetAllMessages(ctx, id)
	require.NoError(t, err)
	require.Len(t, after, 6)
	assert.Equal(t, before[0], after[0])
	assert.Equal(t, before[1], after[1])
	assert.Equal(t, before[2].ID, after[2].ID)
	assert.Empty(t, after[2].Content)
	assert.Zero(t, after[2].ContentLength)
	assert.Equal(t, before[3].ID, after[3].ID)
	assert.Equal(t, "Use Example now.", after[3].Content)
	assert.Equal(t, "Another question", after[4].Content)
	assert.Equal(t, "Another answer", after[5].Content)
	session, err := d.GetSession(ctx, id)
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, 6, session.MessageCount)
	assert.Equal(t, 2, session.UserMessageCount)
	pins, err := d.ListPinnedMessages(ctx, id, "")
	require.NoError(t, err)
	require.Len(t, pins, 3)
	assert.ElementsMatch(t, []int64{before[1].ID, before[2].ID, before[3].ID}, []int64{pins[0].MessageID, pins[1].MessageID, pins[2].MessageID})
	assert.Equal(t, new("Saved note"), pins[0].Note)
	assert.Equal(t, new("Saved note"), pins[1].Note)

	assert.Equal(t, new("Saved note"), pins[2].Note)

	changed := strings.Replace(extended, `"Hello"`, `"A changed question"`, 1)
	require.NoError(t, os.WriteFile(path, []byte(changed), 0o644))
	stats, err = ImportChatGPT(ctx, d, dir, assets, nil)
	require.NoError(t, err)
	assertImportRefusal(t, stats, id, RefusalDiverged)
	assert.Equal(t, "Test", stats.Refusals[0].Title)
	rows, err := d.GetAllMessages(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, after, rows)
}

func testChatGPTConvWithAppend() string {
	var conversations []map[string]any
	if err := json.Unmarshal([]byte(testChatGPTConv), &conversations); err != nil {
		panic(err)
	}
	conversation := conversations[0]
	conversation["current_node"] = "n2"
	mapping := conversation["mapping"].(map[string]any)
	mapping["n1"].(map[string]any)["children"] = []any{"n2"}
	mapping["n2"] = map[string]any{
		"id": "n2", "parent": "n1", "children": []any{},
		"message": map[string]any{
			"id": "m2", "create_time": 1706745660.0,
			"author":  map[string]any{"role": "assistant", "name": nil, "metadata": map[string]any{}},
			"content": map[string]any{"content_type": "text", "parts": []any{"A newly appended answer with searchable phrase"}},
			"status":  "finished_successfully", "metadata": map[string]any{},
		},
	}
	encoded, err := json.Marshal(conversations)
	if err != nil {
		panic(err)
	}
	return string(encoded)
}

func TestImportChatGPTReimportComparesStoredForm(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	dir := t.TempDir()
	path := filepath.Join(dir, "conversations-000.json")
	assetsDir := filepath.Join(t.TempDir(), "assets")
	// The control rune is stripped at the storage boundary, so the raw
	// parsed message differs from the archived row.
	data := strings.Replace(testChatGPTConv, `"Hello"`, `"Hel\u0001lo"`, 1)
	require.NoError(t, os.WriteFile(path, []byte(data), 0o644))
	_, err := ImportChatGPT(ctx, d, dir, assetsDir, nil)
	require.NoError(t, err)

	stats, err := ImportChatGPT(ctx, d, dir, assetsDir, nil)
	require.NoError(t, err)
	assert.Zero(t, stats.Errors)
	assert.Equal(t, 1, stats.Skipped)
}

func TestImportChatGPTAppendInvalidatesSignals(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	dir := t.TempDir()
	path := filepath.Join(dir, "conversations-000.json")
	assetsDir := filepath.Join(t.TempDir(), "assets")
	require.NoError(t, os.WriteFile(path, []byte(testChatGPTConv), 0o644))
	_, err := ImportChatGPT(ctx, d, dir, assetsDir, nil)
	require.NoError(t, err)
	score := 42
	require.NoError(t, d.UpdateSessionSignals(ctx, "chatgpt:cg-1", db.SessionSignalUpdate{
		HealthScore:    &score,
		QualitySignals: db.QualitySignals{Version: db.CurrentQualitySignalVersion},
	}))

	require.NoError(t, os.WriteFile(path, []byte(testChatGPTConvWithAppend()), 0o644))
	stats, err := ImportChatGPT(ctx, d, dir, assetsDir, nil)
	require.NoError(t, err)
	require.Equal(t, 1, stats.Updated)

	session, err := d.GetSession(ctx, "chatgpt:cg-1")
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Zero(t, session.QualitySignalVersion)
	assert.Nil(t, session.HealthScore)
}

func TestImportChatGPTUsageArchiveSkipsAppend(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	dir := t.TempDir()
	path := filepath.Join(dir, "conversations-000.json")
	assetsDir := filepath.Join(t.TempDir(), "assets")
	require.NoError(t, os.WriteFile(path, []byte(testChatGPTConv), 0o644))
	_, err := ImportChatGPT(ctx, d, dir, assetsDir, nil)
	require.NoError(t, err)
	d.SetArchiveContent(config.ArchiveContentUsage)
	before, err := d.GetAllMessages(ctx, "chatgpt:cg-1")
	require.NoError(t, err)
	preventChatGPTMessageIDReuse(t, d)

	require.NoError(t, os.WriteFile(path, []byte(testChatGPTConvWithAppend()), 0o644))
	stats, err := ImportChatGPT(ctx, d, dir, assetsDir, nil)
	require.NoError(t, err)
	assert.Zero(t, stats.Errors)
	assert.Zero(t, stats.Updated)
	assert.Equal(t, 1, stats.Skipped)
	after, err := d.GetAllMessages(ctx, "chatgpt:cg-1")
	require.NoError(t, err)
	assert.Equal(t, before, after)
}

// claudeAIConversationWithMessages returns testConversationsJSON trimmed or
// extended to n messages; extra turns get unique text and timestamps.
func claudeAIConversationWithMessages(t *testing.T, n int) string {
	t.Helper()
	var conversations []map[string]any
	require.NoError(t, json.Unmarshal([]byte(testConversationsJSON), &conversations))
	msgs := conversations[0]["chat_messages"].([]any)
	for i := len(msgs); i < n; i++ {
		text := fmt.Sprintf("Appended turn %d", i)
		sender := "human"
		if i%2 == 1 {
			sender = "assistant"
		}
		ts := fmt.Sprintf("2026-02-01T09:0%d:00.000000Z", i)
		msgs = append(msgs, map[string]any{
			"uuid": fmt.Sprintf("m%d", i+1), "text": text,
			"content": []any{map[string]any{"type": "text", "text": text}},
			"sender":  sender, "created_at": ts, "updated_at": ts,
			"attachments": []any{}, "files": []any{},
		})
	}
	conversations[0]["chat_messages"] = msgs[:n]
	encoded, err := json.Marshal(conversations)
	require.NoError(t, err)
	return string(encoded)
}

func TestImportClaudeAIRejectsShorterExport(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	_, err := ImportClaudeAI(ctx, d, strings.NewReader(testConversationsJSON), nil)
	require.NoError(t, err)
	before, err := d.GetAllMessages(ctx, "claude-ai:import-test-001")
	require.NoError(t, err)
	require.Len(t, before, 2)
	require.NoError(t, d.RenameSession(ctx, "claude-ai:import-test-001", new("My rename")))

	stats, err := ImportClaudeAI(ctx, d,
		strings.NewReader(claudeAIConversationWithMessages(t, 1)), nil)
	require.NoError(t, err)
	assert.Equal(t, 1, stats.Errors)
	assert.Zero(t, stats.Updated)
	assertImportRefusal(t, stats, "claude-ai:import-test-001", RefusalShorterExport)
	assert.Equal(t, "My rename", stats.Refusals[0].Title)

	after, err := d.GetAllMessages(ctx, "claude-ai:import-test-001")
	require.NoError(t, err)
	assert.Equal(t, before, after)
	s, err := d.GetSession(ctx, "claude-ai:import-test-001")
	require.NoError(t, err)
	require.NotNil(t, s)
	assert.Equal(t, 2, s.MessageCount)
}

func TestImportClaudeAIAppendKeepsArchivedRows(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	_, err := ImportClaudeAI(ctx, d, strings.NewReader(testConversationsJSON), nil)
	require.NoError(t, err)
	before, err := d.GetAllMessages(ctx, "claude-ai:import-test-001")
	require.NoError(t, err)
	_, err = d.PinMessage(ctx, "claude-ai:import-test-001", before[1].ID, nil)
	require.NoError(t, err)

	stats, err := ImportClaudeAI(ctx, d,
		strings.NewReader(claudeAIConversationWithMessages(t, 4)), nil)
	require.NoError(t, err)
	assert.Equal(t, 1, stats.Updated)
	assert.Zero(t, stats.Errors)

	after, err := d.GetAllMessages(ctx, "claude-ai:import-test-001")
	require.NoError(t, err)
	require.Len(t, after, 4)
	assert.Equal(t, before[0].ID, after[0].ID)
	assert.Equal(t, before[1].ID, after[1].ID)
	pins, err := d.ListPinnedMessages(ctx, "claude-ai:import-test-001", "")
	require.NoError(t, err)
	require.Len(t, pins, 1)
	assert.Equal(t, before[1].ID, pins[0].MessageID)
}

func TestImportClaudeAIReimportComparesStoredForm(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	// The control rune is stripped at the storage boundary, so the raw
	// parsed message differs from the archived row.
	data := strings.Replace(testConversationsJSON,
		`"text": "Hello",`, `"text": "Hel\u0001lo",`, 1)
	data = strings.Replace(data,
		`{"type":"text","text":"Hello"}`, `{"type":"text","text":"Hel\u0001lo"}`, 1)
	_, err := ImportClaudeAI(ctx, d, strings.NewReader(data), nil)
	require.NoError(t, err)

	stats, err := ImportClaudeAI(ctx, d, strings.NewReader(data), nil)
	require.NoError(t, err)
	assert.Zero(t, stats.Errors)
	assert.Zero(t, stats.Updated)
	assert.Equal(t, 1, stats.Skipped)
}

// chatGPTToolNode renders one ChatGPT mapping node. Non-text content types
// carry their text in the "text" field, as code and execution output do.
func chatGPTToolNode(id, parent, child, role, contentType, text string, ts float64) string {
	children := "[]"
	if child != "" {
		children = `["` + child + `"]`
	}
	content := `{"content_type":"text","parts":["` + text + `"]}`
	if contentType != "text" {
		content = `{"content_type":"` + contentType + `","text":"` + text + `"}`
	}
	return `"` + id + `":{"id":"` + id + `","parent":"` + parent +
		`","children":` + children + `,"message":{"id":"m-` + id +
		`","create_time":` + fmt.Sprint(ts) + `,"author":{"role":"` + role +
		`"},"content":` + content +
		`,"status":"finished_successfully","metadata":{}}}`
}

type chatGPTNodeSpec struct{ role, contentType, text string }

// chatGPTChainConv renders one linear conversation "cg-tool" from nodes.
func chatGPTChainConv(chain ...chatGPTNodeSpec) string {
	return chatGPTChainConvID("cg-tool", chain...)
}

// chatGPTChainConvID renders one linear conversation id from nodes.
func chatGPTChainConvID(id string, chain ...chatGPTNodeSpec) string {
	nodes := make([]string, len(chain))
	parent := "r"
	for i, n := range chain {
		node := fmt.Sprintf("n%d", i+1)
		child := ""
		if i+1 < len(chain) {
			child = fmt.Sprintf("n%d", i+2)
		}
		nodes[i] = chatGPTToolNode(node, parent, child, n.role, n.contentType, n.text, float64(1706745600+10*i))
		parent = node
	}
	return `[{"id":"` + id + `","conversation_id":"` + id + `","title":"Tool",` +
		`"create_time":1706745600.0,"update_time":1706745710.0,` +
		`"current_node":"` + parent + `","mapping":{` +
		`"r":{"id":"r","parent":null,"children":["n1"],"message":null},` +
		strings.Join(nodes, ",") + `}}]`
}

// chatGPTToolRunConv is a user turn and an assistant turn whose code run
// has output only when output is non-empty. later adds a user turn and an
// assistant reply after the run.
func chatGPTToolRunConv(output string, later bool) string {
	chain := []chatGPTNodeSpec{
		{"user", "text", "Run print(42)"},
		{"assistant", "text", "Running it."},
		{"tool", "code", "print(42)"},
	}
	if output != "" {
		chain = append(chain, chatGPTNodeSpec{"tool", "execution_output", output})
	}
	if later {
		chain = append(chain,
			chatGPTNodeSpec{"user", "text", "Now print 43"},
			chatGPTNodeSpec{"assistant", "text", "Tuesday answer printed 43"},
		)
	}
	return chatGPTChainConv(chain...)
}

// chatGPTTwoToolRunsConv is two code runs on separate assistant turns; each
// has output only when its output is non-empty.
func chatGPTTwoToolRunsConv(firstOutput, secondOutput string) string {
	chain := []chatGPTNodeSpec{
		{"user", "text", "Run print(41)"},
		{"assistant", "text", "Running it."},
		{"tool", "code", "print(41)"},
	}
	if firstOutput != "" {
		chain = append(chain, chatGPTNodeSpec{"tool", "execution_output", firstOutput})
	}
	chain = append(chain,
		chatGPTNodeSpec{"user", "text", "Run print(42)"},
		chatGPTNodeSpec{"assistant", "text", "Running again."},
		chatGPTNodeSpec{"tool", "code", "print(42)"},
	)
	if secondOutput != "" {
		chain = append(chain, chatGPTNodeSpec{"tool", "execution_output", secondOutput})
	}
	return chatGPTChainConv(chain...)
}

// chatGPTImageOutput is execution output holding an inline image, escaped
// for a JSON string. Blank lines delimit the JSON image section inside the
// code fence the ChatGPT parser adds.
func chatGPTImageOutput(t *testing.T) string {
	t.Helper()
	encoded, err := json.Marshal("\n\n" + `[{"type":"input_image","image_url":"data:image/png;base64,AAEC"}]` + "\n\n")
	require.NoError(t, err)
	return strings.Trim(string(encoded), `"`)
}

func chatGPTTranscriptRevision(t *testing.T, d *archivedb.DB) int {
	t.Helper()
	session, err := d.GetSession(t.Context(), "chatgpt:cg-tool")
	require.NoError(t, err)
	require.NotNil(t, session)
	require.NotNil(t, session.TranscriptRevision)
	rev, err := strconv.Atoi(*session.TranscriptRevision)
	require.NoError(t, err)
	return rev
}

func TestImportChatGPTFillsArchivedToolResult(t *testing.T) {
	for _, tt := range []struct {
		name    string
		archive config.ArchiveContent
		images  config.ToolResultImages
		image   bool
		later   bool
	}{
		{name: "filled and continued", archive: config.ArchiveContentFull, later: true},
		{name: "filled only", archive: config.ArchiveContentFull},
		{name: "transcripts filled and continued", archive: config.ArchiveContentTranscripts, later: true},
		{name: "offload image filled", archive: config.ArchiveContentFull, images: config.ToolResultImagesOffload, image: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := testDB(t)
			d.SetArchiveContent(tt.archive)
			toolAssets := t.TempDir()
			d.SetAssetsDir(toolAssets)
			d.SetToolResultImages(tt.images)
			ctx := t.Context()
			dir := t.TempDir()
			path := filepath.Join(dir, "conversations-000.json")
			assetsDir := t.TempDir()
			output := "42"
			if tt.image {
				output = chatGPTImageOutput(t)
			}

			// Monday: exported while the code run had no output yet.
			require.NoError(t, os.WriteFile(path, []byte(chatGPTToolRunConv("", false)), 0o644))
			stats, err := ImportChatGPT(ctx, d, dir, assetsDir, nil)
			require.NoError(t, err)
			require.Equal(t, 1, stats.Imported)
			before, err := d.GetAllMessages(ctx, "chatgpt:cg-tool")
			require.NoError(t, err)
			require.Len(t, before, 2)
			require.Len(t, before[1].ToolCalls, 1)
			require.Empty(t, before[1].ToolCalls[0].ResultContent)
			require.Zero(t, before[1].ToolCalls[0].ResultContentLength)
			preventChatGPTMessageIDReuse(t, d)
			_, err = d.PinMessage(ctx, "chatgpt:cg-tool", before[1].ID, nil)
			require.NoError(t, err)
			revBefore := chatGPTTranscriptRevision(t, d)

			// Tuesday: the output is filled in, maybe with new turns after it.
			require.NoError(t, os.WriteFile(path, []byte(chatGPTToolRunConv(output, tt.later)), 0o644))
			stats, err = ImportChatGPT(ctx, d, dir, assetsDir, nil)
			require.NoError(t, err)
			assert.Zero(t, stats.Errors)
			assert.Equal(t, 1, stats.Updated)

			after, err := d.GetAllMessages(ctx, "chatgpt:cg-tool")
			require.NoError(t, err)
			want := 2
			if tt.later {
				want = 4
			}
			require.Len(t, after, want)
			assert.Equal(t, before[0].ID, after[0].ID)
			assert.Equal(t, before[1].ID, after[1].ID)
			require.Len(t, after[1].ToolCalls, 1)
			result := after[1].ToolCalls[0]
			switch {
			case tt.image:
				assert.Positive(t, result.ResultContentLength)
				assert.NotContains(t, result.ResultContent, "data:image")
				entries, err := os.ReadDir(toolAssets)
				require.NoError(t, err)
				assert.NotEmpty(t, entries, "the filled image must be offloaded")
			case tt.archive == config.ArchiveContentTranscripts:
				assert.Empty(t, result.ResultContent)
				assert.Equal(t, 10, result.ResultContentLength)
			default:
				assert.Equal(t, "```\n42\n```", result.ResultContent)
				assert.Equal(t, 10, result.ResultContentLength)
			}
			if tt.later {
				assert.Equal(t, "Tuesday answer printed 43", after[3].Content)
			}
			assert.Greater(t, chatGPTTranscriptRevision(t, d), revBefore)

			// The messages API reads through this window with its revision.
			observed := ""
			window, err := d.GetMessagesWindow(ctx, "chatgpt:cg-tool", db.MessageWindow{
				From: new(0), Limit: 10, Asc: true, ObservedRevision: &observed,
			})
			require.NoError(t, err)
			require.Len(t, window, want)
			require.Len(t, window[1].ToolCalls, 1)
			assert.Equal(t, result.ResultContent, window[1].ToolCalls[0].ResultContent)
			assert.Equal(t, result.ResultContentLength, window[1].ToolCalls[0].ResultContentLength)
			assert.Equal(t, strconv.Itoa(chatGPTTranscriptRevision(t, d)), observed)

			pins, err := d.ListPinnedMessages(ctx, "chatgpt:cg-tool", "")
			require.NoError(t, err)
			require.Len(t, pins, 1)
			assert.Equal(t, before[1].ID, pins[0].MessageID)

			// The same export again is unchanged.
			stats, err = ImportChatGPT(ctx, d, dir, assetsDir, nil)
			require.NoError(t, err)
			assert.Zero(t, stats.Errors)
			assert.Equal(t, 1, stats.Skipped)
		})
	}
}

func TestImportChatGPTPolicyChangeBetweenImports(t *testing.T) {
	for _, tt := range []struct {
		name                  string
		firstArchive, archive config.ArchiveContent
		firstImages, images   config.ToolResultImages
		image                 bool
	}{
		{name: "full to transcripts", firstArchive: config.ArchiveContentFull, archive: config.ArchiveContentTranscripts},
		{name: "transcripts to full", firstArchive: config.ArchiveContentTranscripts, archive: config.ArchiveContentFull},
		{name: "offload to keep", firstImages: config.ToolResultImagesOffload, images: config.ToolResultImagesKeep, image: true},
		{name: "offload to drop", firstImages: config.ToolResultImagesOffload, images: config.ToolResultImagesDrop, image: true},
		{name: "keep to offload", firstImages: config.ToolResultImagesKeep, images: config.ToolResultImagesOffload, image: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			dbPath := filepath.Join(t.TempDir(), "test.db")
			coretest.EnsureAt(t, dbPath)
			toolAssets := t.TempDir()
			dir := t.TempDir()
			path := filepath.Join(dir, "conversations-000.json")
			assetsDir := t.TempDir()
			first := "41"
			if tt.image {
				first = chatGPTImageOutput(t)
			}

			// A separate handle per import lets the archive policy loosen,
			// which a single handle refuses.
			d, err := archivedb.Wrap(db.OpenWithArchiveContent(ctx, dbPath, tt.firstArchive))
			require.NoError(t, err)
			d.SetAssetsDir(toolAssets)
			d.SetToolResultImages(tt.firstImages)
			require.NoError(t, os.WriteFile(path, []byte(chatGPTTwoToolRunsConv(first, "")), 0o644))
			stats, err := ImportChatGPT(ctx, d, dir, assetsDir, nil)
			require.NoError(t, err)
			require.Equal(t, 1, stats.Imported)
			before, err := d.GetAllMessages(ctx, "chatgpt:cg-tool")
			require.NoError(t, err)
			require.Len(t, before, 4)
			require.Positive(t, before[1].ToolCalls[0].ResultContentLength)
			require.Zero(t, before[3].ToolCalls[0].ResultContentLength)
			preventChatGPTMessageIDReuse(t, d)
			require.NoError(t, d.Close())

			d, err = archivedb.Wrap(db.OpenWithArchiveContent(ctx, dbPath, tt.archive))
			require.NoError(t, err)
			t.Cleanup(func() { d.Close() })
			d.SetAssetsDir(toolAssets)
			d.SetToolResultImages(tt.images)

			stats, err = ImportChatGPT(ctx, d, dir, assetsDir, nil)
			require.NoError(t, err)
			assert.Zero(t, stats.Errors)
			if tt.firstArchive == config.ArchiveContentTranscripts && tt.archive == config.ArchiveContentFull {
				require.Equal(t, 1, stats.Updated)
				before[1].ToolCalls[0].InputJSON = `{"command":"print(41)"}`
				stats, err = ImportChatGPT(ctx, d, dir, assetsDir, nil)
				require.NoError(t, err)
			}
			assert.Equal(t, 1, stats.Skipped, "an unchanged export must be skipped after any missing programs are filled")

			require.NoError(t, os.WriteFile(path, []byte(chatGPTTwoToolRunsConv(first, "42")), 0o644))
			stats, err = ImportChatGPT(ctx, d, dir, assetsDir, nil)
			require.NoError(t, err)
			assert.Zero(t, stats.Errors)
			assert.Equal(t, 1, stats.Updated)

			after, err := d.GetAllMessages(ctx, "chatgpt:cg-tool")
			require.NoError(t, err)
			require.Len(t, after, 4)
			for i := range before {
				assert.Equal(t, before[i].ID, after[i].ID)
			}
			assert.Equal(t, before[1].ToolCalls, after[1].ToolCalls, "unfilled rows must keep their stored results")
			assert.Equal(t, 10, after[3].ToolCalls[0].ResultContentLength)
		})
	}
}

func TestImportChatGPTFillKeepsCompletedSiblingCall(t *testing.T) {
	conv := func(second string) string {
		chain := []chatGPTNodeSpec{
			{"user", "text", "Run two cells"},
			{"assistant", "text", "Running both."},
			{"tool", "code", "print(41)"},
			{"tool", "execution_output", "41"},
			{"tool", "code", "print(42)"},
		}
		if second != "" {
			chain = append(chain, chatGPTNodeSpec{"tool", "execution_output", second})
		}
		return chatGPTChainConv(chain...)
	}
	d := testDB(t)
	ctx := t.Context()
	dir := t.TempDir()
	path := filepath.Join(dir, "conversations-000.json")
	assetsDir := t.TempDir()
	require.NoError(t, os.WriteFile(path, []byte(conv("")), 0o644))
	_, err := ImportChatGPT(ctx, d, dir, assetsDir, nil)
	require.NoError(t, err)
	before, err := d.GetAllMessages(ctx, "chatgpt:cg-tool")
	require.NoError(t, err)
	require.Len(t, before, 2)
	require.Len(t, before[1].ToolCalls, 2)
	require.Equal(t, "```\n41\n```", before[1].ToolCalls[0].ResultContent)
	d.SetArchiveContent(config.ArchiveContentTranscripts)

	require.NoError(t, os.WriteFile(path, []byte(conv("42")), 0o644))
	stats, err := ImportChatGPT(ctx, d, dir, assetsDir, nil)
	require.NoError(t, err)
	assert.Zero(t, stats.Errors)
	assert.Equal(t, 1, stats.Updated)

	after, err := d.GetAllMessages(ctx, "chatgpt:cg-tool")
	require.NoError(t, err)
	require.Len(t, after, 2)
	require.Len(t, after[1].ToolCalls, 2)
	assert.Equal(t, before[1].ToolCalls[0], after[1].ToolCalls[0], "the completed call must keep its stored result")
	assert.Empty(t, after[1].ToolCalls[1].ResultContent)
	assert.Equal(t, 10, after[1].ToolCalls[1].ResultContentLength)
}

func TestImportChatGPTKeepsCompletedToolResult(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	dir := t.TempDir()
	path := filepath.Join(dir, "conversations-000.json")
	assetsDir := t.TempDir()
	require.NoError(t, os.WriteFile(path, []byte(chatGPTToolRunConv("42", false)), 0o644))
	_, err := ImportChatGPT(ctx, d, dir, assetsDir, nil)
	require.NoError(t, err)
	before, err := d.GetAllMessages(ctx, "chatgpt:cg-tool")
	require.NoError(t, err)
	require.Len(t, before, 2)
	preventChatGPTMessageIDReuse(t, d)

	// A result that changed from one value to another keeps the archived one.
	require.NoError(t, os.WriteFile(path, []byte(chatGPTToolRunConv("4242", true)), 0o644))
	stats, err := ImportChatGPT(ctx, d, dir, assetsDir, nil)
	require.NoError(t, err)
	assert.Zero(t, stats.Errors)
	assert.Equal(t, 1, stats.Updated)

	after, err := d.GetAllMessages(ctx, "chatgpt:cg-tool")
	require.NoError(t, err)
	require.Len(t, after, 4)
	assert.Equal(t, before, after[:2])
	assert.Equal(t, "```\n42\n```", after[1].ToolCalls[0].ResultContent)
	assert.Equal(t, "Tuesday answer printed 43", after[3].Content)
}

func TestImportChatGPTComparesToolCallStructure(t *testing.T) {
	user := chatGPTNodeSpec{"user", "text", "Run print(42)"}
	asst := chatGPTNodeSpec{"assistant", "text", "Running it."}
	code := chatGPTNodeSpec{"tool", "code", "print(42)"}
	search := chatGPTNodeSpec{"tool", "tether_quote", "A quote"}
	later := []chatGPTNodeSpec{{"user", "text", "Now print 43"}, {"assistant", "text", "Printed 43"}}
	for _, tt := range []struct {
		name     string
		initial  string
		data     string
		category string
		accepted bool
	}{
		{name: "renamed call", initial: chatGPTChainConv(user, asst, code), data: chatGPTChainConv(user, asst, search)},
		{name: "changed category", initial: chatGPTChainConv(user, asst, code), data: chatGPTChainConv(user, asst, code), category: "Changed"},
		{name: "fewer calls", initial: chatGPTChainConv(user, asst, code, code), data: chatGPTChainConv(user, asst, code)},
		{name: "extra call on last archived message", initial: chatGPTChainConv(user, asst, code), data: chatGPTChainConv(append([]chatGPTNodeSpec{user, asst, code, search}, later...)...), accepted: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			dir := t.TempDir()
			path := filepath.Join(dir, "conversations-000.json")
			assetsDir := t.TempDir()
			require.NoError(t, os.WriteFile(path, []byte(tt.initial), 0o644))
			_, err := ImportChatGPT(ctx, d, dir, assetsDir, nil)
			require.NoError(t, err)
			if tt.category != "" {
				// The parser derives the category from the name, so the
				// archived row stands in for a category the export changed.
				require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx,
						"UPDATE tool_calls SET category = ? WHERE session_id = 'chatgpt:cg-tool'",
						tt.category)
					return err
				}))
			}
			before, err := d.GetAllMessages(ctx, "chatgpt:cg-tool")
			require.NoError(t, err)
			preventChatGPTMessageIDReuse(t, d)
			require.Len(t, before, 2)
			require.NotEmpty(t, before[1].ToolCalls)

			require.NoError(t, os.WriteFile(path, []byte(tt.data), 0o644))
			stats, err := ImportChatGPT(ctx, d, dir, assetsDir, nil)
			require.NoError(t, err)
			after, err := d.GetAllMessages(ctx, "chatgpt:cg-tool")
			require.NoError(t, err)
			if !tt.accepted {
				assert.Equal(t, 1, stats.Errors)
				assert.Zero(t, stats.Updated)
				assert.Equal(t, before, after)
				return
			}
			assert.Zero(t, stats.Errors)
			assert.Equal(t, 1, stats.Updated)
			require.Len(t, after, 4)
			assert.Equal(t, before, after[:2], "archived calls must stay as stored")
			assert.Equal(t, "Printed 43", after[3].Content)
		})
	}
}

func TestImportChatGPTSkipsTrashedSession(t *testing.T) {
	for _, tt := range []struct {
		name string
		data string
	}{
		{name: "unchanged", data: chatGPTToolRunConv("", false)},
		{name: "appended", data: chatGPTToolRunConv("", true)},
		{name: "filled", data: chatGPTToolRunConv("42", true)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			dir := t.TempDir()
			path := filepath.Join(dir, "conversations-000.json")
			assetsDir := t.TempDir()
			require.NoError(t, os.WriteFile(path, []byte(chatGPTToolRunConv("", false)), 0o644))
			_, err := ImportChatGPT(ctx, d, dir, assetsDir, nil)
			require.NoError(t, err)
			require.NoError(t, d.SoftDeleteSession(ctx, "chatgpt:cg-tool"))

			require.NoError(t, os.WriteFile(path, []byte(tt.data), 0o644))
			stats, err := ImportChatGPT(ctx, d, dir, assetsDir, nil)
			require.NoError(t, err)
			assert.Zero(t, stats.Errors)
			assert.Zero(t, stats.Updated)
			assert.Equal(t, 1, stats.Skipped)
			assert.Empty(t, stats.Refusals)
			full, err := d.GetSessionFull(ctx, "chatgpt:cg-tool")
			require.NoError(t, err)
			require.NotNil(t, full)
			assert.NotNil(t, full.DeletedAt, "the session must stay trashed")
		})
	}
}

// failFillStore fails the batch write just before it commits.
type failFillStore struct{ *archivedb.DB }

func (s failFillStore) WriteSessionBatchAtomic(
	ctx context.Context, writes []db.SessionBatchWrite,
	_ ...func() error,
) (db.SessionBatchResult, error) {
	return s.DB.WriteSessionBatchAtomic(ctx, writes, func() error {
		return errors.New("commit failed")
	})
}

func TestImportChatGPTFailedFillKeepsSessionRow(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	dir := t.TempDir()
	path := filepath.Join(dir, "conversations-000.json")
	assetsDir := t.TempDir()

	require.NoError(t, os.WriteFile(path, []byte(chatGPTToolRunConv("", false)), 0o644))
	_, err := ImportChatGPT(ctx, d, dir, assetsDir, nil)
	require.NoError(t, err)
	beforeMsgs, err := d.GetAllMessages(ctx, "chatgpt:cg-tool")
	require.NoError(t, err)
	require.Len(t, beforeMsgs, 2)
	preventChatGPTMessageIDReuse(t, d)
	_, err = d.PinMessage(ctx, "chatgpt:cg-tool", beforeMsgs[1].ID, nil)
	require.NoError(t, err)
	before, err := d.GetSession(ctx, "chatgpt:cg-tool")
	require.NoError(t, err)
	require.NotNil(t, before)

	renamed := strings.Replace(chatGPTToolRunConv("42", true), `"title":"Tool"`, `"title":"Tool renamed"`, 1)
	require.NoError(t, os.WriteFile(path, []byte(renamed), 0o644))
	stats, _ := ImportChatGPT(ctx, failFillStore{d}, dir, assetsDir, nil)
	assert.Equal(t, 1, stats.Errors)
	assertImportRefusal(t, stats, "chatgpt:cg-tool", RefusalTransient)
	assert.Equal(t, "Tool", stats.Refusals[0].Title)

	after, err := d.GetSession(ctx, "chatgpt:cg-tool")
	require.NoError(t, err)
	assert.Equal(t, before, after)
	name, found, err := d.GetSessionName(ctx, "chatgpt:cg-tool")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "Tool", name, "a failed fill must keep the old title")
	afterMsgs, err := d.GetAllMessages(ctx, "chatgpt:cg-tool")
	require.NoError(t, err)
	assert.Equal(t, beforeMsgs, afterMsgs)
	pins, err := d.ListPinnedMessages(ctx, "chatgpt:cg-tool", "")
	require.NoError(t, err)
	require.Len(t, pins, 1)
	assert.Equal(t, beforeMsgs[1].ID, pins[0].MessageID)

	// A later import of the same export fills the result in.
	stats, err = ImportChatGPT(ctx, d, dir, assetsDir, nil)
	require.NoError(t, err)
	assert.Zero(t, stats.Errors)
	assert.Equal(t, 1, stats.Updated)
	assert.Empty(t, stats.Refusals)
}

func TestImportChatGPTReimportLegacyRows(t *testing.T) {
	for _, legacy := range []bool{true, false} {
		t.Run(fmt.Sprintf("legacy=%t", legacy), func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			id := "chatgpt:" + chatGPTSyncID
			var stats ImportStats
			var err error
			var body, detail, legacyDetail string
			details := 0
			if legacy {
				id = "chatgpt:cg-tool"
				// Seed the row shape written before source identities were archived.
				_, err = d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
					Session: db.Session{ID: id, Agent: "chatgpt", Project: "ChatGPT", Machine: "web"},
					Messages: []db.Message{
						{SessionID: id, Ordinal: 0, Role: "user", Content: "Question", ContentLength: 8, Timestamp: "2024-02-01T00:00:00Z"},
						{SessionID: id, Ordinal: 1, Role: "assistant", Content: "Answer", ContentLength: 6, Timestamp: "2024-02-01T00:00:10Z", Model: "old-model"},
					},
				}})
				require.NoError(t, err)
			} else {
				legacyDetail = chatGPTSyncDetail(1706745710, false, "Question")
				detail = strings.ReplaceAll(legacyDetail, `"metadata":{}`, `"metadata":{"model_slug":"gpt-4o"}`)
				stats, err = syncChatGPT(ctx, d, chatGPTSyncFetch(t, "1706745710", legacyDetail, &details), BrowserSyncOptions{}, nil)
				require.NoError(t, err)
				require.Equal(t, 1, stats.Imported)
			}
			before, err := d.GetAllMessages(ctx, id)
			require.NoError(t, err)
			require.Len(t, before, 2)
			preventChatGPTMessageIDReuse(t, d)
			_, err = d.PinMessage(ctx, id, before[1].ID, new("Saved answer"))
			require.NoError(t, err)
			wantModel := "old-model"
			if legacy {
				body = chatGPTChainConv(chatGPTNodeSpec{"user", "text", "Question"}, chatGPTNodeSpec{"assistant", "text", "Answer"})
				body = strings.ReplaceAll(body, `"metadata":{}`, `"metadata":{"model_slug":"gpt-4o"}`)
			} else {
				require.Empty(t, before[1].Model)
				modelDir, modelCleanup, err := ExtractZip(createTestZip(t, map[string]string{"conversations.json": "[" + detail + "]"}))
				require.NoError(t, err)
				defer modelCleanup()
				stats, err = ImportChatGPT(ctx, d, modelDir, t.TempDir(), nil)
				require.NoError(t, err)
				assert.Equal(t, 1, stats.Updated)
				assert.Zero(t, stats.Skipped)
				filled, err := d.GetAllMessages(ctx, id)
				require.NoError(t, err)
				require.Len(t, filled, 2)
				assert.Equal(t, "gpt-4o", filled[1].Model)
				assert.Equal(t, before[1].SourceUUID, filled[1].SourceUUID)
				detail = strings.Replace(detail, `"update_time":1706745710`, `"update_time":1706745720`, 1)
				_, err = syncChatGPT(ctx, d, chatGPTSyncFetch(t, "1706745720", detail, &details), BrowserSyncOptions{}, nil)
				require.NoError(t, err)
				synced, err := d.GetAllMessages(ctx, id)
				require.NoError(t, err)
				require.Len(t, synced, 2)
				require.Equal(t, "gpt-4o", synced[1].Model)

				body = "[" + legacyDetail + "]"
				wantModel = "gpt-4o"
			}
			dir, cleanup, err := ExtractZip(createTestZip(t, map[string]string{"conversations.json": body}))
			require.NoError(t, err)
			defer cleanup()
			if legacy {
				// The first re-import fills in the missing title.
				stats, err = ImportChatGPT(ctx, d, dir, t.TempDir(), nil)
				require.NoError(t, err)
				assert.Equal(t, ImportStats{Updated: 1}, stats)
			}
			stats, err = ImportChatGPT(ctx, d, dir, t.TempDir(), nil)
			require.NoError(t, err)
			assert.Equal(t, ImportStats{Skipped: 1}, stats)
			after, err := d.GetAllMessages(ctx, id)
			require.NoError(t, err)
			require.Len(t, after, 2)
			for i := range after {
				assert.Equal(t, before[i].ID, after[i].ID)
				if legacy {
					assert.Empty(t, after[i].SourceUUID)
					assert.Empty(t, after[i].SourceParentUUID)
				}
			}
			assert.Empty(t, after[0].Model)
			assert.Equal(t, wantModel, after[1].Model)
			pins, err := d.ListPinnedMessages(ctx, id, "")
			require.NoError(t, err)
			require.Len(t, pins, 1)
			assert.Equal(t, before[1].ID, pins[0].MessageID)
			assert.Equal(t, new("Saved answer"), pins[0].Note)
		})
	}
}

func TestImportChatGPTReimportRestoresExportImage(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	dir := t.TempDir()
	for name, data := range testjsonl.ChatGPTImageExport() {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(data), 0o644))
	}
	assetsDir := filepath.Join(t.TempDir(), "assets")
	_, err := ImportChatGPT(ctx, d, dir, assetsDir, nil)
	require.NoError(t, err)
	entries, err := os.ReadDir(assetsDir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.NoError(t, os.Remove(filepath.Join(assetsDir, entries[0].Name())))

	stats, err := ImportChatGPT(ctx, d, dir, assetsDir, nil)
	require.NoError(t, err)
	assert.Zero(t, stats.Errors)
	assert.Equal(t, 1, stats.Skipped)
	restored, err := os.ReadDir(assetsDir)
	require.NoError(t, err)
	assert.Len(t, restored, 1, "an unchanged re-import copies the export image again")
}

func TestImportStatsRecord(t *testing.T) {
	var stats ImportStats
	stats.record("a", importNew, nil, "")
	stats.record("b", importUpdated, nil, "")
	stats.record("c", importSkipped, nil, "")
	assert.Equal(t, ImportStats{Imported: 1, Updated: 1, Skipped: 1}, stats)

	diskFull := errors.New("disk full")
	for _, tc := range []struct {
		name string
		err  error
		want RefusalReason
	}{
		{name: "tagged diverged", err: refuse(RefusalDiverged, errors.New("export history diverges from the archived messages")), want: RefusalDiverged},
		{name: "tagged shorter", err: refuse(RefusalShorterExport, errors.New("export has 1 messages, archive has 2")), want: RefusalShorterExport},
		{name: "trashed", err: fmt.Errorf("upserting session: %w", db.ErrSessionTrashed), want: RefusalTrashed},
		{name: "storage shorten", err: fmt.Errorf("writing session: %w", &db.SessionWouldShortenError{SessionID: "s", ExistingMessages: 2, IncomingMessages: 1}), want: RefusalShorterExport},
		{name: "untagged", err: diskFull, want: RefusalTransient},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stats ImportStats
			stats.record("s1", importNew, tc.err, "")
			assert.Equal(t, ImportStats{Errors: 1, Refusals: []ImportRefusal{{SessionID: "s1", Reason: tc.want, Detail: tc.err.Error()}}}, stats)
		})
	}

	tagged := refuse(RefusalDiverged, diskFull)
	assert.Equal(t, diskFull.Error(), tagged.Error())
	assert.ErrorIs(t, tagged, diskFull)
}

func TestImportClaudeAIReportsTrashedSession(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	_, err := ImportClaudeAI(ctx, d, strings.NewReader(testConversationsJSON), nil)
	require.NoError(t, err)
	require.NoError(t, d.SoftDeleteSession(ctx, "claude-ai:import-test-001"))

	stats, err := ImportClaudeAI(ctx, d, strings.NewReader(testConversationsJSON), nil)
	require.NoError(t, err)
	assert.Equal(t, 1, stats.Errors)
	assert.Zero(t, stats.Skipped)
	assertImportRefusal(t, stats, "claude-ai:import-test-001", RefusalTrashed)
	assert.Equal(t, "First Chat", stats.Refusals[0].Title)
	full, err := d.GetSessionFull(ctx, "claude-ai:import-test-001")
	require.NoError(t, err)
	require.NotNil(t, full)
	assert.NotNil(t, full.DeletedAt, "the session must stay trashed")
}

// chatGPTLongTextConv is a user turn holding text and an assistant reply.
func chatGPTLongTextConv(text string) string {
	return chatGPTChainConv(
		chatGPTNodeSpec{"user", "text", text},
		chatGPTNodeSpec{"assistant", "text", "Noted."},
	)
}

func TestImportChatGPTExtendsTruncatedText(t *testing.T) {
	full := strings.Repeat("lorem ipsum ", 50) + "zephyrquill closing words"
	cut := full[:500]
	require.Greater(t, strings.Index(full, "zephyrquill"), 500)
	firstStamp := `"m-n1","create_time":` + fmt.Sprint(float64(1706745600))
	shiftedStamp := strings.Replace(chatGPTLongTextConv(full), firstStamp, `"m-n1","create_time":1706745605`, 1)
	require.NotEqual(t, chatGPTLongTextConv(full), shiftedStamp)

	setup := func(t *testing.T, archive config.ArchiveContent, initial string) (*archivedb.DB, string, string, string) {
		t.Helper()
		d := testDB(t)
		d.SetArchiveContent(archive)
		dir := t.TempDir()
		path := filepath.Join(dir, "conversations-000.json")
		assetsDir := t.TempDir()
		require.NoError(t, os.WriteFile(path, []byte(initial), 0o644))
		stats, err := ImportChatGPT(t.Context(), d, dir, assetsDir, nil)
		require.NoError(t, err)
		require.Equal(t, 1, stats.Imported)
		preventChatGPTMessageIDReuse(t, d)
		return d, dir, path, assetsDir
	}

	t.Run("repair only", func(t *testing.T) {
		d, dir, path, assetsDir := setup(t, config.ArchiveContentFull, chatGPTLongTextConv(cut))
		ctx := t.Context()
		before, err := d.GetAllMessages(ctx, "chatgpt:cg-tool")
		require.NoError(t, err)
		require.Len(t, before, 2)
		require.Equal(t, cut, before[0].Content)
		_, err = d.PinMessage(ctx, "chatgpt:cg-tool", before[0].ID, nil)
		require.NoError(t, err)
		score := 42
		require.NoError(t, d.UpdateSessionSignals(ctx, "chatgpt:cg-tool", db.SessionSignalUpdate{
			HealthScore:    &score,
			QualitySignals: db.QualitySignals{Version: db.CurrentQualitySignalVersion},
		}))
		revBefore := chatGPTTranscriptRevision(t, d)

		require.NoError(t, os.WriteFile(path, []byte(chatGPTLongTextConv(full)), 0o644))
		stats, err := ImportChatGPT(ctx, d, dir, assetsDir, nil)
		require.NoError(t, err)
		assert.Zero(t, stats.Errors)
		assert.Equal(t, 1, stats.Updated)

		after, err := d.GetAllMessages(ctx, "chatgpt:cg-tool")
		require.NoError(t, err)
		require.Len(t, after, 2)
		assert.Equal(t, before[0].ID, after[0].ID)
		assert.Equal(t, before[1].ID, after[1].ID)
		assert.Equal(t, full, after[0].Content)
		assert.Equal(t, len(full), after[0].ContentLength)
		assert.Equal(t, before[1], after[1])

		pins, err := d.ListPinnedMessages(ctx, "chatgpt:cg-tool", "")
		require.NoError(t, err)
		require.Len(t, pins, 1)
		assert.Equal(t, before[0].ID, pins[0].MessageID)

		session, err := d.GetSession(ctx, "chatgpt:cg-tool")
		require.NoError(t, err)
		require.NotNil(t, session)
		assert.Zero(t, session.QualitySignalVersion)
		assert.Nil(t, session.HealthScore)

		results, err := d.SearchContent(ctx, db.ContentSearchFilter{
			Pattern: "zephyrquill", Sources: []string{"messages"},
			IncludeOneShot: true, IncludeAutomated: true, Limit: 10,
		})
		require.NoError(t, err)
		require.NotEmpty(t, results.Matches)
		assert.Equal(t, "chatgpt:cg-tool", results.Matches[0].SessionID)

		revAfter := chatGPTTranscriptRevision(t, d)
		assert.Greater(t, revAfter, revBefore)
		observed := ""
		window, err := d.GetMessagesWindow(ctx, "chatgpt:cg-tool", db.MessageWindow{
			From: new(0), Limit: 10, Asc: true, ObservedRevision: &observed,
		})
		require.NoError(t, err)
		require.Len(t, window, 2)
		assert.Equal(t, full, window[0].Content)
		assert.Equal(t, strconv.Itoa(revAfter), observed)

		stats, err = ImportChatGPT(ctx, d, dir, assetsDir, nil)
		require.NoError(t, err)
		assert.Zero(t, stats.Errors)
		assert.Equal(t, 1, stats.Skipped)
	})

	t.Run("repair fill and append", func(t *testing.T) {
		conv := func(text, first, second string, later bool) string {
			chain := []chatGPTNodeSpec{
				{"user", "text", "Run two cells"},
				{"assistant", "text", text},
				{"tool", "code", "print(41)"},
				{"tool", "execution_output", first},
				{"tool", "code", "print(42)"},
			}
			if second != "" {
				chain = append(chain, chatGPTNodeSpec{"tool", "execution_output", second})
			}
			if later {
				chain = append(chain,
					chatGPTNodeSpec{"user", "text", "Now print 43"},
					chatGPTNodeSpec{"assistant", "text", "Tuesday answer printed 43"},
				)
			}
			return chatGPTChainConv(chain...)
		}
		d, dir, path, assetsDir := setup(t, config.ArchiveContentFull, conv(cut, "41", "", false))
		ctx := t.Context()
		before, err := d.GetAllMessages(ctx, "chatgpt:cg-tool")
		require.NoError(t, err)
		require.Len(t, before, 2)
		require.Equal(t, cut, before[1].Content)
		require.Len(t, before[1].ToolCalls, 2)
		require.Equal(t, "```\n41\n```", before[1].ToolCalls[0].ResultContent)
		require.Empty(t, before[1].ToolCalls[1].ResultContent)

		require.NoError(t, os.WriteFile(path, []byte(conv(full, "4141", "42", true)), 0o644))
		stats, err := ImportChatGPT(ctx, d, dir, assetsDir, nil)
		require.NoError(t, err)
		assert.Zero(t, stats.Errors)
		assert.Equal(t, 1, stats.Updated)

		after, err := d.GetAllMessages(ctx, "chatgpt:cg-tool")
		require.NoError(t, err)
		require.Len(t, after, 4)
		assert.Equal(t, before[0].ID, after[0].ID)
		assert.Equal(t, before[1].ID, after[1].ID)
		assert.Equal(t, before[0], after[0])
		assert.Equal(t, full, after[1].Content)
		assert.Equal(t, len(full), after[1].ContentLength)
		require.Len(t, after[1].ToolCalls, 2)
		assert.Equal(t, before[1].ToolCalls[0], after[1].ToolCalls[0], "the completed call must keep its stored result")
		assert.Equal(t, "```\n42\n```", after[1].ToolCalls[1].ResultContent)
		assert.Equal(t, "Tuesday answer printed 43", after[3].Content)
	})

	for _, tt := range []struct {
		name    string
		archive config.ArchiveContent
		initial string
		data    string
	}{
		{name: "export text shorter", initial: chatGPTLongTextConv(full), data: chatGPTLongTextConv(cut)},
		{name: "text changed inside prefix", initial: chatGPTLongTextConv(cut), data: chatGPTLongTextConv(strings.Replace(full, "lorem", "LOREM", 1))},
		{name: "empty archived text", initial: chatGPTLongTextConv(""), data: chatGPTLongTextConv(full)},
		{name: "extended text with changed timestamp", initial: chatGPTLongTextConv(cut), data: shiftedStamp},
		{name: "archived trailing space", initial: chatGPTLongTextConv(cut + " "), data: chatGPTLongTextConv(cut + "Xmore text")},
		{name: "extended text turned system", initial: chatGPTChainConv(chatGPTNodeSpec{"user", "text", "Hi"}, chatGPTNodeSpec{"assistant", "text", cut}), data: chatGPTChainConv(chatGPTNodeSpec{"user", "text", "Hi"}, chatGPTNodeSpec{"system", "text", full})},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d, dir, path, assetsDir := setup(t, config.ArchiveContentFull, tt.initial)
			ctx := t.Context()
			before, err := d.GetAllMessages(ctx, "chatgpt:cg-tool")
			require.NoError(t, err)
			require.Len(t, before, 2)

			require.NoError(t, os.WriteFile(path, []byte(tt.data), 0o644))
			stats, err := ImportChatGPT(ctx, d, dir, assetsDir, nil)
			require.NoError(t, err)
			assert.Equal(t, 1, stats.Errors)
			assert.Zero(t, stats.Updated)
			after, err := d.GetAllMessages(ctx, "chatgpt:cg-tool")
			require.NoError(t, err)
			assert.Equal(t, before, after)
		})
	}

	t.Run("transcripts archive", func(t *testing.T) {
		d, dir, path, assetsDir := setup(t, config.ArchiveContentTranscripts, chatGPTLongTextConv(cut))
		ctx := t.Context()
		before, err := d.GetAllMessages(ctx, "chatgpt:cg-tool")
		require.NoError(t, err)
		require.Len(t, before, 2)

		require.NoError(t, os.WriteFile(path, []byte(chatGPTLongTextConv(full)), 0o644))
		stats, err := ImportChatGPT(ctx, d, dir, assetsDir, nil)
		require.NoError(t, err)
		assert.Zero(t, stats.Errors)
		assert.Equal(t, 1, stats.Updated)
		after, err := d.GetAllMessages(ctx, "chatgpt:cg-tool")
		require.NoError(t, err)
		require.Len(t, after, 2)
		assert.Equal(t, before[0].ID, after[0].ID)
		assert.Equal(t, full, after[0].Content)
	})

	t.Run("usage archive", func(t *testing.T) {
		d, dir, path, assetsDir := setup(t, config.ArchiveContentFull, chatGPTLongTextConv(cut))
		ctx := t.Context()
		d.SetArchiveContent(config.ArchiveContentUsage)
		before, err := d.GetAllMessages(ctx, "chatgpt:cg-tool")
		require.NoError(t, err)

		require.NoError(t, os.WriteFile(path, []byte(chatGPTLongTextConv(full)), 0o644))
		stats, err := ImportChatGPT(ctx, d, dir, assetsDir, nil)
		require.NoError(t, err)
		assert.Zero(t, stats.Errors)
		assert.Zero(t, stats.Updated)
		assert.Equal(t, 1, stats.Skipped)
		after, err := d.GetAllMessages(ctx, "chatgpt:cg-tool")
		require.NoError(t, err)
		assert.Equal(t, before, after)
	})
}

// chatGPTTextConv renders conversation id as alternating user and assistant text turns.
func chatGPTTextConv(id string, texts ...string) string {
	chain := make([]chatGPTNodeSpec, len(texts))
	for i, text := range texts {
		chain[i] = chatGPTNodeSpec{[]string{"user", "assistant"}[i%2], "text", text}
	}
	return chatGPTChainConvID(id, chain...)
}

// chatGPTExport joins one-conversation exports into one conversations file.
func chatGPTExport(convs ...string) string {
	for i, c := range convs {
		convs[i] = strings.TrimSuffix(strings.TrimPrefix(c, "["), "]")
	}
	return "[" + strings.Join(convs, ",") + "]"
}

var replaceFullBody = strings.Repeat("abcdefghij", 80)

// truncatedChatGPTConv is the reported archived shape: a body cut at 500 characters and an extra row the export lacks.
func truncatedChatGPTConv(id string) string {
	return chatGPTTextConv(id, "Hello", replaceFullBody[:500], "metadata row")
}

func fullChatGPTConv(id string) string {
	return chatGPTTextConv(id, "Hello", replaceFullBody)
}

type chatGPTReplaceFixture struct {
	d              *archivedb.DB
	dir, assetsDir string
}

func newChatGPTReplaceFixture(t *testing.T, initial string) chatGPTReplaceFixture {
	t.Helper()
	f := chatGPTReplaceFixture{d: testDB(t), dir: t.TempDir(), assetsDir: t.TempDir()}
	f.write(t, initial)
	stats, err := ImportChatGPT(t.Context(), f.d, f.dir, f.assetsDir, nil)
	require.NoError(t, err)
	require.Zero(t, stats.Errors)
	return f
}

func (f chatGPTReplaceFixture) write(t *testing.T, data string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(f.dir, "conversations-000.json"), []byte(data), 0o644))
}

func (f chatGPTReplaceFixture) importWith(t *testing.T, store archivedb.Store, replace ...string) ImportStats {
	t.Helper()
	stats, err := ImportChatGPTWithOptions(t.Context(), store, f.dir, f.assetsDir, nil, ImportOptions{Replace: replace})
	require.NoError(t, err)
	return stats
}

// replacedCopies lists the trashed copies replace kept for id, or for every session when id is empty.
func replacedCopies(t *testing.T, d *archivedb.DB, id string) []db.Session {
	t.Helper()
	trashed, err := d.ListTrashedSessions(t.Context())
	require.NoError(t, err)
	var copies []db.Session
	for _, s := range trashed {
		if strings.Contains(s.ID, id+":replaced:") {
			copies = append(copies, s)
		}
	}
	return copies
}

func messageContents(msgs []db.Message) []string {
	out := make([]string, len(msgs))
	for i, m := range msgs {
		out[i] = m.Content
	}
	return out
}

func TestImportChatGPTParentAfterSymlink(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(t.TempDir(), "sub")
	require.NoError(t, os.Mkdir(target, 0o755))
	link := filepath.Join(root, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	require.NoError(t, os.Mkdir(filepath.Join(filepath.Dir(target), "export"), 0o755))
	export := filepath.Join(root, "export")
	require.NoError(t, os.Mkdir(export, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(export, "conversations-000.json"), []byte(chatGPTTextConv("clean", "Hello")), 0o644))

	// Preserve the parent component so discovery and reads must agree on the export.
	dir := link + filepath.FromSlash("/../export")
	d := testDB(t)
	_, err := ImportChatGPTWithOptions(t.Context(), d, dir, t.TempDir(), nil, ImportOptions{})
	require.NoError(t, err)
	msgs, err := d.GetAllMessages(t.Context(), "chatgpt:clean")
	require.NoError(t, err)
	assert.Equal(t, []string{"Hello"}, messageContents(msgs))
}

func TestImportChatGPTReplaceFencedAnswerPin(t *testing.T) {
	const id = "chatgpt:cg-1"
	const code = "```\n“text”\n```"
	ctx := t.Context()
	f := newChatGPTReplaceFixture(t, chatGPTMarkupConv(strconv.Quote("```\n\"text\"\n```")))
	before, err := f.d.GetAllMessages(ctx, id)
	require.NoError(t, err)
	require.Len(t, before, 2)
	_, err = f.d.PinMessage(ctx, id, before[1].ID, nil)
	require.NoError(t, err)

	f.write(t, strings.Replace(chatGPTMarkupConv(strconv.Quote(code)), "Hello", "Edited", 1))
	require.Equal(t, 1, f.importWith(t, f.d, id).Updated)
	after, err := f.d.GetAllMessages(ctx, id)
	require.NoError(t, err)
	require.Equal(t, []string{"Edited", code}, messageContents(after))
	pins, err := f.d.ListPinnedMessages(ctx, id, "")
	require.NoError(t, err)
	require.Len(t, pins, 1)
	assert.Equal(t, after[1].ID, pins[0].MessageID)
}

func TestImportChatGPTReplaceListedSession(t *testing.T) {
	const id = "chatgpt:cg-1"
	f := newChatGPTReplaceFixture(t, truncatedChatGPTConv("cg-1"))
	ctx := t.Context()
	name := "My saved title"
	require.NoError(t, f.d.RenameSession(ctx, id, &name))
	archived, err := f.d.GetAllMessages(ctx, id)
	require.NoError(t, err)
	for _, m := range archived[:2] {
		_, err := f.d.PinMessage(ctx, id, m.ID, nil)
		require.NoError(t, err)
	}

	f.write(t, fullChatGPTConv("cg-1"))
	stats := f.importWith(t, f.d, id)
	assert.Equal(t, 1, stats.Updated)
	assert.Zero(t, stats.Errors)

	live, err := f.d.GetAllMessages(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, []string{"Hello", replaceFullBody}, messageContents(live))
	session, err := f.d.GetSession(ctx, id)
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, name, *session.DisplayName)
	pins, err := f.d.ListPinnedMessages(ctx, id, "")
	require.NoError(t, err)
	require.Len(t, pins, 1, "only the pin on the unchanged message stays")
	assert.Equal(t, live[0].ID, pins[0].MessageID)

	copies := replacedCopies(t, f.d, id)
	require.Len(t, copies, 1)
	old, err := f.d.GetAllMessages(ctx, copies[0].ID)
	require.NoError(t, err)
	assert.Equal(t, messageContents(archived), messageContents(old))
}

func TestImportChatGPTReplaceOnlyListedRefusals(t *testing.T) {
	f := newChatGPTReplaceFixture(t, chatGPTExport(
		truncatedChatGPTConv("cg-a"),
		chatGPTTextConv("cg-b", "Hello", "Answer"),
		chatGPTTextConv("cg-c", "Hello", "Answer", "More"),
		chatGPTTextConv("cg-d", "Hello"),
	))
	ctx := t.Context()
	appendBefore, err := f.d.GetAllMessages(ctx, "chatgpt:cg-d")
	require.NoError(t, err)

	f.write(t, chatGPTExport(
		fullChatGPTConv("cg-a"),
		chatGPTTextConv("cg-b", "Changed", "Answer"),
		chatGPTTextConv("cg-c", "Hello", "Answer"),
		chatGPTTextConv("cg-d", "Hello", "Answer"),
	))
	stats := f.importWith(t, f.d, "chatgpt:cg-a", "chatgpt:cg-d", "chatgpt:not-in-export")
	assert.Equal(t, 2, stats.Updated, "the listed replacement and the listed append")
	assert.Equal(t, []ImportRefusal{
		{SessionID: "chatgpt:cg-b", Title: "Tool", Reason: RefusalDiverged, Detail: "export history diverges from the archived messages"},
		{SessionID: "chatgpt:cg-c", Title: "Tool", Reason: RefusalShorterExport, Detail: "export has 2 messages, archive has 3"},
	}, stats.Refusals)
	copies := replacedCopies(t, f.d, "")
	require.Len(t, copies, 1)
	assert.True(t, strings.HasPrefix(copies[0].ID, "chatgpt:cg-a:replaced:"), copies[0].ID)
	appendAfter, err := f.d.GetAllMessages(ctx, "chatgpt:cg-d")
	require.NoError(t, err)
	require.Len(t, appendAfter, 2)
	assert.Equal(t, appendBefore[0].ID, appendAfter[0].ID, "an append keeps archived message IDs")
}

func TestImportChatGPTReplaceIsIdempotent(t *testing.T) {
	f := newChatGPTReplaceFixture(t, truncatedChatGPTConv("cg-1"))
	f.write(t, fullChatGPTConv("cg-1"))

	assert.Equal(t, 1, f.importWith(t, f.d, "chatgpt:cg-1").Updated)
	stats := f.importWith(t, f.d, "chatgpt:cg-1")
	assert.Equal(t, 1, stats.Skipped)
	assert.Zero(t, stats.Updated+stats.Errors)
	assert.Len(t, replacedCopies(t, f.d, ""), 1)
}

func TestImportChatGPTReplaceRefusesOtherAgent(t *testing.T) {
	f := chatGPTReplaceFixture{d: testDB(t), dir: t.TempDir(), assetsDir: t.TempDir()}
	require.NoError(t, f.d.UpsertSession(t.Context(), db.Session{
		ID: "chatgpt:cg-1", Project: "chatgpt.com", Machine: "local", Agent: "claude",
	}))
	f.write(t, fullChatGPTConv("cg-1"))

	stats := f.importWith(t, f.d, "chatgpt:cg-1")
	assert.Equal(t, 1, stats.Errors)
	assert.Empty(t, replacedCopies(t, f.d, ""))
}

// diskFullStore fails every batch write and counts replace attempts.
type diskFullStore struct {
	*archivedb.DB
	replaces *int
}

func (diskFullStore) WriteSessionBatchAtomic(
	context.Context, []db.SessionBatchWrite, ...func() error,
) (db.SessionBatchResult, error) {
	return db.SessionBatchResult{}, errors.New("disk full")
}

func (s diskFullStore) ReplaceSessionKeepingTrashedCopy(context.Context, db.SessionBatchWrite) (string, error) {
	*s.replaces++
	return "", errors.New("unexpected replace")
}

func TestImportChatGPTReplaceIgnoresTransientError(t *testing.T) {
	f := newChatGPTReplaceFixture(t, testChatGPTConv)
	f.write(t, testChatGPTConvWithAppend())

	replaces := 0
	stats := f.importWith(t, diskFullStore{DB: f.d, replaces: &replaces}, "chatgpt:cg-1")
	assertImportRefusal(t, stats, "chatgpt:cg-1", RefusalTransient)
	assert.Equal(t, "Test", stats.Refusals[0].Title)
	assert.Zero(t, replaces, "a transient write error must not trigger replace")
}

func TestImportClaudeAIReplace(t *testing.T) {
	const id = "claude-ai:import-test-001"
	seed := func(t *testing.T) *archivedb.DB {
		t.Helper()
		d := testDB(t)
		_, err := ImportClaudeAI(t.Context(), d, strings.NewReader(claudeAIConversationWithMessages(t, 3)), nil)
		require.NoError(t, err)
		return d
	}
	replace := func(t *testing.T, d *archivedb.DB) ImportStats {
		t.Helper()
		stats, err := ImportClaudeAIWithOptions(t.Context(), d,
			strings.NewReader(claudeAIConversationWithMessages(t, 2)), nil,
			ImportOptions{Replace: []string{id}})
		require.NoError(t, err)
		return stats
	}

	t.Run("listed", func(t *testing.T) {
		d := seed(t)
		archived, err := d.GetAllMessages(t.Context(), id)
		require.NoError(t, err)

		stats := replace(t, d)
		assert.Equal(t, 1, stats.Updated)
		assert.Zero(t, stats.Errors)
		live, err := d.GetAllMessages(t.Context(), id)
		require.NoError(t, err)
		assert.Len(t, live, 2)
		copies := replacedCopies(t, d, id)
		require.Len(t, copies, 1)
		old, err := d.GetAllMessages(t.Context(), copies[0].ID)
		require.NoError(t, err)
		assert.Equal(t, messageContents(archived), messageContents(old))
	})
	t.Run("trashed", func(t *testing.T) {
		d := seed(t)
		require.NoError(t, d.SoftDeleteSession(t.Context(), id))

		stats := replace(t, d)
		assertImportRefusal(t, stats, id, RefusalTrashed)
		assert.Equal(t, "First Chat", stats.Refusals[0].Title)
		assert.Empty(t, replacedCopies(t, d, ""))
	})
}

func failMessageWrites(t *testing.T, d *archivedb.DB) {
	t.Helper()
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
		for _, statement := range []string{
			`CREATE TRIGGER fail_message_insert BEFORE INSERT ON messages BEGIN SELECT RAISE(ABORT, 'disk full'); END`,
			`CREATE TRIGGER fail_message_update BEFORE UPDATE ON messages BEGIN SELECT RAISE(ABORT, 'disk full'); END`,
		} {
			if _, err := tx.ExecContext(t.Context(), statement); err != nil {
				return err
			}
		}
		return nil
	}))
}

func TestImportClaudeAIFailedMessageWrite(t *testing.T) {
	for _, tc := range []struct {
		name     string
		existing bool
		input    string
	}{
		{name: "new", input: testConversationsJSON},
		{name: "append", existing: true, input: claudeAIConversationWithMessages(t, 4)},
		{name: "update", existing: true, input: strings.ReplaceAll(testConversationsJSON, "Hi there!", "Updated answer")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			const id = "claude-ai:import-test-001"
			if tc.existing {
				_, err := ImportClaudeAI(ctx, d, strings.NewReader(testConversationsJSON), nil)
				require.NoError(t, err)
			}
			before, err := d.GetSessionFull(ctx, id)
			require.NoError(t, err)
			messages, err := d.GetAllMessages(ctx, id)
			require.NoError(t, err)
			if tc.existing {
				require.NotEmpty(t, messages)
				_, err = d.PinMessage(ctx, id, messages[0].ID, nil)
				require.NoError(t, err)
			}
			pins, err := d.GetPinnedMessageIDs(ctx, id)
			require.NoError(t, err)
			failMessageWrites(t, d)
			indexing := 0
			stats, err := ImportClaudeAI(ctx, d, strings.NewReader(tc.input), &ImportCallbacks{OnIndexing: func() { indexing++ }})
			require.NoError(t, err)
			assert.Equal(t, 1, stats.Errors)
			assert.Zero(t, indexing)
			assert.True(t, d.HasFTS(ctx))
			assertImportRefusal(t, stats, id, RefusalTransient)
			assert.Equal(t, "First Chat", stats.Refusals[0].Title)
			after, err := d.GetSessionFull(ctx, id)
			require.NoError(t, err)
			assert.Equal(t, before, after)
			afterMessages, err := d.GetAllMessages(ctx, id)
			require.NoError(t, err)
			assert.Equal(t, messages, afterMessages)
			afterPins, err := d.GetPinnedMessageIDs(ctx, id)
			require.NoError(t, err)
			assert.Equal(t, pins, afterPins)
		})
	}
}

// claudeAIToolChatExport returns one chat whose reply holds no tool blocks
// ("none"), a call still waiting for its result ("pending"), or the call
// with its failed result ("result").
func claudeAIToolChatExport(state string) string {
	content := `[{"type": "text", "text": "Renaming it now."}]`
	call := `{"type": "tool_use", "id": "cblk_one", "name": "Bash",
           "input": {"command": "mv hello.txt hello2.txt"}}`
	switch state {
	case "pending":
		content = `[{"type": "text", "text": "Renaming it now."}, ` + call + `]`
	case "result":
		content = `[{"type": "text", "text": "Renaming it now."}, ` + call + `,
          {"type": "tool_result", "tool_use_id": "cblk_one", "is_error": true,
           "content": [{"type": "text", "text": "No such file"}]}]`
	}
	return `[{
      "uuid": "agentic-chat",
      "name": "Rename a file",
      "created_at": "2026-12-01T09:00:00Z",
      "updated_at": "2026-12-01T09:01:00Z",
      "chat_messages": [
        {"uuid": "q1", "sender": "human", "created_at": "2026-12-01T09:00:00Z",
         "content": [{"type": "text", "text": "Rename hello.txt"}]},
        {"uuid": "a1", "sender": "assistant", "created_at": "2026-12-01T09:00:30Z",
         "content": ` + content + `}
      ]
    }]`
}

// A chat archived before tool blocks were parsed gains its tool calls when
// it is imported again, with the result text and errored status stored.
func TestImportClaudeAIStoresToolCalls(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	const id = "claude-ai:agentic-chat"

	stats, err := ImportClaudeAI(ctx, d, strings.NewReader(claudeAIToolChatExport("none")), nil)
	require.NoError(t, err)
	require.Equal(t, 1, stats.Imported)
	before, err := d.GetAllMessages(ctx, id)
	require.NoError(t, err)
	require.Len(t, before, 2)
	require.Empty(t, before[1].ToolCalls)

	stats, err = ImportClaudeAI(ctx, d, strings.NewReader(claudeAIToolChatExport("result")), nil)
	require.NoError(t, err)
	assert.Zero(t, stats.Errors)
	assert.Equal(t, 1, stats.Updated)

	after, err := d.GetAllMessages(ctx, id)
	require.NoError(t, err)
	require.Len(t, after, 2)
	asst := after[1]
	assert.Equal(t, "Renaming it now.\n\n[Bash]\n$ mv hello.txt hello2.txt", asst.Content)
	assert.True(t, asst.HasToolUse)
	require.Len(t, asst.ToolCalls, 1)
	call := asst.ToolCalls[0]
	assert.Equal(t, "Bash", call.ToolName)
	assert.Equal(t, "Bash", call.Category)
	assert.Equal(t, "cblk_one", call.ToolUseID)
	assert.JSONEq(t, `{"command": "mv hello.txt hello2.txt"}`, call.InputJSON)
	assert.Equal(t, "No such file", call.ResultContent)
	require.Len(t, call.ResultEvents, 1)
	assert.Equal(t, "errored", call.ResultEvents[0].Status)
	assert.Equal(t, "No such file", call.ResultEvents[0].Content)
}

// Re-importing the same export with tool calls changes nothing, so stored and
// incoming tool calls must compare equal.
func TestImportClaudeAIToolChatReimportSkipsUnchanged(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	stats, err := ImportClaudeAI(ctx, d, strings.NewReader(claudeAIToolChatExport("result")), nil)
	require.NoError(t, err)
	require.Equal(t, 1, stats.Imported)

	stats, err = ImportClaudeAI(ctx, d, strings.NewReader(claudeAIToolChatExport("result")), nil)
	require.NoError(t, err)
	assert.Equal(t, 1, stats.Skipped)
	assert.Zero(t, stats.Updated)
}

// A call's result that arrives with no change to the chat's text or
// updated_at is still stored, then an identical re-import is skipped. Under
// the transcripts policy the result text is dropped but its length and
// status are kept, and an errored result may have no text at all.
func TestImportClaudeAIStoresLateToolResult(t *testing.T) {
	for _, tt := range []struct {
		name       string
		archive    config.ArchiveContent
		result     string
		wantText   string
		wantLength int
	}{
		{name: "full", archive: config.ArchiveContentFull, result: "No such file", wantText: "No such file", wantLength: 12},
		{name: "transcripts", archive: config.ArchiveContentTranscripts, result: "No such file", wantLength: 12},
		{name: "empty error", archive: config.ArchiveContentFull, result: ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := testDB(t)
			d.SetArchiveContent(tt.archive)
			ctx := t.Context()
			const id = "claude-ai:agentic-chat"
			_, err := ImportClaudeAI(ctx, d, strings.NewReader(claudeAIToolChatExport("pending")), nil)
			require.NoError(t, err)
			before, err := d.GetAllMessages(ctx, id)
			require.NoError(t, err)
			require.Len(t, before, 2)
			require.Len(t, before[1].ToolCalls, 1)
			require.Empty(t, before[1].ToolCalls[0].ResultEvents)

			export := strings.Replace(claudeAIToolChatExport("result"), "No such file", tt.result, 1)
			stats, err := ImportClaudeAI(ctx, d, strings.NewReader(export), nil)
			require.NoError(t, err)
			assert.Equal(t, 1, stats.Updated)
			after, err := d.GetAllMessages(ctx, id)
			require.NoError(t, err)
			require.Len(t, after, 2)
			assert.Equal(t, before[1].Content, after[1].Content)
			require.Len(t, after[1].ToolCalls, 1)
			call := after[1].ToolCalls[0]
			assert.Equal(t, tt.wantText, call.ResultContent)
			assert.Equal(t, tt.wantLength, call.ResultContentLength)
			require.Len(t, call.ResultEvents, 1)
			assert.Equal(t, "errored", call.ResultEvents[0].Status)

			stats, err = ImportClaudeAI(ctx, d, strings.NewReader(export), nil)
			require.NoError(t, err)
			assert.Equal(t, 1, stats.Skipped)
		})
	}
}

// A call with several results keeps only the first as its result text, so a
// later result whose text changes at the same length must still count as a
// change.
func TestImportClaudeAIStoresChangedLaterToolResult(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	const id = "claude-ai:agentic-chat"
	export := func(second string) string {
		return strings.Replace(claudeAIToolChatExport("result"),
			`"content": [{"type": "text", "text": "No such file"}]}`,
			`"content": [{"type": "text", "text": "No such file"}]},
          {"type": "tool_result", "tool_use_id": "cblk_one", "is_error": true,
           "content": [{"type": "text", "text": "`+second+`"}]}`, 1)
	}
	require.NotEqual(t, claudeAIToolChatExport("result"), export("retry one"))
	_, err := ImportClaudeAI(ctx, d, strings.NewReader(export("retry one")), nil)
	require.NoError(t, err)

	stats, err := ImportClaudeAI(ctx, d, strings.NewReader(export("retry two")), nil)
	require.NoError(t, err)
	assert.Equal(t, 1, stats.Updated)
	after, err := d.GetAllMessages(ctx, id)
	require.NoError(t, err)
	require.Len(t, after, 2)
	require.Len(t, after[1].ToolCalls, 1)
	events := after[1].ToolCalls[0].ResultEvents
	require.Len(t, events, 2)
	assert.Equal(t, "No such file", events[0].Content)
	assert.Equal(t, "retry two", events[1].Content)
}

func TestChatGPTSyncDoesNotRestoreRecapOverFreshAnswer(t *testing.T) {
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		for _, timestamp := range []string{"null", "1706745610"} {
			t.Run(fmt.Sprintf("%s/time=%s", policy, timestamp), func(t *testing.T) {
				ctx := t.Context()
				d := testDB(t)
				d.SetArchiveContent(policy)
				conversation := fmt.Sprintf(`{"id":"fresh","title":"Test","create_time":1706745600,"current_node":"answer","mapping":{
					"question":{"message":{"id":"q","create_time":1706745600,"author":{"role":"user"},"content":{"content_type":"text","parts":["Question"]}}},
					"recap":{"parent":"question","message":{"id":"r","create_time":%s,"author":{"role":"assistant"},"content":{"content_type":"reasoning_recap","content":"Thought"}}},
					"answer":{"parent":"recap","message":{"id":"a","create_time":%s,"author":{"role":"assistant"},"content":{"content_type":"text","parts":["Answer"]}}}
				}}`, timestamp, timestamp)
				result, err := webchat.ParseChatGPTConversation([]byte(conversation))
				require.NoError(t, err)
				dir := t.TempDir()
				require.NoError(t, os.WriteFile(filepath.Join(dir, "conversations.json"), []byte("["+conversation+"]"), 0o644))
				stats, err := ImportChatGPT(ctx, d, dir, t.TempDir(), nil)
				require.NoError(t, err)
				require.Equal(t, 1, stats.Imported)
				stats, err = ImportChatGPT(ctx, d, dir, t.TempDir(), nil)
				require.NoError(t, err)
				require.Equal(t, 1, stats.Skipped)
				before, err := d.GetAllMessages(ctx, result.Session.ID)
				require.NoError(t, err)
				require.NotEmpty(t, before)
				_, err = syncChatGPTConversation(ctx, d, result)
				require.NoError(t, err)
				after, err := d.GetAllMessages(ctx, result.Session.ID)
				require.NoError(t, err)
				require.Len(t, after, len(before))
				for i := range before {
					assert.Equal(t, before[i].ID, after[i].ID)
				}
				session, err := d.GetSession(ctx, result.Session.ID)
				require.NoError(t, err)
				require.Equal(t, 2, session.MessageCount)
			})
		}
	}
}

func TestImportChatGPTKeepToDropPromptImageReimport(t *testing.T) {
	for _, grow := range []bool{false, true} {
		t.Run(fmt.Sprintf("grow=%t", grow), func(t *testing.T) {
			d := testDB(t)
			d.SetToolResultImages(config.ToolResultImagesKeep)
			dir := t.TempDir()
			assetsDir := filepath.Join(t.TempDir(), "assets")
			path := filepath.Join(dir, "conversations-000.json")
			withImage := func(conv string) string {
				return strings.Replace(conv, `"content":{"content_type":"text","parts":["Hello"]}`, `"content":{"content_type":"multimodal_text","parts":["Hello",{"content_type":"image_asset_pointer","asset_pointer":"sediment://file_0000000000000000000000000000abcd"}]}`, 1)
			}
			require.NoError(t, os.WriteFile(path, []byte(withImage(testChatGPTConv)), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "file_0000000000000000000000000000abcd.dat"), []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"), 0o644))
			stats, err := ImportChatGPT(t.Context(), d, dir, assetsDir, nil)
			require.NoError(t, err)
			require.Equal(t, 1, stats.Imported)
			before, err := d.GetAllMessages(t.Context(), "chatgpt:cg-1")
			require.NoError(t, err)
			require.Len(t, before, 1)
			require.Contains(t, before[0].Content, "asset://")
			d.SetToolResultImages(config.ToolResultImagesDrop)
			if grow {
				require.NoError(t, os.WriteFile(path, []byte(withImage(testChatGPTConvWithAppend())), 0o644))
			}
			stats, err = ImportChatGPT(t.Context(), d, dir, assetsDir, nil)
			require.NoError(t, err)
			require.Empty(t, stats.Refusals)
			if grow {
				assert.Equal(t, 1, stats.Updated)
			} else {
				assert.Equal(t, 1, stats.Skipped)
			}
			after, err := d.GetAllMessages(t.Context(), "chatgpt:cg-1")
			require.NoError(t, err)
			if grow {
				require.Len(t, after, 2)
				assert.Contains(t, after[1].Content, "A newly appended answer")
			} else {
				require.Len(t, after, 1)
			}
			assert.Equal(t, before[0], after[0])
		})
	}
}

func TestImportChatGPTDropPromptImageOnReimport(t *testing.T) {
	d := testDB(t)
	d.SetToolResultImages(config.ToolResultImagesDrop)
	dir := t.TempDir()
	assetsDir := filepath.Join(t.TempDir(), "assets")
	conv := strings.Replace(testChatGPTConv,
		`"content":{"content_type":"text","parts":["Hello"]}`,
		`"content":{"content_type":"multimodal_text","parts":["Hello",{"content_type":"image_asset_pointer","asset_pointer":"sediment://file_0000000000000000000000000000abcd"}]}`,
		1)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "conversations-000.json"), []byte(conv), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "file_0000000000000000000000000000abcd.dat"), []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"), 0o644))
	for i := range 2 {
		stats, err := ImportChatGPT(t.Context(), d, dir, assetsDir, nil)
		require.NoError(t, err)
		assert.Zero(t, stats.Errors)
		if i == 0 {
			assert.Equal(t, 1, stats.Imported)
		} else {
			assert.Equal(t, 1, stats.Skipped)
		}
		messages, err := d.GetAllMessages(t.Context(), "chatgpt:cg-1")
		require.NoError(t, err)
		require.Len(t, messages, 1)
		assert.Contains(t, messages[0].Content, parser.ImageUnavailable)
		assert.NoDirExists(t, assetsDir)
	}
}

func TestImportChatGPTDropPromptImageAlreadyStored(t *testing.T) {
	d := testDB(t)
	d.SetToolResultImages(config.ToolResultImagesDrop)
	dir := t.TempDir()
	assetsDir := filepath.Join(t.TempDir(), "assets")
	conv := strings.Replace(testChatGPTConv,
		`"content":{"content_type":"text","parts":["Hello"]}`,
		`"content":{"content_type":"multimodal_text","parts":["Hello",{"content_type":"image_asset_pointer","asset_pointer":"sediment://file_0000000000000000000000000000abcd"}]}`,
		1)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "conversations-000.json"), []byte(conv), 0o644))
	source := filepath.Join(dir, "file_0000000000000000000000000000abcd.dat")
	require.NoError(t, os.WriteFile(source, []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"), 0o644))
	ref, err := assets.CopyAsset(source, assetsDir)
	require.NoError(t, err)

	stats, err := ImportChatGPT(t.Context(), d, dir, assetsDir, nil)
	require.NoError(t, err)
	assert.Zero(t, stats.Errors)
	messages, err := d.GetAllMessages(t.Context(), "chatgpt:cg-1")
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Contains(t, messages[0].Content, "Hello")
	assert.Contains(t, messages[0].Content, parser.ImageUnavailable)
	assert.NotContains(t, messages[0].Content, ref)
	assert.FileExists(t, filepath.Join(assetsDir, strings.TrimPrefix(ref, "asset://")))
}

func TestImportChatGPTDropKeepsGeneratedImages(t *testing.T) {
	d := testDB(t)
	d.SetToolResultImages(config.ToolResultImagesDrop)
	dir := t.TempDir()
	assetsDir := filepath.Join(t.TempDir(), "assets")
	conv := `[{"id":"images","conversation_id":"images","current_node":"tool","mapping":{
 "user":{"id":"user","parent":null,"children":["assistant"],"message":{"id":"u","author":{"role":"user"},"content":{"content_type":"multimodal_text","parts":[{"content_type":"image_asset_pointer","asset_pointer":"sediment://file_user"}]}}},
 "assistant":{"id":"assistant","parent":"user","children":["tool"],"message":{"id":"a","author":{"role":"assistant"},"content":{"content_type":"multimodal_text","parts":[{"content_type":"image_asset_pointer","asset_pointer":"sediment://file_assistant"}]}}},
 "tool":{"id":"tool","parent":"assistant","children":[],"message":{"id":"t","author":{"role":"tool","name":"dalle"},"content":{"content_type":"multimodal_text","parts":[{"content_type":"image_asset_pointer","asset_pointer":"sediment://file_tool"}]}}}
 }}]`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "conversations-000.json"), []byte(conv), 0o644))
	for i, name := range []string{"user", "assistant", "tool"} {
		data := append([]byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"), byte(i))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "file_"+name+".dat"), data, 0o644))
	}
	stats, err := ImportChatGPT(t.Context(), d, dir, assetsDir, nil)
	require.NoError(t, err)
	assert.Zero(t, stats.Errors)
	entries, err := os.ReadDir(assetsDir)
	require.NoError(t, err)
	assert.Len(t, entries, 2)
	messages, err := d.GetAllMessages(t.Context(), "chatgpt:images")
	require.NoError(t, err)
	require.Len(t, messages, 2)
	assert.Contains(t, messages[0].Content, parser.ImageUnavailable)
	assert.Equal(t, 2, strings.Count(messages[1].Content, "asset://"))
}

func TestImportChatGPTUnknownModels(t *testing.T) {
	models := []string{"gpt-4o", "", "", "", "", "", "gpt-4o", "o3"}
	var texts []string
	for i := range models {
		texts = append(texts, fmt.Sprintf("Question %d", i), fmt.Sprintf("Answer %d", i))
	}
	for _, path := range []string{"fresh", "incremental"} {
		t.Run(path, func(t *testing.T) {
			d := testDB(t)
			dir, data := t.TempDir(), t.TempDir()
			importPairs := func(n int) int {
				var convs []map[string]any
				require.NoError(t, json.Unmarshal([]byte(chatGPTTextConv("migration", texts[:2*n]...)), &convs))
				nodes := convs[0]["mapping"].(map[string]any)
				for i, model := range models[:n] {
					node := nodes[fmt.Sprintf("n%d", 2*i+2)].(map[string]any)
					msg := node["message"].(map[string]any)
					if model != "" {
						msg["metadata"] = map[string]string{"model_slug": model}
					}
					convs[0]["update_time"] = msg["create_time"]
				}
				body, err := json.Marshal(convs)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(filepath.Join(dir, "conversations.json"), body, 0o600))
				stats, err := ImportChatGPT(t.Context(), d, dir, data, nil)
				require.NoError(t, err)
				return stats.Skipped
			}
			if path == "incremental" {
				importPairs(len(models) - 1)
			}
			importPairs(len(models))
			require.Equal(t, 1, importPairs(len(models)))
			msgs, err := d.GetAllMessages(t.Context(), "chatgpt:migration")
			require.NoError(t, err)
			require.Len(t, msgs, 2*len(models))
			var got []string
			for i := range models {
				got = append(got, msgs[2*i+1].Model)
			}
			assert.Equal(t, models, got)
		})
	}
}

func TestChatGPTReimportHiddenInstructions(t *testing.T) {
	ctx := t.Context()
	d := testDB(t)
	const history = `{"id":"cg-hidden","current_node":"question","mapping":{
"hidden":{"message":{"id":"h","author":{"role":"user"},"metadata":{"is_visually_hidden_from_conversation":true},"content":{"content_type":"user_editable_context"}}},
"question":{"parent":"hidden","message":{"id":"q","author":{"role":"user"},"content":{"content_type":"text","parts":["Hello"]}}}}}`
	result, err := webchat.ParseChatGPTConversation([]byte(history))
	require.NoError(t, err)
	assert.Equal(t, 1, result.Session.UserMessageCount)
	assert.Equal(t, "Hello", result.Session.FirstMessage)
	require.Len(t, result.Messages, 2)
	id := result.Session.ID
	old := identityMessages(id, result.Messages)
	old[0].IsSystem = false
	session := importedSession(result.Session)
	session.UserMessageCount = 2
	_, err = d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{Session: session, Messages: old}})
	require.NoError(t, err)
	status, err := upsertChatGPTConversation(ctx, d, result, nil, false)
	require.NoError(t, err)
	assert.Equal(t, importSkipped, status)
	stored, err := d.GetSession(ctx, id)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, 2, stored.UserMessageCount)
}

func TestImportChatGPTMissingProgram(t *testing.T) {
	ctx := t.Context()
	d := testDB(t)
	dir, assets := t.TempDir(), t.TempDir()
	load := func(body string) ImportStats {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "conversations.json"), []byte(body), 0o600))
		stats, err := ImportChatGPT(ctx, d, dir, assets, nil)
		require.NoError(t, err)
		return stats
	}
	body := chatGPTToolRunConv(`\"42\"`, false)
	require.Equal(t, 1, load(strings.Replace(body, `"print(42)"`, `""`, 1)).Imported)
	rows, err := d.GetAllMessages(ctx, "chatgpt:cg-tool")
	require.NoError(t, err)
	require.Len(t, rows[1].ToolCalls, 1)
	assert.Empty(t, rows[1].ToolCalls[0].InputJSON)
	require.Equal(t, 1, load(chatGPTToolRunConv("“42”", true)).Updated)
	rows, err = d.GetAllMessages(ctx, "chatgpt:cg-tool")
	require.NoError(t, err)
	require.Len(t, rows, 4)
	assert.Contains(t, rows[1].ToolCalls[0].InputJSON, "print(42)")
	assert.Equal(t, "```\n\"42\"\n```", rows[1].ToolCalls[0].ResultContent)
}

func TestImportChatGPTBrowserCode(t *testing.T) {
	d := testDB(t)
	dir := t.TempDir()
	body := strings.Replace(chatGPTToolRunConv("", false), `"author":{"role":"tool"}`, `"author":{"role":"assistant"},"recipient":"browser.search"`, 1)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "conversations.json"), []byte(body), 0o600))
	_, err := ImportChatGPT(t.Context(), d, dir, t.TempDir(), nil)
	require.NoError(t, err)
	rows, err := d.GetAllMessages(t.Context(), "chatgpt:cg-tool")
	require.NoError(t, err)
	require.Len(t, rows, 3)
	require.Len(t, rows[2].ToolCalls, 1)
	assert.Equal(t, "browser.search", rows[2].ToolCalls[0].ToolName)
	assert.Empty(t, rows[2].Content)
}

func TestImportChatGPTReimportFencedQuotes(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	dir := t.TempDir()
	assetsDir := t.TempDir()
	importChat := func(code string, appendMessage bool) {
		t.Helper()
		answer := "Use <Entity category=\"software\" value=\"Example Synth\"/>.\n" + code
		chat := strings.Replace(chatGPTMarkupConv(strconv.Quote(answer)), `"Hello"`, strconv.Quote(code), 1)
		if appendMessage {
			chat = strings.NewReplacer(
				`"current_node":"n2"`, `"current_node":"n3"`,
				`"children":[]`, `"children":["n3"]`,
				`"mapping":{`, `"mapping":{"n3":{"id":"n3","parent":"n2","children":[],"message":{
					"id":"m3","author":{"role":"user"},"create_time":1706745670.0,
					"content":{"content_type":"text","parts":["Thanks"]},"status":"finished_successfully"}},`,
			).Replace(chat)
		}
		require.NoError(t, os.WriteFile(filepath.Join(dir, "conversations-000.json"), []byte(chat), 0o644))
		stats, err := ImportChatGPT(ctx, d, dir, assetsDir, nil)
		require.NoError(t, err)
		require.Empty(t, stats.Refusals)
	}
	importChat("```\n\"text\"\n```", false)
	const code = "```\n“text”\n```"
	importChat(code, true)
	rows, err := d.GetAllMessages(ctx, "chatgpt:cg-1")
	require.NoError(t, err)
	require.Len(t, rows, 3)
	assert.Equal(t, code, rows[0].Content)
	assert.Equal(t, "Use Example Synth.\n"+code, rows[1].Content)
	assert.Equal(t, "Thanks", rows[2].Content)
}

func TestChatGPTLegacyFencedImages(t *testing.T) {
	at := time.Unix(1706745600, 0).UTC()
	stored := db.Message{Role: "user", Timestamp: at.Format(time.RFC3339Nano), Content: "![image](asset://photo)\n```\n\"text\"\n```"}
	stored.ContentLength = len(stored.Content)
	in := stored
	in.Content = "[image unavailable]\n```\n“text”\n```"
	in.ContentLength = len(in.Content)
	t.Run("file", func(t *testing.T) {
		completed, ok := compareSyncedPrefix([]db.Message{stored}, []db.Message{in}, false)
		require.True(t, ok)
		assert.Empty(t, completed)
	})
	t.Run("sync", func(t *testing.T) {
		content := in.Content
		msgs := []parser.ParsedMessage{{Role: parser.RoleUser, Timestamp: at, Content: content, ContentLength: len(content)}}
		keepChatGPTImages(msgs, []db.Message{stored})
		assert.Equal(t, stored.Content, msgs[0].Content)
		assert.Equal(t, len(msgs[0].Content), msgs[0].ContentLength)
	})
	t.Run("sync extended text", func(t *testing.T) {
		content := in.Content + " more"
		msgs := []parser.ParsedMessage{{Role: parser.RoleUser, Timestamp: at, Content: content, ContentLength: len(content)}}
		keepChatGPTImages(msgs, []db.Message{stored})
		assert.Equal(t, stored.Content+" more", msgs[0].Content)
		assert.Equal(t, len(msgs[0].Content), msgs[0].ContentLength)
	})
	t.Run("sync without saved image", func(t *testing.T) {
		archived := in
		archived.Content = "[image unavailable]\n```\n\"text\"\n```"
		archived.ContentLength = len(archived.Content)
		msgs := []parser.ParsedMessage{{Role: parser.RoleUser, Timestamp: at, Content: in.Content, ContentLength: in.ContentLength}}
		keepChatGPTImages(msgs, []db.Message{archived})
		assert.Equal(t, in.Content, msgs[0].Content)
		assert.Equal(t, in.ContentLength, msgs[0].ContentLength)
	})
}

func TestSameTurnEmptySystemChange(t *testing.T) {
	old := db.Message{SessionID: "chatgpt:legacy", Role: "user"}
	incoming := old
	incoming.IsSystem = true
	assert.True(t, sameTurn(old, incoming))
	assert.False(t, sameTurn(incoming, old))
	old.SessionID, incoming.SessionID = "other", "other"
	assert.False(t, sameTurn(old, incoming))
}

const attachmentChatID = "claude-ai:22222222-2222-4222-8222-222222222222"

func attachmentChat(first string) string {
	return strings.Replace(syncDetail, `"attachments":[]`, `"attachments":[{"file_name":"a","extracted_content":"`+first+`"},{"file_name":"b","extracted_content":"second"}]`, 1)
}

func TestImportClaudeAIReimportKeepsPinsWhenAttachmentGainsText(t *testing.T) {
	for _, tc := range []struct {
		name, prompt, updated string
	}{
		{"first attachment", "Hello", "Hello"},
		{"skip ID-only reimport before update", "Hello", "Hello"},
		{"append message", "Hello", "Hello"},
		{"empty prompt", "", ""},
		{"replace shorter", "Hello", "Hello"},
		{"different prompt without timestamps", "Hello", "Changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, d := t.Context(), testDB(t)
			before := strings.Replace(attachmentChat(""), "Hello", tc.prompt, 1)
			after := strings.Replace(attachmentChat("first"), "Hello", tc.updated, 1)
			if tc.prompt != tc.updated {
				before = strings.Replace(before, `"created_at":"2026-03-01T10:00:00Z","attachments"`, `"attachments"`, 1)
				after = strings.Replace(after, `"created_at":"2026-03-01T10:00:00Z","attachments"`, `"attachments"`, 1)
			}
			withoutIDs := strings.NewReplacer(`"uuid":"root",`, "", `"uuid":"reply",`, "")
			var opts ImportOptions
			const extra = `,{"uuid":"more","sender":"human","text":"More"}]}`
			before = withoutIDs.Replace(before)
			switch tc.name {
			case "empty prompt":
				before = strings.Replace(before, `"extracted_content":"second"`, `"extracted_content":""`, 1)
			case "append message":
				after = strings.TrimSuffix(after, "]}") + extra
			case "replace shorter":
				before = strings.TrimSuffix(before, "]}") + extra
				opts.Replace = []string{attachmentChatID}
			}
			load := func(chat string) []db.Message {
				t.Helper()
				stats, err := ImportClaudeAIWithOptions(ctx, d, strings.NewReader("["+chat+"]"), nil, opts)
				require.NoError(t, err)
				require.Zero(t, stats.Errors)
				rows, err := d.GetAllMessages(ctx, attachmentChatID)
				require.NoError(t, err)
				require.GreaterOrEqual(t, len(rows), 2)
				return rows
			}
			rows := load(before)
			require.Empty(t, rows[0].SourceUUID)
			for i, note := range []string{"prompt", "answer"} {
				_, err := d.PinMessage(ctx, attachmentChatID, rows[i].ID, &note)
				require.NoError(t, err)
			}
			if tc.name == "skip ID-only reimport before update" {
				stats, err := ImportClaudeAIWithOptions(ctx, d, strings.NewReader("["+attachmentChat("")+"]"), nil, opts)
				require.NoError(t, err)
				require.Equal(t, 1, stats.Skipped)
			}
			rows = load(after)
			want := "[Attachment: a]\nfirst\n\n[Attachment: b]\nsecond"
			if tc.name == "replace shorter" {
				require.Len(t, replacedCopies(t, d, attachmentChatID), 1)
			}
			if tc.name == "append message" {
				require.Len(t, rows, 3)
				assert.Equal(t, "more", rows[2].SourceUUID)
			}
			assert.Equal(t, "root", rows[0].SourceUUID)
			assert.Equal(t, "reply", rows[1].SourceUUID)
			if tc.updated != "" {
				want = tc.updated + "\n\n" + want
			}
			assert.Equal(t, want, rows[0].Content)
			pins, err := d.ListPinnedMessages(ctx, attachmentChatID, "")
			require.NoError(t, err)
			notes := map[int64]string{}
			for _, pin := range pins {
				require.NotNil(t, pin.Note)
				notes[pin.MessageID] = *pin.Note
			}
			expected := map[int64]string{rows[1].ID: "answer"}
			if tc.prompt == tc.updated {
				expected[rows[0].ID] = "prompt"
			}
			assert.Equal(t, expected, notes)
		})
	}
}

func assertImportRefusal(t *testing.T, stats ImportStats, id string, reason RefusalReason) {
	t.Helper()
	require.Len(t, stats.Refusals, 1)
	refusal := stats.Refusals[0]
	assert.Equal(t, id, refusal.SessionID)
	assert.Equal(t, reason, refusal.Reason)
	assert.NotEmpty(t, refusal.Detail)
}

func TestImportChatGPTReimportMissingImageWithDocument(t *testing.T) {
	ctx := t.Context()
	d := testDB(t)
	dir, assets := t.TempDir(), t.TempDir()
	export := testjsonl.ChatGPTImageExport()
	for name, data := range export {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(data), 0o644))
	}
	_, err := ImportChatGPT(ctx, d, dir, assets, nil)
	require.NoError(t, err)
	before, err := d.GetAllMessages(ctx, "chatgpt:cg-1")
	require.NoError(t, err)
	require.Len(t, before, 1)
	require.Contains(t, before[0].Content, "asset://")

	next := strings.Replace(export["conversations-000.json"], `"status":"finished_successfully","metadata":{}`, `"status":"finished_successfully","metadata":{"attachments":[{"name":"report.pdf"}]}`, 1)
	f := chatGPTReplaceFixture{d: d, dir: t.TempDir(), assetsDir: assets}
	f.write(t, next)
	stats := f.importWith(t, d)
	require.Empty(t, stats.Refusals)
	after, err := d.GetAllMessages(ctx, "chatgpt:cg-1")
	require.NoError(t, err)
	require.Len(t, after, 1)
	assert.Equal(t, before[0].Content+"\n[Attachment: report.pdf]", after[0].Content)
	session, err := d.GetSession(ctx, "chatgpt:cg-1")
	require.NoError(t, err)
	require.NotNil(t, session.FirstMessage)
	assert.Equal(t, after[0].Content, *session.FirstMessage)
}

func TestImportChatGPTReimportHiddenEmptyAttachment(t *testing.T) {
	old := strings.Replace(chatGPTMarkupConv(`"Reply"`), `"Hello"`, `""`, 1)
	f := newChatGPTReplaceFixture(t, old)
	f.write(t, strings.Replace(old, `"status":"finished_successfully","metadata":{}`, `"status":"finished_successfully","metadata":{"is_visually_hidden_from_conversation":true,"attachments":[{"name":"report.pdf"}]}`, 1))
	stats := f.importWith(t, f.d)
	require.Empty(t, stats.Refusals)
	assert.Equal(t, 1, stats.Skipped)
}

func TestImportChatGPTReimportPartialImagesWithDocument(t *testing.T) {
	t.Parallel()
	export := testjsonl.ChatGPTImageExport()
	const first = `{"content_type":"image_asset_pointer","asset_pointer":"file-service://file-img1"}`
	body := strings.Replace(export["conversations-000.json"], first, first+","+strings.Replace(first, "img1", "img2", 1), 1)
	f := newChatGPTReplaceFixture(t, "[]")
	f.d.SetToolResultImages(config.ToolResultImagesKeep)
	f.write(t, body)
	for _, name := range []string{"file-img1", "file-img2"} {
		require.NoError(t, os.WriteFile(filepath.Join(f.dir, name+".png"), []byte("\x89PNG\r\n\x1a\n"+name), 0o644))
	}
	require.Equal(t, 1, f.importWith(t, f.d).Imported)
	before, err := f.d.GetAllMessages(t.Context(), "chatgpt:cg-1")
	require.NoError(t, err)
	require.Len(t, before, 1)
	require.Len(t, chatGPTImageLink.FindAllString(before[0].Content, -1), 2)

	require.NoError(t, os.Remove(filepath.Join(f.dir, "file-img1.png")))
	f.write(t, strings.Replace(body, `"status":"finished_successfully","metadata":{}`, `"status":"finished_successfully","metadata":{"attachments":[{"name":"report.pdf"}]}`, 1))
	require.Empty(t, f.importWith(t, f.d).Refusals)
	after, err := f.d.GetAllMessages(t.Context(), "chatgpt:cg-1")
	require.NoError(t, err)
	require.Len(t, after, 1)
	assert.Equal(t, before[0].Content+"\n[Attachment: report.pdf]", after[0].Content)
	page, err := f.d.Search(t.Context(), db.SearchFilter{Query: "report"})
	require.NoError(t, err)
	assert.Len(t, page.Results, 1)
}

func TestImportChatGPTArchivedRequests(t *testing.T) {
	for _, tc := range []struct {
		name, recipient, stored, input, reply string
		results                               []chatGPTNodeSpec
	}{
		{"image", "dalle", "Draw a cat", "Draw a cat", "[image unavailable]", []chatGPTNodeSpec{{"tool", "multimodal_text", "image"}}},
		{"browser", "browser", "Find cats", "Find cats", "", []chatGPTNodeSpec{{"tool", "tether_quote", "quote"}, {"tool", "tether_browsing_display", "display"}}},
		{"partial", "bio", "User likes", "User likes cats", "", nil},
		{"empty", "bio", "", "", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nodes := []chatGPTNodeSpec{{"user", "text", "Cats"}, {"assistant", "text", tc.stored}}
			nodes = append(nodes, tc.results...)
			nodes = append(nodes, chatGPTNodeSpec{"assistant", "text", "Done"})
			old := strings.Replace(chatGPTChainConvID(chatGPTSyncID, nodes...), `"text":"image"`, `"parts":[{"content_type":"image_asset_pointer","asset_pointer":"file-service://cat"}]`, 1)
			f := newChatGPTReplaceFixture(t, old)
			detail := strings.Replace(old, `"role":"assistant"}`, `"role":"assistant"},"recipient":"`+tc.recipient+`"`, 1)
			if tc.input != tc.stored {
				detail = strings.Replace(detail, tc.stored, tc.input, 1)
			}
			f.write(t, detail)
			stats := f.importWith(t, f.d)
			require.Zero(t, stats.Errors)
			rows, err := f.d.GetAllMessages(t.Context(), "chatgpt:"+chatGPTSyncID)
			require.NoError(t, err)
			if tc.input == "" {
				require.Equal(t, []string{"Cats", "Done"}, messageContents(rows))
				return
			}
			require.Equal(t, []string{"Cats", tc.reply, "Done"}, messageContents(rows))
			calls := rows[1].ToolCalls
			if tc.recipient == "browser" {
				require.Len(t, calls, 3)
				assert.Equal(t, "web_search", calls[0].ToolName)
				assert.Equal(t, "web_search", calls[1].ToolName)
				calls = calls[2:]
			}
			require.Len(t, calls, 1)
			assert.Equal(t, tc.recipient, calls[0].ToolName)
		})
	}
}

func TestImportChatGPTArchivedImageRequestWithoutImageFile(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, prompt, later string }{
		{"same prompt", "Draw a cat", "Draw a cat"},
		{"curly quotes", "Draw a “cat”", "Draw a “cat”"},
		{"changed prompt", "Draw a cat", "Draw a dog"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			nodes := []chatGPTNodeSpec{{"user", "text", "Cats"}, {"assistant", "code", tc.prompt}, {"tool", "multimodal_text", "image"}}
			old := strings.Replace(chatGPTChainConvID(chatGPTSyncID, nodes...), `"text":"image"`, `"parts":[{"content_type":"image_asset_pointer","asset_pointer":"file-service://file-cat"}]`, 1)
			f := newChatGPTReplaceFixture(t, "[]")
			f.write(t, old)
			asset := filepath.Join(f.dir, "file-cat.png")
			require.NoError(t, os.WriteFile(asset, []byte("\x89PNG\r\n\x1a\ncat"), 0o644))
			require.Equal(t, 1, f.importWith(t, f.d).Imported)
			before, err := f.d.GetAllMessages(t.Context(), "chatgpt:"+chatGPTSyncID)
			require.NoError(t, err)
			require.Len(t, before, 2)

			require.NoError(t, os.Remove(asset))
			later := strings.Replace(old, `"role":"assistant"}`, `"role":"assistant"},"recipient":"dalle"`, 1)
			f.write(t, strings.Replace(later, tc.prompt, tc.later, 1))
			stats := f.importWith(t, f.d)
			after, err := f.d.GetAllMessages(t.Context(), "chatgpt:"+chatGPTSyncID)
			require.NoError(t, err)
			require.Len(t, after, 2)
			if tc.prompt != tc.later {
				require.Len(t, stats.Refusals, 1)
				assert.Equal(t, before[1].Content, after[1].Content)
				assert.Empty(t, after[1].ToolCalls)
				return
			}
			require.Empty(t, stats.Refusals)
			assert.Equal(t, chatGPTImageLink.FindString(before[1].Content), after[1].Content)
			require.Len(t, after[1].ToolCalls, 1)
			assert.Equal(t, "dalle", after[1].ToolCalls[0].ToolName)
		})
	}
}

func TestImportChatGPTArchivedImageRequestRestoresImage(t *testing.T) {
	t.Parallel()
	nodes := []chatGPTNodeSpec{{"user", "text", "Cats"}, {"assistant", "code", "Draw a cat"}, {"tool", "multimodal_text", "image"}}
	text := strings.Replace(chatGPTChainConvID(chatGPTSyncID, nodes...), `"text":"image"`, `"parts":[{"content_type":"image_asset_pointer","asset_pointer":"file-service://file-cat"}]`, 1)
	call := strings.Replace(text, `"role":"assistant"}`, `"role":"assistant"},"recipient":"dalle"`, 1)
	for _, tc := range []struct {
		name, old string
		archive   config.ArchiveContent
	}{
		{"full", text, config.ArchiveContentFull},
		{"transcripts archived as text", text, config.ArchiveContentTranscripts},
		{"transcripts archived as call", call, config.ArchiveContentTranscripts},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newChatGPTReplaceFixture(t, "[]")
			f.d.SetArchiveContent(tc.archive)
			f.write(t, tc.old)
			require.Equal(t, 1, f.importWith(t, f.d).Imported)
			before, err := f.d.GetAllMessages(t.Context(), "chatgpt:"+chatGPTSyncID)
			require.NoError(t, err)
			require.Len(t, before, 2)
			require.Contains(t, before[1].Content, parser.ImageUnavailable)

			f.write(t, call)
			require.NoError(t, os.WriteFile(filepath.Join(f.dir, "file-cat.png"), []byte("\x89PNG\r\n\x1a\ncat"), 0o644))
			stats := f.importWith(t, f.d)
			require.Empty(t, stats.Refusals)
			rows, err := f.d.GetAllMessages(t.Context(), "chatgpt:"+chatGPTSyncID)
			require.NoError(t, err)
			require.Len(t, rows, 2)
			assert.NotContains(t, rows[1].Content, parser.ImageUnavailable)
			assert.Regexp(t, `!\[image\]\(asset://[^)]+\)$`, rows[1].Content)
			assert.Equal(t, len(rows[1].Content), rows[1].ContentLength)
			switch {
			case tc.archive == config.ArchiveContentFull:
				assert.True(t, strings.HasPrefix(rows[1].Content, "!["), rows[1].Content)
				require.Len(t, rows[1].ToolCalls, 1)
				assert.Equal(t, "dalle", rows[1].ToolCalls[0].ToolName)
			case tc.old == text:
				assert.Contains(t, rows[1].Content, "Draw a cat")
				assert.Empty(t, rows[1].ToolCalls)
			default:
				require.Len(t, rows[1].ToolCalls, 1)
			}
		})
	}
}

// A reply that was never a tool request gets no calls from an export re-import.
func TestImportChatGPTGrownReplyGainsNoCall(t *testing.T) {
	t.Parallel()
	nodes := []chatGPTNodeSpec{{"user", "text", "Cats"}, {"assistant", "text", "Looking"}}
	f := newChatGPTReplaceFixture(t, chatGPTChainConvID(chatGPTSyncID, nodes...))
	nodes[1] = chatGPTNodeSpec{"assistant", "text", "Looking now"}
	nodes = append(nodes, chatGPTNodeSpec{"tool", "tether_quote", "quote"})
	f.write(t, chatGPTChainConvID(chatGPTSyncID, nodes...))
	require.Zero(t, f.importWith(t, f.d).Errors)
	rows, err := f.d.GetAllMessages(t.Context(), "chatgpt:"+chatGPTSyncID)
	require.NoError(t, err)
	require.Equal(t, []string{"Cats", "Looking now"}, messageContents(rows))
	assert.Empty(t, rows[1].ToolCalls)
}

// A full-storage re-import restores request inputs the transcripts policy
// dropped, and keeps inputs already stored.
func TestImportChatGPTRestoresRequestInputs(t *testing.T) {
	t.Parallel()
	conv := chatGPTChainConvID(chatGPTSyncID,
		chatGPTNodeSpec{"user", "text", "Plan lunch"},
		chatGPTNodeSpec{"assistant", "code", "lunch"},
		chatGPTNodeSpec{"assistant", "text", "User is vegetarian."},
		chatGPTNodeSpec{"assistant", "text", "Done."},
	)
	conv = strings.Replace(conv, `"content":{"content_type":"code"`, `"recipient":"web","content":{"content_type":"code"`, 1)
	conv = strings.Replace(conv, `"content":{"content_type":"text","parts":["User`, `"recipient":"bio","content":{"content_type":"text","parts":["User`, 1)
	f := newChatGPTReplaceFixture(t, "[]")
	inputs := func() []string {
		rows, err := f.d.GetAllMessages(t.Context(), "chatgpt:"+chatGPTSyncID)
		require.NoError(t, err)
		require.Len(t, rows, 4)
		require.Len(t, rows[1].ToolCalls, 1)
		require.Len(t, rows[2].ToolCalls, 1)
		return []string{rows[1].ToolCalls[0].InputJSON, rows[2].ToolCalls[0].InputJSON}
	}
	f.d.SetArchiveContent(config.ArchiveContentTranscripts)
	f.write(t, conv)
	require.Equal(t, 1, f.importWith(t, f.d).Imported)
	require.Equal(t, []string{"", ""}, inputs())

	// A handle never loosens its policy, so full storage needs a new one.
	full, err := archivedb.Wrap(db.Open(t.Context(), f.d.Path()))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, full.Close()) })
	f.d = full
	assert.Equal(t, 1, f.importWith(t, f.d).Updated)
	restored := []string{`{"text":"lunch"}`, `{"text":"User is vegetarian."}`}
	assert.Equal(t, restored, inputs())
	assert.Equal(t, 1, f.importWith(t, f.d).Skipped)

	details := 0
	_, err = syncChatGPT(t.Context(), full, chatGPTSyncFetch(t, "1706745720", strings.Trim(conv, "[]"), &details), BrowserSyncOptions{}, nil)
	require.NoError(t, err)
	require.Equal(t, 1, details)
	assert.Empty(t, replacedCopies(t, full, "chatgpt:"+chatGPTSyncID))
	assert.Equal(t, restored, inputs())

	f.write(t, strings.Replace(conv, `"text":"lunch"`, `"text":"dinner"`, 1))
	assert.Equal(t, 1, f.importWith(t, f.d).Skipped)
	assert.Equal(t, restored, inputs())
}

func TestImportClaudeAIAppendExpiresToolImage(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := testDB(t)
	d.SetAssetsDir(t.TempDir())
	d.SetToolResultImages(config.ToolResultImagesOffload)
	const prefix = `[{"uuid":"image","created_at":"2024-01-01T09:00:00Z","updated_at":"2024-01-01T09:01:00Z","chat_messages":[
		{"uuid":"q1","sender":"human","created_at":"2024-01-01T09:00:00Z","text":"Show image"},
		{"uuid":"a1","sender":"assistant","created_at":"2024-01-01T09:00:30Z","content":[
			{"type":"tool_use","id":"shot","name":"Read","input":{}},
			{"type":"tool_result","tool_use_id":"shot","content":[
				{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAEC"}}]}]}`
	export := prefix + `]}]`
	stats, err := ImportClaudeAI(ctx, d, strings.NewReader(export), nil)
	require.NoError(t, err)
	require.Equal(t, 1, stats.Imported)
	files, err := os.ReadDir(d.AssetsDir())
	require.NoError(t, err)
	require.Len(t, files, 1)
	d.ToolPayloadRetentionDays = 30
	grown := prefix + `,
		{"uuid":"q2","sender":"human","created_at":"2024-01-01T09:01:00Z","text":"Continue"}]}]`
	stats, err = ImportClaudeAI(ctx, d, strings.NewReader(grown), nil)
	require.NoError(t, err)
	require.Equal(t, 1, stats.Updated)
	msgs, err := d.GetAllMessages(ctx, "claude-ai:image")
	require.NoError(t, err)
	require.Len(t, msgs, 3)
	require.Len(t, msgs[1].ToolCalls, 1)
	require.Empty(t, msgs[1].ToolCalls[0].ResultContent)
	require.NoFileExists(t, filepath.Join(d.AssetsDir(), files[0].Name()))
}
