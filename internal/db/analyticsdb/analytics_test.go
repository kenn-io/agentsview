package analyticsdb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/db/listingdb"
	"go.kenn.io/agentsview/internal/db/searchdb"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/testutil"
)

type seedStats struct {
	TotalSessions          int
	TotalMessages          int
	TotalUserMessages      int
	TotalAssistantMessages int
	ActiveProjects         int
	ActiveDays             int
}

func seedAnalyticsData(t *testing.T, d *Analytics) seedStats {
	t.Helper()

	type sessionData struct {
		id      string
		project string
		start   string
		end     string
		msgs    int
		agent   string
		model   string
	}

	sessions := []sessionData{
		// Project A: 3 sessions across 2 days, mixed agents
		{"a1", "project-alpha", "2024-06-01T09:00:00Z", coretest.TsMidYear, 10, "claude", "claude-3-5-sonnet"},
		{"a2", "project-alpha", "2024-06-01T14:00:00Z", "2024-06-01T15:00:00Z", 20, "codex", "gpt-4o"},
		{"a3", "project-alpha", "2024-06-03T09:00:00Z", "2024-06-03T10:00:00Z", 5, "claude", "claude-3-5-sonnet"},
		// Project B: 2 sessions on 1 day
		{"b1", "project-beta", "2024-06-02T10:00:00Z", "2024-06-02T11:00:00Z", 30, "claude", "gpt-4o-mini"},
		{"b2", "project-beta", "2024-06-02T15:00:00Z", "2024-06-02T16:00:00Z", 15, "claude", "gpt-4o"},
	}

	stats := seedStats{}
	projects := make(map[string]bool)
	days := make(map[string]bool)

	for _, sess := range sessions {
		stats.TotalSessions++
		stats.TotalMessages += sess.msgs
		for i := range sess.msgs {
			if i%2 == 1 {
				stats.TotalAssistantMessages++
			} else {
				stats.TotalUserMessages++
			}
		}

		projects[sess.project] = true
		if len(sess.start) >= 10 {
			days[sess.start[:10]] = true
		}

		coretest.InsertSession(t, d.DB, sess.id, sess.project, func(s *db.Session) {
			s.StartedAt = new(sess.start)
			s.EndedAt = new(sess.end)
			s.MessageCount = sess.msgs
			s.Agent = sess.agent
		})

		msgs := make([]db.Message, sess.msgs)
		for i := range sess.msgs {
			role := "user"
			if i%2 == 1 {
				role = "assistant"
			}
			msgs[i] = db.Message{
				SessionID:     sess.id,
				Ordinal:       i,
				Role:          role,
				Content:       fmt.Sprintf("msg %d", i),
				ContentLength: 5,
				Timestamp:     coretest.TsMidYear,
				Model:         sess.model,
			}
		}
		coretest.InsertMessages(t, d.DB, msgs...)
	}

	stats.ActiveProjects = len(projects)
	stats.ActiveDays = len(days)

	return stats
}

func baseFilter() db.AnalyticsFilter {
	return db.AnalyticsFilter{
		From:     "2024-06-01",
		To:       "2024-06-03",
		Timezone: "UTC",
	}
}

func emptyFilter() db.AnalyticsFilter {
	return db.AnalyticsFilter{
		From:     "2020-01-01",
		To:       "2020-01-02",
		Timezone: "UTC",
	}
}

func mustSummary(
	t *testing.T, d *Analytics, ctx context.Context, f db.AnalyticsFilter,
) AnalyticsSummary {
	t.Helper()
	s, err := d.GetAnalyticsSummary(ctx, f)
	require.NoError(t, err, "GetAnalyticsSummary")
	return s
}

func mustActivity(
	t *testing.T, d *Analytics, ctx context.Context,
	f db.AnalyticsFilter, gran string,
) ActivityResponse {
	t.Helper()
	r, err := d.GetAnalyticsActivity(ctx, f, gran)
	require.NoError(t, err, "GetAnalyticsActivity")
	return r
}

func mustHeatmap(
	t *testing.T, d *Analytics, ctx context.Context,
	f db.AnalyticsFilter, metric string,
) HeatmapResponse {
	t.Helper()
	r, err := d.GetAnalyticsHeatmap(ctx, f, metric)
	require.NoError(t, err, "GetAnalyticsHeatmap")
	return r
}

func mustProjects(
	t *testing.T, d *Analytics, ctx context.Context,
	f db.AnalyticsFilter,
) ProjectsAnalyticsResponse {
	t.Helper()
	r, err := d.GetAnalyticsProjects(ctx, f)
	require.NoError(t, err, "GetAnalyticsProjects")
	return r
}

func TestAnalyticsSummaryReturnsFirstReadError(t *testing.T) {
	for _, tc := range []struct {
		name string
		want string
	}{
		{"serving", "querying analytics summary: summary read failure"},
		{"cold read-only", "querying analytics summary: summary read failure"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			coretest.InsertSession(t, d.DB, "summary", "project", func(s *db.Session) {
				s.StartedAt = new("2024-06-01T09:00:00Z")
				s.TerminationStatus = new("truncated")
			})
			if tc.name == "cold read-only" {
				reader, err := db.OpenReadOnly(t.Context(), d.Path())
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, reader.Close()) })
				d = New(usagedb.New(reader))
			}
			d.RawReader().SetMaxOpenConns(1)
			conn, err := d.Reader().Conn(t.Context())
			require.NoError(t, err)
			// Both serving and cold read-only queries must return errors
			// from evaluating their first row.
			require.NoError(t, conn.Raw(func(driverConn any) error {
				return driverConn.(interface{ RegisterFunc(string, any, bool) error }).RegisterFunc("strftime", func(...any) (string, error) {
					return "", errors.New("summary read failure")
				}, false)
			}))
			require.NoError(t, conn.Close())

			filter := baseFilter()
			filter.Termination = "unclean"
			_, err = d.GetAnalyticsSummary(t.Context(), filter)
			require.EqualError(t, err, tc.want)
		})
	}
}

func TestGetAnalyticsSummary(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()

	t.Run("EmptyDB", func(t *testing.T) {
		s := mustSummary(t, d, ctx, baseFilter())
		assert.Equal(t, 0, s.TotalSessions, "TotalSessions")
	})

	stats := seedAnalyticsData(t, d)

	t.Run("FullRange", func(t *testing.T) {
		s := mustSummary(t, d, ctx, baseFilter())
		assert.Equal(t, stats.TotalSessions, s.TotalSessions, "TotalSessions")
		assert.Equal(t, stats.TotalMessages, s.TotalMessages, "TotalMessages")
		assert.Equal(t, stats.ActiveProjects, s.ActiveProjects, "ActiveProjects")
		assert.Equal(t, stats.ActiveDays, s.ActiveDays, "ActiveDays")
		assert.Equal(t, "project-beta", s.MostActive, "MostActive")
		assert.InDelta(t, 0.563, s.Concentration, 0, "Concentration")

		// Sorted message counts: [5, 10, 15, 20, 30]
		assert.Equal(t, 15, s.MedianMessages, "MedianMessages")
		// P90 index = int(5*0.9) = 4 → value 30
		assert.Equal(t, 30, s.P90Messages, "P90Messages")
		assert.Equal(t, []string{
			"claude-3-5-sonnet",
			"gpt-4o",
			"gpt-4o-mini",
		},
			s.Models,
			"Models",
		)

		require.NotNil(t, s.Agents["claude"], "expected claude agent entry")
		assert.Equal(t, 4, s.Agents["claude"].Sessions, "claude sessions")
		require.NotNil(t, s.Agents["codex"], "expected codex agent entry")
		assert.Equal(t, 1, s.Agents["codex"].Sessions, "codex sessions")
	})

	t.Run("ModelConcentration", func(t *testing.T) {
		f := baseFilter()
		f.Model = "gpt-4o"
		s := mustSummary(t, d, ctx, f)
		assert.Equal(t, "project-alpha", s.MostActive)
		assert.InDelta(t, 0.571, s.Concentration, 0)
	})

	t.Run("DateSubset", func(t *testing.T) {
		f := db.AnalyticsFilter{
			From:     "2024-06-01",
			To:       "2024-06-01",
			Timezone: "UTC",
		}
		s := mustSummary(t, d, ctx, f)
		assert.Equal(t, 2, s.TotalSessions, "TotalSessions")
	})

	t.Run("MachineFilter", func(t *testing.T) {
		f := baseFilter()
		f.Machine = "nonexistent"
		s := mustSummary(t, d, ctx, f)
		assert.Equal(t, 0, s.TotalSessions, "TotalSessions")
	})

	t.Run("EmptyDateRange", func(t *testing.T) {
		s := mustSummary(t, d, ctx, emptyFilter())
		assert.Equal(t, 0, s.TotalSessions, "TotalSessions")
		assert.Empty(t, s.Models, "Models")
	})

	t.Run("WhitespaceModelFilter", func(t *testing.T) {
		full := mustSummary(t, d, ctx, baseFilter())
		f := baseFilter()
		f.Model = " "
		got := mustSummary(t, d, ctx, f)
		assert.Equal(t, full, got)
	})
}

// TestRelationshipExclusionSQL covers the shared predicate helper that
// the analytics builders and the stats pipeline both use, including the
// column qualifier the replica builders rely on.
func TestRelationshipExclusionSQL(t *testing.T) {
	t.Parallel()
	cases := []struct {
		includeSubagents bool
		includeForks     bool
		colPrefix        string
		want             string
	}{
		{false, false, "", "relationship_type NOT IN ('subagent', 'fork')"},
		{true, false, "", "relationship_type NOT IN ('fork')"},
		{false, true, "", "relationship_type NOT IN ('subagent')"},
		{true, true, "", "1=1"},
		{false, false, "s.", "s.relationship_type NOT IN ('subagent', 'fork')"},
		{true, false, "s.", "s.relationship_type NOT IN ('fork')"},
		{false, true, "s.", "s.relationship_type NOT IN ('subagent')"},
		{true, true, "s.", "1=1"},
	}
	for _, c := range cases {
		got := db.RelationshipExclusionSQL(c.includeSubagents, c.includeForks, c.colPrefix)
		assert.Equal(t, c.want, got,
			"includeSubagents=%v includeForks=%v colPrefix=%q",
			c.includeSubagents, c.includeForks, c.colPrefix)
	}
	// The method form delegates to the unqualified helper.
	assert.Equal(t, db.RelationshipExclusionSQL(true, false, ""),
		db.AnalyticsFilter{IncludeSubagents: true}.RelationshipExclusionSQL(),
		"method must match the free function")
	assert.Equal(t, db.RelationshipExclusionSQL(true, true, ""),
		db.AnalyticsFilter{IncludeSubagents: true, IncludeForks: true}.RelationshipExclusionSQL(),
		"method must match the free function with forks included")
}

// TestAnalyticsSubagentScope verifies the two-bucket rule for subagent
// sessions (e.g. workflow subagents):
//   - Sum/count surfaces (summary) COUNT subagents: their output tokens
//     and messages are real, independent spend in separate transcripts.
//   - Distribution surfaces (session-shape) stay ROOT-ONLY so the many
//     short subagent sessions do not skew length/duration distributions.
//
// Fork rows stay excluded on both surfaces because their tokens overlap
// their root session and would double-count.
func TestAnalyticsSubagentScope(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	withTokens := func(rel string, msgs, userMsgs, tokens int) func(*db.Session) {
		return func(s *db.Session) {
			s.StartedAt = new("2024-06-02T10:00:00Z")
			s.EndedAt = new("2024-06-02T11:00:00Z")
			s.MessageCount = msgs
			s.UserMessageCount = userMsgs
			s.RelationshipType = rel
			s.TotalOutputTokens = tokens
			s.HasTotalOutputTokens = true
		}
	}

	// Root session: 10 msgs, multi-turn, 1000 output tokens.
	coretest.InsertSession(t, d.DB, "root", "project-alpha", withTokens("", 10, 3, 1000))
	// Subagent: ONE-SHOT (1 user msg), 400 tokens. Workflow subagents
	// are always one-shot; it must still be counted in aggregates.
	coretest.InsertSession(t, d.DB, "agent-x", "project-alpha",
		withTokens("subagent", 4, 1, 400))
	// Fork: shares the root conversation — excluded everywhere.
	coretest.InsertSession(t, d.DB, "root-fork", "project-alpha",
		withTokens("fork", 6, 1, 600))

	// Default filter excludes one-shot sessions, matching the summary
	// endpoint default. The one-shot subagent must survive this.
	f := baseFilter()
	f.ExcludeOneShot = true
	s := mustSummary(t, d, ctx, f)

	// Summary counts the one-shot subagent; fork stays excluded.
	assert.Equal(t, 1400, s.TotalOutputTokens, "TotalOutputTokens")
	assert.Equal(t, 2, s.TotalSessions, "TotalSessions")
	assert.Equal(t, 14, s.TotalMessages, "TotalMessages")

	// Session-shape is a distribution surface: root only. The subagent
	// is excluded, so the count is 1 (just the root; fork also excluded).
	shape, err := d.GetAnalyticsSessionShape(ctx, f)
	require.NoError(t, err, "GetAnalyticsSessionShape")
	assert.Equal(t, 1, shape.Count, "session-shape stays root-only")

	coretest.InsertSession(t, d.DB, "continuation", "project-alpha", func(s *db.Session) {
		withTokens("continuation", 5, 2, 200)(s)
		s.ParentSessionID = new("root")
	})
	assert.Equal(t, 3, mustSummary(t, d, ctx, f).TotalSessions,
		"summary also counts the parented continuation")
}

func TestAnalyticsModelFilter(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "model-a", "proj", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T09:00:00Z")
		s.EndedAt = new("2024-06-01T10:00:00Z")
		s.MessageCount = 2
		s.Agent = "claude"
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "model-a", Ordinal: 0, Role: "user",
			Content: "q", ContentLength: 1,
			Timestamp: "2024-06-01T09:05:00Z",
			Model:     "claude-3-5-sonnet",
		},
		db.Message{
			SessionID: "model-a", Ordinal: 1, Role: "assistant",
			Content: "a", ContentLength: 1,
			Timestamp: "2024-06-01T09:06:00Z",
			Model:     "claude-3-5-sonnet",
		},
	)

	coretest.InsertSession(t, d.DB, "model-b", "proj", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T11:00:00Z")
		s.EndedAt = new("2024-06-01T12:00:00Z")
		s.MessageCount = 3
		s.Agent = "codex"
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "model-b", Ordinal: 0, Role: "user",
			Content: "q", ContentLength: 1,
			Timestamp: "2024-06-01T11:05:00Z",
			Model:     "gpt-4o",
		},
		db.Message{
			SessionID: "model-b", Ordinal: 1, Role: "assistant",
			Content: "a", ContentLength: 1,
			Timestamp: "2024-06-01T11:06:00Z",
			Model:     "gpt-4o",
		},
		db.Message{
			SessionID: "model-b", Ordinal: 2, Role: "user",
			Content: "follow-up", ContentLength: 9,
			Timestamp: "2024-06-01T11:07:00Z",
			Model:     "gpt-4o",
		},
	)

	f := db.AnalyticsFilter{
		From: "2024-06-01", To: "2024-06-01", Timezone: "UTC",
	}

	t.Run("SingleModel", func(t *testing.T) {
		ff := f
		ff.Model = "gpt-4o"
		s := mustSummary(t, d, ctx, ff)
		assert.Equal(t, 1, s.TotalSessions, "TotalSessions")
		assert.Equal(t, 3, s.TotalMessages, "TotalMessages")
		assert.Equal(t, []string{"gpt-4o"}, s.Models, "Models")
	})

	t.Run("MultiModel", func(t *testing.T) {
		ff := f
		ff.Model = "gpt-4o, claude-3-5-sonnet"
		s := mustSummary(t, d, ctx, ff)
		assert.Equal(t, 2, s.TotalSessions, "TotalSessions")
		assert.Equal(t,
			[]string{"claude-3-5-sonnet", "gpt-4o"},
			s.Models,
			"Models",
		)
	})
}

func TestAnalyticsModelFilterGoTimePath(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "dst-claude", "proj", func(s *db.Session) {
		s.StartedAt = new("2026-03-10T14:00:00Z")
		s.EndedAt = new("2026-03-10T14:30:00Z")
		s.MessageCount = 2
		s.Agent = "claude"
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "dst-claude", Ordinal: 0, Role: "user",
			Content: "q", ContentLength: 1,
			Timestamp: "2026-03-10T14:05:00Z",
			Model:     "claude-3-5-sonnet",
		},
		db.Message{
			SessionID: "dst-claude", Ordinal: 1, Role: "assistant",
			Content: "a", ContentLength: 1,
			Timestamp: "2026-03-10T14:06:00Z",
			Model:     "claude-3-5-sonnet",
		},
	)

	coretest.InsertSession(t, d.DB, "dst-gpt", "proj", func(s *db.Session) {
		s.StartedAt = new("2026-03-05T15:00:00Z")
		s.EndedAt = new("2026-03-05T15:30:00Z")
		s.MessageCount = 2
		s.Agent = "codex"
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "dst-gpt", Ordinal: 0, Role: "user",
			Content: "q", ContentLength: 1,
			Timestamp: "2026-03-05T15:05:00Z",
			Model:     "gpt-4o",
		},
		db.Message{
			SessionID: "dst-gpt", Ordinal: 1, Role: "assistant",
			Content: "a", ContentLength: 1,
			Timestamp: "2026-03-05T15:06:00Z",
			Model:     "gpt-4o",
		},
	)

	hour := 10
	s, err := d.GetAnalyticsSummary(ctx, db.AnalyticsFilter{
		From:     "2026-03-01",
		To:       "2026-03-31",
		Timezone: "America/New_York",
		Model:    "gpt-4o",
		Hour:     &hour,
	})
	require.NoError(t, err, "GetAnalyticsSummary")
	assert.Equal(t, 1, s.TotalSessions, "TotalSessions")
	assert.Equal(t, []string{"gpt-4o"}, s.Models, "Models")
}

func TestAnalyticsSummaryModelFilterCountsOnlyMatchingMessages(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "summary-mixed", "alpha", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T09:00:00Z")
		s.EndedAt = new("2024-06-01T10:00:00Z")
		s.MessageCount = 2
		s.Agent = "mixed"
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "summary-mixed", Ordinal: 0, Role: "assistant",
			Content: "gpt", ContentLength: 3,
			Timestamp: "2024-06-01T09:05:00Z",
			Model:     "gpt-4o",
		},
		db.Message{
			SessionID: "summary-mixed", Ordinal: 1, Role: "assistant",
			Content: "claude", ContentLength: 6,
			Timestamp: "2024-06-01T09:06:00Z",
			Model:     "claude-3-5-sonnet",
		},
	)

	resp := mustSummary(t, d, ctx, db.AnalyticsFilter{
		From: "2024-06-01", To: "2024-06-01", Timezone: "UTC",
		Model: "gpt-4o",
	})
	assert.Equal(t, 1, resp.TotalSessions, "TotalSessions")
	assert.Equal(t, 1, resp.TotalMessages, "TotalMessages")
	assert.Equal(t, []string{"gpt-4o"}, resp.Models, "Models")
	assert.InDelta(t, 1.0, resp.AvgMessages, 0, "AvgMessages")
	assert.Equal(t, 1, resp.MedianMessages, "MedianMessages")
	assert.Equal(t, 1, resp.P90Messages, "P90Messages")
	require.Contains(t, resp.Agents, "mixed")
	assert.Equal(t, 1, resp.Agents["mixed"].Messages, "AgentMessages")
}

func TestAnalyticsSummaryModelsRespectHourFilterSQLiteSQL(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "hour-a", "proj", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T09:00:00Z")
		s.EndedAt = new("2024-06-01T09:30:00Z")
		s.MessageCount = 1
		s.Agent = "claude"
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "hour-a", Ordinal: 0, Role: "user",
			Content: "q", ContentLength: 1,
			Timestamp: "2024-06-01T09:05:00Z",
			Model:     "claude-3-5-sonnet",
		},
	)

	coretest.InsertSession(t, d.DB, "hour-b", "proj", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T10:00:00Z")
		s.EndedAt = new("2024-06-01T10:30:00Z")
		s.MessageCount = 1
		s.Agent = "codex"
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "hour-b", Ordinal: 0, Role: "user",
			Content: "q", ContentLength: 1,
			Timestamp: "2024-06-01T10:05:00Z",
			Model:     "gpt-4o",
		},
	)

	hour := 9
	s := mustSummary(t, d, ctx, db.AnalyticsFilter{
		From: "2024-06-01", To: "2024-06-01", Timezone: "UTC",
		Hour: &hour,
	})
	assert.Equal(t, 1, s.TotalSessions, "TotalSessions")
	assert.Equal(t,
		[]string{"claude-3-5-sonnet"},
		s.Models,
		"Models",
	)
}

func TestAnalyticsSummaryModelsRespectHourFilterGoPath(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "ktm-a", "proj", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T04:15:00Z")
		s.EndedAt = new("2024-06-01T04:45:00Z")
		s.MessageCount = 1
		s.Agent = "claude"
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "ktm-a", Ordinal: 0, Role: "user",
			Content: "q", ContentLength: 1,
			Timestamp: "2024-06-01T04:15:00Z",
			Model:     "claude-3-5-sonnet",
		},
	)

	coretest.InsertSession(t, d.DB, "ktm-b", "proj", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T05:15:00Z")
		s.EndedAt = new("2024-06-01T05:45:00Z")
		s.MessageCount = 1
		s.Agent = "codex"
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "ktm-b", Ordinal: 0, Role: "user",
			Content: "q", ContentLength: 1,
			Timestamp: "2024-06-01T05:15:00Z",
			Model:     "gpt-4o",
		},
	)

	hour := 10
	s := mustSummary(t, d, ctx, db.AnalyticsFilter{
		From: "2024-06-01", To: "2024-06-01",
		Timezone: "Asia/Kathmandu",
		Hour:     &hour,
	})
	assert.Equal(t, 1, s.TotalSessions, "TotalSessions")
	assert.Equal(t,
		[]string{"claude-3-5-sonnet"},
		s.Models,
		"Models",
	)
}

func TestAnalyticsSummaryModelsUseMatchingHourRowsOnly(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "summary-hour-mixed", "proj", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T09:00:00Z")
		s.EndedAt = new("2024-06-01T10:30:00Z")
		s.MessageCount = 2
		s.Agent = "mixed"
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "summary-hour-mixed", Ordinal: 0, Role: "assistant",
			Content: "gpt", ContentLength: 3,
			Timestamp: "2024-06-01T09:05:00Z",
			Model:     "gpt-4o",
		},
		db.Message{
			SessionID: "summary-hour-mixed", Ordinal: 1, Role: "assistant",
			Content: "claude", ContentLength: 6,
			Timestamp: "2024-06-01T10:05:00Z",
			Model:     "claude-3-5-sonnet",
		},
	)

	hour := 9
	resp := mustSummary(t, d, ctx, db.AnalyticsFilter{
		From: "2024-06-01", To: "2024-06-01", Timezone: "UTC",
		Hour: &hour,
	})
	assert.Equal(t, 1, resp.TotalSessions, "TotalSessions")
	assert.Equal(t, []string{"gpt-4o"}, resp.Models, "Models")
}

func TestAnalyticsFilterMachineMultiSelect(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	for _, sess := range []struct {
		id      string
		machine string
	}{
		{"machine-a", "laptop"},
		{"machine-b", "server"},
		{"machine-c", "desktop"},
	} {
		coretest.InsertSession(t, d.DB, sess.id, "project", func(s *db.Session) {
			s.Machine = sess.machine
			s.StartedAt = new("2024-06-01T09:00:00Z")
			s.EndedAt = new("2024-06-01T10:00:00Z")
			s.MessageCount = 4
		})
	}

	f := baseFilter()
	f.Machine = "laptop,server"
	s := mustSummary(t, d, ctx, f)
	require.Equal(t, 2, s.TotalSessions, "TotalSessions")
}

// TestAnalyticsFilterAgentMultiSelectTrimsWhitespace guards backend
// parity: a comma-separated agent filter with surrounding spaces must
// match every listed agent, the same way the PostgreSQL and ClickHouse
// analytics paths trim CSV values. Before the fix the SQLite path split
// on "," without trimming, so "claude, codex" matched only claude.
func TestAnalyticsFilterAgentMultiSelectTrimsWhitespace(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	for _, sess := range []struct {
		id    string
		agent string
	}{
		{"agent-a", "claude"},
		{"agent-b", "codex"},
		{"agent-c", "gemini"},
	} {
		coretest.InsertSession(t, d.DB, sess.id, "project", func(s *db.Session) {
			s.Agent = sess.agent
			s.StartedAt = new("2024-06-01T09:00:00Z")
			s.EndedAt = new("2024-06-01T10:00:00Z")
			s.MessageCount = 4
		})
	}

	f := baseFilter()
	f.Agent = "claude, codex"
	s := mustSummary(t, d, ctx, f)
	require.Equal(t, 2, s.TotalSessions, "TotalSessions")
}

func TestGetAnalyticsActivity(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	stats := seedAnalyticsData(t, d)

	t.Run("DayGranularity", func(t *testing.T) {
		resp := mustActivity(t, d, ctx, baseFilter(), "day")
		assert.Equal(t, "day", resp.Granularity, "Granularity")
		require.Len(t, resp.Series, stats.ActiveDays, "len(Series)")
		// Day 1: 2 sessions (a1, a2)
		assert.Equal(t, 2, resp.Series[0].Sessions, "Day1 sessions")
	})

	t.Run("WeekGranularity", func(t *testing.T) {
		resp := mustActivity(t, d, ctx, baseFilter(), "week")
		// 2024-06-01 is Saturday, 2024-06-03 is Monday
		// So we expect 2 weeks: week of May 27 and week of Jun 3
		assert.Len(t, resp.Series, 2, "len(Series)")
	})

	t.Run("MonthGranularity", func(t *testing.T) {
		resp := mustActivity(t, d, ctx, baseFilter(), "month")
		assert.Len(t, resp.Series, 1, "len(Series)")
		assert.Equal(t, stats.TotalSessions, resp.Series[0].Sessions, "month sessions")
	})

	t.Run("HasRoleCounts", func(t *testing.T) {
		resp := mustActivity(t, d, ctx, baseFilter(), "day")
		totalUser := 0
		totalAsst := 0
		for _, e := range resp.Series {
			totalUser += e.UserMessages
			totalAsst += e.AssistantMessages
		}
		assert.Equal(t, stats.TotalMessages, totalUser+totalAsst, "total messages")
		assert.Equal(t, stats.TotalUserMessages, totalUser, "total user messages")
		assert.Equal(t, stats.TotalAssistantMessages, totalAsst, "total assistant messages")
	})
}

func TestGetAnalyticsActivityModelFilter(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "activity-a", "proj", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T09:00:00Z")
		s.EndedAt = new("2024-06-01T09:30:00Z")
		s.MessageCount = 2
		s.UserMessageCount = 1
		s.Agent = "claude"
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "activity-a", Ordinal: 0, Role: "user",
			Content: "q", ContentLength: 1,
			Timestamp: "2024-06-01T09:00:00Z",
			Model:     "claude-3-5-sonnet",
		},
		db.Message{
			SessionID: "activity-a", Ordinal: 1, Role: "assistant",
			Content: "a", ContentLength: 1,
			Timestamp: "2024-06-01T09:01:00Z",
			Model:     "claude-3-5-sonnet",
		},
	)

	coretest.InsertSession(t, d.DB, "activity-b", "proj", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T10:00:00Z")
		s.EndedAt = new("2024-06-01T10:30:00Z")
		s.MessageCount = 2
		s.UserMessageCount = 1
		s.Agent = "codex"
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "activity-b", Ordinal: 0, Role: "user",
			Content: "q", ContentLength: 1,
			Timestamp: "2024-06-01T10:00:00Z",
			Model:     "gpt-4o",
		},
		db.Message{
			SessionID: "activity-b", Ordinal: 1, Role: "assistant",
			Content: "a", ContentLength: 1,
			Timestamp: "2024-06-01T10:01:00Z",
			Model:     "gpt-4o",
		},
	)

	resp := mustActivity(t, d, ctx, db.AnalyticsFilter{
		From: "2024-06-01", To: "2024-06-01", Timezone: "UTC",
		Model: "gpt-4o",
	}, "day")
	require.Len(t, resp.Series, 1, "len(Series)")
	assert.Equal(t, 1, resp.Series[0].Sessions, "Sessions")
	assert.Equal(t, 2, resp.Series[0].Messages, "Messages")
}

func TestGetAnalyticsActivityModelFilterCountsOnlyMatchingMessages(
	t *testing.T,
) {
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "activity-mixed", "proj", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T09:00:00Z")
		s.EndedAt = new("2024-06-01T09:30:00Z")
		s.MessageCount = 2
		s.UserMessageCount = 1
		s.Agent = "claude"
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "activity-mixed", Ordinal: 0, Role: "user",
			Content: "q", ContentLength: 1,
			Timestamp: "2024-06-01T09:00:00Z",
			Model:     "gpt-4o",
		},
		db.Message{
			SessionID: "activity-mixed", Ordinal: 1, Role: "assistant",
			Content: "a", ContentLength: 1,
			Timestamp: "2024-06-01T09:05:00Z",
			Model:     "claude-3-5-sonnet",
		},
	)

	resp := mustActivity(t, d, ctx, db.AnalyticsFilter{
		From: "2024-06-01", To: "2024-06-01", Timezone: "UTC",
		Model: "gpt-4o",
	}, "day")
	require.Len(t, resp.Series, 1, "len(Series)")
	assert.Equal(t, 1, resp.Series[0].Sessions, "Sessions")
	assert.Equal(t, 1, resp.Series[0].Messages, "Messages")
	assert.Equal(t, 1, resp.Series[0].UserMessages, "UserMessages")
	assert.Equal(t, 0, resp.Series[0].AssistantMessages,
		"AssistantMessages")
}

func TestGetAnalyticsActivityModelFilterKeepsNullTimestampSessionsWithoutTimeFilter(
	t *testing.T,
) {
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "activity-null-ts", "proj", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T09:00:00Z")
		s.EndedAt = new("2024-06-01T09:30:00Z")
		s.MessageCount = 2
		s.UserMessageCount = 1
		s.Agent = "gpt"
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "activity-null-ts", Ordinal: 0, Role: "user",
			Content: "q", ContentLength: 1,
			Timestamp: "2024-06-01T09:00:00Z",
			Model:     "",
		},
		db.Message{
			SessionID: "activity-null-ts", Ordinal: 1, Role: "assistant",
			Content: "a", ContentLength: 1,
			Model: "gpt-4o",
		},
	)

	resp := mustActivity(t, d, ctx, db.AnalyticsFilter{
		From: "2024-06-01", To: "2024-06-01", Timezone: "UTC",
		Model: "gpt-4o",
	}, "day")
	require.Len(t, resp.Series, 1, "len(Series)")
	assert.Equal(t, 1, resp.Series[0].Sessions, "Sessions")
	assert.Equal(t, 2, resp.Series[0].Messages, "Messages")
	assert.Equal(t, 1, resp.Series[0].UserMessages, "UserMessages")
	assert.Equal(t, 1, resp.Series[0].AssistantMessages,
		"AssistantMessages")
}

func TestGetAnalyticsActivityModelAndHourFilterUseSameMessage(
	t *testing.T,
) {
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "activity-time", "proj", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T09:00:00Z")
		s.EndedAt = new("2024-06-01T10:30:00Z")
		s.MessageCount = 2
		s.UserMessageCount = 1
		s.Agent = "claude"
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "activity-time", Ordinal: 0, Role: "user",
			Content: "q", ContentLength: 1,
			Timestamp: "2024-06-01T09:00:00Z",
			Model:     "gpt-4o",
		},
		db.Message{
			SessionID: "activity-time", Ordinal: 1, Role: "assistant",
			Content: "a", ContentLength: 1,
			Timestamp: "2024-06-01T10:00:00Z",
			Model:     "claude-3-5-sonnet",
		},
	)

	hour := 10
	resp := mustActivity(t, d, ctx, db.AnalyticsFilter{
		From: "2024-06-01", To: "2024-06-01", Timezone: "UTC",
		Model: "gpt-4o", Hour: &hour,
	}, "day")
	assert.Empty(t, resp.Series, "Series")
}

func TestGetAnalyticsActivityModelAndHourFilterKeepsPairedUserTurn(
	t *testing.T,
) {
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "activity-paired-hour", "proj", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T09:00:00Z")
		s.EndedAt = new("2024-06-01T10:30:00Z")
		s.MessageCount = 2
		s.UserMessageCount = 1
		s.Agent = "claude"
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "activity-paired-hour", Ordinal: 0, Role: "user",
			Content: "q", ContentLength: 1,
			Timestamp: "2024-06-01T09:00:00Z",
			// Empty model: paired with the gpt-4o assistant at 10:00. Filtering
			// by hour 9 must keep the session via this paired user turn, even
			// though the model-bearing assistant sits in hour 10.
		},
		db.Message{
			SessionID: "activity-paired-hour", Ordinal: 1, Role: "assistant",
			Content: "a", ContentLength: 1,
			Timestamp: "2024-06-01T10:00:00Z",
			Model:     "gpt-4o",
		},
	)

	hour := 9
	resp := mustActivity(t, d, ctx, db.AnalyticsFilter{
		From: "2024-06-01", To: "2024-06-01", Timezone: "UTC",
		Model: "gpt-4o", Hour: &hour,
	}, "day")
	require.Len(t, resp.Series, 1, "len(Series)")
	assert.Equal(t, 1, resp.Series[0].Sessions, "Sessions")
	assert.Equal(t, 1, resp.Series[0].Messages, "Messages")
	assert.Equal(t, 1, resp.Series[0].UserMessages, "UserMessages")
	assert.Equal(t, 0, resp.Series[0].AssistantMessages,
		"AssistantMessages")
}

func TestGetAnalyticsHeatmapSessionsModelAndHourFilterKeepsPairedUserTurn(
	t *testing.T,
) {
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "heatmap-sessions-paired", "proj", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T09:00:00Z")
		s.EndedAt = new("2024-06-01T10:30:00Z")
		s.MessageCount = 2
		s.UserMessageCount = 1
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "heatmap-sessions-paired", Ordinal: 0, Role: "user",
			Content: "q", ContentLength: 1,
			Timestamp: "2024-06-01T09:00:00Z",
		},
		db.Message{
			SessionID: "heatmap-sessions-paired", Ordinal: 1,
			Role: "assistant", Content: "a", ContentLength: 1,
			Timestamp: "2024-06-01T10:00:00Z",
			Model:     "gpt-4o",
		},
	)

	// Empty-model user turn at hour 9 paired with a gpt-4o assistant at hour
	// 10. The sessions heatmap must keep the session via the paired user turn.
	hour := 9
	resp := mustHeatmap(t, d, ctx, db.AnalyticsFilter{
		From: "2024-06-01", To: "2024-06-01", Timezone: "UTC",
		Model: "gpt-4o", Hour: &hour,
	}, "sessions")
	require.Len(t, resp.Entries, 1, "len(Entries)")
	assert.Equal(t, 1, resp.Entries[0].Value, "Value")
}

func TestGetAnalyticsTopSessionsDurationModelAndHourFilterKeepsPairedUserTurn(
	t *testing.T,
) {
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "top-duration-paired", "proj", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T09:00:00Z")
		s.EndedAt = new("2024-06-01T10:00:00Z")
		s.MessageCount = 2
		s.UserMessageCount = 1
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "top-duration-paired", Ordinal: 0, Role: "user",
			Content: "q", ContentLength: 1,
			Timestamp: "2024-06-01T09:00:00Z",
		},
		db.Message{
			SessionID: "top-duration-paired", Ordinal: 1, Role: "assistant",
			Content: "a", ContentLength: 1,
			Timestamp: "2024-06-01T10:00:00Z",
			Model:     "gpt-4o",
		},
	)

	// Empty-model user turn at hour 9 paired with a gpt-4o assistant at hour
	// 10. Ranking by duration under the gpt-4o + hour-9 filter must keep the
	// session via the paired user turn.
	hour := 9
	resp, err := d.GetAnalyticsTopSessions(ctx, db.AnalyticsFilter{
		From: "2024-06-01", To: "2024-06-01", Timezone: "UTC",
		Model: "gpt-4o", Hour: &hour,
	}, "duration")
	require.NoError(t, err, "GetAnalyticsTopSessions")
	require.Len(t, resp.Sessions, 1, "len(Sessions)")
	assert.Equal(t, "top-duration-paired", resp.Sessions[0].ID, "ID")
}

func TestGetAnalyticsActivityModelAndHourFilterCountsOnlyMatchingHourRows(
	t *testing.T,
) {
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "activity-hour-gpt", "proj", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T09:00:00Z")
		s.EndedAt = new("2024-06-01T10:30:00Z")
		s.MessageCount = 2
		s.UserMessageCount = 0
		s.Agent = "claude"
	})

	m1 := coretest.AsstMsgAt("activity-hour-gpt", 0, "[Read: a.go]", "2024-06-01T09:00:00Z")
	m1.Model = "gpt-4o"
	m1.HasToolUse = true
	m1.ToolCalls = []db.ToolCall{
		{SessionID: "activity-hour-gpt", ToolName: "Read", Category: "Read"},
		{SessionID: "activity-hour-gpt", ToolName: "Bash", Category: "Bash"},
	}

	m2 := coretest.AsstMsgAt("activity-hour-gpt", 1, "[Grep: b.go]", "2024-06-01T10:00:00Z")
	m2.Model = "gpt-4o"
	m2.HasToolUse = true
	m2.ToolCalls = []db.ToolCall{
		{SessionID: "activity-hour-gpt", ToolName: "Grep", Category: "Grep"},
	}

	coretest.InsertMessages(t, d.DB, m1, m2)

	hour := 10
	resp := mustActivity(t, d, ctx, db.AnalyticsFilter{
		From: "2024-06-01", To: "2024-06-01", Timezone: "UTC",
		Model: "gpt-4o", Hour: &hour,
	}, "day")
	require.Len(t, resp.Series, 1, "len(Series)")
	assert.Equal(t, 1, resp.Series[0].Sessions, "Sessions")
	assert.Equal(t, 1, resp.Series[0].Messages, "Messages")
	assert.Equal(t, 1, resp.Series[0].AssistantMessages,
		"AssistantMessages")
	assert.Equal(t, 1, resp.Series[0].ToolCalls, "ToolCalls")
}

func TestGetAnalyticsHeatmap(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	stats := seedAnalyticsData(t, d)

	t.Run("MessageMetric", func(t *testing.T) {
		resp := mustHeatmap(t, d, ctx, baseFilter(), "messages")
		assert.Equal(t, "messages", resp.Metric, "Metric")
		// 3 days in range: Jun 1, 2, 3
		require.Len(t, resp.Entries, stats.ActiveDays, "len(Entries)")

		totalMessages := 0
		for _, e := range resp.Entries {
			totalMessages += e.Value
		}
		assert.Equal(t, stats.TotalMessages, totalMessages, "total messages across heatmap")

		// Jun 1: 10+20=30, Jun 2: 30+15=45, Jun 3: 5
		assert.Equal(t, 30, resp.Entries[0].Value, "Jun1 value")
		assert.Equal(t, 45, resp.Entries[1].Value, "Jun2 value")
		assert.Equal(t, 5, resp.Entries[2].Value, "Jun3 value")
	})

	t.Run("SessionMetric", func(t *testing.T) {
		resp := mustHeatmap(t, d, ctx, baseFilter(), "sessions")
		assert.Equal(t, "sessions", resp.Metric, "Metric")

		totalSessions := 0
		for _, e := range resp.Entries {
			totalSessions += e.Value
		}
		assert.Equal(t, stats.TotalSessions, totalSessions, "total sessions across heatmap")

		// Jun 1: 2, Jun 2: 2, Jun 3: 1
		assert.Equal(t, 2, resp.Entries[0].Value, "Jun1 sessions")
	})

	t.Run("OutputTokensNoReporting", func(t *testing.T) {
		// When no sessions report token coverage, the
		// output_tokens heatmap must return empty entries
		// rather than a zero-filled date grid.
		resp := mustHeatmap(
			t, d, ctx, baseFilter(), "output_tokens",
		)
		assert.Equal(t, "output_tokens", resp.Metric, "Metric")
		assert.Empty(t, resp.Entries,
			"len(Entries) want 0 (no sessions report token coverage)")
	})
}

func TestGetAnalyticsSummaryModelFilterUsesFilteredOutputTokens(
	t *testing.T,
) {
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "summary-output-mixed", "alpha", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T10:00:00Z")
		s.EndedAt = new("2024-06-01T10:30:00Z")
		s.MessageCount = 2
		s.Agent = "mixed"
		s.TotalOutputTokens = 111
		s.HasTotalOutputTokens = true
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "summary-output-mixed", Ordinal: 0, Role: "assistant",
			Content: "gpt", ContentLength: 3,
			Timestamp: "2024-06-01T10:00:00Z",
			Model:     "gpt-4o", OutputTokens: 11, HasOutputTokens: true,
		},
		db.Message{
			SessionID: "summary-output-mixed", Ordinal: 1, Role: "assistant",
			Content: "claude", ContentLength: 6,
			Timestamp:    "2024-06-01T10:05:00Z",
			Model:        "claude-3-5-sonnet",
			OutputTokens: 100, HasOutputTokens: true,
		},
	)

	coretest.InsertSession(t, d.DB, "summary-output-uncovered", "alpha", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T10:40:00Z")
		s.EndedAt = new("2024-06-01T11:00:00Z")
		s.MessageCount = 2
		s.Agent = "mixed"
		s.TotalOutputTokens = 90
		s.HasTotalOutputTokens = true
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "summary-output-uncovered", Ordinal: 0,
			Role:    "assistant",
			Content: "gpt", ContentLength: 3,
			Timestamp: "2024-06-01T10:40:00Z",
			Model:     "gpt-4o",
		},
		db.Message{
			SessionID: "summary-output-uncovered", Ordinal: 1,
			Role:    "assistant",
			Content: "claude", ContentLength: 6,
			Timestamp:    "2024-06-01T10:45:00Z",
			Model:        "claude-3-5-sonnet",
			OutputTokens: 90, HasOutputTokens: true,
		},
	)

	hour := 10
	resp := mustSummary(t, d, ctx, db.AnalyticsFilter{
		From: "2024-06-01", To: "2024-06-01", Timezone: "UTC",
		Model: "gpt-4o", Hour: &hour,
	})
	assert.Equal(t, 2, resp.TotalSessions, "TotalSessions")
	assert.Equal(t, 2, resp.TotalMessages, "TotalMessages")
	assert.Equal(t, []string{"gpt-4o"}, resp.Models, "Models")
	assert.Equal(t, 11, resp.TotalOutputTokens, "TotalOutputTokens")
	assert.Equal(t, 1, resp.TokenReportingSessions, "TokenReportingSessions")
}

func TestGetAnalyticsHeatmapModelFilterUsesFilteredOutputTokens(
	t *testing.T,
) {
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "heatmap-output-mixed", "alpha", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T10:00:00Z")
		s.EndedAt = new("2024-06-01T10:30:00Z")
		s.MessageCount = 2
		s.Agent = "mixed"
		s.TotalOutputTokens = 111
		s.HasTotalOutputTokens = true
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "heatmap-output-mixed", Ordinal: 0,
			Role:    "assistant",
			Content: "gpt", ContentLength: 3,
			Timestamp: "2024-06-01T10:00:00Z",
			Model:     "gpt-4o", OutputTokens: 11, HasOutputTokens: true,
		},
		db.Message{
			SessionID: "heatmap-output-mixed", Ordinal: 1,
			Role:    "assistant",
			Content: "claude", ContentLength: 6,
			Timestamp:    "2024-06-01T10:05:00Z",
			Model:        "claude-3-5-sonnet",
			OutputTokens: 100, HasOutputTokens: true,
		},
	)

	coretest.InsertSession(t, d.DB, "heatmap-output-uncovered", "alpha", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T10:40:00Z")
		s.EndedAt = new("2024-06-01T11:00:00Z")
		s.MessageCount = 2
		s.Agent = "mixed"
		s.TotalOutputTokens = 90
		s.HasTotalOutputTokens = true
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "heatmap-output-uncovered", Ordinal: 0,
			Role:    "assistant",
			Content: "gpt", ContentLength: 3,
			Timestamp: "2024-06-01T10:40:00Z",
			Model:     "gpt-4o",
		},
		db.Message{
			SessionID: "heatmap-output-uncovered", Ordinal: 1,
			Role:    "assistant",
			Content: "claude", ContentLength: 6,
			Timestamp:    "2024-06-01T10:45:00Z",
			Model:        "claude-3-5-sonnet",
			OutputTokens: 90, HasOutputTokens: true,
		},
	)

	hour := 10
	resp := mustHeatmap(t, d, ctx, db.AnalyticsFilter{
		From: "2024-06-01", To: "2024-06-01", Timezone: "UTC",
		Model: "gpt-4o", Hour: &hour,
	}, "output_tokens")
	require.Len(t, resp.Entries, 1, "len(Entries)")
	assert.Equal(t, 11, resp.Entries[0].Value, "Value")
}

func TestGetAnalyticsProjects(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	stats := seedAnalyticsData(t, d)

	t.Run("FullRange", func(t *testing.T) {
		resp := mustProjects(t, d, ctx, baseFilter())
		require.Len(t, resp.Projects, stats.ActiveProjects, "len(Projects)")

		totalMessages := 0
		for _, p := range resp.Projects {
			totalMessages += p.Messages
		}
		assert.Equal(t, stats.TotalMessages, totalMessages, "total messages across projects")

		// Sorted by message count desc: beta (45) > alpha (35)
		assert.Equal(t, "project-beta", resp.Projects[0].Name, "first project")
		assert.Equal(t, 45, resp.Projects[0].Messages, "beta messages")
		assert.Equal(t, "project-alpha", resp.Projects[1].Name, "second project")
		assert.Equal(t, 3, resp.Projects[1].Sessions, "alpha sessions")
	})

	t.Run("AgentBreakdown", func(t *testing.T) {
		resp := mustProjects(t, d, ctx, baseFilter())
		alpha := resp.Projects[1]
		assert.Equal(t, 2, alpha.Agents["claude"], "alpha claude")
		assert.Equal(t, 1, alpha.Agents["codex"], "alpha codex")
	})

	t.Run("MedianMessages", func(t *testing.T) {
		resp := mustProjects(t, d, ctx, baseFilter())
		// Alpha counts sorted: [5, 10, 20], median = 10
		alpha := resp.Projects[1]
		assert.Equal(t, 10, alpha.MedianMessages, "alpha median")
	})

	t.Run("EmptyRange", func(t *testing.T) {
		resp := mustProjects(t, d, ctx, emptyFilter())
		assert.Empty(t, resp.Projects, "len(Projects)")
	})
}

func TestGetAnalyticsProjectsModelFilterCountsOnlyMatchingMessages(
	t *testing.T,
) {
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "projects-mixed", "alpha", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T09:00:00Z")
		s.EndedAt = new("2024-06-01T10:00:00Z")
		s.MessageCount = 2
		s.Agent = "mixed"
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "projects-mixed", Ordinal: 0, Role: "assistant",
			Content: "gpt", ContentLength: 3,
			Timestamp: "2024-06-01T09:05:00Z",
			Model:     "gpt-4o",
		},
		db.Message{
			SessionID: "projects-mixed", Ordinal: 1, Role: "assistant",
			Content: "claude", ContentLength: 6,
			Timestamp: "2024-06-01T09:06:00Z",
			Model:     "claude-3-5-sonnet",
		},
	)

	resp, err := d.GetAnalyticsProjects(ctx, db.AnalyticsFilter{
		From: "2024-06-01", To: "2024-06-01", Timezone: "UTC",
		Model: "gpt-4o",
	})
	require.NoError(t, err, "GetAnalyticsProjects")
	require.Len(t, resp.Projects, 1, "len(Projects)")
	assert.Equal(t, 1, resp.Projects[0].Messages, "Messages")
	assert.InDelta(t, 1.0, resp.Projects[0].AvgMessages, 0, "AvgMessages")
	assert.Equal(t, 1, resp.Projects[0].MedianMessages, "MedianMessages")
	assert.InDelta(t, 1.0, resp.Projects[0].DailyTrend, 0, "DailyTrend")
}

func TestGetAnalyticsHeatmapModelFilterCountsOnlyMatchingMessages(
	t *testing.T,
) {
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "heatmap-mixed", "alpha", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T09:00:00Z")
		s.EndedAt = new("2024-06-01T10:00:00Z")
		s.MessageCount = 2
		s.Agent = "mixed"
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "heatmap-mixed", Ordinal: 0, Role: "assistant",
			Content: "gpt", ContentLength: 3,
			Timestamp: "2024-06-01T09:05:00Z",
			Model:     "gpt-4o",
		},
		db.Message{
			SessionID: "heatmap-mixed", Ordinal: 1, Role: "assistant",
			Content: "claude", ContentLength: 6,
			Timestamp: "2024-06-01T09:06:00Z",
			Model:     "claude-3-5-sonnet",
		},
	)

	resp := mustHeatmap(t, d, ctx, db.AnalyticsFilter{
		From: "2024-06-01", To: "2024-06-01", Timezone: "UTC",
		Model: "gpt-4o",
	}, "messages")
	require.Len(t, resp.Entries, 1, "len(Entries)")
	assert.Equal(t, 1, resp.Entries[0].Value, "Value")
}

func TestMedianInt(t *testing.T) {
	tests := []struct {
		name   string
		sorted []int
		want   int
	}{
		{"Empty", []int{}, 0},
		{"Single", []int{5}, 5},
		{"OddCount", []int{1, 3, 7}, 3},
		{"EvenCount", []int{1, 3, 7, 9}, 5},
		{"EvenCountTwo", []int{10, 20}, 15},
		{"EvenCountFour", []int{2, 4, 6, 8}, 5},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := MedianInt(tt.sorted, len(tt.sorted))
			assert.Equal(t, tt.want, got,
				"MedianInt(%v)", tt.sorted)
		})
	}
}

func TestMostActiveTieBreak(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	// Two projects with equal message counts
	coretest.InsertSession(t, d.DB, "t1", "zebra", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T09:00:00Z")
		s.MessageCount = 20
		s.Agent = "claude"
	})
	coretest.InsertSession(t, d.DB, "t2", "alpha", func(s *db.Session) {
		s.StartedAt = new(coretest.TsMidYear)
		s.MessageCount = 20
		s.Agent = "claude"
	})

	f := db.AnalyticsFilter{
		From:     "2024-06-01",
		To:       "2024-06-01",
		Timezone: "UTC",
	}
	s := mustSummary(t, d, ctx, f)

	// Alphabetically, "alpha" < "zebra"
	assert.Equal(t, "alpha", s.MostActive,
		"MostActive want alphabetically first (alpha)")
}

func TestEvenCountMedianInSummary(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	// 4 sessions: message counts [5, 10, 20, 30]
	for i, mc := range []int{10, 30, 5, 20} {
		id := fmt.Sprintf("e%d", i)
		coretest.InsertSession(t, d.DB, id, "proj", func(s *db.Session) {
			ts := fmt.Sprintf("2024-06-01T%02d:00:00Z", i+9)
			s.StartedAt = &ts
			s.MessageCount = mc
			s.Agent = "claude"
		})
	}

	f := db.AnalyticsFilter{
		From:     "2024-06-01",
		To:       "2024-06-01",
		Timezone: "UTC",
	}
	s := mustSummary(t, d, ctx, f)

	// Sorted: [5, 10, 20, 30] → median = (10+20)/2 = 15
	assert.Equal(t, 15, s.MedianMessages, "MedianMessages")
}

func TestAnalyticsTimezone(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()

	// Session at 2024-06-01T23:00:00Z = 2024-06-02 in UTC+5
	coretest.InsertSession(t, d.DB, "tz1", "tz-project", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T23:00:00Z")
		s.MessageCount = 10
		s.Agent = "claude"
	})
	coretest.InsertMessages(t, d.DB, coretest.UserMsg("tz1", 0, "late night"))

	t.Run("UTCBucket", func(t *testing.T) {
		f := db.AnalyticsFilter{
			From:     "2024-06-01",
			To:       "2024-06-02",
			Timezone: "UTC",
		}
		resp := mustHeatmap(t, d, ctx, f, "messages")
		// In UTC, this is Jun 1
		assert.Equal(t, 10, resp.Entries[0].Value, "Jun1 UTC value")
		assert.Equal(t, 0, resp.Entries[1].Value, "Jun2 UTC value")
	})

	t.Run("PlusFiveBucket", func(t *testing.T) {
		f := db.AnalyticsFilter{
			From:     "2024-06-01",
			To:       "2024-06-02",
			Timezone: "Asia/Karachi", // UTC+5
		}
		resp := mustHeatmap(t, d, ctx, f, "messages")
		// In UTC+5, 23:00Z = 04:00 Jun 2
		assert.Equal(t, 0, resp.Entries[0].Value, "Jun1 PKT value")
		assert.Equal(t, 10, resp.Entries[1].Value, "Jun2 PKT value")
	})
}

func TestAnalyticsCanceledContext(t *testing.T) {
	d := testDB(t)
	ctx := coretest.CanceledCtx()

	f := baseFilter()

	tests := []struct {
		name string
		fn   func() error
	}{
		{"Summary", func() error {
			_, err := d.GetAnalyticsSummary(ctx, f)
			return err
		}},
		{"Activity", func() error {
			_, err := d.GetAnalyticsActivity(ctx, f, "day")
			return err
		}},
		{"Heatmap", func() error {
			_, err := d.GetAnalyticsHeatmap(ctx, f, "messages")
			return err
		}},
		{"Projects", func() error {
			_, err := d.GetAnalyticsProjects(ctx, f)
			return err
		}},
		{"HourOfWeek", func() error {
			_, err := d.GetAnalyticsHourOfWeek(ctx, f)
			return err
		}},
		{"SessionShape", func() error {
			_, err := d.GetAnalyticsSessionShape(ctx, f)
			return err
		}},
		{"Velocity", func() error {
			_, err := d.GetAnalyticsVelocity(ctx, f)
			return err
		}},
		{"Tools", func() error {
			_, err := d.GetAnalyticsTools(ctx, f)
			return err
		}},
		{"TopSessions", func() error {
			_, err := d.GetAnalyticsTopSessions(
				ctx, f, "messages",
			)
			return err
		}},
		{"Signals", func() error {
			_, err := d.GetAnalyticsSignals(ctx, f)
			return err
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			coretest.RequireCanceledErr(t, tt.fn())
		})
	}
}

func TestConcentrationTopProject(t *testing.T) {
	ctx := t.Context()

	t.Run("OneProject", func(t *testing.T) {
		d := testDB(t)
		coretest.InsertSession(t, d.DB, "c1", "solo", func(s *db.Session) {
			s.StartedAt = new("2024-06-01T09:00:00Z")
			s.MessageCount = 50
			s.Agent = "claude"
		})
		f := db.AnalyticsFilter{
			From:     "2024-06-01",
			To:       "2024-06-01",
			Timezone: "UTC",
		}
		s := mustSummary(t, d, ctx, f)
		assert.InDelta(t, 1.0, s.Concentration, 0, "Concentration")
	})

	t.Run("TwoProjects", func(t *testing.T) {
		d := testDB(t)
		coretest.InsertSession(t, d.DB, "c1", "alpha", func(s *db.Session) {
			s.StartedAt = new("2024-06-01T09:00:00Z")
			s.MessageCount = 35
			s.Agent = "claude"
		})
		coretest.InsertSession(t, d.DB, "c2", "beta", func(s *db.Session) {
			s.StartedAt = new("2024-06-01T10:00:00Z")
			s.MessageCount = 45
			s.Agent = "claude"
		})
		f := db.AnalyticsFilter{
			From:     "2024-06-01",
			To:       "2024-06-01",
			Timezone: "UTC",
		}
		s := mustSummary(t, d, ctx, f)
		assert.Equal(t, "beta", s.MostActive)
		assert.InDelta(t, 0.563, s.Concentration, 0, "Concentration")
	})

	t.Run("FourProjects", func(t *testing.T) {
		d := testDB(t)
		for i, tc := range []struct {
			proj string
			msgs int
		}{
			{"p1", 40}, {"p2", 30}, {"p3", 20}, {"p4", 10},
		} {
			id := fmt.Sprintf("c%d", i)
			coretest.InsertSession(t, d.DB, id, tc.proj, func(s *db.Session) {
				ts := fmt.Sprintf(
					"2024-06-01T%02d:00:00Z", i+9,
				)
				s.StartedAt = &ts
				s.MessageCount = tc.msgs
				s.Agent = "claude"
			})
		}
		f := db.AnalyticsFilter{
			From:     "2024-06-01",
			To:       "2024-06-01",
			Timezone: "UTC",
		}
		s := mustSummary(t, d, ctx, f)
		assert.Equal(t, "p1", s.MostActive)
		assert.InDelta(t, 0.4, s.Concentration, 0, "Concentration")
	})
}

func TestGetAnalyticsHourOfWeek(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()

	t.Run("EmptyDB", func(t *testing.T) {
		resp, err := d.GetAnalyticsHourOfWeek(ctx, baseFilter())
		require.NoError(t, err, "GetAnalyticsHourOfWeek")
		assert.Len(t, resp.Cells, 168, "len(Cells)")
		for _, c := range resp.Cells {
			assert.Equal(t, 0, c.Messages,
				"day=%d hour=%d messages",
				c.DayOfWeek, c.Hour)
		}
	})

	// Seed sessions with known UTC times:
	// 2024-06-01 is Saturday, 09:00 UTC
	coretest.InsertSession(t, d.DB, "hw1", "proj", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T09:00:00Z")
		s.MessageCount = 2
		s.Agent = "claude"
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "hw1", Ordinal: 0, Role: "user",
			Content: "hi", ContentLength: 2,
			Timestamp: "2024-06-01T09:00:00Z",
		},
		db.Message{
			SessionID: "hw1", Ordinal: 1, Role: "assistant",
			Content: "hello", ContentLength: 5,
			Timestamp: "2024-06-01T09:30:00Z",
		},
	)

	// 23:00 UTC on a Saturday
	coretest.InsertSession(t, d.DB, "hw2", "proj", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T23:00:00Z")
		s.MessageCount = 1
		s.Agent = "claude"
	})
	coretest.InsertMessages(t, d.DB, db.Message{
		SessionID: "hw2", Ordinal: 0, Role: "user",
		Content: "late", ContentLength: 4,
		Timestamp: "2024-06-01T23:00:00Z",
	})

	t.Run("UTCBucketing", func(t *testing.T) {
		resp, err := d.GetAnalyticsHourOfWeek(ctx, baseFilter())
		require.NoError(t, err, "GetAnalyticsHourOfWeek")
		// Saturday = ISO day 5 (Mon=0)
		// hour 9: 2 messages (user@09:00 + assistant@09:30)
		satH9 := findHOWCell(resp.Cells, 5, 9)
		assert.Equal(t, 2, satH9, "Sat 09:xx")
		satH23 := findHOWCell(resp.Cells, 5, 23)
		assert.Equal(t, 1, satH23, "Sat 23:00")
	})

	t.Run("TimezoneShift", func(t *testing.T) {
		f := db.AnalyticsFilter{
			From:     "2024-06-01",
			To:       "2024-06-03",
			Timezone: "Asia/Karachi", // UTC+5
		}
		resp, err := d.GetAnalyticsHourOfWeek(ctx, f)
		require.NoError(t, err, "GetAnalyticsHourOfWeek")
		// 23:00 UTC Sat → 04:00 Sun in UTC+5
		// Sunday = ISO day 6
		sunH4 := findHOWCell(resp.Cells, 6, 4)
		assert.Equal(t, 1, sunH4, "Sun 04:00 PKT")
		// 09:00 UTC Sat → 14:00 Sat in UTC+5
		// 09:30 UTC Sat → 14:30 Sat in UTC+5
		// Both fall in hour 14
		satH14 := findHOWCell(resp.Cells, 5, 14)
		assert.Equal(t, 2, satH14, "Sat 14:xx PKT")
	})
}

func TestGetAnalyticsHourOfWeekModelFilter(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "how-a", "proj", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T09:00:00Z")
		s.EndedAt = new("2024-06-01T09:30:00Z")
		s.MessageCount = 1
		s.UserMessageCount = 1
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "how-a", Ordinal: 0, Role: "user",
			Content: "q", ContentLength: 1,
			Timestamp: "2024-06-01T09:00:00Z",
			Model:     "claude-3-5-sonnet",
		},
	)

	coretest.InsertSession(t, d.DB, "how-b", "proj", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T10:00:00Z")
		s.EndedAt = new("2024-06-01T10:30:00Z")
		s.MessageCount = 1
		s.UserMessageCount = 1
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "how-b", Ordinal: 0, Role: "user",
			Content: "q", ContentLength: 1,
			Timestamp: "2024-06-01T10:00:00Z",
			Model:     "gpt-4o",
		},
	)

	resp, err := d.GetAnalyticsHourOfWeek(ctx, db.AnalyticsFilter{
		From: "2024-06-01", To: "2024-06-01", Timezone: "UTC",
		Model: "gpt-4o",
	})
	require.NoError(t, err, "GetAnalyticsHourOfWeek")
	assert.Equal(t, 0, findHOWCell(resp.Cells, 5, 9), "Sat 09:00")
	assert.Equal(t, 1, findHOWCell(resp.Cells, 5, 10), "Sat 10:00")
}

func TestGetAnalyticsHourOfWeekModelFilterCountsOnlyMatchingMessages(
	t *testing.T,
) {
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "how-mixed", "proj", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T09:00:00Z")
		s.EndedAt = new("2024-06-01T10:30:00Z")
		s.MessageCount = 2
		s.UserMessageCount = 1
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "how-mixed", Ordinal: 0, Role: "user",
			Content: "q", ContentLength: 1,
			Timestamp: "2024-06-01T09:00:00Z",
			Model:     "gpt-4o",
		},
		db.Message{
			SessionID: "how-mixed", Ordinal: 1, Role: "assistant",
			Content: "a", ContentLength: 1,
			Timestamp: "2024-06-01T10:00:00Z",
			Model:     "claude-3-5-sonnet",
		},
	)

	resp, err := d.GetAnalyticsHourOfWeek(ctx, db.AnalyticsFilter{
		From: "2024-06-01", To: "2024-06-01", Timezone: "UTC",
		Model: "gpt-4o",
	})
	require.NoError(t, err, "GetAnalyticsHourOfWeek")
	assert.Equal(t, 1, findHOWCell(resp.Cells, 5, 9), "Sat 09:00")
	assert.Equal(t, 0, findHOWCell(resp.Cells, 5, 10), "Sat 10:00")
}

func TestGetAnalyticsHourOfWeekModelFilterIncludesPairedUserTurns(
	t *testing.T,
) {
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "how-paired", "proj", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T09:00:00Z")
		s.EndedAt = new("2024-06-01T10:30:00Z")
		s.MessageCount = 2
		s.UserMessageCount = 1
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "how-paired", Ordinal: 0, Role: "user",
			Content: "q", ContentLength: 1,
			Timestamp: "2024-06-01T09:00:00Z",
			// Empty model: this user turn is paired with the selected-model
			// assistant below, so the heatmap must count it like the summary,
			// activity, velocity, and trends panels do.
		},
		db.Message{
			SessionID: "how-paired", Ordinal: 1, Role: "assistant",
			Content: "a", ContentLength: 1,
			Timestamp: "2024-06-01T10:00:00Z",
			Model:     "gpt-4o",
		},
	)

	resp, err := d.GetAnalyticsHourOfWeek(ctx, db.AnalyticsFilter{
		From: "2024-06-01", To: "2024-06-01", Timezone: "UTC",
		Model: "gpt-4o",
	})
	require.NoError(t, err, "GetAnalyticsHourOfWeek")
	assert.Equal(t, 1, findHOWCell(resp.Cells, 5, 9),
		"paired empty-model user turn at Sat 09:00")
	assert.Equal(t, 1, findHOWCell(resp.Cells, 5, 10),
		"selected-model assistant at Sat 10:00")
}

func findHOWCell(cells []HourOfWeekCell, dow, hour int) int {
	for _, c := range cells {
		if c.DayOfWeek == dow && c.Hour == hour {
			return c.Messages
		}
	}
	return -1
}

func TestGetAnalyticsSessionShape(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()

	t.Run("EmptyDB", func(t *testing.T) {
		resp, err := d.GetAnalyticsSessionShape(
			ctx, baseFilter(),
		)
		require.NoError(t, err, "GetAnalyticsSessionShape")
		assert.Equal(t, 0, resp.Count, "Count")
	})

	// Session with 10 messages, 1h duration
	coretest.InsertSession(t, d.DB, "ss1", "proj", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T09:00:00Z")
		s.EndedAt = new("2024-06-01T10:00:00Z")
		s.MessageCount = 10
		s.Agent = "claude"
	})
	// 5 user + 5 assistant, assistant has tool_use
	for i := range 10 {
		role := "user"
		hasTool := false
		if i%2 == 1 {
			role = "assistant"
			hasTool = true
		}
		coretest.InsertMessages(t, d.DB, db.Message{
			SessionID: "ss1", Ordinal: i, Role: role,
			Content:       fmt.Sprintf("msg %d", i),
			ContentLength: 10, HasToolUse: hasTool,
			Timestamp: "2024-06-01T09:00:00Z",
		})
	}

	// Session with 25 messages, no ended_at
	coretest.InsertSession(t, d.DB, "ss2", "proj", func(s *db.Session) {
		s.StartedAt = new("2024-06-02T10:00:00Z")
		s.MessageCount = 25
		s.Agent = "claude"
	})
	for i := range 25 {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		coretest.InsertMessages(t, d.DB, db.Message{
			SessionID: "ss2", Ordinal: i, Role: role,
			Content:       fmt.Sprintf("msg %d", i),
			ContentLength: 10,
			Timestamp:     "2024-06-02T10:00:00Z",
		})
	}

	t.Run("FullRange", func(t *testing.T) {
		resp, err := d.GetAnalyticsSessionShape(
			ctx, baseFilter(),
		)
		require.NoError(t, err, "GetAnalyticsSessionShape")
		assert.Equal(t, 2, resp.Count, "Count")

		// Length: 10 → "6-15", 25 → "16-30"
		lenMap := bucketMap(resp.LengthDistribution)
		assert.Equal(t, 1, lenMap["6-15"], "6-15")
		assert.Equal(t, 1, lenMap["16-30"], "16-30")

		// Duration: only ss1 has both start/end (60m → "1-2h")
		durMap := bucketMap(resp.DurationDistribution)
		assert.Equal(t, 1, durMap["1-2h"], "1-2h")
		totalDur := 0
		for _, b := range resp.DurationDistribution {
			totalDur += b.Count
		}
		assert.Equal(t, 1, totalDur, "total duration entries")
	})

	t.Run("Autonomy", func(t *testing.T) {
		resp, err := d.GetAnalyticsSessionShape(
			ctx, baseFilter(),
		)
		require.NoError(t, err, "GetAnalyticsSessionShape")
		// ss1: 5 user, 5 assistant w/ tool → ratio 5/5=1.0 → "1-2"
		// ss2: 13 user, 0 tool → ratio 0/13=0 → "<0.5"
		autoMap := bucketMap(resp.AutonomyDistribution)
		assert.Equal(t, 1, autoMap["1-2"], "1-2")
		assert.Equal(t, 1, autoMap["<0.5"], "<0.5")
	})

	t.Run("EmptyRange", func(t *testing.T) {
		resp, err := d.GetAnalyticsSessionShape(
			ctx, emptyFilter(),
		)
		require.NoError(t, err, "GetAnalyticsSessionShape")
		assert.Equal(t, 0, resp.Count, "Count")
	})
}

func TestGetAnalyticsSessionShapeModelFilterUsesMatchingRowsOnly(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "shape-model-filter", "proj", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T09:00:00Z")
		s.EndedAt = new("2024-06-01T09:30:00Z")
		s.MessageCount = 6
		s.Agent = "mixed"
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "shape-model-filter", Ordinal: 0, Role: "user",
			Content: "gpt q", ContentLength: 5,
			Timestamp: "2024-06-01T09:00:00Z",
		},
		db.Message{
			SessionID: "shape-model-filter", Ordinal: 1, Role: "assistant",
			Content: "gpt tool", ContentLength: 8,
			Timestamp:  "2024-06-01T09:01:00Z",
			Model:      "gpt-4o",
			HasToolUse: true,
			ToolCalls: []db.ToolCall{
				{SessionID: "shape-model-filter", ToolName: "Read", Category: "Read"},
			},
		},
		db.Message{
			SessionID: "shape-model-filter", Ordinal: 2, Role: "user",
			Content: "claude q1", ContentLength: 9,
			Timestamp: "2024-06-01T09:02:00Z",
			Model:     "claude-3-5-sonnet",
		},
		db.Message{
			SessionID: "shape-model-filter", Ordinal: 3, Role: "user",
			Content: "claude q2", ContentLength: 9,
			Timestamp: "2024-06-01T09:03:00Z",
			Model:     "claude-3-5-sonnet",
		},
		db.Message{
			SessionID: "shape-model-filter", Ordinal: 4, Role: "user",
			Content: "claude q3", ContentLength: 9,
			Timestamp: "2024-06-01T09:04:00Z",
			Model:     "claude-3-5-sonnet",
		},
		db.Message{
			SessionID: "shape-model-filter", Ordinal: 5, Role: "assistant",
			Content: "claude reply", ContentLength: 12,
			Timestamp: "2024-06-01T09:05:00Z",
			Model:     "claude-3-5-sonnet",
		},
	)

	resp, err := d.GetAnalyticsSessionShape(ctx, db.AnalyticsFilter{
		From: "2024-06-01", To: "2024-06-01", Timezone: "UTC",
		Model: "gpt-4o",
	})
	require.NoError(t, err, "GetAnalyticsSessionShape")
	assert.Equal(t, 1, resp.Count, "Count")

	lenMap := bucketMap(resp.LengthDistribution)
	assert.Equal(t, 1, lenMap["1-5"], "filtered 2-message session stays in 1-5")
	assert.Equal(t, 0, lenMap["6-15"], "full-session count must not leak")

	autoMap := bucketMap(resp.AutonomyDistribution)
	assert.Equal(t, 1, autoMap["1-2"], "filtered autonomy bucket")
	assert.Equal(t, 0, autoMap["<0.5"], "off-model user turns must not leak")
}

func bucketMap(
	buckets []DistributionBucket,
) map[string]int {
	m := make(map[string]int)
	for _, b := range buckets {
		m[b.Label] = b.Count
	}
	return m
}

func assertEq[T comparable](t *testing.T, name string, got, want T) {
	t.Helper()
	assert.Equal(t, want, got, name)
}

type testClock struct {
	curr time.Time
}

func newTestClock(start string) *testClock {
	t, _ := time.Parse(time.RFC3339, start)
	return &testClock{curr: t}
}

func (c *testClock) Now() string {
	return c.curr.Format(time.RFC3339)
}

func (c *testClock) Next(d time.Duration) string {
	c.curr = c.curr.Add(d)
	return c.Now()
}

func insertConversation(t *testing.T, d *Analytics, id, proj, agent, start string, delays []time.Duration) {
	t.Helper()
	clock := newTestClock(start)

	coretest.InsertSession(t, d.DB, id, proj, func(s *db.Session) {
		s.StartedAt = new(start)
		s.MessageCount = len(delays)
		s.Agent = agent
		if len(delays) > 0 {
			endClock := newTestClock(start)
			for _, delay := range delays {
				endClock.Next(delay)
			}
			s.EndedAt = new(endClock.Now())
		}
	})

	var msgs []db.Message
	for i, delay := range delays {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		msgs = append(msgs, db.Message{
			SessionID:     id,
			Ordinal:       i,
			Role:          role,
			Content:       fmt.Sprintf("msg %d", i),
			ContentLength: 5,
			Timestamp:     clock.Next(delay),
		})
	}
	if len(msgs) > 0 {
		coretest.InsertMessages(t, d.DB, msgs...)
	}
}

func TestGetAnalyticsVelocity_Metrics(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()

	t.Run("EmptyDB", func(t *testing.T) {
		resp, err := d.GetAnalyticsVelocity(ctx, baseFilter())
		require.NoError(t, err, "GetAnalyticsVelocity")
		assertEq(t, "len(ByAgent)", len(resp.ByAgent), 0)
	})

	// Session with messages at precise timestamps (10s apart)
	insertConversation(t, d, "v1", "proj", "claude", "2024-06-01T09:00:00Z", []time.Duration{
		0, 10 * time.Second, 10 * time.Second, 10 * time.Second, 10 * time.Second, 10 * time.Second,
	})

	t.Run("TurnCycle", func(t *testing.T) {
		resp, err := d.GetAnalyticsVelocity(ctx, baseFilter())
		require.NoError(t, err, "GetAnalyticsVelocity")
		assertEq(t, "TurnCycle P50", resp.Overall.TurnCycleSec.P50, 10.0)
	})

	t.Run("FirstResponse", func(t *testing.T) {
		resp, err := d.GetAnalyticsVelocity(ctx, baseFilter())
		require.NoError(t, err, "GetAnalyticsVelocity")
		assertEq(t, "FirstResponse P50", resp.Overall.FirstResponseSec.P50, 10.0)
	})

	t.Run("Throughput", func(t *testing.T) {
		resp, err := d.GetAnalyticsVelocity(ctx, baseFilter())
		require.NoError(t, err, "GetAnalyticsVelocity")
		// Active time: 5 gaps of 10s = 50s ≈ 0.833 min
		// 6 msgs / 0.833 = ~7.2 msgs/min
		assert.InDelta(t, 7.2, resp.Overall.MsgsPerActiveMin, 0.3,
			"MsgsPerActiveMin want ~7.2")
	})

	t.Run("ByAgent", func(t *testing.T) {
		resp, err := d.GetAnalyticsVelocity(ctx, baseFilter())
		require.NoError(t, err, "GetAnalyticsVelocity")
		assertEq(t, "len(ByAgent)", len(resp.ByAgent), 1)
		assertEq(t, "ByAgent[0].Label", resp.ByAgent[0].Label, "claude")
		assertEq(t, "ByAgent[0].Sessions", resp.ByAgent[0].Sessions, 1)
	})

	t.Run("ByComplexity", func(t *testing.T) {
		resp, err := d.GetAnalyticsVelocity(ctx, baseFilter())
		require.NoError(t, err, "GetAnalyticsVelocity")
		assertEq(t, "len(ByComplexity)", len(resp.ByComplexity), 1)
		assertEq(t, "ByComplexity[0].Label", resp.ByComplexity[0].Label, "1-15")
	})
}

func TestGetAnalyticsVelocity_EdgeCases(t *testing.T) {
	ctx := t.Context()

	t.Run("LargeCycleExcluded", func(t *testing.T) {
		d := testDB(t)
		insertConversation(t, d, "v2", "proj", "claude", "2024-06-01T09:00:00Z", []time.Duration{
			0, 45 * time.Minute,
		})
		resp, err := d.GetAnalyticsVelocity(ctx, baseFilter())
		require.NoError(t, err, "GetAnalyticsVelocity")
		assertEq(t, "TurnCycle P50", resp.Overall.TurnCycleSec.P50, 0.0)
	})

	t.Run("EmptyTimestampsSkipped", func(t *testing.T) {
		d := testDB(t)
		coretest.InsertSession(t, d.DB, "v3", "proj", func(s *db.Session) {
			s.StartedAt = new("2024-06-01T09:00:00Z")
			s.MessageCount = 2
			s.Agent = "claude"
		})
		coretest.InsertMessages(t, d.DB,
			db.Message{SessionID: "v3", Ordinal: 0, Role: "user", Content: "q", ContentLength: 1, Timestamp: ""},
			db.Message{SessionID: "v3", Ordinal: 1, Role: "assistant", Content: "a", ContentLength: 1, Timestamp: ""},
		)
		resp, err := d.GetAnalyticsVelocity(ctx, baseFilter())
		require.NoError(t, err, "GetAnalyticsVelocity")
		assertEq(t, "TurnCycle P50", resp.Overall.TurnCycleSec.P50, 0.0)
	})

	t.Run("AssistantBeforeUser", func(t *testing.T) {
		d := testDB(t)
		coretest.InsertSession(t, d.DB, "v4", "proj", func(s *db.Session) {
			s.StartedAt = new("2024-06-01T09:00:00Z")
			s.MessageCount = 3
			s.Agent = "claude"
		})
		coretest.InsertMessages(t, d.DB,
			db.Message{SessionID: "v4", Ordinal: 0, Role: "assistant", Content: "system greeting", ContentLength: 15, Timestamp: "2024-06-01T09:00:00Z"},
			db.Message{SessionID: "v4", Ordinal: 1, Role: "user", Content: "hi", ContentLength: 2, Timestamp: "2024-06-01T09:00:10Z"},
			db.Message{SessionID: "v4", Ordinal: 2, Role: "assistant", Content: "hello", ContentLength: 5, Timestamp: "2024-06-01T09:00:20Z"},
		)
		resp, err := d.GetAnalyticsVelocity(ctx, baseFilter())
		require.NoError(t, err, "GetAnalyticsVelocity")
		assertEq(t, "FirstResponse P50", resp.Overall.FirstResponseSec.P50, 10.0)
	})

	t.Run("OrdinalVsTimestampSkew", func(t *testing.T) {
		d := testDB(t)
		coretest.InsertSession(t, d.DB, "v5", "proj", func(s *db.Session) {
			s.StartedAt = new("2024-06-01T09:00:00Z")
			s.MessageCount = 3
			s.Agent = "claude"
		})
		coretest.InsertMessages(t, d.DB,
			db.Message{SessionID: "v5", Ordinal: 0, Role: "user", Content: "setup", ContentLength: 5, Timestamp: "2024-06-01T09:00:00Z"},
			db.Message{SessionID: "v5", Ordinal: 1, Role: "user", Content: "real question", ContentLength: 13, Timestamp: "2024-06-01T09:00:30Z"},
			db.Message{SessionID: "v5", Ordinal: 2, Role: "assistant", Content: "answer", ContentLength: 6, Timestamp: "2024-06-01T09:00:20Z"},
		)
		resp, err := d.GetAnalyticsVelocity(ctx, baseFilter())
		require.NoError(t, err, "GetAnalyticsVelocity")
		assertEq(t, "FirstResponse P50", resp.Overall.FirstResponseSec.P50, 20.0)
	})

	t.Run("NegativeDeltaClampsToZero", func(t *testing.T) {
		d := testDB(t)
		coretest.InsertSession(t, d.DB, "v6", "proj", func(s *db.Session) {
			s.StartedAt = new("2024-06-01T09:00:00Z")
			s.MessageCount = 2
			s.Agent = "claude"
		})
		coretest.InsertMessages(t, d.DB,
			db.Message{SessionID: "v6", Ordinal: 0, Role: "user", Content: "hello", ContentLength: 5, Timestamp: "2024-06-01T09:00:30Z"},
			db.Message{SessionID: "v6", Ordinal: 1, Role: "assistant", Content: "hi", ContentLength: 2, Timestamp: "2024-06-01T09:00:10Z"},
		)
		resp, err := d.GetAnalyticsVelocity(ctx, baseFilter())
		require.NoError(t, err, "GetAnalyticsVelocity")
		assertEq(t, "FirstResponse P50", resp.Overall.FirstResponseSec.P50, 0.0)
	})
}

func TestGetAnalyticsVelocity_ToolUsage(t *testing.T) {
	ctx := t.Context()

	t.Run("ToolCallsPerActiveMin", func(t *testing.T) {
		d := testDB(t)
		coretest.InsertSession(t, d.DB, "vt1", "proj", func(s *db.Session) {
			s.StartedAt = new("2024-06-01T09:00:00Z")
			s.MessageCount = 4
			s.Agent = "claude"
		})
		coretest.InsertMessages(t, d.DB,
			db.Message{SessionID: "vt1", Ordinal: 0, Role: "user", Content: "hi", ContentLength: 2, Timestamp: "2024-06-01T09:00:00Z"},
			db.Message{SessionID: "vt1", Ordinal: 1, Role: "assistant", Content: "hello", ContentLength: 5, Timestamp: "2024-06-01T09:00:10Z"},
			db.Message{SessionID: "vt1", Ordinal: 2, Role: "user", Content: "do X", ContentLength: 4, Timestamp: "2024-06-01T09:00:20Z"},
			db.Message{
				SessionID: "vt1", Ordinal: 3, Role: "assistant", Content: "done", ContentLength: 4,
				Timestamp: "2024-06-01T09:00:30Z", HasToolUse: true,
				ToolCalls: []db.ToolCall{
					{SessionID: "vt1", ToolName: "Read", Category: "Read"},
					{SessionID: "vt1", ToolName: "Bash", Category: "Bash"},
					{SessionID: "vt1", ToolName: "Edit", Category: "Edit"},
				},
			},
		)
		resp, err := d.GetAnalyticsVelocity(ctx, baseFilter())
		require.NoError(t, err, "GetAnalyticsVelocity")
		assertEq(t, "ToolCallsPerActiveMin", resp.Overall.ToolCallsPerActiveMin, 6.0)
	})

	t.Run("ToolCallsByAgentBreakdown", func(t *testing.T) {
		d := testDB(t)
		coretest.InsertSession(t, d.DB, "vta1", "proj", func(s *db.Session) {
			s.StartedAt = new("2024-06-01T09:00:00Z")
			s.MessageCount = 2
			s.Agent = "claude"
		})
		coretest.InsertMessages(t, d.DB,
			db.Message{SessionID: "vta1", Ordinal: 0, Role: "user", Content: "q", ContentLength: 1, Timestamp: "2024-06-01T09:00:00Z"},
			db.Message{
				SessionID: "vta1", Ordinal: 1, Role: "assistant", Content: "a", ContentLength: 1,
				Timestamp: "2024-06-01T09:00:30Z", HasToolUse: true,
				ToolCalls: []db.ToolCall{{SessionID: "vta1", ToolName: "Read", Category: "Read"}},
			},
		)
		coretest.InsertSession(t, d.DB, "vta2", "proj", func(s *db.Session) {
			s.StartedAt = new("2024-06-01T10:00:00Z")
			s.MessageCount = 2
			s.Agent = "codex"
		})
		coretest.InsertMessages(t, d.DB,
			db.Message{SessionID: "vta2", Ordinal: 0, Role: "user", Content: "q", ContentLength: 1, Timestamp: "2024-06-01T10:00:00Z"},
			db.Message{
				SessionID: "vta2", Ordinal: 1, Role: "assistant", Content: "a", ContentLength: 1,
				Timestamp: "2024-06-01T10:00:30Z", HasToolUse: true,
				ToolCalls: []db.ToolCall{
					{SessionID: "vta2", ToolName: "Bash", Category: "Bash"},
					{SessionID: "vta2", ToolName: "Edit", Category: "Edit"},
				},
			},
		)
		resp, err := d.GetAnalyticsVelocity(ctx, baseFilter())
		require.NoError(t, err, "GetAnalyticsVelocity")
		require.GreaterOrEqual(t, len(resp.ByAgent), 2,
			"ByAgent entries want >= 2")
		agentMap := make(map[string]VelocityBreakdown)
		for _, b := range resp.ByAgent {
			agentMap[b.Label] = b
		}
		assertEq(t, "claude ToolCallsPerActiveMin", agentMap["claude"].Overview.ToolCallsPerActiveMin, 2.0)
		assertEq(t, "codex ToolCallsPerActiveMin", agentMap["codex"].Overview.ToolCallsPerActiveMin, 4.0)
	})

	t.Run("ToolCallsPerActiveMinZero", func(t *testing.T) {
		d := testDB(t)
		insertConversation(t, d, "vt2", "proj", "claude", "2024-06-01T09:00:00Z", []time.Duration{
			0, 10 * time.Second,
		})
		resp, err := d.GetAnalyticsVelocity(ctx, baseFilter())
		require.NoError(t, err, "GetAnalyticsVelocity")
		assertEq(t, "ToolCallsPerActiveMin", resp.Overall.ToolCallsPerActiveMin, 0.0)
	})
}

func TestVelocityTakeoutAndMeasuredZero(t *testing.T) {
	takeout := "gemini-apps:" + strings.Repeat("a", 64)
	web := "gemini-apps:c_example"
	synced := "origin~" + takeout
	oneMinute, zero := 60.0, 0.0
	sessions := map[string]VelocitySession{
		takeout: {Agent: "gemini-apps", MessageCount: 2},
		web:     {Agent: "gemini-apps", MessageCount: 2},
		synced:  {Agent: "gemini-apps", MessageCount: 2},
		"other": {Agent: "claude", MessageCount: 2},
	}
	velocities := map[string]SessionVelocity{
		takeout: {Messages: 2, FirstResponse: &zero},
		web:     {Messages: 2, FirstResponse: &zero},
		synced:  {Messages: 2, FirstResponse: &zero, TurnCycles: []float64{30}},
		"other": {Messages: 2, FirstResponse: &oneMinute},
	}
	for _, id := range []string{takeout, web, synced} {
		t.Run(id, func(t *testing.T) {
			second := id + "-second"
			sessions[second] = sessions[id]
			velocities[second] = velocities[id]
			result := BuildVelocityResponseFromSessions([]string{id, second, "other"}, sessions, velocities, nil)
			assert.InDelta(t, 60.0, result.Overall.FirstResponseSec.P50, 0)
		})
	}
	result := BuildVelocityResponseFromSessions([]string{synced, "other"}, sessions, velocities, nil)
	assert.InDelta(t, 30.0, result.Overall.TurnCycleSec.P50, 0)
	sessions["zero"] = VelocitySession{Agent: "claude", MessageCount: 2}
	velocities["zero"] = SessionVelocity{Messages: 2, FirstResponse: &zero}
	sessions["zero2"] = VelocitySession{Agent: "codex", MessageCount: 2}
	velocities["zero2"] = SessionVelocity{Messages: 2, FirstResponse: &zero}
	result = BuildVelocityResponseFromSessions([]string{web, "zero", "zero2", "other"}, sessions, velocities, nil)
	assert.Zero(t, result.Overall.FirstResponseSec.P50)
}

func TestSessionStatsGeminiAppsResponseLatency(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	insertConversation(t, d, "normal", "proj", "claude", "2024-06-01T09:00:00Z", []time.Duration{0, time.Minute})
	insertConversation(t, d, "origin~gemini-apps:hash", "proj", "gemini-apps", "2024-06-01T09:00:00Z", []time.Duration{0, 0})
	insertConversation(t, d, "gemini-apps:c_example", "proj", "gemini-apps", "2024-06-01T09:00:00Z", []time.Duration{0, 0})
	insertConversation(t, d, "gemini-apps:c_example2", "proj", "gemini-apps", "2024-06-01T09:00:00Z", []time.Duration{0, 0})
	insertConversation(t, d, "origin~gemini-apps:hash2", "proj", "gemini-apps", "2024-06-01T09:00:00Z", []time.Duration{0, 0})
	stats, err := d.GetSessionStats(t.Context(), StatsFilter{Since: "2024-06-01", Until: "2024-06-02", IncludeOneShot: true})
	require.NoError(t, err)
	assert.InDelta(t, 60.0, stats.Velocity.FirstResponseSeconds.P50, 0)
}

func TestGetAnalyticsVelocity_ModelFilterUsesMatchingRowsOnly(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "velocity-model", "proj", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T09:00:00Z")
		s.EndedAt = new("2024-06-01T09:11:00Z")
		s.MessageCount = 4
		s.Agent = "mixed"
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "velocity-model", Ordinal: 0, Role: "user",
			Content: "claude q", ContentLength: 8,
			Timestamp: "2024-06-01T09:00:00Z",
			Model:     "claude-3-5-sonnet",
		},
		db.Message{
			SessionID: "velocity-model", Ordinal: 1, Role: "assistant",
			Content: "offscope-offscope-xx", ContentLength: 20,
			Timestamp:  "2024-06-01T09:00:10Z",
			Model:      "claude-3-5-sonnet",
			HasToolUse: true,
			ToolCalls: []db.ToolCall{
				{SessionID: "velocity-model", ToolName: "Read", Category: "Read"},
				{SessionID: "velocity-model", ToolName: "Bash", Category: "Bash"},
				{SessionID: "velocity-model", ToolName: "Grep", Category: "Grep"},
			},
		},
		db.Message{
			SessionID: "velocity-model", Ordinal: 2, Role: "user",
			Content: "gpt q", ContentLength: 5,
			Timestamp: "2024-06-01T09:10:00Z",
		},
		db.Message{
			SessionID: "velocity-model", Ordinal: 3, Role: "assistant",
			Content: "reply", ContentLength: 5,
			Timestamp:  "2024-06-01T09:11:00Z",
			Model:      "gpt-4o",
			HasToolUse: true,
			ToolCalls: []db.ToolCall{
				{SessionID: "velocity-model", ToolName: "Edit", Category: "Edit"},
				{SessionID: "velocity-model", ToolName: "Write", Category: "Write"},
			},
		},
	)

	resp, err := d.GetAnalyticsVelocity(ctx, db.AnalyticsFilter{
		From: "2024-06-01", To: "2024-06-01", Timezone: "UTC",
		Model: "gpt-4o",
	})
	require.NoError(t, err, "GetAnalyticsVelocity")
	assert.InDelta(t, 60.0, resp.Overall.FirstResponseSec.P50, 0,
		"FirstResponse P50")
	assert.InDelta(t, 2.0, resp.Overall.MsgsPerActiveMin, 0,
		"MsgsPerActiveMin")
	assert.InDelta(t, 5.0, resp.Overall.CharsPerActiveMin, 0,
		"CharsPerActiveMin")
	assert.InDelta(t, 2.0, resp.Overall.ToolCallsPerActiveMin, 0,
		"ToolCallsPerActiveMin")
}

func TestGetAnalyticsVelocityModelFilterUsesMatchingComplexityBucket(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "velocity-model-complexity", "proj", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T09:00:00Z")
		s.EndedAt = new("2024-06-01T09:15:00Z")
		s.MessageCount = 16
		s.Agent = "mixed"
	})
	msgs := []db.Message{
		{
			SessionID: "velocity-model-complexity", Ordinal: 0, Role: "user",
			Content: "gpt q", ContentLength: 5,
			Timestamp: "2024-06-01T09:00:00Z",
		},
		{
			SessionID: "velocity-model-complexity", Ordinal: 1, Role: "assistant",
			Content: "reply", ContentLength: 5,
			Timestamp: "2024-06-01T09:01:00Z",
			Model:     "gpt-4o",
		},
	}
	for i := 2; i < 16; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		msgs = append(msgs, db.Message{
			SessionID:     "velocity-model-complexity",
			Ordinal:       i,
			Role:          role,
			Content:       "claude",
			ContentLength: 6,
			Timestamp:     fmt.Sprintf("2024-06-01T09:%02d:00Z", i),
			Model:         "claude-3-5-sonnet",
		})
	}
	coretest.InsertMessages(t, d.DB, msgs...)

	resp, err := d.GetAnalyticsVelocity(ctx, db.AnalyticsFilter{
		From: "2024-06-01", To: "2024-06-01", Timezone: "UTC",
		Model: "gpt-4o",
	})
	require.NoError(t, err, "GetAnalyticsVelocity")
	require.Len(t, resp.ByComplexity, 1, "len(ByComplexity)")
	assert.Equal(t, "1-15", resp.ByComplexity[0].Label,
		"complexity bucket should use filtered message count")
	assert.Equal(t, 1, resp.ByComplexity[0].Sessions, "Sessions")
}

func TestVelocityChunkedQuery(t *testing.T) {
	t.Parallel()
	d := New(usagedb.New(chunkedAnalyticsFixture.Open(t)))
	ctx := t.Context()

	// Velocity must not fail even with >500 sessions
	resp, err := d.GetAnalyticsVelocity(ctx, baseFilter())
	require.NoError(t, err,
		"GetAnalyticsVelocity with %d sessions",
		chunkedAnalyticsFixtureSessionCount)
	assert.Equal(t, chunkedAnalyticsFixtureSessionCount,
		resp.ByComplexity[0].Sessions, "sessions")

	// SessionShape must not fail either
	shape, err := d.GetAnalyticsSessionShape(ctx, baseFilter())
	require.NoError(t, err,
		"GetAnalyticsSessionShape with %d sessions",
		chunkedAnalyticsFixtureSessionCount)
	assert.Equal(t, chunkedAnalyticsFixtureSessionCount, shape.Count, "Count")
}

// TestGetAnalyticsVelocity_NullTimestamp guards against the velocity scan
// crashing on a NULL messages.timestamp. NULLs only occur on imported or
// migrated archives (fresh inserts always bind a Go string), so reach past
// InsertMessages with raw SQL to plant one. Before the COALESCE fix this
// failed with "converting NULL to string is unsupported"; now the NULL row
// is treated as an invalid timestamp and excluded while the rest of the
// session's messages still drive velocity metrics.
func TestGetAnalyticsVelocity_NullTimestamp(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	insertConversation(t, d, "v-null", "proj", "claude", "2024-06-01T09:00:00Z",
		[]time.Duration{
			0, 10 * time.Second, 10 * time.Second,
			10 * time.Second, 10 * time.Second, 10 * time.Second,
		})

	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			"UPDATE messages SET timestamp = NULL"+
				" WHERE session_id = ? AND ordinal = ?", "v-null", 5)
		return err
	}), "null the stored timestamp")

	resp, err := d.GetAnalyticsVelocity(ctx, baseFilter())
	require.NoError(t, err, "GetAnalyticsVelocity over NULL timestamp")

	// The session is still processed and its remaining timestamped
	// messages still produce velocity metrics; the NULL row is simply
	// excluded.
	require.Len(t, resp.ByAgent, 1)
	assert.Equal(t, "claude", resp.ByAgent[0].Label)
	assert.Equal(t, 1, resp.ByAgent[0].Sessions, "session counted")
	assert.InDelta(t, 10.0, resp.Overall.TurnCycleSec.P50, 0,
		"valid-timestamped turns still drive velocity")
}

func TestPercentileFloat(t *testing.T) {
	tests := []struct {
		name   string
		sorted []float64
		pct    float64
		want   float64
	}{
		{"Empty", []float64{}, 0.5, 0},
		{"Single", []float64{5.0}, 0.5, 5.0},
		{"P50Odd", []float64{1, 3, 7}, 0.5, 3.0},
		{"P90", []float64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}, 0.9, 10.0},
		{"P50Even", []float64{1, 2, 3, 4}, 0.5, 3.0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := PercentileFloat(tt.sorted, tt.pct)
			assert.InDelta(t, tt.want, got, 1e-9,
				"PercentileFloat(%v, %f)",
				tt.sorted, tt.pct)
		})
	}
}

func TestGetAnalyticsTools(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()

	t.Run("EmptyDB", func(t *testing.T) {
		resp, err := d.GetAnalyticsTools(ctx, baseFilter())
		require.NoError(t, err, "GetAnalyticsTools")
		assert.Equal(t, 0, resp.TotalCalls, "TotalCalls")
		assert.Empty(t, resp.ByCategory, "len(ByCategory)")
		assert.Empty(t, resp.ByTool, "len(ByTool)")
	})

	// Seed sessions with tool_calls.
	coretest.InsertSession(t, d.DB, "t1", "alpha", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T09:00:00Z")
		s.MessageCount = 3
		s.Agent = "claude"
	})
	m1 := coretest.AsstMsgAt("t1", 0, "[Read: a.go]",
		"2024-06-01T09:00:00Z")
	m1.HasToolUse = true
	m1.ToolCalls = []db.ToolCall{
		{SessionID: "t1", ToolName: "Read", Category: "Read"},
		{SessionID: "t1", ToolName: "Read", Category: "Read"},
	}
	m2 := coretest.AsstMsgAt("t1", 1, "[Bash: ls]",
		"2024-06-01T09:05:00Z")
	m2.HasToolUse = true
	m2.ToolCalls = []db.ToolCall{
		{SessionID: "t1", ToolName: "Bash", Category: "Bash"},
	}
	m3 := coretest.AsstMsgAt("t1", 2, "[Edit: b.go]",
		"2024-06-01T09:10:00Z")
	m3.HasToolUse = true
	m3.ToolCalls = []db.ToolCall{
		{SessionID: "t1", ToolName: "Edit", Category: "Edit"},
	}
	coretest.InsertMessages(t, d.DB, m1, m2, m3)

	coretest.InsertSession(t, d.DB, "t2", "beta", func(s *db.Session) {
		s.StartedAt = new("2024-06-02T10:00:00Z")
		s.MessageCount = 1
		s.Agent = "codex"
	})
	m4 := coretest.AsstMsgAt("t2", 0, "[Read: c.go]",
		"2024-06-02T10:00:00Z")
	m4.HasToolUse = true
	m4.ToolCalls = []db.ToolCall{
		{SessionID: "t2", ToolName: "Read", Category: "Read"},
		{SessionID: "t2", ToolName: "Grep", Category: "Grep"},
	}
	coretest.InsertMessages(t, d.DB, m4)

	t.Run("TotalCalls", func(t *testing.T) {
		resp, err := d.GetAnalyticsTools(ctx, baseFilter())
		require.NoError(t, err, "GetAnalyticsTools")
		// 2 Read + 1 Bash + 1 Edit + 1 Read + 1 Grep = 6
		assert.Equal(t, 6, resp.TotalCalls, "TotalCalls")
	})

	t.Run("ByCategory", func(t *testing.T) {
		resp, err := d.GetAnalyticsTools(ctx, baseFilter())
		require.NoError(t, err, "GetAnalyticsTools")
		catMap := make(map[string]int)
		for _, c := range resp.ByCategory {
			catMap[c.Category] = c.Count
		}
		assert.Equal(t, 3, catMap["Read"], "Read")
		assert.Equal(t, 1, catMap["Bash"], "Bash")
		assert.Equal(t, 1, catMap["Edit"], "Edit")
		assert.Equal(t, 1, catMap["Grep"], "Grep")
		// Sorted by count desc: Read first
		assert.Equal(t, "Read", resp.ByCategory[0].Category, "first category")
	})

	t.Run("ByCategoryPct", func(t *testing.T) {
		resp, err := d.GetAnalyticsTools(ctx, baseFilter())
		require.NoError(t, err, "GetAnalyticsTools")
		// Read: 3/6 = 50%
		assert.InDelta(t, 50.0, resp.ByCategory[0].Pct, 0, "Read pct")
	})

	t.Run("ByToolAnalysis", func(t *testing.T) {
		resp, err := d.GetAnalyticsTools(ctx, baseFilter())
		require.NoError(t, err, "GetAnalyticsTools")
		require.Len(t, resp.ByTool, 4, "len(ByTool)")

		read := resp.ByTool[0]
		assert.Equal(t, "Read", read.ToolName, "tool name")
		assert.Equal(t, "Read", read.Category, "category")
		assert.Equal(t, 3, read.CallCount, "call count")
		assert.Equal(t, 2, read.SessionCount, "session count")
		assert.InDelta(t, 50.0, read.Pct, 0, "pct")

		assert.Equal(t, "Bash", resp.ByTool[1].ToolName, "tie sort")
		assert.Equal(t, 1, resp.ByTool[1].SessionCount, "Bash sessions")
		assert.InDelta(t, 16.7, resp.ByTool[1].Pct, 0, "Bash pct")
	})

	t.Run("ByAgent", func(t *testing.T) {
		resp, err := d.GetAnalyticsTools(ctx, baseFilter())
		require.NoError(t, err, "GetAnalyticsTools")
		require.Len(t, resp.ByAgent, 2, "len(ByAgent)")
		// Alphabetical: claude, codex
		assert.Equal(t, "claude", resp.ByAgent[0].Agent, "first agent")
		assert.Equal(t, 4, resp.ByAgent[0].Total, "claude total")
		assert.Equal(t, "codex", resp.ByAgent[1].Agent, "second agent")
		assert.Equal(t, 2, resp.ByAgent[1].Total, "codex total")
	})

	t.Run("Trend", func(t *testing.T) {
		resp, err := d.GetAnalyticsTools(ctx, baseFilter())
		require.NoError(t, err, "GetAnalyticsTools")
		// 2024-06-01 is Saturday, 2024-06-02 is Sunday.
		// Both in same ISO week (May 27 week start).
		// But 2024-06-03 is Monday, different week.
		// So trend should have 1 entry (week of May 27).
		require.Len(t, resp.Trend, 1, "len(Trend)")
		total := 0
		for _, v := range resp.Trend[0].ByCat {
			total += v
		}
		assert.Equal(t, 6, total, "week total")
	})

	t.Run("ProjectFilter", func(t *testing.T) {
		f := baseFilter()
		f.Project = "alpha"
		resp, err := d.GetAnalyticsTools(ctx, f)
		require.NoError(t, err, "GetAnalyticsTools")
		assert.Equal(t, 4, resp.TotalCalls, "TotalCalls")
		require.Len(t, resp.ByTool, 3, "len(ByTool)")
		assert.Equal(t, "Read", resp.ByTool[0].ToolName, "first tool")
		assert.Equal(t, 2, resp.ByTool[0].CallCount, "Read calls")
		assert.Equal(t, 1, resp.ByTool[0].SessionCount, "Read sessions")
	})

	t.Run("EmptyDateRange", func(t *testing.T) {
		resp, err := d.GetAnalyticsTools(
			ctx, emptyFilter(),
		)
		require.NoError(t, err, "GetAnalyticsTools")
		assert.Equal(t, 0, resp.TotalCalls, "TotalCalls")
	})
}

func TestGetAnalyticsToolsModelFilterCountsOnlyMatchingToolCalls(
	t *testing.T,
) {
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "tool-model-1", "alpha", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T09:00:00Z")
		s.MessageCount = 2
		s.Agent = "claude"
	})

	m1 := coretest.AsstMsgAt("tool-model-1", 0, "[Read: a.go]", "2024-06-01T09:00:00Z")
	m1.Model = "gpt-4o"
	m1.HasToolUse = true
	m1.ToolCalls = []db.ToolCall{
		{SessionID: "tool-model-1", ToolName: "Read", Category: "Read"},
		{SessionID: "tool-model-1", ToolName: "Bash", Category: "Bash"},
	}

	m2 := coretest.AsstMsgAt("tool-model-1", 1, "[Grep: b.go]", "2024-06-01T09:05:00Z")
	m2.Model = "claude-3-5-sonnet"
	m2.HasToolUse = true
	m2.ToolCalls = []db.ToolCall{
		{SessionID: "tool-model-1", ToolName: "Grep", Category: "Grep"},
	}

	coretest.InsertMessages(t, d.DB, m1, m2)

	resp, err := d.GetAnalyticsTools(ctx, db.AnalyticsFilter{
		From: "2024-06-01", To: "2024-06-01", Timezone: "UTC",
		Model: "gpt-4o",
	})
	require.NoError(t, err, "GetAnalyticsTools")
	assert.Equal(t, 2, resp.TotalCalls, "TotalCalls")
	require.Len(t, resp.ByCategory, 2, "len(ByCategory)")

	catMap := make(map[string]int)
	for _, c := range resp.ByCategory {
		catMap[c.Category] = c.Count
	}
	assert.Equal(t, 1, catMap["Read"], "Read")
	assert.Equal(t, 1, catMap["Bash"], "Bash")
	assert.Zero(t, catMap["Grep"], "Grep")

	toolMap := make(map[string]int)
	for _, tool := range resp.ByTool {
		toolMap[tool.ToolName] = tool.CallCount
	}
	assert.Equal(t, 1, toolMap["Read"], "Read tool")
	assert.Equal(t, 1, toolMap["Bash"], "Bash tool")
	assert.Zero(t, toolMap["Grep"], "Grep tool")
}

func TestGetAnalyticsToolsModelAndHourFilterCountsOnlyMatchingHourToolCalls(
	t *testing.T,
) {
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "tool-model-hour", "alpha", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T09:00:00Z")
		s.EndedAt = new("2024-06-01T10:30:00Z")
		s.MessageCount = 2
		s.Agent = "claude"
	})

	m1 := coretest.AsstMsgAt("tool-model-hour", 0, "[Read: a.go]", "2024-06-01T09:00:00Z")
	m1.Model = "gpt-4o"
	m1.HasToolUse = true
	m1.ToolCalls = []db.ToolCall{
		{SessionID: "tool-model-hour", ToolName: "Read", Category: "Read"},
		{SessionID: "tool-model-hour", ToolName: "Bash", Category: "Bash"},
	}

	m2 := coretest.AsstMsgAt("tool-model-hour", 1, "[Grep: b.go]", "2024-06-01T10:00:00Z")
	m2.Model = "gpt-4o"
	m2.HasToolUse = true
	m2.ToolCalls = []db.ToolCall{
		{SessionID: "tool-model-hour", ToolName: "Grep", Category: "Grep"},
	}

	coretest.InsertMessages(t, d.DB, m1, m2)

	hour := 10
	resp, err := d.GetAnalyticsTools(ctx, db.AnalyticsFilter{
		From: "2024-06-01", To: "2024-06-01", Timezone: "UTC",
		Model: "gpt-4o", Hour: &hour,
	})
	require.NoError(t, err, "GetAnalyticsTools")
	assert.Equal(t, 1, resp.TotalCalls, "TotalCalls")
	require.Len(t, resp.ByCategory, 1, "len(ByCategory)")
	assert.Equal(t, "Grep", resp.ByCategory[0].Category, "Category")
	assert.Equal(t, 1, resp.ByCategory[0].Count, "Count")
}

func TestGetAnalyticsSkills(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()

	t.Run("EmptyDB", func(t *testing.T) {
		resp, err := d.GetAnalyticsSkills(ctx, baseFilter(), "week")
		require.NoError(t, err, "GetAnalyticsSkills")
		assert.Equal(t, 0, resp.TotalSkillCalls, "TotalSkillCalls")
		assert.Equal(t, 0, resp.DistinctSkills, "DistinctSkills")
		assert.Empty(t, resp.BySkill, "BySkill")
		assert.Empty(t, resp.Trend, "Trend")
	})

	coretest.InsertSession(t, d.DB, "sk1", "alpha", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T09:00:00Z")
		s.MessageCount = 3
		s.Agent = "claude"
		s.Machine = "mac"
	})
	sk1m1 := coretest.AsstMsgAt("sk1", 0, "skill calls", "2024-06-01T09:00:00Z")
	sk1m1.HasToolUse = true
	sk1m1.ToolCalls = []db.ToolCall{
		{SessionID: "sk1", ToolName: "Skill", Category: "Skill", SkillName: "review-code"},
		{SessionID: "sk1", ToolName: "Skill", Category: "Skill", SkillName: "review-code"},
		{SessionID: "sk1", ToolName: "Skill", Category: "Skill", SkillName: " write-tests "},
		{SessionID: "sk1", ToolName: "Skill", Category: "Skill"},
		{SessionID: "sk1", ToolName: "Skill", Category: "Skill", SkillName: "   "},
	}
	coretest.InsertMessages(t, d.DB, sk1m1)

	coretest.InsertSession(t, d.DB, "sk2", "beta", func(s *db.Session) {
		s.StartedAt = new("2024-06-02T10:00:00Z")
		s.MessageCount = 1
		s.Agent = "codex"
		s.Machine = "linux"
	})
	sk2m1 := coretest.AsstMsgAt("sk2", 0, "skill call", "2024-06-02T10:00:00Z")
	sk2m1.HasToolUse = true
	sk2m1.ToolCalls = []db.ToolCall{
		{SessionID: "sk2", ToolName: "Skill", Category: "Skill", SkillName: "review-code"},
	}
	coretest.InsertMessages(t, d.DB, sk2m1)

	coretest.InsertSession(t, d.DB, "sk3", "alpha", func(s *db.Session) {
		s.StartedAt = new("2024-06-03T11:00:00Z")
		s.MessageCount = 1
		s.Agent = "codex"
		s.Machine = "mac"
	})
	_, err := d.Writer().Exec(ctx,
		`UPDATE sessions SET is_automated = 1 WHERE id = 'sk3'`,
	)
	require.NoError(t, err, "mark sk3 automated")
	sk3m1 := coretest.AsstMsgAt("sk3", 0, "automated skill call", "2024-06-03T11:00:00Z")
	sk3m1.HasToolUse = true
	sk3m1.ToolCalls = []db.ToolCall{
		{SessionID: "sk3", ToolName: "Skill", Category: "Skill", SkillName: "write-tests"},
	}
	coretest.InsertMessages(t, d.DB, sk3m1)

	t.Run("Aggregates", func(t *testing.T) {
		resp, err := d.GetAnalyticsSkills(ctx, baseFilter(), "week")
		require.NoError(t, err, "GetAnalyticsSkills")
		assert.Equal(t, 5, resp.TotalSkillCalls, "TotalSkillCalls")
		assert.Equal(t, 2, resp.DistinctSkills, "DistinctSkills")
		require.Len(t, resp.BySkill, 2, "BySkill")

		review := resp.BySkill[0]
		assert.Equal(t, "review-code", review.SkillName, "SkillName")
		assert.Equal(t, 3, review.CallCount, "CallCount")
		assert.Equal(t, 2, review.SessionCount, "SessionCount")
		assert.InDelta(t, 60.0, review.Pct, 0, "Pct")
		assert.Equal(t, "2024-06-02T10:00:00Z", review.LastUsedAt, "LastUsedAt")
		assert.Equal(t, []SkillAgentBreakdown{
			{Agent: "claude", Count: 2},
			{Agent: "codex", Count: 1},
		}, review.AgentBreakdown, "AgentBreakdown")
		assert.Equal(t, []SkillProjectBreakdown{
			{Project: "alpha", Count: 2},
			{Project: "beta", Count: 1},
		}, review.ProjectBreakdown, "ProjectBreakdown")

		write := resp.BySkill[1]
		assert.Equal(t, "write-tests", write.SkillName, "trimmed SkillName")
		assert.Equal(t, 2, write.CallCount, "write CallCount")
		assert.Equal(t, 2, write.SessionCount, "write SessionCount")
		assert.InDelta(t, 40.0, write.Pct, 0, "write Pct")
		assert.Equal(t, "2024-06-03T11:00:00Z", write.LastUsedAt, "write LastUsedAt")
	})

	t.Run("Trend", func(t *testing.T) {
		resp, err := d.GetAnalyticsSkills(ctx, baseFilter(), "week")
		require.NoError(t, err, "GetAnalyticsSkills")
		require.Len(t, resp.Trend, 2, "Trend")
		assert.Equal(t, "2024-05-27", resp.Trend[0].Date, "first week")
		assert.Equal(t, 3, resp.Trend[0].BySkill["review-code"], "week 1 review")
		assert.Equal(t, 1, resp.Trend[0].BySkill["write-tests"], "week 1 write")
		assert.Equal(t, "2024-06-03", resp.Trend[1].Date, "second week")
		assert.Equal(t, 1, resp.Trend[1].BySkill["write-tests"], "week 2 write")
	})

	t.Run("Filters", func(t *testing.T) {
		f := baseFilter()
		f.Project = "alpha"
		resp, err := d.GetAnalyticsSkills(ctx, f, "week")
		require.NoError(t, err, "project GetAnalyticsSkills")
		assert.Equal(t, 4, resp.TotalSkillCalls, "project TotalSkillCalls")

		f = baseFilter()
		f.Agent = "claude"
		resp, err = d.GetAnalyticsSkills(ctx, f, "week")
		require.NoError(t, err, "agent GetAnalyticsSkills")
		assert.Equal(t, 3, resp.TotalSkillCalls, "agent TotalSkillCalls")

		f = baseFilter()
		f.Machine = "linux"
		resp, err = d.GetAnalyticsSkills(ctx, f, "week")
		require.NoError(t, err, "machine GetAnalyticsSkills")
		assert.Equal(t, 1, resp.TotalSkillCalls, "machine TotalSkillCalls")

		f = baseFilter()
		f.From = "2024-06-01"
		f.To = "2024-06-01"
		resp, err = d.GetAnalyticsSkills(ctx, f, "week")
		require.NoError(t, err, "date GetAnalyticsSkills")
		assert.Equal(t, 3, resp.TotalSkillCalls, "date TotalSkillCalls")

		f = baseFilter()
		f.ExcludeAutomated = true
		resp, err = d.GetAnalyticsSkills(ctx, f, "week")
		require.NoError(t, err, "automation GetAnalyticsSkills")
		assert.Equal(t, 4, resp.TotalSkillCalls, "automation TotalSkillCalls")
	})

	t.Run("EmptyDateRange", func(t *testing.T) {
		resp, err := d.GetAnalyticsSkills(ctx, emptyFilter(), "week")
		require.NoError(t, err, "GetAnalyticsSkills")
		assert.Equal(t, 0, resp.TotalSkillCalls, "TotalSkillCalls")
		assert.Equal(t, 0, resp.DistinctSkills, "DistinctSkills")
	})
}

func TestGetAnalyticsSkillsUsesMessageTimestamp(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	filter := db.AnalyticsFilter{
		From:     "2024-06-01",
		To:       "2024-06-30",
		Timezone: "UTC",
	}

	// Long-running session: starts early, uses the skill weeks later.
	coretest.InsertSession(t, d.DB, "lr1", "alpha", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T09:00:00Z")
		s.MessageCount = 1
		s.Agent = "claude"
	})
	lrMsg := coretest.AsstMsgAt("lr1", 0, "late skill call", "2024-06-20T15:00:00Z")
	lrMsg.HasToolUse = true
	lrMsg.ToolCalls = []db.ToolCall{
		{SessionID: "lr1", ToolName: "Skill", Category: "Skill", SkillName: "deploy"},
	}
	coretest.InsertMessages(t, d.DB, lrMsg)

	// Fallback session: skill-call message has no timestamp.
	coretest.InsertSession(t, d.DB, "fb1", "beta", func(s *db.Session) {
		s.StartedAt = new("2024-06-05T08:00:00Z")
		s.MessageCount = 1
		s.Agent = "codex"
	})
	fbMsg := coretest.AsstMsg("fb1", 0, "skill call")
	fbMsg.Timestamp = ""
	fbMsg.HasToolUse = true
	fbMsg.ToolCalls = []db.ToolCall{
		{SessionID: "fb1", ToolName: "Skill", Category: "Skill", SkillName: "build"},
	}
	coretest.InsertMessages(t, d.DB, fbMsg)

	resp, err := d.GetAnalyticsSkills(ctx, filter, "week")
	require.NoError(t, err, "GetAnalyticsSkills")
	require.Len(t, resp.BySkill, 2, "BySkill")

	bySkill := map[string]SkillUsage{}
	for _, s := range resp.BySkill {
		bySkill[s.SkillName] = s
	}

	deploy, ok := bySkill["deploy"]
	require.True(t, ok, "deploy present")
	assert.Equal(t, "2024-06-20T15:00:00Z", deploy.LastUsedAt,
		"deploy LastUsedAt uses message timestamp, not session start")

	build, ok := bySkill["build"]
	require.True(t, ok, "build present")
	assert.Equal(t, "2024-06-05T08:00:00Z", build.LastUsedAt,
		"build LastUsedAt falls back to session timestamp")

	trend := map[string]int{}
	for _, e := range resp.Trend {
		if e.BySkill["deploy"] > 0 {
			trend[e.Date] += e.BySkill["deploy"]
		}
	}
	assert.Equal(t, map[string]int{"2024-06-17": 1}, trend,
		"deploy trend bucket follows message timestamp week")
}

func TestGetAnalyticsSkillsSpreadsTrendAcrossWeeks(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	filter := db.AnalyticsFilter{
		From:     "2024-06-01",
		To:       "2024-06-30",
		Timezone: "UTC",
	}

	// One long-running session invokes the same skill in two messages
	// that fall in different weeks. Each call must bucket into its own
	// week, not roll up onto the latest message's week.
	coretest.InsertSession(t, d.DB, "sp1", "alpha", func(s *db.Session) {
		s.StartedAt = new("2024-06-03T09:00:00Z")
		s.MessageCount = 2
		s.Agent = "claude"
	})
	early := coretest.AsstMsgAt("sp1", 0, "early skill call", "2024-06-03T09:00:00Z")
	early.HasToolUse = true
	early.ToolCalls = []db.ToolCall{
		{SessionID: "sp1", ToolName: "Skill", Category: "Skill", SkillName: "deploy"},
	}
	late := coretest.AsstMsgAt("sp1", 1, "late skill call", "2024-06-17T15:00:00Z")
	late.HasToolUse = true
	late.ToolCalls = []db.ToolCall{
		{SessionID: "sp1", ToolName: "Skill", Category: "Skill", SkillName: "deploy"},
		{SessionID: "sp1", ToolName: "Skill", Category: "Skill", SkillName: "deploy"},
	}
	coretest.InsertMessages(t, d.DB, early, late)

	resp, err := d.GetAnalyticsSkills(ctx, filter, "week")
	require.NoError(t, err, "GetAnalyticsSkills")
	require.Len(t, resp.BySkill, 1, "BySkill")
	assert.Equal(t, 3, resp.BySkill[0].CallCount, "rolled-up CallCount")
	assert.Equal(t, 1, resp.BySkill[0].SessionCount, "SessionCount")

	trend := map[string]int{}
	for _, e := range resp.Trend {
		if c := e.BySkill["deploy"]; c > 0 {
			trend[e.Date] += c
		}
	}
	assert.Equal(t, map[string]int{
		"2024-06-03": 1,
		"2024-06-17": 2,
	}, trend, "each call buckets into its own message-timestamp week")
}

func TestBuildSkillsAnalyticsTrendGranularity(t *testing.T) {
	rows := []SkillAnalyticsRow{
		{SessionID: "a", SkillName: "deploy", Date: "2024-06-04", Count: 1},
		{SessionID: "a", SkillName: "deploy", Date: "2024-06-05", Count: 2},
		{SessionID: "b", SkillName: "review", Date: "2024-07-19", Count: 1},
	}

	tests := []struct {
		name        string
		granularity string
		want        []SkillTrendEntry
	}{
		{
			name:        "day keeps each date",
			granularity: "day",
			want: []SkillTrendEntry{
				{Date: "2024-06-04", BySkill: map[string]int{"deploy": 1}},
				{Date: "2024-06-05", BySkill: map[string]int{"deploy": 2}},
				{Date: "2024-07-19", BySkill: map[string]int{"review": 1}},
			},
		},
		{
			name:        "week folds onto the ISO Monday",
			granularity: "week",
			want: []SkillTrendEntry{
				{Date: "2024-06-03", BySkill: map[string]int{"deploy": 3}},
				{Date: "2024-07-15", BySkill: map[string]int{"review": 1}},
			},
		},
		{
			name:        "month folds onto the first of the month",
			granularity: "month",
			want: []SkillTrendEntry{
				{Date: "2024-06-01", BySkill: map[string]int{"deploy": 3}},
				{Date: "2024-07-01", BySkill: map[string]int{"review": 1}},
			},
		},
		{
			name:        "empty defaults to week",
			granularity: "",
			want: []SkillTrendEntry{
				{Date: "2024-06-03", BySkill: map[string]int{"deploy": 3}},
				{Date: "2024-07-15", BySkill: map[string]int{"review": 1}},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := BuildSkillsAnalytics(rows, "", "", tt.granularity)
			assert.Equal(t, tt.want, resp.Trend, "Trend buckets")
		})
	}
}

func TestBuildSkillsAnalyticsIncludesEmptyTrendBuckets(t *testing.T) {
	t.Parallel()
	rows := []SkillAnalyticsRow{
		{SessionID: "a", SkillName: "deploy", Date: "2024-06-03", Count: 2},
		{SessionID: "b", SkillName: "deploy", Date: "2024-06-17", Count: 1},
	}

	resp := BuildSkillsAnalytics(
		rows, "2024-06-03", "2024-06-17", "week",
	)

	assert.Equal(t, []SkillTrendEntry{
		{Date: "2024-06-03", BySkill: map[string]int{"deploy": 2}},
		{Date: "2024-06-10", BySkill: map[string]int{}},
		{Date: "2024-06-17", BySkill: map[string]int{"deploy": 1}},
	}, resp.Trend)
}

func TestBuildSkillsAnalyticsLastUsedChronological(t *testing.T) {
	t.Parallel()
	// The fractional-second timestamp is chronologically later but
	// lexically smaller ('.' sorts before 'Z'), so a string compare
	// would pick the wrong value.
	rows := []SkillAnalyticsRow{
		{
			SessionID: "a", SkillName: "deploy", Date: "2024-06-10",
			LastUsedAt: "2024-06-10T09:00:00Z", Count: 1,
		},
		{
			SessionID: "b", SkillName: "deploy", Date: "2024-06-10",
			LastUsedAt: "2024-06-10T09:00:00.500Z", Count: 1,
		},
	}

	resp := BuildSkillsAnalytics(rows, "", "", "week")
	require.Len(t, resp.BySkill, 1, "BySkill")
	assert.Equal(t, "2024-06-10T09:00:00.500Z",
		resp.BySkill[0].LastUsedAt,
		"LastUsedAt picks the chronologically latest timestamp")
}

func TestGetAnalyticsSkillsDateBoundaries(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	filter := db.AnalyticsFilter{From: "2024-06-01", To: "2024-06-30", Timezone: "UTC"}

	// The session starts before the range and uses the skill before,
	// inside, and after it. Only the in-range call should count.
	coretest.InsertSession(t, d.DB, "span", "alpha", func(s *db.Session) {
		s.StartedAt = new("2024-05-20T09:00:00Z")
		s.MessageCount = 3
		s.Agent = "claude"
	})
	mkCall := func(ord int, ts string) db.Message {
		m := coretest.AsstMsgAt("span", ord, "call", ts)
		m.HasToolUse = true
		m.ToolCalls = []db.ToolCall{
			{SessionID: "span", ToolName: "Skill", Category: "Skill", SkillName: "deploy"},
		}
		return m
	}
	coretest.InsertMessages(t, d.DB,
		mkCall(0, "2024-05-25T10:00:00Z"), // before From
		mkCall(1, "2024-06-10T10:00:00Z"), // in range
		mkCall(2, "2024-07-05T10:00:00Z"), // after To
	)

	resp, err := d.GetAnalyticsSkills(ctx, filter, "week")
	require.NoError(t, err, "GetAnalyticsSkills")
	require.Len(t, resp.BySkill, 1, "BySkill")
	assert.Equal(t, "deploy", resp.BySkill[0].SkillName)
	assert.Equal(t, 1, resp.BySkill[0].CallCount,
		"only the in-range call counts, even though the session started "+
			"before the range")
	assert.Equal(t, "2024-06-10T10:00:00Z", resp.BySkill[0].LastUsedAt)

	trend := map[string]int{}
	for _, e := range resp.Trend {
		if c := e.BySkill["deploy"]; c > 0 {
			trend[e.Date] += c
		}
	}
	assert.Equal(t, map[string]int{"2024-06-10": 1}, trend,
		"only the in-range week is bucketed")
}

func TestGetAnalyticsSkillsModelFilterCountsOnlyMatchingSkillCalls(
	t *testing.T,
) {
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "skill-model-1", "alpha", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T09:00:00Z")
		s.MessageCount = 2
		s.Agent = "claude"
	})

	m1 := coretest.AsstMsgAt("skill-model-1", 0, "skill call", "2024-06-01T09:00:00Z")
	m1.Model = "gpt-4o"
	m1.HasToolUse = true
	m1.ToolCalls = []db.ToolCall{
		{
			SessionID: "skill-model-1",
			ToolName:  "Skill",
			Category:  "Skill",
			SkillName: "review-code",
		},
	}

	m2 := coretest.AsstMsgAt("skill-model-1", 1, "skill call", "2024-06-01T09:05:00Z")
	m2.Model = "claude-3-5-sonnet"
	m2.HasToolUse = true
	m2.ToolCalls = []db.ToolCall{
		{
			SessionID: "skill-model-1",
			ToolName:  "Skill",
			Category:  "Skill",
			SkillName: "write-tests",
		},
	}

	coretest.InsertMessages(t, d.DB, m1, m2)

	resp, err := d.GetAnalyticsSkills(ctx, db.AnalyticsFilter{
		From: "2024-06-01", To: "2024-06-01", Timezone: "UTC",
		Model: "gpt-4o",
	}, "week")
	require.NoError(t, err, "GetAnalyticsSkills")
	assert.Equal(t, 1, resp.TotalSkillCalls, "TotalSkillCalls")
	assert.Equal(t, 1, resp.DistinctSkills, "DistinctSkills")
	require.Len(t, resp.BySkill, 1, "len(BySkill)")
	assert.Equal(t, "review-code", resp.BySkill[0].SkillName, "SkillName")
	assert.Equal(t, 1, resp.BySkill[0].CallCount, "CallCount")
	assert.Equal(t, "2024-06-01T09:00:00Z", resp.BySkill[0].LastUsedAt,
		"LastUsedAt")
}

func TestGetAnalyticsSkillsCanceled(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := coretest.CanceledCtx()
	_, err := d.GetAnalyticsSkills(ctx, baseFilter(), "week")
	coretest.RequireCanceledErr(t, err)
}

func TestActivityToolAndThinkingCounts(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "at1", "proj", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T09:00:00Z")
		s.MessageCount = 3
		s.Agent = "claude"
	})

	// User message, assistant with thinking, assistant with tool
	u := coretest.UserMsg("at1", 0, "hello")
	a1 := coretest.AsstMsg("at1", 1, "thinking response")
	a1.HasThinking = true
	a2 := coretest.AsstMsg("at1", 2, "[Read: a.go]")
	a2.HasToolUse = true
	a2.ToolCalls = []db.ToolCall{
		{SessionID: "at1", ToolName: "Read", Category: "Read"},
		{SessionID: "at1", ToolName: "Bash", Category: "Bash"},
	}
	coretest.InsertMessages(t, d.DB, u, a1, a2)

	resp := mustActivity(t, d, ctx, baseFilter(), "day")
	require.NotEmpty(t, resp.Series, "expected non-empty series")

	entry := resp.Series[0]
	assert.Equal(t, 1, entry.ThinkingMessages, "ThinkingMessages")
	assert.Equal(t, 2, entry.ToolCalls, "ToolCalls")
}

func TestActivityToolCallsRespectModelFilter(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "at-model", "proj", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T09:00:00Z")
		s.MessageCount = 2
		s.Agent = "claude"
	})

	m1 := coretest.AsstMsgAt("at-model", 0, "[Read: a.go]", "2024-06-01T09:00:00Z")
	m1.Model = "gpt-4o"
	m1.HasToolUse = true
	m1.ToolCalls = []db.ToolCall{
		{SessionID: "at-model", ToolName: "Read", Category: "Read"},
		{SessionID: "at-model", ToolName: "Bash", Category: "Bash"},
	}

	m2 := coretest.AsstMsgAt("at-model", 1, "[Grep: b.go]", "2024-06-01T09:05:00Z")
	m2.Model = "claude-3-5-sonnet"
	m2.HasToolUse = true
	m2.ToolCalls = []db.ToolCall{
		{SessionID: "at-model", ToolName: "Grep", Category: "Grep"},
	}

	coretest.InsertMessages(t, d.DB, m1, m2)

	resp := mustActivity(t, d, ctx, db.AnalyticsFilter{
		From: "2024-06-01", To: "2024-06-01", Timezone: "UTC",
		Model: "gpt-4o",
	}, "day")
	require.Len(t, resp.Series, 1, "len(Series)")
	assert.Equal(t, 1, resp.Series[0].Messages, "Messages")
	assert.Equal(t, 2, resp.Series[0].ToolCalls, "ToolCalls")
}

func TestGetAnalyticsTopSessions(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()

	t.Run("EmptyDB", func(t *testing.T) {
		resp, err := d.GetAnalyticsTopSessions(
			ctx, baseFilter(), "messages",
		)
		require.NoError(t, err, "GetAnalyticsTopSessions")
		assert.Empty(t, resp.Sessions, "len(Sessions)")
		assert.Equal(t, "messages", resp.Metric, "Metric")
	})

	stats := seedAnalyticsData(t, d)

	t.Run("ByMessages", func(t *testing.T) {
		resp, err := d.GetAnalyticsTopSessions(
			ctx, baseFilter(), "messages",
		)
		require.NoError(t, err, "GetAnalyticsTopSessions")
		require.Len(t, resp.Sessions, stats.TotalSessions,
			"len(Sessions)")
		// First should be the session with most messages (b1=30)
		assert.Equal(t, 30, resp.Sessions[0].MessageCount, "top session messages")
		assert.Equal(t, "project-beta", resp.Sessions[0].Project, "top session project")
	})

	t.Run("ByDuration", func(t *testing.T) {
		resp, err := d.GetAnalyticsTopSessions(
			ctx, baseFilter(), "duration",
		)
		require.NoError(t, err, "GetAnalyticsTopSessions")
		assert.Equal(t, "duration", resp.Metric, "Metric")
		// All seeded sessions have 1h duration except a1
		// which runs from 09:00 to midyear
		require.NotEmpty(t, resp.Sessions,
			"expected non-empty sessions")
		// All sessions should have positive duration
		for _, s := range resp.Sessions {
			assert.Greater(t, s.DurationMin, 0.0,
				"session %s duration", s.ID)
		}
	})

	t.Run("ByDurationRanksByActiveDuration", func(t *testing.T) {
		coretest.InsertSession(t, d.DB, "wall-dominant", "project-gamma", func(s *db.Session) {
			s.StartedAt = coretest.Ptr("2024-06-02T09:00:00Z")
			s.EndedAt = coretest.Ptr("2024-06-02T11:00:00Z")
			s.MessageCount = 3
		})
		coretest.InsertMessages(
			t,
			d.DB,
			coretest.UserMsgAt("wall-dominant", 0, "noop", "2024-06-02T09:00:00Z"),
			func() db.Message {
				m := coretest.AsstMsgAt(
					"wall-dominant",
					1,
					"idle wait",
					"2024-06-02T10:59:00Z",
				)
				m.HasToolUse = true
				return m
			}(),
			coretest.UserMsgAt(
				"wall-dominant",
				2,
				"done",
				"2024-06-02T11:00:00Z",
			),
			db.Message{
				SessionID: "wall-dominant", Ordinal: 3, Role: "user",
				Content: "hook output", Timestamp: "2024-06-02T11:10:00Z",
				IsSystem: true, SourceType: "attachment", SourceSubtype: "hook_success",
			},
		)

		coretest.InsertSession(t, d.DB, "actively-working", "project-gamma", func(s *db.Session) {
			s.StartedAt = coretest.Ptr("2024-06-02T09:30:00Z")
			s.EndedAt = coretest.Ptr("2024-06-02T09:50:00Z")
			s.MessageCount = 3
		})
		coretest.InsertMessages(
			t,
			d.DB,
			coretest.UserMsgAt("actively-working", 0, "start", "2024-06-02T09:30:00Z"),
			func() db.Message {
				m := coretest.AsstMsgAt(
					"actively-working",
					1,
					"tooling",
					"2024-06-02T09:35:00Z",
				)
				m.HasToolUse = true
				return m
			}(),
			coretest.UserMsgAt("actively-working", 2, "finish", "2024-06-02T09:50:00Z"),
		)

		resp, err := d.GetAnalyticsTopSessions(
			ctx, db.AnalyticsFilter{Project: "project-gamma"}, "duration",
		)
		require.NoError(t, err, "GetAnalyticsTopSessions")
		assert.Equal(t, "duration", resp.Metric, "Metric")
		require.Len(t, resp.Sessions, 2, "sessions")
		assert.Equal(t, "actively-working", resp.Sessions[0].ID, "top session by active duration")
		assert.InDelta(t, 20.0, resp.Sessions[0].DurationMin, 0, "active total duration")
		// 5 min user->asst gap + a 15 min gap capped at the 5 min idle
		// cap = 10.
		assert.InDelta(t, 10.0, resp.Sessions[0].ActiveDurationMin, 0, "active duration")
		assert.InDelta(t, 120.0, resp.Sessions[1].DurationMin, 0, "wall-only duration")
		// 119 min idle gap capped to 5 + a 1 min gap = 6, so the
		// mostly-idle 2-hour session ranks below the engaged 20-min one.
		assert.InDelta(t, 6.0, resp.Sessions[1].ActiveDurationMin, 0, "idle active duration")
	})

	t.Run("ByDurationKeepsNearTieOrderBeforeDisplayRounding", func(t *testing.T) {
		// Two sessions whose active durations differ only below the
		// display-rounding granularity (2.504 vs 2.496 min). Both render
		// as "2.5", but the raw value must decide the rank. The single
		// gap stays under the 5 min idle cap so the clamp does not
		// flatten the sub-second difference.
		coretest.InsertSession(t, d.DB, "near-tie-longer", "project-precision", func(s *db.Session) {
			s.StartedAt = coretest.Ptr("2024-06-03T09:00:00.000Z")
			s.EndedAt = coretest.Ptr("2024-06-03T09:02:30.240Z")
			s.MessageCount = 2
		})
		coretest.InsertMessages(
			t,
			d.DB,
			coretest.UserMsgAt("near-tie-longer", 0, "start", "2024-06-03T09:00:00.000Z"),
			coretest.AsstMsgAt("near-tie-longer", 1, "work", "2024-06-03T09:02:30.240Z"),
		)

		coretest.InsertSession(t, d.DB, "near-tie-shorter", "project-precision", func(s *db.Session) {
			s.StartedAt = coretest.Ptr("2024-06-03T09:00:00.000Z")
			s.EndedAt = coretest.Ptr("2024-06-03T09:02:29.760Z")
			s.MessageCount = 2
		})
		coretest.InsertMessages(
			t,
			d.DB,
			coretest.UserMsgAt("near-tie-shorter", 0, "start", "2024-06-03T09:00:00.000Z"),
			coretest.AsstMsgAt("near-tie-shorter", 1, "work", "2024-06-03T09:02:29.760Z"),
		)

		resp, err := d.GetAnalyticsTopSessions(ctx, db.AnalyticsFilter{
			Project: "project-precision",
			From:    "2024-06-03",
			To:      "2024-06-03",
		}, "duration")
		require.NoError(t, err, "GetAnalyticsTopSessions")
		require.Len(t, resp.Sessions, 2, "precision sessions")
		assert.Equal(t, "near-tie-longer", resp.Sessions[0].ID, "raw active duration should decide the rank")
		assert.InDelta(t, 2.5, resp.Sessions[0].ActiveDurationMin, 0, "display rounding")
		assert.InDelta(t, 2.5, resp.Sessions[1].ActiveDurationMin, 0, "display rounding")
	})

	t.Run("ByDurationRanksByActiveDurationInGoFallback", func(t *testing.T) {
		writes := make([]db.SessionBatchWrite, 0, 22)
		for i := range 21 {
			id := fmt.Sprintf("dst-wall-%03d", i)
			writes = append(writes, db.SessionBatchWrite{
				Session: db.Session{
					ID:               id,
					Project:          "project-dst",
					Machine:          coretest.DefaultMachine,
					Agent:            coretest.DefaultAgent,
					StartedAt:        coretest.Ptr("2026-03-10T09:00:00Z"),
					EndedAt:          coretest.Ptr("2026-03-10T11:00:00Z"),
					MessageCount:     3,
					UserMessageCount: 2,
				},
				Messages: []db.Message{
					coretest.UserMsgAt(id, 0, "noop", "2026-03-10T09:00:00Z"),
					func() db.Message {
						m := coretest.AsstMsgAt(
							id,
							1,
							"idle wait",
							"2026-03-10T10:59:00Z",
						)
						m.HasToolUse = true
						return m
					}(),
					coretest.UserMsgAt(id, 2, "done", "2026-03-10T11:00:00Z"),
				},
			})
		}
		writes = append(writes, db.SessionBatchWrite{
			Session: db.Session{
				ID:               "dst-actively-working",
				Project:          "project-dst",
				Machine:          coretest.DefaultMachine,
				Agent:            coretest.DefaultAgent,
				StartedAt:        coretest.Ptr("2026-03-10T09:30:00Z"),
				EndedAt:          coretest.Ptr("2026-03-10T09:50:00Z"),
				MessageCount:     3,
				UserMessageCount: 2,
			},
			Messages: []db.Message{
				coretest.UserMsgAt("dst-actively-working", 0, "start", "2026-03-10T09:30:00Z"),
				func() db.Message {
					m := coretest.AsstMsgAt(
						"dst-actively-working",
						1,
						"tooling",
						"2026-03-10T09:35:00Z",
					)
					m.HasToolUse = true
					return m
				}(),
				coretest.UserMsgAt("dst-actively-working", 2, "finish", "2026-03-10T09:50:00Z"),
			},
		})
		result, err := d.WriteSessionBatchAtomic(ctx, writes)
		require.NoError(t, err)
		require.Equal(t, len(writes), result.WrittenSessions)
		require.Equal(t, 3*len(writes), result.WrittenMessages)

		resp, err := d.GetAnalyticsTopSessions(ctx, db.AnalyticsFilter{
			Project:  "project-dst",
			From:     "2026-03-01",
			To:       "2026-03-31",
			Timezone: "America/New_York",
		}, "duration")
		require.NoError(t, err, "GetAnalyticsTopSessions")
		require.NotEmpty(t, resp.Sessions, "sessions")
		assert.Equal(t, "dst-actively-working", resp.Sessions[0].ID, "top session by active duration in fallback")
		// 5 + 5 (15 min gap capped at the 5 min idle cap) = 10.
		assert.InDelta(t, 10.0, resp.Sessions[0].ActiveDurationMin, 0, "fallback active duration")
	})

	t.Run("ByDurationKeepsNearTieOrderInGoFallback", func(t *testing.T) {
		// Same near-tie invariant as the SQLite SQL case, but the
		// timezone filter forces the Go fallback ranking path.
		coretest.InsertSession(t, d.DB, "dst-near-tie-longer", "project-dst-precision", func(s *db.Session) {
			s.StartedAt = coretest.Ptr("2026-03-10T09:00:00.000Z")
			s.EndedAt = coretest.Ptr("2026-03-10T09:02:30.240Z")
			s.MessageCount = 2
		})
		coretest.InsertMessages(
			t,
			d.DB,
			coretest.UserMsgAt("dst-near-tie-longer", 0, "start", "2026-03-10T09:00:00.000Z"),
			coretest.AsstMsgAt("dst-near-tie-longer", 1, "work", "2026-03-10T09:02:30.240Z"),
		)

		coretest.InsertSession(t, d.DB, "dst-near-tie-shorter", "project-dst-precision", func(s *db.Session) {
			s.StartedAt = coretest.Ptr("2026-03-10T09:00:00.000Z")
			s.EndedAt = coretest.Ptr("2026-03-10T09:02:29.760Z")
			s.MessageCount = 2
		})
		coretest.InsertMessages(
			t,
			d.DB,
			coretest.UserMsgAt("dst-near-tie-shorter", 0, "start", "2026-03-10T09:00:00.000Z"),
			coretest.AsstMsgAt("dst-near-tie-shorter", 1, "work", "2026-03-10T09:02:29.760Z"),
		)

		resp, err := d.GetAnalyticsTopSessions(ctx, db.AnalyticsFilter{
			Project:  "project-dst-precision",
			From:     "2026-03-01",
			To:       "2026-03-31",
			Timezone: "America/New_York",
		}, "duration")
		require.NoError(t, err, "GetAnalyticsTopSessions")
		require.Len(t, resp.Sessions, 2, "fallback precision sessions")
		assert.Equal(t, "dst-near-tie-longer", resp.Sessions[0].ID, "fallback should keep raw active ordering")
		assert.InDelta(t, 2.5, resp.Sessions[0].ActiveDurationMin, 0, "fallback display rounding")
		assert.InDelta(t, 2.5, resp.Sessions[1].ActiveDurationMin, 0, "fallback display rounding")
	})

	t.Run("ByDurationCapsLongGapsAndCountsGeneration", func(t *testing.T) {
		// No tool calls anywhere: under the old tool-execution-only
		// definition this session scored 0. The clamp counts every gap
		// -- model generation included -- and bounds the one long idle
		// gap at the 5 min cap: 4 (gen) + 60->5 (idle cap) + 1 = 10.
		coretest.InsertSession(t, d.DB, "clamp-mixed", "project-clamp-sql", func(s *db.Session) {
			s.StartedAt = coretest.Ptr("2024-06-04T09:00:00Z")
			s.EndedAt = coretest.Ptr("2024-06-04T10:05:00Z")
			s.MessageCount = 4
		})
		coretest.InsertMessages(
			t,
			d.DB,
			coretest.UserMsgAt("clamp-mixed", 0, "start", "2024-06-04T09:00:00Z"),
			coretest.AsstMsgAt("clamp-mixed", 1, "thinking", "2024-06-04T09:04:00Z"),
			coretest.UserMsgAt("clamp-mixed", 2, "back", "2024-06-04T10:04:00Z"),
			coretest.AsstMsgAt("clamp-mixed", 3, "reply", "2024-06-04T10:05:00Z"),
		)

		resp, err := d.GetAnalyticsTopSessions(ctx, db.AnalyticsFilter{
			Project: "project-clamp-sql",
		}, "duration")
		require.NoError(t, err, "GetAnalyticsTopSessions")
		require.Len(t, resp.Sessions, 1, "clamp session")
		assert.Equal(t, "clamp-mixed", resp.Sessions[0].ID)
		assert.InDelta(t, 65.0, resp.Sessions[0].DurationMin, 0, "wall duration")
		assert.InDelta(t, 10.0, resp.Sessions[0].ActiveDurationMin, 0, "clamped active duration")
	})

	t.Run("ByDurationCapsLongGapsAndCountsGenerationInGoFallback", func(t *testing.T) {
		// Same clamp + generation accounting as the SQLite SQL case,
		// exercised through the timezone-aware Go fallback path.
		coretest.InsertSession(t, d.DB, "dst-clamp-mixed", "project-clamp-fallback", func(s *db.Session) {
			s.StartedAt = coretest.Ptr("2026-03-10T09:00:00Z")
			s.EndedAt = coretest.Ptr("2026-03-10T10:05:00Z")
			s.MessageCount = 4
		})
		coretest.InsertMessages(
			t,
			d.DB,
			coretest.UserMsgAt("dst-clamp-mixed", 0, "start", "2026-03-10T09:00:00Z"),
			coretest.AsstMsgAt("dst-clamp-mixed", 1, "thinking", "2026-03-10T09:04:00Z"),
			coretest.UserMsgAt("dst-clamp-mixed", 2, "back", "2026-03-10T10:04:00Z"),
			coretest.AsstMsgAt("dst-clamp-mixed", 3, "reply", "2026-03-10T10:05:00Z"),
		)

		resp, err := d.GetAnalyticsTopSessions(ctx, db.AnalyticsFilter{
			Project:  "project-clamp-fallback",
			From:     "2026-03-01",
			To:       "2026-03-31",
			Timezone: "America/New_York",
		}, "duration")
		require.NoError(t, err, "GetAnalyticsTopSessions")
		require.Len(t, resp.Sessions, 1, "fallback clamp session")
		assert.Equal(t, "dst-clamp-mixed", resp.Sessions[0].ID)
		assert.InDelta(t, 65.0, resp.Sessions[0].DurationMin, 0, "wall duration")
		assert.InDelta(t, 10.0, resp.Sessions[0].ActiveDurationMin, 0, "fallback clamped active duration")
	})

	t.Run("ByDurationExcludesReversedAndEmptyTimestamps", func(t *testing.T) {
		// A reversed (ended < started) or empty-timestamp session can
		// still accumulate positive message-gap active duration, so
		// without an eligibility guard it would rank into the duration
		// list. The SQL path must reject both, matching the Go
		// fallback.
		coretest.InsertSession(t, d.DB, "elig-valid", "project-elig-sql", func(s *db.Session) {
			s.StartedAt = coretest.Ptr("2024-07-01T09:00:00Z")
			s.EndedAt = coretest.Ptr("2024-07-01T09:30:00Z")
			s.MessageCount = 2
		})
		coretest.InsertMessages(
			t, d.DB,
			coretest.UserMsgAt("elig-valid", 0, "start", "2024-07-01T09:00:00Z"),
			coretest.AsstMsgAt("elig-valid", 1, "work", "2024-07-01T09:03:00Z"),
		)

		coretest.InsertSession(t, d.DB, "elig-reversed", "project-elig-sql", func(s *db.Session) {
			s.StartedAt = coretest.Ptr("2024-07-01T10:00:00Z")
			s.EndedAt = coretest.Ptr("2024-07-01T09:00:00Z")
			s.MessageCount = 2
		})
		coretest.InsertMessages(
			t, d.DB,
			coretest.UserMsgAt("elig-reversed", 0, "start", "2024-07-01T09:00:00Z"),
			coretest.AsstMsgAt("elig-reversed", 1, "work", "2024-07-01T09:04:00Z"),
		)

		coretest.InsertSession(t, d.DB, "elig-empty", "project-elig-sql", func(s *db.Session) {
			s.StartedAt = coretest.Ptr("")
			s.EndedAt = coretest.Ptr("")
			s.MessageCount = 2
		})
		coretest.InsertMessages(
			t, d.DB,
			coretest.UserMsgAt("elig-empty", 0, "start", "2024-07-01T09:00:00Z"),
			coretest.AsstMsgAt("elig-empty", 1, "work", "2024-07-01T09:04:00Z"),
		)

		resp, err := d.GetAnalyticsTopSessions(
			ctx, db.AnalyticsFilter{Project: "project-elig-sql"}, "duration",
		)
		require.NoError(t, err, "GetAnalyticsTopSessions")
		var ids []string
		for _, s := range resp.Sessions {
			ids = append(ids, s.ID)
		}
		assert.Equal(t, []string{"elig-valid"}, ids,
			"reversed and empty duration rows must be excluded")
	})

	t.Run("ByDurationExcludesReversedAndEmptyTimestampsInGoFallback", func(t *testing.T) {
		// Same eligibility guard as the SQL path, but the timezone filter
		// forces the Go fallback ranking path. Parity matters because the
		// ranking is by message-gap active duration, which stays positive
		// regardless of reversed or missing wall-clock timestamps.
		coretest.InsertSession(t, d.DB, "elig-fb-valid", "project-elig-fb", func(s *db.Session) {
			s.StartedAt = coretest.Ptr("2026-03-12T09:00:00Z")
			s.EndedAt = coretest.Ptr("2026-03-12T09:30:00Z")
			s.MessageCount = 2
		})
		coretest.InsertMessages(
			t, d.DB,
			coretest.UserMsgAt("elig-fb-valid", 0, "start", "2026-03-12T09:00:00Z"),
			coretest.AsstMsgAt("elig-fb-valid", 1, "work", "2026-03-12T09:03:00Z"),
		)

		coretest.InsertSession(t, d.DB, "elig-fb-reversed", "project-elig-fb", func(s *db.Session) {
			s.StartedAt = coretest.Ptr("2026-03-12T10:00:00Z")
			s.EndedAt = coretest.Ptr("2026-03-12T09:00:00Z")
			s.MessageCount = 2
		})
		coretest.InsertMessages(
			t, d.DB,
			coretest.UserMsgAt("elig-fb-reversed", 0, "start", "2026-03-12T09:00:00Z"),
			coretest.AsstMsgAt("elig-fb-reversed", 1, "work", "2026-03-12T09:04:00Z"),
		)

		coretest.InsertSession(t, d.DB, "elig-fb-empty", "project-elig-fb", func(s *db.Session) {
			s.StartedAt = coretest.Ptr("")
			s.EndedAt = coretest.Ptr("")
			s.MessageCount = 2
		})
		coretest.InsertMessages(
			t, d.DB,
			coretest.UserMsgAt("elig-fb-empty", 0, "start", "2026-03-12T09:00:00Z"),
			coretest.AsstMsgAt("elig-fb-empty", 1, "work", "2026-03-12T09:04:00Z"),
		)
		// created_at is not bound by UpsertSession and otherwise defaults
		// to insertion time, which the date filter would drop before the
		// eligibility guard is reached. Pin it into the filter window so
		// this row genuinely exercises the empty-timestamp NULLIF guard
		// rather than being excluded by the date range.
		_, err := d.Writer().Exec(ctx,
			"UPDATE sessions SET created_at = ? WHERE id = ?",
			"2026-03-12T00:00:00Z", "elig-fb-empty",
		)
		require.NoError(t, err, "pin elig-fb-empty created_at")

		resp, err := d.GetAnalyticsTopSessions(ctx, db.AnalyticsFilter{
			Project:  "project-elig-fb",
			From:     "2026-03-01",
			To:       "2026-03-31",
			Timezone: "America/New_York",
		}, "duration")
		require.NoError(t, err, "GetAnalyticsTopSessions")
		var ids []string
		for _, s := range resp.Sessions {
			ids = append(ids, s.ID)
		}
		assert.Equal(t, []string{"elig-fb-valid"}, ids,
			"reversed and empty duration rows must be excluded in fallback")
	})

	t.Run("DefaultMetric", func(t *testing.T) {
		resp, err := d.GetAnalyticsTopSessions(
			ctx, baseFilter(), "",
		)
		require.NoError(t, err, "GetAnalyticsTopSessions")
		assert.Equal(t, "messages", resp.Metric, "Metric")
	})

	t.Run("ProjectFilter", func(t *testing.T) {
		f := baseFilter()
		f.Project = "project-alpha"
		resp, err := d.GetAnalyticsTopSessions(
			ctx, f, "messages",
		)
		require.NoError(t, err, "GetAnalyticsTopSessions")
		assert.Len(t, resp.Sessions, 3, "len(Sessions)")
		for _, s := range resp.Sessions {
			assert.Equal(t, "project-alpha", s.Project, "session project")
		}
	})

	t.Run("EmptyDateRange", func(t *testing.T) {
		resp, err := d.GetAnalyticsTopSessions(
			ctx, emptyFilter(), "messages",
		)
		require.NoError(t, err, "GetAnalyticsTopSessions")
		assert.Empty(t, resp.Sessions, "len(Sessions)")
	})
}

func TestGetAnalyticsTopSessionsOutputTokensUseFilteredModelTotals(
	t *testing.T,
) {
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "top-output-mixed", "alpha", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T09:00:00Z")
		s.EndedAt = new("2024-06-01T10:00:00Z")
		s.MessageCount = 2
		s.Agent = "mixed"
		s.TotalOutputTokens = 510
		s.HasTotalOutputTokens = true
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "top-output-mixed", Ordinal: 0, Role: "assistant",
			Content: "gpt", ContentLength: 3,
			Timestamp: "2024-06-01T09:00:00Z",
			Model:     "gpt-4o", OutputTokens: 10, HasOutputTokens: true,
		},
		db.Message{
			SessionID: "top-output-mixed", Ordinal: 1, Role: "assistant",
			Content: "claude", ContentLength: 6,
			Timestamp:    "2024-06-01T09:05:00Z",
			Model:        "claude-3-5-sonnet",
			OutputTokens: 500, HasOutputTokens: true,
		},
	)

	coretest.InsertSession(t, d.DB, "top-output-gpt", "alpha", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T11:00:00Z")
		s.EndedAt = new("2024-06-01T12:00:00Z")
		s.MessageCount = 1
		s.Agent = "gpt"
		s.TotalOutputTokens = 30
		s.HasTotalOutputTokens = true
	})
	coretest.InsertMessages(t, d.DB, db.Message{
		SessionID: "top-output-gpt", Ordinal: 0, Role: "assistant",
		Content: "gpt", ContentLength: 3,
		Timestamp: "2024-06-01T11:00:00Z",
		Model:     "gpt-4o", OutputTokens: 30, HasOutputTokens: true,
	})

	coretest.InsertSession(t, d.DB, "top-output-uncovered", "alpha", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T13:00:00Z")
		s.EndedAt = new("2024-06-01T14:00:00Z")
		s.MessageCount = 2
		s.Agent = "mixed"
		s.TotalOutputTokens = 900
		s.HasTotalOutputTokens = true
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "top-output-uncovered", Ordinal: 0,
			Role:    "assistant",
			Content: "gpt", ContentLength: 3,
			Timestamp: "2024-06-01T13:00:00Z",
			Model:     "gpt-4o",
		},
		db.Message{
			SessionID: "top-output-uncovered", Ordinal: 1,
			Role:    "assistant",
			Content: "claude", ContentLength: 6,
			Timestamp:    "2024-06-01T13:05:00Z",
			Model:        "claude-3-5-sonnet",
			OutputTokens: 900, HasOutputTokens: true,
		},
	)

	resp, err := d.GetAnalyticsTopSessions(ctx, db.AnalyticsFilter{
		From: "2024-06-01", To: "2024-06-01", Timezone: "UTC",
		Model: "gpt-4o",
	}, "output_tokens")
	require.NoError(t, err, "GetAnalyticsTopSessions")
	require.Len(t, resp.Sessions, 2, "len(Sessions)")
	assert.Equal(t, "top-output-gpt", resp.Sessions[0].ID, "top session")
	assert.Equal(t, 30, resp.Sessions[0].OutputTokens,
		"top OutputTokens")
	assert.Equal(t, "top-output-mixed", resp.Sessions[1].ID,
		"second session")
	assert.Equal(t, 10, resp.Sessions[1].OutputTokens,
		"second OutputTokens")
}

func TestGetAnalyticsTopSessionsDisplayName(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	rawFirst := "raw first user message"
	sessionName := "Agent generated title"
	coretest.InsertSession(t, d.DB, "session-name", "project-alpha", func(s *db.Session) {
		s.FirstMessage = &rawFirst
		s.SessionName = &sessionName
		s.StartedAt = new("2024-06-01T09:00:00Z")
		s.EndedAt = new("2024-06-01T10:00:00Z")
		s.MessageCount = 10
		s.UserMessageCount = 2
	})

	customName := "User renamed title"
	customSessionName := "Generated title hidden by rename"
	coretest.InsertSession(t, d.DB, "custom-name", "project-alpha", func(s *db.Session) {
		s.FirstMessage = &rawFirst
		s.SessionName = &customSessionName
		s.StartedAt = new("2024-06-01T11:00:00Z")
		s.EndedAt = new("2024-06-01T12:00:00Z")
		s.MessageCount = 9
		s.UserMessageCount = 2
	})
	require.NoError(t, d.RenameSession(ctx, "custom-name", &customName),
		"RenameSession")

	resp, err := d.GetAnalyticsTopSessions(
		ctx, baseFilter(), "messages",
	)
	require.NoError(t, err, "GetAnalyticsTopSessions")

	byID := map[string]TopSession{}
	for _, session := range resp.Sessions {
		byID[session.ID] = session
	}

	named, ok := byID["session-name"]
	require.True(t, ok, "session-name missing from top sessions")
	require.NotNil(t, named.DisplayName,
		"session_name should be exposed as display_name")
	assert.Equal(t, sessionName, *named.DisplayName)

	custom, ok := byID["custom-name"]
	require.True(t, ok, "custom-name missing from top sessions")
	require.NotNil(t, custom.DisplayName,
		"custom display_name should be exposed")
	assert.Equal(t, customName, *custom.DisplayName)
}

func TestGetAnalyticsTopSessionsMessagesUseFilteredModelCounts(
	t *testing.T,
) {
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "top-mixed", "alpha", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T09:00:00Z")
		s.EndedAt = new("2024-06-01T10:00:00Z")
		s.MessageCount = 3
		s.Agent = "mixed"
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "top-mixed", Ordinal: 0, Role: "assistant",
			Content: "gpt", ContentLength: 3,
			Timestamp: "2024-06-01T09:00:00Z",
			Model:     "gpt-4o",
		},
		db.Message{
			SessionID: "top-mixed", Ordinal: 1, Role: "assistant",
			Content: "claude", ContentLength: 6,
			Timestamp: "2024-06-01T09:05:00Z",
			Model:     "claude-3-5-sonnet",
		},
		db.Message{
			SessionID: "top-mixed", Ordinal: 2, Role: "assistant",
			Content: "claude", ContentLength: 6,
			Timestamp: "2024-06-01T09:06:00Z",
			Model:     "claude-3-5-sonnet",
		},
	)

	coretest.InsertSession(t, d.DB, "top-gpt", "alpha", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T11:00:00Z")
		s.EndedAt = new("2024-06-01T12:00:00Z")
		s.MessageCount = 2
		s.Agent = "gpt"
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "top-gpt", Ordinal: 0, Role: "assistant",
			Content: "gpt", ContentLength: 3,
			Timestamp: "2024-06-01T11:00:00Z",
			Model:     "gpt-4o",
		},
		db.Message{
			SessionID: "top-gpt", Ordinal: 1, Role: "assistant",
			Content: "gpt", ContentLength: 3,
			Timestamp: "2024-06-01T11:05:00Z",
			Model:     "gpt-4o",
		},
	)

	resp, err := d.GetAnalyticsTopSessions(ctx, db.AnalyticsFilter{
		From: "2024-06-01", To: "2024-06-01", Timezone: "UTC",
		Model: "gpt-4o",
	}, "messages")
	require.NoError(t, err, "GetAnalyticsTopSessions")
	require.Len(t, resp.Sessions, 2, "len(Sessions)")
	assert.Equal(t, "top-gpt", resp.Sessions[0].ID, "top session")
	assert.Equal(t, 2, resp.Sessions[0].MessageCount, "top MessageCount")
	assert.Equal(t, "top-mixed", resp.Sessions[1].ID, "second session")
	assert.Equal(t, 1, resp.Sessions[1].MessageCount, "second MessageCount")
}

func TestGetAnalyticsTopSessionsModelFilterCapsAtTen(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()

	// Twelve sessions all match the gpt-4o filter, so the model-scoped
	// re-sort drops the SQL LIMIT and ranks every matching session. The
	// caller must still cap the result at the top ten. Session i carries
	// i+1 gpt-4o assistant messages of ten output tokens each, so
	// "top-cap-11" has the most messages and the most tokens.
	for i := range 12 {
		id := fmt.Sprintf("top-cap-%d", i)
		count := i + 1
		hour := fmt.Sprintf("%02d", 8+i)
		coretest.InsertSession(t, d.DB, id, "alpha", func(s *db.Session) {
			s.StartedAt = new("2024-06-01T" + hour + ":00:00Z")
			s.EndedAt = new("2024-06-01T" + hour + ":30:00Z")
			s.MessageCount = count
			s.Agent = "gpt"
			s.TotalOutputTokens = count * 10
			s.HasTotalOutputTokens = true
		})
		msgs := make([]db.Message, count)
		for j := range msgs {
			msgs[j] = db.Message{
				SessionID: id, Ordinal: j, Role: "assistant",
				Content: "gpt", ContentLength: 3,
				Timestamp:    "2024-06-01T" + hour + ":00:00Z",
				Model:        "gpt-4o",
				OutputTokens: 10, HasOutputTokens: true,
			}
		}
		coretest.InsertMessages(t, d.DB, msgs...)
	}

	for _, metric := range []string{"messages", "output_tokens"} {
		t.Run(metric, func(t *testing.T) {
			resp, err := d.GetAnalyticsTopSessions(ctx, db.AnalyticsFilter{
				From: "2024-06-01", To: "2024-06-01", Timezone: "UTC",
				Model: "gpt-4o",
			}, metric)
			require.NoError(t, err, "GetAnalyticsTopSessions")
			require.Len(t, resp.Sessions, 10,
				"model-filtered top sessions capped at ten")
			assert.Equal(t, "top-cap-11", resp.Sessions[0].ID,
				"highest-count session ranks first")
		})
	}
}

func TestBuildWhereProjectFilter(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	seedAnalyticsData(t, d)

	t.Run("SummaryWithProject", func(t *testing.T) {
		f := baseFilter()
		f.Project = "project-alpha"
		s := mustSummary(t, d, ctx, f)
		assert.Equal(t, 3, s.TotalSessions, "TotalSessions")
	})

	t.Run("SummaryWithNonexistentProject", func(t *testing.T) {
		f := baseFilter()
		f.Project = "nonexistent"
		s := mustSummary(t, d, ctx, f)
		assert.Equal(t, 0, s.TotalSessions, "TotalSessions")
	})
}

func TestAnalyticsTerminationFilter(t *testing.T) {
	t.Run("RoundTripQueries", func(t *testing.T) {
		d := testDB(t)
		ctx := t.Context()

		start := time.Now().UTC().Add(-3 * time.Hour)
		end := start.Add(time.Hour)
		filter := db.AnalyticsFilter{From: start.Format(time.DateOnly), To: end.Format(time.DateOnly), Timezone: "UTC"}
		clean := "clean"
		pending := "tool_call_pending"
		truncated := "truncated"

		insert := func(id string, term *string) {
			coretest.InsertSession(t, d.DB, id, "p", func(s *db.Session) {
				s.StartedAt = new(start.Format(time.RFC3339))
				s.EndedAt = new(end.Format(time.RFC3339))
				s.MessageCount = 5
				s.UserMessageCount = 2
				s.TerminationStatus = term
			})
			msgs := make([]db.Message, 5)
			for i := range msgs {
				role := "user"
				if i%2 == 1 {
					role = "assistant"
				}
				msgs[i] = db.Message{
					SessionID:     id,
					Ordinal:       i,
					Role:          role,
					Content:       "msg",
					ContentLength: 3,
					Timestamp:     start.Format(time.RFC3339),
				}
			}
			coretest.InsertMessages(t, d.DB, msgs...)
		}

		insert("c1", &clean)
		insert("c2", &clean)
		insert("p1", &pending)
		insert("t1", &truncated)
		insert("n1", nil)

		collect := func(termination string) []string {
			f := filter
			f.Termination = termination
			resp, err := d.GetAnalyticsTopSessions(
				ctx, f, "messages",
			)
			require.NoError(t, err,
				"GetAnalyticsTopSessions(%q)", termination)
			ids := make([]string, len(resp.Sessions))
			for i, s := range resp.Sessions {
				ids[i] = s.ID
			}
			return ids
		}

		cases := []struct {
			name        string
			termination string
			want        []string
		}{
			{"all", "", []string{"c1", "c2", "p1", "t1", "n1"}},
			{"clean", "clean", []string{"c1", "c2"}},
			{"unclean", "unclean", []string{"p1", "t1"}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got := collect(tc.termination)
				coretest.AssertStringSetsEqual(t, got, tc.want)
			})
		}

		t.Run("TopSessionsCarriesTerminationStatus", func(t *testing.T) {
			f := filter
			f.Termination = "clean"
			resp, err := d.GetAnalyticsTopSessions(
				ctx, f, "messages",
			)
			require.NoError(t, err, "GetAnalyticsTopSessions")
			require.NotEmpty(t, resp.Sessions,
				"expected sessions, got 0")
			for _, s := range resp.Sessions {
				if !assert.NotNil(t, s.TerminationStatus,
					"session %s TerminationStatus want clean",
					s.ID) {
					continue
				}
				assert.Equal(t, "clean", *s.TerminationStatus,
					"session %s TerminationStatus", s.ID)
			}
		})

		t.Run("SummaryFilteredByTermination", func(t *testing.T) {
			f := filter
			f.Termination = "unclean"
			s := mustSummary(t, d, ctx, f)
			assert.Equal(t, 2, s.TotalSessions, "TotalSessions")
		})
	})
}

// TestTerminationFilterEmptyEndedAt guards the shared SQLite termination
// activity expression. A flagged session whose ended_at was persisted as the
// empty string must still classify by its started_at fallback. Before the fix
// strftime('%s', ”) returned NULL, silently dropping such sessions from the
// active, stale, and unclean scopes that analytics and session selection share
// (usage already used the NULLIF form, so the two diverged).
func TestTerminationFilterEmptyEndedAt(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	pending := "tool_call_pending"
	start := time.Now().UTC().Add(-3 * time.Hour)
	oldStart := start.Format(time.RFC3339)

	// Two flagged sessions old enough to be "unclean": one with a normal
	// ended_at (control) and one whose ended_at is the empty string.
	seed := func(id, ended string) {
		coretest.InsertSession(t, d.DB, id, "p", func(s *db.Session) {
			s.StartedAt = new(oldStart)
			s.EndedAt = new(ended)
			s.MessageCount = 4
			s.UserMessageCount = 2
			s.TerminationStatus = &pending
		})
		coretest.InsertMessages(t, d.DB, db.Message{
			SessionID: id, Ordinal: 0, Role: "assistant",
			Content: "m", ContentLength: 1, Timestamp: oldStart,
		})
	}
	seed("ended", start.Add(time.Hour).Format(time.RFC3339))
	seed("untimed", "")

	// Analytics termination filter.
	f := db.AnalyticsFilter{From: start.Format(time.DateOnly), To: start.Add(time.Hour).Format(time.DateOnly), Timezone: "UTC"}
	f.Termination = "unclean"
	resp, err := d.GetAnalyticsTopSessions(ctx, f, "messages")
	require.NoError(t, err, "GetAnalyticsTopSessions unclean")
	analyticsIDs := make([]string, len(resp.Sessions))
	for i, s := range resp.Sessions {
		analyticsIDs[i] = s.ID
	}
	assert.ElementsMatch(t, []string{"ended", "untimed"}, analyticsIDs,
		"analytics unclean must include the empty-ended_at session")

	// Session-selection termination filter shares the same expression.
	page, err := listingdb.New(d.DB).ListSessions(ctx, db.SessionFilter{
		Termination: "unclean", Limit: 50,
	})
	require.NoError(t, err, "ListSessions unclean")
	sessionIDs := make([]string, len(page.Sessions))
	for i, s := range page.Sessions {
		sessionIDs[i] = s.ID
	}
	assert.ElementsMatch(t, []string{"ended", "untimed"}, sessionIDs,
		"session list unclean must include the empty-ended_at session")
}

func TestTimeFilter(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()

	// Create sessions with messages at known day/hour combos.
	// 2024-06-01 = Saturday (ISO dow 5)
	// 2024-06-03 = Monday   (ISO dow 0)
	coretest.InsertSession(t, d.DB, "tf1", "proj", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T09:00:00Z")
		s.EndedAt = new("2024-06-01T10:00:00Z")
		s.MessageCount = 2
		s.Agent = "claude"
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "tf1", Ordinal: 0, Role: "user",
			Timestamp: "2024-06-01T09:05:00Z",
			Content:   "hello", ContentLength: 5,
		},
		db.Message{
			SessionID: "tf1", Ordinal: 1, Role: "assistant",
			Timestamp: "2024-06-01T09:10:00Z",
			Content:   "hi", ContentLength: 2,
		},
	)

	coretest.InsertSession(t, d.DB, "tf2", "proj", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T14:00:00Z")
		s.EndedAt = new("2024-06-01T15:00:00Z")
		s.MessageCount = 1
		s.Agent = "claude"
	})
	coretest.InsertMessages(t, d.DB, db.Message{
		SessionID: "tf2", Ordinal: 0, Role: "user",
		Timestamp: "2024-06-01T14:05:00Z",
		Content:   "world", ContentLength: 5,
	})

	coretest.InsertSession(t, d.DB, "tf3", "proj", func(s *db.Session) {
		s.StartedAt = new("2024-06-03T09:00:00Z")
		s.EndedAt = new("2024-06-03T10:00:00Z")
		s.MessageCount = 1
		s.Agent = "claude"
	})
	coretest.InsertMessages(t, d.DB, db.Message{
		SessionID: "tf3", Ordinal: 0, Role: "user",
		Timestamp: "2024-06-03T09:30:00Z",
		Content:   "test", ContentLength: 4,
	})

	f := db.AnalyticsFilter{
		From:     "2024-06-01",
		To:       "2024-06-03",
		Timezone: "UTC",
	}

	t.Run("FilterByHour", func(t *testing.T) {
		ff := f
		hour := 9
		ff.Hour = &hour
		s := mustSummary(t, d, ctx, ff)
		// tf1 and tf3 have messages at hour 9
		assert.Equal(t, 2, s.TotalSessions, "TotalSessions")
	})

	t.Run("FilterByDow", func(t *testing.T) {
		ff := f
		dow := 5 // Saturday
		ff.DayOfWeek = &dow
		s := mustSummary(t, d, ctx, ff)
		// tf1 and tf2 are on Saturday
		assert.Equal(t, 2, s.TotalSessions, "TotalSessions")
	})

	t.Run("FilterByDowAndHour", func(t *testing.T) {
		ff := f
		dow := 5
		hour := 14
		ff.DayOfWeek = &dow
		ff.Hour = &hour
		s := mustSummary(t, d, ctx, ff)
		// Only tf2 has messages on Saturday at hour 14
		assert.Equal(t, 1, s.TotalSessions, "TotalSessions")
	})

	t.Run("FilterByWeekHours", func(t *testing.T) {
		ff := f
		var err error
		// Saturday 14:00 and Monday 09:00: tf2 and tf3, but not tf1,
		// which is on Saturday at 09:00.
		ff.WeekHours, err = db.ParseWeekHours("134,9")
		require.NoError(t, err)
		assert.Equal(t, 2, mustSummary(t, d, ctx, ff).TotalSessions, "UTC")

		// The same hours in New York are four hours later in UTC.
		ff.Timezone = "America/New_York"
		assert.Equal(t, 0, mustSummary(t, d, ctx, ff).TotalSessions, "New York")
		ff.WeekHours, err = db.ParseWeekHours("130")
		require.NoError(t, err)
		assert.Equal(t, 1, mustSummary(t, d, ctx, ff).TotalSessions, "Saturday 10:00 New York")

		// Top sessions apply the filter in SQL rather than in Go.
		top := func(tz, hours string) []string {
			ff := f
			ff.Timezone = tz
			ff.WeekHours, err = db.ParseWeekHours(hours)
			require.NoError(t, err)
			resp, err := d.GetAnalyticsTopSessions(ctx, ff, "messages")
			require.NoError(t, err)
			ids := []string{}
			for _, session := range resp.Sessions {
				ids = append(ids, session.ID)
			}
			return ids
		}
		assert.ElementsMatch(t, []string{"tf2", "tf3"}, top("UTC", "134,9"))
		assert.Empty(t, top("America/New_York", "134,9"))
		assert.Equal(t, []string{"tf2"}, top("America/New_York", "130"))
	})

	t.Run("NoTimeFilter", func(t *testing.T) {
		s := mustSummary(t, d, ctx, f)
		// All 3 sessions
		assert.Equal(t, 3, s.TotalSessions, "TotalSessions")
	})
}

func TestAnalyticsFilterAgentAndMinUserMessages(
	t *testing.T,
) {
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "c1", "proj", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T09:00:00Z")
		s.EndedAt = new("2024-06-01T10:00:00Z")
		s.MessageCount = 10
		s.UserMessageCount = 5
		s.Agent = "claude"
	})
	coretest.InsertSession(t, d.DB, "c2", "proj", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T11:00:00Z")
		s.EndedAt = new("2024-06-01T12:00:00Z")
		s.MessageCount = 4
		s.UserMessageCount = 1
		s.Agent = "claude"
	})
	coretest.InsertSession(t, d.DB, "x1", "proj", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T14:00:00Z")
		s.EndedAt = new("2024-06-01T15:00:00Z")
		s.MessageCount = 20
		s.UserMessageCount = 8
		s.Agent = "codex"
	})

	f := baseFilter()

	t.Run("NoFilters", func(t *testing.T) {
		s := mustSummary(t, d, ctx, f)
		assert.Equal(t, 3, s.TotalSessions, "TotalSessions")
	})

	t.Run("AgentOnly", func(t *testing.T) {
		af := f
		af.Agent = "claude"
		s := mustSummary(t, d, ctx, af)
		assert.Equal(t, 2, s.TotalSessions, "TotalSessions")
	})

	t.Run("MinUserMessagesOnly", func(t *testing.T) {
		af := f
		af.MinUserMessages = 5
		s := mustSummary(t, d, ctx, af)
		assert.Equal(t, 2, s.TotalSessions, "TotalSessions")
	})

	t.Run("AgentAndMinUserMessages", func(t *testing.T) {
		af := f
		af.Agent = "claude"
		af.MinUserMessages = 2
		s := mustSummary(t, d, ctx, af)
		assert.Equal(t, 1, s.TotalSessions, "TotalSessions")
	})

	t.Run("ActiveSince", func(t *testing.T) {
		af := f
		af.ActiveSince = "2024-06-01T13:00:00Z"
		s := mustSummary(t, d, ctx, af)
		assert.Equal(t, 1, s.TotalSessions, "TotalSessions")
	})
}

func TestAutonomyExcludesSystemMessages(t *testing.T) {
	t.Parallel()
	d := testDB(t)

	coretest.InsertSession(t, d.DB, "s1", "proj", func(s *db.Session) {
		s.Agent = "zencoder"
		s.StartedAt = new(coretest.TsMidYear)
		s.EndedAt = new(coretest.TsMidYear)
		s.MessageCount = 4
	})

	msgs := []db.Message{
		{
			SessionID: "s1", Ordinal: 0, Role: "user",
			Content: "system banner", ContentLength: 13,
			Timestamp: coretest.TsMidYear, IsSystem: true,
		},
		{
			SessionID: "s1", Ordinal: 1, Role: "user",
			Content: "real question", ContentLength: 13,
			Timestamp: coretest.TsMidYear,
		},
		{
			SessionID: "s1", Ordinal: 2, Role: "assistant",
			Content: "answer", ContentLength: 6,
			Timestamp: coretest.TsMidYear, HasToolUse: true,
		},
		{
			SessionID: "s1", Ordinal: 3, Role: "user",
			Content: "finish marker", ContentLength: 13,
			Timestamp: coretest.TsMidYear, IsSystem: true,
		},
	}
	coretest.InsertMessages(t, d.DB, msgs...)

	resp, err := d.GetAnalyticsSessionShape(
		t.Context(),
		db.AnalyticsFilter{
			From: "2024-01-01", To: "2024-12-31",
		},
	)
	coretest.RequireNoError(t, err, "GetAnalyticsSessionShape")

	// The autonomy ratio should be based on 1 real user message
	// (not 3), yielding ratio = 1/1 = 1.0 -> bucket "1-2".
	for _, b := range resp.AutonomyDistribution {
		if b.Label == "1-2" && b.Count == 1 {
			return // found the expected bucket
		}
	}
	assert.Failf(t, "missing autonomy bucket",
		"expected autonomy bucket '1-2' with count 1, got %v",
		resp.AutonomyDistribution)
}

func TestActivityExcludesSystemUserMessages(t *testing.T) {
	t.Parallel()
	d := testDB(t)

	coretest.InsertSession(t, d.DB, "s1", "proj", func(s *db.Session) {
		s.Agent = "zencoder"
		s.StartedAt = new(coretest.TsMidYear)
		s.EndedAt = new(coretest.TsMidYear)
		s.MessageCount = 3
	})

	msgs := []db.Message{
		{
			SessionID: "s1", Ordinal: 0, Role: "user",
			Content: "system banner", ContentLength: 13,
			Timestamp: coretest.TsMidYear, IsSystem: true,
		},
		{
			SessionID: "s1", Ordinal: 1, Role: "user",
			Content: "real question", ContentLength: 13,
			Timestamp: coretest.TsMidYear,
		},
		{
			SessionID: "s1", Ordinal: 2, Role: "assistant",
			Content: "answer", ContentLength: 6,
			Timestamp: coretest.TsMidYear,
		},
	}
	coretest.InsertMessages(t, d.DB, msgs...)

	resp, err := d.GetAnalyticsActivity(
		t.Context(),
		db.AnalyticsFilter{
			From: "2024-01-01", To: "2024-12-31",
		},
		"day",
	)
	coretest.RequireNoError(t, err, "GetAnalyticsActivity")

	require.Len(t, resp.Series, 1, "len")
	entry := resp.Series[0]
	// 3 total messages but only 1 real user message
	assert.Equal(t, 3, entry.Messages, "Messages")
	assert.Equal(t, 1, entry.UserMessages, "UserMessages")
	assert.Equal(t, 1, entry.AssistantMessages, "AssistantMessages")
}

func TestActivityRoleSplitOnSingleRoleDays(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	sessions := []struct {
		id   string
		ts   string
		msgs []db.Message
	}{
		{"assistant-only", "2024-06-01T10:00:00Z", []db.Message{
			{Role: "assistant", Content: "a"},
			{Role: "assistant", Content: "b"},
		}},
		{"system-only", "2024-06-02T10:00:00Z", []db.Message{
			{Role: "user", Content: "banner", IsSystem: true},
			{Role: "user", Content: "marker", IsSystem: true},
		}},
		{"mixed", "2024-06-03T10:00:00Z", []db.Message{
			{Role: "user", Content: "question"},
			{Role: "user", Content: "banner", IsSystem: true},
			{Role: "user", Content: "result", SourceSubtype: "tool_result"},
			{Role: "assistant", Content: "answer"},
		}},
	}
	for _, sess := range sessions {
		coretest.InsertSession(t, d.DB, sess.id, "proj", func(s *db.Session) {
			s.StartedAt = new(sess.ts)
			s.EndedAt = new(sess.ts)
			s.MessageCount = len(sess.msgs)
		})
		for i := range sess.msgs {
			sess.msgs[i].SessionID = sess.id
			sess.msgs[i].Ordinal = i
			sess.msgs[i].Timestamp = sess.ts
			sess.msgs[i].ContentLength = len(sess.msgs[i].Content)
		}
		coretest.InsertMessages(t, d.DB, sess.msgs...)
	}

	resp, err := d.GetAnalyticsActivity(t.Context(), db.AnalyticsFilter{
		From: "2024-06-01", To: "2024-06-03", Timezone: "UTC",
	}, "day")
	require.NoError(t, err)
	require.Len(t, resp.Series, 3)

	tests := []struct {
		date                             string
		messages, user, assistant, other int
	}{
		{"2024-06-01", 2, 0, 2, 0},
		{"2024-06-02", 2, 0, 0, 2},
		{"2024-06-03", 4, 1, 1, 2},
	}
	for i, tt := range tests {
		entry := resp.Series[i]
		assert.Equal(t, tt.date, entry.Date)
		assert.Equal(t, tt.messages, entry.Messages, tt.date)
		assert.Equal(t, tt.user, entry.UserMessages, tt.date)
		assert.Equal(t, tt.assistant, entry.AssistantMessages, tt.date)
		assert.Equal(t, tt.other,
			entry.Messages-entry.UserMessages-entry.AssistantMessages, tt.date)
	}
}

func TestGetAnalyticsSignals(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()

	t.Run("EmptyDB", func(t *testing.T) {
		resp, err := d.GetAnalyticsSignals(ctx, baseFilter())
		require.NoError(t, err, "GetAnalyticsSignals")
		assertEq(t, "ScoredSessions", resp.ScoredSessions, 0)
		assertEq(t, "UnscoredSessions",
			resp.UnscoredSessions, 0)
		assertEq(t, "len(Trend)", len(resp.Trend), 0)
		assertEq(t, "len(ByAgent)", len(resp.ByAgent), 0)
		assertEq(t, "len(ByProject)", len(resp.ByProject), 0)
	})

	// Seed sessions with signal data.
	// UpsertSession only writes core fields; signal columns
	// are written by UpdateSessionSignals.
	coretest.InsertSession(t, d.DB, "sig1", "alpha", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T09:00:00Z")
		s.MessageCount = 10
		s.Agent = "claude"
	})
	cp1 := 0.6
	coretest.UpdateSignals(t, d.DB, "sig1", db.SessionSignalUpdate{
		HealthScore:            new(85),
		HealthGrade:            new("B"),
		Outcome:                "completed",
		OutcomeConfidence:      "high",
		ToolFailureSignalCount: 2,
		ToolRetryCount:         1,
		CompactionCount:        1,
		ContextPressureMax:     &cp1,
		QualitySignals: db.QualitySignals{
			Version:                     db.CurrentQualitySignalVersion,
			ShortPromptCount:            2,
			UnstructuredStart:           true,
			MissingSuccessCriteriaCount: 1,
			DuplicatePromptCount:        1,
		},
	})
	coretest.InsertSession(t, d.DB, "sig2", "alpha", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T14:00:00Z")
		s.MessageCount = 5
		s.Agent = "codex"
	})
	cp2 := 0.9
	coretest.UpdateSignals(t, d.DB, "sig2", db.SessionSignalUpdate{
		HealthScore:            new(45),
		HealthGrade:            new("D"),
		Outcome:                "errored",
		OutcomeConfidence:      "medium",
		ToolFailureSignalCount: 5,
		ToolRetryCount:         3,
		EditChurnCount:         2,
		ContextPressureMax:     &cp2,
		QualitySignals: db.QualitySignals{
			Version:                  db.CurrentQualitySignalVersion,
			MissingVerificationCount: 1,
			NoCodeContextCount:       1,
			RunawayToolLoopCount:     1,
		},
	})
	coretest.InsertSession(t, d.DB, "sig3", "beta", func(s *db.Session) {
		s.StartedAt = new("2024-06-02T10:00:00Z")
		s.MessageCount = 8
		s.Agent = "claude"
	})
	coretest.UpdateSignals(t, d.DB, "sig3", db.SessionSignalUpdate{
		Outcome:           "abandoned",
		OutcomeConfidence: "low",
		CompactionCount:   3,
		// No health score (unscored)
	})

	t.Run("ScoredVsUnscored", func(t *testing.T) {
		resp, err := d.GetAnalyticsSignals(ctx, baseFilter())
		require.NoError(t, err, "GetAnalyticsSignals")
		assertEq(t, "ScoredSessions", resp.ScoredSessions, 2)
		assertEq(t, "UnscoredSessions",
			resp.UnscoredSessions, 1)
	})

	t.Run("GradeDistribution", func(t *testing.T) {
		resp, err := d.GetAnalyticsSignals(ctx, baseFilter())
		require.NoError(t, err, "GetAnalyticsSignals")
		assertEq(t, "grade B", resp.GradeDistribution["B"], 1)
		assertEq(t, "grade D", resp.GradeDistribution["D"], 1)
	})

	t.Run("AvgHealthScore", func(t *testing.T) {
		resp, err := d.GetAnalyticsSignals(ctx, baseFilter())
		require.NoError(t, err, "GetAnalyticsSignals")
		require.NotNil(t, resp.AvgHealthScore, "AvgHealthScore")
		// (85 + 45) / 2 = 65.0
		assertEq(t, "AvgHealthScore",
			*resp.AvgHealthScore, 65.0)
	})

	t.Run("QualityHealth", func(t *testing.T) {
		resp, err := d.GetAnalyticsSignals(ctx, baseFilter())
		if err != nil {
			require.NoError(t, err, "GetAnalyticsSignals")
		}
		assertEq(t, "ComputedSessions",
			resp.QualityHealth.ComputedSessions, 2)
		assertEq(t, "ShortPromptCount total",
			resp.QualityHealth.Totals.ShortPromptCount, 2)
		assertEq(t, "ShortPromptCount sessions",
			resp.QualityHealth.SessionsWithSignal.ShortPromptCount, 1)
		assertEq(t, "UnstructuredStart total",
			resp.QualityHealth.Totals.UnstructuredStart, 1)
		assertEq(t, "MissingSuccessCriteriaCount total",
			resp.QualityHealth.Totals.MissingSuccessCriteriaCount, 1)
		assertEq(t, "MissingVerificationCount total",
			resp.QualityHealth.Totals.MissingVerificationCount, 1)
		assertEq(t, "DuplicatePromptCount total",
			resp.QualityHealth.Totals.DuplicatePromptCount, 1)
		assertEq(t, "NoCodeContextCount total",
			resp.QualityHealth.Totals.NoCodeContextCount, 1)
		assertEq(t, "RunawayToolLoopCount total",
			resp.QualityHealth.Totals.RunawayToolLoopCount, 1)
	})

	t.Run("OutcomeDistribution", func(t *testing.T) {
		resp, err := d.GetAnalyticsSignals(ctx, baseFilter())
		require.NoError(t, err, "GetAnalyticsSignals")
		assertEq(t, "completed",
			resp.OutcomeDistribution["completed"], 1)
		assertEq(t, "errored",
			resp.OutcomeDistribution["errored"], 1)
		assertEq(t, "abandoned",
			resp.OutcomeDistribution["abandoned"], 1)
	})

	t.Run("ToolHealth", func(t *testing.T) {
		resp, err := d.GetAnalyticsSignals(ctx, baseFilter())
		require.NoError(t, err, "GetAnalyticsSignals")
		// 2 + 5 + 0 = 7
		assertEq(t, "TotalFailureSignals",
			resp.ToolHealth.TotalFailureSignals, 7)
		// 1 + 3 + 0 = 4
		assertEq(t, "TotalRetries",
			resp.ToolHealth.TotalRetries, 4)
		// 0 + 2 + 0 = 2
		assertEq(t, "TotalEditChurn",
			resp.ToolHealth.TotalEditChurn, 2)
		// sig1 and sig2 have failures
		assertEq(t, "SessionsWithFailures",
			resp.ToolHealth.SessionsWithFailures, 2)
	})

	t.Run("ContextHealth", func(t *testing.T) {
		resp, err := d.GetAnalyticsSignals(ctx, baseFilter())
		require.NoError(t, err, "GetAnalyticsSignals")
		// sig1 (1) and sig3 (3) have compaction > 0
		assertEq(t, "SessionsWithCompaction",
			resp.ContextHealth.SessionsWithCompaction, 2)
		// sig1 and sig2 have context_pressure_max
		assertEq(t, "SessionsWithContextData",
			resp.ContextHealth.SessionsWithContextData, 2)
		// sig2 has pressure >= 0.8
		assertEq(t, "HighPressureSessions",
			resp.ContextHealth.HighPressureSessions, 1)
	})

	t.Run("Trend", func(t *testing.T) {
		resp, err := d.GetAnalyticsSignals(ctx, baseFilter())
		require.NoError(t, err, "GetAnalyticsSignals")
		// 2 dates: 2024-06-01 (2 sessions), 2024-06-02 (1)
		assertEq(t, "len(Trend)", len(resp.Trend), 2)
		// Sorted by date
		assertEq(t, "Trend[0].Date",
			resp.Trend[0].Date, "2024-06-01")
		assertEq(t, "Trend[0].SessionCount",
			resp.Trend[0].SessionCount, 2)
		assertEq(t, "Trend[0].Completed",
			resp.Trend[0].Completed, 1)
		assertEq(t, "Trend[0].Errored",
			resp.Trend[0].Errored, 1)
		assertEq(t, "Trend[1].Date",
			resp.Trend[1].Date, "2024-06-02")
		assertEq(t, "Trend[1].Abandoned",
			resp.Trend[1].Abandoned, 1)
	})

	t.Run("ByAgent", func(t *testing.T) {
		resp, err := d.GetAnalyticsSignals(ctx, baseFilter())
		require.NoError(t, err, "GetAnalyticsSignals")
		// 2 agents: claude (2 sessions), codex (1)
		assertEq(t, "len(ByAgent)", len(resp.ByAgent), 2)
		// Alphabetical: claude first
		assertEq(t, "ByAgent[0].Agent",
			resp.ByAgent[0].Agent, "claude")
		assertEq(t, "ByAgent[0].SessionCount",
			resp.ByAgent[0].SessionCount, 2)
		assertEq(t, "ByAgent[1].Agent",
			resp.ByAgent[1].Agent, "codex")
	})

	t.Run("ByProject", func(t *testing.T) {
		resp, err := d.GetAnalyticsSignals(ctx, baseFilter())
		require.NoError(t, err, "GetAnalyticsSignals")
		// 2 projects: alpha (2), beta (1)
		// Sorted by session count desc
		assertEq(t, "len(ByProject)", len(resp.ByProject), 2)
		assertEq(t, "ByProject[0].Project",
			resp.ByProject[0].Project, "alpha")
		assertEq(t, "ByProject[0].SessionCount",
			resp.ByProject[0].SessionCount, 2)
	})

	t.Run("ProjectFilter", func(t *testing.T) {
		f := baseFilter()
		f.Project = "beta"
		resp, err := d.GetAnalyticsSignals(ctx, f)
		require.NoError(t, err, "GetAnalyticsSignals")
		assertEq(t, "ScoredSessions", resp.ScoredSessions, 0)
		assertEq(t, "UnscoredSessions",
			resp.UnscoredSessions, 1)
		assertEq(t, "len(ByProject)", len(resp.ByProject), 1)
	})

	t.Run("EmptyDateRange", func(t *testing.T) {
		resp, err := d.GetAnalyticsSignals(
			ctx, emptyFilter(),
		)
		require.NoError(t, err, "GetAnalyticsSignals")
		assertEq(t, "ScoredSessions", resp.ScoredSessions, 0)
	})
}

func TestBuildSignalExamplesUsesObservedOrdinal(t *testing.T) {
	tests := []struct {
		name   string
		signal string
		row    SignalRow
		msgs   []SignalMessage
		want   int
	}{
		{
			name:   "short prompts skip controls",
			signal: "short_prompt_count",
			row: SignalRow{
				ID:               "short",
				ShortPromptCount: 1,
			},
			msgs: []SignalMessage{
				{SessionID: "short", Ordinal: 0, Role: "user", Content: "yes"},
				{SessionID: "short", Ordinal: 1, Role: "user", SourceSubtype: "tool_result", Content: "failed"},
				{SessionID: "short", Ordinal: 3, Role: "user", Content: "fix bug"},
			},
			want: 3,
		},
		{
			name:   "short prompts skip session commands",
			signal: "short_prompt_count",
			row:    SignalRow{ID: "clear", ShortPromptCount: 1},
			msgs: []SignalMessage{
				{SessionID: "clear", Ordinal: 0, Role: "user", Content: "/clear"},
				{SessionID: "clear", Ordinal: 1, Role: "user", Content: "fix bug"},
			},
			want: 1,
		},
		{
			name:   "short prompts skip command envelopes and their output",
			signal: "short_prompt_count",
			row:    SignalRow{ID: "envelope", ShortPromptCount: 1},
			msgs: []SignalMessage{
				{SessionID: "envelope", Ordinal: 0, Role: "user", Content: "<command-name>/model</command-name>\n<command-args></command-args>"},
				{SessionID: "envelope", Ordinal: 1, Role: "user", Content: "<local-command-stdout>Set model to opus</local-command-stdout>"},
				{SessionID: "envelope", Ordinal: 2, Role: "user", Content: "fix bug"},
			},
			want: 2,
		},
		{
			name:   "short prompts skip ticket lookups",
			signal: "short_prompt_count",
			row:    SignalRow{ID: "ticket", ShortPromptCount: 1},
			msgs: []SignalMessage{
				{SessionID: "ticket", Ordinal: 0, Role: "user", Content: "check ENG-123", Timestamp: "2026-05-27T10:00:00Z"},
				{SessionID: "ticket", Ordinal: 1, Role: "assistant", Content: "Read it.", Timestamp: "2026-05-27T10:01:00Z"},
				{SessionID: "ticket", Ordinal: 2, Role: "user", Content: "fix docs", Timestamp: "2026-05-27T11:00:00Z"},
			},
			want: 2,
		},
		{
			name:   "unstructured start skips session commands",
			signal: "unstructured_start",
			row:    SignalRow{ID: "start", UnstructuredStart: true},
			msgs: []SignalMessage{
				{SessionID: "start", Ordinal: 0, Role: "user", Content: "/clear"},
				{SessionID: "start", Ordinal: 1, Role: "user", Content: "Fix the backend bug in the parser."},
			},
			want: 1,
		},
		{
			name:   "repeated prompts point at repeat",
			signal: "duplicate_prompt_count",
			row: SignalRow{
				ID:                   "repeat",
				DuplicatePromptCount: 1,
			},
			msgs: []SignalMessage{
				{SessionID: "repeat", Ordinal: 0, Role: "user", Content: "Fix the backend test."},
				{SessionID: "repeat", Ordinal: 2, Role: "user", Content: "Fix the backend test."},
			},
			want: 2,
		},
		{
			name:   "tool signals point at tool turn",
			signal: "tool_failure_signals",
			row: SignalRow{
				ID:                     "tool",
				ToolFailureSignalCount: 1,
			},
			msgs: []SignalMessage{
				{SessionID: "tool", Ordinal: 0, Role: "user", Content: "run tests"},
				{SessionID: "tool", Ordinal: 4, Role: "assistant", HasToolUse: true},
			},
			want: 4,
		},
		{
			name:   "outcomes point at last observed turn",
			signal: "outcome_errored",
			row: SignalRow{
				ID:      "outcome",
				Outcome: "errored",
			},
			msgs: []SignalMessage{
				{SessionID: "outcome", Ordinal: 0, Role: "user", Content: "start"},
				{SessionID: "outcome", Ordinal: 6, Role: "assistant", Content: "failed"},
				{SessionID: "outcome", Ordinal: 7, Role: "user", SourceSubtype: "tool_result", Content: "tool output"},
			},
			want: 6,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			examples := BuildSignalExamples(
				[]SignalRow{tt.row},
				map[string][]SignalMessage{tt.row.ID: tt.msgs},
				tt.signal,
			)
			if len(examples) != 1 {
				require.Len(t, examples, 1, "examples")
			}
			if examples[0].MessageOrdinal == nil {
				require.NotNil(t, examples[0].MessageOrdinal, "MessageOrdinal")
			}
			if *examples[0].MessageOrdinal != tt.want {
				require.Equal(t, tt.want, *examples[0].MessageOrdinal, "MessageOrdinal")
			}
		})
	}
}

// TestBuildSignalExamplesExcerptStaysRuneAligned pins the excerpt that
// reaches the API to whole characters. The 180-byte budget cuts at byte
// 177, so content whose 177th byte is a continuation byte used to come
// back as invalid UTF-8 and encoding/json rewrote the split character
// into U+FFFD.
func TestBuildSignalExamplesExcerptStaysRuneAligned(t *testing.T) {
	tests := []struct {
		name string
		// content is the message body the panel draws its
		// excerpt from.
		content string
		// minBytes guards against backing up further than the
		// widest rune: a truncated excerpt spends 3 bytes on the
		// ellipsis and gives up at most 3 more to reach a
		// boundary.
		minBytes int
	}{
		{
			// The ten-byte lead shifts byte 177 into the middle
			// of a three-byte character.
			name:     "han after ascii lead",
			content:  "Fix this: " + strings.Repeat("这个函数返回错误的结果", 8),
			minBytes: 177,
		},
		{
			name:     "han without lead",
			content:  strings.Repeat("这个函数返回错误的结果", 8),
			minBytes: 177,
		},
		{
			name:     "emoji after ascii lead",
			content:  "Broken: " + strings.Repeat("🙂", 80),
			minBytes: 177,
		},
		{
			name:     "cyrillic after ascii lead",
			content:  "Error: " + strings.Repeat("ошибка ", 40),
			minBytes: 177,
		},
		{
			name:     "ascii only",
			content:  strings.Repeat("retry the failing build ", 20),
			minBytes: 177,
		},
		{
			name:     "short content is untouched",
			content:  "这个函数返回错误的结果",
			minBytes: 33,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			examples := BuildSignalExamples(
				[]SignalRow{{ID: "excerpt", Outcome: "errored"}},
				map[string][]SignalMessage{"excerpt": {{
					SessionID: "excerpt",
					Ordinal:   0,
					Role:      "assistant",
					Content:   tt.content,
				}}},
				"outcome_errored",
			)
			require.Len(t, examples, 1)

			excerpt := examples[0].Excerpt
			assert.True(t, utf8.ValidString(excerpt),
				"excerpt must stay valid UTF-8: %q", excerpt)
			assert.LessOrEqual(t, len(excerpt), 180,
				"excerpt must respect the byte budget")
			assert.GreaterOrEqual(t, len(excerpt), tt.minBytes,
				"excerpt must not give up more than one rune: %q", excerpt)
			assert.True(t, strings.HasPrefix(
				strings.TrimSpace(tt.content),
				strings.TrimSuffix(excerpt, "..."),
			), "excerpt must stay a prefix of the message")

			encoded, err := json.Marshal(examples[0])
			require.NoError(t, err)
			assert.NotContains(t, string(encoded), "\ufffd",
				"response must not carry replacement characters")
		})
	}
}

func TestTruncateExcerptNeverSplitsRunes(t *testing.T) {
	tests := []struct {
		name string
		s    string
		max  int
		want string
	}{
		{name: "ascii fits", s: "hello", max: 10, want: "hello"},
		{name: "ascii truncates", s: "abcdefghij", max: 8, want: "abcde..."},
		{
			name: "multibyte backs up to a boundary",
			s:    "日本語のテキスト",
			max:  11,
			want: "日本...",
		},
		{
			name: "budget below one character yields nothing",
			s:    "日本語",
			max:  2,
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := truncateExcerpt(tt.s, tt.max)
			assert.Equal(t, tt.want, got)
			assert.True(t, utf8.ValidString(got),
				"result must stay valid UTF-8: %q", got)
		})
	}
}

func TestGetAnalyticsSignalSessionsRejectsUnsupportedSignal(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	_, err := d.GetAnalyticsSignalSessions(
		ctx,
		baseFilter(),
		"not_a_signal",
		10,
	)
	if !errors.Is(err, ErrUnsupportedAnalyticsSignal) {
		require.ErrorIs(t, err, ErrUnsupportedAnalyticsSignal)
	}
}

func TestGetAnalyticsSignalSessionsModelFilterUsesMatchingMessages(
	t *testing.T,
) {
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "signal-mixed", "alpha", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T09:00:00Z")
		s.EndedAt = new("2024-06-01T09:10:00Z")
		s.MessageCount = 2
		s.Agent = "mixed"
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "signal-mixed", Ordinal: 0, Role: "assistant",
			Content: "claude tool evidence", ContentLength: 20,
			Timestamp:  "2024-06-01T09:05:00Z",
			Model:      "claude-3-5-sonnet",
			HasToolUse: true,
		},
		db.Message{
			SessionID: "signal-mixed", Ordinal: 1, Role: "assistant",
			Content: "gpt tool evidence", ContentLength: 17,
			Timestamp:  "2024-06-01T09:06:00Z",
			Model:      "gpt-4o",
			HasToolUse: true,
		},
	)
	require.NoError(t, d.UpdateSessionSignals(ctx,
		"signal-mixed",
		db.SessionSignalUpdate{ToolFailureSignalCount: 1},
	))

	resp, err := d.GetAnalyticsSignalSessions(
		ctx,
		db.AnalyticsFilter{
			From:     "2024-06-01",
			To:       "2024-06-01",
			Timezone: "UTC",
			Model:    "gpt-4o",
		},
		"tool_failure_signals",
		10,
	)
	require.NoError(t, err, "GetAnalyticsSignalSessions")
	require.Len(t, resp.Sessions, 1, "len(Sessions)")
	assert.Equal(t, "gpt tool evidence", resp.Sessions[0].Excerpt)
	require.NotNil(t, resp.Sessions[0].MessageOrdinal)
	assert.Equal(t, 1, *resp.Sessions[0].MessageOrdinal)
}

func TestGetAnalyticsSignalSessionsModelFilterKeepsParserUserEvidence(
	t *testing.T,
) {
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "signal-parser-user", "alpha", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T09:00:00Z")
		s.EndedAt = new("2024-06-01T09:10:00Z")
		s.MessageCount = 2
		s.UserMessageCount = 1
		s.Agent = "mixed"
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "signal-parser-user", Ordinal: 0, Role: "user",
			Content: "help", ContentLength: 4,
			Timestamp: "2024-06-01T09:00:00Z",
			Model:     "",
		},
		db.Message{
			SessionID: "signal-parser-user", Ordinal: 1, Role: "assistant",
			Content: "reply", ContentLength: 5,
			Timestamp:  "2024-06-01T09:01:00Z",
			Model:      "gpt-4o",
			HasToolUse: true,
		},
	)
	coretest.UpdateSignals(t, d.DB, "signal-parser-user", db.SessionSignalUpdate{
		QualitySignals: db.QualitySignals{
			Version:          1,
			ShortPromptCount: 1,
		},
	})

	resp, err := d.GetAnalyticsSignalSessions(
		ctx,
		db.AnalyticsFilter{
			From:     "2024-06-01",
			To:       "2024-06-01",
			Timezone: "UTC",
			Model:    "gpt-4o",
		},
		"short_prompt_count",
		10,
	)
	require.NoError(t, err, "GetAnalyticsSignalSessions")
	require.Len(t, resp.Sessions, 1, "len(Sessions)")
	assert.Equal(t, "help", resp.Sessions[0].Excerpt)
	require.NotNil(t, resp.Sessions[0].MessageOrdinal)
	assert.Equal(t, 0, *resp.Sessions[0].MessageOrdinal)
}

func TestNormalizeEvidenceTextStripsPromptImages(t *testing.T) {
	t.Parallel()
	attachments := "![image](data:image/gif;base64,R0lGODlh)\n[image unavailable]"
	assert.Equal(t, "fix bug", normalizeEvidenceText(attachments+"\n\nFix  bug"))
	assert.Empty(t, normalizeEvidenceText(attachments))
	assert.Equal(t, "literal [image unavailable]", normalizeEvidenceText("Literal\n[image unavailable]"))
}

func TestParseEvidenceTimeAcceptsPostgresUTCFormat(t *testing.T) {
	t.Parallel()
	got, ok := parseEvidenceTime("2024-06-01T12:34:56.123456Z")
	if !ok {
		require.Fail(t, "parseEvidenceTime did not accept PG UTC format")
	}
	if got.UTC().Format(time.RFC3339Nano) !=
		"2024-06-01T12:34:56.123456Z" {
		require.Failf(t, "unexpected parseEvidenceTime result", "got %s", got.UTC().Format(time.RFC3339Nano))
	}
}

func TestSQLiteTimeModifier(t *testing.T) {
	t.Run("UTC", func(t *testing.T) {
		modifier, ok := db.AnalyticsFilter{
			From:     "2026-06-01",
			To:       "2026-06-07",
			Timezone: "UTC",
		}.SQLiteTimeModifier()
		require.True(t, ok)
		assert.Empty(t, modifier)
	})

	t.Run("StableOffset", func(t *testing.T) {
		modifier, ok := db.AnalyticsFilter{
			From:     "2026-06-01",
			To:       "2026-06-07",
			Timezone: "America/New_York",
		}.SQLiteTimeModifier()
		require.True(t, ok)
		assert.Equal(t, "-04:00", modifier)
	})

	t.Run("DSTCrossingFallsBack", func(t *testing.T) {
		_, ok := db.AnalyticsFilter{
			From:     "2026-03-01",
			To:       "2026-03-31",
			Timezone: "America/New_York",
		}.SQLiteTimeModifier()
		assert.False(t, ok)
	})
}

func observeQuery(t *testing.T, substr string) func() string {
	t.Helper()
	var query string
	previous := analyticsQueryObserver
	analyticsQueryObserver = func(q string) {
		if strings.Contains(q, substr) {
			query = q
		}
	}
	t.Cleanup(func() { analyticsQueryObserver = previous })
	return func() string {
		t.Helper()
		require.NotEmpty(t, query)
		q := query
		query = ""
		return q
	}
}

func observeToolsQuery(t *testing.T) func() string {
	t.Helper()
	return observeQuery(t, "FROM tool_calls")
}

func TestGetAnalyticsToolsExcludesOutOfRangeToolCallRowsInSQL(t *testing.T) {
	observed := observeToolsQuery(t)
	d := testDB(t)
	ids := []string{"in", "pre", "post", "fallback"}
	dates := []string{"2025-06-01T12:00:00Z", "2023-01-01T12:00:00Z", "2027-01-01T12:00:00Z", "2025-06-01T12:00:00Z"}
	for i, id := range ids {
		coretest.InsertSession(t, d.DB, id, "window", func(s *db.Session) { s.StartedAt = new(dates[i]) })
		count := []int{2, 40, 40, 1}[i]
		for n := range count {
			ts := dates[i]
			if id == "fallback" {
				ts = ""
			}
			m := coretest.AsstMsgAt(id, n, "read", ts)
			m.ToolCalls = []db.ToolCall{{SessionID: id, ToolName: "Read", Category: "Read"}}
			coretest.InsertMessages(t, d.DB, m)
		}
	}
	f := db.AnalyticsFilter{From: "2025-06-01", To: "2025-06-01", Timezone: "UTC"}
	resp, err := d.GetAnalyticsTools(t.Context(), f)
	require.NoError(t, err)
	assert.Equal(t, 3, resp.TotalCalls)
	require.Len(t, resp.ByTool, 1)
	assert.Equal(t, 2, resp.ByTool[0].SessionCount)
	t.Logf("TotalCalls == %d; sessions == %d", resp.TotalCalls, resp.ByTool[0].SessionCount)
	from, to := f.MessageWindowBoundsUTC()
	windowPred, _ := db.AnalyticsMessageWindowPred("m.timestamp", from, to)
	assert.Contains(t, observed(), windowPred,
		"production tool query must carry the message window predicate")
	t.Log("production tool query carried the message window predicate; TotalCalls == 3; sessions == 2")
}

func TestGetAnalyticsToolsLocalDayBoundaries(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "boundary", "window", func(s *db.Session) { s.StartedAt = new("2025-03-09T12:00:00Z") })
	for n, ts := range []string{
		"2025-03-10T03:59:59.999999999Z",
		"2025-03-10T00:30:00+01:00",
		"2025-03-10T04:00:00Z",
		"2025-03-10T04:01:00Z",
		"2025-03-10 malformed",
		"2025-03-10T24:00:00Z",
		"",
	} {
		m := coretest.AsstMsgAt("boundary", n, "read", ts)
		m.ToolCalls = []db.ToolCall{{SessionID: "boundary", ToolName: "Read", Category: "Read"}}
		coretest.InsertMessages(t, d.DB, m)
	}
	filter := db.AnalyticsFilter{From: "2025-03-01", To: "2025-03-12", Timezone: "America/New_York"}
	rows, err := d.analyticsToolRows(t.Context(), filter)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	counts := make(map[string]int)
	for _, row := range rows {
		counts[row.Date] = row.Count
	}
	assert.Equal(t, map[string]int{"2025-03-09": 3, "2025-03-10": 4}, counts)
	resp, err := d.GetAnalyticsTools(t.Context(), filter)
	require.NoError(t, err)
	assert.Equal(t, 7, resp.TotalCalls)
	require.Len(t, resp.ByTool, 1)
	assert.Equal(t, 1, resp.ByTool[0].SessionCount)
	assert.Equal(t, []ToolTrendEntry{
		{Date: "2025-03-03", ByCat: map[string]int{"Read": 3}},
		{Date: "2025-03-10", ByCat: map[string]int{"Read": 4}},
	}, resp.Trend)
}

func TestGetAnalyticsToolsBlankAndMalformedTimestamps(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "blank-time", "window", func(s *db.Session) {
		s.StartedAt = new("2025-03-09T12:00:00Z")
	})
	for n, ts := range []string{"\t", "\u00a0", "bad"} {
		m := coretest.AsstMsgAt("blank-time", n, "read", ts)
		m.ToolCalls = []db.ToolCall{{SessionID: "blank-time", ToolName: "Read", Category: "Read"}}
		coretest.InsertMessages(t, d.DB, m)
	}
	for _, zone := range []string{"UTC", "America/New_York"} {
		resp, err := d.GetAnalyticsTools(t.Context(), db.AnalyticsFilter{From: "2025-03-09", To: "2025-03-09", Timezone: zone})
		require.NoError(t, err)
		assert.Equal(t, 2, resp.TotalCalls, "zone %s", zone)
		assert.Equal(t, []ToolTrendEntry{{Date: "2025-03-03", ByCat: map[string]int{"Read": 2}}}, resp.Trend, "zone %s", zone)
	}
	resp, err := d.GetAnalyticsTools(t.Context(), db.AnalyticsFilter{Timezone: "America/New_York"})
	require.NoError(t, err)
	assert.Equal(t, 3, resp.TotalCalls)
	assert.Equal(t, []ToolTrendEntry{
		{Date: "", ByCat: map[string]int{"Read": 1}},
		{Date: "2025-03-03", ByCat: map[string]int{"Read": 2}},
	}, resp.Trend)
}

func TestSQLiteToolsDateKeyMatchesResolver(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "keys", "window", func(s *db.Session) { s.StartedAt = new("2025-03-09T12:00:00Z") })
	stamps := []string{
		"2025-03-09T06:59:59Z", "2025-03-09T07:00:00Z", "2025-03-10T03:59:59.999999999Z",
		"2025-03-10T04:00:00Z", "2025-03-09T18:14:59Z", "2025-03-09T18:15:00Z",
		"2025-11-02T05:59:59Z", "2025-11-02T06:00:00Z", "2025-03-10T00:30:00+01:00",
		"2025-03-10T24:00:00Z", "2025-03-10 malformed", "2025-03-10Z", "2024-01-01T00:00:00Z",
		"", "\t", "bad", "２０２５-03-09T12:00:00Z",
	}
	for n, ts := range stamps {
		coretest.InsertMessages(t, d.DB, coretest.AsstMsgAt("keys", n, "read", ts))
	}
	for _, f := range []db.AnalyticsFilter{
		{From: "2025-03-01", To: "2025-03-12", Timezone: "UTC"},
		{From: "2025-03-01", To: "2025-03-12", Timezone: "America/New_York"},
		{From: "2025-03-01", To: "2025-03-12", Timezone: "Asia/Kathmandu"},
		{From: "2025-10-30", To: "2025-11-04", Timezone: "America/New_York"},
		{From: "bad", To: "2025-12-31", Timezone: "America/New_York"},
		{Timezone: "America/New_York"},
	} {
		key := sqliteToolsDateKey(f)
		require.NotEmpty(t, key)
		rows, err := d.Reader().QueryContext(t.Context(), `SELECT COALESCE(m.timestamp, ''), COALESCE(NULLIF(s.started_at, ''), s.created_at), `+key+`
			FROM messages m JOIN sessions s ON s.id = m.session_id WHERE m.session_id = 'keys'`, f.Timezone)
		require.NoError(t, err)
		defer rows.Close()
		seen := 0
		for rows.Next() {
			var msg, session, got string
			require.NoError(t, rows.Scan(&msg, &session, &got))
			_, want, _ := (db.AnalyticsFilter{Timezone: f.Timezone}).ResolveSkillRowTime(msg, session)
			assert.Equal(t, want, got, "%s %s..%s %q", f.Timezone, f.From, f.To, msg)
			seen++
		}
		require.NoError(t, rows.Err())
		require.NoError(t, rows.Close())
		assert.Equal(t, len(stamps), seen)
	}
}

func TestGetAnalyticsToolsLocalWeeks(t *testing.T) {
	for _, tc := range []struct {
		name, zone, before, after, firstWeek, secondWeek string
	}{
		{"fall DST", "America/New_York", "2025-11-03T04:59:59Z", "2025-11-03T05:00:00Z", "2025-10-27", "2025-11-03"},
		{"unknown zone", "Invalid/Zone", "2025-03-09T23:59:59Z", "2025-03-10T00:00:00Z", "2025-03-03", "2025-03-10"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			coretest.InsertSession(t, d.DB, "weeks", "window", func(s *db.Session) { s.StartedAt = new(tc.before) })
			for n, ts := range []string{tc.before, tc.after} {
				m := coretest.AsstMsgAt("weeks", n, "read", ts)
				m.ToolCalls = []db.ToolCall{{SessionID: "weeks", ToolName: "Read", Category: "Read"}}
				coretest.InsertMessages(t, d.DB, m)
			}
			resp, err := d.GetAnalyticsTools(t.Context(), db.AnalyticsFilter{From: "2025-01-01", To: "2025-12-31", Timezone: tc.zone})
			require.NoError(t, err)
			require.Len(t, resp.Trend, 2)
			assert.Equal(t, tc.firstWeek, resp.Trend[0].Date)
			assert.Equal(t, tc.secondWeek, resp.Trend[1].Date)
			assert.Equal(t, 1, resp.Trend[0].ByCat["Read"])
			assert.Equal(t, 1, resp.Trend[1].ByCat["Read"])
			assert.Equal(t, 2, resp.TotalCalls)
			assert.Equal(t, 1, resp.ByTool[0].SessionCount)
		})
	}
}

func TestAnalyticsMessageWindowBoundsDoNotOverflowMaxDate(t *testing.T) {
	t.Parallel()
	from, to := (db.AnalyticsFilter{
		From: "9999-12-31", To: "9999-12-31", Timezone: "UTC",
	}).MessageWindowBoundsUTC()
	require.NotEmpty(t, from)
	assert.Empty(t, to)
	assert.NotContains(t, from, "10000")
	t.Logf("max-date bounds: from=%s; to=%q", from, to)
}

func TestGetAnalyticsSkillsDirectEventBeforePrompt(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "direct", "window", func(s *db.Session) { s.StartedAt = new("2026-03-01T23:59:00Z") })
	m := coretest.AsstMsgAt("direct", 1, "skill", "2026-03-02T00:00:01Z")
	m.ToolCalls = []db.ToolCall{{SessionID: "direct", ToolName: "Skill", SkillName: "at-prompt"}}
	coretest.InsertMessages(t, d.DB, db.Message{
		SessionID: "direct", Role: "user", Content: "Review", Timestamp: "2026-03-02T00:00:01Z",
		DirectSkills: db.SkillInvocations{{SkillName: "before", Timestamp: "2026-03-01T23:59:59Z"}, {SkillName: "at-prompt"}},
	}, m, db.Message{
		SessionID: "direct", Ordinal: 2, Role: "user", Content: "Undo", Timestamp: "2026-03-02T00:01:00Z",
		IsSystem: true, SourceSubtype: "withdrawn", DirectSkills: db.SkillInvocations{{SkillName: "undone"}},
	})
	for _, tc := range []struct {
		date, name string
		count      int
	}{{"2026-03-01", "before", 1}, {"2026-03-02", "at-prompt", 2}} {
		got, err := d.GetAnalyticsSkills(t.Context(), db.AnalyticsFilter{From: tc.date, To: tc.date, Timezone: "UTC"}, "day")
		require.NoError(t, err)
		assert.Equal(t, tc.count, got.TotalSkillCalls)
		assert.Equal(t, []SkillTrendEntry{{Date: tc.date, BySkill: map[string]int{tc.name: tc.count}}}, got.Trend)
	}
}

func TestGetAnalyticsSkillsKeepsUTCPlus14BoundaryCall(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "boundary", "window", func(s *db.Session) { s.StartedAt = new("2023-01-01T00:00:00Z") })
	m := coretest.AsstMsgAt("boundary", 0, "skill", "2025-05-31T10:00:00Z")
	m.ToolCalls = []db.ToolCall{{SessionID: "boundary", ToolName: "Skill", SkillName: "review"}}
	coretest.InsertMessages(t, d.DB, m)
	resp, err := d.GetAnalyticsSkills(t.Context(), db.AnalyticsFilter{From: "2025-06-01", To: "2025-06-01", Timezone: "Pacific/Kiritimati"}, "day")
	require.NoError(t, err)
	assert.Equal(t, 1, resp.TotalSkillCalls)
	require.Len(t, resp.BySkill, 1)
	assert.Equal(t, "2025-05-31T10:00:00Z", resp.BySkill[0].LastUsedAt)
	t.Log("boundary 2025-05-31T10:00:00 retained")
}

func TestGetAnalyticsSkillsPreservesSubMinuteLastUsedAt(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "minute", "window", func(s *db.Session) { s.StartedAt = new("2025-06-01T12:00:00Z") })
	for n, ts := range []string{"2025-06-01T12:00:10Z", "2025-06-01T12:00:10.900Z"} {
		m := coretest.AsstMsgAt("minute", n, "skill", ts)
		m.ToolCalls = []db.ToolCall{{SessionID: "minute", ToolName: "Skill", SkillName: "review"}}
		coretest.InsertMessages(t, d.DB, m)
	}
	resp, err := d.GetAnalyticsSkills(t.Context(), db.AnalyticsFilter{From: "2025-06-01", To: "2025-06-01", Timezone: "UTC"}, "day")
	require.NoError(t, err)
	assert.Equal(t, 2, resp.TotalSkillCalls)
	require.Len(t, resp.BySkill, 1)
	assert.Equal(t, "2025-06-01T12:00:10.900Z", resp.BySkill[0].LastUsedAt)
	t.Logf("calls == %d; LastUsedAt == %s", resp.TotalSkillCalls, resp.BySkill[0].LastUsedAt)
}

func TestGetAnalyticsToolsChunksSessionsAtMaxSQLVars(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ids := make([]string, db.MaxSQLVars+1)
	for n := range ids {
		ids[n] = fmt.Sprintf("chunk-%d", n)
		coretest.InsertSession(t, d.DB, ids[n], "window", func(s *db.Session) { s.StartedAt = new("2025-06-01T12:00:00Z") })
		m := coretest.AsstMsgAt(ids[n], 0, "read", "2025-06-01T12:00:00Z")
		m.Model = "model-a"
		m.ToolCalls = []db.ToolCall{{SessionID: ids[n], ToolName: "Read", Category: "Read"}}
		other := coretest.AsstMsgAt(ids[n], 1, "write", "2025-06-01T12:00:00Z")
		other.Model = "model-b"
		other.ToolCalls = []db.ToolCall{{SessionID: ids[n], ToolName: "Write", Category: "Write"}}
		coretest.InsertMessages(t, d.DB, m, other)
	}
	f := db.AnalyticsFilter{From: "2025-06-01", To: "2025-06-01", Timezone: "UTC", Model: "model-a"}
	resp, err := d.GetAnalyticsTools(t.Context(), f)
	require.NoError(t, err)
	ph, args := db.InPlaceholders(ids)
	modelPred, modelArgs := sqliteAnalyticsCSVPredicate("m.model", f.Model)
	from, to := f.MessageWindowBoundsUTC()
	pred, windowArgs := db.AnalyticsMessageWindowPred("m.timestamp", from, to)
	args = append(append(args, modelArgs...), windowArgs...)
	rows, err := d.Reader().QueryContext(t.Context(), analyticsToolsQuery(ph, modelPred, pred, true, sqliteAnalyticsMinuteKey()), args...)
	require.NoError(t, err)
	defer rows.Close()
	var all []ToolAnalyticsRow
	for rows.Next() {
		var r ToolAnalyticsRow
		var ts string
		require.NoError(t, rows.Scan(append([]any{&r.SessionID, &r.Category, &r.ToolName, &r.Count, &ts, &r.Ordinal}, r.ScanTargets()...)...))
		r.Agent = coretest.DefaultAgent
		r.Date = "2025-06-01"
		all = append(all, r)
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, BuildToolsAnalytics(all), resp)
	assert.Equal(t, 501, resp.TotalCalls)
	t.Log("chunked and unchunked responses match; TotalCalls == 501")
}

func TestGetAnalyticsVelocityIgnoresHookRows(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(ctx, db.Session{
		ID: "hooks", Project: "proj", Agent: "claude", Machine: "local",
		StartedAt: new("2024-06-01T09:00:00Z"), MessageCount: 4, UserMessageCount: 1,
	}))
	require.NoError(t, d.ReplaceSessionMessages(ctx, "hooks", []db.Message{
		{SessionID: "hooks", Ordinal: 0, Role: "user", IsSystem: true, SourceType: "attachment", SourceSubtype: "hook_success", Timestamp: "2024-06-01T09:00:00Z", Content: "startup output"},
		{SessionID: "hooks", Ordinal: 1, Role: "user", Timestamp: "2024-06-01T09:01:00Z", Content: "question"},
		{SessionID: "hooks", Ordinal: 2, Role: "user", IsSystem: true, SourceType: "attachment", SourceSubtype: "hook_additional_context", Timestamp: "2024-06-01T09:01:09Z", Content: "prompt context"},
		{SessionID: "hooks", Ordinal: 3, Role: "assistant", Timestamp: "2024-06-01T09:01:10Z", Content: "answer"},
	}))
	resp, err := d.GetAnalyticsVelocity(ctx, baseFilter())
	require.NoError(t, err)
	assert.InDelta(t, 10.0, resp.Overall.FirstResponseSec.P50, 0.001)
	assert.InDelta(t, 10.0, resp.Overall.TurnCycleSec.P50, 0.001)
}

func TestAnalyticsDateWindowPlan(t *testing.T) {
	d := testDB(t)
	seedAnalyticsData(t, d)
	for _, tc := range []struct {
		name, from, to string
		indexed        bool
	}{
		{"2-day", "2024-06-01", "2024-06-03", true},
		{"90-day", "2024-06-01", "2024-08-30", true},
		{"91-day", "2024-06-01", "2024-08-31", false},
		{"year", "2024-01-01", "2025-01-01", false},
		{"from-only", "2024-06-01", "", false},
		{"to-only", "", "2024-06-03", false},
		{"all-time", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := baseFilter()
			f.From, f.To = tc.from, tc.to
			for _, table := range []struct{ name, date string }{
				{"sessions", "COALESCE(NULLIF(started_at, ''), created_at)"},
				{"sessions s", "COALESCE(NULLIF(s.started_at, ''), s.created_at)"},
			} {
				where, args := f.BuildWhere(table.date)
				plan := coretest.QueryPlanOf(t, d.DB, "SELECT id FROM "+table.name+" WHERE "+where, args...)
				if tc.indexed {
					assert.Contains(t, plan, "idx_sessions_effective_start")
				} else {
					assert.NotContains(t, plan, "idx_sessions_effective_start")
				}
			}
		})
	}
}

func TestGetAnalyticsTopSessionsEmptyDateWindowWork(t *testing.T) {
	for _, history := range []int{200} {
		t.Run(fmt.Sprintf("history_%d", history), func(t *testing.T) {
			d := testDB(t)
			_, err := d.Writer().ExecContext(t.Context(), `
				WITH RECURSIVE seq(n) AS (
					SELECT 0 UNION ALL SELECT n + 1 FROM seq WHERE n < ? - 1
				)
				INSERT INTO sessions (id, project, machine, agent, message_count, started_at)
				SELECT printf('old-%06d', n), 'project-a', 'local', 'claude',
					n + 1, '2024-01-01T12:00:00Z' FROM seq`, history)
			require.NoError(t, err)

			// Count date evaluations using NULLIF's semantics for the fixture's
			// non-NULL text starts. A date-index seek uses stored expression
			// values; an archive-wide ranking walk evaluates each old row.
			// Register only on the reader, leaving the stored index intact.
			d.RawReader().SetMaxOpenConns(1)
			conn, err := d.Reader().Conn(t.Context())
			require.NoError(t, err)
			var evaluations int
			require.NoError(t, conn.Raw(func(driverConn any) error {
				return driverConn.(interface{ RegisterFunc(string, any, bool) error }).RegisterFunc("nullif", func(value, other string) any {
					evaluations++
					if value == other {
						return nil
					}
					return value
				}, true)
			}))
			require.NoError(t, conn.Close())

			for _, timezone := range []string{"UTC", "Asia/Kolkata"} {
				t.Run(timezone, func(t *testing.T) {
					evaluations = 0
					resp, err := d.GetAnalyticsTopSessions(t.Context(), db.AnalyticsFilter{
						From: "2024-06-01", To: "2024-06-02", Timezone: timezone,
					}, "messages")
					require.NoError(t, err)
					assert.Equal(t, "messages", resp.Metric)
					assert.Empty(t, resp.Sessions)
					assert.LessOrEqual(t, evaluations, 16, "empty-window date evaluations must stay bounded as history grows")
					t.Logf("date evaluations: %d", evaluations)
				})
			}
		})
	}
}

func TestAnalyticsDateWindowCreatedAtFallback(t *testing.T) {
	for _, tc := range []struct {
		name      string
		startedAt *string
	}{
		{"null", nil},
		{"empty", new("")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			coretest.InsertSession(t, d.DB, "fallback", "project-a", func(s *db.Session) { s.StartedAt = tc.startedAt })
			_, err := d.Writer().ExecContext(t.Context(), "UPDATE sessions SET created_at = '2024-06-02T12:00:00Z' WHERE id = 'fallback'")
			require.NoError(t, err)
			summary, err := d.GetAnalyticsSummary(t.Context(), baseFilter())
			require.NoError(t, err)
			assert.Equal(t, 1, summary.TotalSessions)
			top, err := d.GetAnalyticsTopSessions(t.Context(), baseFilter(), "messages")
			require.NoError(t, err)
			require.Len(t, top.Sessions, 1)
			assert.Equal(t, "fallback", top.Sessions[0].ID)
		})
	}
}

func TestAnalyticsSkillQueryPlan(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	_, err := d.Writer().ExecContext(ctx, `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<24)
		INSERT INTO sessions(id, project, agent, message_count, started_at) SELECT printf('s%04d', i), CASE WHEN i <= 3 THEN 'rare' ELSE 'common' END, 'claude', 2, '2024-06-01T09:00:00Z' FROM n`)
	require.NoError(t, err)
	_, err = d.Writer().ExecContext(ctx, `WITH RECURSIVE n(i) AS (VALUES(0) UNION ALL SELECT i+1 FROM n WHERE i<1) INSERT INTO messages(id, session_id, ordinal, role, content) SELECT CAST(substr(s.id, 2) AS INTEGER)*2+n.i, s.id, n.i, 'assistant', '' FROM sessions s CROSS JOIN n`)
	require.NoError(t, err)
	_, err = d.Writer().ExecContext(ctx, `INSERT INTO tool_calls(message_id, session_id, tool_name, category, skill_name) SELECT id, session_id, 'Tool', 'Tool', CASE WHEN CAST(substr(session_id, 2) AS INTEGER) % 3 = 0 THEN 'review' ELSE NULL END FROM messages WHERE ordinal = 0`)
	require.NoError(t, err)
	_, err = d.Writer().ExecContext(ctx, `ANALYZE`)
	require.NoError(t, err)
	var query, direct string
	previousObserver := analyticsQueryObserver
	analyticsQueryObserver = func(q string) { direct, query = query, q }
	t.Cleanup(func() { analyticsQueryObserver = previousObserver })
	for _, project := range []string{"", "rare"} {
		f := baseFilter()
		f.Project = project
		_, err := d.GetAnalyticsSkills(ctx, f, "week")
		require.NoError(t, err)
		_, args := f.BuildWhereWithoutDate()
		assert.Contains(t, coretest.QueryPlanOf(t, d.DB, direct, args...), "idx_messages_direct_skills")
		from, to := f.MessageWindowBoundsUTC()
		_, windowArgs := db.AnalyticsMessageWindowPred("m.timestamp", from, to)
		args = append(args, windowArgs...)
		plan := coretest.QueryPlanOf(t, d.DB, query, args...)
		assert.Contains(t, plan, "SEARCH m USING")
		assert.NotContains(t, plan, "CORRELATED SCALAR SUBQUERY",
			"skill calls should only look up their own message, even for short date ranges")
		assert.NotContains(t, plan, "USE TEMP B-TREE FOR ORDER BY")
		if f.Project != "" {
			require.Contains(t, plan, "SEARCH sessions")
			require.Contains(t, plan, "idx_tool_calls_session")
			assert.Less(t, strings.Index(plan, "sessions"), strings.Index(plan, "idx_tool_calls_session"), plan)
		}
	}
}

func TestGetAnalyticsSignalSessionsToolEvidence(t *testing.T) {
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "s", "project")
	var msgs []db.Message
	add := func(name, input, status string) {
		ord := len(msgs)
		call := db.ToolCall{SessionID: "s", ToolName: name, Category: name, InputJSON: input, ResultEvents: []db.ToolResultEvent{{Source: "tool_result", Status: status}}}
		msgs = append(msgs, db.Message{SessionID: "s", Ordinal: ord, Role: "assistant", HasToolUse: true, Content: map[string]string{"Read": "[Read: ]", "Edit": "Editing [Edit: a]", "Bash": "[Bash]\n$ pytest"}[name], ToolCalls: []db.ToolCall{call}})
	}
	add("Read", "{}", "ok")
	for range 3 {
		add("Edit", `{"file_path":"a"}`, "ok")
	}
	for range 8 {
		add("Bash", `{"command":"pytest"}`, "error")
	}
	add("Bash", `{"command":"pytest"}`, "ok")
	msgs[0].Model = "gpt-4o"
	msgs[4].Content = "Reading a file first [Read: a] then running tests\n[Bash]\n$ pytest"
	msgs[4].ToolCalls = append([]db.ToolCall{msgs[0].ToolCalls[0]}, msgs[4].ToolCalls...)
	require.NoError(t, d.InsertMessages(t.Context(), msgs))
	require.NoError(t, d.UpdateSessionSignals(t.Context(), "s", db.SessionSignalUpdate{
		ToolFailureSignalCount: 8, ToolRetryCount: 10, EditChurnCount: 1,
		QualitySignals: db.QualitySignals{Version: db.CurrentQualitySignalVersion, RunawayToolLoopCount: 1},
	}))
	for signal, ord := range map[string]int{"tool_failure_signals": 4, "tool_retries": 3, "edit_churn": 3, "runaway_tool_loop_count": 11} {
		resp, err := d.GetAnalyticsSignalSessions(t.Context(), db.AnalyticsFilter{}, signal, 1)
		require.NoError(t, err)
		require.Len(t, resp.Sessions, 1, signal)
		assert.Equal(t, new(ord), resp.Sessions[0].MessageOrdinal, signal)
		want := "[Bash] $ pytest"
		if ord == 3 {
			want = "[Edit: a]"
		}
		assert.Equal(t, want, resp.Sessions[0].Excerpt, signal)
	}
	resp, err := d.GetAnalyticsSignalSessions(t.Context(), db.AnalyticsFilter{Model: "gpt-4o"}, "tool_failure_signals", 1)
	require.NoError(t, err)
	require.Len(t, resp.Sessions, 1)
	assert.Equal(t, new(4), resp.Sessions[0].MessageOrdinal)
}

func TestGetAnalyticsSignalSessionsExcerptMatchesStoredMessage(t *testing.T) {
	for name, tc := range map[string]struct{ content, want string }{
		"stored rendering": {"Running tests\n[Bash]\n$ pytest", "[Bash] $ pytest"},
		"no rendering":     {"Running the tests", "Running the tests"},
	} {
		t.Run(name, func(t *testing.T) {
			d := testDB(t)
			coretest.InsertSession(t, d.DB, "g", "project", func(s *db.Session) { s.Agent = "gemini" })
			coretest.InsertMessages(t, d.DB, db.Message{
				SessionID: "g", Role: "assistant", HasToolUse: true, Content: tc.content,
				ToolCalls: []db.ToolCall{{
					SessionID: "g", ToolName: "run_shell_command", Category: "Bash", InputJSON: `{"command":"pytest"}`,
					ResultEvents: []db.ToolResultEvent{{Source: "tool_result", Status: "error"}},
				}},
			})
			require.NoError(t, d.UpdateSessionSignals(t.Context(), "g", db.SessionSignalUpdate{ToolFailureSignalCount: 1}))
			resp, err := d.GetAnalyticsSignalSessions(t.Context(), db.AnalyticsFilter{}, "tool_failure_signals", 1)
			require.NoError(t, err)
			require.Len(t, resp.Sessions, 1)
			assert.Equal(t, tc.want, resp.Sessions[0].Excerpt)
		})
	}
}

func TestGetAnalyticsSignalSessionsMultiFilePatch(t *testing.T) {
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "p", "project", func(s *db.Session) { s.Agent = "codex" })
	other := "a/" + strings.Repeat("long/", 40) + "other.go"
	edit := func(path string) db.ToolCall {
		return db.ToolCall{SessionID: "p", ToolName: "apply_patch", Category: "Edit", FilePath: path, InputJSON: `{"path":"` + path + `"}`}
	}
	var msgs []db.Message
	for i, calls := range [][]db.ToolCall{{edit("z.go")}, {edit("z.go")}, {edit(other), edit("z.go")}} {
		content := "[Edit: z.go]"
		if len(calls) == 2 {
			content = "[Edit: " + other + "]\n" + content
		}
		msgs = append(msgs, db.Message{SessionID: "p", Ordinal: i, Role: "assistant", HasToolUse: true, SourceSubtype: parser.SourceSubtypeCodexPatchEvent, Content: content, ToolCalls: calls})
	}
	coretest.InsertMessages(t, d.DB, msgs...)
	require.NoError(t, d.UpdateSessionSignals(t.Context(), "p", db.SessionSignalUpdate{EditChurnCount: 1}))
	resp, err := d.GetAnalyticsSignalSessions(t.Context(), db.AnalyticsFilter{}, "edit_churn", 1)
	require.NoError(t, err)
	require.Len(t, resp.Sessions, 1)
	assert.Equal(t, new(2), resp.Sessions[0].MessageOrdinal)
	assert.Equal(t, "[Edit: z.go]", resp.Sessions[0].Excerpt)
}

func TestGetAnalyticsSignalSessionsBlockedFailure(t *testing.T) {
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "blocked", "project")
	coretest.InsertMessages(t, d.DB, db.Message{
		SessionID: "blocked", Role: "assistant", HasToolUse: true, Content: "[Read: cart.py]",
		ToolCalls: []db.ToolCall{{SessionID: "blocked", ToolName: "Read", Category: "Read", ToolUseID: "read", ResultContent: "ok"}},
	}, db.Message{
		SessionID: "blocked", Ordinal: 1, Role: "assistant", HasToolUse: true, Content: "[Bash]\n$ pytest",
		ToolCalls: []db.ToolCall{{SessionID: "blocked", ToolName: "Bash", Category: "Bash", ToolUseID: "cmd", InputJSON: `{"command":"pytest"}`}},
	})
	_, err := d.WriteSessionIncremental(t.Context(), "blocked", nil, db.IncrementalSessionUpdate{
		MsgCount: 2, NextOrdinal: 2, BlockedResultCategories: map[string]bool{"Bash": true},
		ToolCallResultUpdates: []db.ToolCallResultUpdate{{
			ToolUseID: "cmd", Position: db.ToolCallPosition{MessageOrdinal: 1},
			Events: []db.ToolResultEvent{{ToolUseID: "cmd", Source: "tool_result", Status: "error", Content: "private output"}},
		}},
	})
	require.NoError(t, err)
	require.NoError(t, d.UpdateSessionSignals(t.Context(), "blocked", db.SessionSignalUpdate{ToolFailureSignalCount: 1}))
	resp, err := d.GetAnalyticsSignalSessions(t.Context(), db.AnalyticsFilter{}, "tool_failure_signals", 1)
	require.NoError(t, err)
	require.Len(t, resp.Sessions, 1)
	assert.Equal(t, new(1), resp.Sessions[0].MessageOrdinal)
	assert.Equal(t, "[Bash] $ pytest", resp.Sessions[0].Excerpt)
}

func TestVelocityAcrossAttachedText(t *testing.T) {
	start := time.Unix(100, 0)
	v := ComputeSessionVelocity([]searchdb.TimingMessage{
		{Role: "user", Time: start, Valid: true},
		{Role: "tool", Time: start, Valid: true},
		{Role: "assistant", Time: start.Add(5 * time.Second), Valid: true},
	})
	assert.Equal(t, []float64{5}, v.TurnCycles)
}

func TestTopSessionsSelectedModelTime(t *testing.T) {
	ctx := t.Context()
	store := testDB(t)
	for id, chat := range testutil.ModelTimeChats() {
		var msgs []db.Message
		for i, m := range chat {
			msg := db.Message{SessionID: id, Ordinal: i, Timestamp: m.Timestamp, Role: m.Role, Model: m.Model, Content: "q", ContentLength: 1}
			msg.HasOutputTokens, msg.OutputTokens = m.Output > 0, m.Output
			msgs = append(msgs, msg)
		}
		coretest.InsertSession(t, store.DB, id, "proj", func(s *db.Session) {
			s.StartedAt = &msgs[0].Timestamp
			s.EndedAt = &msgs[len(msgs)-1].Timestamp
			s.MessageCount = len(msgs)
			s.UserMessageCount = len(msgs) / 2
		})
		coretest.InsertMessages(t, store.DB, msgs...)
	}
	filter := db.AnalyticsFilter{From: "2024-06-01", To: "2024-06-01", Timezone: "UTC", Model: "alpha"}
	top, err := store.GetAnalyticsTopSessions(ctx, filter, "duration")
	require.NoError(t, err)
	require.Len(t, top.Sessions, 2)
	for i, want := range []float64{3, 1} {
		row := top.Sessions[i]
		assert.InDelta(t, want, row.ActiveDurationMin, 1e-9)
		assert.Equal(t, 2, row.MessageCount)
		assert.Equal(t, int(want), row.OutputTokens)
	}
	filter.Model = "alpha,beta"
	top, err = store.GetAnalyticsTopSessions(ctx, filter, "duration")
	require.NoError(t, err)
	require.Len(t, top.Sessions, 2)
	assert.InDelta(t, 7.0, top.Sessions[0].ActiveDurationMin, 1e-9)
	assert.InDelta(t, 3.0, top.Sessions[1].ActiveDurationMin, 1e-9)
}

func TestGetAnalyticsVelocityCountsCharacters(t *testing.T) {
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "unicode", "proj", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T09:00:00Z")
		s.EndedAt = new("2024-06-01T09:01:00Z")
		s.MessageCount = 2
		s.Agent = "chatgpt"
	})
	const reply = "本日は晴天だ"
	coretest.InsertMessages(t, d.DB,
		db.Message{SessionID: "unicode", Role: "user", Timestamp: "2024-06-01T09:00:00Z", Content: "Hi", ContentLength: 2},
		db.Message{SessionID: "unicode", Ordinal: 1, Role: "assistant", Model: "gpt", Timestamp: "2024-06-01T09:01:00Z", Content: reply, ContentLength: len(reply)},
	)
	for _, model := range []string{"", "gpt"} {
		f := baseFilter()
		f.Model = model
		v, err := d.GetAnalyticsVelocity(t.Context(), f)
		require.NoError(t, err)
		assert.InDelta(t, 6, v.Overall.CharsPerActiveMin, 0)
	}
}

func TestAnalyticsHiddenUsageWaitsForVisibleReply(t *testing.T) {
	for _, hidden := range []bool{true, false} {
		t.Run(fmt.Sprintf("hidden=%t", hidden), func(t *testing.T) {
			d := testDB(t)
			coretest.InsertSession(t, d.DB, "turn", "proj", func(s *db.Session) {
				s.StartedAt = new("2024-06-01T09:00:00Z")
				s.EndedAt = new("2024-06-01T09:01:00Z")
				s.MessageCount = 3
			})
			progress := db.Message{SessionID: "turn", Ordinal: 1, Role: "assistant", Model: "flash", Timestamp: "2024-06-01T09:00:02Z", IsSystem: hidden, HasOutputTokens: true, OutputTokens: 7}
			delay, flashCount := 60, 1
			if !hidden {
				progress.Content = "Checking."
				progress.ContentLength = len(progress.Content)
				delay, flashCount = 2, 2
			}
			coretest.InsertMessages(t, d.DB,
				coretest.UserMsgAt("turn", 0, "What's new?", "2024-06-01T09:00:00Z"),
				progress,
				db.Message{SessionID: "turn", Ordinal: 2, Role: "assistant", Model: "pro", Timestamp: "2024-06-01T09:01:00Z", Content: "Ready.", ContentLength: 6},
			)
			f := baseFilter()
			for _, model := range []string{"", "flash,pro"} {
				f.Model = model
				v, err := d.GetAnalyticsVelocity(t.Context(), f)
				require.NoError(t, err)
				assert.InDelta(t, delay, v.Overall.FirstResponseSec.P50, 0)
				assert.InDelta(t, delay, v.Overall.TurnCycleSec.P50, 0)
			}
			for model, count := range map[string]int{"flash": flashCount, "pro": 3 - flashCount} {
				f.Model = model
				scope, err := d.resolveAnalyticsMessageScope(t.Context(), []string{"turn"}, f, false)
				require.NoError(t, err)
				stats := scope.StatsBySession(nil)["turn"]
				assert.Equal(t, count, stats.Messages)
				if model == "flash" {
					assert.Equal(t, 7, stats.OutputTokens)
				}
			}
		})
	}
}

func TestVelocityThinkingCharacters(t *testing.T) {
	for _, tc := range []struct {
		agent, content, thinking string
		bytes, chars             int
	}{
		{"codebuddy", "[Thinking]考晴天", "考", 19, 13},
		{"forge", "[Thinking]\nabc\n[/Thinking]\nReady.", "abc", 9, 9},
		{"piebald", "[Thinking]晴天", "考", 19, 13},
	} {
		t.Run(tc.agent, func(t *testing.T) {
			d := testDB(t)
			id := "origin~" + tc.agent + ":demo"
			coretest.InsertSession(t, d.DB, id, "proj", func(s *db.Session) {
				s.StartedAt = new("2024-06-01T09:00:00Z")
				s.EndedAt = new("2024-06-01T09:01:00Z")
				s.MessageCount = 2
				s.Agent = tc.agent
			})
			coretest.InsertMessages(t, d.DB,
				db.Message{SessionID: id, Role: "user", Timestamp: "2024-06-01T09:00:00Z", Content: "Hi", ContentLength: 2},
				db.Message{SessionID: id, Ordinal: 1, Role: "assistant", Model: "gpt", Timestamp: "2024-06-01T09:01:00Z", Content: tc.content, ThinkingText: tc.thinking, ContentLength: tc.bytes},
			)
			for _, model := range []string{"", "gpt"} {
				f := baseFilter()
				f.Model = model
				v, err := d.GetAnalyticsVelocity(t.Context(), f)
				require.NoError(t, err)
				assert.InDelta(t, tc.chars, v.Overall.CharsPerActiveMin, 1e-9)
			}
		})
	}
}

func TestAnalyticsSubagentToolsAndSkills(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	const ts = "2024-06-02T10:00:00Z"
	for _, id := range []string{"subagent", "fork"} {
		coretest.InsertSession(t, d.DB, id, "project-alpha", func(s *db.Session) {
			s.StartedAt = new(ts)
			s.RelationshipType = id
			s.UserMessageCount = 1
			if id == "fork" {
				s.UserMessageCount = 2
			}
			s.MessageCount = s.UserMessageCount + 1
		})
		m := coretest.AsstMsgAt(id, 1, "skill call", ts)
		m.HasToolUse = true
		m.ToolCalls = []db.ToolCall{{SessionID: id, ToolName: "Skill", Category: "Skill", SkillName: id + "-scan"}}
		coretest.InsertMessages(t, d.DB, m)
		coretest.UpdateSignals(t, d.DB, id, db.SessionSignalUpdate{
			ToolObservations: []db.ToolObservation{{MessageOrdinal: 1, Outcome: "empty", Repeat: "none"}},
			QualitySignals:   db.QualitySignals{Version: db.CurrentQualitySignalVersion},
		})
	}

	f := baseFilter()
	f.ExcludeOneShot = true
	tools, err := d.GetAnalyticsTools(ctx, f)
	require.NoError(t, err)
	assert.Equal(t, 1, tools.TotalCalls)
	evidence, err := d.GetAnalyticsSignalSessions(ctx, f, "tool_empty_rate", 10)
	require.NoError(t, err)
	if assert.Len(t, evidence.Sessions, 1) {
		assert.Equal(t, "subagent", evidence.Sessions[0].SessionID)
	}
	skills, err := d.GetAnalyticsSkills(ctx, f, "week")
	require.NoError(t, err)
	require.Len(t, skills.BySkill, 1)
	assert.Equal(t, "subagent-scan", skills.BySkill[0].SkillName)
}
