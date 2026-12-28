package syncfixture

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	stdsync "sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/claude"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/testjsonl"
)

// ClaudeIndexFixture has two subagent transcripts, first and second, that a
// pass must resolve through one shared index. A sibling of the first appears
// after the first parse, so an index built per file would see it.
type ClaudeIndexFixture struct {
	Root, First, Second string
	siblings            []string
	Factory             *claudeIndexObservingFactory
}

func NewClaudeIndexFixture(t *testing.T) *ClaudeIndexFixture {
	t.Helper()
	claudeFactory, ok := providers.FactoryByType(parser.AgentClaude)
	require.True(t, ok)
	transcript := testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("Check status", "2026-08-05T03:47:00.000Z"),
		testjsonl.ClaudeAssistantJSON("All good.", "2026-08-05T03:47:05.000Z"),
	)
	root := t.TempDir()
	projDir := filepath.Join(root, "-work-proj")
	p1 := filepath.Join(projDir, "parent-1", "subagents", "agent-a1.jsonl")
	p2 := filepath.Join(projDir, "parent-2", "subagents", "agent-a1.jsonl")
	a2 := filepath.Join(projDir, "parent-1", "subagents", "agent-a2.jsonl")
	p3 := filepath.Join(projDir, "parent-3", "subagents", "agent-a1.jsonl")
	for _, filePath := range []string{p1, p2, a2} {
		require.NoError(t, os.MkdirAll(filepath.Dir(filePath), 0o755))
		require.NoError(t, os.WriteFile(filePath, []byte(transcript), 0o644))
	}
	return &ClaudeIndexFixture{
		Root: root, First: p1, Second: a2, siblings: []string{p1, p2},
		Factory: &claudeIndexObservingFactory{
			ProviderFactory: claudeFactory,
			probePath:       p1,
			lateSibling:     p3,
			lateContent:     transcript,
		},
	}
}

func (f *ClaudeIndexFixture) AssertSharedIndex(t *testing.T) {
	t.Helper()
	var wantMeta []string
	for _, path := range f.siblings {
		wantMeta = append(wantMeta, strings.TrimSuffix(path, ".jsonl")+".meta.json")
	}
	require.GreaterOrEqual(t, len(f.Factory.observed), 2)
	assert.Equal(t, wantMeta, f.Factory.observed[0])
	assert.Equal(t, wantMeta, f.Factory.observed[1],
		"second file in the same pass must reuse the pass-scoped ClaudeSubagentIndex")
}

type claudeIndexObservingFactory struct {
	parser.ProviderFactory
	mu          stdsync.Mutex
	calls       int
	probePath   string
	lateSibling string
	lateContent string
	observed    [][]string
}

func (f *claudeIndexObservingFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	return &claudeIndexObservingProvider{
		Provider: f.ProviderFactory.NewProvider(cfg),
		factory:  f,
	}
}

type claudeIndexObservingProvider struct {
	parser.Provider
	factory *claudeIndexObservingFactory
}

func (p *claudeIndexObservingProvider) Parse(
	ctx context.Context, req parser.ParseRequest,
) (parser.ParseOutcome, error) {
	p.factory.mu.Lock()
	paths, err := claude.ClaudeSubagentMetaPaths(ctx, p.factory.probePath)
	if err != nil {
		p.factory.mu.Unlock()
		return parser.ParseOutcome{}, err
	}
	p.factory.observed = append(p.factory.observed, paths)
	if p.factory.calls == 0 {
		if err := os.MkdirAll(filepath.Dir(p.factory.lateSibling), 0o755); err != nil {
			p.factory.mu.Unlock()
			return parser.ParseOutcome{}, err
		}
		if err := os.WriteFile(p.factory.lateSibling, []byte(p.factory.lateContent), 0o644); err != nil {
			p.factory.mu.Unlock()
			return parser.ParseOutcome{}, err
		}
	}
	p.factory.calls++
	p.factory.mu.Unlock()
	return p.Provider.Parse(ctx, req)
}
