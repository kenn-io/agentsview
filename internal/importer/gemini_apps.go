package importer

import (
	"context"
	"errors"
	"fmt"
	"slices"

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
	diverged := refuse(RefusalDiverged, errors.New("cannot distinguish Gemini activities with the same timestamp"))
	exclusions, ok := store.(interface {
		IsSessionExcluded(context.Context, string) bool
	})
	if !ok {
		return diverged
	}

	// Positions are consecutive. A permanent deletion leaves an exclusion
	// but no prompt, so it can't establish either uniqueness or the end.
	var ids []string
	for i := 0; ; i++ {
		id := parser.GeminiAppsTakeoutID(at, i)
		session, err := store.GetSessionFull(ctx, id)
		if err != nil {
			return fmt.Errorf("checking Gemini activity: %w", err)
		}
		if session == nil {
			if exclusions.IsSessionExcluded(ctx, id) {
				return diverged
			}
			break
		}
		ids = append(ids, id)
	}
	if !slices.Contains(ids, result.Session.ID) {
		return diverged
	}
	if len(ids) > 1 {
		incoming := storedFormMessages(store, msgs)
		if len(incoming) == 0 || incoming[0].Content == "" {
			return diverged
		}
		for _, id := range ids {
			archived, err := store.GetAllMessages(ctx, id)
			if err != nil {
				return fmt.Errorf("loading Gemini activity: %w", err)
			}
			if len(archived) == 0 || archived[0].Content == "" {
				return diverged
			}
			matches := archived[0].Content == incoming[0].Content
			if matches != (id == result.Session.ID) {
				return diverged
			}
		}
	}
	_, err := replaceSyncedConversation(ctx, store, result, msgs, false)
	return err
}
