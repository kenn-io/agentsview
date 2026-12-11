package parser

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSourceCompanionPaths(t *testing.T) {
	root := t.TempDir()
	conv := filepath.Join(root, "inst", "conversations")
	wire := filepath.Join(root, "sessions", "a", "b", "wire.jsonl")
	tests := []struct {
		name  string
		agent AgentType
		path  string
		want  []string
	}{{
		name:  "roo transcript",
		agent: AgentRooCode,
		path:  filepath.Join(root, "tasks", "t1", "history_item.json"),
		want:  []string{filepath.Join(root, "tasks", "t1", "ui_messages.json")},
	}, {
		name:  "antigravity database with shared history",
		agent: AgentAntigravityCLI,
		path:  filepath.Join(conv, "c1.db"),
		want: []string{
			filepath.Join(root, "inst", "history.jsonl"),
			filepath.Join(conv, "c1.db-wal"),
			filepath.Join(conv, "c1.trajectory.json"),
			filepath.Join(root, "inst", "brain", "c1", ".system_generated", "logs", "transcript.jsonl"),
		},
	}, {
		name:  "registered JSONL companion hook",
		agent: AgentKimi,
		path:  wire,
		want: []string{
			filepath.Join(root, "sessions", "a", "b", "state.json"),
			filepath.Join(root, "sessions", "a", "b", "metadata.json"),
		},
	}, {
		name:  "grok summary",
		agent: AgentGrok,
		path:  filepath.Join(root, "grok", "cwd", "s1", "summary.json"),
		want: []string{
			filepath.Join(root, "grok", "cwd", "s1", "chat_history.jsonl"),
			filepath.Join(root, "grok", "cwd", "s1", "prompt_context.json"),
			filepath.Join(root, "grok", "cwd", "s1", "signals.json"),
			filepath.Join(root, "grok", "cwd", "s1", "updates.jsonl"),
		},
	}, {
		name:  "no companions",
		agent: AgentCodex,
		path:  filepath.Join(root, "r.jsonl"),
	}, {
		name:  "unknown agent",
		agent: AgentType("nope"),
		path:  filepath.Join(root, "r.jsonl"),
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, SourceCompanionPaths(tt.agent, tt.path))
		})
	}
}
