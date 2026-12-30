package rebuilddb

import (
	"context"
	"database/sql"
	"time"

	"go.kenn.io/agentsview/internal/db"
)

// ExpireToolPayloads maintains the archive one session per transaction. The
// ordinary transcript publication path also marks each replica for refresh.
func (store *Rebuild) ExpireToolPayloads(ctx context.Context, now time.Time) (int, error) {
	return store.expireToolPayloads(ctx, now, 128)
}

func (store *Rebuild) expireToolPayloads(ctx context.Context, now time.Time, pageSize int) (int, error) {
	cutoff := store.ToolPayloadCutoff(now)
	if cutoff.IsZero() {
		return 0, nil
	}
	if err := store.RequireWritable(); err != nil {
		return 0, err
	}
	// Checkpoints predate retention and can contain a source fragment
	// even when all visible payloads have already been removed. Resume
	// re-reads the final partial block from the original source.
	store.Mu.Lock()
	_, err := store.Writer().Exec(ctx, `UPDATE parser_checkpoint_blobs
		SET hash_state = agentsview_aligned_checkpoint(hash_state)
		WHERE hash_state IS NOT NULL AND hash_state IS NOT agentsview_aligned_checkpoint(hash_state)`)
	store.Mu.Unlock()
	if err != nil {
		return 0, err
	}
	if store.ArchiveContent().OmitsToolContent() {
		return 0, nil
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
				ok, err := db.ExpireToolPayloadsTx(ctx, tx, id, cutoff)
				if err != nil || !ok {
					return false, err
				}
				return true, refreshStoredConversation(ctx, tx, id)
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
