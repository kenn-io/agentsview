package importer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

// ImportOptions selects opt-in import behavior. The zero value is the default import.
type ImportOptions struct {
	// Replace lists session IDs whose archived messages the export may replace when the default import refuses them; the previous version moves to the trash as a copy.
	Replace []string
}

func (o ImportOptions) replaces(id string) bool {
	return slices.Contains(o.Replace, id)
}

// ImportClaudeAI imports a Claude.ai export with default options; see ImportClaudeAIWithOptions.
func ImportClaudeAI(
	ctx context.Context,
	store db.Store,
	r io.Reader,
	cb *ImportCallbacks,
	machine ...string,
) (ImportStats, error) {
	return ImportClaudeAIWithOptions(ctx, store, r, cb, ImportOptions{}, machine...)
}

// ImportChatGPT imports a ChatGPT export directory with default options; see ImportChatGPTWithOptions.
func ImportChatGPT(
	ctx context.Context,
	store db.Store,
	dir string,
	assetsDir string,
	cb *ImportCallbacks,
	machine ...string,
) (ImportStats, error) {
	return ImportChatGPTWithOptions(ctx, store, dir, assetsDir, cb, ImportOptions{}, machine...)
}

// sessionReplacer is the archive capability replace mode needs.
type sessionReplacer interface {
	ReplaceSessionKeepingTrashedCopy(ctx context.Context, write db.SessionBatchWrite) (string, error)
}

// replaceable reports whether an explicit replace may override err: only history refusals, never trashed or transient ones.
func replaceable(err error) bool {
	reason := refusalReason(err)
	return reason == RefusalDiverged || reason == RefusalShorterExport
}

// conversationImport is one agent's default upsert and the message rows it writes.
type conversationImport struct {
	agent    parser.AgentType
	upsert   func(context.Context, db.Store, parser.ParseResult, *lazyFTS) (importStatus, error)
	messages func(string, []parser.ParsedMessage) []db.Message
}

var (
	claudeAIImport = conversationImport{parser.AgentClaudeAI, func(ctx context.Context, store db.Store, result parser.ParseResult, fts *lazyFTS) (importStatus, error) {
		return upsertConversation(ctx, store, result, fts, claudeAIMessages, sameClaudeAIMessages(store))
	}, claudeAIMessages}
	chatGPTImport = conversationImport{parser.AgentChatGPT, func(ctx context.Context, store db.Store, result parser.ParseResult, fts *lazyFTS) (importStatus, error) {
		return upsertChatGPTConversation(ctx, store, result, fts, false)
	}, identityMessages}
)

// importConversation runs the default upsert and, when it refuses a session opts lists, replaces the session's messages with the export's and keeps the previous version as a trashed copy.
func (ci conversationImport) importConversation(
	ctx context.Context,
	store db.Store,
	result parser.ParseResult,
	fts *lazyFTS,
	opts ImportOptions,
) (importStatus, error) {
	status, refused := ci.upsert(ctx, store, result, fts)
	if refused == nil || !replaceable(refused) || !opts.replaces(result.Session.ID) {
		return status, refused
	}
	existing, err := store.GetSession(ctx, result.Session.ID)
	if err != nil {
		return importNew, err
	}
	if existing == nil || existing.Agent != string(ci.agent) {
		return importNew, refused
	}
	r, ok := store.(sessionReplacer)
	if !ok {
		return importNew, fmt.Errorf("replace needs a local archive: %w", refused)
	}
	msgs := ci.messages(result.Session.ID, result.Messages)
	if ci.agent == parser.AgentClaudeAI {
		archived, err := store.GetAllMessages(ctx, result.Session.ID)
		if err != nil {
			return importNew, err
		}
		matchClaudeAIMessages(archived, msgs, result.Messages)
	}
	fts.suspend(ctx)
	// importedSession builds the same row both upserts write.
	_, err = r.ReplaceSessionKeepingTrashedCopy(ctx, db.SessionBatchWrite{
		Session:  importedSession(result.Session),
		Messages: msgs,
	})
	switch {
	// A trashed ChatGPT conversation is a skip and a trashed Claude.ai one a refusal, as on the default path.
	case errors.Is(err, db.ErrSessionTrashed) && ci.agent == parser.AgentClaudeAI:
		return importNew, err
	case errors.Is(err, db.ErrReplaceUnchanged),
		errors.Is(err, db.ErrSessionTrashed),
		errors.Is(err, db.ErrSessionExcluded):
		return importSkipped, nil
	case err != nil:
		return importNew, fmt.Errorf("replacing messages: %w", err)
	}
	return importUpdated, nil
}

func claudeAIMessages(
	sessionID string, parsed []parser.ParsedMessage,
) []db.Message {
	msgs := make([]db.Message, len(parsed))
	for i, m := range parsed {
		msgs[i] = db.Message{
			SessionID:     sessionID,
			Ordinal:       m.Ordinal,
			SourceUUID:    m.SourceUUID,
			Role:          string(m.Role),
			Content:       m.Content,
			Timestamp:     m.Timestamp.UTC().Format(time.RFC3339Nano),
			ContentLength: m.ContentLength,
			HasToolUse:    m.HasToolUse,
			ToolCalls:     claudeAIToolCalls(sessionID, m.ToolCalls),
		}
	}
	return msgs
}

// claudeAIToolCalls keeps each call's inline rendering, which storage
// policies that drop tool inputs replace in the content, and its result
// events, which carry an errored status.
func claudeAIToolCalls(
	sessionID string, parsed []parser.ParsedToolCall,
) []db.ToolCall {
	calls := convertToolCalls(sessionID, parsed)
	for i := range calls {
		tc := parsed[i]
		calls[i].Rendering = tc.Rendering
		for j, ev := range tc.ResultEvents {
			calls[i].ResultEvents = append(calls[i].ResultEvents, db.ToolResultEvent{
				ToolUseID:     ev.ToolUseID,
				Source:        ev.Source,
				Status:        ev.Status,
				Content:       ev.Content,
				ContentLength: len(ev.Content),
				EventIndex:    j,
			})
		}
	}
	return calls
}

// Match older imports without IDs and preserve known IDs on exports that omit them.
func matchClaudeAIMessages(archived, msgs []db.Message, parsed []parser.ParsedMessage) {
	for i := range min(len(archived), len(msgs)) {
		old, row := archived[i], msgs[i]
		if (old.SourceUUID == "") == (row.SourceUUID == "") {
			continue
		}
		db.SanitizeMessage(&row)
		if !sameTurn(old, row) {
			continue
		}
		if old.Content != row.Content && (parsed[i].Timestamp.IsZero() || !attachmentFill(old.Content, row.Content, parsed[i].AttachmentText)) {
			continue
		}
		if row.SourceUUID == "" {
			msgs[i].SourceUUID = old.SourceUUID
		} else {
			msgs[i].PriorContent = old.Content
			db.SetLegacyPinOrdinal(&msgs[i], old.Ordinal)
		}
	}
}

// Removing newly extracted blocks must reproduce the archived text.
func attachmentFill(old, content string, blocks []string) bool {
	if len(blocks) == 0 {
		return false
	}
	body, ok := strings.CutSuffix(content, db.SanitizeUTF8(strings.Join(blocks, "\n\n")))
	if !ok {
		return false
	}
	body = strings.TrimSuffix(body, "\n\n")
	rest, ok := strings.CutPrefix(old, body)
	if !ok {
		return false
	}
	for _, block := range blocks {
		part := db.SanitizeUTF8(block)
		if rest != old {
			part = "\n\n" + part
		}
		if tail, found := strings.CutPrefix(rest, part); found && (tail == "" || strings.HasPrefix(tail, "\n\n")) {
			rest = tail
		}
	}
	return rest == ""
}
