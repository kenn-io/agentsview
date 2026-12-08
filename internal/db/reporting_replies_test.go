package db

import (
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
)

func ambiguousTouchReportingFixture(t *testing.T) (*DB, ReportingExportOptions) {
	t.Helper()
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
	return d, opts
}

func TestReportingDistinctAmbiguousTouches(t *testing.T) {
	d, opts := ambiguousTouchReportingFixture(t)
	ctx := t.Context()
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
	require.Len(t, day.Hours[12].Usage.ByProject, 1)
	row := day.Hours[12].Usage.ByProject[0]
	assert.Contains(t, keys, row.ProjectKey)
	assert.Equal(t, int64(10), row.OutputTokens)
	opts.ProjectKeys = []string{row.ProjectKey}
	scoped, err := d.ExportReportingDay(ctx, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(10), scoped.Hours[12].Usage.Totals.OutputTokens)
}

func TestReportingScopeLoadsOnlyCandidateReplies(t *testing.T) {
	d, opts := ambiguousTouchReportingFixture(t)
	insertSession(t, d, "other", "other", func(s *Session) {
		s.Agent, s.Machine = "codex", "local"
		s.StartedAt, s.EndedAt = new("2026-07-28T12:00:00Z"), new("2026-07-28T12:01:00Z")
	})
	other := export.ProjectIdentityObservation{Project: "other", Machine: "local", RootPath: "/workspace/other", GitRemote: "https://example.com/other.git"}
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "other", []Message{
		{SessionID: "other", Ordinal: 0, Role: "user", Timestamp: "2026-07-28T12:00:00Z"},
		{SessionID: "other", Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:01:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":5}`), ToolCalls: []ToolCall{{ToolName: "Read", RepositoryTouches: repositoryTouchRefs(t, d, other)}}},
	}))
	day, err := d.ExportReportingDay(t.Context(), opts)
	require.NoError(t, err)
	for key, entry := range day.Hours[12].Joint.Projects {
		if entry.Resolution == export.ProjectResolutionAmbiguous {
			opts.ProjectKeys = []string{key}
			break
		}
	}
	require.Len(t, opts.ProjectKeys, 1)
	var stats reportingSourceLoadStats
	opts.afterSourceLoad = func(s reportingSourceLoadStats) { stats = s }
	_, err = d.ExportReportingDay(t.Context(), opts)
	require.NoError(t, err)
	assert.Equal(t, 1, stats.ReplySessions)
}

func TestReportingSessionSharesTouchKey(t *testing.T) {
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
	obs := export.ProjectIdentityObservation{SessionID: "s", Project: "private-folder", Machine: "local", RootPath: "/workspace/private-folder", RepositoryPath: "/workspace/private-folder"}
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, obs))
	require.NoError(t, d.ReplaceSessionMessages(ctx, "s", []Message{
		{SessionID: "s", Ordinal: 0, Role: "user", Timestamp: "2026-07-28T12:00:00Z"},
		{SessionID: "s", Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:01:00Z", ToolCalls: []ToolCall{{ToolUseID: "call", ToolName: "Read", InputJSON: `{"path":"file"}`, RepositoryTouches: repositoryTouchRefs(t, d, obs)}}},
	}))
	day, err := d.ExportReportingDay(ctx, ReportingExportOptions{Date: time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC), Now: time.Date(2026, 7, 29, 0, 0, 0, 0, time.UTC), SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true})
	require.NoError(t, err)
	previous, err := d.ExportReportingDay(ctx, ReportingExportOptions{Date: time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC), Now: time.Date(2026, 7, 29, 0, 0, 0, 0, time.UTC), SchemaVersion: export.ReportingCursorSchemaVersion, ByMachine: true})
	require.NoError(t, err)
	require.Len(t, previous.Hours[12].Joint.Projects, 1)
	for key := range previous.Hours[12].Joint.Projects {
		entry, ok := day.Hours[12].Joint.Projects[key]
		assert.True(t, ok, "schema 8 should retain the schema 7 key")
		assert.Equal(t, "Local repository", entry.DisplayLabel)
		scoped, err := d.ExportReportingDay(ctx, ReportingExportOptions{Date: time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC), Now: time.Date(2026, 7, 29, 0, 0, 0, 0, time.UTC), SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true, ProjectKeys: []string{key}})
		require.NoError(t, err)
		assert.Contains(t, scoped.Hours[12].Joint.Projects, key)
	}
	encoded, err := json.Marshal(day)
	require.NoError(t, err)
	assert.NotContains(t, string(encoded), "private-folder")
	assert.Len(t, day.Hours[12].Joint.Projects, 1)
}

func TestReportingLocalProjectKeysRequireUniqueLocalEvidence(t *testing.T) {
	scope := export.IdentityScope{ArchiveID: "archive-a", ArchiveSalt: "salt-a"}
	first := export.ProjectIdentityObservation{Project: "project-a", Machine: "local", RootPath: "/workspace/a", RepositoryPath: "/workspace/a"}
	second := export.ProjectIdentityObservation{Project: "project-a", Machine: "local", RootPath: "/workspace/b", RepositoryPath: "/workspace/b"}
	otherName := first
	otherName.Project = "project-b"
	imported := first
	imported.SourceArchiveID = "archive-b"
	ambiguous := first
	ambiguous.RemoteResolution = export.ProjectResolutionAmbiguous
	ref := export.ResolveProjectReferenceFromObservation(first, scope)
	require.NotNil(t, ref.Identity)
	for _, tc := range []struct {
		name         string
		observations []export.ProjectIdentityObservation
		want         string
	}{
		{"unique", []export.ProjectIdentityObservation{first, first}, ref.ProjectKey},
		{"same name", []export.ProjectIdentityObservation{first, second}, ""},
		{"same identity", []export.ProjectIdentityObservation{first, otherName}, ""},
		{"imported", []export.ProjectIdentityObservation{imported}, ""},
		{"ambiguous", []export.ProjectIdentityObservation{first, ambiguous}, ""},
		{"unmatched", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, reportingLocalProjectKeys(tc.observations, scope)[ref.Identity.Key])
		})
	}
}

func TestUsageReplyTimeIsAttributedToEachTouchedRepository(t *testing.T) {
	d := testDB(t)
	d.SetArchiveContent(config.ArchiveContentUsage)
	ctx := t.Context()
	require.NoError(t, d.ConfigureArtifactLocalMachine(ctx, testLocalInstallation))
	insertSession(t, d, "s", "notes", func(s *Session) {
		s.Agent, s.Machine = "codex", "local"
		s.StartedAt, s.EndedAt = new("2026-07-28T12:01:00Z"), new("2026-07-28T12:03:00Z")
	})
	app := export.ProjectIdentityObservation{Project: "app", Machine: "local", RootPath: "/workspace/app", GitRemote: "https://example.com/app.git"}
	lib := export.ProjectIdentityObservation{Project: "lib", Machine: "local", RootPath: "/workspace/lib", GitRemote: "https://example.com/lib.git"}
	require.NoError(t, d.ReplaceSessionMessages(ctx, "s", []Message{
		{SessionID: "s", Ordinal: 0, Role: "user", Timestamp: "2026-07-28T12:01:00Z", Content: "first"},
		{SessionID: "s", Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:01:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`), ToolCalls: []ToolCall{{ToolName: "Read", RepositoryTouches: repositoryTouchRefs(t, d, app)}}},
		{SessionID: "s", Ordinal: 2, Role: "user", Timestamp: "2026-07-28T12:02:00Z", Content: "second"},
		{SessionID: "s", Ordinal: 3, Role: "assistant", Timestamp: "2026-07-28T12:03:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":20}`), ToolCalls: []ToolCall{{ToolName: "Read", RepositoryTouches: repositoryTouchRefs(t, d, lib)}}},
	}))
	date := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
	day, err := d.ExportReportingDay(ctx, ReportingExportOptions{Date: date, Now: date.Add(24 * time.Hour), SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true})
	require.NoError(t, err)
	minutes := map[string]float64{}
	for _, row := range day.Hours[12].Activity.ByProject {
		minutes[row.Project] = row.AgentMinutes
	}
	assert.InDelta(t, 1, minutes["app"], 1e-9)
	assert.InDelta(t, 1, minutes["lib"], 1e-9)
}

func TestReportingEarlierSchemasIgnoreTouchEvidence(t *testing.T) {
	d := testDB(t)
	d.SetArchiveContent(config.ArchiveContentUsage)
	ctx := t.Context()
	require.NoError(t, d.ConfigureArtifactLocalMachine(ctx, testLocalInstallation))
	insertSession(t, d, "s", "notes", func(s *Session) {
		s.Agent, s.Machine = "codex", "local"
		s.StartedAt, s.EndedAt = new("2026-07-28T12:01:00Z"), new("2026-07-28T12:03:00Z")
	})
	require.NoError(t, d.ReplaceSessionMessages(ctx, "s", []Message{
		{SessionID: "s", Ordinal: 0, Role: "user", Timestamp: "2026-07-28T12:01:00Z", Content: "first"},
		{SessionID: "s", Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:03:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`), ToolCalls: []ToolCall{{ToolName: "Read", RepositoryTouches: testTouch("app")}}},
	}))
	date := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
	opts := ReportingExportOptions{Date: date, Now: date.Add(24 * time.Hour)}
	for _, mutation := range []struct {
		query string
		args  []any
	}{
		{`UPDATE tool_calls SET repository_touches=NULL`, nil},
	} {
		before := map[int]string{}
		for _, version := range []int{3, 5, 6, 7} {
			opts.SchemaVersion, opts.ByMachine = version, version != 3
			day, err := d.ExportReportingDay(ctx, opts)
			require.NoError(t, err)
			before[version] = day.Digest
		}
		_, err := d.getWriter().ExecContext(ctx, mutation.query, mutation.args...)
		require.NoError(t, err)
		for _, version := range []int{3, 5, 6, 7} {
			opts.SchemaVersion, opts.ByMachine = version, version != 3
			day, err := d.ExportReportingDay(ctx, opts)
			require.NoError(t, err)
			assert.Equal(t, before[version], day.Digest)
		}
	}
}

func TestReportingLeadingReplyKeepsRepositoryTouch(t *testing.T) {
	for _, laterUser := range []bool{false, true} {
		t.Run(fmt.Sprintf("later_user=%t", laterUser), func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			require.NoError(t, d.ConfigureArtifactLocalMachine(ctx, testLocalInstallation))
			insertSession(t, d, "s", "notes", func(s *Session) {
				s.Agent, s.Machine = "codex", "local"
				s.StartedAt, s.EndedAt = new("2026-07-28T12:00:00Z"), new("2026-07-28T12:02:00Z")
			})
			app := export.ProjectIdentityObservation{Project: "app", Machine: "local", RootPath: "/workspace/app", GitRemote: "https://example.com/app.git"}
			messages := []Message{{SessionID: "s", Ordinal: 0, Role: "assistant", Timestamp: "2026-07-28T12:01:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":5}`), ToolCalls: []ToolCall{{ToolName: "Read", RepositoryTouches: repositoryTouchRefs(t, d, app)}}}}
			if laterUser {
				messages = append(messages, Message{SessionID: "s", Ordinal: 1, Role: "user", Timestamp: "2026-07-28T12:02:00Z"})
			}
			require.NoError(t, d.ReplaceSessionMessages(ctx, "s", messages))
			date := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
			day, err := d.ExportReportingDay(ctx, ReportingExportOptions{Date: date, Now: date.Add(24 * time.Hour), SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true})
			require.NoError(t, err)
			require.Len(t, day.Hours[12].Usage.ByProject, 1)
			assert.Equal(t, "app", day.Hours[12].Usage.ByProject[0].Project)
			assert.Equal(t, int64(5), day.Hours[12].Usage.ByProject[0].OutputTokens)
		})
	}
}

func TestReportingHourlyCatalogUsesTouchedCheckout(t *testing.T) {
	for _, separateReply := range []bool{false, true} {
		t.Run(fmt.Sprintf("separate_reply=%t", separateReply), func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			require.NoError(t, d.ConfigureArtifactLocalMachine(ctx, testLocalInstallation))
			insertSession(t, d, "s", "notes", func(s *Session) {
				s.Agent, s.Machine = "codex", "local"
				s.StartedAt, s.EndedAt = new("2026-07-28T12:00:00Z"), new("2026-07-28T13:01:00Z")
			})
			main := export.ProjectIdentityObservation{Project: "app", Machine: "local", RootPath: "/workspace/main", RepositoryPath: "/workspace/main", WorktreeRootPath: "/workspace/main", WorktreeRelationship: export.WorktreeMain}
			linked := export.ProjectIdentityObservation{Project: "app", Machine: "local", RootPath: "/workspace/linked", RepositoryPath: "/workspace/main", WorktreeRootPath: "/workspace/linked", WorktreeRelationship: export.WorktreeLinked}
			first, second := repositoryTouchRefs(t, d, main)[0], repositoryTouchRefs(t, d, linked)[0]
			require.Equal(t, first.Identity.Key, second.Identity.Key)
			require.NotEqual(t, first.Identity.RootKey, second.Identity.RootKey)
			messages := []Message{
				{SessionID: "s", Ordinal: 0, Role: "user", Timestamp: "2026-07-28T12:00:00Z"},
				{SessionID: "s", Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:01:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":5}`), ToolCalls: []ToolCall{{ToolName: "Read", RepositoryTouches: []export.ProjectReference{first}}}},
				{SessionID: "s", Ordinal: 2, Role: "user", Timestamp: "2026-07-28T13:00:00Z"},
				{SessionID: "s", Ordinal: 3, Role: "assistant", Timestamp: "2026-07-28T13:01:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":5}`), ToolCalls: []ToolCall{{ToolName: "Read", RepositoryTouches: []export.ProjectReference{second}}}},
			}
			if !separateReply {
				messages = append(messages[:2], messages[3:]...)
			}
			require.NoError(t, d.ReplaceSessionMessages(ctx, "s", messages))
			date := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
			day, err := d.ExportReportingDay(ctx, ReportingExportOptions{Date: date, Now: date.Add(24 * time.Hour), SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true})
			require.NoError(t, err)
			for _, tc := range []struct {
				hour int
				root string
			}{{12, first.Identity.RootKey}, {13, second.Identity.RootKey}} {
				var found bool
				for _, entry := range day.Hours[tc.hour].Joint.Projects {
					if entry.Identity != nil && entry.Identity.Key == first.Identity.Key {
						found = true
						assert.Equal(t, tc.root, entry.Identity.RootKey)
					}
				}
				assert.True(t, found)
			}
		})
	}
}

func TestReportingHourlyCatalogClearsDisagreeingSessionRoots(t *testing.T) {
	for _, fallback := range []bool{false, true} {
		t.Run(fmt.Sprintf("fallback=%t", fallback), func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			require.NoError(t, d.ConfigureArtifactLocalMachine(ctx, testLocalInstallation))
			main := export.ProjectIdentityObservation{Project: "app", Machine: "local", RootPath: "/workspace/main", RepositoryPath: "/workspace/main", WorktreeRootPath: "/workspace/main", WorktreeRelationship: export.WorktreeMain}
			linked := export.ProjectIdentityObservation{Project: "app", Machine: "local", RootPath: "/workspace/linked", RepositoryPath: "/workspace/main", WorktreeRootPath: "/workspace/linked", WorktreeRelationship: export.WorktreeLinked}
			refs := repositoryTouchRefs(t, d, main, linked)
			require.Equal(t, refs[0].Identity.Key, refs[1].Identity.Key)
			for i, id := range []string{"first", "second"} {
				project := "notes"
				if fallback && i == 1 {
					project = "app"
				}
				insertSession(t, d, id, project, func(s *Session) {
					s.Agent, s.Machine = "codex", "local"
					s.StartedAt, s.EndedAt = new("2026-07-28T12:00:00Z"), new("2026-07-28T12:01:00Z")
				})
				messages := []Message{
					{SessionID: id, Ordinal: 0, Role: "user", Timestamp: "2026-07-28T12:00:00Z"},
					{SessionID: id, Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:01:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":5}`), ToolCalls: []ToolCall{{ToolName: "Read", RepositoryTouches: []export.ProjectReference{refs[i]}}}},
				}
				if fallback && i == 1 {
					messages[1].ToolCalls = nil
					linked.SessionID = id
					require.NoError(t, d.UpsertProjectIdentityObservation(ctx, linked))
				}
				require.NoError(t, d.ReplaceSessionMessages(ctx, id, messages))
			}
			date := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
			day, err := d.ExportReportingDay(ctx, ReportingExportOptions{Date: date, Now: date.Add(24 * time.Hour), SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true})
			require.NoError(t, err)
			var found bool
			for _, entry := range day.Hours[12].Joint.Projects {
				if entry.Identity != nil && entry.Identity.Key == refs[0].Identity.Key {
					found = true
					assert.Empty(t, entry.Identity.RootKey)
				}
			}
			assert.True(t, found)
		})
	}
}

func TestReportingReplyRepositoryAttribution(t *testing.T) {
	d := testDB(t)
	require.NoError(t, d.ConfigureArtifactLocalMachine(t.Context(), testLocalInstallation))
	require.NoError(t, d.UpsertModelPricing([]ModelPricing{{ModelPattern: "model-a", OutputPerMTok: money.MustParseDollars("1")}}))
	insertSession(t, d, "s", "notes", func(s *Session) {
		s.Agent = "codex"
		s.Machine = "local"
		s.StartedAt = new("2026-07-28T12:00:00Z")
		s.EndedAt = new("2026-07-28T12:03:00Z")
	})
	obsA := &export.ProjectIdentityObservation{Project: "app", Machine: "local", RootPath: "/workspace/app", GitRemote: "https://example.com/app.git"}
	obsB := &export.ProjectIdentityObservation{Project: "lib", Machine: "local", RootPath: "/workspace/lib", GitRemote: "https://example.com/lib.git"}
	messages := []Message{
		{SessionID: "s", Ordinal: 0, Role: "user", Timestamp: "2026-07-28T12:00:00Z"},
		{SessionID: "s", Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:01:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`), ToolCalls: []ToolCall{{ToolUseID: "a", ToolName: "read", InputJSON: `{"path":"a"}`, RepositoryTouches: repositoryTouchRefs(t, d, *obsA)}, {ToolUseID: "b", ToolName: "read", InputJSON: `{"path":"b"}`, RepositoryTouches: repositoryTouchRefs(t, d, *obsB)}}},
		{SessionID: "s", Ordinal: 2, Role: "user", SourceSubtype: "queued_command", Timestamp: "2026-07-28T12:02:00Z"},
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
	cellTokens, cellCosts, cellMinutes := map[string]int64{}, map[string]int64{}, map[string]float64{}
	for _, cell := range hour.Joint.Cells {
		cellTokens[cell.ProjectKey] += cell.Usage.OutputTokens
		cellCosts[cell.Project] += cell.Usage.Cost.Microdollars
		cellMinutes[cell.ProjectKey] += cell.AgentMinutes
	}
	assert.Equal(t, int64(10), cellCosts["lib"])
	assert.Equal(t, int64(20), cellCosts["notes"])
	for _, row := range hour.Usage.ByProject {
		assert.Equal(t, row.OutputTokens, cellTokens[row.ProjectKey], row.Project)
		if row.Project == "lib" {
			assert.Equal(t, int64(10), row.OutputTokens)
		}
		if row.Project == "notes" {
			assert.Equal(t, int64(20), row.OutputTokens)
		}
	}
	for _, row := range hour.Activity.ByProject {
		assert.InDelta(t, row.AgentMinutes, cellMinutes[row.ProjectKey], 1e-9, row.Project)
	}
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
	opts := ReportingExportOptions{Date: time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC), Now: time.Date(2026, 7, 29, 0, 0, 0, 0, time.UTC), SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true, ProjectKeys: []string{libKey}}
	scoped, err := d.ExportReportingDay(t.Context(), opts)
	require.NoError(t, err)
	assert.Equal(t, int64(10), scoped.Hours[12].Usage.Totals.OutputTokens)
	assert.InDelta(t, 2, scoped.Hours[12].Activity.Totals.AgentMinutes, 1e-9)
	opts.ProjectKeys = []string{appKey}
	catalogOnly, err := d.ExportReportingDay(t.Context(), opts)
	require.NoError(t, err)
	assert.Empty(t, catalogOnly.Hours[12].Joint.Cells)
	assert.Contains(t, catalogOnly.Hours[12].Joint.Projects, appKey)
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
	t.Run("ordered after trimming", func(t *testing.T) {
		start := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
		query := activity.Query{RangeStart: start, RangeEnd: start.Add(time.Hour), EffectiveEnd: start.Add(time.Hour), GapCapSeconds: 300}
		sessions := map[string]activity.SessionMeta{"a": {SessionID: "a", Project: "app"}, "b": {SessionID: "b", Project: "app"}}
		candidates := []activity.IntervalCandidate{
			{SessionID: "a", Start: start, End: start.Add(3 * time.Minute)},
			{SessionID: "a", Start: start.Add(2 * time.Minute), End: start.Add(5 * time.Minute)},
			{SessionID: "b", Start: start.Add(150 * time.Second), End: start.Add(4 * time.Minute)},
		}
		_, intervals, _, _ := virtualReportingContributions(query, sessions, candidates, nil, nil, nil)
		require.Len(t, intervals, 3)
		assert.Equal(t, start, intervals[0].Start)
		assert.Equal(t, start.Add(150*time.Second), intervals[1].Start)
		assert.Equal(t, start.Add(3*time.Minute), intervals[2].Start)
	})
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

func TestReportingTouchPartitionRoots(t *testing.T) {
	scope := export.IdentityScope{ArchiveID: "archive", ArchiveSalt: "salt"}
	main, ok := export.RepositoryTouchReference(export.ProjectIdentityObservation{Project: "app", Machine: "local", RootPath: "/workspace/main", RepositoryPath: "/workspace/main", WorktreeRootPath: "/workspace/main", WorktreeRelationship: export.WorktreeMain}, scope)
	require.True(t, ok)
	linked, ok := export.RepositoryTouchReference(export.ProjectIdentityObservation{Project: "app", Machine: "local", RootPath: "/workspace/linked", RepositoryPath: "/workspace/main", WorktreeRootPath: "/workspace/linked", WorktreeRelationship: export.WorktreeLinked}, scope)
	require.True(t, ok)
	require.Equal(t, main.Identity.Key, linked.Identity.Key)
	require.NotEqual(t, main.Identity.RootKey, linked.Identity.RootKey)
	replies := reportingReplies{"a": {{touches: []reportingTouch{{reference: main}, {reference: linked}, {reference: main}}}}}
	projects := map[string]export.ProjectMapEntry{}
	partitioned := replies.partitionTouches(scope, projects, map[string]string{}, nil, nil)
	entry := projects[partitioned["a"][0].touches[0].project]
	require.NotNil(t, entry.Identity)
	assert.Equal(t, main.Identity.RootKey, entry.Identity.RootKey)
}

func TestReplyFallbackUsesStartingRepositoryEvidence(t *testing.T) {
	for _, resolved := range []bool{false, true} {
		t.Run(fmt.Sprintf("resolved=%t", resolved), func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			require.NoError(t, d.ConfigureArtifactLocalMachine(ctx, testLocalInstallation))
			insertSession(t, d, "fallback", "app", func(s *Session) {
				s.Agent, s.Machine = "codex", "local"
				if resolved {
					s.Cwd = "/workspace/app"
				}
				s.StartedAt, s.EndedAt = new("2026-07-28T12:00:00Z"), new("2026-07-28T12:01:00Z")
			})
			if resolved {
				require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{SessionID: "fallback", Project: "app", Machine: "local", RootPath: "/workspace/app", GitRemote: "https://example.com/app.git"}))
			}
			require.NoError(t, d.ReplaceSessionMessages(ctx, "fallback", []Message{
				{SessionID: "fallback", Ordinal: 0, Role: "user", Timestamp: "2026-07-28T12:00:00Z"},
				{SessionID: "fallback", Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:01:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`)},
			}))
			date := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
			day, err := d.ExportReportingDay(ctx, ReportingExportOptions{Date: date, Now: date.Add(24 * time.Hour), SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true})
			require.NoError(t, err)
			require.Len(t, day.Hours[12].Joint.Projects, 1)
			for _, entry := range day.Hours[12].Joint.Projects {
				if resolved {
					assert.Equal(t, export.ProjectResolutionResolved, entry.Resolution)
					require.NotNil(t, entry.Identity)
					assert.Equal(t, "example.com/app", entry.Identity.NormalizedRemote)
				} else {
					assert.Equal(t, export.ProjectResolutionUnknown, entry.Resolution)
					assert.Nil(t, entry.Identity)
				}
			}
		})
	}
}

func TestReportingReplyCatalogIncludesTouchesAcrossHours(t *testing.T) {
	for _, usageOnlyHour := range []bool{false, true} {
		t.Run(fmt.Sprintf("usage_only_hour=%t", usageOnlyHour), func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			require.NoError(t, d.ConfigureArtifactLocalMachine(ctx, testLocalInstallation))
			start, firstTouch, lastTouch := "2026-07-28T12:59:00Z", "2026-07-28T12:59:30Z", "2026-07-28T13:00:30Z"
			if usageOnlyHour {
				start, firstTouch, lastTouch = "2026-07-28T12:49:00Z", "2026-07-28T12:50:00Z", "2026-07-28T13:30:00Z"
			}
			insertSession(t, d, "s", "notes", func(s *Session) {
				s.Agent, s.Machine = "codex", "local"
				s.StartedAt, s.EndedAt = &start, &lastTouch
			})
			app := export.ProjectIdentityObservation{Project: "app", Machine: "local", RootPath: "/workspace/app", GitRemote: "https://example.com/app.git"}
			lib := export.ProjectIdentityObservation{Project: "lib", Machine: "local", RootPath: "/workspace/lib", GitRemote: "https://example.com/lib.git"}
			messages := []Message{
				{SessionID: "s", Ordinal: 0, Role: "user", Timestamp: start},
				{SessionID: "s", Ordinal: 1, Role: "assistant", Timestamp: firstTouch, ToolCalls: []ToolCall{{ToolUseID: "a", ToolName: "Read", RepositoryTouches: repositoryTouchRefs(t, d, app)}}},
				{SessionID: "s", Ordinal: 2, Role: "assistant", Timestamp: lastTouch, Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`), ToolCalls: []ToolCall{{ToolUseID: "b", ToolName: "Read", RepositoryTouches: repositoryTouchRefs(t, d, lib)}}},
			}
			if usageOnlyHour {
				messages[1].ToolCalls = append(messages[1].ToolCalls, messages[2].ToolCalls...)
				messages[2].ToolCalls = nil
			}
			require.NoError(t, d.ReplaceSessionMessages(ctx, "s", messages))
			date := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
			opts := ReportingExportOptions{Date: date, Now: date.Add(24 * time.Hour), SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true}
			day, err := d.ExportReportingDay(ctx, opts)
			require.NoError(t, err)
			if usageOnlyHour {
				assert.Zero(t, day.Hours[13].Activity.Totals.AgentMinutes)
				assert.Equal(t, int64(10), day.Hours[13].Usage.Totals.OutputTokens)
			}
			var appKey, libKey string
			for key, entry := range day.Hours[12].Joint.Projects {
				if entry.DisplayLabel == "app" {
					appKey = key
				}
			}
			for key, entry := range day.Hours[13].Joint.Projects {
				if entry.DisplayLabel == "lib" {
					libKey = key
				}
			}
			require.NotEmpty(t, appKey)
			require.NotEmpty(t, libKey)
			assert.Contains(t, day.Hours[13].Joint.Projects, appKey)
			for _, cell := range day.Hours[13].Joint.Cells {
				assert.NotEqual(t, appKey, cell.ProjectKey)
			}
			opts.ProjectKeys = []string{appKey}
			scoped, err := d.ExportReportingDay(ctx, opts)
			require.NoError(t, err)
			assert.Contains(t, scoped.Hours[12].Joint.Projects, appKey)
			assert.Contains(t, scoped.Hours[13].Joint.Projects, appKey)
			assert.NotContains(t, scoped.Hours[13].Joint.Projects, libKey)
		})
	}
}

func TestReportingCrossMachineDedupKeepsSourceRepository(t *testing.T) {
	for _, scoped := range []bool{false, true} {
		t.Run(fmt.Sprintf("scoped=%t", scoped), func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			require.NoError(t, d.ConfigureArtifactLocalMachine(ctx, testLocalInstallation))
			for _, item := range []struct{ id, project, machine string }{{"parent", "notes", "machine-a"}, {"child", "other", "machine-b"}} {
				insertSession(t, d, item.id, item.project, func(s *Session) {
					s.Agent, s.Machine, s.Cwd = "claude", item.machine, "/workspace/"+item.project
					s.StartedAt, s.EndedAt = new("2026-07-28T12:00:00Z"), new("2026-07-28T12:06:00Z")
				})
			}
			notes := export.ProjectIdentityObservation{SessionID: "parent", Project: "notes", Machine: "machine-a", RootPath: "/workspace/notes", GitRemote: "https://example.com/notes.git"}
			require.NoError(t, d.UpsertProjectIdentityObservation(ctx, notes))
			app := export.ProjectIdentityObservation{Project: "app", Machine: "machine-b", RootPath: "/workspace/app", GitRemote: "https://example.com/app.git"}
			lib := export.ProjectIdentityObservation{Project: "lib", Machine: "machine-b", RootPath: "/workspace/lib", GitRemote: "https://example.com/lib.git"}
			insertMessages(t, d,
				Message{SessionID: "parent", Ordinal: 0, Role: "user", Timestamp: "2026-07-28T12:00:00Z"},
				Message{SessionID: "parent", Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:05:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":5}`), ClaudeMessageID: "shared", ClaudeRequestID: "request", ToolCalls: []ToolCall{{ToolName: "Read", RepositoryTouches: repositoryTouchRefs(t, d, notes)}}},
				Message{SessionID: "child", Ordinal: 0, Role: "user", Timestamp: "2026-07-28T12:00:00Z"},
				Message{SessionID: "child", Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:06:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`), ClaudeMessageID: "shared", ClaudeRequestID: "request", ToolCalls: []ToolCall{{ToolUseID: "a", ToolName: "Read", RepositoryTouches: repositoryTouchRefs(t, d, lib)}, {ToolUseID: "b", ToolName: "Read", RepositoryTouches: repositoryTouchRefs(t, d, app)}}},
			)
			date := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
			opts := ReportingExportOptions{Date: date, Now: date.Add(24 * time.Hour), SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true}
			full, err := d.ExportReportingDay(ctx, opts)
			require.NoError(t, err)
			require.Equal(t, int64(10), full.Hours[12].Usage.Totals.OutputTokens)
			if scoped {
				var key string
				for k, entry := range full.Hours[12].Joint.Projects {
					if entry.Identity != nil && entry.Identity.NormalizedRemote == "example.com/notes" {
						key = k
					}
				}
				require.NotEmpty(t, key)
				opts.ProjectKeys = []string{key}
				result, err := d.ExportReportingDay(ctx, opts)
				require.NoError(t, err)
				assert.Zero(t, result.Hours[12].Usage.Totals.OutputTokens)
				return
			}
			var found bool
			for _, part := range full.Hours[12].Machines {
				if part.Usage.Totals.OutputTokens == 0 {
					continue
				}
				found = true
				require.Equal(t, int64(10), part.Usage.Totals.OutputTokens)
				for _, row := range part.Usage.ByProject {
					entry := part.Joint.Projects[row.ProjectKey]
					if entry.Identity != nil && entry.Identity.NormalizedRemote == "example.com/app" {
						assert.Equal(t, int64(10), row.OutputTokens)
					} else {
						assert.Zero(t, row.OutputTokens)
					}
				}
				var appFound, libFound bool
				for _, entry := range part.Joint.Projects {
					if entry.Identity != nil && entry.Identity.NormalizedRemote == "example.com/app" {
						appFound = true
					}
					if entry.Identity != nil && entry.Identity.NormalizedRemote == "example.com/lib" {
						libFound = true
					}
				}
				assert.True(t, appFound, "charged repository missing from receiving machine")
				assert.True(t, libFound, "earlier repository missing from receiving machine")
			}
			require.True(t, found)
		})
	}
}

func TestReportingNonRepoLocalProjectsKeepDistinctDisplayLabels(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.ConfigureArtifactLocalMachine(ctx, testLocalInstallation))

	addSession := func(id, project, cwd string, tokens int) {
		insertSession(t, d, id, project, func(s *Session) {
			s.Agent, s.Machine, s.Cwd = "codex", "local", cwd
			s.StartedAt, s.EndedAt = new("2026-07-28T12:00:00Z"), new("2026-07-28T12:01:00Z")
		})
		require.NoError(t, d.ReplaceSessionMessages(ctx, id, []Message{
			{SessionID: id, Ordinal: 0, Role: "user", Timestamp: "2026-07-28T12:00:00Z"},
			{SessionID: id, Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:01:00Z", Model: "model-a", TokenUsage: jsontext.Value(fmt.Sprintf(`{"output_tokens":%d}`, tokens))},
		}))
	}

	addSession("s-notes", "notes", "/workspace/notes", 11)
	addSession("s-scratch", "scratchpad", "/workspace/scratchpad", 13)
	addSession("s-raw", "/synthetic/secret", "/synthetic/secret", 17)
	addSession("s-local-repo", "private-repo", "/workspace/private-repo", 19)
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:        "s-local-repo",
		Project:          "private-repo",
		Machine:          "local",
		RootPath:         "/workspace/private-repo",
		RepositoryPath:   "/workspace/private-repo",
		RemoteResolution: export.ProjectResolutionResolved,
	}))
	addSession("s-ambig-repo", "private-ambig", "/workspace/private-ambig", 23)
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:            "s-ambig-repo",
		Project:              "private-ambig",
		Machine:              "local",
		RootPath:             "/workspace/private-ambig",
		RepositoryPath:       "/workspace/private-ambig",
		RemoteResolution:     export.ProjectResolutionAmbiguous,
		RemoteCandidateCount: 2,
	}))

	day, err := d.ExportReportingDay(ctx, ReportingExportOptions{
		Date:          time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC),
		Now:           time.Date(2026, 7, 29, 0, 0, 0, 0, time.UTC),
		SchemaVersion: export.ReportingTouchSchemaVersion,
		ByMachine:     true,
	})
	require.NoError(t, err)
	hour := day.Hours[12]

	byLabelTokens := map[string][]int64{}
	keysByLabel := map[string][]string{}
	for _, row := range hour.Usage.ByProject {
		byLabelTokens[row.Project] = append(byLabelTokens[row.Project], row.OutputTokens)
		keysByLabel[row.Project] = append(keysByLabel[row.Project], row.ProjectKey)
		assert.Equal(t, row.Project, hour.Joint.Projects[row.ProjectKey].DisplayLabel)
	}
	assert.Equal(t, []int64{11}, byLabelTokens["notes"])
	assert.Equal(t, []int64{13}, byLabelTokens["scratchpad"])
	assert.Equal(t, []int64{17}, byLabelTokens[""], "raw filesystem paths must remain redacted")
	assert.ElementsMatch(t, []int64{19, 23}, byLabelTokens[export.LocalRepositoryLabel])
	require.Len(t, keysByLabel[export.LocalRepositoryLabel], 2)
	assert.NotEqual(t, keysByLabel[export.LocalRepositoryLabel][0], keysByLabel[export.LocalRepositoryLabel][1])

	encoded, err := json.Marshal(day)
	require.NoError(t, err)
	assert.NotContains(t, string(encoded), "/synthetic/secret")
	assert.NotContains(t, string(encoded), "private-repo")
	assert.NotContains(t, string(encoded), "private-ambig")
}

func TestReportingReadOnlyTouchesDoNotOverrideResolvedSession(t *testing.T) {
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		for _, localRepo := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/local_repo=%t", policy, localRepo), func(t *testing.T) {
				d := testDB(t)
				d.SetArchiveContent(policy)
				ctx := t.Context()
				require.NoError(t, d.ConfigureArtifactLocalMachine(ctx, testLocalInstallation))
				insertSession(t, d, "s", "app", func(s *Session) {
					s.Agent, s.Machine, s.Cwd = "claude", "local", "/workspace/app"
					s.StartedAt, s.EndedAt = new("2026-07-28T12:00:00Z"), new("2026-07-28T12:06:00Z")
				})
				appObs := export.ProjectIdentityObservation{
					SessionID: "s", Project: "app", Machine: "local",
					RootPath: "/workspace/app", RepositoryPath: "/workspace/app",
				}
				if !localRepo {
					appObs.GitRemote = "https://example.com/app.git"
				}
				require.NoError(t, d.UpsertProjectIdentityObservation(ctx, appObs))
				skillsObs := export.ProjectIdentityObservation{Project: "skills", Machine: "local", RootPath: "/workspace/skills", GitRemote: "https://example.com/skills.git"}
				libObs := export.ProjectIdentityObservation{Project: "lib", Machine: "local", RootPath: "/workspace/lib", GitRemote: "https://example.com/lib.git"}
				docsObs := export.ProjectIdentityObservation{Project: "docs", Machine: "local", RootPath: "/workspace/docs", GitRemote: "https://example.com/docs.git"}

				require.NoError(t, d.ReplaceSessionMessages(ctx, "s", []Message{
					// Reply 1: only read-only lookups across other repos -> stays on app.
					{SessionID: "s", Ordinal: 0, Role: "user", Timestamp: "2026-07-28T12:00:00Z"},
					{SessionID: "s", Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:01:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`), ToolCalls: []ToolCall{
						{ToolUseID: "r1", ToolName: "Read", Category: "Read", RepositoryTouches: repositoryTouchRefs(t, d, skillsObs)},
						{ToolUseID: "r2", ToolName: "Grep", Category: "Grep", RepositoryTouches: repositoryTouchRefs(t, d, libObs)},
						{ToolUseID: "r3", ToolName: "Glob", Category: "Glob", RepositoryTouches: repositoryTouchRefs(t, d, docsObs)},
					}},
					// Reply 2: cross-repo edit followed by read-only lookup -> attributed to lib.
					{SessionID: "s", Ordinal: 2, Role: "user", Timestamp: "2026-07-28T12:02:00Z"},
					{SessionID: "s", Ordinal: 3, Role: "assistant", Timestamp: "2026-07-28T12:03:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":20}`), ToolCalls: []ToolCall{
						{ToolUseID: "e1", ToolName: "Edit", Category: "Edit", RepositoryTouches: repositoryTouchRefs(t, d, libObs)},
						{ToolUseID: "r4", ToolName: "Read", Category: "Read", RepositoryTouches: repositoryTouchRefs(t, d, skillsObs)},
					}},
					// Reply 3: cross-repo command followed by read-only lookup -> attributed to docs.
					{SessionID: "s", Ordinal: 4, Role: "user", Timestamp: "2026-07-28T12:04:00Z"},
					{SessionID: "s", Ordinal: 5, Role: "assistant", Timestamp: "2026-07-28T12:05:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":30}`), ToolCalls: []ToolCall{
						{ToolUseID: "b1", ToolName: "exec_command", Category: "Bash", RepositoryTouches: repositoryTouchRefs(t, d, docsObs)},
						{ToolUseID: "r5", ToolName: "Grep", Category: "Grep", RepositoryTouches: repositoryTouchRefs(t, d, skillsObs)},
					}},
				}))

				date := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
				opts := ReportingExportOptions{Date: date, Now: date.Add(24 * time.Hour), SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true}
				day, err := d.ExportReportingDay(ctx, opts)
				require.NoError(t, err)
				hour := day.Hours[12]

				appLabel := "app"
				if localRepo {
					appLabel = "Local repository"
				}
				gotTokens := map[string]int64{}
				for _, row := range hour.Usage.ByProject {
					gotTokens[row.Project] += row.OutputTokens
				}
				assert.Equal(t, map[string]int64{appLabel: 10, "lib": 20, "docs": 30}, gotTokens)
				assert.Zero(t, gotTokens["skills"], "read-only touches must not steal usage into skills")

				// Scoping to the session's repository keeps Reply 1's usage; scoping to
				// skills yields no charged cells while retaining catalog visibility.
				var appKey, skillsKey string
				for key, entry := range hour.Joint.Projects {
					if entry.DisplayLabel == appLabel {
						appKey = key
					}
					if entry.DisplayLabel == "skills" {
						skillsKey = key
					}
				}
				require.NotEmpty(t, appKey)
				require.NotEmpty(t, skillsKey)
				opts.ProjectKeys = []string{appKey}
				scopedApp, err := d.ExportReportingDay(ctx, opts)
				require.NoError(t, err)
				assert.Equal(t, int64(10), scopedApp.Hours[12].Usage.Totals.OutputTokens)
				opts.ProjectKeys = []string{skillsKey}
				scopedSkills, err := d.ExportReportingDay(ctx, opts)
				require.NoError(t, err)
				assert.Zero(t, scopedSkills.Hours[12].Usage.Totals.OutputTokens)
				assert.Empty(t, scopedSkills.Hours[12].Joint.Cells)
			})
		}
	}
}

func TestReportingScratchSessionUsesReadOnlyTouchesAndPrefersEdits(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.ConfigureArtifactLocalMachine(ctx, testLocalInstallation))
	insertSession(t, d, "scratch", "notes", func(s *Session) {
		s.Agent, s.Machine, s.Cwd = "claude", "local", "/workspace/notes"
		s.StartedAt, s.EndedAt = new("2026-07-28T12:00:00Z"), new("2026-07-28T12:04:00Z")
	})
	appObs := export.ProjectIdentityObservation{Project: "app", Machine: "local", RootPath: "/workspace/app", GitRemote: "https://example.com/app.git"}
	libObs := export.ProjectIdentityObservation{Project: "lib", Machine: "local", RootPath: "/workspace/lib", GitRemote: "https://example.com/lib.git"}
	skillsObs := export.ProjectIdentityObservation{Project: "skills", Machine: "local", RootPath: "/workspace/skills", GitRemote: "https://example.com/skills.git"}

	require.NoError(t, d.ReplaceSessionMessages(ctx, "scratch", []Message{
		// Reply 1: only read-only touches on an unresolved session -> last touch (lib) attributes.
		{SessionID: "scratch", Ordinal: 0, Role: "user", Timestamp: "2026-07-28T12:00:00Z"},
		{SessionID: "scratch", Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:01:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`), ToolCalls: []ToolCall{
			{ToolUseID: "r1", ToolName: "Read", Category: "Read", RepositoryTouches: repositoryTouchRefs(t, d, appObs)},
			{ToolUseID: "r2", ToolName: "Grep", Category: "Grep", RepositoryTouches: repositoryTouchRefs(t, d, libObs)},
		}},
		// Reply 2: edit in app followed by trailing read in skills -> edit wins over read.
		{SessionID: "scratch", Ordinal: 2, Role: "user", Timestamp: "2026-07-28T12:02:00Z"},
		{SessionID: "scratch", Ordinal: 3, Role: "assistant", Timestamp: "2026-07-28T12:03:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":25}`), ToolCalls: []ToolCall{
			{ToolUseID: "e1", ToolName: "Edit", Category: "Edit", RepositoryTouches: repositoryTouchRefs(t, d, appObs)},
			{ToolUseID: "r3", ToolName: "Read", Category: "Read", RepositoryTouches: repositoryTouchRefs(t, d, skillsObs)},
		}},
	}))

	date := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
	day, err := d.ExportReportingDay(ctx, ReportingExportOptions{Date: date, Now: date.Add(24 * time.Hour), SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true})
	require.NoError(t, err)
	gotTokens := map[string]int64{}
	for _, row := range day.Hours[12].Usage.ByProject {
		gotTokens[row.Project] += row.OutputTokens
	}
	assert.Equal(t, map[string]int64{"lib": 10, "app": 25}, gotTokens)
}

func TestReportingReadOnlyTouchPreservedAcrossUsageCompaction(t *testing.T) {
	ctx := t.Context()
	source := testDB(t)
	require.NoError(t, source.ConfigureArtifactLocalMachine(ctx, testLocalInstallation))
	insertSession(t, source, "s", "app", func(s *Session) {
		s.Agent, s.Machine, s.Cwd = "claude", "local", "/workspace/app"
		s.StartedAt, s.EndedAt = new("2026-07-28T12:00:00Z"), new("2026-07-28T12:04:00Z")
	})
	appObs := export.ProjectIdentityObservation{SessionID: "s", Project: "app", Machine: "local", RootPath: "/workspace/app", GitRemote: "https://example.com/app.git"}
	docsObs := export.ProjectIdentityObservation{Project: "docs", Machine: "local", RootPath: "/workspace/docs", GitRemote: "https://example.com/docs.git"}
	libObs := export.ProjectIdentityObservation{Project: "lib", Machine: "local", RootPath: "/workspace/lib", GitRemote: "https://example.com/lib.git"}
	require.NoError(t, source.UpsertProjectIdentityObservation(ctx, appObs))
	require.NoError(t, source.ReplaceSessionMessages(ctx, "s", []Message{
		{SessionID: "s", Ordinal: 0, Role: "user", Timestamp: "2026-07-28T12:00:00Z"},
		{SessionID: "s", Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:01:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`), ToolCalls: []ToolCall{{ToolUseID: "r1", ToolName: "Read", Category: "Read", RepositoryTouches: repositoryTouchRefs(t, source, docsObs)}}},
		{SessionID: "s", Ordinal: 2, Role: "user", Timestamp: "2026-07-28T12:02:00Z"},
		{SessionID: "s", Ordinal: 3, Role: "assistant", Timestamp: "2026-07-28T12:03:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":20}`), ToolCalls: []ToolCall{{ToolUseID: "e1", ToolName: "Edit", Category: "Edit", RepositoryTouches: repositoryTouchRefs(t, source, libObs)}}},
	}))

	dest := testDB(t)
	dest.SetArchiveContent(config.ArchiveContentUsage)
	require.NoError(t, dest.CopyArchiveIdentityFrom(ctx, source.Path()))
	require.NoError(t, dest.ConfigureArtifactLocalMachine(ctx, testLocalInstallation))
	copied, err := dest.CopyOrphanedDataFromExcluding(ctx, source.Path(), nil)
	require.NoError(t, err)
	require.Equal(t, []string{"s"}, copied)
	require.NoError(t, dest.CopySessionMetadataFrom(ctx, source.Path()))

	date := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
	day, err := dest.ExportReportingDay(ctx, ReportingExportOptions{Date: date, Now: date.Add(24 * time.Hour), SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true})
	require.NoError(t, err)
	gotTokens := map[string]int64{}
	for _, row := range day.Hours[12].Usage.ByProject {
		gotTokens[row.Project] += row.OutputTokens
	}
	assert.Equal(t, map[string]int64{"app": 10, "lib": 20}, gotTokens)
}

func repositoryTouchRefsWithRoot(t *testing.T, d *DB, observations ...export.ProjectIdentityObservation) []export.ProjectReference {
	t.Helper()
	scope, err := d.RepositoryTouchScope(t.Context())
	require.NoError(t, err)
	refs := make([]export.ProjectReference, 0, len(observations))
	for _, obs := range observations {
		ref, ok := export.RepositoryTouchReference(obs, scope)
		require.True(t, ok)
		if ref.Identity != nil && ref.Identity.Kind == export.ProjectKindGitRemote {
			if original := export.ResolveProjectReferenceFromObservation(obs, scope); original.Identity != nil {
				ref.Identity.RootKey = original.Identity.RootKey
			}
		}
		refs = append(refs, ref)
	}
	return refs
}

func TestReportingRenamedRemoteReconcilesSessionReplies(t *testing.T) {
	date := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
	baseOpts := ReportingExportOptions{
		Date:          date,
		Now:           date.Add(24 * time.Hour),
		SchemaVersion: export.ReportingTouchSchemaVersion,
		ByMachine:     true,
	}

	t.Run("same checkout root", func(t *testing.T) {
		d := testDB(t)
		ctx := t.Context()
		require.NoError(t, d.ConfigureArtifactLocalMachine(ctx, testLocalInstallation))
		insertSession(t, d, "s", "old-name", func(s *Session) {
			s.Agent, s.Machine, s.Cwd = "codex", "local", "/workspace/repo"
			s.StartedAt, s.EndedAt = new("2026-07-28T12:00:00Z"), new("2026-07-28T12:03:00Z")
		})
		oldObs := export.ProjectIdentityObservation{
			SessionID:        "s",
			Project:          "old-name",
			Machine:          "local",
			RootPath:         "/workspace/repo",
			RepositoryPath:   "/workspace/repo",
			GitRemote:        "https://example.com/org/old-name.git",
			RemoteResolution: export.ProjectResolutionResolved,
		}
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, oldObs))
		newTouchObs := export.ProjectIdentityObservation{
			Project:          "new-name",
			Machine:          "local",
			RootPath:         "/workspace/repo",
			RepositoryPath:   "/workspace/repo",
			GitRemote:        "https://example.com/org/new-name.git",
			RemoteResolution: export.ProjectResolutionResolved,
		}
		require.NoError(t, d.ReplaceSessionMessages(ctx, "s", []Message{
			{SessionID: "s", Ordinal: 0, Role: "user", Timestamp: "2026-07-28T12:00:00Z"},
			{SessionID: "s", Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:01:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`), ToolCalls: []ToolCall{{ToolUseID: "a", ToolName: "Read", RepositoryTouches: repositoryTouchRefsWithRoot(t, d, newTouchObs)}}},
			{SessionID: "s", Ordinal: 2, Role: "user", Timestamp: "2026-07-28T12:02:00Z"},
			{SessionID: "s", Ordinal: 3, Role: "assistant", Timestamp: "2026-07-28T12:03:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":20}`)},
		}))

		day, err := d.ExportReportingDay(ctx, baseOpts)
		require.NoError(t, err)
		hour := day.Hours[12]
		require.Len(t, hour.Joint.Projects, 1, "renamed checkout must not split one session across two project keys")
		var newKey string
		for key, entry := range hour.Joint.Projects {
			newKey = key
			assert.Equal(t, "new-name", entry.DisplayLabel)
			require.NotNil(t, entry.Identity)
			assert.Equal(t, "example.com/org/new-name", entry.Identity.NormalizedRemote)
		}
		require.Len(t, hour.Usage.ByProject, 1)
		assert.Equal(t, newKey, hour.Usage.ByProject[0].ProjectKey)
		assert.Equal(t, int64(30), hour.Usage.ByProject[0].OutputTokens)

		scopedNew := baseOpts
		scopedNew.ProjectKeys = []string{newKey}
		newDay, err := d.ExportReportingDay(ctx, scopedNew)
		require.NoError(t, err)
		assert.Equal(t, int64(30), newDay.Hours[12].Usage.Totals.OutputTokens)

		// Scoping to the superseded old project key must not emit orphaned
		// non-touch replies from the reconciled session.
		scope, err := d.RepositoryTouchScope(ctx)
		require.NoError(t, err)
		oldRef := export.ResolveProjectReferenceFromObservation(oldObs, scope)
		oldKey := oldRef.ProjectKey + "/resolved/" + oldRef.Identity.Key
		scopedOld := baseOpts
		scopedOld.ProjectKeys = []string{oldKey}
		oldDay, err := d.ExportReportingDay(ctx, scopedOld)
		require.NoError(t, err)
		assert.Zero(t, oldDay.Hours[12].Usage.Totals.OutputTokens)
	})

	t.Run("linked worktree snapshot with main checkout touch", func(t *testing.T) {
		d := testDB(t)
		ctx := t.Context()
		require.NoError(t, d.ConfigureArtifactLocalMachine(ctx, testLocalInstallation))
		insertSession(t, d, "s", "old-name", func(s *Session) {
			s.Agent, s.Machine, s.Cwd = "claude", "local", "/workspace/repo/.claude/worktrees/wt-1"
			s.StartedAt, s.EndedAt = new("2026-07-28T12:00:00Z"), new("2026-07-28T12:03:00Z")
		})
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID:            "s",
			Project:              "old-name",
			Machine:              "local",
			RootPath:             "/workspace/repo/.claude/worktrees/wt-1",
			RepositoryPath:       "/workspace/repo",
			WorktreeRelationship: export.WorktreeLinked,
			GitRemote:            "https://example.com/org/old-name.git",
			RemoteResolution:     export.ProjectResolutionResolved,
		}))
		newTouchObs := export.ProjectIdentityObservation{
			Project:          "new-name",
			Machine:          "local",
			RootPath:         "/workspace/repo",
			RepositoryPath:   "/workspace/repo",
			GitRemote:        "https://example.com/org/new-name.git",
			RemoteResolution: export.ProjectResolutionResolved,
		}
		require.NoError(t, d.ReplaceSessionMessages(ctx, "s", []Message{
			{SessionID: "s", Ordinal: 0, Role: "user", Timestamp: "2026-07-28T12:00:00Z"},
			{SessionID: "s", Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:01:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`), ToolCalls: []ToolCall{{ToolUseID: "a", ToolName: "Read", RepositoryTouches: repositoryTouchRefsWithRoot(t, d, newTouchObs)}}},
			{SessionID: "s", Ordinal: 2, Role: "user", Timestamp: "2026-07-28T12:02:00Z"},
			{SessionID: "s", Ordinal: 3, Role: "assistant", Timestamp: "2026-07-28T12:03:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":20}`)},
		}))

		day, err := d.ExportReportingDay(ctx, baseOpts)
		require.NoError(t, err)
		hour := day.Hours[12]
		require.Len(t, hour.Joint.Projects, 1)
		for _, entry := range hour.Joint.Projects {
			require.NotNil(t, entry.Identity)
			assert.Equal(t, "example.com/org/new-name", entry.Identity.NormalizedRemote)
		}
		require.Len(t, hour.Usage.ByProject, 1)
		assert.Equal(t, int64(30), hour.Usage.ByProject[0].OutputTokens)
	})

	t.Run("unrelated repository touch preserves starting project", func(t *testing.T) {
		d := testDB(t)
		ctx := t.Context()
		require.NoError(t, d.ConfigureArtifactLocalMachine(ctx, testLocalInstallation))
		insertSession(t, d, "s", "app", func(s *Session) {
			s.Agent, s.Machine, s.Cwd = "codex", "local", "/workspace/app"
			s.StartedAt, s.EndedAt = new("2026-07-28T12:00:00Z"), new("2026-07-28T12:03:00Z")
		})
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID:        "s",
			Project:          "app",
			Machine:          "local",
			RootPath:         "/workspace/app",
			RepositoryPath:   "/workspace/app",
			GitRemote:        "https://example.com/org/app.git",
			RemoteResolution: export.ProjectResolutionResolved,
		}))
		otherTouch := export.ProjectIdentityObservation{
			Project:          "other",
			Machine:          "local",
			RootPath:         "/workspace/other",
			RepositoryPath:   "/workspace/other",
			GitRemote:        "https://example.com/org/other.git",
			RemoteResolution: export.ProjectResolutionResolved,
		}
		require.NoError(t, d.ReplaceSessionMessages(ctx, "s", []Message{
			{SessionID: "s", Ordinal: 0, Role: "user", Timestamp: "2026-07-28T12:00:00Z"},
			{SessionID: "s", Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:01:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`), ToolCalls: []ToolCall{{ToolUseID: "a", ToolName: "Read", RepositoryTouches: repositoryTouchRefsWithRoot(t, d, otherTouch)}}},
			{SessionID: "s", Ordinal: 2, Role: "user", Timestamp: "2026-07-28T12:02:00Z"},
			{SessionID: "s", Ordinal: 3, Role: "assistant", Timestamp: "2026-07-28T12:03:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":20}`)},
		}))

		day, err := d.ExportReportingDay(ctx, baseOpts)
		require.NoError(t, err)
		hour := day.Hours[12]
		tokensByRemote := map[string]int64{}
		for _, row := range hour.Usage.ByProject {
			entry := hour.Joint.Projects[row.ProjectKey]
			require.NotNil(t, entry.Identity)
			tokensByRemote[entry.Identity.NormalizedRemote] += row.OutputTokens
		}
		assert.Equal(t, map[string]int64{
			"example.com/org/other": 10,
			"example.com/org/app":   20,
		}, tokensByRemote)
	})

	t.Run("snapshot already updated to new remote reconciles old label", func(t *testing.T) {
		d := testDB(t)
		ctx := t.Context()
		require.NoError(t, d.ConfigureArtifactLocalMachine(ctx, testLocalInstallation))
		insertSession(t, d, "s", "old-name", func(s *Session) {
			s.Agent, s.Machine, s.Cwd = "claude", "local", "/workspace/repo"
			s.StartedAt, s.EndedAt = new("2026-07-28T12:00:00Z"), new("2026-07-28T12:03:00Z")
		})
		// Live remote update already refreshed the snapshot's remote while keeping old-name label.
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID:        "s",
			Project:          "old-name",
			Machine:          "local",
			RootPath:         "/workspace/repo",
			RepositoryPath:   "/workspace/repo",
			GitRemote:        "https://example.com/org/new-name.git",
			GitRemoteName:    "origin",
			RemoteResolution: export.ProjectResolutionResolved,
		}))
		newTouchObs := export.ProjectIdentityObservation{
			Project:          "new-name",
			Machine:          "local",
			RootPath:         "/workspace/repo",
			RepositoryPath:   "/workspace/repo",
			GitRemote:        "https://example.com/org/new-name.git",
			RemoteResolution: export.ProjectResolutionResolved,
		}
		require.NoError(t, d.ReplaceSessionMessages(ctx, "s", []Message{
			{SessionID: "s", Ordinal: 0, Role: "user", Timestamp: "2026-07-28T12:00:00Z"},
			{SessionID: "s", Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:01:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`), ToolCalls: []ToolCall{{ToolUseID: "a", ToolName: "Read", RepositoryTouches: repositoryTouchRefsWithRoot(t, d, newTouchObs)}}},
			{SessionID: "s", Ordinal: 2, Role: "user", Timestamp: "2026-07-28T12:02:00Z"},
			{SessionID: "s", Ordinal: 3, Role: "assistant", Timestamp: "2026-07-28T12:03:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":20}`)},
		}))

		day, err := d.ExportReportingDay(ctx, baseOpts)
		require.NoError(t, err)
		hour := day.Hours[12]
		require.Len(t, hour.Joint.Projects, 1, "label mismatch must not split replies sharing a checkout root")
		var newKey string
		for key, entry := range hour.Joint.Projects {
			newKey = key
			assert.Equal(t, "new-name", entry.DisplayLabel)
		}
		require.Len(t, hour.Usage.ByProject, 1)
		assert.Equal(t, newKey, hour.Usage.ByProject[0].ProjectKey)
		assert.Equal(t, int64(30), hour.Usage.ByProject[0].OutputTokens)

		scoped := baseOpts
		scoped.ProjectKeys = []string{newKey}
		scopedDay, err := d.ExportReportingDay(ctx, scoped)
		require.NoError(t, err)
		assert.Equal(t, int64(30), scopedDay.Hours[12].Usage.Totals.OutputTokens)
	})
}

func TestReportingReconcilePreservesLaterAmbiguousTouch(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.ConfigureArtifactLocalMachine(ctx, testLocalInstallation))
	insertSession(t, d, "s", "app", func(s *Session) {
		s.Agent, s.Machine, s.Cwd = "codex", "local", "/workspace/app"
		s.StartedAt, s.EndedAt = new("2026-07-28T12:00:00Z"), new("2026-07-28T12:03:00Z")
	})
	resolvedObs := export.ProjectIdentityObservation{
		SessionID:        "s",
		Project:          "app",
		Machine:          "local",
		RootPath:         "/workspace/app",
		RepositoryPath:   "/workspace/app",
		GitRemote:        "https://example.com/org/app.git",
		RemoteResolution: export.ProjectResolutionResolved,
	}
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, resolvedObs))
	ambigObs := export.ProjectIdentityObservation{
		Project:              "app",
		Machine:              "local",
		RootPath:             "/workspace/app",
		RepositoryPath:       "/workspace/app",
		RemoteResolution:     export.ProjectResolutionAmbiguous,
		RemoteCandidateCount: 2,
	}
	require.NoError(t, d.ReplaceSessionMessages(ctx, "s", []Message{
		{SessionID: "s", Ordinal: 0, Role: "user", Timestamp: "2026-07-28T12:00:00Z"},
		{SessionID: "s", Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:01:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`), ToolCalls: []ToolCall{{ToolUseID: "a", ToolName: "Read", RepositoryTouches: repositoryTouchRefsWithRoot(t, d, resolvedObs)}}},
		{SessionID: "s", Ordinal: 2, Role: "user", Timestamp: "2026-07-28T12:02:00Z"},
		{SessionID: "s", Ordinal: 3, Role: "assistant", Timestamp: "2026-07-28T12:03:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":20}`), ToolCalls: []ToolCall{{ToolUseID: "b", ToolName: "Read", RepositoryTouches: repositoryTouchRefsWithRoot(t, d, ambigObs)}}},
	}))

	day, err := d.ExportReportingDay(ctx, ReportingExportOptions{
		Date:          time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC),
		Now:           time.Date(2026, 7, 29, 0, 0, 0, 0, time.UTC),
		SchemaVersion: export.ReportingTouchSchemaVersion,
		ByMachine:     true,
	})
	require.NoError(t, err)
	hour := day.Hours[12]

	tokensByResolution := map[export.ProjectResolution]int64{}
	for _, row := range hour.Usage.ByProject {
		entry := hour.Joint.Projects[row.ProjectKey]
		tokensByResolution[entry.Resolution] += row.OutputTokens
	}
	assert.Equal(t, int64(10), tokensByResolution[export.ProjectResolutionResolved])
	assert.Equal(t, int64(20), tokensByResolution[export.ProjectResolutionAmbiguous],
		"later ambiguous touch must not be overwritten by an earlier resolved remote")
}

func TestReportingLiveSnapshotRemoteChangePromotesStoredTouches(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.ConfigureArtifactLocalMachine(ctx, testLocalInstallation))
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	insertSession(t, d, "s", "repo", func(s *Session) {
		s.Agent, s.Machine, s.Cwd = "claude", "local", "/workspace/repo"
		s.StartedAt, s.EndedAt = new("2026-07-28T12:00:00Z"), new("2026-07-28T12:03:00Z")
	})
	oldObs := export.ProjectIdentityObservation{
		SessionID:        "s",
		Project:          "repo",
		Machine:          "local",
		RootPath:         "/workspace/repo",
		RepositoryPath:   "/workspace/repo",
		GitRemote:        "https://example.com/org/old-name.git",
		GitRemoteName:    "origin",
		RemoteResolution: export.ProjectResolutionResolved,
		ObservedAt:       now,
	}
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, oldObs))
	require.NoError(t, d.ReplaceSessionMessages(ctx, "s", []Message{
		{SessionID: "s", Ordinal: 0, Role: "user", Timestamp: "2026-07-28T12:00:00Z"},
		{SessionID: "s", Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:01:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`), ToolCalls: []ToolCall{{ToolUseID: "a", ToolName: "Read", RepositoryTouches: repositoryTouchRefsWithRoot(t, d, oldObs)}}},
		{SessionID: "s", Ordinal: 2, Role: "user", Timestamp: "2026-07-28T12:02:00Z"},
		{SessionID: "s", Ordinal: 3, Role: "assistant", Timestamp: "2026-07-28T12:03:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":20}`)},
	}))

	// Simulate an incremental update without new tool calls after the checkout's remote changed.
	newObs := oldObs
	newObs.GitRemote = "https://example.com/org/new-name.git"
	newObs.ObservedAt = now.Add(time.Hour)
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, newObs))

	day, err := d.ExportReportingDay(ctx, ReportingExportOptions{
		Date:          time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC),
		Now:           time.Date(2026, 7, 29, 0, 0, 0, 0, time.UTC),
		SchemaVersion: export.ReportingTouchSchemaVersion,
		ByMachine:     true,
	})
	require.NoError(t, err)
	hour := day.Hours[12]
	require.Len(t, hour.Joint.Projects, 1)
	var newKey string
	for key, entry := range hour.Joint.Projects {
		newKey = key
		require.NotNil(t, entry.Identity)
		assert.Equal(t, "example.com/org/new-name", entry.Identity.NormalizedRemote)
	}
	require.Len(t, hour.Usage.ByProject, 1)
	assert.Equal(t, newKey, hour.Usage.ByProject[0].ProjectKey)
	assert.Equal(t, int64(30), hour.Usage.ByProject[0].OutputTokens)
}

func TestLiveSnapshotRemoteChangePreservesTouchLabelAndAncestorRootKeys(t *testing.T) {
	ctx := t.Context()
	d := testDB(t)
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	parentObs := export.ProjectIdentityObservation{
		Project:              "parent-repo",
		Machine:              "local",
		RootPath:             "/workspace/parent",
		RepositoryPath:       "/workspace/parent",
		WorktreeRelationship: export.WorktreeMain,
		GitRemote:            "https://example.com/org/parent.git",
		GitRemoteName:        "origin",
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           now,
	}
	parentTouches := repositoryTouchRefsWithRoot(t, d, parentObs)
	require.Len(t, parentTouches, 1)
	parentTouch := parentTouches[0]
	parentRootKey := parentTouch.Identity.RootKey
	require.NotEmpty(t, parentRootKey)

	childObsOld := export.ProjectIdentityObservation{
		SessionID:            "nested-live",
		Project:              "child-repo",
		Machine:              "local",
		RootPath:             "/workspace/parent/child",
		RepositoryPath:       "/workspace/parent/child",
		WorktreeRelationship: export.WorktreeMain,
		GitRemote:            "https://example.com/org/child-old.git",
		GitRemoteName:        "origin",
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           now,
	}
	childTouches := repositoryTouchRefsWithRoot(t, d, childObsOld)
	require.Len(t, childTouches, 1)
	childTouch := childTouches[0]
	// Use a touch label distinct from both the observation project ("child-repo")
	// and the manual session assignment ("manual_override") to prove the stored
	// touch label survives live remote promotion.
	childTouch.DisplayLabel = "captured-child-label"
	childTouch.LocalAncestorRootKeys = []string{parentRootKey}

	// Manually assign session to an override project that differs from the touched repository label.
	require.NoError(t, d.UpsertSession(ctx, Session{
		ID: "nested-live", Project: "child-repo", Machine: "local",
		Agent: "claude", Cwd: "/workspace/parent/child",
		StartedAt: Ptr("2026-07-28T12:00:00Z"),
		EndedAt:   Ptr("2026-07-28T12:05:00Z"),
	}))
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, childObsOld))
	require.NoError(t, d.ReplaceSessionMessages(ctx, "nested-live", []Message{
		{
			SessionID: "nested-live", Ordinal: 0, Role: "assistant",
			Timestamp: "2026-07-28T12:01:00Z", Model: "claude-sonnet-4", OutputTokens: 10,
			ToolCalls: []ToolCall{{
				ToolName: "Edit", Category: "Edit", ToolUseID: "tu-1", CallIndex: 0,
				RepositoryTouches: []export.ProjectReference{childTouch},
			}},
		},
	}))
	_, err := d.AssignSessionProject(ctx, "nested-live", "manual_override")
	require.NoError(t, err)

	// Live checkout remote changes from child-old to child-new.
	childObsNew := childObsOld
	childObsNew.GitRemote = "https://example.com/org/child-new.git"
	childObsNew.ObservedAt = now.Add(time.Hour)
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, childObsNew))

	var rawTouches string
	require.NoError(t, d.getReader().QueryRowContext(ctx,
		`SELECT repository_touches FROM tool_calls WHERE session_id = 'nested-live'`,
	).Scan(&rawTouches))
	stored, err := decodeRepositoryTouches(rawTouches)
	require.NoError(t, err)
	require.Len(t, stored, 1)
	require.NotNil(t, stored[0].Identity)
	assert.Equal(t, "example.com/org/child-new", stored[0].Identity.NormalizedRemote)
	assert.Equal(t, "captured-child-label", stored[0].DisplayLabel,
		"live remote promotion must preserve the stored touch label")
	assert.Equal(t, []string{parentRootKey}, stored[0].LocalAncestorRootKeys,
		"saved LocalAncestorRootKeys must be preserved across live remote promotion")

	// Verify MergeRepositoryTouchEvidence still rejects the parent repo when nested .git disappears.
	merged := MergeRepositoryTouchEvidence(stored, []export.ProjectReference{parentTouch})
	require.Len(t, merged, 1)
	assert.Equal(t, "example.com/org/child-new", merged[0].Identity.NormalizedRemote)
}

func TestReportingReconcileUnifiesWorktreeAndRepoRootTouches(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.ConfigureArtifactLocalMachine(ctx, testLocalInstallation))
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	insertSession(t, d, "wt-codex", "old-repo", func(s *Session) {
		s.Agent, s.Machine, s.Cwd = "codex", "local", "/workspace/old-repo/.claude/worktrees/feat"
		s.StartedAt, s.EndedAt = new("2026-07-28T12:00:00Z"), new("2026-07-28T12:05:00Z")
	})
	snapObs := export.ProjectIdentityObservation{
		SessionID:            "wt-codex",
		Project:              "old-repo",
		Machine:              "local",
		RootPath:             "/workspace/old-repo/.claude/worktrees/feat",
		RepositoryPath:       "/workspace/old-repo",
		WorktreeRelationship: export.WorktreeLinked,
		GitRemote:            "https://example.com/org/old-repo.git",
		SourceRecorded:       true,
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           now,
	}
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, snapObs))

	wtOldTouch := repositoryTouchRefsWithRoot(t, d, export.ProjectIdentityObservation{
		Project:              "old-repo",
		Machine:              "local",
		RootPath:             "/workspace/old-repo/.claude/worktrees/feat",
		RepositoryPath:       "/workspace/old-repo",
		WorktreeRelationship: export.WorktreeLinked,
		GitRemote:            "https://example.com/org/old-repo.git",
		GitRemoteName:        "origin",
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           now,
	})
	repoNewTouch := repositoryTouchRefsWithRoot(t, d, export.ProjectIdentityObservation{
		Project:              "new-repo",
		Machine:              "local",
		RootPath:             "/workspace/old-repo",
		RepositoryPath:       "/workspace/old-repo",
		WorktreeRelationship: export.WorktreeMain,
		GitRemote:            "https://example.com/org/new-repo.git",
		GitRemoteName:        "origin",
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           now.Add(time.Hour),
	})

	require.NoError(t, d.ReplaceSessionMessages(ctx, "wt-codex", []Message{
		{SessionID: "wt-codex", Ordinal: 0, Role: "user", Timestamp: "2026-07-28T12:00:00Z"},
		{SessionID: "wt-codex", Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:01:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`), ToolCalls: []ToolCall{{ToolUseID: "t1", ToolName: "Read", RepositoryTouches: wtOldTouch}}},
		{SessionID: "wt-codex", Ordinal: 2, Role: "user", Timestamp: "2026-07-28T12:02:00Z"},
		{SessionID: "wt-codex", Ordinal: 3, Role: "assistant", Timestamp: "2026-07-28T12:03:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":20}`), ToolCalls: []ToolCall{{ToolUseID: "t2", ToolName: "Read", RepositoryTouches: repoNewTouch}}},
		{SessionID: "wt-codex", Ordinal: 4, Role: "user", Timestamp: "2026-07-28T12:04:00Z"},
		{SessionID: "wt-codex", Ordinal: 5, Role: "assistant", Timestamp: "2026-07-28T12:05:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":30}`)},
	}))

	day, err := d.ExportReportingDay(ctx, ReportingExportOptions{
		Date:          time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC),
		Now:           time.Date(2026, 7, 29, 0, 0, 0, 0, time.UTC),
		SchemaVersion: export.ReportingTouchSchemaVersion,
		ByMachine:     true,
	})
	require.NoError(t, err)
	hour := day.Hours[12]
	require.Len(t, hour.Joint.Projects, 1, "worktree-root touch, repo-root touch, and untouched reply must unify")
	for _, entry := range hour.Joint.Projects {
		require.NotNil(t, entry.Identity)
		assert.Equal(t, "example.com/org/new-repo", entry.Identity.NormalizedRemote)
	}
	require.Len(t, hour.Usage.ByProject, 1)
	assert.Equal(t, int64(60), hour.Usage.ByProject[0].OutputTokens)
}
