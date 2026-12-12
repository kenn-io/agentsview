package db

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/export"
)

func TestReportingStartFolder(t *testing.T) {
	d := testDB(t)
	require.NoError(t, d.ConfigureArtifactLocalMachine(t.Context(), testLocalInstallation))
	insertSession(t, d, "first", "notes", func(s *Session) {
		s.Agent, s.Machine, s.StartCwd = "codex", "local", "/home/example"
		s.StartedAt, s.EndedAt = new("2026-07-28T12:00:00Z"), new("2026-07-28T12:01:00Z")
	})
	seedMessage(t, d, "first", 1, "user", "2026-07-28T12:00:00Z", "")
	seedMessage(t, d, "first", 2, "assistant", "2026-07-28T12:01:00Z", "model")
	opts := ReportingExportOptions{Date: time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC), Now: time.Date(2026, 7, 29, 0, 0, 0, 0, time.UTC), SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true, StartFolders: []string{"/home/example"}}
	day, err := d.ExportReportingDay(t.Context(), opts)
	require.NoError(t, err)
	require.NotEmpty(t, day.Hours[12].Joint.Projects)
	for _, entry := range day.Hours[12].Joint.Projects {
		require.True(t, entry.StartFolderOnly)
	}
	insertSession(t, d, "second", "notes", func(s *Session) {
		s.Agent, s.Machine, s.StartCwd = "codex", "local", "/other"
		s.StartedAt, s.EndedAt = new("2026-07-28T12:02:00Z"), new("2026-07-28T12:03:00Z")
	})
	seedMessage(t, d, "second", 1, "user", "2026-07-28T12:02:00Z", "")
	seedMessage(t, d, "second", 2, "assistant", "2026-07-28T12:03:00Z", "model")
	day, err = d.ExportReportingDay(t.Context(), opts)
	require.NoError(t, err)
	for _, entry := range day.Hours[12].Joint.Projects {
		require.False(t, entry.StartFolderOnly)
	}
}

func TestReportingStartFolderTouchedProject(t *testing.T) {
	d, opts := ambiguousTouchReportingFixture(t)
	_, err := d.getWriter().ExecContext(t.Context(), "UPDATE sessions SET start_cwd = ? WHERE id = ?", "/home/example", "s")
	require.NoError(t, err)
	opts.StartFolders = []string{"/home/example"}
	day, err := d.ExportReportingDay(t.Context(), opts)
	require.NoError(t, err)
	require.NotEmpty(t, day.Hours[12].Joint.Projects)
	for _, entry := range day.Hours[12].Joint.Projects {
		if entry.Resolution == export.ProjectResolutionAmbiguous {
			require.False(t, entry.StartFolderOnly)
		}
	}
}
