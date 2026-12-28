package webchat

import (
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest"
)

// factoryFor returns nil for an agent that this package does not parse.
func factoryFor(agent parser.AgentType) func(parser.AgentDef) parser.ProviderFactory {
	switch agent {
	case parser.AgentClaudeAI,
		parser.AgentChatGPT,
		parser.AgentGeminiApps,
		parser.AgentGrokWeb:
		return NewProviderFactory
	default:
		return nil
	}
}

func newTestProvider(agent parser.AgentType, cfg parser.ProviderConfig) (parser.Provider, bool) {
	return parsertest.NewProvider(factoryFor(agent), agent, cfg)
}
