package qwen

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/usagefacts"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func parseQwenTestSession(
	tb testing.TB,
	path, project, machine string,
) (*parser.ParsedSession, []parser.ParsedMessage, error) {
	tb.Helper()
	return parseQwenSession(tb.Context(), path, project, machine)
}

func discoverQwenTestSessions(tb testing.TB, root string) []parser.DiscoveredFile {
	tb.Helper()
	provider, ok := newTestProvider(parser.AgentQwen, parser.ProviderConfig{Roots: []string{root}})
	require.True(tb, ok)
	sources, err := provider.Discover(tb.Context())
	require.NoError(tb, err)

	files := make([]parser.DiscoveredFile, 0, len(sources))
	for _, source := range sources {
		files = append(files, parser.DiscoveredFile{
			Path:    source.DisplayPath,
			Project: source.ProjectHint,
			Agent:   source.Provider,
		})
	}
	return files
}

func findQwenTestSourceFile(tb testing.TB, root, rawID string) string {
	tb.Helper()
	provider, ok := newTestProvider(parser.AgentQwen, parser.ProviderConfig{Roots: []string{root}})
	require.True(tb, ok)
	source, found, err := provider.FindSource(
		tb.Context(),
		parser.FindSourceRequest{RawSessionID: rawID},
	)
	require.NoError(tb, err)
	if !found {
		return ""
	}
	return source.DisplayPath
}

func TestParseQwenSessionSeparateThinkingTokens(t *testing.T) {
	content := `{"uuid":"a1","sessionId":"thinking","type":"assistant","message":{"role":"model","parts":[{"text":"Considering options","thought":true}]},"usageMetadata":{"promptTokenCount":100,"thoughtsTokenCount":20,"totalTokenCount":120}}`
	for _, tc := range []struct {
		name     string
		path     string
		messages int
		output   int
	}{
		{"candidates present", "../testdata/data-version-corpus/qwen/project/chats/session-thinking.jsonl", 2, 5100},
		{"candidates omitted", testkit.CreateFile(t, "qwen-session.jsonl", content), 1, 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sess, msgs, err := parseQwenTestSession(t, tc.path, "", "local")
			require.NoError(t, err)
			require.NotNil(t, sess)
			require.Len(t, msgs, tc.messages)
			reply := msgs[len(msgs)-1]
			assert.True(t, reply.HasOutputTokens)
			assert.Equal(t, tc.output, reply.OutputTokens)
			assert.Equal(t, tc.output, sess.TotalOutputTokens)
			require.Len(t, sess.UsageEvents, 1)
			assert.Equal(t, tc.output, sess.UsageEvents[0].OutputTokens)
		})
	}
}

func TestParseQwenSession(t *testing.T) {
	t.Parallel()

	content := `{"uuid":"u1","parentUuid":null,"sessionId":"adc026b4-c620-43e4-8cc4-295593889d18","timestamp":"2026-05-05T11:08:38.572Z","type":"user","cwd":"/Users/alice/code/sample-project","version":"0.15.6","message":{"role":"user","parts":[{"text":"Calculate .089 * 7.85788"}]}}
{"uuid":"u2","parentUuid":"u1","sessionId":"adc026b4-c620-43e4-8cc4-295593889d18","timestamp":"2026-05-05T11:08:46.390Z","type":"system","cwd":"/Users/alice/code/sample-project","version":"0.15.6","subtype":"ui_telemetry","systemPayload":{"uiEvent":{"event.name":"qwen-code.api_response","event.timestamp":"2026-05-05T11:08:46.382Z","response_id":"chatcmpl-41i0j1qr4opc2pwih6jjn","model":"cleanunicorn/qwen3-coder-30b-a3b-instruct","status_code":200,"duration_ms":7478,"input_token_count":18009,"output_token_count":47,"cached_content_token_count":12,"thoughts_token_count":36,"total_token_count":18056,"prompt_id":"adc026b4-c620-43e4-8cc4-295593889d18########0","auth_type":"openai"}}}
{"uuid":"u3","parentUuid":"u2","sessionId":"adc026b4-c620-43e4-8cc4-295593889d18","timestamp":"2026-05-05T11:08:46.529Z","type":"assistant","cwd":"/Users/alice/code/sample-project","version":"0.15.6","model":"cleanunicorn/qwen3-coder-30b-a3b-instruct","message":{"role":"model","parts":[{"text":"The user wants me to calculate 0.089 * 7.85788. This is a simple multiplication.\n\n0.089 * 7.85788 = 0.69935132","thought":true},{"text":"0.089 × 7.85788 = **0.69935132**"}]},"usageMetadata":{"promptTokenCount":18009,"candidatesTokenCount":47,"thoughtsTokenCount":36,"totalTokenCount":18056,"cachedContentTokenCount":12}}`

	path := testkit.CreateFile(t, "qwen-session.jsonl", content)

	sess, msgs, err := parseQwenTestSession(t, path, "", "local")
	require.NoError(t, err)
	require.NotNil(t, sess)
	require.Len(t, msgs, 2)

	assert.Equal(t, "qwen:adc026b4-c620-43e4-8cc4-295593889d18", sess.ID)
	assert.Equal(t, parser.AgentQwen, sess.Agent)
	assert.Equal(t, "sample_project", sess.Project)
	assert.Equal(t, "/Users/alice/code/sample-project", sess.Cwd)
	assert.Equal(t, "Calculate .089 * 7.85788", sess.FirstMessage)
	assert.Equal(t, 2, sess.MessageCount)
	assert.Equal(t, 1, sess.UserMessageCount)
	assert.True(t, sess.HasTotalOutputTokens)
	assert.Equal(t, 47, sess.TotalOutputTokens)
	assert.True(t, sess.HasPeakContextTokens)
	// promptTokenCount already includes cachedContentTokenCount in Qwen
	// usage; context tokens should equal the prompt count (not prompt
	// + cached, which would double-count the cached portion).
	assert.Equal(t, 18009, sess.PeakContextTokens)

	assert.Equal(t, parser.RoleUser, msgs[0].Role)
	assert.Equal(t, "Calculate .089 * 7.85788", msgs[0].Content)

	assert.Equal(t, parser.RoleAssistant, msgs[1].Role)
	assert.Equal(t, "0.089 × 7.85788 = **0.69935132**", msgs[1].Content)
	assert.True(t, msgs[1].HasThinking)
	assert.Contains(t, msgs[1].ThinkingText, "simple multiplication")
	assert.Equal(t, "cleanunicorn/qwen3-coder-30b-a3b-instruct", msgs[1].Model)
	assert.True(t, msgs[1].HasOutputTokens)
	assert.Equal(t, 47, msgs[1].OutputTokens)
	assert.True(t, msgs[1].HasContextTokens)
	assert.Equal(t, 18009, msgs[1].ContextTokens)
}

// TestParseQwenSession_CoalescesToolCallOnlyAssistants verifies that a
// run of assistant entries whose parts are only [thought, functionCall]
// (no user-facing text) is merged into the next text-bearing assistant
// entry, so MessageCount reflects user-visible turns rather than every
// tool-call iteration. Models the Session 9 pattern (`50510b6f`).
func TestParseQwenSession_CoalescesToolCallOnlyAssistants(t *testing.T) {
	t.Parallel()

	content := `{"uuid":"u1","sessionId":"sess-coalesce","timestamp":"2026-05-15T10:26:54.209Z","type":"user","cwd":"/work","message":{"role":"user","parts":[{"text":"Find the bug"}]}}
{"uuid":"u2","sessionId":"sess-coalesce","timestamp":"2026-05-15T10:26:55.000Z","type":"assistant","model":"qwen","message":{"role":"model","parts":[{"text":"Looking at the code first.","thought":true},{"functionCall":{"id":"c1","name":"read_file","args":{"path":"a.go"}}}]},"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":10,"cachedContentTokenCount":0}}
{"uuid":"u3","sessionId":"sess-coalesce","timestamp":"2026-05-15T10:26:56.000Z","type":"assistant","model":"other","message":{"role":"model","parts":[{"text":"Now searching.","thought":true},{"functionCall":{"id":"c2","name":"grep","args":{"q":"bug"}}}]},"usageMetadata":{"promptTokenCount":200,"candidatesTokenCount":20,"cachedContentTokenCount":50}}
{"uuid":"u4","sessionId":"sess-coalesce","timestamp":"2026-05-15T10:26:57.000Z","type":"assistant","model":"qwen","message":{"role":"model","parts":[{"text":"Putting it together.","thought":true},{"text":"The bug is on line 42."}]},"usageMetadata":{"promptTokenCount":300,"candidatesTokenCount":15,"cachedContentTokenCount":80}}`

	path := testkit.CreateFile(t, "coalesce.jsonl", content)

	sess, msgs, err := parseQwenTestSession(t, path, "", "local")
	require.NoError(t, err)
	require.Len(t, msgs, 2, "expected user + single coalesced assistant turn")
	require.Equal(t, 2, sess.MessageCount)
	require.Equal(t, 1, sess.UserMessageCount)

	assert.Equal(t, parser.RoleUser, msgs[0].Role)
	assert.Equal(t, "Find the bug", msgs[0].Content)

	a := msgs[1]
	assert.Equal(t, parser.RoleAssistant, a.Role)
	assert.Equal(t, "The bug is on line 42.", a.Content)
	assert.True(t, a.HasThinking)
	assert.Contains(t, a.ThinkingText, "Looking at the code first.")
	assert.Contains(t, a.ThinkingText, "Now searching.")
	assert.Contains(t, a.ThinkingText, "Putting it together.")

	// Output tokens sum across coalesced entries; context tokens take
	// the peak promptTokenCount (which already includes cached) so we
	// avoid double-counting the cached portion.
	assert.True(t, a.HasOutputTokens)
	assert.Equal(t, 45, a.OutputTokens, "10 + 20 + 15")
	assert.True(t, a.HasContextTokens)
	assert.Equal(t, 300, a.ContextTokens, "max(prompt) across coalesced entries")

	assert.Empty(t, a.TokenUsage)
	assert.Equal(t, []parser.ParsedUsageEvent{
		{MessageOrdinal: &a.Ordinal, Source: "qwen", Model: "qwen", OccurredAt: "2026-05-15T10:26:55Z", DedupKey: "u2", InputTokens: 100, OutputTokens: 10},
		{MessageOrdinal: &a.Ordinal, Source: "qwen", Model: "other", OccurredAt: "2026-05-15T10:26:56Z", DedupKey: "u3", InputTokens: 150, CacheReadInputTokens: 50, OutputTokens: 20},
		{MessageOrdinal: &a.Ordinal, Source: "qwen", Model: "qwen", OccurredAt: "2026-05-15T10:26:57Z", DedupKey: "u4", InputTokens: 220, CacheReadInputTokens: 80, OutputTokens: 15},
	}, sess.UsageEvents)

	// Tool calls from each iteration aggregate onto the coalesced turn.
	require.True(t, a.HasToolUse)
	require.Len(t, a.ToolCalls, 2)
	assert.Equal(t, "read_file", a.ToolCalls[0].ToolName)
	assert.Equal(t, "c1", a.ToolCalls[0].ToolUseID)
	assert.Equal(t, "grep", a.ToolCalls[1].ToolName)
	assert.Equal(t, "c2", a.ToolCalls[1].ToolUseID)

	// Session-level totals stay consistent with summed/maxed message values.
	assert.Equal(t, 45, sess.TotalOutputTokens)
	assert.Equal(t, 300, sess.PeakContextTokens)

	// Timestamp tracks the final (text-bearing) entry in the coalesced run.
	assert.Equal(t, "2026-05-15T10:26:57Z", a.Timestamp.UTC().Format("2006-01-02T15:04:05Z"))
}

// TestParseQwenSession_TrailingToolCallOnlyAssistants verifies that a
// trailing run of tool-call-only assistant entries (no text follow-up
// before EOF) is emitted as a single coalesced assistant message rather
// than dropped or counted N times.
func TestParseQwenSession_TrailingToolCallOnlyAssistants(t *testing.T) {
	t.Parallel()

	content := `{"uuid":"u1","sessionId":"sess-trail","timestamp":"2026-05-15T10:00:00.000Z","type":"user","cwd":"/work","message":{"role":"user","parts":[{"text":"Run tests"}]}}
{"uuid":"u2","sessionId":"sess-trail","timestamp":"2026-05-15T10:00:01.000Z","type":"assistant","model":"qwen","message":{"role":"model","parts":[{"text":"Starting test run.","thought":true},{"functionCall":{"id":"c1","name":"shell","args":{"cmd":"go test"}}}]},"usageMetadata":{"promptTokenCount":50,"candidatesTokenCount":5,"cachedContentTokenCount":0}}
{"uuid":"u3","sessionId":"sess-trail","timestamp":"2026-05-15T10:00:02.000Z","type":"assistant","model":"qwen","message":{"role":"model","parts":[{"text":"Re-running with verbose.","thought":true},{"functionCall":{"id":"c2","name":"shell","args":{"cmd":"go test -v"}}}]},"usageMetadata":{"promptTokenCount":80,"candidatesTokenCount":7,"cachedContentTokenCount":10}}`

	path := testkit.CreateFile(t, "trail.jsonl", content)

	sess, msgs, err := parseQwenTestSession(t, path, "", "local")
	require.NoError(t, err)
	require.Len(t, msgs, 2, "trailing tool-call run should coalesce into one assistant message")
	require.Equal(t, 2, sess.MessageCount)
	require.Equal(t, 1, sess.UserMessageCount)

	a := msgs[1]
	assert.Equal(t, parser.RoleAssistant, a.Role)
	assert.Empty(t, a.Content, "no text-bearing entry means content is empty")
	assert.True(t, a.HasThinking)
	assert.Contains(t, a.ThinkingText, "Starting test run.")
	assert.Contains(t, a.ThinkingText, "Re-running with verbose.")
	assert.Equal(t, 12, a.OutputTokens, "5 + 7")
	assert.Equal(t, 80, a.ContextTokens, "max(prompt) across coalesced entries")
	require.True(t, a.HasToolUse)
	require.Len(t, a.ToolCalls, 2)
	assert.Equal(t, "shell", a.ToolCalls[0].ToolName)
	assert.Equal(t, "c1", a.ToolCalls[0].ToolUseID)
	assert.Equal(t, "shell", a.ToolCalls[1].ToolName)
	assert.Equal(t, "c2", a.ToolCalls[1].ToolUseID)
}

func TestQwenExtractToolResults_Error(t *testing.T) {
	t.Parallel()

	parts := gjson.Parse(`[{"functionResponse":{"id":"c1","response":{"error":"permission denied"}}}]`)
	results := qwenExtractToolResults(parts)
	require.Len(t, results, 1)
	assert.Equal(t, "permission denied", parser.DecodeContent(results[0].ContentRaw))
	assert.Equal(t, len("permission denied"), results[0].ContentLength)
}

func TestParseQwenSession_ToolUseRoundTrip(t *testing.T) {
	t.Parallel()

	fixture, err := os.ReadFile("../testdata/data-version-corpus/qwen/project/chats/session-tools.jsonl")
	require.NoError(t, err)
	for _, recordType := range []string{"tool_result", "user"} {
		t.Run(recordType, func(t *testing.T) {
			t.Parallel()

			content := strings.Replace(string(fixture), `"type":"tool_result"`, `"type":"`+recordType+`"`, 1)
			path := testkit.CreateFile(t, "tools.jsonl", content)
			sess, msgs, err := parseQwenTestSession(t, path, "project", "local")
			require.NoError(t, err)
			require.NotNil(t, sess)
			assert.Equal(t, "qwen:sess-tools", sess.ID)
			assert.Equal(t, path, sess.File.Path)
			require.Len(t, msgs, 2,
				"tool result should fold into the assistant turn")
			assert.Equal(t, 1, sess.UserMessageCount,
				"only the typed user prompt counts as a user message")

			a := msgs[1]
			assert.Equal(t, parser.RoleAssistant, a.Role)
			assert.Equal(t, "That's the file.", a.Content)
			require.True(t, a.HasToolUse)
			require.Len(t, a.ToolCalls, 2)
			assert.Equal(t, "read_file", a.ToolCalls[0].ToolName)
			assert.Equal(t, "c1", a.ToolCalls[0].ToolUseID)
			assert.Equal(t, "skill", a.ToolCalls[1].ToolName)
			assert.Equal(t, "c2", a.ToolCalls[1].ToolUseID)
			assert.Equal(t, "review", a.ToolCalls[1].SkillName)
			require.Len(t, a.ToolResults, 1)
			tr := a.ToolResults[0]
			assert.Equal(t, "c1", tr.ToolUseID)
			// The paired tool result must decode to the underlying output text,
			// not be left empty by mismatched object-shape handling.
			assert.Equal(t, "package main\n", parser.DecodeContent(tr.ContentRaw))
			assert.Equal(t, len("package main\n"), tr.ContentLength)
			assert.Equal(t, 150, a.ContextTokens)
			assert.Empty(t, a.TokenUsage)
		})
	}
}

// TestParseQwenSession_TextWithFunctionCallCoalesces verifies that an
// assistant entry carrying both user-facing text and a functionCall is
// kept open until its matching functionResponse and closing text arrive,
// rather than flushing immediately and orphaning the tool result onto a
// phantom empty assistant message. Intermediate text from the same turn
// should also be preserved.
func TestParseQwenSession_TextWithFunctionCallCoalesces(t *testing.T) {
	t.Parallel()

	content := `{"uuid":"u1","sessionId":"sess-interleaved","timestamp":"2026-05-15T10:00:00.000Z","type":"user","cwd":"/work","message":{"role":"user","parts":[{"text":"Read a.go"}]}}
{"uuid":"u2","sessionId":"sess-interleaved","timestamp":"2026-05-15T10:00:01.000Z","type":"assistant","model":"qwen","message":{"role":"model","parts":[{"text":"Looking at the file."},{"functionCall":{"id":"c1","name":"read_file","args":{"path":"a.go"}}}]},"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":5,"cachedContentTokenCount":0}}
{"uuid":"u3","sessionId":"sess-interleaved","timestamp":"2026-05-15T10:00:02.000Z","type":"user","cwd":"/work","message":{"role":"user","parts":[{"functionResponse":{"id":"c1","name":"read_file","response":{"output":"package main\n"}}}]}}
{"uuid":"u4","sessionId":"sess-interleaved","timestamp":"2026-05-15T10:00:03.000Z","type":"assistant","model":"qwen","message":{"role":"model","parts":[{"text":"Done."}]},"usageMetadata":{"promptTokenCount":150,"candidatesTokenCount":7,"cachedContentTokenCount":20}}`

	path := testkit.CreateFile(t, "interleaved.jsonl", content)

	sess, msgs, err := parseQwenTestSession(t, path, "", "local")
	require.NoError(t, err)
	require.Len(t, msgs, 2,
		"interleaved text+functionCall must not inflate MessageCount")
	require.Equal(t, 2, sess.MessageCount)
	require.Equal(t, 1, sess.UserMessageCount)

	a := msgs[1]
	require.Equal(t, parser.RoleAssistant, a.Role)
	require.True(t, a.HasToolUse)
	require.Len(t, a.ToolCalls, 1)
	assert.Equal(t, "c1", a.ToolCalls[0].ToolUseID)
	require.Len(t, a.ToolResults, 1,
		"tool result must be paired with the same assistant turn")
	assert.Equal(t, "c1", a.ToolResults[0].ToolUseID)
	// Both the intermediate "Looking at the file." lead-in and the
	// closing "Done." text belong to the same logical turn.
	assert.Contains(t, a.Content, "Looking at the file.")
	assert.Contains(t, a.Content, "Done.")
}

// TestParseQwenSession_AbortedNoAssistantResponse models the
// `fa8d5d8e` / `96282bca` pattern — user typed something, the session
// ended before any assistant entry was written. Should produce exactly
// one user message and no assistant inflation.
func TestParseQwenSession_AbortedNoAssistantResponse(t *testing.T) {
	t.Parallel()

	content := `{"uuid":"u1","sessionId":"sess-abort","timestamp":"2026-05-15T10:00:00.000Z","type":"user","cwd":"/work","message":{"role":"user","parts":[{"text":"Hello"}]}}
{"uuid":"u2","sessionId":"sess-abort","timestamp":"2026-05-15T10:00:01.000Z","type":"system","cwd":"/work","subtype":"ui_telemetry","systemPayload":{}}
{"uuid":"u3","sessionId":"sess-abort","timestamp":"2026-05-15T10:00:02.000Z","type":"system","cwd":"/work","subtype":"ui_telemetry","systemPayload":{}}`

	path := testkit.CreateFile(t, "abort.jsonl", content)

	sess, msgs, err := parseQwenTestSession(t, path, "", "local")
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	assert.Equal(t, 1, sess.MessageCount)
	assert.Equal(t, 1, sess.UserMessageCount)
	assert.Equal(t, parser.RoleUser, msgs[0].Role)
	assert.Equal(t, "Hello", msgs[0].Content)
	assert.False(t, sess.HasTotalOutputTokens, "no assistant entries -> no output tokens")
}

// TestParseQwenSession_ShortClean models the Session 10 pattern
// (`80a3069a`) — one user prompt and one text-bearing assistant
// response. The baseline "clean" short session that should not change
// shape under the new coalescing logic.
func TestParseQwenSession_ShortClean(t *testing.T) {
	t.Parallel()

	content := `{"uuid":"u1","sessionId":"sess-short","timestamp":"2026-05-15T10:25:42.212Z","type":"user","cwd":"/work","message":{"role":"user","parts":[{"text":"."}]}}
{"uuid":"u2","sessionId":"sess-short","timestamp":"2026-05-15T10:25:53.402Z","type":"assistant","model":"qwen","message":{"role":"model","parts":[{"text":"Ready when you are."}]},"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"cachedContentTokenCount":0}}`

	path := testkit.CreateFile(t, "short.jsonl", content)

	sess, msgs, err := parseQwenTestSession(t, path, "", "local")
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	assert.Equal(t, 2, sess.MessageCount)
	assert.Equal(t, 1, sess.UserMessageCount)
	assert.Equal(t, "Ready when you are.", msgs[1].Content)
	assert.False(t, msgs[1].HasThinking)
}

func TestQwenProviderDiscoverSessions(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	projectDir := filepath.Join(root, "-Users-alice--qwen")
	chatsDir := filepath.Join(projectDir, "chats")
	require.NoError(t, os.MkdirAll(chatsDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(chatsDir, "a.jsonl"), []byte("{}\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(chatsDir, "b.jsonl"), []byte("{}\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(chatsDir, "notes.txt"), []byte("ignore"), 0o644))

	files := discoverQwenTestSessions(t, root)
	require.Len(t, files, 2)
	assert.Equal(t, parser.AgentQwen, files[0].Agent)
	assert.Equal(t, "qwen", files[0].Project)
	assert.Equal(t, parser.AgentQwen, files[1].Agent)
	assert.Equal(t, "qwen", files[1].Project)
}

func TestQwenProviderFindSourceFile(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	projectDir := filepath.Join(root, "-Users-alice-code-sample-project")
	chatsDir := filepath.Join(projectDir, "chats")
	require.NoError(t, os.MkdirAll(chatsDir, 0o755))

	sessionID := "adc026b4-c620-43e4-8cc4-295593889d18"
	want := filepath.Join(chatsDir, sessionID+".jsonl")
	require.NoError(t, os.WriteFile(want, []byte("{}\n"), 0o644))

	assert.Equal(t, want, findQwenTestSourceFile(t, root, sessionID))
	assert.Empty(t, findQwenTestSourceFile(t, root, "not-a-session-id"))
	assert.Empty(t, findQwenTestSourceFile(t, root, "b0a4eadd-cb99-4165-94d9-64cad5a66d99"))
	assert.Empty(t, findQwenTestSourceFile(t, "", sessionID))
}

func TestParseQwenSession_CustomTitle(t *testing.T) {
	t.Parallel()

	title := func(name, source string) string {
		payload := `"customTitle":"` + name + `"`
		if source != "" {
			payload += `,"titleSource":"` + source + `"`
		}
		return `{"uuid":"t","sessionId":"sess-title","type":"system","subtype":"custom_title","systemPayload":{` + payload + `}}`
	}
	tests := []struct {
		name   string
		titles []string
		want   string
	}{
		{name: "manual rename", titles: []string{title(" Renamed ", "manual")}, want: "Renamed"},
		{name: "legacy record without source", titles: []string{title("Legacy", "")}, want: "Legacy"},
		{name: "auto title", titles: []string{title("Generated", "auto")}, want: "Generated"},
		{name: "last rename wins", titles: []string{title("Old", "manual"), title("New", "manual")}, want: "New"},
		{name: "rename beats later auto title", titles: []string{title("Renamed", "manual"), title("Generated", "auto")}, want: "Renamed"},
		{name: "rename beats earlier auto title", titles: []string{title("Generated", "auto"), title("Renamed", "manual")}, want: "Renamed"},
		{name: "other system record", titles: []string{`{"type":"system","subtype":"ui_telemetry","systemPayload":{"customTitle":"Decoy"}}`}, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			user := `{"uuid":"u1","sessionId":"sess-title","timestamp":"2026-05-15T10:25:42.212Z","type":"user","cwd":"/work","message":{"role":"user","parts":[{"text":"First question"}]}}`
			content := strings.Join(append([]string{user}, tt.titles...), "\n")
			path := testkit.CreateFile(t, "title.jsonl", content)

			sess, _, err := parseQwenTestSession(t, path, "", "local")
			require.NoError(t, err)
			assert.Equal(t, tt.want, sess.SessionName)
			assert.Equal(t, "First question", sess.FirstMessage)
		})
	}
}

func TestQwenStandaloneToolResult(t *testing.T) {
	prompt := `{"sessionId":"result","type":"user","message":{"role":"user","parts":[{"text":"Read the file"}]}}`
	reply := `{"sessionId":"result","type":"assistant","message":{"role":"model","parts":[{"text":"Reading it."}]}}`
	result := `{"sessionId":"result","type":"tool_result","message":{"parts":[{"functionResponse":{"id":"call","name":"read","response":{"output":"done"}}}]}}`
	path := testkit.CreateFile(t, "result.jsonl", strings.Join([]string{prompt, reply, result}, "\n"))
	_, msgs, err := parseQwenTestSession(t, path, "project", "local")
	require.NoError(t, err)
	require.Len(t, msgs, 3)
	require.Len(t, msgs[2].ToolResults, 1)
	assert.False(t, msgs[2].IsSystem)
}

func TestQwenMainChatSkipsUsageOnly(t *testing.T) {
	prompt := `{"sessionId":"result","type":"user","message":{"role":"user","parts":[{"text":"Read the file"}]}}`
	usage := `{"sessionId":"result","type":"assistant","message":{"role":"model","parts":[]},"usageMetadata":{"promptTokenCount":50,"candidatesTokenCount":12}}`
	path := testkit.CreateFile(t, "usage.jsonl", prompt+"\n"+usage+"\n"+prompt)
	_, msgs, err := parseQwenTestSession(t, path, "project", "local")
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	assert.Equal(t, parser.RoleUser, msgs[1].Role)
}

func TestQwenRewind(t *testing.T) {
	data, err := os.ReadFile("../testdata/data-version-corpus/qwen/project/chats/session-rewind.jsonl")
	require.NoError(t, err)
	for _, tc := range []struct {
		parent  string
		count   int
		preview string
	}{
		{`"first"`, 2, "kept"}, {`null`, 1, "replacement"},
	} {
		t.Run(tc.parent, func(t *testing.T) {
			content := strings.Replace(string(data), `"parentUuid":"first"`, `"parentUuid":`+tc.parent, 1)
			content += "\n" + `{"type":"system","subtype":"rewind","parentUuid":"second"}`
			sess, msgs, err := parseQwenTestSession(t, testkit.CreateFile(t, "session.jsonl", content), "project", "local")
			require.NoError(t, err)
			require.Len(t, msgs, 4)
			assert.Equal(t, tc.count, sess.UserMessageCount)
			assert.Equal(t, tc.preview, sess.FirstMessage)
			assert.Equal(t, 12, sess.TotalOutputTokens)

			assert.Equal(t, "withdrawn", msgs[1].Content)
			assert.True(t, msgs[2].IsSystem)
			assert.Len(t, msgs[2].ToolCalls, 1)
			assert.True(t, msgs[2].HasToolUse)
		})
	}

	_, msgs, err := parseQwenTestSession(t, "../testdata/qwen-rewind-tool.jsonl", "project", "local")
	require.NoError(t, err)
	require.Len(t, msgs, 3)
	assert.Equal(t, parser.SourceSubtypeWithdrawn, msgs[1].SourceSubtype)
	assert.Equal(t, "replacement", msgs[2].Content)

	content := `{"sessionId":"rewind","uuid":"first","type":"user","message":{"role":"user","parts":[{"text":"kept"}]}}
{"uuid":"call","type":"assistant","message":{"role":"model","parts":[{"functionCall":{"id":"call","name":"read_file","args":{}}}]}}
{"uuid":"prompt","type":"user","message":{"role":"user","parts":[{"inlineData":{"mimeType":"image/png","data":"AA=="}}]}}
{"uuid":"reply","type":"assistant","message":{"role":"model","parts":[{"text":"withdrawn"}]}}
{"type":"system","subtype":"rewind","parentUuid":"call"}`
	sess, msgs, err := parseQwenTestSession(t, testkit.CreateFile(t, "session.jsonl", content), "project", "local")
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(msgs), 3)
	assert.Equal(t, 1, sess.UserMessageCount)
	assert.Len(t, msgs[1].ToolCalls, 1)
	assert.False(t, msgs[1].IsSystem)
	assert.True(t, msgs[len(msgs)-1].IsSystem)
}

func TestQwenImagePrompt(t *testing.T) {
	s, msgs, err := parseQwenTestSession(t, "../testdata/data-version-corpus/qwen/project/chats/session-images.jsonl", "project", "local")
	require.NoError(t, err)
	require.NotNil(t, s)
	require.NotEmpty(t, msgs)
	assert.Equal(t, "[image]", msgs[0].Content)
	assert.Equal(t, 1, s.UserMessageCount)
	assert.Equal(t, "[image]", s.FirstMessage)
}

func TestQwenImageWithFileReference(t *testing.T) {
	path := testkit.CreateFile(t, "session.jsonl", `{"type":"system","subtype":"at_command","systemPayload":{"status":"success"}}
{"type":"user","message":{"role":"user","parts":[{"text":"review @notes.txt"},{"text":"file contents"},{"inlineData":{"mimeType":"image/png","data":"AQ=="}}]}}`)
	_, msgs, err := parseQwenTestSession(t, path, "project", "local")
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	assert.Equal(t, "review @notes.txt", msgs[0].Content)
	assert.Equal(t, parser.RoleTool, msgs[1].Role)
	assert.Equal(t, "file contents\n[image]", msgs[1].Content)
}

func TestQwenSkillName(t *testing.T) {
	t.Parallel()
	calls := qwenExtractToolCalls(gjson.Parse(`[{"functionCall":{"name":"skill","args":{"skill":"review"}}}]`))
	require.Len(t, calls, 1)
	assert.Equal(t, "review", calls[0].SkillName)
}

func TestParseQwenSessionCountsRequestsWithoutReply(t *testing.T) {
	t.Parallel()
	telemetry := func(uuid, promptID, extra string, input, output int) string {
		return fmt.Sprintf(`{"uuid":%q,"sessionId":"s","type":"system","subtype":"ui_telemetry","timestamp":"2026-12-01T10:00:05Z","systemPayload":{"uiEvent":{"event.name":"qwen-code.api_response","model":"qwen3-coder","prompt_id":%q,"input_token_count":%d,"output_token_count":%d,"cached_content_token_count":1000,"thoughts_token_count":0,"total_token_count":%d%s}}}`,
			uuid, promptID, input, output, input+output, extra)
	}
	path := filepath.Join(t.TempDir(), "s.jsonl")
	require.NoError(t, os.WriteFile(path, []byte(strings.Join([]string{
		`{"uuid":"u1","sessionId":"s","type":"user","timestamp":"2026-12-01T10:00:00Z","message":{"role":"user","parts":[{"text":"hi"}]}}`,
		`{"uuid":"a1","sessionId":"s","type":"assistant","timestamp":"2026-12-01T10:00:01Z","model":"qwen3-coder","message":{"role":"model","parts":[{"text":"hello"}]},"usageMetadata":{"promptTokenCount":105000,"candidatesTokenCount":1100,"cachedContentTokenCount":1000,"totalTokenCount":106100}}`,
		telemetry("reply", "s########1", "", 105000, 1100),
		telemetry("subagent", "s########1#agent", `,"subagent_name":"explore"`, 700, 7),
		telemetry("manual", "compress-1", "", 100000, 8000),
		telemetry("automatic", "s########1", `,"timing_excluded":true`, 50000, 400),
		telemetry("permission", "side-query:permission_classifier_main", `,"permission_classifier":true`, 2000, 30),
	}, "\n")), 0o644))

	sess, msgs, err := parseQwenTestSession(t, path, "p", "local")
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	assert.Equal(t, 1100+8000+400+30, sess.TotalOutputTokens)
	assert.Equal(t, 105000, sess.PeakContextTokens)

	input := map[string]int{}
	for _, event := range sess.UsageEvents {
		input[event.DedupKey] = event.InputTokens + event.CacheReadInputTokens
		assert.Equal(t, 1000, event.CacheReadInputTokens)
		assert.Equal(t, "qwen3-coder", event.Model)
		assert.NotEmpty(t, event.OccurredAt)
		assert.True(t, event.MessageOrdinal != nil || usagefacts.SourceIsRequestScoped(event.Source), "prices for long prompts apply")
	}
	assert.Equal(t, map[string]int{"a1": 105000, "manual": 100000, "automatic": 50000, "permission": 2000}, input)
}
