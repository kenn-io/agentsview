package mcp

import (
	"encoding/json"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSkillsGuideProfiles(t *testing.T) {
	for _, tc := range []struct {
		profile   Profile
		toolCalls bool
	}{{ProfileFull, true}, {ProfileMemory, false}} {
		t.Run(string(tc.profile), func(t *testing.T) {
			ss, cs := newInMemoryPair(t, newServer(ServeOptions{Profile: tc.profile}))
			t.Cleanup(func() { require.NoError(t, cs.Close()); require.NoError(t, ss.Wait()) })
			assert.Contains(t, cs.InitializeResult().Instructions, "web_url")
			assert.Contains(t, cs.InitializeResult().Instructions, ToolSkills)
			tools, err := cs.ListTools(t.Context(), nil)
			require.NoError(t, err)
			names := map[string]bool{}
			for _, tool := range tools.Tools {
				names[tool.Name] = true
			}
			assert.True(t, names[ToolSkills])
			assert.True(t, names[ToolSearchContent])
			assert.True(t, names[ToolGetMessages])
			assert.Equal(t, tc.toolCalls, names[ToolGetToolCalls])
			list, err := cs.CallTool(t.Context(), callParams(ToolSkills, map[string]any{}))
			require.NoError(t, err)
			require.False(t, list.IsError)
			require.Len(t, list.Content, 1)
			assert.Contains(t, list.Content[0].(*mcp.TextContent).Text, "agentsview-finding-history")
			raw, err := json.Marshal(list.StructuredContent)
			require.NoError(t, err)
			var metadata struct {
				Skills []struct {
					Name    string `json:"name"`
					Summary string `json:"summary"`
				} `json:"skills"`
			}
			require.NoError(t, json.Unmarshal(raw, &metadata))
			require.Len(t, metadata.Skills, 1)
			assert.Equal(t, "agentsview-finding-history", metadata.Skills[0].Name)
			assert.Contains(t, metadata.Skills[0].Summary, "when stuck")
			guide, err := cs.CallTool(t.Context(), callParams(ToolSkills, map[string]any{"name": "agentsview-finding-history"}))
			require.NoError(t, err)
			require.False(t, guide.IsError)
			require.Len(t, guide.Content, 1)
			text := guide.Content[0].(*mcp.TextContent).Text
			assert.Contains(t, text, "# Finding Conversation History")
			assert.Contains(t, text, "hit ordinal as `around`")
			assert.Contains(t, text, "body_cursor")
			assert.Contains(t, text, "`mode: substring`")
			assert.Contains(t, text, "`pattern`")
			assert.NotContains(t, text, "name: agentsview-finding-history")
			assert.NotContains(t, text, "## CLI fallback")
			assert.NotContains(t, text, "Before delegating")
			assert.Contains(t, text, "current-session flags")
			if tc.toolCalls {
				assert.Contains(t, text, "get_tool_calls with session_id")
				assert.Contains(t, text, "result_cursor")
				assert.Contains(t, text, "Several calls can share the same message ordinal")
				assert.Contains(t, text, "match the saved input or result text")
				assert.Contains(t, text, "report the uncertainty")
				assert.Contains(t, text, "later transcript")
				assert.Contains(t, text, "linkage as unverified")
			} else {
				assert.Contains(t, text, "tool results as unread evidence")
				assert.NotContains(t, text, "get_tool_calls")
				assert.NotContains(t, text, "linkage as unverified")
			}
		})
	}
}
