package server_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/servicehttp"
)

func TestSearchContentOperationThroughHTTP(t *testing.T) {
	te := setup(t)
	dbtest.SeedOperationFilters(t, te.db)
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Host = "127.0.0.1:0"
		te.srv.Handler().ServeHTTP(w, r)
	}))
	t.Cleanup(daemon.Close)
	svc := servicehttp.NewHTTPBackend(daemon.URL, "", false, "")
	req := service.ContentSearchRequest{Pattern: "model_reasoning_effort", Operation: "write", Project: "operations", IncludeOneShot: true}
	res, err := svc.SearchContent(t.Context(), req)
	require.NoError(t, err)
	require.Len(t, res.Matches, 2)
	for _, m := range res.Matches {
		assert.Equal(t, map[string]string{"Edit": "file2.toml", "apply_patch": "file3.toml"}[m.ToolName], m.FilePath)
		assert.Equal(t, "success", m.Outcome)
	}
	req.FailedOnly = true
	_, err = svc.SearchContent(t.Context(), req)
	require.ErrorContains(t, err, "HTTP 400")
	require.ErrorContains(t, err, "--operation matches tool input")
}
