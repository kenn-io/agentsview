package importer

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"hash/fnv"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

var syncSummary = func() string {
	var page struct {
		Data []jsontext.Value `json:"data"`
	}
	if err := json.Unmarshal([]byte(syncAllList), &page); err != nil {
		panic(err)
	}
	return string(page.Data[0])
}()

//go:embed testdata/claude_ai_sync/detail.json
var syncDetail string

//go:embed testdata/claude_ai_sync/organizations.json
var syncOrgs string

//go:embed testdata/claude_ai_sync/list_all.json
var syncAllList string

func TestSyncClaudeAIResyncRestoresTranscript(t *testing.T) {
	const id = "claude-ai:22222222-2222-4222-8222-222222222222"
	source := testDB(t)
	details := 0
	fetch := syncOneFetch(t, syncSummary, func() (BrowserResponse, error) {
		details++
		return BrowserResponse{Status: 200, Body: []byte(syncDetail)}, nil
	})
	_, err := syncClaudeAI(t.Context(), source, fetch, BrowserSyncOptions{}, nil)
	require.NoError(t, err)
	require.NoError(t, source.Close())
	path := filepath.Join(t.TempDir(), "archive.db")
	destination, err := archivedb.Wrap(db.OpenWithArchiveContent(t.Context(), path, config.ArchiveContentUsage))
	require.NoError(t, err)
	_, err = destination.CopyOrphanedDataFrom(t.Context(), source.Path())
	require.NoError(t, err)
	before, err := destination.GetAllMessages(t.Context(), id)
	require.NoError(t, err)
	require.Equal(t, []string{""}, messageContents(before))
	require.NoError(t, destination.Close())
	destination, err = archivedb.Wrap(db.OpenWithArchiveContent(t.Context(), path, config.ArchiveContentFull))
	require.NoError(t, err)
	t.Cleanup(func() { destination.Close() })
	_, err = syncClaudeAI(t.Context(), destination, fetch, BrowserSyncOptions{}, nil)
	require.NoError(t, err)
	assert.Equal(t, 2, details)
	after, err := destination.GetAllMessages(t.Context(), id)
	require.NoError(t, err)
	assert.Equal(t, []string{"Hello", "Chosen reply"}, messageContents(after))
}

func TestSyncClaudeAIInvalidAccountSession(t *testing.T) {
	body, err := os.ReadFile("testdata/claude_ai_sync/signed_out.json")
	require.NoError(t, err)
	paths := []string{
		"/api/organizations",
		"/api/organizations/11111111-1111-4111-8111-111111111111/chat_conversations_v2?limit=50&offset=0",
		"/api/organizations/11111111-1111-4111-8111-111111111111/chat_conversations/22222222-2222-4222-8222-222222222222?tree=True&rendering_mode=messages&consistency=strong&render_all_tools=true&include_inline_comparison=true",
	}
	for stage, path := range paths {
		for _, status := range []int{401, 403, 429, 503} {
			t.Run(path+"/"+strconv.Itoa(status), func(t *testing.T) {
				d := testDB(t)
				calls := 0
				stats, err := syncClaudeAI(t.Context(), d, func(ctx context.Context, got string) (BrowserResponse, error) {
					require.Less(t, calls, len(paths))
					require.Equal(t, paths[calls], got)
					calls++
					if got == path {
						return BrowserResponse{Status: status, Body: body}, nil
					}
					if got == paths[0] {
						return BrowserResponse{Status: 200, Body: []byte(syncOrgs)}, nil
					}
					return BrowserResponse{Status: 200, Body: []byte(`{"data":[` + syncSummary + `],"has_more":false}`)}, nil
				}, BrowserSyncOptions{}, nil)
				require.ErrorIs(t, err, ErrBrowserAuthRequired)
				require.EqualError(t, err, "Claude.ai sign-in required")
				assert.Equal(t, stage+1, calls)
				assert.Zero(t, stats.Imported+stats.Errors+stats.Skipped)
				session, err := d.GetSession(t.Context(), "claude-ai:22222222-2222-4222-8222-222222222222")
				require.NoError(t, err)
				assert.Nil(t, session)
			})
		}
	}
}

func TestSyncClaudeAI(t *testing.T) {
	t.Run("installation machine", func(t *testing.T) {
		d := testDB(t)
		const machine = "installation-a"
		_, err := d.EnsureInstallationIdentity(t.Context(), machine)
		require.NoError(t, err)
		stats, err := syncClaudeAI(t.Context(), d, syncOneFetch(t, syncSummary, func() (BrowserResponse, error) {
			return BrowserResponse{Status: 200, Body: []byte(syncDetail)}, nil
		}), BrowserSyncOptions{Machine: machine}, nil)
		require.NoError(t, err)
		assert.Equal(t, 1, stats.Imported)
		assert.Zero(t, stats.Errors)
		session, err := d.GetSession(t.Context(), "claude-ai:22222222-2222-4222-8222-222222222222")
		require.NoError(t, err)
		require.NotNil(t, session)
		assert.Equal(t, machine, session.Machine)
	})
	t.Run("trashed during sync write is skipped", func(t *testing.T) {
		d := testDB(t)
		_, err := ImportClaudeAI(t.Context(), d, strings.NewReader("["+strings.Replace(syncDetail, "10:05:00.123456Z", "10:04:00Z", 1)+"]"), nil)
		require.NoError(t, err)
		stats, err := syncClaudeAI(t.Context(), trashDuringImportStore{d}, syncOneFetch(t, syncSummary, func() (BrowserResponse, error) {
			return BrowserResponse{Status: 200, Body: []byte(syncDetail)}, nil
		}), BrowserSyncOptions{}, nil)
		require.NoError(t, err)
		assert.Equal(t, 1, stats.Skipped)
		assert.Zero(t, stats.Errors)
		assert.Empty(t, stats.Refusals)
		assert.True(t, d.IsSessionTrashed(t.Context(), "claude-ai:22222222-2222-4222-8222-222222222222"))
	})
	t.Run("empty page with more fails", func(t *testing.T) {
		_, err := syncClaudeAI(t.Context(), testDB(t), func(ctx context.Context, path string) (BrowserResponse, error) {
			if path == "/api/organizations" {
				return BrowserResponse{Status: 200, Body: []byte(syncOrgs)}, nil
			}
			require.Equal(t, "/api/organizations/11111111-1111-4111-8111-111111111111/chat_conversations_v2?limit=50&offset=0", path)
			return BrowserResponse{Status: 200, Body: []byte(`{"data":[],"has_more":true}`)}, nil
		}, BrowserSyncOptions{}, nil)
		require.EqualError(t, err, "claude list returned an empty page with has_more: true")
	})
	t.Run("trash exclusion and missing detail are skipped", func(t *testing.T) {
		for _, excluded := range []bool{false, true} {
			d := testDB(t)
			require.NoError(t, d.UpsertSession(t.Context(), db.Session{ID: "claude-ai:22222222-2222-4222-8222-222222222222", Agent: "claude-ai", Project: "test", Machine: "test"}))
			require.NoError(t, d.SoftDeleteSession(t.Context(), "claude-ai:22222222-2222-4222-8222-222222222222"))
			if excluded {
				_, err := d.DeleteSessionIfTrashed(t.Context(), "claude-ai:22222222-2222-4222-8222-222222222222")
				require.NoError(t, err)
			}
			stats, err := syncClaudeAI(t.Context(), d, func(ctx context.Context, path string) (BrowserResponse, error) {
				switch path {
				case "/api/organizations":
					return BrowserResponse{Status: 200, Body: []byte(syncOrgs)}, nil
				case "/api/organizations/11111111-1111-4111-8111-111111111111/chat_conversations_v2?limit=50&offset=0":
					return BrowserResponse{Status: 200, Body: []byte(`{"data":[` + syncSummary + `],"has_more":true}`)}, nil
				case "/api/organizations/11111111-1111-4111-8111-111111111111/chat_conversations_v2?limit=50&offset=1":
					return BrowserResponse{Status: 200, Body: []byte(`{"data":[` + strings.ReplaceAll(syncSummary, "22222222-2222-4222-8222-222222222222", "22222222-2222-4222-8222-222222222223") + `],"has_more":false}`)}, nil
				default:
					require.Equal(t, "/api/organizations/11111111-1111-4111-8111-111111111111/chat_conversations/22222222-2222-4222-8222-222222222223?tree=True&rendering_mode=messages&consistency=strong&render_all_tools=true&include_inline_comparison=true", path)
					return BrowserResponse{Status: 404, Body: nil}, nil
				}
			}, BrowserSyncOptions{}, nil)
			require.NoError(t, err)
			assert.Equal(t, 2, stats.Skipped)
			assert.Zero(t, stats.Errors)
			assert.Empty(t, stats.Refusals)
		}
	})
	t.Run("overlapping pages import later chats", func(t *testing.T) {
		d := testDB(t)
		details := 0
		stats, err := syncClaudeAI(t.Context(), d, func(ctx context.Context, path string) (BrowserResponse, error) {
			switch path {
			case "/api/organizations":
				return BrowserResponse{Status: 200, Body: []byte(syncOrgs)}, nil
			case "/api/organizations/11111111-1111-4111-8111-111111111111/chat_conversations_v2?limit=50&offset=0":
				return BrowserResponse{Status: 200, Body: []byte(`{"data":[` + syncSummary + `],"has_more":true}`)}, nil
			case "/api/organizations/11111111-1111-4111-8111-111111111111/chat_conversations_v2?limit=50&offset=1":
				return BrowserResponse{Status: 200, Body: []byte(`{"data":[` + syncSummary + `,` + strings.ReplaceAll(strings.Replace(syncSummary, `"is_archived":false`, `"is_archived":true`, 1), "22222222-2222-4222-8222-222222222222", "22222222-2222-4222-8222-222222222223") + `],"has_more":true}`)}, nil
			case "/api/organizations/11111111-1111-4111-8111-111111111111/chat_conversations_v2?limit=50&offset=3":
				return BrowserResponse{Status: 200, Body: []byte(`{"data":[],"has_more":false}`)}, nil
			case "/api/organizations/11111111-1111-4111-8111-111111111111/chat_conversations/22222222-2222-4222-8222-222222222222?tree=True&rendering_mode=messages&consistency=strong&render_all_tools=true&include_inline_comparison=true":
				details++
				return BrowserResponse{Status: 200, Body: []byte(syncDetail)}, nil
			default:
				require.Equal(t, "/api/organizations/11111111-1111-4111-8111-111111111111/chat_conversations/22222222-2222-4222-8222-222222222223?tree=True&rendering_mode=messages&consistency=strong&render_all_tools=true&include_inline_comparison=true", path)
				details++
				return BrowserResponse{Status: 200, Body: []byte(strings.ReplaceAll(syncDetail, "22222222-2222-4222-8222-222222222222", "22222222-2222-4222-8222-222222222223"))}, nil
			}
		}, BrowserSyncOptions{}, nil)
		require.NoError(t, err)
		assert.Equal(t, 2, stats.Imported)
		assert.Equal(t, 1, stats.Skipped)
		assert.Equal(t, 2, details)
		messages, err := d.GetAllMessages(t.Context(), "claude-ai:22222222-2222-4222-8222-222222222223")
		require.NoError(t, err)
		require.Len(t, messages, 2)
		assert.Equal(t, "Chosen reply", messages[1].Content)
	})
	t.Run("missing data fails", func(t *testing.T) {
		for _, page := range []string{`{}`, `{"items":[]}`, `{"conversations":[]}`, `{"results":[]}`} {
			d := testDB(t)
			_, err := syncClaudeAI(t.Context(), d, func(ctx context.Context, path string) (BrowserResponse, error) {
				if path == "/api/organizations" {
					return BrowserResponse{Status: 200, Body: []byte(syncOrgs)}, nil
				}
				require.Equal(t, "/api/organizations/11111111-1111-4111-8111-111111111111/chat_conversations_v2?limit=50&offset=0", path)
				return BrowserResponse{Status: 200, Body: []byte(page)}, nil
			}, BrowserSyncOptions{}, nil)
			require.EqualError(t, err, "claude list had no data")
		}
	})
	t.Run("retry limit and sign in", func(t *testing.T) {
		for _, status := range []int{429, 503} {
			t.Run(strconv.Itoa(status), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					d := testDB(t)
					calls := 0
					start := time.Now()
					_, err := syncClaudeAI(t.Context(), d, func(context.Context, string) (BrowserResponse, error) {
						calls++
						return BrowserResponse{Status: status, RetryAfter: "120"}, nil
					}, BrowserSyncOptions{}, nil)
					require.Error(t, err)
					assert.Equal(t, 5, calls)
					assert.Equal(t, 4*time.Minute, time.Since(start))
				})
			})
		}
	})
}

type trashDuringImportStore struct{ *archivedb.DB }

func (s trashDuringImportStore) WriteSessionBatchAtomic(ctx context.Context, writes []db.SessionBatchWrite, beforeCommit ...func() error) (db.SessionBatchResult, error) {
	if err := s.SoftDeleteSession(ctx, writes[0].Session.ID); err != nil {
		return db.SessionBatchResult{}, err
	}
	return s.DB.WriteSessionBatchAtomic(ctx, writes, beforeCommit...)
}

func (s trashDuringImportStore) ReplaceSessionKeepingTrashedCopy(ctx context.Context, write db.SessionBatchWrite) (string, error) {
	if err := s.SoftDeleteSession(ctx, write.Session.ID); err != nil {
		return "", err
	}
	return s.DB.ReplaceSessionKeepingTrashedCopy(ctx, write)
}

func (s trashDuringImportStore) UpsertSessionWithMessages(ctx context.Context, session db.Session, msgs []db.Message) error {
	if err := s.SoftDeleteSession(ctx, session.ID); err != nil {
		return err
	}
	return s.DB.UpsertSessionWithMessages(ctx, session, msgs)
}

func TestSyncClaudeAIHistory(t *testing.T) {
	for _, tt := range []struct {
		name, detail string
		failed       bool
		want         []string
	}{
		{name: "requested uuid mismatch", detail: strings.Replace(syncDetail, `"uuid":"22222222-2222-4222-8222-222222222222"`, `"uuid":"22222222-2222-4222-8222-222222222224"`, 1), failed: true},
		{name: "grown history", detail: strings.TrimSuffix(strings.Replace(syncDetail, `"current_leaf_message_uuid":"reply"`, `"current_leaf_message_uuid":"a2"`, 1), "]}") + `,{"uuid":"q2","parent_message_uuid":"reply","sender":"human","text":"","content":[{"type":"text","text":"More"}]},{"uuid":"a2","parent_message_uuid":"q2","sender":"assistant","text":"","content":[{"type":"text","text":"Answer"}]}]}`, want: []string{"Hello", "Chosen reply", "More", "Answer"}},
		{name: "rename refreshes ended at", detail: strings.Replace(syncDetail, `"name":"Chat"`, `"name":"Renamed"`, 1), want: []string{"Hello", "Chosen reply"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := testDB(t)
			stats, err := syncClaudeAI(t.Context(), d, syncOneFetch(t, syncSummary, func() (BrowserResponse, error) { return BrowserResponse{Status: 200, Body: []byte(syncDetail)}, nil }), BrowserSyncOptions{}, nil)
			require.NoError(t, err)
			require.Equal(t, 1, stats.Imported)
			before, err := d.GetAllMessages(t.Context(), "claude-ai:22222222-2222-4222-8222-222222222222")
			require.NoError(t, err)
			details := 0
			summary := strings.ReplaceAll(syncSummary, "10:05:00.123456Z", "10:06:00Z")
			if tt.name == "grown history" {
				summary = strings.Replace(summary, "reply", "a2", 1)
			}
			fetch := syncOneFetch(t, summary, func() (BrowserResponse, error) {
				details++
				return BrowserResponse{Status: 200, Body: []byte(strings.ReplaceAll(tt.detail, "10:05:00.123456Z", "10:06:00Z"))}, nil
			})
			stats, err = syncClaudeAI(t.Context(), d, fetch, BrowserSyncOptions{}, nil)
			require.NoError(t, err)
			after, err := d.GetAllMessages(t.Context(), "claude-ai:22222222-2222-4222-8222-222222222222")
			require.NoError(t, err)
			assert.Empty(t, replacedCopies(t, d, "claude-ai:22222222-2222-4222-8222-222222222222"))
			if tt.failed {
				assert.Equal(t, 1, stats.Errors)
				assert.Equal(t, before, after)
				session, err := d.GetSession(t.Context(), "claude-ai:22222222-2222-4222-8222-222222222222")
				require.NoError(t, err)
				require.NotNil(t, session)
				require.NotNil(t, session.EndedAt)
				assert.Equal(t, "2026-03-01T10:05:00.123456Z", *session.EndedAt)
				return
			}
			assert.Equal(t, 1, stats.Updated)
			assert.Zero(t, stats.Errors)
			assert.Equal(t, tt.want, messageContents(after))
			if tt.name == "rename refreshes ended at" {
				assert.Equal(t, before, after)
			}
			session, err := d.GetSession(t.Context(), "claude-ai:22222222-2222-4222-8222-222222222222")
			require.NoError(t, err)
			require.NotNil(t, session)
			require.NotNil(t, session.EndedAt)
			assert.Equal(t, "2026-03-01T10:06:00Z", *session.EndedAt)
			if tt.name == "rename refreshes ended at" {
				require.NotNil(t, session.DisplayName)
				assert.Equal(t, "Renamed", *session.DisplayName)
			}
			stats, err = syncClaudeAI(t.Context(), d, fetch, BrowserSyncOptions{}, nil)
			require.NoError(t, err)
			assert.Equal(t, 1, stats.Skipped)
			assert.Equal(t, 1, details)
		})
	}
}

func syncOneFetch(t *testing.T, summary string, detail func() (BrowserResponse, error)) func(context.Context, string) (BrowserResponse, error) {
	t.Helper()
	return func(ctx context.Context, path string) (BrowserResponse, error) {
		switch path {
		case "/api/organizations":
			return BrowserResponse{Status: 200, Body: []byte(syncOrgs)}, nil
		case "/api/organizations/11111111-1111-4111-8111-111111111111/chat_conversations_v2?limit=50&offset=0":
			return BrowserResponse{Status: 200, Body: []byte(`{"data":[` + summary + `],"has_more":false}`)}, nil
		default:
			require.Equal(t, "/api/organizations/11111111-1111-4111-8111-111111111111/chat_conversations/22222222-2222-4222-8222-222222222222?tree=True&rendering_mode=messages&consistency=strong&render_all_tools=true&include_inline_comparison=true", path)
			return detail()
		}
	}
}

func TestSyncClaudeAIDetailFailures(t *testing.T) {
	for _, tt := range []struct {
		name      string
		status    int
		err       error
		wantCalls int
	}{
		{name: "bad request", status: 400, wantCalls: 1},
		{name: "oversize", err: ErrBrowserResponseTooLarge, wantCalls: 1},
		{name: "forbidden", status: 403, wantCalls: 1},
		{name: "transport", err: errors.New("transport failed"), wantCalls: 1},
		{name: "host cancelled", err: context.Canceled, wantCalls: 1},
		{name: "host deadline", err: context.DeadlineExceeded, wantCalls: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				d := testDB(t)
				calls := 0
				later := 0
				fetch := syncOneFetch(t, syncSummary+","+strings.ReplaceAll(syncSummary, "22222222-2222-4222-8222-222222222222", "22222222-2222-4222-8222-222222222223"), func() (BrowserResponse, error) {
					calls++
					return BrowserResponse{Status: tt.status, RetryAfter: "1"}, tt.err
				})
				stats, err := syncClaudeAI(t.Context(), d, func(ctx context.Context, path string) (BrowserResponse, error) {
					if strings.Contains(path, "/chat_conversations/22222222-2222-4222-8222-222222222223?") {
						later++
						return BrowserResponse{Status: 200, Body: []byte(strings.ReplaceAll(syncDetail, "22222222-2222-4222-8222-222222222222", "22222222-2222-4222-8222-222222222223"))}, nil
					}
					return fetch(ctx, path)
				}, BrowserSyncOptions{}, nil)
				assert.Equal(t, tt.wantCalls, calls)
				require.NoError(t, err)
				assert.Equal(t, 1, later)
				assert.Equal(t, 1, stats.Errors)
				assertImportRefusal(t, stats, "claude-ai:22222222-2222-4222-8222-222222222222", RefusalTransient)
				assert.Equal(t, 1, stats.Imported)
			})
		})
	}
}

type failedSyncStore struct{ *archivedb.DB }

func (s failedSyncStore) UpsertSession(context.Context, db.Session) error {
	return errors.New("write failed")
}

func (s failedSyncStore) WriteSessionBatchAtomic(context.Context, []db.SessionBatchWrite, ...func() error) (db.SessionBatchResult, error) {
	return db.SessionBatchResult{}, errors.New("write failed")
}

func TestSyncClaudeAIDetailProcessingFailureStreak(t *testing.T) {
	type chat struct {
		status                       int
		detail                       string
		unchanged, emptyLeaf, stored bool
	}
	failure := chat{detail: "null"}
	retry := chat{status: 503}
	oversized := chat{status: 413}
	good := chat{stored: true}
	for _, tt := range []struct {
		name                                                     string
		chats                                                    []chat
		failWrite, wantStop                                      bool
		wantCalls, wantErrors, wantImport, wantSkipped, wantLast int
		wantError                                                string
	}{
		{name: "exhausted retries stop at limit", chats: []chat{retry, retry, retry, retry, retry, {}}, wantCalls: 25, wantErrors: 5, wantStop: true, wantError: "Claude.ai returned HTTP 503"},
		{name: "malformed details and uuid mismatches stop at limit", chats: []chat{failure, {detail: syncDetail}, failure, failure, failure, {}}, wantCalls: 5, wantErrors: 5, wantStop: true},
		{name: "valid write resets streak", chats: []chat{failure, failure, failure, failure, good, failure, failure, failure, failure}, wantCalls: 9, wantErrors: 8, wantImport: 1, wantLast: 1},
		{name: "write failures stop at limit", chats: []chat{{}, {}, {}, {}, {}, {}}, failWrite: true, wantCalls: 5, wantErrors: 5, wantStop: true},
		{name: "unchanged resets streak", chats: []chat{failure, failure, failure, failure, {unchanged: true, stored: true}, failure, failure, failure, failure}, wantCalls: 8, wantErrors: 8, wantSkipped: 1, wantLast: 1},
		{name: "404 resets streak", chats: []chat{failure, failure, failure, failure, {status: 404}, failure, failure, failure, failure}, wantCalls: 9, wantErrors: 8, wantSkipped: 1, wantLast: 1},
		{name: "empty leaf resets streak", chats: []chat{failure, failure, failure, failure, {emptyLeaf: true}, failure, failure, failure, failure}, wantCalls: 8, wantErrors: 8, wantSkipped: 1, wantLast: 1},
		{name: "oversized resets streak", chats: []chat{failure, failure, failure, failure, oversized, failure, failure, failure, failure}, wantCalls: 9, wantErrors: 9, wantLast: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				d := testDB(t)
				ids := make([]string, len(tt.chats))
				for i, chat := range tt.chats {
					ids[i] = fmt.Sprintf("22222222-2222-4222-8222-%012d", i+223)
					if chat.unchanged {
						id := ids[i]
						_, err := syncClaudeAI(t.Context(), d, func(ctx context.Context, path string) (BrowserResponse, error) {
							if strings.Contains(path, "/chat_conversations/") {
								return BrowserResponse{Status: 200, Body: []byte(strings.ReplaceAll(syncDetail, "22222222-2222-4222-8222-222222222222", id))}, nil
							}
							return syncOneFetch(t, strings.ReplaceAll(syncSummary, "22222222-2222-4222-8222-222222222222", id), nil)(ctx, path)
						}, BrowserSyncOptions{}, nil)
						require.NoError(t, err)
					}
				}
				var summaries []string
				for i, id := range ids {
					summary := strings.ReplaceAll(syncSummary, "22222222-2222-4222-8222-222222222222", id)
					if tt.chats[i].emptyLeaf {
						summary = strings.Replace(summary, `"current_leaf_message_uuid":"reply"`, `"current_leaf_message_uuid":null`, 1)
					}
					summaries = append(summaries, summary)
				}
				calls, last := 0, 0
				var progress ImportStats
				fetch := syncOneFetch(t, strings.Join(summaries, ","), func() (BrowserResponse, error) {
					require.FailNow(t, "detail must use its own response")
					return BrowserResponse{}, nil
				})
				var store interface {
					archivedb.Store
					IsSessionTrashed(context.Context, string) bool
					IsSessionExcluded(context.Context, string) bool
					GetProviderStatHash(context.Context, parser.AgentType, string) (uint64, bool, error)
					UpsertProviderStatHash(context.Context, parser.AgentType, string, uint64) error
				} = d
				if tt.failWrite {
					store = failedSyncStore{d}
				}
				stats, err := syncClaudeAI(t.Context(), store, func(ctx context.Context, path string) (BrowserResponse, error) {
					for i, id := range ids {
						if strings.Contains(path, "/chat_conversations/"+id+"?") {
							calls++
							if i == len(ids)-1 {
								last++
							}
							status := tt.chats[i].status
							if status == 0 {
								status = 200
							}
							detail := tt.chats[i].detail
							if detail == "" {
								detail = strings.ReplaceAll(syncDetail, "22222222-2222-4222-8222-222222222222", id)
							}
							return BrowserResponse{Status: status, Body: []byte(detail), RetryAfter: "1"}, nil
						}
					}
					return fetch(ctx, path)
				}, BrowserSyncOptions{}, &ImportCallbacks{OnProgress: func(stats ImportStats) { progress = stats }})
				if tt.wantStop {
					require.Error(t, err)
					if tt.wantError != "" {
						require.ErrorContains(t, err, tt.wantError)
					}
				} else {
					require.NoError(t, err)
				}
				assert.Equal(t, tt.wantCalls, calls)
				assert.Len(t, stats.Refusals, tt.wantErrors)
				assert.Equal(t, tt.wantErrors, progress.Errors)
				assert.Equal(t, tt.wantLast, last)
				assert.Equal(t, tt.wantErrors, stats.Errors)
				assert.Equal(t, tt.wantImport, stats.Imported)
				assert.Equal(t, tt.wantSkipped, stats.Skipped)
				for i, id := range ids {
					messages, err := d.GetAllMessages(t.Context(), "claude-ai:"+id)
					require.NoError(t, err)
					if tt.chats[i].stored {
						assert.Equal(t, []string{"Hello", "Chosen reply"}, messageContents(messages))
					} else {
						assert.Empty(t, messages)
					}
				}
			})
		})
	}
}

func TestSyncClaudeAIMalformedRetries(t *testing.T) {
	for _, detail := range []string{"null", `{"uuid":"22222222-2222-4222-8222-222222222222"}`, strings.ReplaceAll(syncDetail, "10:05:00.123456Z", "bad")} {
		d := testDB(t)
		calls := 0
		fetch := syncOneFetch(t, syncSummary, func() (BrowserResponse, error) {
			calls++
			return BrowserResponse{Status: 200, Body: []byte(detail)}, nil
		})
		for range 2 {
			stats, err := syncClaudeAI(t.Context(), d, fetch, BrowserSyncOptions{}, nil)
			require.NoError(t, err)
			assert.Equal(t, 1, stats.Errors)
			session, err := d.GetSession(t.Context(), "claude-ai:22222222-2222-4222-8222-222222222222")
			require.NoError(t, err)
			assert.Nil(t, session)
		}
		assert.Equal(t, 2, calls)
	}
}

func TestSyncClaudeAIZipSameCountFreshness(t *testing.T) {
	d := testDB(t)
	const id = "claude-ai:22222222-2222-4222-8222-222222222222"
	calls := 0
	fetch := syncOneFetch(t, syncSummary, func() (BrowserResponse, error) {
		calls++
		return BrowserResponse{Status: 200, Body: []byte(syncDetail)}, nil
	})
	_, err := syncClaudeAI(t.Context(), d, fetch, BrowserSyncOptions{}, nil)
	require.NoError(t, err)
	exported := strings.Replace(syncDetail, "Chosen reply", "Zip reply", 1)
	stats, err := ImportClaudeAI(t.Context(), d, strings.NewReader("["+exported+"]"), nil)
	require.NoError(t, err)
	require.Equal(t, 1, stats.Updated)
	messages, err := d.GetAllMessages(t.Context(), id)
	require.NoError(t, err)
	require.Equal(t, []string{"Hello", "Zip reply"}, messageContents(messages))
	stats, err = syncClaudeAI(t.Context(), d, fetch, BrowserSyncOptions{}, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, stats.Updated)
	messages, err = d.GetAllMessages(t.Context(), id)
	require.NoError(t, err)
	assert.Equal(t, []string{"Hello", "Chosen reply"}, messageContents(messages))
	stats, err = syncClaudeAI(t.Context(), d, fetch, BrowserSyncOptions{}, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, stats.Skipped)
	assert.Equal(t, 2, calls)
}

func TestSyncClaudeAIDetailNewerThanListNotCached(t *testing.T) {
	d := testDB(t)
	changed := regexp.MustCompile(`"updated_at":\s*"[^"]*"`).ReplaceAllString(syncDetail, `"updated_at":"2099-01-01T00:00:00Z"`)
	calls := 0
	fetch := syncOneFetch(t, syncSummary, func() (BrowserResponse, error) {
		calls++
		return BrowserResponse{Status: 200, Body: []byte(changed)}, nil
	})
	_, err := syncClaudeAI(t.Context(), d, fetch, BrowserSyncOptions{}, nil)
	require.NoError(t, err)
	_, err = syncClaudeAI(t.Context(), d, fetch, BrowserSyncOptions{}, nil)
	require.NoError(t, err)
	assert.Equal(t, 2, calls)
}

func TestSyncClaudeAIZipTitleFreshness(t *testing.T) {
	d := testDB(t)
	const id = "claude-ai:22222222-2222-4222-8222-222222222222"
	calls := 0
	fetch := syncOneFetch(t, syncSummary, func() (BrowserResponse, error) {
		calls++
		return BrowserResponse{Status: 200, Body: []byte(syncDetail)}, nil
	})
	_, err := syncClaudeAI(t.Context(), d, fetch, BrowserSyncOptions{}, nil)
	require.NoError(t, err)
	exported := strings.Replace(syncDetail, `"name":"Chat"`, `"name":"Old title"`, 1)
	_, err = ImportClaudeAI(t.Context(), d, strings.NewReader("["+exported+"]"), nil)
	require.NoError(t, err)
	stats, err := syncClaudeAI(t.Context(), d, fetch, BrowserSyncOptions{}, nil)
	require.NoError(t, err)
	assert.Equal(t, ImportStats{Updated: 1}, stats)
	assert.Equal(t, 2, calls)
	session, err := d.GetSessionFull(t.Context(), id)
	require.NoError(t, err)
	require.NotNil(t, session.SessionName)
	assert.Equal(t, "Chat", *session.SessionName)
	stats, err = syncClaudeAI(t.Context(), d, fetch, BrowserSyncOptions{}, nil)
	require.NoError(t, err)
	assert.Equal(t, ImportStats{Skipped: 1}, stats)
	assert.Equal(t, 2, calls)
}

// preBranchCountFreshness freezes the hash format used before shorter-branch
// counts were repaired. It must stay independent of claudeAIFreshness.
func preBranchCountFreshness(session *db.Session) uint64 {
	hash := fnv.New64a()
	fmt.Fprintf(hash, "2026-03-01T10:05:00.123456Z\x00reply\x00%d", session.MessageCount)
	for _, field := range []*string{session.TranscriptRevision, session.SessionName, session.EndedAt} {
		fmt.Fprint(hash, "\x00")
		if field != nil {
			fmt.Fprint(hash, *field)
		}
	}
	return hash.Sum64()
}

func TestSyncClaudeAIFullArchiveKeepsPreBranchCountFreshness(t *testing.T) {
	const id = "claude-ai:22222222-2222-4222-8222-222222222222"
	d := testDB(t)
	detailCalls := 0
	fetch := syncOneFetch(t, syncSummary, func() (BrowserResponse, error) {
		detailCalls++
		return BrowserResponse{Status: 200, Body: []byte(syncDetail)}, nil
	})
	_, err := syncClaudeAI(t.Context(), d, fetch, BrowserSyncOptions{}, nil)
	require.NoError(t, err)
	session, err := d.GetSessionFull(t.Context(), id)
	require.NoError(t, err)
	require.NotNil(t, session)
	require.NoError(t, d.UpsertProviderStatHash(t.Context(), parser.AgentClaudeAI, id, preBranchCountFreshness(session)))
	stats, err := syncClaudeAI(t.Context(), d, fetch, BrowserSyncOptions{}, nil)
	require.NoError(t, err)
	assert.Equal(t, ImportStats{Skipped: 1}, stats)
	assert.Equal(t, 1, detailCalls)
}

func TestSyncClaudeAIUsageArchiveShorterBranchUpdatesCounts(t *testing.T) {
	const id = "claude-ai:22222222-2222-4222-8222-222222222222"
	d, err := archivedb.Wrap(db.OpenWithArchiveContent(t.Context(), filepath.Join(t.TempDir(), "archive.db"), config.ArchiveContentUsage))
	require.NoError(t, err)
	t.Cleanup(func() { d.Close() })
	selected := "q2"
	detailCalls := 0
	fetch := func(ctx context.Context, path string) (BrowserResponse, error) {
		detail := strings.Replace(strings.TrimSuffix(syncDetail, "]}")+`,{"uuid":"q2","parent_message_uuid":"reply","sender":"human","text":"More"}]}`, `"current_leaf_message_uuid":"reply"`, `"current_leaf_message_uuid":"`+selected+`"`, 1)
		return syncOneFetch(t, strings.Replace(syncSummary, "reply", selected, 1), func() (BrowserResponse, error) {
			detailCalls++
			return BrowserResponse{Status: 200, Body: []byte(detail)}, nil
		})(ctx, path)
	}
	_, err = syncClaudeAI(t.Context(), d, fetch, BrowserSyncOptions{}, nil)
	require.NoError(t, err)
	messages, err := d.GetAllMessages(t.Context(), id)
	require.NoError(t, err)
	require.Len(t, messages, 1)
	require.Equal(t, "assistant", messages[0].Role)
	pinID, err := d.PinMessage(t.Context(), id, messages[0].ID, nil)
	require.NoError(t, err)
	require.NotZero(t, pinID)
	// Clearing the mirror timestamp makes a metadata-only update observable
	// without depending on the clock advancing between Sync calls.
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), "UPDATE sessions SET local_modified_at = NULL WHERE id = ?", id)
		return err
	}))
	initial, err := d.GetSessionFull(t.Context(), id)
	require.NoError(t, err)
	assert.Equal(t, 3, initial.MessageCount)
	assert.Equal(t, 2, initial.UserMessageCount)
	// Reproduce the pre-fix Sync: it cached the shorter selected leaf
	// against the unchanged 3-turn archive. Keep this old hash format frozen.
	require.NoError(t, d.UpsertProviderStatHash(t.Context(), parser.AgentClaudeAI, id, preBranchCountFreshness(initial)))
	selected = "reply"
	stats, err := syncClaudeAI(t.Context(), d, fetch, BrowserSyncOptions{}, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, stats.Updated)
	assert.Zero(t, stats.Errors)
	assert.Empty(t, stats.Refusals)
	session, err := d.GetSessionFull(t.Context(), id)
	require.NoError(t, err)
	assert.Equal(t, 2, session.MessageCount)
	assert.Equal(t, 1, session.UserMessageCount)
	assert.NotNil(t, session.LocalModifiedAt)
	pins, err := d.ListPinnedMessages(t.Context(), id, "")
	require.NoError(t, err)
	require.Len(t, pins, 1)
	assert.Equal(t, pinID, pins[0].ID)
	assert.Equal(t, messages[0].ID, pins[0].MessageID)
	assert.Nil(t, pins[0].Note)
	stats, err = syncClaudeAI(t.Context(), d, fetch, BrowserSyncOptions{}, nil)
	require.NoError(t, err)
	assert.Equal(t, ImportStats{Skipped: 1}, stats)
	assert.Equal(t, 2, detailCalls)
}

type excludedSyncStore struct{ *archivedb.DB }

func (s excludedSyncStore) WriteSessionBatchAtomic(ctx context.Context, writes []db.SessionBatchWrite, beforeCommit ...func() error) (db.SessionBatchResult, error) {
	if err := s.SoftDeleteSession(ctx, writes[0].Session.ID); err != nil {
		return db.SessionBatchResult{}, err
	}
	if _, err := s.DeleteSessionIfTrashed(ctx, writes[0].Session.ID); err != nil {
		return db.SessionBatchResult{}, err
	}
	return s.DB.WriteSessionBatchAtomic(ctx, writes, beforeCommit...)
}

func TestSyncClaudeAIUsageArchiveShorterBranchExcludedDuringWrite(t *testing.T) {
	const id = "claude-ai:22222222-2222-4222-8222-222222222222"
	d, err := archivedb.Wrap(db.OpenWithArchiveContent(t.Context(), filepath.Join(t.TempDir(), "archive.db"), config.ArchiveContentUsage))
	require.NoError(t, err)
	t.Cleanup(func() { d.Close() })
	longer := strings.TrimSuffix(syncDetail, "]}") + `,{"uuid":"q2","parent_message_uuid":"reply","sender":"human","text":"More"}]}`
	_, err = ImportClaudeAI(t.Context(), d, strings.NewReader("["+longer+"]"), nil)
	require.NoError(t, err)
	fetch := syncOneFetch(t, syncSummary, func() (BrowserResponse, error) {
		return BrowserResponse{Status: 200, Body: []byte(syncDetail)}, nil
	})
	stats, err := syncClaudeAI(t.Context(), excludedSyncStore{d}, fetch, BrowserSyncOptions{}, nil)
	require.NoError(t, err)
	assert.Equal(t, ImportStats{Skipped: 1}, stats)
	assert.True(t, d.IsSessionExcluded(t.Context(), id))
	session, err := d.GetSessionFull(t.Context(), id)
	require.NoError(t, err)
	assert.Nil(t, session)
}

type cancelNewSyncStore struct {
	*archivedb.DB
	cancel context.CancelFunc
}

func (s cancelNewSyncStore) UpsertSession(ctx context.Context, session db.Session) error {
	err := s.DB.UpsertSession(ctx, session)
	s.cancel()
	return err
}

func (s cancelNewSyncStore) WriteSessionBatchAtomic(ctx context.Context, writes []db.SessionBatchWrite, _ ...func() error) (db.SessionBatchResult, error) {
	return s.DB.WriteSessionBatchAtomic(ctx, writes, func() error {
		s.cancel()
		return ctx.Err()
	})
}

func TestSyncClaudeAINewChatCancellationIsAtomic(t *testing.T) {
	d := testDB(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stats, err := syncClaudeAI(ctx, cancelNewSyncStore{d, cancel}, syncOneFetch(t, syncSummary, func() (BrowserResponse, error) {
		return BrowserResponse{Status: 200, Body: []byte(syncDetail)}, nil
	}), BrowserSyncOptions{}, nil)
	require.ErrorIs(t, err, context.Canceled)
	assert.Zero(t, stats.Imported+stats.Updated)
	session, err := d.GetSession(t.Context(), "claude-ai:22222222-2222-4222-8222-222222222222")
	require.NoError(t, err)
	assert.Nil(t, session)
	messages, err := d.GetAllMessages(t.Context(), "claude-ai:22222222-2222-4222-8222-222222222222")
	require.NoError(t, err)
	assert.Empty(t, messages)
}

type failSyncFreshnessStore struct {
	*archivedb.DB
	cancel context.CancelFunc
}

func (s failSyncFreshnessStore) UpsertProviderStatHash(ctx context.Context, _ parser.AgentType, _ string, _ uint64) error {
	if s.cancel != nil {
		s.cancel()
		return ctx.Err()
	}
	return errors.New("freshness write failed")
}

func TestSyncClaudeAICommittedContentCountsOnFreshnessFailure(t *testing.T) {
	for _, updated := range []bool{false, true} {
		for _, canceled := range []bool{false, true} {
			t.Run("updated="+strconv.FormatBool(updated)+"/canceled="+strconv.FormatBool(canceled), func(t *testing.T) {
				d := testDB(t)
				if updated {
					seed := strings.Replace(syncDetail, "Chosen reply", "Old reply", 1)
					_, err := ImportClaudeAI(t.Context(), d, strings.NewReader("["+seed+"]"), nil)
					require.NoError(t, err)
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				store := failSyncFreshnessStore{DB: d}
				if canceled {
					store.cancel = cancel
				}
				var progress ImportStats
				stats, err := syncClaudeAI(ctx, store, syncOneFetch(t, syncSummary, func() (BrowserResponse, error) {
					return BrowserResponse{Status: 200, Body: []byte(syncDetail)}, nil
				}), BrowserSyncOptions{}, &ImportCallbacks{OnProgress: func(stats ImportStats) { progress = stats }})
				if canceled {
					require.ErrorIs(t, err, context.Canceled)
				} else {
					require.NoError(t, err)
				}
				if updated {
					assert.Equal(t, 1, stats.Updated)
					assert.Zero(t, stats.Imported)
				} else {
					assert.Equal(t, 1, stats.Imported)
					assert.Zero(t, stats.Updated)
				}
				assert.Equal(t, 1, stats.Errors)
				assert.Equal(t, stats.Imported, progress.Imported)
				assert.Equal(t, stats.Updated, progress.Updated)
				assert.Equal(t, 1, progress.Errors)
				messages, err := d.GetAllMessages(t.Context(), "claude-ai:22222222-2222-4222-8222-222222222222")
				require.NoError(t, err)
				assert.Equal(t, []string{"Hello", "Chosen reply"}, messageContents(messages))
			})
		}
	}
}

func TestSyncClaudeAIZipFreshness(t *testing.T) {
	t.Run("zip changes stored count", func(t *testing.T) {
		d := testDB(t)
		calls := 0
		fetch := syncOneFetch(t, syncSummary, func() (BrowserResponse, error) {
			calls++
			return BrowserResponse{Status: 200, Body: []byte(syncDetail)}, nil
		})
		_, err := syncClaudeAI(t.Context(), d, fetch, BrowserSyncOptions{}, nil)
		require.NoError(t, err)
		exported := strings.TrimSuffix(syncDetail, "]}") + `,{"sender":"human","text":"Other branch"}]}`
		stats, err := ImportClaudeAI(t.Context(), d, strings.NewReader("["+exported+"]"), nil)
		require.NoError(t, err)
		require.Equal(t, 1, stats.Updated)
		stats, err = syncClaudeAI(t.Context(), d, fetch, BrowserSyncOptions{}, nil)
		require.NoError(t, err)
		assert.Equal(t, 1, stats.Updated)
		stats, err = syncClaudeAI(t.Context(), d, fetch, BrowserSyncOptions{}, nil)
		require.NoError(t, err)
		assert.Equal(t, 1, stats.Skipped)
		assert.Equal(t, 2, calls)
		messages, err := d.GetAllMessages(t.Context(), "claude-ai:22222222-2222-4222-8222-222222222222")
		require.NoError(t, err)
		assert.Equal(t, []string{"Hello", "Chosen reply"}, messageContents(messages))
	})
	const shorter = `{"uuid":"22222222-2222-4222-8222-222222222222","current_leaf_message_uuid":"reply","created_at":"2026-03-01T10:00:00Z","updated_at":"2026-03-01T10:05:00.123456Z","chat_messages":[{"uuid":"reply","parent_message_uuid":"00000000-0000-4000-8000-000000000000","sender":"human","text":"Archived relay message","created_at":"2026-03-01T10:00:00Z"}]}`
	for _, tt := range []struct {
		name, seed, detail string
		updated            bool
		want               []string
	}{
		{"same updated_at", syncDetail, syncDetail, false, nil},
		{"older updated_at", strings.ReplaceAll(syncDetail, "10:05:00.123456Z", "10:04:00Z"), syncDetail, true, []string{"Hello", "Chosen reply"}},
		{"shorter result updates in place", strings.ReplaceAll(syncDetail, "10:05:00.123456Z", "10:04:00Z"), shorter, true, []string{"Archived relay message"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := testDB(t)
			stats, err := ImportClaudeAI(t.Context(), d, strings.NewReader("["+tt.seed+"]"), nil)
			require.NoError(t, err)
			require.Equal(t, 1, stats.Imported)
			require.NoError(t, d.ReplaceSessionSecretFindings(t.Context(), "claude-ai:22222222-2222-4222-8222-222222222222", []db.SecretFinding{{RuleName: "test-secret", Confidence: "high", LocationKind: "message", MessageOrdinal: 0, MatchStart: 0, MatchEnd: 5, RedactedMatch: "[redacted]"}}, 1, "test-rules"))
			findings, err := d.SessionSecretFindings(t.Context(), "claude-ai:22222222-2222-4222-8222-222222222222")
			require.NoError(t, err)
			require.Len(t, findings, 1)
			before, err := d.GetAllMessages(t.Context(), "claude-ai:22222222-2222-4222-8222-222222222222")
			require.NoError(t, err)
			initial, err := d.GetSessionFull(t.Context(), "claude-ai:22222222-2222-4222-8222-222222222222")
			require.NoError(t, err)
			require.NotNil(t, initial)
			require.NotNil(t, initial.TranscriptRevision)
			calls := 0
			fetch := syncOneFetch(t, syncSummary, func() (BrowserResponse, error) {
				calls++
				return BrowserResponse{Status: 200, Body: []byte(tt.detail)}, nil
			})
			for run := range 2 {
				stats, err = syncClaudeAI(t.Context(), d, fetch, BrowserSyncOptions{}, nil)
				require.NoError(t, err)
				if run == 0 && tt.updated {
					assert.Equal(t, 1, stats.Updated)
				} else {
					assert.Equal(t, 1, stats.Skipped)
					assert.Zero(t, stats.Updated)
				}
			}
			assert.Equal(t, 1, calls)
			after, err := d.GetAllMessages(t.Context(), "claude-ai:22222222-2222-4222-8222-222222222222")
			require.NoError(t, err)
			if !tt.updated {
				assert.Equal(t, before, after)
				afterFindings, err := d.SessionSecretFindings(t.Context(), "claude-ai:22222222-2222-4222-8222-222222222222")
				require.NoError(t, err)
				require.Len(t, afterFindings, 1)
				assert.Equal(t, findings, afterFindings)
			} else {
				assert.Equal(t, tt.want, messageContents(after))
			}
			assert.Empty(t, replacedCopies(t, d, "claude-ai:22222222-2222-4222-8222-222222222222"))
			marked, err := d.GetSessionFull(t.Context(), "claude-ai:22222222-2222-4222-8222-222222222222")
			require.NoError(t, err)
			require.NotNil(t, marked)
			require.NotNil(t, marked.TranscriptRevision)
			if !tt.updated {
				assert.Equal(t, *initial.TranscriptRevision, *marked.TranscriptRevision)
			}
			_, err = ImportClaudeAI(t.Context(), d, strings.NewReader("["+tt.detail+"]"), nil)
			require.NoError(t, err)
			session, err := d.GetSessionFull(t.Context(), "claude-ai:22222222-2222-4222-8222-222222222222")
			require.NoError(t, err)
			require.NotNil(t, session)
			assert.Nil(t, session.LastEntryUUID)
			for range 2 {
				stats, err = syncClaudeAI(t.Context(), d, fetch, BrowserSyncOptions{}, nil)
				require.NoError(t, err)
				assert.Equal(t, 1, stats.Skipped)
			}
			assert.Equal(t, 1, calls)
			require.NotNil(t, session.EndedAt)
			assert.Equal(t, "2026-03-01T10:05:00.123456Z", *session.EndedAt)
		})
	}
}

func TestSyncClaudeAIBranchSwitch(t *testing.T) {
	const extra = `,{"uuid":"q2","parent_message_uuid":"reply","sender":"human","text":"More"},{"uuid":"a2","parent_message_uuid":"q2","sender":"assistant","text":"Answer"},{"uuid":"edit","parent_message_uuid":"reply","sender":"human","text":"Edited question"},{"uuid":"b2","parent_message_uuid":"edit","sender":"assistant","text":"Edited answer"}]}`
	for _, leaf := range []string{"reply", "b2"} {
		t.Run(leaf, func(t *testing.T) {
			d := testDB(t)
			selected := "a2"
			fetch := func(ctx context.Context, path string) (BrowserResponse, error) {
				detail := strings.Replace(strings.TrimSuffix(syncDetail, "]}")+extra, `"current_leaf_message_uuid":"reply"`, `"current_leaf_message_uuid":"`+selected+`"`, 1)
				return syncOneFetch(t, strings.Replace(syncSummary, "reply", selected, 1), func() (BrowserResponse, error) {
					return BrowserResponse{Status: 200, Body: []byte(detail)}, nil
				})(ctx, path)
			}
			stats, err := syncClaudeAI(t.Context(), d, fetch, BrowserSyncOptions{}, nil)
			require.NoError(t, err)
			require.Equal(t, 1, stats.Imported)
			before, err := d.GetAllMessages(t.Context(), "claude-ai:22222222-2222-4222-8222-222222222222")
			require.NoError(t, err)
			require.Len(t, before, 4)
			for _, message := range []db.Message{before[1], before[3]} {
				_, err := d.PinMessage(t.Context(), "claude-ai:22222222-2222-4222-8222-222222222222", message.ID, nil)
				require.NoError(t, err)
			}
			for flip := range 2 {
				selected = leaf
				if flip%2 == 1 {
					selected = "a2"
				}
				stats, err = syncClaudeAI(t.Context(), d, fetch, BrowserSyncOptions{}, nil)
				require.NoError(t, err)
				assert.Equal(t, 1, stats.Updated)
				assert.Zero(t, stats.Errors)
				assert.Empty(t, stats.Refusals)
				messages, err := d.GetAllMessages(t.Context(), "claude-ai:22222222-2222-4222-8222-222222222222")
				require.NoError(t, err)
				want := []string{"Hello", "Chosen reply"}
				switch selected {
				case "a2":
					want = append(want, "More", "Answer")
				case "b2":
					want = append(want, "Edited question", "Edited answer")
				}
				assert.Equal(t, want, messageContents(messages))
			}
			copies := replacedCopies(t, d, "claude-ai:22222222-2222-4222-8222-222222222222")
			require.Len(t, copies, 1)
			pins, err := d.ListPinnedMessages(t.Context(), copies[0].ID, "")
			require.NoError(t, err)
			require.Len(t, pins, 2)
			assert.ElementsMatch(t, []int{1, 3}, []int{pins[0].Ordinal, pins[1].Ordinal})
			copied, err := d.GetAllMessages(t.Context(), copies[0].ID)
			require.NoError(t, err)
			assert.Equal(t, []string{"Hello", "Chosen reply", "More", "Answer"}, messageContents(copied))
		})
	}
}

func TestSyncClaudeAIInvalidListLeaf(t *testing.T) {
	for _, tt := range []struct {
		name, field string
		skipped     int
		existing    bool
	}{
		{"absent", "", 1, false},
		{"empty", `"current_leaf_message_uuid":"",`, 0, false},
		{"number", `"current_leaf_message_uuid":42,`, 0, false},
		{"null without archive", `"current_leaf_message_uuid":null,`, 1, false},
		{"null with archive", `"current_leaf_message_uuid":null,`, 1, true},
		{"root without archive", `"current_leaf_message_uuid":"00000000-0000-4000-8000-000000000000",`, 1, false},
		{"root with archive", `"current_leaf_message_uuid":"00000000-0000-4000-8000-000000000000",`, 1, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := testDB(t)
			const id = "claude-ai:22222222-2222-4222-8222-222222222222"
			if tt.existing {
				_, err := ImportClaudeAI(t.Context(), d, strings.NewReader("["+syncDetail+"]"), nil)
				require.NoError(t, err)
			}
			before, err := d.GetAllMessages(t.Context(), id)
			require.NoError(t, err)
			summary := strings.Replace(syncSummary, `"current_leaf_message_uuid":"reply",`, tt.field, 1)
			fetch := syncOneFetch(t, summary, func() (BrowserResponse, error) {
				require.FailNow(t, "invalid list leaf fetched its detail")
				return BrowserResponse{}, nil
			})
			for range 2 {
				stats, err := syncClaudeAI(t.Context(), d, fetch, BrowserSyncOptions{}, nil)
				require.NoError(t, err)
				assert.Equal(t, tt.skipped, stats.Skipped)
				assert.Equal(t, 1-tt.skipped, stats.Errors)
				assert.Zero(t, stats.Imported+stats.Updated)
			}
			after, err := d.GetAllMessages(t.Context(), id)
			require.NoError(t, err)
			assert.Equal(t, before, after)
			assert.Empty(t, replacedCopies(t, d, id))
			session, err := d.GetSession(t.Context(), id)
			require.NoError(t, err)
			if tt.existing {
				require.NotNil(t, session)
				require.NotNil(t, session.EndedAt)
				assert.Equal(t, "2026-03-01T10:05:00.123456Z", *session.EndedAt)
			} else {
				assert.Nil(t, session)
			}
		})
	}
}

func TestSyncClaudeAIInvalidOrganizations(t *testing.T) {
	for _, body := range []string{"null", "{}"} {
		t.Run(body, func(t *testing.T) {
			d := testDB(t)
			calls := 0
			stats, err := syncClaudeAI(t.Context(), d, func(ctx context.Context, path string) (BrowserResponse, error) {
				calls++
				require.Equal(t, "/api/organizations", path)
				return BrowserResponse{Status: 200, Body: []byte(body)}, nil
			}, BrowserSyncOptions{}, nil)
			require.Error(t, err)
			if body == "null" {
				require.EqualError(t, err, "claude organizations must be an array")
			}
			assert.Equal(t, 1, calls)
			assert.Zero(t, stats.Imported+stats.Updated+stats.Skipped+stats.Errors)
			session, err := d.GetSession(t.Context(), "claude-ai:22222222-2222-4222-8222-222222222222")
			require.NoError(t, err)
			assert.Nil(t, session)
		})
	}
}

func TestSyncClaudeAIOrganizationAllowlist(t *testing.T) {
	const (
		work     = "11111111-1111-4111-8111-111111111111"
		personal = "33333333-3333-4333-8333-333333333333"
	)
	orgs := `[{"uuid":"` + work + `","capabilities":["chat"]},{"uuid":"` + personal + `","capabilities":["chat"]}]`
	for _, tt := range []struct {
		name  string
		allow []string
		want  []string
	}{
		{name: "unset imports every chat organization", want: []string{work, personal}},
		{name: "listed organization only", allow: []string{work}, want: []string{work}},
		{name: "unlisted organizations skipped", allow: []string{"44444444-4444-4444-8444-444444444444"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var listed []string
			_, err := syncClaudeAI(t.Context(), testDB(t), func(ctx context.Context, path string) (BrowserResponse, error) {
				if path == "/api/organizations" {
					return BrowserResponse{Status: 200, Body: []byte(orgs)}, nil
				}
				org, ok := strings.CutPrefix(path, "/api/organizations/")
				require.True(t, ok, path)
				org, _, ok = strings.Cut(org, "/chat_conversations_v2?")
				require.True(t, ok, path)
				listed = append(listed, org)
				return BrowserResponse{Status: 200, Body: []byte(`{"data":[],"has_more":false}`)}, nil
			}, BrowserSyncOptions{ClaudeAIOrganizations: tt.allow}, nil)
			require.NoError(t, err)
			assert.Equal(t, tt.want, listed)
		})
	}
}

// A chat synced before tool blocks were parsed keeps its cached freshness,
// so an ordinary Sync does not refetch it; after a Resync clears freshness,
// the next Sync stores its tool calls.
func TestSyncClaudeAIResyncAddsToolCalls(t *testing.T) {
	const id = "claude-ai:22222222-2222-4222-8222-222222222222"
	d := testDB(t)
	withTools := strings.Replace(syncDetail,
		`{"type":"text","text":"Chosen reply"}`,
		`{"type":"text","text":"Chosen reply"},`+
			`{"type":"tool_use","id":"cblk_one","name":"Bash","input":{"command":"ls"}},`+
			`{"type":"tool_result","tool_use_id":"cblk_one","is_error":false,"content":[{"type":"text","text":"hello2.txt"}]}`,
		1)
	require.NotEqual(t, syncDetail, withTools)
	detail := syncDetail
	details := 0
	fetch := syncOneFetch(t, syncSummary, func() (BrowserResponse, error) {
		details++
		return BrowserResponse{Status: 200, Body: []byte(detail)}, nil
	})

	_, err := syncClaudeAI(t.Context(), d, fetch, BrowserSyncOptions{}, nil)
	require.NoError(t, err)
	require.Equal(t, 1, details)

	detail = withTools
	_, err = syncClaudeAI(t.Context(), d, fetch, BrowserSyncOptions{}, nil)
	require.NoError(t, err)
	require.Equal(t, 1, details)
	before, err := d.GetAllMessages(t.Context(), id)
	require.NoError(t, err)
	require.Len(t, before, 2)
	require.Empty(t, before[1].ToolCalls)

	require.NoError(t, d.ResetAllMtimes(t.Context()))
	_, err = syncClaudeAI(t.Context(), d, fetch, BrowserSyncOptions{}, nil)
	require.NoError(t, err)
	assert.Equal(t, 2, details)
	after, err := d.GetAllMessages(t.Context(), id)
	require.NoError(t, err)
	require.Len(t, after, 2)
	assert.Equal(t, "Chosen reply\n\n[Bash]\n$ ls", after[1].Content)
	require.Len(t, after[1].ToolCalls, 1)
	assert.Equal(t, "hello2.txt", after[1].ToolCalls[0].ResultContent)
}

// A chat first synced while a call waited for its result stores that result
// on a later fetch, even though the chat's text did not change.
func TestSyncClaudeAIStoresLateToolResult(t *testing.T) {
	const id = "claude-ai:22222222-2222-4222-8222-222222222222"
	const call = `{"type":"text","text":"Chosen reply"},` +
		`{"type":"tool_use","id":"cblk_one","name":"Bash","input":{"command":"ls"}}`
	pending := strings.Replace(syncDetail, `{"type":"text","text":"Chosen reply"}`, call, 1)
	done := strings.Replace(syncDetail, `{"type":"text","text":"Chosen reply"}`, call+
		`,{"type":"tool_result","tool_use_id":"cblk_one","is_error":false,"content":[{"type":"text","text":"hello2.txt"}]}`, 1)
	require.NotEqual(t, syncDetail, pending)
	d := testDB(t)
	detail := pending
	fetch := syncOneFetch(t, syncSummary, func() (BrowserResponse, error) {
		return BrowserResponse{Status: 200, Body: []byte(detail)}, nil
	})
	_, err := syncClaudeAI(t.Context(), d, fetch, BrowserSyncOptions{}, nil)
	require.NoError(t, err)
	before, err := d.GetAllMessages(t.Context(), id)
	require.NoError(t, err)
	require.Len(t, before, 2)
	require.Len(t, before[1].ToolCalls, 1)
	require.Empty(t, before[1].ToolCalls[0].ResultContent)

	detail = done
	require.NoError(t, d.ResetAllMtimes(t.Context()))
	stats, err := syncClaudeAI(t.Context(), d, fetch, BrowserSyncOptions{}, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, stats.Updated)
	after, err := d.GetAllMessages(t.Context(), id)
	require.NoError(t, err)
	require.Len(t, after, 2)
	assert.Equal(t, before[1].Content, after[1].Content)
	require.Len(t, after[1].ToolCalls, 1)
	assert.Equal(t, "hello2.txt", after[1].ToolCalls[0].ResultContent)
}

// Under the transcripts policy a result that gains output keeps only its new
// length. The replace guard ignores lengths, so Sync must still write them,
// and must not count the chat as failed on every Sync.
func TestSyncClaudeAITranscriptsResultGainsOutput(t *testing.T) {
	const id = "claude-ai:22222222-2222-4222-8222-222222222222"
	withResult := func(output string) string {
		return strings.Replace(syncDetail, `{"type":"text","text":"Chosen reply"}`,
			`{"type":"text","text":"Chosen reply"},`+
				`{"type":"tool_use","id":"cblk_one","name":"Bash","input":{"command":"ls"}},`+
				`{"type":"tool_result","tool_use_id":"cblk_one","is_error":false,"content":[{"type":"text","text":"`+output+`"}]}`, 1)
	}
	d := testDB(t)
	d.SetArchiveContent(config.ArchiveContentTranscripts)
	detail := withResult("")
	fetch := syncOneFetch(t, syncSummary, func() (BrowserResponse, error) {
		return BrowserResponse{Status: 200, Body: []byte(detail)}, nil
	})
	stats, err := syncClaudeAI(t.Context(), d, fetch, BrowserSyncOptions{}, nil)
	require.NoError(t, err)
	require.Equal(t, 1, stats.Imported)
	before, err := d.GetAllMessages(t.Context(), id)
	require.NoError(t, err)
	require.Len(t, before, 2)
	require.Len(t, before[1].ToolCalls, 1)
	require.Zero(t, before[1].ToolCalls[0].ResultContentLength)

	detail = withResult("hello2.txt")
	require.NoError(t, d.ResetAllMtimes(t.Context()))
	stats, err = syncClaudeAI(t.Context(), d, fetch, BrowserSyncOptions{}, nil)
	require.NoError(t, err)
	assert.Zero(t, stats.Errors)
	assert.Equal(t, 1, stats.Updated)
	after, err := d.GetAllMessages(t.Context(), id)
	require.NoError(t, err)
	require.Len(t, after, 2)
	require.Len(t, after[1].ToolCalls, 1)
	call := after[1].ToolCalls[0]
	assert.Empty(t, call.ResultContent)
	assert.Equal(t, 10, call.ResultContentLength)
	require.Len(t, call.ResultEvents, 1)
	assert.Equal(t, 10, call.ResultEvents[0].ContentLength)

	require.NoError(t, d.ResetAllMtimes(t.Context()))
	stats, err = syncClaudeAI(t.Context(), d, fetch, BrowserSyncOptions{}, nil)
	require.NoError(t, err)
	assert.Zero(t, stats.Errors)
	assert.Zero(t, stats.Updated)
}

func TestSyncClaudeAIKeepsPinWhenAttachmentGainsText(t *testing.T) {
	ctx, d := t.Context(), testDB(t)
	before := strings.Replace(attachmentChat(""), "10:05:00.123456Z", "10:04:00Z", 1)
	before = strings.NewReplacer(`"uuid":"root",`, "", `"uuid":"reply",`, "").Replace(before)
	_, err := ImportClaudeAI(ctx, d, strings.NewReader("["+before+"]"), nil)
	require.NoError(t, err)
	rows, err := d.GetAllMessages(ctx, attachmentChatID)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	_, err = d.PinMessage(ctx, attachmentChatID, rows[0].ID, new("prompt"))
	require.NoError(t, err)
	fetch := syncOneFetch(t, syncSummary, func() (BrowserResponse, error) {
		return BrowserResponse{Status: 200, Body: []byte(attachmentChat("first"))}, nil
	})
	stats, err := syncClaudeAI(ctx, d, fetch, BrowserSyncOptions{}, nil)
	require.NoError(t, err)
	require.Equal(t, 1, stats.Updated)
	assert.Empty(t, replacedCopies(t, d, attachmentChatID))
	pins, err := d.ListPinnedMessages(ctx, attachmentChatID, "")
	require.NoError(t, err)
	require.Len(t, pins, 1)
	assert.Equal(t, new("prompt"), pins[0].Note)
	assert.Equal(t, 0, pins[0].Ordinal)
}

func TestSyncClaudeAIExpiresToolImageOnAppend(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := testDB(t)
	d.SetAssetsDir(t.TempDir())
	d.SetToolResultImages(config.ToolResultImagesOffload)
	detail := strings.Replace(syncDetail, `{"type":"text","text":"Chosen reply"}`,
		`{"type":"tool_use","id":"shot","name":"Read","input":{}},
		{"type":"tool_result","tool_use_id":"shot","content":[
			{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAEC"}}]}`, 1)
	syncChat := func(leaf string) ImportStats {
		t.Helper()
		summary := strings.Replace(syncSummary, "reply", leaf, 1)
		stats, err := syncClaudeAI(ctx, d, syncOneFetch(t, summary, func() (BrowserResponse, error) {
			return BrowserResponse{Status: 200, Body: []byte(detail)}, nil
		}), BrowserSyncOptions{}, nil)
		require.NoError(t, err)
		return stats
	}
	require.Equal(t, 1, syncChat("reply").Imported)
	files, err := os.ReadDir(d.AssetsDir())
	require.NoError(t, err)
	require.Len(t, files, 1)
	d.ToolPayloadRetentionDays = 30
	detail = strings.Replace(strings.TrimSuffix(detail, "]}")+`,
		{"uuid":"next","parent_message_uuid":"reply","sender":"human","text":"Continue","created_at":"2026-03-01T10:04:00Z"}]}`,
		`"current_leaf_message_uuid":"reply"`, `"current_leaf_message_uuid":"next"`, 1)
	require.Equal(t, 1, syncChat("next").Updated)
	require.NoFileExists(t, filepath.Join(d.AssetsDir(), files[0].Name()))
	_, err = d.ExpireToolPayloads(ctx, time.Now())
	require.NoError(t, err)
	require.NoFileExists(t, filepath.Join(d.AssetsDir(), files[0].Name()))
}

func TestSyncClaudeAIRejectsDamagedUUIDsWithoutCollision(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := testDB(t)
	listPage := `{"data":[` +
		`{"uuid":"chat-\ud83d","updated_at":"2026-03-01T10:05:00Z","current_leaf_message_uuid":"reply"},` +
		`{"uuid":"chat-\ud83e","updated_at":"2026-03-01T10:05:00Z","current_leaf_message_uuid":"reply"},` +
		"{\"uuid\":\"chat-\xff\",\"updated_at\":\"2026-03-01T10:05:00Z\",\"current_leaf_message_uuid\":\"reply\"}," +
		syncSummary +
		`],"has_more":false}`
	stats, err := syncClaudeAI(ctx, d, func(_ context.Context, path string) (BrowserResponse, error) {
		switch {
		case path == "/api/organizations":
			return BrowserResponse{Status: 200, Body: []byte(syncOrgs)}, nil
		case strings.Contains(path, "/chat_conversations_v2"):
			return BrowserResponse{Status: 200, Body: []byte(listPage)}, nil
		default:
			require.Contains(t, path, "22222222-2222-4222-8222-222222222222")
			return BrowserResponse{Status: 200, Body: []byte(syncDetail)}, nil
		}
	}, BrowserSyncOptions{}, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, stats.Imported)
	assert.Equal(t, 3, stats.Errors)
	page, err := d.ListSessions(ctx, db.SessionFilter{Limit: 10})
	require.NoError(t, err)
	require.Len(t, page.Sessions, 1)
	assert.Equal(t, "claude-ai:22222222-2222-4222-8222-222222222222", page.Sessions[0].ID)
}
