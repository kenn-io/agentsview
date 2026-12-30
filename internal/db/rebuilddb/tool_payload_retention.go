package rebuilddb

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"strings"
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
	var scope string
	args := []any{cutoff.UnixMicro()}
	if len(sessionIDs) > 0 {
		ids, err := json.Marshal(sessionIDs)
		if err != nil {
			return nil, err
		}
		scope = "r.session_id IN (SELECT value FROM json_each(?2)) AND "
		args = append(args, string(ids))
	}
	rows, err := store.Reader().QueryContext(ctx, `
		SELECT r.result_content FROM tool_calls r JOIN messages m ON m.id = r.message_id
		WHERE `+scope+`instr(r.result_content, 'asset://') > 0 AND m.timestamp IS NOT NULL
		  AND agentsview_tool_payload_expired(m.timestamp, ?1)
		UNION ALL
		SELECT r.content FROM tool_result_events r JOIN messages m
		  ON m.session_id = r.session_id AND m.ordinal = r.tool_call_message_ordinal
		WHERE `+scope+`instr(r.content, 'asset://') > 0 AND m.timestamp IS NOT NULL
		  AND agentsview_tool_payload_expired(m.timestamp, ?1)`, args...)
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
