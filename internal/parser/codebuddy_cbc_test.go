package parser

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeCodeBuddyJSONL(t testing.TB, path string, lines ...string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	body := strings.Join(lines, "\n") + "\n"
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
}

func writeCodeBuddyCatalogDB(t *testing.T, home string, stmts ...string) string {
	t.Helper()
	dbPath := filepath.Join(home, codebuddyCatalogDBName)
	require.NoError(t, os.MkdirAll(home, 0o755))
	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	for _, stmt := range stmts {
		_, err := db.ExecContext(t.Context(), stmt)
		require.NoError(t, err, "exec %s", stmt)
	}
	return dbPath
}

func newTestCodeBuddyProvider(t *testing.T, roots []string, machine string) Provider {
	t.Helper()
	def, ok := AgentByType(AgentCodeBuddy)
	require.True(t, ok)
	return newCodeBuddyProviderFactory(def).NewProvider(ProviderConfig{Roots: roots, Machine: machine})
}

func TestCodeBuddyCBCParseTranscriptAndUsage(t *testing.T) {
	home := t.TempDir()
	projects := filepath.Join(home, "projects")
	transcript := filepath.Join(projects, "-workspace-demo", "run-0001.jsonl")
	sidecar := filepath.Join(projects, "-workspace-demo", "run-0001", "tool-results", "call-1.txt")
	require.NoError(t, os.MkdirAll(filepath.Dir(sidecar), 0o755))
	require.NoError(t, os.WriteFile(sidecar, []byte("full build output\nok"), 0o600))

	writeCodeBuddyJSONL(t, transcript,
		`{"type":"session-meta","id":"meta-1","sessionId":"run-0001","timestamp":1793000000000,"meta":{}}`,
		`{"id":"u1","type":"message","role":"user","timestamp":1793000000001,"sessionId":"run-0001","cwd":"/workspace/demo","content":[{"type":"input_text","text":"<system-reminder data-role=\"user-context\">Rules apply.</system-reminder>"},{"type":"input_text","text":"Check the build"},{"type":"image_blob_ref","blob_id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","mime":"image/png","original_filename":"screen.png"}],"providerData":{"agent":"cli","conversationRequestId":"req-1"}}`,
		`{"id":"t1","type":"ai-title","aiTitle":"Verify Makefile build","timestamp":1793000000002}`,
		`{"id":"r1","parentId":"u1","type":"reasoning","timestamp":1793000000003,"content":[{"type":"text","text":"Inspect Makefile first."}],"providerData":{"agent":"cli","conversationRequestId":"req-1","messageId":"m1","stepSeq":1,"model":"glm-5.1","rawUsage":{"prompt_tokens":1000,"completion_tokens":120,"cache_read_input_tokens":600,"cache_creation_input_tokens":100,"completion_thinking_tokens":40}}}`,
		`{"id":"a1","parentId":"r1","type":"message","role":"assistant","timestamp":1793000000004,"content":[{"type":"output_text","text":"Running tests now."}],"providerData":{"agent":"cli","conversationRequestId":"req-1","messageId":"m1","stepSeq":1,"model":"glm-5.1","rawUsage":{"prompt_tokens":1000,"completion_tokens":120,"cache_read_input_tokens":600,"cache_creation_input_tokens":100,"completion_thinking_tokens":40}}}`,
		`{"id":"c1","parentId":"a1","type":"function_call","name":"Bash","callId":"call-1","arguments":"{\"command\":\"make test\"}","timestamp":1793000000005,"providerData":{"agent":"cli","conversationRequestId":"req-1","messageId":"m1","stepSeq":1,"model":"glm-5.1"}}`,
		`{"id":"res1","parentId":"c1","type":"function_call_result","name":"Bash","callId":"call-1","output":"<persisted-output>\nOutput too large. Full output saved to: `+filepath.ToSlash(sidecar)+`\n</persisted-output>","timestamp":1793000000006,"providerData":{"toolResult":{"subAgent":{"sessionId":"agent-review"}}}}`,
		`{"id":"u2","parentId":"res1","type":"function_call_result","name":"AskUserQuestion","callId":"call-ask","output":" · Deploy target? → staging","timestamp":1793000000007}`,
		`{"id":"a2","parentId":"u2","type":"message","role":"assistant","timestamp":1793000000008,"content":[{"type":"output_text","text":"All green."}],"providerData":{"agent":"cli","conversationRequestId":"req-2","messageId":"m2","stepSeq":1,"model":"glm-5.1","usage":{"inputTokens":500,"outputTokens":25,"cacheReadInputTokens":0}}}`,
		`{"id":"term1","type":"acp-terminal-state","stopReason":"end_turn","timestamp":1793000000009}`,
	)

	p := newTestCodeBuddyProvider(t, []string{projects}, "mac")

	sources, err := p.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)

	fp, err := p.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)
	require.NotEmpty(t, fp.Hash)

	outcome, err := p.Parse(t.Context(), ParseRequest{Source: sources[0], Fingerprint: fp})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	res := outcome.Results[0].Result

	assert.Equal(t, "codebuddy:run-0001", res.Session.ID)
	assert.Equal(t, "run-0001", res.Session.SourceSessionID)
	assert.Equal(t, "cli", res.Session.Entrypoint)
	assert.Equal(t, "Verify Makefile build", res.Session.SessionName)
	assert.Equal(t, "/workspace/demo", res.Session.Cwd)
	assert.Equal(t, "demo", res.Session.Project)
	assert.Equal(t, 2, res.Session.UserMessageCount)
	assert.Equal(t, "Check the build", res.Session.FirstMessage)
	assert.Equal(t, TerminationAwaitingUser, res.Session.TerminationStatus)
	assert.Equal(t, 145, res.Session.TotalOutputTokens)
	assert.Equal(t, 1000, res.Session.PeakContextTokens)

	// Messages: system_reminder, user prompt, grouped assistant (reasoning+text+tool),
	// tool_result (persisted output resolved), AskUserQuestion answer, final assistant.
	require.Len(t, res.Messages, 6)
	assert.True(t, res.Messages[0].IsSystem)
	assert.Equal(t, "system_reminder", res.Messages[0].SourceSubtype)

	assert.Equal(t, RoleUser, res.Messages[1].Role)
	assert.Equal(t, "Check the build\n\n[Image: screen.png]", res.Messages[1].Content)

	grouped := res.Messages[2]
	assert.Equal(t, RoleAssistant, grouped.Role)
	assert.True(t, grouped.HasThinking)
	assert.Equal(t, "Inspect Makefile first.", grouped.ThinkingText)
	assert.Equal(t, "glm-5.1", grouped.Model)
	assert.Equal(t, "cb:req-1:m1:1", grouped.SourceUUID)
	assert.JSONEq(t, `{"input_tokens":300,"output_tokens":120,"cache_read_input_tokens":600,"cache_creation_input_tokens":100,"reasoning_tokens":40}`, string(grouped.TokenUsage))
	require.Len(t, grouped.ToolCalls, 1)
	assert.Equal(t, "Bash", grouped.ToolCalls[0].ToolName)
	assert.Equal(t, "codebuddy:run-0001:subagent:agent-review", grouped.ToolCalls[0].SubagentSessionID)

	require.Len(t, res.Messages[3].ToolResults, 1)
	assert.False(t, res.Messages[3].ToolResults[0].PersistedOutputUnresolved)
	assert.Contains(t, res.Messages[3].ToolResults[0].ContentRaw, "full build output")

	assert.Equal(t, "ask_user_answer", res.Messages[4].SourceSubtype)
	assert.Equal(t, "[Answer: Deploy target?] staging", res.Messages[4].Content)

	assert.Equal(t, "All green.", res.Messages[5].Content)
	assert.Equal(t, "cb:req-2:m2:1", res.Messages[5].SourceUUID)
}

func TestCodeBuddyCBCReplayRewindAndCompaction(t *testing.T) {
	t.Run("mid-file rewind follows new branch", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "projects", "p", "s1.jsonl")
		writeCodeBuddyJSONL(t, path,
			`{"id":"u1","type":"message","role":"user","timestamp":1793000000001,"content":"first"}`,
			`{"id":"a1","parentId":"u1","type":"message","role":"assistant","timestamp":1793000000002,"content":"old reply"}`,
			`{"id":"notice","parentId":"u1","type":"resend-fork-notice","timestamp":1793000000003}`,
			`{"id":"u2","parentId":"u1","type":"message","role":"user","timestamp":1793000000004,"content":"retry prompt"}`,
			`{"id":"a2","parentId":"u2","type":"message","role":"assistant","timestamp":1793000000005,"content":"new reply"}`,
		)
		res, ok, err := parseCodeBuddyCBCFile(t.Context(), codebuddyCBCParseInput{path: path, project: "p"})
		require.NoError(t, err)
		require.True(t, ok)
		require.Len(t, res.Messages, 3)
		assert.Equal(t, "first", res.Messages[0].Content)
		assert.Equal(t, "retry prompt", res.Messages[1].Content)
		assert.Equal(t, "new reply", res.Messages[2].Content)
	})

	t.Run("trailing rewind stops at notice parent", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "projects", "p", "s2.jsonl")
		writeCodeBuddyJSONL(t, path,
			`{"id":"u1","type":"message","role":"user","timestamp":1793000000001,"content":"kept"}`,
			`{"id":"a1","parentId":"u1","type":"message","role":"assistant","timestamp":1793000000002,"content":"rewound"}`,
			`{"id":"notice","parentId":"u1","type":"resend-fork-notice","timestamp":1793000000003}`,
		)
		res, ok, err := parseCodeBuddyCBCFile(t.Context(), codebuddyCBCParseInput{path: path, project: "p"})
		require.NoError(t, err)
		require.True(t, ok)
		require.Len(t, res.Messages, 1)
		assert.Equal(t, "kept", res.Messages[0].Content)
	})

	t.Run("compaction walks logicalParentId", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "projects", "p", "s3.jsonl")
		writeCodeBuddyJSONL(t, path,
			`{"id":"u1","type":"message","role":"user","timestamp":1793000000001,"content":"before compact"}`,
			`{"id":"sum1","logicalParentId":"u1","type":"message","role":"user","timestamp":1793000000002,"content":"<cb_summary>Summary</cb_summary>","providerData":{"isCompacted":true}}`,
			`{"id":"notice","parentId":"sum1","type":"resend-fork-notice","timestamp":1793000000003}`,
			`{"id":"u2","parentId":"sum1","type":"message","role":"user","timestamp":1793000000004,"content":"after compact"}`,
		)
		res, ok, err := parseCodeBuddyCBCFile(t.Context(), codebuddyCBCParseInput{path: path, project: "p"})
		require.NoError(t, err)
		require.True(t, ok)
		require.Len(t, res.Messages, 3)
		assert.Equal(t, "before compact", res.Messages[0].Content)
		assert.True(t, res.Messages[1].IsCompactBoundary)
		assert.Equal(t, "after compact", res.Messages[2].Content)
	})

	t.Run("rewind before first prompt yields empty replacement", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "projects", "p", "s4.jsonl")
		writeCodeBuddyJSONL(t, path,
			`{"id":"u1","type":"message","role":"user","timestamp":1793000000001,"content":"first"}`,
			`{"id":"a1","parentId":"u1","type":"message","role":"assistant","timestamp":1793000000002,"content":"reply"}`,
			`{"id":"notice","type":"resend-fork-notice","timestamp":1793000000003}`,
		)
		res, ok, err := parseCodeBuddyCBCFile(t.Context(), codebuddyCBCParseInput{path: path, project: "p"})
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, "codebuddy:s4", res.Session.ID)
		assert.Empty(t, res.Messages)
		assert.Zero(t, res.Session.MessageCount)
		assert.Zero(t, res.Session.UserMessageCount)
	})

	t.Run("metadata-only trailing rewind still skips", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "projects", "p", "s5.jsonl")
		writeCodeBuddyJSONL(t, path,
			`{"type":"session-meta","id":"m1","sessionId":"s5","timestamp":1793000000001,"meta":{}}`,
			`{"id":"notice","type":"resend-fork-notice","timestamp":1793000000002}`,
		)
		_, ok, err := parseCodeBuddyCBCFile(t.Context(), codebuddyCBCParseInput{path: path, project: "p"})
		require.NoError(t, err)
		assert.False(t, ok)
	})

	t.Run("unlinked rewind before response keeps only replacement", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "projects", "p", "s6.jsonl")
		writeCodeBuddyJSONL(t, path,
			`{"id":"u1","type":"message","role":"user","timestamp":1793000000001,"content":"discarded prompt"}`,
			`{"id":"mu-old","type":"model-usage","timestamp":1793000000002,"providerData":{"agent":"cli","conversationRequestId":"req-old","messageId":"m-old","stepSeq":1,"model":"glm-5.1","rawUsage":{"prompt_tokens":900,"completion_tokens":99}}}`,
			`{"id":"notice","type":"resend-fork-notice","timestamp":1793000000003}`,
			`{"id":"u2","type":"message","role":"user","timestamp":1793000000004,"content":"replacement prompt"}`,
		)
		res, ok, err := parseCodeBuddyCBCFile(t.Context(), codebuddyCBCParseInput{path: path, project: "p"})
		require.NoError(t, err)
		require.True(t, ok)
		require.Len(t, res.Messages, 1)
		assert.Equal(t, "replacement prompt", res.Messages[0].Content)
		assert.Equal(t, "replacement prompt", res.Session.FirstMessage)
		assert.Equal(t, 1, res.Session.UserMessageCount)
		assert.Zero(t, res.Session.TotalOutputTokens)
	})

	t.Run("unlinked rewind with unlinked continuation keeps full replacement", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "projects", "p", "s7.jsonl")
		writeCodeBuddyJSONL(t, path,
			`{"id":"u1","type":"message","role":"user","timestamp":1793000000001,"content":"discarded"}`,
			`{"id":"notice","type":"resend-fork-notice","timestamp":1793000000002}`,
			`{"id":"u2","type":"message","role":"user","timestamp":1793000000003,"content":"fresh prompt"}`,
			`{"id":"a2","type":"message","role":"assistant","timestamp":1793000000004,"content":"fresh reply"}`,
		)
		res, ok, err := parseCodeBuddyCBCFile(t.Context(), codebuddyCBCParseInput{path: path, project: "p"})
		require.NoError(t, err)
		require.True(t, ok)
		require.Len(t, res.Messages, 2)
		assert.Equal(t, "fresh prompt", res.Messages[0].Content)
		assert.Equal(t, "fresh reply", res.Messages[1].Content)
		assert.Equal(t, 1, res.Session.UserMessageCount)
	})

	t.Run("linked discarded branch does not drop unlinked replacement", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "projects", "p", "s8.jsonl")
		writeCodeBuddyJSONL(t, path,
			`{"id":"u1","type":"message","role":"user","timestamp":1793000000001,"content":"discarded prompt"}`,
			`{"id":"a1","parentId":"u1","type":"message","role":"assistant","timestamp":1793000000002,"content":"discarded reply"}`,
			`{"id":"notice","type":"resend-fork-notice","timestamp":1793000000003}`,
			`{"id":"u2","type":"message","role":"user","timestamp":1793000000004,"content":"replacement prompt"}`,
			`{"id":"a2","type":"message","role":"assistant","timestamp":1793000000005,"content":"replacement reply"}`,
		)
		res, ok, err := parseCodeBuddyCBCFile(t.Context(), codebuddyCBCParseInput{path: path, project: "p"})
		require.NoError(t, err)
		require.True(t, ok)
		require.Len(t, res.Messages, 2)
		assert.Equal(t, "replacement prompt", res.Messages[0].Content)
		assert.Equal(t, "replacement reply", res.Messages[1].Content)
	})

	t.Run("retained response keeps unparented usage after rewind while discarded branch drops it", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "projects", "p", "s9.jsonl")
		writeCodeBuddyJSONL(t, path,
			`{"id":"u1","type":"message","role":"user","timestamp":1793000000001,"content":"kept prompt"}`,
			`{"id":"a1","parentId":"u1","type":"message","role":"assistant","timestamp":1793000000002,"content":"kept reply","providerData":{"agent":"cli","conversationRequestId":"req-1","messageId":"m1","stepSeq":1,"model":"glm-5.1","rawUsage":{"prompt_tokens":100}}}`,
			`{"id":"mu1","type":"model-usage","timestamp":1793000000003,"providerData":{"agent":"cli","conversationRequestId":"req-1","messageId":"m1","stepSeq":1,"model":"glm-5.1","rawUsage":{"completion_tokens":35}}}`,
			`{"id":"u2","parentId":"a1","type":"message","role":"user","timestamp":1793000000004,"content":"discarded"}`,
			`{"id":"mu2","type":"model-usage","timestamp":1793000000005,"providerData":{"agent":"cli","conversationRequestId":"req-2","messageId":"m2","stepSeq":1,"model":"glm-5.1","rawUsage":{"prompt_tokens":500,"completion_tokens":99}}}`,
			`{"id":"notice","parentId":"a1","type":"resend-fork-notice","timestamp":1793000000006}`,
		)
		res, ok, err := parseCodeBuddyCBCFile(t.Context(), codebuddyCBCParseInput{path: path, project: "p"})
		require.NoError(t, err)
		require.True(t, ok)
		require.Len(t, res.Messages, 2)
		assert.Equal(t, 35, res.Messages[1].OutputTokens)
		assert.Equal(t, 35, res.Session.TotalOutputTokens)
		assert.Equal(t, 100, res.Session.PeakContextTokens)
	})
}

func TestCodeBuddyCBCSubagentAndCatalog(t *testing.T) {
	home := t.TempDir()
	projects := filepath.Join(home, "projects")
	mainPath := filepath.Join(projects, "proj", "run-child.jsonl")
	subPath := filepath.Join(projects, "proj", "run-child", "subagents", "agent-team.jsonl")

	writeCodeBuddyCatalogDB(t, home,
		`CREATE TABLE conversations (id TEXT PRIMARY KEY, workspace_authority TEXT, title TEXT, custom_title TEXT, runtime_session_id TEXT, fork_source_id TEXT, deleted_at INTEGER)`,
		`INSERT INTO conversations VALUES ('conv-remote', 'ssh-remote+box', 'Remote', 'Should Ignore', 'run-child', NULL, NULL)`,
		`INSERT INTO conversations VALUES ('conv-parent', NULL, 'Parent', NULL, 'run-parent', NULL, NULL)`,
		`INSERT INTO conversations VALUES ('conv-child', NULL, 'Generated', 'My Custom Title', 'run-child', 'conv-parent', NULL)`,
	)

	writeCodeBuddyJSONL(t, mainPath,
		`{"id":"u1","type":"message","role":"user","timestamp":1793000000001,"sessionId":"run-child","content":"Continue from fork"}`,
		`{"id":"a1","parentId":"u1","type":"message","role":"assistant","timestamp":1793000000002,"content":"On it."}`,
	)
	writeCodeBuddyJSONL(t, subPath,
		`{"type":"session-meta","id":"meta-1","sessionId":"agent-team","timestamp":1793000000010,"meta":{"teamContext":{"memberName":"Explore-1"}}}`,
		`{"id":"tu1","type":"message","role":"user","timestamp":1793000000011,"content":[{"type":"input_text","text":"<system-reminder data-role=\"team-context\">Team rules</system-reminder>"},{"type":"input_text","text":"<teammate-message teammate_id=\"team-lead\" summary=\"Initial task assignment for Explore-1\">\nList the build scripts\n</teammate-message>"}],"providerData":{"agent":"Explore-1"}}`,
		`{"id":"ta1","parentId":"tu1","type":"message","role":"assistant","timestamp":1793000000012,"content":"Found Makefile."}`,
	)

	p := newTestCodeBuddyProvider(t, []string{home}, "dev")

	// FindSource resolves both main sessions and nested :subagent: IDs.
	mainSrc, found, err := p.FindSource(t.Context(), FindSourceRequest{RawSessionID: "codebuddy:run-child"})
	require.NoError(t, err)
	require.True(t, found)

	subSrc, found, err := p.FindSource(t.Context(), FindSourceRequest{RawSessionID: "codebuddy:run-child:subagent:agent-team"})
	require.NoError(t, err)
	require.True(t, found)

	mainOut, err := p.Parse(t.Context(), ParseRequest{Source: mainSrc})
	require.NoError(t, err)
	require.Len(t, mainOut.Results, 1)
	mainSess := mainOut.Results[0].Result.Session
	assert.Equal(t, "My Custom Title", mainSess.SessionName)
	assert.Equal(t, "codebuddy:run-parent", mainSess.ParentSessionID)
	assert.Equal(t, RelFork, mainSess.RelationshipType)

	subOut, err := p.Parse(t.Context(), ParseRequest{Source: subSrc})
	require.NoError(t, err)
	require.Len(t, subOut.Results, 1)
	subSess := subOut.Results[0].Result.Session
	assert.Equal(t, "codebuddy:run-child:subagent:agent-team", subSess.ID)
	assert.Equal(t, "codebuddy:run-child", subSess.ParentSessionID)
	assert.Equal(t, RelSubagent, subSess.RelationshipType)
	assert.Equal(t, "Explore-1", subSess.AgentLabel)
	assert.Equal(t, "List the build scripts", subSess.FirstMessage)
	assert.Equal(t, 1, subSess.UserMessageCount)
}

func TestCodeBuddyProviderClaudeLayoutAndLegacyCoexistence(t *testing.T) {
	home := t.TempDir()
	// Both 5.x projects/ and 4.x history/ live under one CodeBuddy home.
	cbcConverted := filepath.Join(home, "projects", "proj", "conv_shared.jsonl")
	cbcSub := filepath.Join(home, "projects", "proj", "conv_shared", "subagents", "agent-1.jsonl")
	sidecar := filepath.Join(home, "projects", "proj", "conv_shared", "tool-results", "out-1.txt")
	writeCodeBuddyJSONL(t, cbcConverted, `{"id":"u1","type":"message","role":"user","timestamp":1793000000001,"content":"5x turn"}`)
	writeCodeBuddyJSONL(t, cbcSub, `{"id":"su1","type":"message","role":"user","timestamp":1793000000002,"content":"sub turn"}`)
	require.NoError(t, os.MkdirAll(filepath.Dir(sidecar), 0o755))
	require.NoError(t, os.WriteFile(sidecar, []byte("v1"), 0o600))

	// 4.x shared (superseded by 5.x) and 4.x-only (still imported).
	for _, id := range []string{"conv_shared", "conv_legacy_only"} {
		convDir := filepath.Join(home, "history", "ws_1", id)
		require.NoError(t, os.MkdirAll(filepath.Join(convDir, "messages"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(convDir, "index.json"), []byte(`{"messages":[{"id":"m1"}]}`), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(convDir, "messages", "m1.json"), []byte(`{"role":"user","message":{"content":[{"type":"text","text":"4x turn"}]}}`), 0o600))
	}

	p := newTestCodeBuddyProvider(t, []string{home}, "")

	// Tool-results sidecar change maps to both parent and subagent via claudeSourceSet.
	changed, err := p.SourcesForChangedPath(t.Context(), ChangedPathRequest{Path: sidecar})
	require.NoError(t, err)
	require.Len(t, changed, 2)

	// Composite fingerprint changes when sidecar changes.
	mainSrc, found, err := p.FindSource(t.Context(), FindSourceRequest{RawSessionID: "conv_shared"})
	require.NoError(t, err)
	require.True(t, found)

	// ParseSourceSize includes persisted tool-results sidecars for 5.x and
	// delegates 4.x sources to default sizing.
	sizer, ok := p.(ParseSourceSizer)
	require.True(t, ok)
	mainInfo, err := os.Stat(cbcConverted)
	require.NoError(t, err)
	sidecarInfo, err := os.Stat(sidecar)
	require.NoError(t, err)
	gotSize, err := sizer.ParseSourceSize(t.Context(), mainSrc)
	require.NoError(t, err)
	assert.Equal(t, mainInfo.Size()+sidecarInfo.Size(), gotSize)
	legacySrc, found, err := p.FindSource(t.Context(), FindSourceRequest{RawSessionID: "conv_legacy_only"})
	require.NoError(t, err)
	require.True(t, found)
	_, err = sizer.ParseSourceSize(t.Context(), legacySrc)
	require.ErrorIs(t, err, ErrUseDefaultParseSourceSize)
	fp1, err := p.Fingerprint(t.Context(), mainSrc)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(sidecar, []byte("v2-updated"), 0o600))
	fp2, err := p.Fingerprint(t.Context(), mainSrc)
	require.NoError(t, err)
	assert.NotEqual(t, fp1.Hash, fp2.Hash)

	// Superseded 4.x manifest skips cleanly; unconverted 4.x manifest still parses.
	sources, err := p.Discover(t.Context())
	require.NoError(t, err)
	var parsedIDs []string
	for _, src := range sources {
		out, err := p.Parse(t.Context(), ParseRequest{Source: src})
		require.NoError(t, err)
		for _, r := range out.Results {
			parsedIDs = append(parsedIDs, r.Result.Session.ID)
		}
	}
	assert.ElementsMatch(t, []string{
		"codebuddy:conv_shared",
		"codebuddy:conv_shared:subagent:agent-1",
		"codebuddy:conv_legacy_only",
	}, parsedIDs)

	// Scoped reconciliation accepts the configured home root.
	plan, err := p.ResolveReconciliationScopes(t.Context(), ReconciliationScopeRequest{Roots: []string{home}})
	require.NoError(t, err)
	assert.NotEmpty(t, plan.Scopes)
}

func TestCodeBuddyCBCTruncatedTailAndMalformedLines(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "projects", "p", "trunc.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	body := "{\"id\":\"u1\",\"type\":\"message\",\"role\":\"user\",\"timestamp\":1793000000001,\"content\":\"hello\"}\n" +
		"not-json\n" +
		"{\"id\":\"a1\",\"type\":\"message\"" // partial tail without trailing newline
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))

	res, ok, err := parseCodeBuddyCBCFile(t.Context(), codebuddyCBCParseInput{path: path, project: "p"})
	require.NoError(t, err)
	require.True(t, ok)
	assert.True(t, res.Session.IsTruncated)
	assert.Equal(t, 1, res.Session.MalformedLines)
	assert.Equal(t, TerminationTruncated, res.Session.TerminationStatus)

	// An unfinished first line alone returns an incomplete outcome so sync does
	// not replace an archived conversation with an empty session.
	firstLinePath := filepath.Join(dir, "projects", "p", "first-line.jsonl")
	require.NoError(t, os.WriteFile(firstLinePath, []byte(`{"id":"u1","type":"message"`), 0o600))
	p := newTestCodeBuddyProvider(t, []string{filepath.Join(dir, "projects")}, "")
	src, found, err := p.FindSource(t.Context(), FindSourceRequest{RawSessionID: "first-line"})
	require.NoError(t, err)
	require.True(t, found)
	out, err := p.Parse(t.Context(), ParseRequest{Source: src})
	require.NoError(t, err)
	assert.False(t, out.ResultSetComplete)
	assert.Empty(t, out.Results)
}

func TestCodeBuddyCBCStepSeqGroupingAndCacheOnlyContext(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "projects", "p", "steps.jsonl")
	writeCodeBuddyJSONL(t, path,
		`{"id":"u1","type":"message","role":"user","timestamp":1793000000001,"content":"run"}`,
		`{"id":"a1","parentId":"u1","type":"message","role":"assistant","timestamp":1793000000002,"content":"step 1","providerData":{"agent":"cli","conversationRequestId":"req-1","messageId":"m1","stepSeq":1,"model":"glm-5.1","rawUsage":{"prompt_tokens":200,"completion_tokens":30}}}`,
		`{"id":"a2","parentId":"a1","type":"message","role":"assistant","timestamp":1793000000003,"content":"step 2","providerData":{"agent":"cli","conversationRequestId":"req-1","messageId":"m1","stepSeq":2,"model":"glm-5.1","rawUsage":{"prompt_tokens":0,"completion_tokens":15,"cache_read_input_tokens":80}}}`,
		`{"id":"a3","parentId":"a2","type":"message","role":"assistant","timestamp":1793000000004,"content":"cache only","providerData":{"agent":"cli","conversationRequestId":"req-2","messageId":"m2","stepSeq":1,"model":"glm-5.1","rawUsage":{"cache_read_input_tokens":80}}}`,
		`{"id":"mu1","parentId":"a3","type":"model-usage","timestamp":1793000000005,"providerData":{"agent":"cli","conversationRequestId":"req-3","messageId":"m3","stepSeq":1,"model":"glm-5.1","rawUsage":{"cache_read_input_tokens":120}}}`,
		`{"id":"mu1-dup","parentId":"a3","type":"model-usage","timestamp":1793000000006,"providerData":{"agent":"cli","conversationRequestId":"req-3","messageId":"m3","stepSeq":1,"model":"glm-5.1","rawUsage":{"cache_read_input_tokens":120}}}`,
		`{"id":"a4-empty","parentId":"a3","type":"message","role":"assistant","timestamp":1793000000007,"content":[],"providerData":{"agent":"cli","conversationRequestId":"req-4","messageId":"m4","stepSeq":1,"model":"glm-5.1","rawUsage":{"cache_creation_input_tokens":50}}}`,
		`{"id":"mu-zero","parentId":"a4-empty","type":"model-usage","timestamp":1793000000008,"providerData":{"agent":"cli","conversationRequestId":"req-5","messageId":"m5","stepSeq":1,"model":"glm-5.1","rawUsage":{"prompt_tokens":0,"completion_tokens":0,"cache_read_input_tokens":0}}}`,
	)

	res, ok, err := parseCodeBuddyCBCFile(t.Context(), codebuddyCBCParseInput{path: path, project: "p"})
	require.NoError(t, err)
	require.True(t, ok)
	require.Len(t, res.Messages, 6)

	assert.Equal(t, "cb:req-1:m1:1", res.Messages[1].SourceUUID)
	assert.Equal(t, 200, res.Messages[1].ContextTokens)
	assert.True(t, res.Messages[1].HasContextTokens)

	assert.Equal(t, "cb:req-1:m1:2", res.Messages[2].SourceUUID)
	assert.Equal(t, 0, res.Messages[2].ContextTokens)
	assert.True(t, res.Messages[2].HasContextTokens)
	assert.JSONEq(t, `{"input_tokens":0,"output_tokens":15,"cache_read_input_tokens":80}`, string(res.Messages[2].TokenUsage))
	assert.Equal(t, 45, res.Session.TotalOutputTokens)
	assert.Equal(t, 200, res.Session.PeakContextTokens)

	assert.Equal(t, 0, res.Messages[3].ContextTokens)
	assert.False(t, res.Messages[3].HasContextTokens)

	// Standalone cache-read model-usage kept once as a hidden usage row without inferring context.
	assert.True(t, res.Messages[4].IsSystem)
	assert.Empty(t, res.Messages[4].Content)
	assert.Equal(t, "cb:req-3:m3:1", res.Messages[4].SourceUUID)
	assert.Equal(t, 0, res.Messages[4].ContextTokens)
	assert.False(t, res.Messages[4].HasContextTokens)
	assert.False(t, res.Messages[4].HasOutputTokens)
	assert.JSONEq(t, `{"cache_read_input_tokens":120}`, string(res.Messages[4].TokenUsage))

	// Empty assistant group with cache-write usage kept on flush without inferring context.
	assert.True(t, res.Messages[5].IsSystem)
	assert.Empty(t, res.Messages[5].Content)
	assert.Equal(t, "cb:req-4:m4:1", res.Messages[5].SourceUUID)
	assert.Equal(t, 0, res.Messages[5].ContextTokens)
	assert.False(t, res.Messages[5].HasContextTokens)
	assert.JSONEq(t, `{"cache_creation_input_tokens":50}`, string(res.Messages[5].TokenUsage))
}

func TestCodeBuddyCBCPartialThenCompleteUsage(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "projects", "p", "partial-usage.jsonl")
	writeCodeBuddyJSONL(t, path,
		`{"id":"u1","type":"message","role":"user","timestamp":1793000000001,"content":"check"}`,
		`{"id":"r1","parentId":"u1","type":"reasoning","timestamp":1793000000002,"content":[{"type":"text","text":"thinking"}],"providerData":{"agent":"cli","conversationRequestId":"req-1","messageId":"m1","stepSeq":1,"model":"glm-5.1","rawUsage":{"prompt_tokens":1000}}}`,
		`{"id":"a1","parentId":"r1","type":"message","role":"assistant","timestamp":1793000000003,"content":[{"type":"output_text","text":"running tool"}],"providerData":{"agent":"cli","conversationRequestId":"req-1","messageId":"m1","stepSeq":1,"model":"glm-5.1","rawUsage":{"prompt_tokens":1000,"completion_tokens":120,"cache_read_input_tokens":600,"completion_thinking_tokens":40}}}`,
		`{"id":"c1","parentId":"a1","type":"function_call","name":"Bash","callId":"call-1","arguments":"{\"command\":\"ls\"}","timestamp":1793000000004,"providerData":{"agent":"cli","conversationRequestId":"req-1","messageId":"m1","stepSeq":1,"model":"glm-5.1","rawUsage":{"prompt_tokens":1000,"completion_tokens":120,"cache_read_input_tokens":600,"completion_thinking_tokens":40}}}`,
		`{"id":"res1","parentId":"c1","type":"function_call_result","name":"Bash","callId":"call-1","output":"ok","timestamp":1793000000005}`,
		`{"id":"mu1","parentId":"c1","type":"model-usage","timestamp":1793000000006,"providerData":{"agent":"cli","conversationRequestId":"req-1","messageId":"m1","stepSeq":1,"model":"glm-5.1","rawUsage":{"prompt_tokens":1000,"completion_tokens":120,"cache_read_input_tokens":600,"cache_creation_input_tokens":100,"completion_thinking_tokens":40}}}`,
	)

	res, ok, err := parseCodeBuddyCBCFile(t.Context(), codebuddyCBCParseInput{path: path, project: "p"})
	require.NoError(t, err)
	require.True(t, ok)
	// user, grouped assistant, tool_result (no duplicate standalone model-usage row).
	require.Len(t, res.Messages, 3)

	asst := res.Messages[1]
	assert.Equal(t, "cb:req-1:m1:1", asst.SourceUUID)
	assert.Equal(t, 120, asst.OutputTokens)
	assert.Equal(t, 1000, asst.ContextTokens)
	assert.JSONEq(t, `{"input_tokens":300,"output_tokens":120,"cache_read_input_tokens":600,"cache_creation_input_tokens":100,"reasoning_tokens":40}`, string(asst.TokenUsage))
	assert.Equal(t, 120, res.Session.TotalOutputTokens)
	assert.Equal(t, 1000, res.Session.PeakContextTokens)

	// Reasoning tokens arriving before completion_tokens must survive merging
	// and clamp only against the final output total.
	reasonFirstPath := filepath.Join(dir, "projects", "p", "reason-before-output.jsonl")
	writeCodeBuddyJSONL(t, reasonFirstPath,
		`{"id":"u1","type":"message","role":"user","timestamp":1793000000001,"content":"think"}`,
		`{"id":"r1","parentId":"u1","type":"reasoning","timestamp":1793000000002,"content":[{"type":"text","text":"deep thought"}],"providerData":{"agent":"cli","conversationRequestId":"req-2","messageId":"m2","stepSeq":1,"model":"glm-5.1","rawUsage":{"prompt_tokens":100,"completion_thinking_tokens":40}}}`,
		`{"id":"a1","parentId":"r1","type":"message","role":"assistant","timestamp":1793000000003,"content":[{"type":"output_text","text":"answer"}],"providerData":{"agent":"cli","conversationRequestId":"req-2","messageId":"m2","stepSeq":1,"model":"glm-5.1","rawUsage":{"prompt_tokens":100,"completion_tokens":120}}}`,
	)
	res2, ok, err := parseCodeBuddyCBCFile(t.Context(), codebuddyCBCParseInput{path: reasonFirstPath, project: "p"})
	require.NoError(t, err)
	require.True(t, ok)
	require.Len(t, res2.Messages, 2)
	assert.Equal(t, 120, res2.Messages[1].OutputTokens)
	assert.Equal(t, 100, res2.Messages[1].ContextTokens)
	assert.JSONEq(t, `{"input_tokens":100,"output_tokens":120,"reasoning_tokens":40}`, string(res2.Messages[1].TokenUsage))

	// Split standalone model-usage records (reasoning before output) merge
	// before deciding whether to emit a single hidden usage row.
	splitStandalonePath := filepath.Join(dir, "projects", "p", "split-standalone.jsonl")
	writeCodeBuddyJSONL(t, splitStandalonePath,
		`{"id":"u1","type":"message","role":"user","timestamp":1793000000001,"content":"go"}`,
		`{"id":"mu-r","parentId":"u1","type":"model-usage","timestamp":1793000000002,"providerData":{"agent":"cli","conversationRequestId":"req-3","messageId":"m3","stepSeq":1,"model":"glm-5.1","rawUsage":{"completion_thinking_tokens":40}}}`,
		`{"id":"mu-o","parentId":"u1","type":"model-usage","timestamp":1793000000003,"providerData":{"agent":"cli","conversationRequestId":"req-3","messageId":"m3","stepSeq":1,"model":"glm-5.1","rawUsage":{"completion_tokens":120}}}`,
	)
	res3, ok, err := parseCodeBuddyCBCFile(t.Context(), codebuddyCBCParseInput{path: splitStandalonePath, project: "p"})
	require.NoError(t, err)
	require.True(t, ok)
	require.Len(t, res3.Messages, 2)
	assert.True(t, res3.Messages[1].IsSystem)
	assert.Equal(t, 120, res3.Messages[1].OutputTokens)
	assert.JSONEq(t, `{"output_tokens":120,"reasoning_tokens":40}`, string(res3.Messages[1].TokenUsage))
}

func TestCodeBuddyProviderWatchRootsAndScopedDiscovery(t *testing.T) {
	home := t.TempDir()
	projA := filepath.Join(home, "projects", "proj-a")
	projB := filepath.Join(home, "projects", "proj-b")
	cbcA := filepath.Join(projA, "run-a.jsonl")
	cbcB := filepath.Join(projB, "run-b.jsonl")
	writeCodeBuddyJSONL(t, cbcA, `{"id":"u1","type":"message","role":"user","timestamp":1793000000001,"content":"a"}`)
	writeCodeBuddyJSONL(t, cbcB, `{"id":"u1","type":"message","role":"user","timestamp":1793000000002,"content":"b"}`)

	ws1 := filepath.Join(home, "history", "ws_1")
	ws2 := filepath.Join(home, "history", "ws_2")
	legacy1 := filepath.Join(ws1, "conv_1", "index.json")
	legacy2 := filepath.Join(ws2, "conv_2", "index.json")
	for _, idx := range []string{legacy1, legacy2} {
		require.NoError(t, os.MkdirAll(filepath.Join(filepath.Dir(idx), "messages"), 0o755))
		require.NoError(t, os.WriteFile(idx, []byte(`{"messages":[{"id":"m1"}]}`), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(idx), "messages", "m1.json"), []byte(`{"role":"user","message":{"content":[{"type":"text","text":"4x"}]}}`), 0o600))
	}

	p := newTestCodeBuddyProvider(t, []string{home}, "")
	require.Implements(t, (*WatchRootPlanner)(nil), p)
	require.Implements(t, (*ScopedStreamingDiscoverer)(nil), p)

	// ResolveWatchRoots combines 5.x and 4.x root metadata without scanning disk.
	var watchReads int
	watchCtx := withStreamingDirectoryReader(t.Context(), func(ctx context.Context, path string, yield func(os.DirEntry) error) error {
		watchReads++
		return os.ErrPermission
	})
	watchRoots, err := ResolveWatchRoots(watchCtx, p)
	require.NoError(t, err)
	assert.Zero(t, watchReads)
	var watchPaths []string
	for _, r := range watchRoots {
		watchPaths = append(watchPaths, r.Path)
	}
	assert.ElementsMatch(t, []string{filepath.Join(home, "projects"), home}, watchPaths)

	// Scoped discovery on one 4.x workspace never reads unrelated 4.x or 5.x siblings.
	legacyPlan, err := p.ResolveReconciliationScopes(t.Context(), ReconciliationScopeRequest{Roots: []string{ws1}})
	require.NoError(t, err)
	reads := map[string]int{}
	scopedCtx := withStreamingDirectoryReader(t.Context(), func(ctx context.Context, path string, yield func(os.DirEntry) error) error {
		reads[path]++
		return streamDirectoryEntriesDirect(ctx, path, yield)
	})
	var foundLegacy []string
	err = p.(ScopedStreamingDiscoverer).DiscoverScopesEach(scopedCtx, legacyPlan.Scopes, func(src SourceRef) error {
		foundLegacy = append(foundLegacy, src.DisplayPath)
		assert.Equal(t, home, src.Opaque.(JSONLSource).Root)
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, []string{legacy1}, foundLegacy)
	for dir := range reads {
		assert.True(t, reconciliationScopeWithinOrSame(dir, ws1), "read outside requested 4.x workspace: %s", dir)
	}

	// Scoped discovery on one 5.x project never reads unrelated 5.x projects or 4.x history.
	cbcPlan, err := p.ResolveReconciliationScopes(t.Context(), ReconciliationScopeRequest{Roots: []string{projA}})
	require.NoError(t, err)
	reads = map[string]int{}
	var foundCBC []string
	err = p.(ScopedStreamingDiscoverer).DiscoverScopesEach(scopedCtx, cbcPlan.Scopes, func(src SourceRef) error {
		foundCBC = append(foundCBC, src.DisplayPath)
		assert.Equal(t, filepath.Join(home, "projects"), src.Opaque.(claudeSource).Root)
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, []string{cbcA}, foundCBC)
	for dir := range reads {
		assert.True(t, reconciliationScopeWithinOrSame(dir, projA), "read outside requested 5.x project: %s", dir)
	}
}
