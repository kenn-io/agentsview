package db

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"go.kenn.io/agentsview/internal/parser"
)

// DataVersionScopes maps a parser data version to the providers whose stored
// output it changes. A declared version reparses those providers' sources in
// place; an undeclared version requires a full rebuild.
//
// Declare a version only when the reparse preserves source and session
// identities, and prove that with a regression test. List every provider
// whose output changes, including each provider that shares the changed
// parser. A provider left out keeps stale output marked as current.
// Validate the map with validateDataVersionScopes.
var DataVersionScopes = map[int][]parser.AgentType{
	132: {parser.AgentClaude, parser.AgentCowork, parser.AgentQoder, parser.AgentIcodemate, parser.AgentGrok},
	133: {parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode},
	135: {parser.AgentVibe},
	138: {parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode},
	139: {parser.AgentCodexCloud},
	140: {parser.AgentGptme},
	141: {parser.AgentGptme},
	142: {parser.AgentPi, parser.AgentOMP, parser.AgentOMO, parser.AgentPrimeAgent, parser.AgentStepCode, parser.AgentIflow, parser.AgentClaude, parser.AgentCowork, parser.AgentIcodemate, parser.AgentQoder, parser.AgentCursor, parser.AgentAmp, parser.AgentOpenClaude, parser.AgentOpenClaw, parser.AgentQClaw, parser.AgentDevin, parser.AgentOpenHands},
	143: {parser.AgentAntigravityCLI},
	144: {parser.AgentHermes, parser.AgentAugureDesktop},
	145: {parser.AgentClaude, parser.AgentCowork, parser.AgentQoder, parser.AgentIcodemate},
	146: {parser.AgentPi, parser.AgentOMP, parser.AgentOMO, parser.AgentPrimeAgent, parser.AgentStepCode, parser.AgentIflow, parser.AgentClaude, parser.AgentCowork, parser.AgentIcodemate, parser.AgentQoder, parser.AgentCursor, parser.AgentAmp, parser.AgentOpenClaude, parser.AgentOpenClaw, parser.AgentQClaw, parser.AgentDevin, parser.AgentOpenHands, parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode},
	147: {parser.AgentVSCodeCopilot, parser.AgentPositron, parser.AgentWindsurf},
	148: {parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode},
	149: {parser.AgentCommandCode},
	150: {parser.AgentClaude, parser.AgentCowork, parser.AgentQoder, parser.AgentIcodemate},
	151: {parser.AgentKiro},
	152: {parser.AgentCodexCloud},
	153: {parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode, parser.AgentCodexCloud},
	154: {parser.AgentVSCodeCopilot, parser.AgentPositron},
	155: {parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode},
	156: {parser.AgentPi, parser.AgentOMO, parser.AgentPrimeAgent, parser.AgentStepCode},
	157: {parser.AgentPi, parser.AgentOMP, parser.AgentOMO, parser.AgentPrimeAgent, parser.AgentStepCode},
	158: {parser.AgentOMP},
	159: {parser.AgentAntigravityCLI},
	160: {parser.AgentAntigravityCLI},
	161: {parser.AgentPositAssistant},
	162: {parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode},
	163: {parser.AgentCopilot},
	164: {parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode},
	165: {parser.AgentClaude, parser.AgentCowork, parser.AgentQoder, parser.AgentIcodemate, parser.AgentGrok, parser.AgentIflow},
	166: {parser.AgentClaude, parser.AgentCowork, parser.AgentQoder, parser.AgentIcodemate},
	167: {parser.AgentClaude, parser.AgentCowork, parser.AgentQoder, parser.AgentIcodemate},
	168: {parser.AgentAntigravity, parser.AgentAntigravityCLI},
	169: {parser.AgentDeepSeekHarness},
	170: {parser.AgentCodex},
	171: {parser.AgentClaude, parser.AgentCowork, parser.AgentQoder, parser.AgentIcodemate},
	172: {parser.AgentCursorIDE},

	ImageTextDataVersion: {}, // Older binaries cannot maintain image_text_occurrences; nothing to reparse.

	174: {parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode, parser.AgentInterpreter, parser.AgentCodexCloud},
	175: {parser.AgentOpenCode, parser.AgentKilo, parser.AgentMiMoCode, parser.AgentIcodemate, parser.AgentOpenClaw, parser.AgentQClaw, parser.AgentForge, parser.AgentCline, parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode, parser.AgentInterpreter, parser.AgentGemini},
	176: {parser.AgentPi, parser.AgentOMP, parser.AgentOMO, parser.AgentPrimeAgent, parser.AgentStepCode, parser.AgentOpenClaw, parser.AgentQClaw, parser.AgentShelley, parser.AgentFx, parser.AgentOpenCode, parser.AgentKilo, parser.AgentMiMoCode, parser.AgentIcodemate},
	177: {parser.AgentClaude, parser.AgentCowork, parser.AgentQoder, parser.AgentIcodemate},
	178: {parser.AgentGrok},
	179: {parser.AgentOpenCode, parser.AgentKilo, parser.AgentMiMoCode, parser.AgentIcodemate},

	usageEventMicrosDataVersion: {}, // Older binaries cannot maintain usage_events.occurred_at_us; nothing to reparse.
	pricingMetaDataVersion:      {}, // Older binaries keep pricing metadata in model_pricing; nothing to reparse.
	182:                         {parser.AgentEvener},
	183:                         {parser.AgentAntigravity, parser.AgentAntigravityCLI},
	184:                         {}, // Existing prompts are indexed on open or deferred daemon backfill; nothing to reparse.
	185:                         {}, // Account stamps are written by the next usage sync; nothing to reparse.
	186:                         {parser.AgentAntigravity, parser.AgentAntigravityCLI},
	187:                         {parser.AgentHermes, parser.AgentAugureDesktop},
	188:                         {parser.AgentPi, parser.AgentOMP, parser.AgentOMO, parser.AgentStepCode, parser.AgentDirectAPI, parser.AgentPrimeAgent},
	189:                         {parser.AgentClaude, parser.AgentCowork, parser.AgentQoder, parser.AgentIcodemate, parser.AgentOpenClaude, parser.AgentAmp, parser.AgentCursor, parser.AgentFactory, parser.AgentIflow, parser.AgentOpenClaw, parser.AgentQClaw, parser.AgentDevin, parser.AgentOpenHands, parser.AgentZCode, parser.AgentPi, parser.AgentOMP, parser.AgentOMO, parser.AgentPrimeAgent, parser.AgentStepCode, parser.AgentDirectAPI, parser.AgentTau, parser.AgentCommandCode, parser.AgentQwen, parser.AgentQwenPaw, parser.AgentGemini, parser.AgentGoose, parser.AgentGrok, parser.AgentFx, parser.AgentCline, parser.AgentZencoder, parser.AgentWorkBuddy, parser.AgentDeepSeekTUI, parser.AgentKiro, parser.AgentCodebuff, parser.AgentPositAssistant},
	190:                         {}, // Retained tool calls are indexed on open or deferred daemon backfill.
	191:                         {}, // Native title reconciliation backfills Antigravity CLI titles without reparsing.
	192:                         {parser.AgentCodex},
	193:                         {parser.AgentMusePersonal},
	194:                         {parser.AgentClaude},
	195:                         {},
	196:                         {parser.AgentClaude},
	197:                         {parser.AgentClaude, parser.AgentCodex}, // Observe touched repositories while checkouts exist.
	198:                         {parser.AgentClaude, parser.AgentCowork, parser.AgentQoder, parser.AgentIcodemate, parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode, parser.AgentInterpreter},
	199:                         {parser.AgentAntigravity, parser.AgentAntigravityCLI},
	// Every provider whose parser infers a skill name from a SKILL.md read.
	200:                    {parser.AgentClaude, parser.AgentCowork, parser.AgentQoder, parser.AgentIcodemate, parser.AgentOpenClaude, parser.AgentAmp, parser.AgentCursor, parser.AgentFactory, parser.AgentIflow, parser.AgentOpenClaw, parser.AgentQClaw, parser.AgentDevin, parser.AgentOpenHands, parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode, parser.AgentInterpreter, parser.AgentOpenCode, parser.AgentKilo, parser.AgentMiMoCode, parser.AgentPi, parser.AgentOMP, parser.AgentOMO, parser.AgentStepCode, parser.AgentDirectAPI, parser.AgentPrimeAgent, parser.AgentKimi, parser.AgentKimiWork, parser.AgentCline, parser.AgentCrush, parser.AgentGoose, parser.AgentGrok, parser.AgentKiloLegacy, parser.AgentPoolside, parser.AgentRooCode, parser.AgentZCode},
	201:                    {parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode, parser.AgentInterpreter},
	202:                    {parser.AgentClaude, parser.AgentCodex},
	203:                    {parser.AgentAntigravity, parser.AgentAntigravityCLI},
	204:                    {parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode, parser.AgentInterpreter},
	205:                    {}, // Stored usage keys need no source reparse.
	206:                    {parser.AgentAntigravity, parser.AgentAntigravityCLI},
	207:                    {}, // Older binaries export Cursor conversation keys whole; nothing to reparse.
	SessionPushDataVersion: {}, // Older binaries cannot preserve pushed receipts; nothing to reparse.
	209:                    {parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode, parser.AgentInterpreter},
	210:                    {parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode, parser.AgentInterpreter},
	211:                    {}, // The PR link index uses stored data; no source reparse.
	212:                    {parser.AgentAntigravityCLI},
	213:                    {parser.AgentCodex, parser.AgentAntigravityCLI}, // Observe touched repositories for Antigravity CLI and Codex code-mode calls.
	214:                    {parser.AgentAntigravityCLI},
	215:                    {parser.AgentOpenCode, parser.AgentKilo, parser.AgentMiMoCode, parser.AgentIcodemate},
	216:                    {parser.AgentVSCodeCopilot, parser.AgentPositron, parser.AgentWindsurf, parser.AgentTrae},
	217:                    {parser.AgentOpenCode, parser.AgentKilo, parser.AgentMiMoCode, parser.AgentIcodemate},
	218:                    {parser.AgentPi, parser.AgentOMP, parser.AgentOMO, parser.AgentStepCode, parser.AgentPrimeAgent},
	219:                    {parser.AgentClaude},
	220:                    {parser.AgentClaude, parser.AgentCowork, parser.AgentQoder, parser.AgentIcodemate, parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode, parser.AgentInterpreter},
	221:                    {parser.AgentClaude},
	222:                    {parser.AgentFx}, // Preserve complete local file-result evidence.
	223:                    {parser.AgentClaude, parser.AgentCowork, parser.AgentQoder, parser.AgentIcodemate},
	224:                    {parser.AgentClaude},
	225:                    {parser.AgentClaude, parser.AgentCodex, parser.AgentOpenCode, parser.AgentKilo, parser.AgentMiMoCode, parser.AgentIcodemate, parser.AgentCrush, parser.AgentDevin, parser.AgentAntigravityCLI, parser.AgentGrok}, // Recover exact project paths.
	226:                    {parser.AgentGrok},                                                                                                                                                                                               // Verify Grok worktree repositories.
	227:                    {parser.AgentClaude, parser.AgentCodex, parser.AgentGrok},                                                                                                                                                        // Verify checkout roots recorded through symlinks.
	228:                    {parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode, parser.AgentInterpreter},
	229:                    {parser.AgentClaude, parser.AgentCodex, parser.AgentAntigravityCLI},                                                     // Mark local repository touches and subfolder sessions.
	230:                    {parser.AgentPi, parser.AgentOMP, parser.AgentOMO, parser.AgentStepCode, parser.AgentDirectAPI, parser.AgentPrimeAgent}, // Count usage entries.
	231:                    {parser.AgentCopilot},                                                                                                   // Separate Copilot CLI subagent transcripts and usage.

	232: {parser.AgentClaude, parser.AgentCowork, parser.AgentQoder, parser.AgentIcodemate, parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode, parser.AgentInterpreter}, // Store images from user prompts.
	233: {parser.AgentAntigravityCLI, parser.AgentClaude, parser.AgentCodex},                                                                                                       // Capture T3 Code prompt screenshots.
	234: {},                                                                                                                                                                        // Older builds cannot maintain prompt-image text.
	235: {parser.AgentAntigravity, parser.AgentAntigravityCLI},                                                                                                                     // Adopt versioned response_model for versionless display names.
	236: {parser.AgentCopilot},                                                                                                                                                     // Cover replies that follow their usage receipts.

	237: {parser.AgentCopilot, parser.AgentPi, parser.AgentOMP, parser.AgentOMO, parser.AgentStepCode, parser.AgentDirectAPI, parser.AgentPrimeAgent, parser.AgentHermes, parser.AgentAugureDesktop, parser.AgentZencoder},
	238: {parser.AgentPi},
	239: {parser.AgentWorkBuddy},
	240: {parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode, parser.AgentInterpreter},
	241: {parser.AgentPi, parser.AgentOMP, parser.AgentOMO, parser.AgentStepCode, parser.AgentDirectAPI, parser.AgentPrimeAgent},
	242: {parser.AgentKimi, parser.AgentKimiWork},
	243: {parser.AgentOpenHands},
	244: {parser.AgentQwen, parser.AgentPi, parser.AgentOMP, parser.AgentOMO, parser.AgentStepCode, parser.AgentDirectAPI, parser.AgentPrimeAgent, parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode, parser.AgentInterpreter, parser.AgentGemini, parser.AgentGptme, parser.AgentKiro, parser.AgentOpenHands},
	245: {parser.AgentGemini, parser.AgentQwen},
	246: {parser.AgentAider},
	247: {parser.AgentGptme},
	248: {
		parser.AgentOpenClaude, parser.AgentAmp, parser.AgentCursor, parser.AgentFactory, parser.AgentIflow,
		parser.AgentOpenClaw, parser.AgentQClaw, parser.AgentDevin, parser.AgentOpenHands,
		parser.AgentClaude, parser.AgentCowork, parser.AgentQoder, parser.AgentIcodemate,
		parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode, parser.AgentInterpreter,
		parser.AgentOpenCode, parser.AgentKilo, parser.AgentMiMoCode, parser.AgentCline, parser.AgentGoose,
	},
	249: {parser.AgentClaude, parser.AgentCowork, parser.AgentQoder, parser.AgentIcodemate, parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode, parser.AgentInterpreter, parser.AgentOpenCode, parser.AgentKilo, parser.AgentMiMoCode, parser.AgentGemini, parser.AgentQwen, parser.AgentVSCodeCopilot, parser.AgentPositron, parser.AgentWindsurf},
	250: {parser.AgentWorkBuddy},
	251: {parser.AgentReasonix},
	252: {parser.AgentCommandCode, parser.AgentPi},
	253: {parser.AgentClaude, parser.AgentCowork, parser.AgentQoder, parser.AgentIcodemate},
	254: {}, // Reply analytics use existing archive rows.
	255: {parser.AgentOpenCode, parser.AgentKilo, parser.AgentMiMoCode, parser.AgentIcodemate, parser.AgentCopilot, parser.AgentVSCodeCopilot, parser.AgentPositron, parser.AgentWindsurf},
	256: {}, // older builds cannot maintain inherited project assignments
	257: {
		parser.AgentQwen, parser.AgentOpenClaw, parser.AgentKimi, parser.AgentKimiWork, parser.AgentCopilot,
		parser.AgentOpenCode, parser.AgentKilo, parser.AgentMiMoCode, parser.AgentIcodemate, parser.AgentGoose,
	},
	258: {parser.AgentClaude},
	259: {parser.AgentKimi, parser.AgentKimiWork},
	260: {parser.AgentCline},
	261: {
		parser.AgentVibe, parser.AgentClaude, parser.AgentCowork, parser.AgentQoder, parser.AgentIcodemate,
		parser.AgentGemini, parser.AgentQwen, parser.AgentOpenCode, parser.AgentKilo, parser.AgentMiMoCode, parser.AgentCline,
		parser.AgentPi, parser.AgentOMP, parser.AgentOMO, parser.AgentStepCode, parser.AgentDirectAPI, parser.AgentPrimeAgent,
	},
	262: {parser.AgentGptme},
	263: {parser.AgentGemini, parser.AgentQwen, parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode, parser.AgentInterpreter},
	264: {parser.AgentPi, parser.AgentOMP, parser.AgentOMO, parser.AgentStepCode, parser.AgentPrimeAgent},
	265: {parser.AgentOpenCode, parser.AgentKilo, parser.AgentMiMoCode, parser.AgentIcodemate},
	266: {parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode, parser.AgentInterpreter},
	267: {parser.AgentAider, parser.AgentCopilot, parser.AgentGemini},
	268: {parser.AgentVSCodeCopilot, parser.AgentPositron},
	269: {parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode, parser.AgentInterpreter},
	270: {parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode, parser.AgentInterpreter},
	271: {parser.AgentAider},
	272: {parser.AgentGemini, parser.AgentQwen},
	273: {parser.AgentClaude, parser.AgentCowork, parser.AgentQoder, parser.AgentIcodemate},
	274: {parser.AgentAntigravityCLI, parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode, parser.AgentInterpreter, parser.AgentZed, parser.AgentVSCodeCopilot, parser.AgentPositron, parser.AgentWindsurf},
	275: {parser.AgentPi, parser.AgentOMP, parser.AgentOMO, parser.AgentStepCode, parser.AgentDirectAPI, parser.AgentPrimeAgent},
	276: {parser.AgentCopilot, parser.AgentVSCodeCopilot, parser.AgentPositron, parser.AgentWindsurf},
	277: {}, // Restore Claude fast pricing from stored usage.
	278: {parser.AgentQwenPaw},
	279: {parser.AgentCline, parser.AgentGoose, parser.AgentForge, parser.AgentRooCode, parser.AgentZCode, parser.AgentKiloLegacy, parser.AgentQwen, parser.AgentCopilot},
	280: {parser.AgentQwen},
	281: {parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode, parser.AgentInterpreter},
	282: {parser.AgentCrush, parser.AgentDeepSeekHarness},
	283: {
		parser.AgentIflow, parser.AgentAntigravity, parser.AgentAntigravityCLI, parser.AgentGemini,
		parser.AgentOmnigent, parser.AgentClaude, parser.AgentCowork, parser.AgentQoder, parser.AgentIcodemate, parser.AgentOpenClaude,
	},
	284: {}, // Older binaries cannot write through the folded search triggers; nothing to reparse.
	285: {parser.AgentHermes, parser.AgentAugureDesktop},
	286: {parser.AgentPiebald},
	287: {parser.AgentAntigravity, parser.AgentAntigravityCLI},
	288: {parser.AgentForge, parser.AgentDeepSeekTUI},
	289: {parser.AgentClaude, parser.AgentCodex},
	290: {}, // Reserved for the retry marker. No parser shipped at 290.
	291: {parser.AgentClaude, parser.AgentCowork, parser.AgentQoder, parser.AgentIcodemate},
	292: {parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode, parser.AgentInterpreter},
	293: {}, // Move the retry marker to 292 so sync can check version 291 sessions selectively.
	294: {
		parser.AgentGemini, parser.AgentQoder, parser.AgentOmnigent, parser.AgentCrush, parser.AgentGrok,
		parser.AgentPi, parser.AgentOMP, parser.AgentOMO, parser.AgentStepCode, parser.AgentDirectAPI, parser.AgentPrimeAgent,
		parser.AgentTau, parser.AgentKimi, parser.AgentKimiWork, parser.AgentQwen, parser.AgentForge,
	},
	295: {}, // Move the retry marker to 295 so sync can check version 294 sessions selectively.
	296: {parser.AgentAntigravity, parser.AgentAntigravityCLI},
	297: {}, // Empty retry marker for version 298 selective invalid-UTF-8 / surrogate checks.
	298: {
		parser.AgentClaude, parser.AgentOpenClaude, parser.AgentCowork, parser.AgentQoder, parser.AgentIcodemate,
		parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode, parser.AgentInterpreter, parser.AgentCodexCloud,
		parser.AgentCopilot, parser.AgentGemini, parser.AgentMiMoCode, parser.AgentOpenCode, parser.AgentOpenCodeReview,
		parser.AgentKilo, parser.AgentKiloLegacy, parser.AgentOpenHands, parser.AgentCursor, parser.AgentCursorIDE,
		parser.AgentIflow, parser.AgentJunie, parser.AgentAmp, parser.AgentZencoder, parser.AgentVSCodeCopilot,
		parser.AgentWindsurf, parser.AgentTrae, parser.AgentVSCopilot, parser.AgentPi, parser.AgentTau,
		parser.AgentPiRoam, parser.AgentFx, parser.AgentPrimeAgent, parser.AgentOMP, parser.AgentOMO,
		parser.AgentStepCode, parser.AgentDirectAPI, parser.AgentQwen, parser.AgentCommandCode, parser.AgentDeepSeekTUI,
		parser.AgentDeepSeekHarness, parser.AgentOpenClaw, parser.AgentQClaw, parser.AgentKimi, parser.AgentKimiWork,
		parser.AgentKiro, parser.AgentKiroIDE, parser.AgentCortex, parser.AgentHermes, parser.AgentAugureDesktop,
		parser.AgentGrok, parser.AgentFactory, parser.AgentGoose, parser.AgentWorkBuddy, parser.AgentCodeBuddy,
		parser.AgentForge, parser.AgentDevin, parser.AgentPiebald, parser.AgentWarp, parser.AgentPositron,
		parser.AgentPositAssistant, parser.AgentZCode, parser.AgentAntigravity, parser.AgentAntigravityCLI,
		parser.AgentVibe, parser.AgentZed, parser.AgentQwenPaw, parser.AgentGptme, parser.AgentShelley,
		parser.AgentAider, parser.AgentReasonix, parser.AgentEvener, parser.AgentMusePersonal, parser.AgentRooCode,
		parser.AgentCline, parser.AgentPoolside, parser.AgentOmnigent, parser.AgentCodebuff, parser.AgentFreebuffDesktop,
		parser.AgentCrush, parser.AgentMuse, parser.AgentAlma, parser.AgentOctop, parser.AgentRovo,
	},
}

// DataVersionSessionScopes optionally narrows a scoped version to sessions
// matching a SQL condition. A regression test must prove that sessions outside
// the condition cannot change. TranscriptContains only narrows supported
// single-file sources; sources with other parser inputs stay eligible to reparse.
var DataVersionSessionScopes = map[int]string{
	209: TranscriptContains("token_usage_record"),
	212: "(id LIKE 'antigravity-cli:implicit-%' OR id LIKE '%~antigravity-cli:implicit-%') AND message_count = 0",
	223: "is_automated = 1 AND user_message_count <= 1 AND " + TranscriptContains("planContent"),
	224: TranscriptContains("<synthetic>"),
	// A split tool name can still produce either completed patch event.
	228: "(" + TranscriptContains("apply_patch") + " OR " + TranscriptContains("FileChange") + " OR " + TranscriptContains("patch_apply_end") + ")",
	// Pi writes entries with JSON.stringify, so the type key has no spaces.
	230: TranscriptContains(`"type":"usage"`),
	244: "agent NOT IN ('pi', 'omp', 'omo', 'stepcode', 'direct-api', 'prime-agent') OR " + TranscriptContains("bashExecution"),
	253: "(" + TranscriptContains("<command-name>") + " OR " + TranscriptContains("<bash-input>") + ")",
	263: "CASE agent WHEN 'gemini' THEN " + TranscriptContains("$rewindTo") + " WHEN 'qwen' THEN 1 ELSE " + TranscriptContains("thread_rolled_back") + " END",
	269: TranscriptContains("<user_shell_command>"),
	275: TranscriptContains("bashExecution"),
	281: TranscriptContains("history_base"),
	283: "agent <> 'claude' OR " + TranscriptContains("PowerShell"),
	291: "0", // Only the session total changed. Correct it from saved messages when stamping the version.
	292: TranscriptContains("CommandExecution"),
	// Only a call saved without its input can change.
	296: "EXISTS (SELECT 1 FROM tool_calls WHERE tool_calls.session_id = sessions.id AND COALESCE(tool_calls.input_json, '') = '')",
	298: TranscriptMayContainInvalidUTF8(),
}

// DataVersionInvalidatesSkipCache marks conditioned versions that can also
// recover sessions from files that were previously cached as skipped.
var DataVersionInvalidatesSkipCache = map[int]bool{
	298: true,
}

// DataVersionUsageOnlyScopes limits projection upgrades to usage-only archives.
var DataVersionUsageOnlyScopes = map[int]bool{codexUsageClassificationDataVersion: true}

// DataVersionUsageOnlyProviders adds providers that need reparsing on a version
// only when the archive strips tool metadata under archive_content="usage".
var DataVersionUsageOnlyProviders = map[int][]parser.AgentType{
	213: {parser.AgentClaude},
}

func versionScopedProviders(version int, usageOnly bool) []parser.AgentType {
	if DataVersionUsageOnlyScopes[version] && !usageOnly {
		return nil
	}
	if usageOnly {
		return slices.Concat(DataVersionScopes[version], DataVersionUsageOnlyProviders[version])
	}
	return DataVersionScopes[version]
}

// TranscriptContains matches transcript bytes after decoding JSON's ASCII
// Unicode escapes. Use plain ASCII without JSON escape characters, and test any
// other encoded forms a provider may write.
func TranscriptContains(text string) string {
	return "agentsview_transcript_may_contain(COALESCE(agent, ''), COALESCE(file_path, ''), CAST(x'" + hex.EncodeToString([]byte(text)) + "' AS TEXT))"
}

// TranscriptMayContainInvalidUTF8 matches plain transcripts that contain raw
// invalid UTF-8 bytes or JSON UTF-16 surrogate escapes (\uD800-\uDFFF), while
// keeping non-plain and multi-file sources eligible for reparse.
func TranscriptMayContainInvalidUTF8() string {
	return "agentsview_transcript_may_contain_invalid_utf8(COALESCE(agent, ''), COALESCE(file_path, ''))"
}

func transcriptMayContainInvalidUTF8(agent, path string) bool {
	agentType := parser.AgentType(agent)
	if !isPlainTranscript(agentType, path) {
		return true
	}
	if agentType == parser.AgentCodex && !codexSupplementaryInputsAbsent(path) {
		return true
	}
	if agentType == parser.AgentPi && filepath.Base(path) == "session.jsonl" ||
		agentType == parser.AgentClaude && strings.HasPrefix(filepath.Base(path), "agent-") {
		return true
	}
	if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
		return true
	}
	f, err := os.Open(path)
	if err != nil {
		return true
	}
	defer f.Close()
	markers := transcriptDependencyMarkers[agentType]
	maxMarkerLen := 0
	for _, marker := range markers {
		maxMarkerLen = max(maxMarkerLen, len(marker))
	}
	const readSize = 32 * 1024
	markerOverlap := max(0, 6*maxMarkerLen-1)
	buf := make([]byte, readSize)
	var utf8Tail []byte
	var surrogateScanner nestedLoneSurrogateScanner
	var markerTail []byte
	for {
		n, err := f.Read(buf)
		chunk := buf[:n]
		eof := errors.Is(err, io.EOF)
		if err != nil && !eof {
			return true
		}
		if len(chunk) > 0 || (eof && len(utf8Tail) > 0) {
			utf8Window := chunk
			if len(utf8Tail) > 0 {
				utf8Window = append(append([]byte(nil), utf8Tail...), chunk...)
			}
			checkEnd := len(utf8Window)
			if !eof {
				checkEnd = utf8BoundaryEnd(utf8Window)
			}
			if !utf8.Valid(utf8Window[:checkEnd]) {
				return true
			}
			utf8Tail = append(utf8Tail[:0], utf8Window[checkEnd:]...)
		}
		if len(chunk) > 0 && surrogateScanner.Feed(chunk) {
			return true
		}
		if eof && surrogateScanner.Finish() {
			return true
		}
		if len(markers) > 0 && len(chunk) > 0 {
			markerWindow := chunk
			if len(markerTail) > 0 {
				markerWindow = append(append([]byte(nil), markerTail...), chunk...)
			}
			decoded := decodeASCIIUnicodeEscapes(markerWindow)
			for _, marker := range markers {
				if bytes.Contains(decoded, marker) {
					return true
				}
			}
			if !eof {
				keep := min(len(markerWindow), markerOverlap)
				markerTail = append(markerTail[:0], markerWindow[len(markerWindow)-keep:]...)
			}
		}
		if eof {
			return false
		}
	}
}

// utf8BoundaryEnd returns the largest prefix length of b that does not split a
// potentially valid multi-byte UTF-8 sequence at the end of a non-EOF chunk.
func utf8BoundaryEnd(b []byte) int {
	limit := min(len(b), utf8.UTFMax-1)
	for back := 1; back <= limit; back++ {
		idx := len(b) - back
		if utf8.RuneStart(b[idx]) {
			if !utf8.FullRune(b[idx:]) {
				return idx
			}
			return len(b)
		}
	}
	return len(b)
}

type loneSurrogateState uint8

const (
	surrogateScanNormal loneSurrogateState = iota
	surrogateScanHex
	surrogateScanPairBS
	surrogateScanPairU
	surrogateScanLowHex
)

// loneSurrogateScanner streams transcript bytes in O(1) memory and reports
// whether the stream contains a lone UTF-16 surrogate escape (\uD800-\uDFFF
// not forming a valid high+low pair), either at the top JSON level (\uD83D)
// or nested inside JSON-encoded string values (such as \\uD83D or \\\\uD83D
// in stringified tool arguments), regardless of backslash run length or chunk
// boundaries.
//
// For a run of k backslashes preceding uXXXX, the lowest set bit (k & -k) is
// the backslash width of one escape at that JSON nesting depth (1 for top
// level, 2 for 1-level nested JSON strings, 4 for 2-level, etc.), so a high
// surrogate is paired only when immediately followed by the same escape width
// and a low surrogate.
type loneSurrogateScanner struct {
	state   loneSurrogateState
	bsCount uint64
	wantBS  uint64
	gotBS   uint64
	hexLen  uint8
	hex     [4]byte
}

func (s *loneSurrogateScanner) Feed(b []byte) bool {
	return slices.ContainsFunc(b, s.FeedByte)
}

func (s *loneSurrogateScanner) FeedByte(c byte) bool {
	switch s.state {
	case surrogateScanNormal:
		if c == '\\' {
			s.bsCount++
			return false
		}
		if c == 'u' && s.bsCount > 0 {
			s.state = surrogateScanHex
			s.hexLen = 0
			return false
		}
		s.bsCount = 0

	case surrogateScanHex:
		if !isHexDigit(c) {
			s.state = surrogateScanNormal
			if c == '\\' {
				s.bsCount = 1
			} else {
				s.bsCount = 0
			}
			return false
		}
		s.hex[s.hexLen] = c
		s.hexLen++
		if s.hexLen < 4 {
			return false
		}
		switch surrogateHexKind(s.hex) {
		case 1:
			s.wantBS = s.bsCount & -s.bsCount
			s.gotBS = 0
			s.bsCount = 0
			s.state = surrogateScanPairBS
		case 2:
			return true
		default:
			s.bsCount = 0
			s.state = surrogateScanNormal
		}

	case surrogateScanPairBS:
		if c != '\\' {
			return true
		}
		s.gotBS++
		if s.gotBS == s.wantBS {
			s.state = surrogateScanPairU
		}

	case surrogateScanPairU:
		if c != 'u' {
			return true
		}
		s.hexLen = 0
		s.state = surrogateScanLowHex

	case surrogateScanLowHex:
		if !isHexDigit(c) {
			return true
		}
		s.hex[s.hexLen] = c
		s.hexLen++
		if s.hexLen < 4 {
			return false
		}
		if surrogateHexKind(s.hex) != 2 {
			return true
		}
		s.bsCount = 0
		s.state = surrogateScanNormal
	}
	return false
}

func (s *loneSurrogateScanner) Finish() bool {
	return s.state == surrogateScanPairBS ||
		s.state == surrogateScanPairU ||
		s.state == surrogateScanLowHex
}

type asciiUnescapeState uint8

const (
	unescapeNormal asciiUnescapeState = iota
	unescapeBackslash
	unescapeUnicodeHex
)

// jsonStringUnescaper streams one JSON string unescaping layer in O(1) memory:
// "\\" becomes '\', ASCII "\u00XX" escapes become their byte value, and any
// other simple or non-ASCII JSON escape becomes a neutral space so an outer
// valid surrogate pair cannot synthesize a false positive at inner layers.
type jsonStringUnescaper struct {
	state  asciiUnescapeState
	hexLen uint8
	hex    [4]byte
}

func (u *jsonStringUnescaper) Feed(b []byte, emit func(byte) bool) bool {
	for _, c := range b {
		if u.FeedByte(c, emit) {
			return true
		}
	}
	return false
}

func (u *jsonStringUnescaper) FeedByte(c byte, emit func(byte) bool) bool {
	switch u.state {
	case unescapeNormal:
		if c == '\\' {
			u.state = unescapeBackslash
			return false
		}
		return emit(c)

	case unescapeBackslash:
		switch c {
		case '\\':
			u.state = unescapeNormal
			return emit('\\')
		case 'u':
			u.state = unescapeUnicodeHex
			u.hexLen = 0
			return false
		case '"', '/', 'b', 'f', 'n', 'r', 't':
			u.state = unescapeNormal
			return emit(' ')
		default:
			u.state = unescapeNormal
			if emit('\\') {
				return true
			}
			return emit(c)
		}

	case unescapeUnicodeHex:
		if isHexDigit(c) {
			u.hex[u.hexLen] = c
			u.hexLen++
			if u.hexLen < 4 {
				return false
			}
			u.state = unescapeNormal
			if u.hex[0] == '0' && u.hex[1] == '0' {
				if v, ok := hexByte(u.hex[2], u.hex[3]); ok && v < 0x80 {
					return emit(v)
				}
			}
			return emit(' ')
		}
		u.state = unescapeNormal
		if emit('\\') || emit('u') {
			return true
		}
		for i := range u.hexLen {
			if emit(u.hex[i]) {
				return true
			}
		}
		if c == '\\' {
			u.state = unescapeBackslash
			return false
		}
		return emit(c)
	}
	return false
}

func (u *jsonStringUnescaper) Finish(emit func(byte) bool) bool {
	switch u.state {
	case unescapeNormal:
		return false
	case unescapeBackslash:
		u.state = unescapeNormal
		return emit('\\')
	case unescapeUnicodeHex:
		u.state = unescapeNormal
		if emit('\\') || emit('u') {
			return true
		}
		for i := range u.hexLen {
			if emit(u.hex[i]) {
				return true
			}
		}
	}
	return false
}

func hexByte(hi, lo byte) (byte, bool) {
	h, ok1 := hexNibble(hi)
	l, ok2 := hexNibble(lo)
	if !ok1 || !ok2 {
		return 0, false
	}
	return h<<4 | l, true
}

func hexNibble(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	default:
		return 0, false
	}
}

// nestedLoneSurrogateScanner checks raw transcript bytes plus two streamed JSON
// string unescaping layers so lone surrogates encoded via ASCII escapes such as
// \u005cud83d or \u005c\u0075d83d inside stringified tool inputs are caught in
// O(1) memory across chunk boundaries.
type nestedLoneSurrogateScanner struct {
	raw    loneSurrogateScanner
	level1 jsonStringUnescaper
	scan1  loneSurrogateScanner
	level2 jsonStringUnescaper
	scan2  loneSurrogateScanner
}

func (s *nestedLoneSurrogateScanner) Feed(b []byte) bool {
	if s.raw.Feed(b) {
		return true
	}
	return s.level1.Feed(b, s.feedLevel1)
}

func (s *nestedLoneSurrogateScanner) feedLevel1(b1 byte) bool {
	if s.scan1.FeedByte(b1) {
		return true
	}
	return s.level2.FeedByte(b1, s.scan2.FeedByte)
}

func (s *nestedLoneSurrogateScanner) Finish() bool {
	if s.raw.Finish() {
		return true
	}
	if s.level1.Finish(s.feedLevel1) {
		return true
	}
	if s.scan1.Finish() {
		return true
	}
	if s.level2.Finish(s.scan2.FeedByte) {
		return true
	}
	return s.scan2.Finish()
}

// surrogateHexKind returns 1 for a high surrogate (D800-DBFF), 2 for a low
// surrogate (DC00-DFFF), or 0 otherwise. Callers verify all 4 bytes are hex.
func surrogateHexKind(hex [4]byte) int {
	if hex[0] != 'd' && hex[0] != 'D' {
		return 0
	}
	switch hex[1] {
	case '8', '9', 'a', 'b', 'A', 'B':
		return 1
	case 'c', 'd', 'e', 'f', 'C', 'D', 'E', 'F':
		return 2
	default:
		return 0
	}
}

func isHexDigit(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func isPlainTranscript(agent parser.AgentType, path string) bool {
	return slices.Contains(plainTranscripts[agent], filepath.Ext(path))
}

// transcriptMayContain returns false only after reading a plain file to EOF.
func transcriptMayContain(agent, path, text string) bool {
	agentType := parser.AgentType(agent)
	if !isPlainTranscript(agentType, path) {
		return true
	}
	// Codex titles and run labels can come from sidecars outside the transcript.
	// Keep the session eligible whenever those path-derived inputs are present.
	if agentType == parser.AgentCodex && !codexSupplementaryInputsAbsent(path) {
		return true
	}
	// Pi subagent runs and Claude subagents may draw from other transcripts.
	if agentType == parser.AgentPi && filepath.Base(path) == "session.jsonl" ||
		agentType == parser.AgentClaude && strings.HasPrefix(filepath.Base(path), "agent-") {
		return true
	}
	if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
		return true
	}
	f, err := os.Open(path)
	if err != nil {
		return true
	}
	defer f.Close()
	needle := []byte(text)
	maxNeedleLen := len(needle)
	for _, marker := range transcriptDependencyMarkers[agentType] {
		maxNeedleLen = max(maxNeedleLen, len(marker))
	}
	readSize := 32*1024 + maxNeedleLen
	overlap := max(0, 6*maxNeedleLen-1)
	buf := make([]byte, readSize+overlap)
	kept := 0
	for {
		n, err := f.Read(buf[kept : kept+readSize])
		data := buf[:kept+n]
		decoded := decodeASCIIUnicodeEscapes(data)
		if bytes.Contains(decoded, needle) {
			return true
		}
		for _, marker := range transcriptDependencyMarkers[agentType] {
			if bytes.Contains(decoded, marker) {
				return true
			}
		}
		if err != nil {
			return err != io.EOF
		}
		kept = min(len(data), overlap)
		copy(buf, data[len(data)-kept:])
	}
}

func codexSupplementaryInputsAbsent(path string) bool {
	for _, inputPath := range parser.CodexSupplementaryInputPaths(path) {
		if _, err := os.Stat(inputPath); err == nil || !os.IsNotExist(err) {
			return false
		}
	}
	return true
}

// decodeASCIIUnicodeEscapes exposes keys hidden by JSON's ASCII Unicode
// escapes. Other bytes remain unchanged for the needle and marker search.
func decodeASCIIUnicodeEscapes(data []byte) []byte {
	if !bytes.Contains(data, []byte(`\u`)) {
		return data
	}
	decoded := make([]byte, 0, len(data))
	for i := 0; i < len(data); i++ {
		if i+6 <= len(data) && data[i] == '\\' && data[i+1] == 'u' {
			value, err := strconv.ParseUint(string(data[i+2:i+6]), 16, 8)
			if err == nil && value < 128 {
				decoded = append(decoded, byte(value))
				i += 5
				continue
			}
		}
		decoded = append(decoded, data[i])
	}
	return decoded
}

var transcriptDependencyMarkers = map[parser.AgentType][][]byte{
	parser.AgentCodex:  {[]byte(`"forked_from_id"`), []byte(`"parent_thread_id"`)},
	parser.AgentPi:     {[]byte(`"parentSession"`), []byte(`"branchedFrom"`)},
	parser.AgentClaude: {[]byte(`"sessionKind"`), []byte(`"derived-from"`), []byte(`persisted-output`), []byte(`persistedOutputPath`)},
}

var plainTranscripts = map[parser.AgentType][]string{
	parser.AgentCodex:       {".jsonl"},
	parser.AgentPi:          {".jsonl"},
	parser.AgentClaude:      {".jsonl"},
	parser.AgentIcodemate:   {".jsonl"},
	parser.AgentPoolside:    {".ndjson"},
	parser.AgentGemini:      {".json", ".jsonl"},
	parser.AgentAmp:         {".json"},
	parser.AgentDeepSeekTUI: {".json"},
	parser.AgentQwenPaw:     {".json"},
}

// firstScopedDataVersion is the oldest version that may be declared. Released
// binaries treated every earlier version as a full rebuild, and their retry
// rows cannot be told apart from complete rows at the archive version.
const firstScopedDataVersion = 131

const (
	// scopedUpgradePendingKey is the stats key that keeps startup sync and cold
	// reads waiting until a full sync pass has reparsed affected sources.
	scopedUpgradePendingKey = "scoped_upgrade_pending"
	scopedUpgradeFromKey    = "scoped_upgrade_from"
)

// RetryDataVersionSQL keeps restored or moved rows outside the promotion range.
// Never raise an old version: usage still needs it to interpret token totals.
// Bind the retry version twice.
const RetryDataVersionSQL = `MIN(data_version, COALESCE(
    (SELECT value - 1 FROM stats WHERE key = '` + scopedUpgradeFromKey + `' AND sessions.data_version < ?), ?))`

// ScopedUpgradePending reports whether a successful full sync pass still needs
// to reparse the sources affected by a scoped parser upgrade.
func (db *DB) ScopedUpgradePending(ctx context.Context) (bool, error) {
	pending, err := scopedUpgradePending(ctx, db.Reader())
	if err != nil {
		return false, fmt.Errorf("checking pending scoped upgrade: %w", err)
	}
	return pending, nil
}

func scopedUpgradePending(ctx context.Context, conn interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
},
) (bool, error) {
	var pending bool
	err := conn.QueryRowContext(ctx,
		"SELECT EXISTS(SELECT 1 FROM stats WHERE key = ? AND value > 0)",
		scopedUpgradePendingKey,
	).Scan(&pending)
	return pending, err
}

// ScopedDataVersionProviders returns the providers to reparse when an
// archive moves from one parser version to another. It returns nil when any
// version in the range requires a full rebuild.
func ScopedDataVersionProviders(from, to int) []parser.AgentType {
	if from <= 0 || from >= to {
		return nil
	}
	affected := []parser.AgentType{}
	for version := from + 1; version <= to; version++ {
		providers, ok := DataVersionScopes[version]
		if !ok {
			return nil
		}
		affected = append(affected, providers...)
	}
	slices.Sort(affected)
	return slices.Compact(affected)
}

// ScopedDataVersionProvidersForArchive returns the providers to reparse for a
// full or usage-only archive moving between parser versions. It returns nil
// when any version in the range requires a full rebuild.
func ScopedDataVersionProvidersForArchive(from, to int, usageOnly bool) []parser.AgentType {
	if from <= 0 || from >= to {
		return nil
	}
	affected := []parser.AgentType{}
	for version := from + 1; version <= to; version++ {
		if _, ok := DataVersionScopes[version]; !ok {
			return nil
		}
		affected = append(affected, versionScopedProviders(version, usageOnly)...)
	}
	slices.Sort(affected)
	return slices.Compact(affected)
}

// AgentDataVersion returns the newest parser version that changed an agent.
func AgentDataVersion(agent parser.AgentType) int { return agentDataVersion(agent, false) }

// AgentCacheDataVersion skips versions whose affected sessions have their
// cache entries invalidated individually.
func AgentCacheDataVersion(agent parser.AgentType) int { return agentDataVersion(agent, true) }

func agentDataVersion(agent parser.AgentType, skipConditioned bool) int {
	for version := DataVersion; version > 0; version-- {
		providers, ok := DataVersionScopes[version]
		if !ok {
			return version
		}
		if _, conditioned := DataVersionSessionScopes[version]; skipConditioned && conditioned {
			continue
		}
		for _, provider := range providers {
			if slices.Contains(parser.ProviderStoredAgents(provider), agent) {
				return version
			}
		}
	}
	return 0
}

// FullRebuildDataVersion returns the newest parser version that requires a
// full rebuild.
func FullRebuildDataVersion() int {
	for version := DataVersion; version > 0; version-- {
		if _, ok := DataVersionScopes[version]; !ok {
			return version
		}
	}
	return 0
}

// validateDataVersionScopes rejects declarations that a scoped upgrade cannot
// apply safely.
func validateDataVersionScopes(scopes map[int][]parser.AgentType) error {
	for version, providers := range scopes {
		for _, provider := range providers {
			if _, ok := parser.AgentByType(provider); !ok {
				return fmt.Errorf(
					"data version %d: %q is not a registered provider",
					version, provider,
				)
			}
		}
		if version < firstScopedDataVersion || version > DataVersion {
			return fmt.Errorf(
				"data version %d: declare only versions %d through %d",
				version, firstScopedDataVersion, DataVersion,
			)
		}
	}
	return nil
}

// CompleteScopedUpgrade clears the pending marker after a full pass. Keep the
// starting version for sources whose providers were disabled during that pass.
func (db *DB) CompleteScopedUpgrade(ctx context.Context) error {
	var pending bool
	if err := db.Update(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, "DELETE FROM stats WHERE key = ? AND value <= ?", scopedUpgradePendingKey, DataVersion)
		if err != nil {
			return err
		}
		cleared, err := result.RowsAffected()
		if err != nil || cleared == 0 {
			return err
		}
		pending, err = prepareToolSubstringIndexTx(ctx, tx)
		return err
	}); err != nil {
		return err
	}
	if pending {
		db.queueToolIndexRepair()
		if db.deferToolIndex {
			return nil
		}
		db.scopedRepairOwed.Store(true)
	}
	if !db.scopedRepairOwed.Load() {
		return nil
	}
	if err := db.RepairMessageFTS(ctx); err != nil {
		return err
	}
	db.scopedRepairOwed.Store(false)
	return nil
}

func AdvanceDataVersion(ctx context.Context, tx *sql.Tx, target int) error {
	return AdvanceDataVersionForArchive(ctx, tx, target, false)
}

func AdvanceDataVersionForArchive(ctx context.Context, tx *sql.Tx, target int, usageOnly bool) error {
	current, _, err := ReadUserVersion(ctx, tx)
	if err != nil {
		return fmt.Errorf("reading data version: %w", err)
	}
	if current < target {
		if _, err := tx.ExecContext(ctx, "DELETE FROM stats WHERE key = ?", scopedUpgradeFromKey); err != nil {
			return err
		}
	}
	providers := ScopedDataVersionProviders(current, target)
	conditioned := false
	if providers != nil {
		var allAgents, cacheAgents []parser.AgentType
		for version := current + 1; version <= target; version++ {
			versionProviders := versionScopedProviders(version, usageOnly)
			if len(versionProviders) == 0 {
				continue
			}
			_, hasCondition := DataVersionSessionScopes[version]
			conditioned = conditioned || hasCondition
			for _, provider := range versionProviders {
				agents := parser.ProviderStoredAgents(provider)
				allAgents = append(allAgents, agents...)
				if !hasCondition || DataVersionInvalidatesSkipCache[version] {
					cacheAgents = append(cacheAgents, agents...)
				}
			}
		}
		if len(allAgents) > 0 {
			if err := invalidateAgentParseCaches(ctx, tx, "source_failures", "cache_key", allAgents); err != nil {
				return err
			}
			if len(cacheAgents) > 0 {
				if err := invalidateAgentParseCaches(ctx, tx, "skipped_files", "file_path", cacheAgents); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO stats(key, value) VALUES (?, ?)
				 ON CONFLICT(key) DO UPDATE SET value = max(value, excluded.value)`,
				scopedUpgradePendingKey, target,
			); err != nil {
				return fmt.Errorf("recording pending scoped upgrade: %w", err)
			}
		}
		if err := promoteUnaffectedSessions(ctx, tx, current, target, usageOnly); err != nil {
			return err
		}
		if conditioned {
			if _, err := tx.ExecContext(ctx, "INSERT INTO stats(key, value) VALUES (?, ?)", scopedUpgradeFromKey, current); err != nil {
				return err
			}
			if err := invalidateStaleSkippedFiles(ctx, tx, target); err != nil {
				return err
			}
		}
	}
	return WriteUserVersion(ctx, tx, max(current, target))
}

// invalidateAgentParseCaches deletes entries for affected agents and
// unqualified entries, which could belong to any provider.
func invalidateAgentParseCaches(ctx context.Context, tx *sql.Tx, table, key string, agents []parser.AgentType) error {
	where := []string{"instr(" + key + ", ?) = 0"}
	args := []any{ProviderAgentSkipMarker}
	// Repeated agents across versions can exceed SQLite's expression depth.
	slices.Sort(agents)
	for _, agent := range slices.Compact(agents) {
		qualifier := ProviderAgentSkipMarker + string(agent)
		where = append(where, "instr("+key+" || '?', ?) > 0", "instr("+key+", ?) > 0")
		args = append(args, qualifier+"?", qualifier+"&")
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE "+strings.Join(where, " OR "), args...); err != nil {
		return fmt.Errorf("invalidating %s parser cache: %w", table, err)
	}
	return nil
}

// invalidateStaleSkippedFiles removes cache entries whose source contains a
// stale session. One physical source can have several virtual member paths.
func invalidateStaleSkippedFiles(ctx context.Context, tx *sql.Tx, target int) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM skipped_files WHERE instr(file_path, ?) > 0 AND EXISTS (
		SELECT 1 FROM (SELECT substr(skipped_files.file_path, 1, instr(skipped_files.file_path, ?) - 1) AS p) k
		JOIN sessions s ON s.file_path >= k.p AND s.file_path < k.p || '$'
		WHERE (s.file_path = k.p OR substr(s.file_path, length(k.p) + 1, 1) = '#')
		AND s.data_version < ? AND s.source_missing_at IS NULL)`, ProviderAgentSkipMarker, ProviderAgentSkipMarker, target)
	if err != nil {
		return fmt.Errorf("invalidating stale source skip cache: %w", err)
	}
	return nil
}

// affectedSessions returns a WHERE predicate for rows that still need a parse.
// When deferring checks, leave individual files for sync.
// Shared databases have only member rows, so settle those at open.
func affectedSessions(current, target int, usageOnly, deferChecks bool) (string, []any) {
	var args []any
	var affected []string
	for version := current + 1; version <= target; version++ {
		var agents []string
		for _, provider := range versionScopedProviders(version, usageOnly) {
			for _, agent := range parser.ProviderStoredAgents(provider) {
				agents = append(agents, string(agent))
			}
		}
		if len(agents) == 0 {
			continue
		}
		ph, values := InPlaceholders(agents)
		args = append(args, values...)
		clause := "agent IN " + ph
		if condition, ok := DataVersionSessionScopes[version]; ok {
			if deferChecks {
				condition = "CASE WHEN instr(file_path, '#') > 0 AND agentsview_virtual_member(agent, file_path) THEN (" + condition + ") ELSE 1 END"
			}
			clause += " AND COALESCE((" + condition + "), 0)"
		}
		affected = append(affected, "("+clause+")")
	}
	if len(affected) == 0 {
		return "0", nil
	}
	return strings.Join(affected, " OR "), args
}

func promoteUnaffectedSessions(ctx context.Context, tx *sql.Tx, current, target int, usageOnly bool) error {
	affected, args := affectedSessions(current, target, usageOnly, true)
	query := `UPDATE sessions SET data_version = ? WHERE data_version >= ? AND data_version < ? AND NOT (` + affected + ")"
	if _, err := tx.ExecContext(ctx, query, append([]any{target, current, target}, args...)...); err != nil {
		return fmt.Errorf("advancing unaffected parser versions: %w", err)
	}
	return nil
}

const uncheckedVersionBounds = "data_version >= ? AND data_version < ?"

// SettleUnaffectedSource checks a transcript without holding the archive writer.
// Rows below the original version and at DataVersion-1 are retries, not candidates.
func (db *DB) SettleUnaffectedSource(ctx context.Context, provider parser.AgentType, path string) (bool, error) {
	from := int(db.scopedUpgradeFrom.Load())
	if from == 0 || from >= DataVersion-1 {
		return false, nil
	}
	usageOnly := db.UsageOnlyStorage()
	agents := parser.ProviderStoredAgents(provider)
	for version := from + 1; version <= DataVersion; version++ {
		if _, ok := DataVersionSessionScopes[version]; ok {
			continue
		}
		for _, p := range versionScopedProviders(version, usageOnly) {
			agents = slices.DeleteFunc(agents, func(agent parser.AgentType) bool { return slices.Contains(parser.ProviderStoredAgents(p), agent) })
		}
		if len(agents) == 0 {
			return false, nil
		}
	}
	var names []string
	for _, agent := range agents {
		names = append(names, string(agent))
	}
	ph, values := InPlaceholders(names)
	affected, args := affectedSessions(from, DataVersion, usageOnly, false)

	rows, err := db.Reader().Query(ctx, "SELECT id FROM sessions INDEXED BY idx_sessions_file_path WHERE file_path = ? AND "+uncheckedVersionBounds+" AND agent IN "+ph+" AND NOT ("+affected+")",
		slices.Concat([]any{path, from, DataVersion - 1}, values, args)...)
	if err != nil {
		return false, err
	}
	ids, err := ScanStrings(rows)
	if err != nil || len(ids) == 0 {
		return false, err
	}
	return db.stampUnaffectedSessions(ctx, ids, from)
}

func (db *DB) stampUnaffectedSessions(ctx context.Context, ids []string, from int) (bool, error) {
	var changed bool
	err := db.Update(ctx, func(tx *sql.Tx) error {
		return QueryChunkedSize(ids, MaxSQLVars-3, func(chunk []string) error {
			stamped, _, err := stampSessionsTx(ctx, tx, chunk, from, DataVersion-1, DataVersion)
			changed = changed || stamped
			return err
		})
	})
	return changed, err
}

func stampSessionsTx(ctx context.Context, tx *sql.Tx, ids []string, from, below, to int) (bool, int, error) {
	var corrected int64
	ph, args := InPlaceholders(ids)
	if from < ClaudeSplitResponseDataVersion {
		// Count only the largest snapshot per response. Updating local_modified_at
		// on unchanged rows would reset the mirror cursor for pending label edits.
		result, err := tx.ExecContext(ctx, `
			UPDATE sessions SET total_output_tokens = MAX(0, total_output_tokens - r.repeated),
				local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
			FROM (
				SELECT session_id, SUM(extra) AS repeated FROM (
					SELECT session_id, SUM(output_tokens) - MAX(output_tokens) AS extra
					FROM messages WHERE session_id IN `+ph+` AND claude_message_id != '' AND has_output_tokens != 0
					GROUP BY session_id, claude_message_id, claude_request_id
				) GROUP BY session_id
			) r WHERE sessions.id = r.session_id AND r.repeated > 0 AND total_output_tokens > 0 AND `+uncheckedVersionBounds,
			append(args, from, min(below, ClaudeSplitResponseDataVersion))...)
		if err != nil {
			return false, 0, err
		}
		corrected, err = result.RowsAffected()
		if err != nil {
			return false, 0, err
		}
	}
	result, err := tx.ExecContext(ctx, "UPDATE sessions SET data_version = ? WHERE "+uncheckedVersionBounds+" AND id IN "+ph, append([]any{to, from, below}, args...)...)
	if err != nil {
		return false, 0, err
	}
	n, err := result.RowsAffected()
	return n > 0, int(corrected), err
}

// allVersionsConditionedAfter reports whether every data version above after
// that includes agent has a session condition in DataVersionSessionScopes.
func allVersionsConditionedAfter(agent parser.AgentType, after int) bool {
	for version := after + 1; version <= DataVersion; version++ {
		if _, conditioned := DataVersionSessionScopes[version]; conditioned {
			continue
		}
		for _, provider := range DataVersionScopes[version] {
			if slices.Contains(parser.ProviderStoredAgents(provider), agent) {
				return false
			}
		}
	}
	return true
}

// CorrectClaudeOutputTotals fixes totals even when the transcript is gone.
// Keep older parser work on the retry marker so a returning file gets reparsed
// without subtracting the same snapshots again.
func (db *DB) CorrectClaudeOutputTotals(ctx context.Context) (int, error) {
	var corrected int
	from := db.scopedUpgradeFrom.Load()
	for _, provider := range DataVersionScopes[291] {
		for _, agent := range parser.ProviderStoredAgents(provider) {
			rows, err := db.Reader().Query(ctx, "SELECT id FROM sessions WHERE agent = ? AND data_version < ?", string(agent), ClaudeSplitResponseDataVersion)
			if err != nil {
				return corrected, err
			}
			ids, err := ScanStrings(rows)
			if err != nil {
				return corrected, err
			}
			onlyTotals := from > 0 && from <= 289 && AgentDataVersion(agent) == 291
			// When every later version affecting agent is conditioned, stamp
			// [from, 290) to 291 (not the retry marker DataVersion-1) so
			// SettleUnaffectedSource still checks present transcripts without
			// forcing a full reparse of every session in the archive.
			conditionedAfter291 := !onlyTotals && from > 0 && from <= 289 &&
				DataVersion-1 > 291 && allVersionsConditionedAfter(agent, 291)
			for batch := range slices.Chunk(ids, 100) {
				var count int
				err := db.Update(ctx, func(tx *sql.Tx) error {
					if onlyTotals {
						_, n, err := stampSessionsTx(ctx, tx, batch, 289, ClaudeSplitResponseDataVersion, DataVersion)
						if err != nil {
							return err
						}
						count = n
					} else if conditionedAfter291 {
						_, n, err := stampSessionsTx(ctx, tx, batch, int(from), ClaudeSplitResponseDataVersion, 291)
						if err != nil {
							return err
						}
						count = n
					}
					_, n, err := stampSessionsTx(ctx, tx, batch, 0, ClaudeSplitResponseDataVersion, DataVersion-1)
					count += n
					return err
				})
				if err != nil {
					return corrected, err
				}
				corrected += count
			}
		}
	}
	return corrected, nil
}
