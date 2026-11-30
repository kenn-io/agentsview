package artifact

import (
	"encoding/json"
	"encoding/json/jsontext"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
)

func TestArtifactSyncPreservesReportingRepositoryTouch(t *testing.T) {
	ctx := t.Context()
	source, destination := testDB(t), testDB(t)
	require.NoError(t, source.ConfigureArtifactLocalMachine(ctx, "0123456789abcdef0123456789abcdef"))
	require.NoError(t, destination.ConfigureArtifactLocalMachine(ctx, "fedcba9876543210fedcba9876543210"))
	observation := &export.ProjectIdentityObservation{SessionID: "s", Project: "app", Machine: "local", RootPath: "/workspace/app", GitRemote: "https://example.com/app.git"}
	_, err := source.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
		Session:         db.Session{ID: "s", Agent: "codex", Machine: "local", Project: "notes", StartedAt: new("2026-07-28T12:00:00Z"), EndedAt: new("2026-07-28T12:01:00Z"), MessageCount: 2, UserMessageCount: 1},
		ReplaceMessages: true,
		Messages: []db.Message{
			{SessionID: "s", Ordinal: 0, Role: "user", Content: "work", Timestamp: "2026-07-28T12:00:00Z"},
			{SessionID: "s", Ordinal: 1, Role: "assistant", Content: "done", Timestamp: "2026-07-28T12:01:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`), ToolCalls: []db.ToolCall{{ToolUseID: "call", ToolName: "Read", FilePath: "/workspace/app/file", RepositoryTouch: observation}}},
		},
	}})
	require.NoError(t, err)
	local := &export.ProjectIdentityObservation{SessionID: "s2", Project: "private-folder", Machine: "local", RootPath: "/workspace/private-folder", RepositoryPath: "/workspace/private-folder", WorktreeRootPath: "/workspace/private-folder", WorktreeRelationship: export.WorktreeMain}
	_, err = source.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
		Session: db.Session{ID: "s2", Agent: "claude", Machine: "local", Project: "notes", StartedAt: new("2026-07-28T12:00:00Z"), EndedAt: new("2026-07-28T12:01:00Z"), MessageCount: 2, UserMessageCount: 1}, ReplaceMessages: true,
		Messages: []db.Message{{SessionID: "s2", Ordinal: 0, Role: "user", Timestamp: "2026-07-28T12:00:00Z"}, {SessionID: "s2", Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:01:00Z", ToolCalls: []db.ToolCall{{ToolUseID: "local", ToolName: "Read", FilePath: "file", RepositoryTouch: local}}}},
	}})
	require.NoError(t, err)
	target := t.TempDir()
	repoA, err := OpenRepository(ctx, t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = repoA.Close() })
	repoB, err := OpenRepository(ctx, t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = repoB.Close() })
	_, err = SyncWithRepository(ctx, source, repoA, SyncOptions{Target: target, Origin: "source-machine"})
	require.NoError(t, err)
	_, err = SyncWithRepository(ctx, destination, repoB, SyncOptions{Target: target, Origin: "destination-machine"})
	require.NoError(t, err)
	date := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
	day, err := destination.ExportReportingDay(ctx, db.ReportingExportOptions{Date: date, Now: date.Add(24 * time.Hour), SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true})
	require.NoError(t, err)
	require.NotEmpty(t, day.Hours[12].Usage.ByProject)
	assert.Equal(t, "app", day.Hours[12].Usage.ByProject[0].Project)
	assert.Equal(t, int64(10), day.Hours[12].Usage.ByProject[0].OutputTokens)
	encoded, err := json.Marshal(day)
	require.NoError(t, err)
	assert.NotContains(t, string(encoded), "private-folder")
	var localFound bool
	for _, project := range day.Hours[12].Joint.Projects {
		if project.DisplayLabel == "Local repository" && project.Identity != nil && project.Identity.Kind == export.ProjectKindMachineRoot {
			localFound = true
		}
	}
	assert.True(t, localFound)
}

func TestArtifactRepositoryReferenceHidesLocalPath(t *testing.T) {
	ctx := t.Context()
	source := testDB(t)
	observation := &export.ProjectIdentityObservation{SessionID: "s", Project: "private-folder", Machine: "local", RootPath: "/workspace/private-folder", RepositoryPath: "/workspace/private-folder", WorktreeRootPath: "/workspace/private-folder", WorktreeRelationship: export.WorktreeMain}
	_, err := source.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
		Session: db.Session{ID: "s", Agent: "codex", Machine: "local", Project: "notes"}, ReplaceMessages: true,
		Messages: []db.Message{{SessionID: "s", Ordinal: 0, Role: "assistant", ToolCalls: []db.ToolCall{{ToolUseID: "call", ToolName: "Read", FilePath: "file", RepositoryTouch: observation}}}},
	}})
	require.NoError(t, err)
	data, err := source.LoadArtifactExportData(ctx, "s", artifactExportLoadLimits(productionArtifactLimits()))
	require.NoError(t, err)
	require.Len(t, data.Messages, 1)
	require.Len(t, data.Messages[0].ToolCalls, 1)
	ref := data.Messages[0].ToolCalls[0].RepositoryReference
	require.NotNil(t, ref)
	assert.Equal(t, "Local repository", ref.DisplayLabel)
	encoded, err := encodeSegment(data.Messages)
	require.NoError(t, err)
	assert.Contains(t, string(encoded), `"v":6`)
	assert.NotContains(t, string(encoded), "private-folder")
	assert.NotContains(t, string(encoded), "/workspace/")
	decoded, err := decodeSegment(encoded)
	require.NoError(t, err)
	require.Equal(t, ref, decoded[0].ToolCalls[0].RepositoryReference)
}

func TestArtifactSyncPreservesAmbiguousLastTouch(t *testing.T) {
	ctx := t.Context()
	source, destination := testDB(t), testDB(t)
	require.NoError(t, source.ConfigureArtifactLocalMachine(ctx, "0123456789abcdef0123456789abcdef"))
	require.NoError(t, destination.ConfigureArtifactLocalMachine(ctx, "fedcba9876543210fedcba9876543210"))
	app := &export.ProjectIdentityObservation{Project: "app", Machine: "local", RootPath: "/workspace/app", GitRemote: "https://example.com/app.git"}
	ambiguous := &export.ProjectIdentityObservation{Project: "private-folder", Machine: "local", RootPath: "/workspace/private-folder", RemoteResolution: export.ProjectResolutionAmbiguous}
	_, err := source.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
		Session: db.Session{ID: "s", Agent: "codex", Machine: "local", Project: "notes", StartedAt: new("2026-07-28T12:00:00Z"), EndedAt: new("2026-07-28T12:01:00Z"), MessageCount: 2, UserMessageCount: 1}, ReplaceMessages: true,
		Messages: []db.Message{{SessionID: "s", Ordinal: 0, Role: "user", Timestamp: "2026-07-28T12:00:00Z"}, {SessionID: "s", Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:01:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`), ToolCalls: []db.ToolCall{{ToolUseID: "a", ToolName: "Read", FilePath: "a", RepositoryContextTouches: []export.ProjectIdentityObservation{*app}, RepositoryTouch: ambiguous}}}},
	}})
	require.NoError(t, err)
	data, err := source.LoadArtifactExportData(ctx, "s", artifactExportLoadLimits(productionArtifactLimits()))
	require.NoError(t, err)
	wire, err := encodeSegment(data.Messages)
	require.NoError(t, err)
	assert.NotContains(t, string(wire), "private-folder")
	assert.NotContains(t, string(wire), "/workspace/")
	target := t.TempDir()
	repoA, err := OpenRepository(ctx, t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = repoA.Close() })
	repoB, err := OpenRepository(ctx, t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = repoB.Close() })
	_, err = SyncWithRepository(ctx, source, repoA, SyncOptions{Target: target, Origin: "source-machine"})
	require.NoError(t, err)
	_, err = SyncWithRepository(ctx, destination, repoB, SyncOptions{Target: target, Origin: "destination-machine"})
	require.NoError(t, err)
	date := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
	opts := db.ReportingExportOptions{Date: date, Now: date.Add(24 * time.Hour), SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true}
	for _, archive := range []*db.DB{source, destination} {
		day, err := archive.ExportReportingDay(ctx, opts)
		require.NoError(t, err)
		require.Len(t, day.Hours[12].Usage.ByProject, 1)
		row := day.Hours[12].Usage.ByProject[0]
		assert.Equal(t, "Local repository", row.Project)
		assert.Equal(t, int64(10), row.OutputTokens)
		entry := day.Hours[12].Joint.Projects[row.ProjectKey]
		assert.Equal(t, export.ProjectResolutionAmbiguous, entry.Resolution)
		assert.Nil(t, entry.Identity)
		var appFound bool
		for _, project := range day.Hours[12].Joint.Projects {
			if project.DisplayLabel == "app" {
				appFound = true
			}
		}
		assert.True(t, appFound)
	}
}
