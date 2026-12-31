package usagedb

import (
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

// Every branch must start with plan usage so an empty plan table avoids
// scanning the archive's sessions, messages, and usage events.
func TestPlanUsageCountQueryStartsFromPlanUsage(t *testing.T) {
	d := testDB(t)
	for _, tc := range []struct {
		name     string
		filter   UsageFilter
		branches int
	}{
		{name: "unfiltered", branches: 3},
		{name: "date window", filter: UsageFilter{From: "2026-09-10", To: "2026-09-12", Timezone: "UTC"}, branches: 3},
		{name: "model", filter: UsageFilter{Model: "gpt-5-codex"}, branches: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query, args := planUsageCountSQL(tc.filter)
			plan := coretest.ExplainQueryPlan(t, d.DB, query, args...)
			var starts []string
			for i, detail := range plan {
				if detail == "LEFT-MOST SUBQUERY" || detail == "UNION ALL" {
					require.Less(t, i+1, len(plan))
					starts = append(starts, plan[i+1])
				}
			}
			require.Len(t, starts, tc.branches, strings.Join(plan, "\n"))
			for _, start := range starts {
				assert.Regexp(t, `^(SCAN|SEARCH) p\b`, start, strings.Join(plan, "\n"))
			}
		})
	}
}

func TestPlanOnlyCountFilters(t *testing.T) {
	d := testDB(t)
	coretest.SeedPlanUsageCountSessions(t, d.DB)

	for _, tc := range []struct {
		name    string
		filter  UsageFilter
		count   int
		byModel map[string]int
	}{
		{
			name:    "no filter",
			count:   2,
			byModel: map[string]int{"gpt-5-codex": 1, "gpt-5-mini": 1},
		},
		{
			name:    "grouped models count each session once",
			filter:  UsageFilter{ModelAliases: map[string]string{"gpt-5-codex": "gpt-5", "gpt-5-mini": "gpt-5"}},
			count:   2,
			byModel: map[string]int{"gpt-5": 1},
		},
		{name: "other agent", filter: UsageFilter{Agent: "claude"}, byModel: map[string]int{}},
		{
			name:    "excluded agent",
			filter:  UsageFilter{ExcludeAgent: "codex-cloud"},
			byModel: map[string]int{},
		},
		{
			name:    "project",
			filter:  UsageFilter{Project: "alpha"},
			count:   1,
			byModel: map[string]int{"gpt-5-codex": 1, "gpt-5-mini": 1},
		},
		{name: "machine", filter: UsageFilter{Machine: "m2"}, count: 1, byModel: map[string]int{}},
		{
			name:    "include model drops the session with no assistant message",
			filter:  UsageFilter{Model: "gpt-5-mini"},
			count:   1,
			byModel: map[string]int{"gpt-5-mini": 1},
		},
		{
			name:    "exclude model keeps the session with no assistant message",
			filter:  UsageFilter{ExcludeModel: "gpt-5-codex"},
			count:   2,
			byModel: map[string]int{"gpt-5-mini": 1},
		},
		{
			name:    "window matches an assistant message",
			filter:  UsageFilter{From: "2026-09-12", To: "2026-09-12", Timezone: "UTC"},
			count:   1,
			byModel: map[string]int{"gpt-5-mini": 1},
		},
		{
			name:    "window matches started_at of a session with no assistant message",
			filter:  UsageFilter{From: "2026-09-11", To: "2026-09-11", Timezone: "UTC"},
			count:   1,
			byModel: map[string]int{},
		},
		{
			name: "a session whose assistant messages are all excluded is not matched by started_at",
			filter: UsageFilter{
				From: "2026-09-10", To: "2026-09-10", Timezone: "UTC",
				ExcludeModel: "gpt-5-codex,gpt-5-mini",
			},
			byModel: map[string]int{},
		},
		{
			name:    "window outside every session",
			filter:  UsageFilter{From: "2026-09-13", To: "2026-09-20", Timezone: "UTC"},
			byModel: map[string]int{},
		},
		{
			name:    "timezone moves a message into the window",
			filter:  UsageFilter{From: "2026-09-13", To: "2026-09-13", Timezone: "Asia/Tokyo"},
			count:   1,
			byModel: map[string]int{"gpt-5-mini": 1},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := d.GetPlanUsageSessionCounts(t.Context(), tc.filter)
			require.NoError(t, err)
			assert.Equal(t, tc.count, got.PlanOnly, "plan-only sessions")
			assert.Equal(t, tc.byModel, got.PlanOnlyByModel, "plan-only sessions by model")
		})
	}
}

func TestPartlyCapturedCount(t *testing.T) {
	d := testDB(t)
	coretest.SeedPlanUsageCountSessions(t, d.DB)

	for _, tc := range []struct {
		name   string
		filter UsageFilter
		want   int
	}{
		// Only codex-cloud:partly counts: codex-cloud:full captured every
		// turn and codex-cloud:plan-a has no usage events.
		{name: "no filter", want: 1},
		{name: "event in window", filter: UsageFilter{From: "2026-09-10", To: "2026-09-10", Timezone: "UTC"}, want: 1},
		{name: "event outside window", filter: UsageFilter{From: "2026-09-11", To: "2026-09-12", Timezone: "UTC"}},
		{name: "event model included", filter: UsageFilter{Model: "gpt-5-codex"}, want: 1},
		{name: "event model excluded", filter: UsageFilter{ExcludeModel: "gpt-5-codex"}},
		{name: "other project", filter: UsageFilter{Project: "beta"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := d.GetPlanUsageSessionCounts(t.Context(), tc.filter)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got.PartlyCaptured)
		})
	}
}

// The plan usage count scans message and usage rows for every report, so it
// waits for a bulk-read slot and leaves a reader for quick reads.
func TestPlanUsageCountsWaitForBulkReadSlot(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		d := testDB(t)
		addPlans := func(first, count int) {
			var writes []db.SessionBatchWrite
			for i := range count {
				writes = append(writes, db.SessionBatchWrite{
					Session:   db.Session{ID: fmt.Sprintf("plan-%d", first+i), Agent: "codex-cloud", Project: "project", StartedAt: new("2026-09-11T00:00:00Z"), UserMessageCount: 2},
					PlanUsage: coretest.RootPlanUsage(), ReplaceMessages: true, DataVersion: 1,
				})
			}
			_, err := d.WriteSessionBatch(writes)
			require.NoError(t, err)
		}
		addPlans(0, planUsageReadLimit)
		var releases []func()
		for range db.BulkReadSlots {
			release, err := d.AcquireBulkRead(t.Context())
			require.NoError(t, err)
			releases = append(releases, release)
		}
		defer func() {
			for _, release := range releases {
				release()
			}
		}()
		filter := UsageFilter{From: "2026-09-10", To: "2026-09-12", Timezone: "UTC"}
		counts, err := d.GetPlanUsageSessionCounts(t.Context(), filter)
		require.NoError(t, err)
		require.Equal(t, planUsageReadLimit, counts.PlanOnly)
		addPlans(planUsageReadLimit, 1)
		done := make(chan error, 1)
		go func() {
			_, err := d.GetPlanUsageSessionCounts(t.Context(), filter)
			done <- err
		}()
		synctest.Wait()
		select {
		case err := <-done:
			require.Failf(t, "counted plan usage without a bulk-read slot", "error: %v", err)
		default:
		}
		releases[0]()
		releases = releases[1:]
		require.NoError(t, <-done)
	})
}

func TestPlanUsageCountTallyCountsFor(t *testing.T) {
	t.Parallel()
	aliases := map[string]string{"model-a": "group", "model-b": "group"}
	tally := NewPlanUsageCountTally(UsageFilter{ModelAliases: aliases})
	for _, row := range [][3]string{
		{PlanUsageCountKindPlanOnly, "session-a", "model-a"},
		{PlanUsageCountKindPlanOnly, "session-a", "model-b"},
		{PlanUsageCountKindPlanOnly, "session-a", "model-a"},
		{PlanUsageCountKindPlanOnly, "session-b", "model-b"},
		{PlanUsageCountKindPartlyCaptured, "session-c", "model-a"},
	} {
		require.NoError(t, tally.Add(row[0], row[1], row[2], "2026-01-01"))
	}
	require.Equal(t, PlanUsageSessionCounts{PlanOnly: 2, PlanOnlyByModel: map[string]int{"group": 2}, PartlyCaptured: 1}, tally.CountsFor(aliases))
	require.Equal(t, tally.CountsFor(aliases), tally.Counts())
	require.Equal(t, PlanUsageSessionCounts{PlanOnly: 2, PlanOnlyByModel: map[string]int{"model-a": 1, "model-b": 2}, PartlyCaptured: 1}, tally.CountsFor(nil))
	compact := tally.Compact()
	require.Equal(t, tally.Counts(), compact.CountsFor(aliases))
	require.Equal(t, tally.CountsFor(nil), compact.CountsFor(nil))
}

func TestPlanUsageCountSummaryModelSets(t *testing.T) {
	tally := NewPlanUsageCountTally(UsageFilter{From: "2026-01-01", To: "2026-01-01"})
	for _, row := range [][4]string{
		{PlanUsageCountKindPlanOnly, "a", "model-a", "2026-01-01"},
		{PlanUsageCountKindPlanOnly, "a", "model-b", "2026-01-01"},
		{PlanUsageCountKindPlanOnly, "b", "model-b", "2026-01-01"},
		{PlanUsageCountKindPlanOnly, "b", "model-a", "2026-01-01"},
		{PlanUsageCountKindPlanOnly, "b", "model-a", "2026-01-01"},
		{PlanUsageCountKindPlanOnly, "empty", "", "2026-01-01"},
		{PlanUsageCountKindPlanOnly, "outside", "model-c", "2026-01-02"},
		{PlanUsageCountKindPartlyCaptured, "partial", "model-a", "2026-01-01"},
		{PlanUsageCountKindPartlyCaptured, "partial", "model-b", "2026-01-01"},
	} {
		require.NoError(t, tally.Add(row[0], row[1], row[2], row[3]))
	}
	compact := tally.Compact()
	for _, tc := range []struct {
		name    string
		aliases map[string]string
		want    map[string]int
	}{
		{"raw", nil, map[string]int{"model-a": 2, "model-b": 2}},
		{"merged", map[string]string{"model-a": "group", "model-b": "group"}, map[string]int{"group": 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := PlanUsageSessionCounts{PlanOnly: 3, PartlyCaptured: 1, PlanOnlyByModel: tc.want}
			require.Equal(t, want, tally.CountsFor(tc.aliases))
			require.Equal(t, want, compact.CountsFor(tc.aliases))
		})
	}
}

func TestPlanUsageCountSummaryCompactDeduplicatesModelSets(t *testing.T) {
	t.Parallel()
	tally := NewPlanUsageCountTally(UsageFilter{})
	backing := "model-a" + strings.Repeat("x", 1024)
	model := backing[:len("model-a")]
	const sessions = 500
	for i := range sessions {
		require.NoError(t, tally.Add(PlanUsageCountKindPlanOnly, fmt.Sprintf("session-%036d", i), model, ""))
	}
	compact := tally.Compact()
	require.Len(t, compact.sets, 1)
	require.Len(t, compact.sets[0].models, 1)
	assert.NotEqual(t,
		uintptr(unsafe.Pointer(unsafe.StringData(backing))),
		uintptr(unsafe.Pointer(unsafe.StringData(compact.sets[0].models[0]))),
		"compacted model names must not pin a larger backing buffer")
	require.Less(t, compact.Bytes(), int64(1024))
	require.Equal(t, PlanUsageSessionCounts{
		PlanOnly:        sessions,
		PlanOnlyByModel: map[string]int{"model-a": sessions},
	}, compact.CountsFor(nil))
}

func BenchmarkPlanUsageCountSummaryCompact(b *testing.B) {
	tally := NewPlanUsageCountTally(UsageFilter{})
	model := ("model-a" + strings.Repeat("x", 8<<20))[:len("model-a")]
	const sessions = 10_000
	for i := range sessions {
		require.NoError(b, tally.Add(PlanUsageCountKindPlanOnly, fmt.Sprintf("session-%036d", i), model, ""))
	}
	var compact *PlanUsageCountSummary
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		compact = tally.Compact()
	}
	b.StopTimer()
	require.Less(b, compact.Bytes(), int64(1024))
	require.Equal(b, PlanUsageSessionCounts{
		PlanOnly:        sessions,
		PlanOnlyByModel: map[string]int{"model-a": sessions},
	}, compact.CountsFor(nil))
	b.ReportMetric(float64(compact.Bytes()), "summary-B/op")
}
