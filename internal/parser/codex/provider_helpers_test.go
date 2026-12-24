package codex

import (
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest"
)

func factoryFor(agent parser.AgentType) func(parser.AgentDef) parser.ProviderFactory {
	switch agent {
	case parser.AgentTraeX:
		return NewTraeXProviderFactory
	case parser.AgentAugureCode:
		return NewAugureCodeProviderFactory
	case parser.AgentInterpreter:
		return NewOpenInterpreterProviderFactory
	case parser.AgentCodexCloud:
		return NewCodexCloudProviderFactory
	default:
		return NewProviderFactory
	}
}

func newTestProvider(agent parser.AgentType, cfg parser.ProviderConfig) (parser.Provider, bool) {
	return parsertest.NewProvider(factoryFor(agent), agent, cfg)
}

func testFactoryFor(agent parser.AgentType) (parser.ProviderFactory, bool) {
	def, ok := parser.AgentByType(agent)
	if !ok {
		return nil, false
	}
	return factoryFor(agent)(def), true
}
