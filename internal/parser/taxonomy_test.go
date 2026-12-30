package parser_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/agentsview/internal/parser"
)

func TestNormalizeToolCategory(t *testing.T) {
	tests := []struct {
		toolName string
		want     string
	}{
		// Claude Code tools
		{"Read", "Read"},
		{"Edit", "Edit"},
		{"Write", "Write"},
		{"NotebookEdit", "Write"},
		{"MultiEdit", "Edit"},
		{"developer__text_editor", "Edit"},
		{"Bash", "Bash"},
		{"PowerShell", "Bash"},
		{"sys_os_shell", "Bash"},
		{"invoke_agent", "Task"},
		{"Grep", "Grep"},
		{"Glob", "Glob"},
		{"Task", "Task"},
		{"Agent", "Task"},
		{"Skill", "Tool"},

		// Codex tools
		{"shell_command", "Bash"},
		{"exec_command", "Bash"},
		{"list_files", "Read"},
		{"apply_patch", "Edit"},
		{"write_stdin", "Bash"},
		{"shell", "Bash"},
		{"spawn_agent", "Task"},
		{"spawn_subagent", "Task"},

		// Gemini tools
		{"read_file", "Read"},
		{"read_many_files", "Read"},
		{"write_file", "Write"},
		{"edit_file", "Edit"},
		{"replace", "Edit"},
		{"list_directory", "Read"},
		{"run_command", "Bash"},
		{"execute_command", "Bash"},
		{"run_shell_command", "Bash"},
		{"search_files", "Grep"},
		{"grep", "Grep"},
		{"grep_search", "Grep"},

		// OpenCode tools (lowercase)
		// "grep" already tested above in Gemini section.
		{"read", "Read"},
		{"edit", "Edit"},
		{"write", "Write"},
		{"bash", "Bash"},
		{"glob", "Glob"},
		{"task", "Task"},

		// Kilo (legacy) / RooCode (Cline-family) camelCase tool names.
		{"appliedDiff", "Edit"},
		{"editedExistingFile", "Edit"},
		{"deleteFile", "Edit"},
		{"searchFiles", "Grep"},
		{"codebaseSearch", "Grep"},
		{"writeToFile", "Write"},
		{"newFileCreated", "Write"},
		{"executeCommand", "Bash"},
		{"newTask", "Task"},
		{"updateTodoList", "Tool"},
		{"finishTask", "Tool"},
		{"switchMode", "Tool"},

		// Cline tools
		{"replace_in_file", "Edit"},
		{"list_code_definition_names", "Read"},
		{"read_files", "Read"},
		{"browser_action", "Tool"},
		{"access_mcp_resource", "Tool"},
		{"ask_followup_question", "Tool"},
		{"attempt_completion", "Tool"},
		{"new_task", "Task"},
		{"team_spawn_teammate", "Task"},
		{"team_run_task", "Task"},
		{"team_task", "Task"},
		{"team_shutdown_teammate", "Task"},

		// Amp tools
		{"create_file", "Write"},
		{"look_at", "Read"},
		{"undo_edit", "Edit"},
		{"finder", "Grep"},
		{"read_web_page", "Read"},
		{"skill", "Tool"},

		// Pi tools
		{"str_replace", "Edit"},
		{"find", "Read"},

		// Copilot tools
		{"view", "Read"},
		{"report_intent", "Tool"},

		// Cursor tools
		{"ApplyPatch", "Edit"},

		// Piebald / Zencoder-style built-in tools
		{"ReadFile", "Read"},
		{"WriteFile", "Write"},
		{"EditFile", "Edit"},
		{"RunTerminalCommand", "Bash"},
		{"LaunchSubagent", "Task"},
		{"Subagent", "Task"},
		{"WebFetch", "Tool"},
		{"WebSearch", "Tool"},
		{"TodoWrite", "Tool"},
		{"AskUserQuestion", "Tool"},
		{"ProposePlanToUser", "Tool"},

		// Zencoder tools (not already covered above).
		{"subagent__ZencoderSubagent", "Task"},
		{"zencoder-rag-mcp__web_search", "Read"},
		// Zencoder MCP-prefixed subagent variants
		{"Zencoder_subagent__ZencoderSubagent", "Task"},
		{"mcp__zen_subagents__spawn_subagent", "Task"},

		// Forge tools
		{"fs_search", "Grep"},
		{"patch", "Edit"},
		{"multi_patch", "Edit"},
		{"undo", "Edit"},
		{"remove", "Edit"},
		{"fetch", "Read"},
		{"todo_write", "Tool"},
		{"todo_read", "Tool"},
		{"parallel", "Task"},

		// RooCode tools
		{"readFile", "Read"},
		{"writeToFile", "Write"},
		{"insertContent", "Write"},
		{"searchAndReplace", "Edit"},
		{"appliedDiff", "Edit"},
		{"listFiles", "Read"},
		{"listFilesTopLevel", "Read"},
		{"listFilesRecursive", "Read"},
		{"listCodeDefinitionNames", "Read"},
		{"searchFiles", "Grep"},
		{"newTask", "Task"},
		{"skill", "Tool"},
		{"search", "Tool"},

		// Charm Crush tools
		// bash, view, edit, and write are covered in earlier sections.
		{"todos", "Tool"},

		{"glob_files", "Glob"},
		{"grep_files", "Grep"},
		{"vision", "Read"},
		{"read_tool_result", "Read"},
		{"capability_search", "Tool"},
		{"install_skill", "Tool"},
		{"mcp_select_tool", "Tool"},
		{"mcp_features", "Tool"},
		{"ask_user_question", "Tool"},

		// Rovo CLI tools
		{"open_files", "Read"},
		{"expand_code_chunks", "Read"},
		{"expand_folder", "Read"},
		{"find_and_replace_code", "Edit"},
		{"delete_file", "Edit"},
		{"move_file", "Edit"},
		{"update_todo", "Tool"},
		{"get_skill", "Tool"},
		{"ask_user_questions", "Tool"},
		{"exit_plan_mode", "Tool"},

		// Unknown
		{"view_image", "Other"},
		{"update_plan", "Other"},
		{"list_mcp_resources", "Other"},
		{"EnterPlanMode", "Other"},
		{"ExitPlanMode", "Other"},
		{"", "Other"},
		{"some_random_tool", "Other"},
	}

	for _, tt := range tests {
		testName := tt.toolName
		if testName == "" {
			testName = "empty_string"
		}
		t.Run(testName, func(t *testing.T) {
			got := parser.NormalizeToolCategory(tt.toolName)
			assert.Equal(t, tt.want, got,
				"NormalizeToolCategory(%q)", tt.toolName)
		})
	}
}
