package syncfixture

import (
	"go.kenn.io/agentsview/internal/parser"
)

type RecordingProviderFactory struct {
	Inner   parser.ProviderFactory
	Configs *[]parser.ProviderConfig
}

func (f RecordingProviderFactory) Definition() parser.AgentDef {
	return f.Inner.Definition()
}

func (f RecordingProviderFactory) Capabilities() parser.Capabilities {
	return f.Inner.Capabilities()
}

func (f RecordingProviderFactory) NewProvider(
	cfg parser.ProviderConfig,
) parser.Provider {
	*f.Configs = append(*f.Configs, cfg)
	return f.Inner.NewProvider(cfg)
}
