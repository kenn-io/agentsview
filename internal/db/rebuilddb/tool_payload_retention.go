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
	cutoff := store.ToolPayloadCutoff(now)
	if cutoff.IsZero() {
		return 0, nil
	}
	if err := store.RequireWritable(); err != nil {
		return 0, err
	}
	changed := 0
	after := ""
	for {
		ids, err := store.ToolPayloadExpiryPage(ctx, cutoff, after)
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
