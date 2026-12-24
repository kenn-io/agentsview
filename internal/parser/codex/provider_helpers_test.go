package codex

import (
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest"
)

// factoryFor returns nil for an agent that this package does not parse.
func factoryFor(agent parser.AgentType) func(parser.AgentDef) parser.ProviderFactory {
	switch agent {
	case parser.AgentCodex:
		return NewProviderFactory
	case parser.AgentTraeX:
		return NewTraeXProviderFactory
	case parser.AgentAugureCode:
		return NewAugureCodeProviderFactory
	case parser.AgentInterpreter:
		return NewOpenInterpreterProviderFactory
	case parser.AgentCodexCloud:
		return NewCodexCloudProviderFactory
	default:
		return nil
	}
}

func newTestProvider(agent parser.AgentType, cfg parser.ProviderConfig) (parser.Provider, bool) {
	return parsertest.NewProvider(factoryFor(agent), agent, cfg)
}

func testFactoryFor(agent parser.AgentType) (parser.ProviderFactory, bool) {
	def, ok := parser.AgentByType(agent)
	newFactory := factoryFor(agent)
	if !ok || newFactory == nil {
		return nil, false
	}
	return newFactory(def), true
}
