package mcp

import (
	"encoding/json"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/mcpskills"

	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/service"
)

func TestSkillsGuideProfiles(t *testing.T) {
	for _, tc := range []struct {
		profile Profile
		marker  string
		absent  string
	}{{ProfileFull, "get_tool_calls", "tool results as unread evidence"}, {ProfileMemory, "tool results as unread evidence", "get_tool_calls"}} {
		t.Run(string(tc.profile), func(t *testing.T) {
			d := dbtest.OpenTestDB(t)
			ss, cs := newInMemoryPair(t, newServer(ServeOptions{Service: service.NewDirectBackend(d, nil), Profile: tc.profile}))
			t.Cleanup(func() { require.NoError(t, cs.Close()); require.NoError(t, ss.Wait()) })
			catalog, err := cs.ListTools(t.Context(), nil)
			require.NoError(t, err)
			var names []string
			for _, tool := range catalog.Tools {
				names = append(names, tool.Name)
			}
			assert.Contains(t, names, "agentsview_skills")
			assert.NotContains(t, names, "agentsview.skills")
			list, err := cs.CallTool(t.Context(), callParams("agentsview_skills", map[string]any{}))
			require.NoError(t, err)
			require.False(t, list.IsError)
			raw, err := json.Marshal(list.StructuredContent)
			require.NoError(t, err)
			var metadata mcpskills.Output
			require.NoError(t, json.Unmarshal(raw, &metadata))
			require.Len(t, metadata.Skills, 1)
			assert.Equal(t, "agentsview-finding-history", metadata.Skills[0].Name)
			guide, err := cs.CallTool(t.Context(), callParams(ToolSkills, map[string]any{"name": "agentsview-finding-history"}))
			require.NoError(t, err)
			require.False(t, guide.IsError)
			require.Len(t, guide.Content, 1)
			text := guide.Content[0].(*mcp.TextContent).Text
			assert.Contains(t, text, tc.marker)
			assert.NotContains(t, text, tc.absent)
		})
	}
}
