package artifact

import (
	"encoding/json/jsontext"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/exportdb"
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
			{SessionID: "s", Ordinal: 1, Role: "assistant", Content: "done", Timestamp: "2026-07-28T12:01:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`), ToolCalls: []db.ToolCall{{ToolUseID: "call", ToolName: "Read", FilePath: "/workspace/app/file", RepositoryTouches: artifactTouchRefs(t, source, *observation)}}},
		},
	}})
	require.NoError(t, err)
	other := export.ProjectIdentityObservation{SessionID: "s2", Project: "private-other", Machine: "local", RootPath: "/workspace/private-other", RepositoryPath: "/workspace/private-other"}
	local := &export.ProjectIdentityObservation{SessionID: "s2", Project: "private-folder", Machine: "local", RootPath: "/workspace/private-folder", RepositoryPath: "/workspace/private-folder", WorktreeRootPath: "/workspace/private-folder", WorktreeRelationship: export.WorktreeMain}
	_, err = source.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
		Session: db.Session{ID: "s2", Agent: "claude", Machine: "local", Project: "notes", StartedAt: new("2026-07-28T12:00:00Z"), EndedAt: new("2026-07-28T12:01:00Z"), MessageCount: 2, UserMessageCount: 1}, ReplaceMessages: true,
		Messages: []db.Message{{SessionID: "s2", Ordinal: 0, Role: "user", Timestamp: "2026-07-28T12:00:00Z"}, {SessionID: "s2", Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:01:00Z", ToolCalls: []db.ToolCall{{ToolUseID: "local", ToolName: "Read", FilePath: "file", RepositoryTouches: artifactTouchRefs(t, source, other, *local)}}}},
	}})
	require.NoError(t, err)
	ambiguous := export.ProjectIdentityObservation{SessionID: "s3", Project: "private-ambiguous", Machine: "local", RootPath: "/workspace/private-ambiguous", RemoteResolution: export.ProjectResolutionAmbiguous}
	_, err = source.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
		Session: db.Session{ID: "s3", Agent: "codex", Machine: "local", Project: "notes", StartedAt: new("2026-07-28T12:00:00Z"), EndedAt: new("2026-07-28T12:01:00Z"), MessageCount: 2, UserMessageCount: 1}, ReplaceMessages: true,
		Messages: []db.Message{{SessionID: "s3", Ordinal: 0, Role: "user", Timestamp: "2026-07-28T12:00:00Z"}, {SessionID: "s3", Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:01:00Z", ToolCalls: []db.ToolCall{{ToolUseID: "ambiguous", ToolName: "Read", FilePath: "file", RepositoryTouches: artifactTouchRefs(t, source, *observation, ambiguous)}}}},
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
	opts := exportdb.ReportingExportOptions{Date: date, Now: date.Add(24 * time.Hour), SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true}
	var summaries []string
	for _, archive := range []*archivedb.DB{source, destination} {
		day, err := archive.ExportReportingDay(ctx, opts)
		require.NoError(t, err)
		hour := day.Hours[12]
		if archive == destination {
			var found bool
			for _, project := range hour.Joint.Projects {
				if project.Resolution == export.ProjectResolutionAmbiguous {
					assert.Nil(t, project.Identity)
					found = true
				}
			}
			assert.True(t, found)
		}
		parts := []string{fmt.Sprintf("projects=%d", len(hour.Joint.Projects))}
		localRepositories := make(map[string]bool)
		remotes := make(map[string]bool)
		for _, entry := range hour.Joint.Projects {
			if entry.Identity != nil && entry.Identity.NormalizedRemote != "" {
				remotes[entry.Identity.NormalizedRemote] = true
			}
			if entry.Identity != nil && entry.Identity.Kind == export.ProjectKindMachineRoot {
				require.NotEmpty(t, entry.Identity.RepositoryKey)
				localRepositories[entry.Identity.RepositoryKey] = true
				parts = append(parts, "local:"+entry.Identity.RepositoryKey)
			}
		}
		for _, row := range hour.Usage.ByProject {
			parts = append(parts, fmt.Sprintf("usage:%s:%d:%v", row.Project, row.OutputTokens, row.Cost))
		}
		for _, row := range hour.Activity.ByProject {
			entry := hour.Joint.Projects[row.ProjectKey]
			identity := ""
			if entry.Identity != nil {
				identity = entry.Identity.RepositoryKey
			}
			parts = append(parts, fmt.Sprintf("activity:%s:%s:%.3f", row.Project, identity, row.AgentMinutes))
		}
		assert.Empty(t, localRepositories, "stored local touches stay unknown")
		assert.Equal(t, map[string]bool{"example.com/app": true}, remotes, "the remote-resolved touch survives sync")
		slices.Sort(parts)
		summary := strings.Join(parts, " ")
		summaries = append(summaries, summary)
	}
	assert.Equal(t, summaries[0], summaries[1])
}

func TestArtifactRepositoryReferenceHidesLocalPath(t *testing.T) {
	ctx := t.Context()
	source := testDB(t)
	observation := &export.ProjectIdentityObservation{SessionID: "s", Project: "private-folder", Machine: "local", RootPath: "/workspace/private-folder", RepositoryPath: "/workspace/private-folder", WorktreeRootPath: "/workspace/private-folder", WorktreeRelationship: export.WorktreeMain}
	localRefs := artifactTouchRefs(t, source, *observation)
	shell := artifactTouchRefs(t, source, export.ProjectIdentityObservation{Project: "payments", Machine: "local", RootPath: "/workspace/payments", GitRemote: "https://example.com/payments.git"})
	shell[0].Shell = true
	localRefs = append(localRefs, shell...)
	localRefs[0].LocalAncestorRootKeys = []string{"local-ancestor"}
	_, err := source.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
		Session: db.Session{ID: "s", Agent: "codex", Machine: "local", Project: "notes"}, ReplaceMessages: true,
		Messages: []db.Message{{SessionID: "s", Ordinal: 0, Role: "assistant", ToolCalls: []db.ToolCall{{ToolUseID: "call", ToolName: "exec_command", Category: "Bash", RepositoryTouches: localRefs}}}},
	}})
	require.NoError(t, err)
	data, err := source.LoadArtifactExportData(ctx, "s", artifactExportLoadLimits(productionArtifactLimits()))
	require.NoError(t, err)
	require.Len(t, data.Messages, 1)
	require.Len(t, data.Messages[0].ToolCalls, 1)
	refs := data.Messages[0].ToolCalls[0].RepositoryTouches
	require.Len(t, refs, 1)
	assert.Equal(t, "Local repository", refs[0].DisplayLabel)
	assert.Empty(t, refs[0].LocalAncestorRootKeys)
	encoded, err := encodeSegment(data.Messages)
	require.NoError(t, err)
	decoded, err := decodeSegment(encoded)
	require.NoError(t, err)
	require.Equal(t, refs, decoded[0].ToolCalls[0].RepositoryTouches)
}

// artifactTouchRefs resolves observations as sync does for this archive.
func artifactTouchRefs(t *testing.T, d *archivedb.DB, observations ...export.ProjectIdentityObservation) []export.ProjectReference {
	t.Helper()
	scope, err := d.RepositoryTouchScope(t.Context())
	require.NoError(t, err)
	var refs []export.ProjectReference
	for _, obs := range observations {
		ref, ok := export.RepositoryTouchReference(obs, scope)
		require.True(t, ok)
		refs = append(refs, ref)
	}
	return refs
}

func TestArtifactRepositoryCallPositionsSurviveSegment(t *testing.T) {
	messages := []db.Message{{SessionID: "s", Ordinal: 1, Role: "assistant", ToolCalls: []db.ToolCall{
		{ToolUseID: "first", CallIndex: 1},
		{ToolUseID: "second", CallIndex: 3},
	}}}
	encoded, err := encodeSegment(messages)
	require.NoError(t, err)
	decoded, err := decodeSegment(encoded)
	require.NoError(t, err)
	require.Len(t, decoded, 1)
	require.Len(t, decoded[0].ToolCalls, 2)
	assert.Equal(t, 1, decoded[0].ToolCalls[0].CallIndex)
	assert.Equal(t, 3, decoded[0].ToolCalls[1].CallIndex)
}

func TestArtifactSyncPromotesOriginRepositoryRemote(t *testing.T) {
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		t.Run(string(policy), func(t *testing.T) {
			ctx := t.Context()
			source, destination := testDB(t), testDB(t)
			destination.SetArchiveContent(policy)
			require.NoError(t, source.ConfigureArtifactLocalMachine(ctx, "0123456789abcdef0123456789abcdef"))
			require.NoError(t, destination.ConfigureArtifactLocalMachine(ctx, "fedcba9876543210fedcba9876543210"))
			obs := export.ProjectIdentityObservation{SessionID: "s", Project: "app", Machine: "local", RootPath: "/workspace/app", RepositoryPath: "/workspace/app", WorktreeRootPath: "/workspace/app", WorktreeRelationship: export.WorktreeMain}
			msgs := []db.Message{{SessionID: "s", Ordinal: 0, Role: "user", Content: "work", Timestamp: "2026-07-28T12:00:00Z"}, {SessionID: "s", Ordinal: 1, Role: "assistant", Content: "done", Timestamp: "2026-07-28T12:01:00Z", Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`), ToolCalls: []db.ToolCall{{ToolUseID: "first", ToolName: "Read", RepositoryTouches: artifactTouchRefs(t, source, export.ProjectIdentityObservation{Project: "first", Machine: "local", RootPath: "/workspace/first", GitRemote: "https://example.com/first.git"})}, {ToolUseID: "call", CallIndex: 1, ToolName: "Read", FilePath: "/workspace/app/file", RepositoryTouches: artifactTouchRefs(t, source, obs)}}}}
			_, err := source.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{Session: db.Session{ID: "s", Agent: "codex", Machine: "local", Project: "notes", StartedAt: new("2026-07-28T12:00:00Z"), EndedAt: new("2026-07-28T12:01:00Z"), MessageCount: 2, UserMessageCount: 1}, Messages: msgs, ReplaceMessages: true}})
			require.NoError(t, err)
			repoA, err := OpenRepository(ctx, t.TempDir())
			require.NoError(t, err)
			t.Cleanup(func() { _ = repoA.Close() })
			repoB, err := OpenRepository(ctx, t.TempDir())
			require.NoError(t, err)
			t.Cleanup(func() { _ = repoB.Close() })
			target := t.TempDir()
			syncBoth := func() {
				_, syncErr := SyncWithRepository(ctx, source, repoA, SyncOptions{Target: target, Origin: "source"})
				err = syncErr
				require.NoError(t, err)
				_, syncErr = SyncWithRepository(ctx, destination, repoB, SyncOptions{Target: target, Origin: "destination"})
				err = syncErr
				require.NoError(t, err)
			}
			syncBoth()
			obs.GitRemote = "https://example.com/app.git"
			scope, err := source.RepositoryTouchScope(ctx)
			require.NoError(t, err)
			remote, ok := export.RepositoryTouchReference(obs, scope)
			require.True(t, ok)
			remote.Identity.RootKey = export.ResolveProjectReferenceFromObservation(obs, scope).Identity.RootKey
			msgs[1].ToolCalls[1].RepositoryTouches = []export.ProjectReference{remote}
			require.NoError(t, source.ReplaceSessionMessages(ctx, "s", msgs))
			syncBoth()
			data, err := destination.LoadArtifactExportData(ctx, "source~s", artifactExportLoadLimits(productionArtifactLimits()))
			require.NoError(t, err)
			require.Len(t, data.Messages, 2)
			require.Len(t, data.Messages[1].ToolCalls, 2)
			require.Len(t, data.Messages[1].ToolCalls[1].RepositoryTouches, 1)
			require.Equal(t, "example.com/app", data.Messages[1].ToolCalls[1].RepositoryTouches[0].Identity.NormalizedRemote)
		})
	}
}
