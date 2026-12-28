package cortex

import (
	"context"
	"errors"
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

var (
	_ parser.Provider         = (*cortexProvider)(nil)
	_ parser.WatchRootPlanner = (*cortexProvider)(nil)
)

type cortexProviderFactory struct {
	def parser.AgentDef
}

func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return cortexProviderFactory{def: parser.CloneAgentDef(def)}
}

func (f cortexProviderFactory) Definition() parser.AgentDef {
	return parser.CloneAgentDef(f.def)
}

func (f cortexProviderFactory) Capabilities() parser.Capabilities {
	return cortexProviderCapabilities()
}

func (f cortexProviderFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	cfg = cfg.Clone()
	return &cortexProvider{
		Def:     parser.CloneAgentDef(f.def),
		Caps:    cortexProviderCapabilities(),
		Config:  cfg,
		sources: newCortexSourceSet(cfg.Roots),
	}
}

type cortexProvider struct {
	parser.ProviderBase
	sources sourceset.JSONLSourceSet
}

func (p *cortexProvider) Discover(ctx context.Context) ([]parser.SourceRef, error) {
	return p.sources.Discover(ctx)
}

func (p *cortexProvider) DiscoverEach(ctx context.Context, yield func(parser.SourceRef) error) error {
	return p.sources.DiscoverEach(ctx, yield)
}

func (p *cortexProvider) WatchPlan(ctx context.Context) (parser.WatchPlan, error) {
	return p.sources.WatchPlan(ctx)
}

func (p *cortexProvider) WatchRoots(
	ctx context.Context,
) ([]parser.WatchRoot, error) {
	return p.sources.WatchRoots(ctx)
}

func (p *cortexProvider) SourcesForChangedPath(
	ctx context.Context,
	req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	return p.sources.SourcesForChangedPath(ctx, req)
}

func (p *cortexProvider) FindSource(
	ctx context.Context,
	req parser.FindSourceRequest,
) (parser.SourceRef, bool, error) {
	return p.sources.FindSource(ctx, parser.ProviderFindRequestWithRawSessionID(p.Def, req))
}

func (p *cortexProvider) Fingerprint(
	ctx context.Context,
	source parser.SourceRef,
) (parser.SourceFingerprint, error) {
	return p.sources.Fingerprint(ctx, source)
}

func (p *cortexProvider) Parse(
	ctx context.Context,
	req parser.ParseRequest,
) (parser.ParseOutcome, error) {
	if err := ctx.Err(); err != nil {
		return parser.ParseOutcome{}, err
	}
	path, ok, err := p.sources.PathFromSource(ctx, req.Source)
	if err != nil {
		return parser.ParseOutcome{}, err
	}
	if !ok {
		return parser.ParseOutcome{}, errors.New("cortex source path unavailable")
	}
	machine := parser.FirstNonEmptyJSONLString(req.Machine, p.Config.Machine)
	sess, msgs, err := p.parseSession(ctx, path, machine)
	if err != nil {
		return parser.ParseOutcome{}, err
	}
	if sess == nil {
		return parser.ParseOutcome{
			ResultSetComplete: true,
			SkipReason:        parser.SkipNoSession,
		}, nil
	}
	if req.Fingerprint.Hash != "" {
		sess.File.Hash = req.Fingerprint.Hash
	}
	if req.Fingerprint.MTimeNS > 0 {
		sess.File.Mtime = req.Fingerprint.MTimeNS
	}
	return parser.ParseOutcome{
		Results: []parser.ParseResultOutcome{{
			Result: parser.ParseResult{
				Session:  *sess,
				Messages: msgs,
			},
			DataVersion: parser.DataVersionCurrent,
		}},
		ResultSetComplete: true,
	}, nil
}

func newCortexSourceSet(roots []string) sourceset.JSONLSourceSet {
	return sourceset.NewJSONLSourceSet(parser.AgentCortex, roots,
		sourceset.WithExtensions(".json"),
		sourceset.WithFollowSymlinkFiles(),
		sourceset.WithIncludePath(isCortexSourcePath),
		sourceset.WithSessionIDFromPath(cortexSessionIDFromPath),
		sourceset.WithProjectHint(func(root, path string) string { return "" }),
		// Cortex's .history.jsonl sidecar participates in source freshness, so
		// fold it into the shared fingerprint (size, mtime, and content hash)
		// via the framework companion hook instead of a bespoke Fingerprint.
		// WithContentHashing preserves the legacy per-agent file_hash, which a
		// resync would otherwise clear to NULL.
		sourceset.WithCompanionFiles(func(transcriptPath string) []string {
			return []string{HistoryCompanionPath(transcriptPath)}
		}),
		sourceset.WithCompanionTranscript(func(companionPath string) (string, bool) {
			stem, ok := strings.CutSuffix(companionPath, ".history.jsonl")
			return stem + ".json", ok
		}),
		sourceset.WithContentHashing(),
	)
}

func isCortexSourcePath(root, path string) bool {
	if !parser.SamePath(filepath.Dir(path), filepath.Clean(root)) {
		return false
	}
	return IsCortexSessionFile(filepath.Base(path))
}

func cortexSessionIDFromPath(root, path string) string {
	if !isCortexSourcePath(root, path) {
		return ""
	}
	return strings.TrimSuffix(filepath.Base(path), ".json")
}

func HistoryCompanionPath(path string) string {
	return strings.TrimSuffix(path, ".json") + ".history.jsonl"
}

func cortexProviderCapabilities() parser.Capabilities {
	source := sourceset.JSONLFileProviderSourceCapabilities()
	source.StreamingDiscovery = parser.CapabilitySupported
	source.WatchRoots = parser.CapabilitySupported
	return parser.Capabilities{
		Source: source,
		Content: parser.ContentCapabilities{
			FirstMessage: parser.CapabilitySupported,
			SessionName:  parser.CapabilitySupported,
			Cwd:          parser.CapabilitySupported,
			ToolCalls:    parser.CapabilitySupported,
			ToolResults:  parser.CapabilitySupported,
		},
	}
}
