package server

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
)

func TestSavedChatGPTProjectRejectsExternalOrConversationLinks(t *testing.T) {
	for _, link := range []string{
		"https://chatgpt.com.invalid/g/g-p-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa/project",
		"https://www.chatgpt.com/g/g-p-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa/project",
		"https://chatgpt.com:8443/g/g-p-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa/project",
		"http://chatgpt.com/g/g-p-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa/project",
		"https://chatgpt.com/g/g-p-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa/c/example",
		"https://chatgpt.com/g/g-p-not-a-project/project",
	} {
		_, err := parseChatGPTProjectLink(link, "")
		require.Error(t, err, link)
	}
}

func TestSavedChatGPTProjectLinkNormalizationEdgeCases(t *testing.T) {
	const id = "g-p-abcdef0123456789abcdef0123456789"
	const fallbackName = "Project 23456789"
	for _, tc := range []struct {
		name     string
		link     string
		explicit string
		wantName string
		wantErr  bool
	}{
		{
			name:     "uppercase ID normalized",
			link:     "https://CHATGPT.COM/g/G-P-ABCDEF0123456789ABCDEF0123456789-My-Project/project",
			wantName: "My Project",
		},
		{
			name:     "dash-only slug falls back to default",
			link:     "https://chatgpt.com/g/" + id + "---/project",
			wantName: fallbackName,
		},
		{
			name:     "slug longer than 80 runes falls back to default",
			link:     "https://chatgpt.com/g/" + id + "-" + strings.Repeat("a", 81) + "/project",
			wantName: fallbackName,
		},
		{
			name:     "invalid UTF-8 slug falls back to default",
			link:     "https://chatgpt.com/g/" + id + "-%FF/project",
			wantName: fallbackName,
		},
		{
			name:     "control char slug falls back to default",
			link:     "https://chatgpt.com/g/" + id + "-bad%00slug/project",
			wantName: fallbackName,
		},
		{
			name:     "control char explicit name rejected",
			link:     "https://chatgpt.com/g/" + id + "/project",
			explicit: "bad\x00name",
			wantErr:  true,
		},
		{
			name:     "invalid UTF-8 explicit name rejected",
			link:     "https://chatgpt.com/g/" + id + "/project",
			explicit: string([]byte{0xff, 0xfe}),
			wantErr:  true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseChatGPTProjectLink(tc.link, tc.explicit)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, config.ChatGPTProject{ID: id, Name: tc.wantName, Selected: true}, got)
		})
	}
}

func chatGPTProjectRequest(t *testing.T, srv *Server, method, route, body, forwarded string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, route, strings.NewReader(body))
	req.Host = "127.0.0.1:0"
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("Origin", "http://127.0.0.1:0")
	req.Header.Set("Content-Type", "application/json")
	if forwarded != "" {
		req.Header.Set("Forwarded", forwarded)
	}
	res := httptest.NewRecorder()
	srv.Handler().ServeHTTP(res, req)
	return res
}

func TestSavedChatGPTProjectRoutes(t *testing.T) {
	t.Parallel()
	const first = "g-p-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const second = "g-p-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	const path = "/api/v1/import/chatgpt/projects"
	srv := testServer(t, 5*time.Second)
	request := func(method, route, body string) *httptest.ResponseRecorder {
		return chatGPTProjectRequest(t, srv, method, route, body, "")
	}
	state := func() chatGPTProjectState {
		t.Helper()
		res := request(http.MethodGet, path, "")
		require.Equal(t, http.StatusOK, res.Code, res.Body.String())
		var state chatGPTProjectState
		require.NoError(t, json.Unmarshal(res.Body.Bytes(), &state))
		return state
	}
	assert.Equal(t, chatGPTProjectState{Projects: []chatGPTProjectConfig{}, SelectedProjectIDs: []string{}, IncludeRegular: true}, state())

	saved := request(http.MethodPost, path, `{"url":"https://chatgpt.com/g/`+first+`-test-name/project?shared=ignored"}`)
	require.Equal(t, http.StatusOK, saved.Code, saved.Body.String())
	require.Equal(t, http.StatusOK, request(http.MethodPost, path, `{"url":"https://chatgpt.com/g/`+second+`/project","name":"Research"}`).Code)
	firstURL := "https://chatgpt.com/g/" + first + "/project"
	secondURL := "https://chatgpt.com/g/" + second + "/project"
	assert.Equal(t, chatGPTProjectState{
		Projects:           []chatGPTProjectConfig{{ID: first, URL: firstURL, Name: "test name"}, {ID: second, URL: secondURL, Name: "Research"}},
		SelectedProjectIDs: []string{first, second},
		IncludeRegular:     true,
	}, state())

	require.Equal(t, http.StatusNoContent, request(http.MethodPut, path+"/selection", `{"project_ids":["`+second+`"],"include_regular":false}`).Code)
	assert.Equal(t, http.StatusBadRequest, request(http.MethodPut, path+"/selection", `{"project_ids":["g-p-cccccccccccccccccccccccccccccccc"],"include_regular":true}`).Code)
	// Saving a known link again renames it and keeps its selection.
	require.Equal(t, http.StatusOK, request(http.MethodPost, path, `{"url":"`+firstURL+`","name":"Renamed"}`).Code)
	assert.Equal(t, chatGPTProjectState{
		Projects:           []chatGPTProjectConfig{{ID: first, URL: firstURL, Name: "Renamed"}, {ID: second, URL: secondURL, Name: "Research"}},
		SelectedProjectIDs: []string{second},
		IncludeRegular:     false,
	}, state())

	require.Equal(t, http.StatusNoContent, request(http.MethodDelete, path+"/"+second, "").Code)
	assert.Equal(t, http.StatusNotFound, request(http.MethodDelete, path+"/"+second, "").Code)
	assert.Equal(t, chatGPTProjectState{
		Projects:           []chatGPTProjectConfig{{ID: first, URL: firstURL, Name: "Renamed"}},
		SelectedProjectIDs: []string{},
		IncludeRegular:     false,
	}, state())

	// The daemon reads the same table the next time it loads config.toml.
	var file struct {
		Agents map[string]struct {
			Projects       []config.ChatGPTProject
			IncludeRegular *bool `toml:"include_regular"`
		}
	}
	_, err := toml.DecodeFile(filepath.Join(srv.cfg.DataDir, "config.toml"), &file)
	require.NoError(t, err)
	chat := file.Agents["chatgpt"]
	assert.Equal(t, []config.ChatGPTProject{{ID: first, Name: "Renamed"}}, chat.Projects)
	require.NotNil(t, chat.IncludeRegular)
	assert.False(t, *chat.IncludeRegular)

	// Nothing is selected, so Sync refuses before it reaches Chrome.
	res := request(http.MethodPost, "/api/v1/import/chatgpt/sync?browser=chrome", "")
	assert.Equal(t, http.StatusConflict, res.Code)
	assert.Contains(t, res.Body.String(), "chatgpt_scope_empty")

	for _, route := range []struct{ method, path string }{
		{http.MethodGet, path},
		{http.MethodPut, path + "/selection"},
		{http.MethodDelete, path + "/" + first},
	} {
		assert.Equal(t, http.StatusForbidden, chatGPTProjectRequest(t, srv, route.method, route.path, `{"project_ids":[],"include_regular":true}`, "for=192.0.2.10").Code, route)
	}

	// Deleting the last saved Project leaves the config valid for subsequent edits.
	require.Equal(t, http.StatusNoContent, request(http.MethodDelete, path+"/"+first, "").Code)
	require.Equal(t, http.StatusNoContent, request(http.MethodPut, path+"/selection", `{"project_ids":[],"include_regular":true}`).Code)
	assert.Equal(t, chatGPTProjectState{Projects: []chatGPTProjectConfig{}, SelectedProjectIDs: []string{}, IncludeRegular: true}, state())
}

func TestChatGPTProjectRoutesRefuseInvalidTable(t *testing.T) {
	t.Parallel()
	const path = "/api/v1/import/chatgpt/projects"
	srv := testServer(t, 5*time.Second)
	const broken = "[agents.chatgpt]\ninclude_regular = \"no\"\n"
	configPath := filepath.Join(srv.cfg.DataDir, "config.toml")
	require.NoError(t, os.WriteFile(configPath, []byte(broken), 0o600))
	res := chatGPTProjectRequest(t, srv, http.MethodPost, path, `{"url":"https://chatgpt.com/g/g-p-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa/project"}`, "")
	assert.Equal(t, http.StatusConflict, res.Code)
	assert.Contains(t, res.Body.String(), "chatgpt_config_invalid")
	data, err := os.ReadFile(configPath)
	require.NoError(t, err)
	assert.Equal(t, broken, string(data))
	// The failed edit also stops Sync and the list until the table is fixed.
	for _, route := range []struct{ method, path string }{
		{http.MethodGet, path},
		{http.MethodPost, "/api/v1/import/chatgpt/sync?browser=chrome"},
	} {
		res := chatGPTProjectRequest(t, srv, route.method, route.path, "", "")
		assert.Equal(t, http.StatusConflict, res.Code, route)
		assert.Contains(t, res.Body.String(), "include_regular", route)
	}
}

func TestSavedChatGPTProjectRoutesArchiveChecks(t *testing.T) {
	const id = "g-p-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	for _, tc := range []struct {
		name     string
		readOnly bool
		want     string
	}{
		{"read only", true, "import not available in read-only mode"},
		{"non local archive", false, "sync requires a local archive"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := testServer(t, 5*time.Second)
			srv.db = chromeStatusStore{Store: srv.db, readOnly: tc.readOnly}
			for _, endpoint := range []struct {
				method string
				path   string
				body   string
			}{
				{http.MethodGet, "/api/v1/import/chatgpt/projects", ""},
				{http.MethodPost, "/api/v1/import/chatgpt/projects", `{"url":"https://chatgpt.com/g/` + id + `/project"}`},
				{http.MethodPut, "/api/v1/import/chatgpt/projects/selection", `{"project_ids":[],"include_regular":true}`},
				{http.MethodDelete, "/api/v1/import/chatgpt/projects/" + id, ""},
			} {
				req := httptest.NewRequestWithContext(t.Context(), endpoint.method, endpoint.path, strings.NewReader(endpoint.body))
				req.Host = "127.0.0.1:0"
				req.RemoteAddr = "127.0.0.1:1234"
				req.Header.Set("Origin", "http://127.0.0.1:0")
				req.Header.Set("Content-Type", "application/json")
				res := httptest.NewRecorder()
				srv.Handler().ServeHTTP(res, req)
				assert.Equal(t, http.StatusNotImplemented, res.Code, endpoint.method+" "+endpoint.path)
				assert.Contains(t, res.Body.String(), tc.want, endpoint.method+" "+endpoint.path)
			}
		})
	}
}

func TestConfigSaveReportsParseError(t *testing.T) {
	t.Parallel()
	srv := testServer(t, 5*time.Second)
	require.NoError(t, os.WriteFile(filepath.Join(srv.cfg.DataDir, "config.toml"), []byte("port = ]"), 0o600))
	for _, tt := range []struct{ method, path, body string }{
		{http.MethodPut, "/api/v1/settings", `{"chart_palette":"matplotlib"}`},
		{http.MethodPost, "/api/v1/config/terminal", `{"mode":"auto"}`},
		{http.MethodPost, "/api/v1/import/chatgpt/projects", `{"url":"https://chatgpt.com/g/g-p-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa/project"}`},
	} {
		res := chatGPTProjectRequest(t, srv, tt.method, tt.path, tt.body, "")
		assert.Equal(t, http.StatusConflict, res.Code, res.Body.String())
		assert.Contains(t, res.Body.String(), "config.toml: line 1", tt.path)
	}
}
