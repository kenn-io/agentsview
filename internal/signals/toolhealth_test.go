package signals

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProviderCallsKeepsPatchResult(t *testing.T) {
	calls := []ToolCallRow{
		{ToolName: "apply_patch", ToolUseID: "local"},
		{ToolName: "apply_patch", ToolUseID: "local", ResultContent: "failed"},
		{ToolName: "apply_patch", ToolUseID: "full", ResultContent: "FAILED"},
		{ToolName: "apply_patch", ToolUseID: "full"},
		{ToolName: "apply_patch", ToolUseID: "cloud#1", EventStatus: "completed"},
		{ToolName: "apply_patch", ToolUseID: "cloud#2", EventStatus: "error"},
		{ToolName: "apply_patch", ToolUseID: "cloud#12", EventStatus: "completed"},
		{ToolName: "apply_patch", ToolUseID: "cloud#1", MessageOrdinal: 1},
	}
	assert.Equal(t, []ToolCallRow{calls[1], calls[2], calls[5], calls[7]}, ProviderCalls(calls))
}

func TestComputeToolHealth_NoCalls(t *testing.T) {
	got := ComputeToolHealth(nil)
	assert.Equal(t, ToolHealthSignals{}, got)
}

func TestIsFailure_BashContent(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    bool
	}{
		{
			"successful output",
			"hello world\n",
			false,
		},
		{
			"command not found",
			"bash: foo: command not found",
			true,
		},
		{
			"permission denied",
			"Permission denied: /etc/shadow",
			true,
		},
		{
			"python traceback",
			"Traceback (most recent call last):\n" +
				"  File \"x.py\", line 1\n" +
				"NameError: name 'x' is not defined",
			true,
		},
		{
			"go panic",
			"goroutine 1 [running]:\nmain.main()\n",
			true,
		},
		{
			"js stack trace 3 lines",
			"Error: boom\n" +
				"  at Object.foo (app.js:1)\n" +
				"  at bar (app.js:2)\n" +
				"  at baz (app.js:3)\n",
			true,
		},
		{
			"js stack trace 2 lines not enough",
			"Error: boom\n" +
				"  at Object.foo (app.js:1)\n" +
				"  at bar (app.js:2)\n",
			false,
		},
		{
			"exit code with companion",
			"fatal: not a git repository\n" +
				"exit status 128",
			true,
		},
		{
			"exit code alone not failure",
			"exit status 1",
			false,
		},
		{
			"test runner with exit code",
			"FAIL TestSomething 0.5s\nexit status 1",
			false,
		},
		{
			"empty grep result",
			"",
			false,
		},
		{
			"exit code with no such file",
			"ls: No such file or directory\nexit status 2",
			true,
		},
		{
			"exit code with permission denied",
			"Permission denied\nexit code 1",
			true,
		},
		{
			"exit code with panic",
			"panic: runtime error\nexit status 2",
			true,
		},
		{
			"exit code with traceback",
			"Traceback (most recent call last):\n" +
				"  File \"x.py\"\nexit status 1",
			true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			row := ToolCallRow{
				Category:      "Bash",
				ResultContent: tt.content,
			}
			assert.Equal(t, tt.want, IsFailure(row))
		})
	}
}

func TestIsFailure_EditWrite(t *testing.T) {
	tests := []struct {
		name     string
		category string
		content  string
		want     bool
	}{
		{
			"edit failed",
			"Edit",
			"FAILED: old_string not found",
			true,
		},
		{
			"edit success",
			"Edit",
			"Edit applied successfully\nconst FAILED = 1",
			false,
		},
		{
			"write failed",
			"Write",
			"FAILED to write file",
			true,
		},
		{
			"write success",
			"Write",
			"File written.",
			false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			row := ToolCallRow{
				Category:      tt.category,
				ResultContent: tt.content,
			}
			assert.Equal(t, tt.want, IsFailure(row))
		})
	}
}

func TestIsFailure_SearchNotFailure(t *testing.T) {
	row := ToolCallRow{
		Category:      "Search",
		ResultContent: "",
	}
	assert.False(t, IsFailure(row), "empty search result should not be failure")
}

func TestIsFailure_EventStatus(t *testing.T) {
	tests := []struct {
		name        string
		status      string
		content     string
		wantFailure bool
	}{
		{
			"errored",
			"errored",
			"everything is fine",
			true,
		},
		{
			"cancelled",
			"cancelled",
			"",
			true,
		},
		{
			"completed",
			"completed",
			"command not found",
			false,
		},
		{
			"running",
			"running",
			"command not found",
			false,
		},
		{"error", "error", "", true},
		{"denied", "denied", "", true},
		{
			"errored overrides clean content",
			"errored",
			"all good",
			true,
		},
		{
			"completed overrides error content",
			"completed",
			"FAILED",
			false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			row := ToolCallRow{
				Category:      "Bash",
				EventStatus:   tt.status,
				ResultContent: tt.content,
			}
			assert.Equal(t, tt.wantFailure, IsFailure(row))
		})
	}
}

func TestConsecutiveFailureMax(t *testing.T) {
	calls := []ToolCallRow{
		{Category: "Bash", ResultContent: "ok"},
		{Category: "Bash", ResultContent: "command not found"},
		{Category: "Bash", ResultContent: "Permission denied"},
		{Category: "Bash", ResultContent: "Permission denied"},
		{Category: "Bash", ResultContent: "ok"},
		{Category: "Bash", ResultContent: "command not found"},
	}
	got := ComputeToolHealth(calls)
	assert.Equal(t, 3, got.ConsecutiveFailureMax)
	assert.Equal(t, 4, got.FailureSignalCount)
}

func TestRetryCount(t *testing.T) {
	tests := []struct {
		name  string
		calls []ToolCallRow
		want  int
	}{
		{
			"2 identical not retry",
			[]ToolCallRow{
				{ToolName: "Bash", InputJSON: `{"cmd":"ls"}`},
				{ToolName: "Bash", InputJSON: `{"cmd":"ls"}`},
			},
			0,
		},
		{
			"3 identical = 2 retries",
			[]ToolCallRow{
				{ToolName: "Bash", InputJSON: `{"cmd":"ls"}`},
				{ToolName: "Bash", InputJSON: `{"cmd":"ls"}`},
				{ToolName: "Bash", InputJSON: `{"cmd":"ls"}`},
			},
			2,
		},
		{
			"5 identical = 4 retries",
			[]ToolCallRow{
				{ToolName: "Bash", InputJSON: `{"cmd":"ls"}`},
				{ToolName: "Bash", InputJSON: `{"cmd":"ls"}`},
				{ToolName: "Bash", InputJSON: `{"cmd":"ls"}`},
				{ToolName: "Bash", InputJSON: `{"cmd":"ls"}`},
				{ToolName: "Bash", InputJSON: `{"cmd":"ls"}`},
			},
			4,
		},
		{
			"different tool breaks streak",
			[]ToolCallRow{
				{ToolName: "Bash", InputJSON: `{"cmd":"ls"}`},
				{ToolName: "Bash", InputJSON: `{"cmd":"ls"}`},
				{ToolName: "Read", InputJSON: `{"cmd":"ls"}`},
				{ToolName: "Bash", InputJSON: `{"cmd":"ls"}`},
			},
			0,
		},
		{
			"different input breaks streak",
			[]ToolCallRow{
				{ToolName: "Bash", InputJSON: `{"cmd":"ls"}`},
				{ToolName: "Bash", InputJSON: `{"cmd":"ls"}`},
				{ToolName: "Bash", InputJSON: `{"cmd":"pwd"}`},
			},
			0,
		},
		{
			"two groups",
			[]ToolCallRow{
				{ToolName: "Bash", InputJSON: `{"cmd":"ls"}`},
				{ToolName: "Bash", InputJSON: `{"cmd":"ls"}`},
				{ToolName: "Bash", InputJSON: `{"cmd":"ls"}`},
				{ToolName: "Read", InputJSON: `{"f":"a"}`},
				{ToolName: "Edit", InputJSON: `{"f":"b"}`},
				{ToolName: "Edit", InputJSON: `{"f":"b"}`},
				{ToolName: "Edit", InputJSON: `{"f":"b"}`},
				{ToolName: "Edit", InputJSON: `{"f":"b"}`},
			},
			5, // 2 + 3
		},
		{
			// archive_content = "transcripts" drops tool inputs, so stored
			// rows cannot show that calls with the same name repeated input.
			"missing inputs are not retries",
			[]ToolCallRow{
				{ToolName: "Bash"},
				{ToolName: "Bash"},
				{ToolName: "Bash"},
				{ToolName: "Bash"},
			},
			0,
		},
		{
			"missing input breaks streak",
			[]ToolCallRow{
				{ToolName: "Bash", InputJSON: `{"cmd":"ls"}`},
				{ToolName: "Bash", InputJSON: `{"cmd":"ls"}`},
				{ToolName: "Bash"},
				{ToolName: "Bash", InputJSON: `{"cmd":"ls"}`},
			},
			0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, countRetries(tt.calls))
		})
	}
}

func TestEditChurn(t *testing.T) {
	tests := []struct {
		name  string
		calls []ToolCallRow
		want  int
	}{
		{
			"2 edits same file no churn",
			[]ToolCallRow{
				{
					Category:       "Edit",
					InputJSON:      `{"file_path":"a.go","old":"x"}`,
					MessageOrdinal: 1,
				},
				{
					Category:       "Edit",
					InputJSON:      `{"file_path":"a.go","old":"y"}`,
					MessageOrdinal: 5,
				},
			},
			0,
		},
		{
			"3 edits same file within 10 ordinals",
			[]ToolCallRow{
				{
					Category:       "Edit",
					InputJSON:      `{"file_path":"a.go","old":"x"}`,
					MessageOrdinal: 1,
				},
				{
					Category:       "Edit",
					InputJSON:      `{"file_path":"a.go","old":"y"}`,
					MessageOrdinal: 5,
				},
				{
					Category:       "Edit",
					InputJSON:      `{"file_path":"a.go","old":"z"}`,
					MessageOrdinal: 9,
				},
			},
			1,
		},
		{
			"3 edits same file outside window",
			[]ToolCallRow{
				{
					Category:       "Edit",
					InputJSON:      `{"file_path":"a.go","old":"x"}`,
					MessageOrdinal: 1,
				},
				{
					Category:       "Edit",
					InputJSON:      `{"file_path":"a.go","old":"y"}`,
					MessageOrdinal: 5,
				},
				{
					Category:       "Edit",
					InputJSON:      `{"file_path":"a.go","old":"z"}`,
					MessageOrdinal: 20,
				},
			},
			0,
		},
		{
			"write category counts",
			[]ToolCallRow{
				{
					Category:       "Write",
					InputJSON:      `{"file_path":"b.go","content":"x"}`,
					MessageOrdinal: 1,
				},
				{
					Category:       "Write",
					InputJSON:      `{"file_path":"b.go","content":"y"}`,
					MessageOrdinal: 3,
				},
				{
					Category:       "Edit",
					InputJSON:      `{"file_path":"b.go","old":"z"}`,
					MessageOrdinal: 7,
				},
			},
			1,
		},
		{
			"different files no churn",
			[]ToolCallRow{
				{
					Category:       "Edit",
					InputJSON:      `{"file_path":"a.go"}`,
					MessageOrdinal: 1,
				},
				{
					Category:       "Edit",
					InputJSON:      `{"file_path":"b.go"}`,
					MessageOrdinal: 2,
				},
				{
					Category:       "Edit",
					InputJSON:      `{"file_path":"c.go"}`,
					MessageOrdinal: 3,
				},
			},
			0,
		},
		{
			"non edit category ignored",
			[]ToolCallRow{
				{
					Category:       "Bash",
					InputJSON:      `{"file_path":"a.go"}`,
					MessageOrdinal: 1,
				},
				{
					Category:       "Bash",
					InputJSON:      `{"file_path":"a.go"}`,
					MessageOrdinal: 2,
				},
				{
					Category:       "Bash",
					InputJSON:      `{"file_path":"a.go"}`,
					MessageOrdinal: 3,
				},
			},
			0,
		},
		{
			"boundary exactly 10 span",
			[]ToolCallRow{
				{
					Category:       "Edit",
					InputJSON:      `{"file_path":"a.go"}`,
					MessageOrdinal: 0,
				},
				{
					Category:       "Edit",
					InputJSON:      `{"file_path":"a.go"}`,
					MessageOrdinal: 5,
				},
				{
					Category:       "Edit",
					InputJSON:      `{"file_path":"a.go"}`,
					MessageOrdinal: 10,
				},
			},
			// hi - lo = 10, which is NOT < 10
			0,
		},
		{
			"boundary span 9",
			[]ToolCallRow{
				{
					Category:       "Edit",
					InputJSON:      `{"file_path":"a.go"}`,
					MessageOrdinal: 0,
				},
				{
					Category:       "Edit",
					InputJSON:      `{"file_path":"a.go"}`,
					MessageOrdinal: 5,
				},
				{
					Category:       "Edit",
					InputJSON:      `{"file_path":"a.go"}`,
					MessageOrdinal: 9,
				},
			},
			1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, countEditChurn(tt.calls))
		})
	}
}

func TestEditChurnPathFormats(t *testing.T) {
	for _, tt := range []struct {
		name, input, path string
	}{
		{"file_path", `{"file_path": "src/main.go"}`, ""},
		{"path", `{"path":"src/main.go"}`, ""},
		{"filePath", `{"filePath":"src/main.go"}`, ""},
		{"file", `{"file":"src/main.go"}`, ""},
		{"normalized patch path", "*** Begin Patch\n*** Update File: src/main.go\n*** End Patch", "src/main.go"},
		{"normalized path takes priority", `{"file_path":"different.go"}`, "src/main.go"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			calls := []ToolCallRow{
				{Category: "Edit", MessageOrdinal: 0, InputJSON: tt.input, FilePath: tt.path},
				{Category: "Write", MessageOrdinal: 1, InputJSON: `{"path":"src/main.go"}`},
				{Category: "Edit", MessageOrdinal: 2, InputJSON: tt.input, FilePath: tt.path},
			}
			assert.Equal(t, []EditChurn{{
				FilePath: "src/main.go", Count: 3,
				First: CallPos{MessageOrdinal: 0}, Last: CallPos{MessageOrdinal: 2},
			}}, EditChurnFiles(calls))
			assert.Equal(t, 1, ComputeToolHealth(calls).EditChurnCount)
			state := SeedIncrementalState(calls[:2], nil, "", "", nil, nil, 0, 0, 0)
			_, got, ok := state.FoldToolHealth(calls[2:], nil, ToolHealthRow{})
			require.True(t, ok)
			assert.Equal(t, 1, got.EditChurnCount)
		})
	}
}

func TestComputeToolHealth_Combined(t *testing.T) {
	calls := []ToolCallRow{
		// 3 retries of same bash command (all fail)
		{
			ToolName:       "Bash",
			Category:       "Bash",
			InputJSON:      `{"cmd":"make build"}`,
			ResultContent:  "command not found",
			MessageOrdinal: 1,
		},
		{
			ToolName:       "Bash",
			Category:       "Bash",
			InputJSON:      `{"cmd":"make build"}`,
			ResultContent:  "command not found",
			MessageOrdinal: 2,
		},
		{
			ToolName:       "Bash",
			Category:       "Bash",
			InputJSON:      `{"cmd":"make build"}`,
			ResultContent:  "command not found",
			MessageOrdinal: 3,
		},
		// Edit churn: 3 edits to same file within span
		{
			ToolName:       "Edit",
			Category:       "Edit",
			InputJSON:      `{"file_path":"main.go","old":"a"}`,
			ResultContent:  "ok",
			MessageOrdinal: 4,
		},
		{
			ToolName:       "Edit",
			Category:       "Edit",
			InputJSON:      `{"file_path":"main.go","old":"b"}`,
			ResultContent:  "ok",
			MessageOrdinal: 6,
		},
		{
			ToolName:       "Edit",
			Category:       "Edit",
			InputJSON:      `{"file_path":"main.go","old":"c"}`,
			ResultContent:  "ok",
			MessageOrdinal: 8,
		},
	}

	got := ComputeToolHealth(calls)

	assert.Equal(t, 3, got.FailureSignalCount)
	assert.Equal(t, 2, got.RetryCount)
	assert.Equal(t, 1, got.EditChurnCount)
	assert.Equal(t, 3, got.ConsecutiveFailureMax)
}

func TestProviderFailureStatuses_FullAndIncremental(t *testing.T) {
	calls := []ToolCallRow{
		{MessageOrdinal: 0, ToolName: "Read", Category: "Read", EventStatus: "completed"},
		{MessageOrdinal: 1, ToolName: "Read", Category: "Read", EventStatus: "error"},
		{MessageOrdinal: 2, ToolName: "Read", Category: "Read", EventStatus: "denied"},
	}
	full := ComputeToolHealth(calls)
	assert.Equal(t, 2, full.FailureSignalCount)
	assert.Equal(t, 2, full.ConsecutiveFailureMax)
	state := SeedIncrementalState(calls[:1], nil, "", "", nil, nil, 0, 0, 0)
	_, got, ok := state.FoldToolHealth(calls[1:], nil, ToolHealthRow{})
	require.True(t, ok)
	assert.Equal(t, 2, got.FailureCount)
	assert.Equal(t, 2, got.ConsecutiveFailureMax)
	assert.Equal(t, 2, got.FinalFailureStreak)
}

func TestIsUnknownResultContent_ImageOnlyAndFastReject(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    bool
	}{
		{"plain text", "build succeeded in 1.2s", false},
		{"plain text with embedded image marker", "header\n[image]\nfooter", false},
		{"image markers only", "  [image]\n[image]  ", true},
		{"binary placeholder", "[binary content]", true},
		{"single image object", `{"type":"image","source":{"type":"base64"}}`, true},
		{"single agentsview_image object", `{"type":"agentsview_image","text":"![Image: png](asset://abc.png)"}`, true},
		{"image array with blank text", `[{"type":"input_image"},{"type":"text","text":"   "}]`, true},
		{"image array with readable text", `[{"type":"input_image"},{"type":"text","text":"caption"}]`, false},
		{"empty array", `[]`, false},
		{"non-image object", `{"status":"ok"}`, false},
		{"trailing tokens after image object", `{"type":"image"} trailing`, false},
		{"trailing tokens after image array", `[{"type":"image"}] trailing`, false},
		{"unclosed bracket text", `[INFO] server listening on :8080`, false},
		{"offloaded image markdown", `![Image: image/png, 10 bytes](asset://deadbeef.png)`, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, IsUnknownResultContent(tc.content))
		})
	}

	largePlain := strings.Repeat("build output line /src/pkg/file.go:42\n", 100)
	assert.False(t, IsUnknownResultContent(largePlain))

	largeWithMarker := "prefix " + strings.Repeat("log line [image] detail\n", 100)
	assert.False(t, IsUnknownResultContent(largeWithMarker))
}

func BenchmarkIsUnknownResultContentFastReject(b *testing.B) {
	cases := []struct {
		name    string
		content string
	}{
		{
			name:    "plain",
			content: strings.Repeat("build output line /src/pkg/file.go:42\n", 26000),
		},
		{
			name:    "with_marker",
			content: "prefix " + strings.Repeat("log line [image] detail\n", 10000),
		},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			var anyUnknown bool
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				anyUnknown = anyUnknown || IsUnknownResultContent(tc.content)
			}
			b.StopTimer()
			require.False(b, anyUnknown)
		})
	}
}

func TestIsFailure_CodexExit(t *testing.T) {
	for _, tt := range []struct {
		tool, content string
		want          bool
	}{
		{"exec_command", "Chunk ID: abc\nWall time: 1 seconds\nProcess exited with code 2\nOutput:\nmake", true},
		{"write_stdin", "Wall time: 2 seconds\nProcess exited with code 1", true},
		{"exec_command", "Process exited with code 0\nOutput:\ncommand not found", false},
		{"exec_command", "Output:\nProcess exited with code 1", false},
		{"shell_command", "Exit code: 2\nWall time: 1 seconds\nOutput:\nmake", true},
		{"shell", "Exit code: 0\nWall time: 0 seconds\nOutput:\nPermission denied", false},
		{"Bash", "Process exited with code 1", false},
	} {
		call := ToolCallRow{Category: "Bash", ToolName: tt.tool, ResultContent: tt.content}
		assert.Equal(t, tt.want, IsFailure(call), "%s: %s", tt.tool, tt.content)
	}
}

func TestOpenCodeMultiFilePatchHealth(t *testing.T) {
	for _, status := range []string{"completed", "error"} {
		t.Run(status, func(t *testing.T) {
			call := ToolCallRow{ToolName: "patch", ToolUseID: "call_a", EventStatus: status}
			calls := []ToolCallRow{call, call}
			assert.Len(t, ProviderCalls(calls), 1)
			got := ComputeToolHealth(calls)
			assert.Zero(t, got.RetryCount)
			want := 0
			if status == "error" {
				want = 1
			}
			assert.Equal(t, want, got.FailureSignalCount)
			assert.Equal(t, want, got.ConsecutiveFailureMax)
		})
	}
}
