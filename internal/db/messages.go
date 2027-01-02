package db

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log"
	"maps"
	"math"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/codemode"
	"go.kenn.io/agentsview/internal/stringutil"
)

var claudeHookSubtypeSQL = "('" + strings.Join(parser.ClaudeHookSubtypes(), "', '") + "')"

// CountsAsPromptSQL excludes tool results and harness deliveries from the
// messages Activity counts as typed. subtypeColumn is a trusted SQL column
// reference, optionally qualified.
func CountsAsPromptSQL(subtypeColumn string) string {
	return subtypeColumn + " NOT IN ('tool_result', '" + parser.SourceSubtypeHarnessMessage + "')"
}

// ExcludeClaudeHooksSQL excludes imported hooks while retaining other system rows.
// subtypeColumn is a trusted SQL column reference, optionally qualified.
func ExcludeClaudeHooksSQL(subtypeColumn string) string {
	return subtypeColumn + " NOT IN " + claudeHookSubtypeSQL
}

const (
	selectMessageCols = `id, session_id, ordinal, role, content,
		thinking_text, dialogue_text, dialogue_is_content, ` + SelectMessageMetadataCols

	// Bounded transcript loaders don't need the search projection.
	SelectTranscriptMessageCols = `id, session_id, ordinal, role, content,
		thinking_text, NULL AS dialogue_text, 0 AS dialogue_is_content, ` + SelectMessageMetadataCols

	SelectMessageMetadataCols = `COALESCE(timestamp, '') AS timestamp,
		has_thinking, has_tool_use, content_length,
		is_system,
		model, reasoning_effort, token_usage, context_tokens, output_tokens, provider_id,
		has_context_tokens, has_output_tokens,
		claude_message_id, claude_request_id,
		source_type, source_subtype, prompt_source, direct_skills, source_uuid,
		source_parent_uuid, is_sidechain, is_compact_boundary`

	insertMessageCols = `session_id, ordinal, role, content,
		thinking_text, dialogue_text, dialogue_is_content,
		timestamp, has_thinking, has_tool_use, content_length,
		is_system,
		model, reasoning_effort, token_usage, context_tokens, output_tokens, provider_id,
		has_context_tokens, has_output_tokens,
		claude_message_id, claude_request_id,
		source_type, source_subtype, prompt_source, direct_skills, source_uuid,
		source_parent_uuid, is_sidechain, is_compact_boundary,
		usage_output_tokens, usage_web_search_requests`

	// DefaultMessageLimit is the default number of messages returned.
	DefaultMessageLimit = 100
	// MaxMessageLimit is the maximum number of messages returned.
	MaxMessageLimit = 1000

	// Keep query parameter counts conservative so large sessions
	// do not exceed SQLite variable limits when hydrating tool calls.
	attachToolCallBatchSize = 500

	// Keep multi-row INSERT statements below SQLite's historic
	// 999-variable limit so binaries built against older SQLite
	// versions still work.
	messageInsertRowsPerStmt         = 30  // 33 params per row
	toolCallInsertRowsPerStmt        = 58  // 17 params per row
	toolResultEventInsertRowsPerStmt = 70  // 14 params per row
	toolCallAgentStateRowsPerStmt    = 142 // 7 params per row
)

// ToolCall represents a single tool invocation stored in
// the tool_calls table.
type ToolCall struct {
	usageTouchCandidate bool
	usageRebuildTouch   bool
	usageTouchReadOnly  bool
	ObservedOutcome     *string           `json:"-"`
	ObservedRepeat      *string           `json:"-"`
	SequenceEnding      *string           `json:"-"`
	MessageID           int64             `json:"-"`
	SessionID           string            `json:"-"`
	ToolName            string            `json:"tool_name"`
	Category            string            `json:"category"`
	ToolUseID           string            `json:"tool_use_id,omitempty"`
	InputJSON           string            `json:"input_json,omitempty"`
	FilePath            string            `json:"file_path,omitempty"`
	CallIndex           int               `json:"call_index"`
	SkillName           string            `json:"skill_name,omitempty"`
	ResultContentLength int               `json:"result_content_length,omitempty"`
	ResultContent       string            `json:"result_content,omitempty"`
	SubagentSessionID   string            `json:"subagent_session_id,omitempty"`
	ResultEvents        []ToolResultEvent `json:"result_events,omitempty"`
	// RepositoryTouches lists the repositories the call touched, in the
	// order observed; the last is the call's final touch.
	RepositoryTouches []export.ProjectReference `json:"-"`
	// Rendering is the exact text the parser inlined into the message
	// content for this call. It is consumed by the storage projection and
	// never persisted.
	Rendering       string `json:"-"`
	payloadStripped bool
	// Commands lists the shell commands a Codex code-mode script runs. It is
	// read from InputJSON when the call is encoded and never persisted.
	Commands []string `json:"commands,omitempty"`
}

// MarshalJSON adds Commands, leaving the stored script as the call's input.
func (c ToolCall) MarshalJSON() ([]byte, error) {
	type toolCallAlias ToolCall
	if c.ToolName == "exec" && !jsontext.Value(c.InputJSON).IsValid() {
		c.Commands = codemode.CodeModeCommands(c.InputJSON)
	}
	// Transcripts can hold broken characters in names and IDs.
	return json.Marshal(toolCallAlias(c), jsontext.AllowInvalidUTF8(true))
}

// ToolResult holds a tool_result content block for pairing.
type ToolResult struct {
	ToolUseID     string
	Source        string
	Status        string
	ContentLength int
	ContentRaw    string // raw JSON of the content field; decode lazily
	// ContentText takes the place of ContentRaw when the parser read the
	// result as text; see parser.ParsedToolResult.ContentText.
	ContentText string
}

// DecodedContent returns the result's display payload.
func (r ToolResult) DecodedContent() string {
	return parser.DecodedToolResultContent(r.ContentText, r.ContentRaw)
}

// ToolResultEvent represents a canonical chronological result update.
type ToolResultEvent struct {
	ToolUseID         string `json:"tool_use_id,omitempty"`
	AgentID           string `json:"agent_id,omitempty"`
	SubagentSessionID string `json:"subagent_session_id,omitempty"`
	Source            string `json:"source"`
	Status            string `json:"status"`
	Content           string `json:"content"`
	ContentLength     int    `json:"content_length"`
	Timestamp         string `json:"timestamp,omitempty"`
	EventIndex        int    `json:"event_index"`
	// Raw metadata is captured before sanitization or blocked-content removal.
	// NULL metadata on an older archive cannot reconstruct provider identity.
	RawContentDigest    []byte `json:"-"`
	SummaryParticipates *bool  `json:"-"`
}

// OutcomeToolResultEvent prefers an agent's unresolved wait failure.
// Otherwise it returns the last event.
func OutcomeToolResultEvent(events []ToolResultEvent) *ToolResultEvent {
	var outcome *ToolResultEvent
	seen := make(map[string]bool)
	for i := len(events) - 1; i >= 0; i-- {
		e := &events[i]
		if !seen[e.AgentID] && e.Status == "errored" && (e.Source == "wait_output" || e.Source == "subagent_notification") && (outcome == nil || e.AgentID < outcome.AgentID) {
			outcome = e
		}
		seen[e.AgentID] = true
	}
	if outcome == nil && len(events) > 0 {
		return &events[len(events)-1]
	}
	return outcome
}

// ErrToolResultMetadataMissing requires reparsing a source before appending
// results to a call whose archived events predate raw result metadata.
var ErrToolResultMetadataMissing = errors.New("tool result raw metadata missing")

const toolResultMetadataMissingSQL = `SELECT EXISTS (
	SELECT 1 FROM tool_result_events
	WHERE session_id = ? AND tool_call_message_ordinal = ? AND call_index = ?
	  AND (summary_participates IS NULL OR raw_content_digest IS NULL) = 1
)`

// HasMissingToolResultMetadata reports whether a target call needs a source
// reparse before late results can be deduplicated by their raw provider bytes.
// Each target probes the metadata index; unrelated calls are not scanned.
func (db *DB) HasMissingToolResultMetadata(
	ctx context.Context, sessionID string, positions []ToolCallPosition,
) (bool, error) {
	for _, position := range positions {
		var missing bool
		if err := db.Reader().QueryRowContext(ctx, toolResultMetadataMissingSQL,
			sessionID, position.MessageOrdinal, position.CallIndex,
		).Scan(&missing); err != nil {
			return false, fmt.Errorf("checking tool result metadata for %s/%s: %w",
				sessionID, formatToolCallPosition(position), err)
		}
		if missing {
			return true, nil
		}
	}
	return false, nil
}

// PrepareToolResultEvent records provider identity and summary participation
// while Content still contains raw provider bytes. Call this before sanitizing
// or blanking newly parsed events, never to infer metadata for archived rows.
func PrepareToolResultEvent(event *ToolResultEvent) {
	if event.RawContentDigest == nil {
		// Hash in bounded chunks: converting a large result string directly
		// to []byte allocates a second payload on the serialized write path.
		h := sha256.New()
		var chunk [4096]byte
		for content := event.Content; len(content) > 0; {
			n := copy(chunk[:], content)
			_, _ = h.Write(chunk[:n])
			content = content[n:]
		}
		event.RawContentDigest = h.Sum(nil)
	}
	if event.SummaryParticipates == nil {
		event.SummaryParticipates = new(strings.TrimSpace(event.Content) != "")
	}
}

func formatToolCallPosition(position ToolCallPosition) string {
	return fmt.Sprintf("%d/%d", position.MessageOrdinal, position.CallIndex)
}

// summarizeToolCallFromStateTx assembles the result summary for one tool
// call from the per-call agent state table. Participation was captured on
// the raw events, before content sanitization or category blocking. Reading
// only the distinct agents avoids rescanning the call's event history on
// each late update.
func summarizeToolCallFromStateTx(ctx context.Context,
	tx *sql.Tx, sessionID string, position ToolCallPosition,
) (string, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT s.agent_id, e.content
		 FROM tool_call_occurrence_agent_state s
		 JOIN tool_result_events e
		   ON e.session_id = s.session_id
		  AND e.tool_call_message_ordinal = s.message_ordinal
		  AND e.call_index = s.call_index
		  AND e.event_index = s.latest_event_index
		 WHERE s.session_id = ? AND s.message_ordinal = ? AND s.call_index = ?
		 ORDER BY s.first_event_index`,
		sessionID, position.MessageOrdinal, position.CallIndex,
	)
	if err != nil {
		return "", fmt.Errorf(
			"loading agent state for %s/%s: %w",
			sessionID, formatToolCallPosition(position), err,
		)
	}
	defer rows.Close()
	var orderedAgents []string
	latest := make(map[string]string)
	lastAnon := ""
	hasAnon := false
	for rows.Next() {
		var agentID, content string
		if err := rows.Scan(&agentID, &content); err != nil {
			_ = rows.Close()
			return "", fmt.Errorf(
				"scanning agent state for %s/%s: %w",
				sessionID, formatToolCallPosition(position), err,
			)
		}
		if agentID == "" {
			hasAnon = true
			lastAnon = content
			continue
		}
		if _, ok := latest[agentID]; !ok {
			orderedAgents = append(orderedAgents, agentID)
		}
		latest[agentID] = content
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return "", fmt.Errorf(
			"reading agent state for %s/%s: %w",
			sessionID, formatToolCallPosition(position), err,
		)
	}
	if err := rows.Close(); err != nil {
		return "", fmt.Errorf(
			"closing agent state for %s/%s: %w",
			sessionID, formatToolCallPosition(position), err,
		)
	}
	if len(latest) <= 1 {
		if len(latest) == 1 {
			var summary string
			for _, content := range latest {
				summary = content
			}
			if hasAnon {
				return summary + "\n\n" + lastAnon, nil
			}
			return summary, nil
		}
		return lastAnon, nil
	}
	parts := make([]string, 0, len(orderedAgents))
	for _, agentID := range orderedAgents {
		parts = append(parts, agentID+":\n"+latest[agentID])
	}
	if hasAnon {
		parts = append(parts, lastAnon)
	}
	return strings.Join(parts, "\n\n"), nil
}

// summarizeToolCallLengthFromStateTx returns the byte length of the summary
// summarizeToolCallFromStateTx would assemble, without materializing the
// contents. Blocked-category rows store blank content but keep their
// content_length, so this reconstructs the original summary length — agent
// labels and separators included — instead of the zero the blanked display
// summary would report. It must stay structurally identical to
// summarizeToolCallFromStateTx: a change to either assembly rule must update
// both.
func summarizeToolCallLengthFromStateTx(ctx context.Context,
	tx *sql.Tx, sessionID string, position ToolCallPosition,
) (int, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT s.agent_id, e.content_length
		 FROM tool_call_occurrence_agent_state s
		 JOIN tool_result_events e
		   ON e.session_id = s.session_id
		  AND e.tool_call_message_ordinal = s.message_ordinal
		  AND e.call_index = s.call_index
		  AND e.event_index = s.latest_event_index
		 WHERE s.session_id = ? AND s.message_ordinal = ? AND s.call_index = ?
		 ORDER BY s.first_event_index`,
		sessionID, position.MessageOrdinal, position.CallIndex,
	)
	if err != nil {
		return 0, fmt.Errorf(
			"loading agent state lengths for %s/%s: %w",
			sessionID, formatToolCallPosition(position), err,
		)
	}
	defer rows.Close()
	var orderedAgents []string
	latest := make(map[string]int)
	lastAnonLen := 0
	hasAnon := false
	for rows.Next() {
		var agentID string
		var contentLength int
		if err := rows.Scan(&agentID, &contentLength); err != nil {
			_ = rows.Close()
			return 0, fmt.Errorf(
				"scanning agent state lengths for %s/%s: %w",
				sessionID, formatToolCallPosition(position), err,
			)
		}
		if agentID == "" {
			hasAnon = true
			lastAnonLen = contentLength
			continue
		}
		if _, ok := latest[agentID]; !ok {
			orderedAgents = append(orderedAgents, agentID)
		}
		latest[agentID] = contentLength
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, fmt.Errorf(
			"reading agent state lengths for %s/%s: %w",
			sessionID, formatToolCallPosition(position), err,
		)
	}
	if err := rows.Close(); err != nil {
		return 0, fmt.Errorf(
			"closing agent state lengths for %s/%s: %w",
			sessionID, formatToolCallPosition(position), err,
		)
	}
	switch {
	case len(latest) == 0:
		return lastAnonLen, nil
	case len(latest) == 1:
		var total int
		for _, length := range latest {
			total = length
		}
		if hasAnon {
			total += 2 + lastAnonLen
		}
		return total, nil
	default:
		total := 0
		for _, agentID := range orderedAgents {
			total += len(agentID) + 2 + latest[agentID]
		}
		total += 2 * (len(orderedAgents) - 1)
		if hasAnon {
			total += 2 + lastAnonLen
		}
		return total, nil
	}
}

// A NULL coordinate means initialized without retained evidence; -1 means legacy state.
func EnsureToolCallAgentStateTx(ctx context.Context, tx *sql.Tx, sessionID string, position ToolCallPosition) error {
	var exists, uninitialized bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tool_call_occurrence_agent_state WHERE session_id=? AND message_ordinal=? AND call_index=?), EXISTS(SELECT 1 FROM tool_call_occurrence_agent_state WHERE session_id=? AND message_ordinal=? AND call_index=? AND latest_evidence_event_index=-1)`, sessionID, position.MessageOrdinal, position.CallIndex, sessionID, position.MessageOrdinal, position.CallIndex).Scan(&exists, &uninitialized); err != nil {
		return err
	}
	if exists && !uninitialized {
		return nil
	}
	return backfillToolCallAgentStateTx(ctx, tx, sessionID, position)
}

// backfillToolCallAgentStateTx rebuilds the per-call agent state rows
// from the stored events. It runs once per call for sessions written
// before the state table existed or through the staged publish; after
// that, every late result update reads only the state table.
func backfillToolCallAgentStateTx(ctx context.Context,
	tx *sql.Tx, sessionID string, position ToolCallPosition,
) error {
	messageOrdinal := position.MessageOrdinal
	callIndex := position.CallIndex
	rows, err := tx.QueryContext(ctx,
		`SELECT COALESCE(agent_id, ''), event_index, content, COALESCE(summary_participates, 0), raw_content_digest IS NOT NULL
		 FROM tool_result_events
		 WHERE session_id = ? AND tool_call_message_ordinal = ?
		   AND call_index = ?
		 ORDER BY event_index, id`,
		sessionID, messageOrdinal, callIndex,
	)
	if err != nil {
		return fmt.Errorf(
			"backfilling agent state for %s/%s: %w",
			sessionID, formatToolCallPosition(position), err,
		)
	}
	defer rows.Close()
	type stateRow struct {
		firstIndex    int
		latestIndex   int
		evidenceIndex *int
	}
	latest := make(map[string]stateRow)
	for rows.Next() {
		var agentID string
		var eventIndex int
		var content string
		var participates, metadata bool
		if err := rows.Scan(
			&agentID, &eventIndex, &content, &participates, &metadata,
		); err != nil {
			_ = rows.Close()
			return fmt.Errorf(
				"backfill scan for %s/%s: %w",
				sessionID, formatToolCallPosition(position), err,
			)
		}
		key := strings.TrimSpace(agentID)
		entry, ok := latest[key]
		if !ok {
			entry.firstIndex, entry.latestIndex = -1, -1
		}
		if participates && metadata {
			if entry.firstIndex == -1 {
				entry.firstIndex = eventIndex
			}
			entry.latestIndex = eventIndex
		}
		if strings.TrimSpace(content) != "" {
			entry.evidenceIndex = new(eventIndex)
		}
		latest[key] = entry
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf(
			"backfill read for %s/%s: %w",
			sessionID, formatToolCallPosition(position), err,
		)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf(
			"backfill close for %s/%s: %w",
			sessionID, formatToolCallPosition(position), err,
		)
	}
	args := make([]any, 0, len(latest)*7)
	for key, entry := range latest {
		args = append(args,
			sessionID, position.MessageOrdinal, position.CallIndex, key,
			entry.firstIndex, entry.latestIndex, entry.evidenceIndex,
		)
	}
	for chunk := range slices.Chunk(args, toolCallAgentStateRowsPerStmt*7) {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO tool_call_occurrence_agent_state
				(session_id, message_ordinal, call_index, agent_id,
				 first_event_index, latest_event_index, latest_evidence_event_index)
			 VALUES `+MultiRowPlaceholders(len(chunk)/7, 7)+`
			 ON CONFLICT(session_id, message_ordinal, call_index, agent_id)
			 DO UPDATE SET first_event_index = excluded.first_event_index, latest_event_index = excluded.latest_event_index, latest_evidence_event_index = excluded.latest_evidence_event_index`,
			chunk...,
		); err != nil {
			return fmt.Errorf(
				"backfilling tool_call_agent_state (%d rows): %w",
				len(chunk)/7, err,
			)
		}
	}
	return nil
}

// Message represents a row in the messages table.
type Message struct {
	ID        int64  `json:"id"`
	SessionID string `json:"session_id"`
	Ordinal   int    `json:"ordinal"`
	Role      string `json:"role"`
	Content   string `json:"content"`
	// DialogueText is content without inline thinking and tool renderings,
	// nil means unclassified, including v4 imports. Search falls back to
	// Content; dialogue-only exports report a coverage gap instead.
	DialogueText *string `json:"-"`
	// ThinkingText holds the concatenated text of all thinking
	// blocks for this message; "" if none.
	ThinkingText      string         `json:"thinking_text"`
	Timestamp         string         `json:"timestamp"`
	HasThinking       bool           `json:"has_thinking"`
	HasToolUse        bool           `json:"has_tool_use"`
	ContentLength     int            `json:"content_length"`
	Model             string         `json:"model"`
	ReasoningEffort   string         `json:"reasoning_effort,omitempty"`
	ProviderID        string         `json:"provider_id,omitempty"`
	TokenUsage        jsontext.Value `json:"token_usage,omitempty"`
	ContextTokens     int            `json:"context_tokens"`
	OutputTokens      int            `json:"output_tokens"`
	HasContextTokens  bool           `json:"has_context_tokens"`
	HasOutputTokens   bool           `json:"has_output_tokens"`
	ClaudeMessageID   string         `json:"claude_message_id,omitempty"`
	ClaudeRequestID   string         `json:"claude_request_id,omitempty"`
	ToolCalls         []ToolCall     `json:"tool_calls,omitempty"`
	ToolResults       []ToolResult   `json:"-"`         // transient, for pairing
	PriorContent      string         `json:"-"`         // transient: parser.ParsedMessage.PriorContent
	IsSystem          bool           `json:"is_system"` // persisted, filters search/analytics
	SourceType        string         `json:"source_type,omitempty"`
	SourceSubtype     string         `json:"source_subtype,omitempty"`
	PromptSource      string         `json:"prompt_source,omitempty"`
	SourceUUID        string         `json:"source_uuid,omitempty"`
	SourceParentUUID  string         `json:"source_parent_uuid,omitempty"`
	IsSidechain       bool           `json:"is_sidechain,omitempty"`
	IsCompactBoundary bool           `json:"is_compact_boundary,omitempty"`

	DirectSkills SkillInvocations `json:"-"`

	legacyPinOrdinal *int

	Images []parser.MessageImage `json:"-"` // transient prompt image bytes
}

type ModelCount struct {
	Model string
	Count int
}

// SetLegacyPinOrdinal links a newly identified message to its old pin during
// replacement. The ordinal is local to this archive and excluded from content hashes.
func SetLegacyPinOrdinal(m *Message, ordinal int) {
	m.legacyPinOrdinal = &ordinal
}

// TokenPresence reports whether context/output token fields were
// present in stored message metadata. It preserves explicit flags,
// falls back to non-zero numeric values for legacy rows, and inspects
// raw token_usage payload keys to preserve zero-valued coverage.
func (m Message) TokenPresence() (bool, bool) {
	return parser.InferTokenPresence(
		m.TokenUsage, m.ContextTokens, m.OutputTokens,
		m.HasContextTokens, m.HasOutputTokens,
	)
}

// GetMessages returns paginated messages for a session.
// from: starting ordinal (inclusive)
// limit: max messages to return
// asc: true for ascending ordinal order, false for descending
func (db *DB) GetMessages(
	ctx context.Context,
	sessionID string, from, limit int, asc bool,
) ([]Message, error) {
	return getMessagesWith(ctx, db.Reader(), sessionID, from, limit, asc)
}

// MessageSnapshot reads messages from one read-only transaction, so every
// page sees the same transcript while sync keeps writing the archive.
// While a snapshot is open, read through it instead of the DB: the snapshot
// holds a reader connection, and a DB read paused by an archive swap would
// keep that connection from draining until the swap gives up.
type MessageSnapshot struct {
	Tx *sql.Tx
}

// BeginMessageSnapshot starts a MessageSnapshot. Close it when done.
func (db *DB) BeginMessageSnapshot(ctx context.Context) (*MessageSnapshot, error) {
	tx, err := db.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("beginning message snapshot: %w", err)
	}
	return &MessageSnapshot{Tx: tx}, nil
}

// GetMessages works like DB.GetMessages, reading from the snapshot.
func (s *MessageSnapshot) GetMessages(
	ctx context.Context,
	sessionID string, from, limit int, asc bool,
) ([]Message, error) {
	return getMessagesWith(ctx, s.Tx, sessionID, from, limit, asc)
}

// GetUsageEvents works like DB.GetUsageEvents, reading from the snapshot.
func (s *MessageSnapshot) GetUsageEvents(
	ctx context.Context, sessionID string,
) ([]UsageEvent, error) {
	return UsageEventsWithQuerier(ctx, s.Tx, sessionID, 0)
}

// SortedUsageEventFingerprints works like DB.SortedUsageEventFingerprints,
// reading from the snapshot.
func (s *MessageSnapshot) SortedUsageEventFingerprints(
	ctx context.Context, sessionIDs []string,
	normalizeTimestamp func(string) string,
) (map[string]string, error) {
	return UsageEventFingerprintsWithQuerier(
		ctx, s.Tx, sessionIDs, normalizeTimestamp, true,
	)
}

// LegacyVSCodeReplyAnchors reads request anchors from the publication snapshot.
func (s *MessageSnapshot) LegacyVSCodeReplyAnchors(sessionID string) ([]LegacyVSCodeReplyAnchor, error) {
	return LoadLegacyVSCodeReplyAnchorsTx(s.Tx, "main", sessionID)
}

// Close ends the snapshot. A snapshot whose context already ended has
// nothing left to release.
func (s *MessageSnapshot) Close() error {
	if err := s.Tx.Rollback(); !errors.Is(err, sql.ErrTxDone) {
		return err
	}
	return nil
}

func getMessagesWith(
	ctx context.Context, q MessageRowsQuerier,
	sessionID string, from, limit int, asc bool,
) ([]Message, error) {
	if limit <= 0 || limit > MaxMessageLimit {
		limit = DefaultMessageLimit
	}

	dir := "ASC"
	op := ">="
	if !asc {
		dir = "DESC"
		op = "<="
	}

	query := fmt.Sprintf(`
		SELECT %s
		FROM messages
		WHERE session_id = ? AND ordinal %s ?
		ORDER BY ordinal %s
		LIMIT ?`, selectMessageCols, op, dir)

	rows, err := q.QueryContext(
		ctx, query, sessionID, from, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("querying messages: %w", err)
	}
	defer rows.Close()
	msgs, err := ScanMessages(rows)
	if err != nil {
		return nil, err
	}
	if err := attachToolCallsWithQuerier(ctx, q, msgs); err != nil {
		return nil, err
	}
	return msgs, nil
}

// MessageWindow parameterises GetMessagesWindow. Exactly one retrieval
// mode: Around non-nil = symmetric window; otherwise linear from/limit.
type MessageWindow struct {
	From   *int
	Limit  int
	Asc    bool
	Around *int
	Before int // used only with Around; default handled by caller
	After  int
	Roles  []string // empty = all roles
	// ExcludeSystem hides system messages before counting Around neighbors, keeping the anchor.
	ExcludeSystem bool
	// CompactBoundaryOnly limits linear reads to compact-boundary rows.
	CompactBoundaryOnly bool
	// ObservedRevision, when non-nil, receives the session transcript
	// revision from the same statement as the message rows. An empty
	// result leaves it unset; the caller does not pay for a second query.
	ObservedRevision *string
}

// GetMessagesWindow returns messages for a session using either linear
// pagination (mirroring GetMessages, optionally role-filtered) or a
// symmetric window centered on an ordinal (Around/Before/After). Around
// mode always includes the anchor row even when its own role is excluded
// by Roles; the before/after counts are taken after applying the role
// filter, so they count role-matching messages rather than raw ordinal
// distance from the anchor.
func (db *DB) GetMessagesWindow(
	ctx context.Context, sessionID string, w MessageWindow,
) ([]Message, error) {
	if w.Around != nil {
		return db.getMessagesAroundAnchor(ctx, sessionID, w)
	}
	from := 0
	if w.From != nil {
		from = *w.From
	}
	if w.ObservedRevision == nil && len(w.Roles) == 0 && !w.CompactBoundaryOnly {
		return db.GetMessages(ctx, sessionID, from, w.Limit, w.Asc)
	}
	return db.getMessagesLinear(ctx, sessionID, from, w)
}

// getMessagesLinear is GetMessages plus an optional "AND role IN (...)"
// predicate. It reads the session transcript revision in the same
// statement as the page.
func (db *DB) getMessagesLinear(
	ctx context.Context, sessionID string, from int, w MessageWindow,
) ([]Message, error) {
	limit := w.Limit
	if limit <= 0 || limit > MaxMessageLimit {
		limit = DefaultMessageLimit
	}
	dir, op := "ASC", ">="
	if !w.Asc {
		dir, op = "DESC", "<="
	}
	roleClause, roleArgs := roleFilterClause(w.Roles)
	if w.CompactBoundaryOnly {
		roleClause += " AND is_compact_boundary = 1"
	}
	query := fmt.Sprintf(`
		SELECT %s, %s
		FROM messages
		WHERE session_id = ? AND ordinal %s ?%s
		ORDER BY ordinal %s
		LIMIT ?`, sqliteRevisionCol, selectMessageCols, op, roleClause, dir)
	args := append([]any{sessionID, sessionID, from}, roleArgs...)
	args = append(args, limit)
	msgs, err := QueryMessagesWithRevision(
		ctx, db.Reader().QueryContext, ScanMessages, w.ObservedRevision, query, args...,
	)
	if err != nil {
		return nil, fmt.Errorf("querying messages: %w", err)
	}
	if err := db.attachToolCalls(ctx, msgs); err != nil {
		return nil, err
	}
	return msgs, nil
}

// sqliteRevisionCol selects the session transcript revision as a window
// statement's first column; it binds the session ID once more, ahead of
// the statement's other arguments.
const sqliteRevisionCol = `(SELECT transcript_revision FROM sessions WHERE id = ?)`

// getMessagesAroundAnchor implements MessageWindow's Around mode: the
// before, anchor, and after rows merged into one ascending slice. The
// anchor rows have no role predicate so the anchor row is always present;
// before/after apply the role filter (when set) before taking Before/After
// rows, so the counts reflect role-matching messages, not raw ordinals.
//
// The window runs as one statement that also selects the session
// transcript revision, so a sync that replaces the session's messages
// lands entirely before or after the read, and the reported revision
// describes every returned row.
func (db *DB) getMessagesAroundAnchor(
	ctx context.Context, sessionID string, w MessageWindow,
) ([]Message, error) {
	anchor := *w.Around
	roleClause, roleArgs := roleFilterClause(w.Roles)
	if w.ExcludeSystem {
		roleClause += " AND is_system = 0 AND " + SystemPrefixSQL("content", "role")
	}
	query := fmt.Sprintf(`
		SELECT %[1]s, w.*
		FROM (
			SELECT * FROM (
				SELECT %[2]s FROM messages
				WHERE session_id = ? AND ordinal < ?%[3]s
				ORDER BY ordinal DESC LIMIT ?)
			UNION ALL
			SELECT %[2]s FROM messages WHERE session_id = ? AND ordinal = ?
			UNION ALL
			SELECT * FROM (
				SELECT %[2]s FROM messages
				WHERE session_id = ? AND ordinal > ?%[3]s
				ORDER BY ordinal ASC LIMIT ?)
		) AS w
		ORDER BY w.ordinal`, sqliteRevisionCol, selectMessageCols, roleClause)
	args := append([]any{sessionID, sessionID, anchor}, roleArgs...)
	args = append(args, max(w.Before, 0), sessionID, anchor, sessionID, anchor)
	args = append(args, roleArgs...)
	args = append(args, max(w.After, 0))
	msgs, err := QueryMessagesWithRevision(
		ctx, db.Reader().QueryContext, ScanMessages, w.ObservedRevision, query, args...,
	)
	if err != nil {
		return nil, fmt.Errorf("querying around-window messages: %w", err)
	}
	if err := db.attachToolCalls(ctx, msgs); err != nil {
		return nil, err
	}
	return msgs, nil
}

// roleFilterClause returns an "AND role IN (...)" clause and its bind
// args for the given roles, or ("", nil) when roles is empty.
func roleFilterClause(roles []string) (string, []any) {
	if len(roles) == 0 {
		return "", nil
	}
	placeholders := make([]string, len(roles))
	args := make([]any, len(roles))
	for i, r := range roles {
		placeholders[i] = "?"
		args[i] = r
	}
	return " AND role IN (" + strings.Join(placeholders, ",") + ")", args
}

// GetAllMessages returns all messages for a session ordered by ordinal.
func (db *DB) GetAllMessages(
	ctx context.Context, sessionID string,
) ([]Message, error) {
	db.MessagesLoads.Add(1)
	return AllMessagesWithQuerier(ctx, db.Reader(), sessionID, selectMessageCols)
}

func AllMessagesWithQuerier(ctx context.Context, q MessageRowsQuerier, sessionID, columns string) ([]Message, error) {
	rows, err := q.QueryContext(ctx, fmt.Sprintf(`
		SELECT %s
		FROM messages
		WHERE session_id = ?
		ORDER BY ordinal ASC`, columns), sessionID)
	if err != nil {
		return nil, fmt.Errorf("querying all messages: %w", err)
	}
	defer rows.Close()
	msgs, err := ScanMessages(rows)
	if err != nil {
		return nil, err
	}
	if err := attachToolCallsWithQuerier(ctx, q, msgs); err != nil {
		return nil, err
	}
	return msgs, nil
}

// ListMessageSourceUUIDs returns the non-empty source_uuid values of a
// session's messages, in ordinal order. The sync engine uses it to verify
// that a truncated shared-container reparse still contains every archived
// message before letting it replace the stored transcript.
func (db *DB) ListMessageSourceUUIDs(
	ctx context.Context, sessionID string,
) ([]string, error) {
	rows, err := db.Reader().QueryContext(ctx, `
		SELECT source_uuid
		FROM messages
		WHERE session_id = ? AND source_uuid != ''
		ORDER BY ordinal ASC`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("querying message source uuids: %w", err)
	}
	defer rows.Close()
	var uuids []string
	for rows.Next() {
		var uuid string
		if err := rows.Scan(&uuid); err != nil {
			return nil, fmt.Errorf("scanning message source uuid: %w", err)
		}
		uuids = append(uuids, uuid)
	}
	return uuids, rows.Err()
}

func (db *DB) GetResumeModelCounts(
	ctx context.Context, sessionID string,
) ([]ModelCount, error) {
	rows, err := db.Reader().QueryContext(ctx, `
		SELECT model, COUNT(*)
		FROM messages
		WHERE session_id = ?
			AND role = 'assistant'
			AND model != ''
			AND model != '<synthetic>'
		GROUP BY model`,
		sessionID,
	)
	if err != nil {
		return nil, fmt.Errorf("querying resume model counts: %w", err)
	}
	defer rows.Close()
	var counts []ModelCount
	for rows.Next() {
		var count ModelCount
		if err := rows.Scan(&count.Model, &count.Count); err != nil {
			return nil, fmt.Errorf("scanning resume model count: %w", err)
		}
		counts = append(counts, count)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating resume model counts: %w", err)
	}
	return counts, nil
}

// EmbeddableUnit is one embedding document: a single embeddable user
// message, or a run of contiguous embeddable assistant messages.
type EmbeddableUnit struct {
	SessionID   string
	Kind        string // "user" | "run"
	SourceUUID  string // first member's source_uuid ("" legacy)
	Ordinal     int    // first member's ordinal (ordinal_start)
	OrdinalEnd  int    // last member's ordinal (== Ordinal for user docs)
	Subordinate bool
	// Deleted marks a stable document identity that left its source corpus.
	// Incremental mirror refreshes remove its row and vectors instead of
	// embedding Content. Message scans never emit tombstones; recall scans do.
	Deleted bool
	Content string       // members joined with "\n\n"
	Offsets []UnitOffset // one per member; nil for user docs
}

// UnitOffset locates one member message inside a run's joined content.
type UnitOffset struct {
	Ordinal   int `json:"o"`
	RuneStart int `json:"r"`
	ByteStart int `json:"b"`
}

// ScanEmbeddableUnits streams the embeddable universe — user/assistant
// messages that are not is_system and not system-prefixed (per
// SystemPrefixSQL), from non-trashed sessions — reducing contiguous runs of
// embeddable assistant messages between embeddable user messages into single
// EmbeddableUnit "run" documents; each embeddable user message is emitted as
// its own "user" unit. Units are emitted in (session_id, ordinal) order of
// their first member, closing any open run whenever an embeddable user row,
// a session boundary, or an is_sidechain transition is reached, and finally
// at the end of the scan. maxRunRunes closes a run after the member that
// brings its joined content to that many runes or more.
//
// since != "" restricts the scan to sessions with ended_at >= since (RFC3339
// or RFC3339Nano) for incremental refresh, comparing parsed timestamps
// rather than raw strings via SQLite's datetime() so mixed fractional-second
// precision doesn't produce a wrong ordering (see sinceSessionScopeClause); ""
// scans every session. includeAutomated=false additionally excludes
// automated sessions (sessions.is_automated = 1) using the exact predicate
// sessionFilterPredicates' ExcludeAutomated scope applies
// (SQLiteQueryDialect().AutomatedScopePredicate("human", ...)), so the embedding index's default
// scope matches session search's default exclusion of automated sessions.
// maxEnded returns the maximum sessions.ended_at seen across the scanned
// rows (as its original raw string), or "" when the scan produced no rows.
//
// Because the SQL predicates already exclude non-embeddable user rows
// (is_system, system-prefixed) from the stream entirely, "does this row
// split the run" has no separate detector to get wrong: an embeddable user
// row always closes any open run and emits its own unit, and an excluded
// user row is simply invisible to the reducer, which is exactly the desired
// "does not split" behavior.
//
// A unit is Subordinate when its session is a subagent or fork session, or
// has a parent session and is not an explicit continuation of it, or (for a
// run) its members are is_sidechain -- a sidechain transition always closes
// the run first, so every member of one run shares a single is_sidechain
// value.
func (db *DB) ScanEmbeddableUnits(
	ctx context.Context, since string, includeAutomated bool, agents []string, maxRunRunes int,
	fn func(EmbeddableUnit) error,
) (maxEnded string, err error) {
	release, err := db.AcquireBulkRead(ctx)
	if err != nil {
		return "", err
	}
	defer release()

	return db.scanEmbeddableUnits(ctx, since, "", includeAutomated, agents, maxRunRunes, fn)
}

// ScanEmbeddableUnitsForSession streams all embeddable units for one session,
// without applying an ended_at watermark. maxRunRunes has the same meaning
// as in ScanEmbeddableUnits.
func (db *DB) ScanEmbeddableUnitsForSession(
	ctx context.Context, sessionID string, includeAutomated bool, agents []string, maxRunRunes int,
	fn func(EmbeddableUnit) error,
) error {
	if sessionID == "" {
		return errors.New("session ID is required")
	}
	_, err := db.scanEmbeddableUnits(ctx, "", sessionID, includeAutomated, agents, maxRunRunes, fn)
	return err
}

func (db *DB) scanEmbeddableUnits(
	ctx context.Context, since, sessionID string, includeAutomated bool, agents []string, maxRunRunes int,
	fn func(EmbeddableUnit) error,
) (maxEnded string, err error) {
	_, agentArgs := InPlaceholders(agents)
	args := make([]any, 0, 2)
	if sessionID != "" {
		args = append(args, sessionID)
	}
	args = append(args, agentArgs...)
	if since != "" {
		args = append(args, since)
	}

	rows, err := db.Reader().QueryContext(
		ctx, embeddableUnitsQuery(since, sessionID, includeAutomated, agents), args...)
	if err != nil {
		return "", fmt.Errorf("scanning embeddable units: %w", err)
	}
	defer rows.Close()

	return ReduceEmbeddableUnitRows(rows, maxRunRunes, fn)
}

// ReduceEmbeddableUnitRows reduces ordered message rows into embedding units.
// Rows must have the same columns and order as the SQLite unit scan.
func ReduceEmbeddableUnitRows(rows *sql.Rows, maxRunRunes int, fn func(EmbeddableUnit) error) (maxEnded string, err error) {
	red := &unitReducer{fn: fn, maxRunRunes: maxRunRunes}
	for rows.Next() {
		var row unitRow
		var relationshipType string
		var parentSessionID, ended sql.NullString
		if err := rows.Scan(
			&row.sessionID, &row.role, &row.sourceUUID, &row.ordinal,
			&row.content, &row.sidechain, &relationshipType,
			&parentSessionID, &ended,
		); err != nil {
			return "", fmt.Errorf("scanning embeddable unit row: %w", err)
		}
		if ended.Valid && EndedAfter(ended.String, maxEnded) {
			maxEnded = ended.String
		}
		row.subordinateSession = isSubordinateSession(relationshipType, parentSessionID)
		if err := red.push(row); err != nil {
			return "", err
		}
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("iterating embeddable units: %w", err)
	}
	if err := red.finish(); err != nil {
		return "", err
	}
	return maxEnded, nil
}

// isSubordinateSession reports whether every unit produced from a session is
// subordinate: a subagent or fork session, or any session with a parent that
// is not an explicit continuation of it. A session with no parent (and not
// itself a subagent/fork) is top-level.
func isSubordinateSession(
	relationshipType string, parentSessionID sql.NullString,
) bool {
	if relationshipType == "subagent" || relationshipType == "fork" {
		return true
	}
	hasParent := parentSessionID.Valid && parentSessionID.String != ""
	return hasParent && relationshipType != "continuation"
}

// SubordinateSessionSQL is isSubordinateSession as a SQL predicate over the
// sessions row aliased sessionAlias, for queries that must filter or order by
// the classification before rows reach Go. Keep the two in step.
func SubordinateSessionSQL(sessionAlias string) string {
	rel := "COALESCE(" + sessionAlias + ".relationship_type,'')"
	parent := "COALESCE(" + sessionAlias + ".parent_session_id,'')"
	return "(" + rel + " IN ('subagent','fork') OR (" +
		parent + " <> '' AND " + rel + " <> 'continuation'))"
}

// unitRow is one scanned ScanEmbeddableUnits row, carrying the
// session-level subordinate classification alongside the per-message fields
// needed to build either a user doc or a run member.
type unitRow struct {
	sessionID          string
	role               string
	sourceUUID         string
	ordinal            int
	content            string
	sidechain          bool
	subordinateSession bool
}

// unitReducer accumulates ScanEmbeddableUnits rows (already ordered by
// session_id, ordinal) into EmbeddableUnit documents, emitting each through
// fn as soon as it closes. Rows must be pushed in stream order; finish must
// be called once after the last row to flush any run still open at the end
// of the scan.
type unitReducer struct {
	fn func(EmbeddableUnit) error

	haveSession bool
	sessionID   string
	run         []unitRow
	runRunes    int
	maxRunRunes int
}

// push feeds one row into the reducer, emitting a user unit immediately or
// accumulating an assistant row into the open run. It closes any open run
// first whenever the row starts a new session, is a user row, or (for an
// assistant row) has an is_sidechain value different from the open run's.
// After appending a member, it closes the run if its rune count reaches the cap.
func (r *unitReducer) push(row unitRow) error {
	newSession := r.haveSession && row.sessionID != r.sessionID
	if err := r.closeRunIf(newSession); err != nil {
		return err
	}
	r.haveSession = true
	r.sessionID = row.sessionID

	if row.role == "user" {
		if err := r.closeRun(); err != nil {
			return err
		}
		return r.fn(userUnit(row))
	}

	sidechainFlip := len(r.run) > 0 && row.sidechain != r.run[0].sidechain
	if err := r.closeRunIf(sidechainFlip); err != nil {
		return err
	}
	if len(r.run) > 0 {
		r.runRunes += len("\n\n")
	}
	r.runRunes += utf8.RuneCountInString(row.content)
	r.run = append(r.run, row)
	return r.closeRunIf(r.runRunes >= r.maxRunRunes)
}

// closeRunIf closes the open run when cond is true; it is a no-op otherwise.
func (r *unitReducer) closeRunIf(cond bool) error {
	if !cond {
		return nil
	}
	return r.closeRun()
}

// finish flushes any run left open at the end of the scan.
func (r *unitReducer) finish() error {
	return r.closeRun()
}

func (r *unitReducer) closeRun() error {
	if len(r.run) == 0 {
		return nil
	}
	unit := runUnit(r.run)
	r.run = nil
	r.runRunes = 0
	return r.fn(unit)
}

// userUnit builds the single-member "user" unit for an embeddable user row.
func userUnit(row unitRow) EmbeddableUnit {
	text, _ := parser.SplitUserImageLines(row.content)
	return EmbeddableUnit{
		SessionID:   row.sessionID,
		Kind:        "user",
		SourceUUID:  row.sourceUUID,
		Ordinal:     row.ordinal,
		OrdinalEnd:  row.ordinal,
		Subordinate: row.subordinateSession || row.sidechain,
		Content:     text,
	}
}

// runUnit joins a closed run's members with "\n\n" into one "run" unit,
// recording each member's rune/byte offset into the joined content. The
// separator is ASCII, so its rune and byte lengths are equal.
func runUnit(members []unitRow) EmbeddableUnit {
	const sep = "\n\n"
	first := members[0]
	var b strings.Builder
	offsets := make([]UnitOffset, len(members))
	runeStart, byteStart := 0, 0
	for i, m := range members {
		if i > 0 {
			b.WriteString(sep)
			runeStart += len(sep)
			byteStart += len(sep)
		}
		offsets[i] = UnitOffset{
			Ordinal: m.ordinal, RuneStart: runeStart, ByteStart: byteStart,
		}
		b.WriteString(m.content)
		runeStart += utf8.RuneCountInString(m.content)
		byteStart += len(m.content)
	}
	return EmbeddableUnit{
		SessionID:   first.sessionID,
		Kind:        "run",
		SourceUUID:  first.sourceUUID,
		Ordinal:     first.ordinal,
		OrdinalEnd:  members[len(members)-1].ordinal,
		Subordinate: first.subordinateSession || first.sidechain,
		Content:     b.String(),
		Offsets:     offsets,
	}
}

// embeddableUnitsQuery builds the embeddable-unit scan statement. A scoped
// scan takes sessionID first, then any agent arguments; an incremental scan
// takes since last. The query emits rows in (session_id, ordinal) order, which
// unitReducer depends on.
func embeddableUnitsQuery(since, sessionID string, includeAutomated bool, agents []string) string {
	preds := []string{
		"m.role IN ('user', 'assistant')",
		"m.is_system = 0",
		DialoguePredicate("m"),
		"s.deleted_at IS NULL",
		SystemPrefixSQL("m.content", "m.role"),
	}
	if !includeAutomated {
		preds = append(preds, SQLiteQueryDialect().AutomatedScopePredicate("human", "s.is_automated"))
	}
	if sessionID != "" {
		preds = append(preds, "m.session_id = ?")
	}
	if since == "" && len(agents) > 0 {
		placeholders, _ := InPlaceholders(agents)
		preds = append(preds, "s.agent IN "+placeholders)
	}
	sessionJoin := "JOIN"
	if since != "" {
		// Keep the candidate message lookup outermost and in index order.
		// Additional metadata indexes can otherwise reorder this join and
		// introduce a sort of the selected message bodies.
		sessionJoin = "CROSS JOIN"
	}
	return `
		SELECT m.session_id, m.role, m.source_uuid, m.ordinal, m.content,
		       m.is_sidechain, s.relationship_type, s.parent_session_id,
		       s.ended_at
		FROM messages m
		` + sessionJoin + ` sessions s ON s.id = m.session_id
		WHERE ` + strings.Join(preds, "\n\t\t  AND ") + `
		` + sinceSessionScopeClause(since, includeAutomated, agents) + `
		ORDER BY m.session_id, m.ordinal`
}

// sinceSessionScopeClause returns the AND clause restricting the embeddable
// scan to sessions with ended_at >= since (or ended_at IS NULL), or "" when
// since is unset.
//
// The restriction is written as a session-id IN subquery rather than a
// predicate on the joined sessions row so SQLite can drive the scan from
// sessions, which is orders of magnitude smaller than messages. With the
// predicate on the join, the planner had no indexed way to apply it and
// scanned every message row (content included) through
// idx_messages_session_ordinal before discarding almost all of them; an
// incremental refresh touching eight sessions still read the whole corpus.
// The IN form makes the candidate session list the outer loop and looks its
// messages up with SEARCH ... (session_id=?) on that same index, which also
// keeps the ORDER BY m.session_id, m.ordinal contract satisfied by the index
// instead of a sort. The subquery repeats the caller's deleted_at and
// automated-scope predicates so the candidate list stays as small as the
// outer query's own filters allow.
//
// The since comparison uses SQLite's datetime() rather than raw string
// ordering: RFC3339Nano's variable fractional-second precision (e.g.
// ended_at values are sometimes stored with milliseconds, sometimes
// without) makes lexicographic comparison wrong, since "...00.123Z" sorts
// before "...00Z". datetime() truncates to second granularity, so a session
// whose true ended_at is a few hundred milliseconds before since may be
// re-scanned; that overlap is harmless because Refresh's upserts are
// idempotent.
//
// A NULL ended_at (a session still in progress, or one whose parser never
// set it) always matches: excluding it would make its messages invisible to
// every incremental scan until a full (since="") rebuild happens to catch
// it, even though re-scanning an unchanged session is just a cheap no-op
// mirror upsert. A legacy empty-string ended_at (the pre-NULLIF-migration
// "unset" sentinel this repo's other read queries guard against, e.g.
// sessions.go's COALESCE(NULLIF(ended_at, ""), ...) chains) must be treated
// the same way via NULLIF(s.ended_at, ""): without it, "" is neither NULL
// nor >= since, so a changed legacy session would never be rescanned again
// once any watermark exists.
func sinceSessionScopeClause(since string, includeAutomated bool, agents []string) string {
	if since == "" {
		return ""
	}
	preds := []string{"es.deleted_at IS NULL"}
	if len(agents) > 0 {
		placeholders, _ := InPlaceholders(agents)
		preds = append(preds, "es.agent IN "+placeholders)
	}
	if !includeAutomated {
		preds = append(preds, SQLiteQueryDialect().AutomatedScopePredicate("human", "es.is_automated"))
	}
	preds = append(preds, "(NULLIF(es.ended_at, '') IS NULL OR "+
		"datetime(NULLIF(es.ended_at, '')) >= datetime(?))")
	return `AND m.session_id IN (
			SELECT es.id FROM sessions es
			 WHERE ` + strings.Join(preds, "\n\t\t\t   AND ") + `)`
}

// EndedAfter reports whether candidate is chronologically after current,
// comparing parsed RFC3339/RFC3339Nano timestamps rather than raw strings
// so variable fractional-second precision can't produce a wrong ordering.
// An empty current is always considered older. Falls back to a
// lexicographic comparison if either value fails to parse.
func EndedAfter(candidate, current string) bool {
	if current == "" {
		return true
	}
	c, errC := parseEndedAt(candidate)
	cur, errCur := parseEndedAt(current)
	if errC != nil || errCur != nil {
		return candidate > current
	}
	return c.After(cur)
}

// parseEndedAt parses an ended_at value, trying RFC3339Nano (which also
// accepts plain RFC3339) first and falling back to strict RFC3339.
func parseEndedAt(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, nil
	}
	return time.Parse(time.RFC3339, s)
}

// insertMessagesTx batch-inserts messages within an existing
// transaction. Returns a slice of message IDs parallel to the
// input msgs slice. The caller must hold db.Mu.
func insertMessagesTx(
	tx transactionQueries, msgs []Message,
) ([]int64, error) {
	ids := make([]int64, len(msgs))
	nextID, err := nextMessageIDTx(tx)
	if err != nil {
		return nil, err
	}

	for start := 0; start < len(msgs); start += messageInsertRowsPerStmt {
		end := min(start+messageInsertRowsPerStmt, len(msgs))
		batch := msgs[start:end]
		args := make([]any, 0, len(batch)*33)
		for i, m := range batch {
			id := nextID + int64(start+i)
			ids[start+i] = id
			args = append(args, id)
			args = append(args, messageInsertArgs(m)...)
		}
		query := fmt.Sprintf(
			"INSERT INTO messages (id, %s) VALUES %s",
			insertMessageCols,
			MultiRowPlaceholders(len(batch), 33),
		)
		if _, err := tx.Exec(query, args...); err != nil {
			first := batch[0].Ordinal
			last := batch[len(batch)-1].Ordinal
			return nil, fmt.Errorf(
				"inserting messages ord=%d..%d: %w",
				first, last, err,
			)
		}
	}
	return ids, nil
}

func nextMessageIDTx(tx transactionQueries) (int64, error) {
	var n sql.NullInt64
	if err := tx.QueryRow("SELECT MAX(id) FROM messages").Scan(&n); err != nil {
		return 0, fmt.Errorf("reading next message id: %w", err)
	}
	if !n.Valid {
		return 1, nil
	}
	return n.Int64 + 1, nil
}

func MultiRowPlaceholders(rows, cols int) string {
	var b strings.Builder
	for i := range rows {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('(')
		for j := range cols {
			if j > 0 {
				b.WriteByte(',')
			}
			b.WriteByte('?')
		}
		b.WriteByte(')')
	}
	return b.String()
}

func insertToolCallsChunkTx(
	tx transactionQueries, calls []ToolCall,
) error {
	calls = retainedUsageToolCalls(calls)
	if len(calls) == 0 {
		return nil
	}
	args := make([]any, 0, len(calls)*17)
	for _, tc := range calls {
		touches, err := EncodeRepositoryTouches(tc)
		if err != nil {
			return err
		}
		args = append(args,
			tc.MessageID, tc.SessionID,
			tc.ToolName, tc.Category,
			nilIfEmpty(tc.ToolUseID),
			nilIfEmpty(tc.InputJSON),
			nilIfEmpty(tc.SkillName),
			NilIfZero(tc.ResultContentLength),
			nilIfEmpty(tc.ResultContent),
			nilIfEmpty(tc.SubagentSessionID),
			nilIfEmpty(tc.FilePath),
			tc.CallIndex, tc.ObservedOutcome, tc.ObservedRepeat, tc.SequenceEnding,
			touches, tc.payloadStripped,
		)
	}
	query := `
		INSERT INTO tool_calls
			(message_id, session_id, tool_name, category,
			 tool_use_id, input_json, skill_name,
			 result_content_length, result_content, subagent_session_id,
			 file_path, call_index, observed_outcome, observed_repeat, sequence_ending,
			 repository_touches, payload_stripped)
		VALUES ` + MultiRowPlaceholders(len(calls), 17)
	if _, err := tx.Exec(query, args...); err != nil {
		return fmt.Errorf(
			"inserting tool_calls batch (%d rows): %w",
			len(calls), err,
		)
	}
	return nil
}

func retainedUsageToolCalls(calls []ToolCall) []ToolCall {
	discard := func(call ToolCall) bool {
		return call.usageTouchCandidate && !call.usageRebuildTouch && len(call.RepositoryTouches) == 0
	}
	if !slices.ContainsFunc(calls, discard) {
		return calls
	}
	return slices.DeleteFunc(slices.Clone(calls), discard)
}

// ResolvedToolCallIndex returns the call_index stored for call at slice
// position index within its message. It preserves skipped call indexes (such
// as those retained by usage-only projections or session pushes) while
// deriving 0-based positions for callers that leave CallIndex unset.
func ResolvedToolCallIndex(index int, call ToolCall) int {
	if call.usageTouchCandidate || call.CallIndex > index {
		return call.CallIndex
	}
	return index
}

// FindToolCallByIndex returns the tool call in calls whose resolved call_index
// matches callIndex, or nil if none matches.
func FindToolCallByIndex(calls []ToolCall, callIndex int) *ToolCall {
	if callIndex < 0 {
		return nil
	}
	if callIndex < len(calls) && ResolvedToolCallIndex(callIndex, calls[callIndex]) == callIndex {
		return &calls[callIndex]
	}
	for i := range calls {
		if ResolvedToolCallIndex(i, calls[i]) == callIndex {
			return &calls[i]
		}
	}
	return nil
}

func insertToolResultEventsChunkTx(
	tx transactionQueries, rows []toolResultEventRow,
) error {
	args := make([]any, 0, len(rows)*14)
	for _, r := range rows {
		args = append(args,
			r.SessionID, r.MessageOrdinal, r.CallIndex,
			nilIfEmpty(r.Event.ToolUseID),
			nilIfEmpty(r.Event.AgentID),
			nilIfEmpty(r.Event.SubagentSessionID),
			r.Event.Source, r.Event.Status,
			r.Event.Content,
			r.Event.ContentLength,
			nilIfEmpty(r.Event.Timestamp),
			r.Event.EventIndex,
			r.Event.RawContentDigest, r.Event.SummaryParticipates,
		)
	}
	query := `
		INSERT INTO tool_result_events
			(session_id, tool_call_message_ordinal, call_index,
			 tool_use_id, agent_id, subagent_session_id,
			 source, status, content, content_length,
			 timestamp, event_index, raw_content_digest, summary_participates)
		VALUES ` + MultiRowPlaceholders(len(rows), 14)
	if _, err := tx.Exec(query, args...); err != nil {
		return fmt.Errorf(
			"inserting tool_result_events batch (%d rows): %w",
			len(rows), err,
		)
	}
	return nil
}

// upsertToolCallAgentStateRows mirrors the inserted events into the
// per-call agent state table as event coordinates: the latest event per
// trimmed agent key in first-write order, so incremental summary
// recomputation never rescans a call's full event history and never
// duplicates event content. Participation follows the original provider
// content, even when the stored bytes have since been stripped or blanked.
func upsertToolCallAgentStateRows(
	tx transactionQueries, rows []toolResultEventRow,
) error {
	for chunk := range slices.Chunk(rows, toolCallAgentStateRowsPerStmt) {
		args := make([]any, 0, len(chunk)*7)
		for _, r := range chunk {
			rawIndex := -1
			if r.Event.SummaryParticipates != nil && *r.Event.SummaryParticipates && r.Event.RawContentDigest != nil {
				rawIndex = r.Event.EventIndex
			}
			var evidenceIndex *int
			if strings.TrimSpace(r.Event.Content) != "" {
				evidenceIndex = new(r.Event.EventIndex)
			}
			args = append(args,
				r.SessionID,
				r.MessageOrdinal,
				r.CallIndex,
				strings.TrimSpace(r.Event.AgentID),
				rawIndex,
				rawIndex,
				evidenceIndex,
			)
		}
		query := `
			INSERT INTO tool_call_occurrence_agent_state
				(session_id, message_ordinal, call_index, agent_id,
				 first_event_index, latest_event_index, latest_evidence_event_index)
			VALUES ` + MultiRowPlaceholders(len(args)/7, 7) + `
			ON CONFLICT(session_id, message_ordinal, call_index, agent_id)
			DO UPDATE SET
			 first_event_index = CASE WHEN tool_call_occurrence_agent_state.first_event_index=-1 THEN excluded.first_event_index ELSE tool_call_occurrence_agent_state.first_event_index END,
			 latest_event_index = CASE WHEN excluded.latest_event_index=-1 THEN tool_call_occurrence_agent_state.latest_event_index ELSE excluded.latest_event_index END,
			 latest_evidence_event_index = COALESCE(excluded.latest_evidence_event_index, tool_call_occurrence_agent_state.latest_evidence_event_index)`
		if _, err := tx.Exec(query, args...); err != nil {
			return fmt.Errorf(
				"upserting tool_call_agent_state (%d rows): %w",
				len(args)/7, err,
			)
		}
	}
	return nil
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// NilIfZero returns nil for zero so the value is stored as SQL NULL.
func NilIfZero(n int) any {
	if n == 0 {
		return nil
	}
	return n
}

// insertToolCallsTx batch-inserts tool calls within an
// existing transaction.
func insertToolCallsTx(
	tx transactionQueries, calls []ToolCall,
) error {
	for start := 0; start < len(calls); start += toolCallInsertRowsPerStmt {
		end := min(start+toolCallInsertRowsPerStmt, len(calls))
		if err := insertToolCallsChunkTx(tx, calls[start:end]); err != nil {
			return err
		}
	}
	return nil
}

func insertToolResultEventsTx(
	tx transactionQueries, rows []toolResultEventRow,
) error {
	for start := 0; start < len(rows); start += toolResultEventInsertRowsPerStmt {
		end := min(start+toolResultEventInsertRowsPerStmt, len(rows))
		if err := insertToolResultEventsChunkTx(tx, rows[start:end]); err != nil {
			return err
		}
	}
	return nil
}

const slowOpThreshold = 100 * time.Millisecond

// InsertMessages batch-inserts messages for a session.
func (db *DB) InsertMessages(ctx context.Context, msgs []Message) error {
	policy := db.ToolResultImages()
	if err := db.RequireWritable(); err != nil {
		return err
	}
	if len(msgs) == 0 {
		return nil
	}
	t := time.Now()
	var lockWait time.Duration
	defer func() {
		if d := time.Since(t); d > slowOpThreshold {
			log.Printf(
				"db: InsertMessages (%d msgs): %s (lock wait %s)",
				len(msgs), d.Round(time.Millisecond),
				lockWait.Round(time.Millisecond),
			)
		}
	}()

	db.Mu.Lock()
	lockWait = time.Since(t)
	defer db.Mu.Unlock()

	tx, err := db.Writer().Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	for _, sessionID := range messageSessionIDs(msgs) {
		if err := CheckSessionPushReservationTx(ctx, tx, sessionID); err != nil {
			return err
		}
	}
	ctx = db.WithToolPayloadCutoff(ctx, time.Now())
	msgs, _ = db.ProjectToolResultImagesForWrite(msgs, policy, db.ToolPayloadWriteCutoff(ctx))
	rawMessages := msgs
	msgs = db.messagesForStorage(ctx, msgs)

	msgs, err = insertProjectedMessagesTx(ctx, tx, msgs, db.UsageOnlyStorage())
	if err != nil {
		return err
	}
	storedSessionIDs := messageSessionIDs(msgs)
	for _, sessionID := range storedSessionIDs {
		if err := BumpTranscriptRevisionTx(tx, sessionID); err != nil {
			return err
		}
		if !db.UsageOnlyStorage() {
			if err := appendSessionPromptPRLinksTx(ctx, tx, sessionID, messagesForSession(msgs, sessionID)); err != nil {
				return err
			}
		}
		if err := refreshIncrementalImageTextOccurrencesTx(tx, sessionID, messagesForSession(msgs, sessionID), nil); err != nil {
			return err
		}
	}
	sessionIDs := messageSessionIDs(rawMessages)
	for _, sessionID := range sessionIDs {
		var err error
		if db.UsageOnlyStorage() {
			err = updateUsageOnlyAutomationTx(
				tx, sessionID, messagesForSession(rawMessages, sessionID),
			)
		} else {
			err = setSessionAutomationFromMessagesTx(tx, sessionID)
		}
		if err != nil {
			return err
		}
		if db.UsageOnlyStorage() {
			err = SettleUsageOnlySignalsTx(tx, sessionID)
		} else {
			err = InvalidateSessionSignalsTx(ctx, tx, sessionID)
		}
		if err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	db.NotifyUsageSessions(sessionIDs)
	return nil
}

func insertProjectedMessagesTx(ctx context.Context, tx *sql.Tx, msgs []Message, usageOnly bool) ([]Message, error) {
	if usageOnly {
		var kept []Message
		for _, msg := range msgs {
			if IsUsageReplyBoundary(msg) {
				var exists bool
				if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM messages WHERE session_id=? AND ordinal=?)`, msg.SessionID, msg.Ordinal).Scan(&exists); err != nil {
					return nil, err
				}
				if exists {
					continue
				}
			}
			kept = append(kept, msg)
		}
		msgs = kept
	}
	if len(msgs) == 0 {
		return msgs, nil
	}
	for _, sessionID := range messageSessionIDs(msgs) {
		if err := ReconcileConversationMessagesTx(tx, sessionID, messagesForSession(msgs, sessionID), false, usageOnly); err != nil {
			return nil, err
		}
	}
	ids, err := insertMessagesTx(tx, msgs)
	if err != nil {
		return nil, err
	}
	if err := insertToolCallsTx(tx, resolveToolCalls(msgs, ids)); err != nil {
		return nil, err
	}
	return msgs, insertToolResultEventsTx(tx, resolveToolResultEvents(msgs))
}

// InvalidateSessionSignalsTx zeroes quality_signal_version so the
// startup backfill treats the session as stale. Every transaction
// that changes message content but refreshes derived signals and
// secret findings through separate follow-up writes must call this:
// if those writes never land (crash, DB closed under a resync swap),
// the zeroed version keeps the session eligible for recompute instead
// of freezing pre-write derived data as current. Only the signal
// update itself restores the version.
func InvalidateSessionSignalsTx(ctx context.Context, tx *sql.Tx, sessionID string) error {
	if _, err := tx.ExecContext(ctx,
		"UPDATE sessions SET quality_signal_version = 0 WHERE id = ?",
		sessionID,
	); err != nil {
		return fmt.Errorf(
			"invalidating signal version for %s: %w", sessionID, err,
		)
	}
	return nil
}

func writeMessagesTx(tx *sql.Tx, msgs []Message) error {
	if len(msgs) == 0 {
		return nil
	}
	ids, err := insertMessagesTx(tx, msgs)
	if err != nil {
		return err
	}
	toolCalls := resolveToolCalls(msgs, ids)
	if err := insertToolCallsTx(tx, toolCalls); err != nil {
		return err
	}
	events := resolveToolResultEvents(msgs)
	if err := insertToolResultEventsTx(tx, events); err != nil {
		return err
	}
	return nil
}

// WriteSessionIncremental applies an incremental delta in one transaction:
// appended messages, tool-result updates, session metadata, the parser
// checkpoint, and — when update.SignalMaintainer is set and accepts the
// delta — the incremental signal/secret maintenance. The returned bool
// reports whether signals were maintained inside the transaction; when
// false the session's signal version was invalidated and the caller must
// schedule the debounced full recompute.
func applyMessageTokenUsageUpdateTx(ctx context.Context,
	tx *sql.Tx, sessionID string, update MessageTokenUsageUpdate,
) (bool, error) {
	var role, tokenUsage string
	var contextTokens, outputTokens int
	var hasContextTokens, hasOutputTokens bool
	if err := tx.QueryRowContext(ctx,
		`SELECT role, token_usage, context_tokens, output_tokens,
		        has_context_tokens, has_output_tokens
		 FROM messages
		 WHERE session_id = ? AND ordinal = ?`,
		sessionID, update.Ordinal,
	).Scan(
		&role, &tokenUsage, &contextTokens, &outputTokens,
		&hasContextTokens, &hasOutputTokens,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, fmt.Errorf(
				"message usage target %s/%d does not exist",
				sessionID, update.Ordinal,
			)
		}
		return false, fmt.Errorf(
			"loading message usage target %s/%d: %w",
			sessionID, update.Ordinal, err,
		)
	}
	if role != string(parser.RoleAssistant) {
		return false, fmt.Errorf(
			"message usage target %s/%d has role %q",
			sessionID, update.Ordinal, role,
		)
	}

	incomingUsage := string(update.TokenUsage)
	if tokenUsage == incomingUsage &&
		contextTokens == update.ContextTokens &&
		outputTokens == update.OutputTokens &&
		hasContextTokens == update.HasContextTokens &&
		hasOutputTokens == update.HasOutputTokens {
		return false, nil
	}
	if tokenUsage != "" {
		return false, fmt.Errorf(
			"message usage target %s/%d already has different usage",
			sessionID, update.Ordinal,
		)
	}

	usageOutputTokens, usageWebSearchRequests := storedMessageUsageCounters(incomingUsage)
	result, err := tx.ExecContext(ctx,
		`UPDATE messages
		 SET token_usage = ?, context_tokens = ?, output_tokens = ?,
		     has_context_tokens = ?, has_output_tokens = ?,
		     usage_output_tokens = ?, usage_web_search_requests = ?
		 WHERE session_id = ? AND ordinal = ? AND token_usage = ''`,
		incomingUsage,
		update.ContextTokens,
		update.OutputTokens,
		update.HasContextTokens,
		update.HasOutputTokens,
		usageOutputTokens,
		usageWebSearchRequests,
		sessionID,
		update.Ordinal,
	)
	if err != nil {
		return false, fmt.Errorf(
			"updating message usage target %s/%d: %w",
			sessionID, update.Ordinal, err,
		)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf(
			"reading message usage update result %s/%d: %w",
			sessionID, update.Ordinal, err,
		)
	}
	if rows != 1 {
		return false, fmt.Errorf(
			"message usage target %s/%d changed concurrently",
			sessionID, update.Ordinal,
		)
	}
	return true, nil
}

func (db *DB) WriteSessionIncremental(ctx context.Context,
	sessionID string, msgs []Message, update IncrementalSessionUpdate,
) (bool, error) {
	return db.writeSessionIncremental(ctx,
		sessionID, msgs, update, db.ToolResultImages(),
	)
}

// WriteSessionIncrementalWithToolResultImages writes an incremental update
// with the policy selected by the sync engine.
func (db *DB) WriteSessionIncrementalWithToolResultImages(ctx context.Context,
	sessionID string, msgs []Message, update IncrementalSessionUpdate,
	policy config.ToolResultImages,
) (bool, error) {
	return db.writeSessionIncremental(ctx, sessionID, msgs, update, policy)
}

func (db *DB) writeSessionIncremental(ctx context.Context,
	sessionID string, msgs []Message, update IncrementalSessionUpdate,
	policy config.ToolResultImages,
) (bool, error) {
	if err := db.RequireWritable(); err != nil {
		return false, err
	}
	ctx = db.WithToolPayloadCutoff(ctx, time.Now())
	update.SubagentLinks = db.subagentLinksForStorage(update.SubagentLinks)
	update.ToolCallResultUpdates = db.toolCallResultUpdatesForStorage(update.ToolCallResultUpdates)

	t := time.Now()
	var lockWait time.Duration
	defer func() {
		if d := time.Since(t); d > slowOpThreshold {
			log.Printf(
				"db: WriteSessionIncremental (%d msgs): %s (lock wait %s)",
				len(msgs), d.Round(time.Millisecond),
				lockWait.Round(time.Millisecond),
			)
		}
	}()

	db.Mu.Lock()
	lockWait = time.Since(t)
	defer db.Mu.Unlock()

	var priorPinSrc *Session
	if from := update.ReplaceFromOrdinal; from != nil {
		var hasTailPin int
		if err := db.Reader().QueryRowContext(ctx,
			`SELECT EXISTS(SELECT 1 FROM pinned_messages WHERE session_id = ? AND ordinal >= ?)`,
			sessionID, *from,
		).Scan(&hasTailPin); err != nil {
			return false, fmt.Errorf("checking pinned messages in replaced tail for %s: %w", sessionID, err)
		}
		if hasTailPin != 0 {
			src, err := db.GetArtifactExportSession(ctx, sessionID)
			if err != nil {
				return false, fmt.Errorf("reading session %s before incremental replace: %w", sessionID, err)
			}
			if src != nil && src.DeletedAt == nil {
				priorPinSrc = src
			}
		}
	}

	// Keep image publication and the commit under the same lock as expiry.
	rawMessages, _ := db.ProjectToolResultImagesForWrite(msgs, policy, db.ToolPayloadWriteCutoff(ctx))
	msgs = db.messagesForStorage(ctx, rawMessages)
	if db.ArchiveContent().OmitsToolContent() {
		policy = config.ToolResultImagesKeep
	}

	tx, err := db.Writer().Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("beginning incremental write tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := db.CheckArchiveSessionProvenanceTx(ctx, tx, SessionBatchWrite{Session: Session{ID: sessionID}}); err != nil {
		return false, err
	}

	var replaced *messageRangeTotals
	var priorPinCopy sessionCopyData
	var pendingRecallRevocations RecallEvidenceRevocationEvents
	if len(update.PRLinks) != 0 {
		if err := appendStructuredPRLinksTx(tx, sessionID, update.PRLinks); err != nil {
			return false, err
		}
	}
	if from := update.ReplaceFromOrdinal; from != nil {
		if priorPinSrc != nil {
			if _, err := priorPinCopy.read(ctx, tx, sessionID); err != nil {
				return false, err
			}
			priorPinCopy.pins, err = savePinsTx(tx, sessionID, nil)
			if err != nil {
				return false, err
			}
			priorPinCopy.pins = slices.DeleteFunc(priorPinCopy.pins, func(pin savedPin) bool { return pin.messageFound == 0 })
		}
		if err := carryRepositoryTouches(tx, sessionID, msgs); err != nil {
			return false, err
		}
		if err := reconcileConversationRangeTx(tx, sessionID, msgs, true, db.UsageOnlyStorage(), *from); err != nil {
			return false, err
		}
		removed, err := messageRangeTotalsTx(ctx, tx, sessionID, *from)
		if err != nil {
			return false, err
		}
		if err := replaceSessionMessagesFromTx(ctx, tx, sessionID, *from, msgs); err != nil {
			return false, err
		}
		replaced = &removed
	} else {
		if err := ReconcileConversationMessagesTx(tx, sessionID, msgs, false, db.UsageOnlyStorage()); err != nil {
			return false, err
		}
		if err := writeMessagesTx(tx, msgs); err != nil {
			return false, err
		}
	}
	transcriptChanged := len(msgs) > 0 || replaced != nil && replaced.count > 0
	var updatedMessageUsageOrdinals map[int]struct{}
	for _, usageUpdate := range update.MessageTokenUsageUpdates {
		changed, err := applyMessageTokenUsageUpdateTx(ctx,
			tx, sessionID, usageUpdate,
		)
		if err != nil {
			return false, err
		}
		if changed {
			if updatedMessageUsageOrdinals == nil {
				updatedMessageUsageOrdinals = make(map[int]struct{})
			}
			updatedMessageUsageOrdinals[usageUpdate.Ordinal] = struct{}{}
		}
		transcriptChanged = transcriptChanged || changed
	}
	insertedResultEvents := make(map[ToolCallPosition][]ToolResultEvent)
	for _, link := range update.SubagentLinks {
		changed, err := db.applyToolCallSubagentLinkTx(ctx,
			tx, sessionID, link, update.BlockedResultCategories, policy, db.AssetsDir(), insertedResultEvents,
		)
		if err != nil {
			return false, err
		}
		transcriptChanged = transcriptChanged || changed
	}
	for _, resultUpdate := range update.ToolCallResultUpdates {
		changed, inserted, err := db.applyToolCallResultUpdateTx(ctx,
			tx, sessionID, resultUpdate,
			update.BlockedResultCategories, policy, db.AssetsDir(),
		)
		if err != nil {
			return false, err
		}
		transcriptChanged = transcriptChanged || changed
		if len(inserted) > 0 {
			key := resultUpdate.Position
			insertedResultEvents[key] = append(
				insertedResultEvents[key], inserted...,
			)
		}
	}
	if transcriptChanged {
		if err := bumpIncrementalTranscriptRevisionTx(ctx, tx, sessionID, msgs, update, db.UsageOnlyStorage()); err != nil {
			return false, err
		}
	}
	if replaced != nil {
		// The rewritten rows may sit inside trusted recall evidence, so
		// re-verify it as the whole-session replacement does. Links and
		// result updates above can change covered tool calls, so the
		// check runs on the final rows.
		if err := ReconcileRecallEvidenceForSessionTx(
			ctx, tx, sessionID, &pendingRecallRevocations,
		); err != nil {
			return false, err
		}
		err = replaceSessionIncrementalTx(ctx, tx, sessionID, update, *replaced)
	} else {
		// The append total includes each new message in full. Discount only
		// snapshots in this append, using the same rule as suffix replacement.
		for i := range msgs {
			if msgs[i].ClaudeMessageID != "" && msgs[i].HasOutputTokens {
				repeated, err := repeatedClaudeOutputTx(ctx, tx, sessionID, msgs[i].Ordinal)
				if err != nil {
					return false, err
				}
				update.TotalOutputTokens -= int(repeated)
				break
			}
		}
		err = updateSessionIncrementalTx(ctx, tx, sessionID, update)
	}
	if err != nil {
		return false, err
	}
	if update.SessionTotal != nil {
		if err := ReplaceSessionUsageTotalTx(tx, sessionID, update.SessionTotal, true); err != nil {
			return false, err
		}
	}
	if update.Checkpoint != nil && update.CheckpointBlobs != nil {
		if err := db.upsertParserCheckpointTx(
			ctx, tx, *update.Checkpoint, *update.CheckpointBlobs,
		); err != nil {
			return false, err
		}
	}
	if db.UsageOnlyStorage() {
		err = updateUsageOnlyAutomationTx(tx, sessionID, rawMessages)
	} else {
		err = UpdateSessionAutomationFromMessagesTx(tx, sessionID)
	}
	if err != nil {
		return false, err
	}
	signalsMaintained := false
	if !db.ArchiveContent().OmitsToolContent() && update.SignalMaintainer != nil {
		delta, err := update.SignalMaintainer(
			ctx, signalTxQuery{
				tx:                          tx,
				sessionID:                   sessionID,
				insertedResultEvents:        insertedResultEvents,
				updatedMessageUsageOrdinals: updatedMessageUsageOrdinals,
			}, msgs,
		)
		if err != nil {
			return false, err
		}
		if delta != nil {
			if err := applySignalDeltaTx(ctx, tx, sessionID, *delta); err != nil {
				return false, err
			}
			signalsMaintained = true
		}
	}
	if db.UsageOnlyStorage() {
		if err := SettleUsageOnlySignalsTx(tx, sessionID); err != nil {
			return false, err
		}
		signalsMaintained = true
	} else if !signalsMaintained {
		if err := InvalidateSessionSignalsTx(ctx, tx, sessionID); err != nil {
			return false, err
		}
	}
	var lostPinCopyID string
	if priorPinSrc != nil && len(priorPinCopy.pins) > 0 {
		var restored int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM pinned_messages p JOIN messages m ON m.id = p.message_id WHERE p.session_id = ?`,
			sessionID,
		).Scan(&restored); err != nil {
			return false, fmt.Errorf("counting restored incremental pins for %s: %w", sessionID, err)
		}
		if restored < len(priorPinCopy.pins) {
			lostPinCopyID, err = db.writeTrashedSessionCopyTx(
				ctx, tx, ContextTransaction{Ctx: ctx, Tx: tx}, *priorPinSrc, priorPinCopy, &pendingRecallRevocations,
			)
			if err != nil {
				return false, err
			}
			if _, err := LinkSubagentSessionsForSessionsTx(ctx, tx, []string{sessionID, lostPinCopyID}); err != nil {
				return false, err
			}
		}
	}
	var reconciledCopies []string
	isCopy, err := isReplacedSessionCopyTx(ctx, tx, sessionID)
	if err != nil {
		return false, err
	}
	if !isCopy {
		reconciledCopies, err = db.reconcileReplacedFamilyTx(ctx, tx, sessionID)
		if err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("committing incremental write tx: %w", err)
	}
	pendingRecallRevocations.Flush()
	usageChanged := append([]string{sessionID}, reconciledCopies...)
	if lostPinCopyID != "" {
		usageChanged = append(usageChanged, lostPinCopyID)
	}
	db.NotifyUsageSessions(usageChanged)
	return signalsMaintained, nil
}

func messageSessionIDs(msgs []Message) []string {
	seen := make(map[string]struct{})
	ids := make([]string, 0, 1)
	for _, m := range msgs {
		if m.SessionID == "" {
			continue
		}
		if _, ok := seen[m.SessionID]; ok {
			continue
		}
		seen[m.SessionID] = struct{}{}
		ids = append(ids, m.SessionID)
	}
	return ids
}

// MaxOrdinal returns the highest ordinal for a session,
// or -1 if the session has no messages.
func (db *DB) MaxOrdinal(ctx context.Context, sessionID string) int {
	var n sql.NullInt64
	err := db.Reader().QueryRow(ctx,
		"SELECT MAX(ordinal) FROM messages"+
			" WHERE session_id = ?",
		sessionID,
	).Scan(&n)
	if err != nil || !n.Valid {
		return -1
	}
	return int(n.Int64)
}

// LastClaudeMessageID returns the claude_message_id of the
// highest-ordinal assistant message in a session whose
// claude_message_id is non-empty, or "" if none exists. The sync
// engine uses this to detect cross-sync splits of a single
// streaming response (next sync's first appended assistant entry
// shares the message.id of the previously-stored last assistant).
func (db *DB) LastClaudeMessageID(ctx context.Context, sessionID string) string {
	var s sql.NullString
	err := db.Reader().QueryRow(ctx,
		`SELECT claude_message_id FROM messages
		 WHERE session_id = ?
		   AND role = 'assistant'
		   AND claude_message_id != ''
		 ORDER BY ordinal DESC
		 LIMIT 1`,
		sessionID,
	).Scan(&s)
	if err != nil || !s.Valid {
		return ""
	}
	return s.String
}

// LastClaudeAssistantOrdinal returns the ordinal of the message
// LastClaudeMessageID describes. The sync engine uses it to place a
// re-parsed streaming run at the ordinal the stored partial run already
// occupies.
func (db *DB) LastClaudeAssistantOrdinal(
	ctx context.Context, sessionID string,
) (int, bool) {
	var ordinal sql.NullInt64
	err := db.Reader().QueryRow(ctx,
		`SELECT ordinal FROM messages
		 WHERE session_id = ?
		   AND role = 'assistant'
		   AND claude_message_id != ''
		 ORDER BY ordinal DESC
		 LIMIT 1`,
		sessionID,
	).Scan(&ordinal)
	if err != nil || !ordinal.Valid {
		return 0, false
	}
	return int(ordinal.Int64), true
}

// savedPin captures the message identity needed to re-attach a pin
// after a full message replacement. source_uuid is preferred because
// it survives ordinal shifts. Role and content, together with the
// pin's occurrence rank inside its identity group, guard the
// fallback used for legacy rows and ambiguous source UUIDs: rank
// follows a message across ordinal shifts that leave the group
// intact, where a saved ordinal would name a different occurrence.
type savedPin struct {
	ordinary            bool
	timestamp           string
	prevContext         string
	SourceUUID          string
	Role                string
	content             string
	ordinal             int
	sourceUUIDCount     int
	sourceIdentityCount int
	sourceIdentityRank  int
	legacyIdentityCount int
	LegacyIdentityRank  int
	promptIdentityCount int
	promptIdentityRank  int
	messageFound        int
	note                *string
	createdAt           string
}

func ordinaryMessage(m Message) bool {
	return !m.IsSystem || m.SourceSubtype == parser.SourceSubtypeWithdrawn
}

// ReplaceSessionMessages deletes existing and inserts new messages
// in a single transaction. Any existing pins are preserved by
// re-attaching them to the new message rows that share the same
// unambiguous message identity (pins whose message no longer exists
// are dropped).
func (db *DB) ReplaceSessionMessages(ctx context.Context,
	sessionID string, msgs []Message,
) error {
	return db.replaceSessionMessages(ctx, sessionID, msgs, nil)
}

// UpsertSessionWithMessages writes the session and its messages atomically.
func (db *DB) UpsertSessionWithMessages(ctx context.Context, s Session, msgs []Message) error {
	return db.replaceSessionMessages(ctx, s.ID, msgs, &s)
}

func (db *DB) replaceSessionMessages(ctx context.Context,
	sessionID string, msgs []Message, sess *Session,
) error {
	policy := db.ToolResultImages()
	if sess != nil {
		stored := db.SessionForStorage(*sess)
		sess = &stored
	}
	t := time.Now()
	var lockWait time.Duration
	defer func() {
		if d := time.Since(t); d > slowOpThreshold {
			log.Printf(
				"db: ReplaceSessionMessages %s (%d msgs): %s (lock wait %s)",
				sessionID, len(msgs),
				d.Round(time.Millisecond),
				lockWait.Round(time.Millisecond),
			)
		}
	}()

	db.Mu.Lock()
	lockWait = time.Since(t)
	defer db.Mu.Unlock()
	tx, err := db.Writer().Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := CheckSessionPushReservationTx(ctx, tx, sessionID); err != nil {
		return err
	}
	ctx = db.WithToolPayloadCutoff(ctx, time.Now())
	msgs, _ = db.ProjectToolResultImagesForWrite(msgs, policy, db.ToolPayloadWriteCutoff(ctx))
	msgs = append([]Message(nil), msgs...)
	if _, err := ValidateAndSanitizeContext(ctx, nil, msgs, nil); err != nil {
		return err
	}
	rawMessages := msgs
	if sess != nil && db.UsageOnlyStorage() {
		msgs = UsageOnlyMessages(msgs, sess.Agent, false)
	} else {
		msgs = db.messagesForStorage(ctx, msgs)
	}

	// Prefer an in-place diff (append/merge shapes from streaming
	// syncs) so unchanged rows keep their rowids, pins, and FTS
	// entries; fall back to the full delete+reinsert for
	// truncations, reorders, and wholesale rewrites.
	plan, stored, useDiff, storedLoaded := db.planStoredMessageDiff(
		ctx, sessionID, msgs,
	)
	transcriptChanged := !storedLoaded ||
		!transcriptMessagesEqual(stored, msgs)

	if sess != nil {
		if err := db.upsertSessionTx(ctx, tx, *sess); err != nil {
			return err
		}
	}
	if useDiff {
		needsPinRemap, err := messageDiffNeedsPinRemapTx(ctx, tx, plan)
		if err != nil {
			return err
		}
		if needsPinRemap {
			useDiff = false
		}
	}
	queueGenerationBefore, queueExistedBefore, err := ArtifactExportGenerationTx(
		tx, sessionID,
	)
	if err != nil {
		return err
	}
	var pendingRecallRevocations RecallEvidenceRevocationEvents

	if err := carryRepositoryTouches(tx, sessionID, msgs); err != nil {
		return err
	}
	if err := reconcileReplacedConversationTx(tx, sessionID, msgs, plan, useDiff, db.UsageOnlyStorage()); err != nil {
		return err
	}
	if useDiff {
		if err := applySessionMessageDiffTx(ctx, tx, sessionID, plan); err != nil {
			return err
		}
	} else if err := replaceSessionMessagesTx(tx, sessionID, msgs); err != nil {
		return err
	}
	if transcriptChanged {
		if err := BumpTranscriptRevisionTx(tx, sessionID); err != nil {
			return err
		}
	} else if !useDiff && dialogueMessagesChanged(stored, msgs) {
		if err := bumpSearchChangeRevisionTx(tx); err != nil {
			return err
		}
	}
	if !db.UsageOnlyStorage() {
		if err := RefreshSessionPromptPRLinksTx(ctx, tx, sessionID); err != nil {
			return err
		}
	}
	if err := refreshMessageDiffImageTextTx(tx, sessionID, plan, useDiff); err != nil {
		return err
	}
	if !useDiff || len(plan.Updates) > 0 {
		if err := ReconcileRecallEvidenceForSessionTx(
			ctx, tx, sessionID, &pendingRecallRevocations,
		); err != nil {
			return err
		}
	}
	// A full message replacement re-normalizes every row, so clear the
	// incremental-append marker parse-diff reads (see ResetIncrementalMarkerTx).
	if err := ResetIncrementalMarkerTx(tx, sessionID); err != nil {
		return err
	}
	if db.UsageOnlyStorage() {
		err = updateUsageOnlyAutomationTx(tx, sessionID, rawMessages)
	} else {
		err = UpdateSessionAutomationFromMessagesTx(tx, sessionID)
	}
	if err != nil {
		return err
	}
	if db.UsageOnlyStorage() {
		err = SettleUsageOnlySignalsTx(tx, sessionID)
	} else {
		// The new messages invalidate any findings scanned from the old content,
		// so clear them and reset the scan state (empty version => secrets scan
		// --backfill re-scans). ReplaceSessionContent does not call this method;
		// it supplies fresh findings via ReplaceSecretFindingsTx directly.
		if transcriptChanged {
			if err := ReplaceSecretFindingsTx(tx, sessionID, nil, 0, ""); err != nil {
				return err
			}
		}
		err = InvalidateSessionSignalsTx(ctx, tx, sessionID)
	}
	if err != nil {
		return err
	}
	if err := EnqueueArtifactExportIfGenerationUnchangedTx(
		tx, sessionID, queueGenerationBefore, queueExistedBefore,
	); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	db.NotifyUsageSessions([]string{sessionID})
	pendingRecallRevocations.Flush()
	return nil
}

// replaceSessionMessagesFromTx replaces only the session's rows at or
// after fromOrdinal with msgs, leaving earlier rows, their tool calls,
// result events, and FTS entries untouched. Pins on replaced rows are
// re-attached by the same identity rules as the full replace.
func replaceSessionMessagesFromTx(ctx context.Context,
	tx *sql.Tx, sessionID string, fromOrdinal int, msgs []Message,
) error {
	pins, err := savePinsFromTx(tx, sessionID, fromOrdinal)
	if err != nil {
		return err
	}
	if err := deleteSessionMessagesFromTx(ctx, tx, sessionID, fromOrdinal); err != nil {
		return err
	}
	if err := writeMessagesTx(tx, msgs); err != nil {
		return err
	}
	return RestorePinsTx(tx, sessionID, pins)
}

// deleteSessionMessagesFromTx deletes the session's message rows at or after
// fromOrdinal with their tool calls, result events, and agent state.
func deleteSessionMessagesFromTx(ctx context.Context,
	tx *sql.Tx, sessionID string, fromOrdinal int,
) error {
	for _, stmt := range []struct{ query, what string }{
		{
			`DELETE FROM tool_calls WHERE message_id IN (
			SELECT id FROM messages WHERE session_id = ? AND ordinal >= ?)`,
			"tool_calls",
		},
		{
			`DELETE FROM tool_result_events
			WHERE session_id = ? AND tool_call_message_ordinal >= ?`,
			"tool_result_events",
		},
		{
			`DELETE FROM tool_call_occurrence_agent_state
			WHERE session_id = ? AND message_ordinal >= ?`,
			"tool call agent state",
		},
		{
			`DELETE FROM messages WHERE session_id = ? AND ordinal >= ?`,
			"messages",
		},
	} {
		if _, err := tx.ExecContext(
			ctx, stmt.query, sessionID, fromOrdinal,
		); err != nil {
			return fmt.Errorf(
				"deleting %s from ordinal %d: %w", stmt.what, fromOrdinal, err,
			)
		}
	}
	return nil
}

// replaceSessionMessagesTx performs the full message-replace sequence within
// an existing transaction: saves pins, deletes old tool_calls /
// tool_result_events / messages (with FTS optimisation), inserts new messages
// + tool_calls + tool_result_events, then restores pins. Caller owns the lock
// and transaction lifecycle.
func replaceSessionMessagesTx(
	tx *sql.Tx, sessionID string, msgs []Message,
) error {
	pins, err := savePinsTx(tx, sessionID, msgs)
	if err != nil {
		return err
	}

	if err := deleteSessionMessagesTx(tx, sessionID); err != nil {
		return err
	}

	if len(msgs) > 0 {
		ids, err := insertMessagesTx(tx, msgs)
		if err != nil {
			return err
		}
		toolCalls := resolveToolCalls(msgs, ids)
		if err := insertToolCallsTx(tx, toolCalls); err != nil {
			return err
		}
		events := resolveToolResultEvents(msgs)
		if err := insertToolResultEventsTx(tx, events); err != nil {
			return err
		}
	}
	if err := journalConversationToolSessionTx(tx, sessionID); err != nil {
		return err
	}

	return RestorePinsTx(tx, sessionID, pins)
}

// BumpTranscriptRevisionTx advances the transcript revision for a
// mutated existing session. Touching local_modified_at fires the
// sync_marker trigger so push targets re-select the session.
func BumpTranscriptRevisionTx(tx transactionQueries, sessionID string) error {
	if err := bumpTranscriptRevision(tx, sessionID, true); err != nil {
		return err
	}
	// The previous revision's signal state can contain expired tool inputs.
	// Full writes install any new state after this bump. Incremental writes
	// advance the revision separately so they can still use the prior state.
	if _, err := tx.Exec("DELETE FROM session_signal_state WHERE session_id = ?", sessionID); err != nil {
		return err
	}
	if err := removeStrippedToolErrorsTx(tx, sessionID); err != nil {
		return err
	}
	return RefreshSessionCommitLinksTx(tx, sessionID)
}

// bumpInsertedTranscriptRevisionTx advances the revision for a session
// inserted in this same transaction. The INSERT trigger already stamped
// sync_marker, so skipping the local_modified_at touch avoids a
// redundant trigger recompute on every bulk-loaded session.
func bumpInsertedTranscriptRevisionTx(tx transactionQueries, sessionID string) error {
	if err := bumpTranscriptRevision(tx, sessionID, false); err != nil {
		return err
	}
	return RefreshSessionCommitLinksTx(tx, sessionID)
}

func bumpTranscriptRevision(
	tx transactionQueries, sessionID string, touchModified bool,
) error {
	// Advancing the revision revokes secret-scan and friction freshness in
	// the same transaction. The mutated transcript has content those
	// derived results never saw. Incremental sync recomputes later; the
	// atomic replace path re-stamps inside this transaction.
	query := `UPDATE sessions
		 SET transcript_revision = CAST(transcript_revision AS INTEGER) + 1,
		     local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now'),
		     secrets_rules_version = '',
		     friction_rules_version = ''
		 WHERE id = ?`
	if !touchModified {
		query = `UPDATE sessions
		 SET transcript_revision = CAST(transcript_revision AS INTEGER) + 1,
		     secrets_rules_version = '',
		     friction_rules_version = ''
		 WHERE id = ?`
	}
	result, err := tx.Exec(query, sessionID)
	if err != nil {
		return fmt.Errorf(
			"bumping transcript revision for %s: %w", sessionID, err,
		)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf(
			"reading transcript revision rows for %s: %w", sessionID, err,
		)
	}
	if rows != 1 {
		return fmt.Errorf(
			"bumping transcript revision for %s: updated %d rows",
			sessionID, rows,
		)
	}
	return nil
}

func deleteSessionMessageRowsTx(
	tx transactionQueries, sessionID string,
) error {
	// Rely on the AFTER DELETE triggers (messages_ad, messages_cjk_ad,
	// messages_trigram_ad) instead of dropping and recreating them per session.
	// DDL inside a write transaction bumps PRAGMA schema_version on every
	// session, invalidating prepared statement caches and forcing every reader
	// and writer connection to re-parse sqlite_master.
	if _, err := tx.Exec(
		"DELETE FROM messages WHERE session_id = ?", sessionID,
	); err != nil {
		return fmt.Errorf("deleting old messages: %w", err)
	}
	return nil
}

func deleteSessionMessagesTx(tx transactionQueries, sessionID string) error {
	if _, err := tx.Exec(
		"DELETE FROM tool_calls WHERE session_id = ?;"+strings.ReplaceAll(counterTemplate, "{{counter}}", ArchiveMetadataAnalyticsChangeRevisionKey),
		sessionID,
	); err != nil {
		return fmt.Errorf("deleting old tool_calls: %w", err)
	}
	if _, err := tx.Exec(
		"DELETE FROM tool_result_events WHERE session_id = ?",
		sessionID,
	); err != nil {
		return fmt.Errorf(
			"deleting old tool_result_events: %w", err,
		)
	}
	if err := deleteSessionMessageRowsTx(tx, sessionID); err != nil {
		return err
	}
	// Machine-local side tables are keyed by session id without foreign
	// keys; hard deletes must not leave checkpoint, blob, or signal-state
	// orphans behind.
	for _, stmt := range []string{
		"DELETE FROM parser_checkpoints WHERE session_id = ?",
		"DELETE FROM parser_checkpoint_blobs WHERE session_id = ?",
		"DELETE FROM session_signal_state WHERE session_id = ?",
		"DELETE FROM tool_call_occurrence_agent_state WHERE session_id = ?",
	} {
		if _, err := tx.Exec(stmt, sessionID); err != nil {
			return fmt.Errorf("deleting session side rows: %w", err)
		}
	}
	return nil
}

// ReplaceSessionContent atomically replaces a session's messages, signal
// columns, and secret findings in one transaction, so the derived data can
// never diverge from the messages it was computed from.
func (db *DB) ReplaceSessionContent(ctx context.Context,
	sessionID string, msgs []Message,
	signals SessionSignalUpdate, findings []SecretFinding,
) error {
	return db.replaceSessionContent(ctx,
		sessionID, msgs, signals, findings, nil, nil,
	)
}

// ReplaceSessionContentWithCheckpoint replaces a session's content and
// persists the parser checkpoint in the same transaction, so the archive
// can never contain committed content whose resume state is missing. The
// checkpoint params are optional (nil skips the upsert).
func (db *DB) ReplaceSessionContentWithCheckpoint(ctx context.Context,
	sessionID string, msgs []Message,
	signals SessionSignalUpdate, findings []SecretFinding,
	cp *ParserCheckpoint, blobs *ParserCheckpointBlobs,
) error {
	return db.replaceSessionContent(ctx,
		sessionID, msgs, signals, findings, cp, blobs,
	)
}

func (db *DB) replaceSessionContent(ctx context.Context,
	sessionID string, msgs []Message,
	signals SessionSignalUpdate, findings []SecretFinding,
	cp *ParserCheckpoint, blobs *ParserCheckpointBlobs,
) error {
	policy := db.ToolResultImages()
	ctx = db.WithToolPayloadCutoff(ctx, time.Now())
	db.Mu.Lock()
	defer db.Mu.Unlock()

	msgs, _ = db.ProjectToolResultImagesForWrite(msgs, policy, db.ToolPayloadWriteCutoff(ctx))
	if len(msgs) > 0 {
		msgs = append([]Message(nil), msgs...)
		if _, err := ValidateAndSanitizeContext(ctx, nil, msgs, nil); err != nil {
			return err
		}
	}
	rawMessages := msgs
	msgs = db.messagesForStorage(ctx, msgs)
	if db.UsageOnlyStorage() {
		signals = usageOnlySignalUpdate()
		findings = nil
	}
	if db.ArchiveContent().OmitsToolContent() {
		signals.ToolObservations = []ToolObservation{}
	}

	// Apply tool observations before planning so rebuilt or newly inserted
	// tool rows carry their classifications in one pass while retained rows
	// are updated in place by updateToolObservationsTx only when they differ.
	ApplyToolObservations(msgs, signals.ToolObservations)

	// Same diff-vs-full decision as ReplaceSessionMessages: this is
	// the hot path for streaming chunk-merge full-parse fallbacks.
	plan, stored, useDiff, storedLoaded := db.planStoredMessageDiff(
		ctx, sessionID, msgs,
	)
	transcriptChanged := !storedLoaded ||
		!transcriptMessagesEqual(stored, msgs)

	tx, err := db.Writer().Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := CheckSessionPushReservationTx(ctx, tx, sessionID); err != nil {
		return err
	}
	if useDiff {
		needsPinRemap, err := messageDiffNeedsPinRemapTx(ctx, tx, plan)
		if err != nil {
			return err
		}
		if needsPinRemap {
			useDiff = false
		}
	}
	if signals.ToolObservations != nil {
		if !useDiff || retainedToolObservationsMatch(stored, msgs, plan) {
			signals.ToolObservations = nil
		}
	}
	queueGenerationBefore, queueExistedBefore, err := ArtifactExportGenerationTx(
		tx, sessionID,
	)
	if err != nil {
		return err
	}
	var pendingRecallRevocations RecallEvidenceRevocationEvents

	if err := carryRepositoryTouches(tx, sessionID, msgs); err != nil {
		return err
	}
	if err := reconcileReplacedConversationTx(tx, sessionID, msgs, plan, useDiff, db.UsageOnlyStorage()); err != nil {
		return err
	}
	if useDiff {
		if err := applySessionMessageDiffTx(ctx, tx, sessionID, plan); err != nil {
			return err
		}
	} else {
		if err := replaceSessionMessagesTx(tx, sessionID, msgs); err != nil {
			return err
		}
	}
	if transcriptChanged {
		if err := BumpTranscriptRevisionTx(tx, sessionID); err != nil {
			return err
		}
	} else if !useDiff && dialogueMessagesChanged(stored, msgs) {
		if err := bumpSearchChangeRevisionTx(tx); err != nil {
			return err
		}
	}
	if !db.UsageOnlyStorage() {
		if err := RefreshSessionPromptPRLinksTx(ctx, tx, sessionID); err != nil {
			return err
		}
	}
	if err := refreshMessageDiffImageTextTx(tx, sessionID, plan, useDiff); err != nil {
		return err
	}
	if !useDiff || len(plan.Updates) > 0 {
		if err := ReconcileRecallEvidenceForSessionTx(
			ctx, tx, sessionID, &pendingRecallRevocations,
		); err != nil {
			return err
		}
	}
	// Every message row is now the full-parse shape, so this row is no
	// longer incremental-append skew: clear the marker parse-diff reads.
	if err := ResetIncrementalMarkerTx(tx, sessionID); err != nil {
		return err
	}
	if db.UsageOnlyStorage() {
		err = updateUsageOnlyAutomationTx(tx, sessionID, rawMessages)
	} else {
		err = UpdateSessionAutomationFromMessagesTx(tx, sessionID)
	}
	if err != nil {
		return err
	}
	if err := updateSessionSignalsTx(tx, sessionID, signals); err != nil {
		return err
	}
	// ReplaceSecretFindingsTx is the sole writer of secret_leak_count/
	// secrets_rules_version (updateSessionSignalsTx leaves them untouched), so
	// the count cannot diverge from the findings it summarizes.
	if err := ReplaceSecretFindingsTx(tx, sessionID, findings,
		signals.SecretLeakCount, signals.SecretsRulesVersion); err != nil {
		return err
	}
	if err := EnqueueArtifactExportIfGenerationUnchangedTx(
		tx, sessionID, queueGenerationBefore, queueExistedBefore,
	); err != nil {
		return err
	}
	if cp == nil || blobs == nil {
		// A full replacement without safe resume state invalidates any
		// checkpoint for the previous projection. Leaving it behind would
		// pair a newer committed transcript with an older cursor and hash.
		if err := deleteParserCheckpointTx(ctx, tx, sessionID); err != nil {
			return err
		}
	} else {
		c := *cp
		b := *blobs
		// The checkpoint row is keyed by session id just like the blobs.
		// The engine may hand in a parser-native id while the write lands
		// under an idPrefix-rewritten session id; storing the two tables
		// under different ids would strand the resume state and let a
		// prefixed session overwrite (or borrow) a local checkpoint that
		// shares the same native id.
		c.SessionID = sessionID
		b.SessionID = sessionID
		if err := db.upsertParserCheckpointTx(ctx, tx, c, b); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	db.NotifyUsageSessions([]string{sessionID})
	pendingRecallRevocations.Flush()
	return nil
}

func UpdateSessionAutomationFromMessagesTx(
	tx transactionQueries, sessionID string,
) error {
	want, rowAutomated, ok, err := sessionAutomationStateTx(
		tx, sessionID,
	)
	if err != nil || !ok {
		return err
	}
	if want == rowAutomated {
		return nil
	}
	return setSessionAutomationTx(tx, sessionID, want)
}

func setSessionAutomationFromMessagesTx(
	tx transactionQueries, sessionID string,
) error {
	want, rowAutomated, ok, err := sessionAutomationStateTx(
		tx, sessionID,
	)
	if err != nil || !ok || !want || rowAutomated {
		return err
	}
	return setSessionAutomationTx(tx, sessionID, true)
}

func sessionAutomationStateTx(
	tx transactionQueries, sessionID string,
) (want, rowAutomated, ok bool, err error) {
	var (
		firstMessage     sql.NullString
		firstUserMessage sql.NullString
		firstUserSubtype sql.NullString
		userMsgCount     int
		sessionKind      string
		entrypoint       string
	)
	err = tx.QueryRow(`
		SELECT
			s.session_kind,
			s.entrypoint,
			s.first_message,
			s.user_message_count,
			s.is_automated,
			first_user.content,
			first_user.source_subtype
		FROM sessions s
		LEFT JOIN messages first_user ON first_user.id = (
			SELECT m.id
			FROM messages m
			WHERE m.session_id = s.id
			  AND m.role = 'user'
			  AND m.source_subtype <> 'tool_result'
			  AND m.is_system = 0
			  AND TRIM(m.content) <> ''
			ORDER BY m.ordinal
			LIMIT 1
		)
		WHERE s.id = ?`,
		sessionID,
	).Scan(
		&sessionKind,
		&entrypoint,
		&firstMessage, &userMsgCount,
		&rowAutomated, &firstUserMessage, &firstUserSubtype,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, false, nil
	}
	if err != nil {
		return false, false, false, fmt.Errorf(
			"reading automation candidate for %s: %w",
			sessionID, err,
		)
	}

	want = IsAutomatedSessionMetadata(sessionKind, entrypoint) ||
		IsAutomatedFromTextCandidates(
			userMsgCount, firstUserMessage, firstMessage,
			firstUserSubtype.String == parser.SourceSubtypeAcceptedPlan,
		)
	return want, rowAutomated, true, nil
}

func setSessionAutomationTx(
	tx transactionQueries, sessionID string, isAutomated bool,
) error {
	clearable := clearableHeadlessWorkerSQL("? = 1")
	if _, err := tx.Exec(`
		UPDATE sessions
		   SET is_automated = ?,
		       relationship_type = CASE
		           WHEN relationship_type = 'subagent' AND `+clearable+`
		           THEN ''
		           WHEN COALESCE(relationship_type, '') = ''
		            AND COALESCE(parent_session_id, '') = ''
		            AND `+parserRelationshipSQL+` = 'subagent'
		            AND NOT (`+clearable+`)
		           THEN 'subagent'
		           ELSE relationship_type
		       END,
		       parser_relationship_type = CASE
		           WHEN relationship_type = 'subagent' AND `+clearable+`
		           THEN COALESCE(parser_relationship_type, 'subagent')
		           ELSE parser_relationship_type
		       END,
		       local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		 WHERE id = ?`,
		isAutomated, isAutomated, isAutomated, isAutomated, sessionID,
	); err != nil {
		return fmt.Errorf(
			"updating is_automated from messages for %s: %w",
			sessionID, err,
		)
	}
	return nil
}

func savePinsTx(tx transactionQueries, sessionID string, incoming []Message) ([]savedPin, error) {
	pins, err := savePinsFromTx(tx, sessionID, math.MinInt)
	if err != nil {
		return nil, err
	}
	// A Grok migration can introduce additional identical replies. Use the
	// ordered matches from history reconciliation before falling back to rank.
	legacy := make(map[int]*savedPin)
	for i := range pins {
		if pins[i].messageFound != 0 && pins[i].SourceUUID == "" {
			legacy[pins[i].ordinal] = &pins[i]
		}
	}
	if len(legacy) > 0 {
		for i := range incoming {
			m := &incoming[i]
			if m.legacyPinOrdinal == nil || m.SourceUUID == "" || m.IsSystem {
				continue
			}
			if pin := legacy[*m.legacyPinOrdinal]; pin != nil && pin.Role == m.Role && (pin.content == m.PriorContent || m.PriorContent == "" && pin.content == m.Content) {
				pin.SourceUUID, pin.sourceUUIDCount = m.SourceUUID, 1
			}
		}
	}
	if err := identifyLegacyVSCodePinsTx(tx, sessionID, pins, incoming); err != nil {
		return nil, err
	}
	for _, pin := range legacy {
		if pin.ordinary && pin.SourceUUID == "" && pin.Role == "assistant" {
			pin.content = renderedPinContent(pin, incoming)
		}
	}
	return pins, nil
}

// Use the new rendering only when the whole pinned group changed alike.
// Restore still checks its size and occurrence rank against the inserted rows.
func renderedPinContent(pin *savedPin, incoming []Message) string {
	var content string
	count := 0
	for i := range incoming {
		m := &incoming[i]
		if m.IsSystem || m.Role != pin.Role {
			continue
		}
		if pin.timestamp != "" && m.Timestamp != pin.timestamp {
			continue
		}
		if m.Content == pin.content {
			return pin.content
		}
		if m.PriorContent != "" && (m.PriorContent == pin.content || parser.NormalizeUnicode(m.Content) == pin.content) {
			if count > 0 && content != m.Content {
				return pin.content
			}
			content = m.Content
			count++
		}
	}
	if count == pin.legacyIdentityCount {
		return content
	}
	return pin.content
}

// LegacyVSCodeReplyAnchor identifies a request by its prompt and timestamp.
// Ordinal locates the old reply; SourceUUID names the incoming reply.
type LegacyVSCodeReplyAnchor struct {
	Ordinal                              int
	Prompt, Timestamp, SourceUUID, Agent string
}

// legacyVSCodeReplyAnchors extracts adjacent prompt/reply pairs emitted by the
// shared VS Code parser. Empty prompts and system rows cannot anchor a reply.
func legacyVSCodeReplyAnchors(messages []Message) []LegacyVSCodeReplyAnchor {
	var anchors []LegacyVSCodeReplyAnchor
	for i, reply := range messages {
		if i == 0 || reply.Role != "assistant" || reply.IsSystem {
			continue
		}
		prompt := messages[i-1]
		if prompt.Role != "user" || prompt.IsSystem || prompt.Content == "" || prompt.Ordinal+1 != reply.Ordinal || prompt.Timestamp != reply.Timestamp {
			continue
		}
		anchors = append(anchors, LegacyVSCodeReplyAnchor{Ordinal: reply.Ordinal, Prompt: prompt.Content, Timestamp: reply.Timestamp, SourceUUID: reply.SourceUUID})
	}
	return anchors
}

// MatchLegacyVSCodeReplyAnchors returns native reply IDs only for unique,
// unchanged prompt/timestamp pairs. The pin restore still checks ID uniqueness.
func MatchLegacyVSCodeReplyAnchors(old, incoming []LegacyVSCodeReplyAnchor) map[int]string {
	type anchorKey struct {
		prompt    string
		timestamp time.Time
	}
	keyFor := func(a LegacyVSCodeReplyAnchor) (anchorKey, bool) {
		stamp, err := time.Parse(time.RFC3339Nano, a.Timestamp)
		return anchorKey{a.Prompt, stamp.UTC()}, err == nil && !stamp.IsZero()
	}
	type match struct {
		uuid  string
		count int
	}
	incomingMatches := map[anchorKey]match{}
	for _, a := range incoming {
		key, ok := keyFor(a)
		if !ok {
			continue
		}
		m := incomingMatches[key]
		m.uuid, m.count = a.SourceUUID, m.count+1
		incomingMatches[key] = m
	}
	oldCounts := map[anchorKey]int{}
	for _, a := range old {
		if key, ok := keyFor(a); ok {
			oldCounts[key]++
		}
	}
	matches := map[int]string{}
	for _, a := range old {
		key, ok := keyFor(a)
		m := incomingMatches[key]
		if ok && oldCounts[key] == 1 && m.count == 1 && strings.HasPrefix(m.uuid, a.Agent+":assistant:") {
			matches[a.Ordinal] = m.uuid
		}
	}
	return matches
}

func LoadLegacyVSCodeReplyAnchorsTx(tx transactionQueries, schema, sessionID string) ([]LegacyVSCodeReplyAnchor, error) {
	rows, err := tx.Query(fmt.Sprintf(`
  SELECT a.ordinal, u.content, a.timestamp, a.source_uuid, s.agent
  FROM %[1]s.messages a
  JOIN %[1]s.messages u ON u.session_id = a.session_id AND u.ordinal = a.ordinal - 1
  JOIN %[1]s.sessions s ON s.id = a.session_id
  WHERE a.session_id = ? AND s.agent IN ('vscode-copilot', 'positron')
    AND a.role = 'assistant' AND u.role = 'user'
    AND a.is_system = 0 AND u.is_system = 0
    AND u.content != '' AND a.timestamp = u.timestamp`, schema), sessionID)
	if err != nil {
		return nil, fmt.Errorf("reading legacy reply anchors: %w", err)
	}
	defer rows.Close()
	var anchors []LegacyVSCodeReplyAnchor
	for rows.Next() {
		var a LegacyVSCodeReplyAnchor
		if err := rows.Scan(&a.Ordinal, &a.Prompt, &a.Timestamp, &a.SourceUUID, &a.Agent); err != nil {
			return nil, fmt.Errorf("scanning legacy reply anchor: %w", err)
		}
		anchors = append(anchors, a)
	}
	return anchors, rows.Err()
}

func identifyLegacyVSCodePinsTx(tx transactionQueries, sessionID string, pins []savedPin, incoming []Message) error {
	if !slices.ContainsFunc(pins, func(p savedPin) bool { return p.SourceUUID == "" && p.Role == "assistant" && p.messageFound != 0 }) {
		return nil
	}
	old, err := LoadLegacyVSCodeReplyAnchorsTx(tx, "main", sessionID)
	if err != nil {
		return err
	}
	IdentifyLegacyVSCodePins(pins, MatchLegacyVSCodeReplyAnchors(old, legacyVSCodeReplyAnchors(incoming)))
	return nil
}

func IdentifyLegacyVSCodePins(pins []savedPin, matches map[int]string) {
	for i := range pins {
		pin := &pins[i]
		if uuid := matches[pin.ordinal]; uuid != "" && pin.SourceUUID == "" && pin.Role == "assistant" && pin.messageFound != 0 {
			pin.SourceUUID, pin.sourceUUIDCount = uuid, 1
		}
	}
}

// savePinsFromTx saves the pins whose message sits at or after
// fromOrdinal, the rows a ranged replacement deletes.
func savePinsFromTx(
	tx transactionQueries, sessionID string, fromOrdinal int,
) ([]savedPin, error) {
	return SavePinsFromSchemaTx(tx, "main", sessionID, fromOrdinal)
}

func SavePinsFromSchemaTx(tx transactionQueries, schema, sessionID string, fromOrdinal int) ([]savedPin, error) {
	// Save existing pins before deletion. The ON DELETE CASCADE on
	// pinned_messages.message_id would otherwise wipe them when
	// messages are deleted below. source_uuid comes from the joined
	// message row; LEFT JOIN keeps pins on legacy rows whose
	// message_id no longer resolves cleanly. All identity counts, ranks, and
	// undated prefix digests are computed in a single linear O(N) pass over
	// the session's messages (never building quadratic SQL prefixes).
	pinRows, err := tx.Query(fmt.Sprintf(`
		SELECT p.ordinal, COALESCE(m.source_uuid, ''),
			COALESCE(m.role, ''), COALESCE(m.content, ''), COALESCE(m.timestamp, ''),
			CASE WHEN m.id IS NULL THEN 0 ELSE 1 END,
			COALESCE((m.is_system = 0 OR m.source_subtype = 'withdrawn'), 0),
			p.note, p.created_at
		FROM %[1]s.pinned_messages p
		LEFT JOIN %[1]s.messages m ON m.id = p.message_id
		WHERE p.session_id = ? AND (m.id IS NULL OR m.ordinal >= ?)`, schema),
		sessionID, fromOrdinal,
	)
	if err != nil {
		return nil, fmt.Errorf("saving pins: %w", err)
	}
	defer pinRows.Close()
	pins := make([]savedPin, 0)
	needsMsgScan := false
	needsUndatedPrefix := false
	for pinRows.Next() {
		var sp savedPin
		if err := pinRows.Scan(
			&sp.ordinal, &sp.SourceUUID, &sp.Role, &sp.content, &sp.timestamp,
			&sp.messageFound, &sp.ordinary,
			&sp.note, &sp.createdAt,
		); err != nil {
			return nil, fmt.Errorf("scanning pin: %w", err)
		}
		if sp.messageFound != 0 {
			needsMsgScan = true
			if sp.SourceUUID == "" && sp.timestamp == "" {
				needsUndatedPrefix = true
			}
		}
		pins = append(pins, sp)
	}
	if err := pinRows.Err(); err != nil {
		return nil, fmt.Errorf("iterating pins: %w", err)
	}
	if err := pinRows.Close(); err != nil {
		return nil, fmt.Errorf("closing pins: %w", err)
	}
	if !needsMsgScan {
		return pins, nil
	}

	msgRows, err := tx.Query(fmt.Sprintf(`
		SELECT ordinal, COALESCE(source_uuid, ''), role, content, COALESCE(timestamp, ''),
			(is_system = 0 OR source_subtype = 'withdrawn')
		FROM %[1]s.messages
		WHERE session_id = ?
		ORDER BY ordinal ASC`, schema),
		sessionID,
	)
	if err != nil {
		return nil, fmt.Errorf("reading messages for saved pins: %w", err)
	}
	defer msgRows.Close()

	type scanMsg struct {
		ordinal    int
		sourceUUID string
		role       string
		content    string
		timestamp  string
		ordinary   bool
		prevDigest string
	}
	var msgs []scanMsg
	prefix := NewOrdinaryPrefixHasher()
	for msgRows.Next() {
		var m scanMsg
		if err := msgRows.Scan(
			&m.ordinal, &m.sourceUUID, &m.role, &m.content, &m.timestamp, &m.ordinary,
		); err != nil {
			return nil, fmt.Errorf("scanning message for saved pins: %w", err)
		}
		if needsUndatedPrefix {
			m.prevDigest = prefix.DigestHex()
			if m.ordinary && (m.role == "user" || m.role == "assistant") {
				prefix.Append(m.role, m.content)
			}
		}
		msgs = append(msgs, m)
	}
	if err := msgRows.Err(); err != nil {
		return nil, fmt.Errorf("iterating messages for saved pins: %w", err)
	}
	if err := msgRows.Close(); err != nil {
		return nil, fmt.Errorf("closing messages for saved pins: %w", err)
	}

	byOrd := make(map[int]scanMsg, len(msgs))
	for _, m := range msgs {
		byOrd[m.ordinal] = m
	}

	type uuidIdentKey struct{ uuid, role, content string }
	type legacyDatedKey struct {
		role, content, timestamp string
		ordinary                 bool
	}
	type legacyUndatedKey struct {
		role, content, prevDigest string
		ordinary                  bool
	}
	type promptDatedKey struct{ text, timestamp string }
	type promptUndatedKey struct{ text, prevDigest string }

	uuidCounts := make(map[string]int)
	uuidIdentCounts := make(map[uuidIdentKey]int)
	legacyDatedCounts := make(map[legacyDatedKey]int)
	legacyUndatedCounts := make(map[legacyUndatedKey]int)
	promptDatedCounts := make(map[promptDatedKey]int)
	promptUndatedCounts := make(map[promptUndatedKey]int)

	for _, m := range msgs {
		if m.sourceUUID != "" {
			uuidCounts[m.sourceUUID]++
			uuidIdentCounts[uuidIdentKey{m.sourceUUID, m.role, m.content}]++
		}
		if m.timestamp != "" {
			legacyDatedCounts[legacyDatedKey{m.role, m.content, m.timestamp, m.ordinary}]++
		}
		if needsUndatedPrefix {
			legacyUndatedCounts[legacyUndatedKey{m.role, m.content, m.prevDigest, m.ordinary}]++
		}
		if m.role == "user" && m.ordinary {
			pt := promptPinText(m.content)
			if m.timestamp != "" {
				promptDatedCounts[promptDatedKey{pt, m.timestamp}]++
			}
			if needsUndatedPrefix {
				promptUndatedCounts[promptUndatedKey{pt, m.prevDigest}]++
			}
		}
	}

	pinsByOrd := make(map[int][]*savedPin, len(pins))
	for i := range pins {
		sp := &pins[i]
		if sp.messageFound == 0 {
			continue
		}
		if sm, ok := byOrd[sp.ordinal]; ok && sp.timestamp == "" && needsUndatedPrefix {
			sp.prevContext = sm.prevDigest
		}
		if sp.SourceUUID != "" {
			sp.sourceUUIDCount = uuidCounts[sp.SourceUUID]
			sp.sourceIdentityCount = uuidIdentCounts[uuidIdentKey{sp.SourceUUID, sp.Role, sp.content}]
		}
		if sp.timestamp != "" {
			sp.legacyIdentityCount = legacyDatedCounts[legacyDatedKey{sp.Role, sp.content, sp.timestamp, sp.ordinary}]
			if sp.Role == "user" && sp.SourceUUID == "" && sp.ordinary {
				sp.promptIdentityCount = promptDatedCounts[promptDatedKey{promptPinText(sp.content), sp.timestamp}]
			}
		} else if needsUndatedPrefix {
			sp.legacyIdentityCount = legacyUndatedCounts[legacyUndatedKey{sp.Role, sp.content, sp.prevContext, sp.ordinary}]
			if sp.Role == "user" && sp.SourceUUID == "" && sp.ordinary {
				sp.promptIdentityCount = promptUndatedCounts[promptUndatedKey{promptPinText(sp.content), sp.prevContext}]
			}
		}
		pinsByOrd[sp.ordinal] = append(pinsByOrd[sp.ordinal], sp)
	}

	// Single linear pass to assign occurrence ranks (<= m.ordinal).
	uuidIdentSeen := make(map[uuidIdentKey]int)
	legacyDatedSeen := make(map[legacyDatedKey]int)
	legacyUndatedSeen := make(map[legacyUndatedKey]int)
	promptDatedSeen := make(map[promptDatedKey]int)
	promptUndatedSeen := make(map[promptUndatedKey]int)

	for _, m := range msgs {
		if m.sourceUUID != "" {
			uuidIdentSeen[uuidIdentKey{m.sourceUUID, m.role, m.content}]++
		}
		if m.timestamp != "" {
			legacyDatedSeen[legacyDatedKey{m.role, m.content, m.timestamp, m.ordinary}]++
		}
		if needsUndatedPrefix {
			legacyUndatedSeen[legacyUndatedKey{m.role, m.content, m.prevDigest, m.ordinary}]++
		}
		if m.role == "user" && m.ordinary {
			pt := promptPinText(m.content)
			if m.timestamp != "" {
				promptDatedSeen[promptDatedKey{pt, m.timestamp}]++
			}
			if needsUndatedPrefix {
				promptUndatedSeen[promptUndatedKey{pt, m.prevDigest}]++
			}
		}
		for _, sp := range pinsByOrd[m.ordinal] {
			if sp.SourceUUID != "" {
				sp.sourceIdentityRank = uuidIdentSeen[uuidIdentKey{sp.SourceUUID, sp.Role, sp.content}]
			}
			if sp.timestamp != "" {
				sp.LegacyIdentityRank = legacyDatedSeen[legacyDatedKey{sp.Role, sp.content, sp.timestamp, sp.ordinary}]
				if sp.Role == "user" && sp.SourceUUID == "" && sp.ordinary {
					sp.promptIdentityRank = promptDatedSeen[promptDatedKey{promptPinText(sp.content), sp.timestamp}]
				}
			} else if needsUndatedPrefix {
				sp.LegacyIdentityRank = legacyUndatedSeen[legacyUndatedKey{sp.Role, sp.content, sp.prevContext, sp.ordinary}]
				if sp.Role == "user" && sp.SourceUUID == "" && sp.ordinary {
					sp.promptIdentityRank = promptUndatedSeen[promptUndatedKey{promptPinText(sp.content), sp.prevContext}]
				}
			}
		}
	}
	return pins, nil
}

type pinRestoreContext struct {
	unchangedSource      bool
	sameMessageCount     bool
	gptmeTimezoneUpgrade bool
	gptmeEvidence        GptmeTimestampEvidence
	usageOnly            bool
	storedMsgs           []Message
	newMsgs              []Message
	archiveSalt          string
	usageTurnAliases     UsageTurnAliasGraph
}

const (
	GptmeTimestampEvidenceMetadataPrefix = "gptme_ts_evidence:"
	UsageTurnAliasesMetadataPrefix       = "usage_turn_aliases:"
	UsageTurnDigestsMetadataPrefix       = "usage_turn_digests:"
)

// UsageTurnAlias links a pre-compaction derived usage-turn identity to its
// canonical post-compaction identity for the same retained assistant reply.
type UsageTurnAlias struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// UsageTurnAliasGraph tracks transitive equivalence classes among derived
// usage-turn identities across compactions for one live session.
type UsageTurnAliasGraph struct {
	adj map[string][]string
}

func newUsageTurnAliasGraph(edges map[string]string) UsageTurnAliasGraph {
	if len(edges) == 0 {
		return UsageTurnAliasGraph{}
	}
	adj := make(map[string][]string, len(edges)*2)
	add := func(a, b string) {
		if !slices.Contains(adj[a], b) {
			adj[a] = append(adj[a], b)
		}
	}
	for from, to := range edges {
		if !IsUsageTurnIdentity(from) || !IsUsageTurnIdentity(to) || from == to {
			continue
		}
		add(from, to)
		add(to, from)
	}
	if len(adj) == 0 {
		return UsageTurnAliasGraph{}
	}
	for k := range adj {
		slices.Sort(adj[k])
	}
	return UsageTurnAliasGraph{adj: adj}
}

// Equivalents returns uuid followed by every usage-turn identity transitively
// linked to it in deterministic order.
func (g UsageTurnAliasGraph) Equivalents(uuid string) []string {
	if uuid == "" {
		return nil
	}
	if len(g.adj) == 0 || len(g.adj[uuid]) == 0 {
		return []string{uuid}
	}
	seen := map[string]bool{uuid: true}
	queue := []string{uuid}
	for i := 0; i < len(queue); i++ {
		cur := queue[i]
		for _, next := range g.adj[cur] {
			if !seen[next] {
				seen[next] = true
				queue = append(queue, next)
			}
		}
	}
	if len(queue) > 2 {
		slices.Sort(queue[1:])
	}
	return queue
}

// LoadUsageTurnAliasesTx loads persisted compaction turn-identity aliases for
// liveSessionID from archive_metadata.
func LoadUsageTurnAliasesTx(ctx context.Context, tx *sql.Tx, liveSessionID string) (UsageTurnAliasGraph, error) {
	if liveSessionID == "" {
		return UsageTurnAliasGraph{}, nil
	}
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT value FROM archive_metadata WHERE key = ?`, UsageTurnAliasesMetadataPrefix+liveSessionID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return UsageTurnAliasGraph{}, nil
	}
	if err != nil {
		return UsageTurnAliasGraph{}, fmt.Errorf("loading usage turn aliases for %s: %w", liveSessionID, err)
	}
	var edges map[string]string
	if err := json.Unmarshal([]byte(raw), &edges); err != nil {
		return UsageTurnAliasGraph{}, fmt.Errorf("decoding usage turn aliases for %s: %w", liveSessionID, err)
	}
	return newUsageTurnAliasGraph(edges), nil
}

// SaveUsageTurnAliasesTx merges aliases into archive_metadata for liveSessionID.
func SaveUsageTurnAliasesTx(ctx context.Context, tx *sql.Tx, liveSessionID string, aliases []UsageTurnAlias) error {
	if liveSessionID == "" || len(aliases) == 0 {
		return nil
	}
	edges := make(map[string]string)
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT value FROM archive_metadata WHERE key = ?`, UsageTurnAliasesMetadataPrefix+liveSessionID).Scan(&raw)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("reading usage turn aliases for %s: %w", liveSessionID, err)
	}
	if raw != "" {
		_ = json.Unmarshal([]byte(raw), &edges)
	}
	changed := false
	for _, a := range aliases {
		if !IsUsageTurnIdentity(a.From) || !IsUsageTurnIdentity(a.To) || a.From == a.To {
			continue
		}
		if edges[a.From] != a.To {
			edges[a.From] = a.To
			changed = true
		}
	}
	if !changed {
		return nil
	}
	encoded, err := json.Marshal(edges, json.Deterministic(true))
	if err != nil {
		return fmt.Errorf("marshaling usage turn aliases for %s: %w", liveSessionID, err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO archive_metadata (key, value, updated_at)
		VALUES (?, ?, strftime('%Y-%m-%dT%H:%M:%fZ','now'))
		ON CONFLICT(key) DO UPDATE SET
			value = excluded.value,
			updated_at = excluded.updated_at`,
		UsageTurnAliasesMetadataPrefix+liveSessionID, string(encoded),
	); err != nil {
		return fmt.Errorf("saving usage turn aliases for %s: %w", liveSessionID, err)
	}
	return nil
}

// MergeUsageTurnAliasesJSON merges two serialized usage-turn alias maps,
// keeping all edges from both old and new archives.
func MergeUsageTurnAliasesJSON(oldRaw, newRaw string) (string, error) {
	merged := make(map[string]string)
	var oldEdges, newEdges map[string]string
	if oldRaw != "" {
		if err := json.Unmarshal([]byte(oldRaw), &oldEdges); err != nil {
			return "", fmt.Errorf("decoding old usage turn aliases: %w", err)
		}
	}
	if newRaw != "" {
		if err := json.Unmarshal([]byte(newRaw), &newEdges); err != nil {
			return "", fmt.Errorf("decoding new usage turn aliases: %w", err)
		}
	}
	for from, to := range oldEdges {
		if IsUsageTurnIdentity(from) && IsUsageTurnIdentity(to) && from != to {
			merged[from] = to
		}
	}
	for from, to := range newEdges {
		if !IsUsageTurnIdentity(from) || !IsUsageTurnIdentity(to) || from == to {
			continue
		}
		if prev, exists := merged[from]; exists && prev != to {
			if _, ok := merged[prev]; !ok {
				merged[prev] = to
			}
		}
		merged[from] = to
	}
	encoded, err := json.Marshal(merged, json.Deterministic(true))
	if err != nil {
		return "", fmt.Errorf("marshaling merged usage turn aliases: %w", err)
	}
	return string(encoded), nil
}

// LoadUsageTurnDigests loads persisted usage-turn content digests for
// liveSessionID from archive_metadata.
func (db *DB) LoadUsageTurnDigests(ctx context.Context, liveSessionID string) (map[string]string, error) {
	if db == nil || liveSessionID == "" {
		return nil, nil
	}
	var raw string
	err := db.Reader().QueryRowContext(ctx, `SELECT value FROM archive_metadata WHERE key = ?`, UsageTurnDigestsMetadataPrefix+liveSessionID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("loading usage turn digests for %s: %w", liveSessionID, err)
	}
	var digests map[string]string
	if err := json.Unmarshal([]byte(raw), &digests); err != nil {
		return nil, fmt.Errorf("decoding usage turn digests for %s: %w", liveSessionID, err)
	}
	return digests, nil
}

// SaveUsageTurnDigestsTx merges usage-turn content digests into
// archive_metadata for liveSessionID.
func SaveUsageTurnDigestsTx(ctx context.Context, tx *sql.Tx, liveSessionID string, digests map[string]string) error {
	if liveSessionID == "" || len(digests) == 0 {
		return nil
	}
	merged := make(map[string]string)
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT value FROM archive_metadata WHERE key = ?`, UsageTurnDigestsMetadataPrefix+liveSessionID).Scan(&raw)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("reading usage turn digests for %s: %w", liveSessionID, err)
	}
	if raw != "" {
		_ = json.Unmarshal([]byte(raw), &merged)
	}
	changed := false
	for k, v := range digests {
		if !IsUsageTurnIdentity(k) || v == "" {
			continue
		}
		if merged[k] != v {
			merged[k] = v
			changed = true
		}
	}
	if !changed {
		return nil
	}
	encoded, err := json.Marshal(merged, json.Deterministic(true))
	if err != nil {
		return fmt.Errorf("marshaling usage turn digests for %s: %w", liveSessionID, err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO archive_metadata (key, value, updated_at)
		VALUES (?, ?, strftime('%Y-%m-%dT%H:%M:%fZ','now'))
		ON CONFLICT(key) DO UPDATE SET
			value = excluded.value,
			updated_at = excluded.updated_at`,
		UsageTurnDigestsMetadataPrefix+liveSessionID, string(encoded),
	); err != nil {
		return fmt.Errorf("saving usage turn digests for %s: %w", liveSessionID, err)
	}
	return nil
}

// MergeUsageTurnDigestsJSON merges two serialized usage-turn content-digest
// maps, preserving entries from both archives.
func MergeUsageTurnDigestsJSON(oldRaw, newRaw string) (string, error) {
	merged := make(map[string]string)
	var oldMap, newMap map[string]string
	if oldRaw != "" {
		if err := json.Unmarshal([]byte(oldRaw), &oldMap); err != nil {
			return "", fmt.Errorf("decoding old usage turn digests: %w", err)
		}
	}
	if newRaw != "" {
		if err := json.Unmarshal([]byte(newRaw), &newMap); err != nil {
			return "", fmt.Errorf("decoding new usage turn digests: %w", err)
		}
	}
	for k, v := range oldMap {
		if IsUsageTurnIdentity(k) && v != "" {
			merged[k] = v
		}
	}
	for k, v := range newMap {
		if IsUsageTurnIdentity(k) && v != "" {
			merged[k] = v
		}
	}
	encoded, err := json.Marshal(merged, json.Deterministic(true))
	if err != nil {
		return "", fmt.Errorf("marshaling merged usage turn digests: %w", err)
	}
	return string(encoded), nil
}

// ComputeCompactedArchiveTurnAliases returns pre-compaction-to-post-compaction
// usage-turn aliases for assistant replies behind a compact boundary in a full
// transcript before usage-only projection removes prompts.
func ComputeCompactedArchiveTurnAliases(messages []Message, sessionID, salt string) []UsageTurnAlias {
	if salt == "" || len(messages) == 0 {
		return nil
	}
	prefix := NewOrdinaryPrefixHasher()
	continuous := NewOrdinaryPrefixHasher()
	sawCompact := false
	var aliases []UsageTurnAlias
	for _, m := range messages {
		if m.IsCompactBoundary {
			sawCompact = true
			prefix.Reset()
			prefix.Append("compact", m.Content)
			continue
		}
		ordinary := !m.IsSystem || m.SourceSubtype == parser.SourceSubtypeWithdrawn
		if !ordinary || (m.Role != "user" && m.Role != "assistant") {
			continue
		}
		sid := cmp.Or(sessionID, m.SessionID)
		if sawCompact && needsUsageTurnIdentity(sid, m) {
			postKey := UsageTurnIdentityKeyFromPrefix(sid, prefix.Digest(), m.Role, m.Content, salt)
			preKey := UsageTurnIdentityKeyFromPrefix(sid, continuous.Digest(), m.Role, m.Content, salt)
			if IsUsageTurnIdentity(preKey) && IsUsageTurnIdentity(postKey) && preKey != postKey {
				aliases = append(aliases, UsageTurnAlias{From: preKey, To: postKey})
			}
		}
		prefix.Append(m.Role, m.Content)
		continuous.Append(m.Role, m.Content)
	}
	return aliases
}

// GptmeTimestampEvidence classifies canonical UTC timestamps observed while
// parsing a gptme conversation.jsonl file by message role (and optionally by
// salted message digest) together with exact parse-time pre-v262 -> v262 UTC
// conversion pairs so restoration does not depend on the current process
// timezone and naive local wall-clock timestamps never leak onto explicitly
// offset messages.
type GptmeTimestampEvidence struct {
	Known         bool
	NaiveRole     map[string]bool
	ExplicitRole  map[string]bool
	NaiveMsg      map[string]bool
	ExplicitMsg   map[string]bool
	NaivePairs    map[string]bool
	NaiveMsgPairs map[string]bool
}

func gptmeEvidenceRoleKey(role, canonUTC string) string {
	return role + "\x00" + canonUTC
}

func gptmeEvidenceMsgKey(role, canonUTC, content, salt string) string {
	if role == "" || canonUTC == "" || content == "" || salt == "" {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(salt))
	mac.Write([]byte("gptme-ts-v1\x00"))
	mac.Write([]byte(role))
	mac.Write([]byte{0})
	mac.Write([]byte(canonUTC))
	mac.Write([]byte{0})
	mac.Write([]byte(SanitizeUTF8(content)))
	return fmt.Sprintf("%s\x00%s\x00%x", role, canonUTC, mac.Sum(nil)[:16])
}

func gptmeEvidencePairKey(role, pre262UTC, v262UTC string) string {
	if role == "" || pre262UTC == "" || v262UTC == "" {
		return ""
	}
	return role + "\x00" + pre262UTC + "\x00" + v262UTC
}

func gptmeEvidenceMsgPairKey(role, pre262UTC, v262UTC, content, salt string) string {
	if role == "" || pre262UTC == "" || v262UTC == "" || content == "" || salt == "" {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(salt))
	mac.Write([]byte("gptme-ts-pair-v1\x00"))
	mac.Write([]byte(role))
	mac.Write([]byte{0})
	mac.Write([]byte(pre262UTC))
	mac.Write([]byte{0})
	mac.Write([]byte(v262UTC))
	mac.Write([]byte{0})
	mac.Write([]byte(SanitizeUTF8(content)))
	return fmt.Sprintf("%s\x00%s\x00%s\x00%x", role, pre262UTC, v262UTC, mac.Sum(nil)[:16])
}

// BuildGptmeTimestampEvidence converts parse-time gptme timestamp observations
// into role-scoped and message-scoped evidence without storing raw text.
func BuildGptmeTimestampEvidence(obs []parser.GptmeTimestampObservation, salt string) GptmeTimestampEvidence {
	if len(obs) == 0 {
		return GptmeTimestampEvidence{}
	}
	var ev GptmeTimestampEvidence
	for _, o := range obs {
		canon := canonicalTimestampKey(o.UTC)
		role := string(o.Role)
		if canon == "" || role == "" {
			continue
		}
		ev.Known = true
		rk := gptmeEvidenceRoleKey(role, canon)
		mk := gptmeEvidenceMsgKey(role, canon, o.Content, salt)
		if o.IsExplicit {
			if ev.ExplicitRole == nil {
				ev.ExplicitRole = make(map[string]bool)
			}
			ev.ExplicitRole[rk] = true
			if mk != "" {
				if ev.ExplicitMsg == nil {
					ev.ExplicitMsg = make(map[string]bool)
				}
				ev.ExplicitMsg[mk] = true
			}
		} else {
			if ev.NaiveRole == nil {
				ev.NaiveRole = make(map[string]bool)
			}
			ev.NaiveRole[rk] = true
			if mk != "" {
				if ev.NaiveMsg == nil {
					ev.NaiveMsg = make(map[string]bool)
				}
				ev.NaiveMsg[mk] = true
			}
			if pre := canonicalTimestampKey(o.Pre262UTC); pre != "" {
				if pk := gptmeEvidencePairKey(role, pre, canon); pk != "" {
					if ev.NaivePairs == nil {
						ev.NaivePairs = make(map[string]bool)
					}
					ev.NaivePairs[pk] = true
				}
				if mpk := gptmeEvidenceMsgPairKey(role, pre, canon, o.Content, salt); mpk != "" {
					if ev.NaiveMsgPairs == nil {
						ev.NaiveMsgPairs = make(map[string]bool)
					}
					ev.NaiveMsgPairs[mpk] = true
				}
			}
		}
	}
	return ev
}

// Merge combines two gptme timestamp evidence sets monotonically.
func (e GptmeTimestampEvidence) Merge(other GptmeTimestampEvidence) GptmeTimestampEvidence {
	if !other.Known {
		return e
	}
	if !e.Known {
		return GptmeTimestampEvidence{
			Known:         true,
			NaiveRole:     maps.Clone(other.NaiveRole),
			ExplicitRole:  maps.Clone(other.ExplicitRole),
			NaiveMsg:      maps.Clone(other.NaiveMsg),
			ExplicitMsg:   maps.Clone(other.ExplicitMsg),
			NaivePairs:    maps.Clone(other.NaivePairs),
			NaiveMsgPairs: maps.Clone(other.NaiveMsgPairs),
		}
	}
	mergeMap := func(dst, src map[string]bool) map[string]bool {
		if len(src) == 0 {
			return maps.Clone(dst)
		}
		out := maps.Clone(dst)
		if out == nil {
			out = make(map[string]bool, len(src))
		}
		for k := range src {
			out[k] = true
		}
		return out
	}
	return GptmeTimestampEvidence{
		Known:         true,
		NaiveRole:     mergeMap(e.NaiveRole, other.NaiveRole),
		ExplicitRole:  mergeMap(e.ExplicitRole, other.ExplicitRole),
		NaiveMsg:      mergeMap(e.NaiveMsg, other.NaiveMsg),
		ExplicitMsg:   mergeMap(e.ExplicitMsg, other.ExplicitMsg),
		NaivePairs:    mergeMap(e.NaivePairs, other.NaivePairs),
		NaiveMsgPairs: mergeMap(e.NaiveMsgPairs, other.NaiveMsgPairs),
	}
}

type persistedGptmeTimestampEvidence struct {
	NaiveRole     []string `json:"naive_role,omitempty"`
	ExplicitRole  []string `json:"explicit_role,omitempty"`
	NaiveMsg      []string `json:"naive_msg,omitempty"`
	ExplicitMsg   []string `json:"explicit_msg,omitempty"`
	NaivePairs    []string `json:"naive_pairs,omitempty"`
	NaiveMsgPairs []string `json:"naive_msg_pairs,omitempty"`
}

func decodeGptmeTimestampEvidenceJSON(raw string) (GptmeTimestampEvidence, error) {
	if raw == "" {
		return GptmeTimestampEvidence{}, nil
	}
	var doc persistedGptmeTimestampEvidence
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		return GptmeTimestampEvidence{}, err
	}
	toMap := func(keys []string) map[string]bool {
		if len(keys) == 0 {
			return nil
		}
		m := make(map[string]bool, len(keys))
		for _, k := range keys {
			if k != "" {
				m[k] = true
			}
		}
		return m
	}
	if len(doc.NaiveRole) == 0 && len(doc.ExplicitRole) == 0 &&
		len(doc.NaiveMsg) == 0 && len(doc.ExplicitMsg) == 0 &&
		len(doc.NaivePairs) == 0 && len(doc.NaiveMsgPairs) == 0 {
		return GptmeTimestampEvidence{}, nil
	}
	return GptmeTimestampEvidence{
		Known:         true,
		NaiveRole:     toMap(doc.NaiveRole),
		ExplicitRole:  toMap(doc.ExplicitRole),
		NaiveMsg:      toMap(doc.NaiveMsg),
		ExplicitMsg:   toMap(doc.ExplicitMsg),
		NaivePairs:    toMap(doc.NaivePairs),
		NaiveMsgPairs: toMap(doc.NaiveMsgPairs),
	}, nil
}

func encodeGptmeTimestampEvidenceJSON(e GptmeTimestampEvidence) (string, error) {
	toSlice := func(m map[string]bool) []string {
		if len(m) == 0 {
			return nil
		}
		out := make([]string, 0, len(m))
		for k := range m {
			out = append(out, k)
		}
		slices.Sort(out)
		return out
	}
	doc := persistedGptmeTimestampEvidence{
		NaiveRole:     toSlice(e.NaiveRole),
		ExplicitRole:  toSlice(e.ExplicitRole),
		NaiveMsg:      toSlice(e.NaiveMsg),
		ExplicitMsg:   toSlice(e.ExplicitMsg),
		NaivePairs:    toSlice(e.NaivePairs),
		NaiveMsgPairs: toSlice(e.NaiveMsgPairs),
	}
	encoded, err := json.Marshal(doc, json.Deterministic(true))
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

// MergeGptmeTimestampEvidenceJSON merges two serialized gptme timestamp
// evidence blobs monotonically.
func MergeGptmeTimestampEvidenceJSON(oldRaw, newRaw string) (string, error) {
	oldEv, err := decodeGptmeTimestampEvidenceJSON(oldRaw)
	if err != nil {
		return "", fmt.Errorf("decoding old gptme timestamp evidence: %w", err)
	}
	newEv, err := decodeGptmeTimestampEvidenceJSON(newRaw)
	if err != nil {
		return "", fmt.Errorf("decoding new gptme timestamp evidence: %w", err)
	}
	return encodeGptmeTimestampEvidenceJSON(oldEv.Merge(newEv))
}

// LoadPersistedGptmeTimestampEvidenceTx loads archived gptme timestamp evidence
// for liveSessionID from archive_metadata.
func LoadPersistedGptmeTimestampEvidenceTx(ctx context.Context, tx *sql.Tx, liveSessionID string) (GptmeTimestampEvidence, error) {
	if liveSessionID == "" {
		return GptmeTimestampEvidence{}, nil
	}
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT value FROM archive_metadata WHERE key = ?`, GptmeTimestampEvidenceMetadataPrefix+liveSessionID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return GptmeTimestampEvidence{}, nil
	}
	if err != nil {
		return GptmeTimestampEvidence{}, fmt.Errorf("loading gptme timestamp evidence for %s: %w", liveSessionID, err)
	}
	ev, err := decodeGptmeTimestampEvidenceJSON(raw)
	if err != nil {
		return GptmeTimestampEvidence{}, fmt.Errorf("decoding gptme timestamp evidence for %s: %w", liveSessionID, err)
	}
	return ev, nil
}

// SaveGptmeTimestampEvidenceTx records the current live gptme session's
// parse-time timestamp evidence in archive_metadata. When observed.Known is
// true it replaces the live session's previous evidence so overwritten naive
// revisions never taint later explicit revisions; when observed.Known is false
// it preserves and returns the existing persisted evidence.
func SaveGptmeTimestampEvidenceTx(ctx context.Context, tx *sql.Tx, liveSessionID string, observed GptmeTimestampEvidence) (GptmeTimestampEvidence, error) {
	if liveSessionID == "" {
		return observed, nil
	}
	if !observed.Known {
		return LoadPersistedGptmeTimestampEvidenceTx(ctx, tx, liveSessionID)
	}
	encoded, err := encodeGptmeTimestampEvidenceJSON(observed)
	if err != nil {
		return GptmeTimestampEvidence{}, fmt.Errorf("marshaling gptme timestamp evidence for %s: %w", liveSessionID, err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO archive_metadata (key, value, updated_at)
		VALUES (?, ?, strftime('%Y-%m-%dT%H:%M:%fZ','now'))
		ON CONFLICT(key) DO UPDATE SET
			value = excluded.value,
			updated_at = excluded.updated_at`,
		GptmeTimestampEvidenceMetadataPrefix+liveSessionID, encoded,
	); err != nil {
		return GptmeTimestampEvidence{}, fmt.Errorf("saving gptme timestamp evidence for %s: %w", liveSessionID, err)
	}
	return observed, nil
}

// Classify reports whether evidence observed a naive local timestamp and/or an
// explicit timezone offset for the given message (preferring message-scoped
// digest evidence when content and salt are available, then role-scoped
// timestamp evidence).
func (e GptmeTimestampEvidence) Classify(role, utcTS, content, salt string) (hasNaive, hasExplicit bool) {
	if !e.Known || role == "" || utcTS == "" {
		return false, false
	}
	canon := canonicalTimestampKey(utcTS)
	if mk := gptmeEvidenceMsgKey(role, canon, content, salt); mk != "" {
		mn, me := e.NaiveMsg[mk], e.ExplicitMsg[mk]
		if mn || me {
			return mn, me
		}
	}
	rk := gptmeEvidenceRoleKey(role, canon)
	return e.NaiveRole[rk], e.ExplicitRole[rk]
}

// AllowsConvertedTo reports whether a v262+ UTC timestamp may match a pre-v262
// timestamp via naive local-to-UTC conversion. When evidence is known, only
// messages verified to originate from naive local wall-clock strings are
// permitted to convert.
func (e GptmeTimestampEvidence) AllowsConvertedTo(role, v262TS, content, salt string) bool {
	if !e.Known || v262TS == "" {
		return true
	}
	hasNaive, _ := e.Classify(role, v262TS, content, salt)
	return hasNaive
}

// MatchesConvertedPair reports whether priorTS (pre-v262 wall-clock rendered as
// UTC) converts to v262TS according to the parse-time timezone evidence. When
// parse-time conversion pairs are persisted, it does not depend on the current
// process time.Local.
func (e GptmeTimestampEvidence) MatchesConvertedPair(role, priorTS, v262TS, content, salt string) bool {
	if priorTS == "" || v262TS == "" || canonicalTimestampKey(priorTS) == canonicalTimestampKey(v262TS) {
		return false
	}
	if !e.Known {
		return gptmePre262MatchesLiveTimestamp(priorTS, v262TS)
	}
	if !e.AllowsConvertedTo(role, v262TS, content, salt) {
		return false
	}
	canonPrior := canonicalTimestampKey(priorTS)
	canonV262 := canonicalTimestampKey(v262TS)
	if len(e.NaivePairs) > 0 || len(e.NaiveMsgPairs) > 0 {
		if mpk := gptmeEvidenceMsgPairKey(role, canonPrior, canonV262, content, salt); mpk != "" {
			if e.NaiveMsgPairs[mpk] {
				return true
			}
			// If message-scoped evidence exists for this message at v262TS,
			// require a message-scoped pair match rather than falling back to
			// another message's role-level pair.
			if mk := gptmeEvidenceMsgKey(role, canonV262, content, salt); mk != "" && (e.NaiveMsg[mk] || e.ExplicitMsg[mk]) {
				return false
			}
		}
		return e.NaivePairs[gptmeEvidencePairKey(role, canonPrior, canonV262)]
	}
	return gptmePre262MatchesLiveTimestamp(priorTS, v262TS)
}

// AllowsRawMatch reports whether a pre-v262 timestamp may match a v262+
// timestamp by raw UTC equality. When the parse-time offset was non-zero and
// evidence proves the v262+ message originated only from a naive local
// timestamp, v261 would have stored a different UTC value, so raw equality is a
// timezone-offset collision (e.g., UTC+4 naive 10:00 vs 14:00).
func (e GptmeTimestampEvidence) AllowsRawMatch(role, v262TS, content, salt string) bool {
	if !e.Known || v262TS == "" {
		return true
	}
	hasNaive, hasExplicit := e.Classify(role, v262TS, content, salt)
	if !hasNaive || hasExplicit {
		return true
	}
	canon := canonicalTimestampKey(v262TS)
	if len(e.NaivePairs) > 0 || len(e.NaiveMsgPairs) > 0 {
		if mpk := gptmeEvidenceMsgPairKey(role, canon, canon, content, salt); mpk != "" {
			if e.NaiveMsgPairs[mpk] {
				return true
			}
			if mk := gptmeEvidenceMsgKey(role, canon, content, salt); mk != "" && e.NaiveMsg[mk] {
				return false
			}
		}
		return e.NaivePairs[gptmeEvidencePairKey(role, canon, canon)]
	}
	return !gptmeHasNonZeroLocalOffset(v262TS)
}

// NaiveWallClockKeys returns the recorded naive wall-clock UTC keys (as v261
// would have stored them) for a message observed at v262TS under this
// parse-time evidence. It checks message-scoped evidence first when available
// before falling back to role-scoped pairs.
func (e GptmeTimestampEvidence) NaiveWallClockKeys(role, v262TS, content, salt string) []string {
	if !e.Known || role == "" || v262TS == "" {
		return nil
	}
	canon := canonicalTimestampKey(v262TS)
	if mk := gptmeEvidenceMsgKey(role, canon, content, salt); mk != "" && (e.NaiveMsg[mk] || e.ExplicitMsg[mk]) {
		if !e.NaiveMsg[mk] {
			return nil
		}
		prefix := role + "\x00"
		midSuffix := "\x00" + canon + "\x00"
		var out []string
		for k := range e.NaiveMsgPairs {
			if !strings.HasPrefix(k, prefix) {
				continue
			}
			rest := k[len(prefix):]
			pre, _, ok := strings.Cut(rest, midSuffix)
			if !ok || pre == "" || strings.Contains(pre, "\x00") {
				continue
			}
			if gptmeEvidenceMsgPairKey(role, pre, canon, content, salt) == k && !slices.Contains(out, pre) {
				out = append(out, pre)
			}
		}
		return out
	}
	if !e.NaiveRole[gptmeEvidenceRoleKey(role, canon)] {
		return nil
	}
	prefix := role + "\x00"
	suffix := "\x00" + canon
	var out []string
	for k := range e.NaivePairs {
		if strings.HasPrefix(k, prefix) && strings.HasSuffix(k, suffix) {
			mid := k[len(prefix) : len(k)-len(suffix)]
			if mid != "" && !strings.Contains(mid, "\x00") && !slices.Contains(out, mid) {
				out = append(out, mid)
			}
		}
	}
	return out
}

// PrefersConverted reports whether evidence proves v262TS came from a naive
// local timestamp and no explicit-offset message of the same role was observed
// at priorTS.
func (e GptmeTimestampEvidence) PrefersConverted(role, priorTS, v262TS, v262Content, salt string) bool {
	if !e.Known || role == "" || priorTS == "" || v262TS == "" {
		return false
	}
	convNaive, _ := e.Classify(role, v262TS, v262Content, salt)
	if !convNaive {
		return false
	}
	_, rawExplicit := e.Classify(role, priorTS, v262Content, salt)
	return !rawExplicit
}

func gptmeHasNonZeroLocalOffset(utcTS string) bool {
	tp, err := time.Parse(time.RFC3339Nano, utcTS)
	if err != nil {
		return false
	}
	_, offset := tp.In(time.Local).Zone() //nolint:forbidigo // gptme v262 interprets naive timestamps in time.Local.
	return offset != 0
}

func canonicalTimestampKey(ts string) string {
	if ts == "" {
		return ""
	}
	tp, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return ts
	}
	return tp.UTC().Format(time.RFC3339Nano)
}

func gptmeLocalToUTC(ts string) string {
	if ts == "" {
		return ""
	}
	tp, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return ""
	}
	converted := time.Date(
		tp.Year(), tp.Month(), tp.Day(),
		tp.Hour(), tp.Minute(), tp.Second(), tp.Nanosecond(),
		time.Local, //nolint:forbidigo // gptme v262 interprets naive timestamps in time.Local.
	).UTC()
	if converted.Equal(tp.UTC()) {
		return ""
	}
	return converted.Format(time.RFC3339Nano)
}

func allOrdinaryMessagesEmpty(msgs []Message) bool {
	found := false
	for _, m := range msgs {
		if !ordinaryMessage(m) || (m.Role != "user" && m.Role != "assistant") {
			continue
		}
		found = true
		if m.Content != "" {
			return false
		}
	}
	return found
}

// MatchDatedPolicySwitchPin matches a dated, UUID-less pin across a verified
// text-retention policy transition (full <-> usage-only) even when turns were
// appended or removed elsewhere in the session. It requires matching
// (role, timestamp, ordinary) group size and occurrence rank, refuses to match
// edited full-text replies when no policy switch occurred, and refuses to pin a
// blank row when restoring full-text storage.
func MatchDatedPolicySwitchPin(
	oldMsgs, newMsgs []Message,
	pinnedOrd int, pinnedRole, pinnedContent, pinnedTS string, pinnedOrdinary, targetUsageOnly bool,
) (Message, bool) {
	if pinnedTS == "" {
		return Message{}, false
	}
	fullToUsage := targetUsageOnly && pinnedContent != ""
	usageToFull := !targetUsageOnly && pinnedContent == "" && allOrdinaryMessagesEmpty(oldMsgs)
	if !fullToUsage && !usageToFull {
		return Message{}, false
	}
	wantTS := canonicalTimestampKey(pinnedTS)
	var oldCount, oldRank int
	for _, m := range oldMsgs {
		if m.Role == pinnedRole && ordinaryMessage(m) == pinnedOrdinary && canonicalTimestampKey(m.Timestamp) == wantTS {
			oldCount++
			if m.Ordinal <= pinnedOrd {
				oldRank++
			}
		}
	}
	if oldCount == 0 || oldRank == 0 {
		return Message{}, false
	}
	var newMatches []Message
	for _, m := range newMsgs {
		if m.Role == pinnedRole && ordinaryMessage(m) == pinnedOrdinary && canonicalTimestampKey(m.Timestamp) == wantTS {
			newMatches = append(newMatches, m)
		}
	}
	if len(newMatches) != oldCount || oldRank > len(newMatches) {
		return Message{}, false
	}
	target := newMatches[oldRank-1]
	if IsUsageTurnIdentity(target.SourceUUID) {
		return Message{}, false
	}
	if !targetUsageOnly && target.Content == "" {
		return Message{}, false
	}
	return target, true
}

// MatchGptmeTimezoneUpgradePin resolves a dated pin across a gptme v261->v262
// timezone upgrade when the source file changed (appended or rewound). It
// assigns distinct converted (time.Local -> UTC) timestamp matches across the
// entire matching message group before attempting raw timestamp fallback,
// preventing an undone later reply in a multi-reply chain (e.g., 10:00, 14:00,
// 18:00 in UTC-4) from migrating onto an earlier shifted reply.
func MatchGptmeTimezoneUpgradePin(
	oldMsgs, newMsgs []Message,
	pinnedOrd int, pinnedRole, pinnedContent, pinnedTS string, pinnedOrdinary bool,
) (Message, bool) {
	return matchGptmeTimezoneUpgradePin(
		oldMsgs, newMsgs, pinnedOrd, pinnedRole, pinnedContent, pinnedTS, pinnedOrdinary,
		false, false, GptmeTimestampEvidence{}, "",
	)
}

// MatchGptmeTimezoneUpgradePinForPolicy extends MatchGptmeTimezoneUpgradePin
// for simultaneous gptme v261->v262 timezone upgrades and text-retention policy
// switches (full <-> usage-only).
func MatchGptmeTimezoneUpgradePinForPolicy(
	oldMsgs, newMsgs []Message,
	pinnedOrd int, pinnedRole, pinnedContent, pinnedTS string, pinnedOrdinary, targetUsageOnly bool,
) (Message, bool) {
	return MatchGptmeTimezoneUpgradePinForPolicyWithEvidence(
		oldMsgs, newMsgs, pinnedOrd, pinnedRole, pinnedContent, pinnedTS, pinnedOrdinary,
		targetUsageOnly, GptmeTimestampEvidence{}, "",
	)
}

// MatchGptmeTimezoneUpgradePinForPolicyWithEvidence extends
// MatchGptmeTimezoneUpgradePinForPolicy with source timestamp evidence so
// explicitly dated replies are never conflated with timezone-converted naive
// replies in either UTC- or UTC+ local timezones.
func MatchGptmeTimezoneUpgradePinForPolicyWithEvidence(
	oldMsgs, newMsgs []Message,
	pinnedOrd int, pinnedRole, pinnedContent, pinnedTS string, pinnedOrdinary, targetUsageOnly bool,
	evidence GptmeTimestampEvidence, archiveSalt string,
) (Message, bool) {
	if target, ok := matchGptmeTimezoneUpgradePin(
		oldMsgs, newMsgs, pinnedOrd, pinnedRole, pinnedContent, pinnedTS, pinnedOrdinary,
		false, false, evidence, archiveSalt,
	); ok {
		return target, true
	}
	fullToUsage := targetUsageOnly && pinnedContent != ""
	usageToFull := !targetUsageOnly && pinnedContent == "" && allOrdinaryMessagesEmpty(oldMsgs)
	if !fullToUsage && !usageToFull {
		return Message{}, false
	}
	return matchGptmeTimezoneUpgradePin(
		oldMsgs, newMsgs, pinnedOrd, pinnedRole, pinnedContent, pinnedTS, pinnedOrdinary,
		true, !targetUsageOnly, evidence, archiveSalt,
	)
}

func matchGptmeTimezoneUpgradePin(
	oldMsgs, newMsgs []Message,
	pinnedOrd int, pinnedRole, pinnedContent, pinnedTS string, pinnedOrdinary bool,
	ignoreContent, requireNonEmptyTarget bool,
	evidence GptmeTimestampEvidence, archiveSalt string,
) (Message, bool) {
	if pinnedTS == "" {
		return Message{}, false
	}
	wantTS := canonicalTimestampKey(pinnedTS)
	oldBuckets := make(map[string][]int)
	var oldKeys []string
	for _, m := range oldMsgs {
		if m.Timestamp == "" || m.Role != pinnedRole || ordinaryMessage(m) != pinnedOrdinary {
			continue
		}
		if !ignoreContent && m.Content != pinnedContent {
			continue
		}
		k := canonicalTimestampKey(m.Timestamp)
		if _, exists := oldBuckets[k]; !exists {
			oldKeys = append(oldKeys, k)
		}
		oldBuckets[k] = append(oldBuckets[k], m.Ordinal)
	}
	pinnedBucket := oldBuckets[wantTS]
	if len(pinnedBucket) == 0 {
		return Message{}, false
	}
	oldRank := 0
	for _, ord := range pinnedBucket {
		if ord <= pinnedOrd {
			oldRank++
		}
	}
	if oldRank == 0 {
		return Message{}, false
	}

	newAvail := make(map[string][]Message)
	for _, m := range newMsgs {
		if m.Timestamp == "" || m.Role != pinnedRole || ordinaryMessage(m) != pinnedOrdinary {
			continue
		}
		if !ignoreContent && m.Content != pinnedContent {
			continue
		}
		k := canonicalTimestampKey(m.Timestamp)
		newAvail[k] = append(newAvail[k], m)
	}

	slices.Sort(oldKeys)
	convKey := make(map[string]string, len(oldKeys))
	for _, k := range oldKeys {
		convKey[k] = gptmeLocalToUTC(k)
	}

	filterAvail := func(slot string, allow func(Message) bool) []Message {
		avail := newAvail[slot]
		if len(avail) == 0 {
			return nil
		}
		var matched []Message
		for _, m := range avail {
			if allow(m) {
				matched = append(matched, m)
			}
		}
		return matched
	}
	consumeFromSlot := func(slot string, consumed []Message) {
		if len(consumed) == 0 {
			return
		}
		avail := newAvail[slot]
		if len(avail) == len(consumed) {
			delete(newAvail, slot)
			return
		}
		drop := make(map[int]bool, len(consumed))
		for _, m := range consumed {
			drop[m.Ordinal] = true
		}
		var rem []Message
		for _, m := range avail {
			if !drop[m.Ordinal] {
				rem = append(rem, m)
			}
		}
		if len(rem) == 0 {
			delete(newAvail, slot)
		} else {
			newAvail[slot] = rem
		}
	}
	rawAvail := func(k string) []Message {
		return filterAvail(k, func(m Message) bool {
			return evidence.AllowsRawMatch(m.Role, k, m.Content, archiveSalt)
		})
	}
	convAvail := func(k string) []Message {
		ck := convKey[k]
		if ck == "" {
			return nil
		}
		return filterAvail(ck, func(m Message) bool {
			return evidence.MatchesConvertedPair(m.Role, k, ck, m.Content, archiveSalt)
		})
	}

	buildPrevPromptMap := func(msgs []Message) map[int]string {
		out := make(map[int]string, len(msgs))
		lastPrompt := ""
		for _, m := range msgs {
			if m.Role == "user" && ordinaryMessage(m) {
				lastPrompt = strings.TrimSpace(SanitizeUTF8(m.Content))
			} else {
				out[m.Ordinal] = lastPrompt
			}
		}
		return out
	}
	var oldPrevPrompt, newPrevPrompt map[int]string
	if !ignoreContent {
		oldPrevPrompt = buildPrevPromptMap(oldMsgs)
		newPrevPrompt = buildPrevPromptMap(newMsgs)
	}
	bucketPromptsMatch := func(oldOrds []int, cand []Message) bool {
		if len(oldOrds) == 0 || len(oldOrds) != len(cand) {
			return false
		}
		for i, ord := range oldOrds {
			if oldPrevPrompt[ord] != newPrevPrompt[cand[i].Ordinal] {
				return false
			}
		}
		return true
	}
	bucketOrdinalsMatch := func(oldOrds []int, cand []Message) bool {
		if len(oldOrds) == 0 || len(oldOrds) != len(cand) {
			return false
		}
		for i, ord := range oldOrds {
			if ord != cand[i].Ordinal {
				return false
			}
		}
		return true
	}

	resolved := make(map[string][]Message, len(oldKeys))
	done := make(map[string]bool, len(oldKeys))

	// Phase 1: iterative forced converted matches (no valid raw slot available,
	// valid converted slot available). This resolves chained shifts like
	// 10:00 -> 14:00 -> 18:00 from earliest to latest and consumes each
	// shifted target so later undone replies cannot steal them via raw fallback.
	for {
		progressed := false
		for _, k := range oldKeys {
			if done[k] {
				continue
			}
			ck := convKey[k]
			if ck == "" || len(rawAvail(k)) > 0 {
				continue
			}
			avail := convAvail(k)
			if len(avail) == 0 {
				continue
			}
			oldN := len(oldBuckets[k])
			if len(avail) == oldN {
				resolved[k] = avail
				consumeFromSlot(ck, avail)
				done[k] = true
				progressed = true
			} else if len(avail) < oldN {
				consumeFromSlot(ck, avail)
				done[k] = true
				progressed = true
			}
		}
		if !progressed {
			break
		}
	}

	hasUnresolvedConverterTo := func(targetTS string) bool {
		for _, ok := range oldKeys {
			if !done[ok] && convKey[ok] == targetTS && len(convAvail(ok)) > 0 {
				return true
			}
		}
		return false
	}

	// Phase 2: iterative forced raw matches (no valid converted slot available
	// and no other unresolved old bucket converts into this raw timestamp).
	for {
		progressed := false
		for _, k := range oldKeys {
			if done[k] {
				continue
			}
			if len(convAvail(k)) > 0 {
				continue
			}
			avail := rawAvail(k)
			if len(avail) == 0 || hasUnresolvedConverterTo(k) {
				continue
			}
			oldN := len(oldBuckets[k])
			if len(avail) == oldN {
				resolved[k] = avail
			}
			consumeFromSlot(k, avail)
			done[k] = true
			progressed = true
		}
		if !progressed {
			break
		}
	}

	// Phase 2.5: when both a verified naive-converted candidate and a raw
	// candidate exist, disambiguate using preceding prompt context (in full
	// mode) or preserved ordinal (in usage-only mode), and prefer verified
	// conversions when no explicit-offset message of this role exists at the
	// raw UTC instant.
	if evidence.Known {
		for {
			progressed := false
			for _, k := range oldKeys {
				if done[k] {
					continue
				}
				ck := convKey[k]
				if ck == "" {
					continue
				}
				oldOrds := oldBuckets[k]
				oldN := len(oldOrds)
				cAvail := convAvail(k)
				if len(cAvail) == 0 {
					continue
				}
				rAvail := rawAvail(k)
				if len(rAvail) > 0 && len(cAvail) == oldN {
					var convMatchesCtx, rawMatchesCtx bool
					if !ignoreContent && pinnedRole != "user" {
						convMatchesCtx = bucketPromptsMatch(oldOrds, cAvail)
						rawMatchesCtx = bucketPromptsMatch(oldOrds, rAvail)
					}
					if convMatchesCtx == rawMatchesCtx {
						convMatchesCtx = bucketOrdinalsMatch(oldOrds, cAvail)
						rawMatchesCtx = bucketOrdinalsMatch(oldOrds, rAvail)
					}
					if convMatchesCtx && !rawMatchesCtx {
						resolved[k] = cAvail
						consumeFromSlot(ck, cAvail)
						done[k] = true
						progressed = true
						continue
					}
					if rawMatchesCtx && !convMatchesCtx {
						resolved[k] = rAvail
						consumeFromSlot(k, rAvail)
						done[k] = true
						progressed = true
						continue
					}
				}
				avail := filterAvail(ck, func(m Message) bool {
					return evidence.PrefersConverted(m.Role, k, ck, m.Content, archiveSalt)
				})
				if len(avail) == 0 {
					continue
				}
				if len(avail) == oldN {
					resolved[k] = avail
					consumeFromSlot(ck, avail)
					done[k] = true
					progressed = true
				} else if len(avail) < oldN {
					consumeFromSlot(ck, avail)
					done[k] = true
					progressed = true
				}
			}
			if !progressed {
				break
			}
		}
	}

	// Phase 3: remaining raw matches (preferring exact timestamp equality over
	// speculative timezone conversion when both raw and converted slots exist,
	// so explicitly dated messages do not jump onto later replies).
	for _, k := range oldKeys {
		if done[k] {
			continue
		}
		avail := rawAvail(k)
		if len(avail) == 0 {
			continue
		}
		if len(avail) == len(oldBuckets[k]) {
			resolved[k] = avail
			consumeFromSlot(k, avail)
		}
		done[k] = true
	}

	// Phase 4: remaining converted matches against unclaimed new slots.
	for {
		progressed := false
		for _, k := range oldKeys {
			if done[k] {
				continue
			}
			ck := convKey[k]
			avail := convAvail(k)
			if ck == "" || len(avail) == 0 {
				continue
			}
			oldN := len(oldBuckets[k])
			if len(avail) == oldN {
				resolved[k] = avail
				consumeFromSlot(ck, avail)
			} else if len(avail) < oldN {
				consumeFromSlot(ck, avail)
			} else {
				// Multiple buckets collided into ck or extra rows were inserted:
				// consume oldN slots conservatively without assigning this bucket.
				consumeFromSlot(ck, avail[:oldN])
			}
			done[k] = true
			progressed = true
		}
		if !progressed {
			break
		}
	}

	matches := resolved[wantTS]
	if len(matches) != len(pinnedBucket) || oldRank > len(matches) {
		return Message{}, false
	}
	target := matches[oldRank-1]
	if requireNonEmptyTarget && target.Content == "" {
		return Message{}, false
	}
	return target, true
}

type derivedPinKey struct {
	uuid     string
	role     string
	ordinary bool
}

type derivedOldEntry struct {
	uuid  string
	count int
	rank  int
}

type undatedRowMsg struct {
	id         int64
	ordinal    int
	role       string
	content    string
	sourceUUID string
	isSystem   bool
	subtype    string
	ordinary   bool
	prevDigest string
	bypass     bool
}

type undatedPromptStrictKey struct {
	text       string
	prevDigest string
}

type undatedLegacyStrictKey struct {
	ordinary   bool
	role       string
	content    string
	prevDigest string
}

type undatedLegacyBypassKey struct {
	ordinary bool
	role     string
	content  string
}

type undatedPinIndex struct {
	agent              string
	promptStrict       map[undatedPromptStrictKey][]undatedRowMsg
	promptBypass       map[string][]undatedRowMsg
	qwenAttachedStrict map[undatedPromptStrictKey][]undatedRowMsg
	qwenAttachedBypass map[string][]undatedRowMsg
	legacyStrict       map[undatedLegacyStrictKey][]undatedRowMsg
	legacyBypass       map[undatedLegacyBypassKey][]undatedRowMsg
}

func buildUndatedPinIndexTx(tx transactionQueries, sessionID string) (*undatedPinIndex, error) {
	var agent string
	if err := tx.QueryRow(`SELECT agent FROM sessions WHERE id = ?`, sessionID).Scan(&agent); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("reading session agent for undated pins: %w", err)
	}
	rows, err := tx.Query(`
		SELECT id, ordinal, role, content, COALESCE(source_uuid, ''), is_system, COALESCE(source_subtype, '')
		FROM messages
		WHERE session_id = ?
		ORDER BY ordinal ASC`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("reading messages for undated pins: %w", err)
	}
	defer rows.Close()

	var msgs []undatedRowMsg
	prefix := NewOrdinaryPrefixHasher()
	seenIDEEnvelope := false
	for rows.Next() {
		var (
			m        undatedRowMsg
			isSystem int
		)
		if err := rows.Scan(&m.id, &m.ordinal, &m.role, &m.content, &m.sourceUUID, &isSystem, &m.subtype); err != nil {
			return nil, fmt.Errorf("scanning message for undated pins: %w", err)
		}
		m.isSystem = isSystem != 0
		m.ordinary = !m.isSystem || m.subtype == parser.SourceSubtypeWithdrawn
		m.prevDigest = prefix.DigestHex()
		m.bypass = (m.sourceUUID != "" && !IsUsageTurnIdentity(m.sourceUUID)) || seenIDEEnvelope
		if m.ordinary && (m.role == "user" || m.role == "assistant") {
			prefix.Append(m.role, m.content)
		}
		if m.isSystem && (m.subtype == "ide_opened_file" || m.subtype == "ide_selection") {
			seenIDEEnvelope = true
		}
		msgs = append(msgs, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating messages for undated pins: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("closing messages for undated pins: %w", err)
	}

	idx := &undatedPinIndex{
		agent:        agent,
		promptStrict: make(map[undatedPromptStrictKey][]undatedRowMsg),
		promptBypass: make(map[string][]undatedRowMsg),
		legacyStrict: make(map[undatedLegacyStrictKey][]undatedRowMsg, len(msgs)),
		legacyBypass: make(map[undatedLegacyBypassKey][]undatedRowMsg),
	}
	var byOrd map[int]undatedRowMsg
	if agent == "qwen" {
		idx.qwenAttachedStrict = make(map[undatedPromptStrictKey][]undatedRowMsg)
		idx.qwenAttachedBypass = make(map[string][]undatedRowMsg)
		byOrd = make(map[int]undatedRowMsg, len(msgs))
		for _, m := range msgs {
			byOrd[m.ordinal] = m
		}
	}
	for _, m := range msgs {
		lk := undatedLegacyStrictKey{m.ordinary, m.role, m.content, m.prevDigest}
		idx.legacyStrict[lk] = append(idx.legacyStrict[lk], m)
		if m.bypass {
			lbk := undatedLegacyBypassKey{m.ordinary, m.role, m.content}
			idx.legacyBypass[lbk] = append(idx.legacyBypass[lbk], m)
		}
		if m.role == "user" && m.ordinary {
			pt := promptPinText(m.content)
			pk := undatedPromptStrictKey{pt, m.prevDigest}
			idx.promptStrict[pk] = append(idx.promptStrict[pk], m)
			if m.bypass {
				idx.promptBypass[pt] = append(idx.promptBypass[pt], m)
			}
			if agent == "qwen" {
				if next, ok := byOrd[m.ordinal+1]; ok && next.role == "tool" && next.subtype == "tool_result" && next.content != "" {
					joined := m.content + "\n" + next.content
					qk := undatedPromptStrictKey{joined, m.prevDigest}
					idx.qwenAttachedStrict[qk] = append(idx.qwenAttachedStrict[qk], m)
					if m.bypass {
						idx.qwenAttachedBypass[joined] = append(idx.qwenAttachedBypass[joined], m)
					}
				}
			}
		}
	}
	return idx, nil
}

func (idx *undatedPinIndex) match(sp savedPin) (undatedRowMsg, bool) {
	tryMatch := func(allowBypass bool) (undatedRowMsg, bool) {
		if _, images := parser.SplitUserImageLines(sp.content); sp.promptIdentityCount > 0 && images == "" {
			wantText := promptPinText(sp.content)
			var matching []undatedRowMsg
			if allowBypass {
				matching = idx.promptBypass[wantText]
			} else {
				matching = idx.promptStrict[undatedPromptStrictKey{wantText, sp.prevContext}]
			}
			if len(matching) > 0 {
				if len(matching) == sp.promptIdentityCount && sp.promptIdentityRank >= 1 && sp.promptIdentityRank <= len(matching) {
					return matching[sp.promptIdentityRank-1], true
				}
				return undatedRowMsg{}, false
			}
			if idx.agent == "qwen" {
				var attached []undatedRowMsg
				if allowBypass {
					attached = idx.qwenAttachedBypass[sp.content]
				} else {
					attached = idx.qwenAttachedStrict[undatedPromptStrictKey{sp.content, sp.prevContext}]
				}
				if len(attached) == sp.legacyIdentityCount && sp.LegacyIdentityRank >= 1 && sp.LegacyIdentityRank <= len(attached) {
					return attached[sp.LegacyIdentityRank-1], true
				}
			}
			return undatedRowMsg{}, false
		}
		var matching []undatedRowMsg
		if allowBypass {
			matching = idx.legacyBypass[undatedLegacyBypassKey{sp.ordinary, sp.Role, sp.content}]
		} else {
			matching = idx.legacyStrict[undatedLegacyStrictKey{sp.ordinary, sp.Role, sp.content, sp.prevContext}]
		}
		if len(matching) == sp.legacyIdentityCount && sp.LegacyIdentityRank >= 1 && sp.LegacyIdentityRank <= len(matching) {
			return matching[sp.LegacyIdentityRank-1], true
		}
		return undatedRowMsg{}, false
	}
	if target, ok := tryMatch(false); ok {
		return target, true
	}
	return tryMatch(true)
}

func RestorePinsTx(
	tx transactionQueries, sessionID string, pins []savedPin,
) error {
	return restorePinsTx(tx, sessionID, pins, pinRestoreContext{})
}

func restorePinsTx(
	tx transactionQueries, sessionID string, pins []savedPin, rctx pinRestoreContext,
) error {
	// Re-attach saved pins only when the old and new message identities
	// are both unambiguous. A unique source_uuid may move to another
	// ordinal. Duplicate UUIDs and legacy UUID-less rows must retain
	// their role, content, and occurrence rank inside an equally sized
	// identity group. A legacy UUID-less row may gain a provider UUID
	// while retaining that fallback identity. Otherwise the pin is
	// dropped rather than duplicated or attached to an unrelated
	// message. When the source file hash is byte-for-byte unchanged and
	// the message count is preserved (e.g., a parser timezone upgrade or
	// storage policy switch), fall back to the same (ordinal, role) row
	// after validating any usage-turn identity.
	var (
		newDerivedOrds     map[derivedPinKey][]int
		newDerivedReady    bool
		oldDerivedByOrd    map[int]derivedOldEntry
		oldDerivedReady    bool
		newMsgOrdsByKey    map[derivedPinKey][]int
		newMsgOrdsReady    bool
		newByOrd           map[int]Message
		newByOrdReady      bool
		newHasUsageTurn    bool
		newHasUsageTurnSet bool
		undatedIdx         *undatedPinIndex
	)
	getNewDerivedOrds := func() map[derivedPinKey][]int {
		if !newDerivedReady {
			newDerivedReady = true
			if rctx.archiveSalt != "" && len(rctx.newMsgs) > 0 {
				derived := PrepareUsageTurnIdentities(rctx.newMsgs, sessionID, rctx.archiveSalt)
				newDerivedOrds = make(map[derivedPinKey][]int)
				for _, m := range derived {
					if m.SourceUUID == "" || m.Content == "" {
						continue
					}
					k := derivedPinKey{m.SourceUUID, m.Role, ordinaryMessage(m)}
					newDerivedOrds[k] = append(newDerivedOrds[k], m.Ordinal)
				}
			}
		}
		return newDerivedOrds
	}
	getOldDerivedByOrd := func() map[int]derivedOldEntry {
		if !oldDerivedReady {
			oldDerivedReady = true
			if rctx.archiveSalt != "" && len(rctx.storedMsgs) > 0 {
				derived := PrepareUsageTurnIdentities(rctx.storedMsgs, sessionID, rctx.archiveSalt)
				counts := make(map[derivedPinKey]int)
				for _, m := range derived {
					if !IsUsageTurnIdentity(m.SourceUUID) {
						continue
					}
					k := derivedPinKey{m.SourceUUID, m.Role, ordinaryMessage(m)}
					counts[k]++
				}
				seen := make(map[derivedPinKey]int, len(counts))
				oldDerivedByOrd = make(map[int]derivedOldEntry, len(derived))
				for _, m := range derived {
					if !IsUsageTurnIdentity(m.SourceUUID) {
						continue
					}
					k := derivedPinKey{m.SourceUUID, m.Role, ordinaryMessage(m)}
					seen[k]++
					oldDerivedByOrd[m.Ordinal] = derivedOldEntry{
						uuid:  m.SourceUUID,
						count: counts[k],
						rank:  seen[k],
					}
				}
			}
		}
		return oldDerivedByOrd
	}
	getNewMsgOrdsByKey := func() map[derivedPinKey][]int {
		if !newMsgOrdsReady {
			newMsgOrdsReady = true
			newMsgOrdsByKey = make(map[derivedPinKey][]int)
			for _, m := range rctx.newMsgs {
				if !IsUsageTurnIdentity(m.SourceUUID) {
					continue
				}
				k := derivedPinKey{m.SourceUUID, m.Role, ordinaryMessage(m)}
				newMsgOrdsByKey[k] = append(newMsgOrdsByKey[k], m.Ordinal)
			}
		}
		return newMsgOrdsByKey
	}
	getNewByOrd := func() map[int]Message {
		if !newByOrdReady {
			newByOrdReady = true
			newByOrd = make(map[int]Message, len(rctx.newMsgs))
			for _, m := range rctx.newMsgs {
				newByOrd[m.Ordinal] = m
			}
		}
		return newByOrd
	}
	hasNewUsageTurn := func() bool {
		if !newHasUsageTurnSet {
			newHasUsageTurnSet = true
			for _, m := range rctx.newMsgs {
				if IsUsageTurnIdentity(m.SourceUUID) {
					newHasUsageTurn = true
					break
				}
			}
		}
		return newHasUsageTurn
	}
	getUndatedIdx := func() (*undatedPinIndex, error) {
		if undatedIdx == nil {
			var err error
			undatedIdx, err = buildUndatedPinIndexTx(tx, sessionID)
			if err != nil {
				return nil, err
			}
		}
		return undatedIdx, nil
	}
	insertPinAtOrdinal := func(sp savedPin, targetOrd int, label string) (int64, error) {
		res, err := tx.Exec(`
			INSERT OR IGNORE INTO pinned_messages
				(session_id, message_id, ordinal, note, created_at)
			SELECT ?, m.id, m.ordinal, ?, ?
			FROM messages m
			WHERE m.session_id = ? AND m.ordinal = ? AND m.role = ?
				AND (m.is_system = 0 OR m.source_subtype = 'withdrawn') = ?`,
			sessionID, sp.note, sp.createdAt,
			sessionID, targetOrd, sp.Role, sp.ordinary,
		)
		if err != nil {
			return 0, fmt.Errorf("restoring %s pin ord=%d: %w", label, sp.ordinal, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return 0, fmt.Errorf("checking %s pin ord=%d: %w", label, sp.ordinal, err)
		}
		return n, nil
	}

	for _, sp := range pins {
		if sp.messageFound == 0 {
			continue
		}
		var (
			restored int64
			err      error
		)
		if rctx.gptmeTimezoneUpgrade && sp.SourceUUID == "" && sp.timestamp != "" {
			if rctx.unchangedSource && rctx.sameMessageCount {
				// An unchanged gptme v261->262 upgrade shifts every naive local
				// timestamp by the same offset. Match by (ordinal, role, content)
				// first so a shifted earlier reply never collides with the old
				// timestamp of a later identical reply.
				allow := true
				if target, ok := getNewByOrd()[sp.ordinal]; ok && !rctx.usageOnly && target.Content == "" {
					allow = false
				}
				if allow {
					restored, err = restoreUnchangedSourcePinTx(tx, sessionID, sp, true)
					if err != nil {
						return err
					}
					if restored > 0 {
						continue
					}
				}
			}
			if target, ok := MatchGptmeTimezoneUpgradePinForPolicyWithEvidence(
				rctx.storedMsgs, rctx.newMsgs,
				sp.ordinal, sp.Role, sp.content, sp.timestamp, sp.ordinary, rctx.usageOnly,
				rctx.gptmeEvidence, rctx.archiveSalt,
			); ok {
				if _, err := insertPinAtOrdinal(sp, target.Ordinal, "gptme timezone"); err != nil {
					return err
				}
			}
			// Never fall through to raw timestamp matching for dated gptme
			// v261->v262 upgrades: an undone later reply must go to Trash
			// rather than colliding with an earlier shifted reply.
			continue
		}
		if sp.SourceUUID != "" {
			if IsUsageTurnIdentity(sp.SourceUUID) && !rctx.usageOnly {
				// Switching usage-only -> full: match the derived identity (or
				// any compaction alias) on full-text rows directly and never
				// attach to a blank historical stub row or blind ordinal fallback.
				for _, candUUID := range rctx.usageTurnAliases.Equivalents(sp.SourceUUID) {
					candPin := sp
					candPin.SourceUUID = candUUID
					n, err := restorePinByDerivedUsageTurnIndexedTx(tx, sessionID, candPin, getNewDerivedOrds())
					if err != nil {
						return err
					}
					if n > 0 {
						break
					}
				}
				continue
			}
			restored, err = restorePinBySourceUUIDTx(tx, sessionID, sp)
			if err != nil {
				return err
			}
			if restored == 0 && IsUsageTurnIdentity(sp.SourceUUID) {
				for _, candUUID := range rctx.usageTurnAliases.Equivalents(sp.SourceUUID) {
					if candUUID == sp.SourceUUID {
						continue
					}
					candPin := sp
					candPin.SourceUUID = candUUID
					restored, err = restorePinBySourceUUIDTx(tx, sessionID, candPin)
					if err != nil {
						return err
					}
					if restored > 0 {
						break
					}
				}
			}
			if restored == 0 && IsUsageTurnIdentity(sp.SourceUUID) {
				for _, candUUID := range rctx.usageTurnAliases.Equivalents(sp.SourceUUID) {
					candPin := sp
					candPin.SourceUUID = candUUID
					restored, err = restorePinByDerivedUsageTurnIndexedTx(tx, sessionID, candPin, getNewDerivedOrds())
					if err != nil {
						return err
					}
					if restored > 0 {
						break
					}
				}
			}
		} else {
			if sp.timestamp == "" && sp.content != "" {
				idx, err := getUndatedIdx()
				if err != nil {
					return err
				}
				restored, err = restoreUndatedLegacyPinWithIndexTx(tx, sessionID, sp, idx)
				if err != nil {
					return err
				}
			} else {
				restored, err = restoreLegacyPinByRankTx(tx, sessionID, sp)
				if err != nil {
					return err
				}
			}
			if restored == 0 && hasNewUsageTurn() {
				restored, err = restorePinToDerivedUsageTurnIndexedTx(tx, sessionID, sp, getOldDerivedByOrd(), getNewMsgOrdsByKey(), rctx.usageTurnAliases)
				if err != nil {
					return err
				}
			}
			if restored == 0 && sp.timestamp != "" {
				if target, ok := MatchDatedPolicySwitchPin(
					rctx.storedMsgs, rctx.newMsgs,
					sp.ordinal, sp.Role, sp.content, sp.timestamp, sp.ordinary, rctx.usageOnly,
				); ok {
					restored, err = insertPinAtOrdinal(sp, target.Ordinal, "dated policy-switch")
					if err != nil {
						return err
					}
				}
			}
		}
		if restored == 0 && rctx.unchangedSource && rctx.sameMessageCount {
			if IsUsageTurnIdentity(sp.SourceUUID) {
				continue
			}
			if target, ok := getNewByOrd()[sp.ordinal]; ok {
				if target.Content == "" && (!rctx.usageOnly || (sp.content != "" && IsUsageTurnIdentity(target.SourceUUID))) {
					continue
				}
			}
			if _, err := restoreUnchangedSourcePinTx(tx, sessionID, sp, rctx.gptmeTimezoneUpgrade); err != nil {
				return err
			}
		}
	}
	return nil
}

func restorePinToDerivedUsageTurnIndexedTx(
	tx transactionQueries, sessionID string, sp savedPin,
	oldDerivedByOrd map[int]derivedOldEntry, newMsgOrdsByKey map[derivedPinKey][]int,
	aliases UsageTurnAliasGraph,
) (int64, error) {
	if len(oldDerivedByOrd) == 0 || len(newMsgOrdsByKey) == 0 {
		return 0, nil
	}
	entry, ok := oldDerivedByOrd[sp.ordinal]
	if !ok || !IsUsageTurnIdentity(entry.uuid) || entry.count == 0 || entry.rank == 0 {
		return 0, nil
	}
	var matchingOrds []int
	for _, candUUID := range aliases.Equivalents(entry.uuid) {
		if ords := newMsgOrdsByKey[derivedPinKey{candUUID, sp.Role, sp.ordinary}]; len(ords) > 0 {
			matchingOrds = ords
			break
		}
	}
	if len(matchingOrds) == 0 {
		return 0, nil
	}
	var targetOrd int
	switch {
	case entry.count == 1 && len(matchingOrds) == 1:
		targetOrd = matchingOrds[0]
	case len(matchingOrds) == entry.count && entry.rank >= 1 && entry.rank <= len(matchingOrds):
		targetOrd = matchingOrds[entry.rank-1]
	default:
		return 0, nil
	}
	res, err := tx.Exec(`
		INSERT OR IGNORE INTO pinned_messages
			(session_id, message_id, ordinal, note, created_at)
		SELECT ?, m.id, m.ordinal, ?, ?
		FROM messages m
		WHERE m.session_id = ? AND m.ordinal = ? AND m.role = ?
			AND (m.is_system = 0 OR m.source_subtype = 'withdrawn') = ?`,
		sessionID, sp.note, sp.createdAt,
		sessionID, targetOrd, sp.Role, sp.ordinary,
	)
	if err != nil {
		return 0, fmt.Errorf("restoring pin to derived usage-turn ord=%d: %w", sp.ordinal, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("checking pin to derived usage-turn ord=%d: %w", sp.ordinal, err)
	}
	return n, nil
}

func restorePinByDerivedUsageTurnIndexedTx(
	tx transactionQueries, sessionID string, sp savedPin, newDerivedOrds map[derivedPinKey][]int,
) (int64, error) {
	if len(newDerivedOrds) == 0 {
		return 0, nil
	}
	matchingOrds := newDerivedOrds[derivedPinKey{sp.SourceUUID, sp.Role, sp.ordinary}]
	if len(matchingOrds) == 0 {
		return 0, nil
	}
	var targetOrd int
	switch {
	case sp.sourceUUIDCount == 1 && len(matchingOrds) == 1:
		targetOrd = matchingOrds[0]
	case len(matchingOrds) == sp.sourceIdentityCount && sp.sourceIdentityRank >= 1 && sp.sourceIdentityRank <= len(matchingOrds):
		targetOrd = matchingOrds[sp.sourceIdentityRank-1]
	default:
		return 0, nil
	}
	res, err := tx.Exec(`
		INSERT OR IGNORE INTO pinned_messages
			(session_id, message_id, ordinal, note, created_at)
		SELECT ?, m.id, m.ordinal, ?, ?
		FROM messages m
		WHERE m.session_id = ? AND m.ordinal = ? AND m.role = ?
			AND (m.is_system = 0 OR m.source_subtype = 'withdrawn') = ?`,
		sessionID, sp.note, sp.createdAt,
		sessionID, targetOrd, sp.Role, sp.ordinary,
	)
	if err != nil {
		return 0, fmt.Errorf("restoring derived usage-turn pin ord=%d: %w", sp.ordinal, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("checking derived usage-turn pin ord=%d: %w", sp.ordinal, err)
	}
	return n, nil
}

func restorePinBySourceUUIDTx(
	tx transactionQueries, sessionID string, sp savedPin,
) (int64, error) {
	if sp.sourceUUIDCount == 1 {
		res, err := tx.Exec(`
			INSERT OR IGNORE INTO pinned_messages
				(session_id, message_id, ordinal, note, created_at)
			SELECT ?, m.id, m.ordinal, ?, ?
			FROM messages m
			WHERE m.session_id = ? AND m.source_uuid = ?
				AND (
					SELECT COUNT(*)
					FROM messages same_uuid
					WHERE same_uuid.session_id = m.session_id
						AND same_uuid.source_uuid = m.source_uuid
				) = 1`,
			sessionID, sp.note, sp.createdAt,
			sessionID, sp.SourceUUID,
		)
		if err != nil {
			return 0, fmt.Errorf(
				"restoring unique pin uuid=%s: %w",
				sp.SourceUUID, err,
			)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return 0, fmt.Errorf(
				"checking restored pin uuid=%s: %w",
				sp.SourceUUID, err,
			)
		}
		if n > 0 {
			return n, nil
		}
	}
	// Identical (uuid, role, content) rows are distinguishable only by
	// position, so require the identity multiplicity to be unchanged
	// and re-attach at the pin's occurrence rank inside the group.
	// Rank, unlike the saved ordinal, follows the pinned occurrence
	// across shifts caused by rows inserted before the group. A
	// different count means duplicates were inserted or removed and
	// the rank no longer identifies an occurrence, so the pin is
	// dropped instead.
	res, err := tx.Exec(`
		INSERT OR IGNORE INTO pinned_messages
			(session_id, message_id, ordinal, note, created_at)
		SELECT ?, m.id, m.ordinal, ?, ?
		FROM messages m
		WHERE m.session_id = ?
			AND m.source_uuid = ?
			AND m.role = ? AND m.content = ?
			AND (
				SELECT COUNT(*)
				FROM messages same_identity
				WHERE same_identity.session_id = m.session_id
					AND same_identity.source_uuid = m.source_uuid
					AND same_identity.role = m.role
					AND same_identity.content = m.content
			) = ?
			AND (
				SELECT COUNT(*)
				FROM messages identity_rank
				WHERE identity_rank.session_id = m.session_id
					AND identity_rank.source_uuid = m.source_uuid
					AND identity_rank.role = m.role
					AND identity_rank.content = m.content
					AND identity_rank.ordinal <= m.ordinal
			) = ?`,
		sessionID, sp.note, sp.createdAt, sessionID,
		sp.SourceUUID, sp.Role, sp.content,
		sp.sourceIdentityCount, sp.sourceIdentityRank,
	)
	if err != nil {
		return 0, fmt.Errorf(
			"restoring ambiguous pin uuid=%s ord=%d: %w",
			sp.SourceUUID, sp.ordinal, err,
		)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("checking ambiguous restored pin uuid=%s ord=%d: %w", sp.SourceUUID, sp.ordinal, err)
	}
	return n, nil
}

// RestoreLegacyPinByRankTx re-attaches a UUID-less pin to the
// row holding the pin's role, content, timestamp (when present on the
// pinned row), and occurrence rank within that group, provided the group
// kept its size.
// Rank follows the pinned occurrence across ordinal shifts; matching
// the saved ordinal instead could attach the pin to an earlier equal
// message that shifted into its place. Requiring a matching timestamp
// when the pinned row carried one stops an undone or replaced message
// from migrating its pin onto an unrelated later message with identical
// content (or empty content in usage-only archives). A changed group
// size — or an edit to the pinned message itself — means the pinned
// message can no longer be identified and the pin is dropped. For a
// prompt without an attachment, match by text, timestamp (when present),
// and rank if the prompt group retains its size. Splitting out an
// attachment can change both the path and the text. Qwen stored typed
// and attached text joined; else use the timestamp.
func RestoreLegacyPinByRankTx(
	tx transactionQueries, sessionID string, sp savedPin,
) error {
	_, err := restoreLegacyPinByRankTx(tx, sessionID, sp)
	return err
}

func restoreLegacyPinByRankTx(
	tx transactionQueries, sessionID string, sp savedPin,
) (int64, error) {
	// A UUID-less row with neither a timestamp nor text (for example an
	// undated usage-only assistant row) carries no durable identity across
	// rewrites or rebuilds.
	if sp.timestamp == "" && sp.content == "" {
		return 0, nil
	}
	if sp.timestamp == "" {
		return restoreUndatedLegacyPinByRankTx(tx, sessionID, sp)
	}
	return restoreDatedLegacyPinByRankTx(tx, sessionID, sp)
}

func restoreUndatedLegacyPinByRankTx(
	tx transactionQueries, sessionID string, sp savedPin,
) (int64, error) {
	idx, err := buildUndatedPinIndexTx(tx, sessionID)
	if err != nil {
		return 0, err
	}
	return restoreUndatedLegacyPinWithIndexTx(tx, sessionID, sp, idx)
}

func restoreUndatedLegacyPinWithIndexTx(
	tx transactionQueries, sessionID string, sp savedPin, idx *undatedPinIndex,
) (int64, error) {
	target, ok := idx.match(sp)
	if !ok {
		return 0, nil
	}
	res, err := tx.Exec(`
		INSERT OR IGNORE INTO pinned_messages
			(session_id, message_id, ordinal, note, created_at)
		VALUES (?, ?, ?, ?, ?)`,
		sessionID, target.id, target.ordinal, sp.note, sp.createdAt,
	)
	if err != nil {
		return 0, fmt.Errorf("restoring undated legacy pin ord=%d: %w", sp.ordinal, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("checking undated legacy pin ord=%d: %w", sp.ordinal, err)
	}
	return n, nil
}

func restoreDatedLegacyPinByRankTx(
	tx transactionQueries, sessionID string, sp savedPin,
) (int64, error) {
	if _, images := parser.SplitUserImageLines(sp.content); sp.promptIdentityCount > 0 && images == "" {
		res, err := tx.Exec(`
			WITH prompts AS (
				SELECT m.id, m.session_id, m.ordinal, m.timestamp, m.content, agentsview_prompt_pin_text(m.content) AS text
				FROM messages m WHERE m.session_id = ? AND m.role = 'user' AND (m.is_system = 0 OR m.source_subtype = 'withdrawn')
			), matching AS (
				SELECT id, ordinal, COUNT(*) OVER () AS size, ROW_NUMBER() OVER (ORDER BY ordinal) AS rank
				FROM prompts
				WHERE text = ? AND COALESCE(timestamp, '') = ?
			), attached AS (
				SELECT p.id, p.ordinal, COUNT(*) OVER () AS size, ROW_NUMBER() OVER (ORDER BY p.ordinal) AS rank, s.agent = 'qwen' AND a.content != '' AS exact
				FROM prompts p JOIN messages a ON a.session_id = ? AND a.ordinal = p.ordinal + 1
				JOIN sessions s ON s.id = a.session_id
				WHERE NOT EXISTS (SELECT 1 FROM matching)
					AND s.agent IN ('gemini', 'qwen', 'codex')
					AND a.role = 'tool' AND a.source_subtype = 'tool_result'
					AND CASE WHEN exact THEN p.content || char(10) || a.content = ? AND COALESCE(p.timestamp, '') = ? ELSE p.timestamp != '' AND p.timestamp = ? END
			)
			INSERT OR IGNORE INTO pinned_messages (session_id, message_id, ordinal, note, created_at)
			SELECT ?, id, ordinal, ?, ? FROM matching WHERE size = ? AND rank = ?
			UNION ALL
			SELECT ?, id, ordinal, ?, ? FROM attached WHERE size = IIF(exact, ?, 1) AND rank = IIF(exact, ?, 1)`,
			sessionID, promptPinText(sp.content), sp.timestamp,
			sessionID, sp.content, sp.timestamp, sp.timestamp,
			sessionID, sp.note, sp.createdAt, sp.promptIdentityCount, sp.promptIdentityRank,
			sessionID, sp.note, sp.createdAt, sp.legacyIdentityCount, sp.LegacyIdentityRank,
		)
		if err != nil {
			return 0, fmt.Errorf("restoring prompt pin ord=%d: %w", sp.ordinal, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return 0, fmt.Errorf("checking restored prompt pin ord=%d: %w", sp.ordinal, err)
		}
		return n, nil
	}
	res, err := tx.Exec(`
		INSERT OR IGNORE INTO pinned_messages
			(session_id, message_id, ordinal, note, created_at)
		SELECT ?, m.id, m.ordinal, ?, ?
		FROM messages m
		WHERE m.session_id = ?
			AND (m.is_system = 0 OR m.source_subtype = 'withdrawn') = ?
			AND m.role = ? AND m.content = ?
			AND COALESCE(m.timestamp, '') = ?
			AND (
				SELECT COUNT(*)
				FROM messages legacy_identity
				WHERE legacy_identity.session_id = m.session_id
					AND legacy_identity.role = m.role
					AND legacy_identity.content = m.content
					AND COALESCE(legacy_identity.timestamp, '') = ?
					AND (legacy_identity.is_system = 0 OR legacy_identity.source_subtype = 'withdrawn') = ?
			) = ?
			AND (
				SELECT COUNT(*)
				FROM messages legacy_rank
				WHERE legacy_rank.session_id = m.session_id
					AND legacy_rank.role = m.role
					AND legacy_rank.content = m.content
					AND COALESCE(legacy_rank.timestamp, '') = ?
					AND (legacy_rank.is_system = 0 OR legacy_rank.source_subtype = 'withdrawn') = ?
					AND legacy_rank.ordinal <= m.ordinal
			) = ?`,
		sessionID, sp.note, sp.createdAt, sessionID,
		sp.ordinary, sp.Role, sp.content, sp.timestamp,
		sp.timestamp, sp.ordinary, sp.legacyIdentityCount,
		sp.timestamp, sp.ordinary, sp.LegacyIdentityRank,
	)
	if err != nil {
		return 0, fmt.Errorf(
			"restoring legacy pin ord=%d: %w", sp.ordinal, err,
		)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("checking restored legacy pin ord=%d: %w", sp.ordinal, err)
	}
	return n, nil
}

// restoreUnchangedSourcePinTx re-attaches a pin that strict identity matching
// missed when the source file hash is byte-for-byte unchanged and message count
// is preserved (for example a parser timezone fix like gptme v261->262 or
// switching between full-text and usage-only storage).
func restoreUnchangedSourcePinTx(
	tx transactionQueries, sessionID string, sp savedPin, allowTimestampShift bool,
) (int64, error) {
	allowShift := 0
	if allowTimestampShift {
		allowShift = 1
	}
	res, err := tx.Exec(`
		INSERT OR IGNORE INTO pinned_messages
			(session_id, message_id, ordinal, note, created_at)
		SELECT ?, m.id, m.ordinal, ?, ?
		FROM messages m
		WHERE m.session_id = ?
			AND m.ordinal = ?
			AND m.role = ?
			AND (m.content = ? OR m.content = '' OR ? = '')
			AND (? = '' OR COALESCE(m.timestamp, '') = ? OR ? = 1)
			AND (m.is_system = 0 OR m.source_subtype = 'withdrawn') = ?`,
		sessionID, sp.note, sp.createdAt,
		sessionID, sp.ordinal, sp.Role, sp.content, sp.content,
		sp.timestamp, sp.timestamp, allowShift, sp.ordinary,
	)
	if err != nil {
		return 0, fmt.Errorf("restoring unchanged-source pin ord=%d: %w", sp.ordinal, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("checking unchanged-source pin ord=%d: %w", sp.ordinal, err)
	}
	return n, nil
}

func promptPinText(content string) string {
	if text, images := parser.SplitUserImageLines(content); images != "" {
		return text
	}
	return legacyCodexPinText(content)
}

func legacyCodexPinText(content string) string {
	if command, ok := parser.CodexShellPrompt(content); ok {
		return command
	}
	return parser.StripLegacyCodexImageWrappers(content)
}

func hasPromptImages(content string) bool {
	_, lines := parser.SplitUserImageLines(content)
	return lines != ""
}

// attachToolCalls loads tool_calls for the given messages
// and attaches them to each message's ToolCalls field.
func (db *DB) attachToolCalls(
	ctx context.Context, msgs []Message,
) error {
	return attachToolCallsWithQuerier(ctx, db.Reader(), msgs)
}

type MessageRowsQuerier interface {
	QueryContext(
		ctx context.Context, query string, args ...any,
	) (*sql.Rows, error)
}

func attachToolCallsWithQuerier(
	ctx context.Context, q MessageRowsQuerier, msgs []Message,
) error {
	if len(msgs) == 0 {
		return nil
	}

	idToIdx := make(map[int64]int, len(msgs))
	ids := make([]int64, len(msgs))
	for i, m := range msgs {
		ids[i] = m.ID
		idToIdx[m.ID] = i
	}

	for i := 0; i < len(ids); i += attachToolCallBatchSize {
		end := min(i+attachToolCallBatchSize, len(ids))
		if err := attachToolCallsBatch(
			ctx, q, msgs, idToIdx, ids[i:end], true,
		); err != nil {
			return err
		}
	}
	if err := attachToolResultEvents(ctx, q, msgs); err != nil {
		return err
	}
	// A summary that only repeated its single event is not stored. Refill it
	// here, once, so no consumer of a loaded message has to know that.
	RestoreMessageResultContent(msgs)
	return nil
}

func attachToolCallsBatch(
	ctx context.Context,
	q MessageRowsQuerier,
	msgs []Message,
	idToIdx map[int64]int,
	batch []int64,
	includeResults bool,
) error {
	if len(batch) == 0 {
		return nil
	}

	args := make([]any, len(batch))
	placeholders := make([]string, len(batch))
	for i, id := range batch {
		args[i] = id
		placeholders[i] = "?"
	}

	resultColumn := "NULL"
	if includeResults {
		resultColumn = "result_content"
	}
	query := fmt.Sprintf(`
		SELECT message_id, session_id, tool_name, category,
			tool_use_id, input_json, skill_name,
			result_content_length, %s, subagent_session_id,
			file_path, call_index, observed_outcome, observed_repeat, sequence_ending,
			COALESCE(payload_stripped, 0)
		FROM tool_calls
		WHERE message_id IN (%s)
		ORDER BY message_id, call_index`,
		resultColumn, strings.Join(placeholders, ","))

	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("querying tool_calls: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var tc ToolCall
		var toolUseID, inputJSON, skillName sql.NullString
		var subagentSessionID, resultContent sql.NullString
		var filePath sql.NullString
		var resultLen sql.NullInt64
		var callIndex sql.NullInt64
		if err := rows.Scan(
			&tc.MessageID, &tc.SessionID,
			&tc.ToolName, &tc.Category,
			&toolUseID, &inputJSON, &skillName,
			&resultLen, &resultContent, &subagentSessionID,
			&filePath, &callIndex, &tc.ObservedOutcome, &tc.ObservedRepeat, &tc.SequenceEnding,
			&tc.payloadStripped,
		); err != nil {
			return fmt.Errorf("scanning tool_call: %w", err)
		}
		if toolUseID.Valid {
			tc.ToolUseID = toolUseID.String
		}
		if inputJSON.Valid {
			tc.InputJSON = inputJSON.String
		}
		if skillName.Valid {
			tc.SkillName = skillName.String
		}
		if resultLen.Valid {
			tc.ResultContentLength = int(resultLen.Int64)
		}
		if resultContent.Valid {
			tc.ResultContent = resultContent.String
		}
		if subagentSessionID.Valid {
			tc.SubagentSessionID = subagentSessionID.String
		}
		if filePath.Valid {
			tc.FilePath = filePath.String
		}
		if callIndex.Valid {
			tc.CallIndex = int(callIndex.Int64)
		}

		if idx, ok := idToIdx[tc.MessageID]; ok {
			msgs[idx].ToolCalls = append(
				msgs[idx].ToolCalls, tc,
			)
		}
	}
	return rows.Err()
}

func attachToolResultEvents(
	ctx context.Context, q MessageRowsQuerier, msgs []Message,
) error {
	if len(msgs) == 0 {
		return nil
	}

	sessionID := msgs[0].SessionID
	ordToIdx := make(map[int]int, len(msgs))
	ordinals := make([]int, 0, len(msgs))
	for i, m := range msgs {
		ordToIdx[m.Ordinal] = i
		ordinals = append(ordinals, m.Ordinal)
	}
	for i := 0; i < len(ordinals); i += attachToolCallBatchSize {
		end := min(i+attachToolCallBatchSize, len(ordinals))
		if err := attachToolResultEventsBatch(
			ctx, q, msgs, ordToIdx, sessionID, ordinals[i:end],
		); err != nil {
			return err
		}
	}
	return nil
}

func attachToolResultEventsBatch(
	ctx context.Context,
	q MessageRowsQuerier,
	msgs []Message,
	ordToIdx map[int]int,
	sessionID string,
	ordinals []int,
) error {
	if len(ordinals) == 0 {
		return nil
	}

	args := []any{sessionID}
	placeholders := make([]string, len(ordinals))
	for i, ord := range ordinals {
		args = append(args, ord)
		placeholders[i] = "?"
	}

	query := fmt.Sprintf(`
		SELECT tool_call_message_ordinal, call_index,
			tool_use_id, agent_id, subagent_session_id,
			source, status, content, content_length,
			timestamp, event_index, raw_content_digest, summary_participates
		FROM tool_result_events
		WHERE session_id = ? AND tool_call_message_ordinal IN (%s)
		ORDER BY tool_call_message_ordinal, call_index, event_index`,
		strings.Join(placeholders, ","))

	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("querying tool_result_events: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var (
			msgOrdinal int
			callIndex  int
			ev         ToolResultEvent
			toolUseID  sql.NullString
			agentID    sql.NullString
			subID      sql.NullString
			timestamp  sql.NullString
		)
		if err := rows.Scan(
			&msgOrdinal, &callIndex,
			&toolUseID, &agentID, &subID,
			&ev.Source, &ev.Status, &ev.Content,
			&ev.ContentLength, &timestamp, &ev.EventIndex,
			&ev.RawContentDigest, &ev.SummaryParticipates,
		); err != nil {
			return fmt.Errorf("scanning tool_result_event: %w", err)
		}
		if toolUseID.Valid {
			ev.ToolUseID = toolUseID.String
		}
		if agentID.Valid {
			ev.AgentID = agentID.String
		}
		if subID.Valid {
			ev.SubagentSessionID = subID.String
		}
		if timestamp.Valid {
			ev.Timestamp = timestamp.String
		}
		idx, ok := ordToIdx[msgOrdinal]
		if !ok {
			continue
		}
		tc := FindToolCallByIndex(msgs[idx].ToolCalls, callIndex)
		if tc == nil {
			continue
		}
		tc.ResultEvents = append(tc.ResultEvents, ev)
	}
	return rows.Err()
}

func ScanMessages(rows MessageRows) ([]Message, error) {
	var msgs []Message
	for rows.Next() {
		var m Message
		var tokenUsage string
		var dialogueIsContent bool
		err := rows.Scan(
			&m.ID, &m.SessionID, &m.Ordinal, &m.Role,
			&m.Content, &m.ThinkingText, &m.DialogueText, &dialogueIsContent, &m.Timestamp,
			&m.HasThinking, &m.HasToolUse, &m.ContentLength,
			&m.IsSystem,
			&m.Model, &m.ReasoningEffort, &tokenUsage,
			&m.ContextTokens, &m.OutputTokens,
			&m.ProviderID,
			&m.HasContextTokens, &m.HasOutputTokens,
			&m.ClaudeMessageID, &m.ClaudeRequestID,
			&m.SourceType, &m.SourceSubtype, &m.PromptSource, &m.DirectSkills, &m.SourceUUID,
			&m.SourceParentUUID, &m.IsSidechain, &m.IsCompactBoundary,
		)
		if err != nil {
			return nil, fmt.Errorf("scanning message: %w", err)
		}
		restoreDialogue(&m, dialogueIsContent)
		m.TokenUsage = DecodeStoredTokenUsage(tokenUsage)
		msgs = append(msgs, m)
	}
	return msgs, rows.Err()
}

// RevisionRows prepends a revision destination to every Scan so a message
// statement whose first column is the session transcript revision can be
// consumed by a scanner that only knows the message columns. The mirror
// stores use it to read the revision from the same statement as the rows.
type RevisionRows struct {
	*sql.Rows
	Revision *string
}

// Scan scans the leading revision column into Revision and the rest of the
// row into dest.
func (r RevisionRows) Scan(dest ...any) error {
	return r.Rows.Scan(append([]any{r.Revision}, dest...)...)
}

// MessageRows is the row iterator the message scanners read. *sql.Rows
// and RevisionRows both satisfy it.
type MessageRows interface {
	Next() bool
	Scan(dest ...any) error
	Err() error
}

// QueryMessagesWithRevision runs a window statement whose first column is
// the session transcript revision and scans the remaining columns with
// scan. It reports the revision through observed when observed is
// non-nil; an empty result leaves observed untouched. Every store uses it
// so the revision comes from the same statement as the rows.
func QueryMessagesWithRevision(
	ctx context.Context,
	query func(context.Context, string, ...any) (*sql.Rows, error),
	scan func(MessageRows) ([]Message, error),
	observed *string, stmt string, args ...any,
) ([]Message, error) {
	rows, err := query(ctx, stmt, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var revision string
	msgs, err := scan(RevisionRows{Rows: rows, Revision: &revision})
	if err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if observed != nil && len(msgs) > 0 {
		*observed = revision
	}
	return msgs, nil
}

// MessageCount returns the number of messages for a session.
func (db *DB) MessageCount(ctx context.Context, sessionID string) (int, error) {
	var count int
	err := db.Reader().QueryRow(ctx,
		"SELECT COUNT(*) FROM messages WHERE session_id = ?",
		sessionID,
	).Scan(&count)
	return count, err
}

// MessageContentFingerprint returns a lightweight fingerprint of all
// messages for a session, computed as the sum, max, and min of
// content_length values.
func (db *DB) MessageContentFingerprint(ctx context.Context, sessionID string) (sum, maximum, minimum int64, err error) {
	err = db.Reader().QueryRow(ctx,
		"SELECT COALESCE(SUM(content_length), 0), COALESCE(MAX(content_length), 0), COALESCE(MIN(content_length), 0) FROM messages WHERE session_id = ?",
		sessionID,
	).Scan(&sum, &maximum, &minimum)
	return sum, maximum, minimum, err
}

// SanitizeUTF8 applies stringutil.SanitizeUTF8. PostgreSQL enforces
// strict UTF-8 and rejects NUL in text columns, so the push boundary
// applies this to every parser-derived string; the local fingerprint
// builders below apply it too so local fingerprints stay comparable to
// PG-readback fingerprints when a stored row carries NUL bytes. It is
// the single sanitization seam shared by the write path
// (sync.validateAndSanitize), the local fingerprint builders, and the
// PG push/readback path.
func SanitizeUTF8(s string) string {
	return stringutil.SanitizeUTF8(s)
}

// MessageTokenFingerprint returns an exact ordered fingerprint of
// stored token metadata for a session's messages. Used by PG push
// fast-paths to detect token metadata changes without rewriting
// unchanged sessions. Includes the source-tracking columns so
// metadata-only changes invalidate the fast path.
func (db *DB) MessageTokenFingerprint(ctx context.Context, sessionID string) (string, error) {
	rows, err := db.Reader().Query(ctx,
		`SELECT ordinal, model, reasoning_effort, provider_id, token_usage, context_tokens,
			output_tokens, has_context_tokens, has_output_tokens,
			claude_message_id, claude_request_id,
			source_type, source_subtype, prompt_source, direct_skills, source_uuid,
			source_parent_uuid, is_sidechain, is_compact_boundary
		 FROM messages
		 WHERE session_id = ?
		 ORDER BY ordinal ASC`,
		sessionID,
	)
	if err != nil {
		return "", err
	}
	defer rows.Close()

	var b strings.Builder
	for rows.Next() {
		var r tokenFingerprintRow
		if err := rows.Scan(
			&r.ordinal, &r.model, &r.reasoningEffort, &r.providerID, &r.tokenUsage, &r.contextTokens,
			&r.outputTokens, &r.hasContextTokens, &r.hasOutputTokens,
			&r.claudeMessageID, &r.claudeRequestID,
			&r.sourceType, &r.sourceSubtype, &r.promptSource, &r.directSkills, &r.sourceUUID,
			&r.sourceParentUUID, &r.isSidechain, &r.isCompactBoundary,
		); err != nil {
			return "", err
		}
		r.appendTo(&b)
	}
	return b.String(), rows.Err()
}

// MessageContentHashFingerprint returns an exact ordered fingerprint
// of per-message body content: ordinal, the stored content_length
// column, and a SHA-256 over the sanitized content. Parse-diff and PG
// push use it alongside the aggregate MessageContentFingerprint
// (sum/max/min of content_length), which cannot see equal-length body
// rewrites or per-message length changes whose aggregates collide.
func (db *DB) MessageContentHashFingerprint(ctx context.Context, sessionID string) (string, error) {
	rows, err := db.Reader().Query(ctx,
		`SELECT ordinal, content, content_length
		 FROM messages
		 WHERE session_id = ?
		 ORDER BY ordinal ASC`,
		sessionID,
	)
	if err != nil {
		return "", err
	}
	defer rows.Close()

	var b strings.Builder
	for rows.Next() {
		var ordinal, contentLength int
		var content string
		if err := rows.Scan(
			&ordinal, &content, &contentLength,
		); err != nil {
			return "", err
		}
		appendContentHashFingerprintRow(&b, ordinal, contentLength, content)
	}
	return b.String(), rows.Err()
}

// MessageRoleTimeFingerprint returns an exact ordered fingerprint of
// per-message role and timestamp for a session's messages. The
// parse-diff comparator uses it as a tier-1 fast path alongside
// MessageTokenFingerprint, which deliberately excludes these two
// columns; without it, role-only or timestamp-only parser drift would
// never trigger the tier-2 row comparison. Role is sanitized to mirror
// the tier-2 compare in messageMetadataDiff; timestamp is compared raw
// there, so it stays raw here. timestamp is nullable, so a NULL is
// coalesced to the empty string to match both the in-memory twin (which
// emits "" for a zero-value Go timestamp) and the tier-2 read path
// (selectMessageCols coalesces the same way); without it a single
// imported NULL row would error here and abort the whole parse-diff run.
func (db *DB) MessageRoleTimeFingerprint(ctx context.Context, sessionID string) (string, error) {
	return db.MessageRoleTimeFingerprintWithTimestampNormalizer(ctx,
		sessionID, nil,
	)
}

// MessageRoleTimeFingerprintWithTimestampNormalizer returns the same
// fingerprint as MessageRoleTimeFingerprint after applying normalizeTimestamp
// to each timestamp value. It lets callers compare against stores that preserve
// a different timestamp representation while keeping the query and field
// ordering identical to the raw parse-diff fingerprint.
func (db *DB) MessageRoleTimeFingerprintWithTimestampNormalizer(ctx context.Context,
	sessionID string,
	normalizeTimestamp func(string) string,
) (string, error) {
	rows, err := db.Reader().Query(ctx,
		`SELECT ordinal, role, COALESCE(timestamp, '')
		 FROM messages
		 WHERE session_id = ?
		 ORDER BY ordinal ASC`,
		sessionID,
	)
	if err != nil {
		return "", err
	}
	defer rows.Close()

	var b strings.Builder
	for rows.Next() {
		var ordinal int
		var role, timestamp string
		if err := rows.Scan(&ordinal, &role, &timestamp); err != nil {
			return "", err
		}
		appendRoleTimeFingerprintRow(
			&b, ordinal, role, timestamp, normalizeTimestamp,
		)
	}
	return b.String(), rows.Err()
}

// MessageFlagsFingerprint returns an exact ordered fingerprint of the
// per-message flag and thinking columns that the token, role/time, and
// content fingerprints do not cover: is_system, has_thinking,
// has_tool_use, and a SHA-256 over the sanitized thinking_text. The
// parse-diff comparator uses it as a tier-1 fast path so a parser change
// confined to these columns still triggers the tier-2 row comparison.
// PG push uses it with a PostgreSQL-side twin to avoid skipping
// metadata-only rewrites.
func (db *DB) MessageFlagsFingerprint(ctx context.Context, sessionID string) (string, error) {
	rows, err := db.Reader().Query(ctx,
		`SELECT ordinal, is_system, has_thinking, has_tool_use,
			thinking_text
		 FROM messages
		 WHERE session_id = ?
		 ORDER BY ordinal ASC`,
		sessionID,
	)
	if err != nil {
		return "", err
	}
	defer rows.Close()

	var b strings.Builder
	for rows.Next() {
		var r flagsFingerprintRow
		if err := rows.Scan(
			&r.ordinal, &r.isSystem, &r.hasThinking, &r.hasToolUse,
			&r.thinkingText,
		); err != nil {
			return "", err
		}
		r.appendTo(&b)
	}
	return b.String(), rows.Err()
}

// ToolCallParseDiffFingerprint returns an exact ordered fingerprint of a
// session's parser-owned tool_call columns: tool_name, category,
// tool_use_id, a SHA-256 over input_json, skill_name,
// subagent_session_id, result_content_length, and file_path. The
// database-assigned id/message_id/session_id columns are excluded, and
// result_content (the possibly blocked body) is represented only by its
// length, mirroring the sizes-not-bodies rule the message content
// fingerprint follows. The
// sibling tool_result_events rows are not fingerprinted: the
// blocked-category config clears them wholesale, so comparing them would
// be config-sensitive; result_content_length already captures their
// summarized size.
// Rows are ordered by the owning message's ordinal then tool_calls.id
// (insertion order within a message). The parse-diff comparator uses it
// as a tier-1 fast path so tool-call drift that moves none of the
// message fingerprints still triggers the tier-2 comparison. Not used by
// the PG push fast-path.
func (db *DB) ToolCallParseDiffFingerprint(ctx context.Context, sessionID string) (string, error) {
	rows, err := db.Reader().Query(ctx,
		`SELECT m.ordinal, tc.tool_name, tc.category, tc.tool_use_id,
			tc.input_json, tc.skill_name, tc.subagent_session_id,
			tc.result_content_length, COALESCE(tc.file_path, '')
		 FROM tool_calls tc
		 JOIN messages m ON m.id = tc.message_id
		 WHERE tc.session_id = ?
		 ORDER BY m.ordinal ASC, tc.id ASC`,
		sessionID,
	)
	if err != nil {
		return "", err
	}
	defer rows.Close()

	var b strings.Builder
	for rows.Next() {
		var ordinal int
		var resultLen sql.NullInt64
		var toolName, category, filePath string
		var toolUseID, inputJSON, skillName, subagentSessionID sql.NullString
		if err := rows.Scan(
			&ordinal, &toolName, &category, &toolUseID,
			&inputJSON, &skillName, &subagentSessionID, &resultLen,
			&filePath,
		); err != nil {
			return "", err
		}
		toolName = SanitizeUTF8(toolName)
		category = SanitizeUTF8(category)
		tu := SanitizeUTF8(toolUseID.String)
		skill := SanitizeUTF8(skillName.String)
		sub := SanitizeUTF8(subagentSessionID.String)
		fp := SanitizeUTF8(filePath)
		sum := sha256.Sum256([]byte(SanitizeUTF8(inputJSON.String)))
		fmt.Fprintf(&b,
			"%d|%d:%s|%d:%s|%d:%s|%x|%d:%s|%d:%s|%d|%d:%s;",
			ordinal,
			len(toolName), toolName,
			len(category), category,
			len(tu), tu,
			sum,
			len(skill), skill,
			len(sub), sub,
			int(resultLen.Int64),
			len(fp), fp,
		)
	}
	return b.String(), rows.Err()
}

// ToolCallCount returns the number of tool_calls rows for a session.
func (db *DB) ToolCallCount(ctx context.Context, sessionID string) (int, error) {
	var n int
	err := db.Reader().QueryRow(ctx,
		"SELECT COUNT(*) FROM tool_calls WHERE session_id = ?",
		sessionID,
	).Scan(&n)
	return n, err
}

func (db *DB) SetToolCallSubagentSession(ctx context.Context,
	sessionID, toolUseID, subagentSessionID string,
) error {
	db.Mu.Lock()
	defer db.Mu.Unlock()

	tx, err := db.Writer().Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning subagent linkage tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	changed, err := db.applyToolCallSubagentLinkTx(ctx,
		tx, sessionID, ToolCallSubagentLink{
			ToolUseID:         toolUseID,
			SubagentSessionID: subagentSessionID,
		}, nil, db.ToolResultImages(), db.AssetsDir(), nil,
	)
	if err != nil {
		return err
	}
	if changed {
		if err := BumpTranscriptRevisionTx(tx, sessionID); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if changed {
		db.NotifyUsageSessions([]string{sessionID})
	}
	return nil
}

// soleToolResultEventTx returns a one-element slice when the call
// identified by (session, owning message ordinal, call index) has exactly
// one content-bearing result event, and nil for every other count, which never
// dedups. The key is the same triple attachToolResultEvents and
// ToolCallResultContentSQL use, so every site agrees on which event a
// summary is compared against. Inspect at most two payload rows before
// loading content so repeated appends do not load the event history.
func soleToolResultEventTx(ctx context.Context,
	tx *sql.Tx, sessionID string, messageOrdinal, callIndex int,
	imagePolicy config.ToolResultImages,
) ([]ToolResultEvent, error) {
	var count int
	var content sql.NullString
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM (
			SELECT 1 FROM tool_result_events
			WHERE session_id = ? AND tool_call_message_ordinal = ?
			  AND call_index = ?
			  AND content <> ''
			LIMIT 2
		)`,
		sessionID, messageOrdinal, callIndex,
	).Scan(&count); err != nil {
		return nil, fmt.Errorf(
			"counting tool result events for %s/%d/%d: %w",
			sessionID, messageOrdinal, callIndex, err,
		)
	}
	if count != 1 {
		return nil, nil
	}
	if err := tx.QueryRowContext(ctx,
		`SELECT content FROM tool_result_events
		 WHERE session_id = ? AND tool_call_message_ordinal = ?
		   AND call_index = ? AND content <> ''`,
		sessionID, messageOrdinal, callIndex,
	).Scan(&content); err != nil {
		return nil, fmt.Errorf(
			"reading sole tool result event for %s/%d/%d: %w",
			sessionID, messageOrdinal, callIndex, err,
		)
	}
	stored := content.String
	if imagePolicy == config.ToolResultImagesDrop {
		stored, _ = StripToolResultImages(stored)
	}
	// Offload dedup must compare stored bytes because readers hydrate the original event.
	return []ToolResultEvent{{Content: stored}}, nil
}

func (db *DB) applyToolCallSubagentLinkTx(ctx context.Context,
	tx *sql.Tx, sessionID string, link ToolCallSubagentLink,
	blockedResultCategories map[string]bool,
	imagePolicy config.ToolResultImages, assetsDir string,
	insertedEvents map[ToolCallPosition][]ToolResultEvent,
) (bool, error) {
	var toolName, category, currentSubagent, currentResultContent, timestamp string
	var currentResultContentLen, messageOrdinal, callIndex int
	if err := tx.QueryRowContext(ctx,
		`SELECT tc.tool_name, tc.category,
		        COALESCE(tc.subagent_session_id, ''),
		        COALESCE(tc.result_content_length, 0),
		        COALESCE(tc.result_content, ''),
		        m.ordinal, COALESCE(tc.call_index, 0), COALESCE(m.timestamp, '')
		 FROM tool_calls tc
		 JOIN messages m ON m.id = tc.message_id
		 WHERE tc.session_id = ? AND tc.tool_use_id = ?`,
		sessionID, link.ToolUseID,
	).Scan(
		&toolName, &category, &currentSubagent,
		&currentResultContentLen, &currentResultContent,
		&messageOrdinal, &callIndex, &timestamp,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf(
			"checking tool_call for %s/%s: %w",
			sessionID, link.ToolUseID, err,
		)
	}
	storedSubagent := currentSubagent
	if currentSubagent == "" &&
		(category == "Task" || strings.Contains(toolName, "subagent")) {
		currentSubagent = link.SubagentSessionID
	}

	if !link.HasResult {
		if currentSubagent == storedSubagent {
			return false, nil
		}
		_, err := tx.ExecContext(ctx,
			`UPDATE tool_calls SET subagent_session_id = ?
			 WHERE session_id = ? AND tool_use_id = ?`,
			nilIfEmpty(currentSubagent), sessionID, link.ToolUseID,
		)
		return err == nil, err
	}
	if len(link.ResultEvents) > 0 {
		events := slices.Clone(link.ResultEvents)
		for i := range events {
			if events[i].SubagentSessionID == "" {
				events[i].SubagentSessionID = currentSubagent
			}
		}
		position := ToolCallPosition{MessageOrdinal: messageOrdinal, CallIndex: callIndex}
		changed, inserted, err := db.applyToolCallResultUpdateTx(ctx, tx, sessionID, ToolCallResultUpdate{
			ToolUseID: link.ToolUseID,
			Position:  position,
			Events:    events,
		}, blockedResultCategories, imagePolicy, assetsDir)
		if len(inserted) > 0 && insertedEvents != nil {
			insertedEvents[position] = append(insertedEvents[position], inserted...)
		}
		if err != nil || currentSubagent == storedSubagent {
			return changed, err
		}
		_, err = tx.ExecContext(ctx,
			`UPDATE tool_calls SET subagent_session_id = ?
			 WHERE session_id = ? AND tool_use_id = ?`,
			nilIfEmpty(currentSubagent), sessionID, link.ToolUseID,
		)
		return err == nil, err
	}
	resultContent := link.ResultContent
	resultContentLen := ResolveResultContentLength(
		resultContent, link.ResultContentLen,
	)
	if blockedResultCategories[category] || ToolPayloadExpired(timestamp, db.ToolPayloadWriteCutoff(ctx)) {
		resultContent = ""
	} else {
		resultContent = ProjectToolResultImageContent(resultContent, imagePolicy, assetsDir)
		resultContentLen = ResolveResultContentLength(
			resultContent, resultContentLen,
		)
		// A linked result carries no events of its own, but the call it
		// targets may already have one stored. Re-storing a summary the
		// event repeats would undo the dedup on every incremental pass.
		sole, err := soleToolResultEventTx(ctx,
			tx, sessionID, messageOrdinal, callIndex, imagePolicy,
		)
		if err != nil {
			return false, err
		}
		resultContent = DedupToolCallResultSummary(resultContent, sole)
	}
	if currentSubagent == storedSubagent &&
		currentResultContentLen == resultContentLen &&
		currentResultContent == resultContent {
		return false, nil
	}
	_, err := tx.ExecContext(ctx,
		`UPDATE tool_calls
		 SET subagent_session_id = ?, result_content_length = ?,
		     result_content = ?
		 WHERE session_id = ? AND tool_use_id = ?`,
		nilIfEmpty(currentSubagent), resultContentLen, resultContent,
		sessionID, link.ToolUseID,
	)
	return err == nil, err
}

func (db *DB) applyToolCallResultUpdateTx(ctx context.Context,
	tx *sql.Tx, sessionID string, update ToolCallResultUpdate,
	blockedResultCategories map[string]bool,
	imagePolicy config.ToolResultImages, assetsDir string,
) (bool, []ToolResultEvent, error) {
	if strings.TrimSpace(update.ToolUseID) == "" || len(update.Events) == 0 {
		return false, nil, nil
	}

	position := update.Position
	var toolCallID int64
	var category, timestamp string
	if err := tx.QueryRowContext(ctx,
		`SELECT tc.id, tc.category, COALESCE(m.timestamp, '')
		 FROM tool_calls tc
		 JOIN messages m ON m.id = tc.message_id
		 WHERE tc.session_id = ? AND m.session_id = tc.session_id AND m.ordinal = ?
		   AND COALESCE(tc.call_index, 0) = ?
		   AND COALESCE(tc.tool_use_id, '') = ?`,
		sessionID, position.MessageOrdinal, position.CallIndex,
		update.ToolUseID,
	).Scan(&toolCallID, &category, &timestamp); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil, nil
		}
		return false, nil, fmt.Errorf(
			"checking tool result target for %s/%s: %w",
			sessionID, update.ToolUseID, err,
		)
	}

	var missing bool
	if err := tx.QueryRowContext(ctx, toolResultMetadataMissingSQL,
		sessionID, position.MessageOrdinal, position.CallIndex,
	).Scan(&missing); err != nil {
		return false, nil, fmt.Errorf("checking tool result metadata: %w", err)
	}
	if missing {
		return false, nil, ErrToolResultMetadataMissing
	}
	// Deduplication probes raw identity directly, and the summary reads
	// only the call's distinct agents. Full and staged writes initialize
	// summary state lazily on their first late result, after verifying that
	// the stored events retain their raw metadata.
	if err := EnsureToolCallAgentStateTx(ctx, tx, sessionID, position); err != nil {
		return false, nil, err
	}
	var nextEventIndex int
	if err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(event_index), -1) + 1
		 FROM tool_result_events
		 WHERE session_id = ? AND tool_call_message_ordinal = ?
		   AND call_index = ?`,
		sessionID, position.MessageOrdinal, position.CallIndex,
	).Scan(&nextEventIndex); err != nil {
		return false, nil, fmt.Errorf(
			"reading next event index for %s/%s: %w",
			sessionID, update.ToolUseID, err,
		)
	}

	incoming := append([]ToolResultEvent(nil), update.Events...)
	for i := range incoming {
		PrepareToolResultEvent(&incoming[i])
		if incoming[i].ToolUseID == "" {
			incoming[i].ToolUseID = update.ToolUseID
		}
		if incoming[i].ContentLength == 0 {
			incoming[i].ContentLength = len(incoming[i].Content)
		}
	}

	blocked := blockedResultCategories[category] || ToolPayloadExpired(timestamp, db.ToolPayloadWriteCutoff(ctx))
	// Blocked-category content is blanked below and never stored, so it
	// must skip sanitization: sanitizing first (like the full-parse
	// pairToolResultEventSummaries path avoids by blanking before its
	// central validation pass runs) would shrink ContentLength by the
	// stripped-byte count before the blank overwrites Content, losing the
	// original result length the full and staged paths both preserve.
	if !blocked {
		if imagePolicy != config.ToolResultImagesKeep {
			for i := range incoming {
				incoming[i].Content = ProjectToolResultImageContent(incoming[i].Content, imagePolicy, assetsDir)
				incoming[i].ContentLength = ResolveResultContentLength(
					incoming[i].Content, incoming[i].ContentLength,
				)
			}
		}
		toolCall := ToolCall{ResultEvents: incoming}
		_ = SanitizeToolCall(&toolCall)
		incoming = toolCall.ResultEvents
	}

	insertRows := make([]toolResultEventRow, 0, len(incoming))
	var inserted []ToolResultEvent
	var metadataChanged bool
	for _, candidate := range incoming {
		stored := candidate
		if blocked {
			stored.Content = ""
		}
		// Provider identity is captured before bytes are sanitized or blanked.
		var exists int
		err := tx.QueryRowContext(ctx,
			`SELECT 1 FROM tool_result_events
			 WHERE session_id = ? AND tool_call_message_ordinal = ?
			   AND call_index = ? AND agent_id IS ? AND status = ?
			   AND raw_content_digest = ? LIMIT 1`,
			sessionID, position.MessageOrdinal, position.CallIndex,
			nilIfEmpty(stored.AgentID), stored.Status, stored.RawContentDigest,
		).Scan(&exists)
		if err == nil {
			if stored.SubagentSessionID != "" {
				result, err := tx.ExecContext(ctx,
					`UPDATE tool_result_events SET subagent_session_id = ?
					 WHERE session_id = ? AND tool_call_message_ordinal = ?
					   AND call_index = ? AND agent_id IS ? AND status = ?
					   AND raw_content_digest = ?
					   AND COALESCE(subagent_session_id, '') = ''`,
					stored.SubagentSessionID,
					sessionID, position.MessageOrdinal, position.CallIndex,
					nilIfEmpty(stored.AgentID), stored.Status, stored.RawContentDigest,
				)
				if err != nil {
					return false, nil, fmt.Errorf("linking existing tool result for %s/%s: %w",
						sessionID, update.ToolUseID, err)
				}
				count, err := result.RowsAffected()
				if err != nil {
					return false, nil, fmt.Errorf("counting linked tool results for %s/%s: %w",
						sessionID, update.ToolUseID, err)
				}
				metadataChanged = metadataChanged || count > 0
			}
			continue // equivalent event already stored
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return false, nil, fmt.Errorf(
				"checking tool result equivalence for %s/%s: %w",
				sessionID, update.ToolUseID, err,
			)
		}
		stored.EventIndex = nextEventIndex
		nextEventIndex++
		inserted = append(inserted, stored)
		insertRows = append(insertRows, toolResultEventRow{
			SessionID:      sessionID,
			MessageOrdinal: position.MessageOrdinal,
			CallIndex:      position.CallIndex,
			Event:          stored,
		})
	}
	if len(insertRows) == 0 {
		return metadataChanged, nil, nil
	}
	if err := insertToolResultEventsTx(tx, insertRows); err != nil {
		return false, nil, err
	}
	if err := upsertToolCallAgentStateRows(tx, insertRows); err != nil {
		return false, nil, err
	}

	summary, err := summarizeToolCallFromStateTx(ctx,
		tx, sessionID, position,
	)
	if err != nil {
		return false, nil, err
	}
	resultLength, err := summarizeToolCallLengthFromStateTx(ctx,
		tx, sessionID, position,
	)
	if err != nil {
		return false, nil, err
	}
	var storedSummary string
	if !blocked {
		// Existing events can predate a switch from keep to drop. Project the
		// assembled summary too, so a late update cannot store their raw images
		// again. Blocked results retain their original accounting length.
		if imagePolicy != config.ToolResultImagesKeep {
			projected := ProjectToolResultImageContent(summary, imagePolicy, assetsDir)
			if projected != summary {
				summary = projected
				resultLength = len(summary)
			}
		}

		sole, err := soleToolResultEventTx(ctx,
			tx, sessionID, position.MessageOrdinal, position.CallIndex,
			imagePolicy,
		)
		if err != nil {
			return false, nil, err
		}
		storedSummary = DedupToolCallResultSummary(summary, sole)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE tool_calls
		 SET result_content_length = ?, result_content = ?
		 WHERE id = ?`,
		resultLength, storedSummary, toolCallID,
	); err != nil {
		return false, nil, fmt.Errorf(
			"updating tool result summary for %s/%s: %w",
			sessionID, update.ToolUseID, err,
		)
	}
	return true, inserted, nil
}

// SystemMessageFingerprint returns the ordered, comma-separated list of
// ordinals for system messages in a session (e.g. "0,2,5"). This is an
// exact fingerprint of the system-message ordinal set: any reclassification
// of which messages are system — even when counts, sums, or sums-of-squares
// remain equal — produces a different string. Used by the PG push fast-path.
func (db *DB) SystemMessageFingerprint(ctx context.Context, sessionID string) (string, error) {
	var v sql.NullString
	err := db.Reader().QueryRow(ctx,
		`SELECT GROUP_CONCAT(ordinal, ',')
		 FROM (
		   SELECT ordinal FROM messages
		   WHERE session_id = ? AND is_system = 1
		   ORDER BY ordinal
		 )`,
		sessionID,
	).Scan(&v)
	if err != nil {
		return "", err
	}
	return v.String, nil
}

// ToolCallContentFingerprint returns the sum of result_content_length
// values for a session's tool calls, used as a lightweight content
// change detector.
func (db *DB) ToolCallContentFingerprint(ctx context.Context, sessionID string) (int64, error) {
	var sum int64
	err := db.Reader().QueryRow(ctx,
		"SELECT COALESCE(SUM(result_content_length), 0) FROM tool_calls WHERE session_id = ?",
		sessionID,
	).Scan(&sum)
	return sum, err
}

// ToolCallFingerprint returns an exact ordered fingerprint of persisted
// tool-call fields that can change without changing the message body or the
// tool-call count. Used by PG push fast-paths to avoid skipping parser
// changes that only affect tool metadata or inputs.
func (db *DB) ToolCallFingerprint(ctx context.Context, sessionID string) (string, error) {
	return toolCallFingerprintWithQuerier(ctx, db.Reader(), sessionID)
}

func toolCallFingerprintWithQuerier(ctx context.Context, q MessageRowsQuerier, sessionID string) (string, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT m.ordinal, tc.call_index, tc.tool_name, tc.category,
			COALESCE(tc.tool_use_id, ''), COALESCE(tc.input_json, ''),
			COALESCE(tc.skill_name, ''),
			COALESCE(tc.subagent_session_id, ''),
			COALESCE(tc.result_content_length, 0),
			COALESCE(tc.result_content, ''),
			COALESCE(tc.file_path, ''), COALESCE(tc.observed_outcome, ''), COALESCE(tc.observed_repeat, ''), COALESCE(tc.sequence_ending, '')
		 FROM tool_calls tc
		 JOIN messages m ON m.id = tc.message_id
		 WHERE tc.session_id = ?
		 ORDER BY m.ordinal ASC, COALESCE(tc.call_index, 2147483647) ASC, tc.id ASC`,
		sessionID,
	)
	if err != nil {
		return "", err
	}
	defer rows.Close()

	var b strings.Builder
	var indexer toolCallIndexer
	for rows.Next() {
		var r ToolCallFingerprintFields
		var callIndex sql.NullInt64
		if err := rows.Scan(
			&r.MessageOrdinal, &callIndex, &r.ToolName, &r.Category,
			&r.ToolUseID, &r.InputValue, &r.SkillName,
			&r.SubagentSessionID, &r.ResultContentLength,
			&r.ResultValue, &r.FilePathValue, &r.ObservedOutcome, &r.ObservedRepeat, &r.SequenceEnding,
		); err != nil {
			return "", err
		}
		pos := indexer.next(sessionID, r.MessageOrdinal)
		if callIndex.Valid && int(callIndex.Int64) > pos {
			r.CallIndex = int(callIndex.Int64)
		} else {
			r.CallIndex = pos
		}
		r.AppendTo(&b)
	}
	return b.String(), rows.Err()
}

// ToolResultEventFingerprintWithTimestampNormalizer returns an exact ordered
// fingerprint of persisted tool-result event fields. The optional timestamp
// normalizer lets push backends compare SQLite text timestamps with target
// stores that round or reformat timestamp values on insert.
func (db *DB) ToolResultEventFingerprintWithTimestampNormalizer(ctx context.Context,
	sessionID string,
	normalizeTimestamp func(string) string,
) (string, error) {
	rows, err := db.Reader().Query(ctx,
		`SELECT tool_call_message_ordinal, call_index, event_index,
			COALESCE(tool_use_id, ''), COALESCE(agent_id, ''),
			COALESCE(subagent_session_id, ''), source, status,
			content, content_length, COALESCE(timestamp, '')
		 FROM tool_result_events
		 WHERE session_id = ?
		 ORDER BY tool_call_message_ordinal ASC, call_index ASC, event_index ASC`,
		sessionID,
	)
	if err != nil {
		return "", err
	}
	defer rows.Close()

	var b strings.Builder
	for rows.Next() {
		var r toolResultEventFingerprintRow
		if err := rows.Scan(
			&r.messageOrdinal, &r.callIndex, &r.eventIndex,
			&r.toolUseID, &r.agentID, &r.subagentSessionID,
			&r.source, &r.status, &r.content, &r.contentLength,
			&r.timestamp,
		); err != nil {
			return "", err
		}
		r.appendTo(&b, normalizeTimestamp)
	}
	return b.String(), rows.Err()
}

// GetMessageByOrdinal returns a single message by session ID and ordinal.
func (db *DB) GetMessageByOrdinal(ctx context.Context,
	sessionID string, ordinal int,
) (*Message, error) {
	row := db.Reader().QueryRow(ctx, fmt.Sprintf(`
		SELECT %s
		FROM messages
		WHERE session_id = ? AND ordinal = ?`, selectMessageCols),
		sessionID, ordinal)

	var m Message
	var tokenUsage string
	var dialogueIsContent bool
	err := row.Scan(
		&m.ID, &m.SessionID, &m.Ordinal, &m.Role,
		&m.Content, &m.ThinkingText, &m.DialogueText, &dialogueIsContent, &m.Timestamp,
		&m.HasThinking, &m.HasToolUse, &m.ContentLength,
		&m.IsSystem,
		&m.Model, &m.ReasoningEffort, &tokenUsage,
		&m.ContextTokens, &m.OutputTokens,
		&m.ProviderID,
		&m.HasContextTokens, &m.HasOutputTokens,
		&m.ClaudeMessageID, &m.ClaudeRequestID,
		&m.SourceType, &m.SourceSubtype, &m.PromptSource, &m.DirectSkills, &m.SourceUUID,
		&m.SourceParentUUID, &m.IsSidechain, &m.IsCompactBoundary,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	restoreDialogue(&m, dialogueIsContent)
	m.TokenUsage = DecodeStoredTokenUsage(tokenUsage)
	return &m, nil
}

// resolveToolCalls builds ToolCall rows from messages using
// the parallel IDs slice from insertMessagesTx. CallIndex keeps
// explicit skipped call indexes and otherwise derives each call's
// 0-based position within its message, so callers (sync, importer)
// need not prepopulate it. Panics if len(ids) != len(msgs)
// since that indicates a caller bug.
func resolveToolCalls(
	msgs []Message, ids []int64,
) []ToolCall {
	if len(ids) != len(msgs) {
		panic(fmt.Sprintf(
			"resolveToolCalls: len(ids)=%d != len(msgs)=%d",
			len(ids), len(msgs),
		))
	}
	var calls []ToolCall
	for i, m := range msgs {
		for callIdx, tc := range m.ToolCalls {
			calls = append(calls, ToolCall{
				payloadStripped: tc.payloadStripped,
				MessageID:       ids[i],
				SessionID:       m.SessionID,
				ToolName:        tc.ToolName,
				Category:        tc.Category,
				ToolUseID:       tc.ToolUseID,
				InputJSON:       tc.InputJSON,
				SkillName:       tc.SkillName,
				ResultContentLength: ResolveResultContentLength(
					tc.ResultContent, tc.ResultContentLength,
				),
				ResultContent: DedupToolCallResultSummary(
					tc.ResultContent, tc.ResultEvents,
				),
				SubagentSessionID: tc.SubagentSessionID,
				FilePath:          tc.FilePath,
				CallIndex:         ResolvedToolCallIndex(callIdx, tc),
				ObservedOutcome:   tc.ObservedOutcome, ObservedRepeat: tc.ObservedRepeat, SequenceEnding: tc.SequenceEnding,
				RepositoryTouches: tc.RepositoryTouches, usageTouchCandidate: tc.usageTouchCandidate, usageRebuildTouch: tc.usageRebuildTouch, usageTouchReadOnly: tc.usageTouchReadOnly,
			})
		}
	}
	return calls
}

// ResolveResultContentLength returns the length to store for a tool-result
// summary. Non-empty text is measured; a supplied length is kept only when
// the text is empty, which is the withheld (blocked category) and deduped
// (single event holds the text) cases where the length records how large
// the summary was. The same rule applies to result events. It holds by
// construction at every write path, so a caller can neither omit the length
// nor store one that disagrees with the text.
func ResolveResultContentLength(text string, supplied int) int {
	if text != "" {
		return len(text)
	}
	return supplied
}

type toolResultEventRow struct {
	SessionID      string
	MessageOrdinal int
	CallIndex      int
	Event          ToolResultEvent
}

func resolveToolResultEvents(msgs []Message) []toolResultEventRow {
	var rows []toolResultEventRow
	for _, m := range msgs {
		for callIndex, tc := range m.ToolCalls {
			resolvedCallIndex := ResolvedToolCallIndex(callIndex, tc)
			for eventIndex, ev := range tc.ResultEvents {
				ev.EventIndex = eventIndex
				ev.ContentLength = ResolveResultContentLength(
					ev.Content, ev.ContentLength,
				)
				if ev.ToolUseID == "" {
					ev.ToolUseID = tc.ToolUseID
				}
				if ev.SubagentSessionID == "" {
					ev.SubagentSessionID = tc.SubagentSessionID
				}
				rows = append(rows, toolResultEventRow{
					SessionID:      m.SessionID,
					MessageOrdinal: m.Ordinal,
					CallIndex:      resolvedCallIndex,
					Event:          ev,
				})
			}
		}
	}
	return rows
}

// DecodeStoredTokenUsage converts a stored token_usage column into a
// jsontext.Value: "" and anything that is not valid JSON both yield nil.
//
// token_usage is "TEXT NOT NULL DEFAULT ”", so nearly every row holds "".
// Returning a NON-NIL, ZERO-LENGTH jsontext.Value for those rows is what
// made every transcript from a read-only replica server blank: a zero-length value is not
// valid JSON, omitempty does not skip it, and jsontext.Value defers parsing
// to marshal time, so the failure surfaced only when the API encoded the
// response. internal/server installs no recover(), so it became an
// unrecovered handler panic that dropped the connection
// (ERR_EMPTY_RESPONSE) on GET /api/v1/sessions/{id}/messages, while the
// HTML export of the same session still rendered because it never marshals
// this field.
//
// Dropping values that are non-empty but invalid is belt-and-braces rather
// than a fix for an observed failure: every parser produces valid usage by
// construction (claude.go extracts from a line already checked with
// gjson.ValidBytes; devin.go builds it with json.Marshal). There is
// deliberately no write-time validation -- this is the only place stored
// token_usage is checked -- so the guard sits where the consequence is,
// since reaching the encoder with an invalid value panics the handler.
// Clearing only the unusable metadata keeps the rest of the message intact.
//
// Exported because every backend that serves messages needs the identical
// guard and must not drift: replica servers reach the same response
// encoder. See internal/postgres/messages.go.
func DecodeStoredTokenUsage(raw string) jsontext.Value {
	if raw == "" {
		return nil
	}
	v := jsontext.Value(raw)
	if !v.IsValid() {
		return nil
	}
	return v
}
