package analyticsdb

import (
	"context"
	"encoding/json/jsontext"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/db/usagedb"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

const chunkedAnalyticsFixtureSessionCount = db.MaxSQLVars + 1

var (
	chunkedAnalyticsOnce sync.Once
	chunkedAnalyticsPath string
)

func openChunkedAnalyticsFixtureDB(t *testing.T) *Analytics {
	t.Helper()

	chunkedAnalyticsOnce.Do(func() {
		chunkedAnalyticsPath = buildChunkedAnalyticsFixtureTemplate(t)
	})

	dst := filepath.Join(t.TempDir(), "test.db")
	for _, suffix := range []string{"", "-wal", "-shm"} {
		require.NoError(t,
			coretest.CopyTemplateDBFile(
				chunkedAnalyticsPath+suffix, dst+suffix, suffix == "",
			),
			"copy chunked analytics fixture %q", suffix)
	}
	d, err := db.OpenPreparedTestDB(dst)
	require.NoError(t, err, "open chunked analytics fixture")
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	return New(usagedb.New(d))
}

func buildChunkedAnalyticsFixtureTemplate(t *testing.T) string {
	t.Helper()

	dir := filepath.Join(coretest.FixtureDir, "chunked-analytics")
	require.NoError(t, os.MkdirAll(dir, 0o700), "create chunked analytics fixture dir")
	path := filepath.Join(dir, "test.db")
	require.NoError(t, coretest.CopyTemplate(t, path),
		"copy base db template for chunked analytics fixture")

	d, err := db.OpenPreparedTestDB(path)
	require.NoError(t, err, "open chunked analytics template")
	seedChunkedAnalyticsFixture(t, New(usagedb.New(d)))
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	require.NoError(t, d.CheckpointWALTruncate(ctx),
		"checkpoint chunked analytics template")
	require.NoError(t, d.Close(), "close chunked analytics template")
	return path
}

func seedChunkedAnalyticsFixture(t *testing.T, d *Analytics) {
	t.Helper()

	const startedAt = "2024-06-01T09:00:00Z"
	const endedAt = "2024-06-01T09:01:00Z"
	writes := make([]db.SessionBatchWrite, 0, chunkedAnalyticsFixtureSessionCount)
	for i := range chunkedAnalyticsFixtureSessionCount {
		id := "chunk-" + coretest.Itoa(i)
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
	result, err := d.WriteSessionBatchAtomic(t.Context(), writes)
	require.NoError(t, err, "WriteSessionBatchAtomic chunked fixture")
	require.Equal(t, chunkedAnalyticsFixtureSessionCount,
		result.WrittenSessions, "WrittenSessions")
	require.Equal(t, 2*chunkedAnalyticsFixtureSessionCount,
		result.WrittenMessages, "WrittenMessages")
}
