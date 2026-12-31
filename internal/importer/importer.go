package importer

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"slices"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/assets"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/parser/webchat"
)

// ImportStats reports the outcome of an import operation.
type ImportStats struct {
	Imported int `json:"imported"`
	Updated  int `json:"updated"`
	Skipped  int `json:"skipped"`
	Errors   int `json:"errors"`
	// Refusals names each conversation the import refused (each also counted in Errors); Gemini Apps parse errors are counted without an entry, and progress callbacks get counts only.
	Refusals []ImportRefusal `json:"refusals,omitempty"`
}

// RefusalReason tells a caller whether importing the same export again can succeed.
type RefusalReason string

const (
	RefusalDiverged      RefusalReason = "diverged"       // export rewrites archived messages
	RefusalShorterExport RefusalReason = "shorter_export" // export has fewer messages than the archive
	RefusalTrashed       RefusalReason = "trashed"        // session is in the trash
	RefusalUnreadable    RefusalReason = "unreadable"     // invalid conversation data in the export
	RefusalTransient     RefusalReason = "transient"      // anything else; a later import may succeed
)

// ImportRefusal identifies one conversation the import did not write.
type ImportRefusal struct {
	Detail    string        `json:"detail,omitempty"`
	SessionID string        `json:"session_id"`
	Title     string        `json:"title,omitempty"` // the name AgentsView shows for the chat, else the export's title
	Reason    RefusalReason `json:"reason" enum:"diverged,shorter_export,trashed,unreadable,transient"`
}

// ImportCallbacks provides optional progress reporting.
type ImportCallbacks struct {
	SerializeWrite func(func() error) error
	// OnProgress fires after each conversation with current
	// cumulative counts; Refusals is always left empty.
	OnProgress func(ImportStats)
	// OnIndexing fires before the FTS index rebuild starts.
	OnIndexing func()
}

func (c *ImportCallbacks) progress(s ImportStats) {
	if c != nil && c.OnProgress != nil {
		s.Refusals = nil // per-conversation events stay constant-size; the result carries the list
		c.OnProgress(s)
	}
}

func (c *ImportCallbacks) indexing() {
	if c != nil && c.OnIndexing != nil {
		c.OnIndexing()
	}
}

// ftsSuspender is optionally implemented by stores that
// support dropping and rebuilding FTS indexes.
type ftsSuspender interface {
	CanSuspendFTSForImport(ctx context.Context) bool
	DropFTS(ctx context.Context) error
	RebuildFTS(ctx context.Context) error
}

// lazyFTS suspends search on the first write to an initially empty archive.
// Existing archives keep their triggers so search stays available throughout.
type lazyFTS struct {
	sus        ftsSuspender
	dropped    bool
	onIndexing func()
}

func newLazyFTS(ctx context.Context,
	store archivedb.Store, onIndexing func(),
) *lazyFTS {
	s, ok := store.(ftsSuspender)
	if !ok || !s.CanSuspendFTSForImport(ctx) {
		return nil
	}
	return &lazyFTS{sus: s, onIndexing: onIndexing}
}

func (f *lazyFTS) suspend(ctx context.Context) {
	if f == nil || f.dropped {
		return
	}
	if err := f.sus.DropFTS(ctx); err != nil {
		log.Printf("import: drop FTS: %v", err)
		return
	}
	f.dropped = true
}

func (f *lazyFTS) restore(ctx context.Context) error {
	if f == nil || !f.dropped {
		return nil
	}
	if f.onIndexing != nil {
		f.onIndexing()
	}
	if err := f.sus.RebuildFTS(cleanupContext(ctx)); err != nil {
		return fmt.Errorf("rebuilding FTS index: %w", err)
	}
	return nil
}

type cleanupOwnerKey struct{}

// WithCleanupOwner returns ctx carrying owner, whose cancellation (daemon shutdown) stops import cleanup that must otherwise outlive ctx.
func WithCleanupOwner(ctx, owner context.Context) context.Context {
	return context.WithValue(ctx, cleanupOwnerKey{}, owner)
}

// cleanupContext returns the context for restoring search after an import. A cancelled request must not leave search missing, so cleanup survives ctx's cancellation; it still stops with the owner when one is set.
func cleanupContext(ctx context.Context) context.Context {
	if owner, ok := ctx.Value(cleanupOwnerKey{}).(context.Context); ok && owner != nil {
		return owner
	}
	return context.WithoutCancel(ctx)
}

// ImportClaudeAIWithOptions reads a Claude.ai conversations.json export
// and upserts each conversation into the store. Existing
// sessions are updated (messages replaced) unless the export
// has fewer messages than the archive, which is refused unless
// opts lists the session for replacement (see ImportOptions).
// User-renamed display names are preserved. Excluded (deleted)
// sessions are counted as skipped. Refused and unreadable
// conversations are counted as errors and listed in Refusals
// with a reason; the rest of the export still imports.
func ImportClaudeAIWithOptions(
	ctx context.Context,
	store archivedb.Store,
	r io.Reader,
	cb *ImportCallbacks,
	opts ImportOptions,
	machine ...string,
) (stats ImportStats, retErr error) {
	fts := newLazyFTS(ctx, store, cb.indexing)
	defer func() {
		if err := fts.restore(ctx); err != nil {
			retErr = errors.Join(retErr, err)
		}
	}()

	provider, ok := providers.New(
		parser.AgentClaudeAI, parser.ProviderConfig{},
	)
	if !ok {
		return stats, errors.New("claude.ai provider unavailable")
	}
	exporter, ok := provider.(webchat.ClaudeAIExportParser)
	if !ok {
		return stats, errors.New("claude.ai provider does not support exports")
	}

	err := exporter.ParseClaudeAIExport(r, func(
		result parser.ParseResult, parseErr error,
	) error {
		if err := ctx.Err(); err != nil {
			return err
		}

		var status importStatus
		var err error
		if parseErr != nil {
			err = refuse(RefusalUnreadable, parseErr)
		} else {
			result.Session.Machine = resolvedImportMachine(
				result.Session.Machine, machine,
			)
			status, err = claudeAIImport.importConversation(
				ctx, store, result, fts, opts,
			)
		}
		stats.record(result.Session.ID, status, err, result.Session.SessionName)
		cb.progress(stats)
		return nil
	})

	nameRefusals(ctx, store, stats.Refusals)
	retErr = cmp.Or(err, ctx.Err())
	return
}

type importStatus int

const (
	importNew importStatus = iota
	importUpdated
	importSkipped
)

// refusalError tags an import error with the reason reported to callers.
type refusalError struct {
	reason RefusalReason
	err    error
}

func (e *refusalError) Error() string { return e.err.Error() }
func (e *refusalError) Unwrap() error { return e.err }

func refuse(reason RefusalReason, err error) error {
	return &refusalError{reason: reason, err: err}
}

// refusalReason classifies an import error; anything untagged stays retryable.
func refusalReason(err error) RefusalReason {
	if tagged, ok := errors.AsType[*refusalError](err); ok {
		return tagged.reason
	}
	if errors.Is(err, db.ErrSessionTrashed) {
		return RefusalTrashed
	}
	if _, ok := errors.AsType[*db.SessionWouldShortenError](err); ok {
		return RefusalShorterExport
	}
	return RefusalTransient
}

// record counts one conversation's outcome and lists it under the export's title if the write failed.
func (s *ImportStats) record(sessionID string, status importStatus, err error, title string) {
	if err != nil {
		s.Errors++
		s.Refusals = append(s.Refusals, ImportRefusal{SessionID: sessionID, Title: title, Reason: refusalReason(err), Detail: err.Error()})
		log.Printf("import: skipping %s: %v", sessionID, err)
		return
	}
	switch status {
	case importNew:
		s.Imported++
	case importUpdated:
		s.Updated++
	case importSkipped:
		s.Skipped++
	}
}

// nameRefusals renames each refused chat to the name AgentsView shows for its archived copy, which the user may have changed.
func nameRefusals(ctx context.Context, store archivedb.Store, refusals []ImportRefusal) {
	for i := range refusals {
		archived, err := store.GetSessionFull(ctx, refusals[i].SessionID)
		if err != nil || archived == nil {
			continue
		}
		if name := cmp.Or(archived.DisplayName, archived.SessionName, archived.FirstMessage); name != nil {
			refusals[i].Title = cmp.Or(*name, refusals[i].Title)
		}
	}
}

// Read the export title separately from a user's display name. Full reads
// also return trashed rows, which GetSession hides from importers.
func existingConversation(ctx context.Context, store archivedb.Store, id string) (*db.Session, error) {
	s, err := store.GetSessionFull(ctx, id)
	if s != nil && s.DeletedAt != nil {
		return nil, err
	}
	return s, err
}

func storedConversation(store archivedb.Store, session db.Session) db.Session {
	db.SanitizeSession(&session)
	session, _ = db.ProjectSessionForStoragePolicy(session, nil, storeArchiveContent(store))
	return session
}

// Count and end time were checked before comparing messages.
func sameMetadataExceptName(old *db.Session, next db.Session, usageOnly bool) bool {
	return old.SourceMissingAt == nil &&
		(old.ProjectAssigned || old.Project == next.Project) &&
		old.Machine == next.Machine && old.Agent == next.Agent &&
		old.AgentLabel == next.AgentLabel && old.Entrypoint == next.Entrypoint &&
		old.SessionKind == next.SessionKind && old.ForkedFromSessionID == next.ForkedFromSessionID &&
		(!usageOnly || old.IsAutomated == next.IsAutomated) &&
		old.UserMessageCount == next.UserMessageCount &&
		ptrEqual(old.StartedAt, next.StartedAt) &&
		ptrEqual(old.FirstMessage, next.FirstMessage)
}

// upsertConversation writes a conversation whose stored rows messages
// converts, refusing exports shorter than the archive.
func upsertConversation(
	ctx context.Context,
	store archivedb.Store,
	result parser.ParseResult,
	fts *lazyFTS,
	messages func(string, []parser.ParsedMessage) []db.Message,
	same func(existing, incoming []db.Message) bool,
) (importStatus, error) {
	s := result.Session

	msgs := messages(s.ID, result.Messages)

	existing, err := existingConversation(ctx, store, s.ID)
	if err != nil {
		return importNew, fmt.Errorf("checking session: %w", err)
	}
	// A shorter export (for example an older archive or one with deleted
	// turns) would make the replacement below drop stored messages.
	// Refuse it before touching the session row.
	if existing != nil && len(msgs) < existing.MessageCount {
		return importNew, refuse(RefusalShorterExport, fmt.Errorf(
			"export has %d messages, archive has %d",
			len(msgs), existing.MessageCount,
		))
	}

	sess := importedSession(s)

	metadataOnly := false
	renamed := false
	if existing != nil {
		stored := storedConversation(store, sess)
		unchanged := existing.MessageCount == s.MessageCount && ptrEqual(existing.EndedAt, stored.EndedAt)
		if unchanged || s.Agent == parser.AgentClaudeAI {
			existingMsgs, err := store.GetAllMessages(ctx, s.ID)
			if err != nil {
				return importNew,
					fmt.Errorf("loading existing messages: %w", err)
			}
			// Compare in stored form: the write path sanitizes and
			// projects rows, so raw parser output can differ from an
			// unchanged archived copy.
			if unchanged && same(existingMsgs, storedFormMessages(store, msgs)) {
				renamed = !ptrEqual(existing.SessionName, stored.SessionName)
				if sameMetadataExceptName(existing, stored, storeArchiveContent(store).UsageOnly()) {
					if !renamed {
						return importSkipped, nil
					}
					if localDB, ok := store.(*archivedb.DB); ok {
						return importUpdated, localDB.RefreshSessionName(ctx, s.ID, stored.SessionName)
					}
				}
				metadataOnly = true
			} else if s.Agent == parser.AgentClaudeAI {
				matchClaudeAIMessages(existingMsgs, msgs, result.Messages)
			}
		}
	}

	sess.BumpLocalModifiedAt = true
	if metadataOnly {
		err = store.UpsertSession(ctx, sess)
	} else {
		var cleanup func(context.Context) error
		if local, ok := store.(*archivedb.DB); ok && existing != nil {
			ctx = local.WithToolPayloadCutoff(ctx, time.Now())
			cleanup, err = local.ExpiredToolImageCleanup(ctx, local.ToolPayloadWriteCutoff(ctx), s.ID)
			if err != nil {
				return importNew, fmt.Errorf("collecting expired tool images: %w", err)
			}
		}
		err = store.UpsertSessionWithMessages(ctx, sess, msgs)
		if err == nil && cleanup != nil {
			// The conversation has committed. A cleanup failure is not a
			// refused import.
			if cleanupErr := cleanup(cleanupContext(ctx)); cleanupErr != nil {
				log.Printf("import: removing expired tool images: %v", cleanupErr)
			}
		}
	}
	if err != nil {
		if errors.Is(err, db.ErrSessionExcluded) {
			return importSkipped, nil
		}
		return importNew, fmt.Errorf("writing conversation: %w", err)
	}
	if metadataOnly {
		if renamed {
			return importUpdated, nil
		}
		return importSkipped, nil
	}
	// Keep search intact if the first write fails; suspend it for later writes.
	fts.suspend(ctx)

	if existing == nil {
		return importNew, nil
	}
	return importUpdated, nil
}

// assetResolverAdapter bridges the importer's AssetIndex / CopyAsset
// pair to the parser.AssetResolver interface.
type assetResolverAdapter struct {
	index     AssetIndex
	assetsDir string
	drop      bool
}

func (a *assetResolverAdapter) Resolve(
	pointer string,
) (string, bool) {
	return a.index.Resolve(pointer)
}

func (a *assetResolverAdapter) Copy(
	srcPath string, userMessage bool,
) (string, error) {
	if a.drop && userMessage {
		return "", errors.New("user image is not retained")
	}
	return assets.CopyAsset(srcPath, a.assetsDir)
}

// ImportChatGPTWithOptions reads a ChatGPT export directory (containing
// conversations-*.json files) and imports each conversation into
// the store. Existing sessions are extended when the export contains
// their archived messages followed by new ones; see
// upsertChatGPTConversation. Sessions opts lists may be replaced when
// that import refuses them (see ImportOptions).
func ImportChatGPTWithOptions(
	ctx context.Context,
	store archivedb.Store,
	dir string,
	assetsDir string,
	cb *ImportCallbacks,
	opts ImportOptions,
	machine ...string,
) (stats ImportStats, retErr error) {
	fts := newLazyFTS(ctx, store, cb.indexing)
	defer func() {
		if err := fts.restore(ctx); err != nil {
			retErr = errors.Join(retErr, err)
		}
	}()

	index := BuildAssetIndex(dir)
	resolver := &assetResolverAdapter{
		index:     index,
		assetsDir: assetsDir,
	}

	if localDB, ok := store.(*archivedb.DB); ok {
		resolver.drop = localDB.ToolResultImages() == config.ToolResultImagesDrop
	}

	provider, ok := providers.New(
		parser.AgentChatGPT, parser.ProviderConfig{},
	)
	if !ok {
		return stats, errors.New("chatgpt provider unavailable")
	}
	exporter, ok := provider.(webchat.ChatGPTExportParser)
	if !ok {
		return stats, errors.New("chatgpt provider does not support exports")
	}

	err := exporter.ParseChatGPTExport(dir, resolver,
		func(result parser.ParseResult) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}

			result.Session.Machine = resolvedImportMachine(
				result.Session.Machine, machine,
			)
			status, err := chatGPTImport.importConversation(
				ctx, store, result, fts, opts,
			)
			stats.record(result.Session.ID, status, err, result.Session.SessionName)
			cb.progress(stats)
			return nil
		},
	)

	nameRefusals(ctx, store, stats.Refusals)
	retErr = err
	return
}

// upsertChatGPTConversation imports a new ChatGPT conversation or
// appends new messages to an archived one. An existing session is only
// extended when its archived messages are a prefix of the export, where an
// archived text the export extends (a truncated copy) counts as a match;
// shorter exports and exports that rewrite archived history are refused
// so a re-import can never lose or silently change stored messages. Only
// Sync sets sync, which also fills missing source identities and models.
func upsertChatGPTConversation(
	ctx context.Context,
	store archivedb.Store,
	result parser.ParseResult,
	fts *lazyFTS,
	sync bool,
) (importStatus, error) {
	s := result.Session

	existing, err := existingConversation(ctx, store, s.ID)
	if err != nil {
		return importNew, fmt.Errorf("checking session: %w", err)
	}
	if existing == nil {
		fts.suspend(ctx)
		err := rewriteSessionMessages(ctx, store, importedSession(s), identityMessages(s.ID, result.Messages))
		if errors.Is(err, db.ErrSessionExcluded) {
			return importSkipped, nil
		}
		if err != nil {
			return importNew, fmt.Errorf("writing session: %w", err)
		}
		return importNew, nil
	}

	if existing.Agent != string(parser.AgentChatGPT) {
		return importNew, refuse(RefusalDiverged, fmt.Errorf(
			"existing session belongs to agent %q", existing.Agent,
		))
	}
	policy := storeArchiveContent(store)
	if policy.UsageOnly() {
		// A usage archive keeps no transcript text and drops rows without
		// token usage, so the archived history cannot be verified as a
		// prefix of the export. Leave the stored session untouched.
		return importSkipped, nil
	}
	archived, err := store.GetAllMessages(ctx, s.ID)
	if err != nil {
		return importNew, fmt.Errorf("loading existing messages: %w", err)
	}
	if !sync { // Sync has already restored the archived images.
		keepChatGPTResultImages(&result, archived)
		keepChatGPTPromptImages(result.Messages, archived)
	}
	aligned := alignChatGPTLegacyReplies(store, result, archived)
	s = aligned.Session
	msgs := identityMessages(s.ID, keepChatGPTArchivedRequests(store, aligned.Messages, archived))
	// Compare against the export as it would be stored, not as parsed:
	// the write path sanitizes and projects rows, so raw parser output
	// can differ from an unchanged archived copy.
	// Explicit imports can restore missing inputs after switching from
	// transcripts to full storage. Only browser sync matches stripped history.
	var syncHistory []db.Message
	if sync {
		syncHistory = archived
	}
	stored, canonical := canonicalChatGPTConversation(store, importedSession(s), msgs, syncHistory)
	// Sync replaces rows that diverge itself.
	if !sync && restoresChatGPTVoice(store, result, archived, canonical) {
		restored := identityMessages(s.ID, result.Messages)
		keepArchivedChatGPTModels(restored, archived)
		return replaceSyncedConversation(ctx, store, result, restored, true)
	}
	if len(canonical) < len(archived) {
		return importNew, refuse(RefusalShorterExport, fmt.Errorf(
			"export has %d messages, archive has %d",
			len(canonical), len(archived),
		))
	}
	if len(canonical) != len(msgs) ||
		(len(aligned.Messages) != len(result.Messages) && sourceIdentityChanged(archived, canonical)) {
		return importNew, refuse(RefusalDiverged, errors.New(
			"export history diverges from the archived messages",
		))
	}
	filled, ok := compareSyncedPrefix(archived, canonical[:len(archived)], sync)
	if !ok {
		return importNew, refuse(RefusalDiverged, errors.New(
			"export history diverges from the archived messages",
		))
	}

	if len(msgs) == len(archived) && len(filled) == 0 {
		// Refresh session_name without touching any other fields —
		// a partial UpsertSession would overwrite first_message,
		// timestamps, and counts with zero values.
		name := stored.SessionName
		if localDB, ok := store.(*archivedb.DB); ok && !ptrEqual(existing.SessionName, name) {
			if err := localDB.RefreshSessionName(
				ctx, s.ID, name,
			); err != nil {
				return importNew, fmt.Errorf(
					"refreshing session_name: %w", err,
				)
			}
			// Browser sync still needs the skipped path to refresh the source timestamp.
			if !sync {
				return importUpdated, nil
			}
		}
		return importSkipped, nil
	}

	// Fill results that were empty when archived, extend archived text the
	// export completes, and insert the rows past the verified prefix. A full
	// replacement would delete and reinsert archived rows, changing message
	// IDs and risking pins that cannot be re-matched without source UUIDs. A
	// fill- or repair-only import is an update too. In-place text updates
	// reindex through the update trigger, so only inserts suspend the index.
	if len(msgs) > len(archived) {
		fts.suspend(ctx)
	}
	// The transcript changed, so stored quality signals and secret findings
	// describe the older history. Clear them to version zero in the same
	// write so the signal backfill recomputes them from the new rows.
	// Completing a model or source identity must not rehydrate tool inputs
	// that sync excluded from the comparison. Appends still use the source.
	for _, i := range filled {
		if sync && archived[i].ToolPayloadStripped() {
			msgs[i].ToolCalls = canonical[i].ToolCalls
		}
	}
	rows := syncedFillRows(archived, msgs, filled, sync)
	rows = append(rows, msgs[len(archived):]...)
	if err := appendSyncedMessages(
		ctx, store, importedSession(s), rows,
	); errors.Is(err, db.ErrSessionExcluded) {
		return importSkipped, nil
	} else if err != nil {
		return importNew, fmt.Errorf("appending messages: %w", err)
	}
	return importUpdated, nil
}

// restoresChatGPTVoice reports whether the archive holds what imports saved
// before voice transcripts were read, and the transcripts change those rows.
func restoresChatGPTVoice(store archivedb.Store, result parser.ParseResult, archived, incoming []db.Message) bool {
	if result.ChatGPTUnvoiced == nil || startsWithArchived(archived, incoming) {
		return false
	}
	old := alignChatGPTLegacyReplies(store, *result.ChatGPTUnvoiced, archived)
	msgs := identityMessages(old.Session.ID, old.Messages)
	_, canonical := canonicalChatGPTConversation(
		store, importedSession(old.Session), msgs, nil,
	)
	return startsWithArchived(archived, canonical)
}

func startsWithArchived(archived, incoming []db.Message) bool {
	if len(incoming) < len(archived) {
		return false
	}
	_, ok := compareSyncedPrefix(archived, incoming[:len(archived)], true) //nolint:nilaway // A nil incoming only passes the length check when archived is empty.
	return ok
}

// alignChatGPTLegacyReplies restores omitted rows that match the archive.
// The normal prefix comparison still verifies the resulting history before
// it can be appended. Usage-only archives have sparse ordinals and only
// retain the projected metadata.
func alignChatGPTLegacyReplies(store archivedb.Store, result parser.ParseResult, archived []db.Message) parser.ParseResult {
	if len(result.ChatGPTOmittedReplies) == 0 || len(archived) == 0 {
		return result
	}
	// Prefer the filtered transcript whenever it already explains the archive.
	// In usage-only storage, an empty answer can otherwise be mistaken for an
	// omitted reply with the same timestamp.
	filtered := storedFormMessages(store, identityMessages(result.Session.ID, result.Messages))
	if startsWithArchived(archived, filtered) {
		return result
	}
	usageOnly := storeArchiveContent(store).UsageOnly()
	aligned := make([]parser.ParsedMessage, 0, len(result.Messages))
	copied, saved := 0, 0
	for i, reply := range result.ChatGPTOmittedReplies {
		next := reply.Ordinal - i
		aligned = append(aligned, result.Messages[copied:next]...)
		copied = next
		ordinal := len(aligned)
		for saved < len(archived) && archived[saved].Ordinal < ordinal {
			saved++
		}
		if saved == len(archived) {
			break
		}
		row := archived[saved]
		reply.Ordinal = ordinal
		incoming := identityMessages(result.Session.ID, []parser.ParsedMessage{reply})[0]
		db.SanitizeMessage(&incoming)
		if usageOnly {
			_, projected := db.ProjectSessionForStoragePolicy(db.Session{}, []db.Message{incoming}, config.ArchiveContentUsage)
			if len(projected) == 0 {
				continue
			}
			incoming = projected[0]
			incoming.PriorContent = ""
		}
		if sameTurn(row, incoming) && row.HasThinking == incoming.HasThinking &&
			row.ThinkingText == "" && !row.HasToolUse && len(row.ToolCalls) == 0 &&
			row.SourceUUID == "" &&
			(row.Content == "" && row.ContentLength == 0 || db.CompletesStoredText(row.Content, incoming)) {
			aligned = append(aligned, reply)
		}
	}
	aligned = append(aligned, result.Messages[copied:]...)
	for i := range aligned {
		aligned[i].Ordinal = i
	}
	result.Messages = aligned
	result.Session.MessageCount = len(aligned)
	result.ChatGPTOmittedReplies = nil
	return result
}

func importedSession(s parser.ParsedSession) db.Session {
	sess := db.Session{
		ID:               s.ID,
		Project:          s.Project,
		Machine:          s.Machine,
		FirstMessage:     strPtr(s.FirstMessage),
		SessionName:      db.ParsedSessionName(s),
		StartedAt:        timeStr(s.StartedAt),
		EndedAt:          timeStr(s.EndedAt),
		MessageCount:     s.MessageCount,
		UserMessageCount: s.UserMessageCount,
	}
	db.ApplyParsedSessionIdentity(&sess, s)
	return sess
}

// identityMessages converts parsed messages keeping models, tool calls, and
// source identities, which Sync uses to tell an edit from an append.
func identityMessages(
	sessionID string, parsed []parser.ParsedMessage,
) []db.Message {
	msgs := make([]db.Message, len(parsed))
	for i, m := range parsed {
		msgs[i] = db.Message{
			SessionID: sessionID,
			Ordinal:   m.Ordinal,
			Role:      string(m.Role),
			Content:   m.Content,
			Timestamp: m.Timestamp.UTC().Format(
				time.RFC3339Nano,
			),
			HasThinking:      m.HasThinking,
			HasToolUse:       m.HasToolUse,
			ContentLength:    m.ContentLength,
			PriorContent:     m.PriorContent,
			IsSystem:         m.IsSystem,
			Model:            m.Model,
			ToolCalls:        convertToolCalls(sessionID, m.ToolCalls),
			SourceUUID:       m.SourceUUID,
			SourceParentUUID: m.SourceParentUUID,
		}
	}
	return msgs
}

// storeArchiveContent reports the content policy the store enforces.
// Stores that do not expose one keep full content.
func storeArchiveContent(store archivedb.Store) config.ArchiveContent {
	if s, ok := store.(interface {
		ArchiveContent() config.ArchiveContent
	}); ok {
		return s.ArchiveContent()
	}
	return config.ArchiveContentFull
}

// canonicalChatGPTConversation compares each turn using the evidence still
// stored for it. The original messages remain available for appends.
func canonicalChatGPTConversation(
	store archivedb.Store, sess db.Session, msgs, syncHistory []db.Message,
) (db.Session, []db.Message) {
	out := make([]db.Message, len(msgs))
	copy(out, msgs)
	for i := range out {
		out[i].ToolCalls = slices.Clone(out[i].ToolCalls)
	}
	db.ValidateAndSanitize(&sess, out, nil)
	// Explicit imports can restore individual inputs without changing the
	// stripped marker. Compare restored fields and omit only missing ones.
	if syncHistory != nil {
		for i := range min(len(syncHistory), len(out)) {
			old := syncHistory[i]
			if !old.ToolPayloadStripped() || !sameTurn(old, out[i]) {
				continue
			}
			for j := range min(len(old.ToolCalls), len(out[i].ToolCalls)) {
				if old.ToolCalls[j].InputJSON == "" {
					out[i].ToolCalls[j].InputJSON = ""
				}
				if old.ToolCalls[j].ResultContent == "" {
					out[i].ToolCalls[j].ResultContent = ""
				}
			}
		}
	}
	if localDB, ok := store.(*archivedb.DB); ok {
		out, _ = localDB.ProjectToolResultImagesForComparison(
			localDB.FilterBlockedResults(out), localDB.ToolResultImages(),
		)
		if syncHistory == nil {
			return localDB.ProjectSessionForStorage(sess, out)
		}
	}
	return db.ProjectSessionForStoragePolicy(sess, out, storeArchiveContent(store))
}

// rewriteSessionMessages replaces a chat's stored messages without the
// replace guard, for changes the guard ignores, such as result lengths the
// transcripts policy keeps after dropping result text. It refuses a shorter
// chat.
func rewriteSessionMessages(
	ctx context.Context, store archivedb.Store, sess db.Session, msgs []db.Message,
) error {
	return writeSessionBatch(ctx, store, db.SessionBatchWrite{
		Session:                    sess,
		Messages:                   msgs,
		SkipSignalUpdates:          true,
		ReplaceMessages:            true,
		RejectMessageCountDecrease: true,
	})
}

// appendSyncedMessages fills archived-empty tool results, extends truncated
// text, fills missing models at stored ordinals, and inserts later rows, leaving
// other stored rows untouched. Message changes clear signals for backfill;
// metadata-only writes preserve them.
func appendSyncedMessages(
	ctx context.Context, store archivedb.Store, sess db.Session, msgs []db.Message,
) error {
	return writeSessionBatch(ctx, store, db.SessionBatchWrite{
		Session:            sess,
		Messages:           msgs,
		CompleteStoredRows: true,
		SkipSignalUpdates:  len(msgs) == 0,
	})
}

// missingModelRows selects missing models from matching stored-form rows. A
// row with fewer tool calls than stored is skipped: equal rows ignore tool
// calls, and the fill keeps the stored calls.
func missingModelRows(archived, incoming []db.Message) []db.Message {
	if incoming == nil {
		return nil
	}
	var changed []int
	for i, row := range incoming {
		if i < len(archived) && row.Model != "" && archived[i].Model == "" &&
			len(row.ToolCalls) >= len(archived[i].ToolCalls) {
			changed = append(changed, i)
		}
	}
	return syncedFillRows(archived, incoming, changed, true)
}

// syncedFillRows copies rows with filled results, extended text, or missing
// models, keeping only the tool results being filled. Only browser sync
// fills missing source identities.
func syncedFillRows(
	archived, incoming []db.Message, filled []int, sync bool,
) []db.Message {
	rows := make([]db.Message, 0, len(filled))
	for _, i := range filled {
		row := incoming[i]
		if !sync {
			row.SourceUUID, row.SourceParentUUID = "", ""
		}
		if missingChatGPTRequest(archived[i], row) {
			rows = append(rows, row)
			continue
		}
		row.ToolCalls = slices.Clone(row.ToolCalls[:len(archived[i].ToolCalls)])
		for j := range row.ToolCalls {
			if !emptyToolResult(archived[i].ToolCalls[j]) {
				row.ToolCalls[j].ResultContent = ""
				row.ToolCalls[j].ResultContentLength = 0
				row.ToolCalls[j].ResultEvents = nil
			}
		}
		rows = append(rows, row)
	}
	return rows
}

func writeSessionBatch(
	ctx context.Context, store archivedb.Store, write db.SessionBatchWrite,
) error {
	result, err := store.WriteSessionBatchAtomic(
		ctx, []db.SessionBatchWrite{write},
	)
	// Trashed sessions count as excluded, so check before the returned error.
	if result.ExcludedSessions > 0 {
		return db.ErrSessionExcluded
	}
	if err != nil {
		return err
	}
	if result.FailedSessions > 0 && len(result.Errors) > 0 {
		return result.Errors[0]
	}
	return nil
}

func resolvedImportMachine(current string, override []string) string {
	if len(override) > 0 && strings.TrimSpace(override[0]) != "" {
		return override[0]
	}
	return current
}

func ptrEqual(a, b *string) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

// storedFormMessages applies the validation and archive-content
// projection the message write applies, without writing anything.
func storedFormMessages(store archivedb.Store, msgs []db.Message) []db.Message {
	out := slices.Clone(msgs)
	db.ValidateAndSanitize(nil, out, nil)
	_, out = db.ProjectSessionForStoragePolicy(
		db.Session{}, out, storeArchiveContent(store),
	)
	return out
}

// sameTurn reports whether two stored rows hold the same turn of the conversation.
func sameTurn(a, b db.Message) bool {
	// Older ChatGPT imports stored hidden instructions as empty user turns.
	legacy := !a.IsSystem && b.IsSystem && a.Role == "user" && a.Content == "" && b.Content == "" && strings.HasPrefix(a.SessionID, "chatgpt:") && a.SessionID == b.SessionID
	return a.Ordinal == b.Ordinal && a.Role == b.Role && (a.IsSystem == b.IsSystem || legacy) && a.Timestamp == b.Timestamp
}

func sameMessages(existing, incoming []db.Message) bool {
	if len(existing) != len(incoming) {
		return false
	}
	for i := range existing {
		if !sameTurn(existing[i], incoming[i]) ||
			existing[i].Content != incoming[i].Content ||
			existing[i].ContentLength != incoming[i].ContentLength {
			return false
		}
	}
	return true
}

// sameClaudeAIMessages is sameMessages that also compares each stored tool
// call's name, category, input, and result, with each result event's status,
// length, and text. A Claude.ai call renders the same text before and after its
// result arrives, so text alone would skip that update. Lengths and statuses
// still differ when the storage policy drops result text or the result is an
// empty error.
func sameClaudeAIMessages(store archivedb.Store) func(existing, incoming []db.Message) bool {
	return func(existing, incoming []db.Message) bool {
		if !sameMessages(existing, incoming) {
			return false
		}
		if localDB, ok := store.(*archivedb.DB); ok {
			incoming, _ = localDB.ProjectToolResultImagesForComparison(
				incoming, localDB.ToolResultImages(),
			)
		}
		if len(incoming) != len(existing) {
			return false
		}
		for i, in := range incoming {
			if !sameToolCalls(existing[i].ToolCalls, in.ToolCalls) {
				return false
			}
		}
		return true
	}
}

func sameToolCalls(existing, incoming []db.ToolCall) bool {
	if len(existing) != len(incoming) {
		return false
	}
	for i, in := range incoming {
		a := existing[i]
		if a.ToolName != in.ToolName || a.Category != in.Category ||
			a.InputJSON != in.InputJSON || a.ResultContent != in.ResultContent ||
			a.ResultContentLength != in.ResultContentLength ||
			len(a.ResultEvents) != len(in.ResultEvents) {
			return false
		}
		for j, ev := range in.ResultEvents {
			if a.ResultEvents[j].Status != ev.Status ||
				a.ResultEvents[j].ContentLength != ev.ContentLength ||
				a.ResultEvents[j].Content != ev.Content {
				return false
			}
		}
	}
	return true
}

// compareSyncedPrefix reports whether the export still starts with the
// archived messages and which archived rows the export completes: a result
// that was empty when archived and is filled now, archived text the export
// completes or that is an earlier rendering of the same message
// (db.CompletesStoredText), a missing model, or (with sync) missing
// source identities. It compares turn fields, conflicting source IDs (with
// sync), text and length, and each archived call's name, category, and
// whether its result is empty.
func compareSyncedPrefix(
	existing, incoming []db.Message, sync bool,
) (completed []int, ok bool) {
	if len(existing) != len(incoming) {
		return nil, false
	}
	for i := range existing {
		a, b := existing[i], incoming[i]
		if !sameTurn(a, b) || sync && a.SourceUUID != "" && b.SourceUUID != "" && a.SourceUUID != b.SourceUUID {
			return nil, false
		}
		replaceText := db.CompletesStoredText(a.Content, b) ||
			a.Content == "" && b.Role == "user" && strings.HasPrefix(b.SessionID, "chatgpt:") && strings.HasPrefix(b.Content, "[Attachment: ")
		if !replaceText && (sync || !db.RestoresImages(b.Content, a.Content) && !db.RestoresImages(parser.NormalizeUnicode(b.Content), a.Content)) &&
			(a.Content != b.Content || a.ContentLength != b.ContentLength) {
			return nil, false
		}
		if len(incoming[i].ToolCalls) < len(existing[i].ToolCalls) {
			return nil, false
		}
		fill := missingChatGPTRequest(a, b)
		for j, tc := range existing[i].ToolCalls {
			in := incoming[i].ToolCalls[j]
			if tc.ToolName != in.ToolName || tc.Category != in.Category {
				return nil, false
			}
			if in.InputJSON != "" && tc.InputJSON != in.InputJSON {
				if tc.ToolName == "code_interpreter" && tc.InputJSON != "" {
					return nil, false
				}
				fill = fill || tc.InputJSON == ""
			}
			if emptyToolResult(tc) && !emptyToolResult(in) {
				fill = true
			}
		}
		if fill || replaceText || b.Model != "" && a.Model == "" || sync && missingSourceIdentity(a, b) {
			completed = append(completed, i)
		}
	}
	return completed, true
}

// Older ChatGPT imports kept tool requests as assistant text without a call.
func missingChatGPTRequest(a, b db.Message) bool {
	return strings.HasPrefix(b.SessionID, "chatgpt:") && chatGPTTextMoved(b.Content, b.PriorContent) &&
		len(b.ToolCalls) > len(a.ToolCalls) && db.CompletesStoredText(a.Content, b)
}

// chatGPTTextMoved reports whether a row's earlier text moved into a tool call,
// leaving at most the images that followed it.
func chatGPTTextMoved(content, prior string) bool {
	return content == "" || strings.HasSuffix(prior, "\n\n"+content)
}

func missingSourceIdentity(archived, incoming db.Message) bool {
	return archived.SourceUUID == "" && incoming.SourceUUID != "" ||
		archived.SourceParentUUID == "" && incoming.SourceParentUUID != ""
}

func emptyToolResult(tc db.ToolCall) bool {
	return tc.ResultContent == "" && tc.ResultContentLength == 0
}

func strPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func timeStr(t time.Time) *string {
	if t.IsZero() {
		return nil
	}
	s := t.UTC().Format(time.RFC3339Nano)
	return &s
}

func convertToolCalls(
	sessionID string, parsed []parser.ParsedToolCall,
) []db.ToolCall {
	if len(parsed) == 0 {
		return nil
	}
	calls := make([]db.ToolCall, len(parsed))
	for i, tc := range parsed {
		filePath := tc.FilePath
		if filePath == "" {
			filePath = parser.ResolveFilePathFromJSON(tc.InputJSON)
		}
		calls[i] = db.ToolCall{
			SessionID: sessionID,
			ToolName:  tc.ToolName,
			Category:  tc.Category,
			ToolUseID: tc.ToolUseID,
			InputJSON: tc.InputJSON,
			FilePath:  filePath,
			SkillName: tc.SkillName,
		}
		// Map execution output from ResultEvents to
		// ResultContent for display in the UI.
		for _, ev := range tc.ResultEvents {
			if ev.Content != "" {
				calls[i].ResultContent = ev.Content
				calls[i].ResultContentLength = len(ev.Content)
				break
			}
		}
	}
	return calls
}
