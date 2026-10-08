package parser

import (
	"context"

	"go.kenn.io/agentsview/internal/modelalias"
)

// modelAliasesContextKey carries the operator's model alias
// table into parsers. The table is engine-lifetime state: it is
// loaded once from the data directory and read-only during a
// sync, so a context value reaches every parse without the
// engine re-reading the file per source.
type modelAliasesContextKey struct{}

// modelLookup is the carried value: two closures and nothing
// else. Both are nil when no alias table is configured, which is
// every path that is not a local filesystem sync.
type modelLookup struct {
	resolve func(key string) string
	record  func(key string)
}

// WithModelAliases attaches an alias table to the context. A nil
// or empty table returns the context unchanged, so a parser
// without the capability pays nothing.
func WithModelAliases(
	ctx context.Context, aliases *modelalias.Table,
) context.Context {
	if aliases == nil {
		return ctx
	}
	return context.WithValue(ctx, modelAliasesContextKey{}, modelLookup{
		resolve: aliases.Resolve,
		record:  aliases.Record,
	})
}

// modelAliasesFor returns the lookup carried on ctx, or a zero
// value when absent.
func modelAliasesFor(ctx context.Context) modelLookup {
	if ctx == nil {
		return modelLookup{}
	}
	lookup, _ := ctx.Value(modelAliasesContextKey{}).(modelLookup)
	return lookup
}

// ResolveModelAlias returns the reportable name an alias table
// attached to ctx assigns key, or "" when no table is attached
// or the key has no entry.
func ResolveModelAlias(ctx context.Context, key string) string {
	if lookup := modelAliasesFor(ctx); lookup.resolve != nil {
		return lookup.resolve(key)
	}
	return ""
}

// RecordModelAlias records a key the parser met, so the
// operator's alias file grows as new opaque keys appear. It is
// a no-op when no table is attached.
func RecordModelAlias(ctx context.Context, key string) {
	if lookup := modelAliasesFor(ctx); lookup.record != nil {
		lookup.record(key)
	}
}
