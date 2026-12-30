package db

import (
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/searchtext"
	"go.kenn.io/agentsview/internal/secrets"
	"go.kenn.io/agentsview/internal/stringutil"
	"go.kenn.io/kit/textcut"
)

const ContentSnippetRadius = 60 // chars of context on each side of a match

type ContentScanBudgetKey struct{}

type ContentScanBudget struct {
	Mu       sync.Mutex
	Deadline time.Time
	Wait     time.Duration
}

// ContentSearchFilter parameterises SearchContent. Session-scoping fields
// mirror SessionFilter; they are mapped through buildSessionFilter so the
// include-children / one-shot / orphan logic is shared, not reimplemented.
type ContentSearchFilter struct {
	Pattern       string
	Mode          string   // "substring" (default) | "regex" | "literal" | "fts" | "terms" | "semantic" | "hybrid"
	AllowPartial  bool     // accept one hybrid lookup when the other fails or runs late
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
	// GitBranch is a BranchListSep-joined list of opaque (project, branch) tokens (EncodeBranchFilterToken).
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
	SemanticErr error          `json:"-"`
	KeywordLate bool           `json:"-"`
	Matches     []ContentMatch `json:"matches"`
	NextCursor  int            `json:"next_cursor,omitempty"`
}

// SearchInputError marks a content-search failure caused by invalid user
// input (bad regex, unknown source, invalid mode) rather than an internal
// fault, so HTTP callers can map it to 400 instead of 500.
type SearchInputError struct{ Msg string }

func (e *SearchInputError) Error() string { return e.Msg }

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
	where := BuildSessionFilterWithBuilder(sf, b, "")
	if !f.ExcludeActiveSince.IsZero() {
		where += " AND " + b.ExcludeActiveSincePredicate(f.ExcludeActiveSince)
	}
	return where, b.Args()
}

// ContentScopeWhere is the sessions-table WHERE clause, with its args, that
// selects the sessions a substring, regex, or fts search reads.
func ContentScopeWhere(f ContentSearchFilter) (string, []any) {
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

func HasSource(f ContentSearchFilter, name string) bool {
	return slices.Contains(f.Sources, name)
}

// DialoguePredicate excludes standalone tool output from conversation searches.
func DialoguePredicate(alias string) string {
	return "(" + alias + ".role NOT IN ('user','assistant') OR " + alias + ".source_subtype <> '" + parser.SourceSubtypeToolResult + "')"
}

const ToolOutputPredicate = "m.role IN ('user','assistant') AND m.source_subtype = '" + parser.SourceSubtypeToolResult + "'"

// SearchToolOutput includes standalone output only when no call metadata is needed.
func (f ContentSearchFilter) SearchToolOutput() bool {
	return (f.Mode == "" || f.Mode == "substring" || f.Mode == "regex" || f.Mode == "literal") &&
		HasSource(f, "tool_result") && !f.FailedOnly && f.Tool == ""
}

// MessageRowPredicate returns an empty string when neither source reads messages.
func (f ContentSearchFilter) MessageRowPredicate() string {
	if HasSource(f, "messages") {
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

// ToolResultLegacyBranches reports whether tool results stored on the call
// itself can match. They record no result status.
func (f ContentSearchFilter) ToolResultLegacyBranches() bool { return !f.FailedOnly }

// ImageTextBranches reports whether text read from result images can match.
// It records no result status. Tool filters apply through the owning call or
// event.
func (f ContentSearchFilter) ImageTextBranches() bool { return !f.FailedOnly }

// A tool_use_id can be empty or reused. Match an event (tre) to its call
// (tc) by the call's position in the session.
const toolResultPositionSQL = `tre.session_id = tc.session_id
	AND tre.tool_call_message_ordinal = mm.ordinal AND tre.call_index = tc.call_index`

// Only a content-bearing event replaces its call's stored result. A
// timing-only event leaves the result as the sole searchable payload.
const NoToolResultEventsSQL = `NOT EXISTS (SELECT 1 FROM tool_result_events tre
	WHERE ` + toolResultPositionSQL + ` AND tre.content <> '')`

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

// SubstringSnippet builds the snippet for a substring match: it locates the
// case-insensitive pattern in body (the predicate already matched, so it is present;
// fall back to the start of the body if case-folding cannot locate it) and
// windows it.
func (f ContentSearchFilter) SubstringSnippet(body string) string {
	start, end, _ := stringutil.CaseInsensitiveSpan(body, f.Pattern)
	return f.BuildSnippet(body, start, end)
}

const maxRegexSQLLiterals = 8

func CapRegexLiterals[T any](literals []T) []T {
	if len(literals) > maxRegexSQLLiterals {
		return literals[:maxRegexSQLLiterals]
	}
	return literals
}

// LiteralEscapedText is raw text a decoded literal match can hide in: JSON
// escapes of printable ASCII (\u0020 through \u007e) and code-mode calls.
// Escapes of control characters, such as ANSI colour, don't qualify a row.
var LiteralEscapedText = []string{`\u002`, `\u003`, `\u004`, `\u005`, `\u006`, `\u007`, "tools."}

// RegexText is text required by every match and whether it folds case.
type RegexText struct {
	Text    string
	Fold    bool
	Decoded bool
}

// FTSPreview builds each full-text row's snippet, locating operands with span.
func (f ContentSearchFilter) FTSPreview(
	span func(string, string) (int, int, bool), expr *FTSExpr, segmentedTerm string,
) func(body, hits string) string {
	return func(body, hits string) string {
		if expr != nil {
			start, end := sqliteFTSSnippetRange(f.Pattern, body, expr, hits, span)
			return f.BuildSnippet(body, start, end)
		}
		return f.FTSSnippet(body, segmentedTerm, span)
	}
}

// FTSSnippet builds the snippet for an FTS match. FTS matching is tokenized, so
// there is no exact byte offset; it centers on the first case-insensitive
// occurrence of the de-quoted query phrase, falling back to the query's first
// token, then a segmented term if supplied, then to the start. Trying the whole
// phrase first keeps a phrase query ("foo bar") centered on the phrase rather
// than on a stray earlier "foo". The approximation only affects snippet
// centering, not redaction, which scans the full body.
func (f ContentSearchFilter) FTSSnippet(body, segmentedTerm string, span func(string, string) (int, int, bool)) string {
	start, end := FTSSnippetRange(f.Pattern, body, span)
	if start == end && segmentedTerm != "" {
		start, end, _ = span(body, segmentedTerm)
	}
	return f.BuildSnippet(body, start, end)
}

func FTSSnippetRange(pattern, body string, span func(string, string) (int, int, bool)) (int, int) {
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
	start, end, _ := firstFTSTermSpan(body, expr.PositiveTerms(), span)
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
	for i, t := range expr.Terms() {
		held[t] = i < len(hits) && hits[i] == '1'
	}
	matched := expr.matchedTerms(func(t *FTSExpr) bool { return held[t] })
	start, end, _ := firstFTSTermSpan(body, matched, span)
	return start, end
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

// NotWithdrawnSQL drops rows the user rewound. Their tool calls and results
// share the message anchor, so they go with them.
func NotWithdrawnSQL(anchorAlias string) string {
	return "COALESCE(" + anchorAlias + ".source_subtype, '') <> '" + parser.SourceSubtypeWithdrawn + "'"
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
	start, end := FTSSnippetRange(f.Pattern, content, searchtext.Span)
	return f.BuildSnippet(content, start, end)
}
