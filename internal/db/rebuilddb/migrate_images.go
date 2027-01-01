package rebuilddb

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"

	"go.kenn.io/agentsview/internal/db"
)

// PreviewMigrateToolImages reports the inline image payloads that would be
// moved without writing any file or changing any row.
func (store *Rebuild) PreviewMigrateToolImages(
	ctx context.Context, filter StripImagesFilter,
) (StripImagesReport, error) {
	return store.scanToolImages(ctx, filter, countMigratable, false, nil)
}

// MigrateToolImages moves retained inline tool-result image payloads into the
// asset store. put is called once per payload with the decoded bytes; it must
// write the file and return the asset:// reference. The caller owns the archive
// write lock before invoking this method.
func (store *Rebuild) MigrateToolImages(
	ctx context.Context, filter StripImagesFilter, put db.ImagePutFunc,
) (StripImagesReport, error) {
	if err := store.RequireWritable(); err != nil {
		return StripImagesReport{}, err
	}
	return store.scanToolImages(ctx, filter, countMigratable, false, func(
		ctx context.Context, session stripImageSession,
	) (bool, error) {
		changed, err := store.migrateStoredToolResultRows(ctx, session.id, put)
		if err != nil {
			return false, fmt.Errorf(
				"migrating tool results for %s: %w", session.id, err,
			)
		}
		return changed, nil
	})
}

// migrateStoredToolResultRows rewrites one session's content columns through
// MigrateToolResultImages, writing asset files before any UPDATE commits.
func (store *Rebuild) migrateStoredToolResultRows(
	ctx context.Context, sessionID string, put db.ImagePutFunc,
) (bool, error) {
	return store.rewriteStoredToolResultRows(ctx, sessionID, func(content string) (string, error) {
		return db.MigrateToolResultImages(content, put)
	}, false)
}

// countMigratable scans content for migratable inline image blocks and
// accumulates their byte counts into stats. It handles both array and
// labeled/anonymous summary forms.
func countMigratable(content string) db.ToolImageStats {
	var stats db.ToolImageStats
	// Try direct JSON array.
	var blocks []jsontext.Value
	if err := json.Unmarshal([]byte(content), &blocks, jsontext.AllowInvalidUTF8(true)); err == nil && blocks != nil {
		countMigratableBlocks(blocks, &stats)
		return stats
	}
	// Labeled/anonymous summary: count through the same scanner the rewrite
	// uses, so the preview cannot see a different set of sections.
	db.ScanSummarySections(content, func(_, _ int, raw jsontext.Value) {
		var sectionBlocks []jsontext.Value
		if err := json.Unmarshal(raw, &sectionBlocks, jsontext.AllowInvalidUTF8(true)); err == nil {
			countMigratableBlocks(sectionBlocks, &stats)
		}
	})
	return stats
}

func countMigratableBlocks(blocks []jsontext.Value, stats *db.ToolImageStats) {
	for _, raw := range blocks {
		if !db.IsMigratableToolImageBlock(raw) {
			continue
		}
		var block db.ToolImageBlock
		if err := json.Unmarshal(raw, &block, json.MatchCaseInsensitiveNames(true), jsontext.AllowInvalidUTF8(true)); err != nil {
			continue
		}
		_, decoded, stored, ok := db.DecodeInlineImageURL(block.ImageURL)
		if !ok {
			continue
		}
		stats.Payloads++
		stats.StoredBytes += stored
		stats.DecodedBytes += decoded
	}
}
