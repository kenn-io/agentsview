package omnigent

import (
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest"
)

func newTestProvider(agent parser.AgentType, cfg parser.ProviderConfig) (parser.Provider, bool) {
	return parsertest.NewProvider(NewProviderFactory, agent, cfg)
}

func testFactoryFor(agent parser.AgentType) (parser.ProviderFactory, bool) {
	def, ok := parser.AgentByType(agent)
	if !ok {
		return nil, false
	}
	return NewProviderFactory(def), true
}
