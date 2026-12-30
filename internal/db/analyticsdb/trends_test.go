package analyticsdb

import (
	"context"
	"strings"
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/testutil"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseTrendTerms(t *testing.T) {
	t.Parallel()
	got, err := ParseTrendTerms([]string{
		" load bearing | load-bearing ",
		"seam",
		"seam | Seam | seams",
		"slic",
	})
	require.NoError(t, err, "ParseTrendTerms")
	assert.Equal(t, "load bearing", got[0].Term, "term label")
	assert.Equal(t, []string{"load bearing", "load-bearing"}, got[0].Variants, "variants")
	assert.Equal(t, []string{"seam", "seams"}, got[1].Matchers, "matchers")
	assert.Equal(t, "seam", got[2].Term, "deduped term label")
	assert.Equal(t, []string{"seam", "seams"}, got[2].Variants, "deduped variants")
	assert.Equal(t, []string{"slic", "slics", "slice", "slices", "sliced", "slicing"},
		got[3].Matchers, "stem matchers")
}

func TestParseTrendTermsValidation(t *testing.T) {
	t.Run("empty input", func(t *testing.T) {
		_, err := ParseTrendTerms(nil)
		require.Error(t, err)
	})

	t.Run("empty rows dropped before limit", func(t *testing.T) {
		got, err := ParseTrendTerms([]string{"", "  ", "seam"})
		require.NoError(t, err, "ParseTrendTerms")
		require.Len(t, got, 1, "terms")
		assert.Equal(t, "seam", got[0].Term)
	})

	t.Run("more than 12 terms", func(t *testing.T) {
		values := make([]string, MaxTrendTerms+1)
		for i := range values {
			values[i] = "term"
		}
		_, err := ParseTrendTerms(values)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "at most 12", "want max terms")
	})

	t.Run("more than 8 variants after dedupe", func(t *testing.T) {
		_, err := ParseTrendTerms([]string{"a|b|c|d|e|f|g|h|i"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "at most 8", "want max variants")
	})

	t.Run("variant limit after dedupe", func(t *testing.T) {
		got, err := ParseTrendTerms([]string{"a|A|b|c|d|e|f|g|h"})
		require.NoError(t, err, "ParseTrendTerms")
		assert.Len(t, got[0].Variants, MaxTrendTermVariants, "variant count")
	})
}

func TestCountTrendOccurrences(t *testing.T) {
	term := TrendTermInput{
		Term:     "seam",
		Variants: []string{"seam"},
		Matchers: []string{"seam", "seams"},
	}
	cases := []struct {
		name string
		text string
		want int
	}{
		{"case insensitive", "Seam seam SEAMS", 3},
		{"word boundary", "seamless seam seams", 2},
		{"overlap plural", "seams", 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, CountTrendOccurrences(tc.text, term))
		})
	}
}

func TestCountTrendOccurrencesUnicodeBoundaries(t *testing.T) {
	for _, tc := range []struct {
		term, text string
		want       int
	}{
		{"привет", "Привет! приветствие напривет", 1},
		{"zur", "zur zurück", 1},
		{"café", "café cafés cafésine", 2},
		{"api", "٣api api４ api", 1},
		{"中文", "学习中文写作", 1},
		{"かな", "ひらかなです", 1},
		{"ไทย", "ภาษาไทยดี", 1},
		{"API", "API를 スーパーAPI API〆切", 3},
		{"API", "1️⃣API", 1},
		{"API", "て\u3099API ﾃﾞAPI ✔️API", 3},
		{"zur", "zur\u0308 zuru\u0308ck", 0},
		{"u\u0308ber", "u\u0308berall", 0},
		{"猫API", "猫APIv2", 0},
		{"API猫", "v2API猫", 0},
		{"épic", "épice épices", 0},
		{"ꦲ", "ꦲꦏ", 1},
		{"ᦀ", "ᦀᦁ", 1},
		{"ꆈ", "ꆈꌠ", 1},
		{"ᨠ", "ᨠᨡ", 1},
	} {
		t.Run(tc.term, func(t *testing.T) {
			terms, err := ParseTrendTerms([]string{tc.term})
			require.NoError(t, err)
			assert.Equal(t, tc.want, CountTrendOccurrences(tc.text, terms[0]))
		})
	}
}

func TestCountTrendOccurrencesSilentEStem(t *testing.T) {
	t.Parallel()
	terms, err := ParseTrendTerms([]string{"slic"})
	require.NoError(t, err, "ParseTrendTerms")
	got := CountTrendOccurrences(
		"slice slices sliced slicing slicer sliced-up",
		terms[0],
	)
	assert.Equal(t, 5, got)
}

func TestCountTrendOccurrencesPhrases(t *testing.T) {
	t.Parallel()
	term := TrendTermInput{
		Term:     "load bearing",
		Variants: []string{"load bearing", "load-bearing"},
		Matchers: []string{"load bearing", "load-bearing"},
	}
	got := CountTrendOccurrences("Load bearing and load-bearing", term)
	assert.Equal(t, 2, got)
}

func TestTrendBucketDate(t *testing.T) {
	t.Parallel()
	// America/Asuncion skipped local midnight on 2023-10-01 for DST.
	asuncion, err := time.LoadLocation("America/Asuncion")
	require.NoError(t, err)
	cases := []struct {
		gran string
		ts   string
		loc  *time.Location
		want string
	}{
		{"day", "2024-06-05T12:00:00Z", time.UTC, "2024-06-05"},
		{"week", "2024-06-05T12:00:00Z", time.UTC, "2024-06-03"},
		{"month", "2024-06-05T12:00:00Z", time.UTC, "2024-06-01"},
		{"month", "2023-10-15T12:00:00Z", asuncion, "2023-10-01"},
		{"week", "2023-10-03T12:00:00Z", asuncion, "2023-10-02"},
	}
	for _, tc := range cases {
		parsed, err := time.Parse(time.RFC3339, tc.ts)
		require.NoError(t, err)
		assert.Equal(t, tc.want, TrendBucketDate(parsed, tc.loc, tc.gran),
			"%s %s in %s", tc.gran, tc.ts, tc.loc)
	}
}

func TestGetTrendsTermsSQLiteCountsMonthWithDSTMidnightGap(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ts := "2023-10-15T12:00:00Z"
	coretest.InsertSession(t, d.DB, "s1", "proj-a", func(s *db.Session) {
		s.StartedAt = &ts
		s.CreatedAt = ts
		s.MessageCount = 1
		s.UserMessageCount = 1
	})
	coretest.InsertMessages(t, d.DB, db.Message{
		SessionID: "s1", Ordinal: 0, Role: "user", Content: "seam",
		Timestamp: ts, ContentLength: 4,
	})
	terms, err := ParseTrendTerms([]string{"seam"})
	require.NoError(t, err)
	got, err := d.GetTrendsTerms(t.Context(), db.AnalyticsFilter{
		From: "2023-10-01", To: "2023-10-31", Timezone: "America/Asuncion",
	}, terms, "month")
	require.NoError(t, err)
	assert.Equal(t, 1, got.MessageCount)
	require.Len(t, got.Series, 1)
	assert.Equal(t, []TrendPoint{{Date: "2023-10-01", Count: 1}}, got.Series[0].Points)
}

func TestGetTrendsTermsSQLite(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	start := "2024-06-01T09:00:00Z"
	coretest.InsertSession(t, d.DB, "s1", "proj-a", func(s *db.Session) {
		s.StartedAt = &start
		s.CreatedAt = start
		s.MessageCount = 3
		s.UserMessageCount = 2
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{SessionID: "s1", Ordinal: 0, Role: "user", Content: "load bearing seam", Timestamp: "2024-06-01T09:00:00Z", ContentLength: 17},
		db.Message{SessionID: "s1", Ordinal: 1, Role: "assistant", Content: "load-bearing seams seam", Timestamp: "2024-06-08T09:00:00Z", ContentLength: 23},
		db.Message{SessionID: "s1", Ordinal: 2, Role: "user", Content: "seam system", Timestamp: "2024-06-08T09:00:00Z", ContentLength: 11, IsSystem: true},
	)
	terms, err := ParseTrendTerms([]string{"load bearing | load-bearing", "seam"})
	require.NoError(t, err)
	got, err := d.GetTrendsTerms(ctx, db.AnalyticsFilter{
		From: "2024-06-01", To: "2024-06-09", Timezone: "UTC",
	}, terms, "week")
	require.NoError(t, err, "GetTrendsTerms")
	assert.Equal(t, []string{"2024-05-27", "2024-06-03"},
		trendBucketDates(got.Buckets), "bucket dates")
	assert.Equal(t, []int{1, 1}, trendBucketMessageCounts(got.Buckets),
		"bucket message counts")
	assert.Equal(t, 2, got.MessageCount, "message count")
	byTerm := trendSeriesByTerm(got.Series)
	assert.Equal(t, 2, byTerm["load bearing"].Total, "load bearing total")
	assert.Equal(t, 3, byTerm["seam"].Total, "seam total")
	assert.Equal(t, []int{1, 1}, trendPointCounts(byTerm["load bearing"].Points),
		"load bearing points")
	assert.Equal(t, []int{1, 2}, trendPointCounts(byTerm["seam"].Points),
		"seam points")
}

func TestTrendWorkersCancellationReturnsError(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	terms, err := ParseTrendTerms([]string{"seam"})
	require.NoError(t, err)
	workers := NewTrendWorkers(ctx, "2024-06-01", "2024-06-01", "day", terms)
	workers.Add("seam", time.Date(2024, 6, 1, 9, 0, 0, 0, time.UTC))
	cancel()
	_, err = workers.Finish()
	assert.ErrorIs(t, err, context.Canceled)
}

func TestTrendWorkersStopCountingAfterCancellation(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	terms, err := ParseTrendTerms([]string{"seam"})
	require.NoError(t, err)
	workers := NewTrendWorkers(ctx, "2024-06-01", "2024-06-01", "day", terms)
	// Twelve full 64-message batches: each flush races the canceled context,
	// so some batches almost surely reach the workers, which must skip them.
	for range 12 * 64 {
		workers.Add("seam", time.Date(2024, 6, 1, 9, 0, 0, 0, time.UTC))
	}
	_, err = workers.Finish()
	require.ErrorIs(t, err, context.Canceled)
	processed := 0
	for _, worker := range workers.workers {
		processed += worker.messageCounts[0]
	}
	assert.Zero(t, processed, "canceled work must not consume CPU counting messages")
}

func TestGetTrendsTermsSQLiteAcrossWorkerBatches(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	start := "2024-06-01T09:00:00Z"
	coretest.InsertSession(t, d.DB, "s1", "proj-a", func(s *db.Session) {
		s.StartedAt = &start
		s.CreatedAt = start
		s.MessageCount = 257
		s.UserMessageCount = 257
	})
	messages := make([]db.Message, 257)
	for i := range messages {
		messages[i] = db.Message{SessionID: "s1", Ordinal: i, Role: "user", Content: "seam seam", Timestamp: start, ContentLength: 9}
	}
	coretest.InsertMessages(t, d.DB, messages...)
	terms, err := ParseTrendTerms([]string{"seam"})
	require.NoError(t, err)
	got, err := d.GetTrendsTerms(t.Context(), db.AnalyticsFilter{From: "2024-06-01", To: "2024-06-01", Timezone: "UTC"}, terms, "day")
	require.NoError(t, err)
	assert.Equal(t, 257, got.MessageCount)
	assert.Equal(t, 514, got.Series[0].Total)
}

func TestGetTrendsTermsSQLiteProjectFilter(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	start := "2024-06-01T09:00:00Z"
	coretest.InsertSession(t, d.DB, "s1", "proj-a", func(s *db.Session) {
		s.StartedAt = &start
		s.CreatedAt = start
		s.MessageCount = 1
		s.UserMessageCount = 1
	})
	coretest.InsertSession(t, d.DB, "s2", "proj-b", func(s *db.Session) {
		s.StartedAt = &start
		s.CreatedAt = start
		s.MessageCount = 1
		s.UserMessageCount = 1
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{SessionID: "s1", Ordinal: 0, Role: "user", Content: "seam", Timestamp: start, ContentLength: 4},
		db.Message{SessionID: "s2", Ordinal: 0, Role: "user", Content: "seam", Timestamp: start, ContentLength: 4},
	)
	terms, err := ParseTrendTerms([]string{"seam"})
	require.NoError(t, err)
	got, err := d.GetTrendsTerms(ctx, db.AnalyticsFilter{
		From: "2024-06-01", To: "2024-06-01", Timezone: "UTC", Project: "proj-a",
	}, terms, "day")
	require.NoError(t, err, "GetTrendsTerms")
	assert.Equal(t, 1, trendSeriesByTerm(got.Series)["seam"].Total,
		"project-filtered total")
}

func TestGetTrendsTermsSQLiteModelFilter(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	start := "2024-06-01T09:00:00Z"
	coretest.InsertSession(t, d.DB, "s1", "proj-a", func(s *db.Session) {
		s.StartedAt = &start
		s.CreatedAt = start
		s.MessageCount = 1
		s.UserMessageCount = 1
	})
	coretest.InsertSession(t, d.DB, "s2", "proj-a", func(s *db.Session) {
		s.StartedAt = &start
		s.CreatedAt = start
		s.MessageCount = 1
		s.UserMessageCount = 1
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "s1", Ordinal: 0, Role: "user",
			Content: "seam", Timestamp: start, ContentLength: 4,
			Model: "gpt-4o",
		},
		db.Message{
			SessionID: "s2", Ordinal: 0, Role: "user",
			Content: "seam", Timestamp: start, ContentLength: 4,
			Model: "claude-3-5-sonnet",
		},
	)
	terms, err := ParseTrendTerms([]string{"seam"})
	require.NoError(t, err)
	got, err := d.GetTrendsTerms(ctx, db.AnalyticsFilter{
		From: "2024-06-01", To: "2024-06-01", Timezone: "UTC",
		Model: "gpt-4o",
	}, terms, "day")
	require.NoError(t, err, "GetTrendsTerms")
	assert.Equal(t, 1, got.MessageCount, "message count")
	assert.Equal(t, 1, trendSeriesByTerm(got.Series)["seam"].Total,
		"model-filtered total")
}

func TestGetTrendsTermsSQLiteModelFilterStaysOnMatchingMessages(
	t *testing.T,
) {
	d := testDB(t)
	ctx := t.Context()
	start := "2024-06-01T09:00:00Z"
	coretest.InsertSession(t, d.DB, "s1", "proj-a", func(s *db.Session) {
		s.StartedAt = &start
		s.CreatedAt = start
		s.MessageCount = 3
		s.UserMessageCount = 1
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "s1", Ordinal: 0, Role: "user",
			Content: "seam", Timestamp: start, ContentLength: 4,
		},
		db.Message{
			SessionID: "s1", Ordinal: 1, Role: "assistant",
			Content: "ready", Timestamp: start, ContentLength: 5,
			Model: "gpt-4o",
		},
		db.Message{
			SessionID: "s1", Ordinal: 2, Role: "assistant",
			Content: "seam seam", Timestamp: start, ContentLength: 9,
			Model: "claude-3-5-sonnet",
		},
	)
	terms, err := ParseTrendTerms([]string{"seam"})
	require.NoError(t, err)
	got, err := d.GetTrendsTerms(ctx, db.AnalyticsFilter{
		From: "2024-06-01", To: "2024-06-01", Timezone: "UTC",
		Model: "gpt-4o",
	}, terms, "day")
	require.NoError(t, err, "GetTrendsTerms")
	assert.Equal(t, 2, got.MessageCount, "message count")
	assert.Equal(t, 1, trendSeriesByTerm(got.Series)["seam"].Total,
		"model-filtered total")
}

func TestGetTrendsTermsSQLiteUsesMessageTimestampRange(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	start := "2024-05-01T09:00:00Z"
	created := "2024-05-01T08:00:00Z"
	coretest.InsertSession(t, d.DB, "s1", "proj-a", func(s *db.Session) {
		s.StartedAt = &start
		s.CreatedAt = created
		s.MessageCount = 1
		s.UserMessageCount = 1
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{SessionID: "s1", Ordinal: 0, Role: "user", Content: "seam", Timestamp: "2024-06-05T09:00:00Z", ContentLength: 4},
	)
	terms, err := ParseTrendTerms([]string{"seam"})
	require.NoError(t, err)
	got, err := d.GetTrendsTerms(ctx, db.AnalyticsFilter{
		From: "2024-06-05", To: "2024-06-05", Timezone: "UTC",
	}, terms, "day")
	require.NoError(t, err, "GetTrendsTerms")
	assert.Equal(t, 1, trendSeriesByTerm(got.Series)["seam"].Total,
		"message timestamp total")
}

func TestGetTrendsTermsSQLiteDoesNotFilterBySessionTimestamp(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	start := "not-a-time"
	coretest.InsertSession(t, d.DB, "s1", "proj-a", func(s *db.Session) {
		s.StartedAt = &start
		s.MessageCount = 1
		s.UserMessageCount = 1
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{SessionID: "s1", Ordinal: 0, Role: "user", Content: "seam", Timestamp: "2024-06-05T09:00:00Z", ContentLength: 4},
	)
	terms, err := ParseTrendTerms([]string{"seam"})
	require.NoError(t, err)
	got, err := d.GetTrendsTerms(ctx, db.AnalyticsFilter{
		From: "2024-06-05", To: "2024-06-05", Timezone: "UTC",
	}, terms, "day")
	require.NoError(t, err, "GetTrendsTerms")
	assert.Equal(t, 1, trendSeriesByTerm(got.Series)["seam"].Total,
		"message timestamp total")
}

func TestGetTrendsTermsSQLiteAppliesDayAndHourToMessageTimestamp(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	start := "2024-06-04T08:00:00Z"
	coretest.InsertSession(t, d.DB, "s1", "proj-a", func(s *db.Session) {
		s.StartedAt = &start
		s.MessageCount = 2
		s.UserMessageCount = 2
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{SessionID: "s1", Ordinal: 0, Role: "user", Content: "seam", Timestamp: "2024-06-05T09:00:00Z", ContentLength: 4},
		db.Message{SessionID: "s1", Ordinal: 1, Role: "user", Content: "seam", Timestamp: "2024-06-05T10:00:00Z", ContentLength: 4},
	)
	terms, err := ParseTrendTerms([]string{"seam"})
	require.NoError(t, err)
	dow := 2
	hour := 9
	got, err := d.GetTrendsTerms(ctx, db.AnalyticsFilter{
		From:      "2024-06-05",
		To:        "2024-06-05",
		Timezone:  "UTC",
		DayOfWeek: &dow,
		Hour:      &hour,
	}, terms, "day")
	require.NoError(t, err, "GetTrendsTerms")
	assert.Equal(t, 1, trendSeriesByTerm(got.Series)["seam"].Total,
		"hour-filtered message total")
}

func TestGetTrendsTermsSQLiteTimestampFallback(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	start := "2024-06-05T09:00:00Z"
	created := "2024-06-04T08:00:00Z"
	coretest.InsertSession(t, d.DB, "s1", "proj-a", func(s *db.Session) {
		s.StartedAt = &start
		s.CreatedAt = created
		s.MessageCount = 1
		s.UserMessageCount = 1
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{SessionID: "s1", Ordinal: 0, Role: "user", Content: "seam", Timestamp: "not-a-time", ContentLength: 4},
	)
	invalid := "not-a-time"
	coretest.InsertSession(t, d.DB, "s2", "proj-a", func(s *db.Session) {
		s.StartedAt = &invalid
		s.MessageCount = 1
		s.UserMessageCount = 1
	})
	coretest.InsertMessages(t, d.DB, db.Message{SessionID: "s2", Role: "user", Content: "seam", Timestamp: invalid})
	_, err := d.RawWriter().ExecContext(ctx, `UPDATE sessions SET created_at = ? WHERE id = ?`, created, "s2")
	require.NoError(t, err)
	terms, err := ParseTrendTerms([]string{"seam"})
	require.NoError(t, err)
	got, err := d.GetTrendsTerms(ctx, db.AnalyticsFilter{
		From: "2024-06-05", To: "2024-06-05", Timezone: "UTC",
	}, terms, "day")
	require.NoError(t, err, "GetTrendsTerms")
	assert.Equal(t, 1, trendSeriesByTerm(got.Series)["seam"].Total,
		"fallback timestamp total")
	got, err = d.trendsTerms(ctx, db.AnalyticsFilter{From: "2024-06-04", To: "2024-06-04", Timezone: "UTC"}, terms, "day")
	require.NoError(t, err)
	assert.Equal(t, 1, trendSeriesByTerm(got.Series)["seam"].Total)
}

func TestGetTrendsTermsSQLiteExcludesLegacySystemPrefixes(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	start := "2024-06-01T09:00:00Z"
	coretest.InsertSession(t, d.DB, "s1", "proj-a", func(s *db.Session) {
		s.StartedAt = &start
		s.CreatedAt = start
		s.MessageCount = 2
		s.UserMessageCount = 2
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{SessionID: "s1", Ordinal: 0, Role: "user", Content: db.SystemMsgPrefixes[0] + " seam", Timestamp: start, ContentLength: 40},
		db.Message{SessionID: "s1", Ordinal: 1, Role: "user", Content: "seam", Timestamp: start, ContentLength: 4},
	)
	terms, err := ParseTrendTerms([]string{"seam"})
	require.NoError(t, err)
	got, err := d.GetTrendsTerms(ctx, db.AnalyticsFilter{
		From: "2024-06-01", To: "2024-06-01", Timezone: "UTC",
	}, terms, "day")
	require.NoError(t, err, "GetTrendsTerms")
	assert.Equal(t, 1, trendSeriesByTerm(got.Series)["seam"].Total,
		"system-prefix-filtered total")
}

func trendBucketDates(buckets []TrendBucket) []string {
	dates := make([]string, len(buckets))
	for i, bucket := range buckets {
		dates[i] = bucket.Date
	}
	return dates
}

func trendBucketMessageCounts(buckets []TrendBucket) []int {
	counts := make([]int, len(buckets))
	for i, bucket := range buckets {
		counts[i] = bucket.MessageCount
	}
	return counts
}

func trendSeriesByTerm(series []TrendSeries) map[string]TrendSeries {
	byTerm := make(map[string]TrendSeries, len(series))
	for _, entry := range series {
		byTerm[entry.Term] = entry
	}
	return byTerm
}

func trendPointCounts(points []TrendPoint) []int {
	counts := make([]int, len(points))
	for i, point := range points {
		counts[i] = point.Count
	}
	return counts
}

func TestGetTrendsTermsSQLiteSessionWindowMatchesMessageDates(t *testing.T) {
	ctx := t.Context()
	d := testDB(t)
	cases := testutil.TrendsSessionWindowCases()
	for _, tc := range cases {
		_, err := d.Writer().ExecContext(ctx, `INSERT INTO sessions
			(id, project, machine, agent, started_at, created_at, message_count) VALUES (?, ?, 'local', 'claude', NULLIF(?, ''), ?, 1)`,
			tc.Project, tc.Project, tc.Started, tc.Created)
		require.NoError(t, err)
		for ordinal, m := range tc.Messages() {
			_, err = d.Writer().ExecContext(ctx, `INSERT INTO messages
				(session_id, ordinal, role, content, timestamp, model) VALUES (?, ?, ?, ?, NULLIF(?, ''), ?)`, tc.Project, ordinal, m.Role, m.Content, m.Timestamp, m.Model)
			require.NoError(t, err)
		}
	}
	terms, err := ParseTrendTerms([]string{"seam"})
	require.NoError(t, err)
	for _, tc := range cases {
		t.Run(tc.Project, func(t *testing.T) {
			for _, dayHour := range []bool{false, true} {
				f := db.AnalyticsFilter{From: "2024-06-05", To: "2024-06-05", Project: tc.Project, Timezone: tc.Timezone}
				f.Model = tc.Model
				if dayHour {
					f.DayOfWeek = new(2)
					f.Hour = new(tc.Hour)
				}
				got, err := d.GetTrendsTerms(ctx, f, terms, "day")
				require.NoError(t, err)
				assert.Equal(t, tc.Want, got.MessageCount)
				require.Len(t, got.Series, 1)
				assert.Equal(t, tc.Want, got.Series[0].Total)
			}
		})
	}
}

func TestTrendAccumulatorUnicodeCounts(t *testing.T) {
	t.Parallel()
	terms := []TrendTermInput{
		{Term: "accent", Matchers: []string{"É", "ÉÉ", "éclair"}},
		{Term: "mixed", Matchers: []string{"İ", "Σ", "K", "aa"}},
	}
	messages := []string{"ÉÉ Éclair İ Σ K aaa", "éÉ éclair i σ k AAA", "unchanged", "\xffÉ"}
	date := time.Date(2024, 6, 5, 12, 0, 0, 0, time.UTC)
	acc := NewTrendAccumulator("2024-06-05", "2024-06-05", "day", terms)
	want := make([]int, len(terms))
	for _, message := range messages {
		for i, term := range terms {
			want[i] += CountTrendOccurrences(message, term)
		}
		acc.Add(message, date)
	}
	// "İ" lowercases to "i", which does not match inside éclair.
	assert.Equal(t, []int{5, 6}, want)
	result := acc.Response()
	for i := range terms {
		assert.Equal(t, want[i], result.Series[i].Total, terms[i].Term)
	}
}

func TestAppendTrendLower(t *testing.T) {
	t.Parallel()
	var buffer []byte
	for _, text := range []string{"ÉÉ İ Σ K Ⱥ", "ASCII TEXT", "lowercase", "\xffÉ", "", "ȺK"} {
		buffer = appendTrendLower(buffer, text)
		assert.Equal(t, strings.ToLower(text), string(buffer))
	}
}

func TestTrendsPartsRecountChangedSessionStart(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	d := testDB(t)
	start := "2024-06-05T09:00:00Z"
	coretest.InsertSession(t, d.DB, "s1", "proj-a", func(s *db.Session) {
		s.StartedAt = &start
		s.CreatedAt = "2024-06-04T08:00:00Z"
		s.MessageCount, s.UserMessageCount = 1, 1
	})
	coretest.InsertMessages(t, d.DB, db.Message{SessionID: "s1", Ordinal: 0, Role: "user", Content: "seam", ContentLength: 4})
	terms, err := ParseTrendTerms([]string{"seam"})
	require.NoError(t, err)
	f := db.AnalyticsFilter{From: "2024-06-05", To: "2024-06-06", Timezone: "UTC"}
	got, err := d.trendsTerms(t.Context(), f, terms, "day")
	require.NoError(t, err)
	assert.Equal(t, []TrendPoint{{Date: "2024-06-05", Count: 1}, {Date: "2024-06-06", Count: 0}}, got.Series[0].Points)
	session, err := d.GetSession(t.Context(), "s1")
	require.NoError(t, err)
	require.NotNil(t, session)
	start = "2024-06-06T09:00:00Z"
	session.StartedAt = &start
	require.NoError(t, d.UpsertSession(t.Context(), *session))
	var reads [][]string
	reset := SetTrendPartsReadObserver(func(ids []string) { reads = append(reads, append([]string(nil), ids...)) })
	t.Cleanup(reset)
	got, err = d.trendsTerms(t.Context(), f, terms, "day")
	require.NoError(t, err)
	assert.Equal(t, []TrendPoint{{Date: "2024-06-05", Count: 0}, {Date: "2024-06-06", Count: 1}}, got.Series[0].Points)
	assert.Equal(t, [][]string{{"s1"}}, reads)
}

func TestTrendsPartsConcurrentBatch(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	d := testDB(t)
	ctx := t.Context()
	for _, id := range []string{"a", "b"} {
		coretest.InsertSession(t, d.DB, id, "project", func(s *db.Session) { s.MessageCount, s.UserMessageCount = 1, 1 })
		coretest.InsertMessages(t, d.DB, db.Message{SessionID: id, Role: "user", Content: "apple", Timestamp: "2025-03-10T12:00:00Z"})
	}
	terms, err := ParseTrendTerms([]string{"apple"})
	require.NoError(t, err)
	f := db.AnalyticsFilter{From: "2025-03-10", To: "2025-03-10", Timezone: "UTC"}
	first, err := d.trendsTerms(ctx, f, terms, "day")
	require.NoError(t, err)
	require.Equal(t, 2, first.Series[0].Total)
	require.NoError(t, d.ReplaceSessionMessages(ctx, "a", []db.Message{{SessionID: "a", Role: "user", Content: "apple apple", Timestamp: "2025-03-10T12:00:00Z"}}))
	session, err := d.GetSession(ctx, "b")
	require.NoError(t, err)
	require.NotNil(t, session)
	writes := []db.SessionBatchWrite{{Session: *session, ReplaceMessages: true, Messages: []db.Message{{SessionID: "b", Role: "user", Content: "apple apple", Timestamp: "2025-03-10T12:00:00Z"}}}}
	var readIDs []string
	var writeErr error
	reset := SetTrendPartsReadObserver(func(ids []string) {
		readIDs = append(readIDs, ids...)
		_, writeErr = d.WriteSessionBatchAtomic(ctx, writes)
	})
	got, err := d.trendsTerms(ctx, f, terms, "day")
	reset()
	require.NoError(t, err)
	require.NoError(t, writeErr)
	require.Equal(t, []string{"a"}, readIDs)
	require.Equal(t, 4, got.Series[0].Total)
	again, err := d.trendsTerms(ctx, f, terms, "day")
	require.NoError(t, err)
	require.Equal(t, 4, again.Series[0].Total)
}

func TestTrendsSQLiteOffsetWindows(t *testing.T) {
	ctx := t.Context()
	d := testDB(t)
	start := "2024-01-01T00:00:00Z"
	coretest.InsertSession(t, d.DB, "offset-upper", "project", func(s *db.Session) {
		s.StartedAt = &start
		s.MessageCount, s.UserMessageCount = 1, 1
	})
	coretest.InsertMessages(t, d.DB, db.Message{SessionID: "offset-upper", Ordinal: 0, Role: "user", Content: "probe", ContentLength: 5, Timestamp: "2025-03-10T23:00:00+14:00"})
	fallback := "2025-03-08T22:00:00-12:00"
	coretest.InsertSession(t, d.DB, "offset-fallback", "project", func(s *db.Session) {
		s.StartedAt = &fallback
		s.MessageCount, s.UserMessageCount = 1, 1
	})
	coretest.InsertMessages(t, d.DB, db.Message{SessionID: "offset-fallback", Ordinal: 0, Role: "user", Content: "probe", ContentLength: 5})
	coretest.InsertSession(t, d.DB, "offset-old", "project", func(s *db.Session) {
		s.StartedAt = &start
		s.MessageCount, s.UserMessageCount = 1, 1
	})
	coretest.InsertMessages(t, d.DB, db.Message{SessionID: "offset-old", Ordinal: 0, Role: "user", Content: "probe", ContentLength: 5, Timestamp: "2024-01-01T00:00:00-12:00"})
	terms, err := ParseTrendTerms([]string{"probe"})
	require.NoError(t, err)
	f := db.AnalyticsFilter{From: "2025-03-10", To: "2025-03-10", Timezone: "Pacific/Kiritimati"}
	var reads [][]string
	reset := SetTrendPartsReadObserver(func(ids []string) { reads = append(reads, append([]string(nil), ids...)) })
	t.Cleanup(reset)
	retained, err := d.GetTrendsTerms(ctx, f, terms, "day")
	require.NoError(t, err)
	assert.Equal(t, 2, retained.MessageCount)
	assert.Equal(t, 2, retained.Series[0].Total)
	require.Equal(t, [][]string{{"offset-fallback", "offset-upper"}}, reads)
	reads = nil

	f.To = "2025-03-11"
	wide, err := d.GetTrendsTerms(ctx, f, terms, "day")
	require.NoError(t, err)
	assert.Equal(t, 2, wide.MessageCount)
	assert.Equal(t, []TrendPoint{{Date: "2025-03-10", Count: 2}, {Date: "2025-03-11", Count: 0}}, wide.Series[0].Points)
	assert.Empty(t, reads)
	f.From, f.To = "2024-01-02", "2024-01-02"
	old, err := d.GetTrendsTerms(ctx, f, terms, "day")
	require.NoError(t, err)
	assert.Equal(t, 1, old.Series[0].Total)
	assert.Equal(t, [][]string{{"offset-old"}}, reads)
}

func TestTrendsUseUserDialogue(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "dialogue", "proj")
	coretest.InsertMessages(t, d.DB,
		db.Message{SessionID: "dialogue", Ordinal: 0, Role: "user", Content: "imagepayload typed", Timestamp: "2024-06-01T09:00:00Z"},
		db.Message{SessionID: "dialogue", Ordinal: 1, Role: "assistant", Content: "imagepayload", Timestamp: "2024-06-01T09:00:00Z"},
	)
	_, err := d.RawWriter().ExecContext(t.Context(), `UPDATE messages SET dialogue_text = 'typed' WHERE session_id = 'dialogue' AND ordinal = 0`)
	require.NoError(t, err)
	terms, err := ParseTrendTerms([]string{"imagepayload"})
	require.NoError(t, err)
	f := db.AnalyticsFilter{From: "2024-06-01", To: "2024-06-01", Timezone: "UTC"}
	got, err := d.trendsTerms(t.Context(), f, terms, "day")
	require.NoError(t, err)
	assert.Equal(t, 1, got.Series[0].Total)
	var contents []string
	err = d.VisitTrendMessages(t.Context(), f, []string{"dialogue"}, func(_, content string, _ time.Time) { contents = append(contents, content) })
	require.NoError(t, err)
	assert.Equal(t, []string{"typed", "imagepayload"}, contents)
}

func TestParseTrendTermsRejectsInvalidUTF8(t *testing.T) {
	t.Parallel()
	_, err := ParseTrendTerms([]string{"seam", "\xff"})
	require.ErrorContains(t, err, "valid UTF-8")
}

func TestTrendsKeptVariantRejectsInvalidUTF8(t *testing.T) {
	t.Parallel()
	// Two such term lists must not share one cache key.
	key, err := TrendsKeptVariant([]TrendTermInput{{Term: "\xff"}}, "week")
	require.Error(t, err)
	assert.Empty(t, key)
}
