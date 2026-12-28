package claude

import (
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
	"go.kenn.io/agentsview/internal/testjsonl"
)

// claudeCostStateLine is a cost-state record in the shape Claude Code 2.1
// writes: cumulative totals of its in-process cost tracker.
func claudeCostStateLine(totalUSD, opusUSD string, opusOutput int, unknown bool) string {
	unknownJSON := "false"
	if unknown {
		unknownJSON = "true"
	}
	return `{"type":"cost-state","sessionId":"cost-sess","totalCostUSD":` + totalUSD +
		`,"totalAPIDuration":1000,"totalDuration":2000,"startTime":1794009864110,` +
		`"modelUsage":{"claude-opus-5-5":{"inputTokens":1243,"outputTokens":` +
		strconv.Itoa(opusOutput) + `,"thinkingTokens":400,"cacheReadInputTokens":510115,` +
		`"cacheCreationInputTokens":59688,"cacheCreationEphemeral5mInputTokens":59688,` +
		`"cacheCreationEphemeral1hInputTokens":0,"webSearchRequests":1,"costUSD":` + opusUSD + `},` +
		`"claude-haiku-5-5":{"inputTokens":900,"outputTokens":30,"thinkingTokens":0,` +
		`"cacheReadInputTokens":0,"cacheCreationInputTokens":0,"webSearchRequests":0,"costUSD":0.001}},` +
		`"hasUnknownModelCost":` + unknownJSON + `}`
}

func TestClaudeKeepsLastCostStateAsSessionTotal(t *testing.T) {
	t.Parallel()
	content := testjsonl.JoinJSONL(
		`{"type":"cost-state","sessionId":"cost-sess","totalCostUSD":0,"modelUsage":{},"hasUnknownModelCost":false}`,
		testjsonl.ClaudeUserJSON("hello", "2026-10-01T10:00:00Z"),
		testjsonl.ClaudeAssistantJSON("hi", "2026-10-01T10:00:01Z"),
		claudeCostStateLine("0.25", "0.249", 5000, false),
		claudeCostStateLine("0.5787550000000001", "0.577755", 8616, true),
	)
	sess, _ := runClaudeParserTest(t, "cost-sess.jsonl", content)

	total := sess.SessionTotal
	require.NotNil(t, total, "the last cost-state record is the session total")
	assert.Equal(t, ClaudeCostStateSource, total.Source)
	assert.Equal(t, parser.SubagentScopeIncluded, total.SubagentScope)
	assert.True(t, total.Incomplete, "hasUnknownModelCost is kept")
	require.NotNil(t, total.Cost)
	assert.Equal(t, money.Money{Microdollars: 578_755}, *total.Cost)
	require.Len(t, total.Models, 2)
	haiku, opus := total.Models[0], total.Models[1]
	assert.Equal(t, "claude-haiku-5-5", haiku.Model)
	assert.Equal(t, parser.ParsedSessionTotalModel{
		Model: "claude-opus-5-5", InputTokens: 1243, OutputTokens: 8616,
		ReasoningTokens: 400, CacheCreationInputTokens: 59688,
		CacheReadInputTokens: 510115, WebSearchRequests: 1,
		Cost: &money.Money{Microdollars: 577_755},
	}, opus)
}

func TestClaudeIgnoresEmptyCostState(t *testing.T) {
	t.Parallel()
	content := testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("hello", "2026-10-01T10:00:00Z"),
		testjsonl.ClaudeAssistantJSON("hi", "2026-10-01T10:00:01Z"),
		`{"type":"cost-state","sessionId":"cost-sess","totalCostUSD":0,"modelUsage":{},"hasUnknownModelCost":false}`,
	)
	sess, _ := runClaudeParserTest(t, "cost-sess.jsonl", content)
	assert.Nil(t, sess.SessionTotal, "a session that made no call has no total")
}

func TestClaudeIncrementalReportsLastCostState(t *testing.T) {
	t.Parallel()
	const empty = `{"type":"cost-state","sessionId":"cost-sess","totalCostUSD":0,"modelUsage":{},"hasUnknownModelCost":false}`
	head := testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("hello", "2026-10-01T10:00:00Z"),
		testjsonl.ClaudeAssistantJSON("hi", "2026-10-01T10:00:01Z"),
	)
	for _, tt := range []struct {
		name     string
		appended []string
		want     *money.Money
	}{
		{"empty record", []string{empty}, nil},
		{"last of several records", []string{
			claudeCostStateLine("0.25", "0.249", 5000, false), claudeCostStateLine("0.5", "0.499", 6000, false),
		}, &money.Money{Microdollars: 500_000}},
		{"empty record after a total", []string{claudeCostStateLine("0.25", "0.249", 5000, false), empty}, &money.Money{Microdollars: 250_000}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			path := testkit.CreateFile(t, "cost-sess.jsonl", head+testjsonl.JoinJSONL(tt.appended...))
			_, _, _, _, total, err := claudeParseSessionFrom(t.Context(), path, int64(len(head)), claudeIncrementalScan{startOrdinal: 2})
			require.NoError(t, err)
			if tt.want == nil {
				assert.Nil(t, total)
				return
			}
			require.NotNil(t, total)
			assert.Equal(t, tt.want, total.Cost)
		})
	}
}

func TestClaudeKeepsTotalBeforeTrailingEmptyCostState(t *testing.T) {
	t.Parallel()
	content := testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("hello", "2026-10-01T10:00:00Z"),
		testjsonl.ClaudeAssistantJSON("hi", "2026-10-01T10:00:01Z"),
		claudeCostStateLine("0.25", "0.249", 5000, false),
		`{"type":"cost-state","sessionId":"cost-sess","totalCostUSD":0,"modelUsage":{},"hasUnknownModelCost":false}`,
	)
	sess, _ := runClaudeParserTest(t, "cost-sess.jsonl", content)
	require.NotNil(t, sess.SessionTotal, "an empty snapshot does not erase the total")
	require.NotNil(t, sess.SessionTotal.Cost)
	assert.Equal(t, money.Money{Microdollars: 250_000}, *sess.SessionTotal.Cost)
}

// A fork of a transcript can be its only stored session, as when the main
// session is in Trash. The recorded total still belongs to the main session.
func TestClaudeAppendedCostStateStaysWithMainSession(t *testing.T) {
	t.Parallel()
	head := testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("hello", "2026-10-01T10:00:00Z"),
		testjsonl.ClaudeAssistantJSON("hi", "2026-10-01T10:00:01Z"),
	)
	content := head + claudeCostStateLine("0.25", "0.249", 5000, false) + "\n"
	root := t.TempDir()
	path := filepath.Join(root, "project", "cost-sess.jsonl")
	testkit.WriteSourceFile(t, path, content)
	provider, ok := newTestProvider(parser.AgentClaude, parser.ProviderConfig{Roots: []string{root}, Machine: "local"})
	require.True(t, ok)
	source, found, err := provider.FindSource(t.Context(), parser.FindSourceRequest{RawSessionID: "cost-sess"})
	require.NoError(t, err)
	require.True(t, found)
	for sessionID, want := range map[string]bool{"cost-sess": true, "host~cost-sess": true, "cost-sess-a2": false} {
		outcome, status, err := provider.ParseIncremental(t.Context(), parser.IncrementalRequest{
			Source: source, Fingerprint: parser.SourceFingerprint{Key: path, Size: int64(len(content))},
			SessionID: sessionID, Offset: int64(len(head)), StartOrdinal: 2,
		})
		require.NoError(t, err)
		require.Equal(t, parser.IncrementalApplied, status)
		assert.Equal(t, want, outcome.SessionTotal != nil, sessionID)
	}
}
