package codebuff

import (
	"go.kenn.io/agentsview/internal/parser"
)

// factoryFor returns nil for an agent that this package does not parse.
func factoryFor(agent parser.AgentType) func(parser.AgentDef) parser.ProviderFactory {
	switch agent {
	case parser.AgentCodebuff:
		return NewProviderFactory
	default:
		return nil
	}
}

func testFactoryFor(agent parser.AgentType) (parser.ProviderFactory, bool) {
	def, ok := parser.AgentByType(agent)
	newFactory := factoryFor(agent)
	if !ok || newFactory == nil {
		return nil, false
	}
	return newFactory(def), true
}
