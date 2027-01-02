package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/usagefacts"
)

// ErrReplaceUnchanged reports a replacement whose messages already match the stored transcript.
var ErrReplaceUnchanged = errors.New("replacement matches the stored transcript")

// ReplaceSessionKeepingTrashedCopy replaces messages and keeps the previous row, messages, tools, name, and pins in Trash atomically; with KeepTrashedCopyOnlyOnPinLoss, it returns an empty ID when all pins survive.
func (db *DB) ReplaceSessionKeepingTrashedCopy(
	ctx context.Context, write SessionBatchWrite,
) (string, error) {
	if err := db.RequireWritable(); err != nil {
		return "", err
	}
	write.ReplaceMessages = true
	write.RejectMessageCountDecrease = false
	sanitized, err := SanitizeSessionBatchWriteContext(ctx, write)
	if err != nil {
		return "", err
	}
	ctx = db.WithToolPayloadCutoff(ctx, time.Now())
	// Writers hold db.Mu, so the row read here matches the messages the transaction reads.
	db.Mu.Lock()
	defer db.Mu.Unlock()
	write = db.storageSessionBatchWrite(sanitized, db.ToolPayloadWriteCutoff(ctx))
	id := write.Session.ID
	src, err := db.GetArtifactExportSession(ctx, id)
	if err != nil {
		return "", err
	}
	if src == nil {
		return "", fmt.Errorf("session %s not found", id)
	}
	if src.DeletedAt != nil {
		return "", ErrSessionTrashed
	}
	images, err := db.ExpiredToolImageFiles(ctx, db.ToolPayloadWriteCutoff(ctx), id)
	if err != nil {
		return "", err
	}
	tx, err := db.Writer().BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("beginning session replace: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	ctxTx := ContextTransaction{Ctx: ctx, Tx: tx}
	var pending RecallEvidenceRevocationEvents

	var active int
	err = tx.QueryRowContext(ctx,
		`SELECT 1 FROM sessions WHERE id = ? AND deleted_at IS NULL`, id,
	).Scan(&active)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrSessionTrashed
	}
	if err != nil {
		return "", fmt.Errorf("checking session %s: %w", id, err)
	}

	var prior sessionCopyData
	stored, err := prior.read(ctx, tx, id)
	if err != nil {
		return "", err
	}
	if transcriptMessagesEqual(stored, write.Messages) && (!db.UsageOnlyStorage() || write.Session.MessageCount >= src.MessageCount) {
		return "", ErrReplaceUnchanged
	}

	// The batch writer replaces a session's usage events and plan usage, so keep the stored ones unless the import supplies its own.
	if len(write.UsageEvents) == 0 {
		write.UsageEvents = prior.events
	}
	if write.PlanUsage == nil {
		write.PlanUsage = prior.plan
	}
	if _, err := db.writeOneSessionBatchTx(
		ctx, tx, ctxTx, write, &pending, db.UsageOnlyStorage(), &prior,
	); err != nil {
		return "", err
	}
	prior.pins = slices.DeleteFunc(prior.pins, func(pin savedPin) bool { return pin.messageFound == 0 })
	keepCopy := !write.KeepTrashedCopyOnlyOnPinLoss
	if !keepCopy {
		var restored int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pinned_messages p JOIN messages m ON m.id = p.message_id WHERE p.session_id = ?`, id).Scan(&restored); err != nil {
			return "", fmt.Errorf("counting restored pins: %w", err)
		}
		keepCopy = restored < len(prior.pins)
	}
	copyID := ""
	if keepCopy {
		copyID, err = db.writeTrashedSessionCopyTx(ctx, tx, ctxTx, *src, prior, &pending)
		if err != nil {
			return "", err
		}
	}

	if _, err := LinkSubagentSessionsForSessionsTx(ctx, tx, []string{id, copyID}); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("committing session replace: %w", err)
	}
	db.RemoveExpiredToolImagesAfterCommit(ctx, images)
	changed := []string{id}
	if copyID != "" {
		changed = append(changed, copyID)
	}
	db.NotifyUsageSessions(changed)
	pending.Flush()
	return copyID, nil
}

type sessionCopyData struct {
	loaded   bool
	messages []Message
	events   []UsageEvent
	plan     *SessionPlanUsage
	parent   SessionExternalParent
	pins     []savedPin
}

// read loads copy metadata only for replacements that may need a Trash copy.
func (prior *sessionCopyData) read(ctx context.Context, tx *sql.Tx, id string) ([]Message, error) {
	if prior == nil {
		return sessionMessagesTx(ctx, tx, id)
	}
	if prior.loaded {
		return prior.messages, nil
	}
	var err error
	if prior.messages, err = sessionMessagesTx(ctx, tx, id); err != nil {
		return nil, err
	}
	if prior.events, err = UsageEventsWithQuerier(ctx, tx, id, 0); err != nil {
		return nil, err
	}
	if prior.plan, err = SessionPlanUsageWithQuerier(ctx, tx, id); err != nil {
		return nil, err
	}
	if prior.parent, err = loadSessionExternalParent(ctx, tx, id); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	prior.loaded = true
	return prior.messages, nil
}

func (db *DB) writeTrashedSessionCopyTx(ctx context.Context, tx *sql.Tx, queries ContextTransaction, src Session, prior sessionCopyData, pending *RecallEvidenceRevocationEvents) (string, error) {
	return db.writeTrashedSessionCopyForLiveTx(ctx, tx, queries, src, src.ID, prior, pending)
}

func (db *DB) writeTrashedSessionCopyForLiveTx(ctx context.Context, tx *sql.Tx, queries ContextTransaction, src Session, liveID string, prior sessionCopyData, pending *RecallEvidenceRevocationEvents) (string, error) {
	liveMessages, err := sessionMessageRowsTx(ctx, tx, liveID)
	if err != nil {
		return "", fmt.Errorf("reading live session messages for replaced copy: %w", err)
	}
	liveEvents, err := UsageEventsWithQuerier(ctx, tx, liveID, 0)
	if err != nil {
		return "", fmt.Errorf("reading live session usage events for replaced copy: %w", err)
	}

	copyID := replacedSessionCopyID(src.ID, time.Now())
	copyMsgs, strippedMsgs := stripSharedMessageUsage(prior.messages, liveMessages, liveEvents, db.UsageOnlyStorage())
	copyEvents, changedEvents := filterSharedCopyUsageEvents(prior.events, liveEvents, copyID)

	copySrc := src
	if strippedMsgs > 0 || changedEvents {
		copySrc.TotalOutputTokens, copySrc.HasTotalOutputTokens = remainingOutputTokens(
			src, prior.messages, prior.events, copyMsgs, copyEvents,
		)
		copySrc.PeakContextTokens, copySrc.HasPeakContextTokens = remainingPeakContext(
			copyMsgs, copyEvents,
		)
	}

	copyWrite := db.storageSessionBatchWrite(sessionCopyWrite(copySrc, copyID, copyMsgs), db.ToolPayloadWriteCutoff(ctx))
	if db.UsageOnlyStorage() && len(prior.pins) > 0 {
		copyWrite.Messages = retainPinnedPlaceholdersForUsageOnlyCopy(copyWrite.Messages, prior.messages, prior.pins, copyID)
	}
	copyWrite.UsageEvents = copyEvents
	copyWrite.PlanUsage = prior.plan
	if _, err := db.writeOneSessionBatchTx(ctx, tx, queries, copyWrite, pending, db.UsageOnlyStorage(), nil); err != nil {
		return "", fmt.Errorf("writing replaced session copy: %w", err)
	}
	if externalParent := prior.parent; externalParent.SessionID != "" {
		if _, err := tx.ExecContext(ctx, `INSERT INTO session_external_parents (session_id, parent_session_id, created_at, updated_at) VALUES (?, ?, ?, ?)`, copyID, externalParent.ParentSessionID, externalParent.CreatedAt, externalParent.UpdatedAt); err != nil {
			return "", fmt.Errorf("copying replaced session parent: %w", err)
		}
	}
	displayName := src.DisplayName
	if db.UsageOnlyStorage() {
		displayName = nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET display_name = ?, deleted_at = strftime('%Y-%m-%dT%H:%M:%fZ','now'), local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now') WHERE id = ?`, displayName, copyID); err != nil {
		return "", fmt.Errorf("trashing replaced session copy: %w", err)
	}
	if err := copySessionPinsTx(ctx, tx, prior.pins, copyID, db.UsageOnlyStorage()); err != nil {
		return "", err
	}
	return copyID, nil
}

func billedMessageTotals(msgs []Message) (out int, hasOut bool, peak int, hasPeak bool) {
	var snapshots usagefacts.ClaudeOutput
	for _, m := range msgs {
		if len(m.TokenUsage) == 0 {
			continue
		}
		if m.HasOutputTokens {
			hasOut = true
			output := m.OutputTokens
			if m.ClaudeMessageID != "" {
				if snapshots == nil {
					snapshots = make(usagefacts.ClaudeOutput)
				}
				output = snapshots.Add(m.SessionID, m.ClaudeMessageID, m.ClaudeRequestID,
					int(usagefacts.ClampPlausibleTokens(int64(output))))
			}
			out += output
		}
		if m.HasContextTokens {
			hasPeak = true
			if m.ContextTokens > peak {
				peak = m.ContextTokens
			}
		}
	}
	return out, hasOut, peak, hasPeak
}

func messageCounterTotals(msgs []Message) (out int, hasOut bool, peak int, hasPeak bool) {
	var snapshots usagefacts.ClaudeOutput
	for _, m := range msgs {
		if m.HasOutputTokens {
			hasOut = true
			output := m.OutputTokens
			if m.ClaudeMessageID != "" {
				if snapshots == nil {
					snapshots = make(usagefacts.ClaudeOutput)
				}
				output = snapshots.Add(m.SessionID, m.ClaudeMessageID, m.ClaudeRequestID,
					int(usagefacts.ClampPlausibleTokens(int64(output))))
			}
			out += output
		}
		if m.HasContextTokens {
			hasPeak = true
			if m.ContextTokens > peak {
				peak = m.ContextTokens
			}
		}
	}
	return out, hasOut, peak, hasPeak
}

// usageEventCountsForPeakContext reports whether ev represents a single model
// request whose input tokens reflect a single context window rather than a
// multi-request session, shutdown, or tool aggregate.
func usageEventCountsForPeakContext(ev UsageEvent) bool {
	return ev.Source != "session" &&
		ev.Source != "shutdown" &&
		ev.Source != "transcript-output-remainder"
}

func usageEventTotals(events []UsageEvent) (out int, hasOut bool, peak int, hasPeak bool) {
	for _, ev := range events {
		hasOut = true
		out += ev.OutputTokens
		if !usageEventCountsForPeakContext(ev) {
			continue
		}
		ctxTokens := ev.InputTokens + ev.CacheCreationInputTokens + ev.CacheReadInputTokens
		if ctxTokens > 0 {
			hasPeak = true
			if ctxTokens > peak {
				peak = ctxTokens
			}
		}
	}
	return out, hasOut, peak, hasPeak
}

func remainingOutputTokens(src Session, priorMsgs []Message, priorEvents []UsageEvent, copyMsgs []Message, copyEvents []UsageEvent) (int, bool) {
	msgOut, msgHas, _, _ := billedMessageTotals(copyMsgs)
	evOut, evHas, _, _ := usageEventTotals(copyEvents)
	switch {
	case !msgHas && !evHas:
		allOut, allHas, _, _ := messageCounterTotals(copyMsgs)
		if allHas {
			return allOut, true
		}
		return 0, false
	case !msgHas:
		return evOut, true
	case !evHas:
		return msgOut, true
	default:
		// If the original session summed both message and event outputs, sum the
		// remaining rows; if they overlapped (for example a summary event
		// mirroring message totals), keep the larger remaining source.
		priorMsgOut, _, _, _ := billedMessageTotals(priorMsgs)
		priorEvOut, _, _, _ := usageEventTotals(priorEvents)
		if src.HasTotalOutputTokens && src.TotalOutputTokens < priorMsgOut+priorEvOut {
			return max(msgOut, evOut), true
		}
		return msgOut + evOut, true
	}
}

func remainingPeakContext(msgs []Message, events []UsageEvent) (int, bool) {
	_, _, msgPeak, msgHas := billedMessageTotals(msgs)
	_, _, evPeak, evHas := usageEventTotals(events)
	if !msgHas && !evHas {
		_, _, allPeak, allHas := messageCounterTotals(msgs)
		if allHas {
			return allPeak, true
		}
		return 0, false
	}
	return max(msgPeak, evPeak), true
}

func isPositionalDedupKey(key string) bool {
	return strings.HasPrefix(key, "gptme:") && strings.Contains(key, ":message:")
}

// piToolUsageKeyID extracts the durable tool-result SourceUUID from Pi's
// "pi:tool:<sourceUUID>:<ordinal>" dedup key so removing an earlier turn
// keeps shifted tool usage matched with its live counterpart.
func piToolUsageKeyID(key string) (string, bool) {
	rest, ok := strings.CutPrefix(key, "pi:tool:")
	if !ok {
		return "", false
	}
	idx := strings.LastIndexByte(rest, ':')
	if idx <= 0 || idx == len(rest)-1 {
		return "", false
	}
	if _, err := strconv.Atoi(rest[idx+1:]); err != nil {
		return "", false
	}
	return rest[:idx], true
}

// grokSessionUsageKeyParts parses Grok's "session:grok:<sessionID>:<turnOrPrompt>:<model>"
// key (with an optional "legacy:" prefix added during unified migration).
func grokSessionUsageKeyParts(key string) (sessionID, turnPart, model string, legacyPrefix, ok bool) {
	if trimmed, had := strings.CutPrefix(key, "legacy:"); had {
		legacyPrefix = true
		key = trimmed
	}
	rest, ok := strings.CutPrefix(key, "session:grok:")
	if !ok {
		return "", "", "", false, false
	}
	lastColon := strings.LastIndexByte(rest, ':')
	if lastColon <= 0 || lastColon == len(rest)-1 {
		return "", "", "", false, false
	}
	model = rest[lastColon+1:]
	beforeModel := rest[:lastColon]
	turnColon := strings.LastIndexByte(beforeModel, ':')
	if turnColon <= 0 || turnColon == len(beforeModel)-1 {
		return "", "", "", false, false
	}
	return beforeModel[:turnColon], beforeModel[turnColon+1:], model, legacyPrefix, true
}

func isGrokTurnNumberKey(part string) bool {
	rest, ok := strings.CutPrefix(part, "turn-")
	if !ok || rest == "" {
		return false
	}
	_, err := strconv.Atoi(rest)
	return err == nil
}

func usageDedupKeysCompatible(priorKey, liveKey string) bool {
	if priorKey == "" || liveKey == "" || priorKey == liveKey {
		return true
	}
	if isPositionalDedupKey(priorKey) && isPositionalDedupKey(liveKey) {
		return true
	}
	if "legacy:"+priorKey == liveKey || "legacy:"+liveKey == priorKey {
		return true
	}
	if pSess, pTurn, pModel, pLegacy, ok := grokSessionUsageKeyParts(priorKey); ok {
		if lSess, lTurn, lModel, lLegacy, ok := grokSessionUsageKeyParts(liveKey); ok && pSess == lSess && pModel == lModel {
			// Legacy Grok updates.jsonl keys turns by prompt_id while migrated
			// usage.json keys them by turn-N (with or without the "legacy:"
			// prefix). Allow matching across that key-format migration while
			// refusing to merge two distinct prompt_ids or two distinct turn-Ns.
			if isGrokTurnNumberKey(pTurn) != isGrokTurnNumberKey(lTurn) || pLegacy != lLegacy && pTurn == lTurn {
				return true
			}
		}
	}
	if priorID, ok := piToolUsageKeyID(priorKey); ok {
		if liveID, ok := piToolUsageKeyID(liveKey); ok && priorID == liveID {
			return true
		}
	}
	return false
}

type usageEventValueKey struct {
	source, model, providerID string
	input, output             int
	cacheCreation, cacheRead  int
	reasoning                 int
	hasCost                   bool
	costMicrodollars          int64
	costStatus, costSource    string
	occurredAt                string
}

func makeUsageEventValueKey(ev UsageEvent) usageEventValueKey {
	k := usageEventValueKey{
		source:        ev.Source,
		model:         ev.Model,
		providerID:    ev.ProviderID,
		input:         ev.InputTokens,
		output:        ev.OutputTokens,
		cacheCreation: ev.CacheCreationInputTokens,
		cacheRead:     ev.CacheReadInputTokens,
		reasoning:     ev.ReasoningTokens,
		costStatus:    ev.CostStatus,
		costSource:    ev.CostSource,
		occurredAt:    ev.OccurredAt,
	}
	if ev.Cost != nil {
		k.hasCost = true
		k.costMicrodollars = ev.Cost.Microdollars
	}
	return k
}

// filterSharedCopyUsageEvents returns the prior usage events that are no longer
// present on the live session, rekeyed for copyID. Usage events are scoped by
// session_id during usage aggregation, so keeping events shared with the live
// session would double-count them if the trashed copy is later restored.
//
// Two events are treated as shared only when their full usage values match AND
// their dedup keys are compatible (equal, or at least one side is keyless):
//   - Positional dedup keys (such as gptme's per-ordinal key) can repeat across
//     different replies after an undo, so equal keys with differing tokens, cost,
//     or timestamps are kept rather than dropped.
//   - Distinct non-empty dedup keys name distinct provider events and are never
//     merged even when their counters and timestamps happen to match.
//
// Providers store both per-turn events and whole-session totals with
// Source="session" under overlapping DedupKey formats, so changed session-level
// totals are not guessed or suppressed here; suppressing them safely requires
// an explicit parser-declared event scope.
func filterSharedCopyUsageEvents(prior, live []UsageEvent, copyID string) ([]UsageEvent, bool) {
	if len(prior) == 0 {
		return nil, false
	}
	if len(live) == 0 {
		kept := slices.Clone(prior)
		for i := range kept {
			kept[i].ID, kept[i].SessionID = 0, copyID
		}
		return kept, false
	}
	type keyedValue struct {
		value    usageEventValueKey
		dedupKey string
	}
	liveUsed := make([]bool, len(live))
	liveExact := make(map[keyedValue][]int)
	liveByVal := make(map[usageEventValueKey][]int)
	for i, ev := range live {
		vk := makeUsageEventValueKey(ev)
		liveExact[keyedValue{value: vk, dedupKey: ev.DedupKey}] = append(
			liveExact[keyedValue{value: vk, dedupKey: ev.DedupKey}], i,
		)
		liveByVal[vk] = append(liveByVal[vk], i)
	}

	omitted := make([]bool, len(prior))
	changed := false
	// Pass 1: exact (value + dedupKey) match so keyed events consume their own
	// exact live counterpart first.
	for i, ev := range prior {
		kv := keyedValue{value: makeUsageEventValueKey(ev), dedupKey: ev.DedupKey}
		for len(liveExact[kv]) > 0 {
			idx := liveExact[kv][0]
			liveExact[kv] = liveExact[kv][1:]
			if liveUsed[idx] {
				continue
			}
			liveUsed[idx] = true
			omitted[i] = true
			changed = true
			break
		}
	}

	// Pass 2: allow keyless or shifted positional keys (such as gptme's
	// ordinal-based keys when an earlier turn is removed) to match an
	// unconsumed counterpart with identical values without merging distinct
	// provider IDs.
	var kept []UsageEvent
	for i, ev := range prior {
		if omitted[i] {
			continue
		}
		matched := false
		vk := makeUsageEventValueKey(ev)
		for _, idx := range liveByVal[vk] {
			if liveUsed[idx] {
				continue
			}
			if !usageDedupKeysCompatible(ev.DedupKey, live[idx].DedupKey) {
				continue
			}
			liveUsed[idx] = true
			changed = true
			matched = true
			break
		}
		if matched {
			continue
		}
		ev.ID, ev.SessionID = 0, copyID
		kept = append(kept, ev)
	}
	return kept, changed
}

type normalizedTokenUsage struct {
	hasUsage        bool
	input           int64
	output          int64
	cacheCreation   int64
	cacheCreation1h int64
	cacheRead       int64
	reasoning       int64
	hasRecordedCost bool
	recordedCost    int64
}

func normalizeTokenUsageJSON(raw []byte) normalizedTokenUsage {
	if len(raw) == 0 {
		return normalizedTokenUsage{}
	}
	parsed := usagefacts.ParseUncappedTokenUsage(string(raw))
	u := normalizedTokenUsage{
		hasUsage:        true,
		input:           parsed.InputTokens,
		output:          parsed.OutputTokens,
		cacheCreation:   parsed.CacheCreationTokens,
		cacheCreation1h: parsed.CacheCreation1hTokens,
		cacheRead:       parsed.CacheReadTokens,
		reasoning:       parsed.ReasoningTokens,
	}
	if parsed.RecordedCostMicrodollars != nil {
		u.hasRecordedCost = true
		u.recordedCost = *parsed.RecordedCostMicrodollars
	}
	return u
}

func normalizeUsageEventAsTokenUsage(ev UsageEvent) normalizedTokenUsage {
	return normalizedTokenUsage{
		hasUsage:      true,
		input:         int64(ev.InputTokens),
		output:        int64(ev.OutputTokens),
		cacheCreation: int64(ev.CacheCreationInputTokens),
		cacheRead:     int64(ev.CacheReadInputTokens),
		reasoning:     int64(ev.ReasoningTokens),
	}
}

func timestampsDifferByTimezoneOffset(a, b string) bool {
	if a == "" || b == "" || a == b {
		return false
	}
	ta, errA := time.Parse(time.RFC3339Nano, a)
	tb, errB := time.Parse(time.RFC3339Nano, b)
	if errA != nil || errB != nil {
		return false
	}
	diff := ta.Sub(tb)
	if diff < 0 {
		diff = -diff
	}
	return diff > 0 && diff <= 14*time.Hour && diff%(15*time.Minute) == 0
}

type messageUsageKey struct {
	role, model, providerID, timestamp, content string
	usage                                       normalizedTokenUsage
	outputTokens, contextTokens                 int
	hasOutputTokens, hasContextTokens           bool
}

func hasMessageUsage(m Message) bool {
	return len(m.TokenUsage) > 0 || m.HasOutputTokens || m.HasContextTokens
}

// stripSharedMessageUsage clears token usage and message token counters on
// prior messages whose turn is still present on the live session, so restoring
// the trashed copy never double-counts shared turns in Daily Usage or Analytics
// (including model-filtered Analytics, which reads messages.output_tokens
// directly without cross-session source_uuid deduplication).
//
// Pass 0 strips messages matched by durable provider IDs (ClaudeMessageID /
// SourceUUID). Pass 1 matches remaining keyless messages using normalized token
// usage counters (ignoring omitted zero JSON fields and handling messages whose
// billing moved into provider-priced usage_events). Pass 2 matches remaining
// keyless timestamped messages ignoring mutable content (for example, editing a
// pinned gptme reply preserves its timestamp and usage metadata while changing
// its text). Pass 3 matches timestamped messages whose only difference is a
// whole-quarter-hour timezone correction (such as gptme's v261->262 naive-to-UTC
// timestamp upgrade).
func stripSharedMessageUsage(prior, live []Message, liveEvents []UsageEvent, omitContent bool) ([]Message, int) {
	if len(prior) == 0 {
		return nil, 0
	}
	liveEventByOrdinal := make(map[int]UsageEvent)
	for _, ev := range liveEvents {
		if ev.MessageOrdinal != nil && usageEventCountsForPeakContext(ev) {
			liveEventByOrdinal[*ev.MessageOrdinal] = ev
		}
	}
	effectiveLiveUsage := func(m Message) (normalizedTokenUsage, bool) {
		if len(m.TokenUsage) > 0 {
			return normalizeTokenUsageJSON(m.TokenUsage), false
		}
		if ev, ok := liveEventByOrdinal[m.Ordinal]; ok {
			return normalizeUsageEventAsTokenUsage(ev), true
		}
		return normalizedTokenUsage{}, false
	}
	makeKeyWithUsage := func(m Message, usage normalizedTokenUsage, includeContent, includeTimestamp bool) messageUsageKey {
		content := ""
		if includeContent {
			content = m.Content
		}
		ts := ""
		if includeTimestamp {
			ts = m.Timestamp
		}
		return messageUsageKey{
			role:             m.Role,
			model:            m.Model,
			providerID:       m.ProviderID,
			timestamp:        ts,
			content:          content,
			usage:            usage,
			outputTokens:     m.OutputTokens,
			contextTokens:    m.ContextTokens,
			hasOutputTokens:  m.HasOutputTokens,
			hasContextTokens: m.HasContextTokens,
		}
	}
	makeKey := func(m Message, includeContent bool) messageUsageKey {
		return makeKeyWithUsage(m, normalizeTokenUsageJSON(m.TokenUsage), includeContent, true)
	}
	type claudeKey struct{ msgID, reqID string }
	type uuidUsageKey struct {
		uuid  string
		usage messageUsageKey
	}
	type uuidRoleKey struct{ uuid, role string }

	liveUsed := make([]bool, len(live))
	liveClaude := make(map[claudeKey]bool)
	liveUUIDExact := make(map[uuidUsageKey][]int)
	liveUUIDRole := make(map[uuidRoleKey][]int)
	liveExact := make(map[messageUsageKey][]int)
	liveMeta := make(map[messageUsageKey][]int)
	liveTZ := make(map[messageUsageKey][]int)
	hasLive := false
	for i, m := range live {
		effUsage, fromEvent := effectiveLiveUsage(m)
		if !hasMessageUsage(m) && !fromEvent {
			continue
		}
		hasLive = true
		if m.ClaudeMessageID != "" {
			liveClaude[claudeKey{m.ClaudeMessageID, m.ClaudeRequestID}] = true
			continue
		}
		usages := []normalizedTokenUsage{normalizeTokenUsageJSON(m.TokenUsage)}
		if fromEvent {
			usages = append(usages, effUsage)
		}
		for _, u := range usages {
			if m.SourceUUID != "" {
				uk := uuidUsageKey{uuid: m.SourceUUID, usage: makeKeyWithUsage(m, u, false, true)}
				liveUUIDExact[uk] = append(liveUUIDExact[uk], i)
				rk := uuidRoleKey{uuid: m.SourceUUID, role: m.Role}
				liveUUIDRole[rk] = append(liveUUIDRole[rk], i)
			}
			ek := makeKeyWithUsage(m, u, !omitContent, true)
			liveExact[ek] = append(liveExact[ek], i)
			if !omitContent && m.Timestamp != "" {
				mk := makeKeyWithUsage(m, u, false, true)
				liveMeta[mk] = append(liveMeta[mk], i)
			}
			if m.Timestamp != "" {
				tk := makeKeyWithUsage(m, u, !omitContent, false)
				liveTZ[tk] = append(liveTZ[tk], i)
			}
		}
	}
	if !hasLive {
		return prior, 0
	}

	out := slices.Clone(prior)
	stripped := make([]bool, len(out))
	strippedCount := 0
	strip := func(i int) {
		m := &out[i]
		stripped[i] = true
		strippedCount++
		m.TokenUsage = nil
		m.OutputTokens = 0
		m.HasOutputTokens = false
		m.ContextTokens = 0
		m.HasContextTokens = false
	}

	// Pass 0a: Claude streaming snapshots sharing (ClaudeMessageID, ClaudeRequestID)
	// and UUID-bearing messages matching both UUID and usage counters.
	for i := range out {
		m := &out[i]
		if !hasMessageUsage(*m) {
			continue
		}
		if m.ClaudeMessageID != "" {
			if liveClaude[claudeKey{m.ClaudeMessageID, m.ClaudeRequestID}] {
				strip(i)
			}
			continue
		}
		if m.SourceUUID == "" {
			continue
		}
		uk := uuidUsageKey{uuid: m.SourceUUID, usage: makeKey(*m, false)}
		for len(liveUUIDExact[uk]) > 0 {
			idx := liveUUIDExact[uk][0]
			liveUUIDExact[uk] = liveUUIDExact[uk][1:]
			if liveUsed[idx] {
				continue
			}
			liveUsed[idx] = true
			strip(i)
			break
		}
	}

	// Pass 0b: remaining UUID-bearing messages whose (SourceUUID, Role) is
	// still present on live (for example, a completed reply whose counters grew).
	for i := range out {
		if stripped[i] {
			continue
		}
		m := &out[i]
		if !hasMessageUsage(*m) || m.ClaudeMessageID != "" || m.SourceUUID == "" {
			continue
		}
		rk := uuidRoleKey{uuid: m.SourceUUID, role: m.Role}
		for len(liveUUIDRole[rk]) > 0 {
			idx := liveUUIDRole[rk][0]
			liveUUIDRole[rk] = liveUUIDRole[rk][1:]
			if liveUsed[idx] {
				continue
			}
			liveUsed[idx] = true
			strip(i)
			break
		}
	}

	// Pass 1: keyless exact match (including content in full-text archives).
	for i := range out {
		if stripped[i] {
			continue
		}
		m := &out[i]
		if !hasMessageUsage(*m) || m.SourceUUID != "" || m.ClaudeMessageID != "" {
			continue
		}
		ek := makeKey(*m, !omitContent)
		for len(liveExact[ek]) > 0 {
			idx := liveExact[ek][0]
			liveExact[ek] = liveExact[ek][1:]
			if liveUsed[idx] {
				continue
			}
			liveUsed[idx] = true
			strip(i)
			break
		}
	}

	// Pass 2: keyless timestamped match ignoring mutable content (e.g., edited reply).
	if !omitContent {
		for i := range out {
			if stripped[i] {
				continue
			}
			m := &out[i]
			if !hasMessageUsage(*m) || m.SourceUUID != "" || m.ClaudeMessageID != "" || m.Timestamp == "" {
				continue
			}
			mk := makeKey(*m, false)
			for len(liveMeta[mk]) > 0 {
				idx := liveMeta[mk][0]
				liveMeta[mk] = liveMeta[mk][1:]
				if liveUsed[idx] {
					continue
				}
				liveUsed[idx] = true
				strip(i)
				break
			}
		}
	}

	// Pass 3: keyless timestamped match across a whole-quarter-hour timezone
	// correction (e.g., gptme v261->262 converting naive local timestamps to UTC).
	for i := range out {
		if stripped[i] {
			continue
		}
		m := &out[i]
		if !hasMessageUsage(*m) || m.SourceUUID != "" || m.ClaudeMessageID != "" || m.Timestamp == "" {
			continue
		}
		tk := makeKeyWithUsage(*m, normalizeTokenUsageJSON(m.TokenUsage), !omitContent, false)
		for _, idx := range liveTZ[tk] {
			if liveUsed[idx] {
				continue
			}
			if !timestampsDifferByTimezoneOffset(m.Timestamp, live[idx].Timestamp) {
				continue
			}
			liveUsed[idx] = true
			strip(i)
			break
		}
	}
	return out, strippedCount
}

// TrashLostPinsOnResyncTx keeps the original session in Trash when a rewind or parser upgrade drops a pinned message.
func (db *DB) TrashLostPinsOnResyncTx(ctx context.Context, tx *sql.Tx, sourcePath string) error {
	// Start from sessions that actually hold pins in old_db, and honor Codex
	// page remapping when _codex_page_metadata is present so a successfully
	// remapped pin does not create a spurious Trash copy.
	var hasCodexMap int
	if err := tx.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM sqlite_temp_master WHERE type IN ('table', 'view') AND name='_codex_page_metadata')`,
	).Scan(&hasCodexMap); err != nil {
		return fmt.Errorf("checking codex page remap table: %w", err)
	}
	oldActive := "1=1"
	if OldDBHasColumn(ctx, tx, "sessions", "deleted_at") {
		oldActive = "o.deleted_at IS NULL"
	}
	mapJoin := ""
	targetExpr := "o.id"
	if hasCodexMap != 0 {
		mapJoin = "LEFT JOIN _codex_page_metadata mapped ON mapped.source_id = o.id"
		targetExpr = "COALESCE(mapped.target_id, o.id)"
	}
	query := `
		WITH prior AS (
			SELECT o.id AS old_id, n.id AS target_id, p.note, p.created_at,
				COUNT(*) OVER (PARTITION BY o.id, p.note, p.created_at) AS expected
			FROM old_db.pinned_messages p
			JOIN old_db.messages m ON m.id = p.message_id AND m.session_id = p.session_id
			JOIN old_db.sessions o ON o.id = p.session_id
			` + mapJoin + `
			JOIN main.sessions n ON n.id = ` + targetExpr + `
			WHERE ` + oldActive + ` AND n.deleted_at IS NULL
		)
		SELECT DISTINCT old_id, target_id FROM prior
		WHERE NOT EXISTS (
			SELECT 1 FROM main.pinned_messages np
			JOIN main.messages nm ON nm.id = np.message_id
			WHERE np.note IS prior.note AND np.created_at = prior.created_at
			AND (
				np.session_id = prior.target_id
				OR (
					(
						(np.session_id > prior.target_id || ':replaced:' AND np.session_id < prior.target_id || ':replaced;')
						OR (np.session_id > prior.old_id || ':replaced:' AND np.session_id < prior.old_id || ':replaced;')
					)
					AND np.session_id NOT IN (SELECT id FROM old_db.sessions)
				)
			)
			GROUP BY np.session_id
			HAVING COUNT(*) >= prior.expected
		)`
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return fmt.Errorf("finding lost pins: %w", err)
	}
	defer rows.Close()
	type lostPinSession struct{ oldID, targetID string }
	var pairs []lostPinSession
	for rows.Next() {
		var pair lostPinSession
		if err := rows.Scan(&pair.oldID, &pair.targetID); err != nil {
			return fmt.Errorf("scanning lost pins: %w", err)
		}
		pairs = append(pairs, pair)
	}
	if err := rows.Err(); err != nil || len(pairs) == 0 {
		return err
	}
	old, err := OpenReadOnly(ctx, sourcePath)
	if err != nil {
		return err
	}
	defer old.Close()
	for _, pair := range pairs {
		if _, err := db.copyPriorSessionForLiveTx(ctx, tx, old, pair.oldID, pair.targetID, &RecallEvidenceRevocationEvents{}); err != nil {
			return fmt.Errorf("keeping pinned session %s: %w", pair.oldID, err)
		}
	}
	return nil
}

// replacedSessionCopyID names the trashed copy after its source and the replacement time.
func replacedSessionCopyID(id string, now time.Time) string {
	return id + ":replaced:" + now.UTC().Format("20060102T150405.000000000Z")
}

// sessionCopyWrite rekeys a stored session and its messages under copyID without the source file's identity.
func sessionCopyWrite(src Session, copyID string, msgs []Message) SessionBatchWrite {
	sess := src
	sess.ID = copyID
	sess.FilePath, sess.FileSize, sess.FileMtime = nil, nil, nil
	sess.FileInode, sess.FileDevice, sess.FileHash = nil, nil, nil
	rows := make([]Message, len(msgs))
	for i, m := range msgs {
		m.ID, m.SessionID = 0, copyID
		m.ToolCalls = copiedToolCalls(m.ToolCalls, copyID)
		rows[i] = m
	}
	return SessionBatchWrite{
		Session:           sess,
		Messages:          rows,
		DataVersion:       src.DataVersion,
		SkipSignalUpdates: true,
		ResultsFiltered:   true,
	}
}

func copiedToolCalls(calls []ToolCall, copyID string) []ToolCall {
	copies := slices.Clone(calls)
	for i := range copies {
		call := &copies[i]
		call.SessionID, call.MessageID = copyID, 0
		// A historical call must not claim the live child on link repair.
		call.SubagentSessionID = ""
		call.ResultEvents = slices.Clone(call.ResultEvents)
		for j := range call.ResultEvents {
			call.ResultEvents[j].SubagentSessionID = ""
		}
	}
	return copies
}

// retainPinnedPlaceholdersForUsageOnlyCopy ensures that every pinned message
// discarded by UsageOnlyMessages (such as user prompts for agents without
// reply boundaries) keeps a content-free placeholder row at its original
// ordinal so copySessionPinsTx never drops a valid pin.
func retainPinnedPlaceholdersForUsageOnlyCopy(
	projected, priorMsgs []Message, pins []savedPin, copyID string,
) []Message {
	present := make(map[int]bool, len(projected))
	for _, m := range projected {
		present[m.Ordinal] = true
	}
	priorByOrd := make(map[int]Message, len(priorMsgs))
	for _, m := range priorMsgs {
		priorByOrd[m.Ordinal] = m
	}
	var added []Message
	seen := make(map[int]bool)
	for _, pin := range pins {
		if pin.messageFound == 0 || present[pin.ordinal] || seen[pin.ordinal] {
			continue
		}
		orig, ok := priorByOrd[pin.ordinal]
		if !ok {
			continue
		}
		seen[pin.ordinal] = true
		added = append(added, Message{
			SessionID:  copyID,
			Ordinal:    orig.Ordinal,
			Role:       orig.Role,
			Timestamp:  orig.Timestamp,
			SourceUUID: orig.SourceUUID,
			SourceType: UsageReplyBoundarySource,
		})
	}
	if len(added) == 0 {
		return projected
	}
	merged := append(slices.Clone(projected), added...)
	slices.SortFunc(merged, func(a, b Message) int {
		return a.Ordinal - b.Ordinal
	})
	return merged
}

// copySessionPinsTx copies pins to the message at the same ordinal in another session.
func copySessionPinsTx(ctx context.Context, tx *sql.Tx, pins []savedPin, toID string, usageOnly bool) error {
	for _, pin := range pins {
		note := pin.note
		if usageOnly {
			note = nil
		}
		if _, err := tx.ExecContext(ctx, `
		INSERT INTO pinned_messages (session_id, message_id, ordinal, note, created_at)
		SELECT ?, cm.id, cm.ordinal, ?, ? FROM messages cm
		WHERE cm.session_id = ? AND cm.ordinal = ?`, toID, note, pin.createdAt, toID, pin.ordinal,
		); err != nil {
			return fmt.Errorf("copying pins to %s: %w", toID, err)
		}
	}
	return nil
}

func (db *DB) copyPriorSessionForLiveTx(ctx context.Context, tx *sql.Tx, source *DB, id, liveID string, pending *RecallEvidenceRevocationEvents) (string, error) {
	src, err := source.GetArtifactExportSession(ctx, id)
	if err != nil {
		return "", err
	}
	if src == nil {
		return "", fmt.Errorf("missing pinned session %s", id)
	}
	old, err := source.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return "", err
	}
	defer func() { _ = old.Rollback() }()
	var prior sessionCopyData
	if _, err := prior.read(ctx, old, id); err != nil {
		return "", err
	}
	prior.pins, err = savePinsTx(old, id, nil)
	if err != nil {
		return "", err
	}
	prior.pins = slices.DeleteFunc(prior.pins, func(pin savedPin) bool { return pin.messageFound == 0 })
	return db.writeTrashedSessionCopyForLiveTx(ctx, tx, ContextTransaction{Ctx: ctx, Tx: tx}, *src, liveID, prior, pending)
}
