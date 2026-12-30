package analyticsdb

import (
	"context"
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/db/usagedb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/kept"
)

type trendPartsFixture struct {
	versions map[string]string
	messages map[string][]struct{ content, timestamp string }
	reads    [][]string
}

type trendWindowRace struct {
	*Analytics
	beforeWindow func()
}

func TestVisitTrendMessagesTimestampFallback(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	d := testDB(t)
	started := "2025-03-10T12:00:00Z"
	coretest.InsertSession(t, d.DB, "started", "project", func(s *db.Session) { s.StartedAt = &started })
	invalid := "invalid"
	coretest.InsertSession(t, d.DB, "created", "project", func(s *db.Session) { s.StartedAt = &invalid })
	coretest.InsertSession(t, d.DB, "invalid", "project", func(s *db.Session) { s.StartedAt = &invalid })
	_, err := d.RawWriter().ExecContext(t.Context(), `UPDATE sessions SET created_at = CASE id WHEN 'created' THEN '2025-03-08T12:00:00Z' ELSE 'invalid' END WHERE id IN ('created', 'invalid')`)
	require.NoError(t, err)
	coretest.InsertMessages(t, d.DB,
		db.Message{SessionID: "started", Ordinal: 0, Role: "user", Content: "message", Timestamp: "2025-03-11T01:00:00+02:00"},
		db.Message{SessionID: "started", Ordinal: 1, Role: "user", Content: "started", Timestamp: invalid},
		db.Message{SessionID: "started", Ordinal: 2, Role: "user", Content: "null", Timestamp: ""},
		db.Message{SessionID: "created", Role: "user", Content: "created", Timestamp: invalid},
		db.Message{SessionID: "invalid", Role: "user", Content: "invalid", Timestamp: invalid},
	)
	_, err = d.RawWriter().ExecContext(t.Context(), `UPDATE messages SET timestamp = NULL WHERE session_id = 'started' AND ordinal = 2`)
	require.NoError(t, err)
	got := map[string]string{}
	err = d.VisitTrendMessages(t.Context(), db.AnalyticsFilter{Timezone: "UTC"}, []string{"started", "created", "invalid"}, func(_, content string, ts time.Time) {
		got[content] = ts.Format(time.RFC3339)
	})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"message": "2025-03-10T23:00:00Z", "started": started, "null": started, "created": "2025-03-08T12:00:00Z"}, got)
}

func TestTrendsPartsRetainsStableSessionsDuringRecount(t *testing.T) {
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
	identity, err := d.GetDatabaseID(ctx)
	require.NoError(t, err)
	d.TrendsPartsDisk()
	var writeErr error
	reset := SetTrendPartsReadObserver(func([]string) {
		writeErr = d.ReplaceSessionMessages(ctx, "a", []db.Message{{SessionID: "a", Role: "user", Content: "banana", Timestamp: "2025-03-10T12:00:00Z"}})
	})
	_, handled, err := TrendsFromParts(ctx, &d.TrendsDisk, identity, f, terms, "day", d)
	reset()
	require.NoError(t, writeErr)
	require.NoError(t, err)
	require.False(t, handled)
	directCore, err := db.OpenReadOnly(ctx, d.Path())
	require.NoError(t, err)
	direct := New(usagedb.New(directCore))
	t.Cleanup(func() { require.NoError(t, direct.Close()) })
	want, err := direct.trendsTerms(ctx, f, terms, "day")
	require.NoError(t, err)
	require.Equal(t, 1, want.Series[0].Total)
	var reads [][]string
	reset = SetTrendPartsReadObserver(func(ids []string) { reads = append(reads, append([]string(nil), ids...)) })
	t.Cleanup(reset)
	got, handled, err := TrendsFromParts(ctx, &d.TrendsDisk, identity, f, terms, "day", d)
	require.NoError(t, err)
	require.True(t, handled)
	assert.Equal(t, want, got)
	assert.Equal(t, [][]string{{"a"}}, reads)
}

func (s trendWindowRace) TrendWindowSessions(ctx context.Context, f db.AnalyticsFilter, ids []string) ([]string, error) {
	s.beforeWindow()
	return s.Analytics.TrendWindowSessions(ctx, f, ids)
}

func TestTrendsPartsConcurrentWindowMiss(t *testing.T) {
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
	var writes []db.SessionBatchWrite
	for _, item := range []struct{ id, content, timestamp string }{
		{"a", "banana", "2025-01-01T12:00:00Z"}, {"b", "apple apple", "2025-03-10T12:00:00Z"},
	} {
		session, err := d.GetSession(ctx, item.id)
		require.NoError(t, err)
		require.NotNil(t, session)
		writes = append(writes, db.SessionBatchWrite{Session: *session, ReplaceMessages: true, Messages: []db.Message{{SessionID: item.id, Role: "user", Content: item.content, Timestamp: item.timestamp}}})
	}
	identity, err := d.GetDatabaseID(ctx)
	require.NoError(t, err)
	var writeErr error
	_, handled, err := TrendsFromParts(ctx, &d.TrendsDisk, identity, f, terms, "day", trendWindowRace{d, func() {
		_, writeErr = d.WriteSessionBatchAtomic(ctx, writes)
	}})
	require.NoError(t, writeErr)
	require.NoError(t, err)
	require.False(t, handled)
	directCore, err := db.OpenReadOnly(ctx, d.Path())
	require.NoError(t, err)
	direct := New(usagedb.New(directCore))
	t.Cleanup(func() { require.NoError(t, direct.Close()) })
	want, err := direct.trendsTerms(ctx, f, terms, "day")
	require.NoError(t, err)
	require.Equal(t, 2, want.Series[0].Total)
	var reads [][]string
	reset := SetTrendPartsReadObserver(func(ids []string) { reads = append(reads, append([]string(nil), ids...)) })
	t.Cleanup(reset)
	got, handled, err := TrendsFromParts(ctx, &d.TrendsDisk, identity, f, terms, "day", d)
	require.NoError(t, err)
	require.True(t, handled)
	assert.Equal(t, want, got)
	assert.Equal(t, [][]string{{"b"}}, reads)
}

func (s *trendPartsFixture) TrendSessionVersions(context.Context, db.AnalyticsFilter) (map[string]string, error) {
	return s.versions, nil
}

func (s *trendPartsFixture) TrendWindowSessions(_ context.Context, _ db.AnalyticsFilter, ids []string) ([]string, error) {
	return ids, nil
}

func (s *trendPartsFixture) VisitTrendMessages(_ context.Context, f db.AnalyticsFilter, ids []string, visit func(string, string, time.Time)) error {
	s.reads = append(s.reads, append([]string(nil), ids...))
	for _, id := range ids {
		for _, msg := range s.messages[id] {
			ts, err := time.Parse(time.RFC3339, msg.timestamp)
			if err != nil {
				return err
			}
			visit(id, msg.content, ts.In(f.Location()))
		}
	}
	return nil
}

func TestTrendsPartsReuseAndBuckets(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	var disk kept.Disk
	require.NoError(t, disk.Open("trends-test", "fixture", 128<<20, 256<<20))
	terms, err := ParseTrendTerms([]string{"apple"})
	require.NoError(t, err)
	source := &trendPartsFixture{versions: map[string]string{"a": "1", "b": "1"}, messages: map[string][]struct{ content, timestamp string }{
		"a": {{"apple apples", "2025-03-03T12:00:00Z"}, {"apple", "2025-03-04T12:00:00Z"}},
		"b": {{"apple", "2025-03-10T12:00:00Z"}},
	}}
	f := db.AnalyticsFilter{From: "2025-03-03", To: "2025-03-10", Timezone: "UTC"}
	got, handled, err := TrendsFromParts(t.Context(), &disk, "fixture", f, terms, "week", source)
	require.NoError(t, err)
	require.True(t, handled)
	assert.Equal(t, 3, got.MessageCount)
	assert.Equal(t, 4, got.Series[0].Total)
	assert.Equal(t, []TrendPoint{{Date: "2025-03-03", Count: 3}, {Date: "2025-03-10", Count: 1}}, got.Series[0].Points)
	require.Equal(t, [][]string{{"a", "b"}}, source.reads)
	var reopened kept.Disk
	require.NoError(t, reopened.Open("trends-test", "fixture", 128<<20, 256<<20))
	monday := 0
	f.DayOfWeek = &monday
	got, _, err = TrendsFromParts(t.Context(), &reopened, "fixture", f, terms, "month", source)
	require.NoError(t, err)
	assert.Equal(t, 2, got.MessageCount)
	assert.Equal(t, 3, got.Series[0].Total)
	assert.Len(t, source.reads, 1)
	delete(source.versions, "b")
	source.versions["a"] = "2"
	_, _, err = TrendsFromParts(t.Context(), &reopened, "fixture", f, terms, "month", source)
	require.NoError(t, err)
	require.Equal(t, [][]string{{"a", "b"}, {"a"}}, source.reads)
	source.versions["a"] = "3"
	canceled, cancel := context.WithCancel(t.Context())
	reset := SetTrendPartsReadObserver(func([]string) { cancel() })
	_, handled, err = TrendsFromParts(canceled, &reopened, "fixture", f, terms, "month", source)
	reset()
	require.True(t, handled)
	require.ErrorIs(t, err, context.Canceled)
	hour := 12
	f.Hour = &hour
	_, handled, err = TrendsFromParts(t.Context(), &reopened, "fixture", f, terms, "day", source)
	require.NoError(t, err)
	assert.False(t, handled)
	f.Hour = nil
	f.Model = "model"
	_, handled, err = TrendsFromParts(t.Context(), &reopened, "fixture", f, terms, "day", source)
	require.NoError(t, err)
	assert.False(t, handled)
	f.Model = ""
	for _, filter := range []db.AnalyticsFilter{
		{Timezone: "Local"},
		{Timezone: "UTC", ActiveSince: "2025-01-01T00:00:00Z"},
		{Timezone: "UTC", Termination: "active"},
	} {
		_, handled, err = TrendsFromParts(t.Context(), &reopened, "fixture", filter, terms, "day", source)
		require.NoError(t, err)
		assert.False(t, handled)
	}
}

func TestTrendsPartsNewTermsAfterSyncMatchScan(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	d := testDB(t)
	ctx := t.Context()
	for _, id := range []string{"a", "b"} {
		coretest.InsertSession(t, d.DB, id, "project", func(s *db.Session) { s.MessageCount, s.UserMessageCount = 1, 1 })
		coretest.InsertMessages(t, d.DB, db.Message{SessionID: id, Role: "user", Content: "common apple", Timestamp: "2025-03-10T12:00:00Z"})
	}
	f := db.AnalyticsFilter{From: "2025-03-10", To: "2025-03-10", Timezone: "UTC"}
	initial, err := ParseTrendTerms([]string{"common"})
	require.NoError(t, err)
	_, err = d.GetTrendsTerms(ctx, f, initial, "day")
	require.NoError(t, err)
	require.NoError(t, d.ReplaceSessionMessages(ctx, "a", []db.Message{{SessionID: "a", Role: "user", Content: "common rare apples specing", Timestamp: "2025-03-10T12:00:00Z"}}))
	directCore, err := db.OpenReadOnly(ctx, d.Path())
	require.NoError(t, err)
	direct := New(usagedb.New(directCore))
	t.Cleanup(func() { require.NoError(t, direct.Close()) })
	for _, tc := range []struct {
		term  string
		total int
	}{{"rare", 1}, {"common", 2}, {"apple", 2}, {"spec", 1}} {
		t.Run(tc.term, func(t *testing.T) {
			terms, err := ParseTrendTerms([]string{tc.term})
			require.NoError(t, err)
			want, err := direct.trendsTerms(ctx, f, terms, "day")
			require.NoError(t, err)
			require.Equal(t, tc.total, want.Series[0].Total)
			got, err := d.GetTrendsTerms(ctx, f, terms, "day")
			require.NoError(t, err)
			assert.Equal(t, want, got)
		})
	}
}
