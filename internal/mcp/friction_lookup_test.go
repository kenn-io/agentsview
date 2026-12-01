package mcp

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/servicehttp"
)

func TestLookupFrictionErrorTool(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	dbtest.SeedFrictionError(t, d)
	st, ct := newInMemoryPair(t, newServer(ServeOptions{Service: service.NewDirectBackend(d, nil)}))
	defer func() {
		require.NoError(t, ct.Close())
		require.NoError(t, st.Wait())
	}()
	list, err := ct.ListTools(t.Context(), nil)
	require.NoError(t, err)
	listed := false
	for _, tool := range list.Tools {
		if tool.Name == ToolLookupFrictionError {
			listed = true
			require.NotNil(t, tool.Annotations)
			assert.True(t, tool.Annotations.ReadOnlyHint)
		}
	}
	require.True(t, listed)

	for _, tc := range []struct {
		name  string
		args  map[string]any
		want  int
		fails bool
	}{
		{"found", map[string]any{"text": "TS2322", "tool": "Bash", "limit": 1}, 1, false},
		{"no match", map[string]any{"text": "TS2322", "tool": "Edit"}, 0, false},
		{"missing text", map[string]any{}, 0, true},
		{"truecolor only", map[string]any{"text": "\x1b[38:2::1:2:3m"}, 0, true},
		{"blank text", map[string]any{"text": "  "}, 0, true},
		{"large limit", map[string]any{"text": "TS2322", "limit": 101}, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := ct.CallTool(t.Context(), callParams(ToolLookupFrictionError, tc.args))
			require.NoError(t, err)
			require.Equal(t, tc.fails, res.IsError)
			if tc.fails {
				return
			}
			b, err := json.Marshal(res.StructuredContent)
			require.NoError(t, err)
			var out db.FrictionLookupResult
			require.NoError(t, json.Unmarshal(b, &out))
			require.Len(t, out.Patterns, tc.want)
			require.Len(t, out.Occurrences, tc.want)
			if tc.want > 0 {
				assert.Equal(t, "claude:compiler-error", out.Occurrences[0].SessionID)
				assert.Equal(t, out.Patterns[0].ErrorKey, out.Occurrences[0].ErrorKey)
				assert.Equal(t, 1, out.Occurrences[0].FailingOrdinal)
			}
		})
	}
}

func TestRemoteFrictionLookupCatalog(t *testing.T) {
	for _, version := range []int{35, 36} {
		t.Run(strconv.Itoa(version), func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/api/v1/friction/lookup", r.URL.Path)
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, `{"patterns":[],"occurrences":[]}`)
			}))
			t.Cleanup(ts.Close)
			svc := servicehttp.NewHTTPBackendForServer(ts.URL, "", servicehttp.HTTPServerCapabilities{APIVersion: version, FrictionReadable: true})
			st, ct := newInMemoryPair(t, newServer(ServeOptions{Service: svc}))
			t.Cleanup(func() { require.NoError(t, ct.Close()); require.NoError(t, st.Wait()) })
			list, err := ct.ListTools(t.Context(), nil)
			require.NoError(t, err)
			names := map[string]bool{}
			for _, tool := range list.Tools {
				names[tool.Name] = true
			}
			assert.True(t, names[ToolGetFrictionDigest])
			assert.True(t, names[ToolListFrictionPatterns])
			assert.Equal(t, version >= 36, names[ToolLookupFrictionError])
			if version >= 36 {
				result, err := ct.CallTool(t.Context(), callParams(ToolLookupFrictionError, map[string]any{"text": "TS2322"}))
				require.NoError(t, err)
				assert.False(t, result.IsError)
			}
		})
	}
}
