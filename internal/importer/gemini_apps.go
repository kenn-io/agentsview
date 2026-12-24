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

	parseSummary, err := exporter.ParseGeminiAppsExport(
		root,
		func(result parser.ParseResult) error {
			if err := ctx.Err(); err != nil {
				return err
			}

			result.Session.Machine = resolvedImportMachine(
				result.Session.Machine, machine,
			)
			err := checkGeminiActivity(ctx, store, result)
			var status importStatus
			if err == nil {
				status, err = upsertConversation(ctx, store, result, fts, claudeAIMessages, sameMessages)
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
	ambiguous, err := ambiguousGeminiActivity(ctx, store, id, result.Session.StartedAt, incoming[0].Content)
	if err != nil {
		return fmt.Errorf("loading same-second Gemini activity: %w", err)
	}
	if ambiguous {
		return refuse(RefusalDiverged, errors.New("content changed for an ambiguous Gemini activity"))
	}
	return nil
}

// ambiguousGeminiActivity reports whether another activity from the same
// second has this prompt, or was permanently deleted so it cannot be ruled out.
func ambiguousGeminiActivity(
	ctx context.Context, store db.Store, id string, at time.Time, prompt string,
) (bool, error) {
	// Failed writes can leave any number of gaps, so search by time, not ID.
	others, err := store.ListTrashedSessions(ctx)
	if err != nil {
		return false, err
	}
	day := at.UTC().Format(time.DateOnly)
	filter := db.SessionFilter{
		Agent: string(parser.AgentGeminiApps), DateFrom: day, DateTo: day, Limit: db.MaxSessionLimit,
	}
	for {
		page, err := store.ListSessions(ctx, filter)
		if err != nil {
			return false, err
		}
		if slices.ContainsFunc(append(others, page.Sessions...), func(other db.Session) bool {
			return other.ID != id && sameGeminiActivity(other, at, prompt)
		}) {
			return true, nil
		}
		if page.NextCursor == "" {
			return excludedGeminiActivity(ctx, store, id, at), nil
		}
		others, filter.Cursor = nil, page.NextCursor
	}
}

func sameGeminiActivity(s db.Session, at time.Time, prompt string) bool {
	if s.Agent != string(parser.AgentGeminiApps) || s.StartedAt == nil || s.FirstMessage == nil {
		return false
	}
	started, err := time.Parse(time.RFC3339Nano, *s.StartedAt)
	return err == nil && started.Equal(at) && sameGeminiText(*s.FirstMessage, prompt)
}

// excludedGeminiActivity finds permanent deletions, which keep only the ID, so
// they can be checked only by position.
func excludedGeminiActivity(ctx context.Context, store db.Store, id string, at time.Time) bool {
	excluded, ok := store.(interface {
		IsSessionExcluded(context.Context, string) bool
	})
	const maxOccurrences = 100
	for occurrence := 0; ok && occurrence < maxOccurrences; occurrence++ {
		otherID := parser.GeminiAppsTakeoutID(at, occurrence)
		if otherID != id && excluded.IsSessionExcluded(ctx, otherID) {
			return true
		}
	}
	return false
}

// sameGeminiText ignores whitespace and the zero-width space the table
// renderer puts in blank leading cells.
func sameGeminiText(a, b string) bool {
	isSpace := func(r rune) bool { return unicode.IsSpace(r) || r == '\u200b' }
	return slices.Equal(strings.FieldsFunc(a, isSpace), strings.FieldsFunc(b, isSpace))
}
