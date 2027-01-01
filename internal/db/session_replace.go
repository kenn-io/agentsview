package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/parser"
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
	copyMsgs, strippedMsgs := stripSharedKeylessMessageUsage(prior.messages, liveMessages, db.UsageOnlyStorage())
	copyEvents, changedEvents := filterSharedCopyUsageEvents(prior.events, liveEvents, src.ID, liveID, copyID)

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
	for _, m := range msgs {
		if len(m.TokenUsage) == 0 {
			continue
		}
		if m.HasOutputTokens {
			hasOut = true
			out += m.OutputTokens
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

func usageEventTotals(events []UsageEvent) (out int, hasOut bool, peak int, hasPeak bool) {
	for _, ev := range events {
		hasOut = true
		out += ev.OutputTokens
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
		return 0, false
	}
	return max(msgPeak, evPeak), true
}

func isPositionalDedupKey(key string) bool {
	return strings.HasPrefix(key, "gptme:") && strings.Contains(key, ":message:")
}

// isCumulativeSessionUsageEvent identifies whole-session aggregate events
// whose Source="session" row tracks cumulative totals for the entire session
// rather than an individual turn or prompt:
//   - "session:<nativeID>" (Roo Code, Vibe, Cline, Zed, Hermes, Kilo Legacy),
//     excluding Codebuff's last-prompt spend fallback (CostSource="session")
//   - "session:<nativeID>|..." (Crush, Goose, Fx per-model/aggregate totals)
//   - "kimi:session:<raw>" / "kimi-work:session:<raw>" (Kimi CLI & Kimi Work)
//   - "<nativeID>|usage|..." (Omnigent per-model session totals)
//
// Per-turn Source="session" rows (such as Grok's
// "session:<nativeID>:<turnKey>:<model>" and Kimi's "kimi:request:...") do not
// match so removed turns retain their tokens and costs on restore.
func isCumulativeSessionUsageEvent(ev UsageEvent, sessionID string) bool {
	if ev.Source != "session" || ev.MessageOrdinal != nil || ev.DedupKey == "" {
		return false
	}
	_, nativeID := parser.StripHostPrefix(sessionID)
	if nativeID == "" {
		return false
	}
	// Codebuff's legacy session-level fallback records the last prompt's spend
	// rather than a cumulative session total.
	if ev.CostSource == "session" && strings.HasPrefix(nativeID, "codebuff:") {
		return false
	}
	if ev.DedupKey == "session:"+nativeID ||
		strings.HasPrefix(ev.DedupKey, "session:"+nativeID+"|") ||
		strings.HasPrefix(ev.DedupKey, nativeID+"|usage|") {
		return true
	}
	for _, prefix := range []string{"kimi:", "kimi-work:"} {
		if raw, ok := strings.CutPrefix(nativeID, prefix); ok && raw != "" {
			return ev.DedupKey == prefix+"session:"+raw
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
//   - Whole-session cumulative events (Source="session", DedupKey="session:<id>",
//     used by Roo Code, Vibe, Cline, and Zed) remain on the live session and are
//     omitted from the trashed copy whenever the live session still carries a
//     cumulative total, preventing double-counting on restore without fabricating
//     residual deltas.
func filterSharedCopyUsageEvents(prior, live []UsageEvent, srcID, liveID, copyID string) ([]UsageEvent, bool) {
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
	hasLiveCumulative := false
	for i, ev := range live {
		vk := makeUsageEventValueKey(ev)
		liveExact[keyedValue{value: vk, dedupKey: ev.DedupKey}] = append(
			liveExact[keyedValue{value: vk, dedupKey: ev.DedupKey}], i,
		)
		liveByVal[vk] = append(liveByVal[vk], i)
		if isCumulativeSessionUsageEvent(ev, liveID) {
			hasLiveCumulative = true
		}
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

	// Pass 2: omit whole-session cumulative totals when the live session still
	// carries one, and allow keyless or shifted positional keys (such as
	// gptme's ordinal-based keys when an earlier turn is removed) to match an
	// unconsumed counterpart with identical values without merging distinct
	// provider IDs.
	var kept []UsageEvent
	for i, ev := range prior {
		if omitted[i] {
			continue
		}
		if hasLiveCumulative && isCumulativeSessionUsageEvent(ev, srcID) {
			changed = true
			continue
		}
		matched := false
		vk := makeUsageEventValueKey(ev)
		for _, idx := range liveByVal[vk] {
			if liveUsed[idx] {
				continue
			}
			liveKey := live[idx].DedupKey
			if ev.DedupKey != "" && liveKey != "" && ev.DedupKey != liveKey &&
				(!isPositionalDedupKey(ev.DedupKey) || !isPositionalDedupKey(liveKey)) {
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

type keylessMessageUsageKey struct {
	role, model, providerID, timestamp, tokenUsage, content string
}

// stripSharedKeylessMessageUsage clears token usage on prior messages that have
// no cross-session deduplication identity (SourceUUID or ClaudeMessageID) and
// match a billed message still present on the live session, so restoring the
// trashed copy never double-counts shared turns. When omitContent is true
// (usage-only storage), content is ignored so full-text prior messages still
// match content-stripped live messages.
func stripSharedKeylessMessageUsage(prior, live []Message, omitContent bool) ([]Message, int) {
	if len(prior) == 0 {
		return nil, 0
	}
	makeKey := func(m Message) keylessMessageUsageKey {
		content := m.Content
		if omitContent {
			content = ""
		}
		return keylessMessageUsageKey{
			role:       m.Role,
			model:      m.Model,
			providerID: m.ProviderID,
			timestamp:  m.Timestamp,
			tokenUsage: string(m.TokenUsage),
			content:    content,
		}
	}
	liveCounts := make(map[keylessMessageUsageKey]int)
	for _, m := range live {
		if len(m.TokenUsage) == 0 {
			continue
		}
		liveCounts[makeKey(m)]++
	}
	if len(liveCounts) == 0 {
		return prior, 0
	}
	out := slices.Clone(prior)
	strippedCount := 0
	for i := range out {
		m := &out[i]
		if len(m.TokenUsage) == 0 || m.SourceUUID != "" || m.ClaudeMessageID != "" {
			continue
		}
		key := makeKey(*m)
		if liveCounts[key] > 0 {
			liveCounts[key]--
			strippedCount++
			m.TokenUsage = nil
			m.OutputTokens = 0
			m.HasOutputTokens = false
			m.ContextTokens = 0
			m.HasContextTokens = false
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
