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
			status, err := upsertGeminiAppsActivity(ctx, store, result, fts)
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

// upsertGeminiAppsActivity writes one Takeout activity unless the archive
// already holds a different activity under its ID. Activity IDs come from the
// timestamp and the record's rank among records sharing it, so after one of
// two same-second activities is deleted upstream, the survivor takes the
// deleted one's ID. Takeout never changes an activity's prompt, so an archived
// session whose prompt differs is a different activity and is kept.
func upsertGeminiAppsActivity(
	ctx context.Context,
	store db.Store,
	result parser.ParseResult,
	fts *lazyFTS,
) (importStatus, error) {
	archived, err := store.GetAllMessages(ctx, result.Session.ID)
	if err != nil {
		return importNew, fmt.Errorf("loading existing messages: %w", err)
	}
	incoming := storedFormMessages(
		store, claudeAIMessages(result.Session.ID, result.Messages),
	)
	if len(archived) > 0 && len(incoming) > 0 &&
		archived[0].Content != incoming[0].Content {
		return importNew, refuse(RefusalDiverged, errors.New(
			"archived session holds a different activity with the same timestamp",
		))
	}
	return upsertConversation(
		ctx, store, result, fts, claudeAIMessages, sameMessages,
	)
}
