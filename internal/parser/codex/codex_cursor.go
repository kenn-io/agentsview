package codex

import (
	"container/list"
	"path/filepath"
	"strings"
	"sync"

	"go.kenn.io/agentsview/internal/parser"
)

const (
	codexCursorCacheMaxEntries = 256
	codexCursorCacheMaxBytes   = 2 << 20

	// Account for the map bucket, list element, pointers, string headers, and
	// allocator overhead that are not represented by the variable-length path
	// and cursor strings below. The fixed pending-call array contributes two
	// string headers, occurrence coordinates, and flags per slot. The cache is
	// intentionally an estimate rather
	// than a heap profiler, but this conservative allowance keeps its retained
	// memory bounded near the configured byte limit.
	codexCursorEntryOverheadBytes = 256 + parser.CodexCursorMaxPendingCalls*64
)

type codexCursorKey struct {
	path   string
	offset int64
	inode  uint64
	device uint64
}

type codexCursorEntry struct {
	key   codexCursorKey
	state parser.CodexCursorState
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
) (parser.CodexCursorState, bool) {
	if c == nil {
		return parser.CodexCursorState{}, false
	}
	key := newCodexCursorKey(path, offset, inode, device)

	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.entries[key]
	if !ok {
		return parser.CodexCursorState{}, false
	}
	c.recent.MoveToFront(elem)
	return elem.Value.(codexCursorEntry).state, true
}

// Put stages one exact cursor version. It returns false when the entry cannot
// fit by itself; an oversized replacement leaves any existing value intact.
func (c *codexCursorCache) Put(
	path string,
	offset int64,
	inode uint64,
	device uint64,
	state parser.CodexCursorState,
) bool {
	if c == nil || c.maxEntries <= 0 || c.maxBytes <= 0 || state.PendingCallsOverflow {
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
		if entry.state == state {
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

func cloneCodexCursorState(state parser.CodexCursorState) parser.CodexCursorState {
	state.Model = strings.Clone(state.Model)
	state.ReasoningEffort = strings.Clone(state.ReasoningEffort)
	state.ServiceTierProviderID = strings.Clone(state.ServiceTierProviderID)
	state.Cwd = strings.Clone(state.Cwd)
	state.AgentPath = strings.Clone(state.AgentPath)
	state.LastTaskEvent = strings.Clone(state.LastTaskEvent)
	state.LastTokenUsageResponseID = strings.Clone(state.LastTokenUsageResponseID)
	state.PendingUsageRecordResponseID = strings.Clone(state.PendingUsageRecordResponseID)
	for i := range state.PendingCallCount {
		state.PendingCalls[i].ID = strings.Clone(state.PendingCalls[i].ID)
		state.PendingCalls[i].Name = strings.Clone(state.PendingCalls[i].Name)
	}
	state.ForkGate.ParentSessionID = strings.Clone(
		state.ForkGate.ParentSessionID,
	)
	return state
}

func estimateCodexCursorEntryBytes(
	key codexCursorKey,
	state parser.CodexCursorState,
) int64 {
	return codexCursorEntryOverheadBytes + int64(
		len(key.path)+
			len(state.Model)+
			len(state.ReasoningEffort)+
			len(state.ServiceTierProviderID)+
			len(state.Cwd)+
			len(state.AgentPath)+
			len(state.LastTaskEvent)+
			len(state.LastTokenUsageResponseID)+
			len(state.PendingUsageRecordResponseID)+
			codexPendingCallStringBytes(state)+
			len(state.ForkGate.ParentSessionID),
	)
}

func codexPendingCallStringBytes(state parser.CodexCursorState) int {
	total := 0
	for i := range state.PendingCallCount {
		total += len(state.PendingCalls[i].ID) + len(state.PendingCalls[i].Name)
	}
	return total
}
