// Package sourceset finds, watches, and fingerprints the files and databases
// that agents write.
//
// A SourceSet owns source resolution and parsing for one provider.
// SourceSetProvider wraps any SourceSet into a full parser.Provider, and
// SourceSetFactory builds those providers from an agent definition, its
// capabilities, and a source-set constructor. The agent parsers build on these,
// so that code that only needs session types does not depend on them.
package sourceset

import (
	"context"

	"go.kenn.io/agentsview/internal/parser"
)

// MaterializedFileSource is the Opaque payload for a session whose bytes were
// materialized to a local file outside any configured root -- an S3 object
// fetched to a temp dir. A source set resolves it straight to its Path, so
// provider.Parse can parse the file without re-deriving identity from a
// configured-root layout (the materialized path may not match the provider's
// on-disk convention). The caller supplies the project via SourceRef.ProjectHint
// and applies any source-identity rewrite to the parsed results.
type MaterializedFileSource struct {
	Path string
}

// SourceSet is the source-resolution and parse core that a Provider delegates
// to. It is the Provider interface minus the Definition/Capabilities/config
// plumbing (supplied by SourceSetProvider) and minus ParseIncremental (which
// falls through to the ProviderBase "unsupported" default until a base needs
// it).
type SourceSet interface {
	Discover(context.Context) ([]parser.SourceRef, error)
	WatchPlan(context.Context) (parser.WatchPlan, error)
	SourcesForChangedPath(
		context.Context, parser.ChangedPathRequest,
	) ([]parser.SourceRef, error)
	FindSource(context.Context, parser.FindSourceRequest) (parser.SourceRef, bool, error)
	Fingerprint(context.Context, parser.SourceRef) (parser.SourceFingerprint, error)
	Parse(context.Context, parser.ParseRequest) (parser.ParseOutcome, error)
}

// SourceSetProvider adapts a SourceSet to the Provider interface. It supplies
// the AgentDef/Capabilities/config carried by ProviderBase, forwards the source
// methods to the SourceSet, and applies the two provider-level normalizations
// every provider performs: raw-session-ID injection on FindSource and the
// machine fallback on Parse. ParseIncremental is inherited from ProviderBase
// (unsupported) until a base opts in.
type SourceSetProvider struct {
	parser.ProviderBase
	Sources SourceSet
}

var _ parser.StreamingDiscoverer = (*SourceSetProvider)(nil)

func (p *SourceSetProvider) Discover(ctx context.Context) ([]parser.SourceRef, error) {
	return p.Sources.Discover(ctx)
}

func (p *SourceSetProvider) DiscoverEach(
	ctx context.Context, yield func(parser.SourceRef) error,
) error {
	discoverer, ok := p.Sources.(parser.StreamingDiscoverer)
	if !ok {
		return parser.UnsupportedProviderFeatureError{
			Provider: p.Def.Type,
			Feature:  "streaming discovery",
		}
	}
	return discoverer.DiscoverEach(ctx, yield)
}

// DiscoverScopesEach preserves bounded traversal when the source set supports it.
func (p *SourceSetProvider) DiscoverScopesEach(
	ctx context.Context, scopes []parser.ReconciliationScope, yield func(parser.SourceRef) error,
) error {
	if scoped, ok := p.Sources.(parser.ScopedStreamingDiscoverer); ok {
		return scoped.DiscoverScopesEach(ctx, scopes, yield)
	}
	return parser.UnsupportedProviderFeatureError{Provider: p.Def.Type, Feature: parser.ProviderFeatureScopedDiscovery}
}

func (p *SourceSetProvider) WatchPlan(ctx context.Context) (parser.WatchPlan, error) {
	return p.Sources.WatchPlan(ctx)
}

func (p *SourceSetProvider) WatchRoots(
	ctx context.Context,
) ([]parser.WatchRoot, error) {
	if planner, ok := p.Sources.(parser.WatchRootPlanner); ok {
		return planner.WatchRoots(ctx)
	}
	plan, err := p.Sources.WatchPlan(ctx)
	if err != nil {
		return nil, err
	}
	return parser.WatchRootMetadata(plan.Roots), nil
}

func (p *SourceSetProvider) SourcesForChangedPath(
	ctx context.Context,
	req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	return p.Sources.SourcesForChangedPath(ctx, req)
}

func (p *SourceSetProvider) ChangedPathRelevance(
	ctx context.Context, req parser.ChangedPathRequest,
) (parser.ChangedPathRelevance, error) {
	resolver, ok := p.Sources.(parser.ChangedPathRelevanceProvider)
	if !ok {
		return parser.ChangedPathUnclassified, nil
	}
	return resolver.ChangedPathRelevance(ctx, req)
}

// reconciliationContainerTopologyProvider is implemented by source sets whose
// members are virtual children of a physical container. The provider-level
// scope resolver widens a request naming the container, a sidecar, or one
// member to the container's whole membership; without it a container-path
// request would prove only the bare path, which admits no member source and
// pages no member row — a successful no-op over sessions the caller asked
// about.
type reconciliationContainerTopologyProvider interface {
	ReconciliationContainer(requested string) (string, bool)
}

// ResolveReconciliationScopes applies the source set's container topology
// when it declares one, and otherwise inherits the generic directory plan.
func (p *SourceSetProvider) ResolveReconciliationScopes(
	ctx context.Context, req parser.ReconciliationScopeRequest,
) (parser.ReconciliationScopePlan, error) {
	topology, ok := p.Sources.(reconciliationContainerTopologyProvider)
	if !ok {
		return p.ProviderBase.ResolveReconciliationScopes(ctx, req)
	}
	if err := parser.ValidateReconciliationScopeRoots(
		p.Def.Type, p.Config.Roots, req.Roots,
	); err != nil {
		return parser.ReconciliationScopePlan{}, err
	}
	return parser.ContainerAwareReconciliationScopePlan(
		p.Config.Roots, req.Roots, topology.ReconciliationContainer,
	), nil
}

func (p *SourceSetProvider) StoredSourceHintScopes(
	req parser.ChangedPathRequest,
) []parser.StoredSourceHintScope {
	resolver, ok := p.Sources.(parser.StoredSourceHintScopeProvider)
	if !ok {
		return nil
	}
	return resolver.StoredSourceHintScopes(req)
}

func (p *SourceSetProvider) StoredMemberFreshnessContainer(
	path string,
) (string, bool) {
	resolver, ok := p.Sources.(parser.StoredMemberFreshnessContainerResolver)
	if !ok {
		return "", false
	}
	return resolver.StoredMemberFreshnessContainer(path)
}

func (p *SourceSetProvider) FindSource(
	ctx context.Context,
	req parser.FindSourceRequest,
) (parser.SourceRef, bool, error) {
	return p.Sources.FindSource(
		ctx, parser.ProviderFindRequestWithRawSessionID(p.Def, req),
	)
}

func (p *SourceSetProvider) Fingerprint(
	ctx context.Context,
	source parser.SourceRef,
) (parser.SourceFingerprint, error) {
	return p.Sources.Fingerprint(ctx, source)
}

func (p *SourceSetProvider) Parse(
	ctx context.Context,
	req parser.ParseRequest,
) (parser.ParseOutcome, error) {
	req.Machine = parser.FirstNonEmptyJSONLString(req.Machine, p.Config.Machine)
	return p.Sources.Parse(ctx, req)
}

// ParseEach parses req through p and passes every result to yield in order.
// A container built by NewMultiSessionProviderFactory yields each member as
// soon as it is parsed; every other provider parses through Parse first. The
// returned outcome carries the source-level fields and no Results. A yield
// error stops the parse and is returned unchanged.
func ParseEach(
	ctx context.Context, p parser.Provider, req parser.ParseRequest,
	yield func(parser.ParseResultOutcome) error,
) (parser.ParseOutcome, error) {
	if sp, ok := p.(*SourceSetProvider); ok {
		if streaming, ok := sp.Sources.(multiSessionStreamingSourceSet); ok {
			req.Machine = parser.FirstNonEmptyJSONLString(req.Machine, sp.Config.Machine)
			return streaming.parseEach(ctx, req, yield)
		}
	}
	outcome, err := p.Parse(ctx, req)
	if err != nil {
		return parser.ParseOutcome{}, err
	}
	for _, result := range outcome.Results {
		if err := yield(result); err != nil {
			return parser.ParseOutcome{}, err
		}
	}
	outcome.Results = nil
	return outcome, nil
}

func (p *SourceSetProvider) SourceForReconciliation(
	ctx context.Context, path, project string,
) (parser.SourceRef, bool, error) {
	resolver, ok := p.Sources.(parser.ReconciliationSourceResolver)
	if !ok {
		return parser.SourceRef{}, false, nil
	}
	return resolver.SourceForReconciliation(ctx, path, project)
}

func (p *SourceSetProvider) SourceForReconciliationWithState(
	ctx context.Context, path, project string, state parser.ReconciliationSourceState,
) (parser.SourceRef, bool, error) {
	resolver, ok := p.Sources.(parser.ReconciliationSourceStateResolver)
	if !ok {
		return p.SourceForReconciliation(ctx, path, project)
	}
	return resolver.SourceForReconciliationWithState(ctx, path, project, state)
}

func (p *SourceSetProvider) ReconciliationSourceState(ctx context.Context,
	source parser.SourceRef,
) (parser.ReconciliationSourceState, bool) {
	provider, ok := p.Sources.(parser.ReconciliationSourceStateProvider)
	if !ok {
		return parser.ReconciliationSourceState{}, false
	}
	return provider.ReconciliationSourceState(ctx, source)
}

func (p *SourceSetProvider) ApplyReconciliationSourceState(ctx context.Context,
	source *parser.SourceRef, state parser.ReconciliationSourceState,
) error {
	provider, ok := p.Sources.(parser.ReconciliationSourceStateProvider)
	if !ok {
		if state.Version == 0 {
			return nil
		}
		return parser.UnsupportedProviderFeatureError{
			Provider: p.Def.Type, Feature: "reconciliation source state",
		}
	}
	return provider.ApplyReconciliationSourceState(ctx, source, state)
}

func (p *SourceSetProvider) ReconciliationMemberIdentity(
	fullSessionID string,
) string {
	resolver, ok := p.Sources.(parser.ReconciliationMemberIdentityResolver)
	if !ok {
		return ""
	}
	return resolver.ReconciliationMemberIdentity(fullSessionID)
}

func (p *SourceSetProvider) PersistentArchiveSource(
	path string, fullSessionID string,
) (string, bool) {
	resolver, ok := p.Sources.(parser.PersistentArchiveSourceResolver)
	if !ok {
		return "", false
	}
	return resolver.PersistentArchiveSource(path, fullSessionID)
}

// MultiFileStatHasher is the optional inner-source-set shape of
// parser.MultiFileStatHasher. A SourceSet-backed base that owns a
// multi-file on-disk layout (currently codebuffSourceSet) implements
// ComputeMultiFileStatHash on the inner SourceSet, and SourceSetProvider
// forwards that method here so the engine's provider-level type
// assertion against MultiFileStatHasher succeeds. Without the
// forwarding, the provider wrapping the hasher leaves the engine's
// providerStatHashers cache empty and the per-component freshness
// digest is never populated for any multi-file agent.

// ComputeMultiFileStatHash implements parser.MultiFileStatHasher by
// delegating to the wrapped SourceSet when it advertises the optional
// hasher shape. Returns 0 when the inner source set is single-file
// (Claude, Codex, Roocode, ...) and the engine should keep using the
// existing size/mtime composite freshness path.
func (p *SourceSetProvider) ComputeMultiFileStatHash(chatPath string) uint64 {
	hasher, ok := p.Sources.(parser.MultiFileStatHasher)
	if !ok {
		return 0
	}
	return hasher.ComputeMultiFileStatHash(chatPath)
}

// SourceSetFactory is the generic ProviderFactory for any SourceSet-backed
// provider. build constructs the SourceSet from the cloned per-provider config
// (roots, machine, path rewriter), so a base captures whatever config it needs
// in a closure rather than threading it through a struct.
type SourceSetFactory struct {
	def   parser.AgentDef
	caps  parser.Capabilities
	build func(cfg parser.ProviderConfig) SourceSet
}

// NewSourceSetFactory advertises StreamingDiscovery up front because every
// source-set base streams. A wrapper still cannot invent streaming for a
// collecting source set: NewProvider downgrades the capability when the built
// SourceSet does not implement StreamingDiscoverer.
func NewSourceSetFactory(
	def parser.AgentDef,
	caps parser.Capabilities,
	build func(cfg parser.ProviderConfig) SourceSet,
) parser.ProviderFactory {
	caps.Source.StreamingDiscovery = parser.CapabilitySupported
	return SourceSetFactory{
		def:   parser.CloneAgentDef(def),
		caps:  withWatchRootPlanningCapability(caps),
		build: build,
	}
}

func (f SourceSetFactory) Definition() parser.AgentDef {
	return parser.CloneAgentDef(f.def)
}

func (f SourceSetFactory) Capabilities() parser.Capabilities {
	return f.caps
}

func (f SourceSetFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	cfg = cfg.Clone()
	sources := f.build(cfg)
	caps := f.caps
	if _, ok := sources.(parser.StreamingDiscoverer); !ok {
		caps.Source.StreamingDiscovery = parser.CapabilityUnsupported
	}
	if _, ok := sources.(parser.ReconciliationSourceResolver); !ok {
		caps.Source.SharedContainerSource = parser.CapabilityUnsupported
	}
	if _, ok := sources.(parser.StoredSourceHintScopeProvider); !ok {
		caps.Source.StoredSourceHints = parser.CapabilityUnsupported
	}
	return &SourceSetProvider{
		Def:     parser.CloneAgentDef(f.def),
		Caps:    caps,
		Config:  cfg,
		Sources: sources,
	}
}
