package db

import (
	"encoding/json/jsontext"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
)

func TestReportingReplyRepositoryAttribution(t *testing.T) {
	for _, agent := range []string{"claude", "codex"} {
		t.Run(agent, func(t *testing.T) {
			d := testDB(t)
			require.NoError(t, d.ConfigureArtifactLocalMachine(t.Context(), testLocalInstallation))
			require.NoError(t, d.UpsertModelPricing([]ModelPricing{{ModelPattern: "model-a", OutputPerMTok: money.MustParseDollars("1")}}))
			insertSession(t, d, "s", "notes", func(s *Session) {
				s.Agent = agent
				s.Machine = "local"
				s.StartedAt = new("2026-07-28T12:00:00Z")
				s.EndedAt = new("2026-07-28T12:03:00Z")
			})
			obsA := &export.ProjectIdentityObservation{Project: "app", Machine: "local", RootPath: "/workspace/app"}
			obsB := &export.ProjectIdentityObservation{Project: "lib", Machine: "local", RootPath: "/workspace/lib"}
			messages := []Message{
				{SessionID: "s", Ordinal: 0, Role: "user", Timestamp: "2026-07-28T12:00:00Z"},
				{SessionID: "s", Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:01:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`), ToolCalls: []ToolCall{{ToolUseID: "a", ToolName: "read", InputJSON: `{"path":"a"}`, RepositoryTouch: obsA}, {ToolUseID: "b", ToolName: "read", InputJSON: `{"path":"b"}`, RepositoryTouch: obsB}}},
				{SessionID: "s", Ordinal: 2, Role: "user", Timestamp: "2026-07-28T12:02:00Z"},
				{SessionID: "s", Ordinal: 3, Role: "assistant", Timestamp: "2026-07-28T12:03:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":20}`)},
			}
			require.NoError(t, d.ReplaceSessionMessages(t.Context(), "s", messages))
			day, err := d.ExportReportingDay(t.Context(), ReportingExportOptions{Date: time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC), Now: time.Date(2026, 7, 29, 0, 0, 0, 0, time.UTC), SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true})
			require.NoError(t, err)
			hour := day.Hours[12]
			assert.Equal(t, int64(30), hour.Usage.Totals.OutputTokens)
			var app, lib, notes bool
			for _, row := range hour.Usage.ByProject {
				if row.Project == "lib" {
					lib = true
					assert.Equal(t, int64(10), row.OutputTokens)
				}
				if row.Project == "notes" {
					notes = true
					assert.Equal(t, int64(20), row.OutputTokens)
				}
			}
			for _, entry := range hour.Joint.Projects {
				if entry.DisplayLabel == "app" {
					app = true
				}
			}
			assert.True(t, app)
			assert.True(t, lib)
			assert.True(t, notes)
			var libKey, appKey string
			for key, entry := range hour.Joint.Projects {
				if entry.DisplayLabel == "lib" {
					libKey = key
				}
				if entry.DisplayLabel == "app" {
					appKey = key
				}
			}
			require.NotEmpty(t, libKey)
			require.NotEmpty(t, appKey)
			for _, row := range hour.Activity.ByProject {
				if row.Project == "lib" {
					assert.InDelta(t, 2, row.AgentMinutes, 1e-9)
				}
				if row.Project == "notes" {
					assert.InDelta(t, 1, row.AgentMinutes, 1e-9)
				}
			}
			opts := ReportingExportOptions{Date: time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC), Now: time.Date(2026, 7, 29, 0, 0, 0, 0, time.UTC), SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true, ProjectKeys: []string{libKey}}
			scoped, err := d.ExportReportingDay(t.Context(), opts)
			require.NoError(t, err)
			assert.Equal(t, int64(10), scoped.Hours[12].Usage.Totals.OutputTokens)
			assert.InDelta(t, 2, scoped.Hours[12].Activity.Totals.AgentMinutes, 1e-9)
			assert.Equal(t, 1, scoped.Hours[12].Activity.Totals.NewSessions)
			opts.ProjectKeys = []string{appKey}
			catalogOnly, err := d.ExportReportingDay(t.Context(), opts)
			require.NoError(t, err)
			assert.Zero(t, catalogOnly.Hours[12].Usage.Totals.OutputTokens)
			assert.Empty(t, catalogOnly.Hours[12].Joint.Cells)
			assert.Contains(t, catalogOnly.Hours[12].Joint.Projects, appKey)
			opts.ProjectKeys = nil
			before := map[int]string{}
			for _, version := range []int{3, 5, 6, 7} {
				opts.SchemaVersion, opts.ByMachine = version, version != 3
				day, err := d.ExportReportingDay(t.Context(), opts)
				require.NoError(t, err)
				before[version] = day.Digest
			}
			_, err = d.getWriter().ExecContext(t.Context(), `DELETE FROM session_repository_touches`)
			require.NoError(t, err)
			for _, version := range []int{3, 5, 6, 7} {
				opts.SchemaVersion, opts.ByMachine = version, version != 3
				day, err := d.ExportReportingDay(t.Context(), opts)
				require.NoError(t, err)
				assert.Equal(t, before[version], day.Digest)
			}
		})
	}
}

func TestReplyAttributionTrimsOverlapBeforeProjectScope(t *testing.T) {
	start := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	query := activity.Query{RangeStart: start, RangeEnd: start.Add(time.Hour), EffectiveEnd: start.Add(time.Hour), GapCapSeconds: 300}
	sessions := map[string]activity.SessionMeta{"s": {SessionID: "s", Project: "notes", Agent: "codex"}}
	replies := reportingReplies{"s": {{start: 0, end: 2, touches: []reportingTouch{{project: "app"}}}, {start: 2, end: 4, touches: []reportingTouch{{project: "lib"}}}}}
	candidates := []activity.IntervalCandidate{
		{SessionID: "s", StartOrdinal: 0, Start: start, End: start.Add(2 * time.Minute)},
		{SessionID: "s", StartOrdinal: 2, Start: start.Add(time.Minute), End: start.Add(3 * time.Minute)},
	}
	_, intervals, _, _ := virtualReportingContributions(query, sessions, candidates, nil, replies, map[string]bool{"lib": true})
	require.Len(t, intervals, 1)
	assert.Equal(t, start.Add(2*time.Minute), intervals[0].Start)
	assert.Equal(t, start.Add(3*time.Minute), intervals[0].End)
}
