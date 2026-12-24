package service_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"io/fs"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/secrets"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/t3code/t3test"
	"go.kenn.io/agentsview/internal/testjsonl"
)

// directTestEnv is a lightweight environment helper for testing
// the directBackend. It holds the underlying *db.DB so test
// cases can seed fixture rows directly.
type directTestEnv struct {
	db *db.DB
}

// InsertSession upserts a minimal session row and returns its ID.
// Callers can use the returned ID to exercise the Get/List APIs
// without having to parse a real session fixture.
func (e *directTestEnv) InsertSession(t *testing.T) string {
	t.Helper()
	const sid = "test-session-1"
	dbtest.SeedSession(t, e.db, sid, "p1")
	return sid
}

// newDirectTestSvc builds a SessionService backed by an in-memory
// SQLite database with a nil sync engine (so Sync returns
// db.ErrReadOnly, matching the PG-serve read path).
func newDirectTestSvc(t *testing.T) (service.SessionService, *directTestEnv) {
	t.Helper()
	d := dbtest.OpenTestDB(t)
	return service.NewDirectBackend(d, nil), &directTestEnv{db: d}
}

func TestFindSessionIDsByRawSuffixTrashedExact(t *testing.T) {
	svc, env := newDirectTestSvc(t)
	dbtest.SeedSession(t, env.db, "abc", "project")
	dbtest.SeedSession(t, env.db, "codex:abc", "project")
	require.NoError(t, env.db.SoftDeleteSession(t.Context(), "abc"))
	ids, err := svc.FindSessionIDsByRawSuffix(t.Context(), "abc", 5)
	require.ErrorIs(t, err, db.ErrSessionTrashed)
	assert.Empty(t, ids)
}

func TestFindSessionIDsByRawSuffixT3Thread(t *testing.T) {
	const (
		thread = "3b8f2a61-1111-4222-8333-444455556666"
		native = "5e7a1c90-aaaa-4bbb-8ccc-ddddeeeeffff"
	)
	home := t.TempDir()
	statePath := t3test.Write(t, home,
		t3test.Row{ThreadID: thread, Ordinal: 1, UpdatedAt: "2026-01-01", NativeID: native},
		t3test.Row{ThreadID: "unarchived", Ordinal: 1, UpdatedAt: "2026-01-01", NativeID: "never-synced"},
	)
	d := dbtest.OpenTestDB(t)
	dbtest.SeedSession(t, d, "antigravity-cli:"+native, "p1")
	svc := service.NewDirectBackend(d, nil, service.WithT3Code(statePath))

	for _, tc := range []struct{ name, input, want string }{
		{"bare thread", thread, "antigravity-cli:" + native},
		{"unarchived", "unarchived", ""},
		{"unknown", "unknown-thread", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ids, err := svc.FindSessionIDsByRawSuffix(t.Context(), tc.input, 2)
			require.NoError(t, err)
			if tc.want == "" {
				assert.Empty(t, ids)
				return
			}
			assert.Equal(t, []string{tc.want}, ids)
		})
	}
}

type cursorCommitFixture struct {
	commitHash           string
	scoredAt             int64
	commitDate           string
	linesAdded           int64
	linesDeleted         int64
	tabLinesAdded        int64
	tabLinesDeleted      int64
	composerLinesAdded   int64
	composerLinesDeleted int64
	humanLinesAdded      int64
	humanLinesDeleted    int64
	blankLinesAdded      int64
	blankLinesDeleted    int64
}

type cursorConversationFixture struct {
	model     string
	mode      string
	updatedAt int64
}

func formatCursorCommitDate(t time.Time) string {
	return t.Format("Mon Jan 2 15:04:05 2006 -0700")
}

func seedCursorAttributionDB(
	t *testing.T,
	commits []cursorCommitFixture,
	conversations []cursorConversationFixture,
) string {
	t.Helper()

	dir := t.TempDir()
	path := filepath.Join(dir, "ai-code-tracking.db")
	conn, err := sql.Open("sqlite3", path)
	require.NoError(t, err, "open cursor attribution db")
	t.Cleanup(func() { _ = conn.Close() })

	_, err = conn.ExecContext(t.Context(), `
		CREATE TABLE scored_commits (
			commitHash TEXT PRIMARY KEY,
			scoredAt INTEGER NOT NULL,
			commitDate TEXT NOT NULL,
			linesAdded INTEGER NOT NULL DEFAULT 0,
			linesDeleted INTEGER NOT NULL DEFAULT 0,
			tabLinesAdded INTEGER NOT NULL DEFAULT 0,
			tabLinesDeleted INTEGER NOT NULL DEFAULT 0,
			composerLinesAdded INTEGER NOT NULL DEFAULT 0,
			composerLinesDeleted INTEGER NOT NULL DEFAULT 0,
			humanLinesAdded INTEGER NOT NULL DEFAULT 0,
			humanLinesDeleted INTEGER NOT NULL DEFAULT 0,
			blankLinesAdded INTEGER NOT NULL DEFAULT 0,
			blankLinesDeleted INTEGER NOT NULL DEFAULT 0
		)
	`)
	require.NoError(t, err, "create scored_commits table")
	_, err = conn.ExecContext(t.Context(), `
		CREATE TABLE conversation_summaries (
			model TEXT NOT NULL,
			mode TEXT NOT NULL,
			updatedAt INTEGER NOT NULL
		)
	`)
	require.NoError(t, err, "create conversation_summaries table")

	for _, commit := range commits {
		_, err := conn.ExecContext(t.Context(), `
			INSERT INTO scored_commits (
				commitHash, scoredAt, commitDate,
				linesAdded, linesDeleted,
				tabLinesAdded, tabLinesDeleted,
				composerLinesAdded, composerLinesDeleted,
				humanLinesAdded, humanLinesDeleted,
				blankLinesAdded, blankLinesDeleted
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			commit.commitHash, commit.scoredAt, commit.commitDate,
			commit.linesAdded, commit.linesDeleted,
			commit.tabLinesAdded, commit.tabLinesDeleted,
			commit.composerLinesAdded, commit.composerLinesDeleted,
			commit.humanLinesAdded, commit.humanLinesDeleted,
			commit.blankLinesAdded, commit.blankLinesDeleted,
		)
		require.NoError(t, err, "insert scored_commit %s", commit.commitHash)
	}

	for i, convo := range conversations {
		_, err := conn.ExecContext(t.Context(), `
			INSERT INTO conversation_summaries (
				model, mode, updatedAt
			) VALUES (?, ?, ?)`,
			convo.model, convo.mode, convo.updatedAt,
		)
		require.NoError(t, err, "insert conversation_summary %d", i)
	}

	return path
}

func TestDirectBackend_Get_Roundtrip(t *testing.T) {
	t.Parallel()
	svc, env := newDirectTestSvc(t)
	sessionID := env.InsertSession(t)

	detail, err := svc.Get(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, detail)
	assert.Equal(t, sessionID, detail.ID)
}

func TestDirectBackend_Stats_CursorAttribution(t *testing.T) {
	svc, env := newDirectTestSvc(t)
	now := time.Now().UTC()
	startedAt := now.Add(-2 * time.Hour).Format(time.RFC3339)
	dbtest.SeedSession(t, env.db, "cursor-1", "proj",
		func(s *db.Session) {
			s.Agent = "cursor"
			s.MessageCount = 2
			s.UserMessageCount = 1
			s.StartedAt = &startedAt
		},
	)

	path := seedCursorAttributionDB(t,
		[]cursorCommitFixture{
			{
				commitHash:         "c1",
				scoredAt:           now.Add(-110 * time.Minute).UnixMilli(),
				commitDate:         formatCursorCommitDate(now.Add(48 * time.Hour)),
				linesAdded:         12,
				linesDeleted:       4,
				tabLinesAdded:      6,
				composerLinesAdded: 2,
				humanLinesAdded:    4,
				blankLinesAdded:    2,
			},
			{
				commitHash:         "c2",
				scoredAt:           now.Add(-90 * time.Minute).UnixMilli(),
				commitDate:         formatCursorCommitDate(now.Add(-90 * time.Minute)),
				linesAdded:         6,
				linesDeleted:       2,
				composerLinesAdded: 2,
				humanLinesAdded:    1,
				blankLinesAdded:    1,
			},
		},
		[]cursorConversationFixture{
			{
				model:     "claude-3.5-sonnet",
				mode:      "composer",
				updatedAt: now.Add(-110 * time.Minute).UnixMilli(),
			},
			{
				model:     "claude-3.5-sonnet",
				mode:      "composer",
				updatedAt: now.Add(-90 * time.Minute).UnixMilli(),
			},
		},
	)
	t.Setenv("AGENTSVIEW_CURSOR_ATTRIBUTION_DB", path)

	stats, err := svc.Stats(t.Context(), service.StatsFilter{
		Since: "28d",
		Agent: "cursor",
	})
	require.NoError(t, err)
	require.NotNil(t, stats)
	assert.Equal(t, 1, stats.Totals.SessionsAll)
	source := requireCursorAttributionSource(t, stats)
	assert.Equal(t, "available", source.Status)
	assert.Equal(t, "machine_local", source.Scope)
	require.NotNil(t, source.Metrics)
	assert.Equal(t, int64(2), source.Metrics.ScoredCommits)
	assert.Equal(t, int64(18), source.Metrics.LinesAdded)
	assert.InDelta(t, 10.0/18.0, source.Metrics.AIAuthoredPct, 1e-9)
	require.Len(t, source.Metrics.ConversationCounts, 1)
	assert.Equal(t,
		"claude-3.5-sonnet",
		source.Metrics.ConversationCounts[0].Model,
	)

	outcomes, err := svc.Stats(t.Context(), service.StatsFilter{
		Since: "28d", Agent: "cursor", OutcomesOnly: true,
	})
	require.NoError(t, err)
	assert.Zero(t, outcomes.Totals)
	assert.Nil(t, outcomes.CodeAttribution)
}

func TestDirectBackend_Stats_CursorAttributionIgnoredForNonCursorFilter(
	t *testing.T,
) {
	svc, _ := newDirectTestSvc(t)
	badPath := filepath.Join(t.TempDir(), "ai-code-tracking.db")
	require.NoError(t, os.WriteFile(badPath, []byte("not sqlite"), 0o600))
	t.Setenv("AGENTSVIEW_CURSOR_ATTRIBUTION_DB", badPath)

	stats, err := svc.Stats(t.Context(), service.StatsFilter{
		Since: "28d",
		Agent: "codex",
	})
	require.NoError(t, err)
	require.NotNil(t, stats)
	assert.Nil(t, stats.CodeAttribution)
}

func TestDirectBackend_Stats_CursorAttributionReportsMissingDB(t *testing.T) {
	svc, _ := newDirectTestSvc(t)
	t.Setenv("AGENTSVIEW_CURSOR_ATTRIBUTION_DB",
		filepath.Join(t.TempDir(), "missing.db"))

	stats, err := svc.Stats(t.Context(), service.StatsFilter{
		Since: "28d",
		Agent: "cursor",
	})
	require.NoError(t, err)
	require.NotNil(t, stats)
	source := requireCursorAttributionSource(t, stats)
	assert.Equal(t, "unavailable", source.Status)
	assert.Equal(t, "machine_local", source.Scope)
	assert.Nil(t, source.Metrics)
	require.NotEmpty(t, source.Warnings)
	assert.Contains(t, source.Warnings[0],
		"Cursor attribution database is unavailable")
}

func TestDirectBackend_Stats_ArchiveOnlySkipsCursorAttribution(t *testing.T) {
	svc, env := newDirectTestSvc(t)
	committed := time.Now().Add(-2 * time.Hour)
	path := seedCursorAttributionDB(t, []cursorCommitFixture{{
		commitHash: "receiving-host", scoredAt: committed.UnixMilli(),
		commitDate: formatCursorCommitDate(committed), linesAdded: 100,
	}}, nil)
	t.Setenv("AGENTSVIEW_CURSOR_ATTRIBUTION_DB", path)
	ordinary, err := svc.Stats(t.Context(), service.StatsFilter{Since: "28d", Agent: "cursor"})
	require.NoError(t, err)
	require.Equal(t, "available", requireCursorAttributionSource(t, ordinary).Status)
	assert.EqualValues(t, 100, requireCursorAttributionSource(t, ordinary).Metrics.LinesAdded)
	require.NoError(t, env.db.EnableArchiveOnly(t.Context()))
	archived, err := svc.Stats(t.Context(), service.StatsFilter{Since: "28d", Agent: "cursor"})
	require.NoError(t, err)
	source := requireCursorAttributionSource(t, archived)
	assert.Equal(t, "unavailable", source.Status)
	assert.Nil(t, source.Metrics)
	assert.Contains(t, source.Warnings, "Cursor attribution is unavailable in an archive-only database")
}

func TestDirectBackend_Stats_CursorAttributionReportsLoadError(t *testing.T) {
	svc, _ := newDirectTestSvc(t)
	badPath := filepath.Join(t.TempDir(), "ai-code-tracking.db")
	require.NoError(t, os.WriteFile(badPath, []byte("not sqlite"), 0o600))
	t.Setenv("AGENTSVIEW_CURSOR_ATTRIBUTION_DB", badPath)

	stats, err := svc.Stats(t.Context(), service.StatsFilter{
		Since: "28d",
		Agent: "cursor",
	})
	require.NoError(t, err)
	require.NotNil(t, stats)
	source := requireCursorAttributionSource(t, stats)
	assert.Equal(t, "error", source.Status)
	assert.Equal(t, "machine_local", source.Scope)
	assert.Nil(t, source.Metrics)
	require.NotEmpty(t, source.Warnings)
	assert.Contains(t, source.Warnings[0],
		"failed to load Cursor attribution")
}

func TestDirectBackend_Stats_CursorAttributionReportsUnsupportedProjectFilters(
	t *testing.T,
) {
	svc, _ := newDirectTestSvc(t)
	now := time.Now().UTC()
	path := seedCursorAttributionDB(t,
		[]cursorCommitFixture{{
			commitHash:         "c1",
			scoredAt:           now.Add(-30 * time.Minute).UnixMilli(),
			commitDate:         formatCursorCommitDate(now.Add(-30 * time.Minute)),
			linesAdded:         9,
			tabLinesAdded:      4,
			composerLinesAdded: 2,
			humanLinesAdded:    3,
		}},
		nil,
	)
	t.Setenv("AGENTSVIEW_CURSOR_ATTRIBUTION_DB", path)

	for _, filter := range []service.StatsFilter{
		{Since: "28d", Agent: "cursor", IncludeProjects: []string{"proj"}},
		{Since: "28d", Agent: "cursor", ExcludeProjects: []string{"proj"}},
	} {
		stats, err := svc.Stats(t.Context(), filter)
		require.NoError(t, err)
		require.NotNil(t, stats)
		source := requireCursorAttributionSource(t, stats)
		assert.Equal(t, "unsupported_filter", source.Status)
		assert.Equal(t, "machine_local", source.Scope)
		assert.Nil(t, source.Metrics)
		require.NotEmpty(t, source.Warnings)
		assert.Contains(t, source.Warnings[0],
			"cannot be scoped by project filters")
	}
}

func TestDirectBackend_Stats_CursorAttributionLoadedForAllAgentFilter(
	t *testing.T,
) {
	svc, env := newDirectTestSvc(t)
	now := time.Now().UTC()
	startedAt := now.Add(-45 * time.Minute).Format(time.RFC3339)
	dbtest.SeedSession(t, env.db, "cursor-1", "proj",
		func(s *db.Session) {
			s.Agent = "cursor"
			s.MessageCount = 2
			s.UserMessageCount = 1
			s.StartedAt = &startedAt
		},
	)
	dbtest.SeedSession(t, env.db, "codex-1", "proj",
		func(s *db.Session) {
			s.Agent = "codex"
			s.MessageCount = 2
			s.UserMessageCount = 1
			s.StartedAt = &startedAt
		},
	)

	path := seedCursorAttributionDB(t,
		[]cursorCommitFixture{{
			commitHash:         "c1",
			scoredAt:           now.Add(-30 * time.Minute).UnixMilli(),
			commitDate:         formatCursorCommitDate(now.Add(-30 * time.Minute)),
			linesAdded:         9,
			tabLinesAdded:      4,
			composerLinesAdded: 2,
			humanLinesAdded:    3,
		}},
		nil,
	)
	t.Setenv("AGENTSVIEW_CURSOR_ATTRIBUTION_DB", path)

	stats, err := svc.Stats(t.Context(), service.StatsFilter{
		Since: "28d",
		Agent: "all",
	})
	require.NoError(t, err)
	require.NotNil(t, stats)
	assert.Equal(t, 2, stats.Totals.SessionsAll)
	source := requireCursorAttributionSource(t, stats)
	require.NotNil(t, source.Metrics)
	assert.Equal(t, int64(1), source.Metrics.ScoredCommits)
}

func TestDirectBackend_Stats_CursorAttributionIgnoredWhenAllMixedWithNonCursorFilter(
	t *testing.T,
) {
	svc, env := newDirectTestSvc(t)
	now := time.Now().UTC()
	startedAt := now.Add(-45 * time.Minute).Format(time.RFC3339)
	dbtest.SeedSession(t, env.db, "cursor-1", "proj",
		func(s *db.Session) {
			s.Agent = "cursor"
			s.MessageCount = 2
			s.UserMessageCount = 1
			s.StartedAt = &startedAt
		},
	)
	dbtest.SeedSession(t, env.db, "codex-1", "proj",
		func(s *db.Session) {
			s.Agent = "codex"
			s.MessageCount = 2
			s.UserMessageCount = 1
			s.StartedAt = &startedAt
		},
	)

	path := seedCursorAttributionDB(t,
		[]cursorCommitFixture{{
			commitHash:         "c1",
			scoredAt:           now.Add(-30 * time.Minute).UnixMilli(),
			commitDate:         formatCursorCommitDate(now.Add(-30 * time.Minute)),
			linesAdded:         9,
			tabLinesAdded:      4,
			composerLinesAdded: 2,
			humanLinesAdded:    3,
		}},
		nil,
	)
	t.Setenv("AGENTSVIEW_CURSOR_ATTRIBUTION_DB", path)

	stats, err := svc.Stats(t.Context(), service.StatsFilter{
		Since: "28d",
		Agent: "all, codex",
	})
	require.NoError(t, err)
	require.NotNil(t, stats)
	assert.Equal(t, 1, stats.Totals.SessionsAll)
	assert.Equal(t, "codex", stats.Filters.Agent)
	assert.Nil(t, stats.CodeAttribution)
}

func requireCursorAttributionSource(
	t *testing.T,
	stats *service.SessionStats,
) db.CodeAttributionSource {
	t.Helper()
	require.NotNil(t, stats.CodeAttribution)
	require.Len(t, stats.CodeAttribution.Sources, 1)
	source := stats.CodeAttribution.Sources[0]
	assert.Equal(t, "cursor", source.Provider)
	return source
}

func TestDirectBackend_Get_HealthBreakdownIncludesHeuristics(
	t *testing.T,
) {
	t.Parallel()
	svc, env := newDirectTestSvc(t)
	sessionID := env.InsertSession(t)
	dbtest.SeedMessages(t, env.db,
		dbtest.UserMsg(sessionID, 0,
			"Fix the backend test failure in the codebase."),
		dbtest.AsstMsg(sessionID, 1, "I'll inspect it."),
		dbtest.UserMsg(sessionID, 2,
			"Fix the backend test failure in the codebase."),
	)
	score := 90
	grade := "A"
	err := env.db.UpdateSessionSignals(t.Context(),
		sessionID,
		db.SessionSignalUpdate{
			Outcome:           "completed",
			OutcomeConfidence: "high",
			EndedWithRole:     "assistant",
			HealthScore:       &score,
			HealthGrade:       &grade,
			QualitySignals: db.QualitySignals{
				Version:              db.CurrentQualitySignalVersion,
				DuplicatePromptCount: 1,
				NoCodeContextCount:   1,
			},
		},
	)
	require.NoError(t, err)

	detail, err := svc.Get(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, detail)

	assert.Contains(t, detail.HealthScoreBasis, "prompt_quality")
	assert.Contains(t, detail.HealthScoreBasis, "context_quality")
	assert.NotContains(t, detail.HealthPenalties, "repeated_prompts")
	assert.NotContains(t, detail.HealthPenalties, "stuck_repeated_prompts")
	assert.Equal(t, 4,
		detail.HealthPenalties["code_task_without_context"])
}

func TestDirectBackend_List_Empty(t *testing.T) {
	t.Parallel()
	svc, _ := newDirectTestSvc(t)
	list, err := svc.List(t.Context(), service.ListFilter{Limit: 10})
	require.NoError(t, err)
	assert.Equal(t, 0, list.Total)
	assert.True(t, list.ModelsAvailable)
}

func TestDirectBackend_List_HidesStaleSecretIndicators(t *testing.T) {
	t.Parallel()
	svc, env := newDirectTestSvc(t)
	for _, id := range []string{"current", "stale"} {
		dbtest.SeedSession(t, env.db, id, "proj",
			dbtest.WithMessageCounts(2, 2))
	}
	require.NoError(t, env.db.ReplaceSessionSecretFindings(t.Context(),
		"current", nil, 2, secrets.RulesVersion()))
	require.NoError(t, env.db.ReplaceSessionSecretFindings(t.Context(),
		"stale", nil, 1, "old-rules"))

	list, err := svc.List(t.Context(),
		service.ListFilter{IncludeOneShot: true, Limit: 10})
	require.NoError(t, err)
	counts := map[string]int{}
	for _, s := range list.Sessions {
		counts[s.ID] = s.SecretLeakCount
	}
	require.Equal(t, 2, counts["current"])
	require.Equal(t, 0, counts["stale"])

	staleDetail, err := svc.Get(t.Context(), "stale")
	require.NoError(t, err)
	require.Equal(t, 0, staleDetail.SecretLeakCount)

	hasSecret, err := svc.List(t.Context(),
		service.ListFilter{IncludeOneShot: true, HasSecret: true, Limit: 10})
	require.NoError(t, err)
	require.Len(t, hasSecret.Sessions, 1)
	require.Equal(t, "current", hasSecret.Sessions[0].ID)
}

func TestDirectBackend_List_InvalidDate(t *testing.T) {
	t.Parallel()
	svc, _ := newDirectTestSvc(t)

	cases := []struct {
		name   string
		filter service.ListFilter
		want   string
	}{
		{
			name:   "Date bad format",
			filter: service.ListFilter{Date: "2024/01/15"},
			want:   `invalid date "2024/01/15"`,
		},
		{
			name:   "DateFrom bad format",
			filter: service.ListFilter{DateFrom: "not-a-date"},
			want:   `invalid date "not-a-date"`,
		},
		{
			name:   "DateTo bad format",
			filter: service.ListFilter{DateTo: "2024-13-40"},
			want:   `invalid date "2024-13-40"`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			list, err := svc.List(t.Context(), tc.filter)
			require.Error(t, err)
			assert.Nil(t, list)
			assert.Contains(t, err.Error(), tc.want)
			assert.Contains(t, err.Error(), "YYYY-MM-DD")
		})
	}
}

func TestDirectBackend_List_DateFromAfterDateTo(t *testing.T) {
	t.Parallel()
	svc, _ := newDirectTestSvc(t)

	list, err := svc.List(t.Context(), service.ListFilter{
		DateFrom: "2024-12-01",
		DateTo:   "2024-01-01",
	})
	require.Error(t, err)
	assert.Nil(t, list)
	assert.Contains(t, err.Error(), "date_from must not be after date_to")
}

func TestDirectBackend_List_InvalidActiveSince(t *testing.T) {
	t.Parallel()
	svc, _ := newDirectTestSvc(t)

	list, err := svc.List(t.Context(), service.ListFilter{
		ActiveSince: "yesterday",
	})
	require.Error(t, err)
	assert.Nil(t, list)
	assert.Contains(t, err.Error(), `invalid active_since "yesterday"`)
	assert.Contains(t, err.Error(), "RFC3339")
}

func TestDirectBackend_SearchContent_InvalidExcludeActiveSince(t *testing.T) {
	svc, _ := newDirectTestSvc(t)
	for _, cutoff := range []string{"yesterday", "0001-01-01T00:00:00Z"} {
		t.Run(cutoff, func(t *testing.T) {
			page, err := svc.SearchContent(t.Context(), service.ContentSearchRequest{
				Pattern: "needle", ExcludeActiveSince: cutoff,
			})
			require.ErrorContains(t, err, "invalid exclude_active_since")
			assert.Nil(t, page)
		})
	}
}

func TestDirectBackend_List_ValidDatesAccepted(t *testing.T) {
	t.Parallel()
	svc, _ := newDirectTestSvc(t)

	list, err := svc.List(t.Context(), service.ListFilter{
		Date:        "2024-06-15",
		DateFrom:    "2024-01-01",
		DateTo:      "2024-12-31",
		ActiveSince: "2024-06-15T12:30:45Z",
	})
	require.NoError(t, err)
	require.NotNil(t, list)
}

func TestDirectBackend_List_TimezoneValidationAndUTCDefault(t *testing.T) {
	t.Parallel()
	svc, env := newDirectTestSvc(t)
	dbtest.SeedSession(t, env.db, "utc-only", "p1", func(s *db.Session) {
		s.MessageCount = 2
		s.UserMessageCount = 2
		s.StartedAt = dbtest.Ptr("2024-06-16T01:00:00Z")
		s.EndedAt = dbtest.Ptr("2024-06-16T02:00:00Z")
	})
	dbtest.SeedSession(t, env.db, "new-york-day", "p1", func(s *db.Session) {
		s.MessageCount = 2
		s.UserMessageCount = 2
		s.StartedAt = dbtest.Ptr("2024-06-16T05:00:00Z")
		s.EndedAt = dbtest.Ptr("2024-06-16T06:00:00Z")
	})

	list, err := svc.List(t.Context(), service.ListFilter{
		Date: "2024-06-16", Limit: 10,
	})
	require.NoError(t, err)
	require.NotNil(t, list)
	ids := make([]string, len(list.Sessions))
	for i, session := range list.Sessions {
		ids[i] = session.ID
	}
	assert.ElementsMatch(t, []string{"utc-only", "new-york-day"}, ids)

	list, err = svc.List(t.Context(), service.ListFilter{
		Date: "2024-06-16", Timezone: "America/New_York", Limit: 10,
	})
	require.NoError(t, err)
	require.NotNil(t, list)
	require.Len(t, list.Sessions, 1)
	assert.Equal(t, "new-york-day", list.Sessions[0].ID)

	list, err = svc.List(t.Context(), service.ListFilter{
		Timezone: "Fake/Zone",
	})
	require.Error(t, err)
	assert.Nil(t, list)
	assert.Contains(t, err.Error(), "invalid timezone: Fake/Zone")
}

func TestDirectSearchContentRejectsInvalidTimezone(t *testing.T) {
	t.Parallel()
	svc, _ := newDirectTestSvc(t)

	_, err := svc.SearchContent(t.Context(), service.ContentSearchRequest{
		Pattern: "test", Timezone: "Fake/Zone",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid timezone: Fake/Zone")
}

// TestDirectBackend_List_ClampsOverMaxLimit verifies that a caller
// passing a Limit larger than db.MaxSessionLimit is clamped to
// MaxSessionLimit rather than being reset to DefaultSessionLimit
// (which is the raw db.ListSessions guard's behavior). This matches
// the HTTP handler's clampLimit semantics.
func TestDirectBackend_List_ClampsOverMaxLimit(t *testing.T) {
	t.Parallel()
	svc, env := newDirectTestSvc(t)

	// Seed DefaultSessionLimit+1 sessions so we can distinguish
	// "clamped to MaxSessionLimit" (>DefaultSessionLimit returned)
	// from "reset to DefaultSessionLimit" (only DefaultSessionLimit
	// returned).
	nSessions := db.DefaultSessionLimit + 1
	for i := range nSessions {
		dbtest.SeedSession(
			t, env.db, fmt.Sprintf("s-%04d", i), "p1",
		)
	}

	list, err := svc.List(t.Context(), service.ListFilter{
		Limit:          db.MaxSessionLimit + 500,
		IncludeOneShot: true, // seeded sessions have 1 message each
	})
	require.NoError(t, err)
	require.NotNil(t, list)
	// If the clamp works, we get all nSessions back (since
	// nSessions < MaxSessionLimit). Without the clamp, we would
	// only get DefaultSessionLimit back.
	assert.Len(t, list.Sessions, nSessions,
		"limit should clamp to MaxSessionLimit, not reset to default")
}

func TestDirectBackend_Sync_BothPathAndID(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	// Ephemeral sync engine: enough to pass the nil-engine guard
	// and reach the validation branch. We never call SyncPaths in
	// this test because validation fails first.
	engine := sync.NewEngine(t.Context(), d, sync.EngineConfig{Ephemeral: true})
	svc := service.NewDirectBackend(d, engine)

	_, err := svc.Sync(t.Context(), service.SyncInput{
		Path: "/tmp/session.jsonl",
		ID:   "abc123",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "only one of path or id allowed")
}

func TestDirectBackend_Sync_NilEngineIsReadOnly(t *testing.T) {
	t.Parallel()
	svc, _ := newDirectTestSvc(t)

	_, err := svc.Sync(t.Context(), service.SyncInput{
		Path: "/tmp/session.jsonl",
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, db.ErrReadOnly,
		"expected db.ErrReadOnly, got %v", err)
}

// TestDirectBackend_Sync_AmbiguousPath_ReturnsListedIDs verifies
// that when one JSONL file maps to multiple sessions in the DB
// (e.g. Claude forked transcripts), Sync refuses to pick one
// arbitrarily and instead returns an error naming every candidate
// id, telling the caller to disambiguate via `session sync <id>`.
func TestDirectBackend_Sync_AmbiguousPath_ReturnsListedIDs(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	root := t.TempDir()
	engine := sync.NewEngine(t.Context(), d, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}})
	t.Cleanup(engine.Close)
	svc := service.NewDirectBackend(d, engine)

	path := filepath.Join(root, "proj", "forked-session.jsonl")
	for _, id := range []string{"fork-a", "fork-b"} {
		require.NoError(t, d.UpsertSession(t.Context(), db.Session{
			ID:       id,
			Project:  "proj",
			Machine:  "local",
			Agent:    "claude",
			FilePath: &path,
		}))
	}

	_, err := svc.Sync(t.Context(), service.SyncInput{
		Path: path,
	})
	require.Error(t, err)
	msg := err.Error()
	assert.Contains(t, msg, "2 sessions found",
		"error should state the ambiguity count")
	assert.Contains(t, msg, "fork-a")
	assert.Contains(t, msg, "fork-b")
	assert.Contains(t, msg, "session sync <id>",
		"error should tell the caller how to disambiguate")
}

// TestDirectBackend_Sync_VSCopilotPhysicalPathResolvesSession verifies
// that syncing a Visual Studio Copilot session by its physical trace
// file resolves the single session whose stored file_path is the
// <traceFile>#<conversationID> virtual key for that trace.
func TestDirectBackend_Sync_VSCopilotPhysicalPathResolvesSession(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	root := t.TempDir()
	engine := sync.NewEngine(t.Context(), d, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentVSCopilot: {root}}})
	t.Cleanup(engine.Close)
	svc := service.NewDirectBackend(d, engine)

	tracePath := filepath.Join(root, "20260612T194439_257709a3_VSGitHubCopilot_traces.jsonl")
	convID := "4a8f63f6-7626-4416-a874-fc7bd2c3f005"
	virtual := tracePath + "#" + convID
	sessionID := "visualstudio-copilot:" + convID
	require.NoError(t, d.UpsertSession(t.Context(), db.Session{
		ID:       sessionID,
		Project:  "visualstudio",
		Machine:  "local",
		Agent:    "visualstudio-copilot",
		FilePath: &virtual,
	}))

	detail, err := svc.Sync(t.Context(), service.SyncInput{
		Path: tracePath,
	})
	require.NoError(t, err)
	require.NotNil(t, detail)
	assert.Equal(t, sessionID, detail.ID)
}

// TestDirectBackend_Sync_VSCopilotVS2026PhysicalPathResolvesSession verifies
// that syncing a Visual Studio 2026 Copilot session by its physical session
// file resolves the single session whose stored file_path is the
// <sessionFile>#<conversationID> virtual key for that file.
func TestDirectBackend_Sync_VSCopilotVS2026PhysicalPathResolvesSession(
	t *testing.T,
) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	root := t.TempDir()
	engine := sync.NewEngine(t.Context(), d, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentVSCopilot: {root}}})
	t.Cleanup(engine.Close)
	svc := service.NewDirectBackend(d, engine)

	convID := "4a8f63f6-7626-4416-a874-fc7bd2c3f005"
	sessionPath := filepath.Join(
		root, ".vs", "SampleApp", "copilot-chat", "thread",
		"sessions", convID,
	)
	virtual := parser.VisualStudioCopilotVirtualPath(sessionPath, convID)
	sessionID := "visualstudio-copilot:" + convID
	require.NoError(t, d.UpsertSession(t.Context(), db.Session{
		ID:       sessionID,
		Project:  "visualstudio",
		Machine:  "local",
		Agent:    "visualstudio-copilot",
		FilePath: &virtual,
	}))

	detail, err := svc.Sync(t.Context(), service.SyncInput{
		Path: sessionPath,
	})
	require.NoError(t, err)
	require.NotNil(t, detail)
	assert.Equal(t, sessionID, detail.ID)
}

// TestDirectBackend_Sync_VSCopilotPhysicalPathAmbiguous verifies that a
// physical trace file backing several conversations still yields the
// disambiguation error rather than picking one arbitrarily.
func TestDirectBackend_Sync_VSCopilotPhysicalPathAmbiguous(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	root := t.TempDir()
	engine := sync.NewEngine(t.Context(), d, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentVSCopilot: {root}}})
	t.Cleanup(engine.Close)
	svc := service.NewDirectBackend(d, engine)

	tracePath := filepath.Join(root, "20260612T194439_257709a3_VSGitHubCopilot_traces.jsonl")
	for _, convID := range []string{
		"4a8f63f6-7626-4416-a874-fc7bd2c3f005",
		"c0aca2e3-d1f2-4d28-bd5e-5dab29e2be28",
	} {
		virtual := tracePath + "#" + convID
		require.NoError(t, d.UpsertSession(t.Context(), db.Session{
			ID:       "visualstudio-copilot:" + convID,
			Project:  "visualstudio",
			Machine:  "local",
			Agent:    "visualstudio-copilot",
			FilePath: &virtual,
		}))
	}

	_, err := svc.Sync(t.Context(), service.SyncInput{
		Path: tracePath,
	})
	require.Error(t, err)
	msg := err.Error()
	assert.Contains(t, msg, "2 sessions found")
	assert.Contains(t, msg, "session sync <id>")
}

func TestDirectBackend_Sync_WindsurfPhysicalDBPathResolvesSession(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	root := t.TempDir()
	engine := sync.NewEngine(t.Context(), d, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentWindsurf: {root}}})
	t.Cleanup(engine.Close)
	svc := service.NewDirectBackend(d, engine)

	dbPath := filepath.Join(root, "workspaceStorage", "hash", "state.vscdb")
	virtual := parser.VirtualSourcePath(dbPath, "windsurf-session")
	sessionID := "windsurf:windsurf-session"
	require.NoError(t, d.UpsertSession(t.Context(), db.Session{
		ID:       sessionID,
		Project:  "windsurf",
		Machine:  "local",
		Agent:    "windsurf",
		FilePath: &virtual,
	}))

	detail, err := svc.Sync(t.Context(), service.SyncInput{
		Path: dbPath,
	})
	require.NoError(t, err)
	require.NotNil(t, detail)
	assert.Equal(t, sessionID, detail.ID)
}

func TestDirectBackend_Sync_WindsurfPhysicalDBPathAmbiguous(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	root := t.TempDir()
	engine := sync.NewEngine(t.Context(), d, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentWindsurf: {root}}})
	t.Cleanup(engine.Close)
	svc := service.NewDirectBackend(d, engine)

	dbPath := filepath.Join(root, "workspaceStorage", "hash", "state.vscdb")
	for _, sessionID := range []string{"windsurf:a", "windsurf:b"} {
		virtual := parser.VirtualSourcePath(dbPath, strings.TrimPrefix(sessionID, "windsurf:"))
		require.NoError(t, d.UpsertSession(t.Context(), db.Session{
			ID:       sessionID,
			Project:  "windsurf",
			Machine:  "local",
			Agent:    "windsurf",
			FilePath: &virtual,
		}))
	}

	_, err := svc.Sync(t.Context(), service.SyncInput{
		Path: dbPath,
	})
	require.Error(t, err)
	msg := err.Error()
	assert.Contains(t, msg, "2 sessions found")
	assert.Contains(t, msg, "session sync <id>")
}

func TestDirectBackend_Sync_CodexPath(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode string
	}{
		{"configured duplicate path", "duplicate"},
		{"trashed duplicate path", "trashed"},
		{"unstored Codex ID", "unstored"},
		{"ID whose source was removed", "removed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			const id = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
			name := "rollout-2026-10-08T12-00-00-" + id + ".jsonl"
			roots := []string{filepath.Join(root, "ordinary"), filepath.Join(root, "logs")}
			paths := []string{
				filepath.Join(roots[0], "2026", "10", "08", name),
				filepath.Join(roots[1], "b", ".codex-run-v1-abc", "sessions", "2026", "10", "08", name),
			}
			write := func(path, content string) {
				t.Helper()
				meta := testjsonl.CodexSessionMetaJSON(id, "/work/project", "codex_exec", "2026-10-08T12:00:00Z")
				dbtest.WriteTestFile(t, path, []byte(meta+"\n"+testjsonl.CodexMsgJSON("user", content, "2026-10-08T12:00:01Z")+"\n"))
			}
			switch tc.mode {
			case "duplicate", "trashed":
				write(paths[0], "ordinary")
				write(paths[1], "b")
			case "unstored", "removed":
				write(paths[1], "b")
			}
			d := dbtest.OpenTestDB(t)
			engine := sync.NewEngine(t.Context(), d, sync.EngineConfig{Machine: "local", DisableFilesystemProjectDiscovery: true, AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: roots}})
			t.Cleanup(engine.Close)
			if tc.mode != "unstored" {
				require.NoError(t, engine.SyncPathsContext(t.Context(), []string{paths[1]}))
			}
			input := service.SyncInput{Path: paths[0]}
			if tc.mode == "trashed" {
				require.NoError(t, d.SoftDeleteSession(t.Context(), "codex:"+id))
				svc := service.NewDirectBackend(d, engine)
				_, err := svc.Sync(t.Context(), service.SyncInput{ID: id})
				require.ErrorIs(t, err, db.ErrSessionTrashed)
				_, err = svc.Sync(t.Context(), input)
				require.ErrorIs(t, err, db.ErrSessionTrashed)
				return
			}
			if tc.mode == "unstored" || tc.mode == "removed" {
				input = service.SyncInput{ID: "codex:" + id}
			}
			if tc.mode == "removed" {
				require.NoError(t, os.Remove(paths[1]))
			}
			var opts []service.DirectBackendOption
			if tc.mode == "unstored" {
				// A --no-sync server still syncs a full Codex ID it hasn't stored.
				opts = append(opts, service.WithoutUnindexedSync())
			}
			detail, err := service.NewDirectBackend(d, engine, opts...).Sync(t.Context(), input)
			require.NoError(t, err)
			require.NotNil(t, detail)
			assert.Equal(t, "codex:"+id, detail.ID)
		})
	}
}

func TestDirectBackend_Sync_RemoteCodexID(t *testing.T) {
	const uuid = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	const id = "remote~codex:" + uuid
	const root = "s3://bucket/remote/raw/codex/sessions"
	const key = "/2026/10/08/rollout-2026-10-08T12-00-00-" + uuid + ".jsonl"
	setup := func(t *testing.T, path string) service.SessionService {
		t.Helper()
		d := dbtest.OpenTestDB(t)
		cfg := sync.EngineConfig{Machine: "local"}
		if path != "" {
			require.NoError(t, d.UpsertSession(t.Context(), db.Session{ID: id, Agent: "codex", Machine: "remote", Project: "archived", FilePath: &path}))
		}
		if strings.HasPrefix(path, "s3://") {
			cfg.AgentDirs = map[parser.AgentType][]string{parser.AgentCodex: {root}}
		}
		engine := sync.NewEngine(t.Context(), d, cfg)
		t.Cleanup(engine.Close)
		return service.NewDirectBackend(d, engine)
	}
	t.Run("unknown", func(t *testing.T) {
		_, err := setup(t, "").Sync(t.Context(), service.SyncInput{ID: id})
		require.ErrorIs(t, err, service.ErrSessionNotFound)
	})
	t.Run("folder import", func(t *testing.T) {
		d := dbtest.OpenTestDB(t)
		require.NoError(t, d.UpsertSession(t.Context(), db.Session{ID: id, Agent: "codex", Machine: "remote", Project: "archived"}))
		engine := sync.NewEngine(t.Context(), d, sync.EngineConfig{Machine: "local"})
		t.Cleanup(engine.Close)
		_, err := service.NewDirectBackend(d, engine).Sync(t.Context(), service.SyncInput{ID: id, Subagents: true})
		require.EqualError(t, err, "cannot sync remote session "+id+" locally")
	})
	t.Run("SSH", func(t *testing.T) {
		detail, err := setup(t, "remote:/archive/session.jsonl").Sync(t.Context(), service.SyncInput{ID: id})
		require.ErrorContains(t, err, "agentsview source sync --host remote")
		assert.Nil(t, detail)
	})
	t.Run("S3", func(t *testing.T) {
		var content atomic.Value
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/bucket/remote/raw/codex/sessions"+key {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte("<Error><Code>NoSuchKey</Code></Error>"))
				return
			}
			body := content.Load().(string)
			w.Header().Set("Last-Modified", "Thu, 08 Oct 2026 12:00:00 GMT")
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte(body))
			}
		}))
		defer server.Close()
		t.Setenv("AWS_S3_ENDPOINT", server.URL)
		t.Setenv("AWS_REGION", "us-east-1")
		t.Setenv("AWS_ACCESS_KEY_ID", "fixture")
		t.Setenv("AWS_SECRET_ACCESS_KEY", "fixture")
		backend := setup(t, root+key)
		meta := testjsonl.CodexSessionMetaJSON(uuid, "/work/project", "codex_exec", "2026-10-08T12:00:00Z")
		for _, msg := range []string{"Hello", "Hello again"} {
			content.Store(meta + "\n" + testjsonl.CodexMsgJSON("user", msg, "2026-10-08T12:00:01Z") + "\n")
			detail, err := backend.Sync(t.Context(), service.SyncInput{ID: id})
			require.NoError(t, err)
			require.NotNil(t, detail)
			assert.Equal(t, id, detail.ID)
			require.NotNil(t, detail.FirstMessage)
			assert.Equal(t, msg, *detail.FirstMessage)
		}
	})
}

func TestDirectBackend_Sync_VSCopilotIDRefreshesOnlyRequestedConversation(t *testing.T) {
	t.Parallel()
	tracesDir := t.TempDir()
	tracePath := filepath.Join(
		tracesDir, "20260612T194439_257709a3_VSGitHubCopilot_traces.jsonl",
	)
	requestedID := "4a8f63f6-7626-4416-a874-fc7bd2c3f005"
	untouchedID := "c0aca2e3-d1f2-4d28-bd5e-5dab29e2be28"
	writeDirectVSCopilotTrace(t, tracePath, requestedID, untouchedID,
		"Before requested", "Before untouched", time.Now())

	d := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), d, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentVSCopilot: {tracesDir},
		},
		Machine: "local",
	})
	svc := service.NewDirectBackend(d, engine)
	require.NotZero(t, engine.SyncAll(t.Context(), nil).Synced)

	writeDirectVSCopilotTrace(t, tracePath, requestedID, untouchedID,
		"After requested with more detail",
		"After untouched with more detail",
		time.Now().Add(time.Second))

	detail, err := svc.Sync(t.Context(), service.SyncInput{
		ID: "visualstudio-copilot:" + requestedID,
	})
	require.NoError(t, err)
	require.NotNil(t, detail)
	require.NotNil(t, detail.FirstMessage)
	assert.Equal(t, "After requested with more detail", *detail.FirstMessage)

	untouched, err := svc.Get(
		t.Context(), "visualstudio-copilot:"+untouchedID,
	)
	require.NoError(t, err)
	require.NotNil(t, untouched)
	require.NotNil(t, untouched.FirstMessage)
	assert.Equal(t, "Before untouched", *untouched.FirstMessage,
		"syncing by id must not refresh sibling conversations in the same trace")
}

func TestDirectBackend_Sync_VibeFallbackIDReturnsPromotedSession(t *testing.T) {
	vibeDir := t.TempDir()
	d := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), d, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentVibe: {vibeDir},
		},
		Machine: "local",
	})
	svc := service.NewDirectBackend(d, engine)

	dirName := "session_20260616_083518_abc123"
	sessionDir := filepath.Join(vibeDir, dirName)
	require.NoError(t, os.MkdirAll(sessionDir, 0o755))
	messagesPath := filepath.Join(sessionDir, "messages.jsonl")
	require.NoError(t, os.WriteFile(
		messagesPath,
		[]byte(`{"role":"user","content":"hello vibe"}`+"\n"),
		0o644,
	))

	engine.SyncPaths([]string{messagesPath})
	fallbackID := "vibe:" + dirName
	fallback, err := d.GetSession(t.Context(), fallbackID)
	require.NoError(t, err)
	require.NotNil(t, fallback)

	sessionID := "abc123def-0000-0000-0000-000000000000"
	metaPath := filepath.Join(sessionDir, "meta.json")
	require.NoError(t, os.WriteFile(
		metaPath,
		[]byte(`{"session_id":"`+sessionID+`","title":"Promoted"}`+"\n"),
		0o644,
	))
	future := time.Now().Add(time.Hour)
	require.NoError(t, os.Chtimes(metaPath, future, future))

	detail, err := svc.Sync(t.Context(), service.SyncInput{
		ID: fallbackID,
	})
	require.NoError(t, err)
	require.NotNil(t, detail)
	assert.Equal(t, "vibe:"+sessionID, detail.ID)
	require.NotNil(t, detail.DisplayName)
	assert.Equal(t, "Promoted", *detail.DisplayName)

	stale, err := d.GetSession(t.Context(), fallbackID)
	require.NoError(t, err)
	assert.Nil(t, stale)
}

// TestDirectBackend_Sync_VibeCanonicalIDResolvesFallbackAfterMetaRemoved
// verifies the reverse of the promotion case: when meta.json is removed, the
// session is demoted to the directory-name fallback ID, and syncing the old
// canonical ID resolves to that fallback session instead of reporting the
// session as not found.
func TestDirectBackend_Sync_VibeCanonicalIDResolvesFallbackAfterMetaRemoved(t *testing.T) {
	vibeDir := t.TempDir()
	d := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), d, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentVibe: {vibeDir},
		},
		Machine: "local",
	})
	svc := service.NewDirectBackend(d, engine)

	dirName := "session_20260616_083518_abc123"
	sessionDir := filepath.Join(vibeDir, dirName)
	require.NoError(t, os.MkdirAll(sessionDir, 0o755))
	messagesPath := filepath.Join(sessionDir, "messages.jsonl")
	require.NoError(t, os.WriteFile(
		messagesPath,
		[]byte(`{"role":"user","content":"hello vibe"}`+"\n"),
		0o644,
	))
	sessionID := "abc123def-0000-0000-0000-000000000000"
	canonicalID := "vibe:" + sessionID
	metaPath := filepath.Join(sessionDir, "meta.json")
	require.NoError(t, os.WriteFile(
		metaPath,
		[]byte(`{"session_id":"`+sessionID+`","title":"Canonical"}`+"\n"),
		0o644,
	))

	// First sync stores the session under the canonical meta-derived ID.
	engine.SyncPaths([]string{messagesPath})
	canonical, err := d.GetSession(t.Context(), canonicalID)
	require.NoError(t, err)
	require.NotNil(t, canonical)

	// meta.json is removed, so the next sync demotes the session to the
	// directory-name fallback ID. Bump the transcript mtime so the sync does
	// not skip the otherwise-unchanged file.
	require.NoError(t, os.Remove(metaPath))
	future := time.Now().Add(time.Hour)
	require.NoError(t, os.Chtimes(messagesPath, future, future))

	detail, err := svc.Sync(t.Context(), service.SyncInput{
		ID: canonicalID,
	})
	require.NoError(t, err)
	require.NotNil(t, detail)
	assert.Equal(t, "vibe:"+dirName, detail.ID)

	stale, err := d.GetSession(t.Context(), canonicalID)
	require.NoError(t, err)
	assert.Nil(t, stale)
}

func TestDirectBackend_Sync_MissingNonVibeIDDoesNotReturnSamePathSession(t *testing.T) {
	claudeDir := t.TempDir()
	d := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), d, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {claudeDir},
		},
		Machine: "local",
	})
	svc := service.NewDirectBackend(d, engine)

	projectDir := filepath.Join(claudeDir, "ClaudeProbe")
	require.NoError(t, os.MkdirAll(projectDir, 0o755))
	path := filepath.Join(projectDir, "requested.jsonl")
	const usageCmd = "<command-name>/usage</command-name>\n" +
		"            <command-message>usage</command-message>\n" +
		"            <command-args></command-args>"
	require.NoError(t, os.WriteFile(
		path,
		[]byte(testjsonl.ClaudeUserJSON(usageCmd, "2026-06-17T12:00:00Z")+"\n"),
		0o644,
	))

	require.NoError(t, d.UpsertSession(t.Context(), db.Session{
		ID:       "requested",
		Project:  "proj",
		Machine:  "local",
		Agent:    "claude",
		FilePath: &path,
	}))
	require.NoError(t, d.UpsertSession(t.Context(), db.Session{
		ID:       "unrelated",
		Project:  "proj",
		Machine:  "local",
		Agent:    "claude",
		FilePath: &path,
	}))

	detail, err := svc.Sync(t.Context(), service.SyncInput{
		ID: "requested",
	})
	assert.Nil(t, detail)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `sync: session "requested" was not found after sync`)
}

// TestDirectBackend_Watch_UnknownID_Errors verifies that Watch
// on a missing session returns a clear "session not found" error
// instead of producing an indefinite heartbeat channel.
func TestDirectBackend_Watch_UnknownID_Errors(t *testing.T) {
	t.Parallel()
	svc, _ := newDirectTestSvc(t)

	_, err := svc.Watch(t.Context(), "does-not-exist")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "session not found")
	assert.Contains(t, err.Error(), "does-not-exist")
}

func writeDirectVSCopilotTrace(
	t *testing.T,
	tracePath, requestedID, untouchedID, requestedText, untouchedText string,
	modTime time.Time,
) {
	t.Helper()
	data := strings.Join([]string{
		directVSCopilotTraceLine(requestedID, "requested",
			"1781293600000000000", "1781293610000000000", requestedText),
		directVSCopilotTraceLine(untouchedID, "untouched",
			"1781294552800436000", "1781294586729109400", untouchedText),
	}, "\n") + "\n"
	require.NoError(t, os.WriteFile(tracePath, []byte(data), 0o644))
	require.NoError(t, os.Chtimes(tracePath, modTime, modTime))
}

func directVSCopilotTraceLine(
	conversationID, spanID, start, end, prompt string,
) string {
	inputMessages, _ := json.Marshal(
		`[{"role":"user","parts":[{"type":"text","content":"` +
			prompt + `"}]}]`,
	)
	traceID := directVSCopilotTraceHexID("trace:"+conversationID, 32)
	otelSpanID := directVSCopilotTraceHexID("span:"+spanID, 16)
	return `{"resourceSpans":[{"scopeSpans":[{"spans":[{"traceId":"` +
		traceID + `","spanId":"` + otelSpanID +
		`","name":"chat gpt-5.5","startTimeUnixNano":"` + start +
		`","endTimeUnixNano":"` + end +
		`","attributes":[` +
		`{"key":"gen_ai.conversation.id","value":{"stringValue":"` +
		conversationID + `"}},` +
		`{"key":"gen_ai.operation.name","value":{"stringValue":"chat"}},` +
		`{"key":"gen_ai.input.messages","value":{"stringValue":` +
		string(inputMessages) + `}}` +
		`]}]}]}]}`
}

func directVSCopilotTraceHexID(seed string, hexChars int) string {
	sum := sha256.Sum256([]byte(seed))
	return hex.EncodeToString(sum[:])[:hexChars]
}

// TestDirectBackend_Messages_InvalidDirection verifies that the
// service layer rejects direction values outside {asc, desc}. HTTP
// and CLI both route through this, so the contract is enforced
// uniformly.
func TestDirectBackend_Messages_InvalidDirection(t *testing.T) {
	t.Parallel()
	svc, _ := newDirectTestSvc(t)

	_, err := svc.Messages(t.Context(), "sid",
		service.MessageFilter{Direction: "backwards"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid direction")
	assert.Contains(t, err.Error(), "backwards")
}

// TestReadOnlyBackend_Sync_IsReadOnly verifies that a backend
// constructed via NewReadOnlyBackend rejects Sync with
// db.ErrReadOnly regardless of the input.
func TestReadOnlyBackend_Sync_IsReadOnly(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	// Pass the *db.DB as a db.Store; the constructor's type
	// parameter restricts Sync capability, not read access.
	var store db.Store = d
	svc := service.NewReadOnlyBackend(store)

	_, err := svc.Sync(t.Context(), service.SyncInput{
		Path: "/tmp/session.jsonl",
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, db.ErrReadOnly,
		"expected db.ErrReadOnly, got %v", err)
}

// TestDirectBackend_Messages_DescOmittedFrom exercises the
// "omitted From in desc mode == newest page" branch: when the
// filter's From pointer is nil, the backend promotes it to
// MaxInt32 so a descending query returns the newest messages.
func TestDirectBackend_Messages_DescOmittedFrom(t *testing.T) {
	t.Parallel()
	svc, env := newDirectTestSvc(t)
	sid := env.InsertSession(t)

	// Seed 5 user messages, ordinals 0..4.
	dbtest.SeedMessages(t, env.db, dbtest.UserMessagesf(sid, 5, "m%d")...)

	list, err := svc.Messages(t.Context(), sid, service.MessageFilter{
		Direction: "desc",
		Limit:     10,
	})
	require.NoError(t, err)
	require.NotNil(t, list)
	require.Equal(t, 5, list.Count)
	for i, m := range list.Messages {
		wantOrd := 4 - i
		assert.Equal(t, wantOrd, m.Ordinal,
			"desc iteration should return highest ordinal first")
	}
	assert.True(t, strings.HasPrefix(list.Messages[0].Content, "m4"))
}

// TestDirectBackend_Messages_DescExplicitZeroFrom verifies that an
// explicit From=0 in descending mode starts at ordinal 0 (returning
// only the ordinal-0 message) rather than being treated as "omitted"
// and promoted to MaxInt32.
func TestDirectBackend_Messages_DescExplicitZeroFrom(t *testing.T) {
	t.Parallel()
	svc, env := newDirectTestSvc(t)
	sid := env.InsertSession(t)

	dbtest.SeedMessages(t, env.db, dbtest.UserMessagesf(sid, 5, "m%d")...)

	zero := 0
	list, err := svc.Messages(t.Context(), sid, service.MessageFilter{
		Direction: "desc",
		From:      &zero,
		Limit:     10,
	})
	require.NoError(t, err)
	require.NotNil(t, list)
	require.Equal(t, 1, list.Count,
		"explicit From=0 in desc should start at ordinal 0 and "+
			"return only that message")
	assert.Equal(t, 0, list.Messages[0].Ordinal)
}

// TestDirectBackend_Messages_AroundMutuallyExclusiveWithFrom verifies that
// combining Around with an explicit From is rejected: the two retrieval
// modes (symmetric window vs. linear pagination) cannot both be requested.
func TestDirectBackend_Messages_AroundMutuallyExclusiveWithFrom(t *testing.T) {
	t.Parallel()
	svc, env := newDirectTestSvc(t)
	sid := env.InsertSession(t)
	dbtest.SeedMessages(t, env.db, dbtest.UserMessagesf(sid, 5, "m%d")...)

	around, from := 2, 1
	_, err := svc.Messages(t.Context(), sid, service.MessageFilter{
		Around: &around,
		From:   &from,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "around is mutually exclusive with from/direction")
	_, err = svc.Messages(t.Context(), sid, service.MessageFilter{Around: &around, CompactBoundaryOnly: true})
	assert.ErrorIs(t, err, service.ErrAroundMutuallyExclusive)
}

// TestDirectBackend_Messages_AroundMutuallyExclusiveWithDirection is the
// Direction half of the same guard: an explicit non-default Direction
// alongside Around must also be rejected.
func TestDirectBackend_Messages_AroundMutuallyExclusiveWithDirection(t *testing.T) {
	t.Parallel()
	svc, env := newDirectTestSvc(t)
	sid := env.InsertSession(t)
	dbtest.SeedMessages(t, env.db, dbtest.UserMessagesf(sid, 5, "m%d")...)

	around := 2
	_, err := svc.Messages(t.Context(), sid, service.MessageFilter{
		Around:    &around,
		Direction: "desc",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "around is mutually exclusive with from/direction")
}

// TestDirectBackend_Messages_BeforeAfterRequireAround verifies that Before
// or After without Around is rejected rather than silently ignored.
func TestDirectBackend_Messages_BeforeAfterRequireAround(t *testing.T) {
	t.Parallel()
	svc, env := newDirectTestSvc(t)
	sid := env.InsertSession(t)
	dbtest.SeedMessages(t, env.db, dbtest.UserMessagesf(sid, 5, "m%d")...)

	before := 2
	_, err := svc.Messages(t.Context(), sid, service.MessageFilter{
		Before: &before,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "before/after require around")
}

// TestDirectBackend_Messages_AroundDefaultsBeforeAfter verifies that Around
// with Before/After both omitted defaults to 5 messages on each side.
func TestDirectBackend_Messages_AroundDefaultsBeforeAfter(t *testing.T) {
	t.Parallel()
	svc, env := newDirectTestSvc(t)
	sid := env.InsertSession(t)
	// 12 messages, ordinals 0..11.
	dbtest.SeedMessages(t, env.db, dbtest.UserMessagesf(sid, 12, "m%d")...)

	around := 6
	list, err := svc.Messages(t.Context(), sid, service.MessageFilter{
		Around: &around,
	})
	require.NoError(t, err)
	require.NotNil(t, list)
	require.Equal(t, 11, list.Count, "default before=5/after=5 around ordinal 6 "+
		"spans ordinals 1..11 (only 5 exist after 6)")
	assert.Equal(t, 1, list.Messages[0].Ordinal)
	assert.Equal(t, 11, list.Messages[len(list.Messages)-1].Ordinal)
}

// TestDirectBackend_Messages_AroundWithRoles verifies that Roles reaches
// GetMessagesWindow: only messages matching a role in Roles are returned,
// with the anchor always included.
func TestDirectBackend_Messages_AroundWithRoles(t *testing.T) {
	t.Parallel()
	svc, env := newDirectTestSvc(t)
	sid := env.InsertSession(t)
	dbtest.SeedMessages(t, env.db,
		dbtest.UserMsg(sid, 0, "u0"),
		dbtest.AsstMsg(sid, 1, "a1"),
		dbtest.UserMsg(sid, 2, "u2"),
		dbtest.AsstMsg(sid, 3, "a3"),
		dbtest.UserMsg(sid, 4, "u4"),
	)

	around := 2
	before, after := 1, 1
	list, err := svc.Messages(t.Context(), sid, service.MessageFilter{
		Around: &around,
		Before: &before,
		After:  &after,
		Roles:  []string{"user"},
	})
	require.NoError(t, err)
	require.NotNil(t, list)
	require.Equal(t, 3, list.Count)
	for _, m := range list.Messages {
		assert.Equal(t, "user", m.Role)
	}
	assert.Equal(t, []int{0, 2, 4}, []int{
		list.Messages[0].Ordinal, list.Messages[1].Ordinal, list.Messages[2].Ordinal,
	})
}

// TestDirectBackend_Messages_ResponseWindowBounds verifies that MessageList
// reports FirstOrdinal/LastOrdinal from the returned window (non-empty
// case) and leaves them nil when the result is empty.
func TestDirectBackend_Messages_ResponseWindowBounds(t *testing.T) {
	t.Parallel()
	svc, env := newDirectTestSvc(t)
	sid := env.InsertSession(t)
	dbtest.SeedMessages(t, env.db, dbtest.UserMessagesf(sid, 5, "m%d")...)

	list, err := svc.Messages(t.Context(), sid, service.MessageFilter{
		Limit: 10,
	})
	require.NoError(t, err)
	require.NotNil(t, list)
	require.NotNil(t, list.FirstOrdinal)
	require.NotNil(t, list.LastOrdinal)
	assert.Equal(t, 0, *list.FirstOrdinal)
	assert.Equal(t, 4, *list.LastOrdinal)

	emptyList, err := svc.Messages(t.Context(), "no-such-session",
		service.MessageFilter{Limit: 10})
	require.NoError(t, err)
	require.NotNil(t, emptyList)
	assert.Equal(t, 0, emptyList.Count)
	assert.Nil(t, emptyList.FirstOrdinal)
	assert.Nil(t, emptyList.LastOrdinal)
}

// TestDirectBackend_Messages_AroundOmittedBeforeAfterNoOtherFlags mirrors
// the CLI's zero-flag `--around N` invocation: only Around is set (no
// Before/After/From/Direction), which must succeed using the default
// before/after window rather than tripping the mutual-exclusion guard.
func TestDirectBackend_Messages_AroundOmittedBeforeAfterNoOtherFlags(t *testing.T) {
	t.Parallel()
	svc, env := newDirectTestSvc(t)
	sid := env.InsertSession(t)
	dbtest.SeedMessages(t, env.db, dbtest.UserMessagesf(sid, 12, "m%d")...)

	around := 5
	list, err := svc.Messages(t.Context(), sid, service.MessageFilter{
		Around: &around,
	})
	require.NoError(t, err)
	require.NotNil(t, list)
	assert.Equal(t, 11, list.Count)
}

// capturingWindowStore is a minimal db.Store fake that records the
// db.MessageWindow passed to GetMessagesWindow so tests can assert on what
// directBackend.Messages forwards to the store without needing a real
// dataset. GetSession supplies the stable revision that revision-bound reads
// require; every other db.Store method comes from the embedded nil interface
// and would panic if a test path reached it.
type capturingWindowStore struct {
	db.Store
	captured db.MessageWindow
}

func (f *capturingWindowStore) GetSession(
	_ context.Context, id string,
) (*db.Session, error) {
	revision := "1"
	return &db.Session{ID: id, TranscriptRevision: &revision}, nil
}

func (f *capturingWindowStore) GetMessagesWindow(
	_ context.Context, _ string, w db.MessageWindow,
) ([]db.Message, error) {
	f.captured = w
	return nil, nil
}

// TestDirectBackend_Messages_AroundClampsOversizedBefore verifies that an
// arbitrarily large --before value (e.g. before=10^9) cannot bypass
// db.MaxMessageLimit: the window forwarded to the store is capped so
// before+after+1 never exceeds the max, matching the silent-clamp
// convention the linear path already applies to Limit.
func TestDirectBackend_Messages_AroundClampsOversizedBefore(t *testing.T) {
	t.Parallel()
	store := &capturingWindowStore{}
	svc := service.NewReadOnlyBackend(store)

	around, huge := 100, 1_000_000_000
	_, err := svc.Messages(t.Context(), "sid", service.MessageFilter{
		Around: &around,
		Before: &huge,
	})
	require.NoError(t, err)
	total := store.captured.Before + store.captured.After + 1
	assert.LessOrEqual(t, total, db.MaxMessageLimit,
		"oversized before must be clamped so the window never exceeds MaxMessageLimit")
	assert.Positive(t, store.captured.After,
		"the other side of the window must not be starved to zero")
}

// TestDirectBackend_Messages_AroundClampsOversizedAfter is the After half of
// the same guard.
func TestDirectBackend_Messages_AroundClampsOversizedAfter(t *testing.T) {
	t.Parallel()
	store := &capturingWindowStore{}
	svc := service.NewReadOnlyBackend(store)

	around, huge := 100, 1_000_000_000
	_, err := svc.Messages(t.Context(), "sid", service.MessageFilter{
		Around: &around,
		After:  &huge,
	})
	require.NoError(t, err)
	total := store.captured.Before + store.captured.After + 1
	assert.LessOrEqual(t, total, db.MaxMessageLimit,
		"oversized after must be clamped so the window never exceeds MaxMessageLimit")
	assert.Positive(t, store.captured.Before,
		"the other side of the window must not be starved to zero")
}

// TestDirectBackend_Messages_AroundClampsCombinedOversizedWindow verifies
// that Before and After sharing one budget are scaled down proportionally
// (not independently capped to MaxMessageLimit each, which would still let
// the combined window reach ~2x the max) when both are oversized.
func TestDirectBackend_Messages_AroundClampsCombinedOversizedWindow(t *testing.T) {
	t.Parallel()
	store := &capturingWindowStore{}
	svc := service.NewReadOnlyBackend(store)

	around, hugeBefore, hugeAfter := 100, 1_000_000_000, 1_000_000_000
	_, err := svc.Messages(t.Context(), "sid", service.MessageFilter{
		Around: &around,
		Before: &hugeBefore,
		After:  &hugeAfter,
	})
	require.NoError(t, err)
	total := store.captured.Before + store.captured.After + 1
	assert.LessOrEqual(t, total, db.MaxMessageLimit)
	// Equal requests should split the shared budget evenly.
	assert.InDelta(t, store.captured.Before, store.captured.After, 1)
}

// TestDirectBackend_Messages_AroundClampsMaxIntOverflow guards against a
// regression where before+after overflows and wraps negative once either
// side approaches math.MaxInt, which would slip the sum past the budget
// check and forward an effectively unbounded window. Both sides, and the
// combination, must still be clamped to the shared budget.
func TestDirectBackend_Messages_AroundClampsMaxIntOverflow(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		before int
		after  int
	}{
		{"before overflow", math.MaxInt, 1},
		{"after overflow", 1, math.MaxInt},
		{"both overflow", math.MaxInt, math.MaxInt},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := &capturingWindowStore{}
			svc := service.NewReadOnlyBackend(store)

			around := 100
			_, err := svc.Messages(t.Context(), "sid", service.MessageFilter{
				Around: &around,
				Before: &tc.before,
				After:  &tc.after,
			})
			require.NoError(t, err)

			// Check each side against the bound individually, and with
			// require (not assert), before ever adding them together:
			// summing two still-untrusted huge values here would hit the
			// exact same overflow-wraps-negative trap this test exists to
			// catch, silently passing a LessOrEqual check against a
			// wrapped-negative "total" regardless of whether the fix
			// under test is applied.
			require.LessOrEqual(t, store.captured.Before, db.MaxMessageLimit,
				"clamped before must never exceed MaxMessageLimit on its own")
			require.LessOrEqual(t, store.captured.After, db.MaxMessageLimit,
				"clamped after must never exceed MaxMessageLimit on its own")
			assert.GreaterOrEqual(t, store.captured.Before, 0,
				"clamped before must never be negative")
			assert.GreaterOrEqual(t, store.captured.After, 0,
				"clamped after must never be negative")
			total := store.captured.Before + store.captured.After + 1
			assert.LessOrEqual(t, total, db.MaxMessageLimit,
				"an overflow-inducing before/after must still be capped to MaxMessageLimit")
		})
	}
}

// TestDirectBackend_Messages_AroundClampsOversizedWindowEndToEnd is an
// end-to-end regression check with a real SQLite-backed session: an
// oversized --before/--after request must return at most
// db.MaxMessageLimit messages even though more than that many exist on
// both sides of the anchor.
func TestDirectBackend_Messages_AroundClampsOversizedWindowEndToEnd(t *testing.T) {
	t.Parallel()
	svc, env := newDirectTestSvc(t)
	sid := env.InsertSession(t)
	const total = db.MaxMessageLimit + 50
	dbtest.SeedMessages(t, env.db, dbtest.UserMessagesf(sid, total, "m%d")...)

	around, huge := total/2, 1_000_000_000
	list, err := svc.Messages(t.Context(), sid, service.MessageFilter{
		Around: &around,
		Before: &huge,
		After:  &huge,
	})
	require.NoError(t, err)
	require.NotNil(t, list)
	assert.LessOrEqual(t, list.Count, db.MaxMessageLimit,
		"the returned window must not exceed MaxMessageLimit even though "+
			"more than that many messages exist on both sides of the anchor")
	assert.Less(t, list.Count, total,
		"the oversized request must actually be capped below what an "+
			"unclamped window would have returned")
}

// vsCopilotChatTraceLine builds one Visual Studio Copilot trace JSONL line
// carrying a single user-prompt chat span for the given conversation.
func vsCopilotChatTraceLine(conversationID, spanID, prompt string) string {
	encoded, _ := json.Marshal(
		`[{"role":"user","parts":[{"type":"text","content":"` + prompt +
			`"}]}]`,
	)
	return `{"resourceSpans":[{"scopeSpans":[{"spans":[{"traceId":"trace",` +
		`"spanId":"` + spanID + `","name":"chat gpt-5.5",` +
		`"startTimeUnixNano":"1781293600000000000",` +
		`"endTimeUnixNano":"1781293610000000000","attributes":[` +
		`{"key":"gen_ai.conversation.id","value":{"stringValue":"` +
		conversationID + `"}},` +
		`{"key":"gen_ai.operation.name","value":{"stringValue":"chat"}},` +
		`{"key":"gen_ai.input.messages","value":{"stringValue":` +
		string(encoded) + `}}]}]}]}]}`
}

// TestDirectBackendSyncVisualStudioCopilotByIDFollowsConversationToSibling
// verifies that syncing a Visual Studio Copilot session by ID preserves the
// conversation scope: when the stored representative trace is deleted and the
// conversation reappears (with a new turn) in a sibling trace, the sync must
// follow the conversation to the sibling rather than stripping the virtual path
// to the now-deleted representative and doing nothing.
func TestDirectBackendSyncVisualStudioCopilotByIDFollowsConversationToSibling(
	t *testing.T,
) {
	tracesDir := t.TempDir()
	conversationID := "4a8f63f6-7626-4416-a874-fc7bd2c3f005"
	sessionID := "visualstudio-copilot:" + conversationID
	primary := filepath.Join(
		tracesDir, "20260611T145205_aaaa1111_VSGitHubCopilot_traces.jsonl",
	)
	require.NoError(t, os.WriteFile(primary, []byte(
		vsCopilotChatTraceLine(conversationID, "a1", "First.")+"\n"), 0o644))

	d := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), d, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentVSCopilot: {tracesDir},
		},
		Machine: "local",
	})
	require.NotZero(t, engine.SyncAll(t.Context(), nil).Synced)
	svc := service.NewDirectBackend(d, engine)

	// The representative trace is deleted and the conversation reappears in a
	// sibling with a second turn (log rotation). The sibling also holds an
	// unrelated conversation that must not be created by a scoped single-session
	// sync.
	otherID := "c0aca2e3-d1f2-4d28-bd5e-5dab29e2be28"
	require.NoError(t, os.Remove(primary))
	sibling := filepath.Join(
		tracesDir, "20260612T145205_bbbb2222_VSGitHubCopilot_traces.jsonl",
	)
	require.NoError(t, os.WriteFile(sibling, []byte(strings.Join([]string{
		vsCopilotChatTraceLine(conversationID, "a1", "First."),
		vsCopilotChatTraceLine(conversationID, "b1", "Second."),
		vsCopilotChatTraceLine(otherID, "o1", "Unrelated conversation."),
	}, "\n")+"\n"), 0o644))

	_, err := svc.Sync(
		t.Context(), service.SyncInput{ID: sessionID},
	)
	require.NoError(t, err)

	sess, err := d.GetSession(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, 2, sess.MessageCount,
		"sync by ID must follow the conversation to the sibling trace, not "+
			"strip the virtual path to the deleted representative")

	other, err := d.GetSession(
		t.Context(), "visualstudio-copilot:"+otherID,
	)
	require.NoError(t, err)
	assert.Nil(t, other,
		"a scoped single-session sync must not insert unrelated conversations "+
			"from the same trace file")
}

func TestDirectBackend_Stats_ArchiveOnlyHostOutcomesUnavailable(t *testing.T) {
	svc, env := newDirectTestSvc(t)
	require.NoError(t, env.db.EnableArchiveOnly(t.Context()))
	stats, err := svc.Stats(t.Context(), service.StatsFilter{
		Since: "28d", Agent: "claude", IncludeGitOutcomes: true, IncludeGitHubOutcomes: true,
	})
	require.NoError(t, err)
	assert.Nil(t, stats.OutcomeStats)
	require.NotNil(t, stats.CodeAttribution)
	require.Len(t, stats.CodeAttribution.Sources, 2)
	for i, provider := range []string{"git", "github"} {
		source := stats.CodeAttribution.Sources[i]
		assert.Equal(t, provider, source.Provider)
		assert.Equal(t, "unavailable", source.Status)
		assert.Nil(t, source.Metrics)
		assert.Contains(t, source.Warnings, provider+" outcomes are unavailable in an archive-only database")
	}
}

func TestValidateUsageRefreshRequiresCombinedID(t *testing.T) {
	for _, input := range []service.SyncInput{
		{UsageRefresh: true, Subagents: true},
		{ID: "parent", UsageRefresh: true},
	} {
		require.ErrorIs(t, service.ValidateUsageRefresh(input), service.ErrInvalidUsageRefresh)
	}
}

// Sync by an ID the archive hasn't stored indexes the session from its
// transcript, while an excluded session whose transcript still exists stays
// out.
func TestDirectBackend_Sync_UnindexedID(t *testing.T) {
	const claudeID = "0b5e8c1a-4f2d-4a6b-9c3e-1d2f3a4b5c6d"
	const freebuffID = "project-0:2026-07-15T10-00-00.000Z"
	const excludedID = "1a2b3c4d-5e6f-4a7b-8c9d-0e1f2a3b4c5d"
	d := dbtest.OpenTestDB(t)
	claudeRoot, codebuffRoot := t.TempDir(), t.TempDir()
	engine := sync.NewEngine(t.Context(), d, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude:   {claudeRoot},
			parser.AgentCodebuff: {codebuffRoot},
		},
		Machine: "local",
	})
	t.Cleanup(engine.Close)
	backend := service.NewDirectBackend(d, engine)

	writeClaude := func(id string) string {
		t.Helper()
		path := filepath.Join(claudeRoot, "-work-project", id+".jsonl")
		dbtest.WriteTestFile(t, path, []byte(testjsonl.ClaudeUserWithSessionIDJSON("started minutes ago", "2026-12-10T12:00:00Z", id, "/work/project")+"\n"))
		return path
	}
	writeClaude(claudeID)
	chat := filepath.Join(codebuffRoot, "project-0", "chats", "2026-07-15T10-00-00.000Z")
	dbtest.WriteTestFile(t, filepath.Join(chat, "chat-messages.json"),
		[]byte(`[{"id":"user-1","variant":"user","content":"started minutes ago","timestamp":"03:04 PM"}]`))
	dbtest.WriteTestFile(t, filepath.Join(chat, "run-state.json"),
		[]byte(`{"sessionState":{"mainAgentState":{"agentType":"base2-free-deepseek"}}}`))

	for _, tc := range []struct{ name, raw, stored string }{
		{"Claude raw UUID", claudeID, claudeID},
		// Found through the Codebuff folder but stored under freebuff:.
		{"Freebuff raw ID", freebuffID, "freebuff:" + freebuffID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			detail, err := backend.Sync(t.Context(), service.SyncInput{ID: tc.raw})
			require.NoError(t, err)
			require.NotNil(t, detail)
			assert.Equal(t, tc.stored, detail.ID)
		})
	}

	t.Run("excluded", func(t *testing.T) {
		_, err := backend.Sync(t.Context(), service.SyncInput{Path: writeClaude(excludedID)})
		require.NoError(t, err)
		require.NoError(t, d.DeleteSession(t.Context(), excludedID))

		detail, err := backend.Sync(t.Context(), service.SyncInput{ID: excludedID})
		require.ErrorIs(t, err, service.ErrSessionNotFound)
		require.ErrorContains(t, err, "was not found after sync")
		assert.Nil(t, detail)
	})
}

func TestDirectBackendSyncPathParentTraversal(t *testing.T) {
	const id = "0b5e8c1a-4f2d-4a6b-9c3e-1d2f3a4b5c6d"
	d := dbtest.OpenTestDB(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	engine := sync.NewEngine(t.Context(), d, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}})
	t.Cleanup(engine.Close)
	path := filepath.Join(root, "p", id+".jsonl")
	dbtest.WriteTestFile(t, path, []byte(testjsonl.ClaudeUserWithSessionIDJSON("hello", "2026-12-10T12:00:00Z", id, "/p")+"\n"))

	input := service.SyncInput{Path: root + filepath.FromSlash("/missing/../p/"+id+".jsonl")}
	detail, err := service.NewDirectBackend(d, engine).Sync(t.Context(), input)
	if os.PathSeparator == '\\' {
		// Windows collapses missing\.. before opening the file.
		require.NoError(t, err)
		require.NotNil(t, detail)
		assert.Equal(t, id, detail.ID)
	} else {
		require.Error(t, err)
		assert.Nil(t, detail)
	}

	input.Path = root + filepath.FromSlash("/p/../p/"+id+".jsonl")
	svc := service.NewDirectBackend(d, engine)
	detail, err = svc.Sync(t.Context(), input)
	require.NoError(t, err)
	require.NotNil(t, detail)
	require.NoError(t, d.SoftDeleteSession(t.Context(), detail.ID))
	_, err = svc.Sync(t.Context(), input)
	require.ErrorIs(t, err, db.ErrSessionTrashed)
}

func TestDirectBackendSyncUnreadablePath(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("requires Unix file permissions and an unprivileged reader")
	}
	for _, filename := range []string{"example.json", "example.messages.json"} {
		for _, saved := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/saved=%t", filename, saved), func(t *testing.T) {
				t.Parallel()
				d := dbtest.OpenTestDB(t)
				root := t.TempDir()
				engine := sync.NewEngine(t.Context(), d, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentCline: {root}}, Machine: "local"})
				t.Cleanup(engine.Close)
				svc := service.NewDirectBackend(d, engine)
				dir := filepath.Join(root, "data", "sessions", "example")
				path := filepath.Join(dir, "example.json")
				dbtest.WriteTestFile(t, path, []byte(`{"session_id":"example","cwd":"/workspace","started_at":"2026-09-12T10:00:00Z"}`))
				dbtest.WriteTestFile(t, filepath.Join(dir, "example.messages.json"), []byte(`{"version":1,"messages":[{"id":"m1","role":"user","content":[{"type":"text","text":"start"}],"ts":1000}]}`))
				if saved {
					require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
				}
				require.NoError(t, os.Chmod(filepath.Join(dir, filename), 0))
				_, err := svc.Sync(t.Context(), service.SyncInput{Path: path})
				require.ErrorContains(t, err, filepath.Join(dir, filename))
				require.ErrorContains(t, err, "permission denied")
			})
		}
	}
}

func TestDirectBackendSyncPathReportsRememberedParseFailure(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	root := t.TempDir()
	engine := sync.NewEngine(t.Context(), d, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentCline: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	svc := service.NewDirectBackend(d, engine)
	dir := filepath.Join(root, "data", "sessions", "example")
	path := filepath.Join(dir, "example.json")
	dbtest.WriteTestFile(t, path, []byte(`{"session_id":}`))
	dbtest.WriteTestFile(t, filepath.Join(dir, "example.messages.json"), []byte(`{"version":1,"messages":[]}`))
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Failed)
	require.Zero(t, engine.SyncAll(t.Context(), nil).Failed, "background syncs skip a remembered failure")

	_, err := svc.Sync(t.Context(), service.SyncInput{Path: path})
	require.ErrorContains(t, err, path)
	require.NotErrorIs(t, err, service.ErrSessionNotFound)
}

func TestDirectBackendSyncPathIgnoresBrokenSibling(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	root := t.TempDir()
	path := filepath.Join(root, "state.db")
	conn, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	_, err = conn.ExecContext(t.Context(), `
		CREATE TABLE sessions (id TEXT PRIMARY KEY, source TEXT NOT NULL, model TEXT, parent_session_id TEXT, started_at REAL NOT NULL, ended_at REAL,
			message_count INTEGER DEFAULT 0, input_tokens INTEGER DEFAULT 0, output_tokens INTEGER DEFAULT 0, cache_read_tokens INTEGER DEFAULT 0,
			cache_write_tokens INTEGER DEFAULT 0, reasoning_tokens INTEGER DEFAULT 0, estimated_cost_usd REAL, actual_cost_usd REAL,
			cost_status TEXT, cost_source TEXT, title TEXT, api_call_count INTEGER DEFAULT 0);
		CREATE TABLE messages (id INTEGER PRIMARY KEY AUTOINCREMENT, session_id TEXT NOT NULL, role TEXT NOT NULL, content TEXT, tool_call_id TEXT,
			tool_calls TEXT, timestamp REAL NOT NULL, finish_reason TEXT, reasoning TEXT, reasoning_content TEXT, reasoning_details TEXT,
			codex_reasoning_items TEXT, codex_message_items TEXT);
		INSERT INTO sessions (id, source, started_at) VALUES ('healthy', 'cli', 1778767200), ('broken', 'cli', 1778767200);
		INSERT INTO messages (session_id, role, content, timestamp) VALUES ('healthy', 'user', 'hello', 1778767210), ('broken', 'user', 'hello', 1778767210);`)
	require.NoError(t, err)
	engine := sync.NewEngine(t.Context(), d, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentHermes: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	svc := service.NewDirectBackend(d, engine)
	require.Equal(t, 2, engine.SyncAll(t.Context(), nil).Synced)
	_, err = conn.ExecContext(t.Context(), `UPDATE messages SET timestamp = 'bad' WHERE session_id = 'broken'`)
	require.NoError(t, err)

	detail, err := svc.Sync(t.Context(), service.SyncInput{Path: parser.VirtualSourcePath(path, "healthy")})
	require.NoError(t, err)
	assert.Equal(t, "hermes:healthy", detail.ID)
	_, err = svc.Sync(t.Context(), service.SyncInput{Path: parser.VirtualSourcePath(path, "broken")})
	require.ErrorContains(t, err, "scan hermes message")

	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		return
	}
	require.NoError(t, os.Chmod(path, 0))
	_, err = svc.Sync(t.Context(), service.SyncInput{Path: parser.VirtualSourcePath(path, "healthy")})
	require.ErrorIs(t, err, fs.ErrPermission)
}

func TestDirectBackendSyncPathWaitsAsLiveSync(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	root := t.TempDir()
	engine := sync.NewEngine(t.Context(), d, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentAider: {root}}})
	t.Cleanup(engine.Close)
	svc := service.NewDirectBackend(d, engine)
	path := filepath.Join(root, parser.AiderHistoryFileName())
	dbtest.WriteTestFile(t, path, []byte("# aider chat started at 2026-06-09 14:01:00\n#### hello  \nanswer\n"))
	done := make(chan error, 1)
	var live bool
	require.NoError(t, engine.RunExclusive(func() error {
		go func() {
			_, err := svc.Sync(t.Context(), service.SyncInput{Path: parser.AiderVirtualPath(path, 0)})
			done <- err
		}()
		live = assert.Eventually(t, engine.LiveSyncWaiting, 5*time.Second, 5*time.Millisecond)
		return nil
	}))
	require.NoError(t, <-done)
	require.True(t, live)
}

func TestDirectBackendSyncPathFailures(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	root := t.TempDir()
	engine := sync.NewEngine(t.Context(), d, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}})
	t.Cleanup(engine.Close)
	svc := service.NewDirectBackend(d, engine)
	path := filepath.Join(t.TempDir(), "session.jsonl")
	dbtest.WriteTestFile(t, path, []byte("{}"))
	require.NoError(t, d.UpsertSession(t.Context(), db.Session{ID: "old", Agent: "claude", Project: "proj", FilePath: &path}))
	_, err := svc.Sync(t.Context(), service.SyncInput{Path: path})
	require.ErrorIs(t, err, service.ErrSessionNotFound)
	require.ErrorContains(t, err, "configured agent folder")
	_, err = svc.Sync(t.Context(), service.SyncInput{Path: "./session.jsonl"})
	require.ErrorIs(t, err, service.ErrSessionNotFound)
	require.ErrorContains(t, err, "absolute path on the server")
	path = filepath.Join(root, "proj", "trashed.jsonl")
	dbtest.WriteTestFile(t, path, []byte("{}"))
	require.NoError(t, d.UpsertSession(t.Context(), db.Session{ID: "trashed", Agent: "claude", Project: "proj", FilePath: &path}))
	require.NoError(t, d.SoftDeleteSession(t.Context(), "trashed"))
	_, err = svc.Sync(t.Context(), service.SyncInput{Path: path})
	require.ErrorIs(t, err, db.ErrSessionTrashed)
	require.ErrorContains(t, err, "from Trash, then sync again")
	_, err = svc.Sync(t.Context(), service.SyncInput{ID: "trashed"})
	require.ErrorIs(t, err, db.ErrSessionTrashed)
	require.ErrorContains(t, err, "from Trash, then sync again")
}

func TestDirectBackendSyncVirtualPath(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	root := t.TempDir()
	engine := sync.NewEngine(t.Context(), d, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentAider: {root}}})
	t.Cleanup(engine.Close)
	svc := service.NewDirectBackend(d, engine)
	path := filepath.Join(root, parser.AiderHistoryFileName())
	for _, prompt := range []string{"before", "after editing"} {
		dbtest.WriteTestFile(t, path, []byte("# aider chat started at 2026-06-09 14:01:00\n#### "+prompt+"  \nanswer\n"))
		detail, err := svc.Sync(t.Context(), service.SyncInput{Path: parser.AiderVirtualPath(path, 0)})
		require.NoError(t, err)
		require.NotNil(t, detail.FirstMessage)
		assert.Equal(t, prompt, *detail.FirstMessage)
	}
}
