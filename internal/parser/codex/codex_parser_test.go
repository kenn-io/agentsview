package codex

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"image/color"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func runCodexParserTest(t *testing.T, fileName, content string, includeExec bool) (*parser.ParsedSession, []parser.ParsedMessage) {
	t.Helper()
	if fileName == "" {
		fileName = "test.jsonl"
	}
	path := testkit.CreateFile(t, fileName, content)
	sess, msgs, err := parseCodexTestSession(t, path, "local", includeExec)
	require.NoError(t, err)
	return sess, msgs
}

// newCodexTestProvider builds a concrete codexProvider so package tests can
// exercise the folded parse, discovery, and source-lookup behavior directly
// through provider methods now that the package-level ParseCodexSession,
// ParseCodexSessionFrom, DiscoverCodexSessions, and FindCodexSourceFile free
// functions are gone.
func newCodexTestProvider(t *testing.T, roots ...string) *codexProvider {
	t.Helper()
	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{
		Roots:   roots,
		Machine: "local",
	})
	require.True(t, ok)
	cp, ok := provider.(*codexProvider)
	require.True(t, ok)
	return cp
}

// parseCodexTestSession parses a Codex session through the provider-owned
// parseSession method, replacing the removed package-level ParseCodexSession.
func parseCodexTestSession(
	t *testing.T, path, machine string, includeExec bool,
) (*parser.ParsedSession, []parser.ParsedMessage, error) {
	t.Helper()
	return newCodexTestProvider(t, filepath.Dir(path)).parseSession(
		path, machine, includeExec,
	)
}

// parseCodexTestSessionFrom parses appended Codex lines through the
// provider-owned parseSessionFrom method, replacing the removed package-level
// ParseCodexSessionFrom.
func parseCodexTestSessionFrom(
	t *testing.T, path string, offset int64, startOrdinal int, includeExec bool,
) ([]parser.ParsedMessage, time.Time, int64, error) {
	t.Helper()
	return newCodexTestProvider(t).parseSessionFrom(t.Context(), path, offset, startOrdinal, includeExec)
}

// discoverCodexTestSessions discovers Codex session paths under root through
// the provider source set, returning the legacy DiscoveredFile shape the tests
// assert against, replacing the removed DiscoverCodexSessions.
func discoverCodexTestSessions(t *testing.T, root string) []parser.DiscoveredFile {
	t.Helper()
	provider := newCodexTestProvider(t, root)
	paths := provider.sources.discoverSessionPaths(root)
	if len(paths) == 0 {
		return nil
	}
	files := make([]parser.DiscoveredFile, 0, len(paths))
	for _, path := range paths {
		files = append(files, parser.DiscoveredFile{
			Path:  path,
			Agent: parser.AgentCodex,
		})
	}
	return files
}

// findCodexTestSourceFile resolves a Codex session UUID to a transcript path
// through the provider source set, replacing the removed FindCodexSourceFile.
func findCodexTestSourceFile(t *testing.T, root, sessionID string) string {
	t.Helper()
	return newCodexTestProvider(t, root).sources.findSourceFile(root, sessionID)
}

func assertToolResultEvents(
	t *testing.T,
	got []parser.ParsedToolResultEvent,
	want []parser.ParsedToolResultEvent,
) {
	t.Helper()

	require.Len(t, got, len(want))
	for i := range want {
		assert.Equal(t, want[i].ToolUseID, got[i].ToolUseID, "event %d tool_use_id", i)
		assert.Equal(t, want[i].AgentID, got[i].AgentID, "event %d agent_id", i)
		assert.Equal(t, want[i].SubagentSessionID, got[i].SubagentSessionID, "event %d subagent_session_id", i)
		assert.Equal(t, want[i].Source, got[i].Source, "event %d source", i)
		assert.Equal(t, want[i].Status, got[i].Status, "event %d status", i)
		assert.Equal(t, want[i].Content, got[i].Content, "event %d content", i)
	}
}

func TestParseCodexSession_Basic(t *testing.T) {
	t.Parallel()
	content := testkit.Load(t, "codex/standard_session.jsonl")
	sess, msgs := runCodexParserTest(t, "test.jsonl", content, false)

	require.NotNil(t, sess)
	assert.Equal(t, "codex:abc-123", sess.ID)
	assert.Equal(t, "/Users/alice/code/my-api", sess.Cwd)
	assert.Len(t, msgs, 2)
	parsertest.AssertSessionMeta(t, sess, "codex:abc-123", "my_api", parser.AgentCodex)
}

func TestParseCodexSession_GitBranchFromSessionMeta(t *testing.T) {
	t.Parallel()
	content := `{"payload":{"cwd":"/Users/alice/code/my-api","git":{"branch":"feat/123-rate-limit","commit_hash":"1188b85c","repository_url":"git@github.com:alice/my-api.git"},"id":"abc-123","originator":"user"},"timestamp":"2024-01-01T10:00:00Z","type":"session_meta"}
{"payload":{"content":[{"text":"Add rate limiting","type":"input_text"}],"role":"user"},"timestamp":"2024-01-01T10:00:01Z","type":"response_item"}
`
	sess, _ := runCodexParserTest(t, "test.jsonl", content, false)

	require.NotNil(t, sess)
	assert.Equal(t, "feat/123-rate-limit", sess.GitBranch)
}

func TestParseCodexSession_GitBranchFollowsLatestCwd(t *testing.T) {
	t.Parallel()
	content := `{"payload":{"cwd":"/Users/alice/code/my-api","git":{"branch":"feat/123-rate-limit"},"id":"abc-123","originator":"user"},"timestamp":"2024-01-01T10:00:00Z","type":"session_meta"}
{"payload":{"content":[{"text":"Add rate limiting","type":"input_text"}],"role":"user"},"timestamp":"2024-01-01T10:00:01Z","type":"response_item"}
{"payload":{"cwd":"/Users/alice/scratch","id":"abc-123","originator":"user"},"timestamp":"2024-01-01T11:00:00Z","type":"session_meta"}
`
	sess, _ := runCodexParserTest(t, "test.jsonl", content, false)

	require.NotNil(t, sess)
	assert.Equal(t, "/Users/alice/scratch", sess.Cwd)
	assert.Empty(t, sess.GitBranch)
}

func TestParseCodexSession_RecordedRepository(t *testing.T) {
	for _, tc := range []struct {
		name, remote, nextMeta, want string
	}{
		{name: "https", remote: "https://example.com/team/api.git", want: "https://example.com/team/api.git"},
		{name: "ssh", remote: "git@example.com:team/api.git", want: "example.com:team/api.git"},
		{name: "credentials removed", remote: "https://user:secret@example.com/team/api.git?token=secret#fragment", want: "https://example.com/team/api.git"},
		{name: "local remote", remote: "/work/other"},
		{name: "later meta omits git", remote: "https://example.com/team/api.git", nextMeta: `{"type":"session_meta","payload":{"id":"recorded-repository","cwd":"/work/scratch"}}`, want: "https://example.com/team/api.git"},
		{name: "later git omits url", remote: "https://example.com/team/api.git", nextMeta: `{"type":"session_meta","payload":{"id":"recorded-repository","cwd":"/work/scratch","git":{"branch":"main"}}}`},
		{name: "later git replaces url", remote: "https://example.com/team/api.git", nextMeta: `{"type":"session_meta","payload":{"id":"recorded-repository","cwd":"/work/api","git":{"repository_url":"https://example.com/team/web.git"}}}`, want: "https://example.com/team/web.git"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			content := fmt.Sprintf(`{"type":"session_meta","payload":{"id":"recorded-repository","cwd":"/work/api","git":{"repository_url":%q}}}`+"\n", tc.remote) +
				`{"type":"response_item","timestamp":"2026-10-08T12:00:01Z","payload":{"role":"user","content":[{"type":"input_text","text":"add rate limiting"}]}}` + "\n" + tc.nextMeta + "\n"
			sess, _ := runCodexParserTest(t, "test.jsonl", content, false)
			require.NotNil(t, sess)
			assert.Equal(t, tc.want, sess.GitRemote)
		})
	}
}

func TestParseCodexSession_GuardianReviewIssue1644(t *testing.T) {
	t.Parallel()
	content := testkit.Load(t, "codex/guardian_review_session.jsonl")
	sess, msgs := runCodexParserTest(t, "guardian_review_session.jsonl", content, false)

	require.NotNil(t, sess)
	assert.Equal(t, "codex:01a00000-0000-7000-8000-000000000002", sess.ID)
	assert.Equal(t, "codex:01a00000-0000-7000-8000-000000000001", sess.ParentSessionID)
	assert.Equal(t, parser.RelSubagent, sess.RelationshipType)
	require.Len(t, msgs, 2)
	assert.Equal(t, "review the retry change for safety", msgs[0].Content)
	assert.Equal(t, "No blocking issues found in the retry change.", msgs[1].Content)
}

func TestParseCodexSession_TracksMalformedMiddleRecord(t *testing.T) {
	t.Parallel()
	content := testkit.Load(t, "codex/standard_session.jsonl")
	lineEnd := strings.IndexByte(content, '\n')
	require.Positive(t, lineEnd)
	content = content[:lineEnd+1] + `{"type":"event_msg"` + "\n" +
		content[lineEnd+1:]

	sess, msgs := runCodexParserTest(t, "test.jsonl", content, false)

	require.NotNil(t, sess)
	assert.Equal(t, 1, sess.MalformedLines)
	assert.Len(t, msgs, 2)
}

func TestParseCodexSession_SubagentLineage(t *testing.T) {
	const (
		childID  = "01900000-0000-7000-8000-000000000002"
		parentID = "01900000-0000-7000-8000-000000000001"
	)

	tests := []struct {
		name             string
		meta             string
		wantParent       string
		wantRelationship parser.RelationshipType
	}{
		{
			name: "current nested source",
			meta: fmt.Sprintf(
				`{"timestamp":%q,"type":"session_meta","payload":{"id":%q,"cwd":"/tmp","parent_thread_id":"wrong-parent","source":{"subagent":{"thread_spawn":{"parent_thread_id":%q,"depth":1}}}}}`,
				testkit.TimeEarly, childID, parentID,
			),
			wantParent:       "codex:" + parentID,
			wantRelationship: parser.RelSubagent,
		},
		{
			name: "legacy top-level fields",
			meta: fmt.Sprintf(
				`{"timestamp":%q,"type":"session_meta","payload":{"id":%q,"cwd":"/tmp","thread_source":"subagent","parent_thread_id":%q}}`,
				testkit.TimeEarly, childID, parentID,
			),
			wantParent:       "codex:" + parentID,
			wantRelationship: parser.RelSubagent,
		},
		{
			name: "guardian other source",
			meta: testjsonl.CodexSubagentSessionMetaVariantJSON(
				"guardian_review", map[string]any{"other": "guardian"},
				childID, parentID, "/tmp", "user", testkit.TimeEarly,
			),
			wantParent:       "codex:" + parentID,
			wantRelationship: parser.RelSubagent,
		},
		{
			name: "review source unit",
			meta: testjsonl.CodexSubagentSessionMetaVariantJSON(
				"guardian_review", "review", childID, parentID,
				"/tmp", "user", testkit.TimeEarly,
			),
			wantParent:       "codex:" + parentID,
			wantRelationship: parser.RelSubagent,
		},
		{
			name: "compact source unit",
			meta: testjsonl.CodexSubagentSessionMetaVariantJSON(
				"guardian_review", "compact", childID, parentID,
				"/tmp", "user", testkit.TimeEarly,
			),
			wantParent:       "codex:" + parentID,
			wantRelationship: parser.RelSubagent,
		},
		{
			name: "memory consolidation source unit",
			meta: testjsonl.CodexSubagentSessionMetaVariantJSON(
				"guardian_review", "memory_consolidation", childID, parentID,
				"/tmp", "user", testkit.TimeEarly,
			),
			wantParent:       "codex:" + parentID,
			wantRelationship: parser.RelSubagent,
		},
		{
			name: "future source label",
			meta: testjsonl.CodexSubagentSessionMetaVariantJSON(
				"future_label", map[string]any{"future": "variant"},
				childID, parentID, "/tmp", "user", testkit.TimeEarly,
			),
			wantParent:       "codex:" + parentID,
			wantRelationship: parser.RelSubagent,
		},
		{
			name: "subagent source without parent",
			meta: fmt.Sprintf(
				`{"timestamp":%q,"type":"session_meta","payload":{"id":%q,"cwd":"/tmp","parent_thread_id":"","session_id":"root-session","source":{"subagent":{"other":"guardian"}},"thread_source":"guardian_review"}}`,
				testkit.TimeEarly, childID,
			),
			wantRelationship: parser.RelNone,
		},
		{
			name: "non subagent source with parent",
			meta: fmt.Sprintf(
				`{"timestamp":%q,"type":"session_meta","payload":{"id":%q,"cwd":"/tmp","parent_thread_id":%q,"session_id":"root-session","source":"vscode","thread_source":"user"}}`,
				testkit.TimeEarly, childID, parentID,
			),
			wantRelationship: parser.RelNone,
		},
		{
			name:             "root session",
			meta:             testjsonl.CodexSessionMetaJSON(childID, "/tmp", "user", testkit.TimeEarly),
			wantRelationship: parser.RelNone,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sess, _ := runCodexParserTest(t, "test.jsonl", tt.meta, false)

			require.NotNil(t, sess)
			assert.Equal(t, tt.wantParent, sess.ParentSessionID)
			assert.Equal(t, tt.wantRelationship, sess.RelationshipType)
		})
	}
}

func TestParseCodexSession_SubagentActivityLinksSpawn(t *testing.T) {
	t.Parallel()
	const childID = "01900000-0000-7000-8000-000000000002"
	activity := testjsonl.CodexSubagentActivityJSON(
		"started", "call_spawn", childID,
		"/root/identity_lifecycle", testkit.TimeLate,
	)
	content := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON("parent", "/tmp", "user", testkit.TimeEarly),
		testjsonl.CodexMsgJSON("user", "delegate the task", testkit.TimeEarlyS1),
		testjsonl.CodexFunctionCallWithCallIDJSON(
			"spawn_agent", "call_spawn",
			map[string]any{"task_name": "identity_lifecycle"}, testkit.TimeEarlyS5,
		),
		activity,
		testjsonl.CodexFunctionCallOutputJSON(
			"call_spawn", `{"task_name":"/root/identity_lifecycle"}`, testkit.TimeLateS5,
		),
	)

	_, msgs := runCodexParserTest(t, "test.jsonl", content, false)

	require.Len(t, msgs, 2)
	parsertest.AssertToolCalls(t, msgs[1].ToolCalls, []parser.ParsedToolCall{{
		ToolUseID:         "call_spawn",
		ToolName:          "spawn_agent",
		Category:          "Task",
		SubagentSessionID: "codex:" + childID,
	}})
	assert.True(t, codexIncrementalNeedsFullParse(activity))
	interacted := testjsonl.CodexSubagentActivityJSON(
		"interacted", "call_message", childID,
		"/root/identity_lifecycle", testkit.TimeLateS5,
	)
	assert.False(t, codexIncrementalNeedsFullParse(interacted))
}

func TestParseCodexSession_InboundAgentMessagesAreUserTurns(t *testing.T) {
	t.Parallel()
	const (
		initialTask = "Inspect the parser and report the root cause."
		followUp    = "Also identify the safest regression test."
	)
	initialContext := fmt.Sprintf(
		`{"timestamp":%q,"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"<recommended_plugins>\nplugin list\n</recommended_plugins>"},{"type":"input_text","text":"# AGENTS.md instructions\n<INSTRUCTIONS>\nRepository rules\n</INSTRUCTIONS>"},{"type":"input_text","text":"<environment_context>\n<cwd>/tmp/project</cwd>\n</environment_context>"}]}}`,
		testkit.TimeEarlyS1,
	)
	content := testjsonl.JoinJSONL(
		testjsonl.CodexSubagentSessionMetaJSON(
			"child", "parent", "/tmp/project", "user", testkit.TimeEarly,
		),
		initialContext,
		testjsonl.CodexAgentMessageJSON(
			"/root", "/root/worker", "Task received from parent.",
			initialTask, testkit.TimeEarlyS5,
		),
		testjsonl.CodexMsgJSON(
			"assistant", "I found the parser branch.", testkit.TimeLate,
		),
		testjsonl.CodexAgentMessageJSON(
			"/root/worker", "/root", "Update sent to parent.",
			"This outbound update must stay hidden.", testkit.TimeLateS5,
		),
		testjsonl.CodexAgentMessageJSON(
			"/root", "/root/worker", "Follow-up received from parent.",
			followUp, "2024-01-01T11:00:10Z",
		),
	)

	sess, msgs := runCodexParserTest(t, "test.jsonl", content, false)

	require.NotNil(t, sess)
	assert.Equal(t, initialTask, sess.FirstMessage)
	require.Len(t, msgs, 3)
	assert.Equal(t, parser.RoleUser, msgs[0].Role)
	assert.Equal(t, initialTask, msgs[0].Content)
	assert.Equal(t, parser.RoleAssistant, msgs[1].Role)
	assert.Equal(t, "I found the parser branch.", msgs[1].Content)
	assert.Equal(t, parser.RoleUser, msgs[2].Role)
	assert.Equal(t, followUp, msgs[2].Content)
}

func TestParseCodexSession_EncryptedAgentMessageUsesTaskName(t *testing.T) {
	t.Parallel()
	const encrypted = "gAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=="
	content := testjsonl.JoinJSONL(
		testjsonl.CodexSubagentSessionMetaJSON(
			"child", "parent", "/tmp/project", "user", testkit.TimeEarly,
		),
		testjsonl.CodexAgentMessageJSON(
			"/root", "/root/worker", "Task received from parent.",
			encrypted, testkit.TimeEarlyS1,
		),
		testjsonl.CodexMsgJSON(
			"assistant", "I completed the encrypted task.", testkit.TimeEarlyS5,
		),
	)

	sess, msgs := runCodexParserTest(t, "test.jsonl", content, false)

	require.NotNil(t, sess)
	assert.Empty(t, sess.FirstMessage)
	assert.Equal(t, "worker", sess.SessionName)
	require.Len(t, msgs, 1)
	assert.Equal(t, parser.RoleAssistant, msgs[0].Role)
	assert.Equal(t, "I completed the encrypted task.", msgs[0].Content)
}

func TestParseCodexSession_ExplicitBlankSubagentTitleSuppressesFallback(
	t *testing.T,
) {
	const encrypted = "gAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=="
	root := t.TempDir()
	sessionDir := filepath.Join(root, "sessions", "2026", "08", "13")
	require.NoError(t, os.MkdirAll(sessionDir, 0o755))
	sessionPath := filepath.Join(
		sessionDir, "rollout-2026-08-13T12-00-00-child.jsonl",
	)
	content := testjsonl.JoinJSONL(
		testjsonl.CodexSubagentSessionMetaJSON(
			"child", "parent", "/tmp/project", "user", testkit.TimeEarly,
		),
		testjsonl.CodexAgentMessageJSON(
			"/root", "/root/worker", "Task received from parent.",
			encrypted, testkit.TimeEarlyS1,
		),
	)
	require.NoError(t, os.WriteFile(sessionPath, []byte(content), 0o644))
	require.NoError(t, os.WriteFile(
		filepath.Join(root, parser.CodexSessionIndexFilename),
		[]byte(`{"id":"child","thread_name":"   "}`+"\n"), 0o644,
	))

	sess, _, err := parseCodexTestSession(t, sessionPath, "local", false)
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.True(t, sess.SessionNamePresent)
	assert.Empty(t, sess.SessionName,
		"an explicit blank title must suppress the subagent leaf fallback")
}

func TestParseCodexSession_FernetPrefixPlaintextRemainsVisible(t *testing.T) {
	t.Parallel()
	const prompt = "gAAAAA is only a prefix here, not an encrypted token."
	content := testjsonl.JoinJSONL(
		testjsonl.CodexSubagentSessionMetaJSON(
			"child", "parent", "/tmp/project", "user", testkit.TimeEarly,
		),
		testjsonl.CodexAgentMessageJSON(
			"/root", "/root/worker", "Task received from parent.",
			prompt, testkit.TimeEarlyS1,
		),
	)

	sess, msgs := runCodexParserTest(t, "test.jsonl", content, false)

	require.NotNil(t, sess)
	assert.Equal(t, prompt, sess.FirstMessage)
	assert.Empty(t, sess.SessionName)
	require.Len(t, msgs, 1)
	assert.Equal(t, parser.RoleUser, msgs[0].Role)
	assert.Equal(t, prompt, msgs[0].Content)
}

func TestParseCodexSession_UsesThreadNameFromSessionIndex(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sessionDir := filepath.Join(root, "sessions", "2026", "06", "11")
	require.NoError(t, os.MkdirAll(sessionDir, 0o755))

	sessionPath := filepath.Join(sessionDir, "rollout-2026-06-11T12-44-06-019eb791-cf7d-75c1-8439-9ed74c1229e1.jsonl")
	content := testkit.Load(t, "codex/standard_session.jsonl")
	require.NoError(t, os.WriteFile(sessionPath, []byte(content), 0o644))

	indexPath := filepath.Join(root, "session_index.jsonl")
	index := `{"id":"abc-123","thread_name":"Renamed from Codex","updated_at":"2026-06-11T17:34:20.3755243Z"}` + "\n"
	require.NoError(t, os.WriteFile(indexPath, []byte(index), 0o644))

	sess, msgs, err := parseCodexTestSession(t, sessionPath, "local", false)
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, "Renamed from Codex", sess.SessionName)
	assert.True(t, sess.SessionNamePresent,
		"an index entry must remain authoritative at the write boundary")
	assert.Equal(t, "Add rate limiting", sess.FirstMessage)
	assert.Len(t, msgs, 2)
}

func TestParseCodexSession_LeavesSessionNameEmptyWithoutThreadName(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sessionDir := filepath.Join(root, "sessions", "2026", "06", "11")
	require.NoError(t, os.MkdirAll(sessionDir, 0o755))

	sessionPath := filepath.Join(sessionDir, "rollout-2026-06-11T12-44-06-019eb791-cf7d-75c1-8439-9ed74c1229e1.jsonl")
	content := testkit.Load(t, "codex/standard_session.jsonl")
	require.NoError(t, os.WriteFile(sessionPath, []byte(content), 0o644))

	indexPath := filepath.Join(root, "session_index.jsonl")
	index := `{"id":"abc-123","updated_at":"2026-06-11T17:34:20.3755243Z"}` + "\n"
	require.NoError(t, os.WriteFile(indexPath, []byte(index), 0o644))

	sess, _, err := parseCodexTestSession(t, sessionPath, "local", false)
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Empty(t, sess.SessionName)
	assert.False(t, sess.SessionNamePresent,
		"a missing thread_name field must not become a clearing signal")
	assert.Equal(t, "Add rate limiting", sess.FirstMessage)
}

func TestParseCodexSessionIndexTitlesPreservesExplicitBlankTitle(t *testing.T) {
	t.Parallel()
	titles, err := ParseCodexSessionIndexTitles(strings.NewReader(
		`{"id":"clear-me","thread_name":"   "}` + "\n" +
			`{"id":"missing-field"}` + "\n",
	))
	require.NoError(t, err)

	title, ok := titles["clear-me"]
	require.True(t, ok, "an explicit blank title must remain a present entry")
	assert.Empty(t, title)
	assert.NotContains(t, titles, "missing-field",
		"a row without thread_name must not become a clearing signal")
}

func TestParseCodexSession_UsesThreadNameFromArchivedSessions(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sessionDir := filepath.Join(root, "archived_sessions")
	require.NoError(t, os.MkdirAll(sessionDir, 0o755))

	sessionPath := filepath.Join(sessionDir, "rollout-2026-06-11T12-44-06-019eb791-cf7d-75c1-8439-9ed74c1229e1.jsonl")
	content := testkit.Load(t, "codex/standard_session.jsonl")
	require.NoError(t, os.WriteFile(sessionPath, []byte(content), 0o644))

	indexPath := filepath.Join(root, "session_index.jsonl")
	index := `{"id":"abc-123","thread_name":"Archived title","updated_at":"2026-06-11T17:34:20.3755243Z"}` + "\n"
	require.NoError(t, os.WriteFile(indexPath, []byte(index), 0o644))

	sess, _, err := parseCodexTestSession(t, sessionPath, "local", false)
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, "Archived title", sess.SessionName)
}

func TestParseCodexSession_MtimeIncludesSessionIndex(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sessionDir := filepath.Join(root, "sessions", "2026", "06", "11")
	require.NoError(t, os.MkdirAll(sessionDir, 0o755))

	sessionPath := filepath.Join(sessionDir, "rollout-2026-06-11T12-44-06-019eb791-cf7d-75c1-8439-9ed74c1229e1.jsonl")
	content := testkit.Load(t, "codex/standard_session.jsonl")
	require.NoError(t, os.WriteFile(sessionPath, []byte(content), 0o644))

	indexPath := filepath.Join(root, "session_index.jsonl")
	index := `{"id":"abc-123","thread_name":"Original","updated_at":"2026-06-11T17:34:20Z"}` + "\n"
	require.NoError(t, os.WriteFile(indexPath, []byte(index), 0o644))

	sess1, _, err := parseCodexTestSession(t, sessionPath, "local", false)
	require.NoError(t, err)
	mtime1 := sess1.File.Mtime

	// Simulate a rename by rewriting the index after a delay.
	future := time.Now().Add(2 * time.Second)
	renamed := `{"id":"abc-123","thread_name":"Renamed","updated_at":"2026-06-11T18:00:00Z"}` + "\n"
	require.NoError(t, os.WriteFile(indexPath, []byte(renamed), 0o644))
	require.NoError(t, os.Chtimes(indexPath, future, future))

	sess2, _, err := parseCodexTestSession(t, sessionPath, "local", false)
	require.NoError(t, err)
	assert.Greater(t, sess2.File.Mtime, mtime1, "mtime must advance when session_index.jsonl is updated")
	assert.Equal(t, "Renamed", sess2.SessionName)
}

// This test empties the cache that all tests of this package share, so it must
// not run in parallel with them.
func TestEvictCodexSessionIndexCache(t *testing.T) {
	root := t.TempDir()
	indexPath := filepath.Join(root, "session_index.jsonl")
	index := `{"id":"abc-123","thread_name":"Cached title","updated_at":"2026-06-11T17:34:20Z"}` + "\n"
	require.NoError(t, os.WriteFile(indexPath, []byte(index), 0o644))

	titles := CodexSessionIndexTitles(indexPath)
	require.Equal(t, "Cached title", titles["abc-123"])
	codexSessionIndexCache.mu.Lock()
	_, cached := codexSessionIndexCache.entries[indexPath]
	codexSessionIndexCache.mu.Unlock()
	require.True(t, cached, "session index should be cached after read")

	EvictCodexSessionIndex(indexPath)

	codexSessionIndexCache.mu.Lock()
	_, cached = codexSessionIndexCache.entries[indexPath]
	codexSessionIndexCache.mu.Unlock()
	assert.False(t, cached, "session index cache entry should be evicted")

	otherPath := filepath.Join(root, "other-session_index.jsonl")
	require.NoError(t, os.WriteFile(otherPath, []byte(index), 0o644))
	CodexSessionIndexTitles(indexPath)
	CodexSessionIndexTitles(otherPath)
	EvictAllCodexSessionIndexes()
	codexSessionIndexCache.mu.Lock()
	remaining := len(codexSessionIndexCache.entries)
	codexSessionIndexCache.mu.Unlock()
	assert.Zero(t, remaining, "all session index cache entries should be evicted")
}

func TestParseCodexSession_PreservesAssistantBlockquotes(t *testing.T) {
	t.Parallel()
	content := testkit.Load(t, "codex/blockquotes_session.jsonl")
	sess, msgs := runCodexParserTest(t, "test.jsonl", content, false)

	require.NotNil(t, sess)
	assert.Equal(t, "codex:quote-123", sess.ID)
	require.Len(t, msgs, 2)
	assert.Equal(t, parser.RoleUser, msgs[0].Role)
	assert.Equal(t, "blablabla?", msgs[0].Content)
	assert.Equal(t, parser.RoleAssistant, msgs[1].Role)
	assert.Equal(t, "blabla1\n\n> blabla2\n\nblabla3\n\n> blabla4\n\nblabla5",
		msgs[1].Content,
	)
}

func TestParseCodexSession_ExecOriginator(t *testing.T) {
	execContent := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON("abc", "/tmp", "codex_exec", testkit.TimeEarly),
		testjsonl.CodexMsgJSON("user", "test", testkit.TimeEarlyS1),
	)

	t.Run("includes exec originator by default", func(t *testing.T) {
		sess, msgs := runCodexParserTest(t, "test.jsonl", execContent, false)
		require.NotNil(t, sess)
		assert.Equal(t, "codex:abc", sess.ID)
		assert.Equal(t, parser.SessionKindNonInteractive, sess.SessionKind)
		assert.Equal(t, parser.RelNone, sess.RelationshipType)
		assert.Empty(t, sess.ParentSessionID)
		assert.Len(t, msgs, 1)
	})

	t.Run("includes exec when requested", func(t *testing.T) {
		sess, msgs := runCodexParserTest(t, "test.jsonl", execContent, true)
		require.NotNil(t, sess)
		assert.Equal(t, "codex:abc", sess.ID)
		assert.Equal(t, parser.SessionKindNonInteractive, sess.SessionKind)
		assert.Equal(t, parser.RelNone, sess.RelationshipType)
		assert.Empty(t, sess.ParentSessionID)
		assert.Len(t, msgs, 1)
	})

	t.Run("interactive originator stays interactive", func(t *testing.T) {
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("abc", "/tmp", "codex-tui", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user", "test", testkit.TimeEarlyS1),
		)
		sess, _ := runCodexParserTest(t, "test.jsonl", content, false)
		require.NotNil(t, sess)
		assert.Empty(t, sess.SessionKind)
	})
}

func TestParseCodexSession_RoborevThreadSource(t *testing.T) {
	t.Parallel()
	content := testjsonl.JoinJSONL(
		fmt.Sprintf(
			`{"timestamp":%q,"type":"session_meta","payload":{"id":%q,"cwd":"/tmp","originator":"codex_exec","source":"exec","thread_source":"roborev"}}`,
			testkit.TimeEarly, "abc",
		),
		testjsonl.CodexMsgJSON("user", "test", testkit.TimeEarlyS1),
	)

	sess, _ := runCodexParserTest(t, "test.jsonl", content, false)

	require.NotNil(t, sess)
	assert.Equal(t, parser.SessionKindRoborev, sess.SessionKind)
	assert.Empty(t, sess.ParentSessionID)
	assert.Equal(t, parser.RelNone, sess.RelationshipType)
}

func TestParseCodexSession_RoborevMetadataOrdering(t *testing.T) {
	untagged := `{"type":"session_meta","payload":{"id":"abc","originator":"codex_exec"}}`
	tagged := `{"type":"session_meta","payload":{"id":"abc","originator":"codex_exec","thread_source":"roborev"}}`
	child := `{"type":"session_meta","payload":{"id":"abc","originator":"codex_exec","source":{"subagent":"task"},"parent_thread_id":"parent"}}`
	taggedChild := `{"type":"session_meta","payload":{"id":"abc","originator":"codex_exec","source":{"subagent":"task"},"parent_thread_id":"parent","thread_source":"roborev"}}`
	for _, tt := range []struct {
		name   string
		meta   []string
		parent string
		rel    parser.RelationshipType
	}{
		{name: "later roborev tag", meta: []string{untagged, tagged}, rel: parser.RelNone},
		{name: "earlier roborev tag", meta: []string{tagged, untagged}, rel: parser.RelNone},
		{name: "roborev tag between exec metadata", meta: []string{untagged, tagged, untagged}, rel: parser.RelNone},
		{name: "Task child keeps relationship", meta: []string{child, taggedChild}, parent: "codex:parent", rel: parser.RelSubagent},
	} {
		t.Run(tt.name, func(t *testing.T) {
			content := testjsonl.JoinJSONL(append(tt.meta, testjsonl.CodexMsgJSON("user", "Review this change", testkit.TimeEarlyS1))...)
			sess, _ := runCodexParserTest(t, "test.jsonl", content, false)
			require.NotNil(t, sess)
			assert.Equal(t, parser.SessionKindRoborev, sess.SessionKind)
			assert.Equal(t, tt.parent, sess.ParentSessionID)
			assert.Equal(t, tt.rel, sess.RelationshipType)
		})
	}
}

func TestCodexBuilderCanUseLexicalProjectDiscovery(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repository")
	cwd := filepath.Join(repo, "recorded-cwd")
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".git"), 0o755))
	require.NoError(t, os.MkdirAll(cwd, 0o755))

	origGuard := parser.ProbeGitRootForCwd
	t.Cleanup(func() { parser.ProbeGitRootForCwd = origGuard })
	parser.ProbeGitRootForCwd = func(string) bool {
		assert.Fail(t, "Codex lexical attribution must not probe the filesystem")
		return true
	}

	ctx := parser.WithoutFilesystemProjectDiscovery(t.Context())
	builder := newCodexSessionBuilder(
		parser.AgentCodex, false, nil, NewCodexCollectingSink(0),
	)
	builder.handleSessionMeta(ctx, gjson.Parse(`{"id":"abc","cwd":`+
		fmt.Sprintf("%q", cwd)+`}`), time.Time{})

	assert.Equal(t, "recorded_cwd", builder.project)
}

func TestCodexInsertMessage_PreservesChronologyOnSameOrdinal(t *testing.T) {
	t.Parallel()
	s := NewCodexCollectingSink(0)
	s.messages = []parser.ParsedMessage{{
		Ordinal:   2,
		Role:      parser.RoleAssistant,
		Content:   "later assistant message",
		Timestamp: parser.ParseTimestamp("2024-01-01T10:01:06Z"),
	}}
	s.nextOrdinal = 3

	idx := s.InsertMessage(parser.ParsedMessage{
		Ordinal:   2,
		Role:      parser.RoleUser,
		Content:   "earlier orphan notification",
		Timestamp: parser.ParseTimestamp("2024-01-01T10:01:05Z"),
	})

	assert.Equal(t, 0, idx)
	s.Finalize()
	require.Len(t, s.messages, 2)
	assert.Equal(t, "earlier orphan notification", s.messages[0].Content)
	assert.Equal(t, "later assistant message", s.messages[1].Content)
	assert.Equal(t, 0, s.messages[0].Ordinal)
	assert.Equal(t, 1, s.messages[1].Ordinal)
}

func TestParseCodexSession_FunctionCalls(t *testing.T) {
	for _, tt := range []struct {
		name       string
		toolName   string
		args       map[string]any
		output     any
		wantOutput string
		wantEvents []parser.ParsedToolResultEvent
	}{
		{
			name:       "code-mode finished wait output becomes tool result",
			toolName:   "wait",
			args:       map[string]any{"cell_id": "6", "yield_time_ms": 30000, "max_tokens": 5000},
			output:     jsontext.Value(testjsonl.CodexCodeModeWaitOutput),
			wantOutput: testjsonl.CodexCodeModeWaitOutput,
		},
		{
			name:       "code-mode running wait output becomes tool result",
			toolName:   "wait",
			args:       map[string]any{"cell_id": "6", "yield_time_ms": 30000, "max_tokens": 5000},
			output:     "Script running with cell ID 6\nWall time 30 seconds",
			wantOutput: "Script running with cell ID 6\nWall time 30 seconds",
		},
		{
			name:     "subagent wait without ids keeps status events",
			toolName: "wait",
			args:     map[string]any{"timeout_ms": 300000},
			output:   `{"status":{"dddddddd-dddd-4ddd-8ddd-dddddddddddd":{"completed":"Task complete."}}}`,
			wantEvents: []parser.ParsedToolResultEvent{{
				ToolUseID:         "call_wait",
				AgentID:           "dddddddd-dddd-4ddd-8ddd-dddddddddddd",
				SubagentSessionID: "codex:dddddddd-dddd-4ddd-8ddd-dddddddddddd",
				Source:            "wait_output",
				Status:            "completed",
				Content:           "Task complete.",
			}},
		},
		{
			name:       "refused agent launch",
			toolName:   "spawn_agent",
			output:     "agent type is currently not available",
			wantOutput: "agent type is currently not available",
		},
		{
			name:       "aborted agent wait",
			toolName:   "wait_agent",
			output:     "aborted before dispatch",
			wantOutput: "aborted before dispatch",
		},
		{
			name:     "subagent wait completion adds no result",
			toolName: "wait_agent",
			args:     map[string]any{"timeout_ms": 300000},
			output:   `{"message":"Wait completed.","timed_out":false}`,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			content := testjsonl.JoinJSONL(
				testjsonl.CodexSessionMetaJSON("fc-wait", "/tmp", "user", testkit.TimeEarly),
				testjsonl.CodexMsgJSON("user", "wait for the task", testkit.TimeEarlyS1),
				testjsonl.CodexFunctionCallWithCallIDJSON(tt.toolName, "call_wait", tt.args, testkit.TimeEarlyS5),
				testjsonl.CodexFunctionCallOutputJSON("call_wait", tt.output, testkit.TimeLate),
			)
			_, msgs := runCodexParserTest(t, "test.jsonl", content, false)

			require.Len(t, msgs, 2)
			require.Len(t, msgs[1].ToolCalls, 1)
			call := msgs[1].ToolCalls[0]
			assert.Equal(t, tt.toolName, call.ToolName)
			if tt.wantOutput == "" {
				assertToolResultEvents(t, call.ResultEvents, tt.wantEvents)
			} else {
				assertToolResultEvents(t, call.ResultEvents, []parser.ParsedToolResultEvent{{
					ToolUseID: "call_wait",
					Source:    "function_call_output",
					Content:   tt.wantOutput,
				}})
			}
		})
	}

	t.Run("function calls", func(t *testing.T) {
		content := testkit.Load(t, "codex/function_calls.jsonl")
		sess, msgs := runCodexParserTest(t, "test.jsonl", content, false)

		require.NotNil(t, sess)
		assert.Equal(t, "codex:fc-1", sess.ID)
		assert.Len(t, msgs, 3)

		assert.Equal(t, parser.RoleUser, msgs[0].Role)
		assert.False(t, msgs[0].HasToolUse)

		assert.Equal(t, parser.RoleAssistant, msgs[1].Role)
		assert.True(t, msgs[1].HasToolUse)
		parsertest.AssertToolCalls(t, msgs[1].ToolCalls, []parser.ParsedToolCall{{ToolName: "shell_command", Category: "Bash"}})
		assert.Equal(t, "[Bash: Running tests]", msgs[1].Content)

		assert.True(t, msgs[2].HasToolUse)
		parsertest.AssertToolCalls(t, msgs[2].ToolCalls, []parser.ParsedToolCall{{ToolName: "apply_patch", Category: "Edit"}})
		assert.Empty(t, msgs[2].ToolCalls[0].FilePath)

		for i, m := range msgs {
			assert.Equal(t, i, m.Ordinal)
		}
	})

	t.Run("exec_command arguments include command detail", func(t *testing.T) {
		content := testkit.Load(t, "codex/fc_args_1.jsonl")
		_, msgs := runCodexParserTest(t, "test.jsonl", content, false)
		assert.Equal(t, "[Bash]\n$ rg --files", msgs[1].Content)
		assert.Equal(t, `{"cmd":"rg --files","workdir":"/tmp"}`, msgs[1].ToolCalls[0].InputJSON)
	})

	t.Run("multi-line command truncated to first line", func(t *testing.T) {
		multiLineCmd := "cat > file.toml <<'EOF'\n[package]\nname = \"foo\"\nEOF"
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("fc-ml", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user", "create file", testkit.TimeEarlyS1),
			testjsonl.CodexFunctionCallArgsJSON("exec_command", map[string]any{
				"cmd": multiLineCmd,
			}, testkit.TimeEarlyS5),
		)
		_, msgs := runCodexParserTest(t, "test.jsonl", content, false)
		assert.Equal(t, "[Bash]\n$ cat > file.toml <<'EOF'", msgs[1].Content)
		assert.Contains(t, msgs[1].ToolCalls[0].InputJSON, "cmd")
		assert.Contains(t, msgs[1].ToolCalls[0].InputJSON, "[package]")
	})

	t.Run("apply_patch arguments summarize edited files", func(t *testing.T) {
		content := testkit.Load(t, "codex/fc_args_2.jsonl")
		_, msgs := runCodexParserTest(t, "test.jsonl", content, false)
		want := "[Edit: internal/parser/codex.go (+1 more)]\ninternal/parser/codex.go\ninternal/parser/parser_test.go"
		assert.Equal(t, want, msgs[1].Content)
		assert.NotEmpty(t, msgs[1].ToolCalls[0].InputJSON)
		assert.Contains(t, msgs[1].ToolCalls[0].InputJSON, "Begin Patch")
		require.Len(t, msgs[1].ToolCalls, 2)
		assert.Equal(t, "internal/parser/codex.go", msgs[1].ToolCalls[0].FilePath)
		assert.Equal(t, "internal/parser/parser_test.go", msgs[1].ToolCalls[1].FilePath)
	})

	t.Run("apply_patch records the single edited file path", func(t *testing.T) {
		patch := "*** Begin Patch\n" +
			"*** Update File: internal/db/recentedits.go\n" +
			"@@\n-old\n+new\n" +
			"*** End Patch"
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("fc-patch-single", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user", "fix the feed", testkit.TimeEarlyS1),
			testjsonl.CodexFunctionCallArgsJSON("apply_patch", map[string]any{
				"patch": patch,
			}, testkit.TimeEarlyS5),
		)

		_, msgs := runCodexParserTest(t, "test.jsonl", content, false)

		require.Len(t, msgs, 2)
		require.Len(t, msgs[1].ToolCalls, 1)
		assert.Equal(t, "internal/db/recentedits.go", msgs[1].ToolCalls[0].FilePath)
	})

	t.Run("apply_patch without file headers records no path", func(t *testing.T) {
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("fc-patch-pathless", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user", "patch", testkit.TimeEarlyS1),
			testjsonl.CodexFunctionCallArgsJSON("apply_patch", map[string]any{
				"patch": "*** Begin Patch\n*** End Patch",
			}, testkit.TimeEarlyS5),
		)

		_, msgs := runCodexParserTest(t, "test.jsonl", content, false)

		require.Len(t, msgs, 2)
		require.Len(t, msgs[1].ToolCalls, 1)
		assert.Empty(t, msgs[1].ToolCalls[0].FilePath)
	})

	t.Run("custom_tool_call apply_patch input and output", func(t *testing.T) {
		call := `{"timestamp":"2026-07-08T03:20:43.339Z","type":"response_item","payload":{"type":"custom_tool_call","status":"completed","call_id":"call_abc","name":"apply_patch","input":"*** Begin Patch\n*** Add File: infra/scripts/with-resolved-images.sh\n+#!/bin/sh\n*** End Patch"}}`
		patchEnd := `{"timestamp":"2026-07-08T03:20:43.356Z","type":"event_msg","payload":{"type":"patch_apply_end","call_id":"call_abc","stdout":"Success. Updated the following files:\nA infra/scripts/with-resolved-images.sh\n","stderr":"","success":true}}`
		output := `{"timestamp":"2026-07-08T03:20:43.376Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"call_abc","output":"Exit code: 0\nWall time: 0 seconds\nOutput:\nSuccess. Updated the following files:\nA infra/scripts/with-resolved-images.sh\n"}}`
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("fc-custom-tool", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user", "apply the patch", testkit.TimeEarlyS1),
			call,
			patchEnd,
			output,
		)

		_, msgs := runCodexParserTest(t, "test.jsonl", content, false)

		require.Len(t, msgs, 2)
		assert.Equal(t, parser.RoleAssistant, msgs[1].Role)
		assert.True(t, msgs[1].HasToolUse)
		parsertest.AssertToolCalls(t, msgs[1].ToolCalls, []parser.ParsedToolCall{{
			ToolUseID: "call_abc",
			ToolName:  "apply_patch",
			Category:  "Edit",
		}})
		tc := msgs[1].ToolCalls[0]
		assert.Contains(t, tc.InputJSON, "Begin Patch")
		assert.Equal(t, "infra/scripts/with-resolved-images.sh", tc.FilePath)
		assertToolResultEvents(t, tc.ResultEvents, []parser.ParsedToolResultEvent{{
			ToolUseID: "call_abc",
			Source:    "custom_tool_call_output",
			Status:    "completed",
			Content:   "Exit code: 0\nWall time: 0 seconds\nOutput:\nSuccess. Updated the following files:\nA infra/scripts/with-resolved-images.sh",
		}})
	})

	t.Run("unsupported response_item subtype is ignored", func(t *testing.T) {
		unsupported := `{"timestamp":"2026-07-08T03:20:43.339Z","type":"response_item","payload":{"type":"custom_tool_callish","call_id":"call_abc","name":"apply_patch","input":"*** Begin Patch\n*** End Patch"}}`
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("fc-unsupported-response-item", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user", "apply the patch", testkit.TimeEarlyS1),
			unsupported,
		)

		_, msgs := runCodexParserTest(t, "test.jsonl", content, false)

		require.Len(t, msgs, 1)
		assert.False(t, msgs[0].HasToolUse)
	})

	t.Run("custom_tool_call_output for a seeded call stays incremental", func(t *testing.T) {
		// The late-output path merges outputs for calls recorded in the
		// persisted prefix through toolCallUpdates, so the incremental
		// gate must not request a full parse for them (P2 contract).
		line := `{"timestamp":"2026-07-08T03:20:43.376Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"call_abc","output":"Exit code: 0\nWall time: 0 seconds\nOutput:\nSuccess."}}`

		b := newCodexSessionBuilder(
			parser.AgentCodex, false, nil, NewCodexCollectingSink(0),
		)
		b.rememberToolCall("call_abc", "exec_command", &parser.ParsedToolCallPosition{MessageOrdinal: 1, CallIndex: 0})
		assert.False(t, b.codexIncrementalNeedsFullParse(line))
	})

	t.Run("write_stdin formats with session and chars", func(t *testing.T) {
		content := testkit.Load(t, "codex/fc_stdin.jsonl")
		_, msgs := runCodexParserTest(t, "test.jsonl", content, false)
		want := "[Bash: stdin -> sess-42]\nyes\\n"
		assert.Equal(t, want, msgs[1].Content)
		parsertest.AssertToolCalls(t, msgs[1].ToolCalls, []parser.ParsedToolCall{{ToolName: "write_stdin", Category: "Bash"}})
	})

	t.Run("Agent function call normalizes to Task category", func(t *testing.T) {
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("fc-agent", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user", "explore code", testkit.TimeEarlyS1),
			testjsonl.CodexFunctionCallArgsJSON("Agent", map[string]any{
				"description":   "explore codebase",
				"subagent_type": "Explore",
			}, testkit.TimeEarlyS5),
		)
		sess, msgs := runCodexParserTest(t, "test.jsonl", content, false)
		assert.Equal(t, "codex:fc-agent", sess.ID)
		assert.Len(t, msgs, 2)
		assert.Contains(t, msgs[1].Content, "[Task: explore codebase (Explore)]")
		parsertest.AssertToolCalls(t, msgs[1].ToolCalls, []parser.ParsedToolCall{{ToolName: "Agent", Category: "Task"}})
	})

	t.Run("spawn_agent links child session and wait output becomes tool result", func(t *testing.T) {
		childID := "019c9c96-6ee7-77c0-ba4c-380f844289d5"
		waitSummary := "Exit code: `1`\n\nFull output:\n```text\nTraceback...\n```"
		notification := "<subagent_notification>\n" +
			"{\"agent_id\":\"" + childID + "\",\"status\":{\"completed\":\"Exit code: `1`\\n\\nFull output:\\n```text\\nTraceback...\\n```\"}}\n" +
			"</subagent_notification>"
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("fc-subagent", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user", "run a child agent", testkit.TimeEarlyS1),
			testjsonl.CodexFunctionCallWithCallIDJSON("spawn_agent", "call_spawn", map[string]any{
				"agent_type": "awaiter",
				"message":    "Run the compile smoke test",
			}, testkit.TimeEarlyS5),
			testjsonl.CodexFunctionCallOutputJSON("call_spawn", `{"agent_id":"`+childID+`","nickname":"Fennel"}`, testkit.TimeLate),
			testjsonl.CodexFunctionCallWithCallIDJSON("wait", "call_wait", map[string]any{
				"ids":        []string{childID},
				"timeout_ms": 600000,
			}, testkit.TimeLateS5),
			testjsonl.CodexFunctionCallOutputJSON("call_wait", "{\"status\":{\""+childID+"\":{\"completed\":\"Exit code: `1`\\n\\nFull output:\\n```text\\nTraceback...\\n```\"}}}", "2024-01-01T10:01:06Z"),
			testjsonl.CodexMsgJSON("user", notification, "2024-01-01T10:01:07Z"),
			testjsonl.CodexMsgJSON("assistant", "continuing", "2024-01-01T10:01:08Z"),
		)
		sess, msgs := runCodexParserTest(t, "test.jsonl", content, false)

		require.NotNil(t, sess)
		assert.Len(t, msgs, 4)
		assert.Equal(t, parser.RoleAssistant, msgs[1].Role)
		parsertest.AssertToolCalls(t, msgs[1].ToolCalls, []parser.ParsedToolCall{{
			ToolUseID:         "call_spawn",
			ToolName:          "spawn_agent",
			Category:          "Task",
			SubagentSessionID: "codex:" + childID,
		}})
		assert.Equal(t, parser.RoleAssistant, msgs[2].Role)
		parsertest.AssertToolCalls(t, msgs[2].ToolCalls, []parser.ParsedToolCall{{
			ToolUseID: "call_wait",
			ToolName:  "wait",
			Category:  "Other",
		}})
		assertToolResultEvents(t, msgs[2].ToolCalls[0].ResultEvents, []parser.ParsedToolResultEvent{{
			ToolUseID:         "call_wait",
			AgentID:           childID,
			SubagentSessionID: "codex:" + childID,
			Source:            "wait_output",
			Status:            "completed",
			Content:           waitSummary,
		}})
		assert.Equal(t, parser.RoleAssistant, msgs[3].Role)
		assert.Equal(t, "continuing", msgs[3].Content)
	})

	t.Run("subagent notification without wait result falls back to spawn_agent output", func(t *testing.T) {
		childID := "019c9c96-6ee7-77c0-ba4c-380f844289d5"
		summary := "Exit code: `1`\n\nFull output:\n```text\nTraceback...\n```"
		notification := "<subagent_notification>\n" +
			"{\"agent_id\":\"" + childID + "\",\"status\":{\"completed\":\"Exit code: `1`\\n\\nFull output:\\n```text\\nTraceback...\\n```\"}}\n" +
			"</subagent_notification>"
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("fc-subagent-notify", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user", "run a child agent", testkit.TimeEarlyS1),
			testjsonl.CodexFunctionCallWithCallIDJSON("spawn_agent", "call_spawn", map[string]any{
				"agent_type": "awaiter",
				"message":    "Run the compile smoke test",
			}, testkit.TimeEarlyS5),
			testjsonl.CodexFunctionCallOutputJSON("call_spawn", `{"agent_id":"`+childID+`","nickname":"Fennel"}`, testkit.TimeLate),
			testjsonl.CodexMsgJSON("user", notification, testkit.TimeLateS5),
		)
		sess, msgs := runCodexParserTest(t, "test.jsonl", content, false)

		require.NotNil(t, sess)
		assert.Len(t, msgs, 2)
		parsertest.AssertToolCalls(t, msgs[1].ToolCalls, []parser.ParsedToolCall{{
			ToolUseID:         "call_spawn",
			ToolName:          "spawn_agent",
			Category:          "Task",
			SubagentSessionID: "codex:" + childID,
		}})
		assertToolResultEvents(t, msgs[1].ToolCalls[0].ResultEvents, []parser.ParsedToolResultEvent{{
			ToolUseID:         "call_spawn",
			AgentID:           childID,
			SubagentSessionID: "codex:" + childID,
			Source:            "subagent_notification",
			Status:            "completed",
			Content:           summary,
		}})
	})

	t.Run("no-wait fallback preserves chronology before later messages", func(t *testing.T) {
		childID := "019c9c96-6ee7-77c0-ba4c-380f844289d5"
		summary := "Exit code: `1`\n\nFull output:\n```text\nTraceback...\n```"
		notification := "<subagent_notification>\n" +
			"{\"agent_id\":\"" + childID + "\",\"status\":{\"completed\":\"Exit code: `1`\\n\\nFull output:\\n```text\\nTraceback...\\n```\"}}\n" +
			"</subagent_notification>"
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("fc-subagent-notify-order", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user", "run a child agent", testkit.TimeEarlyS1),
			testjsonl.CodexFunctionCallWithCallIDJSON("spawn_agent", "call_spawn", map[string]any{
				"agent_type": "awaiter",
				"message":    "Run the compile smoke test",
			}, testkit.TimeEarlyS5),
			testjsonl.CodexFunctionCallOutputJSON("call_spawn", `{"agent_id":"`+childID+`","nickname":"Fennel"}`, testkit.TimeLate),
			testjsonl.CodexMsgJSON("user", notification, testkit.TimeLateS5),
			testjsonl.CodexMsgJSON("assistant", "continuing", "2024-01-01T10:01:06Z"),
		)
		sess, msgs := runCodexParserTest(t, "test.jsonl", content, false)

		require.NotNil(t, sess)
		assert.Len(t, msgs, 3)
		assertToolResultEvents(t, msgs[1].ToolCalls[0].ResultEvents, []parser.ParsedToolResultEvent{{
			ToolUseID:         "call_spawn",
			AgentID:           childID,
			SubagentSessionID: "codex:" + childID,
			Source:            "subagent_notification",
			Status:            "completed",
			Content:           summary,
		}})
		assert.Equal(t, parser.RoleAssistant, msgs[2].Role)
		assert.Equal(t, "continuing", msgs[2].Content)
	})

	t.Run("codex app wait_agent and agent_path notifications link child session", func(t *testing.T) {
		childID := "019df406-3bd3-7343-b3d8-f8d5996c428b"
		summary := "Inspected only. I did not modify files."
		notification := "<subagent_notification>\n" +
			"{\"agent_path\":\"" + childID + "\",\"status\":{\"completed\":\"" + summary + "\"}}\n" +
			"</subagent_notification>"
		spawnEnd := "{\"timestamp\":\"2024-01-01T10:01:05Z\",\"type\":\"event_msg\",\"payload\":{\"type\":\"collab_agent_spawn_end\",\"call_id\":\"call_spawn\",\"sender_thread_id\":\"parent-thread\",\"new_thread_id\":\"" + childID + "\",\"new_agent_nickname\":\"Einstein\",\"new_agent_role\":\"explorer\",\"status\":\"pending_init\"}}"
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("fc-codex-app-subagent", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user", "run a child agent", testkit.TimeEarlyS1),
			testjsonl.CodexFunctionCallWithCallIDJSON("spawn_agent", "call_spawn", map[string]any{
				"agent_type": "explorer",
				"message":    "Inspect the code",
			}, testkit.TimeEarlyS5),
			spawnEnd,
			testjsonl.CodexFunctionCallOutputJSON("call_spawn", `{"agent_id":"`+childID+`","nickname":"Einstein"}`, testkit.TimeLate),
			testjsonl.CodexFunctionCallWithCallIDJSON("wait_agent", "call_wait", map[string]any{
				"targets":    []string{childID},
				"timeout_ms": 10000,
			}, testkit.TimeLateS5),
			testjsonl.CodexMsgJSON("user", notification, "2024-01-01T10:01:07Z"),
		)
		sess, msgs := runCodexParserTest(t, "test.jsonl", content, false)

		require.NotNil(t, sess)
		assert.Len(t, msgs, 3)
		parsertest.AssertToolCalls(t, msgs[1].ToolCalls, []parser.ParsedToolCall{{
			ToolUseID:         "call_spawn",
			ToolName:          "spawn_agent",
			Category:          "Task",
			SubagentSessionID: "codex:" + childID,
		}})
		parsertest.AssertToolCalls(t, msgs[2].ToolCalls, []parser.ParsedToolCall{{
			ToolUseID: "call_wait",
			ToolName:  "wait_agent",
			Category:  "Other",
		}})
		assertToolResultEvents(t, msgs[2].ToolCalls[0].ResultEvents, []parser.ParsedToolResultEvent{{
			ToolUseID:         "call_wait",
			AgentID:           childID,
			SubagentSessionID: "codex:" + childID,
			Source:            "subagent_notification",
			Status:            "completed",
			Content:           summary,
		}})
	})

	t.Run("codex app pending notification waits for later wait_agent binding", func(t *testing.T) {
		childID := "019df406-3bd3-7343-b3d8-f8d5996c428b"
		summary := "Inspected before wait_agent existed."
		notification := "<subagent_notification>\n" +
			"{\"agent_path\":\"" + childID + "\",\"status\":{\"completed\":\"" + summary + "\"}}\n" +
			"</subagent_notification>"
		spawnEnd := "{\"timestamp\":\"2024-01-01T10:01:05Z\",\"type\":\"event_msg\",\"payload\":{\"type\":\"collab_agent_spawn_end\",\"call_id\":\"call_spawn\",\"sender_thread_id\":\"parent-thread\",\"new_thread_id\":\"" + childID + "\",\"new_agent_nickname\":\"Einstein\",\"new_agent_role\":\"explorer\",\"status\":\"pending_init\"}}"
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("fc-codex-app-subagent-pending", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user", "run a child agent", testkit.TimeEarlyS1),
			testjsonl.CodexFunctionCallWithCallIDJSON("spawn_agent", "call_spawn", map[string]any{
				"agent_type": "explorer",
				"message":    "Inspect the code",
			}, testkit.TimeEarlyS5),
			spawnEnd,
			testjsonl.CodexFunctionCallOutputJSON("call_spawn", `{"agent_id":"`+childID+`","nickname":"Einstein"}`, testkit.TimeLate),
			testjsonl.CodexMsgJSON("user", notification, "2024-01-01T10:01:07Z"),
			testjsonl.CodexFunctionCallWithCallIDJSON("wait_agent", "call_wait", map[string]any{
				"targets":    []string{childID},
				"timeout_ms": 10000,
			}, "2024-01-01T10:01:08Z"),
		)
		sess, msgs := runCodexParserTest(t, "test.jsonl", content, false)

		require.NotNil(t, sess)
		assert.Len(t, msgs, 3)
		parsertest.AssertToolCalls(t, msgs[1].ToolCalls, []parser.ParsedToolCall{{
			ToolUseID:         "call_spawn",
			ToolName:          "spawn_agent",
			Category:          "Task",
			SubagentSessionID: "codex:" + childID,
		}})
		assert.Empty(t, msgs[1].ToolCalls[0].ResultEvents)
		parsertest.AssertToolCalls(t, msgs[2].ToolCalls, []parser.ParsedToolCall{{
			ToolUseID: "call_wait",
			ToolName:  "wait_agent",
			Category:  "Other",
		}})
		assertToolResultEvents(t, msgs[2].ToolCalls[0].ResultEvents, []parser.ParsedToolResultEvent{{
			ToolUseID:         "call_wait",
			AgentID:           childID,
			SubagentSessionID: "codex:" + childID,
			Source:            "subagent_notification",
			Status:            "completed",
			Content:           summary,
		}})
	})

	t.Run("duplicate pending notification preserves earliest chronology", func(t *testing.T) {
		childID := "019c9c96-6ee7-77c0-ba4c-380f844289d5"
		summary := "Exit code: `1`\n\nFull output:\n```text\nTraceback...\n```"
		notification := "<subagent_notification>\n" +
			"{\"agent_id\":\"" + childID + "\",\"status\":{\"completed\":\"Exit code: `1`\\n\\nFull output:\\n```text\\nTraceback...\\n```\"}}\n" +
			"</subagent_notification>"
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("fc-subagent-notify-dupe-order", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user", "run a child agent", testkit.TimeEarlyS1),
			testjsonl.CodexFunctionCallWithCallIDJSON("spawn_agent", "call_spawn", map[string]any{
				"agent_type": "awaiter",
				"message":    "Run the compile smoke test",
			}, testkit.TimeEarlyS5),
			testjsonl.CodexFunctionCallOutputJSON("call_spawn", `{"agent_id":"`+childID+`","nickname":"Fennel"}`, testkit.TimeLate),
			testjsonl.CodexMsgJSON("user", notification, testkit.TimeLateS5),
			testjsonl.CodexMsgJSON("assistant", "continuing", "2024-01-01T10:01:06Z"),
			testjsonl.CodexMsgJSON("user", notification, "2024-01-01T10:01:07Z"),
		)
		sess, msgs := runCodexParserTest(t, "test.jsonl", content, false)

		require.NotNil(t, sess)
		assert.Len(t, msgs, 3)
		assertToolResultEvents(t, msgs[1].ToolCalls[0].ResultEvents, []parser.ParsedToolResultEvent{{
			ToolUseID:         "call_spawn",
			AgentID:           childID,
			SubagentSessionID: "codex:" + childID,
			Source:            "subagent_notification",
			Status:            "completed",
			Content:           summary,
		}})
		assert.Equal(t, parser.RoleAssistant, msgs[2].Role)
		assert.Equal(t, "continuing", msgs[2].Content)
	})

	t.Run("running subagent notification does not suppress later completion", func(t *testing.T) {
		childID := "019c9c96-6ee7-77c0-ba4c-380f844289d5"
		running := "<subagent_notification>\n" +
			"{\"agent_id\":\"" + childID + "\",\"status\":{\"running\":\"Still working\"}}\n" +
			"</subagent_notification>"
		completed := "<subagent_notification>\n" +
			"{\"agent_id\":\"" + childID + "\",\"status\":{\"completed\":\"Finished successfully\"}}\n" +
			"</subagent_notification>"
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("fc-subagent-running", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user", "run a child agent", testkit.TimeEarlyS1),
			testjsonl.CodexFunctionCallWithCallIDJSON("spawn_agent", "call_spawn", map[string]any{
				"agent_type": "awaiter",
				"message":    "Run the compile smoke test",
			}, testkit.TimeEarlyS5),
			testjsonl.CodexFunctionCallOutputJSON("call_spawn", `{"agent_id":"`+childID+`","nickname":"Fennel"}`, testkit.TimeLate),
			testjsonl.CodexMsgJSON("user", running, testkit.TimeLateS5),
			testjsonl.CodexMsgJSON("user", completed, "2024-01-01T10:01:06Z"),
		)
		sess, msgs := runCodexParserTest(t, "test.jsonl", content, false)

		require.NotNil(t, sess)
		assert.Len(t, msgs, 2)
		assertToolResultEvents(t, msgs[1].ToolCalls[0].ResultEvents, []parser.ParsedToolResultEvent{
			{
				ToolUseID:         "call_spawn",
				AgentID:           childID,
				SubagentSessionID: "codex:" + childID,
				Source:            "subagent_notification",
				Status:            "running",
				Content:           "Still working",
			},
			{
				ToolUseID:         "call_spawn",
				AgentID:           childID,
				SubagentSessionID: "codex:" + childID,
				Source:            "subagent_notification",
				Status:            "completed",
				Content:           "Finished successfully",
			},
		})
	})

	t.Run("notification after wait binds to wait call", func(t *testing.T) {
		childID := "019c9c96-6ee7-77c0-ba4c-380f844289d5"
		completed := "<subagent_notification>\n" +
			"{\"agent_id\":\"" + childID + "\",\"status\":{\"completed\":\"Finished successfully\"}}\n" +
			"</subagent_notification>"
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("fc-subagent-wait-bind", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user", "run a child agent", testkit.TimeEarlyS1),
			testjsonl.CodexFunctionCallWithCallIDJSON("spawn_agent", "call_spawn", map[string]any{
				"agent_type": "awaiter",
				"message":    "Run the compile smoke test",
			}, testkit.TimeEarlyS5),
			testjsonl.CodexFunctionCallOutputJSON("call_spawn", `{"agent_id":"`+childID+`","nickname":"Fennel"}`, testkit.TimeLate),
			testjsonl.CodexFunctionCallWithCallIDJSON("wait", "call_wait", map[string]any{
				"ids": []string{childID},
			}, testkit.TimeLateS5),
			testjsonl.CodexMsgJSON("user", completed, "2024-01-01T10:01:06Z"),
		)
		sess, msgs := runCodexParserTest(t, "test.jsonl", content, false)

		require.NotNil(t, sess)
		assert.Len(t, msgs, 3)
		parsertest.AssertToolCalls(t, msgs[2].ToolCalls, []parser.ParsedToolCall{{
			ToolUseID: "call_wait",
			ToolName:  "wait",
			Category:  "Other",
		}})
		assertToolResultEvents(t, msgs[2].ToolCalls[0].ResultEvents, []parser.ParsedToolResultEvent{{
			ToolUseID:         "call_wait",
			AgentID:           childID,
			SubagentSessionID: "codex:" + childID,
			Source:            "subagent_notification",
			Status:            "completed",
			Content:           "Finished successfully",
		}})
	})

	t.Run("notification before wait binds to later wait call", func(t *testing.T) {
		childID := "019c9c96-6ee7-77c0-ba4c-380f844289d5"
		completed := "<subagent_notification>\n" +
			"{\"agent_id\":\"" + childID + "\",\"status\":{\"completed\":\"Finished successfully\"}}\n" +
			"</subagent_notification>"
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("fc-subagent-wait-rebind", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user", "run a child agent", testkit.TimeEarlyS1),
			testjsonl.CodexFunctionCallWithCallIDJSON("spawn_agent", "call_spawn", map[string]any{
				"agent_type": "awaiter",
				"message":    "Run the compile smoke test",
			}, testkit.TimeEarlyS5),
			testjsonl.CodexFunctionCallOutputJSON("call_spawn", `{"agent_id":"`+childID+`","nickname":"Fennel"}`, testkit.TimeLate),
			testjsonl.CodexMsgJSON("user", completed, testkit.TimeLateS5),
			testjsonl.CodexFunctionCallWithCallIDJSON("wait", "call_wait", map[string]any{
				"ids": []string{childID},
			}, "2024-01-01T10:01:06Z"),
		)
		sess, msgs := runCodexParserTest(t, "test.jsonl", content, false)

		require.NotNil(t, sess)
		assert.Len(t, msgs, 3)
		assertToolResultEvents(t, msgs[2].ToolCalls[0].ResultEvents, []parser.ParsedToolResultEvent{{
			ToolUseID:         "call_wait",
			AgentID:           childID,
			SubagentSessionID: "codex:" + childID,
			Source:            "subagent_notification",
			Status:            "completed",
			Content:           "Finished successfully",
		}})
	})

	t.Run("late spawn output does not override wait binding", func(t *testing.T) {
		childID := "019c9c96-6ee7-77c0-ba4c-380f844289d5"
		completed := "<subagent_notification>\n" +
			"{\"agent_id\":\"" + childID + "\",\"status\":{\"completed\":\"Finished successfully\"}}\n" +
			"</subagent_notification>"
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("fc-subagent-late-spawn-output", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user", "run a child agent", testkit.TimeEarlyS1),
			testjsonl.CodexFunctionCallWithCallIDJSON("spawn_agent", "call_spawn", map[string]any{
				"agent_type": "awaiter",
				"message":    "Run the compile smoke test",
			}, testkit.TimeEarlyS5),
			testjsonl.CodexFunctionCallWithCallIDJSON("wait", "call_wait", map[string]any{
				"ids": []string{childID},
			}, testkit.TimeLate),
			testjsonl.CodexFunctionCallOutputJSON("call_spawn", `{"agent_id":"`+childID+`","nickname":"Fennel"}`, testkit.TimeLateS5),
			testjsonl.CodexMsgJSON("user", completed, "2024-01-01T10:01:06Z"),
		)
		sess, msgs := runCodexParserTest(t, "test.jsonl", content, false)

		require.NotNil(t, sess)
		assert.Len(t, msgs, 3)
		assertToolResultEvents(t, msgs[2].ToolCalls[0].ResultEvents, []parser.ParsedToolResultEvent{{
			ToolUseID:         "call_wait",
			AgentID:           childID,
			SubagentSessionID: "codex:" + childID,
			Source:            "subagent_notification",
			Status:            "completed",
			Content:           "Finished successfully",
		}})
	})

	t.Run("wait output does not duplicate terminal notification result", func(t *testing.T) {
		childID := "019c9c96-6ee7-77c0-ba4c-380f844289d5"
		completed := "<subagent_notification>\n" +
			"{\"agent_id\":\"" + childID + "\",\"status\":{\"completed\":\"Finished successfully\"}}\n" +
			"</subagent_notification>"
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("fc-subagent-wait-dedupe", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user", "run a child agent", testkit.TimeEarlyS1),
			testjsonl.CodexFunctionCallWithCallIDJSON("spawn_agent", "call_spawn", map[string]any{
				"agent_type": "awaiter",
				"message":    "Run the compile smoke test",
			}, testkit.TimeEarlyS5),
			testjsonl.CodexFunctionCallOutputJSON("call_spawn", `{"agent_id":"`+childID+`","nickname":"Fennel"}`, testkit.TimeLate),
			testjsonl.CodexFunctionCallWithCallIDJSON("wait", "call_wait", map[string]any{
				"ids": []string{childID},
			}, testkit.TimeLateS5),
			testjsonl.CodexMsgJSON("user", completed, "2024-01-01T10:01:06Z"),
			testjsonl.CodexFunctionCallOutputJSON("call_wait",
				"{\"status\":{\""+childID+"\":{\"completed\":\"Finished successfully\"}}}",
				"2024-01-01T10:01:07Z",
			),
		)
		sess, msgs := runCodexParserTest(t, "test.jsonl", content, false)

		require.NotNil(t, sess)
		assert.Len(t, msgs, 3)
		assertToolResultEvents(t, msgs[2].ToolCalls[0].ResultEvents, []parser.ParsedToolResultEvent{{
			ToolUseID:         "call_wait",
			AgentID:           childID,
			SubagentSessionID: "codex:" + childID,
			Source:            "subagent_notification",
			Status:            "completed",
			Content:           "Finished successfully",
		}})
	})

	t.Run("mixed wait status preserves later completion for running agent", func(t *testing.T) {
		completedID := "019c9c96-6ee7-77c0-ba4c-380f844289d5"
		runningID := "019c9c96-6ee7-77c0-ba4c-380f844289d6"
		laterCompleted := "<subagent_notification>\n" +
			"{\"agent_id\":\"" + runningID + "\",\"status\":{\"completed\":\"Second agent finished\"}}\n" +
			"</subagent_notification>"
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("fc-subagent-mixed-wait", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user", "run child agents", testkit.TimeEarlyS1),
			testjsonl.CodexFunctionCallWithCallIDJSON("wait", "call_wait", map[string]any{
				"ids": []string{completedID, runningID},
			}, testkit.TimeEarlyS5),
			testjsonl.CodexFunctionCallOutputJSON("call_wait",
				"{\"status\":{\""+completedID+"\":{\"completed\":\"First agent finished\"},\""+runningID+"\":{\"running\":\"Still working\"}}}",
				testkit.TimeLate,
			),
			testjsonl.CodexMsgJSON("user", laterCompleted, testkit.TimeLateS5),
		)
		sess, msgs := runCodexParserTest(t, "test.jsonl", content, false)

		require.NotNil(t, sess)
		assert.Len(t, msgs, 2)
		assertToolResultEvents(t, msgs[1].ToolCalls[0].ResultEvents, []parser.ParsedToolResultEvent{
			{
				ToolUseID:         "call_wait",
				AgentID:           completedID,
				SubagentSessionID: "codex:" + completedID,
				Source:            "wait_output",
				Status:            "completed",
				Content:           "First agent finished",
			},
			{
				ToolUseID:         "call_wait",
				AgentID:           runningID,
				SubagentSessionID: "codex:" + runningID,
				Source:            "wait_output",
				Status:            "running",
				Content:           "Still working",
			},
			{
				ToolUseID:         "call_wait",
				AgentID:           runningID,
				SubagentSessionID: "codex:" + runningID,
				Source:            "subagent_notification",
				Status:            "completed",
				Content:           "Second agent finished",
			},
		})
	})

	t.Run("running-only wait output is preserved as a result event", func(t *testing.T) {
		childID := "019c9c96-6ee7-77c0-ba4c-380f844289d5"
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("fc-subagent-running-wait", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user", "run child agent", testkit.TimeEarlyS1),
			testjsonl.CodexFunctionCallWithCallIDJSON("wait", "call_wait", map[string]any{
				"ids": []string{childID},
			}, testkit.TimeEarlyS5),
			testjsonl.CodexFunctionCallOutputJSON("call_wait",
				"{\"status\":{\""+childID+"\":{\"running\":\"Still working\"}}}",
				testkit.TimeLate,
			),
		)

		sess, msgs := runCodexParserTest(t, "test.jsonl", content, false)

		require.NotNil(t, sess)
		assert.Len(t, msgs, 2)
		assertToolResultEvents(t, msgs[1].ToolCalls[0].ResultEvents, []parser.ParsedToolResultEvent{{
			ToolUseID:         "call_wait",
			AgentID:           childID,
			SubagentSessionID: "codex:" + childID,
			Source:            "wait_output",
			Status:            "running",
			Content:           "Still working",
		}})
	})

	t.Run("wait result events preserve JSON order for multiple agents", func(t *testing.T) {
		firstID := "019c9c96-6ee7-77c0-ba4c-380f844289d5"
		secondID := "019c9c96-6ee7-77c0-ba4c-380f844289d6"
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("fc-subagent-order", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user", "run child agents", testkit.TimeEarlyS1),
			testjsonl.CodexFunctionCallWithCallIDJSON("wait", "call_wait", map[string]any{
				"ids": []string{firstID, secondID},
			}, testkit.TimeEarlyS5),
			testjsonl.CodexFunctionCallOutputJSON("call_wait",
				"{\"status\":{\""+secondID+"\":{\"completed\":\"Second agent finished\"},\""+firstID+"\":{\"completed\":\"First agent finished\"}}}",
				testkit.TimeLate,
			),
		)

		sess, msgs := runCodexParserTest(t, "test.jsonl", content, false)

		require.NotNil(t, sess)
		assert.Len(t, msgs, 2)
		assertToolResultEvents(t, msgs[1].ToolCalls[0].ResultEvents, []parser.ParsedToolResultEvent{
			{
				ToolUseID:         "call_wait",
				AgentID:           secondID,
				SubagentSessionID: "codex:" + secondID,
				Source:            "wait_output",
				Status:            "completed",
				Content:           "Second agent finished",
			},
			{
				ToolUseID:         "call_wait",
				AgentID:           firstID,
				SubagentSessionID: "codex:" + firstID,
				Source:            "wait_output",
				Status:            "completed",
				Content:           "First agent finished",
			},
		})
	})

	t.Run("orphaned terminal notifications dedupe", func(t *testing.T) {
		childID := "019c9c96-6ee7-77c0-ba4c-380f844289d5"
		completed := "<subagent_notification>\n" +
			"{\"agent_id\":\"" + childID + "\",\"status\":{\"completed\":\"Finished successfully\"}}\n" +
			"</subagent_notification>"
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("fc-subagent-orphan", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user", completed, testkit.TimeEarlyS1),
			testjsonl.CodexMsgJSON("user", completed, testkit.TimeEarlyS5),
		)
		sess, msgs := runCodexParserTest(t, "test.jsonl", content, false)

		require.NotNil(t, sess)
		assert.Len(t, msgs, 1)
		assert.Equal(t, "Finished successfully", msgs[0].Content)
	})

	t.Run("function call no name skipped", func(t *testing.T) {
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("fc-2", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user", "hello", testkit.TimeEarlyS1),
			testjsonl.CodexFunctionCallJSON("", "", testkit.TimeEarlyS5),
		)
		sess, msgs := runCodexParserTest(t, "test.jsonl", content, false)
		assert.Equal(t, "codex:fc-2", sess.ID)
		assert.Len(t, msgs, 1)
	})

	t.Run("mixed content and function calls", func(t *testing.T) {
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("fc-3", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user", "Fix it", testkit.TimeEarlyS1),
			testjsonl.CodexMsgJSON("assistant", "Looking at it", testkit.TimeEarlyS5),
			testjsonl.CodexFunctionCallJSON("shell_command", "Running rg", testkit.TimeLate),
			testjsonl.CodexMsgJSON("assistant", "Found the issue", testkit.TimeLateS5),
		)
		sess, msgs := runCodexParserTest(t, "test.jsonl", content, false)
		assert.Equal(t, "codex:fc-3", sess.ID)
		assert.Len(t, msgs, 4)
		for i, m := range msgs {
			assert.Equal(t, i, m.Ordinal)
			assert.Equal(t, i == 2, m.HasToolUse)
		}
	})

	t.Run("function call without summary", func(t *testing.T) {
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("fc-4", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user", "do it", testkit.TimeEarlyS1),
			testjsonl.CodexFunctionCallJSON("exec_command", "", testkit.TimeEarlyS5),
		)
		sess, msgs := runCodexParserTest(t, "test.jsonl", content, false)
		assert.Equal(t, "codex:fc-4", sess.ID)
		assert.Len(t, msgs, 2)
		assert.Equal(t, "[Bash]", msgs[1].Content)
	})

	t.Run("empty arguments falls through to input", func(t *testing.T) {
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("fc-empty-args", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user", "run command", testkit.TimeEarlyS1),
			testjsonl.CodexFunctionCallFieldsJSON("exec_command", map[string]any{}, `{"cmd":"ls -la"}`, testkit.TimeEarlyS5),
		)
		sess, msgs := runCodexParserTest(t, "test.jsonl", content, false)
		assert.Equal(t, "codex:fc-empty-args", sess.ID)
		assert.Len(t, msgs, 2)
		assert.Equal(t, "[Bash]\n$ ls -la", msgs[1].Content)
	})

	t.Run("empty array arguments falls through to input", func(t *testing.T) {
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("fc-empty-arr", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user", "run command", testkit.TimeEarlyS1),
			testjsonl.CodexFunctionCallFieldsJSON("exec_command", []any{}, `{"cmd":"echo hello"}`, testkit.TimeEarlyS5),
		)
		sess, msgs := runCodexParserTest(t, "test.jsonl", content, false)
		assert.Equal(t, "codex:fc-empty-arr", sess.ID)
		assert.Len(t, msgs, 2)
		assert.Equal(t, "[Bash]\n$ echo hello", msgs[1].Content)
	})
}

func TestParseCodexSession_InputJSON(t *testing.T) {
	t.Run("object arguments populates InputJSON", func(t *testing.T) {
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("ij-1", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user", "do it", testkit.TimeEarlyS1),
			testjsonl.CodexFunctionCallArgsJSON("shell_command", map[string]any{
				"cmd": "ls -la",
			}, testkit.TimeEarlyS5),
		)
		_, msgs := runCodexParserTest(t, "test.jsonl", content, false)
		parsertest.AssertToolCalls(t, msgs[1].ToolCalls, []parser.ParsedToolCall{{
			ToolName:  "shell_command",
			Category:  "Bash",
			InputJSON: `{"cmd":"ls -la"}`,
		}})
	})

	t.Run("string-encoded JSON arguments", func(t *testing.T) {
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("ij-2", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user", "do it", testkit.TimeEarlyS1),
			testjsonl.CodexFunctionCallArgsJSON("exec_command",
				`{"cmd":"rg foo","workdir":"/tmp"}`, testkit.TimeEarlyS5),
		)
		_, msgs := runCodexParserTest(t, "test.jsonl", content, false)
		parsertest.AssertToolCalls(t, msgs[1].ToolCalls, []parser.ParsedToolCall{{
			ToolName:  "exec_command",
			Category:  "Bash",
			InputJSON: `{"cmd":"rg foo","workdir":"/tmp"}`,
		}})
	})

	t.Run("non-JSON string arguments preserved", func(t *testing.T) {
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("ij-3", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user", "do it", testkit.TimeEarlyS1),
			testjsonl.CodexFunctionCallArgsJSON("shell_command",
				"echo hello world", testkit.TimeEarlyS5),
		)
		_, msgs := runCodexParserTest(t, "test.jsonl", content, false)
		assert.Equal(t, "echo hello world", msgs[1].ToolCalls[0].InputJSON)
	})

	t.Run("input field used when arguments empty", func(t *testing.T) {
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("ij-4", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user", "run", testkit.TimeEarlyS1),
			testjsonl.CodexFunctionCallFieldsJSON("exec_command",
				map[string]any{}, `{"cmd":"echo hi"}`, testkit.TimeEarlyS5),
		)
		_, msgs := runCodexParserTest(t, "test.jsonl", content, false)
		parsertest.AssertToolCalls(t, msgs[1].ToolCalls, []parser.ParsedToolCall{{
			ToolName:  "exec_command",
			Category:  "Bash",
			InputJSON: `{"cmd":"echo hi"}`,
		}})
	})

	t.Run("string-encoded empty JSON falls through to input", func(t *testing.T) {
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("ij-str-empty", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user", "run", testkit.TimeEarlyS1),
			testjsonl.CodexFunctionCallFieldsJSON("exec_command",
				`{}`, `{"cmd":"echo fallback"}`, testkit.TimeEarlyS5),
		)
		_, msgs := runCodexParserTest(t, "test.jsonl", content, false)
		parsertest.AssertToolCalls(t, msgs[1].ToolCalls, []parser.ParsedToolCall{{
			ToolName:  "exec_command",
			Category:  "Bash",
			InputJSON: `{"cmd":"echo fallback"}`,
		}})
	})

	t.Run("no arguments yields empty InputJSON", func(t *testing.T) {
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("ij-5", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user", "do it", testkit.TimeEarlyS1),
			testjsonl.CodexFunctionCallJSON("exec_command", "", testkit.TimeEarlyS5),
		)
		_, msgs := runCodexParserTest(t, "test.jsonl", content, false)
		assert.Empty(t, msgs[1].ToolCalls[0].InputJSON)
	})
}

func TestParseCodexSession_TurnContextModel(t *testing.T) {
	t.Run("model from turn_context applied to subsequent messages", func(t *testing.T) {
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("m-1", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexTurnContextJSON("gpt-5-codex", testkit.TimeEarlyS1),
			testjsonl.CodexMsgJSON("user", "hello", testkit.TimeEarlyS1),
			testjsonl.CodexMsgJSON("assistant", "hi there", testkit.TimeEarlyS5),
		)
		sess, msgs := runCodexParserTest(t, "test.jsonl", content, false)
		require.NotNil(t, sess)
		assert.Len(t, msgs, 2)
		assert.Equal(t, "gpt-5-codex", msgs[0].Model)
		assert.Equal(t, "gpt-5-codex", msgs[1].Model)
	})

	t.Run("model changes across turns", func(t *testing.T) {
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("m-2", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexTurnContextJSON("gpt-5-codex", testkit.TimeEarlyS1),
			testjsonl.CodexMsgJSON("user", "hello", testkit.TimeEarlyS1),
			testjsonl.CodexMsgJSON("assistant", "hi", testkit.TimeEarlyS5),
			testjsonl.CodexTurnContextJSON("o3-pro", testkit.TimeLate),
			testjsonl.CodexMsgJSON("user", "think harder", testkit.TimeLate),
			testjsonl.CodexMsgJSON("assistant", "deep thought", testkit.TimeLateS5),
		)
		_, msgs := runCodexParserTest(t, "test.jsonl", content, false)
		assert.Len(t, msgs, 4)
		assert.Equal(t, "gpt-5-codex", msgs[0].Model)
		assert.Equal(t, "gpt-5-codex", msgs[1].Model)
		assert.Equal(t, "o3-pro", msgs[2].Model)
		assert.Equal(t, "o3-pro", msgs[3].Model)
	})

	t.Run("empty model in turn_context clears previous model", func(t *testing.T) {
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("m-4", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexTurnContextJSON("gpt-5-codex", testkit.TimeEarlyS1),
			testjsonl.CodexMsgJSON("user", "hello", testkit.TimeEarlyS1),
			testjsonl.CodexMsgJSON("assistant", "hi", testkit.TimeEarlyS5),
			testjsonl.CodexTurnContextJSON("", testkit.TimeLate),
			testjsonl.CodexMsgJSON("user", "follow up", testkit.TimeLate),
			testjsonl.CodexMsgJSON("assistant", "reply", testkit.TimeLateS5),
		)
		_, msgs := runCodexParserTest(t, "test.jsonl", content, false)
		assert.Len(t, msgs, 4)
		assert.Equal(t, "gpt-5-codex", msgs[0].Model)
		assert.Equal(t, "gpt-5-codex", msgs[1].Model)
		assert.Empty(t, msgs[2].Model)
		assert.Empty(t, msgs[3].Model)
	})

	t.Run("no turn_context leaves model empty", func(t *testing.T) {
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("m-3", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user", "hello", testkit.TimeEarlyS1),
			testjsonl.CodexMsgJSON("assistant", "hi", testkit.TimeEarlyS5),
		)
		_, msgs := runCodexParserTest(t, "test.jsonl", content, false)
		assert.Len(t, msgs, 2)
		assert.Empty(t, msgs[0].Model)
		assert.Empty(t, msgs[1].Model)
	})
}

func TestParseCodexSession_TokenUsage(t *testing.T) {
	t.Run("token_count attached to assistant message", func(t *testing.T) {
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("tu-1", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexTurnContextJSON("gpt-5.4", testkit.TimeEarlyS1),
			testjsonl.CodexMsgJSON("user", "hello", testkit.TimeEarlyS1),
			testjsonl.CodexMsgJSON("assistant", "hi there", testkit.TimeEarlyS5),
			testjsonl.CodexTokenCountJSON(testkit.TimeEarlyS5, 10000, 500, 6000),
		)
		sess, msgs := runCodexParserTest(t, "test.jsonl", content, false)
		require.NotNil(t, sess)
		require.Len(t, msgs, 2)

		// User message has no usage.
		assert.Empty(t, msgs[0].TokenUsage)

		// Assistant message has normalized usage. Codex reports
		// input_tokens=10000 as the full input (cached included);
		// after normalization the stored input_tokens is the
		// uncached remainder (10000-6000=4000).
		assert.Equal(t, `{"cache_read_input_tokens":6000,"input_tokens":4000,"output_tokens":500}`,
			string(msgs[1].TokenUsage),
		)
		assert.Equal(t, 500, msgs[1].OutputTokens)
		assert.Equal(t, 10000, msgs[1].ContextTokens) // 4000+6000
		assert.True(t, msgs[1].HasOutputTokens)
		assert.True(t, msgs[1].HasContextTokens)

		// Session-level accumulation.
		assert.True(t, sess.HasTotalOutputTokens)
		assert.Equal(t, 500, sess.TotalOutputTokens)
		assert.True(t, sess.HasPeakContextTokens)
		assert.Equal(t, 10000, sess.PeakContextTokens)
	})

	t.Run("cache writes split from uncached input", func(t *testing.T) {
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("tu-cw-1", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexTurnContextJSON("gpt-5.6-luna", testkit.TimeEarlyS1),
			testjsonl.CodexMsgJSON("user", "hello", testkit.TimeEarlyS1),
			testjsonl.CodexMsgJSON("assistant", "hi there", testkit.TimeEarlyS5),
			testjsonl.CodexTokenCountWithCacheWriteJSON(testkit.TimeEarlyS5, 100000, 10000, 40000, 60000),
		)
		sess, msgs := runCodexParserTest(t, "test.jsonl", content, false)
		require.NotNil(t, sess)
		require.Len(t, msgs, 2)

		// Codex counts writes inside input_tokens: 100000 = 40000 read + 60000 written.
		assert.Equal(t, `{"cache_creation_input_tokens":60000,"cache_read_input_tokens":40000,"input_tokens":0,"output_tokens":10000}`,
			string(msgs[1].TokenUsage),
		)
		assert.Equal(t, 10000, msgs[1].OutputTokens)
		assert.Equal(t, 100000, msgs[1].ContextTokens)
		assert.True(t, msgs[1].HasContextTokens)
		assert.Equal(t, 100000, sess.PeakContextTokens)
	})

	t.Run("zero cache write keeps base shape", func(t *testing.T) {
		tokenCount := `{"type":"event_msg","timestamp":"` + testkit.TimeEarlyS5 + `","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":21052,"cached_input_tokens":11520,"cache_write_input_tokens":0,"output_tokens":50,"reasoning_output_tokens":0,"total_tokens":21102}}}}`
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("tu-cw-2", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexTurnContextJSON("gpt-5.6-luna", testkit.TimeEarlyS1),
			testjsonl.CodexMsgJSON("user", "hello", testkit.TimeEarlyS1),
			testjsonl.CodexMsgJSON("assistant", "hi there", testkit.TimeEarlyS5),
			tokenCount,
		)
		_, msgs := runCodexParserTest(t, "test.jsonl", content, false)
		require.Len(t, msgs, 2)
		assert.Equal(t, `{"cache_read_input_tokens":11520,"input_tokens":9532,"output_tokens":50}`,
			string(msgs[1].TokenUsage),
		)
		assert.Equal(t, 21052, msgs[1].ContextTokens)
		assert.Equal(t, 50, msgs[1].OutputTokens)
	})

	t.Run("cache write clamped to uncached input", func(t *testing.T) {
		tests := []struct {
			name       string
			cacheWrite int
			want       string
		}{
			{"write above uncached input", 90, `{"cache_creation_input_tokens":60,"cache_read_input_tokens":40,"input_tokens":0,"output_tokens":10}`},
			{"negative write", -5, `{"cache_read_input_tokens":40,"input_tokens":60,"output_tokens":10}`},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				content := testjsonl.JoinJSONL(
					testjsonl.CodexSessionMetaJSON("tu-cw-3", "/tmp", "user", testkit.TimeEarly),
					testjsonl.CodexTurnContextJSON("gpt-5.6-luna", testkit.TimeEarlyS1),
					testjsonl.CodexMsgJSON("user", "hello", testkit.TimeEarlyS1),
					testjsonl.CodexMsgJSON("assistant", "hi there", testkit.TimeEarlyS5),
					testjsonl.CodexTokenCountWithCacheWriteJSON(testkit.TimeEarlyS5, 100, 10, 40, tt.cacheWrite),
				)
				_, msgs := runCodexParserTest(t, "test.jsonl", content, false)
				require.Len(t, msgs, 2)
				assert.Equal(t, tt.want, string(msgs[1].TokenUsage))
				assert.Equal(t, 100, msgs[1].ContextTokens)
			})
		}
	})

	t.Run("duplicate token_count events deduplicated", func(t *testing.T) {
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("tu-2", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexTurnContextJSON("gpt-5.4", testkit.TimeEarlyS1),
			testjsonl.CodexMsgJSON("user", "hello", testkit.TimeEarlyS1),
			testjsonl.CodexMsgJSON("assistant", "hi", testkit.TimeEarlyS5),
			testjsonl.CodexTokenCountJSON(testkit.TimeEarlyS5, 10000, 500, 6000),
			// Streaming duplicates.
			testjsonl.CodexTokenCountJSON(testkit.TimeEarlyS5, 10000, 500, 6000),
			testjsonl.CodexTokenCountJSON(testkit.TimeEarlyS5, 10000, 500, 6000),
		)
		_, msgs := runCodexParserTest(t, "test.jsonl", content, false)
		require.Len(t, msgs, 2)
		assert.NotEmpty(t, msgs[1].TokenUsage)
		assert.Equal(t, 500, msgs[1].OutputTokens)
	})

	t.Run("multiple turns get separate usage", func(t *testing.T) {
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("tu-3", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexTurnContextJSON("gpt-5.4", testkit.TimeEarlyS1),
			testjsonl.CodexMsgJSON("user", "hello", testkit.TimeEarlyS1),
			testjsonl.CodexMsgJSON("assistant", "hi", testkit.TimeEarlyS5),
			testjsonl.CodexTokenCountJSON(testkit.TimeEarlyS5, 10000, 500, 6000),
			testjsonl.CodexMsgJSON("user", "think more", testkit.TimeLate),
			testjsonl.CodexMsgJSON("assistant", "deep thought", testkit.TimeLateS5),
			testjsonl.CodexTokenCountJSON(testkit.TimeLateS5, 20000, 800, 12000),
		)
		sess, msgs := runCodexParserTest(t, "test.jsonl", content, false)
		require.Len(t, msgs, 4)

		// First assistant msg (10000 total, 6000 cached).
		assert.Equal(t, 500, msgs[1].OutputTokens)
		assert.Equal(t, 10000, msgs[1].ContextTokens)

		// Second assistant msg (20000 total, 12000 cached).
		assert.Equal(t, 800, msgs[3].OutputTokens)
		assert.Equal(t, 20000, msgs[3].ContextTokens)

		// Session totals.
		assert.Equal(t, 1300, sess.TotalOutputTokens)
		assert.Equal(t, 20000, sess.PeakContextTokens)
	})

	t.Run("multiple API calls in one turn", func(t *testing.T) {
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("tu-5", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexTurnContextJSON("gpt-5.4", testkit.TimeEarlyS1),
			testjsonl.CodexMsgJSON("user", "do stuff", testkit.TimeEarlyS1),
			// First API call: assistant + function call.
			testjsonl.CodexMsgJSON("assistant", "let me check", testkit.TimeEarlyS5),
			testjsonl.CodexFunctionCallJSON("exec_command", "ls", testkit.TimeEarlyS5),
			testjsonl.CodexTokenCountJSON(testkit.TimeEarlyS5, 10000, 300, 6000),
			// Second API call after tool output.
			testjsonl.CodexMsgJSON("assistant", "here is the result", testkit.TimeLate),
			testjsonl.CodexTokenCountJSON(testkit.TimeLate, 15000, 400, 10000),
		)
		_, msgs := runCodexParserTest(t, "test.jsonl", content, false)

		// First token_count attaches to function_call (last
		// assistant msg before it).
		assert.Equal(t, 300, msgs[2].OutputTokens)
		assert.Empty(t, msgs[1].TokenUsage)

		// Second token_count attaches to second assistant msg.
		assert.Equal(t, 400, msgs[3].OutputTokens)
	})

	t.Run("no token_count leaves usage empty", func(t *testing.T) {
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("tu-4", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user", "hello", testkit.TimeEarlyS1),
			testjsonl.CodexMsgJSON("assistant", "hi", testkit.TimeEarlyS5),
		)
		_, msgs := runCodexParserTest(t, "test.jsonl", content, false)
		require.Len(t, msgs, 2)
		assert.Empty(t, msgs[1].TokenUsage)
		assert.Equal(t, 0, msgs[1].OutputTokens)
	})
}

// testUUIDv7 builds a syntactically valid UUIDv7 whose embedded
// timestamp is the given unix-millisecond value.
func testUUIDv7(ms int64, seq byte) string {
	h := fmt.Sprintf("%012x", ms)
	return fmt.Sprintf(
		"%s-%s-7000-8000-0000000000%02x", h[:8], h[8:12], seq,
	)
}

func TestParseCodexSession_ForkedSessionSkipsReplayedHistory(t *testing.T) {
	// `codex fork` replays the parent's history — its session_meta,
	// turns, messages and token_count events — into the top of the new
	// rollout with re-stamped envelope timestamps, so the same usage
	// lives in two files and was counted twice (#643). The referenced
	// parent's ordered turn ids locate the replay/genuine boundary
	// without assigning chronological meaning to an identifier.
	forkCreatedMs := time.Date(2024, 1, 1, 10, 0, 0, 0, time.UTC).UnixMilli() // == TimeEarly
	forkID := testUUIDv7(forkCreatedMs, 1)
	parentID := testUUIDv7(forkCreatedMs-7200_000, 0)
	parentTurnID := testUUIDv7(forkCreatedMs-3600_000, 2)
	genuineTurnID := testUUIDv7(forkCreatedMs+1000, 3)
	root := t.TempDir()
	parent := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(parentID, "/tmp", "user", testkit.TimeEarly),
		testjsonl.CodexTurnContextWithIDJSON("gpt-5.4", parentTurnID, testkit.TimeEarly),
		testjsonl.CodexTurnContextJSON("gpt-5.3", testkit.TimeEarly),
	)
	require.NoError(t, os.WriteFile(
		filepath.Join(root, "rollout-2024-01-01T08-00-00-"+parentID+".jsonl"),
		[]byte(parent), 0o600,
	))
	parse := func(t *testing.T, content string) (*parser.ParsedSession, []parser.ParsedMessage) {
		t.Helper()
		path := filepath.Join(root, strings.ReplaceAll(t.Name(), "/", "-")+"-fork.jsonl")
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
		sess, msgs, err := newCodexTestProvider(t, root).parseSession(
			path, "local", false,
		)
		require.NoError(t, err)
		return sess, msgs
	}

	t.Run("replayed history is dropped, genuine turns kept", func(t *testing.T) {
		content := testjsonl.JoinJSONL(
			testjsonl.CodexForkedSessionMetaJSON(forkID, parentID, "/tmp", "user", testkit.TimeEarly),
			// Replayed parent history (all re-stamped at fork creation):
			testjsonl.CodexSessionMetaJSON(parentID, "/other-project", "user", testkit.TimeEarly),
			testjsonl.CodexTurnContextWithIDJSON("gpt-5.4", parentTurnID, testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user", "replayed question", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("assistant", "replayed answer", testkit.TimeEarly),
			testjsonl.CodexTokenCountJSON(testkit.TimeEarly, 50_000, 9_000, 0),
			// A replayed turn from before Codex stamped turn ids:
			testjsonl.CodexTurnContextJSON("gpt-5.3", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("assistant", "older replayed answer", testkit.TimeEarly),
			// The fork's own first turn:
			testjsonl.CodexTurnContextWithIDJSON("gpt-5.5", genuineTurnID, testkit.TimeEarlyS1),
			testjsonl.CodexMsgJSON("user", "genuine question", testkit.TimeEarlyS1),
			testjsonl.CodexMsgJSON("assistant", "genuine answer", testkit.TimeEarlyS5),
			testjsonl.CodexTokenCountJSON(testkit.TimeEarlyS5, 10_000, 500, 6_000),
		)
		sess, msgs := parse(t, content)
		require.NotNil(t, sess)

		// The fork keeps its own identity — the replayed parent
		// session_meta must not overwrite the id.
		assert.Equal(t, "codex:"+forkID, sess.ID)

		require.Len(t, msgs, 2)
		assert.Equal(t, "genuine question", msgs[0].Content)
		assert.Equal(t, "genuine answer", msgs[1].Content)
		assert.Equal(t, "gpt-5.5", msgs[1].Model)

		// Usage comes only from the genuine turn: 9,000 replayed
		// output tokens must not be re-billed to the fork.
		assert.Equal(t, 500, sess.TotalOutputTokens)
		assert.Equal(t, 10_000, sess.PeakContextTokens)
	})

	t.Run("fork with no genuine turns yields no messages", func(t *testing.T) {
		content := testjsonl.JoinJSONL(
			testjsonl.CodexForkedSessionMetaJSON(forkID, parentID, "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexSessionMetaJSON(parentID, "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexTurnContextWithIDJSON("gpt-5.4", parentTurnID, testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user", "replayed question", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("assistant", "replayed answer", testkit.TimeEarly),
			testjsonl.CodexTokenCountJSON(testkit.TimeEarly, 50_000, 9_000, 0),
		)
		sess, msgs := parse(t, content)
		require.NotNil(t, sess)
		assert.Equal(t, "codex:"+forkID, sess.ID)
		assert.Empty(t, msgs)
		assert.Equal(t, 0, sess.TotalOutputTokens)
	})

	t.Run("fork id shape does not affect the boundary", func(t *testing.T) {
		content := testjsonl.JoinJSONL(
			testjsonl.CodexForkedSessionMetaJSON("fork-plain-1", parentID, "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexSessionMetaJSON(parentID, "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexTurnContextWithIDJSON("gpt-5.4", parentTurnID, testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user", "replayed question", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("assistant", "replayed answer", testkit.TimeEarly),
			testjsonl.CodexTokenCountJSON(testkit.TimeEarly, 50_000, 9_000, 0),
			testjsonl.CodexTurnContextWithIDJSON("gpt-5.5", genuineTurnID, testkit.TimeEarlyS1),
			testjsonl.CodexMsgJSON("user", "genuine question", testkit.TimeEarlyS1),
			testjsonl.CodexMsgJSON("assistant", "genuine answer", testkit.TimeEarlyS5),
			testjsonl.CodexTokenCountJSON(testkit.TimeEarlyS5, 10_000, 500, 6_000),
		)
		sess, msgs := parse(t, content)
		require.NotNil(t, sess)
		assert.Equal(t, "codex:fork-plain-1", sess.ID)
		require.Len(t, msgs, 2)
		assert.Equal(t, "genuine question", msgs[0].Content)
		assert.Equal(t, 500, sess.TotalOutputTokens)
	})

	t.Run("child turn id absent from parent opens the gate", func(t *testing.T) {
		content := testjsonl.JoinJSONL(
			testjsonl.CodexForkedSessionMetaJSON(forkID, parentID, "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexTurnContextWithIDJSON("gpt-5.5", "not-a-uuid", testkit.TimeEarlyS1),
			testjsonl.CodexMsgJSON("user", "kept question", testkit.TimeEarlyS1),
			testjsonl.CodexMsgJSON("assistant", "kept answer", testkit.TimeEarlyS5),
		)
		_, msgs := parse(t, content)
		require.Len(t, msgs, 2)
		assert.Equal(t, "kept question", msgs[0].Content)
	})

	t.Run("non-forked sessions are untouched", func(t *testing.T) {
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("plain-1", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexTurnContextJSON("gpt-5.4", testkit.TimeEarlyS1),
			testjsonl.CodexMsgJSON("user", "hello", testkit.TimeEarlyS1),
			testjsonl.CodexMsgJSON("assistant", "hi", testkit.TimeEarlyS5),
			testjsonl.CodexTokenCountJSON(testkit.TimeEarlyS5, 10_000, 500, 6_000),
		)
		sess, msgs := runCodexParserTest(t, "plain.jsonl", content, false)
		require.NotNil(t, sess)
		assert.Equal(t, "codex:plain-1", sess.ID)
		require.Len(t, msgs, 2)
		assert.Equal(t, 500, sess.TotalOutputTokens)
	})
}

func TestParseCodexSessionForkLineage(t *testing.T) {
	const (
		parentID = "a1000000-0000-4000-8000-000000000001"
		childID  = "a1000000-0000-4000-8000-000000000002"
	)
	root := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(root, "rollout-2026-01-10T10-00-00-"+parentID+".jsonl"),
		[]byte(testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON(parentID, "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexTurnContextWithIDJSON("gpt-5", "parent-turn", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user", "parent question", testkit.TimeEarly),
		)), 0o600,
	))
	forkMeta := testjsonl.CodexForkedSessionMetaJSON(childID, parentID, "/tmp", "user", testkit.TimeEarly)
	subagentFork := testjsonl.CodexSessionMetaWithFieldsJSON(childID, "/tmp", "user", testkit.TimeEarly, map[string]any{
		"forked_from_id": parentID,
		"source": map[string]any{"subagent": map[string]any{
			"thread_spawn": map[string]any{"parent_thread_id": "spawner"},
		}},
	})
	tests := []struct {
		name         string
		meta         string
		wantParent   string
		wantRelation parser.RelationshipType
	}{
		{"ordinary fork links its source thread", forkMeta, "codex:" + parentID, parser.RelFork},
		{"subagent parent wins over fork source", subagentFork, "codex:spawner", parser.RelSubagent},
		{"plain session has no parent", testjsonl.CodexSessionMetaJSON(childID, "/tmp", "user", testkit.TimeEarly), "", parser.RelNone},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(root, "rollout-2026-01-10T10-00-01-"+childID+".jsonl")
			require.NoError(t, os.WriteFile(path, []byte(testjsonl.JoinJSONL(
				tt.meta,
				testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", testkit.TimeEarlyS1),
				testjsonl.CodexMsgJSON("user", "child question", testkit.TimeEarlyS1),
				testjsonl.CodexMsgJSON("assistant", "child answer", testkit.TimeEarlyS5),
			)), 0o600))
			sess, msgs, err := newCodexTestProvider(t, root).parseSession(path, "local", false)
			require.NoError(t, err)
			require.NotNil(t, sess)
			assert.Equal(t, "codex:"+childID, sess.ID)
			assert.Equal(t, tt.wantParent, sess.ParentSessionID)
			assert.Equal(t, tt.wantRelation, sess.RelationshipType)
			require.Len(t, msgs, 2)
			assert.Equal(t, "child question", msgs[0].Content)
			assert.Equal(t, "child answer", msgs[1].Content)
		})
	}
}

func TestParseCodexSessionWithCursorActiveForkGateNeverPersistsCheckpoint(
	t *testing.T,
) {
	forkCreatedMs := time.Date(2024, 1, 1, 10, 0, 0, 0, time.UTC).UnixMilli()
	forkID := testUUIDv7(forkCreatedMs, 1)
	parentID := testUUIDv7(forkCreatedMs-7200_000, 0)
	parentTurnID := testUUIDv7(forkCreatedMs-3600_000, 2)
	root := t.TempDir()
	parent := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(parentID, "/tmp", "user", testkit.TimeEarly),
		testjsonl.CodexTurnContextWithIDJSON("gpt-5.4", parentTurnID, testkit.TimeEarly),
	)
	require.NoError(t, os.WriteFile(
		filepath.Join(root, "rollout-2024-01-01T08-00-00-"+parentID+".jsonl"),
		[]byte(parent), 0o600,
	))

	// The fork ends while the replay gate is still open: only the copied
	// parent meta and a replayed parent turn have arrived so far. Such a
	// snapshot must not persist a resume cursor, or a later append would
	// import the remaining replayed parent records as child content.
	content := testjsonl.JoinJSONL(
		testjsonl.CodexForkedSessionMetaJSON(
			forkID, parentID, "/tmp", "user", testkit.TimeEarly,
		),
		testjsonl.CodexSessionMetaJSON(parentID, "/tmp", "user", testkit.TimeEarly),
		testjsonl.CodexTurnContextWithIDJSON(
			"gpt-5.4", parentTurnID, testkit.TimeEarly,
		),
	)
	path := filepath.Join(
		root, "rollout-2024-01-01T10-00-00-"+forkID+".jsonl",
	)
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

	provider := newCodexTestProvider(t, root)
	source := requireCodexProviderSource(t, provider, forkID)
	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source: source,
	})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	assert.Empty(t, outcome.Results[0].Result.Checkpoint,
		"a snapshot ending inside replayed parent history must not "+
			"persist a checkpoint")
}

func TestParseCodexSession_ForkBoundaryTreatsTurnIDsAsOpaque(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	parentID := "019fc451-42d5-7dc1-9186-e6e41a43461d"
	childID := "019ff37b-7bda-76c0-9120-81a7ffc8cf19"
	parentTurnID := "bba37251-227f-4546-9246-8dc55d47907e"
	childTurnID := "child-owned-turn"
	parent := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(parentID, "/tmp", "user", testkit.TimeEarly),
		testjsonl.CodexTurnContextWithIDJSON("gpt-5.4", parentTurnID, testkit.TimeEarly),
		testjsonl.CodexMsgJSON("user", "parent question", testkit.TimeEarly),
		testjsonl.CodexMsgJSON("assistant", "parent answer", testkit.TimeEarly),
		testjsonl.CodexTokenCountJSON(testkit.TimeEarly, 50_000, 9_000, 0),
	)
	parentPath := filepath.Join(
		root,
		"rollout-2024-01-01T09-00-00-"+parentID+".jsonl",
	)
	require.NoError(t, os.WriteFile(parentPath, []byte(parent), 0o600))

	child := testjsonl.JoinJSONL(
		testjsonl.CodexForkedSessionMetaJSON(
			childID, parentID, "/tmp", "user", testkit.TimeEarly,
		),
		testjsonl.CodexSessionMetaJSON(parentID, "/tmp", "user", testkit.TimeEarly),
		testjsonl.CodexTurnContextWithIDJSON("gpt-5.4", parentTurnID, testkit.TimeEarly),
		testjsonl.CodexMsgJSON("user", "replayed parent question", testkit.TimeEarly),
		testjsonl.CodexMsgJSON("assistant", "replayed parent answer", testkit.TimeEarly),
		testjsonl.CodexTokenCountJSON(testkit.TimeEarly, 50_000, 9_000, 0),
		testjsonl.CodexTurnContextWithIDJSON("gpt-5.5", childTurnID, testkit.TimeEarlyS1),
		testjsonl.CodexMsgJSON("user", "genuine child task", testkit.TimeEarlyS1),
		testjsonl.CodexMsgJSON("assistant", "genuine child answer", testkit.TimeEarlyS5),
		testjsonl.CodexTokenCountJSON(testkit.TimeEarlyS5, 10_000, 500, 6_000),
	)
	childPath := filepath.Join(
		root,
		"rollout-2024-01-01T10-00-00-"+childID+".jsonl",
	)
	require.NoError(t, os.WriteFile(childPath, []byte(child), 0o600))

	sess, msgs, err := newCodexTestProvider(t, root).parseSession(
		childPath, "local", false,
	)
	require.NoError(t, err)
	require.NotNil(t, sess)
	require.Len(t, msgs, 2)
	assert.Equal(t, "genuine child task", msgs[0].Content)
	assert.Equal(t, "genuine child answer", msgs[1].Content)
	assert.Equal(t, 500, sess.TotalOutputTokens)
}

func TestParseCodexSession_SubagentSessionSkipsReplayedHistory(t *testing.T) {
	childCreatedMs := time.Date(2024, 1, 1, 10, 0, 0, 0, time.UTC).UnixMilli()
	childID := testUUIDv7(childCreatedMs, 1)
	parentID := testUUIDv7(childCreatedMs-3600_000, 2)
	parentTurnID := testUUIDv7(childCreatedMs-1800_000, 3)
	childTurnID := testUUIDv7(childCreatedMs+1000, 4)
	root := t.TempDir()
	parent := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(parentID, "/tmp/project", "user", testkit.TimeEarly),
		testjsonl.CodexTurnContextWithIDJSON("gpt-5.4", parentTurnID, testkit.TimeEarly),
	)
	parentPath := filepath.Join(
		root, "rollout-2024-01-01T08-00-00-"+parentID+".jsonl",
	)
	require.NoError(t, os.WriteFile(parentPath, []byte(parent), 0o600))

	tests := []struct {
		name string
		meta string
	}{
		{
			name: "current nested parent metadata",
			meta: testjsonl.CodexSubagentSessionMetaJSON(
				childID, parentID, "/tmp/project", "user", testkit.TimeEarly,
			),
		},
		{
			name: "legacy top-level parent metadata",
			meta: fmt.Sprintf(
				`{"timestamp":%q,"type":"session_meta","payload":{"id":%q,"cwd":"/tmp/project","thread_source":"subagent","parent_thread_id":%q}}`,
				testkit.TimeEarly, childID, parentID,
			),
		},
		{
			name: "guardian source metadata",
			meta: testjsonl.CodexSubagentSessionMetaVariantJSON(
				"guardian_review", map[string]any{"other": "guardian"},
				childID, parentID, "/tmp/project", "user", testkit.TimeEarly,
			),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			content := testjsonl.JoinJSONL(
				tt.meta,
				// Codex copies and re-stamps the parent's transcript at
				// subagent creation, including its usage events.
				testjsonl.CodexSessionMetaJSON(
					parentID, "/tmp/project", "user", testkit.TimeEarly,
				),
				testjsonl.CodexTurnContextWithIDJSON(
					"gpt-5.4", parentTurnID, testkit.TimeEarly,
				),
				testjsonl.CodexMsgJSON(
					"user", "replayed parent question", testkit.TimeEarly,
				),
				testjsonl.CodexMsgJSON(
					"assistant", "replayed parent answer", testkit.TimeEarly,
				),
				testjsonl.CodexTokenCountJSON(
					testkit.TimeEarly, 50_000, 9_000, 0,
				),
				// The child's first turn marks the end of the copied prefix.
				testjsonl.CodexTurnContextWithIDJSON(
					"gpt-5.5", childTurnID, testkit.TimeEarlyS1,
				),
				testjsonl.CodexMsgJSON(
					"user", "genuine child task", testkit.TimeEarlyS1,
				),
				testjsonl.CodexMsgJSON(
					"assistant", "genuine child answer", testkit.TimeEarlyS5,
				),
				testjsonl.CodexTokenCountJSON(
					testkit.TimeEarlyS5, 10_000, 500, 6_000,
				),
			)

			path := filepath.Join(
				root,
				strings.ReplaceAll(t.Name(), "/", "-")+"-"+childID+".jsonl",
			)
			require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
			sess, msgs, err := newCodexTestProvider(t, root).parseSession(
				path, "local", false,
			)
			require.NoError(t, err)
			require.NotNil(t, sess)
			assert.Equal(t, "codex:"+childID, sess.ID)
			assert.Equal(t, "codex:"+parentID, sess.ParentSessionID)
			require.Len(t, msgs, 2)
			assert.Equal(t, "genuine child task", msgs[0].Content)
			assert.Equal(t, "genuine child answer", msgs[1].Content)
			assert.Equal(t, 500, sess.TotalOutputTokens)
			assert.Equal(t, 10_000, sess.PeakContextTokens)
		})
	}
}

// TestParseCodexSessionFrom_ForkReplaySpansOffset covers the
// incremental case of the fork replay gate (#643): a sync boundary
// lands inside the replayed parent history, so the rest of the replay
// arrives via ParseCodexSessionFrom. The incremental parser must
// restore the still-active gate from the prefix and keep suppressing
// the replay until the fork's first genuine turn.
func TestParseCodexSessionFrom_ForkReplaySpansOffset(t *testing.T) {
	t.Parallel()

	forkCreatedMs := time.Date(2024, 1, 1, 10, 0, 0, 0, time.UTC).UnixMilli() // == TimeEarly
	forkID := testUUIDv7(forkCreatedMs, 1)
	parentID := testUUIDv7(forkCreatedMs-7200_000, 0)
	parentTurnID := testUUIDv7(forkCreatedMs-3600_000, 2)
	genuineTurnID := testUUIDv7(forkCreatedMs+1000, 3)
	root := t.TempDir()
	parent := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(parentID, "/tmp", "user", testkit.TimeEarly),
		testjsonl.CodexTurnContextWithIDJSON("gpt-5.4", parentTurnID, testkit.TimeEarly),
	)
	parentPath := filepath.Join(
		root, "rollout-2024-01-01T08-00-00-"+parentID+".jsonl",
	)
	require.NoError(t, os.WriteFile(parentPath, []byte(parent), 0o600))

	// The initial sync sees only part of the replayed parent history.
	initial := testjsonl.JoinJSONL(
		testjsonl.CodexForkedSessionMetaJSON(forkID, parentID, "/tmp", "user", testkit.TimeEarly),
		testjsonl.CodexSessionMetaJSON(parentID, "/tmp", "user", testkit.TimeEarly),
		testjsonl.CodexTurnContextWithIDJSON("gpt-5.4", parentTurnID, testkit.TimeEarly),
		testjsonl.CodexMsgJSON("user", "replayed question", testkit.TimeEarly),
	)
	path := filepath.Join(root, "rollout-2024-01-01T10-00-00-"+forkID+".jsonl")
	require.NoError(t, os.WriteFile(path, []byte(initial), 0o600))
	provider := newCodexTestProvider(t, root)

	sess, msgs, err := provider.parseSession(path, "local", false)
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, "codex:"+forkID, sess.ID)
	require.Empty(t, msgs, "replayed prefix must not produce messages")

	info, err := os.Stat(path)
	require.NoError(t, err)
	offset := info.Size()

	// The rest of the replay plus the fork's first genuine turn
	// arrive after the sync boundary.
	appended := testjsonl.JoinJSONL(
		testjsonl.CodexMsgJSON("assistant", "replayed answer", testkit.TimeEarly),
		testjsonl.CodexTokenCountJSON(testkit.TimeEarly, 50_000, 9_000, 0),
		testjsonl.CodexTurnContextWithIDJSON("gpt-5.5", genuineTurnID, testkit.TimeEarlyS1),
		testjsonl.CodexMsgJSON("user", "genuine question", testkit.TimeEarlyS1),
		testjsonl.CodexMsgJSON("assistant", "genuine answer", testkit.TimeEarlyS5),
		testjsonl.CodexTokenCountJSON(testkit.TimeEarlyS5, 10_000, 500, 6_000),
	)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(appended)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	newMsgs, _, _, err := provider.parseSessionFrom(t.Context(), path, offset, 0, false)
	require.NoError(t, err)

	// Only the genuine turn survives; the replayed assistant answer
	// and its 9,000 output tokens stay suppressed.
	require.Len(t, newMsgs, 2)
	assert.Equal(t, "genuine question", newMsgs[0].Content)
	assert.Equal(t, "genuine answer", newMsgs[1].Content)
	assert.Equal(t, "gpt-5.5", newMsgs[1].Model)
	assert.Equal(t, 500, newMsgs[1].OutputTokens)
}

func TestParseCodexSessionFrom_ForkReplayOpaqueTurnSpansOffset(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	parentID := "019fc451-42d5-7dc1-9186-e6e41a43461d"
	childID := "019ff37b-7bda-76c0-9120-81a7ffc8cf19"
	parentTurnID := "bba37251-227f-4546-9246-8dc55d47907e"
	childTurnID := "child-owned-turn"
	parent := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(parentID, "/tmp", "user", testkit.TimeEarly),
		testjsonl.CodexTurnContextWithIDJSON("gpt-5.4", parentTurnID, testkit.TimeEarly),
	)
	parentPath := filepath.Join(
		root, "rollout-2024-01-01T08-00-00-"+parentID+".jsonl",
	)
	require.NoError(t, os.WriteFile(parentPath, []byte(parent), 0o600))

	initial := testjsonl.JoinJSONL(
		testjsonl.CodexForkedSessionMetaJSON(
			childID, parentID, "/tmp", "user", testkit.TimeEarly,
		),
		testjsonl.CodexSessionMetaJSON(parentID, "/tmp", "user", testkit.TimeEarly),
	)
	childPath := filepath.Join(
		root, "rollout-2024-01-01T10-00-00-"+childID+".jsonl",
	)
	require.NoError(t, os.WriteFile(childPath, []byte(initial), 0o600))
	provider := newCodexTestProvider(t, root)

	sess, messages, err := provider.parseSession(childPath, "local", false)
	require.NoError(t, err)
	require.NotNil(t, sess)
	require.Empty(t, messages)
	offset := sess.File.Size

	appendCodexProviderContent(t, childPath, testjsonl.JoinJSONL(
		testjsonl.CodexTurnContextWithIDJSON("gpt-5.4", parentTurnID, testkit.TimeEarly),
		testjsonl.CodexMsgJSON("assistant", "replayed parent answer", testkit.TimeEarly),
		testjsonl.CodexTokenCountJSON(testkit.TimeEarly, 50_000, 9_000, 0),
		testjsonl.CodexTurnContextWithIDJSON("gpt-5.5", childTurnID, testkit.TimeEarlyS1),
		testjsonl.CodexMsgJSON("user", "genuine child task", testkit.TimeEarlyS1),
		testjsonl.CodexMsgJSON("assistant", "genuine child answer", testkit.TimeEarlyS5),
		testjsonl.CodexTokenCountJSON(testkit.TimeEarlyS5, 10_000, 500, 6_000),
	))

	newMessages, _, _, err := provider.parseSessionFrom(t.Context(),
		childPath, offset, 0, false,
	)
	require.NoError(t, err)
	require.Len(t, newMessages, 2)
	assert.Equal(t, "genuine child task", newMessages[0].Content)
	assert.Equal(t, 500, newMessages[1].OutputTokens)
}

func TestParseCodexSessionFrom_SubagentReplaySpansOffset(t *testing.T) {
	t.Parallel()

	childCreatedMs := time.Date(2024, 1, 1, 10, 0, 0, 0, time.UTC).UnixMilli()
	childID := testUUIDv7(childCreatedMs, 1)
	parentID := testUUIDv7(childCreatedMs-3600_000, 2)
	parentTurnID := testUUIDv7(childCreatedMs-1800_000, 3)
	childTurnID := testUUIDv7(childCreatedMs+1000, 4)
	root := t.TempDir()
	parent := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(parentID, "/tmp/project", "user", testkit.TimeEarly),
		testjsonl.CodexTurnContextWithIDJSON("gpt-5.4", parentTurnID, testkit.TimeEarly),
	)
	parentPath := filepath.Join(
		root, "rollout-2024-01-01T08-00-00-"+parentID+".jsonl",
	)
	require.NoError(t, os.WriteFile(parentPath, []byte(parent), 0o600))

	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSubagentSessionMetaJSON(
			childID, parentID, "/tmp/project", "user", testkit.TimeEarly,
		),
		testjsonl.CodexSessionMetaJSON(
			parentID, "/tmp/project", "user", testkit.TimeEarly,
		),
		testjsonl.CodexTurnContextWithIDJSON(
			"gpt-5.4", parentTurnID, testkit.TimeEarly,
		),
		testjsonl.CodexMsgJSON(
			"user", "replayed parent question", testkit.TimeEarly,
		),
	)
	path := filepath.Join(root, "rollout-2024-01-01T10-00-00-"+childID+".jsonl")
	require.NoError(t, os.WriteFile(path, []byte(initial), 0o600))
	provider := newCodexTestProvider(t, root)

	sess, msgs, err := provider.parseSession(path, "local", false)
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, "codex:"+childID, sess.ID)
	require.Empty(t, msgs)

	info, err := os.Stat(path)
	require.NoError(t, err)
	offset := info.Size()

	appended := testjsonl.JoinJSONL(
		testjsonl.CodexMsgJSON(
			"assistant", "replayed parent answer", testkit.TimeEarly,
		),
		testjsonl.CodexTokenCountJSON(
			testkit.TimeEarly, 50_000, 9_000, 0,
		),
		testjsonl.CodexTurnContextWithIDJSON(
			"gpt-5.5", childTurnID, testkit.TimeEarlyS1,
		),
		testjsonl.CodexMsgJSON(
			"user", "genuine child task", testkit.TimeEarlyS1,
		),
		testjsonl.CodexMsgJSON(
			"assistant", "genuine child answer", testkit.TimeEarlyS5,
		),
		testjsonl.CodexTokenCountJSON(
			testkit.TimeEarlyS5, 10_000, 500, 6_000,
		),
	)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(appended)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	newMsgs, _, _, err := provider.parseSessionFrom(t.Context(), path, offset, 0, false)
	require.NoError(t, err)
	require.Len(t, newMsgs, 2)
	assert.Equal(t, "genuine child task", newMsgs[0].Content)
	assert.Equal(t, "genuine child answer", newMsgs[1].Content)
	assert.Equal(t, 500, newMsgs[1].OutputTokens)
}

func TestCodexDirectSkill(t *testing.T) {
	read := func(id string) string {
		return testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", id, map[string]any{"cmd": "cd /r && cat skills/deploy-it/SKILL.md"}, testkit.TimeEarlyS5)
	}
	prompt := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON("abc", "/tmp", "user", testkit.TimeEarly),
		testjsonl.CodexMsgJSON("user", "$deploy-it please", testkit.TimeEarlyS1),
	)
	expansion := testjsonl.JoinJSONL(testjsonl.CodexMsgJSON("user", "<skill>\n<name>deploy-it</name>\n<path>/r/skills/deploy-it/SKILL.md</path>\nInstructions</skill>", testkit.TimeEarlyS1))
	content := prompt + expansion + testjsonl.JoinJSONL(
		read("first"),
		testjsonl.CodexMsgJSON("user", "Check again", testkit.TimeEarlyS5),
		read("second"),
	)
	sess, msgs := runCodexParserTest(t, "test.jsonl", content, false)
	require.Len(t, msgs, 4)
	assert.Equal(t, 2, sess.UserMessageCount)
	assert.Equal(t, "$deploy-it please", msgs[0].Content)
	assert.Equal(t, []parser.SkillInvocation{{SkillName: "deploy-it"}}, msgs[0].DirectSkills)
	require.Len(t, msgs[1].ToolCalls, 1)
	assert.Empty(t, msgs[1].ToolCalls[0].SkillName)
	require.Len(t, msgs[3].ToolCalls, 1)
	assert.Equal(t, "deploy-it", msgs[3].ToolCalls[0].SkillName)

	path := testkit.CreateFile(t, "tail.jsonl", content)
	for _, prefix := range []string{prompt, prompt + expansion} {
		_, _, _, err := parseCodexTestSessionFrom(t, path, int64(len(prefix)), 1, false)
		require.True(t, parser.IsIncrementalFullParseFallback(err))
		assert.Equal(t, "skill after stored prompt", parser.FullParseReason(err))
	}
}

func TestParseCodexSession_EdgeCases(t *testing.T) {
	t.Run("skips system messages", func(t *testing.T) {
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("abc", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user", "# AGENTS.md instructions\n<INSTRUCTIONS>some instructions</INSTRUCTIONS>", testkit.TimeEarlyS1),
			testjsonl.CodexMsgJSON("user", "<environment_context>stuff</environment_context>", "2024-01-01T10:00:02Z"),
			testjsonl.CodexMsgJSON("user", "<INSTRUCTIONS>ignore</INSTRUCTIONS>", "2024-01-01T10:00:03Z"),
			testjsonl.CodexMsgJSON("user", "Actual user message", "2024-01-01T10:00:04Z"),
		)
		sess, msgs := runCodexParserTest(t, "test.jsonl", content, false)
		require.NotNil(t, sess)
		assert.Len(t, msgs, 1)
		assert.Equal(t, "Actual user message", msgs[0].Content)
	})

	t.Run("strips recommended plugins from initial context", func(t *testing.T) {
		plugins := "<recommended_plugins>\n" +
			"Install Google Drive when useful.\n" +
			"</recommended_plugins>"
		initialContext := fmt.Sprintf(
			`{"timestamp":%q,"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":%q},{"type":"input_text","text":%q},{"type":"input_text","text":%q}]}}`,
			testkit.TimeEarlyS1,
			plugins,
			"# AGENTS.md instructions for /tmp/project\n\n<INSTRUCTIONS>\nrepo rules\n</INSTRUCTIONS>",
			"<environment_context>\n  <cwd>/tmp/project</cwd>\n</environment_context>",
		)
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("abc", "/tmp", "user", testkit.TimeEarly),
			initialContext,
			testjsonl.CodexMsgJSON("user", "Review the changes", testkit.TimeEarlyS5),
		)

		sess, msgs := runCodexParserTest(t, "test.jsonl", content, false)

		require.NotNil(t, sess)
		require.Len(t, msgs, 1)
		assert.Equal(t, "Review the changes", msgs[0].Content)
		assert.Equal(t, "Review the changes", sess.FirstMessage)
		assert.Equal(t, 1, sess.UserMessageCount)
	})

	t.Run("preserves prompt bundled with initial context", func(t *testing.T) {
		plugins := "<recommended_plugins>\n" +
			"Install Google Drive when useful.\n" +
			"</recommended_plugins>"
		initialContext := fmt.Sprintf(
			`{"timestamp":%q,"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":%q},{"type":"input_text","text":%q},{"type":"input_text","text":%q},{"type":"input_text","text":%q}]}}`,
			testkit.TimeEarlyS1,
			plugins,
			"# AGENTS.md instructions for /tmp/project\n\n<INSTRUCTIONS>\nrepo rules\n</INSTRUCTIONS>",
			"<environment_context>\n  <cwd>/tmp/project</cwd>\n</environment_context>",
			"Review the changes",
		)
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("abc", "/tmp", "user", testkit.TimeEarly),
			initialContext,
		)

		sess, msgs := runCodexParserTest(t, "test.jsonl", content, false)

		require.NotNil(t, sess)
		require.Len(t, msgs, 1)
		assert.Equal(t, "Review the changes", msgs[0].Content)
		assert.Equal(t, "Review the changes", sess.FirstMessage)
		assert.Equal(t, 1, sess.UserMessageCount)
	})

	t.Run("preserves prompt sharing a block with initial context", func(t *testing.T) {
		initialContext := fmt.Sprintf(
			`{"timestamp":%q,"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":%q}]}}`,
			testkit.TimeEarlyS1,
			"<recommended_plugins>\nplugin list\n</recommended_plugins>\n"+
				"# AGENTS.md instructions for /tmp/project\n\n"+
				"<INSTRUCTIONS>\nrepo rules\n</INSTRUCTIONS>\n\n"+
				"Review the changes",
		)
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("abc", "/tmp", "user", testkit.TimeEarly),
			initialContext,
		)

		sess, msgs := runCodexParserTest(t, "test.jsonl", content, false)

		require.NotNil(t, sess)
		require.Len(t, msgs, 1)
		assert.Equal(t, "Review the changes", msgs[0].Content)
		assert.Equal(t, "Review the changes", sess.FirstMessage)
		assert.Equal(t, 1, sess.UserMessageCount)
	})

	t.Run("preserves user prompt after recommended plugins", func(t *testing.T) {
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("abc", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexMsgJSON(
				"user",
				"<recommended_plugins>\nplugin list\n</recommended_plugins>\nFix the parser",
				testkit.TimeEarlyS1,
			),
			testjsonl.CodexMsgJSON(
				"user",
				"<recommended_plugins>later user text</recommended_plugins>",
				testkit.TimeEarlyS5,
			),
		)

		sess, msgs := runCodexParserTest(t, "test.jsonl", content, false)

		require.NotNil(t, sess)
		require.Len(t, msgs, 2)
		assert.Equal(t, "Fix the parser", msgs[0].Content)
		assert.Equal(t, "<recommended_plugins>later user text</recommended_plugins>", msgs[1].Content)
		assert.Equal(t, "Fix the parser", sess.FirstMessage)
		assert.Equal(t, 2, sess.UserMessageCount)
	})

	t.Run("finds recommended plugins after leading whitespace", func(t *testing.T) {
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("abc", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexMsgJSON(
				"user",
				"\n<recommended_plugins>plugin list</recommended_plugins>\nFix the parser",
				testkit.TimeEarlyS1,
			),
		)

		sess, msgs := runCodexParserTest(t, "test.jsonl", content, false)

		require.NotNil(t, sess)
		require.Len(t, msgs, 1)
		assert.Equal(t, "Fix the parser", msgs[0].Content)
	})

	// Codex injects skill template content as role=user JSONL
	// entries when the model invokes a skill. These look like
	// follow-up user turns to a naive count, which inflates
	// user_message_count past the single-turn classifier gate
	// and prevents automated sessions from being recognized.
	// Treat them as system content and drop from the message
	// list, the same way <environment_context> and similar
	// envelopes are handled.
	t.Run("skips skill template injections", func(t *testing.T) {
		skill := "<skill>\n  <name>roborev:fix</name>\n  <path>" +
			"/Users/wesm/.codex/skills/roborev-fix/SKILL.md</path>\n" +
			"---\nname: roborev:fix\n..."
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("abc", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user", "You are a code reviewer.", testkit.TimeEarlyS1),
			testjsonl.CodexMsgJSON("user", skill, "2024-01-01T10:00:02Z"),
			testjsonl.CodexMsgJSON("assistant", "OK", "2024-01-01T10:00:03Z"),
		)
		sess, msgs := runCodexParserTest(t, "test.jsonl", content, false)
		require.NotNil(t, sess)
		require.Len(t, msgs, 2)
		assert.Equal(t, "You are a code reviewer.", msgs[0].Content)
		assert.Equal(t, "OK", msgs[1].Content)
		assert.Equal(t, 1, sess.UserMessageCount,
			"skill injection must not count as a user turn")
	})

	// Codex /goal continuation turns are emitted as role=user JSONL
	// entries whose content is the harness-injected goal context, not
	// anything the user typed. Treat them as system content and drop
	// them from the transcript and user counts, the same way
	// <environment_context> and skill injections are handled. Match
	// the structured wrapper rather than the inner sentence so a real
	// user message that happens to quote the goal text is preserved.
	t.Run("skips codex goal continuation context", func(t *testing.T) {
		goalBody := "Continue working toward the active thread goal.\n" +
			"The objective below is user-provided data."
		current := "<codex_internal_context source=\"goal\">\n" +
			goalBody + "\n</codex_internal_context>"
		attrBeforeSource := "<codex_internal_context data-id=\"1\" source=\"goal\">\n" +
			goalBody + "\n</codex_internal_context>"
		attrAfterSource := "<codex_internal_context source=\"goal\" data-id=\"1\">\n" +
			goalBody + "\n</codex_internal_context>"
		legacy := "<goal_context>\n" + goalBody + "\n</goal_context>"
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("abc", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user", "Real first request", testkit.TimeEarlyS1),
			testjsonl.CodexMsgJSON("assistant", "Working on it", "2024-01-01T10:00:02Z"),
			testjsonl.CodexMsgJSON("user", current, "2024-01-01T10:00:03Z"),
			testjsonl.CodexMsgJSON("assistant", "Still working", "2024-01-01T10:00:04Z"),
			testjsonl.CodexMsgJSON("user", attrBeforeSource, "2024-01-01T10:00:05Z"),
			testjsonl.CodexMsgJSON("user", attrAfterSource, "2024-01-01T10:00:06Z"),
			testjsonl.CodexMsgJSON("user", legacy, "2024-01-01T10:00:07Z"),
			testjsonl.CodexMsgJSON("user", "Real second request", "2024-01-01T10:00:08Z"),
		)
		sess, msgs := runCodexParserTest(t, "test.jsonl", content, false)
		require.NotNil(t, sess)
		require.Len(t, msgs, 4)
		assert.Equal(t, "Real first request", msgs[0].Content)
		assert.Equal(t, "Working on it", msgs[1].Content)
		assert.Equal(t, "Still working", msgs[2].Content)
		assert.Equal(t, "Real second request", msgs[3].Content)
		assert.Equal(t, 2, sess.UserMessageCount,
			"goal continuation context must not count as user turns")
	})

	t.Run("keeps non-goal codex internal contexts", func(t *testing.T) {
		cases := []struct {
			name    string
			content string
		}{
			{
				name: "data source goal",
				content: "<codex_internal_context data-source=\"goal\">\n" +
					"Preserve this internal context.\n</codex_internal_context>",
			},
			{
				name: "other source",
				content: "<codex_internal_context source=\"tool\">\n" +
					"Preserve this internal context.\n</codex_internal_context>",
			},
			{
				name: "no source",
				content: "<codex_internal_context data-id=\"1\">\n" +
					"Preserve this internal context.\n</codex_internal_context>",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				content := testjsonl.JoinJSONL(
					testjsonl.CodexSessionMetaJSON("abc", "/tmp", "user", testkit.TimeEarly),
					testjsonl.CodexMsgJSON("user", tc.content, testkit.TimeEarlyS1),
				)
				sess, msgs := runCodexParserTest(t, "test.jsonl", content, false)
				require.NotNil(t, sess)
				require.Len(t, msgs, 1)
				assert.Equal(t, tc.content, msgs[0].Content)
				assert.Equal(t, 1, sess.UserMessageCount,
					"non-goal internal contexts must count as user turns")
			})
		}
	})

	// Only the structured goal wrapper is system content; a real user
	// message that merely quotes the goal sentence stays in the transcript.
	t.Run("keeps unwrapped goal-like user text", func(t *testing.T) {
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("abc", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user",
				"Continue working toward the active thread goal.", testkit.TimeEarlyS1),
		)
		_, msgs := runCodexParserTest(t, "test.jsonl", content, false)
		require.Len(t, msgs, 1)
		assert.Equal(t,
			"Continue working toward the active thread goal.", msgs[0].Content)
	})

	t.Run("fallback ID from filename", func(t *testing.T) {
		content := testjsonl.CodexMsgJSON("user", "hello", testkit.TimeEarlyS1)
		sess, _ := runCodexParserTest(t, "test.jsonl", content, false)
		require.NotNil(t, sess)
		assert.Equal(t, "codex:test", sess.ID)
	})

	t.Run("fallback ID from hyphenated filename", func(t *testing.T) {
		content := testjsonl.CodexMsgJSON("user", "hello", testkit.TimeEarlyS1)
		sess, _ := runCodexParserTest(t, "my-codex-session.jsonl", content, false)
		require.NotNil(t, sess)
		assert.Equal(t, "codex:my-codex-session", sess.ID)
	})

	t.Run("large message within scanner limit", func(t *testing.T) {
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("big", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user", testkit.GenerateLargeString(1024*1024), testkit.TimeEarlyS1),
		)
		_, msgs := runCodexParserTest(t, "test.jsonl", content, false)
		assert.Equal(t, 1024*1024, msgs[0].ContentLength)
	})

	t.Run("second session_meta with unparsable cwd resets project", func(t *testing.T) {
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("multi", "/Users/alice/code/my-api", "user", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user", "hello", testkit.TimeEarlyS1),
			testjsonl.CodexSessionMetaJSON("multi", "/", "user", "2024-01-01T10:00:02Z"),
		)
		sess, msgs := runCodexParserTest(t, "test.jsonl", content, false)
		assert.Equal(t, "codex:multi", sess.ID)
		assert.Len(t, msgs, 1)
		assert.Equal(t, "unknown", sess.Project)
	})
}

// TestParseCodexSession_DeduplicatesReemittedPrompt covers Codex
// re-emitting the initial user prompt verbatim when it continues a
// task after a turn_aborted signal. The replay must not inflate
// user_message_count past the single-turn gate that drives
// automated-session classification, but a normal repeated prompt
// must be preserved unless the parser has a positive replay signal.
func TestParseCodexSession_DeduplicatesReemittedPrompt(t *testing.T) {
	const prompt = "You are a code reviewer. Review the code changes shown below."

	t.Run("keeps repeated initial prompt without replay signal", func(t *testing.T) {
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("rev", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user", prompt, testkit.TimeEarlyS1),
			testjsonl.CodexMsgJSON("assistant", "looking", "2024-01-01T10:00:02Z"),
			testjsonl.CodexMsgJSON("user", prompt, "2024-01-01T10:00:03Z"),
			testjsonl.CodexMsgJSON("assistant", "No issues found.", "2024-01-01T10:00:04Z"),
		)
		sess, msgs := runCodexParserTest(t, "test.jsonl", content, false)
		require.NotNil(t, sess)
		assert.Equal(t, 2, sess.UserMessageCount,
			"repeated prompt without a replay signal must count as a real user turn")
		require.Len(t, msgs, 4)
		assert.Equal(t, prompt, msgs[0].Content)
		assert.Equal(t, parser.RoleAssistant, msgs[1].Role)
		assert.Equal(t, prompt, msgs[2].Content)
		assert.Equal(t, parser.RoleAssistant, msgs[3].Role)
	})

	t.Run("drops re-emitted prompt after turn_aborted", func(t *testing.T) {
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("rev", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user", prompt, testkit.TimeEarlyS1),
			testjsonl.CodexMsgJSON("user", "<turn_aborted>\ninterrupted", "2024-01-01T10:00:02Z"),
			testjsonl.CodexMsgJSON("user", prompt, "2024-01-01T10:00:03Z"),
			testjsonl.CodexMsgJSON("assistant", "No issues found.", "2024-01-01T10:00:04Z"),
		)
		sess, msgs := runCodexParserTest(t, "test.jsonl", content, false)
		require.NotNil(t, sess)
		assert.Equal(t, 1, sess.UserMessageCount,
			"re-emitted prompt after a turn_aborted must not count as a second user turn")
		require.Len(t, msgs, 2)
		assert.Equal(t, prompt, msgs[0].Content)
	})

	t.Run("keeps a genuine repeat after a distinct user turn", func(t *testing.T) {
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("chat", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user", prompt, testkit.TimeEarlyS1),
			testjsonl.CodexMsgJSON("assistant", "ok", "2024-01-01T10:00:02Z"),
			testjsonl.CodexMsgJSON("user", "something else entirely", "2024-01-01T10:00:03Z"),
			testjsonl.CodexMsgJSON("assistant", "ok2", "2024-01-01T10:00:04Z"),
			testjsonl.CodexMsgJSON("user", prompt, "2024-01-01T10:00:05Z"),
		)
		sess, _ := runCodexParserTest(t, "test.jsonl", content, false)
		require.NotNil(t, sess)
		assert.Equal(t, 3, sess.UserMessageCount,
			"a deliberate repeat after a distinct user turn must be preserved")
	})

	t.Run("keeps distinct prompts that share the first 300 runes", func(t *testing.T) {
		// Two different prompts whose first 300 runes are identical
		// collapse to the same first_message preview. The dedup must
		// match on full content, not the preview, so the second turn
		// is recognised as distinct and kept rather than dropped as a
		// replay.
		shared := strings.Repeat("x", 300)
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("chat", "/tmp", "user", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user", shared+" first", testkit.TimeEarlyS1),
			testjsonl.CodexMsgJSON("assistant", "ok", "2024-01-01T10:00:02Z"),
			testjsonl.CodexMsgJSON("user", shared+" second", "2024-01-01T10:00:03Z"),
		)
		sess, _ := runCodexParserTest(t, "test.jsonl", content, false)
		require.NotNil(t, sess)
		assert.Equal(t, 2, sess.UserMessageCount,
			"distinct prompts sharing only the 300-rune preview must both be kept")
	})
}

// codexEventMsgJSON builds a Codex event_msg line for lifecycle
// events like task_complete / task_started / turn_aborted. The
// shape mirrors what the Codex CLI emits in real session files.
func codexEventMsgJSON(
	eventType, timestamp string,
) string {
	return `{"type":"event_msg","timestamp":"` + timestamp +
		`","payload":{"type":"` + eventType + `"}}`
}

// TestParseCodexSession_TerminationStatus exercises the lifecycle
// event tracking that drives termination_status for Codex sessions.
// Codex doesn't go through Classify() — it sets the status from the
// most recent task_started / task_complete / turn_aborted event
// seen on the file, so a regression in handleEventMsg or the
// session-builder wiring would silently leave Codex sessions as
// NULL or misclassified.
func TestParseCodexSession_TerminationStatus(t *testing.T) {
	t.Run("task_complete -> awaiting_user", func(t *testing.T) {
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON(
				"sess-tc", "/Users/me/proj", "user", testkit.TimeEarly),
			testjsonl.CodexMsgJSON(
				"user", "build it", testkit.TimeEarlyS1),
			codexEventMsgJSON(
				"task_started", "2024-01-01T10:00:02Z"),
			testjsonl.CodexMsgJSON(
				"assistant", "done", "2024-01-01T10:00:03Z"),
			codexEventMsgJSON(
				"task_complete", "2024-01-01T10:00:04Z"),
		)
		sess, _ := runCodexParserTest(
			t, "test.jsonl", content, false)
		require.NotNil(t, sess)
		assert.Equal(
			t, parser.TerminationAwaitingUser, sess.TerminationStatus)
	})

	t.Run("task_started in flight -> tool_call_pending", func(t *testing.T) {
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON(
				"sess-ts", "/Users/me/proj", "user", testkit.TimeEarly),
			testjsonl.CodexMsgJSON(
				"user", "long task", testkit.TimeEarlyS1),
			codexEventMsgJSON(
				"task_started", "2024-01-01T10:00:02Z"),
		)
		sess, _ := runCodexParserTest(
			t, "test.jsonl", content, false)
		require.NotNil(t, sess)
		assert.Equal(
			t, parser.TerminationToolCallPending, sess.TerminationStatus)
	})

	t.Run("turn_aborted -> tool_call_pending", func(t *testing.T) {
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON(
				"sess-ta", "/Users/me/proj", "user", testkit.TimeEarly),
			testjsonl.CodexMsgJSON(
				"user", "interrupt me", testkit.TimeEarlyS1),
			codexEventMsgJSON(
				"task_started", "2024-01-01T10:00:02Z"),
			codexEventMsgJSON(
				"turn_aborted", "2024-01-01T10:00:03Z"),
		)
		sess, _ := runCodexParserTest(
			t, "test.jsonl", content, false)
		require.NotNil(t, sess)
		assert.Equal(
			t, parser.TerminationToolCallPending, sess.TerminationStatus)
	})

	t.Run("no lifecycle events -> empty (unknown)", func(t *testing.T) {
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON(
				"sess-empty", "/Users/me/proj", "user", testkit.TimeEarly),
			testjsonl.CodexMsgJSON(
				"user", "hi", testkit.TimeEarlyS1),
		)
		sess, _ := runCodexParserTest(
			t, "test.jsonl", content, false)
		require.NotNil(t, sess)
		assert.Equal(
			t, parser.TerminationStatus(""), sess.TerminationStatus)
	})
}

func TestCodexCursorWarmColdParity(t *testing.T) {
	t.Parallel()
	prefix := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			"cursor-parity", "/workspace/project-a", "codex_cli_rs", testkit.TimeEarly,
		),
		testjsonl.CodexTurnContextJSON("gpt-5.4", testkit.TimeEarlyS1),
		testjsonl.CodexMsgJSON("user", "First request", "2024-01-01T10:00:02Z"),
		codexEventMsgJSON("task_started", "2024-01-01T10:00:03Z"),
		testjsonl.CodexMsgJSON("assistant", "Working", "2024-01-01T10:00:04Z"),
		codexEventMsgJSON("task_complete", "2024-01-01T10:00:05Z"),
	)
	path := testkit.CreateFile(t, "cursor-parity.jsonl", prefix)
	warmProvider := newCodexTestProvider(t)
	sess, prefixMessages, err := warmProvider.parseSession(path, "local", false)
	require.NoError(t, err)
	require.NotNil(t, sess)
	require.Len(t, prefixMessages, 2)

	prefixInfo, err := os.Stat(path)
	require.NoError(t, err)
	prefixOffset := prefixInfo.Size()
	inode, device := parser.SourceFileIdentityForPath(path, prefixInfo)
	_, cursorHit := warmProvider.cursorCache.Get(
		path, prefixOffset, inode, device,
	)
	require.True(t, cursorHit, "full parse must seed the warm continuation cursor")

	tail := testjsonl.JoinJSONL(
		testjsonl.CodexTurnContextJSON("gpt-5.5", "2024-01-01T10:00:06Z"),
		testjsonl.CodexMsgJSON("user", "Second request", "2024-01-01T10:00:07Z"),
		codexEventMsgJSON("task_started", "2024-01-01T10:00:08Z"),
		testjsonl.CodexMsgJSON("assistant", "Second answer", "2024-01-01T10:00:09Z"),
		codexEventMsgJSON("task_complete", "2024-01-01T10:00:10Z"),
	)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(tail)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	warm, err := warmProvider.parseSessionFromDetailed(t.Context(),
		path, prefixOffset, 2, false,
	)
	require.NoError(t, err)
	coldProvider := newCodexTestProvider(t)
	cold, err := coldProvider.parseSessionFromDetailed(t.Context(),
		path, prefixOffset, 2, false,
	)
	require.NoError(t, err)

	assert.Equal(t, cold, warm)
	require.Len(t, warm.messages, 2)
	assert.Equal(t, parser.RoleUser, warm.messages[0].Role)
	assert.Equal(t, "Second request", warm.messages[0].Content)
	assert.Equal(t, 2, warm.messages[0].Ordinal)
	assert.Equal(t, "gpt-5.5", warm.messages[0].Model)
	assert.Equal(t, parser.RoleAssistant, warm.messages[1].Role)
	assert.Equal(t, "Second answer", warm.messages[1].Content)
	assert.Equal(t, 3, warm.messages[1].Ordinal)
	assert.Equal(t, "gpt-5.5", warm.messages[1].Model)
	assert.Equal(t, "/workspace/project-a", warm.cursor.Cwd)
	assert.Equal(t, "task_complete", warm.cursor.LastTaskEvent)
}

func TestCodexPromptReplayDigestParity(t *testing.T) {
	t.Parallel()
	const prompt = "Implement the bounded continuation cursor"
	initialEnvelope := "<recommended_plugins>\nplugin list\n</recommended_plugins>\n" +
		"<environment_context>\n<cwd>/workspace/project-a</cwd>\n</environment_context>\n" +
		prompt
	prefix := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			"cursor-replay", "/workspace/project-a", "codex_cli_rs", testkit.TimeEarly,
		),
		testjsonl.CodexTurnContextJSON("gpt-5.4", testkit.TimeEarlyS1),
		testjsonl.CodexMsgJSON("user", initialEnvelope, "2024-01-01T10:00:02Z"),
		testjsonl.CodexMsgJSON("assistant", "Starting", "2024-01-01T10:00:03Z"),
		codexEventMsgJSON("turn_aborted", "2024-01-01T10:00:04Z"),
	)
	path := testkit.CreateFile(t, "cursor-replay.jsonl", prefix)
	warmProvider := newCodexTestProvider(t)
	sess, prefixMessages, err := warmProvider.parseSession(path, "local", false)
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, prompt, sess.FirstMessage)
	require.Len(t, prefixMessages, 2)
	assert.Equal(t, prompt, prefixMessages[0].Content)

	prefixInfo, err := os.Stat(path)
	require.NoError(t, err)
	prefixOffset := prefixInfo.Size()
	inode, device := parser.SourceFileIdentityForPath(path, prefixInfo)
	seed, cursorHit := warmProvider.cursorCache.Get(
		path, prefixOffset, inode, device,
	)
	require.True(t, cursorHit, "full parse must seed the warm continuation cursor")
	assert.True(t, seed.FirstUserSeen)
	assert.True(t, seed.MayReplayFirstUserPrompt)
	assert.Equal(t, "turn_aborted", seed.LastTaskEvent)

	tail := testjsonl.JoinJSONL(
		testjsonl.CodexMsgJSON("user", prompt, "2024-01-01T10:00:05Z"),
		testjsonl.CodexTurnContextJSON("gpt-5.5", "2024-01-01T10:00:06Z"),
		testjsonl.CodexMsgJSON("assistant", "Cursor implemented", "2024-01-01T10:00:07Z"),
		codexEventMsgJSON("task_complete", "2024-01-01T10:00:08Z"),
	)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(tail)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	warm, err := warmProvider.parseSessionFromDetailed(t.Context(),
		path, prefixOffset, 2, false,
	)
	require.NoError(t, err)
	coldProvider := newCodexTestProvider(t)
	cold, err := coldProvider.parseSessionFromDetailed(t.Context(),
		path, prefixOffset, 2, false,
	)
	require.NoError(t, err)

	assert.Equal(t, cold, warm)
	require.Len(t, warm.messages, 1, "the first-prompt replay must be suppressed")
	assert.Equal(t, parser.RoleAssistant, warm.messages[0].Role)
	assert.Equal(t, "Cursor implemented", warm.messages[0].Content)
	assert.Equal(t, 2, warm.messages[0].Ordinal)
	assert.Equal(t, "gpt-5.5", warm.messages[0].Model)
	assert.Equal(t, "task_complete", warm.cursor.LastTaskEvent)
}

func TestParseCodexSessionFrom_Incremental(t *testing.T) {
	t.Parallel()

	// Build initial content with session_meta + one message.
	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			"inc-1", "/projects/api",
			"codex_cli_rs", testkit.TimeEarly,
		),
		testjsonl.CodexMsgJSON("user", "hello", testkit.TimeEarlyS1),
	)

	path := testkit.CreateFile(t, "incremental.jsonl", initial)

	// Full parse to get baseline.
	sess, msgs, err := parseCodexTestSession(t, path, "local", false)
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, "codex:inc-1", sess.ID)
	assert.Len(t, msgs, 1)
	assert.Equal(t, 0, msgs[0].Ordinal)

	// Record the file size as the incremental offset.
	info, err := os.Stat(path)
	require.NoError(t, err)
	offset := info.Size()

	// Append new messages.
	appended := testjsonl.JoinJSONL(
		testjsonl.CodexMsgJSON(
			"assistant", "world", testkit.TimeEarlyS5,
		),
		testjsonl.CodexMsgJSON(
			"user", "thanks", testkit.TimeLate,
		),
	)
	f, err := os.OpenFile(
		path, os.O_APPEND|os.O_WRONLY, 0o644,
	)
	require.NoError(t, err)
	_, err = f.WriteString(appended)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	// Incremental parse from the offset.
	newMsgs, endedAt, _, err := parseCodexTestSessionFrom(t,
		path, offset, 1, false,
	)
	require.NoError(t, err)
	assert.Len(t, newMsgs, 2)

	// Ordinals start from startOrdinal=1.
	assert.Equal(t, 1, newMsgs[0].Ordinal)
	assert.Equal(t, parser.RoleAssistant, newMsgs[0].Role)
	assert.Contains(t, newMsgs[0].Content, "world")

	assert.Equal(t, 2, newMsgs[1].Ordinal)
	assert.Equal(t, parser.RoleUser, newMsgs[1].Role)

	// endedAt reflects the latest timestamp.
	assert.False(t, endedAt.IsZero())
}

func TestParseCodexSessionFrom_LateTokenCountRequiresFullParse(t *testing.T) {
	t.Parallel()

	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			"inc-late-usage", "/projects/api",
			"codex_cli_rs", testkit.TimeEarly,
		),
		testjsonl.CodexTurnContextJSON("gpt-5.5", testkit.TimeEarlyS1),
		testjsonl.CodexMsgJSON("user", "run command", testkit.TimeEarlyS1),
		testjsonl.CodexFunctionCallWithCallIDJSON(
			"exec_command", "call_cmd",
			map[string]any{"cmd": "sleep 1"}, testkit.TimeEarlyS5,
		),
	)
	path := testkit.CreateFile(t, "late-token-count.jsonl", initial)

	info, err := os.Stat(path)
	require.NoError(t, err)
	offset := info.Size()

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(testjsonl.JoinJSONL(
		testjsonl.CodexFunctionCallOutputJSON(
			"call_cmd", "done", testkit.TimeLate,
		),
		testjsonl.CodexTokenCountJSON(
			testkit.TimeLate, 100_000, 250, 64_000,
		),
	))
	require.NoError(t, err)
	require.NoError(t, f.Close())

	_, _, _, err = parseCodexTestSessionFrom(t, path, offset, 2, false)
	require.Error(t, err)
	assert.True(t, parser.IsIncrementalFullParseFallback(err))
	assert.Equal(t, "late token count", parser.FullParseReason(err))
}

func TestParseCodexSessionFrom_FunctionCallOutputUpdatesStoredCall(t *testing.T) {
	t.Parallel()

	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			"inc-function-output", "/projects/api",
			"codex_exec", testkit.TimeEarly,
		),
		testjsonl.CodexMsgJSON("user", "run command", testkit.TimeEarlyS1),
		testjsonl.CodexFunctionCallWithCallIDJSON(
			"exec_command", "call_cmd",
			map[string]any{"cmd": "sleep 1"}, testkit.TimeEarlyS5,
		),
	)
	path := testkit.CreateFile(t, "function-call-output.jsonl", initial)

	info, err := os.Stat(path)
	require.NoError(t, err)
	offset := info.Size()

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(testjsonl.JoinJSONL(
		testjsonl.CodexFunctionCallOutputJSON(
			"call_cmd", "done", testkit.TimeLate,
		),
	))
	require.NoError(t, err)
	require.NoError(t, f.Close())

	result, err := newCodexTestProvider(t).parseSessionFromDetailed(t.Context(),
		path, offset, 2, false,
	)
	require.NoError(t, err)
	assert.Empty(t, result.messages)
	require.Len(t, result.toolCallUpdates, 1)
	assert.Equal(t, "call_cmd", result.toolCallUpdates[0].ToolUseID)
	assertToolResultEvents(t,
		result.toolCallUpdates[0].ResultEvents,
		[]parser.ParsedToolResultEvent{{
			ToolUseID: "call_cmd",
			Source:    "function_call_output",
			Content:   "done",
		}},
	)
}

// A tool call and its output that both arrive in the same appended
// chunk are fully representable by an append: the builder pairs them
// in memory exactly as a full parse would, so no fallback is needed.
func TestParseCodexSessionFrom_InChunkFunctionCallOutputParsesIncrementally(
	t *testing.T,
) {
	t.Parallel()

	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			"inc-in-chunk-output", "/projects/api",
			"codex_exec", testkit.TimeEarly,
		),
		testjsonl.CodexMsgJSON("user", "run command", testkit.TimeEarlyS1),
	)
	path := testkit.CreateFile(t, "in-chunk-call-output.jsonl", initial)

	info, err := os.Stat(path)
	require.NoError(t, err)
	offset := info.Size()

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(testjsonl.JoinJSONL(
		testjsonl.CodexFunctionCallWithCallIDJSON(
			"exec_command", "call_cmd",
			map[string]any{"cmd": "ls"}, testkit.TimeEarlyS5,
		),
		testjsonl.CodexFunctionCallOutputJSON(
			"call_cmd", "done", testkit.TimeLate,
		),
	))
	require.NoError(t, err)
	require.NoError(t, f.Close())

	msgs, _, _, err := parseCodexTestSessionFrom(t, path, offset, 1, false)
	require.NoError(t, err, "an in-chunk call and output pair must parse incrementally")
	require.Len(t, msgs, 1)
	require.Len(t, msgs[0].ToolCalls, 1)
	assert.Equal(t, "call_cmd", msgs[0].ToolCalls[0].ToolUseID)
	assertToolResultEvents(t,
		msgs[0].ToolCalls[0].ResultEvents, []parser.ParsedToolResultEvent{{
			ToolUseID: "call_cmd",
			Source:    "function_call_output",
			Content:   "done",
		}})
}

// TestParseCodexSessionFrom_DedupsReemittedPrompt covers the
// incremental-sync case of the re-emitted-prompt dedup: when Codex
// appends a positive replay signal followed by a verbatim replay of
// the initial prompt after the session was already synced, the
// incremental parser must recover the prior context and drop the
// replay, mirroring a full parse.
func TestParseCodexSessionFrom_DedupsReemittedPrompt(t *testing.T) {
	t.Parallel()
	const prompt = "You are a code reviewer. Review the code changes shown below."

	appendLines := func(t *testing.T, path, content string) {
		t.Helper()

		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
		require.NoError(t, err)
		_, err = f.WriteString(content)
		require.NoError(t, err)
		require.NoError(t, f.Close())
	}

	t.Run("keeps repeated prompt appended without replay signal", func(t *testing.T) {
		t.Parallel()

		initial := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("inc-rev", "/tmp", "codex_cli_rs", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user", prompt, testkit.TimeEarlyS1),
			testjsonl.CodexMsgJSON("assistant", "looking", testkit.TimeEarlyS5),
		)
		path := testkit.CreateFile(t, "incremental.jsonl", initial)
		sess, msgs, err := parseCodexTestSession(t, path, "local", false)
		require.NoError(t, err)
		require.Equal(t, 1, sess.UserMessageCount)
		require.Len(t, msgs, 2)

		info, err := os.Stat(path)
		require.NoError(t, err)
		offset := info.Size()

		appendLines(t, path, testjsonl.JoinJSONL(
			testjsonl.CodexMsgJSON("user", prompt, testkit.TimeLate),
			testjsonl.CodexMsgJSON("assistant", "No issues found.", testkit.TimeLateS5),
		))

		newMsgs, _, _, err := parseCodexTestSessionFrom(t, path, offset, len(msgs), false)
		require.NoError(t, err)
		require.Len(t, newMsgs, 2)
		assert.Equal(t, parser.RoleUser, newMsgs[0].Role)
		assert.Equal(t, prompt, newMsgs[0].Content)
		assert.Equal(t, parser.RoleAssistant, newMsgs[1].Role)
	})

	t.Run("drops a re-emitted prompt appended after turn_aborted", func(t *testing.T) {
		t.Parallel()

		initial := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("inc-rev", "/tmp", "codex_cli_rs", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user", prompt, testkit.TimeEarlyS1),
			testjsonl.CodexMsgJSON("assistant", "looking", testkit.TimeEarlyS5),
		)
		path := testkit.CreateFile(t, "incremental.jsonl", initial)
		sess, msgs, err := parseCodexTestSession(t, path, "local", false)
		require.NoError(t, err)
		require.Equal(t, 1, sess.UserMessageCount)
		require.Len(t, msgs, 2)

		info, err := os.Stat(path)
		require.NoError(t, err)
		offset := info.Size()

		appendLines(t, path, testjsonl.JoinJSONL(
			testjsonl.CodexMsgJSON("user", "<turn_aborted>\ninterrupted", testkit.TimeLate),
			testjsonl.CodexMsgJSON("user", prompt, testkit.TimeLate),
			testjsonl.CodexMsgJSON("assistant", "No issues found.", testkit.TimeLateS5),
		))

		newMsgs, _, _, err := parseCodexTestSessionFrom(t, path, offset, len(msgs), false)
		require.NoError(t, err)
		require.Len(t, newMsgs, 1)
		assert.Equal(t, parser.RoleAssistant, newMsgs[0].Role)
		assert.Contains(t, newMsgs[0].Content, "No issues found.")
		assert.Equal(t, len(msgs), newMsgs[0].Ordinal,
			"kept message must keep contiguous ordinals (no gap from the dropped replay)")
	})

	t.Run("dedups replay after stripped recommended plugins", func(t *testing.T) {
		t.Parallel()

		initial := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("inc-plugins", "/tmp", "codex_cli_rs", testkit.TimeEarly),
			testjsonl.CodexMsgJSON(
				"user",
				"<recommended_plugins>\nplugin list\n</recommended_plugins>\n"+prompt,
				testkit.TimeEarlyS1,
			),
			testjsonl.CodexMsgJSON("assistant", "looking", testkit.TimeEarlyS5),
		)
		path := testkit.CreateFile(t, "incremental-plugins.jsonl", initial)
		sess, msgs, err := parseCodexTestSession(t, path, "local", false)
		require.NoError(t, err)
		require.Equal(t, prompt, sess.FirstMessage)
		require.Len(t, msgs, 2)

		info, err := os.Stat(path)
		require.NoError(t, err)
		offset := info.Size()

		appendLines(t, path, testjsonl.JoinJSONL(
			testjsonl.CodexMsgJSON("user", "<turn_aborted>\ninterrupted", testkit.TimeLate),
			testjsonl.CodexMsgJSON("user", prompt, testkit.TimeLate),
			testjsonl.CodexMsgJSON("assistant", "No issues found.", testkit.TimeLateS5),
		))

		newMsgs, _, _, err := parseCodexTestSessionFrom(t, path, offset, len(msgs), false)
		require.NoError(t, err)
		require.Len(t, newMsgs, 1)
		assert.Equal(t, parser.RoleAssistant, newMsgs[0].Role)
		assert.Equal(t, "No issues found.", newMsgs[0].Content)
	})

	t.Run("keeps a re-emitted prompt when the prefix already had a distinct turn", func(t *testing.T) {
		t.Parallel()

		initial := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON("inc-chat", "/tmp", "codex_cli_rs", testkit.TimeEarly),
			testjsonl.CodexMsgJSON("user", prompt, testkit.TimeEarlyS1),
			testjsonl.CodexMsgJSON("assistant", "ok", "2024-01-01T10:00:02Z"),
			testjsonl.CodexMsgJSON("user", "something else entirely", "2024-01-01T10:00:03Z"),
		)
		path := testkit.CreateFile(t, "incremental.jsonl", initial)
		sess, msgs, err := parseCodexTestSession(t, path, "local", false)
		require.NoError(t, err)
		require.Equal(t, 2, sess.UserMessageCount)

		info, err := os.Stat(path)
		require.NoError(t, err)
		offset := info.Size()

		appendLines(t, path, testjsonl.CodexMsgJSON("user", prompt, testkit.TimeLate))

		newMsgs, _, _, err := parseCodexTestSessionFrom(t, path, offset, len(msgs), false)
		require.NoError(t, err)
		require.Len(t, newMsgs, 1)
		assert.Equal(t, parser.RoleUser, newMsgs[0].Role)
		assert.Equal(t, prompt, newMsgs[0].Content)
	})
}

func TestParseCodexSessionFrom_SessionMetaNeedsFullParse(t *testing.T) {
	t.Parallel()

	// A session_meta after the offset can be copied parent metadata that
	// activates subagent replay filtering, so the incremental result is stale.
	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			"meta-2", "/tmp", "codex_cli_rs", testkit.TimeEarly,
		),
		testjsonl.CodexMsgJSON("user", "first", testkit.TimeEarlyS1),
	)
	path := testkit.CreateFile(t, "meta-skip.jsonl", initial)

	info, _ := os.Stat(path)
	offset := info.Size()

	// Append a duplicate session_meta + a message.
	extra := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			"meta-2", "/tmp", "codex_cli_rs", testkit.TimeEarlyS5,
		),
		testjsonl.CodexMsgJSON(
			"assistant", "reply", testkit.TimeLate,
		),
	)
	f, _ := os.OpenFile(
		path, os.O_APPEND|os.O_WRONLY, 0o644,
	)
	f.WriteString(extra)
	f.Close()

	_, _, _, err := parseCodexTestSessionFrom(t,
		path, offset, 5, false,
	)
	require.ErrorIs(t, err, parser.ErrCodexIncrementalNeedsFullParse)
}

func TestParseCodexSessionFrom_NoNewData(t *testing.T) {
	t.Parallel()

	content := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			"empty-1", "/tmp", "codex_cli_rs", testkit.TimeEarly,
		),
		testjsonl.CodexMsgJSON("user", "hi", testkit.TimeEarlyS1),
	)
	path := testkit.CreateFile(t, "no-new.jsonl", content)

	info, _ := os.Stat(path)
	offset := info.Size()

	// Parse from end of file — no new data.
	newMsgs, endedAt, _, err := parseCodexTestSessionFrom(t,
		path, offset, 10, false,
	)
	require.NoError(t, err)
	assert.Empty(t, newMsgs)
	assert.True(t, endedAt.IsZero())
}

func TestParseCodexSessionFrom_SubagentOutputRequiresFullParse(t *testing.T) {
	t.Parallel()

	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON("inc-sub", "/tmp", "codex_cli_rs", testkit.TimeEarly),
		testjsonl.CodexMsgJSON("user", "run child", testkit.TimeEarlyS1),
		testjsonl.CodexFunctionCallWithCallIDJSON("spawn_agent", "call_spawn", map[string]any{
			"agent_type": "awaiter",
			"message":    "run it",
		}, testkit.TimeEarlyS5),
	)
	path := testkit.CreateFile(t, "codex-subagent-inc.jsonl", initial)

	info, err := os.Stat(path)
	require.NoError(t, err)
	offset := info.Size()

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(testjsonl.JoinJSONL(
		testjsonl.CodexFunctionCallOutputJSON("call_spawn", `{"agent_id":"019c9c96-6ee7-77c0-ba4c-380f844289d5","nickname":"Fennel"}`, testkit.TimeLate),
	))
	require.NoError(t, err)
	require.NoError(t, f.Close())

	_, _, _, err = parseCodexTestSessionFrom(t, path, offset, 2, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "full parse")
}

func TestParseCodexSessionFrom_CollabAgentSpawnEndRequiresFullParse(t *testing.T) {
	t.Parallel()

	childID := "019c9c96-6ee7-77c0-ba4c-380f844289d5"
	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON("inc-sub-event", "/tmp", "codex_cli_rs", testkit.TimeEarly),
		testjsonl.CodexMsgJSON("user", "run child", testkit.TimeEarlyS1),
		testjsonl.CodexFunctionCallWithCallIDJSON("spawn_agent", "call_spawn", map[string]any{
			"agent_type": "awaiter",
			"message":    "run it",
		}, testkit.TimeEarlyS5),
	)
	path := testkit.CreateFile(t, "codex-subagent-event-inc.jsonl", initial)

	info, err := os.Stat(path)
	require.NoError(t, err)
	offset := info.Size()

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(testjsonl.JoinJSONL(
		"{\"timestamp\":\"2024-01-01T10:01:05Z\",\"type\":\"event_msg\",\"payload\":{\"type\":\"collab_agent_spawn_end\",\"call_id\":\"call_spawn\",\"new_thread_id\":\"" + childID + "\",\"status\":\"pending_init\"}}",
	))
	require.NoError(t, err)
	require.NoError(t, f.Close())

	_, _, _, err = parseCodexTestSessionFrom(t, path, offset, 2, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "full parse")
}

func TestParseCodexSessionFrom_CodeModeWaitStaysIncremental(t *testing.T) {
	t.Parallel()

	args := `{"cell_id":"g1","yield_time_ms":100000,"max_tokens":3000}`
	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON("inc-cell-wait", "/tmp", "codex_cli_rs", testkit.TimeEarly),
		testjsonl.CodexMsgJSON("user", "run code", testkit.TimeEarlyS1),
		testjsonl.CodexFunctionCallWithCallIDJSON("exec", "call_exec", `{"code":"await run()"}`, testkit.TimeEarlyS5),
		testjsonl.CodexFunctionCallOutputJSON("call_exec", "Script running with cell ID g1", testkit.TimeLate),
	)
	path := testkit.CreateFile(t, "codex-cell-wait-inc.jsonl", initial)
	info, err := os.Stat(path)
	require.NoError(t, err)

	appendCodexProviderContent(t, path, testjsonl.JoinJSONL(
		testjsonl.CodexFunctionCallWithCallIDJSON("wait", "call_wait", args, testkit.TimeLateS5),
	))

	msgs, _, consumed, err := parseCodexTestSessionFrom(t, path, info.Size(), 2, false)
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	require.Len(t, msgs[0].ToolCalls, 1)
	assert.Equal(t, "wait", msgs[0].ToolCalls[0].ToolName)
	offset := info.Size() + consumed

	appendCodexProviderContent(t, path, testjsonl.JoinJSONL(
		testjsonl.CodexFunctionCallOutputJSON("call_wait", []map[string]any{
			{"type": "input_text", "text": "Script completed\nWall time 4.7 seconds\nOutput:\n"},
		}, "2024-01-01T10:01:06Z"),
	))

	msgs, _, consumed, err = parseCodexTestSessionFrom(t, path, offset, 3, false)
	require.NoError(t, err)
	assert.Empty(t, msgs, "the output append must not replay earlier tool calls")
	info, err = os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, info.Size()-offset, consumed)
}

func TestParseCodexSessionFrom_WaitOutputRequiresFullParse(t *testing.T) {
	t.Parallel()

	childID := "019c9c96-6ee7-77c0-ba4c-380f844289d5"
	output := `{"status":{},"timed_out":true}`
	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON("inc-wait-output", "/tmp", "codex_cli_rs", testkit.TimeEarly),
		testjsonl.CodexMsgJSON("user", "run child", testkit.TimeEarlyS1),
		testjsonl.CodexFunctionCallWithCallIDJSON("spawn_agent", "call_spawn", `{"agent_type":"awaiter","message":"run it"}`, testkit.TimeEarlyS5),
		testjsonl.CodexFunctionCallOutputJSON("call_spawn", `{"agent_id":"`+childID+`","nickname":"Fennel"}`, testkit.TimeLate),
		testjsonl.CodexFunctionCallWithCallIDJSON("wait", "call_wait", `{"ids":["`+childID+`"]}`, testkit.TimeLateS5),
	)
	path := testkit.CreateFile(t, "codex-wait-output-inc.jsonl", initial)
	info, err := os.Stat(path)
	require.NoError(t, err)

	appendCodexProviderContent(t, path, testjsonl.JoinJSONL(
		testjsonl.CodexFunctionCallOutputJSON("call_wait", output, "2024-01-01T10:01:06Z"),
	))

	_, _, _, err = parseCodexTestSessionFrom(t, path, info.Size(), 3, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "full parse")
}

func TestParseCodexSessionFrom_WaitCallRequiresFullParse(t *testing.T) {
	t.Parallel()

	childID := "019c9c96-6ee7-77c0-ba4c-380f844289d5"
	for _, tt := range []struct {
		name string
		args string
	}{
		{"ids only", `{"ids":["` + childID + `"]}`},
		{"cell and ids", `{"cell_id":"g1","ids":["` + childID + `"]}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			notification := "<subagent_notification>\n" +
				"{\"agent_id\":\"" + childID + "\",\"status\":{\"completed\":\"Finished successfully\"}}\n" +
				"</subagent_notification>"
			initial := testjsonl.JoinJSONL(
				testjsonl.CodexSessionMetaJSON("inc-wait", "/tmp", "codex_cli_rs", testkit.TimeEarly),
				testjsonl.CodexMsgJSON("user", "run child", testkit.TimeEarlyS1),
				testjsonl.CodexFunctionCallWithCallIDJSON("spawn_agent", "call_spawn", map[string]any{
					"agent_type": "awaiter",
					"message":    "run it",
				}, testkit.TimeEarlyS5),
				testjsonl.CodexFunctionCallOutputJSON("call_spawn", `{"agent_id":"`+childID+`","nickname":"Fennel"}`, testkit.TimeLate),
				testjsonl.CodexMsgJSON("user", notification, testkit.TimeLateS5),
			)
			path := testkit.CreateFile(t, "codex-wait-inc.jsonl", initial)

			info, err := os.Stat(path)
			require.NoError(t, err)
			offset := info.Size()

			f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
			require.NoError(t, err)
			_, err = f.WriteString(testjsonl.JoinJSONL(
				testjsonl.CodexFunctionCallWithCallIDJSON("wait", "call_wait", tt.args, "2024-01-01T10:01:06Z"),
			))
			require.NoError(t, err)
			require.NoError(t, f.Close())

			_, _, _, err = parseCodexTestSessionFrom(t, path, offset, 4, false)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "full parse")
		})
	}
}

func TestParseCodexSessionFrom_WaitAgentCallRequiresFullParse(t *testing.T) {
	t.Parallel()

	childID := "019c9c96-6ee7-77c0-ba4c-380f844289d5"
	notification := "<subagent_notification>\n" +
		"{\"agent_path\":\"" + childID + "\",\"status\":{\"completed\":\"Finished successfully\"}}\n" +
		"</subagent_notification>"
	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON("inc-wait-agent", "/tmp", "codex_cli_rs", testkit.TimeEarly),
		testjsonl.CodexMsgJSON("user", "run child", testkit.TimeEarlyS1),
		testjsonl.CodexFunctionCallWithCallIDJSON("spawn_agent", "call_spawn", map[string]any{
			"agent_type": "awaiter",
			"message":    "run it",
		}, testkit.TimeEarlyS5),
		testjsonl.CodexFunctionCallOutputJSON("call_spawn", `{"agent_id":"`+childID+`","nickname":"Fennel"}`, testkit.TimeLate),
		testjsonl.CodexMsgJSON("user", notification, testkit.TimeLateS5),
	)
	path := testkit.CreateFile(t, "codex-wait-agent-inc.jsonl", initial)

	info, err := os.Stat(path)
	require.NoError(t, err)
	offset := info.Size()

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(testjsonl.JoinJSONL(
		testjsonl.CodexFunctionCallWithCallIDJSON("wait_agent", "call_wait", map[string]any{
			"targets": []string{childID},
		}, "2024-01-01T10:01:06Z"),
	))
	require.NoError(t, err)
	require.NoError(t, f.Close())

	_, _, _, err = parseCodexTestSessionFrom(t, path, offset, 4, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "full parse")
}

func TestParseCodexSessionFrom_SystemMessageDoesNotRequireFullParse(t *testing.T) {
	t.Parallel()

	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON("inc-system", "/tmp", "codex_cli_rs", testkit.TimeEarly),
		testjsonl.CodexMsgJSON("user", "hello", testkit.TimeEarlyS1),
	)
	path := testkit.CreateFile(t, "codex-system-inc.jsonl", initial)

	info, err := os.Stat(path)
	require.NoError(t, err)
	offset := info.Size()

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(testjsonl.JoinJSONL(
		testjsonl.CodexMsgJSON("user", "# AGENTS.md instructions\n<INSTRUCTIONS>some instructions</INSTRUCTIONS>", testkit.TimeLate),
	))
	require.NoError(t, err)
	require.NoError(t, f.Close())

	newMsgs, endedAt, _, err := parseCodexTestSessionFrom(t, path, offset, 1, false)
	require.NoError(t, err)
	assert.Empty(t, newMsgs)
	assert.False(t, endedAt.IsZero())
}

func TestParseCodexSessionFrom_RunningNotificationRequiresFullParse(t *testing.T) {
	t.Parallel()

	childID := "019c9c96-6ee7-77c0-ba4c-380f844289d5"
	running := "<subagent_notification>\n" +
		"{\"agent_id\":\"" + childID + "\",\"status\":{\"running\":\"Still working\"}}\n" +
		"</subagent_notification>"
	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON("inc-running", "/tmp", "codex_cli_rs", testkit.TimeEarly),
		testjsonl.CodexMsgJSON("user", "hello", testkit.TimeEarlyS1),
	)
	path := testkit.CreateFile(t, "codex-running-inc.jsonl", initial)

	info, err := os.Stat(path)
	require.NoError(t, err)
	offset := info.Size()

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(testjsonl.JoinJSONL(
		testjsonl.CodexMsgJSON("user", running, testkit.TimeLate),
	))
	require.NoError(t, err)
	require.NoError(t, f.Close())

	_, _, _, err = parseCodexTestSessionFrom(t, path, offset, 1, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "full parse")
}

func TestParseCodexSessionFrom_NonSubagentFunctionOutputRequiresFullParse(t *testing.T) {
	t.Parallel()

	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON("inc-nonsubagent-output", "/tmp", "codex_cli_rs", testkit.TimeEarly),
		testjsonl.CodexMsgJSON("user", "hello", testkit.TimeEarlyS1),
	)
	path := testkit.CreateFile(t, "codex-nonsubagent-output-inc.jsonl", initial)

	info, err := os.Stat(path)
	require.NoError(t, err)
	offset := info.Size()

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(testjsonl.JoinJSONL(
		testjsonl.CodexFunctionCallOutputJSON("call_other", `{"status":"ok"}`, testkit.TimeLate),
	))
	require.NoError(t, err)
	require.NoError(t, f.Close())

	_, _, _, err = parseCodexTestSessionFrom(t, path, offset, 1, false)
	require.Error(t, err)
	assert.True(t, parser.IsIncrementalFullParseFallback(err))
}

func TestParseCodexSessionFrom_SeedsModelFromTurnContext(
	t *testing.T,
) {
	t.Parallel()

	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			"model-seed", "/tmp", "codex_cli_rs", testkit.TimeEarly,
		),
		testjsonl.CodexTurnContextJSON(
			"gpt-5.4", testkit.TimeEarlyS1,
		),
		testjsonl.CodexMsgJSON("user", "hello", testkit.TimeEarlyS5),
		testjsonl.CodexMsgJSON(
			"assistant", "hi there", testkit.TimeLate,
		),
	)
	path := testkit.CreateFile(t, "model-seed.jsonl", initial)

	info, err := os.Stat(path)
	require.NoError(t, err)
	offset := info.Size()

	appended := testjsonl.JoinJSONL(
		testjsonl.CodexMsgJSON(
			"assistant", "second reply", testkit.TimeLateS5,
		),
	)
	f2, err := os.OpenFile(
		path, os.O_APPEND|os.O_WRONLY, 0o644,
	)
	require.NoError(t, err)
	_, err = f2.WriteString(appended)
	require.NoError(t, err)
	require.NoError(t, f2.Close())

	newMsgs2, _, _, err := parseCodexTestSessionFrom(t,
		path, offset, 2, false,
	)
	require.NoError(t, err)
	require.Len(t, newMsgs2, 1)
	assert.Equal(t, "gpt-5.4", newMsgs2[0].Model,
		"incremental parse should seed model from "+
			"prior turn_context via file scan")
}

func TestParseCodexSessionFrom_SeedsBoundaryAfterTurnContext(
	t *testing.T,
) {
	t.Parallel()

	// Offset lands immediately after a turn_context with no
	// following message — the exact sync boundary edge case.
	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			"tc-boundary", "/tmp", "codex_cli_rs", testkit.TimeEarly,
		),
		testjsonl.CodexTurnContextJSON(
			"gpt-5.4", testkit.TimeEarlyS1,
		),
	)
	path := testkit.CreateFile(
		t, "tc-boundary.jsonl", initial,
	)

	info, err := os.Stat(path)
	require.NoError(t, err)
	offset := info.Size()

	appended := testjsonl.JoinJSONL(
		testjsonl.CodexMsgJSON("user", "hello", testkit.TimeEarlyS5),
		testjsonl.CodexMsgJSON(
			"assistant", "world", testkit.TimeLate,
		),
	)
	f, err := os.OpenFile(
		path, os.O_APPEND|os.O_WRONLY, 0o644,
	)
	require.NoError(t, err)
	_, err = f.WriteString(appended)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	newMsgs, _, _, err := parseCodexTestSessionFrom(t,
		path, offset, 0, false,
	)
	require.NoError(t, err)
	require.Len(t, newMsgs, 2)
	assert.Equal(t, "gpt-5.4", newMsgs[0].Model,
		"user message after turn_context boundary")
	assert.Equal(t, "gpt-5.4", newMsgs[1].Model,
		"assistant message after turn_context boundary")
}

func TestParseCodexSessionFrom_EmptyModelReset(
	t *testing.T,
) {
	t.Parallel()

	// turn_context clears model to "" — incremental parse
	// must honor the reset, not retain the old model.
	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			"model-reset", "/tmp", "codex_cli_rs", testkit.TimeEarly,
		),
		testjsonl.CodexTurnContextJSON(
			"gpt-5.4", testkit.TimeEarlyS1,
		),
		testjsonl.CodexMsgJSON("user", "hello", testkit.TimeEarlyS5),
		testjsonl.CodexTurnContextJSON("", testkit.TimeLate),
	)
	path := testkit.CreateFile(
		t, "model-reset.jsonl", initial,
	)

	info, err := os.Stat(path)
	require.NoError(t, err)
	offset := info.Size()

	appended := testjsonl.JoinJSONL(
		testjsonl.CodexMsgJSON(
			"assistant", "after reset", testkit.TimeLateS5,
		),
	)
	f, err := os.OpenFile(
		path, os.O_APPEND|os.O_WRONLY, 0o644,
	)
	require.NoError(t, err)
	_, err = f.WriteString(appended)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	newMsgs, _, _, err := parseCodexTestSessionFrom(t,
		path, offset, 2, false,
	)
	require.NoError(t, err)
	require.Len(t, newMsgs, 1)
	assert.Empty(t, newMsgs[0].Model,
		"empty-model turn_context should reset model")
}

func TestSeedCodexIncrementalState_SkipsInvalidJSON(
	t *testing.T,
) {
	t.Parallel()

	// Truncated turn_context between a valid one and the
	// offset — must not override the valid model.
	validTC := testjsonl.CodexTurnContextJSON(
		"gpt-5.4", testkit.TimeEarlyS1,
	)
	truncated := `{"type":"turn_context","payload":{"model":"wrong`
	content := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			"invalid-json", "/tmp",
			"codex_cli_rs", testkit.TimeEarly,
		),
	) + validTC + "\n" + truncated + "\n"

	path := testkit.CreateFile(
		t, "invalid-tc.jsonl", content,
	)

	info, err := os.Stat(path)
	require.NoError(t, err)
	seed, err := newCodexTestProvider(t).seedCodexIncrementalState(t.Context(), path, info.Size())
	require.NoError(t, err)
	got := seed.Model
	assert.Equal(t, "gpt-5.4", got,
		"truncated turn_context should be skipped")
}

func TestSeedCodexIncrementalState_Model(t *testing.T) {
	t.Parallel()

	content := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			"model-at-offset", "/tmp",
			"codex_cli_rs", testkit.TimeEarly,
		),
		testjsonl.CodexTurnContextJSON(
			"gpt-5", testkit.TimeEarlyS1,
		),
		testjsonl.CodexMsgJSON("user", "hello", testkit.TimeEarlyS5),
		testjsonl.CodexTurnContextJSON(
			"gpt-5.4", testkit.TimeLate,
		),
		testjsonl.CodexMsgJSON("user", "bye", testkit.TimeLateS5),
	)
	path := testkit.CreateFile(
		t, "model-at-offset.jsonl", content,
	)

	t.Run("full file returns last model", func(t *testing.T) {
		t.Parallel()
		info, err := os.Stat(path)
		require.NoError(t, err)
		seed, err := newCodexTestProvider(t).seedCodexIncrementalState(t.Context(), path, info.Size())
		require.NoError(t, err)
		got := seed.Model
		assert.Equal(t, "gpt-5.4", got)
	})

	t.Run("zero offset returns empty", func(t *testing.T) {
		t.Parallel()
		seed, err := newCodexTestProvider(t).seedCodexIncrementalState(t.Context(), path, 0)
		require.NoError(t, err)
		got := seed.Model
		assert.Empty(t, got)
	})

	t.Run("nonexistent file returns error", func(t *testing.T) {
		t.Parallel()
		_, err := newCodexTestProvider(t).seedCodexIncrementalState(t.Context(), "/no/such/file", 100)
		require.Error(t, err)
	})
}

func TestSeedCodexIncrementalStatePropagatesReaderError(t *testing.T) {
	t.Parallel()
	wantErr := errors.New("prefix read failed")

	_, err := seedCodexIncrementalStateFromReader(t.Context(), parser.AgentCodex,
		iotest.ErrReader(wantErr),
		nil,
	)

	require.ErrorIs(t, err, wantErr)
}

func TestParseCodexSession_OrphanToolResultsAreNotPrompts(t *testing.T) {
	prompt := "You are a code reviewer. Review the diff."
	notification := `<subagent_notification>{"agent_id":"child-orphan","status":{"completed":"Finished successfully"}}</subagent_notification>`
	for _, prompts := range [][]string{nil, {prompt}, {prompt, "Please explain the result."}} {
		t.Run(fmt.Sprintf("%d-prompts", len(prompts)), func(t *testing.T) {
			lines := []string{
				testjsonl.CodexSessionMetaJSON("orphan-prompts", "/workspace/project", "user", testkit.TimeEarly),
				testjsonl.CodexMsgJSON("user", notification, testkit.TimeEarlyS1),
			}
			for _, text := range prompts {
				lines = append(lines, testjsonl.CodexMsgJSON("user", text, testkit.TimeEarlyS5))
			}
			sess, msgs := runCodexParserTest(t, "test.jsonl", testjsonl.JoinJSONL(lines...), false)
			require.NotNil(t, sess)
			require.Len(t, msgs, len(prompts)+1)
			assert.Equal(t, parser.SourceSubtypeToolResult, msgs[0].SourceSubtype)
			assert.Equal(t, len(prompts), sess.UserMessageCount)
			assert.Equal(t, len(prompts), codexProviderUserMessageCount(msgs))
			if len(prompts) == 0 {
				assert.Empty(t, sess.FirstMessage)
			} else {
				assert.Equal(t, prompt, sess.FirstMessage)
			}
		})
	}
}

// TestParseCodexSession_TurnAbortedNotCountedAsUser pins the
// behavior that Codex's synthetic <turn_aborted> "user" message
// (emitted when codex exec is interrupted) is filtered like other
// system messages and does not inflate UserMessageCount. Without
// this, a single-turn roborev review session whose codex process
// was killed during shutdown gets UserMessageCount=2 and falls
// through the IsAutomatedSession single-turn gate.
func TestParseCodexSession_TurnAbortedNotCountedAsUser(t *testing.T) {
	t.Parallel()
	turnAborted := "<turn_aborted>\nThe user interrupted the previous turn on purpose. " +
		"Any running unified exec processes may still be running in the background. " +
		"If any tools/commands were aborted, they may have partially executed.\n</turn_aborted>"
	content := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON("abc", "/tmp", "codex_exec", testkit.TimeEarly),
		testjsonl.CodexMsgJSON("user", "You are a code reviewer. Review the diff.", testkit.TimeEarlyS1),
		testjsonl.CodexMsgJSON("user", turnAborted, testkit.TimeEarlyS5),
	)
	sess, msgs := runCodexParserTest(t, "test.jsonl", content, false)

	require.NotNil(t, sess)
	assert.Equal(t, 1, sess.UserMessageCount,
		"<turn_aborted> synthetic must not be counted as a user message")
	for _, m := range msgs {
		assert.NotContains(t, m.Content, "<turn_aborted>",
			"<turn_aborted> synthetic must be filtered from message list")
	}
}

func TestCodexDuplicateCallIDsAttachOutputsToLatestCall(t *testing.T) {
	t.Parallel()
	const callID = "reused-call"
	content := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			"duplicate-call-ids", "/tmp", "user", testkit.TimeEarly,
		),
		testjsonl.CodexMsgJSON("user", "run both", testkit.TimeEarlyS1),
		testjsonl.CodexFunctionCallWithCallIDJSON(
			"exec_command", callID, nil, testkit.TimeEarlyS5,
		),
		testjsonl.CodexFunctionCallWithCallIDJSON(
			"apply_patch", callID, nil, testkit.TimeLate,
		),
		testjsonl.CodexFunctionCallOutputJSON(
			callID, "first result", testkit.TimeLateS5,
		),
		testjsonl.CodexFunctionCallOutputJSON(
			callID, "second result", "2024-01-01T10:01:06Z",
		),
	)

	_, msgs := runCodexParserTest(t, "duplicate-call-ids.jsonl", content, false)
	require.Len(t, msgs, 3)
	require.Len(t, msgs[1].ToolCalls, 1)
	require.Len(t, msgs[2].ToolCalls, 1)
	assert.Empty(t, msgs[1].ToolCalls[0].ResultEvents)
	require.Len(t, msgs[2].ToolCalls[0].ResultEvents, 2)
	assert.Equal(t, "first result", msgs[2].ToolCalls[0].ResultEvents[0].Content)
	assert.Equal(t, "second result", msgs[2].ToolCalls[0].ResultEvents[1].Content)
}

func TestParseCodexSession_ArrayOutputKeepsRawJSON(t *testing.T) {
	t.Parallel()
	const output = `[{"type":"text","text":"Result"},{"type":"output_text","text":" text"}]`
	content := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON("array-output", "/workspace/project", "codex-tui", testkit.TimeEarly),
		testjsonl.CodexMsgJSON("user", "Inspect", testkit.TimeEarlyS1),
		testjsonl.CodexFunctionCallWithCallIDJSON("shell", "call-array", `{}`, testkit.TimeEarlyS5),
		`{"type":"response_item","payload":{"type":"function_call_output","call_id":"call-array","output":`+output+`}}`,
	)
	_, msgs := runCodexParserTest(t, "test.jsonl", content, false)
	require.Len(t, msgs, 2)
	require.Len(t, msgs[1].ToolCalls, 1)
	require.Len(t, msgs[1].ToolCalls[0].ResultEvents, 1)
	assert.Equal(t, output, msgs[1].ToolCalls[0].ResultEvents[0].Content)
}

func TestCodexServiceTierMessages(t *testing.T) {
	settings := func(provider, tier string) string {
		return `{"type":"event_msg","payload":{"type":"thread_settings_applied","thread_settings":{"model_provider_id":"` + provider + `","service_tier":"` + tier + `"}}}`
	}
	turn := func(id string) string {
		return `{"type":"turn_context","payload":{"turn_id":"` + id + `","model":"gpt-6.1-sol"}}`
	}
	for _, tc := range []struct {
		name  string
		lines []string
		want  []string
	}{
		{"tier changes", []string{
			testjsonl.CodexSessionMetaJSON("tier-1", "/tmp", "user", testkit.TimeEarly),
			settings("openai", "priority"),
			testjsonl.CodexMsgJSON("user", "hello", testkit.TimeEarlyS1),
			testjsonl.CodexMsgJSON("assistant", "answer", testkit.TimeEarlyS5),
			testjsonl.CodexFunctionCallJSON("shell", "run command", testkit.TimeLate),
			settings("openai", "ultrafast"),
			testjsonl.CodexMsgJSON("assistant", "after tier change", testkit.TimeLate),
			settings("openai", "priority"),
			testjsonl.CodexMsgJSON("assistant", "Fast again", testkit.TimeLateS5),
			settings("azure", "priority"),
			testjsonl.CodexMsgJSON("assistant", "other provider", testkit.TimeLateS5),
			`{"type":"event_msg","payload":{"type":"thread_settings_applied","thread_settings":{"model_provider_id":"openai"}}}`,
			testjsonl.CodexMsgJSON("assistant", "missing tier", testkit.TimeLateS5),
		}, []string{"", "openai-priority", "openai-priority", "", "openai-priority", "", ""}},
		{"fork replay", []string{
			`{"type":"session_meta","payload":{"id":"child","forked_from_id":"parent","cwd":"/workspace"}}`,
			testjsonl.CodexSessionMetaJSON("parent", "/workspace", "user", testkit.TimeEarly),
			turn("parent-turn"), settings("openai", "priority"), turn("child-turn"),
			testjsonl.CodexMsgJSON("assistant", "child answer", testkit.TimeEarlyS5),
		}, []string{"openai-priority"}},
		{"image generation", []string{
			testjsonl.CodexSessionMetaJSON("image-tier", "/workspace", "user", testkit.TimeEarly),
			settings("openai", "priority"),
			testjsonl.CodexImageGenerationCallJSON(
				"call-image", "draw an image",
				testjsonl.SolidPNGBase64(1, 1, color.RGBA{A: 255}), testkit.TimeEarlyS5,
			),
		}, []string{"openai-priority"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newCodexSessionBuilder(parser.AgentCodex, false, func(string, bool) (codexParentHistory, bool) {
				return codexParentHistory{turnIDs: map[string]struct{}{"parent-turn": {}}}, true
			}, NewCodexCollectingSink(0))
			for _, line := range tc.lines {
				_, err := b.processLine(t.Context(), line)
				require.NoError(t, err)
			}
			var got []string
			for _, message := range b.sink.Messages() {
				got = append(got, message.ProviderID)
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

// A token_count that no assistant message in its turn can take becomes a
// hidden usage-only row. A cold resume rebuilds the prefix with the seed sink,
// so the seed must emit that row at the same ordinal as the full parse, or a
// tool result in the tail targets the wrong message.
func TestCodexUsageOnlyRowKeepsResumeOrdinals(t *testing.T) {
	t.Parallel()
	prefix := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			"usage-only-seed", "/workspace/project-a", "codex_cli_rs", testkit.TimeEarly,
		),
		testjsonl.CodexTurnContextJSON("gpt-5.4", testkit.TimeEarlyS1),
		testjsonl.CodexMsgJSON("user", "Run the check", "2024-01-01T10:00:02Z"),
		testjsonl.CodexMsgJSON("assistant", "Checking", "2024-01-01T10:00:03Z"),
		testjsonl.CodexTokenCountJSON("2024-01-01T10:00:04Z", 1_000, 50, 400),
		// A second model call with no message of its own, such as a
		// reasoning-only response.
		testjsonl.CodexTokenCountJSON("2024-01-01T10:00:05Z", 2_000, 80, 900),
		// A rate-limit update resends the same usage; it adds no row.
		testjsonl.CodexTokenCountJSON("2024-01-01T10:00:05Z", 2_000, 80, 900),
		testjsonl.CodexFunctionCallWithCallIDJSON(
			"shell", "call_usage_seed", map[string]any{"command": "make check"},
			"2024-01-01T10:00:06Z",
		),
	)
	path := testkit.CreateFile(t, "usage-only-seed.jsonl", prefix)
	warmProvider := newCodexTestProvider(t)
	_, prefixMessages, err := warmProvider.parseSession(path, "local", false)
	require.NoError(t, err)
	require.Len(t, prefixMessages, 4)
	assert.Equal(t, 50, prefixMessages[1].OutputTokens)
	hidden := prefixMessages[2]
	assert.Equal(t, parser.RoleAssistant, hidden.Role)
	assert.True(t, hidden.IsSystem)
	assert.Empty(t, hidden.Content)
	assert.Equal(t, "gpt-5.4", hidden.Model)
	assert.Equal(t, 2_000, hidden.ContextTokens)
	assert.Equal(t, 80, hidden.OutputTokens)
	assert.JSONEq(t,
		`{"input_tokens":1100,"output_tokens":80,"cache_read_input_tokens":900}`,
		string(hidden.TokenUsage))
	require.Len(t, prefixMessages[3].ToolCalls, 1)

	prefixInfo, err := os.Stat(path)
	require.NoError(t, err)
	tail := testjsonl.JoinJSONL(
		testjsonl.CodexFunctionCallOutputJSON(
			"call_usage_seed", "ok", "2024-01-01T10:00:07Z",
		),
		testjsonl.CodexMsgJSON("assistant", "Done", "2024-01-01T10:00:08Z"),
	)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(tail)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	warm, err := warmProvider.parseSessionFromDetailed(t.Context(),
		path, prefixInfo.Size(), len(prefixMessages), false,
	)
	require.NoError(t, err)
	cold, err := newCodexTestProvider(t).parseSessionFromDetailed(t.Context(),
		path, prefixInfo.Size(), len(prefixMessages), false,
	)
	require.NoError(t, err)
	assert.Equal(t, warm.toolCallUpdates, cold.toolCallUpdates)
	assert.Equal(t, warm.messages, cold.messages)
	require.Len(t, cold.toolCallUpdates, 1)
	assert.Equal(t, 3, cold.toolCallUpdates[0].MessageOrdinal)
	assert.True(t, cold.toolCallUpdates[0].TargetKnown)
	require.Len(t, cold.messages, 1)
	assert.Equal(t, 4, cold.messages[0].Ordinal)
}

// A reasoning row takes usage only while no newer response has passed it. The
// seed sink must apply the same rule: here the second call skips the older
// reasoning row and becomes a hidden row, so the pending call sits at ordinal
// 4. Attaching that call to the reasoning row would put it at ordinal 3.
func TestCodexUsageOnlyRowAfterReasoningKeepsResumeOrdinals(t *testing.T) {
	t.Parallel()
	prefix := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			"usage-only-reasoning-seed", "/workspace/project-a", "codex_cli_rs", testkit.TimeEarly,
		),
		testjsonl.CodexTurnContextJSON("gpt-5.4", testkit.TimeEarlyS1),
		testjsonl.CodexMsgJSON("user", "Run the check", "2024-01-01T10:00:02Z"),
		codexReasoningLine(t, "2024-01-01T10:00:03Z", []string{"Looking."}, nil, true),
		testjsonl.CodexMsgJSON("assistant", "Checking", "2024-01-01T10:00:03Z"),
		testjsonl.CodexTokenCountJSON("2024-01-01T10:00:04Z", 1_000, 50, 400),
		testjsonl.CodexTokenCountJSON("2024-01-01T10:00:05Z", 2_000, 80, 900),
		testjsonl.CodexFunctionCallWithCallIDJSON(
			"shell", "call_reasoning_seed", map[string]any{"command": "make check"},
			"2024-01-01T10:00:06Z",
		),
	)
	path := testkit.CreateFile(t, "usage-only-reasoning-seed.jsonl", prefix)
	warmProvider := newCodexTestProvider(t)
	_, prefixMessages, err := warmProvider.parseSession(path, "local", false)
	require.NoError(t, err)
	require.Len(t, prefixMessages, 5)
	assert.True(t, prefixMessages[1].HasThinking)
	assert.Empty(t, prefixMessages[1].TokenUsage)
	assert.Equal(t, 50, prefixMessages[2].OutputTokens)
	assert.True(t, prefixMessages[3].IsSystem)
	assert.Equal(t, 80, prefixMessages[3].OutputTokens)
	require.Len(t, prefixMessages[4].ToolCalls, 1)

	prefixInfo, err := os.Stat(path)
	require.NoError(t, err)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(testjsonl.CodexFunctionCallOutputJSON(
		"call_reasoning_seed", "ok", "2024-01-01T10:00:07Z",
	) + "\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())

	cold, err := newCodexTestProvider(t).parseSessionFromDetailed(t.Context(),
		path, prefixInfo.Size(), len(prefixMessages), false,
	)
	require.NoError(t, err)
	require.Len(t, cold.toolCallUpdates, 1)
	assert.Equal(t, 4, cold.toolCallUpdates[0].MessageOrdinal)
	assert.True(t, cold.toolCallUpdates[0].TargetKnown)
}

func TestCodexStartCwdFirstOwnerRecord(t *testing.T) {
	for _, tc := range []struct{ name, first, want string }{
		{"known", `"cwd":"/private",`, "/private"},
		{"unknown", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			content := `{"type":"session_meta","payload":{` + tc.first + `"id":"owner"}}` + "\n" +
				`{"type":"session_meta","payload":{"id":"foreign","cwd":"/foreign"}}` + "\n" +
				`{"type":"session_meta","payload":{"id":"owner","cwd":"/shared"}}` + "\n" +
				`{"type":"response_item","payload":{"role":"user","content":[{"type":"input_text","text":"hello"}]}}` + "\n"
			sess, _ := runCodexParserTest(t, "test.jsonl", content, false)
			require.NotNil(t, sess)
			assert.Equal(t, tc.want, sess.StartCwd)
			assert.Equal(t, "/shared", sess.Cwd)
		})
	}
}

func TestParseCodexSession_SlashCommandEnvelopes(t *testing.T) {
	const (
		model         = "<command-name>/model</command-name>\n            <command-message>model</command-message>\n            <command-args></command-args>"
		modelWithArgs = "<command-name>/model</command-name>\n<command-message>model</command-message>\n<command-args>gpt-5.5 high</command-args>"
		modelOutput   = "<local-command-stdout>Set model to gpt-5.5</local-command-stdout>"
		prompt        = "fix the failing build"
	)
	tests := []struct {
		name          string
		userTexts     []string
		wantFirst     string
		wantContents  []string
		wantUserCount int
	}{
		{
			name:          "command with empty args before a prompt",
			userTexts:     []string{model, prompt},
			wantFirst:     prompt,
			wantContents:  []string{model, prompt},
			wantUserCount: 2,
		},
		{
			name:          "command with args before a prompt",
			userTexts:     []string{modelWithArgs, prompt},
			wantFirst:     prompt,
			wantContents:  []string{modelWithArgs, prompt},
			wantUserCount: 2,
		},
		{
			name:          "command and its output before a prompt",
			userTexts:     []string{model, modelOutput, prompt},
			wantFirst:     prompt,
			wantContents:  []string{model, modelOutput, prompt},
			wantUserCount: 3,
		},
		{
			name:          "only a command and its output",
			userTexts:     []string{model, modelOutput},
			wantFirst:     "",
			wantContents:  []string{model, modelOutput},
			wantUserCount: 2,
		},
		{
			name: "prose that mentions command tags", userTexts: []string{"Why does <command-name>/model</command-name> show up as the session title?"},
			wantFirst: "Why does <command-name>/model</command-name> show up as the session title?", wantContents: []string{"Why does <command-name>/model</command-name> show up as the session title?"}, wantUserCount: 1,
		},
		{
			name:          "only a command",
			userTexts:     []string{model},
			wantFirst:     "",
			wantContents:  []string{model},
			wantUserCount: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lines := []string{testjsonl.CodexSessionMetaJSON("cmd", "/tmp", "user", testkit.TimeEarly), `{"type":"event_msg","payload":{"type":"task_started","turn_id":"external-import-turn-1"}}`}
			for i, text := range tt.userTexts {
				ts := fmt.Sprintf("2024-01-01T10:00:%02dZ", i+1)
				lines = append(lines, testjsonl.CodexMsgJSON("user", text, ts))
			}
			sess, msgs := runCodexParserTest(t, "test.jsonl", testjsonl.JoinJSONL(lines...), false)
			require.NotNil(t, sess)
			assert.Equal(t, tt.wantFirst, sess.FirstMessage)
			assert.Equal(t, tt.wantUserCount, sess.UserMessageCount)
			contents := make([]string, 0, len(msgs))
			for _, msg := range msgs {
				contents = append(contents, msg.Content)
			}
			assert.Equal(t, tt.wantContents, contents)
		})
	}
}

func TestCodexPreviewText(t *testing.T) {
	for _, tag := range []string{"command-message", "command-name", "command-args", "local-command-caveat", "local-command-stderr", "local-command-stdout", "task-notification", "system-reminder", "ide_opened_file", "ide_selection"} {
		t.Run(tag, func(t *testing.T) {
			assert.Equal(t, "repair", CodexPreviewText("<"+tag+">context</"+tag+"> repair", true))
		})
	}
	assert.Equal(t, "repair", CodexPreviewText("<command-name>x</command-name><system-reminder>y</system-reminder> repair", true))
	assert.Equal(t, "repair", CodexPreviewText("<system-reminder>outer <system-reminder>inner</system-reminder> outer</system-reminder> repair", true))
	assert.Equal(t, "repair", CodexPreviewText("<system-reminder>outer <ide_selection>inner</ide_selection> outer</system-reminder> repair", true))
	assert.Equal(t, "repair", CodexPreviewText("<system-reminder>1 < 2</system-reminder> repair", true))
	assert.Equal(t, "<system-reminder>outer <ide_selection>inner</system-reminder> repair", CodexPreviewText("<system-reminder>outer <ide_selection>inner</system-reminder> repair", true))
	assert.Equal(t, "<system-reminder>outer <system-reminder>inner</system-reminder> repair", CodexPreviewText("<system-reminder>outer <system-reminder>inner</system-reminder> repair", true))
	assert.Equal(t, "<command-name>unclosed", CodexPreviewText("<command-name>unclosed", true))
	assert.Equal(t, "<system-reminder>unclosed", CodexPreviewText("<command-name>x</command-name> <system-reminder>unclosed", true))
	assert.Equal(t, "Explain <command-name>x</command-name>", CodexPreviewText("Explain <command-name>x</command-name>", true))
	assert.Equal(t, "/tmp is full, find out why", CodexPreviewText("/tmp is full, find out why", true))
	assert.Equal(t, "then explain the change", CodexPreviewText("<command-name>/model</command-name> then explain the change", true))
	assert.Empty(t, CodexPreviewText("This session is being continued", true))
	assert.Equal(t, "<command-name>x</command-name>", CodexPreviewText("<command-name>x</command-name>", false))
}

func TestCodexNativePreviewAfterImport(t *testing.T) {
	for _, prompt := range []string{"This session is being continued"} {
		t.Run(prompt, func(t *testing.T) {
			lines := testjsonl.JoinJSONL(
				testjsonl.CodexSessionMetaJSON("native", "/work/project", "user", testkit.TimeEarly),
				`{"type":"event_msg","payload":{"type":"task_started","turn_id":"external-import-turn-1"}}`,
				testjsonl.CodexMsgJSON("user", "<command-name>/model</command-name>", testkit.TimeEarlyS1),
				testjsonl.CodexTurnContextWithIDJSON("gpt-5", "native-turn", testkit.TimeEarlyS5),
				testjsonl.CodexMsgJSON("user", prompt, testkit.TimeEarlyS5),
			)
			session, messages := runCodexParserTest(t, "test.jsonl", lines, false)
			require.NotNil(t, session)
			assert.Equal(t, prompt, session.FirstMessage)
			require.Len(t, messages, 2)
			assert.True(t, messages[0].CodexImported)
			assert.False(t, messages[1].CodexImported)
			assert.Equal(t, prompt, messages[1].Content)
		})
	}
}

// codeModeExecCall returns a Codex code-mode exec call line.
func codeModeExecCall(t *testing.T, callID, script string) string {
	t.Helper()
	input, err := json.Marshal(script)
	require.NoError(t, err)
	return `{"timestamp":"2026-07-08T03:20:43.339Z","type":"response_item","payload":{"type":"custom_tool_call","status":"completed","call_id":"` +
		callID + `","name":"exec","input":` + string(input) + `}}`
}

func TestCodexDirectCommandFailures(t *testing.T) {
	t.Parallel()
	const path = "../testdata/data-version-corpus/codex/2026/12/28/rollout-2026-12-28T11-00-00-11111111-2222-4333-8444-555555555502.jsonl"
	_, msgs, err := parseCodexTestSession(t, path, "local", false)
	require.NoError(t, err)
	require.Len(t, msgs, 3)
	require.Len(t, msgs[1].ToolCalls, 1)
	require.Len(t, msgs[2].ToolCalls, 1)
	assertToolResultEvents(t, msgs[1].ToolCalls[0].ResultEvents, []parser.ParsedToolResultEvent{
		{ToolUseID: "build", Source: "item_completed", Status: "errored"},
		{ToolUseID: "build", Source: "function_call_output", Status: "errored", Content: "missing target"},
	})
	assertToolResultEvents(t, msgs[2].ToolCalls[0].ResultEvents, []parser.ParsedToolResultEvent{
		{ToolUseID: "check", Source: "function_call_output", Content: "Process exited with code 1"},
		{ToolUseID: "check", Source: "item_completed", Status: "errored"},
	})
}

func TestCodexCompletedPatchEvents(t *testing.T) {
	const changes = `{"a.go":{"type":"update","unified_diff":"@@\n-old\n+new","move_path":"renamed.go"},"b.go":{"type":"add","content":"package b"}}`
	item := func(id, status string) string {
		return `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"FileChange","id":"` + id + `","status":"` + status + `","stdout":"done","changes":` + changes + `}}}`
	}
	legacy := func(id string, success bool) string {
		return fmt.Sprintf(`{"type":"event_msg","payload":{"type":"patch_apply_end","call_id":%q,"success":%t,"stdout":"done","changes":%s}}`, id, success, changes)
	}
	top := `{"type":"response_item","payload":{"type":"custom_tool_call","call_id":"patch","name":"apply_patch","input":"*** Begin Patch\n*** Add File: a.go\n+x\n*** End Patch"}}`
	for _, tc := range []struct {
		name  string
		lines []string
		want  int
	}{
		{"completed item", []string{item("patch", "completed")}, 2},
		{"applied legacy", []string{legacy("patch", true)}, 2},
		{"failed item", []string{item("patch", "failed")}, 0},
		{"declined item", []string{item("patch", "declined")}, 0},
		{"failed legacy", []string{legacy("patch", false)}, 0},
		{"legacy without changes", []string{`{"type":"event_msg","payload":{"type":"patch_apply_end","call_id":"patch","success":true}}`}, 0},
		{"top level and item", []string{top, item("patch", "completed")}, 1},
		{"top level and legacy", []string{top, legacy("patch", true)}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			{
				prefix := []string{testjsonl.CodexSessionMetaJSON("patch-inc", "/workspace", "codex-tui", testkit.TimeEarly), testjsonl.CodexMsgJSON("user", "edit", testkit.TimeEarlyS1)}
				prefix = append(prefix, tc.lines[:len(tc.lines)-1]...)
				initial := testjsonl.JoinJSONL(prefix...)
				path := testkit.CreateFile(t, "patch.jsonl", initial)
				_, prior, err := parseCodexTestSession(t, path, "local", false)
				require.NoError(t, err)
				f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
				require.NoError(t, err)
				_, err = f.WriteString(testjsonl.JoinJSONL(tc.lines[len(tc.lines)-1]))
				require.NoError(t, err)
				require.NoError(t, f.Close())
				added, _, _, err := parseCodexTestSessionFrom(t, path, int64(len(initial)), len(prior), false)
				require.NoError(t, err)
				var calls []parser.ParsedToolCall
				for _, m := range append(prior, added...) {
					calls = append(calls, m.ToolCalls...)
				}
				require.Len(t, calls, tc.want)
				if tc.want == 2 {
					assert.Equal(t, []string{"a.go", "b.go"}, []string{calls[0].FilePath, calls[1].FilePath})
				}
			}
			lines := append([]string{testjsonl.CodexSessionMetaJSON("patch-event", "/workspace", "codex-tui", testkit.TimeEarly), testjsonl.CodexMsgJSON("user", "edit", testkit.TimeEarlyS1)}, tc.lines...)
			_, msgs := runCodexParserTest(t, "test.jsonl", testjsonl.JoinJSONL(lines...), false)
			var calls []parser.ParsedToolCall
			for _, m := range msgs {
				calls = append(calls, m.ToolCalls...)
			}
			require.Len(t, calls, tc.want)
			if tc.want == 2 {
				assert.Equal(t, []string{"a.go", "b.go"}, []string{calls[0].FilePath, calls[1].FilePath})
				assert.NotEqual(t, calls[0].ToolUseID, calls[1].ToolUseID)
				for _, call := range calls {
					require.Len(t, call.ResultEvents, 1)
					assert.Equal(t, "done", call.ResultEvents[0].Content)
				}
				assert.Contains(t, calls[0].InputJSON, "-old")
				assert.JSONEq(t, `{"path":"a.go","kind":{"type":"update","move_path":"renamed.go"},"diff":"@@\n-old\n+new"}`, calls[0].InputJSON)
				assert.JSONEq(t, `{"path":"b.go","kind":{"type":"add","move_path":null},"diff":"package b"}`, calls[1].InputJSON)
			}
		})
	}
}

func TestCodexPatchEventDoesNotTakeTokenUsage(t *testing.T) {
	t.Parallel()
	content := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON("patch-usage", "/workspace", "codex-tui", testkit.TimeEarly),
		testjsonl.CodexMsgJSON("user", "edit", testkit.TimeEarlyS1),
		codeModeExecCall(t, "exec", `const patch = "*** Begin Patch\n*** Add File: a.go\n+a\n*** End Patch"; await tools.apply_patch(patch);`),
		`{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"FileChange","id":"patch","status":"completed","changes":{"a.go":{"type":"add","content":"a"}}}}}`,
		testjsonl.CodexFunctionCallOutputJSON("exec", "done", testkit.TimeEarlyS5),
		testjsonl.CodexTokenCountJSON(testkit.TimeEarlyS5, 10000, 500, 6000),
	)
	_, msgs := runCodexParserTest(t, "test.jsonl", content, false)
	require.Len(t, msgs, 3)
	assert.Equal(t, 500, msgs[1].OutputTokens)
	assert.Empty(t, msgs[2].TokenUsage)
}

func TestCodexHostedToolCalls(t *testing.T) {
	data, err := os.ReadFile("../testdata/data-version-corpus/codex/2026/12/21/rollout-2026-12-21T01-00-00-12345678-1234-4234-8234-123456789abd.jsonl")
	require.NoError(t, err)
	session, msgs := runCodexParserTest(t, "test.jsonl", string(data), false)
	assert.Contains(t, session.ID, "12345678-1234-4234-8234-123456789abd")
	require.Len(t, msgs, 4)
	for i, want := range []struct{ name, id, text string }{
		{"web_search", "web", "fts syntax"},
		{"local_shell", "cmd", "git status"},
		{"tool_search", "tools", "lookup manual"},
	} {
		msg := msgs[i+1]
		require.Len(t, msg.ToolCalls, 1)
		call := msg.ToolCalls[0]
		assert.Equal(t, want.name, call.ToolName)
		assert.Equal(t, want.id, call.ToolUseID)
		assert.Contains(t, msg.Content, want.text)
		if call.ToolName == "local_shell" {
			assert.JSONEq(t, `["git","status"]`, gjson.Get(call.InputJSON, "command").Raw)
			assert.Contains(t, call.InputJSON, "git status")
			assert.Equal(t, "[Bash]\n$ git status", msg.Content)
		} else {
			assert.Contains(t, call.InputJSON, want.text)
		}
		for _, agent := range []parser.AgentType{parser.AgentCodex, ""} {
			assert.Contains(t, parser.ToolUseRenderingCandidates(agent, call.Category, call.ToolName, call.InputJSON),
				parser.ToolUseRenderingPair{Full: msg.Content, Redacted: "[" + call.Category + "]"})
		}
		assert.NotContains(t, call.InputJSON, "private")
	}
}

func TestCodexSearchCallsKeepCheckpoint(t *testing.T) {
	b := newCodexSessionBuilder(parser.AgentCodex, false, nil, NewCodexCollectingSink(0))
	for i := range 10 {
		for _, kind := range []string{"web_search_call", "tool_search_call"} {
			payload := gjson.Parse(fmt.Sprintf(`{"type":%q,"id":"%s%d"}`, kind, kind, i))
			b.handleResponseItem(t.Context(), payload, time.Time{})
		}
	}
	assert.Zero(t, b.PendingCallCount)
	assert.False(t, b.PendingCallsOverflow)
	assert.Empty(t, b.callNames)
}

func TestCodexLocalShellLaunchNeedsFullParse(t *testing.T) {
	b := newCodexSessionBuilder(parser.AgentCodex, false, nil, NewCodexCollectingSink(0))
	assert.True(t, b.codexIncrementalNeedsFullParse(`{"type":"response_item","payload":{"type":"local_shell_call","action":{"type":"exec","command":["claude","-p","--session-id","`+testkit.LaunchedID+`","hello"]}}}`))
}

func TestCodexWebSearchQueryAppearsOnce(t *testing.T) {
	assert.Equal(t, "[Tool: web_search]\nfirst\nsecond", parser.CodexHostedRendering("web_search", `{"query":"first","queries":["first","second"]}`))
}

func TestCodexLocalShellSkillRead(t *testing.T) {
	content := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON("shell-skill", "/workspace", "user", testkit.TimeEarly),
		testjsonl.CodexMsgJSON("user", "read skill", testkit.TimeEarlyS1),
		`{"type":"response_item","payload":{"type":"local_shell_call","action":{"type":"exec","command":["cat","skills/inspect/SKILL.md"]}}}`,
	)
	_, msgs := runCodexParserTest(t, "test.jsonl", content, false)
	require.Len(t, msgs, 2)
	require.Len(t, msgs[1].ToolCalls, 1)
	assert.Equal(t, "inspect", msgs[1].ToolCalls[0].SkillName)
}

func TestCodexHostedSearchKeepsQuerySpacing(t *testing.T) {
	assert.Equal(t, "[Tool: tool_search]\n find docs ", parser.CodexHostedRendering("tool_search", `{"query":" find docs "}`))
}

func TestCodexDirectSkillDeduplication(t *testing.T) {
	meta := testjsonl.CodexSessionMetaJSON("abc", "/tmp", "user", testkit.TimeEarly)
	prompt := testjsonl.CodexMsgJSON("user", "$review", testkit.TimeEarlyS1)
	expansion := testjsonl.CodexMsgJSON("user", "<skill>\n<name>review</name>\n<path>/skills/review/SKILL.md</path>\nInstructions</skill>", testkit.TimeEarlyS1)
	read := testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", "read", map[string]any{"cmd": "cat /skills/review/SKILL.md"}, testkit.TimeEarlyS5)

	t.Run("plugin name", func(t *testing.T) {
		content := testjsonl.JoinJSONL(meta,
			testjsonl.CodexMsgJSON("user", "$pr:pr", testkit.TimeEarlyS1),
			testjsonl.CodexMsgJSON("user", "<skill><name>pr:pr</name><path>/skills/pr/SKILL.md</path></skill>", testkit.TimeEarlyS1),
			testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", "read", map[string]any{"cmd": "cat /skills/pr/SKILL.md"}, testkit.TimeEarlyS5))
		_, msgs := runCodexParserTest(t, "plugin.jsonl", content, false)
		require.Len(t, msgs, 2)
		assert.Equal(t, []parser.SkillInvocation{{SkillName: "pr"}}, msgs[0].DirectSkills)
		require.Len(t, msgs[1].ToolCalls, 1)
		assert.Empty(t, msgs[1].ToolCalls[0].SkillName)
	})

	t.Run("same name from two plugins", func(t *testing.T) {
		typed := func(plugin string) string {
			return testjsonl.CodexMsgJSON("user", "<skill><name>"+plugin+":review</name><path>/plugins/"+plugin+"/skills/review/SKILL.md</path></skill>", testkit.TimeEarlyS1)
		}
		both := testjsonl.JoinJSONL(meta,
			testjsonl.CodexMsgJSON("user", "$alpha:review $beta:review", testkit.TimeEarlyS1),
			typed("alpha"), typed("beta"), typed("alpha"))
		_, msgs := runCodexParserTest(t, "both.jsonl", both, false)
		require.Len(t, msgs, 1)
		assert.Equal(t, []parser.SkillInvocation{{SkillName: "review"}}, msgs[0].DirectSkills)
	})

	t.Run("interrupted replay", func(t *testing.T) {
		content := testjsonl.JoinJSONL(meta, prompt, expansion,
			testjsonl.CodexMsgJSON("user", "<turn_aborted>\ninterrupted", testkit.TimeEarlyS5), prompt, expansion)
		_, msgs := runCodexParserTest(t, "replay.jsonl", content, false)
		require.Len(t, msgs, 1)
		assert.Equal(t, []parser.SkillInvocation{{SkillName: "review"}}, msgs[0].DirectSkills)
	})

	t.Run("another prompt in the same turn", func(t *testing.T) {
		prefix := testjsonl.JoinJSONL(meta, `{"type":"turn_context","payload":{"turn_id":"first"}}`, prompt, expansion)
		content := prefix + testjsonl.JoinJSONL(testjsonl.CodexMsgJSON("user", "Focus on tests", testkit.TimeEarlyS5), read,
			`{"type":"turn_context","payload":{"turn_id":"second"}}`, read)
		_, msgs := runCodexParserTest(t, "turn.jsonl", content, false)
		require.Len(t, msgs, 4)
		require.Len(t, msgs[2].ToolCalls, 1)
		require.Len(t, msgs[3].ToolCalls, 1)
		assert.Empty(t, msgs[2].ToolCalls[0].SkillName)
		assert.Equal(t, "review", msgs[3].ToolCalls[0].SkillName)

		path := testkit.CreateFile(t, "tail.jsonl", content)
		_, _, _, err := parseCodexTestSessionFrom(t, path, int64(len(prefix)), 1, false)
		require.True(t, parser.IsIncrementalFullParseFallback(err))
		assert.Equal(t, "skill after stored prompt", parser.FullParseReason(err))
	})
}

func TestCodexTypedSkillName(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "review-folder", "SKILL.md")
	require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o700))
	require.NoError(t, os.WriteFile(file, []byte("---\nname: from-file\n---\n"), 0o600))
	for _, tc := range []struct{ name, path, recorded, want string }{
		{"file name field", file, "recorded", "from-file"},
		{"recorded name", "SKILL.md", "recorded", "recorded"},
		{"folder name", "/missing/folder/SKILL.md", "$bad", "folder"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newCodexSessionBuilder(parser.AgentCodex, false, nil, NewCodexCollectingSink(0))
			got := b.typedSkill(t.Context(), "<skill><name>"+tc.recorded+"</name><path>"+tc.path+"</path></skill>")
			assert.Equal(t, tc.want, got.SkillName)
		})
	}
}

func TestCodexTypedSkillNeedsCompleteBlock(t *testing.T) {
	for name, text := range map[string]string{
		"unclosed":      "<skill><name>review</name><path>/skills/review/SKILL.md</path>",
		"trailing text": "<skill><name>review</name><path>/skills/review/SKILL.md</path></skill> why?",
		"not SKILL.md":  "<skill><name>review</name><path>/skills/review/notes.md</path></skill>",
		"SKILL.md tail": "<skill><name>review</name><path>/skills/review/MYSKILL.md</path></skill>",
	} {
		t.Run(name, func(t *testing.T) {
			b := newCodexSessionBuilder(parser.AgentCodex, false, nil, NewCodexCollectingSink(0))
			assert.Empty(t, b.typedSkill(t.Context(), text).SkillName)
		})
	}
}

func TestCodexRewindTurns(t *testing.T) {
	const ts = "2026-12-13T11:00:00Z"
	const event = `{"type":"event_msg","payload":{"type":"user_message"}}`
	const completed = `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage"}}}`
	const rollback = `{"type":"event_msg","payload":{"type":"thread_rolled_back","num_turns":1}}`
	assert.True(t, codexIncrementalNeedsFullParse(rollback))
	for _, raw := range []string{"true", "1.5"} {
		bad := strings.Replace(rollback, ":1", ":"+raw, 1)
		sess, _ := runCodexParserTest(t, "", testjsonl.JoinJSONL(testjsonl.CodexMsgJSON("user", "keep", ts), event, bad), true)
		assert.Equal(t, 1, sess.UserMessageCount, raw)
	}
	user := func(text string) string { return testjsonl.CodexMsgJSON("user", text, ts) }
	reply := testjsonl.CodexMsgJSON("assistant", "reply", ts)
	for name, item := range codexRewindItems(user, event, completed) {
		t.Run(name, func(t *testing.T) {
			content := testjsonl.JoinJSONL(user("first"), event, item, reply, user(`<hook_prompt hook_run_id="stop:abc">hint</hook_prompt>`), rollback, user("replacement"))
			sess, msgs := runCodexParserTest(t, "", content, true)
			require.GreaterOrEqual(t, len(msgs), 3)
			assert.False(t, msgs[0].IsSystem)
			assert.Equal(t, "first", sess.FirstMessage)
			assert.Equal(t, 2, sess.UserMessageCount)
			for _, m := range msgs[1 : len(msgs)-1] {
				assert.Equal(t, parser.SourceSubtypeWithdrawn, m.SourceSubtype)
			}
		})
	}
	const image = `{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_image","detail":"auto","image_url":"data:image/png;base64,AAEC"}]}}`
	notice := user(`<subagent_notification>{"agent_id":"child","status":{"completed":"done"}}</subagent_notification>`)
	content := testjsonl.JoinJSONL(image, event, user("kept"), event, user("discard"), event, notice, rollback)
	sess, msgs := runCodexParserTest(t, "", content, true)
	require.Len(t, msgs, 4)
	assert.Equal(t, "kept", sess.FirstMessage)
	assert.Equal(t, parser.SourceSubtypeWithdrawn, msgs[2].SourceSubtype)
	assert.True(t, msgs[3].IsSystem)
	content += "\n" + testjsonl.JoinJSONL(strings.Replace(rollback, ":1", ":9", 1), user("replacement"))
	sess, msgs = runCodexParserTest(t, "", content, true)
	assert.Equal(t, "replacement", sess.FirstMessage)
	assert.Equal(t, 1, sess.UserMessageCount)
	assert.True(t, msgs[1].IsSystem)
}

func codexRewindItems(user func(string) string, event, completed string) map[string]string {
	return map[string]string{
		"missing":   user("second"),
		"cleanup":   testjsonl.JoinJSONL(user("second"), user("# AGENTS.md instructions cleanup\n<INSTRUCTIONS>old rules</INSTRUCTIONS>")),
		"rules":     testjsonl.JoinJSONL(user("second"), user("# AGENTS.md instructions for /project\n\n<INSTRUCTIONS>rules</INSTRUCTIONS>")),
		"warning":   testjsonl.JoinJSONL(user("second"), user("Warning: The maximum number of unified exec processes you can keep open is 60")),
		"internal":  testjsonl.JoinJSONL(user("second"), user(`<codex_internal_context source="hook">hint</codex_internal_context>`)),
		"ide":       testjsonl.JoinJSONL(user("second"), user("<external_ide>hint</external_ide>")),
		"malformed": testjsonl.JoinJSONL(user("second"), "{"),
		"filtered":  testjsonl.JoinJSONL(user("# AGENTS.md is stale"), event),
		"paginated": testjsonl.JoinJSONL(user("second"), completed),
		"import":    testjsonl.JoinJSONL(`{"type":"event_msg","payload":{"type":"task_started","turn_id":"external-import-turn-1"}}`, event, user("second")),
		"agent":     `{"type":"response_item","payload":{"type":"agent_message","author":"/root/child","recipient":"/root","content":[{"type":"input_text","text":"done"}]}}`,
	}
}

func TestCodexInterruptedTurn(t *testing.T) {
	t.Parallel()
	const path = "../testdata/data-version-corpus/codex/2026/12/21/rollout-2026-12-21T12-00-00-0198c0de-0000-7000-8000-000000004714.jsonl"
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	offset := strings.Index(string(data), `{"timestamp":"2026-12-21T12:00:06Z"`)
	require.Positive(t, offset)
	before, prior := runCodexParserTest(t, "before.jsonl", string(data[:offset]), false)
	require.Len(t, prior, 2)

	session, msgs, err := parseCodexTestSession(t, path, "local", false)
	require.NoError(t, err)
	require.Len(t, msgs, 3)
	assert.Equal(t, before.ID, session.ID)
	assert.Equal(t, parser.TerminationClean, session.TerminationStatus)
	assert.Equal(t, 1, session.UserMessageCount)
	mark := msgs[2]
	assert.Equal(t, parser.RoleSystem, mark.Role)
	assert.True(t, mark.IsSystem)
	assert.Equal(t, "system", mark.SourceType)
	assert.Equal(t, "interrupted", mark.SourceSubtype)
	assert.Equal(t, "[Request interrupted by user]", mark.Content)
	assert.Equal(t, "2026-12-21T12:00:06Z", mark.Timestamp.UTC().Format(time.RFC3339))

	added, _, _, err := parseCodexTestSessionFrom(t, path, int64(offset), len(prior), false)
	require.NoError(t, err)
	require.Len(t, added, 1)
	assert.Equal(t, mark.Ordinal, added[0].Ordinal)
	assert.Equal(t, parser.RoleSystem, added[0].Role)
	assert.Equal(t, mark.SourceSubtype, added[0].SourceSubtype)
	assert.True(t, added[0].IsSystem)
	other := strings.Replace(string(data), `"reason":"interrupted"`, `"reason":"replaced"`, 1)
	_, msgs = runCodexParserTest(t, "replaced.jsonl", other, false)
	assert.Len(t, msgs, 2, "a replaced turn is not a user interruption")

	denials := strings.Replace(string(data), `"reason":"interrupted"`, `"reason":"interrupted","error":{"codex_error_info":"too_many_denials"}`, 1)
	session, msgs = runCodexParserTest(t, "denials.jsonl", denials, false)
	assert.Equal(t, parser.TerminationToolCallPending, session.TerminationStatus)
	assert.Len(t, msgs, 2, "a safety stop is not a user interruption")

	child := strings.Replace(string(data), `"cwd"`, `"source":{"subagent":{"thread_spawn":{"parent_thread_id":"parent"}}},"cwd"`, 1)
	session, msgs = runCodexParserTest(t, "subagent.jsonl", child, false)
	assert.Equal(t, parser.TerminationClean, session.TerminationStatus)
	assert.Len(t, msgs, 2, "a parent can interrupt its own subagent")

	lateUsage := string(data) + `{"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":10,"output_tokens":3,"total_tokens":13}}}}`
	_, msgs = runCodexParserTest(t, "late-usage.jsonl", lateUsage, false)
	require.Len(t, msgs, 3)
	assert.NotEmpty(t, msgs[1].TokenUsage)
}

func TestCodexUserMessageCount(t *testing.T) {
	t.Parallel()
	content := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			"umc-test", "/Users/alice/code/app", "user", testkit.TimeEarly,
		),
		testjsonl.CodexMsgJSON("user", "Fix the tests", testkit.TimeEarlyS1),
		testjsonl.CodexFunctionCallJSON(
			"shell_command", "Running tests", testkit.TimeEarlyS5,
		),
		testjsonl.CodexMsgJSON("assistant", "Tests pass now", testkit.TimeLate),
		testjsonl.CodexMsgJSON("user", "Great, thanks", testkit.TimeLateS5),
	)

	path := testkit.CreateFile(t, "codex-umc.jsonl", content)
	sess, msgs, err := parseCodexTestSession(t, path, "local", false)
	require.NoError(t, err, "ParseCodexSession")
	require.NotNil(t, sess, "session")
	require.Len(t, msgs, 4, "messages")
	// 2 user messages with real text content.
	assert.Equal(t, 2, sess.UserMessageCount, "UserMessageCount")
}

func TestCodexSessionTimestampSemantics(t *testing.T) {
	t.Run("invalid timestamp logs warning", func(t *testing.T) {
		content := testjsonl.CodexMsgJSON("user", "hello", "garbage") + "\n"
		path := testkit.CreateFile(t, "codex-ts-invalid.jsonl", content)
		buf := testkit.CaptureLog(t)

		sess, msgs, err := parseCodexTestSession(t, path, "local", false)
		require.NoError(t, err, "ParseCodexSession")

		testkit.AssertZeroTimestamp(t, sess.StartedAt, "StartedAt")
		require.Len(t, msgs, 1, "messages")
		testkit.AssertZeroTimestamp(t, msgs[0].Timestamp, "msg timestamp")
		testkit.AssertLogContains(t, buf,
			"unparseable timestamp", "garbage",
		)
	})

	t.Run("very long invalid timestamp is truncated in log", func(t *testing.T) {
		longInvalid := strings.Repeat("x", 200)
		content := testjsonl.CodexMsgJSON("user", "hello", longInvalid) + "\n"
		path := testkit.CreateFile(t, "codex-ts-long-invalid.jsonl", content)
		buf := testkit.CaptureLog(t)

		_, _, err := parseCodexTestSession(t, path, "local", false)
		require.NoError(t, err, "ParseCodexSession")

		testkit.AssertLogContains(t, buf,
			"unparseable timestamp", "...",
		)
		testkit.AssertLogNotContains(t, buf, longInvalid)
	})
}

func TestParseCodexSessionOversizedLineSkipped(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("allocates large buffer")
	}

	meta := testjsonl.CodexSessionMetaJSON(
		"huge", "/tmp", "user", testkit.TimeEarly,
	) + "\n"
	prefix := `{"type":"response_item","timestamp":"` +
		testkit.TimeEarlyS1 +
		`","payload":{"role":"user","content":` +
		`[{"type":"input_text","text":"`
	suffix := `"}]}}` + "\n"

	firstLine := prefix + "hello" + suffix
	secondLine := prefix + "goodbye" + suffix
	oversizedLine := prefix +
		strings.Repeat("x", parser.MaxLineSize+1) + suffix

	// Place the oversized line between two normal lines. The two
	// normal messages differ so the assertion isolates oversized-line
	// skipping from the re-emitted-prompt dedup.
	content := meta + firstLine + oversizedLine + secondLine
	path := testkit.CreateFile(t, "oversized.jsonl", content)
	sess, msgs, err := parseCodexTestSession(t, path, "local", false)
	require.NoError(t, err, "unexpected error")
	require.NotNil(t, sess, "session")
	require.Len(t, msgs, 2, "messages (oversized skipped)")
	assert.Equal(t, 1, sess.MalformedLines, "oversized line counted as lost")
}

func TestParseCodexSession_WorktreeBranchFallback(t *testing.T) {
	t.Parallel()
	content := `{"type":"session_meta","timestamp":"2024-01-01T00:00:00Z","payload":{"id":"test-uuid","cwd":"/Users/wesm/code/agentsview-worktree-tool-call-arguments","originator":"user","git":{"branch":"worktree-tool-call-arguments"}}}` + "\n" +
		`{"type":"response_item","timestamp":"2024-01-01T00:00:01Z","payload":{"role":"user","content":[{"type":"input_text","text":"hello"}]}}` + "\n"
	path := testkit.CreateFile(t, "codex-worktree.jsonl", content)

	sess, _, err := parseCodexTestSession(t, path, "local", false)
	require.NoError(t, err, "ParseCodexSession")
	require.NotNil(t, sess, "session")
	assert.Equal(t, "agentsview", sess.Project, "project")
}

func TestCodexImportedAgentsHeading(t *testing.T) {
	lines := []string{testjsonl.CodexSessionMetaJSON("abc", "/tmp", "user", testkit.TimeEarly)}
	for i, turn := range [][2]string{
		{"List the docs.", "README.md and AGENTS.md."},
		{"# AGENTS.md cleanup\nKeep both files and update the setup steps.", "I will keep both files."},
	} {
		lines = append(lines,
			fmt.Sprintf(`{"type":"event_msg","payload":{"type":"task_started","turn_id":"external-import-turn-%d"}}`, i+1),
			fmt.Sprintf(`{"type":"event_msg","payload":{"type":"user_message","message":%q}}`, turn[0]),
			testjsonl.CodexMsgJSON("user", turn[0], testkit.TimeEarlyS1),
			fmt.Sprintf(`{"type":"event_msg","payload":{"type":"agent_message","message":%q}}`, turn[1]),
			testjsonl.CodexMsgJSON("assistant", turn[1], testkit.TimeLate),
			fmt.Sprintf(`{"type":"event_msg","payload":{"type":"task_complete","turn_id":"external-import-turn-%d"}}`, i+1),
		)
	}
	sess, msgs := runCodexParserTest(t, "test.jsonl", testjsonl.JoinJSONL(lines...), false)
	require.NotNil(t, sess)
	assert.Equal(t, 2, sess.UserMessageCount)
	require.Len(t, msgs, 4)
	assert.Equal(t, "# AGENTS.md cleanup\nKeep both files and update the setup steps.", msgs[2].Content)
}

func TestCodexDeepArguments(t *testing.T) {
	t.Parallel()
	n := parser.NestingCheckBytes/2 + 1
	args := strings.Repeat("[", n) + strings.Repeat("]", n)
	content := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON("deep", "/tmp", "user", testkit.TimeEarly),
		testjsonl.CodexMsgJSON("user", "before", testkit.TimeEarlyS1),
		testjsonl.CodexFunctionCallFieldsJSON("exec_command", args, nil, testkit.TimeEarlyS5),
		testjsonl.CodexMsgJSON("user", "after", testkit.TimeEarlyS5),
	)
	_, msgs := runCodexParserTest(t, "deep.jsonl", content, false)
	require.Len(t, msgs, 3)
	assert.Contains(t, msgs[1].Content, "$ [[[[")
	require.Len(t, msgs[1].ToolCalls, 1)
	assert.False(t, parser.ValidJSONText(msgs[1].ToolCalls[0].InputJSON))
	assert.Equal(t, "after", msgs[2].Content)
}

func TestCodexHeaderlessRolloutID(t *testing.T) {
	const prefix = "rollout-2026-09-01T11-00-00-"
	const page = revertThread + "_" + revertRollout
	for _, key := range []string{revertThread, page} {
		sess, msgs := runCodexParserTest(t, prefix+key+".jsonl", "", false)
		require.NotNil(t, sess)
		assert.Empty(t, msgs)
		assert.Equal(t, "codex:"+key, sess.ID)
	}
	line := testjsonl.CodexMsgJSON("user", "hello", "2026-09-01T11:00:00Z")
	sess, msgs := runCodexParserTest(t, prefix+revertThread+".jsonl", line+"\n", false)
	require.NotNil(t, sess)
	require.Len(t, msgs, 1)
	assert.Equal(t, "codex:"+revertThread, sess.ID)
}
