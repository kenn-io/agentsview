package coretest

import (
	"encoding/json/jsontext"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/money"
)

// webSearchUsageDBForAgent seeds one agent session whose two assistant messages
// bill identical tokens, one of them alongside the given number of
// web searches.
// Pricing is $1/MTok in and $2/MTok out, so each message's token cost is
// exactly $0.30 (100_000 in, 100_000 out).
func WebSearchUsageDB(t *testing.T, model string, searches int) *db.DB {
	t.Helper()
	return WebSearchUsageDBForAgent(t, model, searches, "claude")
}

func WebSearchUsageDBForAgent(
	t *testing.T, model string, searches int, agent string,
) *db.DB {
	t.Helper()
	d := Open(t)
	require.NoError(t, d.UpsertModelPricing([]db.ModelPricing{{
		ModelPattern:         "claude-websearch-test",
		InputPerMTok:         money.MustParseDollars("1.0"),
		OutputPerMTok:        money.MustParseDollars("2.0"),
		CacheCreationPerMTok: money.MustParseDollars("0"),
		CacheReadPerMTok:     money.MustParseDollars("0"),
	}}), "UpsertModelPricing")

	InsertSession(t, d, "sess-ws", "proj1", func(s *db.Session) {
		s.Agent = agent
		s.StartedAt = new("2026-07-30T10:00:00Z")
	})
	providerID := ""
	if agent == "posit-assistant" {
		providerID = "positai"
	}
	usage := func(webSearchRequests int) jsontext.Value {
		blob := `{"input_tokens":100000,"output_tokens":100000,` +
			`"cache_creation_input_tokens":0,` +
			`"cache_read_input_tokens":0,"server_tool_use":` +
			`{"web_search_requests":` +
			strconv.Itoa(webSearchRequests) +
			`,"web_fetch_requests":0}}`
		return jsontext.Value(blob)
	}
	InsertMessages(t, d,
		db.Message{
			SessionID: "sess-ws", Ordinal: 0,
			Role:            "assistant",
			Timestamp:       "2026-07-30T10:01:00Z",
			Model:           model,
			ProviderID:      providerID,
			TokenUsage:      usage(searches),
			OutputTokens:    100000,
			HasOutputTokens: true,
			ClaudeMessageID: "msg_ws_1",
			ClaudeRequestID: "req_ws_1",
		},
		db.Message{
			SessionID: "sess-ws", Ordinal: 1,
			Role:            "assistant",
			Timestamp:       "2026-07-30T10:02:00Z",
			Model:           model,
			ProviderID:      providerID,
			TokenUsage:      usage(0),
			OutputTokens:    100000,
			HasOutputTokens: true,
			ClaudeMessageID: "msg_ws_2",
			ClaudeRequestID: "req_ws_2",
		},
	)
	return d
}
