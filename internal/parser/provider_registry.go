package parser

// ProviderFactories returns one provider factory for every registered agent.
func ProviderFactories() []ProviderFactory {
	factories := make([]ProviderFactory, 0, len(Registry))
	for _, def := range Registry {
		factories = append(factories, providerFactoryForDef(def))
	}
	return factories
}

// SharesSessionIDs reports whether agent's provider declares SharedSessionIDs,
// so its sessions may be stored under an AltSessionID.
func SharesSessionIDs(agent AgentType) bool {
	def, ok := AgentByType(agent)
	return ok && providerFactoryForDef(def).Capabilities().Source.SharedSessionIDs == CapabilitySupported
}

// OwnsAppStore reports whether storedPath resolves to the provider's shared
// state.db store, either as a bare path or as a state.db#<id> member.
func OwnsAppStore(agent AgentType, storedPath string) bool {
	def, ok := AgentByType(agent)
	return ok && providerFactoryForDef(def).Capabilities().Source.AppOwnedStore == CapabilitySupported &&
		HermesStoredPathIsAggregateArchive(ResolveSourceFilePath(storedPath))
}

func providerFactoryForDef(def AgentDef) ProviderFactory {
	def = cloneAgentDef(def)
	switch def.Type {
	case AgentAntigravity:
		return newAntigravityProviderFactory(def)
	case AgentAntigravityCLI:
		return newAntigravityCLIProviderFactory(def)
	case AgentAider:
		return newAiderProviderFactory(def)
	case AgentAmp:
		return newAmpProviderFactory(def)
	case AgentJunie:
		return newJunieProviderFactory(def)
	case AgentClaude:
		return newClaudeProviderFactory(def)
	case AgentOpenClaude:
		return newOpenClaudeProviderFactory(def)
	case AgentClaudeAI:
		return newImportOnlyProviderFactory(def)
	case AgentCommandCode:
		return newCommandCodeProviderFactory(def)
	case AgentCrush:
		return newCrushProviderFactory(def)
	case AgentFreebuffDesktop:
		return newFreebuffDesktopProviderFactory(def)
	case AgentCodex:
		return newCodexProviderFactory(def)
	case AgentTraeX:
		return newTraeXProviderFactory(def)
	case AgentAugureCode:
		return newAugureCodeProviderFactory(def)
	case AgentInterpreter:
		return newOpenInterpreterProviderFactory(def)
	case AgentCopilot:
		return newCopilotProviderFactory(def)
	case AgentCowork:
		return newCoworkProviderFactory(def)
	case AgentCortex:
		return newCortexProviderFactory(def)
	case AgentCursor:
		return newCursorProviderFactory(def)
	case AgentCursorIDE:
		return newCursorIDEProviderFactory(def)
	case AgentChatGPT:
		return newImportOnlyProviderFactory(def)
	case AgentDeepSeekTUI:
		return newDeepSeekTUIProviderFactory(def)
	case AgentDeepSeekHarness:
		return newDeepSeekHarnessProviderFactory(def)
	case AgentCodexCloud:
		return newCodexCloudProviderFactory(def)
	case AgentForge:
		return newForgeProviderFactory(def)
	case AgentDevin:
		return newDevinProviderFactory(def)
	case AgentHermes:
		return newHermesProviderFactory(def)
	case AgentAugureDesktop:
		return newAugureDesktopProviderFactory(def)
	case AgentGrok:
		return newGrokProviderFactory(def)
	case AgentFactory:
		return newFactoryProviderFactory(def)
	case AgentGoose:
		return newGooseProviderFactory(def)
	case AgentIflow:
		return newIflowProviderFactory(def)
	case AgentGptme:
		return newGptmeProviderFactory(def)
	case AgentGemini:
		return newGeminiProviderFactory(def)
	case AgentGeminiApps, AgentGrokWeb:
		return newImportOnlyProviderFactory(def)
	case AgentKimi:
		return newKimiProviderFactory(def)
	case AgentKimiWork:
		return newKimiWorkProviderFactory(def)
	case AgentKiro:
		return newKiroProviderFactory(def)
	case AgentKiroIDE:
		return newKiroIDEProviderFactory(def)
	case AgentKilo:
		return newKiloProviderFactory(def)
	case AgentKiloLegacy:
		return newKiloLegacyProviderFactory(def)
	case AgentMiMoCode:
		return newMiMoCodeProviderFactory(def)
	case AgentIcodemate:
		return newIcodemateProviderFactory(def)
	case AgentOpenHands:
		return newOpenHandsProviderFactory(def)
	case AgentOpenCode:
		return newOpenCodeProviderFactory(def)
	case AgentOpenCodeReview:
		return newOpenCodeReviewProviderFactory(def)
	case AgentOMP, AgentOMO, AgentStepCode, AgentDirectAPI:
		return newPiProviderFactory(def)
	case AgentOpenClaw:
		return newOpenClawProviderFactory(def)
	case AgentPiebald:
		return newPiebaldProviderFactory(def)
	case AgentPoolside:
		return newPoolsideProviderFactory(def)
	case AgentPi:
		return newPiProviderFactory(def)
	case AgentFx:
		return newFxProviderFactory(def)
	case AgentTau:
		return newTauProviderFactory(def)
	case AgentMusePersonal:
		return newMusePersonalProviderFactory(def)
	case AgentMuse:
		return newMuseProviderFactory(def)
	case AgentPrimeAgent:
		return newPiProviderFactory(def)
	case AgentPositron:
		return newPositronProviderFactory(def)
	case AgentPositAssistant:
		return newPositAssistantProviderFactory(def)
	case AgentQClaw:
		return newQClawProviderFactory(def)
	case AgentQwen:
		return newQwenProviderFactory(def)
	case AgentQwenPaw:
		return newQwenPawProviderFactory(def)
	case AgentQoder:
		return newQoderProviderFactory(def)
	case AgentEvener:
		return newEvenerProviderFactory(def)
	case AgentReasonix:
		return newReasonixProviderFactory(def)
	case AgentOmnigent:
		return newOmnigentProviderFactory(def)
	case AgentShelley:
		return newShelleyProviderFactory(def)
	case AgentVSCopilot:
		return newVisualStudioCopilotProviderFactory(def)
	case AgentVSCodeCopilot:
		return newVSCodeCopilotProviderFactory(def)
	case AgentWindsurf:
		return newWindsurfProviderFactory(def)
	case AgentTrae:
		return newTraeProviderFactory(def)
	case AgentVibe:
		return newVibeProviderFactory(def)
	case AgentZCode:
		return newZcodeProviderFactory(def)
	case AgentWarp:
		return newWarpProviderFactory(def)
	case AgentWorkBuddy:
		return newWorkBuddyProviderFactory(def)
	case AgentCodeBuddy:
		return newCodeBuddyProviderFactory(def)
	case AgentZencoder:
		return newZencoderProviderFactory(def)
	case AgentZed:
		return newZedProviderFactory(def)
	case AgentRooCode:
		return newRooCodeProviderFactory(def)
	case AgentCline:
		return newClineProviderFactory(def)
	case AgentCodebuff:
		return newCodebuffProviderFactory(def)
	default:
		panic("missing provider factory for " + string(def.Type))
	}
}

// ProviderFactoryByType returns the factory for an agent type.
func ProviderFactoryByType(t AgentType) (ProviderFactory, bool) {
	for _, factory := range ProviderFactories() {
		if factory.Definition().Type == t {
			return factory, true
		}
	}
	return nil, false
}

// NewProvider constructs a config-bound provider for an agent type.
func NewProvider(t AgentType, cfg ProviderConfig) (Provider, bool) {
	factory, ok := ProviderFactoryByType(t)
	if !ok {
		return nil, false
	}
	return factory.NewProvider(cfg), true
}

// S3ProviderFor returns the S3Provider implementation for a registered agent,
// if that agent advertises S3 discovery and its provider implements the
// interface. Results are cached.
func S3ProviderFor(agent AgentType) (S3Provider, bool) {
	if v, ok := s3ProviderCache.Load(agent); ok {
		if _, none := v.(s3ProviderNone); none {
			return nil, false
		}
		return v.(S3Provider), true
	}
	factory, ok := ProviderFactoryByType(agent)
	if !ok || factory.Capabilities().Source.S3Discovery != CapabilitySupported {
		s3ProviderCache.LoadOrStore(agent, s3ProviderNone{})
		return nil, false
	}
	p := factory.NewProvider(ProviderConfig{})
	sp, ok := p.(S3Provider)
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
	return actual.(S3Provider), true
}

// AgentSupportsS3Discovery reports whether the agent declares S3 discovery and
// implements S3Provider. Scheduling and S3 root-segment detection should use
// this lookup rather than a hardcoded agent whitelist.
func AgentSupportsS3Discovery(agent AgentType) bool {
	_, ok := S3ProviderFor(agent)
	return ok
}
