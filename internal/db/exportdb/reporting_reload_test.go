package exportdb

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/artifactdb"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/export"
)

func reportingReloadFixture(t *testing.T) (*Export, ReportingExportOptions) {
	t.Helper()
	d := testDB(t)
	require.NoError(t, artifactdb.New(d.DB).ConfigureArtifactLocalMachine(t.Context(), coretest.TestLocalInstallation))
	for _, id := range []string{"a", "b"} {
		coretest.InsertSession(t, d.DB, id, id, func(s *db.Session) {
			s.Agent, s.Machine = "codex", "local"
			s.StartedAt, s.EndedAt = new("2026-07-28T12:00:00Z"), new("2026-07-28T12:02:00Z")
		})
		coretest.SeedMessage(t, d.DB, id, 0, "user", "2026-07-28T12:00:00Z", "")
		coretest.SeedMessage(t, d.DB, id, 1, "assistant", "2026-07-28T12:02:00Z", "model")
	}
	date := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
	return d, ReportingExportOptions{Date: date, Now: date.Add(24 * time.Hour), SchemaVersion: 10, ByMachine: true}
}

func afterFirstSession(save func()) reportingGroupOptions {
	save = sync.OnceFunc(save)
	return reportingGroupOptions{size: 1, afterGroup: func(ids []string) {
		if ids[0] == "a" {
			save()
		}
	}}
}

func TestReportingReloadMovedUsage(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"day", "digest", "legacy"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			d, opts := reportingReloadFixture(t)
			ctx := t.Context()
			if mode == "legacy" {
				_, err := d.Writer().Exec(ctx, "DROP TRIGGER "+db.ReportingSourceTrigger)
				require.NoError(t, err)
			}
			events := []db.UsageEvent{{Source: "test", Model: "model", InputTokens: 7, OccurredAt: "2026-07-28T12:01:00Z"}}
			require.NoError(t, d.ReplaceSessionUsageEvents(ctx, "a", events))
			before, err := d.ExportReportingDay(ctx, opts)
			require.NoError(t, err)
			var saveErr error
			opts.groups = afterFirstSession(func() {
				if saveErr = d.ReplaceSessionUsageEvents(ctx, "a", nil); saveErr == nil {
					saveErr = d.ReplaceSessionUsageEvents(ctx, "b", events)
				}
			})
			var digest string
			if mode == "digest" {
				days, err := d.ExportReportingDigest(ctx, ReportingDigestExportOptions{From: opts.Date, To: opts.Date, Now: opts.Now, SchemaVersion: opts.SchemaVersion, ByMachine: true, groups: opts.groups})
				require.NoError(t, err)
				digest = days[0].DayDigest
			} else {
				day, err := d.ExportReportingDay(ctx, opts)
				require.NoError(t, err)
				assert.EqualValues(t, 7, day.Hours[12].Usage.Totals.InputTokens)
				digest = day.Digest
			}
			require.NoError(t, saveErr)
			opts.groups = reportingGroupOptions{}
			after, err := d.ExportReportingDay(ctx, opts)
			require.NoError(t, err)
			require.NotEqual(t, before.Digest, after.Digest)
			assert.EqualValues(t, 7, after.Hours[12].Usage.Totals.InputTokens)
			if mode == "legacy" {
				assert.Equal(t, before.Digest, digest)
			} else {
				assert.Equal(t, after.Digest, digest)
			}
		})
	}
}

func TestReportingReloadChangedSessions(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, setup, change string }{
		{"membership", "", `UPDATE sessions SET deleted_at='2026-07-29' WHERE id='a';
 UPDATE sessions SET ended_at='2026-07-28T12:05:00Z' WHERE id='b';
 INSERT INTO sessions(id,project,started_at,ended_at,message_count) VALUES('c','new','2026-07-28T13:00:00Z','2026-07-28T13:02:00Z',2);
 INSERT INTO messages(session_id,ordinal,role,content,timestamp) VALUES ('c',0,'user','x','2026-07-28T13:00:00Z'),('c',1,'assistant','y','2026-07-28T13:02:00Z')`},
		{"folder", `UPDATE sessions SET start_cwd='/work' WHERE id='a'`, `UPDATE sessions SET start_cwd=CASE id WHEN 'a' THEN '/other' ELSE '/work' END`},
		{"source", "", `UPDATE messages SET source_type='inherited' WHERE session_id='a' AND ordinal=1`},
		{"replace inherited", "", `DELETE FROM messages WHERE session_id='a' AND ordinal=1; INSERT INTO messages(session_id,ordinal,role,content,timestamp,model,source_type) VALUES ('a',1,'assistant','x','2026-07-28T12:02:00Z','model','inherited')`},
		{"replace original", `UPDATE messages SET source_type='inherited' WHERE session_id='a' AND ordinal=1`, `DELETE FROM messages WHERE session_id='a' AND ordinal=1; INSERT INTO messages(session_id,ordinal,role,content,timestamp,model,source_type) VALUES ('a',1,'assistant','x','2026-07-28T12:02:00Z','model','')`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d, opts := reportingReloadFixture(t)
			ctx := t.Context()
			if tc.name == "folder" {
				opts.StartFolders = []string{"/work"}
			}
			if tc.setup != "" {
				_, err := d.Writer().Exec(ctx, tc.setup)
				require.NoError(t, err)
			}
			assertReportingReload(t, d, opts, func() error { _, err := d.Writer().Exec(ctx, tc.change); return err })
		})
	}
}

func assertReportingReload(t *testing.T, d *Export, opts ReportingExportOptions, save func() error) export.ReportingDay {
	t.Helper()
	before, err := d.ExportReportingDay(t.Context(), opts)
	require.NoError(t, err)
	var saveErr error
	opts.groups = afterFirstSession(func() { saveErr = save() })
	during, err := d.ExportReportingDay(t.Context(), opts)
	require.NoError(t, err)
	require.NoError(t, saveErr)
	opts.groups = reportingGroupOptions{}
	after, err := d.ExportReportingDay(t.Context(), opts)
	require.NoError(t, err)
	require.NotEqual(t, before.Digest, after.Digest)
	assert.Equal(t, after.Digest, during.Digest)
	return after
}

func TestReportingReloadRebuiltArchive(t *testing.T) {
	t.Parallel()
	d, opts := reportingReloadFixture(t)
	opts.groups = afterFirstSession(func() { assert.NoError(t, d.SetDatabaseIDForTest(t.Context(), "replacement")) })
	_, err := d.ExportReportingDay(t.Context(), opts)
	require.ErrorContains(t, err, "run the export again")
}

func TestReportingReloadProject(t *testing.T) {
	t.Parallel()
	for _, schema := range []int{9, 10} {
		for _, mode := range []string{"session", "touch", "replace", "subtype"} {
			t.Run(fmt.Sprintf("v%d/%s", schema, mode), func(t *testing.T) {
				t.Parallel()
				var key string
				for _, scoped := range []bool{false, true} {
					d := testDB(t)
					ctx := t.Context()
					require.NoError(t, artifactdb.New(d.DB).ConfigureArtifactLocalMachine(ctx, coretest.TestLocalInstallation))
					obs := export.ProjectIdentityObservation{SessionID: "a", Project: "app", Machine: "local", RootPath: "/work/app", RepositoryPath: "/work/app"}
					remote := obs
					remote.GitRemote = "https://example.com/org/app.git"
					remote.RemoteResolution = export.ProjectResolutionResolved
					turns := [][]export.ProjectReference{nil}
					if mode != "session" {
						turns[0] = coretest.RepositoryTouchRefsWithRoot(t, d.DB, obs)
					}
					if mode == "subtype" {
						turns = [][]export.ProjectReference{coretest.RepositoryTouchRefsWithRoot(t, d.DB, remote), nil}
					}
					coretest.SeedTouchSession(t, d.DB, "a", "codex", "app", "/work/app", obs, turns)
					raw, err := db.EncodeRepositoryTouches(db.ToolCall{ToolName: "Edit", Category: "Edit", RepositoryTouches: coretest.RepositoryTouchRefsWithRoot(t, d.DB, remote)})
					require.NoError(t, err)
					date := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
					opts := ReportingExportOptions{Date: date, Now: date.Add(24 * time.Hour), SchemaVersion: schema, ByMachine: true}
					if scoped {
						opts.ProjectKeys = []string{key}
					}
					day := assertReportingReload(t, d, opts, func() error {
						if mode == "touch" || mode == "replace" {
							if err := d.UpsertProjectIdentityObservationWithSnapshotProject(ctx, remote, ""); err != nil {
								return err
							}
						}
						switch mode {
						case "session":
							return d.UpsertProjectIdentityObservation(ctx, remote)
						case "subtype":
							_, err := d.Writer().Exec(ctx, "UPDATE messages SET source_subtype='tool_result' WHERE session_id='a' AND ordinal=2")
							return err
						case "replace":
							_, err := d.Writer().Exec(ctx, `CREATE TEMP TABLE saved AS SELECT * FROM messages;
 CREATE TEMP TABLE calls AS SELECT * FROM tool_calls;
 DELETE FROM messages;
 INSERT INTO messages SELECT * FROM saved;
 UPDATE calls SET repository_touches=?;
 INSERT INTO tool_calls SELECT * FROM calls`, raw)
							return err
						default:
							_, err := d.Writer().Exec(ctx, "UPDATE tool_calls SET repository_touches=? WHERE session_id='a'", raw)
							return err
						}
					})
					for k, entry := range day.Hours[12].Joint.Projects {
						if entry.Identity != nil && entry.Identity.NormalizedRemote == "example.com/org/app" {
							key = k
						}
					}
					require.NotEmpty(t, key)
				}
			})
		}
	}
}

func TestReportingCheckpointDuringReload(t *testing.T) {
	t.Parallel()
	d, opts := reportingReloadFixture(t)
	ctx := t.Context()
	var reads int
	var firstErr, secondErr, checkpointErr error
	opts.groups = reportingGroupOptions{size: 3, afterGroup: func([]string) {
		reads++
		switch reads {
		case 2:
			// Both sessions have already loaded. Force both to be read again.
			_, firstErr = d.Writer().Exec(ctx, "UPDATE sessions SET project = project || '-changed'")
		case 3:
			// Both sessions keep changing during the grouped reload.
			_, secondErr = d.Writer().Exec(ctx, "UPDATE sessions SET project = project || '-again'")
			checkpointErr = d.CheckpointWALTruncate(ctx)
		}
	}}
	during, err := d.ExportReportingDay(ctx, opts)
	require.NoError(t, err)
	require.NoError(t, firstErr)
	require.NoError(t, secondErr)
	require.NoError(t, checkpointErr)
	require.Equal(t, 4, reads, "finish in the final snapshot after one grouped reload")
	opts.groups = reportingGroupOptions{}
	after, err := d.ExportReportingDay(ctx, opts)
	require.NoError(t, err)
	assert.Equal(t, after.Digest, during.Digest)
}
