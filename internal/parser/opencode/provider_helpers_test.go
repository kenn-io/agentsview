package opencode

import (
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest"
)

func factoryFor(agent parser.AgentType) func(parser.AgentDef) parser.ProviderFactory {
	switch agent {
	case parser.AgentKilo:
		return NewKiloProviderFactory
	case parser.AgentMiMoCode:
		return NewMiMoCodeProviderFactory
	default:
		return NewProviderFactory
	}
}

func newTestProvider(agent parser.AgentType, cfg parser.ProviderConfig) (parser.Provider, bool) {
	return parsertest.NewProvider(factoryFor(agent), agent, cfg)
}
