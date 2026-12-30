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
	"go.kenn.io/agentsview/internal/parser/aider"
	"go.kenn.io/agentsview/internal/parser/alma"
	"go.kenn.io/agentsview/internal/parser/amp"
	"go.kenn.io/agentsview/internal/parser/antigravity"
	"go.kenn.io/agentsview/internal/parser/claude"
	"go.kenn.io/agentsview/internal/parser/cline"
	"go.kenn.io/agentsview/internal/parser/codebuddy"
	"go.kenn.io/agentsview/internal/parser/codebuff"
	"go.kenn.io/agentsview/internal/parser/codex"
	"go.kenn.io/agentsview/internal/parser/commandcode"
	"go.kenn.io/agentsview/internal/parser/copilot"
	"go.kenn.io/agentsview/internal/parser/cortex"
	"go.kenn.io/agentsview/internal/parser/cowork"
	"go.kenn.io/agentsview/internal/parser/crush"
	"go.kenn.io/agentsview/internal/parser/cursor"
	"go.kenn.io/agentsview/internal/parser/deepseekharness"
	"go.kenn.io/agentsview/internal/parser/deepseektui"
	"go.kenn.io/agentsview/internal/parser/devin"
	"go.kenn.io/agentsview/internal/parser/evener"
	"go.kenn.io/agentsview/internal/parser/factory"
	"go.kenn.io/agentsview/internal/parser/forge"
	"go.kenn.io/agentsview/internal/parser/freebuff"
	"go.kenn.io/agentsview/internal/parser/fx"
	"go.kenn.io/agentsview/internal/parser/gemini"
	"go.kenn.io/agentsview/internal/parser/goose"
	"go.kenn.io/agentsview/internal/parser/gptme"
	"go.kenn.io/agentsview/internal/parser/grok"
	"go.kenn.io/agentsview/internal/parser/hermes"
	"go.kenn.io/agentsview/internal/parser/icodemate"
	"go.kenn.io/agentsview/internal/parser/iflow"
	"go.kenn.io/agentsview/internal/parser/junie"
	"go.kenn.io/agentsview/internal/parser/kilolegacy"
	"go.kenn.io/agentsview/internal/parser/kimi"
	"go.kenn.io/agentsview/internal/parser/kiro"
	"go.kenn.io/agentsview/internal/parser/muse"
	"go.kenn.io/agentsview/internal/parser/octop"
	"go.kenn.io/agentsview/internal/parser/omnigent"
	"go.kenn.io/agentsview/internal/parser/openclaude"
	"go.kenn.io/agentsview/internal/parser/openclaw"
	"go.kenn.io/agentsview/internal/parser/opencode"
	"go.kenn.io/agentsview/internal/parser/opencodereview"
	"go.kenn.io/agentsview/internal/parser/openhands"
	"go.kenn.io/agentsview/internal/parser/pi"
	"go.kenn.io/agentsview/internal/parser/piebald"
	"go.kenn.io/agentsview/internal/parser/poolside"
	"go.kenn.io/agentsview/internal/parser/positassistant"
	"go.kenn.io/agentsview/internal/parser/positron"
	"go.kenn.io/agentsview/internal/parser/qoder"
	"go.kenn.io/agentsview/internal/parser/qwen"
	"go.kenn.io/agentsview/internal/parser/qwenpaw"
	"go.kenn.io/agentsview/internal/parser/reasonix"
	"go.kenn.io/agentsview/internal/parser/roocode"
	"go.kenn.io/agentsview/internal/parser/rovo"
	"go.kenn.io/agentsview/internal/parser/shelley"
	"go.kenn.io/agentsview/internal/parser/tau"
	"go.kenn.io/agentsview/internal/parser/trae"
	"go.kenn.io/agentsview/internal/parser/vibe"
	"go.kenn.io/agentsview/internal/parser/visualstudio"
	"go.kenn.io/agentsview/internal/parser/vscode"
	"go.kenn.io/agentsview/internal/parser/warp"
	"go.kenn.io/agentsview/internal/parser/webchat"
	"go.kenn.io/agentsview/internal/parser/windsurf"
	"go.kenn.io/agentsview/internal/parser/workbuddy"
	"go.kenn.io/agentsview/internal/parser/zcode"
	"go.kenn.io/agentsview/internal/parser/zed"
	"go.kenn.io/agentsview/internal/parser/zencoder"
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
		hermes.HermesStoredPathIsAggregateArchive(parser.ResolveSourceFilePath(storedPath))
}

func providerFactoryForDef(def parser.AgentDef) parser.ProviderFactory {
	def = parser.CloneAgentDef(def)
	switch def.Type {
	case parser.AgentAntigravity:
		return antigravity.NewProviderFactory(def)
	case parser.AgentAntigravityCLI:
		return antigravity.NewAntigravityCLIProviderFactory(def)
	case parser.AgentAider:
		return aider.NewProviderFactory(def)
	case parser.AgentAmp:
		return amp.NewProviderFactory(def)
	case parser.AgentJunie:
		return junie.NewProviderFactory(def)
	case parser.AgentClaude:
		return claude.NewProviderFactory(def)
	case parser.AgentOpenClaude:
		return openclaude.NewProviderFactory(def)
	case parser.AgentClaudeAI:
		return webchat.NewProviderFactory(def)
	case parser.AgentCommandCode:
		return commandcode.NewProviderFactory(def)
	case parser.AgentCrush:
		return crush.NewProviderFactory(def)
	case parser.AgentFreebuffDesktop:
		return freebuff.NewProviderFactory(def)
	case parser.AgentCodex:
		return codex.NewProviderFactory(def)
	case parser.AgentTraeX:
		return codex.NewTraeXProviderFactory(def)
	case parser.AgentAugureCode:
		return codex.NewAugureCodeProviderFactory(def)
	case parser.AgentInterpreter:
		return codex.NewOpenInterpreterProviderFactory(def)
	case parser.AgentCopilot:
		return copilot.NewProviderFactory(def)
	case parser.AgentCowork:
		return cowork.NewProviderFactory(def)
	case parser.AgentCortex:
		return cortex.NewProviderFactory(def)
	case parser.AgentCursor:
		return cursor.NewProviderFactory(def)
	case parser.AgentCursorIDE:
		return cursor.NewCursorIDEProviderFactory(def)
	case parser.AgentChatGPT:
		return webchat.NewProviderFactory(def)
	case parser.AgentDeepSeekTUI:
		return deepseektui.NewProviderFactory(def)
	case parser.AgentDeepSeekHarness:
		return deepseekharness.NewProviderFactory(def)
	case parser.AgentCodexCloud:
		return codex.NewCodexCloudProviderFactory(def)
	case parser.AgentForge:
		return forge.NewProviderFactory(def)
	case parser.AgentDevin:
		return devin.NewProviderFactory(def)
	case parser.AgentHermes:
		return hermes.NewProviderFactory(def)
	case parser.AgentAugureDesktop:
		return hermes.NewAugureDesktopProviderFactory(def)
	case parser.AgentGrok:
		return grok.NewProviderFactory(def)
	case parser.AgentFactory:
		return factory.NewProviderFactory(def)
	case parser.AgentGoose:
		return goose.NewProviderFactory(def)
	case parser.AgentIflow:
		return iflow.NewProviderFactory(def)
	case parser.AgentGptme:
		return gptme.NewProviderFactory(def)
	case parser.AgentGemini:
		return gemini.NewProviderFactory(def)
	case parser.AgentGeminiApps, parser.AgentGrokWeb:
		return webchat.NewProviderFactory(def)
	case parser.AgentKimi:
		return kimi.NewProviderFactory(def)
	case parser.AgentKimiWork:
		return kimi.NewKimiWorkProviderFactory(def)
	case parser.AgentKiro:
		return kiro.NewProviderFactory(def)
	case parser.AgentKiroIDE:
		return kiro.NewKiroIDEProviderFactory(def)
	case parser.AgentKilo:
		return opencode.NewKiloProviderFactory(def)
	case parser.AgentKiloLegacy:
		return kilolegacy.NewProviderFactory(def)
	case parser.AgentMiMoCode:
		return opencode.NewMiMoCodeProviderFactory(def)
	case parser.AgentIcodemate:
		return icodemate.NewProviderFactory(def)
	case parser.AgentOpenHands:
		return openhands.NewProviderFactory(def)
	case parser.AgentOpenCode:
		return opencode.NewProviderFactory(def)
	case parser.AgentOpenCodeReview:
		return opencodereview.NewProviderFactory(def)
	case parser.AgentOMP, parser.AgentOMO, parser.AgentStepCode, parser.AgentDirectAPI:
		return pi.NewProviderFactory(def)
	case parser.AgentOpenClaw:
		return openclaw.NewProviderFactory(def)
	case parser.AgentPiebald:
		return piebald.NewProviderFactory(def)
	case parser.AgentPoolside:
		return poolside.NewProviderFactory(def)
	case parser.AgentPi:
		return pi.NewProviderFactory(def)
	case parser.AgentFx:
		return fx.NewProviderFactory(def)
	case parser.AgentRovo:
		return rovo.NewProviderFactory(def)
	case parser.AgentPiRoam:
		return pi.NewPiRoamProviderFactory(def)
	case parser.AgentTau:
		return tau.NewProviderFactory(def)
	case parser.AgentMusePersonal:
		return muse.NewMusePersonalProviderFactory(def)
	case parser.AgentAlma:
		return alma.NewProviderFactory(def)
	case parser.AgentMuse:
		return muse.NewProviderFactory(def)
	case parser.AgentOctop:
		return octop.NewProviderFactory(def)
	case parser.AgentPrimeAgent:
		return pi.NewProviderFactory(def)
	case parser.AgentPositron:
		return positron.NewProviderFactory(def)
	case parser.AgentPositAssistant:
		return positassistant.NewProviderFactory(def)
	case parser.AgentQClaw:
		return openclaw.NewQClawProviderFactory(def)
	case parser.AgentQwen:
		return qwen.NewProviderFactory(def)
	case parser.AgentQwenPaw:
		return qwenpaw.NewProviderFactory(def)
	case parser.AgentQoder:
		return qoder.NewProviderFactory(def)
	case parser.AgentEvener:
		return evener.NewProviderFactory(def)
	case parser.AgentReasonix:
		return reasonix.NewProviderFactory(def)
	case parser.AgentOmnigent:
		return omnigent.NewProviderFactory(def)
	case parser.AgentShelley:
		return shelley.NewProviderFactory(def)
	case parser.AgentVSCopilot:
		return visualstudio.NewProviderFactory(def)
	case parser.AgentVSCodeCopilot:
		return vscode.NewProviderFactory(def)
	case parser.AgentWindsurf:
		return windsurf.NewProviderFactory(def)
	case parser.AgentTrae:
		return trae.NewProviderFactory(def)
	case parser.AgentVibe:
		return vibe.NewProviderFactory(def)
	case parser.AgentZCode:
		return zcode.NewProviderFactory(def)
	case parser.AgentWarp:
		return warp.NewProviderFactory(def)
	case parser.AgentWorkBuddy:
		return workbuddy.NewProviderFactory(def)
	case parser.AgentCodeBuddy:
		return codebuddy.NewProviderFactory(def)
	case parser.AgentZencoder:
		return zencoder.NewProviderFactory(def)
	case parser.AgentZed:
		return zed.NewProviderFactory(def)
	case parser.AgentRooCode:
		return roocode.NewProviderFactory(def)
	case parser.AgentCline:
		return cline.NewProviderFactory(def)
	case parser.AgentCodebuff:
		return codebuff.NewProviderFactory(def)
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
