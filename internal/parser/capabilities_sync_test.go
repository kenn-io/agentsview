package parser

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestProviderSyncSemanticsDeclarations verifies that every registered
// provider's declared Capabilities().Sync matches the engine's historical
// per-agent sync behavior. Providers not listed in wantSync are expected to
// carry the zero-value ProviderSyncSemantics.
func TestProviderSyncSemanticsDeclarations(t *testing.T) {
	wantSync := map[AgentType]ProviderSyncSemantics{
		// The summary store's workspace and parent are in the fingerprint and
		// change without touching a conversation's own files.
		AgentAntigravity: {
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
		},
		AgentAntigravityCLI: {
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
			SkipCacheFreshWithoutStoredRow:      true,
		},
		AgentClaude: {
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
			SkipCacheFreshWithoutStoredRow:      true,
		},
		AgentCodex: {
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
			SkipCacheFreshWithoutStoredRow:      true,
		},
		// Augure Code shares the Codex provider, so it must share its
		// semantics.
		AgentAugureCode: {
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
			SkipCacheFreshWithoutStoredRow:      true,
		},
		// Open Interpreter shares the Codex provider, so it must share its
		// semantics.
		AgentInterpreter: {
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
			SkipCacheFreshWithoutStoredRow:      true,
		},
		// TraeX shares the Codex provider, so it must share its semantics.
		AgentTraeX: {
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
			SkipCacheFreshWithoutStoredRow:      true,
		},
		AgentDevin: {
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
		},
		AgentQoder: {
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
		},
		AgentWindsurf: {
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
		},
		// Augure Desktop shares the Hermes provider, so it must share its
		// semantics. BatchFingerprintCache, PartialDiscovery, and
		// MemberFreshnessOverridesFileForce are deliberately left
		// unasserted here: they are pure declarations, so asserting them
		// would pass even if the engine ignored them. Their behavior is
		// covered in internal/sync (TestHermesIncrementalSyncBoundsSiblingWrites,
		// TestHermesPartialDiscoverySyncsReadableTranscripts) and
		// internal/remotesync
		// (TestImporterHermesRoutineImportSkipsUnchangedMemberDespiteFileForceFullParse).
		AgentAugureDesktop: {
			FingerprintHashRequiredForFreshness: true,
		},
		AgentHermes: {
			FingerprintHashRequiredForFreshness: true,
		},
		AgentGemini: {
			FingerprintHashRequiredForFreshness: true,
		},
		AgentPositron: {
			FingerprintHashRequiredForFreshness: true,
		},
		AgentJunie: {
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
		},
		AgentGoose: {
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
		},
		AgentCrush: {
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
		},
		AgentFreebuffDesktop: {
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
		},
		AgentCodeBuddy: {
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
		},
		AgentZed: {
			UnchangedResults: UnchangedResultMTime,
		},
		AgentDelta: {
			// A Delta thread's freshness is the timestamp of its last stored
			// message plus a digest of its message boundaries: the timestamp alone
			// stands still while a turn streams, the boundary offsets do not. A
			// container fan-out stamps each session with that same pair.
			FingerprintHashRequiredForFreshness: true,
			UnchangedResults:                    UnchangedResultMTimeAndHash,
		},
		AgentCursor: {
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
		},
		AgentCursorIDE: {
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
			UnchangedResults:                    UnchangedResultMTimeAndHash,
		},
		AgentKiro: {
			UnchangedResults:                    UnchangedResultMTimeAndHash,
			FingerprintHashRequiredForFreshness: true,
		},
		AgentTrae: {
			UnchangedResults: UnchangedResultMTimeAndHash,
		},
		AgentAider: {
			UnchangedResults: UnchangedResultMTimeAndHash,
		},
		AgentShelley: {
			UnchangedResults: UnchangedResultMTimeAndHash,
		},
		// The OpenCode family shares one physical container per root, so
		// freshness consults the per-session child digest: it is the only
		// signal that sees a deleted message or part, which a MAX over
		// timestamps cannot. Containers without composite support emit an
		// empty hash, which the gate treats as no constraint.
		AgentOpenCode: {
			UnchangedResults:                    UnchangedResultMTimeAndHash,
			FingerprintHashRequiredForFreshness: true,
		},
		AgentKilo: {
			UnchangedResults:                    UnchangedResultMTimeAndHash,
			FingerprintHashRequiredForFreshness: true,
		},
		AgentMiMoCode: {
			UnchangedResults:                    UnchangedResultMTimeAndHash,
			FingerprintHashRequiredForFreshness: true,
		},
		AgentIcodemate: {
			UnchangedResults:                    UnchangedResultMTimeAndHash,
			FingerprintHashRequiredForFreshness: true,
		},
		AgentOmnigent: {
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
			UnchangedResults:                    UnchangedResultMTimeAndHash,
		},
		AgentMusePersonal: {
			FingerprintHashRequiredForFreshness: true,
		},
		AgentEvener: {
			FingerprintHashRequiredForFreshness: true,
		},
		AgentFx: {
			FingerprintHashRequiredForFreshness: true,
		},
		// A Factory settings sidecar rewrite can keep the combined size and
		// mtime, so freshness depends on the content fingerprint. Behavior is
		// covered by TestSyncFactorySameSizeSettingsRewriteResyncs.
		AgentFactory: {
			FingerprintHashRequiredForFreshness: true,
		},
		// Codebuff requires the per-component stat-hash digest (persisted in
		// the provider_freshness side-table) before a warm pass may consider a
		// source fresh; the side-table row is the only signal that sees
		// companion-file rewrites, offsetting size deltas, and sibling-only
		// directory mutations.
		AgentCodebuff: {
			FingerprintHashRequiredForFreshness: true,
		},
		AgentCopilot: {
			FingerprintHashRequiredForFreshness: true,
		},
		AgentOpenClaw: {
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
		},
		// Grok companion edits can keep the summary's size and mtime, so
		// freshness depends on the content fingerprint.
		AgentGrok: {
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
		},
	}

	for _, factory := range ProviderFactories() {
		agent := factory.Definition().Type
		t.Run(string(agent), func(t *testing.T) {
			// The behavior-only fields are excluded from this declaration
			// comparison; see the Hermes/Augure Desktop comment above.
			got := factory.Capabilities().Sync
			got.BatchFingerprintCache = false
			got.PartialDiscovery = false
			got.MemberFreshnessOverridesFileForce = false
			assert.Equal(t, wantSync[agent], got)
		})
	}
}
