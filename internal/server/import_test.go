package server

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/importer"
)

func readImportEvents(t *testing.T, body io.Reader, handle func(string, string)) {
	t.Helper()
	scanner := bufio.NewScanner(body)
	event := ""
	terminal := false
	for scanner.Scan() {
		line := scanner.Text()
		if value, ok := strings.CutPrefix(line, "event: "); ok {
			event = value
		}
		if data, ok := strings.CutPrefix(line, "data: "); ok {
			handle(event, data)
			terminal = terminal || event == "done" || event == "error"
		}
	}
	require.NoError(t, scanner.Err())
	require.True(t, terminal, "import stream must finish with done or error")
}

// pipeResponseRecorder streams the response body through a pipe so a test
// can read server-sent events while the handler is still running.
type pipeResponseRecorder struct {
	*httptest.ResponseRecorder
	body *io.PipeWriter
}

func (r *pipeResponseRecorder) Write(p []byte) (int, error) {
	return r.body.Write(p)
}

func (r *pipeResponseRecorder) Flush() {}

func claudeAIRelayBody(t *testing.T, status int, body, retryAfter string) io.Reader {
	t.Helper()
	payload := map[string]any{"status": status, "body": body, "retry_after": retryAfter}
	if status == 0 {
		payload["body"], payload["error"] = "", body
	}
	data, err := json.Marshal(payload)
	require.NoError(t, err)
	return bytes.NewReader(data)
}

func TestClaudeAISyncRelay(t *testing.T) {
	t.Run("Retry-After in JSON", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			srv := testServer(t, 5*time.Second)
			request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/import/claude-ai/sync", nil)
			events, stream := io.Pipe()
			response := &pipeResponseRecorder{ResponseRecorder: httptest.NewRecorder(), body: stream}
			served := make(chan error, 1)
			go func() {
				srv.mux.ServeHTTP(response, request)
				served <- stream.Close()
			}()
			calls := 0
			var retriedAfter time.Duration
			var rateLimitedAt time.Time
			readImportEvents(t, events, func(event, data string) {
				if event == "error" {
					require.FailNow(t, data)
				}
				if event != "fetch" {
					return
				}
				var fetch struct {
					ID   string `json:"id"`
					Path string `json:"path"`
				}
				require.NoError(t, json.Unmarshal([]byte(data), &fetch))
				require.Equal(t, "/api/organizations", fetch.Path)
				calls++
				status, body := 429, ""
				if calls == 2 {
					status, body = 200, "[]"
					retriedAfter = time.Since(rateLimitedAt)
				} else {
					rateLimitedAt = time.Now()
				}
				answer := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/import/claude-ai/sync/results/"+fetch.ID, claudeAIRelayBody(t, status, body, "2"))
				answer.Header.Set("Content-Type", "application/json")
				result := httptest.NewRecorder()
				srv.mux.ServeHTTP(result, answer)
				require.Equal(t, http.StatusNoContent, result.Code)
			})
			require.NoError(t, <-served)
			assert.Equal(t, 2, calls)
			// The relayed retry_after of two seconds replaces the
			// one-second first backoff.
			assert.Equal(t, 2*time.Second, retriedAfter)
		})
	})
	t.Run("unknown result", func(t *testing.T) {
		srv := testServer(t, 5*time.Second)
		request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/import/claude-ai/sync/results/unknown", claudeAIRelayBody(t, 200, "{}", ""))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		srv.mux.ServeHTTP(response, request)
		assert.Equal(t, http.StatusNotFound, response.Code)
		assert.JSONEq(t, `{"error":"fetch request expired or already answered"}`, response.Body.String())
	})

	t.Run("large result stores session", func(t *testing.T) {
		srv := testServer(t, 5*time.Second)
		httpServer := httptest.NewServer(srv.mux)
		defer httpServer.Close()
		postResult := func(id, body string, want int) {
			post, err := http.NewRequestWithContext(t.Context(), http.MethodPost, httpServer.URL+"/api/v1/import/claude-ai/sync/results/"+id, claudeAIRelayBody(t, 200, body, ""))
			require.NoError(t, err)
			post.Header.Set("Content-Type", "application/json")
			response, err := http.DefaultClient.Do(post)
			require.NoError(t, err)
			defer response.Body.Close()
			data, err := io.ReadAll(response.Body)
			require.NoError(t, err)
			require.Equal(t, want, response.StatusCode, "%s", data)
		}
		post, err := http.NewRequestWithContext(t.Context(), http.MethodPost, httpServer.URL+"/api/v1/import/claude-ai/sync", nil)
		require.NoError(t, err)
		post.Header.Set("Content-Type", "application/json")
		response, err := http.DefaultClient.Do(post)
		require.NoError(t, err)
		defer response.Body.Close()
		require.Equal(t, http.StatusOK, response.StatusCode)
		var stats importer.ImportStats
		readImportEvents(t, response.Body, func(event, data string) {
			switch event {
			case "fetch":
				var request struct {
					ID   string `json:"id"`
					Path string `json:"path"`
				}
				require.NoError(t, json.Unmarshal([]byte(data), &request))
				switch request.Path {
				case "/api/organizations":
					postResult(request.ID, `[{"uuid":"11111111-1111-4111-8111-111111111111","capabilities":["chat"]}]`, http.StatusNoContent)
				case "/api/organizations/11111111-1111-4111-8111-111111111111/chat_conversations_v2?limit=50&offset=0":
					postResult(request.ID, `{"data":[{"uuid":"22222222-2222-4222-8222-222222222225","current_leaf_message_uuid":"m","name":"Relay","created_at":"2026-03-01T10:00:00Z","updated_at":"2026-03-01T10:05:00Z"}],"has_more":false}`, http.StatusNoContent)
				case "/api/organizations/11111111-1111-4111-8111-111111111111/chat_conversations/22222222-2222-4222-8222-222222222225?tree=True&rendering_mode=messages&consistency=strong&render_all_tools=true&include_inline_comparison=true":
					postResult(request.ID, `{"uuid":"22222222-2222-4222-8222-222222222225","current_leaf_message_uuid":"m","name":"Relay","created_at":"2026-03-01T10:00:00Z","updated_at":"2026-03-01T10:05:00Z","padding":"`+strings.Repeat("x", 2<<20)+`","chat_messages":[{"uuid":"m","parent_message_uuid":"00000000-0000-4000-8000-000000000000","sender":"human","text":"Archived relay message","created_at":"2026-03-01T10:00:00Z"}]}`, http.StatusNoContent)
				default:
					require.FailNowf(t, "unexpected path", "%s", request.Path)
				}
			case "error":
				require.FailNowf(t, "sync failed", "%s", data)
			case "done":
				require.NoError(t, json.Unmarshal([]byte(data), &stats))
			}
		})
		assert.Equal(t, 1, stats.Imported)
		assert.Zero(t, stats.Errors)
		messages, err := srv.db.GetAllMessages(t.Context(), "claude-ai:22222222-2222-4222-8222-222222222225")
		require.NoError(t, err)
		require.Len(t, messages, 1)
		assert.Equal(t, "Archived relay message", messages[0].Content)
	})

	for _, oversized := range []struct {
		name   string
		status int
		body   string
	}{
		{"200", 200, `{"uuid":"22222222-2222-4222-8222-222222222226","current_leaf_message_uuid":"m","name":"Relay","created_at":"2026-03-01T10:00:00Z","updated_at":"2026-03-01T10:05:00Z","padding":"` + strings.Repeat("x", importer.BrowserResponseLimit) + `","chat_messages":[{"uuid":"m","parent_message_uuid":"00000000-0000-4000-8000-000000000000","sender":"human","text":"Oversized relay message","created_at":"2026-03-01T10:00:00Z"}]}`},
		{"413 empty body", 413, ""},
	} {
		t.Run("oversize "+oversized.name, func(t *testing.T) {
			srv := testServer(t, 5*time.Second)
			httpServer := httptest.NewServer(srv.mux)
			defer httpServer.Close()
			post, err := http.NewRequestWithContext(t.Context(), http.MethodPost, httpServer.URL+"/api/v1/import/claude-ai/sync", nil)
			require.NoError(t, err)
			post.Header.Set("Content-Type", "application/json")
			response, err := http.DefaultClient.Do(post)
			require.NoError(t, err)
			defer response.Body.Close()
			var stats importer.ImportStats
			done := false
			readImportEvents(t, response.Body, func(event, data string) {
				switch event {
				case "fetch":
					var request struct {
						ID   string `json:"id"`
						Path string `json:"path"`
					}
					require.NoError(t, json.Unmarshal([]byte(data), &request))
					var body string
					status := 200
					switch request.Path {
					case "/api/organizations":
						body = `[{"uuid":"11111111-1111-4111-8111-111111111111","capabilities":["chat"]}]`
					case "/api/organizations/11111111-1111-4111-8111-111111111111/chat_conversations_v2?limit=50&offset=0":
						body = `{"data":[{"uuid":"22222222-2222-4222-8222-222222222226","current_leaf_message_uuid":"m","updated_at":"2026-03-01T10:05:00Z"}],"has_more":false}`
					case "/api/organizations/11111111-1111-4111-8111-111111111111/chat_conversations/22222222-2222-4222-8222-222222222226?tree=True&rendering_mode=messages&consistency=strong&render_all_tools=true&include_inline_comparison=true":
						status = oversized.status
						body = oversized.body
					default:
						require.FailNowf(t, "unexpected path", "%s", request.Path)
					}
					post, err := http.NewRequestWithContext(t.Context(), http.MethodPost, httpServer.URL+"/api/v1/import/claude-ai/sync/results/"+request.ID, claudeAIRelayBody(t, status, body, ""))
					require.NoError(t, err)
					post.Header.Set("Content-Type", "application/json")
					result, err := http.DefaultClient.Do(post)
					require.NoError(t, err)
					assert.Equal(t, http.StatusNoContent, result.StatusCode)
					require.NoError(t, result.Body.Close())
				case "error":
					require.FailNowf(t, "sync failed", "%s", data)
				case "done":
					require.NoError(t, json.Unmarshal([]byte(data), &stats))
					done = true
				}
			})
			require.True(t, done)
			assert.Equal(t, 1, stats.Errors)
			assert.Zero(t, stats.Imported)
			session, err := srv.db.GetSession(t.Context(), "claude-ai:22222222-2222-4222-8222-222222222226")
			require.NoError(t, err)
			assert.Nil(t, session)
		})
	}
	for _, tt := range []struct {
		name, body string
		status     int
		signIn     bool
	}{
		{"unauthorized", "{}", 401, true},
		{"forbidden", "{}", 403, false},
		{"browser failure", "TypeError: Failed to fetch", 0, false},
		{"empty unauthorized body", "", 401, true},
		{"empty successful body", "", 200, false},
	} {
		t.Run("access failure "+tt.name+" reaches stream error", func(t *testing.T) {
			srv := testServer(t, 5*time.Second)
			httpServer := httptest.NewServer(srv.mux)
			defer httpServer.Close()
			request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, httpServer.URL+"/api/v1/import/claude-ai/sync", nil)
			require.NoError(t, err)
			request.Header.Set("Content-Type", "application/json")
			response, err := http.DefaultClient.Do(request)
			require.NoError(t, err)
			defer response.Body.Close()
			gotError := false
			readImportEvents(t, response.Body, func(event, data string) {
				switch event {
				case "fetch":
					var request struct {
						ID   string `json:"id"`
						Path string `json:"path"`
					}
					require.NoError(t, json.Unmarshal([]byte(data), &request))
					body, responseStatus := tt.body, tt.status
					require.Equal(t, "/api/organizations", request.Path)
					answer, err := http.NewRequestWithContext(t.Context(), http.MethodPost, httpServer.URL+"/api/v1/import/claude-ai/sync/results/"+request.ID, claudeAIRelayBody(t, responseStatus, body, ""))
					require.NoError(t, err)
					answer.Header.Set("Content-Type", "application/json")
					result, err := http.DefaultClient.Do(answer)
					require.NoError(t, err)
					require.Equal(t, http.StatusNoContent, result.StatusCode)
					require.NoError(t, result.Body.Close())
				case "error":
					if tt.signIn {
						assert.JSONEq(t, `{"error":"Sign in to Claude.ai, then Sync again","code":"browser_sync_auth_required"}`, data)
					} else if tt.status == 0 {
						assert.JSONEq(t, `{"error":"TypeError: Failed to fetch"}`, data)
					} else if tt.status == 403 {
						assert.JSONEq(t, `{"error":"Claude.ai access denied (HTTP 403)"}`, data)
					} else {
						assert.Contains(t, data, "unexpected EOF")
					}
					gotError = true
				case "done":
					require.FailNow(t, "expired credentials completed Sync")
				}
			})
			assert.True(t, gotError)
		})
	}

	t.Run("unanswered fetch expires", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			srv := testServer(t, 5*time.Second)
			recorder := httptest.NewRecorder()
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/import/claude-ai/sync", nil)
			req.Header.Set("Content-Type", "application/json")
			start := time.Now()
			srv.mux.ServeHTTP(recorder, req)
			assert.Equal(t, 2*time.Minute, time.Since(start))
			assert.Contains(t, recorder.Body.String(), "browser fetch timed out")
			assert.Contains(t, recorder.Body.String(), "event: error")
			var request struct {
				ID string `json:"id"`
			}
			for line := range strings.SplitSeq(recorder.Body.String(), "\n") {
				if data, ok := strings.CutPrefix(line, "data: "); ok {
					require.NoError(t, json.Unmarshal([]byte(data), &request))
					break
				}
			}
			require.NotEmpty(t, request.ID)
			late := httptest.NewRecorder()
			answer := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/import/claude-ai/sync/results/"+request.ID, claudeAIRelayBody(t, 200, "{}", ""))
			answer.Header.Set("Content-Type", "application/json")
			srv.mux.ServeHTTP(late, answer)
			assert.Equal(t, http.StatusNotFound, late.Code)
			assert.JSONEq(t, `{"error":"fetch request expired or already answered"}`, late.Body.String())
		})
	})
}

func TestHandleImportClaudeAI(t *testing.T) {
	t.Parallel()
	srv := testServer(t, 5*time.Second)

	conversations := `[
      {
        "uuid": "api-test-001",
        "name": "API Test",
        "summary": "",
        "created_at": "2026-03-01T10:00:00.000000Z",
        "updated_at": "2026-03-01T10:05:00.000000Z",
        "account": {"uuid": "acct-1"},
        "chat_messages": [
          {
            "uuid": "m1",
            "text": "Test message",
            "content": [{"type":"text","text":"Test message"}],
            "sender": "human",
            "created_at": "2026-03-01T10:00:00.000000Z",
            "updated_at": "2026-03-01T10:00:00.000000Z",
            "attachments": [],
            "files": []
          }
        ]
      }
    ]`

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", "conversations.json")
	require.NoError(t, err)
	_, _ = part.Write([]byte(conversations))
	writer.Close()

	req := httptest.NewRequestWithContext(t.Context(),
		http.MethodPost,
		"/api/v1/import/claude-ai",
		&body,
	)
	req.Header.Set("Content-Type", writer.FormDataContentType())

	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	raw := rec.Body.Bytes()
	var stats importer.ImportStats
	require.NoError(t, json.Unmarshal(raw, &stats))
	assert.Equal(t, 1, stats.Imported)
	assert.Zero(t, stats.Updated)

	var wire map[string]any
	require.NoError(t, json.Unmarshal(raw, &wire))
	for _, key := range []string{"imported", "updated", "skipped", "errors"} {
		assert.Contains(t, wire, key)
	}
	assert.NotContains(t, wire, "refusals", "a clean import must not send refusals")
}

func TestImportStopsIndexingOnDaemonShutdown(t *testing.T) {
	t.Parallel()
	daemonCtx, shutdown := context.WithCancel(t.Context())
	defer shutdown()
	srv := testServer(t, 5*time.Second, WithBaseContext(daemonCtx))
	req := importRequest(t, "/api/v1/import/claude-ai", "conversations.json", []byte("["+claudeAIUploadConv+"]"), false)
	file, header, err := req.FormFile("file")
	require.NoError(t, err)
	defer file.Close()
	indexing := false
	_, err = srv.importClaudeAIFromFileWithCallbacks(daemonCtx, huma.FormFile{File: file, Filename: header.Filename}, &importer.ImportCallbacks{
		OnIndexing: func() {
			indexing = true
			shutdown()
		},
	}, importer.ImportOptions{})
	require.True(t, indexing)
	require.ErrorContains(t, err, "context canceled")
}

// TestHandleImportRejectsWriterClosedBeforeStream pins the maintenance-mode
// UX: while a worker pass holds the write barrier, import requests fail before
// the stream body opens with the transient 503 + Retry-After instead of a
// misleading 500 or an HTTP-200 SSE error event.
func TestHandleImportRejectsWriterClosedBeforeStream(t *testing.T) {
	for _, tt := range []struct {
		name     string
		path     string
		filename string
	}{
		{name: "claude-ai", path: "/api/v1/import/claude-ai", filename: "conversations.json"},
		{name: "chatgpt", path: "/api/v1/import/chatgpt", filename: "export.zip"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := testServer(t, 5*time.Second)
			local, ok := srv.db.(*db.DB)
			require.True(t, ok)
			require.NoError(t, local.CloseWriter())
			t.Cleanup(func() { require.NoError(t, local.ReopenWriter()) })

			var body bytes.Buffer
			writer := multipart.NewWriter(&body)
			part, err := writer.CreateFormFile("file", tt.filename)
			require.NoError(t, err)
			_, _ = part.Write([]byte("[]"))
			writer.Close()

			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, tt.path, &body)
			req.Header.Set("Content-Type", writer.FormDataContentType())
			req.Header.Set("Accept", "text/event-stream")
			rec := httptest.NewRecorder()
			srv.mux.ServeHTTP(rec, req)

			require.Equal(t, http.StatusServiceUnavailable, rec.Code,
				"body: %s", rec.Body.String())
			assert.Equal(t, writerClosedRetryAfterSeconds,
				rec.Header().Get("Retry-After"))
			assert.NotContains(t, rec.Body.String(), "event:",
				"the rejection must not open an SSE stream")
		})
	}
}

func TestHandleImportChatGPT_RequiresZip(t *testing.T) {
	t.Parallel()
	srv := testServer(t, 5*time.Second)

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", "data.json")
	require.NoError(t, err)
	_, _ = part.Write([]byte("[]"))
	writer.Close()

	req := httptest.NewRequestWithContext(t.Context(),
		http.MethodPost,
		"/api/v1/import/chatgpt",
		&body,
	)
	req.Header.Set(
		"Content-Type", writer.FormDataContentType(),
	)

	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code, "body: %s", rec.Body.String())
}

const claudeAIUploadConv = `{
      "uuid": "sse-test-001",
      "name": "SSE Test",
      "created_at": "2026-03-01T10:00:00.000000Z",
      "updated_at": "2026-03-01T10:05:00.000000Z",
      "chat_messages": [{
        "uuid": "m1", "text": "hello", "sender": "human",
        "content": [{"type":"text","text":"hello"}],
        "created_at": "2026-03-01T10:00:00.000000Z"
      }]
    }`

func TestHandleImportClaudeAI_SSE(t *testing.T) {
	t.Parallel()
	srv := testServer(t, 5*time.Second)

	conversations := "[" + claudeAIUploadConv + "]"

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile(
		"file", "conversations.json",
	)
	require.NoError(t, err)
	_, _ = part.Write([]byte(conversations))
	writer.Close()

	req := httptest.NewRequestWithContext(t.Context(),
		http.MethodPost,
		"/api/v1/import/claude-ai",
		&body,
	)
	req.Header.Set(
		"Content-Type", writer.FormDataContentType(),
	)
	req.Header.Set("Accept", "text/event-stream")

	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	require.Contains(t, rec.Header().Get("Content-Type"), "text/event-stream")

	// Parse the done event from the SSE body.
	var stats importer.ImportStats
	lines := strings.Split(rec.Body.String(), "\n")
	for i, line := range lines {
		if line == "event: done" && i+1 < len(lines) {
			data := strings.TrimPrefix(
				lines[i+1], "data: ",
			)
			require.NoError(t, json.Unmarshal([]byte(data), &stats))
		}
	}
	assert.Equal(t, 1, stats.Imported)
}

func TestHandleImportClaudeAI_NoFile(t *testing.T) {
	t.Parallel()
	srv := testServer(t, 5*time.Second)

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	writer.Close()

	req := httptest.NewRequestWithContext(t.Context(),
		http.MethodPost,
		"/api/v1/import/claude-ai",
		&body,
	)
	req.Header.Set("Content-Type", writer.FormDataContentType())

	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code, "body: %s", rec.Body.String())
}

const chatGPTRefusalConv = `[{
  "id":"cg-1","conversation_id":"cg-1","title":"Test",
  "create_time":1706745600.0,"update_time":1706745660.0,
  "current_node":"n1","mapping":{
    "r":{"id":"r","parent":null,"children":["n1"],"message":null},
    "n1":{"id":"n1","parent":"r","children":[],"message":{
      "id":"m1","create_time":1706745600.0,
      "author":{"role":"user","name":null,"metadata":{}},
      "content":{"content_type":"text","parts":["Hello"]},
      "status":"finished_successfully","metadata":{}}}
  }
}]`

const chatGPTRefusalConvWithAppend = `[{
  "id":"cg-1","conversation_id":"cg-1","title":"Test",
  "create_time":1706745600.0,"update_time":1706745660.0,
  "current_node":"n2","mapping":{
    "r":{"id":"r","parent":null,"children":["n1"],"message":null},
    "n1":{"id":"n1","parent":"r","children":["n2"],"message":{
      "id":"m1","create_time":1706745600.0,
      "author":{"role":"user","name":null,"metadata":{}},
      "content":{"content_type":"text","parts":["Hello"]},
      "status":"finished_successfully","metadata":{}}},
    "n2":{"id":"n2","parent":"n1","children":[],"message":{
      "id":"m2","create_time":1706745660.0,
      "author":{"role":"assistant","name":null,"metadata":{}},
      "content":{"content_type":"text","parts":["A newly appended answer with searchable phrase"]},
      "status":"finished_successfully","metadata":{}}}
  }
}]`

// chatGPTExportZip packs each conversations file as a numbered ChatGPT export shard.
func chatGPTExportZip(t *testing.T, shards ...string) []byte {
	t.Helper()
	var archive bytes.Buffer
	zw := zip.NewWriter(&archive)
	for i, conversations := range shards {
		entry, err := zw.Create(fmt.Sprintf("conversations-%03d.json", i))
		require.NoError(t, err)
		_, err = entry.Write([]byte(conversations))
		require.NoError(t, err)
	}
	require.NoError(t, zw.Close())
	return archive.Bytes()
}

// postChatGPTExport posts conversations as a one-file export zip and decodes the JSON body.
func postChatGPTExport(t *testing.T, srv *Server, conversations string) map[string]any {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", "export.zip")
	require.NoError(t, err)
	_, err = part.Write(chatGPTExportZip(t, conversations))
	require.NoError(t, err)
	require.NoError(t, writer.Close())

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/import/chatgpt", &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	var wire map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &wire))
	return wire
}

func TestHandleImportChatGPTReportsRefusalReasons(t *testing.T) {
	for _, tc := range []struct {
		name   string
		data   string
		reason string
	}{
		{name: "diverged", data: strings.Replace(chatGPTRefusalConvWithAppend, `"Hello"`, `"Changed archived message"`, 1), reason: "diverged"},
		{name: "shorter_export", data: chatGPTRefusalConv, reason: "shorter_export"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := testServer(t, 5*time.Second)
			first := postChatGPTExport(t, srv, chatGPTRefusalConvWithAppend)
			require.InDelta(t, float64(1), first["imported"], 0, "first import: %v", first)

			wire := postChatGPTExport(t, srv, tc.data)
			assert.InDelta(t, float64(1), wire["errors"], 0)
			assert.Equal(t, []any{
				map[string]any{"session_id": "chatgpt:cg-1", "reason": tc.reason},
			}, wire["refusals"])
		})
	}
}

func TestHandleImportClaudeAIStreamsRefusalsOnlyWhenDone(t *testing.T) {
	t.Parallel()
	srv := testServer(t, 5*time.Second)
	message := func(id, text, sender, at string) string {
		return `{"uuid":"` + id + `","text":"` + text + `","sender":"` + sender + `",` +
			`"content":[{"type":"text","text":"` + text + `"}],"created_at":"` + at + `"}`
	}
	conversation := func(messages ...string) string {
		return `[{"uuid":"refusal-sse-001","name":"Refusal SSE",` +
			`"created_at":"2026-03-01T10:00:00.000000Z","updated_at":"2026-03-01T10:05:00.000000Z",` +
			`"chat_messages":[` + strings.Join(messages, ",") + `]}]`
	}
	first := message("m1", "hello", "human", "2026-03-01T10:00:00.000000Z")
	second := message("m2", "hi there", "assistant", "2026-03-01T10:01:00.000000Z")

	post := func(conversations string, stream bool) *httptest.ResponseRecorder {
		var body bytes.Buffer
		writer := multipart.NewWriter(&body)
		part, err := writer.CreateFormFile("file", "conversations.json")
		require.NoError(t, err)
		_, err = part.Write([]byte(conversations))
		require.NoError(t, err)
		require.NoError(t, writer.Close())
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/import/claude-ai", &body)
		req.Header.Set("Content-Type", writer.FormDataContentType())
		if stream {
			req.Header.Set("Accept", "text/event-stream")
		}
		rec := httptest.NewRecorder()
		srv.mux.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
		return rec
	}
	post(conversation(first, second), false)

	rec := post(conversation(first), true)
	var done *importer.ImportStats
	progress := 0
	lines := strings.Split(rec.Body.String(), "\n")
	for i, line := range lines {
		if i+1 >= len(lines) {
			break
		}
		data := strings.TrimPrefix(lines[i+1], "data: ")
		switch line {
		case "event: progress":
			progress++
			assert.NotContains(t, data, `"refusals"`)
		case "event: done":
			done = new(importer.ImportStats)
			require.NoError(t, json.Unmarshal([]byte(data), done))
		}
	}
	require.Positive(t, progress, "body: %s", rec.Body.String())
	require.NotNil(t, done, "body: %s", rec.Body.String())
	assert.Equal(t, 1, done.Errors)
	assert.Equal(t, []importer.ImportRefusal{
		{SessionID: "claude-ai:refusal-sse-001", Reason: importer.RefusalShorterExport},
	}, done.Refusals)
}

// importRequest builds a multipart request for either import response format.
func importRequest(t *testing.T, path, filename string, data []byte, stream bool) *http.Request {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", filename)
	require.NoError(t, err)
	_, err = part.Write(data)
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	if stream {
		req.Header.Set("Accept", "text/event-stream")
	}
	return req
}

// postImport posts data to an import route and decodes the stats from the JSON body or the stream's done event.
func postImport(t *testing.T, srv *Server, path, filename string, data []byte, stream bool) importer.ImportStats {
	t.Helper()
	req := importRequest(t, path, filename, data, stream)
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	var stats importer.ImportStats
	payload := rec.Body.String()
	if stream {
		_, done, ok := strings.Cut(payload, "event: done\ndata: ")
		require.True(t, ok, "no done event in %s", payload)
		payload, _, _ = strings.Cut(done, "\n")
	}
	require.NoError(t, json.Unmarshal([]byte(payload), &stats))
	return stats
}

func TestHandleImportReplaceQuery(t *testing.T) {
	const claudeAIMessage = `{"uuid":"m%d","text":"turn %d","sender":"human","content":[{"type":"text","text":"turn %d"}],"created_at":"2026-03-01T10:0%d:00.000000Z"}`
	claudeAIExport := func(n int) []byte {
		msgs := make([]string, n)
		for i := range msgs {
			msgs[i] = fmt.Sprintf(claudeAIMessage, i, i, i, i)
		}
		return []byte(`[{"uuid":"replace-001","name":"Replace","created_at":"2026-03-01T10:00:00.000000Z",` +
			`"updated_at":"2026-03-01T10:05:00.000000Z","chat_messages":[` + strings.Join(msgs, ",") + `]}]`)
	}
	claudeAI := struct{ path, file, id string }{"/api/v1/import/claude-ai", "conversations.json", "claude-ai:replace-001"}
	chatGPT := struct{ path, file, id string }{"/api/v1/import/chatgpt", "export.zip", "chatgpt:cg-1"}
	for _, tt := range []struct {
		name             string
		route            struct{ path, file, id string }
		initial, refused []byte
		stream           bool
	}{
		{"claude-ai json", claudeAI, claudeAIExport(2), claudeAIExport(1), false},
		{"claude-ai sse", claudeAI, claudeAIExport(2), claudeAIExport(1), true},
		{"chatgpt json", chatGPT, chatGPTExportZip(t, chatGPTRefusalConvWithAppend), chatGPTExportZip(t, chatGPTRefusalConv), false},
		{"chatgpt sse", chatGPT, chatGPTExportZip(t, chatGPTRefusalConvWithAppend), chatGPTExportZip(t, chatGPTRefusalConv), true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := testServer(t, 5*time.Second)
			require.Equal(t, 1, postImport(t, srv, tt.route.path, tt.route.file, tt.initial, tt.stream).Imported)
			require.Equal(t, 1, postImport(t, srv, tt.route.path, tt.route.file, tt.refused, tt.stream).Errors)

			query := "?" + url.Values{"replace": {tt.route.id}}.Encode()
			stats := postImport(t, srv, tt.route.path+query, tt.route.file, tt.refused, tt.stream)
			assert.Equal(t, 1, stats.Updated)
			assert.Zero(t, stats.Errors)
			trashed, err := srv.db.(*db.DB).ListTrashedSessions(t.Context())
			require.NoError(t, err)
			require.Len(t, trashed, 1)
			assert.True(t, strings.HasPrefix(trashed[0].ID, tt.route.id+":replaced:"), trashed[0].ID)
		})
	}
}

func TestClaudeAISyncMutationNotifications(t *testing.T) {
	const detail = `{"uuid":"22222222-2222-4222-8222-222222222222","name":"Current title","created_at":"2026-03-01T10:00:00Z","updated_at":"2026-03-01T10:05:00Z","current_leaf_message_uuid":"m","chat_messages":[{"uuid":"m","parent_message_uuid":"00000000-0000-4000-8000-000000000000","sender":"human","text":"Committed chat"}]}`
	for _, ending := range []string{"done", "title only", "cancel"} {
		t.Run(ending, func(t *testing.T) {
			mutations := make(chan struct{}, 2)
			recall := make(chan struct{}, 2)
			srv := testServer(t, 5*time.Second,
				WithSessionMutationNotifier(func() { mutations <- struct{}{} }),
				WithRecallCorpusMutationNotifier(func() { recall <- struct{}{} }),
			)
			if ending == "title only" {
				exported := strings.Replace(detail, "Current title", "Old title", 1)
				_, err := importer.ImportClaudeAI(t.Context(), srv.db, strings.NewReader("["+exported+"]"), nil)
				require.NoError(t, err)
			}
			srv.broadcaster = NewBroadcaster(0)
			events, unsubscribe := srv.broadcaster.Subscribe()
			defer unsubscribe()
			httpServer := httptest.NewServer(srv.mux)
			defer httpServer.Close()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, httpServer.URL+"/api/v1/import/claude-ai/sync", nil)
			require.NoError(t, err)
			response, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			defer response.Body.Close()
			scanner := bufio.NewScanner(response.Body)
			terminal := ""
			var done importer.ImportStats
			for scanner.Scan() {
				line := scanner.Text()
				if line == "event: done" || line == "event: error" {
					terminal = strings.TrimPrefix(line, "event: ")
				}
				if terminal == "done" && strings.HasPrefix(line, "data: ") {
					require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &done))
				}
				if !strings.HasPrefix(line, "data: ") || !strings.Contains(line, `"path"`) {
					continue
				}
				var fetch struct {
					ID   string `json:"id"`
					Path string `json:"path"`
				}
				require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &fetch))
				body, status := "", 200
				switch {
				case fetch.Path == "/api/organizations":
					body = `[{"uuid":"11111111-1111-4111-8111-111111111111","capabilities":["chat"]}]`
				case strings.Contains(fetch.Path, "chat_conversations_v2"):
					body = `{"data":[{"uuid":"22222222-2222-4222-8222-222222222222","current_leaf_message_uuid":"m","updated_at":"2026-03-01T10:05:00Z"}`
					if ending == "cancel" {
						body += `,{"uuid":"22222222-2222-4222-8222-222222222223","current_leaf_message_uuid":"m","updated_at":"2026-03-01T10:05:00Z"}`
					}
					body += `],"has_more":false}`
				case strings.Contains(fetch.Path, "/22222222-2222-4222-8222-222222222222?"):
					body = detail
				case strings.Contains(fetch.Path, "/22222222-2222-4222-8222-222222222223?"):
					cancel()
					terminal = "cancel"
				default:
					require.FailNowf(t, "unexpected fetch", "%s", fetch.Path)
				}
				if terminal == "cancel" {
					break
				}
				post, err := http.NewRequestWithContext(t.Context(), http.MethodPost, httpServer.URL+"/api/v1/import/claude-ai/sync/results/"+fetch.ID, claudeAIRelayBody(t, status, body, ""))
				require.NoError(t, err)
				post.Header.Set("Content-Type", "application/json")
				answer, err := http.DefaultClient.Do(post)
				require.NoError(t, err)
				require.Equal(t, http.StatusNoContent, answer.StatusCode)
				require.NoError(t, answer.Body.Close())
			}
			wantTerminal := ending
			if ending == "title only" {
				wantTerminal = "done"
				assert.Equal(t, importer.ImportStats{Updated: 1}, done)
				session, err := srv.db.GetSessionFull(t.Context(), "claude-ai:22222222-2222-4222-8222-222222222222")
				require.NoError(t, err)
				require.NotNil(t, session.SessionName)
				assert.Equal(t, "Current title", *session.SessionName)
			}
			assert.Equal(t, wantTerminal, terminal)
			for _, ch := range []<-chan struct{}{mutations, recall} {
				select {
				case <-ch:
				case <-time.After(5 * time.Second):
					require.FailNow(t, "committed chat did not notify mutation consumer")
				}
			}
			select {
			case event := <-events:
				assert.Equal(t, "sessions", event.Scope)
			case <-time.After(5 * time.Second):
				require.FailNow(t, "committed chat did not broadcast sessions")
			}
			messages, err := srv.db.GetAllMessages(t.Context(), "claude-ai:22222222-2222-4222-8222-222222222222")
			require.NoError(t, err)
			require.Len(t, messages, 1)
			assert.Equal(t, "Committed chat", messages[0].Content)
		})
	}
}

// Every import attempt that reaches the importer broadcasts, because a failed
// import can still commit title-only changes. Uploads rejected before the
// importer runs leave open lists alone.
// An import that adds or updates nothing leaves the embedding and extraction
// schedulers alone. Even a partial import must notify them of committed changes.
func TestHandleImportBroadcastsAfterImportAttempts(t *testing.T) {
	t.Parallel()
	const claudeAI, chatGPT = "/api/v1/import/claude-ai", "/api/v1/import/chatgpt"
	claudeAIExport := []byte("[" + claudeAIUploadConv + "]")
	chatGPTExport := chatGPTExportZip(t, chatGPTRefusalConv)
	for _, tt := range []struct {
		name, path, file string
		archived, data   []byte
		wantCode         int
		wantNotified     int
	}{
		{"claude-ai new", claudeAI, "conversations.json", nil, claudeAIExport, http.StatusOK, 1},
		{"claude-ai new then malformed", claudeAI, "conversations.json", nil, []byte("[" + claudeAIUploadConv + ",{"), http.StatusInternalServerError, 1},
		{"claude-ai renamed", claudeAI, "conversations.json", claudeAIExport, bytes.ReplaceAll(claudeAIExport, []byte("SSE Test"), []byte("Renamed chat")), http.StatusOK, 1},
		{"claude-ai title only then malformed", claudeAI, "conversations.json", claudeAIExport, []byte(strings.ReplaceAll("["+claudeAIUploadConv+",{", "SSE Test", "Renamed chat")), http.StatusInternalServerError, 1},
		{"claude-ai unchanged", claudeAI, "conversations.json", claudeAIExport, claudeAIExport, http.StatusOK, 0},
		{"chatgpt new", chatGPT, "export.zip", nil, chatGPTExport, http.StatusOK, 1},
		{"chatgpt updated", chatGPT, "export.zip", chatGPTExport, chatGPTExportZip(t, chatGPTRefusalConvWithAppend), http.StatusOK, 1},
		{"chatgpt new then malformed", chatGPT, "export.zip", nil, chatGPTExportZip(t, chatGPTRefusalConv, "["), http.StatusInternalServerError, 1},
		{"chatgpt rejected zip", chatGPT, "export.zip", nil, []byte("not a zip"), http.StatusBadRequest, 0},
		{"chatgpt unchanged", chatGPT, "export.zip", chatGPTExport, chatGPTExport, http.StatusOK, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			mutations, recall := 0, 0
			srv := testServer(t, 5*time.Second,
				WithSessionMutationNotifier(func() { mutations++ }),
				WithRecallCorpusMutationNotifier(func() { recall++ }),
			)
			if tt.archived != nil {
				require.Equal(t, 1, postImport(t, srv, tt.path, tt.file, tt.archived, false).Imported)
				mutations, recall = 0, 0
			}

			srv.broadcaster = NewBroadcaster(0)
			events, unsubscribe := srv.broadcaster.Subscribe()
			defer unsubscribe()
			rec := httptest.NewRecorder()
			srv.mux.ServeHTTP(rec, importRequest(t, tt.path, tt.file, tt.data, false))
			require.Equal(t, tt.wantCode, rec.Code, "body: %s", rec.Body.String())
			assert.Equal(t, tt.wantNotified, mutations, "session mutation notifications")
			assert.Equal(t, tt.wantNotified, recall, "recall corpus notifications")

			if tt.wantCode == http.StatusBadRequest {
				// Emit delivers synchronously, so a broadcast would already be buffered.
				assert.Empty(t, events, "rejected upload broadcast sessions")
				return
			}
			select {
			case event := <-events:
				assert.Equal(t, "sessions", event.Scope)
			case <-time.After(5 * time.Second):
				require.FailNow(t, "import attempt did not broadcast sessions")
			}
		})
	}
}

func TestImportPathSameAddress(t *testing.T) {
	srv := testServer(t, 5*time.Second)
	ctx := context.WithValue(t.Context(), http.LocalAddrContextKey, &net.TCPAddr{IP: net.ParseIP("192.0.2.10"), Port: 8080})
	for _, tc := range []struct {
		remote    string
		forwarded bool
		want      int
	}{
		{"192.0.2.11:1234", false, http.StatusForbidden},
		{"192.0.2.10:1234", false, http.StatusOK},
		{"192.0.2.10:1234", true, http.StatusForbidden},
	} {
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v1/import/path", strings.NewReader(fmt.Sprintf(`{"type":"claude-ai","path":%q}`, filepath.Join(t.TempDir(), "missing"))))
		req.RemoteAddr = tc.remote
		req.Header.Set("Content-Type", "application/json")
		if tc.forwarded {
			req.Header.Set("X-Forwarded-For", "192.0.2.11")
		}
		rec := httptest.NewRecorder()
		srv.mux.ServeHTTP(rec, req)
		require.Equal(t, tc.want, rec.Code, rec.Body.String())
		if tc.want == http.StatusForbidden {
			assert.Contains(t, rec.Body.String(), "computer running AgentsView")
		}
	}
}

func TestImportPathTimeZone(t *testing.T) {
	t.Setenv("TZ", "UTC")
	f := newSyncRouteFixture(t)
	path := filepath.Join(t.TempDir(), "activity.html")
	dbtest.WriteTestFile(t, path, []byte(`<html><head><title>My Activity History</title></head><body><div class="mdl-grid"><div class="outer-cell mdl-cell mdl-cell--12-col mdl-shadow--2dp"><div class="mdl-grid"><div class="header-cell mdl-cell mdl-cell--12-col"><p class="mdl-typography--title">Gemini Apps<br></p></div><div class="content-cell mdl-cell mdl-cell--6-col mdl-typography--body-1">Prompted&nbsp;cli prompt<br>Jan 2, 2025, 3:04:05 PM CST<br><p>cli answer</p></div><div class="content-cell mdl-cell mdl-cell--12-col mdl-typography--caption"><b>Products:</b><br>&emsp;Gemini Apps<br></div></div></div></div></body></html>`))
	for _, tc := range []struct {
		zone   string
		status int
	}{
		{"Mars/Olympus", http.StatusBadRequest},
		{"Asia/Shanghai", http.StatusOK},
	} {
		rec := serveJSON(t, f.handler, http.MethodPost, "/api/v1/import/path", map[string]string{"path": path, "type": "gemini-apps", "time_zone": tc.zone})
		require.Equal(t, tc.status, rec.Code, rec.Body.String())
	}
	var started string
	require.NoError(t, f.db.Reader().QueryRowContext(t.Context(), "SELECT started_at FROM sessions WHERE agent = 'gemini-apps'").Scan(&started))
	assert.Contains(t, started, "2025-01-02T07:04:05")
}

func TestImportPathRefusesRelativePath(t *testing.T) {
	f := newSyncRouteFixture(t)
	rec := serveJSON(t, f.handler, http.MethodPost, "/api/v1/import/path", map[string]string{"path": "export.zip", "type": "claude-ai"})
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "Use an absolute path for the import")
}
