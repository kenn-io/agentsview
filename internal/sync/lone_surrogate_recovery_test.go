package sync_test

import (
	"database/sql"
	"encoding/json/jsontext"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/importer"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/providers"
	syncengine "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/sync/sourcefile"
	"go.kenn.io/agentsview/internal/sync/syncenv"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func copyCorpusWithSurrogate(
	t *testing.T, corpusRel, targetFileRel, oldSubstr, newSubstr string,
) string {
	t.Helper()
	srcRoot := filepath.Join("..", "parser", "testdata", "data-version-corpus", corpusRel)
	dstRoot := t.TempDir()
	err := filepath.WalkDir(srcRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(srcRoot, path)
		if err != nil {
			return err
		}
		dst := filepath.Join(dstRoot, rel)
		if d.IsDir() {
			return os.MkdirAll(dst, 0o755)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(dst, data, 0o644)
	})
	require.NoError(t, err)

	target := filepath.Join(dstRoot, targetFileRel)
	data, err := os.ReadFile(target)
	require.NoError(t, err)
	s := string(data)
	require.Contains(t, s, oldSubstr, "fixture %s missing expected substring", target)
	updated := strings.Replace(s, oldSubstr, newSubstr, 1)
	require.NoError(t, os.WriteFile(target, []byte(updated), 0o644))
	return dstRoot
}

func assertAnyMessageContains(t *testing.T, archive *archivedb.DB, needle string) {
	t.Helper()
	page, err := archive.ListSessions(t.Context(), db.SessionFilter{Limit: 100})
	require.NoError(t, err)
	require.NotEmpty(t, page.Sessions, "expected at least one archived session")
	for _, sess := range page.Sessions {
		msgs, err := archive.GetAllMessages(t.Context(), sess.ID)
		require.NoError(t, err)
		for _, m := range msgs {
			if strings.Contains(m.Content, needle) {
				return
			}
		}
		if sess.DisplayName != nil && strings.Contains(*sess.DisplayName, needle) ||
			sess.FirstMessage != nil && strings.Contains(*sess.FirstMessage, needle) {
			return
		}
	}
	require.Failf(t, "missing expected text", "no archived session or message contained %q", needle)
}

func TestSyncHandlesLoneUTF16SurrogatesAcrossProviders(t *testing.T) {
	t.Parallel()

	corpusCases := []struct {
		name      string
		agent     parser.AgentType
		corpusRel string
		targetRel string
		oldSubstr string
		newSubstr string
	}{
		{
			name:      "roocode",
			agent:     parser.AgentRooCode,
			corpusRel: "roocode",
			targetRel: filepath.Join("tasks", "test-task-tools", "ui_messages.json"),
			oldSubstr: "Fix the bug in main.go",
			newSubstr: `Fix the bug \ud83d in main.go`,
		},
		{
			name:      "vscode_copilot_json",
			agent:     parser.AgentVSCodeCopilot,
			corpusRel: "vscode-copilot",
			targetRel: filepath.Join("workspaceStorage", "workspace-hash", "chatSessions", "terminal.json"),
			oldSubstr: "Run tests",
			newSubstr: `Run tests \ud83d now`,
		},
		{
			name:      "vscode_copilot_jsonl",
			agent:     parser.AgentVSCodeCopilot,
			corpusRel: "vscode-copilot",
			targetRel: filepath.Join("workspaceStorage", "workspace-hash", "chatSessions", "rewind.jsonl"),
			oldSubstr: `"first"`,
			newSubstr: `"first \ud83d ok"`,
		},
		{
			name:      "cline",
			agent:     parser.AgentCline,
			corpusRel: "cline",
			targetRel: filepath.Join("data", "sessions", "sample_session", "sample_session.messages.json"),
			oldSubstr: "Calibrate orbital telescope",
			newSubstr: `Calibrate \ud83d orbital telescope`,
		},
		{
			name:      "codebuff",
			agent:     parser.AgentCodebuff,
			corpusRel: "codebuff",
			targetRel: filepath.Join("project", "chats", "2026-07-15T20-01-32.065Z", "chat-messages.json"),
			oldSubstr: `"blocks": [`,
			newSubstr: `"blocks": [{"type": "text", "content": "check \ud83d"},`,
		},
		{
			name:      "cortex",
			agent:     parser.AgentCortex,
			corpusRel: "cortex",
			targetRel: "11111111-2222-3333-4444-555555555555.json",
			oldSubstr: "Read main.go",
			newSubstr: `Read \ud83d main.go`,
		},
		{
			name:      "cowork",
			agent:     parser.AgentCowork,
			corpusRel: "cowork",
			targetRel: filepath.Join("org", "ws", "local_50000000-0000-4000-8000-000000000001.json"),
			oldSubstr: `"Demo"`,
			newSubstr: `"Demo \ud83d"`,
		},
		{
			name:      "deepseek_harness",
			agent:     parser.AgentDeepSeekHarness,
			corpusRel: "deepseek-harness",
			targetRel: filepath.Join("--workspace-example--", "watch-id", "session.v4.jsonl"),
			oldSubstr: `"text":"hello"`,
			newSubstr: `"text":"hello \ud83d"`,
		},
		{
			name:      "kilo_legacy",
			agent:     parser.AgentKiloLegacy,
			corpusRel: "kilo-legacy",
			targetRel: filepath.Join("tasks", "session", "ui_messages.json"),
			oldSubstr: "Review the new parser implementation",
			newSubstr: `Review \ud83d the new parser implementation`,
		},
		{
			name:      "kiro",
			agent:     parser.AgentKiro,
			corpusRel: "kiro",
			targetRel: "session.jsonl",
			oldSubstr: "Kiro answer",
			newSubstr: `Kiro \ud83d answer`,
		},
		{
			name:      "kiro_ide",
			agent:     parser.AgentKiroIDE,
			corpusRel: "kiro-ide",
			targetRel: filepath.Join("workspace-sessions", "encoded-workspace", "session.json"),
			oldSubstr: "New IDE answer",
			newSubstr: `New \ud83d IDE answer`,
		},
		{
			name:      "opencodereview",
			agent:     parser.AgentOpenCodeReview,
			corpusRel: "opencodereview",
			targetRel: filepath.Join("project", "11111111-1111-4111-8111-111111111111.jsonl"),
			oldSubstr: "I'll review the changes",
			newSubstr: `I'll review \ud83d the changes`,
		},
		{
			name:      "posit_assistant",
			agent:     parser.AgentPositAssistant,
			corpusRel: "posit-assistant",
			targetRel: filepath.Join("a1b2c3d4", "11111111", "lm-messages.jsonl"),
			oldSubstr: "How do I load the sales data?",
			newSubstr: `How do I load \ud83d the sales data?`,
		},
		{
			name:      "positron",
			agent:     parser.AgentPositron,
			corpusRel: "positron",
			targetRel: filepath.Join("workspaceStorage", "workspace-hash", "chatSessions", "session.json"),
			oldSubstr: "Hello, help me with R code",
			newSubstr: `Hello, help \ud83d me with R code`,
		},
		{
			name:      "reasonix",
			agent:     parser.AgentReasonix,
			corpusRel: "reasonix",
			targetRel: filepath.Join("projects", "project", "sessions", "session-123.events.jsonl"),
			oldSubstr: "Read the file",
			newSubstr: `Read \ud83d the file`,
		},
		{
			name:      "vibe",
			agent:     parser.AgentVibe,
			corpusRel: "vibe",
			targetRel: filepath.Join("session_20260613_123456_abc123def", "messages.jsonl"),
			oldSubstr: "Read the README file",
			newSubstr: `Read \ud83d the README file`,
		},
	}

	for _, tc := range corpusCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := copyCorpusWithSurrogate(t, tc.corpusRel, tc.targetRel, tc.oldSubstr, tc.newSubstr)

			archive := dbtest.OpenTestDB(t)
			engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{tc.agent: {root}},
				Machine:   "local",
			})
			t.Cleanup(engine.Close)

			stats := engine.SyncAll(t.Context(), nil)
			assert.Equal(t, 0, stats.Failed, "sync failed for %s", tc.name)
			assert.GreaterOrEqual(t, stats.Synced, 1, "expected synced session for %s", tc.name)
			assertAnyMessageContains(t, archive, "\ufffd")
		})
	}

	t.Run("codex_preserves_message_with_lone_surrogate", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		path := filepath.Join(root, "rollout-2026-10-01T10-00-00-33333333-3333-4333-8333-333333333333.jsonl")
		require.NoError(t, os.WriteFile(path, []byte(
			`{"timestamp":"2026-10-01T10:00:00Z","type":"session_meta","payload":{"id":"33333333-3333-4333-8333-333333333333","cwd":"/workspace/project-a"}}`+"\n"+
				`{"timestamp":"2026-10-01T10:00:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Emoji \ud83d prompt"}]}}`+"\n"+
				`{"timestamp":"2026-10-01T10:00:02Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Done"}]}}`+"\n",
		), 0o644))

		archive := dbtest.OpenTestDB(t)
		engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}},
			Machine:   "local",
		})
		t.Cleanup(engine.Close)

		stats := engine.SyncAll(t.Context(), nil)
		assert.Equal(t, 0, stats.Failed)
		assert.Equal(t, 1, stats.Synced)
		msgs, err := archive.GetAllMessages(t.Context(), "codex:33333333-3333-4333-8333-333333333333")
		require.NoError(t, err)
		require.Len(t, msgs, 2)
		assert.Equal(t, "Emoji \ufffd prompt", msgs[0].Content)
	})

	t.Run("pi_preserves_message_with_lone_surrogate", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		projDir := filepath.Join(root, "--workspace-project-a--")
		require.NoError(t, os.MkdirAll(projDir, 0o755))
		path := filepath.Join(projDir, "2026-10-01T10-00-00_pi-surrogate-1.jsonl")
		require.NoError(t, os.WriteFile(path, []byte(
			`{"type":"session","id":"pi-surrogate-1","timestamp":"2026-10-01T10:00:00Z","cwd":"/workspace/project-a"}`+"\n"+
				`{"type":"message","id":"m1","timestamp":"2026-10-01T10:00:01Z","message":{"role":"user","content":"Pi \ud83d prompt"}}`+"\n"+
				`{"type":"message","id":"m2","parentId":"m1","timestamp":"2026-10-01T10:00:02Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"tc1","name":"agent__intent","arguments":{"summary":"Check \ud83d intent"}},{"type":"text","text":"Pi \ud83d answer"}]}}`+"\n",
		), 0o644))

		archive := dbtest.OpenTestDB(t)
		engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentPi: {root}},
			Machine:   "local",
		})
		t.Cleanup(engine.Close)

		stats := engine.SyncAll(t.Context(), nil)
		assert.Equal(t, 0, stats.Failed)
		assert.Equal(t, 1, stats.Synced)
		msgs, err := archive.GetAllMessages(t.Context(), "pi:pi-surrogate-1")
		require.NoError(t, err)
		require.Len(t, msgs, 2)
		assert.Equal(t, "Pi \ufffd prompt", msgs[0].Content)
		assert.Contains(t, msgs[1].Content, "Pi \ufffd answer")
	})

	t.Run("evener_lone_surrogate", func(t *testing.T) {
		t.Parallel()
		evenerRoot := copyCorpusWithSurrogate(t, "evener",
			filepath.Join("sessions", "session.transcript.jsonl"),
			"/workspace/project", `/workspace/\ud83d/project`,
		)
		evenerPath := filepath.Join(evenerRoot, "sessions", "session.transcript.jsonl")
		evenerData, err := os.ReadFile(evenerPath)
		require.NoError(t, err)
		evenerText := strings.Replace(string(evenerData), `"Question"`, `"Question \ud83d msg"`, 1)
		evenerText = strings.Replace(evenerText, `"Hello"`, "\"Hello \xff reply\"", 1)
		require.NoError(t, os.WriteFile(evenerPath, []byte(evenerText), 0o644))

		archive := dbtest.OpenTestDB(t)
		engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{
				parser.AgentEvener: {evenerRoot},
			},
			Machine: "local",
		})
		t.Cleanup(engine.Close)

		stats := engine.SyncAll(t.Context(), nil)
		assert.Equal(t, 0, stats.Failed)
		assert.Equal(t, 3, stats.Synced)

		evenerMsgs, err := archive.GetAllMessages(t.Context(), "evener:session")
		require.NoError(t, err)
		require.Len(t, evenerMsgs, 2)
		assert.Equal(t, "Question \ufffd msg", evenerMsgs[0].Content)
		assert.Equal(t, "Hello \ufffd reply", evenerMsgs[1].Content)
	})
}

func TestImportClaudeAILoneSurrogateImportsAllConversations(t *testing.T) {
	t.Parallel()
	archive := dbtest.OpenTestDB(t)
	exportJSON := `[
		{
			"uuid": "conv-1",
			"name": "First",
			"created_at": "2026-10-01T10:00:00Z",
			"updated_at": "2026-10-01T10:01:00Z",
			"chat_messages": [
				{"uuid": "m1", "sender": "human", "text": "Hello one", "created_at": "2026-10-01T10:00:00Z"},
				{"uuid": "m2", "sender": "assistant", "text": "Reply one", "created_at": "2026-10-01T10:01:00Z"}
			]
		},
		{
			"uuid": "conv-2",
			"name": "Has \ud83d surrogate",
			"created_at": "2026-10-01T11:00:00Z",
			"updated_at": "2026-10-01T11:01:00Z",
			"chat_messages": [
				{"uuid": "m3", "sender": "human", "text": "Broken \ud83d emoji", "created_at": "2026-10-01T11:00:00Z"},
				{"uuid": "m4", "sender": "assistant", "text": "Handled \ud83d ok", "created_at": "2026-10-01T11:01:00Z"}
			]
		},
		{
			"uuid": "conv-3",
			"name": "Third",
			"created_at": "2026-10-01T12:00:00Z",
			"updated_at": "2026-10-01T12:01:00Z",
			"chat_messages": [
				{"uuid": "m5", "sender": "human", "text": "Hello three", "created_at": "2026-10-01T12:00:00Z"},
				{"uuid": "m6", "sender": "assistant", "text": "Reply three", "created_at": "2026-10-01T12:01:00Z"}
			]
		}
	]`

	stats, err := importer.ImportClaudeAIWithOptions(
		t.Context(), archive, strings.NewReader(exportJSON), nil, importer.ImportOptions{}, "local",
	)
	require.NoError(t, err)
	assert.Equal(t, 3, stats.Imported)
	assert.Equal(t, 0, stats.Errors)
	msgs, err := archive.GetAllMessages(t.Context(), "claude-ai:conv-2")
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	assert.Equal(t, "Broken \ufffd emoji", msgs[0].Content)
	assert.Equal(t, "Handled \ufffd ok", msgs[1].Content)
}

func TestScopedUpgrade296RecoversLoneSurrogatesAndSkipsCleanClaude(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	claudeRoot := t.TempDir()
	projDir := filepath.Join(claudeRoot, "-workspace-project-a")
	require.NoError(t, os.MkdirAll(projDir, 0o755))

	cleanPath := filepath.Join(projDir, "clean-session.jsonl")
	require.NoError(t, os.WriteFile(cleanPath, []byte(
		`{"type":"user","uuid":"u1","timestamp":"2026-10-01T10:00:00Z","message":{"role":"user","content":"Original clean prompt"}}`+"\n"+
			`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-10-01T10:00:01Z","message":{"id":"msg_1","role":"assistant","content":[{"type":"text","text":"Clean reply"}]}}`+"\n",
	), 0o644))

	surrogatePath := filepath.Join(projDir, "surrogate-session.jsonl")
	require.NoError(t, os.WriteFile(surrogatePath, []byte(
		`{"type":"user","uuid":"u1","timestamp":"2026-10-01T10:00:00Z","message":{"role":"user","content":"First prompt"}}`+"\n"+
			`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-10-01T10:00:01Z","message":{"id":"msg_1","role":"assistant","content":[{"type":"text","text":"Broken \ud83d emoji"}]}}`+"\n",
	), 0o644))

	skippedPath := filepath.Join(projDir, "skipped-surrogate.jsonl")
	require.NoError(t, os.WriteFile(skippedPath, []byte(
		`{"type":"user","uuid":"u1","timestamp":"2026-10-01T10:00:00Z","message":{"role":"user","content":"Only \ud83d prompt"}}`+"\n",
	), 0o644))

	archive := dbtest.OpenTestDB(t)
	cfg := syncengine.EngineConfig{
		Machine: "local",
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {claudeRoot},
		},
	}
	eng := syncengine.NewEngine(ctx, archive, cfg)
	require.Zero(t, eng.SyncAll(ctx, nil).Failed)
	eng.Close()

	// Simulate an archive at data version 294 where:
	// - clean-session holds a sentinel saved prompt (must NOT be reparsed),
	// - surrogate-session was archived without the broken reply (must be reparsed),
	// - skipped-surrogate was cached in skipped_files with no session row (must be retried).
	claudeProvider, ok := providers.New(parser.AgentClaude, parser.ProviderConfig{
		Roots:   []string{claudeRoot},
		Machine: "local",
	})
	require.True(t, ok)
	skippedRef, found, err := claudeProvider.FindSource(ctx, parser.FindSourceRequest{StoredFilePath: skippedPath})
	require.NoError(t, err)
	require.True(t, found)
	skippedFP, err := claudeProvider.Fingerprint(ctx, skippedRef)
	require.NoError(t, err)
	skippedCacheKey := sourcefile.ProviderProcessCacheKey(
		parser.DiscoveredFile{Path: skippedPath, Agent: parser.AgentClaude},
		skippedRef,
		skippedFP,
		claudeProvider.Capabilities().Sync,
	)

	require.NoError(t, archive.Update(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE id = 'skipped-surrogate'`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO skipped_files (file_path, file_mtime) VALUES (?, ?)`, skippedCacheKey, skippedFP.MTimeNS)
		return err
	}))

	// Confirm the seeded skipped_files entry actually suppresses parsing before
	// the upgrade so the post-upgrade recovery assertion proves retry behavior.
	preUpgradeEng := syncengine.NewEngine(ctx, archive, cfg)
	require.Zero(t, preUpgradeEng.SyncAll(ctx, nil).Failed)
	preUpgradeEng.Close()
	preSkippedMsgs, err := archive.GetAllMessages(ctx, "skipped-surrogate")
	require.NoError(t, err)
	require.Empty(t, preSkippedMsgs, "seeded skipped_files key must suppress parsing prior to upgrade")

	require.NoError(t, archive.Update(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE messages SET content = 'saved clean prompt' WHERE session_id = 'clean-session' AND ordinal = 0`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM messages WHERE session_id = 'surrogate-session' AND ordinal = 1`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET data_version = 294`); err != nil {
			return err
		}
		return db.WriteUserVersion(ctx, tx, 294)
	}))

	dbPath := archive.Path()
	require.NoError(t, archive.Close())

	reopened, err := archivedb.Wrap(db.OpenIsolated(ctx, dbPath))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })

	eng2 := syncengine.NewEngine(ctx, reopened, cfg)
	t.Cleanup(eng2.Close)
	require.Zero(t, eng2.SyncAll(ctx, nil).Failed)

	// Clean session was NOT reparsed.
	cleanMsgs, err := reopened.GetAllMessages(ctx, "clean-session")
	require.NoError(t, err)
	require.Len(t, cleanMsgs, 2)
	assert.Equal(t, "saved clean prompt", cleanMsgs[0].Content)

	// Surrogate session WAS reparsed and recovered the replacement character.
	surrogateMsgs, err := reopened.GetAllMessages(ctx, "surrogate-session")
	require.NoError(t, err)
	require.Len(t, surrogateMsgs, 2)
	assert.Equal(t, "Broken \ufffd emoji", surrogateMsgs[1].Content)

	// Previously skipped file WAS retried and archived.
	skippedMsgs, err := reopened.GetAllMessages(ctx, "skipped-surrogate")
	require.NoError(t, err)
	require.Len(t, skippedMsgs, 1)
	assert.Equal(t, "Only \ufffd prompt", skippedMsgs[0].Content)
}

func TestScopedUpgrade298RecoversFxLoneSurrogate(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	fxRoot := t.TempDir()
	sessionDir := filepath.Join(fxRoot, "fx-surrogate-1")
	require.NoError(t, os.MkdirAll(sessionDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(sessionDir, "session.json"), []byte(
		`{"schema_version":4,"title":"Fx surrogate","workspace_root":"/workspace/project-a","created_at_ms":1760000000000,"updated_at_ms":1760000002000}`,
	), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(sessionDir, "events.jsonl"), []byte(
		`{"schema_version":3,"timestamp_ms":1760000000000,"event":{"user":{"text":"Run check"}}}`+"\n"+
			`{"schema_version":3,"timestamp_ms":1760000001000,"event":{"tool_call":{"call_id":"call-1","tool_name":"shell","arguments_json":"{\"command\":\"echo a\\ud83db\"}"}}}`+"\n",
	), 0o644))

	archive := dbtest.OpenTestDB(t)
	cfg := syncengine.EngineConfig{
		Machine: "local",
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentFx: {fxRoot},
		},
	}
	eng := syncengine.NewEngine(ctx, archive, cfg)
	require.Zero(t, eng.SyncAll(ctx, nil).Failed)
	eng.Close()

	// Simulate an archived v296 fx session holding the pre-298 unsanitized lone
	// surrogate in tool_calls.input_json while the source files remain unchanged.
	const staleInput = `{"command":"echo a\ud83db"}`
	require.NoError(t, archive.Update(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`UPDATE tool_calls SET input_json = ? WHERE session_id = 'fx:fx-surrogate-1'`,
			staleInput,
		); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET data_version = 296`); err != nil {
			return err
		}
		return db.WriteUserVersion(ctx, tx, 296)
	}))

	dbPath := archive.Path()
	require.NoError(t, archive.Close())

	reopened, err := archivedb.Wrap(db.OpenIsolated(ctx, dbPath))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })

	eng2 := syncengine.NewEngine(ctx, reopened, cfg)
	t.Cleanup(eng2.Close)
	require.Zero(t, eng2.SyncAll(ctx, nil).Failed)

	msgs, err := reopened.GetAllMessages(ctx, "fx:fx-surrogate-1")
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	require.Len(t, msgs[1].ToolCalls, 1)
	assert.Equal(t, "{\"command\":\"echo a\ufffdb\"}", msgs[1].ToolCalls[0].InputJSON)
	assert.True(t, jsontext.Value(msgs[1].ToolCalls[0].InputJSON).IsValid())
	assert.Equal(t, db.DataVersion, reopened.GetSessionDataVersion(ctx, "fx:fx-surrogate-1"))
}

func TestDamagedSessionIDsDoNotCollapseAcrossFiles(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	t.Run("cortex", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		for i, bad := range []byte{0xff, 0xfe} {
			fname := filepath.Join(root, fmt.Sprintf("11111111-1111-4111-8111-11111111111%d.json", i+1))
			body := append([]byte(`{"session_id":"m-`), bad)
			body = append(body, []byte(`","working_directory":"/workspace/project-a","history":[{"role":"user","id":"u1","user_sent_time":"2026-10-01T10:00:00Z","content":[{"type":"text","text":"hi"}]}]}`)...)
			require.NoError(t, os.WriteFile(fname, body, 0o644))
		}
		archive := dbtest.OpenTestDB(t)
		eng := syncengine.NewEngine(ctx, archive, syncengine.EngineConfig{
			Machine:   "local",
			AgentDirs: map[parser.AgentType][]string{parser.AgentCortex: {root}},
		})
		t.Cleanup(eng.Close)
		stats := eng.SyncAll(ctx, nil)
		assert.Equal(t, 0, stats.Synced)
		assert.Equal(t, 2, stats.Failed)
	})

	t.Run("kiro_ide", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		wsDir := filepath.Join(root, "workspace-sessions", "d29ya3NwYWNl")
		require.NoError(t, os.MkdirAll(wsDir, 0o755))
		for i, bad := range []byte{0xff, 0xfe} {
			fname := filepath.Join(wsDir, fmt.Sprintf("22222222-2222-4222-8222-22222222222%d.json", i+1))
			body := append([]byte(`{"sessionId":"m-`), bad)
			body = append(body, []byte(`","workspaceDirectory":"/workspace/project-a","history":[{"message":{"role":"user","content":"hi"}}]}`)...)
			require.NoError(t, os.WriteFile(fname, body, 0o644))
		}
		archive := dbtest.OpenTestDB(t)
		eng := syncengine.NewEngine(ctx, archive, syncengine.EngineConfig{
			Machine:   "local",
			AgentDirs: map[parser.AgentType][]string{parser.AgentKiroIDE: {root}},
		})
		t.Cleanup(eng.Close)
		stats := eng.SyncAll(ctx, nil)
		assert.Equal(t, 0, stats.Synced)
		assert.Equal(t, 2, stats.Failed)
	})

	t.Run("vibe", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		for i, bad := range []byte{0xff, 0xfe} {
			sdir := filepath.Join(root, fmt.Sprintf("session_20261001_10000%d_aaaa000%d", i+1, i+1))
			require.NoError(t, os.MkdirAll(sdir, 0o755))
			meta := append([]byte(`{"session_id":"m-`), bad)
			meta = append(meta, []byte(`","start_time":"2026-10-01T10:00:00Z","end_time":"2026-10-01T10:00:01Z","working_dir":"/workspace/project-a"}`)...)
			require.NoError(t, os.WriteFile(filepath.Join(sdir, "meta.json"), meta, 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(sdir, "messages.jsonl"), []byte(`{"role":"user","content":"hi"}`+"\n"), 0o644))
		}
		archive := dbtest.OpenTestDB(t)
		eng := syncengine.NewEngine(ctx, archive, syncengine.EngineConfig{
			Machine:   "local",
			AgentDirs: map[parser.AgentType][]string{parser.AgentVibe: {root}},
		})
		t.Cleanup(eng.Close)
		stats := eng.SyncAll(ctx, nil)
		assert.Equal(t, 0, stats.Synced)
		assert.Equal(t, 2, stats.Failed)
	})

	t.Run("opencodereview", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		for i, bad := range []byte{0xff, 0xfe} {
			sdir := filepath.Join(root, fmt.Sprintf("2026-10-01-rev-%d", i+1))
			require.NoError(t, os.MkdirAll(sdir, 0o755))
			line := append([]byte(`{"type":"session_start","sessionId":"m-`), bad)
			line = append(line, []byte(`","timestamp":"2026-10-01T10:00:00Z","cwd":"/workspace/project-a"}`+"\n")...)
			require.NoError(t, os.WriteFile(filepath.Join(sdir, "session.jsonl"), line, 0o644))
		}
		archive := dbtest.OpenTestDB(t)
		eng := syncengine.NewEngine(ctx, archive, syncengine.EngineConfig{
			Machine:   "local",
			AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCodeReview: {root}},
		})
		t.Cleanup(eng.Close)
		stats := eng.SyncAll(ctx, nil)
		assert.Equal(t, 0, stats.Synced)
		assert.Equal(t, 2, stats.Failed)
	})

	t.Run("roocode", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		for i, suffix := range []string{`\ud83d`, `\ud83e`} {
			taskDir := filepath.Join(root, "tasks", fmt.Sprintf("task-%d", i+1))
			require.NoError(t, os.MkdirAll(taskDir, 0o755))
			history := fmt.Sprintf(`{"id":"roo-%s","ts":1760000000000,"task":"prompt %d","workspace":"/workspace/project-a"}`, suffix, i+1)
			require.NoError(t, os.WriteFile(filepath.Join(taskDir, "history_item.json"), []byte(history), 0o644))
			msgs := fmt.Sprintf(`[{"ts":1760000000000,"type":"say","say":"text","text":"reply %d"}]`, i+1)
			require.NoError(t, os.WriteFile(filepath.Join(taskDir, "ui_messages.json"), []byte(msgs), 0o644))
		}

		archive := dbtest.OpenTestDB(t)
		eng := syncengine.NewEngine(ctx, archive, syncengine.EngineConfig{
			Machine:   "local",
			AgentDirs: map[parser.AgentType][]string{parser.AgentRooCode: {root}},
		})
		t.Cleanup(eng.Close)
		stats := eng.SyncAll(ctx, nil)
		assert.Equal(t, 0, stats.Synced)
		assert.Equal(t, 2, stats.Failed)
	})

	t.Run("codebuff_subagents", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		sdir := filepath.Join(root, "project-a", "chats", "2026-10-01T10-00-00.000Z")
		require.NoError(t, os.MkdirAll(sdir, 0o755))
		chat := `[
			{"id":"m1","variant":"user","content":"run agents","timestamp":"10:00"},
			{"id":"m2","variant":"ai","content":"","timestamp":"10:01","blocks":[
				{"type":"agent","agentId":"ag-\ud83d","agentType":"worker","agentName":"A","initialPrompt":"first","blocks":[{"type":"text","content":"out A"}]},
				{"type":"agent","agentId":"ag-\ud83e","agentType":"worker","agentName":"B","initialPrompt":"second","blocks":[{"type":"text","content":"out B"}]}
			]}
		]`
		require.NoError(t, os.WriteFile(filepath.Join(sdir, "chat-messages.json"), []byte(chat), 0o644))

		archive := dbtest.OpenTestDB(t)
		eng := syncengine.NewEngine(ctx, archive, syncengine.EngineConfig{
			Machine:   "local",
			AgentDirs: map[parser.AgentType][]string{parser.AgentCodebuff: {root}},
		})
		t.Cleanup(eng.Close)
		stats := eng.SyncAll(ctx, nil)
		assert.Equal(t, 0, stats.Synced)
		assert.Equal(t, 1, stats.Failed)
	})
}

func TestRawToolArgumentsSanitizedToStrictJSON(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	t.Run("cortex", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		fname := filepath.Join(root, "33333333-3333-4333-8333-333333333333.json")
		body := []byte(`{"session_id":"33333333-3333-4333-8333-333333333333","working_directory":"/workspace/project-a","history":[` +
			`{"role":"user","id":"u1","user_sent_time":"2026-10-01T10:00:00Z","content":[{"type":"text","text":"read"}]},` +
			`{"role":"assistant","id":"a1","content":[{"type":"tool_use","tool_use":{"tool_use_id":"tu1","name":"read","input":{"path":"a` + "\xff" + `b\ud83d"}}}]}]}`)
		require.NoError(t, os.WriteFile(fname, body, 0o644))

		archive := dbtest.OpenTestDB(t)
		eng := syncengine.NewEngine(ctx, archive, syncengine.EngineConfig{
			Machine:   "local",
			AgentDirs: map[parser.AgentType][]string{parser.AgentCortex: {root}},
		})
		t.Cleanup(eng.Close)
		require.Zero(t, eng.SyncAll(ctx, nil).Failed)
		msgs, err := archive.GetAllMessages(ctx, "cortex:33333333-3333-4333-8333-333333333333")
		require.NoError(t, err)
		require.Len(t, msgs, 2)
		require.Len(t, msgs[1].ToolCalls, 1)
		assert.True(t, jsontext.Value(msgs[1].ToolCalls[0].InputJSON).IsValid(), "got %q", msgs[1].ToolCalls[0].InputJSON)
	})

	t.Run("vibe", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		sdir := filepath.Join(root, "session_20261001_100000_bbbb0001")
		require.NoError(t, os.MkdirAll(sdir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(sdir, "meta.json"), []byte(`{"session_id":"vibe-tool-1","start_time":"2026-10-01T10:00:00Z","end_time":"2026-10-01T10:00:01Z","working_dir":"/workspace/project-a"}`), 0o644))
		lines := `{"role":"user","content":"read"}` + "\n" +
			`{"role":"assistant","content":"","tool_calls":[{"id":"tc1","function":{"name":"read","arguments":{"path":"a` + "\xff" + `b\ud83d"}}}]}` + "\n"
		require.NoError(t, os.WriteFile(filepath.Join(sdir, "messages.jsonl"), []byte(lines), 0o644))

		archive := dbtest.OpenTestDB(t)
		eng := syncengine.NewEngine(ctx, archive, syncengine.EngineConfig{
			Machine:   "local",
			AgentDirs: map[parser.AgentType][]string{parser.AgentVibe: {root}},
		})
		t.Cleanup(eng.Close)
		require.Zero(t, eng.SyncAll(ctx, nil).Failed)
		msgs, err := archive.GetAllMessages(ctx, "vibe:vibe-tool-1")
		require.NoError(t, err)
		require.Len(t, msgs, 2)
		require.Len(t, msgs[1].ToolCalls, 1)
		assert.True(t, jsontext.Value(msgs[1].ToolCalls[0].InputJSON).IsValid(), "got %q", msgs[1].ToolCalls[0].InputJSON)
	})

	t.Run("evener", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		sdir := filepath.Join(root, "sessions")
		require.NoError(t, os.MkdirAll(sdir, 0o755))
		lines := `{"kind":"header","format_version":2,"session_id":"ev-tool-1","created_at":"2026-10-01T10:00:00Z","working_dir":"/workspace/project-a"}` + "\n" +
			`{"kind":"entry","seq":0,"turn":{"kind":"USER_INPUT","timestamp":"2026-10-01T10:00:01Z","message":{"content":[{"kind":"text","text":"read"}]}}}` + "\n" +
			`{"kind":"entry","seq":1,"turn":{"kind":"ASSISTANT","timestamp":"2026-10-01T10:00:02Z","message":{"content":[{"kind":"tool_call","tool_call":{"id":"tc1","name":"read","arguments":{"path":"a` + "\xff" + `b\ud83d"}}}]}}}` + "\n"
		require.NoError(t, os.WriteFile(filepath.Join(sdir, "ev-tool-1.transcript.jsonl"), []byte(lines), 0o644))

		archive := dbtest.OpenTestDB(t)
		eng := syncengine.NewEngine(ctx, archive, syncengine.EngineConfig{
			Machine:   "local",
			AgentDirs: map[parser.AgentType][]string{parser.AgentEvener: {root}},
		})
		t.Cleanup(eng.Close)
		require.Zero(t, eng.SyncAll(ctx, nil).Failed)
		msgs, err := archive.GetAllMessages(ctx, "evener:ev-tool-1")
		require.NoError(t, err)
		require.Len(t, msgs, 2)
		require.Len(t, msgs[1].ToolCalls, 1)
		assert.True(t, jsontext.Value(msgs[1].ToolCalls[0].InputJSON).IsValid(), "got %q", msgs[1].ToolCalls[0].InputJSON)
	})

	t.Run("poolside", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		tdir := filepath.Join(root, "trajectories")
		require.NoError(t, os.MkdirAll(tdir, 0o755))
		lines := `{"id":"e1","timestamp":"2026-10-01T10:00:00Z","type":"session.start","session_start":{"workspace":"","working_directories":["/workspace/project-a"],"prompt":""}}` + "\n" +
			`{"id":"e2","timestamp":"2026-10-01T10:00:01Z","type":"session.input","session_input":{"id":"","prompt":"read","mode":"build"}}` + "\n" +
			`{"id":"e3","timestamp":"2026-10-01T10:00:02Z","type":"assistant_message.start","assistant_message_start":{}}` + "\n" +
			`{"id":"e4","step_id":"step-1","timestamp":"2026-10-01T10:00:03Z","type":"tool_call.parsed","tool_call_parsed":{"id":"tc1","name":"read","args":{"path":"a` + "\xff" + `b\ud83d"}}}` + "\n" +
			`{"id":"e5","timestamp":"2026-10-01T10:00:04Z","type":"assistant_message.end","assistant_message_end":{"assistant_message":"done"}}` + "\n"
		require.NoError(t, os.WriteFile(filepath.Join(tdir, "trajectory-standalone_ps-tool-1.ndjson"), []byte(lines), 0o644))

		archive := dbtest.OpenTestDB(t)
		eng := syncengine.NewEngine(ctx, archive, syncengine.EngineConfig{
			Machine:   "local",
			AgentDirs: map[parser.AgentType][]string{parser.AgentPoolside: {root}},
		})
		t.Cleanup(eng.Close)
		require.Zero(t, eng.SyncAll(ctx, nil).Failed)
		msgs, err := archive.GetAllMessages(ctx, "poolside:standalone_ps-tool-1")
		require.NoError(t, err)
		require.Len(t, msgs, 2)
		require.Len(t, msgs[1].ToolCalls, 1)
		assert.True(t, jsontext.Value(msgs[1].ToolCalls[0].InputJSON).IsValid(), "got %q", msgs[1].ToolCalls[0].InputJSON)
	})

	t.Run("codebuff", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		sdir := filepath.Join(root, "project-a", "chats", "2026-10-01T10-00-00.000Z")
		require.NoError(t, os.MkdirAll(sdir, 0o755))
		chat := `[
			{"id":"m1","variant":"user","content":"read","timestamp":"10:00"},
			{"id":"m2","variant":"ai","content":"","timestamp":"10:01","blocks":[
				{"type":"tool","toolName":"read_files","toolCallId":"tc1","input":{"path":"a\ud83db"}}
			]}
		]`
		require.NoError(t, os.WriteFile(filepath.Join(sdir, "chat-messages.json"), []byte(chat), 0o644))

		archive := dbtest.OpenTestDB(t)
		eng := syncengine.NewEngine(ctx, archive, syncengine.EngineConfig{
			Machine:   "local",
			AgentDirs: map[parser.AgentType][]string{parser.AgentCodebuff: {root}},
		})
		t.Cleanup(eng.Close)
		require.Zero(t, eng.SyncAll(ctx, nil).Failed)
		msgs, err := archive.GetAllMessages(ctx, "codebuff:project-a:2026-10-01T10-00-00.000Z")
		require.NoError(t, err)
		require.Len(t, msgs, 2)
		require.Len(t, msgs[1].ToolCalls, 1)
		assert.True(t, jsontext.Value(msgs[1].ToolCalls[0].InputJSON).IsValid(), "got %q", msgs[1].ToolCalls[0].InputJSON)
	})

	t.Run("opencodereview", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		rdir := filepath.Join(root, "project-a")
		require.NoError(t, os.MkdirAll(rdir, 0o755))
		lines := `{"type":"session_start","sessionId":"ocr-tool-1","timestamp":"2026-10-01T10:00:00Z","cwd":"/workspace/project-a","reviewMode":"diff"}` + "\n" +
			`{"type":"llm_request","uuid":"req-1","timestamp":"2026-10-01T10:00:01Z","taskType":"main_task","filePath":"a.go","messages":[{"role":"user","content":"review"}]}` + "\n" +
			`{"type":"llm_response","uuid":"res-1","timestamp":"2026-10-01T10:00:02Z","taskType":"main_task","filePath":"a.go","tool_calls":[{"id":"tc1","name":"read","arguments":{"path":"a\ud83db"}}]}` + "\n" +
			`{"type":"session_end","timestamp":"2026-10-01T10:00:03Z"}` + "\n"
		require.NoError(t, os.WriteFile(filepath.Join(rdir, "ocr-tool-1.jsonl"), []byte(lines), 0o644))

		archive := dbtest.OpenTestDB(t)
		eng := syncengine.NewEngine(ctx, archive, syncengine.EngineConfig{
			Machine:   "local",
			AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCodeReview: {root}},
		})
		t.Cleanup(eng.Close)
		require.Zero(t, eng.SyncAll(ctx, nil).Failed)
		msgs, err := archive.GetAllMessages(ctx, "opencodereview:ocr-tool-1")
		require.NoError(t, err)
		require.Len(t, msgs, 2)
		require.Len(t, msgs[1].ToolCalls, 1)
		assert.True(t, jsontext.Value(msgs[1].ToolCalls[0].InputJSON).IsValid(), "got %q", msgs[1].ToolCalls[0].InputJSON)
	})
}

func TestDamagedContainerAndSiblingIsolation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	t.Run("visualstudio_2026_damaged_conversation_ids", func(t *testing.T) {
		t.Parallel()
		for _, mode := range []string{"watch", "full", "changed_path"} {
			t.Run(mode, func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				convID := "5bc5f6d7-9a6e-4f9c-8f3c-b7be2e7d9f21"
				sessionPath := filepath.Join(
					root, ".vs", "SampleApp", "copilot-chat", "thread", "sessions", convID,
				)
				require.NoError(t, os.MkdirAll(filepath.Dir(sessionPath), 0o755))
				clean := vsCopilotTraceLine(
					convID, "span-1", "chat gpt-5.5", "1781293600000000000", "1781293605000000000",
					map[string]string{
						"gen_ai.operation.name":  "chat",
						"gen_ai.input.messages":  `[{"role":"user","parts":[{"type":"text","content":"Turn one"}]}]`,
						"gen_ai.output.messages": `[{"role":"assistant","parts":[{"type":"text","content":"Reply one"}]}]`,
					},
				) + "\n" + vsCopilotTraceLine(
					convID, "span-2", "chat gpt-5.5", "1781293610000000000", "1781293615000000000",
					map[string]string{
						"gen_ai.operation.name":  "chat",
						"gen_ai.input.messages":  `[{"role":"user","parts":[{"type":"text","content":"Turn two"}]}]`,
						"gen_ai.output.messages": `[{"role":"assistant","parts":[{"type":"text","content":"Reply two"}]}]`,
					},
				) + "\n"
				require.NoError(t, os.WriteFile(sessionPath, []byte(clean), 0o600))

				archive := dbtest.OpenTestDB(t)
				eng := syncengine.NewEngine(ctx, archive, syncengine.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentVSCopilot: {root}},
					Machine:   "local",
				})
				t.Cleanup(eng.Close)

				stats := eng.SyncAll(ctx, nil)
				require.Equal(t, 0, stats.Failed)
				require.Equal(t, 1, stats.Synced)

				sessionID := "visualstudio-copilot:" + convID
				damaged := strings.ReplaceAll(clean, convID, `conv-\ud83d`)
				require.NoError(t, os.WriteFile(sessionPath, []byte(damaged), 0o600))
				future := time.Now().Add(2 * time.Second)
				require.NoError(t, os.Chtimes(sessionPath, future, future))

				switch mode {
				case "watch":
					err := eng.ReconcileWatchRoots(ctx, []string{root}, false)
					require.Error(t, err)
				case "full":
					stats = eng.SyncAll(ctx, nil)
					assert.GreaterOrEqual(t, stats.Failed, 1)
				case "changed_path":
					eng.SyncPaths([]string{sessionPath})
				}

				sess, err := archive.GetSessionFull(ctx, sessionID)
				require.NoError(t, err)
				require.NotNil(t, sess)
				assert.Nil(t, sess.SourceMissingAt, "damaged VS 2026 conversation IDs must not tombstone")
				msgs, err := archive.GetAllMessages(ctx, sessionID)
				require.NoError(t, err)
				assert.Len(t, msgs, 4)
			})
		}
	})

	t.Run("windsurf_damaged_tab_preserves_damaged_and_updates_sibling", func(t *testing.T) {
		t.Parallel()
		for _, mode := range []string{"full", "watch", "changed_path"} {
			t.Run(mode, func(t *testing.T) {
				t.Parallel()
				root := filepath.Join(t.TempDir(), "Windsurf", "User")
				wsDir := filepath.Join(root, "workspaceStorage", "ws-1")
				require.NoError(t, os.MkdirAll(wsDir, 0o755))
				require.NoError(t, os.WriteFile(
					filepath.Join(wsDir, "workspace.json"),
					[]byte(`{"folder":"file:///workspace/project-a"}`),
					0o644,
				))
				dbPath := filepath.Join(wsDir, "state.vscdb")
				writeState := func(payload string, create bool) {
					conn, err := sql.Open("sqlite3", dbPath)
					require.NoError(t, err)
					defer conn.Close()
					if create {
						_, err = conn.ExecContext(ctx, `CREATE TABLE ItemTable (key TEXT PRIMARY KEY, value TEXT)`)
						require.NoError(t, err)
						_, err = conn.ExecContext(ctx,
							`INSERT INTO ItemTable (key, value) VALUES (?, ?)`,
							"workbench.panel.aichat.view.aichat.chatdata", payload,
						)
						require.NoError(t, err)
					} else {
						_, err = conn.ExecContext(ctx,
							`UPDATE ItemTable SET value = ? WHERE key = ?`,
							payload, "workbench.panel.aichat.view.aichat.chatdata",
						)
						require.NoError(t, err)
					}
				}
				initial := `{"tabs":[` +
					`{"tabId":"tab-1","chatTitle":"One","bubbles":[{"type":"user","text":"Prompt one"},{"type":"ai","text":"Reply one"}]},` +
					`{"tabId":"tab-2","chatTitle":"Two","bubbles":[{"type":"user","text":"Prompt two"},{"type":"ai","text":"Reply two"}]}` +
					`]}`
				writeState(initial, true)

				archive := dbtest.OpenTestDB(t)
				eng := syncengine.NewEngine(ctx, archive, syncengine.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentWindsurf: {root}},
					Machine:   "local",
				})
				t.Cleanup(eng.Close)

				stats := eng.SyncAll(ctx, nil)
				require.Equal(t, 0, stats.Failed)
				require.Equal(t, 2, stats.Synced)

				damaged := `{"tabs":[` +
					`{"tabId":"tab-\ud83d","chatTitle":"One","bubbles":[{"type":"user","text":"Prompt one"},{"type":"ai","text":"Reply one"}]},` +
					`{"tabId":"tab-2","chatTitle":"Two","bubbles":[{"type":"user","text":"Prompt two"},{"type":"ai","text":"Updated tab-2 reply"}]}` +
					`]}`
				writeState(damaged, false)
				future := time.Now().Add(2 * time.Second)
				require.NoError(t, os.Chtimes(dbPath, future, future))

				switch mode {
				case "full":
					stats = eng.SyncAll(ctx, nil)
					assert.GreaterOrEqual(t, stats.Failed, 1)
				case "watch":
					err := eng.ReconcileWatchRoots(ctx, []string{filepath.Join(root, "workspaceStorage")}, false)
					require.Error(t, err)
				case "changed_path":
					eng.SyncPaths([]string{dbPath})
				}

				tab1, err := archive.GetSessionFull(ctx, "windsurf:tab-1")
				require.NoError(t, err)
				require.NotNil(t, tab1)
				assert.Nil(t, tab1.SourceMissingAt, "damaged tab-1 must be preserved")
				tab1Msgs, err := archive.GetAllMessages(ctx, "windsurf:tab-1")
				require.NoError(t, err)
				require.Len(t, tab1Msgs, 2)
				assert.Equal(t, "Reply one", tab1Msgs[1].Content)

				tab2Msgs, err := archive.GetAllMessages(ctx, "windsurf:tab-2")
				require.NoError(t, err)
				require.Len(t, tab2Msgs, 2)
				assert.Equal(t, "Updated tab-2 reply", tab2Msgs[1].Content)
			})
		}
	})

	t.Run("kiro_damaged_legacy_sidecar_preserves_legacy_and_updates_current", func(t *testing.T) {
		t.Parallel()
		for _, mode := range []string{"full", "watch", "changed_path"} {
			t.Run(mode, func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				legacyJSONL := filepath.Join(root, "legacy-1.jsonl")
				legacyMeta := filepath.Join(root, "legacy-1.json")
				require.NoError(t, os.WriteFile(legacyMeta, []byte(
					`{"session_id":"legacy-1","cwd":"/workspace/project-a","title":"Legacy","created_at":"2026-10-01T10:00:00Z","updated_at":"2026-10-01T10:01:00Z"}`,
				), 0o644))
				require.NoError(t, os.WriteFile(legacyJSONL, []byte(
					`{"kind":"Prompt","data":{"content":[{"kind":"text","data":"Legacy question"}]}}`+"\n"+
						`{"kind":"AssistantMessage","data":{"content":[{"kind":"text","data":"Legacy answer"}]}}`+"\n",
				), 0o644))

				currentDir := filepath.Join(root, "ws-a", "sess_clean1")
				require.NoError(t, os.MkdirAll(currentDir, 0o755))
				currentMeta := filepath.Join(currentDir, "session.json")
				currentJSONL := filepath.Join(currentDir, "messages.jsonl")
				require.NoError(t, os.WriteFile(currentMeta, []byte(
					`{"title":"Current","workspacePaths":["/workspace/project-a"]}`,
				), 0o644))
				writeKiroLines(t, currentJSONL,
					testjsonl.KiroUserJSON("2026-10-01T10:00:00Z", "Current question"),
					testjsonl.KiroAssistantJSON("2026-10-01T10:00:01Z", "Current answer"),
				)

				archive := dbtest.OpenTestDB(t)
				eng := syncengine.NewEngine(ctx, archive, syncengine.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentKiro: {root}},
					Machine:   "local",
				})
				t.Cleanup(eng.Close)

				stats := eng.SyncAll(ctx, nil)
				require.Equal(t, 0, stats.Failed)
				require.Equal(t, 2, stats.Synced)

				require.NoError(t, os.WriteFile(legacyMeta, []byte(
					`{"session_id":"legacy-\ud83d","cwd":"/workspace/project-a","title":"Legacy","created_at":"2026-10-01T10:00:00Z","updated_at":"2026-10-01T10:02:00Z"}`,
				), 0o644))
				writeKiroLines(t, currentJSONL,
					testjsonl.KiroUserJSON("2026-10-01T10:00:00Z", "Current question"),
					testjsonl.KiroAssistantJSON("2026-10-01T10:02:00Z", "Updated Kiro reply"),
				)
				future := time.Now().Add(2 * time.Second)
				require.NoError(t, os.Chtimes(legacyMeta, future, future))
				require.NoError(t, os.Chtimes(currentJSONL, future, future))

				switch mode {
				case "full":
					stats = eng.SyncAll(ctx, nil)
					assert.GreaterOrEqual(t, stats.Failed, 1)
				case "watch":
					err := eng.ReconcileWatchRoots(ctx, []string{root}, false)
					require.Error(t, err)
				case "changed_path":
					eng.SyncPaths([]string{legacyMeta, currentJSONL})
				}

				legacySess, err := archive.GetSessionFull(ctx, "kiro:legacy-1")
				require.NoError(t, err)
				require.NotNil(t, legacySess)
				assert.Nil(t, legacySess.SourceMissingAt, "damaged legacy Kiro session must be preserved")
				legacyMsgs, err := archive.GetAllMessages(ctx, "kiro:legacy-1")
				require.NoError(t, err)
				require.Len(t, legacyMsgs, 2)
				assert.Equal(t, "Legacy answer", legacyMsgs[1].Content)

				currentMsgs, err := archive.GetAllMessages(ctx, "kiro:sess_clean1")
				require.NoError(t, err)
				require.Len(t, currentMsgs, 2)
				assert.Equal(t, "Updated Kiro reply", currentMsgs[1].Content)
			})
		}
	})

	t.Run("zed_damaged_tool_call_id_preserves_damaged_and_updates_sibling", func(t *testing.T) {
		t.Parallel()
		zedDir := t.TempDir()
		dbPath := filepath.Join(zedDir, "threads", "threads.db")
		createZedThreadsDB(t, dbPath, []zedThreadFixture{
			{
				id:        "thread-1",
				summary:   "Thread one",
				updatedAt: "2026-10-01T10:00:00Z",
				dataType:  "json",
				data: []byte(`{"messages":[` +
					`{"User":{"content":[{"Text":"Read file"}]}},` +
					`{"Agent":{"content":[{"Text":"Reading"},{"ToolUse":{"id":"tc-1","name":"read","input":{}}}],"tool_results":{"tc-1":{"content":"ok"}}}}` +
					`]}`),
			},
			{
				id:        "thread-2",
				summary:   "Thread two",
				updatedAt: "2026-10-01T10:00:00Z",
				dataType:  "json",
				data: []byte(`{"messages":[` +
					`{"User":{"content":[{"Text":"Second prompt"}]}},` +
					`{"Agent":{"content":[{"Text":"Initial Zed reply"}]}}` +
					`]}`),
			},
		})

		archive := dbtest.OpenTestDB(t)
		eng := syncengine.NewEngine(ctx, archive, syncengine.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentZed: {zedDir}},
			Machine:   "local",
		})
		t.Cleanup(eng.Close)

		stats := eng.SyncAll(ctx, nil)
		require.Equal(t, 0, stats.Failed)
		require.Equal(t, 2, stats.Synced)

		conn, err := sql.Open("sqlite3", dbPath)
		require.NoError(t, err)
		_, err = conn.ExecContext(ctx,
			`UPDATE threads SET updated_at = ?, data = ? WHERE id = ?`,
			"2026-10-01T10:05:00Z",
			[]byte(`{"messages":[`+
				`{"User":{"content":[{"Text":"Read file"}]}},`+
				`{"Agent":{"content":[{"Text":"Reading"},{"ToolUse":{"id":"tc-\ud83d","name":"read","input":{}}}],"tool_results":{"tc-1":{"content":"ok"}}}}`+
				`]}`),
			"thread-1",
		)
		require.NoError(t, err)
		_, err = conn.ExecContext(ctx,
			`UPDATE threads SET updated_at = ?, data = ? WHERE id = ?`,
			"2026-10-01T10:05:00Z",
			[]byte(`{"messages":[`+
				`{"User":{"content":[{"Text":"Second prompt"}]}},`+
				`{"Agent":{"content":[{"Text":"Updated Zed reply"}]}}`+
				`]}`),
			"thread-2",
		)
		require.NoError(t, err)
		require.NoError(t, conn.Close())
		future := time.Now().Add(2 * time.Second)
		require.NoError(t, os.Chtimes(dbPath, future, future))

		stats = eng.SyncAll(ctx, nil)
		assert.GreaterOrEqual(t, stats.Failed, 1)

		t1, err := archive.GetSessionFull(ctx, "zed:thread-1")
		require.NoError(t, err)
		require.NotNil(t, t1)
		assert.Nil(t, t1.SourceMissingAt)
		t1Msgs, err := archive.GetAllMessages(ctx, "zed:thread-1")
		require.NoError(t, err)
		require.Len(t, t1Msgs, 2)
		assert.Contains(t, t1Msgs[1].Content, "Reading")

		t2Msgs, err := archive.GetAllMessages(ctx, "zed:thread-2")
		require.NoError(t, err)
		require.Len(t, t2Msgs, 2)
		assert.Equal(t, "Updated Zed reply", t2Msgs[1].Content)
	})

	t.Run("zed_colliding_input_keys_before_damaged_tool_ids_preserves_damaged_and_updates_sibling", func(t *testing.T) {
		t.Parallel()
		for _, mode := range []string{"full", "watch", "changed_path"} {
			t.Run(mode, func(t *testing.T) {
				t.Parallel()
				zedDir := t.TempDir()
				dbPath := filepath.Join(zedDir, "threads", "threads.db")
				createZedThreadsDB(t, dbPath, []zedThreadFixture{
					{
						id:        "thread-1",
						summary:   "Thread one",
						updatedAt: "2026-10-01T10:00:00Z",
						dataType:  "json",
						data: []byte(`{"messages":[` +
							`{"User":{"content":[{"Text":"Read file"}]}},` +
							`{"Agent":{"content":[{"Text":"Original Zed reply"},{"ToolUse":{"id":"tc-clean","name":"read","input":{}}}],"tool_results":{"tc-clean":{"content":"ok"}}}}` +
							`]}`),
					},
					{
						id:        "thread-2",
						summary:   "Thread two",
						updatedAt: "2026-10-01T10:00:00Z",
						dataType:  "json",
						data: []byte(`{"messages":[` +
							`{"User":{"content":[{"Text":"Second prompt"}]}},` +
							`{"Agent":{"content":[{"Text":"Initial Zed reply"}]}}` +
							`]}`),
					},
				})

				archive := dbtest.OpenTestDB(t)
				eng := syncengine.NewEngine(ctx, archive, syncengine.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentZed: {zedDir}},
					Machine:   "local",
				})
				t.Cleanup(eng.Close)

				stats := eng.SyncAll(ctx, nil)
				require.Equal(t, 0, stats.Failed)
				require.Equal(t, 2, stats.Synced)

				conn, err := sql.Open("sqlite3", dbPath)
				require.NoError(t, err)
				_, err = conn.ExecContext(ctx,
					`UPDATE threads SET updated_at = ?, data = ? WHERE id = ?`,
					"2026-10-01T10:05:00Z",
					[]byte(`{"messages":[`+
						`{"User":{"content":[{"Text":"Read file"}]}},`+
						`{"Agent":{"content":[`+
						`{"Text":"Overwritten Zed reply"},`+
						`{"ToolUse":{"id":"tc-0","name":"read","input":{"\ud83a":"first","\ud83b":"second"}}},`+
						`{"ToolUse":{"id":"tc-\ud83d","name":"read","input":{}}},`+
						`{"ToolUse":{"id":"tc-\ud83e","name":"read","input":{}}}`+
						`],"tool_results":{"tc-0":{"content":"ok"}}}}`+
						`]}`),
					"thread-1",
				)
				require.NoError(t, err)
				_, err = conn.ExecContext(ctx,
					`UPDATE threads SET updated_at = ?, data = ? WHERE id = ?`,
					"2026-10-01T10:05:00Z",
					[]byte(`{"messages":[`+
						`{"User":{"content":[{"Text":"Second prompt"}]}},`+
						`{"Agent":{"content":[{"Text":"Updated Zed reply"}]}}`+
						`]}`),
					"thread-2",
				)
				require.NoError(t, err)
				require.NoError(t, conn.Close())
				future := time.Now().Add(2 * time.Second)
				require.NoError(t, os.Chtimes(dbPath, future, future))

				switch mode {
				case "full":
					stats = eng.SyncAll(ctx, nil)
					assert.GreaterOrEqual(t, stats.Failed, 1)
				case "watch":
					err := eng.ReconcileWatchRoots(ctx, []string{zedDir}, false)
					require.Error(t, err)
				case "changed_path":
					eng.SyncPaths([]string{dbPath})
				}

				t1, err := archive.GetSessionFull(ctx, "zed:thread-1")
				require.NoError(t, err)
				require.NotNil(t, t1)
				assert.Nil(t, t1.SourceMissingAt)
				t1Msgs, err := archive.GetAllMessages(ctx, "zed:thread-1")
				require.NoError(t, err)
				require.Len(t, t1Msgs, 2)
				assert.Contains(t, t1Msgs[1].Content, "Original Zed reply")
				assert.NotContains(t, t1Msgs[1].Content, "Overwritten Zed reply")
				require.Len(t, t1Msgs[1].ToolCalls, 1)
				assert.Equal(t, "tc-clean", t1Msgs[1].ToolCalls[0].ToolUseID)

				t2Msgs, err := archive.GetAllMessages(ctx, "zed:thread-2")
				require.NoError(t, err)
				require.Len(t, t2Msgs, 2)
				assert.Equal(t, "Updated Zed reply", t2Msgs[1].Content)
			})
		}
	})

	t.Run("omnigent_damaged_call_id_preserves_damaged_and_updates_sibling", func(t *testing.T) {
		t.Parallel()
		for _, mode := range []string{"full", "watch", "cold_changed_path", "fresh_import"} {
			t.Run(mode, func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				dbPath := writeOmnigentSplitSyncDB(t, root, 2)

				archive := dbtest.OpenTestDB(t)
				eng := syncengine.NewEngine(ctx, archive, syncengine.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentOmnigent: {root}},
					Machine:   "local",
				})
				t.Cleanup(eng.Close)

				if mode != "fresh_import" {
					stats := eng.SyncAll(ctx, nil)
					require.Equal(t, 0, stats.Failed)
					require.Equal(t, 2, stats.Synced)
				}

				conn, err := sql.Open("sqlite3", dbPath)
				require.NoError(t, err)
				_, err = conn.ExecContext(ctx,
					`INSERT INTO conversation_items
					 (workspace_id, conversation_id, id, position, type, data, search_text)
					 VALUES (0, 'conv_0000', 'conv_0000_1', 1, 2, ?, 'call')`,
					`{"call_id":"call-\ud83d","name":"shell","arguments":"{}"}`,
				)
				require.NoError(t, err)
				_, err = conn.ExecContext(ctx,
					`INSERT INTO conversation_items
					 (workspace_id, conversation_id, id, position, type, data, search_text)
					 VALUES (0, 'conv_0001', 'conv_0001_1', 1, 1, ?, 'updated')`,
					`{"role":"assistant","content":[{"type":"output_text","text":"Updated Omnigent reply"}]}`,
				)
				require.NoError(t, err)
				_, err = conn.ExecContext(ctx,
					`UPDATE conversations SET updated_at = 1700000500 WHERE id IN ('conv_0000', 'conv_0001')`,
				)
				require.NoError(t, err)
				require.NoError(t, conn.Close())
				future := time.Now().Add(2 * time.Second)
				require.NoError(t, os.Chtimes(dbPath, future, future))

				switch mode {
				case "full", "fresh_import":
					stats := eng.SyncAll(ctx, nil)
					assert.GreaterOrEqual(t, stats.Failed, 1)
				case "watch":
					err := eng.ReconcileWatchRoots(ctx, []string{root}, false)
					require.Error(t, err)
				case "cold_changed_path":
					coldEng := syncengine.NewEngine(ctx, archive, syncengine.EngineConfig{
						AgentDirs: map[parser.AgentType][]string{parser.AgentOmnigent: {root}},
						Machine:   "local",
					})
					t.Cleanup(coldEng.Close)
					coldEng.SyncPaths([]string{dbPath})
				}

				if mode == "fresh_import" {
					c0, err := archive.GetSessionFull(ctx, "omnigent:0:conv_0000")
					require.NoError(t, err)
					assert.Nil(t, c0, "damaged conversation must not be imported")
				} else {
					c0, err := archive.GetSessionFull(ctx, "omnigent:0:conv_0000")
					require.NoError(t, err)
					require.NotNil(t, c0)
					assert.Nil(t, c0.SourceMissingAt)
					c0Msgs, err := archive.GetAllMessages(ctx, "omnigent:0:conv_0000")
					require.NoError(t, err)
					require.Len(t, c0Msgs, 1)
					assert.Equal(t, "initial", c0Msgs[0].Content)
				}

				c1Msgs, err := archive.GetAllMessages(ctx, "omnigent:0:conv_0001")
				require.NoError(t, err)
				require.Len(t, c1Msgs, 2)
				assert.Equal(t, "Updated Omnigent reply", c1Msgs[1].Content)
			})
		}
	})

	t.Run("omnigent_damaged_usage_model_keys_preserve_archived_usage", func(t *testing.T) {
		t.Parallel()
		for _, mode := range []string{"full", "watch", "cold_changed_path"} {
			t.Run(mode, func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				dbPath := writeOmnigentSplitSyncDB(t, root, 1)

				conn, err := sql.Open("sqlite3", dbPath)
				require.NoError(t, err)
				_, err = conn.ExecContext(ctx,
					`UPDATE omnigent_conversation_metadata SET session_usage = ? WHERE id = 'conv_0000'`,
					`{"by_model":{"model-a":{"output_tokens":30},"model-b":{"output_tokens":40}}}`,
				)
				require.NoError(t, err)
				require.NoError(t, conn.Close())

				archive := dbtest.OpenTestDB(t)
				eng := syncengine.NewEngine(ctx, archive, syncengine.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentOmnigent: {root}},
					Machine:   "local",
				})
				t.Cleanup(eng.Close)

				stats := eng.SyncAll(ctx, nil)
				require.Equal(t, 0, stats.Failed)
				require.Equal(t, 1, stats.Synced)
				before, err := archive.GetSessionFull(ctx, "omnigent:0:conv_0000")
				require.NoError(t, err)
				require.NotNil(t, before)
				require.True(t, before.HasTotalOutputTokens)
				require.Equal(t, 70, before.TotalOutputTokens)

				conn, err = sql.Open("sqlite3", dbPath)
				require.NoError(t, err)
				_, err = conn.ExecContext(ctx,
					`UPDATE omnigent_conversation_metadata SET session_usage = ? WHERE id = 'conv_0000'`,
					`{"by_model":{"m-\ud83d":{"output_tokens":30},"m-\ufffd":{"output_tokens":40}}}`,
				)
				require.NoError(t, err)
				_, err = conn.ExecContext(ctx,
					`UPDATE conversations SET updated_at = 1700000500 WHERE id = 'conv_0000'`,
				)
				require.NoError(t, err)
				require.NoError(t, conn.Close())
				future := time.Now().Add(2 * time.Second)
				require.NoError(t, os.Chtimes(dbPath, future, future))

				switch mode {
				case "full":
					stats := eng.SyncAll(ctx, nil)
					assert.GreaterOrEqual(t, stats.Failed, 1)
				case "watch":
					err := eng.ReconcileWatchRoots(ctx, []string{root}, false)
					require.Error(t, err)
				case "cold_changed_path":
					coldEng := syncengine.NewEngine(ctx, archive, syncengine.EngineConfig{
						AgentDirs: map[parser.AgentType][]string{parser.AgentOmnigent: {root}},
						Machine:   "local",
					})
					t.Cleanup(coldEng.Close)
					coldEng.SyncPaths([]string{dbPath})
				}

				after, err := archive.GetSessionFull(ctx, "omnigent:0:conv_0000")
				require.NoError(t, err)
				require.NotNil(t, after)
				assert.Nil(t, after.SourceMissingAt)
				assert.True(t, after.HasTotalOutputTokens)
				assert.Equal(t, 70, after.TotalOutputTokens)
			})
		}
	})

	t.Run("shelley_damaged_tool_call_id_preserves_damaged_and_updates_sibling", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		dbPath := syncenv.CreateShelleyDB(t, dir)
		syncenv.SeedShelleyConvo(t, dbPath, "conv-1", "one", "/workspace/project-a",
			"claude-sonnet-4-6", "", true,
			"2026-10-01T10:00:00Z", "2026-10-01T10:00:05Z", []syncenv.ShelleyMsg{
				{Seq: 1, MsgType: "user", LlmData: `{"Role":0,"Content":[{"Type":2,"Text":"Run check"}]}`, Created: "2026-10-01T10:00:00Z"},
				{Seq: 2, MsgType: "agent", LlmData: `{"Role":1,"Content":[{"Type":2,"Text":"Original Shelley reply"},{"ID":"tool-1","Type":5,"ToolName":"bash","ToolInput":{"cmd":"ls"}}]}`, Created: "2026-10-01T10:00:05Z"},
			})
		syncenv.SeedShelleyConvo(t, dbPath, "conv-2", "two", "/workspace/project-a",
			"claude-sonnet-4-6", "", true,
			"2026-10-01T10:00:00Z", "2026-10-01T10:00:05Z", []syncenv.ShelleyMsg{
				{Seq: 1, MsgType: "user", LlmData: `{"Role":0,"Content":[{"Type":2,"Text":"Second prompt"}]}`, Created: "2026-10-01T10:00:00Z"},
				{Seq: 2, MsgType: "agent", LlmData: `{"Role":1,"Content":[{"Type":2,"Text":"Initial Shelley reply"}]}`, Created: "2026-10-01T10:00:05Z"},
			})

		archive := dbtest.OpenTestDB(t)
		eng := syncengine.NewEngine(ctx, archive, syncengine.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentShelley: {dir}},
			Machine:   "local",
		})
		t.Cleanup(eng.Close)

		stats := eng.SyncAll(ctx, nil)
		require.Equal(t, 0, stats.Failed)
		require.Equal(t, 2, stats.Synced)

		conn, err := sql.Open("sqlite3", dbPath)
		require.NoError(t, err)
		_, err = conn.ExecContext(ctx,
			`UPDATE messages SET llm_data = ? WHERE conversation_id = ? AND sequence_id = 2`,
			`{"Role":1,"Content":[{"Type":2,"Text":"Original Shelley reply"},{"ID":"tool-\ud83d","Type":5,"ToolName":"bash","ToolInput":{"cmd":"ls"}}]}`,
			"conv-1",
		)
		require.NoError(t, err)
		_, err = conn.ExecContext(ctx,
			`UPDATE messages SET llm_data = ? WHERE conversation_id = ? AND sequence_id = 2`,
			`{"Role":1,"Content":[{"Type":2,"Text":"Updated Shelley reply"}]}`,
			"conv-2",
		)
		require.NoError(t, err)
		_, err = conn.ExecContext(ctx,
			`UPDATE conversations SET updated_at = ? WHERE conversation_id IN ('conv-1', 'conv-2')`,
			"2026-10-01T10:05:00Z",
		)
		require.NoError(t, err)
		require.NoError(t, conn.Close())
		future := time.Now().Add(2 * time.Second)
		require.NoError(t, os.Chtimes(dbPath, future, future))

		stats = eng.SyncAll(ctx, nil)
		assert.GreaterOrEqual(t, stats.Failed, 1)

		c1, err := archive.GetSessionFull(ctx, "shelley:conv-1")
		require.NoError(t, err)
		require.NotNil(t, c1)
		assert.Nil(t, c1.SourceMissingAt)
		c1Msgs, err := archive.GetAllMessages(ctx, "shelley:conv-1")
		require.NoError(t, err)
		require.Len(t, c1Msgs, 2)
		assert.Contains(t, c1Msgs[1].Content, "Original Shelley reply")

		c2Msgs, err := archive.GetAllMessages(ctx, "shelley:conv-2")
		require.NoError(t, err)
		require.Len(t, c2Msgs, 2)
		assert.Equal(t, "Updated Shelley reply", c2Msgs[1].Content)
	})
}
