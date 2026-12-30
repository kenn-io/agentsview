package syncfixture

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/codex"
)

type SourceRankCountingProvider struct {
	parser.Provider
	Lookups *int
}

func (p *SourceRankCountingProvider) DiscoverEach(ctx context.Context, yield func(parser.SourceRef) error) error {
	return p.Provider.(parser.StreamingDiscoverer).DiscoverEach(ctx, yield)
}

func (p *SourceRankCountingProvider) SourceForReconciliation(
	ctx context.Context, path, project string,
) (parser.SourceRef, bool, error) {
	*p.Lookups++
	return p.Provider.(parser.ReconciliationSourceResolver).SourceForReconciliation(ctx, path, project)
}

func (p *SourceRankCountingProvider) ReconciliationSourceRank(source parser.SourceRef) parser.ReconciliationSourceRank {
	return p.Provider.(parser.ReconciliationSourceRanker).ReconciliationSourceRank(source)
}

func WriteSourceRankOpenClawSession(t *testing.T, root, id, content string) string {
	t.Helper()
	path := filepath.Join(root, "main", "sessions", id+".jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	data := fmt.Sprintf(`{"type":"session","version":3,"id":%q,"timestamp":"2026-09-22T10:00:00Z","cwd":"/workspace/project-a"}
{"type":"message","id":"m1","timestamp":"2026-09-22T10:00:01Z","message":{"role":"user","content":%q,"timestamp":"2026-09-22T10:00:01Z"}}
`, id, content)
	require.NoError(t, os.WriteFile(path, []byte(data), 0o600))
	return path
}

type VerifiedSourceCountingProvider struct {
	parser.ProviderBase
	Root             string
	Sources          map[string]parser.SourceRef
	FingerprintCalls int
}

func (p *VerifiedSourceCountingProvider) WatchPlan(
	context.Context,
) (parser.WatchPlan, error) {
	return parser.WatchPlan{Roots: []parser.WatchRoot{{
		Path: p.Root, Recursive: true,
	}}}, nil
}

func (p *VerifiedSourceCountingProvider) SourcesForChangedPath(
	_ context.Context,
	req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	if source, ok := p.Sources[filepath.Clean(req.Path)]; ok {
		return []parser.SourceRef{source}, nil
	}
	return nil, nil
}

func (p *VerifiedSourceCountingProvider) Fingerprint(
	_ context.Context,
	source parser.SourceRef,
) (parser.SourceFingerprint, error) {
	p.FingerprintCalls++
	return VerifiedSourceFingerprint(source.DisplayPath)
}

func (p *VerifiedSourceCountingProvider) Parse(
	context.Context,
	parser.ParseRequest,
) (parser.ParseOutcome, error) {
	return parser.ParseOutcome{}, errors.New("unexpected parse after seeding stored source state")
}

type VerifiedSourceCountingFactory struct {
	Provider *VerifiedSourceCountingProvider
}

func (f VerifiedSourceCountingFactory) Definition() parser.AgentDef {
	return f.Provider.Definition()
}

func (f VerifiedSourceCountingFactory) Capabilities() parser.Capabilities {
	return f.Provider.Capabilities()
}

func (f VerifiedSourceCountingFactory) NewProvider(
	parser.ProviderConfig,
) parser.Provider {
	return f.Provider
}

func VerifiedSourceFingerprint(path string) (parser.SourceFingerprint, error) {
	info, err := os.Stat(path)
	if err != nil {
		return parser.SourceFingerprint{}, err
	}
	return parser.SourceFingerprint{
		Key:     path,
		Size:    info.Size(),
		MTimeNS: codex.CodexEffectiveMtime(path, info.ModTime().UnixNano()),
		Hash:    "verified:" + filepath.Base(path),
	}, nil
}

type countingDBProvider struct {
	parser.Provider
	discovered *atomic.Int32
	parses     *atomic.Int32
	wait       <-chan struct{}
	waitFor    func(string) bool
}

func (p countingDBProvider) DiscoverEach(ctx context.Context, yield func(parser.SourceRef) error) error {
	return p.Provider.(parser.StreamingDiscoverer).DiscoverEach(ctx, func(source parser.SourceRef) error {
		if p.discovered != nil {
			p.discovered.Add(1)
		}
		return yield(source)
	})
}

func (p countingDBProvider) Parse(ctx context.Context, req parser.ParseRequest) (parser.ParseOutcome, error) {
	if p.wait != nil && (p.waitFor == nil || p.waitFor(filepath.Base(req.Source.DisplayPath))) {
		select {
		case <-p.wait:
		case <-ctx.Done():
			return parser.ParseOutcome{}, ctx.Err()
		}
	}
	if p.parses != nil {
		p.parses.Add(1)
	}
	return p.Provider.Parse(ctx, req)
}

type CountingDBFactory struct {
	parser.ProviderFactory
	Discovered *atomic.Int32
	Parses     *atomic.Int32
	Wait       <-chan struct{}
	WaitFor    func(string) bool
}

func (f CountingDBFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	return countingDBProvider{f.ProviderFactory.NewProvider(cfg), f.Discovered, f.Parses, f.Wait, f.WaitFor}
}
