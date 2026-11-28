package skills

import (
	"bytes"
	"fmt"
)

// MCPGuide renders the embedded workflow for the active MCP profile.
func MCPGuide(full bool) (string, error) {
	var out bytes.Buffer
	if err := tmpl.ExecuteTemplate(&out, "finding-history.md.tmpl", templateData{DirectMCP: true}); err != nil {
		return "", fmt.Errorf("skills: render MCP guide: %w", err)
	}
	out.WriteString(mcpSourceReads)
	if full {
		out.WriteString(mcpToolCalls)
	} else {
		out.WriteString(mcpMemoryLimit)
	}
	return out.String(), nil
}

const mcpSourceReads = `
## Reading MCP search results

The server selects the archive at startup. Use the registered tool leaf names;
client-specific prefixes come from the host. Search covers messages, thinking,
tool inputs and results. It has no field or role selector: inspect each hit's
location. get_messages reads message text, not separate thinking or tool payloads.
Adjacent dialogue does not verify a matching payload.

Pass a returned transcript_revision as expected_revision to get_messages with
the full session ID.
Consume each body_cursor before advancing next_from. For continuation retain
session_id and omit around, before, after, from, direction and roles. Restart on
source_changed. If a truncated body has no usable cursor, increase
max_chars_per_message within its limit or disclose the unread remainder.
`

const mcpToolCalls = `
For tool_input or tool_result hits, use get_tool_calls with session_id and
include_results: true to inspect saved, masked inputs and results. Several calls can share the same message ordinal. Inspect all calls at that
ordinal and match the saved input or result text. If the matching call cannot be
distinguished, report the uncertainty. Cite only payload text actually found. Follow
next_cursor for calls and each result_cursor for truncated results or events;
restart if the source changed. Inputs can be truncated and thinking is not
available through this tool. Disclose unread or unavailable evidence.
`

const mcpMemoryLimit = `
Report matching thinking, tool inputs and tool results as unread evidence in this
profile. Corroborate user decisions in direct conversation.
`
