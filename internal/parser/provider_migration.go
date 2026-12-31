package parser

import (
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
	AgentPiRoam:         ProviderMigrationProviderAuthoritative,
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
	AgentAlma:           ProviderMigrationProviderAuthoritative,
	AgentOctop:          ProviderMigrationProviderAuthoritative,
	AgentRovo:           ProviderMigrationProviderAuthoritative,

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

func IsImportOnlyAgentType(agent AgentType) bool {
	switch agent {
	case AgentClaudeAI, AgentChatGPT, AgentGeminiApps, AgentGrokWeb:
		return true
	default:
		return false
	}
}

// IsAccountHostedAgent reports whether an agent stores conversations in an account.
func IsAccountHostedAgent(agent AgentType) bool {
	return agent == AgentCodexCloud || IsImportOnlyAgentType(agent)
}
