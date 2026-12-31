package mcp

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/servicehttp"
)

func TestServer_SearchContentToolFilters(t *testing.T) {
	for _, tc := range []struct {
		name      string
		version   int
		args      map[string]any
		query     map[string]string
		match     string
		operation bool
	}{
		{"failed", service.ToolSearchFilterAPIVersion, map[string]any{"pattern": "TS2322", "failed": true, "tool": "Bash", "include_active": true}, map[string]string{"failed_only": "true", "tool": "Bash"}, `{"session_id":"s1","agent":"claude","location":"tool_result","role":"assistant","ordinal":1,"timestamp":"2024-06-15T10:00:00Z","snippet":"error TS2322","ordinal_range":[1,1]}`, false},
		{"operation", service.OperationSearchFilterAPIVersion, map[string]any{"pattern": "TS2322", "operation": "write", "include_active": true}, map[string]string{"operation": "write"}, `{"session_id":"s1","agent":"claude","location":"tool_input","role":"assistant","ordinal":1,"timestamp":"2024-06-15T10:00:00Z","tool_name":"Edit","file_path":"file.txt","outcome":"success","snippet":"error TS2322","ordinal_range":[1,1]}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var searches int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v1/version":
					_, _ = fmt.Fprintf(w, `{"api_version":%d,"data_version":1}`, tc.version)
				case "/api/v1/search/content":
					searches++
					for key, value := range tc.query {
						assert.Equal(t, value, r.URL.Query().Get(key))
					}
					_, _ = fmt.Fprintf(w, `{"matches":[%s]}`, tc.match)
				default:
					_, _ = w.Write([]byte(`{"sessions":[]}`))
				}
			}))
			defer server.Close()
			srv := newServer(ServeOptions{Service: servicehttp.NewHTTPBackend(server.URL, "", false, ""), Now: func() time.Time { return fixedNow }})
			st, ct := newInMemoryPair(t, srv)
			defer func() { require.NoError(t, ct.Close()); require.NoError(t, st.Wait()) }()
			result, err := ct.CallTool(t.Context(), callParams(ToolSearchContent, tc.args))
			require.NoError(t, err)
			require.False(t, result.IsError)
			var out searchContentOut
			raw, err := json.Marshal(result.StructuredContent)
			require.NoError(t, err)
			require.NoError(t, json.Unmarshal(raw, &out))
			require.Len(t, out.Matches, 1)
			assert.Equal(t, 1, searches)
			if tc.operation {
				assert.Equal(t, "file.txt", out.Matches[0].FilePath)
				assert.Equal(t, "Edit", out.Matches[0].ToolName)
				assert.Equal(t, "success", out.Matches[0].Outcome)
			}
		})
	}
}
