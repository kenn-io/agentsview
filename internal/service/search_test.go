package service_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/servicehttp"
)

// seedSearchSession creates a non-one-shot session with a user message
// whose content is FTS-indexed, so Search can find it by a term.
func seedSearchSession(t *testing.T, d *archivedb.DB, id, project, content string) {
	t.Helper()
	dbtest.SeedSession(t, d, id, project, func(s *db.Session) {
		s.MessageCount = 3
		s.UserMessageCount = 2
	})
	msgs := []db.Message{
		dbtest.UserMsg(id, 0, content),
		dbtest.AsstMsg(id, 1, "understood"),
	}
	require.NoError(t, d.InsertMessages(t.Context(), msgs))
}

func TestDirectBackend_Search_Roundtrip(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	if !d.HasFTS(t.Context()) {
		t.Skip("FTS not available in this build")
	}
	seedSearchSession(t, d, "s1", "proj-a", "the quick brown fox jumped")
	seedSearchSession(t, d, "s2", "proj-b", "lazy dogs sleep")
	be := service.NewDirectBackend(d, nil)

	res, err := be.Search(t.Context(), service.SearchRequest{
		Query: "fox",
		Limit: 10,
	})
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Len(t, res.Results, 1)
	assert.Equal(t, "s1", res.Results[0].SessionID)
	assert.Equal(t, "proj-a", res.Results[0].Project)

	// Project filter restricts results.
	none, err := be.Search(t.Context(), service.SearchRequest{
		Query:   "fox",
		Project: "proj-b",
		Limit:   10,
	})
	require.NoError(t, err)
	assert.Empty(t, none.Results)
}

func TestDirectBackend_Search_MasksSecrets(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	if !d.HasFTS(t.Context()) {
		t.Skip("FTS not available in this build")
	}
	const awsKey = "AKIA" + "7QHWN2DKR4FYPLJM"
	const githubKey = "ghp_" + "R7kQ2mX9vB4nT6wY1zL8cF3hJ5dG0sPaUeIo"
	seedSearchSession(t, d, "s1", "proj-a", "deploy with "+awsKey+" and "+githubKey+" today")
	require.NoError(t, d.RenameSession(t.Context(), "s1", new("use "+awsKey)))
	be := service.NewDirectBackend(d, nil)

	for _, tt := range []struct{ query, want string }{
		{"deploy", "<mark>deploy</mark> with AKIA…PLJM and ghp_…UeIo today"},
		{"today", "deploy with AKIA…PLJM and ghp_…UeIo <mark>today</mark>"},
		{awsKey, "deploy with <mark>AKIA…PLJM</mark> and ghp_…UeIo today"},
		{"ghp", "deploy with AKIA…PLJM and ghp_…UeIo today"},
	} {
		res, err := be.Search(t.Context(), service.SearchRequest{Query: tt.query, Limit: 10})
		require.NoError(t, err)
		require.Len(t, res.Results, 1, tt.query)
		assert.Equal(t, tt.want, res.Results[0].Snippet, tt.query)
		assert.Equal(t, "use AKIA…PLJM", res.Results[0].Name)
	}

	page, err := d.Search(t.Context(), db.SearchFilter{Query: "deploy", Limit: 10, Timezone: "UTC"})
	require.NoError(t, err)
	require.Len(t, page.Results, 1)
	assert.Equal(t, "use "+awsKey, page.Results[0].Name, "the page that the store keeps is unchanged")
}

func TestDirectBackend_Search_MasksAroundHighlights(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	if !d.HasFTS(t.Context()) {
		t.Skip("FTS not available in this build")
	}
	const awsKey = "AKIA" + "7QHWN2DKR4FYPLJM"
	// The first part alone also has the shape of a key.
	const projectKeyEnd = "Hf1YpQ7zWs5T"
	const projectKey = "sk-proj-" + "Xa9Kd03Lm5Qp7Rt2Vw8Zb4Nc6Jy" + "-" + projectKeyEnd
	be := service.NewDirectBackend(d, nil)
	for _, tt := range []struct{ id, content, name, query, want string }{
		{"tag", "literal x<mark>" + awsKey + " here", "", "literal", "<mark>literal</mark> x<mark>AKIA…PLJM here"},
		{"split", "token " + projectKey + " end", "", projectKeyEnd, "token sk-proj-…Ws5T end"},
		{"many", "alpha " + awsKey + " alpha", "", "alpha", "<mark>alpha</mark> AKIA…PLJM <mark>alpha</mark>"},
		{"name", "nothing", "customname " + awsKey, "customname", "customname AKIA…PLJM"},
	} {
		seedSearchSession(t, d, tt.id, "proj-a", tt.content)
		if tt.name != "" {
			require.NoError(t, d.RenameSession(t.Context(), tt.id, &tt.name))
		}
		res, err := be.Search(t.Context(), service.SearchRequest{Query: tt.query, Limit: 10})
		require.NoError(t, err)
		require.Len(t, res.Results, 1, tt.id)
		assert.Equal(t, tt.want, res.Results[0].Snippet, tt.id)
	}
}

func TestDirectBackend_SearchPhraseQuotes(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	if !d.HasFTS(t.Context()) {
		t.Skip("FTS not available in this build")
	}
	seedSearchSession(t, d, "together", "proj", "login pages broke")
	seedSearchSession(t, d, "split", "proj", "login on the page")
	seedSearchSession(t, d, "reverse", "proj", "broke pages login")
	be := service.NewDirectBackend(d, nil)
	for _, query := range []string{`"login page"`, `“login page”`, `«login page»`, `"login “pages” broke"`} {
		sessions, err := be.Search(t.Context(), service.SearchRequest{Query: query, Limit: 10})
		require.NoError(t, err)
		require.Len(t, sessions.Results, 1, query)
		assert.Equal(t, "together", sessions.Results[0].SessionID)
		content, err := be.SearchContent(t.Context(), service.ContentSearchRequest{Pattern: query, Mode: "fts", Limit: 10})
		require.NoError(t, err)
		require.Len(t, content.Matches, 1, query)
		assert.Equal(t, "together", content.Matches[0].SessionID)
	}
}

func TestDirectBackend_SearchContent_MasksSessionName(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	name := "use " + "AKIA" + "7QHWN2DKR4FYPLJM"
	seedSearchSession(t, d, "s1", "proj-a", "the quick brown fox")
	require.NoError(t, d.RenameSession(t.Context(), "s1", &name))
	be := service.NewDirectBackend(d, nil)
	for reveal, want := range map[bool]string{false: "use AKIA…PLJM", true: name} {
		res, err := be.SearchContent(t.Context(), service.ContentSearchRequest{Pattern: "brown", Limit: 10, Reveal: reveal})
		require.NoError(t, err)
		require.Len(t, res.Matches, 1)
		require.NotNil(t, res.Matches[0].DisplayName)
		assert.Equal(t, want, *res.Matches[0].DisplayName)
	}
}

func TestDirectBackend_Search_EmptyQuery(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	be := service.NewDirectBackend(d, nil)

	_, err := be.Search(t.Context(), service.SearchRequest{Query: "   "})
	require.Error(t, err)
	var inputErr *db.SearchInputError
	assert.ErrorAs(t, err, &inputErr,
		"empty query should be a SearchInputError, got %T", err)
}

// A query containing FTS operator characters (a hyphen, a colon) must be
// treated as literal terms rather than 500ing the store, because
// db.PrepareFTSQuery quotes each term.
func TestDirectBackend_Search_PunctuationIsLiteral(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	if !d.HasFTS(t.Context()) {
		t.Skip("FTS not available in this build")
	}
	seedSearchSession(t, d, "s1", "proj", "deploying agentsview-mcp today")
	be := service.NewDirectBackend(d, nil)

	res, err := be.Search(t.Context(), service.SearchRequest{
		Query: "agentsview-mcp",
		Limit: 10,
	})
	require.NoError(t, err)
	require.Len(t, res.Results, 1)
	assert.Equal(t, "s1", res.Results[0].SessionID)
}

func TestHTTPBackend_Search_Roundtrip(t *testing.T) {
	t.Parallel()
	env := newHTTPBackendEnv(t)
	d := env.DB
	if !d.HasFTS(t.Context()) {
		t.Skip("FTS not available in this build")
	}
	seedSearchSession(t, d, "s1", "proj-a", "the quick brown fox jumped")
	svc := env.Backend("", false)

	res, err := svc.Search(t.Context(), service.SearchRequest{
		Query: "fox",
		Limit: 10,
	})
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Len(t, res.Results, 1)
	assert.Equal(t, "s1", res.Results[0].SessionID)
}

// The HTTP backend must forward all search params to the daemon's
// /api/v1/search endpoint with the expected query-key names.
func TestHTTPBackend_Search_SendsParams(t *testing.T) {
	t.Parallel()
	var got url.Values
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			got = r.URL.Query()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"results":[],"next":0}`))
		}))
	t.Cleanup(srv.Close)
	svc := servicehttp.NewHTTPBackend(srv.URL, "", false, "")

	_, err := svc.Search(t.Context(), service.SearchRequest{
		Query: "needle", Project: "proj", Sort: "recency", Cursor: 7, Limit: 5,
	})
	require.NoError(t, err)
	assert.Equal(t, "needle", got.Get("q"))
	assert.Equal(t, "proj", got.Get("project"))
	assert.Equal(t, "recency", got.Get("sort"))
	assert.Equal(t, "7", got.Get("cursor"))
	assert.Equal(t, "5", got.Get("limit"))
}

// A daemon without an FTS index responds 501; the HTTP backend maps that
// to the shared ErrSearchUnavailable sentinel.
func TestHTTPBackend_Search_Unavailable(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotImplemented)
		}))
	t.Cleanup(srv.Close)
	svc := servicehttp.NewHTTPBackend(srv.URL, "", true, "")

	_, err := svc.Search(t.Context(), service.SearchRequest{Query: "fox"})
	require.Error(t, err)
	assert.ErrorIs(t, err, service.ErrSearchUnavailable,
		"501 should map to ErrSearchUnavailable, got %v", err)
}

// The direct backend has no VectorSearcher wired into the test DB, so
// semantic content search must surface db.ErrSemanticUnavailable unwrapped
// (errors.Is must still see through it -- no extra wrapping in between).
func TestDirectBackend_SearchContent_SemanticUnavailable(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	be := service.NewDirectBackend(d, nil)

	_, err := be.SearchContent(t.Context(), service.ContentSearchRequest{
		Pattern: "fox", Mode: "semantic",
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, service.ErrSemanticUnavailable,
		"expected ErrSemanticUnavailable, got %v", err)
}

// A daemon without a VectorSearcher responds 501 to a semantic content
// search; the HTTP backend maps that to the shared ErrSemanticUnavailable
// sentinel, mirroring the ErrSearchUnavailable mapping above.
func TestHTTPBackend_SearchContent_SemanticUnavailable(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotImplemented)
		}))
	t.Cleanup(srv.Close)
	svc := servicehttp.NewHTTPBackend(srv.URL, "", true, "")

	_, err := svc.SearchContent(t.Context(), service.ContentSearchRequest{
		Pattern: "fox", Mode: "semantic",
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, service.ErrSemanticUnavailable,
		"501 should map to ErrSemanticUnavailable, got %v", err)
}
