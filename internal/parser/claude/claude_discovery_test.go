package claude

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestDiscoverClaudeProjects(t *testing.T) {
	tests := []struct {
		name      string
		files     map[string]string
		wantFiles []string
	}{
		{
			name: "Basic",
			files: map[string]string{
				filepath.Join("project-a", "abc.jsonl"):       "{}",
				filepath.Join("project-a", "def.jsonl"):       "{}",
				filepath.Join("project-a", "agent-123.jsonl"): "{}", // Claude Code 2.0 flat subagent
				filepath.Join("project-b", "xyz.jsonl"):       "{}",
			},
			wantFiles: []string{
				"abc.jsonl",
				"def.jsonl",
				"agent-123.jsonl",
				"xyz.jsonl",
			},
		},
		{
			name: "Subagents",
			files: map[string]string{
				filepath.Join("project-a", "parent-session.jsonl"):                           "{}",
				filepath.Join("project-a", "parent-session", "subagents", "agent-abc.jsonl"): "{}",
				filepath.Join("project-a", "parent-session", "subagents", "agent-def.jsonl"): "{}",
				filepath.Join("project-a", "parent-session", "subagents", "not-agent.jsonl"): "{}",
			},
			wantFiles: []string{
				"parent-session.jsonl",
				"agent-abc.jsonl",
				"agent-def.jsonl",
			},
		},
		{
			name: "Nested workflow subagents",
			files: map[string]string{
				filepath.Join("project-a", "parent-session.jsonl"):                                                       "{}",
				filepath.Join("project-a", "parent-session", "subagents", "workflows", "wf-123", "agent-deep.jsonl"):     "{}",
				filepath.Join("project-a", "parent-session", "subagents", "workflows", "wf-123", "agent-deep.meta.json"): "{}",
				filepath.Join("project-a", "parent-session", "subagents", "workflows", "wf-123", "not-agent.jsonl"):      "{}",
			},
			wantFiles: []string{
				"parent-session.jsonl",
				"agent-deep.jsonl",
			},
		},
		{
			name:      "Empty",
			files:     map[string]string{},
			wantFiles: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			testkit.WriteTree(t, dir, tt.files)
			files := ClaudeProjectSessionFiles(dir)

			parsertest.AssertDiscoveredFiles(t, files, tt.wantFiles, parser.AgentClaude)

			if tt.name == "Subagents" {
				for _, f := range files {
					assert.Equalf(t, "project-a", f.Project,
						"file %q: project", filepath.Base(f.Path))
				}
			}
		})
	}

	t.Run("Nonexistent", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "does-not-exist")
		files := ClaudeProjectSessionFiles(dir)
		assert.Nil(t, files, "expected nil")
	})
}

func TestClaudeSubagentTranscriptPaths(t *testing.T) {
	files := map[string]string{
		filepath.Join("project-a", "parent-session.jsonl"): "{}",
		filepath.Join("project-a", "parent-session", "subagents",
			"agent-abc.jsonl"): "{}",
		filepath.Join("project-a", "parent-session", "subagents",
			"agent-abc.meta.json"): "{}",
		filepath.Join("project-a", "parent-session", "subagents",
			"not-agent.jsonl"): "{}",
		filepath.Join("project-a", "parent-session", "subagents",
			"workflows", "wf-1", "agent-deep.jsonl"): "{}",
		// A sibling session's subagents must not leak in.
		filepath.Join("project-a", "other-session.jsonl"): "{}",
		filepath.Join("project-a", "other-session", "subagents",
			"agent-other.jsonl"): "{}",
	}
	dir := t.TempDir()
	testkit.WriteTree(t, dir, files)
	projectDir := filepath.Join(dir, "project-a")

	tests := []struct {
		name  string
		path  string
		want  []string
		empty bool
	}{
		{
			name: "walks the whole subagents tree",
			path: filepath.Join(projectDir, "parent-session.jsonl"),
			want: []string{
				filepath.Join(projectDir, "parent-session", "subagents",
					"agent-abc.jsonl"),
				filepath.Join(projectDir, "parent-session", "subagents",
					"workflows", "wf-1", "agent-deep.jsonl"),
			},
		},
		{
			name:  "session without a subagents directory",
			path:  filepath.Join(projectDir, "other-session-2.jsonl"),
			empty: true,
		},
		{
			name: "subagent scans the enclosing root tree",
			path: filepath.Join(projectDir, "parent-session", "subagents", "agent-abc.jsonl"),
			want: []string{
				filepath.Join(projectDir, "parent-session", "subagents",
					"workflows", "wf-1", "agent-deep.jsonl"),
			},
		},
		{
			name:  "non-transcript path",
			path:  filepath.Join(projectDir, "parent-session.meta.json"),
			empty: true,
		},
		{
			name:  "empty path",
			path:  "",
			empty: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ClaudeSubagentTranscriptPaths(tt.path)
			if tt.empty {
				assert.Empty(t, got)
				return
			}
			assert.Equal(t, tt.want, got)
		})
	}
}
