package sessionwrite

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
)

func TestUnavailableCursorCwdPreservesArchivedProjectAttribution(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	e := newTestWriter(t, d, &Writer{Machine: "local"})
	ctx := t.Context()
	workspaceRoot := t.TempDir()
	workspace := filepath.Join(workspaceRoot, "work", "a")
	path := "cursor-project/agent-transcripts/session.jsonl"
	const sessionID = "cursor:archived-project"
	require.NoError(t, d.UpsertSession(ctx, db.Session{
		ID: sessionID, Agent: string(parser.AgentCursor), Machine: "local",
		Project: "mapped_project", Cwd: workspace, FilePath: &path,
	}))
	require.NoError(t, d.UpsertProjectIdentityObservationWithSnapshotProject(
		ctx, export.ProjectIdentityObservation{
			SessionID: sessionID, Project: "mapped_project", Machine: "local",
			RootPath: workspaceRoot, GitRemote: "https://example.com/project.git",
			RemoteResolution: export.ProjectResolutionResolved,
		}, "mapped_project",
	))
	snapshots, err := d.ListSessionProjectIdentitySnapshotsByID(
		ctx, []string{sessionID},
	)
	require.NoError(t, err)
	require.Contains(t, snapshots, sessionID)

	written, _, failed, _ := e.WriteBatch([]PendingWrite{{
		Sess: parser.ParsedSession{
			ID: sessionID, Agent: parser.AgentCursor, Project: "decoded_hint",
			File: parser.FileInfo{Path: path, Mtime: 2},
		},
		SourceCwdResolution: parser.SourceCwdResolution{
			State: parser.SourceCwdUnavailable,
		},
		SourceCwdStored:   workspace,
		SourceCwdStoredOK: true,
	}}, ModeDefault, false)
	require.Equal(t, 1, written)
	require.Zero(t, failed)

	stored, err := d.GetSession(ctx, sessionID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, workspace, stored.Cwd)
	assert.Equal(t, "mapped_project", stored.Project)
}
