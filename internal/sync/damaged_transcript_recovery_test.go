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
	syncengine "go.kenn.io/agentsview/internal/sync"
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
			oldSubstr: `"read_files"`,
			newSubstr: `"read_files \ud83d"`,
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
			oldSubstr: `"minimal"`,
			newSubstr: `"minimal \ud83d"`,
		},
		{
			name:      "evener",
			agent:     parser.AgentEvener,
			corpusRel: "evener",
			targetRel: filepath.Join("sessions", "session.meta.json"),
			oldSubstr: `"session"`,
			newSubstr: `"session"`, // replaced below only if present; see dedicated test if needed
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
			oldSubstr: "doc/form-submissions-listing-recipe",
			newSubstr: `doc/form-\ud83d-listing-recipe`,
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
			oldSubstr: "Positron Assistant",
			newSubstr: `Positron \ud83d Assistant`,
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
		if tc.oldSubstr == tc.newSubstr {
			continue
		}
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
			if strings.Contains(tc.newSubstr, `\ud83d`) &&
				tc.name != "codebuff" && tc.name != "deepseek_harness" &&
				tc.name != "opencodereview" && tc.name != "positron" {
				assertAnyMessageContains(t, archive, "\ufffd")
			}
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

	t.Run("evener_and_fx_lone_surrogate", func(t *testing.T) {
		t.Parallel()
		evenerRoot := copyCorpusWithSurrogate(t, "evener",
			filepath.Join("sessions", "session.transcript.jsonl"),
			"/workspace/project", `/workspace/\ud83d/project`,
		)
		fxRoot := copyCorpusWithSurrogate(t, "fx",
			filepath.Join("parent-session", "session.json"),
			`"parent-session"`, `"parent-session"`,
		)
		// Inject surrogate into fx events.jsonl text.
		eventsPath := filepath.Join(fxRoot, "parent-session", "events.jsonl")
		evData, err := os.ReadFile(eventsPath)
		require.NoError(t, err)
		evText := string(evData)
		idx := strings.Index(evText, `"text":"`)
		require.GreaterOrEqual(t, idx, 0, "fx events.jsonl missing text field")
		evText = evText[:idx+8] + `hi \ud83d ` + evText[idx+8:]
		require.NoError(t, os.WriteFile(eventsPath, []byte(evText), 0o644))

		archive := dbtest.OpenTestDB(t)
		engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{
				parser.AgentEvener: {evenerRoot},
				parser.AgentFx:     {fxRoot},
			},
			Machine: "local",
		})
		t.Cleanup(engine.Close)

		stats := engine.SyncAll(t.Context(), nil)
		assert.Equal(t, 0, stats.Failed)
		assert.GreaterOrEqual(t, stats.Synced, 2)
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

func TestSyncRecoversCompleteEntryAfterCutOffLineAcrossJSONLParsers(t *testing.T) {
	t.Parallel()

	t.Run("claude_full_and_incremental", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		projDir := filepath.Join(root, "-workspace-project-a")
		require.NoError(t, os.MkdirAll(projDir, 0o755))
		path := filepath.Join(projDir, "11111111-1111-4111-8111-111111111111.jsonl")
		prefix := `{"type":"user","uuid":"u1","sessionId":"11111111-1111-4111-8111-111111111111","cwd":"/workspace/project-a","timestamp":"2026-10-01T10:00:00Z","message":{"role":"user","content":"First prompt"}}` + "\n" +
			`{"type":"assistant","uuid":"a1","parentUuid":"u1","sessionId":"11111111-1111-4111-8111-111111111111","cwd":"/workspace/project-a","timestamp":"2026-10-01T10:00:01Z","message":{"id":"m1","role":"assistant","content":[{"type":"text","text":"First reply"}]}}` + "\n"
		require.NoError(t, os.WriteFile(path, []byte(prefix), 0o644))

		archive := dbtest.OpenTestDB(t)
		engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
			Machine:   "local",
		})
		t.Cleanup(engine.Close)
		require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

		// Append a damaged line with a cut-off entry followed directly by a
		// complete user prompt, plus a truncated progress record whose nested
		// subagent message must NOT be injected as a parent turn.
		suffix := `{"type":"assistant","uuid":"a2","parentUuid":"a1","sessionId":"11111111-1111-4111-8111-111111111111","cwd":"/workspace/project-a","timestamp":"2026-10-01T10:00:02Z","message":{"id":"m2","role":"assistant","content":[{"type":"text","text":"cut off mid-write{"type":"user","uuid":"u2","parentUuid":"a1","sessionId":"11111111-1111-4111-8111-111111111111","cwd":"/workspace/project-a","timestamp":"2026-10-01T10:00:05Z","message":{"role":"user","content":"Recovered Claude prompt"}}` + "\n" +
			`{"type":"progress","uuid":"p1","parentUuid":"u2","sessionId":"11111111-1111-4111-8111-111111111111","cwd":"/workspace/project-a","timestamp":"2026-10-01T10:00:05Z","data":{"type":"agent_progress","message":{"type":"assistant","uuid":"sub1","parentUuid":"u2","sessionId":"11111111-1111-4111-8111-111111111111","timestamp":"2026-10-01T10:00:05Z","message":{"id":"sub-m1","role":"assistant","content":[{"type":"text","text":"Subagent leaked text"}]}}}` + "\n" +
			`{"type":"assistant","uuid":"a3","parentUuid":"u2","sessionId":"11111111-1111-4111-8111-111111111111","cwd":"/workspace/project-a","timestamp":"2026-10-01T10:00:06Z","message":{"id":"m3","role":"assistant","content":[{"type":"text","text":"Final Claude reply"}]}}` + "\n"
		require.NoError(t, os.WriteFile(path, []byte(prefix+suffix), 0o644))
		require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

		sess, err := archive.GetSessionFull(t.Context(), "11111111-1111-4111-8111-111111111111")
		require.NoError(t, err)
		require.NotNil(t, sess)
		assert.Equal(t, 2, sess.ParserMalformedLines)
		msgs, err := archive.GetAllMessages(t.Context(), "11111111-1111-4111-8111-111111111111")
		require.NoError(t, err)
		require.Len(t, msgs, 4)
		assert.Equal(t, "Recovered Claude prompt", msgs[2].Content)
		assert.Equal(t, "Final Claude reply", msgs[3].Content)

		// Compare incremental result against a fresh full import for parity.
		freshArchive := dbtest.OpenTestDB(t)
		freshEngine := syncengine.NewEngine(t.Context(), freshArchive, syncengine.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
			Machine:   "local",
		})
		t.Cleanup(freshEngine.Close)
		require.Equal(t, 1, freshEngine.SyncAll(t.Context(), nil).Synced)
		freshSess, err := freshArchive.GetSessionFull(t.Context(), "11111111-1111-4111-8111-111111111111")
		require.NoError(t, err)
		freshMsgs, err := freshArchive.GetAllMessages(t.Context(), "11111111-1111-4111-8111-111111111111")
		require.NoError(t, err)
		assert.Equal(t, freshSess.ParserMalformedLines, sess.ParserMalformedLines)
		assert.Len(t, msgs, len(freshMsgs))
	})

	t.Run("codex_full_and_incremental", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		path := filepath.Join(root, "rollout-2026-10-01T10-00-00-22222222-2222-4222-8222-222222222222.jsonl")
		prefix := `{"timestamp":"2026-10-01T10:00:00Z","type":"session_meta","payload":{"id":"22222222-2222-4222-8222-222222222222","cwd":"/workspace/project-a"}}` + "\n" +
			`{"timestamp":"2026-10-01T10:00:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"First Codex prompt"}]}}` + "\n" +
			`{"timestamp":"2026-10-01T10:00:02Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"First Codex reply"}]}}` + "\n"
		require.NoError(t, os.WriteFile(path, []byte(prefix), 0o644))

		archive := dbtest.OpenTestDB(t)
		engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}},
			Machine:   "local",
		})
		t.Cleanup(engine.Close)
		require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

		damagedAppend := `{"timestamp":"2026-10-01T10:00:03Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"disk full{"timestamp":"2026-10-01T10:00:05Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Recovered Codex prompt"}]}}` + "\n"
		require.NoError(t, os.WriteFile(path, []byte(prefix+damagedAppend), 0o644))
		require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

		sess, err := archive.GetSessionFull(t.Context(), "codex:22222222-2222-4222-8222-222222222222")
		require.NoError(t, err)
		require.NotNil(t, sess)
		assert.Equal(t, 1, sess.ParserMalformedLines)
		msgs, err := archive.GetAllMessages(t.Context(), "codex:22222222-2222-4222-8222-222222222222")
		require.NoError(t, err)
		var contents []string
		for _, m := range msgs {
			contents = append(contents, m.Content)
		}
		assert.Contains(t, contents, "Recovered Codex prompt")
	})

	t.Run("pi", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		projDir := filepath.Join(root, "--workspace-project-a--")
		require.NoError(t, os.MkdirAll(projDir, 0o755))
		path := filepath.Join(projDir, "2026-10-01T10-00-00_pi-damaged-1.jsonl")
		require.NoError(t, os.WriteFile(path, []byte(
			`{"type":"session","id":"pi-damaged-1","timestamp":"2026-10-01T10:00:00Z","cwd":"/workspace/project-a"}`+"\n"+
				`{"type":"message","id":"m1","timestamp":"2026-10-01T10:00:01Z","message":{"role":"user","content":"First Pi prompt"}}`+"\n"+
				`{"type":"message","id":"m2","parentId":"m1","timestamp":"2026-10-01T10:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"cut off{"type":"message","id":"m3","parentId":"m1","timestamp":"2026-10-01T10:00:05Z","message":{"role":"user","content":"Recovered Pi prompt"}}`+"\n"+
				`{"type":"message","id":"m4","parentId":"m3","timestamp":"2026-10-01T10:00:06Z","message":{"role":"assistant","content":[{"type":"text","text":"Pi reply"}]}}`+"\n",
		), 0o644))

		archive := dbtest.OpenTestDB(t)
		engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentPi: {root}},
			Machine:   "local",
		})
		t.Cleanup(engine.Close)

		require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
		sess, err := archive.GetSessionFull(t.Context(), "pi:pi-damaged-1")
		require.NoError(t, err)
		require.NotNil(t, sess)
		assert.Equal(t, 1, sess.ParserMalformedLines)
		msgs, err := archive.GetAllMessages(t.Context(), "pi:pi-damaged-1")
		require.NoError(t, err)
		require.Len(t, msgs, 3)
		assert.Equal(t, "Recovered Pi prompt", msgs[1].Content)
	})

	t.Run("copilot", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		stateDir := filepath.Join(root, "session-state")
		require.NoError(t, os.MkdirAll(stateDir, 0o755))
		path := filepath.Join(stateDir, "cop-damaged-1.jsonl")
		require.NoError(t, os.WriteFile(path, []byte(
			`{"type":"session.start","timestamp":"2026-10-01T10:00:00Z","data":{"sessionId":"cop-damaged-1","context":{"cwd":"/workspace/project-a"}}}`+"\n"+
				`{"type":"user.message","timestamp":"2026-10-01T10:00:01Z","data":{"content":"First Copilot prompt"}}`+"\n"+
				`{"type":"assistant.message","timestamp":"2026-10-01T10:00:02Z","data":{"content":"cut off{"type":"user.message","timestamp":"2026-10-01T10:00:05Z","data":{"content":"Recovered Copilot prompt"}}`+"\n",
		), 0o644))

		archive := dbtest.OpenTestDB(t)
		engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}},
			Machine:   "local",
		})
		t.Cleanup(engine.Close)

		require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
		msgs, err := archive.GetAllMessages(t.Context(), "copilot:cop-damaged-1")
		require.NoError(t, err)
		var joined []string
		for _, m := range msgs {
			joined = append(joined, m.Content)
		}
		assert.Contains(t, strings.Join(joined, "\n"), "Recovered Copilot prompt")
	})
}

func TestScopedUpgrade296ReparsesDamagedAndSurrogateSessionsOnly(t *testing.T) {
	t.Parallel()

	claudeRoot := t.TempDir()
	projDir := filepath.Join(claudeRoot, "-workspace-project-a")
	require.NoError(t, os.MkdirAll(projDir, 0o755))

	healthyID := "44444444-4444-4444-8444-444444444444"
	healthyPath := filepath.Join(projDir, healthyID+".jsonl")
	require.NoError(t, os.WriteFile(healthyPath, []byte(
		`{"type":"user","uuid":"u1","sessionId":"`+healthyID+`","cwd":"/workspace/project-a","timestamp":"2026-10-01T10:00:00Z","message":{"role":"user","content":"Healthy prompt"}}`+"\n"+
			`{"type":"assistant","uuid":"a1","parentUuid":"u1","sessionId":"`+healthyID+`","cwd":"/workspace/project-a","timestamp":"2026-10-01T10:00:01Z","message":{"id":"m1","role":"assistant","content":[{"type":"text","text":"Healthy reply"}]}}`+"\n",
	), 0o644))

	damagedID := "55555555-5555-4555-8555-555555555555"
	damagedPath := filepath.Join(projDir, damagedID+".jsonl")
	require.NoError(t, os.WriteFile(damagedPath, []byte(
		`{"type":"user","uuid":"u1","sessionId":"`+damagedID+`","cwd":"/workspace/project-a","timestamp":"2026-10-01T10:00:00Z","message":{"role":"user","content":"First prompt"}}`+"\n"+
			`{"type":"assistant","uuid":"a1","parentUuid":"u1","sessionId":"`+damagedID+`","cwd":"/workspace/project-a","timestamp":"2026-10-01T10:00:01Z","message":{"id":"m1","role":"assistant","content":[{"type":"text","text":"cut off{"type":"user","uuid":"u2","parentUuid":"u1","sessionId":"`+damagedID+`","cwd":"/workspace/project-a","timestamp":"2026-10-01T10:00:05Z","message":{"role":"user","content":"Recovered after upgrade"}}`+"\n",
	), 0o644))

	codexRoot := t.TempDir()
	codexID := "66666666-6666-4666-8666-666666666666"
	codexPath := filepath.Join(codexRoot, "rollout-2026-10-01T10-00-00-"+codexID+".jsonl")
	require.NoError(t, os.WriteFile(codexPath, []byte(
		`{"timestamp":"2026-10-01T10:00:00Z","type":"session_meta","payload":{"id":"`+codexID+`","cwd":"/workspace/project-a"}}`+"\n"+
			`{"timestamp":"2026-10-01T10:00:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Surrogate \ud83d prompt"}]}}`+"\n"+
			`{"timestamp":"2026-10-01T10:00:02Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Codex reply"}]}}`+"\n",
	), 0o644))

	dbPath := filepath.Join(t.TempDir(), "archive.db")
	core, err := db.Open(t.Context(), dbPath)
	require.NoError(t, err)
	archive, err := archivedb.Wrap(core, nil)
	require.NoError(t, err)
	engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {claudeRoot},
			parser.AgentCodex:  {codexRoot},
		},
		Machine: "local",
	})
	require.Equal(t, 3, engine.SyncAll(t.Context(), nil).Synced)
	engine.Close()

	// Simulate an archive produced by version 294 before this fix:
	// - healthy Claude session carries a stored sentinel proving it is stamped
	//   without reparsing;
	// - damaged Claude session lacks the recovered prompt;
	// - surrogate Codex session lacks the surrogate prompt while having 0
	//   malformed lines.
	require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(t.Context(), `UPDATE sessions SET data_version = 294`); err != nil {
			return err
		}
		if err := db.WriteUserVersion(t.Context(), tx, 294); err != nil {
			return err
		}
		if _, err := tx.ExecContext(t.Context(), `UPDATE messages SET content = 'STAMPED_WITHOUT_REPARSE' WHERE session_id = ? AND ordinal = 0`, healthyID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(t.Context(), `DELETE FROM messages WHERE session_id = ? AND ordinal >= 1`, damagedID); err != nil {
			return err
		}
		_, err := tx.ExecContext(t.Context(), `DELETE FROM messages WHERE session_id = ? AND ordinal = 0`, "codex:"+codexID)
		return err
	}))
	require.NoError(t, archive.Close())

	// Reopen at current DataVersion to exercise the real scoped upgrade path.
	reopenedCore, err := db.Open(t.Context(), dbPath)
	require.NoError(t, err)
	reopened, err := archivedb.Wrap(reopenedCore, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	reopenedEngine := syncengine.NewEngine(t.Context(), reopened, syncengine.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {claudeRoot},
			parser.AgentCodex:  {codexRoot},
		},
		Machine: "local",
	})
	t.Cleanup(reopenedEngine.Close)

	stats := reopenedEngine.SyncAll(t.Context(), nil)
	assert.Equal(t, 0, stats.Failed)

	// Healthy Claude session must be stamped without reparsing.
	healthyMsgs, err := reopened.GetAllMessages(t.Context(), healthyID)
	require.NoError(t, err)
	require.Len(t, healthyMsgs, 2)
	assert.Equal(t, "STAMPED_WITHOUT_REPARSE", healthyMsgs[0].Content)

	// Damaged Claude session must be reparsed and recover the trailing prompt.
	damagedMsgs, err := reopened.GetAllMessages(t.Context(), damagedID)
	require.NoError(t, err)
	require.Len(t, damagedMsgs, 2)
	assert.Equal(t, "Recovered after upgrade", damagedMsgs[1].Content)

	// Surrogate Codex session must be reparsed and recover the surrogate prompt.
	codexMsgs, err := reopened.GetAllMessages(t.Context(), "codex:"+codexID)
	require.NoError(t, err)
	require.Len(t, codexMsgs, 2)
	assert.Equal(t, "Surrogate \ufffd prompt", codexMsgs[0].Content)
}
