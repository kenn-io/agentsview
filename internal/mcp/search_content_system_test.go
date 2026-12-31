package mcp

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/servicehttp"
)

// seedSystemSession seeds one session with a typed question, an assistant
// reply, and an archived system row (hook output) that repeats the marker.
func seedSystemSession(t *testing.T, d *archivedb.DB) {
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

// exclude_system drops archived system rows unless a caller sets it to
// false. Every returned match reports the persisted is_system flag of its own
// message.
func TestSearchContent_ExcludeSystem(t *testing.T) {
	for _, tc := range []struct {
		name    string
		exclude *bool
		want    []int
		system  []bool
	}{
		{name: "omitted drops system rows", want: []int{0}, system: []bool{false}},
		{name: "explicit true drops system rows", exclude: new(true), want: []int{0}, system: []bool{false}},
		{name: "explicit false keeps system rows", exclude: new(false), want: []int{0, 2}, system: []bool{false, true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts, d := newTestToolset(t)
			seedSystemSession(t, d)
			excluded := tc.exclude == nil || *tc.exclude

			_, out, err := ts.searchContent(t.Context(), nil, searchContentIn{
				Pattern: new("retry marker"), Mode: "substring", ExcludeSystem: tc.exclude,
			})
			require.NoError(t, err)
			require.Len(t, out.Matches, len(tc.want))
			assert.Equal(t, tc.want, matchOrdinals(out))
			for i, match := range out.Matches {
				assert.Equal(t, tc.system[i], match.IsSystem, "ordinal %d", match.Ordinal)
			}
			assert.Equal(t, excluded, out.Exclusions.System)

			// A session listing honours the same flag.
			_, listing, err := ts.searchContent(t.Context(), nil, searchContentIn{
				SessionID: "s1", ExcludeSystem: tc.exclude,
			})
			require.NoError(t, err)
			wantListing := []int{0, 1, 2}
			if excluded {
				wantListing = []int{0, 1}
			}
			assert.Equal(t, wantListing, matchOrdinals(listing))
			for _, match := range listing.Matches {
				assert.Equal(t, match.Ordinal == 2, match.IsSystem, "ordinal %d", match.Ordinal)
			}
		})
	}
}

// is_system is omitted for ordinary messages, and exclusions.system is
// always reported, like the other exclusion flags.
func TestSearchContent_SystemFieldsOnTheWire(t *testing.T) {
	ts, d := newTestToolset(t)
	dbtest.SeedSessionWithMessages(t, d, "s1", "proj", []db.Message{
		dbtest.UserMsg("s1", 0, "plain marker"),
	}, dbtest.WithMessageCounts(2, 2), func(s *db.Session) {
		ended := "2024-06-15T10:00:00Z"
		s.EndedAt = &ended
	})

	for _, tc := range []struct {
		exclude *bool
		want    string
	}{
		{nil, `{"recent_active":true,"one_shot":true,"automated":true,"children":false,"system":true}`},
		{new(false), `{"recent_active":true,"one_shot":true,"automated":true,"children":false,"system":false}`},
	} {
		_, out, err := ts.searchContent(t.Context(), nil, searchContentIn{Pattern: new("plain marker"), ExcludeSystem: tc.exclude})
		require.NoError(t, err)
		require.Len(t, out.Matches, 1)
		encoded, err := json.Marshal(out.Matches[0])
		require.NoError(t, err)
		assert.NotContains(t, string(encoded), "is_system")
		encoded, err = json.Marshal(out.Exclusions)
		require.NoError(t, err)
		assert.JSONEq(t, tc.want, string(encoded))
	}
}

// The MCP flag reaches service.ContentSearchRequest.ExcludeSystem, which is
// on unless the caller passes false.
func TestSearchContent_ExcludeSystemReachesService(t *testing.T) {
	for _, tc := range []struct {
		name   string
		in     searchContentIn
		set    bool
		listed bool
	}{
		{name: "omitted", in: searchContentIn{Pattern: new("needle")}, set: true},
		{name: "false", in: searchContentIn{Pattern: new("needle"), ExcludeSystem: new(false)}},
		{name: "true", in: searchContentIn{Pattern: new("needle"), ExcludeSystem: new(true)}, set: true},
		{name: "listing", in: searchContentIn{SessionID: "child"}, set: true, listed: true},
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

// A pattern search takes is_system from the search result and reads no
// messages, so a session that gains a message after the search (which moves
// its transcript revision) cannot fail the call.
func TestSearchContent_PatternSearchReadsNoMessages(t *testing.T) {
	ts, d := newTestToolset(t)
	seedSystemSession(t, d)
	spy := &listingMessageSpy{SessionService: ts.svc, err: service.ErrSourceChanged}
	ts.svc = spy

	_, out, err := ts.searchContent(t.Context(), nil, searchContentIn{
		Pattern: new("retry marker"), ExcludeSystem: new(false),
	})
	require.NoError(t, err)
	assert.Equal(t, []int{0, 2}, matchOrdinals(out))
	assert.Equal(t, []bool{false, true}, []bool{out.Matches[0].IsSystem, out.Matches[1].IsSystem})
	assert.Empty(t, spy.filters)
}

// Over the wire, exclude_system is an optional boolean on the tool schema,
// travels as exclude_system=true unless the caller passes false, and each
// match's is_system comes from the daemon's search result.
func TestServer_SearchContentExcludeSystem(t *testing.T) {
	var searches []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/api/v1/search/content" {
			assert.Fail(t, "unexpected request", "path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		searches = append(searches, r.URL.RawQuery)
		if r.URL.Query().Get("exclude_system") == "true" {
			_, _ = w.Write([]byte(`{"matches":[{"session_id":"s1","ordinal":0,"role":"user","location":"message","timestamp":"2024-06-15T10:00:00Z","snippet":"typed","ordinal_range":[0,0]}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"matches":[{"session_id":"s1","ordinal":0,"role":"user","location":"message","timestamp":"2024-06-15T10:00:00Z","snippet":"typed","ordinal_range":[0,0]},{"session_id":"s1","ordinal":2,"role":"user","location":"message","timestamp":"2024-06-15T10:00:00Z","snippet":"hook","ordinal_range":[2,2],"is_system":true}]}`))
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
		{map[string]any{"pattern": "marker", "include_active": true, "exclude_system": false}, &included},
		{map[string]any{"pattern": "marker", "include_active": true}, &excluded},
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
	assert.Contains(t, property.Type, "boolean")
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

// An empty first page whose only matches are system messages says so, with
// the retry that shows them. Nothing hidden means no hint.
func TestSearchContent_ExcludedSystemHint(t *testing.T) {
	for _, tc := range []struct {
		name    string
		pattern string
		exclude *bool
		matches []int
		hint    *service.ContentSearchHint
	}{
		{
			name: "only system rows match", pattern: "hook output",
			matches: []int{},
			hint: &service.ContentSearchHint{
				Code:      "excluded_system",
				Message:   "1 match is in system messages such as hook output, hidden by default",
				RetryWith: map[string]any{"exclude_system": false},
			},
		},
		{name: "caller included system rows", pattern: "hook output", exclude: new(false), matches: []int{2}},
		{name: "nothing matches anywhere", pattern: "absent phrase", matches: []int{}},
	} {
		// The session-class hints run only while a class is still hidden, so
		// cover the system hint both with and without them.
		for _, includeClasses := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/include classes %v", tc.name, includeClasses), func(t *testing.T) {
				ts, d := newTestToolset(t)
				seedSystemSession(t, d)

				_, out, err := ts.searchContent(t.Context(), nil, searchContentIn{
					Pattern: new(tc.pattern), Mode: "substring", ExcludeSystem: tc.exclude,
					IncludeOneShot: includeClasses, IncludeAutomated: includeClasses,
				})
				require.NoError(t, err)
				assert.Equal(t, tc.matches, matchOrdinals(out))
				var got *service.ContentSearchHint
				for i := range out.Hints {
					if out.Hints[i].Code == "excluded_system" {
						got = &out.Hints[i]
					}
				}
				assert.Equal(t, tc.hint, got)
			})
		}
	}
}

// The system filter covers inline context too: excluded system messages do
// not come back as neighbours, and included ones are flagged.
func TestSearchContent_ContextHonoursExcludeSystem(t *testing.T) {
	for _, tc := range []struct {
		name    string
		exclude *bool
		after   []contextMessage
	}{
		{name: "default drops system neighbours"},
		{
			name: "included system neighbours are flagged", exclude: new(false),
			after: []contextMessage{{Ordinal: 2, Role: "user", Content: "retry marker in hook output", IsSystem: true}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts, d := newTestToolset(t)
			seedSystemSession(t, d)

			_, out, err := ts.searchContent(t.Context(), nil, searchContentIn{
				Pattern: new("looking into it"), Mode: "substring", Context: 1, ExcludeSystem: tc.exclude,
			})
			require.NoError(t, err)
			require.Len(t, out.Matches, 1)
			assert.Equal(t, 1, out.Matches[0].Ordinal)
			assert.Equal(t, []contextMessage{{Ordinal: 0, Role: "user", Content: "retry marker in a typed question"}}, out.Matches[0].ContextBefore)
			assert.Equal(t, tc.after, out.Matches[0].ContextAfter)
		})
	}
}

// A --server daemon older than API version 39 returns context unfiltered, so
// MCP drops excluded system neighbours itself, flagged or prefixed.
func TestSearchContent_ContextFromOlderServerHonoursExcludeSystem(t *testing.T) {
	result := &service.ContentSearchResult{ActiveFilterApplied: true, Matches: []db.ContentMatch{{
		SessionID: "s1", Ordinal: 1, Role: "assistant", Location: "message",
		ContextBefore: []db.Message{
			{SessionID: "s1", Ordinal: 0, Role: "user", Content: "typed question"},
		},
		ContextAfter: []db.Message{
			{SessionID: "s1", Ordinal: 2, Role: "user", Content: "hook output", IsSystem: true},
			{SessionID: "s1", Ordinal: 3, Role: "user", Content: "<system-reminder>injected</system-reminder>"},
		},
	}}}
	for _, tc := range []struct {
		name    string
		exclude *bool
		after   []contextMessage
	}{
		{name: "default drops system neighbours"},
		{
			name: "included system neighbours are kept", exclude: new(false),
			after: []contextMessage{
				{Ordinal: 2, Role: "user", Content: "hook output", IsSystem: true},
				{Ordinal: 3, Role: "user", Content: "<system-reminder>injected</system-reminder>"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := &toolset{svc: &fakeContentSearchService{result: result}, now: func() time.Time { return fixedNow }}
			_, out, err := ts.searchContent(t.Context(), nil, searchContentIn{
				Pattern: new("needle"), Context: 1, IncludeActive: true, ExcludeSystem: tc.exclude,
			})
			require.NoError(t, err)
			require.Len(t, out.Matches, 1)
			assert.Equal(t, []contextMessage{{Ordinal: 0, Role: "user", Content: "typed question"}}, out.Matches[0].ContextBefore)
			assert.Equal(t, tc.after, out.Matches[0].ContextAfter)
		})
	}
}

func TestSearchContentCombinedSystemHint(t *testing.T) {
	for _, automated := range []bool{false, true} {
		ts, d := newTestToolset(t)
		hook := dbtest.UserMsg("example", 2, "BUILDWAIT42")
		hook.IsSystem = true
		msgs := []db.Message{dbtest.UserMsg("example", 0, "build"), dbtest.AsstMsg("example", 1, "running"), hook}
		flag := "include_one_shot"
		if automated {
			msgs = append(msgs, dbtest.UserMsg("example", 3, "status"))
			flag = "include_automated"
		}
		dbtest.SeedSessionWithMessages(t, d, "example", "proj", msgs, func(s *db.Session) {
			s.UserMessageCount = len(msgs) - 2
			s.IsAutomated = automated
			s.EndedAt = new("2024-06-15T10:00:00Z")
		})
		for _, mode := range []string{"substring", "regex"} {
			in := searchContentIn{SessionID: "example", Pattern: new("BUILDWAIT42"), Mode: mode}
			_, out, err := ts.searchContent(t.Context(), nil, in)
			require.NoError(t, err)
			assert.Empty(t, out.Matches)
			if assert.Len(t, out.Hints, 1, flag+" "+mode) {
				assert.Equal(t, "excluded_combined", out.Hints[0].Code)
				assert.Equal(t, map[string]any{flag: true, "exclude_system": false}, out.Hints[0].RetryWith)
			}
			in.Pattern = new("absent")
			_, out, err = ts.searchContent(t.Context(), nil, in)
			require.NoError(t, err)
			assert.Empty(t, out.Hints)
		}
	}
}
