package friction

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/signals"
)

var inputTestStart = time.Date(2026, 9, 16, 9, 0, 0, 0, time.UTC)

func TestBuildSessionInputUserImages(t *testing.T) {
	t.Parallel()
	image := "![image](asset://" + strings.Repeat("a", 64) + ".png)"
	in := BuildSessionInput("s1", Dims{}, false, []RawMessage{
		{Ordinal: 1, Role: "user", Content: image + "\nPlease fix this"},
		{Ordinal: 2, Role: "user", Content: image},
	}, nil, BuildOptions{})
	assert.Equal(t, []Message{{Ordinal: 1, Role: "user", Text: "Please fix this"}, {Ordinal: 2, Role: "user"}}, in.Messages)
	assert.Equal(t, []int{1, 2}, in.Patterns.UserOrdinals)
}

func inputAt(minutes int) time.Time { return inputTestStart.Add(time.Duration(minutes) * time.Minute) }

func TestBuildSessionInput(t *testing.T) {
	bashFail := RawToolCall{MessageOrdinal: 1, CallIndex: 0, ToolName: "Bash", Category: "Bash", InputJSON: `{"command":"make"}`, EventStatus: "errored", LastEventContent: "boom"}
	readOK := RawToolCall{MessageOrdinal: 1, CallIndex: 1, ToolName: "Read", Category: "Read", InputJSON: `{"file_path":"a.go"}`, EventStatus: "completed", ResultContent: "package a"}

	t.Run("filtered rows and sorted calls", func(t *testing.T) {
		msgs := []RawMessage{
			{Ordinal: 5, Role: "user", Content: "correct it", Timestamp: inputAt(5)},
			{Ordinal: 0, Role: "user", Content: "build it", Timestamp: inputAt(0)},
			{Ordinal: 1, Role: "assistant", Content: "Building.", Timestamp: inputAt(1)},
			{Ordinal: 3, Role: "user", Content: "continuation", IsSystem: true, Timestamp: inputAt(3)},
			{Ordinal: 4, Role: "assistant", IsCompactBoundary: true, IsSystem: true, Timestamp: inputAt(4)},
			{Ordinal: 6, Role: "user", Content: "result", SourceSubtype: "tool_result", Timestamp: inputAt(6)},
			{Ordinal: 7, Role: "assistant", Content: "Fixed.", Timestamp: inputAt(7)},
			{Ordinal: 8, Role: "user", Content: "[Request interrupted by user]", IsSystem: true, SourceSubtype: "interrupted", Timestamp: inputAt(8)},
		}
		calls := []RawToolCall{readOK, bashFail}
		in := BuildSessionInput("s1", Dims{Agent: "claude"}, false, msgs, calls, BuildOptions{})
		assert.Equal(t, []Message{
			{Ordinal: 0, Role: "user", Text: "build it", Timestamp: inputAt(0)},
			{Ordinal: 1, Role: "assistant", Text: "Building.", Timestamp: inputAt(1)},
			{Ordinal: 1, Role: "tool", ToolName: "Bash", NoiseName: "bash", Text: "boom", Failed: true, Timestamp: inputAt(1)},
			{Ordinal: 1, Role: "tool", ToolName: "Read", NoiseName: "read", Text: "package a", CallIndex: 1, Timestamp: inputAt(1)},
			{Ordinal: 5, Role: "user", Text: "correct it", Timestamp: inputAt(5)},
			{Ordinal: 7, Role: "assistant", Text: "Fixed.", Timestamp: inputAt(7)},
		}, in.Messages)
		assert.Equal(t, "s1", in.SubjectID)
		assert.Equal(t, Dims{Agent: "claude"}, in.Dims)
		assert.Equal(t, []int{0, 5}, in.Patterns.UserOrdinals)
		assert.Equal(t, []Message{{Ordinal: 8, Role: "user", Text: "[Request interrupted by user]", Timestamp: inputAt(8)}}, in.Interruptions)
		assert.Equal(t, []int{4}, in.Patterns.CompactBoundaries)
		assert.Equal(t, []time.Time{inputAt(4)}, in.Patterns.BoundaryTimes)
		assert.Equal(t, []signals.ToolCallRow{bashFail.row(), readOK.row()}, in.Patterns.Calls)
		assert.Equal(t, []time.Time{inputAt(1), inputAt(1)}, in.Patterns.CallTimes)
		assert.Equal(t, 5, msgs[0].Ordinal)
		assert.Equal(t, "Read", calls[0].ToolName)
	})

	t.Run("call timestamps and dropped owners", func(t *testing.T) {
		withTime := bashFail
		withTime.Timestamp = inputAt(2)
		orphan := RawToolCall{MessageOrdinal: 2, ToolName: "Bash", Category: "Bash", EventStatus: "errored", ResultContent: "fatal: bad"}
		systemOwned := RawToolCall{MessageOrdinal: 3, ToolName: "Bash", Category: "Bash", EventStatus: "cancelled"}
		in := BuildSessionInput("s1", Dims{}, false, []RawMessage{
			{Ordinal: 1, Role: "assistant", Content: "a", Timestamp: inputAt(1)},
			{Ordinal: 3, Role: "assistant", IsSystem: true, Timestamp: inputAt(3)},
			{Ordinal: 4, Role: "user", Content: "u", Timestamp: inputAt(4)},
		}, []RawToolCall{systemOwned, orphan, readOK, withTime}, BuildOptions{})
		assert.Equal(t, []int{1, 1, 1, 2, 3, 4}, messageOrdinals(in.Messages))
		assert.Equal(t, []time.Time{inputAt(2), inputAt(1), {}, inputAt(3)}, in.Patterns.CallTimes)
		require.Len(t, in.Messages, 6)
		assert.Equal(t, inputAt(1), in.Messages[2].Timestamp)
		assert.Equal(t, "tool", in.Messages[3].Role)
		assert.True(t, in.Messages[3].Timestamp.IsZero())
		assert.Equal(t, inputAt(3), in.Messages[4].Timestamp)
	})

	t.Run("assistant text uses own calls", func(t *testing.T) {
		call := RawToolCall{MessageOrdinal: 1, ToolName: "TodoWrite", Category: "Other", InputJSON: `{"todos":[{"content":"x","status":"pending"}]}`}
		content := "[Thinking]\nleave it for now\n[/Thinking]\nDone.\n" + parser.ToolUseRendering(call.ToolName, call.InputJSON)
		in := BuildSessionInput("s1", Dims{}, false, []RawMessage{{Ordinal: 1, Role: "assistant", Content: content, ThinkingText: "leave it for now"}}, []RawToolCall{call}, BuildOptions{})
		require.Len(t, in.Messages, 2)
		assert.Equal(t, "Done.", in.Messages[0].Text)
	})

	t.Run("compaction and pressure", func(t *testing.T) {
		p := 0.95
		calls := []RawToolCall{
			{MessageOrdinal: 1, ToolName: "Read"},
			{MessageOrdinal: 1, ToolName: "Edit"},
			{MessageOrdinal: 1, ToolName: "Bash"},
			{MessageOrdinal: 3, ToolName: "Read"},
			{MessageOrdinal: 3, ToolName: "Edit"},
		}
		in := BuildSessionInput("s1", Dims{}, false, []RawMessage{
			{Ordinal: 3, Role: "assistant", ContextTokens: 900, HasContextTokens: true, Timestamp: inputAt(3)},
			{Ordinal: 2, Role: "assistant", IsSystem: true, IsCompactBoundary: true, ContextTokens: 900, HasContextTokens: true, Timestamp: inputAt(2)},
			{Ordinal: 1, Role: "assistant", ContextTokens: 100, HasContextTokens: true, Timestamp: inputAt(1)},
			{Ordinal: 4, Role: "user", ContextTokens: 5000, HasContextTokens: true, Timestamp: inputAt(4)},
		}, calls, BuildOptions{PressureMax: &p})
		assert.Equal(t, 1, in.Patterns.MidTaskCompactions)
		assert.Equal(t, &p, in.Patterns.PressureMax)
		assert.Equal(t, inputAt(2), in.Patterns.PressureAt)
	})

	t.Run("empty and non-system interruption subtype", func(t *testing.T) {
		in := BuildSessionInput("s1", Dims{}, true, []RawMessage{{Ordinal: 1, Role: "user", Content: "keep", SourceSubtype: "interrupted"}}, nil, BuildOptions{})
		assert.Equal(t, []Message{{Ordinal: 1, Role: "user", Text: "keep"}}, in.Messages)
		assert.Empty(t, in.Interruptions)
		assert.True(t, in.IsSubAgent)
		assert.Nil(t, in.Patterns.PressureMax)
		assert.True(t, in.Patterns.PressureAt.IsZero())
	})

	t.Run("no rows and trailing calls", func(t *testing.T) {
		call := RawToolCall{MessageOrdinal: 9, ToolName: "Read", Category: "Read", EventStatus: "completed"}
		in := BuildSessionInput("s1", Dims{}, false, nil, []RawToolCall{call}, BuildOptions{})
		assert.Equal(t, []Message{{Ordinal: 9, Role: "tool", ToolName: "Read", NoiseName: "read"}}, in.Messages)
		assert.Equal(t, []time.Time{{}}, in.Patterns.CallTimes)
		assert.Empty(t, in.Patterns.UserOrdinals)
	})
}

func messageOrdinals(msgs []Message) []int {
	ordinals := make([]int, 0, len(msgs))
	for _, m := range msgs {
		ordinals = append(ordinals, m.Ordinal)
	}
	return ordinals
}

func TestBuildSessionInputCodexPatchOutcome(t *testing.T) {
	t.Parallel()
	const custom = "custom_tool_call_output"
	const failed = "Exit code: 1\nWall time: 0.03 seconds\nOutput:\nFailed to write file /workspace/sample.txt"
	const succeeded = "Exit code: 0\nWall time: 0 seconds\nOutput:\nSuccess. Updated the following files:\nM sample.txt"
	for _, tt := range []struct {
		name, agent, tool, source, status, text string
		failed                                  bool
	}{
		{"native failure", "codex", "apply_patch", custom, "completed", failed, true},
		{"verification failure", "codex", "apply_patch", custom, "completed", "apply_patch verification failed: Failed to find expected lines in /workspace/sample.txt:\nabsent", true},
		{"success", "codex", "apply_patch", custom, "completed", succeeded, false},
		{"explicit failure", "codex", "apply_patch", custom, "errored", "could not apply patch", true},
		{"quoted diagnostic", "codex", "apply_patch", custom, "completed", "quoted output:\n" + failed, false},
		{"header alone", "codex", "apply_patch", custom, "completed", "Exit code: 1", false},
		{"different source", "codex", "apply_patch", "function_call_output", "completed", failed, false},
		{"different tool", "codex", "other_tool", custom, "completed", failed, false},
		{"different provider", "claude", "apply_patch", custom, "completed", failed, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			in := BuildSessionInput("s1", Dims{Agent: tt.agent}, false, nil, []RawToolCall{{
				ToolName: tt.tool, Category: "Edit", EventStatus: tt.status,
				LastEventSource: tt.source, LastEventContent: tt.text,
			}}, BuildOptions{})
			require.Len(t, in.Messages, 1)
			assert.Equal(t, tt.text, in.Messages[0].Text)
			assert.Equal(t, tt.failed, in.Messages[0].Failed)
		})
	}
}

func TestBuildSessionInputToolResults(t *testing.T) {
	tests := []struct {
		name   string
		call   RawToolCall
		want   string
		failed bool
	}{
		{
			"errored status uses last event content",
			RawToolCall{
				ToolName: "Bash", Category: "Bash", EventStatus: "errored",
				ResultContent: "summary", LastEventContent: "boom",
			},
			"boom", true,
		},
		{
			"cancelled status is a failure",
			RawToolCall{
				ToolName: "Bash", Category: "Bash", EventStatus: "cancelled",
				ResultContent: "interrupted",
			},
			"interrupted", true,
		},
		{
			"event with empty content falls back to result content",
			RawToolCall{
				ToolName: "Bash", Category: "Bash", EventStatus: "errored",
				ResultContent: "summary",
			},
			"summary", true,
		},
		{
			"event content ignored without an event status",
			RawToolCall{
				ToolName: "Bash", Category: "Bash",
				ResultContent: "bash: x: command not found", LastEventContent: "stale",
			},
			"bash: x: command not found", true,
		},
		{
			"empty content stays empty",
			RawToolCall{ToolName: "Read", Category: "Read", EventStatus: "completed"},
			"", false,
		},
		{
			"content heuristic failure without status",
			RawToolCall{
				ToolName: "Bash", Category: "Bash",
				ResultContent: "bash: foo: command not found",
			},
			"bash: foo: command not found", true,
		},
		{
			"precomputed content verdict wins over content scan",
			RawToolCall{
				ToolName: "Bash", Category: "Bash", ResultContent: "ok",
				ContentFailure: true, ContentFailureKnown: true,
			},
			"ok", true,
		},
		{
			"result text is preserved",
			RawToolCall{
				ToolName: "Bash", Category: "Bash", EventStatus: "errored",
				ResultContent: "a<b>&c\u2028d",
			},
			"a<b>&c\u2028d", true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := BuildSessionInput("s1", Dims{}, false, nil, []RawToolCall{tt.call}, BuildOptions{})
			require.Len(t, in.Messages, 1)
			assert.Equal(t, tt.want, in.Messages[0].Text)
			assert.Equal(t, tt.failed, in.Messages[0].Failed)
		})
	}
}

func TestBuildSessionInputRefusedToolCallsBecomeInterruptions(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		call RawToolCall
	}{
		{
			name: "claude refusal with user reason",
			call: RawToolCall{
				MessageOrdinal: 2, CallIndex: 1, ToolName: "Bash", Category: "Bash",
				EventStatus:      "errored",
				LastEventContent: "The user doesn't want to proceed with this tool use. The tool use was rejected. To tell you how to proceed, the user said:\nprivate reason",
				Timestamp:        inputAt(2),
			},
		},
		{
			name: "claude refusal without reason",
			call: RawToolCall{
				MessageOrdinal: 2, CallIndex: 0, ToolName: "Bash", Category: "Bash",
				EventStatus:   "errored",
				ResultContent: "The user doesn't want to proceed with this tool use. The tool use was rejected. STOP what you are doing.",
				Timestamp:     inputAt(2),
			},
		},
		{
			name: "claude plan mode comment",
			call: RawToolCall{
				MessageOrdinal: 4, CallIndex: 0, ToolName: "ExitPlanMode", Category: "Other",
				EventStatus:      "errored",
				LastEventContent: "The user doesn't want to proceed with this tool use. To tell you how to proceed, the user said:\nkeep this plan private",
				Timestamp:        inputAt(4),
			},
		},
		{
			name: "claude action refusal",
			call: RawToolCall{
				MessageOrdinal: 5, CallIndex: 0, ToolName: "Edit", Category: "Edit",
				EventStatus:      "errored",
				LastEventContent: "The user doesn't want to take this action right now. STOP what you are doing.",
				Timestamp:        inputAt(5),
			},
		},
		{
			name: "claude interrupted tool result",
			call: RawToolCall{
				MessageOrdinal: 6, CallIndex: 0, ToolName: "Bash", Category: "Bash",
				EventStatus:      "errored",
				LastEventContent: "[Request interrupted by user for tool use]",
				Timestamp:        inputAt(6),
			},
		},
		{
			name: "provider denied status with user reason",
			call: RawToolCall{
				MessageOrdinal: 7, CallIndex: 2, ToolName: "terminal", Category: "Bash",
				EventStatus:      "denied",
				LastEventContent: "do not deploy before the announcement",
				Timestamp:        inputAt(7),
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			in := BuildSessionInput("s1", Dims{Agent: "claude"}, false, nil, []RawToolCall{tt.call}, BuildOptions{})
			require.Len(t, in.Messages, 1)
			assert.False(t, in.Messages[0].Failed, "refused tool call must not be marked failed for error detection")
			require.Len(t, in.Interruptions, 1)
			assert.Equal(t, tt.call.MessageOrdinal, in.Interruptions[0].Ordinal)
			assert.Equal(t, tt.call.CallIndex, in.Interruptions[0].CallIndex)
			assert.Empty(t, in.Interruptions[0].Text, "interruption must never carry user refusal words")

			got := Review(in)
			require.Len(t, got, 1)
			assert.Equal(t, KindInterruption, got[0].Kind)
			assert.Equal(t, DetectorInterruption, got[0].Detector)
			assert.Empty(t, got[0].Text)
			assert.False(t, Fileable(got[0].Kind))
			require.NotNil(t, got[0].Ordinal)
			assert.Equal(t, tt.call.MessageOrdinal, *got[0].Ordinal)
			require.NotNil(t, got[0].CallIndex)
			assert.Equal(t, tt.call.CallIndex, *got[0].CallIndex)
		})
	}
}

func TestBuildSessionInputRefusedToolCallsDoNotTriggerRunawayLoop(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		status    string
		refusalTx string
	}{
		{
			name:      "claude refusal prefix",
			status:    "errored",
			refusalTx: "The user doesn't want to proceed with this tool use. STOP what you are doing.",
		},
		{
			name:      "provider denied status",
			status:    "denied",
			refusalTx: "do not run that command yet",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// 12 distinct Bash commands: 3 refused and 9 successful. Without
			// normalizing refusal outcomes in Patterns.Calls, DetectPatterns
			// would flag a runaway-loop of repeated tool failures.
			calls := make([]RawToolCall, 0, 12)
			for i := range 12 {
				call := RawToolCall{
					MessageOrdinal: i + 1,
					CallIndex:      0,
					ToolName:       "Bash",
					Category:       "Bash",
					InputJSON:      `{"command":"echo ` + string(rune('a'+i)) + `"}`,
					EventStatus:    "completed",
					ResultContent:  "ok",
					Timestamp:      inputAt(i + 1),
				}
				if i < 3 {
					call.EventStatus = tc.status
					call.LastEventContent = tc.refusalTx
					call.ResultContent = tc.refusalTx
				}
				calls = append(calls, call)
			}
			in := BuildSessionInput("s1", Dims{Agent: "claude"}, false, nil, calls, BuildOptions{})
			got := Review(in)
			for _, sig := range got {
				assert.NotEqual(t, KindPattern, sig.Kind, "refused tool calls must not trigger failure patterns: %+v", sig)
				assert.NotEqual(t, KindError, sig.Kind, "refused tool calls must not emit tool errors: %+v", sig)
			}
		})
	}
}

func TestNoiseToolName(t *testing.T) {
	tests := []struct {
		name, tool, category, want string
	}{
		{"claude bash", "Bash", "Bash", "bash"},
		{"codex shell mapped by category", "exec_command", "Bash", "bash"},
		{"mode tool lowercased", "Mode", "Other", "mode"},
		{"other tool lowercased", "python_check", "Other", "python_check"},
		{"empty", "", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, NoiseToolName(tt.tool, tt.category))
		})
	}
}
