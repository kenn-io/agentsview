package importer

import (
	"context"
	"encoding/json/jsontext"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
)

func chatGPTProjects(ids ...string) []config.ChatGPTProject {
	projects := make([]config.ChatGPTProject, len(ids))
	for i, id := range ids {
		projects[i] = config.ChatGPTProject{ID: id, Name: "Project " + strconv.Itoa(i+1), Selected: true}
	}
	return projects
}

func TestSyncChatGPTProjectPagesAndUpdatesInPlace(t *testing.T) {
	const project = "g-p-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const anotherProject = "g-p-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	const second = "33333333-3333-4333-8333-333333333333"
	store := testDB(t)
	details := map[string]int{}
	sync := func(updated float64, followup bool) ImportStats {
		t.Helper()
		stats, err := syncChatGPT(t.Context(), store, func(_ context.Context, path string) (BrowserResponse, error) {
			switch path {
			case "/backend-api/gizmos/" + project + "/conversations?cursor=0&limit=20":
				body := fmt.Sprintf(`{"items":[{"id":%q,"update_time":%g}],"cursor":"next+/="}`, chatGPTSyncID, updated)
				return BrowserResponse{Status: 200, Body: []byte(body)}, nil
			case "/backend-api/gizmos/" + project + "/conversations?cursor=next%2B%2F%3D&limit=20":
				body := fmt.Sprintf(`{"items":[{"id":%q,"update_time":%g}],"cursor":null}`, chatGPTSyncID, updated)
				return BrowserResponse{Status: 200, Body: []byte(body)}, nil
			case "/backend-api/gizmos/" + anotherProject + "/conversations?cursor=0&limit=20":
				body := fmt.Sprintf(`{"items":[{"id":%q,"update_time":%g},{"id":%q,"update_time":1}]}`, chatGPTSyncID, updated, second)
				return BrowserResponse{Status: 200, Body: []byte(body)}, nil
			case "/backend-api/conversation/" + chatGPTSyncID:
				details[chatGPTSyncID]++
				return BrowserResponse{Status: 200, Body: []byte(chatGPTSyncDetail(updated, followup, "Project question"))}, nil
			case "/backend-api/conversation/" + second:
				details[second]++
				body := strings.ReplaceAll(chatGPTSyncDetail(1, false, "Other Project question"), chatGPTSyncID, second)
				return BrowserResponse{Status: 200, Body: []byte(body)}, nil
			default:
				require.Failf(t, "request outside the selected Projects", "%s", path)
				return BrowserResponse{}, nil
			}
		}, BrowserSyncOptions{ChatGPTProjects: chatGPTProjects(project, anotherProject)}, nil)
		require.NoError(t, err)
		assert.Zero(t, stats.Errors)
		return stats
	}
	assert.Equal(t, 2, sync(1, false).Imported)
	assert.Equal(t, 2, sync(1, false).Skipped)
	assert.Equal(t, map[string]int{chatGPTSyncID: 1, second: 1}, details)
	increment := sync(2, true)
	assert.Equal(t, 1, increment.Updated)
	assert.Equal(t, 1, increment.Skipped)
	assert.Equal(t, map[string]int{chatGPTSyncID: 2, second: 1}, details)
	messages, err := store.GetAllMessages(t.Context(), "chatgpt:"+chatGPTSyncID)
	require.NoError(t, err)
	assert.Equal(t, []string{"Project question", "Answer", "Follow up", "Second answer"}, messageContents(messages))
	assert.Empty(t, replacedCopies(t, store, "chatgpt:"+chatGPTSyncID))
}

func TestSyncChatGPTProjectRejectsRepeatedCursor(t *testing.T) {
	const project = "g-p-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	store := testDB(t)
	calls := 0
	_, err := syncChatGPT(t.Context(), store, func(_ context.Context, _ string) (BrowserResponse, error) {
		calls++
		body := fmt.Sprintf(`{"items":[{"id":%q,"update_time":1}],"cursor":"0"}`, chatGPTSyncID)
		return BrowserResponse{Status: 200, Body: []byte(body)}, nil
	}, BrowserSyncOptions{ChatGPTProjects: chatGPTProjects(project)}, nil)
	require.ErrorContains(t, err, project)
	require.ErrorContains(t, err, "repeated pagination cursor")
	assert.Equal(t, 1, calls)
}

func TestSyncChatGPTProjectStopsOnEmptyPageWithCursor(t *testing.T) {
	const project = "g-p-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	store := testDB(t)
	calls := 0
	stats, err := syncChatGPT(t.Context(), store, func(_ context.Context, _ string) (BrowserResponse, error) {
		calls++
		return BrowserResponse{Status: 200, Body: []byte(`{"items":[],"cursor":"next"}`)}, nil
	}, BrowserSyncOptions{ChatGPTProjects: chatGPTProjects(project)}, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, calls)
	assert.Zero(t, stats.Imported)
	assert.Zero(t, stats.Errors)
}

func TestSyncChatGPTUnavailableProjectDoesNotStopOtherScopes(t *testing.T) {
	const missing = "g-p-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const project = "g-p-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	const regularID = "33333333-3333-4333-8333-333333333333"
	for _, tc := range []struct {
		status int
		want   string
	}{
		{403, `ChatGPT Project "Project 1" (` + missing + `): ChatGPT access denied (HTTP 403)`},
		{404, `ChatGPT Project "Project 1" (` + missing + `): ChatGPT returned HTTP 404`},
	} {
		t.Run(fmt.Sprintf("HTTP_%d", tc.status), func(t *testing.T) {
			store := testDB(t)
			fetch := func(_ context.Context, path string) (BrowserResponse, error) {
				switch path {
				case "/backend-api/gizmos/" + missing + "/conversations?cursor=0&limit=20":
					return BrowserResponse{Status: tc.status}, nil
				case "/backend-api/gizmos/" + project + "/conversations?cursor=0&limit=20":
					return BrowserResponse{Status: 200, Body: []byte(fmt.Sprintf(`{"items":[{"id":%q,"update_time":1}]}`, chatGPTSyncID))}, nil
				case chatGPTRequest(chatGPTListRequest, "", 0, false):
					return BrowserResponse{Status: 200, Body: []byte(fmt.Sprintf(`{"items":[{"id":%q,"update_time":1}],"total":1}`, regularID))}, nil
				case chatGPTRequest(chatGPTListRequest, "", 0, true):
					return BrowserResponse{Status: 200, Body: []byte(`{"items":[],"total":0}`)}, nil
				case chatGPTRequest(chatGPTDetailRequest, chatGPTSyncID, 0, false):
					return BrowserResponse{Status: 200, Body: []byte(chatGPTSyncDetail(1, false, "Project question"))}, nil
				case chatGPTRequest(chatGPTDetailRequest, regularID, 0, false):
					body := strings.ReplaceAll(chatGPTSyncDetail(1, false, "Regular question"), chatGPTSyncID, regularID)
					return BrowserResponse{Status: 200, Body: []byte(body)}, nil
				default:
					require.Failf(t, "request outside the selected scopes", "%s", path)
					return BrowserResponse{}, nil
				}
			}
			stats, err := syncChatGPT(t.Context(), store, fetch, BrowserSyncOptions{
				ChatGPTProjects: chatGPTProjects(missing, project), ChatGPTIncludeRegular: true,
			}, nil)
			require.EqualError(t, err, tc.want)
			assert.Equal(t, 2, stats.Imported)
			assert.Equal(t, 1, stats.Errors)
		})
	}
}

func TestSyncChatGPTProjectServerErrorStopsSync(t *testing.T) {
	const project = "g-p-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	store := testDB(t)
	calls := 0
	_, err := syncChatGPT(t.Context(), store, func(_ context.Context, _ string) (BrowserResponse, error) {
		calls++
		return BrowserResponse{Status: 400}, nil
	}, BrowserSyncOptions{ChatGPTProjects: chatGPTProjects(project), ChatGPTIncludeRegular: true}, nil)
	require.EqualError(t, err, `ChatGPT Project "Project 1" (`+project+`): ChatGPT returned HTTP 400`)
	assert.Equal(t, 1, calls)
}

func TestChatGPTProjectCursorParsing(t *testing.T) {
	for _, tc := range []struct {
		name    string
		raw     string
		want    string
		wantErr bool
	}{
		{name: "null", raw: `null`, want: ""},
		{name: "empty string", raw: `""`, want: ""},
		{name: "string", raw: `"abc+/="`, want: "abc+/="},
		{name: "numeric", raw: `42`, want: "42"},
		{name: "max length string", raw: `"` + strings.Repeat("x", 512) + `"`, want: strings.Repeat("x", 512)},
		{name: "too long string", raw: `"` + strings.Repeat("x", 513) + `"`, wantErr: true},
		{name: "object rejected", raw: `{"next":1}`, wantErr: true},
		{name: "negative number rejected", raw: `-1`, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := chatGPTProjectCursor(jsontext.Value(tc.raw))
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestSyncChatGPTProjectAndRegularChatsDeduplicate(t *testing.T) {
	const project = "g-p-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const regularID = "33333333-3333-4333-8333-333333333333"
	projectList := "/backend-api/gizmos/" + project + "/conversations?cursor=0&limit=20"
	activeList := chatGPTRequest(chatGPTListRequest, "", 0, false)
	archivedList := chatGPTRequest(chatGPTListRequest, "", 0, true)
	projectDetail := chatGPTRequest(chatGPTDetailRequest, chatGPTSyncID, 0, false)
	regularDetail := chatGPTRequest(chatGPTDetailRequest, regularID, 0, false)
	var requests []string
	fetch := func(_ context.Context, path string) (BrowserResponse, error) {
		requests = append(requests, path)
		var body string
		switch path {
		case projectList:
			body = fmt.Sprintf(`{"items":[{"id":%q,"update_time":1}]}`, chatGPTSyncID)
		case activeList:
			body = fmt.Sprintf(`{"items":[{"id":%q,"update_time":20},{"id":%q,"update_time":1}],"total":2}`, chatGPTSyncID, regularID)
		case archivedList:
			body = `{"items":[],"total":0}`
		case projectDetail:
			body = chatGPTSyncDetail(20, false, "Project question")
		case regularDetail:
			body = strings.ReplaceAll(chatGPTSyncDetail(1, false, "Regular question"), chatGPTSyncID, regularID)
		default:
			require.Failf(t, "request outside the selected scopes", "%s", path)
		}
		return BrowserResponse{Status: 200, Body: []byte(body)}, nil
	}
	store := testDB(t)
	opts := BrowserSyncOptions{
		ChatGPTProjects: chatGPTProjects(project), ChatGPTIncludeRegular: true,
	}
	stats, err := syncChatGPT(t.Context(), store, fetch, opts, nil)
	require.NoError(t, err)
	assert.Equal(t, 2, stats.Imported)
	assert.Equal(t, []string{projectList, activeList, archivedList, projectDetail, regularDetail}, requests)
	requests = nil
	stats, err = syncChatGPT(t.Context(), store, fetch, opts, nil)
	require.NoError(t, err)
	assert.Equal(t, 2, stats.Skipped)
	assert.Equal(t, []string{projectList, activeList, archivedList}, requests)
}

func TestSyncChatGPTProjectFindsAnOldChatAfterUnchangedPrefix(t *testing.T) {
	const project = "g-p-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const lateID = "33333333-3333-4333-8333-333333333333"
	store := testDB(t)
	items := make([]string, 11)
	for i := range items {
		id := fmt.Sprintf("22222222-2222-4222-8222-%012d", i)
		items[i] = fmt.Sprintf(`{"id":%q,"update_time":10}`, id)
	}
	list := "/backend-api/gizmos/" + project + "/conversations?cursor="
	tail := false
	details := 0
	fetch := func(_ context.Context, path string) (BrowserResponse, error) {
		var body string
		switch path {
		case list + "0&limit=20":
			body = `{"items":[` + strings.Join(items, ",") + `],"cursor":"20"}`
		case list + "20&limit=20":
			body = `{"items":[]}`
			if tail {
				// Moving an old chat into a Project need not make its update time recent.
				body = fmt.Sprintf(`{"items":[{"id":%q,"update_time":1}]}`, lateID)
			}
		default:
			id, ok := strings.CutPrefix(path, "/backend-api/conversation/")
			require.True(t, ok, path)
			update := 10.0
			if id == lateID {
				update = 1
			}
			body = strings.ReplaceAll(chatGPTSyncDetail(update, false, "Project question"), chatGPTSyncID, id)
			details++
		}
		return BrowserResponse{Status: 200, Body: []byte(body)}, nil
	}
	options := BrowserSyncOptions{ChatGPTProjects: chatGPTProjects(project)}
	first, err := syncChatGPT(t.Context(), store, fetch, options, nil)
	require.NoError(t, err)
	assert.Equal(t, len(items), first.Imported)

	tail = true
	details = 0
	second, err := syncChatGPT(t.Context(), store, fetch, options, nil)
	require.NoError(t, err)
	assert.Equal(t, len(items), second.Skipped)
	assert.Equal(t, 1, second.Imported)
	assert.Equal(t, 1, details)
}

func TestChatGPTDetailPacingOverlapsFetchTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var started []time.Time
		fetch := paceChatGPTDetails(func(_ context.Context, _ string) (BrowserResponse, error) {
			started = append(started, time.Now())
			time.Sleep(2 * time.Second)
			return BrowserResponse{}, nil
		}, 3*time.Second)
		for range 2 {
			_, err := fetch(t.Context(), "")
			require.NoError(t, err)
		}
		assert.Equal(t, start, started[0])
		assert.GreaterOrEqual(t, started[1].Sub(started[0]), 2600*time.Millisecond)
		assert.LessOrEqual(t, time.Since(start), 5400*time.Millisecond)

		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		defer cancel()
		_, err := fetch(ctx, "")
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Len(t, started, 2)
	})
}
