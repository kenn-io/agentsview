package importer

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/jsonutil"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/webchat"
)

// The Gemini allowlist names the two read-only batchexecute RPCs. The
// extension's gemini_fetch.js turns each named parameter into the RPC's
// f.req argument and adds the page's request token, so the shapes are not
// literal URLs.
var geminiAppsRequests = browserRequests(parser.AgentGeminiApps)

const (
	geminiListRequest = iota
	geminiDetailRequest
)

const (
	geminiListRPC   = "MaZiqc"
	geminiDetailRPC = "hNvQHb"
)

// errGeminiRejected marks one conversation that Gemini refused to return.
var errGeminiRejected = errors.New("request rejected by Gemini")

// geminiDetailGap delays each conversation page request by 3 s with jitter,
// the same pacing as ChatGPT. Tests set it to zero to disable pacing.
var geminiDetailGap = 3 * time.Second

func geminiRequest(shape int, chat, cursor string) string {
	return browserRequest(geminiAppsRequests, shape, "{chat}", url.QueryEscape(chat), "{cursor}", url.QueryEscape(cursor))
}

func geminiAppsPlatform() BrowserPlatform {
	return BrowserPlatform{
		Agent: parser.AgentGeminiApps, Label: "Gemini", StopOnRateLimit: true,
		AuthRequired: func(status int, _ []byte) bool { return status == 401 },
		Sync:         syncGeminiApps,
	}
}

// geminiRPCPayload unwraps one batchexecute response: an anti-JSON prefix,
// length lines, and chunks whose "wrb.fr" entry for rpc carries the payload
// as a JSON string.
func geminiRPCPayload(platform BrowserPlatform, body []byte, rpc string) (jsontext.Value, error) {
	text := strings.TrimPrefix(strings.TrimSpace(string(body)), ")]}'")
	for line := range strings.SplitSeq(text, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "[") {
			continue
		}
		var entries []jsontext.Value
		if jsonutil.Unmarshal([]byte(line), &entries) != nil {
			continue
		}
		for _, entry := range entries {
			var fields []jsontext.Value
			if jsonutil.Unmarshal(entry, &fields) != nil || len(fields) < 3 {
				continue
			}
			var kind, id string
			if jsonutil.Unmarshal(fields[0], &kind) != nil || kind != "wrb.fr" ||
				jsonutil.Unmarshal(fields[1], &id) != nil || id != rpc {
				continue
			}
			payload, err := decodeGeminiRPCPayloadString(fields[2])
			if err != nil || payload == "" {
				// A null payload is Gemini refusing the call.
				return nil, errGeminiRejected
			}
			value := jsontext.Value(payload)
			if !jsonutil.IsValid(value) {
				return nil, platform.wrap(ErrBrowserFormat)
			}
			return value, nil
		}
	}
	return nil, platform.wrap(ErrBrowserFormat)
}

// decodeGeminiRPCPayloadString decodes the outer JSON string wrapping an inner
// Gemini batchexecute JSON payload. When the outer string is clean UTF-8, it
// decodes directly. When the outer string contains raw invalid UTF-8 bytes or
// lone UTF-16 surrogates, each damaged unit is emitted as a JSON lone-surrogate
// invalid UTF-8 byte (0xff) inside the inner JSON text so identifier
// validation still rejects damaged IDs (and cannot pair with an adjacent inner
// surrogate escape) while tolerant content decoding still replaces damaged
// text with U+FFFD.
func decodeGeminiRPCPayloadString(raw jsontext.Value) (string, error) {
	if raw.Kind() != '"' {
		return "", errGeminiRejected
	}
	if raw.IsValid() {
		var payload string
		if err := jsonutil.Unmarshal(raw, &payload); err != nil {
			return "", err
		}
		return payload, nil
	}
	if !jsonutil.IsValid(raw) || len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return "", errGeminiRejected
	}
	body := raw[1 : len(raw)-1]
	var out strings.Builder
	out.Grow(len(body))
	for i := 0; i < len(body); {
		c := body[i]
		if c == '\\' && i+1 < len(body) {
			switch body[i+1] {
			case '"', '\\', '/':
				out.WriteByte(body[i+1])
				i += 2
			case 'b':
				out.WriteByte('\b')
				i += 2
			case 'f':
				out.WriteByte('\f')
				i += 2
			case 'n':
				out.WriteByte('\n')
				i += 2
			case 'r':
				out.WriteByte('\r')
				i += 2
			case 't':
				out.WriteByte('\t')
				i += 2
			case 'u':
				if i+6 <= len(body) {
					v, err := strconv.ParseUint(string(body[i+2:i+6]), 16, 16)
					if err == nil {
						r := rune(v)
						if utf16.IsSurrogate(r) {
							if r >= 0xD800 && r <= 0xDBFF && i+12 <= len(body) && body[i+6] == '\\' && body[i+7] == 'u' {
								if low, err := strconv.ParseUint(string(body[i+8:i+12]), 16, 16); err == nil && low >= 0xDC00 && low <= 0xDFFF {
									out.WriteRune(utf16.DecodeRune(r, rune(low)))
									i += 12
									continue
								}
							}
							out.WriteByte(0xff)
							i += 6
							continue
						}
						out.WriteRune(r)
						i += 6
						continue
					}
				}
				return "", errGeminiRejected
			default:
				return "", errGeminiRejected
			}
			continue
		}
		if c < utf8.RuneSelf {
			out.WriteByte(c)
			i++
			continue
		}
		r, size := utf8.DecodeRune(body[i:])
		if r == utf8.RuneError && size == 1 {
			out.WriteByte(0xff)
			i++
			continue
		}
		out.WriteRune(r)
		i += size
	}
	return out.String(), nil
}

// geminiPage reads the cursor at index 1 and the array at index items.
func geminiPage(platform BrowserPlatform, payload jsontext.Value, items int) (jsontext.Value, string, error) {
	var page []jsontext.Value
	if jsonutil.Unmarshal(payload, &page) != nil {
		return nil, "", platform.wrap(ErrBrowserFormat)
	}
	var cursor string
	if len(page) > 1 {
		_ = jsonutil.Unmarshal(page[1], &cursor)
	}
	if len(page) <= items || string(page[items]) == "null" {
		return jsontext.Value("[]"), cursor, nil
	}
	if page[items].Kind() != '[' {
		return nil, "", platform.wrap(ErrBrowserFormat)
	}
	return page[items], cursor, nil
}

type geminiChat struct {
	id, title string
	updated   jsontext.Value
	updatedAt time.Time
}

// Positions inside one Gemini Apps list entry.
const (
	geminiChatID      = 0
	geminiChatTitle   = 1
	geminiChatUpdated = 5
)

func geminiListEntry(raw jsontext.Value) (geminiChat, bool) {
	var fields []jsontext.Value
	if jsonutil.Unmarshal(raw, &fields) != nil || len(fields) <= geminiChatUpdated {
		return geminiChat{}, false
	}
	var rawID jsonutil.StrictString
	if jsonutil.Unmarshal(fields[geminiChatID], &rawID) != nil || !webchat.ValidGeminiAppsChatID(string(rawID)) {
		return geminiChat{}, false
	}
	chat := geminiChat{id: string(rawID)}
	_ = jsonutil.Unmarshal(fields[geminiChatTitle], &chat.title)
	// An unreadable update time leaves updatedAt zero instead of dropping the
	// chat: freshness then cannot see list changes, and the pending rule
	// treats the chat as recently updated.
	if updatedAt, ok := webchat.GeminiAppsTime(fields[geminiChatUpdated]); ok {
		chat.updated, chat.updatedAt = fields[geminiChatUpdated], updatedAt
	}
	return chat, true
}

// syncGeminiApps imports new and changed Gemini Apps conversations.
func syncGeminiApps(ctx context.Context, store BrowserSyncStore, fetch BrowserFetch, opts BrowserSyncOptions, cb *ImportCallbacks) (stats ImportStats, retErr error) {
	platform := geminiAppsPlatform()
	seen := make(map[string]struct{})
	runner := newBrowserSync(store, platform, &stats, opts, cb)
	runner.refused = errGeminiRejected
	// A page with no chats or a cursor seen before would loop forever. Paging
	// has no count limit, so a long list still finishes.
	cursor, cursors := "", map[string]struct{}{"": {}}
	for {
		raw, err := fetchBrowser(ctx, platform, fetch, geminiRequest(geminiListRequest, "", cursor))
		if err != nil {
			return stats, err
		}
		payload, err := geminiRPCPayload(platform, raw, geminiListRPC)
		if err != nil {
			return stats, err
		}
		items, next, err := geminiPage(platform, payload, 2)
		if err != nil {
			return stats, err
		}
		var entries []jsontext.Value
		if err := jsonutil.Unmarshal(items, &entries); err != nil {
			return stats, platform.wrap(ErrBrowserFormat)
		}
		for _, item := range entries {
			if err := ctx.Err(); err != nil {
				return stats, err
			}
			chat, ok := geminiListEntry(item)
			if !ok {
				stats.Errors++
				cb.progress(stats)
				continue
			}
			if _, ok := seen[chat.id]; ok {
				continue
			}
			seen[chat.id] = struct{}{}
			err := runner.conversation(ctx, "gemini-apps:"+chat.id, browserConversation{
				freshness: func(session *db.Session) uint64 {
					marker := ""
					if !chat.updatedAt.IsZero() {
						marker = strconv.FormatInt(chat.updatedAt.UnixNano(), 10)
					}
					return browserFreshness(marker, session)
				},
				fetch: func(ctx context.Context) ([]byte, error) {
					return fetchGeminiConversation(ctx, platform, fetch, chat)
				},
				parse: func(detail []byte) (parser.ParseResult, error) {
					result, err := webchat.ParseGeminiAppsWebConversation(detail)
					if errors.Is(err, webchat.ErrGeminiAppsWebFormat) {
						err = platform.wrap(ErrBrowserFormat)
					}
					return result, err
				},
				write: func(ctx context.Context, store archivedb.Store, result parser.ParseResult) (importStatus, error) {
					return syncKeepingHistory(ctx, store, result, nil)
				},
				// A reply that never completes stops being refetched once the
				// chat has been quiet for a day.
				pending: func(detail []byte) bool {
					return webchat.GeminiAppsWebPending(detail) && recentlyUpdated(chat.updatedAt, opts.now())
				},
			})
			if err != nil {
				return stats, err
			}
		}
		if next == "" || len(entries) == 0 {
			break
		}
		if _, ok := cursors[next]; ok {
			return stats, errors.New("the Gemini chat list repeated a page")
		}
		cursor, cursors[next] = next, struct{}{}
	}
	return stats, runner.formatErr
}

// fetchGeminiConversation follows the turn cursor and assembles the pages
// for parser.ParseGeminiAppsWebConversation. The assembled conversation has
// the same limit as a single response, which also bounds its page count.
func fetchGeminiConversation(ctx context.Context, platform BrowserPlatform, fetch BrowserFetch, chat geminiChat) ([]byte, error) {
	conv := webchat.GeminiAppsWebConversation{ID: chat.id, Title: chat.title, UpdatedAt: chat.updated}
	size, cursor, cursors := 0, "", map[string]struct{}{"": {}}
	for {
		if err := waitBrowserGap(ctx, geminiDetailGap); err != nil {
			return nil, err
		}
		raw, err := fetchBrowser(ctx, platform, fetch, geminiRequest(geminiDetailRequest, chat.id, cursor))
		if err != nil {
			return nil, err
		}
		payload, err := geminiRPCPayload(platform, raw, geminiDetailRPC)
		if err != nil {
			return nil, err
		}
		turns, next, err := geminiPage(platform, payload, 0)
		if err != nil {
			return nil, err
		}
		if err := webchat.ValidateGeminiAppsWebTurns(turns); err != nil {
			return nil, platform.wrap(ErrBrowserFormat)
		}
		if size += len(turns); size > BrowserResponseLimit {
			return nil, platform.wrap(ErrBrowserResponseTooLarge)
		}
		conv.Turns = append(conv.Turns, turns)
		// A page with no turns ends the conversation even when it names a
		// cursor; following it could request empty pages without end.
		if next == "" || emptyJSONArray(turns) {
			break
		}
		if _, ok := cursors[next]; ok {
			return nil, fmt.Errorf("the Gemini conversation %s repeated a page", chat.id)
		}
		cursor, cursors[next] = next, struct{}{}
	}
	return jsonutil.Marshal(conv)
}

// emptyJSONArray reports whether value is an array with no elements.
func emptyJSONArray(value jsontext.Value) bool {
	var items []jsontext.Value
	return jsonutil.Unmarshal(value, &items) == nil && len(items) == 0
}
