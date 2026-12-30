package rebuilddb

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db"
)

// ExpireToolPayloads maintains the archive one session per transaction. The
// caller holds the archive write lock across expiry and asset removal.
func (store *Rebuild) ExpireToolPayloads(ctx context.Context, now time.Time) (int, error) {
	cleanup, err := store.ExpiredToolImageCleanup(ctx, now)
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
// calls. Run the returned cleanup after committing the sweep or installing the
// replacement, still under the archive write lock. Recheck every reference
// against the live archive, including prompts and calls in other sessions.
func (store *Rebuild) ExpiredToolImageCleanup(ctx context.Context, now time.Time) (func(context.Context) error, error) {
	cutoff := store.ToolPayloadCutoff(now)
	if cutoff.IsZero() || store.AssetsDir() == "" || store.ArchiveContent().OmitsToolContent() {
		return nil, nil
	}
	release, err := store.AcquireBulkRead(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	rows, err := store.Reader().QueryContext(ctx, `
		SELECT tc.result_content FROM tool_calls tc JOIN messages m ON m.id = tc.message_id
		WHERE instr(tc.result_content, 'asset://') > 0 AND m.timestamp IS NOT NULL
		  AND agentsview_tool_payload_expired(m.timestamp, ?1)
		UNION ALL
		SELECT ev.content FROM tool_result_events ev JOIN messages m
		  ON m.session_id = ev.session_id AND m.ordinal = ev.tool_call_message_ordinal
		WHERE instr(ev.content, 'asset://') > 0 AND m.timestamp IS NOT NULL
		  AND agentsview_tool_payload_expired(m.timestamp, ?1)`, cutoff.UnixMicro())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	candidates := make(map[string]bool)
	for rows.Next() {
		var content string
		if err := rows.Scan(&content); err != nil {
			return nil, err
		}
		if err := walkAssetReferences(nil, content, true, func(ref string) error {
			if _, _, valid := db.AssetImageDigest(ref); valid {
				candidates[strings.TrimPrefix(ref, "asset://")] = true
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}
	if err := rows.Err(); err != nil || len(candidates) == 0 {
		return nil, err
	}
	return func(ctx context.Context) error {
		store.Mu.Lock()
		defer store.Mu.Unlock()
		return store.removeUnreferencedAssetFiles(ctx, candidates)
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
