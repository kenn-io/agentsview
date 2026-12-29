package analyticsdb

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestToolEffectivenessFilteredRatesAndEvidence(t *testing.T) {
	d := testDB(t)
	coretest.SeedToolRateFixture(t, d.DB)
	for _, tc := range []struct {
		name                                                                         string
		filter                                                                       db.AnalyticsFilter
		calls, analyzed, known, empty, repeated, recovered, abandoned, open, unknown int
	}{
		{"all", db.AnalyticsFilter{From: "2025-06-01", To: "2025-06-02", Timezone: "UTC"}, 7, 6, 5, 5, 2, 1, 1, 1, 1},
		{"second_day", db.AnalyticsFilter{From: "2025-06-02", To: "2025-06-02", Timezone: "UTC"}, 6, 5, 4, 4, 2, 0, 1, 1, 1},
		{"first_model", db.AnalyticsFilter{From: "2025-06-01", To: "2025-06-02", Timezone: "UTC", Model: "model-a"}, 1, 1, 1, 1, 0, 1, 0, 0, 0},
		{"second_model", db.AnalyticsFilter{From: "2025-06-01", To: "2025-06-02", Timezone: "UTC", Model: "model-b"}, 6, 5, 4, 4, 2, 0, 1, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response, err := d.GetAnalyticsTools(t.Context(), tc.filter)
			require.NoError(t, err)
			var tool ToolUsageAnalysis
			for _, row := range response.ByTool {
				if row.ToolName == "Grep" {
					tool = row
				}
			}
			assert.Equal(t, tc.calls, tool.CallCount)
			assert.Equal(t, tc.calls-tc.analyzed, tool.MissingCalls)
			assert.Equal(t, ToolEffectivenessCounts{AnalyzedCalls: tc.analyzed, KnownOutcomeCalls: tc.known, EmptyCalls: tc.empty, RepeatedCalls: tc.repeated, RecoveredSequences: tc.recovered, AbandonedSequences: tc.abandoned, OpenSequences: tc.open, UnknownSequences: tc.unknown}, tool.ToolEffectivenessCounts)
			require.NotNil(t, tool.EmptyRate)
			assert.InDelta(t, float64(tc.empty)/float64(tc.known), *tool.EmptyRate, 0)
			require.NotNil(t, tool.RepeatRate)
			assert.InDelta(t, float64(tc.repeated)/float64(tc.analyzed), *tool.RepeatRate, 0)
			require.NotNil(t, tool.RecoveryRate)
			assert.InDelta(t, float64(tc.recovered)/float64(tc.recovered+tc.abandoned), *tool.RecoveryRate, 0)
		})
	}
	f := db.AnalyticsFilter{From: "2025-06-01", To: "2025-06-02", Timezone: "UTC", ToolName: "Grep", ToolCategory: "Grep"}
	first, err := d.GetAnalyticsSignalSessions(t.Context(), f, "tool_empty_rate", 1)
	require.NoError(t, err)
	assert.Equal(t, new(4), first.Total)
	require.Len(t, first.Sessions, 1)
	require.NotNil(t, first.NextOffset)
	f.EvidenceOffset = *first.NextOffset
	second, err := d.GetAnalyticsSignalSessions(t.Context(), f, "tool_empty_rate", 1)
	require.NoError(t, err)
	require.Len(t, second.Sessions, 1)
	assert.NotEqual(t, first.Sessions[0].SessionID, second.Sessions[0].SessionID)
	require.NotNil(t, second.NextOffset)
	f.EvidenceOffset = 0
	f.Model = "model-b"
	evidence, err := d.GetAnalyticsSignalSessions(t.Context(), f, "tool_empty_rate", 20)
	require.NoError(t, err)
	require.Len(t, evidence.Sessions, 4)
	f.Model = ""
	evidence, err = d.GetAnalyticsSignalSessions(t.Context(), f, "tool_recovery_rate", 20)
	require.NoError(t, err)
	require.Len(t, evidence.Sessions, 1)
	assert.Equal(t, "recovered", evidence.Sessions[0].SessionID)
	assert.Equal(t, 1, evidence.Sessions[0].SignalTotal)
	f.ToolName = "Read"
	f.ToolCategory = "Read"
	evidence, err = d.GetAnalyticsSignalSessions(t.Context(), f, "tool_recovery_rate", 20)
	require.NoError(t, err)
	assert.Empty(t, evidence.Sessions)
}

func TestToolEffectivenessEvidenceDayAndHour(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "evidence-day", "project-a", func(s *db.Session) { s.StartedAt = new("2025-06-01T23:59:00Z") })
	for i, ts := range []string{"2025-06-01T23:59:00Z", "2025-06-02T00:01:00Z", "2025-06-02T00:30:00Z", "2025-06-02T01:30:00Z"} {
		m := coretest.AsstMsgAt("evidence-day", i+2, "read", ts)
		m.ToolCalls = []db.ToolCall{{SessionID: "evidence-day", ToolName: "Read", Category: "Read"}}
		coretest.InsertMessages(t, d.DB, m)
	}
	coretest.UpdateSignals(t, d.DB, "evidence-day", db.SessionSignalUpdate{
		QualitySignals: db.QualitySignals{Version: db.CurrentQualitySignalVersion},
		ToolObservations: []db.ToolObservation{
			{MessageOrdinal: 2, Outcome: "empty"},
			{MessageOrdinal: 3, Outcome: "empty"},
			{MessageOrdinal: 4, Outcome: "empty"},
			{MessageOrdinal: 5, Outcome: "empty"},
		},
	})
	f := db.AnalyticsFilter{Timezone: "UTC", ToolName: "Read", ToolCategory: "Read"}
	response, err := d.GetAnalyticsSignalSessions(t.Context(), f, "tool_empty_rate", 10)
	require.NoError(t, err)
	assert.Equal(t, new(1), response.Total)
	require.Len(t, response.Sessions, 1)
	assert.Equal(t, "evidence-day", response.Sessions[0].SessionID)
	assert.Equal(t, 4, response.Sessions[0].SignalTotal)
	assert.Equal(t, "2025-06-02", response.Sessions[0].Date)
	assert.Equal(t, new(2), response.Sessions[0].MessageOrdinal)
	hour := 0
	f.Hour = &hour
	response, err = d.GetAnalyticsSignalSessions(t.Context(), f, "tool_empty_rate", 10)
	require.NoError(t, err)
	require.Len(t, response.Sessions, 1)
	assert.Equal(t, 2, response.Sessions[0].SignalTotal)
	assert.Equal(t, new(3), response.Sessions[0].MessageOrdinal)
}

func TestToolEffectivenessMissingAndUnknownDenominators(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "unknown", "project-a")
	m := coretest.AsstMsgAt("unknown", 0, "tool", "2025-06-02T00:00:00Z")
	m.ToolCalls = []db.ToolCall{{SessionID: "unknown", ToolName: "Grep", Category: "Grep"}}
	coretest.InsertMessages(t, d.DB, m)
	f := db.AnalyticsFilter{From: "2025-06-02", To: "2025-06-02", Timezone: "UTC"}
	response, err := d.GetAnalyticsTools(t.Context(), f)
	require.NoError(t, err)
	require.Len(t, response.ByTool, 1)
	row := response.ByTool[0]
	assert.Equal(t, 1, row.MissingCalls)
	assert.Nil(t, row.EmptyRate)
	assert.Nil(t, row.RepeatRate)
	assert.Nil(t, row.RecoveryRate)
	coretest.UpdateSignals(t, d.DB, "unknown", db.SessionSignalUpdate{ToolObservations: []db.ToolObservation{{Outcome: "unknown", Repeat: "none"}}, QualitySignals: db.QualitySignals{Version: db.CurrentQualitySignalVersion}})
	response, err = d.GetAnalyticsTools(t.Context(), f)
	require.NoError(t, err)
	row = response.ByTool[0]
	assert.Zero(t, row.MissingCalls)
	assert.Nil(t, row.EmptyRate)
	require.NotNil(t, row.RepeatRate)
	assert.Zero(t, *row.RepeatRate)
	assert.Nil(t, row.RecoveryRate)
	// A repeat counts as evidence while its session's signals are current.
	coretest.UpdateSignals(t, d.DB, "unknown", db.SessionSignalUpdate{ToolObservations: []db.ToolObservation{{Outcome: "unknown", Repeat: "identical"}}, QualitySignals: db.QualitySignals{Version: db.CurrentQualitySignalVersion}})
	evidence, err := d.GetAnalyticsSignalSessions(t.Context(), f, "tool_repeat_rate", 10)
	require.NoError(t, err)
	require.Len(t, evidence.Sessions, 1)
	assert.Equal(t, "unknown", evidence.Sessions[0].SessionID)
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE sessions SET quality_signal_version=0 WHERE id='unknown'`)
		return err
	}))
	response, err = d.GetAnalyticsTools(t.Context(), f)
	require.NoError(t, err)
	assert.Equal(t, 1, response.ByTool[0].MissingCalls)
	evidence, err = d.GetAnalyticsSignalSessions(t.Context(), f, "tool_repeat_rate", 10)
	require.NoError(t, err)
	assert.Empty(t, evidence.Sessions)
}

func TestBuildToolMetricEvidenceLinksOnlyStoredMessages(t *testing.T) {
	counts := ToolEffectivenessCounts{EmptyCalls: 1}
	for _, tc := range []struct {
		name    string
		rows    []ToolAnalyticsRow
		ordinal *int
		total   int
	}{
		{"missing message does not win", []ToolAnalyticsRow{
			{ToolEffectivenessCounts: counts, SessionID: "s", ToolName: "Grep"},
			{ToolEffectivenessCounts: counts, SessionID: "s", ToolName: "Grep", Ordinal: new(2)},
		}, new(2), 2},
		{"earliest stored message wins", []ToolAnalyticsRow{
			{ToolEffectivenessCounts: counts, SessionID: "s", ToolName: "Grep", Ordinal: new(5)},
			{ToolEffectivenessCounts: counts, SessionID: "s", ToolName: "Grep", Ordinal: new(3)},
		}, new(3), 2},
		{"no stored message has no link", []ToolAnalyticsRow{
			{ToolEffectivenessCounts: counts, SessionID: "s", ToolName: "Grep"},
		}, nil, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := BuildToolMetricEvidence(tc.rows, "tool_empty_rate", "Grep", 0, 10)
			require.Len(t, got.Sessions, 1)
			assert.Equal(t, tc.ordinal, got.Sessions[0].MessageOrdinal)
			assert.Equal(t, tc.total, got.Sessions[0].SignalTotal)
		})
	}
}
