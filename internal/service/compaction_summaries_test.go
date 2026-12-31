package service_test

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/servicehttp"
)

// compactionSpy can return rows from a daemon replaced after the version check.
type compactionSpy struct {
	service.SessionService
	detail   *service.SessionDetail
	filter   service.ListFilter
	sessions []db.Session
	messages map[string][]db.Message
	reads    []string
	checked  bool
}

func (s *compactionSpy) CheckCompactionSummaries(context.Context) error {
	s.checked = true
	return nil
}

func (s *compactionSpy) Get(context.Context, string) (*service.SessionDetail, error) {
	return s.detail, nil
}

func (s *compactionSpy) List(_ context.Context, f service.ListFilter) (*service.SessionList, error) {
	s.filter = f
	return &service.SessionList{Sessions: s.sessions, NextCursor: "next"}, nil
}

func (s *compactionSpy) Messages(_ context.Context, id string, f service.MessageFilter) (*service.MessageList, error) {
	if !s.checked || !f.CompactBoundaryOnly {
		return nil, errors.New("expected a successful preflight and boundary filter")
	}
	// The replacement ignores the boundary filter after preflight succeeds.
	s.reads = append(s.reads, id)
	if s.messages != nil {
		return &service.MessageList{Messages: s.messages[id]}, nil
	}
	return &service.MessageList{Messages: []db.Message{
		{Content: "injected prompt", IsSystem: true},
		{Content: "ordinary message"},
		{Content: "  ", IsSystem: true, IsCompactBoundary: true},
	}}, nil
}

func TestCompactionSummariesExcludedSessionDoesNotReadMessages(t *testing.T) {
	roo := &service.SessionDetail{}
	roo.Agent = "roocode"
	kilo := &service.SessionDetail{}
	kilo.Agent = "kilo-legacy"
	for _, detail := range []*service.SessionDetail{roo, kilo} {
		svc := &compactionSpy{detail: detail}
		out, err := service.CompactionSummaries(t.Context(), svc, service.CompactionSummariesRequest{SessionID: "session"})
		require.NoError(t, err)
		assert.Empty(t, out.Summaries)
		assert.Empty(t, svc.reads)
	}
}

func TestCompactionSummariesMissingSession(t *testing.T) {
	svc := service.NewDirectBackend(dbtest.OpenTestDB(t), nil)
	_, err := service.CompactionSummaries(t.Context(), svc, service.CompactionSummariesRequest{SessionID: "missing"})
	require.ErrorIs(t, err, service.ErrSessionNotFound)
}

func TestCompactionSummariesFilteredPage(t *testing.T) {
	svc := &compactionSpy{sessions: []db.Session{
		{ID: "event", Agent: "roocode"},
		{ID: "normal", Agent: "claude", Labels: []string{"Nightly", "nightly-run"}},
		{ID: "skip", Labels: []string{"keep", "nightly"}},
	}}
	req := service.CompactionSummariesRequest{ActiveSince: "2024-06-01T00:00:00Z"}
	out, err := service.CompactionSummaries(t.Context(), svc, req)
	require.NoError(t, err)
	assert.Equal(t, 20, svc.filter.Limit)
	assert.True(t, svc.filter.IncludeAutomated)
	assert.True(t, svc.filter.IncludeOneShot)
	assert.True(t, svc.filter.IncludeChildren)
	assert.Equal(t, []string{"normal", "skip"}, svc.reads)
	raw, err := json.Marshal(out)
	require.NoError(t, err)
	assert.Equal(t, `{"summaries":[],"next_cursor":"next"}`, string(raw))

	svc.reads = nil
	req.IncludeAutomated, req.IncludeOneShot, req.IncludeChildren = new(false), new(false), new(false)
	req.ExcludeLabels = []string{" ", " nightly ", "nightly"}
	req.MaxBytes = 1
	out, err = service.CompactionSummaries(t.Context(), svc, req)
	require.NoError(t, err)
	assert.False(t, svc.filter.IncludeAutomated)
	assert.True(t, svc.filter.AutomatedFilterSet)
	assert.False(t, svc.filter.IncludeOneShot)
	assert.True(t, svc.filter.OneShotFilterSet)
	assert.False(t, svc.filter.IncludeChildren)
	assert.Empty(t, svc.filter.Labels)
	assert.Equal(t, []string{"normal"}, svc.reads)
	assert.Equal(t, "next", out.NextCursor)
	assert.False(t, out.Truncated)
	assert.Empty(t, out.OmittedSessions)
}

func TestCompactionSummariesValidation(t *testing.T) {
	for _, tc := range []struct {
		req  service.CompactionSummariesRequest
		want string
	}{
		{service.CompactionSummariesRequest{}, "provide exactly one"},
		{service.CompactionSummariesRequest{ActiveSince: "2024-06-01T00:00:00Z", Limit: -1}, "limit must be 0 or more"},
		{service.CompactionSummariesRequest{SessionID: "s", ActiveSince: "2024-06-01T00:00:00Z"}, "provide exactly one"},
		{service.CompactionSummariesRequest{SessionID: "s", Cursor: "next"}, "cursor requires active_since"},
		{service.CompactionSummariesRequest{SessionID: "s", IncludeAutomated: new(true)}, "include_automated requires active_since"},
		{service.CompactionSummariesRequest{SessionID: "s", IncludeOneShot: new(false)}, "include_one_shot requires active_since"},
		{service.CompactionSummariesRequest{SessionID: "s", IncludeChildren: new(true)}, "include_children requires active_since"},
		{service.CompactionSummariesRequest{SessionID: "s", ExcludeLabels: []string{"nightly"}}, "exclude_labels requires active_since"},
		{service.CompactionSummariesRequest{SessionID: "s", LatestOnly: true}, "latest_only requires active_since"},
		{service.CompactionSummariesRequest{SessionID: "s", MaxBytes: 1}, "max_bytes requires active_since"},
		{service.CompactionSummariesRequest{ActiveSince: "2024-06-01T00:00:00Z", MaxBytes: -1}, "max_bytes must be 0 or more"},
	} {
		_, err := service.CompactionSummaries(t.Context(), &compactionSpy{}, tc.req)
		require.ErrorContains(t, err, tc.want)
	}
}

func TestCompactionSummariesMultipleMessagePages(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	svc := service.NewDirectBackend(d, nil)
	dbtest.SeedSession(t, d, "many", "project")
	messages := make([]db.Message, db.MaxMessageLimit+1)
	for i := range messages {
		messages[i] = db.Message{SessionID: "many", Ordinal: i, Role: "assistant", IsSystem: true, IsCompactBoundary: true, Content: "summary"}
	}
	require.NoError(t, d.InsertMessages(t.Context(), messages))
	out, err := service.CompactionSummaries(t.Context(), svc, service.CompactionSummariesRequest{SessionID: "many"})
	require.NoError(t, err)
	require.Len(t, out.Summaries, db.MaxMessageLimit+1)
	assert.Equal(t, db.MaxMessageLimit, out.Summaries[len(out.Summaries)-1].Ordinal)
}

func TestCompactionSummariesLatestAcrossPages(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	dbtest.SeedSession(t, d, "evener:many", "project", func(s *db.Session) {
		s.Agent, s.EndedAt = "evener", new("2024-06-12T00:00:00Z")
	})
	// The newest page contains only a blank, an empty boundary and an ambiguous label.
	const pageSize = 3
	msgs := make([]db.Message, pageSize+2)
	for i := range msgs {
		msgs[i] = db.Message{SessionID: "evener:many", Ordinal: i, Role: "system", IsSystem: true, IsCompactBoundary: true, Content: " "}
	}
	msgs[0].Content, msgs[1].Content = "older", "latest"
	msgs[2].SourceType, msgs[2].SourceSubtype, msgs[2].Content = "entry", "SUMMARY", "[SUMMARY]"
	msgs[3].SourceType, msgs[3].Content = "evener_empty_compaction", "[CHECKPOINT]"
	require.NoError(t, d.InsertMessages(t.Context(), msgs))
	out, err := service.CompactionSummariesWithPageSizeForTest(t.Context(), service.NewDirectBackend(d, nil), service.CompactionSummariesRequest{
		ActiveSince: "2024-06-01T00:00:00Z", LatestOnly: true,
	}, pageSize)
	require.NoError(t, err)
	require.Len(t, out.Summaries, 1)
	assert.Equal(t, "latest", out.Summaries[0].Content)
	assert.Equal(t, []service.CompactionAmbiguity{{SessionID: "evener:many", Ordinal: 2}}, out.Ambiguous)
}

func TestCompactionSummariesByteBudget(t *testing.T) {
	svc := &compactionSpy{
		sessions: []db.Session{
			{ID: "empty"},
			{ID: "first", Agent: "evener"},
			{ID: "second"},
			{ID: `big"id`, Agent: "evener"},
			{ID: "blank"},
			{ID: "hidden", Labels: []string{"skip"}},
			{ID: "last"},
		},
		messages: map[string][]db.Message{
			"first": {
				{Content: "一", IsCompactBoundary: true},
				{Ordinal: 1, Content: "two", IsCompactBoundary: true},
				{Ordinal: 2, Content: "[SUMMARY]", SourceSubtype: "SUMMARY", IsCompactBoundary: true},
			},
			"second": {{Content: "three\n", IsCompactBoundary: true}, {Ordinal: 1, Content: "four", IsCompactBoundary: true}},
			`big"id`: {
				{Content: "[SUMMARY]", SourceSubtype: "SUMMARY", IsCompactBoundary: true},
				{Ordinal: 1, Content: strings.Repeat("x", 500), IsCompactBoundary: true},
			},
			"blank":  {{Content: " ", IsCompactBoundary: true}},
			"hidden": {{Content: "hidden", IsCompactBoundary: true}},
			"last":   {{Content: "small", IsCompactBoundary: true}},
		},
	}
	req := service.CompactionSummariesRequest{ActiveSince: "2024-06-01T00:00:00Z", ExcludeLabels: []string{"skip"}}
	full, err := service.CompactionSummaries(t.Context(), svc, req)
	require.NoError(t, err)
	require.Len(t, full.Summaries, 6)
	require.Len(t, full.Ambiguous, 2)
	firstTwo := service.CompactionSummariesResult{
		Summaries: full.Summaries[:4], Ambiguous: full.Ambiguous[:1], NextCursor: "next",
		Truncated: true, OmittedSessions: []string{`big"id`, "last"},
	}
	first := service.CompactionSummariesResult{
		Summaries: full.Summaries[:2], Ambiguous: full.Ambiguous[:1], NextCursor: "next",
		Truncated: true, OmittedSessions: []string{"second", `big"id`, "last"},
	}
	size := func(result service.CompactionSummariesResult) int {
		data, err := json.Marshal(result)
		require.NoError(t, err)
		return len(data)
	}
	for _, tc := range []struct {
		name  string
		limit int
		want  service.CompactionSummariesResult
	}{
		{"exact page", size(full), full},
		{"exact prefix", size(firstTwo), firstTwo},
		{"reserve metadata", size(firstTwo) - 1, first},
		{"oversized first session", 1, first},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req.MaxBytes = tc.limit
			out, err := service.CompactionSummaries(t.Context(), svc, req)
			require.NoError(t, err)
			assert.Equal(t, tc.want, out)
		})
	}
	svc.sessions = svc.sessions[:2]
	req.MaxBytes = 1
	out, err := service.CompactionSummaries(t.Context(), svc, req)
	require.NoError(t, err)
	assert.Equal(t, first.Summaries, out.Summaries)
	assert.True(t, out.Truncated)
	assert.Empty(t, out.OmittedSessions)
}

func TestCompactionSummariesBudgetKeepsSessionLabelsInOrder(t *testing.T) {
	label := db.Message{IsCompactBoundary: true, SourceSubtype: "SUMMARY", Content: "[SUMMARY]"}
	svc := &compactionSpy{
		sessions: []db.Session{
			{ID: "a", Agent: "evener"},
			{ID: "<&>", Agent: "evener"},
			{ID: "b", Agent: "evener"},
			{ID: "big", Agent: "evener"},
			{ID: "tail", Agent: "evener"},
		},
		messages: map[string][]db.Message{
			"a":    {label, {Ordinal: 1, Content: "one", IsCompactBoundary: true}},
			"<&>":  {label, {Ordinal: 1, IsCompactBoundary: true, SourceSubtype: "CHECKPOINT", Content: "[CHECKPOINT]"}},
			"b":    {label, {Ordinal: 1, Content: "two", IsCompactBoundary: true}},
			"big":  {label, {Ordinal: 1, Content: strings.Repeat("x", 500), IsCompactBoundary: true}},
			"tail": {label},
		},
	}
	want := service.CompactionSummariesResult{
		Summaries:  []service.CompactionSummary{{SessionID: "a", Ordinal: 1, Content: "one"}, {SessionID: "b", Ordinal: 1, Content: "two"}},
		Ambiguous:  []service.CompactionAmbiguity{{SessionID: "a"}, {SessionID: "<&>"}, {SessionID: "<&>", Ordinal: 1}, {SessionID: "b"}},
		NextCursor: "next", Truncated: true, OmittedSessions: []string{"big"},
	}
	encoded, err := json.Marshal(want, jsontext.EscapeForHTML(true))
	require.NoError(t, err)
	req := service.CompactionSummariesRequest{ActiveSince: "2024-06-01T00:00:00Z", MaxBytes: len(encoded)}
	out, err := service.CompactionSummaries(t.Context(), svc, req)
	require.NoError(t, err)
	assert.Equal(t, want, out)

	// Drop the two standalone labels together. The smaller group still fits.
	req.MaxBytes--
	want.Ambiguous = []service.CompactionAmbiguity{{SessionID: "a"}, {SessionID: "b"}, {SessionID: "tail"}}
	out, err = service.CompactionSummaries(t.Context(), svc, req)
	require.NoError(t, err)
	assert.Equal(t, want, out)
}

func TestCompactionSummariesHTTPLabels(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/version":
			_, _ = fmt.Fprintf(w, `{"api_version":%d}`, service.CompactionAPIVersion)
		case "/api/v1/sessions":
			assert.NotContains(t, r.URL.Query(), "label")
			assert.NotContains(t, r.URL.Query(), "exclude_labels")
			_, _ = fmt.Fprint(w, `{"sessions":[{"id":"skip","labels":["nightly"]},{"id":"keep"}],"next_cursor":"signed"}`)
		case "/api/v1/sessions/keep/messages":
			assert.Equal(t, "desc", r.URL.Query().Get("direction"))
			assert.Equal(t, "true", r.URL.Query().Get("compact_boundary"))
			assert.NotContains(t, r.URL.Query(), "from")
			_, _ = fmt.Fprint(w, `{"messages":[{"ordinal":9,"content":"latest","is_compact_boundary":true}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	req := service.CompactionSummariesRequest{ActiveSince: "2024-06-01T00:00:00Z", ExcludeLabels: []string{"nightly"}, LatestOnly: true}
	// The selected server must advertise labels even when the live compaction probe succeeds.
	old := servicehttp.NewHTTPBackendForServer(srv.URL, "", servicehttp.HTTPServerCapabilities{APIVersion: service.SessionAnnotationsAPIVersion - 1})
	_, err := service.CompactionSummaries(t.Context(), old, req)
	require.ErrorContains(t, err, "does not support session labels")
	out, err := service.CompactionSummaries(t.Context(), servicehttp.NewHTTPBackend(srv.URL, "", false, ""), req)
	require.NoError(t, err)
	assert.Equal(t, []service.CompactionSummary{{SessionID: "keep", Ordinal: 9, Content: "latest"}}, out.Summaries)
	assert.Equal(t, "signed", out.NextCursor)
}

func TestCompactionSummariesLegacyEvener(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	for _, row := range []struct{ id, ended string }{{"evener:a", "2024-06-18T00:00:00Z"}, {"evener:b", "2024-06-17T00:00:00Z"}, {"evener:c", "2024-06-16T00:00:00Z"}} {
		dbtest.SeedSession(t, d, row.id, "project", func(s *db.Session) { s.Agent = "evener"; s.EndedAt = &row.ended })
	}
	require.NoError(t, d.InsertMessages(t.Context(), []db.Message{
		{SessionID: "evener:a", Role: "system", IsSystem: true, IsCompactBoundary: true, SourceType: "entry", SourceSubtype: "SUMMARY", Content: "[SUMMARY]"},
		{SessionID: "evener:b", Role: "system", IsSystem: true, IsCompactBoundary: true, SourceType: "entry", SourceSubtype: "CHECKPOINT", Content: "Retained summary"},
		{SessionID: "evener:c", Ordinal: 0, Role: "system", IsSystem: true, IsCompactBoundary: true, SourceType: "evener_literal_compaction", SourceSubtype: "SUMMARY", Content: "[SUMMARY]"},
		{SessionID: "evener:c", Ordinal: 1, Role: "system", IsSystem: true, IsCompactBoundary: true, SourceType: "evener_empty_compaction", SourceSubtype: "SUMMARY", Content: "[SUMMARY]"},
	}))
	svc := service.NewDirectBackend(d, nil)
	for id, want := range map[string][]string{"evener:a": nil, "evener:b": {"Retained summary"}, "evener:c": {"[SUMMARY]"}} {
		out, err := service.CompactionSummaries(t.Context(), svc, service.CompactionSummariesRequest{SessionID: id})
		require.NoError(t, err)
		var contents []string
		for _, summary := range out.Summaries {
			contents = append(contents, summary.Content)
		}
		assert.Equal(t, want, contents, id)
	}
	active, err := service.CompactionSummaries(t.Context(), svc, service.CompactionSummariesRequest{ActiveSince: "2024-06-01T00:00:00Z"})
	require.NoError(t, err)
	assert.Contains(t, active.Ambiguous, service.CompactionAmbiguity{SessionID: "evener:a", Ordinal: 0})
	assert.Len(t, active.Summaries, 2)
}
