// ABOUTME: Parses Hermes Agent JSONL session files into structured session data.
// ABOUTME: Handles Hermes's OpenAI-style message format with session_meta header,
// ABOUTME: user/assistant/tool roles, and function-call tool invocations.
package parser

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/money"
)

const hermesIDPrefix = string(AgentHermes) + ":"

var hermesCronSessionID = regexp.MustCompile(`^cron_([A-Za-z0-9][A-Za-z0-9._-]*)_\d{8}_\d{6}$`)

// hermesCronAncestorsQuery returns every ancestor row reachable from one
// session ID. UNION drops a repeated (id, parent) row, which ends the walk
// on a parent cycle.
const hermesCronAncestorsQuery = `WITH RECURSIVE chain(id, parent) AS (
	SELECT id, COALESCE(parent_session_id, '') FROM sessions WHERE id = ?
	UNION
	SELECT s.id, COALESCE(s.parent_session_id, '')
	FROM chain JOIN sessions s ON s.id = chain.parent
)
SELECT id, parent FROM chain`

type hermesStateSession struct {
	id                  string
	source              string
	model               string
	parentSessionID     string
	startedAt           time.Time
	endedAt             time.Time
	messageCount        int
	inputTokens         int
	outputTokens        int
	cacheReadTokens     int
	cacheWriteTokens    int
	reasoningTokens     int
	estimatedCost       sql.NullFloat64
	actualCost          sql.NullFloat64
	costStatus          string
	costSource          string
	title               string
	cronJob             string
	apiCallCount        int
	modelUsage          []hermesModelUsage
	hasArchivedMessages bool
}

type hermesStateMessage struct {
	id                  int64
	role                string
	content             string
	toolCallID          string
	toolCalls           string
	rawTimestamp        float64
	timestamp           time.Time
	finishReason        string
	reasoning           string
	reasoningContent    string
	reasoningDetails    string
	codexReasoningItems string
	codexMessageItems   string
	active              bool
	compacted           bool
	compressedSummary   bool
	displayOrder        sql.NullInt64
	displayKind         string
	displayMetadata     string
	messageUID          string
	absorbedMessageUIDs string
}

type hermesRemovedIdentity struct {
	id                  int64
	messageUID          string
	absorbedMessageUIDs string
}

func hermesToolInputJSON(tc gjson.Result) string {
	for _, path := range []string{"function.arguments", "arguments", "input"} {
		input := tc.Get(path)
		if !input.Exists() {
			continue
		}
		if input.Type == gjson.String {
			if input.Str == "" {
				continue
			}
			return input.Str
		}
		if input.Raw != "" {
			return input.Raw
		}
	}
	return ""
}

func parseHermesToolCall(tc gjson.Result) (ParsedToolCall, bool) {
	name := tc.Get("function.name").Str
	if name == "" {
		name = tc.Get("name").Str
	}
	if name == "" {
		return ParsedToolCall{}, false
	}

	inputJSON := hermesToolInputJSON(tc)
	toolCall := ParsedToolCall{
		ToolUseID: tc.Get("id").Str,
		ToolName:  name,
		Category:  NormalizeToolCategory(name),
		InputJSON: inputJSON,
	}
	if name == "skill_view" {
		toolCall.SkillName = gjson.Get(inputJSON, "name").Str
	}
	return toolCall, true
}

// parseArchive parses a Hermes root directory. If a state.db is present, it
// uses that database for session metadata and usage while selecting the richest
// available message stream. Without state.db it falls back to the
// transcript-file parser. It owns the archive on-disk shape (state.db plus the
// sessions transcript directory) for the Hermes provider; the package-level
// entrypoint was folded onto the provider.
func (p *hermesProvider) parseArchive(ctx context.Context, root, project, machine string) ([]ParseResult, error) {
	stateDB, sessionsDir, ok := hermesStatePaths(root)
	if !ok {
		return p.parseTranscriptArchive(root, project, machine)
	}

	results, err := p.parseStateDB(ctx,
		stateDB, sessionsDir, project, machine,
	)
	if err == nil {
		return results, nil
	}
	log.Printf(
		"hermes: state db parse failed for %s: %v; falling back to transcripts",
		stateDB, err,
	)
	return p.parseTranscriptArchive(
		sessionsDir, project, machine,
	)
}

func (p *hermesProvider) parseTranscriptArchive(
	root, project, machine string,
) ([]ParseResult, error) {
	var results []ParseResult
	for _, file := range discoverHermesTranscriptFiles(root) {
		fileProject := file.Project
		if project != "" {
			fileProject = project
		}
		sess, msgs, err := p.parseSession(
			file.Path, fileProject, machine,
		)
		if err != nil {
			return nil, err
		}
		if sess != nil {
			results = append(results, ParseResult{
				Session: *sess, Messages: msgs,
			})
		}
	}
	return results, nil
}

// parseSession parses a Hermes Agent session file. It owns the on-disk shape
// (flat JSONL transcripts plus session_*.json snapshots) for the Hermes
// provider; the package-level entrypoint was folded onto the provider.
//
// Hermes stores sessions as flat JSONL files in ~/.hermes/sessions/
// with filenames like 20260403_153620_5a3e2ff1.jsonl.
//
// Line format:
//   - First line: {"role":"session_meta", "tools":[...], "model":"...", "platform":"...", "timestamp":"..."}
//   - User messages: {"role":"user", "content":"...", "timestamp":"..."}
//   - Assistant messages: {"role":"assistant", "content":"...", "reasoning":"...",
//     "finish_reason":"tool_calls|stop", "tool_calls":[...], "timestamp":"..."}
//   - Tool results: {"role":"tool", "content":"...", "tool_call_id":"...", "timestamp":"..."}
func (p *hermesProvider) parseSession(path, project, machine string) (*ParsedSession, []ParsedMessage, error) {
	if strings.HasSuffix(path, ".json") {
		return parseHermesJSONSession(path, project, machine)
	}
	return parseHermesJSONLSession(path, project, machine)
}

// hermesTranscriptParses counts full decodes of a Hermes transcript file
// (JSON or JSONL), the expensive step fingerprinting must not pay for a
// sibling it hasn't confirmed changed. HermesTranscriptParses exposes it so
// tests can assert that count stays flat as sibling count grows.
var hermesTranscriptParses atomic.Int64

// HermesTranscriptParses returns how many Hermes transcript files have
// been fully decoded (JSON or JSONL) since process start.
func HermesTranscriptParses() int64 { return hermesTranscriptParses.Load() }

// parseHermesJSONLSession parses a Hermes Agent JSONL session file.
func parseHermesJSONLSession(path, project, machine string) (*ParsedSession, []ParsedMessage, error) {
	hermesTranscriptParses.Add(1)
	info, err := os.Stat(path)
	if err != nil {
		return nil, nil, fmt.Errorf("stat %s: %w", path, err)
	}

	f, err := os.Open(path)
	if err != nil {
		return nil, nil, fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()

	lr := newLineReader(f, maxLineSize)
	defer releaseLineReader(lr)

	var (
		messages        []ParsedMessage
		startedAt       time.Time
		endedAt         time.Time
		ordinal         int
		realUserCount   int
		firstMsg        string
		sessionPlatform string
	)

	// Extract session ID from filename: 20260403_153620_5a3e2ff1.jsonl -> 20260403_153620_5a3e2ff1
	sessionID := HermesSessionID(filepath.Base(path))

	for {
		line, ok := lr.next()
		if !ok {
			break
		}
		if !gjson.Valid(line) {
			continue
		}

		role := gjson.Get(line, "role").Str
		ts := parseHermesTimestamp(gjson.Get(line, "timestamp").Str)

		if !ts.IsZero() {
			if startedAt.IsZero() || ts.Before(startedAt) {
				startedAt = ts
			}
			if ts.After(endedAt) {
				endedAt = ts
			}
		}

		switch role {
		case "session_meta":
			// Extract model and platform from session header.
			sessionPlatform = gjson.Get(line, "platform").Str
			continue

		case "user":
			content := gjson.Get(line, "content").Str
			content = strings.TrimSpace(content)
			if content == "" {
				continue
			}

			// Strip skill injection prefixes for cleaner display.
			displayContent, skills := parseHermesSkillPrefix(content)
			isCompact := isHermesCompactBoundary(displayContent)

			if firstMsg == "" && displayContent != "" && !isCompact {
				firstMsg = truncate(
					strings.ReplaceAll(displayContent, "\n", " "),
					300,
				)
			}

			messages = append(messages, ParsedMessage{
				Ordinal:           ordinal,
				Role:              RoleUser,
				Content:           displayContent,
				DirectSkills:      skills,
				Timestamp:         ts,
				ContentLength:     len(content),
				IsSystem:          isCompact,
				SourceType:        sourceTypeIf(isCompact, "system"),
				SourceSubtype:     sourceTypeIf(isCompact, "compact_boundary"),
				IsCompactBoundary: isCompact,
			})
			ordinal++
			if !isCompact {
				realUserCount++
			}

		case "assistant":
			content := gjson.Get(line, "content").Str
			content = strings.TrimSpace(content)
			reasoning := gjson.Get(line, "reasoning").Str
			hasThinking := reasoning != ""

			// Extract tool calls from the assistant message.
			var toolCalls []ParsedToolCall
			tcArray := gjson.Get(line, "tool_calls")
			if tcArray.IsArray() {
				tcArray.ForEach(func(_, tc gjson.Result) bool {
					if toolCall, ok := parseHermesToolCall(tc); ok {
						toolCalls = append(toolCalls, toolCall)
					}
					return true
				})
			}
			hasToolUse := len(toolCalls) > 0

			// Build display content: include reasoning if present.
			displayContent := content
			if hasThinking && content == "" {
				// Assistant message with only reasoning and tool calls.
				displayContent = ""
			}
			if hasThinking {
				displayContent = "[Thinking]\n" + reasoning + "\n[/Thinking]\n" + displayContent
			}

			if displayContent == "" && len(toolCalls) == 0 {
				continue
			}

			messages = append(messages, ParsedMessage{
				Ordinal:       ordinal,
				Role:          RoleAssistant,
				Content:       displayContent,
				Timestamp:     ts,
				HasThinking:   hasThinking,
				HasToolUse:    hasToolUse,
				ContentLength: len(content) + len(reasoning),
				ToolCalls:     toolCalls,
			})
			ordinal++

		case "tool":
			// Tool results in Hermes are separate messages with
			// tool_call_id linking back to the assistant's tool call.
			toolCallID := gjson.Get(line, "tool_call_id").Str
			if toolCallID == "" {
				continue
			}
			content := gjson.Get(line, "content").Str
			contentLen := len(content)

			// Preserve tool output as JSON-quoted string so
			// pairToolResults / DecodeContent can surface it in the UI.
			quoted, _ := json.Marshal(content)

			messages = append(messages, ParsedMessage{
				Ordinal:       ordinal,
				Role:          RoleUser,
				Content:       "",
				Timestamp:     ts,
				ContentLength: contentLen,
				ToolResults: []ParsedToolResult{{
					ToolUseID:     toolCallID,
					ContentRaw:    string(quoted),
					ContentLength: contentLen,
				}},
			})
			ordinal++
		}
	}

	if err := lr.Err(); err != nil {
		return nil, nil, fmt.Errorf("reading %s: %w", path, err)
	}

	if len(messages) == 0 {
		return nil, nil, nil
	}

	fullID := "hermes:" + sessionID

	// Derive project from the session platform or default.
	projectSynthesized := false
	if project == "" {
		if sessionPlatform != "" {
			project = "hermes-" + sessionPlatform
		} else {
			project = "hermes"
		}
		projectSynthesized = true
	}

	sess := &ParsedSession{
		MalformedLines:             lr.SkippedLines(),
		ID:                         fullID,
		Project:                    project,
		projectSynthesizedByHermes: projectSynthesized,
		Machine:                    machine,
		Agent:                      AgentHermes,
		FirstMessage:               firstMsg,
		StartedAt:                  startedAt,
		EndedAt:                    endedAt,
		MessageCount:               len(messages),
		UserMessageCount:           realUserCount,
		File: FileInfo{
			Path:  path,
			Size:  info.Size(),
			Mtime: info.ModTime().UnixNano(),
		},
	}

	setHermesCronGroup(sess, sessionPlatform, hermesCronRunJob(sessionID))
	return sess, messages, nil
}

// parseHermesJSONSession parses a Hermes CLI-format JSON session file.
func parseHermesJSONSession(path, project, machine string) (*ParsedSession, []ParsedMessage, error) {
	hermesTranscriptParses.Add(1)
	info, err := os.Stat(path)
	if err != nil {
		return nil, nil, fmt.Errorf("stat %s: %w", path, err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, fmt.Errorf("read %s: %w", path, err)
	}

	root := gjson.ParseBytes(data)
	if !root.IsObject() {
		return nil, nil, fmt.Errorf("invalid JSON in %s", path)
	}

	sessionID := HermesSessionID(filepath.Base(path))
	sessionPlatform := root.Get("platform").Str
	startedAt := parseHermesTimestamp(root.Get("session_start").Str)
	endedAt := parseHermesTimestamp(root.Get("last_updated").Str)

	var (
		messages      []ParsedMessage
		ordinal       int
		realUserCount int
		firstMsg      string
	)

	root.Get("messages").ForEach(func(_, msg gjson.Result) bool {
		role := msg.Get("role").Str
		// Extract per-message timestamp when available.
		msgTS := parseHermesTimestamp(msg.Get("timestamp").Str)

		// Reconcile per-message timestamps with session bounds so
		// StartedAt/EndedAt stay correct even if envelope fields
		// are missing or stale.
		if !msgTS.IsZero() {
			if startedAt.IsZero() || msgTS.Before(startedAt) {
				startedAt = msgTS
			}
			if msgTS.After(endedAt) {
				endedAt = msgTS
			}
		}

		switch role {
		case "user":
			content := strings.TrimSpace(msg.Get("content").Str)
			if content == "" {
				return true
			}

			displayContent, skills := parseHermesSkillPrefix(content)
			isCompact := isHermesCompactBoundary(displayContent)

			if firstMsg == "" && displayContent != "" && !isCompact {
				firstMsg = truncate(
					strings.ReplaceAll(displayContent, "\n", " "),
					300,
				)
			}

			messages = append(messages, ParsedMessage{
				Ordinal:           ordinal,
				Role:              RoleUser,
				Content:           displayContent,
				DirectSkills:      skills,
				Timestamp:         msgTS,
				ContentLength:     len(content),
				IsSystem:          isCompact,
				SourceType:        sourceTypeIf(isCompact, "system"),
				SourceSubtype:     sourceTypeIf(isCompact, "compact_boundary"),
				IsCompactBoundary: isCompact,
			})
			ordinal++
			if !isCompact {
				realUserCount++
			}

		case "assistant":
			content := strings.TrimSpace(msg.Get("content").Str)
			reasoning := msg.Get("reasoning").Str
			if reasoning == "" {
				reasoning = msg.Get("reasoning_details").Str
			}
			hasThinking := reasoning != ""

			var toolCalls []ParsedToolCall
			tcArray := msg.Get("tool_calls")
			if tcArray.IsArray() {
				tcArray.ForEach(func(_, tc gjson.Result) bool {
					if toolCall, ok := parseHermesToolCall(tc); ok {
						toolCalls = append(toolCalls, toolCall)
					}
					return true
				})
			}
			hasToolUse := len(toolCalls) > 0

			displayContent := content
			if hasThinking && content == "" {
				displayContent = ""
			}
			if hasThinking {
				displayContent = "[Thinking]\n" + reasoning + "\n[/Thinking]\n" + displayContent
			}

			if displayContent == "" && len(toolCalls) == 0 {
				return true
			}

			messages = append(messages, ParsedMessage{
				Ordinal:       ordinal,
				Role:          RoleAssistant,
				Content:       displayContent,
				Timestamp:     msgTS,
				HasThinking:   hasThinking,
				HasToolUse:    hasToolUse,
				ContentLength: len(content) + len(reasoning),
				ToolCalls:     toolCalls,
			})
			ordinal++

		case "tool":
			toolCallID := msg.Get("tool_call_id").Str
			if toolCallID == "" {
				return true
			}
			content := msg.Get("content").Str
			contentLen := len(content)

			// Preserve tool output as JSON-quoted string so
			// pairToolResults / DecodeContent can surface it in the UI.
			quoted, _ := json.Marshal(content)

			messages = append(messages, ParsedMessage{
				Ordinal:       ordinal,
				Role:          RoleUser,
				Content:       "",
				Timestamp:     msgTS,
				ContentLength: contentLen,
				ToolResults: []ParsedToolResult{{
					ToolUseID:     toolCallID,
					ContentRaw:    string(quoted),
					ContentLength: contentLen,
				}},
			})
			ordinal++
		}

		return true
	})

	if len(messages) == 0 {
		return nil, nil, nil
	}

	fullID := "hermes:" + sessionID

	projectSynthesized := false
	if project == "" {
		if sessionPlatform != "" {
			project = "hermes-" + sessionPlatform
		} else {
			project = "hermes"
		}
		projectSynthesized = true
	}

	sess := &ParsedSession{
		ID:                         fullID,
		Project:                    project,
		projectSynthesizedByHermes: projectSynthesized,
		Machine:                    machine,
		Agent:                      AgentHermes,
		FirstMessage:               firstMsg,
		StartedAt:                  startedAt,
		EndedAt:                    endedAt,
		MessageCount:               len(messages),
		UserMessageCount:           realUserCount,
		File: FileInfo{
			Path:  path,
			Size:  info.Size(),
			Mtime: info.ModTime().UnixNano(),
		},
	}

	setHermesCronGroup(sess, sessionPlatform, hermesCronRunJob(sessionID))
	return sess, messages, nil
}

// HermesRootResolvesToStateDB reports whether a configured Hermes/Augure
// Desktop root resolves to a real state.db home, the same way discovery
// does: the root itself can be the state.db file, a directory containing
// it, a not-yet-created "sessions" directory whose sibling state.db
// already exists, or a profiles container (.hermes/profiles) that expands
// to at least one child home resolving to a state.db. A flat os.Stat on
// the configured root alone misses all but the simplest of these cases.
func HermesRootResolvesToStateDB(root string) bool {
	if _, _, ok := hermesStatePaths(root); ok {
		return true
	}
	if !isHermesProfilesContainer(root) {
		return false
	}
	profileRoots, _ := hermesProfileArchiveRoots(root)
	for _, profileRoot := range profileRoots {
		if _, _, ok := hermesStatePaths(profileRoot); ok {
			return true
		}
	}
	return false
}

// HermesStoredPathIsAggregateArchive reports whether path is the bare
// state.db archive path rather than a per-session "state.db#<id>" member
// path or a standalone transcript file. A session synced before the
// per-session rework has its stored FilePath stamped as this bare path,
// since the old whole-archive write stamped it for every session alike.
// A caller resolving one specific session must not treat that stamp as a
// match for the session it's asking about.
func HermesStoredPathIsAggregateArchive(path string) bool {
	if path == "" {
		return false
	}
	// ParseVirtualSourcePathForBase, not the bare ParseVirtualSourcePath:
	// a literal "#" can appear in a real directory name ancestor to
	// state.db (e.g. a profile directory named "profile#one"), which the
	// bare split would misread as a virtual member suffix even though
	// the container part's basename is never "state.db". Requiring the
	// container to actually end in "state.db" is what tells apart a
	// genuine "state.db#<id>" member from an unrelated "#" elsewhere in
	// the path.
	if _, _, ok := ParseVirtualSourcePathForBase(path, "state.db"); ok {
		return false
	}
	return filepath.Base(path) == "state.db"
}

func hermesStatePaths(root string) (stateDB, sessionsDir string, ok bool) {
	if root == "" {
		return "", "", false
	}
	info, err := os.Stat(root)
	if err == nil && !info.IsDir() &&
		filepath.Base(root) == "state.db" {
		dir := filepath.Dir(root)
		return root, filepath.Join(dir, "sessions"), true
	}
	if st := filepath.Join(root, "state.db"); IsRegularFile(st) {
		return st, filepath.Join(root, "sessions"), true
	}
	if filepath.Base(root) == "sessions" {
		parent := filepath.Dir(root)
		st := filepath.Join(parent, "state.db")
		if IsRegularFile(st) {
			return st, root, true
		}
	}
	return "", "", false
}

func (p *hermesProvider) parseStateDB(ctx context.Context,
	stateDB, sessionsDir, project, machine string,
) ([]ParseResult, error) {
	conn, err := openSQLiteReadOnly(stateDB, sqliteReadOptions{})
	if err != nil {
		return nil, fmt.Errorf("open hermes state db: %w", err)
	}
	defer conn.Close()

	sessions, err := readHermesStateSessions(ctx, conn)
	if err != nil {
		return nil, err
	}
	parents := make(map[string]string, len(sessions))
	for _, ss := range sessions {
		parents[ss.id] = ss.parentSessionID
	}
	for i := range sessions {
		if err := resolveHermesStateCronJob(&sessions[i], func(id string) (string, error) { return parents[id], nil }); err != nil {
			return nil, err
		}
	}
	messages, authoritative, err := readHermesStateMessages(ctx, conn)
	if err != nil {
		return nil, err
	}
	archived, err := readHermesArchivedSessions(ctx, conn)
	if err != nil {
		return nil, err
	}

	var results []ParseResult
	seen := make(map[string]struct{}, len(sessions))
	for _, ss := range sessions {
		ss.hasArchivedMessages = archived[ss.id] || authoritative[ss.id]
		res, ok := buildHermesStateResult(
			ss, messages[ss.id], sessionsDir, stateDB, project, machine,
		)
		if ok {
			results = append(results, res)
			seen[ss.id] = struct{}{}
		} else if hermesStateMessagesAuthoritative(ss.hasArchivedMessages, messages[ss.id]) {
			// Keep unfiltered companion transcripts from resurrecting a state.db
			// session whose rows were all hidden or archived.
			seen[ss.id] = struct{}{}
		}
	}
	for _, file := range discoverHermesTranscriptFiles(sessionsDir) {
		rawID := HermesSessionID(filepath.Base(file.Path))
		if _, ok := seen[rawID]; ok {
			continue
		}
		sess, msgs, err := p.parseSession(
			file.Path, file.Project, machine,
		)
		if err != nil {
			return nil, err
		}
		if sess != nil {
			results = append(results, ParseResult{
				Session: *sess, Messages: msgs,
			})
		}
	}
	sort.Slice(results, func(i, j int) bool {
		return results[i].Session.ID < results[j].Session.ID
	})
	return results, nil
}

func readHermesStateSessions(ctx context.Context,
	conn *sql.DB,
) ([]hermesStateSession, error) {
	rows, err := conn.QueryContext(ctx, `
		SELECT id, source, COALESCE(model, ''),
			COALESCE(parent_session_id, ''), started_at,
			COALESCE(ended_at, 0), COALESCE(message_count, 0),
			COALESCE(input_tokens, 0), COALESCE(output_tokens, 0),
			COALESCE(cache_read_tokens, 0),
			COALESCE(cache_write_tokens, 0),
			COALESCE(reasoning_tokens, 0),
			estimated_cost_usd, actual_cost_usd,
			COALESCE(cost_status, ''), COALESCE(cost_source, ''),
			COALESCE(title, ''), COALESCE(api_call_count, 0)
		FROM sessions
		ORDER BY started_at ASC, id ASC`)
	if err != nil {
		return nil, fmt.Errorf("query hermes sessions: %w", err)
	}
	defer rows.Close()

	var out []hermesStateSession
	for rows.Next() {
		var ss hermesStateSession
		var started, ended float64
		if err := rows.Scan(
			&ss.id, &ss.source, &ss.model,
			&ss.parentSessionID, &started, &ended,
			&ss.messageCount, &ss.inputTokens, &ss.outputTokens,
			&ss.cacheReadTokens, &ss.cacheWriteTokens,
			&ss.reasoningTokens, &ss.estimatedCost, &ss.actualCost,
			&ss.costStatus, &ss.costSource, &ss.title,
			&ss.apiCallCount,
		); err != nil {
			return nil, fmt.Errorf("scan hermes session: %w", err)
		}
		ss.startedAt = hermesUnixTime(started)
		ss.endedAt = hermesUnixTime(ended)
		out = append(out, ss)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	usage, err := readHermesModelUsage(ctx, conn, "")
	if err != nil {
		return nil, err
	}
	for i := range out {
		out[i].modelUsage = usage[out[i].id]
	}
	return out, nil
}

func readHermesStateMessages(ctx context.Context,
	conn *sql.DB,
) (map[string][]hermesStateMessage, map[string]bool, error) {
	cols, err := readHermesMessageColumns(ctx, conn)
	if err != nil {
		return nil, nil, err
	}
	rows, err := conn.QueryContext(ctx, hermesStateMessagesQueryString(cols, false))
	if err != nil {
		return nil, nil, fmt.Errorf("query hermes messages: %w", err)
	}
	defer rows.Close()

	raw := make(map[string][]hermesStateMessage)
	for rows.Next() {
		var sid string
		var hm hermesStateMessage
		if err := rows.Scan(
			&sid, &hm.id, &hm.role, &hm.content, &hm.toolCallID,
			&hm.toolCalls, &hm.rawTimestamp, &hm.finishReason,
			&hm.reasoning, &hm.reasoningContent,
			&hm.reasoningDetails, &hm.codexReasoningItems,
			&hm.codexMessageItems, &hm.displayOrder,
			&hm.displayMetadata, &hm.active, &hm.compacted,
			&hm.displayKind, &hm.compressedSummary,
			&hm.messageUID, &hm.absorbedMessageUIDs,
		); err != nil {
			return nil, nil, fmt.Errorf("scan hermes message: %w", err)
		}
		hm.timestamp = hermesUnixTime(hm.rawTimestamp)
		raw[sid] = append(raw[sid], hm)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	rows.Close()

	var removed map[string][]hermesRemovedIdentity
	if cols.tracksRemovedIdentities() {
		removed, err = readHermesRemovedIdentities(ctx, conn, cols)
		if err != nil {
			return nil, nil, err
		}
	}

	out := make(map[string][]hermesStateMessage, len(raw))
	authoritative := make(map[string]bool)
	for sid, msgs := range raw {
		resolved, auth := resolveHermesStateMessages(msgs, removed[sid])
		out[sid] = resolved
		if auth {
			authoritative[sid] = true
		}
	}
	for sid := range removed {
		if len(removed[sid]) > 0 {
			authoritative[sid] = true
		}
	}
	return out, authoritative, nil
}

type hermesMessageColumns struct {
	hasActive             bool
	hasCompacted          bool
	hasDisplayOrder       bool
	hasDisplayMetadata    bool
	hasDisplayKind        bool
	hasCompressedSummary  bool
	hasMessageUID         bool
	hasAbsorbedMessageUID bool
}

// visibleWhereClause returns the SQL visibility filter for Hermes state.db
// messages. Upstream Hermes (messages.py archive_and_compact and _schema_ddl.py
// idx_messages_display_page) marks summarized pre-compaction turns active=0,
// compacted=1 (still displayed and searchable via active = 1 OR compacted = 1)
// and rolled-back or superseded copies active=0, compacted=0.
func (c hermesMessageColumns) visibleWhereClause() string {
	if !c.hasActive {
		return ""
	}
	if c.hasCompacted {
		return "(COALESCE(active, 1) = 1 OR COALESCE(compacted, 0) = 1)"
	}
	return "COALESCE(active, 1) = 1"
}

func (c hermesMessageColumns) tracksRemovedIdentities() bool {
	return c.hasActive && c.hasCompacted && c.hasMessageUID
}

func readHermesMessageColumns(ctx context.Context, conn *sql.DB) (hermesMessageColumns, error) {
	rows, err := conn.QueryContext(ctx, `PRAGMA table_info(messages)`)
	if err != nil {
		return hermesMessageColumns{}, fmt.Errorf("inspect hermes messages schema: %w", err)
	}
	defer rows.Close()

	var cols hermesMessageColumns
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull int
		var dfltValue any
		var pk int
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dfltValue, &pk); err != nil {
			return hermesMessageColumns{}, fmt.Errorf("scan hermes messages schema: %w", err)
		}
		switch name {
		case "active":
			cols.hasActive = true
		case "compacted":
			cols.hasCompacted = true
		case "display_order":
			cols.hasDisplayOrder = true
		case "display_metadata":
			cols.hasDisplayMetadata = true
		case "display_kind":
			cols.hasDisplayKind = true
		case "_compressed_summary":
			cols.hasCompressedSummary = true
		case "message_uid":
			cols.hasMessageUID = true
		case "absorbed_message_uids":
			cols.hasAbsorbedMessageUID = true
		}
	}
	return cols, rows.Err()
}

func hermesStateMessagesQueryString(cols hermesMessageColumns, singleSession bool) string {
	displayOrderCol := "NULL"
	if cols.hasDisplayOrder {
		displayOrderCol = "display_order"
	}
	displayMetadataCol := "''"
	if cols.hasDisplayMetadata {
		displayMetadataCol = "COALESCE(display_metadata, '')"
	}
	activeCol := "1"
	if cols.hasActive {
		activeCol = "COALESCE(active, 1) != 0"
	}
	compactedCol := "0"
	if cols.hasCompacted {
		compactedCol = "COALESCE(compacted, 0) != 0"
	}
	displayKindCol := "''"
	if cols.hasDisplayKind {
		displayKindCol = "COALESCE(display_kind, '')"
	}
	compressedSummaryCol := "0"
	if cols.hasCompressedSummary {
		compressedSummaryCol = "COALESCE(_compressed_summary, 0) != 0"
	}
	messageUIDCol := "''"
	if cols.hasMessageUID {
		messageUIDCol = "COALESCE(message_uid, '')"
	}
	absorbedUIDsCol := "''"
	if cols.hasAbsorbedMessageUID {
		absorbedUIDsCol = "COALESCE(absorbed_message_uids, '')"
	}

	var whereParts []string
	if singleSession {
		whereParts = append(whereParts, "session_id = ?")
	}
	if visible := cols.visibleWhereClause(); visible != "" {
		whereParts = append(whereParts, visible)
	}
	whereClause := ""
	if len(whereParts) > 0 {
		whereClause = "WHERE " + strings.Join(whereParts, " AND ")
	}

	orderPrefix := ""
	if !singleSession {
		orderPrefix = "session_id ASC, "
	}
	orderCols := "timestamp ASC, id ASC"
	if cols.hasDisplayOrder {
		orderCols = "(display_order IS NULL) ASC, display_order ASC, timestamp ASC, id ASC"
	}

	selectPrefix := ""
	if !singleSession {
		selectPrefix = "session_id, "
	}

	return fmt.Sprintf(`
		SELECT %sid, role, COALESCE(content, ''), COALESCE(tool_call_id, ''),
			COALESCE(tool_calls, ''), timestamp,
			COALESCE(finish_reason, ''), COALESCE(reasoning, ''),
			COALESCE(reasoning_content, ''),
			COALESCE(reasoning_details, ''),
			COALESCE(codex_reasoning_items, ''),
			COALESCE(codex_message_items, ''),
			%s, %s, %s, %s, %s, %s, %s, %s
		FROM messages
		%s
		ORDER BY %s%s`,
		selectPrefix,
		displayOrderCol, displayMetadataCol,
		activeCol, compactedCol,
		displayKindCol, compressedSummaryCol,
		messageUIDCol, absorbedUIDsCol,
		whereClause, orderPrefix, orderCols,
	)
}

func hermesRemovedIdentitiesQueryString(cols hermesMessageColumns, singleSession bool) string {
	absorbedExpr := "''"
	uidFilter := "COALESCE(message_uid, '') != ''"
	if cols.hasAbsorbedMessageUID {
		absorbedExpr = "COALESCE(absorbed_message_uids, '')"
		uidFilter = "(COALESCE(message_uid, '') != '' OR COALESCE(absorbed_message_uids, '') != '')"
	}
	selectPrefix := ""
	orderPrefix := ""
	sessionFilter := ""
	if !singleSession {
		selectPrefix = "session_id, "
		orderPrefix = "session_id ASC, "
	} else {
		sessionFilter = "session_id = ? AND "
	}
	return fmt.Sprintf(`
		SELECT %sid, COALESCE(message_uid, ''), %s
		FROM messages
		WHERE %sCOALESCE(active, 1) = 0 AND COALESCE(compacted, 0) = 0
			AND %s
		ORDER BY %sid ASC`,
		selectPrefix, absorbedExpr, sessionFilter, uidFilter, orderPrefix,
	)
}

func readHermesRemovedIdentities(
	ctx context.Context, conn *sql.DB, cols hermesMessageColumns,
) (map[string][]hermesRemovedIdentity, error) {
	rows, err := conn.QueryContext(ctx, hermesRemovedIdentitiesQueryString(cols, false))
	if err != nil {
		return nil, fmt.Errorf("query hermes removed identities: %w", err)
	}
	defer rows.Close()

	out := make(map[string][]hermesRemovedIdentity)
	for rows.Next() {
		var sid string
		var ri hermesRemovedIdentity
		if err := rows.Scan(&sid, &ri.id, &ri.messageUID, &ri.absorbedMessageUIDs); err != nil {
			return nil, fmt.Errorf("scan hermes removed identity: %w", err)
		}
		out[sid] = append(out[sid], ri)
	}
	return out, rows.Err()
}

func readHermesRemovedIdentitiesForSession(
	ctx context.Context, conn *sql.DB, cols hermesMessageColumns, rawSessionID string,
) ([]hermesRemovedIdentity, error) {
	rows, err := conn.QueryContext(ctx, hermesRemovedIdentitiesQueryString(cols, true), rawSessionID)
	if err != nil {
		return nil, fmt.Errorf("query hermes removed identities for %s: %w", rawSessionID, err)
	}
	defer rows.Close()

	var out []hermesRemovedIdentity
	for rows.Next() {
		var ri hermesRemovedIdentity
		if err := rows.Scan(&ri.id, &ri.messageUID, &ri.absorbedMessageUIDs); err != nil {
			return nil, fmt.Errorf("scan hermes removed identity for %s: %w", rawSessionID, err)
		}
		out = append(out, ri)
	}
	return out, rows.Err()
}

func parseHermesAbsorbedUIDs(raw string) []string {
	if raw == "" || !gjson.Valid(raw) {
		return nil
	}
	parsed := gjson.Parse(raw)
	if !parsed.IsArray() {
		return nil
	}
	var uids []string
	parsed.ForEach(func(_, v gjson.Result) bool {
		if v.Type == gjson.String && v.Str != "" {
			uids = append(uids, v.Str)
		}
		return true
	})
	return uids
}

func hermesStateMessageLess(a, b hermesStateMessage) int {
	if a.displayOrder.Valid != b.displayOrder.Valid {
		if a.displayOrder.Valid {
			return -1
		}
		return 1
	}
	if a.displayOrder.Valid {
		if c := cmp.Compare(a.displayOrder.Int64, b.displayOrder.Int64); c != 0 {
			return c
		}
	}
	if c := cmp.Compare(a.rawTimestamp, b.rawTimestamp); c != 0 {
		return c
	}
	return cmp.Compare(a.id, b.id)
}

// resolveHermesStateMessages mirrors Hermes's native single-session display
// projection (_dedupe_display_generations / UidGroups / _not_taken_back_sql /
// later_copy_ids in NousResearch/hermes-agent):
//   - Suppresses compacted originals whose message_uid (or absorbed UID) was
//     taken back by a later removed row (active=0, compacted=0) without a still
//     later visible row naming that UID.
//   - Skips hidden display scaffolds (in-flight restatements and model_only rows)
//     and later pruned/whitespace-stripped copies of archived originals.
//   - Collapses visible rows sharing a non-empty message_uid into one message at
//     the earliest occurrence's slot and earliest timestamp, preferring the live
//     row when one exists (or keeping all live rows when a writer left >1 live
//     rows for the same UID), while retaining genuine repeated prompts with
//     distinct UIDs.
func resolveHermesStateMessages(
	visible []hermesStateMessage, removed []hermesRemovedIdentity,
) ([]hermesStateMessage, bool) {
	authoritative := len(removed) > 0
	for i := range visible {
		if visible[i].displayOrder.Valid {
			authoritative = true
			break
		}
	}
	if len(visible) == 0 {
		return nil, authoritative
	}

	// Step 1: Identify UIDs whose newest mention (by row id) is a removed row.
	var takenBack map[string]bool
	if len(removed) > 0 {
		maxRemovedID := make(map[string]int64, len(removed))
		recordRemoved := func(uid string, id int64) {
			if uid == "" {
				return
			}
			if prev, ok := maxRemovedID[uid]; !ok || id > prev {
				maxRemovedID[uid] = id
			}
		}
		for _, r := range removed {
			recordRemoved(r.messageUID, r.id)
			for _, u := range parseHermesAbsorbedUIDs(r.absorbedMessageUIDs) {
				recordRemoved(u, r.id)
			}
		}
		if len(maxRemovedID) > 0 {
			maxVisibleID := make(map[string]int64)
			recordVisible := func(uid string, id int64) {
				if uid == "" {
					return
				}
				if _, tracked := maxRemovedID[uid]; !tracked {
					return
				}
				if prev, ok := maxVisibleID[uid]; !ok || id > prev {
					maxVisibleID[uid] = id
				}
			}
			for i := range visible {
				recordVisible(visible[i].messageUID, visible[i].id)
				for _, u := range parseHermesAbsorbedUIDs(visible[i].absorbedMessageUIDs) {
					recordVisible(u, visible[i].id)
				}
			}
			for uid, remID := range maxRemovedID {
				if visID, ok := maxVisibleID[uid]; !ok || remID > visID {
					if takenBack == nil {
						takenBack = make(map[string]bool)
					}
					takenBack[uid] = true
				}
			}
		}
	}

	// Work in insertion (id ASC) order to match Hermes's display projection.
	byID := slices.Clone(visible)
	slices.SortFunc(byID, func(a, b hermesStateMessage) int { return cmp.Compare(a.id, b.id) })

	// Step 2: Detect later copies of archived originals (pruned tool results and
	// whitespace-stripped text carries, matching compaction_display.py).
	laterCopies := hermesLaterCopyIDs(byID, takenBack)

	// Step 3: Filter hidden/taken-back/later-copy rows and group UID occurrences.
	type uidGroup struct {
		count           int
		firstID         int64
		firstIndex      int
		minRawTS        float64
		hasMinTS        bool
		minDisplayOrder sql.NullInt64
		liveCount       int
		liveIndex       int
	}

	filtered := make([]hermesStateMessage, 0, len(byID))
	groups := make(map[string]uidGroup)
	for i := range byID {
		hm := byID[i]
		if isHermesHiddenDisplayRow(hm) || laterCopies[hm.id] || hermesRowTakenBack(hm, takenBack) {
			authoritative = true
			continue
		}
		idx := len(filtered)
		filtered = append(filtered, hm)
		if hm.messageUID == "" || hm.compressedSummary {
			continue
		}
		g, exists := groups[hm.messageUID]
		if !exists {
			g = uidGroup{
				firstID:         hm.id,
				firstIndex:      idx,
				minRawTS:        hm.rawTimestamp,
				hasMinTS:        true,
				minDisplayOrder: hm.displayOrder,
				liveIndex:       -1,
			}
		} else {
			if hm.id < g.firstID {
				g.firstID = hm.id
				g.firstIndex = idx
			}
			if !g.hasMinTS || hm.rawTimestamp < g.minRawTS {
				g.minRawTS = hm.rawTimestamp
				g.hasMinTS = true
			}
			if hm.displayOrder.Valid && (!g.minDisplayOrder.Valid || hm.displayOrder.Int64 < g.minDisplayOrder.Int64) {
				g.minDisplayOrder = hm.displayOrder
			}
		}
		g.count++
		if hm.active {
			g.liveCount++
			g.liveIndex = idx
		}
		groups[hm.messageUID] = g
	}

	out := make([]hermesStateMessage, 0, len(filtered))
	for i, hm := range filtered {
		if hm.messageUID == "" || hm.compressedSummary {
			out = append(out, hm)
			continue
		}
		g := groups[hm.messageUID]
		if g.count <= 1 {
			out = append(out, hm)
			continue
		}
		authoritative = true
		if g.liveCount > 1 {
			if hm.active {
				out = append(out, hm)
			}
			continue
		}
		if i != g.firstIndex {
			continue
		}
		chosen := filtered[g.firstIndex]
		if g.liveCount == 1 {
			chosen = filtered[g.liveIndex]
		}
		chosen.id = g.firstID
		chosen.displayOrder = g.minDisplayOrder
		chosen.rawTimestamp = g.minRawTS
		chosen.timestamp = hermesUnixTime(g.minRawTS)
		out = append(out, chosen)
	}

	slices.SortFunc(out, hermesStateMessageLess)
	return out, authoritative
}

func hermesRowTakenBack(hm hermesStateMessage, takenBack map[string]bool) bool {
	if len(takenBack) == 0 {
		return false
	}
	if hm.messageUID != "" && takenBack[hm.messageUID] {
		return true
	}
	for _, u := range parseHermesAbsorbedUIDs(hm.absorbedMessageUIDs) {
		if takenBack[u] {
			return true
		}
	}
	return false
}

func hermesLaterCopyIDs(byID []hermesStateMessage, takenBack map[string]bool) map[int64]bool {
	type toolKey struct {
		uid string
		ts  float64
	}
	type textKey struct {
		uid         string
		role        string
		ts          float64
		displayKind string
		trimmed     string
	}

	var later map[int64]bool
	markLater := func(id int64) {
		if later == nil {
			later = make(map[int64]bool)
		}
		later[id] = true
	}

	// Tool results: keep the earliest slot (by display_order if valid, else id)
	// so a carried pruned stub does not overwrite an archived full tool result.
	firstTool := make(map[toolKey]hermesStateMessage)
	for _, hm := range byID {
		if hm.role != "tool" || hm.messageUID == "" || isHermesHiddenDisplayRow(hm) || hermesRowTakenBack(hm, takenBack) {
			continue
		}
		k := toolKey{uid: hm.messageUID, ts: hm.rawTimestamp}
		cur, exists := firstTool[k]
		if !exists || hermesToolSlotLess(hm, cur) {
			firstTool[k] = hm
		}
	}
	for _, hm := range byID {
		if hm.role != "tool" || hm.messageUID == "" || isHermesHiddenDisplayRow(hm) || hermesRowTakenBack(hm, takenBack) {
			continue
		}
		orig, exists := firstTool[toolKey{uid: hm.messageUID, ts: hm.rawTimestamp}]
		if !exists || orig.id == hm.id || !hermesToolSlotLess(orig, hm) {
			continue
		}
		if !orig.active || orig.content != hm.content {
			markLater(hm.id)
		}
	}

	// Text carries: an archived user/assistant row whose trimmed text matches a
	// later copy with the same (uid, role, timestamp, display_kind) suppresses
	// the stripped copy while leaving actual edits untouched.
	textOriginals := make(map[textKey]hermesStateMessage)
	for _, hm := range byID {
		if (hm.role != "user" && hm.role != "assistant") ||
			hm.messageUID == "" || hm.compressedSummary ||
			hm.displayKind == "steer" || hm.toolCalls != "" ||
			isHermesHiddenDisplayRow(hm) || hermesRowTakenBack(hm, takenBack) {
			continue
		}
		k := textKey{
			uid:         hm.messageUID,
			role:        hm.role,
			ts:          hm.rawTimestamp,
			displayKind: hm.displayKind,
			trimmed:     hm.content,
		}
		if orig, ok := textOriginals[k]; ok && !orig.active {
			markLater(hm.id)
			continue
		}
		trimmed := strings.TrimSpace(hm.content)
		if trimmed != hm.content {
			tk := k
			tk.trimmed = trimmed
			if _, exists := textOriginals[tk]; !exists {
				textOriginals[tk] = hm
			}
		}
	}
	return later
}

func hermesToolSlotLess(a, b hermesStateMessage) bool {
	if a.displayOrder.Valid && b.displayOrder.Valid {
		if a.displayOrder.Int64 != b.displayOrder.Int64 {
			return a.displayOrder.Int64 < b.displayOrder.Int64
		}
	}
	return a.id < b.id
}

func readHermesArchivedSessions(ctx context.Context, conn *sql.DB) (map[string]bool, error) {
	cols, err := readHermesMessageColumns(ctx, conn)
	if err != nil {
		return nil, err
	}
	if !cols.hasActive {
		return nil, nil
	}
	rows, err := conn.QueryContext(ctx, `SELECT DISTINCT session_id FROM messages WHERE COALESCE(active, 1) = 0`)
	if err != nil {
		return nil, fmt.Errorf("query hermes archived sessions: %w", err)
	}
	defer rows.Close()

	archived := make(map[string]bool)
	for rows.Next() {
		var sid string
		if err := rows.Scan(&sid); err != nil {
			return nil, fmt.Errorf("scan hermes archived session: %w", err)
		}
		archived[sid] = true
	}
	return archived, rows.Err()
}

func hermesSessionHasArchivedMessages(
	ctx context.Context, conn *sql.DB, rawSessionID string,
) (bool, error) {
	cols, err := readHermesMessageColumns(ctx, conn)
	if err != nil {
		return false, err
	}
	if !cols.hasActive {
		return false, nil
	}
	var archived bool
	err = conn.QueryRowContext(
		ctx,
		`SELECT EXISTS(SELECT 1 FROM messages WHERE session_id = ? AND COALESCE(active, 1) = 0)`,
		rawSessionID,
	).Scan(&archived)
	if err != nil {
		return false, fmt.Errorf("check hermes archived messages for %s: %w", rawSessionID, err)
	}
	return archived, nil
}

func hermesStateMessagesAuthoritative(
	hasArchived bool, stateMessages []hermesStateMessage,
) bool {
	if hasArchived {
		return true
	}
	for _, hm := range stateMessages {
		if hm.displayOrder.Valid || isHermesHiddenDisplayRow(hm) {
			return true
		}
	}
	return false
}

func hermesStateMessageTimestampsQueryString(cols hermesMessageColumns) string {
	displayOrderCol := "NULL"
	if cols.hasDisplayOrder {
		displayOrderCol = "display_order"
	}
	if visible := cols.visibleWhereClause(); visible != "" {
		return fmt.Sprintf(
			`SELECT id, timestamp, %s FROM messages WHERE session_id = ? AND %s`,
			displayOrderCol, visible,
		)
	}
	return fmt.Sprintf(`SELECT id, timestamp, %s FROM messages WHERE session_id = ?`, displayOrderCol)
}

const hermesStateSessionColumns = `id, source, COALESCE(model, ''),
		COALESCE(parent_session_id, ''), started_at,
		COALESCE(ended_at, 0), COALESCE(message_count, 0),
		COALESCE(input_tokens, 0), COALESCE(output_tokens, 0),
		COALESCE(cache_read_tokens, 0),
		COALESCE(cache_write_tokens, 0),
		COALESCE(reasoning_tokens, 0),
		estimated_cost_usd, actual_cost_usd,
		COALESCE(cost_status, ''), COALESCE(cost_source, ''),
		COALESCE(title, ''), COALESCE(api_call_count, 0)`

const hermesStateSessionQuery = `SELECT ` + hermesStateSessionColumns + `
	FROM sessions
	WHERE id = ?`

// checkHermesStateSchema prepares the per-session read queries, so a
// database whose tables or columns cannot satisfy them fails before any of
// its sessions are treated as readable.
func checkHermesStateSchema(ctx context.Context, conn *sql.DB) error {
	cols, err := readHermesMessageColumns(ctx, conn)
	if err != nil {
		return fmt.Errorf("check hermes state schema: %w", err)
	}
	queries := []string{hermesStateSessionQuery, hermesStateMessagesQueryString(cols, true)}
	if cols.tracksRemovedIdentities() {
		queries = append(queries, hermesRemovedIdentitiesQueryString(cols, true))
	}
	for _, query := range queries {
		if err := prepareHermesStateQuery(ctx, conn, query); err != nil {
			return fmt.Errorf("check hermes state schema: %w", err)
		}
	}
	return nil
}

func prepareHermesStateQuery(ctx context.Context, conn *sql.DB, query string) error {
	stmt, err := conn.PrepareContext(ctx, query)
	if err != nil {
		return err
	}
	defer stmt.Close()
	return nil
}

func readHermesStateSession(ctx context.Context,
	conn *sql.DB, rawSessionID string,
) (hermesStateSession, bool, error) {
	ss, err := scanHermesStateSession(
		conn.QueryRowContext(ctx, hermesStateSessionQuery, rawSessionID),
	)
	if errors.Is(err, sql.ErrNoRows) {
		return hermesStateSession{}, false, nil
	}
	if err != nil {
		return hermesStateSession{}, false, fmt.Errorf(
			"query hermes session %s: %w", rawSessionID, err,
		)
	}
	usage, err := readHermesModelUsage(ctx, conn, rawSessionID)
	if err != nil {
		return hermesStateSession{}, false, err
	}
	ss.modelUsage = usage[rawSessionID]
	return ss, true, nil
}

// scanHermesStateSession scans one hermesStateSessionQuery row. It accepts
// *sql.Row and *sql.Rows so a caller that must tell a query failure from a
// row that fails to scan can iterate the rows itself.
func scanHermesStateSession(row interface{ Scan(...any) error }) (hermesStateSession, error) {
	var ss hermesStateSession
	var started, ended float64
	if err := row.Scan(
		&ss.id, &ss.source, &ss.model,
		&ss.parentSessionID, &started, &ended,
		&ss.messageCount, &ss.inputTokens, &ss.outputTokens,
		&ss.cacheReadTokens, &ss.cacheWriteTokens,
		&ss.reasoningTokens, &ss.estimatedCost, &ss.actualCost,
		&ss.costStatus, &ss.costSource, &ss.title, &ss.apiCallCount,
	); err != nil {
		return hermesStateSession{}, err
	}
	ss.startedAt = hermesUnixTime(started)
	ss.endedAt = hermesUnixTime(ended)
	return ss, nil
}

func readHermesStateMessagesForSession(ctx context.Context,
	conn *sql.DB, rawSessionID string,
) ([]hermesStateMessage, bool, error) {
	cols, err := readHermesMessageColumns(ctx, conn)
	if err != nil {
		return nil, false, err
	}
	rows, err := conn.QueryContext(ctx, hermesStateMessagesQueryString(cols, true), rawSessionID)
	if err != nil {
		return nil, false, fmt.Errorf(
			"query hermes messages for %s: %w", rawSessionID, err,
		)
	}
	defer rows.Close()

	var raw []hermesStateMessage
	for rows.Next() {
		var hm hermesStateMessage
		if err := rows.Scan(
			&hm.id, &hm.role, &hm.content, &hm.toolCallID, &hm.toolCalls, &hm.rawTimestamp,
			&hm.finishReason, &hm.reasoning, &hm.reasoningContent,
			&hm.reasoningDetails, &hm.codexReasoningItems,
			&hm.codexMessageItems, &hm.displayOrder,
			&hm.displayMetadata, &hm.active, &hm.compacted,
			&hm.displayKind, &hm.compressedSummary,
			&hm.messageUID, &hm.absorbedMessageUIDs,
		); err != nil {
			return nil, false, fmt.Errorf(
				"scan hermes message for %s: %w", rawSessionID, err,
			)
		}
		hm.timestamp = hermesUnixTime(hm.rawTimestamp)
		raw = append(raw, hm)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	rows.Close()

	var removed []hermesRemovedIdentity
	if cols.tracksRemovedIdentities() {
		removed, err = readHermesRemovedIdentitiesForSession(ctx, conn, cols, rawSessionID)
		if err != nil {
			return nil, false, err
		}
	}
	resolved, authoritative := resolveHermesStateMessages(raw, removed)
	return resolved, authoritative, nil
}

func writeHermesStateSessionJSONL(ctx context.Context,
	w io.Writer, stateDB, rawSessionID string,
) error {
	ss, messages, selectedPath, err := readHermesStateSessionSource(ctx,
		stateDB, rawSessionID,
	)
	if err != nil {
		return err
	}
	if selectedPath != stateDB {
		return copyHermesTranscriptFile(w, selectedPath)
	}
	return encodeHermesStateSessionJSONL(w, ss, messages)
}

func readHermesStateSessionSource(ctx context.Context,
	stateDB, rawSessionID string,
) (hermesStateSession, []hermesStateMessage, string, error) {
	conn, err := openSQLiteReadOnly(stateDB, sqliteReadOptions{})
	if err != nil {
		return hermesStateSession{}, nil, "", hermesStateLookupError{
			err: fmt.Errorf("open hermes state db: %w", err),
		}
	}
	defer conn.Close()
	return readHermesStateSessionSourceConn(ctx, conn, stateDB, rawSessionID)
}

// readHermesStateSessionSourceConn is readHermesStateSessionSource on an
// already-open connection, so per-pass callers can reuse one state.db open
// across every member instead of opening the database per session.
func readHermesStateSessionSourceConn(ctx context.Context,
	conn *sql.DB, stateDB, rawSessionID string,
) (hermesStateSession, []hermesStateMessage, string, error) {
	ss, found, err := readHermesStateSession(ctx, conn, rawSessionID)
	if err != nil {
		return hermesStateSession{}, nil, "", hermesStateLookupError{err: err}
	}
	if !found {
		return hermesStateSession{}, nil, "", fmt.Errorf(
			"hermes session %s not found in %s: %w",
			rawSessionID, stateDB, os.ErrNotExist,
		)
	}
	messages, authoritative, err := readHermesStateMessagesForSession(ctx, conn, rawSessionID)
	if err != nil {
		return hermesStateSession{}, nil, "", hermesStateLookupError{err: err}
	}
	hasArchived, err := hermesSessionHasArchivedMessages(ctx, conn, rawSessionID)
	if err != nil {
		return hermesStateSession{}, nil, "", hermesStateLookupError{err: err}
	}
	ss.hasArchivedMessages = hasArchived || authoritative
	selectedPath, _, _, _ := chooseHermesStateSessionSource(
		ss,
		messages,
		filepath.Join(filepath.Dir(stateDB), "sessions"),
		stateDB,
		"",
		"",
	)
	return ss, messages, selectedPath, nil
}

// readHermesStateSessionFingerprintInputs reads a member's DB-side session
// and messages, plus every transcript candidate path that exists on disk,
// without deciding which candidate Parse would pick or decoding any of
// their content. Fingerprinting only needs to detect whether a candidate
// changed, not which one is the richer source -- that decision
// (chooseHermesStateSessionSource) fully parses a candidate transcript's
// messages just to score it, which makes fingerprinting as expensive as a
// real parse for every sibling on every pass. Hashing every existing
// candidate's bytes, rather than only the parsed winner's, still catches
// any change to any candidate while skipping that decode entirely; the
// real Parse path still makes the authoritative richer-source choice when
// a session is actually reparsed.
func readHermesStateSessionFingerprintInputs(ctx context.Context,
	conn *sql.DB, stateDB, rawSessionID string, usage []hermesModelUsage,
) (hermesStateSession, []hermesStateMessage, []string, error) {
	ss, err := scanHermesStateSession(conn.QueryRowContext(ctx, hermesStateSessionQuery, rawSessionID))
	found := !errors.Is(err, sql.ErrNoRows)
	if !found {
		err = nil
	}
	ss.modelUsage = usage
	if err != nil {
		return hermesStateSession{}, nil, nil, hermesStateLookupError{err: err}
	}
	if !found {
		return hermesStateSession{}, nil, nil, fmt.Errorf(
			"hermes session %s not found in %s: %w",
			rawSessionID, stateDB, os.ErrNotExist,
		)
	}
	messages, _, err := readHermesStateMessagesForSession(ctx, conn, rawSessionID)
	if err != nil {
		return hermesStateSession{}, nil, nil, hermesStateLookupError{err: err}
	}
	sessionsDir := filepath.Join(filepath.Dir(stateDB), "sessions")
	var candidates []string
	for _, p := range []string{
		filepath.Join(sessionsDir, "session_"+rawSessionID+".json"),
		filepath.Join(sessionsDir, rawSessionID+".jsonl"),
	} {
		if IsRegularFile(p) {
			candidates = append(candidates, p)
		}
	}
	return ss, messages, candidates, nil
}

func copyHermesTranscriptFile(w io.Writer, path string) error {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("open %s: %w", path, os.ErrNotExist)
		}
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()
	_, err = io.Copy(w, f)
	return err
}

func encodeHermesStateSessionJSONL(
	w io.Writer, ss hermesStateSession, messages []hermesStateMessage,
) error {
	enc := jsontext.NewEncoder(w)

	meta := map[string]any{"role": "session_meta"}
	if ss.model != "" {
		meta["model"] = ss.model
	}
	if ts := timeString(ss.startedAt, time.Time{}); ts != "" {
		meta["timestamp"] = ts
	}
	if err := json.MarshalEncode(enc, meta, json.Deterministic(true)); err != nil {
		return fmt.Errorf("encode hermes session meta: %w", err)
	}
	for _, hm := range messages {
		record := map[string]any{"role": hm.role}
		if hm.content != "" {
			record["content"] = hm.content
		}
		if hm.toolCallID != "" {
			record["tool_call_id"] = hm.toolCallID
		}
		if hm.toolCalls != "" && jsontext.Value([]byte(hm.toolCalls)).IsValid() {
			record["tool_calls"] = jsontext.Value(hm.toolCalls)
		}
		if ts := timeString(hm.timestamp, time.Time{}); ts != "" {
			record["timestamp"] = ts
		}
		if hm.finishReason != "" {
			record["finish_reason"] = hm.finishReason
		}
		if hm.reasoning != "" {
			record["reasoning"] = hm.reasoning
		}
		if hm.reasoningContent != "" {
			record["reasoning_content"] = hm.reasoningContent
		}
		if hm.reasoningDetails != "" {
			record["reasoning_details"] = hm.reasoningDetails
		}
		if hm.codexReasoningItems != "" &&
			jsontext.Value([]byte(hm.codexReasoningItems)).IsValid() {
			record["codex_reasoning_items"] = jsontext.Value(
				hm.codexReasoningItems,
			)
		}
		if hm.codexMessageItems != "" &&
			jsontext.Value([]byte(hm.codexMessageItems)).IsValid() {
			record["codex_message_items"] = jsontext.Value(
				hm.codexMessageItems,
			)
		}
		if err := json.MarshalEncode(enc, record, json.Deterministic(true)); err != nil {
			return fmt.Errorf("encode hermes session %s: %w", ss.id, err)
		}
	}
	return nil
}

func buildHermesStateResult(
	ss hermesStateSession, stateMessages []hermesStateMessage,
	sessionsDir, stateDB, project, machine string,
) (ParseResult, bool) {
	selectedPath, sess, msgs, _ := chooseHermesStateSessionSource(
		ss, stateMessages, sessionsDir, stateDB, project, machine,
	)
	usageEvents := hermesUsageEvents(ss, "hermes:"+ss.id)
	if sess == nil {
		msgs = convertHermesStateMessages(stateMessages)
		if len(msgs) == 0 && len(usageEvents) == 0 &&
			!hermesStateMessagesAuthoritative(ss.hasArchivedMessages, stateMessages) {
			return ParseResult{}, false
		}
		sess = &ParsedSession{
			ID:               "hermes:" + ss.id,
			Agent:            AgentHermes,
			Machine:          machine,
			StartedAt:        ss.startedAt,
			EndedAt:          ss.endedAt,
			MessageCount:     len(msgs),
			UserMessageCount: countHermesUsers(msgs),
			FirstMessage:     firstHermesMessage(msgs),
		}
	}

	applyHermesStateMetadata(sess, ss, selectedPath, project)
	// Match transcript parsing: advance stale or unset end times from messages.
	// Both state.db readers sort by display_order (when present) then timestamp
	// ASC, id ASC, so the last non-scaffold element is the final turn message.
	if latest := lastHermesStateTimestamp(stateMessages); latest.After(sess.EndedAt) && latest.After(sess.StartedAt) {
		sess.EndedAt = latest
	}
	return ParseResult{
		Session:     *sess,
		Messages:    msgs,
		UsageEvents: usageEvents,
	}, true
}

func chooseHermesStateSessionSource(
	ss hermesStateSession,
	stateMessages []hermesStateMessage,
	sessionsDir, stateDB, project, machine string,
) (selectedPath string, sess *ParsedSession, msgs []ParsedMessage, err error) {
	selectedPath = stateDB
	if hermesStateMessagesAuthoritative(ss.hasArchivedMessages, stateMessages) {
		return selectedPath, nil, nil, nil
	}
	jsonPath := filepath.Join(sessionsDir, "session_"+ss.id+".json")
	jsonlPath := filepath.Join(sessionsDir, ss.id+".jsonl")
	if IsRegularFile(jsonPath) {
		sess, msgs, err = parseHermesJSONSession(jsonPath, project, machine)
		if err == nil && sess != nil &&
			hermesMessageQuality(msgs) >= hermesStateQuality(stateMessages) {
			return jsonPath, sess, msgs, nil
		}
	}
	if IsRegularFile(jsonlPath) {
		sess, msgs, err = parseHermesJSONLSession(jsonlPath, project, machine)
		if err == nil && sess != nil &&
			(hermesMessageQuality(msgs) >= hermesStateQuality(stateMessages) || len(stateMessages) == 0) {
			return jsonlPath, sess, msgs, nil
		}
	}
	return selectedPath, nil, nil, nil
}

func applyHermesStateMetadata(
	sess *ParsedSession, ss hermesStateSession, selectedPath, project string,
) {
	sess.ID = "hermes:" + ss.id
	sess.Agent = AgentHermes
	if project != "" {
		sess.Project = project
	} else if ss.source != "" {
		sess.Project = "hermes-" + ss.source
		sess.projectSynthesizedByHermes = true
	} else if sess.Project == "" {
		sess.Project = "hermes"
		sess.projectSynthesizedByHermes = true
	}
	if !ss.startedAt.IsZero() {
		sess.StartedAt = ss.startedAt
	}
	if ss.endedAt.After(sess.EndedAt) {
		sess.EndedAt = ss.endedAt
	}
	if ss.parentSessionID != "" {
		sess.ParentSessionID = "hermes:" + ss.parentSessionID
		sess.RelationshipType = RelContinuation
	}
	setHermesCronGroup(sess, ss.source, ss.cronJob)
	sess.SourceSessionID = ss.id
	sess.SourceVersion = "hermes-state-db"
	sess.SessionName = ss.title

	// Populate the session-aggregate token columns from Hermes's own
	// authoritative state.db accounting. These feed the session list,
	// session detail, and stats portfolio, which read the aggregate
	// fields directly and do not fall back to usage_events. The
	// transcript paths yield 0 here (per-message token_count is 0 in
	// state.db), so these values are strictly better; set them
	// unconditionally when present. PeakContextTokens uses the
	// cumulative input + cache_read approximation (matching forge's
	// convention); a truer last-prompt peak lives only in sessions.json.
	if ss.outputTokens > 0 {
		sess.TotalOutputTokens = ss.outputTokens
		sess.HasTotalOutputTokens = true
	}
	if ctx := ss.inputTokens + ss.cacheReadTokens; ctx > 0 {
		sess.PeakContextTokens = ctx
		sess.HasPeakContextTokens = true
	}
	sess.aggregateTokenPresenceKnown =
		sess.HasTotalOutputTokens || sess.HasPeakContextTokens

	if selectedPath != "" {
		if info, err := os.Stat(selectedPath); err == nil {
			sess.File = FileInfo{
				Path:  selectedPath,
				Size:  info.Size(),
				Mtime: info.ModTime().UnixNano(),
			}
		}
	}
}

// hermesHasCostSource reports whether a Hermes cost_source represents a
// real cost determination. "none" (and empty) mean Hermes had no basis
// for the figure, so a $0 it pairs with cost_status "included" is a
// default placeholder rather than a confident free-usage signal.
func hermesHasCostSource(costSource string) bool {
	return costSource != "" && costSource != "none"
}

func hermesSummaryUsageEvents(
	ss hermesStateSession, sessionID string,
) []ParsedUsageEvent {
	if ss.model == "" {
		return nil
	}
	if ss.inputTokens == 0 && ss.outputTokens == 0 &&
		ss.cacheReadTokens == 0 && ss.cacheWriteTokens == 0 &&
		ss.reasoningTokens == 0 && !ss.estimatedCost.Valid &&
		!ss.actualCost.Valid {
		return nil
	}
	// Only emit a cost_usd when Hermes actually knows it. Otherwise
	// leave it nil so agentsview prices the row from its own model
	// catalog. A "included" cost_status is a genuine known $0 only when
	// a real cost_source backs it; Hermes also emits "included" with
	// cost_source "none" (or empty) as a default for models it does not
	// price (e.g. gpt-5.5), which is NOT a confident $0 and must fall
	// through to catalog pricing. Likewise "unknown"/empty with a 0
	// estimate is not a real figure and must not masquerade as $0.
	var cost *money.Money
	switch {
	case ss.actualCost.Valid:
		v, err := money.FromFloatDollars(ss.actualCost.Float64)
		if err == nil {
			cost = &v
		}
	case ss.costStatus == "included" && hermesHasCostSource(ss.costSource):
		zero := money.Money{}
		cost = &zero
	case ss.estimatedCost.Valid && ss.estimatedCost.Float64 > 0:
		v, err := money.FromFloatDollars(ss.estimatedCost.Float64)
		if err == nil {
			cost = &v
		}
	}
	return []ParsedUsageEvent{{
		SessionID:                sessionID,
		Source:                   "session",
		Model:                    ss.model,
		InputTokens:              max(ss.inputTokens, 0),
		OutputTokens:             max(ss.outputTokens, 0),
		CacheCreationInputTokens: max(ss.cacheWriteTokens, 0),
		CacheReadInputTokens:     max(ss.cacheReadTokens, 0),
		ReasoningTokens:          max(ss.reasoningTokens, 0),
		Cost:                     cost,
		CostStatus:               ss.costStatus,
		CostSource:               ss.costSource,
		OccurredAt:               timeString(ss.endedAt, ss.startedAt),
		DedupKey:                 "session:" + sessionID,
	}}
}

func convertHermesStateMessages(
	stateMessages []hermesStateMessage,
) []ParsedMessage {
	msgs := make([]ParsedMessage, 0, len(stateMessages))
	for _, hm := range stateMessages {
		if isHermesHiddenDisplayRow(hm) {
			continue
		}
		ordinal := len(msgs)
		switch hm.role {
		case "user":
			content := strings.TrimSpace(hm.content)
			if content == "" {
				continue
			}
			display, skills := parseHermesSkillPrefix(content)
			isCompact := isHermesCompactBoundary(display)
			msgs = append(msgs, ParsedMessage{
				Ordinal:           ordinal,
				Role:              RoleUser,
				Content:           display,
				DirectSkills:      skills,
				Timestamp:         hm.timestamp,
				ContentLength:     len(content),
				IsSystem:          isCompact,
				SourceType:        sourceTypeIf(isCompact, "system"),
				SourceSubtype:     sourceTypeIf(isCompact, "compact_boundary"),
				IsCompactBoundary: isCompact,
			})
		case "assistant":
			content := strings.TrimSpace(hm.content)
			reasoning := firstNonEmptyHermes(
				hm.reasoning, hm.reasoningContent,
				hm.reasoningDetails, hm.codexReasoningItems,
			)
			display := content
			hasThinking := reasoning != ""
			if hasThinking {
				display = "[Thinking]\n" + reasoning +
					"\n[/Thinking]\n" + display
			}
			var toolCalls []ParsedToolCall
			if gjson.Valid(hm.toolCalls) {
				gjson.Parse(hm.toolCalls).ForEach(
					func(_, tc gjson.Result) bool {
						if toolCall, ok := parseHermesToolCall(tc); ok {
							toolCalls = append(toolCalls, toolCall)
						}
						return true
					},
				)
			}
			if display == "" && len(toolCalls) == 0 {
				continue
			}
			msgs = append(msgs, ParsedMessage{
				Ordinal:       ordinal,
				Role:          RoleAssistant,
				Content:       display,
				Timestamp:     hm.timestamp,
				HasThinking:   hasThinking,
				HasToolUse:    len(toolCalls) > 0,
				ContentLength: len(content) + len(reasoning),
				ToolCalls:     toolCalls,
			})
		case "tool":
			if hm.toolCallID == "" {
				continue
			}
			quoted, _ := json.Marshal(hm.content)
			msgs = append(msgs, ParsedMessage{
				Ordinal:       ordinal,
				Role:          RoleUser,
				Timestamp:     hm.timestamp,
				ContentLength: len(hm.content),
				ToolResults: []ParsedToolResult{{
					ToolUseID:     hm.toolCallID,
					ContentRaw:    string(quoted),
					ContentLength: len(hm.content),
				}},
			})
		}
	}
	return msgs
}

func hermesMessageQuality(msgs []ParsedMessage) int {
	score := len(msgs) * 1000
	for _, msg := range msgs {
		score += len(msg.Content)
		if len(msg.ToolCalls) > 0 {
			score += 100
		}
		if msg.HasThinking {
			score += 50
		}
	}
	return score
}

func hermesStateQuality(msgs []hermesStateMessage) int {
	score := 0
	for _, msg := range msgs {
		if isHermesHiddenDisplayRow(msg) {
			continue
		}
		score += 1000
		score += len(msg.content)
		if msg.toolCalls != "" {
			score += 100
		}
		if firstNonEmptyHermes(
			msg.reasoning, msg.reasoningContent,
			msg.reasoningDetails, msg.codexReasoningItems,
		) != "" {
			score += 50
		}
	}
	return score
}

func isHermesHiddenDisplayRow(hm hermesStateMessage) bool {
	if hm.displayKind == "compaction_inflight_task_restatement" {
		return true
	}
	return isHermesInflightRestatement(hm.displayMetadata) || isHermesModelOnly(hm.displayMetadata)
}

func isHermesInflightRestatement(displayMetadata string) bool {
	if displayMetadata == "" || !gjson.Valid(displayMetadata) {
		return false
	}
	parsed := gjson.Parse(displayMetadata)
	return parsed.Get("compaction_inflight_task_restatement").Bool() ||
		parsed.Get("display_kind").Str == "compaction_inflight_task_restatement"
}

func isHermesModelOnly(displayMetadata string) bool {
	if displayMetadata == "" || !gjson.Valid(displayMetadata) {
		return false
	}
	return gjson.Parse(displayMetadata).Get("model_only").Bool()
}

func lastHermesStateTimestamp(msgs []hermesStateMessage) time.Time {
	for _, msg := range slices.Backward(msgs) {
		if !isHermesHiddenDisplayRow(msg) {
			return msg.timestamp
		}
	}
	return time.Time{}
}

func hermesUnixTime(v float64) time.Time {
	if v <= 0 {
		return time.Time{}
	}
	sec, frac := math.Modf(v)
	return time.Unix(int64(sec), int64(frac*1_000_000_000)).UTC()
}

func timeString(primary, fallback time.Time) string {
	if !primary.IsZero() {
		return primary.Format(time.RFC3339Nano)
	}
	if !fallback.IsZero() {
		return fallback.Format(time.RFC3339Nano)
	}
	return ""
}

func countHermesUsers(msgs []ParsedMessage) int {
	count := 0
	for _, msg := range msgs {
		if msg.Role == RoleUser && !msg.IsSystem &&
			len(msg.ToolResults) == 0 && strings.TrimSpace(msg.Content) != "" {
			count++
		}
	}
	return count
}

func firstHermesMessage(msgs []ParsedMessage) string {
	for _, msg := range msgs {
		if msg.Role == RoleUser && !msg.IsSystem &&
			strings.TrimSpace(msg.Content) != "" {
			return truncate(
				strings.ReplaceAll(msg.Content, "\n", " "),
				300,
			)
		}
	}
	return ""
}

func isHermesCompactBoundary(s string) bool {
	s = strings.TrimSpace(s)
	return strings.HasPrefix(s, "[CONTEXT COMPACTION - REFERENCE ONLY]") ||
		strings.HasPrefix(s, "[CONTEXT COMPACTION \u2013 REFERENCE ONLY]") ||
		strings.HasPrefix(s, "[CONTEXT COMPACTION \u2014 REFERENCE ONLY]")
}

func sourceTypeIf(ok bool, value string) string {
	if ok {
		return value
	}
	return ""
}

func firstNonEmptyHermes(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func isValidHermesSessionID(id string) bool {
	return IsValidSessionID(id) || hermesCronSessionID.MatchString(id)
}

// HermesSessionID extracts the session ID from a Hermes filename.
// "20260403_153620_5a3e2ff1.jsonl" -> "20260403_153620_5a3e2ff1"
func HermesSessionID(name string) string {
	name = strings.TrimSuffix(name, ".jsonl")
	name = strings.TrimSuffix(name, ".json")
	name = strings.TrimPrefix(name, "session_")
	return name
}

func discoverHermesTranscriptFiles(sessionsDir string) []DiscoveredFile {
	entries, err := os.ReadDir(sessionsDir)
	if err != nil {
		return nil
	}

	var files []DiscoveredFile
	jsonlIDs := make(map[string]bool)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".jsonl") {
			continue
		}

		jsonlIDs[HermesSessionID(name)] = true
		files = append(files, DiscoveredFile{
			Path:  filepath.Join(sessionsDir, name),
			Agent: AgentHermes,
		})
	}

	// Second pass: add session_*.json files not already covered by .jsonl
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".json") || !strings.HasPrefix(name, "session_") {
			continue
		}
		sid := HermesSessionID(name)
		if jsonlIDs[sid] {
			continue
		}
		files = append(files, DiscoveredFile{
			Path:  filepath.Join(sessionsDir, name),
			Agent: AgentHermes,
		})
	}

	sort.Slice(files, func(i, j int) bool {
		return files[i].Path < files[j].Path
	})
	return files
}

// findHermesSourceFile finds a Hermes transcript file by session ID under
// sessionsDir. It is the provider-owned find-source body folded off the
// package-level entrypoint.
func findHermesSourceFile(sessionsDir, sessionID string) string {
	if !isValidHermesSessionID(sessionID) {
		return ""
	}
	candidate := filepath.Join(sessionsDir, sessionID+".jsonl")
	if _, err := os.Stat(candidate); err == nil {
		return candidate
	}
	candidate = filepath.Join(sessionsDir, "session_"+sessionID+".json")
	if _, err := os.Stat(candidate); err == nil {
		return candidate
	}
	return ""
}

// parseHermesTimestamp parses timestamps in Hermes format.
// Hermes uses ISO 8601 format: "2026-04-03T15:27:21.014566"
// Timestamps without an explicit timezone are interpreted as local time
// (the server's timezone), since Hermes records wall-clock time without
// a UTC offset.
func parseHermesTimestamp(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	// Try parsing with microseconds (Hermes default).
	// Use ParseInLocation so naive timestamps are interpreted as local
	// time rather than UTC — Hermes records local wall-clock time.
	t, err := time.ParseInLocation("2006-01-02T15:04:05.999999", s, time.Local) //nolint:forbidigo // Hermes source timestamps omit the offset and represent local wall-clock time.
	if err == nil {
		return t
	}
	// Fallback to standard ISO format (has explicit timezone — Parse is fine).
	t, err = time.Parse(time.RFC3339, s)
	if err == nil {
		return t
	}
	// Try without fractional seconds.
	t, err = time.ParseInLocation("2006-01-02T15:04:05", s, time.Local) //nolint:forbidigo // Hermes source timestamps omit the offset and represent local wall-clock time.
	if err == nil {
		return t
	}
	return time.Time{}
}

// parseHermesSkillPrefix removes the skill injection header that
// Hermes prepends to user messages when a skill is loaded.
// These start with "[SYSTEM: The user has invoked the ..."
//
// The injected format is:
//
//	[SYSTEM: The user has invoked the "<name>" skill...]\n\n
//	---\n<yaml frontmatter>\n---\n<skill body>\n\n
//	[optional setup/supporting-files notes]\n\n
//	The user has provided the following instruction alongside the skill invocation: <message>
//
// We extract the user instruction when present, otherwise return
// "[Skill: <name>]" as a compact placeholder.
func parseHermesSkillPrefix(s string) (string, []SkillInvocation) {
	const prefix = "[SYSTEM: The user has invoked the \""
	if !strings.HasPrefix(s, prefix) {
		return s, nil
	}

	// Extract skill name from the prefix.
	nameEnd := strings.Index(s[len(prefix):], "\"")
	var skills []SkillInvocation
	skillName := ""
	if nameEnd > 0 {
		skillName = s[len(prefix) : len(prefix)+nameEnd]
		skills = []SkillInvocation{{SkillName: strings.Clone(skillName)}}
	}

	// Look for the explicit user instruction marker that Hermes
	// appends after the skill content.
	const instrMarker = "The user has provided the following instruction alongside the skill invocation: "
	if _, after, ok := strings.Cut(s, instrMarker); ok {
		// The user instruction may be followed by an optional
		// "[Runtime note: ...]" block — strip it.
		if rtIdx := strings.Index(after, "\n\n[Runtime note:"); rtIdx >= 0 {
			after = after[:rtIdx]
		}
		after = strings.TrimSpace(after)
		if after != "" {
			return after, skills
		}
	}

	// No explicit user instruction — return skill name placeholder.
	if skillName != "" {
		return "[Skill: " + skillName + "]", skills
	}
	return s, nil
}

// hermesCronJobID follows parents until a cron run identifies its job.
func hermesCronJobID(id string, parent func(string) string) string {
	seen := make(map[string]bool)
	for id != "" && !seen[id] {
		seen[id] = true
		if job := hermesCronRunJob(id); job != "" {
			return job
		}
		id = parent(id)
	}
	return ""
}

func setHermesCronGroup(sess *ParsedSession, platform, job string) {
	if platform == "" {
		return
	}
	if platform != "cron" {
		sess.GroupKey = ""
		sess.KeepStoredGroupKey = false
		return
	}
	sess.GroupKey = job
	sess.KeepStoredGroupKey = job == ""
}

// hermesCronRunJob returns the job ID from a native cron run ID, or empty for other sessions.
func hermesCronRunJob(id string) string {
	if match := hermesCronSessionID.FindStringSubmatch(id); match != nil {
		return match[1]
	}
	return ""
}

func resolveHermesStateCronJob(ss *hermesStateSession, parent func(string) (string, error)) error {
	if ss.source != "cron" {
		return nil
	}
	var lookupErr error
	ss.cronJob = hermesCronJobID(ss.id, func(id string) string {
		if id == ss.id {
			return ss.parentSessionID
		}
		var next string
		next, lookupErr = parent(id)
		if lookupErr != nil {
			return ""
		}
		return next
	})
	return lookupErr
}

// resolveHermesStateCronJobConn resolves a cron member's job from state.db.
// It loads the member's whole ancestry in one query on the first lookup, so
// the walk costs at most one query per member instead of one per hop.
// Missing IDs resolve to an empty parent, as in the bulk parse.
func resolveHermesStateCronJobConn(
	ctx context.Context, conn *sql.DB, ss *hermesStateSession,
) error {
	var parents map[string]string
	return resolveHermesStateCronJob(ss, func(id string) (string, error) {
		if parents == nil {
			var err error
			if parents, err = hermesCronAncestors(ctx, conn, id); err != nil {
				return "", err
			}
		}
		return parents[id], nil
	})
}

func hermesCronAncestors(
	ctx context.Context, conn *sql.DB, id string,
) (map[string]string, error) {
	rows, err := conn.QueryContext(ctx, hermesCronAncestorsQuery, id)
	if err != nil {
		return nil, fmt.Errorf("query hermes cron ancestors: %w", err)
	}
	defer rows.Close()
	parents := make(map[string]string)
	for rows.Next() {
		var child, parent string
		if err := rows.Scan(&child, &parent); err != nil {
			return nil, fmt.Errorf("scan hermes cron ancestor: %w", err)
		}
		parents[child] = parent
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read hermes cron ancestors: %w", err)
	}
	return parents, nil
}

// HermesCronJobName strips the run timestamp from a recorded job title.
func HermesCronJobName(job, title string) string {
	job, _, _ = strings.Cut(job, ":")
	before, after, ok := strings.CutLast(title, " · ")
	if !ok || strings.TrimSpace(after) == "" {
		return ""
	}
	name := strings.TrimSpace(before)
	if name == job || name == "cron "+job {
		return ""
	}
	return name
}
