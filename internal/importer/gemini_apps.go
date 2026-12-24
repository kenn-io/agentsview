package importer

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"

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
			// Deleting a same-second activity can shift another prompt into its ID.
			id := result.Session.ID
			archived, err := store.GetAllMessages(ctx, id)
			if err != nil {
				err = fmt.Errorf("loading Gemini activity: %w", err)
			} else if len(archived) > 0 && len(result.Messages) > 0 {
				incoming := storedFormMessages(store, claudeAIMessages(id, result.Messages))
				// The table renderer marks blank leading cells with a zero-width space.
				isSpace := func(r rune) bool { return unicode.IsSpace(r) || r == '\u200b' }
				if len(incoming) > 0 && !slices.Equal(strings.FieldsFunc(archived[0].Content, isSpace), strings.FieldsFunc(incoming[0].Content, isSpace)) {
					err = refuse(RefusalDiverged, errors.New("Gemini activity prompt changed"))
				}
			}
			var status importStatus
			if err == nil {
				status, err = upsertConversation(ctx, store, result, fts, claudeAIMessages, sameMessages)
			}
			stats.record(id, status, err)
			cb.progress(stats)
			return nil
		},
	)
	stats.Skipped += parseSummary.Skipped
	stats.Errors += parseSummary.Errors
	retErr = err
	return
}
