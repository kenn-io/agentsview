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

The server selects the archive at startup. Search covers messages, thinking,
tool inputs and tool results without a field or role selector, so check each
hit's location. get_messages reads message text only and omits separate
thinking and tool payloads. Adjacent dialogue does not verify a matching
payload.

Some agents save tool output as its own user or assistant message with no tool
call, and hits on it also report tool_result. For each tool_result hit, first read its ordinal
with get_messages. Cite that message only if it has no has_tool_use flag and
contains the match. A flagged message can show the command, not its output.

Attached files, and shell output some agents save under the tool role, report
message. For a message hit whose role is outside the default user and
assistant roles, include the hit role in the get_messages roles array when it
is eligible (for example, tool). Verify that the returned ordinal contains
the match before citing it. If the matching message cannot be read, disclose
the gap.

Pass a returned transcript_revision as expected_revision to get_messages with
the full session ID. Consume each body_cursor before advancing next_from. To
continue, keep session_id and omit around, before, after, from, direction and
roles. Restart on source_changed. If a truncated body has no usable cursor,
raise max_chars_per_message within its limit or disclose the unread remainder.
`

const mcpToolCalls = `
For tool_input hits and other tool_result hits, use get_tool_calls with session_id and
include_results: true to inspect saved, masked inputs and results. Set limit
above 1 to read more than one call per page, and follow next_cursor until a
page passes the hit's message ordinal. Follow each result_cursor for truncated
results or events, and restart from get_tool_calls on source_changed.

The first read and each next_cursor page return the current saved payloads.
They take no expected_revision, so a payload can come from a later transcript
than the search. Treat available payloads as current evidence. When combining
them with revision-bound dialogue, report their revision linkage as unverified.

Several calls can share the same message ordinal. Inspect all calls at that
ordinal and match the saved input or result text. If the matching call cannot be
distinguished, report the uncertainty. Cite only payload text actually found.
Inputs can be truncated, and this tool returns no thinking. Disclose unread or
unavailable evidence.
`

const mcpMemoryLimit = `
Report matching thinking, tool inputs and other tool results as unread evidence
in this profile.
`
