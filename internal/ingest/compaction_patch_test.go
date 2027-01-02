package ingest

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/signals"
)

func TestCodexPatchCompactionWindows(t *testing.T) {
	call := func(ordinal int, name string) db.Message {
		return db.Message{Ordinal: ordinal, Role: "assistant", ToolCalls: []db.ToolCall{{ToolName: name}}}
	}
	patch := func(ordinal, count int) db.Message {
		m := db.Message{Ordinal: ordinal, Role: "assistant", SourceSubtype: parser.SourceSubtypeCodexPatchEvent}
		for range count {
			m.ToolCalls = append(m.ToolCalls, db.ToolCall{ToolName: "apply_patch", Category: "Edit", FilePath: "a.go"})
		}
		return m
	}
	failure := func(ordinal int) db.Message {
		return db.Message{
			Ordinal: ordinal, Role: "system", IsSystem: true, SourceSubtype: parser.SourceSubtypeCodexCommandFailure,
			ToolCalls: []db.ToolCall{{ToolName: "exec_command", Category: "Bash"}},
		}
	}
	boundary := db.Message{Ordinal: 3, IsCompactBoundary: true, IsSystem: true}
	for _, tt := range []struct {
		name     string
		messages []db.Message
		want     int
	}{
		{"single file false positive", []db.Message{call(1, "exec"), call(2, "apply_patch"), boundary, call(4, "exec"), patch(5, 1)}, 0},
		{"patch rows displace provider calls", []db.Message{call(1, "exec"), call(2, "read"), boundary, call(4, "exec"), patch(5, 5), call(6, "read")}, 1},
		{"nested failure creates false overlap", []db.Message{call(1, "exec"), failure(2), boundary, call(4, "exec"), call(5, "exec_command")}, 0},
		{"nested failures displace provider calls", []db.Message{call(1, "exec"), call(2, "read"), boundary, call(4, "exec"), failure(5), failure(6), failure(7), failure(8), call(9, "read")}, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			full := ComputeSignalsFromMessages(db.Session{Agent: "codex"}, tt.messages)
			assert.Equal(t, tt.want, full.MidTaskCompactionCount)
			for _, split := range []int{3, len(tt.messages) - 1} {
				initial := tt.messages[:split]
				state := signals.SeedIncrementalState(ExtractToolCallRows(initial), ExtractCompactBoundaryOrdinals(initial), "", "", nil, nil, 0, 0, 0)
				initialCount := ComputeSignalsFromMessages(db.Session{Agent: "codex"}, initial).MidTaskCompactionCount
				_, delta, ok := state.FoldToolHealth(ExtractToolCallRows(tt.messages[split:]), nil, signals.ToolHealthRow{})
				require.True(t, ok)
				assert.Equal(t, tt.want, initialCount+delta.MidTaskCompactions, "split after %d messages", split)
			}
		})
	}
}
