package usagedb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

// A bounded report finds a usage event by its time even when the stored text
// does not sort by time: an offset timestamp lands on its UTC day, and text
// that does not parse lands on the day its date prefix names.
func TestBoundedUsageFindsOffsetAndUnparsedEventTimes(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(ctx, db.Session{
		ID: "usage-times", Project: "sample", Machine: "local", Agent: "hermes",
		StartedAt: new("2026-07-01T00:00:00Z"),
	}))
	require.NoError(t, d.ReplaceSessionUsageEvents(ctx, "usage-times", []db.UsageEvent{
		{
			Source: "session", Model: "gpt-5.4", InputTokens: 100,
			OccurredAt: "2026-08-10T23:30:00-05:00", DedupKey: "offset",
		},
		{
			Source: "session", Model: "gpt-5.4", InputTokens: 7,
			OccurredAt: "2026-08-12 09:00:00", DedupKey: "unparsed",
		},
	}))

	for day, want := range map[string]int{
		"2026-08-10": 0, "2026-08-11": 100, "2026-08-12": 7,
	} {
		filter := UsageFilter{From: day, To: day, Timezone: "UTC"}
		got, err := d.GetDailyUsage(ctx, filter)
		require.NoError(t, err, day)
		assert.Equal(t, want, got.Totals.InputTokens, "daily usage on %s", day)
		legacy, err := d.GetDailyUsageLegacy(ctx, filter)
		require.NoError(t, err, day)
		assert.Equal(t, want, legacy.Totals.InputTokens, "legacy daily usage on %s", day)
	}
}
