package pi

import (
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest"
)

// factoryFor returns nil for an agent that this package does not parse.
func factoryFor(agent parser.AgentType) func(parser.AgentDef) parser.ProviderFactory {
	switch agent {
	case parser.AgentOMP,
		parser.AgentOMO,
		parser.AgentStepCode,
		parser.AgentDirectAPI,
		parser.AgentPi,
		parser.AgentPrimeAgent:
		return NewProviderFactory
	case parser.AgentPiRoam:
		return NewPiRoamProviderFactory
	default:
		return nil
	}
}

func newTestProvider(agent parser.AgentType, cfg parser.ProviderConfig) (parser.Provider, bool) {
	return parsertest.NewProvider(factoryFor(agent), agent, cfg)
}
