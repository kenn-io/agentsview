package mcp

import (
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/service"
)

func TestLookupFrictionErrorTool(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	dbtest.SeedFrictionRepair(t, d)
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
			require.Len(t, out.Repairs, tc.want)
			if tc.want > 0 {
				assert.Equal(t, "claude:repair", out.Repairs[0].SessionID)
				assert.Equal(t, out.Patterns[0].ErrorKey, out.Repairs[0].ErrorKey)
				assert.Equal(t, 3, out.Repairs[0].RepairOrdinal)
			}
		})
	}
}
