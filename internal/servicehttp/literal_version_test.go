package servicehttp_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/servicehttp"
)

func TestLiteralSearchVersion(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/version", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"api_version":80}`)
	}))
	defer srv.Close()
	backend := servicehttp.NewHTTPBackend(srv.URL, "", false, "")
	_, err := backend.SearchContent(t.Context(), service.ContentSearchRequest{Pattern: "hello", Mode: "literal"})
	require.ErrorContains(t, err, "API version 80")
}
