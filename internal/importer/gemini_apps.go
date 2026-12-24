package importer

import (
	"context"
	"errors"
	"fmt"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

// ImportGeminiApps reads a Google Takeout Gemini Apps HTML export and upserts
// each Prompted activity through the shared import persistence path.
func ImportGeminiApps(
	ctx context.Context,
	store db.Store,
	root string,
	cb *ImportCallbacks,
	machine ...string,
) (stats ImportStats, retErr error) {
	fts := newLazyFTS(ctx, store, cb.indexing)
	defer func() {
		if err := fts.restore(ctx); err != nil {
			retErr = errors.Join(retErr, err)
		}
	}()

	provider, ok := parser.NewProvider(
		parser.AgentGeminiApps, parser.ProviderConfig{},
	)
	if !ok {
		return stats, errors.New("gemini apps provider unavailable")
	}
	exporter, ok := provider.(parser.GeminiAppsExportParser)
	if !ok {
		return stats, errors.New("gemini apps provider does not support exports")
	}

	parseSummary, err := exporter.ParseGeminiAppsExport(
		root,
		func(result parser.ParseResult) error {
			if err := ctx.Err(); err != nil {
				return err
			}

			result.Session.Machine = resolvedImportMachine(
				result.Session.Machine, machine,
			)
			status, err := upsertConversation(ctx, store, result, fts, claudeAIMessages, sameMessages)
			stats.record(result.Session.ID, status, err)
			cb.progress(stats)
			return nil
		},
	)
	stats.Skipped += parseSummary.Skipped
	stats.Errors += parseSummary.Errors
	retErr = err
	return
}

// Takeout assigns IDs by position within a timestamp. Even identical
// prompts can have different answers, so a change at a shared timestamp
// could overwrite a different activity after a deletion or reorder.
func replaceGeminiAppsActivity(ctx context.Context, store db.Store, result parser.ParseResult, msgs []db.Message) error {
	at := result.Session.StartedAt
	if result.Session.ID == parser.GeminiAppsTakeoutID(at, 0) {
		secondID := parser.GeminiAppsTakeoutID(at, 1)
		second, err := store.GetSessionFull(ctx, secondID)
		if err != nil {
			return fmt.Errorf("checking for a second Gemini activity: %w", err)
		}
		// A permanent deletion leaves only the exclusion behind.
		exclusions, ok := store.(interface {
			IsSessionExcluded(context.Context, string) bool
		})
		if second == nil && ok && !exclusions.IsSessionExcluded(ctx, secondID) {
			_, err = replaceSyncedConversation(ctx, store, result, msgs, false)
			return err
		}
	}
	return refuse(RefusalDiverged, errors.New("cannot distinguish Gemini activities with the same timestamp"))
}
