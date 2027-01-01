// ABOUTME: Read-only MCP tools for one session's details: its tool calls,
// ABOUTME: edited files, commit links, and child sessions.
package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/analyticsdb"
	"go.kenn.io/agentsview/internal/db/annotationdb"
	"go.kenn.io/agentsview/internal/secrets"
	"go.kenn.io/agentsview/internal/service"
)

const (
	defaultToolCallLimit = 50
	// defaultResultToolCallLimit pages one call at a time when results are
	// requested, since each call carries a summary plus its event history.
	defaultResultToolCallLimit = 1
	maxToolCallLimit           = 200
	defaultToolInputChars      = 500
	maxToolInputChars          = 10000
	defaultRecentFilesLimit    = 10
	maxRecentFilesLimit        = 50
	maxRecentPathLength        = 1024
	// redactSlackChars is how far past max_input_chars a tool input is
	// scanned for secrets, longer than any secret the scanner recognizes.
	redactSlackChars = 8192
)

// --- get_tool_calls ---

type toolCallsIn struct {
	ResultCursor   string `json:"result_cursor,omitempty" jsonschema:"Continue a result or event."`
	SessionID      string `json:"session_id" jsonschema:"A full stored session ID or a raw UUID that matches one session."`
	Category       string `json:"category,omitempty" jsonschema:"Only calls in this category: Read, Edit, Write, Bash, Grep, Glob, Task, Tool, or Other."`
	Limit          int    `json:"limit,omitempty" jsonschema:"Default 50 (1 with results), max 200."`
	Cursor         int    `json:"cursor,omitempty" jsonschema:"Pagination cursor from a previous next_cursor."`
	IncludeResults bool   `json:"include_results,omitempty"`
	MaxResultChars int    `json:"max_result_chars,omitempty" jsonschema:"Per result or event: default 1000, max 10000 characters."`
	MaxInputChars  int    `json:"max_input_chars,omitempty" jsonschema:"Per input: default 500, max 10000 characters."`
}

type toolCallOut struct {
	Ordinal           int                  `json:"ordinal"`
	Timestamp         string               `json:"timestamp,omitempty"`
	ToolName          string               `json:"tool_name"`
	Category          *string              `json:"category,omitzero"`
	Input             *string              `json:"input,omitzero"`
	InputTruncated    bool                 `json:"input_truncated,omitempty"`
	SkillName         string               `json:"skill_name,omitempty"`
	SubagentSessionID string               `json:"subagent_session_id,omitempty"`
	Result            string               `json:"result,omitempty"`
	ResultCursor      string               `json:"result_cursor,omitempty"`
	ResultTruncated   bool                 `json:"result_truncated,omitempty"`
	ResultLength      int                  `json:"result_length" jsonschema:"Result size in bytes."`
	ResultEvents      []toolResultEventOut `json:"result_events,omitempty"`
}

type toolResultEventOut struct {
	EventIndex        int    `json:"event_index"`
	AgentID           string `json:"agent_id,omitempty"`
	SubagentSessionID string `json:"subagent_session_id,omitempty"`
	Status            string `json:"status,omitempty"`
	Content           string `json:"content"`
	ContentLength     int    `json:"content_length"`
	Truncated         bool   `json:"truncated,omitempty"`
	ResultCursor      string `json:"result_cursor,omitempty"`
}

type toolCallsOut struct {
	ToolCalls  []toolCallOut `json:"tool_calls"`
	Omitted    int           `json:"omitted,omitempty"`
	Total      *int          `json:"total,omitzero"`
	NextCursor *int          `json:"next_cursor,omitempty"`
}

func (t *toolset) toolCalls(
	ctx context.Context, _ *mcp.CallToolRequest, in toolCallsIn,
) (*mcp.CallToolResult, toolCallsOut, error) {
	if in.ResultCursor != "" {
		return t.toolResultContinuation(ctx, in)
	}
	if in.Cursor < 0 {
		return nil, toolCallsOut{}, errors.New("cursor must not be negative")
	}
	detail, err := t.resolveSession(ctx, in.SessionID)
	if err != nil {
		return nil, toolCallsOut{}, err
	}
	in.SessionID = detail.ID
	list, err := t.svc.ToolCalls(ctx, detail.ID)
	if err != nil {
		return nil, toolCallsOut{}, err
	}
	type positionedCall struct {
		service.ToolCall
		position int
	}
	matching := make([]positionedCall, 0, len(list.ToolCalls))
	positions := make(map[int]int)
	for _, tc := range list.ToolCalls {
		pos := positions[tc.Ordinal]
		positions[tc.Ordinal]++
		if in.Category == "" || strings.EqualFold(tc.Category, in.Category) {
			matching = append(matching, positionedCall{tc, pos})
		}
	}
	limit := toolCallLimit(in)
	maxChars := clampLimit(in.MaxInputChars, defaultToolInputChars, maxToolInputChars)
	start := min(in.Cursor, len(matching))
	end := min(start+limit, len(matching))
	out := toolCallsOut{
		ToolCalls: make([]toolCallOut, 0, end-start),
		Total:     new(len(matching)),
	}
	results := make(map[int]db.Message)
	if in.IncludeResults {
		for _, tc := range matching[start:end] {
			if _, ok := results[tc.Ordinal]; ok {
				continue
			}
			zero := 0
			page, err := t.svc.Messages(ctx, in.SessionID, service.MessageFilter{Around: &tc.Ordinal, Before: &zero, After: &zero})
			if err != nil {
				return nil, toolCallsOut{}, err
			}
			if len(page.Messages) != 1 || page.Messages[0].Ordinal != tc.Ordinal {
				return nil, toolCallsOut{}, fmt.Errorf("%w: cited message no longer exists", service.ErrSourceChanged)
			}
			page.Messages[0].ToolCalls = service.ProviderToolCalls(page.Messages[0].ToolCalls)
			results[tc.Ordinal] = page.Messages[0]
		}
	}
	for _, tc := range matching[start:end] {
		call, err := toolCallPage(tc.ToolCall, tc.position, results[tc.Ordinal], in, maxChars)
		if err != nil {
			return nil, toolCallsOut{}, err
		}
		out.ToolCalls = append(out.ToolCalls, call)
	}
	if end < len(matching) {
		out.NextCursor = &end
	}
	if !fitsResponse(ctx, out) {
		items := out.ToolCalls
		n := fitPrefix(len(items), func(k int) bool {
			out.ToolCalls = items[:k]
			out.Omitted = len(items) - k
			out.NextCursor = nil
			if next := start + max(k, 1); next < len(matching) {
				out.NextCursor = &next
			}
			return fitsResponse(ctx, out)
		})
		if n == 0 {
			out.Omitted = len(items) - 1
			first := matching[start]
			if !fitToolCall(ctx, &out, first.ToolCall, first.position, results[first.Ordinal], in, maxChars) {
				return nil, toolCallsOut{}, errors.New("tool call metadata exceeds response budget")
			}
		}
	}
	return nil, out, nil
}

// resultBoundaries lists the result lengths where continuation fields change:
// the summary's and each saved event's masked length, within the result limit.
func resultBoundaries(m db.Message, position int, in toolCallsIn) []int {
	maxResult := clampLimit(in.MaxResultChars, 1000, 10000)
	boundaries := []int{1, maxResult + 1}
	if in.IncludeResults {
		stored := m.ToolCalls[position]
		texts := []string{stored.ResultContent}
		for _, ev := range stored.ResultEvents {
			texts = append(texts, ev.Content)
		}
		for _, text := range texts {
			if n := utf8.RuneCountInString(secrets.RedactJSON(text)); n > 1 && n <= maxResult {
				boundaries = append(boundaries, n)
			}
		}
	}
	slices.Sort(boundaries)
	return boundaries
}

// fitToolCall searches between result lengths where continuation fields change.
func fitToolCall(ctx context.Context, out *toolCallsOut, tc service.ToolCall, position int, m db.Message, in toolCallsIn, maxInput int) bool {
	boundaries := resultBoundaries(m, position, in)
	best := 0
	build := func(resultChars, inputChars int) bool {
		narrow := in
		narrow.MaxResultChars = resultChars
		call, _ := toolCallPage(tc, position, m, narrow, inputChars)
		out.ToolCalls = []toolCallOut{call}
		return fitsResponse(ctx, out)
	}
	for i := 0; i+1 < len(boundaries); i++ {
		lo, hi := boundaries[i], boundaries[i+1]-1
		if lo > hi || !build(lo, 1) {
			continue
		}
		k := fitPrefix(hi-lo, func(k int) bool { return build(lo+k, 1) })
		best = lo + k
	}
	if best == 0 {
		return false
	}
	fitPrefix(maxInput-1, func(k int) bool { return build(best, k+1) })
	return true
}

func (t *toolset) toolResultContinuation(ctx context.Context, in toolCallsIn) (*mcp.CallToolResult, toolCallsOut, error) {
	cursor, err := decodeToolResultCursor(in.ResultCursor)
	if err != nil {
		return nil, toolCallsOut{}, errors.New("invalid result_cursor")
	}
	detail, err := t.resolveSession(ctx, in.SessionID)
	if err != nil {
		return nil, toolCallsOut{}, err
	}
	if cursor.SessionID != detail.ID {
		return nil, toolCallsOut{}, errors.New("invalid result_cursor")
	}
	if cursor.Event != nil && cursor.Version == 1 {
		return nil, toolCallsOut{}, fmt.Errorf("%w: result changed; restart from get_tool_calls with include_results", service.ErrSourceChanged)
	}
	zero := 0
	page, err := t.svc.Messages(ctx, detail.ID, service.MessageFilter{Around: &cursor.Ordinal, Before: &zero, After: &zero})
	if err != nil {
		return nil, toolCallsOut{}, err
	}
	if len(page.Messages) != 1 || page.Messages[0].Ordinal != cursor.Ordinal {
		return nil, toolCallsOut{}, fmt.Errorf("%w: cited message no longer exists", service.ErrSourceChanged)
	}
	calls := service.ProviderToolCalls(page.Messages[0].ToolCalls)
	if cursor.Position >= len(calls) {
		return nil, toolCallsOut{}, fmt.Errorf("%w: cited tool call no longer exists", service.ErrSourceChanged)
	}
	call, err := continueToolResult(ctx, cursor, calls[cursor.Position], clampLimit(in.MaxResultChars, 1000, 10000))
	if err != nil {
		return nil, toolCallsOut{}, err
	}
	return nil, toolCallsOut{ToolCalls: []toolCallOut{call}}, nil
}

// toolCallPage builds one call's page: its masked input cut to inputChars and,
// when requested, its result text cut to in.MaxResultChars.
func toolCallPage(tc service.ToolCall, position int, m db.Message, in toolCallsIn, inputChars int) (toolCallOut, error) {
	input, partial := redactToolInput(tc.InputJSON, inputChars)
	input, cut := truncate(input, inputChars)
	call := toolCallOut{
		Ordinal: tc.Ordinal, Timestamp: tc.Timestamp,
		ToolName: tc.ToolName, Category: new(tc.Category),
		Input: new(input), InputTruncated: cut || partial,
		SkillName: tc.SkillName, SubagentSessionID: tc.SubagentSessionID,
		ResultLength: tc.ResultLength,
	}
	if in.IncludeResults {
		return call, fillToolResult(&call, m, tc, position, in)
	}
	return call, nil
}

// toolCallLimit is the page size: a page with results defaults to one call.
func toolCallLimit(in toolCallsIn) int {
	def := defaultToolCallLimit
	if in.IncludeResults {
		def = defaultResultToolCallLimit
	}
	return clampLimit(in.Limit, def, maxToolCallLimit)
}

// fillToolResult checks that the stored call is the one cited and adds its
// masked summary and saved events to call.
func fillToolResult(call *toolCallOut, m db.Message, tc service.ToolCall, position int, in toolCallsIn) error {
	if position >= len(m.ToolCalls) {
		return fmt.Errorf("%w: cited tool call no longer matches", service.ErrSourceChanged)
	}
	stored := m.ToolCalls[position]
	if m.Timestamp != tc.Timestamp || stored.ToolUseID != tc.ToolUseID || stored.ToolName != tc.ToolName || stored.Category != tc.Category || stored.InputJSON != tc.InputJSON || stored.SkillName != tc.SkillName || stored.SubagentSessionID != tc.SubagentSessionID || stored.ResultContentLength != tc.ResultLength {
		return fmt.Errorf("%w: cited tool call no longer matches", service.ErrSourceChanged)
	}
	base := toolResultCursor{Version: toolResultCursorVersion, SessionID: in.SessionID, Ordinal: tc.Ordinal, Position: position}
	maxChars := clampLimit(in.MaxResultChars, 1000, 10000)
	summary := secrets.RedactJSON(stored.ResultContent)
	var err error
	call.Result, call.ResultTruncated, call.ResultCursor, err = firstResultPage(base, nil, summary, maxChars)
	if err != nil {
		return err
	}
	if sole, ok := db.SoleToolResultContent(stored.ResultEvents); ok && len(stored.ResultEvents) == 1 && sole.AgentID == "" && sole.SubagentSessionID == "" && sole.Status == "" && sole.Content == stored.ResultContent {
		return nil
	}
	for _, ev := range stored.ResultEvents {
		if ev.Content != "" || ev.Status != "" {
			event, err := resultEventPage(base, ev, maxChars)
			if err != nil {
				return err
			}
			call.ResultEvents = append(call.ResultEvents, event)
		}
	}
	return nil
}

// firstResultPage returns the first maxChars of masked text and the cursor
// that continues it, or none when the text fits.
func firstResultPage(base toolResultCursor, event *db.ToolResultEvent, text string, maxChars int) (string, bool, string, error) {
	page, cut := truncatePage(text, maxChars)
	if !cut {
		return page, false, "", nil
	}
	if event != nil {
		base.Version = 2
		base.Event = &event.EventIndex
	}
	base.Digest = resultDigest(text, event)
	base.Offset = utf8.RuneCountInString(page)
	cursor, err := encodeToolResultCursor(base)
	return page, true, cursor, err
}

func resultEventPage(base toolResultCursor, ev db.ToolResultEvent, maxChars int) (toolResultEventOut, error) {
	out := toolResultEventOut{EventIndex: ev.EventIndex, AgentID: ev.AgentID, SubagentSessionID: ev.SubagentSessionID, Status: ev.Status, ContentLength: ev.ContentLength}
	var err error
	out.Content, out.Truncated, out.ResultCursor, err = firstResultPage(base, &ev, secrets.RedactJSON(ev.Content), maxChars)
	return out, err
}

// continueToolResult returns the next chunk of the one summary or event the
// cursor names, once its masked text still matches the cursor's digest.
func continueToolResult(ctx context.Context, cursor toolResultCursor, tc db.ToolCall, maxChars int) (toolCallOut, error) {
	call := toolCallOut{Ordinal: cursor.Ordinal, ToolName: tc.ToolName, ResultLength: tc.ResultContentLength}
	text, event := secrets.RedactJSON(tc.ResultContent), toolResultEventOut{}
	var selected *db.ToolResultEvent
	if cursor.Event != nil {
		i := slices.IndexFunc(tc.ResultEvents, func(ev db.ToolResultEvent) bool { return ev.EventIndex == *cursor.Event })
		if i < 0 {
			return call, fmt.Errorf("%w: cited result event no longer exists", service.ErrSourceChanged)
		}
		ev := tc.ResultEvents[i]
		selected = &ev
		text = secrets.RedactJSON(ev.Content)
		event = toolResultEventOut{EventIndex: ev.EventIndex, AgentID: ev.AgentID, SubagentSessionID: ev.SubagentSessionID, Status: ev.Status, ContentLength: ev.ContentLength}
	}
	if !bytes.Equal(cursor.Digest, resultDigest(text, selected)) {
		return call, fmt.Errorf("%w: result changed; restart from get_tool_calls with include_results", service.ErrSourceChanged)
	}
	runes := []rune(text)
	if cursor.Offset >= len(runes) {
		return call, errors.New("invalid result_cursor offset")
	}
	// page places s, and the cursor that follows it, where the cursor names.
	page := func(s string) (toolCallOut, error) {
		next, after := "", cursor
		after.Offset += utf8.RuneCountInString(s)
		if after.Offset < len(runes) {
			var err error
			if next, err = encodeToolResultCursor(after); err != nil {
				return call, err
			}
		}
		out := call
		if cursor.Event == nil {
			out.Result, out.ResultTruncated, out.ResultCursor = s, next != "", next
			return out, nil
		}
		ev := event
		ev.Content, ev.Truncated, ev.ResultCursor = s, next != "", next
		out.ResultEvents = []toolResultEventOut{ev}
		return out, nil
	}
	window := wholePrefix(string(runes[cursor.Offset:]), maxChars)
	chunk := fitText(window, responseBudget(ctx), func(s string) any {
		// The final page call below returns a cursor error.
		out, _ := page(s)
		return toolCallsOut{ToolCalls: []toolCallOut{out}}
	})
	return page(chunk)
}

const toolResultCursorVersion = 1

// toolResultCursor binds a continuation to the exact masked text it pages
// through, by digest, so unrelated transcript growth does not invalidate it.
type toolResultCursor struct {
	Version   int    `json:"v"`
	SessionID string `json:"i"`
	Digest    []byte `json:"d"`
	Ordinal   int    `json:"o"`
	Position  int    `json:"c"`
	Event     *int   `json:"e,omitempty"`
	Offset    int    `json:"p"`
}

func resultDigest(text string, ev *db.ToolResultEvent) []byte {
	h := sha256.New()
	if ev != nil {
		fmt.Fprintf(h, "%q", []string{ev.AgentID, ev.SubagentSessionID})
	}
	h.Write([]byte(text))
	return h.Sum(nil)
}

func encodeToolResultCursor(cursor toolResultCursor) (string, error) {
	raw, err := json.Marshal(cursor)
	if err != nil {
		return "", fmt.Errorf("encode result_cursor: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func decodeToolResultCursor(raw string) (toolResultCursor, error) {
	payload, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return toolResultCursor{}, errors.New("invalid result_cursor")
	}
	var cursor toolResultCursor
	if err := json.Unmarshal(payload, &cursor); err != nil || (cursor.Version != 1 && (cursor.Version != 2 || cursor.Event == nil)) || cursor.SessionID == "" || len(cursor.Digest) != sha256.Size || cursor.Ordinal < 0 || cursor.Position < 0 || (cursor.Event != nil && *cursor.Event < 0) || cursor.Offset <= 0 {
		return toolResultCursor{}, errors.New("invalid result_cursor")
	}
	return cursor, nil
}

// redactToolInput masks secrets in each decoded JSON string of a tool input,
// so JSON escapes inside a multiline private key cannot hide it from the
// scanner. A string that itself holds a JSON object or array, such as a JSON
// file passed to Write, is masked as JSON too. Everything between strings is
// copied as stored. It stops once the output passes maxChars plus some slack,
// and when decoding fails partway it keeps only the checked prefix; both
// report partial. Input that is not JSON at all is masked as plain text.
func redactToolInput(raw string, maxChars int) (string, bool) {
	return secrets.RedactJSONPrefix(raw, utf8.UTFMax*maxChars+redactSlackChars)
}

// --- get_recent_edits and get_recent_reads ---

type recentFilesIn struct {
	Path    string `json:"path,omitempty" jsonschema:"Case-insensitive file path substring, e.g. internal/mcp/server.go. Omit to match all paths."`
	Project string `json:"project,omitempty" jsonschema:"Restrict to one project."`
	Limit   int    `json:"limit,omitempty" jsonschema:"Max files, default 10, max 50."`
	Cursor  int    `json:"cursor,omitempty" jsonschema:"Pagination cursor from a previous next_cursor."`
}

type recentFilesOut struct {
	Files      []analyticsdb.FileActivity `json:"files" jsonschema:"Paths ordered by latest activity, up to 20 calls each, newest first."`
	NextCursor *int                       `json:"next_cursor,omitempty"`
}

func (t *toolset) recentEdits(
	ctx context.Context, _ *mcp.CallToolRequest, in recentFilesIn,
) (*mcp.CallToolResult, recentFilesOut, error) {
	return t.recentFilePage(ctx, in, "")
}

func (t *toolset) recentReads(
	ctx context.Context, _ *mcp.CallToolRequest, in recentFilesIn,
) (*mcp.CallToolResult, recentFilesOut, error) {
	return t.recentFilePage(ctx, in, "Read")
}

func (t *toolset) recentFilePage(
	ctx context.Context, in recentFilesIn, category string,
) (*mcp.CallToolResult, recentFilesOut, error) {
	if in.Cursor < 0 {
		return nil, recentFilesOut{}, errors.New("cursor must not be negative")
	}
	if utf8.RuneCountInString(in.Path) > maxRecentPathLength {
		return nil, recentFilesOut{}, fmt.Errorf("path must be at most %d characters", maxRecentPathLength)
	}
	res, err := t.svc.RecentFileActivity(ctx, service.RecentFileActivityFilter{
		Project:  in.Project,
		Search:   in.Path,
		Category: category,
		Limit:    clampLimit(in.Limit, defaultRecentFilesLimit, maxRecentFilesLimit),
		Offset:   in.Cursor,
	})
	if err != nil {
		return nil, recentFilesOut{}, err
	}
	out := recentFilesOut{Files: res.Files}
	if out.Files == nil {
		out.Files = []analyticsdb.FileActivity{}
	}
	files := out.Files
	fits := func(n int) bool {
		out.Files = files[:n]
		out.NextCursor = nil
		if res.HasMore || n < len(files) {
			out.NextCursor = new(in.Cursor + n)
		}
		return fitsResponse(ctx, out)
	}
	fitRows(len(files), fits)
	return nil, out, nil
}

// --- get_session_commits ---

type sessionCommitsIn struct {
	SessionID string `json:"session_id" jsonschema:"A full stored session ID or a raw UUID that matches one session."`
}

func (t *toolset) sessionCommits(
	ctx context.Context, _ *mcp.CallToolRequest, in sessionCommitsIn,
) (*mcp.CallToolResult, *annotationdb.SessionCommitList, error) {
	detail, err := t.resolveSession(ctx, in.SessionID)
	if err != nil {
		return nil, nil, err
	}
	res, err := t.svc.SessionCommits(ctx, detail.ID)
	return nil, res, err
}

// --- get_commit_sessions ---

type commitSessionsOut struct {
	NextCursor                     *int `json:"next_cursor,omitempty"`
	annotationdb.CommitSessionList `json:",inline"`
}

type commitSessionsIn struct {
	Cursor int      `json:"cursor,omitempty" jsonschema:"Resume from next_cursor."`
	SHAs   []string `json:"shas" jsonschema:"1 to 200 commit SHAs or prefixes, each 7 to 64 hexadecimal characters."`
	Origin string   `json:"origin,omitempty" jsonschema:"Git remote URL or host/path to match."`
}

func (t *toolset) commitSessions(
	ctx context.Context, _ *mcp.CallToolRequest, in commitSessionsIn,
) (*mcp.CallToolResult, *commitSessionsOut, error) {
	res, err := t.svc.CommitSessions(ctx, in.SHAs, in.Origin)
	if err != nil {
		return nil, nil, err
	}
	total := 0
	for _, c := range res.Commits {
		total += max(1, len(c.Links))
	}
	out := &commitSessionsOut{}
	err = fitPage(ctx, in.Cursor, total, &out.NextCursor, func(w rowWindow) any {
		out.Commits = make([]annotationdb.CommitSessionMatch, 0, len(res.Commits))
		for _, c := range res.Commits {
			if len(c.Links) == 0 {
				out.Commits = append(out.Commits, takeRows(&w, []annotationdb.CommitSessionMatch{c})...)
				continue
			}
			c.Links = takeRows(&w, c.Links)
			if len(c.Links) > 0 {
				out.Commits = append(out.Commits, c)
			}
		}
		return out
	})
	return nil, out, err
}

// --- get_child_sessions ---

type childSessionsIn struct {
	Cursor    int    `json:"cursor,omitempty" jsonschema:"Resume from next_cursor."`
	SessionID string `json:"session_id" jsonschema:"A full stored session ID or a raw UUID that matches one session."`
}

type childSession struct {
	sessionRow   `json:",inline"`
	Relationship string `json:"relationship,omitempty" jsonschema:"How the child relates to its parent, such as subagent or fork."`
}

type childSessionsOut struct {
	NextCursor *int           `json:"next_cursor,omitempty"`
	Sessions   []childSession `json:"sessions"`
}

func (t *toolset) childSessions(
	ctx context.Context, _ *mcp.CallToolRequest, in childSessionsIn,
) (*mcp.CallToolResult, childSessionsOut, error) {
	detail, err := t.resolveSession(ctx, in.SessionID)
	if err != nil {
		return nil, childSessionsOut{}, err
	}
	children, err := t.svc.ChildSessions(ctx, detail.ID)
	if err != nil {
		return nil, childSessionsOut{}, err
	}
	out := childSessionsOut{}
	err = fitPage(ctx, in.Cursor, len(children), &out.NextCursor, func(w rowWindow) any {
		rows := takeRows(&w, children)
		out.Sessions = make([]childSession, 0, len(rows))
		for _, s := range rows {
			out.Sessions = append(out.Sessions, childSession{sessionRow: toSessionRow(s), Relationship: s.RelationshipType})
		}
		return out
	})
	return nil, out, err
}
