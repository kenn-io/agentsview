package db

import (
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Every branch must start with plan usage so an empty plan table avoids
// scanning the archive's sessions, messages, and usage events.
func TestPlanUsageCountQueryStartsFromPlanUsage(t *testing.T) {
	t.Parallel()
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
			plan := explainQueryPlan(t, d, query, args...)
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

// seedPlanUsageCountSessions writes sessions that cover each plan usage
// count rule:
//
//   - codex-cloud:plan-a (project alpha, machine m1): plan-only, assistant
//     messages gpt-5-codex at 2026-09-10T10:01Z and gpt-5-mini at
//     2026-09-12T23:30Z; capture missed turns, which must not make it
//     partly captured.
//   - codex-cloud:plan-nomsg (project beta, machine m2): plan-only, no
//     assistant message, started 2026-09-11T05:00Z.
//   - codex-cloud:partly (project alpha): an assistant message and a
//     gpt-5-codex usage event at 2026-09-10T12:00Z, 2 turns not captured.
//   - codex-cloud:full (project alpha): an assistant message and a usage
//     event, every turn captured.
//   - claude-a (project alpha): token messages, no plan usage row.
//   - claude-idle (project alpha): no assistant message, no plan usage row.
func seedPlanUsageCountSessions(t *testing.T, d *DB) {
	t.Helper()
	session := func(id, agent, project, machine, started string) Session {
		return Session{
			ID: id, Project: project, Machine: machine, Agent: agent,
			StartedAt: &started, EndedAt: &started, CreatedAt: started,
			MessageCount: 4, UserMessageCount: 2, DataVersion: 1,
		}
	}
	msg := func(id string, ordinal int, role, model, ts string) Message {
		return Message{SessionID: id, Ordinal: ordinal, Role: role, Content: role, Model: model, Timestamp: ts}
	}
	userTurns := func(id, ts string) []Message {
		return []Message{msg(id, 0, "user", "", ts), msg(id, 1, "user", "", ts)}
	}
	captured := func(id string) []Message {
		return append(userTurns(id, "2026-09-10T11:00:00Z"),
			msg(id, 2, "assistant", "gpt-5-codex", "2026-09-10T12:00:00Z"))
	}
	event := func(id, model, ts string) UsageEvent {
		return UsageEvent{
			SessionID: id, Source: "codex-cloud-request", Model: model,
			InputTokens: 100, OutputTokens: 10, OccurredAt: ts, DedupKey: id + ts,
		}
	}
	coverage := func(uncaptured int) *SessionPlanUsage {
		return &SessionPlanUsage{HasCoverage: true, LastCaptureAt: "2026-09-12T00:00:00Z", UncapturedTurns: uncaptured}
	}
	planA := append(userTurns("codex-cloud:plan-a", "2026-09-10T10:00:00Z"),
		msg("codex-cloud:plan-a", 2, "assistant", "gpt-5-codex", "2026-09-10T10:01:00Z"),
		msg("codex-cloud:plan-a", 3, "assistant", "gpt-5-mini", "2026-09-12T23:30:00Z"))
	planAUsage := rootPlanUsage()
	planAUsage.UncapturedTurns = 3
	claudeMessages := append(userTurns("claude-a", "2026-09-10T09:00:00Z"),
		msg("claude-a", 2, "assistant", "claude-sonnet-4", "2026-09-10T09:01:00Z"))
	claudeMessages[2].TokenUsage = []byte(`{"input_tokens":5,"output_tokens":7}`)

	_, err := d.WriteSessionBatch([]SessionBatchWrite{
		{
			Session:  session("codex-cloud:plan-a", "codex-cloud", "alpha", "m1", "2026-09-10T10:00:00Z"),
			Messages: planA, PlanUsage: planAUsage, ReplaceMessages: true, DataVersion: 1,
		},
		{
			Session:   session("codex-cloud:plan-nomsg", "codex-cloud", "beta", "m2", "2026-09-11T05:00:00Z"),
			Messages:  userTurns("codex-cloud:plan-nomsg", "2026-09-11T05:00:00Z"),
			PlanUsage: rootPlanUsage(), ReplaceMessages: true, DataVersion: 1,
		},
		{
			Session:     session("codex-cloud:partly", "codex-cloud", "alpha", "m1", "2026-09-10T11:00:00Z"),
			Messages:    captured("codex-cloud:partly"),
			UsageEvents: []UsageEvent{event("codex-cloud:partly", "gpt-5-codex", "2026-09-10T12:00:00Z")},
			PlanUsage:   coverage(2), ReplaceMessages: true, DataVersion: 1,
		},
		{
			Session:     session("codex-cloud:full", "codex-cloud", "alpha", "m1", "2026-09-10T11:00:00Z"),
			Messages:    captured("codex-cloud:full"),
			UsageEvents: []UsageEvent{event("codex-cloud:full", "gpt-5-codex", "2026-09-10T12:00:00Z")},
			PlanUsage:   coverage(0), ReplaceMessages: true, DataVersion: 1,
		},
		{
			Session:  session("claude-a", "claude", "alpha", "m1", "2026-09-10T09:00:00Z"),
			Messages: claudeMessages, ReplaceMessages: true, DataVersion: 1,
		},
		{
			Session:  session("claude-idle", "claude", "alpha", "m1", "2026-09-10T09:00:00Z"),
			Messages: userTurns("claude-idle", "2026-09-10T09:00:00Z"), ReplaceMessages: true, DataVersion: 1,
		},
	})
	require.NoError(t, err)
}

func TestPlanOnlyCountFilters(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	seedPlanUsageCountSessions(t, d)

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
	t.Parallel()
	d := testDB(t)
	seedPlanUsageCountSessions(t, d)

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

func TestExportPlanOnlyEmptyCost(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	seedPlanUsageCountSessions(t, d)
	started := "2026-09-10T10:00:00Z"
	_, err := d.WriteSessionBatch([]SessionBatchWrite{{
		Session: Session{
			ID: "codex-cloud:unchecked", Project: "alpha", Machine: "m1", Agent: "codex-cloud",
			StartedAt: &started, CreatedAt: started, MessageCount: 1, UserMessageCount: 1, DataVersion: 1,
		},
		Messages: []Message{{
			SessionID: "codex-cloud:unchecked", Role: "user", Content: "user", Timestamp: started,
		}},
		ReplaceMessages: true, DataVersion: 1,
	}})
	require.NoError(t, err)

	result, err := d.ExportSessionSummaries(t.Context(), SessionExportOptions{Limit: 10})
	require.NoError(t, err)
	rows := map[string]SessionSummaryRow{}
	for _, row := range result.Rows {
		rows[row.ID] = row
	}

	planOnly := rows["codex-cloud:plan-a"]
	assert.Nil(t, planOnly.ModelUsage, "a plan-only session exports no token or cost figures")
	require.NotNil(t, planOnly.PlanUsage)
	assert.Equal(t, new(2.25), planOnly.PlanUsage.WeeklyPercent)
	assert.Equal(t, &CaptureCoverageView{LastCaptureAt: "2026-10-01T12:30:00Z", UncapturedTurns: 3},
		planOnly.CaptureCoverage)

	partly := rows["codex-cloud:partly"]
	require.NotNil(t, partly.ModelUsage, "captured tokens still export")
	assert.Equal(t, 100, partly.ModelUsage.InputTokens)
	assert.Nil(t, partly.PlanUsage, "a coverage-only row has no plan usage")
	assert.Equal(t, &CaptureCoverageView{LastCaptureAt: "2026-09-12T00:00:00Z", UncapturedTurns: 2},
		partly.CaptureCoverage)

	claude := rows["claude-a"]
	assert.Nil(t, claude.PlanUsage)
	assert.Nil(t, claude.CaptureCoverage)

	unchecked := rows["codex-cloud:unchecked"]
	assert.Nil(t, unchecked.ModelUsage,
		"a codex-cloud session with no plan usage row yet has unknown, not zero, usage")
	assert.Nil(t, unchecked.PlanUsage)

	// Other sessions without usage keep the zero model usage they always had.
	idle := rows["claude-idle"]
	require.NotNil(t, idle.ModelUsage)
	assert.Empty(t, idle.ModelUsage.Models)
}

// The plan usage count scans message and usage rows for every report, so it
// waits for a bulk-read slot and leaves a reader for quick reads.
func TestPlanUsageCountsWaitForBulkReadSlot(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		d := testDB(t)
		var releases []func()
		for range bulkReadSlots {
			release, err := d.acquireBulkRead(t.Context())
			require.NoError(t, err)
			releases = append(releases, release)
		}
		defer func() {
			for _, release := range releases {
				release()
			}
		}()
		done := make(chan error, 1)
		go func() {
			_, err := d.GetPlanUsageSessionCounts(t.Context(), UsageFilter{From: "2026-09-10", To: "2026-09-12"})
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
	t.Parallel()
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
