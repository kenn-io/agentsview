package db

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/parser"
)

const (
	RepositoryTouchKeyPrefix     = "touch:"
	UsageTurnIdentityPrefix      = "usage-turn:"
	UsageRebuildReadOnlyCategory = "read_only_rebuild_touch"
)

// PrepareUsageRepositoryTouchKey replaces the source call ID with an opaque,
// archive-scoped key before the usage-only storage projection.
func PrepareUsageRepositoryTouchKey(call *ToolCall, sessionID, salt string) {
	if call.usageTouchCandidate || UsageOnlySubagentCallRequired(*call) {
		return
	}
	call.ToolUseID = UsageRepositoryTouchKey(call.ToolUseID, sessionID, salt)
	call.usageTouchCandidate = true
}

// KeepUsageRebuildTouch keeps an opaque call until rebuild evidence is copied.
func KeepUsageRebuildTouch(call *ToolCall) {
	call.usageRebuildTouch = true
}

// MarkUsageRepositoryTouchReadOnly preserves read-only classification across
// usage-only projection so carried touches keep the flag even when a checkout
// no longer exists on disk.
func MarkUsageRepositoryTouchReadOnly(call *ToolCall) {
	call.usageTouchReadOnly = true
}

func UsageRepositoryTouchKey(id, sessionID, salt string) string {
	if id == "" {
		return ""
	}
	hash := hmac.New(sha256.New, []byte(salt))
	hash.Write([]byte("repository-touch\x00" + sessionID + "\x00" + id))
	return fmt.Sprintf("%s%x", RepositoryTouchKeyPrefix, hash.Sum(nil))
}

// IsUsageTurnIdentity reports whether uuid is an archive-scoped synthetic turn
// identity minted for an undated, UUID-less usage-only message.
func IsUsageTurnIdentity(uuid string) bool {
	return strings.HasPrefix(uuid, UsageTurnIdentityPrefix)
}

// OrdinaryPrefixHasher computes fixed-size SHA-256 digests of the ordinary
// user/assistant transcript prefix preceding each message in O(N) total time.
type OrdinaryPrefixHasher struct {
	h     hash.Hash
	count int
}

func NewOrdinaryPrefixHasher() OrdinaryPrefixHasher {
	return OrdinaryPrefixHasher{h: sha256.New()}
}

func (p *OrdinaryPrefixHasher) Reset() {
	p.h.Reset()
	p.count = 0
}

func (p *OrdinaryPrefixHasher) Digest() [sha256.Size]byte {
	var sum [sha256.Size]byte
	p.h.Sum(sum[:0])
	return sum
}

func (p *OrdinaryPrefixHasher) DigestHex() string {
	if p.count == 0 {
		return ""
	}
	sum := p.Digest()
	return hex.EncodeToString(sum[:])
}

func (p *OrdinaryPrefixHasher) Append(role, content string) {
	if p.count > 0 {
		_, _ = p.h.Write([]byte{'\x1e'})
	}
	_, _ = p.h.Write([]byte(role))
	_, _ = p.h.Write([]byte{':'})
	var lenBuf [20]byte
	_, _ = p.h.Write(strconv.AppendInt(lenBuf[:0], int64(len(content)), 10))
	_, _ = p.h.Write([]byte{':'})
	_, _ = p.h.Write([]byte(content))
	p.count++
}

// UsageTurnIdentityKeyFromPrefix derives an opaque, archive-scoped HMAC key
// from a running prefix digest and the current undated, UUID-less turn so
// usage-only archives can preserve pins across unchanged rebuilds and appended
// turns in linear time without storing text or migrating pins onto replaced turns.
func UsageTurnIdentityKeyFromPrefix(sessionID string, prefixDigest [sha256.Size]byte, role, content, salt string) string {
	if salt == "" || content == "" {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(salt))
	mac.Write([]byte("usage-turn-v2\x00"))
	mac.Write([]byte(sessionID))
	mac.Write([]byte{0})
	mac.Write(prefixDigest[:])
	mac.Write([]byte{0})
	mac.Write([]byte(role))
	mac.Write([]byte{0})
	mac.Write([]byte(content))
	return fmt.Sprintf("%s%x", UsageTurnIdentityPrefix, mac.Sum(nil))
}

func normalizedUsageTurnToolID(callID, sessionID, salt string) string {
	if callID == "" || strings.HasPrefix(callID, RepositoryTouchKeyPrefix) {
		return callID
	}
	return UsageRepositoryTouchKey(callID, sessionID, salt)
}

// UsageTurnIdentityKeyForMessage derives an opaque, archive-scoped HMAC key
// for a UUID-less ordinary assistant turn. Undated turns use the v2 prefix+
// content key; dated Forge turns also bind their canonical UTC timestamp and
// normalized tool-call IDs so regenerated replies with identical text at a
// different time or tool call never inherit an earlier turn's identity.
func UsageTurnIdentityKeyForMessage(sessionID string, prefixDigest [sha256.Size]byte, m Message, salt string) string {
	if salt == "" || m.Content == "" {
		return ""
	}
	if m.Timestamp == "" {
		return UsageTurnIdentityKeyFromPrefix(sessionID, prefixDigest, m.Role, m.Content, salt)
	}
	mac := hmac.New(sha256.New, []byte(salt))
	mac.Write([]byte("usage-turn-dated-v1\x00"))
	mac.Write([]byte(sessionID))
	mac.Write([]byte{0})
	mac.Write(prefixDigest[:])
	mac.Write([]byte{0})
	mac.Write([]byte(m.Role))
	mac.Write([]byte{0})
	mac.Write([]byte(canonicalTimestampKey(m.Timestamp)))
	mac.Write([]byte{0})
	mac.Write([]byte(m.Content))
	for _, call := range m.ToolCalls {
		mac.Write([]byte{0})
		mac.Write([]byte(normalizedUsageTurnToolID(call.ToolUseID, sessionID, salt)))
	}
	return fmt.Sprintf("%s%x", UsageTurnIdentityPrefix, mac.Sum(nil))
}

func needsUsageTurnIdentity(sid string, m Message) bool {
	if m.Role != "assistant" || m.SourceUUID != "" || m.Content == "" {
		return false
	}
	return m.Timestamp == "" || strings.HasPrefix(sid, "forge:")
}

func precedingUserPrompts(messages []Message, idx int) []string {
	var rev []string
	for i := idx - 1; i >= 0; i-- {
		m := messages[i]
		if m.IsCompactBoundary || m.Role == "assistant" {
			break
		}
		ordinary := !m.IsSystem || m.SourceSubtype == parser.SourceSubtypeWithdrawn
		if !ordinary || m.Role != "user" {
			continue
		}
		rev = append(rev, strings.TrimSpace(SanitizeUTF8(m.Content)))
	}
	slices.Reverse(rev)
	return rev
}

// UsageTurnContentDigestAt returns a keyed HMAC-SHA256 digest of a message's
// preceding user prompts, non-thinking text, and tool-call IDs so usage-only
// compaction verifies whether a post-compaction reply belongs to the same turn
// as an archived reply without storing message text.
func UsageTurnContentDigestAt(sessionID string, messages []Message, idx int, salt string) string {
	if salt == "" || idx < 0 || idx >= len(messages) {
		return ""
	}
	m := messages[idx]
	text := SanitizeUTF8(m.Content)
	if m.HasThinking {
		text = strings.TrimPrefix(text, "[Thinking]\n"+SanitizeUTF8(m.ThinkingText)+"\n[/Thinking]")
	}
	text = strings.TrimSpace(text)
	if text == "" && len(m.ToolCalls) == 0 {
		return ""
	}
	prompts := precedingUserPrompts(messages, idx)
	mac := hmac.New(sha256.New, []byte(salt))
	mac.Write([]byte("usage-turn-content-v2\x00"))
	mac.Write([]byte(sessionID))
	mac.Write([]byte{0})
	mac.Write([]byte(m.Role))
	for _, p := range prompts {
		mac.Write([]byte("\x00u:"))
		mac.Write([]byte(p))
	}
	mac.Write([]byte("\x00r:"))
	mac.Write([]byte(text))
	for _, call := range m.ToolCalls {
		mac.Write([]byte{0})
		mac.Write([]byte(normalizedUsageTurnToolID(call.ToolUseID, sessionID, salt)))
	}
	return hex.EncodeToString(mac.Sum(nil)[:16])
}

// UsageTurnContentDigest returns a keyed HMAC-SHA256 digest of a single
// message's non-thinking text and tool-call IDs.
func UsageTurnContentDigest(sessionID string, m Message, salt string) string {
	return UsageTurnContentDigestAt(sessionID, []Message{m}, 0, salt)
}

// CollectUsageTurnDigests computes usage-turn content digests for assistant
// messages that carry a derived usage-turn identity and non-empty content.
func CollectUsageTurnDigests(messages []Message, sessionID, salt string) map[string]string {
	if salt == "" || len(messages) == 0 {
		return nil
	}
	var digests map[string]string
	for i, m := range messages {
		if !IsUsageTurnIdentity(m.SourceUUID) || m.Role != "assistant" {
			continue
		}
		d := UsageTurnContentDigestAt(cmp.Or(sessionID, m.SessionID), messages, i, salt)
		if d == "" {
			continue
		}
		if digests == nil {
			digests = make(map[string]string)
		}
		digests[m.SourceUUID] = d
	}
	return digests
}

// PrepareUsageTurnIdentities returns messages with opaque archive-scoped turn
// identities assigned to UUID-less ordinary assistant messages (undated for all
// agents, and dated for Forge where compaction can repeat timestamps) before
// usage-only projection clears text.
func PrepareUsageTurnIdentities(messages []Message, sessionID, salt string) []Message {
	if salt == "" || len(messages) == 0 {
		return messages
	}
	needsAny := false
	for _, m := range messages {
		ordinary := !m.IsSystem || m.SourceSubtype == parser.SourceSubtypeWithdrawn
		if ordinary && needsUsageTurnIdentity(cmp.Or(sessionID, m.SessionID), m) {
			needsAny = true
			break
		}
	}
	if !needsAny {
		return messages
	}
	out := slices.Clone(messages)
	prefix := NewOrdinaryPrefixHasher()
	for i := range out {
		m := &out[i]
		if m.IsCompactBoundary {
			// A compaction checkpoint starts a fresh prefix anchored on the
			// summary itself so post-compaction replies derive identical turn
			// identities in full archives (which retain pre-compaction history)
			// and usage-only archives (which parse only the compacted file).
			prefix.Reset()
			prefix.Append("compact", m.Content)
			continue
		}
		ordinary := !m.IsSystem || m.SourceSubtype == parser.SourceSubtypeWithdrawn
		if !ordinary || (m.Role != "user" && m.Role != "assistant") {
			continue
		}
		sid := cmp.Or(sessionID, m.SessionID)
		if needsUsageTurnIdentity(sid, *m) {
			m.SourceUUID = UsageTurnIdentityKeyForMessage(sid, prefix.Digest(), *m, salt)
		}
		prefix.Append(m.Role, m.Content)
	}
	return out
}

// archiveContentRanks orders policies from least to most restrictive. The
// atomic on DB stores an index into this slice.
var archiveContentRanks = []config.ArchiveContent{
	config.ArchiveContentFull,
	config.ArchiveContentTranscripts,
	config.ArchiveContentUsage,
}

func archiveContentRank(policy config.ArchiveContent) int32 {
	index := slices.Index(archiveContentRanks, policy)
	if index < 0 {
		return 0
	}
	return int32(index)
}

// SetArchiveContent tightens this handle's storage boundary. The switch is
// monotonic for the lifetime of a DB handle: once a process promises not to
// persist some content, a later caller cannot silently weaken that promise.
func (db *DB) SetArchiveContent(policy config.ArchiveContent) {
	if db == nil {
		return
	}
	rank := archiveContentRank(policy)
	for {
		current := db.archiveContent.Load()
		if current >= rank || db.archiveContent.CompareAndSwap(current, rank) {
			return
		}
	}
}

// ArchiveContent reports the storage boundary this DB handle enforces.
func (db *DB) ArchiveContent() config.ArchiveContent {
	if db == nil {
		return config.ArchiveContentFull
	}
	return archiveContentRanks[db.archiveContent.Load()]
}

func (db *DB) UsageOnlyStorage() bool {
	return db.ArchiveContent().UsageOnly()
}

// ErrArchiveContentExcluded reports data that the archive's content policy
// does not permit storing or exporting. Callers can match it with errors.Is.
var ErrArchiveContentExcluded = errors.New(
	"archive content policy excludes this data",
)

// RequireDerivedTextStorage rejects insights and recall entries on a usage
// archive. Both hold transcript-derived text, a rebuild under that policy
// leaves them behind, and accepting them only to lose them later would be
// worse than refusing up front.
func (db *DB) RequireDerivedTextStorage(kind string) error {
	if !db.UsageOnlyStorage() {
		return nil
	}
	return fmt.Errorf(
		"%w: %s are not stored under archive_content = %q",
		ErrArchiveContentExcluded, kind, config.ArchiveContentUsage,
	)
}

func (db *DB) SessionForStorage(session Session) Session {
	return sessionForStoragePolicy(session, db.ArchiveContent())
}

func (db *DB) sessionAndMessagesForStorage(
	session Session, messages []Message, cutoff time.Time,
) (Session, []Message) {
	sess, msgs, _ := db.sessionMessagesAndDigestsForStorage(session, messages, cutoff)
	return sess, msgs
}

func (db *DB) sessionMessagesAndDigestsForStorage(
	session Session, messages []Message, cutoff time.Time,
) (Session, []Message, map[string]string) {
	projected := db.ProjectToolPayloads(messages, cutoff)
	var digests map[string]string
	if db.UsageOnlyStorage() {
		salt := db.CachedArchiveSalt()
		if salt == "" {
			if loaded, err := db.GetArchiveSalt(context.Background()); err == nil {
				salt = loaded
			}
		}
		if salt != "" {
			projected = PrepareUsageTurnIdentities(projected, session.ID, salt)
			if session.Agent == string(parser.AgentForge) {
				digests = CollectUsageTurnDigests(projected, session.ID, salt)
			}
		}
	}
	sess, msgs := ProjectSessionForStoragePolicy(
		session, projected, db.ArchiveContent(),
	)
	return sess, msgs, digests
}

// ToolPayloadStripped distinguishes discarded payloads from edits during later syncs.
func (m Message) ToolPayloadStripped() bool {
	return (m.Content == "" && isToolOutputRow(m)) || slices.ContainsFunc(m.ToolCalls, func(call ToolCall) bool {
		return call.payloadStripped
	})
}

// ProjectSessionForStoragePolicy applies an explicit storage policy without a
// database handle. Hosted and local ingestion use this same projection.
func ProjectSessionForStoragePolicy(
	session Session, messages []Message, policy config.ArchiveContent,
) (Session, []Message) {
	if IsAcceptedPlanSession(messages) {
		session.SetAcceptedPlanPrompt(true)
	}
	switch policy {
	case config.ArchiveContentUsage:
		// Some importers do not precompute IsAutomated. Classify from the raw
		// messages before the storage projection drops user text.
		session.IsAutomated = sessionIsAutomated(session) ||
			IsAutomatedTranscript(
				session.UserMessageCount, messages, session.FirstMessage,
			)
		return sessionForStoragePolicy(session, policy), UsageOnlyMessages(messages, session.Agent, false)
	case config.ArchiveContentTranscripts:
		return session, transcriptMessages(messages)
	default:
		return session, messages
	}
}

func sessionForStoragePolicy(
	session Session, policy config.ArchiveContent,
) Session {
	if !policy.UsageOnly() {
		return session
	}
	// Derive automation while the parser/importer preview is still present.
	// The retained session row is authoritative after transcript text is gone.
	session.IsAutomated = sessionIsAutomated(session)
	if !session.UsageAutomationProjected {
		session.PreserveStoredAutomation = session.FirstMessage == nil &&
			session.UserMessageCount <= 1
		session.UsageAutomationProjected = true
	}
	session.FirstMessage = nil
	session.DisplayName = nil
	session.SessionName = nil
	session.PreserveSessionName = false
	session.SecretLeakCount = 0
	session.SecretsRulesVersion = ""
	return session
}

// ProjectSessionForStorage applies this database handle's storage policy to a
// prepared session without writing it. Report-only callers use the same
// projection as the write boundary before comparing prepared and stored rows.
func (db *DB) ProjectSessionForStorage(
	session Session, messages []Message,
) (Session, []Message) {
	return db.sessionAndMessagesForStorage(session, messages, db.ToolPayloadCutoff(time.Now()))
}

func (db *DB) messagesForStorage(ctx context.Context, messages []Message) []Message {
	switch db.ArchiveContent() {
	case config.ArchiveContentUsage:
		return db.usageMessagesForStorage(ctx, messages)
	case config.ArchiveContentTranscripts:
		return transcriptMessages(messages)
	default:
		return db.ProjectToolPayloads(messages, db.ToolPayloadWriteCutoff(ctx))
	}
}

func repositoryTouchAgent(agent string) bool {
	return IsRepositoryTouchAgent(agent)
}

func codexUsageAgent(agent string) bool {
	return parser.IsCodexFormatAgent(parser.AgentType(agent))
}

func usageBoundaryAgent(agent string) bool {
	return repositoryTouchAgent(agent) || codexUsageAgent(agent)
}

func (db *DB) usageMessagesForStorage(ctx context.Context, messages []Message) []Message {
	if len(messages) == 0 {
		return messages
	}
	var agent string
	err := db.Reader().QueryRowContext(ctx, `SELECT agent FROM sessions WHERE id=?`, messages[0].SessionID).Scan(&agent)
	if salt := db.CachedArchiveSalt(); salt != "" {
		messages = PrepareUsageTurnIdentities(messages, messages[0].SessionID, salt)
	} else if salt, saltErr := db.GetArchiveSalt(ctx); saltErr == nil && salt != "" {
		messages = PrepareUsageTurnIdentities(messages, messages[0].SessionID, salt)
	}
	// Preserve attribution if the session cannot yet be read; the write still
	// validates its context and session in its own transaction.
	return UsageOnlyMessages(messages, agent, err != nil)
}

func (db *DB) subagentLinksForStorage(
	links []ToolCallSubagentLink,
) []ToolCallSubagentLink {
	switch db.ArchiveContent() {
	case config.ArchiveContentUsage:
		return usageOnlySubagentLinks(links)
	case config.ArchiveContentTranscripts:
		return transcriptSubagentLinks(links)
	default:
		return links
	}
}

// ToolPayloadCutoff returns zero when automatic expiry is disabled.
func (db *DB) ToolPayloadCutoff(now time.Time) time.Time {
	if db.ToolPayloadRetentionDays <= 0 {
		return time.Time{}
	}
	return now.Add(-time.Duration(db.ToolPayloadRetentionDays) * 24 * time.Hour)
}

type toolPayloadCutoffKey struct{}

// WithToolPayloadCutoff fixes the write's age boundary before deriving
// findings and usage. Nested publication paths share that boundary.
func (db *DB) WithToolPayloadCutoff(ctx context.Context, now time.Time) context.Context {
	if db.ToolPayloadRetentionDays <= 0 || ctx.Value(toolPayloadCutoffKey{}) != nil {
		return ctx
	}
	return context.WithValue(ctx, toolPayloadCutoffKey{}, db.ToolPayloadCutoff(now))
}

// ToolPayloadWriteCutoff uses the current time for standalone database writes.
func (db *DB) ToolPayloadWriteCutoff(ctx context.Context) time.Time {
	if cutoff, ok := ctx.Value(toolPayloadCutoffKey{}).(time.Time); ok {
		return cutoff
	}
	return db.ToolPayloadCutoff(time.Now())
}

// ToolPayloadExpired uses the owning message, even for results arriving later.
// A missing or invalid timestamp is insufficient evidence to discard content.
func ToolPayloadExpired(timestamp string, cutoff time.Time) bool {
	if cutoff.IsZero() {
		return false
	}
	t, ok := ParseStoredTimestamp(timestamp)
	return ok && isPlausibleTime(t) && t.Before(cutoff)
}

// ProjectToolPayloads clears structured inputs and results without rewriting conversation text.
func (db *DB) ProjectToolPayloads(messages []Message, cutoff time.Time) []Message {
	if cutoff.IsZero() || db.ArchiveContent().OmitsToolContent() {
		return messages
	}
	var stored []Message
	for i, m := range messages {
		output := m.Role == "tool" || m.SourceSubtype == parser.SourceSubtypeToolResult
		if !output && len(m.ToolCalls) == 0 && len(m.ToolResults) == 0 {
			continue
		}
		if !ToolPayloadExpired(m.Timestamp, cutoff) {
			continue
		}
		if stored == nil {
			stored = slices.Clone(messages)
		}
		if output {
			stored[i].Content = ""
			stored[i].DialogueText = nil
			stored[i].ContentLength = 0
		}
		stored[i].ToolResults = nil
		stored[i].ToolCalls = strippedToolCalls(m.ToolCalls)
	}
	if stored == nil {
		return messages
	}
	return stored
}

// transcriptMessages keeps every message row and tool call while dropping
// the payloads that carry file contents and command output. Tool names,
// categories, skill names, the target file path, result lengths, statuses,
// and delegation links are retained metadata: tool analytics and the session
// tree depend on them, and the configuration docs list them as kept.
// Providers such as Devin and Omnigent emit tool output as standalone
// tool-role messages, so those rows lose their text as well.
func transcriptMessages(messages []Message) []Message {
	if messages == nil {
		return nil
	}
	stored := slices.Clone(messages)
	for i := range stored {
		if isToolOutputRow(stored[i]) {
			stored[i].Content = ""
			stored[i].DialogueText = nil
			stored[i].ContentLength = 0
		}
		stored[i].ToolResults = nil
		if len(stored[i].ToolCalls) == 0 {
			continue
		}
		if redacted, changed := redactToolUseRenderings(
			stored[i].Content, stored[i].ToolCalls,
		); changed {
			stored[i].Content = redacted
			stored[i].ContentLength = len(redacted)
		}
		if stored[i].DialogueText != nil {
			if redacted, changed := redactToolUseRenderings(
				*stored[i].DialogueText, stored[i].ToolCalls,
			); changed {
				stored[i].DialogueText = &redacted
			}
		}
		stored[i].ToolCalls = strippedToolCalls(stored[i].ToolCalls)
	}
	return stored
}

func strippedToolCalls(calls []ToolCall) []ToolCall {
	calls = slices.Clone(calls)
	for i := range calls {
		call := &calls[i]
		call.ResultContentLength = ResolveResultContentLength(call.ResultContent, call.ResultContentLength)
		call.InputJSON, call.ResultContent, call.Rendering = "", "", ""
		call.payloadStripped = true
		call.ResultEvents = slices.Clone(call.ResultEvents)
		for j := range call.ResultEvents {
			event := &call.ResultEvents[j]
			event.ContentLength = ResolveResultContentLength(event.Content, event.ContentLength)
			event.Content = ""
		}
	}
	return calls
}

// redactToolUseRenderings rewrites the tool call summaries that parsers
// inline into assistant text so they keep the tool label and target path but
// lose every other argument. Only exact renderings are replaced; the rest of
// the message stays as written.
func redactToolUseRenderings(content string, calls []ToolCall) (string, bool) {
	var pairs []parser.ToolUseRenderingPair
	for _, call := range calls {
		full, redacted := ToolUseRenderingToReplace(content, call)
		if full == "" || full == redacted {
			continue
		}
		pairs = append(pairs, parser.ToolUseRenderingPair{Full: full, Redacted: redacted})
	}
	if len(pairs) == 0 {
		return content, false
	}
	// Resolve every call against the original content, then give longer
	// renderings priority at the same position. A shorter rendering must
	// not consume a longer one's prefix and leave its arguments behind.
	slices.SortStableFunc(pairs, func(a, b parser.ToolUseRenderingPair) int {
		return cmp.Compare(len(b.Full), len(a.Full))
	})
	replacements := make([]string, 0, 2*len(pairs))
	for _, pair := range pairs {
		replacements = append(replacements, pair.Full, pair.Redacted)
	}
	// Replacer scans once without reprocessing its output. Repeated or
	// quoted renderings are still replaced at every occurrence.
	redacted := strings.NewReplacer(replacements...).Replace(content)
	return redacted, redacted != content
}

// ToolUseRenderingToReplace finds the text a parser inlined for call inside
// content. A freshly parsed call carries the exact text; a copied row only
// has the call's name and input, so every renderer's output is tried.
func ToolUseRenderingToReplace(content string, call ToolCall) (string, string) {
	if call.Rendering != "" && strings.Contains(content, call.Rendering) {
		return call.Rendering, parser.RedactToolUseRendering(
			call.Rendering, call.Category, call.ToolName, call.InputJSON,
		)
	}
	// A recorded rendering that no longer appears verbatim (the content was
	// rewritten after parsing) falls back to regenerating it from the
	// stored input, the same way copied rows are handled.
	if call.InputJSON == "" {
		return "", ""
	}
	// Renderers share prefixes (a bare "[Bash]" header opens several of
	// them), so the longest candidate present in the content is the one
	// that was inlined; a shorter match would leave the body behind.
	var full, redacted string
	for _, pair := range parser.ToolUseRenderingCandidates(
		"", call.Category, call.ToolName, call.InputJSON,
	) {
		if len(pair.Full) > len(full) && strings.Contains(content, pair.Full) {
			full, redacted = pair.Full, pair.Redacted
		}
	}
	return full, redacted
}

// isToolOutputRow reports whether a message row's text is tool output: a
// standalone tool-role record, a user/system fallback row a provider marked
// because it has no separate tool role, or a row whose text is byte-identical
// to one of the tool results it carries. The last check is a write-time
// safety net for providers that were never marked; copied rows no longer
// carry ToolResults, so the resync SQL relies on the role and the marker.
func isToolOutputRow(message Message) bool {
	if message.Role == "tool" ||
		message.SourceSubtype == parser.SourceSubtypeToolResult {
		return true
	}
	if message.Role == "assistant" || message.Content == "" {
		return false
	}
	return slices.ContainsFunc(message.ToolResults, func(r ToolResult) bool {
		return r.ContentRaw == message.Content ||
			r.DecodedContent() == message.Content
	})
}

func transcriptSubagentLinks(
	links []ToolCallSubagentLink,
) []ToolCallSubagentLink {
	if links == nil {
		return nil
	}
	stored := slices.Clone(links)
	for i := range stored {
		stored[i].ResultContent = ""
		stored[i].ResultEvents = slices.Clone(stored[i].ResultEvents)
		for j := range stored[i].ResultEvents {
			PrepareToolResultEvent(&stored[i].ResultEvents[j])
			stored[i].ResultEvents[j].Content = ""
		}
	}
	return stored
}

func UsageOnlyMessages(messages []Message, agent string, unknownAgent bool) []Message {
	if messages == nil {
		return nil
	}
	keepBoundaries := unknownAgent || usageBoundaryAgent(agent)
	keepCodexType := codexUsageAgent(agent)
	stored := make([]Message, 0, len(messages))
	for _, message := range messages {
		// Grok's content-addressed prompt IDs distinguish replayed prompts
		// from new turns after compaction. Legacy Grok has no blob IDs, and
		// synthetic usage-turn identities are not Grok blob IDs.
		grokBlob := agent == string(parser.AgentGrok) && message.SourceUUID != "" && !IsUsageTurnIdentity(message.SourceUUID)
		forgeBoundary := agent == string(parser.AgentForge) && message.IsCompactBoundary
		if projected, ok := usageOnlyMessage(message, keepBoundaries, keepCodexType, grokBlob, forgeBoundary); ok {
			stored = append(stored, projected)
		}
	}
	return stored
}

const UsageReplyBoundarySource = "usage_reply_boundary"

// usageOnlyMessage retains only content-free reply boundaries and usage facts.
func usageOnlyMessage(message Message, keepBoundaries, keepCodexType, grokBlob, forgeBoundary bool) (Message, bool) {
	if message.SourceType == parser.SourceTypeInherited {
		return Message{}, false
	}
	if (keepBoundaries || grokBlob) && message.Role == "user" && !message.IsSystem && message.SourceSubtype != "tool_result" {
		boundary := Message{SessionID: message.SessionID, Ordinal: message.Ordinal, Role: "user", Timestamp: message.Timestamp, SourceType: UsageReplyBoundarySource}
		if grokBlob {
			boundary.SourceUUID = message.SourceUUID
		}
		// Activity must keep telling harness deliveries from typed prompts.
		if message.SourceSubtype == parser.SourceSubtypeHarnessMessage {
			boundary.SourceSubtype = parser.SourceSubtypeHarnessMessage
		}
		return boundary, true
	}
	if !forgeBoundary && !usageOnlyMessageRequired(message) {
		return Message{}, false
	}
	message.Content = ""
	message.ThinkingText = ""
	message.DialogueText = nil
	message.ToolCalls = usageOnlyToolCalls(message.ToolCalls)
	message.ToolResults = nil
	if !keepCodexType {
		message.HasThinking = false
		message.HasToolUse = len(message.ToolCalls) > 0
		message.IsSystem = (message.Role == "assistant" && message.IsSystem) || (message.Role != "assistant" && (grokBlob || forgeBoundary) && message.IsCompactBoundary)
	}
	message.ContentLength = 0
	message.SourceType = ""
	if !keepCodexType || message.SourceSubtype != parser.SourceSubtypeCodexPatchEvent {
		message.SourceSubtype = ""
	}
	message.PromptSource = ""
	message.DirectSkills = nil
	message.SourceParentUUID = ""
	message.IsSidechain = false
	message.IsCompactBoundary = (grokBlob || forgeBoundary) && message.IsCompactBoundary
	return message, true
}

func IsUsageReplyBoundary(message Message) bool {
	return message.Role == "user" && message.Content == "" && message.Model == "" && (message.SourceType == UsageReplyBoundarySource || (message.SourceUUID == "" && message.Timestamp == ""))
}

func usageOnlyMessageRequired(message Message) bool {
	tokenEligible := len(message.TokenUsage) > 0 && message.Model != "" &&
		message.Model != "<synthetic>"
	activityEligible := message.Role == "assistant" &&
		message.Model != "<synthetic>"
	return tokenEligible || activityEligible ||
		usageOnlyMessageHasSubagentCall(message) || slices.ContainsFunc(message.ToolCalls, func(call ToolCall) bool { return len(call.RepositoryTouches) > 0 || call.usageTouchCandidate })
}

func usageOnlyMessageHasSubagentCall(message Message) bool {
	return slices.ContainsFunc(
		message.ToolCalls, UsageOnlySubagentCallRequired,
	)
}

func UsageOnlySubagentCallRequired(call ToolCall) bool {
	return call.SubagentSessionID != "" || call.Category == "Task" ||
		strings.Contains(call.ToolName, "subagent")
}

// usageOnlyToolCalls retains the opaque identifiers needed to reconstruct
// delegated-session relationships. Everything that can carry transcript or
// tool-result content is replaced or discarded at the storage boundary.
func usageOnlyToolCalls(calls []ToolCall) []ToolCall {
	var stored []ToolCall
	for _, call := range calls {
		if item, ok := usageOnlyToolCall(call); ok {
			stored = append(stored, item)
		}
	}
	return stored
}

func usageOnlyToolCall(call ToolCall) (ToolCall, bool) {
	subagent := UsageOnlySubagentCallRequired(call)
	opaque := call.usageTouchCandidate
	if !subagent && len(call.RepositoryTouches) == 0 && !opaque {
		return ToolCall{}, false
	}
	readOnly := call.usageTouchReadOnly || IsReadOnlyRepositoryTouchCall(call.Category, call.ToolName)
	touches := call.RepositoryTouches
	if len(touches) > 0 && readOnly {
		touches = MarkRepositoryTouchesReadOnly(touches)
	}
	item := ToolCall{CallIndex: call.CallIndex, RepositoryTouches: touches, usageTouchCandidate: opaque, usageRebuildTouch: call.usageRebuildTouch, usageTouchReadOnly: readOnly}
	if opaque || subagent {
		item.ToolUseID = call.ToolUseID
	}
	if subagent {
		item.ToolName, item.Category, item.SubagentSessionID = "subagent", "Task", call.SubagentSessionID
	} else if call.usageRebuildTouch && readOnly {
		item.Category = UsageRebuildReadOnlyCategory
	}
	return item, true
}

func usageOnlySubagentLinks(
	links []ToolCallSubagentLink,
) []ToolCallSubagentLink {
	var stored []ToolCallSubagentLink
	for _, link := range links {
		if link.ToolUseID == "" || link.SubagentSessionID == "" {
			continue
		}
		stored = append(stored, ToolCallSubagentLink{
			ToolUseID:         link.ToolUseID,
			SubagentSessionID: link.SubagentSessionID,
		})
	}
	return stored
}

// clearUsageOnlyTextTx removes the free text a usage archive never stores
// from rows the write path only updates in part: session titles the upsert
// leaves untouched and pin notes a message replacement carries across.
func clearUsageOnlyTextTx(
	tx transactionQueries,
	sessionID string,
) error {
	if _, err := tx.Exec(
		`UPDATE sessions
		    SET first_message = NULL, display_name = NULL, session_name = NULL
		  WHERE id = ? AND (first_message IS NOT NULL
		     OR display_name IS NOT NULL OR session_name IS NOT NULL)`,
		sessionID,
	); err != nil {
		return fmt.Errorf("clearing usage-only titles for %s: %w", sessionID, err)
	}
	if _, err := tx.Exec(`DELETE FROM branch_pushes WHERE session_id=?`, sessionID); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE sessions SET pr_links=structured_pr_links, local_modified_at=strftime('%Y-%m-%dT%H:%M:%fZ','now') WHERE id=? AND pr_links IS NOT structured_pr_links`, sessionID); err != nil {
		return err
	}
	if _, err := tx.Exec(
		`UPDATE pinned_messages SET note = NULL
		  WHERE session_id = ? AND note IS NOT NULL`,
		sessionID,
	); err != nil {
		return fmt.Errorf("clearing usage-only pin notes for %s: %w", sessionID, err)
	}
	// Continuation state can retain the last message or raw SHA input bytes.
	tables := []string{"session_signal_state", "session_frustration_markers"}
	var blobs ParserCheckpointBlobs
	err := tx.QueryRow(
		`SELECT cursor, hash_state FROM parser_checkpoint_blobs WHERE session_id = ?`,
		sessionID,
	).Scan(&blobs.Cursor, &blobs.HashState)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("reading usage-only checkpoint state for %s: %w", sessionID, err)
	}
	if err != nil || !blobs.keptUnder(config.ArchiveContentUsage) {
		tables = append(tables, "parser_checkpoints", "parser_checkpoint_blobs")
	}
	for _, table := range tables {
		if _, err := tx.Exec("DELETE FROM "+table+" WHERE session_id = ?", sessionID); err != nil {
			return fmt.Errorf("clearing usage-only continuation state for %s: %w", sessionID, err)
		}
	}

	return ClearUsageOnlyConversationTx(tx, sessionID)
}

// SettleUsageOnlySessionTx brings an existing session row that predates the
// usage policy in line with it: titles and pin notes go, and transcript-
// derived signals and secret findings are cleared and marked settled.
func SettleUsageOnlySessionTx(tx transactionQueries, sessionID string) error {
	if err := clearUsageOnlyTextTx(tx, sessionID); err != nil {
		return err
	}
	return SettleUsageOnlySignalsTx(tx, sessionID)
}

func updateUsageOnlyAutomationTx(
	tx transactionQueries, sessionID string, messages []Message,
) error {
	if err := clearUsageOnlyTextTx(tx, sessionID); err != nil {
		return err
	}
	var userMessageCount int
	var automated bool
	var sessionKind, entrypoint string
	err := tx.QueryRow(
		`SELECT user_message_count, is_automated, session_kind, entrypoint
		   FROM sessions WHERE id = ?`,
		sessionID,
	).Scan(&userMessageCount, &automated, &sessionKind, &entrypoint)
	if err != nil {
		return err
	}
	if IsAutomatedSessionMetadata(sessionKind, entrypoint) {
		if automated {
			return nil
		}
		return setSessionAutomationTx(tx, sessionID, true)
	}
	if userMessageCount > 1 {
		if !automated {
			return nil
		}
		return setSessionAutomationTx(tx, sessionID, false)
	}
	// An incremental tail may omit the first user message whose text was
	// discarded after the original classification. Preserve an existing
	// one-turn verdict; new raw text can still promote an unclassified row.
	if automated || !IsAutomatedTranscript(userMessageCount, messages, nil) {
		return nil
	}
	return setSessionAutomationTx(tx, sessionID, true)
}

func messagesForSession(messages []Message, sessionID string) []Message {
	selected := make([]Message, 0, len(messages))
	for _, message := range messages {
		if message.SessionID == sessionID {
			selected = append(selected, message)
		}
	}
	return selected
}

// ApplyArchiveContentToCopiedSessionsTx projects sessions copied verbatim
// from another archive onto this database's storage policy. Resync copies
// archived rows with ATTACH, so the write-time projection never sees them.
// The SQL mirrors UsageOnlyMessages and transcriptMessages column for column.
func ApplyArchiveContentToCopiedSessionsTx(
	ctx context.Context, tx *sql.Tx, tempIDsTable string,
	policy config.ArchiveContent, sourceVersion int,
) error {
	var err error
	if policy.UsageOnly() {
		owners, err := ResolveTrailerOwners(ctx, tx, "1=1")
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM commit_trailers WHERE session_id IN (
   SELECT key FROM json_each(?) WHERE value IN (SELECT id FROM `+tempIDsTable+`))`, owners); err != nil {
			return err
		}
	}
	switch policy {
	case config.ArchiveContentFull:
		// Skip unchanged projections only when the source already carries
		// visible metadata. Older indexes must derive it from copied dialogue.
		if sourceVersion >= SanitizedSourceDataVersion && OldDBHasColumn(ctx, tx, "conversation_messages", "visible_digest") {
			return nil
		}
	case config.ArchiveContentTranscripts:
		if _, err := tx.ExecContext(ctx, `DELETE FROM branch_pushes WHERE session_id IN (SELECT id FROM `+tempIDsTable+`)`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM commit_links WHERE session_id IN (SELECT id FROM `+tempIDsTable+`)`); err != nil {
			return err
		}
		err = dropCopiedToolContentTx(ctx, tx, tempIDsTable)
	case config.ArchiveContentUsage:
		if _, err := tx.ExecContext(ctx, `DELETE FROM branch_pushes WHERE session_id IN (SELECT id FROM `+tempIDsTable+`)`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM commit_links WHERE session_id IN (SELECT id FROM `+tempIDsTable+`)`); err != nil {
			return err
		}
		err = compactCopiedSessionsForUsageTx(ctx, tx, tempIDsTable)
	}
	if err != nil {
		return err
	}
	where := "session_id IN (SELECT id FROM " + tempIDsTable + ")"
	if err := refreshCodexForkDigestsTx(ctx, tx, where, policy == config.ArchiveContentUsage); err != nil {
		return err
	}
	if active, err := ConversationExportActiveTx(ContextTransaction{Ctx: ctx, Tx: tx}); err != nil || !active {
		return err
	}
	if err := RefreshConversationMessagesFromArchiveTx(ctx, tx, where); err != nil {
		return err
	}
	return ApplyConversationPolicyGapsTx(ctx, tx, where)
}

// ToolOutputMarkerDataVersion is the first data version whose parsers mark
// tool output stored as ordinary message text (see the data version notes
// in db.go). Sessions parsed earlier and never re-parsed, because their
// source files are gone, carry no marker.
const ToolOutputMarkerDataVersion = 105

func dropCopiedToolContentTx(
	ctx context.Context, tx *sql.Tx, tempIDsTable string,
) error {
	inCopied := ` IN (SELECT id FROM ` + tempIDsTable + `)`
	// Rows of sessions parsed before the marker existed cannot be told apart
	// by marker, so the copy fails closed per provider: every row shape the
	// old parser used for tool output loses its text, even where that shape
	// also carried a notice or a prompt. Only sessions whose source files
	// are gone reach this path; anything with a source is re-parsed instead.
	inUnmarked := func(agents string) string {
		return ` IN (SELECT s.id FROM sessions s
			WHERE s.id` + inCopied + `
			  AND s.data_version < ` +
			strconv.Itoa(ToolOutputMarkerDataVersion) + `
			  AND s.agent IN (` + agents + `))`
	}
	statements := []struct {
		label string
		sql   string
	}{
		{"tool payloads", `
			UPDATE tool_calls SET observed_outcome = NULL, observed_repeat = NULL, sequence_ending = NULL, payload_stripped = 1, input_json = NULL, result_content = NULL
			WHERE session_id` + inCopied},
		{"tool result coordinates", `DELETE FROM tool_call_occurrence_agent_state WHERE session_id` + inCopied},
		{"tool result events", `
			UPDATE tool_result_events SET content = ''
			WHERE session_id` + inCopied},
		{"tool-role message text", `
			UPDATE messages SET content = '', dialogue_text = NULL, dialogue_is_content = 0, content_length = 0
			WHERE (role = 'tool' OR source_subtype = '` +
			parser.SourceSubtypeToolResult + `')
			  AND session_id` + inCopied},
		// RooCode and Kilo Legacy stored unpaired tool output as system-flagged
		// user or system rows.
		{"unmarked RooCode and Kilo Legacy tool output", `
			UPDATE messages SET content = '', dialogue_text = NULL, dialogue_is_content = 0, content_length = 0
			WHERE is_system = 1 AND session_id` +
			inUnmarked(`'`+string(parser.AgentRooCode)+`', '`+
				string(parser.AgentKiloLegacy)+`'`)},
		// Zencoder stored system blocks embedded in tool results as
		// system-flagged user rows, just like ordinary system notices.
		{"unmarked Zencoder tool output", `
			UPDATE messages SET content = '', dialogue_text = NULL, dialogue_is_content = 0, content_length = 0
			WHERE is_system = 1 AND session_id` +
			inUnmarked(`'`+string(parser.AgentZencoder)+`'`)},
		// Codex, TraeX, and Augure Code stored unpaired agent notifications
		// as ordinary user rows, with no field that distinguishes them from
		// prompts.
		{"unmarked Codex, TraeX, and Augure Code tool output", `
			UPDATE messages SET content = '', dialogue_text = NULL, dialogue_is_content = 0, content_length = 0
			WHERE role = 'user' AND session_id` +
			inUnmarked(`'`+string(parser.AgentCodex)+`', '`+
				string(parser.AgentTraeX)+`', '`+
				string(parser.AgentAugureCode)+`'`)},
		// gptme stored tool output as assistant rows without a model, while
		// model replies carry the model name.
		{"unmarked gptme tool output", `
			UPDATE messages SET content = '', dialogue_text = NULL, dialogue_is_content = 0, content_length = 0
			WHERE role = 'assistant' AND model = '' AND session_id` +
			inUnmarked(`'`+string(parser.AgentGptme)+`'`)},
		// OpenHands stored unpaired observations as user rows that are
		// indistinguishable from prompts, so every user row loses its text.
		{"unmarked OpenHands tool output", `
			UPDATE messages SET content = '', dialogue_text = NULL, dialogue_is_content = 0, content_length = 0
			WHERE role = 'user' AND session_id` +
			inUnmarked(`'`+string(parser.AgentOpenHands)+`'`)},
		// Aider surfaced its tool channel as assistant rows that are
		// indistinguishable from replies, so every assistant row loses its
		// text.
		{"unmarked Aider tool output", `
			UPDATE messages SET content = '', dialogue_text = NULL, dialogue_is_content = 0, content_length = 0
			WHERE role = 'assistant' AND session_id` +
			inUnmarked(`'`+string(parser.AgentAider)+`'`)},
	}
	// Tool call summaries inside assistant text need the copied inputs to
	// regenerate, so they are rewritten before the inputs are dropped.
	if err := redactCopiedToolUseRenderingsTx(ctx, tx, tempIDsTable); err != nil {
		return err
	}
	for _, statement := range statements {
		if _, err := tx.ExecContext(ctx, statement.sql); err != nil {
			return fmt.Errorf("dropping copied %s: %w", statement.label, err)
		}
	}
	// The source archive computed signals, secret findings, and friction from
	// payloads this archive does not keep. Clearing the counters and version
	// markers hides stale values and lets startup backfill recompute all three
	// from the projected rows, matching freshly parsed sessions.
	rows, err := tx.QueryContext(ctx, "SELECT id FROM "+tempIDsTable)
	if err != nil {
		return fmt.Errorf("listing copied sessions: %w", err)
	}
	ids, err := ScanStrings(rows)
	if err != nil {
		return fmt.Errorf("listing copied sessions: %w", err)
	}
	for _, id := range ids {
		if err := updateSessionSignalsTx(
			tx, id, SessionSignalUpdate{},
		); err != nil {
			return fmt.Errorf("clearing copied signals for %s: %w", id, err)
		}
		if err := ReplaceSecretFindingsTx(tx, id, nil, 0, ""); err != nil {
			return fmt.Errorf("clearing copied findings for %s: %w", id, err)
		}
		if err := clearSessionFrictionTx(tx, id); err != nil {
			return fmt.Errorf("clearing copied friction for %s: %w", id, err)
		}
	}
	return nil
}

func prepareCopiedUsageTouches(ctx context.Context, tx *sql.Tx, inCopied string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE conversation_messages SET body=NULL,digest='',text_bytes=0,gap='archive_content_excluded' WHERE session_id`+inCopied); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT id,session_id,COALESCE(tool_use_id,''),tool_name,category,repository_touches FROM tool_calls WHERE session_id`+inCopied+` AND repository_touches IS NOT NULL AND tool_name<>'' AND COALESCE(subagent_session_id,'')='' AND category<>'Task' AND tool_name NOT LIKE '%subagent%'`)
	if err != nil {
		return err
	}
	defer rows.Close()
	type copiedCall struct {
		id                                         int64
		sessionID, callID, toolName, category, raw string
	}
	var calls []copiedCall
	for rows.Next() {
		var call copiedCall
		if err := rows.Scan(&call.id, &call.sessionID, &call.callID, &call.toolName, &call.category, &call.raw); err != nil {
			return err
		}
		calls = append(calls, call)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil || len(calls) == 0 {
		return err
	}
	scope, err := LoadExportArchiveScope(ctx, tx)
	if err != nil {
		return err
	}
	for _, call := range calls {
		key := nilIfEmpty(UsageRepositoryTouchKey(call.callID, call.sessionID, scope.ArchiveSalt))
		if IsReadOnlyRepositoryTouchCall(call.category, call.toolName) {
			refs, err := DecodeRepositoryTouches(call.raw)
			if err != nil {
				return err
			}
			encoded, err := EncodeRepositoryTouches(ToolCall{RepositoryTouches: MarkRepositoryTouchesReadOnly(refs)})
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE tool_calls SET tool_use_id=?,repository_touches=? WHERE id=?`, key, encoded, call.id); err != nil {
				return err
			}
			continue
		}
		if key == nil {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tool_calls SET tool_use_id=? WHERE id=?`, key, call.id); err != nil {
			return err
		}
	}
	return nil
}

// AttachMessageToolCallIDsTx loads tool_use_id values from tool_calls onto
// assistant messages that need dated Forge usage-turn identity derivation.
func AttachMessageToolCallIDsTx(ctx context.Context, tx *sql.Tx, schemaPrefix, sessionID string, msgs []Message) error {
	if len(msgs) == 0 {
		return nil
	}
	byID := make(map[int64]int, len(msgs))
	for i := range msgs {
		if msgs[i].ID > 0 && msgs[i].Role == "assistant" && msgs[i].SourceUUID == "" && msgs[i].Content != "" && len(msgs[i].ToolCalls) == 0 {
			byID[msgs[i].ID] = i
		}
	}
	if len(byID) == 0 {
		return nil
	}
	table := "tool_calls"
	if schemaPrefix != "" {
		table = schemaPrefix + ".tool_calls"
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT message_id, COALESCE(tool_use_id, '')
		FROM `+table+`
		WHERE session_id = ?
		ORDER BY id ASC`, sessionID)
	if err != nil {
		return fmt.Errorf("loading tool_call ids for %s: %w", sessionID, err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			msgID  int64
			callID string
		)
		if err := rows.Scan(&msgID, &callID); err != nil {
			return fmt.Errorf("scanning tool_call id for %s: %w", sessionID, err)
		}
		if idx, ok := byID[msgID]; ok {
			msgs[idx].ToolCalls = append(msgs[idx].ToolCalls, ToolCall{ToolUseID: callID})
		}
	}
	return rows.Err()
}

func prepareCopiedUsageTurnIdentities(
	ctx context.Context, tx *sql.Tx, inCopied string,
) error {
	idRows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT m.session_id
		FROM messages m
		JOIN sessions s ON s.id = m.session_id
		WHERE m.session_id`+inCopied+`
			AND m.role = 'assistant'
			AND (m.is_system = 0 OR m.source_subtype = 'withdrawn')
			AND COALESCE(m.source_uuid, '') = ''
			AND (COALESCE(m.timestamp, '') = '' OR s.agent = 'forge')
			AND m.content != ''
		ORDER BY m.session_id`)
	if err != nil {
		return err
	}
	qualifyingIDs, err := ScanStrings(idRows)
	if err != nil || len(qualifyingIDs) == 0 {
		return err
	}
	scope, err := LoadExportArchiveScope(ctx, tx)
	if err != nil {
		return err
	}
	hasOldMeta := OldDBHasTable(ctx, tx, "archive_metadata")
	var hasCodexMap int
	if err := tx.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM sqlite_temp_master WHERE type IN ('table', 'view') AND name='_codex_page_metadata')`,
	).Scan(&hasCodexMap); err != nil {
		return err
	}
	effectiveIDBySession := make(map[string]string, len(qualifyingIDs))
	for _, sid := range qualifyingIDs {
		liveID, err := effectiveUsageTurnIdentitySessionIDTx(ctx, tx, sid, hasOldMeta, hasCodexMap != 0)
		if err != nil {
			return err
		}
		effectiveIDBySession[sid] = liveID
	}

	stmt, err := tx.PrepareContext(ctx, `UPDATE messages SET source_uuid=? WHERE id=?`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	type turnUpdate struct {
		id  int64
		key string
	}
	// Process one session at a time so transcript content is released after
	// each row and never buffered across sessions.
	scanSession := func(sid, liveID string) ([]turnUpdate, map[string]string, error) {
		rows, err := tx.QueryContext(ctx, `
			SELECT id, role, content, is_system, COALESCE(source_subtype, ''),
			       COALESCE(source_uuid, ''), COALESCE(timestamp, ''),
			       is_compact_boundary, has_thinking, COALESCE(thinking_text, '')
			FROM messages
			WHERE session_id = ?
			ORDER BY ordinal`, sid)
		if err != nil {
			return nil, nil, err
		}
		defer rows.Close()
		var msgs []Message
		for rows.Next() {
			var (
				m           Message
				isSystem    int
				isCompact   int
				hasThinking int
			)
			m.SessionID = sid
			if err := rows.Scan(
				&m.ID, &m.Role, &m.Content, &isSystem, &m.SourceSubtype,
				&m.SourceUUID, &m.Timestamp, &isCompact, &hasThinking, &m.ThinkingText,
			); err != nil {
				return nil, nil, err
			}
			m.IsSystem = isSystem != 0
			m.IsCompactBoundary = isCompact != 0
			m.HasThinking = hasThinking != 0
			msgs = append(msgs, m)
		}
		if err := rows.Err(); err != nil {
			return nil, nil, err
		}
		if err := rows.Close(); err != nil {
			return nil, nil, err
		}
		if strings.HasPrefix(liveID, "forge:") {
			if err := AttachMessageToolCallIDsTx(ctx, tx, "", sid, msgs); err != nil {
				return nil, nil, err
			}
		}
		prepared := PrepareUsageTurnIdentities(msgs, liveID, scope.ArchiveSalt)
		var updates []turnUpdate
		for i := range prepared {
			if msgs[i].SourceUUID == "" && IsUsageTurnIdentity(prepared[i].SourceUUID) {
				updates = append(updates, turnUpdate{id: prepared[i].ID, key: prepared[i].SourceUUID})
			}
		}
		var digests map[string]string
		if strings.HasPrefix(liveID, "forge:") {
			digests = CollectUsageTurnDigests(prepared, liveID, scope.ArchiveSalt)
		}
		return updates, digests, nil
	}
	for _, sid := range qualifyingIDs {
		liveID := effectiveIDBySession[sid]
		updates, digests, err := scanSession(sid, liveID)
		if err != nil {
			return err
		}
		for _, u := range updates {
			if _, err := stmt.ExecContext(ctx, u.key, u.id); err != nil {
				return err
			}
		}
		if len(digests) > 0 {
			if err := SaveUsageTurnDigestsTx(ctx, tx, liveID, digests); err != nil {
				return err
			}
		}
	}
	return nil
}

func compactCopiedSessionsForUsageTx(
	ctx context.Context, tx *sql.Tx, tempIDsTable string,
) error {
	inCopied := ` IN (SELECT id FROM ` + tempIDsTable + `)`
	var agents []string
	for _, agent := range parser.CodexFormatAgents() {
		agents = append(agents, "'"+string(agent)+"'")
	}
	codexSessions := `SELECT id FROM sessions WHERE agent IN (` + strings.Join(agents, ",") + `)`
	grokBlob := `(source_uuid != '' AND source_uuid NOT LIKE '` + UsageTurnIdentityPrefix + `%' AND session_id IN (SELECT id FROM sessions WHERE agent = 'grok'))`
	forgeBoundary := `(is_compact_boundary = 1 AND session_id IN (SELECT id FROM sessions WHERE agent = 'forge'))`
	boundarySessions := `SELECT id FROM sessions WHERE agent IN ('` + string(parser.AgentClaude) + `','` + string(parser.AgentAntigravityCLI) + `') OR agent IN (` + strings.Join(agents, ",") + `)`
	if err := prepareCopiedUsageTurnIdentities(ctx, tx, inCopied); err != nil {
		return err
	}
	if err := prepareCopiedUsageTouches(ctx, tx, inCopied); err != nil {
		return err
	}
	statements := []struct {
		label string
		sql   string
	}{
		{"tool result coordinates", `DELETE FROM tool_call_occurrence_agent_state WHERE session_id` + inCopied},
		{"tool result events", `
			DELETE FROM tool_result_events WHERE session_id` + inCopied},
		{"non-delegation tool calls", `
			DELETE FROM tool_calls
			WHERE session_id` + inCopied + `
			  AND NOT (COALESCE(subagent_session_id, '') != ''
			       OR category = 'Task'
				       OR tool_name LIKE '%subagent%' OR repository_touches IS NOT NULL)`},
		{"delegation tool calls", `
			UPDATE tool_calls
			SET observed_outcome = NULL, observed_repeat = NULL, sequence_ending = NULL,
			    tool_name = CASE WHEN COALESCE(subagent_session_id, '') != '' OR category = 'Task' OR tool_name LIKE '%subagent%' THEN 'subagent' ELSE '' END,
			    category = CASE WHEN COALESCE(subagent_session_id, '') != '' OR category = 'Task' OR tool_name LIKE '%subagent%' THEN 'Task' ELSE '' END,
			    input_json = NULL, skill_name = NULL,
			    result_content_length = NULL, result_content = NULL,
			    file_path = NULL
			WHERE session_id` + inCopied},
		{"messages outside usage accounting", `
			DELETE FROM messages
			WHERE session_id` + inCopied + `
			  AND NOT EXISTS (SELECT 1 FROM pinned_messages pm WHERE pm.message_id = messages.id)
			  AND (source_type = 'inherited' OR NOT (
			    (length(token_usage) > 0 AND model != ''
			       AND model != '<synthetic>')
			    OR (role = 'assistant' AND model != '<synthetic>')
			    OR ` + forgeBoundary + `
			    OR (role = 'user' AND is_system=0 AND source_subtype!='tool_result' AND (session_id IN (` + boundarySessions + `) OR ` + grokBlob + `))
			    OR EXISTS (SELECT 1 FROM tool_calls tc
			               WHERE tc.message_id = messages.id)))`},
		{"message payloads", `
			UPDATE messages
			SET content = '', dialogue_text = NULL, dialogue_is_content = 0, thinking_text = '',
			    has_thinking = CASE WHEN session_id IN (` + codexSessions + `) THEN has_thinking ELSE 0 END,
			    has_tool_use = CASE WHEN session_id IN (` + codexSessions + `) THEN has_tool_use ELSE EXISTS (SELECT 1 FROM tool_calls tc WHERE tc.message_id = messages.id) END,
			    content_length = 0, is_system = CASE WHEN role='assistant' OR session_id IN (` + codexSessions + `) THEN is_system WHEN ` + grokBlob + ` OR ` + forgeBoundary + ` THEN is_compact_boundary ELSE 0 END,
			    source_uuid = CASE WHEN role='user' AND NOT ` + grokBlob + ` THEN '' ELSE source_uuid END,
			    source_type = CASE
			        WHEN (role='user' AND is_system=0 AND source_subtype!='tool_result' AND (session_id IN (` + boundarySessions + `) OR ` + grokBlob + `))
			          OR (role!='assistant' AND EXISTS (SELECT 1 FROM pinned_messages pm WHERE pm.message_id = messages.id))
			          OR (source_type = '` + UsageReplyBoundarySource + `' AND EXISTS (SELECT 1 FROM pinned_messages pm WHERE pm.message_id = messages.id))
			        THEN '` + UsageReplyBoundarySource + `'
			        ELSE ''
			    END,
			    source_subtype = CASE WHEN source_subtype='` + parser.SourceSubtypeHarnessMessage + `' AND role='user' AND is_system=0 AND session_id IN (` + boundarySessions + `) THEN source_subtype WHEN source_subtype='` + parser.SourceSubtypeCodexPatchEvent + `' AND session_id IN (` + codexSessions + `) THEN source_subtype ELSE '' END, prompt_source = '', direct_skills = '',
			    source_parent_uuid = '', is_sidechain = 0,
			    is_compact_boundary = CASE WHEN ` + grokBlob + ` OR ` + forgeBoundary + ` THEN is_compact_boundary ELSE 0 END
			WHERE session_id` + inCopied},
		{"session titles", `
			UPDATE sessions
			SET first_message = NULL, display_name = NULL,
			    session_name = NULL, secret_leak_count = 0,
			    secrets_rules_version = '', pr_links = structured_pr_links
			WHERE id` + inCopied},
		{"pin notes", `
			UPDATE pinned_messages SET note = NULL
			WHERE session_id` + inCopied},
	}
	for _, statement := range statements {
		if _, err := tx.ExecContext(ctx, statement.sql); err != nil {
			return fmt.Errorf(
				"compacting copied %s: %w", statement.label, err,
			)
		}
	}
	rows, err := tx.QueryContext(ctx, "SELECT id FROM "+tempIDsTable)
	if err != nil {
		return fmt.Errorf("listing copied sessions: %w", err)
	}
	ids, err := ScanStrings(rows)
	if err != nil {
		return fmt.Errorf("listing copied sessions: %w", err)
	}
	for _, id := range ids {
		if err := ClearUsageOnlyConversationTx(ContextTransaction{Ctx: ctx, Tx: tx}, id); err != nil {
			return err
		}
		if err := SettleUsageOnlySignalsTx(tx, id); err != nil {
			return fmt.Errorf("settling copied signals for %s: %w", id, err)
		}
	}
	return nil
}

func ScanStrings(rows *sql.Rows) ([]string, error) {
	defer rows.Close()
	var values []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, rows.Err()
}

func redactCopiedToolUseRenderingsTx(
	ctx context.Context, tx *sql.Tx, tempIDsTable string,
) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT m.id, m.content, m.thinking_text, `+SQLiteDialogueExprM+`, tc.tool_name, tc.category,
		       COALESCE(tc.input_json, '')
		  FROM messages m
		  JOIN tool_calls tc ON tc.message_id = m.id
		 WHERE m.session_id IN (SELECT id FROM `+tempIDsTable+`)
		 ORDER BY m.id, tc.call_index`)
	if err != nil {
		return fmt.Errorf("listing copied tool renderings: %w", err)
	}
	defer rows.Close()
	type pending struct {
		id       int64
		content  string
		thinking string
		dialogue sql.NullString
		calls    []ToolCall
	}
	// Rows arrive ordered by message, so each message's calls are
	// contiguous and the last entry is the one being extended.
	var entries []pending
	for rows.Next() {
		var id int64
		var content, thinking string
		var dialogue sql.NullString
		var call ToolCall
		if err := rows.Scan(
			&id, &content, &thinking, &dialogue, &call.ToolName, &call.Category, &call.InputJSON,
		); err != nil {
			rows.Close()
			return fmt.Errorf("scanning copied tool rendering: %w", err)
		}
		if len(entries) == 0 || entries[len(entries)-1].id != id {
			entries = append(entries, pending{id: id, content: content, thinking: thinking, dialogue: dialogue})
		}
		last := &entries[len(entries)-1]
		last.calls = append(last.calls, call)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("listing copied tool renderings: %w", err)
	}
	rows.Close()
	for _, entry := range entries {
		content := redactCopiedUnrecoverableToolRenderings(entry.content, entry.calls)
		redacted, _ := redactToolUseRenderings(content, entry.calls)
		dialogue := entry.dialogue
		if dialogue.Valid {
			dialogue.String = redactCopiedUnrecoverableToolRenderings(dialogue.String, entry.calls)
			dialogue.String, _ = redactToolUseRenderings(dialogue.String, entry.calls)
		}
		if redacted == entry.content && dialogue == entry.dialogue {
			continue
		}
		var full *string
		if dialogue.Valid {
			full = &dialogue.String
		}
		stored, isContent := StoredDialogue(redacted, entry.thinking, full)
		if _, err := tx.ExecContext(ctx,
			"UPDATE messages SET content = ?, content_length = ?, dialogue_text = ?, dialogue_is_content = ? WHERE id = ?",
			redacted, len(redacted), stored, isContent, entry.id,
		); err != nil {
			return fmt.Errorf(
				"redacting copied tool rendering %d: %w", entry.id, err,
			)
		}
	}
	return nil
}

// Copied rows lack exact rendering boundaries. Event summaries (for example
// Codex and OpenHands) are not part of input_json and cannot be regenerated.
// Keep exact renderings on the normal replacement path; for an unrecognized
// rendering, retain preceding prose and the tool label, discarding the tail
// because arguments and subsequent prose cannot be separated reliably.
func redactCopiedUnrecoverableToolRenderings(content string, calls []ToolCall) string {
	type knownRendering struct {
		full     string
		complete bool
	}
	var known []knownRendering
	labels := make(map[string]bool)
	for _, call := range calls {
		if call.Category == "Read" {
			known = append(known, knownRendering{full: "[Read: ]", complete: true})
		}
		full, redacted := ToolUseRenderingToReplace(content, call)
		if full != "" {
			path := parser.ResolveFilePathFromJSON(call.InputJSON)
			known = append(known, knownRendering{
				full:     full,
				complete: full != redacted || path != "" && strings.Contains(full, path),
			})
		}
		labels[call.Category], labels[call.ToolName] = true, true
		for _, pair := range parser.ToolUseRenderingCandidates("", call.Category, call.ToolName, "{}") {
			if inside, ok := strings.CutPrefix(pair.Full, "["); ok {
				label, _, _ := strings.Cut(inside, "]")
				label, _, _ = strings.Cut(label, ":")
				labels[label] = true
			}
		}
	}
	slices.SortFunc(known, func(a, b knownRendering) int {
		return cmp.Compare(len(b.full), len(a.full))
	})
	for offset := 0; offset < len(content); {
		index := strings.IndexByte(content[offset:], '[')
		if index < 0 {
			break
		}
		index += offset
		tail := content[index:]
		matched := false
		for _, rendering := range known {
			// A bare header can be a prefix of an unknown rendering.
			// A command prefix is not a complete rendering either.
			end := len(rendering.full)
			if strings.HasPrefix(tail, rendering.full) &&
				(len(tail) == end || rendering.complete && tail[end] == '\n') {
				offset, matched = index+end, true
				break
			}
		}
		if matched {
			continue
		}
		for label := range labels {
			if label != "" && (strings.HasPrefix(tail, "["+label+":") ||
				strings.HasPrefix(tail, "["+label+"]\n$ ") ||
				strings.HasPrefix(tail, "["+label+"] ")) {
				return content[:index] + "[" + label + "]"
			}
		}
		offset = index + 1
	}
	return content
}

// toolCallResultUpdatesForStorage applies the same projection to late results
// as to result events carried by newly inserted messages.
func (db *DB) toolCallResultUpdatesForStorage(updates []ToolCallResultUpdate) []ToolCallResultUpdate {
	if db.UsageOnlyStorage() {
		return nil
	}
	if !db.ArchiveContent().OmitsToolContent() {
		return updates
	}
	stored := slices.Clone(updates)
	for i := range stored {
		stored[i].Events = slices.Clone(stored[i].Events)
		for j := range stored[i].Events {
			stored[i].Events[j].Content = ""
		}
	}
	return stored
}
