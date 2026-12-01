package server_test

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"runtime/pprof"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/server"
)

func TestInitializeConversationExportBuildsProjectionOnce(t *testing.T) {
	te := setup(t)
	te.seedSession(t, "chat", "alpha", 1)
	require.NoError(t, te.db.InsertMessages(t.Context(), []db.Message{{
		SessionID: "chat", Role: "assistant", Content: "Saved reply", SourceUUID: "reply-one",
	}}))
	reader, err := db.OpenReadOnly(t.Context(), te.db.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reader.Close()) })
	_, err = reader.ExportConversationChanges(t.Context(), db.ConversationExportOptions{})
	require.ErrorIs(t, err, db.ErrConversationInitializationRequired, "sync leaves a fresh archive cold")

	var response struct {
		DatabaseID  string `json:"database_id"`
		Initialized bool   `json:"initialized"`
	}
	w := te.requestJSON(t, http.MethodPost, "/api/v1/export/conversations/initialize", "")
	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
	assert.True(t, response.Initialized)
	page, err := reader.ExportConversationChanges(t.Context(), db.ConversationExportOptions{})
	require.NoError(t, err)
	assert.Equal(t, response.DatabaseID, page.DatabaseID)
	require.Len(t, page.Changes, 1)

	w = te.requestJSON(t, http.MethodPost, "/api/v1/export/conversations/initialize", "")
	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
	assert.False(t, response.Initialized, "an active archive is not rebuilt")
}

func TestInitializeConversationExportRetryAfterDisconnect(t *testing.T) {
	te := setupWithServerOpts(t, []server.Option{server.WithBaseContext(t.Context())})
	te.seedSession(t, "chat", "alpha", 1)
	require.NoError(t, te.db.InsertMessages(t.Context(), []db.Message{{
		SessionID: "chat", Role: "assistant", Content: "Saved reply", SourceUUID: "reply-one",
	}}))

	buildStarted := make(chan struct{})
	releaseBuild := make(chan struct{})
	var releaseOnce sync.Once
	var buildOnce sync.Once
	te.db.SetConversationBuildStartedForTest(func() {
		buildOnce.Do(func() {
			close(buildStarted)
			<-releaseBuild
		})
	})
	firstHandled := make(chan struct{})
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		te.handler.ServeHTTP(w, r)
		close(firstHandled)
	}))
	t.Cleanup(httpServer.Close)
	t.Cleanup(func() { releaseOnce.Do(func() { close(releaseBuild) }) })
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	firstDone := make(chan error, 1)
	go func() {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, httpServer.URL+"/api/v1/export/conversations/initialize", nil)
		if err == nil {
			req.Host = "example.com"
			var response *http.Response
			response, err = httpServer.Client().Do(req)
			if err == nil {
				err = response.Body.Close()
			}
		}
		firstDone <- err
	}()

	<-buildStarted
	cancel()
	require.Error(t, <-firstDone)

	retryDone := make(chan *httptest.ResponseRecorder, 1)
	retryExited := make(chan struct{})
	go func() {
		defer close(retryExited)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/export/conversations/initialize", nil)
		w := httptest.NewRecorder()
		te.handler.ServeHTTP(w, req)
		retryDone <- w
	}()
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(releaseBuild) })
		<-retryExited
	})
	// Observe the retry parked on the writer while the first build holds it.
	require.Eventually(t, func() bool {
		var stacks strings.Builder
		if err := pprof.Lookup("goroutine").WriteTo(&stacks, 2); err != nil {
			return false
		}
		for stack := range strings.SplitSeq(stacks.String(), "\n\n") {
			if strings.Contains(stack, "sync.Mutex.Lock") &&
				strings.Contains(stack, "(*DB).EnsureConversationExportInitialized") &&
				strings.Contains(stack, "TestInitializeConversationExportRetryAfterDisconnect.func") {
				return true
			}
		}
		return false
	}, 10*time.Second, 10*time.Millisecond)
	releaseOnce.Do(func() { close(releaseBuild) })
	<-firstHandled
	w := <-retryDone
	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
	var response struct {
		Initialized bool `json:"initialized"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
	assert.False(t, response.Initialized, "retry must reuse the first build")
	active, err := te.db.ConversationExportActive(t.Context())
	require.NoError(t, err)
	assert.True(t, active)
}

func TestInitializeConversationExportStopsResponseAfterDisconnect(t *testing.T) {
	te := setupWithServerOpts(t, []server.Option{server.WithBaseContext(t.Context())})
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	te.db.SetConversationBuildStartedForTest(cancel)
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v1/export/conversations/initialize", nil)
	w := httptest.NewRecorder()
	te.handler.ServeHTTP(w, req)

	active, err := te.db.ConversationExportActive(t.Context())
	require.NoError(t, err)
	assert.True(t, active, "the shared build finishes")
	assert.Empty(t, w.Body.String(), "a canceled request does not receive an initialization response")
}

func TestInitializeConversationExportStopsWithServer(t *testing.T) {
	baseCtx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	te := setupWithServerOpts(t, []server.Option{server.WithBaseContext(baseCtx)})
	te.seedSession(t, "chat", "alpha", 1)
	require.NoError(t, te.db.InsertMessages(t.Context(), []db.Message{{
		SessionID: "chat", Role: "assistant", Content: "Saved reply", SourceUUID: "reply-one",
	}}))
	buildStarted := make(chan struct{})
	releaseBuild := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(releaseBuild) }) })
	te.db.SetConversationBuildStartedForTest(func() {
		close(buildStarted)
		<-releaseBuild
	})
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/export/conversations/initialize", nil)
		w := httptest.NewRecorder()
		te.handler.ServeHTTP(w, req)
		done <- w
	}()
	<-buildStarted
	cancel()
	releaseOnce.Do(func() { close(releaseBuild) })
	<-done
	active, err := te.db.ConversationExportActive(t.Context())
	require.NoError(t, err)
	assert.False(t, active)

	te.db.SetConversationBuildStartedForTest(nil)
	initialized, err := te.db.EnsureConversationExportInitialized(t.Context())
	require.NoError(t, err)
	assert.True(t, initialized)
	page, err := te.db.ExportConversationChanges(t.Context(), db.ConversationExportOptions{})
	require.NoError(t, err)
	require.Len(t, page.Changes, 1)
}
