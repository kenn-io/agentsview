package codebuff

import (
	"go.kenn.io/agentsview/internal/parser"
)

func testFactoryFor(agent parser.AgentType) (parser.ProviderFactory, bool) {
	def, ok := parser.AgentByType(agent)
	if !ok {
		return nil, false
	}
	return NewProviderFactory(def), true
}
