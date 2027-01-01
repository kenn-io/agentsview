package ingest

import (
	"context"
	"path/filepath"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/opencode"
	"go.kenn.io/agentsview/internal/stringutil"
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
// are no longer present, while still updating streaming v2 replies, appending
// genuinely new v2 messages, and respecting post-upgrade v2 reverts.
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
	// When the legacy v1 tables are still present in the source SQLite DB, the
	// parser already read them authoritatively and applied committed v2 revert
	// cutoffs. Do not resurrect rows the parser intentionally trimmed.
	if candidate.Parsed.Session.OpenCodeLegacyTablesPresent {
		return result, ctx.Err()
	}
	// Only trigger when the incoming sync read pure v2 tables (no legacy v1
	// rows contributed) and the archived session came from v1 ("") or an
	// earlier v1-preserving parse/merge ("opencode-v2+v1:..."). Pure v2
	// sessions already have SourceVersion == "opencode-v2" (or a pre-upgrade
	// pure-v2 FileHash), so native v2 reverts bypass this guard completely.
	currentSV := candidate.Parsed.Session.SourceVersion
	if currentSV == "" {
		currentSV = candidate.Session.SourceVersion
	}
	if currentSV != opencode.SourceVersionV2 ||
		prior.Session.SourceVersion == opencode.SourceVersionV2 {
		return result, ctx.Err()
	}
	if prior.Session.SourceVersion == "" &&
		isOpenCodePureV2Hash(derefString(prior.Session.FileHash)) {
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
	priorV1MaxMs, priorV1Msgs, priorV1Users, hasV1Counts, hasV2V1Tag := opencode.ParseSourceVersionV2WithV1(prior.Session.SourceVersion)
	firstTransition := !hasV2V1Tag
	if firstTransition {
		priorV1MaxMs = openCodeMaxMessageTimestampMs(
			filteredPrior, prior.Session.EndedAt, prior.Session.FileMtime,
		)
		priorV1Msgs = prior.Session.MessageCount
		if priorV1Msgs == 0 {
			priorV1Msgs = len(filteredPrior)
		}
		priorV1Users = prior.Session.UserMessageCount
		if priorV1Users == 0 && !options.ArchiveContent.UsageOnly() {
			for _, m := range filteredPrior {
				if m.Role == "user" && !m.IsSystem && m.Content != "" {
					priorV1Users++
				}
			}
		}
		hasV1Counts = true
	}

	usageOnly := options.ArchiveContent.UsageOnly()
	if !openCodeV2UpgradeLostHistory(candidate, filteredPrior, firstTransition, priorV1MaxMs, options) {
		return result, ctx.Err()
	}

	var merged []db.Message
	if usageOnly {
		var totalCount, userCount int
		merged, totalCount, userCount = mergeOpenCodeV2UpgradeUsageOnly(
			filteredPrior, candidate, prior.Session,
			firstTransition, priorV1MaxMs, priorV1Msgs, priorV1Users, hasV1Counts, options,
		)
		candidate.Session.MessageCount = totalCount
		candidate.Session.UserMessageCount = userCount
		candidate.Parsed.Session.CountsAuthoritative = true
	} else {
		merged = mergeOpenCodeV2UpgradeMessages(
			filteredPrior, candidate.Messages, firstTransition, priorV1MaxMs,
		)
	}

	candidate.Messages = merged
	if !usageOnly {
		candidate.Session.FirstMessage = openCodeFirstUserMessage(merged, prior.Session.FirstMessage)
		if candidate.Session.SessionName == nil && prior.Session.SessionName != nil {
			candidate.Session.SessionName = cloneStringPtr(prior.Session.SessionName)
		}
	}
	candidate.Session.StartedAt = earlierSessionTime(prior.Session.StartedAt, candidate.Session.StartedAt)
	candidate.Session.EndedAt = laterSessionTime(openCodeMaxMessageTimestampPtr(merged), candidate.Session.EndedAt)
	preservedSV := opencode.SourceVersionV2WithV1(priorV1MaxMs, priorV1Msgs, priorV1Users)
	candidate.Session.SourceVersion = preservedSV
	candidate.Parsed.Session.SourceVersion = preservedSV
	if err := ApplySessionMessageDerivedFieldsContext(
		ctx, &candidate.Session, merged,
		usageOnly || candidate.Parsed.Session.CountsAuthoritative,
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

type openCodeMessageUnit struct {
	baseID   string
	messages []db.Message
	maxTSMs  int64
}

func groupOpenCodeMessages(messages []db.Message) []openCodeMessageUnit {
	units := make([]openCodeMessageUnit, 0, len(messages))
	for _, m := range messages {
		base := openCodeBaseSourceUUID(m.SourceUUID)
		ts := openCodeMessageTimestampMs(m.Timestamp)
		if base != "" && len(units) > 0 && units[len(units)-1].baseID == base {
			last := &units[len(units)-1]
			last.messages = append(last.messages, m)
			last.maxTSMs = max(last.maxTSMs, ts)
			continue
		}
		units = append(units, openCodeMessageUnit{
			baseID:   base,
			messages: []db.Message{m},
			maxTSMs:  ts,
		})
	}
	return units
}

func openCodeMessageTimestampMs(ts string) int64 {
	if ts == "" {
		return 0
	}
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return 0
	}
	return t.UnixMilli()
}

// isOpenCodePureV2Hash identifies legacy archives created from pure session_v2
// tables before SourceVersion tagging existed: either a direct "opencode-v2:"
// hash or a child digest ("opencode-child:v1:<wm>:<st>:0:<msgs>:<parts>:<hex>")
// with nonzero messages and zero legacy part rows.
func isOpenCodePureV2Hash(hash string) bool {
	if strings.HasPrefix(hash, "opencode-v2:") {
		return true
	}
	rest, ok := strings.CutPrefix(hash, "opencode-child:v1:")
	if !ok {
		return false
	}
	fields := strings.Split(rest, ":")
	return len(fields) >= 6 && fields[3] != "0" && fields[4] == "0"
}

func openCodeMaxMessageTimestampMs(messages []db.Message, endedAt *string, fileMtimeNS *int64) int64 {
	var maxMs int64
	for _, m := range messages {
		maxMs = max(maxMs, openCodeMessageTimestampMs(m.Timestamp))
	}
	if endedAt != nil {
		maxMs = max(maxMs, openCodeMessageTimestampMs(*endedAt))
	}
	if fileMtimeNS != nil && *fileMtimeNS > 0 {
		maxMs = max(maxMs, *fileMtimeNS/1_000_000)
	}
	return maxMs
}

func openCodeMaxMessageTimestampPtr(messages []db.Message) *string {
	var latest string
	for _, m := range messages {
		if m.Timestamp != "" && (latest == "" || sessionTimeAfter(&m.Timestamp, &latest)) {
			latest = m.Timestamp
		}
	}
	if latest == "" {
		return nil
	}
	return new(latest)
}

func openCodeFirstUserMessage(messages []db.Message, fallback *string) *string {
	for _, m := range messages {
		if m.Role == "user" && !m.IsSystem && strings.TrimSpace(m.Content) != "" {
			return new(stringutil.TruncateRunes(strings.ReplaceAll(m.Content, "\n", " "), 300, ""))
		}
	}
	return cloneStringPtr(fallback)
}

func normalizeOpenCodeLineBreaks(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func openCodeUnitInV1Scope(u openCodeMessageUnit, firstTransition bool, v1MaxMs int64) bool {
	if firstTransition || v1MaxMs == 0 {
		return true
	}
	return u.maxTSMs == 0 || u.maxTSMs <= v1MaxMs
}

func openCodeUnitHasAttached(u openCodeMessageUnit) bool {
	for _, m := range u.messages {
		if strings.HasSuffix(m.SourceUUID, ":attached") {
			return true
		}
	}
	return false
}

func openCodeUnitCompactionSummary(u openCodeMessageUnit) (string, bool) {
	for _, m := range u.messages {
		if m.IsCompactBoundary {
			return strings.TrimSpace(m.Content), true
		}
	}
	return "", false
}

func openCodeUnitIsLossyV2Compaction(u openCodeMessageUnit) bool {
	if len(u.messages) != 1 {
		return false
	}
	m := u.messages[0]
	return m.IsCompactBoundary && m.Model == "" && len(m.TokenUsage) == 0
}

func openCodeV1SplitSyntheticIDs(priorUnits []openCodeMessageUnit) map[string]struct{} {
	used := make(map[string]struct{}, len(priorUnits))
	for _, u := range priorUnits {
		if u.baseID != "" {
			used[u.baseID] = struct{}{}
		}
	}
	split := make(map[string]struct{})
	for _, u := range priorUnits {
		if u.baseID != "" && openCodeUnitHasAttached(u) {
			split[opencode.V1SyntheticID(u.baseID, used)] = struct{}{}
		}
	}
	return split
}

func openCodeUnitHasUsage(u openCodeMessageUnit) bool {
	for _, m := range u.messages {
		if len(m.TokenUsage) > 0 || m.HasOutputTokens || m.OutputTokens > 0 || m.HasContextTokens || m.ContextTokens > 0 {
			return true
		}
	}
	return false
}

func openCodeUnitTotalContentLen(u openCodeMessageUnit) int {
	total := 0
	for _, m := range u.messages {
		total += len(strings.TrimSpace(m.Content))
	}
	return total
}

func openCodeUnitAttachedMessage(u openCodeMessageUnit) (int, bool) {
	for i, m := range u.messages {
		if strings.HasSuffix(m.SourceUUID, ":attached") {
			return i, true
		}
	}
	return -1, false
}

// mergeOpenCodeV1AttachedUnit combines a candidate v2 unit's decoded inline
// file attachment body (from session_message.data.files) with an older v1
// archive unit that previously stored only synthetic text in :attached and a
// filename placeholder in the prompt body.
func mergeOpenCodeV1AttachedUnit(cand, prior openCodeMessageUnit) ([]db.Message, bool) {
	ci, cHas := openCodeUnitAttachedMessage(cand)
	if !cHas {
		return nil, false
	}
	candAttached := strings.TrimSpace(cand.messages[ci].Content)
	if candAttached == "" {
		return nil, false
	}
	pi, pHas := openCodeUnitAttachedMessage(prior)
	if !pHas {
		return nil, false
	}
	priorAttached := strings.TrimSpace(prior.messages[pi].Content)
	if strings.Contains(priorAttached, candAttached) {
		return nil, false
	}
	// OpenCode v1 emits both a synthetic Read-tool output carrying the plain
	// text body and the inline file part. Strip the "[Attachment: ...]" header
	// from each candidate attachment block and skip blocks whose body is
	// already present in prior's synthetic :attached text.
	missingBlocks := openCodeMissingAttachmentBlocks(cand.messages[ci].Content, priorAttached)
	if len(missingBlocks) == 0 {
		return nil, false
	}
	// Candidate carries decoded attachment text that prior's synthetic-only
	// :attached row lacked. Combine both into :attached while taking
	// candidate's prompt row when it only moved the attachment placeholder out.
	merged := make([]db.Message, len(prior.messages))
	copy(merged, prior.messages)
	if len(cand.messages) > 0 && len(merged) > 0 &&
		merged[0].SourceUUID == cand.messages[0].SourceUUID &&
		len(cand.messages[0].ToolCalls) >= len(merged[0].ToolCalls) &&
		!openCodeUsageLooksIncomplete(cand.messages[0], merged[0]) &&
		strings.Contains(candAttached, "[Attachment:") {
		merged[0] = cand.messages[0]
	}
	added := strings.Join(missingBlocks, "\n")
	combined := added
	if priorAttached != "" && !strings.Contains(strings.TrimSpace(added), priorAttached) {
		combined = strings.TrimRight(added, "\n") + "\n" + prior.messages[pi].Content
	}
	merged[pi].Content = combined
	merged[pi].ContentLength = len(combined)
	return merged, true
}

func openCodeMissingAttachmentBlocks(candContent, priorAttached string) []string {
	var blocks []string
	rest := candContent
	for {
		idx := strings.Index(rest, "\n[Attachment:")
		if idx < 0 {
			blocks = append(blocks, rest)
			break
		}
		blocks = append(blocks, rest[:idx])
		rest = rest[idx+1:]
	}
	var missing []string
	for _, block := range blocks {
		trimmed := strings.TrimSpace(block)
		if trimmed == "" || strings.Contains(priorAttached, trimmed) {
			continue
		}
		if strings.HasPrefix(trimmed, "[Attachment:") {
			if _, body, ok := strings.Cut(trimmed, "\n"); ok {
				if body = strings.TrimSpace(body); body != "" && strings.Contains(priorAttached, body) {
					continue
				}
			}
		}
		missing = append(missing, block)
	}
	return missing
}

func openCodeUnitLostData(cand, prior openCodeMessageUnit) bool {
	// If candidate gained usage/tokens that prior lacked (for example a
	// streaming draft completing with a shorter final answer and final token
	// counts), candidate is strictly more complete.
	if !openCodeUnitHasUsage(prior) && openCodeUnitHasUsage(cand) {
		return false
	}
	if len(cand.messages) < len(prior.messages) {
		return true
	}
	byUUID := make(map[string]db.Message, len(cand.messages))
	for _, cm := range cand.messages {
		byUUID[cm.SourceUUID] = cm
	}
	// When an older v1 archive stored only a filename placeholder inline
	// (without decoding data:text/* attachments) and v2 now expands the inline
	// text body into a :attached row, moving the placeholder into :attached
	// shortens the prompt text while enriching the unit as a whole.
	gainedAttached := openCodeUnitHasAttached(cand) && !openCodeUnitHasAttached(prior) &&
		openCodeUnitTotalContentLen(cand) >= openCodeUnitTotalContentLen(prior)
	for _, pm := range prior.messages {
		cm, ok := byUUID[pm.SourceUUID]
		if !ok {
			return true
		}
		if openCodeUsageLooksIncomplete(cm, pm) {
			return true
		}
		if gainedAttached && len(cm.ToolCalls) >= len(pm.ToolCalls) && len(cm.ToolResults) >= len(pm.ToolResults) {
			continue
		}
		cmCopy := cm
		cmCopy.Ordinal = pm.Ordinal
		if openCodeMessageLooksIncomplete(cmCopy, pm) {
			return true
		}
	}
	return false
}

func openCodeV2UpgradeLostHistory(
	candidate Candidate,
	stored []db.Message,
	firstTransition bool,
	v1MaxMs int64,
	options ContentOptions,
) bool {
	if len(stored) == 0 {
		return false
	}
	if len(candidate.Messages) == 0 {
		return true
	}
	if options.ArchiveContent.UsageOnly() {
		_, cur := db.ProjectSessionForStoragePolicy(
			candidate.Session, candidate.Messages, options.ArchiveContent,
		)
		return openCodeV2UpgradeUsageOnlyLostHistory(cur, stored, firstTransition, v1MaxMs)
	}
	candUnits := groupOpenCodeMessages(candidate.Messages)
	priorUnits := groupOpenCodeMessages(stored)
	candByBase := make(map[string]openCodeMessageUnit, len(candUnits))
	for _, cu := range candUnits {
		if cu.baseID != "" {
			candByBase[cu.baseID] = cu
		}
	}
	for _, pu := range priorUnits {
		if !openCodeUnitInV1Scope(pu, firstTransition, v1MaxMs) {
			continue
		}
		if pu.baseID == "" {
			return OpenCodeLegacyArchiveLooksIncomplete(candidate.Messages, stored)
		}
		cu, ok := candByBase[pu.baseID]
		if !ok {
			return true
		}
		if openCodeUnitLostData(cu, pu) {
			return true
		}
	}
	return false
}

func openCodeV2UpgradeUsageOnlyLostHistory(
	projCand, stored []db.Message,
	firstTransition bool,
	v1MaxMs int64,
) bool {
	candByUUID := make(map[string]db.Message, len(projCand))
	candBoundaries := make(map[string]int)
	for _, cm := range projCand {
		if db.IsUsageReplyBoundary(cm) {
			candBoundaries[cm.Timestamp]++
			continue
		}
		if cm.SourceUUID != "" {
			candByUUID[cm.SourceUUID] = cm
		}
	}
	for _, sm := range stored {
		if !firstTransition && v1MaxMs > 0 {
			if ts := openCodeMessageTimestampMs(sm.Timestamp); ts > v1MaxMs {
				continue
			}
		}
		if db.IsUsageReplyBoundary(sm) {
			if candBoundaries[sm.Timestamp] > 0 {
				candBoundaries[sm.Timestamp]--
				continue
			}
			return true
		}
		if sm.SourceUUID == "" {
			return OpenCodeUsageOnlyArchiveLooksIncomplete(projCand, stored)
		}
		cm, ok := candByUUID[sm.SourceUUID]
		if !ok {
			return true
		}
		if openCodeUsageLooksIncomplete(cm, sm) {
			return true
		}
	}
	return false
}

func mergeOpenCodeV2UpgradeMessages(
	prior, candidate []db.Message,
	firstTransition bool,
	v1MaxMs int64,
) []db.Message {
	priorUnits := groupOpenCodeMessages(prior)
	candUnits := groupOpenCodeMessages(candidate)
	splitSynthIDs := openCodeV1SplitSyntheticIDs(priorUnits)

	candByBase := make(map[string]int, len(candUnits))
	for i, cu := range candUnits {
		if cu.baseID != "" {
			candByBase[cu.baseID] = i
		}
	}

	// Match each prior unit to its corresponding candidate unit by base ID,
	// or match a prior v1 compaction summary to a lossy v2 compaction row.
	matchedCandForPrior := make([]int, len(priorUnits))
	for i := range matchedCandForPrior {
		matchedCandForPrior[i] = -1
	}
	candMatched := make([]bool, len(candUnits))
	lastMatchedPrior := -1

	for i, pu := range priorUnits {
		if pu.baseID == "" {
			continue
		}
		if ci, ok := candByBase[pu.baseID]; ok && !candMatched[ci] {
			matchedCandForPrior[i] = ci
			candMatched[ci] = true
			lastMatchedPrior = i
		}
	}

	// Match lossy v2 compaction rows (which reuse the v1 user trigger's ID and
	// drop model/tokens/cost) against prior v1 compaction summaries.
	for ci, cu := range candUnits {
		if candMatched[ci] || !openCodeUnitIsLossyV2Compaction(cu) {
			continue
		}
		candSummary := normalizeOpenCodeLineBreaks(cu.messages[0].Content)
		for pi, pu := range priorUnits {
			if matchedCandForPrior[pi] >= 0 {
				continue
			}
			priorSummary, isCompact := openCodeUnitCompactionSummary(pu)
			if !isCompact {
				continue
			}
			if (candSummary != "" && normalizeOpenCodeLineBreaks(priorSummary) == candSummary) ||
				(candSummary == "" && (v1MaxMs == 0 || cu.maxTSMs <= v1MaxMs)) {
				matchedCandForPrior[pi] = ci
				candMatched[ci] = true
				if pi > lastMatchedPrior {
					lastMatchedPrior = pi
				}
				break
			}
		}
	}

	merged := make([]db.Message, 0, len(prior)+len(candidate))
	for pi, pu := range priorUnits {
		ci := matchedCandForPrior[pi]
		if ci >= 0 {
			cu := candUnits[ci]
			inV1 := openCodeUnitInV1Scope(pu, firstTransition, v1MaxMs)
			if inV1 {
				if openCodeUnitIsLossyV2Compaction(cu) {
					merged = append(merged, pu.messages...)
				} else if combined, ok := mergeOpenCodeV1AttachedUnit(cu, pu); ok {
					merged = append(merged, combined...)
				} else if openCodeUnitLostData(cu, pu) {
					merged = append(merged, pu.messages...)
				} else {
					merged = append(merged, cu.messages...)
				}
			} else {
				merged = append(merged, cu.messages...)
			}
			continue
		}
		// Keep unmatched prior units that belong to the v1 prefix (either
		// interior before a surviving v2 message, or within the recorded v1
		// timestamp boundary). Unmatched post-upgrade v2 tail units were
		// removed by a v2 revert and must not be resurrected.
		if pi < lastMatchedPrior || openCodeUnitInV1Scope(pu, firstTransition, v1MaxMs) {
			merged = append(merged, pu.messages...)
		}
	}

	// Append genuinely new candidate units, skipping split v1 synthetic rows.
	for ci, cu := range candUnits {
		if candMatched[ci] {
			continue
		}
		if len(cu.messages) == 1 {
			cm := cu.messages[0]
			if cm.IsSystem && !cm.IsCompactBoundary && len(cm.TokenUsage) == 0 {
				if _, dup := splitSynthIDs[cm.SourceUUID]; dup {
					continue
				}
			}
		}
		merged = append(merged, cu.messages...)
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

func mergeOpenCodeV2UpgradeUsageOnly(
	prior []db.Message,
	candidate Candidate,
	priorSession db.Session,
	firstTransition bool,
	v1MaxMs int64,
	v1Msgs, v1Users int,
	hasV1Counts bool,
	options ContentOptions,
) (merged []db.Message, totalCount int, userCount int) {
	_, projCand := db.ProjectSessionForStoragePolicy(
		candidate.Session, candidate.Messages, options.ArchiveContent,
	)
	candByUUID := make(map[string]int, len(projCand))
	for i, cm := range projCand {
		if cm.SourceUUID != "" && !db.IsUsageReplyBoundary(cm) {
			candByUUID[cm.SourceUUID] = i
		}
	}

	matchedCandForPrior := make([]int, len(prior))
	for i := range matchedCandForPrior {
		matchedCandForPrior[i] = -1
	}
	candMatched := make([]bool, len(projCand))
	lastMatchedPrior := -1

	for pi, pm := range prior {
		if db.IsUsageReplyBoundary(pm) {
			for ci, cm := range projCand {
				if !candMatched[ci] && db.IsUsageReplyBoundary(cm) && cm.Timestamp == pm.Timestamp {
					matchedCandForPrior[pi] = ci
					candMatched[ci] = true
					lastMatchedPrior = pi
					break
				}
			}
			continue
		}
		if pm.SourceUUID != "" {
			if ci, ok := candByUUID[pm.SourceUUID]; ok && !candMatched[ci] {
				matchedCandForPrior[pi] = ci
				candMatched[ci] = true
				lastMatchedPrior = pi
			}
		}
	}

	merged = make([]db.Message, 0, len(prior)+len(projCand))
	for pi, pm := range prior {
		ci := matchedCandForPrior[pi]
		if ci >= 0 && ci < len(projCand) {
			cm := projCand[ci]
			if !db.IsUsageReplyBoundary(pm) && openCodeUsageLooksIncomplete(cm, pm) {
				merged = append(merged, pm)
			} else {
				merged = append(merged, cm)
			}
			continue
		}
		ts := openCodeMessageTimestampMs(pm.Timestamp)
		inV1 := firstTransition || v1MaxMs == 0 || ts == 0 || ts <= v1MaxMs
		if pi < lastMatchedPrior || inV1 {
			merged = append(merged, pm)
		}
	}

	for ci, cm := range projCand {
		if candMatched[ci] {
			continue
		}
		merged = append(merged, cm)
	}

	// Derive exact MessageCount and UserMessageCount from the preserved v1
	// baseline plus live post-upgrade v2 messages (ts > v1MaxMs) so repeated
	// syncs, draft completions, and post-upgrade reverts stay idempotent and
	// agree with full storage even though usage-only archives omit user rows.
	baseTotal := priorSession.MessageCount
	baseUsers := priorSession.UserMessageCount
	if hasV1Counts {
		baseTotal = v1Msgs
		baseUsers = v1Users
	}
	postTotal := 0
	postUsers := 0
	for _, cm := range candidate.Messages {
		if v1MaxMs > 0 {
			ts := openCodeMessageTimestampMs(cm.Timestamp)
			if ts == 0 || ts <= v1MaxMs {
				continue
			}
		}
		postTotal++
		if cm.Role == "user" && !cm.IsSystem && cm.Content != "" {
			postUsers++
		}
	}

	for i := range merged {
		merged[i].ID = 0
		merged[i].Ordinal = i
		for j := range merged[i].ToolCalls {
			merged[i].ToolCalls[j].MessageID = 0
		}
	}

	totalCount = max(baseTotal+postTotal, len(merged))
	userCount = max(baseUsers+postUsers, 0)
	return merged, totalCount, userCount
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
