package analyticsdb

import (
	"encoding/json/jsontext"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/money"
)

func warmUsageCacheForBench(b *testing.B, d *Analytics, from, to string) {
	b.Helper()
	_, err := d.GetDailyUsage(b.Context(), usagedb.UsageFilter{From: from, To: to, Timezone: "UTC", SkipSessionCounts: true})
	require.NoError(b, err)
	require.NoError(b, d.StartUsageCacheBackfill(b.Context()))
	require.NoError(b, d.WaitUsageCacheBackfill(b.Context()))
	d.StopUsageCacheBackfill()
}

func usageCandidateFixture(t *testing.T) *Analytics {
	t.Helper()

	database := testDB(t)
	seedSession := func(
		id, project, started string, userMessages int, name string,
	) {
		t.Helper()
		coretest.InsertSession(t, database.DB, id, project, func(session *db.Session) {
			session.Machine = "machine-a"
			session.Agent = "claude"
			session.GitBranch = "main"
			session.StartedAt = &started
			session.UserMessageCount = userMessages
			session.SessionName = &name
		})
		_, err := database.Writer().Exec(t.Context(),
			`UPDATE sessions SET created_at = '2026-08-01T00:00:00.000Z' WHERE id = ?`, id)
		require.NoError(t, err)
	}
	tokenMessage := func(id, timestamp, model string) db.Message {
		return db.Message{
			SessionID: id, Ordinal: 0, Role: "assistant", Timestamp: timestamp,
			Model: model, TokenUsage: jsontext.Value(`{"input_tokens":1}`),
			Content: "answer", ContentLength: 6,
		}
	}

	seedSession("inside-message", "keep", "2026-08-01T00:00:00Z", 2, "Inside")
	coretest.InsertMessages(t, database.DB,
		tokenMessage("inside-message", "2026-08-10T10:00:00Z", "model-x"))
	seedSession("blank-message", "keep", "2026-08-10T09:00:00Z", 2, "Blank")
	coretest.InsertMessages(t, database.DB, tokenMessage("blank-message", "", "model-x"))
	seedSession("event", "keep", "2026-08-01T00:00:00Z", 2, "Event")
	require.NoError(t, database.ReplaceSessionUsageEvents(t.Context(), "event", []db.UsageEvent{{
		Source: "session", Model: "model-x", InputTokens: 1, OutputTokens: 2,
		OccurredAt: "2026-08-10T12:00:00Z", DedupKey: "e1",
	}}))
	seedSession("filtered-competitor", "drop", "2026-08-01T00:00:00Z", 2, "Drop")
	coretest.InsertMessages(t, database.DB,
		tokenMessage("filtered-competitor", "2026-08-10T11:00:00Z", "other-model"))
	seedSession("model-filtered", "keep", "2026-08-01T00:00:00Z", 2, "Model")
	coretest.InsertMessages(t, database.DB,
		tokenMessage("model-filtered", "2026-08-10T11:30:00Z", "other-model"))
	seedSession("outside", "keep", "2026-08-01T00:00:00Z", 2, "Outside")
	coretest.InsertMessages(t, database.DB,
		tokenMessage("outside", "2026-08-20T10:00:00Z", "model-x"))
	seedSession("relaxed", "keep", "2026-08-01T00:00:00Z", 2, "Relaxed")
	coretest.InsertMessages(t, database.DB, db.Message{
		SessionID: "relaxed", Ordinal: 0, Role: "assistant",
		Timestamp: "2026-08-10T13:00:00Z", Content: "answer", ContentLength: 6,
	})
	seedSession("user-only", "keep", "2026-08-10T08:00:00Z", 1, "User")
	coretest.InsertMessages(t, database.DB, db.Message{
		SessionID: "user-only", Ordinal: 0, Role: "user",
		Timestamp: "2026-08-10T08:00:00Z", Content: "question", ContentLength: 8,
	})
	seedSession("all-empty", "keep", "2026-08-10T07:00:00Z", 0, "Empty")
	seedSession("deleted", "keep", "2026-08-10T06:00:00Z", 2, "Deleted")
	coretest.InsertMessages(t, database.DB,
		tokenMessage("deleted", "2026-08-10T06:00:00Z", "model-x"))
	_, err := database.Writer().Exec(t.Context(),
		`UPDATE sessions SET deleted_at = '2026-08-10T14:00:00Z' WHERE id = 'deleted'`)
	require.NoError(t, err)

	require.NoError(t, database.InsertCursorUsageEvents(t.Context(), []db.CursorUsageEvent{{
		OccurredAt: "2026-08-10T15:00:00Z", Model: "cursor-model", DedupKey: "cursor-1",
	}}))
	return database
}

// webSearchUsageDBForAgent seeds one agent session whose two assistant messages
// bill identical tokens, one of them alongside the given number of
// web searches.
// Pricing is $1/MTok in and $2/MTok out, so each message's token cost is
// exactly $0.30 (100_000 in, 100_000 out).
func webSearchUsageDB(t *testing.T, model string, searches int) *Analytics {
	t.Helper()
	return webSearchUsageDBForAgent(t, model, searches, "claude")
}

func webSearchUsageDBForAgent(
	t *testing.T, model string, searches int, agent string,
) *Analytics {
	t.Helper()
	d := testDB(t)
	require.NoError(t, d.UpsertModelPricing([]db.ModelPricing{{
		ModelPattern:         "claude-websearch-test",
		InputPerMTok:         money.MustParseDollars("1.0"),
		OutputPerMTok:        money.MustParseDollars("2.0"),
		CacheCreationPerMTok: money.MustParseDollars("0"),
		CacheReadPerMTok:     money.MustParseDollars("0"),
	}}), "UpsertModelPricing")

	coretest.InsertSession(t, d.DB, "sess-ws", "proj1", func(s *db.Session) {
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
	coretest.InsertMessages(t, d.DB,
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
