package importer

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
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

	// Keep occurrences contiguous: checkGeminiActivity stops at the first missing ID.
	failed := make(map[time.Time]error)
	parseSummary, err := exporter.ParseGeminiAppsExport(
		root,
		func(result parser.ParseResult) error {
			if err := ctx.Err(); err != nil {
				return err
			}

			result.Session.Machine = resolvedImportMachine(
				result.Session.Machine, machine,
			)
			timestamp := result.Session.StartedAt.UTC()
			err := failed[timestamp]
			if err == nil {
				err = checkGeminiActivity(ctx, store, result)
			}
			var status importStatus
			if err == nil {
				status, err = upsertConversation(ctx, store, result, fts, claudeAIMessages, sameMessages)
			}
			if err != nil && refusalReason(err) == RefusalTransient {
				failed[timestamp] = err
			}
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

// Deleting a same-second activity can shift another activity into its ID.
func checkGeminiActivity(ctx context.Context, store db.Store, result parser.ParseResult) error {
	id := result.Session.ID
	archived, err := store.GetAllMessages(ctx, id)
	if err != nil {
		return fmt.Errorf("loading Gemini activity: %w", err)
	}
	if len(archived) == 0 || archived[0].Role != "user" {
		return nil
	}
	// Compare unprojected text, since usage-only storage keeps no prompt.
	incoming := claudeAIMessages(id, result.Messages)
	db.ValidateAndSanitize(nil, incoming, nil)
	if !sameGeminiText(archived[0].Content, incoming[0].Content) {
		return refuse(RefusalDiverged, errors.New("prompt for Gemini activity changed"))
	}
	answerUnchanged := len(incoming) < 2 || (len(archived) >= 2 && archived[1].Content == incoming[1].Content)
	if archived[0].Content == incoming[0].Content && answerUnchanged {
		return nil
	}
	// A change is safe only if the prompt identifies one activity.
	for occurrence := 0; ; occurrence++ {
		otherID := parser.GeminiAppsTakeoutID(result.Session.StartedAt, occurrence)
		if otherID == id {
			continue
		}
		other, err := store.GetSessionFull(ctx, otherID)
		if err != nil {
			return fmt.Errorf("loading same-second Gemini activity: %w", err)
		}
		if other == nil {
			excluded, ok := store.(interface {
				IsSessionExcluded(context.Context, string) bool
			})
			if !ok || !excluded.IsSessionExcluded(ctx, otherID) {
				return nil
			}
			// Permanent deletion removed the prompt we need to rule out a match.
		} else if other.FirstMessage == nil || !sameGeminiText(*other.FirstMessage, incoming[0].Content) {
			continue
		}
		return refuse(RefusalDiverged, errors.New("content changed for an ambiguous Gemini activity"))
	}
}

// sameGeminiText ignores whitespace and the zero-width space the table
// renderer puts in blank leading cells.
func sameGeminiText(a, b string) bool {
	isSpace := func(r rune) bool { return unicode.IsSpace(r) || r == '\u200b' }
	return slices.Equal(strings.FieldsFunc(a, isSpace), strings.FieldsFunc(b, isSpace))
}
