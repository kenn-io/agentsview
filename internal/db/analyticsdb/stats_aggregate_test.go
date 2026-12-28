package analyticsdb

import (
	"testing"

	"go.kenn.io/agentsview/internal/db/listingdb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestStatsTotalsIncludeCanonicalRootsAndContinuations(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	stats, err := d.GetStats(ctx, false, false)
	require.NoError(t, err)
	assert.Equal(t, Stats{}, stats)

	for _, row := range []struct {
		id, project, machine, started, relationship string
		parent                                      *string
		messages, users                             int
		automated                                   bool
		deleted                                     *string
	}{
		{"human", "project-a", "machine-a", "2026-01-04T00:00:00Z", "", nil, 10, 5, false, nil},
		{"one-shot", "project-a", "machine-b", "2026-01-03T00:00:00Z", "", nil, 3, 1, false, nil},
		{"automated", "project-b", "machine-b", "2026-01-02T00:00:00Z", "", nil, 4, 1, true, nil},
		{"automated-multi", "project-b", "machine-c", "2026-01-01T00:00:00Z", "", nil, 6, 3, true, nil},
		{"empty", "excluded", "excluded", "2025-01-01T00:00:00Z", "", nil, 0, 0, false, nil},
		{"fork", "orphan-project", "orphan-machine", "2025-01-01T00:00:00Z", "fork", nil, 100, 50, false, nil},
		{"orphan", "orphan-project", "orphan-machine", "2025-01-01T00:00:00Z", "subagent", new("missing-parent"), 100, 50, false, nil},
		{"orphan-one-shot", "orphan-one-shot-project", "orphan-one-shot-machine", "2026-01-01T00:00:00Z", "subagent", new("missing-parent"), 3, 1, false, nil},
		{"parented-child", "excluded", "excluded", "2025-01-01T00:00:00Z", "subagent", new("human"), 100, 50, false, nil},
		{"continuation", "project-a", "machine-a", "2026-01-05T00:00:00Z", "continuation", new("human"), 2, 2, false, nil},
		{"deleted", "excluded", "excluded", "2025-01-01T00:00:00Z", "", nil, 100, 50, false, new("2026-02-01T00:00:00Z")},
	} {
		_, err := d.Writer().ExecContext(ctx, `INSERT INTO sessions
			(id, project, machine, agent, started_at, relationship_type,
			 message_count, user_message_count, is_automated, deleted_at, parent_session_id)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, row.id, row.project, row.machine, "claude",
			row.started, row.relationship, row.messages, row.users, row.automated, row.deleted, row.parent)
		require.NoError(t, err)
	}
	for _, tc := range []struct {
		name               string
		oneShot, automated bool
		want               Stats
	}{
		{"all", false, false, Stats{
			SessionCount: 7, MessageCount: 228,
			ProjectCount: 4, MachineCount: 5,
			EarliestSession: new("2025-01-01T00:00:00Z"),
		}},
		{"exclude one-shot", true, false, Stats{
			SessionCount: 5, MessageCount: 222,
			ProjectCount: 3, MachineCount: 4,
			EarliestSession: new("2025-01-01T00:00:00Z"),
		}},
		{"exclude automated", false, true, Stats{
			SessionCount: 5, MessageCount: 218,
			ProjectCount: 3, MachineCount: 4,
			EarliestSession: new("2025-01-01T00:00:00Z"),
		}},
		{"exclude both", true, true, Stats{
			SessionCount: 3, MessageCount: 212,
			ProjectCount: 2, MachineCount: 2,
			EarliestSession: new("2025-01-01T00:00:00Z"),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := d.GetStats(ctx, tc.oneShot, tc.automated)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
			index, err := listingdb.New(d.DB).GetSidebarSessionIndex(ctx, db.SessionFilter{ExcludeOneShot: tc.oneShot, ExcludeAutomated: tc.automated})
			require.NoError(t, err)
			assert.Equal(t, index.Total, got.SessionCount)
		})
	}
}

func TestStatsCountContinuationThroughAutomatedWorker(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "launcher", "project", func(s *db.Session) { s.MessageCount = 4 })
	coretest.InsertSession(t, d.DB, "worker", "project", func(s *db.Session) {
		s.Entrypoint = "sdk-cli"
		s.FirstMessage = new("You are a code reviewer. Review the code.")
		s.MessageCount = 2
	})
	_, err := d.SetSessionExternalParent(t.Context(), "worker", "launcher")
	require.NoError(t, err)
	coretest.InsertSession(t, d.DB, "human", "project", func(s *db.Session) {
		s.ParentSessionID = new("worker")
		s.RelationshipType = "continuation"
		s.MessageCount = 2
	})
	stats, err := d.GetStats(t.Context(), false, true)
	require.NoError(t, err)
	assert.Equal(t, 1, stats.SessionCount)
}

func TestStatsCountContinuationOfTrashedSession(t *testing.T) {
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "older", "project")
	coretest.InsertSession(t, d.DB, "newer", "project", func(s *db.Session) {
		s.ParentSessionID = new("older")
		s.RelationshipType = "continuation"
		s.MessageCount = 2
	})
	require.NoError(t, d.SoftDeleteSession(t.Context(), "older"))
	stats, err := d.GetStats(t.Context(), false, false)
	require.NoError(t, err)
	assert.Equal(t, 1, stats.SessionCount)
}
