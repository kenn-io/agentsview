package ingest

import (
	"context"
	"path/filepath"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/opencode"
	"go.kenn.io/agentsview/internal/usagefacts"
)

func reconcileOpenCodeFormatArchive(
	ctx context.Context,
	agent parser.AgentType,
	candidate Candidate,
	prior *PriorSession,
	options ContentOptions,
	result HistoryResult,
) (HistoryResult, error) {
	preserve, err := shouldPreserveOpenCodeFormatArchive(
		ctx, agent, candidate, prior, options,
	)
	if err != nil {
		return HistoryResult{}, err
	}
	if preserve {
		result.Candidate.Session = prior.Session
		result.Candidate.Messages = prior.Messages
		result.Action = HistoryPreserve
		result.PriorContributed = true
		return result, ctx.Err()
	}
	return reconcileOpenCodeV2UpgradeArchive(
		ctx, agent, candidate, prior, options, result,
	)
}

// reconcileOpenCodeV2UpgradeArchive preserves archived v1 turns, tokens, and
// cost when an OpenCode-family SQLite database upgrades to v2 and v1 tables
// are no longer present, while still appending genuinely new v2 messages.
func reconcileOpenCodeV2UpgradeArchive(
	ctx context.Context,
	agent parser.AgentType,
	candidate Candidate,
	prior *PriorSession,
	options ContentOptions,
	result HistoryResult,
) (HistoryResult, error) {
	path := candidate.Parsed.Session.File.Path
	if path == "" {
		path = derefString(candidate.Session.FilePath)
	}
	storedPath := derefString(prior.Session.FilePath)
	if !IsOpenCodeFormatSQLiteVirtualPath(agent, path) ||
		!IsOpenCodeFormatSQLiteVirtualPath(agent, storedPath) {
		return result, ctx.Err()
	}
	currentHash := candidate.Parsed.Session.File.Hash
	if currentHash == "" {
		currentHash = derefString(candidate.Session.FileHash)
	}
	storedHash := derefString(prior.Session.FileHash)
	// Only trigger when the incoming sync read pure v2 tables ("opencode-v2:")
	// and the archived session came from v1 or an earlier v1-preserving merge
	// ("opencode-v2+v1:"). Pure v2 sessions have both hashes starting with
	// "opencode-v2:" so native v2 reverts still work.
	if !strings.HasPrefix(currentHash, "opencode-v2:") ||
		strings.HasPrefix(storedHash, "opencode-v2:") {
		return result, ctx.Err()
	}
	if err := prior.loadMessages(ctx); err != nil {
		return HistoryResult{}, err
	}
	if len(prior.Messages) == 0 {
		return result, ctx.Err()
	}
	filteredPrior, _ := ApplyBlockedResultCategories(
		prior.Messages, options.BlockedResultCategories,
	)
	if !openCodeV2UpgradeLostHistory(candidate.Messages, filteredPrior, options) {
		return result, ctx.Err()
	}

	merged := mergeOpenCodeV2UpgradeMessages(filteredPrior, candidate.Messages)
	candidate.Messages = merged
	if prior.Session.FirstMessage != nil {
		candidate.Session.FirstMessage = cloneStringPtr(prior.Session.FirstMessage)
	}
	if candidate.Session.SessionName == nil && prior.Session.SessionName != nil {
		candidate.Session.SessionName = cloneStringPtr(prior.Session.SessionName)
	}
	candidate.Session.StartedAt = earlierSessionTime(prior.Session.StartedAt, candidate.Session.StartedAt)
	candidate.Session.EndedAt = laterSessionTime(prior.Session.EndedAt, candidate.Session.EndedAt)
	preservedHash := "opencode-v2+v1:" + strings.TrimPrefix(currentHash, "opencode-v2:")
	candidate.Session.FileHash = new(preservedHash)
	candidate.Parsed.Session.File.Hash = preservedHash
	if err := ApplySessionMessageDerivedFieldsContext(
		ctx, &candidate.Session, merged,
		candidate.Parsed.Session.CountsAuthoritative,
	); err != nil {
		return HistoryResult{}, err
	}
	if err := ApplySessionTokenTotalsFromMessagesContext(
		ctx, &candidate.Session, merged,
	); err != nil {
		return HistoryResult{}, err
	}
	result.Candidate = candidate
	result.Action = HistoryMerge
	result.PriorContributed = true
	return result, ctx.Err()
}

func openCodeV2UpgradeLostHistory(
	parsed, stored []db.Message, options ContentOptions,
) bool {
	if len(stored) == 0 {
		return false
	}
	if len(parsed) == 0 {
		return true
	}
	usageOnly := options.ArchiveContent.UsageOnly()
	cur := parsed
	prev := stored
	if usageOnly {
		_, cur = db.ProjectSessionForStoragePolicy(db.Session{}, parsed, options.ArchiveContent)
		_, prev = db.ProjectSessionForStoragePolicy(db.Session{}, stored, options.ArchiveContent)
	}
	byUUID := make(map[string]db.Message, len(cur))
	for _, m := range cur {
		if m.SourceUUID != "" {
			byUUID[m.SourceUUID] = m
		}
	}
	for _, sm := range prev {
		if sm.SourceUUID == "" {
			if usageOnly {
				return OpenCodeUsageOnlyArchiveLooksIncomplete(cur, prev)
			}
			return OpenCodeLegacyArchiveLooksIncomplete(cur, prev)
		}
		cm, ok := byUUID[sm.SourceUUID]
		if !ok {
			return true
		}
		if openCodeUsageLooksIncomplete(cm, sm) {
			return true
		}
		if !usageOnly {
			cmCopy := cm
			cmCopy.Ordinal = sm.Ordinal
			if openCodeMessageLooksIncomplete(cmCopy, sm) {
				return true
			}
		}
	}
	return false
}

func mergeOpenCodeV2UpgradeMessages(prior, candidate []db.Message) []db.Message {
	merged := slices.Clone(prior)
	priorBaseIDs := make(map[string]struct{}, len(prior))
	priorCompactSummaries := make(map[string]struct{})
	priorAttachedContents := make(map[string]struct{})
	hasPriorCompaction := false
	var lastPriorTS string
	for _, m := range prior {
		if base := openCodeBaseSourceUUID(m.SourceUUID); base != "" {
			priorBaseIDs[base] = struct{}{}
		}
		if m.IsCompactBoundary {
			hasPriorCompaction = true
			if s := strings.TrimSpace(m.Content); s != "" {
				priorCompactSummaries[s] = struct{}{}
			}
		}
		if strings.HasSuffix(m.SourceUUID, ":attached") {
			if s := strings.TrimSpace(m.Content); s != "" {
				priorAttachedContents[s] = struct{}{}
			}
		}
		if m.Timestamp > lastPriorTS {
			lastPriorTS = m.Timestamp
		}
	}
	for _, cm := range candidate {
		if base := openCodeBaseSourceUUID(cm.SourceUUID); base != "" {
			if _, exists := priorBaseIDs[base]; exists {
				continue
			}
		}
		// OpenCode's v1 migration turns a v1 compaction pair (user trigger +
		// assistant summary with tokens/cost) into a single v2 compaction row
		// carrying the user trigger's ID and no model/usage. Skip that lossy
		// duplicate when prior already holds the v1 compaction summary.
		if cm.IsCompactBoundary && cm.Model == "" && len(cm.TokenUsage) == 0 && hasPriorCompaction {
			summary := strings.TrimSpace(cm.Content)
			if _, dup := priorCompactSummaries[summary]; dup {
				continue
			}
			if summary == "" && (lastPriorTS == "" || cm.Timestamp <= lastPriorTS) {
				continue
			}
		}
		// Skip migrated synthetic split rows whose text is already retained in
		// prior's :attached message for a v1 user turn.
		if cm.IsSystem && !cm.IsCompactBoundary && len(cm.TokenUsage) == 0 {
			if _, dup := priorAttachedContents[strings.TrimSpace(cm.Content)]; dup &&
				(lastPriorTS == "" || cm.Timestamp <= lastPriorTS) {
				continue
			}
		}
		merged = append(merged, cm)
	}
	for i := range merged {
		merged[i].ID = 0
		merged[i].Ordinal = i
		for j := range merged[i].ToolCalls {
			merged[i].ToolCalls[j].MessageID = 0
		}
	}
	return merged
}

func openCodeBaseSourceUUID(sourceUUID string) string {
	if base, ok := strings.CutSuffix(sourceUUID, ":attached"); ok {
		return base
	}
	if base, ok := strings.CutSuffix(sourceUUID, ":reasoning"); ok {
		return base
	}
	return sourceUUID
}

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
	if IsOpenCodeFormatSQLiteVirtualPath(agent, path) && !storedIsStorageArchive {
		return false, nil
	}
	if storedHasStorageFingerprint &&
		parser.HasOpenCodeStorageFingerprint(currentHash) &&
		!opencode.OpenCodeStorageFingerprintMissing(storedHash, currentHash) {
		return false, nil
	}
	if err := prior.loadMessages(ctx); err != nil {
		return false, err
	}
	if len(prior.Messages) == 0 {
		return false, nil
	}
	if storedIsStorageArchive &&
		IsOpenCodeFormatSQLiteVirtualPath(agent, path) &&
		currentMtime != 0 && storedMtime != 0 && currentMtime <= storedMtime {
		return true, nil
	}
	if options.ArchiveContent.UsageOnly() {
		_, currentMessages := db.ProjectSessionForStoragePolicy(
			db.Session{}, candidate.Messages, options.ArchiveContent,
		)
		_, storedMessages := db.ProjectSessionForStoragePolicy(
			db.Session{}, prior.Messages, options.ArchiveContent,
		)
		return OpenCodeUsageOnlyArchiveLooksIncomplete(
			currentMessages, storedMessages,
		), nil
	}
	return OpenCodeLegacyArchiveLooksIncomplete(
		candidate.Messages, prior.Messages,
	), nil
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
	if parsed == nil {
		return len(stored) > 0
	}
	if len(parsed) < len(stored) {
		return true
	}
	parsedByIdentity := make(map[openCodeMessageIdentity]db.Message, len(parsed)*2)
	for _, message := range parsed {
		parsedByIdentity[openCodeMessageStorageIdentity(message)] = message
		parsedByIdentity[openCodeMessageIdentity{
			ordinal: message.Ordinal, role: message.Role,
		}] = message
	}
	for _, storedMessage := range stored {
		identity := openCodeMessageStorageIdentity(storedMessage)
		parsedMessage, ok := parsedByIdentity[identity]
		if !ok || openCodeUsageOnlyMessageLooksIncomplete(
			parsedMessage, storedMessage,
		) {
			return true
		}
	}
	return false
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

func openCodeUsageOnlyMessageLooksIncomplete(parsed, stored db.Message) bool {
	if parsed.Role != stored.Role {
		return false
	}
	if openCodeUsageLooksIncomplete(parsed, stored) {
		return true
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

func openCodeUsageLooksIncomplete(parsed, stored db.Message) bool {
	if stored.Model != "" && parsed.Model == "" {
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
	if parsedUsage.InputTokens < storedUsage.InputTokens ||
		parsedUsage.OutputTokens < storedUsage.OutputTokens ||
		parsedUsage.ReasoningTokens < storedUsage.ReasoningTokens ||
		parsedUsage.CacheCreationTokens < storedUsage.CacheCreationTokens ||
		parsedUsage.CacheCreation1hTokens < storedUsage.CacheCreation1hTokens ||
		parsedUsage.CacheReadTokens < storedUsage.CacheReadTokens ||
		parsedUsage.WebSearchRequests < storedUsage.WebSearchRequests {
		return true
	}
	if storedUsage.RecordedCostMicrodollars != nil &&
		(parsedUsage.RecordedCostMicrodollars == nil ||
			*parsedUsage.RecordedCostMicrodollars < *storedUsage.RecordedCostMicrodollars) {
		return true
	}
	return false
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
