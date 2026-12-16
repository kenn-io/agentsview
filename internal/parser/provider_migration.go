package parser

import (
	"fmt"
	"maps"
)

// ProviderMigrationMode describes which runtime path owns a provider during
// the facade migration.
type ProviderMigrationMode string

const (
	ProviderMigrationProviderAuthoritative ProviderMigrationMode = "provider-authoritative"
	ProviderMigrationImportOnly            ProviderMigrationMode = "import-only"
)

var providerMigrationModes = map[AgentType]ProviderMigrationMode{
	AgentClaude:         ProviderMigrationProviderAuthoritative,
	AgentOpenClaude:     ProviderMigrationProviderAuthoritative,
	AgentCowork:         ProviderMigrationProviderAuthoritative,
	AgentCodex:          ProviderMigrationProviderAuthoritative,
	AgentTraeX:          ProviderMigrationProviderAuthoritative,
	AgentAugureCode:     ProviderMigrationProviderAuthoritative,
	AgentInterpreter:    ProviderMigrationProviderAuthoritative,
	AgentCopilot:        ProviderMigrationProviderAuthoritative,
	AgentGemini:         ProviderMigrationProviderAuthoritative,
	AgentGeminiApps:     ProviderMigrationImportOnly,
	AgentGrokWeb:        ProviderMigrationImportOnly,
	AgentOpenHands:      ProviderMigrationProviderAuthoritative,
	AgentCursor:         ProviderMigrationProviderAuthoritative,
	AgentCursorIDE:      ProviderMigrationProviderAuthoritative,
	AgentMiMoCode:       ProviderMigrationProviderAuthoritative,
	AgentOpenCode:       ProviderMigrationProviderAuthoritative,
	AgentOpenCodeReview: ProviderMigrationProviderAuthoritative,
	AgentKilo:           ProviderMigrationProviderAuthoritative,
	AgentKiloLegacy:     ProviderMigrationProviderAuthoritative,
	AgentIcodemate:      ProviderMigrationProviderAuthoritative,
	AgentIflow:          ProviderMigrationProviderAuthoritative,
	AgentAmp:            ProviderMigrationProviderAuthoritative,
	AgentJunie:          ProviderMigrationProviderAuthoritative,
	AgentZencoder:       ProviderMigrationProviderAuthoritative,
	AgentVSCodeCopilot:  ProviderMigrationProviderAuthoritative,
	AgentWindsurf:       ProviderMigrationProviderAuthoritative,
	AgentTrae:           ProviderMigrationProviderAuthoritative,
	AgentVSCopilot:      ProviderMigrationProviderAuthoritative,
	AgentPi:             ProviderMigrationProviderAuthoritative,
	AgentOMO:            ProviderMigrationProviderAuthoritative,
	AgentFx:             ProviderMigrationProviderAuthoritative,
	AgentTau:            ProviderMigrationProviderAuthoritative,
	AgentPrimeAgent:     ProviderMigrationProviderAuthoritative,
	AgentQwen:           ProviderMigrationProviderAuthoritative,
	AgentCommandCode:    ProviderMigrationProviderAuthoritative,
	AgentDeepSeekTUI:    ProviderMigrationProviderAuthoritative,
	AgentOpenClaw:       ProviderMigrationProviderAuthoritative,
	AgentQClaw:          ProviderMigrationProviderAuthoritative,
	AgentKimi:           ProviderMigrationProviderAuthoritative,
	AgentKimiWork:       ProviderMigrationProviderAuthoritative,
	AgentClaudeAI:       ProviderMigrationImportOnly,
	AgentChatGPT:        ProviderMigrationImportOnly,
	AgentKiro:           ProviderMigrationProviderAuthoritative,
	AgentKiroIDE:        ProviderMigrationProviderAuthoritative,
	AgentCortex:         ProviderMigrationProviderAuthoritative,
	AgentHermes:         ProviderMigrationProviderAuthoritative,
	AgentAugureDesktop:  ProviderMigrationProviderAuthoritative,
	AgentGrok:           ProviderMigrationProviderAuthoritative,
	AgentFactory:        ProviderMigrationProviderAuthoritative,
	AgentGoose:          ProviderMigrationProviderAuthoritative,
	AgentWorkBuddy:      ProviderMigrationProviderAuthoritative,
	AgentCodeBuddy:      ProviderMigrationProviderAuthoritative,
	AgentForge:          ProviderMigrationProviderAuthoritative,
	AgentDevin:          ProviderMigrationProviderAuthoritative,
	AgentPiebald:        ProviderMigrationProviderAuthoritative,
	AgentWarp:           ProviderMigrationProviderAuthoritative,
	AgentPositron:       ProviderMigrationProviderAuthoritative,
	AgentPositAssistant: ProviderMigrationProviderAuthoritative,
	AgentZCode:          ProviderMigrationProviderAuthoritative,
	AgentAntigravity:    ProviderMigrationProviderAuthoritative,
	AgentAntigravityCLI: ProviderMigrationProviderAuthoritative,
	AgentVibe:           ProviderMigrationProviderAuthoritative,
	AgentZed:            ProviderMigrationProviderAuthoritative,
	AgentDelta:          ProviderMigrationProviderAuthoritative,
	AgentQwenPaw:        ProviderMigrationProviderAuthoritative,
	AgentGptme:          ProviderMigrationProviderAuthoritative,
	AgentQoder:          ProviderMigrationProviderAuthoritative,
	AgentShelley:        ProviderMigrationProviderAuthoritative,
	AgentAider:          ProviderMigrationProviderAuthoritative,
	AgentOMP:            ProviderMigrationProviderAuthoritative,
	AgentStepCode:       ProviderMigrationProviderAuthoritative,
	AgentDirectAPI:      ProviderMigrationProviderAuthoritative,
	AgentEvener:         ProviderMigrationProviderAuthoritative,
	AgentMusePersonal:   ProviderMigrationProviderAuthoritative,
	AgentReasonix:       ProviderMigrationProviderAuthoritative,
	AgentRooCode:        ProviderMigrationProviderAuthoritative,
	AgentCline:          ProviderMigrationProviderAuthoritative,
	AgentPoolside:       ProviderMigrationProviderAuthoritative,
	AgentOmnigent:       ProviderMigrationProviderAuthoritative,
	AgentCodebuff:       ProviderMigrationProviderAuthoritative,
	AgentCrush:          ProviderMigrationProviderAuthoritative,
	AgentMuse:           ProviderMigrationProviderAuthoritative,

	AgentDeepSeekHarness: ProviderMigrationProviderAuthoritative,
	AgentCodexCloud:      ProviderMigrationProviderAuthoritative,
	AgentFreebuffDesktop: ProviderMigrationProviderAuthoritative,
}

// ProviderMigrationModes returns the current provider migration manifest.
func ProviderMigrationModes() map[AgentType]ProviderMigrationMode {
	modes := make(map[AgentType]ProviderMigrationMode, len(providerMigrationModes))
	maps.Copy(modes, providerMigrationModes)
	return modes
}

// ValidateProviderMigrationModes checks that provider factories and the
// migration manifest move in lockstep during the staged facade migration.
func ValidateProviderMigrationModes(
	factories []ProviderFactory,
	modes map[AgentType]ProviderMigrationMode,
) error {
	seen := make(map[AgentType]bool, len(factories))
	for _, factory := range factories {
		def := factory.Definition()
		seen[def.Type] = true

		mode, ok := modes[def.Type]
		if !ok {
			return fmt.Errorf("%s: missing provider migration mode", def.Type)
		}
		if err := validateProviderMigrationMode(factory, mode); err != nil {
			return err
		}
	}

	for agent := range modes {
		if !seen[agent] {
			return fmt.Errorf("%s: provider migration mode has no factory", agent)
		}
	}
	return nil
}

func validateProviderMigrationMode(
	factory ProviderFactory,
	mode ProviderMigrationMode,
) error {
	def := factory.Definition()
	switch mode {
	case ProviderMigrationProviderAuthoritative:
		caps := factory.Capabilities().Source
		if caps.DiscoverSources != CapabilitySupported {
			return fmt.Errorf(
				"%s: %s requires provider source discovery",
				def.Type, mode,
			)
		}
		if caps.FindSource != CapabilitySupported {
			return fmt.Errorf(
				"%s: %s requires provider source lookup",
				def.Type, mode,
			)
		}
		if caps.StreamingDiscovery == CapabilitySupported {
			provider := factory.NewProvider(ProviderConfig{})
			if sourceSetProvider, ok := provider.(*SourceSetProvider); ok {
				if _, ok := sourceSetProvider.sources.(StreamingDiscoverer); !ok {
					return fmt.Errorf(
						"%s: streaming discovery capability requires underlying source set StreamingDiscoverer",
						def.Type,
					)
				}
			}
			if _, ok := provider.(StreamingDiscoverer); !ok {
				return fmt.Errorf(
					"%s: streaming discovery capability requires StreamingDiscoverer",
					def.Type,
				)
			}
			if caps.SharedContainerSource == CapabilitySupported {
				if sourceSetProvider, ok := provider.(*SourceSetProvider); ok {
					if _, ok := sourceSetProvider.sources.(ReconciliationSourceResolver); !ok {
						return fmt.Errorf(
							"%s: shared-container streaming requires underlying source set exact reconciliation rehydration",
							def.Type,
						)
					}
				}
				if _, ok := provider.(ReconciliationSourceResolver); !ok {
					return fmt.Errorf(
						"%s: shared-container streaming requires exact reconciliation rehydration",
						def.Type,
					)
				}
			}
		}
		if caps.S3Discovery == CapabilitySupported {
			provider := factory.NewProvider(ProviderConfig{})
			if _, ok := provider.(S3Provider); !ok {
				return fmt.Errorf(
					"%s: S3 discovery capability requires S3Provider",
					def.Type,
				)
			}
		}
	case ProviderMigrationImportOnly:
		if !isImportOnlyAgentType(def.Type) {
			return fmt.Errorf(
				"%s: %s is only valid for import-only providers",
				def.Type,
				ProviderMigrationImportOnly,
			)
		}
	default:
		return fmt.Errorf("%s: invalid provider migration mode %q", def.Type, mode)
	}
	return nil
}

func isImportOnlyAgentType(agent AgentType) bool {
	switch agent {
	case AgentClaudeAI, AgentChatGPT, AgentGeminiApps, AgentGrokWeb:
		return true
	default:
		return false
	}
}

// IsAccountHostedAgent reports whether an agent stores conversations in an account.
func IsAccountHostedAgent(agent AgentType) bool {
	return agent == AgentCodexCloud || isImportOnlyAgentType(agent)
}
