// Package providers builds the provider of every supported agent.
//
// It is the only package that imports all agent parsers. Code that needs only
// session types or registry data imports parser instead, so that an edit to
// one agent parser does not rebuild it.
package providers

import (
	"slices"
	"sync"

	"go.kenn.io/agentsview/internal/parser"
)

// Factories returns one provider factory for every registered agent.
func Factories() []parser.ProviderFactory {
	factories := make([]parser.ProviderFactory, 0, len(parser.Registry))
	for _, def := range parser.Registry {
		factories = append(factories, providerFactoryForDef(def))
	}
	return factories
}

// SharesSessionIDs reports whether agent's provider declares SharedSessionIDs,
// so its sessions may be stored under an AltSessionID.
func SharesSessionIDs(agent parser.AgentType) bool {
	def, ok := parser.AgentByType(agent)
	return ok && providerFactoryForDef(def).Capabilities().Source.SharedSessionIDs == parser.CapabilitySupported
}

// OwnsAppStore reports whether storedPath resolves to the provider's shared
// state.db store, either as a bare path or as a state.db#<id> member.
func OwnsAppStore(agent parser.AgentType, storedPath string) bool {
	def, ok := parser.AgentByType(agent)
	return ok && providerFactoryForDef(def).Capabilities().Source.AppOwnedStore == parser.CapabilitySupported &&
		parser.HermesStoredPathIsAggregateArchive(parser.ResolveSourceFilePath(storedPath))
}

func providerFactoryForDef(def parser.AgentDef) parser.ProviderFactory {
	def = parser.CloneAgentDef(def)
	switch def.Type {
	case parser.AgentAntigravity:
		return parser.NewAntigravityProviderFactory(def)
	case parser.AgentAntigravityCLI:
		return parser.NewAntigravityCLIProviderFactory(def)
	case parser.AgentAider:
		return parser.NewAiderProviderFactory(def)
	case parser.AgentAmp:
		return parser.NewAmpProviderFactory(def)
	case parser.AgentJunie:
		return parser.NewJunieProviderFactory(def)
	case parser.AgentClaude:
		return parser.NewClaudeProviderFactory(def)
	case parser.AgentOpenClaude:
		return parser.NewOpenClaudeProviderFactory(def)
	case parser.AgentClaudeAI:
		return parser.NewImportOnlyProviderFactory(def)
	case parser.AgentCommandCode:
		return parser.NewCommandCodeProviderFactory(def)
	case parser.AgentCrush:
		return parser.NewCrushProviderFactory(def)
	case parser.AgentFreebuffDesktop:
		return parser.NewFreebuffDesktopProviderFactory(def)
	case parser.AgentCodex:
		return parser.NewCodexProviderFactory(def)
	case parser.AgentTraeX:
		return parser.NewTraeXProviderFactory(def)
	case parser.AgentAugureCode:
		return parser.NewAugureCodeProviderFactory(def)
	case parser.AgentInterpreter:
		return parser.NewOpenInterpreterProviderFactory(def)
	case parser.AgentCopilot:
		return parser.NewCopilotProviderFactory(def)
	case parser.AgentCowork:
		return parser.NewCoworkProviderFactory(def)
	case parser.AgentCortex:
		return parser.NewCortexProviderFactory(def)
	case parser.AgentCursor:
		return parser.NewCursorProviderFactory(def)
	case parser.AgentCursorIDE:
		return parser.NewCursorIDEProviderFactory(def)
	case parser.AgentChatGPT:
		return parser.NewImportOnlyProviderFactory(def)
	case parser.AgentDeepSeekTUI:
		return parser.NewDeepSeekTUIProviderFactory(def)
	case parser.AgentDeepSeekHarness:
		return parser.NewDeepSeekHarnessProviderFactory(def)
	case parser.AgentCodexCloud:
		return parser.NewCodexCloudProviderFactory(def)
	case parser.AgentForge:
		return parser.NewForgeProviderFactory(def)
	case parser.AgentDevin:
		return parser.NewDevinProviderFactory(def)
	case parser.AgentHermes:
		return parser.NewHermesProviderFactory(def)
	case parser.AgentAugureDesktop:
		return parser.NewAugureDesktopProviderFactory(def)
	case parser.AgentGrok:
		return parser.NewGrokProviderFactory(def)
	case parser.AgentFactory:
		return parser.NewFactoryProviderFactory(def)
	case parser.AgentGoose:
		return parser.NewGooseProviderFactory(def)
	case parser.AgentIflow:
		return parser.NewIflowProviderFactory(def)
	case parser.AgentGptme:
		return parser.NewGptmeProviderFactory(def)
	case parser.AgentGemini:
		return parser.NewGeminiProviderFactory(def)
	case parser.AgentGeminiApps, parser.AgentGrokWeb:
		return parser.NewImportOnlyProviderFactory(def)
	case parser.AgentKimi:
		return parser.NewKimiProviderFactory(def)
	case parser.AgentKimiWork:
		return parser.NewKimiWorkProviderFactory(def)
	case parser.AgentKiro:
		return parser.NewKiroProviderFactory(def)
	case parser.AgentKiroIDE:
		return parser.NewKiroIDEProviderFactory(def)
	case parser.AgentKilo:
		return parser.NewKiloProviderFactory(def)
	case parser.AgentKiloLegacy:
		return parser.NewKiloLegacyProviderFactory(def)
	case parser.AgentMiMoCode:
		return parser.NewMiMoCodeProviderFactory(def)
	case parser.AgentIcodemate:
		return parser.NewIcodemateProviderFactory(def)
	case parser.AgentOpenHands:
		return parser.NewOpenHandsProviderFactory(def)
	case parser.AgentOpenCode:
		return parser.NewOpenCodeProviderFactory(def)
	case parser.AgentOpenCodeReview:
		return parser.NewOpenCodeReviewProviderFactory(def)
	case parser.AgentOMP, parser.AgentOMO, parser.AgentStepCode, parser.AgentDirectAPI:
		return parser.NewPiProviderFactory(def)
	case parser.AgentOpenClaw:
		return parser.NewOpenClawProviderFactory(def)
	case parser.AgentPiebald:
		return parser.NewPiebaldProviderFactory(def)
	case parser.AgentPoolside:
		return parser.NewPoolsideProviderFactory(def)
	case parser.AgentPi:
		return parser.NewPiProviderFactory(def)
	case parser.AgentFx:
		return parser.NewFxProviderFactory(def)
	case parser.AgentTau:
		return parser.NewTauProviderFactory(def)
	case parser.AgentMusePersonal:
		return parser.NewMusePersonalProviderFactory(def)
	case parser.AgentMuse:
		return parser.NewMuseProviderFactory(def)
	case parser.AgentPrimeAgent:
		return parser.NewPiProviderFactory(def)
	case parser.AgentPositron:
		return parser.NewPositronProviderFactory(def)
	case parser.AgentPositAssistant:
		return parser.NewPositAssistantProviderFactory(def)
	case parser.AgentQClaw:
		return parser.NewQClawProviderFactory(def)
	case parser.AgentQwen:
		return parser.NewQwenProviderFactory(def)
	case parser.AgentQwenPaw:
		return parser.NewQwenPawProviderFactory(def)
	case parser.AgentQoder:
		return parser.NewQoderProviderFactory(def)
	case parser.AgentEvener:
		return parser.NewEvenerProviderFactory(def)
	case parser.AgentReasonix:
		return parser.NewReasonixProviderFactory(def)
	case parser.AgentOmnigent:
		return parser.NewOmnigentProviderFactory(def)
	case parser.AgentShelley:
		return parser.NewShelleyProviderFactory(def)
	case parser.AgentVSCopilot:
		return parser.NewVisualStudioCopilotProviderFactory(def)
	case parser.AgentVSCodeCopilot:
		return parser.NewVSCodeCopilotProviderFactory(def)
	case parser.AgentWindsurf:
		return parser.NewWindsurfProviderFactory(def)
	case parser.AgentTrae:
		return parser.NewTraeProviderFactory(def)
	case parser.AgentVibe:
		return parser.NewVibeProviderFactory(def)
	case parser.AgentZCode:
		return parser.NewZcodeProviderFactory(def)
	case parser.AgentWarp:
		return parser.NewWarpProviderFactory(def)
	case parser.AgentWorkBuddy:
		return parser.NewWorkBuddyProviderFactory(def)
	case parser.AgentCodeBuddy:
		return parser.NewCodeBuddyProviderFactory(def)
	case parser.AgentZencoder:
		return parser.NewZencoderProviderFactory(def)
	case parser.AgentZed:
		return parser.NewZedProviderFactory(def)
	case parser.AgentRooCode:
		return parser.NewRooCodeProviderFactory(def)
	case parser.AgentCline:
		return parser.NewClineProviderFactory(def)
	case parser.AgentCodebuff:
		return parser.NewCodebuffProviderFactory(def)
	default:
		panic("missing provider factory for " + string(def.Type))
	}
}

// FactoryByType returns the factory for an agent type.
func FactoryByType(t parser.AgentType) (parser.ProviderFactory, bool) {
	for _, factory := range Factories() {
		if factory.Definition().Type == t {
			return factory, true
		}
	}
	return nil, false
}

// New constructs a config-bound provider for an agent type.
func New(t parser.AgentType, cfg parser.ProviderConfig) (parser.Provider, bool) {
	factory, ok := FactoryByType(t)
	if !ok {
		return nil, false
	}
	return factory.NewProvider(cfg), true
}

// S3ProviderFor returns the S3Provider implementation for a registered agent,
// if that agent advertises S3 discovery and its provider implements the
// interface. Results are cached.
func S3ProviderFor(agent parser.AgentType) (parser.S3Provider, bool) {
	if v, ok := s3ProviderCache.Load(agent); ok {
		if _, none := v.(s3ProviderNone); none {
			return nil, false
		}
		return v.(parser.S3Provider), true
	}
	factory, ok := FactoryByType(agent)
	if !ok || factory.Capabilities().Source.S3Discovery != parser.CapabilitySupported {
		s3ProviderCache.LoadOrStore(agent, s3ProviderNone{})
		return nil, false
	}
	p := factory.NewProvider(parser.ProviderConfig{})
	sp, ok := p.(parser.S3Provider)
	if !ok {
		s3ProviderCache.LoadOrStore(agent, s3ProviderNone{})
		return nil, false
	}
	actual, loaded := s3ProviderCache.LoadOrStore(agent, sp)
	if !loaded {
		return sp, true
	}
	if _, none := actual.(s3ProviderNone); none {
		return nil, false
	}
	return actual.(parser.S3Provider), true
}

// AgentSupportsS3Discovery reports whether the agent declares S3 discovery and
// implements S3Provider. Scheduling and S3 root-segment detection should use
// this lookup rather than a hardcoded agent whitelist.
func AgentSupportsS3Discovery(agent parser.AgentType) bool {
	_, ok := S3ProviderFor(agent)
	return ok
}

var s3ProviderCache sync.Map // AgentType -> S3Provider (nil sentinel = not supported)

type s3ProviderNone struct{}

// Local returns the provider set used for local filesystem ingestion, without
// the disabled agents. metadata maps each agent's configured roots to the
// directories of files that live outside them. Remote import and export
// deliberately use the full registry.
func Local(
	metadata map[parser.AgentType]map[string][]string,
	disabled func(parser.AgentType) bool,
) []parser.ProviderFactory {
	factories := Factories()
	for i, factory := range factories {
		factories[i] = parser.ConfigureProviderFactory(factory, metadata[factory.Definition().Type])
	}
	return slices.DeleteFunc(factories, func(factory parser.ProviderFactory) bool {
		return disabled(factory.Definition().Type)
	})
}
