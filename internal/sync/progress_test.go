package sync

import (
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
)

// TestAnomalyAccumulator_RecordUnknownSchemaSession verifies whole-session
// accumulation per agent (no per-source dedup) and that a reset clears it.
func TestAnomalyAccumulator_RecordUnknownSchemaSession(t *testing.T) {
	t.Parallel()
	var acc sessionwrite.AnomalyAccumulator
	acc.Reset()

	acc.RecordUnknownSchemaSession("antigravity")
	acc.RecordUnknownSchemaSession("antigravity")
	acc.RecordUnknownSchemaSession("antigravity-cli")

	var stats SyncStats
	acc.MergeInto(&stats.Anomalies)
	assert.Equal(t, 3, stats.Anomalies.UnknownSchemaSessionsTotal)
	assert.Equal(t, map[string]int{"antigravity": 2, "antigravity-cli": 1},
		stats.Anomalies.UnknownSchemaSessionsByAgent)
	assert.False(t, stats.Anomalies.IsZero())

	// A fresh run starts from zero.
	acc.Reset()
	var next SyncStats
	acc.MergeInto(&next.Anomalies)
	assert.True(t, next.Anomalies.IsZero())
	assert.Zero(t, next.Anomalies.UnknownSchemaSessionsTotal)
	assert.Nil(t, next.Anomalies.UnknownSchemaSessionsByAgent)
}

// TestAnomalyAccumulator_RecordGenMetadataWithoutUsageSession verifies
// whole-session accumulation per agent (no per-source dedup) and that a
// reset clears it.
func TestAnomalyAccumulator_RecordGenMetadataWithoutUsageSession(t *testing.T) {
	t.Parallel()
	var acc sessionwrite.AnomalyAccumulator
	acc.Reset()

	acc.RecordGenMetadataWithoutUsageSession("antigravity")
	acc.RecordGenMetadataWithoutUsageSession("antigravity")
	acc.RecordGenMetadataWithoutUsageSession("antigravity-cli")

	var stats SyncStats
	acc.MergeInto(&stats.Anomalies)
	assert.Equal(t, 3, stats.Anomalies.GenMetadataWithoutUsageTotal)
	assert.Equal(t, map[string]int{"antigravity": 2, "antigravity-cli": 1},
		stats.Anomalies.GenMetadataWithoutUsageByAgent)
	assert.False(t, stats.Anomalies.IsZero())

	// A fresh run starts from zero.
	acc.Reset()
	var next SyncStats
	acc.MergeInto(&next.Anomalies)
	assert.True(t, next.Anomalies.IsZero())
	assert.Zero(t, next.Anomalies.GenMetadataWithoutUsageTotal)
	assert.Nil(t, next.Anomalies.GenMetadataWithoutUsageByAgent)
}

func TestAnomalyAccumulator_Aggregate(t *testing.T) {
	t.Parallel()
	var acc sessionwrite.AnomalyAccumulator
	acc.Reset()

	// Two sessions of one agent, one of another, plus sanitize fixes
	// from messages and usage events across the run.
	acc.RecordMalformedLines("claude", "a.jsonl", 4)
	acc.RecordMalformedLines("codex", "b.jsonl", 1)
	acc.RecordMalformedLines("claude", "c.jsonl", 2)
	acc.RecordMalformedLines("gemini", "d.jsonl", 0) // ignored

	acc.RecordSanitize(sessionwrite.ValidationStats{ControlCharsStripped: 3, RoleCoerced: 1})
	acc.RecordSanitize(sessionwrite.ValidationStats{ModelClamped: 2, TokensClamped: 5})
	acc.RecordSanitize(sessionwrite.ValidationStats{}) // no-op

	var stats SyncStats
	acc.MergeInto(&stats.Anomalies)

	assert.Equal(t, 7, stats.Anomalies.MalformedLinesTotal)
	assert.Equal(t, map[string]int{"claude": 6, "codex": 1},
		stats.Anomalies.MalformedLinesByAgent)
	assert.Equal(t, sessionwrite.SanitizeStats{
		ControlCharsStripped: 3,
		ModelClamped:         2,
		TokensClamped:        5,
		RoleCoerced:          1,
	}, stats.Anomalies.Sanitize)
	assert.Equal(t, 11, stats.Anomalies.Sanitize.Total())
	assert.False(t, stats.Anomalies.IsZero())
}

// TestAnomalyAccumulator_DedupesMalformedLinesPerSourceFile verifies a source
// file that forks into several sessions counts its malformed lines once, while
// distinct files and empty-path (DB-backed) sessions still accumulate.
func TestAnomalyAccumulator_DedupesMalformedLinesPerSourceFile(t *testing.T) {
	t.Parallel()
	var acc sessionwrite.AnomalyAccumulator
	acc.Reset()

	// Three forked sessions of one Claude file all carry the same count.
	acc.RecordMalformedLines("claude", "fork.jsonl", 2)
	acc.RecordMalformedLines("claude", "fork.jsonl", 2)
	acc.RecordMalformedLines("claude", "fork.jsonl", 2)
	// A different source file counts independently.
	acc.RecordMalformedLines("claude", "other.jsonl", 5)
	// Empty path (DB-backed agent) is not deduped.
	acc.RecordMalformedLines("warp", "", 1)
	acc.RecordMalformedLines("warp", "", 1)

	var stats SyncStats
	acc.MergeInto(&stats.Anomalies)
	assert.Equal(t, 2+5, stats.Anomalies.MalformedLinesByAgent["claude"],
		"forked file counted once; distinct file added")
	assert.Equal(t, 2, stats.Anomalies.MalformedLinesByAgent["warp"],
		"empty-path sessions are not deduped")
	assert.Equal(t, 9, stats.Anomalies.MalformedLinesTotal)
}

func TestAnomalyAccumulator_ResetClears(t *testing.T) {
	t.Parallel()
	var acc sessionwrite.AnomalyAccumulator
	acc.RecordMalformedLines("claude", "x.jsonl", 9)
	acc.RecordSanitize(sessionwrite.ValidationStats{TimestampsBlanked: 1})
	acc.Reset()

	var stats SyncStats
	acc.MergeInto(&stats.Anomalies)
	assert.True(t, stats.Anomalies.IsZero())
	assert.Zero(t, stats.Anomalies.MalformedLinesTotal)
	assert.Nil(t, stats.Anomalies.MalformedLinesByAgent)
}

func TestAnomalyAccumulator_DedupesUnsupportedSource(t *testing.T) {
	t.Parallel()
	var acc sessionwrite.AnomalyAccumulator
	acc.RecordUnsupportedSourceLayout("trae", "state.vscdb")
	acc.RecordUnsupportedSourceLayout("trae", "state.vscdb")

	var stats SyncStats
	acc.MergeInto(&stats.Anomalies)
	assert.Equal(t, 1, stats.Anomalies.UnsupportedSourceLayoutsTotal)
	assert.Equal(t, 1, stats.Anomalies.UnsupportedSourceLayoutsByAgent["trae"])
}

func TestProgress_Percent(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		p    Progress
		want float64
	}{
		{
			name: "zero total",
			p:    Progress{SessionsTotal: 0, SessionsDone: 0},
			want: 0,
		},
		{
			name: "half done",
			p:    Progress{SessionsTotal: 10, SessionsDone: 5},
			want: 50,
		},
		{
			name: "all done",
			p:    Progress{SessionsTotal: 4, SessionsDone: 4},
			want: 100,
		},
		{
			name: "one third",
			p:    Progress{SessionsTotal: 3, SessionsDone: 1},
			want: 33.333333,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := tt.p.Percent()
			assert.InDelta(t, tt.want, got, 1e-4)
		})
	}
}

// TestSyncStatsJSONOmitsZeroAnomalies verifies the anomaly JSON fields use
// omitzero semantics: a clean run emits no "anomalies" object at all, and a
// run with only malformed-line counts omits the empty nested "sanitize"
// object. Plain omitempty cannot do this for struct-valued fields.
func TestSyncStatsJSONOmitsZeroAnomalies(t *testing.T) {
	t.Parallel()
	clean, err := json.Marshal(SyncStats{Synced: 3})
	require.NoError(t, err)
	assert.NotContains(t, string(clean), "anomalies",
		"a clean run must not emit an empty anomalies object")

	malformedOnly, err := json.Marshal(SyncStats{
		Anomalies: sessionwrite.AnomalyStats{
			MalformedLinesByAgent: map[string]int{"claude": 2},
			MalformedLinesTotal:   2,
		},
	})
	require.NoError(t, err)
	got := string(malformedOnly)
	assert.Contains(t, got, "malformed_lines_total",
		"malformed counts must still serialize")
	assert.NotContains(t, got, "sanitize",
		"malformed-only run must not emit an empty sanitize object")
}

func TestSyncStatsCwdUpdatedSurvivesWorkerJSONRoundTrip(t *testing.T) {
	t.Parallel()
	stats := SyncStats{}
	stats.RecordCwdUpdated(2)
	require.True(t, stats.hasSessionChanges())
	require.True(t, stats.shouldEmitSync())

	payload, err := json.Marshal(stats)
	require.NoError(t, err)
	var restored SyncStats
	require.NoError(t, json.Unmarshal(payload, &restored))

	assert.Equal(t, 2, restored.CwdUpdated,
		"worker-process passes marshal SyncStats; cwd-only updates must survive")
	assert.True(t, restored.hasSessionChanges())
	assert.True(t, restored.shouldEmitSync())
}

func TestMergeSyncStatsCarriesMetadataChanges(t *testing.T) {
	t.Parallel()
	for name, merge := range map[string]func(*SyncStats, SyncStats){
		"reconciliation": mergeReconciliationSyncStats,
		"rebuild":        mergeSyncStats,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dst := SyncStats{CwdUpdated: 1, LinksUpdated: 2}
			merge(&dst, SyncStats{CwdUpdated: 3, LinksUpdated: 4})
			assert.Equal(t, 4, dst.CwdUpdated)
			assert.Equal(t, 6, dst.LinksUpdated)
			assert.True(t, dst.hasSessionChanges(),
				"metadata-only changes must still notify session consumers")
		})
	}
}
