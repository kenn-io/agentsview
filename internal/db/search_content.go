package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"regexp/syntax"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/mattn/go-sqlite3"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/searchtext"
	"go.kenn.io/agentsview/internal/secrets"
	"go.kenn.io/agentsview/internal/stringutil"
	"go.kenn.io/kit/textcut"
)

// DefaultContentSearchLimit and MaxContentSearchLimit bound result pages.
const (
	DefaultContentSearchLimit = 50
	MaxContentSearchLimit     = 500
	ContentSnippetRadius      = 60 // chars of context on each side of a match
)

// contentScanTimeout stops a keyword search so it frees its reader connection.
var contentScanTimeout = 2 * time.Minute

const ContentScanDeadlineHeader = "X-AgentsView-Content-Scan-Deadline"

type contentScanBudgetKey struct{}

type contentScanBudget struct {
	mu       sync.Mutex
	deadline time.Time
	wait     time.Duration
}

// WithContentScanBudget shares the first keyword deadline across searches.
func WithContentScanBudget(ctx context.Context) context.Context {
	if _, ok := ctx.Value(contentScanBudgetKey{}).(*contentScanBudget); ok {
		return ctx
	}
	return context.WithValue(ctx, contentScanBudgetKey{}, &contentScanBudget{})
}

// ContentScanWait reports time spent waiting for reader slots.
func ContentScanWait(ctx context.Context) time.Duration {
	budget, _ := ctx.Value(contentScanBudgetKey{}).(*contentScanBudget)
	if budget == nil {
		return 0
	}
	budget.mu.Lock()
	defer budget.mu.Unlock()
	return budget.wait
}

// ContentScanDeadline reports the keyword deadline once a scan has started.
func ContentScanDeadline(ctx context.Context) time.Time {
	budget, _ := ctx.Value(contentScanBudgetKey{}).(*contentScanBudget)
	if budget == nil {
		return time.Time{}
	}
	budget.mu.Lock()
	defer budget.mu.Unlock()
	return budget.deadline
}

// SetContentScanDeadline records a deadline received from the local daemon.
func SetContentScanDeadline(ctx context.Context, deadline time.Time) {
	budget, _ := ctx.Value(contentScanBudgetKey{}).(*contentScanBudget)
	if budget == nil || deadline.IsZero() {
		return
	}
	budget.mu.Lock()
	defer budget.mu.Unlock()
	if budget.deadline.IsZero() || deadline.Before(budget.deadline) {
		budget.deadline = deadline
	}
}

// WithContentScanDeadline bounds a local keyword search and its follow-ups.
func WithContentScanDeadline(ctx context.Context) (context.Context, context.CancelFunc) {
	deadline := ContentScanDeadline(ctx)
	if deadline.IsZero() {
		deadline = time.Now().Add(contentScanTimeout)
		SetContentScanDeadline(ctx, deadline)
		if shared := ContentScanDeadline(ctx); !shared.IsZero() {
			deadline = shared
		}
	}
	return context.WithDeadline(ctx, deadline)
}

// ContentSearchFilter parameterises SearchContent. Session-scoping fields
// mirror SessionFilter; they are mapped through buildSessionFilter so the
// include-children / one-shot / orphan logic is shared, not reimplemented.
type ContentSearchFilter struct {
	Pattern       string
	Mode          string   // "substring" (default) | "regex" | "literal" | "fts" | "terms" | "semantic" | "hybrid"
	KeywordOnly   bool     // internal hybrid keyword leg; skips the semantic index
	Sources       []string // subset of {"messages","thinking","tool_input","tool_result"}
	ExcludeSystem bool

	// FailedOnly keeps tool results whose recorded status is "errored".
	// Results stored without a status cannot qualify. Tool keeps tool inputs
	// and results of calls with this exact tool name. Both narrow Sources to
	// the tool sources (see ApplyToolFilters).
	FailedOnly bool
	Tool       string
	// Operation keeps tool inputs of calls in one normalized file-operation
	// category: "write" (Edit, Write) or "read" (Read). It searches tool_input
	// only and cannot combine with FailedOnly (see ApplyToolFilters).
	Operation string

	Project, ExcludeProject, Machine, Agent           string
	SessionID, GitBranchExact                         string
	Date, DateFrom, DateTo, Timezone, ActiveSince     string
	IncludeChildren, IncludeAutomated, IncludeOneShot bool
	// ExcludeActiveSince drops sessions whose last activity is after this
	// instant before LIMIT. The zero time disables the filter.
	ExcludeActiveSince time.Time
	// ExcludeSessionIDs drops matches from these session IDs before LIMIT,
	// so a live conversation cannot fill the result page. Empty entries are
	// ignored; unknown IDs are a no-op.
	ExcludeSessionIDs []string
	// GitBranch is a branchListSep-joined list of opaque (project, branch) tokens (EncodeBranchFilterToken).
	GitBranch string

	// Scope governs visibility for terms, semantic, hybrid, and explicit lexical searches:
	// "top" drops subordinate units (sidechain runs, subagent/fork
	// sessions), "subordinate" keeps only them, and "all" (or "") keeps
	// both. Explicit scope supersedes IncludeChildren; blank lexical scope
	// and FTS keep honoring it. Validation happens at the API/CLI boundary and
	// an unknown value here is a SearchInputError.
	Scope string

	// RevealSecrets returns raw snippets. It defaults false so snippets are
	// secret-redacted unless a caller (the localhost-gated reveal path)
	// explicitly opts out; a forgotten flag fails safe.
	RevealSecrets bool

	Limit  int
	Cursor int

	// Candidates, when set, makes mode "semantic" and "hybrid" keep
	// fetching vector candidates while fewer than Limit units pass the
	// filters, until the vector index runs out or the candidate cap stops
	// the search. It records which of the two happened. Multi-concept
	// search sets it on each concept's search to tell a complete short
	// result from a truncated one.
	Candidates *VectorCandidates
}

// VectorCandidates reports how a semantic search's vector candidate fetch
// ended.
type VectorCandidates struct {
	// Exhausted is true when the vector index had no candidates beyond the
	// ones fetched, so every eligible unit was considered.
	Exhausted bool
}

// ContentMatch is one matching message or tool call. Snippet is built from the
// full source field and, unless RevealSecrets is set, has any secret-shaped
// span overlapping the window masked (including secrets that extend past the
// window). The CLI sanitizes it for terminal display.
type ContentMatch struct {
	// WebURL is a client-derived browser link, never persisted.
	WebURL         string   `json:"web_url,omitempty"`
	SessionID      string   `json:"session_id"`
	Project        string   `json:"project"`
	Agent          string   `json:"agent"`
	Machine        string   `json:"machine"`
	SourceMachines []string `json:"source_machines,omitempty" doc:"Contributing hosted device machine IDs; omitted for sessions without hosted provenance."`
	DisplayName    *string  `json:"display_name"`
	Location       string   `json:"location" doc:"Where the match occurred: message, thinking, tool_input, or tool_result."`
	Role           string   `json:"role"`
	ToolName       string   `json:"tool_name,omitempty"`
	Ordinal        int      `json:"ordinal"`
	Timestamp      string   `json:"timestamp"`
	Snippet        string   `json:"snippet"`
	// FilePath and Outcome are the matched tool call's recorded file path and
	// observed outcome. They are filled only when the search sets Operation.
	FilePath string `json:"file_path,omitempty"`
	Outcome  string `json:"outcome,omitempty"`
	// MatchedWords counts the query words a ranked word search found.
	MatchedWords int `json:"matched_words" doc:"Number of retained query words the match holds in ranked word search; unquoted stop words are dropped, except in default SQLite searches containing Chinese, Japanese, or Korean text. Zero for other searches."`
	// Score is the searcher's relevance score for "semantic"/"hybrid" modes,
	// nil for the other modes which have no comparable ranking signal.
	Score *float64 `json:"score,omitempty"`
	// OrdinalRange is always present: [start, end] of the conversation unit
	// containing the anchor; [ordinal, ordinal] when the anchor is its own
	// unit. Ordinal stays the anchor in every mode.
	OrdinalRange [2]int `json:"ordinal_range"`
	// Subordinate marks a match whose unit is classified subordinate
	// (sidechain run, or subagent/fork session), in every mode.
	Subordinate bool `json:"subordinate,omitzero"`
	// Relationship and ParentSessionID carry the matched session's lineage
	// and Sidechain the anchor message's is_sidechain flag, populated in
	// every mode (enrichSemanticHits for semantic/hybrid,
	// deriveLexicalUnits for substring/regex/fts).
	Relationship    string `json:"relationship,omitempty"`
	ParentSessionID string `json:"parent_session_id,omitempty"`
	Sidechain       bool   `json:"is_sidechain,omitzero"`
	// System is the anchor message's persisted is_system flag: archived
	// system content such as hook output rather than conversation. It is
	// populated in every mode from the same lookups as Sidechain.
	System bool `json:"is_system,omitzero"`
	// ContextBefore and ContextAfter hold the N messages immediately before
	// and after this match's ordinal when the caller requested inline
	// context (ContentSearchRequest.Context > 0). Populated by
	// directBackend.SearchContent, not by the store itself; nil when
	// context was not requested. The anchor message (this match's own
	// ordinal) is excluded from both slices.
	ContextBefore []Message `json:"context_before,omitempty"`
	ContextAfter  []Message `json:"context_after,omitempty"`
	// TranscriptRevision identifies the exact stored transcript observed by
	// the storage query that produced this evidence. An empty value means the
	// backend cannot provide revision-bound evidence for this result.
	TranscriptRevision string `json:"transcript_revision,omitempty"`
	// ConceptEvidence holds each requested concept's strongest match in this
	// session, in request order. It is set only by multi-concept searches.
	ConceptEvidence []ConceptEvidence `json:"concept_evidence,omitempty"`
}

// ConceptEvidence is one concept's strongest semantic match in a session
// returned by a multi-concept search.
type ConceptEvidence struct {
	Concept      string  `json:"concept"`
	Ordinal      int     `json:"ordinal"`
	OrdinalRange [2]int  `json:"ordinal_range"`
	Snippet      string  `json:"snippet"`
	Score        float64 `json:"score"`
	// TranscriptRevision is the revision this concept's search observed. Each
	// concept is a separate query, so it can differ from the match's revision
	// when the session changed between them.
	TranscriptRevision string `json:"transcript_revision,omitempty"`
}

// ContentSearchPage is a page of matches with an optional next cursor.
type ContentSearchPage struct {
	Matches    []ContentMatch `json:"matches"`
	NextCursor int            `json:"next_cursor,omitempty"`
}

// SearchInputError marks a content-search failure caused by invalid user
// input (bad regex, unknown source, invalid mode) rather than an internal
// fault, so HTTP callers can map it to 400 instead of 500.
type SearchInputError struct{ Msg string }

func (e *SearchInputError) Error() string { return e.Msg }

func searchInputErrorf(format string, a ...any) error {
	return &SearchInputError{Msg: fmt.Sprintf(format, a...)}
}

// ContentSessionFilter maps a ContentSearchFilter's session-scoping fields to
// a SessionFilter. Mirroring session list: one-shot and automated sessions
// are excluded by default, and IncludeOneShot/IncludeAutomated opt them back
// in. Comprehensive secret coverage comes from the secrets subsystem
// (scanned over every session at sync), not from search defaults. Every
// backend's content-search scope uses this one mapping so it cannot drift.
func ContentSessionFilter(f ContentSearchFilter) SessionFilter {
	return SessionFilter{
		Project: f.Project, ExcludeProject: f.ExcludeProject,
		Machine: f.Machine, GitBranch: f.GitBranch, Agent: f.Agent,
		SessionID: f.SessionID, GitBranchExact: f.GitBranchExact,
		Date: f.Date, DateFrom: f.DateFrom, DateTo: f.DateTo,
		Timezone:           f.Timezone,
		ActiveSince:        f.ActiveSince,
		ExcludeActiveSince: f.ExcludeActiveSince,
		ExcludeOneShot:     !f.IncludeOneShot,
		ExcludeAutomated:   !f.IncludeAutomated,
		IncludeChildren:    f.IncludeChildren,
	}
}

// ContentSearchHasSessionScope reports whether session filters differ from the default scope.
func ContentSearchHasSessionScope(f ContentSearchFilter, dialect QueryDialect) bool {
	where, args := BuildContentScopeSQL(f, dialect)
	baseline, _ := BuildContentScopeSQL(ContentSearchFilter{Mode: f.Mode, Scope: f.Scope}, dialect)
	return where != baseline || len(args) > 0
}

// BuildContentScopeSQL returns the sessions-table WHERE clause that scopes a
// substring/regex/fts content search, without the ExcludeSessionIDs
// predicate (its bind syntax is backend-specific).
//
// Child sessions are hidden the same way the session list hides them, with
// one exception: naming an exact SessionID asks for that session whatever its
// relationship, so the child exclusion is dropped. Every other predicate
// (one-shot, automated, project, dates) still applies to the named session.
func BuildContentScopeSQL(
	f ContentSearchFilter, dialect QueryDialect,
) (string, []any) {
	sf := ContentSessionFilter(f)
	if f.Scope != "" && ContentSearchModeSupportsScope(f.Mode) {
		return BuildSessionBaseFilterSQL(SemanticContentSessionFilter(f), dialect)
	}
	if f.SessionID != "" {
		return BuildSessionBaseFilterSQL(sf, dialect)
	}
	// Activity belongs to each candidate, while metadata filters select the parent tree.
	sf.ExcludeActiveSince = time.Time{}
	b := NewQueryBuilder(dialect, 0)
	where := buildSessionFilterWithBuilder(sf, b, "")
	if !f.ExcludeActiveSince.IsZero() {
		where += " AND " + b.ExcludeActiveSincePredicate(f.ExcludeActiveSince)
	}
	return where, b.Args()
}

// sessionScopeSubquery returns "session_id IN (SELECT id FROM sessions
// WHERE <BuildContentScopeSQL where>)" plus its args, reusing the session
// filter machinery. The Limit/Cursor on the inner filter are irrelevant
// (no LIMIT in a SELECT id subquery), so they are left unset.
func sessionScopeSubquery(f ContentSearchFilter) (string, []any) {
	where, args := contentScopeWhere(f)
	return "session_id IN (SELECT id FROM sessions WHERE " + where + ")", args
}

// contentScopeWhere is the sessions-table WHERE clause, with its args, that
// selects the sessions a substring, regex, or fts search reads.
func contentScopeWhere(f ContentSearchFilter) (string, []any) {
	where, args := BuildContentScopeSQL(f, SQLiteQueryDialect())
	return AppendExcludeSessionIDs(where, args, "id", f.ExcludeSessionIDs)
}

// NormalizeExcludeSessionIDs trims, drops empty entries, and de-duplicates
// session IDs while preserving first-seen order. An empty result means no
// exclusion filter should be applied.
func NormalizeExcludeSessionIDs(ids []string) []string {
	if len(ids) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// AppendExcludeSessionIDs adds `<col> NOT IN (...)` to a WHERE clause using
// `?` placeholders (SQLite and ClickHouse). It is a no-op when ids is empty.
func AppendExcludeSessionIDs(
	where string, args []any, col string, ids []string,
) (string, []any) {
	ids = NormalizeExcludeSessionIDs(ids)
	if len(ids) == 0 {
		return where, args
	}
	ph, extra := InPlaceholders(ids)
	out := make([]any, 0, len(args)+len(extra))
	out = append(out, args...)
	out = append(out, extra...)
	return where + " AND " + col + " NOT IN " + ph, out
}

// SemanticContentSessionFilter maps a ContentSearchFilter for the
// semantic/hybrid session scope: the shared ContentSessionFilter mapping
// plus the child one-shot exemption (SessionFilter.ChildExemptOneShot) —
// child sessions must not be dropped by the one-shot gate in these modes,
// while top-level one-shots keep today's exclusion.
func SemanticContentSessionFilter(f ContentSearchFilter) SessionFilter {
	sf := ContentSessionFilter(f)
	sf.ChildExemptOneShot = true
	return sf
}

// semanticSessionScopeSubquery is sessionScopeSubquery minus the
// sidebar-child exclusion: semantic/hybrid unit visibility is governed by
// Scope (which supersedes IncludeChildren), so the hybrid FTS leg must see
// the same universe the vector leg does — every other predicate (project,
// agent, dates, automated, one-shot for top-level sessions) still applies
// to each session's own row.
func semanticContentScopeWhere(f ContentSearchFilter) (string, []any) {
	where, args := buildSessionBaseFilter(SemanticContentSessionFilter(f))
	return AppendExcludeSessionIDs(where, args, "id", f.ExcludeSessionIDs)
}

func semanticSessionScopeSubquery(f ContentSearchFilter) (string, []any) {
	where, args := semanticContentScopeWhere(f)
	return "session_id IN (SELECT id FROM sessions WHERE " + where + ")", args
}

// SearchContent runs a content search and returns a page of matches.
func (db *DB) SearchContent(
	ctx context.Context, f ContentSearchFilter,
) (ContentSearchPage, error) {
	if f.Limit <= 0 || f.Limit > MaxContentSearchLimit {
		f.Limit = DefaultContentSearchLimit
	}
	if f.Pattern == "" {
		return ContentSearchPage{}, nil
	}
	if err := ApplyToolFilters(&f); err != nil {
		return ContentSearchPage{}, err
	}
	if f.Mode != "semantic" && f.Mode != "fts" && (f.Mode != "hybrid" || f.KeywordOnly) {
		var cancel context.CancelFunc
		ctx, cancel = WithContentScanDeadline(ctx)
		defer cancel()
	}

	// Semantic and hybrid validate and default Sources themselves (messages
	// only) ahead of the substring/regex/fts source-set default just below,
	// which fills in tool_input/tool_result that neither mode supports.
	switch f.Mode {
	case "semantic":
		return db.searchContentSemantic(ctx, f)
	case "hybrid":
		return db.searchContentHybrid(ctx, f)
	case "terms":
		return db.searchContentTerms(ctx, f)
	}

	if err := ValidateContentSearchScope(f.Scope); err != nil {
		return ContentSearchPage{}, err
	}

	if len(f.Sources) == 0 {
		f.Sources = []string{"messages", "tool_input", "tool_result"}
		if f.Mode == "" || f.Mode == "substring" || f.Mode == "regex" || f.Mode == "literal" {
			f.Sources = append(f.Sources, "thinking")
		}
	}
	for _, s := range f.Sources {
		if s != "messages" && s != "thinking" && s != "tool_input" && s != "tool_result" {
			return ContentSearchPage{}, searchInputErrorf("search: unknown source %q", s)
		}
	}
	switch f.Mode {
	case "", "substring":
		if f.Operation != "" {
			return db.searchContentRegex(ctx, f)
		}
		return db.searchContentSubstring(ctx, f)
	case "regex":
		return db.searchContentRegex(ctx, f)
	case "literal":
		return db.searchContentMatched(ctx, f, LiteralMatcher(f.Pattern), [][]RegexText{LiteralRequiredText(f.Pattern)})
	case "fts":
		return db.searchContentFTS(ctx, f)
	default:
		return ContentSearchPage{}, searchInputErrorf(
			"search: invalid mode %q", f.Mode)
	}
}

func hasSource(f ContentSearchFilter, name string) bool {
	return slices.Contains(f.Sources, name)
}

// DialoguePredicate excludes standalone tool output from conversation searches.
func DialoguePredicate(alias string) string {
	return "(" + alias + ".role NOT IN ('user','assistant') OR " + alias + ".source_subtype <> '" + parser.SourceSubtypeToolResult + "')"
}

const (
	ToolOutputPredicate = "m.role IN ('user','assistant') AND m.source_subtype = '" + parser.SourceSubtypeToolResult + "'"
	MessageLocationSQL  = "CASE WHEN " + ToolOutputPredicate + " THEN 'tool_result' ELSE 'message' END"
)

// SearchToolOutput includes standalone output only when no call metadata is needed.
func (f ContentSearchFilter) SearchToolOutput() bool {
	return (f.Mode == "" || f.Mode == "substring" || f.Mode == "regex" || f.Mode == "literal") &&
		hasSource(f, "tool_result") && !f.FailedOnly && f.Tool == ""
}

// MessageRowPredicate returns an empty string when neither source reads messages.
func (f ContentSearchFilter) MessageRowPredicate() string {
	if hasSource(f, "messages") {
		if f.SearchToolOutput() {
			return "TRUE"
		}
		return DialoguePredicate("m")
	}
	if f.SearchToolOutput() {
		return ToolOutputPredicate
	}
	return ""
}

// FileOperationCategories maps a file operation to the stored tool call
// categories it covers.
func FileOperationCategories(operation string) ([]string, error) {
	switch operation {
	case "write":
		return []string{"Edit", "Write"}, nil
	case "read":
		return []string{"Read"}, nil
	}
	return nil, searchInputErrorf("search: invalid operation %q (want read or write)", operation)
}

// ApplyToolFilters checks FailedOnly, Tool, and Operation, and limits Sources
// to the tool sources they describe: tool results for FailedOnly, tool inputs
// and results for Tool, tool inputs for Operation. Only substring, regex, and literal
// search read those sources row by row.
func ApplyToolFilters(f *ContentSearchFilter) error {
	if !f.FailedOnly && f.Tool == "" && f.Operation == "" {
		return nil
	}
	if f.Operation != "" {
		if _, err := FileOperationCategories(f.Operation); err != nil {
			return err
		}
		if f.FailedOnly {
			return searchInputErrorf("search: operation searches tool input and failed searches tool results, so they cannot be combined")
		}
	}
	switch f.Mode {
	case "", "substring", "regex", "literal":
	default:
		return searchInputErrorf("search: failed, tool, and operation filters need substring, regex, or literal mode")
	}
	allowed := []string{"tool_input", "tool_result"}
	if f.FailedOnly {
		allowed = []string{"tool_result"}
	}
	if f.Operation != "" {
		allowed = []string{"tool_input"}
	}
	if len(f.Sources) == 0 {
		f.Sources = allowed
		return nil
	}
	for _, s := range f.Sources {
		if !slices.Contains(allowed, s) {
			return searchInputErrorf("search: failed, tool, and operation filters cannot search source %q", s)
		}
	}
	return nil
}

// toolResultLegacyBranches reports whether tool results stored on the call
// itself can match. They record no result status.
func (f ContentSearchFilter) toolResultLegacyBranches() bool { return !f.FailedOnly }

// imageTextBranches reports whether text read from result images can match.
// It records no result status. Tool filters apply through the owning call or
// event.
func (f ContentSearchFilter) imageTextBranches() bool { return !f.FailedOnly }

// toolCallFilterSQL narrows tool_calls rows aliased tc.
func toolCallFilterSQL(f ContentSearchFilter) (string, []any) {
	sql := ""
	var args []any
	if f.Tool != "" {
		sql += " AND tc.tool_name = ?"
		args = append(args, f.Tool)
	}
	// ApplyToolFilters validates the operation before search builds this filter.
	if categories, _ := FileOperationCategories(f.Operation); len(categories) > 0 {
		sql += " AND tc.category IN (?" + strings.Repeat(", ?", len(categories)-1) + ")"
		for _, c := range categories {
			args = append(args, c)
		}
	}
	return sql, args
}

// A tool_use_id can be empty or reused. Match an event (tre) to its call
// (tc) by the call's position in the session.
const toolResultPositionSQL = `tre.session_id = tc.session_id
	AND tre.tool_call_message_ordinal = mm.ordinal AND tre.call_index = tc.call_index`

// Only a content-bearing event replaces its call's stored result. A
// timing-only event leaves the result as the sole searchable payload.
const noToolResultEventsSQL = `NOT EXISTS (SELECT 1 FROM tool_result_events tre
	WHERE ` + toolResultPositionSQL + ` AND tre.content <> '')`

// Keep events whose owning call is missing.
const toolEventCallJoin = ` LEFT JOIN tool_calls tc ON tc.message_id = m.id
	AND tc.session_id = tre.session_id AND tc.call_index = tre.call_index`

// toolEventFilterSQL narrows tool_result_events rows aliased tre. An event
// names its tool only through its call, found by position: tool_use_id can be
// empty or reused within a session.
func toolEventFilterSQL(f ContentSearchFilter) (string, []any) {
	sql := ""
	var args []any
	if f.FailedOnly {
		sql += " AND tre.status = 'errored'"
	}
	if f.Tool != "" {
		sql += ` AND EXISTS (SELECT 1 FROM tool_calls ttc JOIN messages tm ON tm.id = ttc.message_id
			WHERE ttc.session_id = tre.session_id AND tm.ordinal = tre.tool_call_message_ordinal
			  AND ttc.call_index = tre.call_index AND ttc.tool_name = ?)`
		args = append(args, f.Tool)
	}
	return sql, args
}

// searchContentSubstring builds a UNION ALL across the selected sources
// with a case-insensitive substring predicate, scoped to qualifying sessions, ordered by
// recency then ordinal, fetching Limit+1 rows for cursor detection. A query
// of several words that can search messages also lists messages holding its
// words after those exact matches; a fully quoted query drops its quotes and
// matches its text only.
func (db *DB) searchContentSubstring(
	ctx context.Context, f ContentSearchFilter,
) (ContentSearchPage, error) {
	f, q, words := routeContentWords(f, true, messageFTSFold(ctx, db.getReader().QueryRowContext))
	if f.SessionID == "" {
		release, err := db.acquireContentScanLane(ctx)
		if err != nil {
			return ContentSearchPage{}, err
		}
		defer release()
	}
	// Literal word matches don't depend on the message word index.
	if q.literal {
		return db.searchContentWords(ctx, f, q, true)
	}
	if words && db.messageFTSRepairPending.Load() {
		return ContentSearchPage{}, ErrSearchRebuilding
	}
	if words && db.HasFTS(ctx) {
		return db.searchContentWordsOrSubstring(ctx, f, q)
	}
	return db.searchContentLiteral(ctx, f)
}

func (db *DB) searchContentWordsOrSubstring(ctx context.Context, f ContentSearchFilter, q contentWords) (ContentSearchPage, error) {
	page, err := db.searchContentWords(ctx, f, q, true)
	sqliteErr, ok := errors.AsType[sqlite3.Error](err)
	if !ok || sqliteErr.Code != sqlite3.ErrError || db.HasFTS(ctx) {
		return page, err
	}
	return db.searchContentLiteral(ctx, f)
}

func (db *DB) searchContentLiteral(ctx context.Context, f ContentSearchFilter) (ContentSearchPage, error) {
	matches, err := searchWithSubstringCandidates(ctx, db, f, [][]string{{f.Pattern}},
		func(tx *sql.Tx, candidates substringCandidateFilters) ([]ContentMatch, error) {
			matches, _, err := exactContentRows(ctx, tx, f, candidates, 0)
			return matches, err
		})
	if err != nil {
		return ContentSearchPage{}, err
	}
	return db.contentMatchPage(ctx, matches, f.Limit, f.Cursor)
}

// substringOrder sorts substring matches by session recency, then position.
// Snippet breaks ties only for image text; other rows are unique by src and row_id.
const substringOrder = "julianday(sort_ts) DESC, session_id ASC, ordinal ASC, src ASC, row_id ASC, snippet ASC"

// substringUnion selects matches from every chosen source in the sessions
// scope selects, or returns an empty query when no source is chosen. scope is
// a "session_id IN (...)" condition with its args.
func substringUnion(
	f ContentSearchFilter, scope string, scopeArgs []any, candidates substringCandidateFilters,
) (string, []any) {
	eventAnchorJoin := LexicalEventAnchorJoinSQL() + toolEventCallJoin

	b := NewQueryBuilder(SQLiteQueryDialect(), 0)
	contains := func(column string) string {
		return substringContainsPredicate(b, column, f.Pattern)
	}
	callSQL, callArgs := toolCallFilterSQL(f)
	eventSQL, eventArgs := toolEventFilterSQL(f)

	var branches []string

	// Non-image branches emit empty snippets. substringBatchRows fetches full
	// bodies for page rows so Go redaction sees whole secrets. Image text stays
	// for per-call ordering.

	sysPred := "1=1"
	if f.ExcludeSystem {
		sysPred = "m.is_system = 0 AND " +
			SystemPrefixSQL("m.content", "m.role")
	}
	if rows := f.MessageRowPredicate(); rows != "" && !candidates.message.empty {
		b.args = append(b.args, scopeArgs...)
		branches = append(branches, fmt.Sprintf(`
			SELECT m.session_id, s.project, s.agent,
				s.transcript_revision AS transcript_revision,
				`+MessageLocationSQL+` AS location,
				m.role AS role, '' AS tool_name, m.ordinal,
				COALESCE(m.timestamp,'') AS ts, '' AS snippet,
				COALESCE(s.ended_at, s.started_at, '') AS sort_ts,
				0 AS src, m.id AS row_id
			FROM messages m
			JOIN sessions s ON s.id = m.session_id
			WHERE m.%s AND %s%s AND %s`,
			scope+" AND "+LexicalAnchorScopeSQL(f, "s", "m", SQLiteQueryDialect()),
			contains("COALESCE(m.dialogue_text, m.content)"), candidates.message.sql, rows+" AND "+sysPred))
		b.args = append(b.args, candidates.message.args...)
	}
	if hasSource(f, "thinking") && !candidates.thinking.empty {
		b.args = append(b.args, scopeArgs...)
		branches = append(branches, fmt.Sprintf(`
			SELECT m.session_id, s.project, s.agent,
				s.transcript_revision AS transcript_revision,
				'thinking' AS location,
				m.role AS role, '' AS tool_name, m.ordinal,
				COALESCE(m.timestamp,'') AS ts, '' AS snippet,
				COALESCE(s.ended_at, s.started_at, '') AS sort_ts,
				4 AS src, m.id AS row_id
			FROM messages m JOIN sessions s ON s.id = m.session_id
			WHERE m.%s AND (%t OR m.dialogue_text IS NOT NULL OR NOT (%s)) AND %s%s AND %s`,
			scope+" AND "+LexicalAnchorScopeSQL(f, "s", "m", SQLiteQueryDialect()),
			!hasSource(f, "messages"), contains("m.content"), contains("m.thinking_text"), candidates.thinking.sql, sysPred))
		b.args = append(b.args, candidates.thinking.args...)
	}
	if hasSource(f, "tool_input") && !candidates.toolInput.empty {
		b.args = append(b.args, scopeArgs...)
		b.args = append(b.args, candidates.toolInput.args...)
		branches = append(branches, fmt.Sprintf(`
			SELECT tc.session_id, s.project, s.agent,
				s.transcript_revision AS transcript_revision,
				'tool_input' AS location,
				'assistant' AS role, tc.tool_name, mm.ordinal,
				COALESCE(mm.timestamp,'') AS ts, '' AS snippet,
				COALESCE(s.ended_at, s.started_at, '') AS sort_ts,
				1 AS src, tc.id AS row_id
			FROM tool_calls tc
			JOIN messages mm ON mm.id = tc.message_id
			JOIN sessions s ON s.id = tc.session_id
			WHERE tc.%s%s AND %s%s`,
			scope+" AND "+LexicalAnchorScopeSQL(f, "s", "mm", SQLiteQueryDialect()), candidates.toolInput.sql, contains("tc.input_json"), callSQL))
		b.args = append(b.args, callArgs...)
	}
	if hasSource(f, "tool_result") {
		if !candidates.toolResult.empty && f.toolResultLegacyBranches() {
			b.args = append(b.args, scopeArgs...)
			b.args = append(b.args, candidates.toolResult.args...)
			branches = append(branches, fmt.Sprintf(`
			SELECT tc.session_id, s.project, s.agent,
				s.transcript_revision AS transcript_revision,
				'tool_result' AS location,
				'assistant' AS role, tc.tool_name, mm.ordinal,
				COALESCE(mm.timestamp,'') AS ts, '' AS snippet,
				COALESCE(s.ended_at, s.started_at, '') AS sort_ts,
				2 AS src, tc.id AS row_id
			FROM tool_calls tc
			JOIN messages mm ON mm.id = tc.message_id
			JOIN sessions s ON s.id = tc.session_id
			WHERE tc.%s%s AND %s
			  AND `+noToolResultEventsSQL+`%s`,
				scope+" AND "+LexicalAnchorScopeSQL(f, "s", "mm", SQLiteQueryDialect()), candidates.toolResult.sql, contains("tc.result_content"), callSQL))
			b.args = append(b.args, callArgs...)
		}
		if !candidates.toolEvent.empty {
			b.args = append(b.args, scopeArgs...)
			b.args = append(b.args, candidates.toolEvent.args...)
			branches = append(branches, fmt.Sprintf(`
			SELECT tre.session_id, s.project, s.agent,
				s.transcript_revision AS transcript_revision,
				'tool_result' AS location,
				'assistant' AS role, COALESCE(tc.tool_name, '') AS tool_name,
				tre.tool_call_message_ordinal AS ordinal,
				COALESCE(tre.timestamp,'') AS ts, '' AS snippet,
				COALESCE(s.ended_at, s.started_at, '') AS sort_ts,
				3 AS src, tre.id AS row_id
			FROM tool_result_events tre
			JOIN sessions s ON s.id = tre.session_id
			`+eventAnchorJoin+`
			WHERE tre.%s%s AND %s%s`,
				scope+" AND "+LexicalAnchorScopeSQL(f, "s", "m", SQLiteQueryDialect()), candidates.toolEvent.sql, contains("tre.content"), eventSQL))
			b.args = append(b.args, eventArgs...)
		}
	}
	if f.MessageRowPredicate() != "" && (f.Mode == "" || f.Mode == "substring") {
		branches = append(branches, promptImageSearchBranch(f, scope, contains("c.text"), false))
		b.args = append(b.args, scopeArgs...)
	}
	if hasSource(f, "tool_result") && f.imageTextBranches() {
		// Both branches use the same predicate, once per call and once per event.
		image := NewQueryBuilder(SQLiteQueryDialect(), 0)
		imagePredicate := substringContainsPredicate(image, "c.text", f.Pattern)
		branches = append(branches, imageTextSearchBranches(f, scope, eventAnchorJoin, imagePredicate, false, callSQL, eventSQL)...)
		b.args = append(b.args, image.args...)
		b.args = append(b.args, scopeArgs...)
		b.args = append(b.args, callArgs...)
		b.args = append(b.args, image.args...)
		b.args = append(b.args, scopeArgs...)
		b.args = append(b.args, eventArgs...)
	}
	return strings.Join(branches, " UNION ALL "), b.args
}

// scanContentMatches runs query and assembles a ContentSearchPage, treating
// the (Limit+1)-th row as the cursor sentinel. Its FTS caller supplies the
// full message body directly so makeSnippet can redact whole secrets before
// windowing. Substring search fetches full bodies for page rows in
// substringBatchRows. A text column passes FTS per-term hits to makeSnippet. The last column is
// the matched word count. After truncation, deriveLexicalUnits assigns unit
// ranges and lineage to the page in O(page).
func (db *DB) scanContentMatches(
	ctx context.Context, query string, args []any, limit, cursor int,
	makeSnippet func(body, termHits string) string,
) (ContentSearchPage, error) {
	out, err := scanContentRows(ctx, db.getReader(), query, args, makeSnippet)
	if err != nil {
		return ContentSearchPage{}, err
	}
	return db.contentMatchPage(ctx, out, limit, cursor)
}

// scanContentRows reads the standard match columns, including the body and
// term hits supplied by the query. A count-only sentinel may have an empty
// body. Columns after the standard ones scan into extra, which holds the last
// row's values.
func scanContentRows(
	ctx context.Context, reader messageRowsQuerier, query string, args []any,
	makeSnippet func(body, termHits string) string, extra ...any,
) ([]ContentMatch, error) {
	rows, err := reader.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("content search: %w", err)
	}
	defer rows.Close()
	out := make([]ContentMatch, 0)
	for rows.Next() {
		var m ContentMatch
		var body, termHits string
		if err := rows.Scan(append([]any{
			&m.SessionID, &m.Project, &m.Agent,
			&m.TranscriptRevision,
			&m.Location, &m.Role, &m.ToolName, &m.Ordinal,
			&m.Timestamp, &body, &termHits, &m.MatchedWords,
		}, extra...)...); err != nil {
			return nil, fmt.Errorf("scan match: %w", err)
		}
		m.Snippet = makeSnippet(body, termHits)
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Close the cursor before deriving units (exhausting Next already
	// auto-closed it; this keeps the release explicit): deriveLexicalUnits
	// issues new queries, which must never wait on a connection this cursor
	// would otherwise still pin.
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("closing content matches: %w", err)
	}
	return out, nil
}

// contentMatchPage treats the (limit+1)-th match as the cursor sentinel and
// derives unit ranges for the rest.
func (db *DB) contentMatchPage(ctx context.Context, out []ContentMatch, limit, cursor int) (ContentSearchPage, error) {
	page := ContentSearchPage{Matches: out}
	if len(out) > limit {
		page.Matches = out[:limit]
		page.NextCursor = cursor + limit
	}
	if err := db.deriveLexicalUnits(ctx, page.Matches); err != nil {
		return ContentSearchPage{}, err
	}
	return page, nil
}

// searchContentTerms runs the terms-mode query against the SQLite archive.
func (db *DB) searchContentTerms(
	ctx context.Context, f ContentSearchFilter,
) (ContentSearchPage, error) {
	if err := ValidateTermsFilter(f); err != nil {
		return ContentSearchPage{}, err
	}
	terms := parseContentSearchTerms(f.Pattern, true)
	if len(terms) == 0 {
		return ContentSearchPage{}, nil
	}
	if f.SessionID == "" {
		release, err := db.acquireContentScanLane(ctx)
		if err != nil {
			return ContentSearchPage{}, err
		}
		defer release()
	}
	return searchWithTermsIndex(ctx, db, f, terms, func(tx *sql.Tx, indexed map[string]termsIndexEntry) (ContentSearchPage, error) {
		return db.termsSearchPage(ctx, tx, f, terms, indexed)
	})
}

// searchWithTermsIndex retries with a fresh snapshot if an import drops the index.
func searchWithTermsIndex(ctx context.Context, db *DB, f ContentSearchFilter, terms []string, search func(*sql.Tx, map[string]termsIndexEntry) (ContentSearchPage, error)) (ContentSearchPage, error) {
	return retryWhenSubstringIndexDropped(func() (ContentSearchPage, error) {
		snapshot, err := db.BeginMessageSnapshot(ctx)
		if err != nil {
			return ContentSearchPage{}, err
		}
		defer snapshot.Close()
		indexed, err := db.termsIndexQueries(ctx, snapshot.tx, f, terms)
		if err != nil {
			return ContentSearchPage{}, err
		}
		return search(snapshot.tx, indexed)
	})
}

// The subordinate walk falls back to the full query once the matches found so
// far project to fewer than the page needs within termsWalkMaxMessages.
var (
	termsWalkMaxMessages        = 163840
	termsWalkFirstBatchSessions = 256
)

func (db *DB) termsSearchPage(ctx context.Context, tx *sql.Tx, f ContentSearchFilter, terms []string, indexed map[string]termsIndexEntry) (ContentSearchPage, error) {
	if f.Cursor < 0 {
		f.Cursor = 0
	}
	anchor, ok := termsAnchorTerm(terms, indexed)
	scan := func() (ContentSearchPage, error) {
		query, args, err := buildTermsSearchSQL(f, terms, SQLiteQueryDialect())
		if err != nil {
			return ContentSearchPage{}, err
		}
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return ContentSearchPage{}, fmt.Errorf("terms search: %w", err)
		}
		defer rows.Close()
		var timestamp string
		return ScanTermsMatches(rows, f, terms, &timestamp, func() string { return timestamp })
	}
	if !ok {
		return scan()
	}
	where, scopeArgs := termsScopeSQL(f, SQLiteQueryDialect())
	full := func() (ContentSearchPage, error) {
		if indexed[anchor].hits > termsRareHits {
			var scopeMessages int64
			if err := tx.QueryRowContext(ctx, "SELECT COALESCE(SUM(message_count), 0) FROM sessions WHERE "+where, scopeArgs...).Scan(&scopeMessages); err != nil {
				return ContentSearchPage{}, fmt.Errorf("counting terms scope: %w", err)
			}
			selective, err := db.substringIndexSelective(ctx, tx, "message_trigram_fts", indexed[anchor].query, scopeMessages)
			if err != nil {
				return ContentSearchPage{}, err
			}
			if !selective {
				return scan()
			}
		}
		condition := "EXISTS (SELECT 1 FROM sessions WHERE id = m.session_id AND " + where + ")"
		query, args := buildTermsAnchorSQL(f, terms, anchor, indexed[anchor].query, condition, scopeArgs, false)
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return ContentSearchPage{}, fmt.Errorf("terms search: %w", err)
		}
		defer rows.Close()
		var timestamp string
		return ScanTermsMatches(rows, f, terms, &timestamp, func() string { return timestamp })
	}
	if indexed[anchor].hits <= termsRareHits {
		return full()
	}
	need := f.Cursor + f.Limit + 1
	if need <= f.Cursor {
		return full()
	}
	walkWhere := where
	if f.Scope == "subordinate" {
		walkWhere += " AND (" + SubordinateSessionSQL("sessions") + " OR EXISTS (SELECT 1 FROM messages WHERE session_id = sessions.id AND is_sidechain = 1))"
	} else {
		walkWhere += " AND NOT (" + SubordinateSessionSQL("sessions") + ")"
	}
	var misplaced int
	err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM sessions WHERE "+walkWhere+" AND ended_at IS NULL AND started_at IS NULL AND julianday(created_at) IS NOT NULL)", scopeArgs...).Scan(&misplaced)
	if err != nil {
		return ContentSearchPage{}, fmt.Errorf("checking terms session order: %w", err)
	}
	if misplaced != 0 {
		return full()
	}
	walk := func(walkWhereArg string, walkArgs []any) ([]ContentMatch, bool, error) {
		matches := make([]ContentMatch, 0)
		scanned := 0
		walkCapped := false
		// Within each scope, session recency and ID match the exchange order once
		// the created_at precondition holds.
		batchLimit := termsWalkFirstBatchSessions
		for _, dated := range []bool{true, false} {
			var lastID string
			var lastJD float64
			first := true
			for {
				query := "SELECT id, message_count"
				if dated {
					query += ", julianday(COALESCE(ended_at, started_at))"
				}
				query += " FROM sessions WHERE " + walkWhereArg
				args := append([]any(nil), walkArgs...)
				if dated {
					query += " AND julianday(COALESCE(ended_at, started_at)) IS NOT NULL"
					if !first {
						query += " AND julianday(COALESCE(ended_at, started_at)) <= ? AND (julianday(COALESCE(ended_at, started_at)) < ? OR id > ?)"
						args = append(args, lastJD, lastJD, lastID)
					}
					query += " ORDER BY julianday(COALESCE(ended_at, started_at)) DESC, id ASC LIMIT ?"
				} else {
					query += " AND julianday(COALESCE(ended_at, started_at)) IS NULL"
					if !first {
						query += " AND id > ?"
						args = append(args, lastID)
					}
					query += " ORDER BY id ASC LIMIT ?"
				}
				args = append(args, batchLimit)
				var ids []string
				err := func() error {
					rows, err := tx.QueryContext(ctx, query, args...)
					if err != nil {
						return fmt.Errorf("listing terms sessions: %w", err)
					}
					defer rows.Close()
					for rows.Next() {
						var id string
						var messages int
						if dated {
							err = rows.Scan(&id, &messages, &lastJD)
						} else {
							err = rows.Scan(&id, &messages)
						}
						if err != nil {
							return fmt.Errorf("scanning terms session: %w", err)
						}
						ids = append(ids, id)
						lastID = id
						scanned += max(messages, 1)
					}
					if err := rows.Err(); err != nil {
						return fmt.Errorf("listing terms sessions: %w", err)
					}
					return nil
				}()
				if err != nil {
					return nil, false, err
				}
				if len(ids) == 0 {
					break
				}
				scope, args, err := contentSessionScope(ids)
				if err != nil {
					return nil, false, err
				}
				batch := f
				batch.Cursor, batch.Limit = 0, need-len(matches)-1
				query, args = buildTermsAnchorSQL(batch, terms, anchor, indexed[anchor].query, "m."+scope, args, true)
				found, err := func() ([]ContentMatch, error) {
					rows, err := tx.QueryContext(ctx, query, args...)
					if err != nil {
						return nil, fmt.Errorf("terms search: %w", err)
					}
					defer rows.Close()
					var timestamp string
					return scanTermsMatches(rows, f, terms, &timestamp, func() string { return timestamp })
				}()
				if err != nil {
					return nil, false, err
				}
				matches = append(matches, found...)
				if len(matches) >= need {
					break
				}
				if len(ids) < batchLimit {
					break
				}
				if scanned >= termsWalkMaxMessages || len(matches)*termsWalkMaxMessages < need*scanned {
					walkCapped = true
					break
				}
				first = false
				batchLimit *= 2
			}
			if len(matches) >= need || walkCapped {
				break
			}
		}
		return matches, walkCapped, nil
	}
	matches, walkCapped, err := walk(walkWhere, scopeArgs)
	if err != nil {
		return ContentSearchPage{}, err
	}
	if walkCapped && len(terms) == 1 && len(matches) == 0 {
		hits, err := substringIndexHits(ctx, tx, "message_trigram_fts", indexed[anchor].query, int(substringMaterializeLimit)+1)
		if err != nil {
			return ContentSearchPage{}, err
		}
		if int64(hits) > substringMaterializeLimit {
			return full()
		}
		var ids []string
		err = func() error {
			rows, err := tx.QueryContext(ctx, `SELECT DISTINCT session_id FROM messages WHERE id IN (SELECT rowid FROM message_trigram_fts WHERE message_trigram_fts MATCH ?)`, indexed[anchor].query)
			if err != nil {
				return fmt.Errorf("listing terms candidate sessions: %w", err)
			}
			defer rows.Close()
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					return fmt.Errorf("scanning terms candidate session: %w", err)
				}
				ids = append(ids, id)
			}
			if err := rows.Err(); err != nil {
				return fmt.Errorf("listing terms candidate sessions: %w", err)
			}
			return nil
		}()
		if err != nil {
			return ContentSearchPage{}, err
		}
		scope, candidateArgs, err := contentSessionScope(ids)
		if err != nil {
			return ContentSearchPage{}, err
		}
		// Every matching exchange contains an indexed anchor message. Walking
		// its candidate sessions in the same order preserves pages and cursors.
		args := append(append([]any(nil), scopeArgs...), candidateArgs...)
		matches, walkCapped, err = walk(walkWhere+" AND "+strings.Replace(scope, "session_id", "id", 1), args)
		if err != nil {
			return ContentSearchPage{}, err
		}
	}

	if len(matches) < need {
		if walkCapped {
			return full()
		}
		if f.Scope != "top" && f.Scope != "subordinate" {
			sub := f
			sub.Scope = "subordinate"
			if len(matches) < f.Cursor {
				sub.Cursor = f.Cursor - len(matches)
			} else {
				sub.Cursor = 0
				sub.Limit = f.Limit - (len(matches) - f.Cursor)
			}
			// A zero-sized page cannot signal a next cursor, so fetch its probe row.
			if sub.Limit == 0 {
				sub.Limit = 1
			}
			page, err := db.termsSearchPage(ctx, tx, sub, terms, indexed)
			if err != nil {
				return ContentSearchPage{}, err
			}
			result := f.Page(append(matches[min(f.Cursor, len(matches)):], page.Matches...))
			if page.NextCursor != 0 {
				result.NextCursor = f.Cursor + f.Limit
			}
			return result, nil
		}
		return f.Page(matches[min(f.Cursor, len(matches)):]), nil
	}
	// need exceeds Cursor, so a full probe always contains the cursor.
	return f.Page(matches[f.Cursor:]), nil
}

// LegacyThinkingDedupe suppresses legacy thinking already matched as a message.
// Feed confirmed matches in message-before-thinking order, before paging.
// The zero value is ready to use.
type LegacyThinkingDedupe struct {
	lastMessage MessageRef
}

// Suppress records message matches and reports whether m is legacy thinking
// for the most recent message match.
func (d *LegacyThinkingDedupe) Suppress(m ContentMatch, legacyThinking bool) bool {
	ref := MessageRef{SessionID: m.SessionID, Ordinal: m.Ordinal}
	if m.Location == "message" {
		d.lastMessage = ref
	}
	return m.Location == "thinking" && legacyThinking && d.lastMessage == ref
}

// searchContentRegex compiles the pattern, narrows candidate rows with a
// substring index and an instr prefilter for required literals, then keeps
// RE2 matches. Patterns without usable literals scan candidate bodies.
func (db *DB) searchContentRegex(
	ctx context.Context, f ContentSearchFilter,
) (ContentSearchPage, error) {
	re, err := regexp.Compile(OperationPattern(f))
	if err != nil {
		return ContentSearchPage{}, searchInputErrorf("search: invalid regex: %v", err)
	}
	groups := requiredLiteralGroups(OperationPattern(f))
	for i := range groups {
		groups[i] = OperationLiterals(f, regexBodyLiterals(re, groups[i]))
	}
	return db.searchContentMatched(ctx, f, RegexMatcher(re), groups)
}

func (db *DB) searchContentMatched(ctx context.Context, f ContentSearchFilter, matcher ContentMatcher, groups [][]RegexText) (ContentSearchPage, error) {
	if f.SessionID == "" {
		release, err := db.acquireContentScanLane(ctx)
		if err != nil {
			return ContentSearchPage{}, err
		}
		defer release()
	}
	texts := make([][]string, len(groups))
	for i := range groups {
		texts[i] = regexLiteralTexts(groups[i])
	}
	var probe func(*sql.Tx) ([]ContentMatch, bool, error)
	// A common alternative can fill a page in recent sessions, while listing
	// its candidates across the whole archive can be much more expensive.
	// If the first batch doesn't fill the page, use the index as usual.
	if _, ok := substringIndexGroupsQuery(texts); len(texts) > 1 && ok && f.SessionID == "" {
		probe = func(tx *sql.Tx) ([]ContentMatch, bool, error) {
			sessions, err := newContentSessions(ctx, tx, f)
			if err != nil {
				return nil, false, err
			}
			page := regexPage{f: f, match: matcher}
			err = walkContentSessions(ctx, tx, substringCandidateFilters{sessions: sessions}, func(scope string, args []any) (bool, error) {
				rows, err := regexCandidateRows(ctx, tx, f, groups, scope, args, substringCandidateFilters{})
				if err != nil {
					return true, err
				}
				return true, page.read(rows)
			})
			return page.out, len(page.out) > f.Limit, err
		}
	}
	out, err := searchWithSubstringProbe(ctx, db, f, texts, probe,
		func(tx *sql.Tx, candidates substringCandidateFilters) ([]ContentMatch, error) {
			return db.matchSearchRows(ctx, tx, f, matcher, groups, candidates)
		})
	if err != nil {
		return ContentSearchPage{}, err
	}
	page := f.Page(out)
	if err := db.deriveLexicalUnits(ctx, page.Matches); err != nil {
		return ContentSearchPage{}, err
	}
	return page, nil
}

// ContentMatcher finds the first match in a candidate body. src is the row's
// source number, text is the string the match is in (body, or a decoded form
// of it), and [start,end) is the match within text.
type ContentMatcher func(src int, body string) (text string, start, end int, ok bool)

// RegexMatcher matches a compiled pattern against the stored body.
func RegexMatcher(re *regexp.Regexp) ContentMatcher {
	return func(_ int, body string) (string, int, int, bool) {
		loc := re.FindStringIndex(body)
		if loc == nil {
			return "", 0, 0, false
		}
		return body, loc[0], loc[1], true
	}
}

// LiteralMatcher matches pattern exactly, decoding JSON tool text with
// LiteralSpan.
func LiteralMatcher(pattern string) ContentMatcher {
	return func(src int, body string) (string, int, int, bool) {
		return LiteralSpan(src, body, pattern)
	}
}

// matchSearchRows reads candidate rows for batches of the scope's sessions,
// newest first, and keeps the matcher's matches for the page at f.Cursor, plus
// one more for cursor detection. It stops after the batch that fills the page.
func (db *DB) matchSearchRows(
	ctx context.Context, tx *sql.Tx, f ContentSearchFilter, match ContentMatcher, groups [][]RegexText,
	candidates substringCandidateFilters,
) ([]ContentMatch, error) {
	page := regexPage{f: f, match: match, out: make([]ContentMatch, 0)}
	err := walkContentSessions(ctx, tx, candidates, func(scope string, scopeArgs []any) (bool, error) {
		rows, err := regexCandidateRows(ctx, tx, f, groups, scope, scopeArgs, candidates)
		if err != nil {
			return false, err
		}
		if err := page.read(rows); err != nil {
			return false, err
		}
		return len(page.out) > f.Limit, nil
	})
	if err != nil {
		return nil, err
	}
	return page.out, nil
}

// regexPage collects the RE2 matches for the page at f.Cursor, plus one more
// for cursor detection, across reads of candidate rows in order.
type regexPage struct {
	f      ContentSearchFilter
	match  ContentMatcher
	out    []ContentMatch
	dedupe LegacyThinkingDedupe
	// Regex paging has no SQL OFFSET: each page re-fetches and re-matches
	// candidates from the start, discarding the first f.Cursor confirmed
	// matches. Ordering is deterministic so paging stays correct; deep pages
	// cost O(cursor) extra RE2 work, acceptable for interactive use.
	seen int
}

// read consumes candidate rows until the page is full. SQLite reads the
// schema again on the first row, so a missing index table can surface here.
func (p *regexPage) read(rows *sql.Rows) error {
	defer rows.Close()
	f := p.f
	for rows.Next() {
		var m ContentMatch
		var body string
		var src int
		var rowID int64
		var legacyThinking bool
		if err := rows.Scan(&m.SessionID, &m.Project, &m.Agent,
			&m.TranscriptRevision,
			&m.Location, &m.Role, &m.ToolName, &m.Ordinal,
			&m.Timestamp, &body, &src, &rowID, &legacyThinking); err != nil {
			return fmt.Errorf("scan candidate: %w", err)
		}
		text, start, end, ok := p.match.Match(f, &m, src, body)
		if !ok {
			continue
		}
		// Message candidates sort before thinking for the same row. Record
		// matches before cursor filtering so later pages dedupe them too.
		if p.dedupe.Suppress(m, legacyThinking) {
			continue
		}
		if p.seen < f.Cursor {
			p.seen++
			continue
		}
		m.Snippet = f.BuildSnippet(text, start, end)
		p.out = append(p.out, m)
		if len(p.out) > f.Limit {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	// Close the candidate cursor before the next batch or deriving units:
	// the loop breaks out with rows still open once Limit+1 matches are
	// collected, and later queries could otherwise block on a constrained
	// connection pool while this cursor pins a connection.
	if err := rows.Close(); err != nil {
		return fmt.Errorf("closing regex candidates: %w", err)
	}
	return nil
}

// regexCandidateRows returns full-body rows for the selected sources in the
// sessions scope selects, prefiltered by required literals, ordered for
// stable paging. Each branch selects: session_id, project, agent,
// transcript_revision, location, role, tool_name, ordinal, ts AS ts, body,
// sort_ts, src, row_id, legacy_thinking. Indexed branches keep only the rows
// candidates lists.
func regexCandidateRows(
	ctx context.Context, q messageRowsQuerier, f ContentSearchFilter, groups [][]RegexText,
	scope string, scopeArgs []any, candidates substringCandidateFilters,
) (*sql.Rows, error) {
	eventAnchorJoin := LexicalEventAnchorJoinSQL() + toolEventCallJoin
	callSQL, callArgs := toolCallFilterSQL(f)
	body := "tc.input_json"
	if f.Operation != "" {
		body = "json_object('input', tc.input_json, 'path', COALESCE(tc.file_path, ''), 'outcome', COALESCE(tc.observed_outcome, ''))"
	}
	eventSQL, eventArgs := toolEventFilterSQL(f)

	var branches []string
	var args []any

	addLiterals := func() {
		for _, group := range groups {
			for _, literal := range capRegexLiterals(group) {
				args = append(args, literal.Text)
				if literal.Decoded {
					args = append(args, literalEscapedArgs()...)
				}
			}
		}
	}
	prefilterClause := func(col string) string {
		for _, group := range groups {
			if len(group) == 0 {
				return col + " IS NOT NULL"
			}
		}
		var alternatives []string
		for _, group := range groups {
			var conditions []string
			for _, literal := range capRegexLiterals(group) {
				column := col
				if literal.Fold {
					column = "lower(" + col + ")"
				}
				condition := "instr(" + column + ", ?) > 0"
				if literal.Decoded {
					condition = "(" + condition + strings.Repeat(" OR instr("+col+", ?) > 0", len(LiteralEscapedText)) + ")"
				}
				conditions = append(conditions, condition)
			}
			clause := strings.Join(conditions, " AND ")
			if len(groups) > 1 {
				clause = "(" + clause + ")"
			}
			alternatives = append(alternatives, clause)

		}
		addLiterals()
		clause := strings.Join(alternatives, " OR ")
		if len(groups) > 1 {
			clause = "(" + clause + ")"
		}
		return clause
	}

	sysPred := "1=1"
	if f.ExcludeSystem {
		sysPred = "m.is_system = 0 AND " +
			SystemPrefixSQL("m.content", "m.role")
	}
	if rows := f.MessageRowPredicate(); rows != "" && !candidates.message.empty {
		args = append(args, scopeArgs...)
		w := prefilterClause("COALESCE(m.dialogue_text, m.content)") + candidates.message.sql
		args = append(args, candidates.message.args...)
		branches = append(branches, fmt.Sprintf(`
			SELECT m.session_id AS session_id, s.project AS project,
				s.agent AS agent,
				s.transcript_revision AS transcript_revision,
				`+MessageLocationSQL+` AS location,
				m.role AS role, '' AS tool_name,
				m.ordinal AS ordinal, COALESCE(m.timestamp,'') AS ts,
				%s AS body,
				COALESCE(s.ended_at, s.started_at, '') AS sort_ts,
				0 AS src, m.id AS row_id, 0 AS legacy_thinking
			FROM messages m
			JOIN sessions s ON s.id = m.session_id
			WHERE m.%s AND %s AND %s`,
			"COALESCE(m.dialogue_text, m.content)", scope+" AND "+LexicalAnchorScopeSQL(f, "s", "m", SQLiteQueryDialect()), w, rows+" AND "+sysPred))
	}
	if hasSource(f, "thinking") && !candidates.thinking.empty {
		args = append(args, scopeArgs...)
		w := prefilterClause("m.thinking_text") + candidates.thinking.sql
		args = append(args, candidates.thinking.args...)
		branches = append(branches, fmt.Sprintf(`
			SELECT m.session_id AS session_id, s.project AS project,
				s.agent AS agent,
				s.transcript_revision AS transcript_revision,
				'thinking' AS location,
				m.role AS role, '' AS tool_name,
				m.ordinal AS ordinal, COALESCE(m.timestamp,'') AS ts,
				m.thinking_text AS body,
				COALESCE(s.ended_at, s.started_at, '') AS sort_ts,
				4 AS src, m.id AS row_id, m.dialogue_text IS NULL AS legacy_thinking
			FROM messages m JOIN sessions s ON s.id = m.session_id
			WHERE m.%s AND %s AND m.thinking_text <> '' AND %s`, scope+" AND "+LexicalAnchorScopeSQL(f, "s", "m", SQLiteQueryDialect()), w, sysPred))
	}
	if hasSource(f, "tool_input") && !candidates.toolInput.empty {
		w := prefilterClause("tc.input_json") + candidates.toolInput.sql
		args = append(args, candidates.toolInput.args...)
		branches = append(branches, fmt.Sprintf(`
			SELECT tc.session_id AS session_id, s.project AS project,
				s.agent AS agent,
				s.transcript_revision AS transcript_revision,
				'tool_input' AS location,
				'assistant' AS role, tc.tool_name AS tool_name,
				mm.ordinal AS ordinal, COALESCE(mm.timestamp,'') AS ts,
				%s AS body,
				COALESCE(s.ended_at, s.started_at, '') AS sort_ts,
				1 AS src, tc.id AS row_id, 0 AS legacy_thinking
			FROM tool_calls tc JOIN messages mm ON mm.id = tc.message_id
			JOIN sessions s ON s.id = tc.session_id
			WHERE %s AND tc.%s%s`, body, w, scope+" AND "+LexicalAnchorScopeSQL(f, "s", "mm", SQLiteQueryDialect()), callSQL))
		args = append(args, scopeArgs...)
		args = append(args, callArgs...)
	}
	if hasSource(f, "tool_result") && !candidates.toolResult.empty && f.toolResultLegacyBranches() {
		w := prefilterClause("tc.result_content") + candidates.toolResult.sql
		args = append(args, candidates.toolResult.args...)
		branches = append(branches, fmt.Sprintf(`
			SELECT tc.session_id AS session_id, s.project AS project,
				s.agent AS agent,
				s.transcript_revision AS transcript_revision,
				'tool_result' AS location,
				'assistant' AS role, tc.tool_name AS tool_name,
				mm.ordinal AS ordinal, COALESCE(mm.timestamp,'') AS ts,
				tc.result_content AS body,
				COALESCE(s.ended_at, s.started_at, '') AS sort_ts,
				2 AS src, tc.id AS row_id, 0 AS legacy_thinking
			FROM tool_calls tc JOIN messages mm ON mm.id = tc.message_id
			JOIN sessions s ON s.id = tc.session_id
			WHERE %s AND `+noToolResultEventsSQL+` AND tc.%s%s`, w, scope+" AND "+LexicalAnchorScopeSQL(f, "s", "mm", SQLiteQueryDialect()), callSQL))
		args = append(args, scopeArgs...)
		args = append(args, callArgs...)
	}
	if hasSource(f, "tool_result") && !candidates.toolEvent.empty {
		wEv := prefilterClause("tre.content") + candidates.toolEvent.sql
		args = append(args, candidates.toolEvent.args...)
		branches = append(branches, fmt.Sprintf(`
			SELECT tre.session_id AS session_id, s.project AS project,
				s.agent AS agent,
				s.transcript_revision AS transcript_revision,
				'tool_result' AS location,
				'assistant' AS role, COALESCE(tc.tool_name, '') AS tool_name,
				tre.tool_call_message_ordinal AS ordinal,
				COALESCE(tre.timestamp,'') AS ts,
				tre.content AS body,
				COALESCE(s.ended_at, s.started_at, '') AS sort_ts,
				3 AS src, tre.id AS row_id, 0 AS legacy_thinking
			FROM tool_result_events tre JOIN sessions s ON s.id = tre.session_id
			`+eventAnchorJoin+`
			WHERE %s AND tre.%s%s`, wEv, scope+" AND "+LexicalAnchorScopeSQL(f, "s", "m", SQLiteQueryDialect()), eventSQL))
		args = append(args, scopeArgs...)
		args = append(args, eventArgs...)
	}
	if f.MessageRowPredicate() != "" {
		branches = append(branches, promptImageSearchBranch(f, scope, prefilterClause("c.text"), true))
		args = append(args, scopeArgs...)
	}
	if hasSource(f, "tool_result") && f.imageTextBranches() {
		branches = append(branches, imageTextSearchBranches(f, scope, eventAnchorJoin, prefilterClause("c.text"), true, callSQL, eventSQL)...)
		args = append(args, scopeArgs...)
		args = append(args, callArgs...)
		addLiterals()
		args = append(args, scopeArgs...)
		args = append(args, eventArgs...)
	}
	if len(branches) == 0 {
		// Return an empty result set.
		query := "SELECT '' AS session_id, '' AS project, '' AS agent, " +
			"'' AS transcript_revision, '' AS location, " +
			"'' AS role, '' AS tool_name, 0 AS ordinal, '' AS ts, '' AS body, " +
			"0 AS src, 0 AS row_id, 0 AS legacy_thinking " +
			"WHERE 0"
		return q.QueryContext(ctx, query)
	}

	query := "SELECT session_id, project, agent, transcript_revision, location, role, tool_name, " +
		"ordinal, ts, body, src, row_id, legacy_thinking FROM (" +
		strings.Join(branches, " UNION ALL ") +
		") ORDER BY julianday(sort_ts) DESC, session_id ASC, ordinal ASC, src ASC, row_id ASC, body ASC"
	return q.QueryContext(ctx, query, args...)
}

// SnippetBounds returns the byte window [lo,hi) = [start-radius, end+radius)
// with lo snapped to a rune boundary and hi to a whole character. It never
// cuts into the matched span.
func SnippetBounds(text string, start, end, radius int) (int, int) {
	lo := max(start-radius, 0)
	for lo < start && !utf8.RuneStart(text[lo]) {
		lo++
	}
	hi := max(lo+len(textcut.PrefixBytes(text[lo:], end+radius-lo)), end)
	return lo, hi
}

// BuildSnippet windows body around [start,end) and, unless the filter opts into
// reveal, masks any secret overlapping the window via secrets.RedactWindow
// (which also catches secrets straddling the window edges).
func (f ContentSearchFilter) BuildSnippet(body string, start, end int) string {
	lo, hi := SnippetBounds(body, start, end, ContentSnippetRadius)
	return f.redactedWindow(body, lo, hi)
}

// redactedWindow returns body[lo:hi] with secrets masked unless the filter
// opts into reveal.
func (f ContentSearchFilter) redactedWindow(body string, lo, hi int) string {
	if f.RevealSecrets {
		return body[lo:hi]
	}
	return secrets.RedactWindow(body, lo, hi)
}

// Page trims matches fetched with a Limit+1 probe to one page and sets
// NextCursor when the probe row shows more results exist.
func (f ContentSearchFilter) Page(matches []ContentMatch) ContentSearchPage {
	page := ContentSearchPage{Matches: matches}
	if len(matches) > f.Limit {
		page.Matches = matches[:f.Limit]
		page.NextCursor = f.Cursor + f.Limit
	}
	return page
}

// ContentSearchModeSupportsScope reports whether Scope is meaningful for a
// mode. Lexical modes classify the matching anchor; terms and vector modes
// classify conversation units.
func ContentSearchModeSupportsScope(mode string) bool {
	switch mode {
	case "", "substring", "regex", "literal", "terms", "semantic", "hybrid":
		return true
	}
	return false
}

// ContentSearchScopeUnsupportedMsg is the transport-neutral message for a
// Scope sent with a mode that ContentSearchModeSupportsScope rejects.
const ContentSearchScopeUnsupportedMsg = "scope is only supported for substring, regex, literal, terms, semantic, and hybrid search modes"

// substringSnippet builds the snippet for a substring match: it locates the
// case-insensitive pattern in body (the predicate already matched, so it is present;
// fall back to the start of the body if case-folding cannot locate it) and
// windows it.
func (f ContentSearchFilter) substringSnippet(body string) string {
	start, end, _ := stringutil.CaseInsensitiveSpan(body, f.Pattern)
	return f.BuildSnippet(body, start, end)
}

const maxRegexSQLLiterals = 8

func capRegexLiterals[T any](literals []T) []T {
	if len(literals) > maxRegexSQLLiterals {
		return literals[:maxRegexSQLLiterals]
	}
	return literals
}

// regexBodyLiterals puts the compiled prefix first, whole, because captures
// can split it into runs too short for the trigram index, and drops runs it
// already contains.
func regexBodyLiterals(re *regexp.Regexp, literals []RegexText) []RegexText {
	prefix, _ := re.LiteralPrefix()
	var out []RegexText
	seen := make(map[RegexText]struct{})
	if strings.ContainsRune(prefix, utf8.RuneError) {
		prefix = ""
	}
	if prefix != "" {
		out = append(out, RegexText{Text: prefix})
		seen[out[0]] = struct{}{}
	}
	for _, literal := range literals {
		if _, ok := seen[literal]; ok || (prefix != "" && !literal.Fold && strings.Contains(prefix, literal.Text)) {
			continue
		}
		seen[literal] = struct{}{}
		out = append(out, literal)
	}
	return out
}

// regexLiteralTexts passes the same required text to the substring planner.
func regexLiteralTexts(literals []RegexText) []string {
	texts := make([]string, len(literals))
	for i, literal := range literals {
		texts[i] = literal.Text
	}
	return texts
}

// LiteralEscapedText is raw text a decoded literal match can hide in: JSON
// escapes of printable ASCII (\u0020 through \u007e) and code-mode calls.
// Escapes of control characters, such as ANSI colour, don't qualify a row.
var LiteralEscapedText = []string{`\u002`, `\u003`, `\u004`, `\u005`, `\u006`, `\u007`, "tools."}

func literalEscapedArgs() []any {
	args := make([]any, len(LiteralEscapedText))
	for i, text := range LiteralEscapedText {
		args[i] = text
	}
	return args
}

// RegexText is text required by every match and whether it folds case.
type RegexText struct {
	Text    string
	Fold    bool
	Decoded bool
}

// requiredLiterals returns safe fixed runs in pattern order. SQLite lower folds
// ASCII only, while Go also folds K and S to non-ASCII.
func requiredLiterals(pattern string) []RegexText {
	return regexLiteralGroups(pattern, false)[0]
}

const maxRegexAlternatives = 8

func regexLiteralRuns(re *syntax.Regexp) []RegexText {
	var out []RegexText
	var run []rune
	fold := re.Flags&syntax.FoldCase != 0
	flush := func() {
		if len(run) > 0 {
			text := string(run)
			if fold {
				text = strings.ToLower(text)
			}
			out = append(out, RegexText{Text: text, Fold: fold})
		}
		run = nil
	}
	for _, r := range re.Rune {
		if r == 0 || r == utf8.RuneError || (fold && (r > 127 || r == 'K' || r == 'k' || r == 'S' || r == 's')) {
			flush()
		} else {
			run = append(run, r)
		}
	}
	flush()
	return out
}

func requiredLiteralGroups(pattern string) [][]RegexText {
	return regexLiteralGroups(pattern, true)
}

// Go factors zzfive|zzold into zz(?:five|old). Recover the full
// literals so the index can also use trigrams spanning the split.
func prefixedAlternatives(prefix, alt *syntax.Regexp) *syntax.Regexp {
	if prefix.Op != syntax.OpLiteral {
		return nil
	}
	for alt.Op == syntax.OpCapture {
		alt = alt.Sub[0]
	}
	if alt.Op != syntax.OpAlternate || len(alt.Sub) > maxRegexAlternatives {
		return nil
	}
	joined := &syntax.Regexp{Op: syntax.OpAlternate}
	for _, branch := range alt.Sub {
		var rest []*syntax.Regexp
		if branch.Op == syntax.OpConcat {
			branch, rest = branch.Sub[0], branch.Sub[1:]
		}
		if branch.Op != syntax.OpLiteral || branch.Flags&syntax.FoldCase != prefix.Flags&syntax.FoldCase {
			return nil
		}
		literal := *branch
		literal.Rune = slices.Concat(prefix.Rune, branch.Rune)
		joined.Sub = append(joined.Sub, &syntax.Regexp{Op: syntax.OpConcat, Sub: append([]*syntax.Regexp{&literal}, rest...)})
	}
	return joined
}

func regexLiteralGroups(pattern string, alternatives bool) [][]RegexText {
	re, _ := syntax.Parse(pattern, syntax.Perl)
	var visit func(*syntax.Regexp) [][]RegexText
	visit = func(re *syntax.Regexp) [][]RegexText {
		empty := [][]RegexText{nil}
		switch re.Op {
		case syntax.OpLiteral:
			return [][]RegexText{regexLiteralRuns(re)}
		case syntax.OpCapture, syntax.OpPlus:
			return visit(re.Sub[0])
		case syntax.OpRepeat:
			if re.Min > 0 {
				return visit(re.Sub[0])
			}
		case syntax.OpAlternate:
			if !alternatives {
				return empty
			}
			var result [][]RegexText
			for _, sub := range re.Sub {
				part := visit(sub)
				for _, group := range part {
					if len(group) == 0 {
						return empty
					}
				}
				if len(result)+len(part) > maxRegexAlternatives {
					return empty
				}
				result = append(result, part...)
			}
			return result
		case syntax.OpConcat:
			result := empty
			for i := 0; i < len(re.Sub); i++ {
				sub := re.Sub[i]
				var prefix *syntax.Regexp
				if alternatives && i+1 < len(re.Sub) {
					if joined := prefixedAlternatives(sub, re.Sub[i+1]); joined != nil {
						sub, i, prefix = joined, i+1, sub
					}
				}
				part := visit(sub)
				if prefix != nil && (len(part[0]) == 0 || len(result)*len(part) > maxRegexAlternatives) {
					part = visit(prefix)
				}
				if len(result)*len(part) > maxRegexAlternatives {
					continue
				}
				var product [][]RegexText
				for _, a := range result {
					for _, b := range part {
						group := append([]RegexText(nil), a...)
						product = append(product, append(group, b...))
					}
				}
				result = product
			}
			return result
		default:
			return empty
		}
		return empty
	}
	return visit(re)
}

// OperationLiterals keeps the literals that stored input holds as written or
// behind LiteralEscapedText. Operation text is decoded before it is matched, so
// a literal JSON would escape can be absent from the stored text of a row that
// matches.
func OperationLiterals(f ContentSearchFilter, literals []RegexText) []RegexText {
	if f.Operation == "" {
		return literals
	}
	var out []RegexText
	for _, literal := range literals {
		for _, run := range strings.FieldsFunc(literal.Text, jsonEscapes) {
			if len(run) >= 3 {
				out = append(out, RegexText{Text: run, Fold: literal.Fold, Decoded: true})
			}
		}
	}
	return out
}

// jsonEscapes reports characters whose stored JSON may differ from decoded text.
func jsonEscapes(r rune) bool {
	return r < 0x20 || r >= 0x7f || strings.ContainsRune(`"\<>&/`, r)
}

// RegexRequiredText returns a usable prefix or sole required run for replica filters.
func RegexRequiredText(re *regexp.Regexp) []RegexText {
	literals := requiredLiterals(re.String())
	prefix, _ := re.LiteralPrefix()
	if !strings.ContainsRune(prefix, 0) {
		literals = regexBodyLiterals(re, literals)
	}
	if len(literals) <= 1 {
		return literals
	}
	if prefix != "" && !strings.ContainsRune(prefix, 0) && !strings.ContainsRune(prefix, utf8.RuneError) {
		return literals[:1]
	}
	return nil
}

// errFTSUnavailable is returned by the "fts" and "hybrid" content-search
// modes when messages_fts is missing or unusable (e.g. the fts5 module
// failed to load), so both modes report the same capability gate.
var errFTSUnavailable = errors.New("search: full-text search is unavailable")

// SearchRebuildReason says why search is unavailable while the index rebuilds.
const SearchRebuildReason = "AgentsView is rebuilding its search index, which can take several minutes"

// ErrSearchRebuilding means search will work again once the pending index
// rebuild finishes.
var ErrSearchRebuilding = errors.New(SearchRebuildReason + ". Try again when it finishes")

// FTSUnavailableError returns the rebuild reason when a pending repair blocks search.
func (db *DB) FTSUnavailableError(fallback error) error {
	if db != nil && db.BlockingSearchRepairPending() {
		return ErrSearchRebuilding
	}
	return fallback
}

func (q messageFTSQuery) contentSQL(ctx context.Context, db *DB) (from, predicate, order string, args []any) {
	if len(q.literals) != 0 {
		words := "SELECT rowid FROM " + q.table + " WHERE " + q.table + ".content MATCH ?"
		predicate, args = q.where("COALESCE(m.dialogue_text, m.content)", "m.id", words)
		if match := q.trigramQuery(); match != "" && db.hasSubstringIndex(ctx, db.getReader()) {
			predicate += " AND m.id IN (SELECT rowid FROM message_trigram_fts WHERE message_trigram_fts MATCH ? UNION ALL " + words + ")"
			args = append(args, match, q.match)
		}
		return "messages m", predicate, "julianday((SELECT COALESCE(ended_at, started_at) FROM sessions WHERE id = m.session_id)) DESC, m.session_id, ", args
	}
	return q.table + " JOIN messages m ON m.id = " + q.table + ".rowid", q.table + ".content MATCH ?", q.table + ".rank, ", []any{q.match}
}

// searchContentFTS uses messages_fts for fast tokenized matching over
// message content only. The caller (service/CLI) guarantees Sources is
// messages-only for fts mode.
func (db *DB) searchContentFTS(
	ctx context.Context, f ContentSearchFilter,
) (ContentSearchPage, error) {
	// Guard FTS availability up front: a missing messages_fts table would
	// otherwise raise a generic SQLITE_ERROR that classifyFTSError would misread
	// as invalid user input (400). With FTS present, the only SQLITE_ERROR the
	// MATCH query can raise comes from a malformed pattern.
	if !db.HasFTS(ctx) {
		if err := ctx.Err(); err != nil {
			return ContentSearchPage{}, err
		}
		return ContentSearchPage{}, db.FTSUnavailableError(errFTSUnavailable)
	}
	if f.SessionID == "" {
		release, err := db.acquireFTSLane(ctx)
		if err != nil {
			return ContentSearchPage{}, err
		}
		defer release()
	}
	if _, q, words := routeContentWords(f, false, messageFTSFold(ctx, db.getReader().QueryRowContext)); words {
		return db.searchContentWords(ctx, f, q, false)
	}
	ftsQuery, err := db.prepareMessageFTSQuery(ctx, f.Pattern)
	if err != nil {
		return ContentSearchPage{}, err
	}
	scope, scopeArgs := sessionScopeSubquery(f)
	sysPred := NotWithdrawnSQL("m")
	if f.ExcludeSystem {
		sysPred += " AND m.is_system = 0 AND " + SystemPrefixSQL("m.content", "m.role")
	}
	sysPred += " AND " + DialoguePredicate("m")
	// A row can match OR and NOT queries without every operand, so ask SQLite
	// which operands this row matched. Snippets then follow a branch the row
	// actually satisfied. Unquoted input never carries these operators. Syntax
	// the parser does not model keeps the substring-based centering.
	termHits, args := "''", []any{}
	expr, _ := ParseFTSExpression(f.Pattern)
	if expr != nil && expr.hasOrNot() && expr.sqliteProbeable() {
		termHits, args = sqliteFTSTermHitsSQL(expr, messageFTSFold(ctx, db.getReader().QueryRowContext))
	} else {
		expr = nil
	}
	from, predicate, order, matchArgs := ftsQuery.contentSQL(ctx, db)
	// Select the full content (not FTS snippet()) so the snippet is built in Go
	// and secret redaction sees whole secrets rather than a pre-truncated window.
	query := fmt.Sprintf(`
		SELECT m.session_id, s.project, s.agent,
			s.transcript_revision, 'message', m.role, '',
			m.ordinal, COALESCE(m.timestamp,'') AS ts, COALESCE(m.dialogue_text, m.content) AS snippet,
			%s AS term_hits, 0
		FROM %s JOIN sessions s ON s.id = m.session_id
		WHERE %s AND %s AND m.%s
		ORDER BY %sm.ordinal ASC, m.id ASC
		LIMIT ? OFFSET ?`, termHits, from, predicate, sysPred, scope, order)
	query = strings.ReplaceAll(query, "messages_fts", ftsQuery.table)
	args = append(args, matchArgs...)
	args = append(args, scopeArgs...)
	args = append(args, f.Limit+1, f.Cursor)
	span := messageFTSPreviewSpan(messageFTSFold(ctx, db.getReader().QueryRowContext))
	page, err := db.scanContentMatches(ctx, query, args, f.Limit, f.Cursor, f.ftsPreview(span, expr, ftsQuery.snippetTerm))
	if err != nil {
		return ContentSearchPage{}, classifyFTSError(err)
	}
	return page, nil
}

// ftsPreview builds each full-text row's snippet, locating operands with span.
func (f ContentSearchFilter) ftsPreview(
	span func(string, string) (int, int, bool), expr *FTSExpr, segmentedTerm string,
) func(body, hits string) string {
	return func(body, hits string) string {
		if expr != nil {
			start, end := sqliteFTSSnippetRange(f.Pattern, body, expr, hits, span)
			return f.BuildSnippet(body, start, end)
		}
		return f.ftsSnippet(body, segmentedTerm, span)
	}
}

// ftsSnippet builds the snippet for an FTS match. FTS matching is tokenized, so
// there is no exact byte offset; it centers on the first case-insensitive
// occurrence of the de-quoted query phrase, falling back to the query's first
// token, then a segmented term if supplied, then to the start. Trying the whole
// phrase first keeps a phrase query ("foo bar") centered on the phrase rather
// than on a stray earlier "foo". The approximation only affects snippet
// centering, not redaction, which scans the full body.
func (f ContentSearchFilter) ftsSnippet(body, segmentedTerm string, span func(string, string) (int, int, bool)) string {
	start, end := ftsSnippetRange(f.Pattern, body, span)
	if start == end && segmentedTerm != "" {
		start, end, _ = span(body, segmentedTerm)
	}
	return f.BuildSnippet(body, start, end)
}

// FTSSnippetRange returns the byte range around which FTS-like snippets should
// be centered. It first tries the de-quoted raw phrase, then a positive operand
// through which the parsed Boolean query holds when each operand is matched as
// a case-insensitive substring, so `"alpha" OR "beta"` centers on beta when
// only beta is present. Operator words and NOT operands never count as matches.
// When the engine's match disagrees with this substring evaluation, it falls
// back to the first positive operand, or its first word, found in body. A query
// that does not parse falls back to its first term. Failing all of these, it
// returns the start of the body.
func FTSSnippetRange(pattern, body string) (int, int) {
	return ftsSnippetRange(pattern, body, stringutil.CaseInsensitiveSpan)
}

func ftsSnippetRange(pattern, body string, span func(string, string) (int, int, bool)) (int, int) {
	if start, end, ok := ftsPhraseSpan(pattern, body, span); ok {
		return start, end
	}
	expr, err := ParseFTSExpression(pattern)
	if err != nil {
		if terms := FTSTerms(PrepareFTSQuery(pattern)); len(terms) > 0 {
			if start, end, ok := ftsTermSpan(body, terms[0], span); ok {
				return start, end
			}
		}
		return 0, 0
	}
	if expr == nil {
		return 0, 0
	}
	matched := expr.matchedTerms(func(t *FTSExpr) bool {
		_, _, ok := span(body, t.Term)
		return ok
	})
	if start, end, ok := firstFTSTermSpan(body, matched, span); ok {
		return start, end
	}
	start, end, _ := firstFTSTermSpan(body, expr.positiveTerms(), span)
	return start, end
}

// sqliteFTSSnippetRange centers a snippet like FTSSnippetRange, but takes each
// operand's match from SQLite. hits holds '1' or '0' for each of expr's terms
// in query order. SQLite matches stemmed tokens, so `"foo bar"` matches
// "foo-bar" and "run" matches "running"; substring evaluation would then
// follow a branch the row did not match.
func sqliteFTSSnippetRange(pattern, body string, expr *FTSExpr, hits string, span func(string, string) (int, int, bool)) (int, int) {
	if start, end, ok := ftsPhraseSpan(pattern, body, span); ok {
		return start, end
	}
	held := make(map[*FTSExpr]bool)
	for i, t := range expr.terms() {
		held[t] = i < len(hits) && hits[i] == '1'
	}
	matched := expr.matchedTerms(func(t *FTSExpr) bool { return held[t] })
	start, end, _ := firstFTSTermSpan(body, matched, span)
	return start, end
}

// sqliteFTSTermHitsSQL returns a SQL expression that yields one '1' or '0'
// per term of expr, in query order, reporting whether the indexed content of
// the row m.id matches that term's source text alone. It is meant for the
// messages_fts query, whose table name the caller substitutes.
func sqliteFTSTermHitsSQL(expr *FTSExpr, fold func(string) string) (string, []any) {
	var parts []string
	var args []any
	for _, t := range expr.terms() {
		parts = append(parts, "EXISTS (SELECT 1 FROM messages_fts AS term_fts "+
			"WHERE term_fts.content MATCH ? AND term_fts.rowid = m.id)")
		args = append(args, fold(t.Raw))
	}
	return strings.Join(parts, " || "), args
}

// ftsPhraseSpan locates the de-quoted raw pattern in body.
func ftsPhraseSpan(pattern, body string, span func(string, string) (int, int, bool)) (int, int, bool) {
	if phrase := strings.Trim(pattern, "\""); phrase != "" {
		return span(body, phrase)
	}
	return 0, 0, false
}

// firstFTSTermSpan returns the span of the first of terms that ftsTermSpan
// locates in body. Only when none is found does it try each term without
// trailing '*' markers, which SQLite reads as a prefix marker, or as
// punctuation inside quotes.
func firstFTSTermSpan(body string, terms []*FTSExpr, span func(string, string) (int, int, bool)) (int, int, bool) {
	for _, t := range terms {
		if start, end, ok := ftsTermSpan(body, t.Term, span); ok {
			return start, end, true
		}
	}
	for _, t := range terms {
		stem := strings.TrimRight(t.Term, "*")
		if stem == t.Term {
			continue
		}
		for _, word := range []string{stem, firstField(stem)} {
			if start, end, ok := ftsTokenStartSpan(body, word, span); ok {
				return start, end, true
			}
		}
	}
	return 0, 0, false
}

// ftsTermSpan locates term in body, falling back to its first word so a phrase
// the engine matched across punctuation still centers near the match.
func ftsTermSpan(body, term string, span func(string, string) (int, int, bool)) (int, int, bool) {
	if start, end, ok := span(body, term); ok {
		return start, end, true
	}
	if word := firstField(term); word != "" && word != term {
		return span(body, word)
	}
	return 0, 0, false
}

// ftsTokenStartSpan locates word where it starts a token in body, preferring
// an occurrence that is a whole token. SQLite matches tokens, so an occurrence
// inside a longer word is never the match.
func ftsTokenStartSpan(body, word string, span func(string, string) (int, int, bool)) (int, int, bool) {
	if strings.TrimSpace(word) == "" {
		return 0, 0, false
	}
	isWord := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }
	found, foundStart, foundEnd := false, 0, 0
	for off := 0; off < len(body); {
		start, end, ok := span(body[off:], word)
		if !ok {
			break
		}
		start, end = start+off, end+off
		before, _ := utf8.DecodeLastRuneInString(body[:start])
		after, _ := utf8.DecodeRuneInString(body[end:])
		if start == 0 || !isWord(before) {
			if end == len(body) || !isWord(after) {
				return start, end, true
			}
			if !found {
				found, foundStart, foundEnd = true, start, end
			}
		}
		_, size := utf8.DecodeRuneInString(body[start:])
		off = start + size
	}
	return foundStart, foundEnd, found
}

// firstField returns the first whitespace-separated word of s, or "".
func firstField(s string) string {
	if fields := strings.Fields(s); len(fields) > 0 {
		return fields[0]
	}
	return ""
}

// classifyFTSError maps a malformed FTS query into a SearchInputError so HTTP
// callers return 400 rather than 500. The FTS query's SQL is fixed and every
// argument except the MATCH pattern is parameterized, so a generic
// SQLITE_ERROR can only come from the user-supplied pattern (e.g. unbalanced
// quotes or stray operators). Operational failures (I/O, corruption, busy)
// carry distinct SQLite codes and pass through unchanged.
func classifyFTSError(err error) error {
	sqliteErr, hasSqliteErr := errors.AsType[sqlite3.Error](err)
	if hasSqliteErr && sqliteErr.Code == sqlite3.ErrError {
		return &SearchInputError{
			Msg: "search: invalid FTS query: " + sqliteErr.Error(),
		}
	}
	return err
}

// SemanticOverfetchMin floors the candidate count requested from the
// VectorSearcher (k = max(f.Limit*4, SemanticOverfetchMin)): session-scope
// filtering may drop some of the searcher's top hits, so more are fetched
// than will ultimately be returned.
const SemanticOverfetchMin = 200

// maxActivityExpansionCandidates caps the candidate count when an activity
// cutoff or ContentSearchFilter.Candidates makes SelectSurvivingVectorHits
// double its fetch. Starting from
// SemanticOverfetchMin, the cap allows at most six fetches. It equals
// sqlite-vec's KNN ceiling, and it also bounds the KNN and hydration work
// that PostgreSQL and ClickHouse would otherwise do for large limits.
const maxActivityExpansionCandidates = 4096

// SelectSurvivingVectorHits returns the ranked vector hits that pass the
// filter's session scope. When an activity cutoff rejects hits and leaves
// fewer than f.Limit units, it fetches again with twice the candidates, until
// the engine is exhausted or the candidate cap is reached. When
// f.Candidates is set it expands the same way whenever fewer than f.Limit
// units survive, and records whether the engine was exhausted. allowedSessions
// returns an entry for each otherwise eligible session; false marks a
// session that the activity cutoff rejects.
func SelectSurvivingVectorHits(
	ctx context.Context, f ContentSearchFilter, searcher VectorSearcher, k int,
	allowedSessions func(context.Context, ContentSearchFilter, []string) (map[string]bool, error),
) ([]VectorHit, error) {
	prepare := searcher.PrepareSemanticSearch
	if projectSearcher, ok := searcher.(ProjectConceptSearcher); ok && f.Candidates != nil && f.Project != "" {
		prepare = projectSearcher.PrepareProjectConceptSearch
	}
	search, ceiling, err := prepare(ctx, f.Pattern)
	if err != nil {
		return nil, err
	}
	if ceiling <= 0 || ceiling > maxActivityExpansionCandidates {
		ceiling = maxActivityExpansionCandidates
	}
	k = clampRecallVectorCandidates(k, ceiling)
	for {
		hits, exhausted, err := search(ctx, k)
		if err != nil {
			return nil, err
		}
		allowed, err := allowedSessions(ctx, f, UniqueSessionIDs(hits))
		if err != nil {
			return nil, err
		}
		surviving, units, activityRejected := filterVectorHits(hits, allowed, f.Scope)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if f.Candidates != nil {
			f.Candidates.Exhausted = exhausted
		}
		next := clampRecallVectorCandidates(k*2, ceiling)
		expand := activityRejected || f.Candidates != nil
		if !expand || units >= f.Limit || exhausted || next <= k {
			return surviving, nil
		}
		k = next
	}
}

// filterVectorHits keeps hits from allowed sessions inside scope. It reports
// the number of distinct surviving units and whether the activity cutoff
// rejected any otherwise eligible hit.
func filterVectorHits(
	hits []VectorHit, allowed map[string]bool, scope string,
) ([]VectorHit, int, bool) {
	surviving := make([]VectorHit, 0, len(hits))
	units := make(map[string]struct{})
	activityRejected := false
	for _, h := range hits {
		activityAllowed, eligible := allowed[h.SessionID]
		if !eligible || ScopeExcludes(scope, h.Subordinate) {
			continue
		}
		if !activityAllowed {
			activityRejected = true
			continue
		}
		surviving = append(surviving, h)
		units[UnitFusionKey(h.SessionID, h.OrdinalStart)] = struct{}{}
	}
	return surviving, len(units), activityRejected
}

// validateSemanticSources returns a SearchInputError unless f.Sources is
// empty or exactly {"messages"}: semantic (and hybrid) search only indexes
// message content, mirroring the --fts messages-only restriction enforced
// upstream for fts mode.
func validateSemanticSources(f ContentSearchFilter) error {
	for _, s := range f.Sources {
		if s != "messages" {
			return searchInputErrorf(
				"search: semantic search only supports the messages source (got %q)", s)
		}
	}
	return nil
}

// ValidateSemanticFilter applies the input validation shared by modes
// "semantic" and "hybrid": sources must be empty or exactly {"messages"},
// and cursor pagination is rejected because both modes return a single
// ranked page rather than an offset-paged result set. It is exported so the
// replica backends can run the same validation before their own capability
// gate: an invalid request (bad cursor, wrong source) must return the same 400 SearchInputError on every backend
// rather than a 501 on backends that check capability first (backend parity,
// see AGENTS.md).
func ValidateSemanticFilter(f ContentSearchFilter) error {
	if err := validateSemanticSources(f); err != nil {
		return err
	}
	if f.Cursor != 0 {
		return searchInputErrorf(
			"semantic search returns a single ranked page; cursor pagination is not supported")
	}
	return ValidateContentSearchScope(f.Scope)
}

// ValidateContentSearchScope validates the shared scope values.
func ValidateContentSearchScope(scope string) error {
	switch scope {
	case "", "top", "all", "subordinate":
		return nil
	default:
		return searchInputErrorf("search: invalid scope %q (valid: top, all, subordinate)", scope)
	}
}

// LexicalEventAnchorJoinSQL resolves the message flags of result events.
func LexicalEventAnchorJoinSQL() string {
	return " LEFT JOIN messages m ON m.session_id = tre.session_id AND m.ordinal = tre.tool_call_message_ordinal "
}

// MirrorToolEventJoinSQL keeps orphaned events and identifies their tool
// when available. Both mirrors store the message ordinal on the call.
func MirrorToolEventJoinSQL() string {
	return ` LEFT JOIN tool_calls tc ON tc.session_id = tre.session_id
		AND tc.message_ordinal = tre.tool_call_message_ordinal
		AND tc.call_index = tre.call_index` + LexicalEventAnchorJoinSQL()
}

// LexicalAnchorScopeSQL filters anchors before pagination. The anchor may
// be absent for orphan result events, which inherit only session lineage.
func LexicalAnchorScopeSQL(f ContentSearchFilter, sessionAlias, anchorAlias string, dialect QueryDialect) string {
	if f.Scope != "top" && f.Scope != "subordinate" {
		return NotWithdrawnSQL(anchorAlias)
	}
	predicate := "(" + SubordinateSessionSQL(sessionAlias) + " OR COALESCE(" + anchorAlias + ".is_sidechain, " + dialect.FalseLiteral() + "))"
	if f.Scope == "top" {
		return NotWithdrawnSQL(anchorAlias) + " AND NOT " + predicate
	}
	return NotWithdrawnSQL(anchorAlias) + " AND " + predicate
}

// NotWithdrawnSQL drops rows the user rewound. Their tool calls and results
// share the message anchor, so they go with them.
func NotWithdrawnSQL(anchorAlias string) string {
	return "COALESCE(" + anchorAlias + ".source_subtype, '') <> '" + parser.SourceSubtypeWithdrawn + "'"
}

// ScopeExcludes reports whether a unit with the given subordinate flag
// falls outside the requested scope: "top" excludes subordinate units,
// "subordinate" excludes top-level ones, and ""/"all" exclude nothing.
// Scope filtering runs on each leg's hits before the RRF merge (and before
// the limit), so a scoped search still fills up to Limit from the
// over-fetched candidates instead of returning a post-truncation remnant.
func ScopeExcludes(scope string, subordinate bool) bool {
	switch scope {
	case "top":
		return subordinate
	case "subordinate":
		return !subordinate
	default:
		return false
	}
}

// searchContentSemantic runs mode "semantic": it over-fetches ranked hits
// from the wired VectorSearcher, keeps hits whose session passes the
// filter's metadata scope (loaded with one query over the hit session IDs;
// the sidebar-child exclusion is lifted — f.Scope governs subordinate-unit
// visibility instead, dropping hits ScopeExcludes rules out),
// routes the surviving ranking through the same RRF merge hybrid uses as a
// one-leg fusion (so subordinate units are penalized identically; matches
// still carry the searcher's own scores), enriches surviving (session_id,
// ordinal) pairs with session/message metadata in one query, and returns
// them in the fused order, truncated to f.Limit.
func (db *DB) searchContentSemantic(
	ctx context.Context, f ContentSearchFilter,
) (ContentSearchPage, error) {
	if err := ValidateSemanticFilter(f); err != nil {
		return ContentSearchPage{}, err
	}
	searcher := db.getVectorSearcher()
	if searcher == nil {
		if err := db.vectorUnavailableError(); err != nil {
			return ContentSearchPage{}, err
		}
		return ContentSearchPage{}, ErrSemanticUnavailable
	}

	k := max(f.Limit*4, SemanticOverfetchMin)
	surviving, err := SelectSurvivingVectorHits(ctx, f, searcher, k, db.semanticAllowedSessionIDs)
	if err != nil {
		return ContentSearchPage{}, err
	}
	if len(surviving) == 0 {
		return ContentSearchPage{}, nil
	}
	surviving = ApplySubordinatePenalty(surviving)

	meta, err := db.enrichSemanticHits(ctx, surviving)
	if err != nil {
		return ContentSearchPage{}, err
	}

	out := make([]ContentMatch, 0, min(len(surviving), f.Limit))
	for _, h := range surviving {
		info, ok := meta[semanticHitKey{h.SessionID, h.Ordinal}]
		if !ok {
			continue
		}
		score := float64(h.Score)
		out = append(out, ContentMatch{
			SessionID:          h.SessionID,
			Project:            info.project,
			Agent:              info.agent,
			Machine:            info.machine,
			DisplayName:        info.displayName,
			TranscriptRevision: info.transcriptRevision,
			Location:           "message",
			Role:               info.role,
			Ordinal:            h.Ordinal,
			OrdinalRange:       [2]int{h.OrdinalStart, h.OrdinalEnd},
			Subordinate:        h.Subordinate,
			Relationship:       info.relationshipType,
			ParentSessionID:    info.parentSessionID,
			Sidechain:          info.isSidechain,
			System:             info.isSystem,
			Timestamp:          info.timestamp,
			Snippet:            f.SemanticSnippet(info.content, h.Snippet),
			Score:              &score,
		})
		if len(out) >= f.Limit {
			break
		}
	}
	return ContentSearchPage{Matches: out}, nil
}

// UnitFusionKey identifies one embedding unit across the hybrid search's
// legs: the mirror's unique (session_id, ordinal_start) pair. The vector leg
// derives it from a VectorHit, the FTS leg from a resolved UnitRef, so hits
// on the same unit fuse.
func UnitFusionKey(sessionID string, ordinalStart int) string {
	return "u\x00" + sessionID + "\x00" + strconv.Itoa(ordinalStart)
}

// MessageFusionKey identifies an FTS hit with no containing unit at message
// granularity, so an exact-string hit outside the embeddable universe never
// vanishes from the fused result. The "m" prefix keeps it disjoint from
// UnitFusionKey's space.
func MessageFusionKey(sessionID string, ordinal int) string {
	return "m\x00" + sessionID + "\x00" + strconv.Itoa(ordinal)
}

// RankedUnit is one leg entry for RRFMerge: a fusion key plus the unit's
// subordinate flag.
type RankedUnit struct {
	Key         string
	Subordinate bool
}

// FusedUnit is one fused RRFMerge result.
type FusedUnit struct {
	Unit  RankedUnit
	Score float64
}

// RRFMerge fuses per-leg unit rankings (best first) with reciprocal-rank
// fusion, penalizing subordinate units by shifting their effective rank
// (rank+5 against a rank constant of 60). Semantic-only search routes its
// single ranked list through this same merge as a one-leg fusion, so the
// penalty applies identically in both modes. Ties break deterministically by
// ascending key. The merge returns every unit: hybrid search fills its page
// with FillFusedMatches, which passes over units whose message is gone. Each
// leg's entries must already be deduplicated by Key — both callers dedup via
// their display-map seen-checks — since a repeated key within one leg would
// accumulate score twice. This is a local merge rather than kitvec.Merge
// because kit's Merge has no per-hit rank-offset hook for the subordinate
// penalty; upstreaming such a hook would let this collapse onto kit's
// implementation later.
func RRFMerge(legs [][]RankedUnit) []FusedUnit {
	const rankConstant = 60
	const subordinatePenalty = 5
	scores := make(map[string]float64)
	var units []RankedUnit
	for _, leg := range legs {
		for i, u := range leg {
			rank := i + 1
			if u.Subordinate {
				rank += subordinatePenalty
			}
			if _, seen := scores[u.Key]; !seen {
				units = append(units, u)
			}
			scores[u.Key] += 1.0 / float64(rankConstant+rank)
		}
	}
	merged := make([]FusedUnit, len(units))
	for i, u := range units {
		merged[i] = FusedUnit{Unit: u, Score: scores[u.Key]}
	}
	slices.SortFunc(merged, func(a, b FusedUnit) int {
		if a.Score != b.Score {
			if a.Score > b.Score {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Unit.Key, b.Unit.Key)
	})
	return merged
}

// FillFusedMatches returns up to limit matches for fused units, in fused
// order. enrich returns the matches for a window of units and leaves out any
// unit whose anchor message no longer exists, as when the vector index trails
// a sync that shortened a session. Later units take the open places, as they
// do in semantic search. Each window holds only as many units as there are
// open places, so a page that loses no unit is enriched in one pass.
func FillFusedMatches(
	ctx context.Context, merged []FusedUnit, limit int,
	enrich func(context.Context, []FusedUnit) ([]ContentMatch, error),
) ([]ContentMatch, error) {
	out := make([]ContentMatch, 0, min(len(merged), limit))
	for len(merged) > 0 && len(out) < limit {
		window := merged[:min(limit-len(out), len(merged))]
		merged = merged[len(window):]
		matches, err := enrich(ctx, window)
		if err != nil {
			return nil, err
		}
		out = append(out, matches...)
	}
	return out, nil
}

// ApplySubordinatePenalty reorders rank-ordered semantic hits through
// RRFMerge as a one-leg fusion, so mode "semantic" penalizes subordinate
// units exactly like mode "hybrid" (one implementation, no hybrid-only
// special case). Hits keep their own scores; only the order changes. A
// duplicate fusion key (two hits on the same unit) keeps its best-ranked
// hit.
func ApplySubordinatePenalty(hits []VectorHit) []VectorHit {
	leg := make([]RankedUnit, 0, len(hits))
	byKey := make(map[string]VectorHit, len(hits))
	for _, h := range hits {
		key := UnitFusionKey(h.SessionID, h.OrdinalStart)
		if _, dup := byKey[key]; dup {
			continue
		}
		leg = append(leg, RankedUnit{Key: key, Subordinate: h.Subordinate})
		byKey[key] = h
	}
	merged := RRFMerge([][]RankedUnit{leg})
	out := make([]VectorHit, 0, len(merged))
	for _, m := range merged {
		out = append(out, byKey[m.Unit.Key])
	}
	return out
}

// hybridDisplay carries what one fused unit needs for presentation: the
// anchor (session, ordinal) the match reports and enriches by, the unit's
// ordinal span and subordinate flag (structurally derived for a unit-less
// message-granularity FTS hit, see classifyUnitlessHybridHits), plus the
// leg's raw (unredacted) approximate snippet text used only to center the
// redacted window.
type hybridDisplay struct {
	sessionID    string
	ordinal      int
	ordinalStart int
	ordinalEnd   int
	subordinate  bool
	snippet      string
	matchedWords int
	stemQuery    string // FTS query whose stemmed match places the preview
}

// hybridLeg is one rank-ordered fusion leg: entries for RRFMerge plus each
// key's display info.
type hybridLeg struct {
	ranked  []RankedUnit
	display map[string]hybridDisplay
}

// searchContentHybrid runs mode "hybrid": lexical (FTS) and semantic (vector)
// rankings are each over-fetched to k, the vector leg is filtered down to
// sessions passing the filter's metadata scope (the FTS leg filters in SQL),
// FTS message hits are resolved to their containing units, and the two
// rank-ordered leg lists are fused at unit granularity with RRFMerge.
// Returned matches are enriched with session/message metadata via the same
// lookup semantic search uses, ordered by fused score descending, truncated
// to f.Limit.
func (db *DB) searchContentHybrid(
	ctx context.Context, f ContentSearchFilter,
) (ContentSearchPage, error) {
	if err := ValidateSemanticFilter(f); err != nil {
		return ContentSearchPage{}, err
	}
	var searcher VectorSearcher
	if !f.KeywordOnly {
		if searcher = db.getVectorSearcher(); searcher == nil {
			if err := db.vectorUnavailableError(); err != nil {
				return ContentSearchPage{}, err
			}
			return ContentSearchPage{}, ErrSemanticUnavailable
		}
	}
	k := max(f.Limit*4, SemanticOverfetchMin)
	var vecLeg hybridLeg
	var err error
	if searcher != nil {
		vecLeg, err = db.hybridVectorLeg(ctx, f, searcher, k)
		if err != nil {
			return ContentSearchPage{}, err
		}
	}
	if searcher != nil {
		var cancel context.CancelFunc
		ctx, cancel = WithContentScanDeadline(ctx)
		defer cancel()
	}
	if !db.HasFTS(ctx) {
		if err := ctx.Err(); err != nil {
			return ContentSearchPage{}, err
		}
		return ContentSearchPage{}, db.FTSUnavailableError(errFTSUnavailable)
	}
	if f.SessionID == "" {
		release, err := db.acquireFTSLane(ctx)
		if err != nil {
			return ContentSearchPage{}, err
		}
		defer release()
	}
	ftsLeg, err := db.hybridFTSLeg(ctx, f, searcher, k)
	if err != nil {
		return ContentSearchPage{}, err
	}
	if len(vecLeg.ranked) == 0 && len(ftsLeg.ranked) == 0 {
		return ContentSearchPage{}, nil
	}

	merged := RRFMerge([][]RankedUnit{vecLeg.ranked, ftsLeg.ranked})
	matches, err := FillFusedMatches(ctx, merged, f.Limit,
		func(ctx context.Context, units []FusedUnit) ([]ContentMatch, error) {
			return db.enrichHybridMatches(ctx, f, units, vecLeg.display, ftsLeg.display)
		})
	if err != nil {
		return ContentSearchPage{}, err
	}
	return ContentSearchPage{Matches: matches}, nil
}

// hybridVectorLeg over-fetches k semantic unit hits, drops any whose session
// fails the filter's metadata scope (the same child-exclusion-lifted lookup
// searchContentSemantic uses) or whose subordinate flag falls outside
// f.Scope, and returns the survivors as a rank-ordered fusion leg keyed by
// unit. Both filters run before the merge so reciprocal-rank fusion only
// ranks eligible units and a scoped search can still fill the limit.
func (db *DB) hybridVectorLeg(
	ctx context.Context, f ContentSearchFilter, searcher VectorSearcher, k int,
) (hybridLeg, error) {
	leg := hybridLeg{display: make(map[string]hybridDisplay)}
	hits, err := SelectSurvivingVectorHits(ctx, f, searcher, k, db.hybridAllowedSessionIDs)
	if err != nil {
		return hybridLeg{}, err
	}
	for _, h := range hits {
		key := UnitFusionKey(h.SessionID, h.OrdinalStart)
		if _, seen := leg.display[key]; seen {
			continue
		}
		leg.ranked = append(leg.ranked, RankedUnit{Key: key, Subordinate: h.Subordinate})
		leg.display[key] = hybridDisplay{
			sessionID: h.SessionID, ordinal: h.Ordinal, snippet: h.Snippet,
			ordinalStart: h.OrdinalStart, ordinalEnd: h.OrdinalEnd,
			subordinate: h.Subordinate,
		}
	}
	return leg, nil
}

func (db *DB) hybridAllowedSessionIDs(ctx context.Context, f ContentSearchFilter, ids []string) (map[string]bool, error) {
	if f.SessionID == "" && len(ids) > 0 {
		release, err := db.acquireFTSLane(ctx)
		if err != nil {
			return nil, err
		}
		defer release()
	}
	return db.semanticAllowedSessionIDs(ctx, f, ids)
}

// maxHybridFTSBatches caps how many k-row FTS batches hybridFTSLeg fetches.
// It bounds the worst-case work when discard dominates — many rows collapsing
// into one unit, or a narrow f.Scope dropping most rows — while letting the
// leg keep paging past discarded rows instead of under-filling after the
// first batch. The residual is documented: a leg needing survivors deeper
// than maxHybridFTSBatches x k rows can still under-fill.
const maxHybridFTSBatches = 4

// hybridFTSLeg runs a rank-ordered FTS query over the embedded universe
// (role user/assistant, is_system = 0, system-prefix excluded -- the same
// predicate ScanEmbeddableUnits uses), scoped in SQL to sessions passing
// the child-exclusion-lifted filter (semanticSessionScopeSubquery, so both
// hybrid legs see the same universe), resolves each message hit to its
// containing unit, drops units outside f.Scope, and returns up to k hits
// as a rank-ordered fusion leg. A hit inside a unit adopts the unit's fusion
// key and subordinate flag while keeping its own message ordinal as the
// anchor and its FTS snippet for display (the FTS-anchor override); several
// hits in one unit collapse to the best-ranked one. A hit with no containing
// unit keeps a message-granularity key and survives fusion on its own, with
// its range and subordinate flag structurally derived before the scope
// filter and the merge (classifyUnitlessHybridHits), so it is excluded and
// penalized exactly like lexical mode classifies the same anchor.
//
// Rows are fetched in rank-ordered batches of k with OFFSET continuation:
// collapse and scope filtering can discard most of a batch, so the leg keeps
// fetching until it holds k entries, the stream is exhausted, or
// maxHybridFTSBatches is hit. The display seen-check dedups across batches;
// earlier batches rank better, so the best-ranked hit per unit always wins.
// Word searches try one batch first and, when it under-fills, restart from
// one snapshot of all batches.
func (db *DB) hybridFTSLeg(
	ctx context.Context, f ContentSearchFilter, searcher VectorSearcher, k int,
) (hybridLeg, error) {
	leg := hybridLeg{display: make(map[string]hybridDisplay, k)}
	q, words := contentWordsQuery(f.Pattern, messageFTSFold(ctx, db.getReader().QueryRowContext))
	words = words && !explicitFTSExpression(f.Pattern)
	var ranked []hybridDisplay
	if words {
		hits, err := db.hybridWordHits(ctx, f, q, k)
		if err != nil {
			return hybridLeg{}, err
		}
		if err := db.appendHybridFTSHits(ctx, searcher, f.Scope, hits, &leg); err != nil {
			return hybridLeg{}, err
		}
		if len(hits) < k || len(leg.ranked) >= k {
			return leg, nil
		}
		leg = hybridLeg{display: make(map[string]hybridDisplay, k)}
		if ranked, err = db.hybridWordHits(ctx, f, q, k*maxHybridFTSBatches); err != nil {
			return hybridLeg{}, err
		}
	}
	for batch := range maxHybridFTSBatches {
		hits := ranked[min(batch*k, len(ranked)):min((batch+1)*k, len(ranked))]
		var err error
		if !words {
			hits, err = db.fetchHybridFTSBatch(ctx, f, k, batch*k)
		}
		if err != nil {
			return hybridLeg{}, err
		}
		if err := db.appendHybridFTSHits(ctx, searcher, f.Scope, hits, &leg); err != nil {
			return hybridLeg{}, err
		}
		if len(hits) < k || len(leg.ranked) >= k {
			break
		}
	}
	return leg, nil
}

// hybridWordHits lists up to limit embeddable messages by how many query
// words they hold. It reads them all before the leg resolves units, which
// queries outside the snapshot.
func (db *DB) hybridWordHits(
	ctx context.Context, f ContentSearchFilter, q contentWords, limit int,
) ([]hybridDisplay, error) {
	snapshot, err := db.BeginMessageSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = snapshot.Close() }()
	sessionsWhere, sessionsArgs := semanticContentScopeWhere(f)
	filter := contentWordFilter{
		sessionsWhere: sessionsWhere, sessionsArgs: sessionsArgs,
		where: DialoguePredicate("m") + " AND m.role IN ('user','assistant') AND m.is_system = 0 AND " + SystemPrefixSQL("m.content", "m.role"),
	}
	matches, err := selectContentWordPage(ctx, snapshot.tx, f, q, filter, 0, limit)
	if err != nil {
		return nil, err
	}
	hits := make([]hybridDisplay, len(matches))
	for i, m := range matches {
		hits[i] = hybridDisplay{sessionID: m.SessionID, ordinal: m.Ordinal, matchedWords: m.MatchedWords}
	}
	return hits, nil
}

// fetchHybridFTSBatch fetches one rank-ordered batch of at most k FTS message
// rows for hybridFTSLeg, starting at offset. The ORDER BY carries m.id as a
// deterministic tiebreak so OFFSET continuation is stable across batches when
// ranks tie.
func (db *DB) fetchHybridFTSBatch(
	ctx context.Context, f ContentSearchFilter, k, offset int,
) ([]hybridDisplay, error) {
	ftsQuery, err := db.prepareMessageFTSQuery(ctx, f.Pattern)
	if err != nil {
		return nil, err
	}
	scope, scopeArgs := semanticSessionScopeSubquery(f)
	from, predicate, order, args := ftsQuery.contentSQL(ctx, db)
	// SemanticSnippet locates literal terms in the full message; FTS5's
	// snippet() would apply the folded index's positions to the stored text.
	stemQuery := ""
	if len(ftsQuery.literals) == 0 && ftsQuery.table == "messages_fts" {
		stemQuery = ftsQuery.match
	}
	query := fmt.Sprintf(`
		SELECT m.session_id, m.ordinal, '' FROM %s
		WHERE %s AND m.role IN ('user','assistant')
		  AND m.is_system = 0 AND %s AND m.%s
		ORDER BY %sm.id LIMIT ? OFFSET ?`,
		from, predicate, DialoguePredicate("m")+" AND "+SystemPrefixSQL("m.content", "m.role"), scope, order)
	args = append(args, scopeArgs...)

	rows, err := db.getReader().QueryContext(ctx, query, append(args, k, offset)...)
	if err != nil {
		return nil, classifyFTSError(fmt.Errorf("hybrid search fts leg: %w", err))
	}
	defer rows.Close()

	var hits []hybridDisplay
	for rows.Next() {
		hit := hybridDisplay{stemQuery: stemQuery}
		if err := rows.Scan(&hit.sessionID, &hit.ordinal, &hit.snippet); err != nil {
			return nil, fmt.Errorf("scan hybrid fts hit: %w", err)
		}
		hit.snippet = ftsQuery.snippetTerm
		hits = append(hits, hit)
	}
	if err := rows.Err(); err != nil {
		return nil, classifyFTSError(err)
	}
	return hits, nil
}

// ResolveHybridMessageUnits returns empty unit refs without a searcher so
// keyword-only callers derive ranges from the archive.
func ResolveHybridMessageUnits(ctx context.Context, searcher VectorSearcher, refs []MessageRef) ([]UnitRef, error) {
	if searcher == nil {
		return make([]UnitRef, len(refs)), nil
	}
	return searcher.ResolveMessageUnits(ctx, refs)
}

// appendHybridFTSHits resolves one batch of FTS message hits to their
// containing units, classifies unit-less hits structurally (range and
// subordinate flag, so the scope filter and the fusion penalty treat them
// exactly like lexical mode), and accumulates the survivors into leg: hits
// outside scope are dropped, and a unit already seen (within or across
// batches) keeps its earlier, better-ranked entry.
func (db *DB) appendHybridFTSHits(
	ctx context.Context, searcher VectorSearcher, scope string,
	hits []hybridDisplay, leg *hybridLeg,
) error {
	if len(hits) == 0 {
		return nil
	}
	refs := make([]MessageRef, len(hits))
	for i, hit := range hits {
		refs[i] = MessageRef{SessionID: hit.sessionID, Ordinal: hit.ordinal}
	}
	units, err := ResolveHybridMessageUnits(ctx, searcher, refs)
	if err != nil {
		return fmt.Errorf("resolving fts hits to units: %w", err)
	}
	if len(units) != len(refs) {
		return fmt.Errorf(
			"resolving fts hits to units: got %d units for %d refs", len(units), len(refs))
	}

	keys := make([]string, len(hits))
	var unitless []int
	for i := range hits {
		hit := &hits[i]
		keys[i] = MessageFusionKey(hit.sessionID, hit.ordinal)
		hit.ordinalStart, hit.ordinalEnd = hit.ordinal, hit.ordinal
		if units[i].DocKey == "" {
			unitless = append(unitless, i)
			continue
		}
		keys[i] = UnitFusionKey(units[i].SessionID, units[i].OrdinalStart)
		hit.ordinalStart = units[i].OrdinalStart
		hit.ordinalEnd = units[i].OrdinalEnd
		hit.subordinate = units[i].Subordinate
	}
	if err := db.classifyUnitlessHybridHits(ctx, hits, unitless); err != nil {
		return err
	}

	for i, hit := range hits {
		if ScopeExcludes(scope, hit.subordinate) {
			continue
		}
		if _, seen := leg.display[keys[i]]; seen {
			continue
		}
		leg.ranked = append(leg.ranked, RankedUnit{Key: keys[i], Subordinate: hit.subordinate})
		leg.display[keys[i]] = hit
	}
	return nil
}

// enrichHybridMatches looks up session/message metadata for one window of
// fused units (reusing enrichSemanticHits' CTE join) and returns their matches
// in fused-score order, leaving out units whose anchor message no longer
// exists. When the FTS leg contributed to a unit, its display wins: the match
// anchors on the FTS-matched message's ordinal and centers on the FTS snippet
// (the vector leg's chunk anchor may be a different run member).
// SemanticSnippet redacts the full dialogue projection for FTS hits and the
// full content for vector-only hits before cutting a window.
// Unit-less FTS rows already have their range and subordinate flag from
// classifyUnitlessHybridHits, so no derivation runs here.
func (db *DB) enrichHybridMatches(
	ctx context.Context, f ContentSearchFilter, merged []FusedUnit,
	vecDisplay, ftsDisplay map[string]hybridDisplay,
) ([]ContentMatch, error) {
	displays := make([]hybridDisplay, len(merged))
	asHits := make([]VectorHit, len(merged))
	for i, m := range merged {
		d, ok := ftsDisplay[m.Unit.Key]
		if !ok {
			d = vecDisplay[m.Unit.Key]
		}
		displays[i] = d
		asHits[i] = VectorHit{SessionID: d.sessionID, Ordinal: d.ordinal}
	}
	meta, err := db.enrichSemanticHits(ctx, asHits)
	if err != nil {
		return nil, err
	}

	q, _ := contentWordsQuery(f.Pattern, messageFTSFold(ctx, db.getReader().QueryRowContext))
	targets := messageFTSTargets(messageFTSFold(ctx, db.getReader().QueryRowContext), q.forms)
	previewFilter := f
	previewFilter.RevealSecrets = true
	out := make([]ContentMatch, 0, len(merged))
	for i, m := range merged {
		d := displays[i]
		info, ok := meta[semanticHitKey{d.sessionID, d.ordinal}]
		if !ok {
			continue
		}
		content := info.content
		if _, fromFTS := ftsDisplay[m.Unit.Key]; fromFTS {
			content = info.dialogueContent
			stemQuery := d.stemQuery
			if d.matchedWords > 0 {
				if start, end, found := wordSnippetSpan(content, f.Pattern, targets); found {
					d.snippet = previewFilter.BuildSnippet(content, start, end)
				} else {
					stemQuery = q.snippetTerm()
				}
			}
			if stemQuery != "" {
				at, found, err := db.hybridStemSpan(ctx, content, f.Pattern, stemQuery)
				if err != nil {
					return nil, err
				}
				if found {
					d.snippet = previewFilter.BuildSnippet(content, at, at)
				}
			}
		}
		score := m.Score
		out = append(out, ContentMatch{
			SessionID:          d.sessionID,
			Project:            info.project,
			Agent:              info.agent,
			Machine:            info.machine,
			DisplayName:        info.displayName,
			TranscriptRevision: info.transcriptRevision,
			Location:           "message",
			Role:               info.role,
			Ordinal:            d.ordinal,
			OrdinalRange:       [2]int{d.ordinalStart, d.ordinalEnd},
			Subordinate:        d.subordinate,
			Relationship:       info.relationshipType,
			ParentSessionID:    info.parentSessionID,
			Sidechain:          info.isSidechain,
			System:             info.isSystem,
			Timestamp:          info.timestamp,
			Snippet:            f.SemanticSnippet(content, d.snippet),
			MatchedWords:       d.matchedWords,
			Score:              &score,
		})
	}
	return out, nil
}

// stemSpan returns where in body the passage SQLite's word index matches for
// query starts, preferring the one near pattern's words. FTS5's snippet() can't
// say: it applies the folded index's token positions to the stored text.
func stemSpan(ctx context.Context, tx *sql.Tx, body, pattern, query string) (int, bool, error) {
	matches, err := searchtext.PorterMatcher(ctx, tx, messageFTSFold(ctx, tx.QueryRowContext), body, snippetOpen, snippetClose)(query)
	if err != nil {
		return 0, false, err
	}
	// Without delimiters, the offset in the marked text is the offset in body.
	_, at := searchtext.Mark(body, pattern, matches, func(i int) []string { return matches[i : i+1] }, messageFTSSpan(messageFTSFold(ctx, tx.QueryRowContext)), snippetPassage, "", "")
	return at, at >= 0, nil
}

// hybridStemSpan is stemSpan in a read transaction of its own.
func (db *DB) hybridStemSpan(ctx context.Context, body, pattern, query string) (int, bool, error) {
	tx, err := db.getReader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return 0, false, fmt.Errorf("starting snippet read: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	return stemSpan(ctx, tx, body, pattern, query)
}

// UniqueSessionIDs returns the distinct session IDs referenced by hits.
// Order is irrelevant: the result only feeds an IN (...) clause.
func UniqueSessionIDs(hits []VectorHit) []string {
	seen := make(map[string]bool, len(hits))
	ids := make([]string, 0, len(hits))
	for _, h := range hits {
		if !seen[h.SessionID] {
			seen[h.SessionID] = true
			ids = append(ids, h.SessionID)
		}
	}
	return ids
}

// semanticAllowedSessionIDs runs one query per maxSQLVars-sized chunk of ids
// returning activity eligibility for ids passing the other metadata filters
// (project, agent, date range, one-shot/automated, ...), reusing the same
// SessionFilter mapping sessionScopeSubquery uses so the two paths cannot
// drift apart. Like semanticSessionScopeSubquery it deliberately omits the
// sidebar-child exclusion and exempts child sessions from the one-shot
// gate (SemanticContentSessionFilter): in semantic/hybrid modes Scope
// supersedes IncludeChildren, so subordinate units stay visible to the
// vector leg. Chunking keeps each query's bind count under SQLite's
// 999-variable limit: a semantic overfetch can surface hits from thousands
// of distinct sessions, well past a single IN clause's budget.
func (db *DB) semanticAllowedSessionIDs(
	ctx context.Context, f ContentSearchFilter, ids []string,
) (map[string]bool, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	sessionFilter := SemanticContentSessionFilter(f)
	sessionFilter.ExcludeActiveSince = time.Time{}
	b := NewQueryBuilder(SQLiteQueryDialect(), 0)
	activity := "1"
	if !f.ExcludeActiveSince.IsZero() {
		activity = b.ExcludeActiveSincePredicate(f.ExcludeActiveSince)
	}
	where, filterArgs := buildSessionBaseFilter(sessionFilter)
	where, filterArgs = AppendExcludeSessionIDs(where, filterArgs, "id", f.ExcludeSessionIDs)
	filterArgs = append(b.Args(), filterArgs...)
	query := "SELECT id, " + activity + " FROM sessions WHERE " + where + " AND id IN "

	allowed := make(map[string]bool, len(ids))
	err := queryChunked(ids, func(chunk []string) error {
		placeholders, chunkArgs := InPlaceholders(chunk)
		args := make([]any, 0, len(filterArgs)+len(chunkArgs))
		args = append(args, filterArgs...)
		args = append(args, chunkArgs...)

		rows, err := db.getReader().QueryContext(ctx, query+placeholders, args...)
		if err != nil {
			return fmt.Errorf("semantic search session scope: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			var activityAllowed bool
			if err := rows.Scan(&id, &activityAllowed); err != nil {
				rows.Close()
				return fmt.Errorf("scan semantic session id: %w", err)
			}
			allowed[id] = activityAllowed
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		return rows.Close()
	})
	if err != nil {
		return nil, err
	}
	return allowed, nil
}

// semanticHitKey identifies a (session_id, ordinal) pair for enrichment
// lookup.
type semanticHitKey struct {
	sessionID string
	ordinal   int
}

// semanticHitInfo is the session/message metadata enrichSemanticHits attaches
// to a surviving hit. content is the message's full, un-truncated content;
// dialogueContent is its full dialogue projection for FTS-contributed hits.
// Snippets use these bodies rather than pre-truncated searcher text, so secret
// redaction sees the same whole-body context the substring/regex/fts paths
// give it instead of a fragment that can split a secret at the truncation
// boundary. relationshipType, parentSessionID, and isSidechain carry the
// hit's lineage — joined here from sessions.db (the vector mirror does not
// store lineage per hit); isSidechain is the ANCHOR ordinal's message flag.
type semanticHitInfo struct {
	project, agent, role, timestamp, content string
	dialogueContent                          string
	machine                                  string
	displayName                              *string
	transcriptRevision                       string
	relationshipType, parentSessionID        string
	isSidechain, isSystem                    bool
}

// enrichHitsChunk is the max hits enrichSemanticHits binds per VALUES CTE
// query. Each hit binds 2 params (session_id, ordinal), so this halves the
// shared maxSQLVars chunk to keep 2*chunk within SQLite's 999-variable limit.
const enrichHitsChunk = maxSQLVars / 2

// enrichSemanticHits looks up session/message metadata for hits' (session_id,
// ordinal) pairs via a "WITH hits(session_id, ordinal) AS (VALUES ...)" CTE
// joined to messages/sessions, one query per enrichHitsChunk-sized slice of
// hits (a semantic overfetch can carry thousands of hits, well past what one
// VALUES clause can bind). SQLite versions without row-value IN support over
// VALUES rule out "(session_id, ordinal) IN (VALUES ...)"; the CTE join form
// works everywhere.
func (db *DB) enrichSemanticHits(
	ctx context.Context, hits []VectorHit,
) (map[semanticHitKey]semanticHitInfo, error) {
	out := make(map[semanticHitKey]semanticHitInfo, len(hits))
	for start := 0; start < len(hits); start += enrichHitsChunk {
		if err := func() error {
			chunk := hits[start:min(start+enrichHitsChunk, len(hits))]

			values := make([]string, len(chunk))
			args := make([]any, 0, len(chunk)*2)
			for i, h := range chunk {
				values[i] = "(?, ?)"
				args = append(args, h.SessionID, h.Ordinal)
			}
			query := "WITH hits(session_id, ordinal) AS (VALUES " +
				strings.Join(values, ", ") + ") " +
				"SELECT m.session_id, s.project, s.agent, s.machine, COALESCE(s.display_name, s.session_name), m.role, m.ordinal, " +
				"COALESCE(m.timestamp, ''), m.content, COALESCE(m.dialogue_text, m.content), " +
				"s.transcript_revision, " +
				"s.relationship_type, " +
				"COALESCE(s.parent_session_id, ''), m.is_sidechain, m.is_system " +
				"FROM hits h " +
				"JOIN messages m ON m.session_id = h.session_id AND m.ordinal = h.ordinal " +
				"JOIN sessions s ON s.id = m.session_id WHERE " + NotWithdrawnSQL("m")

			rows, err := db.getReader().QueryContext(ctx, query, args...)
			if err != nil {
				return fmt.Errorf("semantic search enrich: %w", err)
			}
			defer rows.Close()
			for rows.Next() {
				var key semanticHitKey
				var info semanticHitInfo
				if err := rows.Scan(&key.sessionID, &info.project, &info.agent, &info.machine, &info.displayName,
					&info.role, &key.ordinal, &info.timestamp, &info.content, &info.dialogueContent,
					&info.transcriptRevision,
					&info.relationshipType, &info.parentSessionID,
					&info.isSidechain, &info.isSystem); err != nil {
					rows.Close()
					return fmt.Errorf("scan semantic hit: %w", err)
				}
				out[key] = info
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return err
			}
			if err := rows.Close(); err != nil {
				return err
			}

			return nil
		}(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// snippetTruncationMarkers are the elision markers left by the two sources of
// approximate snippet text semantic/hybrid modes locate within a message's
// full content: the vector index's trailing unicode ellipsis
// (internal/vector's truncateRunes) and FTS5 snippet()'s literal "..." marker
// (used at both ends), configured as fetchHybridFTSBatch's 5th snippet()
// argument.
var snippetTruncationMarkers = []string{"...", "…"}

// approxSnippetSpan locates approx (a searcher-provided chunk/snippet or
// FTS snippet() fragment, possibly elided at one or both ends) within the
// message's full content, returning the byte span to center a redacted
// window on. approx is trimmed of elision markers first since those markers
// are not literal substrings of content. Returns ok=false when approx cannot
// be located verbatim (e.g. content changed since the snippet was derived),
// leaving the caller to fall back to some other span -- content itself is
// always what gets redacted, so a miss here only affects centering, not the
// redaction guarantee.
func approxSnippetSpan(content, approx string) (start, end int, ok bool) {
	trimmed := strings.TrimSpace(approx)
	for _, marker := range snippetTruncationMarkers {
		trimmed = strings.TrimSpace(strings.TrimSuffix(trimmed, marker))
		trimmed = strings.TrimSpace(strings.TrimPrefix(trimmed, marker))
	}
	if trimmed == "" {
		return 0, 0, false
	}
	off := strings.Index(content, trimmed)
	if off < 0 {
		return 0, 0, false
	}
	return off, off + len(trimmed), true
}

// SemanticSnippet builds the returned snippet for "semantic" and "hybrid"
// matches from the full message body, using its dialogue projection for FTS
// hits. The searcher's pre-truncated approx only locates the window:
// redaction (BuildSnippet -> secrets.RedactWindow) must see the whole body so a
// secret straddling approx's truncation boundary cannot leak a fragment that
// full-content redaction would otherwise catch. approx is used only to
// center the window; when it cannot be located in content, FTSSnippetRange
// centers on the query pattern instead, and failing that on the start of
// content -- content is still what gets redacted either way.
func (f ContentSearchFilter) SemanticSnippet(content, approx string) string {
	if start, end, ok := approxSnippetSpan(content, approx); ok {
		return f.BuildSnippet(content, start, end)
	}
	start, end := ftsSnippetRange(f.Pattern, content, searchtext.Span)
	return f.BuildSnippet(content, start, end)
}

func imageTextSearchBranches(f ContentSearchFilter, scope, eventAnchorJoin, predicate string, regex bool, callFilter, eventFilter string) []string {
	legacy := ""
	textAlias := "snippet"
	if regex {
		legacy = ", 0 AS legacy_thinking"
		textAlias = "body"
	}
	cache := `JOIN image_text_occurrences o ON o.session_id=s.id
 JOIN image_text_cache c ON c.image_hash=o.image_hash AND c.succeeded=1`
	call := fmt.Sprintf(`SELECT DISTINCT tc.session_id AS session_id,s.project AS project,s.agent AS agent,s.transcript_revision AS transcript_revision,'tool_result' AS location,'assistant' AS role,tc.tool_name AS tool_name,mm.ordinal AS ordinal,COALESCE(mm.timestamp,'') AS ts,c.text AS %s,COALESCE(s.ended_at,s.started_at,'') AS sort_ts,5 AS src,tc.id AS row_id%s
 FROM tool_calls tc JOIN messages mm ON mm.id=tc.message_id JOIN sessions s ON s.id=tc.session_id %s
 WHERE o.call_id=tc.id AND %s AND `+noToolResultEventsSQL+` AND tc.%s%s`, textAlias, legacy, cache, predicate, scope+" AND "+LexicalAnchorScopeSQL(f, "s", "mm", SQLiteQueryDialect()), callFilter)
	event := fmt.Sprintf(`SELECT DISTINCT tre.session_id,s.project,s.agent,s.transcript_revision,'tool_result','assistant',COALESCE(tc.tool_name, ''),tre.tool_call_message_ordinal,COALESCE(tre.timestamp,''),c.text,COALESCE(s.ended_at,s.started_at,''),6 AS src,tre.id AS row_id%s
 FROM sessions s %s
 CROSS JOIN tool_result_events tre ON tre.id=o.event_id AND tre.session_id=s.id %s
 WHERE %s AND tre.%s%s`, legacy, cache, eventAnchorJoin, predicate, scope+" AND "+LexicalAnchorScopeSQL(f, "s", "m", SQLiteQueryDialect()), eventFilter)
	return []string{call, event}
}

func promptImageSearchBranch(f ContentSearchFilter, scope, predicate string, regex bool) string {
	body, extra := "snippet", ""
	if regex {
		body, extra = "body", ", 0 AS legacy_thinking"
	}
	system := "1=1"
	if f.ExcludeSystem {
		system = "m.is_system = 0 AND " + SystemPrefixSQL("m.content", "m.role")
	}
	return fmt.Sprintf(`SELECT DISTINCT m.session_id,s.project,s.agent,s.transcript_revision,`+MessageLocationSQL+` AS location,'user' AS role,'' AS tool_name,m.ordinal,COALESCE(m.timestamp,'') AS ts,c.text AS %s,COALESCE(s.ended_at,s.started_at,'') AS sort_ts,7 AS src,m.id AS row_id%s
 FROM messages m JOIN sessions s ON s.id=m.session_id JOIN image_text_occurrences o ON o.message_id=m.id AND o.session_id=m.session_id JOIN image_text_cache c ON c.image_hash=o.image_hash AND c.succeeded=1
 WHERE `+f.MessageRowPredicate()+` AND %s AND m.%s AND %s`, body, extra, predicate, scope+" AND "+LexicalAnchorScopeSQL(f, "s", "m", SQLiteQueryDialect()), system)
}
