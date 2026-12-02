package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/servicehttp"
)

// seedSystemSession seeds one session with a typed question, an assistant
// reply, and an archived system row (hook output) that repeats the marker.
func seedSystemSession(t *testing.T, d *db.DB) {
	t.Helper()
	dbtest.SeedSession(t, d, "s1", "proj", func(s *db.Session) {
		s.MessageCount = 3
		s.UserMessageCount = 2
		ended := "2024-06-15T10:00:00Z"
		s.EndedAt = &ended
	})
	require.NoError(t, d.InsertMessages(t.Context(), []db.Message{
		dbtest.UserMsg("s1", 0, "retry marker in a typed question"),
		dbtest.AsstMsg("s1", 1, "looking into it"),
		func() db.Message {
			msg := dbtest.UserMsg("s1", 2, "retry marker in hook output")
			msg.IsSystem = true
			return msg
		}(),
	}))
}

func matchOrdinals(out searchContentOut) []int {
	ordinals := make([]int, 0, len(out.Matches))
	for _, match := range out.Matches {
		ordinals = append(ordinals, match.Ordinal)
	}
	return ordinals
}

// exclude_system keeps today's behaviour when omitted or false, and drops
// archived system rows only when true. Every returned match reports the
// persisted is_system flag of its own message.
func TestSearchContent_ExcludeSystem(t *testing.T) {
	for _, tc := range []struct {
		name      string
		configure func(*searchContentIn)
		want      []int
		system    []bool
		excluded  bool
	}{
		{
			name:   "omitted keeps system rows",
			want:   []int{0, 2},
			system: []bool{false, true},
		},
		{
			name:      "explicit false keeps system rows",
			configure: func(in *searchContentIn) { in.ExcludeSystem = false },
			want:      []int{0, 2},
			system:    []bool{false, true},
		},
		{
			name:      "true drops system rows",
			configure: func(in *searchContentIn) { in.ExcludeSystem = true },
			want:      []int{0},
			system:    []bool{false},
			excluded:  true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts, d := newTestToolset(t)
			seedSystemSession(t, d)

			in := searchContentIn{Pattern: "retry marker", Mode: "substring"}
			if tc.configure != nil {
				tc.configure(&in)
			}
			_, out, err := ts.searchContent(t.Context(), nil, in)
			require.NoError(t, err)
			require.Len(t, out.Matches, len(tc.want))
			assert.Equal(t, tc.want, matchOrdinals(out))
			for i, match := range out.Matches {
				assert.Equal(t, tc.system[i], match.IsSystem, "ordinal %d", match.Ordinal)
			}
			assert.Equal(t, tc.excluded, out.Exclusions.System)

			// A session listing honours the same flag.
			_, listing, err := ts.searchContent(t.Context(), nil, searchContentIn{
				SessionID: "s1", ExcludeSystem: in.ExcludeSystem,
			})
			require.NoError(t, err)
			wantListing := []int{0, 1, 2}
			if in.ExcludeSystem {
				wantListing = []int{0, 1}
			}
			assert.Equal(t, wantListing, matchOrdinals(listing))
			for _, match := range listing.Matches {
				assert.Equal(t, match.Ordinal == 2, match.IsSystem, "ordinal %d", match.Ordinal)
			}
		})
	}
}

// is_system is omitted for ordinary messages, so a default response stays
// byte-compatible for callers that never see a system row.
func TestSearchContent_IsSystemOmittedWhenFalse(t *testing.T) {
	ts, d := newTestToolset(t)
	dbtest.SeedSessionWithMessages(t, d, "s1", "proj", []db.Message{
		dbtest.UserMsg("s1", 0, "plain marker"),
	}, dbtest.WithMessageCounts(2, 2), func(s *db.Session) {
		ended := "2024-06-15T10:00:00Z"
		s.EndedAt = &ended
	})

	_, out, err := ts.searchContent(t.Context(), nil, searchContentIn{Pattern: "plain marker"})
	require.NoError(t, err)
	require.Len(t, out.Matches, 1)
	encoded, err := json.Marshal(out)
	require.NoError(t, err)
	assert.NotContains(t, string(encoded), "is_system")
	assert.NotContains(t, string(encoded), `"system"`)

	_, out, err = ts.searchContent(t.Context(), nil, searchContentIn{Pattern: "plain marker", ExcludeSystem: true})
	require.NoError(t, err)
	encoded, err = json.Marshal(out.Exclusions)
	require.NoError(t, err)
	assert.JSONEq(t, `{"recent_active":true,"one_shot":true,"automated":true,"children":false,"system":true}`, string(encoded))
}

// The MCP flag must reach service.ContentSearchRequest.ExcludeSystem untouched.
func TestSearchContent_ExcludeSystemReachesService(t *testing.T) {
	for _, tc := range []struct {
		name   string
		in     searchContentIn
		set    bool
		listed bool
	}{
		{name: "omitted", in: searchContentIn{Pattern: "needle"}},
		{name: "false", in: searchContentIn{Pattern: "needle", ExcludeSystem: false}},
		{name: "true", in: searchContentIn{Pattern: "needle", ExcludeSystem: true}, set: true},
		{name: "listing", in: searchContentIn{SessionID: "child", ExcludeSystem: true}, set: true, listed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeContentSearchService{result: &service.ContentSearchResult{}}
			ts := &toolset{svc: fake, now: func() time.Time { return fixedNow }}
			tc.in.IncludeActive = true
			_, _, err := ts.searchContent(t.Context(), nil, tc.in)
			require.NoError(t, err)
			assert.Equal(t, tc.set, fake.lastReq.ExcludeSystem)
			assert.Equal(t, tc.listed, len(fake.lastReq.Sources) > 0)
		})
	}
}

// A failed anchor read must not be reported as an ordinary match.
func TestSearchContent_AnchorReadError(t *testing.T) {
	ts, d := newTestToolset(t)
	seedSystemSession(t, d)
	readErr := errors.New("message read failed")
	ts.svc = &listingMessageSpy{SessionService: ts.svc, err: readErr}

	_, _, err := ts.searchContent(t.Context(), nil, searchContentIn{Pattern: "retry marker"})
	require.ErrorIs(t, err, readErr)
}

// anchorRevisionService returns canned matches and records the transcript
// revision each anchor read asks for. With rewritten set, every read reports
// a transcript that moved on since the search.
type anchorRevisionService struct {
	service.SessionService
	matches   []db.ContentMatch
	rewritten bool
	expected  []string
}

func (s *anchorRevisionService) SearchContent(
	context.Context, service.ContentSearchRequest,
) (*service.ContentSearchResult, error) {
	return &service.ContentSearchResult{Matches: s.matches, ActiveFilterApplied: true}, nil
}

func (s *anchorRevisionService) Messages(
	_ context.Context, _ string, f service.MessageFilter,
) (*service.MessageList, error) {
	s.expected = append(s.expected, f.ExpectedRevision)
	if s.rewritten {
		return nil, service.ErrSourceChanged
	}
	return &service.MessageList{}, nil
}

// Every anchor read is bound to the transcript revision the search cited, so
// a session rewritten between the search and the read surfaces source_changed
// instead of an is_system read off a different message. A match without a
// revision, from a backend that does not track them, reads unbound.
func TestSearchContent_AnchorReadBoundToCitedRevision(t *testing.T) {
	for _, tc := range []struct {
		name      string
		match     db.ContentMatch
		rewritten bool
		wantErr   error
		expected  string
	}{
		{
			name:      "rewritten transcript fails the search",
			match:     db.ContentMatch{SessionID: "s1", Ordinal: 4, TranscriptRevision: "rev-1"},
			rewritten: true,
			wantErr:   service.ErrSourceChanged,
			expected:  "rev-1",
		},
		{
			name:     "backend without revisions reads unbound",
			match:    db.ContentMatch{SessionID: "s1", Ordinal: 4},
			expected: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &anchorRevisionService{matches: []db.ContentMatch{tc.match}, rewritten: tc.rewritten}
			ts := &toolset{svc: fake, now: func() time.Time { return fixedNow }}

			_, out, err := ts.searchContent(t.Context(), nil, searchContentIn{Pattern: "needle", IncludeActive: true})
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
				require.Len(t, out.Matches, 1)
				assert.False(t, out.Matches[0].IsSystem)
			}
			assert.Equal(t, []string{tc.expected}, fake.expected)
		})
	}
}

// Over the wire, exclude_system is an optional boolean on the tool schema,
// travels as exclude_system=true only when set, and each match's is_system
// comes from the anchor message the daemon returns.
func TestServer_SearchContentExcludeSystem(t *testing.T) {
	var searches []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/search/content":
			searches = append(searches, r.URL.RawQuery)
			if query.Get("exclude_system") == "true" {
				_, _ = w.Write([]byte(`{"matches":[{"session_id":"s1","ordinal":0,"role":"user","location":"message","timestamp":"2024-06-15T10:00:00Z","snippet":"typed","ordinal_range":[0,0]}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"matches":[{"session_id":"s1","ordinal":0,"role":"user","location":"message","timestamp":"2024-06-15T10:00:00Z","snippet":"typed","ordinal_range":[0,0]},{"session_id":"s1","ordinal":2,"role":"user","location":"message","timestamp":"2024-06-15T10:00:00Z","snippet":"hook","ordinal_range":[2,2]}]}`))
		case "/api/v1/sessions/s1/messages":
			assert.Equal(t, "1", query.Get("limit"))
			if query.Get("from") == "2" {
				_, _ = w.Write([]byte(`{"messages":[{"session_id":"s1","ordinal":2,"role":"user","content":"hook","is_system":true}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"messages":[{"session_id":"s1","ordinal":0,"role":"user","content":"typed"}]}`))
		default:
			assert.Fail(t, "unexpected request", "path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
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
	var included, excluded searchContentOut
	for _, call := range []struct {
		args map[string]any
		out  *searchContentOut
	}{
		{map[string]any{"pattern": "marker", "include_active": true}, &included},
		{map[string]any{"pattern": "marker", "include_active": true, "exclude_system": true}, &excluded},
	} {
		result, err := ct.CallTool(ctx, callParams(ToolSearchContent, call.args))
		require.NoError(t, err)
		require.False(t, result.IsError)
		raw, err := json.Marshal(result.StructuredContent)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(raw, call.out))
	}
	require.Len(t, included.Matches, 2)
	assert.False(t, included.Matches[0].IsSystem)
	assert.True(t, included.Matches[1].IsSystem)
	assert.False(t, included.Exclusions.System)
	require.Len(t, excluded.Matches, 1)
	assert.False(t, excluded.Matches[0].IsSystem)
	assert.True(t, excluded.Exclusions.System)
	require.Len(t, searches, 2)
	assert.NotContains(t, searches[0], "exclude_system=")
	assert.Contains(t, searches[1], "exclude_system=true")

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
	assert.Contains(t, searchTool.Description, "exclude_system")
	assert.Contains(t, searchTool.Description, "is_system")

	// arrayProperty describes an array property such as the output's
	// matches, whose entries carry the per-match fields.
	type arrayProperty struct {
		Type  any `json:"type"`
		Items struct {
			Properties map[string]struct {
				Type any `json:"type"`
			} `json:"properties"`
		} `json:"items"`
	}
	var schema struct {
		Required   []string `json:"required"`
		Properties map[string]struct {
			Type any `json:"type"`
		} `json:"properties"`
	}
	raw, err := json.Marshal(searchTool.InputSchema)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &schema))
	property, ok := schema.Properties["exclude_system"]
	require.True(t, ok, "exclude_system")
	assert.Equal(t, "boolean", property.Type)
	assert.NotContains(t, schema.Required, "exclude_system")

	raw, err = json.Marshal(searchTool.OutputSchema)
	require.NoError(t, err)
	var output struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	require.NoError(t, json.Unmarshal(raw, &output))
	var matches arrayProperty
	require.NoError(t, json.Unmarshal(output.Properties["matches"], &matches))
	matchProperty, ok := matches.Items.Properties["is_system"]
	require.True(t, ok, "is_system")
	assert.Equal(t, "boolean", matchProperty.Type)
}
