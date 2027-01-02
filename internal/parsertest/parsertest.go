// Package parsertest provides shared test helpers for stubbing
// agent definitions in the parser registry across test packages.
package parsertest

import (
	"slices"
	"testing"

	"go.kenn.io/agentsview/internal/parser"
)

// StubAgentDefs appends defs to the parser registry for the duration
// of the test and restores the original registry on cleanup. The
// registry is a package-level variable, so tests that stub it must not
// run in parallel with tests that read it.
func StubAgentDefs(tb testing.TB, defs ...parser.AgentDef) {
	tb.Helper()
	orig := slices.Clone(parser.Registry)
	parser.Registry = append(parser.Registry, defs...)
	tb.Cleanup(func() {
		parser.Registry = orig
	})
}

// NewProvider builds the provider of one agent for the tests of its package,
// which cannot use the providers package without an import cycle.
func NewProvider(
	newFactory func(parser.AgentDef) parser.ProviderFactory,
	agent parser.AgentType, cfg parser.ProviderConfig,
) (parser.Provider, bool) {
	def, ok := parser.AgentByType(agent)
	if !ok || newFactory == nil {
		return nil, false
	}
	return newFactory(def).NewProvider(cfg), true
}
