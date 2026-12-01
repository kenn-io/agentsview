//go:build pgtest

package postgres_test

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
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
		VALUES ('claude:s1', 'm', 'p', 'claude', 'x', 1, 0, 'friction-v1')`)
	require.NoError(t, err)
	_, err = pg.ExecContext(ctx, `INSERT INTO friction_findings (session_id, kind, detector, message_ordinal, call_index, tool_name, label, text, evidence, title, fingerprint, seq, rules_version)
		VALUES ('claude:s1', 'error', 'error', 0, 0, 'Bash', '', 'boom', '', 't', 'fl1:x', 0, 'friction-v1')`)
	require.NoError(t, err)
	snap := review.Snapshot{
		Timezone: "UTC", RulesVersion: friction.RulesVersion,
		Date: "2026-09-14", SessionsScanned: 1,
	}
	snapJSON, err := review.EncodeSnapshot(snap)
	require.NoError(t, err)
	require.NoError(t, store.SaveFrictionDigest(ctx, db.FrictionDigest{
		Date: "2026-09-14", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 15, 1, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 1,
		SnapshotJSON: snapJSON, SummaryJSON: friction.RenderSummaryJSON(snap.DigestSnapshot),
		Markdown: friction.RenderMarkdown(snap.DigestSnapshot), MarkdownSHA256: "s", RunID: "r",
	}, []db.FrictionDigestSubject{{SubjectID: "claude:s1", Date: "2026-09-14", SubjectKind: "session"}},
		[]db.FrictionPatternUpdate{{Fingerprint: "fl1:x", Kind: "error", Title: "t", Date: "2026-09-14", SubjectID: "claude:s1", Occurrences: 1}}))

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
	w := get("/api/v1/friction/digests/2026-09-14")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	w = get("/api/v1/friction/digests/2026-09-14/md")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "# Friction Log — 2026-09-14")

	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1:0/api/v1/friction/lookup", strings.NewReader(`{"text":"boom"}`))
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://127.0.0.1:0")
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var result db.FrictionLookupResult
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
	assert.Equal(t, []db.FrictionErrorOccurrence{{SessionID: "claude:s1", ToolName: "Bash", Text: "boom"}}, result.Occurrences)
}
