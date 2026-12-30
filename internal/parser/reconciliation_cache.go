package parser

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
)

type reconciliationCache struct {
	index  *DiscoveryDiskMap
	onces  sync.Map
	writes atomic.Int64
}

type reconciliationOnceCell struct {
	once sync.Once
	err  error
}

type reconciliationCacheContextKey struct{}

// WithReconciliationCache attaches one disk-backed cache whose lifetime is the
// complete reconciliation, including all spool pages and parse workers.
func WithReconciliationCache(
	ctx context.Context,
) (context.Context, func() error, error) {
	index, err := NewDiscoveryDiskMapForContext(ctx)
	if err != nil {
		return ctx, nil, err
	}
	cache := &reconciliationCache{index: index}
	return context.WithValue(ctx, reconciliationCacheContextKey{}, cache), index.Close, nil
}

// ResetReconciliationCache discards discovery data after live work changes it.
// Call only after the reconciliation workers have drained.
func ResetReconciliationCache(ctx context.Context) {
	cache, _ := ctx.Value(reconciliationCacheContextKey{}).(*reconciliationCache)
	if cache == nil {
		return
	}
	_, err := cache.index.db.ExecContext(ctx, `DELETE FROM entries`)
	if err != nil {
		// Do not serve stale entries if clearing the index fails.
		cache.index.queryError = err
	}
	cache.onces.Clear()
}

// ReconciliationCacheWrites reports how many writes the reconciliation cache
// has received, or 0 when ctx has none. ResetReconciliationCache does not
// reset the count.
func ReconciliationCacheWrites(ctx context.Context) int64 {
	cache, _ := ctx.Value(reconciliationCacheContextKey{}).(*reconciliationCache)
	if cache == nil {
		return 0
	}
	return cache.writes.Load()
}

func ReconciliationCachePut(ctx context.Context, key, value string) error {
	cache, _ := ctx.Value(reconciliationCacheContextKey{}).(*reconciliationCache)
	if cache == nil {
		return nil
	}
	cache.writes.Add(1)
	return cache.index.Put(ctx, key, value, true)
}

func ReconciliationCacheAvailable(ctx context.Context) bool {
	cache, _ := ctx.Value(reconciliationCacheContextKey{}).(*reconciliationCache)
	return cache != nil
}

func ReconciliationCacheGet(ctx context.Context, key string) (string, bool, error) {
	cache, _ := ctx.Value(reconciliationCacheContextKey{}).(*reconciliationCache)
	if cache == nil {
		return "", false, nil
	}
	return cache.index.Get(ctx, key)
}

// ReconciliationCacheOnce runs fn at most once per key for the lifetime of
// the reconciliation's cache, serializing concurrent callers so parallel
// fingerprint workers do not repeat one shared seeding pass. Every caller of
// the same key observes fn's error. Without a cache in ctx, fn runs directly.
func ReconciliationCacheOnce(
	ctx context.Context, key string, fn func() error,
) error {
	cache, _ := ctx.Value(reconciliationCacheContextKey{}).(*reconciliationCache)
	if cache == nil {
		return fn()
	}
	cell, _ := cache.onces.LoadOrStore(key, &reconciliationOnceCell{})
	entry := cell.(*reconciliationOnceCell)
	entry.once.Do(func() { entry.err = fn() })
	return entry.err
}

func ReconciliationCacheAppend(ctx context.Context, key, value string) error {
	cache, _ := ctx.Value(reconciliationCacheContextKey{}).(*reconciliationCache)
	if cache == nil {
		return nil
	}
	cache.writes.Add(1)
	return cache.index.append(ctx, key, value)
}

func ReconciliationCacheAddInt(ctx context.Context, key string) (int, error) {
	cache, _ := ctx.Value(reconciliationCacheContextKey{}).(*reconciliationCache)
	if cache == nil {
		return 0, errors.New("reconciliation cache unavailable")
	}
	cache.writes.Add(1)
	var next int
	err := cache.index.db.QueryRowContext(ctx, `
		INSERT INTO entries (key, ordinal, value) VALUES (?, 0, '1')
		ON CONFLICT(key, ordinal) DO UPDATE
		SET value = CAST(value AS INTEGER) + 1
		RETURNING CAST(value AS INTEGER)
	`, key).Scan(&next)
	return next - 1, err
}
