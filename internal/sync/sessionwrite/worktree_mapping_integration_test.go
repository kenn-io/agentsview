package sessionwrite

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/recalldb"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
)

func TestApplyWorktreeMappingToSingleSessionUsesSameFileSiblingForEmptyCwd(
	t *testing.T,
) {
	t.Parallel()
	database, err := archivedb.Wrap(db.Open(t.Context(), filepath.Join(t.TempDir(), "archive.db")))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	ctx := t.Context()
	filePath := filepath.Join(t.TempDir(), "shared-session.jsonl")
	worktreePrefix := "/srv/worktrees/service"

	require.NoError(t, database.UpsertSession(ctx, db.Session{
		ID: "target", Machine: "archive.example", Agent: "claude",
		Project: "branch", Cwd: "", FilePath: &filePath,
	}))
	require.NoError(t, database.UpsertSession(ctx, db.Session{
		ID: "sibling", Machine: "archive.example", Agent: "claude",
		Project: "branch", Cwd: worktreePrefix + "/feature", FilePath: &filePath,
	}))
	_, err = database.CreateWorktreeProjectMapping(ctx, db.WorktreeProjectMapping{
		Machine: "archive.example", PathPrefix: worktreePrefix,
		Project: "service", Enabled: true,
	})
	require.NoError(t, err)

	writer := newTestWriter(t, database, &Writer{Machine: "archive.example"})
	finalProject, err := writer.applyWorktreeMappingToSingleSession(ctx, "target")
	require.NoError(t, err)
	assert.Equal(t, "service", finalProject)

	target, err := database.GetSession(ctx, "target")
	require.NoError(t, err)
	require.NotNil(t, target)
	assert.Equal(t, "service", target.Project)
	sibling, err := database.GetSession(ctx, "sibling")
	require.NoError(t, err)
	require.NotNil(t, sibling)
	assert.Equal(t, "branch", sibling.Project,
		"same-file sibling supplies evidence but remains outside session scope")
}

func TestIncrementalWorktreeMappingRetractsRecallPastWatermark(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	database := dbtest.OpenTestDB(t)
	const machine, sessionID, generation = "test-host", "sample-session", "fp-a"
	prefix := filepath.Join(t.TempDir(), "repo.worktrees")
	cwd := filepath.Join(prefix, "branch")
	database.SetExtractProjectFilter(nil, []string{"private"})
	require.NoError(t, database.UpsertSession(ctx, db.Session{
		ID: sessionID, Agent: "claude", Machine: machine, Project: "branch", Cwd: cwd,
	}))
	_, err := database.CreateWorktreeProjectMapping(ctx, db.WorktreeProjectMapping{
		Machine: machine, PathPrefix: prefix, Project: "private", Enabled: true,
	})
	require.NoError(t, err)
	_, err = database.EnsureExtractGeneration(ctx, recalldb.ExtractGeneration{
		Fingerprint: generation, Model: "test-model", Segmenter: "turns-v1",
	})
	require.NoError(t, err)
	_, err = database.UpsertExtractProgress(ctx, recalldb.ExtractProgressUpsert{
		SessionID: sessionID, Fingerprint: generation, ContentDigest: "dg",
		UnitsTotal: 1, StampedAt: time.Now(),
	})
	require.NoError(t, err)
	inserted, err := database.InsertExtractedRecallEntries(ctx, []recalldb.RecallEntry{
		{
			ID: "auto", SourceSessionID: sessionID, SourceRunID: generation,
			Type: "fact", Scope: "project", Status: "accepted", ProvenanceOK: true,
			ReviewState: "unreviewed_auto", Title: "lesson", Body: "generated",
		},
		{
			ID: "reviewed", SourceSessionID: sessionID, SourceRunID: generation,
			Type: "fact", Scope: "project", Status: "accepted", ProvenanceOK: true,
			ReviewState: "human_reviewed", Title: "lesson", Body: "curated",
		},
	})
	require.NoError(t, err)
	require.Equal(t, 2, inserted)
	reviewed, err := database.GetRecallEntry(ctx, "reviewed")
	require.NoError(t, err)
	require.NotNil(t, reviewed)

	// Use only the reconciliation path, as with extraction disabled. Run
	// its first pass in the gap between the append commit and project mapping.
	var watermark time.Time
	var appendStamp string
	writer := newTestWriter(t, database, &Writer{
		Machine: machine, DisableSignalRecompute: true,
	})
	writer.IncrementalCommittedHook = func(id string) {
		require.Equal(t, sessionID, id)
		committed, err := database.GetSessionFull(ctx, id)
		require.NoError(t, err)
		require.NotNil(t, committed)
		require.Equal(t, "branch", committed.Project)
		require.Equal(t, 1, committed.MessageCount)
		require.NotNil(t, committed.LocalModifiedAt)
		appendStamp = *committed.LocalModifiedAt
		stamp, err := time.Parse(time.RFC3339Nano, appendStamp)
		require.NoError(t, err)
		rows, entries, err := database.ReconcileIneligibleExtractSessions(ctx, time.Time{})
		require.NoError(t, err)
		require.Zero(t, rows)
		require.Zero(t, entries)
		// Put the next pass's watermark past the append without a wall-clock wait.
		watermark = stamp.Add(time.Millisecond)
	}
	now := time.Now()
	require.NoError(t, writer.WriteIncremental(ctx, &IncrementalUpdate{
		Agent: parser.AgentClaude, SessionID: sessionID, Machine: machine, Cwd: cwd,
		Msgs:     []parser.ParsedMessage{{Role: parser.RoleUser, Content: "append", Timestamp: now}},
		MsgCount: 1, UserMsgCount: 1, EndedAt: now, NextOrdinal: 1,
	}))
	require.False(t, watermark.IsZero(), "the first pass ran before mapping")
	mapped, err := database.GetSessionFull(ctx, sessionID)
	require.NoError(t, err)
	require.NotNil(t, mapped)
	assert.Equal(t, "private", mapped.Project)
	require.NotNil(t, mapped.LocalModifiedAt)
	assert.Equal(t, appendStamp, *mapped.LocalModifiedAt, "sync mapping is not a local edit")

	_, _, err = database.ReconcileIneligibleExtractSessions(ctx, watermark)
	require.NoError(t, err)
	auto, err := database.GetRecallEntry(ctx, "auto")
	require.NoError(t, err)
	assert.Nil(t, auto, "the generated entry must not outlive the mapping")
	_, found, err := database.ExtractProgress(ctx, sessionID, generation)
	require.NoError(t, err)
	assert.False(t, found, "the excluded session must lose its generation progress")
	kept, err := database.GetRecallEntry(ctx, "reviewed")
	require.NoError(t, err)
	assert.Equal(t, reviewed, kept, "human-reviewed entries must be left intact")
}
