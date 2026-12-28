//go:build fts5

package analyticsdb

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"go.kenn.io/agentsview/internal/db/usagedb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestAnalyticsKeptPreservesMalformedToolName(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "session", "project")
	message := coretest.AsstMsgAt("session", 0, "read", "2024-06-01T09:00:00Z")
	message.ToolCalls = []db.ToolCall{{SessionID: "session", ToolName: "bad\xfftool", Category: "Other"}}
	coretest.InsertMessages(t, d.DB, message)
	for range 2 {
		result, err := d.GetAnalyticsTools(t.Context(), db.AnalyticsFilter{})
		require.NoError(t, err)
		assert.Equal(t, 1, result.TotalCalls)
		require.Len(t, result.ByTool, 1)
		assert.Equal(t, "bad\xfftool", result.ByTool[0].ToolName)
	}
}

func TestAnalyticsKeptAppendUsesTranscriptRevision(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "session", "project")
	before, err := d.GetAnalyticsTools(ctx, db.AnalyticsFilter{})
	require.NoError(t, err)
	assert.Zero(t, before.TotalCalls)
	message := coretest.AsstMsgAt("session", 0, "read", "2024-06-01T09:00:00Z")
	message.ToolCalls = []db.ToolCall{{SessionID: "session", ToolName: "Read", Category: "Read"}, {SessionID: "session", ToolName: "Bash", Category: "Bash"}}
	coretest.InsertMessages(t, d.DB, message)
	after, err := d.GetAnalyticsTools(ctx, db.AnalyticsFilter{})
	require.NoError(t, err)
	assert.Equal(t, 2, after.TotalCalls)
}

func TestAnalyticsKeptTracksWrites(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "session", "project", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T09:00:00Z")
		s.MessageCount = 1
	})
	message := coretest.AsstMsgAt("session", 0, "hello", "2024-06-01T09:00:00Z")
	coretest.InsertMessages(t, d.DB, message)
	coretest.UpdateSignals(t, d.DB, "session", db.SessionSignalUpdate{ToolRetryCount: 1, QualitySignals: db.QualitySignals{Version: db.CurrentQualitySignalVersion}})

	signals, err := d.GetAnalyticsSignals(ctx, db.AnalyticsFilter{})
	require.NoError(t, err)
	assert.Equal(t, 1, signals.ToolHealth.TotalRetries)
	coretest.UpdateSignals(t, d.DB, "session", db.SessionSignalUpdate{ToolRetryCount: 3, QualitySignals: db.QualitySignals{Version: db.CurrentQualitySignalVersion}})
	signals, err = d.GetAnalyticsSignals(ctx, db.AnalyticsFilter{})
	require.NoError(t, err)
	assert.Equal(t, 3, signals.ToolHealth.TotalRetries)
}

func TestAnalyticsKeptContentLengthReplacement(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "session", "project", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T09:00:00Z")
		s.MessageCount = 2
	})
	messages := []db.Message{
		{SessionID: "session", Ordinal: 0, Role: "user", Content: "hello", ContentLength: 5, Timestamp: "2024-06-01T09:00:00Z"},
		{SessionID: "session", Ordinal: 1, Role: "assistant", Content: "1234567890", ContentLength: 10, Timestamp: "2024-06-01T09:01:00Z"},
	}
	coretest.InsertMessages(t, d.DB, messages...)
	coretest.UpdateSignals(t, d.DB, "session", db.SessionSignalUpdate{})
	before, err := d.GetAnalyticsVelocity(ctx, db.AnalyticsFilter{})
	require.NoError(t, err)
	assert.InDelta(t, 10, before.Overall.CharsPerActiveMin, 0)
	messages[0].ContentLength = 6
	messages[1].ContentLength = 20
	require.NoError(t, d.ReplaceSessionContent(ctx, "session", messages, db.SessionSignalUpdate{}, nil))
	after, err := d.GetAnalyticsVelocity(ctx, db.AnalyticsFilter{})
	require.NoError(t, err)
	assert.InDelta(t, 20, after.Overall.CharsPerActiveMin, 0)
}

func TestAnalyticsKeptToolFactsAfterDialogueRepair(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "session", "project")
	message := coretest.AsstMsgAt("session", 0, "read", "2024-06-01T09:00:00Z")
	message.ToolCalls = []db.ToolCall{{SessionID: "session", ToolName: "Read", Category: "Read"}}
	coretest.InsertMessages(t, d.DB, message)
	coretest.UpdateSignals(t, d.DB, "session", db.SessionSignalUpdate{ToolObservations: []db.ToolObservation{{Outcome: "empty", Repeat: "none"}}, QualitySignals: db.QualitySignals{Version: db.CurrentQualitySignalVersion}})
	before, err := d.GetAnalyticsTools(ctx, db.AnalyticsFilter{})
	require.NoError(t, err)
	require.Len(t, before.ByTool, 1)
	assert.Equal(t, 1, before.ByTool[0].AnalyzedCalls)

	session, err := d.GetSession(ctx, "session")
	require.NoError(t, err)
	require.NotNil(t, session)
	messages, err := d.GetAllMessages(ctx, "session")
	require.NoError(t, err)
	require.Len(t, messages, 1)
	messages[0].DialogueText = new("repaired dialogue")
	messages[0].ToolCalls[0].ObservedOutcome = nil
	messages[0].ToolCalls[0].ObservedRepeat = nil
	result, err := d.WriteSessionBatchContext(ctx, []db.SessionBatchWrite{{Session: *session, Messages: messages, ReplaceMessages: true, SkipSignalUpdates: true}})
	require.NoError(t, err)
	require.Zero(t, result.FailedSessions)
	after, err := d.GetAnalyticsTools(ctx, db.AnalyticsFilter{})
	require.NoError(t, err)
	require.Len(t, after.ByTool, 1)
	assert.Equal(t, 1, after.ByTool[0].MissingCalls)
}

func analyticsReadToolDB(t *testing.T) *Analytics {
	t.Helper()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "session", "project", func(s *db.Session) { s.StartedAt = new("2024-06-01T09:00:00Z") })
	message := coretest.AsstMsgAt("session", 0, "read", "2024-06-01T09:00:00Z")
	message.Model = "model-a"
	message.ToolCalls = []db.ToolCall{{SessionID: "session", ToolName: "Read", Category: "Read"}}
	coretest.InsertMessages(t, d.DB, message)
	return d
}

func TestAnalyticsKeptSelectionAndArchiveIdentity(t *testing.T) {
	d := analyticsReadToolDB(t)
	ctx := t.Context()
	var calls atomic.Int32
	previous := analyticsQueryObserver
	analyticsQueryObserver = func(query string) {
		if strings.Contains(query, "FROM tool_calls") {
			calls.Add(1)
		}
	}
	t.Cleanup(func() { analyticsQueryObserver = previous })
	filters := []db.AnalyticsFilter{
		{Timezone: "UTC"},
		{Timezone: "America/New_York"},
		{Timezone: "UTC", Hour: new(9)},
		{Timezone: "UTC", DayOfWeek: new(5)},
		{Timezone: "UTC", Model: "model-a"},
	}
	for _, filter := range filters {
		_, err := d.GetAnalyticsTools(ctx, filter)
		require.NoError(t, err)
		_, err = d.GetAnalyticsTools(ctx, filter)
		require.NoError(t, err)
	}
	assert.EqualValues(t, 5, calls.Load())
	_, err := d.Writer().ExecContext(ctx, `UPDATE archive_metadata SET value = 'another-generation' WHERE key = ?`, db.ArchiveMetadataDatabaseIDKey)
	require.NoError(t, err)
	_, err = d.GetAnalyticsTools(ctx, filters[0])
	require.NoError(t, err)
	assert.EqualValues(t, 6, calls.Load())
}

func TestAnalyticsKeptReadOnlyBypass(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "session", "project")
	message := coretest.AsstMsgAt("session", 0, "read", "2024-06-01T09:00:00Z")
	message.ToolCalls = []db.ToolCall{{SessionID: "session", ToolName: "Read", Category: "Read"}}
	coretest.InsertMessages(t, d.DB, message)
	roCore, err := db.OpenReadOnly(ctx, d.Path())
	require.NoError(t, err)
	ro := New(usagedb.New(roCore))
	t.Cleanup(func() { require.NoError(t, ro.Close()) })
	before, err := ro.GetAnalyticsTools(ctx, db.AnalyticsFilter{})
	require.NoError(t, err)
	assert.Equal(t, "Read", before.ByCategory[0].Category)
	// Model an older writer that cannot maintain the new triggers.
	_, err = d.Writer().ExecContext(ctx, `DROP TRIGGER trg_tool_calls_analytics_change_update`)
	require.NoError(t, err)
	_, err = d.Writer().ExecContext(ctx, `UPDATE tool_calls SET tool_name = 'Bash', category = 'Bash' WHERE session_id = 'session'`)
	require.NoError(t, err)
	after, err := ro.GetAnalyticsTools(ctx, db.AnalyticsFilter{})
	require.NoError(t, err)
	assert.Equal(t, "Bash", after.ByCategory[0].Category)
}

func TestAnalyticsKeptTriggerUpgrade(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "session", "project")
	message := coretest.AsstMsgAt("session", 0, "read", "2024-06-01T09:00:00Z")
	message.ToolCalls = []db.ToolCall{{SessionID: "session", ToolName: "Read", Category: "Read"}}
	coretest.InsertMessages(t, d.DB, message)
	_, err := d.Writer().ExecContext(ctx, `DROP TRIGGER trg_dashboard_tool_calls_update;
		DELETE FROM archive_metadata WHERE key = 'dashboard_tools'`)
	require.NoError(t, err)
	upgradedCore, err := db.OpenIsolated(ctx, d.Path())
	require.NoError(t, err)
	upgraded := New(usagedb.New(upgradedCore))
	t.Cleanup(func() { require.NoError(t, upgraded.Close()) })
	_, err = upgraded.GetAnalyticsTools(ctx, db.AnalyticsFilter{})
	require.NoError(t, err)
	_, err = upgraded.Writer().ExecContext(ctx, `UPDATE tool_calls SET tool_name = 'Bash', category = 'Bash' WHERE session_id = 'session'`)
	require.NoError(t, err)
	result, err := upgraded.GetAnalyticsTools(ctx, db.AnalyticsFilter{})
	require.NoError(t, err)
	require.Len(t, result.ByCategory, 1)
	assert.Equal(t, "Bash", result.ByCategory[0].Category)
}

func TestAnalyticsKeptTerminationClock(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		d := testDB(t)
		ctx := t.Context()
		now := time.Now().UTC().Format(time.RFC3339)
		coretest.InsertSession(t, d.DB, "session", "project", func(s *db.Session) {
			s.StartedAt = &now
			s.EndedAt = &now
		})
		message := coretest.AsstMsgAt("session", 0, "read", now)
		message.ToolCalls = []db.ToolCall{{SessionID: "session", ToolName: "Read", Category: "Read"}}
		coretest.InsertMessages(t, d.DB, message)
		filter := db.AnalyticsFilter{Termination: "active"}
		before, err := d.GetAnalyticsTools(ctx, filter)
		require.NoError(t, err)
		assert.Equal(t, 1, before.TotalCalls)
		time.Sleep(11 * time.Minute)
		after, err := d.GetAnalyticsTools(ctx, filter)
		require.NoError(t, err)
		assert.Zero(t, after.TotalCalls)
	})
}

func TestTrendsKeptTracksContentAndSelection(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "session", "project", func(s *db.Session) { s.StartedAt = new("2024-06-01T00:30:00Z"); s.MessageCount = 1 })
	messages := []db.Message{{SessionID: "session", Ordinal: 0, Role: "user", Content: "alpha bravo", ContentLength: 11, Timestamp: "2024-06-01T00:30:00Z"}}
	coretest.InsertMessages(t, d.DB, messages...)
	var sized atomic.Int64
	d.analyticsKept.Size = func(any) int64 { sized.Add(1); return 1 }
	f := db.AnalyticsFilter{From: "2024-05-31", To: "2024-06-01", Timezone: "UTC", Project: "project"}
	a := TrendTermInput{Term: "alpha", Variants: []string{"alpha"}, Matchers: []string{"alpha"}}
	b := TrendTermInput{Term: "bravo", Variants: []string{"bravo"}, Matchers: []string{"bravo"}}
	terms := []TrendTermInput{a, b}
	read := func() TrendsTermsResponse {
		result, err := d.GetTrendsTerms(ctx, f, terms, "week")
		require.NoError(t, err)
		return result
	}
	first := read()
	require.Equal(t, 1, first.Series[0].Total)
	require.EqualValues(t, 1, sized.Load())
	require.Equal(t, first, read())
	require.EqualValues(t, 1, sized.Load())
	reversed, err := d.GetTrendsTerms(ctx, f, []TrendTermInput{b, a}, "week")
	require.NoError(t, err)
	require.Equal(t, "bravo", reversed.Series[0].Term)
	day, err := d.GetTrendsTerms(ctx, f, terms, "day")
	require.NoError(t, err)
	require.Equal(t, "day", day.Granularity)
	require.Equal(t, 1, day.Series[0].Points[1].Count)
	a.Variants = []string{"different"}
	variant, err := d.GetTrendsTerms(ctx, f, []TrendTermInput{a, b}, "week")
	require.NoError(t, err)
	require.Equal(t, []string{"different"}, variant.Series[0].Variants)
	a.Matchers = []string{"absent"}
	matcher, err := d.GetTrendsTerms(ctx, f, []TrendTermInput{a, b}, "week")
	require.NoError(t, err)
	require.Zero(t, matcher.Series[0].Total)
	messages[0].Content = "bravo bravo"
	require.NoError(t, d.ReplaceSessionContent(ctx, "session", messages, db.SessionSignalUpdate{}, nil))
	after := read()
	require.Zero(t, after.Series[0].Total)
	require.Equal(t, 1, after.MessageCount)
	fresh, err := d.trendsTerms(ctx, f, terms, "week")
	require.NoError(t, err)
	require.Equal(t, fresh, after)
	session, err := d.GetSession(ctx, "session")
	require.NoError(t, err)
	session.Project = "other"
	require.NoError(t, d.UpsertSession(ctx, *session))
	require.Zero(t, read().MessageCount)
}

func TestAnalyticsKeptSourceEvents(t *testing.T) {
	scope := &db.AnalyticsFilter{Timezone: "UTC", From: "2026-06-14", To: "2026-06-14", Model: "model-a", Project: "project", Hour: new(10), DayOfWeek: new(6)}
	for _, tc := range []struct {
		name, query string
		loads       [3]int
		tool        string
		calls       int
		chars       float64
		frustration int
		score       float64
		filter      *db.AnalyticsFilter
	}{
		{"role", `UPDATE messages SET role='assistant' WHERE ordinal=0`, [3]int{0, 1, 1}, "Read", 1, 10, 0, 0, nil},
		{"system", `UPDATE messages SET is_system=1 WHERE ordinal=0`, [3]int{0, 1, 1}, "Read", 1, 10, 0, 0, nil},
		{"score", `UPDATE sessions SET health_score=60`, [3]int{0, 0, 1}, "Read", 1, 10, 0, 60, nil},
		{"length", `UPDATE messages SET content_length=20 WHERE ordinal=1`, [3]int{0, 1, 0}, "Read", 1, 20, 0, 0, nil},
		{"tool name", `UPDATE tool_calls SET tool_name='Grep'`, [3]int{1, 0, 0}, "Grep", 1, 10, 0, 0, nil},
		{"prompt", `UPDATE messages SET content='this is broken' WHERE ordinal=0; UPDATE sessions SET transcript_revision=CAST(transcript_revision AS INTEGER)+1`, [3]int{0, 1, 1}, "Read", 1, 10, 1, 0, nil},
		{"tool insert", `INSERT INTO tool_calls(message_id,session_id,tool_name,category) SELECT id,session_id,'Bash','Bash' FROM messages WHERE ordinal=1`, [3]int{1, 1, 0}, "Read", 2, 10, 0, 0, nil},
		{"tool delete", `DELETE FROM tool_calls`, [3]int{1, 1, 0}, "", 0, 10, 0, 0, nil},
		{"message insert", `INSERT INTO messages(session_id,ordinal,role,content,content_length,timestamp) VALUES('session',2,'assistant','answer',20,'2026-06-14T10:02:00Z')`, [3]int{1, 1, 1}, "Read", 1, 15, 0, 0, nil},
		{"message delete", `DELETE FROM messages WHERE ordinal=0`, [3]int{1, 1, 1}, "Read", 1, 0, 0, 0, nil},
		{"price", `INSERT INTO model_pricing(model_pattern,output_microdollars_per_mtok) VALUES('model-a',100)`, [3]int{}, "Read", 1, 10, 0, 0, nil},
		{"model", `UPDATE messages SET model='model-b' WHERE ordinal=1`, [3]int{}, "", 0, 0, 0, 0, scope},
		{"timestamp", `UPDATE messages SET timestamp=NULL WHERE ordinal=0`, [3]int{}, "", 0, 0, 0, 0, scope},
		{"ordinal", `UPDATE messages SET ordinal=3 WHERE ordinal=0`, [3]int{}, "", 0, 0, 0, 0, scope},
		{"relationship", `UPDATE sessions SET relationship_type='subagent' WHERE id='session'`, [3]int{}, "", 0, 0, 0, 0, scope},
		{"nullable date", `UPDATE sessions SET started_at=NULL WHERE id='session'`, [3]int{}, "", 0, 0, 0, 0, scope},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			coretest.InsertSession(t, d.DB, "session", "project", func(s *db.Session) {
				s.StartedAt = new("2026-06-14T10:00:00Z")
				s.CreatedAt = "2026-06-15T10:00:00Z"
				s.MessageCount = 2
			})
			assistant := coretest.AsstMsgAt("session", 1, "1234567890", "2026-06-14T10:01:00Z")
			if tc.filter != nil {
				assistant.Timestamp = "2026-06-14T11:00:00Z"
				assistant.Model = "model-a"
			}
			assistant.ContentLength = 10
			assistant.ToolCalls = []db.ToolCall{{SessionID: "session", ToolName: "Read", Category: "Read"}}
			coretest.InsertMessages(t, d.DB, db.Message{SessionID: "session", Ordinal: 0, Role: "user", Content: "please fix", Timestamp: "2026-06-14T10:00:00Z"}, assistant)
			coretest.UpdateSignals(t, d.DB, "session", db.SessionSignalUpdate{QualitySignals: db.QualitySignals{Version: db.CurrentQualitySignalVersion}})
			f := db.AnalyticsFilter{Timezone: "UTC"}
			if tc.filter != nil {
				before, err := d.GetAnalyticsSignals(ctx, *tc.filter)
				require.NoError(t, err)
				require.Equal(t, 1, before.UnscoredSessions)
				_, err = d.Writer().ExecContext(ctx, tc.query)
				require.NoError(t, err)
				after, err := d.GetAnalyticsSignals(ctx, *tc.filter)
				require.NoError(t, err)
				require.Zero(t, after.UnscoredSessions)
				return
			}
			var loads [3]int
			read := func() (ToolsAnalyticsResponse, VelocityResponse, SignalsAnalyticsResponse) {
				tools, err := keptAnalytics(ctx, d, "tools", f, func(ctx context.Context, f db.AnalyticsFilter) (ToolsAnalyticsResponse, error) {
					loads[0]++
					return d.analyticsTools(ctx, f)
				})
				require.NoError(t, err)
				velocity, err := keptAnalytics(ctx, d, "velocity", f, func(ctx context.Context, f db.AnalyticsFilter) (VelocityResponse, error) {
					loads[1]++
					return d.analyticsVelocity(ctx, f)
				})
				require.NoError(t, err)
				signals, err := keptAnalytics(ctx, d, "signals", f, func(ctx context.Context, f db.AnalyticsFilter) (SignalsAnalyticsResponse, error) {
					loads[2]++
					return d.analyticsSignals(ctx, f)
				})
				require.NoError(t, err)
				return tools, velocity, signals
			}
			read()
			loads = [3]int{}
			_, err := d.Writer().ExecContext(ctx, tc.query)
			require.NoError(t, err)
			tools, velocity, signals := read()
			require.Equal(t, tc.loads, loads)
			require.Equal(t, tc.calls, tools.TotalCalls)
			var names []string
			for _, row := range tools.ByTool {
				names = append(names, row.ToolName)
			}
			if tc.tool != "" {
				require.Contains(t, names, tc.tool)
			}
			require.InDelta(t, tc.chars, velocity.Overall.CharsPerActiveMin, 0)
			require.Equal(t, tc.frustration, signals.QualityHealth.Totals.FrustrationMarkerCount)
			if tc.score != 0 {
				require.NotNil(t, signals.AvgHealthScore)
				require.InDelta(t, tc.score, *signals.AvgHealthScore, 0)
			}
		})
	}
}

func TestAnalyticsKeptRestoreRewrite(t *testing.T) {
	for _, tc := range []struct {
		name, first, second           string
		filter                        db.AnalyticsFilter
		beforeTool, afterTool         string
		beforeChars, afterChars       float64
		beforeRetries, afterRetries   int
		beforeUnscored, afterUnscored int
	}{
		{"analytics", `UPDATE sessions SET tool_retry_count=1 WHERE id='session'; UPDATE tool_calls SET tool_name='first' WHERE session_id='session'; UPDATE messages SET content_length=10 WHERE session_id='session' AND ordinal=1`, `UPDATE sessions SET tool_retry_count=2 WHERE id='session'; UPDATE tool_calls SET tool_name='second' WHERE session_id='session'; UPDATE messages SET content_length=20 WHERE session_id='session' AND ordinal=1`, db.AnalyticsFilter{Timezone: "UTC"}, "first", "second", 10, 20, 1, 2, 1, 1},
		{"usage", `UPDATE sessions SET project='first' WHERE id='session'`, `UPDATE sessions SET project='second' WHERE id='session'`, db.AnalyticsFilter{Timezone: "UTC", Project: "second"}, "", "Read", 0, 6, 0, 0, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CACHE_DIRECTORY", t.TempDir())
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "archive.db")
			d := New(usagedb.New(coretest.OpenUnmanaged(t, path, "archive")))
			coretest.InsertSession(t, d.DB, "session", "project", func(s *db.Session) { s.StartedAt = new("2024-06-01T09:00:00Z"); s.MessageCount = 2 })
			message := coretest.AsstMsgAt("session", 1, "answer", "2024-06-01T09:01:00Z")
			message.ToolCalls = []db.ToolCall{{SessionID: "session", ToolName: "Read", Category: "Read"}}
			coretest.InsertMessages(t, d.DB, db.Message{SessionID: "session", Ordinal: 0, Role: "user", Content: "hello", Timestamp: "2024-06-01T09:00:00Z"}, message)
			coretest.UpdateSignals(t, d.DB, "session", db.SessionSignalUpdate{QualitySignals: db.QualitySignals{Version: db.CurrentQualitySignalVersion}})
			require.NoError(t, d.Close())
			backup, err := os.ReadFile(path)
			require.NoError(t, err)
			dReopened429, err := db.OpenIsolated(ctx, path)
			require.NoError(t, err)
			d = New(usagedb.New(dReopened429))
			_, err = d.Writer().ExecContext(ctx, tc.first)
			require.NoError(t, err)
			id, err := d.GetDatabaseID(ctx)
			require.NoError(t, err)
			usage, err := d.UsageChangeRevision(ctx)
			require.NoError(t, err)
			analytics, err := d.ArchiveJournalRevision(ctx, db.ArchiveMetadataAnalyticsChangeRevisionKey, "analytics")
			require.NoError(t, err)
			filter := tc.filter
			beforeTools, err := d.GetAnalyticsTools(ctx, filter)
			require.NoError(t, err)
			beforeVelocity, err := d.GetAnalyticsVelocity(ctx, filter)
			require.NoError(t, err)
			beforeSignals, err := d.GetAnalyticsSignals(ctx, filter)
			require.NoError(t, err)
			if tc.beforeTool == "" {
				require.Zero(t, beforeTools.TotalCalls)
			} else {
				require.Equal(t, tc.beforeTool, beforeTools.ByTool[0].ToolName)
			}
			require.InDelta(t, tc.beforeChars, beforeVelocity.Overall.CharsPerActiveMin, 0)
			require.Equal(t, tc.beforeRetries, beforeSignals.ToolHealth.TotalRetries)
			require.Equal(t, tc.beforeUnscored, beforeSignals.UnscoredSessions)
			require.NoError(t, d.Close())
			require.NoError(t, os.WriteFile(path, backup, 0o600))
			dReopened456, err := db.OpenIsolated(ctx, path)
			require.NoError(t, err)
			d = New(usagedb.New(dReopened456))

			_, err = d.Writer().ExecContext(ctx, tc.second)
			require.NoError(t, err)

			newID, err := d.GetDatabaseID(ctx)
			require.NoError(t, err)
			newUsage, err := d.UsageChangeRevision(ctx)
			require.NoError(t, err)
			newAnalytics, err := d.ArchiveJournalRevision(ctx, db.ArchiveMetadataAnalyticsChangeRevisionKey, "analytics")
			require.NoError(t, err)
			require.Equal(t, id, newID)
			require.Equal(t, usage, newUsage)
			require.Equal(t, analytics, newAnalytics)
			calls := [3]int{}
			read := func() (ToolsAnalyticsResponse, VelocityResponse, SignalsAnalyticsResponse) {
				tools, err := keptAnalytics(ctx, d, "tools", filter, func(ctx context.Context, f db.AnalyticsFilter) (ToolsAnalyticsResponse, error) {
					calls[0]++
					return d.analyticsTools(ctx, f)
				})
				require.NoError(t, err)
				require.Equal(t, 1, tools.TotalCalls)
				require.Equal(t, tc.afterTool, tools.ByTool[0].ToolName)
				velocity, err := keptAnalytics(ctx, d, "velocity", filter, func(ctx context.Context, f db.AnalyticsFilter) (VelocityResponse, error) {
					calls[1]++
					return d.analyticsVelocity(ctx, f)
				})
				require.NoError(t, err)
				require.InDelta(t, tc.afterChars, velocity.Overall.CharsPerActiveMin, 0)
				result, err := keptAnalytics(ctx, d, "signals", filter, func(ctx context.Context, f db.AnalyticsFilter) (SignalsAnalyticsResponse, error) {
					calls[2]++
					return d.analyticsSignals(ctx, f)
				})
				require.NoError(t, err)
				require.Equal(t, tc.afterRetries, result.ToolHealth.TotalRetries)
				require.Equal(t, tc.afterUnscored, result.UnscoredSessions)
				return tools, velocity, result
			}
			tools, velocity, signals := read()
			require.Equal(t, [3]int{1, 1, 1}, calls)
			require.NoError(t, d.Close())
			dReopened498, err := db.OpenIsolated(ctx, path)
			require.NoError(t, err)
			d = New(usagedb.New(dReopened498))
			t.Cleanup(func() { require.NoError(t, d.Close()) })
			gotTools, gotVelocity, gotSignals := read()
			require.Equal(t, tools, gotTools)
			require.Equal(t, velocity, gotVelocity)
			require.Equal(t, signals, gotSignals)
			require.Equal(t, [3]int{1, 1, 1}, calls)
		})
	}
}

// expiringContext is a request context whose deadline passes on demand.
type expiringContext struct {
	context.Context
	done chan struct{}
}

func (c expiringContext) Done() <-chan struct{} { return c.done }

func (c expiringContext) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

// timeOutAnalyticsLoad starts a panel fill that keeps a reader connection
// open, expires its only request, and returns the fill's context.
func timeOutAnalyticsLoad(t *testing.T, d *Analytics, panel string, f db.AnalyticsFilter, beforeExpiry func()) context.Context {
	t.Helper()
	req := expiringContext{Context: t.Context(), done: make(chan struct{})}
	started := make(chan context.Context, 1)
	result := make(chan error, 1)
	go func() {
		_, err := keptAnalytics(req, d, panel, f, func(ctx context.Context, _ db.AnalyticsFilter) (VelocityResponse, error) {
			rows, err := d.Reader().QueryContext(ctx, "SELECT 1")
			if err != nil {
				return VelocityResponse{}, err
			}
			defer rows.Close()
			started <- ctx
			<-ctx.Done()
			return VelocityResponse{}, errors.Join(ctx.Err(), rows.Err())
		})
		result <- err
	}()
	var fill context.Context
	select {
	case fill = <-started:
	case err := <-result:
		require.FailNow(t, "load did not start", err)
	}
	if beforeExpiry != nil {
		beforeExpiry()
	}
	close(req.done)
	require.ErrorIs(t, <-result, context.DeadlineExceeded)
	return fill
}

// openedDB opens through Open, which the copied test templates skip.
func openedDB(t *testing.T) *Analytics {
	t.Helper()
	d, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "test.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	return New(usagedb.New(d))
}

func TestAnalyticsKeptHeldLoad(t *testing.T) {
	t.Run("closing connections cancels it", func(t *testing.T) {
		d := openedDB(t)
		fill := timeOutAnalyticsLoad(t, d, "velocity", db.AnalyticsFilter{}, nil)
		require.NoError(t, fill.Err())
		require.NoError(t, d.CloseConnections(t.Context()))
		require.ErrorIs(t, fill.Err(), context.Canceled)
		require.NoError(t, d.Reopen())
	})
	t.Run("not held during a read pause", func(t *testing.T) {
		d := openedDB(t)
		var resume func()
		fill := timeOutAnalyticsLoad(t, d, "velocity", db.AnalyticsFilter{}, func() {
			d.Mu.Lock()
			resume = d.PauseReadsLocked()
		})
		defer d.Mu.Unlock()
		defer resume()
		require.ErrorIs(t, fill.Err(), context.Canceled)
	})
	t.Run("not held when recently active", func(t *testing.T) {
		d := openedDB(t)
		fill := timeOutAnalyticsLoad(t, d, "velocity", db.AnalyticsFilter{ActiveSince: "2026-01-01T00:00:00Z"}, nil)
		require.ErrorIs(t, fill.Err(), context.Canceled)
	})
}

func TestCloseWaitsForAbandonedAnalyticsCacheWrite(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	synctest.Test(t, func(t *testing.T) {
		d := openedDB(t)
		d.TrendsPartsDisk()
		started, canceled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
		var releaseOnce sync.Once
		t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
		ctx, cancel := context.WithCancel(t.Context())
		result := make(chan error, 1)
		go func() {
			_, err := d.analyticsKept.Do(ctx, "panel", "version", func(ctx context.Context) (any, error) {
				close(started)
				<-ctx.Done()
				close(canceled)
				<-release
				d.TrendsDisk.Put("panel", "version", []byte("result"))
				return nil, ctx.Err()
			})
			result <- err
		}()
		<-started
		cancel()
		require.ErrorIs(t, <-result, context.Canceled)
		<-canceled
		closed := make(chan error, 1)
		go func() { closed <- d.Close() }()
		synctest.Wait()
		select {
		case <-closed:
			require.FailNow(t, "database closed while the cache write was still running")
		default:
		}
		releaseOnce.Do(func() { close(release) })
		require.NoError(t, <-closed)
	})
}

// stallDashboardScan inserts one session and stalls the first dashboard scan.
// It returns the scan count and a func that lets the scan go on.
func stallDashboardScan(t *testing.T, d *Analytics) (*atomic.Int32, func()) {
	t.Helper()
	coretest.InsertSession(t, d.DB, "session", "project", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T09:00:00Z")
		s.MessageCount = 1
	})
	coretest.InsertMessages(t, d.DB, coretest.AsstMsgAt("session", 0, "hello", "2024-06-01T09:00:00Z"))
	reads := &atomic.Int32{}
	gate := make(chan struct{})
	resume := sync.OnceFunc(func() { close(gate) })
	dashboardPartsReadObserver = func([]string) {
		if reads.Add(1) == 1 {
			<-gate
		}
	}
	t.Cleanup(func() {
		resume()
		dashboardPartsReadObserver = nil
	})
	return reads, resume
}

// startDashboardRequest runs load until it blocks and returns a func that
// expires its deadline. It must run in a synctest bubble.
func startDashboardRequest(t *testing.T, load func(context.Context) error) func() {
	t.Helper()
	req := expiringContext{Context: t.Context(), done: make(chan struct{})}
	result := make(chan error, 1)
	go func() { result <- load(req) }()
	synctest.Wait()
	return func() {
		t.Helper()
		close(req.done)
		require.ErrorIs(t, <-result, context.DeadlineExceeded)
		synctest.Wait()
	}
}

func TestDashboardKeptHeldLoad(t *testing.T) {
	f := db.AnalyticsFilter{Timezone: "UTC", Project: "project"}
	velocity := func(d *Analytics) func(context.Context) error {
		return func(ctx context.Context) error {
			_, err := d.GetAnalyticsVelocity(ctx, f)
			return err
		}
	}
	t.Run("shared after an unrelated project write", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			d := openedDB(t)
			reads, resume := stallDashboardScan(t, d)
			expireVelocity := startDashboardRequest(t, velocity(d))
			expireVelocity()
			coretest.InsertSession(t, d.DB, "unrelated", "other", func(s *db.Session) {
				s.StartedAt = new("2024-06-01T09:00:00Z")
				s.MessageCount = 1
			})
			coretest.InsertMessages(t, d.DB, coretest.AsstMsgAt("unrelated", 0, "hello", "2024-06-01T09:00:00Z"))
			result := make(chan error, 1)
			go func() { result <- velocity(d)(t.Context()) }()
			synctest.Wait()
			resume()
			require.NoError(t, <-result)
			require.Equal(t, int32(1), reads.Load())
		})
	})
	t.Run("a second timed-out panel gets a place", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			d := openedDB(t)
			stallDashboardScan(t, d)
			expireVelocity := startDashboardRequest(t, velocity(d))
			expireVelocity()
			signals := timeOutAnalyticsLoad(t, d, "signals", f, nil)
			require.NoError(t, signals.Err())
		})
	})
}
