package db

import (
	"encoding/base64"
	"encoding/json/v2"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/export"
)

func TestSessionExportFolderCursorCompatibility(t *testing.T) {
	d := testSessionExportDB(t)
	ctx := t.Context()
	_, err := d.getWriter().ExecContext(ctx, `INSERT OR REPLACE INTO pg_sync_state (key, value) VALUES ('artifact_local_installation_id', 'this-machine')`)
	require.NoError(t, err)
	d.SetReportingMachine("this-machine")
	for _, s := range []Session{
		{ID: "a", Project: "p", Machine: "local", StartCwd: "/picked", StartedAt: Ptr("2026-01-01T00:00:00Z"), MessageCount: 1},
		{ID: "b", Project: "p", Machine: "local", StartCwd: "/other", StartedAt: Ptr("2026-01-02T00:00:00Z"), MessageCount: 1},
		{ID: "c", Project: "p", Machine: "local", StartCwd: "/picked", StartedAt: Ptr("2026-01-03T00:00:00Z"), MessageCount: 1},
	} {
		insertExportSession(t, d, s)
	}
	for _, schema := range []int{export.SessionSummarySchemaVersion, export.SessionSummaryIDOrderSchemaVersion} {
		opts := SessionExportOptions{SchemaVersion: schema, Filter: SessionFilter{StartFolders: []string{"/picked"}}, Limit: 1}
		first, err := d.ExportSessionSummaries(ctx, opts)
		require.NoError(t, err)
		require.NotEmpty(t, first.NextCursor)
		// The previous reader unmarshals unknown fields, then validates this version.
		data, err := base64.RawURLEncoding.DecodeString(strings.Split(first.NextCursor, ".")[0])
		require.NoError(t, err)
		var old struct {
			SchemaVersion int    `json:"schema_version"`
			Order         string `json:"order"`
		}
		require.NoError(t, json.Unmarshal(data, &old))
		oldAccepts := (old.Order == sessionExportOrder && old.SchemaVersion == 0) || (old.Order == sessionExportIDOrder && old.SchemaVersion == export.SessionSummaryIDOrderSchemaVersion)
		require.False(t, oldAccepts)
		next, err := d.ExportSessionSummaries(ctx, SessionExportOptions{Cursor: first.NextCursor, UseCursorFilter: true, Limit: 1})
		require.NoError(t, err)
		require.Len(t, first.Rows, 1)
		require.Len(t, next.Rows, 1)
		require.ElementsMatch(t, []string{"a", "c"}, []string{first.Rows[0].ID, next.Rows[0].ID})
	}
}
