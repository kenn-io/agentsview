package server

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSavedChatGPTProjectsNormalizeAndRetainMultipleLinks(t *testing.T) {
	const firstID = "g-p-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const secondID = "g-p-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	file := filepath.Join(t.TempDir(), "chatgpt-projects.json")
	first, err := parseChatGPTProjectLink("https://chatgpt.com/g/"+firstID+"-test-name/project?shared=ignored", "")
	require.NoError(t, err)
	assert.Equal(t, chatGPTProjectConfig{ID: firstID, URL: "https://chatgpt.com/g/" + firstID + "/project", Name: "test name"}, first)
	require.NoError(t, saveChatGPTProject(file, first))
	second, err := parseChatGPTProjectLink("https://chatgpt.com/g/"+secondID+"/project", "Another test")
	require.NoError(t, err)
	require.NoError(t, saveChatGPTProject(file, second))
	first.Name = "Renamed"
	require.NoError(t, saveChatGPTProject(file, first))
	saved, err := readChatGPTProjects(file)
	require.NoError(t, err)
	assert.Equal(t, []chatGPTProjectConfig{first, second}, saved.Projects)
}

func TestSavedChatGPTProjectRejectsExternalOrConversationLinks(t *testing.T) {
	for _, link := range []string{
		"https://chatgpt.com.invalid/g/g-p-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa/project",
		"http://chatgpt.com/g/g-p-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa/project",
		"https://chatgpt.com/g/g-p-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa/c/example",
		"https://chatgpt.com/g/g-p-not-a-project/project",
	} {
		_, err := parseChatGPTProjectLink(link, "")
		require.Error(t, err, link)
	}
}

func TestSavedChatGPTProjectSelection(t *testing.T) {
	const firstID = "g-p-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const secondID = "g-p-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	file := filepath.Join(t.TempDir(), "chatgpt-projects.json")
	for _, id := range []string{firstID, secondID} {
		project, err := parseChatGPTProjectLink("https://chatgpt.com/g/"+id+"/project", "")
		require.NoError(t, err)
		require.NoError(t, saveChatGPTProject(file, project))
	}
	got, err := readChatGPTProjects(file)
	require.NoError(t, err)
	assert.Empty(t, got.SelectedProjectIDs)
	assert.True(t, got.IncludeRegular)
	require.NoError(t, saveChatGPTProjectSelection(file, []string{secondID, firstID, secondID}, true))
	require.ErrorIs(t, saveChatGPTProjectSelection(file, []string{"unregistered"}, false), errUnknownChatGPTProject)
	got, err = readChatGPTProjects(file)
	require.NoError(t, err)
	assert.Equal(t, []string{secondID, firstID}, got.SelectedProjectIDs)
	assert.True(t, got.IncludeRegular)
	assert.Len(t, got.Projects, 2)
	require.NoError(t, saveChatGPTProjectSelection(file, nil, false))
	got, err = readChatGPTProjects(file)
	require.NoError(t, err)
	assert.Empty(t, got.SelectedProjectIDs)
	assert.False(t, got.IncludeRegular)
	assert.Len(t, got.Projects, 2)
}

func TestSavedChatGPTProjectRoutes(t *testing.T) {
	const id = "g-p-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const path = "/api/v1/import/chatgpt/projects"
	srv := testServer(t, 5*time.Second)
	request := func(method, route, body, forwarded string) *httptest.ResponseRecorder {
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
	require.Equal(t, http.StatusOK, request(http.MethodPost, path,
		`{"url":"https://chatgpt.com/g/`+id+`/project","name":"Example"}`, "").Code)
	require.Equal(t, http.StatusNoContent, request(http.MethodPut, path+"/selection",
		`{"project_ids":["`+id+`"],"include_regular":true}`, "").Code)
	assert.Equal(t, http.StatusForbidden, request(http.MethodPut, path+"/selection",
		`{"project_ids":[],"include_regular":false}`, "for=192.0.2.10").Code)
	assert.Equal(t, http.StatusForbidden, request(http.MethodGet, path, "", "for=192.0.2.10").Code)
	public := request(http.MethodGet, path, "", "")
	require.Equal(t, http.StatusOK, public.Code)
	var state chatGPTProjectState
	require.NoError(t, json.Unmarshal(public.Body.Bytes(), &state))
	assert.Equal(t, []string{id}, state.SelectedProjectIDs)
	assert.True(t, state.IncludeRegular)
	assert.Equal(t, http.StatusBadRequest, request(http.MethodPost,
		"/api/v1/import/chatgpt/sync?browser=chrome&project_ids=invalid", "", "").Code)
}
