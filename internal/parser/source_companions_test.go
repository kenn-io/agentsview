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

func TestSourceCompanionPathsReadFromDisk(t *testing.T) {
	root := t.TempDir()

	clineDir := filepath.Join(root, "cline", "sessions", "s1")
	clineMeta := filepath.Join(clineDir, "s1.json")
	clineMessages := filepath.Join(clineDir, "s1.messages.json")
	clineTeammate := filepath.Join(clineDir, "worker__t1.messages.json")
	clineOther := filepath.Join(clineDir, "notes.txt")
	for _, path := range []string{clineMeta, clineMessages, clineTeammate, clineOther} {
		writeSourceFile(t, path, "{}")
	}

	kiloMeta := filepath.Join(root, "kilo", "tasks", "t1", "task_metadata.json")

	vibeDir := writeVibeUnifiedSession(t, filepath.Join(root, "vibe"), vibeUnifiedSessionID)
	vibeGen := filepath.Join(vibeDir, "generations", vibeUnifiedTestGeneration)

	project := filepath.Join(root, "claude", "proj")
	claudeSession := filepath.Join(project, "c1.jsonl")
	claudeResult := filepath.Join(project, "c1", "tool-results", "out.txt")
	writeSourceFile(t, claudeSession, "{}\n")
	writeSourceFile(t, claudeResult, "saved output")

	tests := []struct {
		name  string
		agent AgentType
		path  string
		want  []string
	}{{
		name:  "cline messages and teammates",
		agent: AgentCline,
		path:  clineMeta,
		want:  []string{clineMessages, clineTeammate},
	}, {
		name:  "kilo legacy task files",
		agent: AgentKiloLegacy,
		path:  kiloMeta,
		want: []string{
			filepath.Join(filepath.Dir(kiloMeta), "ui_messages.json"),
			filepath.Join(filepath.Dir(kiloMeta), "api_conversation_history.json"),
		},
	}, {
		name:  "vibe unified chunks and journal",
		agent: AgentVibe,
		path:  filepath.Join(vibeDir, "CURRENT"),
		want: []string{
			filepath.Join(vibeDir, "meta.json"),
			filepath.Join(vibeGen, "manifest.json"),
			filepath.Join(vibeGen, "projection-state.json"),
			filepath.Join(vibeGen, "runtime-state.json"),
			filepath.Join(vibeDir, "chunks", vibeUnifiedDigest(vibeUnifiedChunkFixture())+".json"),
			filepath.Join(vibeDir, "journal", "0000000000000002.jsonl"),
		},
	}, {
		name:  "claude saved tool results",
		agent: AgentClaude,
		path:  claudeSession,
		want:  []string{claudeResult},
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.ElementsMatch(t, tt.want, SourceCompanionPaths(tt.agent, tt.path))
		})
	}
}
