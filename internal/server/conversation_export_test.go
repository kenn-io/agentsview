package server_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"log"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/conversationdb"
	"go.kenn.io/agentsview/internal/server"
)

type conversationRetryLog struct {
	arrived chan struct{}
	once    sync.Once
}

func (w *conversationRetryLog) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("POST /api/v1/export/conversations/initialize")) {
		w.once.Do(func() { close(w.arrived) })
	}
	return len(p), nil
}

func TestInitializeConversationExportBuildsProjectionOnce(t *testing.T) {
	t.Parallel()
	te := setup(t)
	te.seedSession(t, "chat", "alpha", 1)
	require.NoError(t, te.db.InsertMessages(t.Context(), []db.Message{{
		SessionID: "chat", Role: "assistant", Content: "Saved reply", SourceUUID: "reply-one",
	}}))
	reader, err := archivedb.Wrap(db.OpenReadOnly(t.Context(), te.db.Path()))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reader.Close()) })
	_, err = reader.ExportConversationChanges(t.Context(), conversationdb.ConversationExportOptions{})
	require.ErrorIs(t, err, conversationdb.ErrConversationInitializationRequired, "sync leaves a fresh archive cold")

	var response struct {
		DatabaseID  string `json:"database_id"`
		Initialized bool   `json:"initialized"`
	}
	w := te.requestJSON(t, http.MethodPost, "/api/v1/export/conversations/initialize", "")
	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
	assert.True(t, response.Initialized)
	page, err := reader.ExportConversationChanges(t.Context(), conversationdb.ConversationExportOptions{})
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
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	firstExited := make(chan struct{})
	go func() {
		defer close(firstExited)
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v1/export/conversations/initialize", nil)
		te.handler.ServeHTTP(httptest.NewRecorder(), req)
	}()

	select {
	case <-buildStarted:
	case <-firstExited:
		require.FailNow(t, "first request exited before the build started")
	}
	cancel()

	retryDone := make(chan *httptest.ResponseRecorder, 1)
	retryExited := make(chan struct{})
	retryLog := &conversationRetryLog{arrived: make(chan struct{})}
	previousLog := log.Writer()
	log.SetOutput(retryLog)
	t.Cleanup(func() { log.SetOutput(previousLog) })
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
		<-firstExited
	})
	select {
	case <-retryLog.arrived:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "retry did not reach the server")
	}
	select {
	case w := <-retryDone:
		require.FailNow(t, "retry finished while the first build was paused", "body: %s", w.Body.String())
	case <-time.After(100 * time.Millisecond): //nolint:kennlint // deadlinetest: the first build holds the writer while the retry waits
	}
	releaseOnce.Do(func() { close(releaseBuild) })
	w := <-retryDone
	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
	var response struct {
		Initialized bool `json:"initialized"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
	assert.False(t, response.Initialized, "retry must reuse the first build")
	page, err := te.db.ExportConversationChanges(t.Context(), conversationdb.ConversationExportOptions{})
	require.NoError(t, err)
	require.Len(t, page.Changes, 1)
	change := page.Changes[0]
	body, err := te.db.GetConversationMessage(t.Context(), conversationdb.ConversationMessageOptions{
		DatabaseID: page.DatabaseID, SessionID: "chat", MessageID: change.MessageID, Revision: change.Revision,
	})
	require.NoError(t, err)
	require.NotNil(t, body.Text)
	assert.Equal(t, "Saved reply", *body.Text)
}

func TestInitializeConversationExportStopsWithServer(t *testing.T) {
	t.Parallel()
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
	page, err := te.db.ExportConversationChanges(t.Context(), conversationdb.ConversationExportOptions{})
	require.NoError(t, err)
	require.Len(t, page.Changes, 1)
}
