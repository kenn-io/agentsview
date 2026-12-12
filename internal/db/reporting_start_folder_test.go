package db

import (
	"encoding/json/jsontext"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/export"
)

func TestReportingStartFolderWithoutInstallationIdentity(t *testing.T) {
	d := testDB(t)
	insertSession(t, d, "session", "notes", func(s *Session) {
		s.Agent, s.Machine, s.StartCwd = "codex", "local", "/home/example"
		s.StartedAt, s.EndedAt = new("2026-07-28T12:00:00Z"), new("2026-07-28T12:01:00Z")
	})
	require.NoError(t, d.ReplaceSessionUsageEvents(t.Context(), "session", []UsageEvent{{SessionID: "session", Source: "test", Model: "model", InputTokens: 7, OccurredAt: "2026-07-28T12:01:00Z"}}))
	date := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
	day, err := d.ExportReportingDay(t.Context(), ReportingExportOptions{Date: date, Now: date.Add(24 * time.Hour), SchemaVersion: export.ReportingStartFolderSchemaVersion, ByMachine: true, StartFolders: []string{"/home/example"}})
	require.NoError(t, err)
	hour := day.Hours[12]
	require.EqualValues(t, 7, hour.Usage.Totals.InputTokens)
	require.NotEmpty(t, hour.Joint.Projects)
	require.NotEmpty(t, hour.Joint.Cells)
	for _, entry := range hour.Joint.Projects {
		require.False(t, entry.StartFolderOnly)
	}
}

func TestReportingStartFolderDuplicateSnapshots(t *testing.T) {
	for _, tc := range []struct {
		name, folder, machine string
		marked                bool
	}{{"same folder", "/home/example", "local", true}, {"outside", "/other", "local", false}, {"missing", "", "local", false}, {"other machine", "/home/example", "remote", false}} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			require.NoError(t, d.ConfigureArtifactLocalMachine(t.Context(), testLocalInstallation))
			for _, s := range []struct{ id, folder, machine, tokens string }{{"a", "/home/example", "local", `{"output_tokens":5}`}, {"b", tc.folder, tc.machine, `{"output_tokens":10}`}, {"c", "/home/example", "local", `{"output_tokens":15}`}} {
				insertSession(t, d, s.id, "notes", func(session *Session) {
					session.Agent, session.Machine, session.StartCwd = "claude", s.machine, s.folder
					session.StartedAt, session.EndedAt = new("2026-07-28T12:00:00Z"), new("2026-07-28T12:01:00Z")
				})
				insertMessages(t, d, Message{SessionID: s.id, Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:01:00Z", Model: "model", TokenUsage: jsontext.Value(s.tokens), ClaudeMessageID: "shared", ClaudeRequestID: "request"})
			}
			date := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
			day, err := d.ExportReportingDay(t.Context(), ReportingExportOptions{Date: date, Now: date.Add(24 * time.Hour), SchemaVersion: export.ReportingStartFolderSchemaVersion, ByMachine: true, StartFolders: []string{"/home/example"}})
			require.NoError(t, err)
			hour := day.Hours[12]
			for _, part := range []export.ReportingHour{hour, hour.Machines[hour.LocalMachineID]} {
				require.EqualValues(t, 15, part.Usage.Totals.OutputTokens)
				require.NotEmpty(t, part.Joint.Projects)
				for _, entry := range part.Joint.Projects {
					require.Equal(t, tc.marked, entry.StartFolderOnly)
				}
			}
		})
	}
}

func TestReportingStartFolderCanonicalProject(t *testing.T) {
	entry := export.ProjectMapEntry{DisplayLabel: "example", Resolution: export.ProjectResolutionUnknown}
	got, err := export.MarshalCanonical(entry)
	require.NoError(t, err)
	assert.Equal(t, `{"display_label":"example","resolution":"unknown"}`, string(got))
	entry.StartFolderOnly = true
	got, err = export.MarshalCanonical(entry)
	require.NoError(t, err)
	assert.Equal(t, `{"display_label":"example","resolution":"unknown","start_folder_only":true}`, string(got))
}

func TestReportingStartFolderLocalOrigins(t *testing.T) {
	d := testDB(t)
	require.NoError(t, d.ConfigureArtifactLocalMachine(t.Context(), testLocalInstallation))
	d.SetReportingMachine("this-host")
	require.NoError(t, d.SetSyncState(t.Context(), "machine_alias:old-name", "this-host"))
	for _, machine := range []string{"local", "this-host", "old-name"} {
		insertSession(t, d, machine, machine, func(s *Session) {
			s.Agent, s.Machine, s.StartCwd = "codex", machine, "/home/example"
			s.StartedAt, s.EndedAt = new("2026-07-28T12:00:00Z"), new("2026-07-28T12:01:00Z")
		})
		require.NoError(t, d.ReplaceSessionUsageEvents(t.Context(), machine, []UsageEvent{{SessionID: machine, Source: "test", Model: "model", InputTokens: 1, OccurredAt: "2026-07-28T12:01:00Z"}}))
	}
	date := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
	day, err := d.ExportReportingDay(t.Context(), ReportingExportOptions{Date: date, Now: date.Add(24 * time.Hour), SchemaVersion: export.ReportingStartFolderSchemaVersion, ByMachine: true, StartFolders: []string{"/home/example"}})
	require.NoError(t, err)
	require.Len(t, day.Hours[12].Joint.Projects, 3)
	hour := day.Hours[12]
	require.Len(t, hour.Machines, 2)
	for machine, part := range hour.Machines {
		require.NotEmpty(t, part.Joint.Projects)
		for _, entry := range part.Joint.Projects {
			require.Equal(t, machine == hour.LocalMachineID, entry.StartFolderOnly)
		}
	}
	for _, entry := range hour.Joint.Projects {
		require.Equal(t, entry.DisplayLabel != "local", entry.StartFolderOnly)
	}
}

func TestReportingStartFolderIdentifiedRepository(t *testing.T) {
	d := testDB(t)
	require.NoError(t, d.ConfigureArtifactLocalMachine(t.Context(), testLocalInstallation))
	obs := export.ProjectIdentityObservation{Project: "app", Machine: "local", RootPath: "/workspace/app", RepositoryPath: "/workspace/app", GitRemote: "https://example.com/org/app.git", RemoteResolution: export.ProjectResolutionResolved}
	seedTouchSession(t, d, "s", "codex", "notes", "/home/example", obs, [][]export.ProjectReference{repositoryTouchRefsWithRoot(t, d, obs)})
	_, err := d.getWriter().ExecContext(t.Context(), "UPDATE sessions SET start_cwd = ? WHERE id = ?", "/home/example", "s")
	require.NoError(t, err)
	date := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
	day, err := d.ExportReportingDay(t.Context(), ReportingExportOptions{Date: date, Now: date.Add(24 * time.Hour), SchemaVersion: export.ReportingStartFolderSchemaVersion, ByMachine: true, StartFolders: []string{"/home/example"}})
	require.NoError(t, err)
	var found bool
	for _, entry := range day.Hours[12].Joint.Projects {
		if entry.Resolution == export.ProjectResolutionResolved {
			found = true
			require.False(t, entry.StartFolderOnly)
		}
	}
	require.True(t, found, "identified repository must appear in the report")
}

func TestReportingStartFolderChildAndEventOnly(t *testing.T) {
	for _, kind := range []string{"child", "event-only"} {
		for _, folder := range []struct {
			name, path string
			marked     bool
		}{{"home", "/home/example", true}, {"outside", "/srv/example", false}, {"prefix", "/home/example/sub", false}} {
			t.Run(kind+"/"+folder.name, func(t *testing.T) {
				d := testDB(t)
				require.NoError(t, d.ConfigureArtifactLocalMachine(t.Context(), testLocalInstallation))
				insertSession(t, d, "baseline", "notes", func(s *Session) {
					s.Agent, s.Machine, s.StartCwd = "baseline", "local", "/home/example"
					s.StartedAt, s.EndedAt = new("2026-07-28T12:00:00Z"), new("2026-07-28T12:01:00Z")
				})
				seedMessage(t, d, "baseline", 1, "user", "2026-07-28T12:00:00Z", "")
				seedMessage(t, d, "baseline", 2, "assistant", "2026-07-28T12:01:00Z", "model")
				insertSession(t, d, "contributor", "notes", func(s *Session) {
					s.Agent, s.Machine, s.StartCwd = "codex", "local", folder.path
					s.StartedAt, s.EndedAt = new("2026-07-28T12:00:00Z"), new("2026-07-28T12:01:00Z")
					if kind == "child" {
						s.ParentSessionID, s.RelationshipType = new("parent"), "subagent"
					}
				})
				if kind == "child" {
					seedMessage(t, d, "contributor", 1, "user", "2026-07-28T12:00:00Z", "")
					seedMessage(t, d, "contributor", 2, "assistant", "2026-07-28T12:01:00Z", "model")
				} else {
					require.NoError(t, d.ReplaceSessionUsageEvents(t.Context(), "contributor", []UsageEvent{{
						SessionID: "contributor", Source: "test", Model: "model", InputTokens: 7, OccurredAt: "2026-07-28T12:01:00Z",
					}}))
				}
				day, err := d.ExportReportingDay(t.Context(), ReportingExportOptions{
					Date: time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC), Now: time.Date(2026, 7, 29, 0, 0, 0, 0, time.UTC),
					SchemaVersion: export.ReportingStartFolderSchemaVersion, ByMachine: true, StartFolders: []string{"/home/example"},
				})
				require.NoError(t, err)
				hour := day.Hours[12]
				require.Contains(t, hour.Machines, hour.LocalMachineID)
				for _, part := range []export.ReportingHour{hour, hour.Machines[hour.LocalMachineID]} {
					require.NotEmpty(t, part.Joint.Projects)
					require.NotEmpty(t, part.Joint.Cells)
					var found bool
					for _, cell := range part.Joint.Cells {
						if cell.Agent == "codex" {
							found = true
							if kind == "event-only" {
								require.EqualValues(t, 7, cell.Usage.InputTokens)
							}
						}
					}
					require.True(t, found, "contributor must appear in the report")
					for _, entry := range part.Joint.Projects {
						require.Equal(t, folder.marked, entry.StartFolderOnly)
					}
				}
			})
		}
	}
}

func TestReportingStartFolderImportedMachine(t *testing.T) {
	d := testDB(t)
	require.NoError(t, d.ConfigureArtifactLocalMachine(t.Context(), testLocalInstallation))
	for _, session := range []struct {
		id, machine string
		tokens      int
	}{{"native", "local", 7}, {"imported", "remote", 11}} {
		insertSession(t, d, session.id, "notes", func(s *Session) {
			s.Agent, s.Machine, s.StartCwd = "codex", session.machine, "/home/example"
			s.StartedAt, s.EndedAt = new("2026-07-28T12:00:00Z"), new("2026-07-28T12:01:00Z")
		})
		require.NoError(t, d.ReplaceSessionUsageEvents(t.Context(), session.id, []UsageEvent{{SessionID: session.id, Source: "test", Model: "model", InputTokens: session.tokens, OccurredAt: "2026-07-28T12:01:00Z"}}))
	}
	date := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
	day, err := d.ExportReportingDay(t.Context(), ReportingExportOptions{Date: date, Now: date.Add(24 * time.Hour), SchemaVersion: export.ReportingStartFolderSchemaVersion, ByMachine: true, StartFolders: []string{"/home/example"}})
	require.NoError(t, err)
	hour := day.Hours[12]
	require.Len(t, hour.Machines, 2)
	for id, part := range hour.Machines {
		require.NotEmpty(t, part.Joint.Projects)
		for _, entry := range part.Joint.Projects {
			require.Equal(t, id == hour.LocalMachineID, entry.StartFolderOnly)
		}
		if id == hour.LocalMachineID {
			require.EqualValues(t, 7, part.Usage.Totals.InputTokens)
		} else {
			require.EqualValues(t, 11, part.Usage.Totals.InputTokens)
		}
	}
	require.EqualValues(t, 18, hour.Usage.Totals.InputTokens)
	require.NotEmpty(t, hour.Joint.Projects)
	for _, entry := range hour.Joint.Projects {
		require.False(t, entry.StartFolderOnly)
	}
}

func TestReportingStartFolderSnapshot(t *testing.T) {
	d := testDB(t)
	require.NoError(t, d.ConfigureArtifactLocalMachine(t.Context(), testLocalInstallation))
	add := func(id, folder string, tokens int) {
		insertSession(t, d, id, "notes", func(s *Session) {
			s.Agent, s.Machine, s.StartCwd = "codex", "local", folder
			s.StartedAt, s.EndedAt = new("2026-07-28T12:00:00Z"), new("2026-07-28T12:01:00Z")
		})
		require.NoError(t, d.ReplaceSessionUsageEvents(t.Context(), id, []UsageEvent{{SessionID: id, Source: "test", Model: "model", InputTokens: tokens, OccurredAt: "2026-07-28T12:01:00Z"}}))
	}
	add("original", "/home/example", 7)
	date := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
	opts := ReportingExportOptions{Date: date, Now: date.Add(24 * time.Hour), SchemaVersion: export.ReportingStartFolderSchemaVersion, ByMachine: true, StartFolders: []string{"/home/example"}}
	opts.afterSnapshot = func() {
		_, err := d.getWriter().ExecContext(t.Context(), "UPDATE sessions SET start_cwd = ? WHERE id = ?", "/elsewhere", "original")
		require.NoError(t, err)
	}
	first, err := d.ExportReportingDay(t.Context(), opts)
	require.NoError(t, err)
	opts.afterSnapshot = nil
	second, err := d.ExportReportingDay(t.Context(), opts)
	require.NoError(t, err)
	for _, tc := range []struct {
		day    export.ReportingDay
		tokens int
		marked bool
	}{{first, 7, true}, {second, 7, false}} {
		hour := tc.day.Hours[12]
		for _, part := range []export.ReportingHour{hour, hour.Machines[hour.LocalMachineID]} {
			require.EqualValues(t, tc.tokens, part.Usage.Totals.InputTokens)
			require.NotEmpty(t, part.Joint.Projects)
			for _, entry := range part.Joint.Projects {
				require.Equal(t, tc.marked, entry.StartFolderOnly)
			}
		}
	}
}
