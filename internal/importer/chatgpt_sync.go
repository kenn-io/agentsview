package importer

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/webchat"
)

var chatGPTRequests = browserRequests(parser.AgentChatGPT)

const (
	chatGPTListRequest = iota
	chatGPTDetailRequest
	chatGPTProjectListRequest
)

// The list and detail endpoints stamp update_time independently; one real capture showed detail 0.68 s later.
const (
	chatGPTUpdateSkew = 5 * time.Second
	chatGPTQuietAge   = 24 * time.Hour
)

func chatGPTRequest(shape int, conversation string, offset int, archived bool) string {
	return browserRequest(chatGPTRequests, shape,
		"{conversation}", url.PathEscape(conversation), "{offset}", strconv.Itoa(offset), "{archived}", strconv.FormatBool(archived))
}

func chatGPTPlatform() BrowserPlatform {
	return BrowserPlatform{
		Agent: parser.AgentChatGPT, Label: "ChatGPT", StopOnRateLimit: true,
		AuthRequired: func(status int, _ []byte) bool { return status == 401 },
		Sync:         syncChatGPT,
	}
}

// A quiet conversation's list timestamp can trail the detail timestamp for
// days. A successfully stored detail that is newer than that old list entry
// can still be cached against the list timestamp for subsequent syncs.
func canCacheChatGPTDetail(listUpdatedAt, detailUpdatedAt, syncStartedAt time.Time) bool {
	if listUpdatedAt.IsZero() || detailUpdatedAt.IsZero() {
		return false
	}
	skew := detailUpdatedAt.Sub(listUpdatedAt)
	if skew.Abs() <= chatGPTUpdateSkew {
		return true
	}
	return skew > 0 && !detailUpdatedAt.After(syncStartedAt.Add(-chatGPTQuietAge))
}

func chatGPTFreshness(updatedAt time.Time, session *db.Session) uint64 {
	marker := strconv.FormatInt(updatedAt.UnixMilli(), 10)
	// Refetch chats cached before tool requests were separated from replies.
	return browserFreshness(marker+":tool-requests", session)
}

// chatGPTDetailGap spaces detail request starts by 3 s with jitter.
// Tests set it to zero to disable pacing.
var chatGPTDetailGap = 3 * time.Second

func paceChatGPTDetails(fetch BrowserFetch, gap time.Duration) BrowserFetch {
	var next time.Time
	return func(ctx context.Context, path string) (BrowserResponse, error) {
		if err := waitBrowserDelay(ctx, time.Until(next)); err != nil {
			return BrowserResponse{}, err
		}
		if err := ctx.Err(); err != nil {
			return BrowserResponse{}, err
		}
		next = time.Now().Add(jitteredBrowserGap(gap))
		return fetch(ctx, path)
	}
}

// syncChatGPT appends new turns and replaces edited conversation branches.
func syncChatGPT(ctx context.Context, store BrowserSyncStore, fetch BrowserFetch, opts BrowserSyncOptions, cb *ImportCallbacks) (stats ImportStats, retErr error) {
	syncStartedAt := time.Now()
	platform := chatGPTPlatform()
	runner := newBrowserSync(store, platform, &stats, opts, cb)
	fetchDetail := paceChatGPTDetails(fetch, chatGPTDetailGap)
	syncOne := func(id string, updatedAt time.Time) error {
		sessionID := "chatgpt:" + id
		return runner.conversation(ctx, sessionID, browserConversation{
			freshness: func(session *db.Session) uint64 { return chatGPTFreshness(updatedAt, session) },
			fetch: func(ctx context.Context) ([]byte, error) {
				return fetchBrowser(ctx, platform, fetchDetail, chatGPTRequest(chatGPTDetailRequest, id, 0, false))
			},
			parse: func(detail []byte) (parser.ParseResult, error) {
				return parseChatGPTSyncConversation(platform, detail, sessionID)
			},
			write: syncChatGPTConversation,
			matches: func(_ []byte, result parser.ParseResult) bool {
				return canCacheChatGPTDetail(updatedAt, result.Session.EndedAt, syncStartedAt)
			},
		})
	}
	visitItems := func(visit func(string, time.Time) error) func([]jsontext.Value) error {
		return func(items []jsontext.Value) error {
			for _, item := range items {
				if err := ctx.Err(); err != nil {
					return err
				}
				var marker struct {
					ID        string         `json:"id"`
					UpdatedAt jsontext.Value `json:"update_time"`
				}
				parseErr := json.Unmarshal(item, &marker, jsontext.AllowInvalidUTF8(true))
				_, uuidErr := uuid.Parse(marker.ID)
				updatedAt, validTime := chatGPTUpdateTime(marker.UpdatedAt)
				if parseErr != nil || uuidErr != nil || !validTime {
					stats.Errors++
					cb.progress(stats)
					continue
				}
				if err := visit(marker.ID, updatedAt); err != nil {
					return err
				}
			}
			return nil
		}
	}
	if len(opts.ChatGPTProjects) == 0 {
		seen := make(map[string]bool)
		visit := visitItems(func(id string, updatedAt time.Time) error {
			if seen[id] {
				return nil
			}
			seen[id] = true
			return syncOne(id, updatedAt)
		})
		if err := syncChatGPTRegularPages(ctx, platform, fetch, visit); err != nil {
			return stats, err
		}
		return stats, runner.formatErr
	}

	// Project and ordinary lists can report different timestamps for the same chat.
	// Use its newest marker while preserving the order in which chats first appeared.
	var order []string
	newest := make(map[string]time.Time)
	collect := visitItems(func(id string, updatedAt time.Time) error {
		previous, seen := newest[id]
		if !seen {
			order = append(order, id)
		}
		if !seen || updatedAt.After(previous) {
			newest[id] = updatedAt
		}
		return nil
	})
	// A Project the signed-in account cannot open (403) or that no longer
	// exists (404) counts as one error and does not stop the other scopes.
	var projectErrs []error
	for _, project := range opts.ChatGPTProjects {
		err := syncChatGPTProjectPages(ctx, platform, fetch, project, collect)
		if httpErr, ok := errors.AsType[*browserHTTPError](err); ok && (httpErr.status == 403 || httpErr.status == 404) {
			stats.Errors++
			cb.progress(stats)
			projectErrs = append(projectErrs, err)
			continue
		}
		if err != nil {
			return stats, err
		}
	}
	if opts.ChatGPTIncludeRegular {
		if err := syncChatGPTRegularPages(ctx, platform, fetch, collect); err != nil {
			return stats, err
		}
	}
	for _, id := range order {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		if err := syncOne(id, newest[id]); err != nil {
			return stats, err
		}
	}
	return stats, errors.Join(append(projectErrs, runner.formatErr)...)
}

func syncChatGPTRegularPages(ctx context.Context, platform BrowserPlatform, fetch BrowserFetch, visit func([]jsontext.Value) error) error {
	for _, archived := range []bool{false, true} {
		for offset := 0; ; {
			raw, err := fetchBrowser(ctx, platform, fetch, chatGPTRequest(chatGPTListRequest, "", offset, archived))
			if err != nil {
				return err
			}
			var page struct {
				Items []jsontext.Value `json:"items"`
				Total *int             `json:"total"`
			}
			if err := json.Unmarshal(raw, &page, jsontext.AllowInvalidUTF8(true)); err != nil {
				return err
			}
			if page.Items == nil {
				return errors.New("ChatGPT list had no items")
			}
			if len(page.Items) == 0 {
				break
			}
			if err := visit(page.Items); err != nil {
				return err
			}
			if page.Total != nil && offset+len(page.Items) >= *page.Total {
				break
			}
			offset += len(page.Items)
		}
	}
	return nil
}

func chatGPTProjectListPath(project, cursor string) string {
	return browserRequest(chatGPTRequests, chatGPTProjectListRequest, "{project}", project, "{cursor}", url.QueryEscape(cursor))
}

func syncChatGPTProjectPages(ctx context.Context, platform BrowserPlatform, fetch BrowserFetch, project config.ChatGPTProject, visit func([]jsontext.Value) error) error {
	if !config.ValidChatGPTProjectID(project.ID) {
		return errors.New("invalid ChatGPT Project ID")
	}
	wrapProjectErr := func(err error) error {
		return fmt.Errorf("ChatGPT Project %q (%s): %w", project.Name, project.ID, err)
	}
	cursor := "0"
	seenCursors := map[string]struct{}{cursor: {}}
	for {
		path := chatGPTProjectListPath(project.ID, cursor)
		raw, err := fetchBrowser(ctx, platform, fetch, path)
		if err != nil {
			return wrapProjectErr(err)
		}
		var page struct {
			Items  []jsontext.Value `json:"items"`
			Cursor jsontext.Value   `json:"cursor"`
		}
		if err := json.Unmarshal(raw, &page, jsontext.AllowInvalidUTF8(true)); err != nil {
			return wrapProjectErr(err)
		}
		if page.Items == nil {
			return wrapProjectErr(errors.New("list had no items"))
		}
		if len(page.Items) == 0 {
			return nil
		}
		if err := visit(page.Items); err != nil {
			return err
		}
		next, err := chatGPTProjectCursor(page.Cursor)
		if err != nil {
			return wrapProjectErr(err)
		}
		if next == "" {
			return nil
		}
		if _, exists := seenCursors[next]; exists {
			return wrapProjectErr(errors.New("repeated pagination cursor"))
		}
		seenCursors[next] = struct{}{}
		cursor = next
	}
}

func chatGPTProjectCursor(raw jsontext.Value) (string, error) {
	if len(raw) == 0 || raw.Kind() == 'n' {
		return "", nil
	}
	var value string
	if err := json.Unmarshal(raw, &value, jsontext.AllowInvalidUTF8(true)); err == nil && len(value) <= 512 {
		return value, nil
	}
	var numeric uint64
	if err := json.Unmarshal(raw, &numeric, jsontext.AllowInvalidUTF8(true)); err == nil {
		return strconv.FormatUint(numeric, 10), nil
	}
	return "", errors.New("ChatGPT Project returned an invalid pagination cursor")
}

func parseChatGPTSyncConversation(platform BrowserPlatform, detail []byte, id string) (parser.ParseResult, error) {
	var shape struct {
		Mapping        jsontext.Value `json:"mapping"`
		ConversationID string         `json:"conversation_id"`
		ID             string         `json:"id"`
	}
	if err := json.Unmarshal(detail, &shape, jsontext.AllowInvalidUTF8(true)); err == nil &&
		(shape.Mapping.Kind() != '{' || shape.ConversationID == "" && shape.ID == "") {
		return parser.ParseResult{}, platform.wrap(ErrBrowserFormat)
	}
	result, err := webchat.ParseChatGPTConversation(detail)
	if err == nil && result.Session.ID != "" && result.Session.ID != id {
		err = errors.New("ChatGPT returned a different chat")
	}
	return result, err
}

func syncChatGPTConversation(ctx context.Context, store archivedb.Store, result parser.ParseResult) (importStatus, error) {
	if err := fillChatGPTSyncStart(ctx, store, &result); err != nil {
		return importSkipped, err
	}
	if storeArchiveContent(store).UsageOnly() {
		return syncKeepingHistory(ctx, store, result, keepArchivedChatGPTModels)
	}
	archived, err := store.GetAllMessages(ctx, result.Session.ID)
	if err != nil {
		return importSkipped, err
	}
	result = alignChatGPTLegacyReplies(store, result, archived)
	keepChatGPTResultImages(&result, archived)
	msgs := identityMessages(result.Session.ID, keepChatGPTArchivedRequests(store, result.Messages, archived))
	keepArchivedChatGPTModels(msgs, archived)
	_, canonical := canonicalChatGPTConversation(store, importedSession(result.Session), msgs, archived)
	if chatGPTToolsChanged(archived, canonical) {
		status, err := replaceSyncedConversation(ctx, store, result, msgs, true)
		if errors.Is(err, db.ErrReplaceUnchanged) {
			// Length-only changes still need a write under the transcripts policy.
			err = rewriteSessionMessages(ctx, store, importedSession(result.Session), msgs)
		}
		return status, err
	}
	status, err := upsertChatGPTConversation(ctx, store, result, nil, true)
	if replaceable(err) {
		return replaceSyncedConversation(ctx, store, result, msgs, true)
	}
	if err == nil && status == importSkipped {
		// Sync also refreshes the source timestamp when the messages match.
		return refreshSyncedTimestamp(ctx, store, importedSession(result.Session))
	}
	return status, err
}

func keepArchivedChatGPTModels(msgs, archived []db.Message) {
	find := archivedChatGPTTurns(archived)
	for i := range msgs {
		if row, ok := find(msgs[i].Ordinal, msgs[i].Role, msgs[i].Timestamp); ok && row.Model != "" && row.IsSystem == msgs[i].IsSystem {
			msgs[i].Model = row.Model
		}
	}
}

// archivedChatGPTTurns finds the archived row for a turn. Voice replies that
// earlier imports omitted move later turns, so a row that isn't at the same
// position is matched by its role and time.
func archivedChatGPTTurns(archived []db.Message) func(ordinal int, role, timestamp string) (db.Message, bool) {
	type turn struct{ role, timestamp string }
	byOrdinal := make(map[int]db.Message, len(archived))
	byTurn := make(map[turn]db.Message, len(archived))
	for _, row := range archived {
		byOrdinal[row.Ordinal] = row
		if row.Timestamp != "" {
			byTurn[turn{row.Role, row.Timestamp}] = row
		}
	}
	return func(ordinal int, role, timestamp string) (db.Message, bool) {
		if row, ok := byOrdinal[ordinal]; ok && row.Role == role && row.Timestamp == timestamp {
			return row, true
		}
		row, ok := byTurn[turn{role, timestamp}]
		return row, ok
	}
}

func fillChatGPTSyncStart(ctx context.Context, store archivedb.Store, result *parser.ParseResult) error {
	if !result.Session.StartedAt.IsZero() {
		return nil
	}
	stored, err := store.GetSessionFull(ctx, result.Session.ID)
	if err != nil {
		return err
	}
	if stored != nil && stored.StartedAt != nil {
		result.Session.StartedAt, _ = db.ParseStoredTimestamp(*stored.StartedAt)
	}
	if result.Session.StartedAt.IsZero() {
		for _, message := range result.Messages {
			if !message.Timestamp.IsZero() {
				result.Session.StartedAt = message.Timestamp
				break
			}
		}
	}
	return nil
}

func chatGPTToolsChanged(archived, incoming []db.Message) bool {
	if archived == nil || incoming == nil {
		return false
	}
	for i := range min(len(archived), len(incoming)) {
		if missingChatGPTRequest(archived[i], incoming[i]) {
			continue
		}
		if !slices.EqualFunc(archived[i].ToolCalls, incoming[i].ToolCalls, func(a, b db.ToolCall) bool {
			return a.ToolName == b.ToolName && a.Category == b.Category &&
				(a.InputJSON == b.InputJSON || a.ToolName == "code_interpreter" && (a.InputJSON == "" || b.InputJSON == "")) && (emptyToolResult(a) ||
				a.ResultContent == b.ResultContent && a.ResultContentLength == b.ResultContentLength)
		}) {
			return true
		}
	}
	return false
}

var chatGPTImageLink = regexp.MustCompile(`!\[image\]\(asset://[^)]*\)`)

func keepChatGPTImages(incoming []parser.ParsedMessage, archived []db.Message) {
	find := archivedChatGPTTurns(archived)
	for i := range incoming {
		message := &incoming[i]
		clean := db.SanitizeUTF8(message.Content)
		message.ContentLength -= len(message.Content) - len(clean)
		message.Content = clean
		stored, ok := find(message.Ordinal, string(message.Role), message.Timestamp.UTC().Format(time.RFC3339Nano))
		// Generated images can change without changing the assistant text.
		// Only retain uploads on the same user turn.
		if !ok || message.Role != parser.RoleUser ||
			message.Timestamp.IsZero() || stored.SourceUUID != "" && stored.SourceUUID != message.SourceUUID ||
			stored.SourceParentUUID != "" && stored.SourceParentUUID != message.SourceParentUUID ||
			!strings.Contains(message.Content, "[image unavailable]") {
			continue
		}
		comparison := chatGPTImageLink.ReplaceAllString(stored.Content, parser.ImageUnavailable)
		if comparison == stored.Content {
			continue
		}
		content := chatGPTImageLink.ReplaceAllString(message.Content, parser.ImageUnavailable)
		if comparison != content && !db.IsTextExtension(comparison, content) {
			content = parser.NormalizeUnicode(content)
			if comparison != content && !db.IsTextExtension(comparison, content) {
				continue
			}
			message.Content = parser.NormalizeUnicode(message.Content)
		}
		fillChatGPTImages(message, chatGPTImage.FindAllString(stored.Content, -1))
	}
}

// keepChatGPTResultImages carries over archived images, also finding messages
// that were archived before voice transcripts were read, and updates the
// session's first message to match.
func keepChatGPTResultImages(result *parser.ParseResult, archived []db.Message) {
	keepChatGPTImages(result.Messages, archived)
	if result.ChatGPTUnvoiced != nil {
		keepChatGPTImages(result.ChatGPTUnvoiced.Messages, archived)
		copyChatGPTImages(result.Messages, result.ChatGPTUnvoiced.Messages)
	}
	for _, message := range result.Messages {
		if message.Role == parser.RoleUser && !message.IsSystem && message.Content != "" {
			result.Session.FirstMessage = message.Content
			break
		}
	}
}

// keepChatGPTPromptImages restores archived images on tool requests whose
// stored text still holds the prompt, so an export without the image files can
// move the prompt into the call.
func keepChatGPTPromptImages(incoming []parser.ParsedMessage, archived []db.Message) {
	find := archivedChatGPTTurns(archived)
	for i := range incoming {
		message := &incoming[i]
		stored, ok := find(message.Ordinal, string(message.Role), message.Timestamp.UTC().Format(time.RFC3339Nano))
		if !ok || len(message.ToolCalls) == 0 ||
			!db.RestoresImages(message.PriorContent, stored.Content) &&
				!db.RestoresImages(parser.NormalizeUnicode(message.PriorContent), stored.Content) {
			continue
		}
		fillChatGPTImages(message, chatGPTImage.FindAllString(stored.Content, -1))
		message.PriorContent = stored.Content
	}
}

// Keep the archived text when moving it into a tool input would discard it.
func keepChatGPTArchivedRequests(store archivedb.Store, incoming []parser.ParsedMessage, archived []db.Message) []parser.ParsedMessage {
	transcripts := storeArchiveContent(store) == config.ArchiveContentTranscripts
	var cutoff time.Time
	if local, ok := store.(*archivedb.DB); ok {
		cutoff = local.ToolPayloadCutoff(time.Now())
	}
	if !transcripts && cutoff.IsZero() {
		return incoming
	}
	find := archivedChatGPTTurns(archived)
	for i := range incoming {
		message := &incoming[i]
		stored, ok := find(message.Ordinal, string(message.Role), message.Timestamp.UTC().Format(time.RFC3339Nano))
		if !ok || len(message.ToolCalls) == 0 || !chatGPTTextMoved(message.Content, message.PriorContent) ||
			stored.Content == "" || db.CompletesText(stored.Content, message.Content) {
			continue
		}
		if !transcripts && !db.ToolPayloadExpired(stored.Timestamp, cutoff) {
			continue
		}
		// The request is the first call with an input. Delete it only if it is new.
		at := slices.IndexFunc(message.ToolCalls, func(call parser.ParsedToolCall) bool { return call.InputJSON != "" })
		if at < 0 {
			continue
		}
		message.ToolCalls = slices.Delete(message.ToolCalls, at, at+min(1, max(0, len(message.ToolCalls)-len(stored.ToolCalls))))
		message.HasToolUse = len(message.ToolCalls) > 0
		keepChatGPTArchivedText(message, stored)
	}
	return incoming
}

// keepChatGPTArchivedText gives a request its stored text, or the export's
// when that extends it or restores the stored images.
func keepChatGPTArchivedText(message *parser.ParsedMessage, stored db.Message) {
	if db.CompletesText(stored.Content, message.PriorContent) {
		stored.Content, stored.ContentLength = message.PriorContent, len(message.PriorContent)
	}
	message.Content, message.ContentLength, message.PriorContent = stored.Content, stored.ContentLength, ""
}

var chatGPTImage = regexp.MustCompile(`\[image unavailable\]|` + chatGPTImageLink.String())

// copyChatGPTImages copies images kept in the parse without voice transcripts
// to the same messages with them. Both parses list a message's images in the
// same order; a differing count means a transcript contains the placeholder.
func copyChatGPTImages(voiced, unvoiced []parser.ParsedMessage) {
	images := make(map[string][]string, len(unvoiced))
	for _, message := range unvoiced {
		if message.SourceUUID != "" {
			images[message.SourceUUID] = chatGPTImage.FindAllString(message.Content, -1)
		}
	}
	for i := range voiced {
		message := &voiced[i]
		kept := images[message.SourceUUID]
		if message.Role != parser.RoleUser || len(kept) == 0 ||
			len(chatGPTImage.FindAllString(message.Content, -1)) != len(kept) {
			continue
		}
		fillChatGPTImages(message, kept)
	}
}

func fillChatGPTImages(message *parser.ParsedMessage, kept []string) {
	next := 0
	message.Content = chatGPTImage.ReplaceAllStringFunc(message.Content, func(image string) string {
		next++
		if image != parser.ImageUnavailable || next > len(kept) {
			return image
		}
		return kept[next-1]
	})
	message.ContentLength = len(message.Content)
}

func chatGPTUpdateTime(raw jsontext.Value) (time.Time, bool) {
	var text string
	if json.Unmarshal(raw, &text, jsontext.AllowInvalidUTF8(true)) == nil {
		if instant, err := time.Parse(time.RFC3339Nano, text); err == nil {
			return instant, true
		}
		raw = jsontext.Value(text)
	}
	var numeric float64
	if len(raw) == 0 || string(raw) == "null" || json.Unmarshal(raw, &numeric, jsontext.AllowInvalidUTF8(true)) != nil {
		return time.Time{}, false
	}
	seconds := int64(numeric)
	return time.Unix(seconds, int64((numeric-float64(seconds))*1e9)), true
}
