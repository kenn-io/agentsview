package server_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/agentsview/internal/testjsonl"
)

type uploadCommitFailStore struct {
	db.Store
	err error
}

func (s uploadCommitFailStore) ReadOnly() bool { return false }

func (s uploadCommitFailStore) WriteSessionBatchAtomic(ctx context.Context,
	_ []db.SessionBatchWrite,
	beforeCommit ...func() error,
) (db.SessionBatchResult, error) {
	if len(beforeCommit) > 0 && beforeCommit[0] != nil {
		if err := beforeCommit[0](); err != nil {
			return db.SessionBatchResult{}, err
		}
	}
	return db.SessionBatchResult{}, s.err
}

func TestUploadSession_ArchiveOnly(t *testing.T) {
	te := setup(t)
	require.NoError(t, te.db.EnableArchiveOnly(t.Context()))
	content := testjsonl.NewSessionBuilder().
		AddClaudeUser("2024-01-01T10:00:00Z", "hello").
		AddClaudeAssistant("2024-01-01T10:00:05Z", "hi").
		String()

	w := te.upload(t, "incoming.jsonl", content, "project=myproj")
	assertStatus(t, w, http.StatusForbidden)
	assertErrorResponse(t, w, db.ErrArchiveOnly.Error())
	sess, err := te.db.GetSessionFull(t.Context(), "incoming")
	require.NoError(t, err)
	assert.Nil(t, sess)
	assert.NoDirExists(t, filepath.Join(te.dataDir, "uploads"))
}

func TestUploadSession_SaveFailure(t *testing.T) {
	te := setup(t)

	// Create a file where the project directory should be
	// to force os.MkdirAll to fail
	projectName := "failproj"
	projectPath := filepath.Join(te.dataDir, "uploads", projectName)
	require.NoError(t, os.MkdirAll(filepath.Dir(projectPath), 0o755))
	require.NoError(t, os.WriteFile(projectPath, nil, 0o644))

	w := te.upload(t, "test.jsonl", "{}", "project="+projectName)
	assertStatus(t, w, http.StatusInternalServerError)
	assertErrorResponse(t, w, "failed to save upload")
}

func TestUploadSession_DBFailure(t *testing.T) {
	te := setup(t)

	// A closed database prevents checking archive mode, before staging files.
	te.db.Close()

	content := `{"type":"user","timestamp":"2024-01-01T10:00:00Z","message":{"content":"Hello"}}`
	w := te.upload(t, "test.jsonl", content, "project=myproj")
	assertStatus(t, w, http.StatusInternalServerError)
	assert.Contains(t, w.Body.String(), "reading archive mode")
	assert.NoDirExists(t, filepath.Join(te.dataDir, "uploads"))
}

func TestUploadSession_CommitFailureDoesNotWriteDB(t *testing.T) {
	te := setup(t)

	project := "myproj"
	filename := "rename-fail.jsonl"
	finalPath := filepath.Join(
		te.dataDir, "uploads", project, filename,
	)
	require.NoError(t, os.MkdirAll(finalPath, 0o755))

	content := testjsonl.NewSessionBuilder().
		AddClaudeUser("2024-01-01T10:00:00Z", "hello").
		AddClaudeAssistant("2024-01-01T10:00:05Z", "hi").
		String()
	w := te.upload(t, filename, content, "project="+project)
	assertStatus(t, w, http.StatusInternalServerError)
	assertErrorResponse(t, w, "failed to save upload")

	sess, err := te.db.GetSessionFull(
		t.Context(), "rename-fail",
	)
	require.NoError(t, err)
	assert.Nil(t, sess, "session persisted despite upload commit failure")
}

func TestUploadSession_DBCommitFailureAfterFileCommitRollsBackUpload(
	t *testing.T,
) {
	dir := t.TempDir()
	const (
		project  = "myproj"
		filename = "commit-fails-after-rename.jsonl"
	)
	finalPath := filepath.Join(dir, "uploads", project, filename)

	srv := server.New(config.Config{
		Host:         "127.0.0.1",
		Port:         0,
		DataDir:      dir,
		WriteTimeout: 30 * time.Second,
	}, uploadCommitFailStore{err: errors.New("commit failed")}, nil)

	content := testjsonl.NewSessionBuilder().
		AddClaudeUser("2024-01-01T10:00:00Z", "hello").
		AddClaudeAssistant("2024-01-01T10:00:05Z", "hi").
		String()

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", filename)
	require.NoError(t, err)
	_, err = fw.Write([]byte(content))
	require.NoError(t, err)
	require.NoError(t, mw.Close())

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost,
		"/api/v1/sessions/upload?project="+project+"&machine=remote", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Origin", "http://127.0.0.1:0")
	req.Host = "127.0.0.1:0"
	req.RemoteAddr = "127.0.0.1:1234"
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	assertStatus(t, w, http.StatusInternalServerError)
	assertErrorResponse(t, w, "failed to save session to database")
	_, statErr := os.Stat(finalPath)
	require.ErrorIs(t, statErr, os.ErrNotExist, "upload file exists after DB commit failure")
}

func TestUploadSession_DBCommitFailureAfterReplacingFileRestoresPrevious(
	t *testing.T,
) {
	dir := t.TempDir()
	const (
		project  = "myproj"
		filename = "replace-then-commit-fails.jsonl"
	)
	finalPath := filepath.Join(dir, "uploads", project, filename)
	require.NoError(t, os.MkdirAll(filepath.Dir(finalPath), 0o755))
	previous := []byte("previous file contents")
	require.NoError(t, os.WriteFile(finalPath, previous, 0o644))

	srv := server.New(config.Config{
		Host:         "127.0.0.1",
		Port:         0,
		DataDir:      dir,
		WriteTimeout: 30 * time.Second,
	}, uploadCommitFailStore{err: errors.New("commit failed")}, nil)

	content := testjsonl.NewSessionBuilder().
		AddClaudeUser("2024-01-01T10:00:00Z", "hello").
		AddClaudeAssistant("2024-01-01T10:00:05Z", "hi").
		String()

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", filename)
	require.NoError(t, err)
	_, err = fw.Write([]byte(content))
	require.NoError(t, err)
	require.NoError(t, mw.Close())

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost,
		"/api/v1/sessions/upload?project="+project+"&machine=remote", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Origin", "http://127.0.0.1:0")
	req.Host = "127.0.0.1:0"
	req.RemoteAddr = "127.0.0.1:1234"
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	assertStatus(t, w, http.StatusInternalServerError)
	assertErrorResponse(t, w, "failed to save session to database")
	got, err := os.ReadFile(finalPath)
	require.NoError(t, err)
	assert.Equal(t, previous, got, "restored file differs")
}

func TestUploadSession_RetargetedCommitFailureRestoresPrevious(t *testing.T) {
	dir := t.TempDir()
	const (
		project  = "myproj"
		filename = "transport.jsonl"
		embedded = "embedded-target"
	)
	finalPath := filepath.Join(dir, "uploads", project, embedded+".jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(finalPath), 0o755))
	previous := []byte("previous target bytes")
	require.NoError(t, os.WriteFile(finalPath, previous, 0o644))
	srv := server.New(config.Config{
		Host: "127.0.0.1", Port: 0, DataDir: dir, WriteTimeout: 30 * time.Second,
	}, uploadCommitFailStore{err: errors.New("commit failed")}, nil)
	content := fmt.Sprintf(
		`{"type":"user","uuid":"u1","timestamp":"2026-01-01T00:00:00Z","sessionId":"%s","isSidechain":false,"message":{"content":"hello"}}
{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-01-01T00:00:01Z","sessionId":"%s","isSidechain":false,"message":{"content":[{"type":"text","text":"hi"}]}}`+"\n", embedded, embedded)
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", filename)
	require.NoError(t, err)
	_, err = fw.Write([]byte(content))
	require.NoError(t, err)
	require.NoError(t, mw.Close())
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/sessions/upload?project="+project, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Origin", "http://127.0.0.1:0")
	req.Host = "127.0.0.1:0"
	req.RemoteAddr = "127.0.0.1:1234"
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	assertStatus(t, w, http.StatusInternalServerError)
	got, err := os.ReadFile(finalPath)
	require.NoError(t, err)
	assert.Equal(t, previous, got)
}

func TestUploadSession_ExplicitIdentityRetargetsCollision(t *testing.T) {
	te := setup(t)
	transcript := func(id, text string) string {
		return fmt.Sprintf(
			`{"type":"user","uuid":"u1","timestamp":"2026-01-01T00:00:00Z","sessionId":%q,"isSidechain":false,"message":{"content":%q}}
{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-01-01T00:00:01Z","sessionId":%q,"isSidechain":false,"message":{"content":[{"type":"text","text":"answer"}]}}`+"\n",
			id, text, id,
		)
	}
	oldContent := transcript("archived-old", "old")
	w := te.upload(t, "collision.jsonl", oldContent, "project=myproj&machine=remote")
	assertStatus(t, w, http.StatusOK)
	oldBefore, err := te.db.GetSessionFull(t.Context(), "archived-old")
	require.NoError(t, err)
	require.NotNil(t, oldBefore)
	newContent := transcript("archived-new", "new")
	w = te.upload(t, "collision.jsonl", newContent, "project=myproj&machine=remote")
	assertStatus(t, w, http.StatusOK)
	response := decode[struct {
		SessionID string `json:"session_id"`
	}](t, w)
	assert.Equal(t, "archived-new", response.SessionID)
	oldPath := filepath.Join(te.dataDir, "uploads", "myproj", "archived-old.jsonl")
	newPath := filepath.Join(te.dataDir, "uploads", "myproj", "archived-new.jsonl")
	gotOld, err := os.ReadFile(oldPath)
	require.NoError(t, err)
	assert.Equal(t, []byte(oldContent), gotOld)
	gotNew, err := os.ReadFile(newPath)
	require.NoError(t, err)
	assert.Equal(t, []byte(newContent), gotNew)
	old, err := te.db.GetSessionFull(t.Context(), "archived-old")
	require.NoError(t, err)
	require.NotNil(t, old)
	assert.Equal(t, oldBefore, old)
	newSession, err := te.db.GetSessionFull(t.Context(), "archived-new")
	require.NoError(t, err)
	require.NotNil(t, newSession)
	require.NotNil(t, newSession.FilePath)
	assert.Equal(t, newPath, *newSession.FilePath)
}

func TestUploadedLauncherLinksChild(t *testing.T) {
	const child = "codex:019eb791-cf7d-75c1-8439-9ed74c122c80"
	te := setup(t)
	te.seedSession(t, child, "project", 2)
	banner := `OpenAI Codex v0.1.0\n--------\nsession id: 019eb791-cf7d-75c1-8439-9ed74c122c80\n--------\n`
	launcher := `{"type":"user","uuid":"u1","timestamp":"2026-10-01T10:00:00Z","message":{"role":"user","content":"Review"}}` + "\n" +
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-10-01T10:00:01Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"call-1","name":"Bash","input":{"command":"codex exec review"}}]}}` + "\n" +
		`{"type":"user","uuid":"r1","parentUuid":"a1","timestamp":"2026-10-01T10:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"call-1","content":"` + banner + `"}]}}` + "\n"
	assertStatus(t, te.upload(t, "launcher.jsonl", launcher, "project=project"), http.StatusOK)
	children, err := te.db.GetChildSessions(t.Context(), "launcher")
	require.NoError(t, err)
	require.Len(t, children, 1)
	assert.Equal(t, child, children[0].ID)
}

func TestUploadSessionPrivacyPolicy(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content config.ArchiveContent
		blocked []string
		status  int
	}{
		{name: "full", content: config.ArchiveContentFull, status: http.StatusOK},
		// Uploaded source files are intentionally kept as sent, even when rows are filtered.
		{name: "default categories", content: config.ArchiveContentFull, blocked: []string{"Read", "Glob"}, status: http.StatusOK},
		{name: "transcripts", content: config.ArchiveContentTranscripts, status: http.StatusForbidden},
		{name: "usage", content: config.ArchiveContentUsage, status: http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			te := setup(t, func(cfg *config.Config) {
				cfg.ArchiveContent = tc.content
				cfg.ResultContentBlockedCategories = tc.blocked
			})
			content := testjsonl.NewSessionBuilder().
				AddClaudeUser("2024-01-01T10:00:00Z", "hello").
				AddRaw(`{"type":"assistant","uuid":"a1","timestamp":"2024-01-01T10:00:01Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"call-1","name":"Read","input":{"file_path":"example"}}]}}`).
				AddRaw(`{"type":"user","uuid":"r1","parentUuid":"a1","timestamp":"2024-01-01T10:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"call-1","content":"private output"}]}}`).String()
			w := te.upload(t, "incoming.jsonl", content, "project=myproj")
			assertStatus(t, w, tc.status)
			session, err := te.db.GetSessionFull(t.Context(), "incoming")
			require.NoError(t, err)
			path := filepath.Join(te.dataDir, "uploads", "myproj", "incoming.jsonl")
			if tc.status == http.StatusForbidden {
				assert.Nil(t, session)
				assert.NoDirExists(t, filepath.Join(te.dataDir, "uploads"))
				return
			}
			require.NotNil(t, session)
			require.NotNil(t, session.FilePath)
			assert.Equal(t, path, *session.FilePath)
			source, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, content, string(source))
			assertStatus(t, te.upload(t, "incoming.jsonl", content, "project=myproj"), http.StatusOK)
			session, err = te.db.GetSessionFull(t.Context(), "incoming")
			require.NoError(t, err)
			require.NotNil(t, session)
			messages, err := te.db.GetAllMessages(t.Context(), "incoming")
			require.NoError(t, err)
			require.NotEmpty(t, messages)
			assert.Equal(t, len(messages), session.MessageCount)
			for _, message := range messages {
				assert.NotContains(t, message.Content, "private output")
			}
		})
	}
}
