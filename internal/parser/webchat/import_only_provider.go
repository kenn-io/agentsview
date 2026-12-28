package webchat

import (
	"context"

	"go.kenn.io/agentsview/internal/parser"
)

type importOnlyProviderFactory struct {
	def parser.AgentDef
}

func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return importOnlyProviderFactory{def: parser.CloneAgentDef(def)}
}

func (f importOnlyProviderFactory) Definition() parser.AgentDef {
	return parser.CloneAgentDef(f.def)
}

func (f importOnlyProviderFactory) Capabilities() parser.Capabilities {
	return parser.Capabilities{Content: importOnlyContentCapabilities(f.def.Type)}
}

// importOnlyContentCapabilities declares what each export or Sync parser
// extracts. Chat apps have no working directory or git branch.
func importOnlyContentCapabilities(agent parser.AgentType) parser.ContentCapabilities {
	caps := parser.ContentCapabilities{
		FirstMessage: parser.CapabilitySupported,
		SessionName:  parser.CapabilitySupported,
		Cwd:          parser.CapabilityNotApplicable,
		GitBranch:    parser.CapabilityNotApplicable,
	}
	switch agent {
	case parser.AgentChatGPT:
		caps.Thinking = parser.CapabilitySupported
		caps.ToolCalls = parser.CapabilitySupported
		caps.ToolResultEvents = parser.CapabilitySupported
		caps.Model = parser.CapabilitySupported
	case parser.AgentClaudeAI:
		caps.Thinking = parser.CapabilitySupported
	case parser.AgentGrokWeb:
		caps.Model = parser.CapabilitySupported
	default:
		// Gemini Apps Takeout and Sync records carry only prompt and reply text.
	}
	return caps
}

func (f importOnlyProviderFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	cfg = cfg.Clone()
	base := importOnlyProvider{
		Def:    parser.CloneAgentDef(f.def),
		Caps:   f.Capabilities(),
		Config: cfg,
	}

	switch f.def.Type {
	case parser.AgentChatGPT:
		return &chatGPTImportOnlyProvider{importOnlyProvider: base}
	case parser.AgentClaudeAI:
		return &claudeAIImportOnlyProvider{importOnlyProvider: base}
	case parser.AgentGeminiApps:
		return &geminiAppsImportOnlyProvider{importOnlyProvider: base}
	default:
		return &base
	}
}

type importOnlyProvider struct {
	parser.ProviderBase
}

func (p *importOnlyProvider) Parse(
	context.Context,
	parser.ParseRequest,
) (parser.ParseOutcome, error) {
	return parser.ParseOutcome{}, p.Unsupported(parser.ProviderFeatureParse)
}

type chatGPTImportOnlyProvider struct {
	importOnlyProvider
}

type claudeAIImportOnlyProvider struct {
	importOnlyProvider
}

type geminiAppsImportOnlyProvider struct {
	importOnlyProvider
}
