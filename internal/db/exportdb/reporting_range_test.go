package exportdb

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/db/usagedb"

	"go.kenn.io/agentsview/internal/db/analyticsdb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestReportingRangeCoversDatedReportingSources(t *testing.T) {
	for _, tt := range []struct {
		name string
		seed string
		want string
	}{
		{name: "empty"},
		{
			name: "subagent activity",
			seed: `INSERT INTO sessions(id, project, machine, agent, message_count, relationship_type, started_at)
				VALUES('child', 'project-a', 'local', 'agent-a', 1, 'subagent', '2024-01-02T10:00:00Z')`,
			want: "2024-01-02",
		},
		{
			name: "old activity message",
			seed: `INSERT INTO sessions(id, project, machine, agent, message_count, started_at)
				VALUES('session-a', 'project-a', 'local', 'agent-a', 1, '2026-07-28T10:00:00Z');
				INSERT INTO messages(session_id, ordinal, role, content, timestamp)
				VALUES('session-a', 0, 'user', 'example', '2024-02-03T10:00:00Z')`,
			want: "2024-02-03",
		},
		{
			name: "old usage message without activity",
			seed: `INSERT INTO sessions(id, project, machine, agent, started_at)
				VALUES('session-a', 'project-a', 'local', 'agent-a', '2026-07-28T10:00:00Z');
				INSERT INTO messages(session_id, ordinal, role, content, timestamp, model, token_usage)
				VALUES('session-a', 0, 'assistant', '', '2024-03-04T10:00:00Z', 'model-a', '{"output_tokens":1}')`,
			want: "2024-03-04",
		},
		{
			name: "usage event without activity",
			seed: `INSERT INTO sessions(id, project, machine, agent, started_at)
				VALUES('session-a', 'project-a', 'local', 'agent-a', '2026-07-28T10:00:00Z');
				INSERT INTO usage_events(session_id, source, model, occurred_at, output_tokens)
				VALUES('session-a', 'fixture', 'model-a', '2024-04-05T10:00:00Z', 1)`,
			want: "2024-04-05",
		},
		{
			name: "first eligible normalized usage event",
			seed: `INSERT INTO sessions(id, project, machine, agent)
				VALUES('session-a', 'project-a', 'local', 'agent-a');
				INSERT INTO usage_events(session_id, source, model, occurred_at, occurred_at_us) VALUES
				('session-a', 'fixture', '', '2024-01-01T00:00:00Z', 1704067200000000),
				('session-a', 'fixture', 'model-a', '2024-01-03T01:00:00+01:00', 1704240000000000)`,
			want: "2024-01-03",
		},
		{
			name: "usage fallback to session start",
			seed: `INSERT INTO sessions(id, project, machine, agent, started_at)
				VALUES('session-a', 'project-a', 'local', 'agent-a', '2024-05-06T10:00:00Z');
				INSERT INTO usage_events(session_id, source, model, output_tokens)
				VALUES('session-a', 'fixture', 'model-a', 1)`,
			want: "2024-05-06",
		},
		{
			name: "standalone usage ordered by UTC instant",
			seed: `INSERT INTO cursor_usage_events(occurred_at, model, output_tokens) VALUES
				('2024-06-07T23:30:00-02:00', 'model-a', 1),
				('2024-06-08T00:30:00+02:00', 'model-a', 1)`,
			want: "2024-06-07",
		},
		{
			name: "standalone usage without a model",
			seed: `INSERT INTO cursor_usage_events(agent, occurred_at, model, output_tokens)
				VALUES('grok', '2024-06-07T12:00:00Z', '', 1)`,
			want: "2024-06-07",
		},
		{
			name: "terminal tool execution",
			seed: `INSERT INTO sessions(id, project, machine, agent, message_count, started_at)
				VALUES('session-a', 'project-a', 'local', 'agent-a', 1, '2026-07-28T10:00:00Z');
				INSERT INTO tool_result_events(session_id, tool_call_message_ordinal, source, status, content, timestamp)
				VALUES('session-a', 0, 'tool_execution', 'completed', '', '2024-07-08T10:00:00Z')`,
			want: "2024-07-08",
		},
		{
			name: "untimed session creation fallback",
			seed: `INSERT INTO sessions(id, project, machine, agent, message_count, started_at, created_at)
				VALUES('session-a', 'project-a', 'local', 'agent-a', 1, '', '2024-08-09T10:00:00Z')`,
			want: "2024-08-09",
		},
		{
			name: "unreportable rows are empty",
			seed: `INSERT INTO sessions(id, project, machine, agent, message_count, started_at, deleted_at) VALUES
				('deleted', 'project-a', 'local', 'agent-a', 1, '2024-01-01T00:00:00Z', '2026-01-01T00:00:00Z'),
				('usage-only', 'project-a', 'local', 'agent-a', 0, '2024-01-01T00:00:00Z', NULL);
				INSERT INTO messages(session_id, ordinal, role, content, timestamp, model, token_usage) VALUES
				('deleted', 0, 'assistant', '', '2024-01-01T00:00:00Z', 'model-a', '{"output_tokens":1}'),
				('usage-only', 0, 'assistant', '', '2024-01-01T00:00:00Z', '<synthetic>', '{"output_tokens":1}');
				INSERT INTO usage_events(session_id, source, model, occurred_at) VALUES
				('deleted', 'fixture', 'model-a', '2024-01-01T00:00:00Z'),
				('usage-only', 'fixture', '', '2024-01-01T00:00:00Z');
				INSERT INTO cursor_usage_events(occurred_at, model) VALUES
				('malformed', 'model-a'),
				('2026-07-29T14:00:00Z', 'model-a')`,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := testDB(t)
			if tt.seed != "" {
				_, err := d.Writer().ExecContext(t.Context(), tt.seed)
				require.NoError(t, err)
			}
			got, err := d.ExportReportingRange(t.Context(), time.Date(2026, 7, 29, 9, 37, 0, 0, time.FixedZone("offset", -5*60*60)))
			require.NoError(t, err)
			assert.Equal(t, "2026-07-29T14:00:00Z", got.ClosedThrough)
			if tt.want == "" {
				assert.Nil(t, got.EarliestDate)
			} else {
				require.NotNil(t, got.EarliestDate)
				assert.Equal(t, tt.want, *got.EarliestDate)
			}
		})
	}
}

func TestReportingRangeUntimedEvidence(t *testing.T) {
	for _, source := range []struct {
		name         string
		messageCount int
		insert       string
	}{
		{
			name: "usage message",
			insert: `INSERT INTO messages(session_id, ordinal, role, content, timestamp, model, token_usage)
				VALUES('session-a', 0, 'assistant', '', ?, 'model-a', '{"output_tokens":1}')`,
		},
		{
			name: "usage event",
			insert: `INSERT INTO usage_events(session_id, source, model, occurred_at, output_tokens)
				VALUES('session-a', 'fixture', 'model-a', ?, 1)`,
		},
		{
			name:         "terminal tool execution",
			messageCount: 1,
			insert: `INSERT INTO tool_result_events(session_id, tool_call_message_ordinal, source, status, content, timestamp)
				VALUES('session-a', 0, 'tool_execution', 'completed', '', ?)`,
		},
	} {
		for _, timestamps := range []struct {
			name    string
			event   any
			started any
			want    string
		}{
			{name: "null timestamps", want: "2024-08-09"},
			{name: "empty timestamps", event: "", started: "", want: "2024-08-09"},
			{name: "session start takes precedence", event: "", started: "2024-09-10T10:00:00Z", want: "2024-09-10"},
		} {
			t.Run(source.name+"/"+timestamps.name, func(t *testing.T) {
				d := testDB(t)
				_, err := d.Writer().ExecContext(t.Context(), `
					INSERT INTO sessions(id, project, machine, agent, message_count, started_at, created_at)
					VALUES('session-a', 'project-a', 'local', 'agent-a', ?, ?, '2024-08-09T10:00:00Z')`,
					source.messageCount, timestamps.started)
				require.NoError(t, err)
				_, err = d.Writer().ExecContext(t.Context(), source.insert, timestamps.event)
				require.NoError(t, err)
				got, err := d.ExportReportingRange(t.Context(), time.Date(2026, 7, 29, 14, 37, 0, 0, time.UTC))
				require.NoError(t, err)
				require.NotNil(t, got.EarliestDate)
				assert.Equal(t, timestamps.want, *got.EarliestDate)
			})
		}
	}
}

func TestReportingRangeWithoutCursorUsageTable(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	_, err := d.Writer().ExecContext(t.Context(), `
		DROP TABLE cursor_usage_events;
		INSERT INTO sessions(id, project, machine, agent, message_count, started_at)
		VALUES('session-a', 'project-a', 'local', 'agent-a', 1, '2024-01-02T10:00:00Z')`)
	require.NoError(t, err)
	path := d.Path()
	require.NoError(t, d.Close())
	readOnlyCore, err := db.OpenReadOnly(t.Context(), path)
	readOnly := New(analyticsdb.New(usagedb.New(readOnlyCore)))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, readOnly.Close()) })
	got, err := readOnly.ExportReportingRange(t.Context(), time.Date(2026, 7, 29, 14, 37, 0, 0, time.UTC))
	require.NoError(t, err)
	require.NotNil(t, got.EarliestDate)
	assert.Equal(t, "2024-01-02", *got.EarliestDate)
	assert.Equal(t, "2026-07-29T14:00:00Z", got.ClosedThrough)
}

func TestReportingRangeSeeksEventHours(t *testing.T) {
	t.Parallel()
	assertReportingRangeSeeks(t, testDB(t).DB)
}

func assertReportingRangeSeeks(t *testing.T, d *db.DB) {
	t.Helper()
	plan := strings.Join(coretest.ExplainQueryPlan(t, d, reportingRangeSQL(true, true)), "\n")
	assert.Contains(t, plan, "idx_usage_events_occurred_us (occurred_at_us>?)")
	for _, index := range []string{"idx_messages_reporting_hour", "idx_tool_result_events_reporting_hour"} {
		assert.Contains(t, plan, index+" (<expr>>?)")
		assert.Contains(t, plan, index+" (<expr>=?)")
	}
}

func TestReportingRangeBeforeAndAfterIndexBuild(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	_, err := d.Writer().ExecContext(ctx, `
		DROP INDEX idx_messages_reporting_hour;
		DROP INDEX idx_tool_result_events_reporting_hour;
		INSERT INTO sessions(id, project, machine, agent, message_count, started_at, deleted_at) VALUES
			('deleted', 'sample', 'local', 'agent', 1, '2024-01-01T00:00:00Z', '2025-01-01T00:00:00Z'),
			('active', 'sample', 'local', 'agent', 3, '2025-01-01T00:00:00Z', NULL);
		INSERT INTO messages(session_id, ordinal, role, content, timestamp) VALUES
			('deleted', 0, 'user', '', '2024-01-01T00:00:00Z'),
			('active', 0, 'user', '', '2024-02-31T01:00:00Z'),
			('active', 1, 'user', '', '2024-04-02T23:59:59.999999999Z'),
			('active', 2, 'user', '', '2024-04-03T01:30:00+03:00')`)
	require.NoError(t, err)
	now := time.Date(2026, 7, 29, 14, 37, 0, 0, time.UTC)
	check := func(store *Export, want string) {
		t.Helper()
		got, err := store.ExportReportingRange(ctx, now)
		require.NoError(t, err)
		require.NotNil(t, got.EarliestDate)
		assert.Equal(t, want, *got.EarliestDate)
	}
	check(d, "2024-04-02")
	path, policy := d.Path(), d.ArchiveContent()
	require.NoError(t, d.Close())
	reopened, err := db.OpenDaemonWithProgress(ctx, path, policy, nil)
	require.NoError(t, err)
	d = New(analyticsdb.New(usagedb.New(reopened)))
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	require.True(t, d.DeferredMaintenancePending())
	reader, err := db.OpenReadOnly(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reader.Close()) })
	check(New(analyticsdb.New(usagedb.New(reader))), "2024-04-02")
	require.NoError(t, d.RunDeferredMaintenance(ctx))
	check(New(analyticsdb.New(usagedb.New(reader))), "2024-04-02")
	assertReportingRangeSeeks(t, reader)
	_, err = d.Writer().ExecContext(ctx, `UPDATE messages SET timestamp = '2024-04-02T00:30:00+02:00'
		WHERE session_id = 'active' AND ordinal = 2`)
	require.NoError(t, err)
	check(d, "2024-04-01")
	_, err = d.Writer().ExecContext(ctx, `DELETE FROM messages WHERE session_id = 'active' AND ordinal = 2`)
	require.NoError(t, err)
	check(d, "2024-04-02")
}

func BenchmarkReportingRange(b *testing.B) {
	for _, count := range []int{1000, 100000} {
		b.Run(fmt.Sprintf("messages_%d", count), func(b *testing.B) {
			d := testDB(b)
			_, err := d.Writer().Exec(b.Context(), `INSERT INTO sessions(id, project, machine, agent, message_count, started_at)
				VALUES('session-a', 'project-a', 'local', 'agent-a', ?, '2024-01-02T00:00:00Z')`, count)
			require.NoError(b, err)
			_, err = d.Writer().Exec(b.Context(), `WITH RECURSIVE n(i) AS (
				VALUES(0) UNION ALL SELECT i + 1 FROM n WHERE i + 1 < ?
			) INSERT INTO messages(session_id, ordinal, role, content, timestamp)
				SELECT 'session-a', i, 'assistant', '', '2024-01-02T10:00:00Z' FROM n`, count)
			require.NoError(b, err)
			now := time.Date(2026, 7, 29, 14, 37, 0, 0, time.UTC)
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				got, err := d.ExportReportingRange(b.Context(), now)
				require.NoError(b, err)
				require.NotNil(b, got.EarliestDate)
				require.Equal(b, "2024-01-02", *got.EarliestDate)
			}
		})
	}
}
