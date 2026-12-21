package server_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/servicehttp"
)

func TestSearchContentOperationThroughHTTP(t *testing.T) {
	te := setup(t)
	dbtest.SeedSessionWithMessages(t, te.db, "operation", "operations", []db.Message{
		dbtest.UserMsg("operation", 0, "change settings"),
		{SessionID: "operation", Ordinal: 1, Role: "assistant", ToolCalls: []db.ToolCall{{ToolName: "Edit", Category: "Edit", InputJSON: `{"text":"model_reasoning_effort"}`, FilePath: "settings.toml", ObservedOutcome: new("success")}}},
	})
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Host = "127.0.0.1:0"
		te.srv.Handler().ServeHTTP(w, r)
	}))
	t.Cleanup(daemon.Close)
	svc := servicehttp.NewHTTPBackend(daemon.URL, "", false, "")
	req := service.ContentSearchRequest{Pattern: "model_reasoning_effort", Operation: "write", Project: "operations", IncludeOneShot: true}
	res, err := svc.SearchContent(t.Context(), req)
	require.NoError(t, err)
	require.Len(t, res.Matches, 1)
	assert.Equal(t, "settings.toml", res.Matches[0].FilePath)
}
