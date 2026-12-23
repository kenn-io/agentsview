package db

import (
	"context"
	"time"

	"go.kenn.io/agentsview/internal/usagefacts"
	"go.kenn.io/kit/textcut"
)

// This file is the single centralized validation and sanitization pass
// over parser output after it has been converted to DB rows. Every
// session batch write flows through ValidateAndSanitize before
// persistence, so sync, upload, and import-style paths are covered
// uniformly instead of relying on scattered per-extraction-site guards.
//
// POLICY: prefer sanitize/clamp over DROP. A not-yet-considered agent
// format may legitimately carry a value we do not expect; clamping or
// blanking the offending field keeps the rest of the row rather than
// discarding a real session. No row is ever dropped here.
//
// Per-field policy:
//   - Role: out-of-enum is coerced to "" rather
//     than persisted as a garbage string. Known roles, including the
//     empty role, pass through unchanged.
//   - Free-text strings (content, thinking text, model, source-tracking
//     ids, usage source/cost fields): passed through SanitizeUTF8,
//     which strips NUL bytes, fixes invalid UTF-8, and removes control
//     runes (C0/C1/DEL) other than \n \t \r. The per-rune strip matters
//     because C1 controls are valid two-byte UTF-8 and survive a plain
//     UTF-8 validity check; a verified repro carried an ESC ]0;...BEL
//     terminal escape through intact.
//   - Model: clamped to MaxModelLen bytes. Real model ids are well under
//     that; a verified repro pushed a multi-megabyte printable string
//     through as a model id. A usage event with a cost but no model is
//     labeled usagefacts.UnknownModel so usage reads keep it.
//   - Token counts: clamped to maxPlausibleTokens. Implausible values
//     (e.g. a nanosecond-latency counter misread as a token field) are
//     bounded rather than stored verbatim.
//   - Timestamps: an absurd value outside the plausibility window is
//     blanked. Empty-string handling is preserved as-is so downstream
//     localTime treats a blanked timestamp as invalid.
//
// Message.TokenUsage (jsontext.Value) and transient
// ToolResults.ContentRaw are intentionally not run through this pass. They are
// raw provider payloads, not persisted display text. Persisted result content
// (tool_calls.result_content and tool_result_events.content) follows the same
// text contract as Message.Content, with length fields reduced by the
// stripped-byte delta so re-ingest rewrites historical poison rows into the
// stable stored shape. Persisted tool-call input JSON (tool_calls.input_json,
// as of dataVersion 59) is sanitized without length tracking since no length
// column exists for it.
//
// CRITICAL idempotency invariant: SanitizeUTF8 is the shared
// sanitization seam used here, by the local fingerprint builders, and
// by the PG push/readback path. Because the values stored by this pass
// are already sanitized, re-running SanitizeUTF8 on the readback (as the
// fingerprint and push paths do) is a no-op, so fingerprints computed
// over stored rows match the ones computed on push and a pushed session
// is not needlessly rewritten. ValidateAndSanitize must therefore stay
// idempotent: ValidateAndSanitize over its own output produces no
// further fixes.

const (
	validRoleUser      = "user"
	validRoleAssistant = "assistant"
	validRoleSystem    = "system"
	validRoleTool      = "tool"
)

const (
	// MaxModelLen bounds the stored model id length in bytes. Real
	// model identifiers are far shorter; the cap defends against a
	// large printable field misclassified as a model name.
	MaxModelLen = 128

	// maxPlausibleTokens bounds token counts to a sane maximum. It
	// mirrors the parser-side constant of the same name in
	// internal/parser/antigravity.go and the db-layer aggregation clamp;
	// all three are intentionally equal.
	maxPlausibleTokens = MaxPlausibleTokens

	// minPlausibleYear and maxPlausibleYear bound acceptable
	// timestamps. The window matches the 2000..2100 plausibility range
	// the antigravity proto parser already uses for decoded timestamps.
	minPlausibleYear = 2000
	maxPlausibleYear = 2100

	// maxIDLen and maxFilePathLen bound values that PostgreSQL indexes. An
	// index entry holds about 2,700 bytes, and a longer value fails the push of
	// its session every time. Real IDs and paths are far shorter.
	maxIDLen       = 512
	maxFilePathLen = 2048
)

func validMessageRole(role string) bool {
	switch role {
	case "", validRoleUser, validRoleAssistant, validRoleSystem, validRoleTool:
		return true
	default:
		return false
	}
}

// ValidationStats records per-category fix counts from a single
// ValidateAndSanitize pass. It exists so a later anomaly-counter task
// can surface these numbers; current callers may ignore it.
type ValidationStats struct {
	ControlCharsStripped int
	ModelClamped         int
	TokensClamped        int
	RoleCoerced          int
	TimestampsBlanked    int
}

// add accumulates another stats value into the receiver.
func (s *ValidationStats) add(o ValidationStats) {
	s.ControlCharsStripped += o.ControlCharsStripped
	s.ModelClamped += o.ModelClamped
	s.TokensClamped += o.TokensClamped
	s.RoleCoerced += o.RoleCoerced
	s.TimestampsBlanked += o.TimestampsBlanked
}

// ValidateAndSanitize applies the central validation contract in place
// to the db-layer rows for one session and returns the fix counts. Any
// of the arguments may be nil/empty; only the non-empty ones are
// processed. It is the single path every session write passes through
// before persistence, and it is idempotent.
func ValidateAndSanitize(
	s *Session, msgs []Message, events []UsageEvent,
) ValidationStats {
	stats, _ := ValidateAndSanitizeContext(
		context.Background(), s, msgs, events,
	)
	return stats
}

// ValidateAndSanitizeContext applies the central validation contract while
// allowing bounded callers to stop between rows.
func ValidateAndSanitizeContext(
	ctx context.Context,
	s *Session, msgs []Message, events []UsageEvent,
) (ValidationStats, error) {
	var stats ValidationStats
	if err := ctx.Err(); err != nil {
		return stats, err
	}
	if s != nil {
		stats.add(SanitizeSession(s))
	}
	for i := range msgs {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		stats.add(SanitizeMessage(&msgs[i]))
	}
	for i := range events {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		stats.add(SanitizeUsageEvent(&events[i]))
	}
	return stats, ctx.Err()
}

// SanitizeMessage applies the contract to a single message row.
func SanitizeMessage(m *Message) ValidationStats {
	var stats ValidationStats

	if !validMessageRole(m.Role) {
		m.Role = ""
		stats.RoleCoerced++
	}

	// Adjust ContentLength by the DELTA of bytes the sanitizer removed
	// rather than overwriting it with len(Content). Some parsers set
	// ContentLength to a semantic value that intentionally differs from
	// len(Content) -- e.g. a thinking/reasoning-inclusive length, or a
	// tool-only message with empty display Content but a nonzero work
	// length. Overwriting would corrupt content_length (and the
	// fingerprint/diff behavior that reads it) for normal messages where
	// nothing was stripped. By subtracting only the removed bytes we
	// preserve the parser's semantic length when no control runes are
	// stripped, and keep content_length consistent with the stored bytes
	// when they are. The latter also prevents a spurious archive-update
	// rewrite every sync: visualStudioCopilotMessageHasArchiveUpdate
	// treats equal ContentLength with differing Content as an update,
	// which would false-fire forever when stored content was stripped but
	// its length stayed raw; the reconcile path sanitizes re-parsed
	// content before comparing, so the lengths stay aligned.
	sanitizeLengthTrackedString(
		&m.Content, &m.ContentLength, &stats,
	)
	sanitizeStringPtrField(m.DialogueText, &stats)
	// Match the sanitization used for archived text without counting this
	// transient field in the stored row's validation stats.
	m.PriorContent = SanitizeUTF8(m.PriorContent)
	origThinkingLen := len(m.ThinkingText)
	sanitizeStringField(&m.ThinkingText, &stats)
	if removed := origThinkingLen - len(m.ThinkingText); removed > 0 {
		// Some parsers include ThinkingText in ContentLength. If the
		// current length still has semantic bytes beyond the sanitized
		// visible Content, subtract stripped thinking bytes from that
		// excess without driving the length below stored Content.
		excess := m.ContentLength - len(m.Content)
		if excess > 0 {
			if removed > excess {
				removed = excess
			}
			m.ContentLength -= removed
		}
	}
	// Keep the parser's classification even when dialogue equals Content.
	// NULL also represents older or unclassified messages, so storage drops
	// an equal copy only with a marker (see StoredDialogue).
	sanitizeIDField(&m.ClaudeMessageID, &stats)
	sanitizeIDField(&m.ClaudeRequestID, &stats)
	sanitizeStringField(&m.SourceType, &stats)
	sanitizeStringField(&m.SourceSubtype, &stats)
	sanitizeStringField(&m.PromptSource, &stats)
	for i := range m.DirectSkills {
		sanitizeStringField(&m.DirectSkills[i].SkillName, &stats)
	}
	sanitizeIDField(&m.SourceUUID, &stats)
	sanitizeIDField(&m.SourceParentUUID, &stats)

	for i := range m.ToolCalls {
		sanitizeToolCallContent(&m.ToolCalls[i], &stats)
	}

	sanitizeStringField(&m.Model, &stats)
	if ClampModel(&m.Model) {
		stats.ModelClamped++
	}
	sanitizeStringField(&m.ReasoningEffort, &stats)

	if clampTokens(&m.ContextTokens) {
		stats.TokensClamped++
	}
	if clampTokens(&m.OutputTokens) {
		stats.TokensClamped++
	}

	if BlankImplausibleTimestamp(&m.Timestamp) {
		stats.TimestampsBlanked++
	}

	return stats
}

func sanitizeToolCallContent(
	tc *ToolCall, stats *ValidationStats,
) {
	// InputJSON is raw model output and can carry NUL/control bytes
	// just like result content; unsanitized rows break replica pushes
	// and force the resync copy path to re-scan them (#945).
	sanitizeStringField(&tc.InputJSON, stats)
	sanitizeStringField(&tc.ToolName, stats)
	sanitizeStringField(&tc.Category, stats)
	sanitizeStringField(&tc.SkillName, stats)
	sanitizeStringField(&tc.ToolUseID, stats)
	sanitizeIDField(&tc.SubagentSessionID, stats)
	sanitizeStringField(&tc.FilePath, stats)
	if len(tc.FilePath) > maxFilePathLen {
		tc.FilePath = ""
	}
	// The recorded rendering must keep matching the message content byte
	// for byte after the content is sanitized, so it gets the same
	// treatment. Its stripped bytes are already counted under the content.
	tc.Rendering = SanitizeUTF8(tc.Rendering)
	sanitizeLengthTrackedString(
		&tc.ResultContent, &tc.ResultContentLength, stats,
	)
	for i := range tc.ResultEvents {
		sanitizeLengthTrackedString(
			&tc.ResultEvents[i].Content,
			&tc.ResultEvents[i].ContentLength,
			stats,
		)
		sanitizeStringField(&tc.ResultEvents[i].ToolUseID, stats)
		sanitizeStringField(&tc.ResultEvents[i].AgentID, stats)
		sanitizeIDField(&tc.ResultEvents[i].SubagentSessionID, stats)
		sanitizeStringField(&tc.ResultEvents[i].Source, stats)
		sanitizeStringField(&tc.ResultEvents[i].Status, stats)
	}
}

// SanitizeToolCall applies the parser-derived content contract to one tool
// call that is being updated outside a normal message write.
func SanitizeToolCall(tc *ToolCall) ValidationStats {
	var stats ValidationStats
	sanitizeToolCallContent(tc, &stats)
	return stats
}

// SanitizeUsageEvent applies the contract to a single usage event row.
func SanitizeUsageEvent(ev *UsageEvent) ValidationStats {
	var stats ValidationStats

	sanitizeStringField(&ev.Source, &stats)
	sanitizeStringField(&ev.CostStatus, &stats)
	sanitizeStringField(&ev.CostSource, &stats)
	sanitizeStringField(&ev.DedupKey, &stats)

	sanitizeStringField(&ev.Model, &stats)
	if ClampModel(&ev.Model) {
		stats.ModelClamped++
	}
	// Usage reads require a model. A costed event that names none goes to
	// the unknown-model bucket so its tokens and cost still count; it has no
	// catalog rate, so only its own cost prices it.
	if ev.Model == "" && ev.Cost != nil {
		ev.Model = usagefacts.UnknownModel
	}

	if clampUsageEventTokens(ev.Source, &ev.InputTokens) {
		stats.TokensClamped++
	}
	if clampUsageEventTokens(ev.Source, &ev.OutputTokens) {
		stats.TokensClamped++
	}
	if clampUsageEventTokens(ev.Source, &ev.CacheCreationInputTokens) {
		stats.TokensClamped++
	}
	if clampUsageEventTokens(ev.Source, &ev.CacheReadInputTokens) {
		stats.TokensClamped++
	}
	if clampUsageEventTokens(ev.Source, &ev.ReasoningTokens) {
		stats.TokensClamped++
	}

	if BlankImplausibleTimestamp(&ev.OccurredAt) {
		stats.TimestampsBlanked++
	}

	return stats
}

func clampUsageEventTokens(source string, p *int) bool {
	if p == nil {
		return false
	}
	if source == "session" {
		if *p < 0 {
			*p = 0
			return true
		}
		return false
	}
	return clampTokens(p)
}

// SanitizeSession applies the contract to the session row's free-text
// and timestamp fields. Session token totals (TotalOutputTokens,
// PeakContextTokens) are NOT clamped to maxPlausibleTokens here: a
// session total legitimately exceeds the per-message bound by summing
// many rows, so clamping it to that bound would corrupt long sessions.
// Instead the write paths re-derive row-derived totals from the
// per-message and per-usage-event rows AFTER this pass clamps them (see
// sanitizeSessionBatchWrite and the clamped accumulation feeding sync
// writeIncremental), so a corrupt single row cannot stay stranded in
// the session totals while its row is clamped. Summary-derived totals
// (agents that set session totals from a session-level usage summary,
// e.g. Warp/Vibe/Hermes/Zed) match no per-row source and are left as-is.
func SanitizeSession(s *Session) ValidationStats {
	var stats ValidationStats

	sanitizeStringField(&s.Project, &stats)
	sanitizeStringField(&s.GroupKey, &stats)
	sanitizeStringField(&s.Machine, &stats)
	sanitizeStringField(&s.Agent, &stats)
	sanitizeStringField(&s.AgentLabel, &stats)
	sanitizeStringField(&s.Entrypoint, &stats)
	sanitizeStringField(&s.SessionKind, &stats)
	sanitizeStringField(&s.Cwd, &stats)
	sanitizeStringField(&s.GitBranch, &stats)
	for i := range s.PRLinks {
		sanitizeStringField(&s.PRLinks[i].URL, &stats)
		sanitizeStringField(&s.PRLinks[i].Host, &stats)
		sanitizeStringField(&s.PRLinks[i].Repository, &stats)
	}
	sanitizeStringField(&s.SourceSessionID, &stats)
	sanitizeStringField(&s.ForkedFromSessionID, &stats)
	sanitizeStringField(&s.SourceVersion, &stats)
	sanitizeStringField(&s.TranscriptFidelity, &stats)
	sanitizeStringPtrField(s.FirstMessage, &stats)
	sanitizeStringPtrField(s.SessionName, &stats)
	sanitizeStringPtrField(s.TerminationStatus, &stats)

	if next, blanked := BlankImplausibleTimestampPtr(s.StartedAt); blanked {
		s.StartedAt = next
		stats.TimestampsBlanked++
	}
	if next, blanked := BlankImplausibleTimestampPtr(s.EndedAt); blanked {
		s.EndedAt = next
		stats.TimestampsBlanked++
	}

	// A session cannot be its own parent. A parser or an imported artifact
	// that reports one (corrupt or crafted source data) must not store it:
	// the hierarchy queries would treat the row as a non-root and hide it,
	// and linking ignores self-referential spawn edges, so nothing would
	// later correct it. The claim falls back to the parser-derived parent
	// when that names another session, and is dropped otherwise;
	// relationship_type stays intact so a real spawn edge can still link
	// the row. This mirrors clearSelfParentedSessionsSQL.
	if s.ParserParentSessionID != nil && *s.ParserParentSessionID == s.ID {
		s.ParserParentSessionID = nil
	}
	if s.ParentSessionID != nil && *s.ParentSessionID == s.ID {
		s.ParentSessionID = nil
		if s.ParserParentSessionID != nil {
			restored := *s.ParserParentSessionID
			s.ParentSessionID = &restored
		}
	}

	return stats
}

// sanitizeStringField sanitizes a free-text string in place and counts
// a control-char strip when the value changed. SanitizeUTF8 also
// removes NUL bytes and fixes invalid UTF-8; any of those changing the
// string counts under the same category since they share the seam.
// sanitizeIDField also drops a value that is too long to be an ID.
func sanitizeIDField(p *string, stats *ValidationStats) {
	sanitizeStringField(p, stats)
	if len(*p) > maxIDLen {
		*p = ""
	}
}

func sanitizeStringField(p *string, stats *ValidationStats) {
	clean := SanitizeUTF8(*p)
	if clean != *p {
		stats.ControlCharsStripped++
		*p = clean
	}
}

// sanitizeStringPtrField sanitizes the target of a *string in place
// when non-nil. The pointer itself is left as-is (nil stays nil, a
// pointer to "" stays a pointer to "") so pointer presence semantics
// downstream are unchanged.
func sanitizeStringPtrField(p *string, stats *ValidationStats) {
	if p == nil {
		return
	}
	sanitizeStringField(p, stats)
}

func sanitizeLengthTrackedString(
	p *string, length *int, stats *ValidationStats,
) {
	origLen := len(*p)
	sanitizeStringField(p, stats)
	if removed := origLen - len(*p); removed > 0 {
		subtractRemovedBytes(length, removed)
	}
}

func subtractRemovedBytes(length *int, removed int) {
	*length -= removed
	if *length < 0 {
		*length = 0
	}
}

// ClampModel truncates an over-long model id in place and reports
// whether it changed. Truncation respects UTF-8 boundaries so the
// result stays valid (and a later SanitizeUTF8 stays a no-op).
func ClampModel(p *string) bool {
	if len(*p) <= MaxModelLen {
		return false
	}
	*p = textcut.PrefixBytes(*p, MaxModelLen)
	return true
}

// ClampParsedTokens bounds a token count to [0, maxPlausibleTokens] and
// returns the result. Negative counts (which a corrupt parse could
// produce) are floored at 0. It is the pure form shared by clampTokens
// (in-place message/event sanitization) and the message-derived session
// aggregate accumulation, so both apply the identical per-message bound.
func ClampParsedTokens(v int) int {
	switch {
	case v < 0:
		return 0
	case v > maxPlausibleTokens:
		return maxPlausibleTokens
	default:
		return v
	}
}

// clampTokens bounds a token count in place and reports whether it
// changed.
func clampTokens(p *int) bool {
	c := ClampParsedTokens(*p)
	if c != *p {
		*p = c
		return true
	}
	return false
}

// BlankImplausibleTimestamp blanks a stored timestamp string in place
// when it parses to a time outside the plausibility window, returning
// whether it changed. An empty string is left empty (no change), and an
// unparseable-but-nonempty value is left as-is: downstream LocalTime
// already treats both as invalid, so blanking only the parseable-yet-
// absurd case avoids reformatting otherwise-untouched values.
func BlankImplausibleTimestamp(p *string) bool {
	if *p == "" {
		return false
	}
	t, ok := ParseStoredTimestamp(*p)
	if !ok {
		return false
	}
	if isPlausibleTime(t) {
		return false
	}
	*p = ""
	return true
}

// BlankImplausibleTimestampPtr reports whether the timestamp p points to is
// implausible and, if so, returns nil so the column is stored NULL (matching
// how toDBSession leaves a zero time as nil); otherwise it returns p unchanged.
func BlankImplausibleTimestampPtr(p *string) (*string, bool) {
	if p == nil {
		return nil, false
	}
	v := *p
	if BlankImplausibleTimestamp(&v) {
		return nil, true
	}
	return p, false
}

// ParseStoredTimestamp parses a timestamp stored in the same formats
// the read path (db.LocalTime) accepts.
func ParseStoredTimestamp(s string) (time.Time, bool) {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, true
	}
	if t, err := time.Parse("2006-01-02T15:04:05Z", s); err == nil {
		return t, true
	}
	return time.Time{}, false
}

// isPlausibleTime reports whether t falls within the accepted year
// window.
func isPlausibleTime(t time.Time) bool {
	y := t.UTC().Year()
	return y >= minPlausibleYear && y <= maxPlausibleYear
}
