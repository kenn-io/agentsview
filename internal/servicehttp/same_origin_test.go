package servicehttp

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/service"
)

func TestSameOriginStatusErrorKeepsIdentity(t *testing.T) {
	t.Setenv("AGENTSVIEW_SIGNING_URL", "")
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"error":"private-response"}`))
	}))
	t.Cleanup(hub.Close)
	svc := NewHTTPBackend(hub.URL+"/private-path", "", false, "", WithSameOrigin())
	_, err := svc.List(t.Context(), service.ListFilter{Limit: 1})
	require.Error(t, err)
	assert.Equal(t, "GET request: HTTP 409", err.Error())
	status, message, ok := HTTPErrorDetails(err)
	require.True(t, ok)
	assert.Equal(t, http.StatusConflict, status)
	assert.Equal(t, "private-response", message)
	assert.True(t, IsRequestRejected(err))
}
