package importer

import (
	"context"
	"errors"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/timeutil"
)

// ImportGeminiApps reads a Google Takeout Gemini Apps HTML export and upserts
// each Prompted activity through the shared import persistence path.
func ImportGeminiApps(
	ctx context.Context,
	store db.Store,
	root string,
	cb *ImportCallbacks,
	machine ...string,
) (ImportStats, error) {
	return importGeminiApps(ctx, store, root, timeutil.LocalLocation(), cb, machine...)
}

// importGeminiApps is ImportGeminiApps reading timestamp zone abbreviations
// against zone.
func importGeminiApps(ctx context.Context, store db.Store, root string, zone *time.Location, cb *ImportCallbacks, machine ...string) (stats ImportStats, retErr error) {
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
		root, zone,
		func(result parser.ParseResult) error {
			if err := ctx.Err(); err != nil {
				return err
			}

			result.Session.Machine = resolvedImportMachine(
				result.Session.Machine, machine,
			)
			status, err := upsertConversation(
				ctx, store, result, fts, claudeAIMessages, sameMessages,
			)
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
