package db

import (
	"encoding/json"
	"encoding/json/jsontext"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
)

func TestReportingTouchEvidencePrivacyAndVersion(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.ConfigureArtifactLocalMachine(ctx, testLocalInstallation))
	require.NoError(t, d.UpsertModelPricing([]ModelPricing{{ModelPattern: "model-a", OutputPerMTok: money.MustParseDollars("1")}}))
	insertSession(t, d, "s", "notes", func(s *Session) {
		s.Agent = "codex"
		s.Machine = "local"
		s.StartedAt = new("2026-07-28T12:00:00Z")
		s.EndedAt = new("2026-07-28T12:01:00Z")
	})
	msgs := []Message{
		{SessionID: "s", Ordinal: 0, Role: "user", Timestamp: "2026-07-28T12:00:00Z"},
		{SessionID: "s", Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:01:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`), ToolCalls: []ToolCall{{ToolUseID: "call", ToolName: "Read", InputJSON: `{"path":"file"}`, RepositoryTouches: repositoryTouchRefs(t, d, *&export.ProjectIdentityObservation{Project: "private-folder", Machine: "local", RootPath: "/workspace/private-folder"})}}},
	}
	require.NoError(t, d.ReplaceSessionMessages(ctx, "s", msgs))
	opts := ReportingExportOptions{Date: time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC), Now: time.Date(2026, 7, 29, 0, 0, 0, 0, time.UTC), SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true}
	day, err := d.ExportReportingDay(ctx, opts)
	require.NoError(t, err)
	encoded, err := json.Marshal(day)
	require.NoError(t, err)
	assert.NotContains(t, string(encoded), "private-folder")
	assert.Contains(t, string(encoded), "Local repository")
	_, err = d.getWriter().ExecContext(ctx, `UPDATE tool_calls SET repository_touches=json_set(repository_touches,'$.version',2)`)
	require.NoError(t, err)
	_, err = d.ExportReportingDay(ctx, opts)
	require.ErrorContains(t, err, "unsupported repository touches version 2")
	_, err = d.getWriter().ExecContext(ctx, `UPDATE tool_calls SET input_json='{"path":"different"}'`)
	require.NoError(t, err)
	_, err = d.ExportReportingDay(ctx, opts)
	require.ErrorContains(t, err, "unsupported repository touches version 2")
	_, err = d.LoadArtifactExportData(ctx, "s", smallArtifactExportLoadLimits())
	require.ErrorContains(t, err, "unsupported repository touches version 2")
	err = d.ReplaceSessionMessages(ctx, "s", msgs)
	require.ErrorContains(t, err, "unsupported repository touches version 2")
}

func TestReportingEscapedRemoteSurvivesReparse(t *testing.T) {
	for _, tc := range []struct{ raw, normalized string }{
		{"https://example.com/team/repo%23one.git", "example.com/team/repo#one"},
		{"https://example.com/team/repo%3Fone.git", "example.com/team/repo?one"},
		{"ssh://git@example.com:443/team/repo%25one.git", "example.com:443/team/repo%one"},
		{"https://example.com/team/repo.git.git", "example.com/team/repo.git"},
	} {
		t.Run(tc.normalized, func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			require.NoError(t, d.ConfigureArtifactLocalMachine(ctx, testLocalInstallation))
			insertSession(t, d, "s", "notes", func(s *Session) {
				s.Agent, s.Machine = "codex", "local"
				s.StartedAt, s.EndedAt = new("2026-07-28T12:00:00Z"), new("2026-07-28T12:01:00Z")
			})
			obs := export.ProjectIdentityObservation{Project: "app", Machine: "local", RootPath: "/workspace/app", GitRemote: tc.raw}
			refs := repositoryTouchRefs(t, d, obs)
			require.Equal(t, tc.normalized, refs[0].Identity.NormalizedRemote)
			msgs := []Message{
				{SessionID: "s", Ordinal: 0, Role: "user", Timestamp: "2026-07-28T12:00:00Z"},
				{SessionID: "s", Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:01:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`), ToolCalls: []ToolCall{{ToolUseID: "call", ToolName: "Read", FilePath: "file", RepositoryTouches: refs}}},
			}
			require.NoError(t, d.ReplaceSessionMessages(ctx, "s", msgs))
			opts := ReportingExportOptions{Date: time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC), Now: time.Date(2026, 7, 29, 0, 0, 0, 0, time.UTC), SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true}
			for range 2 {
				day, err := d.ExportReportingDay(ctx, opts)
				require.NoError(t, err)
				require.Len(t, day.Hours[12].Usage.ByProject, 1)
				row := day.Hours[12].Usage.ByProject[0]
				assert.Equal(t, "app", row.Project)
				assert.Equal(t, tc.normalized, day.Hours[12].Joint.Projects[row.ProjectKey].Identity.NormalizedRemote)
				msgs[1].ToolCalls[0].RepositoryTouches = nil
				require.NoError(t, d.ReplaceSessionMessages(ctx, "s", msgs))
			}
		})
	}
}

func TestReportingDistinctAmbiguousTouches(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.ConfigureArtifactLocalMachine(ctx, testLocalInstallation))
	insertSession(t, d, "s", "notes", func(s *Session) {
		s.Agent, s.Machine = "codex", "local"
		s.StartedAt, s.EndedAt = new("2026-07-28T12:00:00Z"), new("2026-07-28T12:01:00Z")
	})
	first := &export.ProjectIdentityObservation{Project: "private-one", Machine: "local", RootPath: "/workspace/private-one", RemoteResolution: export.ProjectResolutionAmbiguous}
	second := &export.ProjectIdentityObservation{Project: "private-two", Machine: "local", RootPath: "/workspace/private-two", RemoteResolution: export.ProjectResolutionAmbiguous}
	require.NoError(t, d.ReplaceSessionMessages(ctx, "s", []Message{
		{SessionID: "s", Ordinal: 0, Role: "user", Timestamp: "2026-07-28T12:00:00Z"},
		{SessionID: "s", Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:01:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`), ToolCalls: []ToolCall{{ToolUseID: "a", ToolName: "Read", RepositoryTouches: repositoryTouchRefs(t, d, *first)}, {ToolUseID: "b", ToolName: "Read", RepositoryTouches: repositoryTouchRefs(t, d, *second)}}},
	}))
	opts := ReportingExportOptions{Date: time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC), Now: time.Date(2026, 7, 29, 0, 0, 0, 0, time.UTC), SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true}
	day, err := d.ExportReportingDay(ctx, opts)
	require.NoError(t, err)
	var keys []string
	for key, entry := range day.Hours[12].Joint.Projects {
		if entry.Resolution == export.ProjectResolutionAmbiguous {
			assert.Equal(t, "Local repository", entry.DisplayLabel)
			assert.Nil(t, entry.Identity)
			keys = append(keys, key)
		}
	}
	require.Len(t, keys, 2)
	encoded, err := json.Marshal(day)
	require.NoError(t, err)
	assert.NotContains(t, string(encoded), "private-one")
	assert.NotContains(t, string(encoded), "private-two")
	for _, row := range day.Hours[12].Usage.ByProject {
		assert.Contains(t, keys, row.ProjectKey)
		assert.Equal(t, int64(10), row.OutputTokens)
		opts.ProjectKeys = []string{row.ProjectKey}
	}
	require.Len(t, opts.ProjectKeys, 1)
	scoped, err := d.ExportReportingDay(ctx, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(10), scoped.Hours[12].Usage.Totals.OutputTokens)
}

func TestReportingLocalSessionAndTouchShareAnonymousProject(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.ConfigureArtifactLocalMachine(ctx, testLocalInstallation))
	insertSession(t, d, "s", "private-folder", func(s *Session) {
		s.Agent = "codex"
		s.Machine = "local"
		s.Cwd = "/workspace/private-folder"
		s.StartedAt = new("2026-07-28T12:00:00Z")
		s.EndedAt = new("2026-07-28T12:01:00Z")
	})
	obs := export.ProjectIdentityObservation{SessionID: "s", Project: "private-folder", Machine: "local", RootPath: "/workspace/private-folder"}
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, obs))
	require.NoError(t, d.ReplaceSessionMessages(ctx, "s", []Message{
		{SessionID: "s", Ordinal: 0, Role: "user", Timestamp: "2026-07-28T12:00:00Z"},
		{SessionID: "s", Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:01:00Z", ToolCalls: []ToolCall{{ToolUseID: "call", ToolName: "Read", InputJSON: `{"path":"file"}`, RepositoryTouches: repositoryTouchRefs(t, d, obs)}}},
	}))
	day, err := d.ExportReportingDay(ctx, ReportingExportOptions{Date: time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC), Now: time.Date(2026, 7, 29, 0, 0, 0, 0, time.UTC), SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true})
	require.NoError(t, err)
	encoded, err := json.Marshal(day)
	require.NoError(t, err)
	assert.NotContains(t, string(encoded), "private-folder")
	assert.Len(t, day.Hours[12].Joint.Projects, 1)
}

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
			obsA := &export.ProjectIdentityObservation{Project: "app", Machine: "local", RootPath: "/workspace/app", GitRemote: "https://example.com/app.git"}
			obsB := &export.ProjectIdentityObservation{Project: "lib", Machine: "local", RootPath: "/workspace/lib", GitRemote: "https://example.com/lib.git"}
			messages := []Message{
				{SessionID: "s", Ordinal: 0, Role: "user", Timestamp: "2026-07-28T12:00:00Z"},
				{SessionID: "s", Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:01:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`), ToolCalls: []ToolCall{{ToolUseID: "a", ToolName: "read", InputJSON: `{"path":"a"}`, RepositoryTouches: repositoryTouchRefs(t, d, *obsA)}, {ToolUseID: "b", ToolName: "read", InputJSON: `{"path":"b"}`, RepositoryTouches: repositoryTouchRefs(t, d, *obsB)}}},
				{SessionID: "s", Ordinal: 2, Role: "user", Timestamp: "2026-07-28T12:02:00Z"},
				{SessionID: "s", Ordinal: 3, Role: "assistant", Timestamp: "2026-07-28T12:03:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":20}`)},
			}
			require.NoError(t, d.ReplaceSessionMessages(t.Context(), "s", messages))
			day, err := d.ExportReportingDay(t.Context(), ReportingExportOptions{Date: time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC), Now: time.Date(2026, 7, 29, 0, 0, 0, 0, time.UTC), SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true})
			require.NoError(t, err)
			hour := day.Hours[12]
			assert.Equal(t, int64(30), hour.Usage.Totals.OutputTokens)
			seven, err := d.ExportReportingDay(t.Context(), ReportingExportOptions{Date: time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC), Now: time.Date(2026, 7, 29, 0, 0, 0, 0, time.UTC), SchemaVersion: export.ReportingCursorSchemaVersion, ByMachine: true})
			require.NoError(t, err)
			assert.Equal(t, seven.Hours[12].Activity.Totals, hour.Activity.Totals)
			assert.Equal(t, seven.Hours[12].Activity.Peak, hour.Activity.Peak)
			assert.Equal(t, seven.Hours[12].Usage.Totals, hour.Usage.Totals)
			cellTokens, cellMinutes := map[string]int64{}, map[string]float64{}
			for _, cell := range hour.Joint.Cells {
				cellTokens[cell.ProjectKey] += cell.Usage.OutputTokens
				cellMinutes[cell.ProjectKey] += cell.AgentMinutes
			}
			for _, row := range hour.Usage.ByProject {
				assert.Equal(t, row.OutputTokens, cellTokens[row.ProjectKey], row.Project)
			}
			for _, row := range hour.Activity.ByProject {
				assert.InDelta(t, row.AgentMinutes, cellMinutes[row.ProjectKey], 1e-9, row.Project)
			}
			var app, lib, notes bool
			for _, row := range hour.Usage.ByProject {
				if row.Project == "lib" {
					lib = true
					assert.Equal(t, int64(10), row.OutputTokens)
				}
				if row.Project == "Local repository" {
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
				if row.Project == "Local repository" {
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
			_, err = d.getWriter().ExecContext(t.Context(), `UPDATE tool_calls SET repository_touches=NULL`)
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

func TestScopedReplyFirstSeenCountsRealSessionsOnce(t *testing.T) {
	start := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
	sessions := map[string]activity.SessionMeta{"a": {SessionID: "a"}, "b": {SessionID: "b", IsAutomated: true}}
	virtual := map[string]activity.SessionMeta{"a\x00app": {Project: "app"}, "a\x00lib": {Project: "lib"}, "b\x00lib": {Project: "lib"}}
	candidates := []activity.IntervalCandidate{
		{SessionID: "a\x00app", Start: start.Add(time.Hour)},
		{SessionID: "a\x00lib", Start: start.Add(2 * time.Hour)},
		{SessionID: "b\x00lib", Start: start.Add(2 * time.Hour)},
	}
	counts := scopedReplyFirstSeen(start, start.Add(24*time.Hour), sessions, virtual, candidates, nil, map[string]string{"app": "app", "lib": "lib"})
	assert.Equal(t, 1, counts[1].sessions)
	assert.Equal(t, 1, counts[2].sessions)
	assert.Equal(t, 1, counts[2].automatedSessions)
	assert.Equal(t, 1, counts[1].projects)
	assert.Equal(t, 1, counts[2].projects)
}

func TestReportingScopedRepliesCountSessionsAcrossHours(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.ConfigureArtifactLocalMachine(ctx, testLocalInstallation))
	obs := &export.ProjectIdentityObservation{Project: "app", Machine: "local", RootPath: "/workspace/app", GitRemote: "https://example.com/app.git"}
	for _, id := range []string{"a", "b"} {
		insertSession(t, d, id, "notes", func(s *Session) {
			s.Agent = "codex"
			s.Machine = "local"
			s.StartedAt = new("2026-07-28T12:00:00Z")
			s.EndedAt = new("2026-07-28T13:01:00Z")
		})
		var msgs []Message
		if id == "a" {
			msgs = append(msgs, Message{SessionID: id, Ordinal: 0, Role: "user", Timestamp: "2026-07-28T12:00:00Z"}, Message{SessionID: id, Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:01:00Z", ToolCalls: []ToolCall{{ToolUseID: "a", ToolName: "Read", RepositoryTouches: repositoryTouchRefs(t, d, *obs)}}})
		}
		msgs = append(msgs, Message{SessionID: id, Ordinal: 2, Role: "user", Timestamp: "2026-07-28T13:00:00Z"}, Message{SessionID: id, Ordinal: 3, Role: "assistant", Timestamp: "2026-07-28T13:01:00Z", ToolCalls: []ToolCall{{ToolUseID: id + "b", ToolName: "Read", RepositoryTouches: repositoryTouchRefs(t, d, *obs)}}})
		require.NoError(t, d.ReplaceSessionMessages(ctx, id, msgs))
	}
	opts := ReportingExportOptions{Date: time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC), Now: time.Date(2026, 7, 29, 0, 0, 0, 0, time.UTC), SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true}
	day, err := d.ExportReportingDay(ctx, opts)
	require.NoError(t, err)
	for key, entry := range day.Hours[12].Joint.Projects {
		if entry.DisplayLabel == "app" {
			opts.ProjectKeys = []string{key}
		}
	}
	require.Len(t, opts.ProjectKeys, 1)
	scoped, err := d.ExportReportingDay(ctx, opts)
	require.NoError(t, err)
	assert.Equal(t, 1, scoped.Hours[12].Activity.Totals.NewSessions)
	assert.Equal(t, 1, scoped.Hours[13].Activity.Totals.NewSessions)
}

// repositoryTouchRefs resolves observations as sync does for this archive.
func repositoryTouchRefs(t *testing.T, d *DB, observations ...export.ProjectIdentityObservation) []export.ProjectReference {
	t.Helper()
	scope, err := d.RepositoryTouchScope(t.Context())
	require.NoError(t, err)
	refs := make([]export.ProjectReference, 0, len(observations))
	for _, obs := range observations {
		ref, ok := export.RepositoryTouchReference(obs, scope)
		require.True(t, ok)
		refs = append(refs, ref)
	}
	return refs
}
