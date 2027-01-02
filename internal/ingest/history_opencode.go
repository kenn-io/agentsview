package ingest

import (
	"cmp"
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/config"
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
	path := candidate.Parsed.Session.File.Path
	if path == "" {
		path = derefString(candidate.Session.FilePath)
	}
	if IsClaudeFormatTranscript(agent, path) {
		return result, ctx.Err()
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
		return result, ctx.Err()
	}
	storedIsSQLiteVirtual := IsOpenCodeFormatSQLiteVirtualPath(agent, storedPath)
	storedIsStorageArchive := IsOpenCodeFormatStoragePath(agent, storedPath) ||
		(storedPath == "" && storedHasStorageFingerprint)
	if storedIsSQLiteVirtual {
		storedIsStorageArchive = false
	}
	currentSV := candidate.Parsed.Session.SourceVersion
	if currentSV == "" {
		currentSV = candidate.Session.SourceVersion
	}
	sqliteLegacyToV2 := IsOpenCodeFormatSQLiteVirtualPath(agent, path) && !storedIsStorageArchive
	mixedRescue := false
	if sqliteLegacyToV2 {
		// Protect archived v1/v1+api/v2+v1 transcripts across lossy OpenCode v2
		// migrations:
		//   1. Dropping or corrupting legacy v1 message/part tables (any legacy
		//      provenance -> V2).
		//   2. OpenCode's loose_psylocke migration moving a 1.18.25 mixed CLI/API
		//      session into session_v2 (V1Mixed or pre-295 opencode-v2: -> V2V1),
		//      or deleting /api/session rows from session_message before copying
		//      the session row into session_v2 (V1Mixed or pre-295 opencode-v2: -> V1).
		// Pre-295 archives left SourceVersion empty: protect legacy pre-digest
		// archives and opencode-child:v1 digests with legacy part rows (parts > 0)
		// on -> V2, and only pre-295 opencode-v2: hashes on -> V2V1/V1 so pure
		// pre-295 CLI archives still accept committed reverts on session_v2.
		priorBase := openCodeSourceVersionBase(prior.Session.SourceVersion)
		switch currentSV {
		case opencode.SourceVersionV2:
			switch priorBase {
			case opencode.SourceVersionV1, opencode.SourceVersionV1Mixed, opencode.SourceVersionV2V1:
				// Explicit legacy provenance.
			case opencode.SourceVersionV2:
				return result, ctx.Err()
			default:
				hasLegacyParts, isChildDigest := opencode.OpenCodeChildDigestHasLegacyParts(storedHash)
				if isChildDigest && !hasLegacyParts {
					return result, ctx.Err()
				}
			}
		case opencode.SourceVersionV2V1, opencode.SourceVersionV1:
			_, _, _, _, isRescuedMixed := parseOpenCodeMixedSourceVersion(prior.Session.SourceVersion)
			switch {
			case prior.Session.SourceVersion == opencode.SourceVersionV1Mixed || isRescuedMixed:
				mixedRescue = true
			case prior.Session.SourceVersion == "":
				hasLegacyParts, isChildDigest := opencode.OpenCodeChildDigestHasLegacyParts(storedHash)
				if isChildDigest && !hasLegacyParts {
					return result, ctx.Err()
				}
				mixedRescue = true
			default:
				return result, ctx.Err()
			}
		default:
			return result, ctx.Err()
		}
	}
	if storedHasStorageFingerprint &&
		parser.HasOpenCodeStorageFingerprint(currentHash) &&
		!opencode.OpenCodeStorageFingerprintMissing(storedHash, currentHash) {
		return result, ctx.Err()
	}
	if err := prior.loadMessages(ctx); err != nil {
		return HistoryResult{}, err
	}
	hasUsageOnlyCounts := sqliteLegacyToV2 && options.ArchiveContent.UsageOnly() &&
		(prior.Session.MessageCount > 0 || prior.Session.UserMessageCount > 0)
	if len(prior.Messages) == 0 && !hasUsageOnlyCounts {
		return result, ctx.Err()
	}
	preservePrior := func() (HistoryResult, error) {
		result.Candidate.Session = prior.Session
		result.Candidate.Messages = prior.Messages
		result.Action = HistoryPreserve
		result.PriorContributed = true
		return result, ctx.Err()
	}
	if storedIsStorageArchive &&
		IsOpenCodeFormatSQLiteVirtualPath(agent, path) &&
		currentMtime != 0 && storedMtime != 0 && currentMtime <= storedMtime {
		return preservePrior()
	}
	if !sqliteLegacyToV2 {
		var incomplete bool
		if options.ArchiveContent.UsageOnly() {
			incomplete = openCodeProjectedUsageLooksIncomplete(
				candidate.Messages, prior.Messages, options.ArchiveContent, false,
			)
		} else {
			incomplete = OpenCodeLegacyArchiveLooksIncomplete(candidate.Messages, prior.Messages)
		}
		if incomplete {
			return preservePrior()
		}
		return result, ctx.Err()
	}
	if mixedRescue {
		return reconcileOpenCodeMixedMigration(ctx, candidate, prior, options, result, currentSV)
	}
	if options.ArchiveContent.UsageOnly() {
		_, projCandidate := db.ProjectSessionForStoragePolicy(
			db.Session{}, candidate.Messages, options.ArchiveContent,
		)
		_, projPrior := db.ProjectSessionForStoragePolicy(
			db.Session{}, prior.Messages, options.ArchiveContent,
		)
		prefixTotal, prefixUsers := countOpenCodeMessagesAtOrBefore(candidate.Messages, prior.Session.EndedAt)
		incomplete := candidate.Session.MessageCount < prior.Session.MessageCount ||
			candidate.Session.UserMessageCount < prior.Session.UserMessageCount ||
			prefixTotal < prior.Session.MessageCount ||
			prefixUsers < prior.Session.UserMessageCount ||
			openCodeUsageOnlyArchiveLooksIncomplete(projCandidate, projPrior, true)
		if !incomplete {
			result.Candidate.Session.SourceVersion = stickyOpenCodeProtectedSourceVersion(prior.Session.SourceVersion, currentSV)
			return result, ctx.Err()
		}
		newTotal, newUsers, hasNew := countNewOpenCodeUsageOnlyMessages(
			candidate.Messages, projCandidate, projPrior, prior.Session.EndedAt,
		)
		if !hasNew && !hasOpenCodeUsageOnlyEnrichment(projCandidate, projPrior) {
			return preservePrior()
		}
		merged := mergeOpenCodeSQLiteV2UsageMessages(projCandidate, projPrior)
		for i := range merged {
			merged[i].Ordinal = i
		}
		candidate.Messages = merged
		candidate.Session.MessageCount = prior.Session.MessageCount + newTotal
		candidate.Session.UserMessageCount = prior.Session.UserMessageCount + newUsers
		candidate.Parsed.Session.CountsAuthoritative = true
		candidate.Session.StartedAt = earlierSessionTime(prior.Session.StartedAt, candidate.Session.StartedAt)
		candidate.Session.EndedAt = laterSessionTime(prior.Session.EndedAt, candidate.Session.EndedAt)
		candidate.Session.SourceVersion = stickyOpenCodeProtectedSourceVersion(prior.Session.SourceVersion, currentSV)
		if err := ApplySessionMessageDerivedFieldsContext(ctx, &candidate.Session, merged, true); err != nil {
			return HistoryResult{}, err
		}
		if err := ApplySessionTokenTotalsFromMessagesContext(ctx, &candidate.Session, merged); err != nil {
			return HistoryResult{}, err
		}
		result.Candidate = candidate
		result.Action = HistoryMerge
		result.PriorContributed = true
		return result, ctx.Err()
	}
	if !openCodeSQLiteV2MigrationLooksIncomplete(candidate.Messages, prior.Messages) {
		result.Candidate.Session.SourceVersion = stickyOpenCodeProtectedSourceVersion(prior.Session.SourceVersion, currentSV)
		return result, ctx.Err()
	}
	merged, hasNew := mergeOpenCodeSQLiteV2FullMessages(candidate.Messages, prior.Messages)
	if !hasNew {
		return preservePrior()
	}
	merged, _ = ApplyBlockedResultCategories(merged, options.BlockedResultCategories)
	for i := range merged {
		merged[i].Ordinal = i
	}
	candidate.Messages = merged
	candidate.Session.StartedAt = earlierSessionTime(prior.Session.StartedAt, candidate.Session.StartedAt)
	candidate.Session.EndedAt = laterSessionTime(prior.Session.EndedAt, candidate.Session.EndedAt)
	candidate.Session.FirstMessage = qwenPawFirstMessage(
		merged, cmp.Or(prior.Session.FirstMessage, candidate.Session.FirstMessage),
	)
	if candidate.Session.SessionName == nil && prior.Session.SessionName != nil {
		candidate.Session.SessionName = cloneStringPtr(prior.Session.SessionName)
	}
	candidate.Session.SourceVersion = stickyOpenCodeProtectedSourceVersion(prior.Session.SourceVersion, currentSV)
	if err := ApplySessionMessageDerivedFieldsContext(ctx, &candidate.Session, merged, false); err != nil {
		return HistoryResult{}, err
	}
	if err := ApplySessionTokenTotalsFromMessagesContext(ctx, &candidate.Session, merged); err != nil {
		return HistoryResult{}, err
	}
	result.Candidate = candidate
	result.Action = HistoryMerge
	result.PriorContributed = true
	return result, ctx.Err()
}

const openCodeMixedMarker = ":mixed:"

func parseOpenCodeMixedSourceVersion(sv string) (base string, cutoffMs int64, rescuedTotal, rescuedUsers int, ok bool) {
	prefix, rest, found := strings.Cut(sv, openCodeMixedMarker)
	if !found {
		return "", 0, 0, 0, false
	}
	parts := strings.Split(rest, ":")
	if len(parts) != 3 {
		return "", 0, 0, 0, false
	}
	ms, err1 := strconv.ParseInt(parts[0], 10, 64)
	tot, err2 := strconv.Atoi(parts[1])
	usr, err3 := strconv.Atoi(parts[2])
	if err1 != nil || err2 != nil || err3 != nil || tot < 0 || usr < 0 {
		return "", 0, 0, 0, false
	}
	return prefix, ms, tot, usr, true
}

func openCodeSourceVersionBase(sv string) string {
	if base, _, ok := strings.Cut(sv, openCodeMixedMarker); ok {
		return base
	}
	return sv
}

func formatOpenCodeMixedSourceVersion(currentSV string, cutoffMs int64, rescuedTotal, rescuedUsers int) string {
	base := opencode.SourceVersionV1Mixed
	if currentSV == opencode.SourceVersionV2V1 {
		base = opencode.SourceVersionV2V1
	}
	return fmt.Sprintf("%s%s%d:%d:%d", base, openCodeMixedMarker, cutoffMs, rescuedTotal, rescuedUsers)
}

func openCodeParseTimestampMillis(ts string) (int64, bool) {
	if ts == "" {
		return 0, false
	}
	parsed, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return 0, false
	}
	return parsed.UnixMilli(), true
}

func openCodeIsUserPrompt(m db.Message) bool {
	return m.Role == string(parser.RoleUser) && !m.IsSystem && m.SourceSubtype != parser.SourceSubtypeToolResult
}

func countOpenCodeMessagesAtOrBefore(messages []db.Message, cutoff *string) (total, users int) {
	for _, m := range messages {
		if cutoff != nil && m.Timestamp != "" && sessionTimeAfter(&m.Timestamp, cutoff) {
			continue
		}
		total++
		if openCodeIsUserPrompt(m) {
			users++
		}
	}
	return total, users
}

// reconcileOpenCodeMixedMigration rescues pre-migration /api/session turns
// deleted by OpenCode's loose_psylocke migration while keeping post-migration
// v2 turns authoritative so streaming completions, separately synced prompts,
// and committed reverts behave normally.
func reconcileOpenCodeMixedMigration(
	ctx context.Context,
	candidate Candidate,
	prior *PriorSession,
	options ContentOptions,
	result HistoryResult,
	currentSV string,
) (HistoryResult, error) {
	_, storedCutoffMs, storedRescuedTotal, storedRescuedUsers, hasStoredMixed :=
		parseOpenCodeMixedSourceVersion(prior.Session.SourceVersion)

	cutoffMs := storedCutoffMs
	hasCutoff := hasStoredMixed
	if !hasCutoff {
		if !options.ArchiveContent.UsageOnly() {
			for _, pm := range prior.Messages {
				if ms, ok := openCodeParseTimestampMillis(pm.Timestamp); ok && (!hasCutoff || ms > cutoffMs) {
					cutoffMs = ms
					hasCutoff = true
				}
			}
		}
		if !hasCutoff && prior.Session.EndedAt != nil {
			if ms, ok := openCodeParseTimestampMillis(*prior.Session.EndedAt); ok {
				cutoffMs = ms
				hasCutoff = true
			}
		}
		if !hasCutoff {
			for _, pm := range slices.Backward(prior.Messages) {
				if ms, ok := openCodeParseTimestampMillis(pm.Timestamp); ok {
					cutoffMs = ms
					hasCutoff = true
					break
				}
			}
		}
	}

	effectiveCutoffMs := cutoffMs
	revertedIntoCutoff := false
	if !candidate.Parsed.Session.OpenCodeRevertAt.IsZero() {
		revertCap := candidate.Parsed.Session.OpenCodeRevertAt.UnixMilli() - 1
		if !hasCutoff || revertCap < effectiveCutoffMs {
			effectiveCutoffMs = revertCap
			hasCutoff = true
			revertedIntoCutoff = true
		}
	}

	isPreCutoff := func(ts string) bool {
		if !hasCutoff {
			return true
		}
		if ts == "" {
			return !revertedIntoCutoff
		}
		ms, ok := openCodeParseTimestampMillis(ts)
		return ok && ms <= effectiveCutoffMs
	}

	if options.ArchiveContent.UsageOnly() {
		_, projCandidate := db.ProjectSessionForStoragePolicy(
			db.Session{}, candidate.Messages, options.ArchiveContent,
		)
		_, projPrior := db.ProjectSessionForStoragePolicy(
			db.Session{}, prior.Messages, options.ArchiveContent,
		)
		candByID := make(map[openCodeMessageIdentity][]db.Message, len(projCandidate)*2)
		for _, cm := range projCandidate {
			id := openCodeMessageStorageIdentity(cm)
			candByID[id] = append(candByID[id], cm)
			ordID := openCodeMessageIdentity{ordinal: cm.Ordinal, role: cm.Role}
			if ordID != id {
				candByID[ordID] = append(candByID[ordID], cm)
			}
		}
		suppressedCandUUID := make(map[string]struct{})
		suppressedCandOrdRole := make(map[openCodeMessageIdentity]struct{})
		var rescuedPrior []db.Message
		for _, pm := range projPrior {
			if !isPreCutoff(pm.Timestamp) {
				continue
			}
			id := openCodeMessageStorageIdentity(pm)
			covered := false
			for _, cm := range candByID[id] {
				if !openCodeUsageOnlyMessageLooksIncomplete(cm, pm, true) {
					covered = true
					break
				}
			}
			if !covered {
				rescuedPrior = append(rescuedPrior, pm)
				if pm.SourceUUID != "" {
					suppressedCandUUID[pm.SourceUUID] = struct{}{}
				} else {
					suppressedCandOrdRole[openCodeMessageIdentity{ordinal: pm.Ordinal, role: pm.Role}] = struct{}{}
				}
			}
		}

		var rescuedTotal, rescuedUsers int
		if hasStoredMixed {
			if revertedIntoCutoff {
				if len(rescuedPrior) == 0 {
					rescuedTotal = 0
					rescuedUsers = 0
				} else {
					rescuedTotal = max(storedRescuedTotal-candidate.Parsed.Session.OpenCodeRevertedMessages, len(rescuedPrior))
					rescuedUsers = max(storedRescuedUsers-candidate.Parsed.Session.OpenCodeRevertedUsers, 0)
				}
			} else {
				rescuedTotal = storedRescuedTotal
				rescuedUsers = storedRescuedUsers
			}
		} else {
			prefixTotal, prefixUsers := 0, 0
			for _, cm := range candidate.Messages {
				if !isPreCutoff(cm.Timestamp) {
					continue
				}
				prefixTotal++
				if openCodeIsUserPrompt(cm) {
					prefixUsers++
				}
			}
			rescuedTotal = max(prior.Session.MessageCount-prefixTotal-candidate.Parsed.Session.OpenCodeRevertedMessages, 0)
			rescuedUsers = max(prior.Session.UserMessageCount-prefixUsers-candidate.Parsed.Session.OpenCodeRevertedUsers, 0)
			if rescuedTotal < len(rescuedPrior) {
				rescuedTotal = len(rescuedPrior)
			}
			if revertedIntoCutoff && len(rescuedPrior) == 0 {
				rescuedTotal = 0
				rescuedUsers = 0
			}
		}

		if len(rescuedPrior) == 0 && rescuedTotal == 0 && rescuedUsers == 0 {
			result.Candidate.Session.SourceVersion = currentSV
			return result, ctx.Err()
		}

		keptCandidate := make([]db.Message, 0, len(projCandidate))
		for _, cm := range projCandidate {
			if cm.SourceUUID != "" {
				if _, drop := suppressedCandUUID[cm.SourceUUID]; drop {
					continue
				}
			} else if _, drop := suppressedCandOrdRole[openCodeMessageIdentity{ordinal: cm.Ordinal, role: cm.Role}]; drop {
				continue
			}
			keptCandidate = append(keptCandidate, cm)
		}
		merged := interleaveOpenCodeMessagesByTime(rescuedPrior, keptCandidate)
		for i := range merged {
			merged[i].Ordinal = i
		}
		candidate.Messages = merged
		candidate.Session.MessageCount = candidate.Session.MessageCount + rescuedTotal
		candidate.Session.UserMessageCount = candidate.Session.UserMessageCount + rescuedUsers
		candidate.Parsed.Session.CountsAuthoritative = true
		candidate.Session.StartedAt = earlierSessionTime(prior.Session.StartedAt, candidate.Session.StartedAt)
		if hasCutoff && effectiveCutoffMs > 0 {
			rescuedEnd := time.UnixMilli(effectiveCutoffMs).UTC().Format(time.RFC3339Nano)
			candidate.Session.EndedAt = laterSessionTime(candidate.Session.EndedAt, &rescuedEnd)
		}
		candidate.Session.SourceVersion = formatOpenCodeMixedSourceVersion(
			currentSV, effectiveCutoffMs, rescuedTotal, rescuedUsers,
		)
		if err := ApplySessionMessageDerivedFieldsContext(ctx, &candidate.Session, merged, true); err != nil {
			return HistoryResult{}, err
		}
		if err := ApplySessionTokenTotalsFromMessagesContext(ctx, &candidate.Session, merged); err != nil {
			return HistoryResult{}, err
		}
		result.Candidate = candidate
		result.Action = HistoryMerge
		result.PriorContributed = true
		return result, ctx.Err()
	}

	preCutoffPrior := make([]db.Message, 0, len(prior.Messages))
	for _, sm := range prior.Messages {
		if isPreCutoff(sm.Timestamp) {
			preCutoffPrior = append(preCutoffPrior, sm)
		}
	}
	if len(preCutoffPrior) == 0 {
		result.Candidate.Session.SourceVersion = currentSV
		return result, ctx.Err()
	}
	merged, rescuedTotal, rescuedUsers, rescuedEnd := mergeOpenCodeMixedFullMessages(candidate.Messages, preCutoffPrior)
	if rescuedTotal == 0 {
		result.Candidate.Session.SourceVersion = currentSV
		return result, ctx.Err()
	}
	merged, _ = ApplyBlockedResultCategories(merged, options.BlockedResultCategories)
	for i := range merged {
		merged[i].Ordinal = i
	}
	candidate.Messages = merged
	candidate.Session.StartedAt = earlierSessionTime(prior.Session.StartedAt, candidate.Session.StartedAt)
	if rescuedEnd != "" {
		candidate.Session.EndedAt = laterSessionTime(candidate.Session.EndedAt, &rescuedEnd)
	}
	candidate.Session.FirstMessage = qwenPawFirstMessage(
		merged, cmp.Or(prior.Session.FirstMessage, candidate.Session.FirstMessage),
	)
	if candidate.Session.SessionName == nil && prior.Session.SessionName != nil {
		candidate.Session.SessionName = cloneStringPtr(prior.Session.SessionName)
	}
	candidate.Session.SourceVersion = formatOpenCodeMixedSourceVersion(
		currentSV, effectiveCutoffMs, rescuedTotal, rescuedUsers,
	)
	if err := ApplySessionMessageDerivedFieldsContext(ctx, &candidate.Session, merged, false); err != nil {
		return HistoryResult{}, err
	}
	if err := ApplySessionTokenTotalsFromMessagesContext(ctx, &candidate.Session, merged); err != nil {
		return HistoryResult{}, err
	}
	result.Candidate = candidate
	result.Action = HistoryMerge
	result.PriorContributed = true
	return result, ctx.Err()
}

func mergeOpenCodeMixedFullMessages(parsed, preCutoffPrior []db.Message) (merged []db.Message, rescuedTotal, rescuedUsers int, rescuedEnd string) {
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

	suppressedCandUUID := make(map[string]struct{})
	suppressedCandOrdRole := make(map[openCodeMessageIdentity]struct{})
	suppressedBoundaryText := make(map[string]struct{})
	keptPriorSystemByTS := make(map[string][]string)
	var keptPrior []db.Message
	for _, sm := range preCutoffPrior {
		keep := false
		if sm.IsCompactBoundary {
			if openCodeStoredBoundaryLost(sm, parsedBoundaries, parsedByUUID) {
				keep = true
				if sm.SourceUUID != "" {
					suppressedCandUUID[sm.SourceUUID] = struct{}{}
				}
				if txt := strings.TrimSpace(sm.Content); txt != "" {
					suppressedBoundaryText[txt] = struct{}{}
					for _, pb := range parsedBoundaries {
						if strings.Contains(pb.Content, txt) && pb.SourceUUID != "" {
							suppressedCandUUID[pb.SourceUUID] = struct{}{}
						}
					}
				}
			}
		} else if sm.SourceUUID == "" {
			parsedMsg, ok := parsedByOrdRole[openCodeMessageIdentity{ordinal: sm.Ordinal, role: sm.Role}]
			if !ok || openCodeSQLiteV2MessageIncomplete(parsedMsg, sm, parsedMsg.Content) {
				keep = true
				suppressedCandOrdRole[openCodeMessageIdentity{ordinal: sm.Ordinal, role: sm.Role}] = struct{}{}
			}
		} else if strings.HasSuffix(sm.SourceUUID, ":attached") {
			baseID := openCodeMessageBaseID(sm.SourceUUID)
			combined := groupText(baseID, sm.Timestamp)
			if !allNonEmptyLinesContained(sm.Content, combined) {
				keep = true
				suppressedCandUUID[sm.SourceUUID] = struct{}{}
			}
		} else {
			baseID := openCodeMessageBaseID(sm.SourceUUID)
			candidates := parsedByUUID[sm.SourceUUID]
			combined := groupText(baseID, sm.Timestamp)
			matched := false
			for _, parsedMsg := range candidates {
				if !openCodeSQLiteV2MessageIncomplete(parsedMsg, sm, combined) {
					matched = true
					break
				}
			}
			if !matched {
				keep = true
				suppressedCandUUID[sm.SourceUUID] = struct{}{}
			}
		}
		if keep {
			keptPrior = append(keptPrior, sm)
			if openCodeIsUserPrompt(sm) {
				rescuedUsers++
			}
			if sm.Timestamp != "" && (rescuedEnd == "" || sessionTimeAfter(&sm.Timestamp, &rescuedEnd)) {
				rescuedEnd = sm.Timestamp
			}
			if (sm.IsSystem || strings.HasSuffix(sm.SourceUUID, ":attached")) && sm.Timestamp != "" {
				if txt := strings.TrimSpace(sm.Content); txt != "" {
					keptPriorSystemByTS[sm.Timestamp] = append(keptPriorSystemByTS[sm.Timestamp], txt)
				}
			}
		}
	}
	if len(keptPrior) == 0 {
		return nil, 0, 0, ""
	}
	keptCandidate := make([]db.Message, 0, len(parsed))
	for _, cm := range parsed {
		if cm.SourceUUID != "" {
			if _, drop := suppressedCandUUID[cm.SourceUUID]; drop {
				continue
			}
		} else if _, drop := suppressedCandOrdRole[openCodeMessageIdentity{ordinal: cm.Ordinal, role: cm.Role}]; drop {
			continue
		}
		if cm.IsCompactBoundary {
			if _, drop := suppressedBoundaryText[strings.TrimSpace(cm.Content)]; drop {
				continue
			}
		}
		if cm.Role == string(parser.RoleUser) &&
			cm.IsSystem &&
			!cm.IsCompactBoundary &&
			len(cm.ToolCalls) == 0 &&
			len(cm.TokenUsage) == 0 &&
			cm.Timestamp != "" {
			dup := false
			for _, priorTxt := range keptPriorSystemByTS[cm.Timestamp] {
				if allNonEmptyLinesContained(cm.Content, priorTxt) {
					dup = true
					break
				}
			}
			if dup {
				continue
			}
		}
		keptCandidate = append(keptCandidate, cm)
	}
	return interleaveOpenCodeMessagesByTime(keptPrior, keptCandidate), len(keptPrior), rescuedUsers, rescuedEnd
}

// stickyOpenCodeProtectedSourceVersion keeps a protected legacy provenance on a
// merged session so subsequent appends continue retaining rescued prior rows
// that no longer exist in OpenCode's SQLite tables.
func stickyOpenCodeProtectedSourceVersion(priorSV, currentSV string) string {
	if priorSV != "" {
		return priorSV
	}
	if currentSV == opencode.SourceVersionV2V1 || currentSV == opencode.SourceVersionV1 {
		return opencode.SourceVersionV1Mixed
	}
	return opencode.SourceVersionV1
}

func openCodeTimestampNotAfter(a, b string) bool {
	if a == "" {
		return true
	}
	if b == "" {
		return false
	}
	aTime, aErr := time.Parse(time.RFC3339Nano, a)
	bTime, bErr := time.Parse(time.RFC3339Nano, b)
	if aErr != nil || bErr != nil {
		return a <= b
	}
	return !aTime.After(bTime)
}

func interleaveOpenCodeMessagesByTime(keptPrior, keptCandidate []db.Message) []db.Message {
	merged := make([]db.Message, 0, len(keptPrior)+len(keptCandidate))
	for _, cm := range keptCandidate {
		for len(keptPrior) > 0 && openCodeTimestampNotAfter(keptPrior[0].Timestamp, cm.Timestamp) {
			merged = append(merged, keptPrior[0])
			keptPrior = keptPrior[1:]
		}
		merged = append(merged, cm)
	}
	merged = append(merged, keptPrior...)
	return merged
}

func countNewOpenCodeUsageOnlyMessages(
	fullCandidate, projCandidate, projPrior []db.Message,
	priorEndedAt *string,
) (newTotal, newUsers int, hasNew bool) {
	priorEnd := priorEndedAt
	if priorEnd == nil {
		for _, pm := range slices.Backward(projPrior) {
			if pm.Timestamp != "" {
				ts := pm.Timestamp
				priorEnd = &ts
				break
			}
		}
	}
	priorUUIDs := make(map[string]struct{}, len(projPrior))
	maxPriorOrd := -1
	for _, pm := range projPrior {
		if pm.SourceUUID != "" {
			priorUUIDs[pm.SourceUUID] = struct{}{}
		}
		if pm.Ordinal > maxPriorOrd {
			maxPriorOrd = pm.Ordinal
		}
	}
	unmatchedProjUUIDs := make(map[string]struct{})
	unmatchedProjOrds := make(map[int]struct{})
	for _, cm := range projCandidate {
		if cm.SourceUUID != "" {
			if _, ok := priorUUIDs[cm.SourceUUID]; !ok {
				unmatchedProjUUIDs[cm.SourceUUID] = struct{}{}
			}
		} else if cm.Ordinal > maxPriorOrd {
			unmatchedProjOrds[cm.Ordinal] = struct{}{}
		}
	}
	lastMatchedIdx := -1
	for i, m := range fullCandidate {
		if m.SourceUUID != "" {
			if _, ok := priorUUIDs[m.SourceUUID]; ok {
				lastMatchedIdx = i
			}
		}
	}
	for i := lastMatchedIdx + 1; i < len(fullCandidate); i++ {
		m := fullCandidate[i]
		var isUnmatchedProj bool
		if m.SourceUUID != "" {
			_, isUnmatchedProj = unmatchedProjUUIDs[m.SourceUUID]
		} else {
			_, isUnmatchedProj = unmatchedProjOrds[m.Ordinal]
		}
		afterPriorEnd := priorEnd == nil || (m.Timestamp != "" && sessionTimeAfter(&m.Timestamp, priorEnd))
		if !isUnmatchedProj && !afterPriorEnd {
			continue
		}
		hasNew = true
		if isUnmatchedProj && !afterPriorEnd && priorEnd != nil && m.Timestamp != "" &&
			!sessionTimeAfter(priorEnd, &m.Timestamp) &&
			i > 0 && fullCandidate[i-1].Timestamp != "" && sessionTimeAfter(priorEnd, &fullCandidate[i-1].Timestamp) {
			// A draft without model/tokens was already counted when EndedAt reached
			// its timestamp; merge its newly populated usage row without recounting.
			continue
		}
		newTotal++
		if openCodeIsUserPrompt(m) {
			newUsers++
		}
	}
	return newTotal, newUsers, hasNew
}

func hasOpenCodeUsageOnlyEnrichment(projCandidate, projPrior []db.Message) bool {
	priorByID := make(map[openCodeMessageIdentity][]db.Message, len(projPrior)*2)
	for _, pm := range projPrior {
		id := openCodeMessageStorageIdentity(pm)
		priorByID[id] = append(priorByID[id], pm)
		ordID := openCodeMessageIdentity{ordinal: pm.Ordinal, role: pm.Role}
		if ordID != id {
			priorByID[ordID] = append(priorByID[ordID], pm)
		}
	}
	for _, cm := range projCandidate {
		id := openCodeMessageStorageIdentity(cm)
		for _, pm := range priorByID[id] {
			if !openCodeUsageOnlyMessageLooksIncomplete(cm, pm, true) &&
				openCodeUsageOnlyMessageLooksIncomplete(pm, cm, true) {
				return true
			}
		}
	}
	return false
}

func mergeOpenCodeSQLiteV2UsageMessages(projCandidate, projPrior []db.Message) []db.Message {
	candByID := make(map[openCodeMessageIdentity][]db.Message, len(projCandidate)*2)
	for _, cm := range projCandidate {
		id := openCodeMessageStorageIdentity(cm)
		candByID[id] = append(candByID[id], cm)
		ordID := openCodeMessageIdentity{ordinal: cm.Ordinal, role: cm.Role}
		if ordID != id {
			candByID[ordID] = append(candByID[ordID], cm)
		}
	}
	suppressedCandUUID := make(map[string]struct{})
	suppressedCandOrdRole := make(map[openCodeMessageIdentity]struct{})
	var keptPrior []db.Message
	for _, pm := range projPrior {
		id := openCodeMessageStorageIdentity(pm)
		covered := false
		for _, cm := range candByID[id] {
			if !openCodeUsageOnlyMessageLooksIncomplete(cm, pm, true) {
				covered = true
				break
			}
		}
		if !covered {
			keptPrior = append(keptPrior, pm)
			if pm.SourceUUID != "" {
				suppressedCandUUID[pm.SourceUUID] = struct{}{}
			} else {
				suppressedCandOrdRole[openCodeMessageIdentity{ordinal: pm.Ordinal, role: pm.Role}] = struct{}{}
			}
		}
	}
	keptCandidate := make([]db.Message, 0, len(projCandidate))
	for _, cm := range projCandidate {
		if cm.SourceUUID != "" {
			if _, drop := suppressedCandUUID[cm.SourceUUID]; drop {
				continue
			}
		} else if _, drop := suppressedCandOrdRole[openCodeMessageIdentity{ordinal: cm.Ordinal, role: cm.Role}]; drop {
			continue
		}
		keptCandidate = append(keptCandidate, cm)
	}
	return interleaveOpenCodeMessagesByTime(keptPrior, keptCandidate)
}

func mergeOpenCodeSQLiteV2FullMessages(parsed, stored []db.Message) ([]db.Message, bool) {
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

	storedByUUID := make(map[string][]db.Message, len(stored))
	storedByBase := make(map[string][]db.Message, len(stored))
	storedByOrdRole := make(map[openCodeMessageIdentity]db.Message, len(stored))
	storedSystemByTS := make(map[string][]string)
	var storedBoundaries []db.Message
	for _, sm := range stored {
		if sm.SourceUUID != "" {
			storedByUUID[sm.SourceUUID] = append(storedByUUID[sm.SourceUUID], sm)
			base := openCodeMessageBaseID(sm.SourceUUID)
			storedByBase[base] = append(storedByBase[base], sm)
		}
		storedByOrdRole[openCodeMessageIdentity{ordinal: sm.Ordinal, role: sm.Role}] = sm
		if (sm.IsSystem || strings.HasSuffix(sm.SourceUUID, ":attached")) && sm.Timestamp != "" {
			if txt := strings.TrimSpace(sm.Content); txt != "" {
				storedSystemByTS[sm.Timestamp] = append(storedSystemByTS[sm.Timestamp], txt)
			}
		}
		if sm.IsCompactBoundary {
			storedBoundaries = append(storedBoundaries, sm)
		}
	}

	storedGroupText := func(baseID, timestamp string) string {
		var sb strings.Builder
		for _, m := range storedByBase[baseID] {
			sb.WriteString(m.Content)
			sb.WriteByte('\n')
		}
		if timestamp != "" {
			for _, txt := range storedSystemByTS[timestamp] {
				sb.WriteString(txt)
				sb.WriteByte('\n')
			}
		}
		return sb.String()
	}

	hasNew := false
	for _, cm := range parsed {
		if cm.IsCompactBoundary {
			matched := false
			cmText := strings.TrimSpace(cm.Content)
			for _, sb := range storedBoundaries {
				if (cm.SourceUUID != "" && cm.SourceUUID == sb.SourceUUID) ||
					(cmText != "" && cmText == strings.TrimSpace(sb.Content)) ||
					(cmText == "" && cm.Timestamp != "" && cm.Timestamp == sb.Timestamp) {
					matched = true
					break
				}
			}
			if !matched {
				hasNew = true
				break
			}
			continue
		}
		if cm.SourceUUID != "" {
			if priorGroup, ok := storedByUUID[cm.SourceUUID]; ok {
				base := openCodeMessageBaseID(cm.SourceUUID)
				combinedCand := groupText(base, cm.Timestamp)
				combinedPrior := storedGroupText(base, cm.Timestamp)
				for _, sm := range priorGroup {
					if !openCodeSQLiteV2MessageIncomplete(cm, sm, combinedCand) &&
						openCodeFullMessageEnriched(cm, sm, combinedPrior) {
						hasNew = true
						break
					}
				}
				if hasNew {
					break
				}
				continue
			}
			if cm.Role == string(parser.RoleUser) &&
				cm.IsSystem &&
				!cm.IsCompactBoundary &&
				len(cm.ToolCalls) == 0 &&
				len(cm.TokenUsage) == 0 &&
				cm.Timestamp != "" {
				dup := false
				for _, priorTxt := range storedSystemByTS[cm.Timestamp] {
					if allNonEmptyLinesContained(cm.Content, priorTxt) {
						dup = true
						break
					}
				}
				if dup {
					continue
				}
			}
			if strings.HasSuffix(cm.SourceUUID, ":attached") {
				base := openCodeMessageBaseID(cm.SourceUUID)
				if group := storedByBase[base]; len(group) > 0 {
					var sb strings.Builder
					for _, gm := range group {
						sb.WriteString(gm.Content)
						sb.WriteByte('\n')
					}
					if allNonEmptyLinesContained(cm.Content, sb.String()) {
						continue
					}
				}
			}
			hasNew = true
			break
		}
		if sm, ok := storedByOrdRole[openCodeMessageIdentity{ordinal: cm.Ordinal, role: cm.Role}]; !ok {
			hasNew = true
			break
		} else if !openCodeSQLiteV2MessageIncomplete(cm, sm, cm.Content) &&
			openCodeFullMessageEnriched(cm, sm, sm.Content) {
			hasNew = true
			break
		}
	}
	if !hasNew {
		return nil, false
	}

	suppressedCandUUID := make(map[string]struct{})
	suppressedCandOrdRole := make(map[openCodeMessageIdentity]struct{})
	suppressedBoundaryText := make(map[string]struct{})
	keptPriorSystemByTS := make(map[string][]string)
	var keptPrior []db.Message
	for _, sm := range stored {
		keep := false
		if sm.IsCompactBoundary {
			if openCodeStoredBoundaryLost(sm, parsedBoundaries, parsedByUUID) {
				keep = true
				if sm.SourceUUID != "" {
					suppressedCandUUID[sm.SourceUUID] = struct{}{}
				}
				if txt := strings.TrimSpace(sm.Content); txt != "" {
					suppressedBoundaryText[txt] = struct{}{}
					for _, pb := range parsedBoundaries {
						if strings.Contains(pb.Content, txt) && pb.SourceUUID != "" {
							suppressedCandUUID[pb.SourceUUID] = struct{}{}
						}
					}
				}
			}
		} else if sm.SourceUUID == "" {
			parsedMsg, ok := parsedByOrdRole[openCodeMessageIdentity{ordinal: sm.Ordinal, role: sm.Role}]
			if !ok || openCodeSQLiteV2MessageIncomplete(parsedMsg, sm, parsedMsg.Content) {
				keep = true
				suppressedCandOrdRole[openCodeMessageIdentity{ordinal: sm.Ordinal, role: sm.Role}] = struct{}{}
			}
		} else if strings.HasSuffix(sm.SourceUUID, ":attached") {
			baseID := openCodeMessageBaseID(sm.SourceUUID)
			combined := groupText(baseID, sm.Timestamp)
			if !allNonEmptyLinesContained(sm.Content, combined) {
				keep = true
				suppressedCandUUID[sm.SourceUUID] = struct{}{}
			}
		} else {
			baseID := openCodeMessageBaseID(sm.SourceUUID)
			candidates := parsedByUUID[sm.SourceUUID]
			combined := groupText(baseID, sm.Timestamp)
			matched := false
			for _, parsedMsg := range candidates {
				if !openCodeSQLiteV2MessageIncomplete(parsedMsg, sm, combined) {
					matched = true
					break
				}
			}
			if !matched {
				keep = true
				suppressedCandUUID[sm.SourceUUID] = struct{}{}
			}
		}
		if keep {
			keptPrior = append(keptPrior, sm)
			if (sm.IsSystem || strings.HasSuffix(sm.SourceUUID, ":attached")) && sm.Timestamp != "" {
				if txt := strings.TrimSpace(sm.Content); txt != "" {
					keptPriorSystemByTS[sm.Timestamp] = append(keptPriorSystemByTS[sm.Timestamp], txt)
				}
			}
		}
	}

	keptCandidate := make([]db.Message, 0, len(parsed))
	for _, cm := range parsed {
		if cm.SourceUUID != "" {
			if _, drop := suppressedCandUUID[cm.SourceUUID]; drop {
				continue
			}
		} else if _, drop := suppressedCandOrdRole[openCodeMessageIdentity{ordinal: cm.Ordinal, role: cm.Role}]; drop {
			continue
		}
		if cm.IsCompactBoundary {
			if _, drop := suppressedBoundaryText[strings.TrimSpace(cm.Content)]; drop {
				continue
			}
		}
		if cm.Role == string(parser.RoleUser) &&
			cm.IsSystem &&
			!cm.IsCompactBoundary &&
			len(cm.ToolCalls) == 0 &&
			len(cm.TokenUsage) == 0 &&
			cm.Timestamp != "" {
			dup := false
			for _, priorTxt := range keptPriorSystemByTS[cm.Timestamp] {
				if allNonEmptyLinesContained(cm.Content, priorTxt) {
					dup = true
					break
				}
			}
			if dup {
				continue
			}
		}
		keptCandidate = append(keptCandidate, cm)
	}
	return interleaveOpenCodeMessagesByTime(keptPrior, keptCandidate), true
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
	var needed map[string]int
	for line := range strings.SplitSeq(needle, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if needed == nil {
			needed = make(map[string]int)
		}
		needed[trimmed]++
	}
	if len(needed) == 0 {
		return true
	}
	for line := range strings.SplitSeq(haystack, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if count := needed[trimmed]; count > 0 {
			if count == 1 {
				delete(needed, trimmed)
				if len(needed) == 0 {
					return true
				}
			} else {
				needed[trimmed] = count - 1
			}
		}
	}
	return false
}

func openCodeFullMessageEnriched(parsed, stored db.Message, storedGroupContent string) bool {
	if parsed.Role != stored.Role {
		return false
	}
	if parsed.OutputTokens > stored.OutputTokens ||
		parsed.ContextTokens > stored.ContextTokens ||
		(parsed.HasThinking && !stored.HasThinking) ||
		len(parsed.ToolCalls) > len(stored.ToolCalls) ||
		countToolResultEvents(parsed.ToolCalls) > countToolResultEvents(stored.ToolCalls) ||
		openCodeUsageOnlyMessageLooksIncomplete(stored, parsed, true) {
		return true
	}
	if sanitizedMessageContentLength(parsed) > sanitizedMessageContentLength(stored) &&
		!allNonEmptyLinesContained(parsed.Content, storedGroupContent) {
		return true
	}
	return false
}

func openCodeDraftCompleted(parsed, stored db.Message) bool {
	storedDraft := !stored.HasOutputTokens && stored.OutputTokens == 0 &&
		len(stored.TokenUsage) == 0 && len(stored.ToolCalls) == 0
	parsedCompleted := parsed.OutputTokens > 0 || len(parsed.TokenUsage) > 0 || len(parsed.ToolCalls) > 0
	return storedDraft && parsedCompleted
}

func openCodeSQLiteV2MessageIncomplete(parsed, stored db.Message, groupContent string) bool {
	if parsed.Role != stored.Role {
		return true
	}
	if sanitizedMessageContentLength(parsed) < sanitizedMessageContentLength(stored) {
		if !openCodeDraftCompleted(parsed, stored) && !allNonEmptyLinesContained(stored.Content, groupContent) {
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
