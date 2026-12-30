package parser

import "strings"

// rovoToolCategories maps the Rovo CLI tool names NormalizeToolCategory does
// not already handle; bash, grep, create_file and invoke_subagents resolve
// through the switch. They live in a map because NilAway skips functions
// above 500 control-flow blocks, and the switch is at that limit.
var rovoToolCategories = map[string]string{
	"open_files":            "Read",
	"expand_code_chunks":    "Read",
	"expand_folder":         "Read",
	"find_and_replace_code": "Edit",
	"delete_file":           "Edit",
	"move_file":             "Edit",
	"update_todo":           "Tool",
	"get_skill":             "Tool",
	"ask_user_questions":    "Tool",
	"exit_plan_mode":        "Tool",
}

// NormalizeToolCategory maps a raw tool name to a normalized
// category. Categories: Read, Edit, Write, Bash, Grep, Glob,
// Task, Tool, Other.
func NormalizeToolCategory(rawName string) string {
	switch rawName {
	// Claude Code tools
	case "Read":
		return "Read"
	case "Edit", "MultiEdit", "developer__text_editor":
		return "Edit"
	case "Write", "NotebookEdit":
		return "Write"
	case "Bash", "PowerShell":
		return "Bash"
	case "Grep":
		return "Grep"
	case "Glob":
		return "Glob"
	case "Task", "Agent":
		return "Task"
	case "Skill":
		return "Tool"

	// Codex tools
	case "shell_command", "exec_command",
		"write_stdin", "shell":
		return "Bash"
	case "list_files":
		return "Read"
	case "apply_patch":
		return "Edit"
	case "spawn_agent", "spawn_subagent", "invoke_agent":
		return "Task"

	// Gemini tools
	case "read_file", "read_files", "read_many_files", "list_directory":
		return "Read"
	case "write_file":
		return "Write"
	case "edit_file", "replace":
		return "Edit"
	case "run_command", "run_commands", "execute_command", "run_shell_command", "execute_bash", "execute_cmd", "sys_os_shell":
		return "Bash"
	case "search_files", "grep", "grep_search":
		return "Grep"

	// Kilo (legacy) / RooCode (Cline-family) camelCase tool names.
	// Read-family verbs (appliedDiff → Edit) and list/search share
	// an embedded "content" payload field; kilo_legacy.go and
	// roocode.go strip that field before building InputJSON so the
	// payload stays a clean argument object.
	case "appliedDiff", "searchAndReplace",
		"editedExistingFile", "deleteFile":
		return "Edit"
	case "insertContent":
		return "Write"
	case "readFile", "listFiles", "listCodeDefinitionNames",
		"listFilesTopLevel", "listFilesRecursive":
		return "Read"
	case "searchFiles", "codebaseSearch":
		return "Grep"
	case "writeToFile", "createFile", "newFileCreated":
		return "Write"
	case "executeCommand":
		return "Bash"
	case "useMcpTool", "use_mcp_tool", "search":
		return "Tool"
	case "newTask":
		return "Task"
	case "fetchInstructions", "updateTodoList", "finishTask",
		"switchMode":
		return "Tool"

	// Cline tools (snake_case variants not already covered above:
	// read_file→Read, execute_command→Bash, write_to_file→Write,
	// search_files→Grep, list_files→Read, use_mcp_tool/switch_mode→Tool)
	case "replace_in_file":
		return "Edit"
	case "list_code_definition_names":
		return "Read"
	case "browser_action", "access_mcp_resource",
		"ask_followup_question", "attempt_completion":
		return "Tool"
	case "new_task", "team_spawn_teammate", "team_run_task", "team_task",
		"team_shutdown_teammate":
		return "Task"

	// Antigravity tools
	case "view_file", "read_url_content":
		return "Read"
	case "replace_file_content", "multi_replace_file_content":
		return "Edit"
	case "write_to_file":
		return "Write"
	case "define_subagent", "invoke_subagent", "manage_subagents",
		"send_message", "manage_task":
		return "Task"
	case "ask_permission", "ask_question", "schedule", "search_web",
		"generate_image":
		return "Tool"

	// OpenCode tools (lowercase variants)
	// Note: "grep" is handled above in the Gemini section.
	case "read":
		return "Read"
	case "file_read", "file_read_diff":
		return "Read"
	case "edit":
		return "Edit"
	case "write":
		return "Write"
	case "bash":
		return "Bash"
	case "glob":
		return "Glob"
	case "file_find":
		return "Glob"
	case "code_search":
		return "Grep"
	case "code_comment":
		return "Tool"
	case "task":
		return "Task"

	// Copilot tools
	// Note: "edit_file" (Edit), "shell" (Bash), "grep" (Grep),
	// and "glob" (Glob) are handled in earlier sections.
	case "view":
		return "Read"
	case "report_intent":
		return "Tool"

	// Cursor tools
	case "ApplyPatch":
		return "Edit"
	case "Shell":
		return "Bash"
	case "StrReplace":
		return "Edit"
	case "LS":
		return "Read"
	case "Subagent":
		return "Task"

	// Amp tools (not already covered above)
	// Note: "create_file" is also used by Pi.
	case "create_file":
		return "Write"
	case "look_at":
		return "Read"
	case "undo_edit":
		return "Edit"
	case "finder":
		return "Grep"
	case "read_web_page":
		return "Read"
	case "skill":
		return "Tool"

	// Pi tools (not already covered above)
	// Note: "grep", "run_command", "read_file", "create_file" are handled above.
	case "find":
		return "Read"
	case "str_replace":
		return "Edit"

	// OpenClaw tools
	case "exec":
		return "Bash"
	case "process":
		return "Bash"
	case "browser", "web_search", "web_fetch":
		return "Tool"
	case "image", "canvas", "tts":
		return "Tool"
	case "message", "nodes":
		return "Tool"
	case "sessions_list", "sessions_history",
		"sessions_send", "sessions_spawn":
		return "Task"
	case "subagents", "agents_list", "session_status":
		return "Task"

	// Forge tools
	case "fs_search":
		return "Grep"
	case "patch", "multi_patch", "undo", "remove":
		return "Edit"
	case "fetch":
		return "Read"
	case "todo_write", "todo_read":
		return "Tool"
	case "parallel":
		return "Task"

	// Hermes Agent tools (excluding names already handled above:
	// read_file→Read, write_file→Write, search_files→Grep,
	// edit_file→Edit, run_command/execute_command→Bash,
	// patch→Edit)
	case "terminal":
		return "Bash"
	case "browser_navigate", "browser_snapshot", "browser_click",
		"browser_type", "browser_scroll", "browser_press",
		"browser_back", "browser_close", "browser_vision",
		"browser_console", "browser_get_images",
		// Augure Desktop v3's browser automation step executes commands
		// against a browser session; it is not a shell.
		"browser_exec":
		return "Tool"
	case "vision_analyze":
		return "Read"
	case "delegate_task":
		return "Task"
	case "execute_code":
		return "Bash"
	case "todo", "memory", "session_search", "skill_view",
		"skills_list", "skill_manage", "clarify",
		"text_to_speech", "cronjob":
		return "Tool"

	// Piebald / Piebald-hosted built-in tools (not already covered above).
	case "ReadFile":
		return "Read"
	case "WriteFile":
		return "Write"
	case "EditFile":
		return "Edit"
	case "RunTerminalCommand":
		return "Bash"
	case "LaunchSubagent":
		return "Task"
	case "WebFetch", "WebSearch":
		return "Tool"
	case "TodoWrite", "AskUserQuestion", "ProposePlanToUser":
		return "Tool"

	// Zencoder tools (not already covered above).
	case "subagent__ZencoderSubagent":
		return "Task"
	case "zencoder-rag-mcp__web_search":
		return "Read"

	// Codebuff / Freebuff tools
	// Note: "read_files" (Warp→Read), "list_directory" (Gemini→Read),
	// "write_file" (Gemini→Write), "str_replace" (Pi→Edit),
	// "skill" (Amp→Tool) are handled in earlier sections.
	case "read_subtree", "file-picker":
		return "Read"
	case "suggest_followups", "write_todos", "read_url", "ask_user",
		"render_ui", "gravity_index":
		return "Tool"
	case "run_terminal_command", "basher":
		return "Bash"
	case "code-searcher", "code-reviewer":
		return "Tool"
	case "spawn_agents":
		return "Task"

	// Freebuff Desktop tools (excluding names already handled above:
	// read_files/list_directory->Read, glob->Glob, code_search->Grep,
	// write_file->Write, str_replace->Edit, run_terminal_command->Bash,
	// read_url/write_todos/web_search->Tool).
	case "suggest_prompts", "ask_questions", "register_preview",
		"run_file_change_hooks",
		"preview_open", "preview_status", "preview_close", "preview_click",
		"preview_type", "preview_press", "preview_scroll", "preview_wait",
		"preview_resize", "preview_snapshot", "preview_screenshot",
		"preview_navigate", "preview_evaluate", "preview_logs",
		"preview_set_color_scheme", "preview_recording_start",
		"preview_recording_stop", "browser_check":
		return "Tool"

	// ChatGPT tools
	case "code_interpreter":
		return "Bash"

	// Shelley (exe.dev) tools (excluding names already handled above:
	// bash/shell→Bash, patch→Edit, browser/web_search/web_fetch→Tool,
	// subagent→Task via the default).
	case "keyword_search":
		return "Grep"
	case "read_context_file", "read_image":
		return "Read"
	case "change_dir", "output_iframe", "llm_one_shot",
		"browser_emulate", "browser_network",
		"browser_accessibility", "browser_profile":
		return "Tool"

	// Posit Assistant tools (excluding names already handled above:
	// read→Read, edit→Edit, write→Write, bash→Bash, grep→Grep,
	// skill→Tool, web_search→Tool)
	case "ls", "getConsoleContent":
		return "Read"
	case "runCode", "executeCode":
		return "Bash"
	case "todoWrite", "webfetch", "EnterMode", "ExitMode":
		return "Tool"
	case "explore":
		return "Task"

	// Warp tools (read_files handled in earlier section)
	case "apply_file_diff":
		return "Edit"
	case "search_codebase":
		return "Grep"
	case "call_mcp_tool", "read_mcp_resource":
		return "Tool"
	case "suggest_plan", "suggest_create_plan":
		return "Tool"
	case "write_to_long_running_shell_command":
		return "Bash"
	case "read_shell_command_output":
		return "Read"
	case "use_computer":
		return "Tool"

	// Poolside tools (only tools not already covered above)
	case "todo_action", "switch_mode", "question", "exit":
		return "Tool"
	case "shell_kill", "shell_status", "shell_tail":
		return "Bash"

	// Charm Crush tools (only tools not already covered above:
	// bash→Bash, view→Read, edit→Edit, write→Write)
	case "todos":
		return "Tool"

	// fx tools (only names not already handled above).
	case "grep_files":
		return "Grep"
	case "glob_files":
		return "Glob"
	case "vision", "read_tool_result":
		return "Read"
	case "capability_search", "install_skill", "mcp_select_tool", "mcp_features", "ask_user_question":
		return "Tool"

	default:
		if category, ok := rovoToolCategories[rawName]; ok {
			return category
		}
		// MCP tools may carry a server prefix (e.g.
		// "Zencoder_subagent__ZencoderSubagent") or use
		// spawn_subagent naming ("mcp__zen_subagents__spawn_subagent").
		if strings.Contains(rawName, "subagent") {
			return "Task"
		}
		return "Other"
	}
}
