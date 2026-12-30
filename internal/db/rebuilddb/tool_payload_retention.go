package rebuilddb

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"go.kenn.io/agentsview/internal/db"
)

// ExpireToolPayloads maintains the archive one session per transaction. The
// caller holds the archive write lock across expiry and asset removal.
func (store *Rebuild) ExpireToolPayloads(ctx context.Context, now time.Time) (int, error) {
	cleanup, err := store.ExpiredToolImageCleanup(ctx, store.ToolPayloadCutoff(now))
	if err != nil {
		return 0, err
	}
	changed, err := store.ExpireToolPayloadRows(ctx, now)
	if cleanup != nil && changed > 0 {
		err = errors.Join(err, cleanup(ctx))
	}
	return changed, err
}

// ExpireToolPayloadRows leaves the shared asset directory alone while a
// replacement archive is being built. Only the installed archive can prune it.
func (store *Rebuild) ExpireToolPayloadRows(ctx context.Context, now time.Time) (int, error) {
	return store.expireToolPayloads(ctx, now, 128)
}

// ExpiredToolImageCleanup captures only offloaded images belonging to expired
// calls. Ingestion limits the lookup to the sessions it can replace. Run the
// cleanup after commit or archive installation, still under the write lock,
// so references in any live session protect shared images.
func (store *Rebuild) ExpiredToolImageCleanup(ctx context.Context, cutoff time.Time, sessionIDs ...string) (func(context.Context) error, error) {
	if store.DeferToolImageCleanup || cutoff.IsZero() || store.AssetsDir() == "" || store.ArchiveContent().OmitsToolContent() {
		return nil, nil
	}
	release, err := store.AcquireBulkRead(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	candidates, err := store.ExpiredToolImageFiles(ctx, cutoff, sessionIDs...)
	if err != nil || len(candidates) == 0 {
		return nil, err
	}
	return func(ctx context.Context) error {
		store.Mu.Lock()
		defer store.Mu.Unlock()
		return store.RemoveUnreferencedAssetFiles(ctx, candidates)
	}, nil
}

func (store *Rebuild) expireToolPayloads(ctx context.Context, now time.Time, pageSize int) (int, error) {
	cutoff := store.ToolPayloadCutoff(now)
	if cutoff.IsZero() {
		return 0, nil
	}
	if err := store.RequireWritable(); err != nil {
		return 0, err
	}
	if store.ArchiveContent().OmitsToolContent() {
		return 0, nil
	}
	if err := store.AlignExpiredToolCheckpoints(ctx, cutoff); err != nil {
		return 0, err
	}
	changed := 0
	after := ""
	for {
		ids, err := store.ToolPayloadExpiryPage(ctx, cutoff, after, pageSize)
		if err != nil || len(ids) == 0 {
			return changed, err
		}
		for _, id := range ids {
			updated, err := store.rewriteSessionToolContent(ctx, id, func(tx *sql.Tx) (bool, error) {
				return db.ExpireToolPayloadsTx(ctx, tx, id, cutoff)
			})
			if err != nil {
				return changed, err
			}
			if updated {
				changed++
			}
			after = id
		}
	}
}
