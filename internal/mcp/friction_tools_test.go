package mcp

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/friction"
	"go.kenn.io/agentsview/internal/service"
)

func TestFrictionTools(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	srv := newServer(ServeOptions{Service: service.NewDirectBackend(d, nil), Now: func() time.Time { return fixedNow }})
	st, ct := newInMemoryPair(t, srv)
	defer func() {
		require.NoError(t, ct.Close())
		require.NoError(t, st.Wait())
	}()

	res, err := ct.CallTool(t.Context(), callParams(ToolGetFrictionDigest, map[string]any{}))
	require.NoError(t, err)
	assert.True(t, res.IsError, "no digests yet is a tool error")

	require.NoError(t, d.SaveFrictionDigest(t.Context(), db.FrictionDigest{
		Date: "2026-09-14", Timezone: "UTC", RulesVersion: "friction-v1",
		BuiltAt: time.Date(2026, 9, 15, 1, 0, 0, 0, time.UTC), Revision: 1,
		SnapshotJSON: []byte("{}"), SummaryJSON: []byte("{\n  \"corrections\": 2,\n  \"schema_version\": 3\n}\n"),
		Markdown: []byte("# Friction Log — 2026-09-14\n"), MarkdownSHA256: "s", RunID: "r",
	}, nil, []db.FrictionPatternUpdate{
		{Fingerprint: "fl1:a", Kind: "error", Title: "[friction/error] Bash: boom", Date: "2026-09-14", SubjectID: "claude:s1", Occurrences: 3},
		{Fingerprint: "fl1:b", Kind: "correction", Title: "[friction/correction] claude:s2: no", Date: "2026-09-14", SubjectID: "claude:s2", Occurrences: 1},
	}))

	tests := []struct {
		name  string
		args  map[string]any
		isErr bool
		check func(t *testing.T, out map[string]any)
	}{
		{"markdown_latest", map[string]any{}, false, func(t *testing.T, out map[string]any) {
			t.Helper()
			assert.Equal(t, "2026-09-14", out["date"])
			assert.Equal(t, "markdown", out["format"])
			assert.Equal(t, "# Friction Log — 2026-09-14\n", out["markdown"])
			assert.Nil(t, out["summary"])
		}},
		{"summary", map[string]any{"date": "2026-09-14", "format": "summary"}, false, func(t *testing.T, out map[string]any) {
			t.Helper()
			summary, ok := out["summary"].(map[string]any)
			require.True(t, ok)
			assert.EqualValues(t, 2, summary["corrections"])
			assert.Nil(t, out["markdown"])
		}},
		{"missing_date", map[string]any{"date": "2026-01-01"}, true, nil},
		{"bad_format", map[string]any{"format": "html"}, true, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := ct.CallTool(t.Context(), callParams(ToolGetFrictionDigest, tt.args))
			require.NoError(t, err)
			require.Equal(t, tt.isErr, res.IsError)
			if tt.check == nil {
				return
			}
			raw, err := json.Marshal(res.StructuredContent)
			require.NoError(t, err)
			var out map[string]any
			require.NoError(t, json.Unmarshal(raw, &out))
			tt.check(t, out)
		})
	}

	link := db.FrictionIssueLink{
		Fingerprint: "fl1:b", KataInstanceUID: "i", KataProjectUID: "p", IssueUID: "01J0ABCDEF0000000000000001",
		QualifiedID: "agentsview#f001", WebURL: "https://kata.example.test/issues/f001",
		Source: db.FrictionIssueSourceManual, LinkedAt: time.Date(2026, 9, 15, 8, 0, 0, 0, time.UTC),
	}
	require.NoError(t, d.SaveFrictionIssueLink(t.Context(), link))
	require.NoError(t, d.SaveFrictionFilingState(t.Context(), db.FrictionFilingState{
		Fingerprint: "fl1:a", State: db.FrictionFilingNeedsPerson, Attempts: 1,
		LastError: "kata: HTTP 422", UpdatedAt: time.Date(2026, 9, 15, 9, 0, 0, 0, time.UTC),
	}))

	patternTests := []struct {
		name string
		args map[string]any
		want []string
	}{
		{"ranked", map[string]any{}, []string{"fl1:a", "fl1:b"}},
		{"kind", map[string]any{"kind": "correction"}, []string{"fl1:b"}},
		{"limit", map[string]any{"limit": 1}, []string{"fl1:a"}},
	}
	for _, tt := range patternTests {
		t.Run("patterns_"+tt.name, func(t *testing.T) {
			res, err := ct.CallTool(t.Context(), callParams(ToolListFrictionPatterns, tt.args))
			require.NoError(t, err)
			require.False(t, res.IsError)
			raw, err := json.Marshal(res.StructuredContent)
			require.NoError(t, err)
			var out listFrictionPatternsOut
			require.NoError(t, json.Unmarshal(raw, &out))
			got := make([]string, 0, len(out.Patterns))
			for _, p := range out.Patterns {
				got = append(got, p.Fingerprint)
			}
			assert.Equal(t, tt.want, got)
			for _, p := range out.Patterns {
				if p.Fingerprint != "fl1:b" {
					assert.Nil(t, p.Issue, p.Fingerprint)
					require.NotNil(t, p.Filing, "an unlinked pattern says why")
					assert.Equal(t, db.FrictionFilingNeedsPerson, p.Filing.State)
					continue
				}
				assert.Nil(t, p.Filing)
				require.NotNil(t, p.Issue, "a linked pattern carries its issue")
				assert.Equal(t, link.QualifiedID, p.Issue.QualifiedID)
				assert.Equal(t, link.WebURL, p.Issue.WebURL)
			}
		})
	}
}

type recordingGroupStore struct {
	*db.DB
	limit int
}

func (s *recordingGroupStore) FrictionErrorGroups(ctx context.Context, id string, limit int) ([]db.FrictionErrorGroup, error) {
	s.limit = limit
	return s.DB.FrictionErrorGroups(ctx, id, limit)
}

func TestListFrictionErrorGroups(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	const unique = "11111111-1111-4111-8111-111111111111"
	const ambiguous = "22222222-2222-4222-8222-222222222222"
	dbtest.SeedSession(t, d, "host~codex:"+ambiguous, "project")
	for _, id := range []string{"codex:" + unique, "codex:" + ambiguous} {
		msg := toolCallMsg(id, 4, db.ToolCall{ToolName: "Bash", Category: "Bash"})
		dbtest.SeedSessionWithMessages(t, d, id, "project", []db.Message{msg})
		require.NoError(t, d.UpdateSessionSignals(t.Context(), id, db.SessionSignalUpdate{
			Friction: &db.SessionFrictionUpdate{
				RulesVersion: friction.RulesVersion,
				Findings: []db.FrictionFinding{{
					Kind: "error", Detector: "error", ToolName: "Bash",
					Title: "failed", MessageOrdinal: new(4), CallIndex: new(0),
				}},
			},
		}))
	}
	store := &recordingGroupStore{DB: d}
	svc := service.NewReadOnlyBackend(store)
	st, ct := newInMemoryPair(t, newServer(ServeOptions{Service: svc}))
	t.Cleanup(func() {
		require.NoError(t, ct.Close())
		require.NoError(t, st.Wait())
	})
	first := db.FrictionErrorGroup{
		SessionID: "codex:" + unique, ToolName: "Bash",
		Title: "failed", MessageOrdinal: 4, OccurrenceCount: 1, SessionCount: 1,
	}
	second := first
	second.SessionID = "codex:" + ambiguous
	for _, tt := range []struct {
		name  string
		args  map[string]any
		limit int
		want  []db.FrictionErrorGroup
	}{
		{"default", map[string]any{}, 20, []db.FrictionErrorGroup{first, second}},
		{"scoped_at_max", map[string]any{"session_id": "codex:" + ambiguous, "limit": 100}, 100, []db.FrictionErrorGroup{second}},
		{"out_of_range", map[string]any{"limit": 101}, 20, []db.FrictionErrorGroup{first, second}},
		{"missing_session", map[string]any{"session_id": "missing"}, 20, []db.FrictionErrorGroup{}},
		{"unique_uuid", map[string]any{"session_id": unique}, 20, []db.FrictionErrorGroup{first}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			res, err := ct.CallTool(t.Context(), callParams(ToolListFrictionErrorGroups, tt.args))
			require.NoError(t, err)
			groups := decodeStructured[listFrictionErrorGroupsOut](t, res).Groups
			assert.Equal(t, tt.limit, store.limit)
			assert.Equal(t, tt.want, groups)
		})
	}
	res, err := ct.CallTool(t.Context(), callParams(ToolListFrictionErrorGroups, map[string]any{"session_id": ambiguous}))
	require.NoError(t, err)
	require.True(t, res.IsError)
	require.Len(t, res.Content, 1)
	text, ok := res.Content[0].(*mcp.TextContent)
	require.True(t, ok)
	assert.Contains(t, text.Text, "ambiguous session UUID")
}

func TestFrictionErrorGroupsRequiresSupport(t *testing.T) {
	backend := service.NewDirectBackend(dbtest.OpenTestDB(t), nil)
	tools := listCatalog(t, newServer(ServeOptions{Service: struct{ service.SessionService }{backend}}))
	for _, tool := range tools.Tools {
		assert.NotEqual(t, ToolListFrictionErrorGroups, tool.Name)
	}
}

func TestFrictionPatternPagination(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	ctx := t.Context()
	var updates []db.FrictionPatternUpdate
	for i := 0; i <= 100; i++ {
		kind := "error"
		if i == 100 {
			kind = "correction"
		}
		updates = append(updates, db.FrictionPatternUpdate{Fingerprint: fmt.Sprintf("fl1:%03d", i), Kind: kind, Title: "pattern", Date: "2026-09-14", SubjectID: "s", Occurrences: 101 - i})
	}
	require.NoError(t, d.SaveFrictionDigest(ctx, db.FrictionDigest{Date: "2026-09-14", Timezone: "UTC", RulesVersion: friction.RulesVersion, BuiltAt: fixedNow, Revision: 1, SnapshotJSON: []byte("{}"), SummaryJSON: []byte("{}"), Markdown: []byte("digest"), MarkdownSHA256: "s", RunID: "r"}, nil, updates))
	require.NoError(t, d.SaveFrictionFilingState(ctx, db.FrictionFilingState{Fingerprint: "fl1:100", State: db.FrictionFilingNeedsPerson, Attempts: 1, UpdatedAt: fixedNow}))
	tools := toolset{svc: service.NewDirectBackend(d, nil)}
	_, first, err := tools.listFrictionPatterns(ctx, nil, listFrictionPatternsIn{Limit: 100})
	require.NoError(t, err)
	require.Len(t, first.Patterns, 100)
	require.NotEmpty(t, first.NextCursor)
	_, last, err := tools.listFrictionPatterns(ctx, nil, listFrictionPatternsIn{Limit: 100, Cursor: first.NextCursor})
	require.NoError(t, err)
	require.Len(t, last.Patterns, 1)
	require.NotNil(t, last.Patterns[0].Filing)
	assert.Equal(t, "needs_person", string(last.Patterns[0].Filing.State))
	assert.Empty(t, last.NextCursor)
	_, exact, err := tools.listFrictionPatterns(ctx, nil, listFrictionPatternsIn{Limit: 100, Kind: "error"})
	require.NoError(t, err)
	assert.Len(t, exact.Patterns, 100)
	assert.Empty(t, exact.NextCursor)
	_, _, err = tools.listFrictionPatterns(ctx, nil, listFrictionPatternsIn{Cursor: "bad"})
	require.Error(t, err)
}
