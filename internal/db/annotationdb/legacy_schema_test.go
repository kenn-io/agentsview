package annotationdb

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestOpenLegacySchemasPreservesArchiveAndRequestsResync(t *testing.T) {
	tests := []struct {
		name            string
		schema          string
		wantInsightDate string
		userVersion     int
		wantVersion     int
	}{
		{
			name:        "pre-parent-link archive",
			schema:      coretest.PreParentLegacySchema,
			userVersion: db.ArchiveOnlyVersionBase + 125,
			wantVersion: 125,
		},
		{
			name:            "v0.6 archive with range insight",
			schema:          coretest.V06LegacySchema,
			wantInsightDate: "2026-02-23",
			userVersion:     db.DataVersion,
			wantVersion:     db.FullRebuildDataVersion() - 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "legacy.db")
			conn, err := sql.Open("sqlite3", db.MakeDSN(path, false))
			require.NoError(t, err)
			conn.SetMaxOpenConns(1)

			_, err = conn.ExecContext(t.Context(), tc.schema)
			require.NoError(t, err)
			_, err = conn.ExecContext(t.Context(), coretest.LegacyArchiveRows)
			require.NoError(t, err)
			if tc.wantInsightDate != "" {
				_, err = conn.ExecContext(t.Context(), `
					INSERT INTO insights (
						id, type, date_from, date_to, project,
						agent, model, prompt, content
					) VALUES (
						1, 'daily', '2026-02-23', '2026-02-23',
						'project-a', 'claude', 'model-a',
						'summarize', 'archived insight'
					)`)
				require.NoError(t, err)
			}
			_, err = conn.ExecContext(t.Context(), fmt.Sprintf(
				"PRAGMA user_version = %d", tc.userVersion,
			))
			require.NoError(t, err)
			if tc.userVersion >= db.ArchiveOnlyVersionBase {
				_, err = conn.ExecContext(t.Context(), `CREATE TABLE archive_metadata (key TEXT PRIMARY KEY, value TEXT NOT NULL, created_at TEXT, updated_at TEXT); INSERT INTO archive_metadata(key,value) VALUES ('archive_only','1')`)
				require.NoError(t, err)
			}
			require.NoError(t, conn.Close())

			dCore, err := db.Open(t.Context(), path)
			require.NoError(t, err)
			d := New(dCore)
			var freshnessIndex int
			require.NoError(t, d.Reader().QueryRow(t.Context(), "SELECT count(*) FROM sqlite_master WHERE type = 'index' AND name = 'idx_sessions_source_freshness'").Scan(&freshnessIndex))
			assert.Equal(t, 1, freshnessIndex)
			assert.True(t, d.NeedsResync())
			version, only, err := db.ReadUserVersion(t.Context(), d.Reader())
			require.NoError(t, err)
			_, archiveOnly := db.DecodeUserVersion(tc.userVersion)
			assert.Equal(t, tc.wantVersion, version, "repair preserves source-version provenance")
			assert.Equal(t, archiveOnly, only)

			session := coretest.RequireSessionExists(t, d.DB, "legacy-session")
			assert.Equal(t, "project-a", session.Project)
			require.NotNil(t, session.FirstMessage)
			assert.Equal(t, "archived prompt", *session.FirstMessage)

			messages, err := d.GetMessages(
				t.Context(), "legacy-session", 0, 10, true,
			)
			require.NoError(t, err)
			require.Len(t, messages, 1)
			require.Len(t, messages[0].ToolCalls, 1)
			assert.Equal(t, "Read", messages[0].ToolCalls[0].ToolName)

			if tc.wantInsightDate != "" {
				var dateFrom, dateTo string
				err = d.Reader().QueryRow(t.Context(), `
					SELECT date_from, date_to FROM insights WHERE id = 1
				`).Scan(&dateFrom, &dateTo)
				require.NoError(t, err)
				assert.Equal(t, tc.wantInsightDate, dateFrom)
				assert.Equal(t, tc.wantInsightDate, dateTo)

				id, err := d.InsertInsight(t.Context(), Insight{
					Type:     "daily",
					DateFrom: "2026-07-14",
					DateTo:   "2026-07-14",
					Agent:    "claude",
					Content:  "new insight",
				})
				require.NoError(t, err)
				inserted, err := d.GetInsight(t.Context(), id)
				require.NoError(t, err)
				require.NotNil(t, inserted)
				assert.Equal(t, "2026-07-14", inserted.DateFrom)
				assert.Equal(t, "2026-07-14", inserted.DateTo)
				assert.Equal(t, "new insight", inserted.Content)

				coretest.RequireIndexColumns(t, d.DB, "idx_insights_lookup", []string{
					"type", "date_from", "date_to", "project",
				})
			}

			requireLegacyRepairIndexes(t, New(d.DB))
			require.NoError(t, d.Close())

			reopened, err := db.Open(t.Context(), path)
			require.NoError(t, err)
			defer reopened.Close()
			require.True(t, reopened.NeedsResync())
		})
	}
	for _, tc := range []struct {
		version     int
		archiveOnly bool
	}{
		{db.UsageCounterFillVersionBase + db.DataVersion, false},
		{db.UsageCounterFillVersionBase + db.ArchiveOnlyVersionBase + db.DataVersion, true},
	} {
		decoded, archiveOnly := db.DecodeUserVersion(tc.version)
		assert.Equal(t, db.DataVersion, decoded)
		assert.Equal(t, tc.archiveOnly, archiveOnly)
	}
	d := testDB(t)
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
		if err := db.SetUsageCounterFillVersion(t.Context(), tx, true); err != nil {
			return err
		}
		return db.WriteUserVersion(t.Context(), tx, 168)
	}))
	var version int
	require.NoError(t, d.Reader().QueryRow(t.Context(), `PRAGMA user_version`).Scan(&version))
	assert.Equal(t, db.UsageCounterFillVersionBase+168, version)
}

func requireLegacyRepairIndexes(t *testing.T, d *Annotation) {
	t.Helper()
	for _, name := range []string{
		"idx_sessions_parent",
		"idx_sessions_user_message_count",
		"idx_tool_calls_skill",
		"idx_tool_calls_subagent",
		"idx_insights_lookup",
	} {
		var count int
		err := d.Reader().QueryRow(t.Context(), `
			SELECT count(*) FROM sqlite_master
			WHERE type = 'index' AND name = ?
		`, name).Scan(&count)
		require.NoError(t, err)
		assert.Equal(t, 1, count, "index %s", name)
	}
}
