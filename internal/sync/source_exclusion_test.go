package sync

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/agentsview/internal/parser"
)

func TestSourceExcluded(t *testing.T) {
	root := filepath.Join(string(filepath.Separator), "sessions")
	engine := &Engine{excludeSourcePatterns: []string{"scratch", "*.tmp.jsonl", filepath.Join("project", "hidden.jsonl")}}
	engine.sourceSet.Store(newEngineSources(nil, SourceConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}}))
	for _, tc := range []struct {
		name, path string
		want       bool
	}{
		{"component", filepath.Join(root, "scratch", "a.jsonl"), true},
		{"filename", filepath.Join(root, "project", "a.tmp.jsonl"), true},
		{"relative", filepath.Join(root, "project", "hidden.jsonl"), true},
		{"root ignored", root, false},
		{"virtual container", filepath.Join(root, "scratch", "state.db") + "#member", true},
		{"s3", "s3://bucket/scratch/a.jsonl", false},
		{"fallback", filepath.Join(string(filepath.Separator), "other", "a.tmp.jsonl"), true},
		{"fallback ignores parent", filepath.Join(string(filepath.Separator), "scratch", "a.jsonl"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, engine.sourceExcluded(parser.DiscoveredFile{Path: tc.path, Agent: parser.AgentClaude}))
		})
	}
}
