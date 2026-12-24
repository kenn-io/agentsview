package sourceset

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

func TestProviderMigrationModesRestrictImportOnlyMode(t *testing.T) {
	t.Parallel()
	factory := testProviderFactory{
		def: parser.AgentDef{
			Type:        parser.AgentCodex,
			DisplayName: "Codex",
		},
	}
	modes := map[parser.AgentType]parser.ProviderMigrationMode{
		parser.AgentCodex: parser.ProviderMigrationImportOnly,
	}

	err := ValidateProviderMigrationModes([]parser.ProviderFactory{factory}, modes)
	require.Error(t, err)
	assert.Contains(t, err.Error(), string(parser.AgentCodex))
	assert.Contains(t, err.Error(), string(parser.ProviderMigrationImportOnly))
}

type testProviderFactory struct {
	def  parser.AgentDef
	caps parser.Capabilities
}

func (f testProviderFactory) Definition() parser.AgentDef {
	return parser.CloneAgentDef(f.def)
}

func (f testProviderFactory) Capabilities() parser.Capabilities {
	return f.caps
}

func (f testProviderFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	return &testProvider{
		Def:    parser.CloneAgentDef(f.def),
		Caps:   f.caps,
		Config: cfg.Clone(),
	}
}

type testProvider struct {
	parser.ProviderBase
}

func (p *testProvider) Parse(context.Context, parser.ParseRequest) (parser.ParseOutcome, error) {
	return parser.ParseOutcome{}, nil
}
