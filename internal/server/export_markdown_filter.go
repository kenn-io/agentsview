package server

import "go.kenn.io/agentsview/internal/db"

// Match transcript row classification and block visibility.
func markdownBlockVisible(msg db.Message, seg markdownSegment, hide map[string]bool) bool {
	if exportHookLabel(msg) != "" {
		return !hide["hook"]
	}
	if msg.IsSystem && !msg.IsCompactBoundary {
		return !hide["system"]
	}
	switch seg.Type {
	case markdownSegmentThinking, markdownSegmentTool, markdownSegmentCode:
		return !hide[string(seg.Type)]
	default:
		return !hide[msg.Role]
	}
}

// Mirror isSystemMessage before applying the View menu's block checkboxes.
func markdownHiddenRow(msg db.Message) bool {
	if msg.IsCompactBoundary {
		return false
	}
	switch msg.SourceSubtype {
	case "skill_invocation", "continuation", "resume", "interrupted", "task_notification", "stop_hook", "peer_message", "hook_success", "hook_additional_context", "hook_cancelled", "stop_hook_summary":
		return false
	}
	return msg.IsSystem || db.IsSystemPrefixed(msg.Content, msg.Role)
}
