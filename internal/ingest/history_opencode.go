package ingest

import (
	"context"
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/opencode"
	"go.kenn.io/agentsview/internal/usagefacts"
)

func shouldPreserveOpenCodeFormatArchive(
	ctx context.Context,
	agent parser.AgentType,
	candidate Candidate,
	prior *PriorSession,
	options ContentOptions,
) (bool, error) {
	path := candidate.Parsed.Session.File.Path
	if path == "" {
		path = derefString(candidate.Session.FilePath)
	}
	if IsClaudeFormatTranscript(agent, path) {
		return false, nil
	}
	storedHash := derefString(prior.Session.FileHash)
	storedPath := derefString(prior.Session.FilePath)
	storedMtime := derefInt64(prior.Session.FileMtime)
	currentMtime := candidate.Parsed.Session.File.Mtime
	if currentMtime == 0 {
		currentMtime = derefInt64(candidate.Session.FileMtime)
	}
	currentHash := candidate.Parsed.Session.File.Hash
	if currentHash == "" {
		currentHash = derefString(candidate.Session.FileHash)
	}
	storedHasStorageFingerprint := parser.HasOpenCodeStorageFingerprint(storedHash)
	currentIsStorage := IsOpenCodeFormatStoragePath(agent, path) ||
		IsOpenCodeFormatSQLiteVirtualPath(agent, path)
	storedIsStorage := IsOpenCodeFormatStoragePath(agent, storedPath) ||
		IsOpenCodeFormatSQLiteVirtualPath(agent, storedPath) ||
		(storedPath == "" && storedHasStorageFingerprint)
	if !currentIsStorage && !storedIsStorage {
		return false, nil
	}
	storedIsSQLiteVirtual := IsOpenCodeFormatSQLiteVirtualPath(agent, storedPath)
	storedIsStorageArchive := IsOpenCodeFormatStoragePath(agent, storedPath) ||
		(storedPath == "" && storedHasStorageFingerprint)
	if storedIsSQLiteVirtual {
		storedIsStorageArchive = false
	}
	sqliteLegacyToV2 := IsOpenCodeFormatSQLiteVirtualPath(agent, path) && !storedIsStorageArchive
	if sqliteLegacyToV2 {
		// Protect archived v1/v1+api/v2+v1 transcripts across lossy OpenCode v2
		// migrations:
		//   1. Dropping legacy v1 message/part tables (any legacy provenance -> V2).
		//   2. OpenCode's loose_psylocke migration moving a 1.18.25 mixed CLI/API
		//      session into session_v2 (V1Mixed or pre-295 legacy -> V2V1), which
		//      drops /api/session rows from session_message whenever message rows
		//      also exist for that session.
		// Pre-295 archives left SourceVersion empty: protect legacy pre-digest
		// archives and opencode-child:v1 digests with legacy part rows (parts > 0),
		// while letting native v2 archives (SourceVersion == "opencode-v2", or
		// pre-295 opencode-child:v1 digests with parts == 0) and already-upgraded
		// session_v2 archives (V2V1 -> V2V1) accept reverts.
		currentSV := candidate.Parsed.Session.SourceVersion
		if currentSV == "" {
			currentSV = candidate.Session.SourceVersion
		}
		switch currentSV {
		case opencode.SourceVersionV2:
			switch prior.Session.SourceVersion {
			case opencode.SourceVersionV1, opencode.SourceVersionV1Mixed, opencode.SourceVersionV2V1:
				// Explicit legacy provenance.
			case opencode.SourceVersionV2:
				return false, nil
			default:
				hasLegacyParts, isChildDigest := opencode.OpenCodeChildDigestHasLegacyParts(storedHash)
				if isChildDigest && !hasLegacyParts {
					return false, nil
				}
			}
		case opencode.SourceVersionV2V1:
			switch prior.Session.SourceVersion {
			case opencode.SourceVersionV1Mixed:
				// Explicit 1.18.25 mixed CLI/API provenance.
			case opencode.SourceVersionV1, opencode.SourceVersionV2V1, opencode.SourceVersionV2:
				return false, nil
			default:
				hasLegacyParts, isChildDigest := opencode.OpenCodeChildDigestHasLegacyParts(storedHash)
				if isChildDigest && !hasLegacyParts {
					return false, nil
				}
			}
		default:
			return false, nil
		}
	}
	if storedHasStorageFingerprint &&
		parser.HasOpenCodeStorageFingerprint(currentHash) &&
		!opencode.OpenCodeStorageFingerprintMissing(storedHash, currentHash) {
		return false, nil
	}
	if err := prior.loadMessages(ctx); err != nil {
		return false, err
	}
	hasUsageOnlyCounts := sqliteLegacyToV2 && options.ArchiveContent.UsageOnly() &&
		(prior.Session.MessageCount > 0 || prior.Session.UserMessageCount > 0)
	if len(prior.Messages) == 0 && !hasUsageOnlyCounts {
		return false, nil
	}
	if storedIsStorageArchive &&
		IsOpenCodeFormatSQLiteVirtualPath(agent, path) &&
		currentMtime != 0 && storedMtime != 0 && currentMtime <= storedMtime {
		return true, nil
	}
	if options.ArchiveContent.UsageOnly() {
		if sqliteLegacyToV2 &&
			(candidate.Session.MessageCount < prior.Session.MessageCount ||
				candidate.Session.UserMessageCount < prior.Session.UserMessageCount) {
			return true, nil
		}
		return openCodeProjectedUsageLooksIncomplete(
			candidate.Messages, prior.Messages, options.ArchiveContent, sqliteLegacyToV2,
		), nil
	}
	if sqliteLegacyToV2 {
		return openCodeSQLiteV2MigrationLooksIncomplete(candidate.Messages, prior.Messages), nil
	}
	return OpenCodeLegacyArchiveLooksIncomplete(candidate.Messages, prior.Messages), nil
}

func openCodeProjectedUsageLooksIncomplete(
	parsed, stored []db.Message, policy config.ArchiveContent, allowDroppedZeroCost bool,
) bool {
	_, currentMessages := db.ProjectSessionForStoragePolicy(
		db.Session{}, parsed, policy,
	)
	_, storedMessages := db.ProjectSessionForStoragePolicy(
		db.Session{}, stored, policy,
	)
	return openCodeUsageOnlyArchiveLooksIncomplete(
		currentMessages, storedMessages, allowDroppedZeroCost,
	)
}

// IsClaudeFormatTranscript reports whether path is a session-bearing Claude
// projects-layout transcript for an agent that uses the shared DAG parser.
func IsClaudeFormatTranscript(agent parser.AgentType, path string) bool {
	if !IsClaudeFormatAgent(agent) {
		return false
	}
	name := filepath.Base(path)
	return name != ".jsonl" && strings.HasSuffix(name, ".jsonl")
}

// RestoresPersistedToolResults reports transcripts whose parser flags
// unresolved persisted-output tool results for archive restoration.
func RestoresPersistedToolResults(agent parser.AgentType, path string) bool {
	if IsClaudeFormatTranscript(agent, path) {
		return true
	}
	if agent != parser.AgentCodeBuddy {
		return false
	}
	name := filepath.Base(path)
	return name != ".jsonl" && strings.HasSuffix(name, ".jsonl")
}

// IsClaudeFormatAgent reports agents that use the shared Claude DAG parser.
func IsClaudeFormatAgent(agent parser.AgentType) bool {
	return agent == parser.AgentClaude || agent == parser.AgentIcodemate
}

// IsOpenCodeFormatStorageAgent reports agents that consume OpenCode storage.
func IsOpenCodeFormatStorageAgent(agent parser.AgentType) bool {
	return agent == parser.AgentOpenCode ||
		agent == parser.AgentKilo ||
		agent == parser.AgentIcodemate ||
		agent == parser.AgentMiMoCode
}

// OpenCodeFormatDBName returns the provider's OpenCode-format container name.
func OpenCodeFormatDBName(agent parser.AgentType) string {
	switch agent {
	case parser.AgentOpenCode:
		return "opencode.db"
	case parser.AgentKilo:
		return "kilo.db"
	case parser.AgentMiMoCode:
		return "mimocode.db"
	case parser.AgentIcodemate:
		return "icodemate.db"
	default:
		return ""
	}
}

// IsOpenCodeFormatStoragePath reports a JSON storage member path.
func IsOpenCodeFormatStoragePath(agent parser.AgentType, path string) bool {
	return strings.HasSuffix(path, ".json") &&
		!IsOpenCodeFormatSQLiteVirtualPath(agent, path)
}

// IsOpenCodeFormatContainerSource reports a storage member or SQLite member.
func IsOpenCodeFormatContainerSource(agent parser.AgentType, path string) bool {
	return IsOpenCodeFormatStorageAgent(agent) &&
		(IsOpenCodeFormatStoragePath(agent, path) ||
			IsOpenCodeFormatSQLiteVirtualPath(agent, path))
}

// IsOpenCodeFormatSQLiteVirtualPath reports a provider container member path.
func IsOpenCodeFormatSQLiteVirtualPath(
	agent parser.AgentType, path string,
) bool {
	if !IsOpenCodeFormatStorageAgent(agent) {
		return false
	}
	if agent == parser.AgentOpenCode {
		_, _, ok := parser.ParseOpenCodeSQLiteVirtualPath(path)
		return ok
	}
	_, _, ok := parser.ParseVirtualSourcePathForBase(
		path, OpenCodeFormatDBName(agent),
	)
	return ok
}

// OpenCodeLegacyArchiveLooksIncomplete compares full-content rows using the
// historical OpenCode archive rules.
func OpenCodeLegacyArchiveLooksIncomplete(parsed, stored []db.Message) bool {
	if parsed == nil {
		return len(stored) > 0
	}
	if len(parsed) < len(stored) {
		return true
	}
	for i := range stored {
		if openCodeMessageLooksIncomplete(parsed[i], stored[i]) {
			return true
		}
	}
	return false
}

// OpenCodeUsageOnlyArchiveLooksIncomplete compares the fields retained by the
// usage-only storage policy, including stable message and delegation identity.
func OpenCodeUsageOnlyArchiveLooksIncomplete(parsed, stored []db.Message) bool {
	return openCodeUsageOnlyArchiveLooksIncomplete(parsed, stored, false)
}

func openCodeUsageOnlyArchiveLooksIncomplete(parsed, stored []db.Message, allowDroppedZeroCost bool) bool {
	if parsed == nil {
		return len(stored) > 0
	}
	if len(parsed) < len(stored) {
		return true
	}
	parsedByIdentity := make(map[openCodeMessageIdentity][]db.Message, len(parsed)*2)
	for _, message := range parsed {
		id := openCodeMessageStorageIdentity(message)
		parsedByIdentity[id] = append(parsedByIdentity[id], message)
		ordID := openCodeMessageIdentity{ordinal: message.Ordinal, role: message.Role}
		if ordID != id {
			parsedByIdentity[ordID] = append(parsedByIdentity[ordID], message)
		}
	}
	for _, storedMessage := range stored {
		identity := openCodeMessageStorageIdentity(storedMessage)
		candidates := parsedByIdentity[identity]
		if len(candidates) == 0 {
			return true
		}
		matched := false
		for _, parsedMessage := range candidates {
			if !openCodeUsageOnlyMessageLooksIncomplete(parsedMessage, storedMessage, allowDroppedZeroCost) {
				matched = true
				break
			}
		}
		if !matched {
			return true
		}
	}
	return false
}

func openCodeMessageBaseID(sourceUUID string) string {
	if base, ok := strings.CutSuffix(sourceUUID, ":attached"); ok {
		return base
	}
	if base, ok := strings.CutSuffix(sourceUUID, ":reasoning"); ok {
		return base
	}
	return sourceUUID
}

// openCodeSQLiteV2MigrationLooksIncomplete compares a pure-v2 full-content
// parse against an archived v1/v2+v1 session using stable message identities so
// dropped turns (such as an unanswered /review) cannot be masked by later
// appends, while allowing lossless v2 format normalization (relocated
// attachment labels, split synthetic reminders, and unstreamed $0 replies).
func openCodeSQLiteV2MigrationLooksIncomplete(parsed, stored []db.Message) bool {
	if parsed == nil {
		return len(stored) > 0
	}
	if len(stored) == 0 {
		return false
	}
	parsedByUUID := make(map[string][]db.Message, len(parsed))
	parsedByBase := make(map[string][]db.Message, len(parsed))
	parsedByOrdRole := make(map[openCodeMessageIdentity]db.Message, len(parsed))
	parsedSystemByTS := make(map[string][]db.Message)
	var parsedBoundaries []db.Message
	for _, m := range parsed {
		if m.SourceUUID != "" {
			parsedByUUID[m.SourceUUID] = append(parsedByUUID[m.SourceUUID], m)
			base := openCodeMessageBaseID(m.SourceUUID)
			parsedByBase[base] = append(parsedByBase[base], m)
		}
		parsedByOrdRole[openCodeMessageIdentity{ordinal: m.Ordinal, role: m.Role}] = m
		if m.IsSystem && m.Role == string(parser.RoleUser) && !m.IsCompactBoundary && m.Timestamp != "" {
			parsedSystemByTS[m.Timestamp] = append(parsedSystemByTS[m.Timestamp], m)
		}
		if m.IsCompactBoundary {
			parsedBoundaries = append(parsedBoundaries, m)
		}
	}

	groupText := func(baseID, timestamp string) string {
		var sb strings.Builder
		for _, m := range parsedByBase[baseID] {
			sb.WriteString(m.Content)
			sb.WriteByte('\n')
		}
		if timestamp != "" {
			for _, m := range parsedSystemByTS[timestamp] {
				sb.WriteString(m.Content)
				sb.WriteByte('\n')
			}
		}
		return sb.String()
	}

	for _, storedMsg := range stored {
		if storedMsg.IsCompactBoundary {
			if openCodeStoredBoundaryLost(storedMsg, parsedBoundaries, parsedByUUID) {
				return true
			}
			continue
		}
		if storedMsg.SourceUUID == "" {
			parsedMsg, ok := parsedByOrdRole[openCodeMessageIdentity{ordinal: storedMsg.Ordinal, role: storedMsg.Role}]
			if !ok || openCodeSQLiteV2MessageIncomplete(parsedMsg, storedMsg, parsedMsg.Content) {
				return true
			}
			continue
		}
		baseID := openCodeMessageBaseID(storedMsg.SourceUUID)
		if strings.HasSuffix(storedMsg.SourceUUID, ":attached") {
			combined := groupText(baseID, storedMsg.Timestamp)
			if !allNonEmptyLinesContained(storedMsg.Content, combined) {
				return true
			}
			continue
		}
		candidates := parsedByUUID[storedMsg.SourceUUID]
		if len(candidates) == 0 {
			return true
		}
		combined := groupText(baseID, storedMsg.Timestamp)
		matched := false
		for _, parsedMsg := range candidates {
			if !openCodeSQLiteV2MessageIncomplete(parsedMsg, storedMsg, combined) {
				matched = true
				break
			}
		}
		if !matched {
			return true
		}
	}
	return false
}

func openCodeStoredBoundaryLost(
	stored db.Message,
	parsedBoundaries []db.Message,
	parsedByUUID map[string][]db.Message,
) bool {
	storedHasUsage := stored.HasOutputTokens && stored.OutputTokens > 0
	if len(stored.TokenUsage) > 0 {
		u := usagefacts.ParseTokenUsage(string(stored.TokenUsage))
		if u.InputTokens > 0 || u.OutputTokens > 0 || u.ReasoningTokens > 0 ||
			u.CacheReadTokens > 0 || u.CacheCreationTokens > 0 ||
			(u.RecordedCostMicrodollars != nil && *u.RecordedCostMicrodollars > 0) {
			storedHasUsage = true
		}
	}
	storedText := strings.TrimSpace(stored.Content)
	for _, b := range parsedBoundaries {
		if storedText != "" && !strings.Contains(b.Content, storedText) {
			continue
		}
		if !storedHasUsage {
			return false
		}
		for _, row := range parsedByUUID[b.SourceUUID] {
			if !openCodeUsageLooksIncomplete(row, stored, true) {
				return false
			}
		}
	}
	return true
}

func allNonEmptyLinesContained(needle, haystack string) bool {
	for line := range strings.SplitSeq(needle, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if !strings.Contains(haystack, trimmed) {
			return false
		}
	}
	return true
}

func openCodeSQLiteV2MessageIncomplete(parsed, stored db.Message, groupContent string) bool {
	if parsed.Role != stored.Role {
		return true
	}
	if sanitizedMessageContentLength(parsed) < sanitizedMessageContentLength(stored) {
		if !allNonEmptyLinesContained(stored.Content, groupContent) {
			return true
		}
	}
	if stored.HasThinking && !parsed.HasThinking {
		return true
	}
	if stored.HasOutputTokens &&
		(!parsed.HasOutputTokens || parsed.OutputTokens < stored.OutputTokens) {
		return true
	}
	if stored.HasContextTokens &&
		(!parsed.HasContextTokens || parsed.ContextTokens < stored.ContextTokens) {
		return true
	}
	if len(parsed.ToolCalls) < len(stored.ToolCalls) {
		return true
	}
	if countToolResultEvents(parsed.ToolCalls) < countToolResultEvents(stored.ToolCalls) {
		return true
	}
	return openCodeUsageOnlyMessageLooksIncomplete(parsed, stored, true)
}

type openCodeMessageIdentity struct {
	sourceUUID string
	ordinal    int
	role       string
}

func openCodeMessageStorageIdentity(message db.Message) openCodeMessageIdentity {
	if message.SourceUUID != "" {
		return openCodeMessageIdentity{sourceUUID: message.SourceUUID}
	}
	return openCodeMessageIdentity{ordinal: message.Ordinal, role: message.Role}
}

func openCodeMessageLooksIncomplete(parsed, stored db.Message) bool {
	if parsed.Ordinal != stored.Ordinal || parsed.Role != stored.Role {
		return false
	}
	if sanitizedMessageContentLength(parsed) < sanitizedMessageContentLength(stored) {
		return true
	}
	if parsed.HasThinking != stored.HasThinking && stored.HasThinking {
		return true
	}
	if stored.HasOutputTokens &&
		(!parsed.HasOutputTokens || parsed.OutputTokens < stored.OutputTokens) {
		return true
	}
	if stored.HasContextTokens &&
		(!parsed.HasContextTokens || parsed.ContextTokens < stored.ContextTokens) {
		return true
	}
	if len(parsed.ToolCalls) < len(stored.ToolCalls) {
		return true
	}
	return countToolResultEvents(parsed.ToolCalls) <
		countToolResultEvents(stored.ToolCalls)
}

func openCodeUsageOnlyMessageLooksIncomplete(parsed, stored db.Message, allowDroppedZeroCost bool) bool {
	if openCodeUsageLooksIncomplete(parsed, stored, allowDroppedZeroCost) {
		return true
	}
	if parsed.Role != stored.Role {
		return false
	}
	parsedLinks := make(map[string]string, len(parsed.ToolCalls))
	for _, call := range parsed.ToolCalls {
		parsedLinks[call.ToolUseID] = call.SubagentSessionID
	}
	for _, call := range stored.ToolCalls {
		child, ok := parsedLinks[call.ToolUseID]
		if !ok || child != call.SubagentSessionID {
			return true
		}
	}
	return false
}

func openCodeUsageLooksIncomplete(parsed, stored db.Message, allowDroppedZeroCost bool) bool {
	if stored.Model != "" && parsed.Model == "" &&
		(stored.Role != string(parser.RoleUser) || len(stored.TokenUsage) > 0 || stored.HasOutputTokens) {
		return true
	}
	if len(stored.TokenUsage) == 0 {
		return false
	}
	if len(parsed.TokenUsage) == 0 {
		return true
	}
	parsedUsage := usagefacts.ParseTokenUsage(string(parsed.TokenUsage))
	storedUsage := usagefacts.ParseTokenUsage(string(stored.TokenUsage))
	if storedUsage.RecordedCostMicrodollars != nil {
		if parsedUsage.RecordedCostMicrodollars == nil {
			if !allowDroppedZeroCost || *storedUsage.RecordedCostMicrodollars > 0 {
				return true
			}
		} else if *parsedUsage.RecordedCostMicrodollars < *storedUsage.RecordedCostMicrodollars {
			return true
		}
	}
	return parsedUsage.InputTokens < storedUsage.InputTokens ||
		parsedUsage.OutputTokens < storedUsage.OutputTokens ||
		parsedUsage.ReasoningTokens < storedUsage.ReasoningTokens ||
		parsedUsage.CacheCreationTokens < storedUsage.CacheCreationTokens ||
		parsedUsage.CacheCreation1hTokens < storedUsage.CacheCreation1hTokens ||
		parsedUsage.CacheReadTokens < storedUsage.CacheReadTokens ||
		parsedUsage.WebSearchRequests < storedUsage.WebSearchRequests
}

func sanitizedMessageContentLength(message db.Message) int {
	sanitized := db.SanitizeUTF8(message.Content)
	if sanitized != message.Content {
		return len(sanitized)
	}
	return message.ContentLength
}

func countToolResultEvents(calls []db.ToolCall) int {
	total := 0
	for _, call := range calls {
		total += len(call.ResultEvents)
	}
	return total
}

func derefString(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func derefInt64(value *int64) int64 {
	if value == nil {
		return 0
	}
	return *value
}
