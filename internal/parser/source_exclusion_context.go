package parser

import "context"

type (
	sourcePathExcludedKey  struct{}
	sourcePathCheckOnlyKey struct{}
)

// WithSourcePathCheckOnly classifies a source without consuming change-tracker state.
func WithSourcePathCheckOnly(ctx context.Context) context.Context {
	return context.WithValue(ctx, sourcePathCheckOnlyKey{}, true)
}

func sourcePathCheckOnly(ctx context.Context) bool {
	checkOnly, _ := ctx.Value(sourcePathCheckOnlyKey{}).(bool)
	return checkOnly
}

// WithSourcePathExcluded supplies the local source policy to discovery.
func WithSourcePathExcluded(ctx context.Context, excluded func(AgentType, string, string) bool) context.Context {
	return context.WithValue(ctx, sourcePathExcludedKey{}, excluded)
}

func sourcePathExcluded(ctx context.Context, agent AgentType, root, path string) bool {
	excluded, _ := ctx.Value(sourcePathExcludedKey{}).(func(AgentType, string, string) bool)
	return excluded != nil && excluded(agent, root, path)
}

func hasSourcePathExclusion(ctx context.Context) bool {
	excluded, _ := ctx.Value(sourcePathExcludedKey{}).(func(AgentType, string, string) bool)
	return excluded != nil
}
