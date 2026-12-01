package importer

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/parser"
)

func TestSyncBrowserDetailFailures(t *testing.T) {
	for _, provider := range []string{"ChatGPT", "ClaudeAI", "Gemini", "Grok"} {
		for _, allFail := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/allFail=%t", provider, allFail), func(t *testing.T) {
				d := testDB(t)
				count := 3
				if allFail {
					count = 20
				}
				ids := make([]string, count)
				for i := range ids {
					ids[i] = fmt.Sprintf("%08x-0000-4000-8000-000000000000", i+1)
					if provider == "Gemini" {
						ids[i] = fmt.Sprintf("c_%016x", i+1)
					}
				}
				calls := map[string]int{}
				fetch := func(ctx context.Context, path string) (BrowserResponse, error) {
					for i, id := range ids {
						var detail string
						switch provider {
						case "ChatGPT":
							detail = chatGPTRequest(chatGPTDetailRequest, id, 0, false)
						case "ClaudeAI":
							detail = "/chat_conversations/" + id + "?"
						case "Gemini":
							detail = geminiRequest(geminiDetailRequest, id, "")
						case "Grok":
							detail = grokRequest(grokResponsesRequest, id, "")
						}
						if (provider == "ClaudeAI" && strings.Contains(path, detail)) || (provider != "ClaudeAI" && path == detail) {
							calls[id]++
							if allFail || i < 2 {
								status := 400
								if provider == "ChatGPT" {
									status = 403
								}
								return BrowserResponse{Status: status}, nil
							}
							switch provider {
							case "ChatGPT":
								return BrowserResponse{Status: 200, Body: []byte(strings.ReplaceAll(chatGPTSyncDetail(1, false, "Question"), chatGPTSyncID, id))}, nil
							case "ClaudeAI":
								return BrowserResponse{Status: 200, Body: []byte(strings.ReplaceAll(syncDetail, "22222222-2222-4222-8222-222222222222", id))}, nil
							case "Gemini":
								return BrowserResponse{Status: 200, Body: geminiRPCBody(t, geminiDetailRPC, []any{[]any{geminiSyncTurn("1", "Question", "Answer", 1790000000)}, nil, nil, []any{}})}, nil
							case "Grok":
								return BrowserResponse{Status: 200, Body: grokFixture(t, "responses-linear.json")}, nil
							}
						}
					}
					switch provider {
					case "ChatGPT":
						if path == chatGPTRequest(chatGPTListRequest, "", 0, true) {
							return BrowserResponse{Status: 200, Body: []byte(`{"items":[],"total":0}`)}, nil
						}
						items := make([]string, count)
						for i, id := range ids {
							items[i] = fmt.Sprintf(`{"id":%q,"update_time":1}`, id)
						}
						return BrowserResponse{Status: 200, Body: []byte(fmt.Sprintf(`{"items":[%s],"total":%d}`, strings.Join(items, ","), count))}, nil
					case "ClaudeAI":
						items := make([]string, count)
						for i, id := range ids {
							items[i] = strings.ReplaceAll(syncSummary, "22222222-2222-4222-8222-222222222222", id)
						}
						return syncOneFetch(t, strings.Join(items, ","), nil)(ctx, path)
					case "Gemini":
						items := make([]any, count)
						for i, id := range ids {
							items[i] = []any{id, "Chat", nil, nil, nil, []any{1790000000, 0}}
						}
						return BrowserResponse{Status: 200, Body: geminiRPCBody(t, geminiListRPC, []any{nil, nil, items})}, nil
					case "Grok":
						items := make([]string, count)
						for i, id := range ids {
							items[i] = fmt.Sprintf(`{"conversationId":%q,"title":"Chat","modifyTime":"2026-10-21T08:00:00Z"}`, id)
						}
						return BrowserResponse{Status: 200, Body: []byte(fmt.Sprintf(`{"conversations":[%s]}`, strings.Join(items, ",")))}, nil
					}
					panic("unknown provider")
				}
				var syncFn func(context.Context, BrowserSyncStore, BrowserFetch, BrowserSyncOptions, *ImportCallbacks) (ImportStats, error)
				var agent parser.AgentType
				switch provider {
				case "ChatGPT":
					syncFn, agent = syncChatGPT, chatGPTPlatform().Agent
				case "ClaudeAI":
					syncFn, agent = syncClaudeAI, claudeAIPlatform().Agent
				case "Gemini":
					syncFn, agent = syncGeminiApps, geminiAppsPlatform().Agent
				case "Grok":
					syncFn, agent = syncGrokWeb, grokWebPlatform().Agent
				}
				stats, err := syncFn(t.Context(), d, fetch, BrowserSyncOptions{}, nil)
				if allFail {
					require.Error(t, err)
					assert.Len(t, calls, 5)
					assert.Equal(t, 5, stats.Errors)
					return
				}
				require.NoError(t, err)
				assert.Equal(t, 1, stats.Imported)
				assert.Equal(t, 2, stats.Errors)
				assert.Len(t, stats.Refusals, 2)
				for _, id := range ids[:2] {
					_, exists, err := d.GetProviderStatHash(t.Context(), agent, string(agent)+":"+id)
					require.NoError(t, err)
					assert.False(t, exists)
				}
				_, err = syncFn(t.Context(), d, fetch, BrowserSyncOptions{}, nil)
				require.NoError(t, err)
				assert.Equal(t, 2, calls[ids[0]])
				assert.Equal(t, 2, calls[ids[1]])
			})
		}
	}
}
