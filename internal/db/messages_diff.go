// ABOUTME: Diff-based session message replacement: updates only the
// ABOUTME: rows that changed instead of delete+reinserting the session.
package db

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// diffDeleteChunkSize bounds IN(...) parameter lists when clearing
// tool rows for updated messages, mirroring the insert chunk limits.
const diffDeleteChunkSize = 500

// messageInsertArgs returns the values for insertMessageCols in
// declaration order. insertMessagesTx and the diff UPDATE share it
// so the persisted tuple has exactly one definition.
func messageInsertArgs(m Message) []any {
	dialogue, dialogueIsContent := StoredDialogue(m.Content, m.ThinkingText, m.DialogueText)
	usageOutputTokens, usageWebSearchRequests := storedMessageUsageCounters(string(m.TokenUsage))
	return []any{
		m.SessionID, m.Ordinal, m.Role, m.Content,
		m.ThinkingText, dialogue, dialogueIsContent,
		m.Timestamp, m.HasThinking, m.HasToolUse,
		m.ContentLength, m.IsSystem,
		m.Model, m.ReasoningEffort, string(m.TokenUsage),
		m.ContextTokens, m.OutputTokens, m.ProviderID,
		m.HasContextTokens, m.HasOutputTokens,
		m.ClaudeMessageID, m.ClaudeRequestID,
		m.SourceType, m.SourceSubtype, m.PromptSource, m.SourceUUID,
		m.SourceParentUUID, m.IsSidechain, m.IsCompactBoundary,
		usageOutputTokens, usageWebSearchRequests,
	}
}

// messageUpdateSetClause is the UPDATE assignment list derived from
// insertMessageCols, so the two can never drift apart.
var messageUpdateSetClause = func() string {
	cols := strings.Split(insertMessageCols, ",")
	parts := make([]string, 0, len(cols))
	for _, c := range cols {
		parts = append(parts, strings.TrimSpace(c)+" = ?")
	}
	return strings.Join(parts, ", ")
}()

// messageRowEqual reports whether two messages would persist the
// same message row, tool_calls rows, and tool_result_events rows.
// Both sides go through the same resolve helpers the insert path
// uses, so equality is defined on exactly the persisted tuples.
func messageRowEqual(a, b Message) bool {
	if a.DialogueText != b.DialogueText &&
		(a.DialogueText == nil || b.DialogueText == nil || *a.DialogueText != *b.DialogueText) {
		return false
	}
	if a.SessionID != b.SessionID || a.Ordinal != b.Ordinal ||
		a.Role != b.Role || a.Content != b.Content ||
		a.ThinkingText != b.ThinkingText || a.Timestamp != b.Timestamp ||
		a.HasThinking != b.HasThinking || a.HasToolUse != b.HasToolUse ||
		a.ContentLength != b.ContentLength || a.IsSystem != b.IsSystem ||
		a.Model != b.Model || a.ReasoningEffort != b.ReasoningEffort ||
		!bytes.Equal(a.TokenUsage, b.TokenUsage) ||
		a.ContextTokens != b.ContextTokens || a.OutputTokens != b.OutputTokens ||
		a.ProviderID != b.ProviderID ||
		a.HasContextTokens != b.HasContextTokens ||
		a.HasOutputTokens != b.HasOutputTokens ||
		a.ClaudeMessageID != b.ClaudeMessageID ||
		a.ClaudeRequestID != b.ClaudeRequestID ||
		a.SourceType != b.SourceType || a.SourceSubtype != b.SourceSubtype ||
		a.PromptSource != b.PromptSource || a.SourceUUID != b.SourceUUID ||
		a.SourceParentUUID != b.SourceParentUUID ||
		a.IsSidechain != b.IsSidechain ||
		a.IsCompactBoundary != b.IsCompactBoundary {
		return false
	}

	aCalls := resolveToolCalls([]Message{a}, []int64{0})
	bCalls := resolveToolCalls([]Message{b}, []int64{0})
	if len(aCalls) != len(bCalls) {
		return false
	}
	for i := range aCalls {
		if !toolCallRowEqual(aCalls[i], bCalls[i]) {
			return false
		}
	}

	aEvents := resolveToolResultEvents([]Message{a})
	bEvents := resolveToolResultEvents([]Message{b})
	if len(aEvents) != len(bEvents) {
		return false
	}
	for i := range aEvents {
		x, y := aEvents[i], bEvents[i]
		if x.SessionID != y.SessionID || x.MessageOrdinal != y.MessageOrdinal || x.CallIndex != y.CallIndex ||
			x.Event.ToolUseID != y.Event.ToolUseID || x.Event.AgentID != y.Event.AgentID ||
			x.Event.SubagentSessionID != y.Event.SubagentSessionID || x.Event.Source != y.Event.Source ||
			x.Event.Status != y.Event.Status || x.Event.Content != y.Event.Content ||
			x.Event.ContentLength != y.Event.ContentLength || x.Event.Timestamp != y.Event.Timestamp ||
			x.Event.EventIndex != y.Event.EventIndex || !bytes.Equal(x.Event.RawContentDigest, y.Event.RawContentDigest) {
			return false
		}
		if (x.Event.SummaryParticipates == nil) != (y.Event.SummaryParticipates == nil) ||
			(x.Event.SummaryParticipates != nil && *x.Event.SummaryParticipates != *y.Event.SummaryParticipates) {
			return false
		}
	}
	return true
}

// toolCallRowEqual compares the persisted tool_calls columns except
// message_id (rowid-derived on both sides of a diff).
func toolCallRowEqual(a, b ToolCall) bool {
	return a.SessionID == b.SessionID &&
		a.ToolName == b.ToolName &&
		a.Category == b.Category &&
		a.ToolUseID == b.ToolUseID &&
		a.InputJSON == b.InputJSON &&
		a.SkillName == b.SkillName &&
		a.ResultContentLength == b.ResultContentLength &&
		a.ResultContent == b.ResultContent &&
		a.SubagentSessionID == b.SubagentSessionID &&
		a.FilePath == b.FilePath &&
		a.CallIndex == b.CallIndex
}

type messageDiffUpdate struct {
	id  int64
	msg Message
}

type messageDiffPlan struct {
	updates            []messageDiffUpdate
	inserts            []Message
	unsafePinUpdateIDs []int64
}

// firstWrittenOrdinal returns the lowest ordinal the plan updates or
// inserts. ok is false when the plan writes nothing.
func (p messageDiffPlan) firstWrittenOrdinal() (int, bool) {
	from, ok := 0, false
	for _, u := range p.updates {
		if !ok || u.msg.Ordinal < from {
			from, ok = u.msg.Ordinal, true
		}
	}
	for _, m := range p.inserts {
		if !ok || m.Ordinal < from {
			from, ok = m.Ordinal, true
		}
	}
	return from, ok
}

// reconcileReplacedConversationTx reconciles the conversation index for a
// whole-session replacement. When the diff plan applies, rows below its first
// written ordinal persist unchanged, so only the rest of the session is
// reconciled and the unchanged rows keep their message IDs. Without that
// floor, a session that grew fails the unchanged-projection check and every
// row without a native source ID gets a new ID and a tombstone. Full
// replacements (truncations, reorders, rewrites) reconcile the whole session,
// as do sessions recovering from usage-only storage: their policy-gap rows can
// project messages the table no longer holds, or the session may have no
// projected rows at all, and the gap must be cleared by a complete projection.
func reconcileReplacedConversationTx(
	tx transactionQueries, sessionID string, msgs []Message,
	plan messageDiffPlan, useDiff, usageOnly bool,
) error {
	from, ok := plan.firstWrittenOrdinal()
	if useDiff && ok && !usageOnly {
		if err := tx.QueryRow(`SELECT NOT EXISTS(SELECT 1 FROM conversation_messages
		 WHERE session_id=? AND removed=0 AND gap='archive_content_excluded')
		 AND NOT EXISTS(SELECT 1 FROM conversation_session_changes
		 WHERE session_id=? AND gap='archive_content_excluded')`, sessionID, sessionID).Scan(&ok); err != nil {
			return err
		}
	}
	if useDiff && ok {
		tail := make([]Message, 0, len(msgs))
		for _, m := range msgs {
			if m.Ordinal >= from {
				tail = append(tail, m)
			}
		}
		return reconcileConversationRangeTx(tx, sessionID, tail, true, usageOnly, from)
	}
	return reconcileConversationMessagesTx(tx, sessionID, msgs, true, usageOnly)
}

// reconcileRewrittenConversationTx reconciles the conversation index for a
// writer that deletes and reinserts message rows. The rows the message diff
// planner would leave in place keep their IDs, as they do for diffed writes.
// Tool calls never reach the index, and staged writers keep tool results
// outside msgs, so the plan compares neither.
func reconcileRewrittenConversationTx(
	tx transactionQueries, sessionID string, stored, msgs []Message, usageOnly bool,
) error {
	withoutToolCalls := func(in []Message) []Message {
		out := make([]Message, len(in))
		for i, m := range in {
			m.ToolCalls = nil
			out[i] = m
		}
		return out
	}
	plan, ok := planSessionMessageDiff(withoutToolCalls(stored), withoutToolCalls(msgs))
	return reconcileReplacedConversationTx(tx, sessionID, msgs, plan, ok, usageOnly)
}

// planStoredMessageDiff loads the session's stored messages and
// plans an in-place diff against msgs. ok=false means the caller
// must use the full replace path; a load failure also degrades to
// full replace rather than failing the write.
func (db *DB) planStoredMessageDiff(
	ctx context.Context, sessionID string, msgs []Message,
) (messageDiffPlan, []Message, bool, bool) {
	stored, err := db.GetAllMessages(ctx, sessionID)
	if err != nil {
		return messageDiffPlan{}, nil, false, false
	}
	plan, useDiff := planSessionMessageDiff(stored, msgs)
	return plan, stored, useDiff, true
}

func transcriptMessagesEqual(stored, incoming []Message) bool {
	if len(stored) != len(incoming) {
		return false
	}
	byOrdinal := make(map[int]Message, len(stored))
	for _, msg := range stored {
		if _, exists := byOrdinal[msg.Ordinal]; exists {
			return false
		}
		byOrdinal[msg.Ordinal] = msg
	}
	seen := make(map[int]bool, len(incoming))
	for _, msg := range incoming {
		if seen[msg.Ordinal] {
			return false
		}
		seen[msg.Ordinal] = true
		old, exists := byOrdinal[msg.Ordinal]
		if !exists || !transcriptMessageEqual(old, msg) {
			return false
		}
	}
	return true
}

func dialogueMessagesChanged(stored, incoming []Message) bool {
	byOrdinal := make(map[int]*string, len(stored))
	for _, msg := range stored {
		byOrdinal[msg.Ordinal] = msg.DialogueText
	}
	for _, msg := range incoming {
		old := byOrdinal[msg.Ordinal]
		if old != msg.DialogueText &&
			(old == nil || msg.DialogueText == nil || *old != *msg.DialogueText) {
			return true
		}
	}
	return false
}

// transcriptMessagesGainSourceIDs reports whether incoming repeats stored
// except that rows stored without a source ID now carry one, and each such ID
// occurs once in incoming. These are the same messages after a parser starts
// keeping native IDs, so a caller can update them in place and keep their
// row IDs, pins, and notes.
func transcriptMessagesGainSourceIDs(stored, incoming []Message) bool {
	if len(stored) != len(incoming) {
		return false
	}
	byOrdinal := make(map[int]Message, len(stored))
	for _, msg := range stored {
		if _, exists := byOrdinal[msg.Ordinal]; exists {
			return false
		}
		byOrdinal[msg.Ordinal] = msg
	}
	counts := messageSourceUUIDCounts(incoming)
	seen := make(map[int]bool, len(incoming))
	gained := false
	for _, msg := range incoming {
		old, exists := byOrdinal[msg.Ordinal]
		if !exists || seen[msg.Ordinal] {
			return false
		}
		seen[msg.Ordinal] = true
		if old.SourceUUID == "" && msg.SourceUUID != "" {
			if counts[msg.SourceUUID] != 1 {
				return false
			}
			old.SourceUUID = msg.SourceUUID
			gained = true
		}
		if !transcriptMessageEqual(old, msg) {
			return false
		}
	}
	return gained
}

func transcriptMessageEqual(a, b Message) bool {
	comparableTranscriptMessage := func(msg Message) Message {
		msg.ID = 0
		msg.DialogueText = nil
		msg.ContentLength = 0
		msg.SourceType = ""
		msg.SourceParentUUID = ""
		msg.IsSidechain = false
		msg.ToolCalls = append([]ToolCall(nil), msg.ToolCalls...)
		for i := range msg.ToolCalls {
			msg.ToolCalls[i].ResultContentLength = 0
			msg.ToolCalls[i].ResultEvents = append(
				[]ToolResultEvent(nil),
				msg.ToolCalls[i].ResultEvents...,
			)
			for j := range msg.ToolCalls[i].ResultEvents {
				msg.ToolCalls[i].ResultEvents[j].ContentLength = 0
			}
		}
		return msg
	}
	return messageRowEqual(
		comparableTranscriptMessage(a),
		comparableTranscriptMessage(b),
	)
}

// planSessionMessageDiff classifies incoming messages against stored
// rows by ordinal. It refuses (ok=false) when the diff cannot be
// applied safely or profitably:
//   - a stored ordinal is absent from the incoming set (truncation
//     or reordering needs delete handling and pin re-matching);
//   - duplicate ordinals on either side;
//   - a changed row's source_uuid differs from the stored row's
//     (the ordinal now holds a different message, so pins must be
//     re-matched by source_uuid — full replace's job), unless the
//     stored row had none and gains one used once in incoming while
//     staying unchanged or completing its text;
//   - more than half the stored rows changed (an ordinal-shifting
//     rewrite, where full replace's source_uuid pin re-matching and
//     bulk FTS handling are the right tool). Rows that only gain a
//     source_uuid do not count: they cannot shift.
func planSessionMessageDiff(
	stored, incoming []Message,
) (messageDiffPlan, bool) {
	if len(stored) == 0 {
		return messageDiffPlan{}, false
	}
	byOrdinal := make(map[int]Message, len(stored))
	for _, m := range stored {
		if _, dup := byOrdinal[m.Ordinal]; dup {
			return messageDiffPlan{}, false
		}
		byOrdinal[m.Ordinal] = m
	}
	storedUUIDCounts := messageSourceUUIDCounts(stored)
	incomingUUIDCounts := messageSourceUUIDCounts(incoming)

	var plan messageDiffPlan
	shifting := 0
	seen := make(map[int]bool, len(incoming))
	for _, m := range incoming {
		if seen[m.Ordinal] {
			return messageDiffPlan{}, false
		}
		seen[m.Ordinal] = true
		old, exists := byOrdinal[m.Ordinal]
		switch {
		case !exists:
			plan.inserts = append(plan.inserts, m)
		case !messageRowEqual(old, m):
			gainsSourceUUID := old.SourceUUID == "" && m.SourceUUID != "" &&
				incomingUUIDCounts[m.SourceUUID] == 1
			if old.SourceUUID != m.SourceUUID && !gainsSourceUUID {
				return messageDiffPlan{}, false
			}
			withSourceUUID := old
			withSourceUUID.SourceUUID = m.SourceUUID
			onlyGainsSourceUUID := gainsSourceUUID && messageRowEqual(withSourceUUID, m)
			// A gained ID proves nothing about which message moved where,
			// so the row must be unchanged or the same reply completed.
			if gainsSourceUUID && !onlyGainsSourceUUID &&
				(old.Role != m.Role || !IsTextExtension(old.Content, m.Content)) {
				return messageDiffPlan{}, false
			}
			if !onlyGainsSourceUUID {
				shifting++
			}
			plan.updates = append(plan.updates, messageDiffUpdate{
				id:  old.ID,
				msg: m,
			})
			if !messagePinIdentityStable(
				old, m, storedUUIDCounts, incomingUUIDCounts,
			) {
				plan.unsafePinUpdateIDs = append(
					plan.unsafePinUpdateIDs, old.ID,
				)
			}
		}
	}
	for ord := range byOrdinal {
		if !seen[ord] {
			return messageDiffPlan{}, false
		}
	}
	if 2*shifting > len(stored) {
		return messageDiffPlan{}, false
	}
	return plan, true
}

func messageSourceUUIDCounts(msgs []Message) map[string]int {
	counts := make(map[string]int)
	for _, msg := range msgs {
		if msg.SourceUUID != "" {
			counts[msg.SourceUUID]++
		}
	}
	return counts
}

// IsTextExtension reports whether incoming completes stored: stored is a
// non-empty strict prefix of incoming. An empty stored text never qualifies,
// so a placeholder or policy-blanked row cannot claim arbitrary text.
func IsTextExtension(stored, incoming string) bool {
	return stored != "" && len(incoming) > len(stored) &&
		strings.HasPrefix(incoming, stored)
}

func messagePinIdentityStable(
	old, incoming Message,
	oldUUIDCounts, incomingUUIDCounts map[string]int,
) bool {
	if old.SourceUUID != "" &&
		old.SourceUUID == incoming.SourceUUID &&
		oldUUIDCounts[old.SourceUUID] == 1 &&
		incomingUUIDCounts[incoming.SourceUUID] == 1 {
		return true
	}
	if old.Ordinal != incoming.Ordinal || old.Role != incoming.Role {
		return false
	}
	if old.Content == incoming.Content {
		return true
	}
	// A content extension is the same message completed by a later
	// parse (e.g. a streamed partial response): the row keeps its
	// ordinal, role, and source uuid (the caller refuses uuid
	// changes), so the in-place update may retain the pin.
	return IsTextExtension(old.Content, incoming.Content)
}

// messageDiffNeedsPinRemapTx reports whether an in-place update would
// retain a pin on a row whose identity changed ambiguously. The caller
// can then use the full replacement path, which drops or remaps the pin
// through the guarded identity rules. Unpinned streaming updates retain
// the in-place path.
func messageDiffNeedsPinRemapTx(ctx context.Context,
	tx *sql.Tx, plan messageDiffPlan,
) (bool, error) {
	for start := 0; start < len(plan.unsafePinUpdateIDs); start += diffDeleteChunkSize {
		end := min(start+diffDeleteChunkSize, len(plan.unsafePinUpdateIDs))
		args := make([]any, 0, end-start)
		for _, id := range plan.unsafePinUpdateIDs[start:end] {
			args = append(args, id)
		}
		var exists int
		if err := tx.QueryRowContext(ctx,
			"SELECT EXISTS (SELECT 1 FROM pinned_messages "+
				"WHERE message_id IN ("+placeholderList(len(args))+"))",
			args...,
		).Scan(&exists); err != nil {
			return false, fmt.Errorf("checking diff pins: %w", err)
		}
		if exists != 0 {
			return true, nil
		}
	}
	return false, nil
}

// applySessionMessageDiffTx persists a planned diff: changed rows
// are updated in place (keeping rowids, so pins survive and the FTS
// triggers reindex only those rows), their tool rows are rebuilt,
// and new ordinals are inserted through the normal insert path.
func applySessionMessageDiffTx(ctx context.Context,
	tx *sql.Tx, sessionID string, plan messageDiffPlan,
) error {
	if len(plan.updates) > 0 {
		updateSQL := "UPDATE messages SET " +
			messageUpdateSetClause + " WHERE id = ?"
		ids := make([]int64, 0, len(plan.updates))
		ordinals := make([]int, 0, len(plan.updates))
		msgs := make([]Message, 0, len(plan.updates))
		for _, u := range plan.updates {
			args := append(messageInsertArgs(u.msg), u.id)
			if _, err := tx.ExecContext(ctx, updateSQL, args...); err != nil {
				return fmt.Errorf(
					"updating message ord=%d: %w",
					u.msg.Ordinal, err,
				)
			}
			ids = append(ids, u.id)
			ordinals = append(ordinals, u.msg.Ordinal)
			msgs = append(msgs, u.msg)
		}
		if err := deleteToolRowsForMessagesTx(ctx,
			tx, sessionID, ids, ordinals,
		); err != nil {
			return err
		}
		if err := insertToolCallsTx(
			tx, resolveToolCalls(msgs, ids),
		); err != nil {
			return err
		}
		if err := insertToolResultEventsTx(
			tx, resolveToolResultEvents(msgs),
		); err != nil {
			return err
		}
		if err := journalConversationToolSessionTx(tx, sessionID); err != nil {
			return err
		}
	}

	if len(plan.inserts) > 0 {
		ids, err := insertMessagesTx(tx, plan.inserts)
		if err != nil {
			return err
		}
		if err := insertToolCallsTx(
			tx, resolveToolCalls(plan.inserts, ids),
		); err != nil {
			return err
		}
		if err := insertToolResultEventsTx(
			tx, resolveToolResultEvents(plan.inserts),
		); err != nil {
			return err
		}
	}
	return nil
}

// deleteToolRowsForMessagesTx clears tool_calls and
// tool_result_events for the updated messages so their rebuilt rows
// cannot duplicate the stale ones.
func deleteToolRowsForMessagesTx(ctx context.Context,
	tx *sql.Tx, sessionID string, ids []int64, ordinals []int,
) error {
	for start := 0; start < len(ids); start += diffDeleteChunkSize {
		end := min(start+diffDeleteChunkSize, len(ids))

		idArgs := make([]any, 0, end-start)
		for _, id := range ids[start:end] {
			idArgs = append(idArgs, id)
		}
		// Agent-state rows use stable message/call coordinates. Clear every
		// occurrence owned by the messages being rebuilt so removed agents and
		// reused provider IDs cannot leave stale summary state.
		if _, err := tx.ExecContext(ctx,
			"DELETE FROM tool_call_occurrence_agent_state WHERE session_id = ?"+
				" AND message_ordinal IN ("+
				"SELECT ordinal FROM messages WHERE id IN ("+
				placeholderList(len(idArgs))+"))",
			append([]any{sessionID}, idArgs...)...,
		); err != nil {
			return fmt.Errorf(
				"deleting stale tool-call occurrence state: %w", err,
			)
		}
		if _, err := tx.ExecContext(ctx,
			"DELETE FROM tool_calls WHERE message_id IN ("+
				placeholderList(len(idArgs))+")",
			idArgs...,
		); err != nil {
			return fmt.Errorf("deleting stale tool_calls: %w", err)
		}

		ordArgs := make([]any, 0, 1+end-start)
		ordArgs = append(ordArgs, sessionID)
		for _, ord := range ordinals[start:end] {
			ordArgs = append(ordArgs, ord)
		}
		if _, err := tx.ExecContext(ctx,
			"DELETE FROM tool_result_events WHERE session_id = ?"+
				" AND tool_call_message_ordinal IN ("+
				placeholderList(len(ordArgs)-1)+")",
			ordArgs...,
		); err != nil {
			return fmt.Errorf(
				"deleting stale tool_result_events: %w", err,
			)
		}
	}
	return nil
}

func placeholderList(n int) string {
	return strings.TrimSuffix(
		strings.Repeat("?,", n), ",",
	)
}
