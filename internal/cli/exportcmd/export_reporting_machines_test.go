package exportcmd

import (
	"database/sql"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/dbtest"
)

// A copied archive must retain the originating machines before aggregation.
// Filtering or annotating the already combined totals cannot recover them.
func TestExportReportingByMachine(t *testing.T) {
	dataDir := clitest.DataDir(t)
	database := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
	require.NoError(t, database.ConfigureArtifactLocalMachine(t.Context(), "origin-a"))
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `
			INSERT INTO archive_metadata(key, value) VALUES ('archive_id', 'machine-test-archive')
			ON CONFLICT(key) DO UPDATE SET value=excluded.value;
			INSERT INTO sessions(id, project, machine, agent, message_count, started_at, ended_at) VALUES
			('native', 'same-project', 'origin-a', 'claude', 2, '2026-07-28T10:00:00Z', '2026-07-28T10:01:00Z'),
			('imported', 'same-project', 'origin-b', 'claude', 2, '2026-07-28T10:00:00Z', '2026-07-28T10:02:00Z');
			INSERT INTO messages(session_id, ordinal, role, content, timestamp, model) VALUES
			('native', 0, 'user', 'start', '2026-07-28T10:00:00Z', ''),
			('native', 1, 'assistant', 'end', '2026-07-28T10:01:00Z', 'model-a'),
			('imported', 0, 'user', 'start', '2026-07-28T10:00:00Z', ''),
			('imported', 1, 'assistant', 'end', '2026-07-28T10:02:00Z', 'model-a');
			INSERT INTO usage_events(session_id, source, model, output_tokens, occurred_at, dedup_key) VALUES
			('native', 'fixture', 'model-a', 100, '2026-07-28T10:01:00Z', 'native'),
			('imported', 'fixture', 'model-a', 900, '2026-07-28T10:02:00Z', 'imported');
			INSERT INTO cursor_usage_events(occurred_at, model, output_tokens, dedup_key)
			VALUES ('2026-07-28T10:03:00Z', 'standalone', 17, 'standalone');`)
		return err
	}))
	require.NoError(t, database.Close())

	now := time.Date(2026, 7, 29, 12, 0, 0, 0, time.UTC)
	stdout, _, err := clitest.ExecuteExportSessionsCommand(newExportReportingTestRoot(now),
		"export", "day", "--schema-version", "5", "--by-machine", "2026-07-28")
	require.NoError(t, err)
	type machineHour struct {
		LocalMachineID string                 `json:"local_machine_id"`
		Machines       map[string]machineHour `json:"machines"`
		Usage          struct {
			Totals struct {
				OutputTokens int64 `json:"output_tokens"`
			} `json:"totals"`
		} `json:"usage"`
	}
	var day struct {
		Hours []machineHour `json:"hours"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &day))
	require.Len(t, day.Hours, 24)
	assert.Equal(t, "origin-a", day.Hours[0].LocalMachineID)
	assert.Contains(t, day.Hours[0].Machines, "origin-a", "quiet native hours must replace stale imported copies too")
	assert.EqualValues(t, 1017, day.Hours[10].Usage.Totals.OutputTokens)
	assert.EqualValues(t, 100, day.Hours[10].Machines["origin-a"].Usage.Totals.OutputTokens)
	assert.EqualValues(t, 900, day.Hours[10].Machines["origin-b"].Usage.Totals.OutputTokens)
	assert.EqualValues(t, 17, day.Hours[10].Machines["archive:machine-test-archive"].Usage.Totals.OutputTokens)
}

// An archive restored on another computer names that computer as its
// installation. reporting_machine_id names the host it runs on now, so the
// host's own sessions report as local and the restored history keeps its origin.
func TestExportReportingByMachineUsesConfiguredReportingMachine(t *testing.T) {
	const host = "00112233445566778899aabbccddeeff"
	dataDir := clitest.DataDir(t)
	require.NoError(t, os.WriteFile(filepath.Join(dataDir, "config.toml"),
		[]byte("reporting_machine_id = \""+host+"\"\n"), 0o600))
	database := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
	require.NoError(t, database.ConfigureArtifactLocalMachine(t.Context(), "origin-a"))
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `
			INSERT INTO sessions(id, project, machine, agent, message_count, started_at, ended_at) VALUES
			('restored', 'same-project', 'local', 'claude', 2, '2026-07-28T10:00:00Z', '2026-07-28T10:01:00Z'),
			('host', 'same-project', '`+host+`', 'claude', 2, '2026-07-28T10:00:00Z', '2026-07-28T10:02:00Z');
			INSERT INTO messages(session_id, ordinal, role, content, timestamp, model) VALUES
			('restored', 0, 'user', 'start', '2026-07-28T10:00:00Z', ''),
			('restored', 1, 'assistant', 'end', '2026-07-28T10:01:00Z', 'model-a'),
			('host', 0, 'user', 'start', '2026-07-28T10:00:00Z', ''),
			('host', 1, 'assistant', 'end', '2026-07-28T10:02:00Z', 'model-a');
			INSERT INTO usage_events(session_id, source, model, output_tokens, occurred_at, dedup_key) VALUES
			('restored', 'fixture', 'model-a', 100, '2026-07-28T10:01:00Z', 'restored'),
			('host', 'fixture', 'model-a', 900, '2026-07-28T10:02:00Z', 'host');`)
		return err
	}))
	require.NoError(t, database.Close())

	now := time.Date(2026, 7, 29, 12, 0, 0, 0, time.UTC)
	stdout, _, err := clitest.ExecuteExportSessionsCommand(newExportReportingTestRoot(now),
		"export", "hour", "--schema-version", "5", "--by-machine", "2026-07-28-10")
	require.NoError(t, err)
	var hour struct {
		LocalMachineID string `json:"local_machine_id"`
		Machines       map[string]struct {
			Usage struct {
				Totals struct {
					OutputTokens int64 `json:"output_tokens"`
				} `json:"totals"`
			} `json:"usage"`
		} `json:"machines"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &hour))
	assert.Equal(t, host, hour.LocalMachineID)
	assert.EqualValues(t, 900, hour.Machines[host].Usage.Totals.OutputTokens)
	assert.EqualValues(t, 100, hour.Machines["origin-a"].Usage.Totals.OutputTokens)
}

func TestExportReportingCursorAccountHour(t *testing.T) {
	dataDir := clitest.DataDir(t)
	database := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
	require.NoError(t, database.ConfigureArtifactLocalMachine(t.Context(), "origin-a"))
	event := db.CursorUsageEvent{OccurredAt: "2026-07-28T10:04:00Z", Model: "model-b", OutputTokens: 10, ConversationID: "conversation-a"}
	require.NoError(t, database.InsertCursorUsageEvents(t.Context(), []db.CursorUsageEvent{event}))
	require.NoError(t, database.RecordCursorAccountPoll(t.Context(), map[string][]string{"12": {db.CursorUsageEventDedupKey(event)}}, time.Date(2026, 7, 29, 0, 0, 0, 0, time.UTC), []usagedb.CursorAccountHour{{UserID: "12", Start: time.Date(2026, 7, 28, 10, 0, 0, 0, time.UTC)}}))
	require.NoError(t, database.Close())
	now := time.Date(2026, 7, 29, 12, 0, 0, 0, time.UTC)
	legacy, _, err := clitest.ExecuteExportSessionsCommand(newExportReportingTestRoot(now), "export", "hour", "--schema-version", "6", "--by-machine", "2026-07-28-10")
	require.NoError(t, err)
	var old struct {
		Machines map[string]any `json:"machines"`
	}
	require.NoError(t, json.Unmarshal([]byte(legacy), &old))
	assert.Contains(t, old.Machines, "cursor-account:12")
	out, _, err := clitest.ExecuteExportSessionsCommand(newExportReportingTestRoot(now), "export", "hour", "--schema-version", "7", "--by-machine", "2026-07-28-10")
	require.NoError(t, err)
	var result struct {
		Machines     map[string]any `json:"machines"`
		CursorEvents []any          `json:"cursor_events"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &result))
	require.Len(t, result.CursorEvents, 1)
}
