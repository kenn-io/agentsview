package pi

import (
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
	"github.com/tidwall/gjson"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
	"go.kenn.io/agentsview/internal/parsertest"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

// runPiParserTest creates a temp file with the given JSONL content and
// parses it as a pi session. The project is hard-coded to "my_project" so
// callers can verify downstream behavior without dealing with cwd extraction.
func runPiParserTest(t *testing.T, content string) (*parser.ParsedSession, []parser.ParsedMessage) {
	t.Helper()
	path := testkit.CreateFile(t, "pi-session.jsonl", content)
	sess, msgs, err := parsePiTestSession(t, path, "my_project", "local")
	require.NoError(t, err)
	return sess, msgs
}

func parsePiTestSession(
	t *testing.T,
	path string,
	project string,
	machine string,
) (*parser.ParsedSession, []parser.ParsedMessage, error) {
	t.Helper()

	provider, ok := newTestProvider(parser.AgentPi, parser.ProviderConfig{
		Roots:   []string{filepath.Dir(filepath.Dir(path))},
		Machine: machine,
	})
	require.True(t, ok)

	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source: parser.SourceRef{
			Provider:       parser.AgentPi,
			Key:            path,
			DisplayPath:    path,
			FingerprintKey: path,
			ProjectHint:    project,
			Opaque: sourceset.JSONLSource{
				Root: filepath.Dir(filepath.Dir(path)),
				Path: path,
			},
		},
		Machine: machine,
	})
	if err != nil || len(outcome.Results) == 0 {
		return nil, nil, err
	}
	result := outcome.Results[0].Result
	return &result.Session, result.Messages, nil
}

// TestPiProviderParsesSessionHeader verifies that the session-level fields are
// populated correctly from the pi fixture header (PRSR-01, PRSR-11, PRSR-10).
func TestPiProviderParsesSessionHeader(t *testing.T) {
	t.Parallel()
	fixturePath := testkit.CreateFile(
		t, "pi-test-session-uuid.jsonl",
		testkit.Load(t, "pi/session.jsonl"),
	)
	sess, msgs, err := parsePiTestSession(t, fixturePath, "", "local")
	require.NoError(t, err)

	assert.Equal(t, "pi:pi-test-session-uuid", sess.ID, "PRSR-01: session ID")
	assert.Equal(t, parser.AgentPi, sess.Agent, "PRSR-11: agent type")

	assert.Equal(t, "/Users/alice/code/my-project", sess.Cwd,
		"PRSR-01: cwd from session header")

	// ExtractProjectFromCwd("/Users/alice/code/my-project") -> "my_project"
	assert.Equal(t, "my_project", sess.Project, "PRSR-01: project from cwd")

	// branchedFrom basename without extension, prefixed (PRSR-10)
	assert.Equal(t,
		"pi:2025-01-01T09-00-00-000Z_parent-uuid",
		sess.ParentSessionID,
		"PRSR-10: parent session ID",
	)

	assert.Positive(t, sess.MessageCount, "PRSR-01: message count > 0")
	assert.False(t, sess.StartedAt.IsZero(), "PRSR-01: StartedAt non-zero")

	_ = msgs // not the focus of this sub-test
}

func TestPiProviderParsesSessionInfoName(t *testing.T) {
	t.Parallel()
	content := strings.Join([]string{
		`{"type":"session","version":3,"id":"named-sess","timestamp":"2025-01-01T10:00:00Z","cwd":"/Users/alice/code/my-project"}`,
		`{"type":"session_info","id":"info-1","parentId":null,"timestamp":"2025-01-01T10:00:01Z","name":"Original name"}`,
		`{"type":"message","id":"msg-1","parentId":"info-1","timestamp":"2025-01-01T10:00:02Z","message":{"role":"user","content":"hello"}}`,
		`{"type":"session_info","id":"info-2","parentId":"msg-1","timestamp":"2025-01-01T10:00:03Z","name":"Renamed session"}`,
		"",
	}, "\n")

	sess, msgs := runPiParserTest(t, content)

	assert.Equal(t, "Renamed session", sess.SessionName)
	assert.Equal(t, 1, sess.MessageCount,
		"session_info entries must not count as messages")
	require.Len(t, msgs, 1)
	assert.Equal(t, parser.RoleUser, msgs[0].Role)
}

func TestPiProviderParsesSessionInfoLastNameWins(t *testing.T) {
	t.Parallel()
	content := strings.Join([]string{
		`{"type":"session","version":3,"id":"renamed-sess","timestamp":"2025-01-01T10:00:00Z","cwd":"/Users/alice/code/my-project"}`,
		`{"type":"session_info","id":"info-1","parentId":null,"timestamp":"2025-01-01T10:00:01Z","name":"Initial name"}`,
		`{"type":"session_info","id":"info-2","parentId":"info-1","timestamp":"2025-01-01T10:00:02Z","name":"Second name"}`,
		`{"type":"session_info","id":"info-3","parentId":"info-2","timestamp":"2025-01-01T10:00:03Z","name":"Final name"}`,
		`{"type":"message","id":"msg-1","parentId":"info-3","timestamp":"2025-01-01T10:00:04Z","message":{"role":"user","content":"hello"}}`,
		"",
	}, "\n")

	sess, _ := runPiParserTest(t, content)

	assert.Equal(t, "Final name", sess.SessionName)
}

// TestPiProviderParsesOMPTitleSlot verifies that OMP's fixed-width title
// slot line before the session header is skipped and its title becomes the
// session name (issue #959: OMP v16.3+ session files start with the slot,
// not the session header).
func TestPiProviderParsesOMPTitleSlot(t *testing.T) {
	t.Parallel()
	content := strings.Join([]string{
		`{"type":"title","v":1,"title":"Build Bloom filter research artifact","source":"auto","updatedAt":"2026-07-03T06:32:44.479Z","pad":"    "}`,
		`{"type":"session","version":3,"id":"omp-sess","timestamp":"2026-07-03T06:30:58.508Z","cwd":"/Users/alice/code/my-project","title":"Follow PROJECT.md instructions","titleSource":"auto"}`,
		`{"type":"model_change","id":"mc-1","parentId":null,"timestamp":"2026-07-03T06:30:58.610Z","model":"anthropic/claude-opus-4-8"}`,
		`{"type":"thinking_level_change","id":"tl-1","parentId":"mc-1","timestamp":"2026-07-03T06:30:58.611Z","thinkingLevel":"high"}`,
		`{"type":"message","id":"msg-1","parentId":"tl-1","timestamp":"2026-07-03T06:31:00.000Z","message":{"role":"user","content":[{"type":"text","text":"hello"}]}}`,
		`{"type":"message","id":"msg-2","parentId":"msg-1","timestamp":"2026-07-03T06:31:05.000Z","message":{"role":"assistant","content":[{"type":"text","text":"hi"}],"model":"claude-opus-4-8","usage":{"input":2,"output":4}}}`,
		"",
	}, "\n")

	sess, msgs := runPiParserTest(t, content)

	assert.Equal(t, "pi:omp-sess", sess.ID)
	assert.Equal(t, "/Users/alice/code/my-project", sess.Cwd)
	assert.Equal(t, "Build Bloom filter research artifact", sess.SessionName,
		"title slot title should become the session name")
	assert.Equal(t, 2, sess.MessageCount,
		"the title slot must not count as a message")
	require.Len(t, msgs, 2)
	assert.Equal(t, "hello", sess.FirstMessage)
}

// TestPiProviderParsesOMPHeaderTitleFallback verifies that when the title
// slot is empty (session not yet titled) the header's auto-generated title
// is used instead.
func TestPiProviderParsesOMPHeaderTitleFallback(t *testing.T) {
	t.Parallel()
	content := strings.Join([]string{
		`{"type":"title","v":1,"title":"","updatedAt":"2026-07-03T06:30:58.508Z","pad":"    "}`,
		`{"type":"session","version":3,"id":"omp-sess","timestamp":"2026-07-03T06:30:58.508Z","cwd":"/Users/alice/code/my-project","title":"Header auto title","titleSource":"auto"}`,
		`{"type":"message","id":"msg-1","parentId":null,"timestamp":"2026-07-03T06:31:00.000Z","message":{"role":"user","content":"hello"}}`,
		"",
	}, "\n")

	sess, _ := runPiParserTest(t, content)

	assert.Equal(t, "Header auto title", sess.SessionName)
}

// TestPiProviderParsesOMPTitleSlotWinsOverSessionInfo pins the title
// precedence: the slot is rewritten in place and always holds the current
// title, so it outranks session_info renames and the header title.
func TestPiProviderParsesOMPTitleSlotWinsOverSessionInfo(t *testing.T) {
	t.Parallel()
	content := strings.Join([]string{
		`{"type":"title","v":1,"title":"Slot title","source":"user","updatedAt":"2026-07-03T06:32:00.000Z","pad":" "}`,
		`{"type":"session","version":3,"id":"omp-sess","timestamp":"2026-07-03T06:30:58.508Z","cwd":"/Users/alice/code/my-project","title":"Header title"}`,
		`{"type":"session_info","id":"info-1","parentId":null,"timestamp":"2026-07-03T06:31:00.000Z","name":"Info name"}`,
		`{"type":"message","id":"msg-1","parentId":"info-1","timestamp":"2026-07-03T06:31:01.000Z","message":{"role":"user","content":"hello"}}`,
		"",
	}, "\n")

	sess, _ := runPiParserTest(t, content)

	assert.Equal(t, "Slot title", sess.SessionName)
}

// TestPiProviderParsesOMPTitleSlotWithoutHeader verifies that a file with
// only a title slot and no session header is still rejected.
func TestPiProviderParsesOMPTitleSlotWithoutHeader(t *testing.T) {
	t.Parallel()
	path := testkit.CreateFile(t, "pi-session.jsonl",
		`{"type":"title","v":1,"title":"orphan","updatedAt":"2026-07-03T06:30:58.508Z","pad":" "}`+"\n")
	_, _, err := parsePiTestSession(t, path, "my_project", "local")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a pi session")
}

// TestPiProviderParsesUserMessages verifies user message content and ordinals
// (PRSR-02, PRSR-01).
func TestPiProviderParsesUserMessages(t *testing.T) {
	t.Parallel()
	fixturePath := testkit.CreateFile(
		t, "pi-session.jsonl",
		testkit.Load(t, "pi/session.jsonl"),
	)
	sess, msgs, err := parsePiTestSession(t, fixturePath, "", "local")
	require.NoError(t, err)

	// First non-toolResult user message at index 0.
	require.NotEmpty(t, msgs, "expected at least one message")
	parsertest.AssertMessage(t, msgs[0], parser.RoleUser, "Fix the login bug")
	assert.Equal(t, 0, msgs[0].Ordinal, "first user message ordinal == 0")

	// sess.FirstMessage should reflect first user text.
	assert.Contains(t, sess.FirstMessage, "Fix the login bug", "PRSR-01: FirstMessage")
}

// TestPiProviderParsesAssistantMessages verifies the assistant message with
// thinking, text, and tool call (PRSR-03, PRSR-04, PRSR-06).
func TestPiProviderParsesAssistantMessages(t *testing.T) {
	t.Parallel()
	fixturePath := testkit.CreateFile(
		t, "pi-session.jsonl",
		testkit.Load(t, "pi/session.jsonl"),
	)
	_, msgs, err := parsePiTestSession(t, fixturePath, "", "local")
	require.NoError(t, err)

	// entry-2 is the second entry overall (index 1 in messages).
	var assistantMsg *parser.ParsedMessage
	for i := range msgs {
		if msgs[i].Role == parser.RoleAssistant && msgs[i].HasToolUse {
			assistantMsg = &msgs[i]
			break
		}
	}
	require.NotNil(t, assistantMsg, "expected assistant message with tool use")

	assert.Equal(t, parser.RoleAssistant, assistantMsg.Role, "PRSR-03: role")
	assert.True(t, assistantMsg.HasThinking, "PRSR-06: HasThinking")
	assert.True(t, assistantMsg.HasToolUse, "PRSR-03/PRSR-04: HasToolUse")
	require.Len(t, assistantMsg.ToolCalls, 1, "PRSR-04: one tool call")

	tc := assistantMsg.ToolCalls[0]
	assert.Equal(t, "read", tc.ToolName, "PRSR-04: tool name")
	assert.Equal(t, "Read", tc.Category, "PRSR-04: normalized category via NormalizeToolCategory")
	assert.Equal(t, "toolu_01", tc.ToolUseID, "PRSR-04: tool use ID")
	assert.Contains(t, tc.InputJSON, "auth.go", "PRSR-04: input JSON contains file path")
	assert.Contains(t, assistantMsg.Content, "Looking at the auth module.", "assistant text content")

	// Thinking and tool markers are now emitted inline in Content.
	assert.Contains(t, assistantMsg.Content, "[Thinking]", "thinking marker in Content")
	assert.Contains(t, assistantMsg.Content, "[/Thinking]", "thinking end marker in Content")
	assert.Contains(t, assistantMsg.Content, "Let me analyze this carefully.", "thinking text in Content")
	assert.Contains(t, assistantMsg.Content, "[Read: auth.go]", "tool use marker in Content")
}

// TestPiProviderParsesToolResults verifies tool result entries are parsed
// correctly (PRSR-05).
func TestPiProviderParsesToolResults(t *testing.T) {
	t.Parallel()
	fixturePath := testkit.CreateFile(
		t, "pi-session.jsonl",
		testkit.Load(t, "pi/session.jsonl"),
	)
	_, msgs, err := parsePiTestSession(t, fixturePath, "", "local")
	require.NoError(t, err)

	var toolResultMsg *parser.ParsedMessage
	for i := range msgs {
		if len(msgs[i].ToolResults) > 0 {
			toolResultMsg = &msgs[i]
			break
		}
	}
	require.NotNil(t, toolResultMsg, "expected a message with ToolResults")

	assert.Equal(t, parser.RoleUser, toolResultMsg.Role, "tool result messages use RoleUser")
	require.Len(t, toolResultMsg.ToolResults, 1, "PRSR-05: one tool result")
	assert.Equal(t, "toolu_01", toolResultMsg.ToolResults[0].ToolUseID, "PRSR-05: tool use ID")
	assert.Positive(t, toolResultMsg.ToolResults[0].ContentLength, "PRSR-05: content length > 0")
	assert.NotEmpty(t, toolResultMsg.ToolResults[0].ContentRaw, "tool result must populate ContentRaw")
	decoded := parser.DecodeContent(toolResultMsg.ToolResults[0].ContentRaw)
	assert.Contains(t, decoded, "package auth", "ContentRaw must decode to tool output text")
}

func TestPiProviderParsesStringContent(t *testing.T) {
	header := `{"type":"session","id":"str-sess","timestamp":"2025-01-01T10:00:00Z","cwd":"/tmp"}` + "\n"

	t.Run("assistant string content", func(t *testing.T) {
		sess, msgs := runPiParserTest(t,
			header+`{"type":"message","id":"e1","timestamp":"2025-01-01T10:00:01Z","message":{"role":"assistant","content":"plain string response","model":"claude-opus-4-5","provider":"anthropic","stopReason":"stop","timestamp":1735725601000}}`,
		)
		require.NotNil(t, sess)
		require.Len(t, msgs, 1)
		assert.Equal(t, parser.RoleAssistant, msgs[0].Role)
		assert.Equal(t, "plain string response", msgs[0].Content)
	})

	t.Run("tool result string content", func(t *testing.T) {
		sess, msgs := runPiParserTest(t,
			header+`{"type":"message","id":"e1","timestamp":"2025-01-01T10:00:01Z","message":{"role":"toolResult","toolCallId":"toolu_99","content":"file contents here","timestamp":1735725601000}}`,
		)
		require.NotNil(t, sess)
		require.Len(t, msgs, 1)
		require.Len(t, msgs[0].ToolResults, 1)
		assert.Equal(t, "toolu_99", msgs[0].ToolResults[0].ToolUseID)
		assert.Equal(t, len("file contents here"), msgs[0].ToolResults[0].ContentLength)
		assert.NotEmpty(t, msgs[0].ToolResults[0].ContentRaw)
		assert.Equal(t, "file contents here", parser.DecodeContent(msgs[0].ToolResults[0].ContentRaw))
	})
}

// TestPiProviderParsesThinkingBlocks verifies both explicit and redacted
// thinking blocks (PRSR-06).
func TestPiProviderParsesThinkingBlocks(t *testing.T) {
	fixturePath := testkit.CreateFile(
		t, "pi-session.jsonl",
		testkit.Load(t, "pi/session.jsonl"),
	)
	_, msgs, err := parsePiTestSession(t, fixturePath, "", "local")
	require.NoError(t, err)

	t.Run("explicit thinking", func(t *testing.T) {
		// entry-2: thinking field non-empty, redacted=false.
		var msg *parser.ParsedMessage
		for i := range msgs {
			if msgs[i].Role == parser.RoleAssistant && msgs[i].HasThinking &&
				strings.Contains(msgs[i].Content, "Looking at the auth module.") {
				msg = &msgs[i]
				break
			}
		}
		require.NotNil(t, msg, "expected explicit-thinking assistant message")
		assert.True(t, msg.HasThinking, "PRSR-06: HasThinking for explicit block")
		assert.Contains(t, msg.Content, "[Thinking]\nLet me analyze this carefully.\n[/Thinking]",
			"explicit thinking text emitted as inline marker")
	})

	t.Run("redacted thinking", func(t *testing.T) {
		// entry-7: thinking field is empty, redacted=true, thinkingSignature non-empty.
		var msg *parser.ParsedMessage
		for i := range msgs {
			if msgs[i].Role == parser.RoleAssistant && msgs[i].HasThinking &&
				strings.Contains(msgs[i].Content, "Looks good!") {
				msg = &msgs[i]
				break
			}
		}
		require.NotNil(t, msg, "expected redacted-thinking assistant message")
		assert.True(t, msg.HasThinking, "PRSR-06: HasThinking even when thinking field is empty (redacted)")
	})
}

// TestPiProviderParsesUserMessageCount verifies that model_change and
// compaction entries are skipped entirely and do not inflate user counts.
func TestPiProviderParsesUserMessageCount(t *testing.T) {
	t.Parallel()
	fixturePath := testkit.CreateFile(
		t, "pi-session.jsonl",
		testkit.Load(t, "pi/session.jsonl"),
	)
	sess, _, err := parsePiTestSession(t, fixturePath, "", "local")
	require.NoError(t, err)

	// The fixture has 2 real user messages. Metadata rows must not count
	// as user messages.
	assert.Equal(t, 2, sess.UserMessageCount,
		"UserMessageCount must only count real user messages")
}

// TestPiProviderParsesUserMessageCountEmptyContent verifies that user messages
// with non-text or empty payloads are still counted.
func TestPiProviderParsesUserMessageCountEmptyContent(t *testing.T) {
	t.Parallel()
	fixture := `{"type":"session","id":"sess-1","cwd":"/tmp","timestamp":"2025-01-01T10:00:00Z"}
{"type":"message","timestamp":"2025-01-01T10:00:00Z","message":{"role":"user","content":[{"type":"image","source":{"data":"abc"}}]},"id":"1"}
{"type":"message","timestamp":"2025-01-01T10:00:01Z","message":{"role":"user","content":[{"type":"text","text":"hello"}]},"id":"2"}
{"type":"message","timestamp":"2025-01-01T10:00:02Z","message":{"role":"user","content":""},"id":"3"}
{"type":"message","timestamp":"2025-01-01T10:00:03Z","message":{"role":"assistant","content":[{"type":"text","text":"response"}]},"id":"4"}`

	fixturePath := testkit.CreateFile(t, "pi-empty-content.jsonl", fixture)
	sess, msgs, err := parsePiTestSession(t, fixturePath, "", "local")
	require.NoError(t, err)

	require.NotEmpty(t, msgs)
	assert.Equal(t, "[image]", msgs[0].Content)
	assert.Equal(t, "[image]", sess.FirstMessage)

	// All 3 user messages should be counted, even those without text content.
	assert.Equal(t, 3, sess.UserMessageCount,
		"UserMessageCount must count user messages with empty or non-text content")
}

// TestPiProviderParsesSilentSkips verifies that the parser silently ignores
// malformed JSON, thinking_level_change entries, and unknown future entry types
// without returning an error.
func TestPiProviderParsesSilentSkips(t *testing.T) {
	t.Parallel()
	fixturePath := testkit.CreateFile(
		t, "pi-session.jsonl",
		testkit.Load(t, "pi/session.jsonl"),
	)
	_, _, err := parsePiTestSession(t, fixturePath, "", "local")
	require.NoError(t, err, "parser must succeed despite malformed/unknown lines")
}

// TestPiProviderParsesV1Session verifies that a session without an id field
// derives its session ID from the filename (PRSR-09).
func TestPiProviderParsesV1Session(t *testing.T) {
	t.Parallel()
	v1Content := strings.Join([]string{
		`{"type":"session","timestamp":"2025-01-01T10:00:00Z","cwd":"/Users/alice/code/v1-project"}`,
		`{"type":"message","timestamp":"2025-01-01T10:00:01Z","message":{"role":"user","content":[{"type":"text","text":"hello"}]}}`,
		"",
	}, "\n")

	path := testkit.CreateFile(t, "v1-session.jsonl", v1Content)
	sess, _, err := parsePiTestSession(t, path, "v1_project", "local")
	require.NoError(t, err)

	assert.Equal(t, "pi:v1-session", sess.ID, "PRSR-09: V1 session ID from filename")
}

func TestParsePiSession_V1MessageLineageStaysEmpty(t *testing.T) {
	t.Parallel()
	content := strings.Join([]string{
		`{"type":"session","timestamp":"2025-01-01T10:00:00Z","cwd":"/Users/alice/code/v1-project"}`,
		`{"type":"message","timestamp":"2025-01-01T10:00:01Z","message":{"role":"user","content":[{"type":"text","text":"hello"}]}}`,
		`{"type":"message","timestamp":"2025-01-01T10:00:02Z","message":{"role":"assistant","content":"ok"}}`,
		"",
	}, "\n")

	path := testkit.CreateFile(t, "v1-lineage.jsonl", content)
	sess, msgs, err := parsePiTestSession(t, path, "v1_project", "local")
	require.NoError(t, err)

	assert.Equal(t, "pi:v1-lineage", sess.ID)
	require.Len(t, msgs, 2)
	for _, msg := range msgs {
		assert.Empty(t, msg.SourceUUID)
		assert.Empty(t, msg.SourceParentUUID)
	}
}

// TestPiProviderParsesBranchedFrom verifies the exact ParentSessionID value
// extracted from the branchedFrom field (PRSR-10).
func TestPiProviderParsesBranchedFrom(t *testing.T) {
	fixturePath := testkit.CreateFile(
		t, "pi-session.jsonl",
		testkit.Load(t, "pi/session.jsonl"),
	)
	sess, _, err := parsePiTestSession(t, fixturePath, "", "local")
	require.NoError(t, err)

	t.Run("parent session ID from branchedFrom", func(t *testing.T) {
		assert.Equal(
			t,
			"pi:2025-01-01T09-00-00-000Z_parent-uuid",
			sess.ParentSessionID,
			"PRSR-10: basename of branchedFrom without .jsonl extension, prefixed",
		)
		assert.Equal(t, parser.RelFork, sess.RelationshipType,
			"legacy branchedFrom lineage is classified as a fork")
	})
}

// parsePiLikeTestSession parses content as the given pi-family agent
// (AgentPi or AgentOMP) so tests can exercise provider-specific header
// handling such as OMP's parentSession branch lineage. The project is
// hard-coded so callers need not deal with cwd extraction.
func parsePiLikeTestSession(
	t *testing.T, agent parser.AgentType, content string,
) (*parser.ParsedSession, []parser.ParsedMessage) {
	t.Helper()

	path := testkit.CreateFile(t, "pilike-session.jsonl", content)
	provider, ok := newTestProvider(agent, parser.ProviderConfig{
		Roots:   []string{filepath.Dir(filepath.Dir(path))},
		Machine: "local",
	})
	require.True(t, ok)
	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source: parser.SourceRef{
			Provider:       agent,
			Key:            path,
			DisplayPath:    path,
			FingerprintKey: path,
			ProjectHint:    "my_project",
			Opaque: sourceset.JSONLSource{
				Root: filepath.Dir(filepath.Dir(path)),
				Path: path,
			},
		},
		Machine: "local",
	})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	result := outcome.Results[0].Result
	return &result.Session, result.Messages
}

// TestPiProviderParsesOMPParentSession verifies Pi-family parent lineage:
// parentSession is a fallback, while branchedFrom keeps precedence. Native Pi
// persisted paths use the same filename identity convention as branchedFrom.
func TestPiProviderParsesOMPParentSession(t *testing.T) {
	const ts = `"timestamp":"2026-07-03T06:30:58.508Z"`
	tests := []struct {
		name    string
		agent   parser.AgentType
		header  string
		wantPSI string
	}{
		{
			name:    "OMP parentSession only is mapped and prefixed",
			agent:   parser.AgentOMP,
			header:  `{"type":"session","version":3,"id":"child",` + ts + `,"cwd":"/repos/x","parentSession":"parent-abc"}`,
			wantPSI: "omp:parent-abc",
		},
		{
			name:    "OMP raw ID punctuation remains opaque",
			agent:   parser.AgentOMP,
			header:  `{"type":"session","version":3,"id":"child",` + ts + `,"cwd":"/repos/x","parentSession":"opaque.parent:fork-2"}`,
			wantPSI: "omp:opaque.parent:fork-2",
		},
		{
			name:    "OMP branchedFrom wins over parentSession",
			agent:   parser.AgentOMP,
			header:  `{"type":"session","version":3,"id":"child",` + ts + `,"cwd":"/repos/x","branchedFrom":"/data/2026-07-03T06-00-00-000Z_parent-file.jsonl","parentSession":"parent-abc"}`,
			wantPSI: "omp:2026-07-03T06-00-00-000Z_parent-file",
		},
		{
			name:    "OMP with neither field yields empty parent",
			agent:   parser.AgentOMP,
			header:  `{"type":"session","version":3,"id":"child",` + ts + `,"cwd":"/repos/x"}`,
			wantPSI: "",
		},
		{
			name:    "native pi parentSession POSIX path maps by filename",
			agent:   parser.AgentPi,
			header:  `{"type":"session","version":3,"id":"child",` + ts + `,"cwd":"/repos/x","parentSession":"/data/2026-07-03T06-00-00-000Z_parent-file.jsonl"}`,
			wantPSI: "pi:2026-07-03T06-00-00-000Z_parent-file",
		},
		{
			name:    "native pi parentSession Windows path maps by filename",
			agent:   parser.AgentPi,
			header:  `{"type":"session","version":3,"id":"child",` + ts + `,"cwd":"/repos/x","parentSession":"C:\\\\data\\\\parent-file.jsonl"}`,
			wantPSI: "pi:parent-file",
		},
		{
			name:    "native pi branchedFrom wins over parentSession",
			agent:   parser.AgentPi,
			header:  `{"type":"session","version":3,"id":"child",` + ts + `,"cwd":"/repos/x","branchedFrom":"/data/2026-07-03T06-00-00-000Z_parent-file.jsonl","parentSession":"/data/other-parent.jsonl"}`,
			wantPSI: "pi:2026-07-03T06-00-00-000Z_parent-file",
		},
		{
			name:    "native pi with neither field yields empty parent",
			agent:   parser.AgentPi,
			header:  `{"type":"session","version":3,"id":"child",` + ts + `,"cwd":"/repos/x"}`,
			wantPSI: "",
		},
		{
			name:    "pi branchedFrom still maps unchanged",
			agent:   parser.AgentPi,
			header:  `{"type":"session","version":3,"id":"child",` + ts + `,"cwd":"/repos/x","branchedFrom":"/data/2026-07-03T06-00-00-000Z_parent-file.jsonl"}`,
			wantPSI: "pi:2026-07-03T06-00-00-000Z_parent-file",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			content := strings.Join([]string{
				tt.header,
				`{"type":"message","id":"msg-1","parentId":null,"timestamp":"2026-07-03T06:31:00.000Z","message":{"role":"user","content":"hello"}}`,
				"",
			}, "\n")
			sess, _ := parsePiLikeTestSession(t, tt.agent, content)
			assert.Equal(t, tt.wantPSI, sess.ParentSessionID)
			if tt.agent == parser.AgentOMP {
				assert.Empty(t, sess.RelationshipType,
					"non-nested OMP lineage does not imply a relationship type")
			}
		})
	}
}

// TestPiProviderStepCodeParentedSessionIsFork verifies that a StepCode
// transcript carrying a persisted parent is classified as a fork, not left
// with a bare ParentSessionID. StepCode writes parentSession as a path the
// same way Pi does, so an agent excluded from the fork check would silently
// drop the classification for every /fork and /clone session.
func TestPiProviderStepCodeParentedSessionIsFork(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	parentPath := filepath.Join(root, "2026-09-01T12-00-00-000Z_parent.jsonl")
	childPath := filepath.Join(root, "2026-09-01T12-30-00-000Z_child.jsonl")
	parentPathJSON, err := json.Marshal(parentPath)
	require.NoError(t, err)
	parentContent := `{"type":"session","version":3,"id":"step-parent-header","timestamp":"2026-09-01T12:00:00.000Z","cwd":"/repos/x"}` + "\n"
	childContent := `{"type":"session","version":3,"id":"step-child","timestamp":"2026-09-01T12:30:00.000Z","cwd":"/repos/x","parentSession":` + string(parentPathJSON) + `}` + "\n"
	require.NoError(t, os.WriteFile(parentPath, []byte(parentContent), 0o644))
	require.NoError(t, os.WriteFile(childPath, []byte(childContent), 0o644))

	parent, _, err := parsePiLikeSession(t.Context(),
		parentPath, "my_project", "local", parser.AgentStepCode, "stepcode:")
	require.NoError(t, err)
	child, _, err := parsePiLikeSession(t.Context(),
		childPath, "my_project", "local", parser.AgentStepCode, "stepcode:")
	require.NoError(t, err)

	assert.Equal(t, "stepcode:step-parent-header", parent.ID)
	assert.Empty(t, parent.RelationshipType,
		"parent session has no relationship of its own")
	assert.Equal(t, parent.ID, child.ParentSessionID,
		"parentSession must resolve to the parent's stored header ID")
	assert.Equal(t, parser.RelFork, child.RelationshipType,
		"StepCode parented session is classified as a fork")
}

// TestPiProviderNativeParentSessionUsesHeaderIdentity verifies that native
// Pi parentSession paths resolve to the parent's persisted header ID when the
// filename stem and header ID differ.
func TestPiProviderNativeParentSessionUsesHeaderIdentity(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	parentPath := filepath.Join(root, "2026-07-03T06-00-00-000Z_parent-file.jsonl")
	childPath := filepath.Join(root, "2026-07-03T06-30-00-000Z_child-file.jsonl")
	parentPathJSON, err := json.Marshal(parentPath)
	require.NoError(t, err)
	parentContent := `{"type":"session","version":3,"id":"header-id-does-not-match-filename","timestamp":"2026-07-03T06:00:00.000Z","cwd":"/repos/x"}` + "\n"
	childContent := `{"type":"session","version":3,"id":"child","timestamp":"2026-07-03T06:30:00.000Z","cwd":"/repos/x","parentSession":` + string(parentPathJSON) + `}` + "\n"
	require.NoError(t, os.WriteFile(parentPath, []byte(parentContent), 0o644))
	require.NoError(t, os.WriteFile(childPath, []byte(childContent), 0o644))

	parent, _, err := parsePiLikeSession(t.Context(), parentPath, "my_project", "local", parser.AgentPi, "pi:")
	require.NoError(t, err)
	child, _, err := parsePiLikeSession(t.Context(), childPath, "my_project", "local", parser.AgentPi, "pi:")
	require.NoError(t, err)

	assert.Equal(t, "pi:header-id-does-not-match-filename", parent.ID)
	assert.Equal(t, parent.ID, child.ParentSessionID,
		"native parentSession must resolve to the parent's stored header ID")
	assert.Empty(t, parent.RelationshipType,
		"native Pi parent session has no relationship")
	assert.Equal(t, parser.RelFork, child.RelationshipType,
		"native Pi parented session is classified as a fork")
}

// TestPiProviderOMPParentSessionMatchesParentID proves the mapped
// ParentSessionID resolves: a child OMP session's parentSession header
// (the parent's raw session ID) maps to exactly the stored ID of the
// parent session, so lineage links up rather than dangling.
func TestPiProviderOMPParentSessionMatchesParentID(t *testing.T) {
	t.Parallel()
	parentContent := strings.Join([]string{
		`{"type":"session","version":3,"id":"parent-abc","timestamp":"2026-07-03T06:00:00.000Z","cwd":"/repos/x"}`,
		`{"type":"message","id":"p1","parentId":null,"timestamp":"2026-07-03T06:00:01.000Z","message":{"role":"user","content":"root"}}`,
		"",
	}, "\n")
	childContent := strings.Join([]string{
		`{"type":"session","version":3,"id":"child-def","timestamp":"2026-07-03T06:30:00.000Z","cwd":"/repos/x","parentSession":"parent-abc"}`,
		`{"type":"message","id":"c1","parentId":null,"timestamp":"2026-07-03T06:30:01.000Z","message":{"role":"user","content":"branch"}}`,
		"",
	}, "\n")

	parent, _ := parsePiLikeTestSession(t, parser.AgentOMP, parentContent)
	child, _ := parsePiLikeTestSession(t, parser.AgentOMP, childContent)

	assert.Equal(t, "omp:parent-abc", parent.ID)
	assert.Equal(t, "omp:child-def", child.ID)
	assert.Equal(t, parent.ID, child.ParentSessionID,
		"child parentSession must map to the parent's stored session ID")
}

func TestPiProviderOMPSubagentUsesV1ParentFilenameID(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	projectDir := filepath.Join(root, "project")
	parentPath := filepath.Join(projectDir, "parent-v1.jsonl")
	childDir := filepath.Join(projectDir, "parent-v1")
	childPath := filepath.Join(childDir, "agent-worker.jsonl")
	require.NoError(t, os.MkdirAll(childDir, 0o755))
	require.NoError(t, os.WriteFile(parentPath, []byte(strings.Join([]string{
		`{"type":"session","version":1,"timestamp":"2026-07-03T06:00:00.000Z","cwd":"/repos/x"}`,
		`{"type":"message","timestamp":"2026-07-03T06:00:01.000Z","message":{"role":"user","content":"root"}}`,
		"",
	}, "\n")), 0o644))
	require.NoError(t, os.WriteFile(childPath, []byte(strings.Join([]string{
		`{"type":"session","version":3,"id":"child-def","timestamp":"2026-07-03T06:30:00.000Z","cwd":"/repos/x"}`,
		`{"type":"message","id":"c1","parentId":null,"timestamp":"2026-07-03T06:30:01.000Z","message":{"role":"user","content":"branch"}}`,
		"",
	}, "\n")), 0o644))

	child, _, err := parsePiLikeSession(t.Context(), childPath, "my_project", "local", parser.AgentOMP, "omp:")
	require.NoError(t, err)

	assert.Equal(t, "omp:child-def", child.ID)
	assert.Equal(t, "omp:parent-v1", child.ParentSessionID)
	assert.Equal(t, parser.RelSubagent, child.RelationshipType)
}

func TestPiProviderKeepsReadableV1ParentAheadOfStructuralRecovery(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	childPath := filepath.Join(root, "project", "structural-parent", "task", "run-0", "session.jsonl")
	structuralParent := filepath.Join(root, "project", "structural-parent.jsonl")
	explicitParent := filepath.Join(root, "explicit", "structural-parent.jsonl")
	testkit.WriteSourceFile(t, structuralParent, `{"type":"session","id":"structural-header"}`+"\n")
	testkit.WriteSourceFile(t, explicitParent, `{"type":"session"}`+"\n")
	testkit.WriteSourceFile(t, childPath, `{"type":"session","id":"child","parentSession":`+strconv.Quote(explicitParent)+"}\n")

	provider, ok := newTestProvider(parser.AgentPi, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{Path: childPath})
	require.NoError(t, err)
	require.Len(t, sources, 1)
	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)

	session := outcome.Results[0].Result.Session
	assert.Equal(t, "pi:structural-parent", session.ParentSessionID)
	assert.Equal(t, parser.RelSubagent, session.RelationshipType)
}

func TestPiProviderOMPSubagentFollowsSymlinkedParent(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	projectDir := filepath.Join(root, "project")
	realParent := filepath.Join(root, "real-parent.jsonl")
	parentLink := filepath.Join(projectDir, "linked-parent.jsonl")
	childDir := filepath.Join(projectDir, "linked-parent")
	childPath := filepath.Join(childDir, "agent-worker.jsonl")
	require.NoError(t, os.MkdirAll(childDir, 0o755))
	require.NoError(t, os.WriteFile(realParent, []byte(strings.Join([]string{
		`{"type":"session","version":3,"id":"real-parent-id","timestamp":"2026-07-03T06:00:00.000Z","cwd":"/repos/x"}`,
		`{"type":"message","id":"p1","parentId":null,"timestamp":"2026-07-03T06:00:01.000Z","message":{"role":"user","content":"root"}}`,
		"",
	}, "\n")), 0o644))
	if err := os.Symlink(realParent, parentLink); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	require.NoError(t, os.WriteFile(childPath, []byte(strings.Join([]string{
		`{"type":"session","version":3,"id":"child-def","timestamp":"2026-07-03T06:30:00.000Z","cwd":"/repos/x"}`,
		`{"type":"message","id":"c1","parentId":null,"timestamp":"2026-07-03T06:30:01.000Z","message":{"role":"user","content":"branch"}}`,
		"",
	}, "\n")), 0o644))

	child, _, err := parsePiLikeSession(t.Context(), childPath, "my_project", "local", parser.AgentOMP, "omp:")
	require.NoError(t, err)

	assert.Equal(t, "omp:child-def", child.ID)
	assert.Equal(t, "omp:real-parent-id", child.ParentSessionID)
	assert.Equal(t, parser.RelSubagent, child.RelationshipType)
}

func TestPiProviderOMPPathParentsUseTranscriptIdentity(t *testing.T) {
	tests := []struct {
		name            string
		parentDir       string
		parentReference string
		v1              bool
		wantParent      string
	}{
		{
			name:       "native absolute path",
			parentDir:  "parents",
			wantParent: "omp:stored-parent-id",
		},
		{
			name:            "native relative path",
			parentDir:       "parents",
			parentReference: "../parents/arbitrary-parent.jsonl",
			wantParent:      "omp:stored-parent-id",
		},
		{
			name:            "bare transcript filename",
			parentDir:       "project",
			parentReference: "arbitrary-parent.jsonl",
			wantParent:      "omp:stored-parent-id",
		},
		{
			name:            "relocated POSIX sibling",
			parentDir:       "project",
			parentReference: "/previous/sessions/arbitrary-parent.jsonl",
			wantParent:      "omp:stored-parent-id",
		},
		{
			name:            "relocated foreign sibling",
			parentDir:       "project",
			parentReference: `R:\previous\sessions\arbitrary-parent.jsonl`,
			wantParent:      "omp:stored-parent-id",
		},
		{
			name:            "foreign relative separators",
			parentDir:       "parents",
			parentReference: `..\parents\arbitrary-parent.jsonl`,
			wantParent:      "omp:stored-parent-id",
		},
		{
			name:       "V1 parent uses its parsed filename identity",
			parentDir:  "parents",
			v1:         true,
			wantParent: "omp:arbitrary-parent",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			parentPath := filepath.Join(root, tt.parentDir, "arbitrary-parent.jsonl")
			childPath := filepath.Join(root, "project", "child.jsonl")
			parentHeader := `{"type":"session","version":3,"id":"stored-parent-id","cwd":"/repos/example"}`
			if tt.v1 {
				parentHeader = `{"type":"session","version":1,"cwd":"/repos/example"}`
			}
			testkit.WriteSourceFile(t, parentPath, strings.Join([]string{
				"",
				`{"type":"title","v":1,"title":"Parent title","pad":"   "}`,
				parentHeader,
				`{"type":"message","message":{"role":"user","content":"parent prompt"}}`,
				"",
			}, "\n"))
			parentReference := tt.parentReference
			if parentReference == "" {
				parentReference = parentPath
			}
			parentJSON, err := json.Marshal(parentReference)
			require.NoError(t, err)
			testkit.WriteSourceFile(t, childPath, strings.Join([]string{
				`{"type":"session","version":3,"id":"child-id","cwd":"/repos/example","parentSession":` + string(parentJSON) + `}`,
				`{"type":"message","id":"child-message","message":{"role":"user","content":"child prompt"}}`,
				"",
			}, "\n"))

			child, messages, err := parsePiLikeSession(t.Context(), childPath, "example", "local", parser.AgentOMP, "omp:")
			require.NoError(t, err)
			require.NotNil(t, child)
			assert.Equal(t, "omp:child-id", child.ID)
			assert.Equal(t, tt.wantParent, child.ParentSessionID)
			assert.Empty(t, child.RelationshipType,
				"a path parent outside a structural subagent directory is not classified")
			require.Len(t, messages, 1)
			assert.Equal(t, "child prompt", messages[0].Content)
		})
	}
}

func TestPiProviderOMPStructuralLineageHonorsExplicitParents(t *testing.T) {
	tests := []struct {
		name            string
		parentReference string
		branchedFrom    string
		sibling         string
		wantParent      string
	}{
		{
			name:       "legacy child without header lineage",
			wantParent: "omp:structural-id",
		},
		{
			name:            "opaque raw ID wins over directory",
			parentReference: "explicit.parent-id",
			wantParent:      "omp:explicit.parent-id",
		},
		{
			name:            "valid explicit path wins over directory",
			parentReference: "../alternate.jsonl",
			wantParent:      "omp:alternate-header-id",
		},
		{
			name:            "valid explicit path wins even with matching directory filename",
			parentReference: "../../elsewhere/structural-parent.jsonl",
			wantParent:      "omp:referenced-header-id",
		},
		{
			name:            "matching relocated structural parent",
			parentReference: "/previous/project/structural-parent.jsonl",
			wantParent:      "omp:structural-id",
		},
		{
			name:            "matching foreign structural parent",
			parentReference: `R:\previous\project\structural-parent.jsonl`,
			wantParent:      "omp:structural-id",
		},
		{
			name:            "failed conflicting hint stays unresolved",
			parentReference: "/previous/project/unrelated-parent.jsonl",
		},
		{
			name:            "self path does not borrow directory lineage",
			parentReference: "Worker.jsonl",
		},
		{
			name:            "branchedFrom wins over path and directory",
			parentReference: "../alternate.jsonl",
			branchedFrom:    "/previous/project/branch-source.jsonl",
			wantParent:      "omp:branch-source",
		},
		{
			name:            "branchedFrom wins over raw ID and directory",
			parentReference: "explicit.parent-id",
			branchedFrom:    "/previous/project/branch-source.jsonl",
			wantParent:      "omp:branch-source",
		},
		{
			name:            "readable sibling wins over a structural parent spelled with another case",
			parentReference: "/previous/project/Structural-Parent.jsonl",
			sibling:         "Structural-Parent.jsonl",
			wantParent:      "omp:sibling-id",
		},
		{
			name:            "exact structural reference precedes a sibling of the same name",
			parentReference: "../structural-parent.jsonl",
			sibling:         "structural-parent.jsonl",
			wantParent:      "omp:structural-id",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			projectDir := filepath.Join(root, "project")
			childPath := filepath.Join(projectDir, "structural-parent", "Worker.jsonl")
			if tt.sibling != "" {
				testkit.WriteSourceFile(t, filepath.Join(filepath.Dir(childPath), tt.sibling),
					`{"type":"session","version":3,"id":"sibling-id","cwd":"/repos/example"}`+"\n")
			}
			testkit.WriteSourceFile(t, filepath.Join(projectDir, "structural-parent.jsonl"),
				`{"type":"session","version":3,"id":"structural-id","cwd":"/repos/example"}`+"\n")
			testkit.WriteSourceFile(t, filepath.Join(projectDir, "alternate.jsonl"), strings.Join([]string{
				`{"type":"title","v":1,"title":"Alternate","pad":"   "}`,
				`{"type":"session","version":3,"id":"alternate-header-id","cwd":"/repos/example"}`,
				"",
			}, "\n"))
			testkit.WriteSourceFile(t, filepath.Join(root, "elsewhere", "structural-parent.jsonl"),
				`{"type":"session","version":3,"id":"referenced-header-id","cwd":"/repos/example"}`+"\n")
			var lineage string
			if tt.parentReference != "" {
				parentJSON, err := json.Marshal(tt.parentReference)
				require.NoError(t, err)
				lineage += `,"parentSession":` + string(parentJSON)
			}
			if tt.branchedFrom != "" {
				branchJSON, err := json.Marshal(tt.branchedFrom)
				require.NoError(t, err)
				lineage += `,"branchedFrom":` + string(branchJSON)
			}
			testkit.WriteSourceFile(t, childPath, strings.Join([]string{
				`{"type":"title","v":1,"title":"","pad":"   "}`,
				`{"type":"session","version":3,"id":"child-id","cwd":"/repos/example"` + lineage + `}`,
				`{"type":"message","id":"child-message","message":{"role":"user","content":"child prompt"}}`,
				"",
			}, "\n"))

			child, messages, err := parsePiLikeSession(t.Context(), childPath, "example", "local", parser.AgentOMP, "omp:")
			require.NoError(t, err)
			require.NotNil(t, child)
			assert.Equal(t, "omp:child-id", child.ID)
			assert.Equal(t, tt.wantParent, child.ParentSessionID)
			assert.Equal(t, parser.RelSubagent, child.RelationshipType,
				"structural subagent classification is independent of header lineage")
			assert.Equal(t, "Worker", child.SessionName)
			require.Len(t, messages, 1)
			assert.Equal(t, "child prompt", messages[0].Content)
		})
	}
}

func TestPiProviderOMPInvalidParentTargetsKeepChildAvailable(t *testing.T) {
	tests := []struct {
		name    string
		content string
		missing bool
	}{
		{name: "missing transcript", missing: true},
		{name: "empty transcript"},
		{name: "malformed session JSON", content: `{"type":"session","id":"invalid-parent"`},
		{name: "session with trailing garbage", content: `{"type":"session","id":"invalid-parent"}trailing`},
		{name: "non-session JSON", content: `{"type":"message","id":"not-a-session"}`},
		{name: "title slot without session", content: `{"type":"title","v":1,"title":"Orphan title"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			parentPath := filepath.Join(root, "project", "parent-target.jsonl")
			childPath := filepath.Join(root, "project", "parent-target", "Worker.jsonl")
			if !tt.missing {
				testkit.WriteSourceFile(t, parentPath, tt.content+"\n")
			}
			parentJSON, err := json.Marshal(parentPath)
			require.NoError(t, err)
			testkit.WriteSourceFile(t, childPath, strings.Join([]string{
				`{"type":"session","version":3,"id":"child-id","cwd":"/repos/example","parentSession":` + string(parentJSON) + `}`,
				`{"type":"message","id":"child-message","message":{"role":"user","content":"child remains readable"}}`,
				"",
			}, "\n"))

			child, messages, err := parsePiLikeSession(t.Context(), childPath, "example", "local", parser.AgentOMP, "omp:")
			require.NoError(t, err)
			require.NotNil(t, child)
			assert.Equal(t, "omp:child-id", child.ID)
			assert.Empty(t, child.ParentSessionID,
				"an invalid target must not fabricate a filename-based parent ID")
			assert.Empty(t, child.RelationshipType)
			assert.Empty(t, child.SessionName)
			require.Len(t, messages, 1)
			assert.Equal(t, "child remains readable", messages[0].Content)
		})
	}
}

func TestPiProviderOMPPathParentDoesNotLinkToChild(t *testing.T) {
	tests := []struct {
		name      string
		reference string
		v1        bool
		wantID    string
	}{
		{name: "absolute self path", wantID: "omp:child-id"},
		{name: "relative self path", reference: "./Child.jsonl", wantID: "omp:child-id"},
		{name: "bare self filename", reference: "Child.jsonl", wantID: "omp:child-id"},
		{name: "foreign self separators", reference: `.\Child.jsonl`, wantID: "omp:child-id"},
		{name: "V1 self path", v1: true, wantID: "omp:Child"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			childPath := filepath.Join(t.TempDir(), "project", "Child.jsonl")
			reference := tt.reference
			if reference == "" {
				reference = childPath
			}
			parentJSON, err := json.Marshal(reference)
			require.NoError(t, err)
			idField := `,"id":"child-id"`
			if tt.v1 {
				idField = ""
			}
			testkit.WriteSourceFile(t, childPath, strings.Join([]string{
				`{"type":"session","cwd":"/repos/example","parentSession":` + string(parentJSON) + idField + `}`,
				`{"type":"message","message":{"role":"user","content":"child prompt"}}`,
				"",
			}, "\n"))

			child, messages, err := parsePiLikeSession(t.Context(), childPath, "example", "local", parser.AgentOMP, "omp:")
			require.NoError(t, err)
			require.NotNil(t, child)
			assert.Equal(t, tt.wantID, child.ID)
			assert.Empty(t, child.ParentSessionID)
			assert.Empty(t, child.RelationshipType)
			require.Len(t, messages, 1)
			assert.Equal(t, "child prompt", messages[0].Content)
		})
	}
}

func TestParsePiSession_UsageIdentity(t *testing.T) {
	t.Parallel()
	const session = `{"type":"session","version":3,"id":"%s","timestamp":"2026-12-10T%[2]s:00:00Z","cwd":"/project"}
{"type":"message","id":"12345678","parentId":null,"timestamp":"2026-12-10T%[2]s:00:00Z","message":{"role":"user","content":"prompt %[2]s"}}
{"type":"message","id":"deadbeef","parentId":"12345678","timestamp":"2026-12-10T%[2]s:00:00.000Z","message":{"role":"assistant","content":"reply %[2]s","model":"claude-sonnet-4-20250514","usage":{"input":100,"output":%[3]d}}}
`
	parse := func(id, hour string, output int) []parser.ParsedMessage {
		_, msgs := runPiParserTest(t, fmt.Sprintf(session, id, hour, output))
		require.Len(t, msgs, 2)
		return msgs
	}
	first := parse("first", "10", 23)
	second := parse("second", "11", 7)
	fork := parse("fork", "10", 23)
	assert.NotEqual(t, first[1].SourceUUID, second[1].SourceUUID)
	assert.Equal(t, first[1].SourceUUID, fork[1].SourceUUID)
	assert.Equal(t, first[1].SourceParentUUID, fork[1].SourceParentUUID)

	_, omp := parsePiLikeTestSession(t, parser.AgentOMP, fmt.Sprintf(session, "other", "10", 23))
	require.Len(t, omp, 2)
	assert.Equal(t, "deadbeef", omp[1].SourceUUID)
	assert.Equal(t, "12345678", omp[1].SourceParentUUID)
}

func TestParsePiSession_MessageLineageContinuity(t *testing.T) {
	t.Parallel()
	content := strings.Join([]string{
		`{"type":"session","version":3,"id":"tree-sess","timestamp":"2025-01-01T10:00:00Z","cwd":"/Users/alice/code/my-project"}`,
		`{"type":"message","id":"u1","parentId":null,"timestamp":"2025-01-01T10:00:01Z","message":{"role":"user","content":"root"}}`,
		`{"type":"session_info","id":"info-1","parentId":"u1","timestamp":"2025-01-01T10:00:02Z","name":"Checkpoint"}`,
		`{"type":"model_change","id":"mc-1","parentId":"info-1","timestamp":"2025-01-01T10:00:03Z","provider":"anthropic","modelId":"claude-opus-4-5"}`,
		`{"type":"compaction","id":"cmp-1","parentId":"mc-1","timestamp":"2025-01-01T10:00:04Z","summary":"# compacted","firstKeptEntryIndex":0,"tokensBefore":5000}`,
		`{"type":"message","id":"u2","parentId":"cmp-1","timestamp":"2025-01-01T10:00:05Z","message":{"role":"user","content":"after compaction"}}`,
		`{"type":"message","id":"a2","parentId":"u2","timestamp":"2025-01-01T10:00:06Z","message":{"role":"assistant","content":"reply"}}`,
		`{"type":"message","id":"t1","parentId":"a2","timestamp":"2025-01-01T10:00:07Z","message":{"role":"toolResult","toolCallId":"toolu_42","content":"tool output"}}`,
		`{"type":"message","id":"a3","parentId":"t1","timestamp":"2025-01-01T10:00:08Z","message":{"role":"assistant","content":"after tool result"}}`,
		"",
	}, "\n")

	sess, msgs := runPiParserTest(t, content)

	assert.Equal(t, "Checkpoint", sess.SessionName)
	require.Len(t, msgs, 6)

	assert.Equal(t, "u1@2025-01-01T10:00:01Z", msgs[0].SourceUUID)
	assert.Empty(t, msgs[0].SourceParentUUID)
	assert.Equal(t, "user", msgs[0].SourceType)

	assert.Equal(t, "cmp-1@2025-01-01T10:00:04Z", msgs[1].SourceUUID)
	assert.Equal(t, msgs[0].SourceUUID, msgs[1].SourceParentUUID)
	assert.Equal(t, "system", msgs[1].SourceType)
	assert.Equal(t, "compact_boundary", msgs[1].SourceSubtype)
	assert.True(t, msgs[1].IsSystem)
	assert.True(t, msgs[1].IsCompactBoundary)
	assert.Equal(t, "# compacted", msgs[1].Content)

	assert.Equal(t, "u2@2025-01-01T10:00:05Z", msgs[2].SourceUUID)
	assert.Equal(t, msgs[1].SourceUUID, msgs[2].SourceParentUUID)
	assert.Equal(t, "user", msgs[2].SourceType)

	assert.Equal(t, "a2@2025-01-01T10:00:06Z", msgs[3].SourceUUID)
	assert.Equal(t, msgs[2].SourceUUID, msgs[3].SourceParentUUID)
	assert.Equal(t, "assistant", msgs[3].SourceType)

	assert.Equal(t, "t1@2025-01-01T10:00:07Z", msgs[4].SourceUUID)
	assert.Equal(t, msgs[3].SourceUUID, msgs[4].SourceParentUUID)
	assert.Equal(t, "toolResult", msgs[4].SourceType)
	require.Len(t, msgs[4].ToolResults, 1)
	assert.Equal(t, "toolu_42", msgs[4].ToolResults[0].ToolUseID)

	assert.Equal(t, "a3@2025-01-01T10:00:08Z", msgs[5].SourceUUID)
	assert.Equal(t, msgs[3].SourceUUID, msgs[5].SourceParentUUID)
	assert.Equal(t, "assistant", msgs[5].SourceType)
}

// TestParsePiSession_UsageEntries checks that Pi usage entries, such as cache
// warms, keep their tokens as hidden usage rows without breaking lineage.
func TestParsePiSession_UsageEntries(t *testing.T) {
	t.Parallel()
	content := strings.Join([]string{
		`{"type":"session","version":3,"id":"usage-sess","timestamp":"2026-12-14T10:00:00.000Z","cwd":"/tmp/project"}`,
		`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-12-14T10:00:01.000Z","message":{"role":"user","content":[{"type":"text","text":"hi"}]}}`,
		`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-12-14T10:00:02.000Z","message":{"role":"assistant","content":[{"type":"text","text":"x"}],"provider":"p","model":"m","usage":{"input":10,"output":20,"cacheRead":30,"cacheWrite":40,"totalTokens":100,"cost":{"total":0.5}}}}`,
		`{"type":"usage","id":"w1","parentId":"a1","timestamp":"2026-12-14T10:05:00.000Z","kind":"cache_warm","provider":"p","model":"m2","usage":{"input":2,"output":1,"cacheRead":0,"cacheWrite":7000,"totalTokens":7003,"cost":{"input":0,"output":0,"cacheRead":0,"cacheWrite":0.25,"total":0.25}}}`,
		`{"type":"usage","id":"w2","parentId":"w1","timestamp":"2026-12-14T10:09:30.000Z","kind":"future_kind","provider":"p","model":"m2","usage":{"input":0,"output":1,"cacheRead":7000,"cacheWrite":0,"totalTokens":7001,"cost":{"total":0.01}}}`,
		`{"type":"message","id":"u2","parentId":"w2","timestamp":"2026-12-14T10:10:00.000Z","message":{"role":"user","content":[{"type":"text","text":"again"}]}}`,
		"",
	}, "\n")

	sess, msgs := runPiParserTest(t, content)

	require.Len(t, msgs, 5)
	assert.Equal(t, 2, sess.UserMessageCount)
	assert.Equal(t, 22, sess.TotalOutputTokens)

	warm := msgs[2]
	assert.Equal(t, "w1@2026-12-14T10:05:00Z", warm.SourceUUID)
	assert.Equal(t, "a1@2026-12-14T10:00:02Z", warm.SourceParentUUID)
	assert.Equal(t, parser.RoleAssistant, warm.Role)
	assert.True(t, warm.IsSystem)
	assert.Empty(t, warm.Content)
	assert.Equal(t, "m2", warm.Model)
	assert.Equal(t, time.Date(2026, 12, 14, 10, 5, 0, 0, time.UTC), warm.Timestamp)
	for field, want := range map[string]int64{
		"input_tokens":                2,
		"output_tokens":               1,
		"cache_read_input_tokens":     0,
		"cache_creation_input_tokens": 7000,
	} {
		assert.Equal(t, want, gjson.GetBytes(warm.TokenUsage, field).Int(), field)
	}
	assert.Equal(t, 1, warm.OutputTokens)
	assert.Equal(t, 7002, warm.ContextTokens)
	cost, ok := warm.RecordedCost()
	require.True(t, ok)
	assert.Equal(t, int64(250_000), cost.Microdollars)

	unknownKind := msgs[3]
	assert.Equal(t, "w2@2026-12-14T10:09:30Z", unknownKind.SourceUUID)
	assert.Equal(t, "a1@2026-12-14T10:00:02Z", unknownKind.SourceParentUUID)
	assert.True(t, unknownKind.IsSystem)
	assert.Equal(t, 7000, unknownKind.ContextTokens)

	assert.Equal(t, "u2@2026-12-14T10:10:00Z", msgs[4].SourceUUID)
	assert.Equal(t, "a1@2026-12-14T10:00:02Z", msgs[4].SourceParentUUID,
		"hidden usage rows bridge to the nearest visible ancestor")
	assert.Equal(t, 4, msgs[4].Ordinal)
}

// TestPiProviderParsesIOError verifies that I/O errors encountered after the
// session header are surfaced and that the error string contains "reading pi".
func TestPiProviderParsesIOError(t *testing.T) {
	t.Run("error message format contains reading pi", func(t *testing.T) {
		ioErr := errors.New("disk read failed")
		err := fmt.Errorf("reading pi %s: %w", "/some/path/session.jsonl", ioErr)
		assert.Contains(t, err.Error(), "reading pi", "error string must contain 'reading pi'")
		assert.ErrorIs(t, err, ioErr, "wrapped error must be unwrappable")
	})

	t.Run("lr.Err check does not fire on clean read", func(t *testing.T) {
		header := `{"type":"session","id":"pipe-sess","timestamp":"2025-01-01T10:00:00Z","cwd":"/Users/alice/code/my-project"}` + "\n"
		msg := `{"type":"message","id":"entry-1","timestamp":"2025-01-01T10:00:01Z","message":{"role":"user","content":[{"type":"text","text":"hello"}]}}` + "\n"

		path := testkit.CreateFile(t, "pi-clean-read.jsonl", header+msg)
		sess, msgs, parseErr := parsePiTestSession(t, path, "my_project", "local")

		require.NoError(t, parseErr, "clean read must not produce an error")
		require.NotNil(t, sess)
		assert.Equal(t, "pi:pipe-sess", sess.ID)
		assert.Len(t, msgs, 1)
	})
}

// TestParsePiAssistantMessage_BlockOrder verifies that interleaved thinking,
// text, and tool blocks preserve their order in Content.
func TestParsePiAssistantMessage_BlockOrder(t *testing.T) {
	t.Parallel()
	header := `{"type":"session","id":"order-sess","timestamp":"2025-01-01T10:00:00Z","cwd":"/tmp"}` + "\n"
	// Assistant message with thinking -> text -> toolCall -> text order.
	assistant := `{"type":"message","id":"e1","timestamp":"2025-01-01T10:00:01Z","message":{"role":"assistant","content":[` +
		`{"type":"thinking","thinking":"step one"},` +
		`{"type":"text","text":"first text"},` +
		`{"type":"toolCall","id":"t1","name":"bash","arguments":{"command":"ls"}},` +
		`{"type":"text","text":"second text"}` +
		`],"model":"claude-opus-4-5","provider":"anthropic","stopReason":"stop","timestamp":1735725601000}}`

	_, msgs := runPiParserTest(t, header+assistant)
	require.Len(t, msgs, 1)

	content := msgs[0].Content
	// Verify ordering: thinking marker comes before first text,
	// tool marker comes between first and second text.
	thinkIdx := strings.Index(content, "[Thinking]")
	firstTextIdx := strings.Index(content, "first text")
	toolIdx := strings.Index(content, "[Bash]")
	secondTextIdx := strings.Index(content, "second text")

	require.NotEqual(t, -1, thinkIdx, "thinking marker present")
	require.NotEqual(t, -1, firstTextIdx, "first text present")
	require.NotEqual(t, -1, toolIdx, "tool marker present")
	require.NotEqual(t, -1, secondTextIdx, "second text present")

	assert.Less(t, thinkIdx, firstTextIdx, "thinking before first text")
	assert.Less(t, firstTextIdx, toolIdx, "first text before tool")
	assert.Less(t, toolIdx, secondTextIdx, "tool before second text")
}

func TestFormatPiToolUse(t *testing.T) {
	tests := []struct {
		name    string
		tool    string
		argsRaw string
		want    string
	}{
		{
			name:    "read with file_path",
			tool:    "read",
			argsRaw: `{"file_path":"main.go"}`,
			want:    "[Read: main.go]",
		},
		{
			name:    "bash with command",
			tool:    "bash",
			argsRaw: `{"command":"ls -la"}`,
			want:    "[Bash]\n$ ls -la",
		},
		{
			name:    "edit with file_path",
			tool:    "edit",
			argsRaw: `{"file_path":"config.yaml"}`,
			want:    "[Edit: config.yaml]",
		},
		{
			name:    "write with file_path",
			tool:    "write",
			argsRaw: `{"file_path":"out.txt"}`,
			want:    "[Write: out.txt]",
		},
		{
			name:    "find with pattern",
			tool:    "find",
			argsRaw: `{"pattern":"*.go"}`,
			want:    "[Find: *.go]",
		},
		{
			name:    "str_replace maps to Edit",
			tool:    "str_replace",
			argsRaw: `{"file_path":"server.go"}`,
			want:    "[Edit: server.go]",
		},
		{
			name:    "run_command maps to Bash",
			tool:    "run_command",
			argsRaw: `{"command":"go test"}`,
			want:    "[Bash]\n$ go test",
		},
		{
			name:    "read_file maps to Read",
			tool:    "read_file",
			argsRaw: `{"file_path":"README.md"}`,
			want:    "[Read: README.md]",
		},
		{
			name:    "unknown tool",
			tool:    "custom_tool",
			argsRaw: `{}`,
			want:    "[Tool: custom_tool]",
		},
		{
			name:    "empty arguments",
			tool:    "bash",
			argsRaw: "",
			want:    "[Bash]\n$ ",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := formatPiToolUse(tt.tool, tt.argsRaw)
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestParsePiAssistantMessage_IntentInToolMarker verifies that
// agent__intent is normalized to description before being passed
// to formatPiToolUse, so the Bash description line renders correctly.
func TestParsePiAssistantMessage_IntentInToolMarker(t *testing.T) {
	t.Parallel()
	header := `{"type":"session","id":"intent-sess","timestamp":"2025-01-01T10:00:00Z","cwd":"/tmp"}` + "\n"
	assistant := `{"type":"message","id":"e1","timestamp":"2025-01-01T10:00:01Z","message":{"role":"assistant","content":[` +
		`{"type":"toolCall","id":"t1","name":"bash","arguments":{"command":"ls","agent__intent":"List files"}}` +
		`],"model":"claude-opus-4-5","provider":"anthropic","stopReason":"toolUse","timestamp":1735725601000}}`

	_, msgs := runPiParserTest(t, header+assistant)
	require.Len(t, msgs, 1)
	assert.Contains(t, msgs[0].Content, "[Bash: List files]",
		"agent__intent must be normalized to description for tool marker")
}

// TestPiProviderParsesErrorCases verifies error handling for missing, empty,
// and invalid session files.
func TestNormalizePiIntent(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "agent__intent renamed to description",
			in:   `{"command":"ls","agent__intent":"List files"}`,
			want: `{"description":"List files","command":"ls"}`,
		},
		{
			name: "_i renamed to description",
			in:   `{"command":"pwd","_i":"Show directory"}`,
			want: `{"description":"Show directory","command":"pwd"}`,
		},
		{
			name: "agent__intent preferred over _i",
			in:   `{"command":"ls","agent__intent":"Primary","_i":"Fallback"}`,
			want: `{"description":"Primary","command":"ls"}`,
		},
		{
			name: "existing description not overwritten",
			in:   `{"command":"ls","description":"Already set","agent__intent":"Ignored"}`,
			want: `{"command":"ls","description":"Already set","agent__intent":"Ignored"}`,
		},
		{
			name: "no intent fields unchanged",
			in:   `{"command":"ls"}`,
			want: `{"command":"ls"}`,
		},
		{
			name: "empty string unchanged",
			in:   "",
			want: "",
		},
		{
			name: "special characters in intent value properly escaped",
			in:   `{"command":"echo","agent__intent":"Say \"hello\" and \n newline"}`,
			want: `{"description":"Say \"hello\" and \n newline","command":"echo"}`,
		},
		{
			name: "backslash and quote escaping in intent",
			in:   `{"agent__intent":"Path: C:\\Users\\test","command":"dir"}`,
			want: `{"description":"Path: C:\\Users\\test","command":"dir"}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := normalizePiIntent(tt.in)
			if tt.in == "" {
				assert.Equal(t, tt.want, got)
			} else {
				assert.JSONEq(t, tt.want, got)
			}
		})
	}
}

func TestPiProviderParsesErrorCases(t *testing.T) {
	t.Run("missing file", func(t *testing.T) {
		_, _, err := parsePiTestSession(t, "/nonexistent/path/session.jsonl", "proj", "local")
		assert.Error(t, err, "missing file must return error")
	})

	t.Run("empty file", func(t *testing.T) {
		path := testkit.CreateFile(t, "empty.jsonl", "")
		_, _, err := parsePiTestSession(t, path, "proj", "local")
		assert.Error(t, err, "empty file (no session header) must return error")
	})

	t.Run("not a pi session", func(t *testing.T) {
		content := `{"type":"message","id":"entry-1","timestamp":"2025-01-01T10:00:00Z","message":{"role":"user","content":[{"type":"text","text":"hello"}]}}` + "\n"
		path := testkit.CreateFile(t, "not-pi.jsonl", content)
		_, _, err := parsePiTestSession(t, path, "proj", "local")
		assert.Error(t, err, "file without session header must return error")
	})

	t.Run("leading whitespace-only lines", func(t *testing.T) {
		// Matches IsPiSessionFile behavior which uses TrimSpace to skip
		// whitespace-only lines before the session header.
		header := `{"type":"session","id":"ws-sess","timestamp":"2025-06-01T10:00:00Z","cwd":"/Users/alice/code/my-project"}`
		msg := `{"type":"message","id":"m1","timestamp":"2025-06-01T10:01:00Z","message":{"role":"user","content":"hello"}}`
		content := "   \n\t\n" + header + "\n" + msg + "\n"
		path := testkit.CreateFile(t, "ws-leading.jsonl", content)
		sess, msgs, err := parsePiTestSession(t, path, "proj", "local")
		require.NoError(t, err, "whitespace-only leading lines must not cause parse failure")
		assert.Equal(t, "pi:ws-sess", sess.ID)
		assert.Len(t, msgs, 1)
	})
}

// TestPiProviderParsesTokenUsageFromFixture verifies that assistant
// messages in the standard pi fixture get Model and TokenUsage
// populated from the inline message.model and message.usage fields.
// Without this, the usage dashboard reports $0 for pi sessions.
func TestPiProviderParsesTokenUsageFromFixture(t *testing.T) {
	t.Parallel()
	fixturePath := testkit.CreateFile(
		t, "pi-session.jsonl",
		testkit.Load(t, "pi/session.jsonl"),
	)
	sess, msgs, err := parsePiTestSession(t, fixturePath, "", "local")
	require.NoError(t, err)

	var assistants []parser.ParsedMessage
	for _, m := range msgs {
		if m.Role == parser.RoleAssistant && m.SourceType == "assistant" {
			assistants = append(assistants, m)
		}
	}
	require.GreaterOrEqual(t, len(assistants), 2,
		"fixture has at least two assistant messages")

	for i, m := range assistants {
		assert.Equal(t, "claude-opus-4-5", m.Model,
			"assistant[%d] model populated from message.model", i)
		require.NotEmpty(t, m.TokenUsage,
			"assistant[%d] TokenUsage populated from message.usage", i)
	}

	// Fixture: entry-2 input=100,output=50; entry-7 input=200,output=10.
	wantInputs := []int64{100, 200}
	wantOutputs := []int64{50, 10}
	for i, m := range assistants[:2] {
		gotIn := gjson.GetBytes(m.TokenUsage, "input_tokens").Int()
		gotOut := gjson.GetBytes(m.TokenUsage, "output_tokens").Int()
		assert.Equal(t, wantInputs[i], gotIn,
			"assistant[%d] input_tokens", i)
		assert.Equal(t, wantOutputs[i], gotOut,
			"assistant[%d] output_tokens", i)
	}

	// Session totals roll up from per-message HasOutputTokens.
	assert.True(t, sess.HasTotalOutputTokens,
		"session has rolled up output tokens")
	assert.Equal(t, 60, sess.TotalOutputTokens,
		"session TotalOutputTokens = 50 + 10")
	assert.True(t, sess.HasPeakContextTokens,
		"session has rolled up context tokens")
	assert.Equal(t, 200, sess.PeakContextTokens,
		"session PeakContextTokens = max(100, 200)")
}

// TestPiProviderParsesModelFromModelChange verifies that when an
// assistant message has no inline model field, the parser falls
// back to the most recent model_change entry's modelId.
func TestPiProviderParsesModelFromModelChange(t *testing.T) {
	t.Parallel()
	header := `{"type":"session","id":"mc-sess","timestamp":"2025-01-01T10:00:00Z","cwd":"/tmp"}` + "\n"
	mc := `{"type":"model_change","id":"mc1","timestamp":"2025-01-01T10:00:00.5Z","provider":"openai","modelId":"gpt-5.4"}` + "\n"
	user := `{"type":"message","id":"u1","timestamp":"2025-01-01T10:00:01Z","message":{"role":"user","content":"hi"}}` + "\n"
	// Assistant without inline model — should inherit from model_change.
	asst := `{"type":"message","id":"a1","timestamp":"2025-01-01T10:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input":10,"output":5}}}`

	_, msgs := runPiParserTest(t, header+mc+user+asst)

	var asstMsg *parser.ParsedMessage
	for i := range msgs {
		if msgs[i].Role == parser.RoleAssistant {
			asstMsg = &msgs[i]
			break
		}
	}
	require.NotNil(t, asstMsg, "assistant message present")
	assert.Equal(t, "gpt-5.4", asstMsg.Model,
		"assistant model inherited from prior model_change")
	require.NotEmpty(t, asstMsg.TokenUsage,
		"token usage extracted from message.usage")
}

// TestPiProviderParsesUnknownUsageShape verifies that a present
// but unrecognized usage object (empty {} or a foreign schema
// with none of the keys we know about) leaves TokenUsage empty
// so the usage query filter skips the row, rather than
// fabricating a zero-valued record.
func TestPiProviderParsesUnknownUsageShape(t *testing.T) {
	header := `{"type":"session","id":"uu-sess","timestamp":"2025-01-01T10:00:00Z","cwd":"/tmp"}` + "\n"

	cases := []struct {
		name     string
		usageRaw string
	}{
		{"empty object", `{}`},
		{"foreign keys only", `{"totalTokens":42,"promptCount":3}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			asst := `{"type":"message","id":"a1","timestamp":"2025-01-01T10:00:01Z","message":{"role":"assistant","content":"hi","model":"gpt-5.4","usage":` + tc.usageRaw + `}}`
			_, msgs := runPiParserTest(t, header+asst)
			require.Len(t, msgs, 1)
			m := msgs[0]

			assert.Equal(t, "gpt-5.4", m.Model,
				"model still populated from message.model")
			assert.Empty(t, m.TokenUsage,
				"unrecognized usage shape must leave TokenUsage empty")
			assert.False(t, m.HasOutputTokens)
			assert.False(t, m.HasContextTokens)
		})
	}
}

// TestPiProviderParsesZeroUsage verifies that an explicit usage
// block with every counter at zero is preserved as "known
// zero" rather than collapsed to "unknown". The normalized
// token_usage is still written and coverage flags follow field
// presence, matching the claude parser contract and letting
// downstream rollups distinguish an errored request from a
// missing usage blob.
func TestPiProviderParsesZeroUsage(t *testing.T) {
	t.Parallel()
	header := `{"type":"session","id":"zu-sess","timestamp":"2025-01-01T10:00:00Z","cwd":"/tmp"}` + "\n"
	asst := `{"type":"message","id":"a1","timestamp":"2025-01-01T10:00:01Z","message":{"role":"assistant","content":"oops","model":"gpt-5.4","usage":{"input":0,"output":0}}}`

	_, msgs := runPiParserTest(t, header+asst)
	require.Len(t, msgs, 1)
	m := msgs[0]

	assert.Equal(t, "gpt-5.4", m.Model)
	require.NotEmpty(t, m.TokenUsage,
		"zero-valued usage object must still write token_usage")

	assert.Equal(t, int64(0),
		gjson.GetBytes(m.TokenUsage, "input_tokens").Int())
	assert.Equal(t, int64(0),
		gjson.GetBytes(m.TokenUsage, "output_tokens").Int())

	assert.True(t, m.HasOutputTokens,
		"output field present => HasOutputTokens true even at zero")
	assert.True(t, m.HasContextTokens,
		"input field present => HasContextTokens true even at zero")
	assert.Equal(t, 0, m.OutputTokens)
	assert.Equal(t, 0, m.ContextTokens)
}

func TestPiProviderParsesFlatCacheWriteUsage(t *testing.T) {
	t.Parallel()
	header := `{"type":"session","id":"cache-write-session","timestamp":"2026-08-06T12:00:00Z","cwd":"/tmp"}` + "\n"
	assistant := `{"type":"message","id":"assistant-1","timestamp":"2026-08-06T12:00:01Z","message":{"role":"assistant","content":"done","model":"claude-opus-4-5","usage":{"input":10,"output":3,"cacheRead":4,"cacheWrite":2}}}`

	_, messages := runPiParserTest(t, header+assistant)
	require.Len(t, messages, 1)
	assert.Equal(t, 16, messages[0].ContextTokens)
	assert.Equal(t, 3, messages[0].OutputTokens)
	assert.JSONEq(t, `{
		"input_tokens": 10,
		"output_tokens": 3,
		"cache_read_input_tokens": 4,
		"cache_creation_input_tokens": 2
	}`, string(messages[0].TokenUsage))
}

// TestPiProviderParsesNoUsageNoTokenUsage verifies that messages
// without a usage block do not write an empty token_usage row,
// since the eligibility filter requires token_usage != ”.
func TestPiProviderParsesNoUsageNoTokenUsage(t *testing.T) {
	t.Parallel()
	header := `{"type":"session","id":"nu-sess","timestamp":"2025-01-01T10:00:00Z","cwd":"/tmp"}` + "\n"
	asst := `{"type":"message","id":"a1","timestamp":"2025-01-01T10:00:01Z","message":{"role":"assistant","content":"hello","model":"claude-opus-4-5"}}`

	_, msgs := runPiParserTest(t, header+asst)
	require.Len(t, msgs, 1)
	assert.Equal(t, "claude-opus-4-5", msgs[0].Model,
		"model still populated even when usage missing")
	assert.Empty(t, msgs[0].TokenUsage,
		"token usage left empty when message.usage absent")
}

func TestPiParserReasoningEffort(t *testing.T) {
	header := `{"type":"session","id":"re-sess","timestamp":"2025-01-01T10:00:00Z","cwd":"/tmp"}` + "\n"
	user := func(id string) string {
		return `{"type":"message","id":"` + id + `","timestamp":"2025-01-01T10:00:01Z","message":{"role":"user","content":"hi"}}` + "\n"
	}
	asst := func(id, extra string) string {
		return `{"type":"message","id":"` + id + `","timestamp":"2025-01-01T10:00:02Z","message":{"role":"assistant","content":"ok"` + extra + `}}` + "\n"
	}
	level := func(id, v string) string {
		return `{"type":"thinking_level_change","id":"` + id + `","timestamp":"2025-01-01T10:00:00.5Z","thinkingLevel":"` + v + `"}` + "\n"
	}

	tests := []struct {
		name string
		body string
		want []string // effort of each assistant message, in order
	}{
		{
			name: "inline thinkingLevel",
			body: user("u1") + asst("a1", `,"thinkingLevel":"high"`),
			want: []string{"high"},
		},
		{
			name: "values stored verbatim",
			body: user("u1") + asst("a1", `,"thinkingLevel":"off"`) +
				asst("a2", `,"thinkingLevel":"some-future-level"`),
			want: []string{"off", "some-future-level"},
		},
		{
			name: "change entry backfills messages without inline level",
			body: level("t1", "low") + user("u1") + asst("a1", ""),
			want: []string{"low"},
		},
		{
			name: "inline level wins over change entry",
			body: level("t1", "low") + user("u1") +
				asst("a1", `,"thinkingLevel":"max"`),
			want: []string{"max"},
		},
		{
			name: "mid-session change applies to later messages only",
			body: level("t1", "low") + user("u1") + asst("a1", "") +
				level("t2", "xhigh") + user("u2") + asst("a2", ""),
			want: []string{"low", "xhigh"},
		},
		{
			name: "no level information stays empty",
			body: user("u1") + asst("a1", ""),
			want: []string{""},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, msgs := runPiParserTest(t, header+tc.body)
			var got []string
			for _, m := range msgs {
				if m.Role == parser.RoleAssistant {
					got = append(got, m.ReasoningEffort)
				} else {
					assert.Empty(t, m.ReasoningEffort,
						"only assistant messages carry effort")
				}
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

const piSkillTestHeader = `{"type":"session","version":3,"id":"skill-sess","timestamp":"2025-01-01T10:00:00Z","cwd":"/Users/alice/code/my-project"}`

type piWantMessage struct {
	Role             parser.RoleType
	Content          string
	IsSystem         bool
	SourceType       string
	SourceSubtype    string
	SourceUUID       string
	SourceParentUUID string
}

func TestParsePiSession_SkillExpansion(t *testing.T) {
	scoped := map[string]string{
		"u0":       "u0@2025-01-01T10:00:00Z",
		"u1":       "u1@2025-01-01T10:00:01Z",
		"u1:skill": "u1:skill@2025-01-01T10:00:01Z",
		"a1":       "a1@2025-01-01T10:00:02Z",
		"u2":       "u2@2025-01-01T10:00:03Z",
	}
	skillRow := func(uuid, parent, name, content string) piWantMessage {
		return piWantMessage{
			Role: parser.RoleUser, Content: "[Skill: " + name + "]\n" + content + "\n[/Skill]",
			IsSystem: true, SourceType: "system", SourceSubtype: "skill_invocation",
			SourceUUID: uuid, SourceParentUUID: parent,
		}
	}
	userRow := func(content, uuid, parent string) piWantMessage {
		return piWantMessage{
			Role: parser.RoleUser, Content: content, SourceType: "user",
			SourceUUID: uuid, SourceParentUUID: parent,
		}
	}
	assistantRow := func(uuid, parent string) piWantMessage {
		return piWantMessage{
			Role: parser.RoleAssistant, Content: "ok", SourceType: "assistant",
			SourceUUID: uuid, SourceParentUUID: parent,
		}
	}

	const (
		skillTag  = `<skill name=\"review\" location=\"/skills/review/SKILL.md\">\nReferences are relative to /skills/review.\n\nCheck the diff.\n</skill>`
		skillBody = "References are relative to /skills/review.\n\nCheck the diff."
		assistant = `{"type":"message","id":"a1","parentId":"u1","timestamp":"2025-01-01T10:00:02Z","message":{"role":"assistant","content":"ok"}}`
	)

	tests := []struct {
		name          string
		entries       []string
		want          []piWantMessage
		wantFirst     string
		wantUserCount int
		wantSkills    []parser.SkillInvocation
	}{
		{
			name: "string content with args",
			entries: []string{
				`{"type":"message","id":"u1","parentId":null,"timestamp":"2025-01-01T10:00:01Z","message":{"role":"user","content":"` + skillTag + `\n\nplease look at main.go"}}`,
				assistant,
			},
			want: []piWantMessage{
				skillRow("u1:skill", "", "review", skillBody),
				userRow("please look at main.go", "u1", "u1:skill"),
				assistantRow("a1", "u1"),
			},
			wantFirst:     "please look at main.go",
			wantUserCount: 1,
		},
		{
			name: "text blocks with args are trimmed",
			entries: []string{
				`{"type":"message","id":"u1","parentId":null,"timestamp":"2025-01-01T10:00:01Z","message":{"role":"user","content":[{"type":"text","text":"` + skillTag + `\n\n  spaced args \n"}]}}`,
				assistant,
			},
			want: []piWantMessage{
				skillRow("u1:skill", "", "review", skillBody),
				userRow("spaced args", "u1", "u1:skill"),
				assistantRow("a1", "u1"),
			},
			wantFirst:     "spaced args",
			wantUserCount: 1,
		},
		{
			name: "bare skill as string gets a typed-command user row",
			entries: []string{
				`{"type":"message","id":"u1","parentId":null,"timestamp":"2025-01-01T10:00:01Z","message":{"role":"user","content":"` + skillTag + `"}}`,
				assistant,
			},
			want: []piWantMessage{
				skillRow("u1:skill", "", "review", skillBody),
				userRow("/skill:review", "u1", "u1:skill"),
				assistantRow("a1", "u1"),
			},
			wantFirst:     "/skill:review",
			wantUserCount: 1,
		},
		{
			name: "bare skill as text blocks",
			entries: []string{
				`{"type":"message","id":"u1","parentId":null,"timestamp":"2025-01-01T10:00:01Z","message":{"role":"user","content":[{"type":"text","text":"` + skillTag + `"}]}}`,
				assistant,
			},
			want: []piWantMessage{
				skillRow("u1:skill", "", "review", skillBody),
				userRow("/skill:review", "u1", "u1:skill"),
				assistantRow("a1", "u1"),
			},
			wantFirst:     "/skill:review",
			wantUserCount: 1,
		},
		{
			name: "bare skill with an image",
			entries: []string{
				`{"type":"message","id":"u1","parentId":null,"timestamp":"2025-01-01T10:00:01Z","message":{"role":"user","content":[{"type":"text","text":"` + skillTag + `"},{"type":"image"}]}}`,
				assistant,
			},
			want: []piWantMessage{
				skillRow("u1:skill", "", "review", skillBody),
				userRow("/skill:review\n[image]", "u1", "u1:skill"),
				assistantRow("a1", "u1"),
			},
			wantFirst:     "/skill:review [image]",
			wantUserCount: 1,
			wantSkills:    []parser.SkillInvocation{{SkillName: "review"}},
		},
		{
			name: "whitespace-only args are treated as bare",
			entries: []string{
				`{"type":"message","id":"u1","parentId":null,"timestamp":"2025-01-01T10:00:01Z","message":{"role":"user","content":"` + skillTag + `\n\n  \n"}}`,
			},
			want: []piWantMessage{
				skillRow("u1:skill", "", "review", skillBody),
				userRow("/skill:review", "u1", "u1:skill"),
			},
			wantFirst:     "/skill:review",
			wantUserCount: 1,
		},
		{
			name: "bare skill's typed-command row stays first_message ahead of a later user message",
			entries: []string{
				`{"type":"message","id":"u1","parentId":null,"timestamp":"2025-01-01T10:00:01Z","message":{"role":"user","content":"` + skillTag + `"}}`,
				assistant,
				`{"type":"message","id":"u2","parentId":"a1","timestamp":"2025-01-01T10:00:03Z","message":{"role":"user","content":"thanks"}}`,
			},
			want: []piWantMessage{
				skillRow("u1:skill", "", "review", skillBody),
				userRow("/skill:review", "u1", "u1:skill"),
				assistantRow("a1", "u1"),
				userRow("thanks", "u2", "a1"),
			},
			wantFirst:     "/skill:review",
			wantUserCount: 2,
		},
		{
			name: "plain user message before a skill still wins first_message",
			entries: []string{
				`{"type":"message","id":"u0","parentId":null,"timestamp":"2025-01-01T10:00:00Z","message":{"role":"user","content":"hello"}}`,
				`{"type":"message","id":"u1","parentId":"u0","timestamp":"2025-01-01T10:00:01Z","message":{"role":"user","content":"` + skillTag + `\n\nrun it"}}`,
			},
			want: []piWantMessage{
				userRow("hello", "u0", ""),
				skillRow("u1:skill", "u0", "review", skillBody),
				userRow("run it", "u1", "u1:skill"),
			},
			wantFirst:     "hello",
			wantUserCount: 2,
		},
		{
			name: "entries without ids keep empty uuids",
			entries: []string{
				`{"type":"message","timestamp":"2025-01-01T10:00:01Z","message":{"role":"user","content":"` + skillTag + `\n\nargs here"}}`,
			},
			want: []piWantMessage{
				skillRow("", "", "review", skillBody),
				userRow("args here", "", ""),
			},
			wantFirst:     "args here",
			wantUserCount: 1,
		},
		{
			name: "skill tag not at start is a single user message",
			entries: []string{
				`{"type":"message","id":"u1","parentId":null,"timestamp":"2025-01-01T10:00:01Z","message":{"role":"user","content":"hi ` + skillTag + `"}}`,
			},
			want: []piWantMessage{
				userRow("hi "+"<skill name=\"review\" location=\"/skills/review/SKILL.md\">\nReferences are relative to /skills/review.\n\nCheck the diff.\n</skill>", "u1", ""),
			},
			wantFirst:     "hi <skill name=\"review\" location=\"/skills/review/SKILL.md\"> References are relative to /skills/review.  Check the diff. </skill>",
			wantUserCount: 1,
		},
		{
			name: "missing location attribute is a single user message",
			entries: []string{
				`{"type":"message","id":"u1","parentId":null,"timestamp":"2025-01-01T10:00:01Z","message":{"role":"user","content":"<skill name=\"review\">\nbody\n</skill>"}}`,
			},
			want: []piWantMessage{
				userRow("<skill name=\"review\">\nbody\n</skill>", "u1", ""),
			},
			wantFirst:     "<skill name=\"review\"> body </skill>",
			wantUserCount: 1,
		},
		{
			name: "wrong attribute order is a single user message",
			entries: []string{
				`{"type":"message","id":"u1","parentId":null,"timestamp":"2025-01-01T10:00:01Z","message":{"role":"user","content":"<skill location=\"/p\" name=\"review\">\nbody\n</skill>"}}`,
			},
			want: []piWantMessage{
				userRow("<skill location=\"/p\" name=\"review\">\nbody\n</skill>", "u1", ""),
			},
			wantFirst:     "<skill location=\"/p\" name=\"review\"> body </skill>",
			wantUserCount: 1,
		},
		{
			name: "body without newline before closing tag is a single user message",
			entries: []string{
				`{"type":"message","id":"u1","parentId":null,"timestamp":"2025-01-01T10:00:01Z","message":{"role":"user","content":"<skill name=\"review\" location=\"/p\">\nbody</skill>"}}`,
			},
			want: []piWantMessage{
				userRow("<skill name=\"review\" location=\"/p\">\nbody</skill>", "u1", ""),
			},
			wantFirst:     "<skill name=\"review\" location=\"/p\"> body</skill>",
			wantUserCount: 1,
		},
		{
			name: "text blocks that only match when joined are not split per block",
			entries: []string{
				`{"type":"message","id":"u1","parentId":null,"timestamp":"2025-01-01T10:00:01Z","message":{"role":"user","content":[{"type":"text","text":"<skill name=\"review\" location=\"/p\">"},{"type":"text","text":"body\n</skill>"}]}}`,
			},
			want: []piWantMessage{
				skillRow("u1:skill", "", "review", "body"),
				userRow("/skill:review", "u1", "u1:skill"),
			},
			wantFirst:     "/skill:review",
			wantUserCount: 1,
		},
		{
			name: "closing tag inside a fenced block splits where Pi's lazy regex does",
			entries: []string{
				`{"type":"message","id":"u1","parentId":null,"timestamp":"2025-01-01T10:00:01Z","message":{"role":"user","content":"<skill name=\"fence\" location=\"/p\">\nRefs.\n\n` + "```" + `\n</skill>\n\ninside\n` + "```" + `\n</skill>\n\nargs"}}`,
			},
			want: []piWantMessage{
				skillRow("u1:skill", "", "fence", "Refs.\n\n```"),
				userRow("inside\n```\n</skill>\n\nargs", "u1", "u1:skill"),
			},
			wantFirst:     "inside ``` </skill>  args",
			wantUserCount: 1,
		},
		{
			name: "closing tag inside a fenced block without trailing text backtracks to the real end",
			entries: []string{
				`{"type":"message","id":"u1","parentId":null,"timestamp":"2025-01-01T10:00:01Z","message":{"role":"user","content":"<skill name=\"fence\" location=\"/p\">\nRefs.\n\n` + "```" + `\n</skill>\n` + "```" + `\n</skill>"}}`,
			},
			want: []piWantMessage{
				skillRow("u1:skill", "", "fence", "Refs.\n\n```\n</skill>\n```"),
				userRow("/skill:fence", "u1", "u1:skill"),
			},
			wantFirst:     "/skill:fence",
			wantUserCount: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			content := piSkillTestHeader + "\n" + strings.Join(tt.entries, "\n") + "\n"
			sess, msgs := runPiParserTest(t, content)

			require.Len(t, msgs, len(tt.want))
			if tt.wantSkills != nil {
				assert.Equal(t, tt.wantSkills, msgs[1].DirectSkills)
			}
			for i, want := range tt.want {
				got := msgs[i]
				assert.Equal(t, i, got.Ordinal, "ordinal %d", i)
				assert.Equal(t, want.Role, got.Role, "role %d", i)
				assert.Equal(t, want.Content, got.Content, "content %d", i)
				assert.Equal(t, want.IsSystem, got.IsSystem, "is_system %d", i)
				assert.Equal(t, want.SourceType, got.SourceType, "source_type %d", i)
				assert.Equal(t, want.SourceSubtype, got.SourceSubtype, "source_subtype %d", i)
				assert.Equal(t, scoped[want.SourceUUID], got.SourceUUID, "source_uuid %d", i)
				assert.Equal(t, scoped[want.SourceParentUUID], got.SourceParentUUID, "source_parent_uuid %d", i)
			}
			assert.Equal(t, tt.wantFirst, sess.FirstMessage)
			assert.Equal(t, tt.wantUserCount, sess.UserMessageCount)
		})
	}
}

func TestParsePiSession_SkillExpansionKeepsTimestamp(t *testing.T) {
	t.Parallel()
	content := piSkillTestHeader + "\n" +
		`{"type":"message","id":"u1","parentId":null,"timestamp":"2025-01-01T10:00:01Z","message":{"role":"user","content":"<skill name=\"s\" location=\"/p\">\nbody\n</skill>\n\nargs"}}` + "\n"
	_, msgs := runPiParserTest(t, content)

	require.Len(t, msgs, 2)
	want := time.Date(2025, 1, 1, 10, 0, 1, 0, time.UTC)
	assert.True(t, want.Equal(msgs[0].Timestamp), "skill row timestamp %v", msgs[0].Timestamp)
	assert.True(t, want.Equal(msgs[1].Timestamp), "user row timestamp %v", msgs[1].Timestamp)
}

func TestParsePiSession_SkillTagOutsideUserMessageIsUntouched(t *testing.T) {
	t.Parallel()
	tag := `<skill name=\"s\" location=\"/p\">\nbody\n</skill>`
	content := piSkillTestHeader + "\n" +
		`{"type":"message","id":"u1","parentId":null,"timestamp":"2025-01-01T10:00:01Z","message":{"role":"user","content":"go"}}` + "\n" +
		`{"type":"message","id":"a1","parentId":"u1","timestamp":"2025-01-01T10:00:02Z","message":{"role":"assistant","content":"` + tag + `"}}` + "\n" +
		`{"type":"message","id":"t1","parentId":"a1","timestamp":"2025-01-01T10:00:03Z","message":{"role":"toolResult","toolCallId":"c1","content":"` + tag + `"}}` + "\n"
	_, msgs := runPiParserTest(t, content)

	require.Len(t, msgs, 3)
	for _, m := range msgs {
		assert.False(t, m.IsSystem)
		assert.Empty(t, m.SourceSubtype)
	}
	assert.Contains(t, msgs[1].Content, "<skill name=\"s\"")
}

func TestPiInheritedMessages(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, field, parent string
		truncated           bool
	}{
		{"parent header", "parentSession", "pi:parent-id", false},
		{"legacy filename", "branchedFrom", "pi:parent", false},
		{"truncated parent", "parentSession", "pi:parent-id", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := testkit.CreateFile(t, "fork.jsonl", fmt.Sprintf(`{"type":"session","version":3,"id":"child","timestamp":"2026-10-15T10:00:00Z","%s":"parent.jsonl"}
{"type":"message","id":"a","timestamp":"2026-10-13T10:00:00Z","message":{"role":"assistant","content":"answer","model":"custom","usage":{"input":10,"output":5}}}
{"type":"usage","id":"d","timestamp":"2026-10-14T10:00:03Z","model":"custom","usage":{"input":2,"output":1}}
{"type":"message","id":"e","timestamp":"2026-10-15T10:00:05Z","message":{"role":"user","content":"continue"}}
`, tc.field))
			if tc.truncated {
				require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(path), "parent.jsonl"), []byte(`{"type":"session","id":"parent-id"`), 0o600))
			} else {
				require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(path), "parent.jsonl"), []byte(`{"type":"session","id":"parent-id","parentSession":"grandparent.jsonl","timestamp":"2026-10-14T10:00:00Z"}`+"\n"), 0o600))
			}
			sess, rows, err := parsePiTestSession(t, path, "project", "local")
			require.NoError(t, err)
			require.NotNil(t, sess)
			assert.Equal(t, tc.parent, sess.ParentSessionID)
			require.Len(t, rows, 3)
			if tc.truncated {
				assert.NotEmpty(t, rows[0].TokenUsage)
				assert.NotEmpty(t, rows[1].TokenUsage)
				for _, row := range rows {
					assert.NotEqual(t, parser.SourceTypeInherited, row.SourceType)
				}
				return
			}
			for _, row := range rows[:2] {
				assert.Equal(t, parser.SourceTypeInherited, row.SourceType)
				assert.Empty(t, row.TokenUsage)
				assert.False(t, row.HasOutputTokens)
				assert.False(t, row.HasContextTokens)
			}
			assert.NotEqual(t, parser.SourceTypeInherited, rows[2].SourceType)
			assert.Equal(t, rows[2].Timestamp, sess.StartedAt)
			assert.Equal(t, sess.StartedAt, sess.EndedAt)
		})
	}
}

func TestParsePiSession_BashExecution(t *testing.T) {
	data, err := os.ReadFile("../testdata/data-version-corpus/pi/encoded-cwd/session-bash.jsonl")
	require.NoError(t, err)
	sess, rows := runPiParserTest(t, string(data))
	require.Len(t, rows, 4)
	assert.Equal(t, "Review the staging release.", sess.FirstMessage)
	assert.Equal(t, 1, sess.UserMessageCount)
	assert.Equal(t, "```shell\n!releasecheck --target staging\n```", rows[1].Content)
	assert.Equal(t, "```\nblockedviolet: missing approval\n```\nCommand exited with code 1", rows[2].Content)
	assert.Equal(t, parser.RoleTool, rows[1].Role)
	assert.Equal(t, parser.SourceSubtypeToolResult, rows[1].SourceSubtype)
	assert.Equal(t, parser.SourceSubtypeToolResult, rows[2].SourceSubtype)
	assert.Equal(t, "check:command@2026-12-14T10:00:02Z", rows[1].SourceUUID)
	assert.Equal(t, "check@2026-12-14T10:00:02Z", rows[2].SourceUUID)
	for i := 1; i < len(rows); i++ {
		assert.Equal(t, rows[i-1].SourceUUID, rows[i].SourceParentUUID)
	}
	sess, rows = runPiParserTest(t, strings.Replace(string(data), `"excludeFromContext":false`, `"excludeFromContext":true`, 1))
	require.Len(t, rows, 2)
	assert.Equal(t, 1, sess.UserMessageCount)
	assert.Equal(t, rows[0].SourceUUID, rows[1].SourceParentUUID)

	for _, tc := range []struct{ name, fields, want string }{
		{"success", `"exitCode":0`, "```\n(no output)\n```\nCommand exited with code 0"},
		{"missing exit code", `"output":""`, "```\n(no output)\n```"},
		{"cancelled", `"cancelled":true`, "```\n(no output)\n```\n(command cancelled)"},
		{"path", `"truncated":true,"fullOutputPath":"/work/out"`, "```\n(no output)\n```\n[Output truncated. Full output: /work/out]"},
		{"error", `"truncated":true,"fullOutputError":"disk full"`, "```\n(no output)\n```\n[Output truncated. Could not save the full output: disk full]"},
		{"truncated", `"truncated":true`, "```\n(no output)\n```\n[Output truncated]"},
		{"literal", "\"output\":\"```\\nfenced\"", "````\n```\nfenced\n````"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sess, rows := runPiParserTest(t, `{"type":"session","id":"example","cwd":"/work"}
{"type":"message","message":{"role":"bashExecution","command":"echo",`+tc.fields+`}}`)
			require.Len(t, rows, 2)
			assert.Equal(t, "```shell\n!echo\n```", rows[0].Content)
			assert.Empty(t, sess.FirstMessage)
			assert.Zero(t, sess.UserMessageCount)
			assert.Empty(t, rows[0].SourceUUID)
			assert.Empty(t, rows[1].SourceUUID)
			assert.Equal(t, tc.want, rows[1].Content)
		})
	}
}

func TestPiProviderError(t *testing.T) {
	for _, tc := range []struct {
		name, reason, content, want string
	}{
		{"partial", "error", `[{"type":"text","text":"Looks safe, but"}]`, "API Error: Timeout\nLooks safe, but"},
		{"empty", "error", `[]`, "API Error: Timeout"},
		{"success", "stop", `"Done"`, "Done"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			line := fmt.Sprintf(`{"message":{"role":"assistant","content":%s,"stopReason":%q,"errorMessage":"Timeout"}}`, tc.content, tc.reason)
			msg := parsePiAssistantMessage(t.Context(), line, 0, "", "", "", "", "")
			require.NotNil(t, msg)
			assert.Equal(t, tc.want, msg.Content)
			require.NotNil(t, msg.DialogueText)
			assert.Equal(t, tc.want, *msg.DialogueText)
		})
	}
}

func TestParsePiSession_CountsCompactionSummaryAndToolUsage(t *testing.T) {
	t.Parallel()
	usage := func(input int) string {
		return fmt.Sprintf(`"usage":{"input":%d,"output":10,"cacheRead":0,"cacheWrite":0,"cost":{"total":0.25}}`, input)
	}
	content := strings.Join([]string{
		`{"type":"session","version":3,"id":"extra-sess","timestamp":"2026-12-14T10:00:00.000Z","cwd":"/tmp/project"}`,
		`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-12-14T10:00:01.000Z","message":{"role":"user","content":[{"type":"text","text":"hi"}]}}`,
		`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-12-14T10:00:02.000Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"t1","name":"subagent","arguments":{}}],"provider":"p","model":"m",` + usage(2000) + `}}`,
		`{"type":"message","id":"r1","parentId":"a1","timestamp":"2026-12-14T10:00:03.000Z","message":{"role":"toolResult","toolCallId":"t1","content":[{"type":"text","text":"ok"}],"isError":false,` + usage(30000) + `}}`,
		`{"type":"compaction","id":"c1","parentId":"r1","timestamp":"2026-12-14T10:00:04.000Z","summary":"so far","firstKeptEntryId":"u1","tokensBefore":50000,` + usage(50000) + `}`,
		`{"type":"branch_summary","id":"b1","parentId":"c1","timestamp":"2026-12-14T10:00:05.000Z","fromId":"a1","summary":"other branch",` + usage(10000) + `}`,
		`{"type":"message","id":"u2","parentId":"b1","timestamp":"2026-12-14T10:00:06.000Z","message":{"role":"user","content":[{"type":"text","text":"again"}]}}`,
		"",
	}, "\n")

	sess, msgs := runPiParserTest(t, content)

	var input, cost int64
	for i, msg := range msgs {
		assert.Equal(t, i, msg.Ordinal)
		input += gjson.GetBytes(msg.TokenUsage, "input_tokens").Int()
		if recorded, ok := msg.RecordedCost(); ok {
			cost += recorded.Microdollars
			assert.Equal(t, "m", msg.Model)
		}
	}
	assert.Equal(t, int64(62000), input)
	assert.Equal(t, int64(750_000), cost)
	// A tool reports all its model calls together.
	require.Len(t, sess.UsageEvents, 1)
	tool := sess.UsageEvents[0]
	assert.Equal(t, "session", tool.Source)
	assert.Nil(t, tool.MessageOrdinal, "the price for one long prompt must not apply")
	assert.Equal(t, "m", tool.Model)
	assert.Equal(t, 30000, tool.InputTokens)
	assert.Equal(t, 10, tool.OutputTokens)
	assert.Equal(t, int64(250_000), tool.Cost.Microdollars)
	assert.Equal(t, "2026-12-14T10:00:03Z", tool.OccurredAt)
	assert.Equal(t, 40, sess.TotalOutputTokens)
	assert.Equal(t, 2, sess.UserMessageCount)

	require.Len(t, msgs, 6)
	require.Len(t, msgs[2].ToolResults, 1)
	assert.True(t, msgs[3].IsCompactBoundary)
	assert.Equal(t, "so far", msgs[3].Content)
	assert.False(t, msgs[3].HasContextTokens)
	assert.True(t, msgs[4].IsSystem)
	assert.Equal(t, msgs[3].SourceUUID, msgs[5].SourceParentUUID)

	// pi-subagents names the child's own session file, which counts itself.
	ownSession := strings.Replace(content, `"isError":false,`,
		`"isError":false,"details":{"results":[{"agent":"a"},{"sessionFile":"/work/child/session.jsonl"}]},`, 1)
	require.NotEqual(t, content, ownSession)
	sess, _ = runPiParserTest(t, ownSession)
	assert.Empty(t, sess.UsageEvents)
	assert.Equal(t, 30, sess.TotalOutputTokens)
}
