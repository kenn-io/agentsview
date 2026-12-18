package parser

import (
	"bytes"
	"container/list"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json/jsontext"
	"fmt"
	"io"
	"path/filepath"
	"reflect"
	"strings"
	"sync"

	"github.com/tidwall/gjson"
)

const (
	codexCursorCacheMaxEntries = 256
	codexCursorCacheMaxBytes   = 2 << 20
	codexCursorMaxPendingCalls = 1 << 20
	// codexCursorCheckpointVersion is the wire version for the persisted
	// cursor encoding. Bump when the encoding changes; decode failures fall
	// back to a full parse.
	// Version 15 uses a variable call table and a uint32 count.
	// Version 14 retains whether each pending call has received output.
	// Version 13 persists the active task ID for model provenance.
	// Version 12 persists whether the current model came from this turn.
	// Version 11 persists whether the active turn was imported.
	// Version 10 persists pendingUsageRecordTotal so an incremental resume
	// split between a compaction token_usage_record and its compacted line can
	// still exclude the compaction's tokens from recordTotalSinceTokenCount.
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
	codexCursorCheckpointVersion   = 15
	codexCursorCheckpointMaxString = 1 << 20

	// Account for the map bucket, list element, pointers, string headers, and
	// allocator overhead that are not represented by the variable-length path
	// and cursor strings below. Each retained call contributes string headers,
	// occurrence coordinates, and flags, counted with its strings. The cache is
	// intentionally an estimate rather
	// than a heap profiler, but this conservative allowance keeps its retained
	// memory bounded near the configured byte limit.
	codexCursorEntryOverheadBytes = 256
)

type codexPendingToolCall struct {
	id             string
	name           string
	messageOrdinal int
	callIndex      int
	positionKnown  bool
	answered       bool
}

// codexCursorState is the compact state needed to make a tail parse behave as
// though the already-persisted prefix had just been scanned. It deliberately
// excludes parsed messages, raw transcript data, tool maps, and open files.
type codexCursorState struct {
	model                      string
	reasoningEffort            string
	modelFromTurn              bool
	serviceTierProviderID      string
	cwd                        string
	agentPath                  string
	firstUserDigest            [sha256.Size]byte
	firstUserSeen              bool
	importedTurn               bool
	sawUserTurnAfterFirst      bool
	mayReplayFirstUserPrompt   bool
	lastTokenUsageDigest       [sha256.Size]byte // previous token_count full-info key
	lastTokenUsageRecordDigest [sha256.Size]byte // last record's per-call counters
	pendingUsageRecordDigest   [sha256.Size]byte // per-call counters awaiting mirror
	lastTokenUsageSeen         bool
	lastTokenCountSeen         bool
	lastTokenCountTotalKnown   bool
	lastTokenCountTotal        int64 // previous token_count cumulative total_tokens
	recordTotalSinceTokenCount int64 // total_tokens of records counted since then
	pendingUsageRecordTotal    int64 // per-call total_tokens of the pending record
	// pendingUsageRecordThreadTotal is the pending record's
	// thread_token_usage.total_tokens, the session total after its response.
	pendingUsageRecordThreadTotal      int64
	pendingUsageRecordThreadTotalKnown bool
	lastTokenUsageResponseID           string
	pendingUsageRecordResponseID       string
	pendingUsageRecord                 bool
	forkGate                           codexForkGate
	activeTurnID                       string
	lastTaskEvent                      string
	pendingCalls                       []codexPendingToolCall
	pendingCallCount                   uint32
	pendingCallsOverflow               bool
}

// MarshalBinary encodes the compact continuation state for persistence.
// The encoding is versioned and intentionally bounded: strings are
// length-prefixed and capped on decode, as is the retained-call count.
func (s *codexCursorState) MarshalBinary() ([]byte, error) {
	if s.pendingCallsOverflow {
		return nil, fmt.Errorf(
			"codex cursor has more than %d unresolved tool calls",
			codexCursorMaxPendingCalls,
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
	for _, str := range []string{s.model, s.reasoningEffort, s.serviceTierProviderID, s.cwd, s.agentPath} {
		if err := writeStr(str); err != nil {
			return nil, err
		}
	}
	if err := write(s.firstUserDigest); err != nil {
		return nil, err
	}
	flags := uint16(0)
	if s.firstUserSeen {
		flags |= 1 << 0
	}
	if s.sawUserTurnAfterFirst {
		flags |= 1 << 1
	}
	if s.mayReplayFirstUserPrompt {
		flags |= 1 << 2
	}
	if s.lastTokenUsageSeen {
		flags |= 1 << 3
	}
	if s.pendingUsageRecord {
		flags |= 1 << 4
	}
	if s.lastTokenCountSeen {
		flags |= 1 << 5
	}
	if s.lastTokenCountTotalKnown {
		flags |= 1 << 6
	}
	if s.pendingUsageRecordThreadTotalKnown {
		flags |= 1 << 7
	}
	if s.importedTurn {
		flags |= 1 << 8
	}
	if s.modelFromTurn {
		flags |= 1 << 9
	}
	if err := write(flags); err != nil {
		return nil, err
	}
	if err := write(s.lastTokenUsageDigest); err != nil {
		return nil, err
	}
	if err := write(s.lastTokenUsageRecordDigest); err != nil {
		return nil, err
	}
	if err := write(s.pendingUsageRecordDigest); err != nil {
		return nil, err
	}
	if err := write(s.lastTokenCountTotal); err != nil {
		return nil, err
	}
	if err := write(s.recordTotalSinceTokenCount); err != nil {
		return nil, err
	}
	if err := write(s.pendingUsageRecordTotal); err != nil {
		return nil, err
	}
	if err := write(s.pendingUsageRecordThreadTotal); err != nil {
		return nil, err
	}
	for _, str := range []string{s.lastTokenUsageResponseID, s.pendingUsageRecordResponseID} {
		if err := writeStr(str); err != nil {
			return nil, err
		}
	}
	if err := writeStr(s.lastTaskEvent); err != nil {
		return nil, err
	}
	if err := writeStr(s.activeTurnID); err != nil {
		return nil, err
	}
	if err := write(s.pendingCallCount); err != nil {
		return nil, err
	}
	for i := range s.pendingCallCount {
		pending := s.pendingCalls[i]
		if err := write(pending.answered); err != nil {
			return nil, err
		}
		if err := writeStr(pending.id); err != nil {
			return nil, err
		}
		if err := writeStr(pending.name); err != nil {
			return nil, err
		}
		positionKnown := uint8(0)
		if pending.positionKnown {
			positionKnown = 1
		}
		if err := write(positionKnown); err != nil {
			return nil, err
		}
		if err := write(int64(pending.messageOrdinal)); err != nil {
			return nil, err
		}
		if err := write(int32(pending.callIndex)); err != nil {
			return nil, err
		}
	}
	return buf.Bytes(), nil
}

// IsCodexCursor reports whether data decodes as a current Codex cursor.
func IsCodexCursor(data []byte) bool {
	var s codexCursorState
	return s.UnmarshalBinary(data) == nil
}

// UnmarshalBinary restores the state written by MarshalBinary. Any version,
// length, or structure mismatch returns an error so the caller falls back
// to an authoritative full parse.
func (s *codexCursorState) UnmarshalBinary(data []byte) error {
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
	*s = codexCursorState{}
	var err error
	if s.model, err = readStr(); err != nil {
		return err
	}
	if s.reasoningEffort, err = readStr(); err != nil {
		return err
	}
	if s.serviceTierProviderID, err = readStr(); err != nil {
		return err
	}
	if s.cwd, err = readStr(); err != nil {
		return err
	}
	if s.agentPath, err = readStr(); err != nil {
		return err
	}
	if err := read(&s.firstUserDigest); err != nil {
		return err
	}
	var flags uint16
	if err := read(&flags); err != nil {
		return err
	}
	s.firstUserSeen = flags&(1<<0) != 0
	s.sawUserTurnAfterFirst = flags&(1<<1) != 0
	s.mayReplayFirstUserPrompt = flags&(1<<2) != 0
	s.lastTokenUsageSeen = flags&(1<<3) != 0
	s.pendingUsageRecord = flags&(1<<4) != 0
	s.lastTokenCountSeen = flags&(1<<5) != 0
	s.lastTokenCountTotalKnown = flags&(1<<6) != 0
	s.pendingUsageRecordThreadTotalKnown = flags&(1<<7) != 0
	s.importedTurn = flags&(1<<8) != 0
	s.modelFromTurn = flags&(1<<9) != 0
	if err := read(&s.lastTokenUsageDigest); err != nil {
		return err
	}
	if err := read(&s.lastTokenUsageRecordDigest); err != nil {
		return err
	}
	if err := read(&s.pendingUsageRecordDigest); err != nil {
		return err
	}
	if err := read(&s.lastTokenCountTotal); err != nil {
		return err
	}
	if err := read(&s.recordTotalSinceTokenCount); err != nil {
		return err
	}
	if err := read(&s.pendingUsageRecordTotal); err != nil {
		return err
	}
	if err := read(&s.pendingUsageRecordThreadTotal); err != nil {
		return err
	}
	if s.lastTokenUsageResponseID, err = readStr(); err != nil {
		return err
	}
	if s.pendingUsageRecordResponseID, err = readStr(); err != nil {
		return err
	}
	if s.lastTaskEvent, err = readStr(); err != nil {
		return err
	}
	if s.activeTurnID, err = readStr(); err != nil {
		return err
	}
	s.pendingCalls, err = readCodexCallTable(r)
	if err != nil {
		return err
	}
	s.pendingCallCount = uint32(len(s.pendingCalls))
	for i := range s.pendingCalls {
		pending := &s.pendingCalls[i]
		if err := read(&pending.answered); err != nil {
			return err
		}
		if pending.id, err = readStr(); err != nil {
			return err
		}
		if pending.name, err = readStr(); err != nil {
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
		pending.positionKnown = positionKnown == 1
		pending.messageOrdinal = int(messageOrdinal)
		pending.callIndex = int(callIndex)
	}
	if r.Len() != 0 {
		return fmt.Errorf("codex cursor trailing bytes: %d", r.Len())
	}
	return nil
}

func (s *codexCursorState) rememberToolCall(
	id, name string, position *ParsedToolCallPosition,
) bool {
	id = strings.TrimSpace(id)
	name = strings.TrimSpace(name)
	if id == "" || name == "" {
		return false
	}
	// A repeated ID replaces the previous call in Codex's message index.
	// Preserve that latest-call rule in persisted continuation state too.
	s.forgetToolCall(id)
	if int(s.pendingCallCount) >= codexCursorMaxPendingCalls {
		s.pendingCallsOverflow = true
		return false
	}
	pending := codexPendingToolCall{id: id, name: name}
	if position != nil {
		pending.messageOrdinal = position.MessageOrdinal
		pending.callIndex = position.CallIndex
		pending.positionKnown = true
	}
	s.pendingCalls = append(s.pendingCalls, pending)
	s.pendingCallCount++
	return true
}

func (s *codexCursorState) toolCallName(id string) (string, bool) {
	for i := range s.pendingCallCount {
		if s.pendingCalls[i].id == id {
			return s.pendingCalls[i].name, true
		}
	}
	return "", false
}

func (s *codexCursorState) toolCallPosition(
	id string,
) (*ParsedToolCallPosition, bool) {
	for i := range s.pendingCallCount {
		pending := s.pendingCalls[i]
		if pending.id != id {
			continue
		}
		if !pending.positionKnown {
			return nil, false
		}
		return &ParsedToolCallPosition{
			MessageOrdinal: pending.messageOrdinal,
			CallIndex:      pending.callIndex,
		}, true
	}
	return nil, false
}

func (s *codexCursorState) clearPendingCallPositions() {
	for i := range s.pendingCallCount {
		s.pendingCalls[i].positionKnown = false
	}
}

func (s *codexCursorState) forgetToolCall(id string) {
	for i := range s.pendingCallCount {
		if s.pendingCalls[i].id != id {
			continue
		}
		last := int(s.pendingCallCount) - 1
		copy(s.pendingCalls[i:last], s.pendingCalls[i+1:last+1])
		s.pendingCalls[last] = codexPendingToolCall{}
		s.pendingCalls = s.pendingCalls[:last]
		s.pendingCallCount--
		return
	}
}

// observeUserPrompt advances the first-user replay state using only a digest
// of the full normalized prompt. replay reports the one positively identified
// post-abort re-emission of the initial prompt that the caller must suppress.
func (s *codexCursorState) observeUserPrompt(content string) (replay bool) {
	digest := sha256.Sum256([]byte(content))
	if !s.firstUserSeen {
		s.firstUserDigest = digest
		s.firstUserSeen = true
		return false
	}
	if digest == s.firstUserDigest &&
		!s.sawUserTurnAfterFirst &&
		s.mayReplayFirstUserPrompt {
		s.mayReplayFirstUserPrompt = false
		return true
	}
	s.sawUserTurnAfterFirst = true
	s.mayReplayFirstUserPrompt = false
	return false
}

func (s *codexCursorState) markFirstUserReplayPossible() {
	if !s.firstUserSeen || s.sawUserTurnAfterFirst {
		return
	}
	s.mayReplayFirstUserPrompt = true
}

func (s *codexCursorState) observeTaskEvent(eventType string) {
	switch eventType {
	case "task_started", "task_complete", "turn_aborted":
		s.lastTaskEvent = eventType
		s.modelFromTurn = false
		s.activeTurnID = ""
		if eventType == "turn_aborted" {
			s.markFirstUserReplayPossible()
		}
	}
}

// tokenUsageDigest normalizes only the per-call counters shared by Codex's
// token_usage_record and token_count schemas. It intentionally excludes
// response IDs and cumulative totals so a token_count can mirror a record.
func tokenUsageDigest(raw string) [sha256.Size]byte {
	usage := gjson.Parse(raw)
	fields := make([]int64, 0, 6)
	for _, key := range []string{"input_tokens", "cached_input_tokens", "cache_write_input_tokens", "output_tokens", "reasoning_output_tokens", "total_tokens"} {
		fields = append(fields, usage.Get(key).Int())
	}
	encoded := fmt.Sprintf("codex-token-usage-v1:%d:%d:%d:%d:%d:%d", fields[0], fields[1], fields[2], fields[3], fields[4], fields[5])
	return sha256.Sum256([]byte(encoded))
}

func (s *codexCursorState) expirePendingUsageRecord() {
	s.pendingUsageRecord = false
	s.pendingUsageRecordDigest = [sha256.Size]byte{}
	s.pendingUsageRecordResponseID = ""
	s.pendingUsageRecordTotal = 0
	s.pendingUsageRecordThreadTotal = 0
	s.pendingUsageRecordThreadTotalKnown = false
}

// observeCompacted removes an unmirrored compaction record's tokens from
// recordTotalSinceTokenCount because foreground remote compaction advances
// thread_token_usage without advancing token_count.total_token_usage. Local
// compaction emits its token_count mirror before the compacted line, so
// pendingUsageRecord is already false there.
func (s *codexCursorState) observeCompacted(compactionResponseID string) {
	if !s.pendingUsageRecord {
		return
	}
	if compactionResponseID != "" && s.pendingUsageRecordResponseID != "" && compactionResponseID != s.pendingUsageRecordResponseID {
		return
	}
	s.recordTotalSinceTokenCount = max(0, s.recordTotalSinceTokenCount-s.pendingUsageRecordTotal)
	s.expirePendingUsageRecord()
}

// clearUsageDedupKeys resets record and token_count dedup keys at a fork's
// parent-to-child boundary while preserving the cumulative token_count
// baseline seeded from suppressed parent replay.
func (s *codexCursorState) clearUsageDedupKeys() {
	s.lastTokenUsageSeen = false
	s.lastTokenUsageRecordDigest = [sha256.Size]byte{}
	s.lastTokenUsageResponseID = ""
	s.lastTokenCountSeen = false
	s.lastTokenUsageDigest = [sha256.Size]byte{}
}

// expireUsageRecordAtTurn ends the pending mirror at a turn boundary. A record
// without a response ID has only its counters as identity, so that identity
// also ends with the turn; a record with a response ID keeps deduplicating.
func (s *codexCursorState) expireUsageRecordAtTurn() {
	s.expirePendingUsageRecord()
	s.forgetIDlessUsageRecord()
}

func (s *codexCursorState) forgetIDlessUsageRecord() {
	if s.lastTokenUsageSeen && s.lastTokenUsageResponseID == "" {
		s.lastTokenUsageRecordDigest = [sha256.Size]byte{}
		s.lastTokenUsageSeen = false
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

// observeTokenUsageRecord applies record-level deduplication while retaining
// the record identity across its mirrored token_count event. A repeated record
// leaves all deduplication state untouched.
func (s *codexCursorState) observeTokenUsageRecord(raw, responseID string, threadTotal int64, hasThreadTotal bool) bool {
	digest := tokenUsageDigest(raw)
	duplicate := s.lastTokenUsageSeen && s.lastTokenUsageRecordDigest == digest &&
		((s.lastTokenUsageResponseID != "" && s.lastTokenUsageResponseID == responseID) ||
			(s.lastTokenUsageResponseID == "" && responseID == ""))
	if duplicate {
		return true
	}
	total := codexUsageTotalTokens(raw)
	s.lastTokenUsageRecordDigest = digest
	s.lastTokenUsageResponseID = responseID
	s.lastTokenUsageSeen = true
	s.pendingUsageRecordDigest = digest
	s.pendingUsageRecordResponseID = responseID
	s.pendingUsageRecordTotal = total
	s.pendingUsageRecordThreadTotal = threadTotal
	s.pendingUsageRecordThreadTotalKnown = hasThreadTotal
	s.pendingUsageRecord = true
	s.recordTotalSinceTokenCount += total
	return false
}

// observeTokenUsage dedupes token_count by its full info object, separately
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
func (s *codexCursorState) observeTokenUsage(raw, dedupKey string, cumulative int64, hasCumulative bool) bool {
	canonical := jsontext.Value(dedupKey).Clone()
	if err := canonical.Canonicalize(jsontext.CanonicalizeRawInts(false)); err != nil {
		canonical = jsontext.Value(dedupKey)
	}
	digest := sha256.Sum256(canonical)
	if s.lastTokenCountSeen && digest == s.lastTokenUsageDigest {
		return true
	}
	mirror := s.pendingUsageRecord && tokenUsageDigest(raw) == s.pendingUsageRecordDigest
	switch {
	case !mirror || !hasCumulative:
	case s.lastTokenCountTotalKnown && cumulative >= s.lastTokenCountTotal:
		// A mirror grows total_token_usage by at most the records counted
		// since the previous token_count; a separate response adds its own
		// tokens on top.
		mirror = cumulative-s.lastTokenCountTotal <= s.recordTotalSinceTokenCount
	case s.pendingUsageRecordThreadTotalKnown:
		// Before the first token_count in this file (a fresh session, fork, or
		// revert page), the record's thread total bounds a mirror even when an
		// earlier compaction left total_token_usage behind thread_token_usage.
		mirror = cumulative <= s.pendingUsageRecordThreadTotal
	}
	s.lastTokenUsageDigest = digest
	s.lastTokenCountSeen = true
	s.lastTokenCountTotal = cumulative
	s.lastTokenCountTotalKnown = hasCumulative
	s.recordTotalSinceTokenCount = 0
	s.expirePendingUsageRecord()
	if !mirror {
		s.forgetIDlessUsageRecord()
	}
	return mirror
}

type codexCursorKey struct {
	path   string
	offset int64
	inode  uint64
	device uint64
}

type codexCursorEntry struct {
	key   codexCursorKey
	state codexCursorState
	bytes int64
}

// codexCursorCache is a concurrency-safe LRU keyed by an exact physical-file
// version and safe resume offset. Multiple offsets for the same file coexist;
// the caller's persisted offset decides which version is eligible.
type codexCursorCache struct {
	mu         sync.Mutex
	maxEntries int
	maxBytes   int64
	totalBytes int64
	entries    map[codexCursorKey]*list.Element
	recent     *list.List
}

func newCodexCursorCache(maxEntries int, maxBytes int64) *codexCursorCache {
	return &codexCursorCache{
		maxEntries: maxEntries,
		maxBytes:   maxBytes,
		entries:    make(map[codexCursorKey]*list.Element),
		recent:     list.New(),
	}
}

func newProductionCodexCursorCache() *codexCursorCache {
	return newCodexCursorCache(
		codexCursorCacheMaxEntries,
		codexCursorCacheMaxBytes,
	)
}

func (c *codexCursorCache) Get(
	path string,
	offset int64,
	inode uint64,
	device uint64,
) (codexCursorState, bool) {
	if c == nil {
		return codexCursorState{}, false
	}
	key := newCodexCursorKey(path, offset, inode, device)

	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.entries[key]
	if !ok {
		return codexCursorState{}, false
	}
	c.recent.MoveToFront(elem)
	return cloneCodexCursorState(elem.Value.(codexCursorEntry).state), true
}

// Put stages one exact cursor version. It returns false when the entry cannot
// fit by itself; an oversized replacement leaves any existing value intact.
func (c *codexCursorCache) Put(
	path string,
	offset int64,
	inode uint64,
	device uint64,
	state codexCursorState,
) bool {
	if c == nil || c.maxEntries <= 0 || c.maxBytes <= 0 || state.pendingCallsOverflow {
		return false
	}
	key := codexCursorKey{
		path:   filepath.Clean(path),
		offset: offset,
		inode:  inode,
		device: device,
	}
	entryBytes := estimateCodexCursorEntryBytes(key, state)
	if entryBytes > c.maxBytes {
		return false
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.entries[key]; ok {
		entry := elem.Value.(codexCursorEntry)
		if reflect.DeepEqual(entry.state, state) {
			c.recent.MoveToFront(elem)
			return true
		}
		state = cloneCodexCursorState(state)
		c.totalBytes -= entry.bytes
		entry.state = state
		entry.bytes = entryBytes
		elem.Value = entry
		c.totalBytes += entryBytes
		c.recent.MoveToFront(elem)
		c.evictLocked()
		return true
	}

	key.path = strings.Clone(key.path)
	state = cloneCodexCursorState(state)
	entry := codexCursorEntry{key: key, state: state, bytes: entryBytes}
	elem := c.recent.PushFront(entry)
	c.entries[key] = elem
	c.totalBytes += entryBytes
	c.evictLocked()
	return true
}

func (c *codexCursorCache) evictLocked() {
	for len(c.entries) > c.maxEntries || c.totalBytes > c.maxBytes {
		elem := c.recent.Back()
		if elem == nil {
			return
		}
		entry := elem.Value.(codexCursorEntry)
		delete(c.entries, entry.key)
		c.totalBytes -= entry.bytes
		c.recent.Remove(elem)
	}
}

func newCodexCursorKey(
	path string,
	offset int64,
	inode uint64,
	device uint64,
) codexCursorKey {
	return codexCursorKey{
		path:   strings.Clone(filepath.Clean(path)),
		offset: offset,
		inode:  inode,
		device: device,
	}
}

func cloneCodexCursorState(state codexCursorState) codexCursorState {
	state.pendingCalls = append([]codexPendingToolCall(nil), state.pendingCalls...)
	state.model = strings.Clone(state.model)
	state.reasoningEffort = strings.Clone(state.reasoningEffort)
	state.serviceTierProviderID = strings.Clone(state.serviceTierProviderID)
	state.cwd = strings.Clone(state.cwd)
	state.agentPath = strings.Clone(state.agentPath)
	state.lastTaskEvent = strings.Clone(state.lastTaskEvent)
	state.activeTurnID = strings.Clone(state.activeTurnID)
	state.lastTokenUsageResponseID = strings.Clone(state.lastTokenUsageResponseID)
	state.pendingUsageRecordResponseID = strings.Clone(state.pendingUsageRecordResponseID)
	for i := range state.pendingCallCount {
		state.pendingCalls[i].id = strings.Clone(state.pendingCalls[i].id)
		state.pendingCalls[i].name = strings.Clone(state.pendingCalls[i].name)
	}
	state.forkGate.parentSessionID = strings.Clone(
		state.forkGate.parentSessionID,
	)
	return state
}

func estimateCodexCursorEntryBytes(
	key codexCursorKey,
	state codexCursorState,
) int64 {
	return codexCursorEntryOverheadBytes + int64(
		len(key.path)+
			len(state.model)+
			len(state.reasoningEffort)+
			len(state.serviceTierProviderID)+
			len(state.cwd)+
			len(state.agentPath)+
			len(state.lastTaskEvent)+
			len(state.activeTurnID)+
			len(state.lastTokenUsageResponseID)+
			len(state.pendingUsageRecordResponseID)+
			codexPendingCallStringBytes(state)+
			len(state.forkGate.parentSessionID),
	)
}

func codexPendingCallStringBytes(state codexCursorState) int {
	total := 0
	for i := range state.pendingCallCount {
		total += 64 + len(state.pendingCalls[i].id) + len(state.pendingCalls[i].name)
	}
	return total
}

// readCodexCallTable bounds the variable-sized allocation by the wire payload.
func readCodexCallTable(r *bytes.Reader) ([]codexPendingToolCall, error) {
	var count uint32
	if err := binary.Read(r, binary.LittleEndian, &count); err != nil {
		return nil, err
	}
	// Each entry has at least 22 bytes of flags, lengths, and coordinates.
	if count > codexCursorMaxPendingCalls || uint64(count)*22 > uint64(r.Len()) {
		return nil, fmt.Errorf("codex cursor pending call count %d exceeds payload or bound %d", count, codexCursorMaxPendingCalls)
	}
	if count == 0 {
		return nil, nil
	}
	return make([]codexPendingToolCall, count), nil
}
