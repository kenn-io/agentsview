package postgres

import (
	"bytes"
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"math"
	"reflect"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/friction"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/parser"
)

// rawParityMessageCounters stores PostgreSQL-persisted message usage counters
// read by usage queries alongside pgMessageCols.
type rawParityMessageCounters struct {
	UsageOutputTokens      *int64
	UsageWebSearchRequests *int64
}

// rawParitySnapshot holds one session's complete persisted rows from a single
// PostgreSQL snapshot.
type rawParitySnapshot struct {
	Session           db.Session
	RawPRLinks        string // preserved to detect malformed pr_links that DecodePRLinks drops
	Messages          []db.Message
	MessageCounters   map[int]rawParityMessageCounters // keyed by message ordinal
	UsageEvents       []db.UsageEvent
	PlanUsage         *db.SessionPlanUsage
	SessionTotal      *db.SessionUsageTotal
	Secrets           []db.SecretFinding
	Friction          []db.FrictionFinding
	RawLinks          []rawParityLink
	OrphanToolCalls   int
	OrphanToolResults int
}

// rawParityLink is one hosted relationship (coordinate, target_alias) resolved
// from source-owned raw_session_links in the same snapshot.
type rawParityLink struct {
	Kind        string
	Ordinal     int
	CallIndex   int
	EventIndex  int
	TargetAlias string
	Targets     []string
	Missing     bool
}

// rawParityCandidate holds identity metadata for one legacy or hosted session.
type rawParityCandidate struct {
	ID           string
	PublicID     string
	Agent        string
	Machine      string
	Group        string
	MemberIDs    []string
	Devices      []string
	SourceLocal  bool
	PrefixFolded bool
	DataVersion  int
}

// rawParityMatch classifies one connected identity component between legacy
// and hosted candidates.
type rawParityMatch struct {
	Class  string
	Legacy []rawParityCandidate
	Raw    []rawParityCandidate
}

// rawParityDiff describes schema-level differences between a matched legacy
// and hosted session without leaking transcript values.
type rawParityDiff struct {
	Differing []string
	Notes     []string
}

// matchRawParityCandidates builds a bipartite candidate graph using exact
// (agent, parser session ID) edges. Host-prefixed legacy IDs (containing "~")
// stay legacy_only unless explicitly scoped to a single machine and device.
// Piebald and Hermes IDs are local to one database/home (source-local), so
// they are unmatchable unless scoped to one machine and device.
func matchRawParityCandidates(
	legacy, hosted []rawParityCandidate, scopedMachineDevice bool,
) []rawParityMatch {
	total := len(legacy) + len(hosted)
	if total == 0 {
		return nil
	}
	parents := make([]int, total)
	for i := range parents {
		parents[i] = i
	}
	find := func(i int) int {
		for parents[i] != i {
			parents[i] = parents[parents[i]]
			i = parents[i]
		}
		return i
	}
	union := func(a, b int) {
		ra, rb := find(a), find(b)
		if ra != rb {
			if ra < rb {
				parents[rb] = ra
			} else {
				parents[ra] = rb
			}
		}
	}

	type matchKey struct{ agent, id string }
	legacyByKey := make(map[matchKey][]int, len(legacy))
	for i, c := range legacy {
		if strings.Contains(c.ID, "~") {
			if !scopedMachineDevice {
				continue
			}
			_, rawID := parser.StripHostPrefix(c.ID)
			legacyByKey[matchKey{c.Agent, rawID}] = append(legacyByKey[matchKey{c.Agent, rawID}], i)
			continue
		}
		legacyByKey[matchKey{c.Agent, c.ID}] = append(legacyByKey[matchKey{c.Agent, c.ID}], i)
	}
	for i, c := range hosted {
		idx := len(legacy) + i
		for _, memberID := range c.MemberIDs {
			for _, li := range legacyByKey[matchKey{c.Agent, memberID}] {
				union(li, idx)
			}
		}
	}

	positions := make(map[int]int)
	out := make([]rawParityMatch, 0)
	addTo := func(root int) *rawParityMatch {
		pos, ok := positions[root]
		if !ok {
			pos = len(out)
			positions[root] = pos
			out = append(out, rawParityMatch{})
		}
		return &out[pos]
	}
	for i, c := range legacy {
		m := addTo(find(i))
		m.Legacy = append(m.Legacy, c)
	}
	for i, c := range hosted {
		m := addTo(find(len(legacy) + i))
		m.Raw = append(m.Raw, c)
	}
	for i := range out {
		m := &out[i]
		switch {
		case len(m.Raw) == 0:
			m.Class = "legacy_only"
		case len(m.Legacy) == 0:
			m.Class = "hosted_only"
		case !scopedMachineDevice && slices.ContainsFunc(m.Raw, func(c rawParityCandidate) bool {
			return c.SourceLocal
		}):
			m.Class = "unmatchable"
		case len(m.Raw) > 1 || len(m.Legacy) > 1:
			m.Class = "ambiguous"
		default:
			m.Class = "equal"
		}
	}
	return out
}

// Explicit per-struct field exclusions for full-struct parity comparison.
// Any exported field NOT listed here (or handled by a dedicated semantic check)
// participates automatically in parity via reflection.
var (
	// rawParityMaskedSessionFields lists db.Session fields that are transport,
	// custody, archive-local bookkeeping, curation, version stamps, or
	// handled separately (relationships, version-gated signals/findings).
	rawParityMaskedSessionFields = map[string]bool{
		// Physical/transport/custody identity
		"ID":              true,
		"Machine":         true,
		"SourceMachines":  true,
		"WebURL":          true,
		"RecordedProject": true,
		"FilePath":        true,
		"FileSize":        true,
		"FileMtime":       true,
		"FileInode":       true,
		"FileDevice":      true,
		"FileHash":        true,
		"StartCwd":        true,
		// Archive-local sync bookkeeping & import clocks
		"CreatedAt":                true,
		"LocalModifiedAt":          true,
		"TranscriptRevision":       true,
		"NextOrdinal":              true,
		"LastEntryUUID":            true,
		"ClaudeLinearParse":        true,
		"LastWriteIncremental":     true,
		"PreserveSessionName":      true,
		"PreserveStoredAutomation": true,
		"UsageAutomationProjected": true,
		// Curation & non-carried archive metadata
		"ProjectAssigned":         true, // local override marker; sessions.project is still compared and differences emit local_project_override
		"DisplayName":             true,
		"SessionName":             true,
		"DeletedAt":               true,
		"DeletionCause":           true,
		"SourceMissingAt":         true,
		"TrashIncludesCodexPages": true,
		"Labels":                  true,
		"Models":                  true, // list-only, derived from messages and usage events
		"LaunchedRuns":            true, // local launcher links are not carried by hosted raw sync
		// Version stamps and summary hashes (checked as preconditions, not content)
		"DataVersion":          true,
		"SecretsRulesVersion":  true,
		"QualitySignalVersion": true,
		"FrictionRulesVersion": true,
		"FrictionCount":        true, // compared explicitly when friction rules versions match
		"FrictionHash":         true, // embeds physical session ID via finding titles/fingerprints
		// QualitySignals is a JSON transport mirror of the scalar columns below.
		"QualitySignals": true,
		// Relationships are compared through source-owned link resolution.
		"ParentSessionID":       true,
		"ParentSessionIDs":      true,
		"ParserParentSessionID": true,
		"RelationshipType":      true,
		// Version-gated / recency-gated fields (compared explicitly below).
		"SecretLeakCount":             true,
		"SignalsPendingSince":         true,
		"Outcome":                     true,
		"OutcomeConfidence":           true,
		"HealthScore":                 true,
		"HealthGrade":                 true,
		"ToolFailureSignalCount":      true,
		"ToolRetryCount":              true,
		"EditChurnCount":              true,
		"ConsecutiveFailureMax":       true,
		"EndedWithRole":               true,
		"FinalFailureStreak":          true,
		"CompactionCount":             true,
		"MidTaskCompactionCount":      true,
		"ContextPressureMax":          true,
		"HasToolCalls":                true,
		"HasContextData":              true,
		"ShortPromptCount":            true,
		"UnstructuredStart":           true,
		"MissingSuccessCriteriaCount": true,
		"MissingVerificationCount":    true,
		"DuplicatePromptCount":        true,
		"NoCodeContextCount":          true,
		"RunawayToolLoopCount":        true,
	}

	rawParitySignalFields = []string{
		"ToolFailureSignalCount",
		"ToolRetryCount",
		"EditChurnCount",
		"ConsecutiveFailureMax",
		"EndedWithRole",
		"FinalFailureStreak",
		"CompactionCount",
		"MidTaskCompactionCount",
		"ContextPressureMax",
		"HasToolCalls",
		"HasContextData",
		"ShortPromptCount",
		"UnstructuredStart",
		"MissingSuccessCriteriaCount",
		"MissingVerificationCount",
		"DuplicatePromptCount",
		"NoCodeContextCount",
		"RunawayToolLoopCount",
	}

	rawParityRecencySignalFields = []string{
		"Outcome",
		"OutcomeConfidence",
		"HealthScore",
		"HealthGrade",
	}

	rawParityMaskedMessageFields = map[string]bool{
		"ID":           true,
		"SessionID":    true,
		"DialogueText": true, // derived search projection, refreshed in place
		"Images":       true, // temporary image bytes, never persisted
		"ToolCalls":    true, // compared explicitly
		"ToolResults":  true, // transient pairing buffer, never persisted
	}

	rawParityMaskedToolCallFields = map[string]bool{
		"MessageID":         true,
		"SessionID":         true,
		"Rendering":         true, // transient, never persisted
		"Commands":          true, // read from InputJSON when encoded
		"RepositoryTouches": true, // local export attribution, not stored in PG tool_calls
		"ResultEvents":      true, // compared explicitly
		"SubagentSessionID": true, // compared via resolved relationships
		// Tool observations depend on QualitySignalVersion; compared when versions match.
		"ObservedOutcome": true,
		"ObservedRepeat":  true,
		"SequenceEnding":  true,
	}

	rawParityToolObservationFields = []string{
		"ObservedOutcome",
		"ObservedRepeat",
		"SequenceEnding",
	}

	rawParityMaskedToolResultEventFields = map[string]bool{
		"RawContentDigest":    true, // SQLite-only late-result reconciliation metadata
		"SummaryParticipates": true, // SQLite-only late-result reconciliation metadata
		"SubagentSessionID":   true, // compared via resolved relationships
	}

	rawParityMaskedUsageEventFields = map[string]bool{
		"ID":        true,
		"SessionID": true,
	}

	rawParityMaskedPlanUsageFields = map[string]bool{
		"CountedUnder": true, // compared via resolved relationships
	}

	rawParityMaskedSessionTotalFields = map[string]bool{}

	rawParityMaskedSecretFindingFields = map[string]bool{
		"SessionID": true,
	}

	rawParityMaskedFrictionFindingFields = map[string]bool{
		"SessionID": true,
		"Retry":     true, // list-time projection, not a stored friction_findings field
	}
)

func compareRawParitySnapshots(
	legacy, hosted rawParitySnapshot, rawToLegacy map[string]string, scopedMachineDevice bool,
) (rawParityDiff, error) {
	diffSet := make(map[string]bool)
	noteSet := make(map[string]bool)
	addDiff := func(path string) { diffSet[path] = true }
	addNote := func(note string) { noteSet[note] = true }

	if legacy.Session.DataVersion != hosted.Session.DataVersion {
		addNote("data_version_skew")
	}
	if legacy.Session.ProjectAssigned != hosted.Session.ProjectAssigned {
		addNote("local_project_override")
	}
	if legacy.OrphanToolCalls > 0 || hosted.OrphanToolCalls > 0 {
		addDiff("tool_calls.orphan")
	}
	if legacy.OrphanToolResults > 0 || hosted.OrphanToolResults > 0 {
		addDiff("tool_result_events.orphan")
	}

	// 1. Session metadata (full-struct reflection minus explicit masks).
	ls := normalizeParitySession(legacy.Session)
	hs := normalizeParitySession(hosted.Session)
	if scopedMachineDevice {
		// S3-imported legacy sessions apply "<host>~" to id, source_session_id,
		// and forked_from_session_id; strip only the matched host prefix from the
		// legacy values so equivalent scoped sessions pass while genuine
		// differences still fail.
		if host, _ := parser.StripHostPrefix(legacy.Session.ID); host != "" {
			ls.SourceSessionID = strings.TrimPrefix(ls.SourceSessionID, host+"~")
			ls.ForkedFromSessionID = strings.TrimPrefix(ls.ForkedFromSessionID, host+"~")
		}
	}
	compareStructFields("sessions", ls, hs, rawParityMaskedSessionFields, addDiff)
	// Preserve malformed pr_links values that DecodePRLinks discards for browsing.
	if malformedPRLinks(legacy.RawPRLinks) != malformedPRLinks(hosted.RawPRLinks) {
		addDiff("sessions.pr_links")
	}

	// Quality signals: compare deterministic signals when quality_signal_version matches;
	// compare recency-dependent signals only when neither side is pending.
	// If hosted is missing signal computation while legacy has one, fail parity.
	signalsComparable := legacy.Session.QualitySignalVersion == hosted.Session.QualitySignalVersion
	switch {
	case signalsComparable:
		compareNamedFields("sessions", ls, hs, rawParitySignalFields, addDiff)
		if legacy.Session.SignalsPendingSince == nil && hosted.Session.SignalsPendingSince == nil {
			compareNamedFields("sessions", ls, hs, rawParityRecencySignalFields, addDiff)
		} else {
			addNote("signals_pending_recency")
		}
	case hosted.Session.QualitySignalVersion == 0 && legacy.Session.QualitySignalVersion > 0:
		addDiff("sessions.quality_signal_version")
	default:
		addNote("quality_signal_version_skew")
	}

	// 2. Messages, persisted usage counters, tool calls, and tool result events.
	compareParityMessages(
		legacy.Messages, legacy.MessageCounters,
		hosted.Messages, hosted.MessageCounters,
		signalsComparable, addDiff,
	)

	// 3. Usage events (sorted canonically; all persisted columns compared).
	compareParityUsageEvents(legacy.UsageEvents, hosted.UsageEvents, addDiff)

	// 4. Plan usage (excluding CountedUnder, which is checked under relationships).
	compareParityPlanUsage(legacy.PlanUsage, hosted.PlanUsage, addDiff)

	// 5. Session usage totals (session_usage_totals).
	compareParitySessionTotal(legacy.SessionTotal, hosted.SessionTotal, addDiff)

	// 6. Secret findings (when rules versions match; fail if hosted is unset while legacy has a version).
	switch {
	case legacy.Session.SecretsRulesVersion == hosted.Session.SecretsRulesVersion:
		if legacy.Session.SecretLeakCount != hosted.Session.SecretLeakCount {
			addDiff("sessions.secret_leak_count")
		}
		compareParitySecrets(legacy.Secrets, hosted.Secrets, addDiff)
	case hosted.Session.SecretsRulesVersion == "" && legacy.Session.SecretsRulesVersion != "":
		addDiff("sessions.secrets_rules_version")
	default:
		addNote("secrets_rules_version_skew")
	}

	// 7. Friction findings (when rules versions match and neither side skipped).
	lFricVer := legacy.Session.FrictionRulesVersion
	hFricVer := hosted.Session.FrictionRulesVersion
	lHasFric := lFricVer != "" && !strings.HasSuffix(lFricVer, ":skipped")
	hHasFric := hFricVer != "" && !strings.HasSuffix(hFricVer, ":skipped")
	switch {
	case lFricVer == hFricVer && lHasFric:
		if legacy.Session.FrictionCount != hosted.Session.FrictionCount {
			addDiff("sessions.friction_count")
		}
		compareParityFriction(legacy, hosted, addDiff)
	case lHasFric && !hHasFric:
		addDiff("sessions.friction_rules_version")
	case lFricVer != hFricVer:
		addNote("friction_rules_version_skew")
	}

	// 8. Relationships (parent, relationship_type, call/event subagent, usage_root).
	if err := compareParityRelationships(legacy, hosted, rawToLegacy, addDiff); err != nil {
		return rawParityDiff{}, err
	}

	differing := make([]string, 0, len(diffSet))
	for k := range diffSet {
		differing = append(differing, k)
	}
	slices.Sort(differing)

	notes := make([]string, 0, len(noteSet))
	for k := range noteSet {
		notes = append(notes, k)
	}
	slices.Sort(notes)

	return rawParityDiff{Differing: differing, Notes: notes}, nil
}

// malformedPRLinks returns raw unchanged when it is non-empty and fails JSON
// decoding into []db.PRLink, or "" when it is empty or valid JSON.
func malformedPRLinks(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	var links []db.PRLink
	if err := json.Unmarshal([]byte(trimmed), &links); err != nil {
		return raw
	}
	return ""
}

func normalizeParitySession(s db.Session) db.Session {
	s.StartedAt = normalizeParityTimePtr(s.StartedAt)
	s.EndedAt = normalizeParityTimePtr(s.EndedAt)
	if len(s.PRLinks) == 0 {
		s.PRLinks = nil
	} else {
		s.PRLinks = slices.Clone(s.PRLinks)
		slices.SortFunc(s.PRLinks, func(a, b db.PRLink) int {
			return cmp.Or(
				cmp.Compare(a.URL, b.URL),
				cmp.Compare(a.Host, b.Host),
				cmp.Compare(a.Repository, b.Repository),
				cmp.Compare(a.Number, b.Number),
			)
		})
	}
	return s
}

func normalizeParityMessage(m db.Message) db.Message {
	m.Timestamp = normalizeParityTime(m.Timestamp)
	if len(m.TokenUsage) == 0 {
		m.TokenUsage = nil
	} else {
		m.TokenUsage = jsontext.Value(canonicalParityJSON(string(m.TokenUsage)))
	}
	return m
}

func normalizeParityToolCall(c db.ToolCall) db.ToolCall {
	c.InputJSON = canonicalParityJSON(c.InputJSON)
	return c
}

func normalizeParityToolResultEvent(e db.ToolResultEvent) db.ToolResultEvent {
	e.Timestamp = normalizeParityTime(e.Timestamp)
	return e
}

func normalizeParityUsageEvent(e db.UsageEvent) db.UsageEvent {
	e.ID = 0
	e.SessionID = ""
	e.OccurredAt = normalizeParityTime(e.OccurredAt)
	return e
}

func normalizeParityPlanUsage(p db.SessionPlanUsage) db.SessionPlanUsage {
	p.DataAsOf = normalizeParityTime(p.DataAsOf)
	p.OutcomeAt = normalizeParityTime(p.OutcomeAt)
	p.LastCaptureAt = normalizeParityTime(p.LastCaptureAt)
	if len(p.Groups) == 0 {
		p.Groups = nil
	} else {
		p.Groups = slices.Clone(p.Groups)
		slices.SortFunc(p.Groups, comparePlanUsageGroup)
	}
	return p
}

func normalizeParitySessionTotal(t db.SessionUsageTotal) db.SessionUsageTotal {
	if len(t.Models) == 0 {
		t.Models = nil
	} else {
		t.Models = slices.Clone(t.Models)
		slices.SortFunc(t.Models, compareSessionUsageTotalModel)
	}
	return t
}

func frictionTitleDependsOnSessionID(kind string) bool {
	switch friction.Kind(kind) {
	case friction.KindError, friction.KindWorkaround:
		return false
	default:
		return true
	}
}

type parityFrictionKey struct {
	seq                   int
	kind, detector, title string
	hasOrd                bool
	ord                   int
	hasCall               bool
	call                  int
}

func makeParityFrictionKey(f db.FrictionFinding) parityFrictionKey {
	k := parityFrictionKey{seq: f.Seq, kind: f.Kind, detector: f.Detector, title: f.Title}
	if f.MessageOrdinal != nil {
		k.hasOrd, k.ord = true, *f.MessageOrdinal
	}
	if f.CallIndex != nil {
		k.hasCall, k.call = true, *f.CallIndex
	}
	return k
}

func deriveParityFrictionFingerprints(snap rawParitySnapshot) map[parityFrictionKey]map[string]int {
	u, err := ingest.ComputeSessionFriction(
		snap.Session, snap.Messages, snap.Session.ContextPressureMax,
		ingest.FrictionOptions{},
	)
	if err != nil {
		return nil
	}
	out := make(map[parityFrictionKey]map[string]int, len(u.Findings))
	for _, f := range u.Findings {
		k := makeParityFrictionKey(f)
		if out[k] == nil {
			out[k] = make(map[string]int, 1)
		}
		out[k][f.Fingerprint]++
	}
	return out
}

func normalizeParityFriction(
	side, sessionID string, f db.FrictionFinding,
	expectedFPs func() map[parityFrictionKey]map[string]int,
) db.FrictionFinding {
	orig := f
	f.SessionID = ""
	if f.OccurredAt != nil {
		t := f.OccurredAt.UTC().Truncate(time.Microsecond)
		f.OccurredAt = &t
	}
	if !frictionTitleDependsOnSessionID(f.Kind) {
		return f
	}
	rawTitle := f.Title
	prefix := "[friction/" + f.Kind + "] "
	sessionMatched := false
	if sessionID != "" && strings.HasPrefix(rawTitle, prefix+sessionID) {
		rest := rawTitle[len(prefix)+len(sessionID):]
		if rest == "" || strings.HasPrefix(rest, ": ") {
			// NUL bytes cannot appear in PostgreSQL text columns, preventing
			// a literal stored title from colliding with the normalized token.
			f.Title = prefix + "\x00session\x00" + rest
			sessionMatched = true
		}
	}
	if rawTitle != "" && f.Fingerprint == friction.FingerprintTitle(rawTitle) {
		f.Fingerprint = friction.FingerprintTitle(f.Title)
	} else if sessionMatched && expectedFPs != nil {
		if counts := expectedFPs()[makeParityFrictionKey(orig)]; counts[f.Fingerprint] > 0 {
			// Redacted session-ID-dependent findings preserve the SHA-256 hash of
			// their unmasked title, which embeds sessionID, so legacy and hosted
			// rows with different physical IDs legitimately carry distinct hashes
			// even when the masking ellipsis falls past the 80-rune title cut.
			// Consume exact per-finding counts recomputed from each snapshot's
			// messages so forged, duplicated, or cross-session hashes fail parity.
			counts[f.Fingerprint]--
			f.Fingerprint = "derived:\x00" + friction.FingerprintTitle(f.Title)
		} else {
			f.Fingerprint = "invalid:" + side + "\x00" + f.Fingerprint
		}
	} else {
		f.Fingerprint = "invalid:" + side + "\x00" + f.Fingerprint
	}
	return f
}

func compareParityMessages(
	legacyMsgs []db.Message, legacyCounters map[int]rawParityMessageCounters,
	hostedMsgs []db.Message, hostedCounters map[int]rawParityMessageCounters,
	compareObservations bool, addDiff func(string),
) {
	lByOrd := make(map[int]db.Message, len(legacyMsgs))
	for _, m := range legacyMsgs {
		lByOrd[m.Ordinal] = m
	}
	hByOrd := make(map[int]db.Message, len(hostedMsgs))
	for _, m := range hostedMsgs {
		hByOrd[m.Ordinal] = m
	}
	if len(lByOrd) != len(hByOrd) || len(legacyMsgs) != len(hostedMsgs) {
		addDiff("messages.count")
	}
	for ord, lm := range lByOrd {
		hm, ok := hByOrd[ord]
		if !ok {
			addDiff("messages.ordinal")
			continue
		}
		compareStructFields(
			"messages",
			normalizeParityMessage(lm),
			normalizeParityMessage(hm),
			rawParityMaskedMessageFields,
			addDiff,
		)
		lc := legacyCounters[ord]
		hc := hostedCounters[ord]
		if !equalOptInt64(lc.UsageOutputTokens, hc.UsageOutputTokens) {
			addDiff("messages.usage_output_tokens")
		}
		if !equalOptInt64(lc.UsageWebSearchRequests, hc.UsageWebSearchRequests) {
			addDiff("messages.usage_web_search_requests")
		}
		compareParityToolCalls(lm.ToolCalls, hm.ToolCalls, compareObservations, addDiff)
	}
	for ord := range hByOrd {
		if _, ok := lByOrd[ord]; !ok {
			addDiff("messages.ordinal")
		}
	}
}

func equalOptInt64(a, b *int64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func compareParityToolCalls(
	legacyCalls, hostedCalls []db.ToolCall, compareObservations bool, addDiff func(string),
) {
	lByIdx := make(map[int]db.ToolCall, len(legacyCalls))
	for _, c := range legacyCalls {
		lByIdx[c.CallIndex] = c
	}
	hByIdx := make(map[int]db.ToolCall, len(hostedCalls))
	for _, c := range hostedCalls {
		hByIdx[c.CallIndex] = c
	}
	if len(lByIdx) != len(hByIdx) || len(legacyCalls) != len(hostedCalls) {
		addDiff("tool_calls.count")
	}
	for idx, lc := range lByIdx {
		hc, ok := hByIdx[idx]
		if !ok {
			addDiff("tool_calls.call_index")
			continue
		}
		nlc := normalizeParityToolCall(lc)
		nhc := normalizeParityToolCall(hc)
		compareStructFields("tool_calls", nlc, nhc, rawParityMaskedToolCallFields, addDiff)
		if compareObservations {
			compareNamedFields("tool_calls", nlc, nhc, rawParityToolObservationFields, addDiff)
		}
		compareParityToolResultEvents(lc.ResultEvents, hc.ResultEvents, addDiff)
	}
	for idx := range hByIdx {
		if _, ok := lByIdx[idx]; !ok {
			addDiff("tool_calls.call_index")
		}
	}
}

func compareParityToolResultEvents(
	legacyEvents, hostedEvents []db.ToolResultEvent, addDiff func(string),
) {
	lByIdx := make(map[int]db.ToolResultEvent, len(legacyEvents))
	for _, e := range legacyEvents {
		lByIdx[e.EventIndex] = e
	}
	hByIdx := make(map[int]db.ToolResultEvent, len(hostedEvents))
	for _, e := range hostedEvents {
		hByIdx[e.EventIndex] = e
	}
	if len(lByIdx) != len(hByIdx) || len(legacyEvents) != len(hostedEvents) {
		addDiff("tool_result_events.count")
	}
	for idx, le := range lByIdx {
		he, ok := hByIdx[idx]
		if !ok {
			addDiff("tool_result_events.event_index")
			continue
		}
		compareStructFields(
			"tool_result_events",
			normalizeParityToolResultEvent(le),
			normalizeParityToolResultEvent(he),
			rawParityMaskedToolResultEventFields,
			addDiff,
		)
	}
	for idx := range hByIdx {
		if _, ok := lByIdx[idx]; !ok {
			addDiff("tool_result_events.event_index")
		}
	}
}

func compareParityUsageEvents(
	legacyEvents, hostedEvents []db.UsageEvent, addDiff func(string),
) {
	if len(legacyEvents) != len(hostedEvents) {
		addDiff("usage_events.count")
	}
	lNorm := make([]db.UsageEvent, len(legacyEvents))
	for i, e := range legacyEvents {
		lNorm[i] = normalizeParityUsageEvent(e)
	}
	hNorm := make([]db.UsageEvent, len(hostedEvents))
	for i, e := range hostedEvents {
		hNorm[i] = normalizeParityUsageEvent(e)
	}
	slices.SortFunc(lNorm, compareUsageEventOrder)
	slices.SortFunc(hNorm, compareUsageEventOrder)
	n := min(len(lNorm), len(hNorm))
	for i := range n {
		compareStructFields("usage_events", lNorm[i], hNorm[i], rawParityMaskedUsageEventFields, addDiff)
	}
}

func compareParityPlanUsage(
	legacyPlan, hostedPlan *db.SessionPlanUsage, addDiff func(string),
) {
	if legacyPlan == nil && hostedPlan == nil {
		return
	}
	if legacyPlan == nil || hostedPlan == nil {
		addDiff("session_plan_usage.present")
		return
	}
	compareStructFields(
		"session_plan_usage",
		normalizeParityPlanUsage(*legacyPlan),
		normalizeParityPlanUsage(*hostedPlan),
		rawParityMaskedPlanUsageFields,
		addDiff,
	)
}

func compareParitySessionTotal(
	legacyTotal, hostedTotal *db.SessionUsageTotal, addDiff func(string),
) {
	if legacyTotal == nil && hostedTotal == nil {
		return
	}
	if legacyTotal == nil || hostedTotal == nil {
		addDiff("session_usage_totals.present")
		return
	}
	compareStructFields(
		"session_usage_totals",
		normalizeParitySessionTotal(*legacyTotal),
		normalizeParitySessionTotal(*hostedTotal),
		rawParityMaskedSessionTotalFields,
		addDiff,
	)
}

func compareParitySecrets(
	legacySecrets, hostedSecrets []db.SecretFinding, addDiff func(string),
) {
	if len(legacySecrets) != len(hostedSecrets) {
		addDiff("secret_findings.count")
	}
	lNorm := slices.Clone(legacySecrets)
	hNorm := slices.Clone(hostedSecrets)
	slices.SortFunc(lNorm, compareSecretFindingOrder)
	slices.SortFunc(hNorm, compareSecretFindingOrder)
	n := min(len(lNorm), len(hNorm))
	for i := range n {
		compareStructFields("secret_findings", lNorm[i], hNorm[i], rawParityMaskedSecretFindingFields, addDiff)
	}
}

func compareParityFriction(
	legacy, hosted rawParitySnapshot, addDiff func(string),
) {
	if len(legacy.Friction) != len(hosted.Friction) {
		addDiff("friction_findings.count")
	}
	lazyDerive := func(snap rawParitySnapshot) func() map[parityFrictionKey]map[string]int {
		var done bool
		var derived map[parityFrictionKey]map[string]int
		return func() map[parityFrictionKey]map[string]int {
			if !done {
				done = true
				derived = deriveParityFrictionFingerprints(snap)
			}
			return derived
		}
	}
	lExpected := lazyDerive(legacy)
	hExpected := lazyDerive(hosted)
	lNorm := make([]db.FrictionFinding, len(legacy.Friction))
	for i, f := range legacy.Friction {
		lNorm[i] = normalizeParityFriction("legacy", legacy.Session.ID, f, lExpected)
	}
	hNorm := make([]db.FrictionFinding, len(hosted.Friction))
	for i, f := range hosted.Friction {
		hNorm[i] = normalizeParityFriction("hosted", hosted.Session.ID, f, hExpected)
	}
	slices.SortFunc(lNorm, compareFrictionFindingOrder)
	slices.SortFunc(hNorm, compareFrictionFindingOrder)
	n := min(len(lNorm), len(hNorm))
	for i := range n {
		compareStructFields("friction_findings", lNorm[i], hNorm[i], rawParityMaskedFrictionFindingFields, addDiff)
	}
}

func compareParityRelationships(
	legacy, hosted rawParitySnapshot, rawToLegacy map[string]string, addDiff func(string),
) error {
	if legacy.Session.RelationshipType != hosted.Session.RelationshipType {
		addDiff("relationships.relationship_type")
	}

	type relCoord struct {
		kind                 string
		ordinal, call, event int
	}
	const unresolvedToken = "\x00unresolved"

	legacyToken := func(id string) string {
		if id == "" {
			return ""
		}
		return "\x00legacy:" + id
	}

	// Build legacy relationship targets keyed by semantic coordinate.
	var legacyParents []string
	if legacy.Session.ParentSessionID != nil && *legacy.Session.ParentSessionID != "" {
		legacyParents = append(legacyParents, legacyToken(*legacy.Session.ParentSessionID))
	}
	for _, id := range legacy.Session.ParentSessionIDs {
		if id != "" {
			legacyParents = append(legacyParents, legacyToken(id))
		}
	}
	slices.Sort(legacyParents)
	legacyParents = slices.Compact(legacyParents)

	legacyCalls := map[relCoord]string{}
	legacyEvents := map[relCoord]string{}
	for _, m := range legacy.Messages {
		for _, c := range m.ToolCalls {
			if c.SubagentSessionID != "" {
				legacyCalls[relCoord{kind: "call", ordinal: m.Ordinal, call: c.CallIndex}] = legacyToken(c.SubagentSessionID)
			}
			for _, e := range c.ResultEvents {
				if e.SubagentSessionID != "" {
					legacyEvents[relCoord{kind: "event", ordinal: m.Ordinal, call: c.CallIndex, event: e.EventIndex}] = legacyToken(e.SubagentSessionID)
				}
			}
		}
	}
	legacyUsageRoot := ""
	if legacy.PlanUsage != nil && legacy.PlanUsage.CountedUnder != "" {
		legacyUsageRoot = legacyToken(legacy.PlanUsage.CountedUnder)
	}

	// Capture hosted materialized aliases before applying raw_session_links.
	// HostedStore starts from the stored alias on sessions / tool_calls /
	// tool_result_events / session_plan_usage, so both the materialized alias
	// AND its source-owned link resolution must agree.
	hostedParentAlias := ""
	if hosted.Session.ParentSessionID != nil {
		hostedParentAlias = *hosted.Session.ParentSessionID
	}
	var hostedParents []string
	if hostedParentAlias != "" || len(hosted.Session.ParentSessionIDs) > 0 {
		hostedParents = []string{unresolvedToken}
	}
	hostedCalls := map[relCoord]string{}
	hostedEvents := map[relCoord]string{}
	hostedCallAlias := map[relCoord]string{}
	hostedEventAlias := map[relCoord]string{}
	for _, m := range hosted.Messages {
		for _, c := range m.ToolCalls {
			ck := relCoord{kind: "call", ordinal: m.Ordinal, call: c.CallIndex}
			hostedCallAlias[ck] = c.SubagentSessionID
			if c.SubagentSessionID != "" {
				hostedCalls[ck] = unresolvedToken
			}
			for _, e := range c.ResultEvents {
				ek := relCoord{kind: "event", ordinal: m.Ordinal, call: c.CallIndex, event: e.EventIndex}
				hostedEventAlias[ek] = e.SubagentSessionID
				if e.SubagentSessionID != "" {
					hostedEvents[ek] = unresolvedToken
				}
			}
		}
	}
	hostedUsageRootAlias := ""
	hostedUsageRoot := ""
	if hosted.PlanUsage != nil {
		hostedUsageRootAlias = hosted.PlanUsage.CountedUnder
		if hostedUsageRootAlias != "" {
			hostedUsageRoot = unresolvedToken
		}
	}

	// Index resolved source-owned links by (coordinate, target_alias) so each
	// non-empty materialized alias resolves through its own link without letting
	// stale links from shorter prefix-folded branches create false mismatches.
	type linkKey struct {
		coord relCoord
		alias string
	}
	resolvedByKey := make(map[linkKey][]string, len(hosted.RawLinks))
	for _, link := range hosted.RawLinks {
		key := relCoord{kind: link.Kind}
		switch link.Kind {
		case "parent", "usage_root", "forked_from":
		case "call":
			key.ordinal, key.call = link.Ordinal, link.CallIndex
		case "event":
			key.ordinal, key.call, key.event = link.Ordinal, link.CallIndex, link.EventIndex
		default:
			return errors.New("unknown parity relationship kind")
		}
		lk := linkKey{coord: key, alias: link.TargetAlias}
		if _, dup := resolvedByKey[lk]; dup {
			return errors.New("duplicate parity relationship coordinate")
		}

		targets := make([]string, 0, len(link.Targets)+1)
		for _, physicalID := range link.Targets {
			if legacyID, ok := rawToLegacy[physicalID]; ok {
				targets = append(targets, "\x00legacy:"+legacyID)
			} else {
				targets = append(targets, "\x00raw:"+physicalID)
			}
		}
		if link.Missing || len(targets) == 0 {
			targets = append(targets, unresolvedToken)
		}
		slices.Sort(targets)
		targets = slices.Compact(targets)
		resolvedByKey[lk] = targets
	}

	singleTarget := func(targets []string) string {
		if len(targets) == 0 {
			return unresolvedToken
		}
		if len(targets) > 1 {
			return "\x00plural:" + strings.Join(targets, "\x00")
		}
		return targets[0]
	}

	if hostedParentAlias != "" {
		if targets, ok := resolvedByKey[linkKey{coord: relCoord{kind: "parent"}, alias: hostedParentAlias}]; ok {
			hostedParents = targets
		}
	}
	if hostedUsageRootAlias != "" {
		if targets, ok := resolvedByKey[linkKey{coord: relCoord{kind: "usage_root"}, alias: hostedUsageRootAlias}]; ok {
			hostedUsageRoot = singleTarget(targets)
		}
	}
	for ck, alias := range hostedCallAlias {
		if alias == "" {
			continue
		}
		if targets, ok := resolvedByKey[linkKey{coord: ck, alias: alias}]; ok {
			hostedCalls[ck] = singleTarget(targets)
		}
	}
	for ek, alias := range hostedEventAlias {
		if alias == "" {
			continue
		}
		if targets, ok := resolvedByKey[linkKey{coord: ek, alias: alias}]; ok {
			hostedEvents[ek] = singleTarget(targets)
		}
	}

	if !slices.Equal(legacyParents, hostedParents) {
		addDiff("relationships.parent")
	}
	if !equalStringMap(legacyCalls, hostedCalls) {
		addDiff("relationships.call_subagent")
	}
	if !equalStringMap(legacyEvents, hostedEvents) {
		addDiff("relationships.event_subagent")
	}
	if legacyUsageRoot != hostedUsageRoot {
		addDiff("relationships.usage_root")
	}
	hostedForked := ""
	if id := hosted.Session.ForkedFromSessionID; id != "" {
		hostedForked = singleTarget(resolvedByKey[linkKey{coord: relCoord{kind: "forked_from"}, alias: id}])
	}
	if legacyToken(legacy.Session.ForkedFromSessionID) != hostedForked {
		addDiff("relationships.forked_from")
	}
	return nil
}

func equalStringMap[K comparable](a, b map[K]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}

func compareStructFields[T any](
	prefix string, a, b T, masked map[string]bool, addDiff func(string),
) {
	va, vb := reflect.ValueOf(a), reflect.ValueOf(b)
	t := va.Type()
	for i := range t.NumField() {
		f := t.Field(i)
		if !f.IsExported() || masked[f.Name] {
			continue
		}
		if !equalParityValue(va.Field(i), vb.Field(i)) {
			addDiff(prefix + "." + parityFieldName(f.Name))
		}
	}
}

func compareNamedFields[T any](
	prefix string, a, b T, names []string, addDiff func(string),
) {
	va, vb := reflect.ValueOf(a), reflect.ValueOf(b)
	for _, name := range names {
		if !equalParityValue(va.FieldByName(name), vb.FieldByName(name)) {
			addDiff(prefix + "." + parityFieldName(name))
		}
	}
}

// equalParityValue compares two Go values safely:
// - strings and []byte compare byte-for-byte (preserving distinct invalid UTF-8)
// - floats treat NaN == NaN and distinguish +Inf from -Inf
// - nil and empty slices/maps compare equal
// - time.Time compares instant equality in UTC truncated to microseconds
func equalParityValue(a, b reflect.Value) bool {
	if !a.IsValid() || !b.IsValid() {
		return a.IsValid() == b.IsValid()
	}
	if a.Type() != b.Type() {
		return false
	}
	if a.Type() == reflect.TypeFor[time.Time]() {
		ta := a.Interface().(time.Time).UTC().Truncate(time.Microsecond)
		tb := b.Interface().(time.Time).UTC().Truncate(time.Microsecond)
		return ta.Equal(tb)
	}
	switch a.Kind() {
	case reflect.Bool:
		return a.Bool() == b.Bool()
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return a.Int() == b.Int()
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return a.Uint() == b.Uint()
	case reflect.Float32, reflect.Float64:
		fa, fb := a.Float(), b.Float()
		if math.IsNaN(fa) && math.IsNaN(fb) {
			return true
		}
		return fa == fb
	case reflect.String:
		return a.String() == b.String()
	case reflect.Pointer:
		if a.IsNil() || b.IsNil() {
			return a.IsNil() == b.IsNil()
		}
		return equalParityValue(a.Elem(), b.Elem())
	case reflect.Slice:
		if a.Len() != b.Len() {
			return false
		}
		if a.Type().Elem().Kind() == reflect.Uint8 {
			return bytes.Equal(a.Bytes(), b.Bytes())
		}
		for i := range a.Len() {
			if !equalParityValue(a.Index(i), b.Index(i)) {
				return false
			}
		}
		return true
	case reflect.Array:
		for i := range a.Len() {
			if !equalParityValue(a.Index(i), b.Index(i)) {
				return false
			}
		}
		return true
	case reflect.Struct:
		t := a.Type()
		for i := range t.NumField() {
			if !t.Field(i).IsExported() {
				continue
			}
			if !equalParityValue(a.Field(i), b.Field(i)) {
				return false
			}
		}
		return true
	case reflect.Map:
		if a.Len() != b.Len() {
			return false
		}
		iter := a.MapRange()
		for iter.Next() {
			bv := b.MapIndex(iter.Key())
			if !bv.IsValid() || !equalParityValue(iter.Value(), bv) {
				return false
			}
		}
		return true
	case reflect.Interface:
		if a.IsNil() || b.IsNil() {
			return a.IsNil() == b.IsNil()
		}
		return equalParityValue(a.Elem(), b.Elem())
	default:
		return reflect.DeepEqual(a.Interface(), b.Interface())
	}
}

func parityFieldName(goName string) string {
	var b strings.Builder
	runes := []rune(goName)
	for i, r := range runes {
		if i > 0 && unicode.IsUpper(r) {
			prevLower := unicode.IsLower(runes[i-1]) || unicode.IsDigit(runes[i-1])
			nextLower := i+1 < len(runes) && unicode.IsLower(runes[i+1])
			if prevLower || nextLower {
				b.WriteByte('_')
			}
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String()
}

func normalizeParityTime(s string) string {
	if s == "" {
		return ""
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05.999999999Z07",
		"2006-01-02 15:04:05",
	} {
		if v, err := time.Parse(layout, s); err == nil {
			return v.UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano)
		}
	}
	return s
}

func normalizeParityTimePtr(s *string) *string {
	if s == nil {
		return nil
	}
	return new(normalizeParityTime(*s))
}

// canonicalParityJSON normalizes valid UTF-8 JSON object key order and
// whitespace while keeping array order and numeric spellings verbatim.
// Invalid UTF-8, duplicate object keys, or malformed JSON stay verbatim so
// distinct raw payloads remain distinct and never abort comparison.
func canonicalParityJSON(s string) string {
	if s == "" || !utf8.ValidString(s) {
		return s
	}
	v := jsontext.Value([]byte(s))
	if err := v.Format(
		jsontext.CanonicalizeRawInts(false),
		jsontext.CanonicalizeRawFloats(false),
		jsontext.ReorderRawObjects(true),
	); err != nil {
		return s
	}
	return string(v)
}

func compareOptInt(a, b *int) int {
	if a == nil && b == nil {
		return 0
	}
	if a == nil {
		return -1
	}
	if b == nil {
		return 1
	}
	return cmp.Compare(*a, *b)
}

func compareOptFloat(a, b *float64) int {
	if a == nil && b == nil {
		return 0
	}
	if a == nil {
		return -1
	}
	if b == nil {
		return 1
	}
	return cmp.Compare(*a, *b)
}

func compareOptString(a, b *string) int {
	if a == nil && b == nil {
		return 0
	}
	if a == nil {
		return -1
	}
	if b == nil {
		return 1
	}
	return cmp.Compare(*a, *b)
}

func compareUsageEventOrder(a, b db.UsageEvent) int {
	var aCost, bCost *int64
	if a.Cost != nil {
		aCost = new(a.Cost.Microdollars)
	}
	if b.Cost != nil {
		bCost = new(b.Cost.Microdollars)
	}
	costCmp := func(x, y *int64) int {
		if x == nil && y == nil {
			return 0
		}
		if x == nil {
			return -1
		}
		if y == nil {
			return 1
		}
		return cmp.Compare(*x, *y)
	}
	return cmp.Or(
		cmp.Compare(a.OccurredAt, b.OccurredAt),
		compareOptInt(a.MessageOrdinal, b.MessageOrdinal),
		cmp.Compare(a.Source, b.Source),
		cmp.Compare(a.Model, b.Model),
		cmp.Compare(a.ProviderID, b.ProviderID),
		cmp.Compare(a.DedupKey, b.DedupKey),
		cmp.Compare(a.InputTokens, b.InputTokens),
		cmp.Compare(a.OutputTokens, b.OutputTokens),
		cmp.Compare(a.CacheCreationInputTokens, b.CacheCreationInputTokens),
		cmp.Compare(a.CacheReadInputTokens, b.CacheReadInputTokens),
		cmp.Compare(a.ReasoningTokens, b.ReasoningTokens),
		costCmp(aCost, bCost),
		cmp.Compare(a.CostStatus, b.CostStatus),
		cmp.Compare(a.CostSource, b.CostSource),
	)
}

func comparePlanUsageGroup(a, b db.SessionPlanUsageGroup) int {
	return cmp.Or(
		cmp.Compare(a.Model, b.Model),
		cmp.Compare(a.ReasoningEffort, b.ReasoningEffort),
		cmp.Compare(a.Speed, b.Speed),
		cmp.Compare(a.ProductExperience, b.ProductExperience),
		compareOptFloat(a.WeeklyPercent, b.WeeklyPercent),
		compareOptFloat(a.FiveHourPercent, b.FiveHourPercent),
		compareOptString(a.Credits, b.Credits),
	)
}

func compareSessionUsageTotalModel(a, b db.SessionUsageTotalModel) int {
	var aCost, bCost int64
	aHasCost := a.Cost != nil
	if aHasCost {
		aCost = a.Cost.Microdollars
	}
	bHasCost := b.Cost != nil
	if bHasCost {
		bCost = b.Cost.Microdollars
	}
	boolCmp := func(x, y bool) int {
		if x == y {
			return 0
		}
		if !x {
			return -1
		}
		return 1
	}
	return cmp.Or(
		cmp.Compare(a.Model, b.Model),
		cmp.Compare(a.InputTokens, b.InputTokens),
		cmp.Compare(a.OutputTokens, b.OutputTokens),
		cmp.Compare(a.ReasoningTokens, b.ReasoningTokens),
		cmp.Compare(a.CacheCreationInputTokens, b.CacheCreationInputTokens),
		cmp.Compare(a.CacheReadInputTokens, b.CacheReadInputTokens),
		cmp.Compare(a.WebSearchRequests, b.WebSearchRequests),
		boolCmp(aHasCost, bHasCost),
		cmp.Compare(aCost, bCost),
	)
}

func compareSecretFindingOrder(a, b db.SecretFinding) int {
	return cmp.Or(
		cmp.Compare(a.MessageOrdinal, b.MessageOrdinal),
		compareOptInt(a.CallIndex, b.CallIndex),
		compareOptInt(a.EventIndex, b.EventIndex),
		cmp.Compare(a.LocationKind, b.LocationKind),
		cmp.Compare(a.MatchStart, b.MatchStart),
		cmp.Compare(a.MatchEnd, b.MatchEnd),
		cmp.Compare(a.MatchIndex, b.MatchIndex),
		cmp.Compare(a.RuleName, b.RuleName),
		cmp.Compare(a.Confidence, b.Confidence),
		cmp.Compare(a.RedactedMatch, b.RedactedMatch),
		cmp.Compare(a.RulesVersion, b.RulesVersion),
	)
}

func compareFrictionFindingOrder(a, b db.FrictionFinding) int {
	timeCmp := func(x, y *time.Time) int {
		if x == nil && y == nil {
			return 0
		}
		if x == nil {
			return -1
		}
		if y == nil {
			return 1
		}
		return x.Compare(*y)
	}
	return cmp.Or(
		cmp.Compare(a.Seq, b.Seq),
		cmp.Compare(a.Kind, b.Kind),
		cmp.Compare(a.Detector, b.Detector),
		compareOptInt(a.MessageOrdinal, b.MessageOrdinal),
		compareOptInt(a.CallIndex, b.CallIndex),
		cmp.Compare(a.ToolName, b.ToolName),
		cmp.Compare(a.Label, b.Label),
		cmp.Compare(a.Text, b.Text),
		cmp.Compare(a.Evidence, b.Evidence),
		cmp.Compare(a.Title, b.Title),
		cmp.Compare(a.Fingerprint, b.Fingerprint),
		cmp.Compare(a.RulesVersion, b.RulesVersion),
		timeCmp(a.OccurredAt, b.OccurredAt),
	)
}
