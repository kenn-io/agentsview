package importer

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSyncBrowserAdjacentFailures(t *testing.T) {
	tests := []struct {
		name     string
		platform BrowserPlatform
		id       func(int) string
		detail   func(string) string
		failure  int
		fetch    func(*testing.T, []string) BrowserFetch
	}{
		{
			name: "Claude.ai", platform: claudeAIPlatform(), id: browserTestID, failure: 400,
			detail: func(id string) string { return "/chat_conversations/" + id + "?" },
			fetch: func(t *testing.T, ids []string) BrowserFetch {
				t.Helper()
				var summaries []string
				for _, id := range ids {
					summaries = append(summaries, strings.ReplaceAll(syncSummary, "22222222-2222-4222-8222-222222222222", id))
				}
				list := syncOneFetch(t, strings.Join(summaries, ","), nil)
				return func(ctx context.Context, path string) (BrowserResponse, error) {
					for _, id := range ids {
						if strings.Contains(path, "/chat_conversations/"+id+"?") {
							return BrowserResponse{Status: 200, Body: []byte(strings.ReplaceAll(syncDetail, "22222222-2222-4222-8222-222222222222", id))}, nil
						}
					}
					return list(ctx, path)
				}
			},
		},
		{
			name: "ChatGPT", platform: chatGPTPlatform(), id: browserTestID, failure: 403,
			detail: func(id string) string { return chatGPTRequest(chatGPTDetailRequest, id, 0, false) },
			fetch: func(t *testing.T, ids []string) BrowserFetch {
				t.Helper()
				var items []string
				for _, id := range ids {
					items = append(items, fmt.Sprintf(`{"id":%q,"update_time":1}`, id))
				}
				return func(_ context.Context, path string) (BrowserResponse, error) {
					if path == chatGPTRequest(chatGPTListRequest, "", 0, true) {
						return BrowserResponse{Status: 200, Body: []byte(`{"items":[],"total":0}`)}, nil
					}
					if path == chatGPTRequest(chatGPTListRequest, "", 0, false) {
						return BrowserResponse{Status: 200, Body: []byte(fmt.Sprintf(`{"items":[%s],"total":%d}`, strings.Join(items, ","), len(items)))}, nil
					}
					for _, id := range ids {
						if path == chatGPTRequest(chatGPTDetailRequest, id, 0, false) {
							return BrowserResponse{Status: 200, Body: []byte(strings.ReplaceAll(chatGPTSyncDetail(1, false, "Question"), chatGPTSyncID, id))}, nil
						}
					}
					require.FailNow(t, "unexpected ChatGPT request", path)
					return BrowserResponse{}, nil
				}
			},
		},
		{
			name: "Gemini", platform: geminiAppsPlatform(), id: func(i int) string { return fmt.Sprintf("c_%016x", i) }, failure: 400,
			detail: func(id string) string { return geminiRequest(geminiDetailRequest, id, "") },
			fetch: func(t *testing.T, ids []string) BrowserFetch {
				t.Helper()
				var entries []any
				for _, id := range ids {
					entries = append(entries, []any{id, "Chat", nil, nil, nil, []any{1790000000, 0}})
				}
				fake := &geminiFake{t: t, pages: map[string][]byte{geminiRequest(geminiListRequest, "", ""): geminiRPCBody(t, geminiListRPC, []any{nil, nil, entries})}}
				for _, id := range ids {
					fake.pages[geminiRequest(geminiDetailRequest, id, "")] = geminiRPCBody(t, geminiDetailRPC, []any{[]any{geminiSyncTurn("1", "Question", "Answer", 1790000000)}, nil, nil, []any{}})
				}
				return fake.fetch
			},
		},
		{
			name: "Grok", platform: grokWebPlatform(), id: browserTestID, failure: 400,
			detail: func(id string) string { return grokRequest(grokResponsesRequest, id, "") },
			fetch: func(t *testing.T, ids []string) BrowserFetch {
				t.Helper()
				var items []string
				for _, id := range ids {
					items = append(items, fmt.Sprintf(`{"conversationId":%q,"title":"Chat","modifyTime":"2026-10-21T08:00:00Z"}`, id))
				}
				fake := &grokFake{t: t, pages: map[string][]byte{grokRequest(grokListRequest, "", ""): []byte(fmt.Sprintf(`{"conversations":[%s]}`, strings.Join(items, ",")))}}
				for _, id := range ids {
					fake.pages[grokRequest(grokResponsesRequest, id, "")] = grokFixture(t, "responses-linear.json")
				}
				return fake.fetch
			},
		},
	}
	for _, tt := range tests {
		for _, allFail := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/allFail=%t", tt.name, allFail), func(t *testing.T) {
				d := testDB(t)
				count := 3
				if allFail {
					count = 20
				}
				ids := make([]string, count)
				for i := range ids {
					ids[i] = tt.id(i + 1)
				}
				fetch := tt.fetch(t, ids)
				calls := map[string]int{}
				wrapped := func(ctx context.Context, path string) (BrowserResponse, error) {
					for i, id := range ids {
						if strings.Contains(path, tt.detail(id)) {
							calls[id]++
							if allFail || i < 2 {
								return BrowserResponse{Status: tt.failure}, nil
							}
						}
					}
					return fetch(ctx, path)
				}
				stats, err := tt.platform.Sync(t.Context(), d, wrapped, BrowserSyncOptions{}, nil)
				if allFail {
					require.Error(t, err)
					assert.Len(t, calls, browserFailureLimit)
					for _, id := range ids[:browserFailureLimit] {
						assert.Equal(t, 1, calls[id])
					}
					assert.Equal(t, browserFailureLimit, stats.Errors)
					return
				}
				require.NoError(t, err)
				assert.Equal(t, 1, stats.Imported)
				assert.Equal(t, 2, stats.Errors)
				assert.Len(t, stats.Refusals, 2)
				for _, id := range ids[:2] {
					_, exists, err := d.GetProviderStatHash(t.Context(), tt.platform.Agent, string(tt.platform.Agent)+":"+id)
					require.NoError(t, err)
					assert.False(t, exists)
				}
				_, err = tt.platform.Sync(t.Context(), d, wrapped, BrowserSyncOptions{}, nil)
				require.NoError(t, err)
				assert.Equal(t, 2, calls[ids[0]])
				assert.Equal(t, 2, calls[ids[1]])
			})
		}
	}
}

func browserTestID(i int) string { return fmt.Sprintf("%08x-0000-4000-8000-000000000000", i) }
