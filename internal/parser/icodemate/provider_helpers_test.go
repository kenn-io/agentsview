package icodemate

import (
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/opencode"
	"go.kenn.io/agentsview/internal/parsertest"
)

// factoryFor returns nil for an agent that this package does not parse.
func factoryFor(agent parser.AgentType) func(parser.AgentDef) parser.ProviderFactory {
	switch agent {
	case parser.AgentIcodemate:
		return NewProviderFactory
	case parser.AgentOpenCode:
		return opencode.NewProviderFactory
	case parser.AgentKilo:
		return opencode.NewKiloProviderFactory
	case parser.AgentMiMoCode:
		return opencode.NewMiMoCodeProviderFactory
	default:
		return nil
	}
}

func newTestProvider(agent parser.AgentType, cfg parser.ProviderConfig) (parser.Provider, bool) {
	return parsertest.NewProvider(factoryFor(agent), agent, cfg)
}
