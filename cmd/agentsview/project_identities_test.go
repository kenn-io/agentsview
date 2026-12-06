package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
)

func TestProjectIdentitiesExportsThisMachinesResolvedSessions(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "sessions.db")
	database, err := db.Open(t.Context(), dbPath)
	require.NoError(t, err)
	upsert := func(id, machine, remote string) {
		t.Helper()
		require.NoError(t, database.UpsertSessionWithProjectIdentity(t.Context(), db.Session{
			ID: id, Project: "widget", Machine: machine, Agent: "claude",
			Cwd: "/work/widget",
		}, export.ProjectIdentityObservation{
			SessionID:        id,
			Project:          "widget",
			Machine:          machine,
			RootPath:         "/work/widget",
			GitRemote:        remote,
			RemoteResolution: export.ProjectResolutionResolved,
			ObservedAt:       time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC),
		}, "widget"))
	}
	upsert("own-session", "laptop", "https://example.com/acme/widget.git")
	// Sessions this archive received from elsewhere describe another machine.
	upsert("copied-session", "buildbox", "https://example.com/acme/other.git")
	require.NoError(t, database.Close())

	out := filepath.Join(dir, "identities.json")
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cfg := config.Config{DBPath: dbPath, InstallationID: "laptop"}

	require.NoError(t, exportProjectIdentities(cmd, cfg, out))

	data, err := os.ReadFile(out)
	require.NoError(t, err)
	file, err := db.ParseProjectIdentityFile(data)
	require.NoError(t, err)
	require.Len(t, file.Sessions, 1)
	assert.Equal(t, "own-session", file.Sessions[0].SessionID)
	assert.Equal(t, "https://example.com/acme/widget.git", file.Sessions[0].GitRemote)
	assert.Equal(t, export.ProjectResolutionResolved, file.Sessions[0].RemoteResolution)
	assert.Contains(t, stdout.String(), "Wrote 1 session identities")
}
