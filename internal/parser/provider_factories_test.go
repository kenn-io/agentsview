package parser

// testFactories lists the agents that still live in this package. Its tests
// cannot use the providers package, which imports this one.
var testFactories = map[AgentType]func(AgentDef) ProviderFactory{
	AgentAntigravity:     NewAntigravityProviderFactory,
	AgentAntigravityCLI:  NewAntigravityCLIProviderFactory,
	AgentAider:           NewAiderProviderFactory,
	AgentAmp:             NewAmpProviderFactory,
	AgentJunie:           NewJunieProviderFactory,
	AgentClaude:          NewClaudeProviderFactory,
	AgentOpenClaude:      NewOpenClaudeProviderFactory,
	AgentClaudeAI:        NewImportOnlyProviderFactory,
	AgentCommandCode:     NewCommandCodeProviderFactory,
	AgentCrush:           NewCrushProviderFactory,
	AgentFreebuffDesktop: NewFreebuffDesktopProviderFactory,
	AgentCodex:           NewCodexProviderFactory,
	AgentTraeX:           NewTraeXProviderFactory,
	AgentAugureCode:      NewAugureCodeProviderFactory,
	AgentInterpreter:     NewOpenInterpreterProviderFactory,
	AgentCopilot:         NewCopilotProviderFactory,
	AgentCowork:          NewCoworkProviderFactory,
	AgentCortex:          NewCortexProviderFactory,
	AgentCursor:          NewCursorProviderFactory,
	AgentCursorIDE:       NewCursorIDEProviderFactory,
	AgentChatGPT:         NewImportOnlyProviderFactory,
	AgentDeepSeekTUI:     NewDeepSeekTUIProviderFactory,
	AgentDeepSeekHarness: NewDeepSeekHarnessProviderFactory,
	AgentCodexCloud:      NewCodexCloudProviderFactory,
	AgentForge:           NewForgeProviderFactory,
	AgentDevin:           NewDevinProviderFactory,
	AgentHermes:          NewHermesProviderFactory,
	AgentAugureDesktop:   NewAugureDesktopProviderFactory,
	AgentGrok:            NewGrokProviderFactory,
	AgentFactory:         NewFactoryProviderFactory,
	AgentGoose:           NewGooseProviderFactory,
	AgentIflow:           NewIflowProviderFactory,
	AgentGptme:           NewGptmeProviderFactory,
	AgentGemini:          NewGeminiProviderFactory,
	AgentGeminiApps:      NewImportOnlyProviderFactory,
	AgentGrokWeb:         NewImportOnlyProviderFactory,
	AgentKimi:            NewKimiProviderFactory,
	AgentKimiWork:        NewKimiWorkProviderFactory,
	AgentKiro:            NewKiroProviderFactory,
	AgentKiroIDE:         NewKiroIDEProviderFactory,
	AgentKilo:            NewKiloProviderFactory,
	AgentKiloLegacy:      NewKiloLegacyProviderFactory,
	AgentMiMoCode:        NewMiMoCodeProviderFactory,
	AgentIcodemate:       NewIcodemateProviderFactory,
	AgentOpenHands:       NewOpenHandsProviderFactory,
	AgentOpenCode:        NewOpenCodeProviderFactory,
	AgentOpenCodeReview:  NewOpenCodeReviewProviderFactory,
	AgentOMP:             NewPiProviderFactory,
	AgentOMO:             NewPiProviderFactory,
	AgentStepCode:        NewPiProviderFactory,
	AgentDirectAPI:       NewPiProviderFactory,
	AgentOpenClaw:        NewOpenClawProviderFactory,
	AgentPiebald:         NewPiebaldProviderFactory,
	AgentPoolside:        NewPoolsideProviderFactory,
	AgentPi:              NewPiProviderFactory,
	AgentFx:              NewFxProviderFactory,
	AgentTau:             NewTauProviderFactory,
	AgentMusePersonal:    NewMusePersonalProviderFactory,
	AgentMuse:            NewMuseProviderFactory,
	AgentPrimeAgent:      NewPiProviderFactory,
	AgentPositron:        NewPositronProviderFactory,
	AgentPositAssistant:  NewPositAssistantProviderFactory,
	AgentQClaw:           NewQClawProviderFactory,
	AgentQwen:            NewQwenProviderFactory,
	AgentQwenPaw:         NewQwenPawProviderFactory,
	AgentQoder:           NewQoderProviderFactory,
	AgentEvener:          NewEvenerProviderFactory,
	AgentReasonix:        NewReasonixProviderFactory,
	AgentOmnigent:        NewOmnigentProviderFactory,
	AgentShelley:         NewShelleyProviderFactory,
	AgentVSCopilot:       NewVisualStudioCopilotProviderFactory,
	AgentVSCodeCopilot:   NewVSCodeCopilotProviderFactory,
	AgentWindsurf:        NewWindsurfProviderFactory,
	AgentTrae:            NewTraeProviderFactory,
	AgentVibe:            NewVibeProviderFactory,
	AgentZCode:           NewZcodeProviderFactory,
	AgentWarp:            NewWarpProviderFactory,
	AgentWorkBuddy:       NewWorkBuddyProviderFactory,
	AgentCodeBuddy:       NewCodeBuddyProviderFactory,
	AgentZencoder:        NewZencoderProviderFactory,
	AgentZed:             NewZedProviderFactory,
	AgentRooCode:         NewRooCodeProviderFactory,
	AgentCline:           NewClineProviderFactory,
	AgentCodebuff:        NewCodebuffProviderFactory,
}

func testFactoryFor(agent AgentType) (ProviderFactory, bool) {
	def, ok := AgentByType(agent)
	newFactory := testFactories[agent]
	if !ok || newFactory == nil {
		return nil, false
	}
	return newFactory(def), true
}

func newTestProvider(agent AgentType, cfg ProviderConfig) (Provider, bool) {
	factory, ok := testFactoryFor(agent)
	if !ok {
		return nil, false
	}
	return factory.NewProvider(cfg), true
}
