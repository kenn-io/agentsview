package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/searchdb"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/servicehttp"
)

func TestPrepareFTSQuery(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{name: "single word quoted", raw: "login", want: `"login"`},
		{name: "multi-word AND of quoted terms", raw: "fix bug", want: `"fix" "bug"`},
		{name: "three words AND", raw: "a b c", want: `"a" "b" "c"`},
		{name: "single hyphen token quoted literal", raw: "error-401", want: `"error-401"`},
		{name: "single colon token quoted literal", raw: "status:500", want: `"status:500"`},
		{name: "embedded quote doubled", raw: `say"hi`, want: `"say""hi"`},
		{name: "exact phrase via leading quote passthrough", raw: `"fix bug"`, want: `"fix bug"`},
		{name: "empty string unchanged", raw: "", want: ""},
		{name: "whitespace only trimmed to empty", raw: "   ", want: ""},
		{name: "leading and trailing space trimmed", raw: "  login  ", want: `"login"`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, prepareFTSQuery(tt.raw))
		})
	}
}

// searchSpy captures the SearchFilter passed to Search.
type searchSpy struct {
	archivedb.Store
	filter db.SearchFilter
}

func (s *searchSpy) HasFTS(ctx context.Context) bool { return true }

func (s *searchSpy) Search(
	_ context.Context, f db.SearchFilter,
) (searchdb.SearchPage, error) {
	s.filter = f
	return searchdb.SearchPage{}, nil
}

func TestHandleSearchSortParam(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		query    string
		wantSort string
	}{
		{"recency", "q=hello&sort=recency", "recency"},
		{"relevance explicit", "q=hello&sort=relevance", "relevance"},
		{"default", "q=hello", "relevance"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			spy := &searchSpy{}
			srv := &Server{
				cfg:      config.Config{Host: "127.0.0.1"},
				db:       spy,
				sessions: service.NewReadOnlyBackend(spy),
				mux:      http.NewServeMux(),
			}
			srv.routes()
			req := httptest.NewRequestWithContext(t.Context(),
				http.MethodGet,
				"/api/v1/search?"+tt.query, nil,
			)
			w := httptest.NewRecorder()
			srv.mux.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
			assert.Equal(t, tt.wantSort, spy.filter.Sort)
		})
	}
}

func TestHandleSearchLimitParam(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		queryVal string
		want     int
	}{
		{"DefaultLimit", "", searchdb.DefaultSearchLimit},
		{"ExplicitLimit", "limit=10", 10},
		{"ZeroLimit", "limit=0", searchdb.DefaultSearchLimit},
		{"LargeLimit", "limit=1000", searchdb.MaxSearchLimit},
		{"ExactMax", fmt.Sprintf("limit=%d", searchdb.MaxSearchLimit), searchdb.MaxSearchLimit},
		{"JustOver", fmt.Sprintf("limit=%d", searchdb.MaxSearchLimit+1), searchdb.MaxSearchLimit},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			spy := &searchSpy{}
			srv := &Server{
				cfg: config.Config{Host: "127.0.0.1"}, db: spy,
				sessions: service.NewReadOnlyBackend(spy), mux: http.NewServeMux(),
			}
			srv.routes()
			w := httptest.NewRecorder()
			srv.mux.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(),
				http.MethodGet, "/api/v1/search?q=common&"+tt.queryVal, nil))
			require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
			assert.Equal(t, tt.want, spy.filter.Limit)
		})
	}
}

func TestSearchDateRangeHTTPTransport(t *testing.T) {
	t.Parallel()
	spy := &searchSpy{}
	srv := &Server{
		cfg: config.Config{Host: "127.0.0.1"}, db: spy,
		sessions: service.NewReadOnlyBackend(spy), mux: http.NewServeMux(),
	}
	srv.routes()
	httpServer := httptest.NewServer(srv.mux)
	t.Cleanup(httpServer.Close)
	client := servicehttp.NewHTTPBackendForServer(httpServer.URL, "", servicehttp.HTTPServerCapabilities{APIVersion: APIVersion})
	_, err := client.Search(t.Context(), service.SearchRequest{
		Query: "hello", DateFrom: "2024-06-01", DateTo: "2024-06-02",
		Timezone: "America/Los_Angeles",
	})
	require.NoError(t, err)
	assert.Equal(t, "2024-06-01", spy.filter.DateFrom)
	assert.Equal(t, "2024-06-02", spy.filter.DateTo)
	assert.Equal(t, "America/Los_Angeles", spy.filter.Timezone)
}

func TestSearchRejectsInvalidDateRange(t *testing.T) {
	spy := &searchSpy{}
	srv := &Server{
		cfg: config.Config{Host: "127.0.0.1"}, db: spy,
		sessions: service.NewReadOnlyBackend(spy), mux: http.NewServeMux(),
	}
	srv.routes()
	for _, tc := range []struct {
		name, params, message string
	}{
		{"reversed", "date_from=2024-06-03&date_to=2024-06-01", "date_from must not be after date_to"},
		{"malformed from", "date_from=not-a-date", "date"},
		{"malformed to", "date_to=2024-02-30", "date"},
		{"unknown timezone", "timezone=Fake%2FZone", "invalid timezone: Fake/Zone"},
		{"server timezone", "timezone=Local", "invalid timezone: Local"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search?q=hello&"+tc.params, nil)
			srv.mux.ServeHTTP(w, req)
			assert.Equal(t, http.StatusBadRequest, w.Code, "%s", w.Body.String())
			assert.Contains(t, w.Body.String(), tc.message)
		})
	}
}
