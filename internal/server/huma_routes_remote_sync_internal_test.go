package server

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/windsurf"
	"go.kenn.io/agentsview/internal/remotesync"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func newRemoteSyncServer(t *testing.T) (*Server, http.Handler, string) {
	t.Helper()

	dir := t.TempDir()
	dbPath := filepath.Join(dir, "test.db")
	database := dbtest.OpenTestDBAt(t, dbPath)
	claudeDir := filepath.Join(dir, "claude")
	require.NoError(t, os.MkdirAll(claudeDir, 0o755))
	sessionPath := filepath.Join(claudeDir, "session.jsonl")
	require.NoError(t, os.WriteFile(sessionPath, []byte("{}\n"), 0o644))
	mtime := time.Date(2026, 6, 28, 12, 0, 0, 0, time.UTC)
	require.NoError(t, os.Chtimes(sessionPath, mtime, mtime))

	srv := New(config.Config{
		Host:         "127.0.0.1",
		Port:         8080,
		DataDir:      dir,
		DBPath:       dbPath,
		AuthToken:    "remote-token",
		RequireAuth:  false,
		WriteTimeout: 30 * time.Second,
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {claudeDir},
		},
	}, database, nil)
	return srv, currentRemoteSyncHandler(srv.Handler()), sessionPath
}

func currentRemoteSyncHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v1/remote-sync/") {
			remotesync.SetProtocolHeader(r.Header)
		}
		next.ServeHTTP(w, r)
	})
}

func TestIssue1492AuthenticatedHTTPMirrorImportUsesCuratedTargets(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	serverDBPath := filepath.Join(dir, "server.db")
	serverDB := dbtest.OpenTestDBAt(t, serverDBPath)
	claudeRoot := filepath.Join(dir, "claude")
	cursorRoot := filepath.Join(dir, "cursor")
	transcript := filepath.Join(claudeRoot, "session.jsonl")
	cursorFile := filepath.Join(cursorRoot, "project", "agent-transcripts", "session.jsonl")
	decoy := filepath.Join(cursorRoot, "project", "mcp_auth.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(transcript), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Dir(cursorFile), 0o755))
	require.NoError(t, os.WriteFile(transcript, []byte(testjsonl.NewSessionBuilder().
		AddClaudeUser("2026-08-24T12:00:00Z", "authenticated mirror").String()), 0o644))
	require.NoError(t, os.WriteFile(cursorFile, []byte("cursor transcript"), 0o644))
	require.NoError(t, os.WriteFile(decoy, []byte("secret"), 0o600))

	srv := New(config.Config{
		Host: "127.0.0.1", Port: 8080, DataDir: dir, DBPath: serverDBPath,
		AuthToken: "remote-token", RequireAuth: true,
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {claudeRoot}, parser.AgentCursor: {cursorRoot},
		},
	}, serverDB, nil)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	for _, token := range []string{"", "wrong-token"} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+"/api/v1/remote-sync/targets", nil)
		require.NoError(t, err)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		req.Header.Set(remotesync.ProtocolHeader, strconv.Itoa(remotesync.ProtocolVersion))
		resp, err := ts.Client().Do(req)
		require.NoError(t, err)
		assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
		require.NoError(t, resp.Body.Close())
	}

	dataDir := t.TempDir()
	clientDB, err := archivedb.Wrap(db.Open(t.Context(), filepath.Join(dataDir, "client.db")))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, clientDB.Close()) })
	stats, err := (remotesync.RemoteSync{
		Host:    "authenticated-host",
		Source:  remotesync.HTTPSource{URL: ts.URL, Token: "remote-token"},
		DataDir: dataDir, DB: clientDB,
	}).Run(t.Context())
	require.NoError(t, err)
	assert.GreaterOrEqual(t, stats.SessionsTotal, 1)

	var mirrorFiles []string
	require.NoError(t, filepath.Walk(remotesync.MirrorDir(dataDir, "authenticated-host"),
		func(path string, info os.FileInfo, walkErr error) error {
			if walkErr != nil || info.IsDir() {
				return walkErr
			}
			mirrorFiles = append(mirrorFiles, filepath.Base(path))
			return nil
		}))
	assert.NotContains(t, mirrorFiles, "mcp_auth.json")
}

func TestIssue1492AuthenticatedAllCuratedFilesVanishedLifecycle(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "server.db")
	database := dbtest.OpenTestDBAt(t, dbPath)
	root := filepath.Join(dir, "cursor")
	file := filepath.Join(root, "project", "agent-transcripts", "01234567-89ab-cdef-0123-456789abcdef.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o755))
	require.NoError(t, os.WriteFile(file, []byte("cursor transcript"), 0o644))
	srv := New(config.Config{
		Host: "127.0.0.1", Port: 8080, DataDir: dir, DBPath: dbPath,
		AuthToken: "remote-token", RequireAuth: true,
		AgentDirs: map[parser.AgentType][]string{parser.AgentCursor: {root}},
	}, database, nil)
	handler := currentRemoteSyncHandler(srv.Handler())
	get := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/remote-sync/targets", nil)
	get.Header.Set("Authorization", "Bearer remote-token")
	getW := httptest.NewRecorder()
	handler.ServeHTTP(getW, get)
	require.Equal(t, http.StatusOK, getW.Code, getW.Body.String())
	var stale remotesync.TargetSet
	require.NoError(t, json.Unmarshal(getW.Body.Bytes(), &stale))
	require.NoError(t, os.Remove(file))

	post := func(path string, body any) *httptest.ResponseRecorder {
		payload, err := json.Marshal(body)
		require.NoError(t, err)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, bytes.NewReader(payload))
		req.Header.Set("Authorization", "Bearer remote-token")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w
	}
	manifestW := post("/api/v1/remote-sync/manifest", stale)
	require.Equal(t, http.StatusOK, manifestW.Code, manifestW.Body.String())
	archiveW := post("/api/v1/remote-sync/archive", remotesync.ArchiveRequest{TargetSet: stale})
	require.Equal(t, http.StatusOK, archiveW.Code, archiveW.Body.String())
	assert.Empty(t, tarEntries(t, archiveW.Body.Bytes()))
}

func TestIssue1492AuthenticatedVSCodeWorkspacePresentChatMissingEvictsMirror(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "server.db")
	database := dbtest.OpenTestDBAt(t, dbPath)
	root := filepath.Join(dir, "vscode")
	workspaceDir := filepath.Join(root, "workspaceStorage", "hash")
	workspace := filepath.Join(workspaceDir, "workspace.json")
	chat := filepath.Join(workspaceDir, "chatSessions", "01234567-89ab-cdef-0123-456789abcdef.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(chat), 0o755))
	require.NoError(t, os.WriteFile(workspace, []byte(`{"folder":"/repo"}`), 0o644))
	require.NoError(t, os.WriteFile(chat, []byte(`{"id":"chat"}`), 0o644))
	srv := New(config.Config{
		Host: "127.0.0.1", Port: 8080, DataDir: dir, DBPath: dbPath,
		AuthToken: "remote-token", RequireAuth: true,
		AgentDirs: map[parser.AgentType][]string{parser.AgentVSCodeCopilot: {root}},
	}, database, nil)
	handler := currentRemoteSyncHandler(srv.Handler())

	get := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/remote-sync/targets", nil)
	get.Header.Set("Authorization", "Bearer remote-token")
	getW := httptest.NewRecorder()
	handler.ServeHTTP(getW, get)
	require.Equal(t, http.StatusOK, getW.Code, getW.Body.String())
	var stale remotesync.TargetSet
	require.NoError(t, json.Unmarshal(getW.Body.Bytes(), &stale))
	require.Contains(t, stale.Files[parser.AgentVSCodeCopilot], chat)
	require.Contains(t, stale.Files[parser.AgentVSCodeCopilot], workspace)
	require.NoError(t, os.Remove(chat))

	post := func(path string, body any) *httptest.ResponseRecorder {
		payload, err := json.Marshal(body)
		require.NoError(t, err)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, bytes.NewReader(payload))
		req.Header.Set("Authorization", "Bearer remote-token")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w
	}
	manifestW := post("/api/v1/remote-sync/manifest", stale)
	require.Equal(t, http.StatusOK, manifestW.Code, manifestW.Body.String())
	manifestReader, err := gzip.NewReader(bytes.NewReader(manifestW.Body.Bytes()))
	require.NoError(t, err)
	manifestBody, err := io.ReadAll(manifestReader)
	require.NoError(t, err)
	require.NoError(t, manifestReader.Close())
	var manifest remotesync.Manifest
	require.NoError(t, json.Unmarshal(manifestBody, &manifest))
	assert.Empty(t, manifest.Files)
	archiveW := post("/api/v1/remote-sync/archive", remotesync.ArchiveRequest{TargetSet: stale})
	require.Equal(t, http.StatusOK, archiveW.Code, archiveW.Body.String())
	assert.Empty(t, tarEntries(t, archiveW.Body.Bytes()))
	require.NoError(t, os.WriteFile(chat, []byte(`{"id":"chat"}`), 0o644))

	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	dataDir := t.TempDir()
	clientDB, err := archivedb.Wrap(db.Open(get.Context(), filepath.Join(dataDir, "client.db")))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, clientDB.Close()) })
	sync := func() {
		_, err := (remotesync.RemoteSync{
			Host:    "vscode-host",
			Source:  remotesync.HTTPSource{URL: ts.URL, Token: "remote-token"},
			DataDir: dataDir, DB: clientDB,
		}).Run(t.Context())
		require.NoError(t, err)
	}
	sync()
	mirrorRoot := remotesync.MirrorDir(dataDir, "vscode-host")
	mirrorContains := func(name string) bool {
		found := false
		err := filepath.Walk(mirrorRoot, func(path string, info os.FileInfo, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if !info.IsDir() && filepath.Base(path) == name {
				found = true
			}
			return nil
		})
		if err != nil && !os.IsNotExist(err) {
			require.NoError(t, err)
		}
		return found
	}
	assert.True(t, mirrorContains(filepath.Base(chat)))
	assert.True(t, mirrorContains(filepath.Base(workspace)))

	require.NoError(t, os.Remove(chat))
	sync()
	assert.False(t, mirrorContains(filepath.Base(chat)))
	assert.False(t, mirrorContains(filepath.Base(workspace)))
}

func TestIssue1492AuthenticatedEmptyCuratedCredentialDecoys(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "server.db")
	database := dbtest.OpenTestDBAt(t, dbPath)
	cursorRoot := filepath.Join(dir, "cursor")
	vscodeRoot := filepath.Join(dir, "vscode")
	cursorDecoy := filepath.Join(cursorRoot, "mcp_auth.json")
	vscodeDecoy := filepath.Join(vscodeRoot, "User", "settings.json")
	for _, path := range []string{cursorDecoy, vscodeDecoy} {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte("credential decoy"), 0o600))
	}
	srv := New(config.Config{
		Host: "127.0.0.1", Port: 8080, DataDir: dir, DBPath: dbPath,
		AuthToken: "remote-token", RequireAuth: true,
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCursor: {cursorRoot}, parser.AgentVSCodeCopilot: {vscodeRoot},
		},
	}, database, nil)
	handler := currentRemoteSyncHandler(srv.Handler())
	get := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/remote-sync/targets", nil)
	get.Header.Set("Authorization", "Bearer remote-token")
	getW := httptest.NewRecorder()
	handler.ServeHTTP(getW, get)
	require.Equal(t, http.StatusOK, getW.Code, getW.Body.String())
	var targets remotesync.TargetSet
	require.NoError(t, json.Unmarshal(getW.Body.Bytes(), &targets))
	for _, agent := range []parser.AgentType{parser.AgentCursor, parser.AgentVSCodeCopilot} {
		_, ok := targets.Files[agent]
		assert.True(t, ok)
		assert.Empty(t, targets.Files[agent])
	}

	post := func(path string, body any) *httptest.ResponseRecorder {
		payload, err := json.Marshal(body)
		require.NoError(t, err)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, bytes.NewReader(payload))
		req.Header.Set("Authorization", "Bearer remote-token")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w
	}
	manifestW := post("/api/v1/remote-sync/manifest", targets)
	require.Equal(t, http.StatusOK, manifestW.Code, manifestW.Body.String())
	manifestReader, err := gzip.NewReader(bytes.NewReader(manifestW.Body.Bytes()))
	require.NoError(t, err)
	manifestBody, err := io.ReadAll(manifestReader)
	require.NoError(t, err)
	require.NoError(t, manifestReader.Close())
	var manifest remotesync.Manifest
	require.NoError(t, json.Unmarshal(manifestBody, &manifest))
	assert.Empty(t, manifest.Files)
	archiveW := post("/api/v1/remote-sync/archive", remotesync.ArchiveRequest{TargetSet: targets})
	require.Equal(t, http.StatusOK, archiveW.Code, archiveW.Body.String())
	assert.Empty(t, tarEntries(t, archiveW.Body.Bytes()))
	deltaW := post("/api/v1/remote-sync/archive", remotesync.ArchiveRequest{
		TargetSet: targets, DeltaFiles: []string{cursorDecoy, vscodeDecoy},
	})
	assert.Equal(t, http.StatusForbidden, deltaW.Code)

	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	dataDir := t.TempDir()
	clientDB, err := archivedb.Wrap(db.Open(get.Context(), filepath.Join(dataDir, "client.db")))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, clientDB.Close()) })
	stats, err := (remotesync.RemoteSync{
		Host:    "empty-host",
		Source:  remotesync.HTTPSource{URL: ts.URL, Token: "remote-token"},
		DataDir: dataDir, DB: clientDB,
	}).Run(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 0, stats.SessionsTotal)
	_, mirrorErr := os.Stat(remotesync.MirrorDir(dataDir, "empty-host"))
	assert.True(t, os.IsNotExist(mirrorErr), "empty target sync must not create a decoy mirror")
}

func TestRemoteSyncTargetsRequiresBearerAndBypassesHostCheck(t *testing.T) {
	t.Parallel()
	_, handler, _ := newRemoteSyncServer(t)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/remote-sync/targets", nil)
	req.Host = "devbox.tailnet.ts.net:8080"
	req.Header.Set("Authorization", "Bearer remote-token")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
	assert.Equal(t, strconv.Itoa(remotesync.ProtocolVersion),
		w.Header().Get(remotesync.ProtocolHeader))
	assert.Contains(t, w.Body.String(), "claude")
}

func TestRemoteSyncRoutesRejectMissingProtocolHandshake(t *testing.T) {
	t.Parallel()
	srv, _, _ := newRemoteSyncServer(t)
	for _, test := range []struct {
		method string
		path   string
	}{
		{method: http.MethodGet, path: "/api/v1/remote-sync/targets"},
		{method: http.MethodPost, path: "/api/v1/remote-sync/manifest"},
		{method: http.MethodPost, path: "/api/v1/remote-sync/origin-metadata"},
		{method: http.MethodPost, path: "/api/v1/remote-sync/archive"},
	} {
		t.Run(test.path, func(t *testing.T) {
			t.Parallel()
			req := httptest.NewRequestWithContext(t.Context(), test.method, test.path, strings.NewReader(`{}`))
			req.Header.Set("Authorization", "Bearer remote-token")
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, req)

			assert.Equal(t, http.StatusUpgradeRequired, w.Code)
		})
	}
}

func TestRemoteSyncTargetsRejectsMismatchedProtocol(t *testing.T) {
	t.Parallel()
	srv, _, _ := newRemoteSyncServer(t)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/remote-sync/targets", nil)
	req.Header.Set("Authorization", "Bearer remote-token")
	req.Header.Set(remotesync.ProtocolHeader, "1")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	assert.Equal(t, http.StatusUpgradeRequired, w.Code)
}

func TestRemoteSyncArchiveRejectsUnresolvedPath(t *testing.T) {
	t.Parallel()
	_, handler, _ := newRemoteSyncServer(t)
	body := bytes.NewBufferString(`{"dirs":{"claude":["/etc"]}}`)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/remote-sync/archive", body)
	req.Header.Set("Authorization", "Bearer remote-token")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	assert.Equal(t, http.StatusForbidden, w.Code)
}

func TestRemoteSyncRoutesExportLocallyDisabledProvider(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "test.db"))
	claudeDir := filepath.Join(dir, "claude")
	geminiDir := filepath.Join(dir, "gemini")
	require.NoError(t, os.MkdirAll(claudeDir, 0o755))
	require.NoError(t, os.MkdirAll(geminiDir, 0o755))
	srv := New(config.Config{
		Host:           "127.0.0.1",
		Port:           8080,
		DataDir:        dir,
		DBPath:         filepath.Join(dir, "test.db"),
		AuthToken:      "remote-token",
		DisabledAgents: []parser.AgentType{parser.AgentGemini},
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {claudeDir},
			parser.AgentGemini: {geminiDir},
		},
	}, database, nil)
	handler := currentRemoteSyncHandler(srv.Handler())

	targetReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/remote-sync/targets", nil)
	targetReq.Header.Set("Authorization", "Bearer remote-token")
	targetW := httptest.NewRecorder()
	handler.ServeHTTP(targetW, targetReq)
	require.Equal(t, http.StatusOK, targetW.Code, "body: %s", targetW.Body.String())
	var targets remotesync.TargetSet
	require.NoError(t, json.Unmarshal(targetW.Body.Bytes(), &targets))
	assert.Equal(t, []string{geminiDir}, targets.Dirs[parser.AgentGemini])

	payload, err := json.Marshal(remotesync.TargetSet{
		Dirs: map[parser.AgentType][]string{parser.AgentGemini: {geminiDir}},
	})
	require.NoError(t, err)
	for _, path := range []string{
		"/api/v1/remote-sync/manifest",
		"/api/v1/remote-sync/archive",
	} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, bytes.NewReader(payload))
		req.Header.Set("Authorization", "Bearer remote-token")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		assert.Equal(t, http.StatusOK, w.Code, "path: %s; body: %s", path, w.Body.String())
	}
}

func TestRemoteSyncArchiveStreamsTar(t *testing.T) {
	t.Parallel()
	_, handler, sessionPath := newRemoteSyncServer(t)
	targets := map[string]any{
		"dirs": map[string][]string{
			"claude": {filepath.Dir(sessionPath)},
		},
	}
	payload, err := json.Marshal(targets)
	require.NoError(t, err)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/remote-sync/archive", bytes.NewReader(payload))
	req.Header.Set("Authorization", "Bearer remote-token")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
	assert.Equal(t, "application/x-tar", w.Header().Get("Content-Type"))
	tr := tar.NewReader(bytes.NewReader(w.Body.Bytes()))
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			require.FailNow(t, "session file not found in tar")
		}
		require.NoError(t, err)
		if pathBaseSlash(hdr.Name) == filepath.Base(sessionPath) {
			assert.Equal(t, byte(tar.TypeReg), hdr.Typeflag)
			return
		}
	}
}

func TestRemoteSyncHermesSessionlessProfileCannotExposeCredentials(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "test.db"))
	profileRoot := filepath.Join(dir, ".hermes", "profiles", "empty")
	require.NoError(t, os.MkdirAll(profileRoot, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(profileRoot, ".env"), []byte("TOKEN=secret\n"), 0o600,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(profileRoot, "auth.json"), []byte(`{"token":"secret"}`), 0o600,
	))
	srv := New(config.Config{
		Host:        "127.0.0.1",
		Port:        8080,
		DataDir:     dir,
		DBPath:      filepath.Join(dir, "test.db"),
		AuthToken:   "remote-token",
		RequireAuth: false,
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentHermes: {profileRoot},
		},
	}, database, nil)
	handler := currentRemoteSyncHandler(srv.Handler())

	targetReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/remote-sync/targets", nil)
	targetReq.Header.Set("Authorization", "Bearer remote-token")
	targetW := httptest.NewRecorder()
	handler.ServeHTTP(targetW, targetReq)
	require.Equal(t, http.StatusOK, targetW.Code, "body: %s", targetW.Body.String())
	var targets remotesync.TargetSet
	require.NoError(t, json.Unmarshal(targetW.Body.Bytes(), &targets))
	assert.NotContains(t, targets.Dirs, parser.AgentHermes)
	assert.Empty(t, targets.ExtraFiles)

	payload, err := json.Marshal(remotesync.TargetSet{
		Dirs: map[parser.AgentType][]string{parser.AgentHermes: {profileRoot}},
	})
	require.NoError(t, err)
	archiveReq := httptest.NewRequestWithContext(t.Context(),
		http.MethodPost, "/api/v1/remote-sync/archive", bytes.NewReader(payload),
	)
	archiveReq.Header.Set("Authorization", "Bearer remote-token")
	archiveReq.Header.Set("Content-Type", "application/json")
	archiveW := httptest.NewRecorder()
	handler.ServeHTTP(archiveW, archiveReq)

	assert.Equal(t, http.StatusForbidden, archiveW.Code)
	assert.NotContains(t, archiveW.Body.String(), "secret")
}

func TestRemoteSyncHermesFlatCustomRootStreamsTranscripts(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "test.db")
	database := dbtest.OpenTestDBAt(t, dbPath)
	root := filepath.Join(dir, "custom", "hermes-archive")
	require.NoError(t, os.MkdirAll(root, 0o755))
	sessionPath := filepath.Join(root, "child.jsonl")
	require.NoError(t, os.WriteFile(sessionPath, []byte("{}\n"), 0o644))
	srv := New(config.Config{
		Host:        "127.0.0.1",
		Port:        8080,
		DataDir:     dir,
		DBPath:      dbPath,
		AuthToken:   "remote-token",
		RequireAuth: false,
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentHermes: {root},
		},
	}, database, nil)
	handler := currentRemoteSyncHandler(srv.Handler())

	targetReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/remote-sync/targets", nil)
	targetReq.Header.Set("Authorization", "Bearer remote-token")
	targetW := httptest.NewRecorder()
	handler.ServeHTTP(targetW, targetReq)
	require.Equal(t, http.StatusOK, targetW.Code, "body: %s", targetW.Body.String())
	var targets remotesync.TargetSet
	require.NoError(t, json.Unmarshal(targetW.Body.Bytes(), &targets))
	require.Equal(t, []string{root}, targets.Dirs[parser.AgentHermes])

	payload, err := json.Marshal(targets)
	require.NoError(t, err)
	archiveReq := httptest.NewRequestWithContext(t.Context(),
		http.MethodPost, "/api/v1/remote-sync/archive", bytes.NewReader(payload),
	)
	archiveReq.Header.Set("Authorization", "Bearer remote-token")
	archiveReq.Header.Set("Content-Type", "application/json")
	archiveW := httptest.NewRecorder()
	handler.ServeHTTP(archiveW, archiveReq)

	require.Equal(t, http.StatusOK, archiveW.Code, "body: %s", archiveW.Body.String())
	assert.True(t, hasTarEntrySuffix(tarEntries(t, archiveW.Body.Bytes()), "child.jsonl"))
}

func TestRemoteSyncHermesSidecarRemovalRaces(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		run  func(*testing.T, http.Handler, remotesync.TargetSet, string, func())
	}{
		{
			name: "between targets and manifest",
			run: func(
				t *testing.T, handler http.Handler, targets remotesync.TargetSet,
				_ string, removeWAL func(),
			) {
				t.Helper()

				removeWAL()
				payload, err := json.Marshal(targets)
				require.NoError(t, err)
				req := httptest.NewRequestWithContext(t.Context(),
					http.MethodPost, "/api/v1/remote-sync/manifest", bytes.NewReader(payload),
				)
				req.Header.Set("Authorization", "Bearer remote-token")
				req.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, req)
				assert.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
			},
		},
		{
			name: "between manifest and archive",
			run: func(
				t *testing.T, handler http.Handler, targets remotesync.TargetSet,
				wal string, removeWAL func(),
			) {
				t.Helper()

				manifestPayload, err := json.Marshal(targets)
				require.NoError(t, err)
				manifestReq := httptest.NewRequestWithContext(t.Context(),
					http.MethodPost, "/api/v1/remote-sync/manifest",
					bytes.NewReader(manifestPayload),
				)
				manifestReq.Header.Set("Authorization", "Bearer remote-token")
				manifestReq.Header.Set("Content-Type", "application/json")
				manifestW := httptest.NewRecorder()
				handler.ServeHTTP(manifestW, manifestReq)
				require.Equal(t, http.StatusOK, manifestW.Code,
					"body: %s", manifestW.Body.String())

				removeWAL()
				archivePayload, err := json.Marshal(remotesync.ArchiveRequest{
					TargetSet:  targets,
					DeltaFiles: []string{strings.TrimSuffix(wal, "-wal")},
				})
				require.NoError(t, err)
				archiveReq := httptest.NewRequestWithContext(t.Context(),
					http.MethodPost, "/api/v1/remote-sync/archive",
					bytes.NewReader(archivePayload),
				)
				archiveReq.Header.Set("Authorization", "Bearer remote-token")
				archiveReq.Header.Set("Content-Type", "application/json")
				archiveW := httptest.NewRecorder()
				handler.ServeHTTP(archiveW, archiveReq)
				assert.Equal(t, http.StatusOK, archiveW.Code,
					"body: %s", archiveW.Body.String())
				entries := tarEntries(t, archiveW.Body.Bytes())
				assert.True(t, hasTarEntrySuffix(entries, "state.db"))
				assert.False(t, hasTarEntrySuffix(entries, "state.db-wal"))
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			handler, targets, wal, removeWAL := newHermesRemoteSyncServer(t)
			assert.NotContains(t, targets.AllExtraFiles(), wal)
			assert.Contains(t, targets.AllExtraFiles(), strings.TrimSuffix(wal, "-wal"))
			tt.run(t, handler, targets, wal, removeWAL)
		})
	}
}

func newHermesRemoteSyncServer(
	t *testing.T,
) (http.Handler, remotesync.TargetSet, string, func()) {
	t.Helper()

	dir := t.TempDir()
	dbPath := filepath.Join(dir, "test.db")
	database := dbtest.OpenTestDBAt(t, dbPath)
	profileRoot := filepath.Join(dir, ".hermes", "profiles", "research")
	sessionsDir := filepath.Join(profileRoot, "sessions")
	require.NoError(t, os.MkdirAll(sessionsDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(sessionsDir, "session.json"), []byte(`{}`), 0o644,
	))
	stateDB := filepath.Join(profileRoot, "state.db")
	stateConn, err := sql.Open("sqlite3", stateDB)
	require.NoError(t, err)
	stateConn.SetMaxOpenConns(1)
	stateConnClosed := false
	t.Cleanup(func() {
		if !stateConnClosed {
			require.NoError(t, stateConn.Close())
		}
	})
	_, err = stateConn.ExecContext(t.Context(), `CREATE TABLE sessions (id TEXT PRIMARY KEY)`)
	require.NoError(t, err)
	_, err = stateConn.ExecContext(t.Context(), `PRAGMA journal_mode=WAL`)
	require.NoError(t, err)
	_, err = stateConn.ExecContext(t.Context(), `PRAGMA wal_autocheckpoint=0`)
	require.NoError(t, err)
	_, err = stateConn.ExecContext(t.Context(), `INSERT INTO sessions (id) VALUES ('wal-session')`)
	require.NoError(t, err)
	wal := stateDB + "-wal"
	require.FileExists(t, wal)
	removeWAL := func() {
		_, err := stateConn.ExecContext(t.Context(), `PRAGMA wal_checkpoint(TRUNCATE)`)
		require.NoError(t, err)
		require.NoError(t, stateConn.Close())
		stateConnClosed = true
		if err := os.Remove(wal); !os.IsNotExist(err) {
			require.NoError(t, err)
		}
	}
	srv := New(config.Config{
		Host:        "127.0.0.1",
		Port:        8080,
		DataDir:     dir,
		DBPath:      dbPath,
		AuthToken:   "remote-token",
		RequireAuth: false,
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentHermes: {profileRoot},
		},
	}, database, nil)
	handler := currentRemoteSyncHandler(srv.Handler())
	targetReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/remote-sync/targets", nil)
	targetReq.Header.Set("Authorization", "Bearer remote-token")
	targetW := httptest.NewRecorder()
	handler.ServeHTTP(targetW, targetReq)
	require.Equal(t, http.StatusOK, targetW.Code, "body: %s", targetW.Body.String())
	var targets remotesync.TargetSet
	require.NoError(t, json.Unmarshal(targetW.Body.Bytes(), &targets))
	return handler, targets, wal, removeWAL
}

// newWindsurfRemoteSyncServer builds a remote-sync server whose only
// agent is Windsurf (a file-scoped, sanitized agent). It returns the
// handler, the resolved targets the client would see, and the raw
// state.vscdb path under the Windsurf root.
func newWindsurfRemoteSyncServer(t *testing.T) (http.Handler, remotesync.TargetSet, string) {
	t.Helper()

	dir := t.TempDir()
	dbPath := filepath.Join(dir, "test.db")
	database := dbtest.OpenTestDBAt(t, dbPath)
	windsurfRoot := filepath.Join(dir, "Windsurf", "User")
	workspaceDir := filepath.Join(windsurfRoot, "workspaceStorage", "workspace-a")
	stateDB := filepath.Join(workspaceDir, windsurf.WindsurfStateDBName)
	workspaceJSON := filepath.Join(workspaceDir, "workspace.json")
	secretPath := filepath.Join(workspaceDir, "extension-secret.json")
	require.NoError(t, os.MkdirAll(workspaceDir, 0o755))
	closeStateDB := writeWindsurfArchiveStateDB(t, stateDB)
	t.Cleanup(closeStateDB)
	require.NoError(t, os.WriteFile(workspaceJSON, []byte(`{"folder":"file:///work/demo"}`), 0o644))
	require.NoError(t, os.WriteFile(secretPath, []byte("do not archive"), 0o644))
	srv := New(config.Config{
		Host:         "127.0.0.1",
		Port:         8080,
		DataDir:      dir,
		DBPath:       dbPath,
		AuthToken:    "remote-token",
		RequireAuth:  false,
		WriteTimeout: 30 * time.Second,
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentWindsurf: {windsurfRoot},
		},
	}, database, nil)
	handler := currentRemoteSyncHandler(srv.Handler())

	targetReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/remote-sync/targets", nil)
	targetReq.Header.Set("Authorization", "Bearer remote-token")
	targetW := httptest.NewRecorder()
	handler.ServeHTTP(targetW, targetReq)
	require.Equal(t, http.StatusOK, targetW.Code, "body: %s", targetW.Body.String())
	var targets remotesync.TargetSet
	require.NoError(t, json.Unmarshal(targetW.Body.Bytes(), &targets))
	return handler, targets, stateDB
}

func TestRemoteSyncManifestRefusesFileScopedAgents(t *testing.T) {
	t.Parallel()
	handler, targets, _ := newWindsurfRemoteSyncServer(t)
	payload, err := json.Marshal(targets)
	require.NoError(t, err)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/remote-sync/manifest", bytes.NewReader(payload))
	req.Header.Set("Authorization", "Bearer remote-token")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	handler.ServeHTTP(w, req)

	// 501 is in the client's manifest-unsupported set, so the client
	// falls back to the full-archive flow (which sanitizes Windsurf).
	assert.Equal(t, http.StatusNotImplemented, w.Code, "body: %s", w.Body.String())
}

func TestRemoteSyncArchiveRejectsDeltaForFileScopedAgent(t *testing.T) {
	t.Parallel()
	handler, targets, stateDB := newWindsurfRemoteSyncServer(t)
	// A malicious client that skips the manifest and requests the raw,
	// unsanitized state.vscdb as a delta must be refused.
	req := remotesync.ArchiveRequest{
		TargetSet:  targets,
		DeltaFiles: []string{stateDB},
	}
	payload, err := json.Marshal(req)
	require.NoError(t, err)
	archiveReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/remote-sync/archive", bytes.NewReader(payload))
	archiveReq.Header.Set("Authorization", "Bearer remote-token")
	archiveReq.Header.Set("Content-Type", "application/json")
	archiveW := httptest.NewRecorder()

	handler.ServeHTTP(archiveW, archiveReq)

	assert.Equal(t, http.StatusForbidden, archiveW.Code, "body: %s", archiveW.Body.String())
	assert.NotContains(t, archiveW.Body.String(), "extension secret value")
}

func TestRemoteSyncArchiveRejectsUnauthorizedVSCodeWorkspaceInFullArchive(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "test.db")
	database := dbtest.OpenTestDBAt(t, dbPath)
	vscodeRoot := filepath.Join(dir, "Code", "User")
	workspaceDir := filepath.Join(vscodeRoot, "workspaceStorage", "allowed")
	chatPath := filepath.Join(workspaceDir, "chatSessions", "01234567-89ab-cdef-0123-456789abcdef.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(chatPath), 0o755))
	require.NoError(t, os.WriteFile(chatPath, []byte(`{"id":"chat"}`), 0o644))
	require.NoError(t, os.WriteFile(
		filepath.Join(workspaceDir, "workspace.json"), []byte(`{"folder":"/repo"}`), 0o644,
	))
	srv := New(config.Config{
		Host:        "127.0.0.1",
		Port:        8080,
		DataDir:     dir,
		DBPath:      dbPath,
		AuthToken:   "remote-token",
		RequireAuth: false,
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentVSCodeCopilot: {vscodeRoot},
		},
	}, database, nil)
	handler := currentRemoteSyncHandler(srv.Handler())
	targetReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/remote-sync/targets", nil)
	targetReq.Header.Set("Authorization", "Bearer remote-token")
	targetW := httptest.NewRecorder()
	handler.ServeHTTP(targetW, targetReq)
	require.Equal(t, http.StatusOK, targetW.Code, targetW.Body.String())
	var targets remotesync.TargetSet
	require.NoError(t, json.Unmarshal(targetW.Body.Bytes(), &targets))
	unauthorized := filepath.Join(vscodeRoot, "workspaceStorage", "other", "workspace.json")
	targets.Files[parser.AgentVSCodeCopilot] = append(
		targets.Files[parser.AgentVSCodeCopilot], unauthorized,
	)
	payload, err := json.Marshal(remotesync.ArchiveRequest{TargetSet: targets})
	require.NoError(t, err)
	archiveReq := httptest.NewRequestWithContext(t.Context(),
		http.MethodPost, "/api/v1/remote-sync/archive", bytes.NewReader(payload),
	)
	archiveReq.Header.Set("Authorization", "Bearer remote-token")
	archiveReq.Header.Set("Content-Type", "application/json")
	archiveW := httptest.NewRecorder()
	handler.ServeHTTP(archiveW, archiveReq)

	assert.Equal(t, http.StatusForbidden, archiveW.Code, archiveW.Body.String())
}

func TestRemoteSyncArchiveWindsurfStreamsSanitizedStateDB(t *testing.T) {
	t.Parallel()
	handler, targets, _ := newWindsurfRemoteSyncServer(t)
	payload, err := json.Marshal(targets)
	require.NoError(t, err)
	archiveReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/remote-sync/archive", bytes.NewReader(payload))
	archiveReq.Header.Set("Authorization", "Bearer remote-token")
	archiveReq.Header.Set("Content-Type", "application/json")
	archiveW := httptest.NewRecorder()

	handler.ServeHTTP(archiveW, archiveReq)

	require.Equal(t, http.StatusOK, archiveW.Code, "body: %s", archiveW.Body.String())
	archiveBytes := archiveW.Body.Bytes()
	assert.NotContains(t, string(archiveBytes), "extension secret value")
	entries := tarEntries(t, archiveBytes)
	names := tarEntryNames(entries)
	stateEntry, ok := tarEntryWithSuffix(entries, "workspace-a/"+windsurf.WindsurfStateDBName)
	require.True(t, ok, "entries: %v", names)
	assert.True(t, hasTarEntrySuffix(entries, "workspace-a/workspace.json"), "entries: %v", entries)
	assert.False(t, hasTarEntrySuffix(entries, "workspace-a/extension-secret.json"), "entries: %v", entries)
	assert.False(t, hasTarEntrySuffix(entries, "workspace-a/"+windsurf.WindsurfStateDBName+"-wal"), "entries: %v", entries)
	assert.False(t, hasTarEntrySuffix(entries, "workspace-a/"+windsurf.WindsurfStateDBName+"-shm"), "entries: %v", entries)
	assertSanitizedWindsurfArchiveDB(t, stateEntry.Body)
}

func pathBaseSlash(p string) string {
	_, after, ok := strings.CutLast(p, "/")
	if !ok {
		return p
	}
	return after
}

type tarTestEntry struct {
	Name string
	Body []byte
}

func tarEntries(t *testing.T, archive []byte) []tarTestEntry {
	t.Helper()
	tr := tar.NewReader(bytes.NewReader(archive))
	var entries []tarTestEntry
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return entries
		}
		require.NoError(t, err)
		body, err := io.ReadAll(tr)
		require.NoError(t, err)
		entries = append(entries, tarTestEntry{Name: hdr.Name, Body: body})
	}
}

func tarEntryNames(entries []tarTestEntry) []string {
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name)
	}
	return names
}

func hasTarEntrySuffix(entries []tarTestEntry, suffix string) bool {
	_, ok := tarEntryWithSuffix(entries, suffix)
	return ok
}

func tarEntryWithSuffix(entries []tarTestEntry, suffix string) (tarTestEntry, bool) {
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name, suffix) {
			return entry, true
		}
	}
	return tarTestEntry{}, false
}

func writeWindsurfArchiveStateDB(t *testing.T, dbPath string) func() {
	t.Helper()

	conn, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	conn.SetMaxOpenConns(1)
	_, err = conn.ExecContext(t.Context(), `PRAGMA journal_mode=WAL`)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), `CREATE TABLE ItemTable (key TEXT PRIMARY KEY, value TEXT)`)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(),
		`INSERT INTO ItemTable (key, value) VALUES (?, ?)`,
		"workbench.panel.aichat.view.aichat.chatdata",
		`{"version":1,"sessionId":"remote-windsurf","requests":[{"requestId":"request-1","message":{"text":"Remote chat"},"response":[{"value":"Remote answer"}],"timestamp":1710000000000}]}`,
	)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(),
		`INSERT INTO ItemTable (key, value) VALUES (?, ?)`,
		"extension.secret",
		"extension secret value",
	)
	require.NoError(t, err)
	require.FileExists(t, dbPath+"-wal")
	return func() {
		require.NoError(t, conn.Close())
	}
}

func assertSanitizedWindsurfArchiveDB(t *testing.T, body []byte) {
	t.Helper()

	dbPath := filepath.Join(t.TempDir(), "state.vscdb")
	require.NoError(t, os.WriteFile(dbPath, body, 0o644))
	conn, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	defer conn.Close()
	rows, err := conn.QueryContext(t.Context(), `SELECT key, value FROM ItemTable ORDER BY key`)
	require.NoError(t, err)
	defer rows.Close()
	got := make(map[string]string)
	for rows.Next() {
		var key, value string
		require.NoError(t, rows.Scan(&key, &value))
		got[key] = value
	}
	require.NoError(t, rows.Err())
	require.Len(t, got, 1)
	for key, value := range got {
		assert.Equal(t, "workbench.panel.aichat.view.aichat.chatdata", key)
		assert.Contains(t, value, "Remote chat")
		assert.NotContains(t, value, "extension secret value")
	}
}

func TestRemoteSyncArchiveDoesNotAppendErrorAfterStreamingStarts(t *testing.T) {
	t.Parallel()
	srv, _, sessionPath := newRemoteSyncServer(t)
	targets := map[string]any{
		"dirs": map[string][]string{
			"claude": {filepath.Dir(sessionPath)},
		},
	}
	payload, err := json.Marshal(targets)
	require.NoError(t, err)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/remote-sync/archive", bytes.NewReader(payload))
	req.Header.Set("Authorization", "Bearer remote-token")
	req.Header.Set("Content-Type", "application/json")
	w := &errorOnFirstWriteRecorder{
		ResponseRecorder: httptest.NewRecorder(),
	}

	srv.remoteSyncArchiveHTTP(w, req)

	assert.NotContains(t, w.Body.String(), "forced tar write error")
}

type errorOnFirstWriteRecorder struct {
	*httptest.ResponseRecorder
	failed bool
}

func (w *errorOnFirstWriteRecorder) Write(p []byte) (int, error) {
	n, err := w.ResponseRecorder.Write(p)
	if !w.failed {
		w.failed = true
		return n, errors.New("forced tar write error")
	}
	return n, err
}

func TestRemoteSyncManifestListsFiles(t *testing.T) {
	t.Parallel()
	_, handler, sessionPath := newRemoteSyncServer(t)
	payload, err := json.Marshal(map[string]any{
		"dirs": map[string][]string{"claude": {filepath.Dir(sessionPath)}},
	})
	require.NoError(t, err)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/remote-sync/manifest",
		bytes.NewReader(payload))
	req.Header.Set("Authorization", "Bearer remote-token")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
	require.Equal(t, "gzip", w.Header().Get("Content-Encoding"))
	gz, err := gzip.NewReader(bytes.NewReader(w.Body.Bytes()))
	require.NoError(t, err)
	var manifest remotesync.Manifest
	require.NoError(t, json.UnmarshalRead(gz, &manifest))
	require.Len(t, manifest.Files, 1)
	assert.Equal(t, sessionPath, manifest.Files[0].Path)
	assert.Equal(t, int64(3), manifest.Files[0].Size)
	info, err := os.Stat(sessionPath)
	require.NoError(t, err)
	assert.Equal(t, info.ModTime().UnixNano(), manifest.Files[0].MtimeNS)
}

func TestRemoteSyncManifestRejectsUnresolvedPath(t *testing.T) {
	t.Parallel()
	_, handler, _ := newRemoteSyncServer(t)
	body := bytes.NewBufferString(`{"dirs":{"claude":["/etc"]}}`)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/remote-sync/manifest", body)
	req.Header.Set("Authorization", "Bearer remote-token")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	assert.Equal(t, http.StatusForbidden, w.Code)
}

func TestRemoteSyncArchiveDeltaStreamsOnlyRequestedFiles(t *testing.T) {
	t.Parallel()
	_, handler, sessionPath := newRemoteSyncServer(t)
	other := filepath.Join(filepath.Dir(sessionPath), "other.jsonl")
	require.NoError(t, os.WriteFile(other, []byte("{}\n"), 0o644))
	payload, err := json.Marshal(map[string]any{
		"dirs":  map[string][]string{"claude": {filepath.Dir(sessionPath)}},
		"files": []string{other},
	})
	require.NoError(t, err)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/remote-sync/archive",
		bytes.NewReader(payload))
	req.Header.Set("Authorization", "Bearer remote-token")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
	names := []string{}
	tr := tar.NewReader(bytes.NewReader(w.Body.Bytes()))
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		names = append(names, pathBaseSlash(hdr.Name))
	}
	assert.Equal(t, []string{"other.jsonl"}, names)
}

func TestRemoteSyncArchiveDeltaRejectsFileOutsideAllowedDirs(t *testing.T) {
	t.Parallel()
	_, handler, sessionPath := newRemoteSyncServer(t)
	payload, err := json.Marshal(map[string]any{
		"dirs":  map[string][]string{"claude": {filepath.Dir(sessionPath)}},
		"files": []string{"/etc/passwd"},
	})
	require.NoError(t, err)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/remote-sync/archive",
		bytes.NewReader(payload))
	req.Header.Set("Authorization", "Bearer remote-token")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	assert.Equal(t, http.StatusForbidden, w.Code)
}

func TestRemoteSyncArchiveExplicitEmptyDeltaReturnsEmptyTar(t *testing.T) {
	t.Parallel()
	_, handler, sessionPath := newRemoteSyncServer(t)
	payload, err := json.Marshal(map[string]any{
		"dirs":  map[string][]string{"claude": {filepath.Dir(sessionPath)}},
		"files": []string{},
	})
	require.NoError(t, err)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/remote-sync/archive", bytes.NewReader(payload))
	req.Header.Set("Authorization", "Bearer remote-token")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
	tr := tar.NewReader(bytes.NewReader(w.Body.Bytes()))
	_, err = tr.Next()
	assert.Equal(t, io.EOF, err, "explicit empty delta must stream an empty tar")
}

func TestRemoteSyncTransfersRejectUnsupportedMethods(t *testing.T) {
	t.Parallel()
	_, handler, _ := newRemoteSyncServer(t)
	for _, path := range []string{"/api/v1/remote-sync/manifest", "/api/v1/remote-sync/origin-metadata", "/api/v1/remote-sync/archive"} {
		for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPut} {
			t.Run(method+path, func(t *testing.T) {
				t.Parallel()
				req := httptest.NewRequestWithContext(t.Context(), method, path, nil)
				req.Header.Set("Origin", "http://127.0.0.1:8080")
				req.Header.Set("Authorization", "Bearer remote-token")
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, req)
				assert.Equal(t, http.StatusMethodNotAllowed, w.Code)
			})
		}
	}
}

func assertRemoteSyncSkipsUnreadableFileOverHTTP(
	t *testing.T, claudeRoot, healthyPath, unreadablePath string,
) {
	t.Helper()
	dir := t.TempDir()
	serverDB := dbtest.OpenTestDBAt(t, filepath.Join(dir, "server.db"))
	srv := New(config.Config{
		Host:      "127.0.0.1",
		Port:      8080,
		DataDir:   dir,
		DBPath:    filepath.Join(dir, "server.db"),
		AuthToken: "remote-token",
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {claudeRoot},
		},
	}, serverDB, nil)
	handler := currentRemoteSyncHandler(srv.Handler())

	targets := remotesync.TargetSet{Dirs: map[parser.AgentType][]string{parser.AgentClaude: {claudeRoot}}}

	// Direct delta POST requesting only the unreadable file returns 200 with an empty tar (not 500).
	payload, err := json.Marshal(remotesync.ArchiveRequest{
		TargetSet:  targets,
		DeltaFiles: []string{unreadablePath},
	})
	require.NoError(t, err)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/remote-sync/archive", bytes.NewReader(payload))
	req.Header.Set("Authorization", "Bearer remote-token")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
	tr := tar.NewReader(bytes.NewReader(w.Body.Bytes()))
	_, err = tr.Next()
	assert.Equal(t, io.EOF, err, "unreadable delta entry must stream an empty tar")

	// Mixed delta POST requesting both unreadable and healthy files returns 200 with the healthy session.
	mixedPayload, err := json.Marshal(remotesync.ArchiveRequest{
		TargetSet:  targets,
		DeltaFiles: []string{unreadablePath, healthyPath},
	})
	require.NoError(t, err)
	mixedReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/remote-sync/archive", bytes.NewReader(mixedPayload))
	mixedReq.Header.Set("Authorization", "Bearer remote-token")
	mixedReq.Header.Set("Content-Type", "application/json")
	mixedW := httptest.NewRecorder()
	handler.ServeHTTP(mixedW, mixedReq)
	require.Equal(t, http.StatusOK, mixedW.Code, "body: %s", mixedW.Body.String())
	mixedEntries := tarEntries(t, mixedW.Body.Bytes())
	assert.Len(t, mixedEntries, 1)

	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	clientDataDir := t.TempDir()
	clientDB := dbtest.OpenTestDBAt(t, filepath.Join(clientDataDir, "client.db"))
	stats, err := (remotesync.RemoteSync{
		Host:    "nas-host",
		Source:  remotesync.HTTPSource{URL: ts.URL, Token: "remote-token"},
		DataDir: clientDataDir,
		DB:      clientDB,
	}).Run(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, stats.SessionsTotal)

	secondStats, err := (remotesync.RemoteSync{
		Host:    "nas-host",
		Source:  remotesync.HTTPSource{URL: ts.URL, Token: "remote-token"},
		DataDir: clientDataDir,
		DB:      clientDB,
	}).Run(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 0, secondStats.SessionsSynced)
}
