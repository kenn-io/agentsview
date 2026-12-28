package exportdb

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"
	"testing"

	"go.kenn.io/agentsview/internal/db/usagedb"

	"go.kenn.io/agentsview/internal/db/analyticsdb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/parser"
)

func TestParseSessionExportFields(t *testing.T) {
	t.Parallel()
	got, err := ParseSessionExportFields(" last_activity_at,id ,start_folder,id")
	require.NoError(t, err)
	assert.Equal(t, []string{"id", "start_folder", "last_activity_at"}, got,
		"fields come back once each, in output order")

	_, err = ParseSessionExportFields("id,cwd")
	require.ErrorContains(t, err, `unknown session export field "cwd"`)
	_, err = ParseSessionExportFields(" , ")
	require.ErrorContains(t, err, "--fields needs at least one of")
}

func TestSessionExportFieldsSkipUnrequestedData(t *testing.T) {
	d := New(analyticsdb.New(usagedb.New(coretest.TestSessionExportDB(t))))
	ctx := t.Context()
	seedSessionExportPricing(t, d.DB)
	_, err := d.Writer().ExecContext(ctx, `INSERT OR REPLACE INTO pg_sync_state (key, value) VALUES ('artifact_local_installation_id', 'this-machine')`)
	require.NoError(t, err)
	for _, s := range []db.Session{
		{ID: "new", Project: "proj-a", Machine: "local", Agent: "claude", StartCwd: "/work/new", StartedAt: coretest.Ptr("2026-03-02T09:00:00Z"), EndedAt: coretest.Ptr("2026-03-02T10:00:00Z"), MessageCount: 2, UserMessageCount: 2},
		{ID: "old", Project: "proj-a", Machine: "local", Agent: "claude", StartedAt: coretest.Ptr("2026-01-05T09:00:00Z"), EndedAt: coretest.Ptr("2026-01-05T10:00:00Z"), MessageCount: 2, UserMessageCount: 2},
		{ID: "foreign", Project: "proj-b", Machine: "other-machine", Agent: "codex", StartCwd: "/foreign", StartedAt: coretest.Ptr("2026-02-01T09:00:00Z"), EndedAt: coretest.Ptr("2026-02-01T10:00:00Z"), MessageCount: 2, UserMessageCount: 2},
	} {
		coretest.InsertExportSession(t, d.DB, s)
	}
	coretest.InsertMessages(t, d.DB,
		db.Message{SessionID: "new", Ordinal: 0, Role: "user", Timestamp: "2026-03-02T09:00:05Z"},
		db.Message{
			SessionID: "new", Ordinal: 1, Role: "assistant", Timestamp: "2026-03-02T09:01:00Z",
			Model: "model-computed", TokenUsage: jsontext.Value(`{"input_tokens":100,"output_tokens":20}`),
		},
	)
	d.SetReportingMachine("this-machine")

	full, err := d.ExportAllSessionSummaries(ctx, SessionExportOptions{StartFolders: true})
	require.NoError(t, err)
	require.Len(t, full, 1)
	require.NotNil(t, full[0].Pricing)
	require.NotEmpty(t, full[0].Projects)
	require.Equal(t, 1, sessionExportRowsByID(full[0].Rows)["new"].AssistantMessageCount)
	require.Equal(t, 100, sessionExportRowsByID(full[0].Rows)["new"].ModelUsage.InputTokens)

	fields := []string{"id", "start_folder", "last_activity_at"}
	type folderRow struct{ id, folder, lastActivity string }
	for name, export := range map[string]func() (SessionExportResult, error){
		"all": func() (SessionExportResult, error) {
			pages, err := d.ExportAllSessionSummaries(ctx, SessionExportOptions{Fields: fields})
			if err != nil {
				return SessionExportResult{}, err
			}
			require.Len(t, pages, 1)
			return pages[0], nil
		},
		"paged": func() (SessionExportResult, error) {
			return d.ExportSessionSummaries(ctx, SessionExportOptions{Fields: fields})
		},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := export()
			require.NoError(t, err)
			var rows []folderRow
			for _, row := range got.Rows {
				rows = append(rows, folderRow{row.ID, row.StartFolder, row.LastActivityAt})
				if row.ModelUsage != nil {
					assert.Zero(t, row.ModelUsage.InputTokens, "usage is not loaded for %s", row.ID)
				}
				assert.Zero(t, row.AssistantMessageCount, "assistant messages are not counted for %s", row.ID)
				assert.Empty(t, row.ProjectReference.ProjectKey, "project is not resolved for %s", row.ID)
			}
			assert.Equal(t, []folderRow{
				{"new", "/work/new", "2026-03-02T10:00:00Z"},
				{"foreign", "", "2026-02-01T10:00:00Z"},
				{"old", "", "2026-01-05T10:00:00Z"},
			}, rows, "start_folder in the field list reports local folders only")
			assert.Nil(t, got.Pricing)
			assert.Nil(t, got.Projects)
		})
	}
}

// Every field written alone must encode exactly as it does in the full row.
func TestEncodeSessionSummaryFieldsMatchesFullRow(t *testing.T) {
	t.Parallel()
	d := New(analyticsdb.New(usagedb.New(coretest.TestSessionExportDB(t))))
	seedSessionExportPricing(t, d.DB)
	coretest.InsertExportSession(t, d.DB, db.Session{
		ID: "s1", Project: "proj-a", Machine: "local", Agent: "claude", StartCwd: "/work/a",
		StartedAt: coretest.Ptr("2026-03-02T09:00:00Z"), EndedAt: coretest.Ptr("2026-03-02T10:00:00Z"),
		MessageCount: 3, UserMessageCount: 2,
	})
	coretest.InsertMessages(t, d.DB, db.Message{
		SessionID: "s1", Ordinal: 1, Role: "assistant", Timestamp: "2026-03-02T09:01:00Z",
		Model: "model-computed", TokenUsage: jsontext.Value(`{"input_tokens":100,"output_tokens":20}`),
	})
	pages, err := d.ExportAllSessionSummaries(t.Context(), SessionExportOptions{
		Filter: db.SessionFilter{IncludeChildren: true}, Locality: true,
	})
	require.NoError(t, err)
	require.Len(t, pages[0].Rows, 1)
	row := pages[0].Rows[0]
	row.StartFolder = "/work/a"

	all, err := ParseSessionExportFields(strings.Join(sessionSummaryFieldNames, ","))
	require.NoError(t, err)
	var buf bytes.Buffer
	require.NoError(t, EncodeSessionSummaryFields(jsontext.NewEncoder(&buf), &row, all))
	assert.JSONEq(t, string(mustMarshal(t, &row)), buf.String(), "all fields together reproduce the full row")
}

func mustMarshal(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return b
}

// Each field exported on its own must carry the value the full export
// reports, so a field list never drops a column its value depends on.
func TestSessionExportSingleFieldMatchesFullExport(t *testing.T) {
	ctx := t.Context()
	dCore, _ := seedRichUsageCacheExportArchive(t)
	d := New(analyticsdb.New(usagedb.New(dCore.DB)))
	_, err := d.Writer().ExecContext(ctx, `INSERT OR REPLACE INTO pg_sync_state (key, value) VALUES ('artifact_local_installation_id', 'this-machine')`)
	require.NoError(t, err)
	_, err = d.Writer().ExecContext(ctx, `UPDATE sessions SET start_cwd = '/work/' || id`)
	require.NoError(t, err)
	d.SetReportingMachine("this-machine")
	// A codex-cloud session without usage events exports null usage.
	coretest.InsertExportSession(t, d.DB, db.Session{
		ID: "cloud-1", Project: "proj-a", Machine: "this-machine", Agent: string(parser.AgentCodexCloud),
		StartedAt: coretest.Ptr("2026-05-01T12:00:00Z"), EndedAt: coretest.Ptr("2026-05-01T12:30:00Z"),
		MessageCount: 2, UserMessageCount: 1,
	})
	filter := db.SessionFilter{IncludeChildren: true}
	// One row per page, so metadata that repeats across pages shows up.
	const limit = 1

	full, err := d.ExportAllSessionSummaries(ctx, SessionExportOptions{Filter: filter, Limit: limit, StartFolders: true, Locality: true})
	require.NoError(t, err)
	want := map[string]map[string]jsontext.Value{}
	for _, page := range full {
		for _, row := range page.Rows {
			var obj map[string]jsontext.Value
			require.NoError(t, json.Unmarshal(mustMarshal(t, &row), &obj))
			want[row.ID] = obj
		}
	}
	require.Len(t, want, 9)
	require.Equal(t, "null", string(want["cloud-1"]["model_usage"]), "fixture: the full export writes null usage for the cloud session")

	for _, name := range sessionSummaryFieldNames {
		t.Run(name, func(t *testing.T) {
			fields, err := ParseSessionExportFields("id," + name)
			require.NoError(t, err)
			pages, err := d.ExportAllSessionSummaries(ctx, SessionExportOptions{Filter: filter, Limit: limit, Fields: fields})
			require.NoError(t, err)
			require.Len(t, pages, len(full))
			for i, page := range pages {
				if name == "model_usage" {
					assert.Equal(t, full[i].Pricing, page.Pricing, "pricing of page %d", i)
				}
				for _, row := range page.Rows {
					var buf bytes.Buffer
					require.NoError(t, EncodeSessionSummaryFields(jsontext.NewEncoder(&buf), &row, fields))
					var got map[string]jsontext.Value
					require.NoError(t, json.Unmarshal(buf.Bytes(), &got))
					if value, ok := want[row.ID][name]; ok {
						assert.JSONEq(t, string(value), string(got[name]), "%s of %s", name, row.ID)
					} else {
						assert.NotContains(t, got, name, "%s of %s", name, row.ID)
					}
				}
			}
		})
	}
}
