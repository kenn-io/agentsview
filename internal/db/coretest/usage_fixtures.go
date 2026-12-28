package coretest

import (
	"context"
	"encoding/json/jsontext"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/money"
)

// usageWriter is the part of usagedb.Usage that the usage fixtures need.
type usageWriter interface {
	InsertCursorUsageEvents(context.Context, []db.CursorUsageEvent) error
	ReplaceSessionUsageEvents(context.Context, string, []db.UsageEvent) error
	UpsertModelPricing([]db.ModelPricing) error
}

func SeedUsageCandidates(t *testing.T, database *db.DB, usage usageWriter) {
	t.Helper()
	seedSession := func(
		id, project, started string, userMessages int, name string,
	) {
		t.Helper()
		InsertSession(t, database, id, project, func(session *db.Session) {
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
	InsertMessages(t, database,
		tokenMessage("inside-message", "2026-08-10T10:00:00Z", "model-x"))
	seedSession("blank-message", "keep", "2026-08-10T09:00:00Z", 2, "Blank")
	InsertMessages(t, database, tokenMessage("blank-message", "", "model-x"))
	seedSession("event", "keep", "2026-08-01T00:00:00Z", 2, "Event")
	require.NoError(t, usage.ReplaceSessionUsageEvents(t.Context(), "event", []db.UsageEvent{{
		Source: "session", Model: "model-x", InputTokens: 1, OutputTokens: 2,
		OccurredAt: "2026-08-10T12:00:00Z", DedupKey: "e1",
	}}))
	seedSession("filtered-competitor", "drop", "2026-08-01T00:00:00Z", 2, "Drop")
	InsertMessages(t, database,
		tokenMessage("filtered-competitor", "2026-08-10T11:00:00Z", "other-model"))
	seedSession("model-filtered", "keep", "2026-08-01T00:00:00Z", 2, "Model")
	InsertMessages(t, database,
		tokenMessage("model-filtered", "2026-08-10T11:30:00Z", "other-model"))
	seedSession("outside", "keep", "2026-08-01T00:00:00Z", 2, "Outside")
	InsertMessages(t, database,
		tokenMessage("outside", "2026-08-20T10:00:00Z", "model-x"))
	seedSession("relaxed", "keep", "2026-08-01T00:00:00Z", 2, "Relaxed")
	InsertMessages(t, database, db.Message{
		SessionID: "relaxed", Ordinal: 0, Role: "assistant",
		Timestamp: "2026-08-10T13:00:00Z", Content: "answer", ContentLength: 6,
	})
	seedSession("user-only", "keep", "2026-08-10T08:00:00Z", 1, "User")
	InsertMessages(t, database, db.Message{
		SessionID: "user-only", Ordinal: 0, Role: "user",
		Timestamp: "2026-08-10T08:00:00Z", Content: "question", ContentLength: 8,
	})
	seedSession("all-empty", "keep", "2026-08-10T07:00:00Z", 0, "Empty")
	seedSession("deleted", "keep", "2026-08-10T06:00:00Z", 2, "Deleted")
	InsertMessages(t, database,
		tokenMessage("deleted", "2026-08-10T06:00:00Z", "model-x"))
	_, err := database.Writer().Exec(t.Context(),
		`UPDATE sessions SET deleted_at = '2026-08-10T14:00:00Z' WHERE id = 'deleted'`)
	require.NoError(t, err)

	require.NoError(t, usage.InsertCursorUsageEvents(t.Context(), []db.CursorUsageEvent{{
		OccurredAt: "2026-08-10T15:00:00Z", Model: "cursor-model", DedupKey: "cursor-1",
	}}))
}

func SeedWebSearchUsage(
	t *testing.T, d *db.DB, usage usageWriter, model string, searches int, agent string,
) {
	t.Helper()
	require.NoError(t, usage.UpsertModelPricing([]db.ModelPricing{{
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
	tokens := func(webSearchRequests int) jsontext.Value {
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
			TokenUsage:      tokens(searches),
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
			TokenUsage:      tokens(0),
			OutputTokens:    100000,
			HasOutputTokens: true,
			ClaudeMessageID: "msg_ws_2",
			ClaudeRequestID: "req_ws_2",
		},
	)
}

// BackfillUsageCache runs one background fill of the usage cache to its end.
func BackfillUsageCache(b *testing.B, usage interface {
	StartUsageCacheBackfill(context.Context) error
	WaitUsageCacheBackfill(context.Context) error
	StopUsageCacheBackfill()
},
) {
	b.Helper()
	require.NoError(b, usage.StartUsageCacheBackfill(b.Context()))
	require.NoError(b, usage.WaitUsageCacheBackfill(b.Context()))
	usage.StopUsageCacheBackfill()
}
