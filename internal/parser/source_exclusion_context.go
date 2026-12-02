package parser

import "context"

type sourcePathExcludedKey struct{}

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

// WithExcludedContentPathResolver supplies the same path mapping used during parsing.
func WithExcludedContentPathResolver(ctx context.Context, resolve func(string) (string, bool)) context.Context {
	return context.WithValue(ctx, excludedContentPathResolverKey{}, resolve)
}

type excludedContentPathResolverKey struct{}

func excludedContentPathResolver(ctx context.Context) func(string) (string, bool) {
	resolve, _ := ctx.Value(excludedContentPathResolverKey{}).(func(string) (string, bool))
	return resolve
}
