package providers

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/agentsview/internal/parser"
)

// TestProviderSyncSemanticsDeclarations verifies that every registered
// provider's declared Capabilities().Sync matches the engine's historical
// per-agent sync behavior. Providers not listed in wantSync are expected to
// carry the zero-value ProviderSyncSemantics.
func TestProviderSyncSemanticsDeclarations(t *testing.T) {
	wantSync := map[parser.AgentType]parser.ProviderSyncSemantics{
		// The summary store's workspace and parent are in the fingerprint and
		// change without touching a conversation's own files.
		parser.AgentAntigravity: {
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
		},
		parser.AgentAntigravityCLI: {
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
			SkipCacheFreshWithoutStoredRow:      true,
		},
		parser.AgentClaude: {
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
			SkipCacheFreshWithoutStoredRow:      true,
		},
		parser.AgentCodex: {
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
			SkipCacheFreshWithoutStoredRow:      true,
		},
		// Augure Code shares the Codex provider, so it must share its
		// semantics.
		parser.AgentAugureCode: {
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
			SkipCacheFreshWithoutStoredRow:      true,
		},
		// Open Interpreter shares the Codex provider, so it must share its
		// semantics.
		parser.AgentInterpreter: {
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
			SkipCacheFreshWithoutStoredRow:      true,
		},
		// TraeX shares the Codex provider, so it must share its semantics.
		parser.AgentTraeX: {
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
			SkipCacheFreshWithoutStoredRow:      true,
		},
		parser.AgentDevin: {
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
		},
		parser.AgentQoder: {
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
		},
		parser.AgentWindsurf: {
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
		parser.AgentAugureDesktop: {
			FingerprintHashRequiredForFreshness: true,
		},
		parser.AgentHermes: {
			FingerprintHashRequiredForFreshness: true,
		},
		parser.AgentGemini: {
			FingerprintHashRequiredForFreshness: true,
		},
		parser.AgentPositron: {
			FingerprintHashRequiredForFreshness: true,
		},
		parser.AgentJunie: {
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
		},
		parser.AgentGoose: {
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
		},
		parser.AgentCrush: {
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
		},
		parser.AgentFreebuffDesktop: {
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
		},
		parser.AgentCodeBuddy: {
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
		},
		parser.AgentZed: {
			UnchangedResults: parser.UnchangedResultMTime,
		},
		parser.AgentCursor: {
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
		},
		parser.AgentCursorIDE: {
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
			UnchangedResults:                    parser.UnchangedResultMTimeAndHash,
		},
		parser.AgentAlma: {
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
		},
		parser.AgentOctop: {
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
			UnchangedResults:                    parser.UnchangedResultMTimeAndHash,
		},
		parser.AgentKiro: {
			UnchangedResults:                    parser.UnchangedResultMTimeAndHash,
			FingerprintHashRequiredForFreshness: true,
		},
		parser.AgentTrae: {
			UnchangedResults: parser.UnchangedResultMTimeAndHash,
		},
		parser.AgentAider: {
			UnchangedResults: parser.UnchangedResultMTimeAndHash,
		},
		parser.AgentShelley: {
			UnchangedResults: parser.UnchangedResultMTimeAndHash,
		},
		// The OpenCode family shares one physical container per root, so
		// freshness consults the per-session child digest: it is the only
		// signal that sees a deleted message or part, which a MAX over
		// timestamps cannot. Containers without composite support emit an
		// empty hash, which the gate treats as no constraint.
		parser.AgentOpenCode: {
			UnchangedResults:                    parser.UnchangedResultMTimeAndHash,
			FingerprintHashRequiredForFreshness: true,
		},
		parser.AgentKilo: {
			UnchangedResults:                    parser.UnchangedResultMTimeAndHash,
			FingerprintHashRequiredForFreshness: true,
		},
		parser.AgentMiMoCode: {
			UnchangedResults:                    parser.UnchangedResultMTimeAndHash,
			FingerprintHashRequiredForFreshness: true,
		},
		parser.AgentIcodemate: {
			UnchangedResults:                    parser.UnchangedResultMTimeAndHash,
			FingerprintHashRequiredForFreshness: true,
		},
		parser.AgentOmnigent: {
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
			UnchangedResults:                    parser.UnchangedResultMTimeAndHash,
		},
		parser.AgentMusePersonal: {
			FingerprintHashRequiredForFreshness: true,
		},
		parser.AgentEvener: {
			FingerprintHashRequiredForFreshness: true,
		},
		parser.AgentFx: {
			FingerprintHashRequiredForFreshness: true,
		},
		// A Factory settings sidecar rewrite can keep the combined size and
		// mtime, so freshness depends on the content fingerprint. Behavior is
		// covered by TestSyncFactorySameSizeSettingsRewriteResyncs.
		parser.AgentFactory: {
			FingerprintHashRequiredForFreshness: true,
		},
		// Codebuff requires the per-component stat-hash digest (persisted in
		// the provider_freshness side-table) before a warm pass may consider a
		// source fresh; the side-table row is the only signal that sees
		// companion-file rewrites, offsetting size deltas, and sibling-only
		// directory mutations.
		parser.AgentCodebuff: {
			FingerprintHashRequiredForFreshness: true,
		},
		parser.AgentCopilot: {
			FingerprintHashRequiredForFreshness: true,
		},
		parser.AgentOpenClaw: {
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
		},
		// Grok companion edits can keep the summary's size and mtime, so
		// freshness depends on the content fingerprint.
		parser.AgentGrok: {
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
		},
		// Prime Agent artifact children fold parent attribution status into
		// their fingerprint hash; OMO delegated children fold task metadata
		// JSON into their fingerprint hash.
		parser.AgentPrimeAgent: {
			FingerprintHashRequiredForFreshness: true,
		},
		parser.AgentOMO: {
			FingerprintHashRequiredForFreshness: true,
		},
		// OpenHands nested subagents fold ancestor base_state.json content into
		// their fingerprint hash without inflating size, so freshness must
		// compare the composite hash even when size and max mtime match.
		parser.AgentOpenHands: {
			FingerprintHashRequiredForFreshness: true,
		},
		// Vibe subagents fold parent meta.json content into their fingerprint
		// hash, so same-size older metadata edits require hash freshness.
		parser.AgentVibe: {
			FingerprintHashRequiredForFreshness: true,
		},
		// Reasonix folds .jsonl.meta, <ref>.meta.json, and .events.jsonl into
		// its composite fingerprint hash, so same-size metadata rewrites
		// require hash freshness.
		parser.AgentReasonix: {
			FingerprintHashRequiredForFreshness: true,
		},
		// Cline folds <id>.json, <id>.messages.json, and teammate transcripts
		// into its composite fingerprint hash, so equal-size metadata or
		// teammate rewrites require hash freshness.
		parser.AgentCline: {
			FingerprintHashRequiredForFreshness: true,
		},
	}

	for _, factory := range Factories() {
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
