package db

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
)

// dataVersionScopes maps a parser data version to the providers whose stored
// output it changes. A declared version reparses those providers' sources in
// place; an undeclared version requires a full rebuild.
//
// Declare a version only when the reparse preserves source and session
// identities, and prove that with a regression test. List every provider
// whose output changes, including each provider that shares the changed
// parser. A provider left out keeps stale output marked as current.
// Validate the map with validateDataVersionScopes.
var dataVersionScopes = map[int][]parser.AgentType{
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
	200: {parser.AgentClaude, parser.AgentCowork, parser.AgentQoder, parser.AgentIcodemate, parser.AgentOpenClaude, parser.AgentAmp, parser.AgentCursor, parser.AgentFactory, parser.AgentIflow, parser.AgentOpenClaw, parser.AgentQClaw, parser.AgentDevin, parser.AgentOpenHands, parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode, parser.AgentInterpreter, parser.AgentOpenCode, parser.AgentKilo, parser.AgentMiMoCode, parser.AgentPi, parser.AgentOMP, parser.AgentOMO, parser.AgentStepCode, parser.AgentDirectAPI, parser.AgentPrimeAgent, parser.AgentKimi, parser.AgentKimiWork, parser.AgentCline, parser.AgentCrush, parser.AgentGoose, parser.AgentGrok, parser.AgentKiloLegacy, parser.AgentPoolside, parser.AgentRooCode, parser.AgentZCode},
	201: {parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode, parser.AgentInterpreter},
	202: {parser.AgentClaude, parser.AgentCodex},
	203: {parser.AgentAntigravity, parser.AgentAntigravityCLI},
	204: {parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode, parser.AgentInterpreter},
}

// dataVersionSessionScopes optionally narrows a scoped version to sessions
// matching a SQL condition. A regression test must prove that sessions outside
// the condition cannot change. For transcriptContains, the text must appear
// byte-for-byte in each affected session's own file.
var dataVersionSessionScopes = map[int]string{}

func transcriptContains(text string) string {
	return "agentsview_transcript_may_contain(COALESCE(agent, ''), COALESCE(file_path, ''), CAST(x'" + hex.EncodeToString([]byte(text)) + "' AS TEXT))"
}

// transcriptMayContain returns false only after reading a plain file to EOF.
func transcriptMayContain(agent, path, text string) bool {
	return transcriptMayContainOpen(parser.AgentType(agent), path, text,
		func(path string) (io.ReadCloser, error) { return os.Open(path) })
}

func transcriptMayContainOpen(
	agent parser.AgentType,
	path, text string,
	open func(string) (io.ReadCloser, error),
) bool {
	ext := filepath.Ext(path)
	if !plainTranscriptPath(agent, path, ext) {
		return true
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return true
	}
	f, err := open(path)
	if err != nil {
		return true
	}
	defer f.Close()
	needle := []byte(text)
	buf := make([]byte, 32*1024+len(needle))
	kept := 0
	for {
		n, err := f.Read(buf[kept:])
		data := buf[:kept+n]
		if bytes.Contains(data, needle) {
			return true
		}
		if err != nil {
			return err != io.EOF
		}
		kept = min(len(data), max(0, len(needle)-1))
		copy(buf, data[len(data)-kept:])
	}
}

// dataVersionUsageOnlyScopes limits projection upgrades to usage-only archives.
var dataVersionUsageOnlyScopes = map[int]bool{codexUsageClassificationDataVersion: true}

func plainTranscriptPath(agent parser.AgentType, path, ext string) bool {
	switch ext {
	case ".jsonl", ".txt", ".ndjson":
		return true
	case ".json":
		base := filepath.Base(path)
		switch agent {
		case parser.AgentGemini:
			chatsDir := filepath.Dir(path)
			projectDir := filepath.Dir(chatsDir)
			return filepath.Base(chatsDir) == "chats" &&
				filepath.Base(filepath.Dir(projectDir)) == "tmp" &&
				strings.HasPrefix(base, "session-")
		case parser.AgentAmp:
			return parser.IsAmpThreadFileName(base)
		case parser.AgentDeepSeekTUI:
			return base != "latest.json" && base != "offline_queue.json" &&
				parser.IsValidSessionID(strings.TrimSuffix(base, ".json"))
		case parser.AgentQwenPaw:
			return qwenPawTranscriptPath(path)
		case parser.AgentHermes:
			if !strings.HasPrefix(base, "session_") {
				return false
			}
			id := strings.TrimPrefix(strings.TrimSuffix(base, ".json"), "session_")
			return missingAlternativeTranscript(filepath.Join(filepath.Dir(path), id+".jsonl"))
		case parser.AgentPositron, parser.AgentVSCodeCopilot:
			return parser.IsValidSessionID(strings.TrimSuffix(base, ".json")) &&
				missingAlternativeTranscript(strings.TrimSuffix(path, ".json")+".jsonl")
		case parser.AgentCortex:
			return parser.IsCortexSessionFile(base) &&
				missingAlternativeTranscript(strings.TrimSuffix(path, ".json")+".history.jsonl")
		default:
			return false
		}
	}
	return false
}

func qwenPawTranscriptPath(path string) bool {
	base, ok := strings.CutSuffix(filepath.Base(path), ".json")
	if !ok || !parser.IsValidQwenPawIDPart(base) {
		return false
	}
	sessionsDir := filepath.Dir(path)
	if filepath.Base(sessionsDir) == "sessions" {
		return parser.IsValidQwenPawIDPart(filepath.Base(filepath.Dir(sessionsDir)))
	}
	sessions := filepath.Dir(sessionsDir)
	return filepath.Base(sessions) == "sessions" &&
		parser.IsValidQwenPawIDPart(filepath.Base(filepath.Dir(sessions))) &&
		parser.IsValidQwenPawIDPart(filepath.Base(sessionsDir))
}

func missingAlternativeTranscript(path string) bool {
	_, err := os.Stat(path)
	return os.IsNotExist(err)
}

// firstScopedDataVersion is the oldest version that may be declared. Released
// binaries treated every earlier version as a full rebuild, and their retry
// rows cannot be told apart from complete rows at the archive version.
const firstScopedDataVersion = 131

// scopedUpgradePendingKey is the stats key that keeps startup sync and cold
// reads waiting until a full sync pass has reparsed affected sources.
const scopedUpgradePendingKey = "scoped_upgrade_pending"

// ScopedUpgradePending reports whether a successful full sync pass still needs
// to reparse the sources affected by a scoped parser upgrade.
func (db *DB) ScopedUpgradePending(ctx context.Context) (bool, error) {
	pending, err := scopedUpgradePending(ctx, db.getReader())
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
		providers, ok := dataVersionScopes[version]
		if !ok {
			return nil
		}
		affected = append(affected, providers...)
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
	for version := dataVersion; version > 0; version-- {
		providers, ok := dataVersionScopes[version]
		if !ok {
			return version
		}
		if _, conditioned := dataVersionSessionScopes[version]; skipConditioned && conditioned {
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

// fullRebuildDataVersion returns the newest parser version that requires a
// full rebuild.
func fullRebuildDataVersion() int {
	for version := dataVersion; version > 0; version-- {
		if _, ok := dataVersionScopes[version]; !ok {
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
		if version < firstScopedDataVersion || version > dataVersion {
			return fmt.Errorf(
				"data version %d: declare only versions %d through %d",
				version, firstScopedDataVersion, dataVersion,
			)
		}
	}
	return nil
}

// CompleteScopedUpgrade records that a full sync pass reparsed the sources of
// every scoped upgrade up to the running parser version.
func (db *DB) CompleteScopedUpgrade(ctx context.Context) error {
	var pending bool
	if err := db.Update(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, "DELETE FROM stats WHERE key = ? AND value <= ?", scopedUpgradePendingKey, dataVersion)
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

func advanceDataVersion(ctx context.Context, tx *sql.Tx, target int) error {
	return advanceDataVersionForArchive(ctx, tx, target, false)
}

func advanceDataVersionForArchive(ctx context.Context, tx *sql.Tx, target int, usageOnly bool) error {
	current, _, err := readUserVersion(ctx, tx)
	if err != nil {
		return fmt.Errorf("reading data version: %w", err)
	}
	providers := ScopedDataVersionProviders(current, target)
	conditioned := false
	if len(providers) > 0 {
		var allAgents, cacheAgents []parser.AgentType
		for version := current + 1; version <= target; version++ {
			if dataVersionUsageOnlyScopes[version] && !usageOnly {
				continue
			}
			_, hasCondition := dataVersionSessionScopes[version]
			conditioned = conditioned || hasCondition
			for _, provider := range dataVersionScopes[version] {
				agents := parser.ProviderStoredAgents(provider)
				allAgents = append(allAgents, agents...)
				if !hasCondition {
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
	}
	if providers != nil {
		if err := promoteUnaffectedSessions(ctx, tx, current, target, usageOnly); err != nil {
			return err
		}
		if conditioned {
			if err := invalidateStaleSkippedFiles(ctx, tx, target); err != nil {
				return err
			}
		}
	}
	return writeUserVersion(ctx, tx, max(current, target))
}

// invalidateAgentParseCaches deletes entries for affected agents and
// unqualified entries, which could belong to any provider.
func invalidateAgentParseCaches(ctx context.Context, tx *sql.Tx, table, key string, agents []parser.AgentType) error {
	where := []string{"instr(" + key + ", ?) = 0"}
	args := []any{ProviderAgentSkipMarker}
	for _, agent := range agents {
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

// promoteUnaffectedSessions stamps complete unaffected session rows with the
// target version. Rows below the archive version are retry markers and stay
// stale.
func promoteUnaffectedSessions(ctx context.Context, tx *sql.Tx, current, target int, usageOnly bool) error {
	args := []any{target, current, target}
	var affected []string
	for version := current + 1; version <= target; version++ {
		var agents []parser.AgentType
		for _, provider := range dataVersionScopes[version] {
			agents = append(agents, parser.ProviderStoredAgents(provider)...)
		}
		for _, agent := range agents {
			args = append(args, string(agent))
		}
		clause := "agent IN (" + strings.TrimSuffix(strings.Repeat("?,", len(agents)), ",") + ")"
		if dataVersionUsageOnlyScopes[version] && !usageOnly {
			clause += " AND 0"
		}
		if condition, ok := dataVersionSessionScopes[version]; ok {
			clause += " AND COALESCE((" + condition + "), 0)"
		}
		affected = append(affected, "("+clause+")")
	}
	query := `UPDATE sessions SET data_version = ? WHERE data_version >= ? AND data_version < ?`
	query += " AND NOT (" + strings.Join(affected, " OR ") + ")"
	if _, err := tx.ExecContext(ctx, query, args...); err != nil {
		return fmt.Errorf("advancing unaffected parser versions: %w", err)
	}
	return nil
}
