package syncfixture

import (
	"context"
	"errors"
	"sync/atomic"

	"go.kenn.io/agentsview/internal/parser"
)

type StreamingProvider struct {
	parser.ProviderBase
	DiscoverCalls     atomic.Int32
	ChangedPathCalls  atomic.Int32
	ParseCalls        atomic.Int32
	DiscoverStarted   chan<- struct{}
	DiscoverRelease   <-chan struct{}
	ParseStarted      chan<- struct{}
	ParseRelease      <-chan struct{}
	ParseCancel       context.CancelFunc
	ParseForce        atomic.Bool
	Source            *parser.SourceRef
	ParseErr          error
	FingerprintErr    error
	ParseOutcome      parser.ParseOutcome
	SourceFingerprint parser.SourceFingerprint
	AllowDiscover     bool
	AllowFindSource   bool
}

func (provider *StreamingProvider) Discover(context.Context) ([]parser.SourceRef, error) {
	provider.DiscoverCalls.Add(1)
	if provider.AllowDiscover && provider.Source != nil {
		return []parser.SourceRef{*provider.Source}, nil
	}
	return nil, errors.New("collecting discovery must not run")
}

func (provider *StreamingProvider) DiscoverEach(
	ctx context.Context, yield func(parser.SourceRef) error,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if provider.DiscoverStarted != nil {
		select {
		case provider.DiscoverStarted <- struct{}{}:
		default:
		}
	}
	if provider.DiscoverRelease != nil {
		select {
		case <-provider.DiscoverRelease:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if provider.Source != nil {
		return yield(*provider.Source)
	}
	return nil
}

func (provider *StreamingProvider) FindSource(
	_ context.Context, req parser.FindSourceRequest,
) (parser.SourceRef, bool, error) {
	if !provider.AllowFindSource || provider.Source == nil {
		return parser.SourceRef{}, false, nil
	}
	if req.StoredFilePath == provider.Source.DisplayPath ||
		req.FingerprintKey == provider.Source.FingerprintKey {
		return *provider.Source, true, nil
	}
	return parser.SourceRef{}, false, nil
}

func (*StreamingProvider) WatchPlan(context.Context) (parser.WatchPlan, error) {
	return parser.WatchPlan{}, nil
}

func (provider *StreamingProvider) SourcesForChangedPath(
	_ context.Context, req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	provider.ChangedPathCalls.Add(1)
	if provider.Source != nil && provider.Source.DisplayPath == req.Path {
		return []parser.SourceRef{*provider.Source}, nil
	}
	return nil, nil
}

func (provider *StreamingProvider) Fingerprint(
	context.Context, parser.SourceRef,
) (parser.SourceFingerprint, error) {
	if provider.FingerprintErr != nil {
		return parser.SourceFingerprint{}, provider.FingerprintErr
	}
	return provider.SourceFingerprint, nil
}

func (provider *StreamingProvider) Parse(
	ctx context.Context, req parser.ParseRequest,
) (parser.ParseOutcome, error) {
	provider.ParseCalls.Add(1)
	if provider.ParseStarted != nil {
		select {
		case provider.ParseStarted <- struct{}{}:
		default:
		}
	}
	if provider.ParseRelease != nil {
		select {
		case <-provider.ParseRelease:
		case <-ctx.Done():
			return parser.ParseOutcome{}, ctx.Err()
		}
	}
	provider.ParseForce.Store(req.ForceParse)
	if provider.ParseCancel != nil {
		provider.ParseCancel()
	}
	return provider.ParseOutcome, provider.ParseErr
}

type StreamingFactory struct{ Provider *StreamingProvider }

func (factory StreamingFactory) Definition() parser.AgentDef {
	return factory.Provider.Definition()
}

func (factory StreamingFactory) Capabilities() parser.Capabilities {
	return factory.Provider.Capabilities()
}

// PerCallScopeProviderBase builds the ProviderBase a factory hands to its
// per-call wrapper: the shared Def and Caps with this call's config. Shared
// test providers must never have Config written by NewProvider — sync workers
// construct providers concurrently, so the write races with the
// value-receiver reads of the embedded base (Definition, Capabilities).
func PerCallScopeProviderBase(
	shared parser.ProviderBase, cfg parser.ProviderConfig,
) parser.ProviderBase {
	return parser.ProviderBase{
		Def: shared.Def, Caps: shared.Caps, Config: cfg.Clone(),
	}
}

type ScopedStreamingProvider struct {
	*StreamingProvider
	scopes parser.ProviderBase
}

func (p ScopedStreamingProvider) ResolveReconciliationScopes(
	ctx context.Context, req parser.ReconciliationScopeRequest,
) (parser.ReconciliationScopePlan, error) {
	return p.scopes.ResolveReconciliationScopes(ctx, req)
}

func (factory StreamingFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	return ScopedStreamingProvider{
		StreamingProvider: factory.Provider,
		scopes:            PerCallScopeProviderBase(factory.Provider.ProviderBase, cfg),
	}
}
