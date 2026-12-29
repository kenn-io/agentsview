package db

import "github.com/hashicorp/golang-lru/v2/simplelru"

// BoundedLRU requires its caller to hold a lock.
type BoundedLRU[K comparable, V any] struct {
	entries *simplelru.LRU[K, lruEntry[V]]
	Bytes   int64
}

type lruEntry[V any] struct {
	value V
	bytes int64
}

func (l *BoundedLRU[K, V]) Reset() {
	l.entries = nil
	l.Bytes = 0
}

func (l *BoundedLRU[K, V]) Len() int {
	if l.entries == nil {
		return 0
	}
	return l.entries.Len()
}

func (l *BoundedLRU[K, V]) Get(key K) (V, bool) {
	var zero V
	if l.entries == nil {
		return zero, false
	}
	entry, ok := l.entries.Get(key)
	return entry.value, ok
}

func (l *BoundedLRU[K, V]) Peek(key K) (V, bool) {
	var zero V
	if l.entries == nil {
		return zero, false
	}
	entry, ok := l.entries.Peek(key)
	return entry.value, ok
}

func (l *BoundedLRU[K, V]) Keys() []K {
	if l.entries == nil {
		return nil
	}
	return l.entries.Keys()
}

func (l *BoundedLRU[K, V]) Remove(key K) {
	if l.entries == nil {
		return
	}
	if entry, ok := l.entries.Peek(key); ok {
		l.entries.Remove(key)
		l.Bytes -= entry.bytes
	}
}

func (l *BoundedLRU[K, V]) Add(key K, value V, size int64) {
	if l.entries == nil {
		entries, err := simplelru.NewLRU[K, lruEntry[V]](int(^uint(0)>>1), nil)
		if err != nil {
			panic(err)
		}
		l.entries = entries
	}
	if old, ok := l.entries.Peek(key); ok {
		l.Bytes -= old.bytes
	}
	l.entries.Add(key, lruEntry[V]{value: value, bytes: size})
	l.Bytes += size
}

func (l *BoundedLRU[K, V]) Trim(limit int64) {
	for l.Bytes > limit {
		_, entry, ok := l.entries.RemoveOldest()
		if !ok {
			return
		}
		l.Bytes -= entry.bytes
	}
}
