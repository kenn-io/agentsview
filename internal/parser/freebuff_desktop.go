// ABOUTME: Reads Freebuff Desktop's per-project SQLite session stores into
// ABOUTME: structured sessions. One thread row is one session, one message row
// ABOUTME: is one turn, and the metrics_json counters are real provider token
// ABOUTME: and dollar figures rather than the CLI's credit estimate.
package parser

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/stringutil"
)

// FreebuffDesktopDBName is the per-project session store the desktop app
// writes beside project.json. The name carries a generation suffix, so a
// future desktop-v3 store is a different file this provider must refuse
// rather than read as v2.
const FreebuffDesktopDBName = "desktop-v2.db"

// FreebuffDesktopProjectFileName is the per-project metadata sidecar; it holds
// the project's own working directory. The sibling
// desktop-v2.db.browser.json holds browser profile UI state and is never read.
const FreebuffDesktopProjectFileName = "project.json"

// FreebuffDesktopSourceVersion names the store generation this parser reads, so
// a session's recorded format stays visible once a later generation ships.
const FreebuffDesktopSourceVersion = "freebuff-desktop-v2"

// freebuffDesktopDefaultThreadTitle is the store's placeholder title. A thread
// the user never named carries it, so the parser falls back to the first
// prompt rather than showing every unnamed thread with the same label.
const freebuffDesktopDefaultThreadTitle = "New thread"

// freebuffDesktopNameMaxRunes bounds a session name on rune boundaries so a
// CJK title is never cut mid-character.
const freebuffDesktopNameMaxRunes = 80

// freebuffDesktopSecondsEpochCeiling separates a seconds epoch from a
// millisecond one. A value at or above it is milliseconds; anything smaller is
// seconds, so a unit change in a future build cannot silently decode as the
// year 57000.
const freebuffDesktopSecondsEpochCeiling = 10_000_000_000

// freebuffDesktopReasoningSeparator joins the reasoning parts of one turn. A
// single assistant turn carries several of them, so they are appended rather
// than replaced; keeping only the last block would discard the reasoning that
// led to the answer.
const freebuffDesktopReasoningSeparator = "\n\n"

// freebuffDesktopDigestModelRE matches the store's short model alias, a
// ten-hex-digit digest of a real model id. The desktop app resolves it against
// its own build-time catalog, which this archive does not carry.
var freebuffDesktopDigestModelRE = regexp.MustCompile(`^m-[0-9a-f]{10}$`)

// openFreebuffDesktopDB opens one project store read-only. immutable=1 is
// reserved for explicit stable snapshots: a live read must see the -wal file,
// because an immutable read of a WAL store ignores it and reports the newest
// turns as missing.
func openFreebuffDesktopDB(ctx context.Context, dbPath string, stableSnapshot bool) (*sql.DB, error) {
	db, err := openSQLiteReadOnly(dbPath, sqliteReadOptions{
		stableSnapshot: stableSnapshot,
		busyTimeoutMS:  3000,
	})
	if err != nil {
		return nil, fmt.Errorf(
			"opening freebuff desktop database %s: %w", dbPath, err,
		)
	}
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf(
			"opening freebuff desktop database %s: %w", dbPath, err,
		)
	}
	return db, nil
}

// freebuffDesktopStoreUnsupportedError reports a store this parser must not
// read. A future desktop-v3.db beside the same project.json is refused rather
// than parsed as v2, because the two generations are not guaranteed to share a
// schema.
type freebuffDesktopStoreUnsupportedError struct {
	Path string
}

func (e freebuffDesktopStoreUnsupportedError) Error() string {
	return fmt.Sprintf(
		"freebuff desktop store %s is not a supported %s generation",
		e.Path, FreebuffDesktopDBName,
	)
}

func freebuffDesktopStoreUnsupported(err error) bool {
	_, unsupported := errors.AsType[freebuffDesktopStoreUnsupportedError](err)
	return unsupported
}

// freebuffDesktopQuerier is the read surface the schema check needs, so the
// same validation runs against a connection and against an open transaction.
type freebuffDesktopQuerier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// validateFreebuffDesktopSchema requires the store's own shape: the thread and
// message tables with the columns the parser reads, including the parts and
// metrics columns. A vendored migration table would be a false marker, so only
// these producer-defined members are checked.
func validateFreebuffDesktopSchema(
	ctx context.Context, q freebuffDesktopQuerier, store string,
) error {
	required := map[string][]string{
		"threads": {
			"id", "title", "status", "model", "branch", "created_at",
			"updated_at", "last_turn_finished_at", "last_turn_outcome",
			"harness_state",
		},
		"messages": {
			"seq", "thread_id", "role", "parts_json", "attachments_json",
			"metrics_json", "ts",
		},
	}
	for table, columns := range required {
		present, err := freebuffDesktopTableColumns(ctx, q, table)
		if err != nil {
			return err
		}
		for _, column := range columns {
			if !present[column] {
				return freebuffDesktopStoreUnsupportedError{Path: store}
			}
		}
	}
	return nil
}

func freebuffDesktopTableColumns(
	ctx context.Context, q freebuffDesktopQuerier, table string,
) (map[string]bool, error) {
	rows, err := q.QueryContext(ctx, "PRAGMA table_info("+table+")")
	if err != nil {
		return nil, fmt.Errorf(
			"listing freebuff desktop %s columns: %w", table, err,
		)
	}
	defer rows.Close()
	columns := make(map[string]bool)
	for rows.Next() {
		var (
			cid      int
			name     string
			typeName string
			notNull  int
			defaultV sql.NullString
			pk       int
		)
		if err := rows.Scan(
			&cid, &name, &typeName, &notNull, &defaultV, &pk,
		); err != nil {
			return nil, fmt.Errorf(
				"scanning freebuff desktop %s columns: %w", table, err,
			)
		}
		columns[name] = true
	}
	return columns, rows.Err()
}

// freebuffDesktopProjectFile is the declared subset of project.json. The
// legacy_fingerprint and legacy_signature siblings are deliberately undeclared:
// they are store bookkeeping, not project identity.
type freebuffDesktopProjectFile struct {
	Version     int    `json:"version"`
	ProjectID   string `json:"projectId"`
	ProjectPath string `json:"projectPath"`
	Database    string `json:"database"`
}

// readFreebuffDesktopProjectFile loads the optional project sidecar. A missing
// or unreadable file is not an error: the projects table's root_path and the
// database directory name remain as fallbacks.
func readFreebuffDesktopProjectFile(dbPath string) freebuffDesktopProjectFile {
	data, err := os.ReadFile(
		filepath.Join(filepath.Dir(dbPath), FreebuffDesktopProjectFileName),
	)
	if err != nil {
		return freebuffDesktopProjectFile{}
	}
	var file freebuffDesktopProjectFile
	if json.Unmarshal(data, &file) != nil {
		return freebuffDesktopProjectFile{}
	}
	return file
}

// freebuffDesktopThreadRow is one threads row plus the project identity
// resolved for it.
type freebuffDesktopThreadRow struct {
	id                 string
	projectID          string
	title              string
	status             string
	model              string
	branch             string
	harnessState       string
	lastTurnFinishedAt int64
	lastTurnOutcome    string
	createdAt          int64
	updatedAt          int64

	// projectPath is the project's working directory. The absolute path is
	// used for project naming and is never itself stored as an identity.
	projectPath string
	// projectHint is the display project name.
	projectHint string
	// sourcePath is the virtual "<store>#<thread>" identity recorded on the
	// session, so sibling threads in one store keep distinct source identities.
	sourcePath string
	// fileSize is the physical store's size. Every thread in one project
	// shares it, so it is a container fact rather than a per-thread one and is
	// recorded beside, never as, the thread's own mtime.
	fileSize int64
}

const freebuffDesktopThreadSelect = `
	SELECT t.id,
	       COALESCE(t.project_id, ''),
	       COALESCE(t.title, ''),
	       COALESCE(t.status, ''),
	       COALESCE(t.model, ''),
	       COALESCE(t.branch, ''),
	       COALESCE(t.harness_state, ''),
	       COALESCE(t.last_turn_finished_at, 0),
	       COALESCE(t.last_turn_outcome, ''),
	       COALESCE(t.created_at, 0),
	       COALESCE(t.updated_at, 0)
	  FROM threads t`

func scanFreebuffDesktopThread(row interface{ Scan(...any) error }) (
	freebuffDesktopThreadRow, error,
) {
	var thread freebuffDesktopThreadRow
	err := row.Scan(
		&thread.id, &thread.projectID, &thread.title, &thread.status,
		&thread.model, &thread.branch, &thread.harnessState,
		&thread.lastTurnFinishedAt, &thread.lastTurnOutcome,
		&thread.createdAt, &thread.updatedAt,
	)
	return thread, err
}

// freebuffDesktopMessageRow is one messages row. attachments_json and
// metrics_json keep their raw text so an absent field stays distinguishable
// from a reported zero.
type freebuffDesktopMessageRow struct {
	seq             int64
	role            string
	partsJSON       string
	attachmentsJSON string
	metricsJSON     string
	ts              int64
}

const freebuffDesktopMessageSelect = `
	SELECT m.seq,
	       COALESCE(m.role, ''),
	       COALESCE(m.parts_json, '[]'),
	       COALESCE(m.attachments_json, '[]'),
	       COALESCE(m.metrics_json, '{}'),
	       COALESCE(m.ts, 0)
	  FROM messages m`

func scanFreebuffDesktopMessage(row interface{ Scan(...any) error }) (
	freebuffDesktopMessageRow, error,
) {
	var message freebuffDesktopMessageRow
	err := row.Scan(
		&message.seq, &message.role, &message.partsJSON,
		&message.attachmentsJSON, &message.metricsJSON, &message.ts,
	)
	return message, err
}

// freebuffDesktopPart is the tagged union in parts_json. input and files stay
// raw so tool arguments and the changed-file list are stored byte for byte.
// The compaction receipt keeps only its token counters: its summary restates
// earlier messages and can be large.
type freebuffDesktopPart struct {
	Kind     string                            `json:"kind"`
	ID       string                            `json:"id"`
	Text     string                            `json:"text"`
	Notice   string                            `json:"notice"`
	ToolName string                            `json:"toolName"`
	Input    jsontext.Value                    `json:"input"`
	Files    jsontext.Value                    `json:"files"`
	Receipt  *freebuffDesktopCompactionReceipt `json:"receipt"`
}

type freebuffDesktopCompactionReceipt struct {
	Trigger         string `json:"trigger"`
	ThresholdTokens int64  `json:"thresholdTokens"`
	PreTokens       int64  `json:"preTokens"`
	PostTokens      int64  `json:"postTokens"`
	DurationMS      int64  `json:"durationMs"`
}

// freebuffDesktopAttachment is one attachments_json element. The path member is
// deliberately undeclared: it points into the desktop app's own paste scratch
// directory, and local paths are never stored.
type freebuffDesktopAttachment struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
}

// freebuffDesktopMetrics is metrics_json. usage stays a pointer so a reported
// zero, an absent object, and an incomplete turn stay distinct; costUSD stays
// raw text so an explicit 0 survives; none of the numeric fields carry
// omitempty, because presence is the signal.
type freebuffDesktopMetrics struct {
	Context *freebuffDesktopContext `json:"context"`
	Usage   *freebuffDesktopUsage   `json:"usage"`
	CostUSD jsontext.Value          `json:"costUsd"`
	// UsageIncomplete is the store's integer 0/1 flag, not a JSON boolean, so
	// it stays raw and is read through freebuffDesktopUsageIncomplete.
	// Declaring it as a bool would fail the whole metrics decode on every
	// ordinary turn and silently drop that turn's token counters.
	UsageIncomplete jsontext.Value `json:"usageIncomplete"`
}

// freebuffDesktopUsageIncomplete reports whether the app could not attribute
// the turn's usage. The observed integer flag and a JSON boolean are both
// accepted so a build that changes the spelling is still understood.
func freebuffDesktopUsageIncomplete(raw jsontext.Value) bool {
	switch strings.TrimSpace(string(raw)) {
	case "1", "true":
		return true
	}
	return false
}

// freebuffDesktopContext is the context-occupancy block. Its numbers describe
// how full the window was, not what was billed, so it never reaches a token
// total.
type freebuffDesktopContext struct {
	UsedTokens                int64 `json:"usedTokens"`
	CompactionThresholdTokens int64 `json:"compactionThresholdTokens"`
	WindowTokens              int64 `json:"windowTokens"`
}

// freebuffDesktopUsage holds one turn's provider counters. inputTokens
// includes cachedInputTokens, the OpenAI Responses shape the store's gateway
// pricing schema maps its cache read onto, so the uncached remainder is the
// difference. reasoningOutputTokens is a subset of outputTokens.
type freebuffDesktopUsage struct {
	InputTokens              int64 `json:"inputTokens"`
	CachedInputTokens        int64 `json:"cachedInputTokens"`
	CacheCreationInputTokens int64 `json:"cacheCreationInputTokens"`
	OutputTokens             int64 `json:"outputTokens"`
	ReasoningOutputTokens    int64 `json:"reasoningOutputTokens"`
	TotalTokens              int64 `json:"totalTokens"`
}

// freebuffDesktopHistoryEntry is one messageHistory element in the thread's
// harness_state run state. Only role=="tool" entries are consumed: keyed by
// toolCallId, they are the store's only tool results.
type freebuffDesktopHistoryEntry struct {
	Role       string           `json:"role"`
	ToolName   string           `json:"toolName"`
	ToolCallID string           `json:"toolCallId"`
	Content    []jsontext.Value `json:"content"`
}

// freebuffDesktopHarnessState is the declared subset of the thread's
// harness_state blob. The blob is the same run-state shape the CLI writes to
// run-state.json, so the Codebuff wire structs decode its inference and agent
// template members directly. mainAgentState is restated here only because the
// desktop store adds messageHistory to it, and that window is the store's sole
// source of tool results.
type freebuffDesktopHarnessState struct {
	Inference    *codebuffWireInference       `json:"inference"`
	SessionState *freebuffDesktopSessionState `json:"sessionState"`
}

type freebuffDesktopSessionState struct {
	MainAgentState *freebuffDesktopMainAgentState `json:"mainAgentState"`
	FileContext    *codebuffWireFileContext       `json:"fileContext"`
}

type freebuffDesktopMainAgentState struct {
	AgentType      string                        `json:"agentType"`
	MessageHistory []freebuffDesktopHistoryEntry `json:"messageHistory"`
}

// freebuffDesktopThread is everything read for one thread in one snapshot.
type freebuffDesktopThread struct {
	row       freebuffDesktopThreadRow
	messages  []ParsedMessage
	seqs      []int64
	metrics   []*freebuffDesktopMetrics
	lastMsgTS int64
}

// parseFreebuffDesktopSession reads one thread out of one project store. Every
// row is read inside a single read transaction so a turn that is still being
// written cannot be half-captured.
func parseFreebuffDesktopSession(
	ctx context.Context, dbPath, threadID, machine string, stableSnapshot bool,
) (*ParsedSession, []ParsedMessage, error) {
	if !IsRegularFile(dbPath) {
		return nil, nil, nil
	}
	db, err := openFreebuffDesktopDB(ctx, dbPath, stableSnapshot)
	if err != nil {
		return nil, nil, err
	}
	defer db.Close()

	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, nil, fmt.Errorf(
			"reading freebuff desktop database %s: %w", dbPath, err,
		)
	}
	defer func() { _ = tx.Rollback() }()

	if err := validateFreebuffDesktopSchema(ctx, tx, dbPath); err != nil {
		return nil, nil, err
	}
	thread, err := scanFreebuffDesktopThread(tx.QueryRowContext(
		ctx, freebuffDesktopThreadSelect+" WHERE t.id = ?", threadID,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf(
			"reading freebuff desktop thread %s: %w", threadID, err,
		)
	}
	// The project's own working directory is read inside the same transaction
	// so the header and the transcript describe one snapshot.
	thread.projectPath = freebuffDesktopProjectPath(ctx, tx, dbPath, thread.projectID)
	messages, seqs, metrics, lastMessageTS, err := readFreebuffDesktopMessages(
		ctx, tx, threadID,
	)
	if err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, fmt.Errorf(
			"reading freebuff desktop thread %s: %w", threadID, err,
		)
	}

	// The stored source path is the virtual one. Every thread in a project
	// store shares one database file, so recording the bare file path would
	// give sibling threads the same source identity and collapse them into a
	// single archived session.
	thread.sourcePath = freebuffDesktopVirtualPath(dbPath, thread.id)
	if info, err := os.Stat(dbPath); err == nil {
		thread.fileSize = info.Size()
	}
	thread.projectHint = freebuffDesktopProjectHint(
		ctx, thread.projectPath, thread.branch, dbPath,
	)

	result, err := buildFreebuffDesktopResult(ctx, &freebuffDesktopThread{
		row:       thread,
		messages:  messages,
		seqs:      seqs,
		metrics:   metrics,
		lastMsgTS: lastMessageTS,
	}, machine)
	if err != nil {
		return nil, nil, err
	}
	return &result.Session, result.Messages, nil
}

// readFreebuffDesktopMessages loads a thread's turns in seq order along with
// the per-row sequence numbers and usage blocks the usage events need.
func readFreebuffDesktopMessages(
	ctx context.Context, tx *sql.Tx, threadID string,
) ([]ParsedMessage, []int64, []*freebuffDesktopMetrics, int64, error) {
	rows, err := tx.QueryContext(
		ctx, freebuffDesktopMessageSelect+" WHERE m.thread_id = ? ORDER BY m.seq",
		threadID,
	)
	if err != nil {
		return nil, nil, nil, 0, fmt.Errorf(
			"reading freebuff desktop messages for %s: %w", threadID, err,
		)
	}
	defer rows.Close()

	var (
		messages []ParsedMessage
		seqs     []int64
		metrics  []*freebuffDesktopMetrics
		lastTS   int64
	)
	for rows.Next() {
		row, err := scanFreebuffDesktopMessage(rows)
		if err != nil {
			return nil, nil, nil, 0, fmt.Errorf(
				"scanning freebuff desktop message for %s: %w", threadID, err,
			)
		}
		if row.ts > lastTS {
			lastTS = row.ts
		}
		message, rowMetrics := buildFreebuffDesktopMessage(row, len(messages))
		messages = append(messages, message)
		seqs = append(seqs, row.seq)
		metrics = append(metrics, rowMetrics)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, nil, 0, err
	}
	return messages, seqs, metrics, lastTS, rows.Close()
}

// freebuffDesktopProjectPath resolves the project's working directory.
// project.json is the primary source; the projects table's root_path is the
// fallback for a store whose sidecar is missing or unreadable.
func freebuffDesktopProjectPath(
	ctx context.Context, tx *sql.Tx, dbPath, projectID string,
) string {
	if file := readFreebuffDesktopProjectFile(dbPath); file.ProjectPath != "" {
		return file.ProjectPath
	}
	if projectID == "" {
		return ""
	}
	var rootPath string
	err := tx.QueryRowContext(
		ctx, "SELECT root_path FROM projects WHERE id = ?", projectID,
	).Scan(&rootPath)
	if err != nil {
		return ""
	}
	return rootPath
}

// freebuffDesktopProjectHint names the display project. The working directory
// is preferred through the same git-root-aware helper the CLI parser uses; the
// database directory name is the last resort, because it is a project slug
// rather than a path.
func freebuffDesktopProjectHint(
	ctx context.Context, projectPath, branch, dbPath string,
) string {
	if projectPath != "" {
		if project := ExtractProjectFromCwdWithBranchContext(
			ctx, projectPath, branch,
		); project != "" {
			return project
		}
	}
	return filepath.Base(filepath.Dir(dbPath))
}

// buildFreebuffDesktopResult merges the pruned tool results, resolves the
// model, and assembles the session with its usage events.
func buildFreebuffDesktopResult(
	ctx context.Context, thread *freebuffDesktopThread, machine string,
) (ParseResult, error) {
	harness := decodeFreebuffDesktopHarnessState(thread.row.harnessState)
	mergeFreebuffDesktopToolResults(thread.messages, harness)

	model := freebuffDesktopModel(ctx, thread.row, harness)
	for i := range thread.messages {
		// Stamp the resolved model on every assistant turn, including
		// tool-only ones, so a turn with no prose keeps its attribution.
		if thread.messages[i].Role == RoleAssistant {
			thread.messages[i].Model = model
		}
	}

	session := freebuffDesktopSession(thread, machine)
	events := freebuffDesktopUsageEvents(session.ID, thread)
	// The store holds no session-level token counters of its own, so the two
	// session totals are rolled up from the per-turn events this parser already
	// emitted. Peak context is the largest prompt the thread sent, taken from
	// the request counters rather than from the store's context block:
	// context.usedTokens is occupancy, not billing. Each event's input,
	// cache-creation, and cache-read counters recompose the store's
	// inputTokens + cacheCreationInputTokens, so the same rollup yields both the
	// per-turn prompt and its maximum.
	//
	// The rollup has to live here, in the parser. The sync layer reconciles
	// session totals from its own event-derived total
	// (ingest.UsageEventTokenTotalsContext, mirrored for batch writes in
	// db.sanitizeSessionBatchWriteContext), and both skip events whose Source is
	// "session" as authoritative session summaries. Every event this provider
	// emits carries that Source, so moving the derivation downstream would leave
	// both totals zero. A thread with no attributable usage claims neither
	// total.
	totalOut, hasOut, peak, hasPeak := UsageEventTokenAggregate(events)
	if hasOut {
		session.TotalOutputTokens = totalOut
		session.HasTotalOutputTokens = true
	}
	if hasPeak {
		session.PeakContextTokens = peak
		session.HasPeakContextTokens = true
	}
	session.UsageEvents = events
	return ParseResult{
		Session:     session,
		Messages:    thread.messages,
		UsageEvents: events,
	}, nil
}

// freebuffDesktopToolResults indexes the run state's messageHistory by
// toolCallID. That history is a pruned recent window: a long thread keeps
// results for its most recent turns only, so most tool calls have no result
// anywhere on disk. Absence is normal, is never treated as a failure, and is
// never filled in with invented output.
func freebuffDesktopToolResults(
	harness *freebuffDesktopHarnessState,
) map[string]freebuffDesktopHistoryEntry {
	out := map[string]freebuffDesktopHistoryEntry{}
	if harness == nil || harness.SessionState == nil ||
		harness.SessionState.MainAgentState == nil {
		return out
	}
	for _, entry := range harness.SessionState.MainAgentState.MessageHistory {
		if entry.Role != "tool" || entry.ToolCallID == "" {
			continue
		}
		out[entry.ToolCallID] = entry
	}
	return out
}

// freebuffDesktopHarnessState decodes a thread's run state. A thread with no
// run state, or one that does not decode, parses with no results attached.
func decodeFreebuffDesktopHarnessState(
	raw string,
) *freebuffDesktopHarnessState {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var state freebuffDesktopHarnessState
	if json.Unmarshal([]byte(raw), &state) != nil {
		return nil
	}
	return &state
}

func mergeFreebuffDesktopToolResults(
	messages []ParsedMessage, harness *freebuffDesktopHarnessState,
) {
	results := freebuffDesktopToolResults(harness)
	for i := range messages {
		for j := range messages[i].ToolCalls {
			call := &messages[i].ToolCalls[j]
			entry, ok := results[call.ToolUseID]
			if !ok {
				continue
			}
			call.ResultEvents = append(call.ResultEvents, ParsedToolResultEvent{
				ToolUseID: call.ToolUseID,
				Source:    "session",
				Status:    "completed",
				Content:   freebuffDesktopToolResultContent(entry.Content),
				// The store records no per-result time, so the owning turn's
				// timestamp is the closest true value.
				Timestamp: messages[i].Timestamp,
			})
		}
	}
}

// freebuffDesktopToolResultContent renders one result entry's content array.
// The store writes a single {type:"json",value:...} block; a present but empty
// array still completes its call, because result presence is what pairs the
// call and absence of text is not absence of a result.
func freebuffDesktopToolResultContent(content []jsontext.Value) string {
	blocks := make([]string, 0, len(content))
	for _, block := range content {
		text := strings.TrimSpace(string(block))
		if text == "" || text == "null" {
			continue
		}
		blocks = append(blocks, text)
	}
	return strings.Join(blocks, "\n")
}

// freebuffDesktopModel resolves the model a thread's turns ran on, in the
// order the store's own evidence supports.
//
// First, a readable name at any step wins, whatever the earlier steps
// recorded: the thread's own model column, then a BYOK inference model,
// then the agent template's model for the run state's agentType. A
// gateway-selected thread can carry an opaque column while its template
// catalog entry names the model in plain text, so the readable name must
// not be masked by the opaque value ahead of it.
//
// When no step names a model, the thread's own column, the BYOK
// connection, and the template catalog still record the selection as a
// digest alias — the same `m-<hex>` key space the app's settings write
// as its model selection. That key is the model's stable identity: two
// threads on the same gateway model carry the same key, and two different
// models never share one. An operator-maintained alias table (see
// modelalias) can name a key with the model it maps to; a resolved
// alias is reported in the key's place, so the same model appears under
// one name whether the alias was filled in or not. An `fbm1.` blob is
// deliberately excluded from this fallback: its ciphertext is not
// deterministic (two threads on one model carry different blobs), so it
// cannot identify a model.
//
// The last resort is the agent type itself, an agent template id such as
// "freebuff-desktop-thread-local-v3", reached only when a thread records
// nothing but the agent type. It is the difference between a stored row
// and a reportable one, because usage reporting counts only rows that
// name a model; a thread that records no agent type at all keeps an
// empty model, the one case where real counters have nothing to be
// attributed to.
func freebuffDesktopModel(
	ctx context.Context, thread freebuffDesktopThreadRow, harness *freebuffDesktopHarnessState,
) string {
	state := freebuffDesktopModelState(harness)
	agentType := codebuffRunStateAgentType(state)
	candidates := []string{
		strings.TrimSpace(thread.model),
		strings.TrimSpace(codebuffByokModel(state)),
		codebuffTemplateModel(state),
	}
	for _, candidate := range candidates {
		if freebuffDesktopDigestModelRE.MatchString(candidate) {
			RecordModelAlias(ctx, candidate)
		}
	}
	for _, candidate := range candidates {
		if model := freebuffDesktopModelName(candidate); model != "" {
			return model
		}
	}
	for _, candidate := range candidates {
		if !freebuffDesktopDigestModelRE.MatchString(candidate) {
			continue
		}
		if model := ResolveModelAlias(ctx, candidate); model != "" {
			return model
		}
		return candidate
	}
	return agentType
}

// freebuffDesktopModelState normalizes a thread's run state into the shared
// model-resolution view. The store vendors the same run-state shape the CLI
// writes, so the fileContext member is already the CLI's wire type; only the
// agent type needs this chain's normalization, because it doubles as a reported
// model id here.
func freebuffDesktopModelState(
	harness *freebuffDesktopHarnessState,
) codebuffModelState {
	if harness == nil {
		return codebuffModelState{}
	}
	state := codebuffModelState{inference: harness.Inference}
	if ss := harness.SessionState; ss != nil {
		state.fileContext = ss.FileContext
		if ss.MainAgentState != nil {
			state.agentType = strings.TrimSpace(ss.MainAgentState.AgentType)
		}
	}
	return state
}

// freebuffDesktopModelName drops a resolved value that is still a gateway
// pointer. The agent template holds the same two opaque shapes as the thread
// column, so the guard has to apply to the whole resolution chain and not just
// to its first step.
func freebuffDesktopModelName(model string) string {
	if freebuffDesktopOpaqueModel(model) {
		return ""
	}
	return model
}

// freebuffDesktopOpaqueModel reports whether a recorded model value is a
// gateway pointer rather than a model name.
func freebuffDesktopOpaqueModel(model string) bool {
	return strings.HasPrefix(model, "fbm1.") ||
		freebuffDesktopDigestModelRE.MatchString(model)
}

// buildFreebuffDesktopMessage turns one messages row into a ParsedMessage and
// its decoded usage block. Ordinal follows the emitted-message index, so an
// inserted system row still occupies a stable position.
func buildFreebuffDesktopMessage(
	row freebuffDesktopMessageRow, ordinal int,
) (ParsedMessage, *freebuffDesktopMetrics) {
	message := ParsedMessage{
		Ordinal:    ordinal,
		Timestamp:  freebuffDesktopTimestamp(row.ts),
		SourceUUID: strconv.FormatInt(row.seq, 10),
	}
	switch strings.ToLower(strings.TrimSpace(row.role)) {
	case "user":
		message.Role = RoleUser
	case "assistant":
		message.Role = RoleAssistant
	default:
		// The store records user and assistant only. Anything else is an
		// app-injected row and must not read as human speech.
		message.Role = RoleSystem
		message.IsSystem = true
	}

	var metrics freebuffDesktopMetrics
	if json.Unmarshal([]byte(row.metricsJSON), &metrics) != nil {
		metrics = freebuffDesktopMetrics{}
	}

	var text, thinking, notices strings.Builder
	toolCalls := 0
	compacted := false
	// A row can carry a compaction receipt beside real conversation, such as
	// the first turn after the app reduced context. Only a receipt on its own
	// is a divider; treating a mixed row as one hides its tools and results.
	otherContent := false
	for _, part := range decodeFreebuffDesktopParts(row.partsJSON) {
		switch part.Kind {
		case "tool":
			if part.ToolName == "" {
				continue
			}
			message.ToolCalls = append(
				message.ToolCalls,
				freebuffDesktopToolCall(part, row.seq, toolCalls),
			)
			toolCalls++
			message.HasToolUse = true
			otherContent = true
		case "text":
			before := text.Len()
			freebuffDesktopAppendText(&text, part.Text)
			otherContent = otherContent || text.Len() > before
		case "reasoning":
			if strings.TrimSpace(part.Text) == "" {
				continue
			}
			message.HasThinking = true
			freebuffDesktopAppendText(&thinking, part.Text)
			otherContent = true
		case "changes":
			before := text.Len()
			freebuffDesktopAppendText(
				&text, freebuffDesktopChangeSummary(part.Files),
			)
			otherContent = otherContent || text.Len() > before
		case "compaction":
			// A compaction part marks a successful context reduction. It is
			// its own system row only when the row carries nothing else, so
			// the boundary stays legible rather than reading as the agent's
			// prose without hiding a mixed turn's content.
			compacted = true
			freebuffDesktopAppendText(
				&text, freebuffDesktopCompactionSummary(part.Receipt),
			)
		case "notice":
			// A notice is a diagnostic the app injected, not speech from
			// either side. It is collected here and placed once the rest of
			// the row is known: a turn that also carries prose, reasoning,
			// tools, changes, or a compaction keeps its own role, model, and
			// usage, while a row that is only diagnostics stays a system
			// message.
			freebuffDesktopAppendText(&notices, freebuffDesktopNoticeText(part))
		case "ad":
			// Sponsored placement is neither conversation content nor a tool
			// result, so it is dropped. A message whose parts are only
			// placements still survives as an assistant turn with no content.
		}
	}
	if compacted && !otherContent {
		message.IsCompactBoundary = true
	}
	if notices.Len() > 0 {
		conversational := text.Len() > 0 || thinking.Len() > 0 ||
			len(message.ToolCalls) > 0 || message.IsCompactBoundary
		if !conversational {
			message.Role = RoleSystem
			message.IsSystem = true
		}
		freebuffDesktopAppendText(&text, notices.String())
	}
	for _, line := range freebuffDesktopAttachmentLines(row.attachmentsJSON) {
		freebuffDesktopAppendText(&text, line)
	}

	message.Content = text.String()
	message.ThinkingText = thinking.String()
	message.ContentLength = len(message.Content)
	return message, &metrics
}

func decodeFreebuffDesktopParts(partsJSON string) []freebuffDesktopPart {
	if strings.TrimSpace(partsJSON) == "" {
		return nil
	}
	var parts []freebuffDesktopPart
	if json.Unmarshal([]byte(partsJSON), &parts) != nil {
		return nil
	}
	return parts
}

// freebuffDesktopToolCall builds one tool call. ToolUseID comes from the
// part's own id, which the store issues per call; a name-derived id would
// collide across the many str_replace and run_terminal_command calls one turn
// makes. index is the call's position in its message, so the fallback stays
// distinct when two parts without ids call the same tool. InputJSON is the
// part's input verbatim.
func freebuffDesktopToolCall(
	part freebuffDesktopPart, seq int64, index int,
) ParsedToolCall {
	toolUseID := part.ID
	if toolUseID == "" {
		// A part without an id can never be paired with a result, so give it
		// an identity from its row and position rather than a name-derived
		// one, which repeats across calls to the same tool.
		toolUseID = "part-" + strconv.FormatInt(seq, 10) +
			"-" + strconv.Itoa(index)
	}
	return ParsedToolCall{
		ToolUseID: toolUseID,
		ToolName:  part.ToolName,
		Category:  NormalizeToolCategory(part.ToolName),
		InputJSON: freebuffDesktopRawJSON(part.Input),
	}
}

// freebuffDesktopRawJSON returns a stored raw JSON member, or "" when it is
// absent or null, so an empty input stays empty rather than becoming "null".
func freebuffDesktopRawJSON(raw jsontext.Value) string {
	text := strings.TrimSpace(string(raw))
	if text == "" || text == "null" {
		return ""
	}
	return text
}

func freebuffDesktopAppendText(buf *strings.Builder, text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	if buf.Len() > 0 {
		buf.WriteString(freebuffDesktopReasoningSeparator)
	}
	buf.WriteString(text)
}

func freebuffDesktopChangeSummary(files jsontext.Value) string {
	names := decodeFreebuffDesktopChangedFiles(files)
	if len(names) == 0 {
		return ""
	}
	return "Changed files:\n" + strings.Join(names, "\n")
}

func decodeFreebuffDesktopChangedFiles(files jsontext.Value) []string {
	raw := freebuffDesktopRawJSON(files)
	if raw == "" {
		return nil
	}
	var entries []struct {
		Path      string `json:"path"`
		Operation string `json:"operation"`
	}
	if json.Unmarshal([]byte(raw), &entries) != nil {
		return nil
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		name := strings.TrimSpace(entry.Path)
		if name == "" {
			continue
		}
		if operation := strings.TrimSpace(entry.Operation); operation != "" {
			name = operation + " " + name
		}
		names = append(names, name)
	}
	return names
}

func freebuffDesktopCompactionSummary(
	receipt *freebuffDesktopCompactionReceipt,
) string {
	if receipt == nil {
		return "Context compacted."
	}
	return fmt.Sprintf(
		"Context compacted (trigger %s, threshold %d tokens, %d tokens before, %d after, %d ms).",
		firstNonEmptyJSONLString(receipt.Trigger, "manual"),
		receipt.ThresholdTokens, receipt.PreTokens, receipt.PostTokens,
		receipt.DurationMS,
	)
}

func freebuffDesktopNoticeText(part freebuffDesktopPart) string {
	notice := firstNonEmptyJSONLString(strings.TrimSpace(part.Notice), "notice")
	return "[Freebuff notice: " + notice + "] " + strings.TrimSpace(part.Text)
}

// freebuffDesktopAttachmentLines renders attachments as marker lines in the
// CLI parser's vocabulary, so both Freebuff surfaces read the same. An
// attachment's own path is never rendered.
func freebuffDesktopAttachmentLines(attachmentsJSON string) []string {
	raw := strings.TrimSpace(attachmentsJSON)
	if raw == "" || raw == "[]" || raw == "null" {
		return nil
	}
	var attachments []freebuffDesktopAttachment
	if json.Unmarshal([]byte(raw), &attachments) != nil {
		return nil
	}
	lines := make([]string, 0, len(attachments))
	for _, attachment := range attachments {
		name := strings.TrimSpace(attachment.Name)
		switch strings.ToLower(strings.TrimSpace(attachment.Kind)) {
		case "image":
			if name == "" {
				lines = append(lines, "[Image attached]")
				continue
			}
			lines = append(lines, "[Image: "+name+"]")
		case "text", "textattachment":
			lines = append(lines, "[Text attachment]")
		default:
			if name == "" {
				lines = append(lines, "[File attached]")
				continue
			}
			lines = append(lines, "[File: "+name+"]")
		}
	}
	return lines
}

// freebuffDesktopUsageEvents builds one usage event per assistant turn that
// carries a usage object. A turn the app could not attribute contributes
// nothing rather than a row of zeros, so an unattributable turn stays
// distinguishable from a turn that genuinely cost nothing. The dedup key binds
// the thread id and the message's seq, so re-parsing the same store is
// idempotent.
func freebuffDesktopUsageEvents(
	sessionID string, thread *freebuffDesktopThread,
) []ParsedUsageEvent {
	var events []ParsedUsageEvent
	for i := range thread.messages {
		message := &thread.messages[i]
		if message.Role != RoleAssistant || thread.metrics[i] == nil {
			continue
		}
		metrics := thread.metrics[i]
		if metrics.Usage == nil ||
			freebuffDesktopUsageIncomplete(metrics.UsageIncomplete) {
			continue
		}
		cached := int(max(metrics.Usage.CachedInputTokens, 0))
		ordinal := message.Ordinal
		event := ParsedUsageEvent{
			SessionID:      sessionID,
			MessageOrdinal: &ordinal,
			Source:         "session",
			Model:          message.Model,
			// inputTokens is inclusive of the cached prefix, so the billable
			// input is the remainder; mapping it directly would count the
			// cached prefix twice in every total.
			InputTokens:              int(max(metrics.Usage.InputTokens-int64(cached), 0)),
			OutputTokens:             int(max(metrics.Usage.OutputTokens, 0)),
			CacheCreationInputTokens: int(max(metrics.Usage.CacheCreationInputTokens, 0)),
			CacheReadInputTokens:     cached,
			ReasoningTokens:          int(max(metrics.Usage.ReasoningOutputTokens, 0)),
			OccurredAt:               message.Timestamp.Format(time.RFC3339Nano),
			DedupKey: "turn:" + sessionID + ":" +
				strconv.FormatInt(thread.seqs[i], 10),
		}
		if cost := freebuffDesktopCost(metrics.CostUSD); cost != nil {
			event.Cost = cost
			event.CostStatus = "reported"
			event.CostSource = "session"
		}
		events = append(events, event)
	}
	return events
}

// freebuffDesktopCost builds a reported cost from the store's raw decimal
// text. Presence decides, never magnitude: the corpus records costUsd as 0 on
// every turn because Freebuff sessions draw on a daily allocation, and a
// reported zero must stay distinguishable from an absent field so catalog
// pricing can fill a real number in later.
func freebuffDesktopCost(raw jsontext.Value) *money.Money {
	text := strings.TrimSpace(string(raw))
	if text == "" || text == "null" || strings.HasPrefix(text, "-") {
		return nil
	}
	microdollars, err := money.ParseScaledDecimal(text, 6)
	if err != nil {
		return nil
	}
	return &money.Money{Microdollars: microdollars}
}

// freebuffDesktopSession builds the session header. StartedAt is the thread's
// creation stamp and EndedAt is its last conversation activity, which is the
// newest message it owns rather than a thread-row stamp (see
// freebuffDesktopActivityEnd).
func freebuffDesktopSession(
	thread *freebuffDesktopThread, machine string,
) ParsedSession {
	row := thread.row
	sessionID := string(AgentFreebuffDesktop) + ":" + row.id
	firstMessage, userMessages := freebuffDesktopCounts(thread.messages)

	startedAt := freebuffDesktopTimestamp(row.createdAt)
	endedAt := freebuffDesktopActivityEnd(thread)
	if startedAt.IsZero() && !endedAt.IsZero() {
		startedAt = endedAt
	}
	if endedAt.IsZero() {
		endedAt = startedAt
	}

	return ParsedSession{
		ID:                          sessionID,
		Project:                     row.projectHint,
		Machine:                     machine,
		Agent:                       AgentFreebuffDesktop,
		AgentLabel:                  "Freebuff Desktop",
		Cwd:                         row.projectPath,
		GitBranch:                   row.branch,
		FirstMessage:                firstMessage,
		SessionName:                 freebuffDesktopSessionName(row, firstMessage),
		StartedAt:                   startedAt,
		EndedAt:                     endedAt,
		MessageCount:                len(thread.messages),
		UserMessageCount:            userMessages,
		SourceSessionID:             row.id,
		SourceVersion:               FreebuffDesktopSourceVersion,
		TerminationStatus:           freebuffDesktopTermination(thread),
		TerminationStatusFromSource: freebuffDesktopExplicitOutcome(thread),
		File: FileInfo{
			Path:  row.sourcePath,
			Size:  row.fileSize,
			Mtime: freebuffDesktopThreadMtimeNS(row, thread.lastMsgTS),
		},
	}
}

// freebuffDesktopActivityEnd reports when a thread last had activity: the
// newest message it owns. Thread-row stamps are excluded on purpose. The
// desktop app rewrites a thread row without a new turn, such as when it opens a
// project store or migrates one, so an idle thread's updated_at can point at
// one app launch days after its last message; an observed store had several
// idle threads whose row stamps all landed within seconds of each other while
// their last messages were weeks apart. Ranking sessions by those stamps would
// move every idle desktop thread to the top of the list as if it were new. A
// thread with no messages has no conversation to date, so its creation stamp is
// the only honest value.
func freebuffDesktopActivityEnd(thread *freebuffDesktopThread) time.Time {
	if thread.lastMsgTS > 0 {
		return freebuffDesktopTimestamp(thread.lastMsgTS)
	}
	return freebuffDesktopTimestamp(thread.row.createdAt)
}

// freebuffDesktopThreadMtimeNS is the thread's own logical modification time:
// the newest of the row's update stamp and its messages' timestamps, converted
// from the store's millisecond epoch. It is deliberately not the physical
// store's mtime. Every thread in a project shares one database file, so that
// mtime says when SQLite last wrote, not when this thread last changed, and the
// sync engine's DB-backed change detection compares a stored session's mtime
// against the mtime its provider reports for the same thread. The two have to
// be the same number, which is why the provider's session-meta query computes
// this same expression.
func freebuffDesktopThreadMtimeNS(
	row freebuffDesktopThreadRow, lastMsgTS int64,
) int64 {
	return freebuffDesktopMtimeNS(max(row.updatedAt, lastMsgTS))
}

// freebuffDesktopSessionName prefers the thread's own title and falls back to
// the first prompt while the thread still carries the store's placeholder.
func freebuffDesktopSessionName(
	row freebuffDesktopThreadRow, firstMessage string,
) string {
	title := strings.TrimSpace(row.title)
	if title == "" || title == freebuffDesktopDefaultThreadTitle {
		title = firstMessage
	}
	if title == "" {
		title = filepath.Base(row.projectPath)
	}
	return stringutil.TruncateRunes(
		strings.ReplaceAll(title, "\n", " "),
		freebuffDesktopNameMaxRunes, "...",
	)
}

// freebuffDesktopTermination maps the store's own turn outcome onto a
// termination status. The store writes "completed", "error", and "stopped",
// and NULL while a turn is still in flight. Error and stopped both mean the
// turn was cut short and are reported as truncated, following the RooCode
// convention for an aborted session; a completed outcome still runs orphan
// detection so a trailing call whose result the store has pruned is visible
// rather than silently reported clean.
func freebuffDesktopTermination(
	thread *freebuffDesktopThread,
) TerminationStatus {
	if freebuffDesktopExplicitOutcome(thread) {
		return TerminationTruncated
	}
	return Classify(thread.messages, "", false)
}

// freebuffDesktopExplicitOutcome reports whether the store recorded how the
// turn ended, as opposed to the status being inferred from its messages.
// Archive reconciliation may recompute an inferred status after restoring a
// result, but must keep a recorded error or stop.
func freebuffDesktopExplicitOutcome(thread *freebuffDesktopThread) bool {
	switch thread.row.lastTurnOutcome {
	case "error", "stopped", "closed":
		return true
	}
	return false
}

// freebuffDesktopCounts returns the first user prompt and the user-message
// count, excluding app-injected system rows.
func freebuffDesktopCounts(messages []ParsedMessage) (string, int) {
	first := ""
	count := 0
	for i := range messages {
		message := &messages[i]
		if message.Role != RoleUser || message.IsSystem {
			continue
		}
		content := strings.TrimSpace(message.Content)
		if content == "" {
			continue
		}
		count++
		if first == "" {
			first = truncate(
				strings.ReplaceAll(content, "\n", " "), 300,
			)
		}
	}
	return first, count
}

// freebuffDesktopTimestamp converts a store epoch value to a time. The store
// writes Date.now() milliseconds, verified against session directory names
// elsewhere in the same tree. The magnitude guard keeps a seconds-valued row
// from decoding as the year 57000, and the zero guard keeps an absent column
// from decoding as 1970.
func freebuffDesktopTimestamp(value int64) time.Time {
	if value <= 0 {
		return time.Time{}
	}
	if value >= freebuffDesktopSecondsEpochCeiling {
		return time.UnixMilli(value).UTC()
	}
	return time.Unix(value, 0).UTC()
}
