package sync_test

import (
	"database/sql"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
