package shelley

import (
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"hash"
	"hash/fnv"
	"os"
	"strconv"
	"strings"

	_ "github.com/mattn/go-sqlite3"
	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/jsonutil"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/stringutil"
)

const (
	shelleyIDPrefix = "shelley:"
	shelleyDBName   = "shelley.db"
)

// Shelley (exe.dev) stores every conversation in a single SQLite DB
// (~/.config/shelley/shelley.db) with two tables that matter here:
//
//	conversations(conversation_id, slug, user_initiated, created_at,
//	              updated_at, cwd, parent_conversation_id, model,
//	              current_generation, ...)
//	messages(message_id, conversation_id, sequence_id, type,
//	         llm_data, user_data, usage_data, display_data,
//	         created_at, generation, excluded_from_context)
//
// Like Zed, each conversation is addressed by a virtual source path of
// the form "<dbPath>#<conversationID>". sequence_id is monotonic and
// unique per conversation (never reused across generations), so it maps
// directly to the AgentsView message Ordinal.

// Shelley llm_data content block type tags. Upstream these are the
// llm.ContentType iota constants; the enum has no JSON marshaler, so
// they serialize as bare integers. Note the values start at 2, not 0:
// ContentType shares its const block with MessageRole (User=0,
// Assistant=1) and iota does not reset between the two type groups.
// These values are verified against real shelley.db data.
const (
	shelleyContentText                = 2
	shelleyContentThinking            = 3
	shelleyContentRedactedThinking    = 4
	shelleyContentToolUse             = 5
	shelleyContentToolResult          = 6
	shelleyContentServerToolUse       = 7
	shelleyContentWebSearchToolResult = 8
	shelleyContentWebSearchResult     = 9
)

// Shelley message-table row types. Other types (system, error,
// gitinfo) are handled by the default branch in decodeShelleyMessage.
const (
	shelleyTypeUser  = "user"
	shelleyTypeAgent = "agent"
	shelleyTypeTool  = "tool"
)

// shelleyLLMMessage mirrors the serialized llm.Message stored in the
// messages.llm_data column. Field names are PascalCase to match the
// upstream Go struct's default JSON encoding.
type shelleyLLMMessage struct {
	Role    int              `json:"Role"`
	Content []shelleyContent `json:"Content"`
}

// shelleyContent mirrors the serialized llm.Content block.
type shelleyContent struct {
	ID         jsonutil.StrictString `json:"ID"`
	Type       int                   `json:"Type"`
	Text       string                `json:"Text"`
	Thinking   string                `json:"Thinking"`
	ToolName   string                `json:"ToolName"`
	ToolInput  jsontext.Value        `json:"ToolInput"`
	ToolUseID  jsonutil.StrictString `json:"ToolUseID"`
	ToolError  bool                  `json:"ToolError"`
	ToolResult []shelleyContent      `json:"ToolResult"`
	Title      string                `json:"Title"`
	URL        string                `json:"URL"`
}

// shelleyUsage mirrors the serialized llm.Usage stored in
// messages.usage_data. The token keys are already the AgentsView
// canonical Anthropic names, so the raw blob is stored verbatim for
// cost pricing. jsontext.Value preserves string- or float-encoded counts.
type shelleyUsage struct {
	InputTokens              jsontext.Value `json:"input_tokens"`
	CacheCreationInputTokens jsontext.Value `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     jsontext.Value `json:"cache_read_input_tokens"`
	OutputTokens             jsontext.Value `json:"output_tokens"`
	CostUSD                  jsontext.Value `json:"cost_usd"`
	Model                    string         `json:"model"`
}

// ShelleyVirtualPath gives each conversation in the shared Shelley DB a
// stable source identity for the AgentsView archive.
func ShelleyVirtualPath(dbPath, conversationID string) string {
	return dbPath + "#" + conversationID
}

// ShelleyConversationExists reports whether the Shelley DB has a
// conversation row with the given ID.
func ShelleyConversationExists(ctx context.Context, dbPath, conversationID string) bool {
	if dbPath == "" || conversationID == "" || !parser.IsRegularFile(dbPath) {
		return false
	}
	conn, err := openShelleyDB(dbPath)
	if err != nil {
		return false
	}
	defer conn.Close()

	var found int
	err = conn.QueryRowContext(ctx,
		`SELECT 1 FROM conversations WHERE conversation_id = ? LIMIT 1`,
		conversationID,
	).Scan(&found)
	return err == nil
}

// ShelleyConversationMeta holds per-conversation state used by the sync
// engine for per-session skip detection.
type ShelleyConversationMeta struct {
	RawID       string
	VirtualPath string
	// FileMtime is the conversation's updated_at as a nanosecond
	// timestamp. It stays a real (whole-second) timestamp so no
	// change-detection query ever sees a Shelley row as "future";
	// see shelleyChangeMtime.
	FileMtime int64
	// Fingerprint is a digest over every parser-observed conversation and
	// message field. It is stored in file_hash and compared in the sync
	// skip to catch same-second changes FileMtime's second precision
	// cannot; see shelleyDigestConversation and shelleyDigestMessage.
	Fingerprint string
}

// Shelley change detection uses two per-conversation signals, because
// Shelley's updated_at is only whole-second precision (it writes it as
// SQLite CURRENT_TIMESTAMP) and so cannot, on its own, distinguish two
// writes in the same wall-clock second:
//
//   - File.Mtime / ShelleyConversationMeta.FileMtime is the conversation's
//     updated_at as a real nanosecond timestamp. The sync skip compares it
//     for equality, but it must also stay a true timestamp: a synthetic
//     future value would inflate the trigger-maintained sync_marker and
//     make the row a perpetual replica push candidate (the mirror window
//     is unbounded above), and the parse-diff engine's bounded
//     ListSessionsModifiedBetween would treat it as future.
//   - Fingerprint, a digest stored in file_hash, distinguishes any
//     same-second parser-visible change the timestamp cannot: metadata
//     edits, appends, in-place rewrites, and even length-preserving edits
//     (the digest length-frames each field). The skip re-parses whenever
//     it differs.
//
// Computing the digest means reading message payloads, which the cheaper
// siblings (Zed, Kiro) avoid because their sub-second / millisecond
// updated_at already distinguishes same-second writes. Shelley's
// second-precision timestamp does not, so the content read is the price of
// not silently skipping a rewrite.
//
// shelleyDigestConversation and shelleyDigestMessage fold every
// parser-observed Shelley field into a running FNV-1a hash. Each field is
// length-framed so equal total byte counts cannot collide by moving bytes
// between fields. Callers must feed messages in sequence_id order so the
// parse, skip, and source-mtime paths agree.
func shelleyDigestConversation(h hash.Hash64, conv shelleyConversationRow) {
	shelleyDigestFields(
		h,
		"conversation",
		conv.conversationID,
		conv.slug,
		strconv.FormatBool(conv.userInitiated),
		conv.createdAt,
		conv.updatedAt,
		conv.cwd,
		conv.parentConversationID,
		conv.model,
	)
}

func shelleyDigestMessage(h hash.Hash64, r shelleyMessageRow) {
	shelleyDigestFields(
		h,
		"message",
		strconv.FormatInt(r.sequenceID, 10),
		r.msgType,
		r.llmData,
		r.userData,
		r.usageData,
		r.createdAt,
	)
}

func shelleyDigestFields(h hash.Hash64, fields ...string) {
	var n [8]byte
	for _, s := range fields {
		binary.LittleEndian.PutUint64(n[:], uint64(len(s)))
		_, _ = h.Write(n[:])
		_, _ = h.Write([]byte(s))
	}
}

// shelleyFingerprint renders a content-digest hash as the stable string
// stored in file_hash and compared by the sync skip.
func shelleyFingerprint(h hash.Hash64) string {
	return strconv.FormatUint(h.Sum64(), 16)
}

// ListShelleyConversationMetas returns the skip state for every
// conversation: its updated_at timestamp (FileMtime) and parser-visible
// digest (Fingerprint). It scans message payloads ordered by conversation
// and sequence_id, hashing each conversation's rows the same way the parse
// loop does, so the meta digest and the stored file_hash match for
// unchanged conversations. It shares the caller's open connection.
func ListShelleyConversationMetas(
	ctx context.Context, conn *sql.DB, dbPath string,
) ([]ShelleyConversationMeta, error) {
	var metas []ShelleyConversationMeta
	err := ForEachShelleyConversationMeta(ctx, conn, dbPath, func(meta ShelleyConversationMeta) error {
		metas = append(metas, meta)
		return nil
	})
	return metas, err
}

func ForEachShelleyConversationMeta(
	ctx context.Context, conn *sql.DB, dbPath string,
	yield func(ShelleyConversationMeta) error,
) error {
	return forEachShelleyConversationMetaQuery(ctx, conn, dbPath, "", nil, yield)
}

// ShelleyConversationMetaByID reads only one conversation's metadata. It is
// used by per-member fingerprinting so an exact rehydrate never scans or
// materializes the rest of the archive.
func ShelleyConversationMetaByID(
	ctx context.Context, conn *sql.DB, dbPath, conversationID string,
) (ShelleyConversationMeta, bool, error) {
	var meta ShelleyConversationMeta
	found := false
	err := forEachShelleyConversationMetaQuery(
		ctx, conn, dbPath, " WHERE c.conversation_id = ?", []any{conversationID},
		func(candidate ShelleyConversationMeta) error {
			meta, found = candidate, true
			return nil
		},
	)
	return meta, found, err
}

func forEachShelleyConversationMetaQuery(
	ctx context.Context, conn *sql.DB, dbPath, where string, args []any,
	yield func(ShelleyConversationMeta) error,
) error {
	query := `SELECT c.conversation_id, COALESCE(c.slug, ''),
		        COALESCE(c.user_initiated, 1),
		        COALESCE(c.created_at, ''), COALESCE(c.updated_at, ''),
		        COALESCE(c.cwd, ''), COALESCE(c.parent_conversation_id, ''),
		        COALESCE(c.model, ''),
		        COALESCE(m.sequence_id, 0), COALESCE(m.type, ''),
		        COALESCE(m.llm_data, ''), COALESCE(m.user_data, ''),
		        COALESCE(m.usage_data, ''), COALESCE(m.created_at, '')
		   FROM conversations c
		   JOIN messages m ON m.conversation_id = c.conversation_id
		` + where + `
		  ORDER BY c.conversation_id, m.sequence_id`
	rows, err := conn.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("listing shelley conversations: %w", err)
	}
	defer rows.Close()

	var (
		curID string
		conv  shelleyConversationRow
	)
	h := fnv.New64a()
	flush := func() error {
		// curID is "" before the first row; IsValidSessionID rejects it.
		if !parser.IsValidSessionID(curID) {
			return nil
		}
		parser.ObserveStreamingDiscoveryBuffer(ctx, 1)
		return yield(ShelleyConversationMeta{
			RawID:       curID,
			VirtualPath: ShelleyVirtualPath(dbPath, curID),
			FileMtime:   parser.ParseTimestamp(conv.updatedAt).UnixNano(),
			Fingerprint: shelleyFingerprint(h),
		})
	}
	for rows.Next() {
		var rowConv shelleyConversationRow
		var msg shelleyMessageRow
		var userInitiated int64
		if err := rows.Scan(
			&rowConv.conversationID, &rowConv.slug,
			&userInitiated, &rowConv.createdAt,
			&rowConv.updatedAt, &rowConv.cwd,
			&rowConv.parentConversationID, &rowConv.model,
			&msg.sequenceID, &msg.msgType, &msg.llmData,
			&msg.userData, &msg.usageData, &msg.createdAt,
		); err != nil {
			return fmt.Errorf("scanning shelley conversation meta: %w", err)
		}
		rowConv.userInitiated = userInitiated != 0
		if rowConv.conversationID != curID {
			if err := flush(); err != nil {
				return err
			}
			curID, conv, h = rowConv.conversationID, rowConv, fnv.New64a()
			shelleyDigestConversation(h, conv)
		}
		shelleyDigestMessage(h, msg)
	}
	if err := flush(); err != nil {
		return err
	}
	return rows.Err()
}

// ShelleySourceMtime resolves the per-conversation change signal for a
// virtual Shelley source path. Used by the live watcher, which compares it
// for inequality and treats a zero/error result as "source gone". It
// returns the conversation's updated_at plus a sub-second term derived
// from the parser-visible digest, so the watcher reacts to same-second
// edits.
// This value is watcher-only and never written to file_mtime or
// range-filtered, so the sub-second term is harmless here.
func ShelleySourceMtime(ctx context.Context, path string) (int64, error) {
	dbPath, conversationID, ok := parseShelleyVirtualPath(path)
	if !ok {
		return 0, fmt.Errorf("not a shelley virtual path: %s", path)
	}
	conn, err := openShelleyDB(dbPath)
	if err != nil {
		return 0, err
	}
	defer conn.Close()

	conv, err := loadShelleyConversation(ctx, conn, conversationID)
	if err != nil {
		return 0, fmt.Errorf(
			"loading shelley conversation mtime %s: %w",
			conversationID, err,
		)
	}

	rows, err := conn.QueryContext(ctx,
		`SELECT COALESCE(sequence_id, 0), COALESCE(type, ''),
		        COALESCE(llm_data, ''), COALESCE(user_data, ''),
		        COALESCE(usage_data, ''), COALESCE(created_at, '')
		   FROM messages WHERE conversation_id = ?
		  ORDER BY sequence_id`,
		conversationID,
	)
	if err != nil {
		return 0, fmt.Errorf(
			"loading shelley messages %s: %w", conversationID, err,
		)
	}
	defer rows.Close()
	h := fnv.New64a()
	shelleyDigestConversation(h, conv)
	for rows.Next() {
		var r shelleyMessageRow
		if err := rows.Scan(
			&r.sequenceID, &r.msgType, &r.llmData,
			&r.userData, &r.usageData, &r.createdAt,
		); err != nil {
			return 0, fmt.Errorf("scanning shelley message: %w", err)
		}
		shelleyDigestMessage(h, r)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	return parser.ParseTimestamp(conv.updatedAt).UnixNano() +
		int64(h.Sum64()%1_000_000_000), nil
}

// OpenShelleyDB opens the Shelley shelley.db file read-only. Callers are
// responsible for calling Close on the returned *sql.DB.
func OpenShelleyDB(dbPath string) (*sql.DB, error) {
	return openShelleyDB(dbPath)
}

func openShelleyDB(dbPath string) (*sql.DB, error) {
	db, err := parser.OpenSQLite(dbPath, parser.SqliteReadOptions{BusyTimeoutMS: 3000})
	if err != nil {
		return nil, fmt.Errorf("opening shelley db %s: %w", dbPath, err)
	}
	return db, nil
}

// parseShelleyConversationFromDB parses one conversation using an
// already-open connection. Callers parsing multiple conversations should
// open the DB once and call this in a loop.
func parseShelleyConversationFromDB(ctx context.Context,
	conn *sql.DB, dbPath, rawID, machine string, dbInfo os.FileInfo,
) (*parser.ParseResult, error) {
	conv, err := loadShelleyConversation(ctx, conn, rawID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	messages, fingerprint, malformed, err := loadShelleyMessages(ctx, conn, conv)
	if err != nil {
		return nil, err
	}
	result, ok := buildShelleyParseResult(
		ctx, conv, messages, fingerprint, dbPath, dbInfo, machine,
	)
	if !ok {
		return nil, nil
	}
	result.Session.MalformedLines = malformed
	return &result, nil
}

type shelleyConversationRow struct {
	conversationID       string
	slug                 string
	userInitiated        bool
	createdAt            string
	updatedAt            string
	cwd                  string
	parentConversationID string
	model                string
}

func loadShelleyConversation(ctx context.Context,
	conn *sql.DB, conversationID string,
) (shelleyConversationRow, error) {
	row := shelleyConversationRow{conversationID: conversationID}
	var userInitiated int64
	err := conn.QueryRowContext(ctx,
		`SELECT COALESCE(slug, ''), COALESCE(user_initiated, 1),
		        COALESCE(created_at, ''), COALESCE(updated_at, ''),
		        COALESCE(cwd, ''), COALESCE(parent_conversation_id, ''),
		        COALESCE(model, '')
		   FROM conversations
		  WHERE conversation_id = ?`,
		conversationID,
	).Scan(
		&row.slug, &userInitiated, &row.createdAt, &row.updatedAt,
		&row.cwd, &row.parentConversationID, &row.model,
	)
	if err != nil {
		return shelleyConversationRow{}, err
	}
	row.userInitiated = userInitiated != 0
	return row, nil
}

type shelleyMessageRow struct {
	sequenceID int64
	msgType    string
	llmData    string
	userData   string
	usageData  string
	createdAt  string
}

// loadShelleyMessages also returns how many rows carried data that did not
// decode, so the session reports the content or usage it could not read.
func loadShelleyMessages(ctx context.Context,
	conn *sql.DB, conv shelleyConversationRow,
) ([]parser.ParsedMessage, string, int, error) {
	// All generations are included, ordered by sequence_id. A generation
	// bump is a context-reset/compaction boundary within the conversation
	// (e.g. distillation); older-generation rows remain as real history
	// and must not be hidden. sequence_id is unique per conversation
	// across generations, so it is a safe Ordinal.
	rows, err := conn.QueryContext(ctx,
		`SELECT COALESCE(sequence_id, 0), COALESCE(type, ''),
		        COALESCE(llm_data, ''), COALESCE(user_data, ''),
		        COALESCE(usage_data, ''), COALESCE(created_at, '')
		   FROM messages
		  WHERE conversation_id = ?
		  ORDER BY sequence_id ASC`,
		conv.conversationID,
	)
	if err != nil {
		return nil, "", 0, fmt.Errorf(
			"listing shelley messages for %s: %w", conv.conversationID, err,
		)
	}
	defer rows.Close()

	var messages []parser.ParsedMessage
	malformed := 0
	h := fnv.New64a()
	shelleyDigestConversation(h, conv)
	for rows.Next() {
		var r shelleyMessageRow
		if err := rows.Scan(
			&r.sequenceID, &r.msgType, &r.llmData,
			&r.userData, &r.usageData, &r.createdAt,
		); err != nil {
			return nil, "", 0, fmt.Errorf("scanning shelley message: %w", err)
		}
		// Digest every parser-observed row field (even for rows
		// decodeShelleyMessage drops) in sequence_id order, exactly as
		// ListShelleyConversationMetas does, so the stored fingerprint
		// matches the meta skip query; a mismatch would re-parse forever.
		shelleyDigestMessage(h, r)
		msg, ok, rowMalformed, err := decodeShelleyMessage(r, conv.model)
		if err != nil {
			return nil, "", 0, fmt.Errorf("decoding shelley message %d for %s: %w", r.sequenceID, conv.conversationID, err)
		}
		if rowMalformed {
			malformed++
		}
		if ok {
			messages = append(messages, msg)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, "", 0, err
	}
	return messages, shelleyFingerprint(h), malformed, nil
}

// decodeShelleyMessage reports malformed when the row's llm_data or
// usage_data, or the user_data it falls back to, does not decode. The row may
// still yield a message from its other fields, except when strict identifier
// decoding fails (jsonutil.ErrInvalidStrictString), which is returned as an
// error so container sync can preserve the archived conversation.
func decodeShelleyMessage(
	r shelleyMessageRow, convModel string,
) (msg parser.ParsedMessage, ok bool, malformed bool, err error) {
	var role parser.RoleType
	isSystem := false
	switch r.msgType {
	case shelleyTypeAgent:
		role = parser.RoleAssistant
	case shelleyTypeUser, shelleyTypeTool:
		role = parser.RoleUser
	default:
		// system, error, gitinfo, and any future bookkeeping types.
		role = parser.RoleUser
		isSystem = true
	}

	var (
		textParts     []string
		thinkingParts []string
		toolCalls     []parser.ParsedToolCall
		toolResults   []parser.ParsedToolResult
	)

	if r.llmData != "" {
		var llm shelleyLLMMessage
		if err := jsonutil.Unmarshal([]byte(r.llmData), &llm); err != nil {
			if errors.Is(err, jsonutil.ErrInvalidStrictString) {
				return parser.ParsedMessage{}, false, true, err
			}
			malformed = true
		} else {
			for _, c := range llm.Content {
				switch c.Type {
				case shelleyContentText:
					if c.Text != "" {
						textParts = append(textParts, c.Text)
					}
				case shelleyContentThinking:
					if c.Thinking != "" {
						thinkingParts = append(thinkingParts, c.Thinking)
					}
				case shelleyContentRedactedThinking:
					thinkingParts = append(thinkingParts, "[redacted thinking]")
				case shelleyContentToolUse, shelleyContentServerToolUse:
					if c.ToolName != "" {
						toolCalls = append(toolCalls, parser.ParsedToolCall{
							ToolUseID: string(c.ID),
							ToolName:  c.ToolName,
							Category:  parser.NormalizeToolCategory(c.ToolName),
							InputJSON: shelleyToolInput(c.ToolInput),
						})
					}
				case shelleyContentToolResult, shelleyContentWebSearchToolResult:
					text := shelleyToolResultText(c.ToolResult)
					toolResults = append(toolResults, parser.ParsedToolResult{
						ToolUseID:     string(c.ToolUseID),
						ContentRaw:    stringutil.QuoteJSON(text),
						ContentLength: len(text),
					})
				case shelleyContentWebSearchResult:
					if label := strings.TrimSpace(c.Title + " " + c.URL); label != "" {
						textParts = append(textParts, label)
					}
				}
			}
		}
	}

	content := strings.TrimSpace(strings.Join(textParts, ""))
	thinking := strings.TrimSpace(strings.Join(thinkingParts, "\n"))

	// User-typed text may live only in user_data for some message types.
	if content == "" && len(toolCalls) == 0 && len(toolResults) == 0 {
		content = shelleyUserDataText(r.userData)
		if r.userData != "" && !jsonutil.IsValid([]byte(r.userData)) {
			malformed = true
		}
	}

	msg = parser.ParsedMessage{
		Ordinal:       int(r.sequenceID),
		Role:          role,
		Content:       content,
		ThinkingText:  thinking,
		HasThinking:   thinking != "",
		HasToolUse:    len(toolCalls) > 0,
		IsSystem:      isSystem,
		ContentLength: len(content),
		ToolCalls:     toolCalls,
		ToolResults:   toolResults,
		Timestamp:     parser.ParseTimestamp(r.createdAt),
	}

	// Apply usage for any row that carries it, not just agent rows:
	// Shelley records token usage on errored assistant turns too (stored
	// as type="error"), and applyShelleyUsage no-ops on the all-zero
	// usage blobs Shelley writes for user/tool messages.
	if r.usageData != "" {
		if err := applyShelleyUsage(&msg, r.usageData, convModel); err != nil {
			if errors.Is(err, jsonutil.ErrInvalidStrictString) {
				return parser.ParsedMessage{}, false, true, err
			}
			malformed = true
		}
	}
	if content == "" && thinking == "" &&
		len(toolCalls) == 0 && len(toolResults) == 0 {
		if _, charged := msg.RecordedCost(); !msg.HasContextTokens &&
			!msg.HasOutputTokens && !charged {
			return parser.ParsedMessage{}, false, malformed, nil
		}
		msg.IsSystem = true
	}
	return msg, true, malformed, nil
}

// shelleyToolInput returns the raw tool input JSON, normalizing the
// absent/null cases to an empty string.
func shelleyToolInput(raw jsontext.Value) string {
	s := jsonutil.SanitizeRawJSON(raw)
	if s == "" || s == "null" {
		return ""
	}
	return s
}

// shelleyToolResultText flattens the nested tool_result content blocks
// into a single string that DecodeContent can later decode via its
// string branch. Blocks are joined with newlines so multiple results
// (notably web_search_result lists) stay readable instead of running
// together.
func shelleyToolResultText(blocks []shelleyContent) string {
	var parts []string
	for _, b := range blocks {
		switch {
		case b.Text != "":
			parts = append(parts, b.Text)
		case len(b.ToolResult) > 0:
			if nested := shelleyToolResultText(b.ToolResult); nested != "" {
				parts = append(parts, nested)
			}
		case b.Title != "" || b.URL != "":
			// web_search_result blocks (inside a web_search_tool_result)
			// carry their payload in Title/URL rather than Text. Without
			// this branch the whole result would be stored empty and the
			// carrier message could be dropped.
			if label := strings.TrimSpace(b.Title + " " + b.URL); label != "" {
				parts = append(parts, label)
			}
		}
	}
	return strings.Join(parts, "\n")
}

// shelleyUserDataText best-effort extracts displayable text from a
// message's user_data JSON. user_data is UI-display data whose shape
// varies by message type, so this only recovers obvious text fields.
func shelleyUserDataText(userData string) string {
	if userData == "" {
		return ""
	}
	var raw any
	if err := jsonutil.Unmarshal([]byte(userData), &raw); err != nil {
		return ""
	}
	switch v := raw.(type) {
	case string:
		return strings.TrimSpace(v)
	case map[string]any:
		for _, key := range []string{"text", "content", "prompt", "message"} {
			if s, ok := v[key].(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

// applyShelleyUsage returns the decode error when usageData does not fit the
// usage shape, so the caller can count the row as malformed.
func applyShelleyUsage(msg *parser.ParsedMessage, usageData, convModel string) error {
	var u shelleyUsage
	if err := jsonutil.Unmarshal([]byte(usageData), &u); err != nil {
		return err
	}
	context := shelleyTokenCount(u.InputTokens) +
		shelleyTokenCount(u.CacheCreationInputTokens) +
		shelleyTokenCount(u.CacheReadInputTokens)
	output := shelleyTokenCount(u.OutputTokens)

	// cost_usd is the exe.dev gateway's Exedev-Gateway-Cost header, or 0
	// when the header was missing. It is kept as a recorded cost, which
	// prices the message only when the catalog has no rate for its model.
	cost, hasCost := parser.RecordedCostDollars(gjson.ParseBytes(u.CostUSD))

	// Shelley writes an all-zero usage blob on user/tool rows; skip those
	// so they do not produce spurious token-presence flags or empty
	// token_usage rows in the cost UNION. A charged row without token
	// counts still keeps its cost.
	if context == 0 && output == 0 && (!hasCost || cost.Microdollars == 0) {
		return nil
	}

	// The usage_data keys are already the AgentsView canonical names, so
	// the raw blob is stored verbatim for catalog cost pricing.
	msg.TokenUsage = jsontext.Value(usageData)
	if hasCost {
		msg.SetRecordedCost(cost)
	}
	msg.ContextTokens = context
	msg.OutputTokens = output
	msg.HasContextTokens = context > 0
	msg.HasOutputTokens = output > 0
	msg.TokenPresenceKnown = true

	model := strings.TrimSpace(u.Model)
	if model == "" {
		model = strings.TrimSpace(convModel)
	}
	if model != "" {
		msg.Model = model
	}
	return nil
}

// shelleyTokenCount tolerantly decodes a token count, mapping
// empty/garbage/negative values to 0 and bounding implausibly large
// values so a single corrupt count cannot poison aggregate totals.
func shelleyTokenCount(n jsontext.Value) int {
	if len(n) == 0 {
		return 0
	}
	raw := string(n)
	if n.Kind() == jsontext.KindString {
		if err := jsonutil.Unmarshal(n, &raw); err != nil {
			return 0
		}
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		f, ferr := strconv.ParseFloat(raw, 64)
		if ferr != nil {
			return 0
		}
		v = int64(f)
	}
	const maxPlausible = 1 << 40 // ~1.1e12 tokens; far above any real session
	if v < 0 || v > maxPlausible {
		return 0
	}
	return int(v)
}

func buildShelleyParseResult(
	ctx context.Context,
	conv shelleyConversationRow,
	messages []parser.ParsedMessage,
	fingerprint string,
	dbPath string,
	info os.FileInfo,
	machine string,
) (parser.ParseResult, bool) {
	if len(messages) == 0 {
		return parser.ParseResult{}, false
	}
	hasContent := false
	for _, m := range messages {
		if m.Content != "" || m.HasThinking ||
			m.HasToolUse || len(m.ToolResults) > 0 {
			hasContent = true
			break
		}
	}
	if !hasContent {
		return parser.ParseResult{}, false
	}

	startedAt := parser.ParseTimestamp(conv.createdAt)
	endedAt := parser.ParseTimestamp(conv.updatedAt)
	if startedAt.IsZero() {
		startedAt = messages[0].Timestamp
	}
	if endedAt.IsZero() {
		endedAt = messages[len(messages)-1].Timestamp
	}
	if startedAt.IsZero() {
		startedAt = endedAt
	}
	if endedAt.IsZero() {
		endedAt = startedAt
	}

	cwd := strings.TrimSpace(conv.cwd)
	project := parser.ExtractProjectFromCwdWithBranchContext(ctx, cwd, "")
	if project == "" {
		project = "unknown"
	}

	// Count only genuine user turns: tool-result messages also carry
	// the user role but hold their payload in ToolResults with empty
	// Content, so the Content != "" guard excludes them (matching the
	// Claude parser's FirstMessageAndUserCountContext convention).
	var firstMessage string
	var userCount int
	for _, m := range messages {
		if m.IsSystem || m.Role != parser.RoleUser || m.Content == "" {
			continue
		}
		userCount++
		if firstMessage == "" {
			firstMessage = parser.Truncate(
				strings.ReplaceAll(m.Content, "\n", " "), 300,
			)
		}
	}
	sessionName := strings.TrimSpace(conv.slug)
	if firstMessage == "" {
		firstMessage = parser.Truncate(sessionName, 300)
	}

	sessionID := shelleyIDPrefix + conv.conversationID
	sess := parser.ParsedSession{
		ID:               sessionID,
		Project:          project,
		Machine:          machine,
		Agent:            parser.AgentShelley,
		Cwd:              cwd,
		FirstMessage:     firstMessage,
		SessionName:      sessionName,
		StartedAt:        startedAt,
		EndedAt:          endedAt,
		MessageCount:     len(messages),
		UserMessageCount: userCount,
		File: parser.FileInfo{
			Path:  ShelleyVirtualPath(dbPath, conv.conversationID),
			Size:  info.Size(),
			Mtime: endedAt.UnixNano(),
			Hash:  fingerprint,
		},
	}
	if parent := strings.TrimSpace(conv.parentConversationID); parent != "" {
		sess.ParentSessionID = shelleyIDPrefix + parent
		if conv.userInitiated {
			sess.RelationshipType = parser.RelContinuation
		} else {
			sess.RelationshipType = parser.RelSubagent
		}
	}
	parser.AccumulateMessageTokenUsage(&sess, messages)

	return parser.ParseResult{Session: sess, Messages: messages}, true
}
