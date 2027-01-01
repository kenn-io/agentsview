package mcp

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/recalldb"
	"go.kenn.io/agentsview/internal/db/searchdb"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/servicehttp"
)

// fixedNow is the deterministic clock used in tests so the 10-minute
// self-reference exclusion window is reproducible.
var fixedNow = time.Date(2024, 6, 15, 12, 0, 0, 0, time.UTC)

type fakeMCPRecallVectorSearcher struct {
	hits []db.RecallVectorHit
}

func (f *fakeMCPRecallVectorSearcher) SearchRecall(
	context.Context, string, int,
) ([]db.RecallVectorHit, bool, db.RecallVectorSnapshot, error) {
	return append([]db.RecallVectorHit(nil), f.hits...), true, db.RecallVectorSnapshot{}, nil
}

func (f *fakeMCPRecallVectorSearcher) ValidateRecallSnapshot(
	context.Context, db.RecallVectorSnapshot,
) error {
	return nil
}

func (f *fakeMCPRecallVectorSearcher) MaxRecallSearchCandidates() int {
	return 0
}

func newTestToolset(t *testing.T) (*toolset, *archivedb.DB) {
	t.Helper()
	d := dbtest.OpenTestDB(t)
	return &toolset{
		svc: service.NewDirectBackend(d, nil),
		now: func() time.Time { return fixedNow },
	}, d
}

func seedFTSSession(t *testing.T, d *archivedb.DB, id, project, content, endedAt string) {
	t.Helper()
	dbtest.SeedSession(t, d, id, project, func(s *db.Session) {
		s.MessageCount = 2
		s.UserMessageCount = 1
		ended := endedAt
		s.EndedAt = &ended
	})
	require.NoError(t, d.InsertMessages(t.Context(), []db.Message{
		dbtest.UserMsg(id, 0, content),
	}))
}

func TestSearchSessions_ReturnsHitsWithOrdinal(t *testing.T) {
	ts, d := newTestToolset(t)
	if !d.HasFTS(t.Context()) {
		t.Skip("FTS not available")
	}
	seedFTSSession(t, d, "s1", "proj-a",
		"the quick brown fox", "2024-06-15T10:00:00Z")
	seedFTSSession(t, d, "s2", "proj-b",
		"lazy dogs", "2024-06-15T10:00:00Z")

	_, out, err := ts.searchSessions(t.Context(), nil, searchSessionsIn{
		Query: "fox",
	})
	require.NoError(t, err)
	require.Len(t, out.Results, 1)
	assert.Equal(t, "s1", out.Results[0].SessionID)
	assert.Equal(t, "proj-a", out.Results[0].Project)
	assert.Zero(t, out.ExcludedActive)
}

func TestSearchSessions_SessionIDLookupMasksSecrets(t *testing.T) {
	ts, d := newTestToolset(t)
	dbtest.SeedSession(t, d, "s1", "proj-a", func(s *db.Session) {
		s.FirstMessage = new("use " + "AKIA" + "7QHWN2DKR4FYPLJM")
	})
	_, out, err := ts.searchSessions(t.Context(), nil, searchSessionsIn{SessionID: "s1"})
	require.NoError(t, err)
	require.Len(t, out.Results, 1)
	assert.Equal(t, "use AKIA…PLJM", out.Results[0].Name)
}

func TestSearchSessions_SessionIDLookup(t *testing.T) {
	ts, d := newTestToolset(t)
	active := fixedNow.Add(-time.Minute).Format(time.RFC3339)
	dbtest.SeedSession(t, d, "full_session_id", "exact-project", func(s *db.Session) {
		s.SessionName = new("Exact session")
		s.EndedAt = new("2024-06-14T10:00:00Z")
	})
	dbtest.SeedSession(t, d, "codex:colon-uuid", "colon-project", func(s *db.Session) {
		s.EndedAt = new("2024-06-13T10:00:00Z")
	})
	dbtest.SeedSession(t, d, "host~host-uuid", "host-project", func(s *db.Session) {
		s.StartedAt = &active
	})
	dbtest.SeedSession(t, d, "host~host-uuid-fork", "fork-project", func(s *db.Session) {
		s.EndedAt = new("2024-06-12T10:00:00Z")
	})
	dbtest.SeedSession(t, d, "host~P-E", "entry-project")
	dbtest.SeedSession(t, d, "host~wild_%_literal", "wild-project", func(s *db.Session) {
		s.EndedAt = new("2024-06-11T10:00:00Z")
	})
	dbtest.SeedSession(t, d, "host~bare_%_id", "bare-project")
	dbtest.SeedSession(t, d, "codex:ambiguous", "ambiguous-project", func(s *db.Session) {
		s.EndedAt = new("2024-06-10T10:00:00Z")
	})
	dbtest.SeedSession(t, d, "host~ambiguous", "ambiguous-project", func(s *db.Session) {
		s.EndedAt = new("2024-06-09T10:00:00Z")
	})
	dbtest.SeedSession(t, d, "host~trashed", "trash-project", func(s *db.Session) {
		s.EndedAt = new("2024-06-08T10:00:00Z")
	})
	require.NoError(t, d.SoftDeleteSession(t.Context(), "host~trashed"))

	tests := []struct {
		name        string
		input       searchSessionsIn
		wantID      string
		wantProject string
		wantEnded   string
		wantName    string
	}{
		{
			name:        "exact full ID takes precedence",
			input:       searchSessionsIn{SessionID: "full_session_id", Query: "missing", DateFrom: "bad"},
			wantID:      "full_session_id",
			wantProject: "exact-project",
			wantEnded:   "2024-06-14T10:00:00Z",
			wantName:    "Exact session",
		},
		{
			name:        "agent suffix",
			input:       searchSessionsIn{SessionID: "colon-uuid"},
			wantID:      "codex:colon-uuid",
			wantProject: "colon-project",
			wantEnded:   "2024-06-13T10:00:00Z",
		},
		{
			name:        "host suffix includes active session",
			input:       searchSessionsIn{SessionID: "host-uuid"},
			wantID:      "host~host-uuid",
			wantProject: "host-project",
			wantEnded:   active,
		},
		{
			name:        "wildcards stay literal",
			input:       searchSessionsIn{SessionID: "wild_%_literal"},
			wantID:      "host~wild_%_literal",
			wantProject: "wild-project",
			wantEnded:   "2024-06-11T10:00:00Z",
		},
		{
			name:        "timestampless session",
			input:       searchSessionsIn{SessionID: "bare_%_id"},
			wantID:      "host~bare_%_id",
			wantProject: "bare-project",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, out, err := ts.searchSessions(t.Context(), nil, tc.input)
			require.NoError(t, err)
			require.Len(t, out.Results, 1)
			assert.Equal(t, tc.wantID, out.Results[0].SessionID)
			assert.Equal(t, tc.wantProject, out.Results[0].Project)
			assert.Equal(t, tc.wantEnded, out.Results[0].EndedAt)
			assert.Equal(t, tc.wantName, out.Results[0].Name)
			assert.Empty(t, out.Results[0].Snippet)
			assert.Zero(t, out.Results[0].MatchOrdinal)
			assert.Nil(t, out.NextCursor)
			t.Logf("head: lookup=%s project=%s ended=%s", out.Results[0].SessionID, out.Results[0].Project, out.Results[0].EndedAt)
		})
	}

	_, _, ambiguityErr := ts.searchSessions(t.Context(), nil, searchSessionsIn{
		SessionID: "ambiguous",
	})
	require.ErrorContains(t, ambiguityErr, "ambiguous session UUID")

	_, _, trashedErr := ts.searchSessions(t.Context(), nil, searchSessionsIn{
		SessionID: "trashed",
	})
	require.ErrorContains(t, trashedErr, "session not found")

	_, _, missingErr := ts.searchSessions(t.Context(), nil, searchSessionsIn{
		SessionID: "missing",
	})
	require.ErrorContains(t, missingErr, "session not found")

	_, _, entryErr := ts.searchSessions(t.Context(), nil, searchSessionsIn{
		SessionID: "E",
	})
	require.ErrorContains(t, entryErr, "session not found")
	t.Logf("head: ambiguity_error=%q trashed_error=%q missing_error=%q entry_error=%q", ambiguityErr, trashedErr, missingErr, entryErr)
}

type sessionIDRoutingService struct {
	service.SessionService
	details     map[string]*service.SessionDetail
	rawIDs      map[string][]string
	getCalls    []string
	rawCalls    []string
	searchCalls int
}

func (s *sessionIDRoutingService) Get(
	_ context.Context, id string,
) (*service.SessionDetail, error) {
	s.getCalls = append(s.getCalls, id)
	return s.details[id], nil
}

func (s *sessionIDRoutingService) FindSessionIDsByRawSuffix(
	_ context.Context, raw string, _ int,
) ([]string, error) {
	s.rawCalls = append(s.rawCalls, raw)
	return s.rawIDs[raw], nil
}

func (s *sessionIDRoutingService) Search(
	context.Context, service.SearchRequest,
) (*service.SessionSearchResult, error) {
	s.searchCalls++
	panic("Search must not run for session_id lookup")
}

func TestSearchSessions_SessionIDRouting(t *testing.T) {
	for _, tc := range []struct {
		name      string
		requested string
		details   map[string]*service.SessionDetail
		rawIDs    map[string][]string
		wantGets  []string
		wantRaw   []string
		wantID    string
	}{
		{
			name:      "exact Get",
			requested: "exact",
			details: map[string]*service.SessionDetail{
				"exact": {Session: db.Session{ID: "exact", Project: "project", Agent: "codex", WebURL: "https://example.test/sessions/exact"}},
			},
			wantGets: []string{"exact"},
			wantID:   "exact",
		},
		{
			name:      "raw suffix fallback",
			requested: "uuid",
			details: map[string]*service.SessionDetail{
				"codex:uuid": {Session: db.Session{ID: "codex:uuid", Project: "project", Agent: "codex", WebURL: "https://example.test/sessions/codex/uuid"}},
			},
			rawIDs:   map[string][]string{"uuid": {"codex:uuid"}},
			wantGets: []string{"uuid", "codex:uuid"},
			wantRaw:  []string{"uuid"},
			wantID:   "codex:uuid",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := &sessionIDRoutingService{
				details: tc.details,
				rawIDs:  tc.rawIDs,
			}
			ts := &toolset{svc: svc}
			_, out, err := ts.searchSessions(t.Context(), nil, searchSessionsIn{
				SessionID: tc.requested,
			})
			require.NoError(t, err)
			require.Len(t, out.Results, 1)
			assert.Equal(t, tc.wantID, out.Results[0].SessionID)
			assert.Equal(t, tc.details[tc.wantID].WebURL, out.Results[0].WebURL)
			assert.Equal(t, tc.wantGets, svc.getCalls)
			assert.Equal(t, tc.wantRaw, svc.rawCalls)
			assert.Zero(t, svc.searchCalls)
			t.Logf("head: gets=%v raw_suffix=%v search_calls=%d web_url=%s", svc.getCalls, svc.rawCalls, svc.searchCalls, out.Results[0].WebURL)
		})
	}
}

func TestSearchSessions_ChineseSegmentation(t *testing.T) {
	ts, d := newTestToolset(t)
	if !d.HasCJKFTS(t.Context()) {
		t.Skip("simple FTS5 runtime is not installed for this test process")
	}
	seedFTSSession(t, d, "chinese", "proj",
		"这是全文的搜索实现说明。", "2024-06-15T10:00:00Z")

	out := mustSearch(t, ts, searchSessionsIn{Query: "全文搜索"})
	require.Len(t, out.Results, 1)
	assert.Equal(t, "chinese", out.Results[0].SessionID)
	assert.Contains(t, out.Results[0].Snippet, "<mark>全文</mark>")
	assert.Contains(t, out.Results[0].Snippet, "<mark>搜索</mark>")

	phrase := mustSearch(t, ts, searchSessionsIn{Query: `"全文搜索"`})
	assert.Empty(t, phrase.Results, "explicit phrases must retain word adjacency")
}

func TestSearchSessions_JapaneseAndKoreanTerms(t *testing.T) {
	for _, tc := range []struct {
		name  string
		query string
		match string
		miss  string
	}{
		{"japanese", "かな", "かなを探します。", "なかを探します。"},
		{"korean", "검색", "검색합니다.", "색상 검토입니다."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts, d := newTestToolset(t)
			if !d.HasCJKFTS(t.Context()) {
				t.Skip("simple FTS5 runtime is not installed for this test process")
			}
			seedFTSSession(t, d, "match", "proj", tc.match, "2024-06-15T10:00:00Z")
			seedFTSSession(t, d, "miss", "proj", tc.miss, "2024-06-15T10:00:00Z")

			out := mustSearch(t, ts, searchSessionsIn{Query: tc.query})
			require.Len(t, out.Results, 1)
			assert.Equal(t, "match", out.Results[0].SessionID)
			assert.Contains(t, out.Results[0].Snippet, "<mark>"+tc.query+"</mark>")
		})
	}
}

func TestSearchSessions_QuerySyntax(t *testing.T) {
	ts, d := newTestToolset(t)
	seedFTSSession(t, d, "terms", "proj",
		`fix the bug with status:500 and say"hi`, "2024-06-15T10:00:00Z")
	for _, tc := range []struct {
		query string
		hits  int
	}{
		{"fix bug", 1},
		{"status:500", 1},
		{`say"hi`, 1},
		{`"say""hi"`, 1},
		{`"fix bug"`, 0},
		{`"fix" OR "missing"`, 1},
	} {
		t.Run(tc.query, func(t *testing.T) {
			out := mustSearch(t, ts, searchSessionsIn{Query: tc.query})
			assert.Len(t, out.Results, tc.hits)
		})
	}
}

func TestSearchSessions_ExcludesRecentlyActive(t *testing.T) {
	ts, d := newTestToolset(t)
	if !d.HasFTS(t.Context()) {
		t.Skip("FTS not available")
	}
	// s1 ended an hour before fixedNow -> kept; s2 ended 5 min before -> excluded.
	seedFTSSession(t, d, "s1", "proj", "shared term alpha", "2024-06-15T11:00:00Z")
	seedFTSSession(t, d, "s2", "proj", "shared term alpha", "2024-06-15T11:55:00Z")

	out := mustSearch(t, ts, searchSessionsIn{Query: "alpha"})
	require.Len(t, out.Results, 1)
	assert.Equal(t, "s1", out.Results[0].SessionID)
	assert.Equal(t, 1, out.ExcludedActive)

	// With include_active, the recent one is returned too.
	withActive := mustSearch(t, ts, searchSessionsIn{Query: "alpha", IncludeActive: true})
	assert.Len(t, withActive.Results, 2)
	assert.Zero(t, withActive.ExcludedActive)
}

func TestSearchSessions_EmptyActiveHint(t *testing.T) {
	ts, d := newTestToolset(t)
	if !d.HasFTS(t.Context()) {
		t.Skip("FTS not available")
	}
	seedFTSSession(t, d, "active-1", "proj", "shared needle", "2024-06-15T11:55:00Z")
	seedFTSSession(t, d, "active-2", "proj", "shared needle", "2024-06-15T11:56:00Z")
	seedFTSSession(t, d, "other", "other", "shared needle", "2024-06-15T11:57:00Z")

	in := searchSessionsIn{Query: "needle", Project: "proj"}
	out := mustSearch(t, ts, in)
	assert.Empty(t, out.Results)
	assert.Equal(t, 2, out.ExcludedActive)
	assert.Equal(t, []service.ContentSearchHint{{
		Code: "excluded_active", Message: "Sessions active in the last 10 minutes hidden from this page: 2. " +
			"Retry this request with include_active: true to see them; they may include your current conversation.",
		RetryWith: map[string]any{"include_active": true},
	}}, out.Hints)

	noMatch := mustSearch(t, ts, searchSessionsIn{Query: "absent"})
	assert.Empty(t, noMatch.Results)
	assert.Empty(t, noMatch.Hints)

	seedFTSSession(t, d, "older", "proj", "pageexample", "2024-06-15T11:00:00Z")
	seedFTSSession(t, d, "recent", "proj", "pageexample", "2024-06-15T11:55:00Z")
	mixed := mustSearch(t, ts, searchSessionsIn{Query: "pageexample"})
	assert.Len(t, mixed.Results, 1)
	assert.Equal(t, 1, mixed.ExcludedActive)
	assert.Empty(t, mixed.Hints)
	page := mustSearch(t, ts, searchSessionsIn{Query: "pageexample", Sort: "recency", Limit: 1})
	assert.Empty(t, page.Results)
	require.NotNil(t, page.NextCursor)
	require.Len(t, page.Hints, 1)
	assert.Equal(t, "Sessions active in the last 10 minutes hidden from this page: 1. "+
		"Retry this request with include_active: true to see them; they may include your current conversation. "+
		"To see later matches without including active sessions, pass next_cursor as cursor.", page.Hints[0].Message)
}

func mustSearch(t *testing.T, ts *toolset, in searchSessionsIn) searchSessionsOut {
	t.Helper()
	_, out, err := ts.searchSessions(t.Context(), nil, in)
	require.NoError(t, err)
	return out
}

// TestSearchSessions_Pagination walks the int cursor end to end: a first
// page sets next_cursor, and feeding it back returns the following,
// non-overlapping page.
func TestSearchSessions_Pagination(t *testing.T) {
	ts, d := newTestToolset(t)
	if !d.HasFTS(t.Context()) {
		t.Skip("FTS not available")
	}
	// Six sessions all matching "pageterm", with increasing ended_at so
	// recency ordering is deterministic. All old enough to not be excluded.
	for i := range 6 {
		id := "p" + string(rune('0'+i))
		ended := "2024-06-1" + string(rune('0'+i)) + "T10:00:00Z"
		seedFTSSession(t, d, id, "proj", "pageterm body", ended)
	}

	page1 := mustSearch(t, ts, searchSessionsIn{Query: "pageterm", Sort: "recency", Limit: 2})
	require.Len(t, page1.Results, 2)
	require.NotNil(t, page1.NextCursor, "first page should set next_cursor")

	page2 := mustSearch(t, ts, searchSessionsIn{
		Query: "pageterm", Sort: "recency", Limit: 2, Cursor: *page1.NextCursor,
	})
	require.Len(t, page2.Results, 2)

	seen := map[string]bool{}
	for _, r := range page1.Results {
		seen[r.SessionID] = true
	}
	for _, r := range page2.Results {
		assert.False(t, seen[r.SessionID],
			"page 2 must not repeat page 1 (overlap on %s)", r.SessionID)
	}
}

func TestListSessions_ReturnsRows(t *testing.T) {
	ts, d := newTestToolset(t)
	dbtest.SeedSession(t, d, "a-1", "proj-a", dbtest.WithMessageCounts(4, 2))
	dbtest.SeedSession(t, d, "b-1", "proj-b", dbtest.WithMessageCounts(4, 2))
	dbtest.SeedSession(t, d, "single", "proj-a", dbtest.WithMessageCounts(2, 1))

	_, out, err := ts.listSessions(t.Context(), nil, listSessionsIn{
		Project: "proj-a",
	})
	require.NoError(t, err)
	require.Len(t, out.Sessions, 1)
	assert.Equal(t, "a-1", out.Sessions[0].SessionID)
	assert.Equal(t, "proj-a", out.Sessions[0].Project)
	assert.True(t, out.ModelsAvailable)

	_, out, err = ts.listSessions(t.Context(), nil, listSessionsIn{
		Project:        "proj-a",
		IncludeOneShot: new(true),
	})
	require.NoError(t, err)
	assert.Len(t, out.Sessions, 2)
	assert.Equal(t, 2, out.Total)
}

func TestQueryRecall_ThreadsVectorModeAndReturnsDistilledEntries(t *testing.T) {
	ts, d := newTestToolset(t)
	dbtest.SeedSession(t, d, "s1", "agentsview")
	_, err := d.InsertRecallEntry(t.Context(), recalldb.RecallEntry{
		ID: "semantic-entry", Type: "fact", Scope: "project", Status: "accepted",
		Title: "Connection reuse", Body: "Keep idle resources available.",
		Project: "agentsview", SourceSessionID: "s1",
	})
	require.NoError(t, err)
	d.SetRecallVectorSearcher(&fakeMCPRecallVectorSearcher{hits: []db.RecallVectorHit{{
		EntryID: "semantic-entry", Score: 0.75,
	}}})

	_, out, err := ts.queryRecall(
		t.Context(), nil,
		queryRecallIn{
			Query: "database pool", Mode: recalldb.RecallQueryModeVector,
			Project: "agentsview", Limit: 5,
		},
	)

	require.NoError(t, err)
	assert.Equal(t, recalldb.RecallQueryModeVector, out.Mode)
	assert.Empty(t, out.QueryID,
		"a read-only MCP query must not append recall measurement rows")
	require.Len(t, out.Entries, 1)
	assert.Equal(t, "semantic-entry", out.Entries[0].ID)
	assert.Equal(t, []string{"semantic"}, out.Entries[0].MatchReasons)
}

func TestGetSessionOverview_TruncatedExit(t *testing.T) {
	t.Parallel()
	ts, d := newTestToolset(t)
	dbtest.SeedSession(t, d, "s", "proj", func(s *db.Session) {
		s.TerminationStatus = new(string(parser.TerminationToolCallPending))
		s.EndedAt = new(fixedNow.Add(-5 * time.Second).Format(time.RFC3339))
	})
	dbtest.SeedMessages(t, d, dbtest.UserMsg("s", 0, strings.Repeat(" ", 345)+"/exit is an example, keep working"))
	_, out, err := ts.sessionOverview(t.Context(), nil, sessionOverviewIn{SessionID: "s"})
	require.NoError(t, err)
	assert.Equal(t, "possibly_working", out.Status)
}

func TestGetSessionOverview_Status(t *testing.T) {
	old := fixedNow.Add(-2 * time.Hour).Format(time.RFC3339)
	recent := fixedNow.Add(-5 * time.Second).Format(time.RFC3339)
	state := func(termination, ended string) func(*db.Session) {
		return func(s *db.Session) {
			s.TerminationStatus, s.EndedAt = new(termination), new(ended)
		}
	}
	tests := []struct {
		name    string
		session func(*db.Session)
		last    string
		status  string
		guess   string
	}{
		{"clean quiet two hours", state("clean", old), "", "unknown", "waiting for approval"},
		{"automated flag alone does not end a finished turn", func(s *db.Session) {
			state("awaiting_user", old)(s)
			s.IsAutomated = true
		}, "", "waiting_on_user", "the turn finished"},
		{"finished turn non-interactive run", func(s *db.Session) {
			state("awaiting_user", old)(s)
			s.SessionKind = parser.SessionKindNonInteractive
		}, "", "ended", "nobody to reply"},
		{"finished turn automated sdk-cli run", func(s *db.Session) {
			state("awaiting_user", old)(s)
			s.Entrypoint, s.IsAutomated = "sdk-cli", true
		}, "", "unknown", "person waiting to reply"},
		{"finished turn parentless sdk-cli subagent", func(s *db.Session) {
			state("awaiting_user", old)(s)
			s.Entrypoint, s.RelationshipType = "sdk-cli", "subagent"
		}, "", "ended", "nobody to reply"},
		{"finished turn headless sdk-cli worker", func(s *db.Session) {
			state("awaiting_user", old)(s)
			s.Entrypoint, s.SessionKind = "sdk-cli", parser.SessionKindNonInteractive
			s.IsAutomated = true
		}, "", "ended", "nobody to reply"},
		{"finished turn subagent", func(s *db.Session) {
			state("awaiting_user", old)(s)
			s.RelationshipType, s.ParentSessionID = "subagent", new("parent")
		}, "", "ended", "nobody to reply"},
		{"Claude /exit ends the session", func(s *db.Session) {
			state(string(parser.TerminationToolCallPending), recent)(s)
		}, "/exit", "ended", ""},
		// Only Claude records /exit as a command; elsewhere it's plain prompt text.
		{"plain exit prompt outside Claude", func(s *db.Session) {
			state(string(parser.TerminationToolCallPending), recent)(s)
			s.Agent = string(parser.AgentCodex)
		}, "/exit", "possibly_working", "tool call or turn is unfinished"},
		// A just-started session with no end time is judged by its start.
		{"no end, recent start", func(s *db.Session) {
			s.StartedAt = new(recent)
		}, "", "possibly_working", "how recent the last recorded activity"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ts, d := newTestToolset(t)
			dbtest.SeedSession(t, d, "s", "proj", tc.session)
			if tc.last != "" {
				dbtest.SeedMessages(t, d, dbtest.UserMsg("s", 0, tc.last))
			}
			_, out, err := ts.sessionOverview(t.Context(), nil, sessionOverviewIn{SessionID: "s"})
			require.NoError(t, err)
			assert.Equal(t, tc.status, out.Status)
			assert.Contains(t, out.StatusGuess, tc.guess)
		})
	}
}

// A session stored without start or end times is judged by when it was first
// stored, as search_sessions does when it excludes active sessions.
func TestGetSessionOverview_StatusWithoutSessionTimes(t *testing.T) {
	ts, d := newTestToolset(t)
	dbtest.SeedSession(t, d, "fresh", "proj")
	for _, tc := range []struct {
		name   string
		age    time.Duration
		status string
	}{
		{"just stored", 0, "possibly_working"},
		{"stored two hours ago", 2 * time.Hour, "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts.now = func() time.Time { return time.Now().Add(tc.age) }
			_, out, err := ts.sessionOverview(t.Context(), nil, sessionOverviewIn{SessionID: "fresh"})
			require.NoError(t, err)
			assert.Equal(t, tc.status, out.Status)
		})
	}
}

// A worker a launcher once linked to a parent still has nobody to reply after
// the parent is deleted and a later sync rewrites it parentless.
func TestGetSessionOverview_StatusWorkerOfDeletedParent(t *testing.T) {
	ts, d := newTestToolset(t)
	ctx := t.Context()
	worker := func(s *db.Session) {
		s.Entrypoint, s.RelationshipType = "sdk-cli", "subagent"
		s.FirstMessage = new(`Read the complete task prompt from "/tmp/prompt.md" and carry out its instructions.`)
		s.UserMessageCount = 1
		s.TerminationStatus = new("awaiting_user")
		s.EndedAt = new(fixedNow.Add(-2 * time.Hour).Format(time.RFC3339))
	}
	dbtest.SeedSession(t, d, "parent", "proj")
	dbtest.SeedSession(t, d, "worker", "proj", worker)
	_, err := d.SetSessionExternalParent(ctx, "worker", "parent")
	require.NoError(t, err)
	require.NoError(t, d.DeleteSession(ctx, "parent"))
	dbtest.SeedSession(t, d, "worker", "proj", worker)

	daemon := httptest.NewUnstartedServer(nil)
	srv := server.New(config.Config{
		Host: "127.0.0.1", Port: daemon.Listener.Addr().(*net.TCPAddr).Port, DataDir: t.TempDir(),
	}, d, nil)
	daemon.Config.Handler = srv.Handler()
	daemon.Start()
	t.Cleanup(daemon.Close)
	remote := &toolset{svc: servicehttp.NewHTTPBackend(daemon.URL, "", false, ""), now: ts.now}
	for name, backend := range map[string]*toolset{"direct": ts, "http": remote} {
		t.Run(name, func(t *testing.T) {
			_, out, err := backend.sessionOverview(t.Context(), nil, sessionOverviewIn{SessionID: "worker"})
			require.NoError(t, err)
			assert.Equal(t, "ended", out.Status)
			assert.Contains(t, out.StatusGuess, "nobody to reply")
		})
	}
}

func TestGetSessionOverview(t *testing.T) {
	ts, d := newTestToolset(t)
	cwd := "/home/u/proj"
	first := "open the door"
	dbtest.SeedSession(t, d, "s1", "proj", func(s *db.Session) {
		s.MessageCount = 4
		s.UserMessageCount = 2
		s.Cwd = cwd
		s.FirstMessage = &first
		s.ForkedFromSessionID = "original"
	})
	closed := dbtest.AsstMsg("s1", 3, "closed")
	closed.Timestamp = "2024-06-15T10:00:00Z"
	require.NoError(t, d.InsertMessages(t.Context(), []db.Message{
		dbtest.UserMsg("s1", 0, "open the door"),
		dbtest.AsstMsg("s1", 1, "opening"),
		dbtest.UserMsg("s1", 2, "now close it"),
		closed,
	}))

	_, out, err := ts.sessionOverview(t.Context(), nil, sessionOverviewIn{
		SessionID: "s1",
	})
	require.NoError(t, err)
	assert.Equal(t, "s1", out.Session.SessionID)
	assert.Equal(t, "original", out.Session.ForkedFromID)
	assert.Equal(t, cwd, out.CWD)
	assert.Equal(t, "open the door", out.FirstMessage)
	require.NotEmpty(t, out.LastMessages)
	// Tail is restored to chronological (ascending) ordinal order.
	for i := 1; i < len(out.LastMessages); i++ {
		assert.Less(t, out.LastMessages[i-1].Ordinal, out.LastMessages[i].Ordinal)
	}
	// The very last message is surfaced.
	assert.Equal(t, "closed", out.LastMessages[len(out.LastMessages)-1].Content)
	assert.Equal(t, closed.Timestamp, out.LastMessageAt)
}

func TestGetSessionOverview_HTTPFullPageAtStart(t *testing.T) {
	ts, d := newTestToolset(t)
	dbtest.SeedSession(t, d, "s", "proj")
	messages := []db.Message{dbtest.UserMsg("s", 0, "hello"), dbtest.AsstMsg("s", 1, "hi")}
	for i := 2; i < overviewTailFetch; i++ {
		messages = append(messages, db.Message{SessionID: "s", Ordinal: i, Role: "user", IsSystem: true})
	}
	require.NoError(t, d.InsertMessages(t.Context(), messages))
	daemon := httptest.NewUnstartedServer(nil)
	srv := server.New(config.Config{
		Host: "127.0.0.1", Port: daemon.Listener.Addr().(*net.TCPAddr).Port, DataDir: t.TempDir(),
	}, d, nil)
	daemon.Config.Handler = srv.Handler()
	daemon.Start()
	t.Cleanup(daemon.Close)
	remote := &toolset{svc: servicehttp.NewHTTPBackend(daemon.URL, "", false, ""), now: ts.now}
	_, out, err := remote.sessionOverview(t.Context(), nil, sessionOverviewIn{SessionID: "s"})
	require.NoError(t, err)
	require.Len(t, out.LastMessages, 2)
	assert.Equal(t, "hello", out.LastMessages[0].Content)
	assert.Equal(t, "hi", out.LastMessages[1].Content)
}

func TestGetSessionOverview_TrailingSystemMessages(t *testing.T) {
	for _, agent := range []string{"claude", "codex"} {
		t.Run(agent, func(t *testing.T) {
			ts, d := newTestToolset(t)
			dbtest.SeedSession(t, d, "s", "proj", func(s *db.Session) { s.Agent = agent; s.EndedAt = new(fixedNow.Format(time.RFC3339)) })
			messages := []db.Message{dbtest.UserMsg("s", 0, "hello"), dbtest.AsstMsg("s", 1, "hi"), dbtest.UserMsg("s", 2, "/exit")}
			for i := 3; i < 28; i++ {
				messages = append(messages, db.Message{SessionID: "s", Ordinal: i, Role: "user", Content: "system noise", IsSystem: true})
			}
			require.NoError(t, d.InsertMessages(t.Context(), messages))
			_, out, err := ts.sessionOverview(t.Context(), nil, sessionOverviewIn{SessionID: "s"})
			require.NoError(t, err)
			require.Len(t, out.LastMessages, 3)
			assert.Equal(t, "/exit", out.LastMessages[2].Content)
			if agent == "claude" {
				assert.Equal(t, "ended", out.Status)
			} else {
				assert.Equal(t, "possibly_working", out.Status)
			}
		})
	}
}

func TestGetSessionOverview_NotFound(t *testing.T) {
	ts, _ := newTestToolset(t)
	_, _, err := ts.sessionOverview(t.Context(), nil, sessionOverviewIn{
		SessionID: "nope",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
}

func TestGetMessages_RoleFilterAndTruncation(t *testing.T) {
	ts, d := newTestToolset(t)
	dbtest.SeedSession(t, d, "s1", "proj", func(s *db.Session) {
		s.MessageCount = 3
		s.UserMessageCount = 1
	})
	long := make([]byte, 50)
	for i := range long {
		long[i] = 'x'
	}
	sysMsg := db.Message{
		SessionID: "s1", Ordinal: 1, Role: "system",
		Content: "system noise", IsSystem: true, ContentLength: len("system noise"),
	}
	require.NoError(t, d.InsertMessages(t.Context(), []db.Message{
		dbtest.UserMsg("s1", 0, string(long)),
		sysMsg,
		dbtest.AsstMsg("s1", 2, "short reply"),
	}))

	_, out, err := ts.getMessages(t.Context(), nil, getMessagesIn{
		SessionID:          "s1",
		MaxCharsPerMessage: 10,
	})
	require.NoError(t, err)
	// system message filtered out; user+assistant kept.
	require.Len(t, out.Messages, 2)
	assert.Equal(t, 1, out.Filtered, "the system message is filtered")
	// The 50-char user message is truncated to 10 with FullLength set.
	first := out.Messages[0]
	assert.True(t, first.Truncated)
	assert.Equal(t, 50, first.FullLength)
	assert.Len(t, first.Content, 10)
}

func TestGetMessages_TextMode(t *testing.T) {
	ts, d := newTestToolset(t)
	const sessionID = "text-modes"
	const rendered = "[Thinking] plan\n[Bash] echo hi\nHello"
	const toolOnly = "[Bash] echo hi"
	const legacy = "[Thinking] old plan\nLegacy answer"
	dbtest.SeedSessionWithMessages(t, d, sessionID, "proj", []db.Message{
		{SessionID: sessionID, Ordinal: 0, Role: "assistant", Content: rendered, ThinkingText: "plan", DialogueText: new("Hello"), HasThinking: true, HasToolUse: true},
		{SessionID: sessionID, Ordinal: 1, Role: "assistant", Content: toolOnly, DialogueText: new(""), HasToolUse: true},
		{SessionID: sessionID, Ordinal: 2, Role: "assistant", Content: legacy, ThinkingText: "old plan", HasThinking: true},
	}, dbtest.WithMessageCounts(3, 0))

	_, visible, err := ts.getMessages(t.Context(), nil, getMessagesIn{SessionID: sessionID, TextMode: "visible"})
	require.NoError(t, err)
	require.Len(t, visible.Messages, 2)
	assert.Equal(t, 1, visible.Filtered)
	assert.Equal(t, "Hello", visible.Messages[0].Content)
	assert.True(t, visible.Messages[0].HasToolUse)
	assert.Empty(t, visible.Messages[0].Gap)
	assert.Equal(t, 2, visible.Messages[1].Ordinal)
	assert.Equal(t, legacy, visible.Messages[1].Content)
	assert.Equal(t, "visible_text_unavailable", visible.Messages[1].Gap)

	// A trailing tool-only turn was scanned and counted in the window;
	// continuing from next_from must not count it a second time.
	_, around, err := ts.getMessages(t.Context(), nil, getMessagesIn{
		SessionID: sessionID, TextMode: "visible", Around: new(0), Before: new(0), After: new(1),
	})
	require.NoError(t, err)
	assert.Equal(t, visible.Messages[:1], around.Messages)
	assert.Equal(t, 1, around.Filtered)
	assert.Equal(t, new(2), around.NextFrom)

	_, implicit, err := ts.getMessages(t.Context(), nil, getMessagesIn{SessionID: sessionID})
	require.NoError(t, err)
	_, stored, err := ts.getMessages(t.Context(), nil, getMessagesIn{SessionID: sessionID, TextMode: "stored"})
	require.NoError(t, err)
	assert.Equal(t, implicit, stored)
	require.Len(t, stored.Messages, 3)
	assert.Zero(t, stored.Filtered)
	for i, want := range []string{rendered, toolOnly, legacy} {
		assert.Equal(t, want, stored.Messages[i].Content)
		assert.Empty(t, stored.Messages[i].Gap)
	}
	body, err := json.Marshal(stored)
	require.NoError(t, err)
	assert.NotContains(t, string(body), `"gap"`)

	_, _, err = ts.getMessages(t.Context(), nil, getMessagesIn{SessionID: sessionID, TextMode: "unknown"})
	require.ErrorContains(t, err, "text_mode must be stored or visible")

	t.Run("daemon", func(t *testing.T) {
		daemon := httptest.NewUnstartedServer(nil)
		srv := server.New(config.Config{
			Host: "127.0.0.1", Port: daemon.Listener.Addr().(*net.TCPAddr).Port, DataDir: t.TempDir(),
		}, d, nil)
		daemon.Config.Handler = srv.Handler()
		daemon.Start()
		t.Cleanup(daemon.Close)
		remote := &toolset{svc: servicehttp.NewHTTPBackend(daemon.URL, "", false, "")}
		in := getMessagesIn{SessionID: sessionID, TextMode: "visible"}
		_, page, err := remote.getMessages(t.Context(), nil, in)
		require.NoError(t, err)
		assert.Equal(t, visible.Messages, page.Messages)
		assert.Equal(t, 1, page.Filtered)

		in.Around, in.MaxCharsPerMessage = new(0), 3
		_, window, err := remote.getMessages(t.Context(), nil, in)
		require.NoError(t, err)
		require.Len(t, window.Messages, 2)
		assert.Equal(t, "Hel", window.Messages[0].Content)
		require.NotEmpty(t, window.Messages[0].BodyCursor)
		_, part, err := remote.getMessages(t.Context(), nil, getMessagesIn{
			SessionID: sessionID, BodyCursor: window.Messages[0].BodyCursor,
		})
		require.NoError(t, err)
		require.Len(t, part.Messages, 1)
		assert.Equal(t, "lo", part.Messages[0].Content)
		assert.Empty(t, part.Messages[0].Gap)

		remote.svc = servicehttp.NewHTTPBackendForServer(daemon.URL, "", servicehttp.HTTPServerCapabilities{APIVersion: 71})
		_, legacyPage, err := remote.getMessages(t.Context(), nil, getMessagesIn{SessionID: sessionID, TextMode: "visible"})
		require.NoError(t, err)
		require.Len(t, legacyPage.Messages, 3)
		assert.Equal(t, rendered, legacyPage.Messages[0].Content)
		assert.Equal(t, "visible_text_unavailable", legacyPage.Messages[0].Gap)
	})
}

func TestGetMessages_BodyCursorContinuesUnicodeMessage(t *testing.T) {
	ts, d := newTestToolset(t)
	dbtest.SeedSessionWithMessages(t, d, "body", "proj", []db.Message{
		dbtest.UserMsg("body", 0, "αβγδεζηθικ"),
		dbtest.UserMsg("body", 1, "next message"),
	}, dbtest.WithMessageCounts(2, 2))
	_, page, err := ts.getMessages(t.Context(), nil, getMessagesIn{
		SessionID: "body", Limit: 2, MaxCharsPerMessage: 4,
	})
	require.NoError(t, err)
	require.Len(t, page.Messages, 2)
	assert.Equal(t, "αβγδ", page.Messages[0].Content)
	assert.Equal(t, 10, page.Messages[0].FullLength)
	revision := page.TranscriptRevision
	require.NotEmpty(t, revision)
	for _, chunk := range []string{"εζηθ", "ικ"} {
		assert.Nil(t, page.NextFrom)
		cursor := page.Messages[0].BodyCursor
		require.NotEmpty(t, cursor)
		_, page, err = ts.getMessages(t.Context(), nil, getMessagesIn{
			SessionID: "body", BodyCursor: cursor, MaxCharsPerMessage: 4,
		})
		require.NoError(t, err)
		require.Len(t, page.Messages, 1)
		assert.Equal(t, revision, page.TranscriptRevision)
		assert.Equal(t, chunk, page.Messages[0].Content)
	}
	assert.False(t, page.Messages[0].Truncated)
	assert.Empty(t, page.Messages[0].BodyCursor)
	// Resume after both scanned messages, even though we followed the first.
	assert.Equal(t, new(2), page.NextFrom)
}

func TestGetMessages_BodyCursorRejectsChangedTranscript(t *testing.T) {
	ts, d := newTestToolset(t)
	dbtest.SeedSessionWithMessages(t, d, "body", "proj", []db.Message{
		dbtest.UserMsg("body", 0, "abcdefghij"),
	}, dbtest.WithMessageCounts(1, 1))

	_, first, err := ts.getMessages(t.Context(), nil, getMessagesIn{
		SessionID: "body", MaxCharsPerMessage: 4,
	})
	require.NoError(t, err)
	require.NotEmpty(t, first.Messages[0].BodyCursor)
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "body", []db.Message{
		dbtest.UserMsg("body", 0, "changed body"),
	}))

	_, _, err = ts.getMessages(t.Context(), nil, getMessagesIn{
		SessionID: "body", BodyCursor: first.Messages[0].BodyCursor,
		MaxCharsPerMessage: 4,
	})
	require.ErrorIs(t, err, service.ErrSourceChanged)
}

// A running session gains messages between reads. They change the transcript
// revision but not the cited message, so its body cursor must keep working.
func TestGetMessages_BodyCursorSurvivesAppendedMessages(t *testing.T) {
	for _, mode := range []string{"", "visible"} {
		t.Run("mode="+mode, func(t *testing.T) {
			ts, d := newTestToolset(t)
			const id = "growing"
			dbtest.SeedSessionWithMessages(t, d, id, "proj", []db.Message{
				dbtest.UserMsg(id, 0, "abcdefghij"),
			}, dbtest.WithMessageCounts(1, 1))

			_, first, err := ts.getMessages(t.Context(), nil, getMessagesIn{
				SessionID: id, TextMode: mode, MaxCharsPerMessage: 4,
			})
			require.NoError(t, err)
			require.Len(t, first.Messages, 1)
			assert.Equal(t, "abcd", first.Messages[0].Content)
			require.NotEmpty(t, first.Messages[0].BodyCursor)

			require.NoError(t, d.InsertMessages(t.Context(), []db.Message{dbtest.UserMsg(id, 1, "next turn")}))

			_, rest, err := ts.getMessages(t.Context(), nil, getMessagesIn{
				SessionID: id, BodyCursor: first.Messages[0].BodyCursor, MaxCharsPerMessage: 20,
			})
			require.NoError(t, err)
			require.Len(t, rest.Messages, 1)
			assert.Equal(t, "efghij", rest.Messages[0].Content)
			assert.Empty(t, rest.Messages[0].BodyCursor)
		})
	}
}

func TestGetMessages_BodyCursorHonorsExpectedRevision(t *testing.T) {
	for _, mode := range []string{"", "visible"} {
		t.Run("mode="+mode, func(t *testing.T) {
			ts, d := newTestToolset(t)
			const id = "pinned"
			dbtest.SeedSessionWithMessages(t, d, id, "proj", []db.Message{
				dbtest.UserMsg(id, 0, "abcdefghij"),
			}, dbtest.WithMessageCounts(1, 1))
			read := func(cursor, revision string) (getMessagesOut, error) {
				_, out, err := ts.getMessages(t.Context(), nil, getMessagesIn{
					SessionID: id, TextMode: mode, MaxCharsPerMessage: 4,
					BodyCursor: cursor, ExpectedRevision: revision,
				})
				return out, err
			}

			first, err := read("", "")
			require.NoError(t, err)
			require.Len(t, first.Messages, 1)
			cursor := first.Messages[0].BodyCursor
			require.NotEmpty(t, cursor)
			same, err := read(cursor, first.TranscriptRevision)
			require.NoError(t, err)
			require.Len(t, same.Messages, 1)
			assert.Equal(t, "efgh", same.Messages[0].Content)

			require.NoError(t, d.InsertMessages(t.Context(), []db.Message{dbtest.UserMsg(id, 1, "next turn")}))

			_, err = read(cursor, first.TranscriptRevision)
			require.ErrorIs(t, err, service.ErrSourceChanged)

			// Without the revision the read continues, and its next cursor
			// works with the revision it reports.
			second, err := read(cursor, "")
			require.NoError(t, err)
			require.Len(t, second.Messages, 1)
			assert.Equal(t, "efgh", second.Messages[0].Content)
			require.NotEqual(t, first.TranscriptRevision, second.TranscriptRevision)
			last, err := read(second.Messages[0].BodyCursor, second.TranscriptRevision)
			require.NoError(t, err)
			require.Len(t, last.Messages, 1)
			assert.Equal(t, "ij", last.Messages[0].Content)
		})
	}
}

func TestGetMessages_VisibleBodyCursorRejectsDialogueOnlyChanges(t *testing.T) {
	for _, tc := range []struct {
		name     string
		body     string
		updated  string
		maxChars int
		gap      bool
	}{
		{name: "same length", body: "abcdefghij", updated: "abcde12345", maxChars: 4},
		{name: "shorter than offset", body: "abcdefghij", updated: "ab", maxChars: 4},
		{name: "byte budget", body: strings.Repeat("界", 5000), updated: "short", maxChars: maxMaxCharsPerMessage},
		{name: "gap fallback", body: "stored output", updated: "visible only", maxChars: 4, gap: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts, d := newTestToolset(t)
			const id = "visible-body"
			m := dbtest.UserMsg(id, 0, "rendered: "+tc.body)
			m.DialogueText = &tc.body
			if tc.gap {
				m.Content, m.DialogueText = tc.body, nil
			}
			dbtest.SeedSessionWithMessages(t, d, id, "proj", []db.Message{m}, dbtest.WithMessageCounts(1, 1))
			in := getMessagesIn{SessionID: id, TextMode: "visible", MaxCharsPerMessage: tc.maxChars}
			_, first, err := ts.getMessages(t.Context(), nil, in)
			require.NoError(t, err)
			require.Len(t, first.Messages, 1)
			cursor, err := decodeMessageBodyCursor(first.Messages[0].BodyCursor)
			require.NoError(t, err)
			assert.NotEmpty(t, cursor.BodyHash)
			if tc.gap {
				assert.Equal(t, "visible_text_unavailable", first.Messages[0].Gap)
			}
			// Update only the projection; the ordinary transcript revision is unchanged.
			raw, err := sql.Open("agentsview_archive_sqlite3", d.Path())
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, raw.Close()) })
			_, err = raw.ExecContext(t.Context(), `UPDATE messages SET dialogue_text=? WHERE session_id=? AND ordinal=0`, tc.updated, id)
			require.NoError(t, err)
			_, updated, err := ts.getMessages(t.Context(), nil, in)
			require.NoError(t, err)
			assert.Equal(t, first.TranscriptRevision, updated.TranscriptRevision)
			_, _, err = ts.getMessages(t.Context(), nil, getMessagesIn{SessionID: id, BodyCursor: first.Messages[0].BodyCursor})
			require.ErrorIs(t, err, service.ErrSourceChanged)
		})
	}
}

// Stored cursors stay version 2 without a text mode, so older servers still
// read them, and a cursor issued before the body hash still continues.
func TestGetMessages_StoredBodyCursorKeepsV2Compatibility(t *testing.T) {
	ts, d := newTestToolset(t)
	const id = "stored-v2"
	dbtest.SeedSessionWithMessages(t, d, id, "proj", []db.Message{{
		SessionID: id, Role: "assistant", Content: "[Thinking] stored text",
		ThinkingText: "stored", DialogueText: new("visible text"), HasToolUse: true,
	}}, dbtest.WithMessageCounts(1, 0))
	for _, tc := range []struct {
		limit int
		field string
		next  *int
	}{
		{limit: 2},
		{limit: 1, field: `,"n":1`, next: new(1)},
	} {
		_, first, err := ts.getMessages(t.Context(), nil, getMessagesIn{
			SessionID: id, TextMode: "stored", Limit: tc.limit, MaxCharsPerMessage: 4,
		})
		require.NoError(t, err)
		require.Len(t, first.Messages, 1)
		assert.Equal(t, "[Thi", first.Messages[0].Content)
		assert.Nil(t, first.NextFrom)
		cursor, err := decodeMessageBodyCursor(first.Messages[0].BodyCursor)
		require.NoError(t, err)
		assert.Equal(t, 2, cursor.Version)
		assert.Empty(t, cursor.TextMode)
		// Rebuild the pre-text_mode v2 payload with the live bindings.
		legacy := fmt.Sprintf(`{"v":2,"s":%q,"i":"stored-v2","r":%q,"o":0,"p":4%s}`, cursor.EvidenceSource, cursor.Revision, tc.field)
		for name, bodyCursor := range map[string]string{
			"current": first.Messages[0].BodyCursor,
			"legacy":  base64.RawURLEncoding.EncodeToString([]byte(legacy)),
		} {
			_, continued, err := ts.getMessages(t.Context(), nil, getMessagesIn{SessionID: id, BodyCursor: bodyCursor})
			require.NoError(t, err, name)
			require.Len(t, continued.Messages, 1, name)
			assert.Equal(t, "nking] stored text", continued.Messages[0].Content, name)
			assert.True(t, continued.Messages[0].HasToolUse, name)
			assert.Empty(t, continued.Messages[0].BodyCursor, name)
			assert.Equal(t, tc.next, continued.NextFrom, name)
		}
	}
}

func TestGetMessages_RevisionDoesNotSwitchHostCopy(t *testing.T) {
	ts, d := newTestToolset(t)
	dbtest.SeedSessionWithMessages(t, d, "codex:uuid", "proj", []db.Message{
		dbtest.UserMsg("codex:uuid", 0, "original message"),
	}, dbtest.WithMessageCounts(1, 1))
	_, first, err := ts.getMessages(t.Context(), nil, getMessagesIn{SessionID: "uuid"})
	require.NoError(t, err)
	require.NotEmpty(t, first.TranscriptRevision)
	original, err := d.GetSession(t.Context(), "codex:uuid")
	require.NoError(t, err)
	t.Run("matching revisions", func(t *testing.T) {
		_, continuation, err := ts.getMessages(t.Context(), nil, getMessagesIn{SessionID: "uuid", ExpectedRevision: first.TranscriptRevision})
		require.NoError(t, err)
		require.Len(t, continuation.Messages, 1)
		require.Equal(t, "original message", continuation.Messages[0].Content)
		_, _, err = ts.getMessages(t.Context(), nil, getMessagesIn{SessionID: "codex:uuid", ExpectedRevision: *original.TranscriptRevision})
		require.NoError(t, err)
	})
	dbtest.SeedSessionWithMessages(t, d, "host~codex:uuid", "proj", []db.Message{
		dbtest.UserMsg("host~codex:uuid", 0, "other host message"),
	}, dbtest.WithMessageCounts(1, 1))
	t.Run("body cursor with sibling", func(t *testing.T) {
		_, truncated, err := ts.getMessages(t.Context(), nil, getMessagesIn{SessionID: "codex:uuid", MaxCharsPerMessage: 4})
		require.NoError(t, err)
		require.Len(t, truncated.Messages, 1)
		_, chunk, err := ts.getMessages(t.Context(), nil, getMessagesIn{SessionID: "uuid", BodyCursor: truncated.Messages[0].BodyCursor, MaxCharsPerMessage: 4})
		require.NoError(t, err)
		require.Len(t, chunk.Messages, 1)
		require.Equal(t, "inal", chunk.Messages[0].Content)
	})
	sibling, err := d.GetSession(t.Context(), "host~codex:uuid")
	require.NoError(t, err)
	// Equal revisions ensure a counter comparison alone cannot reject the sibling.
	require.Equal(t, original.TranscriptRevision, sibling.TranscriptRevision)
	require.NoError(t, d.DeleteSession(t.Context(), "codex:uuid"))
	t.Run("bound revision after delete", func(t *testing.T) {
		_, _, err := ts.getMessages(t.Context(), nil, getMessagesIn{SessionID: "uuid", ExpectedRevision: first.TranscriptRevision})
		require.ErrorIs(t, err, service.ErrSourceChanged)
	})
	t.Run("unbound revision after delete", func(t *testing.T) {
		for _, id := range []string{"uuid", "codex:uuid"} {
			_, _, err := ts.getMessages(t.Context(), nil, getMessagesIn{SessionID: id, ExpectedRevision: *original.TranscriptRevision})
			assert.ErrorIs(t, err, service.ErrSourceChanged)
		}
	})
}

func TestGetMessages_ContinuationRejectsDeletedSession(t *testing.T) {
	ts, d := newTestToolset(t)
	dbtest.SeedSessionWithMessages(t, d, "codex:body", "proj", []db.Message{
		dbtest.UserMsg("codex:body", 0, "abcdefghij"),
	}, dbtest.WithMessageCounts(1, 1))

	_, first, err := ts.getMessages(t.Context(), nil, getMessagesIn{SessionID: "body"})
	require.NoError(t, err)
	require.NotEmpty(t, first.TranscriptRevision)
	require.NoError(t, d.DeleteSession(t.Context(), "codex:body"))

	_, _, err = ts.getMessages(t.Context(), nil, getMessagesIn{SessionID: "body", ExpectedRevision: first.TranscriptRevision})
	require.ErrorIs(t, err, service.ErrSourceChanged)
}

// Even when a caller explicitly allow-lists the "system" role, get_messages
// must still drop IsSystem-flagged messages: the schema promises system
// messages are always excluded. The IsSystem gate short-circuits ahead of the
// role allowlist, so an allow-listed assistant message comes through while the
// equally allow-listed system message stays filtered. This pins the
// security-relevant ordering against a future change that let an explicit
// roles request surface system content.
func TestGetMessages_ExplicitSystemRoleStillFiltered(t *testing.T) {
	ts, d := newTestToolset(t)
	dbtest.SeedSession(t, d, "s1", "proj", func(s *db.Session) {
		s.MessageCount = 3
		s.UserMessageCount = 1
	})
	require.NoError(t, d.InsertMessages(t.Context(), []db.Message{
		dbtest.UserMsg("s1", 0, "hello"),
		{
			SessionID: "s1", Ordinal: 1, Role: "system",
			Content: "system noise", IsSystem: true, ContentLength: len("system noise"),
		},
		dbtest.AsstMsg("s1", 2, "short reply"),
	}))

	_, out, err := ts.getMessages(t.Context(), nil, getMessagesIn{
		SessionID: "s1",
		Roles:     []string{"system", "assistant"},
	})
	require.NoError(t, err)
	// The allow-listed assistant message is returned; the system message is
	// not, even though "system" was also allow-listed. The user message is
	// filtered because its role is not in the allowlist.
	require.Len(t, out.Messages, 1)
	assert.Equal(t, "assistant", out.Messages[0].Role)
	for _, m := range out.Messages {
		assert.NotEqual(t, "system", m.Role, "system messages must never be returned")
	}
	assert.Equal(t, 2, out.Filtered)
}

func TestSearchContent_SubstringMatch(t *testing.T) {
	ts, d := newTestToolset(t)
	// Not a one-shot: content search excludes one-shot sessions by default.
	// An explicit old ended_at keeps it out of the active-session guard.
	dbtest.SeedSession(t, d, "s1", "proj", func(s *db.Session) {
		s.MessageCount = 3
		s.UserMessageCount = 2
		ended := "2024-06-15T10:00:00Z"
		s.EndedAt = &ended
	})
	require.NoError(t, d.InsertMessages(t.Context(), []db.Message{
		dbtest.UserMsg("s1", 0, "error code DEADBEEF here"),
		dbtest.AsstMsg("s1", 1, "looking into it"),
	}))

	_, out, err := ts.searchContent(t.Context(), nil, searchContentIn{
		Pattern: new("DEADBEEF"),
		Mode:    "substring",
	})
	require.NoError(t, err)
	require.Len(t, out.Matches, 1)
	assert.Equal(t, "s1", out.Matches[0].SessionID)
}

func TestSearchContent_QueryAliasesPattern(t *testing.T) {
	fake := &fakeContentSearchService{result: &service.ContentSearchResult{}}
	ctx := t.Context()
	serverEnd, clientEnd := mcp.NewInMemoryTransports()
	st, err := newServer(ServeOptions{
		Service: fake,
		Now:     func() time.Time { return fixedNow },
	}).Connect(ctx, serverEnd, nil)
	require.NoError(t, err)
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "v0"}, nil)
	// CallTool fills in empty arguments, so drop them just before sending.
	var omitArguments bool
	client.AddSendingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if params, ok := req.GetParams().(*mcp.CallToolParams); ok && omitArguments {
				params.Arguments = nil
			}
			return next(ctx, method, req)
		}
	})
	ct, err := client.Connect(ctx, clientEnd, nil)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, ct.Close())
		require.NoError(t, st.Wait())
	}()

	for _, args := range []map[string]any{
		{"pattern": "login timeout"},
		{"query": "login timeout"},
		{"pattern": "login timeout", "query": "login timeout"},
	} {
		fake.lastReq = service.ContentSearchRequest{}
		res, err := ct.CallTool(ctx, callParams(ToolSearchContent, args))
		require.NoError(t, err)
		require.False(t, res.IsError, "%v", args)
		assert.Equal(t, "login timeout", fake.lastReq.Pattern, "%v", args)
	}

	omitArguments = true
	res, err := ct.CallTool(ctx, &mcp.CallToolParams{Name: ToolSearchContent})
	require.NoError(t, err)
	require.True(t, res.IsError)
	text, ok := res.Content[0].(*mcp.TextContent)
	require.True(t, ok)
	assert.Contains(t, text.Text, "pattern or concepts required")
}

func TestSearchContent_ReportsMatchedWords(t *testing.T) {
	fake := &fakeContentSearchService{result: &service.ContentSearchResult{
		Matches: []db.ContentMatch{{MatchedWords: 2}},
	}}
	ts := &toolset{svc: fake}
	_, out, err := ts.searchContent(t.Context(), nil, searchContentIn{Pattern: new("invoice rounding decision"), IncludeActive: true})
	require.NoError(t, err)
	require.Len(t, out.Matches, 1)
	assert.Equal(t, 2, out.Matches[0].MatchedWords)
}

// TestSearchContent_ContextRedactsSecretByDefault verifies that a secret in
// a message adjacent to a search match comes back redacted in
// context_before through the real service (not a fake), proving the MCP
// transport inherits directBackend's context redaction: MCP has no reveal
// opt-in, so this path must always come out redacted.
func TestSearchContent_ContextRedactsSecretByDefault(t *testing.T) {
	ts, d := newTestToolset(t)
	dbtest.SeedSession(t, d, "s1", "proj", func(s *db.Session) {
		s.MessageCount = 3
		s.UserMessageCount = 2
		ended := "2024-06-15T10:00:00Z"
		s.EndedAt = &ended
	})
	require.NoError(t, d.InsertMessages(t.Context(), []db.Message{
		dbtest.UserMsg("s1", 0, "my key is AKIA7QHWN2DKR4FYPLJM ok"),
		dbtest.AsstMsg("s1", 1, "noted"),
		dbtest.UserMsg("s1", 2, "DEADBEEF marks the match"),
	}))

	_, out, err := ts.searchContent(t.Context(), nil, searchContentIn{
		Pattern: new("DEADBEEF"), Mode: "substring", Context: 2,
	})
	require.NoError(t, err)
	require.Len(t, out.Matches, 1)
	require.Len(t, out.Matches[0].ContextBefore, 2)
	for _, cm := range out.Matches[0].ContextBefore {
		assert.NotContains(t, cm.Content, "AKIA7QHWN2DKR4FYPLJM",
			"MCP has no reveal opt-in, so context must always come back redacted: %q", cm.Content)
	}
}

func TestUsageSummary_EmptyRange(t *testing.T) {
	ts, _ := newTestToolset(t)
	_, out, err := ts.usageSummary(t.Context(), nil, usageSummaryIn{
		From: "2024-06-01", To: "2024-06-03",
	})
	require.NoError(t, err)
	require.NotNil(t, out)
	assert.Equal(t, "2024-06-01", out.From)
	assert.Equal(t, "2024-06-03", out.To)
}

// recordingService captures the request a tool builds, so MCP-layer
// request mapping can be asserted without a full backend. Unused methods
// fall through to the embedded nil interface (never called by the tools
// under test).
type recordingService struct {
	service.SessionService
	lastUsage service.UsageRequest
}

func (r *recordingService) UsageSummary(
	_ context.Context, req service.UsageRequest,
) (*service.UsageSummaryResult, error) {
	r.lastUsage = req
	return &service.UsageSummaryResult{From: req.From, To: req.To}, nil
}

func TestUsageSummary_BranchRequest(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		in           usageSummaryIn
		wantBranch   string
		wantByBranch bool
		wantErr      string
	}{
		{name: "no branch options", in: usageSummaryIn{Project: "p"}},
		{
			name:       "branch scoped to its project",
			in:         usageSummaryIn{Project: "p", GitBranch: "main"},
			wantBranch: db.EncodeBranchFilterToken("p", "main"),
		},
		{name: "per-branch totals", in: usageSummaryIn{ByBranch: true}, wantByBranch: true},
		{
			name:    "branch without project",
			in:      usageSummaryIn{GitBranch: "main"},
			wantErr: "git_branch requires project",
		},
		{
			name:    "branch with several projects",
			in:      usageSummaryIn{Project: "p,q", GitBranch: "main"},
			wantErr: "git_branch requires a single project",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rec := &recordingService{}
			ts := &toolset{svc: rec, now: func() time.Time { return fixedNow }}
			_, _, err := ts.usageSummary(t.Context(), nil, tt.in)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantBranch, rec.lastUsage.GitBranch)
			require.NotNil(t, rec.lastUsage.BranchBreakdowns)
			assert.Equal(t, tt.wantByBranch, *rec.lastUsage.BranchBreakdowns)
		})
	}
}

// get_usage_summary must request one-shot sessions (matching the REST
// /usage/summary default), since cost analysis wants every session.
func TestUsageSummary_RequestsOneShotSessions(t *testing.T) {
	t.Parallel()
	rec := &recordingService{}
	ts := &toolset{svc: rec, now: func() time.Time { return fixedNow }}
	_, _, err := ts.usageSummary(t.Context(), nil, usageSummaryIn{
		From: "2024-06-01", To: "2024-06-02", Project: "p", Agent: "claude", Model: "claude-sonnet-4-5",
	})
	require.NoError(t, err)
	assert.True(t, rec.lastUsage.IncludeOneShot,
		"usage summary should include one-shot sessions")
	assert.Equal(t, "p", rec.lastUsage.Project)
	assert.Equal(t, "claude", rec.lastUsage.Agent)
	assert.Equal(t, "claude-sonnet-4-5", rec.lastUsage.Model)
}

// search_content excludes one-shot and automated sessions by default, matching
// the standalone/REST behavior. The opt-in behavior is covered separately.
func TestSearchContent_ExcludesOneShotByDefault(t *testing.T) {
	ts, d := newTestToolset(t)
	// One-shot (UserMessageCount=1) with the marker.
	dbtest.SeedSession(t, d, "one", "proj", func(s *db.Session) {
		s.MessageCount = 1
		s.UserMessageCount = 1
	})
	require.NoError(t, d.InsertMessages(t.Context(), []db.Message{
		dbtest.UserMsg("one", 0, "marker ZEBRA42"),
	}))
	// Multi-turn with the same marker; old ended_at keeps it inactive.
	dbtest.SeedSession(t, d, "multi", "proj", func(s *db.Session) {
		s.MessageCount = 3
		s.UserMessageCount = 2
		ended := "2024-06-15T10:00:00Z"
		s.EndedAt = &ended
	})
	require.NoError(t, d.InsertMessages(t.Context(), []db.Message{
		dbtest.UserMsg("multi", 0, "marker ZEBRA42"),
		dbtest.AsstMsg("multi", 1, "ok"),
	}))

	_, out, err := ts.searchContent(t.Context(), nil, searchContentIn{
		Pattern: new("ZEBRA42"), Mode: "substring",
	})
	require.NoError(t, err)
	require.Len(t, out.Matches, 1, "one-shot session should be excluded")
	assert.Equal(t, "multi", out.Matches[0].SessionID)
}

func TestSearchContent_SessionClassOptIns(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		includeOneShot, automated bool
		want                      []string
	}{
		{name: "defaults", want: []string{"human-multi"}},
		{name: "one-shot", includeOneShot: true, want: []string{"human-multi", "human-one"}},
		{name: "automated", automated: true, want: []string{"human-multi", "automated-multi", "automated-one"}},
		{name: "both", includeOneShot: true, automated: true, want: []string{"human-multi", "human-one", "automated-multi", "automated-one"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts, d := newTestToolset(t)
			for _, session := range []struct {
				id, content string
				users       int
				automated   bool
			}{
				{id: "human-multi", content: "shared class marker", users: 2},
				{id: "human-one", content: "shared class marker", users: 1},
				{id: "automated-multi", content: "shared class marker", users: 2, automated: true},
				{id: "automated-one", content: "shared class marker", users: 1, automated: true},
			} {
				dbtest.SeedSession(t, d, session.id, "proj", func(s *db.Session) {
					s.MessageCount = session.users + 1
					s.UserMessageCount = session.users
					s.IsAutomated = session.automated
					s.EndedAt = new("2024-06-15T10:00:00Z")
				})
				messages := []db.Message{dbtest.UserMsg(session.id, 0, session.content)}
				if session.users > 1 {
					messages = append(messages, dbtest.AsstMsg(session.id, 1, "reply"))
				}
				require.NoError(t, d.InsertMessages(t.Context(), messages))
			}

			_, out, err := ts.searchContent(t.Context(), nil, searchContentIn{
				Pattern: new("shared class marker"), Mode: "substring",
				IncludeOneShot: tc.includeOneShot, IncludeAutomated: tc.automated,
			})
			require.NoError(t, err)
			got := make([]string, 0, len(out.Matches))
			for _, match := range out.Matches {
				got = append(got, match.SessionID)
			}
			assert.ElementsMatch(t, tc.want, got)
		})
	}
}

// search_content must surface the conversation-unit citation fields
// (ordinal_range plus lineage) copied verbatim from db.ContentMatch: every
// match in a top-level assistant run carries the run's full ordinal_range
// and none of the subordinate/lineage fields set, matching the plumbing
// pinned at the db layer in TestSearchContentSubstringDerivedRunRange.
func TestSearchContent_OrdinalRangeSpansRun(t *testing.T) {
	ts, d := newTestToolset(t)
	dbtest.SeedSession(t, d, "run1", "proj", func(s *db.Session) {
		s.MessageCount = 4
		s.UserMessageCount = 2
		ended := "2024-06-15T10:00:00Z"
		s.EndedAt = &ended
	})
	require.NoError(t, d.InsertMessages(t.Context(), []db.Message{
		dbtest.UserMsg("run1", 0, "the question"),
		dbtest.AsstMsg("run1", 1, "RUNHIT step one"),
		dbtest.AsstMsg("run1", 2, "RUNHIT step two"),
		dbtest.UserMsg("run1", 3, "next question"),
	}))

	_, out, err := ts.searchContent(t.Context(), nil, searchContentIn{
		Pattern: new("RUNHIT"), Mode: "substring",
	})
	require.NoError(t, err)
	require.Len(t, out.Matches, 2)
	for _, m := range out.Matches {
		assert.Equal(t, [2]int{1, 2}, m.OrdinalRange,
			"match at ordinal %d should carry the run's full range", m.Ordinal)
		assert.False(t, m.Subordinate, "top-level run member")
		assert.False(t, m.Sidechain, "non-sidechain run member")
		assert.Empty(t, m.Relationship, "top-level relationship")
		assert.Empty(t, m.ParentSessionID, "top-level parent")
	}
}

// A sidechain run's matches must round-trip Subordinate and Sidechain as
// true, with ordinal_range spanning the sidechain run rather than the
// individual anchor ordinal.
func TestSearchContent_SidechainSubordinateRoundTrip(t *testing.T) {
	ts, d := newTestToolset(t)
	dbtest.SeedSession(t, d, "side1", "proj", func(s *db.Session) {
		s.MessageCount = 3
		s.UserMessageCount = 2
		ended := "2024-06-15T10:00:00Z"
		s.EndedAt = &ended
	})
	require.NoError(t, d.InsertMessages(t.Context(), []db.Message{
		dbtest.UserMsg("side1", 0, "the question"),
		{
			SessionID: "side1", Ordinal: 1, Role: "assistant",
			Content: "SIDEHIT step a", ContentLength: len("SIDEHIT step a"),
			IsSidechain: true,
		},
		{
			SessionID: "side1", Ordinal: 2, Role: "assistant",
			Content: "SIDEHIT step b", ContentLength: len("SIDEHIT step b"),
			IsSidechain: true,
		},
	}))

	_, out, err := ts.searchContent(t.Context(), nil, searchContentIn{
		Pattern: new("SIDEHIT"), Mode: "substring",
	})
	require.NoError(t, err)
	require.Len(t, out.Matches, 2)
	for _, m := range out.Matches {
		assert.Equal(t, [2]int{1, 2}, m.OrdinalRange, "sidechain run range")
		assert.True(t, m.Subordinate, "sidechain run is subordinate")
		assert.True(t, m.Sidechain, "anchor sidechain flag")
		assert.Empty(t, m.Relationship, "no session lineage on a same-session sidechain")
	}
}

// A single top-level message match (its own conversation unit) must report
// ordinal_range == [o, o], and the omitempty subordinate/lineage fields must
// be entirely absent from the marshaled JSON rather than present as false/"".
func TestSearchContent_SingleMessageOrdinalRangeAndOmittedFields(t *testing.T) {
	ts, d := newTestToolset(t)
	dbtest.SeedSession(t, d, "solo1", "proj", func(s *db.Session) {
		s.MessageCount = 2
		s.UserMessageCount = 2
		ended := "2024-06-15T10:00:00Z"
		s.EndedAt = &ended
	})
	require.NoError(t, d.InsertMessages(t.Context(), []db.Message{
		dbtest.UserMsg("solo1", 0, "SOLOHIT alone"),
		dbtest.UserMsg("solo1", 1, "an unrelated follow-up"),
	}))

	_, out, err := ts.searchContent(t.Context(), nil, searchContentIn{
		Pattern: new("SOLOHIT"), Mode: "substring",
	})
	require.NoError(t, err)
	require.Len(t, out.Matches, 1)
	m := out.Matches[0]
	assert.Equal(t, 0, m.Ordinal)
	assert.Equal(t, [2]int{0, 0}, m.OrdinalRange, "single-message unit is its own range")
	assert.False(t, m.Subordinate)
	assert.False(t, m.Sidechain)
	assert.Empty(t, m.Relationship)
	assert.Empty(t, m.ParentSessionID)

	data, err := json.Marshal(m)
	require.NoError(t, err)
	var raw map[string]any
	require.NoError(t, json.Unmarshal(data, &raw))
	assert.Contains(t, raw, "ordinal_range", "ordinal_range is always present")
	for _, key := range []string{
		"subordinate", "relationship", "parent_session_id", "is_sidechain",
	} {
		assert.NotContains(t, raw, key,
			"zero-valued omitempty field %q must be absent from the wire shape", key)
	}
}

func TestGetMessages_DescAndFromAnchor(t *testing.T) {
	ts, d := newTestToolset(t)
	dbtest.SeedSession(t, d, "s1", "proj", func(s *db.Session) {
		s.MessageCount = 5
		s.UserMessageCount = 3
	})
	require.NoError(t, d.InsertMessages(t.Context(), []db.Message{
		dbtest.UserMsg("s1", 0, "m0"),
		dbtest.AsstMsg("s1", 1, "m1"),
		dbtest.UserMsg("s1", 2, "m2"),
		dbtest.AsstMsg("s1", 3, "m3"),
		dbtest.UserMsg("s1", 4, "m4"),
	}))

	// desc with no anchor -> newest first.
	_, desc, err := ts.getMessages(t.Context(), nil, getMessagesIn{
		SessionID: "s1", Direction: "desc",
	})
	require.NoError(t, err)
	require.NotEmpty(t, desc.Messages)
	assert.Equal(t, 4, desc.Messages[0].Ordinal, "desc returns newest first")

	// asc anchored at ordinal 2 -> starts at 2, ascending.
	from := 2
	_, asc, err := ts.getMessages(t.Context(), nil, getMessagesIn{
		SessionID: "s1", Direction: "asc", From: &from,
	})
	require.NoError(t, err)
	require.NotEmpty(t, asc.Messages)
	assert.Equal(t, 2, asc.Messages[0].Ordinal, "asc honors the from anchor")
	for i := 1; i < len(asc.Messages); i++ {
		assert.Less(t, asc.Messages[i-1].Ordinal, asc.Messages[i].Ordinal)
	}
}

// Ordinal 0 is a valid anchor (search_sessions can return match_ordinal 0),
// so from:0 must be honored, not treated as "omitted". With desc it anchors
// at ordinal 0 -- returning only that message -- rather than falling back to
// newest-first.
func TestGetMessages_FromZeroAnchors(t *testing.T) {
	ts, d := newTestToolset(t)
	dbtest.SeedSession(t, d, "s1", "proj", func(s *db.Session) {
		s.MessageCount = 3
		s.UserMessageCount = 2
	})
	require.NoError(t, d.InsertMessages(t.Context(), []db.Message{
		dbtest.UserMsg("s1", 0, "m0"),
		dbtest.AsstMsg("s1", 1, "m1"),
		dbtest.UserMsg("s1", 2, "m2"),
	}))

	zero := 0
	_, out, err := ts.getMessages(t.Context(), nil, getMessagesIn{
		SessionID: "s1", Direction: "desc", From: &zero,
	})
	require.NoError(t, err)
	require.Len(t, out.Messages, 1)
	assert.Equal(t, 0, out.Messages[0].Ordinal,
		"from:0 anchors at ordinal 0, not newest-first")
}

// get_messages promises system messages are always excluded. Legacy
// sessions store system-injected messages as user-role rows without the
// is_system flag, identified only by a content prefix; those must be
// excluded too, not just is_system rows.
func TestGetMessages_ExcludesSystemPrefixedUserMessage(t *testing.T) {
	ts, d := newTestToolset(t)
	dbtest.SeedSession(t, d, "s1", "proj", func(s *db.Session) {
		s.MessageCount = 2
		s.UserMessageCount = 1
	})
	require.NoError(t, d.InsertMessages(t.Context(), []db.Message{
		dbtest.UserMsg("s1", 0, "real question"),
		// User role, is_system not set, but a system content prefix.
		{
			SessionID: "s1", Ordinal: 1, Role: "user",
			Content:       "<task-notification>done</task-notification>",
			ContentLength: 44,
		},
	}))

	_, out, err := ts.getMessages(t.Context(), nil, getMessagesIn{
		SessionID: "s1",
	})
	require.NoError(t, err)
	require.Len(t, out.Messages, 1)
	assert.Equal(t, "real question", out.Messages[0].Content)
	assert.Equal(t, 1, out.Filtered, "the system-prefixed user message is filtered")
}

// get_messages returns next_from when a full page may have more rows, so a
// client can page reliably even when filtering shortens a page. next_from
// is anchored on the last scanned ordinal, and the final partial page omits
// it.
func TestGetMessages_NextFromCursor(t *testing.T) {
	ts, d := newTestToolset(t)
	dbtest.SeedSession(t, d, "s1", "proj", func(s *db.Session) {
		s.MessageCount = 5
		s.UserMessageCount = 3
		ended := "2024-06-15T10:00:00Z"
		s.EndedAt = &ended
	})
	require.NoError(t, d.InsertMessages(t.Context(), []db.Message{
		dbtest.UserMsg("s1", 0, "m0"),
		dbtest.AsstMsg("s1", 1, "m1"),
		dbtest.UserMsg("s1", 2, "m2"),
		dbtest.AsstMsg("s1", 3, "m3"),
		dbtest.UserMsg("s1", 4, "m4"),
	}))

	// asc page 1: ordinals 0,1 -> next_from 2.
	_, p1, err := ts.getMessages(t.Context(), nil, getMessagesIn{
		SessionID: "s1", Direction: "asc", Limit: 2,
	})
	require.NoError(t, err)
	require.Len(t, p1.Messages, 2)
	assert.Equal(t, 0, p1.Messages[0].Ordinal)
	require.NotNil(t, p1.NextFrom)
	assert.Equal(t, 2, *p1.NextFrom)

	// asc page 2 from the cursor: ordinals 2,3 -> next_from 4.
	_, p2, err := ts.getMessages(t.Context(), nil, getMessagesIn{
		SessionID: "s1", Direction: "asc", Limit: 2, From: p1.NextFrom,
	})
	require.NoError(t, err)
	require.Len(t, p2.Messages, 2)
	assert.Equal(t, 2, p2.Messages[0].Ordinal)
	require.NotNil(t, p2.NextFrom)
	assert.Equal(t, 4, *p2.NextFrom)

	// asc final page: ordinal 4 only; partial page has no next cursor.
	_, p3, err := ts.getMessages(t.Context(), nil, getMessagesIn{
		SessionID: "s1", Direction: "asc", Limit: 2, From: p2.NextFrom,
	})
	require.NoError(t, err)
	require.Len(t, p3.Messages, 1)
	assert.Equal(t, 4, p3.Messages[0].Ordinal)
	assert.Nil(t, p3.NextFrom, "final partial page omits next_from")

	// desc page 1 from newest: ordinals 4,3 -> next_from 2 (anchor moves down).
	_, dpage, err := ts.getMessages(t.Context(), nil, getMessagesIn{
		SessionID: "s1", Direction: "desc", Limit: 2,
	})
	require.NoError(t, err)
	require.Len(t, dpage.Messages, 2)
	assert.Equal(t, 4, dpage.Messages[0].Ordinal)
	require.NotNil(t, dpage.NextFrom)
	assert.Equal(t, 2, *dpage.NextFrom)
}

// next_from must advance past the last SCANNED ordinal, not the last visible
// one, so a filtered message at the page boundary is not re-scanned on the
// next page. The raw page fills the limit but a system message is filtered,
// making the visible page shorter than the limit.
func TestGetMessages_NextFromUsesScannedNotVisible(t *testing.T) {
	ts, d := newTestToolset(t)
	dbtest.SeedSession(t, d, "s1", "proj", func(s *db.Session) {
		s.MessageCount = 3
		s.UserMessageCount = 2
		ended := "2024-06-15T10:00:00Z"
		s.EndedAt = &ended
	})
	require.NoError(t, d.InsertMessages(t.Context(), []db.Message{
		dbtest.UserMsg("s1", 0, "v0"),
		{
			SessionID: "s1", Ordinal: 1, Role: "system",
			Content: "sys", IsSystem: true, ContentLength: 3,
		},
		dbtest.UserMsg("s1", 2, "v2"),
	}))

	// asc, limit 2: raw page = ordinals 0,1; ordinal 1 (system) is filtered.
	_, out, err := ts.getMessages(t.Context(), nil, getMessagesIn{
		SessionID: "s1", Direction: "asc", Limit: 2,
	})
	require.NoError(t, err)
	require.Len(t, out.Messages, 1, "filtered system message shortens the page")
	assert.Equal(t, 0, out.Messages[0].Ordinal)
	assert.Equal(t, 1, out.Filtered)
	require.NotNil(t, out.NextFrom)
	assert.Equal(t, 2, *out.NextFrom,
		"next_from advances past scanned ordinal 1, not visible ordinal 0")
}

// The schemas promise that message_count counts every stored message across
// all roles (system included), and that a full get_messages pagination sweep
// reconciles against it: returned messages plus filtered add up to
// message_count for any roles filter. This pins that contract so a refactor
// of either code path cannot silently break it (issue #944).
func TestGetMessages_FilteredReconcilesWithMessageCount(t *testing.T) {
	ts, d := newTestToolset(t)
	// A realistic mix: user/assistant turns, an is_system-flagged row, a
	// tool dump, and a legacy system-prefixed user row (parsed before
	// is_system was backfilled, so the flag is unset). message_count is
	// the row total, mirroring the sync engine's write-time derivation.
	msgs := []db.Message{
		dbtest.UserMsg("s1", 0, "hello"),
		dbtest.AsstMsg("s1", 1, "hi"),
		{
			SessionID: "s1", Ordinal: 2, Role: "system",
			Content: "sys", IsSystem: true, ContentLength: 3,
		},
		{
			SessionID: "s1", Ordinal: 3, Role: "tool",
			Content: "tool output", ContentLength: 11,
		},
		dbtest.UserMsg("s1", 4,
			"This session is being continued from a previous conversation"),
		dbtest.AsstMsg("s1", 5, "more"),
		{
			SessionID: "s1", Ordinal: 6, Role: "tool",
			Content: "tool output 2", ContentLength: 13,
		},
		dbtest.UserMsg("s1", 7, "bye"),
	}
	dbtest.SeedSessionWithMessages(t, d, "s1", "proj", msgs,
		dbtest.WithMessageCounts(len(msgs), 3))

	_, ov, err := ts.sessionOverview(t.Context(), nil,
		sessionOverviewIn{SessionID: "s1"})
	require.NoError(t, err)
	require.Equal(t, len(msgs), ov.Session.MessageCount)

	tests := []struct {
		name  string
		roles []string
	}{
		{"default roles", nil},
		{"user assistant tool", []string{"user", "assistant", "tool"}},
		{"tool only", []string{"tool"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			returned, filtered := 0, 0
			var from *int
			for range len(msgs) + 1 { // bounded: a sweep never needs more pages
				_, out, err := ts.getMessages(t.Context(), nil,
					getMessagesIn{
						SessionID: "s1", Direction: "asc",
						Limit: 3, From: from, Roles: tt.roles,
					})
				require.NoError(t, err)
				returned += len(out.Messages)
				filtered += out.Filtered
				if out.NextFrom == nil {
					break
				}
				from = out.NextFrom
			}
			assert.Equal(t, ov.Session.MessageCount, returned+filtered,
				"returned + filtered must reconcile to message_count")
		})
	}
}

// search_sessions must exclude a session active now even when its search
// result carries no ended_at/started_at (empty SessionEndedAt), by falling
// back to created_at like search_content -- mirroring the canonical
// activity expression.
func TestSearchSessions_TimestamplessExcludedByCreatedAt(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	if !d.HasFTS(t.Context()) {
		t.Skip("FTS not available")
	}
	ts := &toolset{svc: service.NewDirectBackend(d, nil), now: time.Now}
	// No ended_at/started_at; created_at defaults to now, so it is active.
	dbtest.SeedSession(t, d, "fresh", "proj", func(s *db.Session) {
		s.MessageCount = 2
		s.UserMessageCount = 1
	})
	require.NoError(t, d.InsertMessages(t.Context(), []db.Message{
		dbtest.UserMsg("fresh", 0, "uniquesearchmarker here"),
	}))

	_, out, err := ts.searchSessions(t.Context(), nil, searchSessionsIn{
		Query: "uniquesearchmarker",
	})
	require.NoError(t, err)
	assert.Empty(t, out.Results)
	assert.Equal(t, 1, out.ExcludedActive)

	_, all, err := ts.searchSessions(t.Context(), nil, searchSessionsIn{
		Query: "uniquesearchmarker", IncludeActive: true,
	})
	require.NoError(t, err)
	assert.Len(t, all.Results, 1)
}

// TestServer_EndToEnd connects a real MCP client to the server over an
// in-memory transport and calls a tool, validating registration, schema
// inference, and the structured-output round-trip through the SDK.
func TestServer_EndToEnd(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	if !d.HasFTS(t.Context()) {
		t.Skip("FTS not available")
	}
	seedFTSSession(t, d, "s1", "proj", "unique end-to-end marker", "2024-01-01T10:00:00Z")

	srv := newServer(ServeOptions{
		Service: service.NewDirectBackend(d, nil),
		Now:     func() time.Time { return fixedNow },
	})

	ctx := t.Context()
	st, ct := newInMemoryPair(t, srv)

	res, err := ct.CallTool(ctx, callParams("search_sessions", map[string]any{
		"query": "marker",
	}))
	require.NoError(t, err)
	require.False(t, res.IsError, "tool returned error")

	var out searchSessionsOut
	raw, err := json.Marshal(res.StructuredContent)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &out))
	require.Len(t, out.Results, 1)
	assert.Equal(t, "s1", out.Results[0].SessionID)

	require.NoError(t, ct.Close())
	require.NoError(t, st.Wait())
}

func TestServer_SearchContentIncludeOneShot(t *testing.T) {
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/sessions" {
			assert.Equal(t, "one-shot", query.Get("ids"))
			_, _ = w.Write([]byte(`{"sessions":[{"id":"one-shot","agent":"pi","user_message_count":1}]}`))
			return
		}
		requests = append(requests, r.URL.RawQuery)
		assert.Equal(t, "/api/v1/search/content", r.URL.Path)
		assert.Equal(t, "substring", query.Get("mode"))
		assert.Equal(t, "pi", query.Get("agent"))
		if query.Get("include_one_shot") == "true" {
			_, _ = w.Write([]byte(`{"matches":[{"session_id":"one-shot","agent":"pi","location":"message","role":"user","ordinal":0,"timestamp":"2024-06-15T10:00:00Z","snippet":"wire one-shot marker","ordinal_range":[0,0]}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"matches":[]}`))
	}))
	defer server.Close()

	srv := newServer(ServeOptions{
		Service: servicehttp.NewHTTPBackend(server.URL, "", false, ""),
		Now:     func() time.Time { return fixedNow },
	})
	st, ct := newInMemoryPair(t, srv)
	defer func() {
		require.NoError(t, ct.Close())
		require.NoError(t, st.Wait())
	}()

	ctx := t.Context()
	withOneShot, err := ct.CallTool(ctx, callParams(ToolSearchContent, map[string]any{
		"pattern": "wire one-shot marker", "mode": "substring", "agent": "pi",
		"include_active": true, "include_one_shot": true,
	}))
	require.NoError(t, err)
	require.False(t, withOneShot.IsError)
	var included searchContentOut
	raw, err := json.Marshal(withOneShot.StructuredContent)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &included))
	require.Len(t, included.Matches, 1)
	assert.Equal(t, "one-shot", included.Matches[0].SessionID)
	assert.Contains(t, included.Matches[0].Snippet, "wire one-shot marker")

	callerRequests := []string{requests[0]}

	for _, args := range []map[string]any{
		{"pattern": "wire one-shot marker", "mode": "substring", "agent": "pi", "include_active": true},
		{"pattern": "wire one-shot marker", "mode": "substring", "agent": "pi", "include_active": true, "include_one_shot": false},
	} {
		before := len(requests)
		result, err := ct.CallTool(ctx, callParams(ToolSearchContent, args))
		require.NoError(t, err)
		require.False(t, result.IsError)
		var excluded searchContentOut
		raw, err := json.Marshal(result.StructuredContent)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(raw, &excluded))
		assert.Empty(t, excluded.Matches)
		callerRequests = append(callerRequests, requests[before])
	}

	tools, err := ct.ListTools(ctx, nil)
	require.NoError(t, err)
	var searchTool *mcp.Tool
	for _, tool := range tools.Tools {
		if tool.Name == ToolSearchContent {
			searchTool = tool
			break
		}
	}
	require.NotNil(t, searchTool)
	var schema map[string]any
	raw, err = json.Marshal(searchTool.InputSchema)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &schema))
	properties, ok := schema["properties"].(map[string]any)
	require.True(t, ok)
	for _, name := range []string{"include_one_shot", "include_automated"} {
		property, ok := properties[name].(map[string]any)
		require.True(t, ok, name)
		assert.Equal(t, "boolean", property["type"])
	}
	// pattern and concepts are each optional, so the schema may list no
	// required fields at all.
	required, _ := schema["required"].([]any)
	assert.NotContains(t, required, "include_one_shot")
	assert.NotContains(t, required, "include_automated")
	for name, wantType := range map[string]string{"cursor": "integer", "activity_cutoff": "string"} {
		property, ok := properties[name].(map[string]any)
		require.True(t, ok, name)
		assert.Equal(t, wantType, property["type"])
		assert.NotContains(t, required, name)
	}
	raw, err = json.Marshal(searchTool.OutputSchema)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &schema))
	properties, ok = schema["properties"].(map[string]any)
	require.True(t, ok)
	for name, wantType := range map[string]any{"next_cursor": []any{"null", "integer"}, "activity_cutoff": "string"} {
		property, ok := properties[name].(map[string]any)
		require.True(t, ok, name)
		assert.Equal(t, wantType, property["type"])
	}
	assert.Contains(t, searchTool.Description, "One-shot and automated sessions are excluded by default")
	assert.Contains(t, searchTool.Description, "include_one_shot")
	assert.Contains(t, searchTool.Description, "include_automated")
	assert.Len(t, callerRequests, 3)
	assert.Contains(t, callerRequests[0], "mode=substring")
	assert.Contains(t, callerRequests[0], "agent=pi")
	assert.Contains(t, callerRequests[0], "include_one_shot=true")
	for _, request := range callerRequests {
		assert.NotContains(t, request, "include_automated=")
	}
}

// fakeContentSearchService captures the first ContentSearchRequest a tool builds
// and returns a canned result or error, so semantic-mode passthrough and
// context-mapping can be asserted without a full backend. Unused methods
// fall through to the embedded nil interface.
type fakeContentSearchService struct {
	service.SessionService
	lastReq service.ContentSearchRequest
	result  *service.ContentSearchResult
	err     error
}

func (f *fakeContentSearchService) Get(_ context.Context, id string) (*service.SessionDetail, error) {
	if id == "child" || id == "older" || id == "current" {
		return &service.SessionDetail{ID: id}, nil
	}
	return nil, fmt.Errorf("unexpected session lookup: %s", id)
}

func (f *fakeContentSearchService) SearchContent(
	_ context.Context, req service.ContentSearchRequest,
) (*service.ContentSearchResult, error) {
	if f.lastReq.Pattern == "" && len(f.lastReq.Concepts) == 0 {
		f.lastReq = req
	}
	if f.err != nil {
		return nil, f.err
	}
	return f.result, nil
}

// search_content must pass Mode through to the service untouched, and map
// service.ErrSemanticUnavailable to a tool error carrying the remediation
// sentence from db.ErrSemanticUnavailable ("...run 'agentsview embeddings
// build'"), not a generic failure.
func TestSearchContent_SemanticUnavailableMapsToRemediationError(t *testing.T) {
	fake := &fakeContentSearchService{err: service.ErrSemanticUnavailable}
	ts := &toolset{svc: fake, now: func() time.Time { return fixedNow }}

	_, _, err := ts.searchContent(t.Context(), nil, searchContentIn{
		Pattern: new("how do I configure retries"), Mode: "semantic",
	})
	require.Error(t, err)
	require.ErrorIs(t, err, service.ErrSemanticUnavailable)
	assert.Contains(t, err.Error(), "embeddings build")
	assert.Equal(t, "semantic", fake.lastReq.Mode)
}

func TestSearchContent_ScopeRejectedForFTS(t *testing.T) {
	fake := &fakeContentSearchService{result: &service.ContentSearchResult{}}
	ts := &toolset{svc: fake, now: func() time.Time { return fixedNow }}

	_, _, err := ts.searchContent(t.Context(), nil, searchContentIn{
		Pattern: new("needle"), Mode: "fts", Scope: "top", IncludeActive: true,
	})
	require.EqualError(t, err, searchdb.ContentSearchScopeUnsupportedMsg)
	assert.Empty(t, fake.lastReq.Pattern,
		"a rejected request must not reach the service")
}

// Scoped modes forward the requested scope; the store validates its value.
func TestSearchContent_ScopeForwardedForScopedModes(t *testing.T) {
	for _, mode := range []string{"semantic", "hybrid", "terms", "", "substring", "regex"} {
		t.Run(mode, func(t *testing.T) {
			fake := &fakeContentSearchService{result: &service.ContentSearchResult{}}
			ts := &toolset{svc: fake, now: func() time.Time { return fixedNow }}

			_, out, err := ts.searchContent(t.Context(), nil, searchContentIn{
				Pattern: new("retries"), Mode: mode, Scope: "subordinate", IncludeActive: true,
			})
			require.NoError(t, err)
			assert.Equal(t, mode, fake.lastReq.Mode)
			assert.Equal(t, "subordinate", fake.lastReq.Scope,
				"scope must reach the service untouched")
			assert.Equal(t, "subordinate", out.EffectiveScope)
		})
	}

	fake := &fakeContentSearchService{result: &service.ContentSearchResult{}}
	ts := &toolset{svc: fake, now: func() time.Time { return fixedNow }}
	_, out, err := ts.searchContent(t.Context(), nil, searchContentIn{
		Pattern: new("retries"), Mode: "terms", IncludeActive: true,
	})
	require.NoError(t, err)
	assert.Equal(t, "all", out.EffectiveScope)

	fake.lastReq = service.ContentSearchRequest{}
	_, out, err = ts.searchContent(t.Context(), nil, searchContentIn{
		Pattern: new("retries"), IncludeActive: true,
	})
	require.NoError(t, err)
	assert.Equal(t, "substring", out.EffectiveMode)
	assert.Equal(t, "all", out.EffectiveScope)
	assert.Equal(t, "all", fake.lastReq.Scope)
	assert.False(t, out.Exclusions.Children)
	for _, tc := range []struct {
		mode, scope, sessionID, effectiveScope string
		children                               bool
	}{
		{mode: "regex", effectiveScope: "all"},
		{mode: "substring", scope: "top", effectiveScope: "top", children: true},
		{mode: "fts", children: true},
		{mode: "fts", sessionID: "child"},
	} {
		fake.lastReq = service.ContentSearchRequest{}
		_, out, err := ts.searchContent(t.Context(), nil, searchContentIn{
			Pattern: new("retries"), Mode: tc.mode, Scope: tc.scope, SessionID: tc.sessionID, IncludeActive: true,
		})
		require.NoError(t, err)
		assert.Equal(t, tc.effectiveScope, fake.lastReq.Scope)
		assert.Equal(t, tc.effectiveScope, out.EffectiveScope)
		assert.Equal(t, tc.children, out.Exclusions.Children)
	}
}

func TestSearchContent_RecallContractMapping(t *testing.T) {
	fake := &fakeContentSearchService{result: &service.ContentSearchResult{
		Matches: []db.ContentMatch{{
			SessionID: "older", Project: "agentsview", Agent: "codex",
			Location: "message", Role: "user", Ordinal: 4,
			OrdinalRange: [2]int{4, 6}, Timestamp: "2026-09-01T10:00:00Z",
			Snippet: "alpha then beta",
		}},
		NextCursor: 50,
	}}
	ts := &toolset{svc: fake, now: func() time.Time { return fixedNow }}

	_, out, err := ts.searchContent(t.Context(), nil, searchContentIn{
		Pattern: new("alpha beta"), Mode: "terms", Scope: "subordinate",
		Project: "agentsview", Agent: "codex", SessionID: "older",
		GitBranch: "feature/memory", CurrentSessionID: "current",
		DateFrom: "2026-08-01", DateTo: "2026-09-20", Limit: 50,
	})
	require.NoError(t, err)
	assert.Equal(t, "terms", fake.lastReq.Mode)
	assert.Equal(t, "subordinate", fake.lastReq.Scope)
	assert.Equal(t, "older", fake.lastReq.SessionID)
	assert.Equal(t, "feature/memory", fake.lastReq.GitBranchExact)
	assert.Equal(t, []string{"current"}, fake.lastReq.ExcludeSessionIDs)
	assert.Equal(t, 50, fake.lastReq.Limit)
	assert.Equal(t, "terms", out.EffectiveMode)
	assert.Equal(t, "subordinate", out.EffectiveScope)
	assert.Equal(t, "current", out.Exclusions.CurrentSessionID)
	assert.False(t, out.Exclusions.RecentActive)
	assert.True(t, out.Exclusions.OneShot)
	assert.True(t, out.Exclusions.Automated)
	require.NotNil(t, out.NextCursor)
	assert.Equal(t, 50, *out.NextCursor)
	require.Len(t, out.Matches, 1)
}

func TestSearchContent_ConceptsMapping(t *testing.T) {
	evidence := []db.ConceptEvidence{
		{Concept: "auth model", Ordinal: 4, OrdinalRange: [2]int{3, 5}, Score: 0.7},
		{Concept: "retry policy", Ordinal: 12, OrdinalRange: [2]int{11, 13}, Score: 0.9},
	}
	for _, mode := range []string{"substring", "hybrid", "invalid"} {
		t.Run(mode, func(t *testing.T) {
			fake := &fakeContentSearchService{result: &service.ContentSearchResult{
				Matches: []db.ContentMatch{{
					SessionID: "both", Location: "message", Ordinal: 4,
					OrdinalRange: [2]int{3, 5}, Score: new(0.8), ConceptEvidence: evidence,
				}},
				CandidateTruncated: true,
			}}
			ts := &toolset{svc: fake, now: func() time.Time { return fixedNow }}
			_, out, err := ts.searchContent(t.Context(), nil, searchContentIn{
				Concepts: []string{"auth model", "retry policy"}, Mode: mode, Scope: "top", IncludeActive: true,
			})
			require.NoError(t, err)
			assert.Equal(t, []string{"auth model", "retry policy"}, fake.lastReq.Concepts)
			assert.Equal(t, "semantic", fake.lastReq.Mode)
			assert.Equal(t, "top", fake.lastReq.Scope)
			assert.Equal(t, "semantic", out.EffectiveMode)
			assert.Equal(t, "top", out.EffectiveScope)
			assert.True(t, out.CandidateTruncated)
			require.Len(t, out.Matches, 1)
			assert.Equal(t, evidence, out.Matches[0].ConceptEvidence)
		})
	}
}

type listingMessageSpy struct {
	service.SessionService
	filters []service.MessageFilter
	err     error
}

type listingHTTPService struct {
	service.SessionService
	search service.SessionService
}

func (s *listingHTTPService) SearchContent(ctx context.Context, req service.ContentSearchRequest) (*service.ContentSearchResult, error) {
	return s.search.SearchContent(ctx, req)
}

func (s *listingHTTPService) Messages(ctx context.Context, id string, filter service.MessageFilter) (*service.MessageList, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &service.MessageList{Messages: []db.Message{{SessionID: id, Ordinal: *filter.From, Content: "hello"}}}, nil
}

func TestSearchContentListingUsesHTTPDeadline(t *testing.T) {
	ts, d := newTestToolset(t)
	dbtest.SeedSessionWithMessages(t, d, "session-a", "project-a", []db.Message{dbtest.UserMsg("session-a", 0, "hello")}, dbtest.WithMessageCounts(1, 1))
	for _, tc := range []struct {
		name     string
		deadline bool
	}{
		{"SQLite deadline", true},
		{"replica without deadline", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if tc.deadline {
					w.Header().Set(searchdb.ContentScanDeadlineHeader, time.Now().Add(-time.Second).UTC().Format(time.RFC3339Nano))
				}
				_, _ = w.Write([]byte(`{"matches":[{"session_id":"session-a","ordinal":0}]}`))
			}))
			t.Cleanup(daemon.Close)
			svc := &listingHTTPService{SessionService: ts.svc, search: servicehttp.NewHTTPBackend(daemon.URL, "", false, "")}
			tool := &toolset{svc: svc, now: ts.now}
			_, out, err := tool.searchContent(t.Context(), nil, searchContentIn{SessionID: "session-a"})
			if tc.deadline {
				require.ErrorIs(t, err, context.DeadlineExceeded)
				assert.ErrorContains(t, err, "retry with date_from, project, or session_id")
			} else {
				require.NoError(t, err)
				require.Len(t, out.Matches, 1)
				assert.Equal(t, "hello", out.Matches[0].Snippet)
			}
		})
	}
}

func (s *listingMessageSpy) Messages(ctx context.Context, id string, f service.MessageFilter) (*service.MessageList, error) {
	s.filters = append(s.filters, f)
	if s.err != nil {
		return nil, s.err
	}
	return s.SessionService.Messages(ctx, id, f)
}

func TestSearchContentListingMessageError(t *testing.T) {
	ts, d := newTestToolset(t)
	dbtest.SeedSessionWithMessages(t, d, "session-a", "project-a", []db.Message{dbtest.UserMsg("session-a", 0, "hello")}, dbtest.WithMessageCounts(1, 1))
	otherErr := errors.New("message read failed")
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"deadline", context.DeadlineExceeded},
		{"other", otherErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spy := &listingMessageSpy{SessionService: ts.svc, err: tc.err}
			tool := &toolset{svc: spy, now: ts.now}
			_, _, err := tool.searchContent(t.Context(), nil, searchContentIn{SessionID: "session-a"})
			require.ErrorIs(t, err, tc.err)
			require.NotEmpty(t, spy.filters)
			if tc.name == "deadline" {
				assert.ErrorContains(t, err, "retry with date_from, project, or session_id")
			} else {
				assert.Equal(t, otherErr, err)
			}
		})
	}
}

func TestSearchContent_ListSessionMessages(t *testing.T) {
	ts, d := newTestToolset(t)
	spy := &listingMessageSpy{SessionService: ts.svc}
	ts.svc = spy
	dbtest.SeedSession(t, d, "child", "project-a", func(s *db.Session) {
		s.MessageCount = 4
		s.UserMessageCount = 1
		s.EndedAt = new("2024-06-15T11:59:00Z")
		s.ParentSessionID = new("parent")
		s.RelationshipType = "subagent"
	})
	key := "AKIA" + "7QHWN2DKR4FYPLJM"
	require.NoError(t, d.InsertMessages(t.Context(), []db.Message{
		dbtest.UserMsg("child", 0, "first "+key+" "+strings.Repeat("x", 100)),
		{SessionID: "child", Ordinal: 1, Role: "assistant", Content: "inspect the failure", ContentLength: len("inspect the failure")},
		{
			SessionID: "child", Ordinal: 2, Role: "tool", Content: "echo hello", ContentLength: len("echo hello"), DialogueText: new(""), HasToolUse: true,
			ToolCalls: []db.ToolCall{{ToolName: "Bash", Category: "Bash", InputJSON: `{"command":"echo hello"}`, ResultContent: "hello"}},
		},
		{SessionID: "child", Ordinal: 3, Role: "assistant", ThinkingText: "check the log", ContentLength: len("check the log"), HasThinking: true},
	}))
	_, first, err := ts.searchContent(t.Context(), nil, searchContentIn{SessionID: "child", Mode: "typo", Project: "project-a", Limit: 2})
	require.NoError(t, err)
	require.Len(t, first.Matches, 2)
	assert.Equal(t, 0, first.Matches[0].Ordinal)
	assert.NotContains(t, first.Matches[0].Snippet, key)
	assert.True(t, strings.HasSuffix(first.Matches[0].Snippet, "..."))
	assert.Equal(t, 1, first.Matches[1].Ordinal)
	assert.Equal(t, "inspect the failure", first.Matches[1].Snippet)
	assert.True(t, first.Matches[0].Subordinate)
	assert.Equal(t, "regex", first.EffectiveMode)
	require.NotEmpty(t, spy.filters)
	require.NotEmpty(t, first.Matches[0].TranscriptRevision)
	assert.Equal(t, first.Matches[0].TranscriptRevision, spy.filters[0].ExpectedRevision)
	require.NotNil(t, first.NextCursor)
	_, last, err := ts.searchContent(t.Context(), nil, searchContentIn{SessionID: "child", Limit: 2, Cursor: *first.NextCursor})
	require.NoError(t, err)
	require.Len(t, last.Matches, 2)
	assert.Equal(t, 2, last.Matches[0].Ordinal)
	assert.Equal(t, "echo hello", last.Matches[0].Snippet)
	assert.Equal(t, 3, last.Matches[1].Ordinal)
	assert.Equal(t, "check the log", last.Matches[1].Snippet)
	assert.Nil(t, last.NextCursor)
	_, empty, err := ts.searchContent(t.Context(), nil, searchContentIn{SessionID: "child", Project: "other"})
	require.NoError(t, err)
	assert.Empty(t, empty.Matches)

	dbtest.SeedSessionWithMessages(t, d, "one-shot", "project-a", []db.Message{
		dbtest.UserMsg("one-shot", 0, "only"),
		{SessionID: "one-shot", Ordinal: 1, Role: "assistant", Content: "side", ContentLength: 4, IsSidechain: true},
		dbtest.AsstMsg("one-shot", 2, "reply"),
	}, dbtest.WithMessageCounts(3, 1), func(s *db.Session) { s.IsAutomated = true })
	_, oneShot, err := ts.searchContent(t.Context(), nil, searchContentIn{SessionID: "one-shot", Scope: "top"})
	require.NoError(t, err)
	require.Len(t, oneShot.Matches, 2)
	assert.Equal(t, "only", oneShot.Matches[0].Snippet)
	assert.Equal(t, "reply", oneShot.Matches[1].Snippet)
}

func TestSearchContent_ListSessionToolFilters(t *testing.T) {
	ts, d := newTestToolset(t)
	dbtest.SeedSession(t, d, "tools", "project-a", func(s *db.Session) {
		s.MessageCount = 3
		s.UserMessageCount = 1
		s.EndedAt = new("2024-06-15T11:59:00Z")
	})
	require.NoError(t, d.InsertMessages(t.Context(), []db.Message{
		dbtest.UserMsg("tools", 0, "build it"),
		{
			SessionID: "tools", Ordinal: 1, Role: "assistant", Content: "running", ContentLength: len("running"), HasToolUse: true,
			ToolCalls: []db.ToolCall{
				{
					ToolName: "Bash", Category: "Bash", ToolUseID: "bash", InputJSON: `{"command":"make"}`,
					ResultEvents: []db.ToolResultEvent{{ToolUseID: "bash", Source: "stdout", Status: "errored", Content: "make: no rule"}},
				},
				{ToolName: "Read", Category: "Read", ToolUseID: "read", InputJSON: `{"file_path":"go.mod"}`, ResultContent: "module demo"},
			},
		},
		dbtest.AsstMsg("tools", 2, "the build failed"),
	}))

	_, failed, err := ts.searchContent(t.Context(), nil, searchContentIn{SessionID: "tools", Failed: true})
	require.NoError(t, err)
	require.Len(t, failed.Matches, 1)
	assert.Equal(t, "tool_result", failed.Matches[0].Location)
	assert.Equal(t, 1, failed.Matches[0].Ordinal)
	assert.Equal(t, "make: no rule", failed.Matches[0].Snippet)

	_, read, err := ts.searchContent(t.Context(), nil, searchContentIn{SessionID: "tools", Tool: "Read"})
	require.NoError(t, err)
	got := make([]string, 0, len(read.Matches))
	for _, m := range read.Matches {
		got = append(got, m.Location+": "+m.Snippet)
	}
	assert.ElementsMatch(t, []string{
		`tool_input: {"file_path":"go.mod"}`,
		"tool_result: module demo",
	}, got)
}

func TestSearchContent_RejectedBeforeService(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   searchContentIn
		want string
	}{
		{"neither", searchContentIn{}, "pattern or concepts required"},
		{"both", searchContentIn{Pattern: new("x"), Concepts: []string{"a", "b"}}, "query/pattern and concepts are mutually exclusive"},
		{"query and concepts", searchContentIn{Query: new("x"), Concepts: []string{"a", "b"}}, "query/pattern and concepts are mutually exclusive"},
		{"pattern and query differ", searchContentIn{Pattern: new("login"), Query: new("timeout")}, "differ: pass only one"},
		{"empty pattern, query set", searchContentIn{Pattern: new(""), Query: new("login timeout")}, "differ: pass only one"},
		{"pattern set, empty query", searchContentIn{Pattern: new("login timeout"), Query: new("")}, "differ: pass only one"},
		{"cursor", searchContentIn{Concepts: []string{"a", "b"}, Cursor: 10}, "cursor is not supported"},
		{"negative cursor", searchContentIn{Pattern: new("x"), Cursor: -1}, "cursor must not be negative"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeContentSearchService{result: &service.ContentSearchResult{}}
			ts := &toolset{svc: fake, now: func() time.Time { return fixedNow }}
			tc.in.IncludeActive = true
			_, _, err := ts.searchContent(t.Context(), nil, tc.in)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			assert.Empty(t, fake.lastReq.Concepts, "a rejected request must not reach the service")
			assert.Empty(t, fake.lastReq.Pattern, "a rejected request must not reach the service")
		})
	}
}

func TestSearchContent_BlankQueryWithConceptsSearchesConcepts(t *testing.T) {
	fake := &fakeContentSearchService{result: &service.ContentSearchResult{}}
	ts := &toolset{svc: fake, now: func() time.Time { return fixedNow }}
	_, _, err := ts.searchContent(t.Context(), nil, searchContentIn{
		Query: new("  "), Concepts: []string{"a", "b"}, IncludeActive: true,
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"a", "b"}, fake.lastReq.Concepts)
}

func TestSearchContent_OutOfRangeLimitUsesDefault(t *testing.T) {
	for _, limit := range []int{-1, 51} {
		t.Run(fmt.Sprintf("limit=%d", limit), func(t *testing.T) {
			fake := &fakeContentSearchService{result: &service.ContentSearchResult{}}
			ts := &toolset{svc: fake, now: func() time.Time { return fixedNow }}
			_, _, err := ts.searchContent(t.Context(), nil, searchContentIn{
				Pattern: new("needle"), Limit: limit, IncludeActive: true,
			})
			require.NoError(t, err)
			assert.Equal(t, 10, fake.lastReq.Limit)
		})
	}
}

func TestSearchContent_RejectsInvalidDates(t *testing.T) {
	for _, in := range []searchContentIn{
		{Pattern: new("needle"), DateFrom: "09/01/2026"},
		{Pattern: new("needle"), DateFrom: "2026-09-20", DateTo: "2026-09-01"},
	} {
		fake := &fakeContentSearchService{result: &service.ContentSearchResult{}}
		ts := &toolset{svc: fake, now: func() time.Time { return fixedNow }}
		_, _, err := ts.searchContent(t.Context(), nil, in)
		require.Error(t, err)
		assert.Empty(t, fake.lastReq.Pattern)
	}
}

// search_content's Context parameter must reach the service, and each
// match's ContextBefore/ContextAfter (full service-level db.Message) must
// map to the MCP layer's truncated contextMessage shape, along with Score.
func TestSearchContent_ContextThreading(t *testing.T) {
	score := 0.83
	long := strings.Repeat("y", 600)
	fake := &fakeContentSearchService{
		result: &service.ContentSearchResult{
			Matches: []db.ContentMatch{{
				SessionID: "s1", Agent: "claude", Location: "message",
				Role: "user", Ordinal: 10, Timestamp: "2024-06-15T09:00:00Z",
				Snippet: "hit", Score: &score,
				ContextBefore: []db.Message{
					{Ordinal: 8, Role: "user", Content: "before msg"},
					{Ordinal: 9, Role: "assistant", Content: long},
				},
				ContextAfter: []db.Message{
					{Ordinal: 11, Role: "assistant", Content: "after msg"},
				},
			}},
		},
	}
	ts := &toolset{svc: fake, now: func() time.Time { return fixedNow }}

	_, out, err := ts.searchContent(t.Context(), nil, searchContentIn{
		Pattern: new("hit"), Context: 5, IncludeActive: true,
	})
	require.NoError(t, err)
	assert.Equal(t, 5, fake.lastReq.Context, "context param must reach the service")
	require.Len(t, out.Matches, 1)
	m := out.Matches[0]
	require.NotNil(t, m.Score)
	assert.InDelta(t, score, *m.Score, 0.0001)
	require.Len(t, m.ContextBefore, 2)
	assert.Equal(t, 8, m.ContextBefore[0].Ordinal)
	assert.Equal(t, "user", m.ContextBefore[0].Role)
	assert.Equal(t, "before msg", m.ContextBefore[0].Content)
	assert.Len(t, m.ContextBefore[1].Content, 500, "context content is truncated to 500 chars")
	require.Len(t, m.ContextAfter, 1)
	assert.Equal(t, 11, m.ContextAfter[0].Ordinal)
	assert.Equal(t, "after msg", m.ContextAfter[0].Content)
}

// get_messages's around/before/after form a symmetric window that is
// mutually exclusive with the linear from/direction form, and before/after
// require around. Errors come straight from the service (directBackend
// validates), so the tool error text must match its sentinels verbatim.
func TestGetMessages_AroundValidation(t *testing.T) {
	ts, d := newTestToolset(t)
	dbtest.SeedSession(t, d, "s1", "proj", func(s *db.Session) {
		s.MessageCount = 3
		s.UserMessageCount = 2
	})
	require.NoError(t, d.InsertMessages(t.Context(), []db.Message{
		dbtest.UserMsg("s1", 0, "m0"),
		dbtest.AsstMsg("s1", 1, "m1"),
		dbtest.UserMsg("s1", 2, "m2"),
	}))

	anchor, from, before := 1, 0, 2
	tests := []struct {
		name    string
		in      getMessagesIn
		wantErr string
	}{
		{
			name:    "around with direction rejected",
			in:      getMessagesIn{SessionID: "s1", Around: &anchor, Direction: "desc"},
			wantErr: "around is mutually exclusive with from/direction/compact_boundary",
		},
		{
			name:    "around with from rejected",
			in:      getMessagesIn{SessionID: "s1", Around: &anchor, From: &from},
			wantErr: "around is mutually exclusive with from/direction/compact_boundary",
		},
		{
			name:    "before without around rejected",
			in:      getMessagesIn{SessionID: "s1", Before: &before},
			wantErr: "before/after require around",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := ts.getMessages(t.Context(), nil, tt.in)
			require.Error(t, err)
			assert.Equal(t, tt.wantErr, err.Error())
		})
	}
}

// The around path anchors next_from on the last returned ordinal, not a
// scan-direction offset like the linear path (there is no scan direction in
// a symmetric window).
func TestGetMessages_AroundNextFromIsLastPlusOne(t *testing.T) {
	ts, d := newTestToolset(t)
	dbtest.SeedSession(t, d, "s1", "proj", func(s *db.Session) {
		s.MessageCount = 5
		s.UserMessageCount = 3
	})
	require.NoError(t, d.InsertMessages(t.Context(), []db.Message{
		dbtest.UserMsg("s1", 0, "m0"),
		dbtest.AsstMsg("s1", 1, "m1"),
		dbtest.UserMsg("s1", 2, "m2"),
		dbtest.AsstMsg("s1", 3, "m3"),
		dbtest.UserMsg("s1", 4, "m4"),
	}))

	anchor, before, after := 2, 1, 1
	_, out, err := ts.getMessages(t.Context(), nil, getMessagesIn{
		SessionID: "s1", Around: &anchor, Before: &before, After: &after,
	})
	require.NoError(t, err)
	require.Len(t, out.Messages, 3)
	last := out.Messages[len(out.Messages)-1].Ordinal
	require.NotNil(t, out.NextFrom)
	assert.Equal(t, last+1, *out.NextFrom)
	assert.Equal(t, 4, *out.NextFrom)
}

// An empty Roles on the around path must be translated to the MCP default
// (user, assistant) before reaching the service: an empty
// service.MessageFilter.Roles means "all roles" there, which would leak
// tool-role dumps that the linear path's own default excludes. The
// translated roles reach the DB-level before/after query directly (unlike
// the linear path's post-fetch filter), so the non-anchor tool rows here
// are dropped before the MCP layer ever sees them -- Filtered stays 0; the
// anchor-bypass case is covered separately below.
func TestGetMessages_AroundDefaultRolesExcludesTool(t *testing.T) {
	ts, d := newTestToolset(t)
	dbtest.SeedSession(t, d, "s1", "proj", func(s *db.Session) {
		s.MessageCount = 5
		s.UserMessageCount = 2
	})
	require.NoError(t, d.InsertMessages(t.Context(), []db.Message{
		dbtest.UserMsg("s1", 0, "m0"),
		{SessionID: "s1", Ordinal: 1, Role: "tool", Content: "tool dump", ContentLength: 9},
		dbtest.AsstMsg("s1", 2, "m2"),
		{SessionID: "s1", Ordinal: 3, Role: "tool", Content: "tool dump 2", ContentLength: 11},
		dbtest.UserMsg("s1", 4, "m4"),
	}))

	anchor := 2
	_, out, err := ts.getMessages(t.Context(), nil, getMessagesIn{
		SessionID: "s1", Around: &anchor,
	})
	require.NoError(t, err)
	require.Len(t, out.Messages, 3, "ordinals 0, 2, 4 survive; the two tool rows never reach this page")
	for _, m := range out.Messages {
		assert.NotEqual(t, "tool", m.Role)
	}
	assert.Equal(t, 0, out.Filtered)
}

// The around path always includes the anchor row server-side regardless of
// its role or system status. The MCP layer must post-filter it like any
// other message, suppressing a system anchor and counting it in Filtered
// rather than hardcoding Filtered to 0.
func TestGetMessages_AroundSuppressesSystemAnchor(t *testing.T) {
	ts, d := newTestToolset(t)
	dbtest.SeedSession(t, d, "s1", "proj", func(s *db.Session) {
		s.MessageCount = 3
		s.UserMessageCount = 2
	})
	require.NoError(t, d.InsertMessages(t.Context(), []db.Message{
		dbtest.UserMsg("s1", 0, "m0"),
		{
			SessionID: "s1", Ordinal: 1, Role: "system",
			Content: "sys", IsSystem: true, ContentLength: 3,
		},
		dbtest.AsstMsg("s1", 2, "m2"),
	}))

	anchor, before, after := 1, 1, 1
	_, out, err := ts.getMessages(t.Context(), nil, getMessagesIn{
		SessionID: "s1", Around: &anchor, Before: &before, After: &after,
	})
	require.NoError(t, err)
	require.Len(t, out.Messages, 2)
	for _, m := range out.Messages {
		assert.NotEqual(t, 1, m.Ordinal, "the system anchor must be suppressed")
	}
	assert.Equal(t, 1, out.Filtered, "the suppressed anchor is counted in Filtered")
}

// The anchor query has no role predicate, so a tool-role anchor is returned
// by the service even under the MCP default roles (user, assistant). The
// MCP layer's post-filter must suppress it too and count it in Filtered,
// exactly like the system-anchor case above.
func TestGetMessages_AroundSuppressesToolRoleAnchor(t *testing.T) {
	ts, d := newTestToolset(t)
	dbtest.SeedSession(t, d, "s1", "proj", func(s *db.Session) {
		s.MessageCount = 3
		s.UserMessageCount = 2
	})
	require.NoError(t, d.InsertMessages(t.Context(), []db.Message{
		dbtest.UserMsg("s1", 0, "m0"),
		{SessionID: "s1", Ordinal: 1, Role: "tool", Content: "tool dump", ContentLength: 9},
		dbtest.AsstMsg("s1", 2, "m2"),
	}))

	anchor, before, after := 1, 1, 1
	_, out, err := ts.getMessages(t.Context(), nil, getMessagesIn{
		SessionID: "s1", Around: &anchor, Before: &before, After: &after,
	})
	require.NoError(t, err)
	require.Len(t, out.Messages, 2)
	for _, m := range out.Messages {
		assert.NotEqual(t, 1, m.Ordinal, "the tool-role anchor must be suppressed")
	}
	assert.Equal(t, 1, out.Filtered, "the suppressed anchor is counted in Filtered")
}

// TestGetMessages_AroundClampsOversizedWindow verifies that an oversized
// before/after request (e.g. before=10^9) cannot bypass db.MaxMessageLimit
// through the MCP get_messages tool: directBackend.Messages clamps the
// window before it ever reaches the store, so at most db.MaxMessageLimit
// messages come back even though more than that many exist on both sides
// of the anchor.
func TestGetMessages_AroundClampsOversizedWindow(t *testing.T) {
	ts, d := newTestToolset(t)
	const total = db.MaxMessageLimit + 50
	dbtest.SeedSession(t, d, "s1", "proj", func(s *db.Session) {
		s.MessageCount = total
		s.UserMessageCount = total
	})
	require.NoError(t, d.InsertMessages(t.Context(), dbtest.UserMessagesf("s1", total, "m%d")))

	anchor, huge := total/2, 1_000_000_000
	_, out, err := ts.getMessages(t.Context(), nil, getMessagesIn{
		SessionID: "s1", Around: &anchor, Before: &huge, After: &huge,
		Roles: []string{"user"},
	})
	require.NoError(t, err)
	assert.LessOrEqual(t, len(out.Messages), db.MaxMessageLimit,
		"an oversized around window must be capped at db.MaxMessageLimit")
	assert.Less(t, len(out.Messages), total,
		"the oversized request must actually be capped below what an "+
			"unclamped window would have returned")
}

func TestSearchSessions_DateRange(t *testing.T) {
	ts, d := newTestToolset(t)
	require.True(t, d.HasFTS(t.Context()), "run with -tags fts5")
	fixtures := []struct{ id, start, end string }{
		{"early", "2024-06-01T10:00:00Z", "2024-06-01T11:00:00Z"},
		{"boundary", "2024-06-02T23:59:59Z", "2024-06-02T23:59:59Z"},
		{"late", "2024-06-03T00:00:00Z", "2024-06-03T01:00:00Z"},
		{"spanning", "2024-06-01T23:00:00Z", "2024-06-03T01:00:00Z"},
	}
	for _, f := range fixtures {
		dbtest.SeedSession(t, d, f.id, "project-a", func(s *db.Session) {
			s.StartedAt = new(f.start)
			s.EndedAt = new(f.end)
			s.SessionName = new("datefilter name")
		})
		require.NoError(t, d.InsertMessages(t.Context(), []db.Message{dbtest.UserMsg(f.id, 0, "datefilter message")}))
	}
	srv := newServer(ServeOptions{Service: ts.svc, Now: ts.now})
	st, ct := newInMemoryPair(t, srv)
	defer func() { require.NoError(t, ct.Close()); require.NoError(t, st.Wait()) }()
	for _, tc := range []struct {
		name, from, to string
		want           []string
	}{
		{"omitted", "", "", []string{"early", "boundary", "late", "spanning"}},
		{"lower only", "2024-06-02", "", []string{"boundary", "late", "spanning"}},
		{"upper only", "", "2024-06-02", []string{"early", "boundary", "spanning"}},
		{"same day", "2024-06-02", "2024-06-02", []string{"boundary", "spanning"}},
		{"no matches", "2024-06-04", "2024-06-04", []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, query := range []string{"message", "name"} {
				args := map[string]any{"query": query, "project": "project-a", "limit": 1, "timezone": "UTC"}
				if tc.from != "" {
					args["date_from"] = tc.from
				}
				if tc.to != "" {
					args["date_to"] = tc.to
				}
				var ids []string
				for range len(fixtures) + 1 {
					res, err := ct.CallTool(t.Context(), callParams(ToolSearchSessions, args))
					require.NoError(t, err)
					require.False(t, res.IsError, "%+v", res.Content)
					raw, err := json.Marshal(res.StructuredContent)
					require.NoError(t, err)
					var out searchSessionsOut
					require.NoError(t, json.Unmarshal(raw, &out))
					for _, hit := range out.Results {
						ids = append(ids, hit.SessionID)
					}
					if out.NextCursor == nil {
						break
					}
					args["cursor"] = *out.NextCursor
				}
				assert.ElementsMatch(t, tc.want, ids, "query %s", query)
			}
		})
	}
}

func TestSearchSessions_RejectsInvalidDateRange(t *testing.T) {
	ts, _ := newTestToolset(t)
	for _, tc := range []struct {
		name, from, to, message string
	}{
		{"reversed", "2024-06-03", "2024-06-01", "date_from must not be after date_to"},
		{"malformed from", "not-a-date", "", "invalid date format: use YYYY-MM-DD"},
		{"malformed to", "", "2024-02-30", "invalid date format: use YYYY-MM-DD"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := ts.searchSessions(t.Context(), nil, searchSessionsIn{
				Query: "hello", DateFrom: tc.from, DateTo: tc.to,
			})
			var inputErr *db.SearchInputError
			require.ErrorAs(t, err, &inputErr)
			assert.Contains(t, inputErr.Error(), tc.message)
		})
	}
}

func TestListSessionsIncludesBrowserLink(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/sessions", r.URL.Path)
		fmt.Fprint(w, `{"sessions":[{"id":"codex:session-42"}]}`)
	}))
	defer server.Close()
	tools := &toolset{svc: servicehttp.NewHTTPBackend(server.URL, "", false, "")}
	_, out, err := tools.listSessions(t.Context(), nil, listSessionsIn{})
	require.NoError(t, err)
	require.Len(t, out.Sessions, 1)
	assert.Equal(t, server.URL+"/sessions/codex/session-42", out.Sessions[0].WebURL)
}

func TestListSessionsAnnotationsPreserveAutomatedPresence(t *testing.T) {
	ts, d := newTestToolset(t)
	dbtest.SeedSession(t, d, "worker", "proj", func(s *db.Session) {
		s.MessageCount, s.UserMessageCount, s.IsAutomated = 4, 2, true
	})
	_, err := d.SetSessionLabels(t.Context(), "worker", []string{"nightly"})
	require.NoError(t, err)
	in := listSessionsIn{Labels: []string{"nightly"}}
	require.NoError(t, json.Unmarshal([]byte(`{"include_automated":false}`), &in))
	_, out, err := ts.listSessions(t.Context(), nil, in)
	require.NoError(t, err)
	assert.Empty(t, out.Sessions)
}

func TestListSessionsAnnotationsPreserveOneShotPresence(t *testing.T) {
	ts, d := newTestToolset(t)
	for _, row := range []struct {
		id    string
		turns int
	}{{"single", 1}, {"conversation", 2}} {
		dbtest.SeedSession(t, d, row.id, "proj", func(s *db.Session) {
			s.MessageCount, s.UserMessageCount = 4, row.turns
			s.PRLinks = []db.PRLink{{
				URL: "https://github.com/example/project/pull/7", Host: "github.com",
				Repository: "example/project", Number: 7,
			}}
		})
		_, err := d.SetSessionLabels(t.Context(), row.id, []string{"nightly"})
		require.NoError(t, err)
	}
	for _, selection := range []struct {
		name string
		in   listSessionsIn
	}{
		{"label", listSessionsIn{Labels: []string{"nightly"}}},
		{"pr", listSessionsIn{PR: "example/project#7"}},
	} {
		for _, tc := range []struct {
			name, args string
			want       []string
		}{
			{"omitted", `{}`, []string{"single", "conversation"}},
			{"false", `{"include_one_shot":false}`, []string{"conversation"}},
			{"true", `{"include_one_shot":true}`, []string{"single", "conversation"}},
		} {
			t.Run(selection.name+"/"+tc.name, func(t *testing.T) {
				in := selection.in
				require.NoError(t, json.Unmarshal([]byte(tc.args), &in))
				_, out, err := ts.listSessions(t.Context(), nil, in)
				require.NoError(t, err)
				ids := make([]string, 0, len(out.Sessions))
				for _, session := range out.Sessions {
					ids = append(ids, session.SessionID)
				}
				assert.ElementsMatch(t, tc.want, ids)
			})
		}
	}
}

func TestListSessionsOneShotHTTPPresence(t *testing.T) {
	for _, selection := range []struct {
		name string
		in   listSessionsIn
	}{
		{"label", listSessionsIn{Labels: []string{"nightly"}}},
		{"pr", listSessionsIn{PR: "example/project#7"}},
	} {
		for _, tc := range []struct {
			name, args, want string
		}{
			{"omitted", `{}`, ""},
			{"false", `{"include_one_shot":false}`, "false"},
			{"true", `{"include_one_shot":true}`, "true"},
		} {
			t.Run(selection.name+"/"+tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					assert.Equal(t, "/api/v1/sessions", r.URL.Path)
					assert.Equal(t, tc.want, r.URL.Query().Get("include_one_shot"))
					assert.Equal(t, selection.in.Labels, r.URL.Query()["label"])
					assert.Equal(t, selection.in.PR, r.URL.Query().Get("pr"))
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprint(w, `{"sessions":[],"total":0}`)
				}))
				t.Cleanup(srv.Close)
				ts := &toolset{svc: servicehttp.NewHTTPBackendForServer(srv.URL, "",
					servicehttp.HTTPServerCapabilities{APIVersion: service.SessionAnnotationsAPIVersion})}
				in := selection.in
				require.NoError(t, json.Unmarshal([]byte(tc.args), &in))
				_, _, err := ts.listSessions(t.Context(), nil, in)
				require.NoError(t, err)
			})
		}
	}
}

func TestListSessionsRejectsUnknownMachine(t *testing.T) {
	ts, d := newTestToolset(t)
	require.NoError(t, d.SetSyncState(t.Context(), db.MachineLabelKeyPrefix+"id-a", "host-a.example"))
	_, _, err := ts.listSessions(t.Context(), nil, listSessionsIn{Machine: "missing.example"})
	var filterError *db.MachineFilterError
	require.ErrorAs(t, err, &filterError)
}

func TestFileReferencesTool(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	dbtest.SeedSession(t, d, "s1", "proj")
	st, ct := newInMemoryPair(t, newServer(ServeOptions{Service: service.NewDirectBackend(d, nil, withTestDocbank())}))
	defer func() { require.NoError(t, ct.Close()); require.NoError(t, st.Wait()) }()
	res, err := ct.CallTool(t.Context(), callParams(ToolGetSessionFileReferences, map[string]any{"session_id": "s1"}))
	require.NoError(t, err)
	require.False(t, res.IsError)
	raw, err := json.Marshal(res.StructuredContent)
	require.NoError(t, err)
	var out service.FileReferencesResult
	require.NoError(t, json.Unmarshal(raw, &out))
	assert.Equal(t, "enabled", out.Integration)
	assert.Empty(t, out.Occurrences)
}

func TestSearchContent_LexicalChildScope(t *testing.T) {
	_, d := newTestToolset(t)
	dbtest.SeedLexicalScope(t, d)
	httpServer := httptest.NewUnstartedServer(nil)
	srv := server.New(config.Config{
		Host: "127.0.0.1", Port: httpServer.Listener.Addr().(*net.TCPAddr).Port,
		DataDir: t.TempDir(), WriteTimeout: 30 * time.Second,
	}, d, nil)
	httpServer.Config.Handler = srv.Handler()
	httpServer.Start()
	t.Cleanup(httpServer.Close)
	svc := servicehttp.NewHTTPBackend(httpServer.URL, "", false, "")
	st, ct := newInMemoryPair(t, newServer(ServeOptions{Service: svc}))
	defer func() { require.NoError(t, ct.Close()); require.NoError(t, st.Wait()) }()
	// Quotes keep the default search to the exact text instead of every
	// message holding its words.
	for _, tc := range []struct{ mode, pattern string }{{"", `"a-child first prompt"`}, {"regex", "a-child first prompt"}} {
		result, err := ct.CallTool(t.Context(), callParams(ToolSearchContent, map[string]any{
			"pattern": tc.pattern, "mode": tc.mode, "include_active": true,
		}))
		require.NoError(t, err)
		require.False(t, result.IsError)
		out := decodeStructured[searchContentOut](t, result)
		require.Len(t, out.Matches, 1)
		assert.Equal(t, "a-child", out.Matches[0].SessionID)
	}
}

func TestSearchContent_RequireBothNeedsHybrid(t *testing.T) {
	t.Parallel()
	ts, d := newTestToolset(t)
	dbtest.SeedSession(t, d, "s1", "project")
	for _, in := range []searchContentIn{
		{Pattern: new("needle"), RequireBoth: true},
		{SessionID: "s1", Mode: "hybrid", RequireBoth: true},
		{Concepts: []string{"uploads", "retries"}, Mode: "hybrid", RequireBoth: true},
	} {
		_, _, err := ts.searchContent(t.Context(), nil, in)
		require.ErrorContains(t, err, "omit require_both for concepts or session listings")
	}
}

func TestSearchContent_HybridKeywordFallbackMetadata(t *testing.T) {
	t.Parallel()
	const note = "Search by meaning is unavailable: index is building: 40% complete. Returned hybrid keyword matches only. Query words must appear. If matches are empty or few, try short substring queries with key terms or synonyms."
	for _, tc := range []struct {
		name, mode, note string
		requireBoth      bool
	}{
		{name: "default", mode: "hybrid_keyword", note: note},
		{name: "require both", requireBoth: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fake := &fakeContentSearchService{result: &service.ContentSearchResult{EffectiveMode: tc.mode, Note: tc.note}}
			ts := &toolset{svc: fake}
			_, out, err := ts.searchContent(t.Context(), nil, searchContentIn{Pattern: new("needle"), Mode: "hybrid", IncludeActive: true, RequireBoth: tc.requireBoth})
			require.NoError(t, err)
			assert.Equal(t, !tc.requireBoth, fake.lastReq.KeywordFallback)
			if !tc.requireBoth {
				assert.Equal(t, tc.mode, out.EffectiveMode)
				assert.Equal(t, tc.note, out.Note)
			}
		})
	}
}

func TestListRecallPagesWithEvidenceAndSourceSessionFilter(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	dbtest.SeedSession(t, d, "s1", "project")
	dbtest.SeedSession(t, d, "s2", "project")
	for _, id := range []string{"a", "b"} {
		_, err := d.InsertRecallEntry(t.Context(), recalldb.RecallEntry{
			ID: id, Type: "fact", Scope: "project", Status: "archived", Title: id, Body: id,
			SourceSessionID: "s1", SourceRunID: "generation", Evidence: []recalldb.RecallEvidence{{SessionID: "s1", MessageStartOrdinal: 1, MessageEndOrdinal: 2, Snippet: "evidence"}},
		})
		require.NoError(t, err)
	}
	srv := newServer(ServeOptions{Service: service.NewDirectBackend(d, nil)})
	st, ct := newInMemoryPair(t, srv)
	t.Cleanup(func() { require.NoError(t, ct.Close()); require.NoError(t, st.Wait()) })
	res, err := ct.CallTool(t.Context(), callParams("list_recall", map[string]any{"limit": 1, "updated_since": "2020-01-01T00:00:00Z"}))
	require.NoError(t, err)
	require.False(t, res.IsError)
	var out listRecallOut
	raw, err := json.Marshal(res.StructuredContent)
	require.NoError(t, err)
	assert.NotRegexp(t, `"score(_breakdown)?"\s*:`, string(raw))
	require.NoError(t, json.Unmarshal(raw, &out))
	require.Len(t, out.Entries, 1)
	assert.Equal(t, "archived", out.Entries[0].Status)
	assert.NotEmpty(t, out.Entries[0].ReviewState)
	assert.Equal(t, "generation", out.Entries[0].SourceRunID)
	require.Len(t, out.Entries[0].Evidence, 1)
	require.NotEmpty(t, out.NextCursor)
	res, err = ct.CallTool(t.Context(), callParams("list_recall", map[string]any{"limit": 1, "updated_since": "2020-01-01T00:00:00Z", "cursor": out.NextCursor}))
	require.NoError(t, err)
	require.False(t, res.IsError)
	var next listRecallOut
	raw, err = json.Marshal(res.StructuredContent)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &next))
	require.Len(t, next.Entries, 1)
	assert.NotEqual(t, out.Entries[0].ID, next.Entries[0].ID)
	_, err = d.InsertRecallEntry(t.Context(), recalldb.RecallEntry{
		ID: "c", Type: "fact", Scope: "project", Status: "accepted",
		Title: "c", Body: "c", SourceSessionID: "s2",
	})
	require.NoError(t, err)
	_, err = d.InsertRecallEntry(t.Context(), recalldb.RecallEntry{
		ID: "d", Type: "fact", Scope: "project", Status: "accepted",
		Title: "d", Body: "d", SourceSessionID: "s1",
	})
	require.NoError(t, err)
	res, err = ct.CallTool(t.Context(), callParams("list_recall", map[string]any{"source_session_id": "s2"}))
	require.NoError(t, err)
	require.False(t, res.IsError)
	filtered := decodeStructured[listRecallOut](t, res)
	require.Len(t, filtered.Entries, 1)
	assert.Equal(t, "s2", filtered.Entries[0].SourceSessionID)
}

func TestGetMessages_BudgetPages(t *testing.T) {
	ts, d := newTestToolset(t)
	messages := make([]db.Message, 0, 101)
	for i := range 100 {
		messages = append(messages, dbtest.UserMsg("budget", i, strings.Repeat("x", 2000)))
	}
	messages = append(messages, db.Message{SessionID: "budget", Ordinal: 100, Role: "system", Content: "hidden", IsSystem: true})
	dbtest.SeedSessionWithMessages(t, d, "budget", "proj", messages, dbtest.WithMessageCounts(101, 100))
	for _, direction := range []string{"asc", "desc"} {
		t.Run(direction, func(t *testing.T) {
			in := getMessagesIn{SessionID: "budget", Limit: 100, Direction: direction, MaxCharsPerMessage: 2000}
			var ordinals []int
			filtered := 0
			cutPage := false
			for i := 0; ; i++ {
				require.Less(t, i, len(messages)+1, "message pagination did not end")
				_, out, err := ts.getMessages(t.Context(), nil, in)
				require.NoError(t, err)
				assert.True(t, fitsResponse(t.Context(), out))
				filtered += out.Filtered
				if out.Omitted > 0 {
					assert.Equal(t, 101, out.MessageCount)
				}
				for _, m := range out.Messages {
					ordinals = append(ordinals, m.Ordinal)
				}
				if len(out.Messages) == 0 {
					break
				}
				if out.Omitted > 0 {
					cutPage = true
					require.NotNil(t, out.NextFrom)
					want := out.Messages[len(out.Messages)-1].Ordinal + 1
					if direction == "desc" {
						want -= 2
					}
					assert.Equal(t, want, *out.NextFrom)
				}
				if out.NextFrom == nil {
					break
				}
				in.From = out.NextFrom
			}
			assert.True(t, cutPage)
			require.Len(t, ordinals, 100)
			for i, ordinal := range ordinals {
				want := i
				if direction == "desc" {
					want = 99 - i
				}
				assert.Equal(t, want, ordinal)
			}
			assert.Equal(t, 101, len(ordinals)+filtered)
		})
	}
}

func TestGetMessages_VisibleBudgetCountsFilteredOnce(t *testing.T) {
	ts, d := newTestToolset(t)
	const sessionID = "visible-budget"
	messages := make([]db.Message, 9)
	for i := range messages {
		projection := ""
		if i%2 != 0 {
			projection = strings.Repeat("界", 1700)
		}
		messages[i] = db.Message{SessionID: sessionID, Ordinal: i, Role: "assistant", Content: "[Bash] tool output\n" + projection, DialogueText: &projection}
	}
	dbtest.SeedSessionWithMessages(t, d, sessionID, "proj", messages, dbtest.WithMessageCounts(len(messages), 0))
	for _, direction := range []string{"asc", "desc"} {
		t.Run(direction, func(t *testing.T) {
			in := getMessagesIn{SessionID: sessionID, Direction: direction, TextMode: "visible"}
			var ordinals []int
			filtered := 0
			for i := 0; ; i++ {
				require.Less(t, i, len(messages), "message pagination did not end")
				_, page, err := ts.getMessages(t.Context(), nil, in)
				require.NoError(t, err)
				assert.True(t, fitsResponse(t.Context(), page))
				if i == 0 {
					assert.Positive(t, page.Omitted)
					assert.Equal(t, len(messages), page.MessageCount)
				}
				filtered += page.Filtered
				for _, m := range page.Messages {
					ordinals = append(ordinals, m.Ordinal)
					assert.Empty(t, m.BodyCursor)
				}
				in.From = page.NextFrom
				if in.From == nil {
					break
				}
			}
			want := []int{1, 3, 5, 7}
			if direction == "desc" {
				want = []int{7, 5, 3, 1}
			}
			assert.Equal(t, want, ordinals)
			assert.Equal(t, len(messages), len(ordinals)+filtered)
		})
	}
}

func TestGetMessages_BudgetOversizedMetadata(t *testing.T) {
	ts, d := newTestToolset(t)
	message := dbtest.UserMsg("large-model", 0, "message")
	message.Model = strings.Repeat("x", 12000)
	dbtest.SeedSessionWithMessages(t, d, "large-model", "proj", []db.Message{message}, dbtest.WithMessageCounts(1, 1))
	_, _, err := ts.getMessages(t.Context(), nil, getMessagesIn{SessionID: "large-model"})
	require.ErrorContains(t, err, "message metadata exceeds response budget")
}

type pagedContentSearchService struct {
	service.SessionService
	matches []db.ContentMatch
	legacy  bool
	calls   int
}

func (f *pagedContentSearchService) SearchContent(_ context.Context, req service.ContentSearchRequest) (*service.ContentSearchResult, error) {
	f.calls++
	if f.legacy {
		req.Limit = min(req.Limit, 20)
	}
	start := min(req.Cursor, len(f.matches))
	end := min(start+req.Limit, len(f.matches))
	result := &service.ContentSearchResult{Matches: f.matches[start:end], ActiveFilterApplied: !f.legacy}
	if end < len(f.matches) && req.Mode != "semantic" && req.Mode != "hybrid" {
		result.NextCursor = end
	}
	return result, nil
}

func (f *pagedContentSearchService) Get(_ context.Context, _ string) (*service.SessionDetail, error) {
	return nil, service.ErrSessionNotFound
}

func TestSearchContent_BudgetTotal(t *testing.T) {
	for _, tc := range []struct {
		name, mode     string
		count, want    int
		capped, legacy bool
	}{
		{name: "legacy", count: 36, want: 18, legacy: true},
		{name: "capped", count: contentTotalCap + 1, want: contentTotalCap, capped: true},
		{name: "semantic", mode: "semantic", count: 30},
		{name: "hybrid", mode: "hybrid", count: 30},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &pagedContentSearchService{matches: make([]db.ContentMatch, tc.count), legacy: tc.legacy}
			contextBefore := make([]db.Message, 4)
			for i := range contextBefore {
				contextBefore[i] = db.Message{Content: strings.Repeat("x", 500)}
			}
			for i := range fake.matches {
				var timestamp string
				if tc.legacy {
					timestamp = "2024-06-15T11:59:00Z"
					if i%2 == 0 {
						timestamp = "2024-06-15T11:00:00Z"
					}
				}
				fake.matches[i] = db.ContentMatch{SessionID: "session", Ordinal: i, Timestamp: timestamp, Snippet: "needle", ContextBefore: contextBefore}
			}
			ts := &toolset{svc: fake, now: func() time.Time { return fixedNow }}
			_, out, err := ts.searchContent(t.Context(), nil, searchContentIn{Pattern: new("needle"), Mode: tc.mode, IncludeActive: !tc.legacy, Limit: 20, Context: 4})
			require.NoError(t, err)
			assert.True(t, fitsResponse(t.Context(), out))
			assert.Equal(t, tc.want, out.Total)
			assert.Equal(t, tc.capped, out.TotalCapped)
			if tc.capped {
				assert.Equal(t, 2, fake.calls, "one page for display and one for the total")
			}
			if tc.mode != "" {
				assert.Positive(t, out.Omitted)
				assert.Contains(t, out.Note, "Reduce limit")
			}
			if tc.legacy {
				require.NotEmpty(t, out.Matches)
				require.NotNil(t, out.NextCursor)
				assert.Equal(t, out.Matches[len(out.Matches)-1].Ordinal+1, *out.NextCursor)
			}
		})
	}
}

func TestSearchContent_ConceptsReturnAllMatches(t *testing.T) {
	t.Parallel()
	evidence := []db.ConceptEvidence{
		{Concept: "pool", Snippet: strings.Repeat("x", 3200)},
		{Concept: "timeout", Snippet: strings.Repeat("y", 3200)},
	}
	fake := &pagedContentSearchService{matches: []db.ContentMatch{
		{SessionID: "first", ConceptEvidence: evidence},
		{SessionID: "second", ConceptEvidence: evidence},
	}}
	ts := &toolset{svc: fake, now: func() time.Time { return fixedNow }}
	_, out, err := ts.searchContent(t.Context(), nil, searchContentIn{Concepts: []string{"pool", "timeout"}, IncludeActive: true})
	require.NoError(t, err)
	require.Len(t, out.Matches, 2)
	assert.Equal(t, "first", out.Matches[0].SessionID)
	assert.Equal(t, "second", out.Matches[1].SessionID)
	assert.Zero(t, out.Omitted)
	assert.Nil(t, out.NextCursor)
}

func TestSearchContent_BudgetOversized(t *testing.T) {
	t.Parallel()
	context := slices.Repeat([]db.Message{dbtest.UserMsg("session", 0, strings.Repeat("<", 500))}, 10)
	for _, tc := range []struct {
		name           string
		matches        []db.ContentMatch
		currentSession string
	}{
		{name: "context", matches: []db.ContentMatch{{SessionID: "session", Ordinal: 10, Snippet: "needle", ContextBefore: context}}},
		{name: "empty result", currentSession: strings.Repeat("x", 12000)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ts := &toolset{svc: &pagedContentSearchService{matches: tc.matches}, now: func() time.Time { return fixedNow }}
			_, out, err := ts.searchContent(t.Context(), nil, searchContentIn{Pattern: new("needle"), CurrentSessionID: tc.currentSession, IncludeActive: true, Context: 10})
			require.NoError(t, err)
			assert.Len(t, out.Matches, len(tc.matches))
		})
	}
}

func TestGetMessages_BudgetAroundLinearContinuation(t *testing.T) {
	ts, d := newTestToolset(t)
	messages := make([]db.Message, 5)
	for i := range messages {
		messages[i] = dbtest.UserMsg("around-budget", i, strings.Repeat("x", 5000))
	}
	dbtest.SeedSessionWithMessages(t, d, "around-budget", "proj", messages, dbtest.WithMessageCounts(5, 5))
	anchor, before, after := 2, 2, 2
	in := getMessagesIn{SessionID: "around-budget", Around: &anchor, Before: &before, After: &after, MaxCharsPerMessage: 5000}
	_, out, err := ts.getMessages(t.Context(), nil, in)
	require.NoError(t, err)
	assert.True(t, fitsResponse(t.Context(), out))
	require.NotEmpty(t, out.Messages)
	assert.Equal(t, anchor, out.Messages[0].Ordinal)
	require.NotNil(t, out.NextFrom)
	assert.Equal(t, 0, *out.NextFrom)
}

func TestGetMessages_VisibleAroundBudgetPreservesScanOrder(t *testing.T) {
	for _, tc := range []struct {
		name  string
		chars int
		first []int
	}{
		{name: "fitting prefix", chars: 1700, first: []int{1, 3}},
		{name: "first body needs continuation", chars: 5000, first: []int{1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts, d := newTestToolset(t)
			const id = "visible-around-budget"
			body := strings.Repeat("界", tc.chars)
			messages := make([]db.Message, 9)
			for i := range messages {
				projection := ""
				if i%2 != 0 {
					projection = body
				}
				messages[i] = db.Message{SessionID: id, Ordinal: i, Role: "assistant", Content: "[Bash] output\n" + projection, DialogueText: &projection}
			}
			dbtest.SeedSessionWithMessages(t, d, id, "proj", messages, dbtest.WithMessageCounts(len(messages), 0))
			in := getMessagesIn{SessionID: id, TextMode: "visible", Around: new(5), Before: new(5), After: new(3), MaxCharsPerMessage: tc.chars}
			var ordinals []int
			filtered := 0
			for i := 0; ; i++ {
				require.Less(t, i, len(messages), "pagination must finish")
				_, page, err := ts.getMessages(t.Context(), nil, in)
				require.NoError(t, err)
				assert.True(t, fitsResponse(t.Context(), page))
				filtered += page.Filtered
				next := page.NextFrom
				for _, m := range page.Messages {
					ordinals = append(ordinals, m.Ordinal)
					var full strings.Builder
					full.WriteString(m.Content)
					for j, cursor := 0, m.BodyCursor; cursor != ""; j++ {
						require.Less(t, j, 4, "body continuation must finish")
						_, part, err := ts.getMessages(t.Context(), nil, getMessagesIn{SessionID: id, BodyCursor: cursor, MaxCharsPerMessage: tc.chars})
						require.NoError(t, err)
						require.Len(t, part.Messages, 1)
						assert.Equal(t, m.Ordinal, part.Messages[0].Ordinal)
						assert.Zero(t, part.Filtered)
						full.WriteString(part.Messages[0].Content)
						cursor, next = part.Messages[0].BodyCursor, part.NextFrom
					}
					assert.Equal(t, body, full.String())
				}
				if i == 0 {
					assert.Equal(t, tc.first, ordinals)
					assert.Equal(t, len(tc.first), page.Filtered)
					assert.Equal(t, new(tc.first[len(tc.first)-1]+1), next)
				}
				if next == nil {
					break
				}
				in = getMessagesIn{SessionID: id, TextMode: "visible", From: next, MaxCharsPerMessage: tc.chars}
			}
			assert.Equal(t, []int{1, 3, 5, 7}, ordinals)
			assert.Equal(t, 5, filtered)

			// Stored mode keeps prioritizing the around anchor when the cut misses it.
			_, stored, err := ts.getMessages(t.Context(), nil, getMessagesIn{SessionID: id, Around: new(5), Before: new(5), After: new(3), MaxCharsPerMessage: maxMaxCharsPerMessage})
			require.NoError(t, err)
			require.Len(t, stored.Messages, 1)
			assert.Equal(t, 5, stored.Messages[0].Ordinal)
			assert.Zero(t, stored.Filtered)
			if stored.Messages[0].BodyCursor != "" {
				cursor, err := decodeMessageBodyCursor(stored.Messages[0].BodyCursor)
				require.NoError(t, err)
				assert.Equal(t, new(0), cursor.NextFrom)
			} else {
				assert.Equal(t, new(0), stored.NextFrom)
			}
		})
	}
}

func TestSessionToolsResolvePlainIDs(t *testing.T) {
	ts, d := newTestToolset(t)
	ts.svc = service.NewDirectBackend(d, nil, withTestDocbank())
	seedFTSSession(t, d, "codex:plain", "proj", "needle in the transcript", "2024-06-14T10:00:00Z")
	dbtest.SeedMessages(t, d, toolCallMsg("codex:plain", 1, db.ToolCall{ToolName: "Bash", Category: "Bash"}))
	dbtest.SeedSession(t, d, "child", "proj", func(s *db.Session) { s.ParentSessionID = new("codex:plain") })
	dbtest.SeedSession(t, d, "codex:empty", "proj")

	_, overview, err := ts.sessionOverview(t.Context(), nil, sessionOverviewIn{SessionID: "plain"})
	require.NoError(t, err)
	assert.Equal(t, "codex:plain", overview.Session.SessionID)
	assert.NotEmpty(t, overview.LastMessages)
	_, messages, err := ts.getMessages(t.Context(), nil, getMessagesIn{SessionID: "plain"})
	require.NoError(t, err)
	require.NotEmpty(t, messages.Messages)
	assert.Equal(t, "needle in the transcript", messages.Messages[0].Content)
	_, tools, err := ts.toolCalls(t.Context(), nil, toolCallsIn{SessionID: "plain"})
	require.NoError(t, err)
	require.Len(t, tools.ToolCalls, 1)
	assert.Equal(t, "Bash", tools.ToolCalls[0].ToolName)
	_, kids, err := ts.childSessions(t.Context(), nil, childSessionsIn{SessionID: "plain"})
	require.NoError(t, err)
	require.Len(t, kids.Sessions, 1)
	assert.Equal(t, "child", kids.Sessions[0].SessionID)
	_, _, err = ts.fileReferences(t.Context(), nil, fileReferencesIn{SessionID: "plain"})
	require.NoError(t, err)

	_, calls, err := ts.toolCalls(t.Context(), nil, toolCallsIn{SessionID: "empty"})
	require.NoError(t, err)
	assert.Empty(t, calls.ToolCalls)
	_, children, err := ts.childSessions(t.Context(), nil, childSessionsIn{SessionID: "empty"})
	require.NoError(t, err)
	assert.Empty(t, children.Sessions)
}

func TestListRecall_SourceSessionRawID(t *testing.T) {
	ts, d := newTestToolset(t)
	dbtest.SeedSession(t, d, "codex:source", "project")
	_, err := d.InsertRecallEntry(t.Context(), recalldb.RecallEntry{
		ID: "entry", Type: "fact", Scope: "project", Status: "accepted",
		Title: "entry", Body: "entry", SourceSessionID: "codex:source",
	})
	require.NoError(t, err)

	_, out, err := ts.listRecall(t.Context(), nil, listRecallIn{SourceSessionID: "source"})
	require.NoError(t, err)
	require.Len(t, out.Entries, 1)
	assert.Equal(t, "codex:source", out.Entries[0].SourceSessionID)
	dbtest.SeedSession(t, d, "host~codex:source", "project")
	require.NoError(t, d.SoftDeleteSession(t.Context(), "codex:source"))
	_, out, err = ts.listRecall(t.Context(), nil, listRecallIn{SourceSessionID: "codex:source"})
	require.NoError(t, err)
	require.Len(t, out.Entries, 1)
	assert.Equal(t, "entry", out.Entries[0].ID)
}

func TestOptionalSessionFiltersOlderServer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/sessions/unindexed":
			w.WriteHeader(http.StatusNotFound)
		case "/api/v1/search/content":
			assert.Equal(t, "unindexed", r.URL.Query().Get("exclude_session"))
			_, _ = fmt.Fprint(w, `{"matches":[{"session_id":"other","snippet":"needle"}],"active_filter_applied":true}`)
		default:
			assert.Fail(t, "unexpected request", "path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	ts := &toolset{svc: servicehttp.NewHTTPBackendForServer(srv.URL, "", servicehttp.HTTPServerCapabilities{APIVersion: 27})}
	_, search, err := ts.searchContent(t.Context(), nil, searchContentIn{Pattern: new("needle"), CurrentSessionID: "unindexed"})
	require.NoError(t, err)
	require.Len(t, search.Matches, 1)
	assert.Equal(t, "other", search.Matches[0].SessionID)
}

func TestSessionResolutionAmbiguousCandidates(t *testing.T) {
	ts, d := newTestToolset(t)
	for _, id := range []string{"codex:uuid", "host-a~uuid", "host-b~uuid", "host-c~uuid", "host-d~uuid"} {
		dbtest.SeedSession(t, d, id, "project")
	}
	_, _, err := ts.sessionOverview(t.Context(), nil, sessionOverviewIn{SessionID: "uuid"})
	require.ErrorContains(t, err, "codex:uuid")
	require.ErrorContains(t, err, "host-a~uuid")
	require.ErrorContains(t, err, "host-b~uuid")
	require.ErrorContains(t, err, "host-c~uuid")
	require.ErrorContains(t, err, "host-d~uuid")
}

func TestSessionResolutionTrashedExactID(t *testing.T) {
	for _, tc := range []struct{ name, id string }{
		{"qualified", "codex:source"},
		{"bare", "5d416183-b894-47ef-9cba-47d5a1201234"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts, d := newTestToolset(t)
			dbtest.SeedSession(t, d, "host~"+tc.id, "project")
			dbtest.SeedSession(t, d, tc.id, "project")
			require.NoError(t, d.SoftDeleteSession(t.Context(), tc.id))
			_, _, err := ts.sessionOverview(t.Context(), nil, sessionOverviewIn{SessionID: tc.id})
			require.ErrorIs(t, err, service.ErrSessionNotFound)
		})
	}
}

func TestSessionResolutionOldServerEmpty(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/session-ids/resolve" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ids":[],"raw_suffix":true}`))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	ts := &toolset{svc: servicehttp.NewHTTPBackendForServer(srv.URL, "", servicehttp.HTTPServerCapabilities{APIVersion: 46})}
	_, err := ts.resolveSession(t.Context(), "abc")
	require.ErrorIs(t, err, service.ErrSessionNotFound)
	id, err := ts.resolveOptionalSessionID(t.Context(), "abc")
	require.NoError(t, err)
	assert.Equal(t, "abc", id)
}

type deadlineContentService struct {
	service.SessionService
	deadlines []time.Time
	bounded   []bool
	oversized bool
	local     bool
	countErr  error
}

func (s *deadlineContentService) SupportsRecallQueries() bool { return s.local }

func (s *deadlineContentService) LocalContentScan() bool { return s.local }

func (s *deadlineContentService) SearchContent(ctx context.Context, req service.ContentSearchRequest) (*service.ContentSearchResult, error) {
	d, ok := ctx.Deadline()
	s.deadlines = append(s.deadlines, d)
	s.bounded = append(s.bounded, ok)
	if s.local && req.Mode == "hybrid" && len(s.deadlines) == 1 {
		_, cancel := searchdb.WithContentScanDeadline(ctx)
		cancel()
	}
	if s.oversized {
		if len(s.deadlines) > 1 {
			if s.countErr != nil {
				return nil, s.countErr
			}
			return nil, context.DeadlineExceeded
		}
		matches := make([]db.ContentMatch, 20)
		for i := range matches {
			matches[i] = db.ContentMatch{SessionID: "session", Ordinal: i, Snippet: strings.Repeat("x", 4000)}
		}
		return &service.ContentSearchResult{Matches: matches, NextCursor: 20, ActiveFilterApplied: true}, nil
	}
	return &service.ContentSearchResult{}, nil
}

func TestSearchContentCountFailure(t *testing.T) {
	otherErr := errors.New("count failed")
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "timed out", http.StatusGatewayTimeout)
	}))
	t.Cleanup(daemon.Close)
	_, httpErr := servicehttp.NewHTTPBackend(daemon.URL, "", false, "").SearchContent(t.Context(), service.ContentSearchRequest{Pattern: "needle"})
	require.Error(t, httpErr)
	for _, tc := range []struct {
		name      string
		err       error
		returnErr bool
	}{
		{name: "deadline"},
		{name: "daemon timeout", err: httpErr},
		{name: "other error", err: otherErr, returnErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &deadlineContentService{oversized: true, countErr: tc.err}
			ts := &toolset{svc: fake, now: func() time.Time { return fixedNow }}
			_, out, err := ts.searchContent(t.Context(), nil, searchContentIn{Pattern: new("needle"), IncludeActive: true, Limit: 20})
			if tc.returnErr {
				require.ErrorIs(t, err, tc.err)
				return
			}
			require.NoError(t, err)
			require.Len(t, fake.deadlines, 2)
			assert.NotEmpty(t, out.Matches)
			assert.Positive(t, out.Omitted)
			assert.True(t, fitsResponse(t.Context(), out))
			require.NotNil(t, out.NextCursor)
			assert.Equal(t, out.Matches[len(out.Matches)-1].Ordinal+1, *out.NextCursor)
			encoded, err := json.Marshal(out)
			require.NoError(t, err)
			assert.NotContains(t, string(encoded), `"total":`)
		})
	}
}

func TestSearchContentSharedDeadline(t *testing.T) {
	for _, tc := range []struct {
		name, mode string
		bounded    bool
	}{
		{name: "substring", bounded: true}, {name: "semantic", mode: "semantic"}, {name: "fts", mode: "fts"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &deadlineContentService{local: true}
			ts := &toolset{svc: fake, now: func() time.Time { return fixedNow }}
			_, _, err := ts.searchContent(t.Context(), nil, searchContentIn{Pattern: new("needle"), Mode: tc.mode, IncludeActive: true})
			require.NoError(t, err)
			require.Greater(t, len(fake.deadlines), 1)
			require.Equal(t, tc.bounded, fake.bounded[0])
			for i := 1; i < len(fake.deadlines); i++ {
				assert.Equal(t, tc.bounded, fake.bounded[i])
				assert.Equal(t, fake.deadlines[0], fake.deadlines[i])
			}
		})
	}
}

func TestHybridFollowupsShareDeadline(t *testing.T) {
	fake := &deadlineContentService{local: true}
	ts := &toolset{svc: fake, now: func() time.Time { return fixedNow }}
	_, _, err := ts.searchContent(t.Context(), nil, searchContentIn{Pattern: new("needle"), Mode: "hybrid", IncludeActive: true})
	require.NoError(t, err)
	require.Greater(t, len(fake.deadlines), 1)
	assert.False(t, fake.bounded[0], "the primary semantic search keeps its existing wait")
	assert.True(t, fake.bounded[1], "follow-up searches share a keyword deadline")
}

type embeddingTimeoutSearcher struct{}

func (embeddingTimeoutSearcher) PrepareSemanticSearch(context.Context, string) (db.VectorSearchPage, int, error) {
	return nil, 0, fmt.Errorf("%w: %w", db.ErrSemanticTransient, context.DeadlineExceeded)
}

func (embeddingTimeoutSearcher) ResolveMessageUnits(_ context.Context, refs []db.MessageRef) ([]db.UnitRef, error) {
	return make([]db.UnitRef, len(refs)), nil
}

func TestSearchContentEmbeddingTimeoutAdvice(t *testing.T) {
	t.Parallel()
	ts, d := newTestToolset(t)
	require.True(t, d.HasFTS(t.Context()), "run with -tags fts5")
	d.SetVectorSearcher(embeddingTimeoutSearcher{})
	_, _, err := ts.searchContent(t.Context(), nil, searchContentIn{Pattern: new("needle"), Mode: "hybrid", RequireBoth: true})
	require.ErrorIs(t, err, db.ErrSemanticTransient)
	assert.NotContains(t, err.Error(), "retry with date_from")
}

type timeoutContentService struct{ service.SessionService }

func (s timeoutContentService) SearchContent(context.Context, service.ContentSearchRequest) (*service.ContentSearchResult, error) {
	return nil, context.DeadlineExceeded
}

func TestSearchContentTimeoutAdvice(t *testing.T) {
	ts := &toolset{svc: timeoutContentService{}, now: func() time.Time { return fixedNow }}
	_, _, err := ts.searchContent(t.Context(), nil, searchContentIn{Pattern: new("needle"), IncludeActive: true})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.ErrorContains(t, err, "date_from, project, or session_id")
}

// lookupSyncService has no stored sessions and answers every sync with the
// same result, recording the ID it was asked for.
type lookupSyncService struct {
	service.SessionService
	detail *service.SessionDetail
	err    error
	gotID  *string
}

func (lookupSyncService) Get(context.Context, string) (*service.SessionDetail, error) {
	return nil, nil
}

func (lookupSyncService) FindSessionIDsByRawSuffix(context.Context, string, int) ([]string, error) {
	return nil, nil
}

func (s lookupSyncService) Sync(_ context.Context, in service.SyncInput) (*service.SessionDetail, error) {
	*s.gotID = in.ID
	return s.detail, s.err
}

// A lookup the archive misses asks Sync to index it, and reports a miss as
// "session not found" with the reason kept only when it explains something.
func TestSessionLookupMissSyncs(t *testing.T) {
	const raw = "6f7a8b9c-0d1e-4f2a-8b3c-5d6e7f8091a2"
	for _, tc := range []struct {
		name    string
		id      string
		detail  *service.SessionDetail
		err     error
		wantID  string
		wantErr string
	}{
		// A raw UUID respects --no-sync on the server, while a full Codex ID would not.
		{name: "full Codex ID", id: "codex:" + raw, detail: &service.SessionDetail{ID: "codex:" + raw}, wantID: raw},
		{name: "other error", id: raw, err: errors.New("archive is stale"), wantID: raw, wantErr: "archive is stale"},
		{name: "read-only", id: raw, err: fmt.Errorf("sync: %w", db.ErrReadOnly), wantID: raw},
		{name: "not found", id: raw, err: fmt.Errorf("sync: %w", service.ErrSessionNotFound), wantID: raw},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotID string
			ts := &toolset{svc: lookupSyncService{detail: tc.detail, err: tc.err, gotID: &gotID}, now: time.Now}
			detail, err := ts.resolveSession(t.Context(), tc.id)
			assert.Equal(t, tc.wantID, gotID)
			if tc.detail != nil {
				require.NoError(t, err)
				assert.Equal(t, tc.id, detail.ID)
				return
			}
			require.ErrorIs(t, err, service.ErrSessionNotFound)
			if tc.wantErr != "" {
				assert.ErrorContains(t, err, tc.wantErr)
			} else {
				assert.EqualError(t, err, service.ErrSessionNotFound.Error()+": "+raw)
			}
		})
	}
}

func TestServerSearchLongTokenSnippet(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	if !d.HasFTS(t.Context()) {
		t.Skip("FTS not available")
	}
	seedFTSSession(t, d, "long-snippet", "project", "Find the marker", "2024-06-15T10:00:00Z")
	require.NoError(t, d.InsertMessages(t.Context(), []db.Message{
		dbtest.UserMsg("long-snippet", 1, "quartzmark "+strings.Repeat("x", 100000)+" tailmarker"),
	}))
	srv := newServer(ServeOptions{Service: service.NewDirectBackend(d, nil), Now: func() time.Time { return fixedNow }})
	st, ct := newInMemoryPair(t, srv)
	for _, query := range []string{"quartzmark", "tailmarker"} {
		t.Run(query, func(t *testing.T) {
			res, err := ct.CallTool(t.Context(), callParams("search_sessions", map[string]any{"query": query, "limit": 1}))
			require.NoError(t, err)
			require.False(t, res.IsError)
			var structured, plain searchSessionsOut
			raw, err := json.Marshal(res.StructuredContent)
			require.NoError(t, err)
			require.NoError(t, json.Unmarshal(raw, &structured))
			require.NotEmpty(t, res.Content)
			content, ok := res.Content[0].(*mcp.TextContent)
			require.True(t, ok)
			require.NoError(t, json.Unmarshal([]byte(content.Text), &plain))
			for _, out := range []searchSessionsOut{structured, plain} {
				require.Len(t, out.Results, 1)
				hit := out.Results[0]
				assert.LessOrEqual(t, len(hit.Snippet), 512)
				assert.Contains(t, hit.Snippet, "<mark>"+query+"</mark>")
				assert.Equal(t, 1, hit.MatchOrdinal)
			}
		})
	}
	require.NoError(t, ct.Close())
	require.NoError(t, st.Wait())
}

func TestSearchContentContextTruncated(t *testing.T) {
	for _, suffix := range []string{"", " Correction: two checks failed."} {
		ts, d := newTestToolset(t)
		prefix := strings.Repeat("x", 481) + " All checks passed."
		dbtest.SeedSessionWithMessages(t, d, "demo", "proj", []db.Message{
			dbtest.UserMsg("demo", 0, prefix+suffix),
			dbtest.UserMsg("demo", 1, "BUILD123"),
			dbtest.AsstMsg("demo", 2, prefix+suffix),
		})
		_, out, err := ts.searchContent(t.Context(), nil, searchContentIn{
			SessionID: "demo", Pattern: new("BUILD123"), Context: 1, IncludeActive: true, IncludeOneShot: true, IncludeAutomated: true,
		})
		require.NoError(t, err)
		require.Len(t, out.Matches, 1)
		for _, window := range [][]contextMessage{out.Matches[0].ContextBefore, out.Matches[0].ContextAfter} {
			require.Len(t, window, 1)
			assert.Equal(t, prefix, window[0].Content)
			data, err := json.Marshal(window[0])
			require.NoError(t, err)
			assert.Equal(t, suffix != "", strings.Contains(string(data), `"truncated":true`))
		}
	}
}
