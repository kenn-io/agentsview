package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"go.kenn.io/agentsview/internal/friction"
	"go.kenn.io/agentsview/internal/secrets"
	"go.kenn.io/agentsview/internal/signals"
)

// ToolCallSignalFact is the bounded per-call fact set the incremental signal
// maintainer reads inside the incremental write transaction. It mirrors the
// columns extractToolCallRows reads from stored rows, so facts the maintainer
// sees match a full recompute over GetAllMessages.
type ToolCallSignalFact struct {
	ResultContentLength  int
	ResultContentUnknown bool
	MessageOrdinal       int
	CallIndex            int
	ToolName             string
	Category             string
	InputJSON            string
	ResultContent        string
	EventStatus          string
	ToolUseID            string
}

// FindingDeleteKey addresses secret findings by their natural coordinates:
// every finding produced from a call's summarized result_content is removed
// when that call gains its first result event.
type FindingDeleteKey struct {
	MessageOrdinal int
	CallIndex      int
	LocationKind   string
}

// SignalDelta is the incremental signal/findings/state change applied inside
// the incremental write transaction, atomically with the message rows and
// the parser checkpoint.
type SignalDelta struct {
	ToolObservations  []ToolObservationDelta
	Update            SessionSignalUpdate
	InsertFindings    []SecretFinding
	DeleteFindingKeys []FindingDeleteKey
	// State is the post-delta compact state row to persist (SQLite-only).
	State *SessionSignalState
}

// ToolObservationDelta preserves call facts when only a crossing start's ending changes.
type ToolObservationDelta struct {
	MessageOrdinal int
	CallIndex      int
	Outcome        *string
	Repeat         *string
	SequenceEnding *string
}

// SessionSignalState is one session's persisted compact signal state row.
// TranscriptRevision and SignalVersion form the verification token: a state
// whose token disagrees with the stored rows must never be folded.
type SessionSignalState struct {
	SessionID          string
	State              []byte
	TranscriptRevision string
	SignalVersion      int
	UpdatedAt          string
}

// SessionSignalInputSnapshot is the complete session-row input set consumed
// by the full signal recompute. TranscriptRevision protects message and tool
// rows; the remaining fields protect metadata that can change without a
// transcript rewrite. A full recompute may publish only while every field
// still matches the snapshot it computed from.
type SessionSignalInputSnapshot struct {
	TranscriptRevision   string
	MessageCount         int
	Agent                string
	IsAutomated          bool
	EndedAt              string
	HasEndedAt           bool
	PeakContextTokens    int
	HasPeakContextTokens bool
	TerminationStatus    string
	ParentSessionID      string
	HasParentSessionID   bool
	RelationshipType     string
}

// SignalInputSnapshot returns the signal-driving session-row inputs from s.
func SignalInputSnapshot(s Session) (SessionSignalInputSnapshot, error) {
	if s.TranscriptRevision == nil {
		return SessionSignalInputSnapshot{}, fmt.Errorf(
			"session %s has no transcript revision", s.ID,
		)
	}
	snapshot := SessionSignalInputSnapshot{
		TranscriptRevision:   *s.TranscriptRevision,
		MessageCount:         s.MessageCount,
		Agent:                s.Agent,
		IsAutomated:          s.IsAutomated,
		PeakContextTokens:    s.PeakContextTokens,
		HasPeakContextTokens: s.HasPeakContextTokens,
	}
	if s.EndedAt != nil {
		snapshot.EndedAt = *s.EndedAt
		snapshot.HasEndedAt = true
	}
	if s.TerminationStatus != nil {
		snapshot.TerminationStatus = *s.TerminationStatus
	}
	if s.ParentSessionID != nil {
		snapshot.ParentSessionID = *s.ParentSessionID
		snapshot.HasParentSessionID = true
	}
	snapshot.RelationshipType = s.RelationshipType
	return snapshot, nil
}

// SignalMaintainer computes the incremental signal delta inside the
// incremental write transaction, after messages and result updates are
// applied but before the transaction commits. It may return a nil delta to
// decline maintenance: the write then invalidates the signal version as
// before and the caller debounces a full recompute.
type SignalMaintainer interface {
	MaintainTx(ctx context.Context, q SignalQuery) (*SignalDelta, error)
}

// SignalQuery is the read-only in-transaction view the maintainer uses.
// Every read reflects the transaction's uncommitted writes.
type SignalQuery interface {
	// Session returns the session row snapshot (signal columns plus the
	// outcome inputs). nil means the session row is gone.
	Session(ctx context.Context) (*Session, error)
	TranscriptRevision(ctx context.Context) (string, error)
	SignalState(ctx context.Context) (SessionSignalState, bool, error)
	// TrailingToolCalls returns the last n tool-call facts in
	// (message ordinal, call index) order, oldest first.
	TrailingToolCalls(ctx context.Context, n int) ([]ToolCallSignalFact, error)
	// ToolCallsByPosition returns the facts of the exact call occurrences
	// after the transaction's result updates.
	ToolCallsByPosition(
		ctx context.Context, positions []ToolCallPosition,
	) ([]ToolCallSignalFact, error)
	// CallResultEvents returns the stored result events of one call in
	// event_index order, after the transaction's updates.
	CallResultEvents(
		ctx context.Context, messageOrdinal, callIndex int,
	) ([]ToolResultEvent, error)
	// InsertedResultEvents returns only the result events this transaction
	// just inserted for the exact call occurrence, with their assigned event
	// indexes. Previously stored events already carry findings.
	InsertedResultEvents(position ToolCallPosition) []ToolResultEvent
	// MessageTokenUsageUpdated reports whether this transaction actually
	// changed the token metadata of the named committed message. Identical
	// replays must not fold the same token-drop compaction twice.
	MessageTokenUsageUpdated(ordinal int) bool
}

// signalTxQuery implements SignalQuery over the incremental write
// transaction.
type signalTxQuery struct {
	tx                          *sql.Tx
	sessionID                   string
	insertedResultEvents        map[ToolCallPosition][]ToolResultEvent
	updatedMessageUsageOrdinals map[int]struct{}
}

func (q signalTxQuery) Session(
	ctx context.Context,
) (*Session, error) {
	var s Session
	var isAutomated, hasPeak, hasToolCalls, hasContextData int
	var unstructuredStart int
	var cpMax sql.NullFloat64
	var healthScore sql.NullInt64
	var healthGrade, endedAt, signalsPending, termination sql.NullString
	err := q.tx.QueryRowContext(ctx, `
		SELECT message_count, is_automated, ended_at,
		       peak_context_tokens, has_peak_context_tokens,
		       tool_failure_signal_count, tool_retry_count,
		       edit_churn_count, consecutive_failure_max,
		       outcome, outcome_confidence, ended_with_role,
		       final_failure_streak, signals_pending_since,
		       compaction_count, mid_task_compaction_count,
		       context_pressure_max, health_score, health_grade,
		       has_tool_calls, has_context_data,
		       secret_leak_count, secrets_rules_version,
		       quality_signal_version, short_prompt_count,
		       unstructured_start, missing_success_criteria_count,
		       missing_verification_count, duplicate_prompt_count,
		       no_code_context_count, runaway_tool_loop_count, termination_status
		 FROM sessions WHERE id = ?`,
		q.sessionID,
	).Scan(
		&s.MessageCount, &isAutomated, &endedAt,
		&s.PeakContextTokens, &hasPeak,
		&s.ToolFailureSignalCount, &s.ToolRetryCount,
		&s.EditChurnCount, &s.ConsecutiveFailureMax,
		&s.Outcome, &s.OutcomeConfidence, &s.EndedWithRole,
		&s.FinalFailureStreak, &signalsPending,
		&s.CompactionCount, &s.MidTaskCompactionCount,
		&cpMax, &healthScore, &healthGrade,
		&hasToolCalls, &hasContextData,
		&s.SecretLeakCount, &s.SecretsRulesVersion,
		&s.QualitySignalVersion, &s.ShortPromptCount,
		&unstructuredStart, &s.MissingSuccessCriteriaCount,
		&s.MissingVerificationCount, &s.DuplicatePromptCount,
		&s.NoCodeContextCount, &s.RunawayToolLoopCount, &termination,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf(
			"loading session signal snapshot %s: %w", q.sessionID, err,
		)
	}
	if termination.Valid {
		s.TerminationStatus = &termination.String
	}
	s.ID = q.sessionID
	s.IsAutomated = isAutomated != 0
	s.HasPeakContextTokens = hasPeak != 0
	s.HasToolCalls = hasToolCalls != 0
	s.HasContextData = hasContextData != 0
	s.UnstructuredStart = unstructuredStart != 0
	if endedAt.Valid {
		s.EndedAt = &endedAt.String
	}
	if signalsPending.Valid {
		s.SignalsPendingSince = &signalsPending.String
	}
	if cpMax.Valid {
		v := cpMax.Float64
		s.ContextPressureMax = &v
	}
	if healthScore.Valid {
		v := int(healthScore.Int64)
		s.HealthScore = &v
	}
	if healthGrade.Valid {
		s.HealthGrade = &healthGrade.String
	}
	return &s, nil
}

func (q signalTxQuery) TranscriptRevision(
	ctx context.Context,
) (string, error) {
	var rev string
	if err := q.tx.QueryRowContext(ctx,
		`SELECT transcript_revision FROM sessions WHERE id = ?`,
		q.sessionID,
	).Scan(&rev); err != nil {
		return "", fmt.Errorf(
			"loading transcript revision %s: %w", q.sessionID, err,
		)
	}
	return rev, nil
}

func (q signalTxQuery) SignalState(
	ctx context.Context,
) (SessionSignalState, bool, error) {
	var st SessionSignalState
	err := q.tx.QueryRowContext(ctx, `
		SELECT state, transcript_revision, signal_version
		FROM session_signal_state WHERE session_id = ?`,
		q.sessionID,
	).Scan(&st.State, &st.TranscriptRevision, &st.SignalVersion)
	if errors.Is(err, sql.ErrNoRows) {
		return SessionSignalState{}, false, nil
	}
	if err != nil {
		return SessionSignalState{}, false, fmt.Errorf(
			"loading session signal state %s: %w", q.sessionID, err,
		)
	}
	st.SessionID = q.sessionID
	return st, true, nil
}

// Match OutcomeToolResultEvent for incremental signal updates.
const toolOutcomeStatusSQL = `COALESCE(outcome.status, ''), COALESCE(outcome.source, ''), COALESCE(outcome.content, '')`

const toolOutcomeJoinSQL = `LEFT JOIN tool_result_events outcome ON outcome.id = (
    SELECT tre.id
    FROM tool_result_events tre
    WHERE tre.session_id = tc.session_id
      AND tre.tool_call_message_ordinal = m.ordinal
      AND tre.call_index = COALESCE(tc.call_index, 0)
    ORDER BY CASE WHEN tre.source IN ('wait_output', 'subagent_notification') AND tre.status = 'errored'
             AND NOT EXISTS (
                 SELECT 1 FROM tool_result_events later
                 WHERE later.session_id = tre.session_id
                   AND later.tool_call_message_ordinal = tre.tool_call_message_ordinal
                   AND later.call_index = tre.call_index
                   AND later.agent_id IS tre.agent_id
                   AND (later.event_index, later.id) > (tre.event_index, tre.id)
             ) THEN 0 ELSE 1 END,
             tre.event_index DESC, tre.id DESC
    LIMIT 1
)`

func (q signalTxQuery) TrailingToolCalls(
	ctx context.Context, n int,
) ([]ToolCallSignalFact, error) {
	rows, err := q.tx.QueryContext(ctx, `
		SELECT m.ordinal, COALESCE(tc.call_index, 0),
		       tc.tool_name, tc.category, COALESCE(tc.input_json, ''),
		       `+ToolCallResultContentSQL("tc", "m.ordinal")+`,
		       COALESCE(tc.result_content_length, 0), COALESCE(tc.tool_use_id, ''),
		       `+toolOutcomeStatusSQL+`
		FROM tool_calls tc
		JOIN messages m ON m.id = tc.message_id
		`+toolOutcomeJoinSQL+`
		WHERE tc.session_id = ?
		ORDER BY m.ordinal DESC, tc.call_index DESC
		LIMIT ?`,
		q.sessionID, n,
	)
	if err != nil {
		return nil, fmt.Errorf(
			"loading trailing tool calls %s: %w", q.sessionID, err,
		)
	}
	defer rows.Close()
	facts := make([]ToolCallSignalFact, 0)
	for rows.Next() {
		var f ToolCallSignalFact
		var eventSource, eventContent string
		if err := rows.Scan(
			&f.MessageOrdinal, &f.CallIndex, &f.ToolName, &f.Category,
			&f.InputJSON, &f.ResultContent, &f.ResultContentLength, &f.ToolUseID, &f.EventStatus, &eventSource, &eventContent,
		); err != nil {
			return nil, fmt.Errorf(
				"scanning trailing tool call %s: %w", q.sessionID, err,
			)
		}
		f.EventStatus = friction.CodexPatchStatus(f.ToolName, eventSource, f.EventStatus, eventContent)
		facts = append(facts, f)
	}
	// The query orders descending for the LIMIT; reverse to chronological.
	for i, j := 0, len(facts)-1; i < j; i, j = i+1, j-1 {
		facts[i], facts[j] = facts[j], facts[i]
	}
	return facts, rows.Err()
}

func (q signalTxQuery) ToolCallsByPosition(
	ctx context.Context, positions []ToolCallPosition,
) ([]ToolCallSignalFact, error) {
	if len(positions) == 0 {
		return nil, nil
	}
	seen := make(map[ToolCallPosition]bool, len(positions))
	unique := make([]ToolCallPosition, 0, len(positions))
	for _, position := range positions {
		if seen[position] {
			continue
		}
		seen[position] = true
		unique = append(unique, position)
	}
	var facts []ToolCallSignalFact
	// Two parameters per position plus one session ID fit 499 positions
	// within the archive's 999-variable budget.
	for chunk := range slices.Chunk(unique, 499) {
		chunkFacts, err := q.toolCallsByPositionChunk(ctx, chunk)
		if err != nil {
			return nil, err
		}
		facts = append(facts, chunkFacts...)
	}
	return facts, nil
}

func (q signalTxQuery) toolCallsByPositionChunk(
	ctx context.Context, positions []ToolCallPosition,
) ([]ToolCallSignalFact, error) {
	// Materialize only requested occurrences. A cross-table OR predicate
	// leaves SQLite scanning every tool call in the session, even when the
	// requested message ordinals have an index.
	args := make([]any, 0, 1+2*len(positions))
	for _, position := range positions {
		args = append(args, position.MessageOrdinal, position.CallIndex)
	}
	args = append(args, q.sessionID)
	const eventCountSQL = `(SELECT COUNT(*) FROM (SELECT 1 FROM tool_result_events tre WHERE tre.session_id=tc.session_id AND tre.tool_call_message_ordinal=m.ordinal AND tre.call_index=COALESCE(tc.call_index,0) LIMIT 2))`
	rows, err := q.tx.QueryContext(ctx, `
		WITH wanted(message_ordinal, call_index) AS (
			VALUES `+multiRowPlaceholders(len(positions), 2)+`
		)
		SELECT m.ordinal, COALESCE(tc.call_index, 0),
		       tc.tool_name, tc.category, COALESCE(tc.input_json, ''),
		       `+ToolCallResultContentSQL("tc", "m.ordinal")+`,
		       COALESCE(tc.result_content_length, 0), COALESCE(tc.tool_use_id, ''),
		       `+toolOutcomeStatusSQL+`,
		       `+eventCountSQL+`
		FROM wanted
		JOIN messages m ON m.ordinal = wanted.message_ordinal
		JOIN tool_calls tc ON tc.message_id = m.id
		  AND COALESCE(tc.call_index, 0) = wanted.call_index
		`+toolOutcomeJoinSQL+`
		WHERE m.session_id = ? AND tc.session_id = m.session_id`,
		args...,
	)
	if err != nil {
		return nil, fmt.Errorf(
			"loading tool call facts %s: %w", q.sessionID, err,
		)
	}
	defer rows.Close()
	var facts []ToolCallSignalFact
	counts := make([]int, 0, len(positions))
	events := make([][]signals.ResultContentEvidence, 0, len(positions))
	for rows.Next() {
		var f ToolCallSignalFact
		count := 0
		var eventSource, eventContent string
		if err := rows.Scan(
			&f.MessageOrdinal, &f.CallIndex, &f.ToolName, &f.Category,
			&f.InputJSON, &f.ResultContent, &f.ResultContentLength, &f.ToolUseID, &f.EventStatus, &eventSource, &eventContent, &count,
		); err != nil {
			return nil, fmt.Errorf(
				"scanning tool call fact %s: %w", q.sessionID, err,
			)
		}
		f.EventStatus = friction.CodexPatchStatus(f.ToolName, eventSource, f.EventStatus, eventContent)
		facts = append(facts, f)
		counts = append(counts, count)
		evidence := make([]signals.ResultContentEvidence, 0)
		if count == 1 {
			evidence = []signals.ResultContentEvidence{{Content: eventContent}}
		}
		events = append(events, evidence)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	index := make(map[ToolCallPosition]int, len(facts))
	multiple := make([]ToolCallPosition, 0, len(facts))
	args = args[:0]
	for i, fact := range facts {
		if counts[i] > 1 {
			position := ToolCallPosition{MessageOrdinal: fact.MessageOrdinal, CallIndex: fact.CallIndex}
			multiple = append(multiple, position)
			index[position] = i
			args = append(args, position.MessageOrdinal, position.CallIndex)
			if err := ensureToolCallAgentStateTx(ctx, q.tx, q.sessionID, position); err != nil {
				return nil, err
			}
		}
	}
	if len(multiple) > 0 {
		args = append(args, q.sessionID)
		evidence, err := q.tx.QueryContext(ctx, `
		WITH wanted(message_ordinal, call_index) AS (VALUES `+multiRowPlaceholders(len(multiple), 2)+`)
		SELECT s.message_ordinal,s.call_index,s.agent_id,e.content
		FROM wanted JOIN tool_call_occurrence_agent_state s ON s.message_ordinal=wanted.message_ordinal AND s.call_index=wanted.call_index
		JOIN tool_result_events e ON e.session_id=s.session_id AND e.tool_call_message_ordinal=s.message_ordinal AND e.call_index=s.call_index AND e.event_index=s.latest_evidence_event_index
		WHERE s.session_id=?`, args...)
		if err != nil {
			return nil, err
		}
		defer evidence.Close()
		for evidence.Next() {
			var position ToolCallPosition
			var event signals.ResultContentEvidence
			if err := evidence.Scan(&position.MessageOrdinal, &position.CallIndex, &event.AgentID, &event.Content); err != nil {
				return nil, err
			}
			if i, ok := index[position]; ok {
				events[i] = append(events[i], event)
			}
		}
		if err := evidence.Err(); err != nil {
			return nil, err
		}
	}
	for i := range facts {
		facts[i].ResultContentUnknown = signals.ToolResultContentUnknown(facts[i].ResultContent, counts[i], events[i])
	}
	return facts, nil
}

func (q signalTxQuery) CallResultEvents(
	ctx context.Context, messageOrdinal, callIndex int,
) ([]ToolResultEvent, error) {
	rows, err := q.tx.QueryContext(ctx, `
		SELECT COALESCE(tool_use_id, ''), COALESCE(agent_id, ''),
		       COALESCE(subagent_session_id, ''), source, status,
		       content, content_length, COALESCE(timestamp, ''), event_index
		FROM tool_result_events
		WHERE session_id = ? AND tool_call_message_ordinal = ?
		  AND call_index = ?
		ORDER BY event_index, id`,
		q.sessionID, messageOrdinal, callIndex,
	)
	if err != nil {
		return nil, fmt.Errorf(
			"loading result events %s/%d/%d: %w",
			q.sessionID, messageOrdinal, callIndex, err,
		)
	}
	defer rows.Close()
	var events []ToolResultEvent
	for rows.Next() {
		var ev ToolResultEvent
		if err := rows.Scan(
			&ev.ToolUseID, &ev.AgentID, &ev.SubagentSessionID,
			&ev.Source, &ev.Status, &ev.Content, &ev.ContentLength,
			&ev.Timestamp, &ev.EventIndex,
		); err != nil {
			return nil, fmt.Errorf(
				"scanning result event %s: %w", q.sessionID, err,
			)
		}
		events = append(events, ev)
	}
	return events, rows.Err()
}

// InsertedResultEvents returns the result events this transaction inserted
// for one exact call occurrence.
func (q signalTxQuery) InsertedResultEvents(
	position ToolCallPosition,
) []ToolResultEvent {
	return q.insertedResultEvents[position]
}

func (q signalTxQuery) MessageTokenUsageUpdated(ordinal int) bool {
	_, ok := q.updatedMessageUsageOrdinals[ordinal]
	return ok
}

// TranscriptRevision returns a session's stored transcript revision. The
// incremental signal maintainer uses the pre-write value to verify the
// persisted state token before folding a delta.
func (db *DB) TranscriptRevision(ctx context.Context, sessionID string) (string, error) {
	var rev string
	if err := db.getReader().QueryRow(ctx,
		`SELECT transcript_revision FROM sessions WHERE id = ?`,
		sessionID,
	).Scan(&rev); err != nil {
		return "", fmt.Errorf(
			"loading transcript revision %s: %w", sessionID, err,
		)
	}
	return rev, nil
}

// SessionSecretsRulesVersion returns a session's stored secrets rules
// version. The incremental signal maintainer uses the pre-write value to
// verify the session was scanned at the current definite rules version
// before folding a delta: the write transaction blanks the column when it
// bumps the transcript revision, so only the pre-write value is meaningful.
func (db *DB) SessionSecretsRulesVersion(ctx context.Context, sessionID string) (string, error) {
	var ver string
	if err := db.getReader().QueryRow(ctx,
		`SELECT secrets_rules_version FROM sessions WHERE id = ?`,
		sessionID,
	).Scan(&ver); err != nil {
		return "", fmt.Errorf(
			"loading secrets rules version %s: %w", sessionID, err,
		)
	}
	return ver, nil
}

// GetSessionSignalState loads a session's compact signal state row.
// ok=false means no row exists.
func (db *DB) GetSessionSignalState(ctx context.Context,
	sessionID string,
) (SessionSignalState, bool, error) {
	var st SessionSignalState
	err := db.getReader().QueryRow(ctx, `
		SELECT state, transcript_revision, signal_version
		FROM session_signal_state WHERE session_id = ?`,
		sessionID,
	).Scan(&st.State, &st.TranscriptRevision, &st.SignalVersion)
	if errors.Is(err, sql.ErrNoRows) {
		return SessionSignalState{}, false, nil
	}
	if err != nil {
		return SessionSignalState{}, false, fmt.Errorf(
			"loading session signal state %s: %w", sessionID, err,
		)
	}
	st.SessionID = sessionID
	return st, true, nil
}

// UpsertSessionSignalState stores or replaces a session's compact signal
// state row. Full recompute paths call it after their signal columns
// commit so later incremental deltas can fold.
func (db *DB) UpsertSessionSignalState(ctx context.Context, st SessionSignalState) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	tx, err := db.getWriter().Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning signal state tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := upsertSessionSignalStateTx(ctx, tx, st); err != nil {
		return err
	}
	return tx.Commit()
}

// ReplaceSessionSignalsIfInputsMatch atomically publishes findings, aggregate
// columns, and compact incremental state for one coherent signal-input
// snapshot. An empty state omits incremental-state storage for providers that
// do not consume it. It returns false without modifying any rows when a concurrent
// writer changes either the transcript or metadata consumed by the recompute.
func (db *DB) ReplaceSessionSignalsIfInputsMatch(ctx context.Context,
	sessionID string,
	expected SessionSignalInputSnapshot,
	findings []SecretFinding,
	update SessionSignalUpdate,
	state SessionSignalState,
) (bool, error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	tx, err := db.getWriter().Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("beginning conditional signal recompute tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	matches, err := sessionSignalInputSnapshotMatchesTx(ctx,
		tx, sessionID, expected,
	)
	if err != nil || !matches {
		return false, err
	}
	if db.usageOnlyStorage() {
		update = usageOnlySignalUpdate()
		findings = nil
		state = SessionSignalState{}
		if err := settleUsageOnlySignalsTx(tx, sessionID); err != nil {
			return false, err
		}
	}

	if err := replaceSecretFindingsTx(
		tx, sessionID, findings, update.SecretLeakCount,
		update.SecretsRulesVersion,
	); err != nil {
		return false, err
	}
	if db.ArchiveContent().OmitsToolContent() {
		update.ToolObservations = []ToolObservation{}
	}
	if err := updateSessionSignalsTx(tx, sessionID, update); err != nil {
		return false, err
	}
	if len(state.State) > 0 {
		state.SessionID = sessionID
		state.TranscriptRevision = expected.TranscriptRevision
		if err := upsertSessionSignalStateTx(ctx, tx, state); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf(
			"committing conditional signal recompute %s: %w", sessionID, err,
		)
	}
	return true, nil
}

// ReplaceSessionSignalsIfRevision is retained for callers that only have a
// transcript token. New full-recompute code should use
// ReplaceSessionSignalsIfInputsMatch so metadata-only races are rejected too.
func (db *DB) ReplaceSessionSignalsIfRevision(ctx context.Context,
	sessionID, expectedRevision string,
	findings []SecretFinding,
	update SessionSignalUpdate,
	state SessionSignalState,
) (bool, error) {
	sess, err := db.GetSessionFull(ctx, sessionID)
	if err != nil {
		return false, err
	}
	if sess == nil || sess.TranscriptRevision == nil ||
		*sess.TranscriptRevision != expectedRevision {
		return false, nil
	}
	snapshot, err := SignalInputSnapshot(*sess)
	if err != nil {
		return false, err
	}
	return db.ReplaceSessionSignalsIfInputsMatch(ctx,
		sessionID, snapshot, findings, update, state,
	)
}

func sessionSignalInputSnapshotMatchesTx(ctx context.Context,
	tx *sql.Tx, sessionID string,
	expected SessionSignalInputSnapshot,
) (bool, error) {
	var (
		currentRevision string
		messageCount    int
		agent           string
		isAutomated     int
		endedAt         sql.NullString
		termination     sql.NullString
		peakTokens      int
		hasPeak         int
		parentSessionID sql.NullString
		relationship    string
	)
	err := tx.QueryRowContext(ctx, `
		SELECT transcript_revision, message_count, agent, is_automated, ended_at,
		       peak_context_tokens, has_peak_context_tokens, termination_status,
		       parent_session_id, relationship_type
		FROM sessions WHERE id = ?`, sessionID,
	).Scan(
		&currentRevision, &messageCount, &agent, &isAutomated, &endedAt,
		&peakTokens, &hasPeak, &termination, &parentSessionID, &relationship,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf(
			"loading signal input snapshot %s: %w", sessionID, err,
		)
	}
	current := SessionSignalInputSnapshot{
		TerminationStatus:    termination.String,
		TranscriptRevision:   currentRevision,
		MessageCount:         messageCount,
		Agent:                agent,
		IsAutomated:          isAutomated != 0,
		EndedAt:              endedAt.String,
		HasEndedAt:           endedAt.Valid,
		PeakContextTokens:    peakTokens,
		HasPeakContextTokens: hasPeak != 0,
		ParentSessionID:      parentSessionID.String,
		HasParentSessionID:   parentSessionID.Valid,
		RelationshipType:     relationship,
	}
	return current == expected, nil
}

func applySignalDeltaTx(ctx context.Context,
	tx *sql.Tx, sessionID string, d SignalDelta,
) error {
	for _, fact := range d.ToolObservations {
		if _, err := tx.ExecContext(ctx, `UPDATE tool_calls SET observed_outcome = COALESCE(?, observed_outcome), observed_repeat = COALESCE(?, observed_repeat), sequence_ending = ? WHERE session_id = ? AND call_index = ? AND message_id = (SELECT id FROM messages WHERE session_id = ? AND ordinal = ?)`, fact.Outcome, fact.Repeat, fact.SequenceEnding, sessionID, fact.CallIndex, sessionID, fact.MessageOrdinal); err != nil {
			return fmt.Errorf("updating incremental tool observations: %w", err)
		}
	}

	// Remove stale findings by natural coordinates, counting definite
	// removals toward the leak-count adjustment.
	deletedDefinite := 0
	for _, key := range d.DeleteFindingKeys {
		var n int
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM secret_findings
			WHERE session_id = ? AND message_ordinal = ?
			  AND COALESCE(call_index, -1) = ?
			  AND location_kind = ? AND confidence = ?`,
			sessionID, key.MessageOrdinal, key.CallIndex,
			key.LocationKind, secrets.ConfidenceDefinite,
		).Scan(&n); err != nil {
			return fmt.Errorf(
				"counting removed findings %s: %w", sessionID, err,
			)
		}
		deletedDefinite += n
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM secret_findings
			WHERE session_id = ? AND message_ordinal = ?
			  AND COALESCE(call_index, -1) = ?
			  AND location_kind = ?`,
			sessionID, key.MessageOrdinal, key.CallIndex,
			key.LocationKind,
		); err != nil {
			return fmt.Errorf(
				"deleting findings %s: %w", sessionID, err,
			)
		}
	}

	// Insert new findings, skipping rows an equivalent finding already
	// covers (idempotent replays of a result update). RowsAffected tells
	// which inserts actually landed, so the definite-leak adjustment
	// counts each finding once.
	addedDefinite := 0
	for i := range d.InsertFindings {
		f := &d.InsertFindings[i]
		// Unlike replaceSecretFindingsTx (which overrides RulesVersion
		// with the caller's stamp), this path inserts f.RulesVersion
		// verbatim. Default an un-stamped finding to the current definite
		// version so it stays visible to current-version listings.
		if f.RulesVersion == "" {
			f.RulesVersion = secrets.DefiniteRulesVersion()
		}
		res, err := tx.ExecContext(ctx, `
			INSERT INTO secret_findings (
				session_id, rule_name, confidence,
				location_kind, message_ordinal, call_index, event_index,
				match_start, match_end, match_index,
				redacted_match, rules_version
			)
			SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?
			WHERE NOT EXISTS (
				SELECT 1 FROM secret_findings
				WHERE session_id = ? AND rule_name = ?
				  AND location_kind = ? AND message_ordinal = ?
				  AND COALESCE(call_index, -1) = ?
				  AND COALESCE(event_index, -1) = ?
				  AND match_start = ? AND match_end = ?
			)`,
			sessionID, f.RuleName, f.Confidence,
			f.LocationKind, f.MessageOrdinal, f.CallIndex, f.EventIndex,
			f.MatchStart, f.MatchEnd, f.MatchIndex,
			f.RedactedMatch, f.RulesVersion,
			sessionID, f.RuleName,
			f.LocationKind, f.MessageOrdinal,
			coalesceInt(f.CallIndex, -1),
			coalesceInt(f.EventIndex, -1),
			f.MatchStart, f.MatchEnd,
		)
		if err != nil {
			return fmt.Errorf("inserting secret finding: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("counting inserted finding: %w", err)
		}
		if n > 0 && f.Confidence == secrets.ConfidenceDefinite {
			addedDefinite++
		}
	}

	// Adjust the leak count from the stored value.
	var currentLeak int
	if err := tx.QueryRowContext(ctx,
		`SELECT secret_leak_count FROM sessions WHERE id = ?`,
		sessionID,
	).Scan(&currentLeak); err != nil {
		return fmt.Errorf(
			"reading leak count %s: %w", sessionID, err,
		)
	}
	newLeak := currentLeak - deletedDefinite + addedDefinite
	newLeak = max(newLeak, 0)

	if err := updateSessionSignalsTx(tx, sessionID, d.Update); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE sessions
		SET secret_leak_count = ?, secrets_rules_version = ?
		WHERE id = ?`,
		newLeak, d.Update.SecretsRulesVersion, sessionID,
	); err != nil {
		return fmt.Errorf(
			"updating session secret columns %s: %w", sessionID, err,
		)
	}
	if d.State != nil {
		if err := upsertSessionSignalStateTx(ctx, tx, *d.State); err != nil {
			return err
		}
	}
	return nil
}

func coalesceInt(p *int, fallback int) int {
	if p == nil {
		return fallback
	}
	return *p
}

func upsertSessionSignalStateTx(ctx context.Context,
	tx *sql.Tx, st SessionSignalState,
) error {
	if st.UpdatedAt == "" {
		st.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO session_signal_state (
			session_id, state, transcript_revision, signal_version,
			updated_at
		) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(session_id) DO UPDATE SET
			state = excluded.state,
			transcript_revision = excluded.transcript_revision,
			signal_version = excluded.signal_version,
			updated_at = excluded.updated_at`,
		st.SessionID, st.State, st.TranscriptRevision,
		st.SignalVersion, st.UpdatedAt,
	); err != nil {
		return fmt.Errorf(
			"upserting session signal state %s: %w", st.SessionID, err,
		)
	}
	return nil
}
