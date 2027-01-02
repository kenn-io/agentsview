//go:build pgtest

package postgres_test

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db/frictiondb"
	"go.kenn.io/agentsview/internal/friction"
	"go.kenn.io/agentsview/internal/friction/review"
	"go.kenn.io/agentsview/internal/postgres"
	"go.kenn.io/agentsview/internal/server"
)

func TestFrictionRoutesOnPostgres(t *testing.T) {
	t.Parallel()
	pgURL := postgres.PGTestURL(t)
	pg, dataDir := newPGE2ETestDatabase(t)
	store, err := postgres.NewStore(t.Context(), pgURL, pgE2ESchema, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	ctx := t.Context()
	_, err = pg.ExecContext(ctx, `INSERT INTO sessions (id, machine, project, agent, first_message, message_count, user_message_count, friction_rules_version)
		VALUES ('claude:s1', 'm', 'p', 'claude', 'x', 1, 0, $1)`, friction.RulesVersion)
	require.NoError(t, err)
	_, err = pg.ExecContext(ctx, `INSERT INTO messages (session_id, ordinal, role, content)
		VALUES ('claude:s1', 1, 'assistant', 'running a tool')`)
	require.NoError(t, err)
	_, err = pg.ExecContext(ctx, `INSERT INTO tool_calls (session_id, message_ordinal, call_index, tool_name, category)
		VALUES ('claude:s1', 1, 0, 'Bash', 'Bash')`)
	require.NoError(t, err)
	sig := friction.Signal{
		Kind: friction.KindError, SubjectID: "claude:s1", SubjectKind: friction.SubjectSession,
		Detector: "error", ToolName: "Bash", Text: "boom", Ordinal: new(1), CallIndex: new(0),
	}
	fp := sig.Fingerprint()
	_, err = pg.ExecContext(ctx, `INSERT INTO friction_findings (session_id, kind, detector, tool_name, label, text, evidence, title, fingerprint, seq, rules_version, message_ordinal, call_index, error_group_key)
		VALUES ('claude:s1', 'error', 'error', 'Bash', '', 'boom', '', 't', $1, 0, $2, 1, 0, 'fg1:test')`, fp, friction.RulesVersion)
	require.NoError(t, err)
	snap := review.Snapshot{
		Timezone: "UTC", RulesVersion: friction.RulesVersion,
		Date: "2026-09-14", SessionsScanned: 1, Signals: []friction.Signal{sig},
		Counted: []friction.PatternSubject{{Fingerprint: fp, SubjectID: "claude:s1"}},
	}
	snapJSON, err := review.EncodeSnapshot(snap)
	require.NoError(t, err)
	require.NoError(t, store.SaveFrictionDigest(ctx, frictiondb.FrictionDigest{
		Date: "2026-09-14", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 15, 1, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 1,
		SnapshotJSON: snapJSON, SummaryJSON: friction.RenderSummaryJSON(snap.DigestSnapshot),
		Markdown: friction.RenderMarkdown(snap.DigestSnapshot), MarkdownSHA256: "s", RunID: "r",
	}, []frictiondb.FrictionDigestSubject{{SubjectID: "claude:s1", Date: "2026-09-14", SubjectKind: "session"}},
		[]frictiondb.FrictionPatternUpdate{{Fingerprint: fp, Kind: "error", Title: "t", Date: "2026-09-14", SubjectID: "claude:s1", Occurrences: 1}}))

	handler := server.New(config.Config{Host: "127.0.0.1", DataDir: dataDir}, store, nil).Handler()
	get := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://127.0.0.1:0"+path, nil)
		req.RemoteAddr = "127.0.0.1:1234"
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w
	}
	tests := []struct {
		path, key string
		count     int
	}{
		{"/api/v1/friction/digests", "digests", 1},
		{"/api/v1/friction/findings?date=2026-09-14", "findings", 1},
		{"/api/v1/friction/patterns", "patterns", 1},
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			w := get(tt.path)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			var body map[string]any
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
			assert.Len(t, body[tt.key], tt.count)
		})
	}
	w := get("/api/v1/friction/groups?session_id=claude:s1&limit=1")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var groups struct {
		Groups []frictiondb.FrictionErrorGroup `json:"groups"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &groups))
	assert.Equal(t, []frictiondb.FrictionErrorGroup{{GroupKey: "fg1:test", ToolName: "Bash", Title: "t", SessionID: "claude:s1", MessageOrdinal: 1, OccurrenceCount: 1, SessionCount: 1}}, groups.Groups)
	w = get("/api/v1/friction/groups?session_id=unknown")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), `"groups":[]`)

	w = get("/api/v1/friction/digests/2026-09-14")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	w = get("/api/v1/friction/digests/2026-09-14/md")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "# Friction Log — 2026-09-14")
}

func TestFrictionErrorGroupsRejectHostedPostgres(t *testing.T) {
	t.Parallel()
	store, _, _ := postgres.HostedPublicFixture(t)
	app := server.New(config.Config{Host: "127.0.0.1", DataDir: t.TempDir()}, store, nil, server.WithRawSyncTenant("test-tenant"))
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://127.0.0.1:0/api/v1/friction/groups", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	w := httptest.NewRecorder()
	app.Handler().ServeHTTP(w, req)
	require.Equal(t, http.StatusNotImplemented, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "friction groups does not support hosted PostgreSQL tenants")
}
