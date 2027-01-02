package exportdb

import (
	"context"
	"fmt"
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/db/artifactdb"

	"go.kenn.io/agentsview/internal/db/rebuilddb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/export"
)

// A remote host's own archive reports its sessions under its installation
// identity. The collector must name the same origin, or a consumer that keeps
// one copy per originating machine counts the host's activity twice.
func TestRemoteMachineOriginNamesReportingSnapshots(t *testing.T) {
	tests := []struct {
		name     string
		reported string
		want     string
	}{
		{"recorded installation identity", coretest.TestRemoteInstallation, coretest.TestRemoteInstallation},
		{"older remote without identity", "", "devbox"},
		{"malformed identity", "devbox", "devbox"},
		{"this archive's own identity", coretest.TestLocalInstallation, "devbox"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			require.NoError(t, artifactdb.New(d.DB).ConfigureArtifactLocalMachine(ctx, coretest.TestLocalInstallation))
			_, err := d.RawWriter().ExecContext(ctx, `
				INSERT INTO sessions(id,project,machine,agent,message_count,started_at,ended_at) VALUES
				('devbox~a','project','devbox','claude',2,'2026-07-28T10:00:00Z','2026-07-28T10:02:00Z');
				INSERT INTO messages(session_id,ordinal,role,content,timestamp,model) VALUES
				('devbox~a',0,'user','start','2026-07-28T10:00:00Z',''),
				('devbox~a',1,'assistant','end','2026-07-28T10:02:00Z','model-a')`)
			require.NoError(t, err)

			require.NoError(t, d.RecordRemoteMachineOrigin(ctx, "devbox", tt.reported))

			day, err := d.ExportReportingDay(ctx, ReportingExportOptions{
				Date:          time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC),
				Now:           time.Date(2026, 7, 30, 0, 0, 0, 0, time.UTC),
				SchemaVersion: 5,
				ByMachine:     true,
			})
			require.NoError(t, err)
			hour := day.Hours[10]
			assert.Equal(t, coretest.TestLocalInstallation, hour.LocalMachineID)
			require.Contains(t, hour.Machines, tt.want)
			assert.InDelta(t, 2, hour.Machines[tt.want].Activity.Totals.AgentMinutes, 0.001)
		})
	}
}

// A full resync or archive rebuild replaces the database. The recorded
// origins must survive it, or the host's activity reverts to its host name
// until the host can be synced again.
func TestRemoteMachineOriginSurvivesDatabaseReplacement(t *testing.T) {
	tests := []struct {
		name string
		copy func(context.Context, *db.DB, string) error
	}{
		{"full resync", func(ctx context.Context, d *db.DB, source string) error {
			return rebuilddb.New(d).CopySyncStateFrom(ctx, source)
		}},
		{"archive rebuild", func(ctx context.Context, d *db.DB, source string) error {
			return rebuilddb.New(d).CopyAttachedArchiveStateFrom(ctx, source)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			source := testDB(t)
			require.NoError(t, artifactdb.New(source.DB).ConfigureArtifactLocalMachine(ctx, coretest.TestLocalInstallation))
			require.NoError(t, source.RecordRemoteMachineOrigin(ctx, "devbox", coretest.TestRemoteInstallation))

			replacement := testDB(t)
			require.NoError(t, tt.copy(ctx, replacement.DB, source.Path()))
			_, err := replacement.RawWriter().ExecContext(ctx, `
				INSERT INTO sessions(id,project,machine,agent,message_count,started_at,ended_at) VALUES
				('devbox~a','project','devbox','claude',2,'2026-07-28T10:00:00Z','2026-07-28T10:02:00Z');
				INSERT INTO messages(session_id,ordinal,role,content,timestamp,model) VALUES
				('devbox~a',0,'user','start','2026-07-28T10:00:00Z',''),
				('devbox~a',1,'assistant','end','2026-07-28T10:02:00Z','model-a')`)
			require.NoError(t, err)

			day, err := replacement.ExportReportingDay(ctx, ReportingExportOptions{
				Date:          time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC),
				Now:           time.Date(2026, 7, 30, 0, 0, 0, 0, time.UTC),
				SchemaVersion: 5,
				ByMachine:     true,
			})
			require.NoError(t, err)
			assert.Contains(t, day.Hours[10].Machines, coretest.TestRemoteInstallation)
			assert.NotContains(t, day.Hours[10].Machines, "devbox")
		})
	}
}

// Two computers that sync the same Codex cloud login hold the same cloud
// chats. Schema 7 reports them under the login's account key on both, so a
// consumer that keeps one copy per origin counts each chat once, while each
// computer's own sessions stay under its installation.
func TestCodexCloudSessionsReportUnderAccount(t *testing.T) {
	const origin = "codex-cloud-account:0f1e2d3c4b5a69788796a5b4c3d2e1f0"
	const keyed = "/data/sources/codex-cloud/0f1e2d3c4b5a69788796a5b4c3d2e1f0/thread-1.jsonl.zstd"
	tests := []struct {
		name   string
		schema int
		path   string
		// wantAccount reports whether the cloud chat leaves the machine part.
		wantAccount bool
	}{
		{"schema 7 names the account", 7, keyed, true},
		{"schema 8 names the account", 8, keyed, true},
		{"path without an account key", 7, "/data/sources/codex-cloud/thread-1.jsonl.zstd", false},
		{"released schema 5 keeps the machine", 5, keyed, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var accountDigests []string
			for _, host := range []string{coretest.TestLocalInstallation, coretest.TestRemoteInstallation} {
				d := testDB(t)
				ctx := t.Context()
				require.NoError(t, artifactdb.New(d.DB).ConfigureArtifactLocalMachine(ctx, host))
				_, err := d.RawWriter().ExecContext(ctx, `
					INSERT INTO sessions(id,project,machine,agent,message_count,started_at,ended_at,file_path) VALUES
					('own','project','local','claude',2,'2026-07-28T10:00:00Z','2026-07-28T10:02:00Z',NULL),
					('codex-cloud:thread-1','project','local','codex-cloud',2,'2026-07-28T10:00:00Z','2026-07-28T10:03:00Z',?)`,
					tt.path)
				require.NoError(t, err)
				coretest.InsertMessages(t, d.DB,
					db.Message{SessionID: "own", Ordinal: 0, Role: "user", Content: "start", Timestamp: "2026-07-28T10:00:00Z"},
					db.Message{SessionID: "own", Ordinal: 1, Role: "assistant", Content: "end", Timestamp: "2026-07-28T10:02:00Z", Model: "model-a", TokenUsage: []byte(`{"output_tokens":5}`)},
					db.Message{SessionID: "codex-cloud:thread-1", Ordinal: 0, Role: "user", Content: "start", Timestamp: "2026-07-28T10:00:00Z"},
					db.Message{SessionID: "codex-cloud:thread-1", Ordinal: 1, Role: "assistant", Content: "end", Timestamp: "2026-07-28T10:03:00Z", Model: "model-a", TokenUsage: []byte(`{"output_tokens":7}`)},
				)

				day, err := d.ExportReportingDay(ctx, ReportingExportOptions{
					Date:          time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC),
					Now:           time.Date(2026, 7, 30, 0, 0, 0, 0, time.UTC),
					SchemaVersion: tt.schema,
					ByMachine:     true,
				})
				require.NoError(t, err)
				hour := day.Hours[10]
				assert.InDelta(t, 5, hour.Activity.Totals.AgentMinutes, 0.001)
				if !tt.wantAccount {
					assert.NotContains(t, hour.Machines, origin)
					assert.InDelta(t, 5, hour.Machines[host].Activity.Totals.AgentMinutes, 0.001)
					assert.EqualValues(t, 12, hour.Machines[host].Usage.Totals.OutputTokens)
					continue
				}
				assert.InDelta(t, 2, hour.Machines[host].Activity.Totals.AgentMinutes, 0.001)
				assert.EqualValues(t, 5, hour.Machines[host].Usage.Totals.OutputTokens)
				require.Contains(t, hour.Machines, origin)
				assert.InDelta(t, 3, hour.Machines[origin].Activity.Totals.AgentMinutes, 0.001)
				assert.EqualValues(t, 7, hour.Machines[origin].Usage.Totals.OutputTokens)
				accountDigests = append(accountDigests, hour.Machines[origin].Digest)
			}
			if tt.wantAccount {
				require.Len(t, accountDigests, 2)
				assert.Equal(t, accountDigests[0], accountDigests[1])
			}
		})
	}
}

// A Codex cloud chat whose working directory has no matching git repository
// resolves by root path with unknown remote status. Schemas 7 and 8 still emit
// it under codex-cloud-account:<key> in unscoped exports, while --project-key
// filters the account part by the requested project keys just like machine parts.
func TestCodexCloudRootPathSessionAccountReportingAndProjectScope(t *testing.T) {
	const (
		accountKey = "0f1e2d3c4b5a69788796a5b4c3d2e1f0"
		origin     = "codex-cloud-account:" + accountKey
		keyedPath  = "/data/sources/codex-cloud/" + accountKey + "/thread-workspace.jsonl.zstd"
	)
	date := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
	now := time.Date(2026, 7, 30, 0, 0, 0, 0, time.UTC)

	for _, schema := range []int{export.ReportingCursorSchemaVersion, export.ReportingTouchSchemaVersion} {
		t.Run(fmt.Sprintf("schema %d", schema), func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			require.NoError(t, artifactdb.New(d.DB).ConfigureArtifactLocalMachine(ctx, coretest.TestLocalInstallation))
			_, err := d.RawWriter().ExecContext(ctx, `
				INSERT INTO sessions(id,project,machine,agent,cwd,message_count,started_at,ended_at,file_path) VALUES
				('local-repo','repo-a','local','claude','/work/repo-a',2,'2026-07-28T10:00:00Z','2026-07-28T10:02:00Z',NULL),
				('codex-cloud:thread-ws','workspace','local','codex-cloud','/workspace',2,'2026-07-28T10:00:00Z','2026-07-28T10:03:00Z',?)`,
				keyedPath)
			require.NoError(t, err)
			coretest.InsertMessages(t, d.DB,
				db.Message{SessionID: "local-repo", Ordinal: 0, Role: "user", Content: "start", Timestamp: "2026-07-28T10:00:00Z"},
				db.Message{SessionID: "local-repo", Ordinal: 1, Role: "assistant", Content: "end", Timestamp: "2026-07-28T10:02:00Z", Model: "model-a", TokenUsage: []byte(`{"output_tokens":5}`)},
				db.Message{SessionID: "codex-cloud:thread-ws", Ordinal: 0, Role: "user", Content: "start", Timestamp: "2026-07-28T10:00:00Z"},
				db.Message{SessionID: "codex-cloud:thread-ws", Ordinal: 1, Role: "assistant", Content: "end", Timestamp: "2026-07-28T10:03:00Z", Model: "model-a", TokenUsage: []byte(`{"output_tokens":7}`)},
			)
			require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
				SessionID:        "local-repo",
				Project:          "repo-a",
				Machine:          "local",
				RootPath:         "/work/repo-a",
				GitRemote:        "https://github.com/example/repo-a.git",
				GitRemoteName:    "origin",
				RemoteResolution: export.ProjectResolutionResolved,
				ObservedAt:       date,
			}))
			require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
				SessionID:        "codex-cloud:thread-ws",
				Project:          "workspace",
				Machine:          "local",
				RootPath:         "/workspace",
				RemoteResolution: export.ProjectResolutionUnknown,
				ObservedAt:       date,
			}))

			var keySource, remoteResolution string
			require.NoError(t, d.Reader().QueryRow(ctx,
				`SELECT key_source, remote_resolution FROM session_project_identity_snapshots WHERE session_id = 'codex-cloud:thread-ws'`,
			).Scan(&keySource, &remoteResolution))
			assert.Equal(t, "root_path", keySource)
			assert.Equal(t, "unknown", remoteResolution)

			unscoped, err := d.ExportReportingDay(ctx, ReportingExportOptions{
				Date:          date,
				Now:           now,
				SchemaVersion: schema,
				ByMachine:     true,
			})
			require.NoError(t, err)
			hour := unscoped.Hours[10]
			require.Contains(t, hour.Machines, origin)
			assert.InDelta(t, 3, hour.Machines[origin].Activity.Totals.AgentMinutes, 0.001)
			assert.EqualValues(t, 7, hour.Machines[origin].Usage.Totals.OutputTokens)
			assert.InDelta(t, 2, hour.Machines[coretest.TestLocalInstallation].Activity.Totals.AgentMinutes, 0.001)
			assert.EqualValues(t, 5, hour.Machines[coretest.TestLocalInstallation].Usage.Totals.OutputTokens)

			require.NotEmpty(t, hour.Machines[coretest.TestLocalInstallation].Joint.Cells)
			require.NotEmpty(t, hour.Machines[origin].Joint.Cells)
			repoKey := hour.Machines[coretest.TestLocalInstallation].Joint.Cells[0].ProjectKey
			cloudKey := hour.Machines[origin].Joint.Cells[0].ProjectKey
			require.NotEmpty(t, repoKey)
			require.NotEmpty(t, cloudKey)
			require.NotEqual(t, repoKey, cloudKey)
			assert.Equal(t, export.ProjectResolutionResolved, hour.Joint.Projects[repoKey].Resolution)
			require.NotNil(t, hour.Joint.Projects[repoKey].Identity)
			assert.Equal(t, export.ProjectKindGitRemote, hour.Joint.Projects[repoKey].Identity.Kind)
			assert.Equal(t, export.ProjectResolutionUnknown, hour.Joint.Projects[cloudKey].Resolution)
			assert.Nil(t, hour.Joint.Projects[cloudKey].Identity)

			// Repository-scoped export keeps only the selected repository and
			// filters the unselected root-path cloud chat out of the account part.
			repoScoped, err := d.ExportReportingDay(ctx, ReportingExportOptions{
				Date:          date,
				Now:           now,
				SchemaVersion: schema,
				ByMachine:     true,
				ProjectKeys:   []string{repoKey},
			})
			require.NoError(t, err)
			scopedHour := repoScoped.Hours[10]
			assert.InDelta(t, 2, scopedHour.Activity.Totals.AgentMinutes, 0.001)
			assert.EqualValues(t, 5, scopedHour.Usage.Totals.OutputTokens)
			assert.InDelta(t, 2, scopedHour.Machines[coretest.TestLocalInstallation].Activity.Totals.AgentMinutes, 0.001)
			assert.False(t, scopedHour.Machines[origin].HasData)
			assert.Zero(t, scopedHour.Machines[origin].Activity.Totals.AgentMinutes)
			assert.Zero(t, scopedHour.Machines[origin].Usage.Totals.OutputTokens)

			// Selecting the cloud session's project key includes it under the account part.
			cloudScoped, err := d.ExportReportingDay(ctx, ReportingExportOptions{
				Date:          date,
				Now:           now,
				SchemaVersion: schema,
				ByMachine:     true,
				ProjectKeys:   []string{cloudKey},
			})
			require.NoError(t, err)
			cloudHour := cloudScoped.Hours[10]
			assert.InDelta(t, 3, cloudHour.Activity.Totals.AgentMinutes, 0.001)
			assert.EqualValues(t, 7, cloudHour.Usage.Totals.OutputTokens)
			assert.True(t, cloudHour.Machines[origin].HasData)
			assert.InDelta(t, 3, cloudHour.Machines[origin].Activity.Totals.AgentMinutes, 0.001)
			assert.EqualValues(t, 7, cloudHour.Machines[origin].Usage.Totals.OutputTokens)
			assert.False(t, cloudHour.Machines[coretest.TestLocalInstallation].HasData)
		})
	}
}

// Schema 7 reserves the account prefix, so a machine whose own ID starts
// with it cannot report under a Codex cloud account's key.
func TestCodexCloudAccountPrefixReservedForAccounts(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, artifactdb.New(d.DB).ConfigureArtifactLocalMachine(ctx, coretest.TestLocalInstallation))
	_, err := d.RawWriter().ExecContext(ctx, `
		INSERT INTO sessions(id,project,machine,agent,message_count,started_at,ended_at) VALUES
		('spoof','project','codex-cloud-account:0f1e2d3c4b5a69788796a5b4c3d2e1f0','claude',2,'2026-07-28T10:00:00Z','2026-07-28T10:02:00Z');
		INSERT INTO messages(session_id,ordinal,role,content,timestamp,model) VALUES
		('spoof',0,'user','start','2026-07-28T10:00:00Z',''),
		('spoof',1,'assistant','end','2026-07-28T10:02:00Z','model-a')`)
	require.NoError(t, err)
	day, err := d.ExportReportingDay(ctx, ReportingExportOptions{
		Date:          time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC),
		Now:           time.Date(2026, 7, 30, 0, 0, 0, 0, time.UTC),
		SchemaVersion: 7,
		ByMachine:     true,
	})
	require.NoError(t, err)
	hour := day.Hours[10]
	assert.NotContains(t, hour.Machines, "codex-cloud-account:0f1e2d3c4b5a69788796a5b4c3d2e1f0")
	const hashed = "machine:34e89babd9c2c4024b131bf70f880ed0500f62e7cca9f5e53e332b4d090a9f10"
	require.Contains(t, hour.Machines, hashed)
	assert.InDelta(t, 2, hour.Machines[hashed].Activity.Totals.AgentMinutes, 0.001)
}

func TestCodexCloudSessionCellsUseAccountSurvivor(t *testing.T) {
	t.Parallel()
	const local = "codex-cloud:thread-1"
	const imported = coretest.TestRemoteInstallation + "~" + local
	const account = "codex-cloud-account:0f1e2d3c4b5a69788796a5b4c3d2e1f0"
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, artifactdb.New(d.DB).ConfigureArtifactLocalMachine(ctx, coretest.TestLocalInstallation))
	_, err := d.RawWriter().ExecContext(ctx, `
		INSERT INTO sessions(id,project,machine,agent,message_count,started_at,ended_at,file_path) VALUES
		(?,'project','local','codex-cloud',3,'2026-07-28T05:00:00Z','2026-07-28T05:06:00Z',
			'/data/sources/codex-cloud/0f1e2d3c4b5a69788796a5b4c3d2e1f0/thread-1.jsonl.zstd'),
		(?,'project',?,'codex-cloud',2,'2026-07-28T05:00:00Z','2026-07-28T05:05:00Z',NULL);
		INSERT INTO codex_cloud_accounts(session_id,account_key) VALUES (?, '0f1e2d3c4b5a69788796a5b4c3d2e1f0')`,
		local, imported, coretest.TestRemoteInstallation, imported)
	require.NoError(t, err)
	coretest.InsertMessages(t, d.DB,
		db.Message{SessionID: local, Ordinal: 0, Role: "user", Content: "start", Timestamp: "2026-07-28T05:00:00Z"},
		db.Message{SessionID: local, Ordinal: 1, Role: "assistant", Content: "first", Timestamp: "2026-07-28T05:05:00Z", Model: "gpt-5-codex"},
		db.Message{SessionID: local, Ordinal: 2, Role: "assistant", Content: "next", Timestamp: "2026-07-28T05:06:00Z", Model: "gpt-5-codex"},
		db.Message{SessionID: imported, Ordinal: 0, Role: "user", Content: "start", Timestamp: "2026-07-28T05:00:00Z"},
		db.Message{SessionID: imported, Ordinal: 1, Role: "assistant", Content: "first", Timestamp: "2026-07-28T05:05:00Z", Model: "gpt-5-codex"},
	)
	for _, tc := range []struct {
		id     string
		tokens int
	}{{local, 50}, {imported, 200}} {
		require.NoError(t, d.ReplaceSessionUsageEvents(ctx, tc.id, []db.UsageEvent{{
			SessionID: tc.id, Source: "codex-cloud", Model: "gpt-5-codex", InputTokens: tc.tokens,
			OccurredAt: "2026-07-28T05:01:00Z", DedupKey: tc.id,
		}}))
	}
	opts := ReportingExportOptions{
		Date:          time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC),
		Now:           time.Date(2026, 7, 30, 0, 0, 0, 0, time.UTC),
		SchemaVersion: export.ReportingSessionSchemaVersion, ByMachine: true,
	}
	day, err := d.ExportReportingDay(ctx, opts)
	require.NoError(t, err)
	opts.groups.size = 1
	opts.groups.afterGroup = func(ids []string) {
		if ids[0] != local {
			return
		}
		_, err := d.Writer().Exec(ctx, "UPDATE usage_events SET input_tokens=300 WHERE session_id=?", local)
		assert.NoError(t, err)
	}
	during, err := d.ExportReportingDay(ctx, opts)
	require.NoError(t, err)
	opts.groups.afterGroup = nil
	after, err := d.ExportReportingDay(ctx, opts)
	require.NoError(t, err)
	assert.Equal(t, after.Digest, during.Digest)
	assert.Equal(t, int64(300), after.Hours[5].Machines[account].Usage.Totals.InputTokens)
	hour := day.Hours[5]
	type totals struct {
		minutes float64
		tokens  int64
	}
	collect := func(cells []export.ReportingCell) map[string]totals {
		result := make(map[string]totals)
		for _, cell := range cells {
			v := result[cell.SessionID]
			v.minutes += cell.AgentMinutes
			v.tokens += cell.Usage.InputTokens
			result[cell.SessionID] = v
		}
		return result
	}
	combined := collect(hour.Joint.Cells)
	require.Len(t, combined, 2)
	assert.InDelta(t, 6, combined[local].minutes, 0.001)
	assert.Equal(t, int64(50), combined[local].tokens)
	assert.InDelta(t, 5, combined[imported].minutes, 0.001)
	assert.Equal(t, int64(200), combined[imported].tokens)
	part := hour.Machines[account]
	require.NotNil(t, part.Joint)
	accountCells := collect(part.Joint.Cells)
	require.Len(t, accountCells, 1)
	assert.InDelta(t, 6, accountCells[local].minutes, 0.001)
	assert.Equal(t, int64(200), accountCells[local].tokens)
	assert.NotContains(t, accountCells, imported)
}

func TestCodexCloudCopiesMatchBetweenDayAndDigest(t *testing.T) {
	t.Parallel()
	const imported = coretest.TestRemoteInstallation + "~codex-cloud:thread-1"
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, artifactdb.New(d.DB).ConfigureArtifactLocalMachine(ctx, coretest.TestLocalInstallation))
	// The other computer watched the chat's first morning and captured its
	// usage. This computer's copy also holds the next day's turn, with a
	// smaller captured total. A one-day export of the second day loads only
	// this computer's copy, so it must still choose the copies that a digest
	// of both days chooses.
	_, err := d.RawWriter().ExecContext(ctx, `
		INSERT INTO sessions(id,project,machine,agent,message_count,started_at,ended_at,file_path) VALUES
		('codex-cloud:thread-1','project','local','codex-cloud',3,'2026-07-28T05:00:00Z','2026-07-29T00:10:00Z',
			'/data/sources/codex-cloud/0f1e2d3c4b5a69788796a5b4c3d2e1f0/thread-1.jsonl.zstd'),
		(?,'project',?,'codex-cloud',2,'2026-07-28T05:00:00Z','2026-07-28T05:05:00Z',NULL)`,
		imported, coretest.TestRemoteInstallation)
	require.NoError(t, err)
	_, err = d.RawWriter().ExecContext(ctx,
		`INSERT INTO codex_cloud_accounts(session_id, account_key) VALUES (?, '0f1e2d3c4b5a69788796a5b4c3d2e1f0')`, imported)
	require.NoError(t, err)
	coretest.InsertMessages(t, d.DB,
		db.Message{SessionID: "codex-cloud:thread-1", Ordinal: 0, Role: "user", Content: "start", Timestamp: "2026-07-28T05:00:00Z"},
		db.Message{SessionID: "codex-cloud:thread-1", Ordinal: 1, Role: "assistant", Content: "first", Timestamp: "2026-07-28T05:05:00Z", Model: "gpt-5-codex"},
		db.Message{SessionID: "codex-cloud:thread-1", Ordinal: 2, Role: "assistant", Content: "next", Timestamp: "2026-07-29T00:10:00Z", Model: "gpt-5-codex"},
		db.Message{SessionID: imported, Ordinal: 0, Role: "user", Content: "start", Timestamp: "2026-07-28T05:00:00Z"},
		db.Message{SessionID: imported, Ordinal: 1, Role: "assistant", Content: "first", Timestamp: "2026-07-28T05:05:00Z", Model: "gpt-5-codex"},
	)
	usage := func(session, key, at string, input, output int) db.UsageEvent {
		return db.UsageEvent{
			SessionID: session, Source: "codex-cloud", Model: "gpt-5-codex",
			InputTokens: input, OutputTokens: output, OccurredAt: at, DedupKey: key,
		}
	}
	require.NoError(t, d.ReplaceSessionUsageEvents(ctx, imported, []db.UsageEvent{
		usage(imported, "a", "2026-07-28T05:01:00Z", 100, 20),
		usage(imported, "b", "2026-07-28T05:04:00Z", 100, 20),
	}))
	require.NoError(t, d.ReplaceSessionUsageEvents(ctx, "codex-cloud:thread-1", []db.UsageEvent{
		usage("codex-cloud:thread-1", "c", "2026-07-29T00:10:00Z", 150, 30),
	}))

	from := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
	now := time.Date(2026, 7, 31, 0, 0, 0, 0, time.UTC)
	digests, err := d.ExportReportingDigest(ctx, ReportingDigestExportOptions{
		From: from, To: from.Add(24 * time.Hour), Now: now, SchemaVersion: 7, ByMachine: true,
	})
	require.NoError(t, err)
	require.Len(t, digests, 2)
	for i, digest := range digests {
		day, err := d.ExportReportingDay(ctx, ReportingExportOptions{
			Date: from.Add(time.Duration(i) * 24 * time.Hour), Now: now, SchemaVersion: 7, ByMachine: true,
		})
		require.NoError(t, err)
		assert.Equal(t, reportingDigestDayFromDay(day), digest)
	}
}

// An archive restored on another computer keeps its installation identity,
// which names the computer it came from. The new host's own sessions carry a
// configured machine identity. Its per-machine reports must name that host as
// local and report the restored history under the installation it came from,
// or the history would be claimed by two computers.
func TestReportingMachineNamesHostOfRestoredArchive(t *testing.T) {
	const hostMachine = "00112233445566778899aabbccddeeff"
	tests := []struct {
		name      string
		reporting string
		wantLocal string
	}{
		{"installation by default", "", coretest.TestLocalInstallation},
		{"configured host machine", hostMachine, hostMachine},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			require.NoError(t, artifactdb.New(d.DB).ConfigureArtifactLocalMachine(ctx, coretest.TestLocalInstallation))
			_, err := d.RawWriter().ExecContext(ctx, `
				INSERT INTO sessions(id,project,machine,agent,message_count,started_at,ended_at) VALUES
				('restored','project','local','claude',2,'2026-07-28T10:00:00Z','2026-07-28T10:02:00Z'),
				('host','project','`+hostMachine+`','claude',2,'2026-07-28T10:10:00Z','2026-07-28T10:13:00Z');
				INSERT INTO messages(session_id,ordinal,role,content,timestamp,model) VALUES
				('restored',0,'user','start','2026-07-28T10:00:00Z',''),
				('restored',1,'assistant','end','2026-07-28T10:02:00Z','model-a'),
				('host',0,'user','start','2026-07-28T10:10:00Z',''),
				('host',1,'assistant','end','2026-07-28T10:13:00Z','model-a')`)
			require.NoError(t, err)
			d.SetReportingMachine(tt.reporting)

			opts := ReportingExportOptions{
				Date:          time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC),
				Now:           time.Date(2026, 7, 30, 0, 0, 0, 0, time.UTC),
				SchemaVersion: 5,
				ByMachine:     true,
			}
			day, err := d.ExportReportingDay(ctx, opts)
			require.NoError(t, err)
			digests, err := d.ExportReportingDigest(ctx, ReportingDigestExportOptions{
				From: opts.Date, To: opts.Date, Now: opts.Now, SchemaVersion: 5, ByMachine: true,
			})
			require.NoError(t, err)
			require.Len(t, digests, 1)
			assert.Equal(t, day.Hours[10].Digest, digests[0].HourDigests[10])

			hour := day.Hours[10]
			assert.Equal(t, tt.wantLocal, hour.LocalMachineID)
			require.Contains(t, hour.Machines, coretest.TestLocalInstallation)
			require.Contains(t, hour.Machines, hostMachine)
			assert.InDelta(t, 2, hour.Machines[coretest.TestLocalInstallation].Activity.Totals.AgentMinutes, 0.001)
			assert.InDelta(t, 3, hour.Machines[hostMachine].Activity.Totals.AgentMinutes, 0.001)
		})
	}
}
