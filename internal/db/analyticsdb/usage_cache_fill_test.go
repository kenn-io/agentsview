package analyticsdb

import (
	"context"
	"errors"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/conversationdb"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/db/projectdb"
	"go.kenn.io/agentsview/internal/db/recalldb"
	"go.kenn.io/agentsview/internal/db/searchdb"
	"go.kenn.io/agentsview/internal/db/usagedb"
)

func TestBulkReadEntryPointsWaitInLane(t *testing.T) {
	t.Run("saturated lane", func(t *testing.T) { testBulkReadEntryPoints(t, true) })
	t.Run("one reader connection", func(t *testing.T) { testBulkReadEntryPoints(t, false) })
}

func testBulkReadEntryPoints(t *testing.T, blocked bool) {
	t.Helper()
	database := testDB(t)
	coretest.SeedUsageCandidates(t, database.DB, database)
	// Small usage updates bypass the bulk lane.
	for i := range 65 {
		id := fmt.Sprintf("bulk-%d", i)
		coretest.InsertSession(t, database.DB, id, "project")
		msg := coretest.AsstMsgAt(id, 0, "reply", "2026-08-10T10:01:00Z")
		msg.TokenUsage = []byte(`{"input_tokens":1}`)
		coretest.InsertMessages(t, database.DB, msg)
	}
	message := coretest.AsstMsgAt("inside-message", 1, "skill call", "2026-08-10T10:01:00Z")
	message.HasToolUse = true
	message.ToolCalls = []db.ToolCall{
		{SessionID: "inside-message", ToolName: "Skill", Category: "Skill", SkillName: "review-code"},
		{SessionID: "inside-message", ToolName: "Edit", Category: "Edit", FilePath: "example.go", CallIndex: 1},
	}
	coretest.InsertMessages(t, database.DB, message)
	database.RawReader().SetMaxOpenConns(1)
	filter := db.AnalyticsFilter{From: "2026-08-01", To: "2026-08-20", Timezone: "UTC"}
	snapshot, err := database.CaptureUsageQuery(t.Context(), usagedb.UsageFilter{}, usagedb.UsageQueryKindToken)
	require.NoError(t, err)
	defer snapshot.Close()
	cache, err := database.UsageCache.Generation(t.Context(), snapshot.DatabaseID)
	require.NoError(t, err)
	q, err := activity.ResolveQuery(activity.QueryInput{
		Preset: "day", Date: "2026-08-10", Timezone: "UTC",
	}, time.Now())
	require.NoError(t, err)
	if blocked {
		short, ok := database.ShortReads.TryAcquire(db.ShortReadSlots)
		require.True(t, ok)
		defer short()
		for range db.BulkReadSlots {
			release, err := database.AcquireBulkRead(t.Context())
			require.NoError(t, err)
			defer release()
		}
	}
	for _, tc := range []struct {
		name        string
		read        func(context.Context) error
		wantError   error
		blockedOnly bool
	}{
		{"summary", func(ctx context.Context) error {
			_, err := database.GetAnalyticsSummary(ctx, filter)
			return err
		}, nil, false},
		{"activity", func(ctx context.Context) error {
			_, err := database.GetAnalyticsActivity(ctx, filter, "day")
			return err
		}, nil, false},
		{"heatmap", func(ctx context.Context) error {
			_, err := database.GetAnalyticsHeatmap(ctx, filter, "messages")
			return err
		}, nil, false},
		{"projects", func(ctx context.Context) error {
			_, err := database.GetAnalyticsProjects(ctx, filter)
			return err
		}, nil, false},
		{"project inventory", func(ctx context.Context) error {
			_, err := projectdb.New(database.DB).GetProjectInventory(ctx, projectdb.ProjectDateFilter{})
			return err
		}, nil, false},
		{"hour of week", func(ctx context.Context) error {
			_, err := database.GetAnalyticsHourOfWeek(ctx, filter)
			return err
		}, nil, false},
		{"session shape", func(ctx context.Context) error {
			_, err := database.GetAnalyticsSessionShape(ctx, filter)
			return err
		}, nil, false},
		{"tools", func(ctx context.Context) error {
			_, err := database.GetAnalyticsTools(ctx, filter)
			return err
		}, nil, false},
		{"skills", func(ctx context.Context) error {
			_, err := database.GetAnalyticsSkills(ctx, filter, "week")
			return err
		}, nil, false},
		{"velocity", func(ctx context.Context) error {
			_, err := database.GetAnalyticsVelocity(ctx, filter)
			return err
		}, nil, false},
		{"signals", func(ctx context.Context) error {
			_, err := database.GetAnalyticsSignals(ctx, filter)
			return err
		}, nil, false},
		{"signal sessions", func(ctx context.Context) error {
			_, err := database.GetAnalyticsSignalSessions(ctx, filter, "outcome_completed", 10)
			return err
		}, nil, false},
		{"tool signal sessions", func(ctx context.Context) error {
			_, err := database.GetAnalyticsSignalSessions(ctx, filter, "tool_empty_rate", 10)
			return err
		}, nil, false},
		{"top sessions", func(ctx context.Context) error {
			_, err := database.GetAnalyticsTopSessions(ctx, filter, "messages")
			return err
		}, nil, false},
		{"session stats", func(ctx context.Context) error {
			_, err := database.GetSessionStats(ctx, StatsFilter{Since: "2026-08-01", Until: "2026-08-21", Timezone: "UTC"})
			return err
		}, nil, false},
		{"embeddable units", func(ctx context.Context) error {
			var units []db.EmbeddableUnit
			_, err := database.ScanEmbeddableUnits(ctx, "", false, nil, coretest.UncappedRunRunes, func(unit db.EmbeddableUnit) error {
				units = append(units, unit)
				return nil
			})
			if blocked {
				assert.Empty(t, units)
			}
			return err
		}, nil, false},
		{"recall embedding units", func(ctx context.Context) error {
			var units []db.EmbeddableUnit
			_, err := recalldb.New(database.DB).ScanRecallEmbeddingUnits(ctx, "", func(unit db.EmbeddableUnit) error {
				units = append(units, unit)
				return nil
			})
			if blocked {
				assert.Empty(t, units)
			}
			return err
		}, nil, false},
		{"recent file activity", func(ctx context.Context) error {
			_, err := database.RecentFileActivity(ctx, RecentFileActivityParams{})
			return err
		}, nil, false},
		{"trends", func(ctx context.Context) error {
			_, err := database.GetTrendsTerms(ctx, filter, []TrendTermInput{{Term: "test"}}, "week")
			return err
		}, nil, false},
		{"activity artifacts", func(ctx context.Context) error {
			_, err := database.BuildActivityReportArtifacts(ctx, filter, q, nil)
			return err
		}, nil, true},
		{"usage capture", func(ctx context.Context) error {
			captured, err := database.CaptureUsageQuery(ctx, usagedb.UsageFilter{}, usagedb.UsageQueryKindToken)
			if err != nil {
				return err
			}
			defer captured.Close()
			return nil
		}, nil, true},
		{"usage source recheck", func(ctx context.Context) error {
			_, _, err := cache.Fill.RecheckSourceVersions(ctx, snapshot.Versions)
			return err
		}, nil, true},
		{"usage backfill activity", func(ctx context.Context) error {
			_, err := database.UsageBackfillActivity(ctx)
			return err
		}, nil, false},
		{"usage extraction", func(ctx context.Context) error {
			spool, versions, err := cache.Fill.ExtractSessions(ctx, snapshot.Versions, nil)
			if spool != nil {
				defer spool.Close()
			}
			if blocked {
				assert.Nil(t, spool)
				assert.Nil(t, versions)
			}
			return err
		}, nil, false},
		{"Cursor batch", func(ctx context.Context) error {
			_, _, err := cache.Fill.ReadCursorBatch(ctx, 0, snapshot.CursorHighWater)
			return err
		}, nil, false},
		{"conversation tombstone scan", func(ctx context.Context) error {
			_, _, _, err := conversationdb.New(database.DB).ScanConversationTombstones(ctx, math.MaxInt64, "")
			return err
		}, nil, false},
		{"unsupported signal", func(ctx context.Context) error {
			_, err := database.GetAnalyticsSignalSessions(ctx, filter, "unsupported", 10)
			return err
		}, ErrUnsupportedAnalyticsSignal, false},
		{"invalid stats timezone", func(ctx context.Context) error {
			_, err := database.GetSessionStats(ctx, StatsFilter{Timezone: "invalid"})
			return err
		}, &StatsInputError{}, false},
		{"invalid stats window", func(ctx context.Context) error {
			_, err := database.GetSessionStats(ctx, StatsFilter{Since: "2026-08-11", Until: "2026-08-10"})
			return err
		}, &StatsInputError{}, false},
		{"invalid regex", func(ctx context.Context) error {
			_, err := searchdb.New(database.DB).SearchContent(ctx, db.ContentSearchFilter{Pattern: "[", Mode: "regex"})
			return err
		}, &db.SearchInputError{}, false},
		{"invalid terms scope", func(ctx context.Context) error {
			_, err := searchdb.New(database.DB).SearchContent(ctx, db.ContentSearchFilter{Pattern: "question", Mode: "terms", Scope: "invalid"})
			return err
		}, &db.SearchInputError{}, false},
		{"invalid substring source", func(ctx context.Context) error {
			_, err := searchdb.New(database.DB).SearchContent(ctx, db.ContentSearchFilter{Pattern: "skill", Mode: "substring", Sources: []string{"invalid"}})
			return err
		}, &db.SearchInputError{}, false},
	} {
		if !blocked && tc.wantError != nil {
			continue
		}
		if !blocked && tc.blockedOnly {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			budget := 30 * time.Second
			if blocked && tc.wantError == nil {
				budget = 25 * time.Millisecond
			}
			ctx, cancel := context.WithTimeout(t.Context(), budget)
			defer cancel()
			err := tc.read(ctx)
			if tc.wantError != nil {
				if statsError, ok := errors.AsType[*StatsInputError](tc.wantError); ok {
					require.ErrorAs(t, err, &statsError)
				} else if searchError, ok := errors.AsType[*db.SearchInputError](tc.wantError); ok {
					require.ErrorAs(t, err, &searchError)
				} else {
					require.ErrorIs(t, err, tc.wantError)
				}
				require.NoError(t, ctx.Err())
			} else if blocked {
				require.ErrorIs(t, err, context.DeadlineExceeded)
			} else {
				require.NoError(t, err, "bulk holder must complete with one reader connection")
			}
			if blocked {
				assert.Zero(t, database.RawReader().Stats().InUse)
			}
		})
	}
	if !blocked {
		return
	}
	for _, tc := range []struct {
		mode, sessionID, pattern, snippet string
	}{
		{"substring", "inside-message", "skill", "skill call"},
		{"terms", "user-only", "question", "question"},
		{"regex", "inside-message", "skill", "skill call"},
	} {
		t.Run("session-scoped "+tc.mode+" search bypasses lane", func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			page, err := searchdb.New(database.DB).SearchContent(ctx, db.ContentSearchFilter{Pattern: tc.pattern, Mode: tc.mode, SessionID: tc.sessionID, Sources: []string{"messages"}, IncludeOneShot: true})
			require.NoError(t, err)
			require.Len(t, page.Matches, 1)
			assert.Equal(t, tc.sessionID, page.Matches[0].SessionID)
			assert.Equal(t, tc.snippet, page.Matches[0].Snippet)
			require.NoError(t, ctx.Err())
			assert.Zero(t, database.RawReader().Stats().InUse)
		})
	}
	t.Run("fts search bypasses lane", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		page, err := searchdb.New(database.DB).SearchContent(ctx, db.ContentSearchFilter{Pattern: "skill", Mode: "fts", Sources: []string{"messages"}})
		require.NoError(t, err)
		require.Len(t, page.Matches, 1)
		assert.Equal(t, "inside-message", page.Matches[0].SessionID)
		require.NoError(t, ctx.Err())
		assert.Zero(t, database.RawReader().Stats().InUse)
	})
}

func TestShortReadsWhileBulkLaneBusy(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	const day = "2026-06-14"
	coretest.KeptActivitySession(t, d.DB, "past", "project", day)
	message := coretest.AsstMsgAt("past", 2, "edit", day+"T10:02:00Z")
	message.HasToolUse = true
	message.ToolCalls = []db.ToolCall{{SessionID: "past", ToolName: "Edit", Category: "Edit", FilePath: "example.go"}}
	coretest.InsertMessages(t, d.DB, message)

	// Save usage without building a report that would skip the later reads.
	q := coretest.DayQuery(t, day, "UTC")
	lower := usagedb.PaddedUTCBound(q.RangeStart.UTC().Format(time.RFC3339), -14)
	upper := usagedb.PaddedUTCBound(q.RangeEnd.UTC().Format(time.RFC3339), 14)
	window, err := d.prepareActivityUsageWindow(t.Context(), lower, upper)
	require.NoError(t, err)
	require.Contains(t, window.sessions, "past")
	for range db.BulkReadSlots {
		release, ok := d.TryAcquireBulkRead()
		require.True(t, ok)
		defer release()
	}

	filter := db.AnalyticsFilter{Timezone: "UTC"}
	ctx, stop := context.WithTimeout(t.Context(), 10*time.Second)
	defer stop()
	edits, err := d.RecentFileActivity(ctx, RecentFileActivityParams{})
	require.NoError(t, err)
	require.Len(t, edits.Files, 1)
	assert.Equal(t, "example.go", edits.Files[0].FilePath)
	report, err := d.BuildActivityReportArtifacts(ctx, filter, q, nil)
	require.NoError(t, err)
	require.Len(t, report.Sessions, 1)
	assert.Equal(t, "past", report.Sessions[0].SessionID)
}
