// ABOUTME: Diff-based session message replacement: updates only the
// ABOUTME: rows that changed instead of delete+reinserting the session.
package db

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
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
		m.SourceType, m.SourceSubtype, m.PromptSource, m.DirectSkills.Encode(), m.SourceUUID,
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
	return messageColumnsEqual(a, b) && messageToolsEqual(a, b)
}

func messageColumnsEqual(a, b Message) bool {
	return messageDialogueEqual(a, b) &&
		bytes.Equal(a.TokenUsage, b.TokenUsage) &&
		messageCoreColumnsEqual(a, b)
}

func messageDialogueEqual(a, b Message) bool {
	if a.DialogueText == b.DialogueText {
		return true
	}
	return a.DialogueText != nil && b.DialogueText != nil && *a.DialogueText == *b.DialogueText
}

func messageCoreColumnsEqual(a, b Message) bool {
	return a.SessionID == b.SessionID && a.Ordinal == b.Ordinal &&
		a.Role == b.Role && a.Content == b.Content &&
		a.ThinkingText == b.ThinkingText && a.Timestamp == b.Timestamp &&
		a.HasThinking == b.HasThinking && a.HasToolUse == b.HasToolUse &&
		a.ContentLength == b.ContentLength && a.IsSystem == b.IsSystem &&
		a.Model == b.Model && a.ReasoningEffort == b.ReasoningEffort &&
		a.ContextTokens == b.ContextTokens && a.OutputTokens == b.OutputTokens &&
		a.ProviderID == b.ProviderID &&
		a.HasContextTokens == b.HasContextTokens &&
		a.HasOutputTokens == b.HasOutputTokens &&
		a.ClaudeMessageID == b.ClaudeMessageID &&
		a.ClaudeRequestID == b.ClaudeRequestID &&
		a.SourceType == b.SourceType && a.SourceSubtype == b.SourceSubtype &&
		a.DirectSkills.Encode() == b.DirectSkills.Encode() &&
		a.PromptSource == b.PromptSource && a.SourceUUID == b.SourceUUID &&
		a.SourceParentUUID == b.SourceParentUUID &&
		a.IsSidechain == b.IsSidechain &&
		a.IsCompactBoundary == b.IsCompactBoundary
}

func messageToolsEqual(a, b Message) bool {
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
// message_id (rowid-derived on both sides of a diff), repository_touches
// (persisted in place by carryRepositoryTouches/saveObservedRepositoryTouches),
// and observed_outcome/observed_repeat/sequence_ending (persisted in place by
// updateToolObservationsTx when a caller supplies observations, and preserved
// when a caller omits them).
func toolCallRowEqual(a, b ToolCall) bool {
	return a.SessionID == b.SessionID &&
		a.ToolName == b.ToolName &&
		a.Category == b.Category &&
		a.ToolUseID == b.ToolUseID &&
		a.InputJSON == b.InputJSON &&
		a.payloadStripped == b.payloadStripped &&
		a.SkillName == b.SkillName &&
		a.ResultContentLength == b.ResultContentLength &&
		a.ResultContent == b.ResultContent &&
		a.SubagentSessionID == b.SubagentSessionID &&
		a.FilePath == b.FilePath &&
		a.CallIndex == b.CallIndex
}

func stringPtrEqual(a, b *string) bool {
	if a == b {
		return true
	}
	return a != nil && b != nil && *a == *b
}

func messageToolObservationsEqual(a, b Message) bool {
	if len(a.ToolCalls) == 0 && len(b.ToolCalls) == 0 {
		return true
	}
	aCalls := resolveToolCalls([]Message{a}, []int64{0})
	bCalls := resolveToolCalls([]Message{b}, []int64{0})
	if len(aCalls) != len(bCalls) {
		return false
	}
	for i := range aCalls {
		if aCalls[i].CallIndex != bCalls[i].CallIndex {
			return false
		}
		if !stringPtrEqual(aCalls[i].ObservedOutcome, bCalls[i].ObservedOutcome) ||
			!stringPtrEqual(aCalls[i].ObservedRepeat, bCalls[i].ObservedRepeat) ||
			!stringPtrEqual(aCalls[i].SequenceEnding, bCalls[i].SequenceEnding) {
			return false
		}
	}
	return true
}

// retainedToolObservationsMatch reports whether every stored tool_calls row
// that plan leaves in place already holds the observations applied to incoming.
// When true, the caller can skip updateToolObservationsTx after applying plan.
func retainedToolObservationsMatch(
	stored, incoming []Message, plan messageDiffPlan,
) bool {
	rebuilt := make(map[int]bool, len(plan.Updates))
	for _, u := range plan.Updates {
		if u.toolsChanged || !u.rowChanged {
			rebuilt[u.msg.Ordinal] = true
		}
	}
	incomingByOrdinal := make(map[int]Message, len(incoming))
	for _, m := range incoming {
		incomingByOrdinal[m.Ordinal] = m
	}
	for _, old := range stored {
		if rebuilt[old.Ordinal] || plan.deletes(old.Ordinal) {
			continue
		}
		cur, ok := incomingByOrdinal[old.Ordinal]
		if !ok {
			return false
		}
		if !messageToolObservationsEqual(old, cur) {
			return false
		}
	}
	return true
}

type messageUpdateKind uint8

const (
	messageUpdateFull messageUpdateKind = iota
	messageUpdateDialogueOnly
	messageUpdateTokenUsageOnly
	messageUpdateDialogueAndTokenUsage
)

type messageDiffUpdate struct {
	id           int64
	msg          Message
	rowChanged   bool
	toolsChanged bool
	// mayMovePin reports that the row's text changed, or that its time did and
	// no unique source ID shows that it is still the same message.
	mayMovePin bool
	updateKind messageUpdateKind
}

type messageDiffPlan struct {
	Updates []messageDiffUpdate
	inserts []Message
	// replaceFrom, when set, is the first ordinal whose stored rows the plan
	// deletes before it applies inserts. Updates all sit below it.
	replaceFrom *int
	// UnsafePinUpdateIDs lists stored rows that cannot keep a pin under the
	// plan: updated rows with an ambiguous identity and every deleted row.
	UnsafePinUpdateIDs []int64
	// replacesMessage reports an update that puts a different message, not a
	// completed one, on a stored row.
	replacesMessage bool
}

// deletes reports whether the plan deletes the stored row at ordinal.
func (p messageDiffPlan) deletes(ordinal int) bool {
	return p.replaceFrom != nil && ordinal >= *p.replaceFrom
}

// firstWrittenOrdinal returns the lowest ordinal the plan updates, deletes,
// or inserts. ok is false when the plan writes nothing.
func (p messageDiffPlan) firstWrittenOrdinal() (int, bool) {
	from, ok := 0, false
	if p.replaceFrom != nil {
		from, ok = *p.replaceFrom, true
	}
	for _, u := range p.Updates {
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
// whole-session replacement. A diff narrows projection to rows at or after its
// first write; the projector preserves matching IDs within that range. Full
// replacements and usage-only recovery reconcile all rows so policy gaps can
// be cleared.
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
	return ReconcileConversationMessagesTx(tx, sessionID, msgs, true, usageOnly)
}

// reconcileRewrittenConversationTx reconciles the conversation index for a
// writer that deletes and reinserts message rows. The rows the message diff
// planner would leave in place keep their IDs, as they do for diffed writes.
// Tool calls never reach the index, and staged writers keep tool results
// outside msgs, so the plan compares neither.
func reconcileRewrittenConversationTx(
	tx transactionQueries, sessionID string, stored, msgs []Message, usageOnly bool,
) error {
	if err := fillPendingConversationUsageKeysTx(tx, sessionID, math.MinInt); err != nil {
		return err
	}
	withoutToolCalls := func(in []Message) []Message {
		out := make([]Message, len(in))
		for i, m := range in {
			m.ToolCalls = nil
			out[i] = m
		}
		return out
	}
	plan, ok := PlanSessionMessageDiff(withoutToolCalls(stored), withoutToolCalls(msgs))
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
	plan, useDiff := PlanSessionMessageDiff(stored, msgs)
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
			msg.ToolCalls[i].RepositoryTouches = nil
			msg.ToolCalls[i].ObservedOutcome = nil
			msg.ToolCalls[i].ObservedRepeat = nil
			msg.ToolCalls[i].SequenceEnding = nil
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

// PlanSessionMessageDiff classifies incoming messages against stored
// rows by ordinal. It refuses (ok=false) when the diff cannot be
// applied safely or profitably:
//   - a stored ordinal is absent from the incoming set (truncation
//     or reordering needs delete handling and pin re-matching);
//   - duplicate ordinals on either side;
//   - a changed row's source_uuid differs from the stored row's
//     (the ordinal now holds a different message, so pins must be
//     re-matched by source_uuid — full replace's job), unless the
//     stored row had none and gains one used once in incoming while
//     keeping its role and content or completing its text;
//   - more than half the stored rows changed (an ordinal-shifting
//     rewrite, where full replace's source_uuid pin re-matching and
//     bulk FTS handling are the right tool). Rows that only gain a
//     source_uuid do not count: they cannot shift.
func PlanSessionMessageDiff(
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
	rendered := findRenderedMessages(incoming)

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
		default:
			rowChanged := !messageColumnsEqual(old, m)
			toolsChanged := !messageToolsEqual(old, m)
			if !rowChanged && !toolsChanged {
				continue
			}
			// When a message row itself changed, preserve the contract that
			// rewriting that row rebuilds its tool calls unless the incoming
			// tool calls already carry matching stored observations (as in a
			// scoped upgrade after ApplyToolObservations). Identical rows
			// (!rowChanged && !toolsChanged) still skip tool rewrites so
			// writers that omit observations never blank unchanged sessions.
			if rowChanged && !toolsChanged && !messageToolObservationsEqual(old, m) {
				toolsChanged = true
			}
			gainsSourceUUID := old.SourceUUID == "" && m.SourceUUID != "" &&
				incomingUUIDCounts[m.SourceUUID] == 1
			if old.SourceUUID != m.SourceUUID && !gainsSourceUUID {
				return messageDiffPlan{}, false
			}
			withSourceUUID := old
			withSourceUUID.SourceUUID = m.SourceUUID
			onlyGainsSourceUUID := gainsSourceUUID && messageRowEqual(withSourceUUID, m)
			// Only changes that replace the message body at an ordinal can
			// represent an ordinal-shifting rewrite. In-place metadata,
			// dialogue classification, or tool-metadata updates at the same
			// ordinal/role/content keep every row identity stable.
			rendersAgain := rendered.replaces(old, m)
			sameMessageBody := old.Role == m.Role &&
				(old.Content == m.Content || IsTextExtension(old.Content, m.Content) || rendersAgain)
			// A gained ID proves nothing about which message moved where,
			// so the row must keep its body or complete the same reply.
			if gainsSourceUUID && !sameMessageBody {
				return messageDiffPlan{}, false
			}
			if !onlyGainsSourceUUID && !sameMessageBody {
				shifting++
				plan.replacesMessage = true
			}
			updateKind := messageUpdateFull
			if rowChanged && messageCoreColumnsEqual(old, m) {
				dialogueChanged := !messageDialogueEqual(old, m)
				tokenUsageChanged := !bytes.Equal(old.TokenUsage, m.TokenUsage)
				switch {
				case dialogueChanged && tokenUsageChanged:
					updateKind = messageUpdateDialogueAndTokenUsage
				case dialogueChanged:
					updateKind = messageUpdateDialogueOnly
				case tokenUsageChanged:
					updateKind = messageUpdateTokenUsageOnly
				}
			}
			plan.Updates = append(plan.Updates, messageDiffUpdate{
				id:           old.ID,
				msg:          m,
				rowChanged:   rowChanged,
				toolsChanged: toolsChanged,
				mayMovePin: old.Content != m.Content && !rendersAgain || old.Timestamp != m.Timestamp &&
					(old.SourceUUID != m.SourceUUID || storedUUIDCounts[old.SourceUUID] != 1 ||
						incomingUUIDCounts[m.SourceUUID] != 1),
				updateKind: updateKind,
			})
			if !rendersAgain && !messagePinIdentityStable(
				old, m, storedUUIDCounts, incomingUUIDCounts,
			) {
				plan.UnsafePinUpdateIDs = append(
					plan.UnsafePinUpdateIDs, old.ID,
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

// planSessionMessageRewrite plans a whole-transcript replacement so that a
// stored row keeps its ID only while it holds the same message at the same
// ordinal. Appended messages are inserted and completed or reclassified ones
// are updated in place. When a message was inserted, removed, or replaced
// earlier in the transcript, the plan rewrites only the rows from the first
// one that differs. ok=false means no leading row can stay.
//
// A pinned row that may now hold another message needs the full replacement,
// which decides whether the pin moves or goes to Trash with the previous
// transcript.
func planSessionMessageRewrite(
	stored, incoming []Message, checkUndatedPins bool,
) (messageDiffPlan, bool) {
	plan, ok := planLeadingMessagesInPlace(stored, incoming)
	if !ok {
		return plan, false
	}
	for _, u := range plan.Updates {
		if u.mayMovePin {
			plan.UnsafePinUpdateIDs = append(plan.UnsafePinUpdateIDs, u.id)
		}
	}
	if checkUndatedPins {
		markPrecedingContextChangesForUndatedPins(stored, incoming, &plan)
	}
	return plan, true
}

func appendConversationTurnForDiff(h *OrdinaryPrefixHasher, m Message) {
	if m.Role != "user" && m.Role != "assistant" {
		return
	}
	h.Append(m.Role, m.Content)
}

// markPrecedingContextChangesForUndatedPins marks any retained undated,
// UUID-less stored row whose preceding user/assistant turn text changed in
// incoming (for example, when a replacement prompt extends an earlier prompt
// text). Reclassifying an unchanged row as system metadata does not change its
// text and keeps the in-place diff. Routing pinned rows whose preceding text
// changed through full pin restoration lets RestoreLegacyPinByRankTx decide
// whether the pin still identifies the same turn.
func markPrecedingContextChangesForUndatedPins(
	stored, incoming []Message, plan *messageDiffPlan,
) {
	hasUndated := false
	for _, old := range stored {
		if !plan.deletes(old.Ordinal) && old.SourceUUID == "" && old.Timestamp == "" {
			hasUndated = true
			break
		}
	}
	if !hasUndated {
		return
	}
	storedOrd := stored
	if !ordinalsAscend(storedOrd) {
		storedOrd = slices.Clone(stored)
		slices.SortFunc(storedOrd, func(a, b Message) int {
			return cmp.Compare(a.Ordinal, b.Ordinal)
		})
	}
	incomingOrd := incoming
	if !ordinalsAscend(incomingOrd) {
		incomingOrd = slices.Clone(incoming)
		slices.SortFunc(incomingOrd, func(a, b Message) int {
			return cmp.Compare(a.Ordinal, b.Ordinal)
		})
	}
	storedPrefix := NewOrdinaryPrefixHasher()
	incomingPrefix := NewOrdinaryPrefixHasher()
	inIdx := 0
	for _, old := range storedOrd {
		if plan.deletes(old.Ordinal) {
			break
		}
		for inIdx < len(incomingOrd) && incomingOrd[inIdx].Ordinal < old.Ordinal {
			appendConversationTurnForDiff(&incomingPrefix, incomingOrd[inIdx])
			inIdx++
		}
		if old.SourceUUID == "" && old.Timestamp == "" &&
			storedPrefix.Digest() != incomingPrefix.Digest() {
			plan.UnsafePinUpdateIDs = append(plan.UnsafePinUpdateIDs, old.ID)
		}
		appendConversationTurnForDiff(&storedPrefix, old)
	}
}

func planLeadingMessagesInPlace(
	stored, incoming []Message,
) (messageDiffPlan, bool) {
	if plan, ok := PlanSessionMessageDiff(stored, incoming); ok && !plan.replacesMessage {
		return plan, true
	}
	if len(stored) == 0 || !ordinalsAscend(stored) || !ordinalsAscend(incoming) {
		return messageDiffPlan{}, false
	}
	rendered := findRenderedMessages(incoming)
	keep := 0
	for keep < min(len(stored), len(incoming)) &&
		(holdsSameMessage(stored[keep], incoming[keep]) || rendered.replaces(stored[keep], incoming[keep])) {
		keep++
	}
	if keep == 0 {
		return messageDiffPlan{}, false
	}
	plan, ok := PlanSessionMessageDiff(stored[:keep], incoming[:keep])
	if !ok {
		return messageDiffPlan{}, false
	}
	from := stored[keep-1].Ordinal + 1
	plan.replaceFrom = &from
	plan.inserts = incoming[keep:]
	for _, old := range stored[keep:] {
		plan.UnsafePinUpdateIDs = append(plan.UnsafePinUpdateIDs, old.ID)
	}
	return plan, true
}

// ordinalsAscend reports whether every message has a higher ordinal than the
// one before it.
func ordinalsAscend(msgs []Message) bool {
	for i := 1; i < len(msgs); i++ {
		if msgs[i].Ordinal <= msgs[i-1].Ordinal {
			return false
		}
	}
	return true
}

// holdsSameMessage reports whether a stored row and an incoming message at the
// same ordinal are the same message, allowing a later parse to complete its
// text or change its metadata.
func holdsSameMessage(old, incoming Message) bool {
	return old.Ordinal == incoming.Ordinal &&
		old.SourceUUID == incoming.SourceUUID && old.Role == incoming.Role &&
		(old.Content == incoming.Content || IsTextExtension(old.Content, incoming.Content))
}

// renderedMessages finds incoming messages that the parser now shows with other
// text than an earlier version saved. Several messages can share the earlier
// text, so the time must tell them apart.
type renderedMessages map[renderedMessageKey]int

type renderedMessageKey struct {
	role, prior, timestamp string
	isSystem               bool
}

func findRenderedMessages(incoming []Message) renderedMessages {
	found := make(renderedMessages)
	for _, m := range incoming {
		text := m.PriorContent
		if text == "" {
			// An unchanged message can hold the same text at the same time.
			text = m.Content
		}
		found[renderedMessageKey{m.Role, text, m.Timestamp, m.IsSystem}]++
	}
	return found
}

// replaces reports whether incoming is the stored message old in its new text.
func (r renderedMessages) replaces(old, incoming Message) bool {
	return incoming.PriorContent != "" && incoming.PriorContent == old.Content && incoming.Ordinal == old.Ordinal &&
		incoming.Role == old.Role && incoming.IsSystem == old.IsSystem &&
		old.Timestamp != "" && incoming.Timestamp == old.Timestamp &&
		r[renderedMessageKey{old.Role, old.Content, old.Timestamp, old.IsSystem}] == 1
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

// chatGPTImageLink matches an image the ChatGPT importer stored in the
// asset store.
var chatGPTImageLink = regexp.MustCompile(`!\[image\]\(asset://[^)]*\)`)

// chatGPTImageSlot matches a stored image link or the placeholder for an
// image the import could not store.
var chatGPTImageSlot = regexp.MustCompile(
	chatGPTImageLink.String() + `|` + regexp.QuoteMeta(parser.ImageUnavailable),
)

// RestoresImages reports whether incoming replaces at least one missing
// image with a stored link. It must preserve existing links and text but
// may append text after the last image, such as attachment names.
func RestoresImages(stored, incoming string) bool {
	storedSlots := chatGPTImageSlot.FindAllStringIndex(stored, -1)
	incomingSlots := chatGPTImageSlot.FindAllStringIndex(incoming, -1)
	if len(storedSlots) != len(incomingSlots) {
		return false
	}
	restored := false
	storedAt, incomingAt := 0, 0
	for i, s := range storedSlots {
		in := incomingSlots[i]
		if stored[storedAt:s[0]] != incoming[incomingAt:in[0]] {
			return false
		}
		storedSlot, incomingSlot := stored[s[0]:s[1]], incoming[in[0]:in[1]]
		switch {
		case storedSlot == incomingSlot:
		case storedSlot == parser.ImageUnavailable &&
			incomingSlot != parser.ImageUnavailable:
			restored = true
		default:
			return false
		}
		storedAt, incomingAt = s[1], in[1]
	}
	return restored && strings.HasPrefix(incoming[incomingAt:], stored[storedAt:])
}

// CompletesText reports whether incoming text completes the stored text of
// the same message: it extends it (IsTextExtension) or restores images in it
// (RestoresImages).
func CompletesText(stored, incoming string) bool {
	return IsTextExtension(stored, incoming) || RestoresImages(stored, incoming)
}

// CompletesStoredText reports whether incoming completes the stored text of
// the same message, including earlier ChatGPT renderings that retained
// component markup or normalized punctuation inside code fences.
func CompletesStoredText(stored string, incoming Message) bool {
	n := parser.NormalizeUnicode(incoming.Content)
	return CompletesText(stored, incoming.Content) ||
		stored != "" && stored != incoming.Content &&
			(stored == incoming.PriorContent || CompletesText(stored, incoming.PriorContent) ||
				incoming.PriorContent != "" && (stored == n || CompletesText(stored, n)))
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
	for start := 0; start < len(plan.UnsafePinUpdateIDs); start += diffDeleteChunkSize {
		end := min(start+diffDeleteChunkSize, len(plan.UnsafePinUpdateIDs))
		args := make([]any, 0, end-start)
		for _, id := range plan.UnsafePinUpdateIDs[start:end] {
			args = append(args, id)
		}
		var exists int
		if err := tx.QueryRowContext(ctx,
			"SELECT EXISTS (SELECT 1 FROM pinned_messages "+
				"WHERE message_id IN ("+PlaceholderList(len(args))+"))",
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
// rows the plan replaces are deleted, and new ordinals are inserted
// through the normal insert path.
func applySessionMessageDiffTx(ctx context.Context,
	tx *sql.Tx, sessionID string, plan messageDiffPlan,
) error {
	if len(plan.Updates) > 0 {
		const (
			updateDialogueOnlySQL          = "UPDATE messages SET dialogue_text = ?, dialogue_is_content = ? WHERE id = ?"
			updateTokenUsageOnlySQL        = "UPDATE messages SET token_usage = ?, usage_output_tokens = ?, usage_web_search_requests = ? WHERE id = ?"
			updateDialogueAndTokenUsageSQL = "UPDATE messages SET dialogue_text = ?, dialogue_is_content = ?, token_usage = ?, usage_output_tokens = ?, usage_web_search_requests = ? WHERE id = ?"
		)
		updateSQL := "UPDATE messages SET " +
			messageUpdateSetClause + " WHERE id = ?"
		toolIDs := make([]int64, 0)
		toolOrdinals := make([]int, 0)
		toolMsgs := make([]Message, 0)
		for _, u := range plan.Updates {
			updateRow := u.rowChanged || !u.toolsChanged
			if updateRow {
				var err error
				switch u.updateKind {
				case messageUpdateDialogueOnly:
					dialogue, dialogueIsContent := StoredDialogue(u.msg.Content, u.msg.ThinkingText, u.msg.DialogueText)
					_, err = tx.ExecContext(ctx, updateDialogueOnlySQL, dialogue, dialogueIsContent, u.id)
				case messageUpdateTokenUsageOnly:
					usageOutputTokens, usageWebSearchRequests := storedMessageUsageCounters(string(u.msg.TokenUsage))
					_, err = tx.ExecContext(ctx, updateTokenUsageOnlySQL, string(u.msg.TokenUsage), usageOutputTokens, usageWebSearchRequests, u.id)
				case messageUpdateDialogueAndTokenUsage:
					dialogue, dialogueIsContent := StoredDialogue(u.msg.Content, u.msg.ThinkingText, u.msg.DialogueText)
					usageOutputTokens, usageWebSearchRequests := storedMessageUsageCounters(string(u.msg.TokenUsage))
					_, err = tx.ExecContext(ctx, updateDialogueAndTokenUsageSQL, dialogue, dialogueIsContent, string(u.msg.TokenUsage), usageOutputTokens, usageWebSearchRequests, u.id)
				default:
					args := append(messageInsertArgs(u.msg), u.id)
					_, err = tx.ExecContext(ctx, updateSQL, args...)
				}
				if err != nil {
					return fmt.Errorf(
						"updating message ord=%d: %w",
						u.msg.Ordinal, err,
					)
				}
			}
			if u.toolsChanged || !u.rowChanged {
				toolIDs = append(toolIDs, u.id)
				toolOrdinals = append(toolOrdinals, u.msg.Ordinal)
				toolMsgs = append(toolMsgs, u.msg)
			}
		}
		if len(toolIDs) > 0 {
			if err := deleteToolRowsForMessagesTx(ctx,
				tx, sessionID, toolIDs, toolOrdinals,
			); err != nil {
				return err
			}
			if err := insertToolCallsTx(
				tx, resolveToolCalls(toolMsgs, toolIDs),
			); err != nil {
				return err
			}
			if err := insertToolResultEventsTx(
				tx, resolveToolResultEvents(toolMsgs),
			); err != nil {
				return err
			}
			if err := journalConversationToolSessionTx(tx, sessionID); err != nil {
				return err
			}
		}
	}

	if plan.replaceFrom != nil {
		if err := deleteSessionMessagesFromTx(ctx, tx, sessionID, *plan.replaceFrom); err != nil {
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
				PlaceholderList(len(idArgs))+"))",
			append([]any{sessionID}, idArgs...)...,
		); err != nil {
			return fmt.Errorf(
				"deleting stale tool-call occurrence state: %w", err,
			)
		}
		if _, err := tx.ExecContext(ctx,
			"DELETE FROM tool_calls WHERE message_id IN ("+
				PlaceholderList(len(idArgs))+")",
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
				PlaceholderList(len(ordArgs)-1)+")",
			ordArgs...,
		); err != nil {
			return fmt.Errorf(
				"deleting stale tool_result_events: %w", err,
			)
		}
	}
	return nil
}

func PlaceholderList(n int) string {
	return strings.TrimSuffix(
		strings.Repeat("?,", n), ",",
	)
}
