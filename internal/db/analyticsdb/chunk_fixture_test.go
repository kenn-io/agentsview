package analyticsdb

import (
	"encoding/json/jsontext"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

const chunkedAnalyticsFixtureSessionCount = db.MaxSQLVars + 1

var chunkedAnalyticsFixture = coretest.Fixture{Name: "chunked-analytics", Seed: seedChunkedAnalyticsFixture}

func seedChunkedAnalyticsFixture(tb testing.TB, d *db.DB) {
	tb.Helper()

	const startedAt = "2024-06-01T09:00:00Z"
	const endedAt = "2024-06-01T09:01:00Z"
	writes := make([]db.SessionBatchWrite, 0, chunkedAnalyticsFixtureSessionCount)
	for i := range chunkedAnalyticsFixtureSessionCount {
		id := "chunk-" + strconv.Itoa(i)
		writes = append(writes, db.SessionBatchWrite{
			Session: db.Session{
				ID:               id,
				Project:          "proj",
				Machine:          coretest.DefaultMachine,
				Agent:            "claude",
				MessageCount:     2,
				UserMessageCount: 1,
				StartedAt:        coretest.Ptr(startedAt),
				EndedAt:          coretest.Ptr(endedAt),
				FirstMessage:     coretest.Ptr("q"),
			},
			Messages: []db.Message{
				{
					SessionID: id, Ordinal: 0, Role: "user",
					Content: "q", ContentLength: 1,
					Timestamp: startedAt,
				},
				{
					SessionID: id, Ordinal: 1,
					Role:          "assistant",
					Content:       "a",
					ContentLength: 1,
					Timestamp:     "2024-06-01T09:00:10Z",
					Model:         "claude-sonnet-4-20250514",
					TokenUsage: jsontext.Value(
						`{"input_tokens":100,"output_tokens":10}`,
					),
				},
			},
		})
	}
	result, err := d.WriteSessionBatchAtomic(tb.Context(), writes)
	require.NoError(tb, err, "WriteSessionBatchAtomic chunked fixture")
	require.Equal(tb, chunkedAnalyticsFixtureSessionCount,
		result.WrittenSessions, "WrittenSessions")
	require.Equal(tb, 2*chunkedAnalyticsFixtureSessionCount,
		result.WrittenMessages, "WrittenMessages")
}
