package parser

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/money"
)

// newCopilotTestProvider builds a concrete copilotProvider for the given roots
// so package tests can exercise the folded parse, discovery, and source-lookup
// behavior directly through provider methods, replacing the removed
// package-level entrypoints.
func newCopilotTestProvider(t *testing.T, roots ...string) *copilotProvider {
	t.Helper()
	provider, ok := NewProvider(AgentCopilot, ProviderConfig{
		Roots:   roots,
		Machine: "local",
	})
	require.True(t, ok)
	cp, ok := provider.(*copilotProvider)
	require.True(t, ok)
	return cp
}

// parseCopilotTestSession parses a Copilot JSONL session file at path through
// the provider-owned parse method, replacing the removed package-level
// ParseCopilotSession entrypoint.
func parseCopilotTestSession(
	t *testing.T, path, machine string,
) (*ParsedSession, []ParsedMessage, []ParsedUsageEvent, error) {
	t.Helper()
	return newCopilotTestProvider(t).parseSessionWithStore(t.Context(), path, machine, "")
}

func (p *copilotProvider) parseSessionWithStore(ctx context.Context,
	path, machine, storePath string,
) (*ParsedSession, []ParsedMessage, []ParsedUsageEvent, error) {
	results, err := p.parseSessionsWithStore(ctx, path, machine, storePath)
	if err != nil || len(results) == 0 {
		return nil, nil, nil, err
	}
	return &results[0].Session, results[0].Messages, results[0].UsageEvents, nil
}

// discoverCopilotTestSessions discovers Copilot sessions under root through the
// provider, returning the legacy DiscoveredFile shape (path) the tests assert
// against.
func discoverCopilotTestSessions(t *testing.T, root string) []DiscoveredFile {
	t.Helper()
	provider := newCopilotTestProvider(t, root)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	if len(sources) == 0 {
		return nil
	}
	files := make([]DiscoveredFile, 0, len(sources))
	for _, source := range sources {
		files = append(files, DiscoveredFile{
			Path:  source.DisplayPath,
			Agent: AgentCopilot,
		})
	}
	return files
}

// findCopilotTestSourceFile resolves a Copilot session ID to a session file
// path through the provider, replacing the removed FindCopilotSourceFile.
func findCopilotTestSourceFile(t *testing.T, root, rawID string) string {
	t.Helper()
	return newCopilotTestProvider(t, root).sources.findSourceFile(root, rawID)
}

// writeCopilotJSONL writes JSONL lines to a temp file and
// returns the file path.
func writeCopilotJSONL(
	t *testing.T, lines ...string,
) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "test-session.jsonl")
	content := strings.Join(lines, "\n") + "\n"
	require.NoError(t, os.WriteFile(
		path, []byte(content), 0o644,
	))
	return path
}

// parseAndValidateHelper parses the session and fails the test on basic errors.
func parseAndValidateHelper(t *testing.T, path string, machine string, wantMsgs int) (*ParsedSession, []ParsedMessage) {
	t.Helper()

	sess, msgs, _, err := parseCopilotTestSession(t, path, machine)
	require.NoError(t, err)
	require.NotNil(t, sess, "expected non-nil session")
	require.Len(t, msgs, wantMsgs)
	return sess, msgs
}

func assertEqual[T comparable](t *testing.T, want, got T, name string) {
	t.Helper()
	assert.Equal(t, want, got, name)
}

func TestParseCopilotSession_Basic(t *testing.T) {
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"abc-123","context":{"cwd":"/home/alice/code/myproject","branch":"main"}},"timestamp":"2025-01-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"Fix the login bug"},"timestamp":"2025-01-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"I'll fix the login bug."},"timestamp":"2025-01-15T10:00:02Z"}`,
	)

	sess, msgs := parseAndValidateHelper(t, path, "test-machine", 2)

	assertEqual(t, "copilot:abc-123", sess.ID, "session ID")
	assertEqual(t, AgentCopilot, sess.Agent, "agent")
	assertEqual(t, "test-machine", sess.Machine, "machine")
	assertEqual(t, "myproject", sess.Project, "project")
	assertEqual(t, "Fix the login bug", sess.FirstMessage, "first_message")
	assertEqual(t, 2, sess.MessageCount, "message_count")

	assertEqual(t, RoleUser, msgs[0].Role, "msgs[0].Role")
	assertEqual(t, RoleAssistant, msgs[1].Role, "msgs[1].Role")
	assertEqual(t, "Fix the login bug", msgs[0].Content, "msgs[0].Content")
}

func TestCopilotProviderSeparatesSubagents(t *testing.T) {
	root := t.TempDir()
	data, err := os.ReadFile("testdata/data-version-corpus/copilot/session-state/subagents.jsonl")
	require.NoError(t, err)
	path := filepath.Join(root, "session-state", "subagents", "events.jsonl")
	writeSourceFile(t, path, string(data))
	provider := newCopilotTestProvider(t, root)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	outcome, err := provider.Parse(t.Context(), ParseRequest{Source: sources[0]})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 3)
	parent := outcome.Results[0].Result
	a := outcome.Results[1].Result
	b := outcome.Results[2].Result
	assert.Equal(t, "copilot:subagents", parent.Session.ID)
	assert.Equal(t, 1, parent.Session.UserMessageCount)
	require.Len(t, parent.Messages, 5)
	assert.Equal(t, "The review is complete.", parent.Messages[4].Content)
	require.Len(t, parent.Messages[1].ToolCalls, 2)
	assert.Equal(t, "copilot:subagents:agent:child-a", parent.Messages[1].ToolCalls[0].SubagentSessionID)
	assert.Equal(t, "copilot:subagents:agent:child-b", parent.Messages[1].ToolCalls[1].SubagentSessionID)
	assert.Equal(t, []int{10, 7, 3}, []int{parent.Session.TotalOutputTokens, a.Session.TotalOutputTokens, b.Session.TotalOutputTokens})
	assert.Equal(t, "module-explorer", a.Session.SessionName)
	assert.Equal(t, "explore", a.Session.AgentLabel)
	assert.Equal(t, "module-reviewer", b.Session.SessionName)
	assert.Equal(t, "Inspect the module.", a.Session.FirstMessage)
	assert.Equal(t, "Review the module.", b.Session.FirstMessage)
	for _, child := range []ParseResult{a, b} {
		assert.Equal(t, RelSubagent, child.Session.RelationshipType)
		assert.Equal(t, "copilot:subagents", child.Session.ParentSessionID)
		assert.Equal(t, path, child.Session.File.Path)
		require.Len(t, child.Messages, 2)
		assert.Empty(t, child.Messages[1].TokenUsage, "relay persistence time must not double count a covered reply")
		require.Len(t, child.UsageEvents, 1)
		assert.Equal(t, child.Session.ID, child.UsageEvents[0].SessionID)
		found, ok, err := provider.FindSource(t.Context(), FindSourceRequest{FullSessionID: child.Session.ID})
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, sources[0].Key, found.Key)
	}
	require.NotNil(t, parent.Session.SessionTotal)
	assert.Equal(t, SubagentScopeIncluded, parent.Session.SessionTotal.SubagentScope)
	assert.Equal(t, &money.Money{Microdollars: 10_000}, parent.Session.SessionTotal.Cost)
	require.Len(t, parent.UsageEvents, 2)
	assert.Equal(t, &money.Money{Microdollars: 6_000}, parent.UsageEvents[1].Cost, "parent cost must exclude children")
	assert.Equal(t, 100, parent.UsageEvents[0].InputTokens)
	assert.Equal(t, 30, a.UsageEvents[0].InputTokens)
	assert.Equal(t, 10, a.UsageEvents[0].CacheReadInputTokens)
}

func TestCopilotSubagentsNestedAndResumed(t *testing.T) {
	path := writeCopilotJSONL(t,
		`{"type":"session.start","timestamp":"2026-11-01T10:00:00Z","data":{"sessionId":"nested"}}`,
		`{"type":"assistant.message","data":{"toolRequests":[{"name":"task","toolCallId":"spawn-a"}]}}`,
		`{"type":"subagent.started","agentId":"a","data":{"toolCallId":"spawn-a","agentName":"explore","model":"gpt-5.4"}}`,
		`{"type":"assistant.message","agentId":"a","data":{"toolRequests":[{"name":"task","toolCallId":"spawn-b"},{"name":"view","toolCallId":"read"}]}}`,
		`{"type":"subagent.started","agentId":"b","data":{"toolCallId":"spawn-b","agentName":"explore","model":"gpt-5.4"}}`,
		`{"type":"tool.execution_complete","agentId":"a","data":{"toolCallId":"read","result":"Parent file","success":true}}`,
		`{"type":"assistant.message","agentId":"b","data":{"toolRequests":[{"name":"view","toolCallId":"read"}]}}`,
		`{"type":"tool.execution_complete","agentId":"b","data":{"toolCallId":"read","result":"Child file","success":true}}`,
		`{"type":"session.usage_record","agentId":"b","timestamp":"2026-11-01T10:00:01Z","data":{"usage":{"model":"gpt-5.4","outputTokens":3}}}`,
		`{"type":"assistant.message","agentId":"b","timestamp":"2026-11-01T10:00:01Z","data":{"content":"First turn","outputTokens":3}}`,
		`{"type":"subagent.completed","agentId":"b","data":{"toolCallId":"spawn-b"}}`,
		`{"type":"user.message","agentId":"b","data":{"content":"Continue the review."}}`,
		`{"type":"session.usage_record","agentId":"b","timestamp":"2026-11-01T10:00:02Z","data":{"usage":{"model":"gpt-5.4","outputTokens":4}}}`,
		`{"type":"assistant.message","agentId":"b","timestamp":"2026-11-01T10:00:02Z","data":{"content":"Second turn","outputTokens":4}}`,
	)
	results, err := newCopilotTestProvider(t).parseSessionsWithStore(t.Context(), path, "local", "")
	require.NoError(t, err)
	require.Len(t, results, 3)
	assert.Equal(t, "copilot:nested:agent:a", results[2].Session.ParentSessionID)
	assert.Equal(t, "copilot:nested:agent:b", results[1].Messages[0].ToolCalls[0].SubagentSessionID)
	assert.Equal(t, 7, results[2].Session.TotalOutputTokens)
	assert.Equal(t, "gpt-5.4", results[2].Messages[2].Model)
	assert.Equal(t, "Parent file", results[1].Messages[0].ToolCalls[1].ResultEvents[0].Content)
	assert.Equal(t, "Child file", results[2].Messages[0].ToolCalls[0].ResultEvents[0].Content)
	assert.Equal(t, "Second turn", results[2].Messages[4].Content)
}

func TestCopilotSubagentWithoutStartDoesNotInheritAggregateUsage(t *testing.T) {
	path := writeCopilotJSONL(t,
		`{"type":"session.start","timestamp":"2026-11-01T10:00:00Z","data":{"sessionId":"partial"}}`,
		`{"type":"assistant.message","timestamp":"2026-11-01T10:00:01Z","data":{"content":"Main answer","model":"gpt-5.4","outputTokens":2}}`,
		`{"type":"assistant.message","agentId":"child","timestamp":"2026-11-01T10:00:02Z","data":{"content":"Child answer","model":"gpt-5.4","outputTokens":3}}`,
		`{"type":"session.shutdown","timestamp":"2026-11-01T10:00:03Z","data":{"totalNanoAiu":1000000000,"modelMetrics":{"gpt-5.4":{"usage":{"inputTokens":50,"outputTokens":5}}}}}`,
	)
	results, err := newCopilotTestProvider(t).parseSessionsWithStore(t.Context(), path, "local", "")
	require.NoError(t, err)
	require.Len(t, results, 2)
	assert.Equal(t, "copilot:partial", results[1].Session.ParentSessionID)
	assert.Equal(t, []int{2, 3}, []int{results[0].Session.TotalOutputTokens, results[1].Session.TotalOutputTokens})
	assert.Empty(t, results[0].UsageEvents, "inclusive totals are not additive parent usage")
	require.NotNil(t, results[0].Session.SessionTotal)
	require.Len(t, results[0].Session.SessionTotal.Models, 1)
	assert.Equal(t, int64(50), results[0].Session.SessionTotal.Models[0].InputTokens)
	assert.Equal(t, int64(5), results[0].Session.SessionTotal.Models[0].OutputTokens)
}

func TestCopilotSubagentMultiShutdownTotals(t *testing.T) {
	t.Run("receipt-free segments sum and preserve earlier cost when omitted", func(t *testing.T) {
		path := writeCopilotJSONL(t,
			`{"type":"session.start","timestamp":"2026-11-01T10:00:00Z","data":{"sessionId":"multi-sub"}}`,
			`{"type":"assistant.message","timestamp":"2026-11-01T10:00:01Z","data":{"content":"Main 1","model":"gpt-5.4","outputTokens":20}}`,
			`{"type":"assistant.message","agentId":"child-a","timestamp":"2026-11-01T10:00:02Z","data":{"content":"Child 1","model":"gpt-5.4","outputTokens":30}}`,
			`{"type":"session.shutdown","timestamp":"2026-11-01T10:00:03Z","data":{"totalNanoAiu":1250000000,"modelMetrics":{"gpt-5.4":{"usage":{"inputTokens":100,"outputTokens":50}}}}}`,
			`{"type":"assistant.message","timestamp":"2026-11-01T10:00:04Z","data":{"content":"Main 2","model":"gpt-5.4","outputTokens":40}}`,
			`{"type":"assistant.message","agentId":"child-a","timestamp":"2026-11-01T10:00:05Z","data":{"content":"Child 2","model":"gpt-5.4","outputTokens":40}}`,
			`{"type":"session.shutdown","timestamp":"2026-11-01T10:00:06Z","data":{"modelMetrics":{"gpt-5.4":{"usage":{"inputTokens":200,"outputTokens":80}}}}}`,
		)
		results, err := newCopilotTestProvider(t).parseSessionsWithStore(t.Context(), path, "local", "")
		require.NoError(t, err)
		require.Len(t, results, 2)
		total := results[0].Session.SessionTotal
		require.NotNil(t, total)
		require.NotNil(t, total.Cost, "omitted totalNanoAiu on later shutdown must keep prior reported cost")
		assert.Equal(t, money.MustParseDollars("0.0125"), *total.Cost)
		require.Len(t, total.Models, 1)
		assert.Equal(t, "gpt-5.4", total.Models[0].Model)
		assert.Equal(t, int64(300), total.Models[0].InputTokens)
		assert.Equal(t, int64(130), total.Models[0].OutputTokens)
	})

	t.Run("cumulative post-receipt shutdowns do not double-count and mixed segments sum once", func(t *testing.T) {
		path := writeCopilotJSONL(t,
			`{"type":"session.start","timestamp":"2026-11-01T10:00:00Z","data":{"sessionId":"mixed-sub"}}`,
			`{"type":"assistant.message","timestamp":"2026-11-01T10:00:01Z","data":{"content":"Pre","model":"gpt-5.4","outputTokens":20}}`,
			`{"type":"assistant.message","agentId":"child-a","timestamp":"2026-11-01T10:00:02Z","data":{"content":"Child pre","model":"gpt-5.4","outputTokens":30}}`,
			`{"type":"session.shutdown","timestamp":"2026-11-01T10:00:03Z","data":{"totalNanoAiu":1000000000,"modelMetrics":{"gpt-5.4":{"usage":{"inputTokens":100,"outputTokens":50}}}}}`,
			`{"type":"session.usage_record","agentId":"child-a","timestamp":"2026-11-01T10:00:04Z","data":{"usage":{"model":"gpt-5.4","inputTokens":40,"outputTokens":7}}}`,
			`{"type":"session.shutdown","timestamp":"2026-11-01T10:00:05Z","data":{"totalNanoAiu":1500000000,"modelMetrics":{"gpt-5.4":{"usage":{"inputTokens":40,"outputTokens":7}}}}}`,
			`{"type":"session.shutdown","timestamp":"2026-11-01T10:00:06Z","data":{"totalNanoAiu":1500000000,"modelMetrics":{"gpt-5.4":{"usage":{"inputTokens":40,"outputTokens":7}}}}}`,
		)
		results, err := newCopilotTestProvider(t).parseSessionsWithStore(t.Context(), path, "local", "")
		require.NoError(t, err)
		require.Len(t, results, 2)
		total := results[0].Session.SessionTotal
		require.NotNil(t, total)
		require.NotNil(t, total.Cost)
		assert.Equal(t, money.MustParseDollars("0.015"), *total.Cost)
		require.Len(t, total.Models, 1)
		assert.Equal(t, int64(140), total.Models[0].InputTokens)
		assert.Equal(t, int64(57), total.Models[0].OutputTokens)
	})

	t.Run("child-only receipts keep only latest cumulative parent agentMetrics.main snapshot", func(t *testing.T) {
		path := writeCopilotJSONL(t,
			`{"type":"session.start","timestamp":"2026-11-01T10:00:00Z","data":{"sessionId":"child-receipts-only"}}`,
			`{"type":"assistant.message","timestamp":"2026-11-01T10:00:01Z","data":{"content":"Main 1","model":"gpt-5.4","outputTokens":10}}`,
			`{"type":"session.usage_record","agentId":"child-a","timestamp":"2026-11-01T10:00:02Z","data":{"usage":{"model":"gpt-5.4","inputTokens":30,"outputTokens":7}}}`,
			`{"type":"assistant.message","agentId":"child-a","timestamp":"2026-11-01T10:00:02Z","data":{"content":"Child 1","model":"gpt-5.4","outputTokens":7}}`,
			`{"type":"session.shutdown","timestamp":"2026-11-01T10:00:03Z","data":{"totalNanoAiu":1000000000,"modelMetrics":{"gpt-5.4":{"usage":{"inputTokens":80,"outputTokens":17}}},"agentMetrics":{"main":{"totalNanoAiu":600000000,"modelMetrics":{"gpt-5.4":{"usage":{"inputTokens":50,"outputTokens":10}}}}}}}`,
			`{"type":"assistant.message","timestamp":"2026-11-01T10:00:04Z","data":{"content":"Main 2","model":"gpt-5.4","outputTokens":5}}`,
			`{"type":"session.shutdown","timestamp":"2026-11-01T10:00:05Z","data":{"modelMetrics":{"gpt-5.4":{"usage":{"inputTokens":110,"outputTokens":22}}},"agentMetrics":{"main":{"modelMetrics":{"gpt-5.4":{"usage":{"inputTokens":80,"outputTokens":15}}}}}}}`,
		)
		results, err := newCopilotTestProvider(t).parseSessionsWithStore(t.Context(), path, "local", "")
		require.NoError(t, err)
		require.Len(t, results, 2)
		parent, child := results[0], results[1]
		require.Len(t, parent.UsageEvents, 1, "later cumulative agentMetrics.main shutdown must replace the earlier post-receipt snapshot")
		assert.Equal(t, 15, parent.UsageEvents[0].OutputTokens)
		assert.Equal(t, 80, parent.UsageEvents[0].InputTokens)
		require.NotNil(t, parent.UsageEvents[0].Cost, "omitted totalNanoAiu on later cumulative main shutdown must preserve prior cost")
		assert.Equal(t, money.MustParseDollars("0.006"), *parent.UsageEvents[0].Cost)
		assert.Equal(t, 7, child.Session.TotalOutputTokens)
	})
}

func TestCopilotSubagentParentToolCallOwnership(t *testing.T) {
	t.Run("routes parentToolCallId when agentId is known", func(t *testing.T) {
		path := writeCopilotJSONL(t,
			`{"type":"session.start","data":{"sessionId":"known-spawn"}}`,
			`{"type":"assistant.message","data":{"toolRequests":[{"name":"task","toolCallId":"spawn"}]}}`,
			`{"type":"subagent.started","agentId":"child-a","data":{"toolCallId":"spawn","agentName":"explore","model":"gpt-5.4"}}`,
			`{"type":"assistant.message","data":{"parentToolCallId":"spawn","content":"Child answer","outputTokens":3}}`,
			`{"type":"assistant.message","data":{"content":"Main answer","model":"gpt-5.4","outputTokens":2}}`,
		)
		results, err := newCopilotTestProvider(t).parseSessionsWithStore(t.Context(), path, "local", "")
		require.NoError(t, err)
		require.Len(t, results, 2)
		assert.Equal(t, "copilot:known-spawn:agent:child-a", results[1].Session.ID)
		assert.Equal(t, "copilot:known-spawn:agent:child-a", results[0].Messages[0].ToolCalls[0].SubagentSessionID)
		assert.Equal(t, []int{2, 3}, []int{results[0].Session.TotalOutputTokens, results[1].Session.TotalOutputTokens})
		require.Len(t, results[1].Messages, 1)
		assert.Equal(t, "Child answer", results[1].Messages[0].Content)
	})

	t.Run("idless start without any agentId stays flattened on parent", func(t *testing.T) {
		path := writeCopilotJSONL(t,
			`{"type":"session.start","data":{"sessionId":"legacy"}}`,
			`{"type":"assistant.message","data":{"toolRequests":[{"name":"task","toolCallId":"spawn"}]}}`,
			`{"type":"subagent.started","data":{"toolCallId":"spawn","agentName":"explore","model":"gpt-5.4"}}`,
			`{"type":"assistant.message","data":{"parentToolCallId":"spawn","content":"Child answer","outputTokens":3}}`,
			`{"type":"assistant.message","data":{"content":"Main answer","model":"gpt-5.4","outputTokens":2}}`,
		)
		results, err := newCopilotTestProvider(t).parseSessionsWithStore(t.Context(), path, "local", "")
		require.NoError(t, err)
		require.Len(t, results, 1, "subagents without an observed agentId must not invent synthetic child IDs")
		assert.Equal(t, "copilot:legacy", results[0].Session.ID)
		assert.Empty(t, results[0].Messages[0].ToolCalls[0].SubagentSessionID)
		assert.Equal(t, 5, results[0].Session.TotalOutputTokens)
	})
}

func TestParseCopilotSession_ToolCalls(t *testing.T) {
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"tool-test"},"timestamp":"2025-01-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"Read the config file"},"timestamp":"2025-01-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"","toolRequests":[{"toolCallId":"tc-1","name":"view","arguments":"{\"path\":\"config.json\"}"}]},"timestamp":"2025-01-15T10:00:02Z"}`,
		`{"type":"tool.execution_start","data":{"toolCallId":"tc-1"},"timestamp":"2025-01-15T10:00:02.100Z"}`,
		`{"type":"tool.execution_complete","data":{"toolCallId":"tc-1","success":true,"result":"{\"key\":\"value\"}"},"timestamp":"2025-01-15T10:00:03Z"}`,
		`{"type":"assistant.message","data":{"content":"The config file contains a key-value pair."},"timestamp":"2025-01-15T10:00:04Z"}`,
	)

	_, msgs := parseAndValidateHelper(t, path, "m", 4)

	// Check tool call message.
	tcMsg := msgs[1]
	assert.True(t, tcMsg.HasToolUse, "expected HasToolUse on tool call message")
	assertToolCalls(t, tcMsg.ToolCalls, []ParsedToolCall{{
		ToolName:  "view",
		Category:  "Read",
		ToolUseID: "tc-1",
		InputJSON: `{"path":"config.json"}`,
	}})
	require.Len(t, tcMsg.ToolCalls[0].ResultEvents, 2)
	assert.Equal(t, "started", tcMsg.ToolCalls[0].ResultEvents[0].Status)
	assert.Equal(t, "completed", tcMsg.ToolCalls[0].ResultEvents[1].Status)
	assert.Equal(t, "tool_execution", tcMsg.ToolCalls[0].ResultEvents[1].Source)
	assert.Equal(t, parseTimestamp("2025-01-15T10:00:03Z"),
		tcMsg.ToolCalls[0].ResultEvents[1].Timestamp)

	// Check tool result message.
	trMsg := msgs[2]
	assertEqual(t, 1, len(trMsg.ToolResults), "len(trMsg.ToolResults)")
	assertEqual(t, "tc-1", trMsg.ToolResults[0].ToolUseID, "tool result ID")
	assertEqual(t, 15, trMsg.ToolResults[0].ContentLength, "tool result ContentLength")

	wantTS := parseTimestamp("2025-01-15T10:00:03Z")
	assertEqual(t, wantTS, trMsg.Timestamp, "tool result timestamp")
}

func TestParseCopilotSession_ToolResultTypes(t *testing.T) {
	tests := []struct {
		name        string
		resultJSON  string
		expectedLen int
	}{
		{"Object", `{"files":["a.go","b.go"]}`, 25},
		{"Array", `["one","two","three"]`, 21},
		{"EmptyString", `""`, 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := writeCopilotJSONL(t,
				`{"type":"session.start","data":{"sessionId":"test"},"timestamp":"2025-01-15T10:00:00Z"}`,
				`{"type":"user.message","data":{"content":"cmd"},"timestamp":"2025-01-15T10:00:01Z"}`,
				`{"type":"assistant.message","data":{"content":"","toolRequests":[{"toolCallId":"tc","name":"ls","arguments":"{}"}]},"timestamp":"2025-01-15T10:00:02Z"}`,
				`{"type":"tool.execution_complete","data":{"toolCallId":"tc","success":true,"result":`+tt.resultJSON+`},"timestamp":"2025-01-15T10:00:03Z"}`,
				`{"type":"assistant.message","data":{"content":"Done."},"timestamp":"2025-01-15T10:00:04Z"}`,
			)

			_, msgs := parseAndValidateHelper(t, path, "m", 4)
			trMsg := msgs[2]

			assertEqual(t, tt.expectedLen, trMsg.ContentLength, "ContentLength")
			assertEqual(t, tt.expectedLen, trMsg.ToolResults[0].ContentLength, "tool result ContentLength")
		})
	}
}

func TestParseCopilotSession_Reasoning(t *testing.T) {
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"reason-test"},"timestamp":"2025-01-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"Explain the bug"},"timestamp":"2025-01-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"Here is my analysis.","reasoningText":"Let me think about this carefully..."},"timestamp":"2025-01-15T10:00:02Z"}`,
	)

	_, msgs := parseAndValidateHelper(t, path, "m", 2)

	ast := msgs[1]
	assert.True(t, ast.HasThinking, "expected HasThinking on assistant message with reasoningText")
	assert.Contains(t, ast.Content, "[Thinking]\nLet me think about this carefully...\n[/Thinking]")
	assert.Contains(t, ast.Content, "Here is my analysis.")
	// Thinking block must precede the visible content.
	thinkIdx := strings.Index(ast.Content, "[Thinking]")
	visibleIdx := strings.Index(ast.Content, "Here is my analysis.")
	assert.Less(t, thinkIdx, visibleIdx, "thinking block should appear before visible content")
}

func TestParseCopilotSession_ReasoningOnly(t *testing.T) {
	// A message with only reasoningText and no visible content or tool calls
	// should still be emitted with thinking content.
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"reason-only"},"timestamp":"2025-01-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"What do you think?"},"timestamp":"2025-01-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"","reasoningText":"Pondering the question..."},"timestamp":"2025-01-15T10:00:02Z"}`,
	)

	_, msgs := parseAndValidateHelper(t, path, "m", 2)

	ast := msgs[1]
	assert.True(t, ast.HasThinking, "expected HasThinking")
	assert.Contains(t, ast.Content, "[Thinking]\nPondering the question...\n[/Thinking]")
}

func TestParseCopilotSession_AssistantReasoningEvent(t *testing.T) {
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"reason-event"},"timestamp":"2025-01-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"Hello"},"timestamp":"2025-01-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"Hi there."},"timestamp":"2025-01-15T10:00:02Z"}`,
		`{"type":"assistant.reasoning","data":{},"timestamp":"2025-01-15T10:00:03Z"}`,
	)

	_, msgs := parseAndValidateHelper(t, path, "m", 2)
	assert.True(t, msgs[1].HasThinking, "expected HasThinking set by assistant.reasoning event")
}

func TestParseCopilotSession_DirectoryFormat(t *testing.T) {
	dir := t.TempDir()
	sessDir := filepath.Join(dir, "abc-456")
	require.NoError(t, os.MkdirAll(sessDir, 0o755))

	content := strings.Join([]string{
		`{"type":"session.start","data":{"sessionId":"abc-456"},"timestamp":"2025-01-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"hello"},"timestamp":"2025-01-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"hi"},"timestamp":"2025-01-15T10:00:02Z"}`,
	}, "\n") + "\n"

	path := filepath.Join(sessDir, "events.jsonl")
	require.NoError(t, os.WriteFile(
		path, []byte(content), 0o644,
	))

	sess, _ := parseAndValidateHelper(t, path, "m", 2)
	assertEqual(t, "copilot:abc-456", sess.ID, "session ID")
	// No workspace.yaml, so first user message is used.
	assertEqual(t, "hello", sess.FirstMessage, "FirstMessage")
}

// writeDirSession writes events.jsonl (and optionally
// workspace.yaml) into a temporary session directory and
// returns the path to events.jsonl.
func writeDirSession(
	t *testing.T,
	sessID string,
	events []string,
	workspaceYAML string,
) string {
	t.Helper()

	dir := t.TempDir()
	sessDir := filepath.Join(dir, sessID)
	require.NoError(t, os.MkdirAll(sessDir, 0o755))
	eventsPath := filepath.Join(sessDir, "events.jsonl")
	require.NoError(t, os.WriteFile(
		eventsPath,
		[]byte(strings.Join(events, "\n")+"\n"),
		0o644,
	))
	if workspaceYAML != "" {
		yamlPath := filepath.Join(sessDir, "workspace.yaml")
		require.NoError(t, os.WriteFile(
			yamlPath, []byte(workspaceYAML), 0o644,
		))
	}
	return eventsPath
}

func TestParseCopilotSession_WorkspaceName(t *testing.T) {
	events := []string{
		`{"type":"session.start","data":{"sessionId":"ws-name"},"timestamp":"2025-01-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"Fix the login bug"},"timestamp":"2025-01-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"Done."},"timestamp":"2025-01-15T10:00:02Z"}`,
	}
	yaml := "id: ws-name\nname: Fix Login Authentication Bug\nuser_named: false\nsummary_count: 1\n"

	path := writeDirSession(t, "ws-name", events, yaml)
	sess, _ := parseAndValidateHelper(t, path, "m", 2)

	// A generated name is the session name; the first message stays
	// the user's prompt.
	assert.Equal(t, "Fix Login Authentication Bug", sess.SessionName)
	assert.Equal(t, "Fix the login bug", sess.FirstMessage)
}

func TestParseCopilotSession_WorkspaceNameUserNamed(t *testing.T) {
	events := []string{
		`{"type":"session.start","data":{"sessionId":"ws-user-named"},"timestamp":"2025-01-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"Original prompt"},"timestamp":"2025-01-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"Done."},"timestamp":"2025-01-15T10:00:02Z"}`,
	}
	yaml := "id: ws-user-named\nname: My Custom Session Name\nuser_named: true\nsummary_count: 0\n"

	path := writeDirSession(t, "ws-user-named", events, yaml)
	sess, _ := parseAndValidateHelper(t, path, "m", 2)

	// A name the user chose is the session name.
	assert.Equal(t, "My Custom Session Name", sess.SessionName)
	assert.Equal(t, "Original prompt", sess.FirstMessage)
}

func TestParseCopilotSession_WorkspaceNameMissing(t *testing.T) {
	// workspace.yaml exists but has no name field (older sessions).
	events := []string{
		`{"type":"session.start","data":{"sessionId":"ws-no-name"},"timestamp":"2025-01-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"First user message"},"timestamp":"2025-01-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"Done."},"timestamp":"2025-01-15T10:00:02Z"}`,
	}
	yaml := "id: ws-no-name\nsummary_count: 0\ncreated_at: 2026-03-08T12:38:01.203Z\n"

	path := writeDirSession(t, "ws-no-name", events, yaml)
	sess, _ := parseAndValidateHelper(t, path, "m", 2)

	// Falls back to first user message.
	assertEqual(t, "First user message", sess.FirstMessage, "FirstMessage")
}

func TestParseCopilotSession_WorkspaceNameWhitespaceOnly(t *testing.T) {
	events := []string{
		`{"type":"session.start","data":{"sessionId":"ws-blank"},"timestamp":"2025-01-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"Do something"},"timestamp":"2025-01-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"Done."},"timestamp":"2025-01-15T10:00:02Z"}`,
	}
	yaml := "id: ws-blank\nname:   \nsummary_count: 0\n"

	path := writeDirSession(t, "ws-blank", events, yaml)
	sess, _ := parseAndValidateHelper(t, path, "m", 2)

	// Whitespace-only name falls back to first user message.
	assertEqual(t, "Do something", sess.FirstMessage, "FirstMessage")
}

func TestParseCopilotSession_WorkspaceNoYAMLFile(t *testing.T) {
	// Directory format session with no workspace.yaml at all.
	events := []string{
		`{"type":"session.start","data":{"sessionId":"ws-noyaml"},"timestamp":"2025-01-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"Hello there"},"timestamp":"2025-01-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"Hi."},"timestamp":"2025-01-15T10:00:02Z"}`,
	}

	path := writeDirSession(t, "ws-noyaml", events, "")
	sess, _ := parseAndValidateHelper(t, path, "m", 2)

	assertEqual(t, "Hello there", sess.FirstMessage, "FirstMessage")
}

func TestParseCopilotSession_FlatFileNoWorkspaceYAML(t *testing.T) {
	// Flat .jsonl format never looks for workspace.yaml.
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"flat-sess"},"timestamp":"2025-01-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"Flat file prompt"},"timestamp":"2025-01-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"OK."},"timestamp":"2025-01-15T10:00:02Z"}`,
	)

	sess, _ := parseAndValidateHelper(t, path, "m", 2)

	assertEqual(t, "Flat file prompt", sess.FirstMessage, "FirstMessage")
}

func TestParseCopilotSession_WorkspaceNameTruncated(t *testing.T) {
	longName := strings.Repeat("a", 350)
	events := []string{
		`{"type":"session.start","data":{"sessionId":"ws-long"},"timestamp":"2025-01-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"original"},"timestamp":"2025-01-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"Done."},"timestamp":"2025-01-15T10:00:02Z"}`,
	}
	yaml := "id: ws-long\nname: " + longName + "\nsummary_count: 1\n"

	path := writeDirSession(t, "ws-long", events, yaml)
	sess, _ := parseAndValidateHelper(t, path, "m", 2)

	// truncate(s, 300) returns at most 303 bytes (300 runes + "...").
	assert.LessOrEqual(t, len(sess.FirstMessage), 303, "FirstMessage not truncated")
	assert.NotEqual(t, len(longName), len(sess.FirstMessage), "FirstMessage was not truncated at all")
}

func TestParseCopilotSession_DirectoryFormatFallbackID(t *testing.T) {
	dir := t.TempDir()
	sessDir := filepath.Join(dir, "def-789")
	require.NoError(t, os.MkdirAll(sessDir, 0o755))

	// No session.start event, so ID comes from dir name.
	content := strings.Join([]string{
		`{"type":"user.message","data":{"content":"test"},"timestamp":"2025-01-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"ok"},"timestamp":"2025-01-15T10:00:02Z"}`,
	}, "\n") + "\n"

	path := filepath.Join(sessDir, "events.jsonl")
	require.NoError(t, os.WriteFile(
		path, []byte(content), 0o644,
	))

	sess, _ := parseAndValidateHelper(t, path, "m", 2)
	assertEqual(t, "copilot:def-789", sess.ID, "session ID")
}

func TestParseCopilotSession_EmptySession(t *testing.T) {
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"empty"},"timestamp":"2025-01-15T10:00:00Z"}`,
	)

	sess, msgs, _, err := parseCopilotTestSession(t, path, "m")
	require.NoError(t, err)
	assert.Nil(t, sess, "expected nil session for empty")
	assert.Nil(t, msgs, "expected nil messages for empty")
}

func TestParseCopilotSession_NonexistentFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nonexistent.jsonl")

	sess, msgs, _, err := parseCopilotTestSession(t, path, "m")
	require.NoError(t, err, "expected nil error")
	assert.Nil(t, sess, "expected nil session for nonexistent file")
	assert.Nil(t, msgs, "expected nil messages for nonexistent file")
}

func TestParseCopilotSession_ObjectArguments(t *testing.T) {
	// arguments is a native JSON object, not a string.
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"obj-args"},"timestamp":"2025-01-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"list"},"timestamp":"2025-01-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"","toolRequests":[{"toolCallId":"tc-5","name":"glob","arguments":{"pattern":"*.go"}}]},"timestamp":"2025-01-15T10:00:02Z"}`,
		`{"type":"assistant.message","data":{"content":"done"},"timestamp":"2025-01-15T10:00:03Z"}`,
	)

	_, msgs := parseAndValidateHelper(t, path, "m", 3)

	assertToolCalls(t, msgs[1].ToolCalls, []ParsedToolCall{{
		ToolName:  "glob",
		Category:  "Glob",
		ToolUseID: "tc-5",
		InputJSON: `{"pattern":"*.go"}`,
	}})
}

func TestCopilotUserMessageCount(t *testing.T) {
	// Tool-result user messages (Content == "") should not count
	// as user prompts. This was the exact bug: Copilot emits
	// user-role messages for tool results with empty Content,
	// inflating UserMessageCount.
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"umc-test"},"timestamp":"2025-01-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"Fix the bug"},"timestamp":"2025-01-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"","toolRequests":[{"toolCallId":"tc-1","name":"view","arguments":"{}"}]},"timestamp":"2025-01-15T10:00:02Z"}`,
		`{"type":"tool.execution_complete","data":{"toolCallId":"tc-1","success":true,"result":"file contents"},"timestamp":"2025-01-15T10:00:03Z"}`,
		`{"type":"assistant.message","data":{"content":"I see the issue."},"timestamp":"2025-01-15T10:00:04Z"}`,
		`{"type":"user.message","data":{"content":"Ship it"},"timestamp":"2025-01-15T10:00:05Z"}`,
		`{"type":"assistant.message","data":{"content":"Done."},"timestamp":"2025-01-15T10:00:06Z"}`,
	)

	sess, _ := parseAndValidateHelper(t, path, "m", 6)

	// Only 2 real user prompts: "Fix the bug" and "Ship it".
	// The tool-result message at index 2 has empty Content.
	assertEqual(t, 2, sess.UserMessageCount, "UserMessageCount")
}

func TestParseCopilotSession_SkipsSyntheticSkillMessages(t *testing.T) {
	tests := []struct {
		name     string
		dataJSON string
	}{
		{
			name:     "SourceAndContent",
			dataJSON: `{"content":"<skill-context name=\"gh-cli\">\nbody\n</skill-context>","source":"skill-gh-cli"}`,
		},
		{
			name:     "SourceOnly",
			dataJSON: `{"content":"skill payload without wrapper","source":"skill-prd"}`,
		},
		{
			name:     "ContentOnly",
			dataJSON: `{"content":"<skill-context name=\"daily-summary\">\nbody\n</skill-context>"}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := writeCopilotJSONL(t,
				`{"type":"session.start","data":{"sessionId":"skill-filter"},"timestamp":"2025-01-15T10:00:00Z"}`,
				`{"type":"user.message","data":`+tt.dataJSON+`,"timestamp":"2025-01-15T10:00:01Z"}`,
				`{"type":"user.message","data":{"content":"Fix the parser"},"timestamp":"2025-01-15T10:00:02Z"}`,
				`{"type":"assistant.message","data":{"content":"Working on it."},"timestamp":"2025-01-15T10:00:03Z"}`,
			)

			sess, msgs := parseAndValidateHelper(t, path, "m", 2)

			assertEqual(t, "Fix the parser", sess.FirstMessage, "FirstMessage")
			assertEqual(t, 1, sess.UserMessageCount, "UserMessageCount")
			assertEqual(t, RoleUser, msgs[0].Role, "msgs[0].Role")
			assertEqual(t, "Fix the parser", msgs[0].Content, "msgs[0].Content")
			assertEqual(t, 0, msgs[0].Ordinal, "msgs[0].Ordinal")
			assertEqual(t, 1, msgs[1].Ordinal, "msgs[1].Ordinal")
		})
	}
}

func TestParseCopilotSession_ModelChange(t *testing.T) {
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"model-test"},"timestamp":"2025-01-15T10:00:00Z"}`,
		`{"type":"session.model_change","data":{"newModel":"claude-sonnet-4.6"},"timestamp":"2025-01-15T10:00:01Z"}`,
		`{"type":"user.message","data":{"content":"Hello"},"timestamp":"2025-01-15T10:00:02Z"}`,
		`{"type":"assistant.message","data":{"content":"Hi there"},"timestamp":"2025-01-15T10:00:03Z"}`,
	)

	_, msgs := parseAndValidateHelper(t, path, "m", 2)

	assertEqual(t, "claude-sonnet-4-6", msgs[1].Model, "msgs[1].Model")
	assertEqual(t, "", msgs[0].Model, "msgs[0].Model")
}

func TestParseCopilotSession_AssistantModel(t *testing.T) {
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"assistant-model"},"timestamp":"2025-01-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"Hello"},"timestamp":"2025-01-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"Hi there","model":"claude-sonnet-4.6"},"timestamp":"2025-01-15T10:00:02Z"}`,
	)

	_, msgs := parseAndValidateHelper(t, path, "m", 2)

	assert.Equal(t, "claude-sonnet-4-6", msgs[1].Model)
}

func TestParseCopilotSession_NoModel(t *testing.T) {
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"no-model"},"timestamp":"2025-01-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"Hello"},"timestamp":"2025-01-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"Hi"},"timestamp":"2025-01-15T10:00:02Z"}`,
	)

	_, msgs := parseAndValidateHelper(t, path, "m", 2)
	assertEqual(t, "", msgs[1].Model, "msgs[1].Model")
}

func TestParseCopilotSession_ModelMidSessionChange(t *testing.T) {
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"switch-test"},"timestamp":"2025-01-15T10:00:00Z"}`,
		`{"type":"session.model_change","data":{"newModel":"claude-sonnet-4.6"},"timestamp":"2025-01-15T10:00:01Z"}`,
		`{"type":"user.message","data":{"content":"First"},"timestamp":"2025-01-15T10:00:02Z"}`,
		`{"type":"assistant.message","data":{"content":"Reply one"},"timestamp":"2025-01-15T10:00:03Z"}`,
		`{"type":"session.model_change","data":{"newModel":"claude-haiku-4.5"},"timestamp":"2025-01-15T10:00:04Z"}`,
		`{"type":"user.message","data":{"content":"Second"},"timestamp":"2025-01-15T10:00:05Z"}`,
		`{"type":"assistant.message","data":{"content":"Reply two"},"timestamp":"2025-01-15T10:00:06Z"}`,
	)

	_, msgs := parseAndValidateHelper(t, path, "m", 4)

	assertEqual(t, "claude-sonnet-4-6", msgs[1].Model, "msgs[1].Model")
	assertEqual(t, "claude-haiku-4-5", msgs[3].Model, "msgs[3].Model")
}

func TestParseCopilotSession_ModelReset(t *testing.T) {
	// An empty newModel clears the active model so
	// subsequent assistant messages have no model.
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"reset-test"},"timestamp":"2025-01-15T10:00:00Z"}`,
		`{"type":"session.model_change","data":{"newModel":"claude-sonnet-4.6"},"timestamp":"2025-01-15T10:00:01Z"}`,
		`{"type":"user.message","data":{"content":"First"},"timestamp":"2025-01-15T10:00:02Z"}`,
		`{"type":"assistant.message","data":{"content":"Reply one"},"timestamp":"2025-01-15T10:00:03Z"}`,
		`{"type":"session.model_change","data":{"newModel":""},"timestamp":"2025-01-15T10:00:04Z"}`,
		`{"type":"user.message","data":{"content":"Second"},"timestamp":"2025-01-15T10:00:05Z"}`,
		`{"type":"assistant.message","data":{"content":"Reply two"},"timestamp":"2025-01-15T10:00:06Z"}`,
	)

	_, msgs := parseAndValidateHelper(t, path, "m", 4)

	assertEqual(t, "claude-sonnet-4-6", msgs[1].Model, "msgs[1].Model")
	assertEqual(t, "", msgs[3].Model, "msgs[3].Model (reset)")
}

func TestNormalizeCopilotModel(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"claude-sonnet-4.6", "claude-sonnet-4-6"},
		{"claude-haiku-4.5", "claude-haiku-4-5"},
		{"claude-opus-4.7", "claude-opus-4-7"},
		// GPT models use dots in the pricing catalog and must not be changed.
		{"gpt-5.4", "gpt-5.4"},
		{"gpt-5.5", "gpt-5.5"},
		{"gpt-4o", "gpt-4o"},
		{"o3-mini", "o3-mini"},
		{"", ""},
	}
	for _, tc := range tests {
		t.Run(tc.input, func(t *testing.T) {
			assert.Equal(t, tc.want, normalizeCopilotModel(tc.input))
		})
	}
}

func TestSessionIDFromPath(t *testing.T) {
	tests := []struct {
		path string
		want string
	}{
		{"/tmp/abc-123.jsonl", "abc-123"},
		{"/tmp/abc-123/events.jsonl", "abc-123"},
		{"/tmp/foo/bar.jsonl", "bar"},
	}

	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			got := sessionIDFromPath(tt.path)
			assertEqual(t, tt.want, got, "sessionIDFromPath")
		})
	}
}

func TestParseCopilotSession_OutputTokens(t *testing.T) {
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"tok-test","context":{"cwd":"/home/alice/proj","branch":"main"}},"timestamp":"2025-01-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"Hello"},"timestamp":"2025-01-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"Hi there.","outputTokens":120},"timestamp":"2025-01-15T10:00:02Z"}`,
		`{"type":"user.message","data":{"content":"How are you?"},"timestamp":"2025-01-15T10:00:03Z"}`,
		`{"type":"assistant.message","data":{"content":"I am fine.","outputTokens":85},"timestamp":"2025-01-15T10:00:04Z"}`,
	)

	sess, msgs := parseAndValidateHelper(t, path, "m", 4)

	// Session total should be sum of both assistant messages.
	assert.True(t, sess.HasTotalOutputTokens, "HasTotalOutputTokens")
	assert.Equal(t, 205, sess.TotalOutputTokens, "TotalOutputTokens")

	// Per-message token presence.
	assert.True(t, msgs[1].HasOutputTokens, "msgs[1].HasOutputTokens")
	assert.Equal(t, 120, msgs[1].OutputTokens, "msgs[1].OutputTokens")
	assert.True(t, msgs[3].HasOutputTokens, "msgs[3].HasOutputTokens")
	assert.Equal(t, 85, msgs[3].OutputTokens, "msgs[3].OutputTokens")
}

func TestParseCopilotSession_OutputTokens_Missing(t *testing.T) {
	// When outputTokens is absent, HasOutputTokens must be false.
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"no-tok","context":{"cwd":"/home/alice/proj","branch":"main"}},"timestamp":"2025-01-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"Hello"},"timestamp":"2025-01-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"Hi."},"timestamp":"2025-01-15T10:00:02Z"}`,
	)

	sess, msgs := parseAndValidateHelper(t, path, "m", 2)

	assert.False(t, sess.HasTotalOutputTokens, "HasTotalOutputTokens should be false when field absent")
	assert.Equal(t, 0, sess.TotalOutputTokens, "TotalOutputTokens should be zero")
	assert.False(t, msgs[1].HasOutputTokens, "msgs[1].HasOutputTokens should be false")
}

// parseCopilotFull calls ParseCopilotSession and returns all four values.
func parseCopilotFull(
	t *testing.T, path, machine string,
) (*ParsedSession, []ParsedMessage, []ParsedUsageEvent) {
	t.Helper()
	sess, msgs, usage, err := parseCopilotTestSession(t, path, machine)
	require.NoError(t, err)
	return sess, msgs, usage
}

func TestParseCopilotSession_ShutdownUsageEvents(t *testing.T) {
	shutdownLine := `{"type":"session.shutdown","data":{"totalNanoAiu":1750000000,"modelMetrics":{"claude-sonnet-4.6":{"usage":{"inputTokens":931647,"outputTokens":7150,"cacheReadTokens":873267,"cacheWriteTokens":51438,"reasoningTokens":432}}}},"timestamp":"2026-06-15T10:01:00Z"}`
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"shut-test","context":{"cwd":"/proj","branch":"main"}},"timestamp":"2026-06-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"Hello"},"timestamp":"2026-06-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"Hi."},"timestamp":"2026-06-15T10:00:02Z"}`,
		shutdownLine,
	)

	sess, _, usage := parseCopilotFull(t, path, "m")
	require.NotNil(t, sess)
	require.Len(t, usage, 1)

	u := usage[0]
	assert.Equal(t, "copilot:shut-test", u.SessionID)
	assert.Equal(t, "shutdown", u.Source)
	assert.Equal(t, "claude-sonnet-4-6", u.Model)
	// Fresh input = 931647 - 873267 - 51438 = 6942
	assert.Equal(t, 6942, u.InputTokens, "InputTokens should be fresh only")
	assert.Equal(t, 7150, u.OutputTokens)
	assert.Equal(t, 873267, u.CacheReadInputTokens)
	assert.Equal(t, 51438, u.CacheCreationInputTokens)
	assert.Equal(t, 432, u.ReasoningTokens)
	require.NotNil(t, u.Cost)
	assert.Equal(t, money.MustParseDollars("0.0175"), *u.Cost)
	assert.Equal(t, "exact", u.CostStatus)
	assert.Equal(t, copilotReportedCostSource, u.CostSource)
	assert.Equal(t, "shutdown:copilot:shut-test:claude-sonnet-4-6:0", u.DedupKey)
}

func TestParseCopilotSession_ReportedCostPricingCutoff(t *testing.T) {
	tests := []struct {
		name         string
		startedAt    string
		shutdownAt   string
		wantReported bool
	}{
		{
			name:         "before cutoff",
			startedAt:    "2026-05-31T23:59:59Z",
			shutdownAt:   "2026-06-01T00:01:00Z",
			wantReported: false,
		},
		{
			name:         "exactly at cutoff",
			startedAt:    "2026-06-01T00:00:00Z",
			shutdownAt:   "2026-06-01T00:01:00Z",
			wantReported: true,
		},
		{
			name:         "after cutoff",
			startedAt:    "2026-06-01T00:00:01Z",
			shutdownAt:   "2026-06-01T00:01:00Z",
			wantReported: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := writeCopilotJSONL(t,
				fmt.Sprintf(`{"type":"session.start","data":{"sessionId":"cutoff"},"timestamp":%q}`, tt.startedAt),
				fmt.Sprintf(`{"type":"user.message","data":{"content":"Hello"},"timestamp":%q}`, tt.startedAt),
				fmt.Sprintf(`{"type":"session.shutdown","data":{"totalNanoAiu":2500000000,"modelMetrics":{"claude-sonnet-4.6":{"usage":{"inputTokens":100,"outputTokens":50}}}},"timestamp":%q}`, tt.shutdownAt),
			)
			_, _, usage := parseCopilotFull(t, path, "m")
			require.Len(t, usage, 1)
			if tt.wantReported {
				require.NotNil(t, usage[0].Cost)
				assert.Equal(t, money.MustParseDollars("0.025"), *usage[0].Cost)
				assert.Equal(t, "copilot-reported", usage[0].CostSource)
			} else {
				assert.Nil(t, usage[0].Cost)
				assert.Empty(t, usage[0].CostSource)
			}
		})
	}
}

func TestParseCopilotSession_ShutdownMultiModel(t *testing.T) {
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"multi-model","context":{"cwd":"/proj","branch":"main"}},"timestamp":"2026-06-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"Hello"},"timestamp":"2026-06-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"Hi."},"timestamp":"2026-06-15T10:00:02Z"}`,
		`{"type":"session.shutdown","data":{"totalNanoAiu":2500000000,"modelMetrics":{"claude-sonnet-4.6":{"usage":{"inputTokens":100,"outputTokens":50,"cacheReadTokens":60,"cacheWriteTokens":10}},"claude-haiku-4.5":{"usage":{"inputTokens":200,"outputTokens":80,"cacheReadTokens":120,"cacheWriteTokens":20}}}},"timestamp":"2026-06-15T10:01:00Z"}`,
	)

	_, _, usage := parseCopilotFull(t, path, "m")
	require.Len(t, usage, 2)

	byModel := make(map[string]ParsedUsageEvent)
	for _, u := range usage {
		byModel[u.Model] = u
	}

	sonnet := byModel["claude-sonnet-4-6"]
	// fresh = 100 - 60 - 10 = 30
	assert.Equal(t, 30, sonnet.InputTokens)
	assert.Equal(t, 50, sonnet.OutputTokens)

	haiku := byModel["claude-haiku-4-5"]
	// fresh = 200 - 120 - 20 = 60
	assert.Equal(t, 60, haiku.InputTokens)
	assert.Equal(t, 80, haiku.OutputTokens)

	reported := money.Money{}
	carriers := 0
	for _, u := range usage {
		if u.CostSource == copilotReportedCostSource {
			require.NotNil(t, u.Cost)
			reported = money.MustAdd(reported, *u.Cost)
			carriers++
		}
	}
	assert.Equal(t, 1, carriers, "session cost must have one carrier row")
	assert.Equal(t, money.MustParseDollars("0.025"), reported)
}

func TestParseCopilotSession_MultiShutdown_SameModel(t *testing.T) {
	// Sessions with compaction have multiple shutdown events for the
	// same model. All segments must be captured with distinct DedupKeys.
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"multi-shut","context":{"cwd":"/proj","branch":"main"}},"timestamp":"2026-06-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"Hello"},"timestamp":"2026-06-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"Hi."},"timestamp":"2026-06-15T10:00:02Z"}`,
		`{"type":"session.shutdown","data":{"totalNanoAiu":1250000000,"modelMetrics":{"claude-sonnet-4.6":{"usage":{"inputTokens":100,"outputTokens":50,"cacheReadTokens":60,"cacheWriteTokens":10}}}},"timestamp":"2026-06-15T10:01:00Z"}`,
		`{"type":"user.message","data":{"content":"Continue"},"timestamp":"2026-06-15T10:02:00Z"}`,
		`{"type":"assistant.message","data":{"content":"Sure."},"timestamp":"2026-06-15T10:02:01Z"}`,
		`{"type":"session.shutdown","data":{"totalNanoAiu":2750000000,"modelMetrics":{"claude-sonnet-4.6":{"usage":{"inputTokens":300,"outputTokens":80,"cacheReadTokens":250,"cacheWriteTokens":20}}}},"timestamp":"2026-06-15T10:03:00Z"}`,
	)

	_, _, usage := parseCopilotFull(t, path, "m")
	require.Len(t, usage, 2, "both shutdown segments must be captured")

	assert.Equal(t, "shutdown:copilot:multi-shut:claude-sonnet-4-6:0", usage[0].DedupKey)
	assert.Equal(t, "shutdown:copilot:multi-shut:claude-sonnet-4-6:1", usage[1].DedupKey)

	// First segment: fresh = 100 - 60 - 10 = 30
	assert.Equal(t, 30, usage[0].InputTokens)
	assert.Equal(t, 50, usage[0].OutputTokens)

	// Second segment: fresh = 300 - 250 - 20 = 30
	assert.Equal(t, 30, usage[1].InputTokens)
	assert.Equal(t, 80, usage[1].OutputTokens)
	assert.Nil(t, usage[0].Cost,
		"earlier cumulative shutdown total must be superseded")
	require.NotNil(t, usage[1].Cost)
	assert.Equal(t, money.MustParseDollars("0.0275"), *usage[1].Cost)
	assert.Equal(t, copilotReportedCostSource, usage[1].CostSource)
}

func TestParseCopilotSession_MultiShutdown_MissingTotalPreservesReportedCost(
	t *testing.T,
) {
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"multi-shut-missing-total","context":{"cwd":"/proj","branch":"main"}},"timestamp":"2026-06-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"Hello"},"timestamp":"2026-06-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"Hi."},"timestamp":"2026-06-15T10:00:02Z"}`,
		`{"type":"session.shutdown","data":{"totalNanoAiu":1250000000,"modelMetrics":{"claude-sonnet-4.6":{"usage":{"inputTokens":100,"outputTokens":50}}}},"timestamp":"2026-06-15T10:01:00Z"}`,
		`{"type":"session.shutdown","data":{"modelMetrics":{"claude-sonnet-4.6":{"usage":{"inputTokens":200,"outputTokens":80}}}},"timestamp":"2026-06-15T10:03:00Z"}`,
	)

	_, _, usage := parseCopilotFull(t, path, "m")
	require.Len(t, usage, 2)
	require.NotNil(t, usage[0].Cost,
		"shutdown without totalNanoAiu must preserve the last reported total")
	assert.Equal(t, money.MustParseDollars("0.0125"), *usage[0].Cost)
	assert.Equal(t, copilotReportedCostSource, usage[0].CostSource)
	assert.Nil(t, usage[1].Cost)
	assert.Empty(t, usage[1].CostSource)
}

func TestParseCopilotSession_MultiShutdown_InvalidTotalPreservesReportedCost(
	t *testing.T,
) {
	tests := []struct {
		name  string
		value string
	}{
		{name: "null", value: "null"},
		{name: "nonnumeric", value: `"invalid"`},
		{name: "negative", value: "-1"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := writeCopilotJSONL(t,
				`{"type":"session.start","data":{"sessionId":"multi-shut-invalid-total","context":{"cwd":"/proj","branch":"main"}},"timestamp":"2026-06-15T10:00:00Z"}`,
				`{"type":"user.message","data":{"content":"Hello"},"timestamp":"2026-06-15T10:00:01Z"}`,
				`{"type":"session.shutdown","data":{"totalNanoAiu":1250000000,"modelMetrics":{"claude-sonnet-4.6":{"usage":{"inputTokens":100,"outputTokens":50}}}},"timestamp":"2026-06-15T10:01:00Z"}`,
				fmt.Sprintf(`{"type":"session.shutdown","data":{"totalNanoAiu":%s,"modelMetrics":{"claude-sonnet-4.6":{"usage":{"inputTokens":200,"outputTokens":80}}}},"timestamp":"2026-06-15T10:03:00Z"}`, tt.value),
			)

			_, _, usage := parseCopilotFull(t, path, "m")
			require.Len(t, usage, 2)
			require.NotNil(t, usage[0].Cost)
			assert.Equal(t, money.MustParseDollars("0.0125"), *usage[0].Cost)
			assert.Equal(t, copilotReportedCostSource, usage[0].CostSource)
			assert.Nil(t, usage[1].Cost)
			assert.Empty(t, usage[1].CostSource)
		})
	}
}

func TestParseCopilotSession_MultiShutdown_LastZeroIsAuthoritative(t *testing.T) {
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"multi-shut-zero","context":{"cwd":"/proj","branch":"main"}},"timestamp":"2026-06-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"Hello"},"timestamp":"2026-06-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"Hi."},"timestamp":"2026-06-15T10:00:02Z"}`,
		`{"type":"session.shutdown","data":{"totalNanoAiu":1250000000,"modelMetrics":{"claude-sonnet-4.6":{"usage":{"inputTokens":100,"outputTokens":50}}}},"timestamp":"2026-06-15T10:01:00Z"}`,
		`{"type":"session.shutdown","data":{"totalNanoAiu":0,"modelMetrics":{"claude-sonnet-4.6":{"usage":{"inputTokens":200,"outputTokens":80}}}},"timestamp":"2026-06-15T10:03:00Z"}`,
	)

	_, _, usage := parseCopilotFull(t, path, "m")
	require.Len(t, usage, 2)
	assert.Nil(t, usage[0].Cost)
	require.NotNil(t, usage[1].Cost)
	assert.Zero(t, *usage[1].Cost)
	assert.Equal(t, copilotReportedCostSource, usage[1].CostSource)
}

func TestParseCopilotSession_ShutdownZeroUsage_Skipped(t *testing.T) {
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"zero-use","context":{"cwd":"/proj","branch":"main"}},"timestamp":"2025-01-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"Hello"},"timestamp":"2025-01-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"Hi."},"timestamp":"2025-01-15T10:00:02Z"}`,
		`{"type":"session.shutdown","data":{"modelMetrics":{"claude-sonnet-4.6":{"usage":{"inputTokens":0,"outputTokens":0,"cacheReadTokens":0,"cacheWriteTokens":0,"reasoningTokens":0}}}},"timestamp":"2025-01-15T10:01:00Z"}`,
	)

	_, _, usage := parseCopilotFull(t, path, "m")
	assert.Empty(t, usage, "zero-usage model entry should be skipped")
}

func TestParseCopilotSession_NoShutdown_NoUsageEvents(t *testing.T) {
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"no-shut","context":{"cwd":"/proj","branch":"main"}},"timestamp":"2025-01-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"Hello"},"timestamp":"2025-01-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"Hi.","model":"gpt-5.6-terra","outputTokens":42},"timestamp":"2025-01-15T10:00:02Z"}`,
	)

	_, msgs, usage := parseCopilotFull(t, path, "m")
	assert.Empty(t, usage, "no shutdown event should produce no usage events")
	assert.Equal(t, "gpt-5.6-terra", msgs[1].Model)
	assert.JSONEq(t, `{"output_tokens":42}`, string(msgs[1].TokenUsage))
}

func TestParseCopilotSession_ShutdownUsageSuppressesMessageFallback(t *testing.T) {
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"shutdown-wins"},"timestamp":"2026-06-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"Hello"},"timestamp":"2026-06-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"Hi.","model":"gpt-5.6-terra","outputTokens":42},"timestamp":"2026-06-15T10:00:02Z"}`,
		`{"type":"session.shutdown","data":{"modelMetrics":{"gpt-5.6-terra":{"usage":{"inputTokens":100,"outputTokens":50}}}},"timestamp":"2026-06-15T10:01:00Z"}`,
	)

	_, msgs, usage := parseCopilotFull(t, path, "m")

	require.Len(t, usage, 1)
	assert.Equal(t, 50, usage[0].OutputTokens)
	assert.Empty(t, msgs[1].TokenUsage)
}

func TestCopilotResumedOutputAfterShutdown(t *testing.T) {
	path := writeCopilotJSONL(t,
		`{"type":"session.start","timestamp":"2026-09-01T10:00:00Z","data":{"sessionId":"resumed"}}`,
		`{"type":"assistant.message","timestamp":"2026-09-01T10:00:01Z","data":{"content":"First","model":"gpt-5.4","outputTokens":3}}`,
		`{"type":"session.shutdown","timestamp":"2026-09-01T10:00:02Z","data":{"modelMetrics":{"gpt-5.4":{"usage":{"outputTokens":3}}}}}`,
		`{"type":"assistant.message","timestamp":"2026-09-01T11:00:00Z","data":{"content":"Later","model":"gpt-5.4","outputTokens":7}}`,
	)
	_, msgs, usage := parseCopilotFull(t, path, "local")
	require.Len(t, usage, 1)
	assert.Equal(t, 3, usage[0].OutputTokens)
	assert.Empty(t, msgs[0].TokenUsage)
	assert.JSONEq(t, `{"output_tokens":7}`, string(msgs[1].TokenUsage))
}

func TestParseCopilotSession_UsageRecords(t *testing.T) {
	lines := []string{
		`{"type":"session.start","timestamp":"2026-05-01T23:58:00Z","data":{"sessionId":"receipts"}}`,
		`{"type":"user.message","data":{"content":"Hello"}}`,
		`{"type":"session.usage_record","timestamp":"2026-05-01T23:59:00Z","data":{"usage":{"model":"claude-sonnet-4.6","inputTokens":100,"outputTokens":30,"cacheReadTokens":40,"cacheWriteTokens":10,"reasoningTokens":5}}}`,
		`{"type":"session.usage_record","timestamp":"2026-05-02T00:01:00Z","data":{"usage":{"model":"claude-sonnet-4.6","inputTokens":200,"outputTokens":70,"cacheReadTokens":80,"cacheWriteTokens":20}}}`,
		`{"type":"session.usage_record","timestamp":"2026-05-02T00:02:00Z","data":{"usage":{"model":"claude-sonnet-4.6"}}}`,
	}
	sess, _, events, err := parseCopilotTestSession(t, writeCopilotJSONL(t, lines...), "local")
	require.NoError(t, err)
	require.NotNil(t, sess)
	require.Len(t, events, 2)
	assert.True(t, sess.HasTotalOutputTokens)
	assert.Equal(t, 100, sess.TotalOutputTokens)
	assert.Equal(t, 200, sess.PeakContextTokens)
	assert.Equal(t, "2026-05-01T23:59:00Z", events[0].OccurredAt)
	assert.Equal(t, "2026-05-02T00:01:00Z", events[1].OccurredAt)
	assert.Equal(t, 50, events[0].InputTokens)
	assert.Equal(t, 40, events[0].CacheReadInputTokens)
	assert.Equal(t, 10, events[0].CacheCreationInputTokens)
	assert.Equal(t, 5, events[0].ReasoningTokens)
	assert.Equal(t, 100, events[1].InputTokens)
	for _, event := range events {
		assert.Equal(t, "usage-record", event.Source)
		assert.Equal(t, "claude-sonnet-4-6", event.Model)
	}
}

func TestParseCopilotSession_UsageRecordsKeepUncoveredShutdown(t *testing.T) {
	const coveredShutdown = `{"type":"session.shutdown","timestamp":"2026-09-01T12:03:00Z","data":{"modelMetrics":{"gpt-5.4":{"usage":{"inputTokens":100,"outputTokens":7}}}}}`
	const laterShutdown = `{"type":"session.shutdown","timestamp":"2026-09-01T12:04:00Z","data":{"modelMetrics":{"gpt-5.4":{"usage":{"inputTokens":100,"outputTokens":7}}}}}`
	for _, tc := range []struct {
		name       string
		extra      []string
		wantOutput int
		wantRows   int
		withOutput bool
	}{
		{"crashed after receipt", nil, 507, 2, false},
		{"next shutdown has no receipts", []string{coveredShutdown, laterShutdown}, 507, 2, false},
		{"shutdown covers message output", nil, 507, 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lines := []string{
				`{"type":"session.start","timestamp":"2026-09-01T12:00:00Z"}`,
				`{"type":"user.message","data":{"content":"Hello"}}`,
			}
			if tc.withOutput {
				lines = append(lines, `{"type":"assistant.message","timestamp":"2026-09-01T12:00:30Z","data":{"content":"First","model":"gpt-5.4","outputTokens":500}}`)
			}
			lines = append(lines,
				`{"type":"session.shutdown","timestamp":"2026-09-01T12:01:00Z","data":{"modelMetrics":{"gpt-5.4":{"usage":{"inputTokens":1000,"outputTokens":500}}}}}`,
				`{"type":"session.usage_record","timestamp":"2026-09-01T12:02:00Z","data":{"usage":{"model":"gpt-5.4","inputTokens":100,"outputTokens":7}}}`,
			)
			lines = append(lines, tc.extra...)
			sess, _, events, err := parseCopilotTestSession(t, writeCopilotJSONL(t, lines...), "local")
			require.NoError(t, err)
			require.NotNil(t, sess)
			assert.True(t, sess.HasTotalOutputTokens)
			assert.Equal(t, tc.wantOutput, sess.TotalOutputTokens)
			assert.True(t, sess.HasPeakContextTokens)
			assert.Equal(t, 100, sess.PeakContextTokens)
			require.Len(t, events, tc.wantRows)
			assert.Equal(t, "usage-record", events[0].Source)
			assert.Equal(t, 7, events[0].OutputTokens)
			assert.Equal(t, "shutdown", events[1].Source)
			assert.Equal(t, 1000, events[1].InputTokens)
			assert.Equal(t, 500, events[1].OutputTokens)
		})
	}
}

func TestParseCopilotSession_UsageRecordReportedCost(t *testing.T) {
	const receipt = `{"type":"session.usage_record","timestamp":"2026-09-01T12:01:00Z","data":{"usage":{"model":"gpt-5.4","inputTokens":100,"outputTokens":7}}}`
	const emptyReceipt = `{"type":"session.usage_record","data":{"usage":{}}}`
	const costOnly = `{"type":"session.shutdown","timestamp":"2026-09-01T12:02:00Z","data":{"totalNanoAiu":100000000}}`
	const withMetrics = `{"type":"session.shutdown","timestamp":"2026-09-01T12:02:00Z","data":{"totalNanoAiu":100000000,"modelMetrics":{"gpt-5.4":{"usage":{"inputTokens":100,"outputTokens":7}}}}}`
	for _, tc := range []struct {
		name       string
		lines      []string
		wantCost   bool
		wantOutput int
		wantRows   int
	}{
		{"cost only covers receipt", []string{receipt, costOnly}, true, 7, 2},
		{"empty receipts preserve reported cost", []string{receipt, costOnly, emptyReceipt, withMetrics, emptyReceipt}, true, 7, 2},
		{"empty receipts before usable receipt preserve shutdown metrics", []string{emptyReceipt, withMetrics, emptyReceipt, receipt}, false, 14, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lines := append([]string{
				`{"type":"session.start","timestamp":"2026-09-01T12:00:00Z"}`,
				`{"type":"user.message","data":{"content":"Hello"}}`,
			}, tc.lines...)
			sess, _, events, err := parseCopilotTestSession(t, writeCopilotJSONL(t, lines...), "local")
			require.NoError(t, err)
			require.NotNil(t, sess)
			assert.Equal(t, tc.wantOutput, sess.TotalOutputTokens)
			require.Len(t, events, tc.wantRows)
			assert.Equal(t, "usage-record", events[0].Source)
			if tc.wantCost {
				costEvent := events[len(events)-1]
				require.NotNil(t, costEvent.Cost)
				assert.Equal(t, money.MustParseDollars("0.001"), *costEvent.Cost)
				assert.Equal(t, copilotReportedCostSource, costEvent.CostSource)
				assert.Zero(t, costEvent.InputTokens)
				assert.Zero(t, costEvent.OutputTokens)
			} else {
				for _, event := range events {
					assert.Nil(t, event.Cost)
					assert.Empty(t, event.CostSource)
				}
			}
		})
	}
}

func TestCopilotSubagentMixedOwnershipPreservesUnidentifiedOutput(t *testing.T) {
	path := writeCopilotJSONL(t,
		`{"type":"session.start","timestamp":"2026-11-01T10:00:00Z","data":{"sessionId":"mixed"}}`,
		`{"type":"session.model_change","timestamp":"2026-11-01T10:00:00Z","data":{"newModel":"gpt-5.4"}}`,
		`{"type":"assistant.message","timestamp":"2026-11-01T10:00:01Z","data":{"content":"Main turn","outputTokens":40,"toolRequests":[{"name":"task","toolCallId":"call-a"},{"name":"task","toolCallId":"call-u"}]}}`,
		`{"type":"subagent.started","timestamp":"2026-11-01T10:00:02Z","agentId":"child-a","data":{"toolCallId":"call-a","agentName":"explore","model":"claude-sonnet-4.6"}}`,
		`{"type":"assistant.message","timestamp":"2026-11-01T10:00:03Z","agentId":"child-a","data":{"parentToolCallId":"call-a","content":"Identified child","outputTokens":50}}`,
		`{"type":"subagent.started","timestamp":"2026-11-01T10:00:04Z","data":{"toolCallId":"call-u","agentName":"helper","model":"claude-haiku-4.5"}}`,
		`{"type":"assistant.message","timestamp":"2026-11-01T10:00:05Z","data":{"parentToolCallId":"call-u","content":"Unidentified child","outputTokens":30}}`,
		`{"type":"session.shutdown","timestamp":"2026-11-01T10:00:06Z","data":{"totalNanoAiu":15000000,"modelMetrics":{"gpt-5.4":{"usage":{"inputTokens":200,"outputTokens":40}},"claude-sonnet-4.6":{"usage":{"inputTokens":300,"outputTokens":50}},"claude-haiku-4.5":{"usage":{"inputTokens":150,"outputTokens":30}}},"agentMetrics":{"main":{"modelMetrics":{"gpt-5.4":{"usage":{"inputTokens":200,"outputTokens":40}}}}}}}`,
	)

	results, err := newCopilotTestProvider(t).parseSessionsWithStore(t.Context(), path, "local", "")
	require.NoError(t, err)
	require.Len(t, results, 2)

	parent := results[0]
	child := results[1]
	assert.Equal(t, "copilot:mixed", parent.Session.ID)
	assert.Equal(t, "copilot:mixed:agent:child-a", child.Session.ID)

	// Parent shutdown accounting uses parent-only agentMetrics.main, excluding child-a.
	require.Len(t, parent.UsageEvents, 1)
	assert.Equal(t, "shutdown", parent.UsageEvents[0].Source)
	assert.Equal(t, "gpt-5.4", parent.UsageEvents[0].Model)
	assert.Equal(t, 200, parent.UsageEvents[0].InputTokens)
	assert.Equal(t, 40, parent.UsageEvents[0].OutputTokens)

	// Parent's own message is covered by agentMetrics.main; the flattened
	// unidentified child message retains its fallback TokenUsage and model.
	require.Len(t, parent.Messages, 2)
	assert.Empty(t, string(parent.Messages[0].TokenUsage))
	assert.Equal(t, "claude-haiku-4-5", parent.Messages[1].Model)
	assert.JSONEq(t, `{"output_tokens":30}`, string(parent.Messages[1].TokenUsage))
	assert.Equal(t, 70, parent.Session.TotalOutputTokens)

	// Inclusive conversation totals stay non-additive reconciliation metadata.
	require.NotNil(t, parent.Session.SessionTotal)
	assert.Equal(t, SubagentScopeIncluded, parent.Session.SessionTotal.SubagentScope)
	require.NotNil(t, parent.Session.SessionTotal.Cost)
	assert.Equal(t, copilotCost(15000000), *parent.Session.SessionTotal.Cost)
	assert.Len(t, parent.Session.SessionTotal.Models, 3)

	// Identified child keeps its own message fallback output.
	require.Len(t, child.Messages, 1)
	assert.Equal(t, "claude-sonnet-4-6", child.Messages[0].Model)
	assert.JSONEq(t, `{"output_tokens":50}`, string(child.Messages[0].TokenUsage))
	assert.Equal(t, 50, child.Session.TotalOutputTokens)
}

func TestCopilotSubagentChildReceiptBeforeParentShutdownAndFirstParentReceipt(t *testing.T) {
	t.Run("preserves parent shutdown tokens after child receipt and before first parent receipt", func(t *testing.T) {
		path := writeCopilotJSONL(t,
			`{"type":"session.start","timestamp":"2026-11-01T10:00:00Z","data":{"sessionId":"child-then-parent"}}`,
			`{"type":"user.message","timestamp":"2026-11-01T10:00:01Z","data":{"content":"Start"}}`,
			`{"type":"assistant.message","timestamp":"2026-11-01T10:00:02Z","data":{"content":"Delegated","toolRequests":[{"name":"task","toolCallId":"call-a"}]}}`,
			`{"type":"subagent.started","timestamp":"2026-11-01T10:00:03Z","agentId":"child-a","data":{"toolCallId":"call-a","agentName":"explore","model":"claude-sonnet-4.6"}}`,
			`{"type":"session.usage_record","timestamp":"2026-11-01T10:00:04Z","agentId":"child-a","data":{"usage":{"model":"claude-sonnet-4.6","inputTokens":300,"outputTokens":40}}}`,
			`{"type":"session.shutdown","timestamp":"2026-11-01T10:00:05Z","data":{"modelMetrics":{"gpt-5.4":{"usage":{"inputTokens":1500,"cacheReadTokens":300,"cacheWriteTokens":200,"reasoningTokens":60,"outputTokens":50}},"claude-sonnet-4.6":{"usage":{"inputTokens":300,"outputTokens":40}}},"agentMetrics":{"main":{"modelMetrics":{"gpt-5.4":{"usage":{"inputTokens":1500,"cacheReadTokens":300,"cacheWriteTokens":200,"reasoningTokens":60,"outputTokens":50}}}}}}}`,
			`{"type":"session.resume","timestamp":"2026-11-01T10:05:00Z"}`,
			`{"type":"session.usage_record","timestamp":"2026-11-01T10:05:01Z","data":{"usage":{"model":"gpt-5.4","inputTokens":200,"outputTokens":15}}}`,
			`{"type":"session.shutdown","timestamp":"2026-11-01T10:05:02Z","data":{"modelMetrics":{"gpt-5.4":{"usage":{"inputTokens":1700,"cacheReadTokens":300,"cacheWriteTokens":200,"reasoningTokens":60,"outputTokens":65}},"claude-sonnet-4.6":{"usage":{"inputTokens":300,"outputTokens":40}}},"agentMetrics":{"main":{"modelMetrics":{"gpt-5.4":{"usage":{"inputTokens":1700,"cacheReadTokens":300,"cacheWriteTokens":200,"reasoningTokens":60,"outputTokens":65}}}}}}}`,
		)

		results, err := newCopilotTestProvider(t).parseSessionsWithStore(t.Context(), path, "local", "")
		require.NoError(t, err)
		require.Len(t, results, 2)

		parent := results[0]
		child := results[1]
		assert.Equal(t, "copilot:child-then-parent", parent.Session.ID)
		assert.Equal(t, "copilot:child-then-parent:agent:child-a", child.Session.ID)

		require.Len(t, parent.UsageEvents, 2)
		assert.Equal(t, "usage-record", parent.UsageEvents[0].Source)
		assert.Equal(t, 200, parent.UsageEvents[0].InputTokens)
		assert.Equal(t, 15, parent.UsageEvents[0].OutputTokens)

		assert.Equal(t, "shutdown", parent.UsageEvents[1].Source)
		assert.Equal(t, 1000, parent.UsageEvents[1].InputTokens)
		assert.Equal(t, 300, parent.UsageEvents[1].CacheReadInputTokens)
		assert.Equal(t, 200, parent.UsageEvents[1].CacheCreationInputTokens)
		assert.Equal(t, 60, parent.UsageEvents[1].ReasoningTokens)
		assert.Equal(t, 50, parent.UsageEvents[1].OutputTokens)
		assert.Equal(t, 65, parent.Session.TotalOutputTokens)

		require.Len(t, child.UsageEvents, 1)
		assert.Equal(t, 40, child.Session.TotalOutputTokens)
	})

	t.Run("retains only latest overlapping cumulative parent shutdown before first parent receipt", func(t *testing.T) {
		path := writeCopilotJSONL(t,
			`{"type":"session.start","timestamp":"2026-11-01T10:00:00Z","data":{"sessionId":"cumul-parent"}}`,
			`{"type":"user.message","timestamp":"2026-11-01T10:00:01Z","data":{"content":"Start"}}`,
			`{"type":"session.shutdown","timestamp":"2026-11-01T10:00:02Z","data":{"modelMetrics":{"gpt-5.4":{"usage":{"inputTokens":100,"outputTokens":10}}},"agentMetrics":{"main":{"modelMetrics":{"gpt-5.4":{"usage":{"inputTokens":100,"outputTokens":10}}}}}}}`,
			`{"type":"subagent.started","timestamp":"2026-11-01T10:00:03Z","agentId":"child-a","data":{"toolCallId":"call-a","agentName":"explore","model":"claude-sonnet-4.6"}}`,
			`{"type":"session.usage_record","timestamp":"2026-11-01T10:00:04Z","agentId":"child-a","data":{"usage":{"model":"claude-sonnet-4.6","inputTokens":300,"outputTokens":40}}}`,
			`{"type":"session.shutdown","timestamp":"2026-11-01T10:00:05Z","data":{"modelMetrics":{"gpt-5.4":{"usage":{"inputTokens":500,"outputTokens":25}},"claude-sonnet-4.6":{"usage":{"inputTokens":300,"outputTokens":40}}},"agentMetrics":{"main":{"modelMetrics":{"gpt-5.4":{"usage":{"inputTokens":500,"outputTokens":25}}}}}}}`,
			`{"type":"session.resume","timestamp":"2026-11-01T10:02:00Z"}`,
			`{"type":"session.shutdown","timestamp":"2026-11-01T10:02:05Z","data":{"modelMetrics":{"gpt-5.4":{"usage":{"inputTokens":900,"outputTokens":45}},"claude-sonnet-4.6":{"usage":{"inputTokens":300,"outputTokens":40}}},"agentMetrics":{"main":{"modelMetrics":{"gpt-5.4":{"usage":{"inputTokens":900,"outputTokens":45}}}}}}}`,
			`{"type":"session.resume","timestamp":"2026-11-01T10:05:00Z"}`,
			`{"type":"session.usage_record","timestamp":"2026-11-01T10:05:01Z","data":{"usage":{"model":"gpt-5.4","inputTokens":200,"outputTokens":15}}}`,
		)

		results, err := newCopilotTestProvider(t).parseSessionsWithStore(t.Context(), path, "local", "")
		require.NoError(t, err)
		require.Len(t, results, 2)

		parent := results[0]
		require.Len(t, parent.UsageEvents, 3, "expected parent receipt + pre-receipt additive shutdown + latest post-receipt cumulative shutdown")
		assert.Equal(t, "usage-record", parent.UsageEvents[0].Source)
		assert.Equal(t, 15, parent.UsageEvents[0].OutputTokens)
		assert.Equal(t, "shutdown", parent.UsageEvents[1].Source)
		assert.Equal(t, 100, parent.UsageEvents[1].InputTokens)
		assert.Equal(t, 10, parent.UsageEvents[1].OutputTokens)
		assert.Equal(t, "shutdown", parent.UsageEvents[2].Source)
		assert.Equal(t, 900, parent.UsageEvents[2].InputTokens)
		assert.Equal(t, 45, parent.UsageEvents[2].OutputTokens)
		assert.Equal(t, 70, parent.Session.TotalOutputTokens)
	})

	t.Run("preserves uncovered parent shutdown when only an unidentified child emits a receipt", func(t *testing.T) {
		path := writeCopilotJSONL(t,
			`{"type":"session.start","timestamp":"2026-11-01T10:00:00Z","data":{"sessionId":"mixed-unidentified-receipt"}}`,
			`{"type":"user.message","timestamp":"2026-11-01T10:00:01Z","data":{"content":"Start"}}`,
			`{"type":"assistant.message","timestamp":"2026-11-01T10:00:02Z","data":{"content":"Spawning both","model":"gpt-5.4","outputTokens":50,"toolRequests":[{"toolCallId":"call-a","name":"task"},{"toolCallId":"call-u","name":"task"}]}}`,
			`{"type":"subagent.started","timestamp":"2026-11-01T10:00:03Z","agentId":"child-a","data":{"toolCallId":"call-a","agentName":"explore","model":"claude-sonnet-4.6"}}`,
			`{"type":"session.usage_record","timestamp":"2026-11-01T10:00:04Z","agentId":"child-a","data":{"usage":{"model":"claude-sonnet-4.6","inputTokens":300,"outputTokens":40}}}`,
			`{"type":"session.usage_record","timestamp":"2026-11-01T10:00:05Z","data":{"parentToolCallId":"call-u","usage":{"model":"gpt-5.4","inputTokens":120,"outputTokens":10}}}`,
			`{"type":"assistant.message","timestamp":"2026-11-01T10:00:05.5Z","data":{"parentToolCallId":"call-u","content":"Unidentified child answer","model":"gpt-5.4","outputTokens":10}}`,
			`{"type":"session.shutdown","timestamp":"2026-11-01T10:00:06Z","data":{"totalNanoAiu":1000000000,"modelMetrics":{"gpt-5.4":{"usage":{"inputTokens":1620,"cacheReadTokens":300,"cacheWriteTokens":200,"reasoningTokens":60,"outputTokens":60}},"claude-sonnet-4.6":{"usage":{"inputTokens":300,"outputTokens":40}}},"agentMetrics":{"main":{"totalNanoAiu":700000000,"modelMetrics":{"gpt-5.4":{"usage":{"inputTokens":1500,"cacheReadTokens":300,"cacheWriteTokens":200,"reasoningTokens":60,"outputTokens":50}}}}}}}`,
			`{"type":"session.shutdown","timestamp":"2026-11-01T10:01:06Z","data":{"totalNanoAiu":1100000000,"modelMetrics":{"gpt-5.4":{"usage":{"inputTokens":1620,"cacheReadTokens":300,"cacheWriteTokens":200,"reasoningTokens":60,"outputTokens":60}},"claude-sonnet-4.6":{"usage":{"inputTokens":300,"outputTokens":40}}},"agentMetrics":{"main":{"totalNanoAiu":800000000,"modelMetrics":{"gpt-5.4":{"usage":{"inputTokens":1500,"cacheReadTokens":300,"cacheWriteTokens":200,"reasoningTokens":60,"outputTokens":50}}}}}}}`,
		)

		results, err := newCopilotTestProvider(t).parseSessionsWithStore(t.Context(), path, "local", "")
		require.NoError(t, err)
		require.Len(t, results, 2)

		parent := results[0]
		child := results[1]
		assert.Equal(t, "copilot:mixed-unidentified-receipt", parent.Session.ID)
		assert.Equal(t, "copilot:mixed-unidentified-receipt:agent:child-a", child.Session.ID)

		require.Len(t, parent.UsageEvents, 2, "expected unidentified child receipt + single cumulative main shutdown without main-only authoritative cost")
		assert.Equal(t, "usage-record", parent.UsageEvents[0].Source)
		assert.Equal(t, 120, parent.UsageEvents[0].InputTokens)
		assert.Equal(t, 10, parent.UsageEvents[0].OutputTokens)
		assert.Nil(t, parent.UsageEvents[0].Cost)

		assert.Equal(t, "shutdown", parent.UsageEvents[1].Source)
		assert.Equal(t, 1000, parent.UsageEvents[1].InputTokens)
		assert.Equal(t, 300, parent.UsageEvents[1].CacheReadInputTokens)
		assert.Equal(t, 200, parent.UsageEvents[1].CacheCreationInputTokens)
		assert.Equal(t, 60, parent.UsageEvents[1].ReasoningTokens)
		assert.Equal(t, 50, parent.UsageEvents[1].OutputTokens)
		assert.Nil(t, parent.UsageEvents[1].Cost, "main-only reported cost must not override estimates when unidentified child tokens stay on the parent")
		assert.Empty(t, parent.UsageEvents[1].CostSource)
		assert.Equal(t, 60, parent.Session.TotalOutputTokens)

		require.NotNil(t, parent.Session.SessionTotal)
		assert.Equal(t, SubagentScopeIncluded, parent.Session.SessionTotal.SubagentScope)
		require.NotNil(t, parent.Session.SessionTotal.Cost)
		assert.Equal(t, int64(11000), parent.Session.SessionTotal.Cost.Microdollars)

		require.Len(t, child.UsageEvents, 1)
		assert.Equal(t, 40, child.Session.TotalOutputTokens)
	})

	t.Run("preserves main reported cost when all children are identified", func(t *testing.T) {
		path := writeCopilotJSONL(t,
			`{"type":"session.start","timestamp":"2026-11-01T10:00:00Z","data":{"sessionId":"all-identified-cost"}}`,
			`{"type":"assistant.message","timestamp":"2026-11-01T10:00:01Z","data":{"content":"Main","model":"gpt-5.4","outputTokens":20,"toolRequests":[{"toolCallId":"call-a","name":"task"}]}}`,
			`{"type":"subagent.started","timestamp":"2026-11-01T10:00:02Z","agentId":"child-a","data":{"toolCallId":"call-a","agentName":"explore","model":"claude-sonnet-4.6"}}`,
			`{"type":"session.usage_record","timestamp":"2026-11-01T10:00:03Z","agentId":"child-a","data":{"usage":{"model":"claude-sonnet-4.6","inputTokens":300,"outputTokens":40}}}`,
			`{"type":"session.shutdown","timestamp":"2026-11-01T10:00:04Z","data":{"totalNanoAiu":1000000000,"modelMetrics":{"gpt-5.4":{"usage":{"inputTokens":200,"outputTokens":20}},"claude-sonnet-4.6":{"usage":{"inputTokens":300,"outputTokens":40}}},"agentMetrics":{"main":{"totalNanoAiu":600000000,"modelMetrics":{"gpt-5.4":{"usage":{"inputTokens":200,"outputTokens":20}}}}}}}`,
		)

		results, err := newCopilotTestProvider(t).parseSessionsWithStore(t.Context(), path, "local", "")
		require.NoError(t, err)
		require.Len(t, results, 2)

		parent := results[0]
		require.Len(t, parent.UsageEvents, 1)
		require.NotNil(t, parent.UsageEvents[0].Cost)
		assert.Equal(t, int64(6000), parent.UsageEvents[0].Cost.Microdollars)
		assert.Equal(t, copilotReportedCostSource, parent.UsageEvents[0].CostSource)
		require.NotNil(t, parent.Session.SessionTotal)
		require.NotNil(t, parent.Session.SessionTotal.Cost)
		assert.Equal(t, int64(10000), parent.Session.SessionTotal.Cost.Microdollars)
	})
}
