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
	require.Len(t, keys, 1, "touches that keep no local identity share one ambiguous group")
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
	// Ambiguous touches keep no local identity, so only a remote can narrow the scope.
	for key, entry := range day.Hours[12].Joint.Projects {
		if entry.Resolution == export.ProjectResolutionResolved && entry.DisplayLabel == "other" {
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
	obs := export.ProjectIdentityObservation{SessionID: "s", Project: "private-folder", Machine: "local", RootPath: "/workspace/private-folder", RepositoryPath: "/workspace/private-folder", PathExact: true}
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
	// The touch is withheld, so it joins no resolved folder of its own.
	var resolved int
	for _, entry := range day.Hours[12].Joint.Projects {
		if entry.Resolution == export.ProjectResolutionResolved {
			resolved++
		}
	}
	assert.Equal(t, 1, resolved)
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

func TestReportingHourlyCatalogWithholdsTouchedCheckout(t *testing.T) {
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
			// A stored local touch names a checkout found on this machine, not
			// the folder the call ran in, so no hour reports it as resolved.
			for _, hour := range []int{12, 13} {
				for _, entry := range day.Hours[hour].Joint.Projects {
					assert.Nil(t, entry.Identity, hour)
					assert.NotEqual(t, export.ProjectResolutionResolved, entry.Resolution, hour)
				}
			}
		})
	}
}

func TestReportingHourlyCatalogKeepsSessionRootWhenTouchesAreWithheld(t *testing.T) {
	for _, fallback := range []bool{false, true} {
		t.Run(fmt.Sprintf("fallback=%t", fallback), func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			require.NoError(t, d.ConfigureArtifactLocalMachine(ctx, testLocalInstallation))
			main := export.ProjectIdentityObservation{Project: "app", Machine: "local", RootPath: "/workspace/main", RepositoryPath: "/workspace/main", WorktreeRootPath: "/workspace/main", WorktreeRelationship: export.WorktreeMain, PathExact: true}
			linked := export.ProjectIdentityObservation{Project: "app", Machine: "local", RootPath: "/workspace/linked", RepositoryPath: "/workspace/main", WorktreeRootPath: "/workspace/linked", WorktreeRelationship: export.WorktreeLinked, PathExact: true}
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
					assert.NotEmpty(t, entry.Identity.RootKey, "nothing disagrees with the session's own folder")
				}
			}
			// Only a session's own folder can resolve; its touches stay unknown.
			assert.Equal(t, fallback, found)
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
		PathExact:        true,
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
		PathExact:            true,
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
					RootPath: "/workspace/app", RepositoryPath: "/workspace/app", PathExact: true,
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

func TestReportingReadOnlyTouchesDoNotOverrideUnverifiedSessionFolder(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.ConfigureArtifactLocalMachine(ctx, testLocalInstallation))
	insertSession(t, d, "s", "app", func(s *Session) {
		s.Agent, s.Machine, s.Cwd = "claude", "local", "/workspace/app"
		s.StartedAt, s.EndedAt = new("2026-07-28T12:00:00Z"), new("2026-07-28T12:03:00Z")
	})
	// A no-remote session whose folder was never verified: PathExact stays false.
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID: "s", Project: "app", Machine: "local",
		RootPath: "/workspace/app", RepositoryPath: "/workspace/app",
	}))
	libObs := export.ProjectIdentityObservation{Project: "lib", Machine: "local", RootPath: "/workspace/lib", GitRemote: "https://example.com/lib.git"}
	docsObs := export.ProjectIdentityObservation{Project: "docs", Machine: "local", RootPath: "/workspace/docs", GitRemote: "https://example.com/docs.git"}
	require.NoError(t, d.ReplaceSessionMessages(ctx, "s", []Message{
		{SessionID: "s", Ordinal: 0, Role: "user", Timestamp: "2026-07-28T12:00:00Z"},
		{SessionID: "s", Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:01:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`), ToolCalls: []ToolCall{
			{ToolUseID: "r1", ToolName: "Grep", Category: "Grep", RepositoryTouches: repositoryTouchRefs(t, d, libObs)},
			{ToolUseID: "r2", ToolName: "Glob", Category: "Glob", RepositoryTouches: repositoryTouchRefs(t, d, docsObs)},
		}},
	}))

	date := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
	day, err := d.ExportReportingDay(ctx, ReportingExportOptions{Date: date, Now: date.Add(24 * time.Hour), SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true})
	require.NoError(t, err)
	gotTokens := map[string]int64{}
	for _, row := range day.Hours[12].Usage.ByProject {
		gotTokens[row.Project] += row.OutputTokens
	}
	assert.Equal(t, map[string]int64{"app": 10}, gotTokens,
		"read-only lookups must not take over a session whose folder is withheld")
	encoded, err := json.Marshal(day)
	require.NoError(t, err)
	assert.NotContains(t, string(encoded), "/workspace/app")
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
	refs := repositoryTouchRefs(t, d, observations...)
	for i, obs := range observations {
		if refs[i].Identity != nil && refs[i].Identity.Kind == export.ProjectKindGitRemote {
			if original := export.ResolveProjectReferenceFromObservation(obs, scope); original.Identity != nil {
				refs[i].Identity.RootKey = original.Identity.RootKey
			}
		}
	}
	return refs
}

func seedTouchSession(t *testing.T, d *DB, id, agent, project, cwd string, snap export.ProjectIdentityObservation, turns [][]export.ProjectReference) {
	t.Helper()
	ctx := t.Context()
	insertSession(t, d, id, project, func(s *Session) {
		s.Agent, s.Machine, s.Cwd = agent, "local", cwd
		s.StartedAt, s.EndedAt = new("2026-07-28T12:00:00Z"), new("2026-07-28T12:05:00Z")
	})
	snap.SessionID, snap.Machine = id, "local"
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, snap))
	msgs := make([]Message, 0, len(turns)*2)
	for i, touches := range turns {
		uOrd, aOrd := i*2, i*2+1
		uTS := fmt.Sprintf("2026-07-28T12:%02d:00Z", uOrd)
		aTS := fmt.Sprintf("2026-07-28T12:%02d:00Z", aOrd)
		msgs = append(msgs, Message{SessionID: id, Ordinal: uOrd, Role: "user", Timestamp: uTS})
		m := Message{
			SessionID: id, Ordinal: aOrd, Role: "assistant", Timestamp: aTS,
			Model: "model-a", TokenUsage: jsontext.Value(fmt.Sprintf(`{"output_tokens":%d}`, (i+1)*10)),
		}
		if len(touches) > 0 {
			m.ToolCalls = []ToolCall{{ToolUseID: fmt.Sprintf("t%d", i), ToolName: "Edit", Category: "Edit", RepositoryTouches: touches}}
		}
		msgs = append(msgs, m)
	}
	require.NoError(t, d.ReplaceSessionMessages(ctx, id, msgs))
}

// A saved touch's root key cannot say its checkout is the session's, so a
// renamed remote does not pull touches onto the session's remote or back.
func TestReportingRemoteTouchesKeepTheirOwnRemote(t *testing.T) {
	date := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
	baseOpts := ReportingExportOptions{
		Date: date, Now: date.Add(24 * time.Hour),
		SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true,
	}
	obs := func(project, root, repo, remote string, rel export.WorktreeRelationship, recorded bool) export.ProjectIdentityObservation {
		return export.ProjectIdentityObservation{
			Project: project, Machine: "local", RootPath: root, RepositoryPath: repo,
			WorktreeRelationship: rel, GitRemote: remote, SourceRecorded: recorded,
			RemoteResolution: export.ProjectResolutionResolved, PathExact: true,
		}
	}

	cases := []struct {
		name           string
		agent, project string
		cwd            string
		snap           export.ProjectIdentityObservation
		touchObs       []export.ProjectIdentityObservation // nil entry => untouched reply
		wantRemotes    map[string]int64
		checkOldScoped bool
	}{
		{
			name: "same checkout root", agent: "codex", project: "old-name", cwd: "/workspace/repo",
			snap:           obs("old-name", "/workspace/repo", "/workspace/repo", "https://example.com/org/old-name.git", export.WorktreeMain, false),
			touchObs:       []export.ProjectIdentityObservation{obs("new-name", "/workspace/repo", "/workspace/repo", "https://example.com/org/new-name.git", export.WorktreeMain, false), {}},
			wantRemotes:    map[string]int64{"example.com/org/new-name": 10, "example.com/org/old-name": 20},
			checkOldScoped: true,
		},
		{
			name: "linked worktree snapshot with main checkout touch", agent: "claude", project: "old-name", cwd: "/workspace/repo/.claude/worktrees/wt-1",
			snap:        obs("old-name", "/workspace/repo/.claude/worktrees/wt-1", "/workspace/repo", "https://example.com/org/old-name.git", export.WorktreeLinked, false),
			touchObs:    []export.ProjectIdentityObservation{obs("new-name", "/workspace/repo", "/workspace/repo", "https://example.com/org/new-name.git", export.WorktreeMain, false), {}},
			wantRemotes: map[string]int64{"example.com/org/new-name": 10, "example.com/org/old-name": 20},
		},
		{
			name: "unrelated repository touch preserves starting project", agent: "codex", project: "app", cwd: "/workspace/app",
			snap:        obs("app", "/workspace/app", "/workspace/app", "https://example.com/org/app.git", export.WorktreeMain, false),
			touchObs:    []export.ProjectIdentityObservation{obs("other", "/workspace/other", "/workspace/other", "https://example.com/org/other.git", export.WorktreeMain, false), {}},
			wantRemotes: map[string]int64{"example.com/org/other": 10, "example.com/org/app": 20},
		},
		{
			name: "snapshot already on the new remote", agent: "claude", project: "old-name", cwd: "/workspace/repo",
			snap:        obs("old-name", "/workspace/repo", "/workspace/repo", "https://example.com/org/new-name.git", export.WorktreeMain, false),
			touchObs:    []export.ProjectIdentityObservation{obs("new-name", "/workspace/repo", "/workspace/repo", "https://example.com/org/new-name.git", export.WorktreeMain, false), {}},
			wantRemotes: map[string]int64{"example.com/org/new-name": 30},
		},
		{
			name: "worktree touch, repo-root touch, and untouched reply keep their own remotes", agent: "codex", project: "old-repo", cwd: "/workspace/old-repo/.claude/worktrees/feat",
			snap: obs("old-repo", "/workspace/old-repo/.claude/worktrees/feat", "/workspace/old-repo", "https://example.com/org/old-repo.git", export.WorktreeLinked, true),
			touchObs: []export.ProjectIdentityObservation{
				obs("old-repo", "/workspace/old-repo/.claude/worktrees/feat", "/workspace/old-repo", "https://example.com/org/old-repo.git", export.WorktreeLinked, false),
				obs("new-repo", "/workspace/old-repo", "/workspace/old-repo", "https://example.com/org/new-repo.git", export.WorktreeMain, false),
				{},
			},
			wantRemotes: map[string]int64{"example.com/org/old-repo": 40, "example.com/org/new-repo": 20},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			require.NoError(t, d.ConfigureArtifactLocalMachine(ctx, testLocalInstallation))
			turns := make([][]export.ProjectReference, len(tc.touchObs))
			for i, o := range tc.touchObs {
				if o.Project != "" {
					turns[i] = repositoryTouchRefsWithRoot(t, d, o)
				}
			}
			seedTouchSession(t, d, "s", tc.agent, tc.project, tc.cwd, tc.snap, turns)

			day, err := d.ExportReportingDay(ctx, baseOpts)
			require.NoError(t, err)
			hour := day.Hours[12]
			got := map[string]int64{}
			var newKey string
			for _, row := range hour.Usage.ByProject {
				entry := hour.Joint.Projects[row.ProjectKey]
				require.NotNil(t, entry.Identity)
				got[entry.Identity.NormalizedRemote] += row.OutputTokens
				if entry.Identity.NormalizedRemote == "example.com/org/new-name" {
					newKey = row.ProjectKey
				}
			}
			remotes := map[string]bool{}
			for _, entry := range hour.Joint.Projects {
				if entry.Identity != nil {
					remotes[entry.Identity.NormalizedRemote] = true
				}
			}
			assert.Len(t, remotes, len(tc.wantRemotes))
			assert.Equal(t, tc.wantRemotes, got)

			if tc.checkOldScoped {
				scopedNew := baseOpts
				scopedNew.ProjectKeys = []string{newKey}
				newDay, err := d.ExportReportingDay(ctx, scopedNew)
				require.NoError(t, err)
				assert.Equal(t, int64(10), newDay.Hours[12].Usage.Totals.OutputTokens)

				scope, err := d.RepositoryTouchScope(ctx)
				require.NoError(t, err)
				oldRef := export.ResolveProjectReferenceFromObservation(tc.snap, scope)
				scopedOld := baseOpts
				scopedOld.ProjectKeys = []string{oldRef.ProjectKey + "/resolved/" + oldRef.Identity.Key}
				oldDay, err := d.ExportReportingDay(ctx, scopedOld)
				require.NoError(t, err)
				assert.Equal(t, int64(20), oldDay.Hours[12].Usage.Totals.OutputTokens)
			}
		})
	}
}

func TestReportingReconcilePreservesLaterAmbiguousTouch(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.ConfigureArtifactLocalMachine(ctx, testLocalInstallation))
	resolvedObs := export.ProjectIdentityObservation{
		Project: "app", Machine: "local", RootPath: "/workspace/app", RepositoryPath: "/workspace/app",
		GitRemote: "https://example.com/org/app.git", RemoteResolution: export.ProjectResolutionResolved,
	}
	ambigObs := export.ProjectIdentityObservation{
		Project: "app", Machine: "local", RootPath: "/workspace/app", RepositoryPath: "/workspace/app",
		RemoteResolution: export.ProjectResolutionAmbiguous, RemoteCandidateCount: 2,
	}
	seedTouchSession(t, d, "s", "codex", "app", "/workspace/app", resolvedObs, [][]export.ProjectReference{
		repositoryTouchRefsWithRoot(t, d, resolvedObs),
		repositoryTouchRefsWithRoot(t, d, ambigObs),
	})

	day, err := d.ExportReportingDay(ctx, ReportingExportOptions{
		Date: time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC), Now: time.Date(2026, 7, 29, 0, 0, 0, 0, time.UTC),
		SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true,
	})
	require.NoError(t, err)
	tokensByRes := map[export.ProjectResolution]int64{}
	for _, row := range day.Hours[12].Usage.ByProject {
		tokensByRes[day.Hours[12].Joint.Projects[row.ProjectKey].Resolution] += row.OutputTokens
	}
	assert.Equal(t, int64(10), tokensByRes[export.ProjectResolutionResolved])
	assert.Equal(t, int64(20), tokensByRes[export.ProjectResolutionAmbiguous])
}

func TestReportingLiveSnapshotRemoteChangeLeavesStoredTouches(t *testing.T) {
	ctx := t.Context()
	d := testDB(t)
	require.NoError(t, d.ConfigureArtifactLocalMachine(ctx, testLocalInstallation))
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	parentObs := export.ProjectIdentityObservation{
		Project: "parent-repo", Machine: "local", RootPath: "/workspace/parent", RepositoryPath: "/workspace/parent",
		WorktreeRelationship: export.WorktreeMain, GitRemote: "https://example.com/org/parent.git",
		GitRemoteName: "origin", RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
	}
	parentTouch := repositoryTouchRefsWithRoot(t, d, parentObs)[0]
	parentRootKey := parentTouch.Identity.RootKey

	childOld := export.ProjectIdentityObservation{
		SessionID: "nested-live", Project: "child-repo", Machine: "local",
		RootPath: "/workspace/parent/child", RepositoryPath: "/workspace/parent/child",
		WorktreeRelationship: export.WorktreeMain, GitRemote: "https://example.com/org/child-old.git",
		GitRemoteName: "origin", RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now, PathExact: true,
	}
	childTouch := repositoryTouchRefsWithRoot(t, d, childOld)[0]
	childTouch.DisplayLabel = "captured-child-label"
	childTouch.LocalAncestorRootKeys = []string{parentRootKey}

	seedTouchSession(t, d, "nested-live", "claude", "child-repo", "/workspace/parent/child", childOld, [][]export.ProjectReference{
		{childTouch}, nil,
	})
	_, err := d.AssignSessionProject(ctx, "nested-live", "manual_override")
	require.NoError(t, err)

	// A live remote update leaves stored touches alone: their root keys cannot
	// say the touch belongs to this checkout.
	childNew := childOld
	childNew.GitRemote = "https://example.com/org/child-new.git"
	childNew.ObservedAt = now.Add(time.Hour)
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, childNew))

	var rawTouches string
	require.NoError(t, d.getReader().QueryRowContext(ctx,
		`SELECT repository_touches FROM tool_calls WHERE session_id = 'nested-live'`,
	).Scan(&rawTouches))
	stored, err := decodeRepositoryTouches(rawTouches)
	require.NoError(t, err)
	require.Len(t, stored, 1)
	assert.Equal(t, "example.com/org/child-old", stored[0].Identity.NormalizedRemote)
	assert.Equal(t, "captured-child-label", stored[0].DisplayLabel)
	assert.Equal(t, []string{parentRootKey}, stored[0].LocalAncestorRootKeys)

	// MergeRepositoryTouchEvidence still rejects parent repo if nested .git disappears.
	merged := MergeRepositoryTouchEvidence(stored, []export.ProjectReference{parentTouch})
	require.Len(t, merged, 1)
	assert.Equal(t, "example.com/org/child-old", merged[0].Identity.NormalizedRemote)

	// The touched reply reports the touch's own remote; the untouched reply follows the session.
	_, err = d.ClearSessionProjectAssignment(ctx, "nested-live")
	require.NoError(t, err)
	day, err := d.ExportReportingDay(ctx, ReportingExportOptions{
		Date: time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC), Now: time.Date(2026, 7, 29, 0, 0, 0, 0, time.UTC),
		SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true,
	})
	require.NoError(t, err)
	hour := day.Hours[12]
	got := map[string]int64{}
	for _, row := range hour.Usage.ByProject {
		got[hour.Joint.Projects[row.ProjectKey].Identity.NormalizedRemote] += row.OutputTokens
	}
	assert.Equal(t, map[string]int64{"example.com/org/child-old": 10, "example.com/org/child-new": 20}, got)
}

func TestReportingReadOnlyUnchangedRemotePreservesExplicitProjectLabel(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.ConfigureArtifactLocalMachine(ctx, testLocalInstallation))

	insertSession(t, d, "codex-read", "custom-label", func(s *Session) {
		s.Agent, s.Machine, s.Cwd = "codex", "local", "/workspace/repo"
		s.StartedAt, s.EndedAt = new("2026-07-28T12:00:00Z"), new("2026-07-28T12:04:00Z")
	})
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID: "codex-read", Project: "custom-label", Machine: "local",
		RootPath: "/workspace/repo", RepositoryPath: "/workspace/repo",
		WorktreeRelationship: export.WorktreeMain, GitRemote: "https://example.com/org/repo.git",
		SourceRecorded: true, RemoteResolution: export.ProjectResolutionResolved,
	}))
	readTouch := repositoryTouchRefsWithRoot(t, d, export.ProjectIdentityObservation{
		Project: "repo", Machine: "local", RootPath: "/workspace/repo", RepositoryPath: "/workspace/repo",
		WorktreeRelationship: export.WorktreeMain, GitRemote: "https://example.com/org/repo.git",
		RemoteResolution: export.ProjectResolutionResolved,
	})
	require.NoError(t, d.ReplaceSessionMessages(ctx, "codex-read", []Message{
		{SessionID: "codex-read", Ordinal: 0, Role: "user", Timestamp: "2026-07-28T12:00:00Z"},
		{
			SessionID: "codex-read", Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:01:00Z",
			Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`),
			ToolCalls: []ToolCall{{ToolUseID: "r1", ToolName: "Read", Category: "Read", RepositoryTouches: readTouch}},
		},
		{SessionID: "codex-read", Ordinal: 2, Role: "user", Timestamp: "2026-07-28T12:02:00Z"},
		{
			SessionID: "codex-read", Ordinal: 3, Role: "assistant", Timestamp: "2026-07-28T12:03:00Z",
			Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":20}`),
		},
	}))

	day, err := d.ExportReportingDay(ctx, ReportingExportOptions{
		Date: time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC), Now: time.Date(2026, 7, 29, 0, 0, 0, 0, time.UTC),
		SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true,
	})
	require.NoError(t, err)
	hour := day.Hours[12]
	require.Len(t, hour.Usage.ByProject, 1)
	assert.Equal(t, int64(30), hour.Usage.ByProject[0].OutputTokens)
	assert.Equal(t, "custom-label", hour.Joint.Projects[hour.Usage.ByProject[0].ProjectKey].DisplayLabel)
}

// An archive upgraded from a build that folded `/work/a\b` into `/work/a/b`
// holds touches whose saved key cannot say which folder produced it.
func TestReportingWithholdsStoredLocalTouchEvidence(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.ConfigureArtifactLocalMachine(ctx, testLocalInstallation))
	insertSession(t, d, "s", "notes", func(s *Session) {
		s.Agent, s.Machine = "claude", "local"
		s.StartedAt, s.EndedAt = new("2026-07-28T12:00:00Z"), new("2026-07-28T12:05:00Z")
	})
	legacy := repositoryTouchRefs(t, d, export.ProjectIdentityObservation{Project: "b", Machine: "local", RootPath: "/work/a/b"})
	exact := repositoryTouchRefs(t, d, export.ProjectIdentityObservation{Project: "c", Machine: "local", RootPath: "/work/c"})
	remote := repositoryTouchRefsWithRoot(t, d, export.ProjectIdentityObservation{Project: "lib", Machine: "local", RootPath: "/work/lib", GitRemote: "https://example.com/lib.git"})
	edit := func(id string, refs []export.ProjectReference) []ToolCall {
		return []ToolCall{{ToolUseID: id, ToolName: "Edit", Category: "Edit", RepositoryTouches: refs}}
	}
	require.NoError(t, d.ReplaceSessionMessages(ctx, "s", []Message{
		{SessionID: "s", Ordinal: 0, Role: "user", Timestamp: "2026-07-28T12:00:00Z"},
		{SessionID: "s", Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:01:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`), ToolCalls: edit("legacy", legacy)},
		{SessionID: "s", Ordinal: 2, Role: "user", SourceSubtype: "queued_command", Timestamp: "2026-07-28T12:02:00Z"},
		{SessionID: "s", Ordinal: 3, Role: "assistant", Timestamp: "2026-07-28T12:03:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":20}`), ToolCalls: edit("exact", exact)},
		{SessionID: "s", Ordinal: 4, Role: "user", SourceSubtype: "queued_command", Timestamp: "2026-07-28T12:04:00Z"},
		{SessionID: "s", Ordinal: 5, Role: "assistant", Timestamp: "2026-07-28T12:04:30Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":40}`), ToolCalls: edit("remote", remote)},
	}))
	var raw string
	date := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
	export8 := func(keys ...string) export.ReportingHour {
		day, err := d.ExportReportingDay(ctx, ReportingExportOptions{Date: date, Now: date.Add(24 * time.Hour), SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true, ProjectKeys: keys})
		require.NoError(t, err)
		return day.Hours[12]
	}
	hour := export8()
	assert.Equal(t, int64(70), hour.Usage.Totals.OutputTokens, "usage survives")
	encoded, err := json.Marshal(hour)
	require.NoError(t, err)
	assert.NotContains(t, string(encoded), legacy[0].Identity.RootKey, "a saved key that may belong to either folder is not exported")
	assert.NotContains(t, string(encoded), legacy[0].Identity.Key)
	assert.NotContains(t, string(encoded), exact[0].Identity.Key, "no stored local key is evidence of the folder a call ran in")
	assert.Contains(t, string(encoded), "example.com/lib", "a supported remote stays resolved")
	assert.NotContains(t, string(encoded), remote[0].Identity.RootKey, "a remote touch drops its local root key")

	// The folder at the collapsed spelling appears later and owns the key.
	insertSession(t, d, "sibling", "b", func(s *Session) {
		s.Agent, s.Machine, s.Cwd = "claude", "local", "/work/a/b"
		s.StartedAt, s.EndedAt = new("2026-07-28T12:00:00Z"), new("2026-07-28T12:05:00Z")
	})
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID: "sibling", Project: "b", Machine: "local", RootPath: "/work/a/b", RepositoryPath: "/work/a/b", PathExact: true,
	}))
	require.NoError(t, d.ReplaceSessionMessages(ctx, "sibling", []Message{
		{SessionID: "sibling", Ordinal: 0, Role: "user", Timestamp: "2026-07-28T12:00:00Z"},
		{SessionID: "sibling", Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:01:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":5}`)},
	}))
	hour = export8()
	var siblingKey string
	for key, entry := range hour.Joint.Projects {
		if entry.Identity != nil && entry.Identity.Key == legacy[0].Identity.Key {
			siblingKey = key
		}
	}
	require.NotEmpty(t, siblingKey)
	assert.Equal(t, int64(75), hour.Usage.Totals.OutputTokens)
	for _, row := range hour.Usage.ByProject {
		if row.ProjectKey == siblingKey {
			assert.Equal(t, int64(5), row.OutputTokens, "the folded touch is not charged to the sibling folder")
		}
	}
	assert.Equal(t, int64(5), export8(siblingKey).Usage.Totals.OutputTokens, "a filter on the sibling folder gets only its own usage")

	require.NoError(t, d.getWriter().QueryRow(ctx, `SELECT repository_touches FROM tool_calls WHERE tool_use_id='legacy'`).Scan(&raw))
	assert.Contains(t, raw, legacy[0].Identity.RootKey, "the stored touch stays intact")
	artifact, err := decodeArtifactRepositoryTouches(raw)
	require.NoError(t, err)
	require.Len(t, artifact, 1)
	assert.Nil(t, artifact[0].Identity, "artifact and conversation exports withhold the unproven key")
	assert.Equal(t, export.ProjectResolutionUnknown, artifact[0].Resolution)
}

// A saved local key that may stand for either spelling of a folder must not
// pick up the remote of whichever checkout is live today.
func TestLegacyLocalTouchIsNotPromotedToARemote(t *testing.T) {
	legacy := export.ProjectReference{
		DisplayLabel: export.LocalRepositoryLabel, Resolution: export.ProjectResolutionResolved,
		Identity: &export.ProjectIdentity{Kind: export.ProjectKindMachineRoot, Key: "local", RootKey: "root"},
	}
	fresh := export.ProjectReference{
		DisplayLabel: "lib", Resolution: export.ProjectResolutionResolved,
		Identity: &export.ProjectIdentity{Kind: export.ProjectKindGitRemote, Key: "remote", RootKey: "root", NormalizedRemote: "example.com/lib"},
	}
	saved := []export.ProjectReference{legacy}
	assert.False(t, promoteRepositoryTouchReferences(saved, []export.ProjectReference{fresh}, true, false, ""))
	assert.Equal(t, export.ProjectKindMachineRoot, saved[0].Identity.Kind)
}

// Two deleted folders whose spellings collapsed to one key, each with its own
// remote: a saved key cannot say the older touch belongs to the newer remote.
func TestReportingCollapsedRemoteTouchKeysDoNotReconcile(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.ConfigureArtifactLocalMachine(ctx, testLocalInstallation))
	insertSession(t, d, "s", "notes", func(s *Session) {
		s.Agent, s.Machine = "claude", "local"
		s.StartedAt, s.EndedAt = new("2026-07-28T12:00:00Z"), new("2026-07-28T12:05:00Z")
	})
	first := repositoryTouchRefsWithRoot(t, d, export.ProjectIdentityObservation{Project: "x", Machine: "local", RootPath: `/work/a\b`, GitRemote: "https://example.com/team/x.git"})
	second := repositoryTouchRefsWithRoot(t, d, export.ProjectIdentityObservation{Project: "y", Machine: "local", RootPath: "/work/a/b", GitRemote: "https://example.com/team/y.git"})
	// Builds that folded the spellings saved the same root key for both.
	first[0].Identity.RootKey, first[0].LocalAncestorRootKeys = second[0].Identity.RootKey, []string{"r1:ancestor"}
	require.NoError(t, d.ReplaceSessionMessages(ctx, "s", []Message{
		{SessionID: "s", Ordinal: 0, Role: "user", Timestamp: "2026-07-28T12:00:00Z"},
		{SessionID: "s", Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:01:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`), ToolCalls: []ToolCall{{ToolUseID: "x", ToolName: "Edit", Category: "Edit", RepositoryTouches: first}}},
		{SessionID: "s", Ordinal: 2, Role: "user", SourceSubtype: "queued_command", Timestamp: "2026-07-28T12:02:00Z"},
		{SessionID: "s", Ordinal: 3, Role: "assistant", Timestamp: "2026-07-28T12:03:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":20}`), ToolCalls: []ToolCall{{ToolUseID: "y", ToolName: "Edit", Category: "Edit", RepositoryTouches: second}}},
	}))
	date := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
	day, err := d.ExportReportingDay(ctx, ReportingExportOptions{Date: date, Now: date.Add(24 * time.Hour), SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true})
	require.NoError(t, err)
	hour := day.Hours[12]
	got := map[string]int64{}
	for _, row := range hour.Usage.ByProject {
		entry := hour.Joint.Projects[row.ProjectKey]
		require.NotNil(t, entry.Identity)
		got[entry.Identity.NormalizedRemote] += row.OutputTokens
	}
	assert.Equal(t, map[string]int64{"example.com/team/x": 10, "example.com/team/y": 20}, got)
	encoded, err := json.Marshal(day)
	require.NoError(t, err)
	assert.NotContains(t, string(encoded), second[0].Identity.RootKey)
	assert.NotContains(t, string(encoded), "r1:ancestor")
}

func TestCollapsedRemoteTouchKeyDoesNotPromoteToAnotherRemote(t *testing.T) {
	saved := []export.ProjectReference{{
		DisplayLabel: "x", Resolution: export.ProjectResolutionResolved,
		Identity: &export.ProjectIdentity{Kind: export.ProjectKindGitRemote, Key: "x", RootKey: "root", NormalizedRemote: "example.com/team/x"},
	}}
	fresh := []export.ProjectReference{{
		DisplayLabel: "y", Resolution: export.ProjectResolutionResolved,
		Identity: &export.ProjectIdentity{Kind: export.ProjectKindGitRemote, Key: "y", RootKey: "root", NormalizedRemote: "example.com/team/y"},
	}}
	assert.False(t, promoteRepositoryTouchReferences(saved, fresh, true, false, ""))
	assert.Equal(t, "example.com/team/x", saved[0].Identity.NormalizedRemote)
}
