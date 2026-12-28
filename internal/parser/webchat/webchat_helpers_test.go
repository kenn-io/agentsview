package webchat

import (
	"errors"
	"io"

	_ "github.com/mattn/go-sqlite3"
	"go.kenn.io/agentsview/internal/parser"
)

// parseChatGPTExport parses a ChatGPT export through the ChatGPT import-only
// provider. It is the test harness replacement for the former
// ParseChatGPTExport free function.
func parseChatGPTExport(
	dir string,
	assets AssetResolver,
	onConversation func(parser.ParseResult) error,
) error {
	p, ok := newTestProvider(parser.AgentChatGPT, parser.ProviderConfig{})
	if !ok {
		return errors.New("chatgpt provider unavailable")
	}
	exporter, ok := p.(ChatGPTExportParser)
	if !ok {
		return errors.New("chatgpt provider does not support exports")
	}
	return exporter.ParseChatGPTExport(dir, assets, onConversation)
}

// parseClaudeAIExport parses a Claude.ai export through the Claude.ai
// import-only provider. It is the test harness replacement for the former
// ParseClaudeAIExport free function.
func parseClaudeAIExport(
	r io.Reader,
	onConversation func(parser.ParseResult) error,
) error {
	p, ok := newTestProvider(parser.AgentClaudeAI, parser.ProviderConfig{})
	if !ok {
		return errors.New("claude.ai provider unavailable")
	}
	exporter, ok := p.(ClaudeAIExportParser)
	if !ok {
		return errors.New("claude.ai provider does not support exports")
	}
	return exporter.ParseClaudeAIExport(r, failOnClaudeAIError(onConversation))
}

func failOnClaudeAIError(onConversation func(parser.ParseResult) error) func(parser.ParseResult, error) error {
	return func(result parser.ParseResult, err error) error {
		if err != nil {
			return err
		}
		return onConversation(result)
	}
}
