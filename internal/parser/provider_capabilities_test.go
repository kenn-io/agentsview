package parser

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProviderCapabilitiesRequireWatchRootPlanner(t *testing.T) {
	t.Parallel()
	provider := &watchRootCapabilityTestProvider{
		Def: AgentDef{Type: "watch-root-test"},
		Caps: Capabilities{Source: SourceCapabilities{
			WatchRoots: CapabilitySupported,
		}},
		plan: WatchPlan{Roots: []WatchRoot{{Path: "/fallback"}}},
	}

	_, err := ResolveWatchRoots(t.Context(), provider)
	require.Error(t, err)
	require.ErrorIs(t, err, ErrUnsupportedProviderFeature)
	assert.Zero(t, provider.watchPlanCalls,
		"a false capability advertisement must not silently take the legacy path")
}

func TestProviderCapabilitiesFallbackWatchPlanRetainsOnlyRootMetadata(t *testing.T) {
	t.Parallel()
	provider := &watchRootCapabilityTestProvider{
		Def: AgentDef{Type: "legacy-watch-root-test"},
		plan: WatchPlan{Roots: []WatchRoot{{
			Path:         "/sessions",
			Recursive:    true,
			IncludeGlobs: []string{"*.jsonl"},
			ExcludeGlobs: []string{"*.tmp"},
			DebounceKey:  "legacy:sessions",
		}}},
	}

	roots, err := ResolveWatchRoots(t.Context(), provider)
	require.NoError(t, err)
	assert.Equal(t, []WatchRoot{{
		Path:        "/sessions",
		Recursive:   true,
		DebounceKey: "legacy:sessions",
	}}, roots)
	assert.Equal(t, 1, provider.watchPlanCalls)
}

type watchRootCapabilityTestProvider struct {
	ProviderBase
	plan           WatchPlan
	watchPlanCalls int
}

func (p *watchRootCapabilityTestProvider) WatchPlan(context.Context) (WatchPlan, error) {
	p.watchPlanCalls++
	return p.plan, nil
}

func (p *watchRootCapabilityTestProvider) Parse(
	context.Context,
	ParseRequest,
) (ParseOutcome, error) {
	return ParseOutcome{}, nil
}
