package parser

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/parsertest/opencodefixture"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestCoworkStopSequenceTermination(t *testing.T) {
	// Only Claude Code was observed writing the "<synthetic>" notice. Other
	// producers of this transcript format keep the generic reading.
	path := filepath.Join(t.TempDir(), "project", "stop.jsonl")
	testkit.WriteSourceFile(t, path, `{"type":"user","uuid":"u1","timestamp":"2024-01-01T10:00:00Z","message":{"role":"user","content":"Summarize the open issues"}}`+"\n"+
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2024-01-01T10:00:02Z","message":{"id":"msg_a1","role":"assistant","model":"<synthetic>","stop_reason":"stop_sequence","content":[{"type":"text","text":"Not logged in."}]}}`+"\n")
	results, _, err := parseCoworkSession(t.Context(), path, "local")
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, TerminationClean, results[0].Session.TerminationStatus)
}

func TestIcodemateStopSequenceTermination(t *testing.T) {
	// Only Claude Code was observed writing the "<synthetic>" notice. Other
	// producers of this transcript format keep the generic reading.
	path := filepath.Join(t.TempDir(), "project", "stop.jsonl")
	testkit.WriteSourceFile(t, path, `{"type":"user","uuid":"u1","timestamp":"2024-01-01T10:00:00Z","message":{"role":"user","content":"Summarize the open issues"}}`+"\n"+
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2024-01-01T10:00:02Z","message":{"id":"msg_a1","role":"assistant","model":"<synthetic>","stop_reason":"stop_sequence","content":[{"type":"text","text":"Not logged in."}]}}`+"\n")
	results, _, err := parseIcodemateCLISession(t.Context(), path, "project", "local", nil)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, TerminationClean, results[0].Session.TerminationStatus)
}

func TestForgeParsePropagatesCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	dbPath, seeder, db := newForgeTestDB(t)
	defer db.Close()
	seedForgeConversation(t, seeder)

	sess, msgs, err := parseForgeSession(ctx, dbPath, "conv-001", "testmachine", false)
	require.Error(t, err, "canceled context must abort forge parsing")
	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, sess)
	assert.Empty(t, msgs)
}

func TestPiebaldParsePropagatesCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	dbPath := newPiebaldTestDB(t)
	execPiebaldTestSQL(t, dbPath,
		`INSERT INTO chats
		 (id, title, created_at, updated_at, is_deleted, message_count, current_directory)
		 VALUES (42, 'Fix bug', '2026-05-01T10:00:00Z', '2026-05-01T10:05:00Z', 0, 1, '/repo/app')`)
	execPiebaldTestSQL(t, dbPath,
		`INSERT INTO messages
		 (id, parent_chat_id, role, model, created_at, updated_at, status)
		 VALUES (100, 42, 'user', '', '2026-05-01T10:00:01Z', '2026-05-01T10:00:01Z', 'completed')`)
	seedPiebaldTextPart(t, dbPath, 200, 100, 0, "Please fix this", false)

	results, err := parsePiebaldSessionResults(ctx, dbPath, "42", "testmachine", false)
	require.Error(t, err, "canceled context must abort piebald parsing")
	require.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, results)
}

func TestWarpParsePropagatesCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	dbPath, seeder, db := newWarpTestDB(t)
	defer db.Close()
	seedWarpConversation(t, seeder)

	sess, msgs, err := parseWarpSession(ctx, dbPath, "conv-001", "testmachine", false)
	require.Error(t, err, "canceled context must abort warp parsing")
	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, sess)
	assert.Empty(t, msgs)
}

func TestZCodeParsePropagatesCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	fixture := newZCodeTestFixture(t)
	fixture.insertSession(
		t, "session-ctx", "/workspace/app", "Canceled",
		"2026-07-06T13:00:00Z", "2026-07-06T13:01:00Z", "", "",
	)
	fixture.insertMessage(t, "m1", "session-ctx", "2026-07-06T13:00:01Z", `{"role":"user"}`)
	fixture.insertPart(t, "p1", "m1", "session-ctx",
		`{"type":"text","text":"Please fix this"}`)

	result, err := parseZCodeSession(ctx, fixture.DBPath, "session-ctx", "testmachine", false)
	require.Error(t, err, "canceled context must abort zcode parsing")
	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, result)
}

func TestGooseParsePropagatesCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	fixture := newGooseTestFixture(t)
	fixture.insertSession(t, "child", "Auth review", "main_session", "")
	fixture.insertMessage(t, "child", "user", `[
		{"type":"text","text":"Inspect the authentication flow.","annotations":[]}
	]`, 1_700_000_000)

	result, err := parseGooseSession(ctx, fixture.dbPath, "child", "testmachine", false)
	require.Error(t, err, "canceled context must abort goose parsing")
	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, result)
}

func TestGooseSQLiteReadModes(t *testing.T) {
	checkSQLiteReadModes(t, NewGooseProviderFactory, AgentGoose, "wal-session", func(t *testing.T) (*sql.DB, string, func()) {
		t.Helper()
		var database *sql.DB
		var dbPath string
		var insert func()
		fixture := newGooseTestFixture(t)
		database, dbPath = fixture.database, fixture.dbPath
		insert = func() {
			fixture.insertSession(t, "wal-session", "WAL session", "user", "")
			fixture.insertMessage(t, "wal-session", "user", `[{"type":"text","text":"WAL session"}]`, 1700000000)
		}
		return database, dbPath, insert
	})
}

func TestZCodeSQLiteReadModes(t *testing.T) {
	checkSQLiteReadModes(t, NewZcodeProviderFactory, AgentZCode, "wal-session", func(t *testing.T) (*sql.DB, string, func()) {
		t.Helper()
		var database *sql.DB
		var dbPath string
		var insert func()
		fixture := newZCodeTestFixture(t)
		database, dbPath = fixture.database, fixture.DBPath
		insert = func() {
			fixture.insertSession(t, "wal-session", "/work/app", "WAL session",
				1700000000, 1700000001, "", "")
			fixture.insertMessage(t, "m1", "wal-session", 1700000000, `{"role":"user"}`)
			fixture.insertPart(t, "p1", "m1", "wal-session", `{"type":"text","text":"WAL session"}`)
		}
		return database, dbPath, insert
	})
}

func TestForgeSQLiteReadModes(t *testing.T) {
	checkSQLiteReadModes(t, NewForgeProviderFactory, AgentForge, "wal-session", func(t *testing.T) (*sql.DB, string, func()) {
		t.Helper()
		var database *sql.DB
		var dbPath string
		var insert func()
		var seeder *ForgeSeeder
		dbPath, seeder, database = newForgeTestDB(t)
		insert = func() {
			seeder.AddConversation(t.Context(), "wal-session", "WAL session", 1,
				`{"messages":[{"message":{"text":{"role":"User","content":"WAL session"}}}]}`,
				"2026-05-01T10:00:00Z", "2026-05-01T10:01:00Z", "")
		}
		return database, dbPath, insert
	})
}

func TestWarpSQLiteReadModes(t *testing.T) {
	checkSQLiteReadModes(t, NewWarpProviderFactory, AgentWarp, "wal-session", func(t *testing.T) (*sql.DB, string, func()) {
		t.Helper()
		var database *sql.DB
		var dbPath string
		var insert func()
		var seeder *WarpSeeder
		dbPath, seeder, database = newWarpTestDB(t)
		insert = func() {
			seeder.AddConversation(t.Context(), "wal-session", `{}`, "2026-05-01 10:01:00")
			seeder.AddExchange(t.Context(), "ex-1", "wal-session", "2026-05-01 10:00:00",
				`[{"Query":{"text":"WAL session","context":[]}}]`, "/work/app", `"Completed"`, "")
		}
		return database, dbPath, insert
	})
}

func TestPiebaldSQLiteReadModes(t *testing.T) {
	checkSQLiteReadModes(t, NewPiebaldProviderFactory, AgentPiebald, "42", func(t *testing.T) (*sql.DB, string, func()) {
		t.Helper()
		var database *sql.DB
		var dbPath string
		var insert func()
		dbPath = newPiebaldTestDB(t)
		var err error
		database, err = sql.Open("sqlite3", dbPath)
		require.NoError(t, err)
		insert = func() {
			execPiebaldTestSQL(t, dbPath, `INSERT INTO chats
                            (id, title, created_at, updated_at, is_deleted, message_count, current_directory)
                            VALUES (42, 'WAL session', '2026-05-01T10:00:00Z', '2026-05-01T10:01:00Z', 0, 1, '/work/app')`)
			execPiebaldTestSQL(t, dbPath, `INSERT INTO messages
                            (id, parent_chat_id, role, model, created_at, updated_at, status)
                            VALUES (100, 42, 'user', '', '2026-05-01T10:00:00Z', '2026-05-01T10:01:00Z', 'completed')`)
			seedPiebaldTextPart(t, dbPath, 200, 100, 0, "WAL session", false)
		}
		return database, dbPath, insert
	})
}

func TestAiderStreamsLargeArchives(t *testing.T) {
	const aiderSessions, aiderBatchSize = 5, 2
	root := t.TempDir()
	for i := range aiderSessions {
		dir := filepath.Join(root, fmt.Sprintf("project-%03d", i))
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(
			filepath.Join(dir, aiderHistoryFile),
			[]byte("# aider chat started at 2026-07-14 12:00:00\n#### hello  \nworld\n"),
			0o600,
		))
	}
	provider, ok := newTestProvider(AgentAider, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	checkStreamsLargeArchive(t, provider, aiderSessions, aiderBatchSize)
}

func TestKiroStreamsLargeArchives(t *testing.T) {
	const sessions = 130
	dbPath, db := newKiroSQLiteTestDB(t)
	for i := range sessions {
		seedKiroSQLiteSession(t, db, "/tmp/project", fmt.Sprintf("session-%03d", i),
			`{"conversation_id":"ignored"}`, 1, int64(i+1))
	}
	provider, ok := newTestProvider(AgentKiro, ProviderConfig{Roots: []string{filepath.Dir(dbPath)}})
	require.True(t, ok)
	checkStreamsLargeArchive(t, provider, sessions, 0)
}

func TestHermesStreamsLargeArchives(t *testing.T) {
	const sessions = 130
	root := t.TempDir()
	createHermesStateDB(t, root)
	db, err := sql.Open("sqlite3", filepath.Join(root, "state.db"))
	require.NoError(t, err)
	for i := 1; i < sessions; i++ {
		id := fmt.Sprintf("session-%03d", i)
		_, err = db.ExecContext(t.Context(), `INSERT INTO sessions
			(id, source, started_at, estimated_cost_usd, actual_cost_usd)
			VALUES (?, 'cli', ?, 0, 0)`, id, i)
		require.NoError(t, err)
		_, err = db.ExecContext(t.Context(), `INSERT INTO messages (session_id, role, content, timestamp)
			VALUES (?, 'user', 'hello', ?)`, id, i)
		require.NoError(t, err)
	}
	require.NoError(t, db.Close())
	provider, ok := newTestProvider(AgentHermes, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	checkStreamsLargeArchive(t, provider, sessions, 0)
}

func TestVisualStudioCopilotStreamsLargeArchives(t *testing.T) {
	const sessions = 130
	root := t.TempDir()
	path := filepath.Join(root, "20260714T120000_00000000_VSGitHubCopilot_traces.jsonl")
	var data strings.Builder
	for i := range sessions {
		id := fmt.Sprintf("00000000-0000-0000-0000-%012x", i)
		data.WriteString(vsCopilotTraceLineJSON(id, "chat", "1", "2", map[string]string{
			"gen_ai.operation.name": "chat",
		}))
		data.WriteByte('\n')
	}
	require.NoError(t, os.WriteFile(path, []byte(data.String()), 0o600))
	provider, ok := newTestProvider(AgentVSCopilot, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	checkStreamsLargeArchive(t, provider, sessions, 0)
}

func TestWindsurfStreamsLargeArchives(t *testing.T) {
	const sessions = 130
	root := filepath.Join(t.TempDir(), "Windsurf", "User")
	dbPath := filepath.Join(root, "workspaceStorage", "workspace", windsurfStateDBName)
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))
	chat := windsurfChatData{Tabs: make([]windsurfChatTab, 0, sessions)}
	for i := range sessions {
		chat.Tabs = append(chat.Tabs, windsurfChatTab{
			TabID:   fmt.Sprintf("session-%03d", i),
			Bubbles: []windsurfChatBubble{{Type: "user", Text: "hello"}},
		})
	}
	payload, err := json.Marshal(chat)
	require.NoError(t, err)
	writeWindsurfStateDB(t, dbPath, string(payload))
	provider, ok := newTestProvider(AgentWindsurf, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	checkStreamsLargeArchive(t, provider, sessions, 0)
}

func TestClaudeHarnessMessagesKeepUserCount(t *testing.T) {
	t.Parallel()
	texts := harnessTexts()
	var lines []string
	for _, text := range texts {
		lines = append(lines, testjsonl.ClaudeUserWithSessionIDJSON(text, "2026-01-01T00:00:00Z", "abc"))
	}
	content := strings.Join(lines, "\n") + "\n"
	path := testkit.CreateFile(t, "test.jsonl", content)
	sess, msgs := runClaudeParserTest(t, "test.jsonl", content)
	assert.Equal(t, len(texts), sess.UserMessageCount)
	checkHarnessMessages(t, msgs, texts)
	for _, msg := range msgs {
		assert.False(t, msg.IsSystem)
	}
	appended, _, _, err := callParseClaudeSessionFrom(path, 0, 0, "")
	require.NoError(t, err)
	checkHarnessMessages(t, appended, texts)
}

func TestCodexHarnessMessagesKeepUserCount(t *testing.T) {
	t.Parallel()
	texts := harnessTexts()
	lines := []string{testjsonl.CodexSubagentSessionMetaJSON(
		"child", "parent", "/tmp/project", "user", "2026-01-01T00:00:00Z",
	)}
	for i, text := range texts {
		if i%2 == 1 {
			lines = append(lines, testjsonl.CodexAgentMessageJSON(
				"/root", "/root/worker", "delivered", text, "2026-01-01T00:00:00Z",
			))
		} else {
			lines = append(lines, testjsonl.CodexMsgJSON("user", text, "2026-01-01T00:00:00Z"))
		}
	}
	sess, msgs := runCodexParserTest(t, "test.jsonl", strings.Join(lines, "\n")+"\n", false)
	require.NotNil(t, sess)
	assert.Equal(t, len(texts), sess.UserMessageCount)
	checkHarnessMessages(t, msgs, texts)
	for _, msg := range msgs {
		assert.False(t, msg.IsSystem)
	}
}

func TestHostedSkillInferenceKeepsNamesLexical(t *testing.T) {
	checkHostedSkillNames(t, func(ctx context.Context, path string) string {
		_, _, _, _, _, calls, _ := ExtractTextContent(ctx, gjson.Parse(
			`[{"type":"tool_use","id":"call-1","name":"Read","input":{"file_path":`+strconv.Quote(path)+`}}]`,
		))
		require.Len(t, calls, 1)
		return calls[0].SkillName
	})
}

func TestGooseHostedSkillInferenceKeepsNamesLexical(t *testing.T) {
	checkHostedSkillNames(t, func(ctx context.Context, path string) string {
		call, ok := gooseParseToolCall(ctx, gjson.Parse(
			`{"id":"call-1","toolCall":{"status":"success","value":{"name":"Read","arguments":{"file_path":`+strconv.Quote(path)+`}}}}`,
		))
		require.True(t, ok)
		return call.SkillName
	})
}

func TestZCodeHostedSkillInferenceKeepsNamesLexical(t *testing.T) {
	checkHostedSkillNames(t, func(ctx context.Context, path string) string {
		call, ok := zcodeParseToolCall(ctx, gjson.Parse(
			`{"id":"call-1","name":"Read","input":{"file_path":`+strconv.Quote(path)+`}}`,
		))
		require.True(t, ok)
		return call.SkillName
	})
}

func TestInferSkillNameValidatesReadToolPaths(t *testing.T) {
	checkSkillReadPaths(t, func(ctx context.Context, input string) string {
		return inferToolSkillName(ctx, "Read", input)
	})
}

func TestInferPiSkillNameValidatesReadToolPaths(t *testing.T) {
	checkSkillReadPaths(t, func(ctx context.Context, input string) string {
		return inferPiSkillName(ctx, "read", input, "/work")
	})
}

func TestInferOpenCodeSkillNameValidatesReadToolPaths(t *testing.T) {
	checkSkillReadPaths(t, func(ctx context.Context, input string) string {
		return inferOpenCodeSkillName(ctx, "read", input, "/work")
	})
}

func TestClaudeFingerprintStopsAfterContextCancellation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	require.NoError(t, os.WriteFile(
		path, []byte(strings.Repeat("x", 256*1024)), 0o600,
	))
	provider, ok := newTestProvider(AgentClaude, ProviderConfig{})
	require.True(t, ok)
	ctx := testkit.NewCancelOnErrCheckContext(t, 4)

	_, err := provider.Fingerprint(ctx, SourceRef{
		Provider: AgentClaude,
		Opaque:   MaterializedFileSource{Path: path},
	})

	require.ErrorIs(t, err, context.Canceled)
}

func TestCodexFingerprintStopsAfterContextCancellation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	require.NoError(t, os.WriteFile(
		path, []byte(strings.Repeat("x", 256*1024)), 0o600,
	))
	provider, ok := newTestProvider(AgentCodex, ProviderConfig{})
	require.True(t, ok)
	ctx := testkit.NewCancelOnErrCheckContext(t, 4)

	_, err := provider.Fingerprint(ctx, SourceRef{
		Provider: AgentCodex,
		Opaque:   MaterializedFileSource{Path: path},
	})

	require.ErrorIs(t, err, context.Canceled)
}

func TestCodexPatchEditPaths(t *testing.T) {
	assert.Equal(t, []string{"a", "b"}, codexApplyPatchFiles(gjson.Parse(`{"arguments":`+strconv.Quote(patchInput)+`}`)))
}

func TestOpenCodePatchEditPaths(t *testing.T) {
	part := openCodePartRow{data: `{"type":"tool","tool":"apply_patch","callID":"id","state":{"status":"completed","time":{"start":1000,"end":2000},"input":` + strings.Replace(patchInput, "input", "patchText", 1) + `}}`}
	message, _ := buildOpenCodeMessage(t.Context(), 0, "msg", RoleAssistant, 1000, []openCodePartRow{part}, "")
	checkPatchCalls(t, message)
}

func TestClinePatchEditPaths(t *testing.T) {
	messages, _, _ := parseClineRawMessages(t.Context(), []clineRawMessage{
		{Role: "assistant", Content: []clineRawBlock{{Type: "tool_use", ID: "id", Name: "apply_patch", Input: jsontext.Value(patchInput)}}},
		{Role: "user", Content: []clineRawBlock{{Type: "tool_result", ToolUseID: "id", Content: jsontext.Value(`"done"`)}}},
	}, "", "")
	require.Len(t, messages, 2)
	checkPatchCalls(t, messages[0])
}

func TestOpenCodeStorageProjectRootMemoRoute(t *testing.T) {
	root, cwd := projectRootMemoProviderFixture(t)
	sessionPath := filepath.Join(
		root, "storage", "session", "global", "session.json",
	)
	opencodefixture.WriteStorageFile(t, sessionPath, map[string]any{
		"id": "session", "directory": cwd, "title": "Storage",
		"time": map[string]any{
			"created": int64(1700000000000),
			"updated": int64(1700000060000),
		},
	})
	opencodefixture.WriteStorageFile(t, filepath.Join(
		root, "storage", "message", "session", "msg.json",
	), map[string]any{
		"id": "msg", "sessionID": "session", "role": "user",
	})
	opencodefixture.WriteStorageFile(t, filepath.Join(
		root, "storage", "part", "msg", "part.json",
	), map[string]any{
		"id": "part", "sessionID": "session", "messageID": "msg",
		"type": "text", "text": "storage message",
	})

	provider, ok := newTestProvider(AgentOpenCode, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	fingerprint, err := provider.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)
	assertProjectRootMemoProviderRoute(t, provider, ParseRequest{
		Source: sources[0], Fingerprint: fingerprint,
	})
}

func TestCommandCodeProjectRootMemoRoute(t *testing.T) {
	root, cwd := projectRootMemoProviderFixture(t)
	path := filepath.Join(root, "project", "command-session.jsonl")
	testkit.WriteSourceFile(t, path, fmt.Sprintf(
		`{"id":"m1","timestamp":"2026-06-01T10:00:00Z","sessionId":"command-session","role":"user","content":[{"type":"text","text":"Question"}],"metadata":{"cwd":%q}}
{"id":"m2","timestamp":"2026-06-01T10:00:03Z","sessionId":"command-session","role":"assistant","content":[{"type":"text","text":"Answer"}]}`,
		cwd,
	))
	provider, ok := newTestProvider(AgentCommandCode, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	assertProjectRootMemoProviderRoute(t, provider, ParseRequest{Source: sources[0]})
}

func TestKiroLegacyProjectRootMemoRoute(t *testing.T) {
	root, cwd := projectRootMemoProviderFixture(t)
	path := filepath.Join(root, "kiro-session.jsonl")
	testkit.WriteSourceFile(t, path, kiroProviderJSONLFixture("Question"))
	testkit.WriteSourceFile(t, filepath.Join(root, "kiro-session.json"), fmt.Sprintf(
		`{"session_id":"kiro-session","cwd":%q,"title":"kiro-session","created_at":"2026-06-01T10:00:00Z","updated_at":"2026-06-01T10:01:00Z"}`+"\n",
		cwd,
	))
	provider, ok := newTestProvider(AgentKiro, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	assertProjectRootMemoProviderRoute(t, provider, ParseRequest{Source: sources[0]})
}

func TestKiroCurrentProjectRootMemoRoute(t *testing.T) {
	root, cwd := projectRootMemoProviderFixture(t)
	rawID := "sess_0123456789abcdef"
	path := filepath.Join(root, "workspace", rawID, "messages.jsonl")
	testkit.WriteSourceFile(t, path,
		`{"payload":{"type":"user","content":"Question"}}`+"\n"+
			`{"payload":{"type":"assistant","content":"Answer"}}`+"\n")
	testkit.WriteSourceFile(t, filepath.Join(filepath.Dir(path), "session.json"),
		fmt.Sprintf(`{"workspacePaths":[%q],"createdAt":"2026-06-01T10:00:00Z","lastModifiedAt":"2026-06-01T10:01:00Z"}`+"\n", cwd))
	provider, ok := newTestProvider(AgentKiro, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	assertProjectRootMemoProviderRoute(t, provider, ParseRequest{Source: sources[0]})
}

func TestClaudePromptImagesAcceptOnlyInlineBytes(t *testing.T) {
	for _, source := range []string{`"type":"url","url":"https://example.com/image.png"`, `"type":"file","file_id":"file-a"`} {
		input := gjson.Parse(`[{"type":"image","source":{` + source + `}}]`)
		assert.Equal(t, []string{ImageUnavailable}, claudePromptImages(input).lines)
	}
}

func TestQwenCompaction(t *testing.T) {
	const root = "testdata/data-version-corpus/"
	sess, msgs, err := parseQwenTestSession(t, root+"qwen/project/chats/session-compact.jsonl", "project", "local")
	checkCompaction(t, sess, msgs, err, "qwen:compact", "Reviewed the route planner.")
}

func TestKimiCompaction(t *testing.T) {
	const root = "testdata/data-version-corpus/"
	sess, msgs, err := parseKimiSessionForTest(t, root+"kimi/abc123/compact/wire.jsonl", "project", "local")
	checkCompaction(t, sess, msgs, err, "kimi:abc123:compact", "")
}

func TestCopilotCompaction(t *testing.T) {
	const root = "testdata/data-version-corpus/"
	sess, msgs, _, err := parseCopilotTestSession(t, root+"copilot/session-state/compact.jsonl", "local")
	checkCompaction(t, sess, msgs, err, "copilot:compact", "Read files")
}

func TestOpenCodeWorkspacePathPreservesSpaces(t *testing.T) {
	const path = "/work/project "
	stored, err := resolveOpenCodeStorageWorktree(filepath.Join(t.TempDir(), "session.json"), path)
	require.NoError(t, err)
	assert.Equal(t, path, stored)
}

func TestCrushWorkspacePathPreservesSpaces(t *testing.T) {
	const path = "/work/project "
	file := filepath.Join(t.TempDir(), "projects.json")
	require.NoError(t, os.WriteFile(file, []byte(`{"projects":[{"path":"/work/project ","data_dir":"/data/project "}]}`), 0o600))
	dirs, mapping, err := readCrushProjects(file)
	require.NoError(t, err)
	data := filepath.Clean(filepath.FromSlash("/data/project "))
	require.Equal(t, []string{data}, dirs)
	assert.Equal(t, filepath.Clean(filepath.FromSlash(path)), mapping[data])
}

func TestDevinWorkspacePathPreservesSpaces(t *testing.T) {
	const path = "/work/project "
	assert.Equal(t, path, devinTranscriptCWD(gjson.Parse(`{"working_directory":"/work/project "}`)))
	assert.Equal(t, path, devinTranscriptCWD(gjson.Parse(`{"workspace_dirs":[{"root_path":"/work/project "}]}`)))
	dbPath, _ := newDevinSessionFixture(t, devinSessionRow{ID: "session", WorkingDirectory: path}, `{"steps":[{"step_id":"a","source":"user","message":"hello"}]}`)
	session, _, err := parseDevinSession(t.Context(), dbPath, "session", "local")
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, path, session.Cwd)
}

func TestAntigravityWorkspacePathPreservesSpaces(t *testing.T) {
	const path = "/work/project "
	assert.Equal(t, path, normalizeAntigravityCLIWorkspace(path))
	assert.False(t, sameAntigravityWorkspace(path, "/work/project"))
	cachePath := filepath.Join(t.TempDir(), "cache.json")
	raw, err := json.Marshal(map[string]string{path: "session"})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(cachePath, raw, 0o600))
	assert.Equal(t, path, antigravityProjectMapFromLastConversations(cachePath)["session"])
	historyPath := filepath.Join(t.TempDir(), "history.jsonl")
	raw, err = json.Marshal(map[string]any{"display": antigravityCLINoToolCallNudge, "timestamp": 1, "workspace": path})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(historyPath, raw, 0o600))
	_, nudges := collectAntigravityHistoryMessages(historyPath, "session")
	require.Len(t, nudges, 1)
	assert.Equal(t, path, nudges[0].workspace)
	root := t.TempDir()
	writeAntigravityCLIProviderFixture(t, root, summaryTestCLIID)
	require.NoError(t, os.Remove(filepath.Join(root, "history.jsonl")))
	cache, err := json.Marshal(map[string]string{path: summaryTestCLIID})
	require.NoError(t, err)
	cachePath = filepath.Join(root, "cache", "last_conversations.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(cachePath), 0o755))
	require.NoError(t, os.WriteFile(cachePath, cache, 0o600))
	provider, ok := newTestProvider(AgentAntigravityCLI, ProviderConfig{Roots: []string{root}, Machine: "machine"})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	source := antigravitySourceAt(t, sources, filepath.Join(root, "conversations", summaryTestCLIID+".db"))
	source.CwdResolution, source.ProjectHint = SourceCwdResolution{}, ""
	outcome, err := provider.Parse(t.Context(), ParseRequest{Source: source})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	assert.Equal(t, path, outcome.Results[0].Result.Session.Cwd)
}

func TestGrokWorkspacePathPreservesSpaces(t *testing.T) {
	const path = "/work/project "
	summary := decodeGrokSummary([]byte(`{"cwd":"/work/project ","git_root_dir":"/work/repo ","source_workspace_dir":"/work/source "}`))
	assert.Equal(t, path, summary.Cwd)
	assert.Equal(t, "/work/repo ", summary.GitRootDir)
	assert.Equal(t, "/work/source ", summary.SourceWorkspaceDir)
	_, cwd := grokProjectAndCwd(t.Context(), grokSummaryFields{Cwd: path}, "")
	assert.Equal(t, path, cwd)
}

func TestClaudeWatchPlanExcludesS3Roots(t *testing.T) {
	localRoot := t.TempDir()
	provider, ok := newTestProvider(AgentClaude, ProviderConfig{
		Roots: []string{localRoot, "s3://bucket/laptop/raw/claude"},
	})
	require.True(t, ok)

	plan, err := provider.WatchPlan(t.Context())
	require.NoError(t, err)
	foundLocal := false
	for _, root := range plan.Roots {
		if root.Path == localRoot {
			foundLocal = true
		}
		assert.False(t, strings.HasPrefix(root.Path, "s3:"), root.Path)
	}
	assert.True(t, foundLocal, "watch plan should retain the local root")
}

func TestCodexWatchPlanExcludesS3Roots(t *testing.T) {
	localRoot := t.TempDir()
	provider, ok := newTestProvider(AgentCodex, ProviderConfig{
		Roots: []string{localRoot, "s3://bucket/laptop/raw/codex"},
	})
	require.True(t, ok)

	plan, err := provider.WatchPlan(t.Context())
	require.NoError(t, err)
	foundLocal := false
	for _, root := range plan.Roots {
		if root.Path == localRoot {
			foundLocal = true
		}
		assert.False(t, strings.HasPrefix(root.Path, "s3:"), root.Path)
	}
	assert.True(t, foundLocal, "watch plan should retain the local root")
}

func TestAntigravityChangedPathRelevance(t *testing.T) {
	root := t.TempDir()
	cli := filepath.Join(root, "antigravity-cli")
	ide := filepath.Join(root, "antigravity")
	cliConv := filepath.Join(cli, "conversations")
	ideConv := filepath.Join(ide, "conversations")
	summaries := filepath.Join(ide, AntigravitySummariesDBName)
	const (
		nonData = ChangedPathNonData
		unknown = ChangedPathUnclassified
	)
	for _, tc := range []struct {
		name  string
		agent AgentType
		roots []string
		path  string
		want  ChangedPathRelevance
	}{
		{
			"cli_shm", AgentAntigravityCLI,
			[]string{cli},
			filepath.Join(cliConv, "session.db-shm"), nonData,
		},
		{
			"cli_db", AgentAntigravityCLI,
			[]string{cli},
			filepath.Join(cliConv, "session.db"), unknown,
		},
		{
			"cli_wal", AgentAntigravityCLI,
			[]string{cli},
			filepath.Join(cliConv, "session.db-wal"), unknown,
		},
		{
			"cli_outside", AgentAntigravityCLI,
			[]string{cli},
			filepath.Join(root, "conversations", "session.db-shm"), unknown,
		},
		{
			"cli_unknown", AgentAntigravityCLI,
			[]string{cli},
			filepath.Join(cliConv, "unknown.bin"), unknown,
		},
		{
			"ide_shm", AgentAntigravity,
			[]string{ide},
			filepath.Join(ideConv, "session.db-shm"), nonData,
		},
		{
			"ide_db", AgentAntigravity,
			[]string{ide},
			filepath.Join(ideConv, "session.db"), unknown,
		},
		{
			"ide_wal", AgentAntigravity,
			[]string{ide},
			filepath.Join(ideConv, "session.db-wal"), unknown,
		},
		{"ide_titles_shm", AgentAntigravity, []string{ide}, summaries + "-shm", nonData},
		{"ide_titles_db", AgentAntigravity, []string{ide}, summaries, unknown},
		{"ide_titles_wal", AgentAntigravity, []string{ide}, summaries + "-wal", unknown},
		{
			"ide_unknown", AgentAntigravity,
			[]string{ide},
			filepath.Join(ideConv, "unknown.bin"), unknown,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider, ok := newTestProvider(tc.agent, ProviderConfig{Roots: tc.roots})
			require.True(t, ok)
			checkChangedPathRelevance(t, provider, tc.path, tc.want)
		})
	}
}

func TestGeminiChangedPathRelevance(t *testing.T) {
	root := t.TempDir()
	cli := filepath.Join(root, "antigravity-cli")
	ide := filepath.Join(root, "antigravity")
	inner := filepath.Join(cli, "another-gemini-home")
	cliConv := filepath.Join(cli, "conversations")
	ideConv := filepath.Join(ide, "conversations")
	chat := filepath.Join("tmp", "project", "chats", "session-fixture.json")
	summaries := filepath.Join(ide, AntigravitySummariesDBName)
	const (
		nonData = ChangedPathNonData
		unknown = ChangedPathUnclassified
	)
	for _, tc := range []struct {
		name  string
		agent AgentType
		roots []string
		path  string
		want  ChangedPathRelevance
	}{
		{
			"gemini_nested_cli_shm", AgentGemini,
			[]string{root},
			filepath.Join(cliConv, "session.db-shm"), nonData,
		},
		{
			"gemini_nested_cli_db", AgentGemini,
			[]string{root},
			filepath.Join(cliConv, "session.db"), nonData,
		},
		{
			"gemini_nested_ide_wal", AgentGemini,
			[]string{root},
			filepath.Join(ideConv, "session.db-wal"), nonData,
		},
		{"gemini_nested_ide_titles", AgentGemini, []string{root}, summaries, nonData},
		{"gemini_session", AgentGemini, []string{root}, filepath.Join(root, chat), unknown},
		{"gemini_tmp_dir", AgentGemini, []string{root}, filepath.Join(root, "tmp"), unknown},
		{
			"gemini_projects", AgentGemini,
			[]string{root},
			filepath.Join(root, "projects.json"), unknown,
		},
		{
			"gemini_trusted_folders", AgentGemini,
			[]string{root},
			filepath.Join(root, "trustedFolders.json"), unknown,
		},
		{
			"gemini_explicit_inner_root", AgentGemini,
			[]string{root, inner},
			filepath.Join(inner, chat), unknown,
		},
		{
			"gemini_outside_roots", AgentGemini,
			[]string{cli},
			filepath.Join(ide, "session.db-shm"), unknown,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider, ok := newTestProvider(tc.agent, ProviderConfig{Roots: tc.roots})
			require.True(t, ok)
			checkChangedPathRelevance(t, provider, tc.path, tc.want)
		})
	}
}

func TestVisualStudioCopilotReconciliationCacheAvoidsPerMemberRescans(t *testing.T) {
	const sessions = 300
	root := t.TempDir()
	path := filepath.Join(root, "20260714T120000_00000000_VSGitHubCopilot_traces.jsonl")
	var data strings.Builder
	for i := range sessions {
		id := fmt.Sprintf("00000000-0000-0000-0000-%012x", i)
		data.WriteString(vsCopilotTraceLineJSON(id, "chat", "1", "2", map[string]string{
			"gen_ai.operation.name": "chat",
		}))
		data.WriteByte('\n')
	}
	require.NoError(t, os.WriteFile(path, []byte(data.String()), 0o600))
	provider, ok := newTestProvider(AgentVSCopilot, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	checkSharedContainerScannedOnce(t, provider, sessions)
}

func TestWindsurfReconciliationCacheAvoidsPerMemberRescans(t *testing.T) {
	const sessions = 300
	root := filepath.Join(t.TempDir(), "Windsurf", "User")
	dbPath := filepath.Join(root, "workspaceStorage", "workspace", windsurfStateDBName)
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))
	chat := windsurfChatData{Tabs: make([]windsurfChatTab, 0, sessions)}
	for i := range sessions {
		chat.Tabs = append(chat.Tabs, windsurfChatTab{
			TabID: fmt.Sprintf("session-%03d", i),
			Bubbles: []windsurfChatBubble{
				{Type: "user", Text: "hello"},
				{Type: "assistant", Text: "world"},
			},
		})
	}
	payload, err := json.Marshal(chat)
	require.NoError(t, err)
	writeWindsurfStateDB(t, dbPath, string(payload))
	provider, ok := newTestProvider(AgentWindsurf, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	checkSharedContainerScannedOnce(t, provider, sessions)
}

func TestForgeStoredSourceHintScopes(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	forge, ok := newTestProvider(AgentForge, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	forgeScopes := forge.(StoredSourceHintScopeProvider)
	dbPath := filepath.Join(root, ForgeDBFilename)
	assert.Equal(t, []StoredSourceHintScope{{
		Path: dbPath, IncludeVirtualMembers: true,
	}}, forgeScopes.StoredSourceHintScopes(ChangedPathRequest{
		Path: dbPath + "-wal", WatchRoot: root,
	}))
	virtualPath := VirtualSourcePath(dbPath, "conversation-a")
	assert.Equal(t, []StoredSourceHintScope{{Path: virtualPath}},
		forgeScopes.StoredSourceHintScopes(ChangedPathRequest{
			Path: virtualPath, WatchRoot: root,
		}))
}

func TestVisualStudioCopilotStoredSourceHintScopes(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	visualStudio, ok := newTestProvider(AgentVSCopilot, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	visualStudioScopes := visualStudio.(StoredSourceHintScopeProvider)
	conversationID := "4a8f63f6-7626-4416-a874-fc7bd2c3f005"
	container := filepath.Join(
		root, ".vs", "SampleApp", "copilot-chat", "thread", "sessions",
		conversationID,
	)
	assert.Equal(t, []StoredSourceHintScope{{
		Path: container, IncludeVirtualMembers: true,
	}}, visualStudioScopes.StoredSourceHintScopes(ChangedPathRequest{Path: container}))
	member := VisualStudioCopilotVirtualPath(container, conversationID)
	assert.Equal(t, []StoredSourceHintScope{{Path: member}},
		visualStudioScopes.StoredSourceHintScopes(ChangedPathRequest{Path: member}))
}

func TestClaudeRetainsDialogueProjection(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "session-dialogue.jsonl")
	body := `{"type":"assistant","uuid":"a","sessionId":"dialogue","timestamp":"2026-05-01T10:00:00Z","message":{"role":"assistant","content":` + dialogueBlocks + `}}`
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	provider, ok := newTestProvider(AgentClaude, ProviderConfig{Roots: []string{root}, Machine: "local"})
	require.True(t, ok)
	outcome, err := provider.Parse(t.Context(), ParseRequest{Source: SourceRef{Provider: AgentClaude, DisplayPath: path, Opaque: MaterializedFileSource{Path: path}}})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	require.Len(t, outcome.Results[0].Result.Messages, 1)
	checkDialogueText(t, outcome.Results[0].Result.Messages[0])
}

func TestIflowRetainsDialogueProjection(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "session-dialogue.jsonl")
	body := `{"type":"assistant","uuid":"a","sessionId":"dialogue","timestamp":"2026-05-01T10:00:00Z","message":{"role":"assistant","content":` + dialogueBlocks + `}}`
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	provider, ok := newTestProvider(AgentIflow, ProviderConfig{Roots: []string{root}, Machine: "local"})
	require.True(t, ok)
	outcome, err := provider.Parse(t.Context(), ParseRequest{Source: SourceRef{Provider: AgentIflow, DisplayPath: path, Opaque: JSONLSource{Root: root, Path: path}}})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	require.Len(t, outcome.Results[0].Result.Messages, 1)
	checkDialogueText(t, outcome.Results[0].Result.Messages[0])
}

func TestPiRetainsDialogueProjection(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "session-dialogue.jsonl")
	body := `{"type":"session","version":3,"id":"dialogue","timestamp":"2026-05-01T10:00:00Z"}
{"type":"message","id":"a","message":{"role":"assistant","content":[{"type":"text","text":"Literal [Read: quokka.txt] [Thinking] quotation"},{"type":"thinking","thinking":"reasoningneedle"},{"type":"toolCall","id":"call-a","name":"read","arguments":{"file_path":"quokka.txt"}}]}}`
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	provider, ok := newTestProvider(AgentPi, ProviderConfig{Roots: []string{root}, Machine: "local"})
	require.True(t, ok)
	outcome, err := provider.Parse(t.Context(), ParseRequest{Source: SourceRef{Provider: AgentPi, DisplayPath: path, Opaque: JSONLSource{Root: root, Path: path}}})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	require.Len(t, outcome.Results[0].Result.Messages, 1)
	checkDialogueText(t, outcome.Results[0].Result.Messages[0])
}

func TestOpenClawRetainsDialogueProjection(t *testing.T) {
	b := newOpenClawRecordBuilder()
	require.NoError(t, b.consume(t.Context(), `{"type":"message","message":{"role":"assistant","content":`+dialogueBlocks+`}}`, false))
	require.Len(t, b.messages, 1)
	checkDialogueText(t, b.messages[0])
}

func TestQClawRetainsDialogueProjection(t *testing.T) {
	path, _ := writeQClawTestFile(t, "agent", `{"type":"session","id":"dialogue"}`, `{"type":"message","message":{"role":"assistant","content":`+dialogueBlocks+`}}`)
	_, messages, err := parseQClawSessionForTest(t, path, "project", "local")
	require.NoError(t, err)
	require.Len(t, messages, 1)
	checkDialogueText(t, messages[0])
}

func TestDevinRetainsDialogueProjection(t *testing.T) {
	message, ok := parseDevinStep(t.Context(), "dialogue", gjson.Parse(`{"source":"agent","message":`+dialogueBlocks+`}`), 0, "")
	require.True(t, ok)
	stored, ok, err := parseDevinDBMessageNode(t.Context(), "dialogue", devinMessageNodeRow{ChatMessage: `{"role":"assistant","content":` + dialogueBlocks + `}`}, 0, "")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, message.DialogueText, stored.DialogueText)

	checkDialogueText(t, message)
}

func TestCursorRetainsDialogueProjection(t *testing.T) {
	messages := parseCursorJSONL(t.Context(), `{"role":"assistant","message":{"content":`+dialogueBlocks+`}}`)
	require.Len(t, messages, 1)
	checkDialogueText(t, messages[0])
}

func TestOpenHandsRetainsDialogueProjection(t *testing.T) {
	message, ok, _ := parseOpenHandsActionEvent(t.Context(), gjson.Parse(`{"thought":[{"type":"text","text":"Literal [Read: quokka.txt] [Thinking] quotation"}],"thinking_dialogueBlocks":[{"type":"thinking","thinking":"reasoningneedle"},{"type":"thinking","thinking":"actionreasoningneedle"}],"tool_name":"terminal","tool_call_id":"call_a","tool_call":{"id":"call_a","name":"terminal","arguments":"{\"command\":\"tail -40 /tmp/server.log\"}"},"action":{"command":"tail -40 /tmp/server.log","kind":"TerminalAction"}}`), 0, "", time.Time{})
	require.True(t, ok)
	checkDialogueText(t, message)
	message, ok, _ = parseOpenHandsMessageEvent(t.Context(), gjson.Parse(`{"llm_message":{"role":"assistant","content":`+dialogueBlocks+`}}`), 0, "", time.Time{})
	require.True(t, ok)
	checkDialogueText(t, message)
}

func TestPiProviderDiscoversTranscriptInTauRoot(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	project := filepath.Join(root, "project")
	require.NoError(t, os.MkdirAll(project, 0o755))
	testkit.WriteSourceFile(t, filepath.Join(project, "pi-session.jsonl"),
		`{"type":"session","id":"pi-session","cwd":"/tmp/project"}`+"\n")

	provider, ok := newTestProvider(AgentPi, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	assert.Len(t, sources, 1)
}

func TestClaudeTypedPrompt(t *testing.T) {
	path := typedCorpus + "claude/project/typed.jsonl"
	r, err := parseClaudeSession(path, "project", "local")
	require.NoError(t, err)
	require.Len(t, r, 1)
	checkTypedPrompt(t, &r[0].Session, err)
	m, _, _, err := callParseClaudeSessionFrom(path, firstRecordEnd(t, path), 1, "0")
	require.NoError(t, err)
	require.Len(t, m, 1)
	assert.False(t, m[0].IsSystem)
	assert.Equal(t, RoleTool, m[0].Role)
	assert.Zero(t, claudeProviderUserMessageCount(m))
	assert.Equal(t, "<bash-stdout>clean</bash-stdout><bash-stderr>warning</bash-stderr>", m[0].Content)
	assert.Equal(t, SourceSubtypeToolResult, m[0].SourceSubtype)
}

func TestCodexTypedPrompt(t *testing.T) {
	path := typedCorpus + "codex/2026/09/02/rollout-2026-09-02T10-02-00-12345678-1234-4234-8234-12345678beef.jsonl"
	s, m, err := parseCodexTestSession(t, path, "local", true)
	require.NoError(t, err)
	assert.Equal(t, 2, s.UserMessageCount)
	assert.Equal(t, "!git status", s.FirstMessage)
	require.Len(t, m, 4)
	assert.True(t, m[0].IsSystem)
	assert.Equal(t, "!git status", m[1].Content)
	assert.Equal(t, SourceSubtypeLocalCommand, m[1].SourceSubtype)
	assert.False(t, m[2].IsSystem)
	assert.Equal(t, RoleTool, m[2].Role)
	assert.Contains(t, m[2].Content, "clean")
	assert.Equal(t, SourceSubtypeToolResult, m[2].SourceSubtype)
	m, _, _, err = parseCodexTestSessionFrom(t, path, firstRecordEnd(t, path), 0, true)
	require.NoError(t, err)
	require.Len(t, m, 4)
	assert.Equal(t, 2, codexProviderUserMessageCount(m))
	assert.Equal(t, SourceSubtypeToolResult, m[2].SourceSubtype)
}

func TestVSCodeCopilotTypedPrompt(t *testing.T) {
	path := typedCorpus + "vscode-copilot/workspaceStorage/workspace-hash/chatSessions/typed.json"
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	s, m, err := parseVSCodeCopilotData(data, path, "project", "local", AgentVSCodeCopilot)
	checkTypedPrompt(t, s, err)
	assert.True(t, m[0].IsSystem)
}

func TestGeminiTypedPromptWithAttachment(t *testing.T) {
	s, m, err := (&geminiProvider{}).parseSession(typedCorpus+"gemini/tmp/project/chats/session-2026-06-19T12-01-typed.json", "project", "local")
	checkTypedPrompt(t, s, err)
	require.GreaterOrEqual(t, len(m), 2)
	assert.Equal(t, "review @notes.txt", m[len(m)-2].Content)
	assert.Equal(t, RoleTool, m[len(m)-1].Role)
	assert.Equal(t, SourceSubtypeToolResult, m[len(m)-1].SourceSubtype)
	assert.True(t, m[0].IsSystem)
	assert.Equal(t, "--- Content from referenced files ---\n\nfile contents", m[len(m)-1].Content)
}

func TestQwenTypedPrompt(t *testing.T) {
	s, m, err := parseQwenSession(t.Context(), typedCorpus+"qwen/project/chats/session-typed.jsonl", "project", "local")
	checkTypedPrompt(t, s, err)
	require.GreaterOrEqual(t, len(m), 2)
	assert.Equal(t, "review @notes.txt", m[len(m)-2].Content)
	assert.Equal(t, RoleTool, m[len(m)-1].Role)
	assert.Equal(t, SourceSubtypeToolResult, m[len(m)-1].SourceSubtype)
	assert.True(t, m[0].IsSystem)
	assert.Equal(t, "file contents", m[len(m)-1].Content)
}

func TestOpenCodeTypedPrompt(t *testing.T) {
	s, m, err := parseOpenCodeDBSession(typedCorpus+"opencode/opencode-typed.db", "ses_files", "local")
	checkTypedPrompt(t, s, err)
	require.GreaterOrEqual(t, len(m), 2)
	assert.Equal(t, "review @notes.txt", m[len(m)-2].Content)
	assert.Equal(t, RoleTool, m[len(m)-1].Role)
	assert.Equal(t, SourceSubtypeToolResult, m[len(m)-1].SourceSubtype)
	assert.Equal(t, "[Attachment: notes.txt]\nnotes", m[1].Content)
	assert.Equal(t, m[0].SourceUUID+":attached", m[1].SourceUUID)
}

func TestQwenFailedMention(t *testing.T) {
	path := t.TempDir() + "/session.jsonl"
	require.NoError(t, os.WriteFile(path, []byte(`{"type":"system","subtype":"at_command","systemPayload":{"status":"error","userText":"review @missing"}}
{"type":"user","message":{"role":"user","parts":[{"text":"ordinary"},{"text":"prompt"}]}}
`), 0o600))
	s, m, err := parseQwenSession(t.Context(), path, "project", "local")
	require.NoError(t, err)
	require.Len(t, m, 1)
	assert.Equal(t, "ordinary prompt", s.FirstMessage)
}

func TestClaudeLiteralClosingTag(t *testing.T) {
	for _, suffix := range []string{"", "<bash-stderr>warning</bash-stderr>"} {
		m := ParsedMessage{Role: RoleUser, Content: "<bash-stdout></bash-stdout></bash-stdout>" + suffix}
		classifyClaudeUserText(&m, m.Content)
		assert.Equal(t, RoleTool, m.Role)
	}
}

func TestGeminiQuotedContextMarkers(t *testing.T) {
	for _, tag := range []string{"session_context", "hook_context"} {
		rows := parseGeminiMessage(gjson.Parse(`{"type":"user","content":"<`+tag+`> means what?"}`), 0)
		require.Len(t, rows, 1)
		assert.False(t, rows[0].IsSystem)
	}
}

func TestClaudeQuotedShellMarkers(t *testing.T) {
	for _, tag := range []string{"bash-stdout", "bash-stderr"} {
		m := ParsedMessage{Role: RoleUser, Content: "<" + tag + "> means what?"}
		classifyClaudeUserText(&m, m.Content)
		assert.True(t, isRealClaudeUserMessage(m))
	}
}

func TestCodexQuotedShellMarkers(t *testing.T) {
	path := t.TempDir() + "/rollout.jsonl"
	require.NoError(t, os.WriteFile(path, []byte(`{"type":"session_meta","payload":{"id":"quote"}}
{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"<user_action> means what?"}]}}
{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"<user_shell_command><command>ls</command> means what?"}]}}
`), 0o600))
	s, m, err := parseCodexTestSession(t, path, "local", true)
	require.NoError(t, err)
	assert.Equal(t, 2, s.UserMessageCount)
	require.Len(t, m, 2)
	assert.Equal(t, "<user_action> means what?", s.FirstMessage)
}
