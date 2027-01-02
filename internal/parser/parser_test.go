package parser

import (
	"image/color"
	"runtime"
	"testing"
	"time"

	"github.com/tidwall/gjson"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestGetProjectName(t *testing.T) {
	tests := []struct {
		name string
		dir  string
		want string
	}{
		{"simple name", "my-project", "my_project"},
		{
			"encoded path with code",
			"-Users-alice-code-my-app", "my_app",
		},
		{
			"encoded path with projects",
			"-Users-alice-projects-api-server", "api_server",
		},
		{
			"encoded path with repos",
			"-home-user-repos-frontend", "frontend",
		},
		{
			"encoded path without marker",
			"-Users-alice", "alice",
		},
		{"empty", "", ""},
		{"no prefix", "plain_name", "plain_name"},
		{
			"with src marker",
			"-Users-alice-src-my-lib", "my_lib",
		},
		{
			"multi-word after marker",
			"-Users-alice-code-my-cool-project", "my_cool_project",
		},
		{
			"deeply nested",
			"-Users-alice-code-org-team-repo", "org_team_repo",
		},
		{
			"unicode components",
			"-Users-alice-code-café-app", "café_app",
		},
		{
			"trailing dash",
			"-Users-alice-code-myapp-", "myapp_",
		},
		{
			"double dashes",
			"-Users-alice-code--my-app", "_my_app",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := GetProjectName(tt.dir)
			assert.Equalf(t, tt.want, got, "GetProjectName(%q)", tt.dir)
		})
	}
}

func TestExtractProjectFromCwd(t *testing.T) {
	tests := []struct {
		cwd  string
		want string
	}{
		{cwd: "/Users/alice/code/my-app", want: "my_app"},
		{cwd: "/home/user/projects/api-server", want: "api_server"},
		{cwd: ""},
		{cwd: "/"},
		{cwd: "."},
		{cwd: ".."},
	}

	// Windows drive-letter paths are normalized cross-platform.
	tests = append(tests, []struct{ cwd, want string }{
		{cwd: `C:\Users\me\my-app`, want: "my_app"},
		{cwd: `D:\projects\frontend`, want: "frontend"},
	}...)
	// Mixed path: on Windows filepath treats \ as separator,
	// on POSIX it is a literal filename character.
	if runtime.GOOS == "windows" {
		tests = append(tests, struct{ cwd, want string }{
			cwd: `/mixed\path/to\project`, want: "project",
		})
	} else {
		tests = append(tests, struct{ cwd, want string }{
			cwd: `/mixed\path/to\project`,
		})
	}

	for _, tt := range tests {
		t.Run(tt.cwd, func(t *testing.T) {
			got := ExtractProjectFromCwd(tt.cwd)
			assert.Equalf(t, tt.want, got, "ExtractProjectFromCwd(%q)", tt.cwd)
		})
	}
}

func TestNeedsProjectReparse(t *testing.T) {
	tests := []struct {
		project string
		want    bool
	}{
		{"my_project", false},
		{"_Users_alice_code_app", true},
		{"_home_user_project", true},
		{"_private_var_folders", true},
		{"good_project_var_folders_ok", true},
		{"good_project", false},
		{"_var_folders_xx_temp", true},
		{"_private_tmp_build", true},
		{"_tmp_workspace", true},
		{"roborev_ci_28293_3831737461", true},
		{"normal_var_project", false},
	}

	for _, tt := range tests {
		t.Run(tt.project, func(t *testing.T) {
			got := NeedsProjectReparse(tt.project)
			assert.Equalf(t, tt.want, got, "NeedsProjectReparse(%q)", tt.project)
		})
	}
}

func TestExtractTextContent_AmpSkillNameExtraction(t *testing.T) {
	t.Parallel()
	result := gjson.Parse(
		`[{"type":"tool_use","id":"toolu_amp_skill","name":"skill","input":{"name":"walkthrough"}}]`,
	)

	text, _, _, hasThinking, hasToolUse, toolCalls, toolResults := ExtractTextContent(t.Context(), result)

	require.Equal(t, "[Skill: walkthrough]", text, "text")
	require.False(t, hasThinking, "hasThinking")
	require.True(t, hasToolUse, "hasToolUse")
	require.Empty(t, toolResults, "toolResults")
	require.Len(t, toolCalls, 1, "toolCalls")

	got := toolCalls[0]
	assert.Equal(t, "toolu_amp_skill", got.ToolUseID, "ToolUseID")
	assert.Equal(t, "skill", got.ToolName, "ToolName")
	assert.Equal(t, "Tool", got.Category, "Category")
	assert.Equal(t, "walkthrough", got.SkillName, "SkillName")
	assert.Equal(t, `{"name":"walkthrough"}`, got.InputJSON, "InputJSON")
}

func TestExtractToolResults(t *testing.T) {
	tests := []struct {
		name        string
		json        string
		wantResults []ParsedToolResult
	}{
		{
			"no tool_result blocks",
			`[{"type":"text","text":"hello"}]`,
			nil,
		},
		{
			"single tool_result",
			`[{"type":"tool_result","tool_use_id":"toolu_123","content":"file contents here"}]`,
			[]ParsedToolResult{{ToolUseID: "toolu_123", ContentLength: 18, ContentRaw: `"file contents here"`}},
		},
		{
			"tool_result with array content",
			`[{"type":"tool_result","tool_use_id":"toolu_456","content":[{"type":"text","text":"output data"}]}]`,
			[]ParsedToolResult{{ToolUseID: "toolu_456", ContentLength: 11, ContentRaw: `[{"type":"text","text":"output data"}]`}},
		},
		{
			"multiple tool_results",
			`[{"type":"tool_result","tool_use_id":"toolu_1","content":"abc"},{"type":"tool_result","tool_use_id":"toolu_2","content":"defgh"}]`,
			[]ParsedToolResult{
				{ToolUseID: "toolu_1", ContentLength: 3, ContentRaw: `"abc"`},
				{ToolUseID: "toolu_2", ContentLength: 5, ContentRaw: `"defgh"`},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := gjson.Parse(tt.json)
			_, _, _, _, _, _, trs := ExtractTextContent(t.Context(), result)
			require.Len(t, trs, len(tt.wantResults), "tool_results count")
			for i := range tt.wantResults {
				assert.Equalf(t, tt.wantResults[i].ToolUseID, trs[i].ToolUseID,
					"[%d].ToolUseID", i)
				assert.Equalf(t, tt.wantResults[i].ContentLength, trs[i].ContentLength,
					"[%d].ContentLength", i)
				assert.Equalf(t, tt.wantResults[i].ContentRaw, trs[i].ContentRaw,
					"[%d].ContentRaw", i)
			}
		})
	}
}

func TestDecodeContent(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{"string content", `"file contents here"`, "file contents here"},
		{"array content", `[{"type":"text","text":"output data"}]`, "output data"},
		{"multiple array blocks", `[{"type":"text","text":"foo"},{"type":"text","text":"bar"}]`, "foobar"},
		{"empty raw", "", ""},
		{"non-text array block ignored", `[{"type":"image"}]`, ""},
		{
			"iFlow object with nested output",
			`{"responseParts":{"functionResponse":{"response":{"output":"hello world"}}}}`,
			"hello world",
		},
		{
			"iFlow object without nested output",
			`{"other":"data"}`,
			"",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := DecodeContent(tt.raw)
			assert.Equalf(t, tt.want, got, "DecodeContent(%q)", tt.raw)
		})
	}
}

var toolImagePNG = testjsonl.SolidPNGBase64(1, 1, color.RGBA{R: 255, A: 255})

func TestDecodeContent_ToolResultImages(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "anthropic base64 image only",
			raw:  `[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAEC"}}]`,
			want: `[{"image_url":"data:image/png;base64,AAEC","type":"input_image"}]`,
		},
		{
			name: "pi and openclaw native base64 image only",
			raw:  `[{"type":"image","data":"AAEC","mimeType":"image/png"}]`,
			want: `[{"image_url":"data:image/png;base64,AAEC","type":"input_image"}]`,
		},
		{
			name: "pi and openclaw native image preserves order, text, and exact bytes",
			raw:  `[{"type":"image","mimeType":"image/png","data":"` + toolImagePNG + `"},{"type":"text","text":"native tool image caption"}]`,
			want: `[{"image_url":"data:image/png;base64,` + toolImagePNG + `","type":"input_image"},{"text":"native tool image caption","type":"text"}]`,
		},
		{
			name: "native image trims mime type parameters and data padding",
			raw:  `[{"type":"image","mimeType":" Image/PNG; charset=binary ","data":" AAEC "}]`,
			want: `[{"image_url":"data:image/png;base64,AAEC","type":"input_image"}]`,
		},
		{
			name: "native image rejects non-string mime type",
			raw:  `[{"type":"text","text":"caption"},{"type":"image","mimeType":42,"data":"AAEC"}]`,
			want: "caption",
		},
		{
			name: "native image rejects non-string data",
			raw:  `[{"type":"text","text":"caption"},{"type":"image","mimeType":"image/png","data":["AAEC"]}]`,
			want: "caption",
		},
		{
			name: "native image rejects non-image mime type",
			raw:  `[{"type":"text","text":"caption"},{"type":"image","mimeType":"text/plain","data":"AAEC"}]`,
			want: "caption",
		},
		{
			name: "unpadded payload cannot bypass drop or offload",
			raw:  `[{"type":"text","text":"caption"},{"type":"image","mimeType":"image/png","data":"aGVsbG8"}]`,
			want: "caption",
		},
		{
			name: "native image rejects empty data",
			raw:  `[{"type":"text","text":"caption"},{"type":"image","mimeType":"image/png","data":"   "}]`,
			want: "caption",
		},
		{
			name: "invalid nested source does not fall back to native fields",
			raw:  `[{"type":"image","source":{"type":"url","url":"https://example.com/a.png"},"mimeType":"image/png","data":"AAEC"}]`,
			want: "",
		},
		{
			name: "anthropic text and base64 image preserve block order",
			raw:  `[{"type":"text","text":"before"},{"type":"image","source":{"type":"base64","media_type":"Image/JPEG; charset=binary","data":" /9j/ "}},{"type":"result","result":"after"}]`,
			want: `[{"text":"before","type":"text"},{"image_url":"data:image/jpeg;base64,/9j/","type":"input_image"},{"text":"after","type":"text"}]`,
		},
		{
			name: "openai input_image array keeps text-only summary",
			raw:  `[{"type":"text","text":"before"},{"type":"input_image","image_url":"data:image/png;base64,AAEC"},{"type":"text","text":"after"}]`,
			want: "beforeafter",
		},
		{
			name: "url image source stays ignored",
			raw:  `[{"type":"image","source":{"type":"url","url":"https://example.com/a.png"}}]`,
			want: "",
		},
		{
			name: "non-image media type with text preserves plain text",
			raw:  `[{"type":"text","text":"ok"},{"type":"image","source":{"type":"base64","media_type":"text/plain","data":"aGk="}}]`,
			want: "ok",
		},
		{
			name: "empty base64 data stays ignored",
			raw:  `[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"   "}}]`,
			want: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, DecodeContent(tt.raw))
			assert.Equal(t, len(tt.want), ToolResultContentLength(gjson.Parse(tt.raw)))
		})
	}
}

func TestExtractTextContent_AnthropicToolResultImage(t *testing.T) {
	t.Parallel()
	content := `[{
		"type":"tool_result",
		"tool_use_id":"toolu_img_1",
		"content":[
			{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAEC"}}
		]
	}]`
	_, _, _, _, _, _, trs := ExtractTextContent(t.Context(), gjson.Parse(content))
	require.Len(t, trs, 1)
	decoded := DecodeContent(trs[0].ContentRaw)
	assert.Equal(t, `[{"image_url":"data:image/png;base64,AAEC","type":"input_image"}]`, decoded)
	assert.Equal(t, len(decoded), trs[0].ContentLength)
}

func TestExtractTextContent_IflowToolResult(t *testing.T) {
	t.Parallel()
	// iFlow tool results use an object with nested output.
	content := `[{
		"type":"tool_result",
		"tool_use_id":"tu_123",
		"content":{"responseParts":{"functionResponse":{"response":{"output":"result text"}}}}
	}]`
	_, _, _, _, _, _, trs := ExtractTextContent(t.Context(), gjson.Parse(content))
	require.Len(t, trs, 1, "expected 1 tool result")
	tr := trs[0]
	assert.Equal(t, "tu_123", tr.ToolUseID, "ToolUseID")
	assert.Equal(t, len("result text"), tr.ContentLength, "ContentLength")
	decoded := DecodeContent(tr.ContentRaw)
	assert.Equal(t, "result text", decoded, "DecodeContent")

	// Object without nested output: both length and decode
	// should be zero/empty.
	noOutput := `[{
		"type":"tool_result",
		"tool_use_id":"tu_456",
		"content":{"other":"data"}
	}]`
	_, _, _, _, _, _, trs2 := ExtractTextContent(t.Context(), gjson.Parse(noOutput))
	require.Len(t, trs2, 1, "expected 1 tool result")
	assert.Zero(t, trs2[0].ContentLength, "ContentLength")
	assert.Empty(t, DecodeContent(trs2[0].ContentRaw), "DecodeContent")
}

func TestFormatToolUseVariants(t *testing.T) {
	tests := []struct {
		toolName string
		json     string
		want     string
	}{
		{"Claude absolute path", `{"name":"Read","input":{"absolute_path":"/work/a.go"}}`, "[Read: /work/a.go]"},
		{
			"Read",
			`{"type":"tool_use","name":"Read","input":{"file_path":"main.go"}}`,
			"[Read: main.go]",
		},
		{
			"Glob",
			`{"type":"tool_use","name":"Glob","input":{"pattern":"*.ts","path":"src"}}`,
			"[Glob: *.ts in src]",
		},
		{
			"Glob default path",
			`{"type":"tool_use","name":"Glob","input":{"pattern":"*.ts"}}`,
			"[Glob: *.ts in .]",
		},
		{
			"Grep",
			`{"type":"tool_use","name":"Grep","input":{"pattern":"TODO"}}`,
			"[Grep: TODO]",
		},
		{
			"Edit",
			`{"type":"tool_use","name":"Edit","input":{"file_path":"config.go"}}`,
			"[Edit: config.go]",
		},
		{
			"Write",
			`{"type":"tool_use","name":"Write","input":{"file_path":"new.go"}}`,
			"[Write: new.go]",
		},
		{
			"Bash with description",
			`{"type":"tool_use","name":"Bash","input":{"command":"go test ./...","description":"run tests"}}`,
			"[Bash: run tests]\n$ go test ./...",
		},
		{
			"Bash without description",
			`{"type":"tool_use","name":"Bash","input":{"command":"ls"}}`,
			"[Bash]\n$ ls",
		},
		{
			"Task",
			`{"type":"tool_use","name":"Task","input":{"description":"explore","subagent_type":"Explore"}}`,
			"[Task: explore (Explore)]",
		},
		{
			"Agent",
			`{"type":"tool_use","name":"Agent","input":{"description":"explore","subagent_type":"Explore"}}`,
			"[Task: explore (Explore)]",
		},
		{
			"EnterPlanMode",
			`{"type":"tool_use","name":"EnterPlanMode","input":{}}`,
			"[Entering Plan Mode]",
		},
		{
			"ExitPlanMode",
			`{"type":"tool_use","name":"ExitPlanMode","input":{}}`,
			"[Exiting Plan Mode]",
		},
		{
			"Unknown tool",
			`{"type":"tool_use","name":"CustomTool","input":{}}`,
			"[Tool: CustomTool]",
		},
		{
			"AskUserQuestion",
			`{"type":"tool_use","name":"AskUserQuestion","input":{"questions":[{"question":"Which approach?","options":[{"label":"A","description":"First option"},{"label":"B","description":"Second option"}]}]}}`,
			"[Question: AskUserQuestion]\n  Which approach?\n    - A: First option\n    - B: Second option",
		},
		{
			"TodoWrite",
			`{"type":"tool_use","name":"TodoWrite","input":{"todos":[{"content":"Fix bug","status":"completed"},{"content":"Write tests","status":"in_progress"},{"content":"Deploy","status":"pending"}]}}`,
			"[Todo List]\n  ✓ Fix bug\n  → Write tests\n  ○ Deploy",
		},
		{
			"TodoWrite unknown status",
			`{"type":"tool_use","name":"TodoWrite","input":{"todos":[{"content":"Something","status":"unknown"}]}}`,
			"[Todo List]\n  ○ Something",
		},
		{
			"Skill",
			`{"type":"tool_use","name":"Skill","input":{"skill":"superpowers:brainstorming"}}`,
			"[Skill: superpowers:brainstorming]",
		},
		{
			"Skill with args",
			`{"type":"tool_use","name":"Skill","input":{"skill":"commit","args":"-m 'Fix bug'"}}`,
			"[Skill: commit]",
		},
		{
			"TaskCreate with subject",
			`{"type":"tool_use","name":"TaskCreate","input":{"subject":"Fix authentication bug","description":"Debug the login flow"}}`,
			"[TaskCreate: Fix authentication bug]",
		},
		{
			"TaskUpdate with status",
			`{"type":"tool_use","name":"TaskUpdate","input":{"taskId":"5","status":"completed"}}`,
			"[TaskUpdate: #5 completed]",
		},
		{
			"TaskGet",
			`{"type":"tool_use","name":"TaskGet","input":{"taskId":"3"}}`,
			"[TaskGet: #3]",
		},
		{
			"TaskList",
			`{"type":"tool_use","name":"TaskList","input":{}}`,
			"[TaskList]",
		},
		{
			"SendMessage",
			`{"type":"tool_use","name":"SendMessage","input":{"type":"message","recipient":"researcher","content":"hello"}}`,
			"[SendMessage: message to researcher]",
		},
		// Amp tools
		{
			"Read with path (Amp)",
			`{"type":"tool_use","name":"Read","input":{"path":"/tmp/foo.go"}}`,
			"[Read: /tmp/foo.go]",
		},
		{
			"Bash with cmd (Amp)",
			`{"type":"tool_use","name":"Bash","input":{"cmd":"ls -la"}}`,
			"[Bash]\n$ ls -la",
		},
		{
			"edit_file",
			`{"type":"tool_use","name":"edit_file","input":{"path":"main.go"}}`,
			"[Edit: main.go]",
		},
		{
			"create_file",
			`{"type":"tool_use","name":"create_file","input":{"path":"new.go"}}`,
			"[Write: new.go]",
		},
		{
			"create_file (Rovo)",
			`{"type":"tool_use","name":"create_file","input":{"file_path":"new.go","initial_content":""}}`,
			"[Write: new.go]",
		},
		{
			"open_files (Rovo)",
			`{"type":"tool_use","name":"open_files","input":{"file_paths":["a.go","b.go"]}}`,
			"[Read: a.go, b.go]",
		},
		{
			"expand_code_chunks (Rovo)",
			`{"type":"tool_use","name":"expand_code_chunks","input":{"file_path":"a.go","patterns":["func main"]}}`,
			"[Read: a.go]",
		},
		{
			"find_and_replace_code (Rovo)",
			`{"type":"tool_use","name":"find_and_replace_code","input":{"file_path":"a.go","find":"x","replace":"y"}}`,
			"[Edit: a.go]",
		},
		{
			"delete_file (Rovo)",
			`{"type":"tool_use","name":"delete_file","input":{"file_path":"old.go"}}`,
			"[Delete: old.go]",
		},
		{
			"move_file (Rovo)",
			`{"type":"tool_use","name":"move_file","input":{"file_path":"old.go","new_path":"new.go"}}`,
			"[Move: old.go]",
		},
		{
			"shell_command",
			`{"type":"tool_use","name":"shell_command","input":{"command":"echo hi"}}`,
			"[Bash]\n$ echo hi",
		},
		{
			"glob (Amp)",
			`{"type":"tool_use","name":"glob","input":{"filePattern":"**/*.ts"}}`,
			"[Glob: **/*.ts]",
		},
		{
			"look_at",
			`{"type":"tool_use","name":"look_at","input":{"path":"diagram.png"}}`,
			"[Read: diagram.png]",
		},
		{
			"apply_patch",
			`{"type":"tool_use","name":"apply_patch","input":{"path":"fix.patch"}}`,
			"[Patch: fix.patch]",
		},
		{
			"undo_edit",
			`{"type":"tool_use","name":"undo_edit","input":{"path":"main.go"}}`,
			"[Undo: main.go]",
		},
		{
			"finder",
			`{"type":"tool_use","name":"finder","input":{"query":"JWT validation"}}`,
			"[Find: JWT validation]",
		},
		{
			"read_web_page",
			`{"type":"tool_use","name":"read_web_page","input":{"url":"https://example.com"}}`,
			"[Web: https://example.com]",
		},
		{
			"skill (Amp)",
			`{"type":"tool_use","name":"skill","input":{"name":"frontend-design"}}`,
			"[Skill: frontend-design]",
		},
		{
			json: `{"type":"tool_use","name":"empty_tool","input":{}}`,
			want: "[Tool: empty_tool]",
		},
		// Pi tools (lowercase variants)
		{
			"read (Pi)",
			`{"type":"tool_use","name":"read","input":{"file_path":"auth.go"}}`,
			"[Read: auth.go]",
		},
		{
			"read_file (Pi)",
			`{"type":"tool_use","name":"read_file","input":{"file_path":"README.md"}}`,
			"[Read: README.md]",
		},
		{
			"write (Pi)",
			`{"type":"tool_use","name":"write","input":{"file_path":"out.txt"}}`,
			"[Write: out.txt]",
		},
		{
			"edit (Pi)",
			`{"type":"tool_use","name":"edit","input":{"file_path":"config.yaml"}}`,
			"[Edit: config.yaml]",
		},
		{
			"str_replace (Pi)",
			`{"type":"tool_use","name":"str_replace","input":{"file_path":"server.go"}}`,
			"[Edit: server.go]",
		},
		{
			"bash (Pi)",
			`{"type":"tool_use","name":"bash","input":{"command":"ls -la"}}`,
			"[Bash]\n$ ls -la",
		},
		{
			"run_command (Pi)",
			`{"type":"tool_use","name":"run_command","input":{"command":"go test"}}`,
			"[Bash]\n$ go test",
		},
		{
			"find (Pi)",
			`{"type":"tool_use","name":"find","input":{"pattern":"*.go"}}`,
			"[Find: *.go]",
		},
		// Pi path fallback variants
		{
			"read with path fallback (Pi)",
			`{"type":"tool_use","name":"read","input":{"path":"src/main.go"}}`,
			"[Read: src/main.go]",
		},
		{
			"write with path fallback (Pi)",
			`{"type":"tool_use","name":"write","input":{"path":"out.txt"}}`,
			"[Write: out.txt]",
		},
		{
			"edit with filePath fallback (Pi)",
			`{"type":"tool_use","name":"edit","input":{"filePath":"app.ts"}}`,
			"[Edit: app.ts]",
		},
		{
			"str_replace with path fallback (Pi)",
			`{"type":"tool_use","name":"str_replace","input":{"path":"server.go"}}`,
			"[Edit: server.go]",
		},
		{
			"read_file with path fallback (Pi)",
			`{"type":"tool_use","name":"read_file","input":{"path":"README.md"}}`,
			"[Read: README.md]",
		},
	}

	for _, tt := range tests {
		testName := tt.toolName
		if testName == "" {
			testName = "empty_string"
		}
		t.Run(testName, func(t *testing.T) {
			block := gjson.Parse(tt.json)
			got := FormatToolUse(block)
			assert.Equal(t, tt.want, got, "formatToolUse")
		})
	}
}

func TestParseTimestamp(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantUTC time.Time
		wantOK  bool
	}{
		{
			"empty string",
			"",
			time.Time{},
			false,
		},
		{
			"RFC3339 UTC",
			"2024-01-15T10:30:00Z",
			testJan15_1030UTC,
			true,
		},
		{
			"RFC3339Nano UTC",
			"2024-01-15T10:30:00.123456789Z",
			time.Date(
				2024, 1, 15, 10, 30, 0, 123456789,
				time.UTC,
			),
			true,
		},
		{
			"milliseconds with Z",
			"2024-01-15T10:30:00.500Z",
			time.Date(
				2024, 1, 15, 10, 30, 0, 500000000,
				time.UTC,
			),
			true,
		},
		{
			"positive timezone offset",
			"2024-01-15T15:30:00+05:00",
			testJan15_1030UTC,
			true,
		},
		{
			"negative timezone offset",
			"2024-01-15T03:30:00-07:00",
			testJan15_1030UTC,
			true,
		},
		{
			"millis with offset",
			"2024-01-15T15:30:00.500+05:00",
			time.Date(
				2024, 1, 15, 10, 30, 0, 500000000,
				time.UTC,
			),
			true,
		},
		{
			"space-separated datetime",
			"2024-01-15 10:30:00",
			testJan15_1030UTC,
			true,
		},
		{
			"unparseable value",
			"not-a-timestamp",
			time.Time{},
			false,
		},
		{
			"date only",
			"2024-01-15",
			time.Time{},
			false,
		},
		{
			"unix epoch number string",
			"1705315800",
			time.Time{},
			false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ParseTimestamp(tt.input)
			if tt.wantOK {
				require.Falsef(t, got.IsZero(),
					"parseTimestamp(%q) = zero, want %v", tt.input, tt.wantUTC)
				assert.Truef(t, got.Equal(tt.wantUTC),
					"parseTimestamp(%q) = %v, want %v", tt.input, got, tt.wantUTC)
				assert.Equalf(t, time.UTC, got.Location(),
					"parseTimestamp(%q) location", tt.input)
			} else {
				assert.Truef(t, got.IsZero(),
					"parseTimestamp(%q) = %v, want zero", tt.input, got)
			}
		})
	}
}

func TestIsClaudeSystemMessage(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    bool
	}{
		{
			"context continuation",
			"This session is being continued from a previous conversation.",
			true,
		},
		{
			"request interrupted",
			"[Request interrupted by user]", true,
		},
		{
			"task-notification",
			"<task-notification>some data</task-notification>",
			true,
		},
		{
			"system-reminder",
			"<system-reminder>some data</system-reminder>", true,
		},
		{
			"system-reminder plus prompt",
			"<system-reminder>some data</system-reminder>\n\nreal prompt", false,
		},
		{
			"task-notification-status",
			"<task-notification-status>some data", false,
		},
		{
			"command-message is not system",
			"<command-message>foo</command-message>", false,
		},
		{
			"command-name is not system",
			"<command-name>commit</command-name>", false,
		},
		{
			"command-message with args is not system",
			"<command-message>roborev-fix</command-message>\n<command-name>/roborev-fix</command-name>\n<command-args>450</command-args>",
			false,
		},
		{
			"local-command tag",
			"<local-command-result>ok</local-command-result>",
			true,
		},
		{
			"stop hook feedback",
			"Stop hook feedback: rejected by policy", true,
		},
		{
			"leading whitespace trimmed",
			"  \n This session is being continued...",
			true,
		},
		{
			"leading tabs trimmed",
			"\t<task-notification>data</task-notification>",
			true,
		},
		{
			"BOM prefix trimmed",
			"\uFEFFThis session is being continued...",
			true,
		},
		{
			"BOM plus whitespace trimmed",
			"\uFEFF \t<task-notification>data</task-notification>",
			true,
		},
		{
			"whitespace before BOM trimmed",
			" \uFEFFThis session is being continued...",
			true,
		},
		{
			"normal user message",
			"Fix the login bug", false,
		},
		{
			"implement plan is not filtered",
			"Implement the following plan:\n## Steps",
			false,
		},
		{"empty string", "", false},
		{
			"partial prefix mismatch",
			"This session was great", false,
		},
		{
			"assistant-like content not matched",
			"Looking at the auth module...", false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := IsClaudeSystemMessage(tt.content)
			assert.Equalf(t, tt.want, got,
				"isClaudeSystemMessage(%q)", tt.content)
		})
	}
}

func TestExtractCommandText(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		content string
		want    string
		ok      bool
	}{
		{
			"skill with args",
			"<command-message>roborev-fix</command-message>\n<command-name>/roborev-fix</command-name>\n<command-args>450</command-args>",
			"/roborev-fix 450",
			true,
		},
		{
			"skill without args",
			"<command-message>superpowers:brainstorming</command-message>\n<command-name>/superpowers:brainstorming</command-name>",
			"/superpowers:brainstorming",
			true,
		},
		{
			"command-name first format",
			"<command-name>/model</command-name>\n            <command-message>model</command-message>\n            <command-args></command-args>",
			"/model",
			true,
		},
		{
			"command-name first with args",
			"<command-name>/roborev-fix</command-name>\n<command-message>roborev-fix</command-message>\n<command-args>491</command-args>",
			"/roborev-fix 491",
			true,
		},
		{
			"not a command message",
			"Fix the login bug",
			"",
			false,
		},
		{
			"empty string",
			"",
			"",
			false,
		},
		{
			"prose mentioning command-name tag not rewritten",
			"The <command-name>foo</command-name> tag is used for...",
			"",
			false,
		},
		{
			"tag followed by prose not rewritten",
			"<command-message>foo</command-message> is the XML wrapper...",
			"",
			false,
		},
		{
			"bare command-message without command-name",
			"<command-message>insights</command-message>",
			"/insights",
			true,
		},
		{
			"args containing angle brackets",
			"<command-message>explain</command-message>\n<command-name>/explain</command-name>\n<command-args>The cert covers app.<zone> and uses Map<string, number></command-args>",
			"/explain The cert covers app.<zone> and uses Map<string, number>",
			true,
		},
		{
			"multiline args containing a closing tag lookalike",
			"<command-name>/review</command-name>\n<command-message>review</command-message>\n<command-args>check </div> handling\nin the template</command-args>",
			"/review check </div> handling\nin the template",
			true,
		},
		{
			"args with angle brackets followed by prose not rewritten",
			"<command-name>/explain</command-name>\n<command-args>a <b> c</command-args> and then some prose",
			"",
			false,
		},
		{
			"BOM-prefixed command envelope",
			"\uFEFF<command-name>/commit</command-name>\n<command-message>commit</command-message>",
			"/commit",
			true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, ok := ExtractCommandText(tt.content)
			assert.Equalf(t, tt.ok, ok,
				"extractCommandText(%q) ok", tt.content)
			assert.Equalf(t, tt.want, got,
				"extractCommandText(%q)", tt.content)
		})
	}
}

func TestPreprocessClaudeUserText(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   string
		want string
		skip bool
	}{
		{
			name: "ordinary content preserves whitespace",
			in:   "  ordinary prompt",
			want: "  ordinary prompt",
		},
		{
			name: "reminder precedes command envelope",
			in:   "<system-reminder>context</system-reminder>\n<command-name>/clear</command-name>",
			want: "/clear",
		},
		{
			name: "malformed reminder stays content",
			in:   "<system-reminder>context",
			want: "<system-reminder>context",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, skip := PreprocessClaudeUserText(tt.in)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.skip, skip)
		})
	}
}

func TestFormatGeminiToolCall(t *testing.T) {
	tests := []struct {
		toolName string
		json     string
		want     string
	}{
		{
			"read_file",
			`{"name":"read_file","args":{"file_path":"main.go"},"displayName":"ReadFile"}`,
			"[Read: main.go]",
		},
		{
			"write_file",
			`{"name":"write_file","args":{"file_path":"out.txt"},"displayName":"WriteFile"}`,
			"[Write: out.txt]",
		},
		{
			"edit_file",
			`{"name":"edit_file","args":{"file_path":"fix.go"},"displayName":"EditFile"}`,
			"[Edit: fix.go]",
		},
		{
			"replace",
			`{"name":"replace","args":{"file_path":"fix.go"},"displayName":"Replace"}`,
			"[Edit: fix.go]",
		},
		{
			"run_command",
			`{"name":"run_command","args":{"command":"go test ./..."},"displayName":"RunCommand"}`,
			"[Bash]\n$ go test ./...",
		},
		{
			"execute_command",
			`{"name":"execute_command","args":{"command":"ls -la"},"displayName":"Exec"}`,
			"[Bash]\n$ ls -la",
		},
		{
			"run_shell_command",
			`{"name":"run_shell_command","args":{"command":"make build"},"displayName":"Shell"}`,
			"[Bash]\n$ make build",
		},
		{
			"list_directory",
			`{"name":"list_directory","args":{"dir_path":"src"},"displayName":"ReadFolder"}`,
			"[List: src]",
		},
		{
			"search_files with query",
			`{"name":"search_files","args":{"query":"TODO"},"displayName":"Search"}`,
			"[Grep: TODO]",
		},
		{
			"grep with pattern",
			`{"name":"grep","args":{"pattern":"func main"},"displayName":"Grep"}`,
			"[Grep: func main]",
		},
		{
			"grep_search with query",
			`{"name":"grep_search","args":{"query":"TODO"},"displayName":"GrepSearch"}`,
			"[Grep: TODO]",
		},
		{
			"glob",
			`{"name":"glob","args":{"pattern":"**/*.go"},"displayName":"Glob"}`,
			"[Glob: **/*.go]",
		},
		{
			"unknown tool with displayName",
			`{"name":"custom_tool","args":{},"displayName":"CustomTool"}`,
			"[Tool: CustomTool]",
		},
		{
			"unknown tool without displayName",
			`{"name":"custom_tool","args":{}}`,
			"[Tool: custom_tool]",
		},
		{
			"",
			`{"name":"empty_tool","args":{}}`,
			"[Tool: empty_tool]",
		},
	}

	for _, tt := range tests {
		testName := tt.toolName
		if testName == "" {
			testName = "empty_string"
		}
		t.Run(testName, func(t *testing.T) {
			tc := gjson.Parse(tt.json)
			got := FormatGeminiToolCall(tc)
			assert.Equal(t, tt.want, got, "formatGeminiToolCall")
		})
	}
}
