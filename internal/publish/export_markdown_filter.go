package publish

import (
	"strings"

	"go.kenn.io/agentsview/internal/db"
)

// Match transcript row classification and block visibility.
func markdownBlockVisible(msg db.Message, seg markdownSegment, hide map[string]bool) bool {
	if exportHookLabel(msg) != "" {
		return !hide["hook"]
	}
	if msg.IsSystem && !msg.IsCompactBoundary {
		return !hide["system"]
	}
	// Attached output is one tool block, whatever markup the file holds.
	if msg.Role == "tool" {
		return !hide["tool"]
	}
	switch seg.Type {
	case markdownSegmentThinking, markdownSegmentTool, markdownSegmentCode:
		return !hide[string(seg.Type)]
	default:
		return !hide[markdownViewRole(msg)] && (seg.Type != markdownSegmentFold || !hide["system"])
	}
}

// Mirror hasVisibleSegments, which gates every other non-user row by Assistant.
func markdownViewRole(msg db.Message) string {
	if msg.Role == "user" {
		return "user"
	}
	return "assistant"
}

// Mirror isSystemMessage before applying the View menu's block checkboxes.
func markdownHiddenRow(msg db.Message) bool {
	if msg.IsCompactBoundary {
		return false
	}
	switch markdownDelegationSubtype(msg) {
	case "skill_invocation", "continuation", "resume", "interrupted", "task_notification", "stop_hook", "peer_message", "hook_success", "hook_additional_context", "hook_cancelled", "stop_hook_summary":
		return false
	}
	return msg.IsSystem || db.IsSystemPrefixed(msg.Content, msg.Role)
}

// Mirror delegationSubtype in frontend/src/lib/utils/messages.ts.
func markdownDelegationSubtype(msg db.Message) string {
	if msg.SourceSubtype != "" && msg.SourceType != "SYSTEM_MESSAGE" {
		return msg.SourceSubtype
	}
	if !msg.IsSystem {
		return msg.SourceSubtype
	}
	content := strings.TrimSpace(msg.Content)
	if strings.HasPrefix(content, "[Message] ") && strings.Contains(content, " sender=") && strings.Contains(content, " content=") {
		return "peer_message"
	}
	return msg.SourceSubtype
}
