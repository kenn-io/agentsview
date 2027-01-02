package parser

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json/jsontext"
	"fmt"
	"io"
	"strings"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/jsonutil"
)

const CodexTypeTurnContext = "turn_context"

// CodexForkGate drops replayed parent history at the top of a Codex
// fork or subagent rollout (#643).
//
// Codex copies the parent's lines — its session_meta, turns, messages
// and token_count events — into both kinds of derived rollout with
// re-stamped envelope timestamps, so the same usage exists in multiple
// session files and gets counted repeatedly. Envelope timestamps cannot
// locate the boundary. The referenced parent transcript can: while the
// gate is active, turn ids also present in that parent are replayed and
// the first turn id absent from it belongs to the child. Turn ids are
// opaque equality keys here; their UUID version and bytes have no
// chronological meaning.
type CodexForkGate struct {
	Active          bool
	ParentSessionID string
	ParentResolved  bool
	// LineagePositive marks an explicit replay-prefix signal seen in the
	// transcript itself: forked_from_id, or a copied parent session_meta
	// after subagent lineage metadata. Only a positive signal can mark a
	// session for retry; child-only subagents stay current.
	LineagePositive bool
	// ResolvedOnce latches whether the parent was ever resolved during
	// this parse. The in-parse gate resets parentResolved when the first
	// child turn opens it, so the retry verdict reads this sticky flag
	// instead.
	ResolvedOnce bool
}

// RetryReason reports the unresolved-parent retry condition captured
// during the single scan: an explicit replay parent that could not
// be read keeps the child visible but marks its data version
// for retry. Empty when the parse is current.
func (g *CodexForkGate) RetryReason() string {
	if !g.LineagePositive || g.ParentSessionID == "" {
		return ""
	}
	if g.ResolvedOnce {
		return ""
	}
	return "could not read the Codex session it was forked from (" + g.ParentSessionID + ")"
}

// ArmFromMeta records explicit lineage and activates replay filtering only
// when the referenced parent transcript was resolved. Missing parents fail
// open so an incomplete source archive cannot erase child data.
func (g *CodexForkGate) ArmFromMeta(payload gjson.Result, parentResolved bool) {
	forkedFromID := strings.TrimSpace(payload.Get("forked_from_id").Str)
	parentID := CodexSubagentParentThreadID(payload)
	if forkedFromID == "" && parentID == "" {
		return
	}
	if forkedFromID != "" {
		parentID = forkedFromID
	}
	g.ParentSessionID = parentID
	g.ParentResolved = parentResolved
	g.ResolvedOnce = g.ResolvedOnce || parentResolved
	if forkedFromID != "" {
		g.Active = parentResolved
		g.LineagePositive = true
		return
	}
	// Parent metadata alone also appears in child-only transcripts. Wait
	// for the copied parent's session_meta before suppressing anything.
}

// SuppressesSessionMeta identifies the copied parent session_meta that
// positively distinguishes a replay-prefix subagent from a child-only
// transcript. Explicit forks are already active when their copied meta
// arrives.
func (g *CodexForkGate) SuppressesSessionMeta(payload gjson.Result) bool {
	if g.Active {
		return true
	}
	parentID := payload.Get("id").Str
	if parentID == "" || parentID != g.ParentSessionID {
		return false
	}
	g.Active = g.ParentResolved
	g.LineagePositive = true
	return true
}

func CodexIsSubagent(payload gjson.Result) bool {
	return payload.Get("source.subagent").Exists() || payload.Get("thread_source").Str == "subagent"
}

func CodexSubagentParentThreadID(payload gjson.Result) string {
	parentID := strings.TrimSpace(
		payload.Get("source.subagent.thread_spawn.parent_thread_id").Str,
	)
	if parentID == "" && CodexIsSubagent(payload) {
		parentID = strings.TrimSpace(payload.Get("parent_thread_id").Str)
	}
	return parentID
}

// Suppresses reports whether the line is replayed parent history.
// Parent turn ids are opaque membership keys. Once the first turn id
// absent from the parent appears, every later line belongs to the child.
func (g *CodexForkGate) Suppresses(
	lineType string,
	payload gjson.Result,
	parentTurnIDs map[string]struct{},
) bool {
	if !g.Active {
		return false
	}
	if lineType != CodexTypeTurnContext {
		return true
	}
	tid := payload.Get("turn_id").Str
	if _, replayed := parentTurnIDs[tid]; replayed {
		return true
	}
	g.Active = false
	g.ParentResolved = false
	return false
}

const CodexCursorMaxPendingCalls = 8

// codexCursorCheckpointVersion is the wire version for the persisted
// cursor encoding. Bump when the encoding changes; decode failures fall
// back to a full parse.
// Version 13 preserves subagent identity across appends.
// Version 12 persists whether a typed skill was seen.
// Version 11 persists whether the active turn was imported.
// Version 10 persists PendingUsageRecordTotal so an incremental resume
// split between a compaction token_usage_record and its compacted line can
// still exclude the compaction's tokens from RecordTotalSinceTokenCount.
// Version 9 persists token_usage_record state: the record identity, the
// pending record awaiting its token_count mirror, and the previous
// token_count's repeat key and cumulative total, kept separate so each
// dedupe decision survives an incremental resume.
// Version 6 digests the whole token_count info object, including the
// cumulative total, instead of last_token_usage alone; a version 5 digest
// cannot recognize a repeat that straddles the resume offset.
// Version 5 stores the service-tier billing identity.
// Version 4 stores the current reasoning effort alongside the model.
// Version 3 replaces duplicate IDs with their latest occurrence, matching
// full parsing; version 2 retained the oldest unresolved occurrence.
// The fork replay gate is process-only state: it is re-armed from the
// transcript on every parse and is not part of the persisted cursor.
const codexCursorCheckpointVersion = 13

const codexCursorCheckpointMaxString = 1 << 20

type CodexPendingToolCall struct {
	ID             string
	Name           string
	MessageOrdinal int
	CallIndex      int
	PositionKnown  bool
}

// CodexCursorState is the compact state needed to make a tail parse behave as
// though the already-persisted prefix had just been scanned. It deliberately
// excludes parsed messages, raw transcript data, tool maps, and open files.
type CodexCursorState struct {
	Model                      string
	ReasoningEffort            string
	ServiceTierProviderID      string
	Cwd                        string
	AgentPath                  string
	FirstUserDigest            [sha256.Size]byte
	FirstUserSeen              bool
	ImportedTurn               bool
	IsSubagent                 bool
	SawUserTurnAfterFirst      bool
	MayReplayFirstUserPrompt   bool
	LastTokenUsageDigest       [sha256.Size]byte // previous token_count full-info key
	LastTokenUsageRecordDigest [sha256.Size]byte // last record's per-call counters
	PendingUsageRecordDigest   [sha256.Size]byte // per-call counters awaiting mirror
	LastTokenUsageSeen         bool
	LastTokenCountSeen         bool
	LastTokenCountTotalKnown   bool
	LastTokenCountTotal        int64 // previous token_count cumulative total_tokens
	RecordTotalSinceTokenCount int64 // total_tokens of records counted since then
	PendingUsageRecordTotal    int64 // per-call total_tokens of the pending record
	// PendingUsageRecordThreadTotal is the pending record's
	// thread_token_usage.total_tokens, the session total after its response.
	PendingUsageRecordThreadTotal      int64
	PendingUsageRecordThreadTotalKnown bool
	LastTokenUsageResponseID           string
	PendingUsageRecordResponseID       string
	PendingUsageRecord                 bool
	ForkGate                           CodexForkGate
	LastTaskEvent                      string
	PendingCalls                       [CodexCursorMaxPendingCalls]CodexPendingToolCall
	PendingCallCount                   uint8
	PendingCallsOverflow               bool
	TypedSkillSeen                     bool // a <skill> block was parsed
}

// flagFields lists the persisted booleans in wire bit order.
func (s *CodexCursorState) flagFields() []*bool {
	return []*bool{
		&s.FirstUserSeen,
		&s.SawUserTurnAfterFirst,
		&s.MayReplayFirstUserPrompt,
		&s.LastTokenUsageSeen,
		&s.PendingUsageRecord,
		&s.LastTokenCountSeen,
		&s.LastTokenCountTotalKnown,
		&s.PendingUsageRecordThreadTotalKnown,
		&s.ImportedTurn,
		&s.TypedSkillSeen,
		&s.IsSubagent,
	}
}

// MarshalBinary encodes the compact continuation state for persistence.
// The encoding is versioned and intentionally bounded: strings are
// length-prefixed and capped on decode, and the pending-call array is
// fixed-size.
func (s *CodexCursorState) MarshalBinary() ([]byte, error) {
	if s.PendingCallsOverflow {
		return nil, fmt.Errorf(
			"codex cursor has more than %d unresolved tool calls",
			CodexCursorMaxPendingCalls,
		)
	}
	var buf bytes.Buffer
	write := func(v any) error {
		return binary.Write(&buf, binary.LittleEndian, v)
	}
	writeStr := func(str string) error {
		if err := write(uint32(len(str))); err != nil {
			return err
		}
		_, err := buf.WriteString(str)
		return err
	}
	if err := write(uint8(codexCursorCheckpointVersion)); err != nil {
		return nil, err
	}
	for _, str := range []string{s.Model, s.ReasoningEffort, s.ServiceTierProviderID, s.Cwd, s.AgentPath} {
		if err := writeStr(str); err != nil {
			return nil, err
		}
	}
	if err := write(s.FirstUserDigest); err != nil {
		return nil, err
	}
	flags := uint16(0)
	for bit, field := range s.flagFields() {
		if *field {
			flags |= 1 << bit
		}
	}
	if err := write(flags); err != nil {
		return nil, err
	}
	if err := write(s.LastTokenUsageDigest); err != nil {
		return nil, err
	}
	if err := write(s.LastTokenUsageRecordDigest); err != nil {
		return nil, err
	}
	if err := write(s.PendingUsageRecordDigest); err != nil {
		return nil, err
	}
	if err := write(s.LastTokenCountTotal); err != nil {
		return nil, err
	}
	if err := write(s.RecordTotalSinceTokenCount); err != nil {
		return nil, err
	}
	if err := write(s.PendingUsageRecordTotal); err != nil {
		return nil, err
	}
	if err := write(s.PendingUsageRecordThreadTotal); err != nil {
		return nil, err
	}
	for _, str := range []string{s.LastTokenUsageResponseID, s.PendingUsageRecordResponseID} {
		if err := writeStr(str); err != nil {
			return nil, err
		}
	}
	if err := writeStr(s.LastTaskEvent); err != nil {
		return nil, err
	}
	if err := write(s.PendingCallCount); err != nil {
		return nil, err
	}
	for i := range s.PendingCallCount {
		pending := s.PendingCalls[i]
		if err := writeStr(pending.ID); err != nil {
			return nil, err
		}
		if err := writeStr(pending.Name); err != nil {
			return nil, err
		}
		positionKnown := uint8(0)
		if pending.PositionKnown {
			positionKnown = 1
		}
		if err := write(positionKnown); err != nil {
			return nil, err
		}
		if err := write(int64(pending.MessageOrdinal)); err != nil {
			return nil, err
		}
		if err := write(int32(pending.CallIndex)); err != nil {
			return nil, err
		}
	}
	return buf.Bytes(), nil
}

// IsCodexCursor reports whether data decodes as a current Codex cursor.
func IsCodexCursor(data []byte) bool {
	var s CodexCursorState
	return s.UnmarshalBinary(data) == nil
}

// UnmarshalBinary restores the state written by MarshalBinary. Any version,
// length, or structure mismatch returns an error so the caller falls back
// to an authoritative full parse.
func (s *CodexCursorState) UnmarshalBinary(data []byte) error {
	r := bytes.NewReader(data)
	read := func(v any) error {
		return binary.Read(r, binary.LittleEndian, v)
	}
	readStr := func() (string, error) {
		var n uint32
		if err := read(&n); err != nil {
			return "", err
		}
		if n > codexCursorCheckpointMaxString {
			return "", fmt.Errorf(
				"codex cursor string length %d exceeds bound %d",
				n, codexCursorCheckpointMaxString,
			)
		}
		b := make([]byte, n)
		if _, err := io.ReadFull(r, b); err != nil {
			return "", err
		}
		return string(b), nil
	}

	var version uint8
	if err := read(&version); err != nil {
		return err
	}
	if version != codexCursorCheckpointVersion {
		return fmt.Errorf(
			"unsupported codex cursor version %d", version,
		)
	}
	*s = CodexCursorState{}
	var err error
	if s.Model, err = readStr(); err != nil {
		return err
	}
	if s.ReasoningEffort, err = readStr(); err != nil {
		return err
	}
	if s.ServiceTierProviderID, err = readStr(); err != nil {
		return err
	}
	if s.Cwd, err = readStr(); err != nil {
		return err
	}
	if s.AgentPath, err = readStr(); err != nil {
		return err
	}
	if err := read(&s.FirstUserDigest); err != nil {
		return err
	}
	var flags uint16
	if err := read(&flags); err != nil {
		return err
	}
	for bit, field := range s.flagFields() {
		*field = flags&(1<<bit) != 0
	}
	if err := read(&s.LastTokenUsageDigest); err != nil {
		return err
	}
	if err := read(&s.LastTokenUsageRecordDigest); err != nil {
		return err
	}
	if err := read(&s.PendingUsageRecordDigest); err != nil {
		return err
	}
	if err := read(&s.LastTokenCountTotal); err != nil {
		return err
	}
	if err := read(&s.RecordTotalSinceTokenCount); err != nil {
		return err
	}
	if err := read(&s.PendingUsageRecordTotal); err != nil {
		return err
	}
	if err := read(&s.PendingUsageRecordThreadTotal); err != nil {
		return err
	}
	if s.LastTokenUsageResponseID, err = readStr(); err != nil {
		return err
	}
	if s.PendingUsageRecordResponseID, err = readStr(); err != nil {
		return err
	}
	if s.LastTaskEvent, err = readStr(); err != nil {
		return err
	}
	var count uint8
	if err := read(&count); err != nil {
		return err
	}
	if count > CodexCursorMaxPendingCalls {
		return fmt.Errorf(
			"codex cursor pending call count %d exceeds bound %d",
			count, CodexCursorMaxPendingCalls,
		)
	}
	s.PendingCallCount = count
	for i := range count {
		pending := &s.PendingCalls[i]
		if pending.ID, err = readStr(); err != nil {
			return err
		}
		if pending.Name, err = readStr(); err != nil {
			return err
		}
		var positionKnown uint8
		if err := read(&positionKnown); err != nil {
			return err
		}
		if positionKnown > 1 {
			return fmt.Errorf("invalid codex cursor position flag %d", positionKnown)
		}
		var messageOrdinal int64
		if err := read(&messageOrdinal); err != nil {
			return err
		}
		var callIndex int32
		if err := read(&callIndex); err != nil {
			return err
		}
		pending.PositionKnown = positionKnown == 1
		pending.MessageOrdinal = int(messageOrdinal)
		pending.CallIndex = int(callIndex)
	}
	if r.Len() != 0 {
		return fmt.Errorf("codex cursor trailing bytes: %d", r.Len())
	}
	return nil
}

func (s *CodexCursorState) RememberToolCall(
	id, name string, position *ParsedToolCallPosition,
) bool {
	id = strings.TrimSpace(id)
	name = strings.TrimSpace(name)
	if id == "" || name == "" {
		return false
	}
	// A repeated ID replaces the previous call in Codex's message index.
	// Preserve that latest-call rule in persisted continuation state too.
	s.ForgetToolCall(id)
	if int(s.PendingCallCount) >= len(s.PendingCalls) {
		s.PendingCallsOverflow = true
		return false
	}
	pending := CodexPendingToolCall{ID: id, Name: name}
	if position != nil {
		pending.MessageOrdinal = position.MessageOrdinal
		pending.CallIndex = position.CallIndex
		pending.PositionKnown = true
	}
	s.PendingCalls[s.PendingCallCount] = pending
	s.PendingCallCount++
	return true
}

func (s *CodexCursorState) ToolCallName(id string) (string, bool) {
	for i := range s.PendingCallCount {
		if s.PendingCalls[i].ID == id {
			return s.PendingCalls[i].Name, true
		}
	}
	return "", false
}

func (s *CodexCursorState) ToolCallPosition(
	id string,
) (*ParsedToolCallPosition, bool) {
	for i := range s.PendingCallCount {
		pending := s.PendingCalls[i]
		if pending.ID != id {
			continue
		}
		if !pending.PositionKnown {
			return nil, false
		}
		return &ParsedToolCallPosition{
			MessageOrdinal: pending.MessageOrdinal,
			CallIndex:      pending.CallIndex,
		}, true
	}
	return nil, false
}

func (s *CodexCursorState) ClearPendingCallPositions() {
	for i := range s.PendingCallCount {
		s.PendingCalls[i].PositionKnown = false
	}
}

func (s *CodexCursorState) ForgetToolCall(id string) {
	for i := range s.PendingCallCount {
		if s.PendingCalls[i].ID != id {
			continue
		}
		last := int(s.PendingCallCount) - 1
		copy(s.PendingCalls[i:last], s.PendingCalls[i+1:last+1])
		s.PendingCalls[last] = CodexPendingToolCall{}
		s.PendingCallCount--
		return
	}
}

// ObserveUserPrompt advances the first-user replay state using only a digest
// of the full normalized prompt. replay reports the one positively identified
// post-abort re-emission of the initial prompt that the caller must suppress.
func (s *CodexCursorState) ObserveUserPrompt(content string) (replay bool) {
	digest := sha256.Sum256([]byte(content))
	if !s.FirstUserSeen {
		s.FirstUserDigest = digest
		s.FirstUserSeen = true
		return false
	}
	if digest == s.FirstUserDigest &&
		!s.SawUserTurnAfterFirst &&
		s.MayReplayFirstUserPrompt {
		s.MayReplayFirstUserPrompt = false
		return true
	}
	s.SawUserTurnAfterFirst = true
	s.MayReplayFirstUserPrompt = false
	return false
}

func (s *CodexCursorState) MarkFirstUserReplayPossible() {
	if !s.FirstUserSeen || s.SawUserTurnAfterFirst {
		return
	}
	s.MayReplayFirstUserPrompt = true
}

func (s *CodexCursorState) ObserveTaskEvent(eventType string) {
	switch eventType {
	case "task_started", "task_complete", "turn_aborted":
		s.LastTaskEvent = eventType
		if eventType == "turn_aborted" {
			s.MarkFirstUserReplayPossible()
		}
	}
}

// TokenUsageDigest normalizes only the per-call counters shared by Codex's
// token_usage_record and token_count schemas. It intentionally excludes
// response IDs and cumulative totals so a token_count can mirror a record.
func TokenUsageDigest(raw string) [sha256.Size]byte {
	usage := gjson.Parse(raw)
	fields := make([]int64, 0, 6)
	for _, key := range []string{"input_tokens", "cached_input_tokens", "cache_write_input_tokens", "output_tokens", "reasoning_output_tokens", "total_tokens"} {
		fields = append(fields, usage.Get(key).Int())
	}
	encoded := fmt.Sprintf("codex-token-usage-v1:%d:%d:%d:%d:%d:%d", fields[0], fields[1], fields[2], fields[3], fields[4], fields[5])
	return sha256.Sum256([]byte(encoded))
}

func (s *CodexCursorState) expirePendingUsageRecord() {
	s.PendingUsageRecord = false
	s.PendingUsageRecordDigest = [sha256.Size]byte{}
	s.PendingUsageRecordResponseID = ""
	s.PendingUsageRecordTotal = 0
	s.PendingUsageRecordThreadTotal = 0
	s.PendingUsageRecordThreadTotalKnown = false
}

// ObserveCompacted removes an unmirrored compaction record's tokens from
// RecordTotalSinceTokenCount because foreground remote compaction advances
// thread_token_usage without advancing token_count.total_token_usage. Local
// compaction emits its token_count mirror before the compacted line, so
// PendingUsageRecord is already false there.
func (s *CodexCursorState) ObserveCompacted(compactionResponseID string) {
	if !s.PendingUsageRecord {
		return
	}
	if compactionResponseID != "" && s.PendingUsageRecordResponseID != "" && compactionResponseID != s.PendingUsageRecordResponseID {
		return
	}
	s.RecordTotalSinceTokenCount = max(0, s.RecordTotalSinceTokenCount-s.PendingUsageRecordTotal)
	s.expirePendingUsageRecord()
}

// ClearUsageDedupKeys resets record and token_count dedup keys at a fork's
// parent-to-child boundary while preserving the cumulative token_count
// baseline seeded from suppressed parent replay.
func (s *CodexCursorState) ClearUsageDedupKeys() {
	s.LastTokenUsageSeen = false
	s.LastTokenUsageRecordDigest = [sha256.Size]byte{}
	s.LastTokenUsageResponseID = ""
	s.LastTokenCountSeen = false
	s.LastTokenUsageDigest = [sha256.Size]byte{}
}

// ExpireUsageRecordAtTurn ends the pending mirror at a turn boundary. A record
// without a response ID has only its counters as identity, so that identity
// also ends with the turn; a record with a response ID keeps deduplicating.
func (s *CodexCursorState) ExpireUsageRecordAtTurn() {
	s.expirePendingUsageRecord()
	s.forgetIDlessUsageRecord()
}

func (s *CodexCursorState) forgetIDlessUsageRecord() {
	if s.LastTokenUsageSeen && s.LastTokenUsageResponseID == "" {
		s.LastTokenUsageRecordDigest = [sha256.Size]byte{}
		s.LastTokenUsageSeen = false
	}
}

// codexUsageTotalTokens returns the per-call token total from a Codex usage
// object, falling back to input_tokens + output_tokens when total_tokens is
// absent or zero.
func codexUsageTotalTokens(raw string) int64 {
	usage := gjson.Parse(raw)
	if total := usage.Get("total_tokens").Int(); total > 0 {
		return total
	}
	return usage.Get("input_tokens").Int() + usage.Get("output_tokens").Int()
}

// ObserveTokenUsageRecord applies record-level deduplication while retaining
// the record identity across its mirrored token_count event. A repeated record
// leaves all deduplication state untouched.
func (s *CodexCursorState) ObserveTokenUsageRecord(raw, responseID string, threadTotal int64, hasThreadTotal bool) bool {
	digest := TokenUsageDigest(raw)
	duplicate := s.LastTokenUsageSeen && s.LastTokenUsageRecordDigest == digest &&
		((s.LastTokenUsageResponseID != "" && s.LastTokenUsageResponseID == responseID) ||
			(s.LastTokenUsageResponseID == "" && responseID == ""))
	if duplicate {
		return true
	}
	total := codexUsageTotalTokens(raw)
	s.LastTokenUsageRecordDigest = digest
	s.LastTokenUsageResponseID = responseID
	s.LastTokenUsageSeen = true
	s.PendingUsageRecordDigest = digest
	s.PendingUsageRecordResponseID = responseID
	s.PendingUsageRecordTotal = total
	s.PendingUsageRecordThreadTotal = threadTotal
	s.PendingUsageRecordThreadTotalKnown = hasThreadTotal
	s.PendingUsageRecord = true
	s.RecordTotalSinceTokenCount += total
	return false
}

// ObserveTokenUsage dedupes token_count by its full info object, separately
// from record identity, so an unchanged repeat never consumes a record's
// pending mirror. A token_count mirrors the pending record when its per-call
// counters match and its cumulative total fits the records counted since the
// previous token_count (or, before the first token_count in this file, does
// not exceed the record's thread total). Comparing the delta from the previous
// token_count first keeps matching mirrors after foreground remote compaction,
// which advances thread_token_usage without advancing token_count's cumulative
// total, and in resumed legacy sessions whose thread total starts behind
// token_count. A larger total means it also covers this token_count's own
// response, so both count. With neither total, matching counters are a mirror.
func (s *CodexCursorState) ObserveTokenUsage(raw, dedupKey string, cumulative int64, hasCumulative bool) bool {
	digest := CodexTokenCountDigest(dedupKey)
	if s.LastTokenCountSeen && digest == s.LastTokenUsageDigest {
		return true
	}
	mirror := s.PendingUsageRecord && TokenUsageDigest(raw) == s.PendingUsageRecordDigest
	switch {
	case !mirror || !hasCumulative:
	case s.LastTokenCountTotalKnown && cumulative >= s.LastTokenCountTotal:
		// A mirror grows total_token_usage by at most the records counted
		// since the previous token_count; a separate response adds its own
		// tokens on top.
		mirror = cumulative-s.LastTokenCountTotal <= s.RecordTotalSinceTokenCount
	case s.PendingUsageRecordThreadTotalKnown:
		// Before the first token_count in this file (a fresh session, fork, or
		// revert page), the record's thread total bounds a mirror even when an
		// earlier compaction left total_token_usage behind thread_token_usage.
		mirror = cumulative <= s.PendingUsageRecordThreadTotal
	}
	s.LastTokenUsageDigest = digest
	s.LastTokenCountSeen = true
	s.LastTokenCountTotal = cumulative
	s.LastTokenCountTotalKnown = hasCumulative
	s.RecordTotalSinceTokenCount = 0
	s.expirePendingUsageRecord()
	if !mirror {
		s.forgetIDlessUsageRecord()
	}
	return mirror
}

func CodexTokenCountDigest(info string) [sha256.Size]byte {
	canonical := jsontext.Value(info).Clone()
	if err := jsonutil.Canonicalize(&canonical, jsontext.CanonicalizeRawInts(false)); err != nil {
		canonical = jsontext.Value(info)
	}
	return sha256.Sum256(canonical)
}
