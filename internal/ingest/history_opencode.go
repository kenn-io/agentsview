package ingest

import (
	"cmp"
	"context"
	"fmt"
	"hash/fnv"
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
	if sqliteLegacyToV2 {
		// Protect archived v1/v1+api/v2+v1 transcripts across lossy OpenCode v2
		// migrations:
		//   1. Dropping or corrupting legacy v1 message/part tables (any legacy
		//      provenance -> V2).
		//   2. OpenCode's loose_psylocke migration moving a 1.18.25 mixed CLI/API
		//      session into session_v2 (V1Mixed or pre-295 -> V2V1), or deleting
		//      /api/session rows from session_message after creating session_v2
		//      but before copying the session row into session_v2.
		// Pre-295 archives left SourceVersion empty: protect legacy pre-digest
		// archives and opencode-child:v1 digests with legacy part rows (parts > 0),
		// except before session_v2 exists (so pre-migration CLI undos and API
		// reverts behave like normal edits and do not resurrect history).
		priorBase, _, _, _, _, _, _, hasStoredRescue := parseOpenCodeRescuedSourceVersion(prior.Session.SourceVersion)
		legacyBase, _, _, _, hasStoredLegacy := parseOpenCodeLegacySourceVersion(prior.Session.SourceVersion)
		apiBase, _, _, hasStoredAPI := parseOpenCodeAPISourceVersion(prior.Session.SourceVersion)
		if hasStoredLegacy {
			priorBase = legacyBase
		} else if hasStoredAPI {
			priorBase = apiBase
		} else if !hasStoredRescue {
			priorBase = prior.Session.SourceVersion
		}
		returnCandidate := func() (HistoryResult, error) {
			stampOpenCodeLegacySourceVersion(&result.Candidate)
			return result, ctx.Err()
		}
		switch currentSV {
		case opencode.SourceVersionV2:
			switch {
			case hasStoredRescue || hasStoredLegacy:
				// Continue retaining rescued pre-cutoff rows or protecting
				// still-present legacy rows while keeping post-cutoff v2
				// appends and committed reverts authoritative.
			case priorBase == opencode.SourceVersionV1 ||
				priorBase == opencode.SourceVersionV1Mixed ||
				priorBase == opencode.SourceVersionV2V1:
				// Explicit legacy provenance -> V2.
			case priorBase == opencode.SourceVersionV2:
				return returnCandidate()
			default:
				hasLegacyParts, isChildDigest := opencode.OpenCodeChildDigestHasLegacyParts(storedHash)
				if strings.HasPrefix(storedHash, "opencode-v2:") || (isChildDigest && !hasLegacyParts) {
					return returnCandidate()
				}
			}
		case opencode.SourceVersionV2V1:
			switch {
			case hasStoredRescue || hasStoredLegacy ||
				priorBase == opencode.SourceVersionV1Mixed ||
				priorBase == opencode.SourceVersionV2V1:
				// Explicit mixed provenance or active cutover/legacy tracking
				// on session_v2 with retained legacy tables.
			case priorBase == opencode.SourceVersionV1:
				// Pure CLI v1 sessions have no /api/session rows to lose and
				// SourceVersionV2V1 still reads intact legacy message/part rows,
				// but individual message parts (such as step-finish cost rows)
				// may still be missing. Reconcile in match-only mode so
				// degraded matching IDs are protected without resurrecting
				// undone CLI turns.
			case prior.Session.SourceVersion == "":
				hasLegacyParts, isChildDigest := opencode.OpenCodeChildDigestHasLegacyParts(storedHash)
				if strings.HasPrefix(storedHash, "opencode-v2:") || (isChildDigest && !hasLegacyParts) {
					// A session already in session_v2 when archived on v294
					// never writes new rows to the legacy message table. Allow
					// rescue only when a legacy message row exists strictly
					// after the prior archive cutoff, proving it was a
					// pre-migration 1.18.25 API-first session that later
					// received a CLI turn and migrated.
					priorCutoffMs, hasPriorCutoff := openCodeInitialCutoffMillis(prior)
					maxLegacyMs := int64(0)
					if !candidate.Parsed.Session.OpenCodeMaxLegacyAt.IsZero() {
						maxLegacyMs = candidate.Parsed.Session.OpenCodeMaxLegacyAt.UnixMilli()
					}
					if !hasPriorCutoff || maxLegacyMs <= priorCutoffMs {
						return returnCandidate()
					}
				}
			default:
				return returnCandidate()
			}
		case opencode.SourceVersionV1:
			switch {
			case hasStoredRescue || hasStoredLegacy:
				// Active cutover/legacy tracking.
			case priorBase == opencode.SourceVersionV1Mixed:
				// Before session_v2 exists, loose_psylocke has not run, so
				// removing /api/session rows is a normal pre-migration revert.
				if !candidate.Parsed.Session.OpenCodeHasSessionV2Table {
					return returnCandidate()
				}
			case prior.Session.SourceVersion == "":
				if !candidate.Parsed.Session.OpenCodeHasSessionV2Table {
					return returnCandidate()
				}
				if !candidate.Parsed.Session.OpenCodeHasV2Projection {
					return returnCandidate()
				}
			default:
				return returnCandidate()
			}
		default:
			return returnCandidate()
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
	return reconcileOpenCodeCutoverRescue(ctx, candidate, prior, options, result, currentSV, storedHash, preservePrior)
}

const (
	openCodeRescuedMarker = ":rescued:"
	openCodeLegacyMarker  = ":legacy:"
	openCodeAPIMarker     = ":api:"
)

func hashOpenCodeMessageID(id string) string {
	h := fnv.New64a()
	_, _ = h.Write([]byte(id))
	return fmt.Sprintf("%016x", h.Sum64())
}

func hasOpenCodeAPIHash(apiHashes map[string]struct{}, sourceUUID string) bool {
	if len(apiHashes) == 0 || sourceUUID == "" {
		return false
	}
	_, ok := apiHashes[hashOpenCodeMessageID(openCodeMessageBaseID(sourceUUID))]
	return ok
}

func parseOpenCodeAPISourceVersion(sv string) (base string, buckets []openCodeRescuedBucket, apiHashes map[string]struct{}, ok bool) {
	prefix, rest, found := strings.Cut(sv, openCodeAPIMarker)
	if !found || rest == "" {
		return "", nil, nil, false
	}
	bucketPart, hashPart, hasHashes := strings.Cut(rest, "|")
	parsed, valid := parseOpenCodeRescuedBuckets(bucketPart)
	if !valid {
		return "", nil, nil, false
	}
	if hasHashes && hashPart != "" {
		entries := strings.Split(hashPart, ",")
		apiHashes = make(map[string]struct{}, len(entries))
		for _, h := range entries {
			if h == "" {
				return "", nil, nil, false
			}
			apiHashes[h] = struct{}{}
		}
	}
	if len(parsed) == 0 && len(apiHashes) == 0 {
		return "", nil, nil, false
	}
	return prefix, parsed, apiHashes, true
}

type openCodeRescuedBucket struct {
	tsMs  int64
	total int
	users int
}

func parseOpenCodeRescuedBuckets(encoded string) ([]openCodeRescuedBucket, bool) {
	if encoded == "" {
		return nil, true
	}
	entries := strings.Split(encoded, ";")
	buckets := make([]openCodeRescuedBucket, 0, len(entries))
	for _, entry := range entries {
		fields := strings.Split(entry, ",")
		if len(fields) != 3 {
			return nil, false
		}
		tsMs, err1 := strconv.ParseInt(fields[0], 10, 64)
		tot, err2 := strconv.Atoi(fields[1])
		usr, err3 := strconv.Atoi(fields[2])
		if err1 != nil || err2 != nil || err3 != nil || tot < 0 || usr < 0 {
			return nil, false
		}
		buckets = append(buckets, openCodeRescuedBucket{tsMs: tsMs, total: tot, users: usr})
	}
	return buckets, true
}

func formatOpenCodeRescuedBuckets(buckets []openCodeRescuedBucket) string {
	if len(buckets) == 0 {
		return ""
	}
	var sb strings.Builder
	for i, b := range buckets {
		if i > 0 {
			sb.WriteByte(';')
		}
		sb.WriteString(strconv.FormatInt(b.tsMs, 10))
		sb.WriteByte(',')
		sb.WriteString(strconv.Itoa(b.total))
		sb.WriteByte(',')
		sb.WriteString(strconv.Itoa(b.users))
	}
	return sb.String()
}

func parseOpenCodeMarkedSourceVersion(sv, marker string) (base string, cutoffMs int64, total, users int, buckets []openCodeRescuedBucket, ok bool) {
	prefix, rest, found := strings.Cut(sv, marker)
	if !found {
		return "", 0, 0, 0, nil, false
	}
	parts := strings.Split(rest, ":")
	if len(parts) != 3 && len(parts) != 4 {
		return "", 0, 0, 0, nil, false
	}
	ms, err1 := strconv.ParseInt(parts[0], 10, 64)
	tot, err2 := strconv.Atoi(parts[1])
	usr, err3 := strconv.Atoi(parts[2])
	if err1 != nil || err2 != nil || err3 != nil || tot < 0 || usr < 0 {
		return "", 0, 0, 0, nil, false
	}
	if len(parts) == 4 {
		var okBuckets bool
		buckets, okBuckets = parseOpenCodeRescuedBuckets(parts[3])
		if !okBuckets {
			return "", 0, 0, 0, nil, false
		}
	}
	return prefix, ms, tot, usr, buckets, true
}

func parseOpenCodeRescuedSourceVersion(sv string) (base string, cutoffMs int64, rescuedTotal, rescuedUsers, preTotal, preUsers int, buckets []openCodeRescuedBucket, ok bool) {
	prefix, rest, found := strings.Cut(sv, openCodeRescuedMarker)
	if !found {
		return "", 0, 0, 0, 0, 0, nil, false
	}
	parts := strings.Split(rest, ":")
	if len(parts) != 5 && len(parts) != 6 {
		return "", 0, 0, 0, 0, 0, nil, false
	}
	ms, err1 := strconv.ParseInt(parts[0], 10, 64)
	tot, err2 := strconv.Atoi(parts[1])
	usr, err3 := strconv.Atoi(parts[2])
	pTot, err4 := strconv.Atoi(parts[3])
	pUsr, err5 := strconv.Atoi(parts[4])
	if err1 != nil || err2 != nil || err3 != nil || err4 != nil || err5 != nil ||
		tot < 0 || usr < 0 || pTot < 0 || pUsr < 0 {
		return "", 0, 0, 0, 0, 0, nil, false
	}
	if len(parts) == 6 {
		var okBuckets bool
		buckets, okBuckets = parseOpenCodeRescuedBuckets(parts[5])
		if !okBuckets {
			return "", 0, 0, 0, 0, 0, nil, false
		}
	}
	return prefix, ms, tot, usr, pTot, pUsr, buckets, true
}

func parseOpenCodeLegacySourceVersion(sv string) (base string, cutoffMs int64, legacyTotal, legacyUsers int, ok bool) {
	base, cutoffMs, legacyTotal, legacyUsers, _, ok = parseOpenCodeMarkedSourceVersion(sv, openCodeLegacyMarker)
	return base, cutoffMs, legacyTotal, legacyUsers, ok
}

func formatOpenCodeRescuedSourceVersion(currentSV string, cutoffMs int64, rescuedTotal, rescuedUsers, preTotal, preUsers int, buckets []openCodeRescuedBucket) string {
	base := opencode.SourceVersionV1Mixed
	switch currentSV {
	case opencode.SourceVersionV2:
		base = opencode.SourceVersionV2
	case opencode.SourceVersionV2V1:
		base = opencode.SourceVersionV2V1
	}
	encoded := fmt.Sprintf("%s%s%d:%d:%d:%d:%d", base, openCodeRescuedMarker, cutoffMs, rescuedTotal, rescuedUsers, preTotal, preUsers)
	if len(buckets) > 0 {
		encoded += ":" + formatOpenCodeRescuedBuckets(buckets)
	}
	return encoded
}

// stampOpenCodeLegacySourceVersion records the legacy-era timestamp and counts
// on newly archived OpenCode session_v2 sessions that still read retained v1
// tables so later post-migration v2 reverts are never confused with dropped
// legacy rows and recoverable legacy corruption still retains legacy provenance.
func stampOpenCodeLegacySourceVersion(candidate *Candidate) {
	agent := candidate.Parsed.Session.Agent
	if agent == "" {
		agent = parser.AgentType(candidate.Session.Agent)
	}
	path := candidate.Parsed.Session.File.Path
	if path == "" {
		path = derefString(candidate.Session.FilePath)
	}
	if !IsOpenCodeFormatSQLiteVirtualPath(agent, path) {
		return
	}
	currentSV := candidate.Parsed.Session.SourceVersion
	if currentSV == "" {
		currentSV = candidate.Session.SourceVersion
	}
	if currentSV == opencode.SourceVersionV1Mixed && len(candidate.Parsed.Session.OpenCodeProjectedIDs) > 0 {
		candidate.Session.SourceVersion = formatOpenCodeMixedAPISourceVersion(*candidate)
		return
	}
	if (currentSV != opencode.SourceVersionV2V1 && currentSV != opencode.SourceVersionV2) ||
		!candidate.Parsed.Session.OpenCodeHasLegacyRows {
		return
	}
	candidate.Session.SourceVersion = formatOpenCodeLosslessSourceVersion(*candidate, currentSV)
}

func formatOpenCodeMixedAPISourceVersion(candidate Candidate) string {
	projectedIDs := candidate.Parsed.Session.OpenCodeProjectedIDs
	if len(projectedIDs) == 0 || len(candidate.Messages) == 0 {
		return opencode.SourceVersionV1Mixed
	}
	hashes := make([]string, 0, len(projectedIDs))
	for id := range projectedIDs {
		if id == "" {
			continue
		}
		hashes = append(hashes, hashOpenCodeMessageID(id))
	}
	slices.Sort(hashes)
	hashes = slices.Compact(hashes)

	usageKept := db.UsageOnlyMessages(candidate.Messages, candidate.Session.Agent, false)
	keptOrd := make(map[int]struct{}, len(usageKept))
	for _, km := range usageKept {
		keptOrd[km.Ordinal] = struct{}{}
	}
	var buckets []openCodeRescuedBucket
	for _, m := range candidate.Messages {
		if _, kept := keptOrd[m.Ordinal]; kept {
			continue
		}
		if m.SourceUUID == "" {
			continue
		}
		if _, isAPI := projectedIDs[openCodeMessageBaseID(m.SourceUUID)]; !isAPI {
			continue
		}
		tsMs, ok := openCodeParseTimestampMillis(m.Timestamp)
		if !ok || tsMs <= 0 {
			continue
		}
		usr := 0
		if openCodeIsUserPrompt(m) {
			usr = 1
		}
		if n := len(buckets); n > 0 && buckets[n-1].tsMs == tsMs {
			buckets[n-1].total++
			buckets[n-1].users += usr
		} else {
			buckets = append(buckets, openCodeRescuedBucket{tsMs: tsMs, total: 1, users: usr})
		}
	}
	if len(buckets) == 0 && len(hashes) == 0 {
		return opencode.SourceVersionV1Mixed
	}
	encoded := fmt.Sprintf("%s%s%s", opencode.SourceVersionV1Mixed, openCodeAPIMarker, formatOpenCodeRescuedBuckets(buckets))
	if len(hashes) > 0 {
		encoded += "|" + strings.Join(hashes, ",")
	}
	return encoded
}

func formatOpenCodeLosslessSourceVersion(candidate Candidate, currentSV string) string {
	if (currentSV == opencode.SourceVersionV2 || currentSV == opencode.SourceVersionV2V1) &&
		candidate.Parsed.Session.OpenCodeHasLegacyRows {
		// Retained legacy rows are still on disk and supplying unmigrated turns
		// (or only a recoverable legacy row was malformed). Keep tracking the
		// legacy-era boundary so future drops/corruptions/part deletions are
		// rescued while post-legacy v2 reverts are never resurrected.
		legacyCutoffMs := int64(0)
		if !candidate.Parsed.Session.OpenCodeMaxLegacyAt.IsZero() {
			legacyCutoffMs = candidate.Parsed.Session.OpenCodeMaxLegacyAt.UnixMilli()
		}
		if !candidate.Parsed.Session.OpenCodeRevertAt.IsZero() {
			revertCap := candidate.Parsed.Session.OpenCodeRevertAt.UnixMilli() - 1
			if legacyCutoffMs == 0 || revertCap < legacyCutoffMs {
				legacyCutoffMs = revertCap
			}
		}
		legacyTotal, legacyUsers := 0, 0
		if legacyCutoffMs > 0 {
			for _, cm := range candidate.Messages {
				if cm.Timestamp != "" {
					if ms, ok := openCodeParseTimestampMillis(cm.Timestamp); ok && ms > legacyCutoffMs {
						continue
					}
				}
				legacyTotal++
				if openCodeIsUserPrompt(cm) {
					legacyUsers++
				}
			}
		}
		return fmt.Sprintf("%s%s%d:%d:%d", opencode.SourceVersionV2V1, openCodeLegacyMarker, legacyCutoffMs, legacyTotal, legacyUsers)
	}
	return currentSV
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

func openCodeInitialCutoffMillis(prior *PriorSession) (int64, bool) {
	var cutoffMs int64
	hasCutoff := false
	update := func(ms int64) {
		if !hasCutoff || ms > cutoffMs {
			cutoffMs = ms
			hasCutoff = true
		}
	}
	if prior.Session.EndedAt != nil {
		if ms, ok := openCodeParseTimestampMillis(*prior.Session.EndedAt); ok {
			update(ms)
		}
	}
	for _, pm := range prior.Messages {
		if ms, ok := openCodeParseTimestampMillis(pm.Timestamp); ok {
			update(ms)
		}
	}
	// OpenCode's session.time_updated can trail child message creation by
	// milliseconds (for example a separately synced prompt in beta.sql). The
	// SQLite composite watermark stored in FileMtime (ns) covers every child
	// message and part row that existed when prior was archived.
	if prior.Session.FileMtime != nil {
		if mtimeMs := *prior.Session.FileMtime / 1_000_000; mtimeMs > 0 {
			update(mtimeMs)
		}
	}
	return cutoffMs, hasCutoff
}

func hasUnmatchedOpenCodeUsageMessage(projCandidate, projPrior []db.Message) bool {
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
	for _, cm := range projCandidate {
		if cm.SourceUUID != "" {
			if _, ok := priorUUIDs[cm.SourceUUID]; !ok {
				return true
			}
		} else if cm.Ordinal > maxPriorOrd {
			return true
		}
	}
	return false
}

func openCodeMissingPreCutoffLegacyParts(
	candidate Candidate,
	storedHash string,
	priorCutoffMs int64,
	pre295Prior bool,
) int {
	if !pre295Prior {
		return 0
	}
	stats, hasChildDigest := opencode.ParseOpenCodeChildDigest(storedHash)
	if !hasChildDigest || stats.Parts <= 0 {
		return 0
	}
	priorSessionTimeMs := priorCutoffMs
	if stats.SessionTimeMs > 0 {
		priorSessionTimeMs = stats.SessionTimeMs
	}
	var legacyUpdatedMs int64
	if !candidate.Parsed.Session.OpenCodeLegacySessionUpdatedAt.IsZero() {
		legacyUpdatedMs = candidate.Parsed.Session.OpenCodeLegacySessionUpdatedAt.UnixMilli()
	}
	var maxLegacyAtMs int64
	if !candidate.Parsed.Session.OpenCodeMaxLegacyAt.IsZero() {
		maxLegacyAtMs = candidate.Parsed.Session.OpenCodeMaxLegacyAt.UnixMilli()
	}
	sessionAdvanced := legacyUpdatedMs > 0 && priorSessionTimeMs > 0 && legacyUpdatedMs > priorSessionTimeMs
	if !sessionAdvanced && (priorCutoffMs <= 0 || maxLegacyAtMs <= priorCutoffMs) {
		return 0
	}
	watermarkMs := stats.WatermarkMs
	if watermarkMs <= 0 {
		watermarkMs = priorCutoffMs
	}
	survivingPreCutoffParts := 0
	for _, partTsMs := range candidate.Parsed.Session.OpenCodeLegacyPartTimesMs {
		if partTsMs <= watermarkMs {
			survivingPreCutoffParts++
		}
	}
	if survivingPreCutoffParts < stats.Parts {
		return stats.Parts - survivingPreCutoffParts
	}
	return 0
}

func openCodeAnyStoredAPISurvives(candMessages []db.Message, storedAPIHashes map[string]struct{}) bool {
	if len(storedAPIHashes) == 0 {
		return false
	}
	for _, cm := range candMessages {
		if hasOpenCodeAPIHash(storedAPIHashes, cm.SourceUUID) {
			return true
		}
	}
	return false
}

func openCodePreCutoffAsstShape(sess parser.ParsedSession, watermarkMs int64) (hasContent, allStepStart bool) {
	if len(sess.OpenCodeLegacyAsstSummaries) == 0 {
		return true, false
	}
	preCount := 0
	allStepStart = true
	for _, s := range sess.OpenCodeLegacyAsstSummaries {
		if watermarkMs > 0 && s.TimeCreatedMs > watermarkMs {
			continue
		}
		preCount++
		if s.HasContent {
			hasContent = true
		}
		if !s.HasStepStart {
			allStepStart = false
		}
	}
	if preCount > 0 {
		return hasContent, allStepStart
	}
	allStepStart = true
	for _, s := range sess.OpenCodeLegacyAsstSummaries {
		if s.HasContent {
			hasContent = true
		}
		if !s.HasStepStart {
			allStepStart = false
		}
	}
	return hasContent, allStepStart
}

func openCodeSurvivingLostLegacyParts(
	sess parser.ParsedSession,
	msgs []db.Message,
	isPreCutoff func(string) bool,
	usageOnly bool,
	watermarkMs int64,
) int {
	lost := 0
	if len(sess.OpenCodeLegacyAsstSummaries) > 0 {
		byID := make(map[string]parser.OpenCodeLegacyAsstSummary, len(sess.OpenCodeLegacyAsstSummaries))
		anyAsstHasContent := false
		for _, s := range sess.OpenCodeLegacyAsstSummaries {
			if s.MessageID != "" {
				byID[s.MessageID] = s
			}
			if s.HasContent {
				anyAsstHasContent = true
			}
		}
		for _, m := range msgs {
			if m.Role != string(parser.RoleAssistant) || m.SourceUUID == "" || !isPreCutoff(m.Timestamp) {
				continue
			}
			summary, ok := byID[m.SourceUUID]
			if !ok {
				summary, ok = byID[openCodeMessageBaseID(m.SourceUUID)]
			}
			if !ok {
				continue
			}
			if len(m.TokenUsage) > 0 {
				u := usagefacts.ParseTokenUsage(string(m.TokenUsage))
				if u.RecordedCostMicrodollars != nil && !summary.HasCost {
					lost++
				}
			}
			expectedContent := len(m.ToolCalls)
			if usageOnly {
				if expectedContent == 0 && m.OutputTokens > 0 && anyAsstHasContent && !m.IsSystem {
					expectedContent = 1
				}
			} else {
				if m.HasThinking {
					expectedContent++
				}
				if (!m.HasThinking && len(m.ToolCalls) == 0 && strings.TrimSpace(m.Content) != "") ||
					(m.DialogueText != nil && strings.TrimSpace(*m.DialogueText) != "") {
					expectedContent++
				}
			}
			if expectedContent > summary.ContentPartCount {
				lost += expectedContent - summary.ContentPartCount
			}
		}
	}
	for _, u := range sess.OpenCodeLegacyZeroPartUsers {
		if u.PartCount == 0 && (watermarkMs <= 0 || u.TimeCreatedMs <= watermarkMs) {
			lost++
		}
	}
	return lost
}

func openCodeMessageHasRecordedCost(m db.Message) bool {
	if len(m.TokenUsage) == 0 {
		return false
	}
	return usagefacts.ParseTokenUsage(string(m.TokenUsage)).RecordedCostMicrodollars != nil
}

func openCodeMinLegacyPartsFull(m db.Message, allAsstStepStart bool) int {
	if m.Role == string(parser.RoleUser) {
		attachParts := strings.Count(m.Content, "[Attachment: ")
		if strings.HasSuffix(m.SourceUUID, ":attached") {
			return max(attachParts, 1)
		}
		parts := attachParts
		for line := range strings.SplitSeq(m.Content, "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed != "" && !strings.HasPrefix(trimmed, "[Attachment: ") {
				parts++
				break
			}
		}
		if parts == 0 {
			parts = 1
		}
		return parts
	}
	parts := len(m.ToolCalls)
	if m.HasThinking {
		parts++
	}
	if (!m.HasThinking && len(m.ToolCalls) == 0 && strings.TrimSpace(m.Content) != "") ||
		(m.DialogueText != nil && strings.TrimSpace(*m.DialogueText) != "") {
		parts++
	}
	if len(m.TokenUsage) > 0 {
		u := usagefacts.ParseTokenUsage(string(m.TokenUsage))
		if u.RecordedCostMicrodollars != nil {
			parts++
		}
		if allAsstStepStart {
			parts++
		}
	}
	if parts == 0 {
		parts = 1
	}
	return parts
}

func openCodeMinLegacyPartsUsage(m db.Message, gap int, asstHasContent, allAsstStepStart, useHiddenUser bool) int {
	parts := len(m.ToolCalls)
	if asstHasContent && parts == 0 && !m.IsSystem {
		parts = 1
	}
	if len(m.TokenUsage) > 0 {
		u := usagefacts.ParseTokenUsage(string(m.TokenUsage))
		if u.RecordedCostMicrodollars != nil {
			parts++
		}
		if allAsstStepStart {
			parts++
		}
	}
	if parts == 0 {
		parts = 1
	}
	userParts := gap
	if useHiddenUser {
		// A /review turn in a v294 archive had its user subtask row omitted from
		// messages, yet that deleted user row still owned at least 1 legacy
		// subtask part.
		userParts++
	}
	return userParts + parts
}

// openCodeUndonePre295FullIndices identifies trailing missing pre-cutoff
// exchanges in a pre-295 full archive that were deleted by a pre-migration CLI
// undo (which always truncates from the end of the legacy CLI transcript and
// deletes legacy part rows), while sparing /api/session exchanges (which had
// zero legacy parts and were later wiped by loose_psylocke).
func openCodeUndonePre295FullIndices(
	parsed, preCutoffPrior []db.Message,
	legacyMsgIDs map[string]struct{},
	missingParts int,
	priorDigestTotalMsgs int,
	priorSessionTimeMs, priorWatermarkMs int64,
	allAsstStepStart bool,
) map[int]struct{} {
	if missingParts <= 0 || len(preCutoffPrior) == 0 {
		return nil
	}
	parsedByUUID := make(map[string]struct{}, len(parsed))
	parsedByBase := make(map[string]struct{}, len(parsed))
	parsedByOrdRole := make(map[openCodeMessageIdentity]struct{}, len(parsed))
	for _, cm := range parsed {
		if cm.SourceUUID != "" {
			parsedByUUID[cm.SourceUUID] = struct{}{}
			parsedByBase[openCodeMessageBaseID(cm.SourceUUID)] = struct{}{}
		}
		parsedByOrdRole[openCodeMessageIdentity{ordinal: cm.Ordinal, role: cm.Role}] = struct{}{}
	}
	surviving := make([]bool, len(preCutoffPrior))
	attachedCount := 0
	survivingCLIUserPrompts := 0
	survivingCLIUserAllHaveModel := true
	anyPreCutoffUserHasModel := false
	for i, sm := range preCutoffPrior {
		if strings.HasSuffix(sm.SourceUUID, ":attached") {
			attachedCount++
		}
		var survivingCLI bool
		if sm.SourceUUID != "" {
			baseID := openCodeMessageBaseID(sm.SourceUUID)
			_, inUUID := parsedByUUID[sm.SourceUUID]
			_, inBase := parsedByBase[baseID]
			_, inLegUUID := legacyMsgIDs[sm.SourceUUID]
			_, inLegBase := legacyMsgIDs[baseID]
			surviving[i] = inUUID || inBase || inLegUUID || inLegBase
			survivingCLI = inLegUUID || inLegBase
		} else {
			_, surviving[i] = parsedByOrdRole[openCodeMessageIdentity{ordinal: sm.Ordinal, role: sm.Role}]
			survivingCLI = surviving[i]
		}
		if openCodeIsUserPrompt(sm) {
			if sm.Model != "" {
				anyPreCutoffUserHasModel = true
			}
			if survivingCLI {
				survivingCLIUserPrompts++
				if sm.Model == "" {
					survivingCLIUserAllHaveModel = false
				}
			}
		}
	}
	cliUsersHaveModel := (survivingCLIUserPrompts > 0 && survivingCLIUserAllHaveModel) ||
		(survivingCLIUserPrompts == 0 && anyPreCutoffUserHasModel)
	visibleNonAttached := len(preCutoffPrior) - attachedCount
	hiddenUserRows := 0
	if priorDigestTotalMsgs > visibleNonAttached {
		hiddenUserRows = priorDigestTotalMsgs - visibleNonAttached
	}
	// When /api/session messages were written chronologically after the last
	// legacy CLI write, WatermarkMs exceeds legacy session.time_updated
	// (priorSessionTimeMs). Skip missing exchanges whose start lies strictly
	// after priorSessionTimeMs when at least one missing row lies at or before it.
	skipAfterSessionTime := false
	if priorSessionTimeMs > 0 && priorWatermarkMs > priorSessionTimeMs {
		for idx, sm := range preCutoffPrior {
			if surviving[idx] {
				continue
			}
			if ms, ok := openCodeParseTimestampMillis(sm.Timestamp); ok && ms <= priorSessionTimeMs {
				skipAfterSessionTime = true
				break
			}
		}
	}
	remParts := missingParts
	var undone map[int]struct{}
	for i := len(preCutoffPrior) - 1; i >= 0 && remParts > 0; {
		if surviving[i] {
			break
		}
		start := i
		if preCutoffPrior[i].Role == string(parser.RoleAssistant) {
			for start > 0 && !surviving[start-1] {
				if preCutoffPrior[start-1].Role == string(parser.RoleAssistant) {
					// Merge consecutive assistant messages (e.g. tool-call +
					// answer steps of one prompt) only when the earlier
					// assistant row actually emitted tool calls. A finished
					// non-tool reply does not continue into an overlapping
					// /api/session reply.
					if len(preCutoffPrior[start-1].ToolCalls) == 0 && !preCutoffPrior[start-1].HasToolUse {
						break
					}
					start--
					continue
				}
				start--
				if openCodeIsUserPrompt(preCutoffPrior[start]) {
					break
				}
			}
		} else {
			for start > 0 && !surviving[start-1] && !openCodeIsUserPrompt(preCutoffPrior[start]) && preCutoffPrior[start-1].Role != string(parser.RoleAssistant) {
				start--
			}
		}
		if skipAfterSessionTime {
			if ms, ok := openCodeParseTimestampMillis(preCutoffPrior[start].Timestamp); ok && ms > priorSessionTimeMs {
				i = start - 1
				continue
			}
		}
		if cliUsersHaveModel && openCodeIsUserPrompt(preCutoffPrior[start]) && preCutoffPrior[start].Model == "" {
			// Genuine v294 /api/session user rows never populate Model, whereas
			// OpenCode v1 CLI user rows carry the active model. Skip the API
			// exchange without stopping, so earlier undone CLI exchanges still
			// get trimmed when API turns are interleaved between CLI turns.
			i = start - 1
			continue
		}
		exParts := 0
		hasAttached := false
		for k := start; k <= i; k++ {
			if strings.HasSuffix(preCutoffPrior[k].SourceUUID, ":attached") {
				hasAttached = true
			}
			exParts += openCodeMinLegacyPartsFull(preCutoffPrior[k], allAsstStepStart)
		}
		usedHiddenUser := false
		if preCutoffPrior[start].Role == string(parser.RoleAssistant) && hiddenUserRows > 0 {
			sm := preCutoffPrior[start]
			hasContentPart := len(sm.ToolCalls) > 0 || sm.HasThinking ||
				strings.TrimSpace(sm.Content) != "" ||
				(sm.DialogueText != nil && strings.TrimSpace(*sm.DialogueText) != "")
			if hasContentPart && (start == 0 || len(preCutoffPrior[start-1].ToolCalls) == 0) {
				// Standalone assistant turn (such as v294 /review, including
				// a zero-token task assistant followed by a synthetic summary)
				// owned a deleted legacy user/subtask row with at least 1
				// legacy part.
				exParts++
				usedHiddenUser = true
			}
		}
		if exParts > remParts {
			break
		}
		if undone == nil {
			undone = make(map[int]struct{})
		}
		for k := start; k <= i; k++ {
			undone[k] = struct{}{}
		}
		remParts -= exParts
		if usedHiddenUser {
			hiddenUserRows--
		}
		if hasAttached && !cliUsersHaveModel {
			// Without Model provenance on user prompts, a :attached row merges
			// an unbounded number of synthetic text and file parts, so
			// remaining parts cannot safely consume an earlier exchange (which
			// may be a wiped /api/session turn).
			break
		}
		i = start - 1
	}
	return undone
}

// openCodeUndonePre295UsageIndices identifies trailing missing pre-cutoff
// exchanges in a pre-295 usage-only archive that were deleted by a
// pre-migration CLI undo, returning the skipped projPrior indices and the
// undone total and user-prompt message counts.
func openCodeUndonePre295UsageIndices(
	projPrior []db.Message,
	priorTotal, priorUsers, survivingPreCutoffUsers, survivingNonUserZero, survivingAttached int,
	surviving []bool,
	legacyMsgIDs map[string]struct{},
	isPreCutoff func(string) bool,
	candMessages []db.Message,
	missingParts int,
	priorDigestTotalMsgs int,
	priorSessionTimeMs, priorWatermarkMs int64,
	asstHasContent, allAsstStepStart bool,
) (undone map[int]struct{}, droppedTotal, droppedUsers int) {
	if missingParts <= 0 || len(projPrior) == 0 {
		return nil, 0, 0
	}
	hiddenUserRows := 0
	missingAttachedExcess := 0
	if priorDigestTotalMsgs > 0 {
		if priorDigestTotalMsgs > priorTotal {
			hiddenUserRows = priorDigestTotalMsgs - priorTotal
		}
		if priorTotal > priorDigestTotalMsgs {
			missingAttachedExcess = max(priorTotal-priorDigestTotalMsgs-survivingAttached, 0)
		}
	}
	// When /api/session replies lie strictly after legacy session.time_updated
	// (priorSessionTimeMs), an exchange whose first reply is > priorSessionTimeMs
	// cannot have started at or before priorSessionTimeMs if the predecessor
	// reply before that exchange already reached or passed priorSessionTimeMs.
	// Walk back across consecutive missing assistant steps (gap == 0) of the
	// same exchange so a multi-step CLI reply whose prompt started <=
	// priorSessionTimeMs is not shielded by its own earlier step timestamp.
	rawIsAfterSessionTime := func(idx int) bool {
		if priorSessionTimeMs <= 0 || priorWatermarkMs <= priorSessionTimeMs {
			return false
		}
		start := idx
		for start > 0 && !surviving[start-1] && !openCodeIsUserPrompt(projPrior[start]) &&
			projPrior[start].Ordinal == projPrior[start-1].Ordinal+1 {
			hasTool := len(projPrior[start-1].ToolCalls) > 0 || projPrior[start-1].HasToolUse
			if hiddenUserRows > 0 && !hasTool {
				break
			}
			prevOrd := -1
			if start-1 > 0 {
				prevOrd = projPrior[start-2].Ordinal
			}
			prevGap := max(projPrior[start-1].Ordinal-prevOrd-1, 0)
			prevExcessUsers := prevGap - min(missingAttachedExcess, max(prevGap-1, 0))
			if !hasTool && prevExcessUsers > 1 {
				// Multiple user prompts precede projPrior[start-1], so
				// projPrior[start] is a separate overlapping turn (such as an
				// /api/session reply whose prompt sits in that gap), not a
				// continuation step of projPrior[start-1].
				break
			}
			start--
		}
		ms, ok := openCodeParseTimestampMillis(projPrior[start].Timestamp)
		if !ok || ms <= priorSessionTimeMs {
			return false
		}
		if start > 0 {
			if prevMs, ok := openCodeParseTimestampMillis(projPrior[start-1].Timestamp); ok && prevMs >= priorSessionTimeMs {
				return true
			}
		}
		return false
	}
	hasEligibleMissing := false
	if priorSessionTimeMs > 0 && priorWatermarkMs > priorSessionTimeMs {
		for idx, pm := range projPrior {
			if !isPreCutoff(pm.Timestamp) || surviving[idx] {
				continue
			}
			if !rawIsAfterSessionTime(idx) {
				hasEligibleMissing = true
				break
			}
		}
	}
	isAfterSessionTime := func(idx int) bool {
		return hasEligibleMissing && rawIsAfterSessionTime(idx)
	}
	// OpenCode 1.18.25's /api/session writer emits cost: 0 without
	// time.streamed, so v294 omits RecordedCostMicrodollars on those API rows
	// while retaining explicit step-finish cost (including $0) on CLI rows.
	// When every surviving CLI assistant carries RecordedCostMicrodollars (or
	// all original CLI turns were undone and some pre-cutoff assistant carries
	// it) and both costed and uncosted missing assistant rows exist, cost
	// provenance distinguishes undone CLI turns from wiped /api/session turns.
	survivingCLIAssts := 0
	survivingCLIAsstsAllHaveCost := true
	survivingCLIAsstsNoneHaveCost := true
	anyPreCutoffAsstHasCost := false
	hasMissingWithCost := false
	hasMissingWithoutCost := false
	for idx, pm := range projPrior {
		if !isPreCutoff(pm.Timestamp) || pm.Role != string(parser.RoleAssistant) || pm.IsSystem || len(pm.TokenUsage) == 0 {
			continue
		}
		hasCost := openCodeMessageHasRecordedCost(pm)
		if hasCost {
			anyPreCutoffAsstHasCost = true
		}
		survivingCLI := surviving[idx]
		if len(legacyMsgIDs) > 0 && pm.SourceUUID != "" {
			baseID := openCodeMessageBaseID(pm.SourceUUID)
			_, inLeg := legacyMsgIDs[pm.SourceUUID]
			if !inLeg && baseID != pm.SourceUUID {
				_, inLeg = legacyMsgIDs[baseID]
			}
			survivingCLI = inLeg
		}
		if survivingCLI {
			survivingCLIAssts++
			if !hasCost {
				survivingCLIAsstsAllHaveCost = false
			} else {
				survivingCLIAsstsNoneHaveCost = false
			}
		} else if !surviving[idx] {
			if hasCost {
				hasMissingWithCost = true
			} else {
				hasMissingWithoutCost = true
			}
		}
	}
	maxDroppableUsers := max(priorUsers-survivingPreCutoffUsers, 0)
	remainingNonUserZero := max(priorTotal-len(projPrior)-priorUsers-survivingNonUserZero, 0)
	remParts := missingParts
	// Check trailing zero-token messages after the last projPrior row.
	lastIdx := len(projPrior) - 1
	lastIsAfterSessionTime := isAfterSessionTime(lastIdx)
	if !lastIsAfterSessionTime && priorSessionTimeMs > 0 && priorWatermarkMs > priorSessionTimeMs {
		if lastMs, ok := openCodeParseTimestampMillis(projPrior[lastIdx].Timestamp); ok && lastMs >= priorSessionTimeMs {
			lastIsAfterSessionTime = true
		}
	}
	lastPriorOrd := projPrior[lastIdx].Ordinal
	trailingTotal := max(priorTotal-(lastPriorOrd+1), 0)
	if trailingTotal > 0 && !lastIsAfterSessionTime && surviving[lastIdx] {
		survivingTrailing := 0
		lastTS := projPrior[lastIdx].Timestamp
		for _, cm := range candMessages {
			if !isPreCutoff(cm.Timestamp) {
				continue
			}
			if lastTS != "" && cm.Timestamp != "" && sessionTimeAfter(&cm.Timestamp, &lastTS) {
				survivingTrailing++
			}
		}
		trailingTotal = max(trailingTotal-survivingTrailing, 0)
	}
	consumeTrailing := func() (consumedAttached bool) {
		if trailingTotal <= 0 || lastIsAfterSessionTime || remParts <= 0 {
			return false
		}
		dropTrail := min(trailingTotal, remParts)
		extraNonUsers := min(max(dropTrail-1, 0), remainingNonUserZero)
		remainingNonUserZero -= extraNonUsers
		droppedTotal += dropTrail
		addUsers := min(dropTrail-extraNonUsers, maxDroppableUsers-droppedUsers)
		if addUsers > 0 {
			droppedUsers += addUsers
		}
		remParts -= dropTrail
		trailingTotal -= dropTrail
		return extraNonUsers > 0 && missingAttachedExcess > 0
	}
	// Compute minimum legacy parts for missing costed vs uncosted rows before
	// the surviving boundary so cost provenance only skips rows whose opposite
	// provenance can actually absorb missingParts.
	costedMinParts := 0
	uncostedMinParts := 0
	if hasMissingWithCost && hasMissingWithoutCost {
		simHidden := hiddenUserRows
		simNonUserZero := remainingNonUserZero
		simSkippedZeroGap := 0
		for i := range slices.Backward(projPrior) {
			if !isPreCutoff(projPrior[i].Timestamp) {
				continue
			}
			if isAfterSessionTime(i) {
				if projPrior[i].Role == string(parser.RoleAssistant) && i > 0 && projPrior[i].Ordinal == projPrior[i-1].Ordinal+1 {
					simSkippedZeroGap++
				}
				continue
			}
			if surviving[i] {
				break
			}
			prevOrd := -1
			if i > 0 {
				prevOrd = projPrior[i-1].Ordinal
			}
			gap := max(projPrior[i].Ordinal-prevOrd-1, 0)
			if gap > 1 && simSkippedZeroGap > 0 {
				borrowed := min(gap-1, simSkippedZeroGap)
				gap -= borrowed
				simSkippedZeroGap -= borrowed
			}
			useHidden := simHidden > 0 && asstHasContent && (gap == 0 || simNonUserZero >= gap)
			parts := openCodeMinLegacyPartsUsage(projPrior[i], gap, asstHasContent, allAsstStepStart, useHidden)
			if projPrior[i].Role == string(parser.RoleAssistant) && !projPrior[i].IsSystem && len(projPrior[i].TokenUsage) > 0 {
				if openCodeMessageHasRecordedCost(projPrior[i]) {
					costedMinParts += parts
				} else {
					uncostedMinParts += parts
				}
			}
			if useHidden {
				simHidden--
				simNonUserZero -= min(gap, simNonUserZero)
			} else {
				simNonUserZero -= min(max(gap-1, 0), simNonUserZero)
			}
		}
	}
	skipUncosted := hasMissingWithCost && hasMissingWithoutCost &&
		(((survivingCLIAssts > 0 && survivingCLIAsstsAllHaveCost) || (survivingCLIAssts == 0 && anyPreCutoffAsstHasCost)) &&
			(costedMinParts >= remParts || missingAttachedExcess > 0) ||
			(costedMinParts >= remParts && uncostedMinParts < remParts))
	skipCosted := hasMissingWithCost && hasMissingWithoutCost && !skipUncosted &&
		uncostedMinParts >= remParts && costedMinParts < remParts &&
		((survivingCLIAssts > 0 && survivingCLIAsstsNoneHaveCost) || (survivingCLIAssts > 0 && survivingCLIAsstsAllHaveCost))
	costDistinguishesCLIAndAPI := skipUncosted || skipCosted

	// Only consume trailing zero-token messages before the main loop when they
	// carry an :attached row (which only CLI emits). Non-attached trailing rows
	// may be an unanswered /api/session prompt (0 legacy parts) and are checked
	// after the main loop against any remaining parts.
	trailingHasAttached := trailingTotal > 1 && remainingNonUserZero > 0 && missingAttachedExcess > 0
	if trailingHasAttached && !lastIsAfterSessionTime {
		if consumeTrailing() && !costDistinguishesCLIAndAPI {
			return undone, droppedTotal, droppedUsers
		}
	}

	skippedZeroGapAPI := 0
	for i := len(projPrior) - 1; i >= 0 && remParts > 0; i-- {
		if !isPreCutoff(projPrior[i].Timestamp) {
			continue
		}
		if isAfterSessionTime(i) {
			if projPrior[i].Role == string(parser.RoleAssistant) && i > 0 && projPrior[i].Ordinal == projPrior[i-1].Ordinal+1 {
				skippedZeroGapAPI++
			}
			continue
		}
		if surviving[i] {
			break
		}
		isRegularAsst := projPrior[i].Role == string(parser.RoleAssistant) && !projPrior[i].IsSystem && len(projPrior[i].TokenUsage) > 0
		if isRegularAsst && ((skipUncosted && !openCodeMessageHasRecordedCost(projPrior[i])) ||
			(skipCosted && openCodeMessageHasRecordedCost(projPrior[i]))) {
			if i > 0 && projPrior[i].Ordinal == projPrior[i-1].Ordinal+1 {
				skippedZeroGapAPI++
			}
			continue
		}
		prevOrd := -1
		if i > 0 {
			prevOrd = projPrior[i-1].Ordinal
		}
		gap := max(projPrior[i].Ordinal-prevOrd-1, 0)
		if gap > 1 && skippedZeroGapAPI > 0 {
			borrowed := min(gap-1, skippedZeroGapAPI)
			gap -= borrowed
			skippedZeroGapAPI -= borrowed
		}
		useHiddenUser := hiddenUserRows > 0 && asstHasContent &&
			(gap == 0 || remainingNonUserZero >= gap)
		exParts := openCodeMinLegacyPartsUsage(projPrior[i], gap, asstHasContent, allAsstStepStart, useHiddenUser)
		// When partial CLI cost loss leaves both costed and uncosted missing
		// rows but neither alone covers missingParts, skip an uncosted
		// standalone assistant whose consumption would strand leftover parts
		// while an earlier costed row fits remParts cleanly.
		_, nextUndone := undone[i+1]
		nextIsContStep := i+1 < len(projPrior) && nextUndone && projPrior[i+1].Ordinal == projPrior[i].Ordinal+1
		if !costDistinguishesCLIAndAPI && hasMissingWithCost && hasMissingWithoutCost &&
			isRegularAsst && !openCodeMessageHasRecordedCost(projPrior[i]) &&
			len(projPrior[i].ToolCalls) == 0 && !projPrior[i].HasToolUse && exParts < remParts &&
			!nextIsContStep {
			earlierCostedExactFit := false
			nextFitsRemainder := false
			for j := i - 1; j >= 0; j-- {
				if !isPreCutoff(projPrior[j].Timestamp) || isAfterSessionTime(j) {
					continue
				}
				if surviving[j] {
					break
				}
				jPrevOrd := -1
				if j > 0 {
					jPrevOrd = projPrior[j-1].Ordinal
				}
				jGap := max(projPrior[j].Ordinal-jPrevOrd-1, 0)
				jUseHidden := hiddenUserRows > 0 && asstHasContent && (jGap == 0 || remainingNonUserZero >= jGap)
				jParts := openCodeMinLegacyPartsUsage(projPrior[j], jGap, asstHasContent, allAsstStepStart, jUseHidden)
				if jParts <= remParts-exParts {
					nextFitsRemainder = true
				}
				if projPrior[j].Role == string(parser.RoleAssistant) && !projPrior[j].IsSystem &&
					len(projPrior[j].TokenUsage) > 0 && openCodeMessageHasRecordedCost(projPrior[j]) &&
					jParts == remParts {
					earlierCostedExactFit = true
				}
				break
			}
			if earlierCostedExactFit && !nextFitsRemainder {
				if i > 0 && projPrior[i].Ordinal == projPrior[i-1].Ordinal+1 {
					skippedZeroGapAPI++
				}
				continue
			}
		}
		if exParts > remParts {
			break
		}
		if undone == nil {
			undone = make(map[int]struct{})
		}
		undone[i] = struct{}{}
		droppedTotal += 1 + gap
		var extraNonUsers int
		if useHiddenUser {
			hiddenUserRows--
			extraNonUsers = min(gap, remainingNonUserZero)
		} else {
			extraNonUsers = min(max(gap-1, 0), remainingNonUserZero)
		}
		remainingNonUserZero -= extraNonUsers
		consumedAttached := !useHiddenUser && extraNonUsers > 0 && missingAttachedExcess > 0
		gapUsers := gap - extraNonUsers
		addUsers := gapUsers
		if openCodeIsUserPrompt(projPrior[i]) {
			addUsers++
		}
		if remUsers := maxDroppableUsers - droppedUsers; addUsers > remUsers {
			addUsers = remUsers
		}
		if addUsers > 0 {
			droppedUsers += addUsers
		}
		remParts -= exParts
		if consumedAttached && !costDistinguishesCLIAndAPI {
			break
		}
	}
	if !trailingHasAttached && trailingTotal > 0 && !lastIsAfterSessionTime && remParts > 0 {
		consumeTrailing()
	}
	return undone, droppedTotal, droppedUsers
}

// reconcileOpenCodeCutoverRescue rescues pre-cutover rows lost during OpenCode
// v2 migration (dropped/corrupted legacy tables or loose_psylocke deleting
// /api/session rows) while keeping post-cutover v2 turns authoritative so
// streaming completions, separately synced prompts, and committed reverts
// behave normally. When a transition is lossless (zero rescued rows), it
// advances SourceVersion to currentSV so future reverts are never resurrected.
func reconcileOpenCodeCutoverRescue(
	ctx context.Context,
	candidate Candidate,
	prior *PriorSession,
	options ContentOptions,
	result HistoryResult,
	currentSV string,
	storedHash string,
	preservePrior func() (HistoryResult, error),
) (HistoryResult, error) {
	priorBase, storedCutoffMs, storedRescuedTotal, storedRescuedUsers, storedPreTotal, storedPreUsers, storedBuckets, hasStoredRescue := parseOpenCodeRescuedSourceVersion(prior.Session.SourceVersion)
	legacyBase, storedLegacyCutoffMs, storedLegacyTotal, storedLegacyUsers, hasStoredLegacy := parseOpenCodeLegacySourceVersion(prior.Session.SourceVersion)
	apiBase, storedAPIBuckets, storedAPIHashes, hasStoredAPI := parseOpenCodeAPISourceVersion(prior.Session.SourceVersion)
	if hasStoredLegacy {
		priorBase = legacyBase
	} else if hasStoredAPI {
		priorBase = apiBase
	} else if !hasStoredRescue {
		priorBase = prior.Session.SourceVersion
	}

	cutoffMs := storedCutoffMs
	hasCutoff := hasStoredRescue
	if !hasCutoff && hasStoredLegacy {
		cutoffMs = storedLegacyCutoffMs
		hasCutoff = true
	}
	if !hasCutoff {
		cutoffMs, hasCutoff = openCodeInitialCutoffMillis(prior)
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

	// If retained legacy tables on disk still carry turns newer than the prior
	// archive cutoff (such as a late legacy /review appended before migration),
	// extend the saved cutoff to cover those legacy rows so dropping legacy
	// tables on a subsequent sync does not lose them.
	savedCutoffMs := effectiveCutoffMs
	if candidate.Parsed.Session.OpenCodeHasLegacyRows && !candidate.Parsed.Session.OpenCodeMaxLegacyAt.IsZero() {
		legacyCutoffMs := candidate.Parsed.Session.OpenCodeMaxLegacyAt.UnixMilli()
		if !candidate.Parsed.Session.OpenCodeRevertAt.IsZero() {
			revertCap := candidate.Parsed.Session.OpenCodeRevertAt.UnixMilli() - 1
			if revertCap < legacyCutoffMs {
				legacyCutoffMs = revertCap
			}
		}
		if !hasCutoff || legacyCutoffMs > savedCutoffMs {
			savedCutoffMs = legacyCutoffMs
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

	rescueMatchingIDsOnly := false
	rescueAPIAndMatchingIDs := false
	pre295MissingLegacyParts := 0
	inMigrationWithLegacy := currentSV == opencode.SourceVersionV2V1 ||
		(currentSV == opencode.SourceVersionV2 && candidate.Parsed.Session.OpenCodeHasLegacyRows) ||
		(currentSV == opencode.SourceVersionV1 && candidate.Parsed.Session.OpenCodeHasSessionV2Table)
	apiPreservingV2NoLegacy := currentSV == opencode.SourceVersionV2 &&
		candidate.Parsed.Session.OpenCodeHasLegacyTables &&
		!candidate.Parsed.Session.OpenCodeHasLegacyRows &&
		candidate.Parsed.Session.MalformedLines == 0
	if !hasStoredRescue && !hasStoredLegacy {
		switch {
		case apiPreservingV2NoLegacy:
			// Legacy v1 tables are still present on disk and hold zero message
			// rows for this session. OpenCode's loose_psylocke only wipes
			// session_message for sessions that have legacy message rows, and
			// never deletes rows from the legacy message table. Any missing
			// pre-cutoff message was therefore removed by a pre-migration CLI
			// undo or a committed API revert; protect only degraded matching
			// IDs.
			rescueMatchingIDsOnly = true
		case inMigrationWithLegacy:
			switch {
			case priorBase == opencode.SourceVersionV1:
				rescueMatchingIDsOnly = true
			case priorBase == opencode.SourceVersionV1Mixed:
				// Do not infer an API deletion from session.time_updated
				// advancing alone: OpenCode's unrevert (undo followed by redo)
				// advances session.time_updated without changing legacy
				// title/directory or deleting messages, producing the same
				// post-migration state as an offline sole-API revert followed
				// by loose_psylocke. Preserve archived API history instead of
				// risking silent data loss.
				if len(storedAPIHashes) > 0 {
					rescueAPIAndMatchingIDs = true
				}
			case prior.Session.SourceVersion == "":
				pre295MissingLegacyParts = openCodeMissingPreCutoffLegacyParts(candidate, storedHash, cutoffMs, true)
				if pre295MissingLegacyParts > 0 {
					watermarkMs := cutoffMs
					if stats, ok := opencode.ParseOpenCodeChildDigest(storedHash); ok && stats.WatermarkMs > 0 {
						watermarkMs = stats.WatermarkMs
					}
					pre295MissingLegacyParts = max(pre295MissingLegacyParts-openCodeSurvivingLostLegacyParts(candidate.Parsed.Session, prior.Messages, isPreCutoff, options.ArchiveContent.UsageOnly(), watermarkMs), 0)
				}
			}
		case currentSV == opencode.SourceVersionV2 && priorBase == opencode.SourceVersionV1Mixed && len(storedAPIHashes) > 0:
			// Even after legacy tables are dropped, if any archived
			// /api/session message survived in session_message then
			// loose_psylocke did not wipe this session's API rows. When the
			// prior archive also had zero legacy parts (pure API session), any
			// missing message is a committed API revert.
			hasLegacyParts, isChildDigest := opencode.OpenCodeChildDigestHasLegacyParts(storedHash)
			if isChildDigest && !hasLegacyParts && openCodeAnyStoredAPISurvives(candidate.Messages, storedAPIHashes) {
				rescueMatchingIDsOnly = true
			}
		}
	}

	var priorStartMs int64
	if prior.Session.StartedAt != nil {
		if ms, ok := openCodeParseTimestampMillis(*prior.Session.StartedAt); ok {
			priorStartMs = ms
		}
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
		// Candidate compaction boundaries with zero tokens are absent from
		// projCandidate, so track them to recognize when a rescued legacy
		// summary boundary replaces a v2 boundary already counted in candTotal.
		type candBoundaryEntry struct {
			tsMs int64
			used bool
		}
		var candBoundaries []candBoundaryEntry
		for _, cm := range candidate.Messages {
			if !cm.IsCompactBoundary || !isPreCutoff(cm.Timestamp) {
				continue
			}
			id := openCodeMessageStorageIdentity(cm)
			if len(candByID[id]) > 0 {
				continue
			}
			tsMs, _ := openCodeParseTimestampMillis(cm.Timestamp)
			candBoundaries = append(candBoundaries, candBoundaryEntry{tsMs: tsMs})
		}
		matchCandBoundary := func(pm db.Message) bool {
			if !pm.IsCompactBoundary && (pm.Role != string(parser.RoleAssistant) || !pm.IsSystem) {
				return false
			}
			pmMs, hasPmMs := openCodeParseTimestampMillis(pm.Timestamp)
			bestIdx := -1
			for i := range candBoundaries {
				if candBoundaries[i].used {
					continue
				}
				if hasPmMs && candBoundaries[i].tsMs > 0 && candBoundaries[i].tsMs > pmMs {
					continue
				}
				bestIdx = i
			}
			if bestIdx >= 0 {
				candBoundaries[bestIdx].used = true
				return true
			}
			return false
		}

		suppressedCandUUID := make(map[string]struct{})
		suppressedCandOrdRole := make(map[openCodeMessageIdentity]struct{})
		var candMsgUUIDs map[string]struct{}
		var legacyMsgIDs map[string]struct{}
		if rescueMatchingIDsOnly || rescueAPIAndMatchingIDs || pre295MissingLegacyParts > 0 {
			candMsgUUIDs = make(map[string]struct{}, len(candidate.Messages))
			for _, cm := range candidate.Messages {
				if cm.SourceUUID != "" {
					candMsgUUIDs[cm.SourceUUID] = struct{}{}
				}
			}
			legacyMsgIDs = candidate.Parsed.Session.OpenCodeLegacyMessageIDs
		}
		var undoneUsageIdx map[int]struct{}
		var undoneDroppedTotal, undoneDroppedUsers int
		if pre295MissingLegacyParts > 0 {
			survivingUsage := make([]bool, len(projPrior))
			for idx, pm := range projPrior {
				id := openCodeMessageStorageIdentity(pm)
				if len(candByID[id]) > 0 {
					survivingUsage[idx] = true
					continue
				}
				if pm.SourceUUID != "" {
					baseID := openCodeMessageBaseID(pm.SourceUUID)
					_, inCand := candMsgUUIDs[pm.SourceUUID]
					if !inCand && baseID != pm.SourceUUID {
						_, inCand = candMsgUUIDs[baseID]
					}
					_, inLeg := legacyMsgIDs[pm.SourceUUID]
					if !inLeg && baseID != pm.SourceUUID {
						_, inLeg = legacyMsgIDs[baseID]
					}
					survivingUsage[idx] = inCand || inLeg
				}
			}
			candProjOrd := make(map[int]struct{}, len(projCandidate))
			for _, cm := range projCandidate {
				candProjOrd[cm.Ordinal] = struct{}{}
			}
			survivingNonUserZero := 0
			survivingPreCutoffUsers := 0
			survivingAttached := 0
			for _, cm := range candidate.Messages {
				if !isPreCutoff(cm.Timestamp) {
					continue
				}
				if strings.HasSuffix(cm.SourceUUID, ":attached") {
					survivingAttached++
				}
				if openCodeIsUserPrompt(cm) {
					survivingPreCutoffUsers++
				}
				if _, inProj := candProjOrd[cm.Ordinal]; inProj {
					continue
				}
				if !openCodeIsUserPrompt(cm) {
					survivingNonUserZero++
				}
			}
			priorDigestStats, _ := opencode.ParseOpenCodeChildDigest(storedHash)
			stepWatermarkMs := priorDigestStats.WatermarkMs
			if stepWatermarkMs <= 0 {
				stepWatermarkMs = cutoffMs
			}
			asstHasContent, allAsstStepStart := openCodePreCutoffAsstShape(candidate.Parsed.Session, stepWatermarkMs)
			undoneUsageIdx, undoneDroppedTotal, undoneDroppedUsers = openCodeUndonePre295UsageIndices(
				projPrior, prior.Session.MessageCount, prior.Session.UserMessageCount,
				survivingPreCutoffUsers, survivingNonUserZero, survivingAttached,
				survivingUsage, legacyMsgIDs, isPreCutoff, candidate.Messages, pre295MissingLegacyParts,
				priorDigestStats.TotalMsgs,
				priorDigestStats.SessionTimeMs, priorDigestStats.WatermarkMs,
				asstHasContent, allAsstStepStart,
			)
		}
		var rescuedPrior []db.Message
		var netNewPriorIdx []int
		var droppedPostCutoffPriorIdx []int
		replacedCount := 0
		rescuedDroppedByRevert := 0
		revertedIDs := candidate.Parsed.Session.OpenCodeRevertedIDs
		for idx, pm := range projPrior {
			if _, isUndone := undoneUsageIdx[idx]; isUndone {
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
			if covered {
				continue
			}
			if isPreCutoff(pm.Timestamp) {
				if rescueMatchingIDsOnly || rescueAPIAndMatchingIDs {
					inCandProj := len(candByID[id]) > 0
					inCandMsgs := false
					inLegacy := false
					if pm.SourceUUID != "" {
						baseID := openCodeMessageBaseID(pm.SourceUUID)
						_, inCandMsgs = candMsgUUIDs[pm.SourceUUID]
						if !inCandMsgs && baseID != pm.SourceUUID {
							_, inCandMsgs = candMsgUUIDs[baseID]
						}
						if legacyMsgIDs != nil {
							_, inLegacy = legacyMsgIDs[pm.SourceUUID]
							if !inLegacy && baseID != pm.SourceUUID {
								_, inLegacy = legacyMsgIDs[baseID]
							}
						}
					}
					isAPI := rescueAPIAndMatchingIDs && hasOpenCodeAPIHash(storedAPIHashes, pm.SourceUUID)
					matchedBoundary := !inCandProj && matchCandBoundary(pm)
					if !inCandProj && !inCandMsgs && !inLegacy && !matchedBoundary && !isAPI {
						continue
					}
					rescuedPrior = append(rescuedPrior, pm)
					if inCandProj || inCandMsgs || matchedBoundary {
						replacedCount++
					} else {
						netNewPriorIdx = append(netNewPriorIdx, idx)
					}
					if pm.SourceUUID != "" {
						suppressedCandUUID[pm.SourceUUID] = struct{}{}
					} else {
						suppressedCandOrdRole[openCodeMessageIdentity{ordinal: pm.Ordinal, role: pm.Role}] = struct{}{}
					}
					continue
				}
				rescuedPrior = append(rescuedPrior, pm)
				if len(candByID[id]) > 0 || matchCandBoundary(pm) {
					replacedCount++
				} else {
					netNewPriorIdx = append(netNewPriorIdx, idx)
				}
				if pm.SourceUUID != "" {
					suppressedCandUUID[pm.SourceUUID] = struct{}{}
				} else {
					suppressedCandOrdRole[openCodeMessageIdentity{ordinal: pm.Ordinal, role: pm.Role}] = struct{}{}
				}
				continue
			}
			if revertedIntoCutoff {
				if ms, ok := openCodeParseTimestampMillis(pm.Timestamp); ok && ms <= cutoffMs {
					if _, isRevertedCLI := revertedIDs[pm.SourceUUID]; !isRevertedCLI {
						if hasStoredRescue {
							rescuedDroppedByRevert++
						} else if len(candByID[id]) == 0 {
							droppedPostCutoffPriorIdx = append(droppedPostCutoffPriorIdx, idx)
						}
					}
				}
			}
		}

		candTotal := candidate.Session.MessageCount
		candUsers := candidate.Session.UserMessageCount
		if candTotal == 0 && len(candidate.Messages) > 0 {
			candTotal, candUsers = countOpenCodeMessagesAtOrBefore(candidate.Messages, nil)
		}
		crossingV1ToV2 := (currentSV == opencode.SourceVersionV2 || currentSV == opencode.SourceVersionV2V1) &&
			priorBase != opencode.SourceVersionV2 && priorBase != opencode.SourceVersionV2V1
		pre295Prior := prior.Session.SourceVersion == "" && !hasStoredRescue && !hasStoredLegacy
		migrationNotices := candidate.Parsed.Session.OpenCodeMigrationNoticeIDs
		if len(migrationNotices) > 0 && len(storedAPIHashes) > 0 {
			filtered := make(map[string]struct{}, len(migrationNotices))
			for id := range migrationNotices {
				if !hasOpenCodeAPIHash(storedAPIHashes, id) {
					filtered[id] = struct{}{}
				}
			}
			migrationNotices = filtered
		}
		subtaskPrompts := candidate.Parsed.Session.OpenCodeSubtaskPromptIDs
		prefixTotal, prefixUsers := 0, 0
		rawPrefixTotal := 0
		savedPrefixTotal, savedPrefixUsers := 0, 0
		for _, cm := range candidate.Messages {
			if savedCutoffMs <= 0 || cm.Timestamp == "" {
				if !revertedIntoCutoff || cm.Timestamp != "" {
					savedPrefixTotal++
					if openCodeIsUserPrompt(cm) {
						savedPrefixUsers++
					}
				}
			} else if ms, ok := openCodeParseTimestampMillis(cm.Timestamp); ok && ms <= savedCutoffMs {
				savedPrefixTotal++
				if openCodeIsUserPrompt(cm) {
					savedPrefixUsers++
				}
			}
			if !isPreCutoff(cm.Timestamp) {
				continue
			}
			rawPrefixTotal++
			if crossingV1ToV2 && cm.SourceUUID != "" {
				if _, isNotice := migrationNotices[cm.SourceUUID]; isNotice {
					continue
				}
			}
			if pre295Prior && cm.SourceUUID != "" {
				if _, isSubtask := subtaskPrompts[cm.SourceUUID]; isSubtask {
					continue
				}
			}
			prefixTotal++
			if openCodeIsUserPrompt(cm) {
				prefixUsers++
			}
		}

		var rescuedTotal, rescuedUsers int
		var nextBuckets []openCodeRescuedBucket
		recoverZeroPartLegacyUsers := func(fullWipe bool) {
			if fullWipe || len(candidate.Parsed.Session.OpenCodeLegacyZeroPartUsers) == 0 {
				return
			}
			basePriorTotal := prior.Session.MessageCount
			basePriorUsers := prior.Session.UserMessageCount
			if hasStoredLegacy {
				basePriorTotal = storedLegacyTotal
				basePriorUsers = storedLegacyUsers
			}
			capAdd := min(
				max(basePriorTotal-prefixTotal-rescuedTotal, 0),
				max(basePriorUsers-prefixUsers-rescuedUsers, 0),
			)
			if capAdd <= 0 {
				return
			}
			for _, u := range candidate.Parsed.Session.OpenCodeLegacyZeroPartUsers {
				if capAdd <= 0 {
					break
				}
				if hasCutoff && u.TimeCreatedMs > effectiveCutoffMs {
					continue
				}
				if _, isRev := revertedIDs[u.MessageID]; isRev {
					continue
				}
				if _, inCand := candMsgUUIDs[u.MessageID]; inCand {
					continue
				}
				rescuedTotal++
				rescuedUsers++
				nextBuckets = append(nextBuckets, openCodeRescuedBucket{
					tsMs:  u.TimeCreatedMs,
					total: 1,
					users: 1,
				})
				capAdd--
			}
			slices.SortFunc(nextBuckets, func(a, b openCodeRescuedBucket) int {
				return cmp.Compare(a.tsMs, b.tsMs)
			})
		}
		if rescueAPIAndMatchingIDs {
			for _, idx := range netNewPriorIdx {
				if idx < 0 || idx >= len(projPrior) {
					continue
				}
				pm := projPrior[idx]
				tsMs := effectiveCutoffMs
				if ms, ok := openCodeParseTimestampMillis(pm.Timestamp); ok {
					tsMs = ms
				}
				usr := 0
				if openCodeIsUserPrompt(pm) {
					usr = 1
				}
				rescuedTotal++
				rescuedUsers += usr
				nextBuckets = append(nextBuckets, openCodeRescuedBucket{tsMs: tsMs, total: 1, users: usr})
			}
			fullWipe := revertedIntoCutoff && priorStartMs > 0 && effectiveCutoffMs < priorStartMs
			if !fullWipe && len(storedAPIBuckets) > 0 {
				candProjOrds := make(map[int]struct{}, len(projCandidate))
				for _, cm := range projCandidate {
					candProjOrds[cm.Ordinal] = struct{}{}
				}
				survivingZeroTot, survivingZeroUsr := 0, 0
				for _, cm := range candidate.Messages {
					if _, inProj := candProjOrds[cm.Ordinal]; inProj {
						continue
					}
					if !hasOpenCodeAPIHash(storedAPIHashes, cm.SourceUUID) {
						continue
					}
					if revertedIntoCutoff && !isPreCutoff(cm.Timestamp) {
						continue
					}
					survivingZeroTot++
					if openCodeIsUserPrompt(cm) {
						survivingZeroUsr++
					}
				}
				for _, b := range storedAPIBuckets {
					if revertedIntoCutoff && b.tsMs > effectiveCutoffMs {
						continue
					}
					tot, usr := b.total, b.users
					if survivingZeroTot > 0 {
						sub := min(tot, survivingZeroTot)
						tot -= sub
						survivingZeroTot -= sub
					}
					if survivingZeroUsr > 0 {
						sub := min(usr, survivingZeroUsr)
						usr -= sub
						survivingZeroUsr -= sub
					}
					usr = min(usr, tot)
					if tot <= 0 && usr <= 0 {
						continue
					}
					rescuedTotal += tot
					rescuedUsers += usr
					nextBuckets = append(nextBuckets, openCodeRescuedBucket{tsMs: b.tsMs, total: tot, users: usr})
				}
			}
			recoverZeroPartLegacyUsers(fullWipe)
		} else if rescueMatchingIDsOnly {
			rescuedTotal = len(netNewPriorIdx)
			for _, idx := range netNewPriorIdx {
				if idx >= 0 && idx < len(projPrior) && openCodeIsUserPrompt(projPrior[idx]) {
					rescuedUsers++
				}
			}
			if rescuedTotal > 0 {
				nextBuckets = buildOpenCodeRescuedBucketsWithAnchors(
					projPrior, candidate.Messages, netNewPriorIdx, nil, 0, 0, nil,
					rescuedTotal, rescuedUsers, priorStartMs, effectiveCutoffMs,
					crossingV1ToV2, migrationNotices, pre295Prior, subtaskPrompts,
				)
			}
			fullWipe := revertedIntoCutoff && priorStartMs > 0 && effectiveCutoffMs < priorStartMs
			recoverZeroPartLegacyUsers(fullWipe)
		} else if hasStoredRescue {
			if revertedIntoCutoff {
				fullWipe := priorStartMs > 0 && effectiveCutoffMs < priorStartMs
				switch {
				case fullWipe:
					rescuedTotal = 0
					rescuedUsers = 0
				case len(storedBuckets) > 0:
					for _, b := range storedBuckets {
						if b.tsMs <= effectiveCutoffMs {
							nextBuckets = append(nextBuckets, b)
							rescuedTotal += b.total
							rescuedUsers += b.users
						}
					}
				case rescuedDroppedByRevert == 0:
					// The revert only touched CLI/v2 rows, not any rescued
					// pre-cutoff API rows, so keep the rescued counts intact.
					rescuedTotal = storedRescuedTotal
					rescuedUsers = storedRescuedUsers
				case len(rescuedPrior) == 0:
					rescuedTotal = 0
					rescuedUsers = 0
				default:
					kept := len(rescuedPrior)
					rescuedUsers = storedRescuedUsers * kept / (kept + rescuedDroppedByRevert)
					droppedUsers := storedRescuedUsers - rescuedUsers
					rescuedTotal = max(storedRescuedTotal-(rescuedDroppedByRevert+droppedUsers), kept)
				}
				netNewRescued := max(len(rescuedPrior)-replacedCount, 0)
				if rescuedTotal < netNewRescued {
					rescuedTotal = netNewRescued
				}
			} else {
				// Recompute rescued counts from the saved pre-cutoff total so
				// newly dropped legacy rows (e.g. a late /review after legacy
				// tables drop) are added and restored parts are not double-counted.
				rescuedTotal = max(storedPreTotal-prefixTotal, 0)
				rescuedUsers = max(storedPreUsers-prefixUsers, 0)
				netNewRescued := max(len(rescuedPrior)-replacedCount, 0)
				if rescuedTotal < netNewRescued {
					rescuedTotal = netNewRescued
				}
				switch {
				case rescuedTotal == storedRescuedTotal && rescuedUsers == storedRescuedUsers:
					nextBuckets = storedBuckets
				case rescuedTotal > storedRescuedTotal:
					nextBuckets = append(nextBuckets, storedBuckets...)
					nextBuckets = append(nextBuckets, openCodeRescuedBucket{
						tsMs:  effectiveCutoffMs,
						total: rescuedTotal - storedRescuedTotal,
						users: max(rescuedUsers-storedRescuedUsers, 0),
					})
				case rescuedTotal > 0:
					nextBuckets = buildOpenCodeRescuedBucketsWithAnchors(
						projPrior, candidate.Messages, netNewPriorIdx, nil, 0, 0, nil,
						rescuedTotal, rescuedUsers, priorStartMs, effectiveCutoffMs,
						crossingV1ToV2, migrationNotices, pre295Prior, subtaskPrompts,
					)
				}
			}
		} else {
			basePriorTotal := prior.Session.MessageCount
			basePriorUsers := prior.Session.UserMessageCount
			if hasStoredLegacy {
				basePriorTotal = storedLegacyTotal
				basePriorUsers = storedLegacyUsers
			}
			revertedMsgs := candidate.Parsed.Session.OpenCodeRevertedMessages
			revertedUsers := candidate.Parsed.Session.OpenCodeRevertedUsers
			if pre295Prior {
				revertedMsgs = max(revertedMsgs-candidate.Parsed.Session.OpenCodeRevertedSubtaskMsgs, 0)
				revertedUsers = max(revertedUsers-candidate.Parsed.Session.OpenCodeRevertedSubtaskUsers, 0)
			}
			rescuedTotal = max(basePriorTotal-prefixTotal-revertedMsgs-undoneDroppedTotal, 0)
			rescuedUsers = max(basePriorUsers-prefixUsers-revertedUsers-undoneDroppedUsers, 0)
			netNewRescued := max(len(rescuedPrior)-replacedCount, 0)
			if rescuedTotal < netNewRescued {
				rescuedTotal = netNewRescued
			}
			if revertedIntoCutoff {
				fullWipe := priorStartMs > 0 && effectiveCutoffMs < priorStartMs
				if fullWipe {
					rescuedTotal = 0
					rescuedUsers = 0
				} else if rescuedTotal > 0 {
					allMissing := make([]int, 0, len(netNewPriorIdx)+len(droppedPostCutoffPriorIdx))
					allMissing = append(allMissing, netNewPriorIdx...)
					allMissing = append(allMissing, droppedPostCutoffPriorIdx...)
					slices.Sort(allMissing)
					var revertAtMs int64
					if !candidate.Parsed.Session.OpenCodeRevertAt.IsZero() {
						revertAtMs = candidate.Parsed.Session.OpenCodeRevertAt.UnixMilli()
					}
					allBuckets := buildOpenCodeRescuedBucketsWithAnchors(
						projPrior, candidate.Messages, allMissing,
						revertedIDs, revertedMsgs, revertAtMs, storedAPIBuckets,
						rescuedTotal, rescuedUsers, priorStartMs, cutoffMs,
						crossingV1ToV2, migrationNotices, pre295Prior, subtaskPrompts,
					)
					rescuedTotal = 0
					rescuedUsers = 0
					for _, b := range allBuckets {
						if b.tsMs <= effectiveCutoffMs {
							nextBuckets = append(nextBuckets, b)
							rescuedTotal += b.total
							rescuedUsers += b.users
						}
					}
					if rescuedTotal < netNewRescued {
						rescuedTotal = netNewRescued
					}
				}
			} else if rescuedTotal > 0 {
				nextBuckets = buildOpenCodeRescuedBucketsWithAnchors(
					projPrior, candidate.Messages, netNewPriorIdx, nil, 0, 0, storedAPIBuckets,
					rescuedTotal, rescuedUsers, priorStartMs, effectiveCutoffMs,
					crossingV1ToV2, migrationNotices, pre295Prior, subtaskPrompts,
				)
			}
		}

		if len(rescuedPrior) == 0 && rescuedTotal == 0 && rescuedUsers == 0 {
			result.Candidate.Session.SourceVersion = formatOpenCodeLosslessSourceVersion(candidate, currentSV)
			return result, ctx.Err()
		}

		hasDroppedPostCutoff := revertedIntoCutoff
		if !hasDroppedPostCutoff && hasStoredLegacy &&
			prior.Session.MessageCount > storedLegacyTotal &&
			(candTotal-rawPrefixTotal) < (prior.Session.MessageCount-storedLegacyTotal) {
			hasDroppedPostCutoff = true
		}
		if !hasDroppedPostCutoff {
			for _, pm := range projPrior {
				if isPreCutoff(pm.Timestamp) {
					continue
				}
				id := openCodeMessageStorageIdentity(pm)
				if len(candByID[id]) == 0 {
					hasDroppedPostCutoff = true
					break
				}
			}
		}

		if !hasStoredRescue && currentSV == opencode.SourceVersionV2 && !hasDroppedPostCutoff &&
			!rescueMatchingIDsOnly && !rescueAPIAndMatchingIDs && pre295MissingLegacyParts == 0 {
			hasNewOrEnriched := candTotal > rawPrefixTotal ||
				hasUnmatchedOpenCodeUsageMessage(projCandidate, projPrior) ||
				hasOpenCodeUsageOnlyEnrichment(projCandidate, projPrior)
			if !hasNewOrEnriched {
				return preservePrior()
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
		merged := interleaveOpenCodeMessagesByTime(rescuedPrior, keptCandidate)
		for i := range merged {
			merged[i].Ordinal = i
		}
		candidate.Messages = merged
		candidate.Session.MessageCount = candTotal + rescuedTotal
		candidate.Session.UserMessageCount = candUsers + rescuedUsers
		candidate.Parsed.Session.CountsAuthoritative = true
		candidate.Session.StartedAt = earlierSessionTime(prior.Session.StartedAt, candidate.Session.StartedAt)
		if hasCutoff && effectiveCutoffMs > 0 {
			rescuedEnd := time.UnixMilli(effectiveCutoffMs).UTC().Format(time.RFC3339Nano)
			candidate.Session.EndedAt = laterSessionTime(candidate.Session.EndedAt, &rescuedEnd)
		}
		candidate.Session.SourceVersion = formatOpenCodeRescuedSourceVersion(
			currentSV, savedCutoffMs, rescuedTotal, rescuedUsers,
			savedPrefixTotal+rescuedTotal, savedPrefixUsers+rescuedUsers, nextBuckets,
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
		result.Candidate.Session.SourceVersion = formatOpenCodeLosslessSourceVersion(candidate, currentSV)
		return result, ctx.Err()
	}
	if pre295MissingLegacyParts > 0 {
		priorDigestStats, _ := opencode.ParseOpenCodeChildDigest(storedHash)
		stepWatermarkMs := priorDigestStats.WatermarkMs
		if stepWatermarkMs <= 0 {
			stepWatermarkMs = cutoffMs
		}
		_, allAsstStepStart := openCodePreCutoffAsstShape(candidate.Parsed.Session, stepWatermarkMs)
		undoneFull := openCodeUndonePre295FullIndices(
			candidate.Messages, preCutoffPrior, candidate.Parsed.Session.OpenCodeLegacyMessageIDs,
			pre295MissingLegacyParts, priorDigestStats.TotalMsgs,
			priorDigestStats.SessionTimeMs, priorDigestStats.WatermarkMs,
			allAsstStepStart,
		)
		if len(undoneFull) > 0 {
			filtered := make([]db.Message, 0, len(preCutoffPrior)-len(undoneFull))
			for i, sm := range preCutoffPrior {
				if _, skip := undoneFull[i]; !skip {
					filtered = append(filtered, sm)
				}
			}
			preCutoffPrior = filtered
			if len(preCutoffPrior) == 0 {
				result.Candidate.Session.SourceVersion = formatOpenCodeLosslessSourceVersion(candidate, currentSV)
				return result, ctx.Err()
			}
		}
	}
	var allowedAPIHashes map[string]struct{}
	if rescueAPIAndMatchingIDs {
		allowedAPIHashes = storedAPIHashes
	}
	merged, rescuedTotal, rescuedUsers, rescuedEnd := mergeOpenCodeMixedFullMessages(
		candidate.Messages, preCutoffPrior, rescueMatchingIDsOnly || rescueAPIAndMatchingIDs,
		candidate.Parsed.Session.OpenCodeLegacyMessageIDs, allowedAPIHashes,
	)
	if rescuedTotal == 0 {
		result.Candidate.Session.SourceVersion = formatOpenCodeLosslessSourceVersion(candidate, currentSV)
		return result, ctx.Err()
	}
	if rescueMatchingIDsOnly || rescueAPIAndMatchingIDs {
		rescuedTotal = max(len(merged)-len(candidate.Messages), 0)
		_, candUsers := countOpenCodeMessagesAtOrBefore(candidate.Messages, nil)
		_, mergedUsers := countOpenCodeMessagesAtOrBefore(merged, nil)
		rescuedUsers = max(mergedUsers-candUsers, 0)
	}
	hasDroppedPostCutoff := revertedIntoCutoff
	if !hasDroppedPostCutoff && len(preCutoffPrior) < len(prior.Messages) {
		candUUIDs := make(map[string]struct{}, len(candidate.Messages))
		candOrdRoles := make(map[openCodeMessageIdentity]struct{}, len(candidate.Messages))
		for _, cm := range candidate.Messages {
			if cm.SourceUUID != "" {
				candUUIDs[cm.SourceUUID] = struct{}{}
			} else {
				candOrdRoles[openCodeMessageIdentity{ordinal: cm.Ordinal, role: cm.Role}] = struct{}{}
			}
		}
		for _, pm := range prior.Messages {
			if isPreCutoff(pm.Timestamp) {
				continue
			}
			if pm.SourceUUID != "" {
				if _, ok := candUUIDs[pm.SourceUUID]; !ok {
					hasDroppedPostCutoff = true
					break
				}
			} else if _, ok := candOrdRoles[openCodeMessageIdentity{ordinal: pm.Ordinal, role: pm.Role}]; !ok {
				hasDroppedPostCutoff = true
				break
			}
		}
	}
	if !hasStoredRescue && currentSV == opencode.SourceVersionV2 && !hasDroppedPostCutoff &&
		!rescueMatchingIDsOnly && !rescueAPIAndMatchingIDs && pre295MissingLegacyParts == 0 &&
		!openCodeFullCandidateHasNewOrEnriched(candidate.Messages, prior.Messages) {
		return preservePrior()
	}
	merged, _ = ApplyBlockedResultCategories(merged, options.BlockedResultCategories)
	for i := range merged {
		merged[i].Ordinal = i
	}
	savedPreTotal, savedPreUsers := 0, 0
	for _, mm := range merged {
		if savedCutoffMs <= 0 || mm.Timestamp == "" {
			if !revertedIntoCutoff || mm.Timestamp != "" {
				savedPreTotal++
				if openCodeIsUserPrompt(mm) {
					savedPreUsers++
				}
			}
		} else if ms, ok := openCodeParseTimestampMillis(mm.Timestamp); ok && ms <= savedCutoffMs {
			savedPreTotal++
			if openCodeIsUserPrompt(mm) {
				savedPreUsers++
			}
		}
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
	candidate.Session.SourceVersion = formatOpenCodeRescuedSourceVersion(
		currentSV, savedCutoffMs, rescuedTotal, rescuedUsers, savedPreTotal, savedPreUsers, nil,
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

// buildOpenCodeRescuedBucketsWithAnchors records per-message rescued total and
// user-prompt counts using preserved original transcript ordinals in projPrior
// and surviving candidate anchor shifts so later partial reverts drop the exact
// rescued prompts, unanswered API prompts, and multi-step replies.
func buildOpenCodeRescuedBucketsWithAnchors(
	projPrior []db.Message,
	candidateMsgs []db.Message,
	netNewPriorIdx []int,
	revertedIDs map[string]struct{},
	revertedMsgs int,
	revertAtMs int64,
	storedAPIBuckets []openCodeRescuedBucket,
	rescuedTotal, rescuedUsers int,
	startMs, fallbackCutoffMs int64,
	crossingV1ToV2 bool,
	migrationNotices map[string]struct{},
	pre295Prior bool,
	subtaskPrompts map[string]struct{},
) []openCodeRescuedBucket {
	if rescuedTotal <= 0 && rescuedUsers <= 0 {
		return nil
	}
	buckets := make([]openCodeRescuedBucket, 0, len(netNewPriorIdx)+len(storedAPIBuckets)+2)
	gaps := make([]int, 0, len(netNewPriorIdx))
	bucketedByPriorIdx := make(map[int]int, len(netNewPriorIdx))
	for _, idx := range netNewPriorIdx {
		if idx < 0 || idx >= len(projPrior) {
			continue
		}
		pm := projPrior[idx]
		tsMs := fallbackCutoffMs
		if ms, ok := openCodeParseTimestampMillis(pm.Timestamp); ok {
			tsMs = ms
		}
		prevOrd := -1
		if idx > 0 {
			prevOrd = projPrior[idx-1].Ordinal
		}
		gaps = append(gaps, max(pm.Ordinal-prevOrd-1, 0))
		buckets = append(buckets, openCodeRescuedBucket{tsMs: tsMs, total: 1})
		bucketedByPriorIdx[idx] = len(buckets) - 1
	}
	remTotal := max(rescuedTotal-len(buckets), 0)
	remUsers := rescuedUsers
	for _, ab := range storedAPIBuckets {
		if remTotal <= 0 && remUsers <= 0 {
			break
		}
		addTot := min(ab.total, remTotal)
		addUsr := min(ab.users, addTot, remUsers)
		if addTot == 0 && addUsr == 0 {
			continue
		}
		buckets = append(buckets, openCodeRescuedBucket{
			tsMs:  ab.tsMs,
			total: addTot,
			users: addUsr,
		})
		remTotal -= addTot
		remUsers -= addUsr
	}
	for i, gap := range gaps {
		if gap <= 0 || remTotal <= 0 {
			continue
		}
		addTot := min(gap, remTotal)
		buckets[i].total += addTot
		remTotal -= addTot
		if remUsers > 0 {
			addUsr := min(addTot, remUsers, 1)
			buckets[i].users += addUsr
			remUsers -= addUsr
		}
	}
	for i, gap := range gaps {
		if remUsers <= 0 {
			break
		}
		spare := gap - buckets[i].users
		if spare <= 0 {
			continue
		}
		addUsr := min(spare, remUsers)
		buckets[i].users += addUsr
		remUsers -= addUsr
	}
	prevCandOrd := -1
	prevTsMs := startMs
	if prevTsMs == 0 {
		prevTsMs = fallbackCutoffMs
	}
	if remTotal > 0 && len(projPrior) > 0 {
		candOrdByUUID := make(map[string]int, len(candidateMsgs))
		candOrd := 0
		for _, cm := range candidateMsgs {
			if crossingV1ToV2 && cm.SourceUUID != "" {
				if _, isNotice := migrationNotices[cm.SourceUUID]; isNotice {
					continue
				}
			}
			if pre295Prior && cm.SourceUUID != "" {
				if _, isSubtask := subtaskPrompts[cm.SourceUUID]; isSubtask {
					continue
				}
			}
			if cm.SourceUUID != "" {
				candOrdByUUID[cm.SourceUUID] = candOrd
			}
			candOrd++
		}
		prevPriorOrd := -1
		alreadyBucketed := 0
		lastRevertedPriorOrd := -1
		for i, pm := range projPrior {
			if bi, ok := bucketedByPriorIdx[i]; ok {
				alreadyBucketed += buckets[bi].total
				continue
			}
			if pm.SourceUUID != "" {
				if _, isRev := revertedIDs[pm.SourceUUID]; isRev {
					lastRevertedPriorOrd = pm.Ordinal
					continue
				}
				if cOrd, ok := candOrdByUUID[pm.SourceUUID]; ok {
					shift := (pm.Ordinal - prevPriorOrd) - (cOrd - prevCandOrd) - alreadyBucketed
					if shift > 0 && remTotal > 0 {
						addTot := min(shift, remTotal)
						addUsr := min(addTot, remUsers)
						tsMs := prevTsMs
						if prevPriorOrd < 0 {
							if cmMs, ok := openCodeParseTimestampMillis(pm.Timestamp); ok && cmMs > 0 {
								if startMs > 0 && startMs < cmMs {
									tsMs = startMs
								} else {
									tsMs = cmMs - 1
								}
							}
						}
						buckets = append(buckets, openCodeRescuedBucket{
							tsMs:  tsMs,
							total: addTot,
							users: addUsr,
						})
						remTotal -= addTot
						remUsers -= addUsr
					}
					prevPriorOrd = pm.Ordinal
					prevCandOrd = cOrd
					if ms, ok := openCodeParseTimestampMillis(pm.Timestamp); ok {
						prevTsMs = ms
					}
					alreadyBucketed = 0
				}
			}
		}
		if remTotal > 0 && lastRevertedPriorOrd >= 0 && revertedMsgs > 0 {
			shift := (lastRevertedPriorOrd + 1) - (prevCandOrd + 1) - revertedMsgs - alreadyBucketed
			if shift > 0 {
				addTot := min(shift, remTotal)
				addUsr := min(addTot, remUsers)
				buckets = append(buckets, openCodeRescuedBucket{
					tsMs:  prevTsMs,
					total: addTot,
					users: addUsr,
				})
				remTotal -= addTot
				remUsers -= addUsr
			}
		}
	}
	if remTotal > 0 || remUsers > 0 {
		tsMs := fallbackCutoffMs
		if remTotal > 0 && fallbackCutoffMs > 0 {
			// If a trailing pre-cutoff candidate message (such as an unanswered
			// CLI prompt) or an unanswered reverted CLI prompt sits at
			// fallbackCutoffMs, the remaining rescued unanswered prompt(s)
			// preceded it and must survive reverting that trailing CLI prompt.
			var maxPreCutoffTrailTsMs int64
			candIdx := 0
			for _, cm := range candidateMsgs {
				if crossingV1ToV2 && cm.SourceUUID != "" {
					if _, isNotice := migrationNotices[cm.SourceUUID]; isNotice {
						continue
					}
				}
				if pre295Prior && cm.SourceUUID != "" {
					if _, isSubtask := subtaskPrompts[cm.SourceUUID]; isSubtask {
						continue
					}
				}
				if candIdx > prevCandOrd {
					if ms, ok := openCodeParseTimestampMillis(cm.Timestamp); ok && ms <= fallbackCutoffMs && ms > maxPreCutoffTrailTsMs {
						maxPreCutoffTrailTsMs = ms
					}
				}
				candIdx++
			}
			trailTsMs := maxPreCutoffTrailTsMs
			if revertedMsgs > 0 && revertAtMs > 0 && revertAtMs > trailTsMs {
				trailTsMs = revertAtMs
			}
			// Place the rescued unanswered prompt before the trailing CLI
			// prompt only when the trailing CLI prompt sits at or past the
			// prior archive cutoff watermark (proving the deleted API prompt
			// could not have followed it). On v295 archives, storedAPIBuckets
			// already carries every zero-token API prompt's exact timestamp.
			// On pre-295 usage-only archives (where zero-token prompts were
			// stripped without storing their timestamps), if session.time_updated
			// strictly trails the final CLI prompt, the archive holds no
			// timestamp proving whether the deleted API prompt preceded or
			// followed that CLI prompt; keep the bucket at fallbackCutoffMs
			// rather than guessing with a timing heuristic.
			if trailTsMs >= fallbackCutoffMs {
				tsMs = max(trailTsMs-1, prevTsMs)
			}
		}
		buckets = append(buckets, openCodeRescuedBucket{tsMs: tsMs, total: remTotal, users: remUsers})
	}
	return buckets
}

func mergeOpenCodeMixedFullMessages(
	parsed, preCutoffPrior []db.Message,
	matchOnly bool,
	legacyMsgIDs map[string]struct{},
	allowedAPIHashes map[string]struct{},
) (merged []db.Message, rescuedTotal, rescuedUsers int, rescuedEnd string) {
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
		if ((m.IsSystem && m.Role == string(parser.RoleUser)) || strings.HasSuffix(m.SourceUUID, ":attached")) && !m.IsCompactBoundary && m.Timestamp != "" {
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
	keptPriorSystemByTS := make(map[string][]string)
	var keptPrior []db.Message
	for _, sm := range preCutoffPrior {
		keep := false
		if sm.IsCompactBoundary {
			hasBoundaryMatch := !matchOnly
			if matchOnly {
				for _, pb := range parsedBoundaries {
					if openCodeBoundaryMatchesStored(pb, sm, parsedByUUID) {
						hasBoundaryMatch = true
						break
					}
				}
			}
			if hasBoundaryMatch && openCodeStoredBoundaryLost(sm, parsedBoundaries, parsedByUUID) {
				keep = true
				if sm.SourceUUID != "" {
					suppressedCandUUID[sm.SourceUUID] = struct{}{}
				}
				for _, pb := range parsedBoundaries {
					if !openCodeBoundaryMatchesStored(pb, sm, parsedByUUID) {
						continue
					}
					if pb.SourceUUID == sm.SourceUUID || !openCodeBoundaryHasUsage(pb, parsedByUUID) {
						if pb.SourceUUID != "" {
							suppressedCandUUID[pb.SourceUUID] = struct{}{}
						} else {
							suppressedCandOrdRole[openCodeMessageIdentity{ordinal: pb.Ordinal, role: pb.Role}] = struct{}{}
						}
					}
				}
			}
		} else if sm.SourceUUID == "" {
			parsedMsg, ok := parsedByOrdRole[openCodeMessageIdentity{ordinal: sm.Ordinal, role: sm.Role}]
			if (!matchOnly && !ok) || (ok && openCodeSQLiteV2MessageIncomplete(parsedMsg, sm, parsedMsg.Content)) {
				keep = true
				suppressedCandOrdRole[openCodeMessageIdentity{ordinal: sm.Ordinal, role: sm.Role}] = struct{}{}
			}
		} else if strings.HasSuffix(sm.SourceUUID, ":attached") {
			baseID := openCodeMessageBaseID(sm.SourceUUID)
			_, inLegacy := legacyMsgIDs[baseID]
			isAPI := hasOpenCodeAPIHash(allowedAPIHashes, sm.SourceUUID)
			if !matchOnly || isAPI || len(parsedByBase[baseID]) > 0 || inLegacy {
				combined := groupText(baseID, sm.Timestamp)
				if !allNonEmptyLinesContained(sm.Content, combined) {
					keep = true
					suppressedCandUUID[sm.SourceUUID] = struct{}{}
				}
			}
		} else {
			baseID := openCodeMessageBaseID(sm.SourceUUID)
			candidates := parsedByUUID[sm.SourceUUID]
			_, inLegacyUUID := legacyMsgIDs[sm.SourceUUID]
			_, inLegacyBase := legacyMsgIDs[baseID]
			isAPI := hasOpenCodeAPIHash(allowedAPIHashes, sm.SourceUUID)
			existsInCandidate := isAPI || len(candidates) > 0 || inLegacyUUID || inLegacyBase ||
				(strings.HasSuffix(sm.SourceUUID, ":reasoning") && len(parsedByBase[baseID]) > 0)
			if matchOnly && !existsInCandidate {
				continue
			}
			combined := groupText(baseID, sm.Timestamp)
			matched := false
			for _, parsedMsg := range candidates {
				if !openCodeSQLiteV2MessageIncomplete(parsedMsg, sm, combined) {
					matched = true
					break
				}
			}
			if !matched && sm.Role == string(parser.RoleUser) &&
				sm.IsSystem && !sm.IsCompactBoundary &&
				len(sm.ToolCalls) == 0 && len(sm.TokenUsage) == 0 &&
				sm.Timestamp != "" {
				var sb strings.Builder
				for _, pm := range parsedSystemByTS[sm.Timestamp] {
					sb.WriteString(pm.Content)
					sb.WriteByte('\n')
				}
				if allNonEmptyLinesContained(sm.Content, sb.String()) {
					matched = true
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

func openCodeFullCandidateHasNewOrEnriched(parsed, stored []db.Message) bool {
	parsedByUUID := make(map[string][]db.Message, len(parsed))
	parsedByBase := make(map[string][]db.Message, len(parsed))
	parsedSystemByTS := make(map[string][]db.Message)
	for _, m := range parsed {
		if m.SourceUUID != "" {
			parsedByUUID[m.SourceUUID] = append(parsedByUUID[m.SourceUUID], m)
			base := openCodeMessageBaseID(m.SourceUUID)
			parsedByBase[base] = append(parsedByBase[base], m)
		}
		if ((m.IsSystem && m.Role == string(parser.RoleUser)) || strings.HasSuffix(m.SourceUUID, ":attached")) && !m.IsCompactBoundary && m.Timestamp != "" {
			parsedSystemByTS[m.Timestamp] = append(parsedSystemByTS[m.Timestamp], m)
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

	for _, cm := range parsed {
		if cm.IsCompactBoundary {
			matched := false
			for _, sb := range storedBoundaries {
				if openCodeBoundaryMatchesStored(cm, sb, parsedByUUID) {
					matched = true
					break
				}
			}
			if !matched {
				return true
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
						return true
					}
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
			return true
		}
		if sm, ok := storedByOrdRole[openCodeMessageIdentity{ordinal: cm.Ordinal, role: cm.Role}]; !ok {
			return true
		} else if !openCodeSQLiteV2MessageIncomplete(cm, sm, cm.Content) &&
			openCodeFullMessageEnriched(cm, sm, sm.Content) {
			return true
		}
	}
	return false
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

func openCodeMessageHasUsage(m db.Message) bool {
	if m.HasOutputTokens && m.OutputTokens > 0 {
		return true
	}
	if len(m.TokenUsage) == 0 {
		return false
	}
	u := usagefacts.ParseTokenUsage(string(m.TokenUsage))
	return u.InputTokens > 0 || u.OutputTokens > 0 || u.ReasoningTokens > 0 ||
		u.CacheReadTokens > 0 || u.CacheCreationTokens > 0 ||
		(u.RecordedCostMicrodollars != nil && *u.RecordedCostMicrodollars > 0)
}

func openCodeBoundaryHasUsage(b db.Message, parsedByUUID map[string][]db.Message) bool {
	if openCodeMessageHasUsage(b) {
		return true
	}
	if b.SourceUUID != "" && parsedByUUID != nil {
		return slices.ContainsFunc(parsedByUUID[b.SourceUUID], openCodeMessageHasUsage)
	}
	return false
}

// openCodeBoundaryMatchesStored reports whether parsed compaction boundary b
// represents the same compaction event as stored boundary stored. Matching
// requires either the same SourceUUID or exact trimmed summary text for a
// zero-usage v1-migrated boundary created at or before stored (never substring
// containment or a distinct native v2 compaction carrying its own usage).
func openCodeBoundaryMatchesStored(
	b, stored db.Message,
	parsedByUUID map[string][]db.Message,
) bool {
	if stored.SourceUUID != "" && b.SourceUUID == stored.SourceUUID {
		return true
	}
	storedText := strings.TrimSpace(stored.Content)
	bText := strings.TrimSpace(b.Content)
	if storedText != "" {
		if bText != storedText {
			return false
		}
	} else if bText != "" {
		return false
	}
	if openCodeBoundaryHasUsage(b, parsedByUUID) {
		return stored.SourceUUID == "" && stored.Timestamp != "" && b.Timestamp == stored.Timestamp
	}
	if stored.Timestamp != "" && b.Timestamp != "" && !openCodeTimestampNotAfter(b.Timestamp, stored.Timestamp) {
		return false
	}
	return true
}

func openCodeStoredBoundaryLost(
	stored db.Message,
	parsedBoundaries []db.Message,
	parsedByUUID map[string][]db.Message,
) bool {
	storedHasUsage := openCodeMessageHasUsage(stored)
	for _, b := range parsedBoundaries {
		if !openCodeBoundaryMatchesStored(b, stored, parsedByUUID) {
			continue
		}
		if !storedHasUsage {
			return false
		}
		if b.SourceUUID != "" {
			for _, row := range parsedByUUID[b.SourceUUID] {
				if !openCodeUsageLooksIncomplete(row, stored, true) {
					return false
				}
			}
		} else if !openCodeUsageLooksIncomplete(b, stored, true) {
			return false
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
		if !ok || (call.SubagentSessionID != "" && child != call.SubagentSessionID) {
			return true
		}
	}
	return false
}

func openCodeCandidateDoubleCountsPriorReasoning(parsed, stored db.Message) bool {
	if parsed.Role != stored.Role || !stored.HasOutputTokens || stored.OutputTokens <= 0 {
		return false
	}
	if len(stored.TokenUsage) == 0 || len(parsed.TokenUsage) == 0 {
		return false
	}
	storedUsage := usagefacts.ParseTokenUsage(string(stored.TokenUsage))
	parsedUsage := usagefacts.ParseTokenUsage(string(parsed.TokenUsage))
	return storedUsage.ReasoningTokens > 0 &&
		parsedUsage.ReasoningTokens == storedUsage.ReasoningTokens &&
		parsed.OutputTokens > stored.OutputTokens &&
		int64(parsed.OutputTokens)-parsedUsage.ReasoningTokens == int64(stored.OutputTokens) &&
		parsedUsage.OutputTokens-parsedUsage.ReasoningTokens == storedUsage.OutputTokens
}

func openCodeUsageLooksIncomplete(parsed, stored db.Message, allowDroppedZeroCost bool) bool {
	if openCodeCandidateDoubleCountsPriorReasoning(parsed, stored) {
		return true
	}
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
