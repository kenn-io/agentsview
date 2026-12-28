package exportdb

import (
	"encoding/json/jsontext"
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/db/artifactdb"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/export"
)

func TestReportingStartFolderDuplicateSnapshots(t *testing.T) {
	for _, tc := range []struct {
		name, folder, machine, sourceProject, repository string
		marked                                           bool
	}{{"same folder", "/home/example", "local", "notes", "notes", true}, {"outside", "/other", "local", "notes", "notes", false}, {"other machine", "/home/example", "remote", "notes", "notes", false}, {"same name, other repository", "/home/example", "local", "notes", "other", false}} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			require.NoError(t, artifactdb.New(d.DB).ConfigureArtifactLocalMachine(t.Context(), coretest.TestLocalInstallation))
			id := "b"
			if tc.machine == "remote" {
				id = "remote~b"
			}
			for _, s := range []struct{ id, folder, machine, tokens string }{{"a", "/home/example", "local", `{"output_tokens":5}`}, {id, tc.folder, tc.machine, `{"output_tokens":10}`}, {"c", "/home/example", "local", `{"output_tokens":15}`}} {
				project := "notes"
				if s.id == "c" {
					project = tc.sourceProject
				}
				coretest.InsertSession(t, d.DB, s.id, project, func(session *db.Session) {
					session.Agent, session.Machine, session.StartCwd = "claude", s.machine, s.folder
					session.StartedAt, session.EndedAt = new("2026-07-28T12:00:00Z"), new("2026-07-28T12:01:00Z")
				})
				repository := "notes"
				if s.id == "c" {
					repository = tc.repository
				}
				require.NoError(t, d.UpsertProjectIdentityObservation(t.Context(), export.ProjectIdentityObservation{
					SessionID: s.id, Project: project, Machine: s.machine, RootPath: "/workspace/" + repository, RepositoryPath: "/workspace/" + repository,
					GitRemote: "https://example.com/org/" + repository + ".git", RemoteResolution: export.ProjectResolutionResolved,
				}))
				coretest.InsertMessages(t, d.DB, db.Message{SessionID: s.id, Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:01:00Z", Model: "model", TokenUsage: jsontext.Value(s.tokens), ClaudeMessageID: "shared", ClaudeRequestID: "request"})
			}
			date := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
			day, err := d.ExportReportingDay(t.Context(), ReportingExportOptions{Date: date, Now: date.Add(24 * time.Hour), SchemaVersion: export.ReportingStartFolderSchemaVersion, ByMachine: true, StartFolders: []string{"/home/example"}})
			require.NoError(t, err)
			hour := day.Hours[12]
			for _, part := range []export.ReportingHour{hour, hour.Machines[hour.LocalMachineID]} {
				require.EqualValues(t, 15, part.Usage.Totals.OutputTokens)
				require.NotEmpty(t, part.Joint.Projects)
				found := false
				for _, entry := range part.Joint.Projects {
					if entry.DisplayLabel == "notes" {
						found = true
						require.Equal(t, tc.marked, entry.StartFolderOnly)
					}
				}
				require.True(t, found)
			}
		})
	}
}

func TestReportingStartFolderLocalOrigins(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	require.NoError(t, artifactdb.New(d.DB).ConfigureArtifactLocalMachine(t.Context(), coretest.TestLocalInstallation))
	d.SetReportingMachine("this-host")
	require.NoError(t, d.SetSyncState(t.Context(), "machine_alias:old-name", "this-host"))
	for _, session := range []struct {
		id, machine, project string
		tokens               int
	}{{"old-name~old-name", "old-name", "old-name", 1}, {"native", "this-host", "notes", 7}, {"remote~imported", "remote", "notes", 11}} {
		coretest.InsertSession(t, d.DB, session.id, session.project, func(s *db.Session) {
			s.Agent, s.Machine, s.StartCwd = "codex", session.machine, "/home/example"
			s.StartedAt, s.EndedAt = new("2026-07-28T12:00:00Z"), new("2026-07-28T12:01:00Z")
		})
		require.NoError(t, d.ReplaceSessionUsageEvents(t.Context(), session.id, []db.UsageEvent{{SessionID: session.id, Source: "test", Model: "model", InputTokens: session.tokens, OccurredAt: "2026-07-28T12:01:00Z"}}))
	}
	date := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
	day, err := d.ExportReportingDay(t.Context(), ReportingExportOptions{Date: date, Now: date.Add(24 * time.Hour), SchemaVersion: export.ReportingStartFolderSchemaVersion, ByMachine: true, StartFolders: []string{"/home/example"}})
	require.NoError(t, err)
	require.Len(t, day.Hours[12].Joint.Projects, 2)
	hour := day.Hours[12]
	for machine, part := range hour.Machines {
		require.NotEmpty(t, part.Joint.Projects)
		for _, entry := range part.Joint.Projects {
			require.Equal(t, machine == hour.LocalMachineID, entry.StartFolderOnly)
		}
	}
	markers := make(map[string]bool)
	for _, entry := range hour.Joint.Projects {
		markers[entry.DisplayLabel] = entry.StartFolderOnly
	}
	require.Equal(t, map[string]bool{"old-name": true, "notes": false}, markers)
}

func TestReportingStartFolderReplyChargedToTouchedRepository(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	require.NoError(t, artifactdb.New(d.DB).ConfigureArtifactLocalMachine(t.Context(), coretest.TestLocalInstallation))
	obs := export.ProjectIdentityObservation{Project: "app", Machine: "local", RootPath: "/workspace/app", RepositoryPath: "/workspace/app", GitRemote: "https://example.com/org/app.git", RemoteResolution: export.ProjectResolutionResolved}
	coretest.SeedTouchSession(t, d.DB, "s", "codex", "notes", "/home/example", obs, [][]export.ProjectReference{coretest.RepositoryTouchRefsWithRoot(t, d.DB, obs)})
	_, err := d.Writer().ExecContext(t.Context(), "UPDATE messages SET token_usage = '' WHERE session_id = ?", "s")
	require.NoError(t, err)
	_, err = d.Writer().ExecContext(t.Context(), "UPDATE sessions SET start_cwd = ? WHERE id = ?", "/home/example", "s")
	require.NoError(t, err)
	date := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
	day, err := d.ExportReportingDay(t.Context(), ReportingExportOptions{Date: date, Now: date.Add(24 * time.Hour), SchemaVersion: export.ReportingStartFolderSchemaVersion, ByMachine: true, StartFolders: []string{"/home/example"}})
	require.NoError(t, err)
	markers := make(map[string]bool)
	for _, entry := range day.Hours[12].Joint.Projects {
		if entry.Resolution == export.ProjectResolutionResolved {
			markers[entry.DisplayLabel] = entry.StartFolderOnly
		}
	}
	require.Equal(t, map[string]bool{"app": false}, markers)
}

func TestReportingStartFolderChild(t *testing.T) {
	for _, folder := range []struct {
		name, path string
		marked     bool
	}{{"prefix", "/home/example/sub", false}} {
		t.Run(folder.name, func(t *testing.T) {
			d := testDB(t)
			require.NoError(t, artifactdb.New(d.DB).ConfigureArtifactLocalMachine(t.Context(), coretest.TestLocalInstallation))
			coretest.InsertSession(t, d.DB, "baseline", "notes", func(s *db.Session) {
				s.Agent, s.Machine, s.StartCwd = "claude", "local", "/home/example"
				s.StartedAt, s.EndedAt = new("2026-07-28T12:00:00Z"), new("2026-07-28T12:01:00Z")
			})
			coretest.SeedMessage(t, d.DB, "baseline", 1, "user", "2026-07-28T12:00:00Z", "")
			coretest.SeedMessage(t, d.DB, "baseline", 2, "assistant", "2026-07-28T12:01:00Z", "model")
			coretest.InsertSession(t, d.DB, "contributor", "notes", func(s *db.Session) {
				s.Agent, s.Machine, s.StartCwd = "claude", "local", folder.path
				s.StartedAt, s.EndedAt = new("2026-07-28T12:00:00Z"), new("2026-07-28T12:01:00Z")
				s.ParentSessionID, s.RelationshipType = new("baseline"), "subagent"
			})
			coretest.SeedMessage(t, d.DB, "contributor", 1, "user", "2026-07-28T12:00:00Z", "")
			coretest.SeedMessage(t, d.DB, "contributor", 2, "assistant", "2026-07-28T12:01:00Z", "model")
			day, err := d.ExportReportingDay(t.Context(), ReportingExportOptions{
				Date: time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC), Now: time.Date(2026, 7, 29, 0, 0, 0, 0, time.UTC),
				SchemaVersion: export.ReportingStartFolderSchemaVersion, ByMachine: true, StartFolders: []string{"/home/example"},
			})
			require.NoError(t, err)
			hour := day.Hours[12]
			require.Contains(t, hour.Machines, hour.LocalMachineID)
			for _, part := range []export.ReportingHour{hour, hour.Machines[hour.LocalMachineID]} {
				require.NotEmpty(t, part.Joint.Projects)
				for _, entry := range part.Joint.Projects {
					require.Equal(t, folder.marked, entry.StartFolderOnly)
				}
			}
		})
	}
}

func TestReportingStartFolderSnapshot(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	require.NoError(t, artifactdb.New(d.DB).ConfigureArtifactLocalMachine(t.Context(), coretest.TestLocalInstallation))
	add := func(id, folder string, tokens int) {
		coretest.InsertSession(t, d.DB, id, "notes", func(s *db.Session) {
			s.Agent, s.Machine, s.StartCwd = "codex", "local", folder
			s.StartedAt, s.EndedAt = new("2026-07-28T12:00:00Z"), new("2026-07-28T12:01:00Z")
		})
		require.NoError(t, d.ReplaceSessionUsageEvents(t.Context(), id, []db.UsageEvent{{SessionID: id, Source: "test", Model: "model", InputTokens: tokens, OccurredAt: "2026-07-28T12:01:00Z"}}))
	}
	add("original", "/home/example", 7)
	date := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
	opts := ReportingExportOptions{Date: date, Now: date.Add(24 * time.Hour), SchemaVersion: export.ReportingStartFolderSchemaVersion, ByMachine: true, StartFolders: []string{"/home/example"}}
	opts.afterSnapshot = func() {
		_, err := d.Writer().ExecContext(t.Context(), "UPDATE sessions SET start_cwd = ? WHERE id = ?", "/elsewhere", "original")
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
