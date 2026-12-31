package db

import "sync"

// FrustrationMarkerMemo reuses counts while a session's transcript is unchanged.
// Backends use transcript versions for reuse and generations when replacing
// an archive can change text without changing those versions.
type FrustrationMarkerMemo struct {
	mu         sync.Mutex
	generation uint64
	Counts     map[string]frustrationMarkerEntry
}

type frustrationMarkerEntry struct {
	Version string
	count   int
}

func (m *FrustrationMarkerMemo) Generation() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.generation
}

func (m *FrustrationMarkerMemo) Lookup(generation uint64, id, version string) (int, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	entry, ok := m.Counts[id]
	if !ok || generation != m.generation || entry.Version != version {
		return 0, false
	}
	return entry.count, true
}

func (m *FrustrationMarkerMemo) Store(generation uint64, id, version string, count int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if generation != m.generation {
		return
	}
	if m.Counts == nil {
		m.Counts = make(map[string]frustrationMarkerEntry)
	}
	m.Counts[id] = frustrationMarkerEntry{Version: version, count: count}
}

func (m *FrustrationMarkerMemo) Swap(swap func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	swap()
	m.generation++
	m.Counts = nil
}
